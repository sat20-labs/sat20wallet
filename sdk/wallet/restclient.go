package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"

	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	sindexerwire "github.com/sat20-labs/satoshinet/indexer/rpcserver/wire"
)

type RESTClient struct {
	Scheme string
	Host   string
	Proxy  string
	Http   HttpClient
}

func NewRESTClient(scheme, host, proxy string, http HttpClient) *RESTClient {
	net := "mainnet"
	if IsTestNet() {
		net = "testnet"
	}
	if proxy == "" {
		proxy = net
	}

	if scheme == "" {
		scheme = "https"
	}

	return &RESTClient{
		Scheme: scheme,
		Host:   host,
		Proxy:  proxy,
		Http:   http,
	}
}

func (p *RESTClient) GetUrl(path string) *URL {
	return &URL{
		Scheme: p.Scheme,
		Host:   p.Host,
		Path:   p.Proxy + path,
	}
}

type IndexerRPCClient interface {
	Host() string
	Ping() error

	// The wallet's L1 index may return a partial output together with ErrL1OutputLocalOnly.
	GetTxOutput(utxo string) (*TxOutput, error)
	GetAscendData(utxo string) (*sindexer.AscendData, error) // TODO 因为Decimal json序列化的修改，索引器暂时将资产列表清空，因为前端还没用到
	GetChannelLedger(channel string) ([]*sindexer.ChannelLedgerEntry, error)
	GetChannelStateEvents(channel string) ([]*sindexer.ChannelStateEvent, error)
	RecordChannelStateEvent(event *sindexer.ChannelStateEvent, pubkey, sig []byte) error
	IsCoreNode(pubkey []byte) (bool, error)
	GetCoreNodeInfo(pubkey []byte) (*sindexer.CoreNodeInfo, error)
	IsMinerNode(pubkey []byte) (bool, error)
	GetMinerInfo(pubkey []byte) (*sindexerwire.MinerInfo, error) // core node 也是miner
	GetUtxoId(utxo string) (uint64, error)
	GetRawTx(tx string) (string, error)
	GetTxInfo(tx string) (*indexerwire.TxSimpleInfo, error)
	GetTxHeight(tx string) (int, error)
	IsTxConfirmed(tx string) bool
	GetSyncHeight() int
	GetBestHeight() int64
	GetBlockHash(height int) (string, error)
	GetBlock(blockHash string) (string, error)
	GetAssetSummaryWithAddress(address string) *indexerwire.AssetSummary
	GetIndexerPubKey() ([]byte, error)
	GetAllUtxosWithAddress(address string) []*indexerwire.TxOutputInfo
	GetUtxoListWithTicker(address string, ticker *swire.AssetName) []*indexerwire.TxOutputInfo
	GetUtxoListWithBRC20Ticker(address string, ticker *swire.AssetName, invalid bool) []*indexerwire.TxOutputInfo
	GetUtxosWithAddress(address string) (map[string]*wire.TxOut, error)
	GetUnusableUtxosWithAddress(address string) ([]*TxOutput, error)
	GetFeeRate() int64
	GetExistingUtxos(utxos []string) ([]string, error)
	TestRawTx_Bitcoin(signedTxs []string) error
	TestRawTx_SatsNet(signedTxs []string) error
	BroadCastTx(tx *wire.MsgTx) (string, error)
	BroadCastTxs(tx []*wire.MsgTx) error
	BroadCastTx_SatsNet(tx *swire.MsgTx) (string, error)
	BroadCastTxs_SatsNet(tx []*swire.MsgTx) error
	GetTickInfo(assetName *swire.AssetName) *indexer.TickerInfo
	AllowDeployTick(assetName *swire.AssetName) error
	GetUtxoSpentTx(utxo string) (string, error) // TODO L1索引器需要支持这个api
	GetServiceIncoming(addr string) (int, int64, error)

	// for dkvs
	GetNonce(pubKey []byte) ([]byte, error)
	PutKVs(req *indexerwire.PutKValueReq) error
	GetKV(pubkey []byte, key string) (*indexerwire.KeyValue, error)

	// for names
	GetNameInfo(string) (*indexerwire.OrdinalsName, error)
	GetNamesWithKey(string, string) ([]*indexerwire.OrdinalsName, error)
}

type IndexerClient struct {
	*RESTClient
}

type transactionNetwork uint8

const (
	transactionNetworkBitcoin transactionNetwork = iota + 1
	transactionNetworkSatsNet
)

func NewIndexerClient(scheme, host, proxy string, http HttpClient) *IndexerClient {
	client := NewRESTClient(scheme, host, proxy, http)
	return &IndexerClient{client}
}

func (p *IndexerClient) Host() string {
	return p.RESTClient.Host
}

func (p *IndexerClient) Ping() error {
	url := p.GetUrl("/bestheight")
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return err
	}

	// Unmarshal the response.
	var result indexerwire.BestHeightResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return fmt.Errorf("response message %s", result.Msg)
	}

	return nil
}

func (p *IndexerClient) GetTxOutput(utxo string) (*TxOutput, error) {
	url := p.GetUrl("/v3/utxo/info/" + utxo)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	//

	// Unmarshal the response.
	var result indexerwire.TxOutputRespV3
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	if result.Data == nil {
		return nil, fmt.Errorf("can't find utxo %s", utxo)
	}

	return result.Data.ToTxOutput(), nil
}

