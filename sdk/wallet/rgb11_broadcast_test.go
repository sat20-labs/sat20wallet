package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	swire "github.com/sat20-labs/satoshinet/wire"
)

type controlledRGB11BroadcastEvidence struct {
	rgb11wallet.BitcoinEvidenceProvider
	mu          sync.Mutex
	txID        string
	err         error
	broadcast   int
	accepted    int
	onBroadcast func()
	onAccepted  func([]byte, string) error
}

func (e *controlledRGB11BroadcastEvidence) Broadcast(raw []byte) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.broadcast++
	if e.err == nil && e.txID != "" && e.onAccepted != nil {
		e.accepted++
		if err := e.onAccepted(raw, e.txID); err != nil {
			return e.txID, err
		}
	}
	if e.onBroadcast != nil {
		e.onBroadcast()
	}
	return e.txID, e.err
}

func (e *controlledRGB11BroadcastEvidence) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.broadcast
}

type failNthFlushDB struct {
	indexer.KVDB
	mu     sync.Mutex
	count  int
	failAt int
	hits   int
}

type failNthFlushBatch struct {
	indexer.WriteBatch
	owner *failNthFlushDB
}

func (db *failNthFlushDB) NewWriteBatch() indexer.WriteBatch {
	return &failNthFlushBatch{WriteBatch: db.KVDB.NewWriteBatch(), owner: db}
}

func (batch *failNthFlushBatch) Flush() error {
	batch.owner.mu.Lock()
	batch.owner.count++
	fail := batch.owner.count == batch.owner.failAt
	if fail {
		batch.owner.hits++
	}
	batch.owner.mu.Unlock()
	if fail {
		return errors.New("injected RGB11 post-broadcast persistence failure")
	}
	return batch.WriteBatch.Flush()
}

func setRGB11BroadcastTestStore(t testing.TB, manager *Manager, db indexer.KVDB) *rgb11wallet.ProjectionStore {
	t.Helper()
	store := rgb11wallet.NewProjectionStore(db, manager.utxoLockerL1)
	if err := store.SetScope(rgb11StorageScope(manager.status.CurrentWallet, manager.status.CurrentAccount)); err != nil {
		t.Fatal(err)
	}
	// Swap only the local DB transport. Each mutation must still publish
	// the private journal and its common reservation in the same batch.
	store.SetReservationPersistence(manager.rgbManager)
	manager.rgbManager.projectionStore = store
	return store
}

type rgb11BroadcastFixture struct {
	manager     *Manager
	evidence    *rgb11AddressEvidence
	transferIDs []string
	witnessTxID string
}

// Exercise production preparation and durable Direct delivery. In contrast
// to the local cancellation fixtures, the PSBT commits the exact official
// input assignments to a real RGB witness and is still unsigned.
func newRGB11DeliveredBroadcastFixture(t *testing.T) *rgb11BroadcastFixture {
	t.Helper()
	// Direct recipient discovery requires an authenticated, advertised
	// capability. The local maintenance fixture deliberately lacks it.
	sender, recipient, asset, evidence, _ := newRGB11GenericSendFixture(t)
	runtime := sender.rgbManager
	runtime.scopeStates.stopReconciliations()
	prepared, err := runtime.prepareRGB11AddressBatch(context.Background(), []RGB11AddressSendRequest{{
		ReceiverAddress: recipient.wallet.GetAddress(), AssetName: asset.AssetName,
		AmountRaw: "10000", FeeRate: 2, MinConfirmations: 1,
	}}, dkvsindexer.RecordVerificationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	transferID := prepared.State.TransferID
	before := assertRGB11UnsignedPending(t, runtime, transferID)
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(before.SignedPSBT), false)
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := readRGB11SpendBindings(packet)
	if err != nil {
		t.Fatalf("broadcast fixture has no exact RGB commitment: %v", err)
	}
	carrying := 0
	for _, binding := range bindings {
		carrying += len(binding.opouts)
	}
	if carrying != 1 {
		t.Fatalf("broadcast fixture commits %d assignments, want one", carrying)
	}
	result, err := runtime.deliverRGBAddress(transferID)
	if err != nil || result == nil || result.Broadcast || result.RecordKey == "" || result.RecordHash == "" {
		t.Fatalf("persist genuine Direct mailbox receipt: result=%+v err=%v", result, err)
	}
	delivered := assertRGB11UnsignedPending(t, runtime, transferID)
	if delivered.State.Status != "delivered" || !rgbDeliveryReady(delivered) ||
		delivered.State.DeliveryRecordKey != result.RecordKey || delivered.State.DeliveryRecordHash != result.RecordHash ||
		!bytes.Equal(delivered.SignedPSBT, before.SignedPSBT) {
		t.Fatal("mailbox did not preserve the exact unsigned preparation")
	}
	evidence.mu.Lock()
	broadcasts := evidence.broadcastCount
	evidence.mu.Unlock()
	if broadcasts != 0 {
		t.Fatal("preparation or delivery unexpectedly broadcast")
	}
	return &rgb11BroadcastFixture{manager: sender, evidence: evidence, transferIDs: []string{transferID}, witnessTxID: prepared.TxID}
}

