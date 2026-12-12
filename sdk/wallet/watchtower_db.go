package wallet

import (
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/wire"
	db "github.com/sat20-labs/indexer/common"
)

const (
	DB_KEY_WT_PUNISHTX      = "wtptx-"
	DB_KEY_WT_UTXOCMAP      = "wtucm-"
	DB_KEY_WT_BRODCASTEDCTX = "wtbctx-"
)

func GetPunishTxKey(channelId, commitTxId string) string {
	return GetDBKeyPrefix() + DB_KEY_WT_PUNISHTX + channelId + "-" + commitTxId
}

func ParsePunishTxKey(key string) (string, string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_WT_PUNISHTX
	if !strings.HasPrefix(key, prefix) {
		return "", "", fmt.Errorf("not a punish tx: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)
	parts := strings.Split(key, "-")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid format: %s", key)
	}
	return parts[0], parts[1], nil
}

func loadPunishTx(kv db.KVDB, channelId, commitTxId string) ([]*wire.MsgTx, error) {
	if done, err := kv.Read(punishDoneKey(channelId, commitTxId)); err == nil && len(done) != 0 {
		return nil, db.ErrKeyNotFound
	} else if err != nil && !errors.Is(err, db.ErrKeyNotFound) {
		return nil, err
	}
	record, err := loadSTPPunishChain(kv, channelId, commitTxId)
	if err != nil {
		return nil, err
	}
	return record.Transactions, nil
}

func deletePunishTx(db db.KVDB, channel *Channel, commitTxIds map[string]bool) error {
	batch := db.NewWriteBatch()
	if batch == nil {
		Log.Errorf("NewBatchWrite failed")
		return fmt.Errorf("NewBatchWrite failed")
	}
	defer batch.Close()

	for k := range commitTxIds {
		if pending, err := db.Read(punishDoneKey(channel.ChannelId, k)); err == nil && len(pending) != 0 {
			continue
		} else if err != nil && !errors.Is(err, punishRecordMissing()) {
			return err
		}
		key := GetPunishTxKey(channel.ChannelId, k)
		err := batch.Delete([]byte(key))
		if err != nil {
			Log.Errorf("db.Remove %s failed. %v", key, err)
		}
	}
	err := batch.Flush()
	if err != nil {
		Log.Errorf("batch.Flush failed. %v", err)
		return err
	}
	return nil
}

func punishRecordMissing() error { return db.ErrKeyNotFound }

func deleteAllPunishTxWithChannel(kv db.KVDB, channelId string) ([]string, error) {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_WT_PUNISHTX + channelId + "-")
	batch := kv.NewWriteBatch()
	if batch == nil {
		return nil, fmt.Errorf("watchtower cleanup storage unavailable")
	}
	defer batch.Close()
	var removed []string
	if err := kv.BatchRead(prefix, false, func(k, _ []byte) error {
		_, id, err := ParsePunishTxKey(string(k))
		if err != nil {
			return err
		}
		marker, err := kv.Read(punishDoneKey(channelId, id))
		if err == nil && len(marker) != 0 {
			return nil
		}
		if err != nil && !errors.Is(err, db.ErrKeyNotFound) {
			return err
		}
		if err := batch.Delete(k); err != nil {
			return err
		}
		removed = append(removed, id)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := batch.Flush(); err != nil {
		return nil, err
	}
	return removed, nil
}

func loadAllCommitTxIdFromDB(db db.KVDB) map[string]string {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_WT_PUNISHTX)

	result := make(map[string]string, 0)
	db.BatchRead(prefix, false, func(k, v []byte) error {
		ch, id, err := ParsePunishTxKey(string(k))
		if err != nil {
			Log.Errorf("ParsePunishTxKey failed. %v", err)
			return nil
		}
		if marker, err := db.Read(punishDoneKey(ch, id)); err == nil && len(marker) != 0 {
			return nil
		}
		result[id] = ch
		return nil
	})
	return result
}

func GetBroadcastedCommitKey(commitTxId string) string {
	return GetDBKeyPrefix() + DB_KEY_WT_BRODCASTEDCTX + commitTxId
}

func ParseBroadcastedTxKey(key string) (string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_WT_BRODCASTEDCTX
	if !strings.HasPrefix(key, prefix) {
		return "", fmt.Errorf("not a commit tx: %s", key)
	}
	return strings.TrimPrefix(key, prefix), nil
}

func saveBroadcastedCommitTx(db db.KVDB, commitTxId string) error {
	flag := 1
	buf, err := EncodeToBytes(flag)
	if err != nil {
		Log.Errorf("saveBroadcastedCommitTx EncodeToBytes failed. %v", err)
		return err
	}

	err = db.Write([]byte(GetBroadcastedCommitKey(commitTxId)), buf)
	if err != nil {
		Log.Errorf("saveBroadcastedCommitTx failed. %v", err)
		return err
	}
	Log.Infof("saveBroadcastedCommitTx succ. %s", commitTxId)
	return nil
}

func deleteBroadcastedCommitTx(db db.KVDB, commitTxId string) error {
	return db.Delete([]byte(GetBroadcastedCommitKey(commitTxId)))
}

func loadAllBroadcastedCommitTxIdFromDB(db db.KVDB) map[string]bool {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_WT_BRODCASTEDCTX)

	result := make(map[string]bool, 0)
	db.BatchRead(prefix, false, func(k, v []byte) error {
		id, err := ParseBroadcastedTxKey(string(k))
		if err != nil {
			Log.Errorf("ParseBroadcastedTxKey failed. %v", err)
			return nil
		}
		result[id] = true
		return nil
	})
	return result
}

