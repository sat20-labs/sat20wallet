package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"maps"
	"slices"

	indexer "github.com/sat20-labs/indexer/common"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func rgb11SnapshotHasState(snapshot *RGB11WalletSnapshot) bool {
	return snapshot != nil && (len(snapshot.ProjectionRecords) != 0 ||
		len(snapshot.EngineRecords) != 0)
}

func (p *rgb11Manager) rgb11AccountManagedScopeID() (string, error) {
	if p == nil || p.scopeAccount().WalletID == 0 || p.scopeAccount().Wallet == nil ||
		p.scopeAccount().Wallet.GetSubAccount() != p.scopeAccount().AccountIndex {
		return "", ErrRGB11Inconsistent
	}
	owner := p.accountManagementOwner()
	if owner == nil {
		return "", ErrRGB11Inconsistent
	}
	catalog, err := owner.accountManagedDataCatalog()
	if err != nil {
		return "", err
	}
	fingerprint := walletFingerprint(p.scopeAccount().Wallet)
	for _, scope := range catalog.Scopes {
		if scope.WalletID == p.scopeAccount().WalletID && scope.AccountIndex == p.scopeAccount().AccountIndex &&
			scope.WalletFingerprint == fingerprint {
			return scope.ID(), nil
		}
	}
	return "", ErrRGB11Inconsistent
}

// importRGB11WalletSnapshot restores only module-owned local state. DKVS,
// retention, AUTOPAY and wallet/account catalog lifecycle are owned by account
// management and are deliberately absent from this method.
func (p *rgb11Manager) importRGB11WalletSnapshot(snapshot *RGB11WalletSnapshot) error {
	if p == nil || snapshot == nil {
		return ErrRGB11Inconsistent
	}
	manager, err := p.fixedRGB11NetworkScope()
	if err != nil {
		return err
	}
	return manager.importRGB11WalletSnapshotLocal(snapshot)
}

// importRGB11WalletSnapshotLocal validates the local material before restore.
// Optional naming evidence during restore is fetched without a shared lock.
func (p *rgb11Manager) importRGB11WalletSnapshotLocal(snapshot *RGB11WalletSnapshot) error {
	if p == nil || snapshot == nil ||
		p.engineStore == nil || p.projectionStore == nil {
		return ErrRGB11Inconsistent
	}
	if len(snapshot.ProjectionRecords) != 0 || len(snapshot.EngineRecords) != 0 {
		if err := rgb11wallet.ValidateWalletSnapshot(snapshot); err != nil {
			return err
		}
	}
	return p.restoreRGB11AccountSnapshotLocal(snapshot)
}

// restoreRGB11AccountSnapshot is the ordinary exact-rollback entrypoint.
// It captures the source scope and compares the local baseline at commit.
func (p *rgb11Manager) restoreRGB11AccountSnapshot(snapshot *RGB11WalletSnapshot) error {
	if p == nil || snapshot == nil {
		return ErrRGB11Inconsistent
	}
	manager, err := p.fixedRGB11NetworkScope()
	if err != nil {
		return err
	}
	return manager.restoreRGB11AccountSnapshotLocal(snapshot)
}

// restoreRGB11AccountSnapshotLocal restores an exact previously exported
// snapshot after a later scope in a multi-scope apply failed. It does not
// select or merge lifecycle history. Every restored RGB carrier is protected
// as pending until the next fresh chain reconciliation.
func (p *rgb11Manager) restoreRGB11AccountSnapshotLocal(snapshot *RGB11WalletSnapshot) error {
	return p.restoreRGB11AccountSnapshotIfCurrent(snapshot, nil)
}

func (p *rgb11Manager) restoreRGB11AccountSnapshotIfCurrent(snapshot, expected *RGB11WalletSnapshot) error {
	return p.restoreRGB11AccountSnapshotIfCurrentMode(snapshot, expected, true, nil)
}

