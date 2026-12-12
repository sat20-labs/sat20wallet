package wallet

import (
	"bytes"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

func TestRGB11TowerRetryRestart(t *testing.T) {
	f := newRecoveryFixture(t)
	commit, punish := f.channel.RemoteCommitment.CommitTx, minimalPersistedCommitmentTx(91)
	// Invalid imported proof material is deliberate: a journal can be intact
	// while its canonical chain receipt is not yet usable. The real importer
	// must reject it and retain the complete recovery package for diagnosis.
	proof := []byte("unavailable RGB11 canonical receipt")
	record := &stpPunishRecord{Version: 1, ChannelID: f.channel.ChannelId, CommitTxID: commit.TxID(),
		Transactions: []*wire.MsgTx{punish}, Proofs: map[string]map[string][]byte{punish.TxID(): {"rgb11": proof}}}
	if err := saveSTPPunishRecord(f.db, record); err != nil {
		t.Fatal(err)
	}
	tower := newWatchTower(f.manager, false)
	if err := tower.markPunishPending(commit.TxID()); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	f.db.KVDB = NewKVDB(f.directory)
	tower = newWatchTower(f.manager, false)
	f.manager.watchTower = tower
	if !tower.HasCommitTx(commit.TxID()) || !tower.HasBroadcastedCommitTx(commit.TxID()) {
		t.Fatal("watchtower lost durable RGB11 punishment or retry intent")
	}
	loaded, err := loadSTPPunishRecord(f.db, f.channel.ChannelId, commit.TxID())
	if err != nil || loaded == nil || !bytes.Equal(loaded.Proofs[punish.TxID()]["rgb11"], proof) ||
		!equalSTPBitcoinChain(record.Transactions, loaded.Transactions) {
		t.Fatalf("RGB11 package changed across reopen: %v", err)
	}
	if err := f.manager.completePunishBroadcastState(f.channel.ChannelId, commit.TxID()); err != nil {
		t.Fatalf("broadcast completion waited for asset settlement: %v", err)
	}
	if tower.HasCommitTx(commit.TxID()) || tower.HasBroadcastedCommitTx(commit.TxID()) {
		t.Fatal("successful broadcast left an active Watchtower retry")
	}
	if _, err := f.db.Read(punishDoneKey(f.channel.ChannelId, commit.TxID())); err != nil {
		t.Fatal("broadcast did not retain the pending RGB completion")
	}
	if err := f.manager.importPunishmentAssets(f.channel.ChannelId, commit.TxID()); !errors.Is(err, errRGBPunishWait) {
		t.Fatalf("mempool-only RGB11 punishment was accepted: %v", err)
	}
	f.rpc.confirmed[punish.TxID()] = true
	f.rpc.raw[punish.TxID()], err = EncodeMsgTx(punish)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.manager.importPunishmentAssets(f.channel.ChannelId, commit.TxID()); err == nil {
		t.Fatal("invalid RGB11 Current receipt was accepted after Bitcoin confirmation")
	}
	if tower.HasCommitTx(commit.TxID()) || tower.HasBroadcastedCommitTx(commit.TxID()) {
		t.Fatal("failed RGB11 import restarted the Watchtower broadcast")
	}
	if _, err := f.db.Read(punishDoneKey(f.channel.ChannelId, commit.TxID())); err != nil {
		t.Fatal("failed RGB11 import discarded pending completion")
	}
	if _, err := loadSTPPunishRecord(f.db, f.channel.ChannelId, commit.TxID()); err != nil {
		t.Fatal(err)
	}
	mutated := *record
	mutated.Proofs = map[string]map[string][]byte{punish.TxID(): {"rgb11": []byte("replacement")}}
	if err := saveSTPPunishRecord(f.db, &mutated); err == nil {
		t.Fatal("a different proof overwrote the RGB11 punishment package")
	}
	loaded, err = loadSTPPunishRecord(f.db, f.channel.ChannelId, commit.TxID())
	if err != nil || !bytes.Equal(loaded.Proofs[punish.TxID()]["rgb11"], proof) {
		t.Fatal("rejected replacement changed durable evidence")
	}
}

func TestRGB11TowerAtomicCleanup(t *testing.T) {
	f := newRecoveryFixture(t)
	commit, punish := f.channel.RemoteCommitment.CommitTx, minimalPersistedCommitmentTx(92)
	record := &stpPunishRecord{Version: 1, ChannelID: f.channel.ChannelId, CommitTxID: commit.TxID(),
		Transactions: []*wire.MsgTx{punish}, Proofs: map[string]map[string][]byte{punish.TxID(): {"rgb11": []byte("receipt")}}}
	if err := saveSTPPunishRecord(f.db, record); err != nil {
		t.Fatal(err)
	}
	if err := saveBroadcastedCommitTx(f.db, commit.TxID()); err != nil {
		t.Fatal(err)
	}
	point := commit.TxIn[0].PreviousOutPoint.String()
	if err := saveUtxoCommitTxIdMap(f.db, f.channel.ChannelId, point, map[string]bool{commit.TxID(): true}); err != nil {
		t.Fatal(err)
	}
	keys := []string{GetPunishTxKey(f.channel.ChannelId, commit.TxID()), GetBroadcastedCommitKey(commit.TxID()), GetUtxoToCommitTxIdMapKey(f.channel.ChannelId, point)}
	for _, failAt := range []int{1, 2, 3, 0} {
		f.db.operations, f.db.failOperation, f.db.failFlush = 0, failAt, failAt == 0
		if _, _, err := deleteAllWatchtowerDataWithPending(f.db, f.channel.ChannelId, commit.TxID()); !errors.Is(err, errRGB11SettlementWrite) {
			t.Fatalf("RGB11 cleanup failure was not propagated: %v", err)
		}
		for _, key := range keys {
			if _, err := f.db.Read([]byte(key)); err != nil {
				t.Fatalf("failed cleanup removed %s: %v", key, err)
			}
		}
	}
	f.db.operations, f.db.failOperation, f.db.failFlush = 0, 0, false
	if _, _, err := deleteAllWatchtowerDataWithPending(f.db, f.channel.ChannelId, commit.TxID()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Read([]byte(keys[0])); err != nil {
		t.Fatalf("broadcast discarded the exact legacy RGB recovery source: %v", err)
	}
	for _, key := range keys[1:] {
		if _, err := f.db.Read([]byte(key)); !errors.Is(err, indexer.ErrKeyNotFound) {
			t.Fatalf("broadcast retained an active retry/index %s: %v", key, err)
		}
	}
	if _, err := f.db.Read(punishDoneKey(f.channel.ChannelId, commit.TxID())); err != nil {
		t.Fatal("cleanup failed to atomically persist pending completion")
	}
	if err := retireRGBPunishEvent(f.db, f.channel.ChannelId, commit.TxID()); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if _, err := f.db.Read([]byte(key)); !errors.Is(err, indexer.ErrKeyNotFound) {
			t.Fatalf("cleanup retained %s: %v", key, err)
		}
	}
}

func TestWatchtowerDoesNotDropOrOverwriteCorruptDependency(t *testing.T) {
	f := newRecoveryFixture(t)
	commit, punish := f.channel.RemoteCommitment.CommitTx, minimalPersistedCommitmentTx(93)
	key := []byte(GetPunishTxKey(f.channel.ChannelId, commit.TxID()))
	corrupt := []byte("corrupted punishment dependency envelope")
	if err := f.db.Write(key, corrupt); err != nil {
		t.Fatal(err)
	}
	tower := newWatchTower(f.manager, false)
	if err := tower.importPunishmentAssets(f.channel.ChannelId, commit.TxID()); err == nil {
		t.Fatal("invalid record was mistaken for a proof-free punishment")
	}
	if err := saveSTPPunishRecord(f.db, &stpPunishRecord{
		Version: 1, ChannelID: f.channel.ChannelId, CommitTxID: commit.TxID(),
		Transactions: []*wire.MsgTx{punish},
	}); err == nil {
		t.Fatal("plain punishment overwrote invalid durable evidence")
	}
	if got, err := f.db.Read(key); err != nil || !bytes.Equal(got, corrupt) {
		t.Fatalf("the original evidence was changed: %v", err)
	}
}
