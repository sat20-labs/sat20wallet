package rgb11wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"strings"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	indexerdb "github.com/sat20-labs/indexer/indexer/db"
)

type testEvidence struct{}

func (testEvidence) GetGenesisHash() (string, error) {
	return "", errors.New("store-only test evidence has no Bitcoin chain")
}

func (testEvidence) GetUTXO(string) (*BitcoinUTXO, error)         { return nil, nil }
func (testEvidence) GetRawTx(string) ([]byte, error)              { return nil, nil }
func (testEvidence) GetTxStatus(string) (*BitcoinTxStatus, error) { return nil, nil }
func (testEvidence) GetOutspend(string) (*BitcoinOutspend, error) { return nil, nil }
func (testEvidence) GetTip() (*BitcoinTip, error)                 { return nil, nil }
func (testEvidence) Broadcast([]byte) (string, error)             { return "", nil }

type testValidator struct{ receipt *ValidationReceipt }

func (v testValidator) ValidateConsignment(context.Context, []byte, BitcoinEvidenceProvider) (*ValidationReceipt, error) {
	copy := *v.receipt
	copy.Allocations = append([]ValidatedAllocation(nil), v.receipt.Allocations...)
	return &copy, nil
}

type recordingLocker struct {
	utxo   string
	reason string
}

func (l *recordingLocker) LockUtxo(utxo, reason string) error {
	l.utxo, l.reason = utxo, reason
	return nil
}

