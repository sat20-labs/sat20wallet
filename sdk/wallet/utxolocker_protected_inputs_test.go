package wallet

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

func TestUTXOLockerBusinessInputIsPublishedWithJournal(t *testing.T) {
	kv := newMemoryKVDB()
	db := &failProtectedInputFlushDB{memoryKVDB: kv}
	a := NewUtxoLocker(db, nil, L1_NETWORK_BITCOIN)
	b := NewUtxoLocker(db, nil, L1_NETWORK_BITCOIN)
	const point = "business:0"
	key, value := []byte("business-journal"), []byte("verified")
	if err := a.LockUtxo(point, common.UtxoLockManual); err != nil {
		t.Fatal(err)
	}
	if err := b.Init(); err != nil {
		t.Fatal(err)
	}
	db.fail = true
	if err := a.putWithProtectedInputs(key, value, map[string]struct{}{point: {}}); err == nil {
		t.Fatal("accepted a failed commit")
	}
	if _, err := db.Read(key); !errors.Is(err, indexer.ErrKeyNotFound) || a.isProtectedL1Input(point) {
		t.Fatalf("partial commit: %v", err)
	}
	db.fail = false
	if err := a.putWithProtectedInputs(key, value, map[string]struct{}{point: {}}); err != nil {
		t.Fatal(err)
	}
	if err := a.unlockManualL1Utxo(point); err != nil {
		t.Fatal(err)
	}
	if err := b.Reload(""); err != nil {
		t.Fatal(err)
	}
	if !b.IsLocked(point) || !b.isProtectedL1Input(point) || b.IsLocked("other:0") {
		t.Fatal("business claim did not survive manual unlock and cross-context refresh")
	}
}

type failProtectedInputFlushDB struct {
	*memoryKVDB
	fail bool
}

func (db *failProtectedInputFlushDB) NewAtomicWriteBatch() indexer.WriteBatch {
	batch := db.memoryKVDB.NewAtomicWriteBatch()
	if db.fail {
		return &failProtectedInputFlush{WriteBatch: batch}
	}
	return batch
}

type failProtectedInputFlush struct{ indexer.WriteBatch }

func (*failProtectedInputFlush) Flush() error { return errors.New("test: business write failed") }

func TestUTXOLockerReloadRejectsPartialMap(t *testing.T) {
	db := newMemoryKVDB()
	locker := NewUtxoLocker(db, nil, L1_NETWORK_BITCOIN)
	if err := locker.LockUtxo("present:0", common.UtxoLockManual); err != nil {
		t.Fatal(err)
	}
	if err := locker.Init(); err != nil {
		t.Fatal(err)
	}
	badKey := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, "000-bad"))
	if err := db.Write(badKey, []byte("broken lock")); err != nil {
		t.Fatal(err)
	}
	if err := saveLastLockTime(db, L1_NETWORK_BITCOIN, locker.refreshTime+1); err != nil {
		t.Fatal(err)
	}
	if err := locker.Reload(""); err == nil {
		t.Fatal("accepted a partial lock table")
	}
	if !locker.IsLocked("present:0") || !locker.IsLocked("unknown:0") ||
		locker.CheckUtxos([]string{"unknown:0"}) != "unknown:0" ||
		locker.CheckUtxos([]string{""}) == "" {
		t.Fatal("unreliable lock table was treated as usable")
	}
	if snapshot, err := locker.GetLockedUtxoListV2(); err == nil || snapshot != nil {
		t.Fatalf("unreadable locker returned a usable snapshot: %v, %v", snapshot, err)
	}
	if err := locker.TryReserve([]string{"unknown:0"}, "fee", "op"); err == nil {
		t.Fatal("reservation treated unreadable locker as free")
	}
	if err := db.Delete(badKey); err != nil {
		t.Fatal(err)
	}
	if err := locker.Reload(""); err != nil {
		t.Fatal(err)
	}
	if !locker.IsLocked("present:0") || locker.IsLocked("unknown:0") {
		t.Fatal("healthy lock table did not recover")
	}
}

