//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	btcscript "github.com/btcsuite/btcd/txscript"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	assetcommon "github.com/sat20-labs/indexer/common"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snbtcec "github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	ethraw "github.com/sat20-labs/xap-indexer/indexer/ethereum"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

const ethSNChain = uint32(envelope.Ethereum)<<8 | uint32(envelope.Regtest)

type ethSNSeed struct {
	boot, core    *nativeMNode
	bootstrap     snbtcec.SerializedKey
	h32, h33, h34 snhash.Hash
	btc           chainindex.Evidence
	old           compactBTCETHOriginal
	deploy        string // actual canonical BTC DEPLOY H from this same owned history
	gas           asset.Ref
	src           *ethraw.RawIndex // actual owned Geth raw and prestate reader
}

type ethSNHost struct {
	hash, parent string // canonical display order; Ethereum H already commits its signature
	block        indexapi.TransactionBlock
	slot         uint32
	raw, input   []byte
	wei          *big.Int
}

type ethSNClaim struct {
	seed           ethSNSeed
	mint, transfer ethSNHost
	mintFee, fee   *big.Int
	inputs         [2]envelope.OutPoint // exact paid MINT P0 business and P1 Gas, in signed order
	original       envelope.OutPoint    // source provenance only, never another spendable output
	r              snhash.Hash
	base           []byte
	lock           []byte
	basket         snwire.TxAssets
	b35, b36       snhash.Hash
	depth          indexapi.Frontier
}

type ethSNPhase uint8

const (
	ethSNRegistered     ethSNPhase = iota + 1 // actual archived R, no direct child
	ethSNSourceImmature                       // actual R+1; authenticated source and specifically awaiting ETH maturity
	ethSNReady                                // actual R+1 and the observed exact ETH H+128
)

// Only a future explicit paired owner may provide these actual capabilities.
// There is no Test or initializer here, and no mocked outcome or assumed RPC.
// The observer must attest the real typed R:0 and native archive, not a
// synthetic alias or an absent legacy form interpreted as spendability. At
// ethSNSourceImmature it must verify the admitted source/child and the actual
// held H+127 depth; an unverified or missing source is not this phase.
type ethSNPair struct {
	register func(*compactLive, ethSNClaim) snhash.Hash
	child    func(*compactLive, ethSNClaim) snhash.Hash
	observe  func(*compactLive, indexapi.Query, ethSNClaim, ethSNPhase) bool
}

func ethSNCheckSeed(c *compactLive, in ethSNSeed) ethcommon.Address {
	c.t.Helper()
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	o := in.old
	if !status.Ready || status.Identity.Instance != o.instance || o.instance != c.instance ||
		status.Identity.Universe != indexapi.Hex(o.universe) || len(status.Identity.Hosts) != 3 || len(status.Identity.Relations) != 1 ||
		c.chain(0) != 2 || c.chain(1) != 258 || c.chain(2) != ethSNChain || c.ethID.ChainID != "0x539" ||
		in.btc.Chain != c.chain(0) || o.ethGas == nil || o.ethGas.Cmp(big.NewInt(100)) != 0 || c.sn != in.boot.endpoint {
		c.t.Fatal("ETH to SN must continue one actual BTC/SN/Geth source instance, not a stand-alone ETH fixture")
	}
	genesis := *snparams.RegressionNetParams.GenesisHash
	for i, h := range status.Identity.Hosts {
		if h.Chain != c.chain(byte(i)) || h.Network != "regtest" || h.Genesis != [3]string{in.btc.Genesis, genesis.String(), strings.TrimPrefix(c.ethID.Genesis, "0x")}[i] ||
			h.StartHeight != [3]uint64{109, nativeMBridge, 1}[i] {
			c.t.Fatal("ETH to SN must use exact actual three-host genesis and stock activation")
		}
	}
	r, err := o.registration() // genuine old metadata only; do not use an intermediate SN UTXO.
	compactOK(c.t, err)
	var rb bytes.Buffer
	compactOK(c.t, r.Serialize(&rb))
	var original, child []byte
	for i, n := range []*nativeMNode{in.boot, in.core} {
		_, _, raw := nativeMSNBlock(c.t, n, nativeMRegister, in.h33.String())
		_, _, nextRaw := nativeMSNBlock(c.t, n, nativeMChild, in.h34.String())
		if i == 0 {
			original, child = raw, nextRaw
		} else if !bytes.Equal(original, raw) || !bytes.Equal(child, nextRaw) {
			c.t.Fatal("Bootstrap and Core did not retain the exact same old BTC→ETH history")
		}
		var got snchain.DevXAPCombinedRegistrationRead
		regtestRPC(c.t, n.endpoint, "getxapcombinedregistration", []any{o.hostID.String()}, false, &got)
		row := got.Registration
		if row == nil || got.TipHeight != nativeMChild || got.TipHash != in.h34.String() || row.OriginHostTxID != o.hostID.String() ||
			row.OriginWTxID != o.witness.String() || row.OriginBlockHash != in.btc.Hash || uint64(row.OriginHeight) != in.btc.Height ||
			row.OriginTxIndex != 1 || row.XAPTxID != o.imported.Hash.String() || row.XAPVout != o.imported.Index ||
			row.RegistrationTxID != r.TxHash().String() || row.RegistrationBlockHash != in.h33.String() ||
			row.RegistrationHeight != nativeMRegister || row.RegistrationTxIndex != 1 || row.ConfirmationBlockHash != in.h34.String() ||
			row.PayScript != hex.EncodeToString(o.ethLock) || row.Universe != indexapi.Hex(o.universe) {
			c.t.Fatal("old BTC→ETH receipt is not the real agreed stock h33 metadata and h34 child")
		}
		var noUTXO *any
		regtestRPC(c.t, n.endpoint, "gettxout", []any{r.TxHash().String(), 0, false}, false, &noUTXO)
		if noUTXO != nil {
			c.t.Fatal("old BTC→ETH metadata created an intermediate SatoshiNet UTXO")
		}
	}
	b, err := chainreader.VerifySatoshiNetRegtestFinalPOSV2(original, nativeMRegister, genesis, in.h33, in.h32, in.bootstrap)
	compactOK(c.t, err)
	confirm, err := chainreader.VerifySatoshiNetRegtestFinalPOSV2(child, nativeMChild, genesis, in.h34, in.h33, in.bootstrap)
	compactOK(c.t, err)
	if len(b.Transactions) != 2 || !snchain.IsCoinBaseTx(b.Transactions[0]) || len(confirm.Transactions) != 1 || !snchain.IsCoinBaseTx(confirm.Transactions[0]) {
		c.t.Fatal("actual old R and its genuine stock child have unexpected transaction slots")
	}
	var got bytes.Buffer
	compactOK(c.t, b.Transactions[1].Serialize(&got))
	if !bytes.Equal(got.Bytes(), rb.Bytes()) {
		c.t.Fatal("stock old R differs from the exact registered BTC→ETH metadata bytes")
	}
	btc, txs := nativeMBTCBlock(c, in.btc.Genesis, in.btc.Height, in.btc.Hash)
	if btc.ParentHash != in.btc.ParentHash || len(txs) != 2 || txs[1].TxHash() != o.hostID || txs[1].WitnessHash() != o.witness {
		c.t.Fatal("old BTC H/W is not the actual full transaction in the original slot")
	}
	var btcRaw bytes.Buffer
	compactOK(c.t, txs[1].Serialize(&btcRaw))
	if !bytes.Equal(btcRaw.Bytes(), o.raw) || c.tip(0) < btc.Height+nativeMBTCDepth {
		c.t.Fatal("old imported Gas lacks its original Bitcoin bytes and mature ancestry")
	}
	accepted, err := c.etBTCMixedStatus(o)
	compactOK(c.t, err)
	c.etETHOriginal(o, accepted, 1) // also checks no original BTC double debit and authentic live imported Gas
	a, err := c.ethWallet.GetEthereumAddress()
	compactOK(c.t, err)
	if !ethcommon.IsHexAddress(a) || ethcommon.HexToAddress(a) != ethcommon.HexToAddress(c.ethAddress) || ethcommon.HexToAddress(a) == (ethcommon.Address{}) ||
		!bytes.Equal(o.ethLock, append([]byte{1}, ethcommon.HexToAddress(a).Bytes()...)) {
		c.t.Fatal("actual EOA wallet does not own the old imported Gas")
	}
	return ethcommon.HexToAddress(a)
}