// Only the observed-witness fixture needs a signed transaction before it
// enters the recovery code. Use the production signer without a backend call.
func newRGB11BroadcastFixture(t *testing.T) *rgb11BroadcastFixture {
	t.Helper()
	fixture := newRGB11DeliveredBroadcastFixture(t)
	runtime := fixture.manager.rgbManager
	pending := assertRGB11UnsignedPending(t, runtime, fixture.transferIDs[0])
	pending.State.Status = rgb11StatusBroadcastAttempted
	if err := runtime.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	unsigned := cloneRGB11BroadcastIntent(pending)
	if err := runtime.signRGB11OrdinaryBatch([]*rgb11wallet.PendingTransfer{pending}); err != nil {
		t.Fatalf("create authentic signed witness without broadcasting: %v", err)
	}
	signed, err := runtime.projectionStore.LoadPendingTransfer(pending.State.TransferID)
	if err != nil || !validRGB11SigningTransition(unsigned, signed) {
		t.Fatalf("fixture did not retain an authentic signed witness: %v", err)
	}
	return fixture
}

func TestRGB11BroadcastUnknownPersistsIrreversibleIntent(t *testing.T) {
	fixture := newRGB11DeliveredBroadcastFixture(t)
	evidence := &controlledRGB11BroadcastEvidence{
		BitcoinEvidenceProvider: fixture.evidence,
		err:                     context.DeadlineExceeded,
	}
	runtime := fixture.manager.rgbManager
	runtime.evidence = evidence
	runtime.scopeStates.stopReconciliations() // keep the real registry; inspect reconciliation eligibility below.
	pending, err := runtime.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}

	txID, err := runtime.broadcastRGB11PendingBatch([]*rgb11wallet.PendingTransfer{pending}, nil)
	if !errors.Is(err, ErrRGB11BroadcastResultUnknown) || txID != fixture.witnessTxID {
		t.Fatalf("unexpected ambiguous broadcast result: txid=%s err=%v", txID, err)
	}
	if evidence.calls() != 1 {
		t.Fatalf("ambiguous-response fixture never reached broadcast: calls=%d", evidence.calls())
	}
	stored, err := runtime.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if stored.State.Status != rgb11StatusBroadcastAttempted ||
		!rgb11TransferKeepsInputsLocked(&stored.State) {
		t.Fatalf("ambiguous broadcast was not retained fail-closed: %+v", stored.State)
	}
	needsReconciliation, err := runtime.hasPendingRGB11ChainReconciliation()
	if err != nil || !needsReconciliation {
		t.Fatalf("broadcast intent was invisible to reconciliation: pending=%v err=%v", needsReconciliation, err)
	}
	if cancelErr := fixture.manager.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); cancelErr == nil {
		t.Fatal("ambiguous broadcast intent remained cancellable")
	}
}

