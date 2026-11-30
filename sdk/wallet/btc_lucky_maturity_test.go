package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	btctxscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/indexer/share/btclucky"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

type luckySettlementRPC struct {
	*luckyRewardRPC
	mempool                          *swire.MsgTx
	sends                            []string
	history                          []sindexer.BTCLuckyBlock
	sendErr                          error
	confirmationErr                  error
	height                           int
	hashes                           map[int]string
	rawReads, ascendReads, coreReads int
}

func (r *luckySettlementRPC) IsCoreNode([]byte) (bool, error) {
	r.coreReads++
	return true, nil
}
func (r *luckySettlementRPC) GetBestHeight() int64 { return int64(r.height) }
func (r *luckySettlementRPC) GetSyncHeight() int   { return r.height }
func (r *luckySettlementRPC) GetBlockHash(height int) (string, error) {
	return luckyTestBlockHash(r.hashes, height), nil
}
func (r *luckySettlementRPC) GetAscendData(point string) (*sindexer.AscendData, error) {
	r.ascendReads++
	return r.luckyRewardRPC.GetAscendData(point)
}
func (r *luckySettlementRPC) GetTxInfo(id string) (*indexerwire.TxSimpleInfo, error) {
	if r.confirmationErr != nil {
		return nil, r.confirmationErr
	}
	if r.ascend != nil && id == r.ascend.AnchorTxId && r.height >= r.ascend.Height {
		return &indexerwire.TxSimpleInfo{TxID: id, BlockHeight: int64(r.ascend.Height),
			Confirmations: uint64(r.height - r.ascend.Height + 1)}, nil
	}
	return nil, fmt.Errorf("transaction not confirmed on current SatoshiNet branch")
}
func (r *luckySettlementRPC) GetRawTx(id string) (string, error) {
	r.rawReads++
	if r.mempool != nil && r.mempool.TxID() == id {
		return EncodeMsgTx_SatsNet(r.mempool)
	}
	return r.luckyRewardRPC.GetRawTx(id)
}
func (r *luckySettlementRPC) BroadCastTx_SatsNet(tx *swire.MsgTx) (string, error) {
	r.sends = append(r.sends, tx.TxID())
	if r.sendErr != nil {
		return "", r.sendErr
	}
	r.mempool = tx
	return tx.TxID(), nil
}
func (r *luckySettlementRPC) getBTCLuckyBlocks(address string, start, limit int) (*sindexer.BTCLuckyBlocks, error) {
	result := &sindexer.BTCLuckyBlocks{IndexedHeight: r.height, Start: start, Limit: limit}
	for _, item := range r.history {
		if item.RewardAddress == address {
			result.Items = append(result.Items, item)
		}
	}
	result.Total = len(result.Items)
	start = min(start, result.Total)
	result.Items = result.Items[start:min(start+limit, result.Total)]
	return result, nil
}

type luckySettlementBitcoinRPC struct {
	*luckyRewardRPC
	height                              int
	hashes                              map[int]string
	reads, rawReads, proofReads, spends int
	infoReads                           atomic.Int32
	infoUnavailable                     atomic.Bool
	mempoolSpent                        bool
	tipErr                              error
}

func (r *luckySettlementBitcoinRPC) GetBitcoinTip() (*indexerwire.BitcoinTip, error) {
	if r.tipErr != nil {
		return nil, r.tipErr
	}
	return &indexerwire.BitcoinTip{Height: int64(r.height), BlockHash: luckyTestBlockHash(r.hashes, r.height)}, nil
}
func (r *luckySettlementBitcoinRPC) GetSyncHeight() int { return r.height }
func (r *luckySettlementBitcoinRPC) GetBlockHash(height int) (string, error) {
	if height == 1 && r.blockHash != "" {
		return r.blockHash, nil
	}
	return luckyTestBlockHash(r.hashes, height), nil
}
func (r *luckySettlementBitcoinRPC) GetTxInfo(txID string) (*indexerwire.TxSimpleInfo, error) {
	r.proofReads++
	hash, err := r.GetBlockHash(1)
	if err != nil {
		return nil, err
	}
	return &indexerwire.TxSimpleInfo{TxID: txID, BlockHash: hash, Confirmations: r.confirmations, BlockHeight: 1}, nil
}
func (r *luckySettlementBitcoinRPC) GetRawTx(id string) (string, error) {
	r.rawReads++
	return r.luckyRewardRPC.GetRawTx(id)
}
func (r *luckySettlementBitcoinRPC) GetUtxosWithAddress(address string) (map[string]*btcwire.TxOut, error) {
	r.reads++
	return r.luckyRewardRPC.GetUtxosWithAddress(address)
}
func (r *luckySettlementBitcoinRPC) GetBitcoinOutspend(point string) (*indexerwire.BitcoinOutspend, error) {
	r.spends++
	return &indexerwire.BitcoinOutspend{Outpoint: point, Exists: true, Spent: r.mempoolSpent}, nil
}
func luckyTestBlockHash(m map[int]string, height int) string {
	if hash := m[height]; hash != "" {
		return hash
	}
	return fmt.Sprintf("%064x", height+1)
}