// getTxOutputs reads the L1 indexer's batched equivalent of GetTxOutput.
func (p *IndexerClient) getTxOutputs(points []string) (map[string]*TxOutput, error) {
	const batchSize = 100
	outputs := make(map[string]*TxOutput, len(points))
	for start := 0; start < len(points); start += batchSize {
		batch := points[start:min(start+batchSize, len(points))]
		body, err := json.Marshal(&indexerwire.UtxosReq{Utxos: batch})
		if err != nil {
			return nil, err
		}
		raw, err := p.Http.SendPostRequest(p.GetUrl("/v3/utxos/info"), body)
		if err != nil {
			return nil, err
		}
		var result indexerwire.TxOutputListRespV3
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		if result.Code != 0 {
			return nil, fmt.Errorf("%s", result.Msg)
		}
		requested := make(map[string]bool, len(batch))
		for _, point := range batch {
			requested[point] = true
		}
		for _, item := range result.Data {
			if item == nil || !requested[item.OutPoint] || outputs[item.OutPoint] != nil {
				return nil, fmt.Errorf("invalid expansion output in Bitcoin indexer response")
			}
			outputs[item.OutPoint] = item.ToTxOutput()
		}
		for _, point := range batch {
			if outputs[point] == nil {
				return nil, fmt.Errorf("missing expansion output %s", point)
			}
		}
	}
	return outputs, nil
}

// GetAscendData identifies an explicitly absent mapping with ErrKeyNotFound.
// Transport, decoding and server-side lookup failures remain distinct errors.
func (p *IndexerClient) GetAscendData(utxo string) (*sindexer.AscendData, error) {
	url := p.GetUrl("/v3/ascend/" + utxo)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	// Unmarshal the response.
	var result sindexerwire.AscendResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code == sindexerwire.AscendNotFoundCode {
		return nil, fmt.Errorf("ascend mapping %s: %w", utxo, indexer.ErrKeyNotFound)
	}
	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	if result.Data == nil {
		return nil, fmt.Errorf("invalid ascend response for %s: missing data", utxo)
	}
	return result.Data, nil
}

func (p *IndexerClient) GetChannelLedger(channel string) ([]*sindexer.ChannelLedgerEntry, error) {
	url := p.GetUrl("/v3/channel/ledger/" + channel)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result sindexerwire.ChannelLedgerResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

func (p *IndexerClient) GetChannelStateEvents(channel string) ([]*sindexer.ChannelStateEvent, error) {
	url := p.GetUrl("/v3/channel/state/" + channel)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result sindexerwire.ChannelStateEventResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

func (p *IndexerClient) RecordChannelStateEvent(event *sindexer.ChannelStateEvent, pubkey, sig []byte) error {
	url := p.GetUrl("/v3/channel/state")
	req := &sindexerwire.ChannelStateEventReq{
		ConfirmUnsafeTestOnly: true,
		Data:                  event,
		PubKey:                pubkey,
		Sig:                   sig,
	}
	reqJson, err := json.Marshal(req)
	if err != nil {
		return err
	}
	rsp, err := p.Http.SendPostRequest(url, reqJson)
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		return err
	}

	var result sindexerwire.ChannelStateEventResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return err
	}
	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return fmt.Errorf("%s", result.Msg)
	}
	return nil
}

func (p *IndexerClient) IsCoreNode(pubkey []byte) (bool, error) {
	url := p.GetUrl("/v3/corenode/check/" + hex.EncodeToString(pubkey))
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return false, err
	}

	// Unmarshal the response.
	var result sindexerwire.CheckCoreNodeResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return false, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return false, fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

func (p *IndexerClient) GetCoreNodeInfo(pubkey []byte) (*sindexer.CoreNodeInfo, error) {
	url := p.GetUrl("/v3/corenode/info/" + hex.EncodeToString(pubkey))
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result sindexerwire.GetCoreNodeInfoResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

func (p *IndexerClient) IsMinerNode(pubkey []byte) (bool, error) {
	url := p.GetUrl("/v3/miner/check/" + hex.EncodeToString(pubkey))
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return false, err
	}

	var result sindexerwire.CheckCoreNodeResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return false, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return false, fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

var errMinerInfoNotFound = errors.New("not found")

func (p *IndexerClient) GetMinerInfo(pubkey []byte) (*sindexerwire.MinerInfo, error) {
	url := p.GetUrl("/v3/miner/info/" + hex.EncodeToString(pubkey))
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result sindexerwire.GetMinerInfoResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		if result.Code == -1 && result.Msg == "not found" {
			return nil, errMinerInfoNotFound
		}
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

// 只有未花费的能拿到id
func (p *IndexerClient) GetUtxoId(utxo string) (uint64, error) {
	if _, err := wire.NewOutPointFromString(utxo); err != nil {
		return INVALID_ID, fmt.Errorf("invalid outpoint: %w", err)
	}
	url := p.GetUrl("/v3/utxo/info/" + utxo)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return INVALID_ID, err
	}

	// Unmarshal the response.
	var result indexerwire.TxOutputRespV3
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal utxo response failed. %v", err)
		return INVALID_ID, err
	}

	if result.Code != 0 {
		//Log.Errorf("%v response message %s", url, result.Msg)
		return INVALID_ID, fmt.Errorf("%s", result.Msg)
	}

	if result.Data == nil || result.Data.UtxoId == INVALID_ID {
		return INVALID_ID, fmt.Errorf("can't find utxo %s", utxo)
	}

	return result.Data.UtxoId, nil
}

// btcutil.Tx
func (p *IndexerClient) GetRawTx(tx string) (string, error) {
	return p.GetRawTxContext(context.Background(), tx)
}

