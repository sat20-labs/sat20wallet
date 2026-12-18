package wallet

import (
	"errors"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	sindexerwire "github.com/sat20-labs/satoshinet/indexer/rpcserver/wire"
	"github.com/stretchr/testify/require"
)

type channelFundingDisplayRPC struct {
	IndexerRPCClient
	summary                  *indexerwire.AssetSummary
	info                     *sindexerwire.MinerInfo
	infoErr                  error
	summaryReads, minerReads int
	utxoReads, minerChecks   int
}

func (r *channelFundingDisplayRPC) GetAssetSummaryWithAddress(string) *indexerwire.AssetSummary {
	r.summaryReads++
	return r.summary
}

func (r *channelFundingDisplayRPC) GetMinerInfo([]byte) (*sindexerwire.MinerInfo, error) {
	r.minerReads++
	return r.info, r.infoErr
}

func (r *channelFundingDisplayRPC) GetUtxosWithAddress(string) (map[string]*wire.TxOut, error) {
	r.utxoReads++
	return nil, nil
}

func (r *channelFundingDisplayRPC) IsMinerNode([]byte) (bool, error) {
	r.minerChecks++
	return false, nil
}

type fundingReviewPeer struct {
	*channelHeartbeatTestClient
	signer common.Wallet
	id     string
}

func (c *fundingReviewPeer) SendPingReq(req *wwire.PingReq) (*wwire.PingResp, error) {
	resp := &wwire.PingResp{PingResponse: &wwire.PingResponse{NextAction: "open", ActionParam: c.id}}
	raw, err := resp.ReviewMessage(req.Sig)
	if err != nil {
		return nil, err
	}
	resp.Sig, err = c.signer.SignMessage(raw)
	return resp, err
}

func TestChannelFundingOverviewOnlyOffersReviewBeforeEligibilityCheck(t *testing.T) {
	client := &channelHeartbeatTestClient{}
	m := newChannelHeartbeatTestManager(t, client)
	peer := m.wallet.Clone()
	peer.SetSubAccount(1)
	m.serverNode.Pubkey = peer.GetPaymentPubKey()
	m.status = &Status{}
	m.db = NewKVDB(t.TempDir())
	t.Cleanup(func() { _ = m.db.Close() })
	address, err := m.channelIDForWallet(m.wallet)
	require.NoError(t, err)
	m.serverNode.client = &fundingReviewPeer{client, peer, address}
	l1 := &channelFundingDisplayRPC{summary: &indexerwire.AssetSummary{}}
	l2 := &channelFundingDisplayRPC{infoErr: errMinerInfoNotFound}
	m.l1IndexerClient = &IndexerRPCClientMgr{active: l1}
	m.l2IndexerClient = &IndexerRPCClientMgr{active: l2}

	view, err := m.GetChannelOverview()
	require.NoError(t, err)
	require.Equal(t, address, view.Address)
	require.Equal(t, "unchecked", view.State)
	require.Equal(t, channelFundingReviewOpen, view.FundingAction)
	require.NotNil(t, view.AddressAssets)
	require.Equal(t, 1, l1.summaryReads)
	require.Equal(t, 1, l2.minerReads)
	require.Zero(t, l1.utxoReads)
	require.Zero(t, l2.minerChecks)

	l1.summary = &indexerwire.AssetSummary{Data: []*indexer.AssetInfo{
		{Name: indexer.ASSET_PLAIN_SAT, Amount: *indexer.NewDefaultDecimal(330)},
		{Name: indexer.AssetName{Type: "*"}, Amount: *indexer.NewDefaultDecimal(660)},
	}}
	view, err = m.GetChannelOverview()
	require.NoError(t, err)
	require.Equal(t, channelFundingReviewOpen, view.FundingAction)
	require.Len(t, view.AddressAssets, 1)
	require.Equal(t, "660", view.AddressAssets[0].Amount, "address total must not be counted twice")
	require.Zero(t, l1.utxoReads, "positive display totals do not invoke outpoint selection")

	preview, err := m.PreviewChannelFunding()
	require.NoError(t, err)
	require.Equal(t, "open", preview.State)
	require.Equal(t, channelFundingOpen, preview.FundingAction)
	require.Equal(t, 1, l1.utxoReads, "the explicit preview takes precedence over display rows")
	require.Equal(t, 1, l2.minerChecks, "the old execution-grade stake gate still runs on preview")

	l2.info, l2.infoErr = &sindexerwire.MinerInfo{MinerInfo: &sindexer.MinerInfo{
		ChannelAddr: address, AssetName: "ordx:f:stake", AssetAmt: "120",
	}}, nil
	view, err = m.GetChannelOverview()
	require.NoError(t, err)
	require.Equal(t, "staked", view.State)
	require.Equal(t, "120", view.StakeAmount)
	require.Empty(t, view.FundingAction)
	l2.infoErr = errors.New("not found") // A transport error is not an indexer absence.
	view, err = m.GetChannelOverview()
	require.NoError(t, err)
	require.Contains(t, view.DisplayError, "read stake state")
	require.Empty(t, view.FundingAction)
}
