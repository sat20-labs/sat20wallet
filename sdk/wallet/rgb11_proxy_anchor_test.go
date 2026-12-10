package wallet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/stretchr/testify/require"
)

// Use the real IndexerClient decoder with the existing synthetic Bitcoin
// ledger. Only the final indexed-tip observation can diverge from that ledger.
type proxyAnchorFixtureHTTP struct {
	*rgb11VisibilityFixtureHTTP
	lastHeight int
	lastHash   string
	indexed    atomic.Int32
}

func (e *proxyAnchorFixtureHTTP) SendGetRequest(url *URL) ([]byte, error) {
	path := strings.TrimPrefix(url.Path, "/fixture")
	if path == "/bestheight" {
		height := (&coreE2EL1Indexer{chain: e.chain}).GetSyncHeight()
		if e.indexed.Add(1) == 2 && e.lastHeight != 0 {
			height = e.lastHeight
		}
		return json.Marshal(indexerwire.BestHeightResp{Data: map[string]int{"height": height}})
	}
	if e.lastHash != "" && e.indexed.Load() == 2 && path == rgb11VisibilityHash+"100" {
		return json.Marshal(indexerwire.BlockHashResp{Data: e.lastHash})
	}
	return e.rgb11VisibilityFixtureHTTP.SendGetRequest(url)
}

func (e *proxyAnchorFixtureHTTP) SendPostRequest(url *URL, raw []byte) ([]byte, error) {
	l1 := &coreColdL1Indexer{coreE2EL1Indexer: &coreE2EL1Indexer{chain: e.chain}}
	switch strings.TrimPrefix(url.Path, "/fixture") {
	case rgb11VisibilityTx:
		var req indexerwire.BitcoinTxIDsReq
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		var response indexerwire.BitcoinTxStatusResp
		for _, id := range req.TxIDs {
			row, err := l1.GetBitcoinTxStatus(id)
			if err != nil {
				return nil, err
			}
			response.Data = append(response.Data, row)
		}
		return json.Marshal(response)
	case "/v3/bitcoin/rawtx/batch":
		var req indexerwire.BitcoinTxIDsReq
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		var response indexerwire.BitcoinRawTxResp
		for _, id := range req.TxIDs {
			row, err := l1.GetBitcoinRawTx(id)
			if err != nil {
				return nil, err
			}
			response.Data = append(response.Data, row)
		}
		return json.Marshal(response)
	case "/v3/bitcoin/outspends/batch":
		var req indexerwire.BitcoinOutpointsReq
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		var response indexerwire.BitcoinOutspendsResp
		for _, point := range req.Outpoints {
			row, err := l1.GetBitcoinOutspend(point)
			if err != nil {
				return nil, err
			}
			response.Data = append(response.Data, row)
		}
		return json.Marshal(response)
	default:
		return e.rgb11VisibilityFixtureHTTP.SendPostRequest(url, raw)
	}
}

type proxyAnchorLockDB struct {
	indexer.KVDB
	prefix         string
	inputKey       string
	anchorPresent  func() bool
	staged         int
	stagedInput    int
	stagedUnbacked int
}

type proxyAnchorLockBatch struct {
	indexer.WriteBatch
	db *proxyAnchorLockDB
}

func (d *proxyAnchorLockDB) NewAtomicWriteBatch() indexer.WriteBatch {
	batch, err := NewAtomicWriteBatch(d.KVDB)
	if err != nil {
		return nil
	}
	return &proxyAnchorLockBatch{WriteBatch: batch, db: d}
}

func (b *proxyAnchorLockBatch) Put(key, value []byte) error {
	var lock LockedUtxo
	if strings.HasPrefix(string(key), b.db.prefix) && DecodeFromBytes(value, &lock) == nil && lock.ReservationID != "" {
		b.db.staged++
		if string(key) == b.db.inputKey {
			b.db.stagedInput++
		}
		if !b.db.anchorPresent() {
			b.db.stagedUnbacked++
		}
	}
	return b.WriteBatch.Put(key, value)
}

