package xap_test

import (
	"bytes"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

const etFullEnv = "XAP_SDK_ET_LOCAL_F"
const etFullChain = uint32(envelope.Ethereum)<<8 | uint32(envelope.Regtest)

func checkETFullSelection(t *testing.T) bool {
	t.Helper()
	v, set := os.LookupEnv(etFullEnv)
	if !set || v == "0" {
		return false
	}
	localT, hasLocalT := os.LookupEnv(etLocalTEnv)
	if v != "1" || !compactETMode() && os.Getenv(ethSNMode) != "1" || os.Getenv("XAP_SDK_COMPACT") != "1" || os.Getenv("XAP_SDK_BTC_SN") != "1" ||
		(hasLocalT && localT != "0") || os.Getenv(compactNativeMMode) == "1" || compactM2Enabled() ||
		os.Getenv(compactNativeFMode) == "1" || os.Getenv(compactNativeTMode) == "1" ||
		os.Getenv("XAP_SDK_BTC_NATIVE_T_D3") != "" || os.Getenv("XAP_DEPLOYMENT") == "1" || os.Getenv("XAP_DEPLOYMENT_BOUNDARY") == "1" ||
		os.Getenv("XAP_GAS_MULTIBATCH") == "1" || os.Getenv("XAP_PSXT") == "1" {
		t.Fatal("local ETH F requires its exclusive owned E-T fixture")
	}
	return true
}

func checkETFullMode(t *testing.T) bool {
	t.Helper()
	if !checkETFullSelection(t) {
		return false
	}
	if os.Getenv("XAP_SDK_ET_TOPOLOGY") != "1" && os.Getenv(ethSNMode) != "1" {
		t.Fatal("local ETH F needs the actual owned live three-host topology")
	}
	return true
}

type etFullLeg uint8

const (
	etFullMint etFullLeg = iota + 1 // real locally born T Gas -> F1 + explicit T Gas change
	etFullMix                       // original F MINT P:0 + separate local T Gas -> one F2
	etFullMove                      // original F2 -> the next owner's F2
)

type etFullShape struct {
	op              envelope.Operation
	inputs, outputs []txcore.TieredFeeRecord
	fee             int64
}

func (k etFullLeg) shape() etFullShape {
	t1 := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: etFullChain, Entries: 1}
	f1 := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: etFullChain, Entries: 1}
	f2 := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: etFullChain, Entries: 2}
	switch k {
	case etFullMint:
		return etFullShape{envelope.Mint, []txcore.TieredFeeRecord{t1}, []txcore.TieredFeeRecord{f1, t1}, 165}
	case etFullMix:
		return etFullShape{envelope.Transfer, []txcore.TieredFeeRecord{f1, t1}, []txcore.TieredFeeRecord{f2}, 160}
	case etFullMove:
		return etFullShape{envelope.Transfer, []txcore.TieredFeeRecord{f2}, []txcore.TieredFeeRecord{f2}, 150}
	default:
		return etFullShape{}
	}
}

func (c *compactLive) etFullQuote(k etFullLeg, ids []envelope.OutPoint, ref asset.Ref) *big.Int {
	c.t.Helper()
	s := k.shape()
	if s.op == 0 || c.network.Policy == nil || c.chain(2) != etFullChain || len(ids) != len(s.inputs) {
		c.t.Fatal("wrong local ETH F fee shape")
	}
	inputs := make(etLocalTFeeInputs, len(ids))
	for i, id := range ids {
		if id.Hash == (envelope.TxID{}) || id.Index >= envelope.MaxTxOutputs || inputs[id].Entries != 0 {
			c.t.Fatal("wrong literal local ETH F fee input")
		}
		inputs[id] = s.inputs[i]
	}
	fee, err := c.network.Policy.Fees(ref).QuoteTiered(s.op, etFullChain, c.feeHeight(etFullChain), ids, inputs, s.outputs, new(big.Int))
	compactOK(c.t, err)
	if fee.Cmp(c.etFixtureGas(s.fee)) != 0 {
		c.t.Fatal("unexpected local ETH F quote", k, fee)
	}
	return fee
}

