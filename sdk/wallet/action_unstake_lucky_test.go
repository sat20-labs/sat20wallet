package wallet

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	sch "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/stretchr/testify/require"
)

const (
	unstakeLuckyValue   = int64(50_000)
	unstakeOrdinaryL2   = int64(12_000)
	unstakeOrdinaryL1   = int64(7_000)
	unstakeStakeBalance = int64(100)
)

type unstakeLuckyFixture struct {
	manager      *Manager
	address      string
	l1           *channelHistoryRPC
	l2           *unstakeLuckyL2
	stakeAsset   *AssetName
	luckyL1Point string
	luckyL1TxID  string
}

type unstakeLuckyL2 struct {
	*channelHistoryRPC
	settlement *sindexer.AscendData
}

func (r *unstakeLuckyL2) GetAscendData(point string) (*sindexer.AscendData, error) {
	if r.settlement != nil && r.settlement.FundingUtxo == point {
		return r.settlement, nil
	}
	return nil, indexer.ErrKeyNotFound
}

func newUnstakeLuckyFixture(t *testing.T, settled bool) *unstakeLuckyFixture {
	t.Helper()
	_, core := btcec.PrivKeyFromBytes(bytesRepeat(41, 32))
	bootstrap, err := hex.DecodeString(indexer.GetBootstrapPubKey())
	require.NoError(t, err)
	witness, channelScript, err := GetP2WSHscript(core.SerializeCompressed(), bootstrap)
	require.NoError(t, err)
	require.True(t, IsBootstrapChannelWitness(witness))
	address, err := GetP2WSHaddressFromScript(channelScript)
	require.NoError(t, err)
	brc20 := indexer.AssetName{Protocol: "brc20", Type: "f", Ticker: "ordi"}
	fixture := &unstakeLuckyFixture{
		address:    address,
		stakeAsset: &AssetName{AssetName: brc20, N: 1},
		l1:         &channelHistoryRPC{},
		l2:         &unstakeLuckyL2{channelHistoryRPC: &channelHistoryRPC{}},
	}
	fixture.luckyL1Point = addExpansionTestOutput(t, fixture.l1, 70, channelScript, unstakeLuckyValue, nil, 0, false, true)
	fixture.luckyL1TxID = strings.SplitN(fixture.luckyL1Point, ":", 2)[0]
	addExpansionTestOutput(t, fixture.l1, 71, channelScript, unstakeOrdinaryL1, nil, 0, false, false)
	fixture.l1.summary = &indexerwire.AssetSummary{Data: []*indexer.AssetInfo{
		unstakeAssetInfo(indexer.ASSET_PLAIN_SAT, unstakeLuckyValue+unstakeOrdinaryL1),
		unstakeAssetInfo(brc20, unstakeStakeBalance), // Account-based balance without a BRC20 UTXO.
	}}
	// Plain L2 funds require no raw reads or pre-Claim classification.
	fixture.l2.summary = &indexerwire.AssetSummary{Data: []*indexer.AssetInfo{
		unstakeAssetInfo(indexer.ASSET_PLAIN_SAT, unstakeOrdinaryL2),
		unstakeAssetInfo(brc20, unstakeStakeBalance),
	}}
	if settled {
		block, err := fixture.l1.GetBlockHash(1)
		require.NoError(t, err)
		blockHash, err := sch.NewHashFromStr(block)
		require.NoError(t, err)
		fixture.l2.settlement = &sindexer.AscendData{
			FundingUtxo: fixture.luckyL1Point, Address: address, Value: unstakeLuckyValue,
			AnchorTxId: strings.Repeat("a", 64), Height: 1,
			BTCLucky: &sindexer.BTCLuckyMetadata{Version: 1, BlockHeight: 1, BlockHash: *blockHash},
		}
	}
	fixture.manager = &Manager{l1IndexerClient: &IndexerRPCClientMgr{active: fixture.l1},
		l2IndexerClient: &IndexerRPCClientMgr{active: fixture.l2}}
	return fixture
}

func unstakeAssetInfo(name indexer.AssetName, amount int64) *indexer.AssetInfo {
	return &indexer.AssetInfo{Name: name, Amount: *indexer.NewDefaultDecimal(amount)}
}

