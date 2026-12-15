package wallet

import (
	"context"
	"errors"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"reflect"
	"testing"
)

type rgb11ConflictValidWrongRaw struct {
	rgb11wallet.BitcoinEvidenceProvider
	txid string
	raw  []byte
}

func (e *rgb11ConflictValidWrongRaw) GetRawTx(txid string) ([]byte, error) {
	if txid == e.txid {
		return append([]byte(nil), e.raw...), nil
	}
	return e.BitcoinEvidenceProvider.GetRawTx(txid)
}
func TestRGB11ConflictCandidateRejectsValidWrongHash(t *testing.T) {
	f := newRGB11ConflictFixture(t, false)
	f.publish(t, true)
	f.sender.rgbManager.evidence = &rgb11ConflictValidWrongRaw{BitcoinEvidenceProvider: f.evidence, txid: f.rival.TxHash().String(), raw: f.pending.SignedTx}
	if _, err := f.sender.RefreshRGB11State(context.Background()); err == nil {
		t.Fatal("valid different raw transaction accepted for rival hash")
	}
	if !reflect.DeepEqual(f.before.ProjectionRecords, f.snapshot(t).ProjectionRecords) {
		t.Fatal("wrong hash changed projection")
	}
	f.assertProtected(t)
}
func TestRGB11ConflictCandidateOwnWitnessPrecommit(t *testing.T) {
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
	// Same tip and same fee outspend; only the original witness changes.
	f.evidence.setStatus(f.pending.State.WitnessTxID, rgb11wallet.BitcoinTxStatus{TxID: f.pending.State.WitnessTxID, InMempool: true})
	err = f.sender.rgbManager.importRGB11ReservationSnapshotWithBaseline(ctx, resolved.snapshot, resolved.tickerInfos, resolved.lockReasons, &plan, resolved.checkEvidence, current)
	if err == nil {
		t.Fatal("changed original witness did not invalidate terminal candidate")
	}
	if !reflect.DeepEqual(current.ProjectionRecords, f.snapshot(t).ProjectionRecords) {
		t.Fatal("stale witness changed projection")
	}
	f.assertProtected(t)
}
func TestRGB11ConflictCandidateRejectsIncompleteAuthoritativeRecovery(t *testing.T) {
	f := newRGB11ConflictFixture(t, false)
	pack, err := rgb11wallet.RecoveryPackageFromSnapshot(f.beforePrepare, 0)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := pack.WalletSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err = f.sender.rgbManager.importSelectedRGB11AccountRecoverySnapshot(snapshot); err == nil {
		t.Fatal("older recovery erased signed local responsibility")
	}
	if !reflect.DeepEqual(f.before.ProjectionRecords, f.snapshot(t).ProjectionRecords) {
		t.Fatal("incomplete recovery changed projection")
	}
	f.assertProtected(t)
}
func TestRGB11ConflictCandidateInterruptedBeforeDirtyReload(t *testing.T) {
	f := newRGB11ConflictFixture(t, false)
	ctx := context.Background()
	scope := coreSelectedRGBScope(f.sender)
	if err := f.sender.SyncAccountManagementState(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.sender.WaitAccountBackup(ctx, rgb11AccountManagedProviderID, scope); err != nil {
		t.Fatalf("pre-conflict backup was not confirmed: %v", err)
	}
	before := rgb11LocalModuleForTest(t, f.sender)
	f.publish(t, true)
	result, err := f.sender.RefreshRGB11State(ctx)
	if !errors.Is(err, ErrRGB11Inconsistent) || result == nil || result.Conflicted != 1 ||
		!containsString(result.Inconsistent, f.carrier) {
		t.Fatalf("public refresh did not commit the expected conflict: result=%+v err=%v", result, err)
	}
	committed := rgb11LocalModuleForTest(t, f.sender)
	if committed.Generation <= before.Generation || committed.Confirmed != before.Confirmed {
		t.Fatalf("local conflict must advance the generation before confirmation: before=%d/%d committed=%d/%d",
			before.Generation, before.Confirmed, committed.Generation, committed.Confirmed)
	}
	f.sender.rgbManager.scopeStates.stopReconciliations()
	runtime, err := newRGB11Manager(f.sender, f.sender.db, f.sender.utxoLockerL1, f.evidence)
	if err != nil {
		t.Fatal(err)
	}
	f.sender.rgbManager = runtime
	runtime.scopeStates.stopReconciliations()
	if err = runtime.selectRGB11Scope(); err != nil {
		t.Fatal(err)
	}
	f.sender.mutex.Lock()
	f.sender.accountProfile = nil
	err = f.sender.loadAccountManagementProfileLocked()
	f.sender.mutex.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if !rgb11LocalModulePendingForTest(t, f.sender) {
		t.Fatal("interrupted dirty write falsely reported synchronized")
	}
	reloaded := rgb11LocalModuleForTest(t, f.sender)
	if reloaded.Generation != committed.Generation || reloaded.Confirmed != committed.Confirmed {
		t.Fatal("runtime reload changed the committed and confirmed generations")
	}
	if f.journal(t).State.Status != "conflicted" {
		t.Fatal("local committed journal lost on runtime reload")
	}
	if err = f.sender.SyncAccountManagementState(ctx); err != nil {
		t.Fatalf("existing restart barrier cannot reconcile local closure: %v", err)
	}
	if err = f.sender.WaitAccountBackup(ctx, rgb11AccountManagedProviderID, scope); err != nil {
		t.Fatalf("reconciled closure remains unverified: %v", err)
	}
	if rgb11LocalModuleForTest(t, f.sender).Confirmed < committed.Generation {
		t.Fatal("explicit sync did not confirm the committed conflict generation")
	}
	proof, err := f.sender.rgbManager.projectionStore.LoadProof(f.carrier, f.asset)
	if err != nil || proof.Status != "inconsistent" || f.journal(t).State.Status != "conflicted" {
		t.Fatal("barrier discarded committed quarantine")
	}
	f.assertImmutable(t)
}
