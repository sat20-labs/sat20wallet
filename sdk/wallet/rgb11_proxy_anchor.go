package wallet

import (
	"context"
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func (p *rgb11Manager) loadRGB11ProxyAnchor() (*rgb11L1MonitorCheckpoint, error) {
	checkpoint, err := p.loadRGB11L1MonitorCheckpoint()
	if err != nil {
		return nil, err
	}
	for _, block := range checkpoint.Blocks {
		if !canonicalSettlementTxID(block.Hash) {
			return nil, fmt.Errorf("%w: invalid RGB11 Proxy checkpoint hash", ErrRGB11Inconsistent)
		}
	}
	return checkpoint, nil
}

// The first ordinary Proxy preparation needs a durable starting point before
// taking any input. Use the original proof resolver in read-only mode and
// publish just its locally verified checkpoint, never its candidate balances.
func (p *rgb11Manager) ensureRGB11ProxyAnchor(ctx context.Context) error {
	if _, err := p.loadRGB11ProxyAnchor(); !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	if p.Manager.utxoLockerL1 == nil || p.requireRGB11CurrentL1Branch() != nil {
		return errRGB11FirstAnchorPending
	}
	owner := p.accountManagementOwner()
	epoch := owner.l1CarrierReorgEpoch.Load()
	view, err := p.localL1AssetView()
	if err != nil {
		return err
	}
	if len(view.carriers) == 0 || len(view.faults) != 0 || view.pendingChain || view.pendingProxy {
		return errRGB11FirstAnchorPending
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return err
	}
	release := p.beginRGB11ReservationRead()
	current, err := p.readRGB11LocalLocked(walletID)
	release()
	if err != nil {
		return err
	}
	tip, err := owner.prepareL1CarrierColdFrontier(ctx)
	if err != nil {
		return err
	}
	evidence, ok := p.evidence.(*indexerBitcoinEvidenceProvider)
	if !ok || evidence == nil || tip == nil || tip.sourceID == "" || !canonicalSettlementTxID(tip.point.Hash) {
		return errRGB11FirstAnchorPending
	}
	facts := newRGB11CandidateEvidence(&indexerBitcoinEvidenceProvider{client: tip.source, genesis: evidence.genesis})
	facts.observedTip = &rgb11wallet.BitcoinTip{Height: tip.point.Height, BlockHash: tip.point.Hash}
	checkCtx := context.WithValue(ctx, rgb11CandidateFactsKey{}, facts)
	resolved, err := p.resolveRGB11RecoveryProjection(checkCtx, current)
	if err != nil {
		return err
	}
	if resolved.publication == nil || resolved.recoveryEpoch != epoch || resolved.checkEvidence == nil ||
		len(resolved.carrierValues) != len(view.carriers) || len(resolved.lockReasons) != len(view.carriers) ||
		!sameRGB11AnchorBusiness(current, resolved.snapshot) {
		return errRGB11FirstAnchorPending
	}
	hashAt := shareRGB11HistoricalHashes(tip.point.Height, tip.hashAt)
	// A status from the backing node can be ahead of the indexer. Confirm
	// the observed assignments on the accepted, indexed branch itself.
	for _, status := range facts.statuses {
		if status == nil || !status.Confirmed {
			continue
		}
		if status.BlockHeight <= 0 || status.BlockHeight > tip.point.Height ||
			status.Confirmations > tip.point.Height-status.BlockHeight+1 {
			return errRGB11FirstAnchorPending
		}
		hash, err := hashAt(status.BlockHeight)
		if err != nil {
			return err
		}
		if hash != status.BlockHash {
			return errRGB11FirstAnchorPending
		}
	}
	checkpoint, err := buildRGB11L1MonitorCheckpoint(tip.point, hashAt)
	if err != nil {
		return err
	}
	if err := resolved.checkEvidence(); err != nil {
		return err
	}
	latest, err := owner.prepareL1CarrierColdFrontier(ctx)
	if err != nil {
		return err
	}
	if latest == nil || latest.source != tip.source || latest.point != tip.point {
		return errRGB11StaleLocal
	}
	return p.publishRGB11ProxyAnchor(ctx, current, view, resolved, checkpoint)
}

func (p *rgb11Manager) publishRGB11ProxyAnchor(ctx context.Context, before *RGB11WalletSnapshot,
	view *l1AssetView, resolved *rgb11ResolvedRecoveryProjection, checkpoint *rgb11L1MonitorCheckpoint) error {
	scope, err := p.rgb11AccountManagedScopeID()
	if err != nil {
		return err
	}
	release := p.beginRGB11ReservationRead()
	defer release()
	owner := p.accountManagementOwner()
	owner.mutex.RLock()
	defer owner.mutex.RUnlock()
	if err := p.checkRGB11CatalogIDLocked(owner); err != nil {
		return err
	}
	if err := owner.checkAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
		return err
	}
	if err := owner.checkAccountWriteLocked(rgb11AccountManagedProviderID, scope); err != nil {
		return err
	}
	locker := p.Manager.utxoLockerL1
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return err
	}
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.requireRGB11CurrentL1Branch(); err != nil {
		return err
	}
	now, err := owner.l1PublicationViewLocked()
	if err != nil {
		return err
	}
	if now != resolved.publication.view || now.reorg != resolved.recoveryEpoch ||
		owner.l1CarrierRewinds != 0 || owner.l1CarrierApplyActive != 0 || now.pending.valid() ||
		owner.rgbManager == nil || owner.rgbManager.scopeStates != p.scopeStates {
		return errRGB11StaleLocal
	}
	if existing, err := p.loadRGB11ProxyAnchor(); !errors.Is(err, indexer.ErrKeyNotFound) {
		if err != nil {
			return err
		}
		for _, block := range checkpoint.Blocks {
			if existing.Tip == block {
				return nil // an independently published, matching local checkpoint
			}
		}
		return errRGB11StaleLocal
	}
	actual, err := p.readRGB11LocalLocked(before.WalletID)
	if err != nil {
		return err
	}
	if rgb11SnapshotChanged(before, actual) {
		return errRGB11StaleLocal
	}
	r := p.scopeStates
	key := p.rgb11ScopeKey()
	r.mu.RLock()
	defer r.mu.RUnlock()
	state := r.states[key]
	if r.stopping || r.assetViews[key] != view || state.coldStartup != 0 ||
		len(state.ProofFaults) != 0 || len(state.ReservationConflicts) != 0 {
		return errRGB11StaleLocal
	}
	for point, carrier := range view.carriers {
		lock := locker.lockmap[point]
		if lock == nil || lock.Owner != nil || lock.Reason != sdkcommon.UtxoLockRGB || lock.ReservationID != "" ||
			lock.Value != carrier.value || lock.Value <= 0 || resolved.carrierValues[point] != lock.Value ||
			resolved.lockReasons[point] != sdkcommon.UtxoLockRGB || locker.protectedInputActive(point) ||
			locker.confirmedL1InputSpent(point) {
			return errRGB11FirstAnchorPending
		}
	}
	return p.saveRGB11L1MonitorCheckpoint(checkpoint)
}
