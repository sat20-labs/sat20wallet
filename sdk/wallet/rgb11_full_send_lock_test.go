package wallet

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

type fullSendEvidence struct{ *rgbHistForkEvidence }

// The production indexer reports consumption without naming the spender.
func (e fullSendEvidence) GetOutspend(point string) (*rgb11wallet.BitcoinOutspend, error) {
	spend, err := e.rgbHistForkEvidence.GetOutspend(point)
	if err != nil || spend == nil {
		return nil, err
	}
	return &rgb11wallet.BitcoinOutspend{Spent: spend.Spent}, nil
}

func (e fullSendEvidence) spliceTxAbsent(id string) (bool, error) {
	s, err := e.GetTxStatus(id)
	return s != nil && !s.Confirmed && !s.InMempool, err
}

func TestRGB11FullSendRefresh(t *testing.T) {
	sender, recipient, imported, evidence, rpc := newRGB11GenericSendFixture(t)
	ctx := context.Background()
	balance, err := sender.GetRGB11AssetBalance(&imported.AssetName)
	if err != nil || balance.Value.Sign() <= 0 {
		t.Fatalf("balance=%v err=%v", balance, err)
	}
	request, err := recipient.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: imported.ContractID,
		AmountRaw: balance.Value.String(), WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{
		Invoice: request.Invoice, FeeRate: 2, MinConfirmations: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending.ChangeSeals) != 0 {
		t.Fatalf("full send has change seals: %d", len(pending.ChangeSeals))
	}
	sender.rgbManager.scopeStates.stopReconciliations()
	source := rgb11GenericFixtureSource(t, sender, imported)
	original := maps.Clone(evidence.utxos)
	chain := &rgb11L1MonitorIndexer{height: 10, hashes: rgb11MonitorHashes("old-", 10)}
	chain.hashes[1] = "test-tip"
	chain.hashes[5] = l1CarrierFixturePoint(5, "full send").Hash
	chain.hashes[10] = l1CarrierFixturePoint(10, "old tip").Hash
	probe := fullSendEvidence{&rgbHistForkEvidence{rgb11L1MonitorEvidence: &rgb11L1MonitorEvidence{BitcoinEvidenceProvider: evidence}, chain: chain}}
	id, err := sender.BroadcastRGB11OutOfBand([]string{pending.State.TransferID})
	require.NoError(t, err)
	require.Equal(t, prepared.TxID, id)
	pending, err = sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	require.NoError(t, err)
	sender.rgbManager.evidence = probe
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(pending.SignedTx)); err != nil {
		t.Fatal(err)
	}
	txid := tx.TxHash().String()
	evidence.mu.Lock()
	evidence.rawTx[txid] = append([]byte(nil), pending.SignedTx...)
	for _, input := range tx.TxIn {
		outpoint := input.PreviousOutPoint.String()
		evidence.spendingTx[outpoint] = txid
		delete(evidence.utxos, outpoint)
		delete(rpc.outputs, outpoint)
	}
	rpc.plain = nil
	for vout, output := range tx.TxOut {
		outpoint := fmt.Sprintf("%s:%d", txid, vout)
		evidence.utxos[outpoint] = &rgb11wallet.BitcoinUTXO{
			OutPoint: outpoint, Value: output.Value,
			PkScript: append([]byte(nil), output.PkScript...), Confirmations: 6,
		}
		view := indexer.NewTxOutput(output.Value)
		view.OutPointStr = outpoint
		view.OutValue.PkScript = append([]byte(nil), output.PkScript...)
		rpc.outputs[outpoint] = view
		rpc.plain = append(rpc.plain, &indexerwire.TxOutputInfo{
			OutPoint: outpoint, Value: output.Value,
			PkScript: append([]byte(nil), output.PkScript...),
		})
	}
	evidence.mu.Unlock()
	evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{
		TxID: txid, Confirmed: true, Confirmations: 6, BlockHeight: 5, BlockHash: chain.hashes[5],
	})

	result, err := sender.RefreshRGB11State(ctx)
	if err != nil {
		t.Fatalf("refresh full send: result=%+v err=%v", result, err)
	}
	stored, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	if err != nil || stored.State.Status != "settled" {
		t.Fatalf("state=%+v err=%v", stored, err)
	}
	locks := sender.utxoLockerL1.GetLockedUtxoList()
	for _, outpoint := range pending.State.InputOutPoints {
		if lock := locks[outpoint]; lock != nil {
			t.Fatalf("settled input remains locked: %s %+v", outpoint, lock)
		}
	}
	if sender.GetRGB11ConsistencyStatus() != "ok" {
		t.Fatalf("consistency=%s", sender.GetRGB11ConsistencyStatus())
	}

	// Even with no current carriers, a confirmed full send remains relevant.
	// Reopen the original DB and replace the branch beyond the former window.
	sender.l1IndexerClient = NewIndexerRPCClientMgr()
	sender.l1IndexerClient.Set(chain)
	require.NoError(t, sender.handleRGB11L1MonitorTick(ctx))
	require.Equal(t, int64(5), sender.utxoLockerL1.confirmedCarrierSpends[source])
	zero, err := sender.GetRGB11AssetBalance(&imported.AssetName)
	require.NoError(t, err)
	require.True(t, coreRGB11BalanceIsZero(zero))
	sender.utxoLockerL1 = NewUtxoLocker(sender.db, chain, L1_NETWORK_BITCOIN)
	require.NoError(t, sender.utxoLockerL1.Init())
	m, err := newRGB11Manager(sender, sender.db, sender.utxoLockerL1, probe)
	require.NoError(t, err)
	sender.rgbManager = m
	t.Cleanup(m.scopeStates.stopReconciliations)
	require.NoError(t, m.selectRGB11Scope())

	checkPending := func() {
		t.Helper()
		stored, err := m.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
		require.NoError(t, err)
		require.Equal(t, "pending", stored.State.Status)
		require.Equal(t, pending.ReservationID, stored.ReservationID)
		require.Equal(t, pending.SignedTx, stored.SignedTx)
		locks := sender.utxoLockerL1.GetLockedUtxoList()
		for _, point := range pending.State.InputOutPoints {
			require.NotNil(t, locks[point], point)
			require.Equal(t, pending.ReservationID, locks[point].ReservationID)
		}
		require.Zero(t, sender.utxoLockerL1.confirmedCarrierSpends[source])
	}

	// A replacement that keeps the original transaction in the mempool
	// must retain its own input protection until it is mined again.
	for h := 5; h <= chain.height; h++ {
		chain.hashes[h] = l1CarrierFixturePoint(int64(h), "pending").Hash
	}
	evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{TxID: txid, InMempool: true})
	db := &rgb11ForkSpliceScanDB{KVDB: sender.db}
	sender.db = db
	err = sender.handleRGB11L1MonitorTick(ctx)
	sender.db = db.KVDB
	require.NoError(t, err)
	checkPending()
	require.Zero(t, db.scans, "ordinary sends must not depend on channel reservations")
	chain.height = 12
	chain.hashes[11] = l1CarrierFixturePoint(11, "remined").Hash
	chain.hashes[12] = l1CarrierFixturePoint(12, "tip").Hash
	evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{
		TxID: txid, Confirmed: true, Confirmations: 2, BlockHeight: 11, BlockHash: chain.hashes[11],
	})
	require.NoError(t, sender.handleRGB11L1MonitorTick(ctx))
	require.Equal(t, int64(11), sender.utxoLockerL1.confirmedCarrierSpends[source])

	// The same signed send is mined later on a replacement branch.
	// One confirmation no longer meets the original settlement requirement.
	chain.hashes[11] = l1CarrierFixturePoint(11, "fork").Hash
	chain.hashes[12] = l1CarrierFixturePoint(12, "late").Hash
	evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{
		TxID: txid, Confirmed: true, Confirmations: 1, BlockHeight: 12, BlockHash: chain.hashes[12],
	})
	require.NoError(t, sender.handleRGB11L1MonitorTick(ctx))
	checkPending()

	chain.height++
	chain.hashes[13] = l1CarrierFixturePoint(13, "next").Hash
	evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{
		TxID: txid, Confirmed: true, Confirmations: 2, BlockHeight: 12, BlockHash: chain.hashes[12],
	})
	require.NoError(t, sender.handleRGB11L1MonitorTick(ctx))
	require.Equal(t, int64(12), sender.utxoLockerL1.confirmedCarrierSpends[source])
	stored, err = m.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	require.NoError(t, err)
	require.Equal(t, "settled", stored.State.Status)

	evidence.mu.Lock()
	evidence.utxos = original
	delete(evidence.rawTx, txid)
	for _, in := range tx.TxIn {
		delete(evidence.spendingTx, in.PreviousOutPoint.String())
	}
	evidence.mu.Unlock()
	evidence.setStatus(txid, rgb11wallet.BitcoinTxStatus{TxID: txid})
	for h := 2; h <= chain.height; h++ {
		chain.hashes[h] = l1CarrierFixturePoint(int64(h), "replacement").Hash
	}
	require.NoError(t, sender.handleRGB11L1MonitorTick(ctx))
	restored, err := sender.GetRGB11AssetBalance(&imported.AssetName)
	require.NoError(t, err)
	require.Equal(t, balance.String(), restored.String())
	require.True(t, sender.utxoLockerL1.IsLocked(source))
	require.Zero(t, sender.utxoLockerL1.confirmedCarrierSpends[source])
	_, err = sender.db.Read([]byte(sender.utxoLockerL1.rgb11CarrierSpendPrefix() + source))
	require.ErrorIs(t, err, indexer.ErrKeyNotFound)
	require.Equal(t, 1, evidence.broadcastCount)
}
