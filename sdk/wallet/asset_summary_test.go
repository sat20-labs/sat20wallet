package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgb11SummaryIndexer struct {
	*rgb11FlowIndexer
	summaries         map[string]*indexerwire.AssetSummary
	plainReads        int
	plainErr          error
	beforePlainResult func()
}

func (*rgb11SummaryIndexer) GetSyncHeight() int { return 0 }

func (s *rgb11SummaryIndexer) GetAssetSummaryWithAddress(address string) *indexerwire.AssetSummary {
	return cloneAssetSummary(s.summaries[address])
}

func (s *rgb11SummaryIndexer) GetCompleteL1PlainOutputs(string) ([]*indexerwire.TxOutputInfo, error) {
	s.plainReads++
	if s.beforePlainResult != nil {
		s.beforePlainResult()
	}
	return s.plain, s.plainErr
}

// The one real indexer-facing adapter uses this same endpoint both for the
// pinned frontier and for the batch. Encode the genuinely issued carrier
// evidence as the indexer wire DTO; do not replace the SDK's source binding.
type rgb11SummaryBatchIndexer struct {
	IndexerRPCClient
	evidence *rgb11FlowEvidence
	tip      l1CarrierPoint
	requests [][]string
}

var _ rgb11BitcoinBatchRPC = (*rgb11SummaryBatchIndexer)(nil)

func (e *rgb11SummaryBatchIndexer) GetSyncHeight() int { return int(e.tip.Height) }
func (e *rgb11SummaryBatchIndexer) GetBlockHash(height int) (string, error) {
	switch int64(height) {
	case 0:
		return GetChainParam().GenesisHash.String(), nil
	case e.tip.Height:
		return e.tip.Hash, nil
	default:
		return "", fmt.Errorf("unknown cold-check fixture height %d", height)
	}
}

func (e *rgb11SummaryBatchIndexer) GetBitcoinUTXOStatuses(points []string) (map[string]*indexerwire.BitcoinUTXOStatus, error) {
	e.evidence.mu.Lock()
	defer e.evidence.mu.Unlock()
	e.requests = append(e.requests, append([]string(nil), points...))
	rows := make(map[string]*indexerwire.BitcoinUTXOStatus, len(points))
	for _, point := range points {
		row := &indexerwire.BitcoinUTXOStatus{Outpoint: point}
		if utxo := e.evidence.utxos[point]; utxo != nil {
			row.Exists, row.Unspent = true, true
			row.Value, row.PkScript, row.Confirmations = utxo.Value, hex.EncodeToString(utxo.PkScript), utxo.Confirmations
		}
		rows[point] = row
	}
	return rows, nil
}

func (*rgb11SummaryBatchIndexer) GetBitcoinTxStatuses([]string) (map[string]*indexerwire.BitcoinTxStatus, error) {
	return nil, fmt.Errorf("cold fixture only supports carrier status")
}
func (*rgb11SummaryBatchIndexer) GetBitcoinRawTxs([]string) (map[string]*indexerwire.BitcoinRawTx, error) {
	return nil, fmt.Errorf("cold fixture only supports carrier status")
}
func (*rgb11SummaryBatchIndexer) GetBitcoinOutspends([]string) (map[string]*indexerwire.BitcoinOutspend, error) {
	return nil, fmt.Errorf("cold fixture only supports carrier status")
}

func withRGB11SummaryColdIndexer(manager *Manager, evidence *rgb11FlowEvidence) (*rgb11SummaryBatchIndexer, func()) {
	indexers := manager.l1IndexerClient
	endpoint := &rgb11SummaryBatchIndexer{
		IndexerRPCClient: indexers.getActiveIndexer(), evidence: evidence,
		tip: l1CarrierFixturePoint(6, "cold summary fixture"),
	}
	indexers.mutex.Lock()
	previous := indexers.active
	indexers.active = endpoint
	indexers.mutex.Unlock()
	original := manager.rgbManager.evidence
	manager.rgbManager.evidence = newIndexerBitcoinEvidenceProvider(indexers)
	return endpoint, func() {
		manager.rgbManager.evidence = original
		indexers.mutex.Lock()
		indexers.active = previous
		indexers.mutex.Unlock()
	}
}

func waitRGBSummaryView(t *testing.T, r *rgb11ScopeStateRegistry, scope string, minimum uint64) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		r.mu.RLock()
		generation := r.assetGenerations[scope]
		ready := generation >= minimum && r.assetViews[scope] != nil
		r.mu.RUnlock()
		if ready {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("RGB scope %q did not publish generation %d or later (current %d)", scope, minimum, generation)
		case <-poll.C:
		}
	}
}