// No "missing means zero" issuance. Check the complete small, isolated
// effective ETH prefix and the actual canonical BTC deployment original.
func ethSNDeploy(c *compactLive, in ethSNSeed, q indexapi.Query) txcore.EthereumPublicMintDeployment {
	c.t.Helper()
	b := c.etAccepted(c.chain(0), in.deploy)
	if b.View == nil || !b.View.Equal(*q.ExpectedView) || b.Block == nil {
		c.t.Fatal("ETH→SN needs the genuine same-cut BTC DEPLOY")
	}
	p, err := indexapi.ParseTxID(b.Actions[0].TxID)
	compactOK(c.t, err)
	d, err := c.client.ReadBTCPublicDeployment(c.ctx, q, p, c.network)
	compactOK(c.t, err)
	if d.Origin.HostTxID != in.deploy || d.Origin.Block != *b.Block || d.Origin.Chain != c.chain(0) || !d.Origin.View.Equal(*q.ExpectedView) ||
		d.Terms.MintChain != ethSNChain || d.Terms.SelfMint || d.Terms.MintWindow || d.Terms.Precision != 2 ||
		d.Terms.Supply.Cmp(big.NewInt(250)) != 0 || d.Terms.MintAmount.Cmp(big.NewInt(125)) != 0 {
		c.t.Fatal("actual BTC public terms do not match the fixture's 250 cap and 125 ETH batch")
	}
	btc, ok := q.ExpectedView.Tip(c.chain(0))
	if !ok || btc.Height < int64(d.Origin.Block.Height)+nativeMBTCDepth {
		c.t.Fatal("actual held BTC DEPLOY has not reached its own +6")
	}
	e, _ := nativeMBTCBlock(c, in.btc.Genesis, d.Origin.Block.Height, d.Origin.Block.Hash)
	tx, err := chainreader.BitcoinTxAt(e, d.TxIndex, in.deploy)
	compactOK(c.t, err)
	detached, payload, err := txcore.ReadBTCPublicDeploy(tx, b.Actions[0].Index, c.network.Policy.Instance(), tx.TxHash(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	actual := detached.Terms()
	if !bytes.Equal(payload, b.Actions[0].Envelope) || actual.Ticker != d.Terms.Ticker || actual.Precision != d.Terms.Precision ||
		actual.MintChain != d.Terms.MintChain || actual.SelfMint || actual.MintWindow || actual.Supply.Cmp(d.Terms.Supply) != 0 ||
		actual.MintAmount.Cmp(d.Terms.MintAmount) != 0 {
		c.t.Fatal("accepted BTC deployment did not match the authenticated native raw carrier")
	}
	eth, ok := q.ExpectedView.Tip(ethSNChain)
	if !ok || eth.Height < 1 || eth.Height > 32 {
		c.t.Fatal("ETH→SN must start from the bounded fresh three-host history")
	}
	for h := uint64(1); h <= uint64(eth.Height); h++ {
		var block struct{ Hash string }
		regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", h), false}, false, &block)
		page, ok := nativeTD3Page(c, q, ethSNChain, h, strings.TrimPrefix(block.Hash, "0x"))
		if !ok {
			c.t.Fatal("ETH→SN prior issuance evidence moved")
		}
		for _, a := range page.Actions {
			env, err := envelope.Decode(a.Envelope, c.network.Budget.Bytes)
			compactOK(c.t, err)
			if env.Operation == envelope.Mint {
				c.t.Fatal("this named ETH→SN fixture requires the first actual paid ETH MINT")
			}
		}
	}
	return txcore.EthereumPublicMintDeployment{Host: txcore.NativeDeployment{HostChain: c.chain(0), HostTxID: in.deploy},
		Terms: d.Terms, Issued: new(big.Int)}
}

func ethSNPost(c *compactLive, q indexapi.Query, unsigned *ethtypes.Transaction, who ethcommon.Address) ethSNHost {
	c.t.Helper()
	chainID := big.NewInt(1337)
	intent, err := unsigned.MarshalBinary()
	compactOK(c.t, err)
	raw, err := c.ethWallet.SignEthereumTransaction(walletcommon.EthereumSignRequest{UnsignedTransaction: intent,
		ChainID: chainID, From: who.Hex(), MaxFeeWei: big.NewInt(etLocalTMaxFee)})
	compactOK(c.t, err)
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	canonical, err := signed.MarshalBinary()
	compactOK(c.t, err)
	signer := ethtypes.NewLondonSigner(chainID)
	from, err := ethtypes.Sender(signer, &signed)
	compactOK(c.t, err)
	if from != who || signed.To() == nil || *signed.To() != who || signed.ChainId().Cmp(chainID) != 0 ||
		signed.Type() != ethtypes.DynamicFeeTxType || signed.Value().Sign() != 0 || signer.Hash(&signed) != signer.Hash(unsigned) ||
		!bytes.Equal(raw, canonical) || !bytes.Equal(signed.Data(), unsigned.Data()) || !c.etQuery().ExpectedView.Equal(*q.ExpectedView) {
		c.t.Fatal("actual ETH EOA self-signature does not cover the pinned source calldata and transaction purpose")
	}
	var h string
	regtestRPC(c.t, c.eth, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(raw)}, false, &h)
	if h != signed.Hash().Hex() {
		c.t.Fatal("Geth did not accept the exact signed original Ethereum H")
	}
	block, parent, slot, wei := c.etLocalTNative(h, raw)
	old, ok := q.ExpectedView.Tip(ethSNChain)
	if !ok || int64(block.Height) != old.Height+1 || parent != old.Hash {
		c.t.Fatal("ETH original must be in its real immediate next canonical block")
	}
	return ethSNHost{hash: strings.TrimPrefix(h, "0x"), parent: parent, block: block, slot: slot, raw: raw,
		input: bytes.Clone(signed.Data()), wei: wei}
}

func ethSNHostProof(c *compactLive, src *ethraw.RawIndex, h ethSNHost) (chainindex.Evidence, chainindex.CarrierQuery) {
	c.t.Helper()
	compactOK(c.t, src.SyncTo(c.ctx, h.block.Height))
	e, err := src.XAPRawEvidence(c.ctx, chainindex.EvidenceRequest{Height: h.block.Height, BlockHash: h.block.Hash})
	compactOK(c.t, err)
	at := chainindex.CarrierQuery{Height: h.block.Height, BlockHash: h.block.Hash, TxIndex: h.slot, CarrierIndex: 0}
	if e.Chain != ethSNChain || "0x"+e.Genesis != c.ethID.Genesis || e.ParentHash != h.parent || e.Hash != h.block.Hash || e.Height != h.block.Height {
		c.t.Fatal("ETH host evidence no longer pins the exact original canonical ancestry")
	}
	var block ethtypes.Block
	compactOK(c.t, rlp.DecodeBytes(e.Block, &block))
	if int(h.slot) >= len(block.Transactions()) || int(h.slot) >= len(e.Receipts) {
		c.t.Fatal("actual Ethereum transaction/receipt slot is absent")
	}
	native := block.Transactions()[h.slot]
	raw, err := native.MarshalBinary()
	compactOK(c.t, err)
	var r, prev ethtypes.Receipt
	compactOK(c.t, r.UnmarshalBinary(e.Receipts[h.slot]))
	if h.slot > 0 {
		compactOK(c.t, prev.UnmarshalBinary(e.Receipts[h.slot-1]))
	}
	base := block.BaseFee()
	if native.Hash().Hex() != "0x"+h.hash || !bytes.Equal(raw, h.raw) || !bytes.Equal(native.Data(), h.input) || base == nil ||
		r.Status != ethtypes.ReceiptStatusSuccessful || r.CumulativeGasUsed <= prev.CumulativeGasUsed {
		c.t.Fatal("actual Ethereum fee requires its exact signed block and original successful receipt")
	}
	price := new(big.Int).Add(base, native.GasTipCap())
	if price.Cmp(native.GasFeeCap()) > 0 {
		price = native.GasFeeCap()
	}
	wei := new(big.Int).Mul(price, new(big.Int).SetUint64(r.CumulativeGasUsed-prev.CumulativeGasUsed))
	if wei.Sign() <= 0 || wei.Cmp(h.wei) != 0 {
		c.t.Fatal("actual EIP-1559 wei fee and exact successful receipt disagree")
	}
	return e, at
}

func ethSNMint(c *compactLive, in ethSNSeed, q indexapi.Query, a ethcommon.Address, d txcore.EthereumPublicMintDeployment,
	v txcore.View) (ethSNHost, ethraw.PaidMintTerms, []txcore.SemiPrevious) {
	c.t.Helper()
	ox := in.old
	gas := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: ethSNChain, PublicCondition: ox.ethLock,
		PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: ox.ethGas}}}
	prior := txcore.SemiPrevious{ID: ox.imported, Context: c.network.Policy.Instance(), Num: ox.imported.Index, Output: gas}
	ids := []envelope.OutPoint{prior.ID}
	record := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: ethSNChain, Entries: 1}
	fee, err := v.Policy.QuoteTiered(envelope.Mint, ethSNChain, v.Height, ids, compactBTCETHFeeInput(prior), []txcore.TieredFeeRecord{record, record}, new(big.Int))
	compactOK(c.t, err)
	change := gas
	change.PublicAssets = []txcore.TieredPublicAsset{{Ticker: "gas", Amount: new(big.Int).Sub(ox.ethGas, fee)}}
	if fee.Cmp(big.NewInt(10)) != 0 || change.PublicAssets[0].Amount.Cmp(big.NewInt(90)) != 0 {
		c.t.Fatal("first actual ETH paid MINT XAP quote should be 10 with 90 Gas change")
	}
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{a.Hex(), "pending"}, false, &nonce)
	u, err := xapsdk.BuildEthereumPaidMint(v.Context, big.NewInt(1337), a.Hex(), d.Terms.Ticker, ids, &change,
		xapsdk.EthereumFeeBudget{Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9),
			MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: big.NewInt(etLocalTMaxFee)}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	h := ethSNPost(c, q, u, a)
	e, at := ethSNHostProof(c, in.src, h)
	m, err := in.src.VerifyRegtestMintRecipient(c.ctx, e, at, h.hash, c.network.Budget.Bytes)
	compactOK(c.t, err)
	v.Height = h.block.Height
	checked, err := m.CheckPublicPaidMintTerms(v, d, []ethraw.PaidMintPrevious{{Record: prior,
		Lock: ethraw.AcceptedEOALock{OutPoint: prior.ID, SpendContext: v.Context, Tier: txcore.TierTransparent, Address: a}}}, c.network.Budget)
	compactOK(c.t, err)
	minted, back := checked.Minted(), checked.Change()
	if m.Sender() != a || m.Recipient() != a || !bytes.Equal(m.Calldata(), h.input) || checked.Deployment() != d.Host ||
		checked.Issued().Cmp(big.NewInt(125)) != 0 || checked.Fee().Cmp(fee) != 0 || !slices.Equal(checked.Inputs(), ids) ||
		minted.Recipient != a || minted.Ticker != d.Terms.Ticker || minted.Amount.Cmp(big.NewInt(125)) != 0 ||
		minted.ID.Index != 0 || !bytes.Equal(minted.PublicCondition, ox.ethLock) || back == nil || back.ID.Index != 1 || back.ID.Hash != minted.ID.Hash ||
		!bytes.Equal(back.Output.PublicCondition, ox.ethLock) || len(back.Output.PublicAssets) != 1 ||
		back.Output.PublicAssets[0].Ticker != "gas" || back.Output.PublicAssets[0].Amount.Cmp(big.NewInt(90)) != 0 {
		c.t.Fatal("the actual same-EOA paid MINT did not create its exact two canonical Ethereum T payouts")
	}
	c.waitHeads()
	c.boundaryWait(func() bool {
		visible, err := c.client.TransactionStatus(c.ctx, ethSNChain, h.hash)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if visible.XAPState == "rejected" || visible.XAPState == "mixed" {
			c.t.Fatal("the actual signed same-owner paid MINT did not settle")
		}
		return visible.XAPState == "accepted"
	})
	c.etMintOutcome(ox, d.Terms, "0x"+h.hash, checked.TxID().String(), h.block.Hash, fee)
	return h, checked, []txcore.SemiPrevious{
		{ID: minted.ID, Context: v.Context, Num: 0, Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: ethSNChain,
			PublicCondition: minted.PublicCondition, PublicAssets: []txcore.TieredPublicAsset{{Ticker: minted.Ticker, Amount: minted.Amount}}}},
		{ID: back.ID, Context: v.Context, Num: 1, Output: back.Output},
	}
}

