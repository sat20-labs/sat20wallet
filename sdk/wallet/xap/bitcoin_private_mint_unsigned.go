package xap

import (
	"bytes"
	"context"
	"math/big"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type btcPrivateMintReview struct {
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
	plan btcPrivateMintReview, source btcPrivateMintGasSource, wallet *HostWallet,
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
	ready, err := asset.MintMature(deployment.Host.HostChain, deployment.Height, v.Height)
	if err != nil || !ready || terms.MintWindow && (v.Height < uint64(terms.MintStart) || v.Height > uint64(terms.MintEnd)) {
		return nil, ErrPersonalImmature
	}
	if _, err := terms.MintQuantity(deployment.Issued); err != nil {
		return nil, err
	}
	b, err := txcore.DecodePrivateMintBody(completedBase, v.Context, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	if b.Ticker != terms.Ticker || b.Outputs[0].Tier != plan.tier || len(b.Outputs) != len(plan.routes) ||
		len(b.Inputs) != 1 || b.Fee.Cmp(plan.fee) != 0 || b.ExtraFee.Cmp(plan.extra) != 0 {
		return nil, indexapi.ErrRequest
	}
	id, long := b.Inputs[0].PreviousOutPoint.Long()
	if !long || id != prev.ID {
		return nil, indexapi.ErrRequest
	}
	gas := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: 1}
	feeOutputs := []txcore.TieredFeeRecord{{Tier: plan.tier, SpendChain: v.Context.Chain, Entries: 1}}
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
	switch plan.tier {
	case txcore.TierAssetHidden:
		route := plan.routes[0]
		if route == 0 || route > uint64(len(native.TxOut)) || plan.recipient.OwnerRoot != ([32]byte{}) ||
			plan.recipient.View != b.Outputs[0].EncryptionKey {
			return nil, indexapi.ErrRequest
		}
		if _, err := txcore.RecoverBTCSemiMintSent(v, deployment, completedBase, n.Budget.Bytes, native.TxOut[route-1].PkScript, sender); err != nil {
			return nil, err
		}
	case txcore.TierFullyHidden:
		if plan.routes[0] != 0 || plan.recipient.Validate() != nil {
			return nil, indexapi.ErrRequest
		}
		opening, err := txcore.RecoverFullNativeMintSent(v, deployment, completedBase, n.Budget.Bytes, sender)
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
	spent, err := c.Spent(ctx, indexapi.SpentRequest{Query: q, Chain: v.Context.Chain, IDs: []string{id.String()}})
	if err != nil {
		return nil, err
	}
	if spent.Items[0].Spent {
		return nil, ErrPersonalSpent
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
