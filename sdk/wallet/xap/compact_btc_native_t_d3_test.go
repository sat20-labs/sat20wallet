//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snjson "github.com/sat20-labs/satoshinet/btcjson"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/indexer/ethereum/rpcclient"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	compactTD3Env = "XAP_SDK_BTC_NATIVE_T_D3"
	nativeTD3At   = nativeMChild + 1
	nativeTD3Next = nativeTD3At + 1
	nativeTD3Sub  = 5 // existing BIP86 receiver, distinct from the actual SN R:0 owner
)

func nativeTD3Mode(t *testing.T) string {
	t.Helper()
	mode := os.Getenv(compactTD3Env)
	switch mode {
	case "", "older", "fresh", "burn", "local":
		return mode
	default:
		t.Fatal("native T D3 case must explicitly select older, fresh, burn, or local")
		return ""
	}
}

type nativeTD3Coin struct {
	id    envelope.OutPoint
	birth indexapi.Frontier
	slot  uint32
	tx    *btcwire.MsgTx
}

func (x nativeTD3Coin) out() *btcwire.TxOut { return x.tx.TxOut[x.id.Index] }

// Before either XAP binding, make plain payments from the actual Bitcoin
// wallet. Commit their exact txs at ordered slots, not mempool placeholders.
func nativeTD3Fund(c *compactLive, genesis string, multi bool) []nativeTD3Coin {
	c.t.Helper()
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(nativeTD3Sub))
	compactOK(c.t, err)
	if !btcscript.IsPayToTaproot(lock) {
		c.t.Fatal("native T D3 receiver is not an owned BTC P2TR wallet")
	}
	addr, err := btcutil.NewAddressTaproot(lock[2:], &btcparams.RegressionNetParams)
	compactOK(c.t, err)
	amounts := []float64{0.020}
	wantSat := []int64{2_000_000}
	if multi {
		amounts = append(amounts, 0.021)
		wantSat = append(wantSat, 2_100_000)
	}
	hosts := make([]string, len(amounts))
	for i, amount := range amounts {
		regtestRPC(c.t, c.btc, "sendtoaddress", []any{addr.EncodeAddress(), amount}, true, &hosts[i])
	}
	hash := c.mineBTC(hosts...)
	c.waitHeads()
	e, txs := nativeMBTCBlock(c, genesis, c.tip(0), hash)
	if len(txs) != 1+len(hosts) || len(txs[0].TxIn) != 1 {
		c.t.Fatal("native T D3 requires exact ordinary BTC funding slots")
	}
	result := make([]nativeTD3Coin, len(hosts))
	for i, host := range hosts {
		tx := txs[i+1]
		if tx.TxHash().String() != host {
			c.t.Fatal("actual BTC funding was not mined at the selected slot")
		}
		found := -1
		for j, out := range tx.TxOut {
			if btcscript.IsUnspendable(out.PkScript) {
				c.t.Fatal("BTC D3 acquisition must be ordinary native funding, not a carrier")
			}
			if bytes.Equal(out.PkScript, lock) && out.Value == wantSat[i] {
				if found != -1 {
					c.t.Fatal("ambiguous native BTC funding outpoint")
				}
				found = j
			}
		}
		if found < 0 {
			c.t.Fatal("actual BTC funding omitted the intended positive native payout")
		}
		result[i] = nativeTD3Coin{envelope.OutPoint{Hash: tx.TxHash(), Index: uint32(found)},
			indexapi.Frontier{Height: int64(e.Height), Hash: e.Hash}, uint32(i + 1), tx}
	}
	return result
}

// Independently clamp the test oracle to the already-processed effective BTC
// cutoff. No gettxout, later BTC block, or wallet/mempool state may attest to
// the historical bind. Every position from birth through the cutoff is read.
func nativeTD3ScanCut(c *compactLive, genesis string, cut indexapi.Frontier, coins ...nativeTD3Coin) {
	c.t.Helper()
	start := cut.Height
	for _, coin := range coins {
		start = min(start, coin.birth.Height)
		if coin.tx == nil || coin.birth.Height > cut.Height || coin.slot == 0 {
			c.t.Fatal("BTC D3 target birth is outside the checked prefix")
		}
	}
	if start < 109 || cut.Height-start > 40 {
		c.t.Fatal("BTC D3 fixture must use the small owned indexed prefix")
	}
	var parent string
	for h := start; h <= cut.Height; h++ {
		var got string
		regtestRPC(c.t, c.btc, "getblockhash", []any{h}, false, &got)
		e, txs := nativeMBTCBlock(c, genesis, uint64(h), got)
		if h > start && e.ParentHash != parent || h == cut.Height && e.Hash != cut.Hash {
			c.t.Fatal("BTC D3 prefix did not reach the exact already-processed indexed cut")
		}
		parent = e.Hash
		for _, coin := range coins {
			if h < coin.birth.Height {
				continue
			}
			from := 1
			if h == coin.birth.Height {
				if e.Hash != coin.birth.Hash || uint64(coin.slot) >= uint64(len(txs)) ||
					txs[coin.slot].TxHash() != coin.id.Hash || txs[coin.slot].WitnessHash() != coin.tx.WitnessHash() ||
					uint64(coin.id.Index) >= uint64(len(txs[coin.slot].TxOut)) {
					c.t.Fatal("BTC D3 birth slot is not the genuine native funding transaction")
				}
				out := txs[coin.slot].TxOut[coin.id.Index]
				if out.Value != coin.out().Value || !bytes.Equal(out.PkScript, coin.out().PkScript) {
					c.t.Fatal("BTC D3 target no longer has exact native value/script")
				}
				from = int(coin.slot) + 1
			}
			for _, tx := range txs[from:] {
				for _, in := range tx.TxIn {
					if in.PreviousOutPoint == coin.id {
						c.t.Fatal("BTC D3 candidate already spent inside its clamped prefix")
					}
				}
			}
		}
	}
}

