package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// commitRGB11Local publishes a locally constructed operation. Its proof data
// was verified at import/creation; saving a journal does not revalidate history.
func (p *rgb11Manager) commitRGB11Local(ctx context.Context, current, next *RGB11WalletSnapshot) error {
	return p.commitRGB11LocalWithSpends(ctx, current, next, nil, false)
}

func (p *rgb11Manager) commitRGB11LocalWithSpends(ctx context.Context, current, next *RGB11WalletSnapshot,
	confirmedSpends map[string]int64, localObservation bool) error {
	return p.commitRGB11LocalChecked(ctx, current, next, confirmedSpends, localObservation, nil, ctx.Err)
}

func (p *rgb11Manager) commitRGB11LocalChecked(ctx context.Context, current, next *RGB11WalletSnapshot,
	confirmedSpends map[string]int64, localObservation bool, forkCommit *rgb11ForkCommit, checkEvidence func() error) error {
	if current.WalletID != next.WalletID || current.AccountIndex != next.AccountIndex ||
		current.EngineBuildID != next.EngineBuildID {
		return ErrRGB11Inconsistent
	}
	view, err := rgb11wallet.SplitLocalProjection(next.ProjectionRecords, p.rgb11ScopeState().ProofFaults...)
	if err != nil {
		return err
	}
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(view.Records)
	if err != nil {
		return err
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(next.ProjectionRecords)
	if err != nil {
		return err
	}
	requirements := rgb11ProofConfirmationRequirements(transfers)
	active := rgb11ReservedInputOutpoints(transfers)
	retired := p.retiredRGB11ProjectionPoints(view, active)
	reasons := make(map[string]string, len(proofs))
	for _, proof := range proofs {
		// A historical proof does not recreate a carrier marker once the
		// block monitor retired it. An active RGB reservation retains its
		// lock, and reorg recovery re-locks a carrier whose output is live.
		if retired[proof.OutPoint] || (proof.Status == "spending" && !active[proof.OutPoint]) {
			continue
		}
		reason := sdkcommon.UtxoLockRGB
		if active[proof.OutPoint] || !rgb11ProofIsAvailable(proof, requirements) {
			reason = sdkcommon.UtxoLockRGBPending
		}
		if reasons[proof.OutPoint] != sdkcommon.UtxoLockRGBPending {
			reasons[proof.OutPoint] = reason
		}
	}
	if len(view.Points) != 0 {
		owned := view.Outputs
		locks := p.utxoLockerL1.GetLockedUtxoList()
		for point := range view.Points {
			// The unfinished witness can contain a recipient's output. A
			// blocked operation must not claim a previously foreign UTXO.
			if !retired[point] && view.DamagedCarriers[point] == nil && (owned[point] != nil || locks[point] != nil) {
				reasons[point] = sdkcommon.UtxoLockRGBPending
			}
		}
	}
	infos, err := p.tickerInfosFromRGB11Records(view.Records)
	if err != nil {
		return err
	}
	_, err = p.publishRGB11CandidateSnapshot(ctx, current, &rgb11ResolvedRecoveryProjection{
		snapshot: next, lockReasons: reasons, confirmedSpends: confirmedSpends, localObservation: localObservation,
		tickerInfos: infos, faults: view.Faults, forkCommit: forkCommit, checkEvidence: checkEvidence,
	})
	return err
}

// A startup check uses one batch for the locally managed inventory. A missing
// map row is an unavailable observation, never evidence of a spend.
type rgb11CarrierObservation = map[string]*rgb11wallet.BitcoinUTXO

type rgb11RecvRef struct {
	point, consignment string
	asset              indexer.AssetName
}

func rgb11ProofRecvRef(proof *rgb11wallet.AllocationProof) rgb11RecvRef {
	return rgb11RecvRef{proof.OutPoint, proof.ConsignmentHash, proof.AssetName}
}

func rgb11ReceiveWitnesses(transfers []*rgb11wallet.TransferState) map[rgb11RecvRef]string {
	witnesses := make(map[rgb11RecvRef]string)
	for _, state := range transfers {
		if state.Direction != "receive" || state.ConsignmentHash == "" {
			continue
		}
		for _, point := range state.OutputOutPoints {
			key := rgb11RecvRef{point, state.ConsignmentHash, state.Asset.Name}
			if id, found := witnesses[key]; found && id != state.WitnessTxID {
				witnesses[key] = "" // contradictory local bindings cannot prove this allocation
				continue
			}
			witnesses[key] = state.WitnessTxID
		}
	}
	return witnesses
}

func (p *rgb11Manager) rgb11CarrierPoints(locks map[string]*LockedUtxo) ([]string, error) {
	proofs, _, err := p.readRGB11ProofView()
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(proofs))
	var points []string
	for _, proof := range proofs {
		if proof == nil || proof.Status == "inconsistent" || proof.Status == "orphaned" || seen[proof.OutPoint] {
			continue
		}
		if proof.Status == "spending" && !isRGB11CarrierLock(locks[proof.OutPoint]) {
			continue // retained history, not a currently tracked carrier
		}
		seen[proof.OutPoint] = true
		points = append(points, proof.OutPoint)
	}
	return points, nil
}

