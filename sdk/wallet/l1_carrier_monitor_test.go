package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

const testCarrierCursorKey = "test-" + l1CarrierCursorKey

var errTestCarrierCursorWrite = errors.New("test: local cursor write rejected")

type l1CarrierFaultDB struct {
	*memoryKVDB
	reject func(l1CarrierCursor) bool
}

func (db *l1CarrierFaultDB) Write(key, value []byte) error {
	if strings.HasSuffix(string(key), l1CarrierCursorKey) && db.reject != nil {
		var candidate l1CarrierCursor
		if err := json.Unmarshal(value, &candidate); err != nil {
			return err
		}
		if db.reject(candidate) {
			return errTestCarrierCursorWrite
		}
	}
	return db.memoryKVDB.Write(key, value)
}

func (db *l1CarrierFaultDB) restartMonitor(t *testing.T) *l1CarrierMonitor {
	t.Helper()
	monitor := &l1CarrierMonitor{db: db, key: []byte(testCarrierCursorKey)}
	if err := monitor.load(); err != nil {
		t.Fatal(err)
	}
	return monitor
}

func (db *l1CarrierFaultDB) establishedMonitor(t *testing.T, anchor l1CarrierPoint) *l1CarrierMonitor {
	t.Helper()
	m := db.restartMonitor(t)
	if err := m.save(l1CarrierCursor{Blocks: []l1CarrierPoint{anchor}}, anchor, "seed verified boundary"); err != nil {
		t.Fatal(err)
	}
	return m
}

func l1CarrierFixturePoint(height int64, name string) l1CarrierPoint {
	hash := chainhash.DoubleHashH([]byte(name))
	return l1CarrierPoint{Height: height, Hash: hash.String()}
}

func l1CarrierFixtureBlock(t *testing.T, parent l1CarrierPoint, spend *wire.OutPoint, nonce uint32) (l1CarrierPoint, string) {
	t.Helper()
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(spend, nil, nil))
	tx.AddTxOut(wire.NewTxOut(500, []byte{0x51}))
	return l1CarrierFixtureBlockWithTx(t, parent, tx, nonce)
}

func l1CarrierFixtureBlockWithTx(t *testing.T, parent l1CarrierPoint, tx *wire.MsgTx, nonce uint32) (l1CarrierPoint, string) {
	t.Helper()
	prev, err := chainhash.NewHashFromStr(parent.Hash)
	if err != nil {
		t.Fatal(err)
	}
	block := wire.NewMsgBlock(&wire.BlockHeader{Version: 1, PrevBlock: *prev, MerkleRoot: tx.TxHash(),
		Timestamp: time.Unix(parent.Height+1, 0), Nonce: nonce})
	if err := block.AddTransaction(tx); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := block.Serialize(&buf); err != nil {
		t.Fatal(err)
	}
	hash := block.BlockHash()
	return l1CarrierPoint{Height: parent.Height + 1, Hash: hash.String()}, hex.EncodeToString(buf.Bytes())
}

func l1CarrierFixtureTip(tip l1CarrierPoint, blocks []l1CarrierPoint, raw map[string]string) *bitcoinMonitorTip {
	return &bitcoinMonitorTip{
		point: RGB11L1ChainPoint(tip),
		hashAt: func(height int64) (string, error) {
			for _, p := range blocks {
				if p.Height == height {
					return p.Hash, nil
				}
			}
			return "", fmt.Errorf("test: no block at %d", height)
		},
		blockAt: func(hash string) (string, error) {
			if body, ok := raw[hash]; ok {
				return body, nil
			}
			return "", fmt.Errorf("test: unexpected request for block %s", hash)
		},
	}
}

type bitcoinSettingsHistoryMonitorSource struct {
	IndexerRPCClient
	tip     l1CarrierPoint
	chain   []l1CarrierPoint
	raw     map[string]string
	hashes  []int
	fetches []string
}

func (p *bitcoinSettingsHistoryMonitorSource) GetSyncHeight() int { return int(p.tip.Height) }

func (p *bitcoinSettingsHistoryMonitorSource) GetBlockHash(height int) (string, error) {
	p.hashes = append(p.hashes, height)
	return l1CarrierFixtureTip(p.tip, p.chain, p.raw).hashAt(int64(height))
}

func (p *bitcoinSettingsHistoryMonitorSource) GetBlock(hash string) (string, error) {
	p.fetches = append(p.fetches, hash)
	return l1CarrierFixtureTip(p.tip, p.chain, p.raw).blockAt(hash)
}

func TestBitcoinSettingsSpentHistoryIdleHashCheckReactivatesOnReorg(t *testing.T) {
	f := newRGB11NamingIssueFixture(t) // activated wallet, no RGB holdings
	manager, locker := f.manager, f.manager.utxoLockerL1
	manager.rgbManager.scopeStates.stopReconciliations()
	point, err := wire.NewOutPointFromString(f.outpoint)
	if err != nil {
		t.Fatal(err)
	}
	anchor := l1CarrierFixturePoint(100, "settings claim parent")
	accepted, acceptedRaw := l1CarrierFixtureBlock(t, anchor, point, 20)
	fork, forkRaw := l1CarrierFixtureBlock(t, anchor, &wire.OutPoint{Index: 2}, 21)
	later, _ := l1CarrierFixtureBlock(t, accepted, &wire.OutPoint{Index: 3}, 22)
	acceptedBytes, err := hex.DecodeString(acceptedRaw)
	if err != nil {
		t.Fatal(err)
	}
	block, err := btcutil.NewBlockFromBytes(acceptedBytes)
	if err != nil || len(block.Transactions()) != 1 {
		t.Fatalf("fixture must bind the exact accepted input action: %v", err)
	}
	// Fixture seeding mirrors the already-proven SDK broadcast claim. The
	// real monitor owns both spend and rewind observations below.
	source := bitcoinSettingsAcceptedInputKey(point.String(), block.Transactions()[0].Hash().String())
	if err := locker.restoreProtectedInputs(protectedInputSources{source: {point.String(): {}}}); err != nil {
		t.Fatal(err)
	}
	raw := map[string]string{accepted.Hash: acceptedRaw, fork.Hash: forkRaw}
	indexer := &bitcoinSettingsHistoryMonitorSource{tip: accepted, chain: []l1CarrierPoint{anchor, accepted}, raw: raw}
	client := NewIndexerRPCClientMgr()
	client.SetMaster(indexer)
	manager.l1IndexerClient = client
	consumer := manager.newL1CarrierMonitor()
	if err := consumer.save(l1CarrierCursor{Blocks: []l1CarrierPoint{anchor}}, anchor, "verified test parent"); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	manager.monitorL1LocalState(ctx, consumer)
	if rawWork, history := locker.L1MonitorWorkKinds(); rawWork || !history ||
		consumer.cursor.last() != accepted || !reflect.DeepEqual(indexer.fetches, []string{accepted.Hash}) {
		t.Fatalf("the real consumer did not retire the sole claim at its block: raw=%t history=%t hashes=%v blocks=%v",
			rawWork, history, indexer.hashes, indexer.fetches)
	}
	indexer.tip, indexer.chain = later, []l1CarrierPoint{anchor, accepted, later}
	indexer.fetches, indexer.hashes = nil, nil
	manager.monitorL1LocalState(ctx, consumer)
	if len(indexer.fetches) != 0 || !reflect.DeepEqual(indexer.hashes, []int{int(later.Height), int(accepted.Height)}) ||
		consumer.cursor.last() != accepted {
		t.Fatalf("spent-only wallet must verify the old hash without fetching the continuing block: %v %v",
			indexer.hashes, indexer.fetches)
	}
	indexer.tip, indexer.chain = fork, []l1CarrierPoint{anchor, fork}
	indexer.fetches = nil
	manager.monitorL1LocalState(ctx, consumer)
	if rawWork, _ := locker.L1MonitorWorkKinds(); !rawWork || !locker.protectedInputActive(point.String()) ||
		consumer.cursor.last() != fork || !reflect.DeepEqual(indexer.fetches, []string{fork.Hash}) {
		t.Fatalf("a verified fork must restore the exact pending hold and replay replacement only: raw=%t cursor=%+v blocks=%v",
			rawWork, consumer.cursor, indexer.fetches)
	}
}

