package xap

import (
	"bytes"
	"context"
	"math/big"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type btcMintReview struct {
	deployID       envelope.TxID // explicitly selected public DEPLOY P
	deployment     txcore.BTCPublicMintDeployment
	tier           txcore.DisclosureTier
	recipient      txcore.Recipient // M uses only View and the approved native route; F uses both keys
	fee, extra     *big.Int
	hostFeeSat     int64
	unsignedNative []byte // exact reviewed native template, before appending the carrier
	routes         []uint64
}

type btcPrivateMintFeeInput struct {
	id     envelope.OutPoint
	record txcore.TieredFeeRecord
}

func (p btcPrivateMintFeeInput) ResolveTieredFeeInput(id envelope.OutPoint) (txcore.TieredFeeRecord, error) {
	if p.id != id {
		return txcore.TieredFeeRecord{}, txcore.ErrUnavailable
	}
	return p.record, nil
}

// bindRegtestBitcoinPrivateMintUnsigned is the local handoff from the exact
// existing M/F constructor to the BTC builder. completedBase and proof must
// have been produced together by that constructor in this pinned view. This
// confirms the reviewed recipient, fees, actual funding and exact bytes.
// The constructor self-verifies its proof; this handoff is not independent
// proof verification or admission and never substitutes an unsigned witness
// for ReadBTCPrivateMint. It does not generate proof, sign, or return H/P.
// The sender recovery key stays local. Do not mutate inputs during the call.
func (c *IndexClient) bindRegtestBitcoinPrivateMintUnsigned(ctx context.Context, q indexapi.Query, n CompactNetwork,
	plan btcMintReview, source btcPrivateMintGasSource, wallet *HostWallet,
	completedBase, proof []byte, sender [32]byte) ([]byte, error) {
	defer clear(sender[:])
	if c == nil || ctx == nil || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live || q.Validate() != nil ||
		wallet == nil || plan.deployID == (envelope.TxID{}) || sender == ([32]byte{}) ||
		plan.tier != txcore.TierAssetHidden && plan.tier != txcore.TierFullyHidden ||
		len(plan.routes) == 0 || len(plan.routes) > 2 || len(plan.unsignedNative) == 0 ||
		plan.fee == nil || plan.fee.Sign() <= 0 || plan.fee.BitLen() > 128 ||
		plan.extra == nil || plan.extra.Sign() < 0 || plan.extra.BitLen() > 128 ||
		plan.hostFeeSat <= 0 || plan.hostFeeSat > btcutil.MaxSatoshi || plan.deployment.Issued == nil ||
		plan.deployment.Terms.MintAmount == nil || plan.deployment.Terms.Supply == nil ||
		len(completedBase) == 0 || len(proof) == 0 {
		return nil, indexapi.ErrRequest
	}
	if n.Budget.Bytes <= 0 || n.Budget.Bytes > indexapi.MaxBytes || len(plan.unsignedNative) > indexapi.MaxSignedTransactionBytes ||
		len(completedBase) > n.Budget.Bytes || len(proof) > n.Budget.Bytes {
		return nil, indexapi.ErrTooLarge
	}
	snapshot := *q.ExpectedView
	snapshot.Chains = slices.Clone(snapshot.Chains)
	q.ExpectedView = &snapshot
	plan.unsignedNative, plan.routes = bytes.Clone(plan.unsignedNative), slices.Clone(plan.routes)
	plan.fee, plan.extra = new(big.Int).Set(plan.fee), new(big.Int).Set(plan.extra)
	plan.deployment.Issued = new(big.Int).Set(plan.deployment.Issued)
	plan.deployment.Terms.Supply = new(big.Int).Set(plan.deployment.Terms.Supply)
	plan.deployment.Terms.MintAmount = new(big.Int).Set(plan.deployment.Terms.MintAmount)
	completedBase, proof = bytes.Clone(completedBase), bytes.Clone(proof)

	prev, err := source.fullNativeInput(snapshot, n)
	if err != nil {
		return nil, err
	}
	v := source.facts.TermsView
	deployment, err := c.readRegtestBitcoinPublicMintIssuance(ctx, q, n, plan.deployID)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(deployment, plan.deployment) || v.NativeDeployments[deployment.Terms.Ticker] != deployment.Host {
		return nil, indexapi.ErrChanged
	}
	terms := deployment.Terms
	if terms.SelfMint && (!txscript.IsPayToTaproot(deployment.IssuerPkScript) ||
		!bytes.Equal(deployment.IssuerPkScript, prev.Output.PublicCondition)) {
		return nil, indexapi.ErrRequest
	}
	// The reviewed tier is a consistency check, not a caller-selected issuance mode.
	tier := terms.MintOutputTier()
	if plan.tier != tier || tier != txcore.TierAssetHidden && tier != txcore.TierFullyHidden {
		return nil, indexapi.ErrRequest
	}
	ready, err := asset.MintMature(deployment.Host.HostChain, deployment.Height, v.Height)
	if err != nil || !ready {
		return nil, ErrPersonalImmature
	}
	if _, err := terms.MintBatchAt(deployment.Host.HostChain, v.Context.Chain, v.Height, tier, deployment.Issued); err != nil {
		return nil, err
	}
	b, err := txcore.DecodePrivateMintBody(completedBase, v.Context, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	if b.Ticker != terms.Ticker || b.Outputs[0].Tier != tier || len(b.Outputs) != len(plan.routes) ||
		len(b.Inputs) != 1 || b.Fee.Cmp(plan.fee) != 0 || b.ExtraFee.Cmp(plan.extra) != 0 {
		return nil, indexapi.ErrRequest
	}
	id := b.Inputs[0].PreviousOutPoint
	if id.Hash == (envelope.TxID{}) || id != prev.ID {
		return nil, indexapi.ErrRequest
	}
	gas := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: 1}
	feeOutputs := []txcore.TieredFeeRecord{{Tier: tier, SpendChain: v.Context.Chain, Entries: 1}}
	shape := txcore.Shape{Operation: envelope.Mint, Inputs: []int{1}, Outputs: []int{1}}
	if len(b.Outputs) == 2 {
		feeOutputs = append(feeOutputs, gas)
		shape.Outputs = append(shape.Outputs, 1)
	}
	if err := shape.Validate(n.Budget); err != nil {
		return nil, err
	}
	fee, err := v.Policy.QuoteTiered(envelope.Mint, v.Context.Chain, v.Height, []envelope.OutPoint{id}, btcPrivateMintFeeInput{id: id, record: gas}, feeOutputs, b.ExtraFee)
	if err != nil {
		return nil, err
	}
	left := new(big.Int).Sub(prev.Output.PublicAssets[0].Amount, fee)
	if fee.Cmp(b.Fee) != 0 || len(b.Outputs) == 1 && left.Sign() != 0 ||
		len(b.Outputs) == 2 && (left.Sign() <= 0 || left.Cmp(b.Outputs[1].PublicAssets[0].Amount) != 0) {
		return nil, ErrPersonalFunds
	}

	native := wire.NewMsgTx(wire.TxVersion)
	r := bytes.NewReader(plan.unsignedNative)
	if err := native.Deserialize(r); err != nil || r.Len() != 0 {
		return nil, indexapi.ErrRequest
	}
	var original bytes.Buffer
	if err := native.SerializeNoWitness(&original); err != nil || !bytes.Equal(original.Bytes(), plan.unsignedNative) {
		return nil, indexapi.ErrRequest
	}
	switch tier {
	case txcore.TierAssetHidden:
		route := plan.routes[0]
		if route == 0 || route > uint64(len(native.TxOut)) || plan.recipient.OwnerRoot != ([32]byte{}) ||
			plan.recipient.View != b.Outputs[0].EncryptionKey {
			return nil, indexapi.ErrRequest
		}
		if _, err := txcore.CheckBTCSemiMintDraft(v, deployment, completedBase, n.Budget.Bytes, native.TxOut[route-1].PkScript, sender); err != nil {
			return nil, err
		}
	case txcore.TierFullyHidden:
		if plan.routes[0] != 0 || plan.recipient.Validate() != nil {
			return nil, indexapi.ErrRequest
		}
		opening, err := txcore.CheckFullNativeMintDraft(v, deployment, completedBase, n.Budget.Bytes, sender, plan.recipient)
		if err != nil {
			return nil, err
		}
		match := opening.Recipient == plan.recipient
		clear(opening.Seed[:])
		clear(opening.Rho[:])
		if !match {
			return nil, indexapi.ErrRequest
		}
	}
	// Strip only witness bytes from the known original parent. Neither the
	// completed private draft nor sender/recipient material is sent to the index.
	fund, err := readBTCFees([]BitcoinFeeInput{source.funding}, prev.Output.PublicCondition)
	if err != nil {
		return nil, err
	}
	var parent bytes.Buffer
	if err := fund.txs[0].SerializeNoWitness(&parent); err != nil {
		return nil, err
	}
	funding := BitcoinFeeInput{PreviousTransaction: parent.Bytes(), OutputIndex: id.Index}
	tx, err := BuildRegtestBitcoinPrivateMint(native, v.Context, completedBase, plan.routes, proof, wallet,
		[]BitcoinFeeInput{funding}, plan.hostFeeSat, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: q, Chain: v.Context.Chain, IDs: []string{id.String()}}); err != nil {
		return nil, err
	}
	facts, err := c.QueryFeeFacts(ctx, indexapi.FeeRequest{HostQuery: source.facts.HostFacts.HostQuery,
		Inputs: []indexapi.FeeInput{{PreviousTransaction: funding.PreviousTransaction, OutputIndex: funding.OutputIndex}}})
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(facts, source.facts.HostFacts) {
		return nil, indexapi.ErrChanged
	}
	if err := c.current(ctx, snapshot); err != nil {
		return nil, err
	}
	var unsigned bytes.Buffer
	if err := tx.SerializeNoWitness(&unsigned); err != nil {
		return nil, err
	}
	return unsigned.Bytes(), nil
}


