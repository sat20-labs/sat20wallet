package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/sat20wallet/sdk/account"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

func reopenRGB11SpentHistory(t *testing.T, sender *Manager, rpc IndexerRPCClient, evidence rgb11wallet.BitcoinEvidenceProvider) *Manager {
	t.Helper()
	manager := &Manager{
		db: sender.db, wallet: sender.wallet,
		status:        &Status{CurrentWallet: sender.status.CurrentWallet, CurrentAccount: sender.status.CurrentAccount},
		walletInfoMap: sender.walletInfoMap,
		utxoLockerL1:  NewUtxoLocker(sender.db, rpc, L1_NETWORK_BITCOIN),
	}
	manager.utxoLockerL1.Init()
	var err error
	manager.rgbManager, err = newRGB11Manager(manager, manager.db, manager.utxoLockerL1, evidence)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.rgbManager.selectRGB11Scope(); err != nil {
		t.Fatal(err)
	}
	return manager
}

func assertRGB11StartupReservationIsolation(t *testing.T, sender *Manager, rpc *rgb11FlowIndexer,
	evidence *rgb11AddressEvidence, second *rgb11wallet.PendingTransfer, carrier, contractID, rawPhase string) {
	t.Helper()
	scope := sender.rgbManager.rgb11ScopeKey()
	id := rgb11TransferResvID(scope, "send:"+second.State.TransferID)
	commonKey := []byte(GetResvKey(RESV_TYPE_RGB11, id))
	read := func(key []byte) []byte {
		t.Helper()
		raw, err := sender.db.Read(key)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Clone(raw)
	}
	replace := func(tb *testing.T, key, next []byte) {
		tb.Helper()
		previous := read(key)
		if err := sender.db.Write(key, next); err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(func() {
			if err := sender.db.Write(key, previous); err != nil {
				tb.Fatal(err)
			}
		})
	}
	local, err := rgb11HistReadSnapshot(sender.rgbManager)
	if err != nil {
		t.Fatal(err)
	}
	var resv RGB11TransferReservation
	if err := DecodeFromBytes(read(commonKey), &resv); err != nil || resv.State == nil ||
		resv.State.Status != "settled" || resv.LockOwner != second.ReservationID {
		t.Fatalf("expected exact common successor reservation: %v", err)
	}
	resv.State.Status = "broadcast"
	resv.Status = rgb11ResvStatus(resv.State)
	commonRaw, err := EncodeToBytes(&resv)
	if err != nil {
		t.Fatal(err)
	}
	replace(t, commonKey, commonRaw)
	if rawPhase == "rejected" {
		bad := *second
		bad.State.Status, bad.State.AckStatus, bad.State.RejectReason = "rejected", "rejected", "fixture-conflict"
		updated, err := rgb11wallet.UpsertLocalPending(local.ProjectionRecords, &bad)
		if err != nil {
			t.Fatal(err)
		}
		name := "pending-" + bad.State.TransferID
		var raw []byte
		for _, row := range updated {
			if row.Key == name {
				raw = row.Value
				break
			}
		}
		if raw == nil {
			t.Fatal("could not construct contradictory private phase")
		}
		replace(t, []byte("rgb11-"+scope+"-"+name), raw)
	}
	pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(second.State.TransferID)
	if err != nil || pending.State.Status != "broadcast" || checkRGB11PendingTxInputs(pending, true) != nil || !rgb11PendingHasWitness(pending) {
		t.Fatalf("phase disagreement needs an independently valid fixed witness: %v", err)
	}

	locks := sender.utxoLockerL1.GetLockedUtxoList()
	var fee string
	for _, point := range second.State.InputOutPoints {
		if row := locks[point]; row != nil && row.ReservationID == second.ReservationID && !isRGB11ExactCarrierMarker(row) {
			fee = point
			break
		}
	}
	if fee == "" {
		t.Fatal("fixture needs a real plain fee lease belonging to the successor")
	}
	var unrelated string
	for _, item := range rpc.plain {
		if item != nil && locks[item.OutPoint] == nil {
			if _, unavailable := sender.utxoLockerL1.l1InputState(item.OutPoint); !unavailable {
				unrelated = item.OutPoint
				break
			}
		}
	}
	if unrelated == "" {
		t.Fatal("fixture needs unrelated available white sats")
	}
	before, err := rgb11HistReadSnapshot(sender.rgbManager)
	if err != nil {
		t.Fatal(err)
	}
	revisionKey := []byte(GeLastLockTimeKey(L1_NETWORK_BITCOIN))
	revision := read(revisionKey)
	reopened := reopenRGB11SpentHistory(t, sender, rpc, evidence)
	if err := reopened.restoreLocalRGB11CarrierLocks(reopened.localRGB11Accounts()); err != nil {
		t.Fatalf("the known exact phase disagreement must not block cold unlock: %v", err)
	}
	if err := reopened.rgbManager.rebuildRGB11Locks(); err != nil {
		t.Fatalf("the known exact phase disagreement must not block unrelated wallet work: %v", err)
	}
	after, err := rgb11HistReadSnapshot(reopened.rgbManager)
	if err != nil || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(locks, reopened.utxoLockerL1.GetLockedUtxoList()) ||
		!bytes.Equal(revision, read(revisionKey)) || !bytes.Equal(commonRaw, read(commonKey)) || evidence.broadcastCount != 0 {
		t.Fatalf("startup modified conflicting evidence, protection, or broadcast: %v", err)
	}
	diagnostic := reopened.rgbManager.rgb11ScopeState().ReservationConflicts
	for _, point := range []string{carrier, fee} {
		if spent, unavailable := reopened.utxoLockerL1.l1InputState(point); spent || !unavailable || !diagnostic[point] {
			t.Fatalf("only local verification may retire known exact lease %s: spent=%v blocked=%v", point, spent, unavailable)
		}
	}
	if _, unavailable := reopened.utxoLockerL1.l1InputState(unrelated); unavailable || diagnostic[unrelated] {
		t.Fatal("known phase disagreement contaminated unrelated white sats")
	}
	changes := rgb11PendingChangeOutpoints(second)
	liveLocks := reopened.utxoLockerL1.GetLockedUtxoList()
	if len(changes) != 1 || liveLocks[changes[0]] == nil || liveLocks[changes[0]].Reason != sdkcommon.UtxoLockRGB ||
		liveLocks[changes[0]].ReservationID != "" || diagnostic[changes[0]] {
		t.Fatal("rebuilding common lifecycle records re-reserved a separately confirmed successor change")
	}
	if available, err := reopened.GetRGB11AssetBalance(&second.State.Asset.Name); err != nil || available == nil || available.Value.Uint64() != 20_000 {
		t.Fatalf("independently confirmed change must remain usable, even when the old fee lease is disputed: available=%v err=%v", available, err)
	}
	_, _, diagnosedLocks, err := reopened.captureRGBLockState()
	if err != nil {
		t.Fatal(err)
	}
	noticed := make(map[string]bool)
	for _, lock := range diagnosedLocks {
		if lock.Outpoint == carrier || lock.Outpoint == fee {
			if !lock.VerificationPending || lock.Damaged {
				t.Fatalf("phase disagreement is pending verification, not damaged asset data: %+v", lock)
			}
			noticed[lock.Outpoint] = true
		}
	}
	if !noticed[carrier] || !noticed[fee] || len(diagnostic) != 2 {
		t.Fatalf("reserve diagnostics must cover the exact affected carrier/fee only: %v", diagnostic)
	}
	if rawPhase == "rejected" {
		t.Run("missing_exact_fee_lease_fails_closed", func(t *testing.T) {
			feeKey := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, fee))
			originalFee := read(feeKey)
			if err := sender.db.Delete(feeKey); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := sender.db.Write(feeKey, originalFee); err != nil {
					t.Fatal(err)
				}
			})
			missing := reopenRGB11SpentHistory(t, sender, rpc, evidence)
			if missing.utxoLockerL1.GetLockedUtxoList()[fee] != nil {
				t.Fatal("fixture still has the exact fee lease")
			}
			if err := missing.restoreLocalRGB11CarrierLocks(missing.localRGB11Accounts()); !errors.Is(err, ErrUtxoReservationOwner) {
				t.Fatalf("an independently unprotected fee VIN must block RGB recovery: %v", err)
			}
			remaining := missing.utxoLockerL1.GetLockedUtxoList()
			if !reflect.DeepEqual(locks[carrier], remaining[carrier]) || remaining[fee] != nil ||
				!bytes.Equal(revision, read(revisionKey)) || !bytes.Equal(commonRaw, read(commonKey)) || evidence.broadcastCount != 0 {
				t.Fatal("missing fee protection changed other locks or business evidence")
			}
		})
		t.Run("immutable_vin_mismatch_still_rejected", func(t *testing.T) {
			resv.State.InputOutPoints = append([]string(nil), resv.State.InputOutPoints...)
			resv.State.InputOutPoints[0] = unrelated
			foreign, err := EncodeToBytes(&resv)
			if err != nil {
				t.Fatal(err)
			}
			replace(t, commonKey, foreign)
			unknown := reopenRGB11SpentHistory(t, sender, rpc, evidence)
			if err := unknown.rgbManager.rebuildRGB11Locks(); !errors.Is(err, ErrRGB11Inconsistent) {
				t.Fatalf("an immutable input mismatch cannot authorize an ownership exemption: %v", err)
			}
			if !reflect.DeepEqual(locks, unknown.utxoLockerL1.GetLockedUtxoList()) || !bytes.Equal(revision, read(revisionKey)) ||
				!bytes.Equal(foreign, read(commonKey)) || evidence.broadcastCount != 0 {
				t.Fatal("unknown contradiction changed a lease, its evidence, or broadcast")
			}
		})
		t.Run("private_only_reservation_cannot_lose_exact_leases", func(t *testing.T) {
			privateKey := []byte("rgb11-" + scope + "-pending-" + second.State.TransferID)
			privateBefore := read(privateKey)
			carrierKey := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, carrier))
			feeKey := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, fee))
			carrierBefore, feeBefore := read(carrierKey), read(feeKey)
			if err := sender.db.Delete(commonKey); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := sender.db.Write(commonKey, commonRaw); err != nil {
					t.Fatal(err)
				}
			})
			if invoice, err := sender.CreateRGB11Invoice(RGB11InvoiceRequest{
				Mode: "witness", TransportMode: "out-of-band", ContractID: contractID, AmountRaw: "1000",
				WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
			}); invoice != nil || !errors.Is(err, ErrRGB11Inconsistent) {
				t.Fatalf("a private-only uncertain protected send was overwritten: %v", err)
			}
			if _, err := sender.db.Read(commonKey); !errors.Is(err, indexer.ErrKeyNotFound) ||
				!bytes.Equal(privateBefore, read(privateKey)) || !bytes.Equal(carrierBefore, read(carrierKey)) ||
				!bytes.Equal(feeBefore, read(feeKey)) || !bytes.Equal(revision, read(revisionKey)) || evidence.broadcastCount != 0 {
				t.Fatal("private-only uncertainty rewrote private/common or released a lease")
			}
		})
		t.Run("remote_catalog_keeps_only_disputed_wallet", func(t *testing.T) {
			assertRGB11CatalogRemovalPreservesDurableDispute(t, sender, rpc, evidence, commonKey,
				[]byte("rgb11-"+scope+"-pending-"+second.State.TransferID), carrier, fee)
		})
		t.Run("same_account_invoice_preserves_disputed_evidence", func(t *testing.T) {
			privateKey := []byte("rgb11-" + scope + "-pending-" + second.State.TransferID)
			carrierKey := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, carrier))
			feeKey := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, fee))
			privateBefore := read(privateKey)
			carrierBefore, feeBefore := read(carrierKey), read(feeKey)
			invoice, err := sender.CreateRGB11Invoice(RGB11InvoiceRequest{
				Mode: "witness", TransportMode: "out-of-band", ContractID: contractID, AmountRaw: "1000",
				WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
			})
			if err != nil || invoice == nil {
				t.Fatalf("unrelated invoice in the same account must still commit: %v", err)
			}
			if saved, err := sender.rgbManager.engine.LoadReceive(invoice.RequestID); err != nil || saved.Invoice != invoice.Invoice {
				t.Fatalf("unrelated invoice was not durably written: %v", err)
			}
			if !bytes.Equal(privateBefore, read(privateKey)) || !bytes.Equal(commonRaw, read(commonKey)) ||
				!bytes.Equal(carrierBefore, read(carrierKey)) || !bytes.Equal(feeBefore, read(feeKey)) || evidence.broadcastCount != 0 {
				t.Fatal("unrelated invoice rewrote either disputed record, retired a lease, or broadcast")
			}
		})
	}
}