func TestLocalL1CarrierCursorRestartsAfterFailedAck(t *testing.T) {
	ctx := context.Background()
	database := &l1CarrierFaultDB{memoryKVDB: newMemoryKVDB()}
	locker := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	manager := &Manager{db: database, utxoLockerL1: locker}
	point := wire.OutPoint{Hash: chainhash.DoubleHashH([]byte("managed input")), Index: 1}
	if err := locker.putWithProtectedInputs([]byte("journal"), []byte("accepted"), map[string]struct{}{point.String(): {}}); err != nil {
		t.Fatal(err)
	}
	anchor := l1CarrierFixturePoint(100, "anchor")
	first, firstRaw := l1CarrierFixtureBlock(t, anchor, &point, 1)
	second, secondRaw := l1CarrierFixtureBlock(t, first, &wire.OutPoint{Index: 2}, 2)
	chain := []l1CarrierPoint{anchor, first, second}
	raw := map[string]string{first.Hash: firstRaw, second.Hash: secondRaw}
	var applied []int64
	effects := l1CarrierEffects{rewind: manager.RewindL1State, apply: func(ctx context.Context, txs []*btcutil.Tx, h ...int64) error {
		applied = append(applied, h[0])
		recorded := database.restartMonitor(t).cursor
		if recorded.Pending == nil || recorded.Pending.Height != h[0] || recorded.last().Height != h[0]-1 {
			t.Fatalf("effect ran before its exact obligation was durable: %+v", recorded)
		}
		return manager.CheckL1Block(ctx, txs, h...)
	}}
	m := database.establishedMonitor(t, anchor)
	database.reject = func(c l1CarrierCursor) bool { return c.Pending == nil && c.last() == first }
	if _, err := m.consume(ctx, l1CarrierFixtureTip(first, chain, raw), true, effects); !errors.Is(err, errTestCarrierCursorWrite) {
		t.Fatalf("expected a failed final ack, got %v", err)
	}
	if spent, _ := locker.l1InputState(point.String()); !spent {
		t.Fatal("fixture did not commit the real Locker spend before cursor fault")
	}
	database.reject = nil
	m = database.restartMonitor(t)
	if m.cursor.last() != anchor || m.cursor.Pending == nil || *m.cursor.Pending != first {
		t.Fatalf("lost exact failed block on reopen: %+v", m.cursor)
	}
	if ready, err := m.consume(ctx, l1CarrierFixtureTip(second, chain, raw), false, effects); err != nil || !ready {
		t.Fatalf("durable pending block must be replayed even when work probe is idle: %v %v", ready, err)
	}
	spent, _ := locker.l1InputState(point.String())
	if want := []int64{first.Height, first.Height, second.Height}; !reflect.DeepEqual(applied, want) || !spent {
		t.Fatalf("replay skipped a block or failed to preserve retired ownership: got %v want %v", applied, want)
	}
	if saved := database.restartMonitor(t).cursor; saved.last() != second || saved.Pending != nil {
		t.Fatalf("successful replay did not durably advance: %+v", saved)
	}
}

func TestLocalL1CarrierPendingOrphanRewindsBeforeReplacement(t *testing.T) {
	ctx := context.Background()
	database := &l1CarrierFaultDB{memoryKVDB: newMemoryKVDB()}
	locker := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	manager := &Manager{db: database, utxoLockerL1: locker}
	point := wire.OutPoint{Hash: chainhash.DoubleHashH([]byte("managed fork input")), Index: 1}
	if err := locker.putWithProtectedInputs([]byte("journal"), []byte("accepted"), map[string]struct{}{point.String(): {}}); err != nil {
		t.Fatal(err)
	}
	anchor := l1CarrierFixturePoint(100, "anchor")
	orphan, oldRaw := l1CarrierFixtureBlock(t, anchor, &point, 11)
	replacement, replacementRaw := l1CarrierFixtureBlock(t, anchor, &wire.OutPoint{Index: 2}, 22)
	effects := l1CarrierEffects{apply: manager.CheckL1Block, rewind: manager.RewindL1State}
	m := database.establishedMonitor(t, anchor)
	database.reject = func(c l1CarrierCursor) bool { return c.Pending == nil && c.Rewind == nil }
	if _, err := m.consume(ctx, l1CarrierFixtureTip(orphan, []l1CarrierPoint{anchor}, map[string]string{orphan.Hash: oldRaw}), true, effects); !errors.Is(err, errTestCarrierCursorWrite) {
		t.Fatalf("expected persisted effects from orphan, not completed cursor: %v", err)
	}
	tip := l1CarrierFixtureTip(replacement, []l1CarrierPoint{anchor}, map[string]string{replacement.Hash: replacementRaw})
	if _, err := m.consume(ctx, tip, false, effects); !errors.Is(err, errTestCarrierCursorWrite) {
		t.Fatalf("expected the rewind's final ack fault: %v", err)
	}
	if spent, unavailable := locker.l1InputState(point.String()); spent || !unavailable {
		t.Fatal("rewind did not restore the orphaned input")
	}
	m = database.restartMonitor(t)
	if saved := m.cursor; saved.Pending == nil || *saved.Pending != orphan || saved.Rewind == nil ||
		saved.Rewind.Ancestor == nil || *saved.Rewind.Ancestor != anchor || saved.Rewind.Observed != replacement {
		t.Fatalf("lost old block or rewind evidence after interruption: %+v", saved)
	}
	database.reject = nil
	if err := m.finishRewind(ctx, effects); err != nil {
		t.Fatal(err)
	}
	if ready, err := m.consume(ctx, tip, true, effects); err != nil || !ready || !locker.isProtectedL1Input(point.String()) {
		t.Fatalf("replacement did not leave the re-exposed input protected: %v %v", ready, err)
	}
	if hint := database.restartMonitor(t).forkHint(); hint == nil || hint.OldTip != orphan || hint.Ancestor != anchor {
		t.Fatalf("asset-local reconciliation lost the unacknowledged orphan: %+v", hint)
	}
}