// Build and finalize the real ordinary native SatoshiNet FF. Do not sign
// the BTC target here: authorization is only for the actual SN R:0 and
// commits the D3 lock, target outpoint, Gas change and exact existing TxData.
func nativeTD3Full(c *compactLive, mode string, o compactTOriginal, q indexapi.Query, gasRef string,
	anchor *snwire.MsgTx, target nativeTD3Coin) (*snwire.NativeXAPFrame, txcore.View, *big.Int) {
	c.t.Helper()
	if anchor == nil || len(anchor.TxOut) != 1 || q.ExpectedView == nil {
		c.t.Fatal("native T D3 requires the actual admitted R:0 and pinned view")
	}
	prev := anchor.TxOut[0]
	if prev == nil || prev.Value != 0 || prev.SAssets != nil || len(prev.Assets) != 1 ||
		prev.Assets[0].Name.Ticker != "gas" || prev.Assets[0].BindingSat != 0 ||
		!bytes.Equal(prev.PkScript, o.lock) || prev.Assets[0].Amount.Value.Cmp(o.exportGas) != 0 {
		c.t.Fatal("native T D3 did not take its Gas input from the actual zero-sat R:0")
	}
	ref, err := indexapi.DecimalUint(gasRef)
	compactOK(c.t, err)
	terms, reply, err := c.client.CompactPublicDeploymentView(c.ctx, q, c.chain(0), []asset.Ref{asset.Ref(ref)}, c.network)
	compactOK(c.t, err)
	dep, hasDep := terms.NativeDeployments["gas"]
	gas, hasGas := terms.NativeAssets["gas"]
	if !reply.View.Equal(*q.ExpectedView) || !terms.GasReady || !hasDep || !hasGas || gas.Key != c.network.Policy.AssetKey() ||
		dep.HostChain != c.chain(0) || gas.Precision != o.precision || int(gas.Precision) != prev.Assets[0].Amount.Precision {
		c.t.Fatal("native T D3 signer cannot pin the actual accepted BTC Gas DEPLOY")
	}
	r := snwire.OutPoint{Hash: anchor.TxHash(), Index: 0}
	btc := c.chain(0)
	fee := new(big.Int)
	out := prev.Assets.Clone()
	if out[0].Amount.Value.Sign() <= 0 {
		c.t.Fatal("native T D3 lacks the retained positive BTC destination Gas")
	}
	payload, err := sncommon.EncodeBTCDescendD3TM(sncommon.BTCDescendD3Target{
		Destination: uint16(btc), OutPoint: snwire.OutPoint{Hash: snhash.Hash(target.id.Hash), Index: target.id.Index},
	})
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: o.universe, ExecChain: [2]byte{1, 2}}
	const cap = indexapi.MaxSignedTransactionBytes
	base, err := xapsdk.PrepareNativeDeAnchor(ctx, r, prev, payload, cap)
	compactOK(c.t, err)
	before := snscript.NativeXAPPrevout{Output: prev, Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{
		prev.Assets[0].Name: {Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: dep.HostTxID}, Precision: gas.Precision},
	}}
	owner, err := xapsdk.NewHostWallet(c.root, nativeMRecvSub)
	compactOK(c.t, err)
	hashType := snscript.SigHashDefault
	if mode == "fresh" {
		hashType = snscript.SigHashAll
	}
	full, err := owner.SignNativeXAPTransparent(base, ctx,
		map[snwire.OutPoint]snscript.NativeXAPPrevout{r: before}, hashType, cap)
	compactOK(c.t, err)
	tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, cap)
	compactOK(c.t, err)
	if len(tx.TxIn) != 1 || len(tx.TxIn[0].Witness) != 1 {
		c.t.Fatal("native T D3 signer returned an invalid witness vector")
	}
	sig := tx.TxIn[0].Witness[0]
	if hashType == snscript.SigHashDefault && len(sig) != 64 || hashType == snscript.SigHashAll && (len(sig) != 65 || sig[64] != byte(hashType)) {
		c.t.Fatal("native T D3 signature is not the selected stock P2TR DEFAULT/ALL witness")
	}
	if full.TxID() != base.TxID() || full.WitnessID() == full.TxID() || !bytes.Equal(full.BaseBytes(), base.BaseBytes()) {
		c.t.Fatal("native T D3 signature changed the finalized Base or lost its witnessed identity")
	}
	compactOK(c.t, snscript.CheckNativeXAPTransparentKeyPathSignatures(full.FullBytes(), ctx, snwire.TxVersion, full.TxID(), full.WitnessID(),
		map[snwire.OutPoint]snscript.NativeXAPPrevout{r: before}, cap))
	facts, err := chainreader.ReadDevNativeTBTCDescend(full.FullBytes(), ctx, snwire.TxVersion,
		envelope.OutPoint{Hash: envelope.TxID(full.TxID()), Index: 0}, envelope.TxID(full.WitnessID()), cap)
	compactOK(c.t, err)
	if facts.Target != target.id || facts.Destination != uint16(btc) || facts.Value != 0 ||
		len(facts.Assets) != 1 || facts.Assets[0].Amount.Value.Cmp(out[0].Amount.Value) != 0 {
		c.t.Fatal("signed native D3 did not preserve exact BTC outpoint, full lock, and destination amount")
	}
	if !c.etQuery().ExpectedView.Equal(*q.ExpectedView) || prev.Assets[0].Amount.Value.Cmp(o.exportGas) != 0 {
		c.t.Fatal("D3 signing changed the original R:0 or escaped the authenticated cut")
	}
	return full, terms, fee
}

type nativeTD3Spend struct {
	tx      *btcwire.MsgTx
	raw     []byte
	payload []byte
	virtual envelope.TxID
	fee     *big.Int
}