func luckySettlementFixture(t *testing.T) (*Manager, luckyPublicChannel, *luckySettlementBitcoinRPC, *luckySettlementRPC, string) {
	t.Helper()
	params := GetChainParam_SatsNet()
	activation := params.POSV2Height
	params.POSV2Height = 1
	t.Cleanup(func() { params.POSV2Height = activation })
	noSend := NOT_SEND_TX
	NOT_SEND_TX = false
	t.Cleanup(func() { NOT_SEND_TX = noSend })

	wallet, _, err := NewInternalWalletWithPrivKey(bytes.Repeat([]byte{41}, 32), GetChainParam())
	require.NoError(t, err)
	public, err := newLuckyPublicChannel(wallet.GetNodePubKey().SerializeCompressed())
	require.NoError(t, err)
	miner, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{43}, 32))
	address := PublicKeyToP2TRAddress_SatsNet(miner.PubKey())
	payment, err := sindexer.BTCLuckyPaymentScript(address, params)
	require.NoError(t, err)
	cam, err := btctxscript.NewScriptBuilder().AddInt64(1).AddData([]byte("satoshinet")).
		AddData(make([]byte, 8)).AddData(payment).Script()
	require.NoError(t, err)
	btc := btcwire.NewMsgTx(2)
	btc.AddTxIn(btcwire.NewTxIn(&btcwire.OutPoint{Index: ^uint32(0)}, cam, nil))
	btc.AddTxOut(btcwire.NewTxOut(200_003, public.script))
	out := indexer.GenerateTxOutput(btc, 0)
	raw, err := EncodeMsgTx(btc)
	require.NoError(t, err)
	source := &luckySettlementBitcoinRPC{luckyRewardRPC: &luckyRewardRPC{output: out, raw: raw, confirmations: 1},
		height: 1, hashes: make(map[int]string)}
	l2 := &luckySettlementRPC{luckyRewardRPC: &luckyRewardRPC{rawByID: map[string]string{}},
		height: 10, hashes: make(map[int]string)}

	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/btc/lucky/info", r.URL.Path)
		source.infoReads.Add(1)
		if source.infoUnavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(btclucky.APIResponse[*btclucky.InfoResponse]{Data: &btclucky.InfoResponse{
			Service: btclucky.TemplateServiceStatus{Enabled: true, CoinbaseMaturity: 10,
				PublicChannelAddress: public.address, ServiceCorePubKey: hex.EncodeToString(public.core)},
		}}))
	}))
	t.Cleanup(service.Close)
	p := &Manager{
		cfg:             &common.Config{Mode: SERVER_NODE, IndexerL1: &common.Indexer{Scheme: "http", Host: service.Listener.Addr().String()}},
		l1IndexerClient: &IndexerRPCClientMgr{active: source},
		l2IndexerClient: &IndexerRPCClientMgr{active: l2},
		wallet:          wallet,
	}
	return p, public, source, l2, address
}

