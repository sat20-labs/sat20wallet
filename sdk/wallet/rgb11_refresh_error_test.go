package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

// Both indexer entry points use the same per-transaction wire response.
type rgbMissingTxRPC struct {
	*rgbPendingRPC
	missingError string
	batchError   string
	replays      [][]byte
	atAbsence    int32
	replayReads  int32
}

func (r *rgbMissingTxRPC) spliceTxAbsent(id string) (bool, error) {
	row, err := r.GetBitcoinTxStatus(id)
	if err != nil {
		return false, err
	}
	r.atAbsence = r.cold.batches.Load()
	return decodeSpliceTxAbsence(id, &spliceTxStatusRow{BitcoinTxStatus: *row, Present: &row.Exists})
}

func (r *rgbMissingTxRPC) BroadcastBitcoinTx(raw []byte) (string, error) {
	r.replayReads += r.cold.batches.Load() - r.atAbsence
	r.replays = append(r.replays, bytes.Clone(raw))
	return "", context.DeadlineExceeded
}

func (r *rgbMissingTxRPC) GetBitcoinTxStatuses(ids []string) (map[string]*indexerwire.BitcoinTxStatus, error) {
	rows, err := r.rgbPendingRPC.GetBitcoinTxStatuses(ids)
	for _, row := range rows {
		if !row.Exists {
			row.Error = r.missingError
			if len(ids) > 1 && r.batchError != "" {
				row.Error = r.batchError
			}
		}
	}
	return rows, err
}

func (r *rgbMissingTxRPC) GetBitcoinTxStatus(id string) (*indexerwire.BitcoinTxStatus, error) {
	rows, err := r.GetBitcoinTxStatuses([]string{id})
	return rows[id], err
}

func (r *rgbMissingTxRPC) GetBitcoinUTXOStatus(point string) (*indexerwire.BitcoinUTXOStatus, error) {
	return r.cold.GetBitcoinUTXOStatus(point)
}

func TestRGB11MonitorMissingSendDoesNotBlockSettlement(t *testing.T) {
	t.Run("unspent", func(t *testing.T) { testMissingRGBSend(t, false) })
	t.Run("spent", func(t *testing.T) { testMissingRGBSend(t, true) })
}

func testMissingRGBSend(t *testing.T, spent bool) {
	old := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = old })
	ctx := context.Background()
	chain := newCoreE2EChain()
	rpc := &coreE2EL1Indexer{chain: chain}
	sender := newRGB11FlowManager(t, NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", GetChainParam()), rpc, chain, 950)
	receiver := newRGB11FlowManager(t, NewInternalWalletWithMnemonic(coreE2EReceiverMnemonic, "", GetChainParam()), rpc, chain, 951)
	m := sender.rgbManager
	m.scopeStates.stopReconciliations()
	receiver.rgbManager.scopeStates.stopReconciliations()
	chain.fund(t, sender.wallet.GetAddress(), 4)
	hash, err := rpc.GetBlockHash(95)
	require.NoError(t, err)
	for id, status := range chain.status {
		status.BlockHeight, status.BlockHash = 95, hash
		chain.status[id] = status
	}
	issued, err := sender.IssueRGB11Asset(ctx, RGB11IssueRequest{Schema: "NIA", Ticker: "SEND", Name: "Independent sends", Amounts: []uint64{100, 100}})
	require.NoError(t, err)
	send := func() *RGB11PreparedTransfer {
		t.Helper()
		invoice, err := receiver.rgbManager.CreateRGB11Invoice(RGB11InvoiceRequest{
			Mode: "witness", TransportMode: "out-of-band", ContractID: issued.ContractID,
			AmountRaw: "100", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
		})
		require.NoError(t, err)
		tx, err := sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1})
		require.NoError(t, err)
		id, err := sender.BroadcastRGB11OutOfBand([]string{tx.State.TransferID})
		require.NoError(t, err)
		require.Equal(t, tx.TxID, id)
		return tx
	}
	first, second := send(), send()
	_, err = sender.RefreshRGB11State(ctx)
	require.NoError(t, err)
	check := func(tx *RGB11PreparedTransfer, want string) {
		t.Helper()
		journal, err := m.projectionStore.LoadPendingTransfer(tx.State.TransferID)
		require.NoError(t, err)
		require.Equal(t, want, journal.State.Status)
		require.Equal(t, tx.TxID, journal.State.WitnessTxID)
		if want == "pending" {
			require.NotEmpty(t, journal.ReservationID)
			locks := sender.utxoLockerL1.GetLockedUtxoList()
			for _, point := range journal.State.InputOutPoints {
				require.NotNil(t, locks[point])
				require.Equal(t, journal.ReservationID, locks[point].ReservationID)
			}
		}
	}
	check(first, "pending")
	check(second, "pending")
	tip, err := sender.readBitcoinMonitorTip()
	require.NoError(t, err)
	e := &rgb11ArchivedSpliceFixtureEvidence{coreE2EChain: chain, tip: l1CarrierPoint(tip.point)}
	source := &rgbMissingTxRPC{rgbPendingRPC: &rgbPendingRPC{
		spliceFallbackRPC: &spliceFallbackRPC{IndexerRPCClient: rpc, e: e, tip: tip},
		cold:              &coreColdL1Indexer{coreE2EL1Indexer: rpc},
	}, missingError: "-5: No such mempool or blockchain transaction. Use gettransaction for wallet transactions."}
	m.evidence = newIndexerBitcoinEvidenceProvider(source)
	tip.source = source
	tick := func() error { return sender.observeRGBScope(ctx, m, tip, nil) }
	// The transaction can disappear before the indexer reports its inputs free.
	raw := chain.raw[first.TxID]
	delete(chain.raw, first.TxID)
	chain.status[first.TxID] = rgb11wallet.BitcoinTxStatus{TxID: first.TxID}
	if !spent {
		for _, point := range first.State.InputOutPoints {
			delete(chain.spent, point)
		}
	}
	e.confirmAt(second.TxID, l1CarrierPoint(tip.point))
	// A backend failure during batch revalidation must abort publication.
	const loading = "-28: Loading block index"
	source.batchError = loading
	require.ErrorContains(t, tick(), loading)
	require.Empty(t, source.replays)
	check(first, "pending")
	check(second, "pending")
	source.batchError = ""
	require.NoError(t, tick())
	check(first, "pending")
	check(second, "settled")
	require.NoError(t, m.requireRGB11CurrentL1Branch())

	key := m.rgb11ScopeKey()
	revision := m.scopeStates.revisions[key]
	for range 3 {
		require.NoError(t, tick())
		require.Equal(t, revision, m.scopeStates.revisions[key], "repeated absence must not invalidate the snapshot")
	}
	require.Len(t, source.replays, 1, "one attempt despite a lost reply")
	require.Equal(t, raw, source.replays[0])
	require.Zero(t, source.replayReads, "replay must not fetch the inputs again")

	source.missingError = loading
	_, err = m.evidence.GetTxStatus(first.TxID)
	require.ErrorContains(t, err, loading)
	check(first, "pending")
	check(second, "settled")
	chain.raw[first.TxID] = raw
	for _, point := range first.State.InputOutPoints {
		chain.spent[point] = first.TxID
	}
	chain.status[first.TxID] = rgb11wallet.BitcoinTxStatus{TxID: first.TxID, InMempool: true}
	require.NoError(t, tick())
	check(first, "pending")
	require.Equal(t, "ok", sender.GetRGB11ConsistencyStatus())
	e.confirmAt(first.TxID, l1CarrierPoint(tip.point))
	require.NoError(t, tick())
	check(first, "settled")
	require.Greater(t, m.scopeStates.revisions[key], revision)
	require.Equal(t, 2, chain.broadcastCount())
	require.Len(t, source.replays, 1)
}

func TestRGB11BlockMatchesPendingWitness(t *testing.T) {
	f := newRGB11PendingReceiveFixture(t)
	m := f.manager.rgbManager
	r, key := m.scopeStates, m.rgb11ScopeKey()
	r.resumeReconciliations()
	worker, started := r.startReconciliation(key)
	require.True(t, started)
	defer r.finishReconciliation(key, worker)
	apply := func(tx *wire.MsgTx, height int64) {
		block := wire.NewMsgBlock(&wire.BlockHeader{MerkleRoot: tx.TxHash()})
		require.NoError(t, block.AddTransaction(tx))
		require.NoError(t, f.manager.CheckL1BlockForCheckpoint(context.Background(), btcutil.NewBlock(block), height))
	}
	raw, err := f.flow.GetRawTx(f.state.WitnessTxID)
	require.NoError(t, err)
	tx, err := decodeRGB11BroadcastTx(raw)
	require.NoError(t, err)
	unrelated := tx.Copy()
	unrelated.TxIn[0].PreviousOutPoint.Index++
	apply(unrelated, 100)
	require.Empty(t, worker.wake)
	apply(tx, 101)
	require.Len(t, worker.wake, 1)
	require.Zero(t, f.probe.rawCalls+f.probe.statusCalls)
}

