package wallet

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestRGB11ConflictCandidateLocalBaseline(t *testing.T) {
	f := newRGB11ConflictFixture(t, true)
	f.publish(t, true)
	ctx := context.Background()
	current := f.snapshot(t)
	candidate, _, err := f.sender.rgbManager.buildRGB11RefreshCandidate(ctx, current, 0)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := f.sender.rgbManager.resolveRGB11RecoveryProjection(ctx, candidate)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := f.sender.rgbManager.rgb11SnapshotLockPlan(current, resolved.snapshot, resolved.lockReasons)
	if err != nil {
		t.Fatal(err)
	}
	p := f.journal(t)
	p.State.MinConfirmations = 2
	if err = f.sender.rgbManager.projectionStore.SavePendingTransferState(p); err != nil {
		t.Fatal(err)
	}
	newer := f.snapshot(t)
	locks := f.sender.utxoLockerL1.GetLockedUtxoList()
	key := []byte(GetResvKey(RESV_TYPE_RGB11, rgb11TransferResvID(f.sender.rgbManager.rgb11ScopeKey(), "send:"+p.State.TransferID)))
	common, err := f.sender.db.Read(key)
	if err != nil {
		t.Fatal(err)
	}
	err = f.sender.rgbManager.importRGB11ReservationSnapshotWithBaseline(ctx, resolved.snapshot, resolved.tickerInfos, resolved.lockReasons, &plan, resolved.checkEvidence, current)
	if !errors.Is(err, errRGB11StaleLocal) {
		t.Fatalf("old conflict candidate overwrote new local baseline: %v", err)
	}
	p = f.journal(t)
	if p.State.Status != "broadcast" || p.State.MinConfirmations != 2 {
		t.Fatal("concurrent local obligation lost")
	}
	raw, err := f.sender.db.Read(key)
	if err != nil || !bytes.Equal(raw, common) || !reflect.DeepEqual(newer.ProjectionRecords, f.snapshot(t).ProjectionRecords) ||
		!reflect.DeepEqual(locks, f.sender.utxoLockerL1.GetLockedUtxoList()) {
		t.Fatalf("stale candidate modified a newer private/common/Locker generation: %v", err)
	}
	f.assertProtected(t)
}

func TestRGB11CoherentReservationDisagreementIsNotAStaleCandidate(t *testing.T) {
	f := newRGB11ConflictFixture(t, true)
	current := f.snapshot(t)
	runtime := f.sender.rgbManager
	pending := f.journal(t)
	key := []byte(GetResvKey(RESV_TYPE_RGB11, rgb11TransferResvID(runtime.rgb11ScopeKey(), "send:"+pending.State.TransferID)))
	raw, err := f.sender.db.Read(key)
	if err != nil {
		t.Fatal(err)
	}
	var common RGB11TransferReservation
	if err := DecodeFromBytes(raw, &common); err != nil || common.State == nil {
		t.Fatalf("no authoritative send to mutate: %v", err)
	}
	common.State.MinConfirmations++
	disagrees, err := EncodeToBytes(&common)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.sender.db.Write(key, disagrees); err != nil {
		t.Fatal(err)
	}
	err = runtime.importRGB11ReservationSnapshotWithBaseline(context.Background(), current, nil, nil, nil, nil, current)
	if !errors.Is(err, ErrRGB11Inconsistent) || errors.Is(err, errRGB11StaleLocal) {
		t.Fatalf("real same-generation conflict was treated as stale or accepted: %v", err)
	}
	after, err := f.sender.db.Read(key)
	if err != nil || !bytes.Equal(after, disagrees) || !reflect.DeepEqual(current.ProjectionRecords, f.snapshot(t).ProjectionRecords) {
		t.Fatalf("the genuine disagreement was overwritten: %v", err)
	}
	f.assertProtected(t)
}