func TestGetAssetSummaryMergesLocalRGB11AndExcludesCarrierSats(t *testing.T) {
	wallet := NewInternalWalletWithMnemonic(
		"inflict resource march liquid pigeon salad ankle miracle badge twelve smart wire", "", &chaincfg.TestNet4Params,
	)
	if wallet == nil {
		t.Fatal("create RGB11 summary wallet")
	}
	walletScript, err := AddrToPkScript(wallet.GetAddress(), &chaincfg.TestNet4Params)
	if err != nil {
		t.Fatal(err)
	}

	flow := &rgb11FlowIndexer{outputs: make(map[string]*TxOutput)}
	rpc := &rgb11SummaryIndexer{
		rgb11FlowIndexer: flow,
		summaries:        make(map[string]*indexerwire.AssetSummary),
	}
	evidence := &rgb11FlowEvidence{
		utxos: make(map[string]*rgb11wallet.BitcoinUTXO), rawTx: make(map[string][]byte), spendingTx: make(map[string]string),
	}
	for index := 0; index < 3; index++ {
		outpoint := seedRGB11FlowEvidenceUTXO(t, evidence, walletScript, 10_000, byte(index+1))
		output := indexer.NewTxOutput(10_000)
		output.UtxoId = indexer.ToUtxoId(1, index+1, 0)
		output.OutPointStr = outpoint
		output.OutValue.PkScript = append([]byte(nil), walletScript...)
		flow.outputs[outpoint] = output
		flow.plain = append(flow.plain, &indexerwire.TxOutputInfo{
			OutPoint: outpoint, Value: 10_000, PkScript: walletScript,
		})
	}
	rpc.summaries[wallet.GetAddress()] = &indexerwire.AssetSummary{
		ListResp: indexerwire.ListResp{Total: 2},
		Data: []*indexer.AssetInfo{
			{Name: indexer.ASSET_PLAIN_SAT, Amount: *indexer.NewDefaultDecimal(30_000), BindingSat: 1},
			{Name: indexer.ASSET_ALL_SAT, Amount: *indexer.NewDefaultDecimal(30_000), BindingSat: 1},
		},
	}

	manager := newRGB11FlowManager(t, wallet, rpc, evidence, 60)
	manager.walletInfoMap = map[int64]*WalletInfo{
		60: {
			WalletInDB: WalletInDB{Id: 60, Accounts: 2},
			Wallet:     wallet,
		},
	}
	issued, err := manager.rgbManager.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "SUMMARY", Name: "Summary Asset", Amounts: []uint64{100},
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := manager.GetRGB11State()
	if err != nil {
		t.Fatal(err)
	}
	var carrierSats int64
	for _, output := range state.Outputs {
		stored, loadErr := manager.rgbManager.projectionStore.LoadOutput(output.OutPointStr)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		carrierSats += stored.OutValue.Value
	}

	summary, err := manager.GetAssetSummary(wallet.GetAddress())
	if err != nil {
		t.Fatal(err)
	}
	var plain, total, rgb *indexer.AssetInfo
	for _, asset := range summary.Data {
		switch {
		case asset.Name == indexer.ASSET_PLAIN_SAT:
			plain = asset
		case asset.Name == indexer.ASSET_ALL_SAT:
			total = asset
		case asset.Name == issued.AssetName:
			rgb = asset
		}
	}
	if plain == nil || plain.Amount.Int64() != 30_000-carrierSats {
		t.Fatalf("plain sats=%v want=%d", plain, 30_000-carrierSats)
	}
	if total == nil || total.Amount.Int64() != 30_000 {
		t.Fatalf("physical BTC total changed: %v", total)
	}
	if rgb == nil || rgb.Amount.Value.Uint64() != 100 {
		t.Fatalf("RGB11 summary=%v", rgb)
	}
	proofs, err := manager.rgbManager.projectionStore.ListProofs()
	if err != nil || len(proofs) != 1 {
		t.Fatalf("RGB11 proofs=%d err=%v", len(proofs), err)
	}
	if err := manager.utxoLockerL1.UnlockUtxo(proofs[0].OutPoint); err != nil {
		t.Fatal(err)
	}
	accounts := manager.localRGB11Accounts()
	if err := manager.restoreLocalRGB11CarrierLocks(accounts); err != nil {
		t.Fatal(err)
	}
	batchEvidence, restoreColdSource := withRGB11SummaryColdIndexer(manager, evidence)
	manager.startRGB11ColdCheck(accounts)
	manager.rgbManager.scopeStates.reconciliationWG.Wait()
	restoreColdSource()
	if len(batchEvidence.requests) != 1 || len(batchEvidence.requests[0]) != 1 ||
		batchEvidence.requests[0][0] != proofs[0].OutPoint {
		t.Fatalf("cold check did not make one batch across accounts: %v", batchEvidence.requests)
	}
	if !manager.utxoLockerL1.IsLocked(proofs[0].OutPoint) {
		t.Fatal("cold check did not restore the missing carrier marker")
	}
	manager.startRGBAssetPublication()
	t.Cleanup(manager.stopAccountBackgroundTasks)
	registry, scope := manager.rgbManager.scopeStates, rgb11StorageScope(60, 0)
	registry.mu.RLock()
	nextGeneration := registry.assetGenerations[scope] + 1
	registry.mu.RUnlock()

	proofs[0].Status = "valid"
	proofs[0].Confirmations = 0
	if err := manager.rgbManager.projectionStore.SaveProofState(proofs[0]); err != nil {
		t.Fatal(err)
	}
	waitRGBSummaryView(t, registry, scope, nextGeneration)
	pendingSummary, pendingAvailability, err := manager.GetAssetSummaryWithAvailability(wallet.GetAddress())
	if err != nil {
		t.Fatal(err)
	}
	if asset := pendingAvailability[issued.AssetName.String()]; asset.Available != "0" || asset.Locked != "100" {
		t.Fatalf("pending RGB allocation missing from the summary availability: %+v", asset)
	}
	for _, asset := range pendingSummary.Data {
		if asset.Name == issued.AssetName {
			t.Fatalf("unconfirmed RGB11 asset leaked into available summary: %+v", asset)
		}
		if asset.Name == indexer.ASSET_PLAIN_SAT && asset.Amount.Int64() != 30_000-carrierSats {
			t.Fatalf("pending RGB11 carrier sats became spendable: %+v", asset)
		}
	}
	pendingState, err := manager.GetRGB11State()
	if err != nil {
		t.Fatal(err)
	}
	if len(pendingState.AvailableAssets) != 0 || len(pendingState.PendingAssets) != 1 ||
		pendingState.PendingAssets[0].Amount.Value.Uint64() != 100 {
		t.Fatalf("unexpected pending RGB11 split: available=%+v pending=%+v",
			pendingState.AvailableAssets, pendingState.PendingAssets)
	}
	secondAddress := wallet.GetAddressByIndex(1)
	rpc.summaries[secondAddress] = &indexerwire.AssetSummary{
		ListResp: indexerwire.ListResp{Total: 1},
		Data: []*indexer.AssetInfo{
			{Name: indexer.ASSET_PLAIN_SAT, Amount: *indexer.NewDefaultDecimal(5_000), BindingSat: 1},
		},
	}
	waitRGBSummaryView(t, registry, rgb11StorageScope(60, 1), 0)
	second, err := manager.GetAssetSummary(secondAddress)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Data) != 1 || second.Data[0].Amount.Int64() != 5_000 {
		t.Fatalf("account scope leaked into second account: %+v", second.Data)
	}

	// The same summary fixture includes the generic read and confirmed-spend
	// paths. These assertions share the real issuance rather than rebuilding it.
	available, locked := manager.GetAssetAmount(wallet.GetAddress(), &issued.AssetName, nil)
	if available.Sign() != 0 || locked.Int64() != 100 {
		t.Fatalf("wrong L1 pending allocation: available=%v locked=%v", available, locked)
	}
	view, err := manager.localL1AssetView(wallet.GetAddress())
	if err != nil {
		t.Fatal(err)
	}
	again, err := manager.localL1AssetView(wallet.GetAddress())
	if err != nil || view != again {
		t.Fatal("unchanged account reloaded the projection")
	}
	point := proofs[0].OutPoint
	if err := manager.UnlockUtxo(wallet.GetAddress(), point); err == nil {
		t.Fatal("generic manual unlock released a protocol lock")
	}
	ordinary := flow.plain[0].OutPoint
	if ordinary == point {
		ordinary = flow.plain[1].OutPoint
	}
	if err := manager.LockUtxo(wallet.GetAddress(), ordinary, sdkcommon.UtxoLockManual); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{ordinary, point} {
		outpoint, err := wire.NewOutPointFromString(input)
		if err != nil {
			t.Fatal(err)
		}
		spend := wire.NewMsgTx(2)
		spend.AddTxIn(wire.NewTxIn(outpoint, nil, nil))
		if err := manager.CheckL1Block(context.Background(), []*btcutil.Tx{btcutil.NewTx(spend)}, 210); err != nil {
			t.Fatal(err)
		}
		if input == ordinary {
			after, err := manager.localL1AssetView(wallet.GetAddress())
			if err != nil || after != view || manager.utxoLockerL1.IsLocked(ordinary) {
				t.Fatal("ordinary spend changed RGB state or did not clean up its own lock")
			}
		}
	}
	// The old public snapshot contains the carrier. A local spend in the
	// meantime cannot add its sats back to the old public cached number.
	savedPublic := rpc.summaries[wallet.GetAddress()]
	delete(rpc.summaries, wallet.GetAddress())
	display, err := manager.GetL1AssetDisplay(wallet.GetAddress(), false)
	if err != nil || display.PublicStatus != "cached" {
		t.Fatalf("missing saved public observation: %+v %v", display, err)
	}
	if !display.WhitePending {
		t.Fatal("changed carrier set did not request a fresh white-sat classification")
	}
	for _, row := range display.Assets {
		if row.AssetName == indexer.ASSET_PLAIN_SAT {
			t.Fatalf("mixed a later carrier set with the older public rows: %+v", display.Assets)
		}
	}
	cachedPublic, _, err := manager.GetCachedAssetsWithAvailability(wallet.GetAddress())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range cachedPublic.Data {
		if row.Name == indexer.ASSET_PLAIN_SAT {
			t.Fatalf("cached summary exposed white sats classified against an earlier carrier set: %s", row.Amount.String())
		}
	}
	rpc.summaries[wallet.GetAddress()] = savedPublic
	if balance := manager.GetAssetBalance(wallet.GetAddress(), &issued.AssetName); balance != nil && balance.Sign() != 0 {
		t.Fatalf("confirmed spend remained in cached balance: %v", balance)
	}
	if manager.utxoLockerL1.GetLockedUtxoList()[point] != nil || !manager.utxoLockerL1.IsLocked(point) {
		t.Fatal("spent RGB marker stayed active or stale selection was allowed")
	}
	proof, err := manager.rgbManager.projectionStore.LoadProof(point, issued.AssetName)
	if err != nil || proof.Status != "spending" {
		t.Fatalf("reorg evidence was lost: %v, %v", proof, err)
	}
	reopened := NewUtxoLocker(manager.db, nil, manager.utxoLockerL1.network)
	if err := reopened.rewindRGB11CarrierSpends(210); err != nil || reopened.GetLockedUtxoList()[point] != nil || !reopened.IsLocked(point) {
		t.Fatalf("rewind of an unrelated block altered the spent carrier: %v", err)
	}
	if err := reopened.rewindRGB11CarrierSpends(209); err != nil || !reopened.IsLocked(point) {
		t.Fatalf("rewind did not restore BTC exclusion before RGB refresh: %v", err)
	}
}

