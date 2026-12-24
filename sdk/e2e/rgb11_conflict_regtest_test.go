package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Only the running wallet monitor observes the two branches. The sender
// submits once. The monitor may replay only that same signed transaction.
func TestRGB11ConflictRegtest(t *testing.T) {
	t.Run("original_confirmed", func(t *testing.T) { checkConflictFork(t, false) })
	t.Run("inputs_restored", func(t *testing.T) { checkConflictFork(t, true) })
}

func checkConflictFork(t *testing.T, restore bool) {
	t.Helper()
	configureLuckyPOSV2(t)
	f := newLuckyMgrFixture(t, "-unsafesqlitesync=1")
	a := conflictWallet(t, f, "ordinary-1")
	b := conflictWallet(t, f, "ordinary-2")
	index, ok := a.GetIndexerRPCClient().(*wallet.IndexerRPCClientMgr)
	require.True(t, ok)
	address := a.GetWallet().GetAddress()
	script, err := wallet.GetPkScriptFromAddress(address)
	require.NoError(t, err)
	carrier, fee, spare := conflictFunding(t, f, a, script)
	asset, _ := ensureRGB11RegtestNIA(t, a, b)
	var common int64
	var ancestor, miner string
	require.NoError(t, f.core.call("getblockcount", nil, &common))
	require.NoError(t, f.core.call("getbestblockhash", nil, &ancestor))
	require.NoError(t, f.coreWallet.call("getnewaddress", nil, &miner))
	proxyForkAwaitAnchor(t, a, common, ancestor)

	invoice, err := b.CreateRGB11Invoice(wallet.RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: asset.ContractID,
		AmountRaw: "1", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	transfer, err := a.PrepareRGB11Transfer(t.Context(), wallet.RGB11SendRequest{
		Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1,
	})
	require.NoError(t, err)
	id := transfer.State.TransferID
	receipt, err := b.PrepareRGB11Consignment(t.Context(), invoice.RequestID, []byte(transfer.RecipientConsignment))
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Equal(t, id, receipt.TransferID)
	prepared := proxyColdPending(t, a, id)
	if slices.Contains(prepared.State.InputOutPoints, spare) {
		fee, spare = spare, fee
	}
	require.ElementsMatch(t, []string{carrier, fee}, prepared.State.InputOutPoints)
	before := proxyForkLocks(t, a, address, prepared)

	// Sign while both real prevouts are available. Keep the competing
	// self-payment private until Core constructs the first branch.
	rival := wire.NewMsgTx(2)
	prev := txscript.NewMultiPrevOutFetcher(nil)
	var total int64
	inputs := slices.Clone(prepared.State.InputOutPoints)
	if restore {
		// On the new branch, spending just this coin prevents Core from
		// keeping the disconnected rival in its mempool.
		inputs = append(inputs, spare)
	}
	for _, point := range inputs {
		op, err := wire.NewOutPointFromString(point)
		require.NoError(t, err)
		out, err := a.GetBitcoinPrevOutput(point)
		require.NoError(t, err)
		prev.AddPrevOut(*op, out)
		rival.AddTxIn(wire.NewTxIn(op, nil, nil))
		total += out.Value
	}
	rival.AddTxOut(wire.NewTxOut(total-1000, script))
	rival, err = wallet.SignTxWithWallet(a.GetWallet(), rival, prev)
	require.NoError(t, err)
	var other *wire.MsgTx
	if restore {
		op, err := wire.NewOutPointFromString(spare)
		require.NoError(t, err)
		other = wire.NewMsgTx(2)
		other.AddTxIn(wire.NewTxIn(op, nil, nil))
		other.AddTxOut(wire.NewTxOut(prev.FetchPrevOutput(*op).Value-1000, script))
		other, err = wallet.SignTxWithWallet(a.GetWallet(), other, prev)
		require.NoError(t, err)
	}
	txid, err := a.BroadcastRGB11OutOfBand([]string{id})
	require.NoError(t, err)
	require.Equal(t, transfer.TxID, txid)
	require.NotEqual(t, rival.TxID(), txid)
	original := proxyColdPending(t, a, id)
	require.True(t, original.ReservationID == prepared.ReservationID)
	require.Equal(t, "accepted-out-of-band", original.State.AckStatus)
	var raw string
	require.NoError(t, f.core.call("getrawtransaction", []any{txid, false}, &raw))
	require.True(t, raw == hex.EncodeToString(original.SignedTx), "mempool must contain the exact signed journal transaction")
	signed := spRealDecodeTx(t, raw)
	require.Equal(t, txid, signed.TxID())
	require.Len(t, signed.TxIn, 2)
	for _, in := range signed.TxIn {
		require.Contains(t, prepared.State.InputOutPoints, in.PreviousOutPoint.String())
	}
	require.NoError(t, wallet.VerifySignedTx(signed, prev))
	require.NoError(t, f.core.call("getmempoolentry", []any{txid}, nil))
	t.Logf("phase=mempool txid=%s wtxid=%s common=%d:%s", txid, signed.WitnessHash(), common, ancestor)

	mine := func(tx *wire.MsgTx) string {
		t.Helper()
		var block struct{ Hash string }
		require.NoError(t, f.core.call("generateblock", []any{miner, []string{spRealTxHex(t, tx)}}, &block))
		require.Len(t, block.Hash, 64)
		return block.Hash
	}
	store := proxyColdStore(t, a)
	checkBranch := func(tx *wire.MsgTx, block string) {
		t.Helper()
		waitLuckyIndexer(t, f.primary, f.core)
		waitLuckyIndexer(t, f.backup, f.core)
		var confirmed proxyForkTx
		require.NoError(t, f.core.call("getrawtransaction", []any{tx.TxID(), true, block}, &confirmed))
		require.Positive(t, confirmed.Confirmations)
		require.Equal(t, block, confirmed.BlockHash)
		require.Equal(t, tx.WitnessHash().String(), confirmed.WitnessHash)
		require.True(t, spRealTxHex(t, tx) == confirmed.Hex)
		for height, want := range map[int64]string{common: ancestor, common + 1: block} {
			var hash string
			require.NoError(t, f.core.call("getblockhash", []any{height}, &hash))
			require.Equal(t, want, hash)
			got, err := index.GetBlockHash(int(height))
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
		status, err := index.GetBitcoinTxStatus(tx.TxID())
		require.NoError(t, err)
		require.True(t, status.Confirmed && status.BlockHeight == common+1 && status.BlockHash == block)
		indexed, err := index.GetBitcoinRawTx(tx.TxID())
		require.NoError(t, err)
		require.True(t, indexed.TxID == tx.TxID() && indexed.RawTx == confirmed.Hex)
		for _, in := range tx.TxIn {
			spent, err := index.IsUtxoSpent(in.PreviousOutPoint.String())
			require.NoError(t, err)
			require.True(t, spent)
		}
		t.Logf("phase=confirmed height=%d block=%s txid=%s wtxid=%s", common+1, block, tx.TxID(), tx.WitnessHash())
	}
	checkJournal := func(phase string) {
		t.Helper()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			row, err := store.ReadPendingTransferRecord(id)
			if assert.NoError(c, err) {
				assert.Equal(c, phase, row.State.Status)
				assert.Equal(c, original.State.AckStatus, row.State.AckStatus)
			}
		}, rpcReadyTimeout, 200*time.Millisecond, "running monitor must update the original journal")
		row := proxyColdPending(t, a, id)
		require.Equal(t, txid, row.State.WitnessTxID)
		require.True(t, row.ReservationID == original.ReservationID && bytes.Equal(row.SignedTx, original.SignedTx) &&
			bytes.Equal(row.SignedPSBT, original.SignedPSBT) && bytes.Equal(row.RecipientConsignment, original.RecipientConsignment))
		t.Logf("phase=journal status=%s ack=%s original_reservation=true", row.State.Status, row.State.AckStatus)
	}
	checkJournal("pending")
	old := mine(rival)
	checkBranch(rival, old)
	// Exercise a single-block rollback and a six-block rollback.
	depth, tip := 1, old
	if restore {
		depth = 6
		tip = mineOrdinaryBitcoinBlocks(t, f, depth-1)[depth-2]
	}
	oldHeight := common + int64(depth)
	previous, _ := proxyForkAwaitAnchor(t, a, oldHeight, tip)
	checkJournal("pending")
	// The client saves only the tip. checkBranch verifies the ancestor
	// and its child against both Core and the indexer on each branch.
	require.Equal(t, wallet.RGB11L1ChainPoint{Height: oldHeight, Hash: tip}, previous.Tip)
	t.Logf("phase=old-checkpoint height=%d block=%s depth=%d", oldHeight, tip, depth)
	proof, err := store.LoadProof(carrier, asset.AssetName)
	require.NoError(t, err)
	require.Equal(t, "spending", proof.Status)
	require.Len(t, original.ChangeSeals, 1)
	changePoint := txid + ":" + strconv.Itoa(int(original.ChangeSeals[0].Vout))
	change, err := store.LoadProof(changePoint, asset.AssetName)
	require.NoError(t, err)
	require.Equal(t, "orphaned", change.Status)
	require.Zero(t, rgb11RegtestBalance(t, a, asset.AssetName))
	require.Equal(t, before, proxyForkLocks(t, a, address, original), "pending spend must preserve every original lease")

	// Disconnect only the verified suffix of this private Regtest.
	var hash string
	require.NoError(t, f.core.call("getbestblockhash", nil, &hash))
	require.Equal(t, tip, hash)
	require.NoError(t, f.core.call("getblockhash", []any{common + 1}, &hash))
	require.Equal(t, old, hash)
	require.NoError(t, f.core.call("invalidateblock", []any{old}, nil))
	require.NoError(t, f.core.call("getbestblockhash", nil, &hash))
	require.Equal(t, ancestor, hash)
	next, want := signed, "settled"
	if restore {
		next, want = other, "pending"
	}
	replacement := mine(next)
	require.NotEqual(t, old, replacement)
	// Keep a replay in the mempool even if the monitor catches up while mining.
	var head string
	for range depth {
		var block struct{ Hash string }
		require.NoError(t, f.core.call("generateblock", []any{miner, []string{}}, &block))
		head = block.Hash
	}
	checkBranch(next, replacement)
	if restore {
		var pool []string
		require.NoError(t, f.core.call("getrawmempool", nil, &pool))
		require.NotContains(t, pool, rival.TxID())
		for _, in := range signed.TxIn {
			op := in.PreviousOutPoint
			var coin struct {
				Confirmations int
				Value         float64
				ScriptPubKey  struct{ Hex string }
			}
			require.NoError(t, f.core.call("gettxout", []any{op.Hash.String(), op.Index, false}, &coin))
			require.Positive(t, coin.Confirmations)
			require.Equal(t, hex.EncodeToString(script), coin.ScriptPubKey.Hex)
			require.Equal(t, prev.FetchPrevOutput(op).Value, int64(math.Round(coin.Value*1e8)))
		}
		t.Log("phase=inputs-restored confirmed_unspent=2")
	}
	t.Cleanup(func() {
		if t.Failed() {
			var last proxyForkAnchor
			raw, err := store.LoadLocalMetadata("dev-regtest-l1-monitor-v1")
			if err == nil && json.Unmarshal(raw, &last) == nil {
				t.Logf("phase=last-checkpoint wallet=%d:%s chain=%d:%s", last.Tip.Height, last.Tip.Hash, oldHeight+1, head)
			}
		}
	})
	checkJournal(want)
	anchor, _ := proxyForkAwaitAnchor(t, a, oldHeight+1, head)
	// The monitor commits its checkpoint before publishing the public status.
	start := time.Now()
	first := a.GetRGB11ConsistencyStatus()
	t.Logf("phase=consistency first=%s elapsed=%s", first, time.Since(start))
	if first != "ok" {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Equal(c, "ok", a.GetRGB11ConsistencyStatus())
		}, rpcReadyTimeout, 200*time.Millisecond, "running monitor must publish the recovered status")
	}
	t.Logf("phase=consistency confirmed_after=%s", time.Since(start))
	row, err := store.ReadPendingTransferRecord(id)
	require.NoError(t, err)
	require.Equal(t, want, row.State.Status)
	require.Equal(t, original.State.AckStatus, row.State.AckStatus)
	require.Equal(t, txid, row.State.WitnessTxID)
	require.NoError(t, f.core.call("getbestblockhash", nil, &hash))
	require.Equal(t, head, hash)
	meta, err := store.LoadLocalMetadata("dev-regtest-l1-monitor-v1")
	require.NoError(t, err)
	var current proxyForkAnchor
	require.NoError(t, json.Unmarshal(meta, &current))
	require.Equal(t, anchor.Tip, current.Tip)
	require.NoError(t, f.core.call("getblockhash", []any{previous.Tip.Height}, &hash))
	require.NotEqual(t, previous.Tip.Hash, hash)
	t.Logf("phase=new-checkpoint height=%d block=%s", oldHeight+1, head)
	require.Equal(t, "ok", a.GetRGB11ConsistencyStatus())
	if restore {
		require.Equal(t, before, proxyForkLocks(t, a, address, original), "recover the original input and change reservations")
		require.Eventually(t, func() bool {
			return f.core.call("getmempoolentry", []any{txid}, nil) == nil
		}, rpcReadyTimeout, 200*time.Millisecond)
		replayed, err := index.GetBitcoinRawTx(txid)
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(original.SignedTx), replayed.RawTx)
		block := mineOrdinaryBitcoinBlocks(t, f, 1)[0]
		proxyForkAwaitAnchor(t, a, oldHeight+2, block)
		checkJournal("settled")
	}
	change, err = store.LoadProof(changePoint, asset.AssetName)
	require.NoError(t, err)
	require.Equal(t, "settled", change.Status)
	require.Positive(t, change.Confirmations)
	require.Equal(t, rgb11RegtestNIAAmount-1, rgb11RegtestBalance(t, a, asset.AssetName))
	locks, err := a.GetLockedUtxoList(address)
	require.NoError(t, err)
	for _, lock := range locks {
		require.False(t, lock.ReservationID == original.ReservationID, "settled transfer retained an active lease")
	}
}