// A source update/delete cannot release another source, while a confirmed
// spend retires all claims until that block is disconnected.
func TestUTXOLockerManagedInputOwnersAndRewind(t *testing.T) {
	db := newMemoryKVDB()
	locker := NewUtxoLocker(db, nil, L1_NETWORK_BITCOIN)
	out := wire.OutPoint{Index: 1}
	point := out.String()
	sourceA, sourceB := []byte("source-a"), []byte("source-b")
	for _, owner := range [][]byte{sourceA, sourceB} {
		if err := locker.putWithProtectedInputs(owner, []byte("business"), map[string]struct{}{point: {}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := locker.deleteWithProtectedInputs(sourceA); err != nil {
		t.Fatal(err)
	}
	if !locker.IsLocked(point) {
		t.Fatal("deleting one source released a distinct owner")
	}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&out, nil, nil))
	if _, err := locker.checkBitcoinBlock([]*btcutil.Tx{btcutil.NewTx(tx)}, 8); err != nil {
		t.Fatal(err)
	}
	if list, err := locker.GetLockedUtxoListV2(); err != nil || list[point] ||
		locker.CheckUtxos([]string{point}) != point || !locker.IsLocked(point) {
		t.Fatalf("confirmed spend must not be an active lock but also must not be selectable from stale data: %v, %v", list, err)
	}
	manager := &Manager{utxoLockerL1: locker}
	if err := manager.CheckSTPBaseInputs([]string{point}); err == nil {
		t.Fatal("explicit fresh use selected a confirmed spend")
	}
	if err := manager.needProoflessRecoveryOutpoints([]string{point}); err != nil {
		t.Fatalf("historical proofless recovery must verify its real spender, not reject early: %v", err)
	}
	reopened := NewUtxoLocker(db, nil, L1_NETWORK_BITCOIN)
	if err := reopened.Init(); err != nil {
		t.Fatal(err)
	}
	if err := reopened.rewindConfirmedInputs(7); err != nil {
		t.Fatal(err)
	}
	if list, err := reopened.GetLockedUtxoListV2(); err != nil || !list[point] ||
		reopened.CheckUtxos([]string{point}) != point || !reopened.IsLocked(point) {
		t.Fatalf("rewind did not reactivate the surviving source: %v, %v", list, err)
	}
	if err := reopened.deleteWithProtectedInputs(sourceB); err != nil {
		t.Fatal(err)
	}
	if reopened.IsLocked(point) {
		t.Fatal("last source did not retire its claim")
	}
}

// A fee lease with an RGB operation reason is not an allocation. Its real
// journal keeps custody until the original operation decides how to release it.
func TestL1RGBMarkerExcludesFeeLease(t *testing.T) {
	locker := NewUtxoLocker(newMemoryKVDB(), nil, L1_NETWORK_BITCOIN)
	fee := wire.OutPoint{Index: 1}
	carrier := wire.OutPoint{Index: 2}
	ordinary := wire.OutPoint{Index: 3}
	if err := locker.TryReserve([]string{fee.String()}, common.UtxoLockRGBPending, "fee-journal"); err != nil {
		t.Fatal(err)
	}
	if rgb, _, _, err := locker.l1MonitorWork(); err != nil || rgb {
		t.Fatalf("fee-only wallet activated RGB block work: rgb=%v, err=%v", rgb, err)
	}
	if err := locker.LockUtxo(carrier.String(), common.UtxoLockRGB); err != nil {
		t.Fatal(err)
	}
	if err := locker.LockUtxo(ordinary.String(), common.UtxoLockManual); err != nil {
		t.Fatal(err)
	}
	tx := wire.NewMsgTx(2)
	for _, point := range []wire.OutPoint{fee, carrier, ordinary} {
		tx.AddTxIn(wire.NewTxIn(&point, nil, nil))
	}
	matched, err := locker.checkBitcoinBlock([]*btcutil.Tx{btcutil.NewTx(tx)}, 19)
	if err != nil || len(matched) != 1 {
		t.Fatalf("wanted exact carrier match, got %v (%v)", matched, err)
	}
	if _, ok := matched[carrier.String()]; !ok || !locker.IsLocked(fee.String()) || locker.IsLocked(ordinary.String()) {
		t.Fatalf("carrier/fee/ordinary monitor routing differed: %v", matched)
	}
}

func TestUTXOLockerReservationRequiresExactExclusiveActiveClaim(t *testing.T) {
	database := newMemoryKVDB()
	locker := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	reopened := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	const point, fee, reason, operation = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff:0", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:0", "test-payment", "op"
	owner := []byte("owning-journal")
	other := []byte("other-journal")
	if err := reopened.Init(); err != nil {
		t.Fatal(err)
	}
	if err := locker.putWithProtectedInputs(owner, []byte("present"), map[string]struct{}{point: {}}); err != nil {
		t.Fatal(err)
	}
	if got := reopened.CheckUtxos([]string{fee, point}); got != point || !reopened.IsLocked(point) {
		t.Fatalf("cross-context claim missing from check: got %q", got)
	}
	if list, err := reopened.GetLockedUtxoListV2(); err != nil || !list[point] || list[fee] {
		t.Fatalf("cross-context claim missing from snapshot: list=%v err=%v", list, err)
	}
	if err := locker.LockUtxo(point, common.UtxoLockRGB); err != nil {
		t.Fatal(err)
	}
	points := []string{fee, point}
	if err := reopened.TryReserve(points, reason, operation, common.UtxoLockRGB); !errors.Is(err, ErrUtxoReserved) ||
		reopened.IsLocked(fee) {
		t.Fatalf("ordinary reserve accepted or partially modified an owned input: %v", err)
	}
	if err := reopened.tryReserveWithInputClaims(points, reason, operation,
		map[string]string{point: string(other)}, common.UtxoLockRGB); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("wrong durable owner accepted: %v", err)
	}
	reserve := func() error {
		return reopened.tryReserveWithInputClaims(points, reason, operation,
			map[string]string{point: string(owner)}, common.UtxoLockRGB)
	}
	if err := reserve(); err != nil {
		t.Fatal(err)
	}
	if err := reserve(); err != nil {
		t.Fatalf("exact reservation retry failed: %v", err)
	}
	if err := reopened.TryReserve(points, reason, operation, common.UtxoLockRGB); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("existing reservation ID bypassed active ownership: %v", err)
	}
	if err := locker.putWithProtectedInputs(other, []byte("present"), map[string]struct{}{point: {}}); err != nil {
		t.Fatal(err)
	}
	if err := reserve(); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("an unrelated active claim was ignored: %v", err)
	}
	if err := reopened.ReleaseReservation(points, operation); err != nil {
		t.Fatal(err)
	}
	if !reopened.IsLocked(point) || reopened.IsLocked(fee) {
		t.Fatal("release did not preserve business ownership independently")
	}
	if err := locker.deleteWithProtectedInputs(owner); err != nil {
		t.Fatal(err)
	}
	if err := locker.deleteWithProtectedInputs(other); err != nil {
		t.Fatal(err)
	}
	if err := reserve(); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("stale authorization no longer owns a live source: %v", err)
	}
	if err := reopened.TryReserve(points, reason, operation, common.UtxoLockRGB); err != nil {
		t.Fatalf("ordinary reserve was blocked after owner retirement: %v", err)
	}
}

func TestSTPNoProofUsesTheLocalCarrierRegistration(t *testing.T) {
	locker := NewUtxoLocker(newMemoryKVDB(), nil, L1_NETWORK_BITCOIN)
	// A no-proof check needs neither an RGB manager nor any account scans.
	manager := &Manager{utxoLockerL1: locker}
	out := wire.OutPoint{Index: 2}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&out, nil, nil))
	if err := manager.VerifySTPChannelInputsWithoutProof(tx); err != nil {
		t.Fatalf("plain input failed without any RGB scope: %v", err)
	}
	if err := locker.LockUtxo(out.String(), common.UtxoLockRGB); err != nil {
		t.Fatal(err)
	}
	if err := manager.VerifySTPChannelInputsWithoutProof(tx); err == nil {
		t.Fatal("accepted a known local carrier without its proof")
	}
}