// This is an actual ordinary BTC spend of two distinct confirmed native
// outpoints. Only H:vout has XAP. The target's entire sat value is paid to
// the recipient; the other prevout alone pays the separately calculated
// network fee. No XAP signature is manufactured. The burn case is a
// deliberately external/native spend with no protocol directive at all.
func nativeTD3SpendBTC(c *compactLive, target, fund nativeTD3Coin, terms txcore.View, balance *big.Int, burn bool) nativeTD3Spend {
	c.t.Helper()
	successor, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(6))
	compactOK(c.t, err)
	const hostFee = int64(compactETFeeSat)
	if target.id == fund.id || target.out().Value <= 0 || fund.out().Value <= 100_000+hostFee ||
		!bytes.Equal(target.out().PkScript, fund.out().PkScript) || !btcscript.IsPayToTaproot(successor) ||
		bytes.Equal(successor, target.out().PkScript) || terms.Context.Chain != c.chain(0) || balance.Sign() <= 0 {
		c.t.Fatal("D3 BTC spend does not have the actual separate fee and asset-bearing native prevouts")
	}
	base := btcwire.NewMsgTx(2)
	base.AddTxIn(btcwire.NewTxIn(&target.id, nil, nil))
	base.AddTxIn(btcwire.NewTxIn(&fund.id, nil, nil))
	base.AddTxOut(btcwire.NewTxOut(target.out().Value, successor))
	base.AddTxOut(btcwire.NewTxOut(fund.out().Value-hostFee, fund.out().PkScript))
	result := nativeTD3Spend{}
	if !burn {
		feeEntry := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: c.chain(0), Entries: 1}
		fee, err := terms.Policy.QuoteTiered(envelope.Transfer, c.chain(0), terms.Height, []envelope.OutPoint{target.id},
			nativeMFees{target.id: feeEntry}, []txcore.TieredFeeRecord{feeEntry}, new(big.Int))
		compactOK(c.t, err)
		left := new(big.Int).Sub(balance, fee)
		if fee.Sign() <= 0 || left.Sign() <= 0 {
			c.t.Fatal("actual BTC recipient coin must pay the quoted protocol charge and leave positive Gas")
		}
		t := txcore.TieredTransfer{Context: terms.Context, Fee: fee, ExtraFee: new(big.Int),
			Inputs: []envelope.TxIn{{PreviousOutPoint: target.id, Sequence: base.TxIn[0].Sequence}},
			Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: c.chain(0),
				PublicCondition: successor, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: left}}}}}
		body, err := txcore.EncodeTieredTransfer(t, c.network.Budget.Bytes)
		compactOK(c.t, err)
		base, err = xapsdk.BuildRegtestBitcoinTransfer(base, terms.Context, body, []uint32{0}, nil, c.network.Budget.Bytes)
		compactOK(c.t, err)
		result.fee = fee
	}
	wallet, err := xapsdk.NewHostWallet(c.root, nativeTD3Sub)
	compactOK(c.t, err)
	var unsigned bytes.Buffer
	compactOK(c.t, base.SerializeNoWitness(&unsigned))
	packet, err := psbt.NewFromUnsignedTx(base)
	compactOK(c.t, err)
	coins := [2]nativeTD3Coin{target, fund}
	prevs := make(map[btcwire.OutPoint]*btcwire.TxOut, len(coins))
	for i, coin := range coins {
		prevs[coin.id] = coin.out()
		packet.Inputs[i].NonWitnessUtxo, packet.Inputs[i].WitnessUtxo = coin.tx, coin.out()
	}
	signed, err := wallet.SignBitcoinPSBT(packet)
	compactOK(c.t, err)
	compactOK(c.t, psbt.MaybeFinalizeAll(signed))
	final, err := psbt.Extract(signed)
	compactOK(c.t, err)
	var stripped bytes.Buffer
	compactOK(c.t, final.SerializeNoWitness(&stripped))
	if !bytes.Equal(unsigned.Bytes(), stripped.Bytes()) || final.TxHash() == final.WitnessHash() {
		c.t.Fatal("BTC ordinary signatures altered the intended D3 payment or omitted witnesses")
	}
	fetch := btcscript.NewMultiPrevOutFetcher(prevs)
	hashes := btcscript.NewTxSigHashes(final, fetch)
	for i, coin := range coins {
		in := final.TxIn[i]
		w := in.Witness
		if in.PreviousOutPoint != coin.id || len(in.SignatureScript) != 0 || len(w) != 1 ||
			len(w[0]) != 64 && (len(w[0]) != 65 || w[0][64] != byte(btcscript.SigHashAll)) {
			c.t.Fatal("both real BTC inputs require one ordinary DEFAULT/ALL P2TR authorization")
		}
		prev := coin.out()
		vm, err := btcscript.NewEngine(prev.PkScript, final, i, btcscript.StandardVerifyFlags, nil, hashes, prev.Value, fetch)
		compactOK(c.t, err)
		compactOK(c.t, vm.Execute())
	}
	var total int64
	for _, out := range final.TxOut {
		total += out.Value
	}
	if final.TxOut[0].Value != target.out().Value || target.out().Value+fund.out().Value-total != hostFee {
		c.t.Fatal("BTC miner fee did not come independently from the selected actual fee outpoint")
	}
	if burn {
		if len(final.TxOut) != 2 || btcscript.IsUnspendable(final.TxOut[0].PkScript) || btcscript.IsUnspendable(final.TxOut[1].PkScript) {
			c.t.Fatal("native burn comparison has no XAP action, only its real native spend")
		}
	} else {
		read, err := txcore.ReadBTCTransfer(final, 2, terms.Context, c.network.Budget.Bytes)
		compactOK(c.t, err)
		if len(read.Vouts) != 1 || read.Vouts[0] != 0 || len(read.Body.Inputs) != 1 || !bytes.Equal(read.PkScripts[0], successor) ||
			!read.RequiresCanonicalBase() || read.TxID != (envelope.TxID{}) || read.Body.Fee.Cmp(result.fee) != 0 {
			c.t.Fatal("ordinary BTC re-spend changed the exact XAP predecessor or physical successor route")
		}
		before := txcore.BTCMixedTransparentPrevious{Record: txcore.SemiPrevious{ID: target.id, Context: terms.Context,
			Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: c.chain(0), PublicCondition: target.out().PkScript,
				PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: balance}}}}, PkScript: target.out().PkScript, Physical: true}
		actual, err := txcore.VerifyBTCLocalTransparentTransfer(terms, []txcore.BTCMixedTransparentPrevious{before}, read.Payload, c.network.Budget)
		compactOK(c.t, err)
		if actual.Cmp(result.fee) != 0 {
			c.t.Fatal("valid pending candidate must check local fee and full conservation")
		}
		gas, ok := terms.NativeAssets["gas"]
		if !ok {
			c.t.Fatal("missing authenticated Gas precision")
		}
		commonTx, err := txcore.ReconstructBTCTransparentTransaction(final, 2, terms.Context,
			map[string]uint8{"gas": gas.Precision}, c.network.Budget.Bytes)
		compactOK(c.t, err)
		frame, err := commonTx.BuildFrame(nil, c.network.Budget.Bytes, false)
		compactOK(c.t, err)
		p, ids, err := read.CanonicalTransparentIDs(terms.Context, final.TxHash(), frame.BaseBytes(), c.network.Budget.Bytes)
		compactOK(c.t, err)
		if p == (envelope.TxID{}) || p == final.TxHash() || len(ids) != 1 ||
			ids[0] != (envelope.OutPoint{Hash: final.TxHash(), Index: 0}) {
			c.t.Fatal("canonical T successor identity differs from real host route")
		}
		result.payload, result.virtual = read.Payload, p
	}
	var raw bytes.Buffer
	compactOK(c.t, final.Serialize(&raw))
	result.tx, result.raw = final, raw.Bytes()
	return result
}