func (p *rgb11Manager) restoreRGB11AccountSnapshotIfCurrentMode(snapshot, expected *RGB11WalletSnapshot,
	localMutation bool, swap *rgb11ImportSwap) error {
	if p == nil || snapshot == nil ||
		p.engineStore == nil || p.projectionStore == nil {
		return ErrRGB11Inconsistent
	}
	if len(snapshot.ProjectionRecords) != 0 || len(snapshot.EngineRecords) != 0 {
		if err := rgb11wallet.ValidateWalletSnapshot(snapshot); err != nil {
			return err
		}
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return err
	}
	current := expected
	if swap == nil {
		current, _, err = p.exportRGB11WalletSnapshot(walletID)
		if err != nil {
			return err
		}
		if expected != nil && rgb11SnapshotChanged(expected, current) {
			return errAccountSnapshotChanged
		}
	} else if current == nil || current.WalletID != walletID || current != swap.from.snapshot || snapshot != swap.to.snapshot {
		return ErrRGB11Inconsistent
	}
	tickerInfos, err := p.tickerInfosFromRGB11Snapshot(snapshot)
	if err != nil {
		return err
	}
	for index, info := range tickerInfos {
		var ext rgb11wallet.TickerExt
		if err := json.Unmarshal(info.Content, &ext); err != nil {
			return err
		}
		info, err = p.withRGB11NamingOriginFromRaw(info, rgb11SnapshotObject(snapshot.ProjectionRecords, ext.ContractHash))
		if err != nil {
			return err
		}
		tickerInfos[index] = info
	}
	reasons, err := rgb11SnapshotCarrierLockReasons(snapshot.ProjectionRecords)
	if err != nil {
		return err
	}
	lockPlan, err := p.rgb11SnapshotLockPlan(current, snapshot, reasons)
	if err != nil {
		return err
	}
	status := "ok"
	if swap != nil {
		inconsistent, err := rgb11SnapshotInconsistentOutpoints(snapshot)
		if err != nil {
			return err
		}
		if len(inconsistent) != 0 || len(swap.to.faults) != 0 {
			status = "broken"
		}
	}
	if err := p.importRGB11ReservationSnapshotWithMutation(context.Background(), snapshot, tickerInfos, nil, &lockPlan, nil, current, localMutation, nil, swap); err != nil {
		return err
	}
	p.consistencyStatus = status
	if swap != nil {
		p.publishRGB11ConsistencyStatus()
	}
	return nil
}

func (p *rgb11Manager) importRGB11AccountRecoverySnapshot(snapshot *RGB11WalletSnapshot) error {
	if p == nil || snapshot == nil {
		return ErrRGB11Inconsistent
	}
	return p.importRGB11AccountRecoverySnapshotResolved(snapshot, false)
}

// importSelectedRGB11AccountRecoverySnapshot imports a recovery closure whose
// selection was already authenticated by account-managed state. Remote evidence
// is resolved without a lock and the local baseline is checked at commit.
func (p *rgb11Manager) importSelectedRGB11AccountRecoverySnapshot(snapshot *RGB11WalletSnapshot) error {
	if p == nil || snapshot == nil {
		return ErrRGB11Inconsistent
	}
	return p.importRGB11AccountRecoverySnapshotResolved(snapshot, true)
}

func (p *rgb11Manager) importRGB11AccountRecoverySnapshotResolved(snapshot *RGB11WalletSnapshot,
	selected bool) error {
	_, err := p.importRGB11AccountRecoverySnapshotResult(snapshot, selected)
	return err
}

func (p *rgb11Manager) importRGB11AccountRecoverySnapshotResult(snapshot *RGB11WalletSnapshot,
	selected bool) (*RGB11WalletSnapshot, error) {
	if p == nil || snapshot == nil {
		return nil, ErrRGB11Inconsistent
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return nil, err
	}
	if selected {
		base, err := p.readRGB11SelectedBase(walletID)
		if err != nil {
			return nil, err
		}
		return p.applyRGB11Recovery(base.snapshot, snapshot, true, &rgb11ImportSwap{from: base, to: &rgb11ImportState{}})
	}
	current, _, err := p.exportRGB11WalletSnapshot(walletID)
	if err != nil {
		return nil, err
	}
	return p.applyRGB11Recovery(current, snapshot, true, nil)
}