func TestGetAssetSummaryPreservesIndexerAssetsWhenRGB11ProofIsMissing(t *testing.T) {
	wallet := NewInternalWalletWithMnemonic(
		"inflict resource march liquid pigeon salad ankle miracle badge twelve smart wire", "", &chaincfg.TestNet4Params,
	)
	if wallet == nil {
		t.Fatal("create RGB11 summary wallet")
	}
	walletScript, err := AddrToPkScript(wallet.GetAddress(), &chaincfg.TestNet4Params)
	if err != nil {
		t.Fatal(err)
	}

	flow := &rgb11FlowIndexer{outputs: make(map[string]*TxOutput)}
	rpc := &rgb11SummaryIndexer{
		rgb11FlowIndexer: flow,
		summaries:        make(map[string]*indexerwire.AssetSummary),
	}
	evidence := &rgb11FlowEvidence{
		utxos: make(map[string]*rgb11wallet.BitcoinUTXO), rawTx: make(map[string][]byte), spendingTx: make(map[string]string),
	}
	for index := 0; index < 2; index++ {
		outpoint := seedRGB11FlowEvidenceUTXO(t, evidence, walletScript, 10_000, byte(index+1))
		output := indexer.NewTxOutput(10_000)
		output.UtxoId = indexer.ToUtxoId(1, index+1, 0)
		output.OutPointStr = outpoint
		output.OutValue.PkScript = append([]byte(nil), walletScript...)
		flow.outputs[outpoint] = output
		flow.plain = append(flow.plain, &indexerwire.TxOutputInfo{
			OutPoint: outpoint, Value: 10_000, PkScript: walletScript,
		})
	}
	rpc.summaries[wallet.GetAddress()] = &indexerwire.AssetSummary{
		ListResp: indexerwire.ListResp{Total: 3},
		Data: []*indexer.AssetInfo{
			{Name: indexer.ASSET_PLAIN_SAT, Amount: *indexer.NewDefaultDecimal(20_000), BindingSat: 1},
			{Name: indexer.ASSET_ALL_SAT, Amount: *indexer.NewDefaultDecimal(20_000), BindingSat: 1},
			{
				Name:       indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_ORDX, Type: indexer.ASSET_TYPE_FT, Ticker: "dogcoin"},
				Amount:     *indexer.NewDefaultDecimal(1_000),
				BindingSat: 5,
			},
		},
	}

	manager := newRGB11FlowManager(t, wallet, rpc, evidence, 61)
	manager.walletInfoMap = map[int64]*WalletInfo{
		61: {
			WalletInDB: WalletInDB{Id: 61, Accounts: 1},
			Wallet:     wallet,
		},
	}
	issued, err := manager.rgbManager.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "BROKEN", Name: "Broken Projection", Amounts: []uint64{100},
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := manager.GetRGB11State()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Outputs) != 1 {
		t.Fatalf("RGB11 outputs=%d want=1", len(state.Outputs))
	}
	manager.startRGBAssetPublication()
	t.Cleanup(manager.stopAccountBackgroundTasks)
	registry, scope := manager.rgbManager.scopeStates, rgb11StorageScope(61, 0)
	registry.mu.RLock()
	nextGeneration := registry.assetGenerations[scope] + 1
	registry.mu.RUnlock()

	point := state.Outputs[0].OutPointStr
	proofKey := []byte(fmt.Sprintf("rgb11-%s-proof-%s-%s", scope, point, issued.AssetName.String()))
	if err := manager.db.Delete(proofKey); err != nil {
		t.Fatal(err)
	}
	// Simulate a missing on-disk proof outside the projection commit path.
	manager.rgbManager.invalidateL1AssetScope(scope)
	waitRGBSummaryView(t, registry, scope, nextGeneration)
	proofs, err := manager.rgbManager.projectionStore.ListProofsAtOutpoint(point)
	if err != nil || len(proofs) != 0 {
		t.Fatalf("expected the persisted carrier proof to remain missing: proofs=%d err=%v", len(proofs), err)
	}
	if !isRGB11ExactCarrierMarker(manager.utxoLockerL1.GetLockedUtxoList()[point]) {
		t.Fatal("missing proof released the RGB carrier marker")
	}

	summary, err := manager.GetAssetSummary(wallet.GetAddress())
	if err != nil {
		t.Fatal(err)
	}
	if summary.Total != 3 || len(summary.Data) != 3 {
		t.Fatalf("summary total=%d assets=%d want=3", summary.Total, len(summary.Data))
	}
	for _, asset := range summary.Data {
		if asset.Name.Protocol == rgb11wallet.Protocol {
			t.Fatalf("damaged RGB11 asset leaked into summary: %s", asset.Name.String())
		}
		switch asset.Name {
		case indexer.ASSET_PLAIN_SAT:
			if asset.Amount.Int64() != 10_000 {
				t.Fatalf("a damaged RGB carrier became spendable: %s", asset.Amount.String())
			}
		case indexer.ASSET_ALL_SAT:
			if asset.Amount.Int64() != 20_000 {
				t.Fatalf("%s amount=%d want=20000", asset.Name.String(), asset.Amount.Int64())
			}
		default:
			if asset.Name.Protocol != indexer.PROTOCOL_NAME_ORDX || asset.Name.Ticker != "dogcoin" ||
				asset.Amount.Int64() != 1_000 {
				t.Fatalf("unexpected Indexer asset after RGB11 failure: %+v", asset)
			}
		}
	}
}

