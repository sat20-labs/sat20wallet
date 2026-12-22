package wallet

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/indexer/common"
	indexerdb "github.com/sat20-labs/indexer/indexer/db"
	"github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/rejectlist"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/stretchr/testify/require"
)

// Observe the real wallet DB, including re-publication after a commit.
type rgbE2EIndexDB struct {
	common.KVDB
	scans atomic.Int64
	full  atomic.Int64
}

func (d *rgbE2EIndexDB) NewAtomicWriteBatch() common.WriteBatch {
	return d.KVDB.(common.AtomicWriteBatchDB).NewAtomicWriteBatch()
}
func (d *rgbE2EIndexDB) BatchRead(prefix []byte, reverse bool, visit func([]byte, []byte) error) error {
	key := string(prefix)
	if strings.HasPrefix(key, "rgb11-wallet-") && strings.HasSuffix(key, "-rgb11v2-") {
		d.full.Add(1)
	}
	if strings.HasPrefix(key, "rgb11-") || key == GetDBKeyPrefix()+DB_KEY_RESV+RESV_TYPE_RGB11+"-" {
		d.scans.Add(1)
	}
	return d.KVDB.BatchRead(prefix, reverse, visit)
}

func TestRGB11SharedChangeE2E(t *testing.T) {
	ctx := context.Background()
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })

	chain := newCoreE2EChain()
	remote := newRGB11MemoryDKVSHTTP()
	client := newRGB11MessageNodeClient(remote)
	cfg := coreE2EConfig{Core: AccountIndexerLocation{Scheme: "http", Host: "dkvs.test", Proxy: "testnet"}}
	directory := t.TempDir()
	openSender := func() (*Manager, func()) {
		database := &rgbE2EIndexDB{KVDB: indexerdb.NewKVDB(directory)}
		manager := coreNewE2EManagerWithDB(t, cfg, chain, database, "", remote)
		manager.SetServerNode(NewNode(client, "message.test", SERVER_NODE, client.CoreNodePubKey(), client.CoreNodePubKey()))
		useRGB11TestCoreAuthority(t, manager)
		closeWallet := sync.OnceFunc(func() {
			manager.Close()
			require.NoError(t, database.Close())
		})
		t.Cleanup(closeWallet)
		return manager, closeWallet
	}

	sender, closeSender := openSender()
	_, _, secret := activateRGB11AccountScopeRecovery(t, sender, coreE2ESenderMnemonic)
	defer zeroBytes(secret)
	receiver := newRGB11ActivatedFlowAccount(t, coreE2EReceiverMnemonic, remote, client, chain, &coreE2EL1Indexer{chain: chain})
	receiver.rgbManager.scopeStates.stopReconciliations()
	useRGB11TestCoreAuthority(t, receiver)
	chain.fund(t, sender.wallet.GetAddress(), 4)

	a, err := sender.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "DUALA", Name: "Change test asset A", Amounts: []uint64{10},
	})
	require.NoError(t, err)
	require.Len(t, a.OutPoints, 1)
	source := a.OutPoints[0]
	installRGB11PublicContractFixture(t, sender, remote, a.ContractID)
	unrelated, err := sender.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "THIRD", Name: "Independent", Amounts: []uint64{17},
	})
	require.NoError(t, err)
	require.Len(t, unrelated.OutPoints, 1)
	require.NotEqual(t, source, unrelated.OutPoints[0])
	installRGB11PublicContractFixture(t, sender, remote, unrelated.ContractID)

	// Count all four Bitcoin evidence methods for one independent asset.
	probe := func(point string) int {
		chain.mu.Lock()
		defer chain.mu.Unlock()
		count := chain.pointReads
		chain.probePoint, chain.pointReads = point, 0
		return count
	}
	allocations, err := rgb11IssueAllocations([]string{source}, []uint64{10})
	require.NoError(t, err)
	second, err := issuance.Issue(issuance.Spec{
		Kind: schemas.NIA, Network: rgb11IssuanceNetwork(GetChainParam()),
		Ticker: "DUALB", Name: "Change test asset B", Allocations: allocations,
	})
	require.NoError(t, err)
	probe(unrelated.OutPoints[0])
	b, err := sender.ImportRGB11Contract(ctx, []byte(second.Armor))
	require.NoError(t, err)
	require.Zero(t, probe(""), "importing a shared allocation must not probe an unrelated carrier")
	require.Equal(t, 1, b.Projected)
	require.NotEqual(t, a.ContractID, b.ContractID)
	installRGB11PublicContractFixture(t, sender, remote, b.ContractID)
	_, err = sender.RefreshRGB11State(ctx)
	require.NoError(t, err)

	assertOnOutput := func(wallet *Manager, outpoint string, asset common.AssetName, want uint64) string {
		t.Helper()
		store := wallet.rgbManager.projectionStore
		output, err := store.LoadOutput(outpoint)
		require.NoError(t, err)
		amount := output.GetAsset(&asset)
		require.NotNil(t, amount, "missing %s on %s", asset.String(), outpoint)
		require.Equal(t, want, amount.Value.Uint64(), "asset %s on %s", asset.String(), outpoint)
		require.NoError(t, store.AssertConsistent(outpoint, asset))
		proof, err := store.LoadProof(outpoint, asset)
		require.NoError(t, err)
		require.Contains(t, []string{"valid", "settled"}, proof.Status)
		return proof.ValidationHash
	}
	assertBalance := func(wallet *Manager, asset common.AssetName, want uint64) {
		t.Helper()
		value, err := wallet.GetRGB11AssetBalance(&asset)
		require.NoError(t, err)
		if want == 0 {
			require.True(t, value == nil || value.Sign() == 0, "unexpected balance for %s", asset.String())
			return
		}
		require.NotNil(t, value)
		require.Equal(t, want, value.Value.Uint64(), "balance for %s", asset.String())
	}
	assertOnOutput(sender, source, a.AssetName, 10)
	assertOnOutput(sender, source, b.AssetName, 10)

	invoice, err := receiver.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: a.ContractID,
		AmountRaw: "1", WitnessVout: 1,
	})
	require.NoError(t, err)
	prepared, err := sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1})
	require.NoError(t, err)
	require.Contains(t, prepared.State.InputOutPoints, source)
	require.NotContains(t, prepared.State.InputOutPoints, unrelated.OutPoints[0])
	pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
	require.NoError(t, err)
	require.Len(t, pending.PreservedChanges, 1)
	require.Len(t, pending.ChangeSeals, 1)
	require.Len(t, pending.PreservedChanges[0].Seals, 1)
	require.Equal(t, pending.ChangeSeals[0].Vout, pending.PreservedChanges[0].Seals[0].Vout)
	change := rgb11PendingChangeOutpoints(pending)
	require.Len(t, change, 1)
	_, err = receiver.PrepareRGB11Consignment(ctx, invoice.RequestID, []byte(prepared.RecipientConsignment))
	require.NoError(t, err)
	txid, err := sender.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID})
	require.NoError(t, err)
	require.Equal(t, prepared.TxID, txid)
	require.Equal(t, 1, chain.broadcastCount())
	chain.confirm(txid)
	_, err = receiver.AcceptRGB11Consignment(ctx, invoice.RequestID, []byte(prepared.RecipientConsignment))
	require.NoError(t, err)
	probe(unrelated.OutPoints[0])
	db := sender.db.(*rgbE2EIndexDB)
	db.scans.Store(0)
	// A simultaneous L1 query must keep seeing the unaffected allocation
	// while this confirmation switches the sender to the new generation.
	finished := make(chan struct{})
	reader := make(chan error, 1)
	go func() {
		for {
			output, err := sender.findLocalL1Output(unrelated.OutPoints[0])
			if err != nil {
				reader <- err
				return
			}
			if output == nil || output.GetAsset(&unrelated.AssetName) == nil || output.GetAsset(&unrelated.AssetName).Int64() != 17 {
				reader <- errors.New("independent allocation disappeared during shared change confirmation")
				return
			}
			select {
			case <-finished:
				reader <- nil
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	err = sender.rgbManager.refreshRGB11OnHealthyTip(ctx)
	close(finished)
	require.NoError(t, <-reader)
	require.NoError(t, err)
	require.Zero(t, db.scans.Load(), "settling a batch must not range-read RGB or the common reservations")
	require.Zero(t, probe(""), "a healthy tick must leave unrelated RGB carriers alone")
	assertBalance(sender, a.AssetName, 9)
	assertBalance(sender, b.AssetName, 10)
	probe(unrelated.OutPoints[0])
	_, err = sender.RefreshRGB11State(ctx)
	require.NoError(t, err)
	require.Zero(t, probe(""), "explicit refresh must not probe settled unrelated carriers")
	assertBalance(sender, unrelated.AssetName, 17)
	require.True(t, sender.IsLocked("", unrelated.OutPoints[0]))
	_, err = receiver.RefreshRGB11State(ctx)
	require.NoError(t, err)
	spend, err := chain.GetOutspend(source)
	require.NoError(t, err)
	require.True(t, spend.Spent)
	rawTx, err := chain.GetRawTx(txid)
	require.NoError(t, err)
	witness, err := decodeRGB11BroadcastTx(rawTx)
	require.NoError(t, err)
	inputs := 0
	for _, input := range witness.TxIn {
		if input.PreviousOutPoint.String() == source {
			inputs++
		}
	}
	require.Equal(t, 1, inputs, "the shared UTXO is consumed exactly once")
	assertBalance(receiver, a.AssetName, 1)
	assertBalance(receiver, b.AssetName, 0)
	original := assertOnOutput(receiver, prepared.State.OutputOutPoints[0], a.AssetName, 1)
	// The independent witness address must not look empty between the
	// retirement of its account view and publication of its successor.
	received, err := receiver.rgbManager.projectionStore.LoadOutput(prepared.State.OutputOutPoints[0])
	require.NoError(t, err)
	derived, err := AddrFromPkScript(received.OutValue.PkScript)
	require.NoError(t, err)
	require.NotEqual(t, receiver.wallet.GetAddress(), derived)
	rows, err := receiver.indexedTickerOutputs(derived, &a.AssetName)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	receiver.rgbManager.invalidateL1AssetView()
	_, err = receiver.indexedTickerOutputs(derived, &a.AssetName)
	require.ErrorIs(t, err, ErrL1AssetBalanceUnavailable)
	_, err = receiver.rgbManager.localL1AssetView()
	require.NoError(t, err)
	rows, err = receiver.indexedTickerOutputs(derived, &a.AssetName)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, received.OutPointStr, rows[0].OutPoint)
	assertBalance(sender, a.AssetName, 9)
	assertBalance(sender, b.AssetName, 10)
	proofA := assertOnOutput(sender, change[0], a.AssetName, 9)
	proofB := assertOnOutput(sender, change[0], b.AssetName, 10)
	t.Logf("Confirmed %s with recipient A=1 and A=9 B=10 on change %s", txid, change[0])

	walletID, err := sender.RGB11WalletID()
	require.NoError(t, err)
	closeSender()
	reloaded, _ := openSender()
	_, err = reloaded.UnlockWallet("password")
	require.NoError(t, err)
	reloadedID, err := reloaded.RGB11WalletID()
	require.NoError(t, err)
	require.Equal(t, walletID, reloadedID)
	// Inspect the actual cold-check request after opening the physical
	// database. The spent source, fee coins and recipient are not ours to query.
	cold, err := reloaded.newScopedRGB11Manager(reloaded.rgbManager.scopeAccount())
	require.NoError(t, err)
	points, err := cold.rgb11CarrierPoints(reloaded.utxoLockerL1.GetLockedUtxoList())
	require.NoError(t, err)
	require.ElementsMatch(t, []string{change[0], unrelated.OutPoints[0]}, points)
	endpoint := &coreColdL1Indexer{coreE2EL1Indexer: &coreE2EL1Indexer{chain: chain}}
	cold.evidence = newIndexerBitcoinEvidenceProvider(endpoint)
	observed, err := cold.observeRGB11Carriers(points)
	require.NoError(t, err)
	require.EqualValues(t, 1, endpoint.batches.Load())
	require.Len(t, observed, 2)
	for _, point := range points {
		require.NotNil(t, observed[point])
		require.Equal(t, point, observed[point].OutPoint)
	}
	require.Equal(t, proofA, assertOnOutput(reloaded, change[0], a.AssetName, 9))
	require.Equal(t, proofB, assertOnOutput(reloaded, change[0], b.AssetName, 10))
	require.NoError(t, reloaded.SyncAccountManagementState(ctx))
	_, err = reloaded.RefreshRGB11State(ctx)
	require.NoError(t, err)
	assertBalance(reloaded, a.AssetName, 9)
	assertBalance(reloaded, b.AssetName, 10)
	require.Equal(t, proofA, assertOnOutput(reloaded, change[0], a.AssetName, 9))
	require.Equal(t, proofB, assertOnOutput(reloaded, change[0], b.AssetName, 10))
	t.Logf("Reopened wallet and validated the original A=9 and B=10 proofs on %s", change[0])

	review, err := reloaded.PrepareSettingsUTXORelease("btc", change[0])
	require.NoError(t, err)
	require.True(t, review.DiscardRGB)
	require.NoError(t, reloaded.ConfirmSettingsUTXORelease(review.Token, true))
	store := reloaded.rgbManager.projectionStore
	detached, err := store.LoadPendingTransfer(prepared.State.TransferID)
	require.NoError(t, err, "the settled journal must still decode after deleting its last preserved seal")
	require.Empty(t, detached.ChangeSeals)
	require.Empty(t, detached.PreservedChanges)
	_, err = store.LoadObject(pending.PreservedChanges[0].ObjectHash)
	require.NoError(t, err, "discard removes the local binding and preserves the shared object")
	_, err = reloaded.RefreshRGB11State(ctx)
	require.NoError(t, err)
	require.False(t, reloaded.IsLocked("", change[0]))
	assertBalance(reloaded, a.AssetName, 0)
	assertBalance(reloaded, b.AssetName, 0)
	assertBalance(receiver, a.AssetName, 1)
	require.Equal(t, 1, chain.broadcastCount())
	// The second hop has a confirmed parent witness in the first transfer.
	third := newRGB11ActivatedFlowAccount(t, coreE2EChildMnemonic, remote, client, chain, &coreE2EL1Indexer{chain: chain})
	third.rgbManager.scopeStates.stopReconciliations()
	useRGB11TestCoreAuthority(t, third)
	chain.fund(t, receiver.wallet.GetAddress(), 2)
	next, err := third.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: a.ContractID, AmountRaw: "1", WitnessVout: 1,
	})
	require.NoError(t, err)
	// Spending the received output advances a separate send reservation.
	// The first receipt must keep both its durable row and its live instance.
	scope := receiver.rgbManager.rgb11ScopeKey()
	recvID := rgb11TransferResvID(scope, "receive:"+invoice.RequestID)
	firstRecv := receiver.GetResv(recvID)
	require.NotNil(t, firstRecv)
	require.Equal(t, RS_CONFIRMED, firstRecv.GetStatus())
	recvKey := []byte(GetResvKey(RESV_TYPE_RGB11, recvID))
	before, err := receiver.db.Read(recvKey)
	require.NoError(t, err)
	hop, err := receiver.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: next.Invoice, FeeRate: 2, MinConfirmations: 1})
	require.NoError(t, err)
	require.Contains(t, hop.State.InputOutPoints, received.OutPointStr)
	_, err = third.PrepareRGB11Consignment(ctx, next.RequestID, []byte(hop.RecipientConsignment))
	require.NoError(t, err)
	hopID, err := receiver.BroadcastRGB11OutOfBand([]string{hop.State.TransferID})
	require.NoError(t, err)
	chain.confirm(hopID)
	_, err = third.AcceptRGB11Consignment(ctx, next.RequestID, []byte(hop.RecipientConsignment))
	require.NoError(t, err)
	_, err = receiver.RefreshRGB11State(ctx)
	require.NoError(t, err)
	after, err := receiver.db.Read(recvKey)
	require.NoError(t, err)
	require.True(t, bytes.Equal(before, after), "unmodified receipt bytes changed")
	require.True(t, firstRecv == receiver.GetResv(recvID), "unmodified receipt was republished")
	sendID := rgb11TransferResvID(scope, "send:"+hop.State.TransferID)
	secondSend := receiver.GetResv(sendID)
	require.NotNil(t, secondSend)
	require.Equal(t, RS_CONFIRMED, secondSend.GetStatus())
	assertBalance(receiver, a.AssetName, 0)
	assertBalance(third, a.AssetName, 1)
	event := coreReorgControlledTransaction(t, chain, hopID)
	for _, device := range []*Manager{receiver, third} {
		_, err = device.rgbManager.handleL1Reorg(ctx, event)
		require.NoError(t, err)
	}
	assertBalance(receiver, a.AssetName, 1)
	require.Equal(t, original, assertOnOutput(receiver, received.OutPointStr, a.AssetName, 1))
	assertBalance(third, a.AssetName, 0)
	require.Equal(t, 2, chain.broadcastCount())

	// A foreign issuance has no transition witness. Its disappearance
	// cannot authorize the receiver to release or spend this allocation.
	event = coreReorgControlledTransaction(t, chain, txid)
	report, err := receiver.rgbManager.handleL1Reorg(ctx, event)
	require.ErrorIs(t, err, ErrRGB11Inconsistent)
	require.NotNil(t, report)
	require.Contains(t, report.Inconsistent, received.OutPointStr)
	require.ErrorContains(t, err, "foreign parent")
	require.True(t, receiver.IsLocked("", received.OutPointStr))
	view, err := receiver.rgbManager.publishedView()
	require.NoError(t, err)
	holdings := view.forScript(nil)
	available, locked := holdings.Balance(a.AssetName, nil)
	require.True(t, available == nil || available.Sign() == 0)
	require.NotNil(t, locked)
	require.Equal(t, uint64(1), locked.Value.Uint64())
	require.Empty(t, holdings.Candidates(a.AssetName))
	require.ErrorIs(t, view.faults[received.OutPointStr], ErrRGB11Inconsistent)
	require.Equal(t, 2, chain.broadcastCount())
}