func TestRGB11BroadcastEmptyBackendTxIDRemainsUnknown(t *testing.T) {
	fixture := newRGB11DeliveredBroadcastFixture(t)
	evidence := &controlledRGB11BroadcastEvidence{
		BitcoinEvidenceProvider: fixture.evidence,
		// A successful response without the expected txid is not proof that
		// the backend accepted this signed transaction.
		txID: "",
	}
	runtime := fixture.manager.rgbManager
	runtime.evidence = evidence
	runtime.scopeStates.stopReconciliations()
	pending, err := runtime.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}

	txID, err := runtime.broadcastRGB11PendingBatch([]*rgb11wallet.PendingTransfer{pending}, nil)
	if !errors.Is(err, ErrRGB11BroadcastResultUnknown) || txID != fixture.witnessTxID {
		t.Fatalf("empty backend txid was treated as confirmed: txid=%s err=%v", txID, err)
	}
	if evidence.calls() != 1 {
		t.Fatalf("broadcast calls=%d, want 1", evidence.calls())
	}
	stored, err := runtime.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if stored.State.Status != rgb11StatusBroadcastAttempted ||
		!rgb11TransferKeepsInputsLocked(&stored.State) {
		t.Fatalf("empty-txid response did not retain the unresolved intent and input locks: %+v", stored.State)
	}
	if cancelErr := fixture.manager.rgbManager.CancelExpiredRGB11Transfer(fixture.transferIDs[0]); cancelErr == nil {
		t.Fatal("empty-txid response made the broadcast intent cancellable")
	}
}