func TestLocalL1CarrierFailureBudgetDoesNotSkipOrLoop(t *testing.T) {
	ctx := context.Background()
	database := &l1CarrierFaultDB{memoryKVDB: newMemoryKVDB()}
	anchor := l1CarrierFixturePoint(100, "anchor")
	child, raw := l1CarrierFixtureBlock(t, anchor, &wire.OutPoint{Index: 1}, 1)
	tip := l1CarrierFixtureTip(child, []l1CarrierPoint{anchor}, map[string]string{child.Hash: raw})
	m := database.establishedMonitor(t, anchor)
	local := errors.New("test: local apply could not publish")
	attempts := 0
	effects := l1CarrierEffects{apply: func(context.Context, []*btcutil.Tx, ...int64) error {
		attempts++
		return local
	}}
	for i := 0; i < l1CarrierMaxLocalRetries; i++ {
		_, err := m.consume(ctx, tip, true, effects)
		if !errors.Is(err, local) {
			t.Fatalf("attempt %d did not report the same local fault: %v", i, err)
		}
		m.report(ctx, err)
	}
	if ready, err := m.consume(ctx, tip, true, effects); !m.halted || ready || err != nil || attempts != l1CarrierMaxLocalRetries {
		t.Fatalf("exhausted local retry budget kept applying: %v %v %d", ready, err, attempts)
	}
	if saved := database.restartMonitor(t).cursor; saved.last() != anchor || saved.Pending == nil || *saved.Pending != child {
		t.Fatalf("exhausted retry budget destroyed its recovery position: %+v", saved)
	}
}

func TestLocalL1CarrierUnprovableForkRestoresThenPausesDurably(t *testing.T) {
	ctx := context.Background()
	database := &l1CarrierFaultDB{memoryKVDB: newMemoryKVDB()}
	anchor := l1CarrierFixturePoint(100, "anchor")
	m := database.establishedMonitor(t, anchor)
	lag := l1CarrierFixturePoint(99, "unproven lagging branch")
	other := l1CarrierFixturePoint(100, "different authoritative tip")
	var rewinds []int64
	effects := l1CarrierEffects{rewind: func(h int64) error { rewinds = append(rewinds, h); return nil }}
	if ready, err := m.consume(ctx, l1CarrierFixtureTip(lag, nil, nil), true, effects); ready || err != nil || len(rewinds) != 0 {
		t.Fatalf("lagging source was treated as a confirmed fork: %v %v %v", ready, err, rewinds)
	}
	if ready, err := m.consume(ctx, l1CarrierFixtureTip(other, nil, nil), true, effects); ready || err == nil || !strings.Contains(err.Error(), "manual replay anchor") {
		t.Fatalf("unprovable common ancestor did not require repair: %v %v", ready, err)
	}
	m = database.restartMonitor(t)
	if m.cursor.last() != anchor || m.cursor.Rewind == nil || !m.cursor.Rewind.Protected || m.cursor.Rewind.Observed != other {
		t.Fatalf("fork diagnostic not durable: %+v", m.cursor)
	}
	if err := m.finishRewind(ctx, effects); err == nil || !m.halted || !reflect.DeepEqual(rewinds, []int64{0}) {
		t.Fatalf("restart did not preserve completed re-protection and halt: %v %v", err, rewinds)
	}
}

func TestLocalL1CarrierFirstTipAndInFlightPermit(t *testing.T) {
	ctx := context.Background()
	database := &l1CarrierFaultDB{memoryKVDB: newMemoryKVDB()}
	anchor := l1CarrierFixturePoint(100, "verified parent")
	child, raw := l1CarrierFixtureBlock(t, anchor, &wire.OutPoint{Index: 1}, 1)
	tip := l1CarrierFixtureTip(child, []l1CarrierPoint{anchor}, map[string]string{child.Hash: raw})
	m := database.restartMonitor(t)
	blocked, attempts := true, 0
	effects := l1CarrierEffects{apply: func(_ context.Context, _ []*btcutil.Tx, heights ...int64) error {
		attempts++
		if len(heights) != 1 || heights[0] != child.Height {
			t.Fatalf("first use skipped the first tip or replayed earlier history: %v", heights)
		}
		if blocked {
			return errors.Join(ErrUtxoReserved, ErrL1BlockApplyDeferred)
		}
		return nil
	}}
	for i := 0; i <= l1CarrierMaxLocalRetries; i++ {
		if ready, err := m.consume(ctx, tip, true, effects); ready || err != nil || m.failures != 0 || m.halted {
			t.Fatalf("temporary authorized send consumed the failure budget: %v %v", ready, err)
		}
	}
	if durable := database.restartMonitor(t).cursor; durable.last() != anchor || durable.Pending == nil || *durable.Pending != child {
		t.Fatalf("permit deferral lost the first unconfirmed block: %+v", durable)
	}
	blocked = false
	if ready, err := m.consume(ctx, tip, true, effects); !ready || err != nil || attempts != l1CarrierMaxLocalRetries+2 {
		t.Fatalf("same block did not finish after permit release: %v %v (%d calls)", ready, err, attempts)
	}
}

func TestLocalL1CarrierColdCheckFrontierSurvivesLaterFirstWorkerTip(t *testing.T) {
	ctx := context.Background()
	database := &l1CarrierFaultDB{memoryKVDB: newMemoryKVDB()}
	cold, worker := database.restartMonitor(t), database.restartMonitor(t)
	var initialWriter sync.Mutex
	cold.frontierMu, worker.frontierMu = &initialWriter, &initialWriter
	anchor := l1CarrierFixturePoint(100, "cold frontier")
	first, firstRaw := l1CarrierFixtureBlock(t, anchor, &wire.OutPoint{Index: 1}, 1)
	second, secondRaw := l1CarrierFixtureBlock(t, first, &wire.OutPoint{Index: 2}, 2)
	if created, err := cold.establishFirstBaseline(ctx, anchor); !created || err != nil {
		t.Fatalf("cold checker did not establish a durable baseline: %v %v", created, err)
	}
	var applied []int64
	effects := l1CarrierEffects{apply: func(_ context.Context, _ []*btcutil.Tx, heights ...int64) error {
		applied = append(applied, heights[0])
		return nil
	}}
	tip := l1CarrierFixtureTip(second, []l1CarrierPoint{anchor, first}, map[string]string{first.Hash: firstRaw, second.Hash: secondRaw})
	if ready, err := worker.consume(ctx, tip, true, effects); !ready || err != nil || !reflect.DeepEqual(applied, []int64{first.Height, second.Height}) {
		t.Fatalf("cached absent worker skipped blocks from the pre-bulk frontier: %v %v %v", ready, err, applied)
	}
	staleCold := &l1CarrierMonitor{db: database, key: []byte(testCarrierCursorKey), frontierMu: &initialWriter, loaded: true}
	if created, err := staleCold.establishFirstBaseline(ctx, anchor); created || err != nil || staleCold.cursor.last() != second {
		t.Fatalf("late cold writer replaced acknowledged progress: %v %v", created, err)
	}
}

type l1CarrierPresenceWallet struct{ sdkcommon.Wallet }

type l1CarrierFixtureBatchIndexer struct {
	*rgb11L1MonitorIndexer
	name     string
	batchErr error
	pingErr  error
	requests int
}

func (p *l1CarrierFixtureBatchIndexer) Host() string { return p.name }
func (p *l1CarrierFixtureBatchIndexer) Ping() error  { return p.pingErr }

func (p *l1CarrierFixtureBatchIndexer) GetBitcoinUTXOStatuses(points []string) (map[string]*indexerwire.BitcoinUTXOStatus, error) {
	p.requests++
	if p.batchErr != nil {
		return nil, p.batchErr
	}
	rows := make(map[string]*indexerwire.BitcoinUTXOStatus, len(points))
	for _, point := range points {
		rows[point] = &indexerwire.BitcoinUTXOStatus{Outpoint: point, Exists: true, Unspent: true, Value: 1, PkScript: "51", Confirmations: 1}
	}
	return rows, nil
}

