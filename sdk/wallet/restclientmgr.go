package wallet

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	sindexerwire "github.com/sat20-labs/satoshinet/indexer/rpcserver/wire"
	swire "github.com/sat20-labs/satoshinet/wire"
)

type contextIndexerRPCClient interface {
	GetRawTxContext(context.Context, string) (string, error)
	BroadCastTxsContext(context.Context, []*wire.MsgTx) error
}

func getRawTxWithContext(ctx context.Context, client IndexerRPCClient, tx string) (string, error) {
	if contextClient, ok := client.(contextIndexerRPCClient); ok {
		return contextClient.GetRawTxContext(ctx, tx)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return client.GetRawTx(tx)
}

func broadcastTxsWithContext(ctx context.Context, client IndexerRPCClient, txs []*wire.MsgTx) error {
	if contextClient, ok := client.(contextIndexerRPCClient); ok {
		return contextClient.BroadCastTxsContext(ctx, txs)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return client.BroadCastTxs(txs)
}

type IndexerRPCClientMgr struct {
	indexers    []IndexerRPCClient // 默认第一个是master，第二个是slave
	active      IndexerRPCClient
	ticker      *time.Ticker
	stop        chan struct{}
	localAssets *Manager // Bitcoin wallet-local asset index; nil for SatoshiNet

	mutex sync.RWMutex
}

func NewIndexerRPCClientMgr() *IndexerRPCClientMgr {
	return &IndexerRPCClientMgr{}
}

func (p *IndexerRPCClientMgr) Start() {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.ticker != nil {
		return
	}
	duration := 60
	if ENABLE_TESTING {
		duration = 3
	}
	p.ticker = time.NewTicker(time.Duration(duration) * time.Second)
	p.stop = make(chan struct{})
	go p.pingThread()
}

func (p *IndexerRPCClientMgr) Stop() {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.ticker == nil && p.stop == nil {
		return
	}
	if p.ticker != nil {
		p.ticker.Stop()
		p.ticker = nil
	}
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
}

func (p *IndexerRPCClientMgr) Set(rpc IndexerRPCClient) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.indexers = append(p.indexers, rpc)
}

func (p *IndexerRPCClientMgr) SetMaster(rpc IndexerRPCClient) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if len(p.indexers) == 0 {
		p.indexers = append(p.indexers, rpc)
	} else {
		p.indexers[0] = rpc
	}
}

func (p *IndexerRPCClientMgr) ping() {
	active := p.getActiveIndexer()
	if active != nil {
		if err := active.Ping(); err == nil {
			return
		} else {
			Log.Infof("indexer %s become inactive", active.Host())
		}
	}

	p.selector()
}

func (p *IndexerRPCClientMgr) selector() IndexerRPCClient {
	return p.selectIndexer(func(client IndexerRPCClient) error { return client.Ping() })
}

func (p *IndexerRPCClientMgr) selectIndexer(ping func(IndexerRPCClient) error) IndexerRPCClient {
	p.mutex.RLock()
	indexers := utils.CloneSlice(p.indexers)
	p.mutex.RUnlock()

	for _, client := range indexers {
		if ping(client) == nil {
			p.mutex.Lock()
			p.active = client
			p.mutex.Unlock()
			Log.Infof("switch to indexer %s", client.Host())
			return client
		}
	}
	return nil
}

func (p *IndexerRPCClientMgr) pingThread() {
	Log.Infof("pingThread start")

	p.ping()
	p.mutex.RLock()
	ticker := p.ticker
	stop := p.stop
	p.mutex.RUnlock()
	if ticker == nil || stop == nil {
		Log.Infof("pingThread exit.")
		return
	}
	select {
	case <-ticker.C:
		p.ping()
	case <-stop:
	}

	Log.Infof("pingThread exit.")
}

// The template provider owns the coinbase service identity even during failover.
func (p *IndexerRPCClientMgr) primaryIndexer() IndexerRPCClient {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.indexers[0]
}

func (p *IndexerRPCClientMgr) getActiveIndexer() IndexerRPCClient {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.active != nil {
		return p.active
	}
	return p.indexers[0]
}

func shouldSwitchIndexer(err error) bool {
	if err == nil {
		return false
	}
	e := err.Error()
	return strings.Contains(e, "connection refused") ||
		strings.Contains(e, "panic")
}

func (p *IndexerRPCClientMgr) GetSlaveIndexer() IndexerRPCClient {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if len(p.indexers) < 2 {
		return nil
	}
	return p.indexers[1]
}

