package wallet

import (
	"context"
	"testing"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

type accountEchoTestProvider struct {
	*noopFinalProvider
	owner   *Manager
	notices []accountSyncNotice
}

func (p *accountEchoTestProvider) onAccountSync(notices []accountSyncNotice) {
	p.owner.mutex.Lock()
	defer p.owner.mutex.Unlock()
	for _, notice := range notices {
		if p.owner.accountNoticeCurrentLocked(notice) && p.owner.consumeAccountEchoLocked(&notice) {
			p.notices = append(p.notices, notice)
		}
	}
}

func TestAccountDKVSWatchImportsAndRecognizesExactReceiptWithoutSecondReceive(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	defer func() { _chain = oldChain }()
	manager, remote, store, _ := accountTTLNoopFixture(t)
	m := manager.dkvs
	key := accountWalletModuleKey(t, manager)
	root, err := manager.accountManagementRootWallet()
	require.NoError(t, err)
	binding, err := dkvsindexer.AccountMappingKey(GetChainParam().Name, root.GetAddress())
	require.NoError(t, err)
	require.NoError(t, m.ensureCurrentSubscription(store.client))

	// Drive one actual signed Watch receive but run its two queued jobs
	// explicitly, so the measured count excludes Watch group verification.
	m.mu.Lock()
	m.done = make(chan struct{})
	run := m.done
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.done = nil
		close(run)
		m.mu.Unlock()
	}()
	resetJobs := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		clear(m.jobs)
		clear(m.jobDue)
		clear(m.jobDeadline)
		clear(m.pendingNotifies)
		clear(m.pendingNotifyKeys)
		m.pendingAccountWatch = nil
		m.notifyQueued = false
	}
	finishWatch := func() {
		t.Helper()
		resetJobs()
		require.NoError(t, m.watchManagedActive(make(chan struct{}), make(chan struct{}), time.Now().Add(2*time.Second)))
		m.mu.Lock()
		view := m.pendingAccountWatch
		m.mu.Unlock()
		require.NotNil(t, view, "qualified Watch must hand off its verified view")
		remote.mu.Lock()
		remote.recordGets = make(map[string]int)
		before := remote.deltaCalls + remote.snapshotCalls
		remote.mu.Unlock()
		require.NoError(t, m.runPendingJobs(store))
		require.NoError(t, m.runPendingJobs(store))
		remote.mu.Lock()
		after := remote.deltaCalls + remote.snapshotCalls
		bindingGets := remote.recordGets[binding]
		remote.mu.Unlock()
		require.Equal(t, before, after, "the account job replayed the verified receive")
		require.Zero(t, bindingGets, "the account job re-read the same verified binding")
	}
	current, err := store.GetAuthoritative(key)
	require.NoError(t, err)
	state, err := account.OpenManagedState(manager.accountSecret, manager.accountProfile.AccountID, current.Value)
	require.NoError(t, err)
	defer func() {
		for _, wallet := range state.Wallets {
			zeroBytes(wallet.Secret)
		}
	}()
	state.Wallets[0].Name = "Remote catalog update"
	value, err := account.SealManagedState(manager.accountSecret, manager.accountProfile.AccountID, state, nil)
	require.NoError(t, err)
	record, err := newDKVSAccountSignedRecordWithFreeLocal(root, key, value,
		dkvsindexer.RecordOptions{Seq: current.Seq + 1, IssueHeight: current.IssueHeight, TTL: current.TTL})
	require.NoError(t, err)
	seed := NewSatsNetDKVSClient("http", "dkvs.test", "testnet", remote).WithWriteSigner(root)
	_, err = seed.PutRecord(record)
	require.NoError(t, err)
	finishWatch()
	require.Equal(t, "Remote catalog update", manager.GetWalletCatalog()[0].Name)

	// An own ACK is not a receive cursor. Watch must still install it,
	// but there is now no business update or second request to execute.
	require.NoError(t, manager.UpdateWalletName(manager.GetCurrentWalletId(), "Our own ACK"))
	require.NoError(t, manager.SyncAccountManagementState(context.Background()))
	finishWatch()
	local, err := manager.readAccountLocal(manager.accountProfile.AccountID, "wallets", AccountManagedDataGlobalScope)
	require.NoError(t, err)
	require.Equal(t, local.Generation, local.Confirmed)
	require.Equal(t, "Our own ACK", manager.GetWalletCatalog()[0].Name)

	t.Run("late verified own echo delivers once", func(t *testing.T) {
		var provider *accountEchoTestProvider
		manager, remote, store, _ := accountTTLWithSeed(t, func(manager *Manager, _ *rgb11MemoryDKVSHTTP) {
			provider = &accountEchoTestProvider{owner: manager, noopFinalProvider: &noopFinalProvider{
				db: manager.db, key: []byte("account-watch-echo-test/state"),
			}}
			require.NoError(t, manager.RegisterAccountManagedDataProvider(provider))
			stageNoopPayload(t, manager, provider.noopFinalProvider, []byte("initial"))
		})
		m := manager.dkvs
		m.mu.Lock()
		m.done = make(chan struct{})
		run := m.done
		m.mu.Unlock()
		t.Cleanup(func() {
			m.mu.Lock()
			m.done = nil
			close(run)
			m.mu.Unlock()
		})
		ctx := context.Background()
		require.NoError(t, m.ensureCurrentSubscription(store.client))
		require.NoError(t, m.watchManagedActive(make(chan struct{}), make(chan struct{}), time.Now().Add(2*time.Second)))
		provider.notices = nil

		stageNoopPayload(t, manager, provider.noopFinalProvider, []byte("local edit"))
		accountID := manager.accountProfile.AccountID
		scope := AccountManagedDataGlobalScope
		entry, err := accountEntry(manager.accountSecret, accountID, provider.ID(), scope)
		require.NoError(t, err)
		row, err := manager.readAccountLocal(accountID, provider.ID(), scope)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Less(t, row.Captured, row.Generation, "the ordinary pass must perform the first capture")
		before, err := store.getConfirmedVerified(entry.Key, dkvsindexer.RecordVerificationOptions{})
		require.NoError(t, err)
		require.NotNil(t, before)

		require.NoError(t, manager.SyncAccountManagementState(ctx))
		require.Empty(t, provider.notices, "a durable CAS is not a verified read of its receipt")
		row, err = manager.readAccountLocal(accountID, provider.ID(), scope)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.NotNil(t, row.Baseline)
		require.Equal(t, row.Generation, row.Captured)
		require.Equal(t, row.Generation, row.Confirmed)
		stillOld, err := store.getConfirmedVerified(entry.Key, dkvsindexer.RecordVerificationOptions{})
		require.NoError(t, err)
		require.Equal(t, before.Hash, stillOld.Hash)
		require.NotEqual(t, before.Hash, dkvsindexer.RecordHash(row.Baseline).String())

		require.NoError(t, m.watchManagedActive(make(chan struct{}), make(chan struct{}), time.Now().Add(2*time.Second)))
		watch := m.captureAccountWatchView(store.client, newDKVSReplicaStore(manager.db))
		require.NotNil(t, watch)
		copy := *store
		copy.accountWatch = watch
		cfgBefore, snapshotsBefore, deltasBefore := currentTransportCounts(remote)
		require.True(t, manager.accountWatchEcho(ctx, &copy, []string{entry.Key}))
		require.Len(t, provider.notices, 1)
		require.Equal(t, accountSyncAligned, provider.notices[0].outcome)
		require.Equal(t, scope, provider.notices[0].scope)
		require.True(t, manager.accountWatchEcho(ctx, &copy, []string{entry.Key}))
		require.Len(t, provider.notices, 1, "the same verified echo cannot relay twice")
		cfgAfter, snapshotsAfter, deltasAfter := currentTransportCounts(remote)
		require.Equal(t, cfgBefore, cfgAfter)
		require.Equal(t, snapshotsBefore, snapshotsAfter)
		require.Equal(t, deltasBefore, deltasAfter)
	})
}