func (*l1CarrierFixtureBatchIndexer) GetBitcoinTxStatuses([]string) (map[string]*indexerwire.BitcoinTxStatus, error) {
	panic("cold carrier batch must not ask for transaction statuses")
}

func (*l1CarrierFixtureBatchIndexer) GetBitcoinRawTxs([]string) (map[string]*indexerwire.BitcoinRawTx, error) {
	panic("cold carrier batch must not ask for raw transactions")
}

func (*l1CarrierFixtureBatchIndexer) GetBitcoinOutspends([]string) (map[string]*indexerwire.BitcoinOutspend, error) {
	panic("cold carrier batch must not ask for individual spend evidence")
}

func TestLocalL1CarrierColdBatchMustStayOnItsVerifiedProvider(t *testing.T) {
	ctx := context.Background()
	database := newMemoryKVDB()
	anchor := l1CarrierFixturePoint(100, "same branch anchor")
	preferred := &l1CarrierFixtureBatchIndexer{rgb11L1MonitorIndexer: &rgb11L1MonitorIndexer{
		height: int(anchor.Height), hashes: map[int]string{int(anchor.Height): anchor.Hash}},
		name: "primary", batchErr: &rgb11BatchRequestFailure{errors.New("connection refused")}, pingErr: errors.New("offline")}
	backup := &l1CarrierFixtureBatchIndexer{rgb11L1MonitorIndexer: &rgb11L1MonitorIndexer{
		height: int(anchor.Height) - 1, hashes: map[int]string{int(anchor.Height) - 1: l1CarrierFixturePoint(99, "lagging").Hash}}, name: "backup"}
	indexers := &IndexerRPCClientMgr{active: preferred, indexers: []IndexerRPCClient{preferred, backup}}
	manager := &Manager{db: database, wallet: &l1CarrierPresenceWallet{}, l1IndexerClient: indexers,
		utxoLockerL1: NewUtxoLocker(database, preferred, L1_NETWORK_BITCOIN),
		rgbManager:   &rgb11Manager{evidence: newIndexerBitcoinEvidenceProvider(indexers)}}
	watched := []string{"carrier:0"}
	observe, err := manager.prepareL1CarrierColdCheck(ctx, RGB11L1ChainPoint(anchor))
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := observe(watched); err == nil || len(rows) != 0 || preferred.requests != 1 || backup.requests != 0 {
		t.Fatalf("one attempt fell back to a different batch source: %v %v", rows, err)
	}
	if _, err := manager.prepareL1CarrierColdCheck(ctx, RGB11L1ChainPoint(anchor)); err == nil || backup.requests != 0 {
		t.Fatal("a lagging backup could supply stale unspent results")
	}
	backup.height = int(anchor.Height)
	backup.hashes[backup.height] = l1CarrierFixturePoint(anchor.Height, "wrong branch").Hash
	if _, err := manager.prepareL1CarrierColdCheck(ctx, RGB11L1ChainPoint(anchor)); err == nil || backup.requests != 0 {
		t.Fatal("backup on a different branch bypassed the saved frontier")
	}
	backup.hashes[backup.height] = anchor.Hash
	observe, err = manager.prepareL1CarrierColdCheck(ctx, RGB11L1ChainPoint(anchor))
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := observe(watched); err != nil || rows[watched[0]] == nil || backup.requests != 1 {
		t.Fatalf("matching backup could not supply its own batch: %v %v", rows, err)
	}
	cursor := manager.newL1CarrierMonitor()
	if err := cursor.load(); err != nil || cursor.cursor != nil {
		t.Fatalf("client cold inspection installed a block cursor: %+v %v", cursor.cursor, err)
	}
}