// indexer interface

func (p *IndexerRPCClientMgr) Host() string {
	active := p.getActiveIndexer()
	if active == nil {
		return ""
	}
	return active.Host()
}

func (p *IndexerRPCClientMgr) Ping() error {
	err := p.getActiveIndexer().Ping()
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			err = indexer.Ping()
		}
	}
	return err
}

// Channel inventory checks use the public Bitcoin batch and their own custody evidence.
func (p *IndexerRPCClientMgr) getIndexedTxOutputs(points []string) (map[string]*TxOutput, error) {
	if len(points) == 0 {
		return make(map[string]*TxOutput), nil
	}
	read := func(client IndexerRPCClient) (map[string]*TxOutput, error) {
		if batch, ok := client.(interface {
			getTxOutputs([]string) (map[string]*TxOutput, error)
		}); ok {
			return batch.getTxOutputs(points)
		}
		outputs := make(map[string]*TxOutput, len(points))
		for _, point := range points {
			output, err := client.GetTxOutput(point)
			if err != nil {
				return nil, err
			}
			if output == nil {
				return nil, fmt.Errorf("missing expansion output %s", point)
			}
			outputs[point] = output
		}
		return outputs, nil
	}

	result, err := read(p.getActiveIndexer())
	if shouldSwitchIndexer(err) {
		if client := p.selector(); client != nil {
			return read(client)
		}
	}
	return result, err
}

func (p *IndexerRPCClientMgr) GetTxOutput(utxo string) (*TxOutput, error) {
	if p.localAssets != nil {
		return p.localAssets.getL1TxOutput(utxo)
	}
	return p.getIndexedTxOutput(utxo)
}

func (p *IndexerRPCClientMgr) getIndexedTxOutput(utxo string) (*TxOutput, error) {
	result, err := p.getActiveIndexer().GetTxOutput(utxo)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetTxOutput(utxo)
		}
	}
	return result, err
}

func (p *IndexerRPCClientMgr) GetAscendData(utxo string) (*sindexer.AscendData, error) {
	result, err := p.getActiveIndexer().GetAscendData(utxo)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetAscendData(utxo)
		}
	}
	return result, err
}

func (p *IndexerRPCClientMgr) GetChannelLedger(channel string) ([]*sindexer.ChannelLedgerEntry, error) {
	result, err := p.getActiveIndexer().GetChannelLedger(channel)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetChannelLedger(channel)
		}
	}
	return result, err
}

func (p *IndexerRPCClientMgr) GetChannelStateEvents(channel string) ([]*sindexer.ChannelStateEvent, error) {
	result, err := p.getActiveIndexer().GetChannelStateEvents(channel)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetChannelStateEvents(channel)
		}
	}
	return result, err
}

func (p *IndexerRPCClientMgr) RecordChannelStateEvent(event *sindexer.ChannelStateEvent, pubkey, sig []byte) error {
	err := p.getActiveIndexer().RecordChannelStateEvent(event, pubkey, sig)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			err = indexer.RecordChannelStateEvent(event, pubkey, sig)
		}
	}
	return err
}

