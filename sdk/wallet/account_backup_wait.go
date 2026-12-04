package wallet

import (
	"context"
	"errors"
	"strings"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

type accountBackupWaitScope struct {
	accountID, network string
	manager            *dkvsManager
}

func (p *Manager) backupWaitScopeLocked() accountBackupWaitScope {
	if p.accountProfile == nil {
		return accountBackupWaitScope{}
	}
	return accountBackupWaitScope{p.accountProfile.AccountID, _chain, p.dkvs}
}

func (p *Manager) accountBackupChanged() <-chan struct{} {
	p.accountBackupWakeMu.Lock()
	defer p.accountBackupWakeMu.Unlock()
	if p.accountBackupWake == nil {
		p.accountBackupWake = make(chan struct{})
	}
	return p.accountBackupWake
}

func (p *Manager) signalAccountBackupChange() {
	p.accountBackupWakeMu.Lock()
	defer p.accountBackupWakeMu.Unlock()
	if p.accountBackupWake != nil {
		close(p.accountBackupWake)
		p.accountBackupWake = nil
	}
}

func (p *Manager) accountBackupDone(targets map[string]uint64) (bool, error) {
	return p.accountBackupDoneFor(targets, nil)
}

func (p *Manager) accountBackupDoneFor(targets map[string]uint64, scope *accountBackupWaitScope) (bool, error) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if scope != nil && p.backupWaitScopeLocked() != *scope {
		return false, errAccountSnapshotChanged
	}
	if p.accountProfile == nil || !p.accountProfile.RecoveryConfigured || len(p.accountSecret) != 32 {
		return false, ErrDKVSPathNotSynced
	}
	if err := p.requireAccountManagedWriteLocked(); err != nil {
		if errors.Is(err, ErrDKVSPathNotSynced) || errors.Is(err, ErrRootAccountDiscoveryPending) {
			return false, nil
		}
		return false, err
	}
	indexKey, err := account.ManagedIndexKey(p.accountProfile.AccountID)
	if err != nil {
		return false, err
	}
	indexValue, err := p.readAccountLocal(p.accountProfile.AccountID, "account", indexKey)
	if err != nil {
		return false, err
	}
	if indexValue == nil || len(indexValue.Value) == 0 || indexValue.Baseline == nil {
		return false, nil
	}
	index, err := account.OpenManagedIndex(p.accountSecret, p.accountProfile.AccountID, _chain, indexValue.Baseline.Value)
	if err != nil {
		return false, err
	}
	entries := accountEntryMap(index)
	for id, target := range targets {
		provider, scope, ok := strings.Cut(id, "\x00")
		if !ok {
			return false, errAccountSnapshotChanged
		}
		value, err := p.readAccountLocal(p.accountProfile.AccountID, provider, scope)
		if err != nil {
			return false, err
		}
		if value == nil {
			return false, nil
		}
		if accountDeleteConfirmed(value, entries) {
			// The directory makes this scope non-restorable. Reclaiming its
			// old blob is housekeeping, not another backup requirement.
			continue
		}
		if value.Restoring {
			return false, ErrAccountManagedDataImportIncomplete
		}
		if hasRGB11ManualReview(value) {
			return false, rgb11ManualConflict("", "", "")
		}
		if value.Conflict {
			return false, dkvsindexer.ErrWriteConflict
		}
		if value.LastError != "" {
			return false, p.accountModuleWriteError(value)
		}
		if value.Confirmed < target || !accountStorageConfirmed(value, p.accountProfile) {
			return false, nil
		}
		if value.Provider != "account" {
			entry, registered := entries[id]
			if !registered || entry.Deleted != value.Deleted {
				return false, nil
			}
		}
	}
	return true, nil
}

