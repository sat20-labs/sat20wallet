//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"path/filepath"
	"slices"
	"strings"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	assetcommon "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snbtcec "github.com/sat20-labs/satoshinet/btcec"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	ethraw "github.com/sat20-labs/xap-indexer/indexer/ethereum"
	"github.com/sat20-labs/xap-indexer/indexer/ethereum/rpcclient"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	etD3Chain = uint32(sncommon.DevXAPETHChain)
	etD3At    = chainreader.SatoshiNetNativeTETHD3Height
	etD3Next  = etD3At + 1
)

type etD3Arrival struct {
	boot, core               *nativeMNode
	arrival                  *chainreader.SatoshiNetNativeTProfile
	bootstrap                snbtcec.SerializedKey
	original                 compactTOriginal
	btc                      chainindex.Evidence
	gasRef                   string
	anchor                   *snwire.MsgTx
	bridge, regBlock, parent snhash.Hash
}

// These are fixture expectations, not a service DTO or an admissibility
// oracle. Only the paired private effective read may satisfy this contract.
// Before the child: unselectable. After the child: available. With first:
// consumed at that exact Ethereum slot. No legacy read can stand in for it.
type etD3Want struct {
	id, reg              envelope.OutPoint
	witness              envelope.TxID
	block, parent, child snhash.Hash
	gas                  txcore.NativeDeployment
	feeRef               asset.Ref
	precision            uint8
	amount               *big.Int
	condition            []byte
	first                *etLocalTAction
}

type etD3Observe func(*compactLive, indexapi.Query, etD3Want) bool

// The existing owner controller needs separate enrollment for these two
// ops. Neither a stock RPC nor BTC D3 ops 7/8 are a substitute.
type etD3Control func(*compactLive, *nativeMNode, byte, int, snhash.Hash, snhash.Hash, snhash.Hash, []byte) (snhash.Hash, []byte)

func etD3GasView(c *compactLive, q indexapi.Query, chain uint32, ref asset.Ref, precision uint8) txcore.View {
	c.t.Helper()
	v, err := etD3GasViewAt(c, q, chain, ref, precision)
	compactOK(c.t, err)
	return v
}

// Polling callers can retry the entire held-view predicate on a transient
// query failure. Strict callers still use etD3GasView.
func etD3GasViewAt(c *compactLive, q indexapi.Query, chain uint32, ref asset.Ref, precision uint8) (txcore.View, error) {
	c.t.Helper()
	v, reply, err := c.client.CompactPublicDeploymentView(c.ctx, q, chain, []asset.Ref{ref}, c.network)
	if err != nil {
		return txcore.View{}, err
	}
	d, dep := v.NativeDeployments["gas"]
	a, exists := v.NativeAssets["gas"]
	if q.ExpectedView == nil || !reply.View.Equal(*q.ExpectedView) || v.Context.Chain != chain ||
		!v.GasReady || v.Policy.GasRef != ref || !dep || !exists || d.HostChain != c.chain(0) ||
		a.Key != c.network.Policy.AssetKey() || a.Precision != precision {
		c.t.Fatal("ETH D3 did not obtain the actual registered BTC Gas deployment at this view")
	}
	return v, nil
}