// This is a fixture expectation, not a public DTO. The paired read must come
// from the actual typed effective D3 ledger, not a node receipt or legacy
// SUTXO fallback. "bound" is already reserved, still unusable before h36;
// "pending", "spent" and "burned" describe the exact first native BTC vin.
type nativeTD3Want struct {
	source, target, registration envelope.OutPoint
	cut, birth, first            indexapi.Frontier
	block, child                 snhash.Hash
	witness, firstTx             envelope.TxID
	birthSlot                    uint32
	precision                    uint8
	pay                          []byte
	gas                          *big.Int
}

type nativeTD3Read func(*compactLive, indexapi.Query, nativeTD3Want, string) bool

const (
	nativeTD3ResultPath = "/btc-ascend/native-t-btc-d3-result"
	nativeTD3ResultMax  = 8 << 10
)

// Private test-only wire. The response states the effective ledger's result,
// not the node marker and not a caller-provided proof of binding. Keep the
// ordered compact JSON distinct from the SDK's public reply formats.
type nativeTD3ResultReq struct {
	Version  uint8         `json:"version"`
	Instance string        `json:"instance"`
	View     indexapi.View `json:"expected_view"`
	Source   string        `json:"source_txid"`
	Vout     uint32        `json:"source_vout"`
}

type nativeTD3ResultSource struct {
	TxID             string `json:"txid"`
	Vout             uint32 `json:"vout"`
	Witness          string `json:"wtxid"`
	Height           uint64 `json:"height"`
	Block            string `json:"block_hash"`
	Slot             uint32 `json:"tx_index"`
	Registration     string `json:"registration_txid"`
	RegistrationVout uint32 `json:"registration_vout"`
}

type nativeTD3ResultTarget struct {
	TxID   string `json:"txid"`
	Vout   uint32 `json:"vout"`
	Height int64  `json:"birth_height"`
	Hash   string `json:"birth_block_hash"`
	Slot   uint32 `json:"birth_tx_index"`
	Pay    []byte `json:"pay_script"`
}

type nativeTD3ResultAsset struct {
	Ticker    string `json:"ticker"`
	Precision uint8  `json:"precision"`
	Amount    string `json:"amount"`
}

type nativeTD3ResultSpend struct {
	Height int64  `json:"height"`
	Hash   string `json:"block_hash"`
	Slot   uint32 `json:"tx_index"`
	TxID   string `json:"txid"`
	Vin    uint32 `json:"vin"`
}

type nativeTD3Result struct {
	Version uint8                  `json:"version"`
	View    indexapi.View          `json:"view"`
	State   string                 `json:"state"`
	Source  nativeTD3ResultSource  `json:"source"`
	Target  nativeTD3ResultTarget  `json:"target"`
	Cut     indexapi.Frontier      `json:"check_cut"`
	Assets  []nativeTD3ResultAsset `json:"assets"`
	Spend   *nativeTD3ResultSpend  `json:"spend"`
}

func nativeTD3Open(c *compactLive, socket string) nativeTD3Read {
	c.t.Helper()
	pinned, err := os.Lstat(socket)
	compactOK(c.t, err)
	sameSocket := func() error {
		info, err := os.Lstat(socket)
		if err != nil {
			return err
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(owner.Uid) != os.Geteuid() || info.Mode().Type() != os.ModeSocket || info.Mode().Perm() != 0600 || !os.SameFile(pinned, info) {
			return errors.New("native T D3 result socket replaced or no longer privately owned")
		}
		return nil
	}
	compactOK(c.t, sameSocket())
	const url = "http://localhost" + nativeTD3ResultPath // HTTP name only; no TCP can be dialed
	dialer := net.Dialer{Timeout: 5 * time.Second}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: nativeTD3ResultMax,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != "localhost:80" {
				return nil, indexapi.ErrRequest
			}
			if err := sameSocket(); err != nil {
				return nil, err
			}
			conn, err := dialer.DialContext(ctx, "unix", socket)
			if err == nil {
				if repin := sameSocket(); repin != nil {
					_ = conn.Close()
					return nil, repin
				}
			}
			return conn, err
		},
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	read := func(c *compactLive, method string, body []byte) (int, http.Header, []byte) {
		c.t.Helper()
		request, err := http.NewRequestWithContext(c.ctx, method, url, bytes.NewReader(body))
		compactOK(c.t, err)
		if method == http.MethodPost {
			request.Header.Set("Content-Type", "application/json")
		}
		reply, err := client.Do(request)
		compactOK(c.t, err)
		defer reply.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(reply.Body, nativeTD3ResultMax+1))
		compactOK(c.t, err)
		if len(raw) > nativeTD3ResultMax || reply.Header.Get("Cache-Control") != "no-store" || reply.Header.Get("Content-Encoding") != "" {
			c.t.Fatal("native T D3 did not return its bounded uncached private result")
		}
		compactOK(c.t, sameSocket())
		return reply.StatusCode, reply.Header, raw
	}
	// Discover only the registered method on this private listener. Do not
	// query an invented N, load ledger state, or start SN on an absent route.
	code, headers, body := read(c, http.MethodHead, nil)
	if code != http.StatusMethodNotAllowed || headers.Get("Allow") != http.MethodPost || len(body) != 0 {
		c.t.Fatal("native T D3 selected without its effective result route on the owned socket")
	}
	bound := false
	return func(c *compactLive, q indexapi.Query, want nativeTD3Want, phase string) bool {
		c.t.Helper()
		if q.ExpectedView == nil || q.Scope != indexapi.Live || q.ExpectedView.Scope != indexapi.Live ||
			q.ExpectedView.Instance != c.instance || want.source.Hash == (envelope.TxID{}) || want.source.Index != 0 {
			c.t.Fatal("native T D3 result requires one actual N:vout in the pinned effective live view")
		}
		compactOK(c.t, q.ExpectedView.Validate())
		payload, err := json.Marshal(nativeTD3ResultReq{1, c.instance, *q.ExpectedView, want.source.Hash.String(), want.source.Index})
		compactOK(c.t, err)
		code, headers, raw := read(c, http.MethodPost, payload)
		if code == http.StatusServiceUnavailable && len(raw) == 0 {
			return false // unavailable/changed, not a binding or spend verdict
		}
		if code != http.StatusOK || headers.Get("Content-Type") != "application/json" {
			c.t.Fatalf("native T D3 paired result query failed (HTTP %d)", code)
		}
		var a nativeTD3Result
		compactOK(c.t, json.Unmarshal(raw, &a))
		canonical, err := json.Marshal(a)
		compactOK(c.t, err)
		source := nativeTD3ResultSource{want.source.Hash.String(), want.source.Index, want.witness.String(), nativeTD3At,
			want.block.String(), 1, want.registration.Hash.String(), want.registration.Index}
		if !bytes.Equal(raw, canonical) || a.Version != 1 || a.View.Validate() != nil || !a.View.Equal(*q.ExpectedView) ||
			a.Source != source || a.Cut != want.cut || a.Target.TxID != want.target.Hash.String() || a.Target.Vout != want.target.Index {
			c.t.Fatal("effective native T D3 result moved its original source, actual BTC outpoint, saved cutoff or replay view")
		}
		if a.State == "awaiting_binding" {
			if bound || phase != "bound" || a.Target.Height != 0 || a.Target.Hash != "" || a.Target.Slot != 0 || a.Target.Pay != nil ||
				a.Assets == nil || len(a.Assets) != 0 || a.Spend != nil {
				c.t.Fatal("unproved D3 binding exposed backing/spend facts or replaced an already checked binding")
			}
			return false
		}
		if want.gas == nil || a.Target.Height != want.birth.Height || a.Target.Hash != want.birth.Hash || a.Target.Slot != want.birthSlot ||
			!bytes.Equal(a.Target.Pay, want.pay) || len(a.Assets) != 1 || a.Assets[0] != (nativeTD3ResultAsset{"gas", want.precision, want.gas.String()}) {
			c.t.Fatal("effective native T D3 reserved a different original BTC birth, payment lock or authenticated Gas balance")
		}
		if a.State == "reserved" {
			if a.Spend != nil {
				c.t.Fatal("unmatured native T D3 reservation has an effective spend")
			}
			bound = true
			return phase == "bound" && want.firstTx == (envelope.TxID{}) && want.child == (snhash.Hash{})
		}
		first := nativeTD3ResultSpend{want.first.Height, want.first.Hash, 1, want.firstTx.String(), 0}
		if !bound || phase == "bound" || want.firstTx == (envelope.TxID{}) || a.Spend == nil || *a.Spend != first {
			c.t.Fatal("native T D3 did not preserve the exact first native BTC spend position")
		}
		switch {
		case a.State == "pending" && phase == "pending" && want.child == (snhash.Hash{}):
			return true
		case a.State == "pending" && phase == "spent" && want.child != (snhash.Hash{}):
			return false // the child is visible, but no position may settle before the actual correction
		case a.State == "accepted" && phase == "spent" && want.child != (snhash.Hash{}):
			return true
		case a.State == "burned" && phase == "burned":
			return true
		default:
			c.t.Fatalf("unexpected native T D3 result %q at %q", a.State, phase)
			return false
		}
	}
}