func ethSNExport(c *compactLive, in ethSNSeed, q indexapi.Query, a ethcommon.Address, d txcore.EthereumPublicMintDeployment,
	v txcore.View, mint ethSNHost, checked ethraw.PaidMintTerms, previous []txcore.SemiPrevious) ethSNClaim {
	c.t.Helper()
	if len(previous) != 2 || previous[0].ID != checked.Minted().ID || previous[1].ID != checked.Change().ID ||
		previous[0].Output.SpendChain != ethSNChain || previous[1].Output.SpendChain != ethSNChain ||
		previous[0].ID == in.old.imported || previous[1].ID == in.old.imported {
		c.t.Fatal("ETH export needs only original same-ETH Pmint:0 business and Pmint:1 Gas in that order")
	}
	ids := []envelope.OutPoint{previous[0].ID, previous[1].ID}
	c.etLocalTSpent(q, ids, []bool{false, false})
	for i, id := range ids {
		p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id.String()})
		compactOK(c.t, err)
		if p.Chain != ethSNChain || !p.View.Equal(*q.ExpectedView) || !p.Current || p.System || p.HostTxID != mint.hash || p.Output != uint32(i) ||
			p.Block != mint.block || p.TxID != checked.TxID().String() || !bytes.Equal(p.Envelope, mint.input) {
			c.t.Fatal("ETH export input is not the exact current accepted paid MINT output")
		}
	}
	record := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: ethSNChain, Entries: 1}
	sn := c.chain(1)
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, ethSNChain, v.Height, ids, etLocalTFeeInputs{ids[0]: record, ids[1]: record},
		[]txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 2}}, new(big.Int))
	compactOK(c.t, err)
	nativeGas := new(big.Int).Sub(previous[1].Output.PublicAssets[0].Amount, fee)
	if fee.Cmp(big.NewInt(7)) != 0 || nativeGas.Cmp(big.NewInt(83)) != 0 {
		c.t.Fatal("ETH export must charge exactly seven XAP Gas and carry the actual 83-unit change")
	}
	key := c.root.GetPubKeyByIndex(4)
	if key == nil {
		c.t.Fatal("ETH export needs the actual owned SatoshiNet recipient")
	}
	lock, err := satwallet.GetP2TRpkScript(key)
	compactOK(c.t, err)
	if !btcscript.IsPayToTaproot(lock) {
		c.t.Fatal("ETH→SN target is not the actual native P2TR output")
	}
	basket := []txcore.TieredPublicAsset{{Ticker: "gas", Amount: nativeGas}, {Ticker: d.Terms.Ticker, Amount: checked.Minted().Amount}}
	slices.SortFunc(basket, func(a, b txcore.TieredPublicAsset) int { return strings.Compare(a.Ticker, b.Ticker) })
	refs := []envelope.TxIn{{PreviousOutPoint: envelope.NewLongRef(ids[0]), Sequence: ^uint32(0)},
		{PreviousOutPoint: envelope.NewLongRef(ids[1]), Sequence: ^uint32(0)}}
	packed, err := txcore.EncodeTieredTransfer(txcore.TieredTransfer{Context: v.Context, Inputs: refs, Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: lock, PublicAssets: basket}}}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	data, err := envelope.Encode(envelope.Envelope{Operation: envelope.Transfer, Data: packed}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{a.Hex(), "pending"}, false, &nonce)
	u := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1337), Nonce: ethQuantity(c.t, nonce), Gas: 250000,
		GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &a, Value: new(big.Int), Data: data})
	h := ethSNPost(c, q, u, a)
	if h.block.Height != mint.block.Height+1 || h.parent != mint.block.Hash {
		c.t.Fatal("ETH export must be in the actual next block after the same-EOA paid MINT")
	}
	e, at := ethSNHostProof(c, in.src, h)
	md, _ := ethSNHostProof(c, in.src, mint)
	prior, err := ethraw.VerifyRawEvidence(md)
	compactOK(c.t, err)
	current, err := ethraw.VerifyRawEvidence(e)
	compactOK(c.t, err)
	if len(prior.Transactions) == 0 || prior.Transactions[len(prior.Transactions)-1].TxID != mint.hash ||
		len(current.Transactions) == 0 || current.Transactions[0].TxID != h.hash {
		c.t.Fatal("MINT must be the actual last XAP carrier and export the first in its literal next block")
	}
	verified, err := in.src.VerifyRegtestTransparentSNRegistrationSender(c.ctx, e, at, v.Context, h.hash, c.network.Budget.Bytes)
	compactOK(c.t, err)
	v.Height = h.block.Height
	terms, err := verified.PreflightTerms(v, previous, c.network.Budget)
	compactOK(c.t, err)
	if !verified.MatchesOriginal(e, at, v.Context, h.hash, h.input) || !slices.Equal(verified.Inputs(), ids) ||
		terms.Target.Hash == (envelope.TxID{}) || terms.Target.Hash.String() == h.hash || terms.Target.Index != 0 || terms.Fee.Cmp(fee) != 0 ||
		terms.Descriptor.Tier != txcore.TierTransparent || terms.Descriptor.SpendChain != sn ||
		!bytes.Equal(terms.Descriptor.PublicCondition, lock) || len(terms.Descriptor.PublicAssets) != len(basket) {
		c.t.Fatal("authenticated signed Ethereum H does not have the exact fee7/one SN output/P:0 provenance")
	}
	assets := make(snwire.TxAssets, len(basket))
	for i, want := range basket {
		actual := terms.Descriptor.PublicAssets[i]
		price := d.Terms.Precision
		if want.Ticker == "gas" {
			price = v.NativeAssets["gas"].Precision
		}
		if actual.Ticker != want.Ticker || actual.Amount.Cmp(want.Amount) != 0 {
			c.t.Fatal("actual ETH export changed the strictly ordered accepted basket")
		}
		assets[i] = snwire.AssetInfo{Name: snwire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: actual.Ticker},
			Amount: assetcommon.Decimal{Precision: int(price), Value: new(big.Int).Set(actual.Amount)}}
	}
	loc, err := hex.DecodeString(h.hash) // stock ASCEND origin uses display order
	compactOK(c.t, err)
	ascend, err := sncommon.EncodePureXAPAscendScript(append([]byte{envelope.Ethereum, envelope.Regtest}, loc...))
	compactOK(c.t, err)
	sctx := snwire.NativeXAPContext{Universe: in.old.universe, ExecChain: [2]byte{1, 2}}
	_, base, err := snwire.NewNativeXAPETHInboundTBase(sctx, snwire.TxVersion, ascend, lock, assets, snchain.MaxBlockBaseSize)
	compactOK(c.t, err)
	parsed, canonical, err := snwire.ParseNativeXAPETHInboundTBase(base.FullBytes(), sctx, snwire.TxVersion, snchain.MaxBlockBaseSize)
	compactOK(c.t, err)
	if canonical.TxID() != base.TxID() || canonical.TxID() != canonical.WitnessID() || len(parsed.TxOut) != 1 ||
		parsed.TxOut[0].Value != 0 || parsed.TxOut[0].SAssets != nil || !bytes.Equal(parsed.TxOut[0].PkScript, lock) ||
		canonical.TxID().String() == terms.Target.Hash.String() || canonical.TxID().String() == h.hash ||
		!bytes.Equal(parsed.TxIn[0].SignatureScript, ascend) {
		c.t.Fatal("detached real ETH 00 FE Anchor changed the canonical source or tried to reuse its original P:0")
	}
	return ethSNClaim{seed: in, mint: mint, transfer: h, mintFee: checked.Fee(), fee: fee,
		inputs: [2]envelope.OutPoint{ids[0], ids[1]}, original: terms.Target, r: canonical.TxID(), base: bytes.Clone(base.FullBytes()),
		lock: lock, basket: assets}
}

