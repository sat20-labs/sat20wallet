package wallet

import (
	"bytes"
	"errors"
	"fmt"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

type expiredCancelEvidence struct {
	mu          sync.Mutex
	status      *rgb11wallet.BitcoinTxStatus
	statusErr   error
	outspends   map[string]*rgb11wallet.BitcoinOutspend
	outspendErr map[string]error
	utxos       map[string]*rgb11wallet.BitcoinUTXO
	utxoErr     map[string]error
}

func (*expiredCancelEvidence) GetGenesisHash() (string, error) {
	return chaincfg.TestNet4Params.GenesisHash.String(), nil
}

func (e *expiredCancelEvidence) GetUTXO(outpoint string) (*rgb11wallet.BitcoinUTXO, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.utxoErr[outpoint]; err != nil {
		return nil, err
	}
	value := e.utxos[outpoint]
	if value == nil {
		return nil, fmt.Errorf("unknown UTXO %s", outpoint)
	}
	copy := *value
	copy.PkScript = append([]byte(nil), value.PkScript...)
	return &copy, nil
}

func (*expiredCancelEvidence) GetRawTx(string) ([]byte, error) { return nil, errors.New("not found") }

func (e *expiredCancelEvidence) GetTxStatus(txid string) (*rgb11wallet.BitcoinTxStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.statusErr != nil {
		return nil, e.statusErr
	}
	if e.status == nil {
		return &rgb11wallet.BitcoinTxStatus{TxID: txid}, nil
	}
	copy := *e.status
	return &copy, nil
}

func (e *expiredCancelEvidence) GetOutspend(outpoint string) (*rgb11wallet.BitcoinOutspend, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.outspendErr[outpoint]; err != nil {
		return nil, err
	}
	value := e.outspends[outpoint]
	if value == nil {
		return &rgb11wallet.BitcoinOutspend{}, nil
	}
	copy := *value
	return &copy, nil
}

func (*expiredCancelEvidence) GetTip() (*rgb11wallet.BitcoinTip, error) {
	return &rgb11wallet.BitcoinTip{Height: 1, BlockHash: "tip"}, nil
}

func (*expiredCancelEvidence) Broadcast([]byte) (string, error) {
	return "", errors.New("unexpected broadcast")
}

type expiredCancelFixture struct {
	manager     *Manager
	evidence    *expiredCancelEvidence
	transferIDs []string
	input       string
	witnessTxID string
	dbPath      string
}

func newExpiredCancelFixture(t *testing.T, batchSize int, states ...accountGroupState) *expiredCancelFixture {
	t.Helper()
	if len(states) > 1 {
		t.Fatal("cancel fixture accepts one instance account state")
	}
	state := accountGroupInactive
	if len(states) == 1 {
		state = states[0]
	}
	if state != accountGroupInactive && state != accountGroupUnprepared {
		t.Fatal("cancel fixture requires KnownInactive or explicit Unprepared")
	}
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	fixture, pending := buildExpiredCancelFixture(t, batchSize)
	if state == accountGroupInactive {
		prepareRGBGroup(t, fixture.manager, state)
	}
	seedExpiredCancelFixture(t, fixture, pending)
	return fixture
}

// Only the selected local-cancellation group establishes account discovery.
// These synthetic records are unit-state seeds, not portable recovery proofs.
func newExpiredCancelGroup(t *testing.T, batchSize int) *expiredCancelFixture {
	t.Helper()
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	fixture, pending := buildExpiredCancelFixture(t, batchSize)
	prepareAccountGroup(t, fixture.manager, accountGroupInactive,
		"inflict resource march liquid pigeon salad ankle miracle badge twelve smart wire", "password")
	seedExpiredCancelFixture(t, fixture, pending)
	return fixture
}

// Construct identity, evidence and pending values without persisting an RGB
// mutation. The outer group may now coordinate its real account baseline.
func buildExpiredCancelFixture(t *testing.T, batchSize int) (*expiredCancelFixture, []*rgb11wallet.PendingTransfer) {
	t.Helper()
	testWallet := NewInternalWalletWithMnemonic(
		"inflict resource march liquid pigeon salad ankle miracle badge twelve smart wire",
		"", &chaincfg.TestNet4Params,
	)
	if testWallet == nil {
		t.Fatal("create wallet")
	}
	inputHash := chainhash.Hash{1, 2, 3, 4}
	input := wire.OutPoint{Hash: inputHash, Index: 2}
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&input, nil, nil))
	for i := 0; i <= batchSize; i++ {
		tx.AddTxOut(wire.NewTxOut(330+int64(i), []byte{0x51}))
	}
	var raw bytes.Buffer
	if err := tx.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	packet, err := psbt.NewFromUnsignedTx(tx)
	if err != nil {
		t.Fatal(err)
	}
	var encodedPSBT bytes.Buffer
	if err := packet.Serialize(&encodedPSBT); err != nil {
		t.Fatal(err)
	}
	witnessTxID := tx.TxHash().String()
	inputText := input.String()
	evidence := &expiredCancelEvidence{
		outspends:   make(map[string]*rgb11wallet.BitcoinOutspend),
		outspendErr: make(map[string]error), utxoErr: make(map[string]error),
		utxos: map[string]*rgb11wallet.BitcoinUTXO{
			inputText: {OutPoint: inputText, Value: 10_000, Confirmations: 6},
		},
	}
	dbPath := t.TempDir()
	manager := newRGB11FlowManagerAt(t, testWallet, &rgb11FlowIndexer{outputs: make(map[string]*TxOutput)}, evidence, 201, dbPath, accountGroupUnprepared)
	ids := make([]string, batchSize)
	for i := range ids {
		ids[i] = testRGB11ConsignmentID(t, fmt.Sprintf("expired-transfer-%d", i))
	}
	expiry := time.Now().Add(-time.Hour).Unix()
	senderID, err := dkvsAccountID(testWallet)
	if err != nil {
		t.Fatal(err)
	}
	receiverWallet := NewInternalWalletWithMnemonic(
		"comfort very add tuition senior run eight snap burst appear exile dutch",
		"", &chaincfg.TestNet4Params,
	)
	receiverID, err := dkvsAccountID(receiverWallet)
	if err != nil {
		t.Fatal(err)
	}
	consignment := []byte("expired-recipient-consignment")
	localConsignment := []byte("expired-local-consignment")
	consignmentHash := rgb11ObjectHash(consignment)
	pendingList := make([]*rgb11wallet.PendingTransfer, 0, batchSize)
	for i, transferID := range ids {
		messageID, err := rgb11AddressMessageID(transferID)
		if err != nil {
			t.Fatal(err)
		}
		relayKey, err := dkvsindexer.MailMsgKey(receiverID, senderID, messageID)
		if err != nil {
			t.Fatal(err)
		}
		ackKey, err := dkvsindexer.MailMsgKey(senderID, receiverID, messageID)
		if err != nil {
			t.Fatal(err)
		}
		pendingList = append(pendingList, &rgb11wallet.PendingTransfer{
			State: rgb11wallet.TransferState{
				TransferID: transferID, BatchID: "expired-batch", BatchTransferIDs: append([]string(nil), ids...),
				BatchSize: batchSize, RecipientVout: uint32(i + 1), TransportMode: RGB11AddressTransport,
				Direction: "send", RecipientID: receiverID, AddressMode: true,
				AddressMessageID: messageID, SenderAccountID: senderID, ReceiverAccountID: receiverID,
				SyntheticInvoiceRemoved: true,
				InputOutPoints:          []string{inputText}, OutputOutPoints: []string{fmt.Sprintf("%s:%d", witnessTxID, i+1)},
				Expiry: expiry, RelayExpiry: expiry, ConsignmentHash: consignmentHash,
				WitnessTxID: witnessTxID, AckStatus: "awaiting-persistence", Status: "prepared",
				DeliveryTemporary: true, RelayRecordKey: relayKey, AckRecordKey: ackKey, RelayDurability: "LOCAL_ONLY",
			},
			RecipientConsignment: append([]byte(nil), consignment...),
			LocalConsignment:     append([]byte(nil), localConsignment...),
			SignedTx:             append([]byte(nil), raw.Bytes()...), SignedPSBT: append([]byte(nil), encodedPSBT.Bytes()...),
			ReservationID: "expired-reservation", CreatedAt: time.Now().Add(-2 * time.Hour).Unix(),
		})
	}
	return &expiredCancelFixture{manager: manager, evidence: evidence, transferIDs: ids, input: inputText, witnessTxID: witnessTxID, dbPath: dbPath}, pendingList
}