// Prover-side pins must come from the explicitly selected local handles, not
// from Status itself. A legacy, partially configured, or different instance
// must fail before the helpers fund, sign or submit a full-private action.
func (c *compactLive) etFullPins(wanted [txcore.EthereumFullProfileCount]indexapi.Relation) indexapi.Query {
	c.t.Helper()
	if !checkETFullMode(c.t) || c.client == nil || c.network.Policy == nil || c.instance == "" ||
		c.dir != regtestRunDir(c.t) || len(c.proofs) != 1 {
		c.t.Fatal("missing the owned local ETH F proof and fixture profile")
	}
	var s indexapi.Status
	c.boundaryWait(func() bool {
		var err error
		s, err = c.client.Status(c.ctx)
		compactOK(c.t, err)
		return s.Ready
	})
	pins := append(wanted[:], c.nativeMBasketPins()...)
	if s.Identity.Instance != c.instance || len(s.Identity.Relations) != len(pins)+len(c.proofs) {
		c.t.Fatal("local ETH F sidecar did not load the exact requested relation set")
	}
	// Reuse the same pinned BTC/SatoshiNet/Geth genesis, regtest domains,
	// universe, budget and Gas policy checks as real E-T registration.
	c.compactBTCETHSourceEnv(s.Identity, filepath.Join(c.dir, "ascend.sock"))
	if c.ethFull == nil || c.ethFull.Budget() != c.network.Budget || !slices.Equal(c.ethFull.Pins(), wanted[:]) ||
		s.Identity.Hosts[2].StartHeight != etFullStartHeight {
		c.t.Fatal("local ETH F service is not paired with the actual loaded proof set and Geth history")
	}
	seen := make(map[string]bool, len(s.Identity.Relations))
	for _, pin := range pins {
		fp, err := indexapi.ParseID(pin.Fingerprint)
		compactOK(c.t, err)
		if pin.Name == "" || fp == ([32]byte{}) || seen[pin.Name] || !slices.Contains(s.Identity.Relations, pin) {
			c.t.Fatal("local ETH F verifier is not independently pinned")
		}
		seen[pin.Name] = true
	}
	for name, proof := range c.proofs {
		if proof.v == nil || seen[name] {
			c.t.Fatal("wrong baseline Compact relation for local ETH F")
		}
		fp, err := proof.v.Fingerprint()
		compactOK(c.t, err)
		if !slices.Contains(s.Identity.Relations, indexapi.Relation{Name: name, Fingerprint: indexapi.Hex(fp)}) {
			c.t.Fatal("baseline Compact fingerprint changed in the isolated local ETH F sidecar")
		}
	}
	return indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
}

// The two private actions that carry transparent Gas must use an actual
// accepted ordinary local T output, not a raw BTC import, R, F or an invented
// change balance. Match its complete publication and explicit EOA condition.
func (c *compactLive) etFullGas(q indexapi.Query, id envelope.OutPoint, who ethcommon.Address) txcore.TieredTransferOutput {
	c.t.Helper()
	if q.ExpectedView == nil || id.Index >= envelope.MaxTxOutputs {
		c.t.Fatal("local ETH F Gas needs one pinned original output")
	}
	p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id.String()})
	compactOK(c.t, err)
	ctx := envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: etFullChain}
	e, err := envelope.Decode(p.Envelope, c.network.Budget.Bytes)
	compactOK(c.t, err)
	t, err := txcore.ParseEthereumTransparentTransfer(e, ctx, c.network.Budget.Bytes)
	compactOK(c.t, err)
	h, ids, err := t.CanonicalIDs(p.HostTxID, p.Base, c.network.Budget.Bytes)
	compactOK(c.t, err)
	body := t.Body()
	if !p.Current || p.System || p.Chain != etFullChain || p.TxID != id.Hash.String() || p.Output != id.Index || h != id.Hash ||
		int(id.Index) >= len(ids) || ids[id.Index] != id || int(id.Index) >= len(body.Outputs) {
		c.t.Fatal("local ETH F Gas is not the original accepted ordinary Ethereum P:n")
	}
	out := body.Outputs[id.Index]
	owner, err := txcore.DecodeEthereumEOACondition(etFullChain, out)
	compactOK(c.t, err)
	if ethcommon.Address(owner) != who || len(out.PublicAssets) != 1 || out.PublicAssets[0].Ticker != "gas" ||
		out.PublicAssets[0].Amount == nil || out.PublicAssets[0].Amount.Sign() <= 0 {
		c.t.Fatal("the actual Ethereum signer lacks the exact ordinary Gas-only input")
	}
	return out
}