// deleteAllWatchtowerDataWithPending removes the retry intent and all channel
// evidence in one database batch. This prevents a restart from observing a
// pending flag after its punish transactions were already deleted.
func deleteAllWatchtowerDataWithPending(kv db.KVDB, channelId, commitTxId string, notice ...bool) ([]string, []string, error) {
	punishPrefix := []byte(GetDBKeyPrefix() + DB_KEY_WT_PUNISHTX + channelId + "-")
	utxoPrefix := []byte(GetDBKeyPrefix() + DB_KEY_WT_UTXOCMAP + channelId)
	punishKeys := make([][]byte, 0)
	utxoKeys := make([][]byte, 0)
	if err := kv.BatchRead(punishPrefix, false, func(k, _ []byte) error {
		punishKeys = append(punishKeys, append([]byte(nil), k...))
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if err := kv.BatchRead(utxoPrefix, false, func(k, _ []byte) error {
		utxoKeys = append(utxoKeys, append([]byte(nil), k...))
		return nil
	}); err != nil {
		return nil, nil, err
	}

	// Validate every legacy key before mutating the database. If an online
	// database contains a malformed key, cleanup must leave both DB and memory
	// untouched so the condition remains diagnosable and retryable.
	commits := make([]string, 0, len(punishKeys))
	for _, key := range punishKeys {
		_, id, err := ParsePunishTxKey(string(key))
		if err != nil {
			return nil, nil, err
		}
		commits = append(commits, id)
	}
	utxos := make([]string, 0, len(utxoKeys))
	for _, key := range utxoKeys {
		_, utxo, err := ParseUtxoToCommitTxIdMapKey(string(key))
		if err != nil {
			return nil, nil, err
		}
		utxos = append(utxos, utxo)
	}

	batch, err := NewAtomicWriteBatch(kv)
	if err != nil {
		return nil, nil, err
	}
	awaitSettlement := len(notice) == 0 || !notice[0]
	if awaitSettlement {
		if err := batch.Put(punishDoneKey(channelId, commitTxId), []byte{1}); err != nil {
			batch.Close()
			return nil, nil, err
		}
	}
	defer batch.Close()
	for _, key := range punishKeys {
		// Keep the completed case for the independent asset consumer.
		// The generic completion marker makes it invisible to Watchtower.
		if awaitSettlement && string(key) == GetPunishTxKey(channelId, commitTxId) {
			continue
		}
		if err := batch.Delete(key); err != nil {
			return nil, nil, err
		}
	}
	for _, key := range utxoKeys {
		if err := batch.Delete(key); err != nil {
			return nil, nil, err
		}
	}
	if err := batch.Delete([]byte(GetBroadcastedCommitKey(commitTxId))); err != nil {
		return nil, nil, err
	}
	if err := batch.Flush(); err != nil {
		return nil, nil, err
	}

	return commits, utxos, nil
}

func GetUtxoToCommitTxIdMapKey(channelId, utxo string) string {
	return GetDBKeyPrefix() + DB_KEY_WT_UTXOCMAP + channelId + "-" + utxo
}

func ParseUtxoToCommitTxIdMapKey(key string) (string, string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_WT_UTXOCMAP
	if !strings.HasPrefix(key, prefix) {
		return "", "", fmt.Errorf("not a utxo to commitTxId key: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)
	parts := strings.Split(key, "-")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid format: %s", key)
	}
	return parts[0], parts[1], nil
}

func saveUtxoCommitTxIdMap(db db.KVDB, channelId, utxo string, m map[string]bool) error {
	buf, err := EncodeToBytes(m)
	if err != nil {
		Log.Errorf("saveUtxoCommitTxIdMap EncodeToBytes failed. %v", err)
		return err
	}

	err = db.Write([]byte(GetUtxoToCommitTxIdMapKey(channelId, utxo)), buf)
	if err != nil {
		Log.Errorf("saveUtxoCommitTxIdMap failed. %v", err)
		return err
	}
	Log.Infof("saveUtxoCommitTxIdMap succ. %s", utxo)
	return nil
}

func loadUtxoCommitTxIdMap(db db.KVDB, channelId, utxo string) (map[string]bool, error) {
	key := GetUtxoToCommitTxIdMapKey(channelId, utxo)

	buf, err := db.Read([]byte(key))
	if err != nil {
		Log.Errorf("Read %s failed. %v", key, err)
		return nil, err
	}
	var m map[string]bool
	err = DecodeFromBytes(buf, &m)
	if err != nil {
		Log.Errorf("DecodeFromBytes %s failed. %v", key, err)
		return nil, err
	}

	return m, nil
}

func deleteUtxoCommitTxIdMap(db db.KVDB, channelId, utxo string) error {
	key := GetUtxoToCommitTxIdMapKey(channelId, utxo)
	return db.Delete([]byte(key))
}

func deleteAllUtxoDataWithChannel(db db.KVDB, channelId string) ([]string, error) {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_WT_UTXOCMAP + channelId)
	keys, err := DeleteAllKeysWithPrefix(db, prefix)
	if err != nil {
		return nil, err
	}

	utxos := make([]string, 0)
	for _, k := range keys {
		_, utxo, err := ParseUtxoToCommitTxIdMapKey(string(k))
		if err != nil {
			Log.Errorf("ParseUtxoToCommitTxIdMapKey failed. %v", err)
			return nil, err
		}
		utxos = append(utxos, utxo)
	}
	return utxos, nil
}

func loadAllUtxoCommitTxIdMap(db db.KVDB) map[string]map[string]bool {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_WT_UTXOCMAP)

	result := make(map[string]map[string]bool, 0)
	db.BatchRead(prefix, false, func(k, v []byte) error {
		id, utxo, err := ParseUtxoToCommitTxIdMapKey(string(k))
		if err != nil {
			Log.Errorf("ParseUtxoToCommitTxIdMapKey failed. %v", err)
			return nil
		}

		m, err := loadUtxoCommitTxIdMap(db, id, utxo)
		if err != nil {
			Log.Errorf("loadUtxoCommitTxIdMap failed. %v", err)
			return nil
		}
		result[utxo] = m
		return nil
	})
	return result
}