// h35 is accepted and committed independently by both stock nodes; h36 is
// a real approved ordinary direct child, never a fabricated confirmation
// hint. The paired opener still owns durable archive and effective status.
func ethSNSNBlock(c *compactLive, claim ethSNClaim, child bool) {
	c.t.Helper()
	in := claim.seed
	genesis := *snparams.RegressionNetParams.GenesisHash
	var saved []byte
	for idx, n := range []*nativeMNode{in.boot, in.core} {
		h, b := nativeMSpendBlock, claim.b35
		if child {
			h, b = nativeMSpendBlock+1, claim.b36
		}
		_, _, raw := nativeMSNBlock(c.t, n, h, b.String())
		if idx == 0 {
			saved = raw
		} else if !bytes.Equal(saved, raw) {
			c.t.Fatal("Core did not retain the identical approved ETH registration history")
		}
		if child {
			block, err := chainreader.VerifySatoshiNetRegtestFinalPOSV2(raw, uint64(h), genesis, b, claim.b35, in.bootstrap)
			compactOK(c.t, err)
			if len(block.Transactions) != 1 || !snchain.IsCoinBaseTx(block.Transactions[0]) {
				c.t.Fatal("ETH registration successor is not the actual approved pure h36 child")
			}
			continue
		}
		sctx := snwire.NativeXAPContext{Universe: in.old.universe, ExecChain: [2]byte{1, 2}}
		block, err := snchain.VerifyNativeXAPTransparentBlock(raw, snwire.NativeXAPBlockRef{Context: sctx,
			Height: nativeMSpendBlock, Hash: b, ParentHash: in.h34}, snwire.TxVersion, snwire.MaxBlockPayload, &snparams.RegressionNetParams)
		compactOK(c.t, err)
		if len(block.Transactions) != 2 || block.Transactions[1].TxID != claim.r || block.Transactions[1].WitnessID != claim.r {
			c.t.Fatal("actual h35 lost the literal witnessless native ETH Anchor at slot one")
		}
		var base bytes.Buffer
		compactOK(c.t, block.Transactions[1].Tx.Serialize(&base))
		if !bytes.Equal(base.Bytes(), claim.base) {
			c.t.Fatal("approved h35 changed the exact signed ETH source projection and R:0")
		}
		coinbase := block.Transactions[0].Tx
		w := coinbase.TxIn[0].Witness
		if len(w) != 2 || len(w[1]) == 0 || len(w[1]) > sncommon.MaxPOSApprovalSignatureSize {
			c.t.Fatal("actual native ETH R block lacks the stock approval witness")
		}
		sig, err := ecdsa.ParseDERSignature(w[1])
		compactOK(c.t, err)
		pub, err := in.bootstrap.ToPubKey()
		compactOK(c.t, err)
		if !bytes.Equal(sig.Serialize(), w[1]) || !sncommon.VerifyMessage(pub,
			sncommon.POSApprovalMessage(snparams.RegressionNetParams.Net, int32(h), b), sig) {
			c.t.Fatal("h35 is not the actual approved stock Bootstrap block")
		}
	}
}

