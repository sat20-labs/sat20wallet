package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	btcbtcutil "github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/btcutil"
	stxscript "github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

func TestL1PublicManualLockScopeAndCustomLabel(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	m := f.manager
	point := f.outpoint
	a := m.GetWallet().GetAddress()
	if err := m.LockUtxo(a, point, "garbage owner guard"); err != nil {
		t.Fatal(err)
	}
	locker := NewUtxoLocker(m.db, m.l1IndexerClient, L1_NETWORK_BITCOIN)
	if err := locker.Init(); err != nil {
		t.Fatal(err)
	}
	lock := locker.GetLockedUtxoList()[point]
	if lock == nil || lock.ManualLabel != "garbage owner guard" || lock.Reason != common.UtxoLockManual ||
		lock.ManualL1Scope == "" || !locker.IsLocked(point) {
		t.Fatalf("public custom reason gained authority or did not survive reload: %+v", lock)
	}
	if err := m.SwitchAccount(1); err != nil {
		t.Fatal(err)
	}
	b := m.GetWallet().GetAddress()
	if err := m.UnlockUtxo(b, point); !errors.Is(err, ErrUtxoLockOwner) || !m.IsLocked(b, point) {
		t.Fatalf("another logical account removed the manual lock: %v", err)
	}
	if err := m.LockUtxo(b, point, "overwrite"); !errors.Is(err, ErrUtxoLockOwner) {
		t.Fatalf("another logical account acquired someone else's lock: %v", err)
	}
	if err := m.SwitchAccount(0); err != nil {
		t.Fatal(err)
	}
	if err := m.UnlockUtxo(a, point); err != nil || m.IsLocked(a, point) {
		t.Fatalf("original owner cannot remove its custom lock: %v", err)
	}
	for _, reason := range []string{common.UtxoLockManual, common.UtxoLockRGB, common.UtxoLockContractDeposit} {
		if err := m.utxoLockerL1.LockUtxo(point, reason); err != nil {
			t.Fatal(err)
		}
		if err := m.UnlockUtxo(a, point); !errors.Is(err, ErrUtxoLockOwner) {
			t.Fatalf("public unlock released legacy/protected %q: %v", reason, err)
		}
		if err := m.utxoLockerL1.UnlockUtxo(point); err != nil {
			t.Fatal(err)
		}
	}
}

type settingsBitcoinAcceptedProbe struct {
	IndexerRPCClient
	submit func(*btcwire.MsgTx) (string, error)
}

func (p *settingsBitcoinAcceptedProbe) BroadCastTx(tx *btcwire.MsgTx) (string, error) {
	return p.submit(tx)
}

func TestSettingsBTCPostAcceptProtectionSurvivesOptionalReadFailure(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		exact, optionalFault, cold, restore, two bool
	}{
		{"warm-exact", true, true, false, false, false},
		{"warm-mismatched-ack", false, false, false, false, false},
		{"warm-mismatched-ack-with-fault", false, true, false, false, false},
		{"cold-exact", true, true, true, false, false},
		{"cold-restored-carrier-without-protection-ids", true, true, true, true, false},
		{"warm-two-exact-actions", true, false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testSettingsBTCPostAcceptProtection(t, tc.exact, tc.optionalFault, tc.cold, tc.restore, tc.two)
		})
	}
}

func testSettingsBTCPostAcceptProtection(t *testing.T, exact, optionalFault, withColdLocker, restore, two bool) {
	t.Helper()
	f := newRGBFaultFixture(t, false)
	m := f.sender
	point := f.bPoint
	coin := f.rpc.outputs[point]
	output, err := btcwire.NewOutPointFromString(point)
	if err != nil || coin == nil || coin.Value() <= 1000 {
		t.Fatalf("fixture needs real owned RGB carrier: %v", err)
	}
	originalClient := m.l1IndexerClient
	database := &settingsOptionalReadDB{KVDB: m.db, prefix: m.utxoLockerL1.settingsOverridePrefix()}
	locker := NewUtxoLocker(database, originalClient, L1_NETWORK_BITCOIN)
	m.utxoLockerL1 = locker
	original := locker.GetLockedUtxoList()[point]
	if !isRGB11ExactCarrierMarker(original) {
		t.Fatalf("fixture needs the original proof-bound lock: %+v", original)
	}
	if restore {
		view, err := m.localL1AssetView(m.GetWallet().GetAddress())
		if err != nil || view == nil || view.carriers[point].binding == nil {
			t.Fatalf("the real scoped projection needs to supply the carrier identity: %v", err)
		}
		locker.mutex.Lock()
		err = locker.persistReservationChangesLocked(nil, []string{point})
		locker.mutex.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if err := locker.restoreRGB11CarrierMarkers(view); err != nil {
			t.Fatalf("genuine local restore did not rebuild the derived marker: %v", err)
		}
		original = locker.GetLockedUtxoList()[point]
		if !isRGB11ExactCarrierMarker(original) || len(original.RGB11ProtectionIDs) != 0 {
			t.Fatalf("restored original must be an authentic marker without allocation IDs: %+v", original)
		}
	}
	proofKey := []byte("rgb11-" + m.rgbManager.rgb11ScopeKey() + "-proof-" + point + "-" + f.b.AssetName.String())
	proof, err := m.db.Read(proofKey)
	if err != nil {
		t.Fatalf("read actual original RGB proof: %v", err)
	}
	seedOldRGBRelease(t, m, point)
	if err := locker.Reload(""); err != nil || locker.IsLocked(point) {
		t.Fatalf("the exact original release must be effective before live submission: %v", err)
	}

	unsigned := btcwire.NewMsgTx(2)
	unsigned.AddTxIn(btcwire.NewTxIn(output, nil, nil))
	unsigned.AddTxOut(btcwire.NewTxOut(coin.Value()-1000, coin.OutValue.PkScript))
	prev := txscript.NewMultiPrevOutFetcher(map[btcwire.OutPoint]*btcwire.TxOut{
		*output: btcwire.NewTxOut(coin.Value(), coin.OutValue.PkScript),
	})
	signed, err := SignTxWithWallet(m.GetWallet(), unsigned, prev)
	if err != nil || signed == nil || !signed.HasWitness() {
		t.Fatalf("the public broadcaster fixture must use an actual signed BTC transaction: %v", err)
	}

	if withColdLocker {
		locker = NewUtxoLocker(database, originalClient, L1_NETWORK_BITCOIN)
		m.utxoLockerL1 = locker // do not read Settings before raw submit
	}
	submissions := 0
	expectedTx := signed
	backend := &settingsBitcoinAcceptedProbe{IndexerRPCClient: originalClient, submit: func(got *btcwire.MsgTx) (string, error) {
		submissions++
		if got.TxHash() != expectedTx.TxHash() || got.WitnessHash() != expectedTx.WitnessHash() {
			t.Fatal("actual SDK submitted a different transaction or witness")
		}
		revision, err := EncodeToBytes(newUTXOLockRevision())
		if err != nil {
			t.Fatal(err)
		}
		if err := m.db.Write([]byte(GeLastLockTimeKey(L1_NETWORK_BITCOIN)), revision); err != nil {
			t.Fatal(err)
		}
		database.fail = optionalFault
		if !exact {
			return strings.Repeat("7", 64), nil
		}
		return got.TxID(), nil
	}}
	manager := NewIndexerRPCClientMgr()
	manager.SetMaster(backend)
	m.l1IndexerClient = manager
	before := NOT_SEND_TX
	NOT_SEND_TX = false
	t.Cleanup(func() {
		NOT_SEND_TX = before
		m.l1IndexerClient = originalClient
	})
	if _, err := m.BroadcastTx(signed); err != nil || submissions != 1 ||
		(database.failures == 1) != optionalFault || locker.IsLocked(point) != (exact || optionalFault) {
		t.Fatalf("post-broadcast custody did not match the expected exact acknowledgement/read fault: %v", err)
	}
	database.fail = false
	if two {
		second := unsigned.Copy()
		second.LockTime = 2
		expectedTx, err = SignTxWithWallet(m.GetWallet(), second, prev)
		if err != nil || expectedTx == nil || expectedTx.TxHash() == signed.TxHash() {
			t.Fatalf("the second SDK submit should be a new verified signed transaction: %v", err)
		}
		if id, err := m.BroadcastTx(expectedTx); err != nil || id != expectedTx.TxID() || submissions != 2 {
			t.Fatalf("the second actual SDK acknowledgement did not match: %s %v", id, err)
		}
	}
	cold := NewUtxoLocker(database, originalClient, L1_NETWORK_BITCOIN)
	if err := cold.Init(); err != nil || cold.IsLocked(point) != exact || !cold.IsLocked(f.aPoint) {
		t.Fatalf("cold lock must depend on exact acknowledgement and preserve unrelated A: %v", err)
	}
	row := cold.GetLockedUtxoList()[point]
	if settingsUTXORowIdentity(row, false) != settingsUTXORowIdentity(original, false) {
		t.Fatalf("a post-accept path rewrote the underlying row: %+v", row)
	}
	if exact {
		key := bitcoinSettingsAcceptedInputKey(point, signed.TxID())
		if _, ok := cold.protectedSources[key][point]; !ok || !cold.protectedInputActive(point) {
			t.Fatal("exact acknowledgement was not stored as an independent spend-aware claim")
		}
	}
	if two {
		newKey := bitcoinSettingsAcceptedInputKey(point, expectedTx.TxID())
		if _, ok := cold.protectedSources[newKey][point]; !ok || cold.protectedInputs[point] != 2 {
			t.Fatal("two accepted warm actions did not each retain their own exact claim")
		}
		if err := cold.UnlockUtxosWithTx(signed); err != nil || !cold.IsLocked(point) || cold.protectedInputs[point] != 1 {
			t.Fatalf("canceling the earlier accepted action removed later accepted custody: %v", err)
		}
		if err := cold.UnlockUtxosWithTx(expectedTx); err != nil || cold.IsLocked(point) {
			t.Fatalf("only the exact last cancellation should expose the prior explicit release: %v", err)
		}
	}
	if exact && withColdLocker {
		other := unsigned.Copy()
		other.LockTime = 1
		different, err := SignTxWithWallet(m.GetWallet(), other, prev)
		if err != nil || different.TxID() == signed.TxID() {
			t.Fatalf("fixture must have a distinct signed Bitcoin operation: %v", err)
		}
		if err := cold.UnlockUtxosWithTx(different); err != nil || !cold.protectedInputActive(point) {
			t.Fatalf("another action canceled the cold accepted claim: %v", err)
		}
		points, err := cold.checkBitcoinBlock([]*btcbtcutil.Tx{btcbtcutil.NewTx(signed)}, 42)
		if _, carrier := points[point]; err != nil || !carrier || cold.protectedInputActive(point) || cold.protectedSpent[point] != 42 {
			t.Fatalf("actual block path did not observe both the original carrier and the cold accepted claim: %v", err)
		}
		if err := cold.rewindConfirmedInputs(41); err != nil || !cold.protectedInputActive(point) || !cold.IsLocked(point) {
			t.Fatalf("verified rewind did not restore the pending exact claim: %v", err)
		}
		const independent = "fixture-other-protected-module"
		if err := cold.putWithProtectedInputs([]byte(independent), []byte("other operation"), map[string]struct{}{point: {}}); err != nil {
			t.Fatal(err)
		}
		if err := cold.UnlockUtxosWithTx(signed); err != nil || !cold.IsLocked(point) || cold.protectedInputs[point] != 1 {
			t.Fatalf("exact cancellation removed another module layer or retained its own: %v", err)
		}
		if err := cold.deleteWithProtectedInputs([]byte(independent)); err != nil || cold.IsLocked(point) {
			t.Fatalf("the prior explicit release should still apply after cancel: %v", err)
		}
	}
	still, err := m.db.Read(proofKey)
	if err != nil || !bytes.Equal(still, proof) {
		t.Fatalf("post-accept protection rewrote the exact RGB proof: %v", err)
	}
}