func (p *IndexerClient) GetRawTxContext(ctx context.Context, tx string) (string, error) {
	if len(tx) != 64 {
		return "", fmt.Errorf("invalid transaction id")
	}
	if decoded, err := hex.DecodeString(tx); err != nil || len(decoded) != 32 {
		return "", fmt.Errorf("invalid transaction id")
	}
	url := p.GetUrl("/btc/rawtx/" + tx)
	var rsp []byte
	var err error
	if client, ok := p.Http.(ContextHttpClient); ok {
		rsp, err = client.SendGetRequestContext(ctx, url)
	} else {
		rsp, err = p.Http.SendGetRequest(url)
	}
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result indexerwire.TxResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal raw transaction response failed. %v", err)
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	raw, ok := result.Data.(string)
	if !ok || strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("raw transaction response has invalid data")
	}
	return raw, nil
}

// btcutil.Tx
func (p *IndexerClient) GetTxInfo(tx string) (*indexerwire.TxSimpleInfo, error) {
	url := p.GetUrl("/btc/tx/simpleinfo/" + tx)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	// Unmarshal the response.
	var result indexerwire.TxSimpleInfoResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

func (p *IndexerClient) GetTxHeight(tx string) (int, error) {
	info, err := p.GetTxInfo(tx)
	if err != nil {
		return -1, err
	}

	return int(info.BlockHeight), nil
}

// 这个接口返回tx已经确认时，索引器可能还没有更新，所以最好是继续查询utxo是否已经生成
func (p *IndexerClient) IsTxConfirmed(tx string) bool {
	info, err := p.GetTxInfo(tx)
	if err != nil {
		return false
	}

	return info.Confirmations > 0
}

func (p *IndexerClient) GetSyncHeight() int {
	url := p.GetUrl("/bestheight")
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return -1
	}

	// Unmarshal the response.
	var result indexerwire.BestHeightResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return -1
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return -1
	}

	return result.Data["height"]
}

// 通过indexer访问btc节点，效率比较低。最好改用上面的接口。
func (p *IndexerClient) GetBestHeight() int64 {
	url := p.GetUrl("/btc/block/bestblockheight")
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return -1
	}

	// Unmarshal the response.
	var result indexerwire.BestBlockHeightResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return -1
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return -1
	}

	return result.Data
}

func (p *IndexerClient) GetBlockHash(height int) (string, error) {
	url := p.GetUrl("/btc/block/blockhash/" + strconv.Itoa(height))
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result indexerwire.BlockHashResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

func (p *IndexerClient) GetBlock(blockHash string) (string, error) {
	url := p.GetUrl("/btc/block/" + blockHash)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result indexerwire.RawBlockResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

func (p *IndexerClient) GetAssetSummaryWithAddress(address string) *indexerwire.AssetSummary {
	url := p.GetUrl("/v3/address/summary/" + address)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil
	}

	// Unmarshal the response.
	var result indexerwire.AssetSummaryRespV3
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil
	}

	assets := make([]*indexer.AssetInfo, 0)
	for _, info := range result.Data {
		assets = append(assets, info.ToAssetInfo())
	}

	return &indexerwire.AssetSummary{
		ListResp: indexerwire.ListResp{
			Start: 0,
			Total: uint64(len(result.Data)),
		},
		Data: assets,
	}
}

func (p *IndexerClient) GetIndexerPubKey() ([]byte, error) {
	url := p.GetUrl("/v3/indexer/pubkey")
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result indexerwire.IndexerPubKeyResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}
	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}
	return hex.DecodeString(result.PubKey)
}

func (p *IndexerClient) GetUtxoListWithTicker(address string, ticker *swire.AssetName) []*indexerwire.TxOutputInfo {
	result, err := p.getUtxoListWithTickerResponse(address, ticker)
	if err != nil {
		Log.Errorf("get UTXO list: %v", err)
		return nil
	}
	return result.Data
}

// GetCompleteL1PlainOutputs returns every output in the indexer's plain set.
func (p *IndexerClient) GetCompleteL1PlainOutputs(address string) ([]*indexerwire.TxOutputInfo, error) {
	result, err := p.getUtxoListWithTickerResponse(address, &ASSET_PLAIN_SAT)
	if err != nil {
		return nil, err
	}
	if result.Data == nil || result.Start == nil || *result.Start != 0 ||
		result.Total == nil || *result.Total != uint64(len(result.Data)) {
		return nil, fmt.Errorf("incomplete classified Bitcoin output list")
	}
	return result.Data, nil
}

type l1TickerOutputsResponse struct {
	indexerwire.BaseResp
	Start *int64                      `json:"start"`
	Total *uint64                     `json:"total"`
	Data  []*indexerwire.TxOutputInfo `json:"data"`
}

func (p *IndexerClient) getUtxoListWithTickerResponse(address string, ticker *swire.AssetName) (*l1TickerOutputsResponse, error) {
	url := p.GetUrl("/v3/address/asset/" + address + "/" + ticker.String())
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		return nil, fmt.Errorf("%v: %w", url, err)
	}

	// Unmarshal the response.
	var result l1TickerOutputsResponse
	if err := json.Unmarshal(rsp, &result); err != nil {
		return nil, fmt.Errorf("%v: %w", url, err)
	}

	if result.Code != 0 {
		return nil, fmt.Errorf("%v: %s", url, result.Msg)
	}

	return &result, nil
}

func (p *IndexerClient) GetAllUtxosWithAddress(address string) []*indexerwire.TxOutputInfo {
	url := p.GetUrl("/v3/address/utxos/" + address)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil
	}

	var result indexerwire.UtxosWithAssetRespV3
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil
	}

	return result.Data
}

func (p *IndexerClient) GetUtxoListWithBRC20Ticker(address string, ticker *swire.AssetName, invalid bool) []*indexerwire.TxOutputInfo {
	url := p.GetUrl("/v3/address/asset/" + address + "/" + ticker.String())
	if invalid {
		url.Query = map[string]string{"invalid": "true"}
	}
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil
	}

	var result indexerwire.UtxosWithAssetRespV3
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil
	}

	return result.Data
}

