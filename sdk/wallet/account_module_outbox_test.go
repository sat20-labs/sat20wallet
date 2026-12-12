package wallet

import (
	"bytes"
	"errors"
	"testing"

	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

func TestAccountModuleOutboxSharesReadAndInvalidatesOnMutation(t *testing.T) {
	manager, _ := finalDKVSTestManager(t)
	client, err := manager.ensureDKVSManager().primaryClient()
	require.NoError(t, err)
	namespace := client.replicaNamespace
	db := &finalBoundaryReadDB{}
	scans := 0
	var readErr error
	db.arm(func(prefix []byte) error {
		if bytes.HasPrefix(prefix, dkvsOutboxPrefix) {
			scans++
			return readErr
		}
		return nil
	})
	reader := newDKVSReplicaStore(db.attach(manager.db))
	writer := newDKVSReplicaStore(manager.db)
	batch := &accountModuleOutbox{}
	key := accountTestKey(t, manager, "wallet/outbox-batch")
	lookup := func(key string) []*DKVSBatchOutboxEntry {
		t.Helper()
		entries, err := batch.entries(reader, namespace, key)
		require.NoError(t, err)
		return entries
	}
	for i := 0; i < 8; i++ {
		require.Empty(t, lookup(key+string(rune('a'+i))))
	}
	require.Equal(t, 1, scans)
	entry, err := newDKVSBatchOutboxEntryFinal(namespace, []dkvsindexer.CASMutation{{
		Record: freeLocalRecord(t, manager, key, 1, "queued"), Precondition: dkvsindexer.WritePrecondition{ExpectAbsent: true},
	}}, "test-endpoint", dkvsOutboxOrigin{Domain: accountKVOutboxDomain, Key: key})
	require.NoError(t, err)
	require.NoError(t, writer.QueueOutbox(entry))
	require.Len(t, lookup(key), 1)
	require.Equal(t, 2, scans)
	require.NoError(t, writer.UpdateOutboxState(entry, DKVSOutboxConflict, dkvsindexer.ErrWriteConflict))
	readErr = errors.New("local outbox read failed")
	_, err = batch.entries(reader, namespace, key)
	require.ErrorIs(t, err, readErr)
	readErr = nil
	entries := lookup(key)
	require.Len(t, entries, 1)
	require.Equal(t, DKVSOutboxConflict, entries[0].State)
	require.Empty(t, lookup(key+"-other"))
	require.Equal(t, 4, scans)
	require.NoError(t, writer.DiscardOutbox(entry))
	require.Empty(t, lookup(key))
	require.Equal(t, 5, scans)
}
