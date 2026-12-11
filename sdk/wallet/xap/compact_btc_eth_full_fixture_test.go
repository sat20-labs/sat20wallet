//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	ethraw "github.com/sat20-labs/xap-indexer/indexer/ethereum"
	xamount "github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	btcETHFOriginChain = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	btcETHFSpendChain  = uint32(envelope.Ethereum)<<8 | uint32(envelope.Regtest)
	btcETHFCarrier     = 1 // actual H:1, not the coincidentally numbered virtual P:1
	btcETHFExportGas   = 1000 // whole GAS, scaled at the authenticated precision
	btcETHFProofBytes  = 32 + 64 + 32 // existing compressed Groth16 proof wire
	btcETHFGroupBytes  = 4 * 32       // one group owner, seed and two packed F1 asset fields
)

// These primitives do not select a runnable profile. Their caller must own
// the actual paired service and the separately authenticated proof handles.
type btcETHFProofs struct {
	budget   txcore.Budget
	creation *txcore.FullNativeCreationProof
	move     *txcore.FullNativeMoveProof
}

func (p btcETHFProofs) check(c *compactLive, q indexapi.Query) {
	c.t.Helper()
	if c.client == nil || c.network.Policy == nil || c.instance == "" || q.Validate() != nil || q.Scope != indexapi.Live ||
		q.ExpectedView == nil || q.ExpectedView.Scope != indexapi.Live || q.ExpectedView.Instance != c.instance ||
		p.budget != c.network.Budget || len(c.network.Slots) != 3 || len(c.manifest.Profiles) != 1 || len(c.proofs) != 1 ||
		c.chain(0) != btcETHFOriginChain || c.chain(1) != 258 || c.chain(2) != btcETHFSpendChain || c.ethID.ChainID != "0x539" {
		c.t.Fatal("BTC→ETH F needs its exact owned three-host Live cut and proof budget")
	}
	_, row, creation := txcore.RegtestBTCETHFullCreationShape()
	_, move := txcore.RegtestBTCETHFullMoveShape()
	if p.creation == nil || p.move == nil || row != 1 || p.creation.Relation() != creation || p.move.Relation() != move {
		c.t.Fatal("BTC→ETH F needs exact source Creation and F1→F1 Move handles, not the old F2 leg")
	}
	baseline := c.manifest.Profiles[0].Shape.Relation()
	v := c.proofs[baseline].v
	if v == nil {
		c.t.Fatal("BTC→ETH F lacks the existing authenticated baseline")
	}
	a, err := v.Fingerprint()
	compactOK(c.t, err)
	b, err := p.creation.Fingerprint()
	compactOK(c.t, err)
	d, err := p.move.Fingerprint()
	compactOK(c.t, err)
	s, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	id := s.Identity
	if !s.Ready || id.Validate() != nil || !s.LiveView.Equal(*q.ExpectedView) || id.Instance != c.instance ||
		id.Universe != indexapi.Hex(c.network.Policy.Instance().Universe) || id.IssuanceChain != btcETHFOriginChain ||
		len(id.Hosts) != 3 || len(id.Relations) != 3 ||
		!slices.Contains(id.Relations, indexapi.Relation{Name: baseline, Fingerprint: indexapi.Hex(a)}) ||
		!slices.Contains(id.Relations, indexapi.Relation{Name: creation, Fingerprint: indexapi.Hex(b)}) ||
		!slices.Contains(id.Relations, indexapi.Relation{Name: move, Fingerprint: indexapi.Hex(d)}) {
		c.t.Fatal("BTC→ETH F service did not bind the actual supplied verifier identities")
	}
	budget, slots, gas, rule, err := id.Binding()
	compactOK(c.t, err)
	policy, err := c.network.Policy.Fingerprint()
	compactOK(c.t, err)
	if budget != p.budget || gas != policy || rule != c.manifest.TickerRule || len(slots) != 3 {
		c.t.Fatal("BTC→ETH F service changed the actual Gas policy, rule, or proof budget")
	}
	genesis := [3]string{btcparams.RegressionNetParams.GenesisHash.String(), snparams.RegressionNetParams.GenesisHash.String(), strings.TrimPrefix(c.ethID.Genesis, "0x")}
	for i, h := range id.Hosts {
		if h.Chain != c.chain(byte(i)) || slots[byte(i)] != h.Chain || h.Network != "regtest" || h.Genesis != genesis[i] || h.StartHeight != 0 {
			c.t.Fatal("BTC→ETH F service changed the actual three-host identities")
		}
	}
}