func TestCheckUnstakeChannelAssetsKeepsOrdinaryL2Profit(t *testing.T) {
	fixture := newUnstakeLuckyFixture(t, true)
	value, err := fixture.manager.checkUnstakeChannelAssets(fixture.address,
		fixture.stakeAsset, indexer.NewDefaultDecimal(50))
	require.NoError(t, err)
	require.EqualValues(t, unstakeOrdinaryL2, value,
		"ordinary L2 balances require no Lucky Claim or parent lookup")
}

func TestCheckUnstakeChannelAssetsRequiresOrdinaryL1Stake(t *testing.T) {
	fixture := newUnstakeLuckyFixture(t, false)
	_, err := fixture.manager.checkUnstakeChannelAssets(fixture.address,
		&PLAIN_ASSET, indexer.NewDefaultDecimal(unstakeOrdinaryL1+1))
	require.ErrorContains(t, err, "insufficient on L1")
}

func TestCheckUnstakeChannelAssetsRequiresL2Stake(t *testing.T) {
	fixture := newUnstakeLuckyFixture(t, true)
	fixture.l2.summary.Data[1].Amount = *indexer.NewDefaultDecimal(unstakeStakeBalance - 1)
	_, err := fixture.manager.checkUnstakeChannelAssets(fixture.address,
		fixture.stakeAsset, indexer.NewDefaultDecimal(unstakeStakeBalance))
	require.ErrorContains(t, err, "insufficient on L2")
}

func TestChannelAssetSummaryExcludesPendingLuckyAndKeepsAccountBalance(t *testing.T) {
	for _, test := range []struct {
		name    string
		settled bool
	}{{name: "pending"}, {name: "settled", settled: true}} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newUnstakeLuckyFixture(t, test.settled)
			l1SummaryBefore := fixture.l1.summary.Data[0].Amount.Clone()
			l2SummaryBefore := fixture.l2.summary.Data[0].Amount.Clone()
			assets, err := fixture.manager.channelAssetSummaryWithoutLucky(fixture.address, false)
			require.NoError(t, err)
			available := unstakeOrdinaryL1
			if test.settled {
				available += unstakeLuckyValue
			}
			require.EqualValues(t, available, summaryAssetAmount(t, assets, indexer.ASSET_PLAIN_SAT))
			require.EqualValues(t, unstakeStakeBalance, summaryAssetAmount(t, assets, fixture.stakeAsset.AssetName),
				"the account-based BRC20 summary must remain even without a BRC20 UTXO")
			l2Assets, err := fixture.manager.channelAssetSummaryWithoutLucky(fixture.address, true)
			require.NoError(t, err)
			require.EqualValues(t, unstakeOrdinaryL2, summaryAssetAmount(t, l2Assets, indexer.ASSET_PLAIN_SAT))
			require.Equal(t, l1SummaryBefore, &fixture.l1.summary.Data[0].Amount,
				"L1 filtering must not mutate the indexer's shared summary object")
			require.Equal(t, l2SummaryBefore, &fixture.l2.summary.Data[0].Amount,
				"L2 filtering must not mutate the indexer's shared summary object")
			require.Len(t, fixture.l1.outputs, 2, "fixture has Lucky and ordinary plain UTXOs, but no BRC20 UTXO")
		})
	}
}

func TestCheckUnstakeChannelAssetsRejectsLuckySourceReadFailures(t *testing.T) {
	fixture := newUnstakeLuckyFixture(t, false)
	delete(fixture.l1.raw, fixture.luckyL1TxID)
	_, err := fixture.manager.checkUnstakeChannelAssets(fixture.address,
		fixture.stakeAsset, indexer.NewDefaultDecimal(50))
	require.ErrorContains(t, err, "unknown raw transaction")
}

func summaryAssetAmount(t *testing.T, assets []*indexer.AssetInfo, name indexer.AssetName) int64 {
	t.Helper()
	for _, asset := range assets {
		if asset != nil && asset.Name == name {
			return asset.Amount.Int64()
		}
	}
	t.Fatalf("summary missing asset %s", name.String())
	return 0
}
