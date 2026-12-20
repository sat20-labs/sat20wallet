package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"sort"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	corewallet "github.com/sat20-labs/rgb11/wallet"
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
	proofs := view.Proofs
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
		locks, err := p.Manager.utxoLockerL1.rgbLockRows(slices.Collect(maps.Keys(view.Points)), "")
		if err != nil {
			return err
		}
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
	var work *rgb11LocalWork
	if current.IsWindow() {
		work = newRGB11LocalWork(ctx)
		if work != nil {
			if err := work.changes(current.ProjectionRecords, next.ProjectionRecords); err != nil {
				return err
			}
			for pt := range confirmedSpends {
				work.points[pt] = true
			}
			if err := work.include(ctx, view, false); err != nil {
				return err
			}
		}
	}
	// A reserved change starts with no BTC value. Settle its lock with the
	// same confirmed output already checked on the replacement branch.
	var carrierValues map[string]int64
	if facts := rgb11TrackedCandidateFacts(ctx); forkCommit != nil && facts != nil {
		carrierValues = make(map[string]int64, len(forkCommit.sendChanges))
		for point := range forkCommit.sendChanges {
			coin := facts.utxos[point]
			if rgb11SnapshotOutputMatchesUTXO(view.Outputs[point], coin) && coin.Confirmations > 0 {
				carrierValues[point] = coin.Value
			}
		}
	}
	_, err = p.publishRGB11CandidateSnapshot(ctx, current, &rgb11ResolvedRecoveryProjection{work: work,
		snapshot: next, afterView: view, lockReasons: reasons, confirmedSpends: confirmedSpends, localObservation: localObservation,
		tickerInfos: infos, faults: view.Faults, forkCommit: forkCommit, carrierValues: carrierValues, checkEvidence: checkEvidence,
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
	view, err := p.localL1AssetView()
	if err != nil {
		return nil, err
	}
	var points []string
	for point := range view.points {
		_, held := view.carriers[point]
		protected := isRGB11CarrierLock(locks[point])
		if !held && !protected {
			continue
		}
		for _, proof := range view.index.Allocations(point) {
			if held && rgb11wallet.ProofCurrent(proof) || proof.Status == "spending" && protected {
				points = append(points, point)
				break
			}
		}
	}
	sort.Strings(points)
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
	current, err := p.readRGBWindow(id, rgbSelection{points: slices.Collect(maps.Keys(observed))})
	if err != nil {
		return nil, err
	}
	view, err := rgb11wallet.SplitLocalProjection(current.ProjectionRecords, p.rgb11ScopeState().ProofFaults...)
	if err != nil {
		return nil, err
	}
	proofs := view.Proofs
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
func (p *Manager) applyRGB11BlockCarriers(ctx context.Context, points map[string]string, block l1CarrierPoint) error {
	if len(points) == 0 || p.rgbManager == nil {
		return nil
	}
	scopes := p.assetScopes()
	r := p.rgbManager.scopeStates
	// The block consumer owns cold materialization. Finish any pending scope
	// before using absence from the reverse directory as evidence.
	for key, scope := range scopes {
		r.mu.RLock()
		ready := r.assetViews[key] != nil
		r.mu.RUnlock()
		if !ready {
			if _, err := p.localL1AssetView(scope.address); err != nil {
				return err
			}
		}
	}
	selected := make(map[string]rgb11CarrierObservation)
	r.mu.RLock()
	for key := range scopes {
		if r.assetViews[key] == nil {
			r.mu.RUnlock()
			return errL1ViewUnpublished
		}
	}
	for point := range points {
		for key := range r.byPoint[point] {
			if _, ok := scopes[key]; ok {
				if selected[key] == nil {
					selected[key] = make(rgb11CarrierObservation)
				}
				selected[key][point] = nil
			}
		}
	}
	r.mu.RUnlock()
	changed := false
	for _, key := range slices.Sorted(maps.Keys(selected)) {
		account, ok := p.materializeLocalRGB11Scope(scopes[key])
		if !ok {
			return ErrRGB11OperationScopeChanged
		}
		scoped, err := p.newScopedRGB11Manager(account)
		if err != nil {
			return err
		}
		blockCtx := context.WithValue(ctx, rgbSpendBlockKey{}, &rgbSpendBlock{block, points})
		matched, err := scoped.applyLocalRGB11CarrierCheck(blockCtx, selected[key], block.Height, nil, false)
		if err != nil {
			return err
		}
		changed = changed || len(matched) != 0
	}
	if changed {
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

// Arm before exposing the unlocked wallet or starting the resumed monitor.
func (p *Manager) armRGB11ColdStartup(accounts []localRGB11Account) {
	if p.IsServerMode() || p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return
	}
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	for _, account := range accounts {
		p.rgbManager.scopeStates.startColdStartup(rgb11StorageScope(account.WalletID, account.AccountIndex))
	}
}

func (p *Manager) driveRGB11ColdStartup() {
	if p.IsServerMode() || p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return
	}
	p.finishLocalRGB11ColdStartup(false)
	p.startReadyRGB11ColdCheck()
}

// A verified local-only wallet has already rebuilt its carrier protection at
// unlock. End only the account wait, without recording a Bitcoin observation.
func (p *Manager) finishLocalRGB11ColdStartup(afterDiscovery bool) {
	if p.IsServerMode() || p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return
	}
	r := p.rgbManager.scopeStates
	if !r.hasColdStartup(rgb11ColdAwaitAccount) {
		return
	}
	if changed := func() bool {
		p.mutex.RLock()
		defer p.mutex.RUnlock()
		profile := p.accountProfile
		if p.wallet == nil || p.accountDBFailure() != nil ||
			profile != nil && (profile.RecoveryConfigured || profile.Activation != nil) {
			return false
		}
		root, rootErr := p.accountDiscoveryRootLocked()
		if afterDiscovery {
			// A missing linked package can return the same error as a missing
			// root. Require this session's inactive observation of the root.
			check := p.rootCheck
			if rootErr != nil || p.dkvs == nil || check.active || check.generation != p.accountGeneration {
				return false
			}
			client, clientErr := p.dkvs.primaryClient()
			key, keyErr := accountRootWrapperKey(root)
			if clientErr != nil || keyErr != nil || !check.matches(client, key) {
				return false
			}
		}
		service, _ := p.accountServiceStateForRootLocked(root, rootErr)
		if !p.accountLocalOnlyLocked(service) || afterDiscovery && service != "inactive" {
			return false
		}
		changed := false
		for _, account := range rgb11AccountsForWallets(p.walletInfoMap, nil) {
			key := rgb11StorageScope(account.WalletID, account.AccountIndex)
			changed = r.moveColdStartup(key, rgb11ColdAwaitAccount, 0) || changed
		}
		return changed
	}(); changed {
		p.queueLocalL1AssetUpdate()
	}
}

func (p *Manager) startReadyRGB11ColdCheck() {
	if rgb11BrowserOffline() || !p.rgbManager.scopeStates.hasColdStartup(rgb11ColdReady) {
		return
	}
	p.startRGB11CarrierCheck(p.localRGB11Accounts(), false, true)
}

// Check the union of this batch's carriers on one L1 source. Each scope
// applies only its own rows from that observation.
func (p *Manager) startRGB11ColdCheck(accounts []localRGB11Account) {
	p.startRGB11CarrierCheck(accounts, false, false)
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
	p.startRGB11CarrierCheck(p.localRGB11Accounts(), true, false)
}

func (p *Manager) startRGB11CarrierCheck(accounts []localRGB11Account, onlyFailed, startup bool) {
	if p.rgbManager == nil || p.rgbManager.scopeStates == nil || len(accounts) == 0 {
		return
	}
	r := p.rgbManager.scopeStates
	var expected map[string]*rgb11ColdAuth
	if onlyFailed {
		expected = make(map[string]*rgb11ColdAuth)
	}
	if onlyFailed || startup {
		accounts = slices.DeleteFunc(accounts, func(account localRGB11Account) bool {
			key := rgb11StorageScope(account.WalletID, account.AccountIndex)
			state := r.load(key)
			if startup {
				return state.coldStartup != rgb11ColdReady
			}
			if state.coldStartup != 0 || (state.ColdCarrierCheck != "error" && state.ColdCarrierCheck != "partial" && state.coldRetry == nil) {
				return true
			}
			if state.coldAligned != nil {
				expected[key] = state.coldAligned
			}
			return false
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
	auths := make(map[string]*rgb11ColdAuth)
	accounts = slices.DeleteFunc(accounts, func(account localRGB11Account) bool {
		key := rgb11StorageScope(account.WalletID, account.AccountIndex)
		started, auth := r.beginColdCheck(key, startup, expected[key])
		if auth != nil {
			auths[key] = auth
		}
		return !started
	})
	if client {
		p.l1CarrierFrontierMu.Unlock()
	}
	stop := worker.stop
	go func() {
		var retryOnTick bool
		defer func() {
			r.finishReconciliation(job, worker)
			if client && !retryOnTick {
				// A notice during the batch leaves that scope queued. Check
				// again after releasing the job so a concurrent start can win.
				p.startReadyRGB11ColdCheck()
			}
		}()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer func() {
			// Any selected account left syncing when this single worker
			// finishes did not pass the check. Keep it protected and retry
			// after resume, never turn cancellation into a healthy result.
			for _, account := range accounts {
				key := rgb11StorageScope(account.WalletID, account.AccountIndex)
				if auth := auths[key]; auth != nil {
					r.doneColdAligned(key, auth, false, false)
				} else {
					r.abortColdCheck(key)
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
		waitForSync := false
		if startup && runtime.GOOS != "js" {
			p.actionMonitorLock.Lock()
			waitForSync = !p.actionMonitorRunning
			p.actionMonitorLock.Unlock()
		}
		if waitForSync {
			// Native callers without an L1 tick need the original batch to
			// survive the same pass's remaining imports.
			p.accountSyncMu.Lock()
			done := p.accountSyncDone
			p.accountSyncMu.Unlock()
			if done != nil {
				select {
				case <-done:
				case <-ctx.Done():
					return
				}
			}
			if ctx.Err() != nil {
				return
			}
		}
		type carrierScope struct {
			manager *rgb11Manager
			points  []string
			before  *rgb11L1MonitorCheckpoint
			auth    *rgb11ColdAuth
			aligned *rgb11AlignedEvidence
			branch  []RGB11L1ChainPoint
			busy    bool
		}
		scopes := make([]carrierScope, 0, len(accounts))
		points := make(map[string]struct{})
		var locks map[string]*LockedUtxo
		if p.utxoLockerL1 != nil {
			locks = p.utxoLockerL1.GetLockedUtxoList()
		}
		for _, account := range accounts {
			scoped, err := p.newScopedRGB11Manager(account)
			if err == nil && startup {
				err = scoped.checkRGB11LocalCatalogIdentity()
			}
			key := rgb11StorageScope(account.WalletID, account.AccountIndex)
			if auth := auths[key]; auth != nil {
				if err == nil {
					aligned, err := scoped.readAlignedCarriers(auth, locks)
					if err == nil || errors.Is(err, errColdFrontierBusy) {
						scopes = append(scopes, carrierScope{manager: scoped, auth: auth, aligned: aligned,
							busy: errors.Is(err, errColdFrontierBusy)})
					} else {
						Log.Warningf("RGB startup could not inspect aligned scope %s: %v", key, err)
					}
				}
				continue
			}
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
		if (len(points) != 0 || len(auths) != 0) && ctx.Err() == nil {
			// Use one source for the entire cold observation. Explicit
			// refresh can retry an unavailable result.
			tip, batchErr = p.prepareL1CarrierColdFrontier(ctx)
			if batchErr == nil {
				var observe func([]string) (rgb11CarrierObservation, error)
				observe, batchErr = p.l1ColdObserver(ctx, tip)
				if batchErr == nil {
					if tip != nil {
						hashAt := shareRGB11HistoricalHashes(tip.point.Height, tip.hashAt)
						for i := range scopes {
							task := &scopes[i]
							if task.aligned == nil || task.busy {
								continue
							}
							_, err := compareRGB11ColdBranch(task.aligned.checkpoint, tip.point, hashAt)
							if err != nil { // only the original monitor may latch an actual fork
								task.aligned = nil
								continue
							}
							for point := range task.aligned.inputs {
								points[point] = struct{}{}
							}
						}
					}
					outpoints = slices.Sorted(maps.Keys(points))
					if len(outpoints) != 0 {
						observed, batchErr = observe(outpoints)
					}
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		unavailable, batchErr := classifyRGB11ColdRows(outpoints, observed, batchErr)
		var branch map[int64]string
		if tip != nil && len(auths) != 0 && batchErr == nil {
			var used []RGB11L1ChainPoint
			for i := range scopes {
				task := &scopes[i]
				if task.aligned == nil || task.busy {
					continue
				}
				if checkpoint := task.aligned.checkpoint; checkpoint != nil {
					task.branch = []RGB11L1ChainPoint{checkpoint.Tip}
					used = append(used, checkpoint.Tip)
				}
			}
			// Recheck the exact heights before short local CAS. A source can
			// return to the expected tip after serving a different history.
			branch, _ = readRGB11ColdBranch(ctx, tip, used)
		}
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
			if task.auth != nil {
				if task.busy && branch != nil {
					r.deferColdAligned(key, task.auth, rgb11ColdRetry{tip: tip.point, frontier: task.aligned.frontier, active: true})
				} else if task.aligned != nil && branch != nil && rgb11ColdBranchMatches(branch, task.branch) {
					scope.completeAlignedCarriers(ctx, task.auth, task.aligned, observed, tip.point)
				}
				continue
			}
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
			if startup && errors.Is(err, ErrAccountManagedDataImportIncomplete) && r.moveColdStartup(key, 0, rgb11ColdReady) {
				retryOnTick = true
				continue
			}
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

func rgb11ChainPending(state *rgb11wallet.TransferState) bool {
	return rgb11ChainPendingSend(state) || state.Direction == "receive" &&
		(state.Status == "awaiting_broadcast" || state.Status == "pending")
}

// Chain-owned phases still belong to the regular monitor, not an unpublished
// input proof. The rule does not depend on the invoice or delivery transport.
func rgb11ChainPendingSend(state *rgb11wallet.TransferState) bool {
	return state.Direction == "send" && (state.Status == rgb11StatusBroadcastAttempted ||
		state.Status == "broadcast" || state.Status == "pending")
}

var errColdFrontierBusy = errors.New("RGB cold check is waiting for the active chain publication")

type rgb11ColdAuth struct {
	notice accountSyncNotice
}

type rgb11ColdInput struct {
	prev    *wire.TxOut
	depth   int64
	carrier bool
}

type rgb11ColdSend struct {
	first    *rgb11wallet.PendingTransfer
	tx       *wire.MsgTx
	bindings []rgb11BoundSpendInput
}

type rgb11AlignedEvidence struct {
	snapshot     *RGB11WalletSnapshot
	frontier     l1PublicationView
	checkpoint   *rgb11L1MonitorCheckpoint
	inputs       map[string]rgb11ColdInput
	sends        map[string]rgb11ColdSend // exact witness ID
	changes      map[string]string        // future RGB change to original reservation ID
	chainPending bool
	pendingCoins map[string]rgb11ColdCoin
	retired      map[string]bool
}

func (p *rgb11Manager) coldAlignedCurrent(auth accountSyncNotice) bool {
	owner := p.accountManagementOwner()
	return auth.outcome == accountSyncAligned && owner.cfg != nil && owner.rgbManager != nil &&
		owner.rgbManager.scopeStates == p.scopeStates && owner.accountNoticeCurrentLocked(auth) &&
		p.checkRGB11CatalogIDLocked(owner) == nil &&
		accountWalletHasScope(owner.walletInfoMap[p.scopeAccount().WalletID], owner.cfg.Chain, auth.scope)
}

func (p *rgb11Manager) readAlignedCarriers(auth *rgb11ColdAuth, locks map[string]*LockedUtxo) (*rgb11AlignedEvidence, error) {
	owner := p.accountManagementOwner()
	if p.Manager.utxoLockerL1 == nil {
		return nil, errRGB11StaleLocal
	}
	id, err := p.RGB11WalletID()
	if err != nil {
		return nil, err
	}
	release := p.beginRGB11ReservationRead()
	defer release()
	owner.mutex.RLock()
	defer owner.mutex.RUnlock()
	if !p.coldAlignedCurrent(auth.notice) {
		p.scopeStates.resetColdAligned(p.rgb11ScopeKey(), auth)
		return nil, ErrRGB11OperationScopeChanged
	}
	if !owner.coldSignedAligned(auth.notice) {
		return nil, errRGB11StaleLocal
	}
	snapshot, err := p.readRGB11LocalLocked(id)
	if err != nil {
		return nil, err
	}
	owner.l1CarrierFrontierMu.Lock()
	frontier, err := owner.l1PublicationViewLocked()
	busy := owner.l1CarrierApplyActive != 0
	unstable := frontier.core || frontier.pending.valid() || owner.l1CarrierRewinds != 0
	checkpoint, cpErr := p.loadRGB11L1MonitorCheckpoint()
	owner.l1CarrierFrontierMu.Unlock()
	if err != nil || unstable || cpErr != nil && !errors.Is(cpErr, indexer.ErrKeyNotFound) {
		return nil, errRGB11StaleLocal
	}
	if busy {
		return &rgb11AlignedEvidence{frontier: frontier}, errColdFrontierBusy
	}
	e := &rgb11AlignedEvidence{snapshot: snapshot, frontier: frontier, checkpoint: checkpoint,
		inputs: make(map[string]rgb11ColdInput), sends: make(map[string]rgb11ColdSend),
		changes: make(map[string]string), pendingCoins: make(map[string]rgb11ColdCoin), retired: make(map[string]bool)}
	view, err := rgb11wallet.SplitLocalProjection(snapshot.ProjectionRecords)
	if err != nil || len(view.Faults) != 0 {
		return nil, errRGB11StaleLocal
	}
	proofs := view.Proofs
	states, err := rgb11wallet.TransfersFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil, err
	}
	active, pendingInputs := make(map[string]bool), make(map[string]bool)
	pendingTxs := make(map[string]bool)
	receivesByRef := make(map[rgb11RecvRef][]*rgb11wallet.TransferState)
	for _, state := range states {
		if rgb11ChainPendingSend(state) {
			if !canonicalSettlementTxID(state.WitnessTxID) {
				return nil, errRGB11StaleLocal
			}
			pendingTxs[state.WitnessTxID] = true
			for _, point := range state.InputOutPoints {
				pendingInputs[point] = true
			}
			e.chainPending = true
		} else if state.Direction == "receive" && (state.Status == "awaiting_broadcast" || state.Status == "pending") {
			e.chainPending = true
		}
		if state.Direction == "receive" && (state.Status == "settled" || state.Status == "pending" || state.Status == "awaiting_broadcast") {
			for _, point := range state.OutputOutPoints {
				ref := rgb11RecvRef{point, state.ConsignmentHash, state.Asset.Name}
				receivesByRef[ref] = append(receivesByRef[ref], state)
			}
		}
		if rgb11TransferKeepsInputsLocked(state) {
			active[state.TransferID] = true
		}
	}
	required, receives := rgb11ProofConfirmationRequirements(states), rgb11ReceiveWitnesses(states)
	var receipts map[string]*rgb11wallet.ValidationReceipt
	carriers := make(map[string]struct{})
	for _, proof := range proofs {
		if proof == nil {
			return nil, errRGB11StaleLocal
		}
		point := proof.OutPoint
		if proof.Status == "orphaned" {
			continue
		}
		if proof.Status == "spending" && !isRGB11CarrierLock(locks[point]) {
			e.retired[point] = true
			continue
		}
		if proof.Status == "inconsistent" {
			return nil, errRGB11StaleLocal
		}
		ref := rgb11ProofRecvRef(proof)
		witness, linked := receives[ref]
		if pendingInputs[point] {
			// Existing active sends keep these input points unavailable to all assets even
			// when the backend already sees their spend. Do not probe them for unspentness.
			carriers[point] = struct{}{}
			continue
		}
		available := rgb11ProofIsAvailable(proof, required)
		if pendingTxs[allocationOutpointTxID(point)] {
			// The original projection must already keep this exact output/assignment
			// unavailable. A healthy sibling assignment may still use this same seal.
			if available {
				return nil, errRGB11StaleLocal
			}
			continue
		}
		out := view.Outputs[point]
		if out == nil {
			return nil, errRGB11StaleLocal
		}
		if rgb11wallet.ProofCurrent(proof) && !available {
			lock := locks[point]
			coin := rgb11ColdCoin{value: out.OutValue.Value, zeroDepth: proof.Confirmations == 0}
			if old, exists := e.pendingCoins[point]; exists && !old.zeroDepth {
				coin.zeroDepth = false
			}
			if proof.Status != "valid" || proof.Confirmations < 0 || proof.CarrierBinding == nil ||
				proof.CarrierBinding.OutPoint != point || len(out.OutValue.PkScript) == 0 ||
				!bytes.Equal(out.OutValue.PkScript, proof.CarrierBinding.ActualPkScript) ||
				!coldPendingCoin(lock, coin) {
				return nil, errRGB11StaleLocal
			}
			// The original Locker and proof-depth checks still protect this
			// coin whether or not a transfer row has been allocated yet.
			e.pendingCoins[point] = coin
			e.chainPending = true
			carriers[point] = struct{}{}
			continue
		}
		depth := max(int64(1), required[point])
		e.inputs[point] = rgb11ColdInput{prev: &out.OutValue, depth: depth, carrier: true}
		carriers[point] = struct{}{}
		candidates := receivesByRef[ref]
		lag := slices.ContainsFunc(candidates, func(state *rgb11wallet.TransferState) bool { return state.Status != "settled" })
		if available && (lag || linked && witness != allocationOutpointTxID(point)) {
			if receipts == nil {
				receipts, err = rgb11wallet.ValidationReceiptsFromProjectionSnapshot(view.Records)
				if err != nil {
					return nil, err
				}
			}
			if e.checkpoint == nil || len(candidates) != 1 ||
				!coldReceiveWitness(snapshot, candidates[0], proof, receipts[proof.ConsignmentHash], witness) {
				// An exact local binding does not claim new chain inclusion.
				return nil, errRGB11StaleLocal
			}
		}
	}
	for point := range e.pendingCoins {
		delete(e.inputs, point)
	}
	plan, err := p.rgb11StartupSendReservations(snapshot.ProjectionRecords, locks, carriers)
	if err != nil || len(plan.frozen) != 0 {
		return nil, errRGB11StaleLocal
	}
	held, owners := make(map[string]bool), make(map[string]bool)
	for _, pending := range plan.pending {
		state, token := &pending.State, pending.ReservationID
		if !active[state.TransferID] {
			continue // existing terminal send history
		}
		delete(active, state.TransferID)
		if rgb11ChainPendingSend(state) {
			continue // same snapshot private/common authority; monitor owns B
		}
		witness := state.WitnessTxID
		group, seen := e.sends[witness]
		if !seen {
			if token == "" || owners[token] {
				return nil, errRGB11StaleLocal
			}
			tx, bindings, err := rgb11PendingSpendBindings(pending)
			if err != nil {
				return nil, err
			}
			for _, input := range bindings {
				point := input.point
				fact, exists := e.inputs[point]
				if _, pending := e.pendingCoins[point]; pending || pendingInputs[point] || held[point] || input.prev == nil || exists && (fact.prev.Value != input.prev.Value ||
					!bytes.Equal(fact.prev.PkScript, input.prev.PkScript)) {
					return nil, errRGB11StaleLocal
				}
				if !exists {
					e.inputs[point] = rgb11ColdInput{prev: input.prev, depth: 1} // may be a plain fee input
				}
				held[point] = true
			}
			owners[token] = true
			group = rgb11ColdSend{first: pending, tx: tx, bindings: bindings}
			e.sends[witness] = group
		} else if group.first.ReservationID != token ||
			!slices.Contains(group.first.State.BatchTransferIDs, state.TransferID) {
			return nil, errRGB11StaleLocal
		}
		for _, point := range rgb11PendingChangeOutpoints(pending) {
			out, err := wire.NewOutPointFromString(point)
			if err != nil || out == nil || out.String() != point || out.Hash.String() != witness ||
				uint64(out.Index) >= uint64(len(group.tx.TxOut)) {
				return nil, errRGB11StaleLocal
			}
			if old := e.changes[point]; old != "" && old != token {
				return nil, errRGB11StaleLocal
			}
			e.changes[point] = token
		}
	}
	if len(active) != 0 || len(e.inputs) == 0 && len(e.pendingCoins) == 0 {
		return nil, errRGB11StaleLocal
	}
	// A future output may never be queried or serve as an existing input.
	for point := range e.inputs {
		out, err := wire.NewOutPointFromString(point)
		if _, future := e.sends[allocationOutpointTxID(point)]; err != nil || out == nil || out.String() != point || future || e.changes[point] != "" {
			return nil, errRGB11StaleLocal
		}
	}
	return e, nil
}

// Only the new generic path requires the exact non-dirty signed revision.
func (p *Manager) coldSignedAligned(n accountSyncNotice) bool {
	r := n.aligned
	return r.rowGeneration != 0 && r.rowGeneration == r.confirmed &&
		r.rowGeneration == r.captured && p.alignedNoticeCurrentLocked(n)
}

type rgb11ColdCoin struct {
	value     int64
	zeroDepth bool
}

func coldPendingCoin(lock *LockedUtxo, coin rgb11ColdCoin) bool {
	// An original unconfirmed carrier can have a zero-value marker until
	// firstLockValues fills it. It is never a candidate for spending here.
	return lock != nil && lock.Owner == nil && lock.ManualWalletID == 0 &&
		lock.Reason == sdkcommon.UtxoLockRGBPending && lock.ReservationID == "" &&
		(lock.Value == coin.value || coin.zeroDepth && lock.Value == 0)
}

func coldReceiveWitness(snapshot *RGB11WalletSnapshot, state *rgb11wallet.TransferState,
	proof *rgb11wallet.AllocationProof, receipt *rgb11wallet.ValidationReceipt, witness string) bool {
	if receipt == nil || receipt.ConsignmentHash != proof.ConsignmentHash {
		return false
	}
	index := slices.IndexFunc(receipt.Allocations, func(a rgb11wallet.ValidatedAllocation) bool {
		return a.OutPoint == proof.OutPoint && a.AssetName == proof.AssetName && a.OperationID == proof.OperationID &&
			a.AssignmentType == proof.AssignmentType && a.AssignmentIndex == proof.AssignmentIndex
	})
	if index < 0 {
		return false
	}
	allocation := receipt.Allocations[index]
	if !canonicalSettlementTxID(witness) || state.WitnessTxID != witness {
		return false
	}
	request, err := rgb11ReceiveRequestFromSnapshot(snapshot.EngineRecords, state.ReceiveRequestID)
	if err != nil || request.TransferID != state.TransferID || request.ObjectHash != state.ConsignmentHash ||
		request.ObjectHash != proof.ConsignmentHash || request.Status != corewallet.ReceiveAccepted &&
		request.Status != corewallet.ReceiveSettled {
		return false
	}
	if request.WitnessTxID != "" {
		return request.WitnessTxID == witness
	}
	var secrets [][32]byte
	var outpoints []coreconsignment.Outpoint
	switch request.Mode {
	case corewallet.ReceiveBlind:
		if request.Seal.TxID == nil ||
			(wire.OutPoint{Hash: chainhash.Hash(*request.Seal.TxID), Index: request.Seal.Vout}).String() != proof.OutPoint {
			return false
		}
		secret, err := request.Seal.Conceal()
		if err != nil {
			return false
		}
		secrets = append(secrets, secret)
	case corewallet.ReceiveWitness:
		point, err := wire.NewOutPointFromString(proof.OutPoint)
		if err != nil || point.String() != proof.OutPoint || point.Hash.String() != witness ||
			!allocation.WitnessTxPtr || len(request.WitnessScript) == 0 || proof.CarrierBinding == nil ||
			!bytes.Equal(request.WitnessScript, proof.CarrierBinding.ActualPkScript) {
			return false
		}
		outpoints = append(outpoints, coreconsignment.Outpoint{TxID: [32]byte(point.Hash), Vout: point.Index})
	default:
		return false
	}
	raw := rgb11SnapshotObject(snapshot.ProjectionRecords, request.ObjectHash)
	if len(raw) == 0 || rgbGroupProofHash(raw) != request.ObjectHash {
		return false
	}
	container, err := coreconsignment.Decode(raw)
	if err != nil {
		return false
	}
	matches, err := container.AssignmentsTo(secrets, outpoints)
	if err != nil {
		return false
	}
	count := 0
	for _, match := range matches {
		ref := match.Reference
		if hex.EncodeToString(ref.OperationID[:]) != proof.OperationID || ref.AssignmentType != uint64(proof.AssignmentType) ||
			uint32(ref.Index) != proof.AssignmentIndex {
			continue
		}
		if match.WitnessTxID == ([32]byte{}) || chainhash.Hash(match.WitnessTxID).String() != witness {
			return false
		}
		count++
	}
	return count == 1
}

func readRGB11ColdBranch(ctx context.Context, tip *bitcoinMonitorTip, points []RGB11L1ChainPoint) (map[int64]string, error) {
	if tip == nil || tip.hashAt == nil || tip.point.Height < 0 || ctx.Err() != nil || !canonicalSettlementTxID(tip.point.Hash) {
		return nil, errL1BranchRecoveryInProgress
	}
	past := make(map[int64]struct{})
	for _, point := range points {
		if point.Height >= 0 && point.Height < tip.point.Height {
			past[point.Height] = struct{}{}
		}
	}
	actual := make(map[int64]string, len(past)+1)
	for _, height := range slices.Sorted(maps.Keys(past)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if hash, err := tip.hashAt(height); err == nil && canonicalSettlementTxID(hash) {
			actual[height] = hash
		}
	}
	latest, err := tip.hashAt(tip.point.Height)
	if err != nil || latest != tip.point.Hash {
		return nil, errL1BranchRecoveryInProgress
	}
	actual[tip.point.Height] = latest
	return actual, ctx.Err()
}

func rgb11ColdBranchMatches(actual map[int64]string, points []RGB11L1ChainPoint) bool {
	for _, point := range points {
		if hash, ok := actual[point.Height]; !ok || hash != point.Hash {
			return false
		}
	}
	return true
}

// Only local observations under the original lock order; no publish, re-sign,
// rebroadcast, new backup, checkpoint write or Locker changes.
func (p *rgb11Manager) completeAlignedCarriers(ctx context.Context, auth *rgb11ColdAuth,
	e *rgb11AlignedEvidence, observed rgb11CarrierObservation, tip RGB11L1ChainPoint) {
	for point, fact := range e.inputs {
		row := observed[point]
		if row == nil || row.OutPoint != point || row.Confirmations < fact.depth ||
			row.Value != fact.prev.Value || !bytes.Equal(row.PkScript, fact.prev.PkScript) {
			return
		}
	}
	owner := p.accountManagementOwner()
	if !owner.rgbManagedExecutionMu.TryRLock() {
		return
	}
	defer owner.rgbManagedExecutionMu.RUnlock()
	release := p.beginRGB11ReservationRead()
	defer release()
	owner.mutex.RLock()
	defer owner.mutex.RUnlock()
	if ctx.Err() != nil {
		return
	}
	if !p.coldAlignedCurrent(auth.notice) {
		p.scopeStates.resetColdAligned(p.rgb11ScopeKey(), auth)
		return
	}
	if !owner.coldSignedAligned(auth.notice) ||
		owner.checkAccountRestore("wallets", AccountManagedDataGlobalScope) != nil ||
		owner.checkAccountWriteLocked(auth.notice.provider, auth.notice.scope) != nil {
		return
	}
	locker := p.Manager.utxoLockerL1
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if locker.reload() != nil {
		return
	}
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	now, err := owner.l1PublicationViewLocked()
	if err != nil || now.reorg != e.frontier.reorg || now.pending.valid() || owner.l1CarrierRewinds != 0 {
		return
	}
	if now != e.frontier || owner.l1CarrierApplyActive != 0 {
		p.scopeStates.deferColdAligned(p.rgb11ScopeKey(), auth,
			rgb11ColdRetry{tip: tip, frontier: e.frontier, active: owner.l1CarrierApplyActive != 0})
		return
	}
	checkpoint, cpErr := p.loadRGB11L1MonitorCheckpoint()
	if e.checkpoint == nil && !errors.Is(cpErr, indexer.ErrKeyNotFound) ||
		e.checkpoint != nil && (cpErr != nil || checkpoint.Version != e.checkpoint.Version ||
			checkpoint.Tip != e.checkpoint.Tip || !slices.Equal(checkpoint.Blocks, e.checkpoint.Blocks)) {
		return
	}
	actual, err := p.readRGB11LocalLocked(e.snapshot.WalletID)
	if err != nil || rgb11SnapshotChanged(e.snapshot, actual) {
		return
	}
	held := make(map[string]bool)
	for _, send := range e.sends {
		if p.checkRGB11Dispatch(send.first, nil) != nil ||
			p.checkRGB11SpendInputsLocked(send.bindings, send.first.ReservationID, true) != nil {
			return
		}
		for _, input := range send.bindings {
			held[input.point] = true
		}
	}
	for point, token := range e.changes {
		row := locker.lockmap[point]
		if row == nil || row.Owner != nil || row.ManualWalletID != 0 ||
			row.Reason != sdkcommon.UtxoLockRGBPending || row.ReservationID != token || locker.confirmedL1InputSpent(point) {
			return
		}
	}
	for point, fact := range e.inputs {
		if !fact.carrier || held[point] {
			continue
		}
		row := locker.lockmap[point]
		if row == nil || row.Owner != nil || row.ManualWalletID != 0 || row.Value != fact.prev.Value ||
			row.Reason != sdkcommon.UtxoLockRGB || row.ReservationID != "" ||
			locker.protectedInputActive(point) || locker.confirmedL1InputSpent(point) {
			return
		}
	}
	for point, value := range e.pendingCoins {
		if !coldPendingCoin(locker.lockmap[point], value) || locker.protectedInputActive(point) ||
			locker.confirmedL1InputSpent(point) {
			return
		}
	}
	for point := range e.retired {
		if isRGB11CarrierLock(locker.lockmap[point]) {
			return
		}
	}
	if ctx.Err() == nil {
		p.scopeStates.doneColdAligned(p.rgb11ScopeKey(), auth, true, e.chainPending)
	}
}

func (p *rgb11Manager) checkRGB11ColdBranch(previous *rgb11L1MonitorCheckpoint, tip RGB11L1ChainPoint,
	hashAt func(int64) (string, error)) (bool, error) {
	hold, err := compareRGB11ColdBranch(previous, tip, hashAt)
	if errors.Is(err, errL1BranchRecoveryInProgress) {
		p.markRGB11ClientFork()
	}
	return hold, err
}

func compareRGB11ColdBranch(previous *rgb11L1MonitorCheckpoint, tip RGB11L1ChainPoint,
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