// Signing the Bitcoin carrier is not inclusion or registration. Keep the
// exact earlier authenticated input for independent original-slot checking.
type btcETHFSourceDraft struct {
	before                 indexapi.View
	terms                  txcore.View
	previous               txcore.BTCMixedFullCreationPrevious
	ref                    asset.Ref
	gas                    txcore.NativeDeployment
	host, witness          envelope.TxID
	change, original       envelope.OutPoint
	raw, routed, proofBody, canonicalBase []byte
	commitment             [32]byte
	fee, changeGas         *big.Int
	feeSat                 int64
}

// Append only the existing two route values. Never include a native vout
// or EOA lock in the hidden output or substitute the routed bytes for proof.
func packBTCETHFSource(ctx envelope.Context, inner []byte, budget int) ([]byte, error) {
	if ctx.Chain != btcETHFOriginChain || ctx.Universe == ([32]byte{}) || budget < 8 || len(inner) > budget-2 {
		return nil, indexapi.ErrRequest
	}
	e, err := envelope.Decode(inner, budget)
	if err != nil || e.Operation != envelope.Transfer || len(e.Authorization) != 0 || len(e.Proofs) != btcETHFProofBytes {
		return nil, indexapi.ErrRequest
	}
	raw, err := txcore.PackBTCMixedFullCreation(ctx, btcETHFSpendChain, inner, []uint64{1, 0}, budget)
	if err != nil {
		return nil, err
	}
	e, err = envelope.Decode(raw, budget)
	if err != nil {
		return nil, err
	}
	layout, err := txcore.ParseBTCMixedTransfer(e, budget)
	if err != nil {
		return nil, err
	}
	body := layout.Body
	if body.Context != ctx || !slices.Equal(layout.Routes(), []uint64{1, 0}) || len(body.Inputs) != 1 || len(body.Outputs) != 2 ||
		body.ExtraFee.Sign() != 0 || len(body.Recovery) != 1 || len(body.Recovery[0].Ciphertext) != btcETHFGroupBytes {
		return nil, indexapi.ErrRequest
	}
	a, b := body.Outputs[0], body.Outputs[1]
	if a.Tier != txcore.TierTransparent || a.SpendChain != btcETHFOriginChain || !btcscript.IsPayToTaproot(a.PublicCondition) ||
		len(a.PublicAssets) != 1 || a.PublicAssets[0].Ticker != "gas" || b.Tier != txcore.TierFullyHidden ||
		b.SpendChain != btcETHFSpendChain || b.Group != 0 || len(b.PublicAssets) != 0 || len(b.PublicCondition) != 0 {
		return nil, indexapi.ErrRequest
	}
	if err := layout.CheckFullCreationRecovery(budget); err != nil {
		return nil, err
	}
	return raw, nil
}

