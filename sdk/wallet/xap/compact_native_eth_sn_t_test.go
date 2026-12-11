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
	preseedBlock  ethSNBlock
	preseedChild  ethSNBlock
	btc           chainindex.Evidence
	old           compactBTCETHOriginal
	direct, route xapsdk.BitcoinFeeInput
	returnGas     xapsdk.BitcoinFeeInput
	splitGas      xapsdk.BitcoinFeeInput
	mixedGas      xapsdk.BitcoinFeeInput
	btcMixedGas   xapsdk.BitcoinFeeInput
	mixedMFees    [2]xapsdk.BitcoinFeeInput
	mixedMInput   xapsdk.BitcoinFeeInput
	convertGas    xapsdk.BitcoinFeeInput
	fundedFAsset  xapsdk.BitcoinFeeInput
	fundedFGas    xapsdk.BitcoinFeeInput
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
	pouts          [3]envelope.OutPoint // source H P:0 SN, P:1 ETH change, P:2 SN
	sourceBase     []byte
	r              snhash.Hash
	base           []byte
	locks          [2][]byte // actual SatoshiNet R:0 then R:1 recipient scripts
	baskets        [2]snwire.TxAssets
	registration   ethSNBlock
	confirmation   ethSNBlock
	behind         indexapi.Frontier
	depth          indexapi.Frontier
	respend        *snwire.NativeXAPFrame
	respendRaw     []byte
	respendFee     int64
	respendGas     *big.Int
	lastSource     *string
}