// Check the exact ETH destination before wallet signing and again in the
// Full accepted by the SatoshiNet reader.
func etD3Full(c *compactLive, in etD3Arrival, p *chainreader.SatoshiNetNativeTProfile, q indexapi.Query,
	addr ethcommon.Address, ref asset.Ref) (*snwire.NativeXAPFrame, etD3Want, *big.Int) {
	c.t.Helper()
	o, r := in.original, in.anchor.TxHash()
	prev := in.anchor.TxOut[0]
	name := snwire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: "gas"}
	if prev == nil || prev.Value != 0 || prev.SAssets != nil || len(prev.Assets) != 1 || prev.Assets[0].Name != name ||
		prev.Assets[0].BindingSat != 0 || prev.Assets[0].Amount.Value == nil || prev.Assets[0].Amount.Value.Cmp(o.exportGas) != 0 ||
		prev.Assets[0].Amount.Precision != int(o.precision) || o.exportGas.Cmp(d3GasUnits(1000, o.precision)) != 0 || !bytes.Equal(prev.PkScript, o.lock) {
		c.t.Fatal("ETH D3 must consume the actual transparent zero-sat R:0 with the original 1000 Gas")
	}
	sn := c.chain(1)
	v := etD3GasView(c, q, sn, ref, o.precision)
	deploy := v.NativeDeployments["gas"]
	registration := snwire.OutPoint{Hash: r, Index: 0}
	id := envelope.OutPoint{Hash: envelope.TxID(r), Index: 0}
	fee := new(big.Int)
	condition, err := txcore.EncodeEthereumEOACondition(etD3Chain, [20]byte(addr))
	compactOK(c.t, err)
	route, err := sncommon.EncodeDescendD3(sncommon.DescendD3Payload{
		Destination: sncommon.DevXAPETHChain, Kind: sncommon.DescendD3XAP, PayScript: condition})
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: o.universe, ExecChain: [2]byte{1, 2}}
	budget := min(indexapi.MaxSignedTransactionBytes, c.network.Budget.Bytes)
	base, err := xapsdk.PrepareNativeDeAnchor(ctx, registration, prev, route, budget)
	compactOK(c.t, err)
	tx, _, err := snwire.ParseNativeXAPTransparentBase(base.BaseBytes(), ctx, snwire.TxVersion, budget)
	compactOK(c.t, err)
	if len(tx.TxIn) != 1 || tx.TxIn[0] == nil || tx.TxIn[0].PreviousOutPoint != registration || len(tx.TxOut) != 1 || tx.TxOut[0] == nil {
		c.t.Fatal("ETH D3 Base changed the sole actual R:0 input or output")
	}
	got, err := sncommon.ParseDescendD3Script(tx.TxOut[0].PkScript)
	compactOK(c.t, err)
	if got.Kind != sncommon.DescendD3XAP || got.Destination != sncommon.DevXAPETHChain ||
		!bytes.Equal(got.PayScript, append([]byte{1}, addr[:]...)) || !bytes.Equal(got.PayScript, condition) {
		c.t.Fatal("ETH D3 Base changed the signed EOA condition or introduced a foreign target")
	}
	before := snscript.NativeXAPPrevout{Output: prev, Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{
		name: {Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: deploy.HostTxID}, Precision: o.precision},
	}}
	owner, err := xapsdk.NewHostWallet(c.root, nativeMRecvSub)
	compactOK(c.t, err)
	prevouts := map[snwire.OutPoint]snscript.NativeXAPPrevout{registration: before}
	full, err := owner.SignNativeXAPTransparent(base, ctx, prevouts, snscript.SigHashDefault, budget)
	compactOK(c.t, err)
	compactOK(c.t, snscript.CheckNativeXAPTransparentKeyPathSignatures(full.FullBytes(), ctx, snwire.TxVersion, full.TxID(), full.WitnessID(),
		prevouts, budget))
	signed, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, budget)
	compactOK(c.t, err)
	obs, candidate, err := p.ReadTETHD3Candidate(full.FullBytes())
	compactOK(c.t, err)
	amount := o.exportGas
	if len(signed.TxIn[0].Witness) != 1 || len(signed.TxIn[0].Witness[0]) != 64 ||
		full.TxID() != base.TxID() || !bytes.Equal(full.BaseBytes(), base.BaseBytes()) ||
		full.WitnessID() == full.TxID() || obs.Registration != id || obs.ID != envelope.TxID(full.TxID()) ||
		obs.WitnessID != envelope.TxID(full.WitnessID()) || candidate.Source != (envelope.OutPoint{Hash: obs.ID, Index: 0}) ||
		candidate.Destination != etD3Chain || candidate.EOA != [20]byte(addr) || candidate.Value != 0 ||
		!bytes.Equal(candidate.PayScript, condition) || len(candidate.Assets) != 1 || candidate.Assets[0].Name != name ||
		candidate.Assets[0].Amount.Value.Cmp(amount) != 0 ||
		prev.Assets[0].Amount.Value.Cmp(o.exportGas) != 0 || !c.etQuery().ExpectedView.Equal(*q.ExpectedView) {
		c.t.Fatal("ETH D3 finalized witness must preserve R, ETH-only lock, exact Gas, and the same effective view")
	}
	return full, etD3Want{id: candidate.Source, reg: id, witness: obs.WitnessID, parent: in.parent,
		gas: deploy, feeRef: ref, precision: o.precision, amount: new(big.Int).Set(amount), condition: condition}, fee
}