// RegtestBitcoinMintDraft holds the exact locally reviewed candidate.
// The sender key and seed are not retained. The existing signing path checks
// the same accepted DEPLOY, issuance, funding, and approved bytes again.
type RegtestBitcoinMintDraft struct {
	plan btcMintReview
	source btcPrivateMintGasSource
	completedBase, proof, unsigned []byte
}

func (d *RegtestBitcoinMintDraft) UnsignedBytes() []byte {
	if d == nil {
		return nil
	}
	return bytes.Clone(d.unsigned)
}

// PrepareRegtestBitcoinMint constructs a T/M/F mint from
// an explicitly selected mature transparent Gas output. The funding DEPLOY
// need not be the asset's DEPLOY; fixed GAS MINT and ordinary T/M/F MINT
// change are also supported. gasBlock is the original containing BTC block
// for ordinary MINT change, and is not required for the other sources. The
// actual accepted MintMode chooses the constructor; supplied proof handles
// must be preloaded for the exact M/F layout. Routes are vout+1 for
// physical outputs, zero for the virtual F payout, never a mode selector.
// Transparent issuance uses no proof, recovery fields or ExtraFee.
// This is an isolated regtest path; SelfMint requires issuer-controlled
// funding and the final native signature, independently checked on admission.
func (c *IndexClient) PrepareRegtestBitcoinMint(ctx context.Context, q indexapi.Query, n CompactNetwork,
	wallet *HostWallet, native *wire.MsgTx, deployP envelope.TxID, gasID envelope.OutPoint, gasOriginal, gasBlock []byte,
	routes []uint64, recipient txcore.Recipient, seed, sender [32]byte,
	semi *txcore.BTCSemiMintProof, full *txcore.FullNativeMintProof, extra *big.Int,
	hostFeeSat int64) (*RegtestBitcoinMintDraft, error) {
	defer clear(seed[:])
	defer clear(sender[:])
	if c == nil || ctx == nil || wallet == nil || native == nil || q.ExpectedView == nil ||
		len(native.TxIn) != 1 || native.TxIn[0] == nil || native.TxIn[0].PreviousOutPoint != gasID ||
		native.TxIn[0].Sequence != ^uint32(0) || len(native.TxIn[0].SignatureScript) != 0 ||
		len(native.TxIn[0].Witness) != 0 || len(native.TxOut) == 0 ||
		len(routes) == 0 || len(routes) > 2 || extra == nil || extra.Sign() < 0 || extra.BitLen() > 128 ||
		hostFeeSat <= 0 || hostFeeSat > btcutil.MaxSatoshi ||
		n.Budget.Bytes <= 0 || n.Budget.Bytes > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	for _, out := range native.TxOut {
		if out == nil {
			return nil, indexapi.ErrRequest
		}
	}
	if native.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	native = native.Copy()
	routes = slices.Clone(routes)
	extra = new(big.Int).Set(extra)
	deployment, err := c.readRegtestBitcoinPublicMintIssuance(ctx, q, n, deployP)
	if err != nil {
		return nil, err
	}
	// Select the funding reader from the actual accepted producer, not from
	// the asset being minted. A failed check must not fall back to another
	// producer type or presume an unrecognized output is free of assets.
	pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: gasID.String()})
	if err != nil {
		return nil, err
	}
	carrier, err := envelope.Decode(pub.Envelope, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	var facts BitcoinPublicDeployInputFacts
	switch {
	case txcore.BTCPublicDeployFrame(carrier):
		facts, err = c.ReadRegtestBitcoinPaidMintDeployGas(ctx, q, n, gasID, gasOriginal, wallet)
	case txcore.BTCPaidMintFrame(carrier):
		facts, err = c.ReadRegtestBitcoinMintGasChange(ctx, q, n, gasID, gasOriginal, gasBlock, wallet)
	case txcore.BTCMintFrame(carrier):
		facts, err = c.ReadRegtestBitcoinPublicDeployInputs(ctx, q, n, native,
			[]BitcoinFeeInput{{PreviousTransaction: gasOriginal, OutputIndex: gasID.Index}},
			[]envelope.OutPoint{gasID}, wallet)
	default:
		return nil, indexapi.ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	if len(facts.Previous) != 1 || facts.Previous[0].ID != gasID || facts.TermsView.NativeDeployments == nil {
		return nil, indexapi.ErrChanged
	}
	v := facts.TermsView
	// This identity is obtained from the same accepted public DEPLOY read,
	// not from a caller's tier, recipient, or an unrelated prior mint.
	if old, ok := v.NativeDeployments[deployment.Terms.Ticker]; ok && old != deployment.Host {
		return nil, indexapi.ErrChanged
	}
	v.NativeDeployments[deployment.Terms.Ticker] = deployment.Host
	facts.TermsView = v
	fund, err := readBTCFees([]BitcoinFeeInput{{PreviousTransaction: gasOriginal, OutputIndex: gasID.Index}}, facts.Previous[0].Output.PublicCondition)
	if err != nil {
		return nil, err
	}
	var parent bytes.Buffer
	if err := fund.txs[0].SerializeNoWitness(&parent); err != nil {
		return nil, err
	}
	source := btcPrivateMintGasSource{facts: facts, funding: BitcoinFeeInput{PreviousTransaction: parent.Bytes(), OutputIndex: gasID.Index}}
	prev, err := source.fullNativeInput(facts.Snapshot, n)
	if err != nil {
		return nil, err
	}
	checked := deployment
	if checked.Terms.SelfMint {
		if !txscript.IsPayToTaproot(checked.IssuerPkScript) || !bytes.Equal(checked.IssuerPkScript, prev.Output.PublicCondition) {
			return nil, indexapi.ErrRequest
		}
		// The native template has exactly this authenticated funding input.
		// Actual host authorization is independently checked after signing.
		checked.SelfMintAuthorized = true
	}
	tier := deployment.Terms.MintOutputTier()
	if tier == txcore.TierTransparent {
		if extra.Sign() != 0 {
			return nil, indexapi.ErrUnsupported
		}
		routing, err := transparentMintRouting(routes, len(native.TxOut))
		if err != nil {
			return nil, err
		}
		ids := []envelope.OutPoint{gasID}
		amounts, err := txcore.PlanBTCPaidMintAmounts(v, deployment.Terms, ids, facts.Previous, routing, n.Budget)
		if err != nil {
			return nil, err
		}
		tx, err := BuildRegtestBitcoinPaidMint(native, v.Context, deployment.Terms.Ticker, ids, routing, amounts, n.Budget.Bytes)
		if err != nil {
			return nil, err
		}
		payout, err := txcore.CheckBTCPublicPaidMintTerms(v, checked, deployment.Terms.Ticker,
			ids, facts.Previous, tx, uint32(len(tx.TxOut)-1), routing, n.Budget)
		if err != nil {
			return nil, err
		}
		var totalOut int64
		for _, out := range tx.TxOut {
			totalOut += out.Value // bounded by the common native builder
		}
		if totalOut > fund.total || fund.total-totalOut != hostFeeSat {
			return nil, indexapi.ErrRequest
		}
		var baseBytes, unsigned bytes.Buffer
		if err := native.SerializeNoWitness(&baseBytes); err != nil {
			return nil, err
		}
		if err := tx.SerializeNoWitness(&unsigned); err != nil {
			return nil, err
		}
		if err := c.current(ctx, facts.Snapshot); err != nil {
			return nil, err
		}
		plan := btcMintReview{deployID: deployP, deployment: deployment, tier: tier,
			fee: payout.Fee, extra: extra, hostFeeSat: hostFeeSat, unsignedNative: baseBytes.Bytes(), routes: routes}
		return &RegtestBitcoinMintDraft{plan: plan, source: source, unsigned: unsigned.Bytes()}, nil
	}
	hasChange := len(routes) == 2
	minted := txcore.TieredTransferOutput{Tier: tier, SpendChain: v.Context.Chain}
	var payment []byte
	switch tier {
	case txcore.TierAssetHidden:
		if semi == nil || !semi.MatchesLayout(1, hasChange, n.Budget) || routes[0] == 0 ||
			routes[0] > uint64(len(native.TxOut)) || recipient.OwnerRoot != ([32]byte{}) {
			return nil, indexapi.ErrUnsupported
		}
		payment = native.TxOut[routes[0]-1].PkScript
		if !txscript.IsPayToTaproot(payment) {
			return nil, indexapi.ErrRequest
		}
		minted.EntryCount = 1
	case txcore.TierFullyHidden:
		if full == nil || !full.MatchesLayout(1, hasChange, n.Budget) || routes[0] != 0 || recipient.Validate() != nil {
			return nil, indexapi.ErrUnsupported
		}
	default:
		return nil, indexapi.ErrUnsupported
	}
	gas := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: 1}
	feeOutputs := []txcore.TieredFeeRecord{{Tier: tier, SpendChain: v.Context.Chain, Entries: 1}}
	if hasChange {
		feeOutputs = append(feeOutputs, gas)
	}
	fee, err := v.Policy.QuoteTiered(envelope.Mint, v.Context.Chain, v.Height, []envelope.OutPoint{gasID},
		btcPrivateMintFeeInput{id: gasID, record: gas}, feeOutputs, extra)
	if err != nil {
		return nil, err
	}
	left := new(big.Int).Sub(prev.Output.PublicAssets[0].Amount, fee)
	outputs := []txcore.TieredTransferOutput{minted}
	if hasChange {
		route := routes[1]
		if route == 0 || route > uint64(len(native.TxOut)) || route == routes[0] || left.Sign() <= 0 {
			return nil, indexapi.ErrRequest
		}
		script := native.TxOut[route-1].PkScript
		if !txscript.IsPayToTaproot(script) {
			return nil, indexapi.ErrRequest
		}
		outputs = append(outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain,
			PublicCondition: bytes.Clone(script), PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: left, Precision: v.Policy.Gas.Precision}}})
	} else if left.Sign() != 0 {
		return nil, ErrPersonalFunds
	}
	body := txcore.PrivateMintBody{Ticker: deployment.Terms.Ticker, TieredTransfer: txcore.TieredTransfer{
		Context: v.Context, Inputs: []envelope.TxIn{{PreviousOutPoint: gasID, Sequence: ^uint32(0)}},
		Outputs: outputs, Fee: fee, ExtraFee: extra,
	}}
	previous := []txcore.FullNativePublicInput{prev}
	var completed, proof []byte
	switch tier {
	case txcore.TierAssetHidden:
		completed, err = txcore.BuildBTCSemiMintBase(v, checked, previous, body, n.Budget, payment, recipient.View, seed, sender)
		if err == nil {
			proof, err = semi.ProveBase(v, checked, previous, completed, seed, sender)
		}
	case txcore.TierFullyHidden:
		body, proof, err = full.Build(v, checked, previous, body, recipient, seed, sender)
		if err == nil {
			completed, err = txcore.EncodePrivateMintBody(body, n.Budget.Bytes)
		}
	}
	if err != nil {
		return nil, err
	}
	var unsignedNative bytes.Buffer
	if err := native.SerializeNoWitness(&unsignedNative); err != nil {
		return nil, err
	}
	plan := btcMintReview{deployID: deployP, deployment: deployment, tier: tier, recipient: recipient,
		fee: fee, extra: extra, hostFeeSat: hostFeeSat, unsignedNative: unsignedNative.Bytes(), routes: routes}
	q.ExpectedView = &facts.Snapshot
	unsigned, err := c.bindRegtestBitcoinPrivateMintUnsigned(ctx, q, n, plan, source, wallet, completed, proof, sender)
	if err != nil {
		return nil, err
	}
	return &RegtestBitcoinMintDraft{plan: plan, source: source, completedBase: completed, proof: proof, unsigned: unsigned}, nil
}

// transparentMintRouting uses the same logical route convention as the
// private constructor. The accepted deployment, not this route, selects T.
func transparentMintRouting(routes []uint64, outputs int) (txcore.BTCPaidMintRouting, error) {
	var routing txcore.BTCPaidMintRouting
	if len(routes) < 1 || len(routes) > 2 || outputs <= 0 || routes[0] == 0 ||
		routes[0] > uint64(outputs) || routes[0]-1 > uint64(^uint32(0)) {
		return routing, indexapi.ErrRequest
	}
	routing.MintVout = uint32(routes[0]-1)
	if len(routes) == 2 {
		if routes[1] == 0 || routes[1] > uint64(outputs) || routes[1] == routes[0] ||
			routes[1]-1 > uint64(^uint32(0)) {
			return routing, indexapi.ErrRequest
		}
		vout := uint32(routes[1]-1)
		routing.ChangeVout = &vout
	}
	return routing, nil
}