func TestRGB11SharedRejectList(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	ctx := context.Background()
	chain := newCoreE2EChain()
	rpc := &coreE2EL1Indexer{chain: chain}
	wallet := NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", &chaincfg.TestNet4Params)
	sender := newRGB11FlowManager(t, wallet, rpc, chain, 950).rgbManager
	chain.fund(t, wallet.GetAddress(), 3)
	a, err := sender.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "DUALA", Name: "Target asset", Amounts: []uint64{10, 10},
	})
	require.NoError(t, err)
	require.Len(t, a.OutPoints, 2)
	shared, clean := a.OutPoints[0], a.OutPoints[1]
	require.Less(t, shared, clean, "selection tries the shared output first")
	allocations, err := rgb11IssueAllocations([]string{shared}, []uint64{7})
	require.NoError(t, err)
	rights, err := rgb11IssueAllocations([]string{shared}, []uint64{1})
	require.NoError(t, err)
	issued, err := issuance.Issue(issuance.Spec{
		Kind: schemas.IFA, Network: rgb11IssuanceNetwork(GetChainParam()), Ticker: "DUALB", Name: "Preserved asset",
		Allocations: allocations, InflationRights: rights, RejectListURL: "https://issuer.example/reject-list",
	})
	require.NoError(t, err)
	b, err := sender.ImportRGB11Contract(ctx, []byte(issued.Armor))
	require.NoError(t, err)
	proof, err := sender.projectionStore.LoadProof(shared, b.AssetName)
	require.NoError(t, err)
	opout, err := rgb11ProofOpout(proof)
	require.NoError(t, err)

	receiverKey := NewInternalWalletWithMnemonic(coreE2EReceiverMnemonic, "", &chaincfg.TestNet4Params)
	receiver := newRGB11FlowManager(t, receiverKey, rpc, chain, 951).rgbManager
	prepare := func(amount string) (*RGB11PreparedTransfer, error) {
		invoice, err := receiver.CreateRGB11Invoice(RGB11InvoiceRequest{
			Mode: "witness", TransportMode: "out-of-band", ContractID: a.ContractID, AmountRaw: amount, WitnessVout: 1,
		})
		require.NoError(t, err)
		return sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: invoice.Invoice, FeeRate: 2})
	}
	sender.rejectLists = rgb11StaticRejectLists{err: errors.New("offline")}
	_, err = prepare("1")
	require.ErrorIs(t, err, ErrRGB11RejectListUnavailable)

	sender.rejectLists = rgb11StaticRejectLists{list: rejectlist.Parse([]byte(opout.String()))}
	_, err = prepare("11")
	require.ErrorIs(t, err, ErrRGB11InsufficientBalance)
	prepared, err := prepare("1")
	require.NoError(t, err)
	require.Contains(t, prepared.State.InputOutPoints, clean)
	require.NotContains(t, prepared.State.InputOutPoints, shared)
}

