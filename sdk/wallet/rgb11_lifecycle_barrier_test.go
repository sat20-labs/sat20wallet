package wallet

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"reflect"
	"testing"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

func TestRGB11PreparedTransferDoesNotExposeBroadcastableSignedPSBT(t *testing.T) {
	preparedType := reflect.TypeOf(RGB11PreparedTransfer{})
	if _, exists := preparedType.FieldByName("SignedPSBT"); exists {
		t.Fatal("ordinary prepared-transfer DTO exposes signed PSBT that callers can broadcast before the durable intent barrier")
	}
	encoded, err := json.Marshal(RGB11PreparedTransfer{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(`"signed_psbt"`)) {
		t.Fatalf("ordinary prepared-transfer JSON exposes signed PSBT: %s", encoded)
	}

	resumeType := reflect.TypeOf(RGB11PreparedTransferPackage{})
	if _, exists := resumeType.FieldByName("SignedPSBT"); exists {
		t.Fatal("resume transport DTO must remain safe and must not expose signed PSBT")
	}
}

func TestRGB11BroadcastIntentSurvivesSettledRecipientCompaction(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	defer func() { _chain = oldChain }()

	manager := configuredRGB11ManagedOperationTestManager(t)
	const transferID = "lifecycle-settled-recipient-compaction"
	saveRGB11StatusTransfer(t, manager, transferID, "prepared")
	before, err := manager.rgbManager.projectionStore.LoadPendingTransfer(transferID)
	if err != nil {
		t.Fatal(err)
	}
	settled := *before
	settled.State.Status = "settled"
	if err := manager.rgbManager.projectionStore.SavePendingTransferState(&settled); err != nil {
		t.Fatal(err)
	}
	if err := manager.rgbManager.projectionStore.CompactSettledRecipientConsignments([]string{transferID}); err != nil {
		t.Fatal(err)
	}
	after, err := manager.rgbManager.projectionStore.LoadPendingTransfer(transferID)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.RecipientConsignment) == 0 || len(after.RecipientConsignment) != 0 {
		t.Fatalf("fixture did not compact recipient cache: before=%d after=%d",
			len(before.RecipientConsignment), len(after.RecipientConsignment))
	}
	if !sameRGB11BroadcastIntent(before, after) {
		t.Fatal("terminal status or duplicate recipient bytes changed immutable broadcast intent identity")
	}
}