func (p *IndexerRPCClientMgr) IsCoreNode(pubkey []byte) (bool, error) {
	result, err := p.getActiveIndexer().IsCoreNode(pubkey)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.IsCoreNode(pubkey)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetCoreNodeInfo(pubkey []byte) (*sindexer.CoreNodeInfo, error) {
	result, err := p.getActiveIndexer().GetCoreNodeInfo(pubkey)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetCoreNodeInfo(pubkey)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) IsMinerNode(pubkey []byte) (bool, error) {
	result, err := p.getActiveIndexer().IsMinerNode(pubkey)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.IsMinerNode(pubkey)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetMinerInfo(pubkey []byte) (*sindexerwire.MinerInfo, error) {
	result, err := p.getActiveIndexer().GetMinerInfo(pubkey)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetMinerInfo(pubkey)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetUtxoId(utxo string) (uint64, error) {
	result, err := p.getActiveIndexer().GetUtxoId(utxo)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetUtxoId(utxo)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetRawTx(tx string) (string, error) {
	return p.GetRawTxContext(context.Background(), tx)
}

func (p *IndexerRPCClientMgr) GetRawTxContext(ctx context.Context, tx string) (string, error) {
	result, err := getRawTxWithContext(ctx, p.getActiveIndexer(), tx)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = getRawTxWithContext(ctx, indexer, tx)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetTxInfo(tx string) (*indexerwire.TxSimpleInfo, error) {
	result, err := p.getActiveIndexer().GetTxInfo(tx)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetTxInfo(tx)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetTxHeight(tx string) (int, error) {
	result, err := p.getActiveIndexer().GetTxHeight(tx)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetTxHeight(tx)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) IsTxConfirmed(tx string) bool {
	return p.getActiveIndexer().IsTxConfirmed(tx)
}
func (p *IndexerRPCClientMgr) GetSyncHeight() int {
	return p.getActiveIndexer().GetSyncHeight()
}
func (p *IndexerRPCClientMgr) GetBestHeight() int64 {
	return p.getActiveIndexer().GetBestHeight()
}
func (p *IndexerRPCClientMgr) GetBlockHash(height int) (string, error) {
	result, err := p.getActiveIndexer().GetBlockHash(height)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetBlockHash(height)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetBlock(blockHash string) (string, error) {
	result, err := p.getActiveIndexer().GetBlock(blockHash)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetBlock(blockHash)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetAssetSummaryWithAddress(address string) *indexerwire.AssetSummary {
	summary, err := p.getAssetSummary(address)
	if err != nil {
		Log.Warnf("L1 asset summary for %s: %v", address, err)
	}
	return summary
}
func (p *IndexerRPCClientMgr) getAssetSummary(address string) (*indexerwire.AssetSummary, error) {
	if p.localAssets != nil {
		summary, _, err := p.localAssets.readOnlineL1AssetSummary(address, true)
		return summary, err
	}
	return p.getActiveIndexer().GetAssetSummaryWithAddress(address), nil
}
func (p *IndexerRPCClientMgr) GetIndexerPubKey() ([]byte, error) {
	result, err := p.getActiveIndexer().GetIndexerPubKey()
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetIndexerPubKey()
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetUtxoListWithTicker(address string, ticker *swire.AssetName) []*indexerwire.TxOutputInfo {
	if p.localAssets != nil && walletL1AssetProtocol(ticker) != nil {
		rows, err := p.localAssets.indexedTickerOutputs(address, ticker)
		if err != nil {
			Log.Warnf("local asset outputs for %s: %v", address, err)
			return nil
		}
		return rows
	}
	rows := p.getActiveIndexer().GetUtxoListWithTicker(address, ticker)
	if p.localAssets != nil && ticker != nil && indexer.IsPlainAsset(ticker) {
		view, _, err := p.localAssets.l1AddressQuery(address)
		if err != nil {
			Log.Warnf("plain Bitcoin outputs for %s: %v", address, err)
			return nil
		}
		plain, err := p.localAssets.classifyL1PlainRows(rows, view)
		if err != nil {
			Log.Warnf("plain Bitcoin outputs for %s: %v", address, err)
			return nil
		}
		return plain
	}
	return p.mergeAssetRows(rows)
}
func (p *IndexerRPCClientMgr) GetAllUtxosWithAddress(address string) []*indexerwire.TxOutputInfo {
	return p.mergeAssetRows(p.getActiveIndexer().GetAllUtxosWithAddress(address))
}
func (p *IndexerRPCClientMgr) GetUtxoListWithBRC20Ticker(address string, ticker *swire.AssetName, invalid bool) []*indexerwire.TxOutputInfo {
	return p.mergeAssetRows(p.getActiveIndexer().GetUtxoListWithBRC20Ticker(address, ticker, invalid))
}
func (p *IndexerRPCClientMgr) GetUtxosWithAddress(address string) (map[string]*wire.TxOut, error) {
	result, err := p.getActiveIndexer().GetUtxosWithAddress(address)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetUtxosWithAddress(address)
		}
	}
	return result, err
}

func (p *IndexerRPCClientMgr) getCoinbaseCandidates(address string) ([]string, error) {
	points, err := coinbaseCandidates(p.getActiveIndexer(), address)
	if shouldSwitchIndexer(err) {
		if client := p.selector(); client != nil {
			return coinbaseCandidates(client, address)
		}
	}
	return points, err
}

func coinbaseCandidates(client IndexerRPCClient, address string) ([]string, error) {
	if rest, ok := client.(*IndexerClient); ok {
		plain, other, err := rest.getAllUtxosWithAddress(address)
		if err != nil {
			return nil, err
		}
		var points []string
		for _, outputs := range [][]*indexerwire.PlainUtxo{plain, other} {
			for _, output := range outputs {
				// A confirmed coinbase is always the first transaction in its block.
				if output.Height <= 0 || output.Index <= 0 {
					points = append(points, output.Txid+":"+strconv.Itoa(output.Vout))
				}
			}
		}
		return points, nil
	}

	// Indexer adapters that expose no block position require raw transaction checks.
	outputs, err := client.GetUtxosWithAddress(address)
	if err != nil {
		return nil, err
	}
	points := make([]string, 0, len(outputs))
	for point := range outputs {
		points = append(points, point)
	}
	return points, nil
}

func (p *IndexerRPCClientMgr) GetUnusableUtxosWithAddress(address string) ([]*TxOutput, error) {
	rows, err := p.getActiveIndexer().GetUnusableUtxosWithAddress(address)
	if err != nil || p.localAssets == nil {
		return rows, err
	}
	result := make([]*TxOutput, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			return nil, fmt.Errorf("missing unusable output for %s", address)
		}
		held, err := p.localAssets.utxoLockerL1.mayHaveRGB11Carrier(row.OutPointStr)
		if err != nil {
			return nil, err
		}
		if !held {
			result = append(result, row)
		}
	}
	return result, nil
}
func (p *IndexerRPCClientMgr) GetFeeRate() int64 {
	return p.getActiveIndexer().GetFeeRate()
}
func (p *IndexerRPCClientMgr) GetExistingUtxos(utxos []string) ([]string, error) {
	result, err := p.getActiveIndexer().GetExistingUtxos(utxos)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetExistingUtxos(utxos)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) TestRawTx_Bitcoin(signedTxs []string) error {
	err := p.getActiveIndexer().TestRawTx_Bitcoin(signedTxs)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			err = indexer.TestRawTx_Bitcoin(signedTxs)
		}
	}
	return err
}
func (p *IndexerRPCClientMgr) TestRawTx_SatsNet(signedTxs []string) error {
	err := p.getActiveIndexer().TestRawTx_SatsNet(signedTxs)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			err = indexer.TestRawTx_SatsNet(signedTxs)
		}
	}
	return err
}
func (p *IndexerRPCClientMgr) BroadCastTx(tx *wire.MsgTx) (string, error) {
	result, err := p.getActiveIndexer().BroadCastTx(tx)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.BroadCastTx(tx)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) BroadCastTxs(tx []*wire.MsgTx) error {
	return p.BroadCastTxsContext(context.Background(), tx)
}

func (p *IndexerRPCClientMgr) BroadCastTxsContext(ctx context.Context, tx []*wire.MsgTx) error {
	err := broadcastTxsWithContext(ctx, p.getActiveIndexer(), tx)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			err = broadcastTxsWithContext(ctx, indexer, tx)
		}
	}
	return err
}
func (p *IndexerRPCClientMgr) BroadCastTx_SatsNet(tx *swire.MsgTx) (string, error) {
	result, err := p.getActiveIndexer().BroadCastTx_SatsNet(tx)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.BroadCastTx_SatsNet(tx)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) BroadCastTxs_SatsNet(tx []*swire.MsgTx) error {
	err := p.getActiveIndexer().BroadCastTxs_SatsNet(tx)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			err = indexer.BroadCastTxs_SatsNet(tx)
		}
	}
	return err
}
func (p *IndexerRPCClientMgr) GetTickInfo(assetName *swire.AssetName) *indexer.TickerInfo {
	if p.localAssets != nil && walletL1AssetProtocol(assetName) != nil {
		info, err := p.localAssets.localRGB11TickerInfo(assetName)
		if err != nil {
			return nil
		}
		return info
	}
	return p.getActiveIndexer().GetTickInfo(assetName)
}
func (p *IndexerRPCClientMgr) AllowDeployTick(assetName *swire.AssetName) error {
	err := p.getActiveIndexer().AllowDeployTick(assetName)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			err = indexer.AllowDeployTick(assetName)
		}
	}
	return err
}
func (p *IndexerRPCClientMgr) GetUtxoSpentTx(utxo string) (string, error) {
	result, err := p.getActiveIndexer().GetUtxoSpentTx(utxo)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetUtxoSpentTx(utxo)
		}
	}
	return result, err
}