func ethSNCheckSeed(c *compactLive, in ethSNSeed) ethcommon.Address {
	c.t.Helper()
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	o := in.old
	relations := 1 + len(c.nativeMBasketPins())
	if c.ethFull != nil {
		relations += len(c.ethFull.Pins())
	}
	if c.ethSemi != nil {
		relations += len(c.ethSemi.pins)
	}
	if !status.Ready || status.Identity.Instance != o.instance || o.instance != c.instance ||
		status.Identity.Universe != indexapi.Hex(o.universe) || len(status.Identity.Hosts) != 3 || len(status.Identity.Relations) != relations ||
		c.chain(0) != 2 || c.chain(1) != 258 || c.chain(2) != ethSNChain || c.ethID.ChainID != "0x539" ||
		in.btc.Chain != c.chain(0) || o.ethGas == nil || o.ethGas.Cmp(c.ethSNSeedGas()) != 0 || c.sn != in.boot.endpoint {
		c.t.Fatal("ETH to SN must continue one actual BTC/SN/Geth source instance, not a stand-alone ETH fixture")
	}
	genesis := *snparams.RegressionNetParams.GenesisHash
	for i, h := range status.Identity.Hosts {
		if h.Chain != c.chain(byte(i)) || h.Network != "regtest" || h.Genesis != [3]string{in.btc.Genesis, genesis.String(), strings.TrimPrefix(c.ethID.Genesis, "0x")}[i] ||
			h.StartHeight != 0 {
			c.t.Fatal("ETH to SN must use exact actual three-host genesis and stock activation")
		}
	}
	r := o.registration
	var rb bytes.Buffer
	compactOK(c.t, r.Serialize(&rb))
	var original, child []byte
	for i, n := range []*nativeMNode{in.boot, in.core} {
		_, _, raw := nativeMSNBlock(c.t, n, int(in.preseedBlock.height), in.preseedBlock.hash.String())
		_, _, nextRaw := nativeMSNBlock(c.t, n, int(in.preseedChild.height), in.preseedChild.hash.String())
		if i == 0 {
			original, child = raw, nextRaw
		} else if !bytes.Equal(original, raw) || !bytes.Equal(child, nextRaw) {
			c.t.Fatal("Bootstrap and Core did not retain the exact same actual BTC→ETH preseed history")
		}
		var got snchain.DevXAPCombinedRegistrationRead
		regtestRPC(c.t, n.endpoint, "getxapcombinedregistration", []any{o.hostID.String()}, false, &got)
		row := got.Registration
		if row == nil || got.TipHeight != int32(in.preseedChild.height) || got.TipHash != in.preseedChild.hash.String() || row.OriginHostTxID != o.hostID.String() ||
			row.OriginWTxID != o.witness.String() || row.OriginBlockHash != in.btc.Hash || uint64(row.OriginHeight) != in.btc.Height ||
			row.OriginTxIndex != 1 || row.XAPTxID != o.imported.Hash.String() || row.XAPVout != o.imported.Index ||
			row.RegistrationTxID != r.TxHash().String() || row.RegistrationBlockHash != in.preseedBlock.hash.String() ||
			row.RegistrationHeight != int32(in.preseedBlock.height) || row.RegistrationTxIndex != in.preseedBlock.index ||
			row.ConfirmationBlockHash != in.preseedChild.hash.String() ||
			row.PayScript != hex.EncodeToString(o.ethLock) || row.Universe != indexapi.Hex(o.universe) {
			c.t.Fatal("BTC→ETH preseed receipt differs from the real agreed generated block and direct child")
		}
		var noUTXO *any
		regtestRPC(c.t, n.endpoint, "gettxout", []any{r.TxHash().String(), 0, false}, false, &noUTXO)
		if noUTXO != nil {
			c.t.Fatal("old BTC→ETH metadata created an intermediate SatoshiNet UTXO")
		}
	}
	b, err := chainreader.VerifySatoshiNetRegtestFinalPOSV2(original, uint64(in.preseedBlock.height), genesis,
		in.preseedBlock.hash, in.preseedBlock.parent, in.bootstrap)
	compactOK(c.t, err)
	confirm, err := chainreader.VerifySatoshiNetRegtestFinalPOSV2(child, uint64(in.preseedChild.height), genesis,
		in.preseedChild.hash, in.preseedChild.parent, in.bootstrap)
	compactOK(c.t, err)
	registrationIndex, childIndex := int(in.preseedBlock.index), int(in.preseedChild.index)
	if len(b.Transactions) <= registrationIndex || !snchain.IsCoinBaseTx(b.Transactions[0]) || registrationIndex == 0 ||
		b.Transactions[registrationIndex].TxHash() != r.TxHash() || len(confirm.Transactions) <= childIndex ||
		!snchain.IsCoinBaseTx(confirm.Transactions[0]) || childIndex == 0 ||
		confirm.Transactions[childIndex].TxHash() != in.preseedChild.txid {
		c.t.Fatal("actual BTC→ETH preseed R or its real R+1 funding tick is missing from its recorded transaction slot")
	}
	var got bytes.Buffer
	compactOK(c.t, b.Transactions[in.preseedBlock.index].Serialize(&got))
	if !bytes.Equal(got.Bytes(), rb.Bytes()) {
		c.t.Fatal("generated BTC→ETH preseed differs from the exact combined registration bytes")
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
	if c.ethFull != nil {
		c.t.Logf("F funding verified through BTC H %s, ETH %s, SatoshiNet R %s and R+1 %s with Gas coefficient %s",
			o.hostID, o.imported, r.TxHash(), in.preseedChild.hash, o.ethGas)
	}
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
	if !ok || eth.Height < 1 {
		c.t.Fatal("ETH→SN requires an observed fresh Ethereum source history")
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
	return ethSNPostSigned(c, q, unsigned, who, raw, func(want string) {
		var h string
		regtestRPC(c.t, c.eth, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(raw)}, false, &h)
		if h != want {
			c.t.Fatal("Geth did not accept the exact signed original Ethereum H")
		}
	})
}

func ethSNPublish(c *compactLive, q indexapi.Query, unsigned *ethtypes.Transaction, who ethcommon.Address, raw []byte) ethSNHost {
	c.t.Helper()
	return ethSNPostSigned(c, q, unsigned, who, raw, func(want string) {
		c.etBroadcast(ethSNChain, raw, want)
	})
}

func ethSNPostSigned(c *compactLive, q indexapi.Query, unsigned *ethtypes.Transaction, who ethcommon.Address, raw []byte,
	submit func(string)) ethSNHost {
	c.t.Helper()
	chainID := big.NewInt(1337)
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
	h := signed.Hash().Hex()
	submit(h)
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
		PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: ox.ethGas}}}
	prior := txcore.SemiPrevious{ID: ox.imported, Context: c.network.Policy.Instance(), Num: ox.imported.Index, Output: gas}
	ids := []envelope.OutPoint{prior.ID}
	record := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: ethSNChain, Entries: 1}
	fee, err := v.Policy.QuoteTiered(envelope.Mint, ethSNChain, v.Height, ids, compactBTCETHFeeInput(prior), []txcore.TieredFeeRecord{record, record}, new(big.Int))
	compactOK(c.t, err)
	change := gas
	change.PublicAssets = []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: new(big.Int).Sub(ox.ethGas, fee)}}
	wantChange := new(big.Int).Sub(c.ethSNSeedGas(), c.etFixtureGas(ethSNMintFee))
	if fee.Cmp(c.etFixtureGas(ethSNMintFee)) != 0 || change.PublicAssets[0].Amount.Cmp(wantChange) != 0 {
		c.t.Fatal("first actual ETH paid MINT fee or Gas change differs from the preseed budget", fee, wantChange)
	}
	v.NativeDeployments[d.Terms.Ticker] = d.Host
	v.NativeAssets[d.Terms.Ticker] = txcore.Asset{Precision: d.Terms.Precision}
	c.etLocalTSpent(q, ids, []bool{false})
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{a.Hex(), "pending"}, false, &nonce)
	chainID := big.NewInt(1337)
	hostFee := xapsdk.EthereumFeeBudget{Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9),
		MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: big.NewInt(etLocalTMaxFee)}
	u, err := xapsdk.BuildEthereumPaidMint(v.Context, chainID, a.Hex(), d.Terms.Ticker, ids,
		d.Terms.MintAmount, d.Terms.Precision, &change, v.Policy.Gas.Precision, hostFee, c.network.Budget.Bytes)
	compactOK(c.t, err)
	backend, ok := c.ethWallet.(walletcommon.Wallet)
	if !ok {
		c.t.Fatal("missing SAT20 Ethereum signer")
	}
	w, err := xapsdk.NewHostWallet(backend, backend.GetSubAccount())
	compactOK(c.t, err)
	plan, signed, sdkBase, err := c.client.SignEthereumPublicMint(c.ctx, q, c.network, w,
		xapsdk.EthereumNetwork{ChainID: chainID, Genesis: strings.TrimPrefix(c.ethID.Genesis, "0x")}, hostFee, v, d,
		[]txcore.FullNativePublicInput{{ID: prior.ID, Context: prior.Context, Output: prior.Output,
			Deployments: []txcore.NativeDeployment{v.NativeDeployments["gas"]}}},
		[20]byte(a), txcore.Recipient{}, [32]byte{}, [32]byte{}, true, new(big.Int), nil, nil)
	compactOK(c.t, err)
	if len(plan.Outputs) != 2 || plan.Outputs[0].Tier != txcore.TierTransparent || plan.Fee.Cmp(fee) != 0 ||
		len(plan.Outputs[1].PublicAssets) != 1 || plan.Outputs[1].PublicAssets[0].Amount.Cmp(change.PublicAssets[0].Amount) != 0 {
		c.t.Fatal("SDK issuance plan differs from the independently quoted T payout and Gas change")
	}
	h := ethSNPublish(c, q, u, a, signed.Bytes())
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
		back.Output.PublicAssets[0].Ticker != "gas" || back.Output.PublicAssets[0].Amount.Cmp(wantChange) != 0 {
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
	accepted := c.etMintOutcome(ox, d.Terms, "0x"+h.hash, checked.TxID().String(), h.block.Hash, fee)
	if strings.TrimPrefix(signed.HostTxID(), "0x") != h.hash || signed.TxID() != checked.TxID() ||
		!bytes.Equal(sdkBase, checked.Base()) || !bytes.Equal(sdkBase, accepted.Actions[0].Base) ||
		!bytes.Equal(h.input, accepted.Actions[0].Envelope) {
		c.t.Fatal("SDK MINT original H, XAP P or Base differs from the authenticated host and accepted receipt")
	}
	return h, checked, []txcore.SemiPrevious{
		{ID: minted.ID, Context: v.Context, Num: 0, Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: ethSNChain,
			PublicCondition: minted.PublicCondition, PublicAssets: []txcore.TieredPublicAsset{{Ticker: minted.Ticker, Amount: minted.Amount, Precision: d.Terms.Precision}}}},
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
	feeOut := []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 1},
		{Tier: txcore.TierTransparent, SpendChain: ethSNChain, Entries: 1},
		{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 2},
	}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, ethSNChain, v.Height, ids, etLocalTFeeInputs{ids[0]: record, ids[1]: record},
		feeOut, new(big.Int))
	compactOK(c.t, err)
	if len(previous[1].Output.PublicAssets) != 1 || previous[1].Output.PublicAssets[0].Ticker != "gas" ||
		previous[1].Output.PublicAssets[0].Amount.Cmp(c.etFixtureGas(880)) != 0 || fee.Sign() <= 0 {
		c.t.Fatal("ETH export requires its actual 880-GAS source change and a positive policy fee")
	}
	r0Gas, ethGas := c.etFixtureGas(200), c.etFixtureGas(100)
	r1Gas := new(big.Int).Sub(previous[1].Output.PublicAssets[0].Amount, fee)
	r1Gas.Sub(r1Gas, r0Gas)
	r1Gas.Sub(r1Gas, ethGas)
	if r1Gas.Sign() <= 0 || r1Gas.Cmp(r0Gas) == 0 {
		c.t.Fatalf("actual 880-GAS source cannot cover the policy fee and explicit outputs: fee=%s", fee)
	}
	r1Key, r0Key := c.root.GetPubKeyByIndex(4), c.root.GetPubKeyByIndex(5)
	if r1Key == nil || r0Key == nil {
		c.t.Fatal("ETH export needs two actual owned SatoshiNet recipients")
	}
	r1Lock, err := satwallet.GetP2TRpkScript(r1Key)
	compactOK(c.t, err)
	r0Lock, err := satwallet.GetP2TRpkScript(r0Key)
	compactOK(c.t, err)
	if !btcscript.IsPayToTaproot(r0Lock) || !btcscript.IsPayToTaproot(r1Lock) || bytes.Equal(r0Lock, r1Lock) {
		c.t.Fatal("ETH→SN recipients must be two distinct actual native P2TR outputs")
	}
	gasPrecision := v.NativeAssets["gas"].Precision
	gas0 := []txcore.TieredPublicAsset{{Ticker: "gas", Precision: gasPrecision, Amount: r0Gas}}
	gas1 := []txcore.TieredPublicAsset{{Ticker: "gas", Precision: gasPrecision, Amount: ethGas}}
	basket := []txcore.TieredPublicAsset{
		{Ticker: "gas", Precision: gasPrecision, Amount: r1Gas},
		{Ticker: d.Terms.Ticker, Amount: checked.Minted().Amount, Precision: d.Terms.Precision},
	}
	slices.SortFunc(basket, func(a, b txcore.TieredPublicAsset) int { return strings.Compare(a.Ticker, b.Ticker) })
	ethLock, err := txcore.EncodeEthereumEOACondition(ethSNChain, [20]byte(a))
	compactOK(c.t, err)
	refs := []envelope.TxIn{{PreviousOutPoint: ids[0], Sequence: ^uint32(0)},
		{PreviousOutPoint: ids[1], Sequence: ^uint32(0)}}
	transfer := txcore.TieredTransfer{Context: v.Context, Inputs: refs, Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: r0Lock, PublicAssets: gas0},
			{Tier: txcore.TierTransparent, SpendChain: ethSNChain, PublicCondition: ethLock, PublicAssets: gas1},
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: r1Lock, PublicAssets: basket},
		}}
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{a.Hex(), "pending"}, false, &nonce)
	u, err := xapsdk.BuildETHTransparent(transfer, a, big.NewInt(1337), xapsdk.EthereumFeeBudget{
		Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxFeePerGas: big.NewInt(20e9), MaxPriorityFeePerGas: big.NewInt(1e9),
		MaxFeeWei: big.NewInt(etLocalTMaxFee)}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	addr, err := c.signer.EthereumAddress()
	compactOK(c.t, err)
	if c.signer == nil || ethcommon.HexToAddress(addr) != a {
		c.t.Fatal("ETH export must use the same pinned wallet that owns the actual source MINT")
	}
	signed, err := c.signer.SignEthereumIntent(c.ctx, u, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	if signed == nil || signed.TxID() != (envelope.TxID{}) {
		c.t.Fatal("ordinary signed ETH export must not invent a virtual source identity")
	}
	raw := signed.Bytes()
	h := ethSNPublish(c, q, u, a, raw)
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
	verified, err := in.src.VerifyRegtestTransparentTransferSender(c.ctx, e, at, v.Context, h.hash, c.network.Budget.Bytes)
	compactOK(c.t, err)
	v.Height = h.block.Height
	precisions := map[string]uint8{"gas": gasPrecision, d.Terms.Ticker: d.Terms.Precision}
	terms, err := verified.PreflightTerms(v, previous, precisions, c.network.Budget)
	compactOK(c.t, err)
	// Identity must come from the original signed transaction, not the
	// successful registry/authorization preflight above.
	carrierFrame, err := envelope.Decode(h.input, c.network.Budget.Bytes)
	compactOK(c.t, err)
	offlineBase, offlineP, err := txcore.ReconstructEthereumSNTransparentBase(carrierFrame, v.Context, h.hash, precisions, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if offlineP != terms.TxID || !bytes.Equal(offlineBase, terms.Base) {
		c.t.Fatal("ETH export identity depends on the accepted asset registry")
	}
	badPrecisions := map[string]uint8{"gas": gasPrecision, d.Terms.Ticker: d.Terms.Precision ^ 1}
	if _, _, err := txcore.ReconstructEthereumSNTransparentBase(carrierFrame, v.Context, h.hash, badPrecisions, c.network.Budget.Bytes); err == nil {
		c.t.Fatal("ETH export accepted a conflicting deployment precision")
	}
	if terms.HostTxID != h.hash || terms.Position != at || terms.Sender != a || !bytes.Equal(terms.Calldata, h.input) ||
		!slices.Equal(terms.Inputs, ids) || terms.TxID == (envelope.TxID{}) || terms.TxID.String() == h.hash ||
		terms.Fee.Cmp(fee) != 0 || len(terms.Outputs) != 3 {
		c.t.Fatal("authenticated signed Ethereum H does not have the exact ordinary signer, position, fee or three-output P provenance")
	}
	for i, out := range terms.Outputs {
		if out.ID != (envelope.OutPoint{Hash: terms.TxID, Index: uint32(i)}) {
			c.t.Fatal("actual ETH source outputs do not map to their ordered P:0/P:1/P:2 identities")
		}
	}
	if terms.Outputs[0].Descriptor.SpendChain != sn || !bytes.Equal(terms.Outputs[0].Descriptor.PublicCondition, r0Lock) ||
		len(terms.Outputs[0].Descriptor.PublicAssets) != 1 || terms.Outputs[0].Descriptor.PublicAssets[0].Ticker != "gas" ||
		terms.Outputs[0].Descriptor.PublicAssets[0].Amount.Cmp(r0Gas) != 0 || terms.Outputs[0].Descriptor.PublicAssets[0].Precision != gasPrecision ||
		terms.Outputs[1].Descriptor.SpendChain != ethSNChain || !bytes.Equal(terms.Outputs[1].Descriptor.PublicCondition, ethLock) ||
		len(terms.Outputs[1].Descriptor.PublicAssets) != 1 || terms.Outputs[1].Descriptor.PublicAssets[0].Ticker != "gas" ||
		terms.Outputs[1].Descriptor.PublicAssets[0].Amount.Cmp(ethGas) != 0 || terms.Outputs[1].Descriptor.PublicAssets[0].Precision != gasPrecision ||
		terms.Outputs[1].Address != a ||
		terms.Outputs[2].Descriptor.SpendChain != sn || !bytes.Equal(terms.Outputs[2].Descriptor.PublicCondition, r1Lock) ||
		len(terms.Outputs[2].Descriptor.PublicAssets) != len(basket) {
		c.t.Fatal("authenticated source H does not contain SN P:0, ETH change P:1 and SN P:2 in order")
	}
	for i, want := range basket {
		actual := terms.Outputs[2].Descriptor.PublicAssets[i]
		if actual.Ticker != want.Ticker || actual.Amount.Cmp(want.Amount) != 0 || actual.Precision != want.Precision {
			c.t.Fatal("actual P:2 changed the strictly ordered complete asset basket")
		}
	}
	assets := [2]snwire.TxAssets{make(snwire.TxAssets, len(gas0)), make(snwire.TxAssets, len(basket))}
	for i, descriptor := range []*txcore.TieredTransferOutput{&terms.Outputs[0].Descriptor, &terms.Outputs[2].Descriptor} {
		for j, actual := range descriptor.PublicAssets {
			price := precisions[actual.Ticker]
			assets[i][j] = snwire.AssetInfo{Name: snwire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: actual.Ticker},
				Amount: assetcommon.Decimal{Precision: int(price), Value: new(big.Int).Set(actual.Amount)}}
		}
	}
	loc, err := hex.DecodeString(h.hash) // stock ASCEND origin uses display order
	compactOK(c.t, err)
	ascend, err := sncommon.EncodePureXAPAscendScript(append([]byte{envelope.Ethereum, envelope.Regtest}, loc...))
	compactOK(c.t, err)
	sctx := snwire.NativeXAPContext{Universe: in.old.universe, ExecChain: [2]byte{1, 2}}
	nativeOutputs := []*snwire.TxOut{
		snwire.NewTxOut(0, assets[0], terms.Outputs[0].Descriptor.PublicCondition),
		snwire.NewTxOut(0, assets[1], terms.Outputs[2].Descriptor.PublicCondition),
	}
	_, base, err := snwire.NewNativeXAPETHInboundTBase(sctx, snwire.TxVersion, ascend, nativeOutputs, snchain.MaxBlockBaseSize)
	compactOK(c.t, err)
	anchor, err := signed.SatoshiNetAnchor(v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if anchor == nil || anchor.TxID() != base.TxID() || anchor.WitnessID() != base.WitnessID() ||
		!bytes.Equal(anchor.FullBytes(), base.FullBytes()) {
		c.t.Fatal("SDK SatoshiNet anchor differs from the independently rebuilt actual H/P recipient and asset basket")
	}
	parsed, canonical, err := snwire.ParseNativeXAPETHInboundTBase(base.FullBytes(), sctx, snwire.TxVersion, snchain.MaxBlockBaseSize)
	compactOK(c.t, err)
	if canonical.TxID() != base.TxID() || canonical.TxID() != canonical.WitnessID() || len(parsed.TxOut) != 2 ||
		parsed.TxOut[0].Value != 0 || parsed.TxOut[0].SAssets != nil || !bytes.Equal(parsed.TxOut[0].PkScript, r0Lock) ||
		parsed.TxOut[1].Value != 0 || parsed.TxOut[1].SAssets != nil || !bytes.Equal(parsed.TxOut[1].PkScript, r1Lock) ||
		canonical.TxID().String() == terms.TxID.String() || canonical.TxID().String() == h.hash ||
		!bytes.Equal(parsed.TxIn[0].SignatureScript, ascend) {
		c.t.Fatal("detached real ETH 00 FE Anchor changed the canonical source, ordered R:0/R:1 or reused its source P")
	}
	c.t.Logf("ETH_SN_SOURCE_COORDS mint_H=%s mint_block=%s:%d mint_slot=%d mint_xap_fee=%s mint_gas_fee_wei=%s export_H=%s export_block=%s:%d export_slot=%d P0=%s P1=%s P2=%s export_xap_fee=%s export_gas_fee_wei=%s R_candidate=%s",
		mint.hash, mint.block.Hash, mint.block.Height, mint.slot, checked.Fee(), mint.wei,
		h.hash, h.block.Hash, h.block.Height, h.slot, terms.Outputs[0].ID.String(), terms.Outputs[1].ID.String(),
		terms.Outputs[2].ID.String(), fee, h.wei, canonical.TxID())
	return ethSNClaim{seed: in, mint: mint, transfer: h, mintFee: checked.Fee(), fee: fee,
		inputs: [2]envelope.OutPoint{ids[0], ids[1]}, original: terms.Outputs[0].ID,
		pouts:      [3]envelope.OutPoint{terms.Outputs[0].ID, terms.Outputs[1].ID, terms.Outputs[2].ID},
		sourceBase: bytes.Clone(terms.Base), r: canonical.TxID(), base: bytes.Clone(anchor.FullBytes()),
		locks: [2][]byte{bytes.Clone(r0Lock), bytes.Clone(r1Lock)}, baskets: assets}
}

// Verify every canonical child in the maturity interval. Geth dev may
// publish an additional empty block after a paid tick; it still contributes
// host depth, but it must not contain an unrelated transaction or skip the
// exact immature/mature cut being tested.
func ethSNDepth(c *compactLive, who ethcommon.Address, at ethSNHost, start indexapi.Frontier, target uint64) indexapi.Frontier {
	c.t.Helper()
	f := start
	if start.Height < int64(at.block.Height) || start.Height == int64(at.block.Height) && start.Hash != at.block.Hash ||
		target <= uint64(start.Height) || target > at.block.Height+128 {
		c.t.Fatal("ETH depth must start at the previously verified frontier and produce a new child")
	}
	// Read actual canonical blocks, not just a height difference. A nil
	// receipt means only empty blocks are permitted in this interval.
	extend := func(head indexapi.Frontier, receipt *ethereumReceipt, requested *ethtypes.Withdrawal) bool {
		c.t.Helper()
		if head.Height < f.Height || uint64(head.Height) > target {
			c.t.Fatalf("ETH maturity head crossed the required exact cut: previous %+v head %+v target %d", f, head, target)
		}
		var anchor struct{ Hash, Number string }
		regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", f.Height), false}, false, &anchor)
		if anchor.Hash != "0x"+f.Hash || anchor.Number != fmt.Sprintf("0x%x", f.Height) {
			c.t.Fatal("ETH maturity previously verified frontier is no longer canonical")
		}
		var paidHeight uint64
		if receipt != nil {
			paidHeight = ethQuantity(c.t, receipt.BlockNumber)
			if paidHeight <= uint64(f.Height) || paidHeight > uint64(head.Height) {
				c.t.Fatal("ETH maturity receipt is outside the verified child interval")
			}
		}
		included := false
		for f.Height < head.Height {
			h := uint64(f.Height) + 1
			var b struct {
				Hash, ParentHash, Number string
				Transactions             []*ethtypes.Transaction
				Withdrawals              []*ethtypes.Withdrawal
			}
			regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", h), true}, false, &b)
			if b.Number != fmt.Sprintf("0x%x", h) || b.ParentHash != "0x"+f.Hash || b.Hash == "" || b.Hash == b.ParentHash {
				c.t.Fatal("ETH maturity block did not extend the actual verified ancestry")
			}
			if receipt != nil && h == paidHeight {
				if b.Hash != receipt.BlockHash || len(b.Transactions) != 1 || b.Transactions[0] == nil ||
					!strings.EqualFold(b.Transactions[0].Hash().Hex(), receipt.TransactionHash) {
					c.t.Fatal("ordinary Geth tick did not match its actual receipt and containing block")
				}
				x := b.Transactions[0]
				a, err := ethtypes.Sender(ethtypes.NewLondonSigner(big.NewInt(1337)), x)
				compactOK(c.t, err)
				if a != who || x.To() == nil || *x.To() != who || x.Value().Sign() != 0 || len(x.Data()) != 0 || x.Type() != ethtypes.DynamicFeeTxType {
					c.t.Fatal("ETH maturity tick carries other than a genuine ordinary no-XAP self-send")
				}
			} else if len(b.Transactions) != 0 {
				c.t.Fatalf("unexpected nonempty ETH maturity block at %d", h)
			}
			for _, w := range b.Withdrawals {
				if requested == nil || w == nil || *w != *requested || included {
					c.t.Fatalf("unexpected dev withdrawal at ETH height %d", h)
				}
				included = true
			}
			f = indexapi.Frontier{Height: int64(h), Hash: strings.TrimPrefix(b.Hash, "0x")}
		}
		if f != head {
			c.t.Fatal("ETH maturity verified ancestry does not end at the observed canonical head")
		}
		return included
	}
	extend(etD3Head(c, 2), nil, nil)
	if uint64(f.Height)+2 < target {
		// Retain an actual signed no-XAP payment, well before the boundary.
		receipt := c.tickETH()
		extend(etD3Head(c, 2), &receipt, nil)
	}
	for uint64(f.Height) < target {
		// A single withdrawal event seals one real Geth dev block without
		// txpool re-announcements. Wait for that exact zero-value marker.
		w := ethtypes.Withdrawal{Index: uint64(f.Height) + 1, Address: who}
		var ignored any
		regtestRPC(c.t, c.eth, "dev_addWithdrawal", []any{w}, false, &ignored)
		c.boundaryWait(func() bool {
			return extend(etD3Head(c, 2), nil, &w)
		})
	}
	return f
}

func ethSNOutcome(c *compactLive, q indexapi.Query, w ethSNClaim, wantMature, wantSpent bool) bool {
	c.t.Helper()
	if q.ExpectedView == nil || q.ExpectedView.Instance != c.instance || q.Scope != indexapi.Live {
		c.t.Fatal("ETH→SN evidence requires the exact live instance view")
	}
	trace := func(stage string, page *indexapi.CompactBlock, status *indexapi.TransactionResponse, err error) {
		if w.lastSource == nil {
			return
		}
		pageText := "unread"
		if page != nil {
			pageText = fmt.Sprintf("block=%s/%d actions=%d fee=%s", page.BlockHash, page.Height, len(page.Actions), page.TotalFee)
		}
		statusText := "unread"
		if status != nil {
			first := "none"
			if len(status.Actions) != 0 {
				a := status.Actions[0]
				first = fmt.Sprintf("state=%s reason=%s index=%d txid=%s", a.State, a.Reason, a.Index, a.TxID)
			}
			statusText = fmt.Sprintf("host=%s block=%+v xap=%s stable=%t actions=%d first={%s}",
				status.HostState, status.Block, status.XAPState, status.Stable, len(status.Actions), first)
		}
		*w.lastSource = fmt.Sprintf("stage=%s H=%s P=%s %s status={%s} err=%v",
			stage, w.transfer.hash, w.original.Hash.String(), pageText, statusText, err)
	}
	ref := indexapi.RefText(w.seed.gas)
	// First require this exact original block to exist in the Indexer's pinned
	// ledger view. TransactionStatus then independently binds the host H to the
	// full raw block and its same-block Ethereum receipt.
	page, ok := nativeTD3Page(c, q, ethSNChain, w.transfer.block.Height, w.transfer.block.Hash)
	if !ok {
		trace("exact source block pending", &page, nil, nil)
		return false
	}
	trace("exact source block ready", &page, nil, nil)
	if len(page.Actions) > 1 {
		c.t.Fatal("public ETH source block contains more than the exact expected transfer")
	}
	pos, err := sutxo.BirthPosition(w.transfer.block.Height, uint64(w.transfer.slot))
	compactOK(c.t, err)
	if len(page.Actions) == 1 {
		a := page.Actions[0]
		if a.TxID != w.original.Hash.String() || a.Position != fmt.Sprint(pos) ||
			!bytes.Equal(a.Envelope, w.transfer.input) || !bytes.Equal(a.Base, w.sourceBase) {
			c.t.Fatal("public ETH block scan changed the exact source action")
		}
	}
	status, err := c.client.TransactionStatus(c.ctx, ethSNChain, w.transfer.hash)
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		trace("transaction status pending", &page, nil, err)
		return false
	}
	compactOK(c.t, err)
	trace("transaction status observed", &page, &status, nil)
	if status.View == nil || !status.View.Equal(*q.ExpectedView) {
		return false
	}
	if status.HostState == "unknown" || status.HostState == "pending" || status.XAPState == "awaiting_index" ||
		status.XAPState == "unobserved" || status.XAPState == "pending" {
		return false
	}
	if status.XAPState == "rejected" || status.XAPState == "mixed" {
		c.t.Fatalf("public ETH source reached a terminal non-accepted outcome: host=%s block=%+v xap=%s actions=%+v",
			status.HostState, status.Block, status.XAPState, status.Actions)
	}
	if status.HostState != "mined" || status.Block == nil || *status.Block != w.transfer.block || status.XAPState != "accepted" ||
		len(status.Actions) != 1 || status.Actions[0].State != "accepted" || status.Actions[0].Index != 0 ||
		status.Actions[0].TxID != w.original.Hash.String() || !bytes.Equal(status.Actions[0].Envelope, w.transfer.input) ||
		!bytes.Equal(status.Actions[0].Base, w.sourceBase) || !slices.Equal(status.Actions[0].Inputs, etLocalTIDs(w.inputs[:])) {
		c.t.Fatalf("public ETH transaction status did not accept the exact source H/P and ordered MINT outputs: host=%s block=%+v xap=%s actions=%+v",
			status.HostState, status.Block, status.XAPState, status.Actions)
	}
	if len(page.Actions) != 1 || page.Actions[0].TxID != w.original.Hash.String() || page.Actions[0].Position != fmt.Sprint(pos) ||
		!bytes.Equal(page.Actions[0].Envelope, w.transfer.input) || !bytes.Equal(page.Actions[0].Base, w.sourceBase) {
		c.t.Fatal("public ETH block scan changed the exact accepted source action")
	}
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: w.original.Hash.String()})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if !origin.View.Equal(*q.ExpectedView) {
		return false
	}
	if origin.TxID != w.original.Hash.String() || origin.Chain != ethSNChain || origin.HostTxID != w.transfer.hash ||
		origin.Block != w.transfer.block || origin.System {
		c.t.Fatal("public ETH P origin no longer identifies its exact original H and containing block")
	}
	nativeTD3Pool(c, page, w.fee, ref)

	spentIDs := []string{w.inputs[0].String(), w.inputs[1].String(), w.seed.old.imported.String(), w.pouts[1].String()}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: ethSNChain, IDs: spentIDs})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if !spent.View.Equal(*q.ExpectedView) || len(spent.Items) != len(spentIDs) {
		return false
	}
	for i, item := range spent.Items {
		if item.ID != spentIDs[i] || item.Spent != (i < 3) {
			c.t.Fatal("accepted ETH source did not consume its inputs and preserve the signed ETH change P:1")
		}
	}

	mintPage, ok := nativeTD3Page(c, q, ethSNChain, w.mint.block.Height, w.mint.block.Hash)
	if !ok {
		return false
	}
	nativeTD3Pool(c, mintPage, w.mintFee, ref)
	btcPage, ok := nativeTD3Page(c, q, c.chain(0), w.seed.btc.Height, w.seed.btc.Hash)
	if !ok {
		return false
	}
	if len(btcPage.Actions) != 1 || btcPage.Actions[0].TxID != w.seed.old.imported.Hash.String() ||
		!bytes.Equal(btcPage.Actions[0].Envelope, w.seed.old.payload) {
		c.t.Fatal("ETH→SN changed the earlier actual BTC→ETH antecedent")
	}
	nativeTD3Pool(c, btcPage, c.etFixtureGas(220), ref)

	targetIDs := []string{w.r.String() + ":0", w.r.String() + ":1"}
	if w.registration.height == 0 {
		if wantMature || wantSpent {
			c.t.Fatal("ETH→SN cannot be mature or spent before the actual registration block")
		}
		_, err = c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: w.r.String()})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		if errors.Is(err, indexapi.ErrNotFound) {
			return true
		}
		compactOK(c.t, err)
		c.t.Fatal("ETH→SN R acquired an accepted origin before its actual registration block")
	}
	origin, err = c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: w.r.String()})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
		return false
	}
	compactOK(c.t, err)
	if !origin.View.Equal(*q.ExpectedView) {
		return false
	}
	if origin.TxID != w.r.String() || origin.Chain != c.chain(1) || origin.HostTxID != w.r.String() ||
		origin.Block.Height != w.registration.height || origin.Block.Hash != w.registration.hash.String() || origin.System {
		c.t.Fatal("public native R origin does not identify the exact SatoshiNet registration block")
	}
	spent, err = c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(1), IDs: targetIDs})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
		return false
	}
	compactOK(c.t, err)
	if !spent.View.Equal(*q.ExpectedView) || len(spent.Items) != len(targetIDs) ||
		spent.Items[0].ID != targetIDs[0] || spent.Items[1].ID != targetIDs[1] {
		return false
	}
	if spent.Items[0].Spent {
		c.t.Fatal("ETH→SN R:0 must remain unspent while the other real native output is spent")
	}
	if spent.Items[1].Spent != wantSpent {
		if spent.Items[1].Spent {
			c.t.Fatal("ETH→SN R:1 was spent before the exact signed local respend")
		}
		return false
	}
	ethMature := ethSNViewFrontier(*q.ExpectedView, ethSNChain)
	snMature := ethSNViewFrontier(*q.ExpectedView, c.chain(1))
	ethReady := ethSNFrontierIncludes(ethMature, w.transfer.block)
	snBirth := indexapi.TransactionBlock{Height: w.registration.height, Hash: w.registration.hash.String()}
	snReady := ethSNFrontierIncludes(snMature, snBirth)
	if wantMature && (!ethReady || !snReady) {
		return false
	}
	if !wantMature && ethReady && snReady {
		c.t.Fatal("ETH→SN R:0/R:1 reached both maturity frontiers before the H+128 boundary")
	}
	for _, block := range []ethSNBlock{w.registration, w.confirmation} {
		if block.height == 0 {
			continue
		}
		p, ok := nativeTD3Page(c, q, c.chain(1), block.height, block.hash.String())
		if !ok {
			return false
		}
		if len(p.Actions) != 0 || p.Fee != nil || p.TotalFee != "0" {
			c.t.Fatal("actual SatoshiNet registration/child may add no XAP fee or second action")
		}
	}
	return true
}