func TestBTCLuckyCoreSettlementWaitsAndRetriesSameAnchor(t *testing.T) {
	p, public, l1, l2, address := luckySettlementFixture(t)
	point := l1.output.OutPointStr
	now := time.Unix(1000, 0)
	state := new(btcLuckySettlement)
	settle := func() error { return p.settleBTCLuckyRewardsAt(context.Background(), p.wallet, state, now) }
	// The L1 indexer tracks both inherent rare sats and inscribed fees
	// routed into the coinbase. Neither label belongs to the native Anchor.
	require.NoError(t, l1.output.Assets.Add(&indexer.AssetInfo{
		Name:   indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_ORDX, Type: indexer.ASSET_TYPE_EXOTIC, Ticker: "uncommon"},
		Amount: *indexer.NewDefaultDecimal(1), BindingSat: 1,
	}))
	require.NoError(t, l1.output.Assets.Add(&indexer.AssetInfo{
		Name:   indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_ORDX, Type: indexer.ASSET_TYPE_NFT, Ticker: "123"},
		Amount: *indexer.NewDefaultDecimal(1), BindingSat: 1,
	}))
	l1.confirmations, l1.height = 9, 9
	require.NoError(t, settle())
	require.Empty(t, l2.sends)
	require.Equal(t, 1, l1.reads)
	require.Equal(t, 1, l1.proofReads)
	require.Zero(t, l2.ascendReads, "immature coinbase needs no Ascend request")
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle())
	require.Equal(t, 1, l1.reads, "unchanged tips never reopen a completed immature scan")
	require.Equal(t, 1, l1.proofReads)
	rewards, err := p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 1)
	require.Equal(t, "immature", rewards[0].Status)

	beforeDiscover, beforeProof := l1.reads, l1.proofReads
	l1.confirmations, l1.height = 10, 10
	l2.sendErr = fmt.Errorf("temporarily unavailable")
	require.ErrorContains(t, settle(), "temporarily unavailable")
	require.Len(t, l2.sends, 1)
	require.Equal(t, beforeDiscover+1, l1.reads)
	require.Equal(t, beforeProof, l1.proofReads, "a proven BTC extension reuses the raw source proof")
	require.Equal(t, 1, l1.spends)
	l2.sendErr = nil
	require.NoError(t, settle())
	require.Len(t, l2.sends, 1, "transient failures back off on the same tips")
	now = now.Add(btcLuckySettlementRetry)
	l1.mempoolSpent = true
	require.ErrorContains(t, settle(), "BTC lucky funding output is not unspent")
	require.Len(t, l2.sends, 1, "fresh outspend supersedes cached funding on retry")
	l1.mempoolSpent = false
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle())
	require.Len(t, l2.sends, 2)
	require.Equal(t, l2.sends[0], l2.sends[1], "retry must not authorize a second Anchor")
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle())
	require.Len(t, l2.sends, 2, "do not resubmit a mempool Anchor")
	require.Equal(t, beforeDiscover+1, l1.reads, "retries use their existing candidate set")
	require.Equal(t, beforeProof, l1.proofReads)
	require.Equal(t, 3, l1.spends, "only a possible broadcast needs a current outspend")
	require.Equal(t, 1, l2.coreReads, "Core membership is checked once for the SatoshiNet tip")

	tx := l2.mempool
	anchor, signer, err := CheckAnchorTxSig(tx, true)
	require.NoError(t, err)
	require.Equal(t, point, anchor.Utxo)
	require.Equal(t, public.witness, anchor.WitnessScript)
	require.Equal(t, public.core, signer)
	require.Empty(t, anchor.Assets)
	for _, output := range tx.TxOut {
		require.Empty(t, output.Assets)
	}
	require.EqualValues(t, 170_003, tx.TxOut[0].Value)
	require.EqualValues(t, 20_000, tx.TxOut[1].Value)
	require.EqualValues(t, 10_000, tx.TxOut[2].Value)
	require.Len(t, tx.TxOut, 5)
	marker, err := sindexer.BTCLuckyMetadataFromOutputs(tx.TxOut)
	require.NoError(t, err)
	require.NotNil(t, marker)
	require.EqualValues(t, 1, marker.BlockHeight)

	btcHash, err := l1.GetBlockHash(1)
	require.NoError(t, err)
	l2.ascend = &sindexer.AscendData{Height: l2.height + 1, FundingUtxo: point, AnchorTxId: tx.TxID(), Value: l1.output.Value(), Address: public.address, BTCLucky: marker}
	l2.mempool = nil
	l2.height++
	l2.history = []sindexer.BTCLuckyBlock{{FundingUtxo: point, RewardSats: l1.output.Value(), MinerRewardSats: 170_003,
		RewardAddress: address, BTCHeight: 1, BTCBlockHash: btcHash, L2Height: l2.ascend.Height, AnchorTxID: tx.TxID()}}
	require.NoError(t, settle())
	readsAfterConfirmation := l2.ascendReads
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle())
	l2.height++
	require.NoError(t, settle())
	require.Equal(t, readsAfterConfirmation, l2.ascendReads, "a confirmed mapping survives normal SatoshiNet extensions")
	require.Equal(t, beforeProof, l1.proofReads)
	require.Equal(t, int32(2), l1.infoReads.Load(), "one startup config read plus the explicit status query")
	state = new(btcLuckySettlement)
	require.NoError(t, settle())
	require.Len(t, l2.sends, 2, "confirmed Ascend is restart-safe and must not be replayed")
	require.Equal(t, beforeProof+1, l1.proofReads, "restart reconstructs from the current Bitcoin chain and durable Ascend data")
	rewards, err = p.GetBTCLuckyRewardsForAddress(address)
	require.NoError(t, err)
	require.Len(t, rewards, 1)
	require.Equal(t, "settled", rewards[0].Status)
	require.EqualValues(t, 170_003, rewards[0].ReceivedAmount)
}