// Build two genuine consignments/transactions against the existing in-memory
// evidence fixture. Confirm each transaction individually before exercising the
// whole-history refresh, so the regression cannot corrupt the setup itself.
func TestRGB11RefreshSpentChangeHistory(t *testing.T) {
	// This fixture writes journals and opens stores directly, without
	// starting the wallet's background asset publisher.
	publishView := func(t *testing.T, manager *Manager) {
		t.Helper()
		if _, err := manager.rgbManager.localL1AssetView(); err != nil {
			t.Fatal(err)
		}
	}
	for _, originalStatus := range []string{"settled", "pending"} {
		t.Run(originalStatus, func(t *testing.T) {
			// Use a real seeded carrier with matching raw transaction and confirmed
			// producer status. The generic NIA-vector fixture only stubs its source
			// outpoint and cannot support whole-history chain reconciliation.
			sender, recipient, imported, evidence, rpc := newRGB11ValidContractSpendFixture(t)
			sender.rgbManager.scopeStates.stopReconciliations()
			recipient.rgbManager.scopeStates.stopReconciliations()
			ctx := context.Background()
			makeConfirmed := func(amount string, feeRate int64, requiredFee string) *rgb11wallet.PendingTransfer {
				t.Helper()
				request, err := recipient.rgbManager.CreateRGB11Invoice(RGB11InvoiceRequest{
					Mode: "witness", TransportMode: "out-of-band", ContractID: imported.ContractID,
					AmountRaw: amount, WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
				})
				if err != nil {
					t.Fatal(err)
				}
				prepared, err := sender.rgbManager.PrepareRGB11Transfer(ctx, RGB11SendRequest{
					Invoice: request.Invoice, FeeRate: feeRate, MinConfirmations: 1,
				})
				if err != nil {
					t.Fatal(err)
				}
				pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
				if err != nil {
					t.Fatal(err)
				}
				pending.State.Status, pending.State.AckStatus = rgb11StatusBroadcastAttempted, "accepted-out-of-band"
				if err := sender.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
					t.Fatal(err)
				}
				if err := sender.rgbManager.signRGB11OrdinaryBatch([]*rgb11wallet.PendingTransfer{pending}); err != nil {
					t.Fatal(err)
				}
				tx := wire.NewMsgTx(wire.TxVersion)
				if err := tx.Deserialize(bytes.NewReader(pending.SignedTx)); err != nil || !tx.HasWitness() {
					t.Fatalf("fixture needs an actual signed witness: %v", err)
				}
				if requiredFee != "" {
					lease := sender.utxoLockerL1.GetLockedUtxoList()[requiredFee]
					inWitness := false
					for _, input := range tx.TxIn {
						inWitness = inWitness || input.PreviousOutPoint.String() == requiredFee
					}
					if !inWitness || !containsString(pending.State.InputOutPoints, requiredFee) ||
						lease == nil || lease.ReservationID != pending.ReservationID || isRGB11ExactCarrierMarker(lease) {
						t.Fatal("successor did not sign and reserve the seeded plain fee input")
					}
				}
				senderScript, err := AddrToPkScript(sender.wallet.GetAddress(), GetChainParam())
				if err != nil {
					t.Fatal(err)
				}
				if err := recordAcceptedRawSpend(evidence, rpc, pending, pending.SignedTx, tx.TxID(), senderScript); err != nil {
					t.Fatal(err)
				}
				status := &rgb11wallet.BitcoinTxStatus{TxID: tx.TxID(), Confirmed: true, Confirmations: 6}
				if err := sender.rgbManager.applyRGB11LocalChange(ctx, pending, status); err != nil {
					t.Fatal(err)
				}
				pending.State.Status, pending.State.AckStatus = "settled", "accepted-out-of-band"
				if err := sender.rgbManager.projectionStore.SavePendingTransferState(pending); err != nil {
					t.Fatal(err)
				}
				if err := sender.rgbManager.finalizeRGB11PendingChangeReservation(pending); err != nil {
					t.Fatal(err)
				}
				publishView(t, sender)
				return pending
			}
			first := makeConfirmed("20000", 2, "")
			feeRate, feePoint := int64(2), ""
			if originalStatus == "settled" {
				applyObservedRGB11HistoryBlock(t, sender, first, 1)
				carriers := rgb11PendingChangeOutpoints(first)
				firstTx, err := decodeRGB11BroadcastTx(first.SignedTx)
				if err != nil || len(carriers) != 1 || len(firstTx.TxOut) != 3 {
					t.Fatalf("fixture requires the original one-recipient change carrier: %v", err)
				}
				carrier, err := evidence.GetUTXO(carriers[0])
				if err != nil || carrier == nil || carrier.Value <= 2*rgb11CarrierValue {
					t.Fatalf("fixture lacks the original carrier value: %v", err)
				}
				// Set B's fee one rate above what A's carrier alone can
				// cover. It has the same output shapes and a Taproot input.
				var estimate utils.TxWeightEstimator
				estimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
				for _, output := range firstTx.TxOut {
					estimate.AddTxOutput(output)
				}
				feeRate = (carrier.Value-2*rgb11CarrierValue)/estimate.Fee(1) + 1
				script, err := AddrToPkScript(sender.wallet.GetAddress(), GetChainParam())
				if err != nil {
					t.Fatal(err)
				}
				seedFee := func(value int64, tag byte) string {
					base := evidence.rgb11FlowEvidence
					base.mu.Lock()
					point := seedRGB11FlowEvidenceUTXO(t, base, script, value, tag)
					base.mu.Unlock()
					output := indexer.NewTxOutput(value)
					output.OutPointStr, output.OutValue.PkScript = point, bytes.Clone(script)
					rpc.outputs[point] = output
					rpc.plain = append(rpc.plain, &indexerwire.TxOutputInfo{
						OutPoint: point, Value: value, PkScript: bytes.Clone(script),
					})
					return point
				}
				seedFee(75_000, 0xf1)             // unrelated spendable control
				feePoint = seedFee(300_000, 0xf2) // next real plain coin selected by B
			}
			second := makeConfirmed("10000", feeRate, feePoint)
			var spentChange string
			var originalSpentProof *rgb11wallet.AllocationProof
			knownProofs, err := sender.rgbManager.projectionStore.ListProofs()
			if err != nil {
				t.Fatal(err)
			}
			for _, input := range second.State.InputOutPoints {
				for _, proof := range knownProofs {
					if input == proof.OutPoint && proof.WitnessTxID == first.State.WitnessTxID && proof.AssetName == imported.AssetName {
						spentChange = input
						originalSpentProof = proof
					}
				}
			}
			if spentChange == "" || originalSpentProof == nil {
				t.Fatal("second transaction did not consume first change")
			}
			if evidence.spendingTx[spentChange] != second.State.WitnessTxID {
				t.Fatal("wrong spending witness")
			}

			before, err := sender.GetRGB11AssetBalance(&imported.AssetName)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate a lost response after confirmation by restoring only the old
			// mutable journal phase. The signed transaction and immutable recovery
			// material remain intact, so refresh must re-derive the confirmed state.
			first.State.Status = originalStatus
			if err := sender.rgbManager.projectionStore.SavePendingTransferState(first); err != nil {
				t.Fatal(err)
			}
			publishView(t, sender)
			spentLock := sender.utxoLockerL1.GetLockedUtxoList()[spentChange]
			if originalStatus == "settled" {
				t.Run("restart_before_successor_block", func(t *testing.T) {
					if spent, unavailable := sender.utxoLockerL1.l1InputState(spentChange); spent || !unavailable ||
						spentLock == nil || spentLock.ReservationID != second.ReservationID || !isRGB11ExactCarrierMarker(spentLock) {
						t.Fatalf("fixture needs the later exact owner before local block consumption: %+v", spentLock)
					}
					before, err := rgb11HistReadSnapshot(sender.rgbManager)
					if err != nil {
						t.Fatal(err)
					}
					_, historical := rgb11HistCarrierPoints(t, before, first, second, spentChange)
					if earlierSpent, _ := sender.utxoLockerL1.l1InputState(historical[1]); !earlierSpent {
						t.Fatal("the earlier transfer must already have a locally consumed carrier")
					}
					key := []byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, spentChange))
					lease, err := sender.db.Read(key)
					if err != nil {
						t.Fatal(err)
					}
					revisionKey := []byte(GeLastLockTimeKey(L1_NETWORK_BITCOIN))
					revision, err := sender.db.Read(revisionKey)
					if err != nil {
						t.Fatal(err)
					}
					locks := sender.utxoLockerL1.GetLockedUtxoList()
					reopened := reopenRGB11SpentHistory(t, sender, rpc, evidence)
					if err := reopened.rgbManager.rebuildRGB11Locks(); err != nil {
						t.Fatalf("older settled producer must not reclaim its successor's exact lease: %v", err)
					}
					after, err := rgb11HistReadSnapshot(reopened.rgbManager)
					if err != nil || !reflect.DeepEqual(before, after) {
						t.Fatalf("local startup changed RGB state before consuming the successor: %v", err)
					}
					retained, err := sender.db.Read(key)
					if err != nil || !bytes.Equal(lease, retained) || !reflect.DeepEqual(locks, reopened.utxoLockerL1.GetLockedUtxoList()) {
						t.Fatalf("local startup changed a durable lease: %v", err)
					}
					if afterRevision, err := sender.db.Read(revisionKey); err != nil || !bytes.Equal(revision, afterRevision) {
						t.Fatalf("local startup must not rewrite the unchanged Locker state: %v", err)
					}
					if spent, unavailable := reopened.utxoLockerL1.l1InputState(spentChange); spent || !unavailable || evidence.broadcastCount != 0 {
						t.Fatalf("startup manufactured a spend, exposed the carrier, or broadcast: spent=%v blocked=%v", spent, unavailable)
					}
				})
				t.Run("common_phase_changes_after_snapshot_staging", func(t *testing.T) {
					runtime := sender.rgbManager
					before, err := rgb11HistReadSnapshot(runtime)
					if err != nil {
						t.Fatal(err)
					}
					key := []byte(GetResvKey(RESV_TYPE_RGB11, rgb11TransferResvID(runtime.rgb11ScopeKey(), "send:"+second.State.TransferID)))
					old, err := sender.db.Read(key)
					if err != nil {
						t.Fatal(err)
					}
					var row RGB11TransferReservation
					if err := DecodeFromBytes(old, &row); err != nil || row.State == nil || row.State.Status != "settled" {
						t.Fatalf("expect identical durable preimages before staging: %v", err)
					}
					row.State.Status = "broadcast"
					row.Status = rgb11ResvStatus(row.State)
					newRaw, err := EncodeToBytes(&row)
					if err != nil {
						t.Fatal(err)
					}
					locks := sender.utxoLockerL1.GetLockedUtxoList()
					injected := false
					t.Cleanup(func() {
						if injected {
							if err := sender.db.Write(key, old); err != nil {
								t.Fatal(err)
							}
						}
					})
					err = runtime.importRGB11ReservationSnapshotWithMutation(ctx, before, nil, nil, nil, func() error {
						injected = true
						return sender.db.Write(key, newRaw)
					}, before, false, &rgb11ResolvedRecoveryProjection{}, nil)
					if !injected || !errors.Is(err, errRGB11StaleLocal) {
						t.Fatalf("changing only the common preimage must make a staged candidate stale: %v", err)
					}
					actual, err := sender.db.Read(key)
					if err != nil || !bytes.Equal(actual, newRaw) || !reflect.DeepEqual(locks, sender.utxoLockerL1.GetLockedUtxoList()) {
						t.Fatalf("stale candidate rewrote the newer authority or its locks: %v", err)
					}
				})
				for _, rawPhase := range []string{"settled", "rejected"} {
					t.Run("isolate_contradictory_successor_"+rawPhase, func(t *testing.T) {
						assertRGB11StartupReservationIsolation(t, sender, rpc, evidence, second, spentChange, imported.ContractID, rawPhase)
					})
				}
				// Capture a genuine pre-block repair plan, then consume the signed
				// block in the parent so individually selected refresh cases also
				// start from the committed history.
				locker := sender.utxoLockerL1
				preBlockLease := locker.GetLockedUtxoList()[spentChange]
				applyObservedRGB11HistoryBlock(t, sender, second, 2)
				// Block consumption clears the depth of the retired carrier.
				// Check that exact transition before testing refresh idempotence.
				consumed := *originalSpentProof
				consumed.Confirmations = 0
				observed, err := sender.rgbManager.projectionStore.LoadProof(spentChange, imported.AssetName)
				if err != nil || originalSpentProof.Confirmations != 6 || !reflect.DeepEqual(observed, &consumed) {
					t.Fatalf("block must clear only the consumed carrier's depth: %v", err)
				}
				originalSpentProof = &consumed
				t.Run("stale_lifecycle_commit_after_actual_block_consumption", func(t *testing.T) {
					if preBlockLease == nil || preBlockLease.ReservationID != second.ReservationID {
						t.Fatal("stale plan must observe the exact live pre-block reservation")
					}
					revision := []byte(GeLastLockTimeKey(L1_NETWORK_BITCOIN))
					before, err := sender.db.Read(revision)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := sender.db.Read([]byte(locker.rgb11CarrierSpendPrefix() + spentChange)); err != nil {
						t.Fatalf("no durable block-consumption preimage: %v", err)
					}
					steps := []func() error{
						func() error { return locker.SetLockReason(spentChange, sdkcommon.UtxoLockRGBPending) },
						func() error { return locker.SetLockReason(spentChange, sdkcommon.UtxoLockRGB) },
						func() error { return locker.LockUtxo(spentChange, sdkcommon.UtxoLockRGB) },
						func() error {
							return locker.FinalizeReservation([]string{spentChange}, second.ReservationID, sdkcommon.UtxoLockRGB)
						},
						func() error { return locker.FillAsset(spentChange, preBlockLease) },
					}
					for _, step := range steps {
						if err := step(); err != nil {
							t.Fatal(err)
						}
					}
					changes := rgb11PendingChangeOutpoints(second)
					if len(changes) != 1 {
						t.Fatal("fixture has no distinct healthy C2")
					}
					if err := locker.EnsureReservation([]string{changes[0], spentChange}, sdkcommon.UtxoLockRGBPending,
						second.ReservationID, map[string]string{changes[0]: sdkcommon.UtxoLockRGB}); !errors.Is(err, ErrUtxoReserved) {
						t.Fatalf("ensure did not atomically reject a new owner on spent history: %v", err)
					}
					after, err := sender.db.Read(revision)
					locks := locker.GetLockedUtxoList()
					healthy := locks[changes[0]]
					if err != nil || !bytes.Equal(before, after) || locks[spentChange] != nil ||
						healthy == nil || healthy.Reason != sdkcommon.UtxoLockRGB || healthy.ReservationID != "" {
						t.Fatalf("late repair changed persistent locks or an independent carrier: %v", err)
					}
				})
				if spent, unavailable := sender.utxoLockerL1.l1InputState(spentChange); !spent || !unavailable {
					t.Fatalf("locally consumed RGB history must stay unavailable without an active lease: spent=%v blocked=%v", spent, unavailable)
				}
				if err := sender.rgbManager.rebuildRGB11Locks(); err != nil {
					t.Fatal(err)
				}
				spentLock = sender.utxoLockerL1.GetLockedUtxoList()[spentChange]
				if spentLock != nil {
					t.Fatalf("settled successor retained active input lock: %+v", spentLock)
				}
				expected, err := sender.rgbManager.rgb11ExpectedInputs()
				if err != nil || expected[spentChange] != second.State.WitnessTxID {
					t.Fatalf("settled successor lost expected spend: txid=%q err=%v",
						expected[spentChange], err)
				}
			} else if spentLock == nil || spentLock.ReservationID != second.ReservationID {
				t.Fatalf("pending history lost successor ownership: %+v", spentLock)
			}
			if originalStatus == "settled" {
				t.Run("unknown_spender_with_confirmed_local_successor", func(t *testing.T) {
					// Public outspend evidence can report spent without a spender ID.
					// A confirmed raw transaction still proves its exact input spend.
					fault := &historicalErrorEvidence{BitcoinEvidenceProvider: evidence, outpoint: spentChange, unknown: true}
					if _, ok := verifyRGB11ExpectedSpend(fault, spentChange, second.State.WitnessTxID); !ok {
						t.Fatal("fixture lacks independently verified successor spend")
					}
					sender.rgbManager.evidence = fault
					defer func() { sender.rgbManager.evidence = evidence }()
					result, err := sender.rgbManager.RefreshRGB11State(ctx)
					if err != nil || sender.GetRGB11ConsistencyStatus() != "ok" {
						t.Fatalf("confirmed local successor left history unresolved: result=%+v consistency=%s err=%v", result, sender.GetRGB11ConsistencyStatus(), err)
					}
				})
				t.Run("unknown_successor_boundaries", func(t *testing.T) {
					testRGB11UnknownHistoricalSuccessor(t, sender, rpc, evidence, first, second, spentChange)
				})
				t.Run("refresh_error_classification", func(t *testing.T) {
					testRGB11RefreshHistoricalErrors(t, sender, evidence, first, second, spentChange)
				})
				t.Run("rebuild_after_restart", func(t *testing.T) {
					manager := sender
					for attempt := 0; attempt < 3; attempt++ {
						if attempt == 1 {
							// New runtime/locker, same persisted DB; no exported snapshot or
							// copied in-memory lock state may hide a restart regression.
							manager = reopenRGB11SpentHistory(t, sender, rpc, evidence)
						}
						if err := manager.rgbManager.rebuildRGB11Locks(); err != nil {
							t.Fatalf("rebuild attempt=%d failed error_type=%T reservation_owner_mismatch=%t consistency=%s", attempt, err, strings.Contains(err.Error(), "UTXO reservation owner mismatch"), manager.rgbManager.consistencyStatus)
						}
						publishView(t, manager)
						for _, id := range []string{first.State.TransferID, second.State.TransferID} {
							stored, err := manager.rgbManager.projectionStore.LoadPendingTransfer(id)
							if err != nil || stored.State.Status != "settled" {
								t.Fatalf("restart changed settled history: attempt=%d load_error=%t settled=%t", attempt, err != nil, err == nil && stored.State.Status == "settled")
							}
						}
						lock := manager.utxoLockerL1.GetLockedUtxoList()[spentChange]
						if lock != nil {
							t.Fatalf("rebuild revived settled successor input lock: %+v", lock)
						}
						for _, outpoint := range rgb11PendingChangeOutpoints(second) {
							current := manager.utxoLockerL1.GetLockedUtxoList()[outpoint]
							if current == nil || current.Reason != sdkcommon.UtxoLockRGB || current.ReservationID != "" {
								t.Fatalf("current unspent carrier not finalized: %+v", current)
							}
						}
						proofs, err := manager.rgbManager.projectionStore.ListProofs()
						if err != nil {
							t.Fatal(err)
						}
						found := false
						for _, proof := range proofs {
							if proof.OutPoint == spentChange {
								found = true
								if proof.Status != "spending" {
									t.Fatalf("spent proof revived: %s", proof.Status)
								}
							}
						}
						if !found {
							t.Fatal("spent history disappeared")
						}
						after, err := manager.GetRGB11AssetBalance(&imported.AssetName)
						if err != nil || after.Cmp(before) != 0 || manager.rgbManager.consistencyStatus != "ok" {
							t.Fatalf("rebuild balance/consistency changed: balance=%v err=%v consistency=%s", after, err, manager.rgbManager.consistencyStatus)
						}
						if len(evidence.broadcasted) != 0 {
							t.Fatal("rebuild broadcast a transaction")
						}
					}
				})
				t.Run("rebuild_rejects_invalid_ownership", func(t *testing.T) {
					for _, kind := range []string{"unknown_owner", "multiple_owners", "wrong_input_binding", "wrong_change_binding"} {
						t.Run(kind, func(t *testing.T) {
							originalFirst, err := sender.rgbManager.projectionStore.LoadPendingTransfer(first.State.TransferID)
							if err != nil {
								t.Fatal(err)
							}
							originalSecond, err := sender.rgbManager.projectionStore.LoadPendingTransfer(second.State.TransferID)
							if err != nil {
								t.Fatal(err)
							}
							oldLocks := sender.utxoLockerL1.GetLockedUtxoList()
							oldConsistency := sender.rgbManager.consistencyStatus
							writeLocks := func(locks map[string]*LockedUtxo, deletes ...string) {
								t.Helper()
								sender.utxoLockerL1.mutex.Lock()
								err := sender.utxoLockerL1.persistReservationChangesLocked(locks, deletes)
								sender.utxoLockerL1.mutex.Unlock()
								if err != nil {
									t.Fatal(err)
								}
							}
							t.Cleanup(func() {
								if err := sender.rgbManager.projectionStore.SavePendingTransferStates([]*rgb11wallet.PendingTransfer{originalFirst, originalSecond}); err != nil {
									t.Fatal(err)
								}
								writeLocks(oldLocks, spentChange)
								sender.rgbManager.consistencyStatus = oldConsistency
								publishView(t, sender)
							})
							bad, err := sender.rgbManager.projectionStore.LoadPendingTransfer(second.State.TransferID)
							if err != nil {
								t.Fatal(err)
							}
							switch kind {
							case "unknown_owner":
								writeLocks(map[string]*LockedUtxo{spentChange: {
									LockedTime: time.Now().Unix(), Reason: sdkcommon.UtxoLockRGBPending,
									ReservationID: "unknown-owner",
								}})
							case "multiple_owners":
								// Two distinct syntactically bound transactions now claim the
								// same input; reject the journals before touching any lock.
								tx := wire.NewMsgTx(wire.TxVersion)
								if err := tx.Deserialize(bytes.NewReader(bad.SignedTx)); err != nil {
									t.Fatal(err)
								}
								tx.LockTime++
								var raw bytes.Buffer
								if err := tx.Serialize(&raw); err != nil {
									t.Fatal(err)
								}
								bad.State.TransferID = originalFirst.State.TransferID
								bad.ReservationID = originalFirst.ReservationID
								bad.State.WitnessTxID = tx.TxHash().String()
								bad.SignedTx = raw.Bytes()
								bad.State.OutputOutPoints = nil
								for vout := range tx.TxOut {
									bad.State.OutputOutPoints = append(bad.State.OutputOutPoints, fmt.Sprintf("%s:%d", bad.State.WitnessTxID, vout))
								}
							case "wrong_input_binding":
								bad.State.InputOutPoints = append([]string(nil), originalFirst.State.InputOutPoints...)
							case "wrong_change_binding":
								bad.ChangeSeals[0].Vout = ^uint32(0)
							}
							if kind != "unknown_owner" {
								if err := sender.rgbManager.projectionStore.SavePendingTransferState(bad); err != nil {
									// A framework resv now rejects rebinding an existing transfer to
									// another tx before a corrupt ownership journal can be persisted.
									if kind == "multiple_owners" && errors.Is(err, ErrRGB11InvoiceMismatch) {
										stored, loadErr := sender.rgbManager.projectionStore.LoadPendingTransfer(originalFirst.State.TransferID)
										if loadErr != nil || stored.State.WitnessTxID != originalFirst.State.WitnessTxID {
											t.Fatal("failed rebind changed original transfer")
										}
										return
									}
									t.Fatal(err)
								}
							}
							lockSnapshot := func() map[string][]byte {
								t.Helper()
								result := make(map[string][]byte)
								for _, prefix := range []string{DB_KEY_LOCKEDUTXO, DB_KEY_LOCK_LASTTIME} {
									if err := sender.db.BatchRead([]byte(GetDBKeyPrefix()+prefix), false, func(key, value []byte) error {
										result[string(key)] = append([]byte(nil), value...)
										return nil
									}); err != nil {
										t.Fatal(err)
									}
								}
								return result
							}
							beforeLocks := lockSnapshot()
							err = sender.rgbManager.rebuildRGB11Locks()
							wantError := ErrRGB11Inconsistent
							if kind == "unknown_owner" {
								wantError = ErrUtxoReservationOwner
							}
							if !errors.Is(err, wantError) || sender.rgbManager.consistencyStatus != "broken" {
								t.Fatalf("invalid ownership accepted: kind=%s err=%v consistency=%s", kind, err, sender.rgbManager.consistencyStatus)
							}
							if !reflect.DeepEqual(beforeLocks, lockSnapshot()) {
								t.Fatal("failed rebuild changed persisted locks or refresh marker")
							}
						})
					}
				})
			}
			t.Run("refresh_twice", func(t *testing.T) {
				for attempt := 0; attempt < 2; attempt++ {
					_, refreshErr := sender.rgbManager.RefreshRGB11State(ctx)
					if refreshErr != nil {
						t.Fatalf("refresh attempt=%d: %v", attempt, refreshErr)
					}
					got, err := sender.rgbManager.projectionStore.LoadPendingTransfer(first.State.TransferID)
					if err != nil {
						t.Fatal(err)
					}
					if got.State.Status != "settled" {
						t.Errorf("historical %s was not re-derived to settled after spent change refresh: %s", originalStatus, got.State.Status)
					}
					gotSecond, err := sender.rgbManager.projectionStore.LoadPendingTransfer(second.State.TransferID)
					if err != nil || gotSecond.State.Status != "settled" {
						t.Fatalf("second transfer changed: %+v, %v", gotSecond, err)
					}
					after, err := sender.GetRGB11AssetBalance(&imported.AssetName)
					if err != nil || after.Cmp(before) != 0 {
						t.Fatalf("balance changed: before=%v after=%v err=%v", before, after, err)
					}
					proofs, err := sender.rgbManager.projectionStore.ListProofs()
					if err != nil {
						t.Fatal(err)
					}
					found := false
					for _, proof := range proofs {
						if proof.OutPoint == spentChange {
							found = true
							if !reflect.DeepEqual(originalSpentProof, proof) {
								t.Errorf("refresh changed the original consumed proof: status %s -> %s, confirmations %d -> %d",
									originalSpentProof.Status, proof.Status, originalSpentProof.Confirmations, proof.Confirmations)
							}
							if proof.Status != "spending" {
								t.Errorf("spent carrier revived: %s", proof.Status)
							}
						}
					}
					if !found {
						t.Error("spent change history disappeared")
					}
					lock := sender.utxoLockerL1.GetLockedUtxoList()[spentChange]
					if lock != nil {
						t.Fatalf("refresh retained settled successor input lock: %+v", lock)
					}
					if len(evidence.broadcasted) != 0 {
						t.Fatal("refresh broadcast a transaction")
					}
				}
			})
			if originalStatus == "settled" {
				t.Run("history_binding_negatives", func(t *testing.T) {
					receipt, err := sender.rgbManager.loadRGB11HistoricalReceipt(first)
					if err != nil {
						t.Fatal(err)
					}
					var allocation *rgb11wallet.ValidatedAllocation
					for i := range receipt.Allocations {
						if receipt.Allocations[i].OutPoint == spentChange {
							allocation = &receipt.Allocations[i]
							break
						}
					}
					if allocation == nil {
						t.Fatal("missing change allocation")
					}
					check := func(spender string) error {
						return sender.rgbManager.validateRGB11SpentChangeHistory(ctx, first, receipt, *allocation, spender)
					}
					if err := check(second.State.WitnessTxID); err != nil {
						t.Fatalf("valid history: %v", err)
					}
					for _, wrong := range []string{first.State.WitnessTxID, fmt.Sprintf("%064x", 99)} {
						if err := check(wrong); err == nil {
							t.Errorf("accepted wrong spender %q", wrong)
						}
					}
					// Missing spender remains unsafe when the confirmed raw successor
					// cannot independently establish the exact input relationship.
					sender.rgbManager.evidence = &historicalErrorEvidence{BitcoinEvidenceProvider: evidence, successor: second.State.WitnessTxID, rawUnavailable: true}
					for _, unknown := range []string{"", "unknown"} {
						if err := check(unknown); err == nil {
							t.Errorf("accepted unverified spender %q", unknown)
						}
					}
					sender.rgbManager.evidence = evidence
					second.State.Status = "pending"
					if err := sender.rgbManager.projectionStore.SavePendingTransferState(second); err != nil {
						t.Fatal(err)
					}
					if err := check(second.State.WitnessTxID); err == nil {
						t.Error("accepted nonsettled successor")
					}
					second.State.Status = "settled"
					if err := sender.rgbManager.projectionStore.SavePendingTransferState(second); err != nil {
						t.Fatal(err)
					}
					evidence.statusMu.Lock()
					evidence.statuses[second.State.WitnessTxID] = &rgb11wallet.BitcoinTxStatus{TxID: second.State.WitnessTxID, InMempool: true}
					evidence.statusMu.Unlock()
					if err := check(second.State.WitnessTxID); err == nil {
						t.Error("accepted unconfirmed successor")
					}
					evidence.statusMu.Lock()
					evidence.statuses[second.State.WitnessTxID] = &rgb11wallet.BitcoinTxStatus{TxID: second.State.WitnessTxID, Confirmed: true, Confirmations: 6}
					evidence.statusMu.Unlock()
					t.Run("storage_rejects_mismatched_proof", func(t *testing.T) {
						for _, proof := range knownProofs {
							if proof.OutPoint != spentChange {
								continue
							}
							invalid := *proof
							invalid.ConsignmentHash = fmt.Sprintf("%064x", 77)
							if err := sender.rgbManager.projectionStore.SaveProofState(&invalid); err == nil {
								t.Fatal("storage accepted mismatched historical proof")
							}
						}
						if err := check(second.State.WitnessTxID); err != nil {
							t.Fatalf("rejected write changed valid history: %v", err)
						}
					})
					t.Run("helper_rejects_mismatched_allocation", func(t *testing.T) {
						invalid := *allocation
						invalid.OperationID = "wrong-operation"
						if err := sender.rgbManager.validateRGB11SpentChangeHistory(ctx, first, receipt, invalid, second.State.WitnessTxID); err == nil {
							t.Fatal("helper accepted allocation not bound to historical proof")
						}
					})
				})
				t.Run("three_hop_confirmed_history_unknown_spenders", func(t *testing.T) {
					third := makeConfirmed("1000", 2, "")
					testRGB11ThreeHopHistory(t, sender, evidence, first, second, third)
				})
			}
		})
	}
}