func TestCoreColdCarrierBatchUsesItsExistingCheckpoint(t *testing.T) {
	ctx := context.Background()
	database := newMemoryKVDB()
	anchor := l1CarrierFixturePoint(100, "core checkpoint")
	tip := l1CarrierFixturePoint(101, "core source tip")
	client := &l1CarrierFixtureBatchIndexer{rgb11L1MonitorIndexer: &rgb11L1MonitorIndexer{
		height: int(tip.Height), hashes: map[int]string{100: anchor.Hash, 101: tip.Hash}},
		name: "core-indexer"}
	indexers := &IndexerRPCClientMgr{active: client, indexers: []IndexerRPCClient{client}}
	manager := &Manager{db: database, wallet: &l1CarrierPresenceWallet{}, l1IndexerClient: indexers,
		cfg: &sdkcommon.Config{Mode: SERVER_NODE}, status: &Status{SyncHeightL1: 100, BlockHashMapL1: map[int]string{100: anchor.Hash}},
		utxoLockerL1: NewUtxoLocker(database, client, L1_NETWORK_BITCOIN),
		rgbManager:   &rgb11Manager{evidence: newIndexerBitcoinEvidenceProvider(indexers)}}
	if manager.newL1CarrierMonitor() != nil {
		t.Fatal("Core unexpectedly got a second consumer")
	}
	points := []string{"carrier:0"}
	observe, err := manager.prepareL1CarrierColdCheck(ctx)
	if err != nil {
		t.Fatal(err)
	}
	client.hashes[101] = l1CarrierFixturePoint(101, "changed during batch").Hash
	if rows, err := observe(points); err == nil || len(rows) != 0 || client.requests != 1 {
		t.Fatalf("changed frontier admitted cold evidence: %v %v", rows, err)
	}
	client.hashes[100] = l1CarrierFixturePoint(100, "incorrect core ancestor").Hash
	if _, err := manager.prepareL1CarrierColdCheck(ctx); err == nil || client.requests != 1 {
		t.Fatal("Core observed a branch inconsistent with its existing checkpoint")
	}
	client.hashes[100] = anchor.Hash
	observe, err = manager.prepareL1CarrierColdCheck(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := observe(points); err != nil || rows[points[0]] == nil || client.requests != 2 {
		t.Fatalf("matching Core branch failed cold observation: %v %v", rows, err)
	}
	if manager.status.SyncHeightL1 != 100 || !reflect.DeepEqual(manager.status.BlockHashMapL1, map[int]string{100: anchor.Hash}) {
		t.Fatal("cold check changed the Core consumer's checkpoint")
	}
}

func TestCoreL1BranchGateSurvivesRestartUntilAlignedRevalidation(t *testing.T) {
	database := newMemoryKVDB()
	cfg := &sdkcommon.Config{Mode: SERVER_NODE, Chain: "testnet"}
	anchor := l1CarrierFixturePoint(99, "ancestor")
	old := l1CarrierFixturePoint(100, "old branch")
	next := l1CarrierFixturePoint(100, "replacement")
	manager := &Manager{db: database, status: newDefaultStatus(), cfg: cfg}
	if err := manager.SaveBlockMonitorProgress(true, int(anchor.Height), anchor.Hash, 7); err != nil {
		t.Fatal(err)
	}
	if err := manager.SaveBlockMonitorProgress(true, int(old.Height), old.Hash, 7); err != nil {
		t.Fatal(err)
	}
	if err := manager.BeginL1BranchRecovery(int(old.Height), old.Hash, next.Hash); err != nil {
		t.Fatal(err)
	}
	restart := func() {
		manager = &Manager{db: database, cfg: cfg, status: loadStatusFromDB(database)}
	}
	blocked := func() {
		t.Helper()
		if err := manager.requireCoreL1Branch(); !errors.Is(err, errL1BranchRecoveryInProgress) {
			t.Fatalf("fresh work passed a known fork: %v", err)
		}
	}
	restart()
	blocked()
	fork, _ := manager.coreL1BranchState()
	if fork.readyAt(next) {
		t.Fatal("a fork with no verified common ancestor was considered recovered")
	}
	if err := manager.acknowledgeCoreL1Branch(fork, next); err != nil {
		t.Fatal(err)
	}
	blocked()

	if err := manager.SaveL1BranchRollback(int(anchor.Height), anchor.Hash, 7); err != nil {
		t.Fatal(err)
	}
	restart()
	blocked()
	fork, tip := manager.coreL1BranchState()
	if tip != anchor || !fork.RolledBack || fork.EarliestAncestor != anchor || fork.readyAt(tip) {
		t.Fatal("rollback and shared checkpoint were not persisted together")
	}

	if err := manager.SaveBlockMonitorProgress(true, int(next.Height), next.Hash, 7); err != nil {
		t.Fatal(err)
	}
	// A delayed bootstrap must not replace the consumed tip.
	manager.statusBootstrapGeneration = 1
	manager.bootstrapStatusTip(1, cfg.Chain, true, &statusTipClient{syncHeight: 105})
	fork, tip = manager.coreL1BranchState()
	if tip != next || !fork.readyAt(tip) {
		t.Fatal("bootstrap replaced the Core replay checkpoint")
	}
	blocked() // Core applied its blocks but has not requalified the asset view.
	stale := *fork
	stale.ID++
	if err := manager.acknowledgeCoreL1Branch(&stale, next); err != nil {
		t.Fatal(err)
	}
	if err := manager.acknowledgeCoreL1Branch(fork, old); err != nil {
		t.Fatal(err)
	}
	blocked()
	if err := manager.acknowledgeCoreL1Branch(fork, next); err != nil {
		t.Fatal(err)
	}
	restart()
	if err := manager.requireCoreL1Branch(); err != nil {
		t.Fatalf("aligned replay did not clear durable gate: %v", err)
	}
}

func TestClientL1ConflictClosesGateBeforeWitnessCheck(t *testing.T) {
	ctx := context.Background()
	fixture := newRGB11MonitorReceiveFixture(t)
	rgb := fixture.manager.rgbManager
	old := RGB11L1ChainPoint(l1CarrierFixturePoint(91, "old fork tip"))
	replacement := RGB11L1ChainPoint(l1CarrierFixturePoint(91, "observed conflicting tip"))
	if err := rgb.saveRGB11L1MonitorCheckpoint(&rgb11L1MonitorCheckpoint{
		Version: rgb11L1MonitorCheckpointVersion, Tip: old,
	}); err != nil {
		t.Fatal(err)
	}
	unaffected := &rgb11Manager{
		Manager: fixture.manager, account: &localRGB11Account{WalletID: rgb.scopeAccount().WalletID, AccountIndex: rgb.scopeAccount().AccountIndex + 1}, scopeStates: rgb.scopeStates,
	}
	fixture.flow.setStatus(fixture.state.WitnessTxID, rgb11wallet.BitcoinTxStatus{
		TxID: fixture.state.WitnessTxID, Confirmed: true, Confirmations: 1, BlockHeight: replacement.Height, BlockHash: replacement.Hash})
	checked := false
	hashAt := func(height int64) (string, error) {
		if height != replacement.Height {
			t.Fatalf("unexpected ancestor lookup %d", height)
		}
		checked = true
		if err := rgb.requireRGB11CurrentL1Branch(); !errors.Is(err, errL1BranchRecoveryInProgress) {
			t.Fatalf("signature gate still open during witness check: %v", err)
		}
		if err := unaffected.requireRGB11CurrentL1Branch(); err != nil {
			t.Fatalf("unaffected scope was blocked: %v", err)
		}
		return "", errors.New("witness block unavailable")
	}
	if err := rgb.handleL1MonitorTick(ctx, replacement, hashAt, nil); !checked || !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("witness failure was not retained: %v", err)
	}
	if saved, err := rgb.loadRGB11L1MonitorCheckpoint(); err != nil || saved.Tip != old {
		t.Fatalf("unverified witness changed the checkpoint: %+v %v", saved, err)
	}
	rgb.setRGB11ReconciliationState("idle")
	if err := rgb.requireRGB11CurrentL1Branch(); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("ordinary refresh cleared the fork gate: %v", err)
	}
	reopened := *rgb
	reopened.scopeStates = newRGB11ScopeStateRegistry()
	before, err := reopened.loadRGB11L1MonitorCheckpoint()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.checkRGB11ColdBranch(before, replacement, hashAt); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("reopened scope accepted a conflicting cold source: %v", err)
	}
}

type rgb11FirstPublicationIndexer struct {
	*rgb11SummaryBatchIndexer
	rgb11BitcoinEvidenceRPC // only tip is needed outside the existing complete batch
	hashes                  map[int64]string
	raw                     map[string]string
	before                  func()
}

func (e *rgb11FirstPublicationIndexer) GetBitcoinTip() (*indexerwire.BitcoinTip, error) {
	return &indexerwire.BitcoinTip{Height: e.tip.Height, BlockHash: e.tip.Hash}, nil
}

func (e *rgb11FirstPublicationIndexer) GetBlockHash(height int) (string, error) {
	if height == 0 {
		return GetChainParam().GenesisHash.String(), nil
	}
	if hash := e.hashes[int64(height)]; hash != "" {
		return hash, nil
	}
	return "", fmt.Errorf("unrecorded fixture block %d", height)
}

func (e *rgb11FirstPublicationIndexer) GetBlock(hash string) (string, error) {
	if raw := e.raw[hash]; raw != "" {
		return raw, nil
	}
	return "", fmt.Errorf("unrecorded fixture block %s", hash)
}

func (e *rgb11FirstPublicationIndexer) GetTxOutput(point string) (*TxOutput, error) {
	if e.before != nil {
		callback := e.before
		e.before = nil
		callback()
	}
	return e.rgb11SummaryBatchIndexer.IndexerRPCClient.GetTxOutput(point)
}

func TestFirstClientRGBPublication(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("pinned hash changed=%t", changed), func(t *testing.T) {
			ctx := context.Background()
			f := newRGB11NamingIssueFixture(t)
			f.manager.rgbManager.scopeStates.stopReconciliations()
			anchor := l1CarrierFixturePoint(100, "first RGB publication")
			rpc := &rgb11FirstPublicationIndexer{
				rgb11SummaryBatchIndexer: &rgb11SummaryBatchIndexer{IndexerRPCClient: f.rpc, tip: anchor, evidence: f.evidence},
				hashes:                   map[int64]string{anchor.Height: anchor.Hash},
			}
			f.manager.l1IndexerClient.mutex.Lock()
			f.manager.l1IndexerClient.active = rpc
			f.manager.l1IndexerClient.mutex.Unlock()
			if changed {
				rpc.before = func() {
					rpc.hashes[anchor.Height] = l1CarrierFixturePoint(anchor.Height, "changed publication branch").Hash
				}
			}
			result, err := f.manager.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
				Schema: "NIA", Ticker: "FIRSTPUB", Name: "First verified RGB carrier", Amounts: []uint64{5000},
			})
			if changed {
				if !errors.Is(err, errRGB11StaleLocal) || result != nil || f.manager.utxoLockerL1.IsLocked(f.outpoint) {
					t.Fatalf("a changed source published a stale carrier: %+v %v", result, err)
				}
				return
			}
			if err != nil || result == nil || result.Projected != 1 || !f.manager.utxoLockerL1.IsLocked(f.outpoint) {
				t.Fatalf("real issuance did not publish its carrier: %+v %v", result, err)
			}
			if !reflect.DeepEqual(rpc.requests, [][]string{{f.outpoint}}) {
				t.Fatalf("first carrier did not use one pinned positive evidence batch: %v", rpc.requests)
			}
			cursor := f.manager.newL1CarrierMonitor()
			if err := cursor.load(); err != nil || cursor.cursor != nil {
				t.Fatalf("client issuance installed a block cursor: %+v %v", cursor.cursor, err)
			}
		})
	}
}