func TestCachedL1AssetSummaryDoesNotQueryIndexerOrShareMutableState(t *testing.T) {
	// No indexer is installed: neither a hit nor a miss may try to read it.
	manager := &Manager{}
	const address = "cached-wallet-address"
	if _, _, err := manager.GetCachedAssetsWithAvailability(address); err == nil {
		t.Fatal("cache miss was not reported")
	}
	base := &indexerwire.AssetSummary{Data: []*indexer.AssetInfo{
		{Name: indexer.ASSET_PLAIN_SAT, Amount: *indexer.NewDefaultDecimal(9000)},
	}}
	manager.rememberL1AssetSummaryBase(manager.l1AssetSummaryBaseKey(address), base, nil)
	base.Data[0].Amount = *indexer.NewDefaultDecimal(1)
	got, _, err := manager.GetCachedAssetsWithAvailability(address)
	if err != nil || len(got.Data) != 1 || got.Data[0].Amount.Int64() != 9000 {
		t.Fatalf("cached public base changed or was unavailable: %v", err)
	}
	got.Data[0].Amount = *indexer.NewDefaultDecimal(2)
	again, _, err := manager.GetCachedAssetsWithAvailability(address)
	if err != nil || len(again.Data) != 1 || again.Data[0].Amount.Int64() != 9000 {
		t.Fatalf("read-only view exposed mutable cached state: %v", err)
	}
}

func TestL1AssetDisplayRowsKeepFrozenOnlyBalance(t *testing.T) {
	frozen := indexer.AssetName{Protocol: "rgb11", Type: "f", Ticker: "frozen@1"}
	protected := indexer.AssetName{Protocol: "rgb11", Type: "f", Ticker: "mixed@2"}
	base := &indexerwire.AssetSummary{Data: []*indexer.AssetInfo{{
		Name: protected, Amount: *indexer.NewDecimal(99, 0),
	}}}
	rows := L1AssetDisplayRows(base, map[string]L1AssetLocalAvailability{
		frozen.String():    {Name: frozen, Precision: 2, Available: "0", Locked: "3.25"},
		protected.String(): {Name: protected, Precision: 2, Available: "1.50", Locked: "2"},
	})
	if len(rows) != 2 || rows[0].AssetName != frozen || rows[0].Amount != "0" || rows[0].LockedAmount != "3.25" ||
		rows[1].AssetName != protected || rows[1].Amount != "1.50" || rows[1].AvailableAmount != "1.50" || rows[1].LockedAmount != "2" {
		t.Fatalf("display did not keep one authoritative row per asset: %+v", rows)
	}
}