func (p *rgb11Manager) applyRGB11Recovery(current, snapshot *RGB11WalletSnapshot,
	localMutation bool, swap *rgb11ImportSwap, settlement ...*rgb11AccountSettlement) (*RGB11WalletSnapshot, error) {
	epoch := p.accountManagementOwner().l1CarrierReorgEpoch.Load()
	var merged *RGB11WalletSnapshot
	var faults []rgb11wallet.ProofFault
	var err error
	if swap != nil {
		faults = swap.from.faults
		merged, err = rgb11wallet.MergeSelectedRecoverySnapshot(current, snapshot)
	} else {
		merged, err = rgb11wallet.MergeRecoverySnapshot(current, snapshot)
	}
	if err != nil {
		return nil, err
	}
	var expandedReceipts []string
	if swap != nil {
		local, loadErr := rgb11wallet.ValidationReceiptsFromProjectionSnapshot(current.ProjectionRecords)
		if loadErr != nil {
			return nil, loadErr
		}
		incoming, loadErr := rgb11wallet.ValidationReceiptsFromProjectionSnapshot(merged.ProjectionRecords)
		if loadErr != nil {
			return nil, loadErr
		}
		for hash, receipt := range incoming {
			if previous := local[hash]; previous != nil && len(receipt.Allocations) > len(previous.Allocations) {
				expandedReceipts = append(expandedReceipts, hash)
			}
		}
	}
	ctx := context.WithValue(context.Background(), rgb11RecoveryEpochKey{}, epoch)
	if len(settlement) == 1 && settlement[0] != nil {
		ctx = context.WithValue(ctx, rgb11AccountSettlementKey{}, settlement[0])
	} else {
		ctx = context.WithValue(ctx, rgb11BatchRecheckKey{}, !rgb11SnapshotHasState(current))
	}
	resolved, err := p.resolveRGB11Recovery(ctx, merged, expandedReceipts, faults, nil)
	if err != nil {
		return nil, err
	}
	lockPlan, err := p.rgb11SnapshotLockPlan(current, resolved.snapshot, resolved.lockReasons)
	if err != nil {
		return nil, err
	}
	lockPlan.carrierValues = resolved.carrierValues
	// The account importer may retire an input before the block monitor
	// reaches it. Preserve the exact, already verified Bitcoin spends in the
	// same batch, or a later block cannot find the now-removed carrier lock.
	lockPlan.ConfirmedMarkers = maps.Clone(resolved.confirmedSpends)
	var exact *rgb11AccountSettlement
	if len(settlement) == 1 {
		exact = settlement[0]
	}
	ctx, err = p.pinRGB11RecoverySpends(ctx, current, resolved, &lockPlan, exact)
	if err != nil {
		return nil, err
	}
	inconsistent, err := rgb11SnapshotInconsistentOutpoints(resolved.snapshot)
	if err != nil {
		return nil, err
	}
	// No fallible work after publication: the account provider must retain
	// the exact before/after pair for every scope it actually committed.
	if err := p.importRGB11ReservationSnapshotWithMutation(withRGB11PublicationFrontier(ctx, resolved.publication), resolved.snapshot,
		resolved.tickerInfos, resolved.lockReasons, &lockPlan, resolved.checkEvidence, current, localMutation, nil, swap); err != nil {
		return nil, err
	}
	p.consistencyStatus = "ok"
	if len(inconsistent) != 0 {
		p.consistencyStatus = "broken"
	}
	if swap != nil {
		p.publishRGB11ConsistencyStatus()
	}
	return resolved.snapshot, nil
}

// applyRGB11CandidateSnapshot resolves one fully constructed local candidate
// against a stable Bitcoin view, derives its carrier lock plan, and publishes
// engine records, projection records, ticker metadata, reservation records,
// lock rows, and owner RAM through the existing atomic wallet batch.
// Network resolution is lock-free. Publication compares the local baseline
// inside the existing reservation commit gate before replacing any records.
func (p *rgb11Manager) applyRGB11CandidateSnapshot(ctx context.Context,
	current, candidate *RGB11WalletSnapshot) (*RGB11WalletSnapshot, error) {
	if p == nil || current == nil || candidate == nil {
		return nil, ErrRGB11Inconsistent
	}
	if current.WalletID != candidate.WalletID || current.AccountIndex != candidate.AccountIndex ||
		current.EngineBuildID != candidate.EngineBuildID {
		return nil, ErrRGB11Inconsistent
	}
	var work *rgb11LocalWork
	if refresh, ok := ctx.(rgb11RefreshContext); ok {
		work = refresh.work
	} else {
		work = newRGB11LocalWork(ctx)
	}
	if work != nil {
		if err := work.changes(current.ProjectionRecords, candidate.ProjectionRecords); err != nil {
			return nil, err
		}
	}
	resolved, err := p.resolveRGB11Local(ctx, candidate, work, false)
	if errors.Is(err, errRGB11TipAdvanced) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("resolve RGB11 candidate projection: %w", err)
	}
	return p.publishRGB11CandidateSnapshot(ctx, current, resolved)
}