// WaitAccountBackup captures local counters once; later edits do not extend the
// wait. Empty provider/scope means all current important account data.
func (p *Manager) WaitAccountBackup(ctx context.Context, provider, scope string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, accountManagedDataReadyTimeout)
		defer cancel()
	}
	catalog, err := p.accountManagedDataCatalog()
	if err != nil {
		return err
	}
	if err := p.ensureAccountModules(catalog, account.ManagedIndex{Version: account.ManagedIndexVersion}); err != nil {
		return err
	}
	p.mutex.RLock()
	identity := p.backupWaitScopeLocked()
	p.mutex.RUnlock()
	targets, err := p.captureAccountBackup(provider, scope)
	if err != nil {
		return err
	}
	requested := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Subscribe before checking the durable receipt so a concurrent
		// confirmation between the check and wait can't be lost.
		changed := p.accountBackupChanged()
		done, err := p.accountBackupDoneFor(targets, &identity)
		// A stale authorization is a definite rejection which the existing
		// sender refreshes and re-signs. Let that rebase finish within this
		// wait's original deadline; it is not a content-conflict decision.
		if err != nil && !errors.Is(err, dkvsindexer.ErrStaleGeneration) &&
			!IsDKVSErrorCode(err, dkvsindexer.ErrorCodeStaleGeneration) {
			return err
		}
		if done {
			return nil
		}
		if !requested {
			p.requestAccountSync()
			requested = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (p *Manager) captureAccountBackup(provider, scope string) (map[string]uint64, error) {
	p.mutex.RLock()
	if p.accountProfile == nil || !p.accountProfile.RecoveryConfigured {
		p.mutex.RUnlock()
		return nil, ErrDKVSPathNotSynced
	}
	var values []*accountLocalKV
	var err error
	if provider == "" {
		values, err = p.listAccountLocal(p.accountProfile.AccountID)
	} else {
		var value *accountLocalKV
		value, err = p.readAccountLocal(p.accountProfile.AccountID, provider, scope)
		if value != nil {
			values = []*accountLocalKV{value}
		}
	}
	var controls map[string]bool
	var controlErr error
	if provider == "" || provider == "account" {
		controls, controlErr = p.accountControlKeysLocked()
	}
	p.mutex.RUnlock()
	if err != nil {
		return nil, err
	}
	if controlErr != nil {
		return nil, controlErr
	}
	targets := make(map[string]uint64)
	for _, value := range values {
		if provider != "" && (value.Provider != provider || value.Scope != scope) {
			continue
		}
		if value.Provider == "account" && !controls[value.Key] {
			continue
		}
		targets[value.Provider+"\x00"+value.Scope] = value.Generation
	}
	return targets, nil
}

// Caller owns the Manager read/write gate. Unselected recovery drafts remain
// complete local copies, but are not part of the current recovery chain.
func (p *Manager) accountControlKeysLocked() (map[string]bool, error) {
	if p.accountProfile == nil {
		return nil, ErrDKVSPathNotSynced
	}
	root, err := p.accountManagementRootWalletLocked()
	if err != nil {
		return nil, err
	}
	return p.accountControlKeysForRootLocked(cloneWalletAtAccountZero(root.Wallet))
}

func (p *Manager) accountControlKeysForRootLocked(root common.Wallet) (map[string]bool, error) {
	wrapperKey, err := accountRootWrapperKey(root)
	if err != nil {
		return nil, err
	}
	indexKey, err := account.ManagedIndexKey(p.accountProfile.AccountID)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{wrapperKey: true, indexKey: true}
	if p.accountProfile.PackageID != "" {
		packageKey, err := dkvsindexer.AccountPersonalKey(p.accountProfile.AccountID, accountPackagePath(p.accountProfile.PackageID))
		if err != nil {
			return nil, err
		}
		keys[packageKey] = true
	}
	return keys, nil
}

// Explicit backup readiness checks the current module counters and directory,
// rather than a state/blob hash pair or the delivery of an in-memory callback.
func (p *Manager) requireCurrentAccountManagedData() error {
	targets, err := p.captureAccountBackup("", "")
	if err != nil {
		return err
	}
	done, err := p.accountBackupDone(targets)
	if err != nil {
		return err
	}
	if !done {
		return ErrDKVSPathNotSynced
	}
	return nil
}