type historicalErrorEvidence struct {
	rgb11wallet.BitcoinEvidenceProvider
	outpoint        string
	failure         error
	hits            int
	persistent      bool
	disabled        bool
	keepStatus      bool
	unknown         bool
	unconfirmed     string
	unconfirmedHits int
	successor       string
	broadcasts      int
	rawUnavailable  bool
	rawFailure      error
	rawHits         int
}

func (e *historicalErrorEvidence) GetOutspend(outpoint string) (*rgb11wallet.BitcoinOutspend, error) {
	if !e.disabled && outpoint == e.outpoint && (e.hits == 0 || e.unknown || e.persistent) {
		e.hits++
		if e.unknown {
			return &rgb11wallet.BitcoinOutspend{Spent: true}, nil
		}
		return nil, e.failure
	}
	return e.BitcoinEvidenceProvider.GetOutspend(outpoint)
}

func (e *historicalErrorEvidence) GetTxStatus(txid string) (*rgb11wallet.BitcoinTxStatus, error) {
	if !e.disabled && txid == e.unconfirmed {
		e.unconfirmedHits++
		return &rgb11wallet.BitcoinTxStatus{TxID: txid, InMempool: true}, nil
	}
	if !e.disabled && !e.keepStatus && txid == e.successor {
		return &rgb11wallet.BitcoinTxStatus{TxID: txid, Confirmed: true, Confirmations: 12}, nil
	}
	return e.BitcoinEvidenceProvider.GetTxStatus(txid)
}

func (e *historicalErrorEvidence) GetRawTx(txid string) ([]byte, error) {
	if !e.disabled && e.rawUnavailable && txid == e.successor {
		e.rawHits++
		if e.rawFailure != nil {
			return nil, e.rawFailure
		}
		return nil, errors.New("successor raw transaction unavailable")
	}
	return e.BitcoinEvidenceProvider.GetRawTx(txid)
}

func (e *historicalErrorEvidence) Broadcast(raw []byte) (string, error) {
	e.broadcasts++
	return e.BitcoinEvidenceProvider.Broadcast(raw)
}

// The monitor and its history resolver must observe the same fork tip.
type rgbHistForkEvidence struct {
	*rgb11L1MonitorEvidence
	chain       *rgb11L1MonitorIndexer
	missingPair string
	broadcasts  int
}

func (e *rgbHistForkEvidence) readRGB11TxPair(id string) (*rgb11wallet.BitcoinTxStatus, []byte) {
	status, raw := e.rgb11L1MonitorEvidence.readRGB11TxPair(id)
	if id == e.missingPair {
		return nil, nil
	}
	return status, raw
}

func (e *rgbHistForkEvidence) Broadcast(raw []byte) (string, error) {
	e.broadcasts++
	return e.BitcoinEvidenceProvider.Broadcast(raw)
}

func (e *rgbHistForkEvidence) GetTip() (*rgb11wallet.BitcoinTip, error) {
	height := e.chain.GetSyncHeight()
	hash, err := e.chain.GetBlockHash(height)
	if err != nil {
		return nil, err
	}
	return &rgb11wallet.BitcoinTip{Height: int64(height), BlockHash: hash}, nil
}

// The test router serves Bitcoin Core directly. Keep the monitor and both
// witness reads pinned to that endpoint, including the retry after the fault.
type historyChainRPC struct {
	*conflictCoins
	pairs, rawByID, statusByID map[string]int
	missingPair                string
	broadcasts                 int
}

func (c *historyChainRPC) GetSyncHeight() int {
	tip, err := c.GetBitcoinTip()
	if err != nil {
		c.t.Errorf("read Bitcoin height: %v", err)
		return -1
	}
	return int(tip.Height)
}

func (c *historyChainRPC) GetBitcoinTxEvidence(ids []string) (map[string]*indexerwire.BitcoinTxEvidence, error) {
	rows, err := c.conflictCoins.GetBitcoinTxEvidence(ids)
	for _, id := range ids {
		c.pairs[id]++
	}
	if row := rows[c.missingPair]; c.missingPair != "" && err == nil && row != nil && row.Exists && row.Error == "" && row.RawTx != "" {
		delete(rows, c.missingPair)
		c.missingPair = ""
	}
	return rows, err
}

func (c *historyChainRPC) GetBitcoinRawTx(id string) (*indexerwire.BitcoinRawTx, error) {
	c.rawByID[id]++
	return c.conflictCoins.GetBitcoinRawTx(id)
}

func (c *historyChainRPC) GetBitcoinTxStatus(id string) (*indexerwire.BitcoinTxStatus, error) {
	c.statusByID[id]++
	return c.conflictCoins.GetBitcoinTxStatus(id)
}

func (c *historyChainRPC) BroadcastBitcoinTx(raw []byte) (string, error) {
	c.broadcasts++
	return c.conflictCoins.BroadcastBitcoinTx(raw)
}

func (c *historyChainRPC) emptyTip(miner string, parent *rgb11wallet.BitcoinTip) string {
	t := c.t
	t.Helper()
	var mined struct{ Hash string }
	require.NoError(t, json.Unmarshal([]byte(c.call("generateblock", miner, "[]")), &mined))
	var block struct {
		Height            int64
		PreviousBlockHash string
		Tx                []string
	}
	require.NoError(t, json.Unmarshal([]byte(c.call("getblock", mined.Hash, "1")), &block))
	require.Len(t, block.Tx, 1)
	require.Equal(t, parent.Height+1, block.Height)
	require.Equal(t, parent.BlockHash, block.PreviousBlockHash)
	require.Equal(t, mined.Hash, c.call("getbestblockhash"))
	return mined.Hash
}

// Substitute only the read view of one proof; do not persist invalid fixture
// bytes. The public store still performs its real decode and history binding.
type historicalProofReadDB struct {
	indexer.KVDB
	outpoint, validationHash string
	hits                     int
	disabled                 bool
}

func (d *historicalProofReadDB) BatchRead(prefix []byte, reverse bool, visit func([]byte, []byte) error) error {
	return d.KVDB.BatchRead(prefix, reverse, func(key, value []byte) error {
		if !d.disabled && strings.Contains(string(key), "proof-"+d.outpoint) {
			if bytes.Count(value, []byte(d.validationHash)) == 1 {
				value = bytes.Replace(value, []byte(d.validationHash), []byte(strings.Repeat("0", len(d.validationHash))), 1)
				d.hits++
			}
		}
		return visit(key, value)
	})
}

// Preserve the real atomic backend; this wrapper changes reads only.
func (d *historicalProofReadDB) NewAtomicWriteBatch() indexer.WriteBatch {
	return d.KVDB.(indexer.AtomicWriteBatchDB).NewAtomicWriteBatch()
}

func applyObservedRGB11HistoryBlock(t *testing.T, owner *Manager, pending *rgb11wallet.PendingTransfer, height int64) {
	t.Helper()
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(pending.SignedTx)); err != nil || !tx.HasWitness() || tx.TxID() != pending.State.WitnessTxID {
		t.Fatalf("fixture block must carry the exact signed RGB witness: %v", err)
	}
	if err := owner.CheckL1Block(context.Background(), []*btcutil.Tx{btcutil.NewTx(&tx)}, height); err != nil {
		t.Fatalf("process fixture block %d: %v", height, err)
	}
}