func (p *IndexerRPCClientMgr) GetBitcoinUTXOStatus(outpoint string) (*indexerwire.BitcoinUTXOStatus, error) {
	return withRGB11EvidenceFailover(p, func(client rgb11BitcoinEvidenceRPC) (*indexerwire.BitcoinUTXOStatus, error) {
		return client.GetBitcoinUTXOStatus(outpoint)
	})
}

func (p *IndexerRPCClientMgr) GetBitcoinRawTx(txid string) (*indexerwire.BitcoinRawTx, error) {
	return withRGB11EvidenceFailover(p, func(client rgb11BitcoinEvidenceRPC) (*indexerwire.BitcoinRawTx, error) {
		return client.GetBitcoinRawTx(txid)
	})
}

func (p *IndexerRPCClientMgr) GetBitcoinTxStatus(txid string) (*indexerwire.BitcoinTxStatus, error) {
	return withRGB11EvidenceFailover(p, func(client rgb11BitcoinEvidenceRPC) (*indexerwire.BitcoinTxStatus, error) {
		return client.GetBitcoinTxStatus(txid)
	})
}

func (p *IndexerRPCClientMgr) GetBitcoinOutspend(outpoint string) (*indexerwire.BitcoinOutspend, error) {
	return withRGB11EvidenceFailover(p, func(client rgb11BitcoinEvidenceRPC) (*indexerwire.BitcoinOutspend, error) {
		return client.GetBitcoinOutspend(outpoint)
	})
}