func TestBTCLuckySettlementReorgInvalidatesOnlyChangedChain(t *testing.T) {
	p, public, l1, l2, _ := luckySettlementFixture(t)
	point := l1.output.OutPointStr
	l1.confirmations, l1.height = 10, 10
	now := time.Unix(1000, 0)
	state := new(btcLuckySettlement)
	settle := func() error { return p.settleBTCLuckyRewardsAt(context.Background(), p.wallet, state, now) }
	hash, _ := l1.GetBlockHash(1)
	blockHash, err := chainhash.NewHashFromStr(hash)
	require.NoError(t, err)
	l2.ascend = &sindexer.AscendData{Height: l2.height, FundingUtxo: point, AnchorTxId: "first", Value: l1.output.Value(), Address: public.address,
		BTCLucky: &sindexer.BTCLuckyMetadata{Version: sindexer.BTCLuckyVersion, BlockHeight: 1, BlockHash: *blockHash}}
	require.NoError(t, settle())
	require.Empty(t, l2.sends)

	l2.hashes[l2.height] = luckyTestBlockHash(nil, 555)
	l2.confirmationErr = fmt.Errorf("orphaned transaction")
	require.ErrorContains(t, settle(), "orphaned transaction", "an indexed record on the old branch must not become complete")
	require.Empty(t, l2.sends)
	l2.confirmationErr = nil
	l2.ascend = nil
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle())
	require.Len(t, l2.sends, 1, "same-height L2 replacement retries an orphaned Anchor")
	require.Equal(t, 1, l1.reads)
	require.Equal(t, 1, l1.proofReads, "L2 replacement does not invalidate unchanged BTC proof")

	// The same outpoint moved to a replacement Bitcoin block. Do not bind
	// a second payment while the old SatoshiNet mapping still exists.
	l1.hashes[l1.height] = luckyTestBlockHash(nil, 556)
	l1.hashes[1] = luckyTestBlockHash(nil, 557)
	l2.ascend = &sindexer.AscendData{Height: l2.height, FundingUtxo: point, AnchorTxId: l2.mempool.TxID(), Value: l1.output.Value(), Address: public.address,
		BTCLucky: &sindexer.BTCLuckyMetadata{Version: sindexer.BTCLuckyVersion, BlockHeight: 1, BlockHash: *blockHash}}
	require.ErrorContains(t, settle(), "existing Anchor does not match")
	require.Equal(t, 2, l1.reads, "same-height Bitcoin replacement requires a new discovery")
	require.Equal(t, 2, l1.proofReads)
	require.Len(t, l2.sends, 1)
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle(), "the one fork-list refresh must not retry a known conflicted outpoint")
	require.Equal(t, 3, l1.reads)
	require.Equal(t, 2, l1.proofReads)

	// Then the Bitcoin side advances on another branch. A higher height is
	// not itself proof that the previously seen source remains canonical.
	l1.hashes[l1.height] = luckyTestBlockHash(nil, 558)
	l1.height++
	l1.spent = true
	require.NoError(t, settle())
	require.Equal(t, 4, l1.reads)
	require.Empty(t, state.outputs)
	require.Len(t, l2.sends, 1)
}

func TestBTCLuckySettlementRetriesIncompleteConfigThenCachesIt(t *testing.T) {
	p, _, l1, l2, _ := luckySettlementFixture(t)
	now := time.Unix(1000, 0)
	state := new(btcLuckySettlement)
	settle := func() error { return p.settleBTCLuckyRewardsAt(context.Background(), p.wallet, state, now) }
	l1.infoUnavailable.Store(true)
	require.Error(t, settle())
	l1.infoUnavailable.Store(false)
	require.NoError(t, settle())
	require.Equal(t, int32(1), l1.infoReads.Load())
	require.Zero(t, l1.reads)
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle())
	require.Equal(t, int32(2), l1.infoReads.Load())
	l2.height++
	l1.height, l1.confirmations = 2, 2
	require.NoError(t, settle())
	require.Equal(t, int32(2), l1.infoReads.Load(), "new tips never re-fetch validated startup config")
}