func newRGB11HistoryErrorFixture(t *testing.T) (*Manager, *RGB11ImportResult, *rgb11AddressEvidence,
	*rgb11wallet.PendingTransfer, *rgb11wallet.PendingTransfer, string) {
	t.Helper()
	sender, recipient, imported, evidence, rpc := newRGB11ValidContractSpendFixture(t)
	sender.rgbManager.scopeStates.stopReconciliations()
	recipient.rgbManager.scopeStates.stopReconciliations()
	ctx := context.Background()
	firstBlock := l1CarrierFixturePoint(1, "historical RGB first spend")
	secondBlock := l1CarrierPoint{Height: 2, Hash: strings.Repeat("a", 64)}
	makeConfirmed := func(amount string, block l1CarrierPoint) *rgb11wallet.PendingTransfer {
		t.Helper()
		request, err := recipient.rgbManager.CreateRGB11Invoice(RGB11InvoiceRequest{
			Mode: "witness", TransportMode: "out-of-band", ContractID: imported.ContractID,
			AmountRaw: amount, WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := sender.rgbManager.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: request.Invoice, FeeRate: 2, MinConfirmations: 1})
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
		senderScript, err := AddrToPkScript(sender.wallet.GetAddress(), GetChainParam())
		if err != nil {
			evidence.mu.Unlock()
			t.Fatal(err)
		}
		for vout, output := range tx.TxOut {
			outpoint := fmt.Sprintf("%s:%d", txid, vout)
			evidence.utxos[outpoint] = &rgb11wallet.BitcoinUTXO{OutPoint: outpoint, Value: output.Value, PkScript: output.PkScript, Confirmations: 6}
			if bytes.Equal(output.PkScript, senderScript) {
				item := indexer.NewTxOutput(output.Value)
				item.OutPointStr, item.OutValue.PkScript = outpoint, output.PkScript
				rpc.outputs[outpoint] = item
			}
		}
		for outpoint, output := range rpc.outputs {
			rpc.plain = append(rpc.plain, &indexerwire.TxOutputInfo{OutPoint: outpoint, Value: output.OutValue.Value, PkScript: output.OutValue.PkScript})
		}
		evidence.mu.Unlock()
		status := &rgb11wallet.BitcoinTxStatus{TxID: txid, Confirmed: true, Confirmations: 1, BlockHeight: block.Height, BlockHash: block.Hash}
		evidence.statusMu.Lock()
		evidence.statuses[txid] = status
		evidence.statusMu.Unlock()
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
		return pending
	}
	first := makeConfirmed("20000", firstBlock)
	applyObservedRGB11HistoryBlock(t, sender, first, firstBlock.Height)
	second := makeConfirmed("10000", secondBlock)
	applyObservedRGB11HistoryBlock(t, sender, second, secondBlock.Height)
	seedAccountSettlementFrontier(t, sender, firstBlock, secondBlock)
	sender.rgbManager.evidence = &accountSettlementChain{rgb11AddressEvidence: evidence,
		tip: rgb11wallet.BitcoinTip{Height: secondBlock.Height, BlockHash: secondBlock.Hash}}
	proofs, err := sender.rgbManager.projectionStore.ListProofs()
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range second.State.InputOutPoints {
		for _, proof := range proofs {
			if input == proof.OutPoint && proof.WitnessTxID == first.State.WitnessTxID && proof.AssetName == imported.AssetName {
				if err := sender.rgbManager.rebuildRGB11Locks(); err != nil {
					t.Fatalf("rebuild settled history locks: %v", err)
				}
				if lock := sender.utxoLockerL1.GetLockedUtxoList()[input]; lock != nil {
					t.Fatalf("settled successor retained active input lock: %+v", lock)
				}
				expectedInputs, err := sender.rgbManager.rgb11ExpectedInputs()
				if err != nil || expectedInputs[input] != second.State.WitnessTxID {
					t.Fatalf("settled successor lost expected spend: txid=%q err=%v", expectedInputs[input], err)
				}
				controlBefore, controlBeforeErr := rgb11HistReadSnapshot(sender.rgbManager)
				controlLocks := sender.utxoLockerL1.GetLockedUtxoList()
				balanceBefore, err := sender.GetRGB11AssetBalance(&imported.AssetName)
				if err != nil {
					t.Fatal(err)
				}
				// Establish the fully checked history before measuring whether
				// later evidence errors alter the committed confirmations or locks.
				controlResult, controlRefreshErr := sender.rgbManager.RefreshRGB11State(context.WithValue(ctx, rgb11ReplayKey{}, true))
				controlAfter, controlAfterErr := rgb11HistReadSnapshot(sender.rgbManager)
				if controlBeforeErr != nil || controlAfterErr != nil {
					t.Logf("healthy refresh audit read error: before=%t after=%t", controlBeforeErr != nil, controlAfterErr != nil)
				} else {
					t.Logf("healthy refresh audit result=%+v err=%v snapshot_diff=%s lock_diff=%s",
						controlResult, controlRefreshErr, rgb11HistJSON(rgb11HistSnapshotDiff(controlBefore, controlAfter)),
						rgb11HistJSON(rgb11HistLockDiff(controlLocks, sender.utxoLockerL1.GetLockedUtxoList(), input, controlBefore, first, second)))
				}
				if controlRefreshErr != nil || sender.rgbManager.consistencyStatus != "ok" {
					t.Fatalf("healthy whole-history refresh failed: consistency=%s err=%v", sender.rgbManager.consistencyStatus, controlRefreshErr)
				}
				for _, pending := range []*rgb11wallet.PendingTransfer{first, second} {
					stored, err := sender.rgbManager.projectionStore.LoadPendingTransfer(pending.State.TransferID)
					if err != nil || stored.State.Status != "settled" {
						t.Fatalf("healthy whole-history refresh changed settled transfer: id=%s err=%v", pending.State.TransferID, err)
					}
				}
				balanceAfter, err := sender.GetRGB11AssetBalance(&imported.AssetName)
				if err != nil || balanceAfter == nil || balanceBefore == nil || balanceAfter.Cmp(balanceBefore) != 0 {
					t.Fatalf("healthy whole-history refresh changed balance: err=%v", err)
				}
				if lock := sender.utxoLockerL1.GetLockedUtxoList()[input]; lock != nil {
					t.Fatalf("healthy whole-history refresh revived settled input lock: %+v", lock)
				}
				return sender, imported, evidence, first, second, input
			}
		}
	}
	t.Fatal("second transaction did not consume first change")
	return nil, nil, nil, nil, nil, ""
}

// The exact still-owned change is identified from both real transactions.
// Historical outputs remain in recovery records but have no active markers.
func rgb11HistCarrierPoints(t *testing.T, snapshot *RGB11WalletSnapshot,
	first, second *rgb11wallet.PendingTransfer, spentChange string) (string, []string) {
	t.Helper()
	owned, err := rgb11wallet.OutputsFromProjectionSnapshot(snapshot.ProjectionRecords)
	if err != nil {
		t.Fatal(err)
	}
	historic := []string{spentChange}
	for _, point := range first.State.InputOutPoints {
		if owned[point] != nil {
			historic = append(historic, point)
		}
	}
	live := ""
	for _, point := range second.State.OutputOutPoints {
		if owned[point] != nil {
			if live != "" {
				t.Fatal("fixture owns more than one live successor")
			}
			live = point
		}
	}
	if len(historic) != 2 || owned[spentChange] == nil || !containsString(first.State.OutputOutPoints, spentChange) ||
		!containsString(second.State.InputOutPoints, spentChange) || live == "" ||
		owned[live].GetAsset(&first.State.Asset.Name).Value.Uint64() != 20000 ||
		owned[spentChange].GetAsset(&first.State.Asset.Name).Value.Uint64() != 30000 ||
		owned[historic[1]].GetAsset(&first.State.Asset.Name).Value.Uint64() != 50000 {
		t.Fatal("history fixture must hold 20k live and retain exact 30k/50k spent records")
	}
	return live, historic
}

func rgb11HistAssertLocks(t *testing.T, runtime *rgb11Manager, before, after map[string]*LockedUtxo,
	live string, historical []string, freezeLive bool) {
	t.Helper()
	want := make(map[string]*LockedUtxo, len(before))
	for point, lock := range before {
		want[point] = cloneLockedUtxo(lock)
	}
	if freezeLive {
		if want[live] == nil || want[live].Reason != sdkcommon.UtxoLockRGB {
			t.Fatal("missing original live carrier marker")
		}
		want[live].Reason = sdkcommon.UtxoLockRGBPending
	}
	for _, point := range historical {
		if after[point] != nil {
			t.Fatalf("retired history recreated active marker for %s", point)
		}
		if spent, unavailable := runtime.Manager.utxoLockerL1.l1InputState(point); !spent || !unavailable {
			t.Fatalf("retired history no longer excludes stale white-coin input %s", point)
		}
	}
	if !reflect.DeepEqual(want, after) {
		t.Fatal("history quarantine changed locks other than the precise live carrier")
	}
}

func rgb11HistAssertAmounts(t *testing.T, runtime *rgb11Manager, name indexer.AssetName,
	live string, historical []string, wantAvailable, wantFrozen uint64) {
	t.Helper()
	view, err := runtime.localL1AssetView()
	if err != nil {
		t.Fatal(err)
	}
	available, frozen := view.forScript(nil).Balance(name, nil)
	state, err := runtime.GetRGB11State()
	if err != nil || state == nil {
		t.Fatalf("detailed balance unavailable: %v", err)
	}
	amount := func(assets indexer.TxAssets) uint64 {
		asset, _ := assets.Find(&name)
		if asset == nil {
			return 0
		}
		return asset.Amount.Value.Uint64()
	}
	units := func(value *Decimal) uint64 {
		if value == nil {
			return 0
		}
		return value.Value.Uint64()
	}
	if units(available) != wantAvailable || units(frozen) != wantFrozen ||
		amount(state.AvailableAssets) != wantAvailable || amount(state.PendingAssets) != wantFrozen ||
		amount(state.Assets) != wantAvailable+wantFrozen {
		t.Fatalf("generic/detailed amount mismatch: available=%s frozen=%s detailed_available=%d detailed_pending=%d detailed_total=%d",
			available, frozen, amount(state.AvailableAssets), amount(state.PendingAssets), amount(state.Assets))
	}
	for _, point := range historical {
		if view.index.Output(point) != nil {
			t.Fatalf("spent history advertised as a current carrier: %s", point)
		}
	}
	seenLive := false
	for _, output := range state.Outputs {
		if containsString(historical, output.OutPointStr) {
			t.Fatalf("spent history advertised in detailed holdings: %s", output.OutPointStr)
		}
		seenLive = seenLive || output.OutPointStr == live
	}
	if seenLive != (wantAvailable+wantFrozen > 0) {
		t.Fatal("current detailed holdings did not match independently verified amount")
	}
}