// Only test intent checks. Each branch uses the current operation's canonical
// body parser; no fixture invents an accepted predecessor, proof, or issuance.
func (c *compactLive) etFullBody(k etFullLeg, data []byte, ids []envelope.OutPoint, ticker string,
	payer ethcommon.Address, fee, change *big.Int) envelope.MsgTx {
	c.t.Helper()
	budget := c.network.Budget.Bytes
	ctx := envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: etFullChain}
	e, err := envelope.Decode(data, budget)
	compactOK(c.t, err)
	s := k.shape()
	if s.op == 0 || e.Operation != s.op || len(e.Proofs) == 0 || len(ids) != len(s.inputs) || fee == nil {
		c.t.Fatal("missing the exact full-private test carrier")
	}
	var t txcore.TieredTransfer
	switch k {
	case etFullMint:
		m, err := txcore.ParseEthereumFullMint(data, ctx, budget)
		compactOK(c.t, err)
		b, err := txcore.DecodeEthereumFullMintBody(m.BodyBytes(), ctx, budget)
		compactOK(c.t, err)
		if m.Ticker() != ticker || !slices.Equal(m.GasInputs(), ids) || len(b.Outputs) != 2 || change == nil || change.Sign() <= 0 {
			c.t.Fatal("issued ETH F MINT must name the immutable BTC deployment ticker and explicit T change")
		}
		out := b.Outputs[1]
		owner, err := txcore.DecodeEthereumEOACondition(etFullChain, out)
		compactOK(c.t, err)
		if ethcommon.Address(owner) != payer || len(out.PublicAssets) != 1 || out.PublicAssets[0].Ticker != "gas" ||
			out.PublicAssets[0].Amount == nil || out.PublicAssets[0].Amount.Cmp(change) != 0 {
			c.t.Fatal("ETH F MINT does not recycle the actual ordinary Gas change to its own payer")
		}
		t = b.TieredTransfer
	case etFullMix:
		m, err := txcore.ParseEthereumFullMintMove(data, ctx, budget)
		compactOK(c.t, err)
		if !slices.Equal(m.Inputs(), ids) {
			c.t.Fatal("first ETH F spend changed its original F MINT and ordinary Gas input order")
		}
		t, err = txcore.DecodeTieredTransfer(m.BodyBytes(), budget)
		compactOK(c.t, err)
	case etFullMove:
		if len(e.Authorization) != 32 {
			c.t.Fatal("ETH F-to-F sweep requires the actual hidden-owner authorization")
		}
		t, err = txcore.DecodeTieredTransfer(e.Data, budget)
		compactOK(c.t, err)
	}
	if t.Context != ctx || t.LockTime != 0 || t.MintTicker != "" || len(t.Inputs) != len(ids) || len(t.Outputs) != len(s.outputs) ||
		len(t.Recovery) != 1 || t.Fee == nil || t.Fee.Cmp(fee) != 0 || t.ExtraFee == nil || t.ExtraFee.Sign() != 0 {
		c.t.Fatal("wrong exact full-private Ethereum body or XAP fee", k)
	}
	for i, in := range t.Inputs {
		if id := in.PreviousOutPoint; id.Hash == (envelope.TxID{}) || id != ids[i] || in.Sequence != ^uint32(0) {
			c.t.Fatal("local ETH F lost its ordered original P:n inputs", k)
		}
	}
	out := t.Outputs[0]
	if out.SpendChain != ctx.Chain || out.Tier != txcore.TierFullyHidden || out.Commitment == ([32]byte{}) || out.Group != 0 ||
		len(out.PublicCondition) != 0 || len(out.PublicAssets) != 0 || out.EntryCount != 0 ||
		out.EncryptionKey != ([32]byte{}) || out.PaymentCommitment != ([32]byte{}) {
		c.t.Fatal("local ETH F receipt disclosed a receiver condition or a clear basket", k)
	}
	msg, err := envelope.DecodeTransaction(e.Data, budget)
	compactOK(c.t, err)
	return msg
}

