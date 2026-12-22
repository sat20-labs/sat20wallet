package wallet

import (
	"bytes"
	"errors"
	"sort"
	"sync"
	"testing"

	db "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

type memoryKVDB struct {
	mu   sync.RWMutex
	data map[string][]byte
}

type memoryKVPair struct {
	key   []byte
	value []byte
}

type statusTipClient struct {
	IndexerRPCClient
	syncHeight     int
	syncCalls      int
	blockHashCalls int
}

func (c *statusTipClient) GetSyncHeight() int {
	c.syncCalls++
	return c.syncHeight
}

func (c *statusTipClient) GetBlockHash(_ int) (string, error) {
	c.blockHashCalls++
	return "hash", nil
}

func newMemoryKVDB() *memoryKVDB {
	return &memoryKVDB{data: make(map[string][]byte)}
}

func (m *memoryKVDB) DropAll() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data = make(map[string][]byte)
	return nil
}

func (m *memoryKVDB) DropPrefix(prefix []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.data {
		if bytes.HasPrefix([]byte(key), prefix) {
			delete(m.data, key)
		}
	}
	return nil
}

func (m *memoryKVDB) Read(key []byte) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	value, ok := m.data[string(key)]
	if !ok {
		return nil, db.ErrKeyNotFound
	}
	return append([]byte(nil), value...), nil
}

func (m *memoryKVDB) Write(key, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[string(key)] = append([]byte(nil), value...)
	return nil
}

func (m *memoryKVDB) Delete(key []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, string(key))
	return nil
}

func (m *memoryKVDB) Close() error { return nil }

// The in-memory batch stages all operations until its locked Flush.
func (m *memoryKVDB) NewAtomicWriteBatch() db.WriteBatch { return m.NewWriteBatch() }

func (m *memoryKVDB) NewWriteBatch() db.WriteBatch {
	return &memoryWriteBatch{db: m}
}

func (m *memoryKVDB) Scan(options db.ScanOptions, r func(k, v []byte) error) error {
	m.mu.RLock()
	entries := make([]memoryKVPair, 0, len(m.data))
	for key, value := range m.data {
		keyBytes := []byte(key)
		if len(options.Prefix) > 0 && !bytes.HasPrefix(keyBytes, options.Prefix) {
			continue
		}
		entries = append(entries, memoryKVPair{
			key:   append([]byte(nil), keyBytes...),
			value: append([]byte(nil), value...),
		})
	}
	m.mu.RUnlock()

	sort.Slice(entries, func(i, j int) bool {
		return bytes.Compare(entries[i].key, entries[j].key) < 0
	})

	count := 0
	visit := func(entry memoryKVPair) (bool, error) {
		if len(options.Start) > 0 {
			cmp := bytes.Compare(entry.key, options.Start)
			if (!options.Reverse && (cmp < 0 || (cmp == 0 && !options.StartInclusive))) ||
				(options.Reverse && (cmp > 0 || (cmp == 0 && !options.StartInclusive))) {
				return false, nil
			}
		}

		key := entry.key
		if options.CopyKey {
			key = append([]byte(nil), key...)
		}
		var value []byte
		if !options.KeysOnly {
			value = entry.value
			if options.CopyValue {
				value = append([]byte(nil), value...)
			}
		}
		err := r(key, value)
		if err != nil {
			if errors.Is(err, db.ErrStopScan) {
				return true, nil
			}
			return false, err
		}
		count++
		return options.Limit > 0 && count >= options.Limit, nil
	}

	if options.Reverse {
		for i := len(entries) - 1; i >= 0; i-- {
			stop, err := visit(entries[i])
			if err != nil || stop {
				return err
			}
		}
		return nil
	}
	for i := range entries {
		stop, err := visit(entries[i])
		if err != nil || stop {
			return err
		}
	}
	return nil
}

