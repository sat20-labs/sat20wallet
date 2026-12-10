package wallet

import (
	"bytes"
	"context"
	"errors"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

type accountBaseline struct {
	snapshot     *accountManagementSyncSnapshot
	store        *dkvsStore
	index        account.ManagedIndex
	remoteIndex  *dkvsValue
	catalog      AccountManagedDataCatalog
	needsRestore bool
	earlyReady   bool
	wrapper      *accountLocalKV
	finish       func(error)
}

// Establish service/identity readiness separately from module snapshot exports.
// First local backup may follow in the existing worker; cold imports must finish.
func (p *Manager) prepareAccountBaseline(ctx context.Context) (*accountBaseline, error) {
	base, err := p.prepareAccountBaselineFromWatch(ctx, nil)
	if err == nil && base.earlyReady {
		base.finish(nil)
	}
	return base, err
}

func (p *Manager) prepareAccountBaselineFromWatch(ctx context.Context, view *accountWatchView) (base *accountBaseline, result error) {
	p.mutex.RLock()
	wasReady := p.dkvs != nil && p.dkvs.scopeReady(p.accountWriteScopeLocked())
	p.mutex.RUnlock()
	finish := p.accountSyncResult("baseline")
	defer func() {
		if result != nil {
			finish(result)
		}
	}()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	p.mutex.Lock()
	snapshot, _, err := p.captureAccountManagementSyncSnapshotBaseLocked()
	p.mutex.Unlock()
	if err != nil {
		return nil, err
	}
	if snapshot == nil {
		return nil, ErrDKVSPathNotSynced
	}
	defer func() {
		if result != nil {
			zeroBytes(snapshot.secret)
		}
	}()
	store, err := p.accountDKVSStore()
	if err != nil {
		return nil, err
	}
	if ctx != nil {
		readCtx, cancel := store.manager.requestScope(ctx)
		store.readCtx = readCtx
		defer func() {
			store.readCtx = nil
			cancel()
		}()
	}
	wrapperKey, err := accountRootWrapperKey(snapshot.root)
	if err != nil {
		return nil, err
	}
	indexKey, err := account.ManagedIndexKey(snapshot.profile.AccountID)
	if err != nil {
		return nil, err
	}
	// A just-installed startup replica can replace duplicate receives, not
	// the recovery/import checks below. Otherwise require a warm account grant.
	if view != nil && (wasReady || view.startup) && view.accountID == snapshot.profile.AccountID &&
		view.generation == snapshot.generation && !snapshot.profile.InitialBackupPending &&
		snapshot.profile.Activation == nil {
		store.accountWatch = view
	}
	var recoveryKey string
	if snapshot.profile.StorageMode == AccountStorageTemporary && snapshot.profile.PackageID != "" {
		recoveryKey, _ = dkvsindexer.AccountPersonalKey(snapshot.profile.AccountID, accountPackagePath(snapshot.profile.PackageID))
	}
	keys := []string{wrapperKey, indexKey}
	if recoveryKey != "" {
		keys = append(keys, recoveryKey)
	}
	watched, reuseWatch := store.watchRecords(keys...)
	if !reuseWatch {
		if err := store.WaitReady(wrapperKey, indexKey); err != nil {
			return nil, err
		}
		if err := store.SyncCurrent(wrapperKey, indexKey); err != nil {
			return nil, err
		}
	}
	// Only reuse an existing package when it was read with the wrapper in
	// one verified local transaction. New/expired/unmatched packages still
	// take the original fresh read path.
	var recovery *dkvsValue
	var recoveryVersion accountControlVersion
	wrapper := watched[wrapperKey]
	if reuseWatch && recoveryKey != "" {
		prefix, _, _ := dkvsManagedPathForKey(recoveryKey)
		recovery, recoveryVersion = watched[recoveryKey], view.parts[prefix]
	} else if snapshot.profile.StorageMode == AccountStorageTemporary && snapshot.profile.PackageID != "" {
		key, keyErr := dkvsindexer.AccountPersonalKey(snapshot.profile.AccountID, accountPackagePath(snapshot.profile.PackageID))
		if keyErr == nil {
			before, versionErr := store.accountControlVersion(wrapperKey)
			if versionErr == nil {
				records, readErr := store.readSnapshot(wrapperKey, key)
				after, afterErr := store.accountControlVersion(wrapperKey)
				if readErr == nil && afterErr == nil && before.matches(after) && records[wrapperKey] != nil {
					wrapper, recovery, recoveryVersion = records[wrapperKey], records[key], after
				}
			}
		}
	}
	if wrapper == nil {
		wrapper, err = store.Get(wrapperKey)
	}
	if errors.Is(err, ErrDKVSRecordNotFound) {
		wrapper, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	var missingWrapper *accountLocalKV
	if wrapper == nil {
		p.mutex.RLock()
		local, readErr := p.readAccountLocal(snapshot.profile.AccountID, "account", wrapperKey)
		p.mutex.RUnlock()
		if readErr != nil {
			return nil, readErr
		}
		if local == nil || len(local.Value) == 0 {
			return nil, ErrRootAccountDiscoveryPending
		}
		local, err = p.setAccountBaseline(local, nil)
		if err != nil {
			return nil, err
		}
		missingWrapper = local
		wrapper = &dkvsValue{Value: local.Value}
	}
	payload, err := openAccountRootWrapper(snapshot.root, snapshot.network, snapshot.profile.AccountID, wrapper.Value)
	if err != nil {
		return nil, err
	}
	defer zeroBytes(payload.Secret)
	if !bytes.Equal(payload.Secret, snapshot.secret) {
		return nil, ErrRootAccountWrapperInvalid
	}
	if err := p.saveAccountKV(snapshot.profile.AccountID, wrapperKey, wrapper.Value); err != nil {
		return nil, err
	}
	if wrapper.record != nil {
		p.mutex.RLock()
		local, readErr := p.readAccountLocal(snapshot.profile.AccountID, "account", wrapperKey)
		p.mutex.RUnlock()
		if readErr != nil {
			return nil, readErr
		}
		if err := p.recordAccountEffect(local, wrapper); err != nil {
			return nil, err
		}
	}
	if err := p.syncAccountRecoveryFromSnapshot(store, snapshot, payload, recovery, recoveryVersion); err != nil {
		return nil, err
	}
	remoteIndex := watched[indexKey]
	if reuseWatch && !store.watchCovers(indexKey) {
		// The package reconciliation may have received or acknowledged a
		// newer control generation. Never use our earlier observation then.
		if err := store.SyncCurrent(indexKey); err != nil {
			return nil, err
		}
		reuseWatch = false
	}
	if !reuseWatch {
		remoteIndex, err = store.Get(indexKey)
		if errors.Is(err, ErrDKVSRecordNotFound) {
			remoteIndex, err = nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	index := account.ManagedIndex{Version: account.ManagedIndexVersion}
	if remoteIndex != nil {
		index, err = account.OpenManagedIndex(snapshot.secret, snapshot.profile.AccountID, snapshot.network, remoteIndex.Value)
		if err != nil {
			return nil, err
		}
	} else if snapshot.profile.StorageMode == AccountStorageTemporary && !snapshot.profile.InitialBackupPending {
		p.mutex.RLock()
		local, readErr := p.readAccountLocal(snapshot.profile.AccountID, "account", indexKey)
		p.mutex.RUnlock()
		if readErr != nil {
			return nil, readErr
		}
		if local == nil || local.Captured == 0 || len(local.Value) == 0 {
			return nil, ErrAccountManagedDataImportIncomplete
		}
		// Restart normal backup with the complete local directory. A prior
		// attempt may already have cleared the expired record's write baseline.
		index, err = account.OpenManagedIndex(snapshot.secret, snapshot.profile.AccountID, snapshot.network, local.Value)
		if err != nil {
			return nil, err
		}
		wallets := accountEntryMap(index)["wallets\x00"+AccountManagedDataGlobalScope]
		if wallets.Key == "" || wallets.Deleted {
			return nil, ErrAccountManagedDataImportIncomplete
		}
	}
	earlyReady := wasReady || (remoteIndex == nil && snapshot.profile.InitialBackupPending)
	needsRestore, err := p.primeAccountImports(index)
	if err != nil {
		return nil, err
	}
	catalog, err := p.accountManagedDataCatalog()
	if err != nil {
		return nil, err
	}
	if !needsRestore {
		// Original devices may back up their first local snapshots in the
		// background; missing remote scopes on a new device were marked above.
		if err := p.ensureAccountModules(catalog, index); err != nil {
			return nil, err
		}
	}

	return &accountBaseline{snapshot: snapshot, store: store, index: index, remoteIndex: remoteIndex, catalog: catalog,
		needsRestore: needsRestore, earlyReady: !needsRestore && earlyReady, wrapper: missingWrapper, finish: finish}, nil
}