func nativeTD3Wait(c *compactLive, btc indexapi.Frontier, h int, sn snhash.Hash, check func(indexapi.Query) bool) {
	c.t.Helper()
	var ready, passed bool
	var b, n indexapi.Frontier
	var bok, nok bool
	stage := "status"
	defer func() {
		if !passed {
			c.t.Logf("native D3 boundary: stage=%s ready=%t BTC=%v present=%t want=%v SN=%v present=%t want=%d/%s", stage, ready, b, bok, btc, n, nok, h, sn)
		}
	}()
	c.boundaryWait(func() bool {
		stage = "status"
		s, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		ready = s.Ready
		b, bok = s.LiveView.Tip(c.chain(0))
		n, nok = s.LiveView.Tip(c.chain(1))
		stage = "BTC/SN frontier"
		if !s.Ready || s.Identity.Instance != c.instance || !bok || !nok || b != btc || n.Height != int64(h) || n.Hash != sn.String() {
			return false
		}
		stage = "scoped predicate"
		q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
		if !check(q) {
			return false
		}
		stage = "view recheck"
		after, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		passed = after.Ready && after.LiveView.Equal(s.LiveView)
		return passed
	})
}

func nativeTD3Page(c *compactLive, q indexapi.Query, chain uint32, h uint64, hash string) (indexapi.CompactBlock, bool) {
	c.t.Helper()
	p, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: chain, Height: h, BlockHash: hash, Limit: indexapi.MaxItems})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return p, false
	}
	compactOK(c.t, err)
	if !p.Done || p.Chain != chain || p.Height != h || p.BlockHash != hash || !p.View.Equal(*q.ExpectedView) {
		c.t.Fatal("native T D3 did not get the exact scoped block outcome")
	}
	return p, true
}

func nativeTD3Pool(c *compactLive, page indexapi.CompactBlock, fee *big.Int, gasRef string) {
	c.t.Helper()
	if fee == nil || page.Fee != nil || page.TotalFee != fee.String() {
		c.t.Fatal("source/target protocol Gas did not settle in its exact canonical block", page.TotalFee, fee)
	}
	if page.Chain == c.chain(1) && (fee.Sign() != 0 || len(page.Actions) != 0) {
		c.t.Fatal("free native DeAnchor created a protocol fee or carrier action")
	}
}

func nativeTD3Input(c *compactLive, q indexapi.Query, ids []string, want []bool) bool {
	c.t.Helper()
	return nativeTD3InputOnChain(c, q, c.chain(0), ids, want)
}

func nativeTD3InputOnChain(c *compactLive, q indexapi.Query, chain uint32, ids []string, want []bool) bool {
	c.t.Helper()
	res, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: chain, IDs: ids})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if !res.View.Equal(*q.ExpectedView) || len(res.Items) != len(ids) || len(ids) != len(want) {
		c.t.Fatal("incomplete native T D3 BTC debit readback")
	}
	for i, item := range res.Items {
		if item.ID != ids[i] || item.Spent != want[i] || !want[i] && item.StableSpent {
			c.t.Fatal("native T D3 debited an incorrect or premature BTC outpoint", item.ID)
		}
	}
	return true
}

