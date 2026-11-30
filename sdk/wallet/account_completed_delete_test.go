package wallet

import (
	"context"
	"testing"

	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

func TestAccountCompletedDeleteSkipsMaintenance(t *testing.T) {
	nativeChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = nativeChain })

	var childID int64
	manager, remote, store, _ := accountTTLWithSeed(t, func(owner *Manager, _ *rgb11MemoryDKVSHTTP) {
		var err error
		childID, _, err = owner.CreateWallet("password")
		require.NoError(t, err)
	})
	catalog, err := manager.accountManagedDataCatalog()
	require.NoError(t, err)
	var scope string
	for _, item := range catalog.Scopes {
		if item.WalletID == childID {
			scope = item.ID()
		}
	}
	require.NotEmpty(t, scope)
	entry, err := accountEntry(manager.accountSecret, catalog.AccountID, rgb11AccountManagedProviderID, scope)
	require.NoError(t, err)
	original, err := store.GetAuthoritative(entry.Key)
	require.NoError(t, err)
	require.NotNil(t, original)

	require.NoError(t, manager.DeleteWallet(childID))
	require.NoError(t, manager.SyncAccountManagementState(context.Background()))
	m := manager.dkvs
	m.mu.Lock()
	cleanup := m.jobs["account-module-cleanup"]
	delete(m.jobs, "account-module-cleanup")
	m.mu.Unlock()
	require.NotNil(t, cleanup, "the first, incomplete deletion must still be cleaned")
	require.NoError(t, cleanup(store))
	require.NoError(t, m.ensureCurrentSubscription(store.client))

	manager.mutex.RLock()
	row, rowErr := manager.readAccountLocal(catalog.AccountID, entry.Provider, entry.Scope)
	entries, entriesErr := manager.confirmedAccountEntries()
	snapshot, _, snapshotErr := manager.captureAccountManagementSyncSnapshotBaseLocked()
	manager.mutex.RUnlock()
	require.NoError(t, rowErr)
	require.NoError(t, entriesErr)
	require.NoError(t, snapshotErr)
	require.NotNil(t, snapshot)
	defer zeroBytes(snapshot.secret)
	require.True(t, store.accountDeletionComplete(row, entries), "the confirmed deletion and installed absence should be reusable")
	require.NotNil(t, row.Baseline)
	require.True(t, dkvsindexer.IsTombstone(row.Baseline.Flags))

	copy := *store
	config, err := remote.DKVSClientConfig()
	require.NoError(t, err)
	remote.mu.Lock()
	remote.recordGets = make(map[string]int)
	remote.mu.Unlock()
	height, known := m.verificationHeight()
	require.True(t, known)
	copy.accountRenewal = &accountRenewalEndpoint{manager: m, client: store.client, config: config, height: height}
	counts := func() (receives, reads int, generation uint64) {
		remote.mu.Lock()
		defer remote.mu.Unlock()
		return remote.deltaCalls + remote.snapshotCalls, remote.readCalls + remote.recordGets[entry.Key], remote.generations[entry.Key]
	}
	receives, reads, generation := counts()
	require.NoError(t, manager.cleanAccountDeleted(store, snapshot))
	require.NoError(t, manager.renewAccountCache(&copy, snapshot, nil),
		"a completed deletion must not force full timed account synchronization")
	currentReceives, currentReads, currentGeneration := counts()
	require.Equal(t, receives, currentReceives, "no additional receive for a completed deletion")
	require.Equal(t, reads, currentReads, "no direct remote read for a completed deletion")
	require.Equal(t, generation, currentGeneration, "no new tombstone or renewal for the deleted blob")
	require.NoError(t, manager.SyncAccountManagementState(context.Background()))
	m.mu.Lock()
	scheduled := m.jobs["account-module-cleanup"] != nil
	m.mu.Unlock()
	require.False(t, scheduled, "a normal sync must not requeue cleanup of a completed deletion")

	// A later installed record on this key is not covered by the old
	// deletion receipt. Retain full reconciliation and cleanup for it.
	root, err := manager.accountManagementRootWallet()
	require.NoError(t, err)
	record, err := newDKVSAccountSignedRecordWithFreeLocal(root, entry.Key, original.Value, dkvsindexer.RecordOptions{
		Seq: 1, IssueHeight: original.IssueHeight, TTL: original.TTL,
	})
	require.NoError(t, err)
	seed := NewSatsNetDKVSClient("http", "dkvs.test", "testnet", remote).WithWriteSigner(root)
	_, err = seed.PutRecord(record)
	require.NoError(t, err)
	require.NoError(t, m.ensureCurrentSubscription(store.client))
	require.False(t, store.accountDeletionComplete(row, entries), "an installed new record is not a completed deletion")
	require.ErrorIs(t, manager.renewAccountCache(&copy, snapshot, nil), errAccountRenewalFullSync)
	require.NoError(t, manager.cleanAccountDeleted(store, snapshot))
	require.NoError(t, m.ensureCurrentSubscription(store.client))
	row, err = manager.readAccountLocal(catalog.AccountID, entry.Provider, entry.Scope)
	require.NoError(t, err)
	require.True(t, store.accountDeletionComplete(row, entries), "the new live record must be reclaimed")
}