func TestLocalRGBHoldingSurvivesUnavailablePublicSummary(t *testing.T) {
	ctx := context.Background()
	f := newRGB11NamingIssueFixture(t)
	manager := f.manager
	manager.rgbManager.scopeStates.stopReconciliations()
	f.rpc.outputs[f.outpoint].UtxoId = indexer.ToUtxoId(1, 0, 0)
	issued, err := manager.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "OFFLINE", Name: "Persisted offline summary asset", Amounts: []uint64{100},
	})
	if err != nil || issued == nil || issued.Projected != 1 {
		t.Fatalf("fixture did not persist a real NIA holding: %+v %v", issued, err)
	}
	if _, err := manager.rgbManager.projectionStore.LoadProof(f.outpoint, issued.AssetName); err != nil {
		t.Fatalf("missing durable local holding: %v", err)
	}
	address := manager.wallet.GetAddress()
	provider := &rgb11SummaryIndexer{rgb11FlowIndexer: f.rpc, summaries: map[string]*indexerwire.AssetSummary{
		address: {Data: []*indexer.AssetInfo{
			{Name: indexer.ASSET_ALL_SAT, Amount: *indexer.NewDefaultDecimal(30_000), BindingSat: 1},
		}},
	}}
	l1 := manager.l1IndexerClient
	l1.mutex.Lock()
	l1.active = provider
	l1.mutex.Unlock()
	knownName := issued.AssetName.String()
	known := func(availability map[string]L1AssetLocalAvailability) bool {
		row, ok := availability[knownName]
		return ok && (row.Available == "100" && row.Locked == "0" || row.Available == "0" && row.Locked == "100")
	}
	_, online, err := manager.GetAssetSummaryWithAvailability(address)
	if err != nil || !known(online) {
		t.Fatalf("online control lacks its named RGB holding: %+v %v", online, err)
	}

	// Leave projection DB and Locker untouched. Drop both the public
	// in-memory base and the derived local view, as on a cold UI session.
	publicSummary := provider.summaries[address]
	manager.l1AssetSummaryMu.Lock()
	clear(manager.l1AssetSummaryBases)
	manager.l1AssetSummaryMu.Unlock()
	manager.rgbManager.invalidateL1AssetView()
	registry, key := manager.rgbManager.scopeStates, manager.rgbManager.rgb11ScopeKey()
	l1.localAssets = manager
	if _, err := manager.indexedTickerOutputs(address, &issued.AssetName); !errors.Is(err, ErrL1AssetBalanceUnavailable) {
		t.Fatalf("missing RGB index must differ from zero holdings: %v", err)
	}
	if rows := manager.GetIndexerClient().GetUtxoListWithTicker(address, &issued.AssetName); rows != nil {
		t.Fatalf("unpublished index must be unavailable, got %+v", rows)
	}
	if output, err := manager.GetIndexerClient().GetTxOutput(f.outpoint); output != nil || !errors.Is(err, ErrL1AssetBalanceUnavailable) {
		t.Fatalf("outpoint lookup must not treat an unpublished RGB carrier as plain BTC: %+v %v", output, err)
	}
	if summary, err := l1.getAssetSummary(address); summary != nil || !errors.Is(err, ErrL1AssetBalanceUnavailable) {
		t.Fatalf("address summary must not expose an unpublished RGB index as zero: %+v %v", summary, err)
	}
	rune := indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_RUNES, Type: "f", Ticker: "PUBLIC"}
	withRune := cloneAssetSummary(publicSummary)
	withRune.Data = append(withRune.Data, &indexer.AssetInfo{Name: rune, Amount: *indexer.NewDefaultDecimal(7)})
	provider.summaries[address] = withRune
	if amount := manager.GetAssetBalance(address, &rune); amount == nil || amount.String() != "7" {
		t.Fatalf("unpublished RGB index blocked a public Runes balance: %v", amount)
	}
	delete(provider.summaries, address)
	registry.mu.RLock()
	cold := registry.assetViews[key]
	registry.mu.RUnlock()
	if cold != nil {
		t.Fatal("an indexer query rebuilt the unpublished RGB index")
	}
	// The producer, not the query or a UI callback, publishes the holding.
	manager.startRGBAssetPublication()
	t.Cleanup(manager.stopAccountBackgroundTasks)
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		registry.mu.RLock()
		published := registry.assetViews[key]
		registry.mu.RUnlock()
		if published != nil && published.index.Output(f.outpoint) != nil {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("RGB projection was not published after invalidation")
		case <-poll.C:
		}
	}
	local, err := manager.rgbManager.GetRGB11AssetBalance(&issued.AssetName)
	if err != nil || local == nil || local.Value.Uint64() != 100 {
		t.Fatalf("offline fixture lost the persisted local balance: %v %v", local, err)
	}
	rows := manager.GetIndexerClient().GetUtxoListWithTicker(address, &issued.AssetName)
	if len(rows) != 1 || rows[0].OutPoint != f.outpoint || rows[0].ToTxOutput().GetAsset(&issued.AssetName).Cmp(local) != 0 {
		t.Fatalf("offline ticker query did not return the persisted RGB allocation: %+v", rows)
	}
	withPublicRGB := cloneAssetSummary(publicSummary)
	withPublicRGB.Data = append(withPublicRGB.Data, &indexer.AssetInfo{Name: issued.AssetName, Amount: *indexer.NewDefaultDecimal(999)})
	provider.summaries[address] = withPublicRGB
	summary, amounts, err := manager.readOnlineL1AssetSummary(address, true)
	if err != nil || !known(amounts) {
		t.Fatalf("published address summary lost the indexed RGB holding: %+v %v", amounts, err)
	}
	result := "0"
	for _, row := range summary.Data {
		if row.Name == issued.AssetName {
			result = row.Amount.String()
		}
	}
	if result != amounts[knownName].Available {
		t.Fatalf("address summary used an RGB row from the public indexer: %s", result)
	}
	delete(provider.summaries, address)
	manager.l1AssetSummaryMu.Lock()
	clear(manager.l1AssetSummaryBases)
	manager.l1AssetSummaryMu.Unlock()
	base := f.rpc.outputs[f.outpoint]
	delete(f.rpc.outputs, f.outpoint)
	output, err := manager.GetIndexerClient().GetTxOutput(f.outpoint)
	if !errors.Is(err, ErrL1OutputLocalOnly) || output == nil || output.GetAsset(&issued.AssetName).Cmp(local) != 0 {
		t.Fatalf("offline outpoint lookup must return the same allocation with unknown public status: %+v %v", output, err)
	}
	script := bytes.Clone(output.OutValue.PkScript)
	output.OutValue.PkScript[0] ^= 0xff
	again, err := manager.GetIndexerClient().GetTxOutput(f.outpoint)
	if !errors.Is(err, ErrL1OutputLocalOnly) || again == nil || !bytes.Equal(again.OutValue.PkScript, script) {
		t.Fatalf("outpoint lookup leaked mutable index data: %v", err)
	}
	psbtAssets, err := manager.GetTxAssetInfoFromPsbt(makeInspectPSBT(t, base))
	if err != nil || psbtAssets == nil || !psbtAssets.L1StatusUnknown ||
		psbtAssets.InputAssets[0].ToTxOutput().GetAsset(&issued.AssetName).Cmp(local) != 0 {
		t.Fatalf("offline PSBT details must show the local allocation and withhold approval: %+v %v", psbtAssets, err)
	}
	f.rpc.outputs[f.outpoint] = base
	for _, cachedOnly := range []bool{false, true} {
		display, err := manager.GetL1AssetDisplay(address, cachedOnly)
		if err != nil || display == nil || display.TotalSats != nil || display.PublicStatus != "unavailable" {
			t.Fatalf("display invented a public balance in mode cachedOnly=%t: %+v %v", cachedOnly, display, err)
		}
		found := false
		for _, row := range display.Assets {
			if row.AssetName == indexer.ASSET_ALL_SAT || row.AssetName == indexer.ASSET_PLAIN_SAT {
				t.Fatalf("display added an unknown BTC entry: %+v", row)
			}
			if row.AssetName == issued.AssetName {
				found = (row.AvailableAmount == "100" && row.LockedAmount == "0") ||
					(row.AvailableAmount == "0" && row.LockedAmount == "100")
			}
		}
		if !found {
			t.Fatalf("fragments of the public index hid the persisted %s: %+v", knownName, display)
		}
	}
	if public, _, err := manager.GetAssetSummaryWithAvailability(address); err == nil || public != nil {
		t.Fatalf("strict summary masquerades local display as complete public data: %+v %v", public, err)
	}
	provider.summaries[address] = &indexerwire.AssetSummary{Data: []*indexer.AssetInfo{}}
	zero, err := manager.GetL1AssetDisplay(address, false)
	if err != nil || zero == nil || zero.TotalSats == nil || *zero.TotalSats != "0" || zero.PublicStatus != "fresh" {
		t.Fatalf("a successfully read empty public list must be a known zero: %+v %v", zero, err)
	}
	delete(provider.summaries, address)
	cached, err := manager.GetL1AssetDisplay(address, false)
	if err != nil || cached == nil || cached.TotalSats == nil || *cached.TotalSats != "0" || cached.PublicStatus != "cached" {
		t.Fatalf("SDK fallback must distinguish a saved public number from a fresh response: %+v %v", cached, err)
	}
	withWhite := cloneAssetSummary(publicSummary)
	withWhite.Data = append(withWhite.Data, &indexer.AssetInfo{Name: indexer.ASSET_PLAIN_SAT, Amount: *indexer.NewDefaultDecimal(30000)})
	provider.summaries[address] = withWhite
	provider.beforePlainResult = manager.rgbManager.invalidateL1AssetView
	plainReads := provider.plainReads
	if summary, err := l1.getAssetSummary(address); summary != nil || !errors.Is(err, ErrL1AssetBalanceUnavailable) {
		t.Fatalf("address summary mixed public rows with a replaced RGB snapshot: %+v %v", summary, err)
	}
	if provider.plainReads != plainReads+1 {
		t.Fatal("test did not exercise the second public indexer read")
	}
}