func (p *IndexerClient) GetUtxosWithAddress(address string) (map[string]*wire.TxOut, error) {
	pkScript, err := GetPkScriptFromAddress(address)
	if err != nil {
		return nil, err
	}

	result := make(map[string]*wire.TxOut)
	utxos1, utxos2, err := p.getAllUtxosWithAddress(address)
	if err != nil {
		return nil, err
	}

	for _, utxo := range utxos1 {
		result[utxo.Txid+":"+strconv.Itoa(utxo.Vout)] = wire.NewTxOut(utxo.Value, pkScript)
	}
	for _, utxo := range utxos2 {
		result[utxo.Txid+":"+strconv.Itoa(utxo.Vout)] = wire.NewTxOut(utxo.Value, pkScript)
	}
	return result, nil
}

func (p *IndexerClient) GetUnusableUtxosWithAddress(address string) ([]*TxOutput, error) {
	url := p.GetUrl("/v3/utxos/locked/" + address)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	// Unmarshal the response.
	var result indexerwire.TxOutputListRespV3
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("GetUnusableUtxosWithAddress response message %s", result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	outputs := make([]*TxOutput, 0)
	for _, output := range result.Data {
		outputs = append(outputs, output.ToTxOutput())
	}

	return outputs, nil
}

func (p *IndexerClient) getAllUtxosWithAddress(address string) ([]*indexerwire.PlainUtxo, []*indexerwire.PlainUtxo, error) {
	url := p.GetUrl("/allutxos/address/" + address)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, nil, err
	}

	// Unmarshal the response.
	var result indexerwire.AllUtxosResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, nil, err
	}

	if result.Code != 0 {
		Log.Errorf("getAllUtxosWithAddress response message %s", result.Msg)
		return nil, nil, fmt.Errorf("%s", result.Msg)
	}

	return result.PlainUtxos, result.OtherUtxos, nil
}

// sat/vb
func (p *IndexerClient) GetFeeRate() int64 {
	feeRate, err := p.GetFeeRateWithError()
	if err != nil {
		Log.Errorf("GetFeeRate failed: %v", err)
		return 0
	}
	return feeRate
}

func (p *IndexerClient) GetFeeRateWithError() (int64, error) {
	url := p.GetUrl("/btc/fee/summary")
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		return 0, err
	}

	// Unmarshal the response.
	var result indexerwire.FeeSummaryResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		return 0, err
	}

	if result.Code != 0 {
		return 0, fmt.Errorf("fee summary rejected: %s", result.Msg)
	}
	if result.Data == nil || len(result.Data.List) == 0 || result.Data.List[0] == nil {
		return 0, fmt.Errorf("fee summary is empty")
	}
	fr, err := strconv.ParseFloat(result.Data.List[0].FeeRate, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid fee rate: %w", err)
	}
	if math.IsNaN(fr) || math.IsInf(fr, 0) || fr <= 0 || fr > math.MaxInt64 {
		return 0, fmt.Errorf("fee rate is outside the supported range")
	}
	ir := int64(fr)
	if ir == 0 {
		ir = 1
	}
	return ir, nil
}

func (p *IndexerClient) GetExistingUtxos(utxos []string) ([]string, error) {
	req := indexerwire.UtxosReq{
		Utxos: utxos,
	}

	buff, err := json.Marshal(&req)
	if err != nil {
		return nil, err
	}

	url := p.GetUrl("/v3/utxos/existing")
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		return nil, err
	}

	var result indexerwire.ExistingUtxoResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("GetExistingUtxos error message %s", result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.ExistingUtxos, nil
}

func (p *IndexerClient) testRawTxRequest(signedTxs []string) (*indexerwire.TestRawTxResp, error) {
	req := indexerwire.TestRawTxReq{
		SignedTxs: signedTxs,
	}

	buff, err := json.Marshal(&req)
	if err != nil {
		return nil, err
	}

	url := p.GetUrl("/btc/tx/test")
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		return nil, err
	}

	var result indexerwire.TestRawTxResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		return nil, err
	}
	if result.Code != 0 {
		return nil, fmt.Errorf("test transaction request rejected with code %d: %s", result.Code, result.Msg)
	}
	if len(result.Data) != len(signedTxs) {
		return nil, fmt.Errorf("test transaction response count %d does not match request %d",
			len(result.Data), len(signedTxs))
	}
	return &result, nil
}

func (p *IndexerClient) TestRawTx_Bitcoin(signedTxs []string) error {
	result, err := p.testRawTxRequest(signedTxs)
	if err != nil {
		return err
	}
	for i, r := range result.Data {
		if r == nil {
			return fmt.Errorf("test transaction response %d is empty", i)
		}
		if !r.Allowed {
			txID, decodeErr := bitcoinBroadcastTxID(signedTxs[i])
			if decodeErr == nil && p.bitcoinTxVisible(context.Background(), txID) {
				Log.Infof("bitcoin transaction %s is already visible", txID)
				continue
			}
			return fmt.Errorf("%d:%s", i, r.RejectReason)
		}
	}

	return nil
}

func (p *IndexerClient) TestRawTx_SatsNet(signedTxs []string) error {
	result, err := p.testRawTxRequest(signedTxs)
	if err != nil {
		return err
	}
	for i, r := range result.Data {
		if r == nil {
			return fmt.Errorf("test transaction response %d is empty", i)
		}
		if !r.Allowed {
			txID, decodeErr := satsNetBroadcastTxID(signedTxs[i])
			if decodeErr == nil && p.satsNetTxVisible(context.Background(), txID) {
				Log.Infof("satsnet transaction %s is already visible", txID)
				continue
			}
			return fmt.Errorf("%d:%s", i, r.RejectReason)
		}
	}
	return nil
}