// Keep every actual forward step in the SatoshiNet cutoff proof. These are
// ordinary successful paid native ticks, with no calldata/XAP action and
// no synthetic `evm_mine`, finality surrogate or lookahead.
func ethSNDepth(c *compactLive, who ethcommon.Address, at ethSNHost, start indexapi.Frontier, target uint64) indexapi.Frontier {
	c.t.Helper()
	f := etD3Head(c, 2)
	if f != start || start.Height < int64(at.block.Height) || start.Height == int64(at.block.Height) && start.Hash != at.block.Hash ||
		target <= uint64(start.Height) || target > at.block.Height+128 {
		c.t.Fatal("ETH depth must start at the exact previously verified frontier and produce a new child")
	}
	for uint64(f.Height) < target {
		c.tickETH()
		h := uint64(f.Height) + 1
		var b struct {
			Hash, ParentHash, Number string
			Transactions             []*ethtypes.Transaction
		}
		regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", h), true}, false, &b)
		if b.Number != fmt.Sprintf("0x%x", h) || b.ParentHash != "0x"+f.Hash || b.Hash == b.ParentHash ||
			len(b.Transactions) != 1 || b.Transactions[0] == nil {
			c.t.Fatal("ordinary Geth tick did not extend the actual original depth chain")
		}
		x := b.Transactions[0]
		a, err := ethtypes.Sender(ethtypes.NewLondonSigner(big.NewInt(1337)), x)
		compactOK(c.t, err)
		if a != who || x.To() == nil || *x.To() != who || x.Value().Sign() != 0 || len(x.Data()) != 0 || x.Type() != ethtypes.DynamicFeeTxType {
			c.t.Fatal("ETH maturity tick carries other than a genuine ordinary no-XAP self-send")
		}
		f = indexapi.Frontier{Height: int64(h), Hash: strings.TrimPrefix(b.Hash, "0x")}
		if f != etD3Head(c, 2) {
			c.t.Fatal("ETH maturity tip did not reach exactly the independently pinned real child")
		}
	}
	return f
}