func btcETHFOpen(c *compactLive, v txcore.View, data []byte, target, other *xapsdk.PersonalKeys, row uint32,
	gas txcore.NativeDeployment, want *big.Int) txcore.FullNativeOpening {
	c.t.Helper()
	if target == nil || other == nil || target.Universe != v.Context.Universe || other.Universe != target.Universe || want == nil || want.Sign() <= 0 {
		c.t.Fatal("BTC→ETH F private recovery needs independent existing receiving capabilities")
	}
	to, err := xapsdk.CompactRecipient(target)
	compactOK(c.t, err)
	notTo, err := xapsdk.CompactRecipient(other)
	compactOK(c.t, err)
	if to.OwnerRoot == notTo.OwnerRoot || to.View == notTo.View {
		c.t.Fatal("BTC→ETH F owners and viewing capabilities must differ")
	}
	e, err := envelope.Decode(data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if bad, err := txcore.OpenFullNativeOutput(v, e.Data, c.network.Budget.Bytes, other.ViewSecret, notTo.OwnerRoot); err == nil {
		clear(bad.Seed[:])
		c.t.Fatal("unrelated wallet opened the hidden output")
	}
	opened, err := txcore.OpenFullNativeOutput(v, e.Data, c.network.Budget.Bytes, target.ViewSecret, to.OwnerRoot)
	compactOK(c.t, err)
	a, ok := v.NativeAssets["gas"]
	if !ok || gas != v.NativeDeployments["gas"] || opened.Index != row || opened.Recipient != to || len(opened.Assets) != 1 ||
		opened.Assets[0].Name.Ticker != "gas" || opened.Assets[0].Deploy != gas || opened.Assets[0].Precision != a.Precision ||
		opened.Assets[0].Amount == nil || opened.Assets[0].Amount.Cmp(want) != 0 {
		clear(opened.Seed[:])
		c.t.Fatal("owner did not recover the exact certified one-entry Gas basket")
	}
	return opened
}

func (c *compactLive) prepareBTCETHFSource(q indexapi.Query, p btcETHFProofs, mint xapsdk.BitcoinFeeInput,
	sender, receiver *xapsdk.PersonalKeys, seed [32]byte) btcETHFSourceDraft {
	c.t.Helper()
	defer clear(seed[:])
	p.check(c, q)
	if c.signer == nil || c.signer.ID().SubAccountId != 3 || sender == nil || receiver == nil || sender == receiver ||
		sender.Universe != c.network.Policy.Instance().Universe || receiver.Universe != sender.Universe || seed == ([32]byte{}) ||
		mint.OutputIndex != 0 || len(mint.PreviousTransaction) == 0 || len(mint.PreviousTransaction) > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("BTC→ETH F source requires the existing local signer, owned real short MINT:0 and both wallet capabilities")
	}
	base, parent, id := c.etFundedBase(mint)
	prevout := parent.TxOut[id.Index]
	if !parent.HasWitness() || !bytes.Equal(mint.PreviousTransaction, c.etRawBitcoin(id.Hash.String())) ||
		!btcscript.IsPayToTaproot(prevout.PkScript) || prevout.Value < compactETFeeSat+100_000 {
		c.t.Fatal("BTC→ETH F source did not retain its actual witnessed BTC input and positive native change")
	}
	ids := []envelope.OutPoint{id}
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, q, c.network, base, []xapsdk.BitcoinFeeInput{mint}, ids, c.signer)
	compactOK(c.t, err)
	v := facts.TermsView
	gas, known := v.NativeDeployments["gas"]
	if !facts.Snapshot.Equal(*q.ExpectedView) || v.Context != c.network.Policy.Instance() || !known || gas.HostChain != btcETHFOriginChain ||
		!v.GasReady || !v.Enabled[btcETHFSpendChain] || len(facts.Previous) != 1 || len(facts.HostFacts.Inputs) != 1 {
		c.t.Fatal("BTC→ETH F source retained no exact mature same-cut Gas fact")
	}
	prev, native := facts.Previous[0], facts.HostFacts.Inputs[0]
	if prev.ID != id || prev.Context != v.Context || prev.Output.Tier != txcore.TierTransparent || prev.Output.SpendChain != btcETHFOriginChain ||
		!bytes.Equal(prev.Output.PublicCondition, prevout.PkScript) || len(prev.Output.PublicAssets) != 1 || prev.Output.PublicAssets[0].Ticker != "gas" ||
		prev.Output.PublicAssets[0].Amount == nil || !native.Unspent || native.Coinbase || !native.MempoolSpendsChecked ||
		native.HostTxID != id.Hash.String() || native.OutputIndex != id.Index || native.ValueSat != strconv.FormatInt(prevout.Value, 10) ||
		!bytes.Equal(native.PkScript, prevout.PkScript) {
		c.t.Fatal("BTC→ETH F input was not the actual native P2TR Gas bond")
	}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, btcETHFOriginChain, v.Height, ids, compactBTCETHFeeInput(prev), []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: btcETHFOriginChain, Entries: 1},
		{Tier: txcore.TierFullyHidden, SpendChain: btcETHFSpendChain, Entries: 1},
	}, new(big.Int))
	compactOK(c.t, err)
	rates, err := xamount.FeeRatesAt(btcETHFOriginChain, v.Height)
	compactOK(c.t, err)
	wantFee := rates.NewFee()
	compactOK(c.t, wantFee.Add(xamount.FeeTransparent, true))
	compactOK(c.t, wantFee.Add(xamount.FeeTransparent, false))
	compactOK(c.t, wantFee.Add(xamount.FeeFullyHidden, false))
	wantFee.AddSurcharge(rates.Cross)
	expectedFee, err := wantFee.Quote(v.Policy.Gas.Precision, 0, new(big.Int))
	compactOK(c.t, err)
	amount := d3GasUnits(btcETHFExportGas, v.Policy.Gas.Precision)
	change := new(big.Int).Sub(prev.Output.PublicAssets[0].Amount, fee)
	if fee.Cmp(expectedFee) != 0 || change.Sub(change, amount).Sign() <= 0 {
		c.t.Fatal("BTC T1→(T1,F1) requires its height-specific XAP fee plus positive independent change")
	}
	to, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	var field txcore.FullNativeFields
	copy(field.Ticker[:], "gas")
	amount.FillBytes(field.Amount[:])
	defer clear(field.Amount[:])
	prior := txcore.BTCMixedFullCreationPrevious{BTCMixedTransparentPrevious: txcore.BTCMixedTransparentPrevious{
		Record: prev, PkScript: bytes.Clone(prevout.PkScript), Physical: true}, Deployments: []txcore.NativeDeployment{gas}}
	body := txcore.TieredTransfer{Context: v.Context,
		Inputs: []envelope.TxIn{{PreviousOutPoint: id, Sequence: base.TxIn[0].Sequence}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btcETHFOriginChain, PublicCondition: bytes.Clone(prevout.PkScript),
				PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: change}}},
			{Tier: txcore.TierFullyHidden, SpendChain: btcETHFSpendChain, Group: 0},
		}, Fee: fee, ExtraFee: new(big.Int)}
	proofBody, err := p.creation.Build(v, []txcore.FullNativePublicInput{{ID: id, Context: v.Context, Output: prev.Output, Deployments: prior.Deployments}},
		body, to, seed, sender.SenderRecovery, []txcore.FullNativeFields{field})
	compactOK(c.t, err)
	opened := btcETHFOpen(c, v, proofBody, receiver, sender, 1, gas, amount)
	defer clear(opened.Seed[:])
	if opened.Seed != seed {
		c.t.Fatal("BTC→ETH F proof does not commit its exact recipient recovery")
	}
	budget := p.budget.Bytes
	payload, err := packBTCETHFSource(v.Context, proofBody, budget)
	compactOK(c.t, err)
	script, err := btcscript.NewScriptBuilder().AddOp(btcscript.OP_RETURN).AddFullData(payload).Script()
	compactOK(c.t, err)
	push, ok, err := chainindex.OPReturn(script, budget)
	if err != nil || !ok || !bytes.Equal(push, payload) {
		c.t.Fatal("BTC→ETH F source lost its one exact carrier push")
	}
	base.AddTxOut(btcwire.NewTxOut(0, script))
	if base.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("BTC→ETH F fixture native source exceeds the explicit bound")
	}
	p.check(c, q)
	tx := c.signETFunder(base, parent, id)
	h, w := tx.TxHash(), tx.WitnessHash()
	m, err := txcore.ReadBTCFullCreation(tx, btcETHFCarrier, v.Context, h, c.network.Slots, map[string]uint8{"gas": v.Policy.Gas.Precision}, budget)
	compactOK(c.t, err)
	compactOK(c.t, m.MatchInputs([]txcore.BTCMixedPrevious{{ID: id, SpendChain: btcETHFOriginChain, Tier: txcore.TierTransparent, Physical: true}},
		map[envelope.OutPoint]bool{id: true}))
	o := m.Outputs()
	changeID, pID := envelope.OutPoint{Hash: h, Index: 0}, envelope.OutPoint{Hash: m.TxID(), Index: 1}
	inner, err := envelope.Decode(m.ProofCarrier(), budget)
	compactOK(c.t, err)
	decoded, err := txcore.DecodeTieredTransfer(inner.Data, budget)
	compactOK(c.t, err)
	if h == (envelope.TxID{}) || w == (envelope.TxID{}) || h == w || pID.Hash == h || pID.Hash == (envelope.TxID{}) ||
		len(tx.TxOut) != 2 || tx.TxOut[1].Value != 0 || prevout.Value-tx.TxOut[0].Value != compactETFeeSat ||
		len(o) != 2 || o[0].ID != changeID || !o[0].Physical || !bytes.Equal(o[0].PkScript, prevout.PkScript) ||
		o[1].ID != pID || o[1].Physical || len(o[1].PkScript) != 0 || len(decoded.Outputs) != 2 || decoded.Outputs[1].Commitment == ([32]byte{}) ||
		!bytes.Equal(m.Payload(), payload) || !bytes.Equal(m.ProofCarrier(), proofBody) {
		c.t.Fatal("literal signed H/W, real H:0, virtual P:1 or independent sats fee changed")
	}
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	if raw.Len() > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("BTC→ETH F signed source exceeds the explicit bound")
	}
	p.check(c, q)
	return btcETHFSourceDraft{before: facts.Snapshot, terms: v, previous: prior, ref: v.Policy.GasRef, gas: gas, host: h, witness: w,
		change: changeID, original: pID, raw: raw.Bytes(), routed: payload, proofBody: proofBody, canonicalBase: m.Base(), commitment: decoded.Outputs[1].Commitment,
		fee: fee, changeGas: change, feeSat: compactETFeeSat}
}

