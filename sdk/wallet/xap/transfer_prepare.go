package xap

import (
	"context"
	"reflect"

	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// PrepareTransfer proves exactly the reviewed plan using locally recovered
// witnesses. It neither reserves inputs nor persists or broadcasts anything.
// The caller must serialize sending and recheck before signing/submission;
// the final view/lock check is not an exclusive broadcast guarantee.
func (m *AssetManager) PrepareTransfer(ctx context.Context, keys *PersonalKeys, request TransferRequest, expected TransferPlan, prover *txcore.Prover, verifier *txcore.Verifier) (*PreparedAction, error) {
	plan, err := m.PlanTransfer(ctx, keys, request)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(plan, expected) {
		return nil, indexapi.ErrChanged
	}
	inputs, err := m.transferInputs(ctx, keys, plan)
	if err != nil {
		return nil, err
	}
	extra, err := transferQuantity(plan.ExtraFee, false)
	if err != nil {
		return nil, err
	}
	r := CompactRequest{Query: indexapi.Query{Scope: indexapi.Live, ExpectedView: &plan.View}, Chain: plan.Chain, Inputs: inputs, ExtraFee: extra, Sender: keys.SenderRecovery}
	for _, out := range plan.Outputs {
		owner, e := indexapi.ParseID(out.OwnerRoot)
		if e != nil {
			return nil, e
		}
		view, e := indexapi.ParseID(out.ViewPublicKey)
		if e != nil {
			return nil, e
		}
		witness := txcore.OutputWitness{SpendChain: out.SpendChain, Recipient: txcore.Recipient{OwnerRoot: owner, View: view}}
		for _, item := range out.Assets {
			key, e := indexapi.ParseID(item.AssetKey)
			if e != nil {
				return nil, e
			}
			ref, e := indexapi.DecimalUint(item.Ref)
			if e != nil || asset.Ref(ref).Validate() != nil || item.SpendChain != out.SpendChain {
				return nil, indexapi.ErrRequest
			}
			amount, e := transferQuantity(item.Amount, true)
			if e != nil {
				return nil, e
			}
			witness.Assets = append(witness.Assets, txcore.Entry{Ref: asset.Ref(ref), Asset: txcore.Asset{Key: key, Mode: asset.Mode(item.Mode), Precision: item.Precision}, Amount: amount})
		}
		r.Outputs = append(r.Outputs, witness)
	}
	prepared, err := m.client.PrepareCompact(ctx, r, m.network, prover, verifier)
	if err != nil {
		return nil, err
	}
	locks, err := m.locker.Reconcile(ctx, m.client)
	if err != nil {
		return nil, err
	}
	if !locks.Ready {
		return nil, indexapi.ErrNotReady
	}
	if !locks.View.Equal(plan.View) {
		return nil, indexapi.ErrChanged
	}
	for _, id := range locks.LockedInputs {
		for _, input := range plan.Inputs {
			if id == input.ID {
				return nil, indexapi.ErrChanged
			}
		}
	}
	if err = m.client.current(ctx, plan.View); err != nil {
		return nil, err
	}
	return prepared, nil
}

func (m *AssetManager) transferInputs(ctx context.Context, keys *PersonalKeys, plan TransferPlan) ([]CompactSpend, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q, status, err := m.pinKeys(ctx, keys)
	if err != nil {
		return nil, err
	}
	if !q.ExpectedView.Equal(plan.View) || m.cache.ReplayEpoch != status.LiveView.ReplayEpoch {
		return nil, indexapi.ErrChanged
	}
	if !cacheComplete(m.cache, status) {
		return nil, indexapi.ErrNotReady
	}
	coins, err := m.recoverCoinsLocked(ctx, q, keys)
	if err != nil {
		return nil, err
	}
	inputs := make([]CompactSpend, 0, len(plan.Inputs))
	for _, selected := range plan.Inputs {
		coin, ok := coins[selected.ID]
		if !ok || coin.SUTXO.SpendChain != plan.Chain {
			return nil, indexapi.ErrChanged
		}
		inputs = append(inputs, CompactSpend{Coin: coin, Keys: keys})
	}
	return inputs, nil
}