func nativeTD3Origin(c *compactLive, q indexapi.Query, o compactTOriginal, e chainindex.Evidence, gasRef string) bool {
	c.t.Helper()
	p, ok := nativeTD3Page(c, q, e.Chain, e.Height, e.Hash)
	if !ok {
		return false
	}
	pos, err := sutxo.BirthPosition(e.Height, 1)
	compactOK(c.t, err)
	if len(p.Actions) != 1 || p.Actions[0].TxID != o.original.Hash.String() || p.Actions[0].Position != strconv.FormatUint(pos, 10) ||
		!bytes.Equal(p.Actions[0].Envelope, o.payload) {
		c.t.Fatal("native T roundtrip changed or duplicated the settled Bitcoin original")
	}
	nativeTD3Pool(c, p, o.fee, gasRef)
	return nativeTD3Input(c, q, []string{o.bonded.String(), o.change.String(), o.original.String()}, []bool{true, false, false}) &&
		nativeTSourcePublications(c, q, o, indexapi.TransactionBlock{Height: e.Height, Hash: e.Hash}, p.Actions[0].Base)
}

func nativeTD3CheckBTC(c *compactLive, q indexapi.Query, genesis, gasRef string, first indexapi.Frontier,
	target, fund nativeTD3Coin, spent nativeTD3Spend, stage string) bool {
	c.t.Helper()
	p, ok := nativeTD3Page(c, q, c.chain(0), uint64(first.Height), first.Hash)
	if !ok {
		return false
	}
	accepted, burned := stage == "spent", stage == "burned"
	if accepted {
		pos, err := sutxo.BirthPosition(uint64(first.Height), 1)
		compactOK(c.t, err)
		if len(p.Actions) != 1 || p.Actions[0].Position != strconv.FormatUint(pos, 10) ||
			p.Actions[0].TxID != spent.virtual.String() || !bytes.Equal(p.Actions[0].Envelope, spent.payload) {
			c.t.Fatal("the exact previously pending BTC carrier did not settle once at its original slot")
		}
		nativeTD3Pool(c, p, spent.fee, gasRef)
	} else if len(p.Actions) != 0 || p.Fee != nil {
		c.t.Fatal("pending/burned native BTC spend cannot create an XAP successor or fee")
	}
	id := envelope.OutPoint{Hash: spent.tx.TxHash(), Index: 0}
	if !nativeFChangePresence(c, q, id, accepted) ||
		!nativeTD3Input(c, q, []string{target.id.String(), fund.id.String()}, []bool{accepted || burned, false}) {
		return false
	}
	if burned {
		return true // the typed D3 binding read separately proves the cause and first vin
	}
	request := indexapi.TransactionRequest{HostQuery: indexapi.HostQuery{Instance: c.instance, Chain: c.chain(0), Genesis: genesis},
		HostTxID: spent.tx.TxHash().String()}
	var res indexapi.TransactionResponse
	err := c.etHostedRead("/v1/xap/transaction", request, &res)
	if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrChanged) {
		return false
	}
	compactOK(c.t, err)
	compactOK(c.t, res.Validate(request))
	if res.View == nil || !res.View.Equal(*q.ExpectedView) {
		return false
	}
	want, reason := "pending", "awaiting_maturity"
	if accepted {
		want, reason = "accepted", ""
	}
	if res.HostState != "mined" || res.Block == nil || int64(res.Block.Height) != first.Height || res.Block.Hash != first.Hash ||
		res.XAPState != want || len(res.Actions) != 1 || res.Actions[0].Index != 2 || res.Actions[0].State != want ||
		res.Actions[0].Reason != reason || !bytes.Equal(res.Actions[0].Envelope, spent.payload) ||
		accepted && (res.Actions[0].TxID != spent.virtual.String() || !slices.Equal(res.Actions[0].Inputs, []string{target.id.String()}) ||
			!slices.Equal(res.Actions[0].SUTXOIDs, []string{id.String()})) {
		c.t.Fatal("native BTC receipt does not preserve the exact held carrier, single physical debit, and successor")
	}
	return true
}

type nativeTD3ArchiveOrigin struct {
	Host         string                                   `json:"host_txid"`
	Witness      string                                   `json:"wtxid"`
	Height       uint64                                   `json:"height"`
	Block        string                                   `json:"block_hash"`
	Parent       string                                   `json:"parent_hash"`
	Slot         uint32                                   `json:"tx_index"`
	Carrier      uint32                                   `json:"carrier_index"`
	Original     string                                   `json:"xap_txid"`
	Vout         uint32                                   `json:"xap_vout"`
	SourceSpends []snchain.DevBTCNativeMRegistrationSpend `json:"source_spends"`
}

type nativeTD3ArchiveBirth struct {
	TxID   string `json:"txid"`
	Vout   uint32 `json:"vout"`
	Height int32  `json:"height"`
	Block  string `json:"block_hash"`
	Parent string `json:"parent_hash"`
	Slot   uint32 `json:"tx_index"`
	Child  string `json:"child_hash"`
}

type nativeTD3Archive struct {
	Mode         string                 `json:"mode"`
	Universe     string                 `json:"universe"`
	Instance     string                 `json:"source_instance"`
	Genesis      string                 `json:"source_genesis"`
	Height       int32                  `json:"height"`
	Block        string                 `json:"block_hash"`
	Parent       string                 `json:"parent_hash"`
	Slot         uint32                 `json:"tx_index"`
	N            string                 `json:"txid"`
	W            string                 `json:"wtxid"`
	SHA256       string                 `json:"raw_sha256"`
	Origin       nativeTD3ArchiveOrigin `json:"origin"`
	Birth        nativeTD3ArchiveBirth  `json:"birth"`
	Confirmation string                 `json:"confirmation_block_hash"`
}