func TestRGB11BroadcastPersistenceFailureRecoversFromBitcoinEvidence(t *testing.T) {
	sender, recipient, imported, bitcoinEvidence, rpc := newRGB11GenericSendFixture(t)
	sourceOutpoint := rgb11GenericFixtureSource(t, sender, imported)
	request, err := recipient.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: imported.ContractID,
		AmountRaw: "20000", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := sender.PrepareRGB11Transfer(context.Background(), RGB11SendRequest{
		Invoice: request.Invoice, FeeRate: 2, MinConfirmations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	observed := newRGB11AcceptedEvidence(bitcoinEvidence, rpc)
	evidence := &controlledRGB11BroadcastEvidence{
		BitcoinEvidenceProvider: observed,
		txID:                    prepared.TxID,
		onAccepted: func(raw []byte, txid string) error {
			return acceptRGB11FlowTx(bitcoinEvidence, rpc, raw, txid)
		},
	}
	runtime := sender.rgbManager
	runtime.evidence = evidence
	// Keep the real verified source frontier; stop only this test's workers so
	// the armed post-broadcast flush is not consumed by background activity.
	runtime.scopeStates.stopReconciliations()
	sourceProof, err := runtime.projectionStore.LoadProof(sourceOutpoint, imported.AssetName)
	if err != nil || sourceProof == nil || sourceProof.OutPoint != sourceOutpoint {
		t.Fatalf("prepared original source is not verified: proof_present=%t err=%v", sourceProof != nil, err)
	}
	failingDB := &failNthFlushDB{KVDB: sender.db}
	evidence.onBroadcast = func() {
		failingDB.mu.Lock()
		failingDB.failAt = failingDB.count + 1
		failingDB.mu.Unlock()
	}
	store := setRGB11BroadcastTestStore(t, sender, failingDB)
	pending, err := store.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	// The public OOB entry records the explicitly reviewed recipient summary
	// before reaching this lower broadcast/persistence boundary.
	pending.State.AckStatus = "accepted-out-of-band"
	if err := store.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}

	logRGB11BroadcastState(t, "before-persistence", sender, prepared.State.TransferID, observed)
	txID, err := runtime.broadcastRGB11PendingBatch([]*rgb11wallet.PendingTransfer{pending}, nil)
	logRGB11BroadcastState(t, "after-persistence", sender, prepared.State.TransferID, observed)
	evidence.mu.Lock()
	calls, acceptedCalls := evidence.broadcast, evidence.accepted
	evidence.mu.Unlock()
	failingDB.mu.Lock()
	armed, hit, flushes := failingDB.failAt > 0, failingDB.hits, failingDB.count
	failingDB.mu.Unlock()
	t.Logf("rgb-broadcast-diag controlled_calls=%d accepted_entries=%d fault_armed=%t fault_hits=%d flushes=%d unknown=%t persistence=%t inconsistent=%t",
		calls, acceptedCalls, armed, hit, flushes, errors.Is(err, ErrRGB11BroadcastResultUnknown),
		errors.Is(err, ErrRGB11BroadcastPersistence), errors.Is(err, ErrRGB11Inconsistent))
	if !errors.Is(err, ErrRGB11BroadcastPersistence) || txID != prepared.TxID {
		t.Fatalf("unexpected persistence result: txid=%s err=%v", txID, err)
	}
	if evidence.calls() != 1 {
		t.Fatalf("broadcast calls=%d, want 1", evidence.calls())
	}
	failingDB.mu.Lock()
	failedFlush := failingDB.failAt > 0 && failingDB.count == failingDB.failAt
	failingDB.mu.Unlock()
	if !failedFlush {
		t.Fatal("post-broadcast local persistence fault did not hit its armed flush")
	}

	// Re-open the durable projection view as a restarted process would. The
	// pre-broadcast intent must have survived even though the final state write
	// failed after the backend accepted the transaction.
	stableStore := setRGB11BroadcastTestStore(t, sender, sender.db)
	stored, err := stableStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State.Status != rgb11StatusBroadcastAttempted {
		t.Fatalf("durable intent status=%s, want %s", stored.State.Status, rgb11StatusBroadcastAttempted)
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(stored.SignedTx)); err != nil {
		t.Fatal(err)
	}
	bitcoinEvidence.mu.Lock()
	bitcoinEvidence.rawTx[prepared.TxID] = append([]byte(nil), stored.SignedTx...)
	for _, input := range tx.TxIn {
		outpoint := input.PreviousOutPoint.String()
		bitcoinEvidence.spendingTx[outpoint] = prepared.TxID
		delete(bitcoinEvidence.utxos, outpoint)
		delete(rpc.outputs, outpoint)
	}
	for vout, output := range tx.TxOut {
		outpoint := fmt.Sprintf("%s:%d", prepared.TxID, vout)
		bitcoinEvidence.utxos[outpoint] = &rgb11wallet.BitcoinUTXO{
			OutPoint: outpoint, Value: output.Value, PkScript: append([]byte(nil), output.PkScript...),
		}
		item := indexer.NewTxOutput(output.Value)
		item.OutPointStr, item.OutValue.PkScript = outpoint, append([]byte(nil), output.PkScript...)
		rpc.outputs[outpoint] = item
	}
	bitcoinEvidence.mu.Unlock()
	bitcoinEvidence.setStatus(prepared.TxID, rgb11wallet.BitcoinTxStatus{
		TxID: prepared.TxID, InMempool: true,
	})
	runtime.scopeStates = newRGB11ScopeStateRegistry()
	result, refreshErr := runtime.RefreshRGB11State(context.Background())
	if refreshErr != nil {
		t.Fatalf("reconcile durable broadcast intent: result=%+v err=%v", result, refreshErr)
	}
	recovered, err := stableStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.State.Status != "pending" {
		t.Fatalf("recovered status=%s, want pending", recovered.State.Status)
	}
}

func TestRGB11AddressBroadcastUsesDurableIntent(t *testing.T) {
	fixture := newRGB11DeliveredBroadcastFixture(t)
	evidence := &controlledRGB11BroadcastEvidence{
		BitcoinEvidenceProvider: fixture.evidence,
		err:                     context.DeadlineExceeded,
	}
	runtime := fixture.manager.rgbManager
	runtime.evidence = evidence
	runtime.scopeStates.stopReconciliations()
	pending := assertRGB11UnsignedPending(t, runtime, fixture.transferIDs[0])
	txID, err := runtime.BroadcastRGB11AddressTransfer(fixture.transferIDs[0])
	if !errors.Is(err, ErrRGB11BroadcastResultUnknown) || txID != fixture.witnessTxID {
		t.Fatalf("address broadcast did not preserve ambiguous txid: txid=%s err=%v", txID, err)
	}
	stored, err := runtime.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if stored.State.Status != rgb11StatusBroadcastAttempted || !validRGB11SigningTransition(pending, stored) || evidence.calls() != 1 {
		t.Fatalf("address broadcast did not send exactly one signed, durable intent: status=%s calls=%d", stored.State.Status, evidence.calls())
	}
}

func TestRGB11BroadcastResultPreservesNewerLocalState(t *testing.T) {
	for _, progress := range []bool{false, true} {
		name := "unchanged-control"
		if progress {
			name = "newer-settled-state"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newRGB11DeliveredBroadcastFixture(t)
			manager := fixture.manager.rgbManager
			evidence := &controlledRGB11BroadcastEvidence{BitcoinEvidenceProvider: fixture.evidence, txID: fixture.witnessTxID}
			manager.evidence = evidence
			manager.scopeStates.stopReconciliations()
			pending, err := manager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			var progressErr error
			if progress {
				evidence.onBroadcast = func() {
					current, err := manager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
					if err != nil {
						progressErr = err
						return
					}
					current.State.Status = "settled"
					progressErr = manager.projectionStore.SavePendingTransferState(current)
				}
			}
			txid, broadcastErr := manager.broadcastRGB11PendingBatch([]*rgb11wallet.PendingTransfer{pending}, nil)
			if progressErr != nil {
				t.Fatalf("setup concurrent local commit: %v", progressErr)
			}
			if evidence.calls() != 1 || txid != fixture.witnessTxID {
				t.Fatalf("broadcast calls=%d txid=%s err=%v", evidence.calls(), txid, broadcastErr)
			}
			stored, err := manager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			if progress {
				if stored.State.Status != "settled" {
					t.Errorf("late broadcast response overwrote newer state: %s", stored.State.Status)
				}
			} else if broadcastErr != nil || stored.State.Status != "broadcast" {
				t.Errorf("unchanged intent not advanced: status=%s err=%v", stored.State.Status, broadcastErr)
			}
		})
	}
}

