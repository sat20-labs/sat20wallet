package wallet

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/account"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// The same business batch retains an explicit deletion intent. A missing Export
// item is never interpreted as a deletion.
func (p *Manager) stageAccountWalletDelete(batch indexer.WriteBatch, fingerprint string) error {
	if p.accountProfile == nil {
		return nil
	}
	values, err := p.listAccountLocal(p.accountProfile.AccountID)
	if err != nil {
		return err
	}
	for _, value := range values {
		parts := strings.Split(value.Scope, "/")
		if value.Provider == "account" || len(parts) != 3 || parts[1] != fingerprint || value.Deleted {
			continue
		}
		entry, err := accountEntry(p.accountSecret, value.AccountID, value.Provider, value.Scope)
		if err != nil {
			return err
		}
		value.Key, value.Codec, value.Deleted = entry.Key, entry.Codec, true
		if value.Generation == ^uint64(0) {
			return fmt.Errorf("account change counter overflow")
		}
		value.Generation++
		value.Captured = value.Generation
		value.LastError, value.Conflict, value.Restoring = "", false, false
		value.Value, value.ConflictValue = nil, nil
		if err := p.writeAccountLocal(batch, value); err != nil {
			return err
		}
	}
	return nil
}

func accountWalletHasScope(info *WalletInfo, network, scope string) bool {
	if info == nil || info.Wallet == nil {
		return false
	}
	parts := strings.Split(scope, "/")
	if len(parts) != 3 {
		return false
	}
	index, err := strconv.ParseUint(parts[2], 10, 32)
	if err != nil || index >= uint64(max(info.Accounts, 1)) {
		return false
	}
	candidate := AccountManagedDataScope{Network: network, WalletFingerprint: walletFingerprint(info.Wallet), AccountIndex: uint32(index)}
	return candidate.ID() == scope
}

// A successful local add owns a new instance. Its pending catalog mutation
// prevents an older remote tombstone from deleting the new empty module.
// Caller holds p.mutex.
func (p *Manager) pendingAccountScopeAdd(scope string) bool {
	if p.accountProfile == nil {
		return false
	}
	parts := strings.Split(scope, "/")
	if len(parts) != 3 {
		return false
	}
	info := p.walletInfoByFingerprintLocked(parts[1])
	if !accountWalletHasScope(info, p.cfg.Chain, scope) {
		return false
	}
	index, _ := strconv.ParseUint(parts[2], 10, 32)
	for i := len(p.accountProfile.Pending) - 1; i >= 0; i-- {
		mutation := p.accountProfile.Pending[i]
		if mutation.Fingerprint != parts[1] || mutation.WalletID != info.Id {
			continue
		}
		switch mutation.Type {
		case accountMutationDeleteWallet:
			return false
		case accountMutationAddWallet:
			return true
		case accountMutationEnsureAccount:
			if uint64(mutation.Account) == index {
				return true
			}
		}
	}
	return false
}

// Initialize only the newly created local scopes. The old data is gone; the
// existing receipt counters and CAS baseline remain solely for reconciliation.
func (p *Manager) stageNewWalletScopes(batch indexer.WriteBatch, candidate *WalletInfo, first int) error {
	if p.accountProfile == nil || first >= max(candidate.Accounts, 1) {
		return nil
	}
	for index := first; index < max(candidate.Accounts, 1); index++ {
		scope := AccountManagedDataScope{Network: p.cfg.Chain,
			WalletFingerprint: walletFingerprint(candidate.Wallet), AccountIndex: uint32(index)}.ID()
		entry, err := accountEntry(p.accountSecret, p.accountProfile.AccountID, rgb11AccountManagedProviderID, scope)
		if err != nil {
			return err
		}
		value, err := p.readAccountLocal(p.accountProfile.AccountID, entry.Provider, scope)
		if err != nil {
			return err
		}
		if value == nil {
			value = &accountLocalKV{Version: 1, AccountID: p.accountProfile.AccountID,
				Network: p.cfg.Chain, Provider: entry.Provider, Scope: scope}
		}
		if value.Generation == ^uint64(0) {
			return fmt.Errorf("account change counter overflow")
		}
		value.Generation++
		value.Key, value.Codec = entry.Key, entry.Codec
		value.Value, value.ConflictValue = nil, nil
		value.Deleted, value.Restoring, value.Conflict = false, false, false
		value.LastError = ""
		if err := p.writeAccountLocal(batch, value); err != nil {
			return err
		}
	}
	key, err := account.ManagedIndexKey(p.accountProfile.AccountID)
	if err != nil {
		return err
	}
	value, err := p.readAccountLocal(p.accountProfile.AccountID, "account", key)
	if err != nil {
		return err
	}
	if value == nil {
		value = &accountLocalKV{Version: 1, AccountID: p.accountProfile.AccountID, Network: p.cfg.Chain,
			Provider: "account", Scope: key, Key: key, Codec: "v1"}
	}
	if value.Generation == ^uint64(0) {
		return fmt.Errorf("account change counter overflow")
	}
	value.Generation++
	if len(value.Value) != 0 {
		value.Captured = value.Generation
	}
	return p.writeAccountLocal(batch, value)
}