type settingsUnknownBitcoinBroadcastProbe struct {
	IndexerRPCClient
	signed           *btcwire.MsgTx
	submits, lookups int
}

func (p *settingsUnknownBitcoinBroadcastProbe) BroadCastTxs(txs []*btcwire.MsgTx) error {
	p.submits++
	if len(txs) != 1 || txs[0].TxHash() != p.signed.TxHash() || txs[0].WitnessHash() != p.signed.WitnessHash() {
		return errors.New("submitted unexpected transaction")
	}
	return errors.New("timeout after submitting signed transaction")
}

func (p *settingsUnknownBitcoinBroadcastProbe) GetRawTx(id string) (string, error) {
	p.lookups++
	if id != p.signed.TxID() {
		return "", errors.New("looked up unexpected transaction")
	}
	return "", indexer.ErrKeyNotFound
}

func TestUncertainBitcoinChannelDispatchPreservesExistingSettingsAndRGBLocks(t *testing.T) {
	f := newRGBFaultFixture(t, false)
	m := f.sender
	locker := m.utxoLockerL1
	fee := f.rpc.plain[len(f.rpc.plain)-1].OutPoint
	oldClient, oldSend := m.l1IndexerClient, NOT_SEND_TX
	NOT_SEND_TX = false
	t.Cleanup(func() { m.l1IndexerClient, NOT_SEND_TX = oldClient, oldSend })
	keys := [][]byte{
		[]byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, f.aPoint)),
		[]byte(GetLockedUtxoKey(L1_NETWORK_BITCOIN, f.bPoint)),
		[]byte("rgb11-" + m.rgbManager.rgb11ScopeKey() + "-proof-" + f.aPoint + "-" + f.a.AssetName.String()),
		[]byte("rgb11-" + m.rgbManager.rgb11ScopeKey() + "-proof-" + f.bPoint + "-" + f.b.AssetName.String()),
	}
	saved := make([][]byte, len(keys))
	for i, key := range keys {
		var err error
		saved[i], err = m.db.Read(key)
		if err != nil {
			t.Fatal(err)
		}
	}
	seedOldRGBRelease(t, m, f.bPoint)
	if locker.IsLocked(f.bPoint) ||
		!locker.IsLocked(f.aPoint) || locker.IsLocked(fee) {
		t.Fatal("fixture must contain an old released carrier, a currently locked carrier and a vacant fee coin")
	}

	tx := btcwire.NewMsgTx(2)
	prev := txscript.NewMultiPrevOutFetcher(nil)
	var value int64
	for _, point := range []string{f.aPoint, f.bPoint, fee} {
		ref, err := btcwire.NewOutPointFromString(point)
		coin := f.rpc.outputs[point]
		if err != nil || coin == nil {
			t.Fatalf("cannot sign the wallet-owned fixture input: %v", err)
		}
		tx.AddTxIn(btcwire.NewTxIn(ref, nil, nil))
		prev.AddPrevOut(*ref, btcwire.NewTxOut(coin.Value(), coin.OutValue.PkScript))
		value += coin.Value()
	}
	tx.AddTxOut(btcwire.NewTxOut(value-1000, f.rpc.outputs[fee].OutValue.PkScript))
	signed, err := SignTxWithWallet(m.GetWallet(), tx, prev)
	if err != nil || signed == nil || !signed.HasWitness() {
		t.Fatalf("build genuine signed transaction using the tested points: %v", err)
	}
	probe := &settingsUnknownBitcoinBroadcastProbe{IndexerRPCClient: oldClient, signed: signed}
	indexes := NewIndexerRPCClientMgr()
	indexes.SetMaster(probe)
	m.l1IndexerClient = indexes
	accepted, err := m.BroadcastTxsIrreversibleL1Context(context.Background(), []*btcwire.MsgTx{signed}, "fixture channel dispatch")
	if accepted || err != nil || probe.submits != 1 || probe.lookups != 1 {
		t.Fatalf("did not reach actual uncertain/invisible dispatch, accepted=%t submits=%d lookups=%d: %v",
			accepted, probe.submits, probe.lookups, err)
	}
	for i, key := range keys {
		got, err := m.db.Read(key)
		if err != nil || !bytes.Equal(got, saved[i]) {
			t.Fatalf("uncertain dispatch modified existing RGB row or proof %d: %v", i, err)
		}
	}
	locks := locker.GetLockedUtxoList()
	if locker.IsLocked(f.bPoint) || !locker.IsLocked(f.aPoint) || !locker.IsLocked(fee) {
		t.Fatal("uncertain dispatch hid an existing release, weakened current custody or failed to reserve the vacant coin")
	}
	row := locks[fee]
	if row == nil || row.Reason != common.UtxoLockBroadcasted || row.ModuleActionID != "" || row.ModuleScope != "" ||
		locker.protectedInputActive(fee) || locker.protectedInputActive(f.aPoint) || locker.protectedInputActive(f.bPoint) {
		t.Fatalf("uncertain dispatch granted identity or scope instead of a legacy anonymous vacant guard: %+v", row)
	}
}

func TestSatsNetModuleStillReleasesItsOwnLocksOnTerminalObservation(t *testing.T) {
	database := NewKVDB(t.TempDir())
	if database == nil {
		t.Fatal("create local lock store")
	}
	defer database.Close()
	locker := NewUtxoLocker(database, nil, L2_NETWORK_SATOSHI)
	first, err := wire.NewOutPointFromString(strings.Repeat("1", 64) + ":0")
	if err != nil {
		t.Fatal(err)
	}
	unknown, err := wire.NewOutPointFromString(strings.Repeat("2", 64) + ":1")
	if err != nil {
		t.Fatal(err)
	}
	completed := wire.NewMsgTx(wire.TxVersion)
	completed.AddTxIn(wire.NewTxIn(first, nil, nil))
	awaiting := wire.NewMsgTx(wire.TxVersion)
	awaiting.AddTxIn(wire.NewTxIn(unknown, nil, nil))
	if err := locker.LockUtxosWithTx_SatsNet(completed); err != nil {
		t.Fatal(err)
	}
	if err := locker.LockUtxosWithTx_SatsNet(awaiting); err != nil {
		t.Fatal(err)
	}
	locker.CheckBlock_SatsNet([]*btcutil.Tx{btcutil.NewTx(completed)})
	if locker.IsLocked(first.String()) || !locker.IsLocked(unknown.String()) {
		t.Fatal("real terminal observation must clean only the owner's completed inputs")
	}
}

