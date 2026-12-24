package wallet

import (
	"context"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/stretchr/testify/require"
)

type rgbPendingRPC struct {
	*spliceFallbackRPC
	cold    *coreColdL1Indexer
	timeout bool
}

func (r *rgbPendingRPC) bitcoinUTXOStatusesCtx(_ context.Context, points []string) (map[string]*indexerwire.BitcoinUTXOStatus, error) {
	rows, err := r.cold.GetBitcoinUTXOStatuses(points)
	if r.timeout && r.cold.batches.Load() == 1 {
		return nil, context.DeadlineExceeded
	}
	return rows, err
}

func (r *rgbPendingRPC) GetBitcoinTxStatuses(ids []string) (map[string]*indexerwire.BitcoinTxStatus, error) {
	r.read++
	rows := make(map[string]*indexerwire.BitcoinTxStatus)
	for _, id := range ids {
		row, err := r.cold.GetBitcoinTxStatus(id)
		if err != nil {
			return nil, err
		}
		rows[id] = row
	}
	return rows, nil
}

func (r *rgbPendingRPC) GetBitcoinRawTxs([]string) (map[string]*indexerwire.BitcoinRawTx, error) {
	return nil, errRGB11BulkUnsupported
}

// The monitor now uses the same status route as cold startup. Keep the
// timeout injection on the cancellable cold read and count these ticks separately.
func (r *rgbPendingRPC) GetBitcoinUTXOStatuses(points []string) (map[string]*indexerwire.BitcoinUTXOStatus, error) {
	r.read++
	rows := make(map[string]*indexerwire.BitcoinUTXOStatus)
	for _, point := range points {
		row, err := r.cold.GetBitcoinUTXOStatus(point)
		if err != nil {
			return nil, err
		}
		rows[point] = row
	}
	return rows, nil
}

func TestRGB11PendingDepositColdBalance(t *testing.T) {
	for _, scenario := range []string{"single", "two", "extension", "timeout", "timeout-no-checkpoint"} {
		t.Run(scenario, func(t *testing.T) { testPendingDeposits(t, scenario) })
	}
}