// The exact fixed private node archive proves SN provenance, not Ethereum
// custody. Compare the independently committed bytes on both stock nodes.
func etD3Archive(c *compactLive, n *nativeMNode, in etD3Arrival, want etD3Want, raw []byte) {
	c.t.Helper()
	client, err := rpcclient.New(n.endpoint)
	compactOK(c.t, err)
	o, e := in.original, in.btc
	b, err := client.ReadNativeTETHD3Archive(c.ctx, rpcclient.NativeFArchiveQuery{
		HostTxID: want.id.Hash.String(), SourceInstance: o.instance, SourceGenesis: e.Genesis, Universe: indexapi.Hex(o.universe)})
	compactOK(c.t, err)
	var a nativeTD3Archive // exact shared JSON layout, differently sealed mode and source reader
	compactOK(c.t, json.Unmarshal(b, &a))
	canonical, err := json.Marshal(a)
	compactOK(c.t, err)
	confirm := ""
	if want.child != (snhash.Hash{}) {
		confirm = want.child.String()
	}
	o0 := a.Origin
	if !bytes.Equal(b, canonical) || a.Mode != "sn-native-t-eth-d3/h35/v1" || a.Universe != indexapi.Hex(o.universe) ||
		a.Instance != o.instance || a.Genesis != e.Genesis || a.Height != int32(etD3At) || a.Parent != want.parent.String() ||
		a.Block != want.block.String() || a.Slot != 1 || a.N != want.id.Hash.String() || a.W != want.witness.String() ||
		a.SHA256 != indexapi.Hex(sha256.Sum256(raw)) || a.Confirmation != confirm ||
		a.Birth != (nativeTD3ArchiveBirth{TxID: want.reg.Hash.String(), Vout: 0, Height: nativeMRegister,
			Block: in.regBlock.String(), Parent: in.bridge.String(), Slot: 1, Child: want.parent.String()}) ||
		o0.Host != o.host.String() || o0.Witness != o.witness.String() || o0.Height != e.Height || o0.Block != e.Hash ||
		o0.Parent != e.ParentHash || o0.Slot != 1 || o0.Carrier != o.carrier || o0.Original != o.original.Hash.String() ||
		o0.Vout != o.original.Index || len(o0.SourceSpends) != 1 || o0.SourceSpends[0].TxID != o.bonded.Hash.String() ||
		o0.SourceSpends[0].Vout != o.bonded.Index {
		c.t.Fatal("ETH D3 private node archive lost actual H/W/P:n, R, signed B35, or real h36")
	}
}

func etD3Actor(c *compactLive, sub uint32) etLocalTActor {
	c.t.Helper()
	w := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if w == nil {
		c.t.Fatal("ETH D3 requires an independently owned Ethereum subaccount")
	}
	w.SetSubAccount(sub)
	s, err := w.GetEthereumAddress()
	compactOK(c.t, err)
	if !ethcommon.IsHexAddress(s) || ethcommon.HexToAddress(s) == (ethcommon.Address{}) {
		c.t.Fatal("invalid ETH D3 recipient EOA")
	}
	return etLocalTActor{wallet: w, addr: ethcommon.HexToAddress(s)}
}

func etD3Head(c *compactLive, slot byte) indexapi.Frontier {
	c.t.Helper()
	var h uint64
	var hash string
	if slot == 0 {
		h = c.tip(slot)
		regtestRPC(c.t, c.btc, "getblockhash", []any{h}, false, &hash)
	} else if slot == 2 {
		var b *struct{ Hash, Number string }
		regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{"latest", false}, false, &b)
		if b == nil || !strings.HasPrefix(b.Hash, "0x") {
			c.t.Fatal("Geth ETH D3 fixture did not report its actual latest block")
		}
		h = ethQuantity(c.t, b.Number)
		hash = strings.TrimPrefix(b.Hash, "0x")
	} else {
		c.t.Fatalf("unsupported D3 fixture source slot: %d", slot)
	}
	if !chainindex.ValidHash(hash) {
		c.t.Fatal("invalid actual fixture frontier")
	}
	return indexapi.Frontier{Height: int64(h), Hash: hash}
}