func (p *IndexerClient) BroadCastTx(tx *wire.MsgTx) (string, error) {
	str, err := EncodeMsgTx(tx)
	if err != nil {
		return "", err
	}

	err = p.broadCastBitcoinHexTx(str)
	if err != nil {
		Log.Errorf("BroadCastTxHex failed. %v", err)
		return "", err
	}

	return tx.TxID(), nil
}

func (p *IndexerClient) BroadCastTxs(txs []*wire.MsgTx) error {
	return p.BroadCastTxsContext(context.Background(), txs)
}

func (p *IndexerClient) BroadCastTxsContext(ctx context.Context, txs []*wire.MsgTx) error {
	if len(txs) == 0 {
		return nil
	}
	txsHex := make([]string, 0)
	for _, tx := range txs {
		str, err := EncodeMsgTx(tx)
		if err != nil {
			return err
		}
		txsHex = append(txsHex, str)
	}

	err := p.broadCastBitcoinHexTxsContext(ctx, txsHex)
	if err != nil {
		Log.Errorf("BroadCastTxs failed. %v", err)
		return err
	}

	return nil
}

func (p *IndexerClient) BroadCastTx_SatsNet(tx *swire.MsgTx) (string, error) {
	str, err := EncodeMsgTx_SatsNet(tx)
	if err != nil {
		return "", err
	}

	err = p.broadCastSatsNetHexTx(str)
	if err != nil {
		Log.Errorf("BroadCastTxHex failed. %v", err)
		return "", err
	}

	return tx.TxID(), nil
}

func (p *IndexerClient) BroadCastTxs_SatsNet(txs []*swire.MsgTx) error {
	if len(txs) == 0 {
		return nil
	}

	txsHex := make([]string, 0)
	for _, tx := range txs {
		str, err := EncodeMsgTx_SatsNet(tx)
		if err != nil {
			return err
		}
		txsHex = append(txsHex, str)
	}

	err := p.broadCastSatsNetHexTxs(txsHex)
	if err != nil {
		Log.Errorf("broadCastHexTxs failed. %v", err)
		return err
	}

	return nil
}

func (p *IndexerClient) broadCastBitcoinHexTx(hexTx string) error {
	expectedTxID, err := bitcoinBroadcastTxID(hexTx)
	if err != nil {
		return err
	}
	return p.broadcastHexTx(hexTx, expectedTxID, transactionNetworkBitcoin)
}

func (p *IndexerClient) broadCastSatsNetHexTx(hexTx string) error {
	expectedTxID, err := satsNetBroadcastTxID(hexTx)
	if err != nil {
		return err
	}
	return p.broadcastHexTx(hexTx, expectedTxID, transactionNetworkSatsNet)
}

func (p *IndexerClient) broadcastHexTx(hexTx, expectedTxID string, network transactionNetwork) error {
	req := indexerwire.SendRawTxReq{
		SignedTxHex: hexTx,
		Maxfeerate:  0,
	}

	buff, err := json.Marshal(&req)
	if err != nil {
		return err
	}

	url := p.GetUrl("/btc/tx")
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		if p.txVisible(context.Background(), network, expectedTxID) {
			Log.Infof("transaction %s is already visible", expectedTxID)
			return nil
		}
		return err
	}

	var result indexerwire.SendRawTxResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		return err
	}
	/*
		                                           要广播的txId																												  ascend 目标utxo的txId         										目标utxo
		-26: TX rejected: The anchor tx is invalid 41d0c16816756bc32a7b839b7bd3845b0f94c0990da036f486c6fbc4210c4552:the locked tx is anchored already in sats net, anchorTx cbaf995a3b0457f3f821068692b9e4664a8a215b4695caac7c73c279453f503a, utxo c08e081650f45b1f2709962285cc618ee2beeee620a9b6e3b850e571739a15b5:0

												要广播的txId																											 该tx包含一个输入utxo
		-25: TX rejected: orphan transaction 7b23cb6e5531bc8a19665576ebb2e6d96a0e703224f8079ae6947dfa93e0f8ba references outputs of unknown or fully-spent transaction adbd1d2d33b9f8b1fdc328941a192ef66403923961f677301647e3f5dd05bced:0
	*/

	if result.Code != 0 {
		if p.txVisible(context.Background(), network, expectedTxID) {
			Log.Infof("transaction %s is already visible", expectedTxID)
			return nil
		}
		return fmt.Errorf("broadcast rejected with code %d: %s", result.Code, result.Msg)
	}
	if strings.TrimSpace(result.Data) != expectedTxID {
		if p.txVisible(context.Background(), network, expectedTxID) {
			Log.Infof("transaction %s is already visible despite a mismatched broadcast response", expectedTxID)
			return nil
		}
		return fmt.Errorf("broadcast response transaction id does not match request")
	}

	return nil
}

func (p *IndexerClient) broadCastSatsNetHexTxs(hexTx []string) error {
	return p.broadCastSatsNetHexTxsContext(context.Background(), hexTx)
}

func (p *IndexerClient) broadCastBitcoinHexTxsContext(ctx context.Context, hexTx []string) error {
	return p.broadcastHexTxsContext(ctx, hexTx, transactionNetworkBitcoin)
}

func (p *IndexerClient) broadCastSatsNetHexTxsContext(ctx context.Context, hexTx []string) error {
	return p.broadcastHexTxsContext(ctx, hexTx, transactionNetworkSatsNet)
}