func seedExpiredCancelFixture(t *testing.T, fixture *expiredCancelFixture, pending []*rgb11wallet.PendingTransfer) {
	t.Helper()
	if err := fixture.manager.rgbManager.projectionStore.SavePendingTransfers(pending); err != nil {
		t.Fatal(err)
	}
	if err := fixture.manager.utxoLockerL1.TryReserve([]string{fixture.input}, sdkcommon.UtxoLockRGBPending, "expired-reservation"); err != nil {
		t.Fatal(err)
	}
}

func assertExpiredTombstone(t *testing.T, fixture *expiredCancelFixture) {
	t.Helper()
	for _, id := range fixture.transferIDs {
		pending, err := fixture.manager.rgbManager.projectionStore.LoadPendingTransfer(id)
		if err != nil {
			t.Fatal(err)
		}
		if pending.State.Status != "rejected" || pending.State.AckStatus != "rejected" ||
			pending.State.RejectReason != rgb11RejectReasonInvoiceExpired || pending.State.WitnessTxID != fixture.witnessTxID ||
			len(pending.State.InputOutPoints) == 0 || len(pending.State.OutputOutPoints) == 0 ||
			pending.State.ConsignmentHash == "" {
			t.Fatalf("incomplete tombstone: %+v", pending.State)
		}
		if len(pending.SignedTx) != 0 || len(pending.SignedPSBT) != 0 ||
			len(pending.RecipientConsignment) != 0 || len(pending.LocalConsignment) != 0 ||
			pending.RecipientObjectHash != "" || pending.LocalObjectHash != "" {
			t.Fatal("private payload was not compacted")
		}
	}
	if lock := fixture.manager.utxoLockerL1.GetLockedUtxoList()[fixture.input]; lock != nil {
		t.Fatalf("reservation was not released: %+v", lock)
	}
}