func etD3Wait(c *compactLive, btc, eth indexapi.Frontier, h uint64, sn snhash.Hash,
	check func(indexapi.Query) bool) (held indexapi.Query) {
	c.t.Helper()
	// Existing exact BTC/SN live fence, plus the actual EIP host, all in one View.
	// Unlike BTC-bound D3 there is no BTC target or saved BTC check cut.
	var tip indexapi.Frontier
	var ok, passed bool
	stage := "BTC/SN frontier"
	defer func() {
		if !passed {
			c.t.Logf("ETH D3 boundary: stage=%s ETH=%v present=%t want=%v", stage, tip, ok, eth)
		}
	}()
	nativeTD3Wait(c, btc, int(h), sn, func(q indexapi.Query) bool {
		stage = "ETH frontier"
		tip, ok = q.ExpectedView.Tip(etD3Chain)
		if !ok || tip != eth {
			return false
		}
		stage = "ETH scoped predicate"
		if !check(q) {
			return false
		}
		stage = "view recheck"
		held = q
		return true
	})
	passed = true
	return held
}

// The initial N:0 is a real SatoshiNet outpoint whose only custody is on
// Ethereum. Do not pass it to the old local-only P:n input lookup. The paired
// typed reader must certify it at the held view before any ETH signature.
func etD3First(c *compactLive, q indexapi.Query, v txcore.View, claim etD3Want,
	a, b etLocalTActor) etLocalTAction {
	c.t.Helper()
	basket := []txcore.TieredPublicAsset{{Ticker: "gas", Precision: claim.precision, Amount: claim.amount}}
	action := etD3Pay(c, q, v, claim, a, b, basket)
	if action.fee.Cmp(d3GasUnits(15, claim.precision)) != 0 {
		c.t.Fatal("single-GAS ETH departure must pay the actual 15 GAS tariff")
	}
	return action
}

