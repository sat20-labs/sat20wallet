package wallet

import (
	"context"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/stretchr/testify/require"
)

func TestRGB11DepositFork(t *testing.T) {
	for _, scenario := range []string{"client-deposit-live", "client-deposit-restart"} {
		t.Run(scenario, func(t *testing.T) { testRGB11SpliceHoldRepair(t, scenario) })
	}
}

// Leave the actual contract deposit in the mempool with a projected change
// output. The independently signed splice-out arrives in the same wallet.
func pendingForkDeposit(t *testing.T, mgr *Manager, rpc *coreE2EL1Indexer, evidence *rgb11ArchivedSpliceFixtureEvidence,
	history []l1CarrierPoint, dest string) *RGB11ContractDeposit {
	t.Helper()
	previous := indexer.CHAIN
	indexer.CHAIN = "testnet"
	t.Cleanup(func() { indexer.CHAIN = previous })
	ctx := context.Background()
	issued, err := mgr.IssueRGB11Asset(ctx, RGB11IssueRequest{Schema: "NIA", Ticker: "SEND", Name: "Deposit fork", Amounts: []uint64{1000}})
	require.NoError(t, err)
	installRGB11PublicContractFixture(t, mgr, mgr.http.(*rgb11MemoryDKVSHTTP), issued.ContractID)
	mgr.l2IndexerClient = &IndexerRPCClientMgr{active: rpc}
	node := setupDepositBridge(t, mgr, seedRGB11Name(t, mgr, issued.AssetName, "SEND"))
	txid, err := mgr.DepositWithContract(dest, issued.AssetName.String(), "500", 2)
	require.NoError(t, err)
	m := mgr.rgbManager
	_, err = mgr.RefreshRGB11State(ctx)
	require.NoError(t, err)
	pending, err := m.projectionStore.LoadPendingTransfer(node.deposit.TransferID)
	require.NoError(t, err)
	require.Equal(t, txid, pending.State.WitnessTxID)
	require.Equal(t, "pending", pending.State.Status)
	require.Equal(t, "accepted-out-of-band", pending.State.AckStatus)
	input, err := m.projectionStore.LoadProof(issued.OutPoints[0], issued.AssetName)
	require.NoError(t, err)
	require.Equal(t, "spending", input.Status)
	old := l1CarrierFixturePoint(evidence.tip.Height+1, "pre-fork deposit tip")
	tip := l1CarrierFixtureTip(old, append(history, old), nil)
	checkpoint, err := buildRGB11L1MonitorCheckpoint(tip.point, tip.hashAt)
	require.NoError(t, err)
	require.NoError(t, m.saveRGB11L1MonitorCheckpoint(checkpoint))
	return &node.deposit
}

func checkDepositFork(t *testing.T, mgr *Manager, rpc *spliceFallbackRPC, splice *rgb11SpliceRecipient,
	deposit *RGB11ContractDeposit, restart bool) {
	t.Helper()
	ctx := context.Background()
	m := mgr.rgbManager
	pending, err := m.projectionStore.LoadPendingTransfer(deposit.TransferID)
	require.NoError(t, err)
	txid := pending.State.WitnessTxID
	before := rpc.e.broadcastCount()
	tip := rpc.tip
	tip.source = rpc
	require.NoError(t, mgr.reconcileRGB11SpliceRecipients(ctx, tip))
	_, err = mgr.db.Read(rgb11SpliceRecipientCompleteKey(splice.Point))
	require.NoError(t, err)
	depositTx, err := decodeRGB11BroadcastTx(pending.SignedTx)
	require.NoError(t, err)
	mined, block := spliceWitnessBlock(t, rpc.e.tip, depositTx, 28)
	rpc.e.confirmAt(txid, mined)
	hashAt := func(h int64) (string, error) {
		if h == mined.Height {
			return mined.Hash, nil
		}
		return tip.hashAt(h)
	}
	point := RGB11L1ChainPoint(mined)
	rpc.tip = &bitcoinMonitorTip{point: point, hashAt: hashAt, source: rpc, blockAt: func(hash string) (string, error) {
		if hash == mined.Hash {
			return block, nil
		}
		return tip.blockAt(hash)
	}}
	if restart {
		mgr.utxoLockerL1 = NewUtxoLocker(mgr.db, rpc, L1_NETWORK_BITCOIN)
		require.NoError(t, mgr.utxoLockerL1.Init())
		m, err = newRGB11Manager(mgr, mgr.db, mgr.utxoLockerL1, m.evidence)
		require.NoError(t, err)
		mgr.rgbManager = m
		t.Cleanup(m.scopeStates.stopReconciliations)
		require.NoError(t, m.selectRGB11Scope())
		key := m.rgb11ScopeKey()
		m.scopeStates.startColdStartup(key)
		require.True(t, m.scopeStates.finishAlignedColdStartup(key, m.rgb11AlignedColdView(), rgb11ColdAwaitAccount, nil))
		require.Equal(t, rgb11ColdObservePending, m.rgb11ScopeState().coldStartup)
	}
	tick := func() error { return m.handleL1MonitorTick(ctx, point, hashAt, nil) }
	original, err := m.loadRGB11L1MonitorCheckpoint()
	require.NoError(t, err)
	wrong := changedAccountSettlementWitness(t, pending.SignedTx, txid)
	rpc.e.mu.Lock()
	rpc.e.raw[txid] = wrong
	rpc.e.mu.Unlock()
	require.ErrorIs(t, tick(), errL1BranchRecoveryInProgress)
	saved, err := m.loadRGB11L1MonitorCheckpoint()
	require.NoError(t, err)
	require.Equal(t, original, saved)
	require.ErrorIs(t, m.requireRGB11CurrentL1Branch(), errL1BranchRecoveryInProgress)
	rpc.e.mu.Lock()
	rpc.e.raw[txid] = pending.SignedTx
	rpc.e.mu.Unlock()
	require.NoError(t, tick(), "the original signed deposit is confirmed on the replacement branch")
	saved, err = m.loadRGB11L1MonitorCheckpoint()
	require.NoError(t, err)
	require.Equal(t, point, saved.Tip)
	settled, err := m.projectionStore.LoadPendingTransfer(deposit.TransferID)
	require.NoError(t, err)
	require.Equal(t, "settled", settled.State.Status)
	require.Equal(t, txid, settled.State.WitnessTxID)
	changes := rgb11PendingChangeOutpoints(settled)
	require.Len(t, changes, 1)
	locks := mgr.utxoLockerL1.GetLockedUtxoList()
	for _, outpoint := range []string{splice.Point, changes[0]} {
		utxo, err := rpc.e.GetUTXO(outpoint)
		require.NoError(t, err)
		require.NotNil(t, locks[outpoint])
		require.Empty(t, locks[outpoint].ReservationID)
		require.Equal(t, utxo.Value, locks[outpoint].Value, "settled carrier %s", outpoint)
	}
	require.NoError(t, tick(), "the next normal observation finishes startup")
	require.NoError(t, m.requireRGB11CurrentL1Branch())
	require.Zero(t, m.rgb11ScopeState().coldStartup)
	_, err = m.localL1AssetView()
	require.NoError(t, err)
	for asset, want := range map[indexer.AssetName]string{pending.State.Asset.Name: "500", splice.Asset: splice.Amount} {
		available, locked, err := mgr.GetAssetAmountForJS(mgr.wallet.GetAddress(), asset.String())
		require.NoError(t, err)
		require.Equal(t, want, available.String())
		require.Zero(t, locked.Sign())
	}
	require.Equal(t, before, rpc.e.broadcastCount())
}