func TestRGBColdUnlockHistory(t *testing.T) {
	old := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = old })
	for _, history := range []int{0, 4} {
		t.Run(strconv.Itoa(history), func(t *testing.T) {
			chain := newCoreE2EChain()
			remote := newRGB11MemoryDKVSHTTP()
			client := newRGB11MessageNodeClient(remote)
			dir := t.TempDir()
			cfg := coreE2EConfig{Core: AccountIndexerLocation{Scheme: "http", Host: "dkvs.test", Proxy: "testnet"}}
			open := func() (*Manager, *rgbE2EIndexDB, func()) {
				db := &rgbE2EIndexDB{KVDB: indexerdb.NewKVDB(dir)}
				m := coreNewE2EManagerWithDB(t, cfg, chain, db, "", remote)
				m.SetServerNode(NewNode(client, "message.test", SERVER_NODE, client.CoreNodePubKey(), client.CoreNodePubKey()))
				useRGB11TestCoreAuthority(t, m)
				closeWallet := sync.OnceFunc(func() {
					m.Close()
					require.NoError(t, db.Close())
				})
				t.Cleanup(closeWallet)
				return m, db, closeWallet
			}
			sender, _, closeSender := open()
			_, _, secret := activateRGB11AccountScopeRecovery(t, sender, coreE2ESenderMnemonic)
			defer zeroBytes(secret)
			chain.fund(t, sender.wallet.GetAddress(), 8)
			issued, err := sender.IssueRGB11Asset(t.Context(), RGB11IssueRequest{
				Schema: "NIA", Ticker: "COLD", Name: "Cold unlock", Amounts: []uint64{100 + uint64(history)},
			})
			require.NoError(t, err)
			installRGB11PublicContractFixture(t, sender, remote, issued.ContractID)
			point := issued.OutPoints[0]
			if history != 0 {
				receiver := newRGB11ActivatedFlowAccount(t, coreE2EReceiverMnemonic, remote, client, chain, &coreE2EL1Indexer{chain: chain})
				receiver.rgbManager.scopeStates.stopReconciliations()
				for i := 0; i < history; i++ {
					send := prepareChainSend(t, sender, receiver, issued.ContractID, "1")
					id, err := sender.BroadcastRGB11OutOfBand([]string{send.State.TransferID})
					require.NoError(t, err)
					chain.confirm(id)
					pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(send.State.TransferID)
					require.NoError(t, err)
					applyObservedRGB11HistoryBlock(t, sender, pending, int64(i+1))
					_, err = sender.RefreshRGB11State(t.Context())
					require.NoError(t, err)
					point = rgb11PendingChangeOutpoints(pending)[0]
				}
			}
			require.Equal(t, history, chain.broadcastCount())
			require.NoError(t, sender.SyncAccountManagementState(t.Context()))
			closeSender()
			for range 3 {
				cold, db, closeCold := open()
				reads := &reviewRGB11EvidenceReads{BitcoinEvidenceProvider: chain}
				cold.rgbManager.evidence = reads
				db.full.Store(0)
				start := time.Now()
				_, err := cold.UnlockWallet("password")
				elapsed := time.Since(start)
				require.NoError(t, err)
				scans := db.full.Load()
				queries := reads.utxos + reads.outspends + reads.statuses + reads.raw + reads.tips
				points, err := cold.rgbManager.rgb11CarrierPoints(cold.utxoLockerL1.GetLockedUtxoList())
				require.NoError(t, err)
				require.Equal(t, []string{point}, points)
				require.True(t, cold.IsLocked("", point))
				endpoint := &coreColdL1Indexer{coreE2EL1Indexer: &coreE2EL1Indexer{chain: chain}}
				scoped, err := cold.newScopedRGB11Manager(cold.rgbManager.scopeAccount())
				require.NoError(t, err)
				scoped.evidence = newIndexerBitcoinEvidenceProvider(endpoint)
				observed, err := scoped.observeRGB11Carriers(points)
				require.NoError(t, err)
				require.NotNil(t, observed[point])
				t.Logf("history=%d current=%d unlock=%v scans=%d queries=%d batches=%d", history, len(points), elapsed, scans, queries, endpoint.batches.Load())
				require.Zero(t, queries)
				require.EqualValues(t, 1, endpoint.batches.Load())
				if scans != 1 {
					t.Errorf("full projection scans=%d, want 1", scans)
				}
				amount, err := cold.GetRGB11AssetBalance(&issued.AssetName)
				require.NoError(t, err)
				require.EqualValues(t, 100, amount.Value.Uint64())
				closeCold()
			}
		})
	}
}