// publishRGB11CandidateSnapshot retains the same evidence recheck and atomic
// baseline-checked publication for newly resolved and unchanged candidates.
func (p *rgb11Manager) publishRGB11CandidateSnapshot(ctx context.Context,
	current *RGB11WalletSnapshot, resolved *rgb11ResolvedRecoveryProjection) (*RGB11WalletSnapshot, error) {
	var err error
	if err = resolved.checkLocalViews(current); err != nil {
		return nil, err
	}
	// The lock plan and the staged reservation delta must use one preimage.
	// The independent check under the commit gate still detects later writes.
	resolved.reservationGuard, err = p.readRGB11SnapshotGuard(current, resolved.snapshot, true)
	if err != nil {
		return nil, err
	}
	lockPlan, err := rgbLocksFromViews(current, resolved.snapshot, resolved.lockReasons,
		resolved.reservationGuard.previous, resolved.beforeView, resolved.afterView)
	if err != nil {
		return nil, fmt.Errorf("plan RGB11 candidate locks: %w", err)
	}
	resolved.work.limitLocks(&lockPlan)
	lockPlan.carrierValues = resolved.carrierValues
	lockPlan.ConfirmedMarkers = maps.Clone(resolved.confirmedSpends)
	lockPlan.LocalObservation = resolved.localObservation
	if fork, ok := ctx.Value(rgb11ForkCommitKey{}).(*rgb11ForkCommit); ok {
		if err := fork.bindLocks(current, resolved, &lockPlan); err != nil {
			return nil, err
		}
		// Revalidating a consumer at its recorded height is not a new spend.
		if len(fork.spends) != 0 {
			locker := p.Manager.utxoLockerL1
			locker.mutex.RLock()
			maps.DeleteFunc(fork.spends, func(point string, status *rgb11wallet.BitcoinTxStatus) bool {
				return locker.confirmedCarrierSpends[point] == status.BlockHeight
			})
			locker.mutex.RUnlock()
		}
		if fork.cold != nil {
			// A cold handoff can only acknowledge an effect-free observation.
			if rgb11SnapshotChanged(current, resolved.snapshot) || len(fork.spends) != 0 || len(resolved.faults) != 0 {
				return nil, errL1BranchRecoveryInProgress
			}
			if err := resolved.checkEvidence(); err != nil {
				return nil, err
			}
			if err := p.saveRGB11ColdFork(ctx, fork.cold, *fork.frontier, current, fork.before, fork.after); err != nil {
				return nil, err
			}
			p.accountManagementOwner().startReadyRGB11ColdCheck()
			return current, nil
		}
		if !resolved.pinSpliceBranch {
			resolved.forkCommit = fork
		} else if len(fork.spends) != 0 {
			return nil, errL1BranchRecoveryInProgress
		}
	}
	lockPlan.forkCommit = resolved.forkCommit
	ctx, err = p.pinRGB11RecoverySpends(ctx, current, resolved, &lockPlan, nil)
	if err != nil {
		return nil, err
	}
	first := rgb11FirstAnchorFrom(ctx)
	if first != nil {
		if err := first.prepareCheckpoint(current, resolved, &lockPlan); err != nil {
			if !first.pending {
				return nil, err
			}
			// A missing first anchor is not a prerequisite to the ordinary
			// settlement of an already recorded transfer in this candidate.
			ctx = context.WithValue(ctx, rgb11FirstAnchorKey{}, (*rgb11FirstAnchor)(nil))
		} else if !first.pending {
			resolved.localObservation = true
			lockPlan.LocalObservation = true
		}
	}
	// Depth/spend observations are reconstructible from L1 and are checked
	// independently after a remote snapshot is installed. Commit the local
	// proof and Locker projection atomically without touching DKVS backup
	// generation or any persisted account-import intent.
	if err := p.importRGB11ReservationSnapshotWithMutation(withRGB11PublicationFrontier(ctx, resolved.publication), resolved.snapshot,
		resolved.tickerInfos, resolved.lockReasons, &lockPlan, resolved.checkEvidence, current, !resolved.localObservation, resolved, nil); err != nil {
		return nil, fmt.Errorf("publish RGB11 candidate projection: %w", err)
	}
	if resolved.pinSpliceBranch && ctx.Value(rgb11ForkCommitKey{}) != nil {
		return nil, errL1BranchRecoveryInProgress
	}
	inconsistent, err := rgb11SnapshotInconsistentOutpoints(resolved.snapshot)
	if err != nil {
		return nil, err
	}
	p.consistencyStatus = "ok"
	if len(inconsistent) != 0 || len(resolved.faults) != 0 {
		p.consistencyStatus = "broken"
	}

	return resolved.snapshot, nil
}