// Preserve the real atomic backend while retaining this fixture's fault hook.
func (db *failNthFlushDB) NewAtomicWriteBatch() indexer.WriteBatch {
	return &failNthFlushBatch{WriteBatch: db.KVDB.(indexer.AtomicWriteBatchDB).NewAtomicWriteBatch(), owner: db}
}

func TestRGB11StartupPreservesRewoundCarrierAgainstOldSettlement(t *testing.T) {
	// This test replays local startup history only; it never signs or broadcasts.
	fixture := newExpiredCancelFixture(t, 1)
	manager := fixture.manager
	manager.rgbManager.scopeStates.stopReconciliations()
	pending, err := manager.rgbManager.projectionStore.LoadPendingTransfer(fixture.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	pending.State.Status = "settled"
	if err := manager.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	if err := manager.utxoLockerL1.ConsumeReservation([]string{fixture.input}, pending.ReservationID); err != nil {
		t.Fatal(err)
	}
	batch, err := NewAtomicWriteBatch(manager.db)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Close()
	if err := manager.utxoLockerL1.stageRGB11CarrierSpend(batch, fixture.input, 210); err != nil {
		t.Fatal(err)
	}
	if err := batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := manager.utxoLockerL1.rewindRGB11CarrierSpends(209); err != nil {
		t.Fatal(err)
	}
	if err := manager.restoreLocalRGB11CarrierLocks(manager.localRGB11Accounts()); err != nil {
		t.Fatalf("startup rejected an input already protected by a rewind: %v", err)
	}
	row := manager.utxoLockerL1.GetLockedUtxoList()[fixture.input]
	if !isRGB11CarrierLock(row) || row.ReservationID != "" {
		t.Fatalf("old settlement consumed or reassigned restored protection: %+v", row)
	}
}

type rgb11PairedBroadcastRPC struct {
	IndexerRPCClient
	t          *testing.T
	bitcoin    string
	acceptedL2 string
	l2ID       string
	l2Attempts int
}

// At the second attempt the L2 backend accepts the exact descend but loses the reply.
func (r *rgb11PairedBroadcastRPC) BroadCastTx_SatsNet(tx *swire.MsgTx) (string, error) {
	r.l2Attempts++
	if tx.TxID() != r.l2ID {
		r.t.Fatal("retry dispatched a different L2 transaction")
	}
	if r.l2Attempts == 2 {
		var err error
		r.acceptedL2, err = EncodeMsgTx_SatsNet(tx)
		if err != nil {
			r.t.Fatal(err)
		}
	}
	return "", context.DeadlineExceeded
}

func (r *rgb11PairedBroadcastRPC) GetRawTx(txid string) (string, error) {
	if txid != r.l2ID {
		r.t.Fatal("unexpected transaction query")
	}
	return r.acceptedL2, nil
}

func (r *rgb11PairedBroadcastRPC) TestRawTx_Bitcoin(raw []string) error {
	if len(raw) != 1 || raw[0] != r.bitcoin {
		r.t.Fatal("acceptance check used a different Bitcoin witness")
	}
	return nil
}

func TestRGB11PairedBroadcastRetriesExactL2BeforeBitcoin(t *testing.T) {
	f := newRGB11BroadcastFixture(t)
	runtime := f.manager.rgbManager
	pending, err := runtime.projectionStore.LoadPendingTransfer(f.transferIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	const contract = "paired-retry"
	dependencies, err := rgbSignToWire(rgb11SigningDependency{PairedDescend: true})
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := json.Marshal(wwire.RemoteSignMoreData_Contract{ContractURL: contract, AssetDependencies: dependencies})
	if err != nil {
		t.Fatal(err)
	}
	pending.ChannelSend = &rgb11wallet.ChannelSendData{Reason: "contract", MoreData: envelope, Signed: true}
	if err := runtime.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	btc, err := decodeRGB11BroadcastTx(pending.SignedTx)
	if err != nil {
		t.Fatal(err)
	}
	l2 := swire.NewMsgTx(2)
	l2.AddTxIn(swire.NewTxIn(&swire.OutPoint{Index: 5}, nil, nil))
	commitment, err := sindexer.NullDataScript(sindexer.CONTENT_TYPE_DESCENDING, []byte(btc.TxID()))
	if err != nil {
		t.Fatal(err)
	}
	l2.AddTxOut(swire.NewTxOut(0, nil, commitment))
	msg := &swire.DirectMessage{SenderAccount: pending.State.SenderAccountID, RecipientAccount: pending.State.ReceiverAccountID,
		MessageID: strings.Repeat("01", 16), SenderMsgID: 1, Ciphertext: []byte("test envelope archived with the paired withdrawal")}
	digest, err := swire.DirectMessageSigningHash(msg)
	if err != nil {
		t.Fatal(err)
	}
	msg.SenderSignature, err = runtime.scopeAccount().Wallet.(*InternalWallet).SignSchnorrMessage(digest[:])
	if err != nil {
		t.Fatal(err)
	}
	mail, err := swire.SerializeDirectMessage(msg, true)
	if err != nil {
		t.Fatal(err)
	}
	proof := &RGB11SigningProof{Consignment: pending.LocalConsignment, RecipientMail: [][]byte{mail}}
	proof.RecipientMailSignature, err = signRGB11WithdrawalMail(runtime.scopeAccount().Wallet, contract, btc.TxID(), proof.RecipientMail)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.manager.RecordRGB11ContractBroadcast(contract, []*wire.MsgTx{btc}, []*swire.MsgTx{l2}, proof, runtime.scopeAccount().Wallet.GetPaymentPubKey()); err != nil {
		t.Fatal(err)
	}
	rpc := &rgb11PairedBroadcastRPC{t: t, bitcoin: hex.EncodeToString(pending.SignedTx), l2ID: l2.TxID()}
	manager := NewIndexerRPCClientMgr()
	manager.Set(rpc)
	f.manager.l1IndexerClient, f.manager.l2IndexerClient = manager, manager
	evidence := &controlledRGB11BroadcastEvidence{BitcoinEvidenceProvider: f.evidence, txID: btc.TxID(), onAccepted: func(raw []byte, id string) error {
		if !bytes.Equal(raw, pending.SignedTx) || id != btc.TxID() || rpc.acceptedL2 == "" {
			return errors.New("Bitcoin witness broadcast before the fixed L2 was known")
		}
		return nil
	}}
	runtime.evidence = evidence
	for attempt := 1; attempt <= 2; attempt++ {
		id, err := runtime.BroadcastRGB11AddressTransfer(pending.State.TransferID)
		if id != btc.TxID() || !errors.Is(err, ErrRGB11BroadcastResultUnknown) ||
			!errors.Is(err, context.DeadlineExceeded) || evidence.calls() != 0 || rpc.l2Attempts != attempt {
			t.Fatalf("L2 attempt %d proceeded to BTC or changed the plan: id=%s err=%v btc=%d l2=%d",
				attempt, id, err, evidence.calls(), rpc.l2Attempts)
		}
	}
	// A damaged dependency cannot downgrade the durable pair to plain BTC.
	pending.ChannelSend.MoreData = []byte("{}")
	if err := runtime.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.BroadcastRGB11AddressTransfer(pending.State.TransferID); !errors.Is(err, ErrRGB11Inconsistent) ||
		rpc.l2Attempts != 2 || evidence.calls() != 0 {
		t.Fatalf("corrupt paired journal escaped to a broadcaster: %v", err)
	}
	pending.ChannelSend.MoreData = envelope
	if err := runtime.projectionStore.SavePendingTransferState(pending); err != nil {
		t.Fatal(err)
	}
	// A deployed Core has no second wallet cursor. Its real paired-send
	// retry must nevertheless stop on the branch recorded by Core.
	originalCfg := f.manager.cfg
	coreCfg := sdkcommon.Config{Chain: "testnet"}
	if originalCfg != nil {
		coreCfg = *originalCfg
	}
	coreCfg.Mode = BOOTSTRAP_NODE
	f.manager.cfg = &coreCfg
	t.Cleanup(func() { f.manager.cfg = originalCfg })
	anchor := l1CarrierFixturePoint(99, "paired ancestor")
	old := l1CarrierFixturePoint(100, "paired old branch")
	next := l1CarrierFixturePoint(100, "paired replacement")
	for _, point := range []l1CarrierPoint{anchor, old} {
		if err := f.manager.SaveBlockMonitorProgress(true, int(point.Height), point.Hash, 7); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.manager.BeginL1BranchRecovery(int(old.Height), old.Hash, next.Hash); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.BroadcastRGB11AddressTransfer(pending.State.TransferID); !errors.Is(err, errL1BranchRecoveryInProgress) ||
		rpc.l2Attempts != 2 || evidence.calls() != 0 {
		t.Fatalf("core fork did not defer the exact unobserved Bitcoin replay: %v", err)
	}
	if err := f.manager.SaveL1BranchRollback(int(anchor.Height), anchor.Hash, 7); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.SaveBlockMonitorProgress(true, int(next.Height), next.Hash, 7); err != nil {
		t.Fatal(err)
	}
	fork, tip := f.manager.coreL1BranchState()
	if err := f.manager.acknowledgeCoreL1Branch(fork, tip); err != nil {
		t.Fatal(err)
	}
	id, err := runtime.BroadcastRGB11AddressTransfer(pending.State.TransferID)
	if id != btc.TxID() || err != nil || evidence.calls() != 1 || rpc.l2Attempts != 2 {
		t.Fatalf("exact observed L2 did not resume one BTC submission: id=%s err=%v btc=%d l2=%d",
			id, err, evidence.calls(), rpc.l2Attempts)
	}
}

func TestRGB11RuntimeDisputedReservationNeverDispatches(t *testing.T) {
	fixture := newRGB11BroadcastFixture(t)
	runtime := fixture.manager.rgbManager
	id := fixture.transferIDs[0]
	pending, err := runtime.projectionStore.LoadPendingTransfer(id)
	if err != nil || pending.State.Status != rgb11StatusBroadcastAttempted || !rgb11PendingHasWitness(pending) {
		t.Fatalf("fixture needs a durable attempted signed witness: %v", err)
	}
	tweak := *pending
	tweak.State.Status = "rejected"
	current, err := runtime.projectionStore.ReadLocalRecords()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := rgb11wallet.UpsertLocalPending(current, &tweak)
	if err != nil {
		t.Fatal(err)
	}
	scope, key := runtime.rgb11ScopeKey(), "pending-"+id
	var private []byte
	for _, row := range candidate {
		if row.Key == key {
			private = row.Value
			break
		}
	}
	privateKey := []byte("rgb11-" + scope + "-" + key)
	if len(private) == 0 {
		t.Fatal("fixture did not construct the contradictory private pending record")
	}
	if err := runtime.Manager.db.Write(privateKey, private); err != nil {
		t.Fatal(err)
	}
	if conflicts := runtime.rgb11ScopeState().ReservationConflicts; len(conflicts) != 0 {
		t.Fatal("fixture must discover the conflict in the actual fresh dispatch, not through cold RAM")
	}
	commonKey := []byte(GetResvKey(RESV_TYPE_RGB11, rgb11TransferResvID(scope, "send:"+id)))
	common, err := runtime.Manager.db.Read(commonKey)
	if err != nil {
		t.Fatal(err)
	}
	locks := runtime.Manager.utxoLockerL1.GetLockedUtxoList()
	probe := &controlledRGB11BroadcastEvidence{BitcoinEvidenceProvider: fixture.evidence, txID: fixture.witnessTxID}
	runtime.evidence = probe
	if _, visible := runtime.expectedRGB11TransactionStatus(pending); visible {
		t.Fatal("fixture must attempt the actual backend, not merely recover an observed witness")
	}
	if txid, err := runtime.broadcastRGB11PendingBatch([]*rgb11wallet.PendingTransfer{pending}, nil); txid != fixture.witnessTxID ||
		!errors.Is(err, ErrRGB11ConflictNeedsReview) || probe.calls() != 0 {
		t.Fatalf("a contradictory durable reservation reached dispatch: txid=%s err=%v backend=%d", txid, err, probe.calls())
	}
	candidate, err = runtime.projectionStore.ReadLocalRecords()
	if err != nil {
		t.Fatal(err)
	}
	gotCommon, err := runtime.Manager.db.Read(commonKey)
	if err != nil || !bytes.Equal(common, gotCommon) {
		t.Fatalf("dispatch changed the common witness: %v", err)
	}
	gotPrivate, err := runtime.Manager.db.Read(privateKey)
	if err != nil || !bytes.Equal(private, gotPrivate) ||
		!reflect.DeepEqual(locks, runtime.Manager.utxoLockerL1.GetLockedUtxoList()) {
		t.Fatalf("dispatch changed the private witness or its exact locks: %v (%d rows)", err, len(candidate))
	}
}