// Caller holds the profile gate. Only an acknowledged or received directory,
// never its unconfirmed local overlay, establishes a remote deletion fact.
func (p *Manager) confirmedAccountEntries() (map[string]account.ManagedEntry, error) {
	key, err := account.ManagedIndexKey(p.accountProfile.AccountID)
	if err != nil {
		return nil, err
	}
	value, err := p.readAccountLocal(p.accountProfile.AccountID, "account", key)
	if err != nil {
		return nil, err
	}
	return p.confirmedAccountEntriesFrom(value)
}

// Caller holds the profile gate. The supplied row is from the same account
// and is either a direct read or part of one validated local account scan.
func (p *Manager) confirmedAccountEntriesFrom(value *accountLocalKV) (map[string]account.ManagedEntry, error) {
	if value == nil || value.Baseline == nil {
		return nil, nil
	}
	index, err := account.OpenManagedIndex(p.accountSecret, p.accountProfile.AccountID, p.cfg.Chain, value.Baseline.Value)
	if err != nil {
		return nil, err
	}
	return accountEntryMap(index), nil
}

// The local account scan has already validated the exact account row keys.
func (p *Manager) confirmedAccountEntriesFromRows(values []*accountLocalKV) (map[string]account.ManagedEntry, error) {
	key, err := account.ManagedIndexKey(p.accountProfile.AccountID)
	if err != nil {
		return nil, err
	}
	for _, value := range values {
		if value.Provider == "account" && value.Scope == key {
			return p.confirmedAccountEntriesFrom(value)
		}
	}
	return nil, nil
}

func accountDeleteConfirmed(value *accountLocalKV, entries map[string]account.ManagedEntry) bool {
	entry, found := entries[value.Provider+"\x00"+value.Scope]
	return value.Provider != "account" && value.Deleted && found && entry.Deleted &&
		entry.Key == value.Key && entry.Codec == value.Codec
}

func accountLocalDeleteSettled(value *accountLocalKV) bool {
	return value != nil && value.Deleted && value.Generation != 0 &&
		value.Generation == value.Captured && value.Generation == value.Confirmed &&
		!value.Restoring && !value.Conflict && value.LastError == "" &&
		len(value.Value) == 0 && len(value.ConflictValue) == 0 &&
		(value.Baseline == nil || value.Baseline.Key == value.Key && dkvsindexer.IsTombstone(value.Baseline.Flags))
}

// An acknowledged directory tombstone is not proof that its blob was
// reclaimed. A settled local receipt and absence in the current, verified
// replica together let maintenance leave the tombstone alone. A stale view,
// ACK ahead of the installed cursor, or a newly present blob must not skip it.
// This check never issues a network request or changes stored data.
func (s *dkvsStore) accountDeletionComplete(value *accountLocalKV, entries map[string]account.ManagedEntry) bool {
	if !accountLocalDeleteSettled(value) || !accountDeleteConfirmed(value, entries) ||
		s == nil || s.manager == nil || s.client == nil {
		return false
	}
	keys := []string{value.Key}
	if s.manager.requireOnlineGroup(s.client, keys) != nil {
		return false
	}
	version, err := s.accountControlVersion(value.Key)
	if err != nil || version.meta == nil || version.ack > version.meta.Generation {
		return false
	}
	s.client.endpointMu.RLock()
	endpoint := s.client.endpointID
	s.client.endpointMu.RUnlock()
	if version.meta.EndpointID != endpoint {
		return false
	}
	replica := newDKVSReplicaStore(s.manager.owner.db)
	records, err := replica.ReadSnapshot(s.client.replicaNamespace, keys)
	if err != nil || records[value.Key] != nil {
		return false
	}
	current, err := s.accountControlVersion(value.Key)
	return err == nil && version.matches(current) && s.manager.requireOnlineGroup(s.client, keys) == nil
}