type btcETHFSourceRead struct {
	draft btcETHFSourceDraft
	at    chainindex.CarrierQuery
	block chainindex.Evidence
	inner []byte
}

// Confirms H/W and proves the original from the precise earlier BTC cut.
// This still makes no claim about R, maturity, settlement or ETH eligibility.
func (c *compactLive) readBTCETHFSource(d btcETHFSourceDraft, p btcETHFProofs, height uint64, hash string) btcETHFSourceRead {
	c.t.Helper()
	prior, ok := d.before.Tip(btcETHFOriginChain)
	_, row, relation := txcore.RegtestBTCETHFullCreationShape()
	if !ok || prior.Height < 0 || height != uint64(prior.Height)+1 || d.before.Instance != c.instance ||
		p.creation == nil || p.creation.Relation() != relation || row != 1 || p.budget != c.network.Budget || d.fee == nil {
		c.t.Fatal("BTC→ETH F source needs its real next canonical inclusion and earlier authenticated terms")
	}
	block, txs := nativeMBTCBlock(c, btcparams.RegressionNetParams.GenesisHash.String(), height, hash)
	if block.ParentHash != prior.Hash || len(txs) != 2 || txs[1].TxHash() != d.host || txs[1].WitnessHash() != d.witness {
		c.t.Fatal("BTC→ETH F source is not the literal H/W at its real slot after the earlier cut")
	}
	var raw bytes.Buffer
	compactOK(c.t, txs[1].Serialize(&raw))
	if !bytes.Equal(raw.Bytes(), d.raw) {
		c.t.Fatal("canonical Bitcoin witness bytes differ from the signed original")
	}
	at := chainindex.CarrierQuery{Height: height, BlockHash: hash, TxIndex: 1, CarrierIndex: btcETHFCarrier}
	observed, err := txcore.ReadRegtestBTCETHFullOrigin(txs, at, d.terms.Context, d.host, d.witness, c.network.Slots, d.terms.Policy.Gas.Precision, p.budget.Bytes)
	compactOK(c.t, err)
	inner := observed.ProofCarrier()
	where, h, w := observed.Original()
	if where != at || h != d.host || w != d.witness || !slices.Equal(observed.Inputs(), []envelope.OutPoint{d.previous.Record.ID}) ||
		!bytes.Equal(observed.Payload(), d.routed) || !bytes.Equal(inner, d.proofBody) || !bytes.Equal(observed.Base(), d.canonicalBase) {
		c.t.Fatal("authenticated BTC input, actual carrier or inner proof projection changed")
	}
	v := d.terms
	v.Height = height // actual original slot, not the later maturity tip
	checked, err := observed.Verify(v, d.previous, map[envelope.OutPoint]bool{d.previous.Record.ID: true}, p.budget, p.creation)
	compactOK(c.t, err)
	if checked.OutputID != d.original || checked.SpendChain != btcETHFSpendChain || checked.Commitment != d.commitment || checked.Fee.Cmp(d.fee) != 0 {
		c.t.Fatal("verified original changed its cross-host commitment, logical slot, or XAP fee")
	}
	return btcETHFSourceRead{draft: d, at: at, block: block, inner: inner}
}