func (first *rgb11FirstAnchor) prepareCheckpoint(current *RGB11WalletSnapshot,
	resolved *rgb11ResolvedRecoveryProjection, lockPlan *rgb11LockPlan) error {
	point := l1CarrierPoint(first.tip.point)
	if !first.complete || resolved.forkCommit != nil || resolved.checkEvidence == nil ||
		resolved.publication == nil || resolved.publication.point != point ||
		resolved.spendObservation != point || resolved.recoveryEpoch != first.epoch ||
		len(resolved.faults) != 0 || len(lockPlan.UnverifiedSpends) != 0 || len(resolved.carrierValues) == 0 ||
		len(lockPlan.FrozenInputs) != 0 {
		return errRGB11FirstAnchorPending
	}
	for outpoint, reason := range resolved.lockReasons {
		// An unrelated blind invoice can reserve an ordinary BTC output.
		// It is not a conflict with this verified RGB carrier.
		if reason != sdkcommon.UtxoLockRGB || resolved.carrierValues[outpoint] <= 0 ||
			lockPlan.DesiredOwners[outpoint].ReservationID != "" {
			return errRGB11FirstAnchorPending
		}
	}
	inconsistent, err := rgb11SnapshotInconsistentOutpoints(resolved.snapshot)
	if err != nil {
		return err
	}
	if len(inconsistent) != 0 || (!first.pending && !sameRGB11AnchorBusiness(current, resolved.snapshot)) {
		return errRGB11FirstAnchorPending
	}
	// Recheck the observed tip only after the full resolver
	// proved this attempt could publish a first baseline.
	first.checkpoint, err = buildRGB11L1MonitorCheckpoint(first.tip.point, first.tip.hashAt)
	return err
}

func sameRGB11AnchorBusiness(before, after *RGB11WalletSnapshot) bool {
	// Use the same portable recovery closure as the account provider.
	// Local confirmation/cache changes disappear; a newly recovered
	// allocation or changed receipt still changes the closure.
	old, err := rgb11wallet.RecoveryPackageFromSnapshot(before, 0)
	if err != nil {
		return false
	}
	next, err := rgb11wallet.RecoveryPackageFromSnapshot(after, 0)
	if err != nil {
		return false
	}
	return old.Version == next.Version && old.WalletID == next.WalletID &&
		old.AccountIndex == next.AccountIndex && old.EngineBuildID == next.EngineBuildID &&
		sameRGB11SnapshotRecords(old.ProjectionRecords, next.ProjectionRecords) &&
		sameRGB11SnapshotRecords(old.EngineRecords, next.EngineRecords)
}

func rgb11SnapshotObject(records []rgb11wallet.SnapshotRecord, hash string) []byte {
	if hash == "" {
		return nil
	}
	key := "object-" + hash
	for _, record := range records {
		if record.Key == key {
			return append([]byte(nil), record.Value...)
		}
	}
	return nil
}