func TestDKVSFutureJobDoesNotCountAsWork(t *testing.T) {
	m := newDKVSManager(&Manager{})
	m.scheduleAt("future", time.Now().Add(time.Hour), func(*dkvsStore) error {
		t.Fatal("future job executed")
		return nil
	})
	ran, err := m.runDueJobs(&dkvsStore{})
	require.NoError(t, err)
	require.False(t, ran)
	require.NotZero(t, m.nextJobDue())
}

// Account startup still performs the business/import checks, but does not
// fetch a second copy of a fully installed and qualified startup replica.
func TestAccountStartupConsumesVerifiedSubscriptionBaseline(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	manager, remote, store, _ := accountTTLNoopFixture(t)
	m := manager.dkvs
	manager.mutex.RLock()
	accountScope := manager.accountWriteScopeLocked()
	manager.mutex.RUnlock()
	m.markNotReady(accountScope)
	m.mu.Lock()
	m.done = make(chan struct{})
	run := m.done
	m.mu.Unlock()
	t.Cleanup(func() {
		m.mu.Lock()
		m.done = nil
		close(run)
		m.mu.Unlock()
	})
	require.NoError(t, m.ensureCurrentSubscription(store.client))

	view := m.captureAccountReplicaView(store.client, newDKVSReplicaStore(manager.db), true)
	require.NotNil(t, view)
	remote.mu.Lock()
	configs := remote.configCalls
	received := remote.snapshotCalls + remote.deltaCalls
	remote.mu.Unlock()
	require.NoError(t, manager.refreshAccountServiceFromWatch(context.Background(), false, view))
	require.True(t, m.scopeReady(accountScope))
	remote.mu.Lock()
	configsAfter := remote.configCalls
	receivedAfter := remote.snapshotCalls + remote.deltaCalls
	remote.mu.Unlock()
	require.Equal(t, configs, configsAfter)
	require.Equal(t, received, receivedAfter)
}

