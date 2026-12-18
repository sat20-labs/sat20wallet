package wallet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
)

func TestRGBUIReadOnlyTransferActions(t *testing.T) {
	t.Run("manual-receipts", func(t *testing.T) {
		sender, recipient, asset, evidence, _ := newRGB11GenericSendFixture(t)
		invoice, err := recipient.CreateRGB11Invoice(RGB11InvoiceRequest{
			Mode: "witness", TransportMode: "out-of-band", ContractID: asset.ContractID,
			AmountRaw: "20000", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := sender.PrepareRGBTransfer(context.Background(), RGBSendRequest{
			Invoices: []string{invoice.Invoice}, FeeRate: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		view := readRGBUITransfer(t, sender, prepared.ID)
		for _, item := range []*RGBTransferView{prepared, view} {
			if item.NextAction != "provide_receipts" || item.BroadcastResultUnknown ||
				item.Status != "awaiting_receipts" || !item.NeedsReceipts ||
				!item.CanConfirm || !item.CanCancel || !item.CanExport {
				t.Fatal("manual transfer lost its original receipt and cancellation workflow")
			}
		}
		evidence.mu.Lock()
		defer evidence.mu.Unlock()
		if evidence.broadcastCount != 0 {
			t.Fatal("preparing or reading the transfer broadcast a transaction")
		}
	})

	t.Run("durable-broadcast-result", func(t *testing.T) {
		fixture := newRGB11DeliveredBroadcastFixture(t)
		sender, id := fixture.manager, fixture.transferIDs[0]
		before := readRGBUITransfer(t, sender, id)
		if before.NextAction != "resume_same_transfer" || before.BroadcastResultUnknown ||
			!before.CanConfirm || before.NeedsReceipts || before.CanCancel {
			t.Fatal("delivery without a broadcast attempt was reported as an unknown broadcast")
		}
		evidence := &controlledRGB11BroadcastEvidence{
			BitcoinEvidenceProvider: fixture.evidence, err: context.DeadlineExceeded,
		}
		runtime := sender.rgbManager
		runtime.evidence = evidence
		_, err := sender.ConfirmRGBTransfer(context.Background(), id, nil)
		if !errors.Is(err, ErrRGB11BroadcastResultUnknown) || evidence.calls() != 1 {
			t.Fatalf("expected one ambiguous broadcast through the existing transfer: %v", err)
		}
		after := readRGBUITransfer(t, sender, id)
		stored, err := runtime.projectionStore.LoadPendingTransfer(id)
		if err != nil || stored == nil || stored.State.Status != rgb11StatusBroadcastAttempted {
			t.Fatal("unknown result has no persistent broadcast intent")
		}
		if after.TxID != before.TxID || after.NextAction != "resume_same_transfer" ||
			!after.BroadcastResultUnknown || !after.CanConfirm || after.NeedsReceipts ||
			after.CanCancel || evidence.calls() != 1 || !rgb11TransferKeepsInputsLocked(&stored.State) {
			t.Fatal("reading the unknown result changed the transaction, protection or broadcast count")
		}
	})
}

func readRGBUITransfer(t *testing.T, manager *Manager, id string) *RGBTransferView {
	t.Helper()
	view, err := manager.GetRGBView()
	if err != nil {
		t.Fatal(err)
	}
	for i := range view.Transfers {
		if view.Transfers[i].ID == id {
			return &view.Transfers[i]
		}
	}
	t.Fatal("current RGB view omitted the original transfer ID")
	return nil
}

func TestRGBUIReadOnlyAssetList(t *testing.T) {
	// Deterministic fixture key, used only by the in-process wallet and indexer.
	key := NewInternalWalletWithMnemonic("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", "", &chaincfg.TestNet4Params)
	if key == nil {
		t.Fatal("initialize the isolated wallet fixture")
	}
	manager := newRGB11FlowManager(t, key, &rgb11FlowIndexer{}, &rgb11FlowEvidence{}, 95)
	runtime := manager.rgbManager
	scope := runtime.rgb11ScopeKey()
	assertState := func(t *testing.T, want string) {
		t.Helper()
		view, err := manager.GetRGBView()
		if err != nil {
			t.Fatal(err)
		}
		if view.AssetListState != want || len(view.Assets) != 0 || view.LockScope.WalletID != 95 {
			t.Fatalf("empty current scope: got %q want %q", view.AssetListState, want)
		}
	}
	assertState(t, "unknown")
	if _, err := runtime.publishedView(); !errors.Is(err, errL1ViewUnpublished) {
		t.Fatal("reading the asset list published its fallback")
	}
	published, err := runtime.localL1AssetView()
	if err != nil {
		t.Fatal(err)
	}
	assertState(t, "complete")

	for _, test := range []struct {
		name   string
		health rgb11ScopeBackupState
	}{
		{"cold-start", rgb11ScopeBackupState{coldStartup: rgb11ColdAwaitAccount}},
		{"cold-check", rgb11ScopeBackupState{ColdCarrierCheck: "syncing"}},
		{"partial", rgb11ScopeBackupState{ColdCarrierCheck: "partial"}},
		{"verification-error", rgb11ScopeBackupState{ColdCarrierCheck: "error"}},
		{"reorganizing", rgb11ScopeBackupState{ReconciliationState: "reorging"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) { *state = test.health })
			defer runtime.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) { *state = rgb11ScopeBackupState{} })
			assertState(t, "unknown")
		})
	}
	state, err := manager.GetRGB11State()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.rgbAssetListComplete(rgb11StorageScope(95, 1), state, published, nil) ||
		runtime.rgbAssetListComplete(scope, state, published, []RGBLockView{{Scope: "current", Damaged: true}}) ||
		runtime.rgbAssetListComplete(scope, state, published, []RGBLockView{{Scope: "current", VerificationPending: true}}) {
		t.Fatal("a different scope or a current carrier fault reported completeness")
	}
	if !runtime.rgbAssetListComplete(scope, state, published, []RGBLockView{{Scope: "unknown", Damaged: true}}) {
		t.Fatal("a lock without a current-scope association hid a complete asset list")
	}
	runtime.invalidateL1AssetView()
	assertState(t, "unknown")
}