func rgb11SnapshotCarrierLockReasons(records []rgb11wallet.SnapshotRecord) (map[string]string, error) {
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	reasons := make(map[string]string, len(proofs))
	for _, proof := range proofs {
		if previous := reasons[proof.OutPoint]; previous != "" && previous != sdkcommon.UtxoLockRGBPending {
			return nil, ErrRGB11Inconsistent
		}
		// Keep every known carrier unavailable to ordinary BTC selection until
		// a fresh chain frontier classifies its proof and confirmation depth.
		reasons[proof.OutPoint] = sdkcommon.UtxoLockRGBPending
	}
	return reasons, nil
}

func (p *rgb11Manager) tickerInfosFromRGB11Snapshot(snapshot *RGB11WalletSnapshot) ([]*indexer.TickerInfo, error) {
	if p == nil || snapshot == nil || p.projectionStore == nil {
		return nil, ErrRGB11Inconsistent
	}
	return p.tickerInfosFromRGB11Records(snapshot.ProjectionRecords)
}

func (p *rgb11Manager) tickerInfosFromRGB11Records(records []rgb11wallet.SnapshotRecord) ([]*indexer.TickerInfo, error) {
	refs, err := rgb11wallet.TickerRefsFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	infos := make([]*indexer.TickerInfo, 0, len(refs))
	for _, ref := range refs {
		name := indexer.NewAssetNameFromString(ref.AssetName)
		if name.Protocol != rgb11wallet.Protocol || name.String() != ref.AssetName {
			return nil, ErrRGB11Inconsistent
		}
		if info := p.Manager.getTickerInfo(name); info != nil {
			var ext rgb11wallet.TickerExt
			if json.Unmarshal(info.Content, &ext) != nil || ext.ContractID != ref.ContractID {
				return nil, ErrRGB11Inconsistent
			}
			continue
		}
		raw, receipt, err := rgb11wallet.ContractObjectForTickerRef(records, ref)
		if err != nil {
			return nil, err
		}
		container, err := coreconsignment.Decode(raw)
		if err != nil || container.ContractID != ref.ContractID {
			return nil, ErrRGB11Inconsistent
		}
		info, err := rgb11TickerInfoFromValidatedContract(container, receipt)
		if err != nil || info.AssetName.String() != ref.AssetName {
			return nil, ErrRGB11Inconsistent
		}
		infos = append(infos, info)
	}
	return infos, nil
}

// resolveRGB11Local validates current ownership independently of frozen local
// faults. The complete candidate and every damaged byte survive the work view.
func (p *rgb11Manager) resolveRGB11Local(ctx context.Context, full *RGB11WalletSnapshot, selection *rgb11LocalWork, refresh bool) (*rgb11ResolvedRecoveryProjection, error) {
	var faults []rgb11wallet.ProofFault
	if ctx.Value(rgb11SplicePointKey{}) != nil {
		refresh = false // only the recipient of this exact archived witness
	}
	if selection != nil {
		// Do not clear an unrelated quarantine just because the partial
		// validation did not encounter it. Refresh retries the exact fault.
		for _, fault := range p.rgb11ScopeState().ProofFaults {
			if refresh {
				selection.points[fault.OutPoint] = true
			} else if !selection.points[fault.OutPoint] {
				faults = append(faults, fault)
			}
		}
	}
	for {
		view, err := rgb11wallet.SplitLocalProjection(full.ProjectionRecords, faults...)
		if err != nil {
			return nil, err
		}
		work := *full
		work.ProjectionRecords = view.Records
		if selection != nil {
			if b, _ := ctx.Value(rgb11ForkCommitKey{}).(*rgb11ForkCommit); b != nil && refresh {
				if err := p.selectRGBBranch(ctx, full, view, selection, b); err != nil {
					return nil, err
				}
			}
			if rgb11FirstAnchorFrom(ctx) != nil {
				// The first branch checkpoint must bind all current holdings.
				// Historical spent outputs are not cold-start candidates.
				retired := p.retiredRGB11ProjectionPoints(view, nil)
				for _, proof := range view.Proofs {
					if !retired[proof.OutPoint] && rgb11wallet.ProofCurrent(proof) {
						selection.points[proof.OutPoint] = true
					}
				}
			}
			if err := selection.include(ctx, view, refresh); err != nil {
				return nil, err
			}
		}
		resolved, err := p.resolveRGB11Recovery(ctx, &work, nil, nil, selection)
		if err != nil {
			var fault *rgb11CarrierFault
			if !errors.As(err, &fault) || view.Points[fault.fault.OutPoint] || ctx.Err() != nil ||
				ctx.Value(rgb11ForkCommitKey{}) != nil && !errors.Is(fault.fault.Cause, rgb11wallet.ErrInvalidProof) {
				return nil, err
			}
			// Each pass removes at least one actual owned carrier; a duplicate
			// or an unlocatable failure terminates instead of retrying forever.
			faults = append(faults, fault.fault)
			continue
		}
		resolved.snapshot.ProjectionRecords, err = view.Merge(resolved.snapshot.ProjectionRecords)
		if err != nil {
			return nil, err
		}
		resolved.work = selection
		resolved.faults = view.Faults
		if len(view.Points) == 0 {
			return resolved, nil
		}
		owned := view.Outputs
		locks, err := p.Manager.utxoLockerL1.rgbLockRows(slices.Collect(maps.Keys(view.Points)), "")
		if err != nil {
			return nil, err
		}
		transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(full.ProjectionRecords)
		if err != nil {
			return nil, err
		}
		retired := p.retiredRGB11ProjectionPoints(view, rgb11ReservedInputOutpoints(transfers))
		for point := range view.Points {
			// Freeze an entire operation without claiming foreign recipient
			// outputs as new local carriers. Existing fee/change owners survive.
			if !retired[point] && view.DamagedCarriers[point] == nil && (owned[point] != nil || locks[point] != nil) {
				resolved.lockReasons[point] = sdkcommon.UtxoLockRGBPending
			}
		}
		return resolved, nil
	}
}