func (p *IndexerClient) broadcastHexTxsContext(ctx context.Context, hexTx []string,
	network transactionNetwork) error {
	req := indexerwire.SendRawTxsReq{
		SignedTxHex: hexTx,
		Maxfeerate:  0,
	}

	buff, err := json.Marshal(&req)
	if err != nil {
		return err
	}

	url := p.GetUrl("/btc/txs")
	var rsp []byte
	if client, ok := p.Http.(ContextHttpClient); ok {
		rsp, err = client.SendPostRequestContext(ctx, url, buff)
	} else {
		rsp, err = p.Http.SendPostRequest(url, buff)
	}
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		if p.allBroadcastedTxsContext(ctx, network, hexTx) {
			Log.Infof("broadcast package is already visible")
			return nil
		}
		return err
	}

	var result indexerwire.SendRawTxsResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		return err
	}

	if result.Code != 0 {
		// Package submission is intentionally kept for the channel protocol:
		// both peers submit the same L1 package.  A package endpoint may reject
		// the second submission before it exposes a useful per-tx duplicate
		// reason, so confirm every transaction by txid before returning an error.
		// This does not turn a partially missing or malformed package into
		// success; all unique txids must already be visible.
		if p.allBroadcastedTxsContext(ctx, network, hexTx) {
			Log.Infof("broadCastHexTxs package already broadcasted")
			return nil
		}
		Log.Errorf("broadCastHexTxs error message %s", result.Msg)
		return fmt.Errorf("%s", result.Msg)
	}
	if err := verifyBroadcastTxIDs(network, hexTx, result.Data); err != nil {
		if p.allBroadcastedTxsContext(ctx, network, hexTx) {
			Log.Infof("broadcast package is already visible despite a mismatched response")
			return nil
		}
		return err
	}

	return nil
}

func (p *IndexerClient) allBroadcastedTxsContext(ctx context.Context, network transactionNetwork,
	hexTx []string) bool {
	if len(hexTx) == 0 {
		return true
	}

	seen := make(map[string]struct{}, len(hexTx))
	for _, rawTx := range hexTx {
		txid, err := broadcastTxIDForNetwork(network, rawTx)
		if err != nil {
			return false
		}
		if _, ok := seen[txid]; ok {
			continue
		}
		seen[txid] = struct{}{}
		if !p.txVisible(ctx, network, txid) {
			return false
		}
	}

	return len(seen) != 0
}

func bitcoinBroadcastTxID(raw string) (string, error) {
	tx, err := DecodeMsgTx(raw)
	if err != nil {
		return "", fmt.Errorf("invalid bitcoin raw transaction: %w", err)
	}
	return tx.TxID(), nil
}

func satsNetBroadcastTxID(raw string) (string, error) {
	tx, err := DecodeMsgTx_SatsNet(raw)
	if err != nil {
		return "", fmt.Errorf("invalid satsnet raw transaction: %w", err)
	}
	return tx.TxID(), nil
}

func broadcastTxIDForNetwork(network transactionNetwork, raw string) (string, error) {
	switch network {
	case transactionNetworkBitcoin:
		return bitcoinBroadcastTxID(raw)
	case transactionNetworkSatsNet:
		return satsNetBroadcastTxID(raw)
	default:
		return "", fmt.Errorf("unknown transaction network %d", network)
	}
}

func (p *IndexerClient) bitcoinTxVisible(ctx context.Context, txID string) bool {
	raw, err := p.GetRawTxContext(ctx, txID)
	if err != nil {
		return false
	}
	actual, err := bitcoinBroadcastTxID(raw)
	return err == nil && actual == txID
}

func (p *IndexerClient) satsNetTxVisible(ctx context.Context, txID string) bool {
	raw, err := p.GetRawTxContext(ctx, txID)
	if err != nil {
		return false
	}
	actual, err := satsNetBroadcastTxID(raw)
	return err == nil && actual == txID
}

func (p *IndexerClient) txVisible(ctx context.Context, network transactionNetwork, txID string) bool {
	switch network {
	case transactionNetworkBitcoin:
		return p.bitcoinTxVisible(ctx, txID)
	case transactionNetworkSatsNet:
		return p.satsNetTxVisible(ctx, txID)
	default:
		return false
	}
}

func verifyBitcoinBroadcastTxIDs(rawTxs, responseTxIDs []string) error {
	expected := make(map[string]struct{}, len(rawTxs))
	for _, raw := range rawTxs {
		txID, err := bitcoinBroadcastTxID(raw)
		if err != nil {
			return err
		}
		expected[txID] = struct{}{}
	}
	return verifyExpectedBroadcastTxIDs(expected, responseTxIDs)
}

func verifySatsNetBroadcastTxIDs(rawTxs, responseTxIDs []string) error {
	expected := make(map[string]struct{}, len(rawTxs))
	for _, raw := range rawTxs {
		txID, err := satsNetBroadcastTxID(raw)
		if err != nil {
			return err
		}
		expected[txID] = struct{}{}
	}
	return verifyExpectedBroadcastTxIDs(expected, responseTxIDs)
}

func verifyBroadcastTxIDs(network transactionNetwork, rawTxs, responseTxIDs []string) error {
	switch network {
	case transactionNetworkBitcoin:
		return verifyBitcoinBroadcastTxIDs(rawTxs, responseTxIDs)
	case transactionNetworkSatsNet:
		return verifySatsNetBroadcastTxIDs(rawTxs, responseTxIDs)
	default:
		return fmt.Errorf("unknown transaction network %d", network)
	}
}