func (m *memoryKVDB) BatchRead(prefix []byte, reverse bool, r func(k, v []byte) error) error {
	m.mu.RLock()
	keys := make([]string, 0, len(m.data))
	for key := range m.data {
		if bytes.HasPrefix([]byte(key), prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if reverse {
		for i, j := 0, len(keys)-1; i < j; i, j = i+1, j-1 {
			keys[i], keys[j] = keys[j], keys[i]
		}
	}
	values := make(map[string][]byte, len(keys))
	for _, key := range keys {
		values[key] = append([]byte(nil), m.data[key]...)
	}
	m.mu.RUnlock()

	for _, key := range keys {
		if err := r([]byte(key), values[key]); err != nil {
			return err
		}
	}
	return nil
}

func (m *memoryKVDB) BatchReadV2(prefix, seekKey []byte, reverse bool, r func(k, v []byte) error) error {
	return m.BatchRead(prefix, reverse, r)
}

func (m *memoryKVDB) View(fn func(db.ReadBatch) error) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return fn(memoryReadBatch{data: m.data})
}

type memoryReadBatch struct {
	data map[string][]byte
}

func (b memoryReadBatch) Get(key []byte) ([]byte, error) {
	value, ok := b.data[string(key)]
	if !ok {
		return nil, db.ErrKeyNotFound
	}
	return append([]byte(nil), value...), nil
}

func (b memoryReadBatch) GetRef(key []byte) ([]byte, error) {
	value, ok := b.data[string(key)]
	if !ok {
		return nil, db.ErrKeyNotFound
	}
	return value, nil
}

type memoryWriteBatch struct {
	db      *memoryKVDB
	puts    map[string][]byte
	deletes []string
}

func (b *memoryWriteBatch) Put(key, value []byte) error {
	if b.puts == nil {
		b.puts = make(map[string][]byte)
	}
	b.puts[string(key)] = append([]byte(nil), value...)
	return nil
}

func (b *memoryWriteBatch) Delete(key []byte) error {
	b.deletes = append(b.deletes, string(key))
	return nil
}

func (b *memoryWriteBatch) Flush() error {
	b.db.mu.Lock()
	defer b.db.mu.Unlock()
	for _, key := range b.deletes {
		delete(b.db.data, key)
	}
	for key, value := range b.puts {
		b.db.data[key] = append([]byte(nil), value...)
	}
	return nil
}

func (b *memoryWriteBatch) Close() {}

func TestLoadStatusRequiresWalletSelection(t *testing.T) {
	kv := newMemoryKVDB()
	if err := saveWallet(kv, &WalletInDB{Id: 7, Accounts: 1}); err != nil {
		t.Fatal(err)
	}
	legacyKey := []byte(legacySTPStatusDBKey())
	legacy, err := encodeStatusToBytes(&Status{DBver: "0.1.2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := kv.Write(legacyKey, legacy); err != nil {
		t.Fatal(err)
	}

	manager := &Manager{db: kv}
	status, err := manager.loadStatus()
	if status != nil || err == nil || err.Error() != "wallet selection is missing for an existing wallet" {
		t.Fatalf("load without wallet selection: status=%+v err=%v", status, err)
	}
	if _, err := kv.Read([]byte(DB_KEY_STATUS)); !errors.Is(err, db.ErrKeyNotFound) {
		t.Fatalf("unexpected wallet-status read after rejection: %v", err)
	}
	if saved, err := kv.Read(legacyKey); err != nil || !bytes.Equal(saved, legacy) {
		t.Fatalf("legacy status changed after rejection: %v", err)
	}
}

func TestLoadStatusKeepsCurrentWalletStatus(t *testing.T) {
	kv := newMemoryKVDB()
	wallet := &WalletInDB{Id: 42, Accounts: 4}
	if err := saveWallet(kv, wallet); err != nil {
		t.Fatal(err)
	}

	current := newDefaultStatus()
	current.TotalWallet = 1
	current.CurrentWallet = wallet.Id
	current.CurrentAccount = 3
	current.SyncHeightL1 = 123
	current.SyncHeightL2 = 456
	currentBuf, err := encodeStatusToBytes(current)
	if err != nil {
		t.Fatal(err)
	}
	if err := kv.Write([]byte(DB_KEY_STATUS), currentBuf); err != nil {
		t.Fatal(err)
	}
	legacyKey := []byte(legacySTPStatusDBKey())
	legacy := []byte("invalid legacy status")
	if err := kv.Write(legacyKey, legacy); err != nil {
		t.Fatal(err)
	}

	manager := &Manager{db: kv}
	status, err := manager.loadStatus()
	if err != nil {
		t.Fatal(err)
	}
	if status == nil || status.DBver != current.DBver || status.CurrentWallet != current.CurrentWallet ||
		status.CurrentAccount != current.CurrentAccount || status.TotalWallet != current.TotalWallet ||
		status.SyncHeightL1 != current.SyncHeightL1 || status.SyncHeightL2 != current.SyncHeightL2 {
		t.Fatalf("load did not preserve the current wallet status: %+v", status)
	}
	if saved, err := kv.Read([]byte(DB_KEY_STATUS)); err != nil || !bytes.Equal(saved, currentBuf) {
		t.Fatalf("complete wallet-status was rewritten on load: %v", err)
	}
	if err := manager.SaveStatus(); err != nil {
		t.Fatal(err)
	}
	if saved, err := kv.Read(legacyKey); err != nil || !bytes.Equal(saved, legacy) {
		t.Fatalf("legacy status changed after saving current status: %v", err)
	}
}

func TestLoadStatusRejectsOrphanLegacyStatus(t *testing.T) {
	kv := newMemoryKVDB()
	legacy := &Status{
		SyncHeight:     900321,
		SyncHeightL2:   3600,
		BlockHashMapL1: map[int]string{900321: "legacy-l1"},
		BlockHashMapL2: map[int]string{3600: "legacy-l2"},
	}
	buf, err := encodeStatusToBytes(legacy)
	if err != nil {
		t.Fatal(err)
	}
	legacyKey := []byte(legacySTPStatusDBKey())
	if err := kv.Write(legacyKey, buf); err != nil {
		t.Fatal(err)
	}

	manager := &Manager{db: kv}
	status, err := manager.loadStatus()
	if status != nil || err == nil || err.Error() != "legacy STP status exists without wallet-status" {
		t.Fatalf("load with orphan legacy status: status=%+v err=%v", status, err)
	}
	status = LoadStatusFromDB(kv)
	if status.SyncHeightL1 != legacy.SyncHeight {
		t.Fatalf("read-only legacy L1 height: got %d want %d",
			status.SyncHeightL1, legacy.SyncHeight)
	}
	if _, err := kv.Read([]byte(DB_KEY_STATUS)); !errors.Is(err, db.ErrKeyNotFound) {
		t.Fatalf("unexpected wallet-status read after legacy lookup: %v", err)
	}
	if saved, err := kv.Read(legacyKey); err != nil || !bytes.Equal(saved, buf) {
		t.Fatalf("legacy status changed after lookup: %v", err)
	}
}

func TestLoadStatusNormalizesEmptyWalletStatusHeights(t *testing.T) {
	kv := newMemoryKVDB()
	current := &Status{}
	buf, err := encodeStatusToBytes(current)
	if err != nil {
		t.Fatal(err)
	}
	if err := kv.Write([]byte(DB_KEY_STATUS), buf); err != nil {
		t.Fatal(err)
	}

	status, loaded, err := readStatusFromDB(kv, DB_KEY_STATUS)
	if err != nil || !loaded {
		t.Fatalf("read wallet-status: loaded=%v err=%v", loaded, err)
	}
	if status.SyncHeight != -1 || status.SyncHeightL1 != -1 || status.SyncHeightL2 != -1 {
		t.Fatalf("empty status heights not normalized: got sync=%d l1=%d l2=%d",
			status.SyncHeight, status.SyncHeightL1, status.SyncHeightL2)
	}
}

func TestLoadStatusReportsMissingPersistentStatus(t *testing.T) {
	kv := newMemoryKVDB()
	status, loaded, err := readStatusFromDB(kv, DB_KEY_STATUS)
	if err != nil {
		t.Fatal(err)
	}
	if loaded || status != nil {
		t.Fatal("empty database reported persistent status")
	}
	status = LoadStatusFromDB(kv)
	if status.SyncHeight != -1 || status.SyncHeightL1 != -1 || status.SyncHeightL2 != -1 {
		t.Fatalf("default status heights not initialized as missing: got sync=%d l1=%d l2=%d",
			status.SyncHeight, status.SyncHeightL1, status.SyncHeightL2)
	}
}

func TestLoadStatusNeverQueriesIndexerTips(t *testing.T) {
	oldTesting := ENABLE_TESTING
	ENABLE_TESTING = true
	defer func() { ENABLE_TESTING = oldTesting }()

	l1 := &statusTipClient{syncHeight: 200}
	l2 := &statusTipClient{syncHeight: 100}
	l1Manager := NewIndexerRPCClientMgr()
	l1Manager.Set(l1)
	l2Manager := NewIndexerRPCClientMgr()
	l2Manager.Set(l2)

	kv := newMemoryKVDB()
	manager := &Manager{
		db:              kv,
		l1IndexerClient: l1Manager,
		l2IndexerClient: l2Manager,
	}
	status, err := manager.loadStatus()
	if err != nil {
		t.Fatal(err)
	}

	if l1.syncCalls != 0 || l1.blockHashCalls != 0 ||
		l2.syncCalls != 0 || l2.blockHashCalls != 0 {
		t.Fatalf("local status load queried indexer tips: l1 sync=%d hash=%d, l2 sync=%d hash=%d",
			l1.syncCalls, l1.blockHashCalls, l2.syncCalls, l2.blockHashCalls)
	}
	if status.SyncHeight != -1 || status.SyncHeightL1 != -1 || status.SyncHeightL2 != -1 {
		t.Fatalf("testing mode initialized status heights: sync=%d l1=%d l2=%d",
			status.SyncHeight, status.SyncHeightL1, status.SyncHeightL2)
	}
	if _, loaded, err := readStatusFromDB(kv, DB_KEY_STATUS); err != nil || !loaded {
		t.Fatal("default status was not persisted")
	}
}

func TestLoadStatusResetsChainStateWithoutNetwork(t *testing.T) {
	oldTesting := ENABLE_TESTING
	oldChain := _chain
	ENABLE_TESTING = false
	_chain = "testnet"
	defer func() {
		ENABLE_TESTING = oldTesting
		_chain = oldChain
	}()

	kv := newMemoryKVDB()
	mainnetStatus := &Status{
		CurrentChain:   "mainnet",
		SyncHeight:     700000,
		SyncHeightL1:   700000,
		SyncHeightL2:   39794,
		BlockHashMapL1: map[int]string{700000: "mainnet-l1"},
		BlockHashMapL2: map[int]string{39794: "mainnet-l2"},
	}
	normalizeStatus(mainnetStatus)
	if err := saveStatusToDB(kv, mainnetStatus); err != nil {
		t.Fatal(err)
	}

	l1 := &statusTipClient{syncHeight: 300}
	l2 := &statusTipClient{syncHeight: 3445}
	l1Manager := NewIndexerRPCClientMgr()
	l1Manager.Set(l1)
	l2Manager := NewIndexerRPCClientMgr()
	l2Manager.Set(l2)
	manager := &Manager{
		cfg:             &common.Config{Chain: "testnet"},
		db:              kv,
		l1IndexerClient: l1Manager,
		l2IndexerClient: l2Manager,
	}

	status, err := manager.loadStatus()
	if err != nil {
		t.Fatal(err)
	}
	if status.CurrentChain != "testnet" || status.SyncHeightL1 != -1 ||
		status.SyncHeightL2 != -1 || status.SyncHeight != -1 {
		t.Fatalf("chain status was not reset for background initialization: %+v", status)
	}
	if _, ok := status.BlockHashMapL1[700000]; ok {
		t.Fatalf("mainnet L1 hash survived chain reset: %+v", status.BlockHashMapL1)
	}
	if _, ok := status.BlockHashMapL2[39794]; ok {
		t.Fatalf("mainnet L2 hash survived chain reset: %+v", status.BlockHashMapL2)
	}
	if l1.syncCalls != 0 || l1.blockHashCalls != 0 ||
		l2.syncCalls != 0 || l2.blockHashCalls != 0 {
		t.Fatalf("chain reset queried indexers synchronously: l1 sync=%d hash=%d, l2 sync=%d hash=%d",
			l1.syncCalls, l1.blockHashCalls, l2.syncCalls, l2.blockHashCalls)
	}
}

func TestInitialStatusBlockHashWindowByChain(t *testing.T) {
	tests := []struct {
		name  string
		chain string
		l1    bool
		want  int
	}{
		{name: "bitcoin mainnet", chain: "mainnet", l1: true, want: 7},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := initialStatusBlockHashWindow(test.chain, test.l1); got != test.want {
				t.Fatalf("unexpected block hash window: got %d want %d", got, test.want)
			}
		})
	}
}