type btcETHFMoveDraft struct {
	previous txcore.FullNativePrevious
	terms    txcore.View
	data     []byte
	fee      *big.Int
}

// The caller supplies acceptedMaturePrevious only after same-view transaction
// status, publication, registration, child, BTC H+6, and unspent checks. This
// helper rebinds that projection to the independently read H/W and held view;
// FullNativePrevious is not itself an acceptance or maturity token.
func (c *compactLive) prepareBTCETHFMove(q indexapi.Query, p btcETHFProofs, src btcETHFSourceRead,
	acceptedMaturePrevious txcore.FullNativePrevious, owner, receiver *xapsdk.PersonalKeys, seed [32]byte) btcETHFMoveDraft {
	c.t.Helper()
	defer clear(seed[:])
	p.check(c, q)
	previous := acceptedMaturePrevious
	d := src.draft
	cut, ok := q.ExpectedView.Tip(btcETHFOriginChain)
	mature := indexapi.Frontier{Height: -1}
	for _, h := range q.ExpectedView.Chains {
		if h.Chain == btcETHFOriginChain {
			mature = h.Mature
		}
	}
	if !ok || cut.Height < int64(src.at.Height)+6 || src.at.BlockHash != src.block.Hash || src.at.Height != src.block.Height ||
		mature.Height < int64(src.at.Height) || mature.Height == int64(src.at.Height) && mature.Hash != src.at.BlockHash ||
		previous.ID != d.original || previous.ID.Index != 1 || previous.Birth != d.terms.Context || previous.Birth.Chain != btcETHFOriginChain ||
		previous.HostTxID != d.host.String() || len(src.inner) == 0 || !bytes.Equal(previous.Carrier, d.routed) || !bytes.Equal(previous.Base, d.canonicalBase) || !maps.Equal(previous.Slots, c.network.Slots) ||
		owner == nil || receiver == nil || owner == receiver || seed == ([32]byte{}) {
		c.t.Fatal("ETH F1→F1 input does not match the caller-authenticated accepted and mature P:1 on the held view")
	}
	var actual string
	regtestRPC(c.t, c.btc, "getblockhash", []any{src.at.Height}, false, &actual)
	if actual != src.at.BlockHash {
		c.t.Fatal("ETH F1→F1 predecessor is not the same actual canonical BTC origin")
	}
	// This only rejects a contradictory debit; it cannot prove existence or maturity.
	c.etLocalTSpent(q, []envelope.OutPoint{previous.ID}, []bool{false})
	btc := etD3GasView(c, q, btcETHFOriginChain, d.ref, 2)
	v := etD3GasView(c, q, btcETHFSpendChain, d.ref, 2)
	// The old F commitment is opened in its BTC birth domain; only the move
	// executes in ETH. An ordinary native publisher is not either capability.
	opening := btcETHFOpen(c, btc, src.inner, owner, receiver, 1, d.gas, d3GasUnits(btcETHFExportGas, btc.Policy.Gas.Precision))
	defer clear(opening.Seed[:])
	to, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	ids := []envelope.OutPoint{previous.ID}
	one := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: btcETHFSpendChain, Entries: 1}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, btcETHFSpendChain, v.Height, ids, etLocalTFeeInputs{previous.ID: one}, []txcore.TieredFeeRecord{one}, new(big.Int))
	compactOK(c.t, err)
	rates, err := xamount.FeeRatesAt(btcETHFSpendChain, v.Height)
	compactOK(c.t, err)
	wantFee := rates.NewFee()
	compactOK(c.t, wantFee.Add(xamount.FeeFullyHidden, true))
	compactOK(c.t, wantFee.Add(xamount.FeeFullyHidden, false))
	expectedFee, err := wantFee.Quote(v.Policy.Gas.Precision, 0, new(big.Int))
	compactOK(c.t, err)
	want := new(big.Int).Sub(opening.Assets[0].Amount, fee)
	if fee.Cmp(expectedFee) != 0 || want.Sign() <= 0 {
		c.t.Fatal("ETH F1→F1 must separately quote its height-specific XAP fee and retain one positive hidden basket entry")
	}
	t := txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids), Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierFullyHidden, SpendChain: btcETHFSpendChain, Group: 0}}}
	data, err := p.move.Build(v, previous, t, opening, owner.SpendSecret, to, seed, owner.SenderRecovery)
	compactOK(c.t, err)
	checked, err := p.move.Verify(v, previous, data)
	compactOK(c.t, err)
	opened := btcETHFOpen(c, v, data, receiver, owner, 0, d.gas, want)
	defer clear(opened.Seed[:])
	if checked.Cmp(fee) != 0 || opened.Seed != seed {
		c.t.Fatal("ETH F1→F1 proof did not bind its distinct receiver, authenticated predecessor and actual fee")
	}
	p.check(c, q)
	previous.Carrier = bytes.Clone(previous.Carrier)
	previous.Base = bytes.Clone(previous.Base)
	previous.Slots = maps.Clone(previous.Slots)
	return btcETHFMoveDraft{previous: previous, terms: v, data: data, fee: fee}
}