// The service's bounded read is private to the actual loopback node. This
// proves its commit marker and independent provenance, not effective BTC
// attachment; that evidence is deliberately read through a different hook.
func nativeTD3ReadArchive(c *compactLive, node *nativeMNode, o compactTOriginal, e chainindex.Evidence,
	full *snwire.NativeXAPFrame, p, b, r, reg, bridge, child snhash.Hash, raw []byte) {
	c.t.Helper()
	client, err := rpcclient.New(node.endpoint)
	compactOK(c.t, err)
	reader, ok := any(client).(interface {
		ReadNativeTBTCD3Archive(context.Context, rpcclient.NativeFArchiveQuery) ([]byte, error)
	})
	if !ok {
		c.t.Fatal("native T D3 requires the actual paired private node archive on this build")
	}
	data, err := reader.ReadNativeTBTCD3Archive(c.ctx, rpcclient.NativeFArchiveQuery{HostTxID: full.TxID().String(),
		SourceInstance: o.instance, SourceGenesis: e.Genesis, Universe: indexapi.Hex(o.universe)})
	compactOK(c.t, err)
	var got nativeTD3Archive
	compactOK(c.t, json.Unmarshal(data, &got))
	canonical, err := json.Marshal(got)
	compactOK(c.t, err)
	confirm := ""
	if child != (snhash.Hash{}) {
		confirm = child.String()
	}
	if !bytes.Equal(canonical, data) || got.Mode != "sn-native-t-btc-d3/h35/v1" || got.Universe != indexapi.Hex(o.universe) ||
		got.Instance != o.instance || got.Genesis != e.Genesis || got.Height != nativeTD3At || got.Block != b.String() || got.Parent != p.String() ||
		got.Slot != 1 || got.N != full.TxID().String() || got.W != full.WitnessID().String() || got.SHA256 != indexapi.Hex(sha256.Sum256(raw)) ||
		got.Confirmation != confirm || got.Birth != (nativeTD3ArchiveBirth{r.String(), 0, nativeMRegister, reg.String(), bridge.String(), 1, p.String()}) {
		c.t.Fatal("actual T D3 node archive changed N/W, R:0, h35 bytes or its genuine h36 confirmation")
	}
	x := got.Origin
	if x.Host != o.host.String() || x.Witness != o.witness.String() || x.Height != e.Height || x.Block != e.Hash || x.Parent != e.ParentHash ||
		x.Slot != 1 || x.Carrier != o.carrier || x.Original != o.original.Hash.String() || x.Vout != o.original.Index ||
		len(x.SourceSpends) != 1 || x.SourceSpends[0].TxID != o.bonded.Hash.String() || x.SourceSpends[0].Vout != o.bonded.Index {
		c.t.Fatal("actual T D3 archive did not retain exact H/W/P:1 and the single settled original bond")
	}
}

func nativeTD3CheckR(c *compactLive, node *nativeMNode, r snhash.Hash, live bool) {
	c.t.Helper()
	var out *snjson.GetTxOutResult
	issue := regtestRPCOutcome(c.t, node.endpoint, "gettxout", []any{r.String(), 0, false}, false, &out)
	if live {
		if issue == nil || issue.Code != int(snjson.ErrRPCUnimplemented) || issue.Message != "native XAP output is not available through legacy gettxout" {
			c.t.Fatal("actual native T R:0 is not live at the agreed node parent")
		}
	} else if issue != nil || out != nil {
		c.t.Fatal("actual native T R:0 remains spendable after its D3 departure")
	}
}

