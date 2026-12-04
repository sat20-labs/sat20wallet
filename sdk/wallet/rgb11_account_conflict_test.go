package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/account"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

type accountSettlementChain struct {
	*rgb11AddressEvidence
	tip rgb11wallet.BitcoinTip
	// Changing only the combined observation leaves all other candidate
	// evidence intact and exercises the exact check at the commit seam.
	target         string
	replaceOn      int
	targetReads    int
	replacement    []byte
	beforeApply    func()
	advanceAtFinal bool
	missingRaw     string
	missingReads   int
}

func (e *accountSettlementChain) GetTip() (*rgb11wallet.BitcoinTip, error) {
	tip := e.tip
	if e.beforeApply != nil && e.targetReads >= 3 {
		hook := e.beforeApply
		e.beforeApply = nil
		hook()
	}
	if e.advanceAtFinal && e.targetReads >= 3 {
		tip.Height++
		tip.BlockHash = strings.Repeat("d", 64)
	}
	return &tip, nil
}

func (e *accountSettlementChain) GetRawTx(txid string) ([]byte, error) {
	if e.missingRaw != "" && txid == e.missingRaw && e.targetReads >= 2 {
		e.missingReads++
		return nil, indexer.ErrKeyNotFound
	}
	return e.rgb11AddressEvidence.GetRawTx(txid)
}

func (e *accountSettlementChain) accountWitnessEvidence(txid string) (rgb11AccountWitnessEvidence, bool) {
	status, err := e.rgb11AddressEvidence.GetTxStatus(txid)
	if err != nil || status == nil || !status.Confirmed || status.BlockHeight <= 0 {
		return rgb11AccountWitnessEvidence{}, false
	}
	raw, err := e.rgb11AddressEvidence.GetRawTx(txid)
	if err != nil {
		return rgb11AccountWitnessEvidence{}, false
	}
	if txid == e.target {
		e.targetReads++
		if e.replaceOn > 0 && e.targetReads >= e.replaceOn {
			raw = bytes.Clone(e.replacement)
		}
	}
	block := l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}
	return rgb11AccountWitnessEvidence{raw: raw, block: block, confirmations: status.Confirmations}, block.valid()
}