func TestRGB11AccountManagedSyncPublishesActiveRecoveryClosure(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	defer func() { _chain = oldChain }()

	manager, remote, store, _ := accountTTLNoopFixture(t)
	manager.accountBackgroundWG.Wait()
	const transferID = "lifecycle-active-transfer-in-stable-closure"
	saveRGB11StatusTransfer(t, manager, transferID, "prepared")

	if err := manager.SyncAccountManagementState(context.Background()); err != nil {
		t.Fatalf("stable account sync must be able to publish active RGB recovery material: %v", err)
	}
	payloads, err := accountTestPayloads(manager, rgb11AccountManagedProviderID)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := manager.accountManagedDataCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Scopes) != 1 {
		t.Fatalf("unexpected test account scope count: %d", len(catalog.Scopes))
	}
	payload, ok := payloads[catalog.Scopes[0].ID()]
	if !ok {
		t.Fatalf("stable recovery payload omitted scope %q", catalog.Scopes[0].ID())
	}
	recovery, err := rgb11wallet.DecodeRecoveryPackage(payload.Payload)
	if err != nil {
		t.Fatalf("decode stable RGB11 recovery package: %v", err)
	}
	found := false
	for _, record := range recovery.ProjectionRecords {
		if record.Key == "pending-"+transferID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("stable recovery package omitted active transfer %q", transferID)
	}
	if err := manager.SyncAccountManagementState(context.Background()); err != nil {
		t.Fatalf("repeated stable closure publication must be idempotent: %v", err)
	}

	// Install the same closure as a real signed v1 record, using the former
	// R11K writer. The v2 device must keep that authenticated receipt.
	require.Equal(t, byte(2), payload.Payload[4])
	raw := coreRecoveryPackageRaw(t, payload.Payload)
	defer zeroBytes(raw)
	var legacy bytes.Buffer
	legacy.WriteString("R11K\x01")
	writer, err := flate.NewWriter(&legacy, flate.BestCompression)
	require.NoError(t, err)
	_, err = writer.Write(raw)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	defer zeroBytes(legacy.Bytes())

	scope := catalog.Scopes[0].ID()
	entry, err := accountEntry(manager.accountSecret, catalog.AccountID, rgb11AccountManagedProviderID, scope)
	require.NoError(t, err)
	current, err := store.GetAuthoritative(entry.Key)
	require.NoError(t, err)
	require.NotNil(t, current)
	sealed, err := sealAccountPayload(manager.accountSecret, catalog.AccountID, catalog.Network, entry, legacy.Bytes())
	require.NoError(t, err)
	root, err := manager.accountManagementRootWallet()
	require.NoError(t, err)
	oldRecord, err := newDKVSAccountSignedRecordWithFreeLocal(root, entry.Key, sealed,
		dkvsindexer.RecordOptions{Seq: current.Seq + 1, IssueHeight: current.IssueHeight, TTL: current.TTL})
	require.NoError(t, err)
	seed := NewSatsNetDKVSClient("http", "dkvs.test", "testnet", remote).WithWriteSigner(root)
	_, err = seed.PutRecord(oldRecord)
	require.NoError(t, err)
	require.NoError(t, manager.dkvs.ensureCurrentSubscription(store.client))

	registry, key := manager.rgbManager.scopeStates, manager.rgbManager.rgb11ScopeKey()
	assetGeneration := func() uint64 {
		registry.mu.RLock()
		defer registry.mu.RUnlock()
		return registry.assetGenerations[key]
	}
	replica := newDKVSReplicaStore(manager.db)
	outbox, err := replica.LoadOutbox(store.client.replicaNamespace)
	require.NoError(t, err)
	assertNoRewrite := func() {
		t.Helper()
		before := accountTestRow(t, manager, entry.Provider, entry.Scope)
		generation := assetGeneration()
		require.NoError(t, manager.SyncAccountManagementState(context.Background()))
		require.Equal(t, generation, assetGeneration(), "equal content must not publish an RGB import")
		installed := accountTestRow(t, manager, entry.Provider, entry.Scope)
		require.Equal(t, before.Generation, installed.Generation)
		require.Equal(t, installed.Generation, installed.Confirmed)
		require.False(t, installed.Conflict || installed.Restoring)
		require.NotNil(t, installed.Baseline)
		require.True(t, bytes.Equal(oldRecord.Value, installed.Value))
		require.Equal(t, dkvsindexer.RecordHash(oldRecord), dkvsindexer.RecordHash(installed.Baseline))
		retained, err := store.GetAuthoritative(entry.Key)
		require.NoError(t, err)
		require.NotNil(t, retained)
		require.NotNil(t, retained.record)
		require.Equal(t, oldRecord.Seq, retained.Seq)
		require.Equal(t, dkvsindexer.RecordHash(oldRecord), dkvsindexer.RecordHash(retained.record))
		pending, err := replica.LoadOutbox(store.client.replicaNamespace)
		require.NoError(t, err)
		require.True(t, reflect.DeepEqual(outbox, pending), "equivalent encoding changed the outbox")
	}
	assertNoRewrite() // Clean receipt comparison against the received v1 payload.
	require.NoError(t, accountTestChange(manager, entry.Provider, entry.Scope))
	assertNoRewrite() // Dirty export uses v2, but the business closure is unchanged.

	const nextTransfer = "lifecycle-second-active-transfer"
	saveRGB11StatusTransfer(t, manager, nextTransfer, "prepared")
	require.NoError(t, accountTestChange(manager, entry.Provider, entry.Scope))
	require.NoError(t, manager.SyncAccountManagementState(context.Background()))
	updated, err := store.GetAuthoritative(entry.Key)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.Equal(t, oldRecord.Seq+1, updated.Seq)
	updatedPayload, err := openAccountPayload(manager.accountSecret, catalog.AccountID, catalog.Network, entry, updated.Value)
	require.NoError(t, err)
	defer zeroBytes(updatedPayload)
	updatedClosure, err := rgb11wallet.DecodeRecoveryPackage(updatedPayload)
	require.NoError(t, err)
	require.Equal(t, byte(2), updatedPayload[4])
	var pendingKeys []string
	for _, record := range updatedClosure.ProjectionRecords {
		pendingKeys = append(pendingKeys, record.Key)
	}
	require.Contains(t, pendingKeys, "pending-"+transferID)
	require.Contains(t, pendingKeys, "pending-"+nextTransfer)
}

func TestRGB11ManagedNewDoesNotUseActiveTransitionAsAccountWideBusyGate(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	defer func() { _chain = oldChain }()

	manager := configuredRGB11ManagedOperationTestManager(t)
	manager.rgbManager.scopeStates.stopReconciliations()
	saveRGB11StatusTransfer(t, manager, "unrelated-pending-transfer", "prepared")
	called := false
	_, err := runRGB11ManagedOperation(manager, context.Background(), rgb11ManagedOperationNew,
		func(*rgb11Manager) (struct{}, error) {
			called = true
			return struct{}{}, nil
		})
	if err != nil || !called {
		t.Fatalf("an unrelated pending RGB operation blocked new scoped work: called=%t err=%v", called, err)
	}
	if _, err := manager.rgbManager.projectionStore.LoadPendingTransfer("unrelated-pending-transfer"); err != nil {
		t.Fatalf("existing operation was lost while allowing unrelated work: %v", err)
	}
}