// Publish chosen bytes with an ordinary independent EOA. The host can
// succeed even when XAP is immature or the authorization is invalid; this
// never locally spends, credits or classifies the referenced private note.
func (c *compactLive) postBTCETHFMove(q indexapi.Query, p btcETHFProofs, d btcETHFMoveDraft, payer ethcommon.Address) ethSNHost {
	c.t.Helper()
	p.check(c, q)
	if c.ethWallet == nil || payer == (ethcommon.Address{}) || d.fee == nil || d.previous.ID.Index != 1 {
		c.t.Fatal("ETH F1→F1 host requires its real ordinary publisher and original BTC-born reference")
	}
	e, err := envelope.Decode(d.data, p.budget.Bytes)
	compactOK(c.t, err)
	t, err := txcore.DecodeTieredTransfer(e.Data, p.budget.Bytes)
	compactOK(c.t, err)
	if e.Operation != envelope.Transfer || len(e.Authorization) != 32 || len(e.Proofs) != btcETHFProofBytes || t.Context != d.terms.Context ||
		t.Context.Chain != btcETHFSpendChain || t.LockTime != 0 || t.Fee.Cmp(d.fee) != 0 || t.ExtraFee.Sign() != 0 ||
		len(t.Inputs) != 1 || len(t.Outputs) != 1 || len(t.Recovery) != 1 || len(t.Recovery[0].Ciphertext) != btcETHFGroupBytes {
		c.t.Fatal("ETH host must carry the fixed original F1→F1 geometry, not a legacy proof or another transfer")
	}
	id := t.Inputs[0].PreviousOutPoint
	o := t.Outputs[0]
	if id.Hash == (envelope.TxID{}) || id != d.previous.ID || t.Inputs[0].Sequence != ^uint32(0) || o.Tier != txcore.TierFullyHidden ||
		o.SpendChain != btcETHFSpendChain || o.Group != 0 || len(o.PublicCondition) != 0 || len(o.PublicAssets) != 0 {
		c.t.Fatal("ETH publication changed the signed long input, hidden recipient or spend domain")
	}
	addy, err := c.ethWallet.GetEthereumAddress()
	compactOK(c.t, err)
	var nonce, balance, code string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{payer.Hex(), "pending"}, false, &nonce)
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{payer.Hex(), "pending"}, false, &balance)
	regtestRPC(c.t, c.eth, "eth_getCode", []any{payer.Hex(), "latest"}, false, &code)
	if !ethcommon.IsHexAddress(addy) || ethcommon.HexToAddress(addy) != payer || code != "0x" || ethQuantity(c.t, balance) <= uint64(etLocalTMaxFee) {
		c.t.Fatal("independent ETH publisher lacks its actual separately funded native fee budget")
	}
	u := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1337), Nonce: ethQuantity(c.t, nonce), Gas: 250000,
		GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &payer, Value: new(big.Int), Data: bytes.Clone(d.data)})
	intent, err := u.MarshalBinary()
	compactOK(c.t, err)
	raw, err := c.ethWallet.SignEthereumTransaction(walletcommon.EthereumSignRequest{UnsignedTransaction: intent,
		ChainID: big.NewInt(1337), From: payer.Hex(), MaxFeeWei: big.NewInt(etLocalTMaxFee)})
	compactOK(c.t, err)
	return ethSNPublish(c, q, u, payer, raw)
}

