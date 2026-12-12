package wallet

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func waitRGB11Reconciliation(t *testing.T, manager *Manager,
	condition func(running bool, attempts uint64) bool) {

	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	scope := manager.rgbManager.rgb11ScopeKey()
	var lastRunning bool
	var lastAttempts uint64
	for time.Now().Before(deadline) {
		manager.rgbManager.scopeStates.mu.RLock()
		item := manager.rgbManager.scopeStates.reconciliations[scope]
		running := item != nil && item.running
		var attempts uint64
		if item != nil {
			attempts = item.attempts
		}
		lastRunning, lastAttempts = running, attempts
		manager.rgbManager.scopeStates.mu.RUnlock()
		if condition(running, attempts) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	state, _ := manager.rgbManager.projectionStore.ListTransfers()
	t.Fatalf("timed out waiting for RGB11 chain reconciliation: running=%v attempts=%d transfers=%+v",
		lastRunning, lastAttempts, state)
}

func rgb11AssetAmount(assets indexer.TxAssets, name indexer.AssetName) uint64 {
	for index := range assets {
		if assets[index].Name == name {
			return assets[index].Amount.Value.Uint64()
		}
	}
	return 0
}

func exportRGB11RecoveryForTest(t *testing.T, manager *Manager) []byte {
	t.Helper()
	walletID, err := manager.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	full, _, err := manager.rgbManager.exportRGB11WalletSnapshot(walletID)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := rgb11wallet.RecoveryPackageFromSnapshot(full, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := rgb11wallet.EncodeRecoveryPackage(recovery)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func decodeRGB11RecoveryForTest(t *testing.T, encoded []byte) *RGB11WalletSnapshot {
	t.Helper()
	recovery, err := rgb11wallet.DecodeRecoveryPackage(encoded)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := recovery.WalletSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func importRGB11RecoveryForTest(t *testing.T, manager *Manager, encoded []byte) {
	t.Helper()
	snapshot := decodeRGB11RecoveryForTest(t, encoded)
	if err := manager.rgbManager.importRGB11WalletSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := manager.rgbManager.rebuildRGB11Locks(); err != nil {
		t.Fatal(err)
	}
}

type rgbOfflineMinedFixture struct {
	*rgb11AddressEvidence
	tip l1CarrierPoint
}

func (f *rgbOfflineMinedFixture) GetTip() (*rgb11wallet.BitcoinTip, error) {
	return &rgb11wallet.BitcoinTip{Height: f.tip.Height, BlockHash: f.tip.Hash}, nil
}

func TestRGB11AccountManagedRecoveryIncludesBroadcastObligationAfterRestart(t *testing.T) {
	previousChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = previousChain })
	senderWallet := NewInternalWalletWithMnemonic(
		"inflict resource march liquid pigeon salad ankle miracle badge twelve smart wire", "", &chaincfg.TestNet4Params,
	)
	recipientWallet := NewInternalWalletWithMnemonic(
		"comfort very add tuition senior run eight snap burst appear exile dutch", "", &chaincfg.TestNet4Params,
	)
	if senderWallet == nil || recipientWallet == nil {
		t.Fatal("create RGB11 reconciliation wallets")
	}
	senderScript, err := AddrToPkScript(senderWallet.GetAddress(), &chaincfg.TestNet4Params)
	if err != nil {
		t.Fatal(err)
	}

	evidenceBase := &rgb11FlowEvidence{
		utxos: make(map[string]*rgb11wallet.BitcoinUTXO),
		rawTx: make(map[string][]byte), spendingTx: make(map[string]string),
	}
	evidence := &rgb11AddressEvidence{
		rgb11FlowEvidence: evidenceBase,
		statuses:          make(map[string]*rgb11wallet.BitcoinTxStatus),
	}
	rpc := &rgb11FlowIndexer{outputs: make(map[string]*TxOutput)}
	for index := 0; index < 3; index++ {
		outpoint := seedRGB11FlowEvidenceUTXO(t, evidenceBase, senderScript, 100_000, byte(34+index))
		utxo := &rgb11wallet.BitcoinUTXO{
			OutPoint: outpoint, Value: 100_000, PkScript: append([]byte(nil), senderScript...), Confirmations: 6,
		}
		evidenceBase.utxos[outpoint] = utxo
		output := indexer.NewTxOutput(utxo.Value)
		output.UtxoId = indexer.ToUtxoId(1, index+1, 0)
		output.OutPointStr = outpoint
		output.OutValue.PkScript = append([]byte(nil), senderScript...)
		rpc.outputs[outpoint] = output
		rpc.plain = append(rpc.plain, &indexerwire.TxOutputInfo{
			OutPoint: outpoint, Value: utxo.Value, PkScript: append([]byte(nil), senderScript...),
		})
	}

	remote := newRGB11MemoryDKVSHTTP()
	client := newRGB11MessageNodeClient(remote)
	sender := newRGB11ActivatedFlowAccount(t, "inflict resource march liquid pigeon salad ankle miracle badge twelve smart wire", remote, client, evidence, rpc)
	recipient := newRGB11ActivatedFlowAccount(t, "comfort very add tuition senior run eight snap burst appear exile dutch", remote, client, evidence, rpc)
	if sender.wallet.GetAddress() != senderWallet.GetAddress() || recipient.wallet.GetAddress() != recipientWallet.GetAddress() {
		t.Fatal("activated fixture changed reconciliation wallets")
	}
	restored := newRGBColdDevice(t, sender, remote, evidence, rpc, coreE2ESenderMnemonic, "password")
	issued, err := sender.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "RECON", Name: "Reconciliation Fixture", Amounts: []uint64{10},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := recipient.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: issued.ContractID,
		AmountRaw: "5", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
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
	_, err = sender.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID})
	if err != nil {
		t.Fatal(err)
	}

	// Account management persists the complete closure needed to resume an
	// unsettled broadcast obligation. A new device imports it and rebuilds
	// locks/cache before chain reconciliation.
	sourceTransfers, err := sender.rgbManager.projectionStore.ListTransfers()
	if err != nil || len(sourceTransfers) != 1 || sourceTransfers[0].Status != "broadcast" {
		t.Fatalf("source broadcast obligation missing before recovery: count=%d err=%v", len(sourceTransfers), err)
	}
	sourcePending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil || !rgb11PendingHasWitness(sourcePending) {
		t.Fatalf("source broadcast is missing its signed witness: %v", err)
	}
	broadcastRecovery := exportRGB11RecoveryForTest(t, sender)
	sender.rgbManager.scopeStates.stopReconciliations()
	assertRGBColdEmpty(t, restored)
	restored.rgbManager.scopeStates.mu.Lock()
	restored.rgbManager.scopeStates.retryDelay = time.Hour
	restored.rgbManager.scopeStates.mu.Unlock()
	snapshot := decodeRGB11RecoveryForTest(t, broadcastRecovery)
	if err := restored.rgbManager.importSelectedRGB11AccountRecoverySnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	transfers, err := restored.rgbManager.projectionStore.ListTransfers()
	if err != nil || !reflect.DeepEqual(transfers, sourceTransfers) {
		t.Fatalf("account recovery did not preserve the broadcast obligation exactly: count=%d err=%v", len(transfers), err)
	}

	// Real miner evidence and local journals are enough for the existing
	// background settlement, even with the backup transport unavailable.
	restored.StopDKVSSync()
	restored.mutex.RLock()
	readyKey, accountID := restored.accountWriteScopeLocked(), restored.accountProfile.AccountID
	restored.mutex.RUnlock()
	restored.dkvs.markNotReady(readyKey)
	scope, err := restored.rgbManager.rgb11AccountManagedScopeID()
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.CheckAccountWrite(rgb11AccountManagedProviderID, scope); !errors.Is(err, ErrDKVSPathNotSynced) {
		t.Fatalf("fixture did not really close the normal DKVS write gate: %v", err)
	}
	before, err := restored.readAccountLocal(accountID, rgb11AccountManagedProviderID, scope)
	if err != nil || before == nil {
		t.Fatalf("read real RGB outbox generation: %+v %v", before, err)
	}
	pending, err := restored.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil || pending == nil || !bytes.Equal(pending.SignedTx, sourcePending.SignedTx) {
		t.Fatalf("account recovery changed the original signed broadcast before confirmation: %v", err)
	}
	evidence.mu.Lock()
	raw, broadcasts := bytes.Clone(evidence.broadcasted), evidence.broadcastCount
	evidence.mu.Unlock()
	if err := recordAcceptedRawSpend(evidence, rpc, pending, raw, prepared.TxID, senderScript); err != nil {
		t.Fatal(err)
	}
	// The scalar flow recorder's synthetic confirmations have no mined
	// height/hash. Give this recovery test an actual accepted block with
	// the exact signed witness. The client should need only its known send.
	parent := l1CarrierFixturePoint(79, "offline broadcast recovery parent")
	mined := wire.NewMsgTx(wire.TxVersion)
	if err := mined.Deserialize(bytes.NewReader(raw)); err != nil || mined.TxID() != prepared.TxID || !mined.HasWitness() {
		t.Fatalf("monitor fixture needs the exact signed transaction: %v", err)
	}
	block, _ := l1CarrierFixtureBlockWithTx(t, parent, mined, 61)
	evidence.setStatus(mined.TxID(), rgb11wallet.BitcoinTxStatus{TxID: mined.TxID(), Confirmed: true,
		Confirmations: 1, BlockHeight: block.Height, BlockHash: block.Hash})
	restored.rgbManager.evidence = &rgbOfflineMinedFixture{rgb11AddressEvidence: evidence, tip: block}
	point := issued.OutPoints[0]
	if !restored.utxoLockerL1.IsLocked(point) {
		t.Fatal("offline wallet lost the protected RGB input before confirmation")
	}
	account, err := restored.rgbManager.fixedRGB11ScopeAccount()
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := restored.newScopedRGB11Manager(account)
	if err != nil {
		t.Fatal(err)
	}
	needsRefresh, err := scoped.hasPendingRGB11ChainReconciliation()
	if err != nil || !needsRefresh {
		t.Fatalf("exact outgoing broadcast is not visible to the local worker: pending=%t err=%v", needsRefresh, err)
	}
	if _, err := runRGB11ManagedOperationWithManager(restored, context.Background(), rgb11ManagedOperationReconcile,
		func() (*rgb11Manager, error) { return scoped, nil },
		func(r *rgb11Manager) (bool, error) { return true, r.refreshRGB11OnHealthyTip(context.Background()) },
	); err != nil {
		t.Fatal(err)
	}
	// Outgoing sends retain their signed execution record in pending-,
	// including after settlement; transfer- belongs to the other record family.
	got, err := restored.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil || got == nil || got.State.Status != "settled" ||
		got.State.TransferID != prepared.State.TransferID || got.State.WitnessTxID != prepared.TxID ||
		!bytes.Equal(got.SignedTx, raw) {
		faults := scoped.rgb11ScopeState().ProofFaults
		t.Fatalf("offline local monitor did not settle its saved exact witness: pending=%+v isolated_faults=%d err=%v", got, len(faults), err)
	}
	if spent, _ := restored.utxoLockerL1.l1InputState(point); !spent || restored.utxoLockerL1.GetLockedUtxoList()[point] != nil {
		t.Fatal("the confirmed exact signed send did not retire its RGB input lock")
	}
	monitor := restored.newL1CarrierMonitor()
	if err := monitor.load(); err != nil || monitor.cursor != nil {
		t.Fatalf("client confirmation installed a raw-block cursor: %+v %v", monitor.cursor, err)
	}
	after, err := restored.readAccountLocal(accountID, rgb11AccountManagedProviderID, scope)
	if err != nil || after == nil || after.Generation <= before.Generation || after.Generation <= after.Confirmed {
		t.Fatalf("settlement lost the durable backup obligation: before=%+v after=%+v err=%v", before, after, err)
	}
	evidence.mu.Lock()
	gotBroadcasts := evidence.broadcastCount
	evidence.mu.Unlock()
	if gotBroadcasts != broadcasts {
		t.Fatal("offline local reconciliation sent a transaction")
	}
}