func (p *rgb11Manager) observeRGB11Carriers(points []string) (rgb11CarrierObservation, error) {
	if len(points) == 0 {
		return nil, nil
	}
	batch, ok := p.evidence.(interface {
		GetUTXOs([]string) (map[string]*rgb11wallet.BitcoinUTXO, error)
	})
	if !ok {
		return nil, errRGB11BulkUnsupported
	}
	return batch.GetUTXOs(points)
}

func (p *rgb11Manager) applyRGB11CarrierObservations(ctx context.Context, observed rgb11CarrierObservation, blockHeight int64, issues map[string]error, holdBlind bool) (map[string]struct{}, error) {
	if len(observed) == 0 {
		return nil, nil
	}
	id, err := p.RGB11WalletID()
	if err != nil {
		return nil, err
	}
	current, err := p.readRGB11Local(id)
	if err != nil {
		return nil, err
	}
	view, err := rgb11wallet.SplitLocalProjection(current.ProjectionRecords, p.rgb11ScopeState().ProofFaults...)
	if err != nil {
		return nil, err
	}
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil, err
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil, err
	}
	requirements := rgb11ProofConfirmationRequirements(transfers)
	var receiveWitnesses map[rgb11RecvRef]string
	if holdBlind {
		receiveWitnesses = rgb11ReceiveWitnesses(transfers)
	}
	settledInputs := make(map[string]bool)
	for _, transfer := range transfers {
		if transfer.Direction == "send" && transfer.Status == "settled" {
			for _, point := range transfer.InputOutPoints {
				settledInputs[point] = true
			}
		}
	}
	outputs := view.Outputs
	matchedSpent := make(map[string]struct{})
	var updates []rgb11wallet.SnapshotProofUpdate
	for _, proof := range proofs {
		if proof == nil || proof.Status == "orphaned" ||
			(blockHeight <= 0 && (settledInputs[proof.OutPoint] || proof.Status == "inconsistent")) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		utxo, found := observed[proof.OutPoint]
		if !found {
			continue
		}

		if proof.Status == "inconsistent" {
			// A canonical block can retire this exact Bitcoin input even
			// though RGB never proved the consumer's asset assignment.
			if blockHeight > 0 && utxo == nil {
				matchedSpent[proof.OutPoint] = struct{}{}
			}
			continue
		}
		required := max(int64(1), requirements[proof.OutPoint])
		status, confirmations := proof.Status, proof.Confirmations
		if utxo == nil {
			if blockHeight <= 0 {
				// The startup endpoint includes mempool spends. Treat absence
				// as needing validation, never as a confirmed consumption.
				if status == "valid" || status == "settled" {
					status, confirmations = "valid", 0
				}
			} else {
				status, confirmations = "spending", 0
				matchedSpent[proof.OutPoint] = struct{}{}
			}
		} else {
			output := outputs[proof.OutPoint]
			if output == nil || utxo.OutPoint != proof.OutPoint || utxo.Value != output.OutValue.Value ||
				!bytes.Equal(utxo.PkScript, output.OutValue.PkScript) {
				mismatch := fmt.Errorf("Bitcoin output does not match the saved RGB carrier")
				if blockHeight > 0 || issues == nil {
					return nil, fmt.Errorf("%w: %v", ErrRGB11Inconsistent, mismatch)
				}
				// The response is attributable to this exact outpoint. Keep
				// the signer blocked without corrupting or deleting the proof.
				issues[proof.OutPoint] = mismatch
				if status != "spending" {
					status, confirmations = "valid", 0
				}
			}
			// A carrier can predate a blind assignment. Only full resolution may
			// raise its confirmation depth; this check can only invalidate it.
			// A stale startup positive must not resurrect a carrier retired by a
			// newer block. Full reconciliation with stable chain evidence owns that.
			assignment, linked := receiveWitnesses[rgb11ProofRecvRef(proof)]
			blind := linked && assignment != allocationOutpointTxID(proof.OutPoint)
			if status != "spending" && (utxo.Confirmations < required || holdBlind && blind) {
				status, confirmations = "valid", 0
			}
		}
		// Normal block growth preserves the saved assignment depth and creates
		// no additional snapshot or backup.
		if status != proof.Status || confirmations != proof.Confirmations {
			updates = append(updates, rgb11wallet.SnapshotProofUpdate{OutPoint: proof.OutPoint,
				AssetName: proof.AssetName, Status: status, Confirmations: confirmations})
		}
	}
	var confirmedSpends map[string]int64
	if len(matchedSpent) != 0 {
		confirmedSpends = make(map[string]int64, len(matchedSpent))
		for point := range matchedSpent {
			confirmedSpends[point] = blockHeight
		}
	}
	if len(updates) == 0 && len(confirmedSpends) == 0 {
		return nil, nil
	}
	next := *current
	if len(updates) != 0 {
		records, err := rgb11wallet.UpdateProjectionSnapshotProofs(view.Records, updates)
		if err != nil {
			return nil, err
		}
		next.ProjectionRecords, err = view.Merge(records)
		if err != nil {
			return nil, err
		}
	}
	if err := p.commitRGB11LocalWithSpends(ctx, current, &next, confirmedSpends, true); err != nil {
		return nil, err
	}
	return matchedSpent, nil
}