func ethSNOutcome(c *compactLive, q indexapi.Query, w ethSNClaim, wantAccepted bool,
	proveImmature func(*compactLive, indexapi.Query, ethSNClaim, ethSNPhase) bool) bool {
	c.t.Helper()
	h := w.transfer
	page, ok := nativeTD3Page(c, q, ethSNChain, h.block.Height, h.block.Hash)
	if !ok {
		return false
	}
	p, ok := nativeTD3Page(c, q, ethSNChain, w.mint.block.Height, w.mint.block.Hash)
	if !ok {
		return false
	}
	ref := indexapi.RefText(w.seed.gas)
	nativeTD3Pool(c, p, w.mintFee, ref)
	b0 := w.seed.btc
	p, ok = nativeTD3Page(c, q, c.chain(0), b0.Height, b0.Hash)
	if !ok {
		return false
	}
	if len(p.Actions) != 1 || p.Actions[0].TxID != w.seed.old.imported.Hash.String() || !bytes.Equal(p.Actions[0].Envelope, w.seed.old.payload) {
		c.t.Fatal("ETH→SN changed the earlier actually settled BTC original")
	}
	nativeTD3Pool(c, p, big.NewInt(6), ref)
	ids := etLocalTIDs(w.inputs[:])
	req := indexapi.TransactionRequest{HostQuery: indexapi.HostQuery{Instance: c.instance, Chain: ethSNChain,
		Genesis: strings.TrimPrefix(c.ethID.Genesis, "0x")}, HostTxID: h.hash}
	var view indexapi.TransactionResponse
	err := c.etHostedRead("/v1/xap/transaction", req, &view) // legacy local-only SDK validator cannot validate this foreign target.
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	compactOK(c.t, view.Validate(req))
	if view.View == nil || !view.View.Equal(*q.ExpectedView) {
		return false
	}
	if view.HostState != "mined" || view.Block == nil || *view.Block != h.block || len(view.Actions) != 1 || view.Actions[0].Index != 0 ||
		!bytes.Equal(view.Actions[0].Envelope, h.input) {
		c.t.Fatal("ETH→SN outcome moved the signed original, carrier, or execution slot")
	}
	a := view.Actions[0]
	accepted := view.XAPState == "accepted"
	if accepted && !wantAccepted {
		c.t.Fatal("ETH→SN settled before both real maturity conditions")
	}
	debitIDs := append(slices.Clone(ids), w.seed.old.imported.String())
	debit, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: ethSNChain, IDs: debitIDs})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if len(debit.Items) != len(debitIDs) || !debit.View.Equal(*q.ExpectedView) {
		c.t.Fatal("ETH→SN requires the exact held two original ETH debits and old minted Gas predecessor")
	}
	for i, x := range debit.Items {
		wantSpent := i == 2 || accepted
		if x.ID != debitIDs[i] || x.Spent != wantSpent || !wantSpent && x.StableSpent {
			c.t.Fatal("ETH→SN charged a premature or different original paid MINT output")
		}
	}
	if !accepted {
		reasonOK := a.Reason == "awaiting_maturity" || a.Reason == "awaiting_source"
		if !wantAccepted && w.b36 != (snhash.Hash{}) {
			eth, held := q.ExpectedView.Tip(ethSNChain)
			if !held || eth.Height != int64(h.block.Height)+127 || proveImmature == nil {
				c.t.Fatal("ETH h36+127 requires its actual private source maturity authentication on the same held view")
			}
			// The public wait may still say awaiting_source. Only the exact
			// private awaiting_maturity result proves authenticated H/R here.
			if !proveImmature(c, q, w, ethSNSourceImmature) {
				return false
			}
		}
		if view.XAPState != "pending" || a.State != "pending" || !reasonOK ||
			a.TxID != "" || len(a.SUTXOIDs) != 0 || len(page.Actions) != 0 || page.Fee != nil {
			c.t.Fatal("pending ETH original may not debit, publish a note or add a fee")
		}
	} else {
		pos, err := sutxo.BirthPosition(h.block.Height, uint64(h.slot))
		compactOK(c.t, err)
		if view.XAPState != "accepted" || a.State != "accepted" || a.TxID != w.original.Hash.String() || !slices.Equal(a.Inputs, ids) ||
			len(a.SUTXOIDs) != 0 && !slices.Equal(a.SUTXOIDs, []string{w.r.String() + ":0"}) ||
			len(page.Actions) != 1 || page.Actions[0].TxID != w.original.Hash.String() || page.Actions[0].Position != fmt.Sprint(pos) || !bytes.Equal(page.Actions[0].Envelope, h.input) {
			c.t.Fatal("accepted source changed the exact ETH original, ordered debits, or actual sole R:0 route")
		}
		nativeTD3Pool(c, page, w.fee, ref)
	}
	if !nativeFChangePresence(c, q, w.original, false) {
		return false
	}
	for height, b := range [4]snhash.Hash{w.seed.h33, w.seed.h34, w.b35, w.b36} {
		if b == (snhash.Hash{}) {
			continue
		}
		p, ok := nativeTD3Page(c, q, c.chain(1), uint64(nativeMRegister+height), b.String())
		if !ok {
			return false
		}
		if len(p.Actions) != 0 || p.Fee != nil {
			c.t.Fatal("actual SN registration and child cannot add a second action or XAP fee")
		}
	}
	return wantAccepted == accepted
}