func TestAccountReplicaRequiresJointlyVerifiedCurrentVector(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	manager, remote, store, _ := accountTTLNoopFixture(t)
	m := manager.dkvs
	m.mu.Lock()
	m.done = make(chan struct{})
	run := m.done
	m.mu.Unlock()
	t.Cleanup(func() {
		m.mu.Lock()
		m.done = nil
		close(run)
		m.mu.Unlock()
	})
	replica := newDKVSReplicaStore(manager.db)
	capture := func() *accountWatchView { return m.captureAccountWatchView(store.client, replica) }
	require.Nil(t, capture(), "persistent rows from before the run are not joint receive evidence")
	require.NoError(t, m.ensureCurrentSubscription(store.client))
	first := capture()
	require.NotNil(t, first)

	key := accountWalletModuleKey(t, manager)
	prefix, err := dkvsindexer.CollectionPathForKey(key)
	require.NoError(t, err)
	require.Greater(t, len(first.parts), 1, "the tested targeted receive must leave at least one sibling")
	require.NoError(t, m.refreshRequestedPrefixes(context.Background(), store.client, []string{prefix}, false))
	unchanged := capture()
	require.NotNil(t, unchanged)
	require.Same(t, first.receive, unchanged.receive, "an unchanged targeted read preserves the original proof")

	current, err := store.GetAuthoritative(key)
	require.NoError(t, err)
	root, err := manager.accountManagementRootWallet()
	require.NoError(t, err)
	seed := NewSatsNetDKVSClient("http", "dkvs.test", "testnet", remote).WithWriteSigner(root)
	update := func(seq uint64) {
		t.Helper()
		record, err := newDKVSAccountSignedRecordWithFreeLocal(root, key, current.Value,
			dkvsindexer.RecordOptions{Seq: seq, IssueHeight: current.IssueHeight, TTL: current.TTL})
		require.NoError(t, err)
		_, err = seed.PutRecord(record)
		require.NoError(t, err)
	}
	update(current.Seq + 1)
	require.NoError(t, m.refreshRequestedPrefixes(context.Background(), store.client, []string{prefix}, false))
	require.False(t, unchanged.current(store))
	require.Nil(t, capture(), "locally consistent targeted cursor and state are not a jointly verified vector")

	require.NoError(t, m.ensureCurrentSubscription(store.client))
	full := capture()
	require.NotNil(t, full)
	update(current.Seq + 2)
	_, err = store.client.SyncActiveScope(context.Background(), replica, store.client.replicaNamespace,
		dkvsindexer.ActiveScope{Prefix: prefix}, false)
	require.NoError(t, err)
	require.False(t, full.current(store), "direct managed ActiveSync installs invalidate the same proof")
	require.Nil(t, capture())
}

func TestAccountOrdinarySyncReusesQuietVerifiedReplica(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	manager, remote, store, _ := accountTTLNoopFixture(t)
	m := manager.dkvs
	m.mu.Lock()
	m.done = make(chan struct{})
	run := m.done
	m.mu.Unlock()
	t.Cleanup(func() {
		m.mu.Lock()
		m.done = nil
		close(run)
		m.mu.Unlock()
	})
	require.NoError(t, m.ensureCurrentSubscription(store.client))
	view := m.captureAccountWatchView(store.client, newDKVSReplicaStore(manager.db))
	require.NotNil(t, view)
	key := accountWalletModuleKey(t, manager)
	missing := accountTestKey(t, manager, "account/unpublished-module")
	store.accountWatch = view
	store.prefetchModuleRecords([]account.ManagedEntry{{Key: key}, {Key: missing}})
	require.NotNil(t, store.moduleSnapshot[key])
	require.Contains(t, store.moduleSnapshot, missing)
	record, ok := store.watchModuleRecord(missing)
	require.True(t, ok)
	require.Nil(t, record)
	_, ok = store.watchRecords(missing)
	require.False(t, ok, "control readers still require a live record")

	_, snapshots, deltas := currentTransportCounts(remote)
	require.NoError(t, manager.SyncAccountManagementState(context.Background()))
	_, laterSnapshots, laterDeltas := currentTransportCounts(remote)
	require.Equal(t, snapshots+deltas, laterSnapshots+laterDeltas, "ordinary sync must not repeat the verified receive")

	m.markNotReady(m.sessionKey(store.client, "write"))
	_, ok = store.watchModuleRecord(missing)
	require.False(t, ok, "an invalidated session cannot prove an absent key")
	require.NoError(t, manager.SyncAccountManagementState(context.Background()))
	_, afterSnapshots, afterDeltas := currentTransportCounts(remote)
	require.Greater(t, afterSnapshots+afterDeltas, laterSnapshots+laterDeltas, "a lost write grant must still reconcile")
}