// Egregious local storage corruption cannot be safely classified as a known
// holding or as an empty wallet. Independent public rows remain meaningful.
func TestL1AssetDisplayReportsUnreadableLocalProjectionWithoutInventingPlainSats(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	manager := f.manager
	manager.rgbManager.scopeStates.stopReconciliations()
	issued, err := manager.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "READERR", Name: "Projection read failure", Amounts: []uint64{100},
	})
	if err != nil || issued == nil {
		t.Fatalf("real issuance setup: %+v %v", issued, err)
	}
	address := manager.wallet.GetAddress()
	rune := indexer.AssetName{Protocol: "runes", Type: "f", Ticker: "KNOWN"}
	provider := &rgb11SummaryIndexer{rgb11FlowIndexer: f.rpc, summaries: map[string]*indexerwire.AssetSummary{
		address: {Data: []*indexer.AssetInfo{
			{Name: indexer.ASSET_ALL_SAT, Amount: *indexer.NewDefaultDecimal(30_000)},
			{Name: indexer.ASSET_PLAIN_SAT, Amount: *indexer.NewDefaultDecimal(30_000)},
			{Name: rune, Amount: *indexer.NewDefaultDecimal(12)},
		}},
	}}
	l1 := manager.l1IndexerClient
	l1.mutex.Lock()
	l1.active = provider
	l1.mutex.Unlock()
	checkKnownZero := func() {
		a, l, err := manager.GetAssetAmountForJS(address, issued.AssetName.String())
		if err != nil || a == nil || l == nil || a.Int64()+l.Int64() != 100 {
			t.Fatalf("checked native/WASM amount lost its real local holding: %v/%v %v", a, l, err)
		}
		// This is a known, readable empty account for the same ticker.
		if err := manager.SwitchAccount(1); err != nil {
			t.Fatal(err)
		}
		a, l, err = manager.GetAssetAmountForJS(manager.wallet.GetAddress(), issued.AssetName.String())
		if err != nil || a == nil || l == nil || a.Sign() != 0 || l.Sign() != 0 {
			t.Fatalf("valid empty local account must be a true zero: %v/%v %v", a, l, err)
		}
		if err := manager.SwitchAccount(0); err != nil {
			t.Fatal(err)
		}
	}
	checkKnownZero()
	summary := provider.summaries[address]
	// A confirmed RGB carrier not in the exact plain response was already
	// excluded by the public indexer (e.g. a recognized rare/foreign asset).
	// Sum the new verified set, never subtract that carrier a second time.
	provider.plain = []*indexerwire.TxOutputInfo{{OutPoint: strings.Repeat("a", 64) + ":1",
		PkScript: f.rpc.outputs[f.outpoint].OutValue.PkScript, Value: 28_400}}
	if got, _, err := manager.GetAssetSummaryWithAvailability(address); err != nil || provider.plainReads != 1 {
		t.Fatalf("same-script exact white query was not made once: %+v %v %d", got, err, provider.plainReads)
	} else {
		for _, row := range got.Data {
			if row.Name == indexer.ASSET_PLAIN_SAT && row.Amount.Int64() != 28_400 {
				t.Fatalf("classified white output balance was not used: %v", row)
			}
		}
	}
	// The public provider may itself use the generic unavailable sentinel.
	// It still must not erase the verified local RGB balance.
	provider.plainErr = fmt.Errorf("mock incomplete classified list: %w", ErrL1AssetBalanceUnavailable)
	if got, availability, err := manager.GetAssetSummaryWithAvailability(address); !errors.Is(err, ErrL1AssetBalanceUnavailable) ||
		!errors.Is(err, errL1WhiteBalanceUnavailable) || got == nil || len(availability) != 1 {
		t.Fatalf("unknown white sats lost independently known local/public values: %+v %+v %v", got, availability, err)
	} else if holding := availability[issued.AssetName.String()]; (holding.Available != "100" || holding.Locked != "0") &&
		(holding.Available != "0" || holding.Locked != "100") {
		t.Fatalf("white-only failure replaced the known local holding: %+v", holding)
	}
	for _, cachedOnly := range []bool{false, true} {
		view, err := manager.GetL1AssetDisplay(address, cachedOnly)
		if err != nil || view == nil || view.LocalStatus != "known" || view.TotalSats == nil || *view.TotalSats != "30000" ||
			provider.plainReads != 3 {
			t.Fatalf("white-only failure confused the local balance or cache fetched again (cached %t): %+v %v", cachedOnly, view, err)
		}
		var foundRGB, foundRune bool
		for _, row := range view.Assets {
			switch row.AssetName {
			case indexer.ASSET_PLAIN_SAT:
				t.Fatalf("display reported an unadjusted white balance (cached %t): %+v", cachedOnly, row)
			case issued.AssetName:
				foundRGB = (row.AvailableAmount == "100" && row.LockedAmount == "0") ||
					(row.AvailableAmount == "0" && row.LockedAmount == "100")
			case rune:
				foundRune = row.Amount == "12"
			}
		}
		if !foundRGB || !foundRune {
			t.Fatalf("public white-only failure lost a valid independent row (cached %t): %+v", cachedOnly, view)
		}
	}
	if provider.summaries[address] != summary {
		t.Fatal("balance read mutated the independent public responses")
	}
	// An invalid output key avoids the single-carrier quarantine path;
	// the system has no attributable outpoint for it.
	key := []byte("rgb11-" + manager.rgbManager.rgb11ScopeKey() + "-output-" + strings.Repeat("z", 64) + ":0")
	provider.beforePlainResult = func() {
		if err := manager.db.Write(key, []byte("unreadable")); err != nil {
			t.Fatal(err)
		}
		manager.rgbManager.invalidateL1AssetView()
	}
	if got, err := manager.GetL1AssetDisplay(address, false); err != nil || got == nil ||
		got.LocalStatus != "unavailable" || len(got.Assets) != 1 || got.Assets[0].AssetName != rune ||
		got.TotalSats == nil || *got.TotalSats != "30000" || provider.plainReads != 4 {
		t.Fatalf("in-flight local failure was labeled a known local balance: %+v %v", got, err)
	}
	provider.beforePlainResult = nil
	if got, _, err := manager.GetAssetSummaryWithAvailability(address); !errors.Is(err, ErrL1AssetBalanceUnavailable) ||
		got == nil || provider.plainReads != 4 {
		t.Fatalf("strict summary masked the unreadable projection: %+v %v", got, err)
	}
	if a, l := manager.GetAssetAmount(address, &issued.AssetName, nil); a != nil || l != nil {
		t.Fatalf("legacy native amount invented zero: %v/%v", a, l)
	}
	if a, l, err := manager.GetAssetAmountForJS(address, issued.AssetName.String()); !errors.Is(err, ErrL1AssetBalanceUnavailable) || a != nil || l != nil {
		t.Fatalf("WASM native path hid real projection error: %v/%v %v", a, l, err)
	}
	for _, cachedOnly := range []bool{false, true} {
		got, err := manager.GetL1AssetDisplay(address, cachedOnly)
		if err != nil || got == nil || got.LocalStatus != "unavailable" || got.TotalSats == nil || *got.TotalSats != "30000" ||
			len(got.Assets) != 1 || got.Assets[0].AssetName != rune || got.Assets[0].Amount != "12" {
			t.Fatalf("public rows and unknown local BTC were not kept separate (cached %t): %+v %v", cachedOnly, got, err)
		}
	}
	if !manager.utxoLockerL1.IsLocked(f.outpoint) {
		t.Fatal("display fallback removed an existing protection")
	}
}