// Run the actual account import gate on a signed remote wallet update. The
// reopened process deliberately has no cached RGB conflict or DKVS RGB flag.
func assertRGB11CatalogRemovalPreservesDurableDispute(t *testing.T, sender *Manager, rpc *rgb11FlowIndexer,
	evidence *rgb11AddressEvidence, commonKey, privateKey []byte, carrier, fee string) {
	t.Helper()
	manager := reopenRGB11SpentHistory(t, sender, rpc, evidence)
	manager.cfg = sender.cfg
	manager.walletInfoMap = make(map[int64]*WalletInfo, len(sender.walletInfoMap)+2)
	for id, wallet := range sender.walletInfoMap {
		manager.walletInfoMap[id] = cloneWalletInfoForAccountSync(wallet)
	}
	disputedID := manager.status.CurrentWallet
	disputed := manager.walletInfoMap[disputedID]
	root := NewInternalWalletWithMnemonic("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", "", GetChainParam())
	healthy := NewInternalWalletWithMnemonic("legal winner thank year wave sausage worth useful legal winner thank yellow", "", GetChainParam())
	rootID, healthyID := root.GetId(), healthy.GetId()
	rootFP, healthyFP, disputedFP := walletFingerprint(root), walletFingerprint(healthy), walletFingerprint(disputed.Wallet)
	manager.walletInfoMap[rootID] = &WalletInfo{Wallet: root,
		WalletInDB: WalletInDB{Id: rootID, Name: "Before", Accounts: 1, Type: WALLET_TYPE_MNEMONIC}}
	manager.walletInfoMap[healthyID] = &WalletInfo{Wallet: healthy,
		WalletInDB: WalletInDB{Id: healthyID, Name: "Other wallet", Accounts: 1, Type: WALLET_TYPE_MNEMONIC}}
	for _, id := range []int64{rootID, healthyID, disputedID} {
		key := []byte(getWalletDBKey(id))
		previous, previousErr := manager.db.Read(key)
		value, err := EncodeToBytes(&manager.walletInfoMap[id].WalletInDB)
		if err != nil {
			t.Fatal(err)
		}
		if err := manager.db.Write(key, value); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if previousErr == nil {
				_ = manager.db.Write(key, previous)
			} else {
				_ = manager.db.Delete(key)
			}
		})
	}
	manager.accountProfile = &accountManagementProfile{
		AccountID: dkvsindexer.AccountID(root.GetPubKey().SerializeCompressed()), RootFingerprint: rootFP,
	}
	manager.accountSecret, manager.accountPassword = bytes.Repeat([]byte{13}, 32), "catalog-fixture"
	accountID := manager.accountProfile.AccountID
	entry, err := accountEntry(manager.accountSecret, accountID, "wallets", AccountManagedDataGlobalScope)
	if err != nil {
		t.Fatal(err)
	}
	before, err := manager.db.Read(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := manager.db.Read(commonKey)
	if err != nil {
		t.Fatal(err)
	}
	leases := make(map[string][]byte)
	for _, point := range []string{carrier, fee} {
		leases[point], err = manager.db.Read([]byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, point)))
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(manager.rgbManager.rgb11ScopeState().ReservationConflicts) != 0 {
		t.Fatal("reload must not preload a cached dispute")
	}
	state := account.ManagedState{
		Version: account.ManagedStateVersion, RootFingerprint: rootFP,
		Wallets: []account.ManagedWallet{
			syncTestWallet(rootFP, "Peer's healthy rename"),
			{Fingerprint: disputedFP, Deleted: true}, {Fingerprint: healthyFP, Deleted: true},
		},
	}
	encoded, err := account.SealManagedState(manager.accountSecret, accountID, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	observed, err := newDKVSAccountSignedRecordWithFreeLocal(root, entry.Key, encoded, dkvsindexer.RecordOptions{Seq: 2, IssueHeight: 10, TTL: 100})
	if err != nil || dkvsindexer.VerifyAccountRecordForClient(observed, dkvsindexer.RecordVerificationOptions{ExpectedKey: entry.Key, Height: 10}) != nil {
		t.Fatalf("fixture did not produce a valid remote account wallet record: %v", err)
	}
	payload, err := openAccountPayload(manager.accountSecret, accountID, manager.cfg.Chain, entry, observed.Value)
	if err != nil {
		t.Fatal(err)
	}
	defer zeroBytes(payload)
	local := &accountLocalKV{Version: 1, AccountID: accountID, Network: manager.cfg.Chain,
		Provider: entry.Provider, Scope: entry.Scope, Key: entry.Key, Codec: entry.Codec, Generation: 1}
	remote := &dkvsValue{Key: entry.Key, Value: observed.Value, Seq: observed.Seq, record: observed}
	err = manager.syncAccountImport(nil, nil, entry, AccountManagedDataCatalog{}, local, remote, remote.Value, payload, false)
	if !errors.Is(err, ErrRGB11ConflictNeedsReview) {
		t.Fatalf("authenticated remote deletion must ask for manual review, not discard RGB state: %v", err)
	}
	status, err := manager.readAccountLocal(accountID, entry.Provider, entry.Scope)
	if err != nil || status == nil || status.Restoring || !status.Conflict ||
		status.LastErrorCode != accountManualReviewRequired || !bytes.Equal(status.ConflictValue, observed.Value) {
		t.Fatalf("wallet update left a global restoring marker or lost the authenticated disputed payload: %v", err)
	}
	if manager.walletInfoMap[disputedID] == nil || manager.status.CurrentWallet != disputedID ||
		manager.walletInfoMap[rootID].Name != "Peer's healthy rename" || manager.walletInfoMap[healthyID] != nil {
		t.Fatal("a disputed wallet prevented synchronization of unrelated catalog changes, or was itself removed")
	}
	if actual, err := manager.db.Read([]byte(getWalletDBKey(healthyID))); !errors.Is(err, indexer.ErrKeyNotFound) || len(actual) != 0 {
		t.Fatalf("unrelated wallet deletion did not commit: %v", err)
	}
	for _, entry := range []struct{ key, want []byte }{{privateKey, before}, {commonKey, authority}} {
		if got, err := manager.db.Read(entry.key); err != nil || !bytes.Equal(got, entry.want) {
			t.Fatalf("catalog update rewrote disputed evidence: %v", err)
		}
	}
	for point, want := range leases {
		if got, err := manager.db.Read([]byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, point))); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("catalog update removed or rewrote exact signed input %s: %v", point, err)
		}
	}
	if evidence.broadcastCount != 0 {
		t.Fatal("catalog confirmation dispatched a transaction")
	}
}
