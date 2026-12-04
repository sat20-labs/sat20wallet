package wallet

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/stretchr/testify/require"
)

type channelAssetPreviewWallet struct {
	common.Wallet
	pub *btcec.PublicKey
}

func (w *channelAssetPreviewWallet) Clone() common.Wallet            { return w }
func (w *channelAssetPreviewWallet) GetNodePubKey() *btcec.PublicKey { return w.pub }
func (w *channelAssetPreviewWallet) GetPaymentPubKey() *btcec.PublicKey {
	return w.pub
}

type channelAssetPreviewHTTP struct {
	address string
	outputs map[string]*indexer.AssetsInUtxo
	omit    string
	sendErr error
	batches [][]string
	gets    int
}

func (h *channelAssetPreviewHTTP) SendGetRequest(url *URL) ([]byte, error) {
	h.gets++
	if h.sendErr != nil {
		return nil, h.sendErr
	}
	if url.Path == "/bestheight" {
		return []byte(`{"code":0,"data":{"height":100}}`), nil
	}
	if url.Path != "/allutxos/address/"+h.address {
		return nil, fmt.Errorf("unexpected GET: %s", url.Path)
	}
	var results indexerwire.AllUtxosResp
	for point, row := range h.outputs {
		outpoint, err := wire.NewOutPointFromString(point)
		if err != nil {
			return nil, err
		}
		// The Bitcoin indexer cannot distinguish RGB carriers from plain sats.
		results.PlainUtxos = append(results.PlainUtxos, &indexerwire.PlainUtxo{
			Txid: outpoint.Hash.String(), Vout: int(outpoint.Index), Value: row.Value,
		})
	}
	return json.Marshal(results)
}

func (h *channelAssetPreviewHTTP) SendPostRequest(url *URL, body []byte) ([]byte, error) {
	if url.Path != "/v3/utxos/info" {
		return nil, fmt.Errorf("unexpected POST: %s", url.Path)
	}
	var request indexerwire.UtxosReq
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	h.batches = append(h.batches, request.Utxos)
	if h.sendErr != nil {
		return nil, h.sendErr
	}
	var results indexerwire.TxOutputListRespV3
	for _, point := range request.Utxos {
		if point != h.omit && h.outputs[point] != nil {
			results.Data = append(results.Data, h.outputs[point])
		}
	}
	return json.Marshal(results)
}