func testPendingDeposits(t *testing.T, scenario string) {
	two := scenario == "two"
	ctx := context.Background()
	prev, old := _chain, indexer.CHAIN
	_chain, indexer.CHAIN = "testnet", "testnet"
	t.Cleanup(func() { _chain, indexer.CHAIN = prev, old })
	chain := newCoreE2EChain()
	rpc := &coreE2EL1Indexer{chain: chain}
	remote := newRGB11MemoryDKVSHTTP()
	mgr := newRGB11ActivatedFlowAccount(t, coreE2EReceiverMnemonic, remote, newRGB11MessageNodeClient(remote), chain, rpc)
	mgr.rgbManager.scopeStates.stopReconciliations()
	address := mgr.wallet.GetAddress()
	chain.fund(t, address, 6)
	hash, err := rpc.GetBlockHash(95)
	require.NoError(t, err)
	for id, status := range chain.status {
		status.BlockHash, status.BlockHeight = hash, 95
		chain.status[id] = status
	}
	amounts := []uint64{1000, 200, 200}
	wantLocked := "500"
	if two {
		amounts = []uint64{1000, 1000, 200, 200}
		wantLocked = "1000"
	}
	issued, err := mgr.IssueRGB11Asset(ctx, RGB11IssueRequest{Schema: "NIA", Ticker: "SEND", Name: "Pending deposit", Amounts: amounts})
	require.NoError(t, err)
	installRGB11PublicContractFixture(t, mgr, remote, issued.ContractID)
	mgr.l2IndexerClient = &IndexerRPCClientMgr{active: rpc}
	node := setupDepositBridge(t, mgr, seedRGB11Name(t, mgr, issued.AssetName, "SEND"))
	id, err := mgr.DepositWithContract(address, issued.AssetName.String(), "500", 2)
	require.NoError(t, err)
	_, err = mgr.RefreshRGB11State(ctx)
	require.NoError(t, err)
	first := node.deposit.TransferID
	var second string
	if two {
		second, err = mgr.DepositWithContract(address, issued.AssetName.String(), "500", 2)
		require.NoError(t, err)
		require.NotEqual(t, id, second)
		_, err = mgr.RefreshRGB11State(ctx)
		require.NoError(t, err)
	}
	tip, err := mgr.readBitcoinMonitorTip()
	require.NoError(t, err)
	before := tip.point
	if scenario == "extension" {
		before.Height--
		before.Hash, err = tip.hashAt(before.Height)
		require.NoError(t, err)
	}
	noCheckpoint := scenario == "timeout-no-checkpoint"
	if !noCheckpoint {
		cp, err := buildRGB11L1MonitorCheckpoint(before, tip.hashAt)
		require.NoError(t, err)
		require.NoError(t, mgr.rgbManager.saveRGB11L1MonitorCheckpoint(cp))
	}
	e := &rgb11ArchivedSpliceFixtureEvidence{coreE2EChain: chain, tip: l1CarrierPoint(tip.point)}
	source := &rgbPendingRPC{
		spliceFallbackRPC: &spliceFallbackRPC{IndexerRPCClient: rpc, e: e, tip: tip},
		cold:              &coreColdL1Indexer{coreE2EL1Indexer: rpc}, timeout: scenario == "timeout" || noCheckpoint,
	}
	mgr.l1IndexerClient = &IndexerRPCClientMgr{active: source}
	mgr.utxoLockerL1 = NewUtxoLocker(mgr.db, source, L1_NETWORK_BITCOIN)
	require.NoError(t, mgr.utxoLockerL1.Init())
	m, err := newRGB11Manager(mgr, mgr.db, mgr.utxoLockerL1, newIndexerBitcoinEvidenceProvider(source))
	require.NoError(t, err)
	mgr.rgbManager = m
	t.Cleanup(m.scopeStates.stopReconciliations)
	require.NoError(t, m.selectRGB11Scope())
	key := m.rgb11ScopeKey()
	m.scopeStates.startColdStartup(key)
	tip.source = source
	tick := func() error { return m.handleL1MonitorTick(ctx, tip.point, tip.hashAt, nil, tip) }
	if noCheckpoint {
		// An applied backup starts the carrier check before the first local checkpoint.
		require.True(t, m.scopeStates.moveColdStartup(key, rgb11ColdAwaitAccount, rgb11ColdReady))
		mgr.startReadyRGB11ColdCheck()
	} else {
		require.True(t, m.scopeStates.finishAlignedColdStartup(key, m.rgb11AlignedColdView(), rgb11ColdAwaitAccount, nil))
		require.NoError(t, tick())
	}
	wantBatches := int32(1)
	if source.timeout {
		require.Eventually(t, func() bool {
			m.scopeStates.mu.RLock()
			defer m.scopeStates.mu.RUnlock()
			job := m.scopeStates.reconciliations["cold-carriers"]
			return job != nil && !job.running
		}, time.Second, 10*time.Millisecond)
		require.Equal(t, "error", m.rgb11ScopeState().ColdCarrierCheck)
		require.True(t, m.coldCarrierCheckPending())
		require.Equal(t, int32(1), source.cold.batches.Load())
		if noCheckpoint {
			_, err := m.loadRGB11L1MonitorCheckpoint()
			require.ErrorIs(t, err, indexer.ErrKeyNotFound)
			require.ErrorIs(t, m.requireRGB11CurrentL1Branch(), errL1BranchRecoveryInProgress)
		}
		// A regular monitor tick must recover without a manual refresh.
		require.NoError(t, tick())
		wantBatches++
	}
	require.Eventually(t, func() bool { return !m.coldCarrierCheckPending() }, time.Second, 10*time.Millisecond, "unrelated carriers must not wait for the deposit to confirm")
	saved, err := m.loadRGB11L1MonitorCheckpoint()
	if noCheckpoint {
		require.ErrorIs(t, err, indexer.ErrKeyNotFound, "only a later monitor tick may save the first checkpoint")
	} else {
		require.NoError(t, err)
		require.Equal(t, before, saved.Tip, "cold check must retain the pre-startup checkpoint")
	}
	t.Run("cold", func(t *testing.T) {
		// Drain the startup reconciliation before measuring ordinary ticks.
		m.scopeStates.stopReconciliations()
		m.scopeStates.resumeReconciliations()
		require.NoError(t, m.requireRGB11CurrentL1Branch())
		_, err = m.localL1AssetView()
		require.NoError(t, err)
		available, locked, err := mgr.GetAssetAmountForJS(address, issued.AssetName.String())
		require.NoError(t, err)
		require.Equal(t, "400", available.String())
		require.Equal(t, wantLocked, locked.String())
		require.Equal(t, wantBatches, source.cold.batches.Load())
	})
	t.Run("unchanged", func(t *testing.T) {
		start, reads, raw := time.Now(), source.read, e.readTxCount()
		for range 3 {
			require.NoError(t, tick())
		}
		t.Logf("3 mempool ticks: requests=%d, individual tx reads=%d, elapsed=%v", source.read-reads, e.readTxCount()-raw, time.Since(start))
		require.Equal(t, 6, source.read-reads)
		require.Equal(t, raw, e.readTxCount())
		require.Equal(t, wantBatches, source.cold.batches.Load())
		saved, err := m.loadRGB11L1MonitorCheckpoint()
		require.NoError(t, err)
		require.Equal(t, tip.point, saved.Tip)
	})
	pending, err := m.projectionStore.LoadPendingTransfer(first)
	require.NoError(t, err)
	require.Equal(t, id, pending.State.WitnessTxID)
	require.Equal(t, "pending", pending.State.Status)
	signed, err := decodeRGB11BroadcastTx(pending.SignedTx)
	require.NoError(t, err)
	require.False(t, ordinaryRGBReplay(pending, signed), "a signed deposit cannot be resumed as an ordinary invoice send")
	if two {
		chain.probePoint = second + ":0"
	}
	e.confirmAt(id, l1CarrierPoint(tip.point))
	require.NoError(t, tick())
	pending, err = m.projectionStore.LoadPendingTransfer(first)
	require.NoError(t, err)
	require.Equal(t, "settled", pending.State.Status)
	_, err = m.localL1AssetView()
	require.NoError(t, err)
	available, locked, err := mgr.GetAssetAmountForJS(address, issued.AssetName.String())
	require.NoError(t, err)
	require.Equal(t, "900", available.String())
	if two {
		require.Equal(t, "500", locked.String())
		require.Equal(t, 1, chain.pointReads, "only the batch probe should query the other pending transaction")
		next, err := m.projectionStore.LoadPendingTransfer(node.deposit.TransferID)
		require.NoError(t, err)
		require.Equal(t, "pending", next.State.Status)
		require.Equal(t, 2, chain.broadcastCount())
		return
	}
	require.Zero(t, locked.Sign())
	require.Equal(t, 1, chain.broadcastCount())
}