func conflictWallet(t *testing.T, f *luckyMgrFixture, role string) *wallet.Manager {
	t.Helper()
	m, closeWallet := newLuckyManager(t, f, true, f.seeds[role])
	t.Cleanup(closeWallet)
	attachRGB11RegtestWallet(t, m, f.network)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	_, err := m.RecoverAccountManagementFromRootMnemonic(ctx, f.seeds[role], rgb11RegtestWalletPassword)
	require.ErrorIs(t, err, wallet.ErrRootAccountNotFound)
	ensureRGB11RegtestAccountManagement(t, m)
	auth, err := m.ConfirmAccountStorage(wallet.AccountStorageTemporary, 100)
	require.NoError(t, err)
	ensureRGB11RegtestRecoveryPackage(t, m, auth)
	require.NoError(t, m.SyncAccountManagementState(ctx))
	require.NoError(t, m.SyncAccountRootWrapper(ctx))
	require.NoError(t, m.WaitAccountManagedDataReady(ctx))
	return m
}

// Regtest rewards through height 1000 are vintage. Retain the rare
// prefix with the miner and fund the carrier and two separate fee coins.
// Issuance selects vout 1 first. Its 330 sats alone cannot pay the fee.
func conflictFunding(t *testing.T, f *luckyMgrFixture, a *wallet.Manager, script []byte) (string, string, string) {
	t.Helper()
	const carrier, fee = 330, 100_000
	var height int
	require.NoError(t, f.core.call("getblockcount", nil, &height))
	blocks := mineOrdinaryBitcoinBlocks(t, f, 1120-height)
	waitLuckyIndexer(t, f.backup, f.core)
	var source *wallet.TxOutput
	for _, hash := range blocks[len(blocks)-120 : len(blocks)-100] {
		var block struct{ Tx []string }
		require.NoError(t, f.core.call("getblock", []any{hash, 1}, &block))
		require.NotEmpty(t, block.Tx)
		candidate, err := a.GetIndexerClient().GetTxOutput(block.Tx[0] + ":0")
		require.NoError(t, err)
		require.NotNil(t, candidate)
		_, tail, err := candidate.Cut(330)
		require.NoError(t, err)
		plain, _, err := tail.Cut(carrier + 2*fee)
		require.NoError(t, err)
		if len(plain.Assets) == 0 {
			source = candidate
			break
		}
	}
	require.NotNil(t, source, "mature reward must have a plain interval")
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(source.OutPoint(), nil, nil))
	tx.AddTxOut(wire.NewTxOut(330, source.OutValue.PkScript))
	tx.AddTxOut(wire.NewTxOut(carrier, script))
	tx.AddTxOut(wire.NewTxOut(fee, script))
	tx.AddTxOut(wire.NewTxOut(fee, script))
	tx.AddTxOut(wire.NewTxOut(source.OutValue.Value-330-carrier-2*fee-1000, source.OutValue.PkScript))
	var signed struct {
		Hex      string
		Complete bool
	}
	require.NoError(t, f.coreWallet.call("signrawtransactionwithwallet", []any{spRealTxHex(t, tx)}, &signed))
	require.True(t, signed.Complete)
	var id string
	require.NoError(t, f.core.call("sendrawtransaction", []any{signed.Hex}, &id))
	mineOrdinaryBitcoinBlocks(t, f, 1)
	waitLuckyIndexer(t, f.backup, f.core)
	coins := proxyColdPlainCoins(t, a, a.GetWallet().GetAddress())
	require.Contains(t, coins, id+":1")
	require.Contains(t, coins, id+":2")
	require.Contains(t, coins, id+":3")
	t.Logf("phase=funding confirmed_plain=%d", len(coins))
	return id + ":1", id + ":2", id + ":3"
}