func rgb11HistAssertData(t *testing.T, runtime *rgb11Manager,
	before *RGB11WalletSnapshot, balance *Decimal, asset *indexer.AssetName) {
	t.Helper()
	walletID, err := runtime.RGB11WalletID()
	if err != nil {
		t.Fatal(err)
	}
	// Read the actual local records under the normal reservation read lock.
	// Do not call a resolver or alter verification/error state while auditing.
	release := runtime.beginRGB11ReservationRead()
	after, err := runtime.readRGB11LocalLocked(walletID)
	release()
	if err != nil || before == nil || after == nil || before.Version != after.Version || rgb11SnapshotChanged(before, after) {
		t.Fatalf("history lost or rewrote durable recovery records: read_error=%t", err != nil)
	}
	current, err := runtime.GetRGB11AssetBalance(asset)
	if err != nil || balance == nil || current == nil || current.Cmp(balance) != 0 {
		t.Fatalf("history changed the original asset amount: read_error=%t", err != nil)
	}
}

func testRGB11RefreshHistoricalErrors(t *testing.T, manager *Manager, evidence rgb11wallet.BitcoinEvidenceProvider,
	first, second *rgb11wallet.PendingTransfer, spentChange string) {
	t.Helper()
	// Only branch replay revalidates settled history. Use the same refresh
	// context as handleL1Reorg for fault classification and its retry.
	replay := context.WithValue(context.Background(), rgb11ReplayKey{}, true)
	for _, kind := range []string{"settled_history_evidence_error", "unknown_spender", "invalid_binding", "inconsistent_parent_mempool_child_confirmed"} {
		t.Run(kind, func(t *testing.T) {
			manager, _, evidence, first, second, spentChange := newRGB11HistoryErrorFixture(t)
			originalRuntime := manager.rgbManager
			if kind == "invalid_binding" {
				if _, err := originalRuntime.RefreshRGB11State(context.Background()); err != nil {
					t.Fatalf("healthy baseline refresh: %v", err)
				}
				healthy, err := manager.GetRGB11State()
				if err != nil || healthy == nil || healthy.ConsistencyStatus != "ok" || len(healthy.AvailableAssets) == 0 {
					t.Fatalf("invalid proof fault requires a healthy spendable baseline: state_present=%t err=%v", healthy != nil, err)
				}
			}
			beforeSnapshot, beforeSnapshotErr := rgb11HistReadSnapshot(originalRuntime)
			if beforeSnapshotErr != nil {
				t.Fatal(beforeSnapshotErr)
			}
			live, historical := rgb11HistCarrierPoints(t, beforeSnapshot, first, second, spentChange)
			rgb11HistAssertAmounts(t, originalRuntime, first.State.Asset.Name, live, historical, 20000, 0)
			before, err := manager.rgbManager.projectionStore.LoadPendingTransfer(first.State.TransferID)
			if err != nil || before.State.Status != "settled" {
				t.Fatalf("invalid settled fixture: %v", err)
			}
			lock := manager.utxoLockerL1.GetLockedUtxoList()[spentChange]
			if lock != nil {
				t.Fatalf("settled successor fixture retained active input lock: %+v", lock)
			}
			sentinel := errors.New("historical outspend evidence temporarily unavailable")
			fault := &historicalErrorEvidence{BitcoinEvidenceProvider: evidence, outpoint: spentChange, failure: sentinel, successor: second.State.WitnessTxID, persistent: true, keepStatus: true}
			rawUnavailableErr := errors.New("successor raw transaction unavailable")
			if kind == "unknown_spender" {
				fault.unknown = true
				fault.rawUnavailable = true // No independent raw witness can identify the spender.
				fault.rawFailure = rawUnavailableErr
			}
			if kind == "inconsistent_parent_mempool_child_confirmed" {
				fault.unconfirmed = first.State.WitnessTxID
				fault.outpoint = "" // Keep the confirmed child facts; isolate the contradictory parent status.
			}
			var proofFault *historicalProofReadDB
			if kind == "invalid_binding" {
				proofs, err := manager.rgbManager.projectionStore.ListProofs()
				if err != nil {
					t.Fatal(err)
				}
				for _, proof := range proofs {
					if proof.OutPoint == spentChange {
						proofFault = &historicalProofReadDB{KVDB: manager.db, outpoint: spentChange, validationHash: proof.ValidationHash}
					}
				}
				if proofFault == nil {
					t.Fatal("missing old proof")
				}
				manager.db = proofFault // Fixed network scopes are created from the owning Manager DB.
				manager.rgbManager, err = newRGB11Manager(manager, proofFault, manager.utxoLockerL1, evidence)
				if err != nil {
					t.Fatal(err)
				}
				// Change the DB read provider only; retain the live verification state.
				manager.rgbManager.scopeStates = originalRuntime.scopeStates
				manager.rgbManager.consistencyStatus = originalRuntime.consistencyStatus
				if err := manager.rgbManager.selectRGB11Scope(); err != nil {
					t.Fatal(err)
				}
				fault.outpoint = "" // Real history binding failure, no evidence failure.
			}
			manager.rgbManager.evidence = fault
			beforeLocks := manager.utxoLockerL1.GetLockedUtxoList()
			balance, err := originalRuntime.GetRGB11AssetBalance(&first.State.Asset.Name)
			if err != nil {
				t.Fatal(err)
			}
			oldProofs, err := originalRuntime.projectionStore.ListProofs()
			if err != nil {
				t.Fatal(err)
			}
			if kind == "unknown_spender" {
				// Assert the precise raw-witness type at its real emitting API. The
				// aggregate refresh may first localize the missing consumer edge.
				proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(beforeSnapshot.ProjectionRecords)
				if err != nil {
					t.Fatal(err)
				}
				for index, proof := range proofs {
					t.Logf("history proof order index=%d target=%t first_input=%t second_output=%t", index, proof.OutPoint == spentChange,
						containsString(first.State.InputOutPoints, proof.OutPoint), containsString(second.State.OutputOutPoints, proof.OutPoint))
				}
				validator := rgb11wallet.NewRGB11ValidatorWithReveals(second.ChangeSeals...)
				if err := validator.ValidateHistoricalConsignment(context.Background(), second.LocalConsignment, evidence); err != nil {
					t.Fatalf("healthy successor history control: %v", err)
				}
				rawProbe := &historicalErrorEvidence{BitcoinEvidenceProvider: evidence,
					successor: second.State.WitnessTxID, rawUnavailable: true, rawFailure: rawUnavailableErr, keepStatus: true}
				rawErr := validator.ValidateHistoricalConsignment(context.Background(), second.LocalConsignment, rawProbe)
				if rawProbe.rawHits == 0 || !errors.Is(rawErr, coreconsignment.ErrWitnessUnresolved) || !strings.Contains(rawErr.Error(), rawUnavailableErr.Error()) || rawProbe.broadcasts != 0 {
					t.Fatalf("raw witness typed control mismatch: raw_hits=%d err=%v", rawProbe.rawHits, rawErr)
				}
				t.Logf("raw witness typed control witness_unresolved=%t raw_hits=%d broadcasts=%d",
					errors.Is(rawErr, coreconsignment.ErrWitnessUnresolved), rawProbe.rawHits, rawProbe.broadcasts)
			}
			t.Cleanup(func() {
				// Remove only the test read faults; never rewrite data or readiness.
				fault.disabled = true
				if proofFault != nil {
					proofFault.disabled = true
				}
			})
			refreshRuntime := manager.rgbManager
			liveDB, liveRegistry := manager.db, refreshRuntime.scopeStates
			if _, err := refreshRuntime.RefreshRGB11State(context.Background()); err != nil ||
				fault.hits != 0 || fault.rawHits != 0 || fault.unconfirmedHits != 0 || (proofFault != nil && proofFault.hits != 0) {
				t.Fatalf("idle refresh revisited settled history or failed: %v", err)
			}
			result, refreshErr := refreshRuntime.RefreshRGB11State(replay)
			after, err := refreshRuntime.projectionStore.LoadPendingTransfer(first.State.TransferID)
			if err != nil {
				t.Fatal(err)
			}
			afterLocks := manager.utxoLockerL1.GetLockedUtxoList()
			newProofs, err := originalRuntime.projectionStore.ListProofs()
			if err != nil {
				t.Fatal(err)
			}
			afterSnapshot, afterSnapshotErr := rgb11HistReadSnapshot(originalRuntime)
			failedBalance, balanceErr := originalRuntime.GetRGB11AssetBalance(&first.State.Asset.Name)
			balanceEqual := balanceErr == nil && balance != nil && failedBalance != nil && balance.Cmp(failedBalance) == 0
			candidateConsistency := refreshRuntime.consistencyStatus
			resultPresent := result != nil
			unresolved := -1
			if resultPresent {
				unresolved = result.Unresolved
			}
			proofHits := 0
			if proofFault != nil {
				proofHits = proofFault.hits
			}
			t.Logf("refresh diagnostic kind=%s error_type=%T error_present=%t sentinel=%t raw_unavailable=%t inconsistent=%t result_present=%t unresolved=%d consistency=%s pending_equal=%t state_equal=%t status_equal=%t witness_equal=%t receive_request_equal=%t consignment_equal=%t inputs_equal=%t outputs_equal=%t signed_tx_equal=%t signed_psbt_equal=%t change_seals_equal=%t reservation_equal=%t recipient_object_equal=%t local_object_equal=%t lock_set_equal=%t target_lock_present=%t proofs_equal=%t proof_counts_equal=%t balance_error=%t balance_equal=%t outspend_hits=%d raw_hits=%d proof_hits=%d mempool_hits=%d broadcasts=%d",
				kind, refreshErr, refreshErr != nil, errors.Is(refreshErr, sentinel), errors.Is(refreshErr, rawUnavailableErr), errors.Is(refreshErr, ErrRGB11Inconsistent), resultPresent, unresolved, candidateConsistency,
				reflect.DeepEqual(before, after), reflect.DeepEqual(before.State, after.State), before.State.Status == after.State.Status, before.State.WitnessTxID == after.State.WitnessTxID,
				before.State.ReceiveRequestID == after.State.ReceiveRequestID, before.State.ConsignmentHash == after.State.ConsignmentHash,
				reflect.DeepEqual(before.State.InputOutPoints, after.State.InputOutPoints), reflect.DeepEqual(before.State.OutputOutPoints, after.State.OutputOutPoints),
				reflect.DeepEqual(before.SignedTx, after.SignedTx), reflect.DeepEqual(before.SignedPSBT, after.SignedPSBT), reflect.DeepEqual(before.ChangeSeals, after.ChangeSeals),
				before.ReservationID == after.ReservationID, before.RecipientObjectHash == after.RecipientObjectHash, before.LocalObjectHash == after.LocalObjectHash,
				reflect.DeepEqual(beforeLocks, afterLocks), afterLocks[spentChange] != nil, reflect.DeepEqual(oldProofs, newProofs), len(oldProofs) == len(newProofs),
				balanceErr != nil, balanceEqual, fault.hits, fault.rawHits, proofHits, fault.unconfirmedHits, fault.broadcasts)
			if beforeSnapshotErr != nil || afterSnapshotErr != nil {
				t.Logf("snapshot audit read error kind=%s before=%t after=%t", kind, beforeSnapshotErr != nil, afterSnapshotErr != nil)
			} else {
				t.Logf("snapshot audit kind=%s diff=%s", kind,
					rgb11HistJSON(rgb11HistSnapshotDiff(beforeSnapshot, afterSnapshot)))
			}
			t.Logf("lock outpoint audit kind=%s diff=%s", kind,
				rgb11HistJSON(rgb11HistLockDiff(beforeLocks, afterLocks, spentChange, beforeSnapshot, first, second)))
			t.Logf("error type audit kind=%s witness_unresolved=%t invalid_proof=%t",
				kind, errors.Is(refreshErr, coreconsignment.ErrWitnessUnresolved), errors.Is(refreshErr, rgb11wallet.ErrInvalidProof))
			if result != nil {
				closure, _, valid := rgb11HistDependency(beforeSnapshot, spentChange)
				allInClosure, targetReported := valid, false
				for _, point := range result.Inconsistent {
					allInClosure = allInClosure && closure[point]
					targetReported = targetReported || point == spentChange
				}
				t.Logf("result count audit kind=%s settled=%d pending=%d reorged=%d conflicted=%d unresolved=%d inconsistent_count=%d dependency_decoded=%t inconsistent_in_closure=%t target_reported=%t",
					kind, result.Settled, result.Pending, result.Reorged, result.Conflicted, result.Unresolved, len(result.Inconsistent), valid, allInClosure, targetReported)
			}
			if refreshErr != nil {
				t.Logf("bounded error context: %.700s", refreshErr.Error())
			}
			if kind == "unknown_spender" {
				if fault.rawHits == 0 {
					t.Fatal("refresh did not query the unavailable raw successor")
				}
				if errors.Is(refreshErr, coreconsignment.ErrWitnessUnresolved) {
					if !strings.Contains(refreshErr.Error(), rawUnavailableErr.Error()) {
						t.Fatal("witness-unresolved refresh lost its raw failure context")
					}
				} else {
					var unavailable rgb11wallet.ProofFault
					wantCause := fmt.Sprintf("RGB11 allocation %s has an unidentified spender", spentChange)
					if fault.hits == 0 || !errors.As(refreshErr, &unavailable) || unavailable.OutPoint != spentChange || unavailable.AssetName != first.State.Asset.Name || unavailable.Cause == nil || unavailable.Cause.Error() != wantCause {
						t.Fatalf("unknown spender lacks the exact localized consumer failure: raw_hits=%d err=%v", fault.rawHits, refreshErr)
					}
				}
			} else if kind == "invalid_binding" {
				if proofFault.hits == 0 || !errors.Is(refreshErr, rgb11wallet.ErrInvalidProof) {
					t.Fatalf("binding classification mismatch: proof_hits=%d err=%v", proofFault.hits, refreshErr)
				}
			} else if kind == "inconsistent_parent_mempool_child_confirmed" {
				if fault.unconfirmedHits == 0 {
					t.Fatal("mempool parent status was not queried")
				}
			} else if fault.hits == 0 {
				t.Fatal("target evidence fault did not fire")
			}
			if after.State.Status != "settled" || !errors.Is(refreshErr, ErrRGB11Inconsistent) {
				t.Fatalf("atomic historical validation failure changed lifecycle or disappeared: status=%s", after.State.Status)
			}
			if kind == "settled_history_evidence_error" && !errors.Is(refreshErr, sentinel) {
				t.Fatal("sentinel cause lost")
			}
			if kind == "settled_history_evidence_error" {
				if !strings.Contains(refreshErr.Error(), spentChange) {
					t.Fatal("error lost the failing producer outpoint context")
				}
			} else if kind == "inconsistent_parent_mempool_child_confirmed" &&
				!strings.Contains(refreshErr.Error(), first.State.WitnessTxID) && !strings.Contains(refreshErr.Error(), spentChange) {
				t.Fatal("error lost the inconsistent producer transaction context")
			}
			if candidateConsistency != "broken" {
				t.Fatalf("consistency=%s", candidateConsistency)
			}
			state, stateErr := manager.GetRGB11State()
			if stateErr != nil || state == nil || state.ConsistencyStatus != "broken" {
				t.Fatalf("history diagnostic not reported: state_present=%t err=%v", state != nil, stateErr)
			}
			// Partial diagnostics are distinct from committed lifecycle changes.
			if result == nil || result.Settled != 0 || result.Pending != 0 || result.Reorged != 0 || result.Conflicted != 0 || result.Unresolved != 0 || len(result.Inconsistent) == 0 {
				t.Fatal("history fault lacks partial diagnostics or claims a lifecycle change")
			}
			closure, _, valid := rgb11HistDependency(beforeSnapshot, spentChange)
			seen := make(map[string]bool)
			for _, point := range result.Inconsistent {
				if !valid || !closure[point] || seen[point] {
					t.Fatal("partial diagnostic escaped the original dependency closure or repeated a carrier")
				}
				seen[point] = true
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("failed candidate result/snapshot mismatch: result_present=%t unresolved=%d pending_equal=%t", resultPresent, unresolved, reflect.DeepEqual(before, after))
			}
			freezeLive := kind == "unknown_spender" // this variant also removes C2's own witness
			wantAvailable, wantFrozen := uint64(20000), uint64(0)
			if freezeLive {
				wantAvailable, wantFrozen = 0, 20000
			}
			rgb11HistAssertAmounts(t, originalRuntime, first.State.Asset.Name, live, historical, wantAvailable, wantFrozen)
			rgb11HistAssertLocks(t, originalRuntime, beforeLocks, afterLocks, live, historical, freezeLive)
			rgb11HistAssertData(t, originalRuntime, beforeSnapshot, balance, &first.State.Asset.Name)
			if !reflect.DeepEqual(oldProofs, newProofs) {
				t.Fatal("failed candidate changed the proof set")
			}
			if fault.broadcasts != 0 {
				t.Fatal("refresh broadcast a transaction")
			}
			successor, err := originalRuntime.projectionStore.LoadPendingTransfer(second.State.TransferID)
			if err != nil || successor.State.Status != "settled" {
				t.Fatal("independent successor changed")
			}
			if balanceErr != nil || !balanceEqual {
				t.Fatal("failed candidate changed wallet balance")
			}
			// Remove only the fault. Retry with this exact live runtime/DB/registry.
			fault.disabled = true
			if proofFault != nil {
				proofFault.disabled = true
			}
			if _, err := refreshRuntime.RefreshRGB11State(replay); err != nil {
				t.Fatalf("recovered retry: %v", err)
			}
			if manager.rgbManager != refreshRuntime || manager.db != liveDB || refreshRuntime.scopeStates != liveRegistry || refreshRuntime.consistencyStatus != "ok" || len(refreshRuntime.rgb11ScopeState().ProofFaults) != 0 {
				t.Fatal("same-runtime retry did not clear the real error")
			}
			recovered, err := manager.GetRGB11State()
			if err != nil || recovered == nil || recovered.ConsistencyStatus != "ok" || len(recovered.AvailableAssets) == 0 {
				t.Fatalf("healthy retry did not restore usable ownership: state_present=%t err=%v", recovered != nil, err)
			}
			rgb11HistAssertData(t, refreshRuntime, beforeSnapshot, balance, &first.State.Asset.Name)
			if !reflect.DeepEqual(beforeLocks, manager.utxoLockerL1.GetLockedUtxoList()) || fault.broadcasts != 0 {
				t.Fatal("healthy retry changed the original locks or broadcast a transaction")
			}
			for _, id := range []string{first.State.TransferID, second.State.TransferID} {
				stored, err := refreshRuntime.projectionStore.LoadPendingTransfer(id)
				if err != nil || stored.State.Status != "settled" {
					t.Fatalf("retry changed history: %s err=%v", id, err)
				}
			}
			newBalance, err := refreshRuntime.GetRGB11AssetBalance(&first.State.Asset.Name)
			if err != nil || newBalance.Cmp(balance) != 0 {
				t.Fatal("balance changed")
			}
		})
	}
	// A single failed observation can recover before publication. Keep this
	// separate from the cases that require a continuously observable error.
	t.Run("transient_evidence_recovers", func(t *testing.T) {
		manager, imported, evidence, _, _, spentChange := newRGB11HistoryErrorFixture(t)
		runtime := manager.rgbManager
		before, err := rgb11HistReadSnapshot(runtime)
		if err != nil {
			t.Fatal(err)
		}
		locks := manager.utxoLockerL1.GetLockedUtxoList()
		balance, err := runtime.GetRGB11AssetBalance(&imported.AssetName)
		if err != nil {
			t.Fatal(err)
		}
		fault := &historicalErrorEvidence{BitcoinEvidenceProvider: evidence, outpoint: spentChange,
			failure: errors.New("one historical observation unavailable"), keepStatus: true}
		runtime.evidence = fault
		for attempt := 0; attempt < 2; attempt++ {
			result, err := runtime.RefreshRGB11State(replay)
			if err != nil || result == nil || result.Settled != 0 || result.Pending != 0 || result.Reorged != 0 || result.Conflicted != 0 || result.Unresolved != 0 || len(result.Inconsistent) != 0 || fault.hits != 1 || runtime.consistencyStatus != "ok" || len(runtime.rgb11ScopeState().ProofFaults) != 0 {
				t.Fatalf("single observation did not recover safely: attempt=%d hits=%d err=%v", attempt, fault.hits, err)
			}
			rgb11HistAssertData(t, runtime, before, balance, &imported.AssetName)
			if manager.rgbManager != runtime || !reflect.DeepEqual(locks, manager.utxoLockerL1.GetLockedUtxoList()) || fault.broadcasts != 0 {
				t.Fatal("transient recovery changed runtime, locks, or broadcast a transaction")
			}
		}
	})
	// A shallow reorg above the two witness blocks still requires paired
	// Bitcoin evidence for the live change before the client accepts the tip.
	t.Run("background_error_visible", func(t *testing.T) {
		fault := &historyChainRPC{conflictCoins: newConflictCore(t), pairs: make(map[string]int),
			rawByID: make(map[string]int), statusByID: make(map[string]int)}
		evidence := &indexerBitcoinEvidenceProvider{client: fault, genesis: GetChainParam().GenesisHash.String()}
		remote := newRGB11MemoryDKVSHTTP()
		node := newRGB11MessageNodeClient(remote)
		manager := newRGB11ActivatedFlowAccount(t, coreE2ESenderMnemonic, remote, node, evidence, fault)
		recipient := newRGB11ActivatedFlowAccount(t, coreE2EReceiverMnemonic, remote, node, evidence, fault)
		imported := fault.issue(manager, recipient, remote)
		funding, err := evidence.GetTip()
		require.NoError(t, err)
		// The client processes each signed spend before its change can be
		// selected as the next input. Keep both confirmations below the fork.
		settle := func(amount string, height int64) *rgb11wallet.PendingTransfer {
			t.Helper()
			send := prepareChainSend(t, manager, recipient, imported.ContractID, amount)
			id := send.State.TransferID
			txid, err := manager.BroadcastRGB11OutOfBand([]string{id})
			require.NoError(t, err)
			require.Equal(t, send.TxID, txid)
			block := fault.mine(txid)
			require.NoError(t, manager.handleRGB11L1MonitorTick(t.Context()))
			pending, err := manager.rgbManager.projectionStore.LoadPendingTransfer(id)
			require.NoError(t, err)
			require.Equal(t, "settled", pending.State.Status)
			require.Equal(t, txid, pending.State.WitnessTxID)
			status, err := evidence.GetTxStatus(txid)
			require.NoError(t, err)
			require.True(t, validRGB11ObservedTxStatus(status, txid) && status.Confirmed)
			require.Equal(t, height, status.BlockHeight)
			require.Equal(t, block, status.BlockHash)
			raw, err := evidence.GetRawTx(txid)
			require.NoError(t, err)
			require.True(t, bytes.Equal(raw, pending.SignedTx))
			return pending
		}
		first := settle("20000", funding.Height+1)
		changes := rgb11PendingChangeOutpoints(first)
		require.Len(t, changes, 1)
		spentChange := changes[0]
		second := settle("10000", funding.Height+2)
		require.Contains(t, second.State.InputOutPoints, spentChange)
		spends, err := manager.utxoLockerL1.loadCarrierSpendHistory()
		require.NoError(t, err)
		require.Equal(t, funding.Height+1, spends[imported.OutPoints[0]])
		require.Equal(t, funding.Height+2, spends[spentChange])
		parent, err := evidence.GetTip()
		require.NoError(t, err)
		require.Equal(t, funding.Height+2, parent.Height)
		old := fault.emptyTip(fault.miner, parent)
		require.Equal(t, 2, fault.broadcasts)
		clear(fault.pairs)
		before, err := rgb11HistReadSnapshot(manager.rgbManager)
		if err != nil {
			t.Fatal(err)
		}
		locks := manager.utxoLockerL1.GetLockedUtxoList()
		balance, err := manager.rgbManager.GetRGB11AssetBalance(&imported.AssetName)
		if err != nil {
			t.Fatal(err)
		}
		live, historical := rgb11HistCarrierPoints(t, before, first, second, spentChange)
		backgroundManager := manager.rgbManager
		registry := backgroundManager.scopeStates
		liveID := second.State.WitnessTxID
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := manager.handleRGB11L1MonitorTick(ctx); err != nil || len(fault.pairs) != 0 {
			t.Fatalf("healthy monitor visited settled history: pairs=%v err=%v", fault.pairs, err)
		}
		baseline, err := backgroundManager.loadRGB11L1MonitorCheckpoint()
		if err != nil || baseline.Tip.Hash != old || baseline.Tip.Height != parent.Height+1 {
			t.Fatalf("missing healthy monitor checkpoint: %v", err)
		}
		if err := backgroundManager.requireRGB11CurrentL1Branch(); err != nil {
			t.Fatalf("healthy branch was not ready before the fork: %v", err)
		}
		statusReads, rawReads := fault.statusByID[liveID], fault.rawByID[liveID]
		require.Equal(t, old, fault.call("getbestblockhash"))
		fault.call("invalidateblock", old)
		require.Equal(t, parent.BlockHash, fault.call("getbestblockhash"))
		replacement := fault.emptyTip(fault.call("getnewaddress"), parent)
		require.NotEqual(t, old, replacement)
		t.Logf("one-block fork at height=%d parent=%s old=%s replacement=%s", baseline.Tip.Height, parent.BlockHash, old, replacement)
		fault.missingPair = liveID
		if err := manager.handleRGB11L1MonitorTick(ctx); !errors.Is(err, errL1BranchRecoveryInProgress) {
			t.Fatalf("fork monitor accepted a missing witness pair: %v", err)
		}
		if fault.missingPair != "" || fault.pairs[liveID] != 1 || fault.statusByID[liveID] != statusReads || fault.rawByID[liveID] != rawReads {
			t.Fatal("fork did not request the live witness pair exactly once without scalar fallback")
		}
		checkpoint, err := backgroundManager.loadRGB11L1MonitorCheckpoint()
		if err != nil || !reflect.DeepEqual(checkpoint, baseline) {
			t.Fatalf("failed fork changed its checkpoint: %v", err)
		}
		state, err := backgroundManager.GetRGB11State()
		if err != nil || state == nil || state.SyncStatus != "reorging" {
			t.Fatalf("background fork was not observable: state_present=%t err=%v", state != nil, err)
		}
		if err := backgroundManager.requireRGB11CurrentL1Branch(); !errors.Is(err, errL1BranchRecoveryInProgress) {
			t.Fatalf("missing witness pair did not block signing on the fork: %v", err)
		}
		rgb11HistAssertData(t, backgroundManager, before, balance, &imported.AssetName)
		rgb11HistAssertAmounts(t, backgroundManager, imported.AssetName, live, historical, 20000, 0)
		rgb11HistAssertLocks(t, backgroundManager, locks, manager.utxoLockerL1.GetLockedUtxoList(), live, historical, false)
		if fault.broadcasts != 2 {
			t.Fatal("background fault broadcast a transaction")
		}
		if err := manager.handleRGB11L1MonitorTick(ctx); err != nil {
			t.Fatalf("same fork did not recover: %v", err)
		}
		if fault.pairs[liveID] != 2 || fault.statusByID[liveID] != statusReads || fault.rawByID[liveID] != rawReads {
			t.Fatal("retry did not read the exact live witness pair from the same source")
		}
		checkpoint, err = backgroundManager.loadRGB11L1MonitorCheckpoint()
		if err != nil || checkpoint.Tip.Height != baseline.Tip.Height || checkpoint.Tip.Hash != replacement {
			t.Fatalf("recovered fork checkpoint=%v err=%v", checkpoint, err)
		}
		state, err = backgroundManager.GetRGB11State()
		if err != nil || state == nil || state.SyncStatus != "idle" || state.ConsistencyStatus != "ok" || len(backgroundManager.rgb11ScopeState().ProofFaults) != 0 {
			t.Fatalf("same-runtime background retry did not recover: state_present=%t err=%v", state != nil, err)
		}
		if err := backgroundManager.requireRGB11CurrentL1Branch(); err != nil {
			t.Fatalf("verified replacement branch did not release the signing gate: %v", err)
		}
		rgb11HistAssertData(t, backgroundManager, before, balance, &imported.AssetName)
		rgb11HistAssertAmounts(t, backgroundManager, imported.AssetName, live, historical, 20000, 0)
		rgb11HistAssertLocks(t, backgroundManager, locks, manager.utxoLockerL1.GetLockedUtxoList(), live, historical, false)
		if manager.rgbManager != backgroundManager || backgroundManager.scopeStates != registry ||
			backgroundManager.evidence != evidence || manager.l1IndexerClient.getActiveIndexer() != fault || fault.broadcasts != 2 {
			t.Fatal("background retry replaced the runtime or Bitcoin source, or broadcast a transaction")
		}

		// A cold account alignment can complete while the replacement tip
		// is waiting for a witness. Neither settled spend changed blocks.
		coreReplayManagedOutbox(t, manager)
		fault.call("invalidateblock", replacement)
		next := fault.emptyTip(fault.call("getnewaddress"), parent)
		require.NotEqual(t, replacement, next)
		fault.missingPair = liveID
		require.ErrorIs(t, manager.handleRGB11L1MonitorTick(t.Context()), errL1BranchRecoveryInProgress)
		require.True(t, registry.resumeReconciliations())
		defer registry.stopReconciliations()
		registry.startColdStartup(backgroundManager.rgb11ScopeKey())
		require.NoError(t, manager.SyncAccountManagementState(t.Context()))
		registry.reconciliationWG.Wait()
		require.NotNil(t, backgroundManager.rgb11ScopeState().coldAligned)
		require.NoError(t, manager.handleRGB11L1MonitorTick(t.Context()))
		registry.reconciliationWG.Wait()
		saved, err := backgroundManager.loadRGB11L1MonitorCheckpoint()
		require.NoError(t, err)
		require.Equal(t, next, saved.Tip.Hash)
		require.NoError(t, backgroundManager.requireRGB11CurrentL1Branch())
		require.Nil(t, backgroundManager.rgb11ScopeState().coldAligned)
		// This fixture has no background view publisher. The next normal
		// tick publishes the cold check's result from local records.
		require.NoError(t, manager.handleRGB11L1MonitorTick(t.Context()))
		after, err := manager.utxoLockerL1.loadCarrierSpendHistory()
		require.NoError(t, err)
		require.Equal(t, spends, after)
		rgb11HistAssertData(t, backgroundManager, before, balance, &imported.AssetName)
		rgb11HistAssertAmounts(t, backgroundManager, imported.AssetName, live, historical, 20000, 0)
		require.Equal(t, 2, fault.broadcasts)
	})
}