// The post-acceptance cases exercise snapshots that already have a suppression
// row and an intact RGB carrier, the original source of their race assertions.
func seedOldRGBRelease(t *testing.T, m *Manager, point string) {
	t.Helper()
	locker := m.utxoLockerL1
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		t.Fatal(err)
	}
	row := locker.lockmap[point]
	if !isRGB11ExactCarrierMarker(row) {
		t.Fatal("previous release needs a genuine RGB carrier")
	}
	prior, err := EncodeToBytes(row)
	if err != nil {
		t.Fatal(err)
	}
	if err := locker.writeSettingsUTXOOverride(point, "", row, settingsUTXOOverride{
		Scope: m.localAccountScopeForWallet(m.wallet).ID(), Reason: row.Reason,
		Incarnation: settingsUTXORowIdentity(row, true), ReleasedAt: time.Now().Unix(), Prior: prior,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsRGBRejectsBadProof(t *testing.T) {
	for _, damage := range []string{"output", "receipt"} {
		t.Run(damage, func(t *testing.T) { testSettingsRGBReleaseDamagedProof(t, damage) })
	}
}

func testSettingsRGBReleaseDamagedProof(t *testing.T, damage string) {
	t.Helper()
	f := newRGBFaultFixture(t, false)
	m := f.sender
	key, _, damaged := f.breakB(t, damage)
	m.rgbManager.invalidateL1AssetView()
	a := m.GetWallet().GetAddress()
	if err := m.UnlockUtxo(a, f.bPoint); !errors.Is(err, ErrUtxoLockOwner) {
		t.Fatalf("public API bypassed Settings: %v", err)
	}
	const independent = "other-durable-operation"
	if err := m.utxoLockerL1.putWithProtectedInputs([]byte(independent), []byte("fixture"),
		map[string]struct{}{f.bPoint: {}}); err != nil {
		t.Fatal(err)
	}
	if review, err := m.PrepareSettingsUTXORelease("btc", f.bPoint); !errors.Is(err, ErrUtxoLockOwner) || review != nil ||
		!m.IsLocked(a, f.bPoint) {
		t.Fatalf("Settings authorized a damaged and independently protected point: %+v %v", review, err)
	}
	if err := m.utxoLockerL1.deleteWithProtectedInputs([]byte(independent)); err != nil {
		t.Fatal(err)
	}
	if review, err := m.PrepareSettingsUTXORelease("btc", f.bPoint); err == nil || review != nil {
		t.Fatalf("Settings authorized the damaged point: %+v %v", review, err)
	}
	if err := m.restoreLocalRGB11CarrierLocks(m.localRGB11Accounts()); err != nil {
		t.Fatal(err)
	}
	cold := NewUtxoLocker(m.db, m.l1IndexerClient, L1_NETWORK_BITCOIN)
	if err := cold.Init(); err != nil {
		t.Fatal(err)
	}
	if !cold.IsLocked(f.bPoint) || !cold.IsLocked(f.aPoint) {
		t.Fatal("damaged or unrelated healthy point lost protection")
	}
	unchanged, err := m.db.Read([]byte(key))
	if err != nil || !bytes.Equal(unchanged, damaged) {
		t.Fatalf("Settings changed diagnostic RGB data: %v", err)
	}
}

func TestSettingsRGBDetach(t *testing.T) {
	f := newRGBFaultFixture(t, false)
	m := f.sender
	one, err := m.PrepareSettingsUTXORelease("btc", f.aPoint)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SwitchAccount(1); err != nil {
		t.Fatal(err)
	}
	if err := m.SwitchAccount(0); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmSettingsUTXORelease(one.Token, true); !errors.Is(err, ErrUtxoLockOwner) {
		t.Fatalf("A→B→A restored a stale Settings challenge: %v", err)
	}
	review := func() string {
		t.Helper()
		challenge, err := m.PrepareSettingsUTXORelease("btc", f.aPoint)
		if err != nil || !challenge.DiscardRGB {
			t.Fatalf("missing exact RGB loss challenge: %+v %v", challenge, err)
		}
		return challenge.Token
	}
	scope := m.localAccountScopeForWallet(m.wallet).ID()
	account := m.accountProfile.AccountID
	oldKey, oldSeq := settingsRGBBackup(t, m, scope, f.aPoint, f.bPoint, true)
	before, err := m.readAccountLocal(account, rgb11AccountManagedProviderID, scope)
	if err != nil || before == nil {
		t.Fatalf("missing previous RGB backup generation: %v", err)
	}
	token := review()
	m.ClearSettingsUTXORelease()
	if err := m.ConfirmSettingsUTXORelease(token, true); !errors.Is(err, ErrUtxoLockOwner) || !m.IsLocked("", f.aPoint) {
		t.Fatalf("canceled review changed custody: %v", err)
	}
	if err := m.ConfirmSettingsUTXORelease(review()); !errors.Is(err, ErrUtxoLockOwner) || !m.IsLocked("", f.aPoint) {
		t.Fatalf("confirmation without explicit RGB consent changed custody: %v", err)
	}
	token = review()
	const independent = "settings-rgb-other-custody"
	if err := m.utxoLockerL1.putWithProtectedInputs([]byte(independent), []byte("fixture"), map[string]struct{}{f.aPoint: {}}); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmSettingsUTXORelease(token, true); !errors.Is(err, ErrUtxoLockOwner) || !m.IsLocked("", f.aPoint) {
		t.Fatalf("confirmation removed newly acquired independent protection: %v", err)
	}
	if err := m.utxoLockerL1.deleteWithProtectedInputs([]byte(independent)); err != nil {
		t.Fatal(err)
	}
	store := m.rgbManager.projectionStore
	oldProof, err := store.LoadProof(f.aPoint, f.a.AssetName)
	if err != nil {
		t.Fatal(err)
	}
	token = review()
	if err := m.ConfirmSettingsUTXORelease(token, true); err != nil || m.IsLocked("", f.aPoint) {
		t.Fatalf("exact confirmed detach failed: %v", err)
	}
	if err := m.ConfirmSettingsUTXORelease(token, true); !errors.Is(err, ErrUtxoLockOwner) {
		t.Fatal("confirmation token was reused")
	}
	after, err := m.readAccountLocal(account, rgb11AccountManagedProviderID, scope)
	if err != nil || after == nil || after.Generation <= before.Generation {
		t.Fatalf("confirmed detach did not mark the exact managed scope dirty: %v", err)
	}
	if _, err := store.LoadOutput(f.aPoint); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("released carrier kept an active projection: %v", err)
	}
	if _, err := store.LoadProof(f.aPoint, f.a.AssetName); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("released carrier kept an active proof: %v", err)
	}
	if _, err := store.LoadValidationReceipt(oldProof.ConsignmentHash); err != nil {
		t.Fatalf("detach removed the immutable validation history: %v", err)
	}
	assertRGBDetachBackup(t, m, f.aPoint, f.bPoint)
	newKey, newSeq := settingsRGBBackup(t, m, scope, f.aPoint, f.bPoint, false)
	if newKey != oldKey || newSeq <= oldSeq {
		t.Fatal("detaching one carrier did not publish a newer backup for the same module key")
	}
	if err := m.restoreLocalRGB11CarrierLocks(m.localRGB11Accounts()); err != nil {
		t.Fatal(err)
	}
	cold := NewUtxoLocker(m.db, m.l1IndexerClient, L1_NETWORK_BITCOIN)
	if err := cold.Init(); err != nil {
		t.Fatal(err)
	}
	state, err := m.GetRGB11State()
	if err != nil || state == nil || cold.IsLocked(f.aPoint) || !cold.IsLocked(f.bPoint) ||
		rgbFaultHasAsset(state.AvailableAssets, f.a.AssetName) || !rgbFaultHasAsset(state.AvailableAssets, f.b.AssetName) {
		t.Fatalf("released RGB or the unrelated holding changed after startup restoration: %v", err)
	}
	f.evidence.mu.Lock()
	sends := f.evidence.broadcastCount
	f.evidence.mu.Unlock()
	if sends != 0 {
		t.Fatalf("Settings broadcast %d transactions", sends)
	}
	allocations, err := rgb11IssueAllocations([]string{f.aPoint}, []uint64{11})
	if err != nil {
		t.Fatal(err)
	}
	next, err := issuance.Issue(issuance.Spec{Kind: schemas.NIA, Network: rgb11IssuanceNetwork(GetChainParam()),
		Ticker: "NEWLOCK", Name: "Independent assignment after release", Allocations: allocations, Timestamp: 1_700_000_456})
	if err != nil {
		t.Fatal(err)
	}
	projected, err := m.ImportRGB11Contract(context.Background(), []byte(next.Armor))
	if err != nil || projected == nil || projected.Projected != 1 || !m.IsLocked("", f.aPoint) {
		t.Fatalf("an actual new assignment inherited the old release: %+v %v", projected, err)
	}
	if _, err := m.PrepareSettingsUTXORelease("btc", strings.Repeat("e", 64)+":0"); !errors.Is(err, ErrUtxoLockOwner) {
		t.Fatalf("unknown outpoint acquired lock authority: %v", err)
	}
}