func ethSNViewFrontier(view indexapi.View, chain uint32) indexapi.Frontier {
	for _, head := range view.Chains {
		if head.Chain == chain {
			return head.Mature
		}
	}
	return indexapi.Frontier{Height: -1}
}

func ethSNFrontierIncludes(front indexapi.Frontier, birth indexapi.TransactionBlock) bool {
	if front.Height > int64(birth.Height) {
		return true
	}
	return front.Height == int64(birth.Height) && front.Hash == birth.Hash
}

// Run the signed ETH source and its target registration through public RPCs.
// Source fees and spends settle first; destination spendability follows the
// observed ETH maturity and the actual SatoshiNet child.
func ethSNRun(c *compactLive, in ethSNSeed, stock *ethSNStock, report map[string]any) ethSNClaim {
	c.t.Helper()
	if stock == nil || stock.coreIndex == nil || stock.boot != in.boot || stock.core != in.core || stock.fund.out == nil ||
		in.src == nil || in.boot == nil || in.core == nil || in.boot == in.core ||
		in.preseedBlock.hash == (snhash.Hash{}) || in.preseedChild.parent != in.preseedBlock.hash ||
		in.preseedChild.height != in.preseedBlock.height+1 ||
		c.client == nil || c.root == nil || c.ethWallet == nil || c.network.Policy == nil || report == nil {
		c.t.Fatal("actual named ETH→SN source, ordinary nodes, existing BTC antecedent and raw Ethereum source are required")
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
	c.t.Log("ETH→SN phase: source and antecedent ready")
	q := etD3Wait(c, btc, eth, in.preseedChild.height, in.preseedChild.hash, func(q indexapi.Query) bool {
		return q.ExpectedView.Instance == in.old.instance
	})
	d := ethSNDeploy(c, in, q)
	v := etD3GasView(c, q, ethSNChain, in.gas, 2)
	mint, checked, inputs := ethSNMint(c, in, q, a, d, v)
	// No ETH ticks, alternative signed source, or maturity mining here.
	c.t.Log("ETH→SN phase: source mint accepted")
	q = etD3Wait(c, btc, indexapi.Frontier{Height: int64(mint.block.Height), Hash: mint.block.Hash}, in.preseedChild.height, in.preseedChild.hash,
		func(q indexapi.Query) bool { return q.ExpectedView.Instance == in.old.instance })
	v = etD3GasView(c, q, ethSNChain, in.gas, 2)
	// d was authenticated from the same held BTC head before MINT. The
	// fresh ETH view must include its immutable precision as well as H.
	v.NativeDeployments[d.Terms.Ticker] = d.Host
	v.NativeAssets[d.Terms.Ticker] = txcore.Asset{Precision: d.Terms.Precision}
	w := ethSNExport(c, in, q, a, d, v, mint, checked, inputs)
	first := indexapi.Frontier{Height: int64(w.transfer.block.Height), Hash: w.transfer.block.Hash}
	c.t.Log("ETH→SN phase: original source waiting for registration")
	var lastSource string
	w.lastSource = &lastSource
	defer func() {
		if c.t.Failed() && lastSource != "" {
			c.t.Logf("ETH→SN source wait last observation: H=%s P=%s %s", w.transfer.hash, w.original.Hash.String(), lastSource)
		}
	}()
	etD3Wait(c, btc, first, in.preseedChild.height, in.preseedChild.hash, func(q indexapi.Query) bool { return ethSNOutcome(c, q, w, false, false) })
	core := stock.coreIndex
	etD3Wait(core, btc, first, in.preseedChild.height, in.preseedChild.hash, func(q indexapi.Query) bool {
		return ethSNOutcome(core, q, w, false, false)
	})
	w.lastSource = nil
	report["target_absent_before_registration"] = true
	c.t.Log("ETH→SN phase: public broadcast and ordinary registration block")
	rBefore, rParent := stock.tip()
	resp, err := c.client.BroadcastRaw(c.ctx, c.chain(1), w.base, w.r.String())
	compactOK(c.t, err)
	if resp.Result != "submitted" || resp.HostTxID != w.r.String() {
		c.t.Fatalf("public Indexer did not submit the exact signed ETH→SN anchor: %+v", resp)
	}
	var rTx snwire.MsgTx
	rTxReader := bytes.NewReader(w.base)
	compactOK(c.t, rTx.Deserialize(rTxReader))
	if rTxReader.Len() != 0 || rTx.TxHash() != w.r || rTx.WitnessHash() != w.r {
		c.t.Fatal("ETH→SN anchor bytes differ from their canonical witnessless registration ID")
	}
	w.registration = stock.mine(&rTx, rBefore, rParent)
	ethSNCheckRBlock(c, w)
	for _, node := range []*nativeMNode{stock.boot, stock.core} {
		ethSNCheckRAt(c, node, w.r, 0, true)
		ethSNCheckRAt(c, node, w.r, 1, true)
	}
	c.t.Logf("ETH_SN_REGISTERED H=%s P0=%s P1=%s P2=%s R=%s R0=%s:0 R1=%s:1 R_block=%s:%d R_parent=%s R_slot=%d export_xap_fee=%s export_gas_fee_wei=%s registration_fee_sat=0 R0_assets=%+v R1_assets=%+v",
		w.transfer.hash, w.pouts[0].String(), w.pouts[1].String(), w.pouts[2].String(), w.r,
		w.r, w.r, w.registration.hash, w.registration.height, w.registration.parent, w.registration.index,
		w.fee, w.transfer.wei, w.baskets[0], w.baskets[1])
	etD3Wait(c, btc, first, w.registration.height, w.registration.hash, func(q indexapi.Query) bool {
		return ethSNOutcome(c, q, w, false, false)
	})
	c.t.Log("ETH→SN phase: source H+127 with actual registration child")
	behind := ethSNDepth(c, a, w.transfer, first, w.transfer.block.Height+depth-1)
	w.behind = behind
	w.confirmation = stock.plain(int(w.registration.height+1), w.registration.hash)
	if w.confirmation.height != w.registration.height+1 || w.confirmation.parent != w.registration.hash {
		c.t.Fatal("ordinary SatoshiNet confirmation block is not the actual direct child of R")
	}
	q = etD3Wait(c, btc, behind, w.confirmation.height, w.confirmation.hash, func(q indexapi.Query) bool {
		return ethSNOutcome(c, q, w, false, false)
	})
	eth127 := ethSNViewFrontier(*q.ExpectedView, ethSNChain)
	sn127 := ethSNViewFrontier(*q.ExpectedView, c.chain(1))
	if eth127.Height != int64(w.transfer.block.Height)-1 || sn127.Height != int64(w.registration.height) ||
		sn127.Hash != w.registration.hash.String() {
		c.t.Fatalf("H+127 maturity frontiers do not leave only the ETH source immature: ETH=%+v SN=%+v", eth127, sn127)
	}
	for i := range w.locks {
		walletOut, walletErr := c.client.AnchorOutput(c.ctx, q, ethSNChain, w.transfer.hash,
			snwire.OutPoint{Hash: w.r, Index: uint32(i)})
		if walletOut != nil || !errors.Is(walletErr, indexapi.ErrNotReady) {
			c.t.Fatalf("recipient wallet must keep the actual R:%d unavailable at H+127: output=%+v err=%v", i, walletOut, walletErr)
		}
	}
	etD3Wait(core, btc, behind, w.confirmation.height, w.confirmation.hash, func(q indexapi.Query) bool {
		return ethSNOutcome(core, q, w, false, false)
	})
	q = c.etQuery()
	full, raw, feeSat, feeGas := stock.prepareSpend(w, stock.fund, q)
	w.respend, w.respendRaw, w.respendFee, w.respendGas = full, raw, feeSat, feeGas
	rejectCode, rejectMessage := stock.rejectImmature(w, q, full, raw)
	c.t.Log("ETH→SN phase: source H+128 with actual SatoshiNet child")
	w.depth = ethSNDepth(c, a, w.transfer, behind, w.transfer.block.Height+depth)
	q = etD3Wait(c, btc, w.depth, w.confirmation.height, w.confirmation.hash, func(q indexapi.Query) bool {
		return ethSNOutcome(c, q, w, true, false)
	})
	etD3Wait(core, btc, w.depth, w.confirmation.height, w.confirmation.hash, func(q indexapi.Query) bool {
		return ethSNOutcome(core, q, w, true, false)
	})
	eth128 := ethSNViewFrontier(*q.ExpectedView, ethSNChain)
	sn128 := ethSNViewFrontier(*q.ExpectedView, c.chain(1))
	if eth128 != (indexapi.Frontier{Height: int64(w.transfer.block.Height), Hash: w.transfer.block.Hash}) ||
		sn128.Height != int64(w.registration.height) || sn128.Hash != w.registration.hash.String() {
		c.t.Fatalf("H+128 maturity frontiers do not include the exact ETH H and SatoshiNet R: ETH=%+v SN=%+v", eth128, sn128)
	}
	blockOuts := ethSNCheckRBlock(c, w)
	for i, blockOut := range blockOuts {
		walletOut, walletErr := c.client.AnchorOutput(c.ctx, q, ethSNChain, w.transfer.hash,
			snwire.OutPoint{Hash: w.r, Index: uint32(i)})
		if walletErr != nil || !ethSNWalletOutMatches(w, i, walletOut) || !ethSNWalletOutMatches(w, i, blockOut) ||
			walletOut.Value != blockOut.Value || walletOut.SAssets != nil || blockOut.SAssets != nil ||
			!bytes.Equal(walletOut.PkScript, blockOut.PkScript) || len(walletOut.Assets) != len(blockOut.Assets) {
			c.t.Fatalf("recipient wallet H+128 output differs from both nodes' exact R:%d: wallet=%+v block=%+v err=%v", i, walletOut, blockOut, walletErr)
		}
		for j := range walletOut.Assets {
			a, b := walletOut.Assets[j], blockOut.Assets[j]
			if a.Name != b.Name || a.BindingSat != b.BindingSat || a.Amount.Precision != b.Amount.Precision ||
				a.Amount.Value == nil || b.Amount.Value == nil || a.Amount.Value.Cmp(b.Amount.Value) != 0 {
				c.t.Fatalf("recipient wallet H+128 output changed the exact R:%d asset basket", i)
			}
		}
	}
	for _, n := range []*nativeMNode{in.boot, in.core} {
		ethSNCheckRAt(c, n, w.r, 0, true)
		ethSNCheckRAt(c, n, w.r, 1, true)
	}
	report["eth_to_sn_t"] = map[string]any{"eth_mint_h": w.mint.hash, "eth_mint_xap_fee": w.mintFee.String(), "eth_mint_wei": w.mint.wei.String(),
		"eth_export_h": w.transfer.hash, "eth_export_p": w.original.String(), "eth_export_xap_fee": w.fee.String(), "eth_export_wei": w.transfer.wei.String(),
		"eth_export_pouts":      []string{w.pouts[0].String(), w.pouts[1].String(), w.pouts[2].String()},
		"eth_change_p1_unspent": true, "r0_gas": w.baskets[0][0].Amount.Value.String(),
		"r1_assets":        w.baskets[1],
		"eth_export_block": w.transfer.block.Hash, "eth_export_slot": w.transfer.slot, "source_inputs_spent_before_target_maturity": true,
		"target_spendable_at_eth_h_plus_127": false, "target_spendable_at_eth_h_plus_128": true,
		"eth_maturity_frontier_h_plus_127": eth127, "satoshinet_maturity_frontier_h_plus_127": sn127,
		"eth_maturity_frontier_h_plus_128": eth128, "satoshinet_maturity_frontier_h_plus_128": sn128,
		"immature_respend_txid": full.TxID().String(), "immature_respend_rejected": true,
		"immature_respend_rpc_code": rejectCode, "immature_respend_rpc_message": rejectMessage,
		"immature_respend_absent_from_both_mempools": true, "same_signed_bytes_resubmitted_at_h_plus_128": true,
		"wallet_anchor_h_plus_127": "ErrNotReady", "wallet_anchor_h_plus_128_matches_r0_r1": true,
		"eth_h_plus_127": w.behind.Hash, "eth_h_plus_128": w.depth.Hash,
		"satoshinet_r": []string{w.r.String() + ":0", w.r.String() + ":1"}, "satoshinet_registration_height": w.registration.height,
		"satoshinet_registration_hash": w.registration.hash.String(), "satoshinet_registration_tx_index": w.registration.index,
		"satoshinet_confirmation_height": w.confirmation.height,
		"satoshinet_confirmation_hash":   w.confirmation.hash.String(), "satoshinet_fee_sat": 0}
	return w
}

func ethSNSpendOutcome(c *compactLive, q indexapi.Query, w ethSNClaim, full *snwire.NativeXAPFrame, block ethSNBlock) bool {
	c.t.Helper()
	if full == nil || len(w.respendRaw) == 0 || !bytes.Equal(full.FullBytes(), w.respendRaw) {
		c.t.Fatal("online and cold replay must verify the exact original signed respend bytes")
	}
	if block.height != w.confirmation.height+1 || block.parent != w.confirmation.hash || block.index == 0 ||
		!ethSNOutcome(c, q, w, true, true) {
		return false
	}
	var owned []byte
	for _, n := range []*nativeMNode{w.seed.boot, w.seed.core} {
		_, msg, raw := nativeMSNBlock(c.t, n, int(block.height), block.hash.String())
		if msg.Header.PrevBlock != block.parent || int(block.index) >= len(msg.Transactions) || !snchain.IsCoinBaseTx(msg.Transactions[0]) {
			c.t.Fatal("ordinary native respend block has an invalid observed transaction slot")
		}
		tx := msg.Transactions[block.index]
		if tx.TxHash() != full.TxID() || tx.WitnessHash() != full.WitnessID() {
			c.t.Fatal("ordinary nodes did not retain the exact actual signed R:1 respend")
		}
		var rawTx bytes.Buffer
		compactOK(c.t, tx.Serialize(&rawTx))
		if !bytes.Equal(rawTx.Bytes(), full.FullBytes()) {
			c.t.Fatal("actual native respend block changed the signed Full bytes")
		}
		if len(tx.TxIn) != 2 || tx.TxIn[0].PreviousOutPoint.Hash != w.r ||
			tx.TxIn[0].PreviousOutPoint.Index != 1 || len(tx.TxOut) != 2 ||
			tx.TxOut[0].Value != 0 || len(tx.TxOut[0].Assets) != len(w.baskets[1]) {
			c.t.Fatal("actual native respend did not consume R:1 and preserve its complete asset basket")
		}
		for i, asset := range tx.TxOut[0].Assets {
			want := w.baskets[1][i]
			if want.Amount.Value == nil || asset.Amount.Value == nil {
				c.t.Fatal("missing native asset amount")
			}
			remaining := new(big.Int).Set(want.Amount.Value)
			if want.Name.Ticker == "gas" {
				remaining.Sub(remaining, w.respendGas)
			}
			if asset.Name != want.Name || asset.BindingSat != want.BindingSat ||
				asset.Amount.Precision != want.Amount.Precision ||
				asset.Amount.Value.Cmp(remaining) != 0 {
				c.t.Fatal("actual native respend changed an asset amount, precision or binding")
			}
		}
		c.checkNativeFeePayout(msg, int32(block.height), w.respendFee, w.respendGas)
		if !bytes.Equal(tx.TxOut[0].PkScript, w.locks[0]) {
			c.t.Fatal("actual native respend changed its ordinary owned recipient script")
		}
		if owned == nil {
			owned = raw
		} else if !bytes.Equal(owned, raw) {
			c.t.Fatal("Bootstrap and Core retained different exact native respend blocks")
		}
		ethSNCheckRAt(c, n, w.r, 0, true)
		ethSNCheckRAt(c, n, w.r, 1, false)
		nativeTD3CheckR(c, n, full.TxID(), true)
	}
	page, ok := nativeTD3Page(c, q, c.chain(1), block.height, block.hash.String())
	if !ok {
		return false
	}
	if len(page.Actions) != 0 || page.Fee != nil || page.TotalFee != "0" {
		c.t.Fatal("native T respend must pay its network fee without a second XAP fee/action")
	}
	spendID := full.TxID().String() + ":0"
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: full.TxID().String()})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
		return false
	}
	compactOK(c.t, err)
	if !origin.View.Equal(*q.ExpectedView) {
		return false
	}
	if origin.TxID != full.TxID().String() || origin.Chain != c.chain(1) || origin.HostTxID != full.TxID().String() ||
		origin.Block.Height != block.height || origin.Block.Hash != block.hash.String() || origin.System {
		c.t.Fatal("public native successor origin does not identify the exact signed spend block")
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(1),
		IDs: []string{w.r.String() + ":0", w.r.String() + ":1", spendID}})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if !spent.View.Equal(*q.ExpectedView) || len(spent.Items) != 3 || spent.Items[0].ID != w.r.String()+":0" ||
		spent.Items[1].ID != w.r.String()+":1" || spent.Items[2].ID != spendID {
		return false
	}
	if spent.Items[0].Spent || !spent.Items[1].Spent || spent.Items[2].Spent {
		c.t.Fatal("public native spend must consume R:1, preserve R:0, and leave its actual new successor unspent")
	}
	walletOut, err := c.client.AnchorOutput(c.ctx, q, ethSNChain, w.transfer.hash,
		snwire.OutPoint{Hash: w.r, Index: 0})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
		return false
	}
	if err != nil || !ethSNWalletOutMatches(w, 0, walletOut) {
		c.t.Fatalf("recipient wallet must retain its exact unspent R:0 after R:1 is spent: output=%+v err=%v", walletOut, err)
	}
	walletOut, err = c.client.AnchorOutput(c.ctx, q, ethSNChain, w.transfer.hash,
		snwire.OutPoint{Hash: w.r, Index: 1})
	if walletOut != nil || !errors.Is(err, xapsdk.ErrPersonalSpent) {
		c.t.Fatalf("recipient wallet must report its exact R:1 as personally spent: output=%+v err=%v", walletOut, err)
	}
	return true
}

