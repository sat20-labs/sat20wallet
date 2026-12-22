package wallet

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/stretchr/testify/require"
)

// Observe only the restoring client, even when other wallets share the DKVS endpoint.
type rgbImportDKVS struct {
	*rgb11MemoryDKVSHTTP
	registryKey             string
	mu                      sync.Mutex
	syncs, registry         int
	lastSync, firstRegistry time.Time
}

func (h *rgbImportDKVS) SendDKVSPostContext(ctx context.Context, path string, body []byte) ([]byte, error) {
	result, err := h.rgb11MemoryDKVSHTTP.SendDKVSPostContext(ctx, path, body)
	if path == "/v3/dkvs/active/sync" {
		h.mu.Lock()
		h.syncs++
		if h.firstRegistry.IsZero() {
			h.lastSync = time.Now()
		}
		h.mu.Unlock()
	}
	return result, err
}

func (h *rgbImportDKVS) SendDKVSGetContext(ctx context.Context, path string, query map[string]string) ([]byte, error) {
	if path == "/v3/dkvs/record" && h.registryKey != "" && query["key"] == h.registryKey {
		h.mu.Lock()
		if h.registry == 0 {
			h.firstRegistry = time.Now()
		}
		h.registry++
		h.mu.Unlock()
	}
	return h.rgb11MemoryDKVSHTTP.SendDKVSGetContext(ctx, path, query)
}

// Count transport calls, not evidence-provider lookups or rows in a batch.
// Only the restoring wallet's RGB indexer is subject to the simulated RTT.
type rgbImportHTTP struct {
	index        *coreColdL1Indexer
	delay        time.Duration
	mu           sync.Mutex
	tips         []time.Time
	build, check map[string]int
	rawIDs       map[string]bool
	rawRepeats   int
}

func (h *rgbImportHTTP) SendGetRequest(u *URL) ([]byte, error) {
	if !strings.HasSuffix(u.Path, "/v3/bitcoin/tip") {
		return nil, fmt.Errorf("unexpected RGB import GET %s", u.Path)
	}
	h.mu.Lock()
	h.tips = append(h.tips, time.Now())
	h.mu.Unlock()
	time.Sleep(h.delay)
	tip, err := h.index.GetBitcoinTip()
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"data": tip})
}

