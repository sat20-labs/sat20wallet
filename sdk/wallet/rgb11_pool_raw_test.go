package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	corewallet "github.com/sat20-labs/rgb11/wallet"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgb11RawFixture struct {
	manager          *Manager
	evidence         *rgb11AddressEvidence
	asset            *RGB11ImportResult
	pending          *rgb11wallet.PendingTransfer
	walletID, source string
	donor            *Manager
	rpc              *rgb11FlowIndexer
	setupBroadcasts  int
}

func newRGB11RawFixture(t *testing.T, prepareSend bool) *rgb11RawFixture {
	t.Helper()
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	sender, receiver, asset, evidence, rpc := newRGB11ValidContractSpendFixture(t)
	// This unit fixture owns its verification lifecycle. The three actual
	// contract regressions keep their ordinary production monitors running.
	sender.rgbManager.scopeStates.stopReconciliations()
	receiver.rgbManager.scopeStates.stopReconciliations()
	if _, ok := sender.db.(indexer.AtomicWriteBatchDB); !ok {
		t.Fatal("fixture lacks a real atomic wallet backend")
	}
	if !prepareSend {
		// Strict-export fault controls need a real carrier whose quarantine can
		// commit. Prepared-owner conflicts are a separate observed failure.
		walletID, err := sender.rgbManager.RGB11WalletID()
		if err != nil {
			t.Fatal(err)
		}
		return &rgb11RawFixture{manager: sender, evidence: evidence, asset: asset,
			walletID: walletID, source: rgb11GenericFixtureSource(t, sender, asset)}
	}
	request, err := receiver.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: asset.ContractID,
		AmountRaw: "10000", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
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
	pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.State.Status != "prepared" || len(pending.RecipientConsignment) == 0 ||
		len(pending.LocalConsignment) == 0 || len(pending.SignedTx) == 0 || len(pending.SignedPSBT) == 0 {
		t.Fatal("public preparation did not persist complete resumable pending material")
	}
	for hash, body := range map[string][]byte{
		pending.RecipientObjectHash: pending.RecipientConsignment,
		pending.LocalObjectHash:     pending.LocalConsignment,
	} {
		stored, err := sender.rgbManager.projectionStore.LoadObject(hash)
		if err != nil || !bytes.Equal(stored, body) {
			t.Fatal("pending material does not match its real immutable object")
		}
	}
	walletID, err := sender.rgbManager.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	return &rgb11RawFixture{manager: sender, evidence: evidence, asset: asset,
		pending: pending, walletID: walletID, donor: receiver, rpc: rpc,
		source: rgb11GenericFixtureSource(t, sender, asset)}
}