// Resolve, plan locks and stage exactly the same pair of validated views.
// Every private commit entry (including splice and issue) comes through here.
func (r *rgb11ResolvedRecoveryProjection) checkLocalViews(before *RGB11WalletSnapshot) error {
	if before == nil || r.snapshot == nil {
		return ErrRGB11Inconsistent
	}
	var err error
	if r.beforeView == nil {
		r.beforeView, err = rgb11wallet.SplitLocalProjection(before.ProjectionRecords, r.faults...)
		if err != nil {
			return err
		}
	}
	if r.afterView == nil {
		r.afterView, err = rgb11wallet.SplitLocalProjection(r.snapshot.ProjectionRecords, r.faults...)
		if err != nil {
			return err
		}
	}
	if !rgb11wallet.SameFrozen(r.beforeView, r.afterView) {
		return rgb11wallet.ErrInvalidProof
	}
	return nil
}

// Bind reversals to the preimage and retirements to the validated candidate.
// Fee, carrier and change ownership are still checked by the Locker under CAS.
func (b *rgb11ForkCommit) bindLocks(current *RGB11WalletSnapshot, next *rgb11ResolvedRecoveryProjection, plan *rgb11LockPlan) error {
	old, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(current.ProjectionRecords)
	if err != nil {
		return err
	}
	b.replayInputs = make(map[string]string)
	b.sendOwners = make(map[string]string)
	b.sendChanges = make(map[string]string)
	for _, row := range old {
		state := &row.State
		if state.Direction != "send" {
			continue
		}
		if state.Status == "settled" {
			for _, point := range state.InputOutPoints {
				b.replayInputs[point] = state.WitnessTxID
			}
		}
		status := next.observedTx[state.WitnessTxID]
		if status == nil || !status.Confirmed || status.Confirmations < max(1, int64(state.MinConfirmations)) {
			continue
		}
		if err := b.checkBlock(status); err != nil {
			return err
		}
		_, replaced := plan.ReplacedOwners[row.ReservationID]
		for _, point := range state.InputOutPoints {
			at := next.clientSpends[point]
			if !at.valid() || at.Height != status.BlockHeight {
				continue
			}
			if next.confirmedSpends[point] == at.Height {
				b.spends[point] = status
			}
			// The owner covers all Bitcoin inputs, including plain fee
			// inputs. Only RGB carriers have confirmed spend markers.
			if replaced && state.Status != "settled" {
				b.sendOwners[point] = row.ReservationID
			}
		}
		for _, point := range rgb11PendingChangeOutpoints(row) {
			b.sendChanges[point] = row.ReservationID
		}
	}
	return nil
}