func verifyExpectedBroadcastTxIDs(expected map[string]struct{}, responseTxIDs []string) error {
	actual := make(map[string]struct{}, len(responseTxIDs))
	for _, txID := range responseTxIDs {
		txID = strings.TrimSpace(txID)
		if _, ok := expected[txID]; !ok {
			return fmt.Errorf("broadcast package response contains an unexpected transaction id")
		}
		actual[txID] = struct{}{}
	}
	if len(actual) != len(expected) {
		return fmt.Errorf("broadcast package response is incomplete")
	}
	return nil
}

func (p *IndexerClient) GetTickInfo(assetName *swire.AssetName) *indexer.TickerInfo {
	url := p.GetUrl("/v3/tick/info/" + assetName.String())
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil
	}

	// Unmarshal the response.
	var result indexerwire.TickerInfoResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil
	}

	return result.Data
}

func (p *IndexerClient) AllowDeployTick(assetName *swire.AssetName) error {
	if assetName == nil || strings.TrimSpace(assetName.String()) == "" {
		return fmt.Errorf("invalid asset name")
	}
	url := p.GetUrl("/deploy/" + assetName.String())
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return err
	}

	// Unmarshal the response.
	var result indexerwire.BaseResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal deploy permission response failed. %v", err)
		return err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return fmt.Errorf("%s", result.Msg)
	}

	return nil
}

func (p *IndexerClient) GetUtxoSpentTx(utxo string) (string, error) {
	req := indexerwire.BitcoinOutpointsReq{Outpoints: []string{utxo}}
	buff, err := json.Marshal(&req)
	if err != nil {
		return "", err
	}
	url := p.GetUrl("/v3/bitcoin/outspends/batch")
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		return "", err
	}
	var result indexerwire.BitcoinOutspendsResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		return "", err
	}
	if result.Code != 0 {
		return "", fmt.Errorf("%s", result.Msg)
	}
	if len(result.Data) != 1 || result.Data[0].Outpoint != utxo {
		return "", fmt.Errorf("invalid outspend response for %s", utxo)
	}
	item := result.Data[0]
	if item.Error != "" {
		return "", fmt.Errorf("%s", item.Error)
	}
	if !item.Exists {
		return "", fmt.Errorf("Bitcoin outpoint %s does not exist", utxo)
	}
	if !item.Spent {
		return "", nil
	}
	if item.SpendingTx == "" {
		return "unknown", nil
	}
	return item.SpendingTx, nil
}

func (p *IndexerClient) GetBitcoinUTXOStatus(outpoint string) (*indexerwire.BitcoinUTXOStatus, error) {
	req := indexerwire.BitcoinOutpointsReq{Outpoints: []string{outpoint}}
	var result indexerwire.BitcoinUTXOStatusResp
	if err := p.postBitcoinEvidence("/v3/bitcoin/utxos/status", &req, &result); err != nil {
		return nil, err
	}
	if len(result.Data) != 1 || result.Data[0].Outpoint != outpoint {
		return nil, fmt.Errorf("invalid Bitcoin UTXO status response for %s", outpoint)
	}
	if result.Data[0].Error != "" {
		return nil, fmt.Errorf("%s", result.Data[0].Error)
	}
	return result.Data[0], nil
}

func (p *IndexerClient) GetBitcoinRawTx(txid string) (*indexerwire.BitcoinRawTx, error) {
	req := indexerwire.BitcoinTxIDsReq{TxIDs: []string{txid}}
	var result indexerwire.BitcoinRawTxResp
	if err := p.postBitcoinEvidence("/v3/bitcoin/rawtx/batch", &req, &result); err != nil {
		return nil, err
	}
	if len(result.Data) != 1 || result.Data[0].TxID != txid {
		return nil, fmt.Errorf("invalid Bitcoin raw transaction response for %s", txid)
	}
	if result.Data[0].Error != "" {
		return nil, fmt.Errorf("%s", result.Data[0].Error)
	}
	return result.Data[0], nil
}

func (p *IndexerClient) GetBitcoinTxStatus(txid string) (*indexerwire.BitcoinTxStatus, error) {
	req := indexerwire.BitcoinTxIDsReq{TxIDs: []string{txid}}
	var result indexerwire.BitcoinTxStatusResp
	if err := p.postBitcoinEvidence("/v3/bitcoin/tx/status/batch", &req, &result); err != nil {
		return nil, err
	}
	if len(result.Data) != 1 || result.Data[0].TxID != txid {
		return nil, fmt.Errorf("invalid Bitcoin transaction status response for %s", txid)
	}
	// A missing transaction is a lifecycle state, not a transport failure.
	// The validator will still reject it whenever a witness is required.
	return result.Data[0], nil
}

func (p *IndexerClient) GetBitcoinOutspend(outpoint string) (*indexerwire.BitcoinOutspend, error) {
	req := indexerwire.BitcoinOutpointsReq{Outpoints: []string{outpoint}}
	var result indexerwire.BitcoinOutspendsResp
	if err := p.postBitcoinEvidence("/v3/bitcoin/outspends/batch", &req, &result); err != nil {
		return nil, err
	}
	if len(result.Data) != 1 || result.Data[0].Outpoint != outpoint {
		return nil, fmt.Errorf("invalid Bitcoin outspend response for %s", outpoint)
	}
	if result.Data[0].Error != "" {
		return nil, fmt.Errorf("%s", result.Data[0].Error)
	}
	return result.Data[0], nil
}

func (p *IndexerClient) GetBitcoinTip() (*indexerwire.BitcoinTip, error) {
	url := p.GetUrl("/v3/bitcoin/tip")
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		return nil, err
	}
	var result indexerwire.BitcoinTipResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		return nil, err
	}
	if result.Code != 0 || result.Data == nil {
		return nil, fmt.Errorf("%s", result.Msg)
	}
	return result.Data, nil
}