func (f *rgb11RawFixture) local(t *testing.T) *RGB11WalletSnapshot {
	t.Helper()
	runtime := f.manager.rgbManager
	release := runtime.beginRGB11ReservationRead()
	defer release()
	snapshot, err := runtime.readRGB11LocalLocked(f.walletID)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func (f *rgb11RawFixture) strict(t *testing.T) *RGB11WalletSnapshot {
	t.Helper()
	snapshot, encoded, err := f.manager.rgbManager.readRGB11StrictSnapshot(f.walletID, true)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot == nil || encoded != nil {
		t.Fatal("strict raw read must return the local baseline, not a backup body")
	}
	return snapshot
}

// Include the account profile/generation when checking that a read stays read-only.
func rgb11RawAllRows(t *testing.T, manager *Manager) map[string][]byte {
	t.Helper()
	rows := make(map[string][]byte)
	if err := manager.db.BatchRead([]byte{}, false, func(key, value []byte) error {
		rows[string(key)] = append([]byte(nil), value...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

func (f *rgb11RawFixture) immutable(t *testing.T) {
	t.Helper()
	if f.pending != nil {
		stored, err := f.manager.rgbManager.projectionStore.LoadPendingTransfer(f.pending.State.TransferID)
		if err != nil || !reflect.DeepEqual(stored, f.pending) {
			t.Fatal("candidate changed pending amount, lifecycle, fixed tx/PSBT or consignment material")
		}
	}
	f.evidence.mu.Lock()
	broadcasts := f.evidence.broadcastCount
	f.evidence.mu.Unlock()
	if broadcasts != f.setupBroadcasts {
		t.Fatal("snapshot/CAS regression broadcast a transaction")
	}
}

// Set up two ordinary independently keyed incoming requests. Use the same
// real signed batch for both, without broadcasting the owner's prepared send.
func (f *rgb11RawFixture) prepareCASIncoming(t *testing.T) ([2]*corewallet.ReceiveRequest, []byte, string, *indexer.AssetName) {
	t.Helper()
	ctx := context.Background()
	script, err := AddrToPkScript(f.donor.wallet.GetAddress(), GetChainParam())
	if err != nil {
		t.Fatal(err)
	}
	donorRPC := &rgb11FlowIndexer{outputs: f.rpc.outputs}
	f.donor.l1IndexerClient.SetMaster(donorRPC)
	if f.donor.l1IndexerClient.getActiveIndexer() != donorRPC {
		t.Fatal("the test donor must see its own funding through its ordinary indexer")
	}
	f.donor.utxoLockerL1.rpcClient = donorRPC
	addFunding := func(marker byte) {
		point := seedRGB11FlowEvidenceUTXO(t, f.evidence.rgb11FlowEvidence, script, 100_000, marker)
		output := indexer.NewTxOutput(100_000)
		output.UtxoId = indexer.ToUtxoId(1, int(marker), 0)
		output.OutPointStr, output.OutValue.PkScript = point, bytes.Clone(script)
		donorRPC.outputs[point] = output
		donorRPC.plain = append(donorRPC.plain, &indexerwire.TxOutputInfo{OutPoint: point, Value: 100_000, PkScript: bytes.Clone(script)})
	}
	addFunding(116)
	asset, err := f.donor.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "CASIN", Name: "Independent CAS receive fixture", Amounts: []uint64{50000},
	})
	if err != nil || asset == nil {
		t.Fatalf("issue fixture donor asset: %v", err)
	}
	addFunding(117)
	var requests [2]*corewallet.ReceiveRequest
	var invoices []string
	for i := range requests {
		req, err := f.manager.CreateRGB11Invoice(RGB11InvoiceRequest{
			Mode: "witness", TransportMode: "out-of-band", ContractID: asset.ContractID,
			AmountRaw: fmt.Sprint(1000 + i), Expiry: time.Now().Add(time.Hour).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		requests[i] = req
		invoices = append(invoices, req.Invoice)
	}
	if requests[0].RequestID == requests[1].RequestID || bytes.Equal(requests[0].WitnessScript, requests[1].WitnessScript) {
		t.Fatal("incoming requests need separate witness outputs")
	}
	prepared, err := f.donor.PrepareRGB11Transfer(ctx, RGB11SendRequest{
		Invoices: invoices, FeeRate: 2, MinConfirmations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	txid, err := f.donor.BroadcastRGB11OutOfBand(prepared.State.BatchTransferIDs)
	if err != nil || txid != prepared.TxID {
		t.Fatalf("donor batch did not broadcast its genuine witness: %v", err)
	}
	f.evidence.mu.Lock()
	signed := bytes.Clone(f.evidence.broadcasted)
	f.setupBroadcasts = f.evidence.broadcastCount
	f.evidence.mu.Unlock()
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(signed)); err != nil || !tx.HasWitness() ||
		tx.TxID() != txid || f.setupBroadcasts != 1 {
		t.Fatalf("expected one real signed donor batch and no other broadcasts: %v", err)
	}
	if err := acceptRGB11FlowTx(f.evidence, donorRPC, signed, txid); err != nil {
		t.Fatal(err)
	}
	tip, err := f.evidence.GetTip()
	if err != nil || tip == nil || tip.Height < 1 || tip.BlockHash == "" {
		t.Fatalf("missing fixture's canonical tip: %v", err)
	}
	f.evidence.mu.Lock()
	for vout := range tx.TxOut {
		point := fmt.Sprintf("%s:%d", txid, vout)
		if utxo := f.evidence.utxos[point]; utxo != nil {
			utxo.Confirmations = 1
			donorRPC.outputs[point].UtxoId = indexer.ToUtxoId(int(tip.Height), 118, vout)
		}
	}
	f.evidence.mu.Unlock()
	f.evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{TxID: txid, Confirmed: true,
		Confirmations: 1, BlockHeight: tip.Height, BlockHash: tip.BlockHash})
	return requests, []byte(prepared.RecipientConsignment), txid, &asset.AssetName
}

// Pause only the first read of this actual carrier. Other local operations
// keep using the same genuine evidence provider and may finish before release.
type rgb11RawReadGate struct {
	rgb11wallet.BitcoinEvidenceProvider
	point            string
	ctx              context.Context
	chosen           atomic.Bool
	entered, release chan struct{}
}

func (g *rgb11RawReadGate) GetOutspend(point string) (*rgb11wallet.BitcoinOutspend, error) {
	if point == g.point && g.chosen.CompareAndSwap(false, true) {
		close(g.entered)
		select {
		case <-g.release:
		case <-g.ctx.Done():
			return nil, g.ctx.Err()
		}
	}
	return g.BitcoinEvidenceProvider.GetOutspend(point)
}

func TestRGB11PoolRawCAS(t *testing.T) {
	for _, mode := range []string{"quiet", "newer_receive", "strict_read", "proof_fault"} {
		t.Run(mode, func(t *testing.T) {
			f := newRGB11RawFixture(t, mode != "proof_fault")
			runtime := f.manager.rgbManager
			var incoming [2]*corewallet.ReceiveRequest
			var incomingRaw []byte
			var incomingTx string
			var incomingAsset *indexer.AssetName
			if mode == "newer_receive" {
				incoming, incomingRaw, incomingTx, incomingAsset = f.prepareCASIncoming(t)
			}
			current := f.strict(t)
			if !reflect.DeepEqual(current, f.local(t)) {
				t.Fatal("strict raw baseline differs from the real local records")
			}
			switch mode {
			case "quiet":
				locks := f.manager.utxoLockerL1.GetLockedUtxoList()
				rows := rgb11RawAllRows(t, f.manager)
				encoded := exportRGB11RecoveryForTest(t, f.manager)
				backup := decodeRGB11RecoveryForTest(t, encoded)
				pending, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(backup.ProjectionRecords)
				if err != nil || len(pending) != 1 || len(pending[0].RecipientConsignment) != 0 ||
					len(pending[0].LocalConsignment) != 0 || pending[0].RecipientObjectHash != f.pending.RecipientObjectHash ||
					pending[0].LocalObjectHash != f.pending.LocalObjectHash {
					t.Fatal("backup did not retain its original reference-only representation")
				}
				if !rgb11SnapshotChanged(backup, current) {
					t.Fatal("fixture did not expose the original encoding mismatch")
				}
				reread := f.strict(t)
				if !reflect.DeepEqual(reread, current) || !reflect.DeepEqual(rows,
					rgb11RawAllRows(t, f.manager)) {
					t.Fatal("strict raw read changed persisted RGB records")
				}
				// A backup-shaped baseline must remain rejected by the raw CAS.
				// The fix supplies the right baseline; it does not weaken CAS.
				if _, err = runtime.applyRGB11CandidateSnapshot(context.Background(), backup, backup); !errors.Is(err, errRGB11StaleLocal) || !strings.Contains(err.Error(), "publish RGB11 candidate projection") {
					t.Fatalf("normalized baseline bypassed raw comparison: %v", err)
				}
				for attempt := 0; attempt < 2; attempt++ {
					fresh := f.strict(t)
					if _, err := runtime.applyRGB11CandidateSnapshot(context.Background(), fresh, fresh); err != nil {
						t.Fatalf("unchanged real pending failed atomic publication: attempt=%d err=%v", attempt, err)
					}
					if !reflect.DeepEqual(current, f.local(t)) || !reflect.DeepEqual(locks,
						f.manager.utxoLockerL1.GetLockedUtxoList()) {
						t.Fatal("quiet publication changed an existing record, amount or carrier owner")
					}
				}
			case "newer_receive":
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				oldBalance, err := f.manager.GetRGB11AssetBalance(&f.asset.AssetName)
				if err != nil || oldBalance == nil {
					t.Fatalf("cannot read original pending-send asset balance: %v", err)
				}
				oldAmount := oldBalance.Value.Uint64()
				candidate, receipt, first, err := runtime.buildRGB11AcceptedConsignmentCandidate(ctx, current,
					incoming[0].RequestID, incomingRaw, incomingTx, nil)
				if err != nil || receipt == nil || first == nil || len(first.OutputOutPoints) != 1 ||
					first.ReceiveRequestID != incoming[0].RequestID || first.WitnessTxID != incomingTx ||
					first.Asset.Amount.Value.Uint64() != 1000 || !rgb11SnapshotChanged(current, candidate) {
					t.Fatalf("normal receive A did not create a replacement candidate: %v", err)
				}
				gate := &rgb11RawReadGate{BitcoinEvidenceProvider: f.evidence,
					point: first.OutputOutPoints[0], ctx: ctx, entered: make(chan struct{}), release: make(chan struct{})}
				runtime.evidence = gate
				defer func() { runtime.evidence = f.evidence }()
				var once sync.Once
				release := func() { once.Do(func() { close(gate.release) }) }
				done := make(chan error, 1)
				joined := false
				go func() {
					_, err := runtime.applyRGB11CandidateSnapshot(ctx, current, candidate)
					done <- err
				}()
				defer func() {
					release()
					cancel()
					if !joined {
						select {
						case <-done:
						case <-time.After(3 * time.Second):
							t.Error("old candidate did not exit after gate release/cancel")
						}
					}
				}()
				select {
				case <-gate.entered:
				case err := <-done:
					joined = true
					t.Fatalf("old candidate missed exact carrier read: %v", err)
				case <-ctx.Done():
					t.Fatal("old candidate did not reach its carrier evidence read")
				}
				type receiveResult struct {
					id  string
					err error
				}
				received := make(chan receiveResult, 1)
				receiveJoined := false
				go func() {
					request, err := f.manager.CreateRGB11Invoice(RGB11InvoiceRequest{
						Mode: "witness", TransportMode: "out-of-band", ContractID: f.asset.ContractID,
						AmountRaw: "1", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
					})
					result := receiveResult{err: err}
					if request != nil {
						result.id = request.RequestID
					}
					if err == nil {
						accepted, acceptErr := f.manager.AcceptRGB11Consignment(ctx, incoming[1].RequestID, incomingRaw)
						result.err = acceptErr
						if acceptErr == nil && (accepted == nil || accepted.TransferID != receipt.TransferID) {
							result.err = errors.New("receive B did not accept its own output of the original batch")
						}
					}
					received <- result
				}()
				defer func() {
					release()
					if !receiveJoined {
						select {
						case <-received:
						case <-time.After(3 * time.Second):
							t.Error("new receive did not exit after gate release")
						}
					}
				}()
				var added receiveResult
				select {
				case added = <-received:
					receiveJoined = true
				case <-ctx.Done():
					t.Fatal("public receive waited for another candidate's remote evidence")
				}
				if added.err != nil || added.id == "" {
					t.Fatalf("public receive failed: %v", added.err)
				}
				select {
				case <-gate.release:
					t.Fatal("receive completed only after evidence release")
				default:
				}
				next := f.local(t)
				if !rgb11SnapshotChanged(current, next) {
					t.Fatal("public receive did not change the persisted baseline")
				}
				id := rgb11TransferResvID(runtime.rgb11ScopeKey(), "receive:"+added.id)
				if f.manager.GetResv(id) == nil {
					t.Fatal("new receive missing from owner RAM")
				}
				if _, err := LoadReservation(f.manager.db, nil, RESV_TYPE_RGB11, id); err != nil {
					t.Fatal("new receive missing from durable reservations")
				}
				second, err := runtime.engine.LoadReceive(incoming[1].RequestID)
				if err != nil || second == nil || second.Status != corewallet.ReceiveAccepted ||
					second.TransferID == "" || second.TransferID == first.TransferID {
					t.Fatalf("receive B never committed while A was awaiting evidence: %v", err)
				}
				liveB, err := rgb11TransferFromSnapshot(next.ProjectionRecords, second.TransferID)
				if err != nil || liveB.WitnessTxID != incomingTx ||
					liveB.Asset.Amount.Value.Uint64() != 1001 || len(liveB.OutputOutPoints) != 1 ||
					liveB.OutputOutPoints[0] == first.OutputOutPoints[0] {
					t.Fatalf("receive B did not persist its distinct expected amount and output: %v", err)
				}
				locks := f.manager.utxoLockerL1.GetLockedUtxoList()
				if locks[liveB.OutputOutPoints[0]] == nil {
					t.Fatal("receive B carrier not protected before stale CAS")
				}
				release()
				select {
				case err := <-done:
					joined = true
					if !errors.Is(err, errRGB11StaleLocal) || !strings.Contains(err.Error(), "publish RGB11 candidate projection") {
						t.Fatalf("new receive did not invalidate old candidate: %v", err)
					}
				case <-ctx.Done():
					t.Fatal("old candidate did not finish after evidence release")
				}
				if !reflect.DeepEqual(next, f.local(t)) || !reflect.DeepEqual(locks,
					f.manager.utxoLockerL1.GetLockedUtxoList()) {
					t.Fatal("rejected old candidate overwrote a new receive, record or carrier owner")
				}
				if _, err := runtime.engine.LoadReceive(added.id); err != nil {
					t.Fatal(err)
				}
				oldA, err := runtime.engine.LoadReceive(incoming[0].RequestID)
				if err != nil || oldA == nil || oldA.Status == corewallet.ReceiveAccepted || oldA.TransferID != "" {
					t.Fatalf("stale receive A was partly committed: %v", err)
				}
				originalBalance, err := f.manager.GetRGB11AssetBalance(&f.asset.AssetName)
				if err != nil || originalBalance == nil || originalBalance.Value.Uint64() != oldAmount {
					t.Fatalf("stale CAS changed the independent existing asset balance: %v", err)
				}
				receivedBalance, err := f.manager.GetRGB11AssetBalance(incomingAsset)
				if err != nil || receivedBalance == nil || receivedBalance.Value.Uint64() != 1001 {
					t.Fatalf("stale CAS changed receive B's expected balance: %v", err)
				}
				fresh := f.strict(t)
				if _, err := runtime.applyRGB11CandidateSnapshot(ctx, fresh, fresh); err != nil {
					t.Fatalf("fresh rebuilt baseline did not publish: %v", err)
				}
				if !reflect.DeepEqual(next, f.local(t)) {
					t.Fatal("fresh publication discarded local receive data")
				}
			case "strict_read":
				sentinel := errors.New("strict snapshot read unavailable")
				fault := &rgb11SnapshotReadFailureDB{KVDB: f.manager.db, armed: true,
					prefix: []byte("rgb11-" + runtime.rgb11ScopeKey() + "-"), failure: sentinel}
				original := runtime.projectionStore
				runtime.projectionStore = rgb11wallet.NewProjectionStore(fault, f.manager.utxoLockerL1)
				defer func() { runtime.projectionStore = original }()
				if err := runtime.projectionStore.SetScope(runtime.rgb11ScopeKey()); err != nil {
					t.Fatal(err)
				}
				for _, rawLocal := range []bool{false, true} {
					snapshot, _, err := runtime.readRGB11StrictSnapshot(f.walletID, rawLocal)
					if snapshot != nil || !errors.Is(err, sentinel) {
						t.Fatalf("raw=%t bypassed strict read failure: %v", rawLocal, err)
					}
				}
				if fault.hits == 0 {
					t.Fatal("strict snapshot read failure was not exercised")
				}
				runtime.projectionStore = original
				if !reflect.DeepEqual(current, f.local(t)) {
					t.Fatal("strict read failure changed durable records")
				}
			case "proof_fault":
				carrierLock := f.manager.utxoLockerL1.GetLockedUtxoList()[f.source]
				if f.pending != nil || carrierLock == nil || carrierLock.ReservationID != "" || carrierLock.Reason != sdkcommon.UtxoLockRGB {
					t.Fatal("proof-fault control needs its real RGB carrier without a pending owner")
				}
				ctx := context.Background()
				proof, err := runtime.projectionStore.LoadProof(f.source, f.asset.AssetName)
				if err != nil || !rgb11wallet.ProofCurrent(proof) || proof.Confirmations < 1 {
					t.Fatalf("proof-fault control needs a confirmed proof before observation: %v", err)
				}
				observed, err := f.evidence.GetUTXO(f.source)
				if err != nil || observed == nil || observed.Confirmations < 1 {
					t.Fatalf("read the original carrier observation: %v", err)
				}
				// Reobserve the same output at insufficient depth through the normal local check.
				observed.Confirmations = 0
				status, err := runtime.applyRGB11ColdRows(ctx, []string{f.source},
					rgb11CarrierObservation{f.source: observed}, nil)
				if err != nil || status != "" {
					t.Fatalf("local carrier observation did not complete: status=%q err=%v", status, err)
				}
				wantProof := *proof
				wantProof.Status, wantProof.Confirmations = "valid", 0
				pendingProof, err := runtime.projectionStore.LoadProof(f.source, f.asset.AssetName)
				if err != nil || !reflect.DeepEqual(&wantProof, pendingProof) {
					t.Fatalf("observation did not preserve the proof while lowering its depth: %v", err)
				}
				wantLock := cloneLockedUtxo(carrierLock)
				wantLock.Reason = sdkcommon.UtxoLockRGBPending
				if lock := f.manager.utxoLockerL1.GetLockedUtxoList()[f.source]; !reflect.DeepEqual(wantLock, lock) {
					t.Fatal("observation did not preserve the original carrier lock in its pending phase")
				}
				if len(runtime.rgb11ScopeState().ProofFaults) != 0 {
					t.Fatal("the local observation unexpectedly recorded a proof fault")
				}
				beforeFault := f.local(t)

				sentinel := errors.New("actual carrier evidence unavailable")
				fault := &historicalErrorEvidence{BitcoinEvidenceProvider: f.evidence,
					outpoint: f.source, failure: sentinel, persistent: true, keepStatus: true}
				runtime.evidence = fault
				_, refreshErr := f.manager.RefreshRGB11State(ctx)
				runtime.evidence = f.evidence
				faultState := runtime.rgb11ScopeState()
				targetFault := false
				for _, item := range faultState.ProofFaults {
					targetFault = targetFault || (item.OutPoint == f.source && item.AssetName == f.asset.AssetName && errors.Is(item.Cause, sentinel))
				}
				lock := f.manager.utxoLockerL1.GetLockedUtxoList()[f.source]
				errorText := "<nil>"
				if refreshErr != nil {
					errorText = strings.ReplaceAll(refreshErr.Error(), f.source, "<target>")
				}
				t.Logf("proof fault setup: refresh_error_nil=%t error_type=%T evidence_cause=%t owner_conflict=%t target_hits=%d proof_faults=%d target_fault=%t target_locked=%t pending_owner=%t error=%s",
					refreshErr == nil, refreshErr, errors.Is(refreshErr, sentinel), errors.Is(refreshErr, ErrUtxoReservationOwner), fault.hits,
					len(faultState.ProofFaults), targetFault, lock != nil, lock != nil && f.pending != nil && lock.ReservationID == f.pending.ReservationID, errorText)
				if refreshErr == nil || fault.hits == 0 || len(faultState.ProofFaults) == 0 || !targetFault {
					t.Fatalf("real refresh did not establish the requested proof fault: refresh_error_nil=%t target_hits=%d proof_faults=%d error=%s",
						refreshErr == nil, fault.hits, len(faultState.ProofFaults), errorText)
				}
				faultRows := f.local(t)
				if !reflect.DeepEqual(beforeFault, faultRows) || !reflect.DeepEqual(wantLock, lock) {
					t.Fatal("unavailable evidence changed the durable proof or its carrier lock")
				}
				for _, rawLocal := range []bool{false, true} {
					snapshot, _, err := runtime.readRGB11StrictSnapshot(f.walletID, rawLocal)
					if snapshot != nil || !errors.Is(err, ErrRGB11Inconsistent) || !errors.Is(err, sentinel) {
						t.Fatalf("raw=%t bypassed the real proof-fault gate: %v", rawLocal, err)
					}
				}
				if !reflect.DeepEqual(faultRows, f.local(t)) {
					t.Fatal("proof-fault rejection changed durable records")
				}
			}
			f.immutable(t)
		})
	}
}