func (p *IndexerRPCClientMgr) GetBitcoinTip() (*indexerwire.BitcoinTip, error) {
	return withRGB11EvidenceFailover(p, func(client rgb11BitcoinEvidenceRPC) (*indexerwire.BitcoinTip, error) {
		return client.GetBitcoinTip()
	})
}

func (p *IndexerRPCClientMgr) BroadcastBitcoinTx(rawTx []byte) (string, error) {
	return withRGB11EvidenceFailover(p, func(client rgb11BitcoinEvidenceRPC) (string, error) {
		return client.BroadcastBitcoinTx(rawTx)
	})
}

func withRGB11EvidenceFailover[T any](manager *IndexerRPCClientMgr,
	call func(rgb11BitcoinEvidenceRPC) (T, error)) (T, error) {
	var zero T
	active := manager.getActiveIndexer()
	client, ok := active.(rgb11BitcoinEvidenceRPC)
	if !ok {
		return zero, fmt.Errorf("active Indexer does not support Bitcoin evidence v3")
	}
	result, err := call(client)
	if !shouldSwitchIndexer(err) {
		return result, err
	}
	selected := manager.selector()
	client, ok = selected.(rgb11BitcoinEvidenceRPC)
	if !ok {
		return zero, fmt.Errorf("selected Indexer does not support Bitcoin evidence v3")
	}
	return call(client)
}
func (p *IndexerRPCClientMgr) GetServiceIncoming(addr string) (int, int64, error) {
	r1, r2, err := p.getActiveIndexer().GetServiceIncoming(addr)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			r1, r2, err = indexer.GetServiceIncoming(addr)
		}
	}
	return r1, r2, err
}

// for dkvs
func (p *IndexerRPCClientMgr) GetNonce(pubKey []byte) ([]byte, error) {
	result, err := p.getActiveIndexer().GetNonce(pubKey)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetNonce(pubKey)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) PutKVs(req *indexerwire.PutKValueReq) error {
	err := p.getActiveIndexer().PutKVs(req)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			err = indexer.PutKVs(req)
		}
	}
	return err
}
func (p *IndexerRPCClientMgr) GetKV(pubkey []byte, key string) (*indexerwire.KeyValue, error) {
	result, err := p.getActiveIndexer().GetKV(pubkey, key)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetKV(pubkey, key)
		}
	}
	return result, err
}

// for names
func (p *IndexerRPCClientMgr) GetNameInfo(in string) (*indexerwire.OrdinalsName, error) {
	result, err := p.getActiveIndexer().GetNameInfo(in)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetNameInfo(in)
		}
	}
	return result, err
}
func (p *IndexerRPCClientMgr) GetNamesWithKey(in1 string, in2 string) ([]*indexerwire.OrdinalsName, error) {
	result, err := p.getActiveIndexer().GetNamesWithKey(in1, in2)
	if shouldSwitchIndexer(err) {
		indexer := p.selector()
		if indexer != nil {
			result, err = indexer.GetNamesWithKey(in1, in2)
		}
	}
	return result, err
}
