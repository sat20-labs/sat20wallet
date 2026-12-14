package wallet

import (
	"errors"
	"fmt"
	"strings"

	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

const rgb11AccountManagedProviderID = "rgb11"

type rgb11AccountManagedDataProvider struct {
	owner *Manager
}

type rgb11AccountImportStep struct {
	apply    func() error
	rollback func() error
	commit   func()
}

// runRGB11AccountImportSteps provides the transaction boundary that the RGB11
// provider needs across wallet/account scopes. A failing step may already have
// replaced its local database before a derived-cache/lock rebuild fails, so the
// failing step is rolled back as well as every previously applied step.
func runRGB11AccountImportSteps(steps []rgb11AccountImportStep) error {
	for i := range steps {
		if err := steps[i].apply(); err != nil {
			rollbackFailures := make([]string, 0)
			for j := i; j >= 0; j-- {
				if rollbackErr := steps[j].rollback(); rollbackErr != nil {
					rollbackFailures = append(rollbackFailures,
						fmt.Sprintf("scope %d: %v", j, rollbackErr))
				}
			}
			if len(rollbackFailures) != 0 {
				return fmt.Errorf("RGB11 account-managed import failed: %w; rollback failed: %s",
					err, strings.Join(rollbackFailures, "; "))
			}
			return err
		}
	}
	for i := range steps {
		if steps[i].commit != nil {
			steps[i].commit()
		}
	}
	return nil
}

func (p *rgb11AccountManagedDataProvider) ID() string {
	return rgb11AccountManagedProviderID
}

func (p *rgb11AccountManagedDataProvider) onAccountSync(notices []accountSyncNotice) {
	owner := p.owner
	if owner == nil || owner.rgbManager == nil || owner.rgbManager.scopeStates == nil || owner.IsServerMode() {
		return
	}
	r := owner.rgbManager.scopeStates
	// Drain this local handoff with the existing runtime before stopping its
	// scoped workers. The callback never waits on the account sync.
	owner.actionMonitorLock.Lock()
	ctx := owner.actionMonitorContext
	if ctx != nil {
		owner.actionMonitorWG.Add(1)
	}
	owner.actionMonitorLock.Unlock()
	if ctx != nil {
		defer owner.actionMonitorWG.Done()
	}
	accounts, err := p.accountsByScope()
	if err != nil {
		return
	}
	type scopedNotice struct {
		notice  accountSyncNotice
		account localRGB11Account
		key     string
		aligned *l1AssetView
		missing bool
	}
	scopes := make([]scopedNotice, 0, len(notices))
	for _, notice := range notices {
		account, ok := accounts[notice.scope]
		if !ok || notice.provider != p.ID() || ctx != nil && ctx.Err() != nil ||
			notice.ctx != nil && notice.ctx.Err() != nil {
			continue
		}
		key := rgb11StorageScope(account.WalletID, account.AccountIndex)
		state := r.load(key)
		if notice.outcome != accountSyncApplied && state.coldAligned == nil && state.coldStartup != rgb11ColdAwaitAccount &&
			!(notice.outcome == accountSyncAligned && state.coldStartup == rgb11ColdObservePending && state.firstAnchor != nil) {
			continue
		}
		item := scopedNotice{notice: notice, account: account, key: key}
		if notice.outcome == accountSyncAligned {
			scope, err := owner.newScopedRGB11Manager(account)
			if err == nil {
				item.aligned, item.missing = scope.rgb11AlignedColdCandidate(true)
			}
		}
		scopes = append(scopes, item)
	}
	local, ready := false, false
	var warm []localRGB11Account
	// The cold worker takes the Manager's catalog read lock before selecting
	// its cohort. Publish this pass's startup decisions before it can do so.
	owner.mutex.Lock()
	for _, item := range scopes {
		notice, account, key := item.notice, item.account, item.key
		if ctx != nil && ctx.Err() != nil || !owner.accountNoticeCurrentLocked(notice) ||
			owner.rgbManager == nil || owner.rgbManager.scopeStates != r ||
			!accountWalletHasScope(owner.walletInfoMap[account.WalletID], owner.cfg.Chain, notice.scope) ||
			!owner.consumeAccountEchoLocked(&notice) {
			continue
		}
		if notice.outcome == accountSyncAligned && !owner.alignedNoticeCurrentLocked(notice) {
			continue
		}
		switch notice.outcome {
		case accountSyncNoBackup:
			r.resetColdAligned(key, nil)
			local = r.moveColdStartup(key, rgb11ColdAwaitAccount, 0) || local
		case accountSyncAligned:
			state := r.load(key)
			if state.coldAligned != nil {
				old := state.coldAligned
				if owner.accountNoticeCurrentLocked(old.notice) && old.notice.aligned == notice.aligned {
					continue
				}
				notice.ctx = nil
				ready = r.queueColdAligned(key, &rgb11ColdAuth{notice: notice}, old) || ready
				continue
			}
			if state.coldStartup == rgb11ColdAwaitAccount ||
				(state.coldStartup == rgb11ColdObservePending && state.firstAnchor != nil &&
					(!owner.accountNoticeCurrentLocked(*state.firstAnchor) ||
						!owner.alignedNoticeCurrentLocked(*state.firstAnchor))) {
				var first *accountSyncNotice
				// The authenticated pass is complete; retain its identity,
				// not its cancelable transport request.
				notice.ctx = nil
				if item.missing || (state.firstAnchor != nil && item.aligned != nil) {
					first = &notice
				}
				if r.finishAlignedColdStartup(key, item.aligned, state.coldStartup, first) {
					local = true
				} else {
					ready = r.queueColdAligned(key, &rgb11ColdAuth{notice: notice}, nil) || ready
				}
			}
		case accountSyncApplied:
			r.resetColdAligned(key, nil)
			if r.moveColdStartup(key, rgb11ColdAwaitAccount, rgb11ColdReady) ||
				r.moveColdStartup(key, rgb11ColdObservePending, rgb11ColdReady) {
				ready = true
				owner.consumeAppliedResult(notice)
			} else if r.load(key).coldStartup == 0 {
				warm = append(warm, account)
				owner.consumeAppliedResult(notice)
			}
		}
	}
	owner.mutex.Unlock()
	for _, account := range warm {
		if rgb11BrowserOffline() || ctx != nil && ctx.Err() != nil {
			break
		}
		mgr, err := owner.newScopedRGB11Manager(account)
		if err == nil && mgr.checkRGB11LocalCatalogIdentity() == nil {
			mgr.scheduleRGB11Reconciliation(false)
		}
	}
	if local {
		owner.queueLocalL1AssetUpdate()
	}
	if ready && (ctx == nil || ctx.Err() == nil) {
		owner.startReadyRGB11ColdCheck()
	}
}

// Account equality can admit an existing pending transfer to observation.
// Releasing startup protection also requires a locally verified projection.
func (p *rgb11Manager) rgb11AlignedColdView() *l1AssetView {
	view, _ := p.rgb11AlignedColdCandidate(false)
	return view
}

func (p *rgb11Manager) rgb11AlignedColdCandidate(allowMissing bool) (view *l1AssetView, missing bool) {
	view, err := p.localL1AssetView()
	if err != nil || view == nil || len(view.faults) != 0 || view.pendingSend {
		return nil, false
	}
	if view.pendingChain && (!allowMissing || len(view.carriers) == 0 || p.Manager.utxoLockerL1 == nil) {
		return view, false
	}
	if len(view.carriers) == 0 {
		return view, false
	}
	if p.Manager.utxoLockerL1 == nil {
		return nil, false
	}
	if _, err := p.loadRGB11L1MonitorCheckpoint(); err != nil {
		if allowMissing && errors.Is(err, indexer.ErrKeyNotFound) {
			return view, true // eligible for observation, never an unlock
		}
		if view.pendingChain {
			return view, false // keep the existing observation path
		}
		return nil, false
	}
	if view.pendingChain {
		return view, false
	}
	locks, err := p.Manager.utxoLockerL1.lockedUtxoSnapshot(true)
	if err != nil {
		return nil, false
	}
	for point, carrier := range view.carriers {
		lock := locks[point]
		if lock == nil || lock.Value != carrier.value || lock.Reason != sdkcommon.UtxoLockRGB || lock.ReservationID != "" {
			return nil, false
		}
	}
	return view, false
}

func (p *rgb11AccountManagedDataProvider) accountsByScope() (map[string]localRGB11Account, error) {
	if p == nil || p.owner == nil {
		return nil, fmt.Errorf("RGB11 account-managed provider is unavailable")
	}
	accounts := p.owner.localRGB11Accounts()
	result := make(map[string]localRGB11Account, len(accounts))
	for _, item := range accounts {
		if item.Wallet == nil {
			continue
		}
		scope := AccountManagedDataScope{
			WalletID: item.WalletID, WalletFingerprint: walletFingerprint(item.Wallet),
			AccountIndex: item.AccountIndex, Network: _chain,
		}.ID()
		result[scope] = item
	}
	return result, nil
}

func (p *rgb11AccountManagedDataProvider) Export(catalog AccountManagedDataCatalog) (
	[]AccountManagedDataPayload, error) {

	accounts, err := p.accountsByScope()
	if err != nil {
		return nil, err
	}
	payloads := make([]AccountManagedDataPayload, 0)
	for _, scope := range catalog.Scopes {
		accountValue, ok := accounts[scope.ID()]
		if !ok {
			return nil, fmt.Errorf("RGB11 scope %s is unavailable", scope.ID())
		}
		manager, err := p.owner.newScopedRGB11Manager(accountValue)
		if err != nil {
			return nil, err
		}
		walletID, err := manager.RGB11WalletID()
		if err != nil {
			return nil, err
		}
		full, _, err := manager.exportRGB11WalletSnapshot(walletID)
		if err != nil {
			return nil, err
		}
		recovery, err := rgb11wallet.RecoveryPackageFromSnapshot(full, 0)
		if err != nil {
			return nil, err
		}
		encoded, err := rgb11wallet.EncodeRecoveryPackage(recovery)
		if err != nil {
			return nil, err
		}
		payloads = append(payloads, AccountManagedDataPayload{Scope: scope.ID(), Payload: encoded})
	}
	return payloads, nil
}

func (p *rgb11AccountManagedDataProvider) Validate(catalog AccountManagedDataCatalog,
	payloads []AccountManagedDataPayload) error {

	accounts, err := p.accountsByScope()
	if err != nil {
		return err
	}
	allowed := accountManagedScopeSet(catalog)
	seen := make(map[string]struct{}, len(payloads))
	for _, payload := range payloads {
		scope := strings.TrimSpace(payload.Scope)
		if scope == AccountManagedDataGlobalScope {
			return fmt.Errorf("RGB11 recovery data requires a wallet/account scope")
		}
		if _, ok := allowed[scope]; !ok {
			return fmt.Errorf("unknown RGB11 recovery scope %q", scope)
		}
		if _, duplicate := seen[scope]; duplicate {
			return fmt.Errorf("duplicate RGB11 recovery scope %q", scope)
		}
		seen[scope] = struct{}{}
		accountValue, ok := accounts[scope]
		if !ok {
			return fmt.Errorf("RGB11 recovery scope %q is unavailable", scope)
		}
		manager, err := p.owner.newScopedRGB11Manager(accountValue)
		if err != nil {
			return err
		}
		packageValue, err := rgb11wallet.DecodeRecoveryPackage(payload.Payload)
		if err != nil {
			return err
		}
		walletID, err := manager.RGB11WalletID()
		if err != nil || packageValue.WalletID != walletID ||
			packageValue.AccountIndex != accountValue.AccountIndex ||
			packageValue.EngineBuildID != rgb11wallet.RGB11EngineBuildID {
			return ErrRGB11Inconsistent
		}
	}
	return nil
}

func (p *rgb11AccountManagedDataProvider) Import(catalog AccountManagedDataCatalog,
	payloads []AccountManagedDataPayload) error {
	_, err := p.importSelected(catalog, payloads, nil, false)
	return err
}

func (p *rgb11AccountManagedDataProvider) importWithChanges(catalog AccountManagedDataCatalog,
	payloads []AccountManagedDataPayload) (bool, error) {
	return p.importSelected(catalog, payloads, nil, false)
}

func (p *rgb11AccountManagedDataProvider) importSelected(catalog AccountManagedDataCatalog,
	payloads []AccountManagedDataPayload, settlement *rgb11AccountSettlement, deferToNotice bool) (bool, error) {
	if settlement != nil && (len(catalog.Scopes) != 1 || catalog.Scopes[0].ID() != settlement.scope) {
		return false, rgb11ManualConflict("", "", "")
	}
	if err := p.Validate(catalog, payloads); err != nil {
		return false, err
	}
	accounts, err := p.accountsByScope()
	if err != nil {
		return false, err
	}
	byScope := make(map[string][]byte, len(payloads))
	for _, payload := range payloads {
		byScope[payload.Scope] = append([]byte(nil), payload.Payload...)
	}

	// Prepare every selected target and its rollback snapshot before changing any
	// local scope. An omitted provider scope denotes an empty selected closure;
	// selected import rejects that closure if it would silently drop local
	// recovery responsibilities. A supplied scope must be a complete package.
	steps := make([]rgb11AccountImportStep, 0, len(catalog.Scopes))
	changed := false
	for _, scope := range catalog.Scopes {
		accountValue, ok := accounts[scope.ID()]
		if !ok {
			return false, fmt.Errorf("RGB11 recovery scope %q is unavailable", scope.ID())
		}
		manager, err := p.owner.newScopedRGB11Manager(accountValue)
		if err != nil {
			return false, err
		}
		walletID, err := manager.RGB11WalletID()
		if err != nil {
			return false, err
		}
		previous, err := manager.readRGB11SelectedBase(walletID)
		if err != nil {
			return false, err
		}

		target := &rgb11wallet.RGB11WalletSnapshot{
			Version: rgb11wallet.WalletSnapshotVersion, WalletID: walletID,
			AccountIndex: scope.AccountIndex, EngineBuildID: rgb11wallet.RGB11EngineBuildID,
		}
		if encoded, supplied := byScope[scope.ID()]; supplied {
			packageValue, err := rgb11wallet.DecodeRecoveryPackage(encoded)
			if err != nil {
				return false, err
			}
			target, err = packageValue.WalletSnapshot()
			if err != nil {
				return false, err
			}
		} else {
			// The empty selected closure is already installed on a genuinely empty
			// local scope. Avoid constructing/importing a synthetic empty package;
			// any recovery root in the local snapshot still goes through selected
			// merge and is rejected unless incoming evidence safely completes it.
			localClosure, err := rgb11wallet.RecoveryPackageFromSnapshot(previous.snapshot, 0)
			if err != nil {
				return false, err
			}
			if len(previous.faults) == 0 && len(localClosure.ProjectionRecords) == 0 && len(localClosure.EngineRecords) == 0 {
				continue
			}
		}

		mgr := manager
		applied := &rgb11ImportState{}
		steps = append(steps, rgb11AccountImportStep{
			apply: func() error {
				var err error
				// This authenticated remote apply is already represented by the
				// account profile, rather than a new local business mutation.
				applied.snapshot, err = mgr.applyRGB11Recovery(previous.snapshot, target, false,
					&rgb11ImportSwap{from: previous, to: applied}, settlement)
				return err
			},
			rollback: func() error {
				if applied.snapshot == nil {
					return nil
				}
				if err := mgr.restoreRGB11AccountSnapshotIfCurrentMode(previous.snapshot, applied.snapshot, false,
					&rgb11ImportSwap{from: applied, to: previous, undo: true}); err != nil {
					return err
				}
				mgr.scheduleRGB11ChainReconciliation()
				return nil
			},
			commit: func() {
				scopeChanged := rgb11SnapshotChanged(previous.snapshot, applied.snapshot)
				changed = changed || scopeChanged
				if scopeChanged {
					mgr.scopeStates.resetColdAligned(mgr.rgb11ScopeKey(), nil)
				}
				if !deferToNotice && scopeChanged && !rgb11BrowserOffline() {
					mgr.scheduleRGB11ChainReconciliation()
				}
			},
		})
	}

	if err := runRGB11AccountImportSteps(steps); err != nil {
		return false, err
	}
	return changed, nil
}