func TestCancelExpiredRGB11TransferSuccessBatchAndIdempotent(t *testing.T) {
	for _, batchSize := range []int{1, 2} {
		t.Run(fmt.Sprintf("batch-%d", batchSize), func(t *testing.T) {
			fixture := newExpiredCancelGroup(t, batchSize)
			if err := fixture.manager.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); err != nil {
				t.Fatal(err)
			}
			assertExpiredTombstone(t, fixture)
			if err := fixture.manager.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[len(fixture.transferIDs)-1]); err != nil {
				t.Fatalf("idempotent cancel failed: %v", err)
			}
			assertExpiredTombstone(t, fixture)
		})
	}
}

func TestRGB11StartupAcceptsCompactedRejectedTransfer(t *testing.T) {
	fixture := newExpiredCancelGroup(t, 1)
	owner := fixture.manager
	if err := owner.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); err != nil {
		t.Fatal(err)
	}
	assertExpiredTombstone(t, fixture)
	phase, err := owner.rgbManager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil || phase.State.Status != "rejected" || len(phase.SignedTx) != 0 || len(phase.SignedPSBT) != 0 {
		t.Fatalf("fixture must be a genuinely compacted, unbroadcast rejection: %v", err)
	}
	if err := owner.restoreLocalRGB11CarrierLocks(owner.localRGB11Accounts()); err != nil {
		t.Fatalf("startup required transaction payload for an already compacted rejection: %v", err)
	}
	if err := owner.rgbManager.rebuildRGB11Locks(); err != nil {
		t.Fatal(err)
	}
	if len(owner.rgbManager.rgb11ScopeState().ReservationConflicts) != 0 {
		t.Fatal("agreed compacted history was incorrectly flagged as conflicting")
	}
	assertExpiredTombstone(t, fixture)
}