func etD3Pay(c *compactLive, q indexapi.Query, v txcore.View, claim etD3Want,
	a, b etLocalTActor, assets []txcore.TieredPublicAsset) etLocalTAction {
	c.t.Helper()
	ctx := v.Context
	if v.NativeDeployments["gas"] != claim.gas || ctx.Chain != etD3Chain || a.addr == b.addr || claim.child == (snhash.Hash{}) ||
		!bytes.Equal(claim.condition, append([]byte{1}, a.addr[:]...)) {
		c.t.Fatal("ETH D3 unlock must spend the actual mature N:0 to the genuine receiving EOA")
	}
	ids := []envelope.OutPoint{claim.id}
	record := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: ctx.Chain, Entries: len(assets)}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, ctx.Chain, v.Height, ids, etLocalTFeeInputs{claim.id: record},
		[]txcore.TieredFeeRecord{record}, new(big.Int))
	compactOK(c.t, err)
	basket := slices.Clone(assets)
	if len(basket) == 0 || basket[0].Ticker != "gas" || basket[0].Precision != claim.precision ||
		basket[0].Amount.Cmp(claim.amount) != 0 {
		c.t.Fatal("ETH departure basket differs from the authenticated GAS leg")
	}
	basket[0].Amount = new(big.Int).Sub(basket[0].Amount, fee)
	lock, err := txcore.EncodeEthereumEOACondition(ctx.Chain, [20]byte(b.addr))
	compactOK(c.t, err)
	body, err := txcore.EncodeTieredTransfer(txcore.TieredTransfer{Context: ctx, Fee: fee, ExtraFee: new(big.Int),
		Inputs:  []envelope.TxIn{{PreviousOutPoint: claim.id, Sequence: ^uint32(0)}},
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: ctx.Chain, PublicCondition: lock, PublicAssets: basket}}}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	frame := envelope.Envelope{Operation: envelope.Transfer, Data: body}
	data, err := envelope.Encode(frame, c.network.Budget.Bytes)
	compactOK(c.t, err)
	parsed, err := txcore.ParseEthereumTransparentTransfer(frame, ctx, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if fee.Sign() <= 0 || basket[0].Amount.Sign() <= 0 || !slices.Equal(parsed.Inputs(), ids) {
		c.t.Fatal("ETH first spend must pay the local GAS tariff from the confirmed departure")
	}
	var nonce, balance, code string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{a.addr.Hex(), "pending"}, false, &nonce)
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{a.addr.Hex(), "pending"}, false, &balance)
	regtestRPC(c.t, c.eth, "eth_getCode", []any{a.addr.Hex(), "latest"}, false, &code)
	if code != "0x" || ethQuantity(c.t, balance) <= uint64(etLocalTMaxFee) {
		c.t.Fatal("ETH D3 recipient lacks ordinary native wei funding distinct from the XAP basket")
	}
	chainID := big.NewInt(1337)
	intent := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: chainID, Nonce: ethQuantity(c.t, nonce), Gas: 250000,
		GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &a.addr, Value: new(big.Int), Data: data})
	raw := c.signETIntent(a.wallet, a.addr, intent, big.NewInt(etLocalTMaxFee))
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	signer := ethtypes.NewLondonSigner(chainID)
	from, err := ethtypes.Sender(signer, &signed)
	compactOK(c.t, err)
	canonical, err := signed.MarshalBinary()
	compactOK(c.t, err)
	if from != a.addr || signed.To() == nil || *signed.To() != a.addr || signed.Type() != ethtypes.DynamicFeeTxType ||
		signed.ChainId().Cmp(chainID) != 0 || signed.Value().Sign() != 0 || signer.Hash(&signed) != signer.Hash(intent) ||
		!bytes.Equal(signed.Data(), data) || !bytes.Equal(canonical, raw) {
		c.t.Fatal("native EIP-1559 signature does not cover the pinned N:0 and its complete transfer calldata")
	}
	checkWalletHeads(c, q.ExpectedView, c.etQuery().ExpectedView)
	host := signed.Hash().Hex()
	c.etBroadcast(ctx.Chain, raw, host)
	precisions := make(map[string]uint8, len(assets))
	for _, asset := range assets {
		precisions[asset.Ticker] = asset.Precision
	}
	baseTx, err := parsed.ReconstructTransaction(precisions, c.network.Budget.Bytes)
	compactOK(c.t, err)
	baseFrame, err := baseTx.BuildFrame(nil, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	base := baseFrame.BaseBytes()
	p, outs, err := parsed.CanonicalIDs(strings.TrimPrefix(host, "0x"), base, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(outs) != 1 || outs[0].Index != 0 || outs[0].Hash != p || outs[0] == claim.id || p.String() == strings.TrimPrefix(host, "0x") {
		c.t.Fatal("ETH D3 first spend must publish a distinct dense Ethereum-local P:0")
	}
	point, parent, slot, nativeFee := c.etLocalTNative(host, raw)
	old, ok := q.ExpectedView.Tip(etD3Chain)
	if !ok || int64(point.Height) != old.Height+1 || parent != old.Hash {
		c.t.Fatal("ETH D3 first spend did not land in the actual next canonical Ethereum block")
	}
	return etLocalTAction{label: "eth_d3_first", host: host, parent: parent, block: point, slot: slot, p: p, inputs: ids,
		out: etLocalTNote{id: outs[0], owner: b.addr, basket: basket}, from: from, raw: raw, data: data, base: base, fee: fee, nativeFee: nativeFee}
}

// Independent exact host replay: verify the signature/calldata, receipt root,
// and ordinary From at its original execution slot, then compare the actual
// EIP-1559 wei debit with the receipt. This does not install an effect.
func etD3VerifyETH(c *compactLive, src *ethraw.RawIndex, a etLocalTAction, v txcore.View, previous txcore.SemiPrevious) txcore.SemiPrevious {
	c.t.Helper()
	compactOK(c.t, src.SyncTo(c.ctx, a.block.Height))
	e, err := src.XAPRawEvidence(c.ctx, chainindex.EvidenceRequest{Height: a.block.Height, BlockHash: a.block.Hash})
	compactOK(c.t, err)
	if e.Chain != etD3Chain || "0x"+e.Genesis != c.ethID.Genesis || e.Height != a.block.Height || e.Hash != a.block.Hash || e.ParentHash != a.parent {
		c.t.Fatal("ETH D3 verification did not observe the exact canonical host and parent")
	}
	at := chainindex.CarrierQuery{Height: e.Height, BlockHash: e.Hash, TxIndex: a.slot, CarrierIndex: 0}
	host := strings.TrimPrefix(a.host, "0x")
	h, err := src.VerifyRegtestTransparentTransferSender(c.ctx, e, at, v.Context, host, c.network.Budget.Bytes)
	compactOK(c.t, err)
	v.Height = e.Height
	terms, err := h.PreflightTerms(v, []txcore.SemiPrevious{previous}, map[string]uint8{"gas": v.Policy.Gas.Precision}, c.network.Budget)
	compactOK(c.t, err)
	if terms.HostTxID != host || terms.TxID != a.p || terms.Position != at || terms.Sender != a.from ||
		!slices.Equal(terms.Inputs, a.inputs) || !bytes.Equal(terms.Calldata, a.data) || !bytes.Equal(terms.Base, a.base) || terms.Fee.Cmp(a.fee) != 0 || len(terms.Outputs) != 1 {
		c.t.Fatal("authenticated EOA, ordered N/P reference, signed calldata or XAP fee does not match the actual host")
	}
	out := terms.Outputs[0]
	pub := out.Descriptor.PublicAssets
	if out.ID != a.out.id || out.Address != a.out.owner || len(pub) != 1 || len(a.out.basket) != 1 || pub[0].Ticker != "gas" ||
		pub[0].Amount.Cmp(a.out.basket[0].Amount) != 0 {
		c.t.Fatal("authenticated ETH local P:0 does not equal the exact one-entry Gas successor")
	}
	var block ethtypes.Block
	compactOK(c.t, rlp.DecodeBytes(e.Block, &block))
	if uint64(a.slot) >= uint64(len(block.Transactions())) || uint64(a.slot) >= uint64(len(e.Receipts)) {
		c.t.Fatal("exact Ethereum transaction/receipt slot is absent")
	}
	native := block.Transactions()[a.slot]
	got, err := native.MarshalBinary()
	compactOK(c.t, err)
	var receipt, prevReceipt ethtypes.Receipt
	compactOK(c.t, receipt.UnmarshalBinary(e.Receipts[a.slot]))
	if a.slot > 0 {
		compactOK(c.t, prevReceipt.UnmarshalBinary(e.Receipts[a.slot-1]))
	}
	base := block.BaseFee()
	if base == nil || receipt.Status != ethtypes.ReceiptStatusSuccessful || receipt.CumulativeGasUsed <= prevReceipt.CumulativeGasUsed || !bytes.Equal(got, a.raw) {
		c.t.Fatal("ETH native fee requires the actual signed block and successful receipt gas")
	}
	price := new(big.Int).Add(base, native.GasTipCap())
	if price.Cmp(native.GasFeeCap()) > 0 {
		price = native.GasFeeCap()
	}
	wei := new(big.Int).Mul(price, new(big.Int).SetUint64(receipt.CumulativeGasUsed-prevReceipt.CumulativeGasUsed))
	if wei.Sign() <= 0 || wei.Cmp(a.nativeFee) != 0 {
		c.t.Fatal("actual ETH fee does not agree with receipt gas times its EIP-1559 price")
	}
	return txcore.SemiPrevious{ID: out.ID, Context: v.Context, Num: out.ID.Index, Output: out.Descriptor}
}

// The future paired launcher must supply the actual owned three-host sidecar,
// T arrival cut, inherited FD control and private typed effective observer.
// No independent Test entrypoint enables a partially wired E-D3 profile.
func etD3Run(c *compactLive, in etD3Arrival, control etD3Control, observe etD3Observe, report map[string]any) {
	c.t.Helper()
	o := in.original
	if control == nil || observe == nil || report == nil || in.boot == nil || in.core == nil || in.boot == in.core ||
		in.boot.conn == nil || in.core.conn == nil || c.sn != in.boot.endpoint ||
		in.arrival == nil || in.anchor == nil || len(in.anchor.TxOut) != 1 || o.exportGas == nil || o.fee == nil ||
		c.dir != regtestRunDir(c.t) || !c.nativeT || c.client == nil || c.root == nil || c.network.Policy == nil ||
		len(c.network.Slots) != 3 || c.chain(0) != 2 || c.chain(1) != 258 || c.chain(2) != etD3Chain || c.ethID.ChainID != "0x539" ||
		compactETMode() || nativeTD3Mode(c.t) != "" || o.fee.Cmp(d3GasUnits(220, o.precision)) != 0 {
		c.t.Fatal("ETH D3 is a distinct owned BTC/SatoshiNet/Geth T route with actual custody and finite controller scope")
	}
	ethAddr := compactFLocal(c.t, c.eth, false)
	for _, n := range []string{c.btc, in.boot.endpoint, in.core.endpoint} {
		if compactFLocal(c.t, n, true) == ethAddr {
			c.t.Fatal("ETH D3 requires an independent actual Geth endpoint")
		}
	}
	var chainID string
	var genesis struct{ Hash string }
	regtestRPC(c.t, c.eth, "eth_chainId", []any{}, false, &chainID)
	regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{"0x0", false}, false, &genesis)
	if chainID != c.ethID.ChainID || genesis.Hash != c.ethID.Genesis || !strings.HasPrefix(genesis.Hash, "0x") {
		c.t.Fatal("ETH D3 needs the actual owned Geth genesis and chain ID")
	}
	s, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	snGenesis, ethGenesis := snparams.RegressionNetParams.GenesisHash.String(), strings.TrimPrefix(genesis.Hash, "0x")
	if !s.Ready || s.Identity.Instance != o.instance || o.instance != c.instance || s.Identity.Universe != indexapi.Hex(o.universe) ||
		len(s.Identity.Hosts) != 3 || s.Identity.IssuanceChain != c.chain(0) || len(s.Identity.Relations) != 1 {
		c.t.Fatal("ETH D3 must use the same actual T source instance and exactly three authenticated hosts")
	}
	for i, h := range s.Identity.Hosts {
		if h.Chain != c.chain(byte(i)) || h.Network != "regtest" || h.Genesis != [3]string{in.btc.Genesis, snGenesis, ethGenesis}[i] ||
			h.StartHeight != 0 {
			c.t.Fatal("ETH D3 source host identity or activation changed")
		}
	}
	p, err := chainreader.NewSatoshiNetNativeTETHD3Profile(chainreader.HostConfig{Chain: c.chain(1), Network: "regtest",
		Genesis: snGenesis, ActivationHeight: 0}, nativeMBridge, snwire.TxVersion, in.bootstrap, o.universe, ethGenesis)
	compactOK(c.t, err)
	reader, err := ethraw.NewReader(c.eth, chainID, genesis.Hash, s.Identity.Hosts[2].StartHeight)
	compactOK(c.t, err)
	src, err := ethraw.OpenRawIndex(filepath.Join(c.t.TempDir(), "eth-d3-raw"), reader, etD3Chain)
	compactOK(c.t, err)
	c.t.Cleanup(func() { compactOK(c.t, src.Close()) })
	refNum, err := indexapi.DecimalUint(in.gasRef)
	compactOK(c.t, err)
	ref := asset.Ref(refNum)
	a, b := etD3Actor(c, 4), etD3Actor(c, 5)
	if a.addr == b.addr {
		c.t.Fatal("ETH D3 needs distinct ordinary EOA for first and second actual spend")
	}
	c.fundETLocalT(a.addr)
	c.fundETLocalT(b.addr)
	btc, eth := etD3Head(c, 0), etD3Head(c, 2)
	if btc.Height != int64(in.btc.Height)+nativeMBTCDepth {
		c.t.Fatal("ETH D3 must start at the completed original BTC H+6, without any new BTC target")
	}
	r := in.anchor.TxHash()
	for _, n := range []*nativeMNode{in.boot, in.core} {
		nativeTD3CheckR(c, n, r, true)
	}
	origin := func(q indexapi.Query) bool { return nativeTD3Origin(c, q, o, in.btc, in.gasRef) }
	q := etD3Wait(c, btc, eth, nativeMChild, in.parent, origin)
	full, want, fee := etD3Full(c, in, p, q, a.addr, ref)
	want.block, _ = control(c, in.boot, 9, int(etD3At), in.parent, r, snhash.Hash{}, full.FullBytes())
	_, stock, raw := nativeMSNBlock(c.t, in.boot, int(etD3At), want.block.String())
	obs, actual, err := p.ReadObservedTETHD3Full(chainindex.Evidence{Chain: c.chain(1), Genesis: snGenesis, Height: etD3At,
		Hash: want.block.String(), ParentHash: in.parent.String(), Encoding: "satoshinet-wire", Block: raw})
	compactOK(c.t, err)
	if stock.Header.PrevBlock != in.parent || len(stock.Transactions) != 2 || !snchain.IsCoinBaseTx(stock.Transactions[0]) ||
		obs.TxIndex != 1 || obs.ID != want.id.Hash || obs.WitnessID != want.witness || obs.Registration != want.reg || !bytes.Equal(actual, full.FullBytes()) {
		c.t.Fatal("actual approved stock h35 does not contain the exact signed ETH D3 FF at slot one")
	}
	control(c, in.core, 10, int(etD3At), in.parent, r, want.block, raw)
	_, _, other := nativeMSNBlock(c.t, in.core, int(etD3At), want.block.String())
	if !bytes.Equal(raw, other) {
		c.t.Fatal("Core did not independently commit the same approved ETH D3 block")
	}
	for _, n := range []*nativeMNode{in.boot, in.core} {
		etD3Archive(c, n, in, want, raw)
		nativeTD3CheckR(c, n, r, false)
		nativeTD3CheckR(c, n, full.TxID(), false) // OP_RETURN N:0 is never an SN UTXO.
	}
	settled := func(q indexapi.Query) bool {
		p, ok := nativeTD3Page(c, q, c.chain(1), etD3At, want.block.String())
		if !ok {
			return false
		}
		if len(p.Actions) != 0 {
			c.t.Fatal("native h35 D3 must not publish a legacy SatoshiNet carrier action")
		}
		nativeTD3Pool(c, p, fee, in.gasRef)
		if want.child != (snhash.Hash{}) {
			child, ok := nativeTD3Page(c, q, c.chain(1), etD3Next, want.child.String())
			if !ok {
				return false
			}
			if len(child.Actions) != 0 || child.Fee != nil {
				c.t.Fatal("ordinary h36 only matures D3; it does not debit or charge the source again")
			}
		}
		return origin(q) && nativeFChangePresence(c, q, want.reg, true) &&
			nativeTD3InputOnChain(c, q, c.chain(1), []string{want.reg.String()}, []bool{true}) && observe(c, q, want)
	}
	etD3Wait(c, btc, eth, etD3At, want.block, settled) // explicitly not selectable without the real child
	want.child = nativeTPlain(c, in.boot, in.core, in.arrival, int(etD3Next), want.block, full.TxID())
	for _, n := range []*nativeMNode{in.boot, in.core} {
		etD3Archive(c, n, in, want, raw)
	}
	q = etD3Wait(c, btc, eth, etD3Next, want.child, settled)
	v := etD3GasView(c, q, etD3Chain, ref, want.precision)
	first := etD3First(c, q, v, want, a, b)
	prev := txcore.SemiPrevious{ID: want.id, Context: envelope.Context{Universe: o.universe, Chain: c.chain(1)}, Num: 0,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: etD3Chain,
			PublicCondition: want.condition, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: want.amount}}}}
	local := etD3VerifyETH(c, src, first, v, prev)
	c.readETLocalT(first, ref)
	want.first = &first
	firstTip := indexapi.Frontier{Height: int64(first.block.Height), Hash: first.block.Hash}
	q = etD3Wait(c, btc, firstTip, etD3Next, want.child, settled)
	c.etLocalTSpent(q, []envelope.OutPoint{first.out.id}, []bool{false})
	v = etD3GasView(c, q, etD3Chain, ref, want.precision)
	second := c.postETLocalT("eth_d3_local_forward", b, a.addr, []etLocalTNote{first.out}, ref, 15)
	if second.parent != first.block.Hash || second.block.Height != first.block.Height+1 || second.p == first.p || second.out.id == want.id ||
		v.NativeDeployments["gas"] != want.gas || len(second.out.basket) != 1 || second.out.basket[0].Amount.Cmp(d3GasUnits(970, want.precision)) != 0 {
		c.t.Fatal("actual first ETH-local P:0 must be spent by B and conserve 1000 GAS less two independent 15-GAS fees")
	}
	etD3VerifyETH(c, src, second, v, local)
	c.readETLocalT(second, ref)
	lastTip := indexapi.Frontier{Height: int64(second.block.Height), Hash: second.block.Hash}
	q = etD3Wait(c, btc, lastTip, etD3Next, want.child, func(q indexapi.Query) bool {
		if !settled(q) {
			return false
		}
		for _, a := range []etLocalTAction{first, second} {
			page, ok := nativeTD3Page(c, q, etD3Chain, a.block.Height, a.block.Hash)
			if !ok {
				return false
			}
			nativeTD3Pool(c, page, a.fee, in.gasRef)
		}
		return true
	})
	c.etLocalTSpent(q, []envelope.OutPoint{first.out.id, second.out.id}, []bool{true, false})
	if !c.etQuery().ExpectedView.Equal(*q.ExpectedView) {
		c.t.Fatal("ETH D3 final debit and fee readbacks did not hold one view")
	}
	report["eth_d3"] = map[string]any{"native_outpoint": want.id.String(), "witness": want.witness.String(),
		"satoshinet_h35": want.block.String(), "satoshinet_h36": want.child.String(), "satoshinet_fee_sat": 0,
		"satoshinet_xap_fee": fee.String(), "custody_gas": want.amount.String(), "recipient": a.addr.Hex(),
		"first_host": first.host, "first_p0": first.out.id.String(), "first_xap_fee": first.fee.String(), "first_native_fee_wei": first.nativeFee.String(),
		"second_host": second.host, "second_p0": second.out.id.String(), "second_xap_fee": second.fee.String(), "second_native_fee_wei": second.nativeFee.String()}
}