func TestRGB11ProxyFirstAnchor(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	for _, tc := range []struct {
		name       string
		lastHeight int
		lastHash   string
		badAnchor  bool
		wantErr    error
	}{
		{name: "anchor_before_reservation_and_relay"},
		{name: "indexed_tip_regresses", lastHeight: 99, wantErr: errRGB11StaleLocal},
		{name: "indexed_tip_changes_at_same_height", lastHash: strings.Repeat("2", 64), wantErr: errRGB11StaleLocal},
		{name: "corrupt_existing_anchor", badAnchor: true, wantErr: ErrRGB11Inconsistent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			chain := newCoreE2EChain()
			httpFixture := &proxyAnchorFixtureHTTP{
				rgb11VisibilityFixtureHTTP: &rgb11VisibilityFixtureHTTP{chain: chain},
			}
			backend := NewIndexerClient("http", "fixture.invalid", "/fixture", httpFixture)
			evidence := newIndexerBitcoinEvidenceProvider(backend)
			remote := newRGB11MemoryDKVSHTTP()
			client := newRGB11MessageNodeClient(remote)
			sender := newRGB11ActivatedFlowAccount(t, coreE2ESenderMnemonic, remote, client, evidence, backend)
			recipient := newRGB11ActivatedFlowAccount(t, coreE2EReceiverMnemonic, remote, client, evidence, backend)
			chain.fund(t, sender.wallet.GetAddress(), 2)
			l1 := &coreE2EL1Indexer{chain: chain}
			tip, err := chain.GetTip()
			require.NoError(t, err)
			fundingHeight := int(tip.Height) - 5
			fundingHash, err := l1.GetBlockHash(fundingHeight)
			require.NoError(t, err)
			// At indexed height 100 these confirmed funding transactions have six confirmations.
			chain.mu.Lock()
			for id, status := range chain.status {
				status.BlockHeight, status.BlockHash = int64(fundingHeight), fundingHash
				chain.status[id] = status
			}
			chain.mu.Unlock()
			issued, err := sender.IssueRGB11Asset(ctx, RGB11IssueRequest{
				Schema: "NIA", Ticker: "ANCHOR", Name: "Proxy first anchor", Amounts: []uint64{100},
			})
			require.NoError(t, err)
			require.Len(t, issued.OutPoints, 1)
			installRGB11PublicContractFixture(t, sender, remote, issued.ContractID)
			require.NoError(t, sender.SyncAccountManagementState(ctx))
			sender.stopAccountBackgroundTasks()
			recipient.stopAccountBackgroundTasks()
			rgb := sender.rgbManager
			scope, err := rgb.rgb11AccountManagedScopeID()
			require.NoError(t, err)
			require.NoError(t, sender.CheckAccountWrite(rgb11AccountManagedProviderID, scope))
			require.Zero(t, rgb.rgb11ScopeState().coldStartup)
			key := rgb.l1MonitorMetadataKey()
			_, err = rgb.projectionStore.LoadLocalMetadata(key)
			require.ErrorIs(t, err, indexer.ErrKeyNotFound)
			if tc.badAnchor {
				point := RGB11L1ChainPoint{Height: 100, Hash: "invalid-block-hash"}
				require.NoError(t, rgb.saveRGB11L1MonitorCheckpoint(&rgb11L1MonitorCheckpoint{
					Version: rgb11L1MonitorCheckpointVersion, Tip: point, Blocks: []RGB11L1ChainPoint{point},
				}))
			}
			before, beforeErr := rgb.projectionStore.LoadLocalMetadata(key)
			hasAnchor := func() bool {
				anchor, err := rgb.loadRGB11ProxyAnchor()
				return err == nil && anchor.Tip.Height == tip.Height && anchor.Tip.Hash == tip.BlockHash
			}
			relay := &rgb11ProxyTestServer{}
			var uploads, unbackedUploads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasPrefix(req.Header.Get("Content-Type"), "multipart/form-data") {
					uploads.Add(1)
					if !hasAnchor() {
						unbackedUploads.Add(1)
					}
				}
				relay.serveHTTP(w, req)
			}))
			defer server.Close()
			invoice, err := recipient.CreateRGB11Invoice(RGB11InvoiceRequest{
				Mode: "witness", TransportMode: RGB11ProxyTransport, ContractID: issued.ContractID,
				TransportEndpoints: []string{"rpc://" + strings.TrimPrefix(server.URL, "http://")},
				AmountRaw:          "30", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
			})
			require.NoError(t, err)
			locker := sender.utxoLockerL1
			observer := &proxyAnchorLockDB{KVDB: locker.db,
				prefix: GetLockedUtxoKey(locker.network, ""), inputKey: GetLockedUtxoKey(locker.network, issued.OutPoints[0]),
				anchorPresent: hasAnchor,
			}
			locker.db = observer
			defer func() { locker.db = observer.KVDB }()
			httpFixture.lastHeight, httpFixture.lastHash = tc.lastHeight, tc.lastHash
			httpFixture.indexed.Store(0)
			prepared, err := sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{
				Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1,
			})
			require.Zero(t, uploads.Load())
			require.Zero(t, chain.broadcastCount())
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.ErrorContains(t, err, "prepare RGB11 Proxy checkpoint")
				require.Nil(t, prepared)
				require.Zero(t, observer.staged)
				after, afterErr := rgb.projectionStore.LoadLocalMetadata(key)
				require.Equal(t, beforeErr, afterErr)
				require.Equal(t, before, after)
				states, err := rgb.projectionStore.ListTransfers()
				require.NoError(t, err)
				require.Empty(t, states)
				if tc.badAnchor {
					require.Zero(t, httpFixture.indexed.Load())
				} else {
					require.EqualValues(t, 2, httpFixture.indexed.Load())
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, prepared)
			require.EqualValues(t, 2, httpFixture.indexed.Load())
			require.Equal(t, 1, observer.stagedInput)
			require.Zero(t, observer.stagedUnbacked)
			anchor, err := rgb.loadRGB11ProxyAnchor()
			require.NoError(t, err)
			expected, err := buildRGB11L1MonitorCheckpoint(RGB11L1ChainPoint{Height: tip.Height, Hash: tip.BlockHash},
				func(height int64) (string, error) { return l1.GetBlockHash(int(height)) })
			require.NoError(t, err)
			require.Equal(t, expected, anchor)
			pending, err := rgb.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
			require.NoError(t, err)
			lock := locker.GetLockedUtxoList()[issued.OutPoints[0]]
			require.NotNil(t, lock)
			require.NotEmpty(t, pending.ReservationID)
			require.Equal(t, pending.ReservationID, lock.ReservationID)
			delivery, err := sender.DeliverAndBroadcastRGB11ProxyTransfer(ctx, []string{prepared.State.TransferID})
			require.NoError(t, err)
			require.True(t, delivery.AwaitingACK)
			require.False(t, delivery.Broadcast)
			require.EqualValues(t, 1, uploads.Load())
			require.Zero(t, unbackedUploads.Load())
			require.Zero(t, chain.broadcastCount())
		})
	}
}