// Caller holds p.mutex and has already pinned the account profile. Most
// accounts have no deletion receipt and do not need to open the directory.
func (p *Manager) confirmedAccountDeletions(values []*accountLocalKV) map[string]account.ManagedEntry {
	for _, value := range values {
		if accountLocalDeleteSettled(value) {
			entries, _ := p.confirmedAccountEntries()
			return entries
		}
	}
	return nil
}

// Physical reclamation is a separate task in the existing worker. Its durable
// intent is the directory tombstone; normal sync retries incomplete cleanup on reopen.
func (p *Manager) scheduleAccountCleanup() {
	if p == nil || p.dkvs == nil {
		return
	}
	p.dkvs.schedule("account-module-cleanup", func(_ *dkvsStore) error {
		err := p.runAccountOperation(nil, func() error {
			p.mutex.Lock()
			snapshot, _, err := p.captureAccountManagementSyncSnapshotBaseLocked()
			p.mutex.Unlock()
			if err != nil || snapshot == nil {
				return err
			}
			defer zeroBytes(snapshot.secret)
			store, err := p.accountDKVSStore()
			if err != nil {
				return err
			}
			return p.cleanAccountDeleted(store, snapshot)
		})
		if p.dkvs != nil {
			p.dkvs.notifyStatusCallback()
		}
		if err != nil {
			Log.Debugf("account blob cleanup pending: manager=%d error_code=%s", p.debugID, dkvsSyncErrorCode(err))
			// Retain this job on the worker's existing retry delay, without
			// reporting a failed account backup or withdrawing its write grant.
			return fmt.Errorf("%w: account blob cleanup pending", errDKVSJobDeferred)
		}
		return nil
	})
}

// Only a confirmed directory tombstone authorizes data cleanup. The local
// directory and tombstone remain available for later TTL re-publication.
func (p *Manager) cleanAccountDeleted(store *dkvsStore, snapshot *accountManagementSyncSnapshot) error {
	key, err := account.ManagedIndexKey(snapshot.profile.AccountID)
	if err != nil {
		return err
	}
	p.mutex.RLock()
	local, err := p.readAccountLocal(snapshot.profile.AccountID, "account", key)
	p.mutex.RUnlock()
	if err != nil {
		return err
	}
	if local == nil || local.Baseline == nil {
		return nil
	}
	index, err := account.OpenManagedIndex(snapshot.secret, snapshot.profile.AccountID, snapshot.network, local.Baseline.Value)
	if err != nil {
		return err
	}
	entries := accountEntryMap(index)
	for _, entry := range index.Entries {
		if !entry.Deleted {
			continue
		}
		p.mutex.RLock()
		before, readErr := p.readAccountLocal(snapshot.profile.AccountID, entry.Provider, entry.Scope)
		p.mutex.RUnlock()
		if readErr != nil {
			return readErr
		}
		// Cleanup only reclaims an already adopted local deletion. It must
		// never recreate that intent from an older directory snapshot.
		if before == nil || !before.Deleted {
			continue
		}
		if store.accountDeletionComplete(before, entries) {
			continue
		}
		if err := store.rememberAccountModule(snapshot.secret, snapshot.profile.AccountID, entry); err != nil {
			return err
		}
		if err := store.WaitReady(entry.Key); err != nil {
			return err
		}
		if err := store.SyncCurrent(entry.Key); err != nil {
			return err
		}
		remote, err := store.Get(entry.Key)
		if err != nil && !errors.Is(err, ErrDKVSRecordNotFound) {
			return err
		}
		p.mutex.Lock()
		value, readErr := p.readAccountLocal(snapshot.profile.AccountID, entry.Provider, entry.Scope)
		if readErr == nil && (value == nil || !value.Deleted || value.Generation != before.Generation) {
			p.mutex.Unlock()
			continue
		}
		if readErr == nil && remote == nil {
			value.Deleted, value.Value, value.Baseline = true, nil, nil
			value.Captured = value.Generation
			value.Confirmed, value.LastError = value.Generation, ""
			value.Restoring, value.Conflict, value.ConflictValue = false, false, nil
			readErr = p.writeAccountLocal(nil, value)
		}
		if readErr == nil && remote != nil {
			value.Deleted, value.Captured = true, value.Generation
			value.LastError, value.Restoring, value.Conflict = "", false, false
			readErr = p.writeAccountLocal(nil, value)
		}
		p.mutex.Unlock()
		if readErr != nil {
			return readErr
		}
		if remote == nil {
			continue
		}
		value.Deleted, value.Captured = true, value.Generation
		value, err = p.setAccountBaseline(value, remote)
		if err != nil {
			return err
		}
		if err := p.publishAccountValue(store, value, snapshot.root, snapshot.profile); err != nil {
			return err
		}
	}
	return nil
}