type strictNativeBalanceHTTP struct {
	HttpClient
	path     string
	response []byte
	fail     error
	gets     int
}

func (f *strictNativeBalanceHTTP) SendGetRequest(url *URL) ([]byte, error) {
	f.gets++
	if url.Path != f.path {
		return nil, fmt.Errorf("unexpected native balance route %s", url.Path)
	}
	return f.response, f.fail
}

func TestNativeBTCAvailabilityForJSRejectsFailedFetchAndAcceptsEmptyOnce(t *testing.T) {
	const address = "strict-balance-fixture"
	remote := &strictNativeBalanceHTTP{path: "test/v3/address/asset/" + address + "/::"}
	client := NewIndexerClient("http", "127.0.0.1:1", "test", remote)
	l1 := NewIndexerRPCClientMgr()
	l1.Set(client)
	database := newMemoryKVDB()
	m := &Manager{db: database, l1IndexerClient: l1, utxoLockerL1: NewUtxoLocker(database, client, L1_NETWORK_BITCOIN)}
	m.utxoLockerL1.Init()
	remote.fail = fmt.Errorf("upstream status 503")
	if available, locked, err := m.GetAssetAmountForJS(address, "::"); err == nil || available != nil || locked != nil || remote.gets != 1 {
		t.Fatalf("strict JS exposed network failure as zero or retried: available=%v locked=%v err=%v GETs=%d", available, locked, err, remote.gets)
	}
	available, locked := m.GetAssetAmount(address, &ASSET_PLAIN_SAT, nil)
	if available.Int64() != 0 || locked.Int64() != 0 || remote.gets != 2 {
		t.Fatal("legacy Go accessor changed its existing fallback or made extra reads")
	}
	remote.fail = nil
	remote.response = []byte(`{"code":0,"msg":"ok","data":[]}`)
	available, locked, err := m.GetAssetAmountForJS(address, "::")
	if err != nil || available.Int64() != 0 || locked.Int64() != 0 || remote.gets != 3 {
		t.Fatalf("a real empty successful response isn't a known zero: %v %v %v, GETs=%d", available, locked, err, remote.gets)
	}
	const free = "00000000000000000000000000000000000000000000000000000000000000aa:0"
	const reserved = "00000000000000000000000000000000000000000000000000000000000000bb:1"
	const carrier = "00000000000000000000000000000000000000000000000000000000000000cc:2"
	if err := m.utxoLockerL1.SetLockReason(reserved, sdkcommon.UtxoLockManual); err != nil {
		t.Fatal(err)
	}
	if err := m.utxoLockerL1.SetLockReason(carrier, sdkcommon.UtxoLockRGB); err != nil {
		t.Fatal(err)
	}
	remote.response, err = json.Marshal(indexerwire.UtxosWithAssetRespV3{
		Data: []*indexerwire.TxOutputInfo{{OutPoint: free, Value: 1500}, {OutPoint: reserved, Value: 2000}, {OutPoint: carrier, Value: 330}},
	})
	if err != nil {
		t.Fatal(err)
	}
	available, locked, err = m.GetAssetAmountForJS(address, "::")
	if err != nil || available.Int64() != 1500 || locked.Int64() != 2000 || remote.gets != 4 {
		t.Fatalf("strict JS did not use the same one-fetch Locker partition: %v %v %v, GETs=%d", available, locked, err, remote.gets)
	}
}