// applyRGB11BlockCarriers receives only the outpoints matched by UtxoLocker.
func (p *Manager) applyRGB11BlockCarriers(ctx context.Context, points map[string]struct{}, blockHeight int64) error {
	observed := make(rgb11CarrierObservation, len(points))
	for point := range points {
		observed[point] = nil
	}
	var reconciled map[string]struct{}
	for _, account := range p.localRGB11Accounts() {
		view, err := p.localL1AssetView(account.Address)
		if err != nil {
			return err
		}
		if view == nil {
			continue
		}
		hasMatch := false
		for point := range points {
			if _, known := view.points[point]; known {
				hasMatch = true
				break
			}
		}
		if !hasMatch {
			continue
		}
		scoped, err := p.newScopedRGB11Manager(account)
		if err != nil {
			return err
		}
		matched, err := scoped.applyLocalRGB11CarrierCheck(ctx, observed, blockHeight, nil, false)
		if err != nil {
			return err
		}
		if len(matched) != 0 && reconciled == nil {
			reconciled = make(map[string]struct{})
		}
		for point := range matched {
			reconciled[point] = struct{}{}
		}
	}
	if len(reconciled) != 0 {

		p.notifyAccountData()
	}
	return nil
}

// Repair the locally managed carriers before publishing wallet readiness.
func (p *Manager) restoreLocalRGB11CarrierLocks(accounts []localRGB11Account) error {
	if p.utxoLockerL1 == nil {
		return nil // local-only diagnostic authentication
	}
	for _, account := range accounts {
		scoped, err := p.newScopedRGB11Manager(account)
		if err != nil {
			return err
		}
		if err := scoped.reconcileRGB11Reservations(); err != nil {
			return err
		}
		view, err := scoped.localL1AssetView()
		if err != nil {
			return err
		}
		if err := p.utxoLockerL1.restoreRGB11CarrierMarkers(view); err != nil {
			return err
		}
	}
	return nil
}

// New RGB signatures and retransmission must not cross a known fork until
// this wallet's exact chain observation has recovered. A blind receive can
// lose its RGB witness even if its older Bitcoin carrier remains unspent.
func (p *rgb11Manager) requireRGB11CurrentL1Branch() error {
	owner := p.accountManagementOwner()
	if owner == nil {
		return ErrRGB11OperationScopeChanged
	}
	if owner.IsServerMode() {
		return owner.requireCoreL1Branch()
	}
	state := p.rgb11ScopeState()
	if rgb11ColdCarrierScopeUnverified(state.ColdCarrierCheck) ||
		state.ReconciliationState == "reorging" || state.ReconciliationState == "error" {
		return errL1BranchRecoveryInProgress
	}
	return nil
}

// An authoritative local carrier observation may tighten protection, but
// cannot authorize an external operation or claim that DKVS data is restored.
// Serialize only the local apply against actual import/deletion.
func (p *rgb11Manager) applyLocalRGB11CarrierCheck(ctx context.Context, observed rgb11CarrierObservation, height int64, issues map[string]error, holdBlind bool) (map[string]struct{}, error) {
	owner := p.accountManagementOwner()
	if !owner.rgbManagedExecutionMu.TryRLock() {
		return nil, ErrAccountManagedDataImportIncomplete
	}
	defer owner.rgbManagedExecutionMu.RUnlock()
	if err := p.checkRGB11LocalCatalogIdentity(); err != nil {
		return nil, err
	}
	return p.applyRGB11CarrierObservations(ctx, observed, height, issues, holdBlind)
}