func (p *IndexerClient) BroadcastBitcoinTx(rawTx []byte) (string, error) {
	req := indexerwire.BitcoinBroadcastReq{RawTx: hex.EncodeToString(rawTx)}
	var result indexerwire.BitcoinBroadcastResp
	if err := p.postBitcoinEvidence("/v3/bitcoin/tx/broadcast", &req, &result); err != nil {
		return "", err
	}
	if result.Data == nil || !result.Data.Accepted {
		if result.Data != nil && result.Data.Error != "" {
			return "", fmt.Errorf("%s", result.Data.Error)
		}
		return "", fmt.Errorf("Bitcoin transaction was not accepted")
	}
	return result.Data.TxID, nil
}

func (p *IndexerClient) postBitcoinEvidence(path string, request, response any) error {
	return p.postBitcoinEvidenceCtx(nil, path, request, response)
}

func (p *IndexerClient) postBitcoinEvidenceCtx(ctx context.Context, path string, request, response any) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return err
	}
	var rsp []byte
	if transport, ok := p.Http.(ContextHttpClient); ctx != nil && ok {
		rsp, err = transport.SendPostRequestContext(ctx, p.GetUrl(path), encoded)
	} else {
		rsp, err = p.Http.SendPostRequest(p.GetUrl(path), encoded)
	}
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := json.Unmarshal(rsp, response); err != nil {
		return err
	}
	switch value := response.(type) {
	case *indexerwire.BitcoinTxEvidenceResp:
		if value.Code != 0 {
			return fmt.Errorf("%s", value.Msg)
		}
	case *indexerwire.BitcoinOutpointEvidenceResp:
		if value.Code != 0 {
			return fmt.Errorf("%s", value.Msg)
		}
	case *indexerwire.BitcoinUTXOStatusResp:
		if value.Code != 0 {
			return fmt.Errorf("%s", value.Msg)
		}
	case *indexerwire.BitcoinRawTxResp:
		if value.Code != 0 {
			return fmt.Errorf("%s", value.Msg)
		}
	case *indexerwire.BitcoinTxStatusResp:
		if value.Code != 0 {
			return fmt.Errorf("%s", value.Msg)
		}
	case *spliceTxStatusResp:
		if value.Code != 0 {
			return fmt.Errorf("%s", value.Msg)
		}
	case *indexerwire.BitcoinOutspendsResp:
		if value.Code != 0 {
			return fmt.Errorf("%s", value.Msg)
		}
	case *indexerwire.BitcoinBroadcastResp:
		if value.Code != 0 {
			return fmt.Errorf("%s", value.Msg)
		}
	default:
		return fmt.Errorf("unsupported Bitcoin evidence response")
	}
	return nil
}

func (p *IndexerClient) GetServiceIncoming(addr string) (int, int64, error) {
	url := p.GetUrl(fmt.Sprintf("/incoming/%s", addr))
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return 0, 0, err
	}

	// Unmarshal the response.
	var result indexerwire.BaseResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return 0, 0, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return 0, 0, fmt.Errorf("%s", result.Msg)
	}

	return 0, 0, nil
}

func (p *IndexerClient) GetNonce(pubKey []byte) ([]byte, error) {
	req := indexerwire.GetNonceReq{
		PubKey: pubKey,
	}

	buff, err := json.Marshal(&req)
	if err != nil {
		return nil, err
	}

	url := p.GetUrl("/kv/nonce")
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		Log.Warningf("SendPostRequest %v failed. %v", url, err)
		return nil, err
	}

	var result indexerwire.GetNonceResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Warningf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Nonce, nil
}

func (p *IndexerClient) PutKVs(req *indexerwire.PutKValueReq) error {

	buff, err := json.Marshal(&req)
	if err != nil {
		return err
	}

	url := p.GetUrl("/kv/put")
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		Log.Warningf("SendPostRequest %v failed. %v", url, err)
		return err
	}

	var result indexerwire.PutKValueResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return err
	}

	if result.Code != 0 {
		Log.Warningf("%v response message %s", url, result.Msg)
		return fmt.Errorf("%s", result.Msg)
	}

	return nil
}

// 读取绑定在公钥上的KV记录；写入仅接受与indexer服务公钥一致的签名。
func (p *IndexerClient) GetKV(pubkey []byte, key string) (*indexerwire.KeyValue, error) {

	path := fmt.Sprintf("/kv/get/%s/%s", hex.EncodeToString(pubkey), key)
	url := p.GetUrl(path)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result indexerwire.GetValueResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Value, nil
}

// 绑定在name的kv，在主网无许可自主绑定任何kv
func (p *IndexerClient) GetKVInName(name, key string) (*indexerwire.OrdinalsName, error) {

	path := fmt.Sprintf("/ns/name/%s?key=%s", name, key)
	url := p.GetUrl(path)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	// 只传回该keyvalue的值，其他过滤掉
	var result indexerwire.NamePropertiesResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

// 传回该name绑定的所有kv
func (p *IndexerClient) GetNameInfo(name string) (*indexerwire.OrdinalsName, error) {

	path := fmt.Sprintf("/ns/name/%s", name)
	url := p.GetUrl(path)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result indexerwire.NamePropertiesResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Data, nil
}

func (p *IndexerClient) GetNamesWithKey(address, key string) ([]*indexerwire.OrdinalsName, error) {

	path := fmt.Sprintf("/ns/address/%s", address)
	url := p.GetUrl(path)
	url.Query = make(map[string]string)
	url.Query["key"] = key

	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result indexerwire.NamesWithAddressResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Data.Names, nil
}