// Source only: no entrypoint or fake opener. A later named runner must first
// authenticate the actual paired source/replay and protected native scope.
// It can use the same outcome check after reopening a fresh effective ledger
// over these unchanged actual nodes; this function does not claim cold replay.
func ethSNRun(c *compactLive, in ethSNSeed, pair ethSNPair, report map[string]any) ethSNClaim {
	c.t.Helper()
	if pair.register == nil || pair.child == nil || pair.observe == nil || in.src == nil || in.boot == nil || in.core == nil || in.boot == in.core ||
		in.h32 == (snhash.Hash{}) || in.h33 == (snhash.Hash{}) || in.h34 == (snhash.Hash{}) ||
		c.client == nil || c.root == nil || c.ethWallet == nil || c.network.Policy == nil || report == nil {
		c.t.Fatal("actual named ETH→SN paired capabilities, existing H/R history and raw Ethereum source are required")
	}
	a := ethSNCheckSeed(c, in)
	depth, err := asset.MintDepth(ethSNChain)
	compactOK(c.t, err)
	if depth != 128 {
		c.t.Fatal("incorrect Ethereum source depth")
	}
	var funding string
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{a.Hex(), "latest"}, false, &funding)
	if ethQuantity(c.t, funding) <= depth*420_000_000_000_000+2*uint64(etLocalTMaxFee) {
		c.t.Fatal("actual sponsored native ETH must separately cover both XAP hosts and the 128 ordinary maturity blocks")
	}
	btc, eth := etD3Head(c, 0), etD3Head(c, 2)
	q := etD3Wait(c, btc, eth, nativeMChild, in.h34, func(q indexapi.Query) bool {
		return q.ExpectedView.Instance == in.old.instance
	})
	d := ethSNDeploy(c, in, q)
	v := etD3GasView(c, q, ethSNChain, in.gas, 2)
	mint, checked, inputs := ethSNMint(c, in, q, a, d, v)
	// No ETH ticks, alternative signed source, or maturity mining here.
	q = etD3Wait(c, btc, indexapi.Frontier{Height: int64(mint.block.Height), Hash: mint.block.Hash}, nativeMChild, in.h34,
		func(q indexapi.Query) bool { return q.ExpectedView.Instance == in.old.instance })
	v = etD3GasView(c, q, ethSNChain, in.gas, 2)
	v.NativeDeployments[d.Terms.Ticker] = d.Host
	w := ethSNExport(c, in, q, a, d, v, mint, checked, inputs)
	first := indexapi.Frontier{Height: int64(w.transfer.block.Height), Hash: w.transfer.block.Hash}
	etD3Wait(c, btc, first, nativeMChild, in.h34, func(q indexapi.Query) bool { return ethSNOutcome(c, q, w, false, nil) })
	w.b35 = pair.register(c, w)
	ethSNSNBlock(c, w, false)
	etD3Wait(c, btc, first, nativeMSpendBlock, w.b35, func(q indexapi.Query) bool {
		return ethSNOutcome(c, q, w, false, nil) && pair.observe(c, q, w, ethSNRegistered)
	})
	behind := ethSNDepth(c, a, w.transfer, first, w.transfer.block.Height+depth-1)
	w.b36 = pair.child(c, w)
	ethSNSNBlock(c, w, true)
	etD3Wait(c, btc, behind, nativeMSpendBlock+1, w.b36, func(q indexapi.Query) bool {
		return ethSNOutcome(c, q, w, false, pair.observe)
	})
	w.depth = ethSNDepth(c, a, w.transfer, behind, w.transfer.block.Height+depth)
	etD3Wait(c, btc, w.depth, nativeMSpendBlock+1, w.b36, func(q indexapi.Query) bool {
		return ethSNOutcome(c, q, w, true, nil) && pair.observe(c, q, w, ethSNReady)
	})
	for _, n := range []*nativeMNode{in.boot, in.core} {
		nativeTD3CheckR(c, n, w.r, true) // actual on-node native R:0. Typed readiness was separately proved above.
	}
	report["eth_to_sn_t"] = map[string]any{"eth_mint_h": w.mint.hash, "eth_mint_xap_fee": w.mintFee.String(), "eth_mint_wei": w.mint.wei.String(),
		"eth_export_h": w.transfer.hash, "eth_export_p": w.original.String(), "eth_export_xap_fee": w.fee.String(), "eth_export_wei": w.transfer.wei.String(),
		"eth_export_block": w.transfer.block.Hash, "eth_export_slot": w.transfer.slot, "eth_h_plus_128": w.depth.Hash,
		"satoshinet_r": w.r.String() + ":0", "satoshinet_h35": w.b35.String(), "satoshinet_h36": w.b36.String(), "satoshinet_fee_sat": 0}
	return w
}