func makeInspectPSBT(t *testing.T, input *TxOutput) string {
	t.Helper()
	point, err := wire.NewOutPointFromString(input.OutPointStr)
	if err != nil {
		t.Fatal(err)
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(point, nil, nil))
	tx.AddTxOut(wire.NewTxOut(input.Value()-100, input.OutValue.PkScript))
	packet, err := psbt.NewFromUnsignedTx(tx)
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	if err := packet.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw.Bytes())
}

func requireUnknownProofPSBT(t *testing.T, manager *Manager, input *TxOutput) {
	t.Helper()
	manager.utxoLockerL1.mutex.RLock()
	row := manager.utxoLockerL1.lockmap[input.OutPointStr]
	manager.utxoLockerL1.mutex.RUnlock()
	if row != nil {
		t.Fatal("test requires independent custody without a raw Locker row")
	}
	result, err := manager.GetTxAssetInfoFromPsbt(makeInspectPSBT(t, input))
	if result != nil || !errors.Is(err, ErrL1AssetBalanceUnavailable) {
		t.Fatalf("proof-only custody was displayed as ordinary BTC: %+v %v", result, err)
	}
}

// Use the public PSBT inspection seam with the sibling's actual originating
// script. A corrupt receipt must not relabel that physical output as BTC.
func TestPSBTSiblingRGBApproval(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	manager := f.manager
	manager.rgbManager.scopeStates.stopReconciliations()
	issued, err := manager.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "PSBT", Name: "Sibling PSBT assets", Amounts: []uint64{100},
	})
	if err != nil || issued == nil || len(issued.OutPoints) != 1 || issued.OutPoints[0] != f.outpoint {
		t.Fatalf("actual RGB issuance did not use its fixture carrier: %+v %v", issued, err)
	}
	proof, err := manager.rgbManager.projectionStore.LoadProof(f.outpoint, issued.AssetName)
	if err != nil || proof == nil {
		t.Fatalf("read originating RGB proof: %v", err)
	}
	oldScope := manager.rgbManager.rgb11ScopeKey()
	if err := manager.SwitchAccount(1); err != nil {
		t.Fatal(err)
	}
	active := manager.wallet.GetAddress()
	manager.l1IndexerClient.localAssets = manager
	// Wait for the real publisher to make the originating sibling's
	// committed holding available; the PSBT reader must not build the view.
	manager.startRGBAssetPublication()
	t.Cleanup(manager.stopAccountBackgroundTasks)
	registry := manager.rgbManager.scopeStates
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		registry.mu.RLock()
		view := registry.assetViews[oldScope]
		ready := view != nil && view.index.Output(f.outpoint) != nil
		registry.mu.RUnlock()
		if ready {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("RGB index did not publish the originating sibling's output")
		case <-poll.C:
		}
	}
	output, err := manager.GetIndexerRPCClient().GetTxOutput(f.outpoint)
	if err != nil || output == nil {
		t.Fatalf("indexer lookup did not overlay the verified local RGB asset: %+v %v", output, err)
	}
	if amount := output.GetAsset(&issued.AssetName); amount == nil || amount.Int64() != 100 {
		t.Fatalf("indexer lookup returned the wrong local asset amount: %v", amount)
	}
	encoded := makeInspectPSBT(t, f.rpc.outputs[f.outpoint])
	display, err := manager.GetTxAssetInfoFromPsbt(encoded)
	if err != nil || display == nil || len(display.InputAssets) != 1 || len(display.InputAssets[0].Assets) != 1 ||
		display.InputAssets[0].Assets[0].AssetName != issued.AssetName {
		t.Fatalf("healthy attributable sibling was not shown as RGB: %+v %v", display, err)
	}
	if _, err := manager.SignPsbt(encoded, false); err == nil {
		t.Fatal("approval display must not authorize a sibling's protected input")
	}
	key := []byte("rgb11-" + oldScope + "-validation-" + proof.ConsignmentHash)
	if err := manager.db.Write(key, []byte{0xff, 0x00}); err != nil {
		t.Fatal(err)
	}
	manager.rgbManager.invalidateL1AssetScope(oldScope)
	display, err = manager.GetTxAssetInfoFromPsbt(encoded)
	if display != nil || !errors.Is(err, ErrL1AssetBalanceUnavailable) || manager.wallet.GetAddress() != active {
		t.Fatalf("a damaged sibling was mislabeled or changed the active account: %+v %v", display, err)
	}
}

// Creating accounts 1 and 2 in one switch must publish both, even when
// account 1 is never selected and a read must not build its view.
func TestRGBAssetPublisherWarmsUnselectedNewAccount(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	manager := f.manager
	manager.rgbManager.scopeStates.stopReconciliations()
	manager.startRGBAssetPublication()
	t.Cleanup(manager.stopAccountBackgroundTasks)

	if err := manager.SwitchAccount(2); err != nil {
		t.Fatal(err)
	}
	middle := manager.wallet.GetAddressByIndex(1)
	selected := manager.wallet.GetAddress()
	if middle == "" || selected == "" || selected == middle {
		t.Fatal("expected distinct account 1 and 2 addresses")
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		one, errOne := manager.readPublishedL1AssetView(middle)
		two, errTwo := manager.readPublishedL1AssetView(selected)
		if one != nil && two != nil && errOne == nil && errTwo == nil {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("new account views not published: account 1: %v; account 2: %v", errOne, errTwo)
		case <-poll.C:
		}
	}
	// Simulate the worker having dequeued the only request for account 1
	// just before a second, metadata-only catalog commit.
	stale, ok := manager.localRGB11ScopeForAddress(middle)
	if !ok {
		t.Fatal("account 1 missing from committed catalog")
	}
	registry := manager.rgbManager.scopeStates
	key := rgb11StorageScope(stale.walletID, stale.accountIndex)
	registry.mu.Lock()
	delete(registry.assetViews, key)
	registry.mu.Unlock()
	if err := manager.UpdateWalletName(stale.walletID, "new publication test name"); err != nil {
		t.Fatal(err)
	}
	manager.publishRGBAssetScope(stale)

	retryDeadline := time.NewTimer(3 * time.Second)
	defer retryDeadline.Stop()
	for {
		if view, err := manager.readPublishedL1AssetView(middle); view != nil && err == nil {
			return
		}
		select {
		case <-retryDeadline.C:
			t.Fatal("catalog change dropped the in-flight publication request")
		case <-poll.C:
		}
	}
}