func TestRGB11SettledConsumesLock(t *testing.T) {
	fixture := newExpiredCancelFixture(t, 1)
	pending, err := fixture.manager.rgbManager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	pending.State.Status = "settled"
	pending.State.AckStatus = "accepted"
	if err := fixture.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}

	if err := fixture.manager.rgbManager.rebuildRGB11Locks(); err != nil {
		t.Fatal(err)
	}
	expectedSpends, err := fixture.manager.rgbManager.rgb11ExpectedInputs()
	if err != nil {
		t.Fatal(err)
	}
	if expectedSpends[fixture.input] != fixture.witnessTxID {
		t.Fatalf("settled historical spend=%q want witness %q",
			expectedSpends[fixture.input], fixture.witnessTxID)
	}
	if lock := fixture.manager.utxoLockerL1.GetLockedUtxoList()[fixture.input]; lock != nil {
		t.Fatalf("settled spent input kept an active reservation: %+v", lock)
	}

	// A restart/rebuild must retain the expected-spend history without reviving
	// the operation lock that protected the input before settlement.
	restartedLocker := NewUtxoLocker(fixture.manager.db, nil, L1_NETWORK_BITCOIN)
	restartedLocker.Init()
	fixture.manager.utxoLockerL1 = restartedLocker
	fixture.manager.rgbManager.Manager.utxoLockerL1 = restartedLocker
	if err := fixture.manager.rgbManager.rebuildRGB11Locks(); err != nil {
		t.Fatal(err)
	}
	if lock := restartedLocker.GetLockedUtxoList()[fixture.input]; lock != nil {
		t.Fatalf("restart revived settled spent-input reservation: %+v", lock)
	}

	// If chain reconciliation later rolls the transfer back to pending, the
	// active reservation must be reconstructed before ordinary selection can use
	// the restored carrier.
	pending, err = fixture.manager.rgbManager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	pending.State.Status = "pending"
	if err := fixture.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	if err := fixture.manager.rgbManager.rebuildRGB11Locks(); err != nil {
		t.Fatal(err)
	}
	lock := restartedLocker.GetLockedUtxoList()[fixture.input]
	if lock == nil || lock.Reason != sdkcommon.UtxoLockRGBPending ||
		lock.ReservationID != pending.ReservationID {
		t.Fatalf("reorg did not restore fail-closed input reservation: %+v", lock)
	}
}

func assertCancelConsignmentMismatch(t *testing.T, f *expiredCancelFixture, mutate func(*testing.T, *expiredCancelFixture)) {
	t.Helper()
	runtime := f.manager.rgbManager
	store, scope, id := runtime.projectionStore, runtime.rgb11ScopeKey(), f.transferIDs[0]
	original, err := store.LoadPendingTransfer(id)
	if err != nil || original == nil || original.State.Status != "prepared" ||
		original.RecipientObjectHash == "" || original.State.ConsignmentHash != original.RecipientObjectHash {
		t.Fatalf("original prepared transfer must pass a complete read: %v", err)
	}

	read := func() (*rgb11wallet.PendingTransfer, *RGB11TransferReservation, *LockedUtxo) {
		release := runtime.beginRGB11ReservationRead()
		defer release()
		pending, err := store.ReadPendingTransferRecord(id)
		if err != nil {
			t.Fatalf("read private journal: %v", err)
		}
		reservationID := rgb11TransferResvID(scope, "send:"+id)
		stored, err := LoadReservation(f.manager.db, nil, RESV_TYPE_RGB11, reservationID)
		common, ok := stored.(*RGB11TransferReservation)
		if err != nil || !ok || common == nil || common.State == nil || common.Scope != scope ||
			common.Id != reservationID || common.State.TransferID != id {
			t.Fatalf("read matching common reservation: %v", err)
		}
		return pending, common, f.manager.utxoLockerL1.GetLockedUtxoList()[f.input]
	}

	mutate(t, f)
	before, common, lock := read()
	if before.State.ConsignmentHash == original.State.ConsignmentHash ||
		before.RecipientObjectHash != original.RecipientObjectHash ||
		common.State.ConsignmentHash != before.State.ConsignmentHash {
		t.Fatal("fixture mismatch did not reach the private and common journals")
	}
	if before.State.Status != "prepared" || common.State.Status != "prepared" || common.Status == RS_CLOSED ||
		original.ReservationID == "" || before.ReservationID != original.ReservationID ||
		common.LockOwner != original.ReservationID ||
		lock == nil || lock.Reason != sdkcommon.UtxoLockRGBPending || lock.ReservationID != original.ReservationID {
		t.Fatal("fixture did not preserve the original prepared reservation before cancellation")
	}
	if err := runtime.CancelExpiredRGB11Transfer(id); !errors.Is(err, rgb11wallet.ErrValidationReceipt) {
		t.Fatalf("cancellation did not reject the mismatched consignment: %v", err)
	}
	if pending, err := store.LoadPendingTransfer(id); pending != nil || !errors.Is(err, rgb11wallet.ErrValidationReceipt) {
		t.Fatalf("complete read did not reject the mismatched consignment after cancellation: %v", err)
	}
	after, afterCommon, afterLock := read()
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(common, afterCommon) || !reflect.DeepEqual(lock, afterLock) {
		t.Fatal("failed cancellation changed the prepared journal, common reservation or input lock")
	}
}