// Check miner payment against the one fee-paying transaction in the real block.
func (c *compactLive) checkNativeFeePayout(msg *snwire.MsgBlock, height int32, sats int64, gas *big.Int) {
	c.t.Helper()
	if len(msg.Transactions) != 2 || !snchain.IsCoinBaseTx(msg.Transactions[0]) {
		c.t.Fatal("fee check requires one coinbase and one fee-paying transaction")
	}
	var minerSats int64
	var minerAssets snwire.TxAssets
	for _, out := range msg.Transactions[0].TxOut {
		minerSats += out.Value
		compactOK(c.t, minerAssets.Merge(out.Assets))
	}
	subsidy := snchain.CalcBlockSubsidy(height, &snparams.RegressionNetParams)
	gasName := snwire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: "gas"}
	paidGas := gas.Sign() == 0 && len(minerAssets) == 0 || gas.Sign() > 0 && len(minerAssets) == 1 &&
		minerAssets[0].Name == gasName && minerAssets[0].BindingSat == 0 &&
		minerAssets[0].Amount.Precision == int(c.network.Policy.Precision()) &&
		minerAssets[0].Amount.Value != nil && minerAssets[0].Amount.Value.Cmp(gas) == 0
	if minerSats != subsidy+sats || !paidGas {
		c.t.Fatalf("coinbase at %d pays %d sats and %v, want %d sats and %s GAS units", height, minerSats, minerAssets, subsidy+sats, gas)
	}
}
