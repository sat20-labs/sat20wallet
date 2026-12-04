package wallet

import (
	"errors"
	"testing"
)

// A real issuance occupies an otherwise public-plain carrier. The Locker
// marker, not selection of a private account or opening its RGB store, is
// the indexed C2 frontier's authority for excluding that carrier.
func TestClosedWithdrawalCurrentFrontierUsesGlobalLocker(t *testing.T) {
	manager, _, imported, evidence, rpc := newRGB11GenericSendFixture(t)
	captured := manager.wallet.Clone()
	point := rgb11GenericFixtureSource(t, manager, imported)
	chainOnly, err := rpc.GetTxOutput(point)
	if err != nil || chainOnly == nil || len(chainOnly.Assets) != 0 {
		t.Fatalf("ordinary public chain fixture was altered: output=%v err=%v", chainOnly, err)
	}
	// Use the existing SDK captured-account composition route. Its projection
	// is produced by real IssueRGB11Asset above, not a mocked RGB receipt.
	scoped, err := manager.newScopedRGB11Manager(localRGB11Account{
		WalletID: captured.GetId(), AccountIndex: captured.GetSubAccount(), Address: captured.GetAddress(), Wallet: captured,
	})
	if err != nil {
		t.Fatal(err)
	}
	merged, err := scoped.getL1TxOutput(point)
	if err != nil || merged == nil || merged.GetAsset(&imported.AssetName).Sign() <= 0 {
		t.Fatalf("actual validated local RGB projection is unavailable: %v", err)
	}
	if _, err := scoped.Manager.indexedClosedWithdrawalFact(merged); err == nil {
		t.Fatal("channel fact verifier did not reject the real local RGB co-asset")
	}
	chains := &settlementChains{bitcoin: evidence}
	t.Run("without-opening-a-protocol-scope", func(t *testing.T) {
		publicOnly := &Manager{l1IndexerClient: manager.l1IndexerClient, utxoLockerL1: manager.utxoLockerL1}
		if err := publicOnly.validateIndexedWithdrawalCurrent(chains, chainOnly); err == nil {
			t.Fatal("public-only C2 frontier ignored a registered private carrier")
		}
	})
	t.Run("later-selection-does-not-change-captured-scope", func(t *testing.T) {
		oldWallet, oldAccount := manager.wallet, manager.status.CurrentAccount
		manager.wallet = captured.Clone()
		manager.wallet.SetSubAccount(captured.GetSubAccount() + 1)
		manager.status.CurrentAccount = manager.wallet.GetSubAccount()
		if err := manager.rgbManager.selectRGB11Scope(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			manager.wallet, manager.status.CurrentAccount = oldWallet, oldAccount
			if err := manager.rgbManager.selectRGB11Scope(); err != nil {
				t.Error(err)
			}
		}()
		selected, err := manager.getL1TxOutput(point)
		if selected != nil || !errors.Is(err, ErrL1AssetBalanceUnavailable) || !errors.Is(err, errL1CarrierUnverified) {
			t.Fatalf("new selection must not treat another account's protected RGB carrier as plain BTC: %v", err)
		}
		retained, err := scoped.getL1TxOutput(point)
		if err != nil || retained.GetAsset(&imported.AssetName).Sign() <= 0 {
			t.Fatalf("captured scope lost its actual RGB allocation after selection changed: %v", err)
		}
		if err := manager.validateIndexedWithdrawalCurrent(chains, chainOnly); err == nil {
			t.Fatal("changing selected account defeated the global carrier marker")
		}
	})
	t.Run("genuine-plain-fee-remains-accepted", func(t *testing.T) {
		if len(rpc.plain) < 2 {
			t.Fatal("ordinary fixture did not retain its separate plain fee output")
		}
		plain, err := rpc.GetTxOutput(rpc.plain[1].OutPoint)
		if err != nil {
			t.Fatal(err)
		}
		if err := manager.validateIndexedWithdrawalCurrent(chains, plain); err != nil {
			t.Fatalf("same-source plain fee positive control: %v", err)
		}
	})
	t.Run("no-protocol-fallback-for-unavailable-public-facts", func(t *testing.T) {
		retained := rpc.outputs[point]
		delete(rpc.outputs, point)
		defer func() { rpc.outputs[point] = retained }()
		if _, err := scoped.getL1TxOutput(point); err == nil {
			t.Fatal("SDK overlay replaced unavailable public facts with a projected holding")
		}
		if err := manager.validateIndexedWithdrawalCurrent(chains, chainOnly); err == nil {
			t.Fatal("CURRENT C2 frontier accepted unavailable public facts because a projection existed")
		}
	})
}