func TestProjectionAndProofAreStoredTogether(t *testing.T) {
	db := indexerdb.NewKVDB(t.TempDir())
	defer db.Close()
	locker := &recordingLocker{}
	store := NewProjectionStore(db, locker)
	if err := store.SetScope("wallet-1-account-0"); err != nil {
		t.Fatal(err)
	}
	official := "rgb:Ar4ouaLv-b7f7Dc_-z5EMvtu-FA5KNh1-nlae~jk-8xMBo7E"
	amount, err := indexer.NewDecimalFromString("42.50", 2)
	if err != nil {
		t.Fatal(err)
	}
	assetName, err := NewContractAssetKey(official, indexer.ASSET_TYPE_FT, "TEST")
	if err != nil {
		t.Fatal(err)
	}
	asset := &indexer.AssetInfo{Name: assetName, Amount: *amount.Clone(), BindingSat: 0}
	output := indexer.NewTxOutput(1000)
	output.OutPointStr = "0000000000000000000000000000000000000000000000000000000000000001:0"
	raw := []byte("consensus-validated-consignment")
	objectHash := sha256.Sum256(raw)
	receipt, err := store.ValidateAndStoreConsignment(context.Background(), testValidator{receipt: &ValidationReceipt{
		Version: 1, EngineBuildID: RGB11EngineBuildID, ConsignmentHash: hex.EncodeToString(objectHash[:]),
		ContractID: official, SchemaID: "schema", StateHash: [32]byte{1}, Status: "valid",
		Allocations: []ValidatedAllocation{{OutPoint: output.OutPointStr, AssetName: asset.Name, Amount: *amount.Clone(), OperationID: "op", AssignmentType: 4000, StateClass: "fungible", SealDisclosure: []byte{1}}},
	}}, testEvidence{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	receiptHash, err := receipt.Hash()
	if err != nil {
		t.Fatal(err)
	}
	proof := &AllocationProof{OutPoint: output.OutPointStr, AssetName: asset.Name, OperationID: "op", AssignmentType: 4000, StateClass: "fungible", SealDisclosure: []byte{1}, Status: "valid", ConsignmentHash: receipt.ConsignmentHash, ValidationHash: receiptHash}
	if err := store.CommitProjection(output, asset, proof); err != nil {
		t.Fatal(err)
	}
	if locker.utxo != output.OutPointStr || locker.reason != sdkcommon.UtxoLockRGB {
		t.Fatalf("carrier not locked: %+v", locker)
	}
	if err := store.AssertConsistent(output.OutPointStr, asset.Name); err != nil {
		t.Fatal(err)
	}
	// Batch recipients can revalidate the same consignment seconds apart.
	// The second validation must not invalidate proofs referencing the first.
	revalidated := *receipt
	revalidated.ValidatedAt++
	repeated, err := store.ValidateAndStoreConsignment(context.Background(), testValidator{receipt: &revalidated}, testEvidence{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if repeatedHash, err := repeated.Hash(); err != nil || repeatedHash != receiptHash {
		t.Fatalf("repeat validation changed the referenced receipt hash: %v", err)
	}
	if err := store.AssertConsistent(output.OutPointStr, asset.Name); err != nil {
		t.Fatalf("repeat validation invalidated the existing proof: %v", err)
	}
	// Reusing an immutable receipt still requires current consensus validation,
	// and a changed result must never replace the evidence of existing proofs.
	for _, change := range []func(*ValidationReceipt){
		func(value *ValidationReceipt) { value.Status = "invalid" },
		func(value *ValidationReceipt) { value.StateHash[0]++ },
		func(value *ValidationReceipt) { value.EngineBuildID = "different-engine" },
	} {
		changed := revalidated
		change(&changed)
		if _, err := store.ValidateAndStoreConsignment(context.Background(), testValidator{receipt: &changed}, testEvidence{}, raw); err == nil {
			t.Fatal("changed consensus receipt was accepted")
		}
		if err := store.AssertConsistent(output.OutPointStr, asset.Name); err != nil {
			t.Fatalf("rejected validation changed the existing proof: %v", err)
		}
	}
	loaded, err := store.LoadOutput(output.OutPointStr)
	if err != nil {
		t.Fatal(err)
	}
	projected := loaded.GetAsset(&asset.Name)
	if projected == nil || projected.Cmp(amount) != 0 {
		t.Fatalf("bad projected amount %v", projected)
	}
	secondOfficial := "rgb:Br4ouaLv-b7f7Dc_-z5EMvtu-FA5KNh1-nlae~jk-8xMBo7E"
	secondName, err := NewContractAssetKey(secondOfficial, indexer.ASSET_TYPE_FT, "TEST2")
	if err != nil {
		t.Fatal(err)
	}
	secondAmount, err := indexer.NewDecimalFromString("7", 0)
	if err != nil {
		t.Fatal(err)
	}
	secondRaw := []byte("second-consensus-validated-consignment")
	secondObjectHash := sha256.Sum256(secondRaw)
	secondReceipt, err := store.ValidateAndStoreConsignment(context.Background(), testValidator{receipt: &ValidationReceipt{
		Version: 1, EngineBuildID: RGB11EngineBuildID, ConsignmentHash: hex.EncodeToString(secondObjectHash[:]),
		ContractID: secondOfficial, SchemaID: "schema", StateHash: [32]byte{2}, Status: "valid",
		Allocations: []ValidatedAllocation{{OutPoint: output.OutPointStr, AssetName: secondName, Amount: *secondAmount.Clone(), OperationID: "op-2", AssignmentType: 4000, StateClass: "fungible", SealDisclosure: []byte{2}}},
	}}, testEvidence{}, secondRaw)
	if err != nil {
		t.Fatal(err)
	}
	secondReceiptHash, err := secondReceipt.Hash()
	if err != nil {
		t.Fatal(err)
	}
	secondAsset := &indexer.AssetInfo{Name: secondName, Amount: *secondAmount.Clone(), BindingSat: 0}
	secondProof := &AllocationProof{OutPoint: output.OutPointStr, AssetName: secondName, OperationID: "op-2", AssignmentType: 4000, StateClass: "fungible", SealDisclosure: []byte{2}, Status: "valid", ConsignmentHash: secondReceipt.ConsignmentHash, ValidationHash: secondReceiptHash}
	if err := store.CommitProjection(output, secondAsset, secondProof); err != nil {
		t.Fatal(err)
	}
	merged, err := store.LoadOutput(output.OutPointStr)
	if err != nil {
		t.Fatal(err)
	}
	if merged.GetAsset(&asset.Name) == nil || merged.GetAsset(&secondName) == nil {
		t.Fatalf("same-outpoint RGB11 assets were not merged: %+v", merged.Assets)
	}
	balance, err := store.Balance(asset.Name)
	if err != nil || balance.Cmp(amount) != 0 {
		t.Fatalf("bad rebuilt balance %v err=%v", balance, err)
	}

	snapshot, err := store.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	restoredDB := indexerdb.NewKVDB(t.TempDir())
	defer restoredDB.Close()
	restored := NewProjectionStore(restoredDB, &recordingLocker{})
	if err := restored.SetScope("different-local-wallet-id-account-0"); err != nil {
		t.Fatal(err)
	}
	if err := restored.ImportSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := restored.AssertConsistent(output.OutPointStr, asset.Name); err != nil {
		t.Fatalf("restored projection is inconsistent: %v", err)
	}
	restoredBalance, err := restored.Balance(asset.Name)
	if err != nil || restoredBalance.Cmp(amount) != 0 {
		t.Fatalf("restored balance %v err=%v", restoredBalance, err)
	}
}

func TestBalanceExcludesOrphanedProof(t *testing.T) {
	db := indexerdb.NewKVDB(t.TempDir())
	defer db.Close()
	store := NewProjectionStore(db, &recordingLocker{})
	if err := store.SetScope("wallet-orphaned-proof-account-0"); err != nil {
		t.Fatal(err)
	}
	contractID := "rgb:Ar4ouaLv-b7f7Dc_-z5EMvtu-FA5KNh1-nlae~jk-8xMBo7E"
	assetName, err := NewContractAssetKey(contractID, indexer.ASSET_TYPE_FT, "TEST")
	if err != nil {
		t.Fatal(err)
	}
	amount := indexer.NewDefaultDecimal(25)
	asset := &indexer.AssetInfo{Name: assetName, Amount: *amount.Clone(), BindingSat: 0}
	output := indexer.NewTxOutput(1_000)
	output.OutPointStr = strings.Repeat("11", 32) + ":0"
	raw := []byte("orphaned allocation consignment")
	digest := sha256.Sum256(raw)
	receipt, err := store.ValidateAndStoreConsignment(context.Background(), testValidator{receipt: &ValidationReceipt{
		Version: 1, EngineBuildID: RGB11EngineBuildID, ConsignmentHash: hex.EncodeToString(digest[:]),
		ContractID: contractID, SchemaID: "schema", StateHash: [32]byte{1}, Status: "valid",
		Allocations: []ValidatedAllocation{{
			OutPoint: output.OutPointStr, AssetName: assetName, Amount: *amount.Clone(),
			OperationID: "op", AssignmentType: 4000, StateClass: "fungible", SealDisclosure: []byte{1},
		}},
	}}, testEvidence{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	receiptHash, err := receipt.Hash()
	if err != nil {
		t.Fatal(err)
	}
	proof := &AllocationProof{
		OutPoint: output.OutPointStr, AssetName: assetName, OperationID: "op", AssignmentType: 4000,
		StateClass: "fungible", SealDisclosure: []byte{1}, ConsignmentHash: receipt.ConsignmentHash,
		ValidationHash: receiptHash, Status: "valid",
	}
	if err := store.CommitProjection(output, asset, proof); err != nil {
		t.Fatal(err)
	}
	proof.Status = "orphaned"
	if err := store.SaveProofState(proof); err != nil {
		t.Fatal(err)
	}
	if balance, err := store.Balance(assetName); err != nil || balance != nil {
		t.Fatalf("orphaned allocation remained in current balance: balance=%v err=%v", balance, err)
	}
}

func TestValidationReceiptHashUsesStableStrictEncoding(t *testing.T) {
	roundTripAsset, err := NewContractAssetKey("rgb:Ar4ouaLv-b7f7Dc_-z5EMvtu-FA5KNh1-nlae~jk-8xMBo7E", indexer.ASSET_TYPE_FT, "asset")
	if err != nil {
		t.Fatal(err)
	}

	amount, err := indexer.NewDecimalFromString("42.50", 2)
	if err != nil {
		t.Fatal(err)
	}
	receipt := &ValidationReceipt{
		Version: 1, EngineBuildID: "test-engine", ConsignmentHash: strings.Repeat("a", 64),
		ContractID: "rgb:Ar4ouaLv-b7f7Dc_-z5EMvtu-FA5KNh1-nlae~jk-8xMBo7E", SchemaID: "schema",
		StateHash: [32]byte{1}, ValidatedAt: 1, Status: "valid",
		Allocations: []ValidatedAllocation{{
			OutPoint:  "0000000000000000000000000000000000000000000000000000000000000001:0",
			AssetName: roundTripAsset,
			Amount:    *amount, OperationID: "op", AssignmentType: 4000, StateClass: "fungible", SealDisclosure: []byte{1},
		}},
	}
	first, err := receipt.Hash()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := encode(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(encoded, []byte(rgb11StoreMagic)) {
		t.Fatalf("receipt was not stored with the strict RGB11 record envelope")
	}
	var restored ValidationReceipt
	if err := decode(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	second, err := restored.Hash()
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("receipt hash changed after strict storage round trip: %s != %s", first, second)
	}

	const later = 1_700_000_000
	restored.ValidatedAt = later
	if hash, err := restored.Hash(); err != nil || hash != first {
		t.Fatalf("receipt hash changed with validation time: hash=%s err=%v", hash, err)
	}
	if restored.ValidatedAt != later {
		t.Fatal("hashing changed the receipt validation time")
	}

	restored.Allocations[0].SealDisclosure = []byte{2}
	if hash, err := restored.Hash(); err != nil || hash == first {
		t.Fatalf("receipt hash did not bind the changed allocation seal: hash=%s err=%v", hash, err)
	}
}

func TestLocalMetadataIsScopedAndExcludedFromPortableSnapshot(t *testing.T) {
	db := indexerdb.NewKVDB(t.TempDir())
	defer db.Close()
	store := NewProjectionStore(db, nil)
	if err := store.SetScope("wallet-1-account-0"); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveLocalMetadata("wallet-head", []byte("head-7")); err != nil {
		t.Fatal(err)
	}
	value, err := store.LoadLocalMetadata("wallet-head")
	if err != nil || string(value) != "head-7" {
		t.Fatalf("load local metadata: %q err=%v", value, err)
	}
	records, err := store.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.Key == "wallet-head" {
			t.Fatal("device-local wallet head leaked into portable RGB state")
		}
	}
	if err := store.SetScope("wallet-2-account-0"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadLocalMetadata("wallet-head"); err == nil {
		t.Fatal("wallet head leaked across local wallet scopes")
	}
}

type failLocalWriteDB struct {
	indexer.KVDB
	failure error
}

func (db *failLocalWriteDB) Write([]byte, []byte) error { return db.failure }

func TestLocalMetaRestartAndFailure(t *testing.T) {
	path := t.TempDir()
	db := indexerdb.NewKVDB(path)
	store := NewProjectionStore(db, nil)
	if err := store.SetScope("wallet-1-account-0"); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveLocalMetadata("l1-monitor-v1", []byte("tip-7")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := indexerdb.NewKVDB(path)
	defer reopened.Close()
	failure := errors.New("local write failed")
	failed := NewProjectionStore(&failLocalWriteDB{KVDB: reopened, failure: failure}, nil)
	if err := failed.SetScope("wallet-1-account-0"); err != nil {
		t.Fatal(err)
	}
	if value, err := failed.LoadLocalMetadata("l1-monitor-v1"); err != nil || string(value) != "tip-7" {
		t.Fatalf("checkpoint did not survive restart: value=%q err=%v", value, err)
	}
	if err := failed.SaveLocalMetadata("l1-monitor-v1", []byte("tip-8")); !errors.Is(err, failure) {
		t.Fatalf("local write failure was hidden: %v", err)
	}
	if value, err := failed.LoadLocalMetadata("l1-monitor-v1"); err != nil || string(value) != "tip-7" {
		t.Fatalf("failed write changed checkpoint: value=%q err=%v", value, err)
	}
}

func TestSettledBatchDropsOnlySenderDeliveryConsignment(t *testing.T) {
	db := indexerdb.NewKVDB(t.TempDir())
	defer db.Close()
	store := NewProjectionStore(db, nil)
	if err := store.SetScope("wallet-batch-account-0"); err != nil {
		t.Fatal(err)
	}
	recipient := []byte("shared-recipient-consignment")
	recipientDigest := sha256.Sum256(recipient)
	recipientHash := hex.EncodeToString(recipientDigest[:])
	ids := []string{"recipient-1", "recipient-2"}
	pending := make([]*PendingTransfer, 0, len(ids))
	for _, id := range ids {
		pending = append(pending, &PendingTransfer{
			State: TransferState{
				TransferID: id, Direction: "send", Status: "pending", ConsignmentHash: recipientHash,
				BatchID: "batch", BatchSize: len(ids), BatchTransferIDs: append([]string(nil), ids...),
			},
			RecipientConsignment: append([]byte(nil), recipient...),
			LocalConsignment:     []byte("wallet-change-consignment"),
			SignedTx:             []byte("signed-tx"), SignedPSBT: []byte("signed-psbt"),
		})
	}
	if err := store.SavePendingTransfers(pending); err != nil {
		t.Fatal(err)
	}
	if err := store.CompactSettledRecipientConsignments(ids); err != nil {
		t.Fatal(err)
	}
	stillPending, err := store.LoadPendingTransfer(ids[0])
	if err != nil || len(stillPending.RecipientConsignment) == 0 {
		t.Fatalf("unsettled delivery copy was removed: pending=%+v err=%v", stillPending, err)
	}
	for _, item := range pending {
		item.State.Status = "settled"
	}
	if err := store.SavePendingTransferStates(pending); err != nil {
		t.Fatal(err)
	}
	if err := store.CompactSettledRecipientConsignments(ids); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		compacted, err := store.LoadPendingTransfer(id)
		if err != nil || len(compacted.RecipientConsignment) != 0 || len(compacted.LocalConsignment) == 0 {
			t.Fatalf("compacted transfer %s=%+v err=%v", id, compacted, err)
		}
	}
	retained, err := store.LoadObject(recipientHash)
	if err != nil || !bytes.Equal(retained, recipient) {
		t.Fatalf("settled compaction removed immutable recipient history: body=%q err=%v", retained, err)
	}
}