func TestRGBPublicationLeavesOldCursor(t *testing.T) {
	ctx := context.Background()
	f := newRGB11NamingIssueFixture(t)
	f.manager.rgbManager.scopeStates.stopReconciliations()
	k := l1CarrierFixturePoint(100, "previous local cursor")
	h := l1CarrierFixturePoint(102, "pinned publication tip")
	cursor := f.manager.newL1CarrierMonitor()
	if _, err := cursor.establishFirstBaseline(ctx, k); err != nil {
		t.Fatal(err)
	}
	rpc := &rgb11FirstPublicationIndexer{
		rgb11SummaryBatchIndexer: &rgb11SummaryBatchIndexer{IndexerRPCClient: f.rpc, tip: h, evidence: f.evidence},
		hashes:                   map[int64]string{h.Height: h.Hash},
	}
	f.manager.l1IndexerClient.mutex.Lock()
	f.manager.l1IndexerClient.active = rpc
	f.manager.l1IndexerClient.mutex.Unlock()
	issued, err := f.manager.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "FRSTFORK", Name: "First RGB branch remains pinned", Amounts: []uint64{9000},
	})
	if err != nil || issued == nil || issued.Projected != 1 {
		t.Fatalf("compatible source did not publish: %+v %v", issued, err)
	}
	saved := f.manager.newL1CarrierMonitor()
	if err := saved.load(); err != nil || saved.cursor == nil || saved.cursor.last() != k || saved.hasRGBPublication() {
		t.Fatalf("client publication rewrote old block state or installed an ACK obligation: %+v %v", saved.cursor, err)
	}
	if err := f.manager.rgbManager.requireRGB11CurrentL1Branch(); err != nil {
		t.Fatalf("verified client publication still waits for a block ACK: %v", err)
	}
}

func TestFirstRGBPublicationConflictWriteFailuresKeepGateClosed(t *testing.T) {
	for _, failedWrite := range []string{"conflict", "pending"} {
		t.Run(failedWrite, func(t *testing.T) {
			ctx := context.Background()
			database := &l1CarrierFaultDB{memoryKVDB: newMemoryKVDB()}
			manager := &Manager{db: database, utxoLockerL1: NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)}
			m := manager.newL1CarrierMonitor()
			old := l1CarrierFixturePoint(100, "ordinary cursor before RGB publication")
			original, originalRaw := l1CarrierFixtureBlock(t, old, &wire.OutPoint{Index: 1}, 11)
			conflicting, conflictingRaw := l1CarrierFixtureBlock(t, old, &wire.OutPoint{Index: 2}, 22)
			if err := m.save(l1CarrierCursor{Blocks: []l1CarrierPoint{old}, RGBPublished: true, RGBPublication: &original},
				old, "seed first RGB publication boundary"); err != nil {
				t.Fatal(err)
			}
			var rejected, applyCount int
			database.reject = func(candidate l1CarrierCursor) bool {
				if failedWrite == "conflict" && candidate.RGBPublicationConflict && candidate.Pending == nil ||
					failedWrite == "pending" && candidate.Pending != nil {
					rejected++
					// The in-memory latch must already be live before a
					// failing conflict write, not after it returns.
					if failedWrite == "conflict" && !m.pendingRGBPublicationConflict() {
						t.Fatal("known H mismatch reached durable write before closing RAM gate")
					}
					if !m.hasRGBPublication() {
						t.Fatal("failed write lost the earlier block consumer obligation")
					}
					if failedWrite == "pending" {
						reloaded := manager.newL1CarrierMonitor()
						if err := reloaded.load(); err != nil || !reloaded.cursor.RGBPublicationConflict {
							t.Fatalf("ordinary Pending write preceded durable conflict: %+v %v", reloaded.cursor, err)
						}
					}
					return true
				}
				return false
			}
			effects := l1CarrierEffects{
				rewind: func(int64) error { t.Fatal("ordinary cursor did not fork before its first Pending"); return nil },
				apply:  func(context.Context, []*btcutil.Tx, ...int64) error { applyCount++; return nil },
			}
			raw := map[string]string{conflicting.Hash: conflictingRaw, original.Hash: originalRaw}
			if ready, err := m.consume(ctx, l1CarrierFixtureTip(conflicting, []l1CarrierPoint{old}, raw), true, effects); ready ||
				!errors.Is(err, errTestCarrierCursorWrite) || rejected != 1 || applyCount != 0 {
				t.Fatalf("local fault did not prevent applying H: ready=%t err=%v rejected=%d apply=%d", ready, err, rejected, applyCount)
			}
			if expected := failedWrite == "conflict"; m.pendingRGBPublicationConflict() != expected {
				t.Fatalf("RAM conflict hook state=%t, want %t", m.pendingRGBPublicationConflict(), expected)
			}
			reopened := &Manager{db: database, utxoLockerL1: manager.utxoLockerL1}
			reloaded := reopened.newL1CarrierMonitor()
			if err := reloaded.load(); err != nil || !reloaded.hasRGBPublication() {
				t.Fatalf("restart after failed %s lost the original obligation: %v", failedWrite, err)
			}

			database.reject = nil
			// Finding the original H again cannot erase a previously
			// verified conflict in this running process.
			if ready, err := m.consume(ctx, l1CarrierFixtureTip(original, []l1CarrierPoint{old}, raw), true, effects); err != nil ||
				!ready || applyCount != 1 || !m.cursor.RGBPublicationConflict || m.forkHint() == nil {
				t.Fatalf("retry bypassed full branch reconciliation: ready=%t cursor=%+v err=%v", ready, m.cursor, err)
			}
			if !m.hasRGBPublication() {
				t.Fatal("ordinary block progress acknowledged a conflicting RGB publication")
			}
		})
	}
}

