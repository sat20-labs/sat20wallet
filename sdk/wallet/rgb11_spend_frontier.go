package wallet

import (
	"context"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// No additional Bitcoin request: compare network-derived retirements against
// the hashes already accepted by this wallet's one block consumer. A live
// physical lock whose historical proof is outside that window is left alone.
func (p *rgb11Manager) pinRGB11RecoverySpends(ctx context.Context, current *RGB11WalletSnapshot, resolved *rgb11ResolvedRecoveryProjection,
	plan *rgb11LockPlan, settlement *rgb11AccountSettlement) (context.Context, error) {
	var recipient *rgb11RecoveryFrontier
	if ctx != nil {
		recipient, _ = ctx.Value(rgb11SpliceRecipientFrontierKey{}).(*rgb11RecoveryFrontier)
	}
	if len(resolved.spendBlocks) == 0 && len(resolved.receiptUpdates) == 0 && !resolved.pinSpliceBranch && settlement == nil && recipient == nil {
		return ctx, nil
	}
	if p.Manager.utxoLockerL1 == nil {
		return ctx, ErrRGB11Inconsistent
	}
	owner := p.accountManagementOwner()
	guard := &rgb11RecoveryFrontier{epoch: resolved.recoveryEpoch, settlement: settlement,
		observation: resolved.spendObservation, spends: resolved.spendBlocks, spliceReanchors: resolved.receiptUpdates}
	if recipient != nil {
		guard.epoch, guard.requireExactTip, guard.requireMined = recipient.epoch, true, recipient.requireMined
		guard.minedRecipientPoint, guard.minedWitness = recipient.minedRecipientPoint, recipient.minedWitness
		guard.spliceEvidence = recipient.spliceEvidence
		if guard.observation.valid() && guard.observation != recipient.observation {
			return ctx, recoverySpendBranchError(guard)
		}
		guard.observation = recipient.observation
	}
	if anchor, ok := ctx.Value(rgb11RecoveryAnchorKey{}).(RGB11L1ChainPoint); ok && resolved.forkCommit == nil {
		point := l1CarrierPoint(anchor)
		guard.replay = &point
	}

	// Do not hold the frontier across Locker, or either across RPC.
	p.Manager.utxoLockerL1.mutex.RLock()
	existing := make(map[string]int64, len(resolved.spendBlocks))
	for point := range resolved.spendBlocks {
		existing[point] = p.Manager.utxoLockerL1.confirmedCarrierSpends[point]
	}
	p.Manager.utxoLockerL1.mutex.RUnlock()

	owner.l1CarrierFrontierMu.Lock()
	window, err := p.checkRGB11SpendFrontierLocked(guard)
	owner.l1CarrierFrontierMu.Unlock()
	if err != nil {
		return ctx, err
	}
	last := l1CarrierPoint{}
	if len(window) != 0 {
		last = window[len(window)-1]
	}
	if !last.valid() || guard.observation.Height > last.Height {
		guard.unstableFrontier = &last
	}
	for outpoint, block := range resolved.spendBlocks {
		_, known := l1RecoveryPointInWindow(window, block.Height)
		known = known || resolved.clientSpends[outpoint] == block && block.valid()
		if existing[outpoint] != 0 && (resolved.forkCommit == nil || resolved.forkCommit.spends[outpoint] == nil) {
			// Existing history is not replaced by a redundant observation;
			// only an accepted rewind can remove it.
			delete(plan.ConfirmedMarkers, outpoint)
			continue
		}
		if !known || !block.valid() {
			delete(plan.ConfirmedMarkers, outpoint)
			if plan.UnverifiedSpends == nil {
				plan.UnverifiedSpends = make(map[string]bool)
			}
			plan.UnverifiedSpends[outpoint] = true
		}
	}
	if len(plan.UnverifiedSpends) != 0 && current != nil {
		// Already-historical records can remain in immutable storage without
		// an active lock. A newly seen unverified spend must not lose the
		// only protection for a live or newly imported wallet proof.
		local, err := rgb11wallet.SplitLocalProjection(current.ProjectionRecords, resolved.faults...)
		if err != nil {
			return ctx, err
		}
		proofs := local.Proofs
		history, live := make(map[string]bool), make(map[string]bool)
		for _, proof := range proofs {
			if !plan.UnverifiedSpends[proof.OutPoint] {
				continue
			}
			if proof.Status == "spending" {
				history[proof.OutPoint] = true
			} else {
				live[proof.OutPoint] = true
			}
		}
		for point := range live {
			delete(history, point)
		}
		plan.UnlockedHistory = history
	}
	plan.OwnSpendCarriers = resolved.ownSpendCarriers
	return context.WithValue(ctx, rgb11RecoveryFrontierKey{}, guard), nil
}

func l1RecoveryPointInWindow(window []l1CarrierPoint, height int64) (l1CarrierPoint, bool) {
	if len(window) != 0 {
		i := height - window[0].Height
		if i >= 0 && i < int64(len(window)) {
			return window[i], true
		}
	}
	return l1CarrierPoint{}, false
}

func (guard *rgb11RecoveryFrontier) matchesSpendWindow(window []l1CarrierPoint) bool {
	if guard.requireExactTip && (len(window) == 0 || window[len(window)-1] != guard.observation) {
		return false
	}
	if guard.unstableFrontier != nil {
		last := l1CarrierPoint{}
		if len(window) != 0 {
			last = window[len(window)-1]
		}
		if last != *guard.unstableFrontier {
			return false
		}
	}
	check := func(point l1CarrierPoint) bool {
		accepted, known := l1RecoveryPointInWindow(window, point.Height)
		return !known || !point.valid() || accepted == point
	}
	if (len(window) != 0 && guard.observation.valid() && guard.observation.Height < window[0].Height) || !check(guard.observation) {
		return false
	}
	for _, block := range guard.spends {
		if !check(block) {
			return false
		}
	}
	return true
}

func recoverySpendBranchError(guard *rgb11RecoveryFrontier) error {
	if guard.settlement != nil {
		return rgb11ManualConflict("", "", "")
	}
	return fmt.Errorf("%w: RGB wallet spend observation is not on the accepted Bitcoin branch", errL1BranchRecoveryInProgress)
}

func (p *rgb11Manager) checkRGB11SpendFrontierLocked(guard *rgb11RecoveryFrontier) ([]l1CarrierPoint, error) {
	window, err := p.rgb11SpendWindowLocked(guard)
	if err != nil {
		return nil, err
	}
	if !p.accountManagementOwner().IsServerMode() && guard.requireMined != nil {
		return nil, nil // the exact receipt was checked without a consumed block window
	}
	if !guard.matchesSpendWindow(window) {
		return nil, recoverySpendBranchError(guard)
	}
	return window, nil
}

// Caller holds the shared frontier. The only exceptional recovery allowed is
// the existing forced scope replay for this exact acknowledged consumer tip.
func (p *rgb11Manager) rgb11SpendWindowLocked(guard *rgb11RecoveryFrontier) ([]l1CarrierPoint, error) {
	owner := p.accountManagementOwner()
	if owner.l1CarrierReorgEpoch.Load() != guard.epoch || owner.l1CarrierRewinds != 0 ||
		(guard.settlement != nil && !p.accountSettlementAnchoredLocked(guard.settlement)) {
		return nil, recoverySpendBranchError(guard)
	}
	if owner.IsServerMode() {
		fork, tip := owner.coreL1BranchState()
		if mined := guard.requireMined; mined != nil {
			owner.status.RLock()
			hash := owner.status.BlockHashMapL1[int(mined.Height)]
			owner.status.RUnlock()
			if hash != mined.Hash {
				if hash != "" || guard.minedRecipientPoint == "" || guard.minedWitness == "" {
					return nil, recoverySpendBranchError(guard)
				}
				matched, err := owner.coreSpliceMatches(guard.minedRecipientPoint, *mined, guard.minedWitness, nil)
				if err == nil && !matched && fork == nil {
					matched, err = owner.coreSpliceArchiveMatches(guard.minedRecipientPoint, *mined, guard.minedWitness)
				}
				if err != nil {
					return nil, err
				}
				if !matched {
					return nil, recoverySpendBranchError(guard)
				}
			}
		}
		if guard.replay != nil {
			if fork == nil || !fork.readyAt(tip) || tip != *guard.replay {
				return nil, recoverySpendBranchError(guard)
			}
		} else if fork != nil {
			return nil, recoverySpendBranchError(guard)
		}
		if tip.valid() {
			return []l1CarrierPoint{tip}, nil
		}
		return nil, nil
	}
	if guard.replay != nil {
		return nil, recoverySpendBranchError(guard)
	}
	if guard.requireExactTip || guard.requireMined != nil {
		mined := guard.requireMined
		if guard.spliceEvidence == nil || mined == nil || !mined.valid() || !guard.observation.valid() ||
			mined.Height > guard.observation.Height || !canonicalSettlementTxID(guard.minedWitness) || len(guard.spends) != 0 {
			return nil, recoverySpendBranchError(guard)
		}
		point, err := wire.NewOutPointFromString(guard.minedRecipientPoint)
		if err != nil || point == nil || point.String() != guard.minedRecipientPoint {
			return nil, recoverySpendBranchError(guard)
		}
		status := guard.spliceEvidence.statuses[point.Hash.String()]
		if status == nil || status.TxID != point.Hash.String() || !status.Confirmed || status.InMempool || status.Confirmations <= 0 ||
			status.BlockHeight != mined.Height || status.BlockHash != mined.Hash {
			return nil, recoverySpendBranchError(guard)
		}
	}
	return nil, nil
}