func TestCancelExpiredRGB11TransferRejectsUnsafeStateAndEvidence(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, *expiredCancelFixture)
	}{
		{"invoice-state-expiry-mismatch", func(t *testing.T, f *expiredCancelFixture) {
			pending, _ := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			pending.State.Expiry--
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"witness-txid-mismatch", func(t *testing.T, f *expiredCancelFixture) {
			pending, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			pending.State.WitnessTxID = chainhash.Hash{9}.String()
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); !errors.Is(err, ErrRGB11InvoiceMismatch) {
				t.Fatalf("rebinding witness: got %v, want immutable reservation rejection", err)
			}
			unchanged, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			if unchanged.State.WitnessTxID != f.witnessTxID {
				t.Fatal("rejected write changed the witness binding")
			}
			// Normal lifecycle writes reject rebinding. Inject corrupted persisted
			// authority directly so cancellation still exercises its tx check.
			id := rgb11TransferResvID(f.manager.rgbManager.rgb11ScopeKey(), "send:"+f.transferIDs[0])
			stored, err := LoadReservation(f.manager.db, nil, RESV_TYPE_RGB11, id)
			if err != nil {
				t.Fatal(err)
			}
			resv := stored.(*RGB11TransferReservation)
			resv.State.WitnessTxID = pending.State.WitnessTxID
			if err := SaveReservation(f.manager.db, resv); err != nil {
				t.Fatal(err)
			}
		}},
		{"signed-tx-mismatch", func(t *testing.T, f *expiredCancelFixture) {
			pending, _ := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			pending.SignedTx = append([]byte(nil), pending.SignedTx...)
			pending.SignedTx[len(pending.SignedTx)-1] ^= 1
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"input-mismatch", func(t *testing.T, f *expiredCancelFixture) {
			pending, _ := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			pending.State.InputOutPoints = []string{chainhash.Hash{7}.String() + ":0"}
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"output-mismatch", func(t *testing.T, f *expiredCancelFixture) {
			pending, _ := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			pending.State.OutputOutPoints = []string{pending.State.WitnessTxID + ":99"}
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"consignment-mismatch", func(t *testing.T, f *expiredCancelFixture) {
			pending, _ := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			pending.State.ConsignmentHash = chainhash.Hash{8}.String()
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"delivery-record-key", func(t *testing.T, f *expiredCancelFixture) {
			pending, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			pending.State.DeliveryRecordKey = pending.State.RelayRecordKey
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"delivery-record-hash", func(t *testing.T, f *expiredCancelFixture) {
			pending, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			pending.State.DeliveryRecordHash = chainhash.Hash{1}.String()
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"delivery-mode", func(t *testing.T, f *expiredCancelFixture) {
			pending, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			pending.State.DeliveryMode = "direct"
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"delivery-object-id", func(t *testing.T, f *expiredCancelFixture) {
			pending, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			pending.State.DeliveryObjectID = chainhash.Hash{1}.String()
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"delivery-issue-height", func(t *testing.T, f *expiredCancelFixture) {
			pending, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			pending.State.DeliveryIssueHeight = 1
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"delivery-ttl", func(t *testing.T, f *expiredCancelFixture) {
			pending, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			pending.State.DeliveryTTL = 1
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"delivery-acknowledged", func(t *testing.T, f *expiredCancelFixture) {
			pending, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			pending.State.DeliveryAcknowledged = true
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"delivery-cache-compacted", func(t *testing.T, f *expiredCancelFixture) {
			pending, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			pending.State.DeliveryCacheCompacted = true
			if err := f.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
				t.Fatal(err)
			}
		}},
		{"mempool", func(_ *testing.T, f *expiredCancelFixture) {
			f.evidence.status = &rgb11wallet.BitcoinTxStatus{TxID: f.witnessTxID, InMempool: true}
		}},
		{"confirmed", func(_ *testing.T, f *expiredCancelFixture) {
			f.evidence.status = &rgb11wallet.BitcoinTxStatus{TxID: f.witnessTxID, Confirmed: true}
		}},
		{"spent-input", func(_ *testing.T, f *expiredCancelFixture) {
			f.evidence.outspends[f.input] = &rgb11wallet.BitcoinOutspend{Spent: true, SpendingTx: "other"}
		}},
		{"evidence-error", func(_ *testing.T, f *expiredCancelFixture) {
			f.evidence.outspendErr[f.input] = errors.New("evidence unavailable")
		}},
		{"missing-utxo", func(_ *testing.T, f *expiredCancelFixture) {
			delete(f.evidence.utxos, f.input)
		}},
		{"reservation-owner-mismatch", func(t *testing.T, f *expiredCancelFixture) {
			if err := f.manager.utxoLockerL1.ReleaseReservation([]string{f.input}, "expired-reservation"); err != nil {
				t.Fatal(err)
			}
			if err := f.manager.utxoLockerL1.TryReserve([]string{f.input}, sdkcommon.UtxoLockRGBPending, "other-owner"); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newExpiredCancelFixture(t, 1)
			if test.name == "consignment-mismatch" {
				assertCancelConsignmentMismatch(t, fixture, test.mutate)
				return
			}
			test.mutate(t, fixture)
			beforeLock := fixture.manager.utxoLockerL1.GetLockedUtxoList()[fixture.input]
			if beforeLock == nil {
				t.Fatal("unsafe-state fixture lost its input reservation before cancellation")
			}
			beforeReason, beforeOwner := beforeLock.Reason, beforeLock.ReservationID
			cancelErr := fixture.manager.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[0])
			if cancelErr == nil {
				t.Fatal("unsafe cancellation succeeded")
			}
			if test.name == "witness-txid-mismatch" && cancelErr.Error() != fmt.Sprintf("%v: pending transaction id mismatch", ErrRGB11Inconsistent) {
				t.Fatalf("corrupt witness cancellation: got %v, want pending transaction id mismatch", cancelErr)
			}
			pending, err := fixture.manager.rgbManager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			if pending.State.Status != "prepared" {
				t.Fatalf("failed cancellation changed state to %s", pending.State.Status)
			}
			afterLock := fixture.manager.utxoLockerL1.GetLockedUtxoList()[fixture.input]
			if afterLock == nil || afterLock.Reason != beforeReason || afterLock.ReservationID != beforeOwner {
				t.Fatal("failed cancellation changed the input reservation")
			}
		})
	}
}

func TestCancelExpiredRGB11TransferRejectsPartialUnexpiredBatch(t *testing.T) {
	fixture := newExpiredCancelFixture(t, 2)
	pending, err := fixture.manager.rgbManager.projectionStore.LoadPendingTransfer(fixture.transferIDs[1])
	if err != nil {
		t.Fatal(err)
	}
	pending.State.Expiry = time.Now().Add(time.Hour).Unix()
	pending.State.RelayExpiry = pending.State.Expiry
	if err := fixture.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	if err := fixture.manager.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); err == nil {
		t.Fatal("partially unexpired batch was cancelled")
	}
	if lock := fixture.manager.utxoLockerL1.GetLockedUtxoList()[fixture.input]; lock == nil {
		t.Fatal("partial expiry released reservation")
	}
}

func TestCancelExpiredRGB11TransferRejectsDamagedTerminalTombstone(t *testing.T) {
	fixture := newExpiredCancelGroup(t, 1)
	if err := fixture.manager.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); err != nil {
		t.Fatal(err)
	}
	pending, err := fixture.manager.rgbManager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	pending.State.AckStatus = "awaiting"
	if err := fixture.manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	if err := fixture.manager.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); !errors.Is(err, ErrRGB11Inconsistent) {
		t.Fatalf("damaged terminal tombstone was accepted: %v", err)
	}
}

type failFlushDB struct{ indexer.KVDB }
type failFlushBatch struct{ indexer.WriteBatch }

func (db *failFlushDB) NewWriteBatch() indexer.WriteBatch {
	return &failFlushBatch{WriteBatch: db.KVDB.NewWriteBatch()}
}
func (*failFlushBatch) Flush() error { return errors.New("injected flush failure") }

func TestCancelExpiredRGB11TransferPersistenceFailureKeepsReservation(t *testing.T) {
	fixture := newExpiredCancelFixture(t, 1)
	store := rgb11wallet.NewProjectionStore(&failFlushDB{KVDB: fixture.manager.db}, fixture.manager.utxoLockerL1)
	if err := store.SetScope(rgb11StorageScope(fixture.manager.status.CurrentWallet, fixture.manager.status.CurrentAccount)); err != nil {
		t.Fatal(err)
	}
	fixture.manager.rgbManager.projectionStore = store
	if err := fixture.manager.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); err == nil {
		t.Fatal("expected persistence failure")
	}
	pending, err := store.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if pending.State.Status != "prepared" {
		t.Fatalf("terminal state leaked despite failed flush: %s", pending.State.Status)
	}
	lock := fixture.manager.utxoLockerL1.GetLockedUtxoList()[fixture.input]
	if lock == nil || lock.ReservationID != "expired-reservation" {
		t.Fatalf("reservation released after failed persistence: %+v", lock)
	}
}

func TestCancelExpiredRGB11TransferKeepsLocalOperationsAvailable(t *testing.T) {
	for _, change := range []string{"none", "broadcast-intent", "transaction-identity"} {
		t.Run(change, func(t *testing.T) {
			manager, transferID, evidence := newPublicExpiredRGB11CancelFixture(t)
			var once sync.Once
			releaseEvidence := func() { once.Do(func() { close(evidence.release) }) }
			defer releaseEvidence()
			cancelDone := make(chan error, 1)
			go func() { cancelDone <- manager.CancelExpiredRGB11Transfer(transferID) }()
			select {
			case <-evidence.entered:
			case err := <-cancelDone:
				t.Fatalf("public cancel did not reach Bitcoin evidence: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("cancel did not enter evidence check")
			}
			localDone := make(chan error, 1)
			go func() {
				release := manager.beginRGB11Operation()
				release()
				if _, err := manager.captureRGB11NetworkScope(false); err != nil {
					localDone <- err
					return
				}
				_, err := manager.GetRGB11State()
				localDone <- err
			}()
			select {
			case err := <-localDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("local read or scope capture waited for network evidence")
			}
			before, err := manager.rgbManager.projectionStore.LoadPendingTransfer(transferID)
			if err != nil {
				t.Fatal(err)
			}
			if change != "none" {
				updated := cloneRGB11BroadcastIntent(before)
				if change == "broadcast-intent" {
					updated.State.Status = rgb11StatusBroadcastAttempted
				} else {
					updated.SignedTx = append([]byte(nil), updated.SignedTx...)
					updated.SignedTx[len(updated.SignedTx)-1] ^= 1
				}
				if err := manager.rgbManager.projectionStore.SavePendingTransferState(updated); err != nil {
					t.Fatal(err)
				}
			}
			releaseEvidence()
			select {
			case err := <-cancelDone:
				if change == "none" && err != nil {
					t.Fatal(err)
				}
				if change != "none" && err == nil {
					t.Fatal("cancellation ignored newer state or transaction identity")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancellation did not finish after evidence became available")
			}
			pending, err := manager.rgbManager.projectionStore.LoadPendingTransfer(transferID)
			if err != nil {
				t.Fatal(err)
			}
			if change == "none" {
				if pending.State.Status != "rejected" || pending.State.RejectReason != rgb11RejectReasonInvoiceExpired {
					t.Fatal("public expired cancel did not persist its terminal state")
				}
			} else {
				for _, point := range before.State.InputOutPoints {
					if lock := manager.utxoLockerL1.GetLockedUtxoList()[point]; lock == nil || lock.ReservationID != before.ReservationID {
						t.Fatal("failed cancellation released input reservation")
					}
				}
			}
		})
	}
}

func TestCancelExpiredRGB11TransferRequiresConfiguredRecovery(t *testing.T) {
	fixture := newExpiredCancelGroup(t, 1)
	if err := fixture.manager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); err != nil {
		t.Fatalf("local-only public cancellation: %v", err)
	}
	assertExpiredTombstone(t, fixture)
	if err := fixture.manager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); err != nil {
		t.Fatalf("idempotent public cancellation: %v", err)
	}
	assertExpiredTombstone(t, fixture)
}