func (h *rgbImportHTTP) SendPostRequest(u *URL, body []byte) ([]byte, error) {
	var req struct{ TxIDs, Outpoints []string }
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	path := strings.TrimPrefix(u.Path, "testnet/v3/bitcoin/")
	h.mu.Lock()
	if path == "rawtx/batch" || path == "tx/evidence/batch" {
		for _, id := range req.TxIDs {
			if h.rawIDs[id] {
				h.rawRepeats++
			}
			h.rawIDs[id] = true
		}
	}
	if len(h.tips) < 2 {
		h.build[path]++
	} else {
		h.check[path]++
	}
	h.mu.Unlock()
	time.Sleep(h.delay)
	keys := append(req.TxIDs, req.Outpoints...)
	rows := make([]any, 0, len(keys))
	for _, key := range keys {
		var row any
		var err error
		switch path {
		case "tx/evidence/batch":
			status, err := h.index.GetBitcoinTxStatus(key)
			if err != nil {
				return nil, err
			}
			raw, err := h.index.GetBitcoinRawTx(key)
			if err != nil {
				return nil, err
			}
			row = &indexerwire.BitcoinTxEvidence{BitcoinTxStatus: *status, RawTx: raw.RawTx}
		case "outpoints/evidence/batch":
			utxo, err := h.index.GetBitcoinUTXOStatus(key)
			if err != nil {
				return nil, err
			}
			spend, err := h.index.GetBitcoinOutspend(key)
			if err != nil {
				return nil, err
			}
			row = &indexerwire.BitcoinOutpointEvidence{BitcoinUTXOStatus: *utxo, SpendingTx: spend.SpendingTx}
		case "tx/status/batch":
			row, err = h.index.GetBitcoinTxStatus(key)
		case "rawtx/batch":
			row, err = h.index.GetBitcoinRawTx(key)
		case "outspends/batch":
			row, err = h.index.GetBitcoinOutspend(key)
		case "utxos/status":
			row, err = h.index.GetBitcoinUTXOStatus(key)
		default:
			return nil, fmt.Errorf("unexpected RGB import POST %s", u.Path)
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return json.Marshal(map[string]any{"data": rows})
}

// The three tip reads start the projection, check it after construction,
// and check it again immediately before committing the restored data.
func (h *rgbImportHTTP) report(t *testing.T, dkvs *rgbImportDKVS, start, validated, discovered, done time.Time) int {
	dkvs.mu.Lock()
	syncs, registry := dkvs.syncs, dkvs.registry
	synced, registered := dkvs.lastSync, dkvs.firstRegistry
	dkvs.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	calls := len(h.tips)
	for _, n := range h.build {
		calls += n
	}
	for _, n := range h.check {
		calls += n
	}
	t.Logf("total=%v validate=%v discover=%v catalog=%v active_sync=%d registry=%d RGB_BTC=%d tips=%d build=%v check=%v",
		done.Sub(start), validated.Sub(start), discovered.Sub(validated), done.Sub(discovered), syncs, registry, calls, len(h.tips), h.build, h.check)
	if dkvs.registryKey != "" {
		require.Positive(t, registry)
		t.Logf("rawtx unique=%d repeated=%d", len(h.rawIDs), h.rawRepeats)
		require.Zero(t, h.rawRepeats)
		require.Equal(t, map[string]int{"tx/evidence/batch": 1, "outpoints/evidence/batch": 1}, h.build)
		require.Equal(t, map[string]int{"tx/status/batch": 1, "outspends/batch": 1, "utxos/status": 1}, h.check)
		require.Len(t, h.tips, 3)
	}
	if !synced.IsZero() && !registered.IsZero() && len(h.tips) > 0 {
		t.Logf("to last sync=%v sync to registry=%v registry to first tip=%v", synced.Sub(validated), registered.Sub(synced), h.tips[0].Sub(registered))
	}
	if len(h.tips) == 3 {
		a, b, c := h.tips[0], h.tips[1], h.tips[2]
		t.Logf("discover to first tip=%v build=%v recheck=%v final tip to return=%v", a.Sub(validated), b.Sub(a), c.Sub(b), discovered.Sub(c))
	}
	return calls
}

// Keep the restored amount fixed at 100 while changing history and carrier count.
// Funding, transfers, publication and all balance checks are outside the import timer.
func TestRGBMnemonicImportHistory(t *testing.T) {
	old := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = old })
	const password = "recovery-test-password"
	for _, tc := range []struct{ held, history int }{{0, 0}, {1, 0}, {1, 4}, {1, 20}, {4, 4}} {
		t.Run(fmt.Sprintf("held%d_history%d", tc.held, tc.history), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			defer cancel()
			chain := newCoreE2EChain()
			remote := newRGB11MemoryDKVSHTTP()
			source := newRGB11AccountScopeRecoveryManager(t, remote, chain)
			_, active, _, _ := setupRGBImportBackup(t, ctx, source, password)
			scope := coreSelectedRGBScope(source)
			var issued *RGB11IssueResult
			var registryKey string
			if tc.held > 0 {
				chain.fund(t, source.GetWallet().GetAddress(), 32)
				amounts := make([]uint64, tc.held)
				for i := range amounts {
					amounts[i] = 100 / uint64(tc.held)
				}
				amounts[0] += uint64(tc.history)
				var err error
				issued, err = source.IssueRGB11Asset(ctx, RGB11IssueRequest{
					Schema: "NIA", Ticker: "HIST", Name: "Import history", Amounts: amounts,
				})
				require.NoError(t, err)
				registryKey = installRGB11PublicContractFixture(t, source, remote, issued.ContractID).Key
			}
			if tc.history > 0 {
				receiver := newRGB11ActivatedFlowAccount(t, coreE2EReceiverMnemonic, remote,
					newRGB11MessageNodeClient(remote), chain, &coreE2EL1Indexer{chain: chain})
				receiver.rgbManager.scopeStates.stopReconciliations()
				for i := 0; i < tc.history; i++ {
					send := prepareChainSend(t, source, receiver, issued.ContractID, "1")
					id, err := source.BroadcastRGB11OutOfBand([]string{send.State.TransferID})
					require.NoError(t, err)
					chain.confirm(id)
					pending, err := source.rgbManager.projectionStore.LoadPendingTransfer(send.State.TransferID)
					require.NoError(t, err)
					applyObservedRGB11HistoryBlock(t, source, pending, int64(i+1))
					_, err = source.RefreshRGB11State(ctx)
					require.NoError(t, err)
				}
			}
			require.Equal(t, tc.history, chain.broadcastCount())
			require.NoError(t, source.SyncAccountManagementState(ctx))
			if issued != nil {
				require.NoError(t, source.WaitAccountBackup(ctx, rgb11AccountManagedProviderID, scope))
			}
			points, err := source.rgbManager.rgb11CarrierPoints(source.utxoLockerL1.GetLockedUtxoList())
			require.NoError(t, err)
			require.Len(t, points, tc.held)
			source.Close()
			require.NoError(t, source.db.Close())
			source.db = nil

			for _, delay := range []time.Duration{0, 10 * time.Millisecond} {
				t.Run(delay.String(), func(t *testing.T) {
					target := newRGB11AccountScopeRecoveryManager(t, remote, chain)
					require.Empty(t, target.GetWalletCatalog())
					probe := &rgbImportHTTP{index: &coreColdL1Indexer{coreE2EL1Indexer: &coreE2EL1Indexer{chain: chain}},
						delay: delay, build: map[string]int{}, check: map[string]int{}, rawIDs: map[string]bool{}}
					target.rgbManager.evidence = newIndexerBitcoinEvidenceProvider(NewIndexerClient("http", "btc.test", "testnet", probe))
					dkvs := &rgbImportDKVS{rgb11MemoryDKVSHTTP: remote, registryKey: registryKey}
					target.SetDKVSHttpClient(dkvs)

					// PWA import of an existing account, through the SDK calls behind WASM.
					start := time.Now()
					identity, err := target.ValidateMnemonic(coreE2ESenderMnemonic, "")
					validated := time.Now()
					require.NoError(t, err)
					id, err := target.DiscoverAccountRootForImport(ctx, identity.Normalized, password, true)
					discovered := time.Now()
					require.NoError(t, err)
					catalog, err := target.GetWalletCatalogSnapshot()
					done := time.Now()
					require.NoError(t, err)
					require.Equal(t, identity.AccountID, id)
					require.Equal(t, active.AccountID, id)
					require.Equal(t, id, catalog.RootAccountID)
					require.Len(t, catalog.Wallets, 1)
					require.Equal(t, catalog.Wallets[0].ID, catalog.CurrentWalletID)
					require.Equal(t, identity.Address, target.GetWallet().GetAddress())

					calls := probe.report(t, dkvs, start, validated, discovered, done)
					require.Equal(t, tc.history, chain.broadcastCount())
					if issued != nil {
						target.mutex.RLock()
						local, err := target.readAccountLocal(id, rgb11AccountManagedProviderID, scope)
						target.mutex.RUnlock()
						require.NoError(t, err)
						require.NotNil(t, local)
						require.False(t, local.Restoring, local.LastError)
						require.Empty(t, local.LastError)
						t.Logf("RGB backup bytes=%d", len(local.Value))
					}
					restored, err := target.rgbManager.rgb11CarrierPoints(target.utxoLockerL1.GetLockedUtxoList())
					require.NoError(t, err)
					require.ElementsMatch(t, points, restored)
					if issued == nil {
						require.Zero(t, calls)
						return
					}
					require.Positive(t, calls)
					assertRGB11PublicScopeBalance(t, target, issued.AssetName, 100)
					available, locked, err := target.GetAssetAmountForJS(identity.Address, issued.AssetName.String())
					require.NoError(t, err)
					require.Equal(t, "100", available.String())
					require.Equal(t, "0", locked.String())
				})
			}
		})
	}
}