type etFullReceipt struct {
	leg             etFullLeg
	host, parent    string
	block           indexapi.TransactionBlock
	slot            uint32
	p               envelope.TxID
	inputs, outs    []envelope.OutPoint
	raw, data, base []byte
	fee, nativeFee  *big.Int
}

// This signs only the exact already-produced carrier, with the actual native
// EOA wallet. There is no proof builder or key loading in the signer; Geth's
// native receipt and the indexer's XAP acceptance are independent checks.
func (c *compactLive) postETFull(pins [txcore.EthereumFullProfileCount]indexapi.Relation, expected indexapi.View, k etFullLeg, who etLocalTActor,
	data []byte, ids []envelope.OutPoint, ticker string, ref asset.Ref, mint ...*etSignedMint) etFullReceipt {
	c.t.Helper()
	q := c.etFullPins(pins)
	if !q.ExpectedView.Equal(expected) || who.wallet == nil || who.addr == (ethcommon.Address{}) {
		c.t.Fatal("local ETH F signing lost the held source view or actual EOA")
	}
	tip, ok := expected.Tip(etFullChain)
	if !ok || tip.Height < 0 {
		c.t.Fatal("local ETH F lacks the canonical Ethereum parent")
	}
	fee := c.etFullQuote(k, ids, ref)
	c.etLocalTSpent(q, ids, make([]bool, len(ids)))
	var left *big.Int
	if k != etFullMove {
		out := c.etFullGas(q, ids[len(ids)-1], who.addr)
		left = new(big.Int).Sub(out.PublicAssets[0].Amount, fee)
		if left.Sign() <= 0 || k == etFullMix && left.Cmp(c.etFixtureGas(etFullMove.shape().fee)) <= 0 {
			c.t.Fatal("ordinary XAP Gas must leave enough for the onward hidden spend")
		}
	}
	msg := c.etFullBody(k, data, ids, ticker, who.addr, fee, left)
	address, err := who.wallet.GetEthereumAddress()
	compactOK(c.t, err)
	var nonce, balance, code string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{who.addr.Hex(), "pending"}, false, &nonce)
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{who.addr.Hex(), "pending"}, false, &balance)
	regtestRPC(c.t, c.eth, "eth_getCode", []any{who.addr.Hex(), "latest"}, false, &code)
	if !ethcommon.IsHexAddress(address) || ethcommon.HexToAddress(address) != who.addr || code != "0x" ||
		ethQuantity(c.t, balance) <= uint64(etLocalTMaxFee) {
		c.t.Fatal("local ETH F signer needs independent real native ETH fee funding, not XAP Gas")
	}
	chainID := big.NewInt(1337)
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: chainID, Nonce: ethQuantity(c.t, nonce), Gas: 250000,
		GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &who.addr, Value: new(big.Int), Data: bytes.Clone(data)})
	var raw []byte
	if k == etFullMint {
		if len(mint) != 1 || mint[0] == nil || mint[0].carrier == nil {
			c.t.Fatal("F mint must use the shared SDK issuance signer")
		}
		raw = mint[0].carrier.Bytes()
	} else {
		if len(mint) != 0 {
			c.t.Fatal("mint signing result on transfer")
		}
		raw = c.signETIntent(who.wallet, who.addr, unsigned, big.NewInt(etLocalTMaxFee))
	}
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	signer := ethtypes.NewLondonSigner(chainID)
	from, err := ethtypes.Sender(signer, &signed)
	compactOK(c.t, err)
	exact, err := signed.MarshalBinary()
	compactOK(c.t, err)
	if from != who.addr || signed.To() == nil || *signed.To() != from || signed.Value().Sign() != 0 ||
		signed.Type() != ethtypes.DynamicFeeTxType || signed.ChainId().Cmp(chainID) != 0 || signer.Hash(&signed) != signer.Hash(unsigned) ||
		!bytes.Equal(raw, exact) || !bytes.Equal(signed.Data(), data) || !c.etFullPins(pins).ExpectedView.Equal(expected) {
		c.t.Fatal("native type-2 self-send changed the full-private calldata, fee or source cut")
	}
	host := signed.Hash().Hex()
	h := strings.TrimPrefix(host, "0x")
	carrier, err := envelope.Decode(data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	projection, err := txcore.ParseEthereumLocalFull(carrier, msg.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	base, p, outs, err := projection.CanonicalBase(h, c.network.Slots,
		map[string]uint8{"gas": c.network.Policy.Precision()}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if k == etFullMint && (mint[0].carrier.TxID() != p || !bytes.Equal(mint[0].base, base)) {
		c.t.Fatal("F mint SDK identity differs from independently reconstructed Base")
	}
	if p == (envelope.TxID{}) || p.String() == h {
		c.t.Fatal("native H cannot stand in for a hosted full-private note")
	}
	for _, id := range ids {
		if id.Hash == p || id.Hash.String() == h {
			c.t.Fatal("local ETH F cannot spend its own native or hosted identity")
		}
	}
	c.etBroadcast(etFullChain, raw, host)
	block, parent, slot, nativeFee := c.etLocalTNative(host, raw)
	if block.Height != uint64(tip.Height)+1 || parent != tip.Hash {
		c.t.Fatal("full-private Ethereum receipt is not on the exact planned parent")
	}
	c.waitHeads()
	return etFullReceipt{leg: k, host: host, parent: parent, block: block, slot: slot, p: p,
		inputs: slices.Clone(ids), outs: outs, raw: bytes.Clone(raw), data: bytes.Clone(data), base: bytes.Clone(base), fee: fee, nativeFee: nativeFee}
}

// Both live and independent fresh replay use the same real canonical native
// bytes plus current forward/reverse acceptance, debit and system fee reads.
// A current birth remains visible even after its actual next owner spent it.
func (c *compactLive) readETFull(pins [txcore.EthereumFullProfileCount]indexapi.Relation, a etFullReceipt, ref asset.Ref) indexapi.Query {
	c.t.Helper()
	q := c.etFullPins(pins)
	block, parent, slot, nativeFee := c.etLocalTNative(a.host, a.raw)
	if block != a.block || parent != a.parent || slot != a.slot || a.nativeFee == nil || nativeFee.Cmp(a.nativeFee) != 0 {
		c.t.Fatal("the actual full-private Ethereum occurrence or native wei fee changed", a.leg)
	}
	h := strings.TrimPrefix(a.host, "0x")
	r := c.etAccepted(etFullChain, a.host)
	act := r.Actions[0]
	ins, outs := etLocalTIDs(a.inputs), etLocalTIDs(a.outs)
	pos, err := sutxo.BirthPosition(a.block.Height, uint64(a.slot))
	compactOK(c.t, err)
	if r.HostTxID != h || *r.Block != a.block || r.View == nil || !q.ExpectedView.Equal(*r.View) || act.Index != 0 || act.TxID != a.p.String() ||
		!bytes.Equal(act.Envelope, a.data) || !bytes.Equal(act.Base, a.base) || !slices.Equal(act.Inputs, ins) || !slices.Equal(act.SUTXOIDs, outs) {
		c.t.Fatal("wrong accepted local ETH F H/P, exact ordered debit or output vector", a.leg)
	}
	o, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: a.p.String()})
	compactOK(c.t, err)
	if o.System || o.Chain != etFullChain || o.HostTxID != h || o.Block != a.block {
		c.t.Fatal("local ETH F original action locator changed", a.leg)
	}
	for i, id := range outs {
		p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id})
		compactOK(c.t, err)
		if !p.Current || p.System || p.SUTXOID != id || p.Output != uint32(i) || p.Chain != etFullChain || p.HostTxID != h || p.Block != a.block ||
			p.Position != fmt.Sprint(pos) || p.TxID != a.p.String() || !slices.Equal(p.Inputs, ins) || !slices.Equal(p.SUTXOIDs, outs) || !bytes.Equal(p.Envelope, a.data) || !bytes.Equal(p.Base, a.base) {
			c.t.Fatal("wrong original current P:n publication for ETH F", a.leg, i)
		}
	}
	spent := make([]bool, len(a.inputs))
	for i := range spent {
		spent[i] = true
	}
	c.etLocalTSpent(q, a.inputs, spent)
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: etFullChain, Height: a.block.Height, BlockHash: a.block.Hash, Limit: indexapi.MaxItems})
	compactOK(c.t, err)
	if !page.Done || len(page.Actions) != 1 || page.Actions[0].TxID != a.p.String() || page.Actions[0].Position != fmt.Sprint(pos) ||
		!bytes.Equal(page.Actions[0].Envelope, a.data) || page.Fee != nil || page.TotalFee != a.fee.String() {
		c.t.Fatal("local ETH F original block protocol fee mismatch", a.leg, page.TotalFee)
	}
	pool, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{Query: q, IDs: []string{a.block.Hash + ":0"}})
	compactOK(c.t, err)
	if len(pool.Items) != 1 || pool.Items[0].SUTXO != nil || pool.Items[0].Error == nil || pool.Items[0].Error.Code != indexapi.ErrNotFound.Code {
		c.t.Fatal("synthetic fee output must not exist", a.leg)
	}
	return q
}