func TestChannelOverviewSharesExpansionInventory(t *testing.T) {
	f := newRGB11PrecisionFixture(t, 2)
	m, channel := f.manager, f.channel
	m.wallet = &channelAssetPreviewWallet{pub: f.wallet.GetPubKey()}
	m.serverNode = &Node{Pubkey: f.remote.GetPubKey()}
	m.status = &Status{SyncHeightL1: indexer.TESTNET_STAKING_ASSET_SWITCH_HEIGHT + 1}
	address, err := m.channelIDForWallet(m.wallet)
	require.NoError(t, err)
	require.Equal(t, f.source.PkScript, channel.GetChannelPkScript())
	expectedAddress, err := GetP2WSHaddressFromScript(f.source.PkScript)
	require.NoError(t, err)
	require.Equal(t, expectedAddress, address)
	channel.ChannelId, channel.Address, channel.Status = address, address, CS_READY
	channel.IsInitiator = true
	m.channelMap = map[string]*Channel{address: channel}

	plain := fmt.Sprintf("%064x:0", 1)
	managed := fmt.Sprintf("%064x:0", 2)
	ordinal := fmt.Sprintf("%064x:0", 3)
	brcCarrier := fmt.Sprintf("%064x:0", 4)
	stake := fmt.Sprintf("%064x:0", 5)
	carrier := f.source.OutPoint
	ordinalName := indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_ORDX, Type: indexer.ASSET_TYPE_NFT, Ticker: "collection#1"}
	brcName := indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_BRC20, Type: indexer.ASSET_TYPE_FT, Ticker: "ordi"}
	stakeName := indexer.NewAssetNameFromString(indexer.GetStakeAssetName(m.status.SyncHeightL1))
	inscription := &indexer.DisplayAsset{AssetName: ordinalName, Amount: "1", BindingSat: 1}
	channel.FundingUtxos = nil // The RGB source is not yet managed by the channel.
	channel.ChanPoint = &TxOutput{OutPointStr: managed}
	transport := &channelAssetPreviewHTTP{address: address, outputs: map[string]*indexer.AssetsInUtxo{
		plain:   {OutPoint: plain, Value: 777, PkScript: f.source.PkScript},
		managed: {OutPoint: managed, Value: 999, PkScript: f.source.PkScript},
		carrier: {OutPoint: carrier, Value: f.source.Value, PkScript: f.source.PkScript},
		ordinal: {OutPoint: ordinal, Value: 546, PkScript: f.source.PkScript, Assets: []*indexer.DisplayAsset{inscription}},
		brcCarrier: {OutPoint: brcCarrier, Value: 600, PkScript: f.source.PkScript, Assets: []*indexer.DisplayAsset{
			inscription, {AssetName: brcName, Amount: "6"},
		}},
		stake: {OutPoint: stake, Value: 546, PkScript: f.source.PkScript, Assets: []*indexer.DisplayAsset{
			{AssetName: *stakeName, Amount: "9"},
		}},
	}}
	m.l1IndexerClient = &IndexerRPCClientMgr{active: &IndexerClient{
		RESTClient: &RESTClient{Http: transport},
	}}

	view, err := m.GetChannelOverview()
	require.NoError(t, err)
	require.Equal(t, address, view.Address)
	require.Equal(t, "active", view.State)
	require.Len(t, view.OutsideAssets, 3)
	require.Len(t, view.AddressAssets, 3)
	require.True(t, view.CanReviewExpand)
	rgb, err := view.OutsideAssets.Find(&f.source.AssetName)
	require.NoError(t, err)
	require.Equal(t, f.source.Amount.String(), rgb.Amount.String())
	white, err := view.OutsideAssets.Find(&indexer.ASSET_PLAIN_SAT)
	require.NoError(t, err)
	require.Equal(t, "777", white.Amount.String(),
		"no RGB or other colored carrier, nor existing channel funds, is white sats available to expand")
	brc, err := view.OutsideAssets.Find(&brcName)
	require.NoError(t, err, "filter the inscription, not the BRC-20 transfer on its carrier")
	require.Equal(t, "6", brc.Amount.String())
	wantPoints := []string{carrier, plain, ordinal, brcCarrier, stake}
	sort.Strings(wantPoints)
	require.Equal(t, 1, transport.gets, "do not read each UTXO separately")
	require.Equal(t, [][]string{wantPoints}, transport.batches)

	expansion, err := m.channelOutsideAssets(channel, stakeName.String())
	require.NoError(t, err)
	require.Equal(t, view.OutsideAssets, expansion)

	// The real batch endpoint omits spent/missing outputs instead of providing
	// a per-item error. Treat an incomplete result as unknown, not a balance.
	transport.omit = carrier
	_, err = m.GetChannelOverview()
	require.ErrorContains(t, err, "missing expansion output")

	delete(transport.outputs, carrier)
	delete(transport.outputs, plain)
	delete(transport.outputs, brcCarrier)
	delete(transport.outputs, stake)
	view, err = m.GetChannelOverview()
	require.NoError(t, err)
	require.NotNil(t, view.OutsideAssets, "a valid empty inventory must be distinct from a missing view")
	require.Empty(t, view.OutsideAssets, "a lone standalone Ordinal must not enable expansion")
	require.False(t, view.CanReviewExpand)

	delete(transport.outputs, ordinal)
	batches := len(transport.batches)
	view, err = m.GetChannelOverview()
	require.NoError(t, err)
	require.Empty(t, view.OutsideAssets)
	require.Len(t, transport.batches, batches)
}

func TestExpansionBatchIndexReadFailoverDoesNotHideIncompleteResponse(t *testing.T) {
	point := fmt.Sprintf("%064x:0", 1)
	row := &indexer.AssetsInUtxo{OutPoint: point, Value: 777, PkScript: []byte{0x51}}
	for _, tc := range []struct {
		name     string
		err      error
		omit     string
		fallback bool
	}{
		{name: "transport failure tries the alternate indexer", err: errors.New("connection refused"), fallback: true},
		{name: "incomplete batch fails without fallback", omit: point},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := &channelAssetPreviewHTTP{outputs: map[string]*indexer.AssetsInUtxo{point: row}, sendErr: tc.err, omit: tc.omit}
			backup := &channelAssetPreviewHTTP{outputs: map[string]*indexer.AssetsInUtxo{point: row}}
			first := &IndexerClient{RESTClient: &RESTClient{Http: primary}}
			second := &IndexerClient{RESTClient: &RESTClient{Http: backup}}
			manager := &IndexerRPCClientMgr{active: first, indexers: []IndexerRPCClient{first, second}}
			outputs, err := manager.getIndexedTxOutputs([]string{point})
			require.Len(t, primary.batches, 1)
			if tc.fallback {
				require.NoError(t, err)
				require.Equal(t, row.Value, outputs[point].Value())
				require.Len(t, backup.batches, 1)
			} else {
				require.ErrorContains(t, err, "missing expansion output")
				require.Empty(t, backup.batches)
				require.Zero(t, backup.gets)
			}
		})
	}
}