func TestBootstrapStatusTipsUsesChainSpecificWindows(t *testing.T) {
	kv := newMemoryKVDB()
	manager := &Manager{
		db:     kv,
		status: newDefaultStatus(),
	}
	manager.status.CurrentChain = "testnet"
	manager.statusBootstrapGeneration = 1

	client := &statusTipClient{syncHeight: 300}
	manager.bootstrapStatusTip(1, "testnet", true, client)
	if client.syncCalls != 1 || client.blockHashCalls != 1 || len(manager.status.BlockHashMapL1) != 1 || manager.status.BlockHashMapL1[300] != "hash" {
		t.Errorf("client bootstrap: sync=%d hashes=%d", client.syncCalls, client.blockHashCalls)
	}

	manager.cfg = &common.Config{Mode: SERVER_NODE}
	manager.status = newDefaultStatus()
	l1 := &statusTipClient{syncHeight: 300}
	manager.bootstrapStatusTip(1, "testnet", true, l1)
	if l1.syncCalls != 1 || l1.blockHashCalls != 144 {
		t.Fatalf("bitcoin testnet4 bootstrap calls: sync=%d hashes=%d", l1.syncCalls, l1.blockHashCalls)
	}

	l2 := &statusTipClient{syncHeight: 3445}
	manager.bootstrapStatusTip(1, "testnet", false, l2)
	if l2.syncCalls != 1 || l2.blockHashCalls != 7 {
		t.Fatalf("satoshinet bootstrap calls: sync=%d hashes=%d", l2.syncCalls, l2.blockHashCalls)
	}
	if manager.status.SyncHeightL1 != 300 || manager.status.SyncHeightL2 != 3445 {
		t.Fatalf("background tips were not committed: %+v", manager.status)
	}
}

func TestBootstrapStatusTipRejectsStaleGeneration(t *testing.T) {
	manager := &Manager{
		db:     newMemoryKVDB(),
		status: newDefaultStatus(),
	}
	manager.status.CurrentChain = "testnet"
	manager.statusBootstrapGeneration = 2

	client := &statusTipClient{syncHeight: 300}
	manager.bootstrapStatusTip(1, "testnet", true, client)
	if manager.status.SyncHeightL1 != -1 || manager.status.SyncHeight != -1 {
		t.Fatalf("stale bootstrap changed status: %+v", manager.status)
	}
}