// The receiving copy starts with no RGB bytes, no locks and no prior spend
// markers. Use the same wallet key in a completely separate DB, authenticate
// the real RGB closure again, and use a current accepted BTC tip that no
// longer retains the containing blocks for these older transfers.
func TestRGB11ColdRestoreProtectsOnlyProvenHistoryOutsideBitcoinWindow(t *testing.T) {
	sender, asset, original, first, second, carrier := newRGB11HistoryErrorFixture(t)
	snapshot, err := rgb11HistReadSnapshot(sender.rgbManager)
	if err != nil {
		t.Fatal(err)
	}
	// Send exactly the canonical recovery material used by the real
	// account backup, not a device-local pending journal with execution bits.
	packageValue, err := rgb11wallet.RecoveryPackageFromSnapshot(snapshot, 0)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := rgb11wallet.EncodeRecoveryPackage(packageValue)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := rgb11wallet.DecodeRecoveryPackage(encoded)
	if err != nil {
		t.Fatal(err)
	}
	portable, err := decoded.WalletSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	live, historical := rgb11HistCarrierPoints(t, snapshot, first, second, carrier)
	outputs, err := rgb11wallet.OutputsFromProjectionSnapshot(snapshot.ProjectionRecords)
	if err != nil {
		t.Fatal(err)
	}
	stale := make([]*indexerwire.TxOutputInfo, 0, len(historical))
	for _, point := range historical {
		output := outputs[point]
		stale = append(stale, &indexerwire.TxOutputInfo{OutPoint: point,
			Value: output.Value(), PkScript: bytes.Clone(output.OutValue.PkScript)})
	}
	at := l1CarrierFixturePoint(100, "fresh cold device current Bitcoin tip")
	chain := &accountSettlementChain{rgb11AddressEvidence: original, tip: rgb11wallet.BitcoinTip{Height: at.Height, BlockHash: at.Hash}}
	newCold := func(evidence rgb11wallet.BitcoinEvidenceProvider) *Manager {
		t.Helper()
		cold := newRGB11FlowManager(t, sender.wallet, sender.l1IndexerClient.getActiveIndexer(), evidence, sender.status.CurrentWallet)
		cold.rgbManager.scopeStates.stopReconciliations()
		assertRGBColdEmpty(t, cold)
		seedAccountSettlementFrontier(t, cold, at)
		for _, point := range historical {
			if spent, unavailable := cold.utxoLockerL1.l1InputState(point); spent || unavailable {
				t.Fatalf("cold fixture already has history for %s", point)
			}
		}
		return cold
	}

	probe := &rgb11L1MonitorEvidence{BitcoinEvidenceProvider: chain}
	cold := newCold(probe)
	if err := cold.rgbManager.importSelectedRGB11AccountRecoverySnapshot(portable); err != nil {
		t.Fatal(err)
	}
	locks := cold.utxoLockerL1.GetLockedUtxoList()
	spends, err := cold.utxoLockerL1.loadCarrierSpendHistory()
	if err != nil {
		t.Fatal(err)
	}
	consumers := []string{second.State.WitnessTxID, first.State.WitnessTxID}
	for i, point := range historical {
		status, err := original.GetTxStatus(consumers[i])
		spent, unavailable := cold.utxoLockerL1.l1InputState(point)
		if err != nil || status == nil || spends[point] <= 0 || spends[point] != status.BlockHeight ||
			!spent || !unavailable || locks[point] != nil {
			t.Fatalf("verified historical carrier did not retire at its exact spend with no active lock: %s %v", point, err)
		}
	}
	rgb11HistAssertAmounts(t, cold.rgbManager, asset.AssetName, live, historical, 20000, 0)
	if plain, err := cold.classifyL1PlainRows(stale, nil); err != nil || plain == nil || len(plain) != 0 {
		t.Fatalf("stale indexer rows exposed the retired RGB carriers as plain BTC: %v %v", plain, err)
	}

	// Keep the source, confirmation and exact outspend fixed. Replace only
	// the authentic key-path signature for the 30k carrier's input.
	id := second.State.WitnessTxID
	tx, err := decodeRGB11BroadcastTx(second.SignedTx)
	if err != nil || tx.TxID() != id {
		t.Fatalf("invalid signed fixture transaction: %v", err)
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(second.SignedPSBT), false)
	if err != nil || !sameRGB11UnsignedTx(tx, packet.UnsignedTx) || len(packet.Inputs) != len(tx.TxIn) {
		t.Fatalf("fixture PSBT does not describe the same transaction: %v", err)
	}
	prevouts := txscript.NewMultiPrevOutFetcher(nil)
	vin := -1
	for i, input := range tx.TxIn {
		prev := packet.Inputs[i].WitnessUtxo
		if prev == nil {
			t.Fatalf("fixture input %d has no original prevout", i)
		}
		prevouts.AddPrevOut(input.PreviousOutPoint, prev)
		if input.PreviousOutPoint.String() == carrier {
			vin = i
		}
	}
	if vin < 0 || len(tx.TxIn[vin].Witness) != 1 || len(tx.TxIn[vin].Witness[0]) != schnorr.SignatureSize {
		t.Fatal("fixture needs the original default-sighash Taproot key-path input")
	}
	prev := prevouts.FetchPrevOutput(tx.TxIn[vin].PreviousOutPoint)
	output := outputs[carrier]
	proof, err := sender.rgbManager.projectionStore.LoadProof(carrier, asset.AssetName)
	if err != nil || proof == nil || !sender.rgbManager.ownsRGB11Carrier(proof.CarrierBinding, nil) ||
		prev.Value != output.Value() || !bytes.Equal(prev.PkScript, output.OutValue.PkScript) ||
		!bytes.Equal(prev.PkScript, proof.CarrierBinding.ActualPkScript) {
		t.Fatalf("fixture input does not match the wallet's original RGB carrier: %v", err)
	}
	binding := proof.CarrierBinding
	change, index := rgb11CarrierPath(binding.DerivationIndex)
	key, _, err := sender.wallet.(*InternalWallet).getKey("P2TR", change, index)
	if err != nil || key == nil {
		t.Fatalf("derive the original input key: %v", err)
	}
	hash, err := txscript.CalcTaprootSignatureHash(txscript.NewTxSigHashes(tx, prevouts), txscript.SigHashDefault, tx, vin, prevouts)
	if err != nil {
		t.Fatal(err)
	}
	tweaked := txscript.TweakTaprootPrivKey(*key, binding.TapretRoot)
	sig, err := schnorr.Sign(tweaked, hash, schnorr.CustomNonce([32]byte{7, 3, 2}))
	if err != nil {
		t.Fatal(err)
	}
	alternate := tx.Copy()
	alternate.TxIn[vin].Witness = wire.TxWitness{sig.Serialize()}
	if !sameRGB11UnsignedTx(tx, alternate) || tx.WitnessHash() == alternate.WitnessHash() {
		t.Fatal("fixture must have the same txid and a different wtxid")
	}
	if err := VerifySignedTx(alternate, prevouts); err != nil {
		t.Fatalf("alternate witness failed independent Bitcoin script verification: %v", err)
	}
	var different bytes.Buffer
	if err := alternate.Serialize(&different); err != nil {
		t.Fatal(err)
	}

	unverified := newCold(probe)
	before, err := rgb11HistReadSnapshot(unverified.rgbManager)
	if err != nil {
		t.Fatal(err)
	}
	beforeLocks := unverified.utxoLockerL1.GetLockedUtxoList()
	rpc := unverified.l1IndexerClient.getActiveIndexer().(*rgb11FlowIndexer)
	chooseStale := func() ([]*TxOutput, error) {
		previous := rpc.plain
		defer func() { rpc.plain = previous }()
		rpc.plain = stale[:1]
		return unverified.SelectUtxosForFeeV2(unverified.wallet.GetAddress(), nil, stale[0].Value, false, false)
	}
	if selected, err := chooseStale(); err != nil || len(selected) != 1 || selected[0].OutPointStr != carrier {
		t.Fatalf("sole stale indexer row was not otherwise eligible for selection: %v %v", selected, err)
	}
	priorReads := probe.rawByID[id]
	importErr := func() error {
		original.mu.Lock()
		saved := original.rawTx[id]
		if !bytes.Equal(saved, second.SignedTx) {
			original.mu.Unlock()
			t.Fatal("source lost the original signed witness")
		}
		original.rawTx[id] = different.Bytes()
		original.mu.Unlock()
		defer func() {
			original.mu.Lock()
			original.rawTx[id] = saved
			original.mu.Unlock()
		}()
		return unverified.rgbManager.importSelectedRGB11AccountRecoverySnapshot(portable)
	}()
	if probe.rawByID[id] <= priorReads {
		t.Fatalf("restore did not read the different full witness: %v", importErr)
	}
	if original.broadcastCount != 0 {
		t.Fatal("cold restore broadcast a transaction")
	}
	fresh := NewUtxoLocker(unverified.db, rpc, unverified.utxoLockerL1.network)
	if err := fresh.Init(); err != nil {
		t.Fatal(err)
	}
	observedSpends, err := fresh.loadCarrierSpendHistory()
	if err != nil || observedSpends[carrier] != 0 {
		t.Fatalf("different full witness wrote a durable confirmed spend: %v", err)
	}
	spent, unavailable := fresh.l1InputState(carrier)
	if spent {
		t.Fatal("different full witness marked the historical carrier spent")
	}
	freshLocks := fresh.GetLockedUtxoList()
	if importErr != nil {
		after, err := rgb11HistReadSnapshot(unverified.rgbManager)
		reservations, resvErr := unverified.rgbManager.loadRGB11Reservations()
		if err != nil || resvErr != nil || len(reservations) != 0 || len(observedSpends) != 0 || unavailable ||
			!reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeLocks, freshLocks) {
			t.Fatalf("rejected restore partially published RGB data, reservations or custody: %v %v %v", importErr, err, resvErr)
		}
		t.Fatalf("valid alternate witness should permit a conservative restore: %v", importErr)
	}
	lock := freshLocks[carrier]
	if !unavailable || lock == nil || lock.Reason != sdkcommon.UtxoLockRGBPending ||
		lock.ReservationID != "" || lock.Owner != nil || lock.Value != 0 {
		t.Fatalf("unverified history lost custody or acquired an invented owner or amount: %+v", lock)
	}
	other := historical[1]
	if spent, unavailable := fresh.l1InputState(other); !spent || !unavailable ||
		observedSpends[other] != spends[other] || freshLocks[other] != nil || len(observedSpends) != len(spends)-1 {
		t.Fatal("alternate witness changed an unrelated historical spend marker")
	}
	if len(freshLocks) != len(locks)+1 {
		t.Fatal("alternate witness changed the set of unrelated active locks")
	}
	for point, want := range locks {
		got := freshLocks[point]
		if got == nil {
			t.Fatalf("alternate witness removed unrelated lock %s", point)
		}
		normalized := *got
		normalized.LockedTime = want.LockedTime // independent cold imports may use different timestamps
		if !reflect.DeepEqual(&normalized, want) {
			t.Fatalf("alternate witness changed unrelated lock %s", point)
		}
	}
	rgb11HistAssertAmounts(t, unverified.rgbManager, asset.AssetName, live, historical, 20000, 0)
	if selected, err := chooseStale(); err == nil || len(selected) != 0 {
		t.Fatalf("ordinary selection accepted the stale protected carrier: %v %v", selected, err)
	}
	t.Run("repeat-observation", func(t *testing.T) {
		// The alternate witness stays on chain across both refreshes.
		original.mu.Lock()
		saved := original.rawTx[id]
		original.rawTx[id] = different.Bytes()
		original.mu.Unlock()
		defer func() {
			original.mu.Lock()
			original.rawTx[id] = saved
			original.mu.Unlock()
		}()
		m := unverified.rgbManager
		ctx := context.Background()
		require.NoError(t, m.refreshRGB11OnHealthyTip(ctx))
		key := m.rgb11ScopeKey()
		revision := m.scopeStates.revisions[key]
		worker, err := m.fixedRGB11NetworkScope()
		require.NoError(t, err)
		ticks := 0
		m.evidence = rgbRefreshOverlap{probe, func() error {
			ticks++
			return worker.refreshRGB11OnHealthyTip(ctx)
		}}
		defer func() { m.evidence = probe }()
		_, err = m.refreshRGB11State(ctx)
		t.Logf("observations=%d revision=%d -> %d", ticks, revision, m.scopeStates.revisions[key])
		require.NoError(t, err)
		require.Positive(t, ticks)
		require.Equal(t, revision, m.scopeStates.revisions[key])
		require.Equal(t, lock, unverified.utxoLockerL1.GetLockedUtxoList()[carrier])
	})
	view, err := unverified.GetRGBView()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range view.Locks {
		if row.Outpoint == carrier && row.VerificationPending && row.Value == nil && len(row.Assets) == 0 {
			return
		}
	}
	t.Fatalf("unverified historical carrier is not individually diagnosed: %+v", view.Locks)
}