// Cold start checks the union of all locally managed accounts on this L1
// network. Each scope then applies only its own rows from that observation.
func (p *Manager) startRGB11ColdCheck(accounts []localRGB11Account) {
	p.startRGB11CarrierCheck(accounts, false)
}

// Only explicitly requested RGB reconciliation can retry a previously failed
// cold observation. Rendering balances, unlock/lock and healthy scopes do not
// start network reads. A disconnected backend gets bounded retries.
func (p *Manager) retryRGB11ColdCheck() {
	if p == nil || p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return
	}
	r := p.rgbManager.scopeStates
	if !r.allowColdRetry() {
		return
	}
	p.startRGB11CarrierCheck(p.localRGB11Accounts(), true)
}

func (p *Manager) startRGB11CarrierCheck(accounts []localRGB11Account, onlyFailed bool) {
	if p.rgbManager == nil || p.rgbManager.scopeStates == nil || len(accounts) == 0 {
		return
	}
	r := p.rgbManager.scopeStates
	if onlyFailed {
		accounts = slices.DeleteFunc(accounts, func(account localRGB11Account) bool {
			status := r.load(rgb11StorageScope(account.WalletID, account.AccountIndex)).ColdCarrierCheck
			return status != "error" && status != "partial"
		})
		if len(accounts) == 0 {
			return
		}
	}
	const job = "cold-carriers"
	worker, started := r.startReconciliation(job)
	if !started {
		return
	}
	client := !p.IsServerMode()
	if client {
		p.l1CarrierFrontierMu.Lock()
	}
	for _, account := range accounts {
		key := rgb11StorageScope(account.WalletID, account.AccountIndex)
		if r.load(key).ColdCarrierCheck != "partial" {
			r.setColdCarrierCheck(key, "syncing")
		}
	}
	if client {
		p.l1CarrierFrontierMu.Unlock()
	}
	stop := worker.stop
	go func() {
		defer r.finishReconciliation(job, worker)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer func() {
			// Any selected account left syncing when this single worker
			// finishes did not pass the check. Keep it protected and retry
			// after resume, never turn cancellation into a healthy result.
			for _, account := range accounts {
				key := rgb11StorageScope(account.WalletID, account.AccountIndex)
				if r.load(key).ColdCarrierCheck == "syncing" {
					r.setColdCarrierCheck(key, "error")
				}
			}
		}()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		type carrierScope struct {
			manager *rgb11Manager
			points  []string
			before  *rgb11L1MonitorCheckpoint
		}
		scopes := make([]carrierScope, 0, len(accounts))
		points := make(map[string]struct{})
		var locks map[string]*LockedUtxo
		if p.utxoLockerL1 != nil {
			locks = p.utxoLockerL1.GetLockedUtxoList()
		}
		for _, account := range accounts {
			scoped, err := p.newScopedRGB11Manager(account)
			if err == nil {
				var carriers []string
				carriers, err = scoped.rgb11CarrierPoints(locks)
				if err == nil {
					task := carrierScope{manager: scoped, points: carriers}
					if len(carriers) != 0 && client {
						p.l1CarrierFrontierMu.Lock()
						task.before, err = scoped.loadRGB11L1MonitorCheckpoint()
						p.l1CarrierFrontierMu.Unlock()
						if errors.Is(err, indexer.ErrKeyNotFound) {
							err = nil
						}
					}
					if err == nil {
						scopes = append(scopes, task)
						for _, point := range carriers {
							points[point] = struct{}{}
						}
					}
				}
			}
			if err != nil {
				r.setColdCarrierCheck(rgb11StorageScope(account.WalletID, account.AccountIndex), "error")
				Log.Warningf("load RGB startup scope %d/%d: %v", account.WalletID, account.AccountIndex, err)
			}
		}
		outpoints := slices.Sorted(maps.Keys(points))
		var observed rgb11CarrierObservation
		var batchErr error
		var tip *bitcoinMonitorTip
		if len(outpoints) != 0 && ctx.Err() == nil {
			// Use one source for the entire cold observation. Explicit
			// refresh can retry an unavailable result.
			tip, batchErr = p.prepareL1CarrierColdFrontier(ctx)
			if batchErr == nil {
				var observe func([]string) (rgb11CarrierObservation, error)
				observe, batchErr = p.l1ColdObserver(ctx, tip)
				if batchErr == nil {
					observed, batchErr = observe(outpoints)
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		unavailable, batchErr := classifyRGB11ColdRows(outpoints, observed, batchErr)
		if batchErr != nil {
			Log.Warningf("batch check local RGB carriers failed: %v", batchErr)
		}
		var hashAt func(int64) (string, error)
		if tip != nil && !p.IsServerMode() {
			hashAt = shareRGB11HistoricalHashes(tip.point.Height, tip.hashAt)
		}
		for _, task := range scopes {
			if ctx.Err() != nil {
				return
			}
			scope := task.manager
			key := scope.rgb11ScopeKey()
			if len(task.points) == 0 {
				r.setColdCarrierCheck(key, "")
				scope.scheduleRGB11ChainReconciliation()
				continue
			}
			if batchErr != nil {
				if r.load(key).ColdCarrierCheck != "partial" {
					r.setColdCarrierCheck(key, "error")
				}
				continue // previously verified siblings are still trusted
			}
			holdBlind := !p.IsServerMode()
			if hashAt != nil {
				var err error
				holdBlind, err = scope.checkRGB11ColdBranch(task.before, tip.point, hashAt)
				if errors.Is(err, errL1BranchRecoveryInProgress) {
					holdBlind = false // the latched fork checks the exact assignment
				} else if err != nil {
					r.setColdCarrierCheck(key, "error")
					Log.Warningf("RGB startup branch observation for %s: %v", key, err)
					continue
				}
			}
			status, err := scope.applyRGB11ColdRows(ctx, task.points, observed, unavailable, holdBlind)
			if err != nil {
				r.setColdCarrierCheck(key, "error")
				Log.Warningf("RGB startup observation could not update scope %s: %v", key, err)
				continue
			}
			r.setColdCarrierCheck(key, status)
			if !holdBlind {
				scope.scheduleRGB11ChainReconciliation()
			}
		}
		p.notifyAccountData()
	}()
}

func (p *rgb11Manager) checkRGB11ColdBranch(previous *rgb11L1MonitorCheckpoint, tip RGB11L1ChainPoint,
	hashAt func(int64) (string, error)) (bool, error) {
	if previous == nil {
		return true, nil // no checkpoint covers an already saved blind assignment
	}
	if tip.Height < previous.Tip.Height {
		return true, fmt.Errorf("Bitcoin source is behind the locally observed RGB tip")
	}
	hash := tip.Hash
	if tip.Height > previous.Tip.Height {
		var err error
		hash, err = hashAt(previous.Tip.Height)
		if err != nil || hash == "" {
			return true, fmt.Errorf("Bitcoin source could not confirm the locally observed RGB tip")
		}
	}
	if hash != previous.Tip.Hash {
		p.markRGB11ClientFork()
		return true, errL1BranchRecoveryInProgress
	}
	// An extension proves the saved tip is still present. The checkpoint
	// does not say whether a blind assignment was confirmed just after it.
	return tip.Height != previous.Tip.Height, nil
}

// Missing, unknown or duplicate keys are structural failures; only a
// successful response with an explicit per-row status may be partly applied.
func classifyRGB11ColdRows(points []string, observed rgb11CarrierObservation, batchErr error) (map[string]error, error) {
	var rows *rgb11UnavailableUTXORows
	if batchErr != nil && (!errors.As(batchErr, &rows) || len(observed) == 0) {
		return nil, batchErr
	}
	var unavailable map[string]error
	if rows != nil {
		unavailable = rows.points
	}
	if len(observed)+len(unavailable) != len(points) {
		return nil, fmt.Errorf("incomplete RGB carrier observation")
	}
	for _, point := range points {
		_, seen := observed[point]
		if seen == (unavailable[point] != nil) {
			return nil, fmt.Errorf("invalid row for RGB carrier %s", point)
		}
	}
	return unavailable, nil
}

func (p *rgb11Manager) applyRGB11ColdRows(ctx context.Context, points []string, observed rgb11CarrierObservation, unavailable map[string]error, holdBlind ...bool) (string, error) {
	scoped := make(rgb11CarrierObservation, len(points))
	issues := make(map[string]error)
	for _, point := range points {
		if failure := unavailable[point]; failure != nil {
			issues[point] = failure
		}
		// An unavailable row reduces this point to not yet verified (never
		// a confirmed spend); positive siblings still commit.
		scoped[point] = observed[point]
	}
	if _, err := p.applyLocalRGB11CarrierCheck(ctx, scoped, 0, issues, len(holdBlind) != 0 && holdBlind[0]); err != nil {
		return "", err
	}
	for point, issue := range issues {
		Log.Warningf("RGB carrier %s remains locked pending Bitcoin verification: %v", point, issue)
	}
	if len(issues) != 0 {
		return "partial", nil
	}
	return "", nil
}
