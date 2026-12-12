package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	db "github.com/sat20-labs/indexer/common"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

type accountHeightCounter struct {
	*rgb11MemoryDKVSHTTP
	count atomic.Int32
}

func (h *accountHeightCounter) SendGetRequest(url *URL) ([]byte, error) {
	if strings.HasSuffix(url.Path, "/btc/block/bestblockheight") {
		h.count.Add(1)
	}
	return h.rgb11MemoryDKVSHTTP.SendGetRequest(url)
}

func (h *accountHeightCounter) SendGetRequestContext(ctx context.Context, url *URL) ([]byte, error) {
	if strings.HasSuffix(url.Path, "/btc/block/bestblockheight") {
		h.count.Add(1)
	}
	return h.rgb11MemoryDKVSHTTP.SendGetRequestContext(ctx, url)
}

func (h *accountHeightCounter) SendDKVSPostContext(ctx context.Context, path string, body []byte) ([]byte, error) {
	if path == "/v3/dkvs/active/sync" {
		var request dkvs.ActiveSyncRequest
		if json.Unmarshal(body, &request) == nil && request.PageSize == 1 {
			h.count.Add(1)
			h.mu.Lock()
			err := h.bestHeightErr
			h.mu.Unlock()
			if err != nil {
				return nil, err
			}
		}
	}
	return h.rgb11MemoryDKVSHTTP.SendDKVSPostContext(ctx, path, body)
}

func TestAccountFreeConfirmationReadsHeightOnce(t *testing.T) {
	manager, remote, _ := newInactiveAccountGroup(t, accountRootWrapperTestMnemonic, "password")
	client, err := manager.dkvs.primaryClient()
	require.NoError(t, err)
	counter := &accountHeightCounter{rgb11MemoryDKVSHTTP: remote}
	manager.http = counter // storeFor also attaches this transport to the primary client
	client.Http = counter
	options, err := manager.GetStorageAvailability(context.Background())
	require.NoError(t, err)
	require.Len(t, options, 1)
	require.Zero(t, counter.count.Load())
	confirmed, err := manager.ConfirmStorage(context.Background(), options[0])
	require.NoError(t, err)
	require.Equal(t, "ready", confirmed.Status)
	require.EqualValues(t, 1, counter.count.Load())
	require.NoError(t, manager.CancelStorageSetup())
	remote.mu.Lock()
	remote.bestHeightErr = errors.New("malformed height response")
	remote.mu.Unlock()
	_, err = manager.ConfirmStorage(context.Background(), options[0])
	require.ErrorContains(t, err, "malformed height response")
	require.EqualValues(t, 2, counter.count.Load())
	_, err = manager.PendingAccountStorageAuthorization()
	require.ErrorIs(t, err, ErrAccountStorageAuthorizationMissing)
}

type accountOperationScanCounter struct {
	db.KVDB
	scans int
}

func (d *accountOperationScanCounter) BatchRead(prefix []byte, reverse bool, f func([]byte, []byte) error) error {
	d.scans++
	return d.KVDB.BatchRead(prefix, reverse, f)
}

func TestAccountAutopayViewReusesLogIndexAndObservesWrites(t *testing.T) {
	database := &accountOperationScanCounter{KVDB: newMemoryKVDB()}
	manager := &Manager{db: database}
	logs := NewOperationLogManager(database)
	find := func() *OperationLogRecord {
		t.Helper()
		record, err := manager.findAutopayLogForView("contract", "payer")
		require.NoError(t, err)
		return record
	}
	require.Nil(t, find())
	require.Nil(t, find())
	_, err := logs.Create(OperationLogCreate{Action: "other", Title: "unrelated wallet operation"})
	require.NoError(t, err)
	require.Nil(t, find())
	require.Equal(t, 1, database.scans)
	record, err := logs.Create(OperationLogCreate{Action: "account_autopay_fund", Title: "Fund", Parameters: map[string]string{
		"network": _chain, "payer": "payer", "contract": "contract",
	}})
	require.NoError(t, err)
	_, err = logs.Update(record.ID, OperationLogUpdate{Status: OperationLogPending, TxID: strings.Repeat("a", 64)})
	require.NoError(t, err)
	require.Equal(t, record.ID, find().ID)
	require.Equal(t, record.ID, find().ID)
	require.Equal(t, 2, database.scans)
	_, err = logs.Update(record.ID, OperationLogUpdate{Status: OperationLogSucceeded})
	require.NoError(t, err)
	require.Equal(t, OperationLogSucceeded, find().Status)
}

func TestAccountBackupReadyDoesNotQueueSync(t *testing.T) {
	old := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = old })
	manager, _, _, _ := accountTTLNoopFixture(t)
	m := manager.dkvs
	m.mu.Lock()
	delete(m.jobs, accountManagedStateJobID)
	delete(m.jobDue, accountManagedStateJobID)
	delete(m.jobDeadline, accountManagedStateJobID)
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, manager.WaitAccountBackup(ctx, "", ""))
	m.mu.Lock()
	queued := m.jobs[accountManagedStateJobID] != nil
	m.mu.Unlock()
	require.False(t, queued, "already confirmed backup must not wake full synchronization")
}

func TestAccountRootDiscoveryReturnsDerivedIdentity(t *testing.T) {
	manager, _, _, _ := newAccountGroup(t)
	expected, err := manager.ValidateMnemonic(accountRootWrapperTestMnemonic, "")
	require.NoError(t, err)
	id, err := manager.DiscoverAccountRootForImport(context.Background(), accountRootWrapperTestMnemonic, "password", true)
	require.ErrorIs(t, err, ErrRootAccountNotFound)
	require.Equal(t, expected.AccountID, id)
	require.True(t, manager.firstRootEmptyLocked())
}

func TestAccountWarmUnlockWithoutBackupDoesNotQueueSync(t *testing.T) {
	manager, _, _, _ := newAccountGroup(t)
	_, err := manager.ImportWallet(accountRootWrapperTestMnemonic, "password")
	require.NoError(t, err)
	_, err = manager.UnlockWallet("password")
	require.NoError(t, err)
	manager.dkvs.mu.Lock()
	queued := manager.dkvs.jobs[accountManagedStateJobID] != nil
	manager.dkvs.mu.Unlock()
	require.False(t, queued)
}

func TestAccountCreationReturnsBeforeRootDiscovery(t *testing.T) {
	old := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = old })
	manager := newAccountManagementAutoTestManager(t)
	remote := &blockedAccountConfigHTTP{
		rgb11MemoryDKVSHTTP: newRGB11MemoryDKVSHTTP(),
		started:             make(chan struct{}), release: make(chan struct{}),
	}
	configureRGB11DKVSTestManager(manager, remote)
	manager.actionMonitorRunning = true
	defer manager.StopDKVSSync()
	defer close(remote.release)
	created := make(chan error, 1)
	go func() {
		_, _, err := manager.CreateWallet("password")
		created <- err
	}()
	select {
	case <-remote.started:
	case <-time.After(5 * time.Second):
		t.Fatal("background root verification did not start")
	}
	select {
	case err := <-created:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("local wallet creation blocked on root verification")
	}
}