// Read the normal ACK and independently confirm its ciphertext at the
// existing account test backend. Both calls use the same module key.
func settingsRGBBackup(t *testing.T, m *Manager, scope, target, retained string, keepTarget bool) (string, uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := m.SyncAccountManagementState(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.WaitAccountBackup(ctx, rgb11AccountManagedProviderID, scope); err != nil {
		t.Fatal(err)
	}
	row := accountTestRow(t, m, rgb11AccountManagedProviderID, scope)
	store, err := m.accountDKVSStore()
	if err != nil {
		t.Fatal(err)
	}
	confirmed, err := store.GetAuthoritative(row.Key)
	if err != nil || confirmed == nil || row.Baseline == nil || row.Baseline.Seq != confirmed.Seq ||
		confirmed.Key != row.Key || !bytes.Equal(row.Baseline.Value, confirmed.Value) {
		t.Fatalf("the ACK does not match the authoritative module version: %v", err)
	}
	payloads, err := accountTestPayloads(m, rgb11AccountManagedProviderID)
	if err != nil {
		t.Fatal(err)
	}
	payload := payloads[scope].Payload
	defer zeroBytes(payload)
	material, err := rgb11wallet.DecodeRecoveryPackage(payload)
	if err != nil {
		t.Fatal(err)
	}
	targetOutput, targetProof, retainedOutput := false, false, false
	for _, record := range material.ProjectionRecords {
		targetOutput = targetOutput || record.Key == "output-"+target
		targetProof = targetProof || strings.HasPrefix(record.Key, "proof-"+target+"-")
		retainedOutput = retainedOutput || record.Key == "output-"+retained
	}
	if targetOutput != keepTarget || targetProof != keepTarget || !retainedOutput {
		t.Fatal("the confirmed backup has the wrong carrier bindings")
	}
	return confirmed.Key, confirmed.Seq
}

func TestSettingsRGBDetachChange(t *testing.T) {
	f := newRGBFaultFixture(t, false)
	m := f.sender
	settled := settleSettingsRGBSend(t, f, f.recipient)
	points := rgb11PendingChangeOutpoints(settled)
	if len(points) != 1 {
		t.Fatalf("expected a single real RGB change carrier: %v", points)
	}
	point := points[0]
	review, err := m.PrepareSettingsUTXORelease("btc", point)
	if err != nil || !review.DiscardRGB {
		t.Fatalf("could not review exact settled change: %v", err)
	}
	if err := m.ConfirmSettingsUTXORelease(review.Token, true); err != nil {
		t.Fatal(err)
	}
	cold := reopenRGB11SpentHistory(t, m, f.rpc, m.rgbManager.evidence)
	if err := cold.restoreLocalRGB11CarrierLocks(cold.localRGB11Accounts()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RefreshRGB11State(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cold.utxoLockerL1.IsLocked(point) || m.utxoLockerL1.IsLocked(point) || !m.utxoLockerL1.IsLocked(f.bPoint) {
		t.Fatal("cold start or refresh recreated released change, or changed the unrelated carrier")
	}
	after, err := m.rgbManager.projectionStore.LoadPendingTransfer(settled.State.TransferID)
	if err != nil || after.State.Status != "settled" || len(rgb11PendingChangeOutpoints(after)) != 0 ||
		!bytes.Equal(after.SignedTx, settled.SignedTx) || !bytes.Equal(after.SignedPSBT, settled.SignedPSBT) ||
		after.LocalObjectHash != settled.LocalObjectHash || after.RecipientObjectHash != settled.RecipientObjectHash ||
		!equalRGB11StringSet(after.State.OutputOutPoints, settled.State.OutputOutPoints) {
		t.Fatalf("detach changed the original signed journal or left its replay binding: %v", err)
	}
	assertRGBDetachBackup(t, m, point, f.bPoint)
	f.evidence.mu.Lock()
	sends := f.evidence.broadcastCount
	f.evidence.mu.Unlock()
	if sends != 1 {
		t.Fatalf("expected only the original normal send, got %d broadcasts", sends)
	}
}

func TestSettingsRGBDetachReceive(t *testing.T) {
	f := newRGBFaultFixture(t, false)
	m := f.sender
	// A normal self-payment has both histories in this scope, but the
	// recipient output is distinct from the actual sender change.
	sent := settleSettingsRGBSend(t, f, m)
	id := sent.State.TransferID
	point := fmt.Sprintf("%s:%d", sent.State.WitnessTxID, sent.State.RecipientVout)
	changes := rgb11PendingChangeOutpoints(sent)
	if len(changes) != 1 || point == changes[0] {
		t.Fatal("fixture needs distinct recipient and change outputs")
	}
	store := m.rgbManager.projectionStore
	before, err := store.LoadTransferState(id)
	if err != nil || before.Direction != "receive" || before.Status != "settled" || len(before.OutputOutPoints) != 1 ||
		before.OutputOutPoints[0] != point || !m.IsLocked("", point) {
		t.Fatalf("fixture did not settle the exact self-receipt: %v", err)
	}
	proof, err := store.LoadProof(point, f.a.AssetName)
	if err != nil || proof.CarrierBinding == nil || proof.CarrierBinding.DerivationIndex == m.wallet.GetSubAccount() ||
		proof.ConsignmentHash != before.ConsignmentHash || !rgb11ProofIsAvailable(proof, nil) {
		t.Fatalf("fixture needs the confirmed allocation at a derived receive key: %v", err)
	}
	review, err := m.PrepareSettingsUTXORelease("btc", point)
	if err != nil || !review.DiscardRGB {
		t.Fatalf("could not review exact settled receipt: %v", err)
	}
	m.ClearSettingsUTXORelease()
	if err := m.ConfirmSettingsUTXORelease(review.Token, true); !errors.Is(err, ErrUtxoLockOwner) || !m.IsLocked("", point) {
		t.Fatalf("cancelling the receipt review changed custody: %v", err)
	}
	if _, err := store.LoadProof(point, f.a.AssetName); err != nil {
		t.Fatalf("cancelling the receipt review removed the proof: %v", err)
	}
	review, err = m.PrepareSettingsUTXORelease("btc", point)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmSettingsUTXORelease(review.Token, true); err != nil {
		t.Fatal(err)
	}
	cold := reopenRGB11SpentHistory(t, m, f.rpc, m.rgbManager.evidence)
	if err := cold.restoreLocalRGB11CarrierLocks(cold.localRGB11Accounts()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RefreshRGB11State(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cold.utxoLockerL1.IsLocked(point) || m.utxoLockerL1.IsLocked(point) ||
		!m.utxoLockerL1.IsLocked(changes[0]) || !m.utxoLockerL1.IsLocked(f.bPoint) {
		t.Fatal("cold start or refresh changed the detached receipt or the retained carriers")
	}
	after, err := store.LoadTransferState(id)
	if err != nil || after.Status != "settled" || before.ConsignmentHash != after.ConsignmentHash ||
		before.ReceiveRequestID != after.ReceiveRequestID || before.WitnessTxID != after.WitnessTxID {
		t.Fatalf("detach changed settled receive history: %v", err)
	}
	if _, err := store.LoadValidationReceipt(proof.ConsignmentHash); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadReceiveKey(proof.CarrierBinding.ActualPkScript); err != nil {
		t.Fatal(err)
	}
	if _, err := m.rgbManager.engine.LoadReceive(before.ReceiveRequestID); err != nil {
		t.Fatal(err)
	}
	assertRGBDetachBackup(t, m, point, changes[0])
	f.evidence.mu.Lock()
	sends := f.evidence.broadcastCount
	f.evidence.mu.Unlock()
	if sends != 1 {
		t.Fatalf("expected only the original self-payment, got %d broadcasts", sends)
	}
}

func settleSettingsRGBSend(t *testing.T, f *rgbFaultFixture, receiver *Manager) *rgb11wallet.PendingTransfer {
	t.Helper()
	m, ctx := f.sender, context.Background()
	invoice, err := receiver.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: f.a.ContractID,
		AmountRaw: "20000", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := m.PrepareRGB11Transfer(ctx, RGB11SendRequest{
		Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.PrepareRGB11Consignment(ctx, invoice.RequestID, []byte(prepared.RecipientConsignment)); err != nil {
		t.Fatal(err)
	}
	id := prepared.State.TransferID
	txid, err := m.BroadcastRGB11OutOfBand([]string{id})
	if err != nil || txid != prepared.TxID {
		t.Fatalf("broadcast exact normal send: %v", err)
	}
	store := m.rgbManager.projectionStore
	sent, err := store.LoadPendingTransfer(id)
	if err != nil {
		t.Fatal(err)
	}
	var tx btcwire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(sent.SignedTx)); err != nil || !tx.HasWitness() || tx.TxID() != txid {
		t.Fatalf("fixture did not produce the signed Bitcoin witness: %v", err)
	}
	script, err := AddrToPkScript(m.wallet.GetAddress(), GetChainParam())
	if err != nil {
		t.Fatal(err)
	}
	if err := recordAcceptedRawSpend(f.evidence, f.rpc, sent, sent.SignedTx, txid, script); err != nil {
		t.Fatal(err)
	}
	block, _ := l1CarrierFixtureBlockWithTx(t, l1CarrierFixturePoint(5, "RGB Settings change parent"), &tx, 61)
	f.evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{
		TxID: txid, Confirmed: true, Confirmations: 1, BlockHeight: block.Height, BlockHash: block.Hash,
	})
	mined := &rgbOfflineMinedFixture{rgb11AddressEvidence: f.evidence, tip: block}
	m.rgbManager.evidence = mined
	receiver.rgbManager.evidence = mined
	if _, err := receiver.AcceptRGB11Consignment(ctx, invoice.RequestID, []byte(prepared.RecipientConsignment)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RefreshRGB11State(ctx); err != nil {
		t.Fatal(err)
	}
	settled, err := store.LoadPendingTransfer(id)
	if err != nil || settled.State.Status != "settled" {
		t.Fatalf("normal change was not durably settled: %v", err)
	}
	return settled
}

func assertRGBDetachBackup(t *testing.T, m *Manager, removed, retained string) {
	t.Helper()
	id, err := m.rgbManager.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _, err := m.rgbManager.exportRGB11WalletSnapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	backup, err := rgb11wallet.RecoveryPackageFromSnapshot(snapshot, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	kept := false
	for _, row := range backup.ProjectionRecords {
		if row.Key == "output-"+removed || strings.HasPrefix(row.Key, "proof-"+removed+"-") {
			t.Fatalf("updated backup still contains detached carrier %s", removed)
		}
		kept = kept || row.Key == "output-"+retained
	}
	if !kept {
		t.Fatal("updated backup omitted the unrelated carrier")
	}
}

type settingsL2Indexer struct {
	IndexerRPCClient
	owner        string
	coin         *indexerwire.TxOutputInfo
	reads, sends int
	afterAccept  func(*wire.MsgTx)
	alternateID  *string
	existing     []string
	existingErr  error
	info         map[string]*indexerwire.TxSimpleInfo
	infoErrors   map[string]error
	infoReads    map[string]int
	infoWire     map[string][]byte
}

func (f *settingsL2Indexer) GetUtxoListWithTicker(address string, name *indexer.AssetName) []*indexerwire.TxOutputInfo {
	f.reads++
	if address != f.owner || !indexer.IsPlainAsset(name) {
		return nil
	}
	return []*indexerwire.TxOutputInfo{f.coin}
}

func (f *settingsL2Indexer) BroadCastTx_SatsNet(tx *wire.MsgTx) (string, error) {
	f.sends++
	if f.afterAccept != nil {
		f.afterAccept(tx)
	}
	if f.alternateID != nil {
		return *f.alternateID, nil
	}
	return tx.TxID(), nil
}

func (f *settingsL2Indexer) GetExistingUtxos(_ []string) ([]string, error) {
	return f.existing, f.existingErr
}

func (f *settingsL2Indexer) GetTxInfo(txid string) (*indexerwire.TxSimpleInfo, error) {
	if f.infoReads == nil {
		f.infoReads = make(map[string]int)
	}
	f.infoReads[txid]++
	if body, ok := f.infoWire[txid]; ok {
		client := NewIndexerClient("http", "satsnet-fixture.invalid", "/testnet", &settingsSatsNetInfoHTTP{txid: txid, body: body})
		return client.GetTxInfo(txid)
	}
	return f.info[txid], f.infoErrors[txid]
}

type settingsSatsNetInfoHTTP struct {
	HttpClient
	txid string
	body []byte
}

func (h *settingsSatsNetInfoHTTP) SendGetRequest(url *URL) ([]byte, error) {
	if url.Path != "/testnet/btc/tx/simpleinfo/"+h.txid {
		return nil, fmt.Errorf("unexpected SatsNet transaction status route: %s", url.Path)
	}
	return h.body, nil
}

type settingsOptionalReadDB struct {
	indexer.KVDB
	prefix      string
	fail        bool
	failures    int
	beforeFlush func()
}

func (d *settingsOptionalReadDB) NewAtomicWriteBatch() indexer.WriteBatch {
	batch := d.KVDB.(indexer.AtomicWriteBatchDB).NewAtomicWriteBatch()
	if d.beforeFlush == nil {
		return batch
	}
	return &settingsInterleavedWriteBatch{WriteBatch: batch, beforeFlush: d.beforeFlush}
}

type settingsInterleavedWriteBatch struct {
	indexer.WriteBatch
	beforeFlush func()
}

func (b *settingsInterleavedWriteBatch) Flush() error {
	b.beforeFlush()
	return b.WriteBatch.Flush()
}

func (d *settingsOptionalReadDB) BatchRead(prefix []byte, reverse bool, apply func(key, value []byte) error) error {
	if d.fail && string(prefix) == d.prefix {
		d.failures++
		return errors.New("fixture transient optional settings read")
	}
	return d.KVDB.BatchRead(prefix, reverse, apply)
}

func TestSettingsSatsNetAcceptedWalletBroadcastScopeAndNextLock(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	m := f.manager
	w := m.GetWallet()
	script, err := GetP2TRpkScript(w.GetPaymentPubKey())
	if err != nil {
		t.Fatal(err)
	}
	point := strings.Repeat("4", 64) + ":0"
	rpc := &settingsL2Indexer{owner: w.GetAddress(), coin: &indexerwire.TxOutputInfo{OutPoint: point, Value: 80_000, PkScript: script}}
	manager := NewIndexerRPCClientMgr()
	manager.SetMaster(rpc)
	m.l2IndexerClient = manager
	m.utxoLockerL2 = NewUtxoLocker(m.db, manager, L2_NETWORK_SATOSHI)
	prior := NOT_SEND_TX
	NOT_SEND_TX = false
	t.Cleanup(func() { NOT_SEND_TX = prior })
	dest := PublicKeyToP2TRAddress_SatsNet(w.GetPubKey())
	first, err := m.SendAssets_SatsNet(dest, "::", "1000", nil)
	if err != nil || first == nil || len(first.TxIn) != 1 || first.TxIn[0].PreviousOutPoint.String() != point ||
		len(first.TxIn[0].Witness) != 1 || rpc.reads != 1 || rpc.sends != 1 {
		t.Fatalf("actual signed SatsNet send fixture: %+v %v (%d reads and %d sends)", first, err, rpc.reads, rpc.sends)
	}
	token, err := m.PrepareSettingsUTXORelease("satsnet", point)
	if err != nil || token == nil || token.Reason != common.UtxoLockBroadcasted || token.AccountIndex != 0 {
		t.Fatalf("real module lock cannot be attributed to its wallet: %+v %v", token, err)
	}
	if err := m.ConfirmSettingsUTXORelease(token.Token); err != nil {
		t.Fatal(err)
	}
	database := &settingsOptionalReadDB{KVDB: m.db, prefix: m.utxoLockerL2.settingsOverridePrefix()}
	reopened := NewUtxoLocker(database, manager, L2_NETWORK_SATOSHI)
	if err := reopened.Init(); err != nil || reopened.IsLocked(point) || rpc.reads != 1 || rpc.sends != 1 {
		t.Fatalf("Settings did not release only the original module lock after restart: %v", err)
	}
	m.utxoLockerL2 = reopened
	if _, err := m.BroadcastTx_SatsNet(first); err != nil || reopened.IsLocked(point) {
		t.Fatalf("same signed broadcast restored the suppressed incarnation: %v", err)
	}
	peer := &Manager{l2IndexerClient: manager, utxoLockerL2: NewUtxoLocker(m.db, manager, L2_NETWORK_SATOSHI)}
	rawFirst := false
	rpc.afterAccept = func(tx *wire.MsgTx) {
		rpc.afterAccept = nil
		// The second runtime publishes the same bytes without wallet
		// provenance just before the actual wallet's receipt is applied.
		id, err := peer.BroadcastTx_SatsNet(tx)
		rawScope, found := peer.utxoLockerL2.satsNetAccepted[point][id]
		if err != nil || id != tx.TxID() || !found || rawScope != "" {
			t.Fatalf("raw-first fixture did not establish only anonymous presence: %s %v", id, err)
		}
		rawFirst = true
		// The exact input was selectable from a verified local release.
		// Invalidate the revision only after actual network acceptance and
		// fail the next optional metadata read, not the original rows.
		revision, err := EncodeToBytes(newUTXOLockRevision())
		if err != nil {
			t.Fatal(err)
		}
		if err := m.db.Write([]byte(GeLastLockTimeKey(L2_NETWORK_SATOSHI)), revision); err != nil {
			t.Fatal(err)
		}
		database.fail = true
	}
	second, err := m.SendAssets_SatsNet(dest, "::", "2000", nil)
	database.fail = false
	if !rawFirst || database.failures != 1 {
		t.Fatalf("did not exercise raw-first order and optional read failure after exact network acceptance: %d", database.failures)
	}
	if err != nil || second == nil || second.TxID() == first.TxID() || !reopened.IsLocked(point) {
		t.Fatalf("a genuinely different accepted wallet broadcast did not receive fresh protection: %+v %v", second, err)
	}
	row := reopened.GetLockedUtxoList()[point]
	if row == nil || row.ModuleActionID != first.TxID() ||
		reopened.satsNetAccepted[point][second.TxID()] != m.localAccountScopeForWallet(w).ID() {
		t.Fatalf("the new wallet action lost its exact scope or overwrote the original row: %+v", row)
	}
	ownerScope := row.ModuleScope
	differentScope := strings.TrimSuffix(ownerScope, "/0") + "/1"
	if differentScope == ownerScope || reopened.recordAcceptedSatsNetBroadcast(second, map[string]string{point: differentScope}, second.TxID()) != nil ||
		reopened.satsNetAccepted[point][second.TxID()] != ownerScope {
		t.Fatal("a competing scope rewrote the authenticated action authority")
	}
	sibling := signSettingsSatsNetAction(t, w, second, 3, 80_000, script)
	if id, err := m.BroadcastTx_SatsNet(sibling); err != nil || id != sibling.TxID() {
		t.Fatalf("actual accepted raw sibling: %s %v", id, err)
	}
	review, err := m.PrepareSettingsUTXORelease("satsnet", point)
	if err != nil || review == nil || !review.IndependentGuard || m.settingsUTXOIntent.actionID != second.TxID() {
		t.Fatalf("Settings must choose the exact wallet action and disclose the independent raw sibling: %+v %v", review, err)
	}
	if err := m.ConfirmSettingsUTXORelease(review.Token); err != nil {
		t.Fatal(err)
	}
	reopened = NewUtxoLocker(database, manager, L2_NETWORK_SATOSHI)
	if err := reopened.Init(); err != nil || !reopened.IsLocked(point) ||
		reopened.satsNetAcceptedActionActive(point, second.TxID(), row.ModuleScope) ||
		!reopened.satsNetAcceptedActionActive(point, sibling.TxID(), "") {
		t.Fatalf("only the chosen action should be suppressed across cold reload: %v", err)
	}
	if err := reopened.UnlockUtxosWithTx_SatsNet(first); err != nil || !reopened.IsLocked(point) {
		t.Fatalf("an earlier operation cancellation released the raw sibling: %v", err)
	}
	if err := reopened.UnlockUtxosWithTx_SatsNet(sibling); err != nil || reopened.IsLocked(point) {
		t.Fatalf("a matching sibling cancel must leave the already released scoped action suppressed: %v", err)
	}
	if _, err := m.db.Read(reopened.satsNetAcceptedKey(satsNetAcceptedAction{point, second.TxID()})); err != nil {
		t.Fatalf("Settings or other action cancel deleted the scoped acceptance record: %v", err)
	}
	if err := reopened.UnlockUtxosWithTx_SatsNet(second); err != nil || len(reopened.satsNetAccepted[point]) != 0 {
		t.Fatalf("exact cancel did not retire only the action's presence: %v", err)
	}
	for _, previousEnd := range []string{"cancel", "confirmation"} {
		reopened = NewUtxoLocker(database, manager, L2_NETWORK_SATOSHI)
		m.utxoLockerL2 = reopened
		if err := reopened.Init(); err != nil || reopened.IsLocked(point) {
			t.Fatalf("the inactive scoped evidence became a lock after %s: %v", previousEnd, err)
		}
		if id, err := m.BroadcastTx_SatsNet(second); err != nil || id != second.TxID() ||
			reopened.IsLocked(point) || reopened.satsNetAccepted[point][second.TxID()] != ownerScope {
			t.Fatalf("identical raw acceptance recreated the released incarnation after %s: %s %v", previousEnd, id, err)
		}
		reopened.CheckBlock_SatsNet([]*btcutil.Tx{btcutil.NewTx(second)})
		if reopened.IsLocked(point) || len(reopened.satsNetAccepted[point]) != 0 {
			t.Fatal("observed terminal module transaction must clear its own exact action key automatically")
		}
	}
	if id, err := m.BroadcastTx_SatsNet(second); err != nil || id != second.TxID() || reopened.IsLocked(point) {
		t.Fatalf("repeat after confirmation cannot relock exact released history: %s %v", id, err)
	}
	different := signSettingsSatsNetAction(t, w, second, 4, 80_000, script)
	if id, err := m.BroadcastTx_SatsNet(different); err != nil || id != different.TxID() || !reopened.IsLocked(point) {
		t.Fatalf("a new accepted action incorrectly inherited the old action's release: %s %v", id, err)
	}
	if scope, found := reopened.satsNetAccepted[point][different.TxID()]; !found || scope != "" {
		t.Fatal("the later different raw action was not anonymous independent protection")
	}
}

func TestSettingsSatsNetOriginalActionReleaseSurvivesTerminalRollback(t *testing.T) {
	t.Run("wallet-originated-base", func(t *testing.T) { testSettingsSatsNetOriginalActionRelease(t, false, false, false) })
	t.Run("vacant-raw-first", func(t *testing.T) { testSettingsSatsNetOriginalActionRelease(t, true, false, false) })
	t.Run("both-vacant-raw-flushes-last", func(t *testing.T) { testSettingsSatsNetOriginalActionRelease(t, false, true, false) })
	t.Run("both-vacant-raw-flushes-after-settings", func(t *testing.T) { testSettingsSatsNetOriginalActionRelease(t, false, true, true) })
}

func testSettingsSatsNetOriginalActionRelease(t *testing.T, rawFirst, interleaved, releaseBeforeRawFlush bool) {
	t.Helper()
	f := newRGB11NamingIssueFixture(t)
	m := f.manager
	w := m.GetWallet()
	script, err := GetP2TRpkScript(w.GetPaymentPubKey())
	if err != nil {
		t.Fatal(err)
	}
	point := strings.Repeat("a", 64) + ":0"
	const value = 80_000
	rpc := &settingsL2Indexer{owner: w.GetAddress(),
		coin: &indexerwire.TxOutputInfo{OutPoint: point, Value: value, PkScript: script}}
	manager := NewIndexerRPCClientMgr()
	manager.SetMaster(rpc)
	locker := NewUtxoLocker(m.db, manager, L2_NETWORK_SATOSHI)
	m.l2IndexerClient, m.utxoLockerL2 = manager, locker
	old := NOT_SEND_TX
	NOT_SEND_TX = false
	t.Cleanup(func() { NOT_SEND_TX = old })
	baseKey := []byte(GetLockedUtxoKey(L2_NETWORK_SATOSHI, point))
	var anonymous []byte
	type acceptedRaw struct {
		id  string
		err error
	}
	staged, allowRawFlush := make(chan struct{}), make(chan struct{})
	result := make(chan acceptedRaw, 1)
	rawReleased := false
	defer func() {
		if !rawReleased {
			close(allowRawFlush)
		}
	}()
	if interleaved {
		rawDB := &settingsOptionalReadDB{KVDB: m.db, prefix: locker.settingsOverridePrefix()}
		peer := &Manager{l2IndexerClient: manager, utxoLockerL2: NewUtxoLocker(rawDB, manager, L2_NETWORK_SATOSHI)}
		rawDB.beforeFlush = func() {
			close(staged) // raw already read vacant and staged its original row
			<-allowRawFlush
		}
		rpc.afterAccept = func(tx *wire.MsgTx) {
			rpc.afterAccept = nil
			go func() {
				id, err := peer.BroadcastTx_SatsNet(tx)
				result <- acceptedRaw{id, err}
			}()
			select {
			case <-staged:
				if _, err := m.db.Read(baseKey); !errors.Is(err, indexer.ErrKeyNotFound) {
					t.Fatalf("both runtimes must still see the same vacant physical point: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("raw acceptance did not reach its staged write")
			}
		}
	}
	if rawFirst {
		peer := &Manager{l2IndexerClient: manager, utxoLockerL2: NewUtxoLocker(m.db, manager, L2_NETWORK_SATOSHI)}
		rpc.afterAccept = func(tx *wire.MsgTx) {
			rpc.afterAccept = nil
			id, err := peer.BroadcastTx_SatsNet(tx)
			base := peer.utxoLockerL2.GetLockedUtxoList()[point]
			if err != nil || id != tx.TxID() || base == nil || base.ModuleActionID != id || base.ModuleScope != "" ||
				peer.utxoLockerL2.satsNetBaseSettingsScope(point, base) != "" {
				t.Fatalf("initial raw acceptance must attach identity but no Settings authority: %+v %v", base, err)
			}
			if _, err := m.PrepareSettingsUTXORelease("satsnet", point); !errors.Is(err, ErrUtxoLockOwner) {
				t.Fatalf("raw-only acceptance may not authorize a Settings release: %v", err)
			}
			anonymous, err = m.db.Read(baseKey)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	dest := PublicKeyToP2TRAddress_SatsNet(w.GetPubKey())
	first, err := m.SendAssets_SatsNet(dest, "::", "1000", nil)
	if err != nil || first == nil || len(first.TxIn) != 1 || len(first.TxIn[0].Witness) != 1 {
		t.Fatalf("fixture didn't send a real signed wallet transaction: %v", err)
	}
	before, err := m.db.Read(baseKey)
	if err != nil || (rawFirst && (len(anonymous) == 0 || !bytes.Equal(before, anonymous))) {
		t.Fatalf("same-ID authenticated acceptance must not overwrite the raw-first base: %v", err)
	}
	action := satsNetAcceptedAction{point, first.TxID()}
	scope := m.localAccountScopeForWallet(w).ID()
	releaseOriginal := func() {
		t.Helper()
		review, err := m.PrepareSettingsUTXORelease("satsnet", point)
		if err != nil || review == nil || review.IndependentGuard || m.settingsUTXOIntent.actionID != "" {
			t.Fatalf("an actually verified exact original action was not reviewable: %+v %v", review, err)
		}
		if err := m.ConfirmSettingsUTXORelease(review.Token); err != nil || locker.IsLocked(point) {
			t.Fatalf("failed to release only the confirmed original lock: %v", err)
		}
	}
	if interleaved {
		walletBase := locker.GetLockedUtxoList()[point]
		if walletBase == nil || walletBase.ModuleScope != scope {
			t.Fatalf("the authentic wallet transaction must commit before the raw writer: %+v", walletBase)
		}
		if releaseBeforeRawFlush {
			releaseOriginal()
		}
		close(allowRawFlush)
		rawReleased = true
		select {
		case late := <-result:
			if late.id != first.TxID() || late.err != nil {
				t.Fatalf("late raw batch did not receive the same acknowledgement: %s %v", late.id, late.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("late raw batch did not finish")
		}
		rawBase := locker.GetLockedUtxoList()[point]
		if rawBase == nil || rawBase.ModuleScope != "" || rawBase.ModuleActionID != first.TxID() ||
			locker.satsNetBaseSettingsScope(point, rawBase) != scope {
			t.Fatalf("the later raw base overwrote the separately verified scope: %+v", rawBase)
		}
		before, err = m.db.Read(baseKey)
		if err != nil {
			t.Fatal(err)
		}
	}
	if locker.IsLocked(point) == releaseBeforeRawFlush || len(locker.satsNetAccepted[point]) != 0 {
		t.Fatal("one exact base guard must not reappear after Settings or carry a duplicate presence")
	}
	if !releaseBeforeRawFlush {
		releaseOriginal()
	}
	unchanged, err := m.db.Read(baseKey)
	if err != nil || !bytes.Equal(before, unchanged) || len(locker.satsNetAccepted[point]) != 0 {
		t.Fatalf("Settings changed the underlying row or added active business custody: %v", err)
	}
	provenScope, err := m.db.Read(locker.satsNetAcceptedScopeKey(action, scope))
	if err != nil || string(provenScope) != scope {
		t.Fatalf("durable inactive lineage must be attached to the watched original action: %v", err)
	}
	locker.CheckBlock_SatsNet([]*btcutil.Tx{btcutil.NewTx(first)})
	if _, err := m.db.Read(baseKey); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("real terminal block did not retire base normally: %v", err)
	}
	if _, err := m.db.Read(locker.satsNetBaseScopeKey(action, scope)); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("short-lived base scope leaked into indefinite history: %v", err)
	}
	cold := NewUtxoLocker(m.db, manager, L2_NETWORK_SATOSHI)
	m.utxoLockerL2 = cold
	if err := cold.Init(); err != nil || cold.IsLocked(point) || len(cold.satsNetAccepted[point]) != 0 {
		t.Fatalf("inactive exact release left a live lock on restart: %v", err)
	}
	// After a rollback the identical signed transaction can be visible
	// to the backend again. This actual public raw retry supplies no scope.
	if id, err := m.BroadcastTx_SatsNet(first); err != nil || id != first.TxID() || cold.IsLocked(point) ||
		cold.satsNetAccepted[point][id] != scope {
		t.Fatalf("reaccepting the identical original action after rollback ignored its explicit release: %s %v", id, err)
	}
	next := signSettingsSatsNetAction(t, w, first, 5, value, script)
	if id, err := m.BroadcastTx_SatsNet(next); err != nil || id != next.TxID() || !cold.IsLocked(point) {
		t.Fatalf("a new accepted action inherited the original release after rollback: %s %v", id, err)
	}
	if _, err := m.PrepareSettingsUTXORelease("satsnet", point); !errors.Is(err, ErrUtxoLockOwner) {
		t.Fatalf("the different raw action gained old wallet ownership: %v", err)
	}
	if err := cold.UnlockUtxosWithTx_SatsNet(next); err != nil || cold.IsLocked(point) {
		t.Fatalf("exact cancel did not leave prior identical scope release untouched: %v", err)
	}
}

func signSettingsSatsNetAction(t *testing.T, w common.Wallet, previous *wire.MsgTx,
	locktime uint32, inputValue int64, inputScript []byte) *wire.MsgTx {
	t.Helper()
	prev := stxscript.NewMultiPrevOutFetcher(nil)
	for _, vin := range previous.TxIn {
		prev.AddPrevOut(vin.PreviousOutPoint, wire.NewTxOut(inputValue, nil, inputScript))
	}
	next := previous.Copy()
	next.LockTime = locktime
	signed, err := SignTxWithWallet_SatsNet(w, next, prev)
	if err != nil || signed == nil || signed.TxID() == previous.TxID() {
		t.Fatalf("build a new true signed raw action: %v", err)
	}
	return signed
}

func TestSatsNetIndependentlyAcceptedRawActionsDoNotClobberEachOther(t *testing.T) {
	t.Run("cold-optional-read-failure", func(t *testing.T) { testSatsNetIndependentlyAcceptedActions(t, true) })
	t.Run("warm-readable-release", func(t *testing.T) { testSatsNetIndependentlyAcceptedActions(t, false) })
}

// A cold raw submit does not first run wallet-owned coin selection. Keep its
// exact accepted action independently even if the optional Settings table is
// unreadable from the moment this Locker opens.
func testSatsNetIndependentlyAcceptedActions(t *testing.T, failOptional bool) {
	t.Helper()
	f := newRGB11NamingIssueFixture(t)
	m := f.manager
	w := m.GetWallet()
	script, err := GetP2TRpkScript(w.GetPaymentPubKey())
	if err != nil {
		t.Fatal(err)
	}
	const value = 80_000
	point := strings.Repeat("9", 64) + ":0"
	rpc := &settingsL2Indexer{owner: w.GetAddress(),
		coin: &indexerwire.TxOutputInfo{OutPoint: point, Value: value, PkScript: script}}
	manager := NewIndexerRPCClientMgr()
	manager.SetMaster(rpc)
	m.l2IndexerClient = manager
	m.utxoLockerL2 = NewUtxoLocker(m.db, manager, L2_NETWORK_SATOSHI)
	prior := NOT_SEND_TX
	NOT_SEND_TX = false
	t.Cleanup(func() { NOT_SEND_TX = prior })
	dest := PublicKeyToP2TRAddress_SatsNet(w.GetPubKey())
	first, err := m.SendAssets_SatsNet(dest, "::", "1000", nil)
	if err != nil || first == nil {
		t.Fatalf("start with an actual wallet broadcast: %v", err)
	}
	original := m.utxoLockerL2.GetLockedUtxoList()[point]
	if original == nil || original.ModuleScope == "" || original.ModuleActionID != first.TxID() {
		t.Fatalf("fixture did not persist the wallet-owned original action: %+v", original)
	}
	intent, err := m.PrepareSettingsUTXORelease("satsnet", point)
	if err != nil || intent == nil {
		t.Fatal(err)
	}
	if err := m.ConfirmSettingsUTXORelease(intent.Token); err != nil {
		t.Fatal(err)
	}
	// Build distinct fully verified signed raw actions against the same
	// physical input. No current wallet ownership is passed to raw submit.
	makeSigned := func(locktime uint32) *wire.MsgTx {
		return signSettingsSatsNetAction(t, w, first, locktime, value, script)
	}
	second, third := makeSigned(1), makeSigned(2)
	if second.TxID() == third.TxID() {
		t.Fatal("fixture did not create two distinct accepted action IDs")
	}
	database := &settingsOptionalReadDB{KVDB: m.db, prefix: m.utxoLockerL2.settingsOverridePrefix(), fail: failOptional}
	cold := NewUtxoLocker(database, manager, L2_NETWORK_SATOSHI)
	m.utxoLockerL2 = cold
	if !failOptional {
		if err := cold.Init(); err != nil || cold.IsLocked(point) {
			t.Fatalf("warm race requires the real original Settings release: %v", err)
		}
	}
	unknown := makeSigned(3)
	badID := strings.Repeat("b", 64)
	rpc.alternateID = &badID
	if _, err := m.BroadcastTx_SatsNet(unknown); err != nil {
		t.Fatalf("existing raw API must not turn a returned response into an unrequested rebroadcast: %v", err)
	}
	rpc.alternateID = nil
	if id, err := m.BroadcastTx_SatsNet(first); err != nil || id != first.TxID() {
		t.Fatalf("original accepted action must remain idempotent: %s %v", id, err)
	}
	// Both Managers have the same original DB preimage. Before the first
	// has committed its addition, the second commits an independent one.
	peerDB := &settingsOptionalReadDB{KVDB: m.db, prefix: database.prefix, fail: failOptional}
	peer := &Manager{l2IndexerClient: manager, utxoLockerL2: NewUtxoLocker(peerDB, manager, L2_NETWORK_SATOSHI)}
	interleaved := false
	database.beforeFlush = func() {
		database.beforeFlush = nil
		if id, err := peer.BroadcastTx_SatsNet(third); err != nil || id != third.TxID() {
			t.Fatalf("second Manager did not receive exact acceptance: %s %v", id, err)
		}
		interleaved = true
	}
	for _, tx := range []*wire.MsgTx{second, second} {
		if id, err := m.BroadcastTx_SatsNet(tx); err != nil || id != tx.TxID() {
			t.Fatalf("real SDK raw submit fixture did not receive exact acceptance: %s %v", id, err)
		}
	}
	if !interleaved || (peerDB.failures > 0) != failOptional || (database.failures > 0) != failOptional {
		t.Fatal("fixture did not interleave both immutable actions under the expected optional read context")
	}
	database.fail = false
	cold = NewUtxoLocker(database, manager, L2_NETWORK_SATOSHI)
	if err := cold.Init(); err != nil {
		t.Fatal(err)
	}
	m.utxoLockerL2 = cold
	guarded := cold.GetLockedUtxoList()[point]
	ids := cold.satsNetAccepted[point]
	_, hasSecond := ids[second.TxID()]
	_, hasThird := ids[third.TxID()]
	if guarded == nil || !cold.IsLocked(point) || settingsUTXORowIdentity(guarded, false) != settingsUTXORowIdentity(original, false) ||
		len(ids) != 2 || !hasSecond || !hasThird {
		t.Fatalf("cold recovery lost an independent action or changed its original owner: %+v ids=%v", guarded, ids)
	}
	if _, err := m.PrepareSettingsUTXORelease("satsnet", point); !errors.Is(err, ErrUtxoLockOwner) {
		t.Fatalf("raw approval accidentally inherited the original Settings privilege: %v", err)
	}
	if err := cold.UnlockUtxo(point); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("outpoint-only unlock canceled a separately accepted action: %v", err)
	}
	if err := cold.UnlockUtxosWithTx_SatsNet(second); err != nil {
		t.Fatal(err)
	}
	guarded = cold.GetLockedUtxoList()[point]
	ids = cold.satsNetAccepted[point]
	_, hasThird = ids[third.TxID()]
	if guarded == nil || !cold.IsLocked(point) || settingsUTXORowIdentity(guarded, false) != settingsUTXORowIdentity(original, false) ||
		len(ids) != 1 || !hasThird {
		t.Fatalf("matching cancellation affected another action or the base record: %+v ids=%v", guarded, ids)
	}
	legacy := strings.Repeat("c", 64) + ":0"
	if err := cold.LockUtxo(legacy, common.UtxoLockBroadcasted); err != nil {
		t.Fatal(err)
	}
	rpc.existingErr = errors.New("fixture sparse batch transport failure")
	cold.CheckExisting()
	if !cold.IsLocked(point) || !cold.IsLocked(legacy) || len(rpc.infoReads) != 0 {
		t.Fatal("transport failure must not release a point or probe it individually")
	}
	rpc.existingErr = nil
	rpc.existing = []string{point}
	cold.CheckExisting()
	if !cold.IsLocked(point) || cold.IsLocked(legacy) || len(rpc.infoReads) != 0 {
		t.Fatal("present point should not be probed, and legacy absent cleanup must remain unchanged")
	}
	rpc.existing = nil // SatsNet gettxout(..., true) omits mempool spends
	rpc.info = map[string]*indexerwire.TxSimpleInfo{
		third.TxID(): {TxID: third.TxID(), BlockHeight: 41}, // unconfirmed despite height
		first.TxID(): {TxID: strings.Repeat("d", 64), Confirmations: 4, BlockHeight: 40, BlockHash: strings.Repeat("c", 64)},
	}
	cold.CheckExisting()
	if !cold.IsLocked(point) || rpc.infoReads[third.TxID()] != 1 || rpc.infoReads[first.TxID()] != 1 ||
		len(rpc.infoReads) != 2 {
		t.Fatal("mempool absence or a wrong-action confirmation released independent protection")
	}
	rpc.infoErrors = map[string]error{third.TxID(): errors.New("fixture exact transaction query failed")}
	cold.CheckExisting()
	if !cold.IsLocked(point) {
		t.Fatal("exact query error must leave a still uncommitted accepted action protected")
	}
	// Original action cancellation can run in the other Manager. It
	// removes the base scope only, never the independent raw action.
	if err := peer.utxoLockerL2.UnlockUtxosWithTx_SatsNet(first); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Read([]byte(GetLockedUtxoKey(L2_NETWORK_SATOSHI, point))); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("exact original cancellation did not remove its own base row: %v", err)
	}
	if err := cold.Reload(""); err != nil || !cold.IsLocked(point) ||
		len(cold.satsNetAccepted[point]) != 1 {
		t.Fatalf("base-row cancellation in another Manager affected independent custody: %v", err)
	}
	if _, err := m.PrepareSettingsUTXORelease("satsnet", point); !errors.Is(err, ErrUtxoLockOwner) {
		t.Fatalf("a guard without an original base leaked Settings scope: %v", err)
	}
	if err := cold.TryReserve([]string{point}, common.UtxoLockRGBWithdrawal, "unrelated", common.UtxoLockBroadcasted); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("accepted-only point leaked into exact-input reservations: %v", err)
	}
	delete(rpc.infoErrors, third.TxID())
	// The actual SatsNet handler returns -1 for mempool transactions (no
	// block to look up) and omits block_hash on confirmed responses.
	rpc.infoWire = map[string][]byte{third.TxID(): []byte(`{"code":-1,"msg":"block not found","data":null}`)}
	cold.CheckExisting()
	if !cold.IsLocked(point) {
		t.Fatal("actual SatsNet mempool response released an accepted action")
	}
	rpc.infoWire[third.TxID()] = []byte(fmt.Sprintf(`{"code":0,"msg":"ok","data":{"txid":%q,"version":2,"confirmations":1,"block_height":44,"block_time":1726000005,"block_hash":"malformed"}}`, third.TxID()))
	cold.CheckExisting()
	if !cold.IsLocked(point) {
		t.Fatal("malformed optional block identity released an accepted action")
	}
	rpc.infoWire[third.TxID()], err = json.Marshal(indexerwire.TxSimpleInfoResp{Data: &indexerwire.TxSimpleInfo{
		TxID: third.TxID(), Version: 2, BlockHeight: 44, Confirmations: 1, BlockTime: 1_726_000_005}})
	if err != nil || bytes.Contains(rpc.infoWire[third.TxID()], []byte("block_hash")) {
		t.Fatalf("fixture must match the production SatsNet wire's omitted block hash: %v", err)
	}
	cold.CheckExisting()
	if cold.IsLocked(point) || cold.GetLockedUtxoList()[point] != nil {
		t.Fatal("exact confirmed client consumption did not finish the independent guard promptly")
	}
	if _, err := m.db.Read(cold.satsNetAcceptedKey(satsNetAcceptedAction{point, third.TxID()})); !errors.Is(err, indexer.ErrKeyNotFound) {
		t.Fatalf("confirmed client cleanup did not durably remove the exact action key: %v", err)
	}
}

func TestSatsNetInexactAcknowledgementCannotReplaceOrGrantSettingsScope(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	m := f.manager
	w := m.GetWallet()
	script, err := GetP2TRpkScript(w.GetPaymentPubKey())
	if err != nil {
		t.Fatal(err)
	}
	owner := w.GetAddress()
	point := strings.Repeat("8", 64) + ":0"
	rpc := &settingsL2Indexer{owner: owner, coin: &indexerwire.TxOutputInfo{OutPoint: point, Value: 80_000, PkScript: script}}
	manager := NewIndexerRPCClientMgr()
	manager.SetMaster(rpc)
	m.l2IndexerClient = manager
	locker := NewUtxoLocker(m.db, manager, L2_NETWORK_SATOSHI)
	m.utxoLockerL2 = locker
	prior := NOT_SEND_TX
	NOT_SEND_TX = false
	t.Cleanup(func() { NOT_SEND_TX = prior })
	dest := PublicKeyToP2TRAddress_SatsNet(w.GetPubKey())
	first, err := m.SendAssets_SatsNet(dest, "::", "1000", nil)
	if err != nil || first == nil {
		t.Fatalf("first actual wallet broadcast: %v", err)
	}
	original := locker.GetLockedUtxoList()[point]
	if original == nil || original.ModuleScope == "" || original.ModuleActionID != first.TxID() {
		t.Fatalf("fixture missed the exact authenticated base row: %+v", original)
	}
	token, err := m.PrepareSettingsUTXORelease("satsnet", point)
	if err != nil || token == nil {
		t.Fatal(err)
	}
	if err := m.ConfirmSettingsUTXORelease(token.Token); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, ack, fresh string }{
		{"mismatch", strings.Repeat("b", 64), strings.Repeat("6", 64) + ":0"},
		{"missing", "", strings.Repeat("7", 64) + ":0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			rpc.alternateID = &test.ack
			defer func() { rpc.alternateID = nil }()
			rpc.coin.OutPoint = point
			second, err := m.SendAssets_SatsNet(dest, "::", "2000", nil)
			if err != nil || second == nil || second.TxID() == first.TxID() {
				t.Fatalf("normal signed submit did not reach its fixture response: %v", err)
			}
			retained := locker.GetLockedUtxoList()[point]
			if locker.settingsOverrideReadFailed || locker.IsLocked(point) ||
				settingsUTXORowIdentity(retained, false) != settingsUTXORowIdentity(original, false) {
				t.Fatalf("inexact acknowledgement changed a healthy previously released row: %+v", retained)
			}

			rpc.coin.OutPoint = test.fresh
			if locker.GetLockedUtxoList()[test.fresh] != nil {
				t.Fatal("test requires a genuinely vacant coin")
			}
			if _, err := m.SendAssets_SatsNet(dest, "::", "2000", nil); err != nil {
				t.Fatalf("legacy send return changed on inexact response: %v", err)
			}
			row := locker.GetLockedUtxoList()[test.fresh]
			if row == nil || row.Reason != common.UtxoLockBroadcasted || !locker.IsLocked(test.fresh) ||
				row.ModuleScope != "" || row.ModuleActionID != "" || row.ModuleLockID != 0 ||
				len(locker.satsNetAccepted[test.fresh]) != 0 {
				t.Fatalf("inexact acknowledgement recorded more than a legacy anonymous guard: %+v", row)
			}
			if _, err := m.PrepareSettingsUTXORelease("satsnet", test.fresh); !errors.Is(err, ErrUtxoLockOwner) {
				t.Fatalf("inexact acknowledgement granted Settings ownership: %v", err)
			}
		})
	}
}

func TestSatsNetAcceptedActionDamageQuarantinesOnlyItsAttributablePoint(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	m := f.manager
	point, other := strings.Repeat("a", 64)+":0", strings.Repeat("b", 64)+":1"
	outpoint, err := wire.NewOutPointFromString(point)
	if err != nil {
		t.Fatal(err)
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(outpoint, nil, nil))
	rpc := &settingsL2Indexer{}
	locker := NewUtxoLocker(m.db, rpc, L2_NETWORK_SATOSHI)
	m.utxoLockerL2 = locker
	badKeys := map[string][]byte{
		string(locker.satsNetAcceptedKey(satsNetAcceptedAction{point, tx.TxID()})):              []byte("unreadable acceptance"),
		string(locker.satsNetAcceptedKey(satsNetAcceptedAction{point, "undecodable-identity"})): {1},
	}
	for key, raw := range badKeys {
		if err := m.db.Write([]byte(key), raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := locker.Init(); err != nil || !locker.IsLocked(point) || locker.IsLocked(other) {
		t.Fatalf("an attributable corrupt row should quarantine only its own physical point: %v", err)
	}
	if err := locker.TryReserve([]string{other}, common.UtxoLockBroadcasted, "unrelated-module"); err != nil {
		t.Fatalf("the unaffected UTXO could not acquire an ordinary reservation: %v", err)
	}
	rpc.existing = []string{other}
	locker.CheckExisting()
	if len(rpc.infoReads) != 0 {
		t.Fatalf("a corrupt action ID must never become a terminal evidence query: %v", rpc.infoReads)
	}
	if _, err := m.PrepareSettingsUTXORelease("satsnet", point); !errors.Is(err, ErrUtxoLockOwner) {
		t.Fatalf("unproven ownership was eligible for Settings: %v", err)
	}
	if err := locker.UnlockUtxosWithTx_SatsNet(tx); err != nil {
		t.Fatal(err)
	}
	locker.CheckBlock_SatsNet([]*btcutil.Tx{btcutil.NewTx(tx)})
	for key, expected := range badKeys {
		actual, err := m.db.Read([]byte(key))
		if err != nil || !bytes.Equal(actual, expected) {
			t.Fatalf("a cancel or terminal path erased ambiguous acceptance evidence: %v", err)
		}
	}
	cold := NewUtxoLocker(m.db, rpc, L2_NETWORK_SATOSHI)
	if err := cold.Init(); err != nil || !cold.IsLocked(point) {
		t.Fatalf("point-specific quarantine must survive cold reload: %v", err)
	}

	// A genuinely unreadable acceptance store is not owned by an exact
	// point. It must remain distinguishable from one damaged record.
	faulty := &settingsOptionalReadDB{KVDB: m.db, prefix: cold.satsNetAcceptedPrefix(), fail: true}
	if err := NewUtxoLocker(faulty, rpc, L2_NETWORK_SATOSHI).Init(); err == nil {
		t.Fatal("true accepted-action DB I/O failure was mistaken for known local damage")
	}
}

func TestInvalidSettingsOverrideDoesNotHideOriginalOrLockUnrelatedSats(t *testing.T) {
	database := NewKVDB(t.TempDir())
	if database == nil {
		t.Fatal("create local lock store")
	}
	defer database.Close()
	locker := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	one, two := strings.Repeat("a", 64)+":0", strings.Repeat("b", 64)+":1"
	if err := locker.LockUtxo(one, common.UtxoLockContractDeposit); err != nil {
		t.Fatal(err)
	}
	if err := database.Write([]byte(locker.settingsOverridePrefix()+one), []byte("malformed optional settings metadata")); err != nil {
		t.Fatal(err)
	}
	reopened := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	if err := reopened.Init(); err != nil || !reopened.IsLocked(one) || reopened.IsLocked(two) {
		t.Fatalf("optional metadata must leave original protection and unrelated inputs usable: %v", err)
	}
}