func TestBTCLuckySettlementRefreshesStaleDiscoveryOnlyAfterFork(t *testing.T) {
	p, _, l1, l2, _ := luckySettlementFixture(t)
	l1.confirmations, l1.height = 10, 10
	l1.spent = true // model a list that omits the valid replacement coinbase
	now := time.Unix(1000, 0)
	state := new(btcLuckySettlement)
	settle := func() error { return p.settleBTCLuckyRewardsAt(context.Background(), p.wallet, state, now) }
	require.NoError(t, settle())
	require.Equal(t, 1, l1.reads)
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle())
	require.Equal(t, 1, l1.reads, "an ordinarily unchanged tip does not repeat discovery")

	l1.hashes[l1.height] = luckyTestBlockHash(nil, 678)
	require.NoError(t, settle())
	require.Equal(t, 2, l1.reads, "same-height fork performs fresh discovery")
	require.Empty(t, l2.sends)
	l1.spent = false // the RPC projection catches up without a further block
	require.NoError(t, settle())
	require.Equal(t, 2, l1.reads, "the bounded fork refresh is not a tight loop")
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle())
	require.Equal(t, 3, l1.reads, "a single delayed refresh sees the caught-up projection")
	require.Equal(t, 1, l1.proofReads)
	require.Len(t, l2.sends, 1)
	now = now.Add(btcLuckySettlementRetry)
	require.NoError(t, settle())
	require.Equal(t, 3, l1.reads, "the fork does not schedule periodic full discovery")
	require.Len(t, l2.sends, 1)
}

func TestBTCLuckySettlementCancelsIOOnMonitorStop(t *testing.T) {
	// A real pending primary HTTP request and a bound SDK indexer transport
	// both inherit the monitor context rather than their ordinary timeouts.
	t.Run("primary info", func(t *testing.T) {
		p, _, _, _, _ := luckySettlementFixture(t)
		started := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
		}))
		t.Cleanup(server.Close)
		p.cfg.IndexerL1.Host = server.Listener.Addr().String()
		err := stopPendingLuckySettlement(t, p, started)
		require.ErrorIs(t, err, context.Canceled)
	})
	t.Run("SatoshiNet", func(t *testing.T) {
		p, _, _, _, _ := luckySettlementFixture(t)
		http := &blockingContextHTTP{started: make(chan struct{})}
		p.l2IndexerClient = &IndexerRPCClientMgr{active: NewIndexerClient("http", "unused", "testnet", http)}
		err := stopPendingLuckySettlement(t, p, http.started)
		require.Error(t, err)
	})
}

func stopPendingLuckySettlement(t *testing.T, p *Manager, started <-chan struct{}) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p.actionMonitorContext, p.actionMonitorCancel = ctx, cancel
	p.actionMonitorStop, p.actionMonitorRunning = make(chan struct{}), true
	finished := make(chan error, 1)
	go func() { finished <- p.SettleBTCLuckyRewards(p.wallet) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("BTC lucky HTTP request did not start")
	}
	p.stopActionMonitor()
	select {
	case err := <-finished:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("BTC lucky operation waited for a transport timeout instead of cancellation")
		return nil
	}
}