func readBTCETHFMoveHost(c *compactLive, raw *ethraw.RawIndex, d btcETHFMoveDraft, h ethSNHost) *ethraw.FullNativeTransferHost {
	c.t.Helper()
	if raw == nil || !bytes.Equal(h.input, d.data) {
		c.t.Fatal("ETH F1→F1 host verification needs the same literal mined envelope and real Geth source")
	}
	e, at := ethSNHostProof(c, raw, h)
	observed, err := raw.VerifyRegtestEthereumFullMoveSender(c.ctx, e, at, d.terms.Context, h.hash, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if observed.Kind() != ethraw.FullNativeMove || !bytes.Equal(observed.Calldata(), d.data) ||
		!slices.Equal(observed.Inputs(), []envelope.OutPoint{d.previous.ID}) {
		c.t.Fatal("ETH raw read did not authenticate the original receipt, ordinary From and exact candidate")
	}
	return observed
}

// Cryptographic host/proof check only, deliberately distinct from the real
// ledger outcome in the eventual runner. No registration can arise here.
func verifyBTCETHFMoveHost(c *compactLive, p btcETHFProofs, d btcETHFMoveDraft, h ethSNHost,
	observed *ethraw.FullNativeTransferHost) ethraw.FullNativeTransferTerms {
	c.t.Helper()
	_, relation := txcore.RegtestBTCETHFullMoveShape()
	if observed == nil || p.move == nil || p.move.Relation() != relation || p.budget != c.network.Budget || d.fee == nil {
		c.t.Fatal("ETH F1→F1 must verify the authentic signed host with the separately pinned Move relation")
	}
	v := d.terms
	v.Height = h.block.Height
	checked, err := observed.VerifyMove(v, d.previous, p.move, c.network.Slots)
	compactOK(c.t, err)
	at := chainindex.CarrierQuery{Height: h.block.Height, BlockHash: h.block.Hash, TxIndex: h.slot, CarrierIndex: 0}
	if checked.RequiresRegistration || checked.HostTxID != h.hash || checked.Position != at || !bytes.Equal(checked.Calldata, h.input) ||
		!slices.Equal(checked.Inputs, []envelope.OutPoint{d.previous.ID}) || len(checked.Outputs) != 1 ||
		checked.Outputs[0] != (envelope.OutPoint{Hash: checked.TxID, Index: 0}) || checked.TxID == (envelope.TxID{}) ||
		checked.TxID.String() == h.hash || checked.TxID == d.previous.ID.Hash || checked.Fee.Cmp(d.fee) != 0 {
		c.t.Fatal("verified original ETH host changed its actual position, one F output, or XAP fee")
	}
	e, err := envelope.Decode(h.input, c.network.Budget.Bytes)
	compactOK(c.t, err)
	projection, err := txcore.ParseEthereumLocalFull(e, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	base, id, ids, err := projection.CanonicalBase(h.hash, c.network.Slots, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(checked.Base) == 0 || !bytes.Equal(checked.Base, base) || id != checked.TxID || !slices.Equal(ids, checked.Outputs) {
		c.t.Fatal("verified ETH F1 successor did not use the canonical shared Base")
	}
	return checked
}