func seedAccountSettlementFrontier(t *testing.T, owner *Manager, blocks ...l1CarrierPoint) *l1CarrierMonitor {
	t.Helper()
	m := owner.newL1CarrierMonitor()
	if m == nil {
		t.Fatal("fixture must use the wallet's shared verified L1 consumer")
	}
	tip := blocks[len(blocks)-1]
	if err := m.save(l1CarrierCursor{Blocks: blocks, RGBPublished: true}, tip, "install already-consumed account test branch"); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRGB11AccountConflictSameConfirmedWitness(t *testing.T) {
	owner, _, chain, _, settled, _ := newRGB11HistoryErrorFixture(t)
	before, err := rgb11HistReadSnapshot(owner.rgbManager)
	if err != nil {
		t.Fatal(err)
	}
	beforeLocks := owner.utxoLockerL1.GetLockedUtxoList()
	putStatus := func(status string) []byte {
		t.Helper()
		other := *before
		journal := *settled
		journal.State.Status = status
		other.ProjectionRecords, err = rgb11wallet.UpsertProjectionSnapshotPending(before.ProjectionRecords, &journal)
		if err != nil {
			t.Fatal(err)
		}
		pkg, err := rgb11wallet.RecoveryPackageFromSnapshot(&other, 0)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := rgb11wallet.EncodeRecoveryPackage(pkg)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	left, right := putStatus("pending"), putStatus("settled")
	catalog, err := owner.accountManagedDataCatalog()
	if err != nil {
		t.Fatal(err)
	}
	scope, err := owner.rgbManager.rgb11AccountManagedScopeID()
	if err != nil {
		t.Fatal(err)
	}
	catalog, err = accountScopeCatalog(catalog, scope)
	if err != nil {
		t.Fatal(err)
	}
	provider := &rgb11AccountManagedDataProvider{owner: owner}
	if result, exact, err := provider.mergeConfirmedWitness(catalog, scope, left, right); result != nil || exact != nil ||
		!errors.Is(err, ErrRGB11ConflictNeedsReview) {
		t.Fatalf("a client must preserve a backup conflict without linked chain proof: %v", err)
	}
	tip := owner.rgbManager.evidence.(*accountSettlementChain).tip
	owner.cfg.Mode = SERVER_NODE
	if err := owner.SaveBlockMonitorProgress(true, int(tip.Height), tip.BlockHash, 12); err != nil {
		t.Fatal(err)
	}
	for _, direction := range [][2][]byte{{left, right}, {right, left}} {
		result, exact, err := provider.mergeConfirmedWitness(catalog, scope, direction[0], direction[1])
		if err != nil || exact == nil || !bytes.Equal(result, right) {
			t.Fatalf("identical confirmed witness was not selected consistently: %v", err)
		}
		shallow := *exact
		shallow.required = 3
		owner.l1CarrierFrontierMu.Lock()
		anchored := owner.rgbManager.accountSettlementAnchoredLocked(&shallow)
		owner.l1CarrierFrontierMu.Unlock()
		if anchored {
			t.Fatal("at K=H a longer transient branch cannot supply confirmation depth")
		}
	}
	raw := changedAccountSettlementWitness(t, settled.SignedTx, settled.State.WitnessTxID)
	chain.mu.Lock()
	chain.rawTx[settled.State.WitnessTxID] = bytes.Clone(raw)
	chain.mu.Unlock()
	result, _, err := provider.mergeConfirmedWitness(catalog, scope, left, right)
	if result != nil || !errors.Is(err, dkvsindexer.ErrWriteConflict) || !errors.Is(err, ErrRGB11ConflictNeedsReview) {
		t.Fatalf("same txid with different raw witness must require review: %v", err)
	}
	after, err := rgb11HistReadSnapshot(owner.rgbManager)
	if err != nil || !reflect.DeepEqual(before, after) ||
		!reflect.DeepEqual(beforeLocks, owner.utxoLockerL1.GetLockedUtxoList()) || chain.broadcastCount != 0 {
		t.Fatalf("conflict comparison mutated business data or broadcast: %v", err)
	}
}

func changedAccountSettlementWitness(t *testing.T, original []byte, txid string) []byte {
	t.Helper()
	var differentWitness wire.MsgTx
	if err := differentWitness.Deserialize(bytes.NewReader(original)); err != nil || !differentWitness.HasWitness() {
		t.Fatalf("test needs the full signed Bitcoin witness: %v", err)
	}
	found := false
	for _, input := range differentWitness.TxIn {
		for _, witness := range input.Witness {
			if len(witness) > 0 {
				witness[0] ^= 1
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	var raw bytes.Buffer
	if !found || differentWitness.Serialize(&raw) != nil || bytes.Equal(raw.Bytes(), original) ||
		differentWitness.TxHash().String() != txid {
		t.Fatal("test must keep the same txid but not the exact signed bytes")
	}
	return raw.Bytes()
}

var errRGB11ExactImportFlush = errors.New("injected exact RGB account import flush failure")

type rgb11ExactImportFlushDB struct {
	indexer.KVDB
	prefix []byte
	failed bool
}

type rgb11ExactImportFlushBatch struct {
	indexer.WriteBatch
	db  *rgb11ExactImportFlushDB
	rgb bool
}

func (db *rgb11ExactImportFlushDB) NewAtomicWriteBatch() indexer.WriteBatch {
	return &rgb11ExactImportFlushBatch{WriteBatch: db.KVDB.(indexer.AtomicWriteBatchDB).NewAtomicWriteBatch(), db: db}
}

func (b *rgb11ExactImportFlushBatch) Put(key, value []byte) error {
	b.rgb = b.rgb || bytes.HasPrefix(key, b.db.prefix)
	return b.WriteBatch.Put(key, value)
}

func (b *rgb11ExactImportFlushBatch) Flush() error {
	if b.rgb && !b.db.failed {
		b.db.failed = true
		return errRGB11ExactImportFlush
	}
	return b.WriteBatch.Flush()
}

func TestRGB11AccountSyncConfirmedWitnessRetiresCarrierAtTrustedFrontier(t *testing.T) {
	ctx := context.Background()
	f := newRGB11ConflictFixture(t, false)
	owner := f.sender
	runtime := owner.rgbManager
	signed := f.journal(t)
	signed.State.Status, signed.State.AckStatus = rgb11StatusBroadcastAttempted, "accepted-out-of-band"
	if err := runtime.projectionStore.SavePendingTransferState(signed); err != nil {
		t.Fatal(err)
	}
	if err := runtime.signRGB11OrdinaryBatch([]*rgb11wallet.PendingTransfer{signed}); err != nil {
		t.Fatal(err)
	}
	var tokenCheck *accountSettlementChain
	var priorRGB *rgb11ImportState
	if err := owner.SyncAccountManagementState(ctx); err != nil {
		t.Fatalf("publish baseline before on-chain observation: %v", err)
	}
	scope, err := runtime.rgb11AccountManagedScopeID()
	if err != nil {
		t.Fatal(err)
	}
	rc, ok := owner.http.(*rgb11MemoryDKVSHTTP)
	if !ok {
		t.Fatal("fixture lacks the account's verified DKVS endpoint")
	}
	if err := owner.runAccountOperation(ctx, func() error {
		// Hold account application dispatch only while installing the two
		// independently valid device images. The real DKVS and import flows
		// below still do their ordinary validation, signing and CAS.
		f.exposeSignedWitness(t, signed.SignedTx, 0)
		if _, err := runtime.RefreshRGB11State(ctx); err != nil {
			t.Fatalf("observe the signed mempool witness locally: %v", err)
		}
		pending := f.journal(t)
		if pending.State.Status != "pending" && pending.State.Status != "broadcast" {
			t.Fatalf("unexpected local pre-confirmation state: %s", pending.State.Status)
		}
		if lock := owner.utxoLockerL1.GetLockedUtxoList()[f.carrier]; lock == nil || lock.ReservationID != pending.ReservationID {
			t.Fatal("fixture lost the previous carrier owner")
		}
		current := f.snapshot(t)
		priorRGB = &rgb11ImportState{snapshot: current, locks: map[string]*LockedUtxo{
			f.carrier: owner.utxoLockerL1.GetLockedUtxoList()[f.carrier],
		}}
		selected := *current
		witness := *pending
		witness.State.Status = "settled"
		selected.ProjectionRecords, err = rgb11wallet.UpsertProjectionSnapshotPending(current.ProjectionRecords, &witness)
		if err != nil {
			return err
		}
		pkg, err := rgb11wallet.RecoveryPackageFromSnapshot(&selected, 0)
		if err != nil {
			return err
		}
		payload, err := rgb11wallet.EncodeRecoveryPackage(pkg)
		if err != nil {
			return err
		}
		owner.mutex.RLock()
		accountSnapshot, _, err := owner.captureAccountManagementSyncSnapshotBaseLocked()
		owner.mutex.RUnlock()
		if err != nil || accountSnapshot == nil {
			t.Fatalf("capture real account signer and scope: %v", err)
		}
		defer zeroBytes(accountSnapshot.secret)
		entry, err := accountEntry(accountSnapshot.secret, accountSnapshot.profile.AccountID, rgb11AccountManagedProviderID, scope)
		if err != nil {
			return err
		}
		encoded, err := sealAccountPayload(accountSnapshot.secret, accountSnapshot.profile.AccountID, accountSnapshot.network, entry, payload)
		if err != nil {
			return err
		}
		store, err := owner.accountDKVSStore()
		if err != nil {
			return err
		}
		mutation, err := accountStateMutation(&accountSnapshot.profile, accountSnapshot.root, entry.Key, encoded)
		if err != nil {
			return err
		}
		// Simulate the other device's actual signed account write, with no
		// ACK origin on this device. No fake local account receipt is inserted.
		if _, err := store.updateWithOutboxOrigin([]string{entry.Key}, func(observed map[string]*dkvsValue, _ map[string]uint64) ([]dkvsValueMutation, error) {
			if observed[entry.Key] == nil {
				t.Fatal("fixture lacks the common, verified backup baseline")
			}
			return []dkvsValueMutation{mutation}, nil
		}, dkvsOutboxOrigin{}); err != nil {
			return err
		}
		rc.mu.Lock()
		peer := cloneRGB11DKVSRecord(rc.records[entry.Key])
		rc.mu.Unlock()
		if peer == nil || !bytes.Equal(peer.Value, encoded) {
			t.Fatal("fixture failed to publish and preserve the other device's actual record")
		}

		blockHash := strings.Repeat("a", 64)
		tip := rgb11wallet.BitcoinTip{Height: 10, BlockHash: blockHash}
		ancestor := l1CarrierPoint{Height: 9, Hash: strings.Repeat("9", 64)}
		branch := seedAccountSettlementFrontier(t, owner, ancestor, l1CarrierPoint{Height: tip.Height, Hash: tip.BlockHash})
		oldCursor := *branch.cursor
		tokenCheck = &accountSettlementChain{rgb11AddressEvidence: f.evidence, tip: tip}
		runtime.evidence = tokenCheck
		txid := signed.State.WitnessTxID
		f.exposeSignedWitness(t, signed.SignedTx, 1)
		f.evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{TxID: txid, Confirmed: true, Confirmations: 1, BlockHeight: tip.Height, BlockHash: strings.Repeat("c", 64)})
		locks := owner.utxoLockerL1.GetLockedUtxoList()
		beforeAccount, err := owner.readAccountLocal(accountSnapshot.profile.AccountID, entry.Provider, entry.Scope)
		if err != nil || beforeAccount == nil || beforeAccount.Baseline == nil {
			t.Fatalf("fixture lost its actual local account backup baseline: %v", err)
		}
		assertPendingUntouched := func() {
			t.Helper()
			if rgb11SnapshotChanged(current, f.snapshot(t)) || !reflect.DeepEqual(locks, owner.utxoLockerL1.GetLockedUtxoList()) {
				t.Fatal("unproven settlement changed the source journal, amount or lock")
			}
			local, err := owner.readAccountLocal(accountSnapshot.profile.AccountID, entry.Provider, entry.Scope)
			if err != nil || local == nil || local.Restoring || local.Generation != beforeAccount.Generation ||
				local.Baseline == nil || dkvsindexer.RecordHash(local.Baseline) != dkvsindexer.RecordHash(beforeAccount.Baseline) ||
				!bytes.Equal(local.Value, beforeAccount.Value) {
				t.Fatalf("unproven settlement left a new restore receipt or replaced old account bytes: %v", err)
			}
		}
		// The client has no locally linked history for an automatic merge.
		// Core may use only its exact current consumed block as authority.
		if err := owner.syncAccountModules(ctx); !errors.Is(err, ErrRGB11ConflictNeedsReview) {
			t.Fatalf("client resolved a backup disagreement from status alone: %v", err)
		}
		assertPendingUntouched()
		owner.cfg.Mode = SERVER_NODE
		if err := owner.SaveBlockMonitorProgress(true, int(tip.Height), tip.BlockHash, 12); err != nil {
			return err
		}
		// Stable tip by itself does not authenticate this tx's block.
		if err := owner.syncAccountModules(ctx); !errors.Is(err, ErrRGB11ConflictNeedsReview) {
			t.Fatalf("noncanonical inclusion escaped real sync: %v", err)
		}
		assertPendingUntouched()
		visible := false
		for _, module := range owner.GetAccountManagementStatus().Modules {
			if module.Provider == entry.Provider && module.Scope == entry.Scope {
				visible = module.LastErrorCode == accountManualReviewRequired && module.BackupState == "conflict" && !module.WriteAllowed
			}
		}
		if !visible {
			t.Fatal("background account status did not expose the stable manual-review code")
		}
		f.evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{TxID: txid, Confirmed: true, Confirmations: 1, BlockHeight: tip.Height, BlockHash: blockHash})
		tokenCheck.target = txid
		tokenCheck.missingRaw = allocationOutpointTxID(f.carrier)
		if err := owner.syncAccountModules(ctx); !errors.Is(err, ErrRGB11ConflictNeedsReview) || tokenCheck.missingReads == 0 {
			t.Fatalf("a mid-validation missing historical raw producer did not preserve the conflict: raw reads=%d err=%v", tokenCheck.missingReads, err)
		}
		assertPendingUntouched()
		local, err := owner.readAccountLocal(accountSnapshot.profile.AccountID, entry.Provider, entry.Scope)
		if err != nil || local == nil || !local.Conflict || local.LastErrorCode != accountManualReviewRequired ||
			!bytes.Equal(local.ConflictValue, peer.Value) {
			t.Fatalf("mid-validation raw failure did not preserve the peer ciphertext: %v", err)
		}
		if err := owner.CheckAccountWrite(entry.Provider, entry.Scope); !errors.Is(err, dkvsindexer.ErrWriteConflict) {
			t.Fatalf("mid-validation raw failure reopened the conflicted scope: %v", err)
		}
		tokenCheck.missingRaw, tokenCheck.targetReads = "", 0
		tokenCheck.replacement = changedAccountSettlementWitness(t, signed.SignedTx, txid)
		// Selection and the resolver see the same atomic chain record. Only
		// the final combined source read substitutes the signed witness.
		tokenCheck.replaceOn = 3
		if err := owner.syncAccountModules(ctx); !errors.Is(err, ErrRGB11ConflictNeedsReview) || tokenCheck.targetReads < tokenCheck.replaceOn {
			t.Fatalf("same txid with different bytes not rejected by actual import: atomic reads=%d err=%v", tokenCheck.targetReads, err)
		}
		assertPendingUntouched()
		tokenCheck.replaceOn, tokenCheck.targetReads = 0, 0
		tokenCheck.advanceAtFinal = true
		if err := owner.syncAccountModules(ctx); !errors.Is(err, ErrRGB11ConflictNeedsReview) {
			t.Fatalf("a later tip did not preserve the unresolved account conflict: %v", err)
		}
		assertPendingUntouched()
		blocked, err := owner.readAccountLocal(accountSnapshot.profile.AccountID, entry.Provider, entry.Scope)
		if err != nil || blocked == nil || !blocked.Conflict || blocked.LastErrorCode != accountManualReviewRequired ||
			!bytes.Equal(blocked.ConflictValue, peer.Value) {
			t.Fatalf("evidence race lost the duplicate remote record or stable conflict: %v", err)
		}
		if err := owner.CheckAccountWrite(entry.Provider, entry.Scope); !errors.Is(err, dkvsindexer.ErrWriteConflict) {
			t.Fatalf("evidence race reopened the conflicted scope: %v", err)
		}
		tokenCheck.advanceAtFinal, tokenCheck.targetReads = false, 0
		rewound := false
		tokenCheck.beforeApply = func() {
			// This GetTip already has its original response. The verified
			// branch can be retired before the import acquires its local
			// final publication gates, even with identical projection bytes.
			conflict := l1CarrierPoint{Height: oldCursor.last().Height, Hash: strings.Repeat("f", 64)}
			if err := branch.stageRewind(&ancestor, conflict, "same-source"); err != nil {
				t.Fatal(err)
			}
			if err := branch.finishRewind(ctx, l1CarrierEffects{rewind: owner.RewindL1State}); err != nil {
				t.Fatal(err)
			}
			rewound = true
			// Model the same original branch later replaying its window.
			// Persisted hashes alone now look identical; the epoch must
			// still invalidate the response captured before the rewind.
			if err := branch.saveGuarded(oldCursor, oldCursor.last(), "confirmed branch returned in fixture"); err != nil {
				t.Fatal(err)
			}
		}
		if err := owner.syncAccountModules(ctx); !rewound || !errors.Is(err, ErrRGB11ConflictNeedsReview) {
			t.Fatalf("import restored a spent marker after a real prior rewind: rewound=%v err=%v", rewound, err)
		}
		assertPendingUntouched()
		assertManualLock := func() {
			t.Helper()
			assertPendingUntouched()
			row, err := owner.readAccountLocal(accountSnapshot.profile.AccountID, entry.Provider, entry.Scope)
			if err != nil || row == nil || !hasRGB11ManualReview(row) || !bytes.Equal(row.ConflictValue, peer.Value) {
				t.Fatalf("the failed exact import discarded its durable manual review or peer bytes: %v", err)
			}
			if err := owner.CheckAccountWrite(entry.Provider, entry.Scope); !errors.Is(err, dkvsindexer.ErrWriteConflict) {
				t.Fatalf("a failed import reopened the conflicted scope: %v", err)
			}
		}
		state, err := runtime.GetRGB11State()
		if err != nil || state == nil || len(state.TickerInfos) != 1 {
			t.Fatalf("fixture needs its original public registration: %+v %v", state, err)
		}
		id, err := rgb11wallet.RGB11ContractIDHex(state.TickerInfos[0].ContractID)
		if err != nil {
			t.Fatal(err)
		}
		registryKey, err := rgb11wallet.RGB11RegistryKey(id)
		if err != nil {
			t.Fatal(err)
		}
		rc.mu.Lock()
		registration := rc.records[registryKey]
		delete(rc.records, registryKey)
		rc.mu.Unlock()
		if registration == nil {
			t.Fatal("missing independently authenticated public registration in control")
		}
		tokenCheck.targetReads = 0
		missingPublic := owner.syncAccountModules(ctx)
		rc.mu.Lock()
		rc.records[registryKey] = registration
		rc.mu.Unlock()
		if !errors.Is(missingPublic, ErrRGB11PublicRegistrationRequired) {
			t.Fatalf("lost public registration did not fail the actual selected import before proof resolution: %v", missingPublic)
		}
		assertManualLock()
		tokenCheck.targetReads = 0
		fail := &rgb11ExactImportFlushDB{KVDB: owner.db, prefix: []byte("rgb11-" + runtime.rgb11ScopeKey() + "-")}
		owner.db = fail
		flushErr := owner.syncAccountModules(ctx)
		owner.db = fail.KVDB
		if !fail.failed || !errors.Is(flushErr, errRGB11ExactImportFlush) || tokenCheck.targetReads < 3 {
			t.Fatalf("actual business flush failure was replaced with a generic verdict: reads=%d hit=%v cause=%v",
				tokenCheck.targetReads, fail.failed, flushErr)
		}
		assertManualLock()
		// Positive: this device merely mirrored an older directory delete.
		// On a later active directory and exact canonical witness, the
		// business may settle and the new live directory is not rewritten.
		directoryKey, err := account.ManagedIndexKey(accountSnapshot.profile.AccountID)
		if err != nil {
			return err
		}
		if err := store.SyncCurrent(directoryKey); err != nil {
			return err
		}
		tombstone, err := setFixtureRGB11DirectoryDeletion(store, accountSnapshot, directoryKey, entry.Key, true)
		if err != nil {
			return err
		}
		if err := owner.syncAccountModules(ctx); err != nil {
			return err
		}
		requireFixtureRGB11DirectoryVersion(t, owner, accountSnapshot, entry, directoryKey, tombstone, true)
		assertManualLock()
		reopened, err := setFixtureRGB11DirectoryDeletion(store, accountSnapshot, directoryKey, entry.Key, false)
		if err != nil {
			return err
		}
		if reopened <= tombstone {
			t.Fatal("test must publish a newer active directory")
		}
		tokenCheck.targetReads = 0
		if err := owner.syncAccountModules(ctx); err != nil {
			return err
		}
		requireFixtureRGB11DirectoryVersion(t, owner, accountSnapshot, entry, directoryKey, reopened, false)
		row, err := owner.readAccountLocal(accountSnapshot.profile.AccountID, entry.Provider, entry.Scope)
		if err != nil || row == nil || row.Baseline == nil || row.Restoring || row.Conflict ||
			row.LastErrorCode != "" || len(row.ConflictValue) != 0 || row.Generation != row.Confirmed || row.Baseline.Seq != peer.Seq ||
			dkvsindexer.RecordHash(row.Baseline) != dkvsindexer.RecordHash(peer) {
			t.Fatalf("did not import and confirm the exact existing backup revision: %v", err)
		}
		rc.mu.Lock()
		after := cloneRGB11DKVSRecord(rc.records[entry.Key])
		rc.mu.Unlock()
		if after == nil || after.Seq != peer.Seq || dkvsindexer.RecordHash(after) != dkvsindexer.RecordHash(peer) {
			t.Fatal("adopting an already confirmed same-witness remote entry rewrote its CAS")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if j := f.journal(t); j.State.Status != "settled" || !bytes.Equal(j.SignedTx, signed.SignedTx) {
		t.Fatal("sync did not install exact confirmed witness")
	}
	if spent, unavailable := owner.utxoLockerL1.l1InputState(f.carrier); !spent || !unavailable ||
		owner.utxoLockerL1.GetLockedUtxoList()[f.carrier] != nil {
		t.Fatal("sync must atomically retire and remember the carrier that Core already proved spent")
	}
	// Restore the pre-import business snapshot using the account provider's
	// rollback entry. A later local restore failure cannot reverse a Bitcoin
	// spend read on an unchanged canonical branch.
	confirmed := f.snapshot(t)
	applied := &rgb11ImportState{snapshot: confirmed, locks: map[string]*LockedUtxo{f.carrier: nil}}
	if err := runtime.restoreRGB11AccountSnapshotIfCurrentMode(priorRGB.snapshot, confirmed, false,
		&rgb11ImportSwap{from: applied, to: priorRGB, undo: true}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.reconcileRGB11Reservations(); err != nil {
		t.Fatal(err)
	}
	if spent, unavailable := owner.utxoLockerL1.l1InputState(f.carrier); !spent || !unavailable ||
		owner.utxoLockerL1.GetLockedUtxoList()[f.carrier] != nil {
		t.Fatal("restoring old account pending state reversed the confirmed spend or resurrected an owner")
	}
	// Simulate the old ordinary index returning the now spent outpoint.
	old := f.originals[f.carrier]
	f.rpc.outputs[f.carrier] = indexer.NewTxOutput(old.Value)
	f.rpc.outputs[f.carrier].OutPointStr = f.carrier
	f.rpc.outputs[f.carrier].OutValue.PkScript = bytes.Clone(old.PkScript)
	if err := owner.utxoLockerL1.TryReserve([]string{f.carrier}, "ordinary", "stale-indexer"); err == nil {
		t.Fatal("ordinary coin selection claimed the locally retired RGB input")
	}
	// A proven rewind before the containing block restores protection, not
	// immediate white-coin spendability while the new branch is being checked.
	f.hideSignedWitness(t)
	f.restoreInputs(t)
	tokenCheck.tip.BlockHash = strings.Repeat("e", 64)
	if err := owner.RewindL1State(9); err != nil {
		t.Fatal(err)
	}
	if spent, unavailable := owner.utxoLockerL1.l1InputState(f.carrier); spent || !unavailable {
		t.Fatal("rewind did not restore the former carrier as protected, not fungible fee input")
	}
	if err := owner.utxoLockerL1.TryReserve([]string{f.carrier}, "ordinary", "still-protected"); err == nil {
		t.Fatal("rewound RGB proof protection was lost")
	}
	if f.evidence.broadcastCount != 0 {
		t.Fatal("same-witness sync/recovery broadcast a transaction")
	}
}

func setFixtureRGB11DirectoryDeletion(store *dkvsStore, snapshot *accountManagementSyncSnapshot, directoryKey, entryKey string, deleted bool) (uint64, error) {
	// An independently signed, encrypted directory uses normal CAS.
	result, err := store.updateWithOutboxOrigin([]string{directoryKey}, func(observed map[string]*dkvsValue, _ map[string]uint64) ([]dkvsValueMutation, error) {
		old := observed[directoryKey]
		if old == nil {
			return nil, errors.New("signed directory baseline is missing")
		}
		index, err := account.OpenManagedIndex(snapshot.secret, snapshot.profile.AccountID, snapshot.network, old.Value)
		if err != nil {
			return nil, err
		}
		found := false
		for i, item := range index.Entries {
			if item.Key == entryKey {
				index.Entries[i].Deleted, found = deleted, true
			}
		}
		if !found {
			return nil, errors.New("scope is absent from signed account directory")
		}
		raw, err := account.SealManagedIndex(snapshot.secret, snapshot.profile.AccountID, snapshot.network, index, nil)
		if err != nil {
			return nil, err
		}
		mutation, err := accountStateMutation(&snapshot.profile, snapshot.root, directoryKey, raw)
		if err != nil {
			return nil, err
		}
		return []dkvsValueMutation{mutation}, nil
	}, dkvsOutboxOrigin{})
	if err != nil {
		return 0, err
	}
	if len(result) != 1 || result[0] == nil {
		return 0, errors.New("did not publish the signed directory update")
	}
	return result[0].Seq, nil
}

func requireFixtureRGB11DirectoryVersion(t *testing.T, owner *Manager, snapshot *accountManagementSyncSnapshot,
	entry account.ManagedEntry, directoryKey string, seq uint64, deleted bool) {
	t.Helper()
	local, err := owner.readAccountLocal(snapshot.profile.AccountID, "account", directoryKey)
	if err != nil || local == nil || local.Baseline == nil || local.Baseline.Seq != seq {
		t.Fatalf("normal sync did not acknowledge the verified directory revision %d: %v", seq, err)
	}
	index, err := account.OpenManagedIndex(snapshot.secret, snapshot.profile.AccountID, snapshot.network, local.Baseline.Value)
	selected, ok := accountEntryMap(index)[entry.Provider+"\x00"+entry.Scope]
	if err != nil || !ok || selected.Key != entry.Key || selected.Deleted != deleted {
		t.Fatalf("normal sync did not acknowledge the directory fact deleted=%t: %v", deleted, err)
	}
	actual := owner.http.(*rgb11MemoryDKVSHTTP)
	actual.mu.Lock()
	saved := cloneRGB11DKVSRecord(actual.records[directoryKey])
	actual.mu.Unlock()
	if saved == nil || saved.Seq != seq || dkvsindexer.RecordHash(saved) != dkvsindexer.RecordHash(local.Baseline) {
		t.Fatalf("local acknowledgment rewrote authoritative directory revision %d", seq)
	}
}

// Run the normal account sync against a higher signed directory copy with a
// tombstone. It is a valid remote directory, but neither a local delete nor
// positive blockchain evidence for the conflicting pending wallet transfer.
func TestRGB11ManualConflictSurvivesSignedRemoteDirectoryTombstone(t *testing.T) {
	ctx := context.Background()
	f := newRGB11ConflictFixture(t, false)
	owner := f.sender
	pending := f.journal(t)
	pending.State.Status, pending.State.AckStatus = rgb11StatusBroadcastAttempted, "accepted-out-of-band"
	if err := owner.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	if err := owner.rgbManager.signRGB11OrdinaryBatch([]*rgb11wallet.PendingTransfer{pending}); err != nil {
		t.Fatal(err)
	}
	if err := owner.SyncAccountManagementState(ctx); err != nil {
		t.Fatal(err)
	}
	before := f.snapshot(t)
	locks := owner.utxoLockerL1.GetLockedUtxoList()
	scope, err := owner.rgbManager.rgb11AccountManagedScopeID()
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.runAccountOperation(ctx, func() error {
		owner.mutex.Lock()
		snapshot, _, err := owner.captureAccountManagementSyncSnapshotBaseLocked()
		owner.mutex.Unlock()
		if err != nil {
			return err
		}
		defer zeroBytes(snapshot.secret)
		store, err := owner.accountDKVSStore()
		if err != nil {
			return err
		}
		entry, err := accountEntry(snapshot.secret, snapshot.profile.AccountID, rgb11AccountManagedProviderID, scope)
		if err != nil {
			return err
		}
		directoryKey, err := account.ManagedIndexKey(snapshot.profile.AccountID)
		if err != nil {
			return err
		}
		for _, key := range []string{directoryKey, entry.Key} {
			if err := store.SyncCurrent(key); err != nil {
				return err
			}
		}
		peer, err := store.Get(entry.Key)
		if err != nil {
			return err
		}
		if err := owner.accountModuleFailure(entry, rgb11ManualConflict("", "", f.carrier), peer); !errors.Is(err, ErrRGB11ConflictNeedsReview) {
			return err
		}
		tombstone, err := setFixtureRGB11DirectoryDeletion(store, snapshot, directoryKey, entry.Key, true)
		if err != nil {
			return err
		}
		if err := owner.syncAccountModules(ctx); err != nil {
			return err
		}
		requireFixtureRGB11DirectoryVersion(t, owner, snapshot, entry, directoryKey, tombstone, true)
		row, err := owner.readAccountLocal(snapshot.profile.AccountID, entry.Provider, entry.Scope)
		if err != nil || row == nil || row.Deleted || !hasRGB11ManualReview(row) || !bytes.Equal(row.ConflictValue, peer.Value) {
			t.Fatalf("verified directory tombstone discarded the live manual record: %+v %v", row, err)
		}
		if err := owner.CheckAccountWrite(entry.Provider, entry.Scope); !errors.Is(err, dkvsindexer.ErrWriteConflict) {
			t.Fatalf("verified directory tombstone reopened signing: %v", err)
		}
		if err := owner.cleanAccountDeleted(store, snapshot); err != nil {
			return err
		}
		if err := store.SyncCurrent(entry.Key); err != nil {
			return err
		}
		after, err := store.Get(entry.Key)
		if err != nil || after == nil || !bytes.Equal(after.Value, peer.Value) || after.Seq != peer.Seq {
			t.Fatalf("asynchronous cleanup consumed the other device's record: %v", err)
		}

		// Another device later reopens the directory. The existing scoped
		// module still needs human review, but it cannot veto this verified
		// roster fact or sign the old tombstone back onto the server.
		reopened, err := setFixtureRGB11DirectoryDeletion(store, snapshot, directoryKey, entry.Key, false)
		if err != nil {
			return err
		}
		if reopened <= tombstone {
			t.Fatal("test must publish a newer active directory")
		}
		if err := owner.syncAccountModules(ctx); !errors.Is(err, ErrRGB11ConflictNeedsReview) {
			t.Fatalf("reopened signed directory should not settle the pending business disagreement: %v", err)
		}
		requireFixtureRGB11DirectoryVersion(t, owner, snapshot, entry, directoryKey, reopened, false)
		row, err = owner.readAccountLocal(snapshot.profile.AccountID, entry.Provider, entry.Scope)
		if err != nil || row == nil || row.Deleted || !hasRGB11ManualReview(row) || !bytes.Equal(row.ConflictValue, peer.Value) {
			t.Fatalf("new directory fact bypassed or discarded the live manual review: %v", err)
		}
		if err := owner.CheckAccountWrite(entry.Provider, entry.Scope); !errors.Is(err, dkvsindexer.ErrWriteConflict) {
			t.Fatalf("reactivation without a selected and committed business outcome reopened signing: %v", err)
		}
		if err := store.SyncCurrent(entry.Key); err != nil {
			return err
		}
		after, err = store.Get(entry.Key)
		if err != nil || after == nil || after.Seq != peer.Seq || !bytes.Equal(after.Value, peer.Value) {
			t.Fatalf("directory reactivation overwrote the independently signed module: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(locks, owner.utxoLockerL1.GetLockedUtxoList()) || rgb11SnapshotChanged(before, f.snapshot(t)) || f.evidence.broadcastCount != 0 {
		t.Fatal("remote directory tombstone changed the local RGB operation, its locks, or broadcast")
	}
}

func TestRGB11DurableDisputeSurvivesSignedDirectoryAndCleanup(t *testing.T) {
	ctx := context.Background()
	f := newRGB11ConflictFixture(t, false)
	owner, runtime := f.sender, f.sender.rgbManager
	signed := f.journal(t)
	signed.State.Status, signed.State.AckStatus = rgb11StatusBroadcastAttempted, "accepted-out-of-band"
	if err := runtime.projectionStore.SavePendingTransferState(signed); err != nil {
		t.Fatal(err)
	}
	if err := runtime.signRGB11OrdinaryBatch([]*rgb11wallet.PendingTransfer{signed}); err != nil {
		t.Fatal(err)
	}
	rootID := owner.status.CurrentWallet
	if err := owner.EnsureAccount(rootID, 1, "Unrelated healthy scope", ""); err != nil {
		t.Fatal(err)
	}
	if err := owner.SyncAccountManagementState(ctx); err != nil {
		t.Fatal(err)
	}
	scope, err := runtime.rgb11AccountManagedScopeID()
	if err != nil {
		t.Fatal(err)
	}
	sibling := AccountManagedDataScope{Network: owner.cfg.Chain, WalletFingerprint: walletFingerprint(owner.wallet), AccountIndex: 1}.ID()
	localScope := runtime.rgb11ScopeKey()
	privateKey := []byte("rgb11-" + localScope + "-pending-" + signed.State.TransferID)
	commonKey := []byte(GetResvKey(RESV_TYPE_RGB11, rgb11TransferResvID(localScope, "send:"+signed.State.TransferID)))
	read := func(key []byte) []byte {
		t.Helper()
		raw, err := owner.db.Read(key)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	private, common := read(privateKey), read(commonKey)
	current := f.snapshot(t)
	changed := *signed
	changed.State.Status = "rejected"
	rows, err := rgb11wallet.UpsertLocalPending(current.ProjectionRecords, &changed)
	if err != nil {
		t.Fatal(err)
	}
	var contrary []byte
	for _, row := range rows {
		if row.Key == "pending-"+signed.State.TransferID {
			contrary = row.Value
		}
	}
	if len(contrary) == 0 || bytes.Equal(contrary, private) {
		t.Fatal("fixture needs a real signed, phase-only contradiction")
	}
	locks := owner.utxoLockerL1.GetLockedUtxoList()
	if len(runtime.rgb11ScopeState().ReservationConflicts) != 0 || !rgb11PendingHasWitness(signed) || locks[f.carrier] == nil {
		t.Fatal("fixture must start with a real pending carrier, not a RAM quarantine or prior account conflict")
	}
	if err := owner.runAccountOperation(ctx, func() error {
		owner.mutex.Lock()
		snapshot, _, err := owner.captureAccountManagementSyncSnapshotBaseLocked()
		owner.mutex.Unlock()
		if err != nil {
			return err
		}
		defer zeroBytes(snapshot.secret)
		accountID := snapshot.profile.AccountID
		entry, err := accountEntry(snapshot.secret, accountID, rgb11AccountManagedProviderID, scope)
		if err != nil {
			return err
		}
		healthy, err := accountEntry(snapshot.secret, accountID, rgb11AccountManagedProviderID, sibling)
		if err != nil {
			return err
		}
		current, err := owner.readAccountLocal(accountID, entry.Provider, entry.Scope)
		if err != nil || current == nil || current.Deleted || current.Conflict || len(current.Value) == 0 {
			t.Fatalf("fixture lacks a clean encrypted business baseline: %v", err)
		}
		indexKey, err := account.ManagedIndexKey(accountID)
		if err != nil {
			return err
		}
		store, err := owner.accountDKVSStore()
		if err != nil {
			return err
		}
		for _, key := range []string{indexKey, entry.Key, healthy.Key} {
			if err := store.SyncCurrent(key); err != nil {
				return err
			}
		}
		peer, err := store.Get(entry.Key)
		if err != nil {
			return err
		}
		if _, err := setFixtureRGB11DirectoryDeletion(store, snapshot, indexKey, entry.Key, true); err != nil {
			return err
		}
		seq, err := setFixtureRGB11DirectoryDeletion(store, snapshot, indexKey, healthy.Key, true)
		if err != nil {
			return err
		}
		if err := owner.db.Write(privateKey, contrary); err != nil {
			return err
		}
		if err := owner.syncAccountModules(ctx); err != nil {
			return err
		}
		requireFixtureRGB11DirectoryVersion(t, owner, snapshot, entry, indexKey, seq, true)
		afterPrime, err := owner.readAccountLocal(accountID, entry.Provider, entry.Scope)
		if err != nil || afterPrime == nil || afterPrime.Deleted || !hasRGB11ManualReview(afterPrime) ||
			!bytes.Equal(current.Value, afterPrime.Value) || !reflect.DeepEqual(current.Baseline, afterPrime.Baseline) {
			t.Fatalf("signed module tombstone erased the disputed wallet's evidence: %v", err)
		}
		if afterPrime.Conflict || owner.CheckAccountWrite(entry.Provider, entry.Scope) != nil {
			t.Fatal("manual backup review of exact leases disabled ordinary RGB actions in the same scope")
		}
		other, err := owner.readAccountLocal(accountID, healthy.Provider, healthy.Scope)
		if err != nil || other == nil || !other.Deleted || hasRGB11ManualReview(other) {
			t.Fatalf("unrelated healthy scope did not adopt its valid directory deletion: %v", err)
		}
		// An old durable Deleted row and an already confirmed directory
		// are not an exception. Feed that legitimate form to the same
		// maintenance worker without a sticky conflict as a shortcut.
		legacy := *current
		legacy.Deleted, legacy.ConflictValue = true, bytes.Clone(peer.Value)
		if err := owner.writeAccountLocal(nil, &legacy); err != nil {
			return err
		}
		if err := owner.cleanAccountDeleted(store, snapshot); err != nil {
			return err
		}
		afterCleanup, err := owner.readAccountLocal(accountID, entry.Provider, entry.Scope)
		if err != nil || afterCleanup == nil || afterCleanup.Deleted || !hasRGB11ManualReview(afterCleanup) ||
			!bytes.Equal(current.Value, afterCleanup.Value) || !bytes.Equal(peer.Value, afterCleanup.ConflictValue) ||
			!reflect.DeepEqual(current.Baseline, afterCleanup.Baseline) {
			t.Fatalf("cleanup trusted the legacy deletion receipt over current durable evidence: %v", err)
		}
		// Replicate the worker's pre/post-I/O split with a dispute which
		// first becomes visible during the intervening observation.
		if err := owner.db.Write(privateKey, private); err != nil {
			return err
		}
		if err := owner.writeAccountLocal(nil, &legacy); err != nil {
			return err
		}
		pre, err := owner.accountDeletionCandidate(snapshot, entry, nil, nil)
		if err != nil || pre == nil {
			t.Fatalf("uncontested preimage must be eligible for cleanup: %v", err)
		}
		if err := owner.db.Write(privateKey, contrary); err != nil {
			return err
		}
		post, err := owner.accountDeletionCandidate(snapshot, entry, pre, nil)
		if err != nil || post != nil {
			t.Fatalf("final cleanup must requalify the local dispute after remote observation: %v", err)
		}
		final, err := owner.readAccountLocal(accountID, entry.Provider, entry.Scope)
		if err != nil || !reflect.DeepEqual(final, afterCleanup) {
			t.Fatalf("late cleanup changed the exact protected receipt: %v", err)
		}
		if err := store.SyncCurrent(entry.Key); err != nil {
			return err
		}
		retained, err := store.Get(entry.Key)
		if err != nil || retained == nil || retained.Seq != peer.Seq || !bytes.Equal(retained.Value, peer.Value) {
			t.Fatalf("cleanup touched the disputed module's remote payload: %v", err)
		}
		if !bytes.Equal(read(privateKey), contrary) || !bytes.Equal(read(commonKey), common) ||
			!reflect.DeepEqual(locks, owner.utxoLockerL1.GetLockedUtxoList()) || f.evidence.broadcastCount != 0 {
			t.Fatal("account lifecycle altered either RGB journal, the exact locks, or broadcast")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The real height lookup is the wait between two independently authorized
// transport attempts. Change the private journal there, not before the first
// send or via a failure returned by a mocked authorization helper.
type rgb11TombstoneHeightHTTP struct {
	*reviewAcceptanceHTTP
	onHeight func()
}

func (h *rgb11TombstoneHeightHTTP) SendGetRequestContext(ctx context.Context, url *URL) ([]byte, error) {
	if strings.HasSuffix(url.Path, "/btc/block/bestblockheight") && h.onHeight != nil {
		hook := h.onHeight
		h.onHeight = nil
		hook()
	}
	return h.rgb11MemoryDKVSHTTP.SendGetRequestContext(ctx, url)
}

type rgb11TombstoneLocalReadFault struct {
	indexer.KVDB
	prefix []byte
	err    error
}

func (d rgb11TombstoneLocalReadFault) BatchRead(prefix []byte, reverse bool, visit func(key, value []byte) error) error {
	if bytes.Equal(prefix, d.prefix) {
		return d.err
	}
	return d.KVDB.BatchRead(prefix, reverse, visit)
}

func TestRGB11BackupTombstoneHeightRetryRequalifiesLiveIntent(t *testing.T) {
	ctx := context.Background()
	f := newRGB11ConflictFixture(t, false)
	owner, runtime := f.sender, f.sender.rgbManager
	signed := f.journal(t)
	signed.State.Status, signed.State.AckStatus = rgb11StatusBroadcastAttempted, "accepted-out-of-band"
	if err := runtime.projectionStore.SavePendingTransferState(signed); err != nil {
		t.Fatal(err)
	}
	if err := runtime.signRGB11OrdinaryBatch([]*rgb11wallet.PendingTransfer{signed}); err != nil {
		t.Fatal(err)
	}
	if err := owner.EnsureAccount(owner.status.CurrentWallet, 1, "Healthy cleanup", ""); err != nil {
		t.Fatal(err)
	}
	if err := owner.SyncAccountManagementState(ctx); err != nil {
		t.Fatal(err)
	}
	target, err := runtime.rgb11AccountManagedScopeID()
	if err != nil {
		t.Fatal(err)
	}
	other := AccountManagedDataScope{Network: owner.cfg.Chain, WalletFingerprint: walletFingerprint(owner.wallet), AccountIndex: 1}.ID()
	locals := f.snapshot(t)
	different := *signed
	different.State.Status = "rejected"
	rows, err := rgb11wallet.UpsertLocalPending(locals.ProjectionRecords, &different)
	if err != nil {
		t.Fatal(err)
	}
	var contrary []byte
	for _, row := range rows {
		if row.Key == "pending-"+signed.State.TransferID {
			contrary = row.Value
		}
	}
	if len(contrary) == 0 || !rgb11PendingHasWitness(signed) {
		t.Fatal("test must create a real signed contradiction")
	}
	localScope := runtime.rgb11ScopeKey()
	privateKey := []byte("rgb11-" + localScope + "-pending-" + signed.State.TransferID)
	commonKey := []byte(GetResvKey(RESV_TYPE_RGB11, rgb11TransferResvID(localScope, "send:"+signed.State.TransferID)))
	authority, err := owner.db.Read(commonKey)
	if err != nil {
		t.Fatal(err)
	}
	locks := owner.utxoLockerL1.GetLockedUtxoList()
	if err := owner.runAccountOperation(ctx, func() error {
		owner.mutex.Lock()
		snapshot, _, err := owner.captureAccountManagementSyncSnapshotBaseLocked()
		owner.mutex.Unlock()
		if err != nil {
			return err
		}
		defer zeroBytes(snapshot.secret)
		accountID := snapshot.profile.AccountID
		indexKey, err := account.ManagedIndexKey(accountID)
		if err != nil {
			return err
		}
		store, err := owner.accountDKVSStore()
		if err != nil {
			return err
		}
		if err := store.SyncCurrent(indexKey); err != nil {
			return err
		}
		type candidate struct {
			entry     account.ManagedEntry
			local     *accountLocalKV
			origin    *DKVSBatchOutboxEntry
			mutations []dkvsindexer.CASMutation
		}
		var pending []candidate
		for _, scope := range []string{target, other} {
			entry, err := accountEntry(snapshot.secret, accountID, rgb11AccountManagedProviderID, scope)
			if err != nil {
				return err
			}
			if err := store.SyncCurrent(entry.Key); err != nil {
				return err
			}
			if _, err := setFixtureRGB11DirectoryDeletion(store, snapshot, indexKey, entry.Key, true); err != nil {
				return err
			}
			pending = append(pending, candidate{entry: entry})
		}
		if err := owner.syncAccountModules(ctx); err != nil {
			return err
		}
		client := store.client
		cfg, err := client.GetDKVSClientConfig()
		if err != nil {
			return err
		}
		replica := newDKVSReplicaStore(owner.db)
		for i := range pending {
			item := &pending[i]
			if err := store.SyncCurrent(item.entry.Key); err != nil {
				return err
			}
			peer, err := store.Get(item.entry.Key)
			if err != nil {
				return err
			}
			// The real cleanup commit supplies this frozen current-sequence
			// local row and target ETag on an unambiguous deletion.
			item.local, err = owner.accountDeletionCandidate(snapshot, item.entry, nil, nil)
			if err != nil || item.local == nil {
				t.Fatalf("healthy local intent must pass the real preflight: %v", err)
			}
			item.local, err = owner.accountDeletionCandidate(snapshot, item.entry, item.local, peer)
			if err != nil || item.local == nil {
				t.Fatalf("healthy local intent must pass the real send CAS: %v", err)
			}
			hash := dkvsindexer.RecordHash(peer.record)
			record, err := NewDKVSSignedRecord(snapshot.root, item.entry.Key, hash[:], dkvsindexer.RecordOptions{
				Seq: peer.Seq + 1, IssueHeight: 1, Flags: dkvsindexer.FlagTombstone,
			})
			if err != nil {
				return err
			}
			item.mutations = []dkvsindexer.CASMutation{{Record: record, Precondition: dkvsindexer.WritePrecondition{ExpectedHash: &hash}}}
			item.origin, err = newDKVSBatchOutboxEntryFinal(client.replicaNamespace, item.mutations, cfg.EndpointID,
				dkvsOutboxOrigin{Domain: accountKVOutboxDomain, Key: item.entry.Key, Generation: item.local.Captured})
			if err != nil {
				return err
			}
			item.origin.Authorization, err = client.WithWriteSigner(snapshot.root).prepareWriteAuthorization(item.mutations, cfg.EndpointID, item.origin.RequestID)
			if err != nil {
				return err
			}
			item.origin.CreatedAtMS = uint64(i + 1)
			if err := replica.QueueOutbox(item.origin); err != nil {
				return err
			}
		}
		remote := owner.http.(*rgb11MemoryDKVSHTTP)
		http := &rgb11TombstoneHeightHTTP{reviewAcceptanceHTTP: &reviewAcceptanceHTTP{rgb11MemoryDKVSHTTP: remote}}
		var requests []string
		heightReads := 0
		http.post = func(ctx context.Context, path string, body []byte) ([]byte, error) {
			if path != "/v3/dkvs/records/batch-cas" {
				return remote.SendDKVSPostContext(ctx, path, body)
			}
			var request DKVSBatchCASRequest
			if err := json.Unmarshal(body, &request); err != nil {
				return nil, err
			}
			key := request.Mutations[0].Record.Key
			requests = append(requests, key)
			if key == pending[0].entry.Key && heightReads == 0 {
				return satoshinetTestResponse(nil, dkvsindexer.ErrHeightTooLow)
			}
			return remote.SendDKVSPostContext(ctx, path, body)
		}
		http.onHeight = func() {
			heightReads++
			if !owner.rgbReservationMu.TryLock() {
				t.Fatal("remote height query inherited the reservation gate")
			}
			defer owner.rgbReservationMu.Unlock()
			if !owner.mutex.TryLock() {
				t.Fatal("remote height query inherited the account mutex")
			}
			defer owner.mutex.Unlock()
			if err := owner.db.Write(privateKey, contrary); err != nil {
				t.Fatal(err)
			}
			remote.mu.Lock()
			remote.bestHeight = 4
			remote.mu.Unlock()
		}
		if err := store.manager.runTransport(func() error {
			beforeHTTP := client.Http
			client.Http = http
			defer func() { client.Http = beforeHTTP }()
			// A final local I/O failure is a local pending request. It
			// never reaches the HTTP client or takes the permanent-refusal
			// branch. Use the real scope read and same failure handler.
			item := pending[0]
			dbBefore := owner.db
			readFault := errors.New("one transient local scope read failure")
			owner.db = rgb11TombstoneLocalReadFault{KVDB: dbBefore, prefix: accountLocalPrefix(accountID), err: readFault}
			result, wireErr := client.sendDKVSBatch(item.mutations, cfg.EndpointID,
				item.origin.RequestID, item.origin.Authorization, item.origin)
			owner.db = dbBefore
			deferred := accountTombstoneWireDeferral(wireErr)
			if result != nil || !errors.Is(wireErr, readFault) || deferred == nil || len(requests) != 0 {
				t.Fatalf("local read failure masqueraded as a remote attempt: %v", wireErr)
			}
			if err := finishTombstoneWireDeferral(replica, item.origin, deferred); err != nil {
				return err
			}
			if item.origin.State != DKVSOutboxPending {
				t.Fatal("local read failure made the request terminal")
			}
			// Even a conflict-free row cannot authorize an older or
			// now-absent request. Exercise the actual transport gate.
			originalDirectory, err := owner.readAccountLocal(accountID, "account", indexKey)
			if err != nil || originalDirectory == nil || originalDirectory.Baseline == nil {
				t.Fatalf("fixture lacks a verified signed directory baseline: %v", err)
			}
			profile := owner.accountProfile
			otherRoot := NewInternalWalletWithMnemonic(
				"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", "", GetChainParam())
			otherProfile := *profile
			otherProfile.AccountID = dkvsindexer.AccountID(otherRoot.GetPubKey().SerializeCompressed())
			if otherProfile.AccountID == profile.AccountID {
				t.Fatal("fixture needs a distinct account in the same env:chain")
			}
			for _, kind := range []string{"missing local intent", "same generation live module", "newer deleted generation",
				"directory baseline temporarily absent", "another account on the same chain", "profile not loaded"} {
				changed := *item.local
				switch kind {
				case "missing local intent":
					if err := owner.db.Delete(accountLocalKey(accountID, changed.Provider, changed.Scope)); err != nil {
						return err
					}
				case "same generation live module":
					changed.Deleted = false
					if err := owner.writeAccountLocal(nil, &changed); err != nil {
						return err
					}
				case "newer deleted generation":
					changed.Generation++
					changed.Captured = changed.Generation
					if err := owner.writeAccountLocal(nil, &changed); err != nil {
						return err
					}
				case "directory baseline temporarily absent":
					without := *originalDirectory
					without.Baseline = nil
					if err := owner.writeAccountLocal(nil, &without); err != nil {
						return err
					}
				case "another account on the same chain":
					owner.mutex.Lock()
					owner.accountProfile = &otherProfile
					owner.mutex.Unlock()
				case "profile not loaded":
					owner.mutex.Lock()
					owner.accountProfile = nil
					owner.mutex.Unlock()
				}
				result, err := client.sendDKVSBatch(item.mutations, cfg.EndpointID,
					item.origin.RequestID, item.origin.Authorization, item.origin)
				owner.mutex.Lock()
				owner.accountProfile = profile
				owner.mutex.Unlock()
				hold := accountTombstoneWireDeferral(err)
				if result != nil || hold == nil || !errors.Is(err, errModuleTombstoneUnverified) ||
					len(requests) != 0 || heightReads != 0 {
					t.Fatalf("%s authorized or retired an unverified tombstone: %v", kind, err)
				}
				hold.unsubmitted = true
				if err := finishTombstoneWireDeferral(replica, item.origin, hold); err != nil {
					return err
				}
				kept, err := replica.LoadOutbox(client.replicaNamespace)
				if err != nil || len(kept) != 2 || kept[0].RequestID != item.origin.RequestID ||
					!reflect.DeepEqual(kept[0].Mutations, item.origin.Mutations) ||
					!reflect.DeepEqual(kept[0].Authorization, item.origin.Authorization) {
					t.Fatalf("%s lost the original active tombstone authorization: %v", kind, err)
				}
				if err := owner.writeAccountLocal(nil, item.local); err != nil {
					return err
				}
				if err := owner.writeAccountLocal(nil, originalDirectory); err != nil {
					return err
				}
			}
			if submitted, err := owner.flushDKVSBatchOutbox(client, replica); err != nil || !submitted {
				t.Fatalf("the disputed retry blocked another authorized request: submitted=%v err=%v", submitted, err)
			}
			return nil
		}); err != nil {
			return err
		}
		if heightReads != 1 || !reflect.DeepEqual(requests, []string{pending[0].entry.Key, pending[1].entry.Key}) {
			t.Fatalf("each live intent got one first call, and the newly disputed one must never retry: height=%d requests=%v", heightReads, requests)
		}
		retained, err := owner.readAccountLocal(accountID, pending[0].entry.Provider, pending[0].entry.Scope)
		if err != nil || retained == nil || retained.Deleted || !hasRGB11ManualReview(retained) ||
			!bytes.Equal(retained.Value, pending[0].local.Value) || !reflect.DeepEqual(retained.Baseline, pending[0].local.Baseline) {
			t.Fatalf("intervening dispute lost the original recovery payload or source: %v", err)
		}
		ack, err := owner.readAccountLocal(accountID, pending[1].entry.Provider, pending[1].entry.Scope)
		if err != nil || !accountLocalDeleteSettled(ack) {
			t.Fatalf("healthy remote ACK was not recorded: %v", err)
		}
		actualPrivate, privateErr := owner.db.Read(privateKey)
		actualCommon, commonErr := owner.db.Read(commonKey)
		if privateErr != nil || commonErr != nil || !bytes.Equal(actualPrivate, contrary) || !bytes.Equal(actualCommon, authority) ||
			!reflect.DeepEqual(locks, owner.utxoLockerL1.GetLockedUtxoList()) || f.evidence.broadcastCount != 0 {
			t.Fatal("replayed backup rewrote an exact local journal/lease or broadcast Bitcoin")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRGB11ReimportBacksUpNewGenerationAfterSupersededTombstone(t *testing.T) {
	ctx := context.Background()
	const mnemonic = "legal winner thank year wave sausage worth useful legal winner thank yellow"
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	// Activate the original root before importing/selecting the other
	// wallet. Its recovery wrapper must never use the child's identity.
	manager, remote, store, _ := accountTTLNoopFixture(t)
	initialID, err := manager.ImportWallet(mnemonic, "password")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SyncAccountManagementState(ctx); err != nil {
		t.Fatal(err)
	}
	rootID := manager.GetAccountManagementStatus().RootWalletID
	if err := manager.SwitchWallet(rootID, "password"); err != nil {
		t.Fatal(err)
	}
	catalog, err := manager.accountManagedDataCatalog()
	if err != nil {
		t.Fatal(err)
	}
	var scope string
	for _, item := range catalog.Scopes {
		if item.WalletID == initialID && item.AccountIndex == 0 {
			scope = item.ID()
		}
	}
	if scope == "" {
		t.Fatal("fixture cannot find the child wallet's actual RGB backup")
	}
	if err := manager.runAccountOperation(ctx, func() error {
		manager.mutex.Lock()
		snapshot, _, err := manager.captureAccountManagementSyncSnapshotBaseLocked()
		manager.mutex.Unlock()
		if err != nil {
			return err
		}
		defer zeroBytes(snapshot.secret)
		accountID := snapshot.profile.AccountID
		entry, err := accountEntry(snapshot.secret, accountID, rgb11AccountManagedProviderID, scope)
		if err != nil {
			return err
		}
		if err := manager.DeleteWallet(initialID); err != nil {
			return err
		}
		if err := manager.syncAccountModules(ctx); err != nil {
			return err
		}
		if err := store.SyncCurrent(entry.Key); err != nil {
			return err
		}
		peer, err := store.Get(entry.Key)
		if err != nil {
			return err
		}
		before, err := manager.accountDeletionCandidate(snapshot, entry, nil, nil)
		if err != nil || before == nil {
			t.Fatalf("explicit deletion did not create a real local receipt: %v", err)
		}
		before, err = manager.accountDeletionCandidate(snapshot, entry, before, peer)
		if err != nil || before == nil {
			t.Fatalf("explicit deletion did not preserve a pinned ETag: %v", err)
		}
		client := store.client
		cfg, err := client.GetDKVSClientConfig()
		if err != nil {
			return err
		}
		baseline := dkvsindexer.RecordHash(peer.record)
		record, err := NewDKVSSignedRecord(snapshot.root, entry.Key, baseline[:], dkvsindexer.RecordOptions{
			Seq: peer.Seq + 1, IssueHeight: peer.IssueHeight, Flags: dkvsindexer.FlagTombstone,
		})
		if err != nil {
			return err
		}
		mutations := []dkvsindexer.CASMutation{{Record: record, Precondition: dkvsindexer.WritePrecondition{ExpectedHash: &baseline}}}
		replica := newDKVSReplicaStore(manager.db)
		queue := func() (*DKVSBatchOutboxEntry, error) {
			frozen, err := newDKVSBatchOutboxEntryFinal(client.replicaNamespace, mutations, cfg.EndpointID,
				dkvsOutboxOrigin{Domain: accountKVOutboxDomain, Key: entry.Key, Generation: before.Captured})
			if err != nil {
				return nil, err
			}
			frozen.Authorization, err = client.WithWriteSigner(snapshot.root).prepareWriteAuthorization(mutations, cfg.EndpointID, frozen.RequestID)
			if err != nil {
				return nil, err
			}
			return frozen, replica.QueueOutbox(frozen)
		}
		unknown, err := queue()
		if err != nil {
			return err
		}
		neverSent, err := queue()
		if err != nil {
			return err
		}
		var legacy []*DKVSBatchOutboxEntry
		for _, refusal := range []struct {
			cause error
			state string
		}{
			{dkvsindexer.ErrStorageModeDowngrade, DKVSOutboxConflict},
			{errors.New("previous request failed without a verified reply"), DKVSOutboxTerminal},
		} {
			frozen, err := queue()
			if err != nil {
				return err
			}
			if err := replica.UpdateOutboxState(frozen, DKVSOutboxInflight, nil); err != nil {
				return err
			}
			if err := markDKVSOutboxSubmissionFailure(replica, frozen, refusal.cause); err != nil {
				return err
			}
			if frozen.State != refusal.state || accountSendCanRebase(frozen) {
				t.Fatalf("fixture needs a real non-rebasable old %s, got %s", refusal.state, frozen.State)
			}
			if archived, err := manager.retireStaleAccountTombstone(replica, frozen); err != nil || archived {
				t.Fatalf("the same local delete generation cannot archive its existing refusal: %v", err)
			}
			legacy = append(legacy, frozen)
		}
		var oldDispatches int
		if err := store.manager.runTransport(func() error {
			hook := &reviewAcceptanceHTTP{rgb11MemoryDKVSHTTP: remote}
			hook.post = func(ctx context.Context, path string, body []byte) ([]byte, error) {
				if path != "/v3/dkvs/records/batch-cas" {
					return remote.SendDKVSPostContext(ctx, path, body)
				}
				var request DKVSBatchCASRequest
				if err := json.Unmarshal(body, &request); err != nil {
					return nil, err
				}
				if request.RequestID != unknown.RequestID {
					t.Fatalf("fixture unexpectedly dispatched another frozen request")
				}
				oldDispatches++
				return nil, context.DeadlineExceeded // caller has no acceptance or refusal
			}
			original := client.Http
			client.Http = hook
			defer func() { client.Http = original }()
			if err := replica.UpdateOutboxState(unknown, DKVSOutboxInflight, nil); err != nil {
				return err
			}
			result, err := client.submitDKVSBatch(mutations, cfg.EndpointID, unknown.RequestID, unknown.Authorization, unknown, true)
			if result != nil || !errors.Is(err, context.DeadlineExceeded) || oldDispatches != 1 {
				t.Fatalf("fixture did not reach the real tombstone dispatch with unknown outcome: %v", err)
			}
			return replica.UpdateOutboxState(unknown, DKVSOutboxPending, err)
		}); err != nil {
			return err
		}
		activePrefix := "dkvs:outbox:" + client.replicaNamespace + ":"
		archivePrefix := "dkvs:superseded-account-tombstone:" + client.replicaNamespace + ":"
		originalProof, err := manager.db.Read([]byte(activePrefix + unknown.RequestID))
		if err != nil {
			return err
		}
		legacyProofs := make(map[string][]byte)
		for _, frozen := range legacy {
			raw, err := manager.db.Read([]byte(activePrefix + frozen.RequestID))
			if err != nil {
				return err
			}
			legacyProofs[frozen.RequestID] = raw
		}
		recreated, err := manager.ImportWallet(mnemonic, "password")
		if err != nil {
			return err
		}
		recreatedCatalog, err := manager.accountManagedDataCatalog()
		if err != nil {
			return err
		}
		var recreatedScope string
		for _, item := range recreatedCatalog.Scopes {
			if item.WalletID == recreated && item.AccountIndex == 0 {
				recreatedScope = item.ID()
			}
		}
		// A re-import creates a new local wallet instance. The portable RGB
		// module, not that instance ID, must remain identical across devices.
		if recreated == initialID || recreatedCatalog.AccountID != accountID || recreatedScope != scope {
			t.Fatalf("reimported wallet did not bind a new local instance to the original account scope: id=%d old=%d scope=%q want=%q",
				recreated, initialID, recreatedScope, scope)
		}
		recreatedEntry, err := accountEntry(snapshot.secret, accountID, entry.Provider, recreatedScope)
		if err != nil || recreatedEntry.Key != entry.Key || recreatedEntry.Codec != entry.Codec ||
			recreatedEntry.Provider != entry.Provider || recreatedEntry.Scope != entry.Scope {
			t.Fatalf("reimport changed the original authenticated RGB module key or codec: %v", err)
		}
		afterReimport, err := manager.readAccountLocal(accountID, entry.Provider, scope)
		if err != nil || afterReimport == nil {
			t.Fatalf("same RGB module not present immediately after reimport: %v", err)
		}
		if afterReimport.Deleted || afterReimport.Generation <= before.Generation || afterReimport.Key != entry.Key {
			t.Fatalf("same RGB module must reappear as a live newer generation: deleted=%t generation=%d previous=%d key matches=%t",
				afterReimport.Deleted, afterReimport.Generation, before.Generation, afterReimport.Key == entry.Key)
		}
		// The real backup flow may now replace this module even if no replay
		// worker has retired the old requests yet.
		if err := manager.syncAccountModules(ctx); err != nil {
			return err
		}
		local, err := manager.readAccountLocal(accountID, entry.Provider, scope)
		if err != nil || local == nil || local.Deleted || local.Generation != local.Confirmed ||
			local.Generation < afterReimport.Generation || local.Baseline == nil || local.Baseline.Seq <= peer.Seq {
			t.Fatalf("new generation could not submit and confirm a real backup on its original key: %v", err)
		}
		if err := store.SyncCurrent(entry.Key); err != nil {
			return err
		}
		published, err := store.Get(entry.Key)
		if err != nil || published == nil || published.Seq != local.Baseline.Seq || !bytes.Equal(published.Value, local.Value) {
			t.Fatalf("server did not accept the replacement backup: %v", err)
		}
		if _, err := manager.db.Read([]byte(activePrefix + unknown.RequestID)); !errors.Is(err, indexer.ErrKeyNotFound) {
			t.Fatalf("unknown older delete is still an active request: %v", err)
		}
		if archive, err := manager.db.Read([]byte(archivePrefix + unknown.RequestID)); err != nil || !bytes.Equal(archive, originalProof) {
			t.Fatalf("unknown older delete lost its exact original signed evidence: %v", err)
		}
		for id, proof := range legacyProofs {
			if _, err := manager.db.Read([]byte(activePrefix + id)); !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("old Conflict/Terminal still blocked the live backup: %v", err)
			}
			if saved, err := manager.db.Read([]byte(archivePrefix + id)); err != nil || !bytes.Equal(saved, proof) {
				t.Fatalf("old Conflict/Terminal lost its signed evidence: %v", err)
			}
		}
		for _, prefix := range []string{activePrefix, archivePrefix} {
			if _, err := manager.db.Read([]byte(prefix + neverSent.RequestID)); !errors.Is(err, indexer.ErrKeyNotFound) {
				t.Fatalf("proved unsent superseded request was not retired: %v", err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