func TestBTCLuckySettlementFailoverPinsNextPass(t *testing.T) {
	p, _, l1, _, _ := luckySettlementFixture(t)
	now := time.Unix(1000, 0)
	state := new(btcLuckySettlement)
	settle := func() error { return p.settleBTCLuckyRewardsAt(context.Background(), p.wallet, state, now) }
	newIndexer := func(hash string, tips *atomic.Int32) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			encoder := json.NewEncoder(w)
			switch r.URL.Path {
			case "/testnet/bestheight":
				_ = encoder.Encode(indexerwire.BestHeightResp{Data: map[string]int{"height": 3}})
			case "/testnet/btc/block/bestblockheight":
				tips.Add(1)
				_ = encoder.Encode(indexerwire.BestBlockHeightResp{Data: 3})
			case "/testnet/btc/block/blockhash/3":
				_ = encoder.Encode(indexerwire.BlockHashResp{Data: hash})
			default:
				http.NotFound(w, r)
			}
		}))
	}
	var primaryTips, fallbackTips atomic.Int32
	primary := newIndexer(luckyTestBlockHash(nil, 3), &primaryTips)
	fallback := newIndexer(luckyTestBlockHash(nil, 4), &fallbackTips)
	t.Cleanup(primary.Close)
	t.Cleanup(fallback.Close)
	primaryRPC := NewIndexerClient("http", primary.Listener.Addr().String(), "testnet", &NetClient{Client: primary.Client()})
	fallbackRPC := NewIndexerClient("http", fallback.Listener.Addr().String(), "testnet", &NetClient{Client: fallback.Client()})
	p.l2IndexerClient = &IndexerRPCClientMgr{active: primaryRPC, indexers: []IndexerRPCClient{primaryRPC, fallbackRPC}}
	require.NoError(t, settle())
	require.Equal(t, int32(1), primaryTips.Load())
	require.Equal(t, int32(0), fallbackTips.Load())
	primary.Close() // a real transport failure *after* successful initialization
	now = now.Add(time.Second)
	require.Error(t, settle())
	require.Same(t, fallbackRPC, p.l2IndexerClient.getActiveIndexer())
	require.Equal(t, int32(0), fallbackTips.Load(), "failover only pings, and does not mix sources during the failed pass")
	now = now.Add(time.Second)
	require.NoError(t, settle())
	require.Equal(t, int32(1), fallbackTips.Load(), "the next pass verifies the replacement provider's actual chain")
	require.Equal(t, 1, l1.reads, "unchanged BTC branch requires no discovery after L2 failover")
	require.Equal(t, 1, l1.proofReads)
	require.Equal(t, int32(1), l1.infoReads.Load(), "no fallback provider may replace the template binding")
}

func TestBTCLuckyPublicCollateralWaitsForMatchingSettlement(t *testing.T) {
	p, public, l1, l2, _ := luckySettlementFixture(t)
	point := l1.output.OutPointStr
	excluded := map[string]bool{}
	require.NoError(t, p.excludeBTCLuckyL1Outputs(public.address, excluded))
	require.True(t, excluded[point])
	spend := btcwire.NewMsgTx(2)
	spend.AddTxIn(btcwire.NewTxIn(l1.output.OutPoint(), nil, nil))
	require.ErrorContains(t, p.RejectPendingBTCLuckyL1Inputs(spend, nil, public.witness), "unsettled BTC lucky")
	sourceHash, err := l1.GetBlockHash(1)
	require.NoError(t, err)
	blockHash, err := chainhash.NewHashFromStr(sourceHash)
	require.NoError(t, err)
	l2.ascend = &sindexer.AscendData{FundingUtxo: point, AnchorTxId: "settled", Value: l1.output.Value(), Address: public.address,
		BTCLucky: &sindexer.BTCLuckyMetadata{Version: sindexer.BTCLuckyVersion, BlockHeight: 1, BlockHash: *blockHash}}
	require.NoError(t, p.RejectPendingBTCLuckyL1Inputs(spend, nil, public.witness))
	l1.blockHash = luckyTestBlockHash(nil, 777)
	require.ErrorContains(t, p.RejectPendingBTCLuckyL1Inputs(spend, nil, public.witness), "unsettled BTC lucky")
}

func TestBTCLuckyHistoryUsesReceivingAddressQuery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert := require.New(t)
		assert.Equal("/satsnet/testnet/v3/btc/lucky/blocks", r.URL.Path)
		assert.Equal("tb1example", r.URL.Query().Get("address"))
		assert.Equal("20", r.URL.Query().Get("start"))
		assert.Equal("10", r.URL.Query().Get("limit"))
		assert.NoError(json.NewEncoder(w).Encode(btclucky.APIResponse[*sindexer.BTCLuckyBlocks]{
			Data: &sindexer.BTCLuckyBlocks{Items: []sindexer.BTCLuckyBlock{{
				RewardAddress: "tb1example", RewardSats: 100, MinerRewardSats: 85,
			}}},
		}))
	}))
	t.Cleanup(server.Close)
	client := NewIndexerClient("http", server.Listener.Addr().String(), "satsnet/testnet", &NetClient{Client: server.Client()})
	history, err := client.getBTCLuckyBlocks("tb1example", 20, 10)
	require.NoError(t, err)
	require.Len(t, history.Items, 1)
	require.EqualValues(t, 85, history.Items[0].MinerRewardSats)
}