func TestSubsequentRGBPublicationCannotOvertakeConsumedInput(t *testing.T) {
	ctx := context.Background()
	f := newRGB11NamingIssueFixture(t)
	f.manager.rgbManager.scopeStates.stopReconciliations()
	anchor := l1CarrierFixturePoint(100, "first carrier is anchored")
	primary := &rgb11FirstPublicationIndexer{
		rgb11SummaryBatchIndexer: &rgb11SummaryBatchIndexer{IndexerRPCClient: f.rpc, tip: anchor, evidence: f.evidence},
		hashes:                   map[int64]string{anchor.Height: anchor.Hash},
	}
	l1 := f.manager.l1IndexerClient
	l1.mutex.Lock()
	l1.active = primary
	l1.mutex.Unlock()
	first, err := f.manager.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "BEFORE", Name: "First protected carrier", Amounts: []uint64{1000},
	})
	if err != nil || first == nil || first.Projected != 1 {
		t.Fatalf("missing actual first carrier: %+v %v", first, err)
	}
	script := f.rpc.outputs[f.outpoint].OutValue.PkScript
	point := seedRGB11FlowEvidenceUTXO(t, f.evidence, script, 11000, 44)
	output := indexer.NewTxOutput(11000)
	output.UtxoId = indexer.ToUtxoId(1, 44, 0)
	output.OutPointStr, output.OutValue.PkScript = point, script
	f.rpc.outputs[point] = output
	f.rpc.plain = append(f.rpc.plain, &indexerwire.TxOutputInfo{OutPoint: point, Value: output.Value(), PkScript: script})
	// The second fixed-source candidate must still agree with the block
	// identity observed before the carrier queries returned.
	source := &rgb11DelayedPublicationOutput{rgb11FirstPublicationIndexer: primary, point: point, beforeReturn: func() {
		primary.hashes[anchor.Height] = l1CarrierFixturePoint(anchor.Height, "replaced carrier evidence").Hash
	}}
	l1.mutex.Lock()
	l1.active = source
	l1.mutex.Unlock()
	second, err := f.manager.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "SECOND", Name: "Racing later carrier", Amounts: []uint64{2000},
	})
	if !source.crossed {
		t.Fatal("fixture did not interleave real later publication with a branch change")
	}
	if !errors.Is(err, errRGB11StaleLocal) || second != nil {
		t.Fatalf("later issuance must reject the branch-changed evidence, issue=%+v err=%v", second, err)
	}
	if _, err := f.manager.rgbManager.projectionStore.LoadOutput(point); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("rejection persisted the already spent candidate: %v", err)
	}
	if _, unavailable := f.manager.utxoLockerL1.l1InputState(point); unavailable {
		t.Fatal("rejected candidate left a spurious RGB protection")
	}
	if _, err := f.manager.rgbManager.projectionStore.LoadProof(f.outpoint, first.AssetName); err != nil {
		t.Fatalf("rejecting the later candidate removed the legitimate first allocation: %v", err)
	}
}

type rgb11DelayedPublicationOutput struct {
	*rgb11FirstPublicationIndexer
	point        string
	beforeReturn func()
	crossed      bool
}

func (e *rgb11DelayedPublicationOutput) GetTxOutput(point string) (*TxOutput, error) {
	out, err := e.rgb11FirstPublicationIndexer.GetTxOutput(point)
	if point == e.point && !e.crossed {
		e.crossed = true
		e.beforeReturn()
	}
	return out, err
}

