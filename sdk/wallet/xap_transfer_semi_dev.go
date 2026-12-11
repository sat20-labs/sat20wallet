//go:build xapnative

package wallet

import (
	"context"
	"slices"

	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// XAPPrepareSemiBTCReturn prepares a native M DeAnchor to this account's
// existing Bitcoin UTXOs and reserves both targets in one wallet update.
// The exact prevouts and openings come from the wallet's accepted view.
func (p *Manager) XAPPrepareSemiBTCReturn(ctx context.Context, config XAPConfig, v txcore.View, prover *txcore.SemiVerifier,
	private, gas txcore.SemiPrevious, businessTarget, gasTarget btcwire.OutPoint,
	spend, next txcore.SemiOpening) (*snwire.NativeXAPFrame, []byte, error) {
	if prover == nil {
		return nil, nil, indexapi.ErrRequest
	}
	plan, err := p.xapBTCReturn(ctx, config, []btcwire.OutPoint{businessTarget, gasTarget})
	if err != nil {
		return nil, nil, err
	}
	chain := uint32(plan.context.ExecChain[0])<<8 | uint32(plan.context.ExecChain[1])
	tip, ok := plan.view.Tip(chain)
	if !ok || tip.Height < 0 || v.Context.Chain != chain || v.Context.Universe != plan.context.Universe ||
		v.Height != uint64(tip.Height)+1 || min(prover.Budget().Bytes, indexapi.MaxSignedTransactionBytes) != plan.maxBytes {
		return nil, nil, indexapi.ErrChanged
	}
	fingerprint, err := prover.Fingerprint()
	if err != nil {
		return nil, nil, err
	}
	relation := indexapi.Relation{Name: prover.Relation(), Fingerprint: indexapi.Hex(fingerprint)}
	if !slices.Contains(plan.relations, relation) {
		return nil, nil, indexapi.ErrInstance
	}
	keys, err := p.xapKeys(plan.session)
	if err != nil {
		return nil, nil, err
	}
	defer keys.Clear()
	recipient, err := xapsdk.CompactRecipient(keys)
	if err != nil {
		return nil, nil, err
	}
	draft, proof, err := xapsdk.PrepareNativeSemiBTCExit(v, plan.slots, prover, private, gas, plan.routes[0], plan.routes[1],
		recipient.View, keys.SenderRecovery, spend, next)
	if err != nil {
		return nil, nil, err
	}
	status, err := plan.session.client.Status(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !status.Ready || !status.LiveView.Equal(plan.view) {
		return nil, nil, indexapi.ErrChanged
	}
	if err := p.reserveXAPBTCReturn(ctx, plan); err != nil {
		return nil, nil, err
	}
	return draft, proof, nil
}