func nativeTD3Run(c *compactLive, mode string, observe nativeTD3Read, boot, core *nativeMNode, p *chainreader.SatoshiNetNativeTProfile,
	o compactTOriginal, e chainindex.Evidence, gasRef string, reg *snwire.MsgTx, bridge, regBlock, parent snhash.Hash,
	funds []nativeTD3Coin, report map[string]any) {
	c.t.Helper()
	if mode == "" || observe == nil || reg == nil || len(funds) != 2 {
		c.t.Fatal("missing the paired effective native T D3 fixture")
	}
	r := reg.TxHash()
	for _, node := range []*nativeMNode{boot, core} {
		nativeTD3CheckR(c, node, r, true)
	}
	older, hostFee := funds[0], funds[1]
	fresh := nativeTD3Fund(c, e.Genesis, false)[0]
	q := c.etQuery()
	cut, ok := q.ExpectedView.Tip(c.chain(0))
	snTip, snOK := q.ExpectedView.Tip(c.chain(1))
	priorMature := false
	for _, chain := range q.ExpectedView.Chains {
		if chain.Chain == c.chain(0) && chain.Mature.Height < cut.Height && chain.Stable.Height < cut.Height &&
			older.birth.Height <= chain.Mature.Height && hostFee.birth.Height <= chain.Mature.Height {
			priorMature = true
		}
	}
	if !ok || !snOK || snTip.Height != nativeMChild || snTip.Hash != parent.String() || cut != fresh.birth ||
		older.birth.Height >= cut.Height || !priorMature {
		c.t.Fatal("fresh and older D3 cases must select at the same latest processed BTC cut, not its finalized prefix")
	}
	nativeTD3ScanCut(c, e.Genesis, cut, older, fresh, hostFee)
	target := older
	if mode == "fresh" || mode == "burn" {
		target = fresh
	}
	if !nativeFChangePresence(c, q, target.id, false) || !nativeFChangePresence(c, q, hostFee.id, false) {
		c.t.Fatal("native T D3 pre-binding BTC view changed")
	}
	full, terms, fee := nativeTD3Full(c, mode, o, q, gasRef, reg, target)
	b, _ := nativeTControl(c, boot, 7, nativeTD3At, parent, r, snhash.Hash{}, full.FullBytes())
	_, stock, raw := nativeMSNBlock(c.t, boot, nativeTD3At, b.String())
	if stock.Header.PrevBlock != parent || len(stock.Transactions) != 2 || !snchain.IsCoinBaseTx(stock.Transactions[0]) {
		c.t.Fatal("native T D3 source is not an actual approved stock h35 block")
	}
	ctx := snwire.NativeXAPContext{Universe: o.universe, ExecChain: [2]byte{1, 2}}
	proof, err := snchain.VerifyNativeXAPTransparentBlock(raw,
		snwire.NativeXAPBlockRef{Context: ctx, Height: nativeTD3At, Hash: b, ParentHash: parent}, snwire.TxVersion,
		snwire.MaxBlockPayload, &snparams.RegressionNetParams)
	compactOK(c.t, err)
	dep := proof.Transactions[1]
	var archived bytes.Buffer
	compactOK(c.t, dep.Tx.Serialize(&archived))
	if dep.TxID != full.TxID() || dep.WitnessID != full.WitnessID() || !bytes.Equal(archived.Bytes(), full.FullBytes()) ||
		len(dep.Tx.TxIn) != 1 || dep.Tx.TxIn[0].PreviousOutPoint != (snwire.OutPoint{Hash: r, Index: 0}) ||
		len(dep.Tx.TxOut) != 1 || dep.Tx.TxOut[0].Value != 0 || reg.TxOut[0].Value != 0 {
		c.t.Fatal("actual h35 changed signed D3 bytes, sole R:0 debit, or zero native sats fee")
	}
	nativeTControl(c, core, 8, nativeTD3At, parent, r, b, raw)
	_, _, coreRaw := nativeMSNBlock(c.t, core, nativeTD3At, b.String())
	if !bytes.Equal(coreRaw, raw) {
		c.t.Fatal("independent Core did not commit the identical approved D3 block")
	}
	for _, node := range []*nativeMNode{boot, core} {
		nativeTD3ReadArchive(c, node, o, e, full, parent, b, r, regBlock, bridge, snhash.Hash{}, raw)
		nativeTD3CheckR(c, node, r, false)
		nativeTD3CheckR(c, node, full.TxID(), false) // the actual D3 TxOut is never an SN UTXO
	}
	want := nativeTD3Want{source: envelope.OutPoint{Hash: envelope.TxID(full.TxID()), Index: 0}, target: target.id,
		registration: envelope.OutPoint{Hash: envelope.TxID(r), Index: 0}, cut: cut, birth: target.birth, birthSlot: target.slot,
		block: b, witness: envelope.TxID(full.WitnessID()), precision: o.precision, pay: target.out().PkScript, gas: dep.Tx.TxOut[0].Assets[0].Amount.Value}
	nativeTD3Wait(c, cut, nativeTD3At, b, func(q indexapi.Query) bool {
		if !observe(c, q, want, "bound") || !nativeTD3Origin(c, q, o, e, gasRef) {
			return false
		}
		page, ok := nativeTD3Page(c, q, c.chain(1), nativeTD3At, b.String())
		if !ok {
			return false
		}
		nativeTD3Pool(c, page, fee, gasRef)
		return nativeFChangePresence(c, q, want.source, false) && nativeFChangePresence(c, q, want.registration, true) &&
			nativeTD3InputOnChain(c, q, c.chain(1), []string{want.registration.String()}, []bool{true}) &&
			nativeTD3Input(c, q, []string{target.id.String(), hostFee.id.String()}, []bool{false, false})
	})

	// Keep h36 absent through the very first BTC spend. For the fresh case,
	// also remove any independent BTC maturity concern without changing the
	// original binding cut: every new block is strictly after that frozen cut.
	btcDepth, err := asset.MintDepth(c.chain(0))
	compactOK(c.t, err)
	if btcDepth != nativeMBTCDepth {
		c.t.Fatal("unexpected fixture Bitcoin maturity depth")
	}
	extras := c.etGenerateBTC(int(btcDepth), c.mining)
	btcParent := cut.Hash
	for i, hash := range extras {
		e, txs := nativeMBTCBlock(c, e.Genesis, uint64(cut.Height)+uint64(i)+1, hash)
		if e.ParentHash != btcParent || len(txs) != 1 {
			c.t.Fatal("BTC D3 cutoff was not extended by its exact empty maturity chain")
		}
		btcParent = hash
	}
	preSpend := indexapi.Frontier{Height: cut.Height + int64(btcDepth), Hash: btcParent}
	nativeTD3Wait(c, preSpend, nativeTD3At, b, func(q indexapi.Query) bool { return observe(c, q, want, "bound") })
	burn := mode == "burn"
	spent := nativeTD3SpendBTC(c, target, hostFee, terms, want.gas, burn)
	actual := spent.tx.TxHash().String()
	c.etBroadcast(c.chain(0), spent.raw, actual)
	if burn {
		var pool []string
		regtestRPC(c.t, c.btc, "getrawmempool", []any{}, false, &pool)
		if !slices.Contains(pool, actual) {
			c.t.Fatal("native BTC burn comparison was not actually published to the ordinary mempool")
		}
		nativeTD3Wait(c, preSpend, nativeTD3At, b, func(q indexapi.Query) bool {
			return observe(c, q, want, "bound") &&
				nativeTD3Input(c, q, []string{target.id.String(), hostFee.id.String()}, []bool{false, false})
		})
	}
	firstHash := c.mineBTC(actual)
	first := indexapi.Frontier{Height: preSpend.Height + 1, Hash: firstHash}
	want.first, want.firstTx = first, spent.tx.TxHash()
	checkRaw := func() {
		e, txs := nativeMBTCBlock(c, e.Genesis, uint64(first.Height), first.Hash)
		if e.ParentHash != btcParent || len(txs) != 2 || txs[1].TxHash() != spent.tx.TxHash() ||
			txs[1].WitnessHash() != spent.tx.WitnessHash() || len(txs[1].TxIn) != 2 ||
			txs[1].TxIn[0].PreviousOutPoint != target.id || txs[1].TxIn[1].PreviousOutPoint != hostFee.id {
			c.t.Fatal("exact first BTC destination transaction changed at its canonical slot")
		}
		var raw bytes.Buffer
		compactOK(c.t, txs[1].Serialize(&raw))
		if !bytes.Equal(raw.Bytes(), spent.raw) {
			c.t.Fatal("first BTC re-spend raw bytes are not the two ordinary signed inputs")
		}
	}
	checkRaw()
	before, after := "pending", "spent"
	if burn {
		before, after = "burned", "burned"
	}
	nativeTD3Wait(c, first, nativeTD3At, b, func(q indexapi.Query) bool {
		return observe(c, q, want, before) && nativeTD3CheckBTC(c, q, e.Genesis, gasRef, first, target, hostFee, spent, before)
	})
	child := nativeTPlain(c, boot, core, p, nativeTD3Next, b, full.TxID())
	want.child = child
	for _, node := range []*nativeMNode{boot, core} {
		nativeTD3ReadArchive(c, node, o, e, full, parent, b, r, regBlock, bridge, child, raw)
	}
	checkRaw()
	nativeTD3Wait(c, first, nativeTD3Next, child, func(q indexapi.Query) bool {
		if !observe(c, q, want, after) || !nativeTD3CheckBTC(c, q, e.Genesis, gasRef, first, target, hostFee, spent, after) ||
			!nativeTD3Origin(c, q, o, e, gasRef) {
			return false
		}
		pg, ok := nativeTD3Page(c, q, c.chain(1), nativeTD3At, b.String())
		if !ok {
			return false
		}
		nativeTD3Pool(c, pg, fee, gasRef)
		return true
	})
	report["d3_case"], report["native_d3"], report["native_d3_witness"] = mode, want.source.String(), full.WitnessID().String()
	report["native_d3_block"], report["native_d3_child"] = b.String(), child.String()
	report["btc_d3_target"], report["btc_binding_cut"], report["btc_target_birth"] = target.id.String(), cut, target.birth
	report["satoshinet_d3_fee"], report["satoshinet_d3_host_fee_sat"] = fee.String(), 0
	report["btc_first_host"], report["btc_first_block"] = actual, first
	report["btc_first_host_fee_sat"], report["btc_first_outcome"] = compactETFeeSat, after
	if !burn {
		report["btc_first_xap_fee"], report["btc_first_physical_payout"] = spent.fee.String(), actual+":0"
	}
}
