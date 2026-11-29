package wallet

import (
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/stretchr/testify/require"
)

func TestRGB11SatsNetSendUsesTickerForThisInvocation(t *testing.T) {
	name := indexer.AssetName{Protocol: "rgb11", Type: indexer.ASSET_TYPE_FT, Ticker: "send@b41f"}
	info := &indexer.TickerInfo{AssetName: name, Divisibility: 2}
	l2 := &currentSupplyIndexer{info: info}
	p := &Manager{wallet: &InternalWallet{}, l2IndexerClient: &IndexerRPCClientMgr{active: l2}}

	// The public wrapper still queries the ticker before checking the amount.
	_, err := p.SendAssetsV3_SatsNet("", name.String(), "0", 0, nil)
	require.EqualError(t, err, "invalid amt")
	require.Equal(t, 1, l2.reads)

	// A withdrawal-provided ticker gets the same checks, without a second read.
	_, err = p.sendAssetsV3WithTicker_SatsNet("", name.String(), "0", 0, nil, info)
	require.EqualError(t, err, "invalid amt")
	require.Equal(t, 1, l2.reads)

	mismatched := *info
	mismatched.AssetName.Ticker = "other@b41f"
	_, err = p.sendAssetsV3WithTicker_SatsNet("", name.String(), "0", 0, nil, &mismatched)
	require.EqualError(t, err, "can't get ticker "+name.String()+" info")
	require.Equal(t, 1, l2.reads)
}