func TestRGB11DepositFork(t *testing.T) {
	for _, scenario := range []string{"client-deposit-live", "client-deposit-restart", "client-deposit-change", "client-deposit-change-restart"} {
		t.Run(scenario, func(t *testing.T) { testRGB11SpliceHoldRepair(t, scenario) })
	}
}

// Leave the actual contract deposit in the mempool with a projected change
// output. The independently signed splice-out arrives in the same wallet.
func pendingForkDeposit(t *testing.T, mgr *Manager, rpc *coreE2EL1Indexer, evidence *rgb11ArchivedSpliceFixtureEvidence,
	history []l1CarrierPoint, dest string, fromChange bool) (*RGB11ContractDeposit, []l1CarrierPoint) {
	t.Helper()
	previous := indexer.CHAIN
	indexer.CHAIN = "testnet"
	t.Cleanup(func() { indexer.CHAIN = previous })
	ctx := context.Background()
	amount := uint64(1000)
	if fromChange {
		amount += 500
	}
	issued, err := mgr.IssueRGB11Asset(ctx, RGB11IssueRequest{Schema: "NIA", Ticker: "SEND", Name: "Deposit fork", Amounts: []uint64{amount}})
	require.NoError(t, err)
	installRGB11PublicContractFixture(t, mgr, mgr.http.(*rgb11MemoryDKVSHTTP), issued.ContractID)
	mgr.l2IndexerClient = &IndexerRPCClientMgr{active: rpc}
	node := setupDepositBridge(t, mgr, seedRGB11Name(t, mgr, issued.AssetName, "SEND"))
	m := mgr.rgbManager
	source := issued.OutPoints[0]
	if fromChange {
		// The first deposit stays settled below the fork. Its change funds the second.
		id, err := mgr.DepositWithContract(dest, issued.AssetName.String(), "500", 2)
		require.NoError(t, err)
		first, err := m.projectionStore.LoadPendingTransfer(node.deposit.TransferID)
		require.NoError(t, err)
		tx, err := decodeRGB11BroadcastTx(first.SignedTx)
		require.NoError(t, err)
		block, _ := spliceWitnessBlock(t, evidence.tip, tx, 26)
		evidence.confirmAt(id, block)
		history = append(history, block)
		_, err = mgr.RefreshRGB11State(ctx)
		require.NoError(t, err)
		first, err = m.projectionStore.LoadPendingTransfer(first.State.TransferID)
		require.NoError(t, err)
		require.Equal(t, "settled", first.State.Status)
		changes := rgb11PendingChangeOutpoints(first)
		require.Len(t, changes, 1)
		source = changes[0]
	}
	txid, err := mgr.DepositWithContract(dest, issued.AssetName.String(), "500", 2)
	require.NoError(t, err)
	_, err = mgr.RefreshRGB11State(ctx)
	require.NoError(t, err)
	pending, err := m.projectionStore.LoadPendingTransfer(node.deposit.TransferID)
	require.NoError(t, err)
	require.Equal(t, txid, pending.State.WitnessTxID)
	require.Equal(t, "pending", pending.State.Status)
	require.Equal(t, "accepted-out-of-band", pending.State.AckStatus)
	require.Contains(t, pending.State.InputOutPoints, source)
	input, err := m.projectionStore.LoadProof(source, issued.AssetName)
	require.NoError(t, err)
	require.Equal(t, "spending", input.Status)
	old := l1CarrierFixturePoint(evidence.tip.Height+1, "pre-fork deposit tip")
	tip := l1CarrierFixtureTip(old, append(history, old), nil)
	checkpoint, err := buildRGB11L1MonitorCheckpoint(tip.point, tip.hashAt)
	require.NoError(t, err)
	require.NoError(t, m.saveRGB11L1MonitorCheckpoint(checkpoint))
	return &node.deposit, history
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
	for _, point := range pending.State.InputOutPoints {
		require.NotContains(t, locks, point, "settled deposit input must not be relocked")
	}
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