func TestCoreNewCarrierRejectsInProgressBlockAndIdleFastForward(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	manager := f.manager
	manager.rgbManager.scopeStates.stopReconciliations()
	manager.StopDKVSSync()
	manager.cfg.Mode = SERVER_NODE
	ctx := context.Background()
	at := l1CarrierFixturePoint(100, "core idle before a real new lock")
	if err := manager.SaveBlockMonitorProgress(true, int(at.Height), "", 32); err != nil {
		t.Fatal(err)
	}
	// The exact Core status still says H when the real local block filter has
	// finished H+1. Neither an active transition nor the pre-ACK gap may be
	// mistaken for an unchanged Bitcoin frontier.
	snapshot := func() *rgb11CarrierPublication {
		manager.l1CarrierFrontierMu.Lock()
		defer manager.l1CarrierFrontierMu.Unlock()
		view, err := manager.l1PublicationViewLocked()
		if err != nil {
			t.Fatal(err)
		}
		return &rgb11CarrierPublication{point: at, view: view}
	}
	old := snapshot()
	if err := manager.CheckL1Block(ctx, nil, at.Height+1); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []*rgb11CarrierPublication{old, snapshot()} {
		batch := manager.db.NewWriteBatch()
		finish, err := manager.rgbManager.stageRGB11CommitFrontier(batch, stale, nil)
		if finish != nil {
			finish(false)
		}
		if !errors.Is(err, errRGB11StaleLocal) {
			t.Fatalf("unacknowledged Core filter let a prior snapshot publish: %v", err)
		}
	}
	acked := l1CarrierFixturePoint(101, "Core acknowledged next block")
	if err := manager.SaveBlockMonitorProgress(true, int(acked.Height), "", 32); err != nil {
		t.Fatal(err)
	}
	at = acked
	preIdle := manager.L1MonitorIdleRevision()
	batch := manager.db.NewWriteBatch()
	finish, err := manager.rgbManager.stageRGB11CommitFrontier(batch, snapshot(), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = batch.Flush()
	finish(err == nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SaveIdleL1MonitorProgress(102, 32, preIdle); !errors.Is(err, ErrL1BlockApplyDeferred) {
		t.Fatalf("idle fast-forward ignored concurrently published protection: %v", err)
	}
	if _, point := manager.coreL1BranchState(); point != acked {
		t.Fatalf("publication did not atomically anchor existing Core progress or it was skipped: %s", point)
	}
}

func TestLocalL1CarrierRetainsExactSpliceReceiptAcrossCatchup(t *testing.T) {
	ctx := context.Background()
	database := &l1CarrierFaultDB{memoryKVDB: newMemoryKVDB()}
	locker := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	manager := &Manager{db: database, utxoLockerL1: locker}
	anchor := l1CarrierFixturePoint(100, "splice recipient preceding anchor")
	first, firstRaw := l1CarrierFixtureBlock(t, anchor, &wire.OutPoint{Index: 1}, 1)
	serialized, err := hex.DecodeString(firstRaw)
	if err != nil {
		t.Fatal(err)
	}
	block, err := btcutil.NewBlockFromBytes(serialized)
	if err != nil {
		t.Fatal(err)
	}
	point := wire.NewOutPoint(block.Transactions()[0].Hash(), 0).String()
	wrong := wire.NewOutPoint(block.Transactions()[0].Hash(), 1).String()
	for _, output := range []string{point, wrong} {
		if err := locker.putWithProtectedInputs(rgb11SpliceRecipientKey(output), []byte("fixture prepared recipient"),
			map[string]struct{}{output: {}}); err != nil {
			t.Fatal(err)
		}
	}
	effects := l1CarrierEffects{apply: manager.CheckL1Block, rewind: manager.RewindL1State,
		spliceRecipients: locker.rgb11SpliceRecipientPoints}
	m := database.establishedMonitor(t, anchor)
	chain := []l1CarrierPoint{anchor, first}
	raw := map[string]string{first.Hash: firstRaw}
	database.reject = func(c l1CarrierCursor) bool { return c.Pending == nil && c.last() == first }
	if _, err := m.consume(ctx, l1CarrierFixtureTip(first, chain, raw), true, effects); !errors.Is(err, errTestCarrierCursorWrite) {
		t.Fatalf("expected failure of exact inclusion ACK: %v", err)
	}
	m = database.restartMonitor(t)
	if m.cursor.Pending == nil || len(m.cursor.SpliceRecipients) != 0 {
		t.Fatalf("unacknowledged block was prematurely usable for recipient settlement: %+v", m.cursor)
	}
	database.reject = nil
	tail := first
	for i := 0; i < l1CarrierHistorySize; i++ {
		next, serialized := l1CarrierFixtureBlock(t, tail, &wire.OutPoint{Index: uint32(i + 2)}, uint32(i+2))
		tail = next
		chain = append(chain, tail)
		raw[tail.Hash] = serialized
	}
	tip := l1CarrierFixtureTip(tail, chain, raw)
	for i := 0; i < len(chain); i++ {
		ready, err := m.consume(ctx, tip, true, effects)
		if err != nil {
			t.Fatal(err)
		}
		if ready {
			break
		}
	}
	m = database.restartMonitor(t)
	if m.cursor.last() != tail || m.cursor.Blocks[0].Height <= first.Height ||
		m.cursor.SpliceRecipients[point] != first || len(m.cursor.SpliceRecipients) != 1 {
		t.Fatalf("only the real exact output must remain attestable after long catch-up: %+v", m.cursor)
	}
	branch := anchor
	var alternatives []l1CarrierPoint
	for i := range chain[1:] {
		next, _ := l1CarrierFixtureBlock(t, branch, &wire.OutPoint{Index: uint32(500 + i)}, uint32(50+i))
		alternatives = append(alternatives, next)
		branch = next
	}
	if _, err := m.consume(ctx, l1CarrierFixtureTip(branch, nil, nil), true, effects); err == nil {
		t.Fatal("unprovable deep reorganization was treated as another accepted branch")
	}
	m = database.restartMonitor(t)
	if !m.awaitingAncestry() || m.cursor.Ancestry == nil || *m.cursor.Ancestry != branch ||
		m.cursor.Rewind != nil || m.cursor.SpliceRecipients[point] != first || !locker.isProtectedL1Input(point) {
		t.Fatalf("missing ancestry evidence must persist a closed branch gate, without guessing the rewind: %+v", m.cursor)
	}

	// The provider now gives a coherent competing branch, with no
	// matching ancestor anywhere in the retained checkpoint window.
	// This supplies positive deep-fork evidence, unlike the absent hashes.
	if _, err := m.consume(ctx, l1CarrierFixtureTip(branch, alternatives, nil), true, effects); err == nil || !strings.Contains(err.Error(), "manual replay anchor required") {
		t.Fatalf("coherent deep replacement must require a verified recovery anchor: %v", err)
	}
	m = database.restartMonitor(t)
	if len(m.cursor.SpliceRecipients) != 0 || m.cursor.Rewind == nil || m.cursor.Rewind.Ancestor != nil ||
		!m.cursor.Rewind.Protected || !locker.isProtectedL1Input(point) {
		t.Fatalf("proven deep fork must revoke the inclusion without losing the actual local protection: %+v", m.cursor)
	}
}

func TestRGB11SpliceRequiresPriorConsumerAndRechecksCompletedInclusion(t *testing.T) {
	ctx := context.Background()
	database := newMemoryKVDB()
	locker := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	manager := &Manager{db: database, utxoLockerL1: locker}
	scope := &rgb11Manager{Manager: manager}
	manager.rgbManager = scope
	if err := manager.requireRGB11SpliceRecvFrontier(); err != nil {
		t.Fatalf("client local custody should not wait for a raw block consumer: %v", err)
	}
	anchor := l1CarrierFixturePoint(100, "splice safety anchor")
	monitor := manager.newL1CarrierMonitor()
	if _, err := monitor.establishFirstBaseline(ctx, anchor); err != nil {
		t.Fatal(err)
	}
	if err := manager.requireRGB11SpliceRecvFrontier(); err != nil {
		t.Fatalf("prior durable consumer checkpoint should allow exact custody preparation: %v", err)
	}

	input := wire.OutPoint{Hash: chainhash.DoubleHashH([]byte("same splice body on two branches")), Index: 1}
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&input, nil, wire.TxWitness{[]byte{0x01}}))
	tx.AddTxOut(wire.NewTxOut(500, []byte{0x51}))
	oldBlock, oldRaw := spliceWitnessBlock(t, anchor, tx, 31)
	replacement, replacementRaw := spliceWitnessBlock(t, anchor, tx, 32)
	point := fmt.Sprintf("%s:0", tx.TxID())
	if err := locker.putWithProtectedInputs(rgb11SpliceRecipientKey(point), []byte("existing exact receipt"),
		map[string]struct{}{point: {}}); err != nil {
		t.Fatal(err)
	}
	effects := l1CarrierEffects{apply: manager.CheckL1Block, rewind: manager.RewindL1State,
		spliceRecipients: locker.rgb11SpliceRecipientPoints}
	if ready, err := monitor.consume(ctx, l1CarrierFixtureTip(oldBlock, []l1CarrierPoint{anchor, oldBlock},
		map[string]string{oldBlock.Hash: oldRaw}), true, effects); err != nil || !ready {
		t.Fatalf("accept original exact witness body: %v %v", ready, err)
	}
	verify := func(mined l1CarrierPoint) error {
		if monitor.cursor.SpliceRecipients[point] != mined {
			return errL1BranchRecoveryInProgress
		}
		return nil
	}
	if err := verify(oldBlock); err != nil {
		t.Fatal(err)
	}
	frontier := &rgb11RecoveryFrontier{epoch: manager.l1CarrierReorgEpoch.Load(), requireExactTip: true,
		requireMined: &oldBlock, minedRecipientPoint: point}
	if _, err := scope.checkRGB11SpendFrontierLocked(frontier); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("an old block cursor or txid by itself authorized client receipt: %v", err)
	}

	// B's archived completion may have already removed its independent
	// claim, while A was unable to save RS_CLOSED before restart. The old
	// inclusion becomes a non-blocking observation target.
	if err := locker.deleteWithProtectedInputs(rgb11SpliceRecipientKey(point)); err != nil {
		t.Fatal(err)
	}
	if locker.isProtectedL1Input(point) {
		t.Fatal("the terminal receipt must not preserve an artificial spend-blocking claim")
	}
	chain := []l1CarrierPoint{anchor, replacement}
	raw := map[string]string{replacement.Hash: replacementRaw}
	tail := replacement
	for i := 0; i < l1CarrierHistorySize; i++ {
		next, serialized := l1CarrierFixtureBlock(t, tail, &wire.OutPoint{Index: uint32(i + 10)}, uint32(40+i))
		tail = next
		chain = append(chain, tail)
		raw[tail.Hash] = serialized
	}
	monitor = manager.newL1CarrierMonitor()
	if err := monitor.load(); err != nil {
		t.Fatal(err)
	}
	tip := l1CarrierFixtureTip(tail, chain, raw)
	for i := 0; i < len(chain); i++ {
		ready, err := monitor.consume(ctx, tip, true, effects)
		if err != nil {
			t.Fatal(err)
		}
		if ready {
			break
		}
	}
	monitor = manager.newL1CarrierMonitor()
	if err := monitor.load(); err != nil {
		t.Fatal(err)
	}
	if monitor.cursor.last() != tail || monitor.cursor.Blocks[0].Height <= replacement.Height ||
		monitor.cursor.SpliceRecipients[point] != replacement ||
		monitor.cursor.SpliceRecipientWitnesses[point] != tx.WitnessHash().String() ||
		monitor.cursor.SpliceRecipientRechecks[point] {
		t.Fatalf("the replacement inclusion fell out of the ordinary window and was lost after B completed: %+v", monitor.cursor)
	}
	// Simulate existing RGB proof re-observation completing the normal fork
	// latch. Wallet-wide readiness must not become proof of the old inclusion.
	if err := monitor.acknowledgeFork(); err != nil {
		t.Fatal(err)
	}
	if err := manager.requireRGB11SpliceRecvFrontier(); err != nil {
		t.Fatal(err)
	}
	if err := verify(oldBlock); !errors.Is(err, errL1BranchRecoveryInProgress) {
		t.Fatalf("archived old inclusion survived a known same-witness replacement: %v", err)
	}
	if err := verify(replacement); err != nil {
		t.Fatalf("the independently applied replacement inclusion is usable: %v", err)
	}
}