// Transfer-born F2 is opened from the literal current publication, not an
// expected amount or the proof-builder's returned opening. The caller's
// registry uses the actual fixed Gas and public BTC DEPLOY host tuples.
// The two basket entries are checked privately and never logged or queried
// from a server-side owner/amount endpoint.
func (c *compactLive) openETFullTransfer(q indexapi.Query, a etFullReceipt, v txcore.View,
	receiver, other *xapsdk.PersonalKeys, ticker string, batch, gas *big.Int) txcore.FullNativeOpening {
	c.t.Helper()
	if q.ExpectedView == nil || a.leg != etFullMix && a.leg != etFullMove || len(a.outs) != 1 ||
		receiver == nil || other == nil || receiver.Universe != v.Context.Universe || other.Universe != receiver.Universe ||
		v.Context.Chain != etFullChain || ticker == "gas" || batch == nil || batch.Sign() <= 0 || gas == nil || gas.Sign() <= 0 {
		c.t.Fatal("missing accepted local ETH F transfer or separate receiver capabilities")
	}
	to, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	notTo, err := xapsdk.CompactRecipient(other)
	compactOK(c.t, err)
	if to.OwnerRoot == notTo.OwnerRoot || to.View == notTo.View {
		c.t.Fatal("local ETH F fixture does not use distinct hidden recipients")
	}
	previous := c.etFullPrevious(q, a)
	e, err := envelope.Decode(previous.Carrier, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if _, err := txcore.OpenFullNativeOutput(v, e.Data, c.network.Budget.Bytes, other.ViewSecret, notTo.OwnerRoot); err == nil {
		c.t.Fatal("unrelated fixture recipient unexpectedly opened the ETH F transfer")
	}
	opening, err := txcore.OpenFullNativeOutput(v, e.Data, c.network.Budget.Bytes, receiver.ViewSecret, to.OwnerRoot)
	compactOK(c.t, err)
	if opening.Index != 0 || opening.Recipient != to || len(opening.Assets) != 2 {
		c.t.Fatal("ETH F recovery opens neither the expected note nor its two-entry basket")
	}
	want := map[string]*big.Int{"gas": gas, ticker: batch}
	for _, entry := range opening.Assets {
		name := entry.Name.Ticker
		deploy, wantDeploy := v.NativeDeployments[name]
		meta, precision := v.NativeAssets[name]
		if want[name] == nil || entry.Amount == nil || entry.Amount.Cmp(want[name]) != 0 || !wantDeploy ||
			deploy.HostChain != c.chain(0) || entry.Deploy != deploy || !precision || entry.Precision != meta.Precision {
			c.t.Fatal("recovered ETH F basket failed exact original deployment, conservation or Gas debit")
		}
		delete(want, name)
	}
	return opening
}
