//go:build pwa

package e2e

import (
	"encoding/json"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/stretchr/testify/require"
)

type rgbLimitFixture struct {
	Asset    string `json:"asset"`
	Contract string `json:"contract"`
	Amount   string `json:"amount"`
	Price    string `json:"unitPrice"`
	STP      string `json:"stpURL"`
	Seller   string `json:"sellerAddress"`
	Buyer    string `json:"buyerAddress"`
}

// Setup only for the opt-in Market leaf. Fund B0 with its normal public
// Transcend Deposit before creating the trade venue. Keep the caller's
// private-channel argument unneeded by this public setup.
// The test's orders, approvals, matching, and payout are never made here.
func prepareRGBLimitFixture(t *testing.T, net *realSatoshiNet, seller, buyer *wallet.Manager,
	_ string, mine func(string, int)) rgbLimitFixture {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "Market funding uses only the runner-owned chains")
	require.NotNil(t, net)
	require.NotNil(t, net.Core)
	require.NotNil(t, net.Bootstrap)
	require.NotNil(t, mine)

	coreSTP := rgbLimitSTP(t, net.Core)
	rgbLimitSTP(t, net.Bootstrap)
	for _, actor := range []*wallet.Manager{seller, buyer} {
		require.NotNil(t, actor)
		require.NotNil(t, actor.GetWallet())
		require.Zero(t, actor.GetCurrentAccountId(), "reuse the fixed ordinary-1/2 account-zero actors")
		attachRGB11RegtestWallet(t, actor, net)
		requireE2EAccountWrite(t, actor)
	}
	sellerAddr, buyerAddr := seller.GetWallet().GetAddress(), buyer.GetWallet().GetAddress()
	require.NotEqual(t, sellerAddr, buyerAddr)
	for _, addr := range []string{sellerAddr, buyerAddr} {
		require.True(t, strings.HasPrefix(addr, "bcrt1"), "expected a Regtest actor")
	}
	const issuedAmt, tradeAmt, price, feeRate = 80, 20, 100, int64(2)
	const gross = int64(tradeAmt * price)
	buyFee := wallet.CalcSwapFee(gross)
	plain := wallet.PLAIN_ASSET.String()
	buyerRequired := gross + buyFee + wallet.DEFAULT_FEE_SATSNET
	require.GreaterOrEqual(t, rgbLimitAvailable(t, buyer, buyerAddr, plain),
		buyerRequired, "existing buyer funds must cover the reviewed order and its fees")
	name := fundRGBMarketViaDeposit(t, net, seller, "MKTLIMIT", "Regtest RGB Market Limit", issuedAmt, feeRate, mine)
	require.EqualValues(t, issuedAmt, rgbLimitAvailable(t, seller, sellerAddr, name.String()))
	rgbLimitEmpty(t, net, buyer, buyerAddr, name.String())

	swap := wallet.NewSwapContract()
	swap.AssetName = *name
	deployFee, err := seller.QueryFeeForDeployContract(swap.TemplateName, swap.Content(), feeRate)
	require.NoError(t, err)
	require.GreaterOrEqual(t, rgbLimitAvailable(t, seller, sellerAddr, plain),
		deployFee+2*wallet.DEFAULT_FEE_SATSNET+wallet.SWAP_INVOKE_FEE,
		"existing seller funds must cover setup deployment and leave the real Sell order's fees")
	deploy, _, contract, err := seller.DeployContract_Remote(swap.TemplateName, swap.Content(), feeRate, false)
	require.NoError(t, err, "prepare the actual swap.tc; RGB creation is not an existing Market page action")
	require.True(t, strings.HasSuffix(contract, "_"+name.String()+"_swap.tc"))
	waitRGB11RegtestL2Transaction(t, seller, net, deploy)
	rgbLimitAwaitStart(t, net, buyer, *name, contract, buyerRequired)
	require.GreaterOrEqual(t, rgbLimitAvailable(t, buyer, buyerAddr, plain), buyerRequired,
		"the browser Buy still needs its original spendable balance after optional clock setup")
	for _, node := range []*testHarness{net.Core, net.Bootstrap} {
		require.Eventually(t, func() bool {
			var status wallet.ContractRuntimeBase
			raw, err := rgb11RegtestContractRead(node, "/info/contract/"+contract)
			return err == nil && json.Unmarshal(raw, &status) == nil && status.IsActive_SatsNet()
		}, rpcReadyTimeout, 250*time.Millisecond, "each actual STP node must see the deployed market as L2-active")
		orders, err := rgb11RegtestContractHistory(node, contract)
		require.NoError(t, err)
		require.Empty(t, orders, "the browser must place the fresh contract's first real orders")
	}
	rgbLimitMarketRead(t, coreSTP, contract, *name)
	return rgbLimitFixture{
		Asset: name.String(), Contract: contract, Amount: strconv.Itoa(tradeAmt), Price: strconv.Itoa(price),
		STP: coreSTP, Seller: sellerAddr, Buyer: buyerAddr,
	}
}

// Only this test may advance a legitimately scheduled empty swap. The self-send
// is not a contract invocation and precedes both browser trading baselines.
func rgbLimitAwaitStart(t *testing.T, network *realSatoshiNet, buyer *wallet.Manager,
	asset indexer.AssetName, contract string, buyerRequired int64) {
	t.Helper()
	type runtime struct {
		wallet.ContractRuntimeBase
		Contract wallet.ContractBase
		PoolRGB  json.RawMessage `json:"AssetAmtInPool"`
		PoolSats *int64          `json:"SatsValueInPool"`
	}
	type observed struct {
		tip    int32
		hash   string
		enable int
		txid   string
		active bool
	}
	peers := []*testHarness{network.Core, network.Bootstrap}
	indexes := []*wallet.IndexerClient{sdkPWARegtestL2Indexer(t, peers[0]), sdkPWARegtestL2Indexer(t, peers[1])}
	read := func() (observed, bool) {
		var result observed
		_, height, err := network.Bootstrap.Client.GetBestBlock()
		if err != nil || height <= 0 {
			return result, false
		}
		snap, err := readSDKPWARegtestSatoshiNetSnapshot(network, height)
		if err != nil || snap.Height != height || len(snap.Nodes) != len(peers) {
			return result, false
		}
		for _, state := range snap.Nodes {
			if state.Height != height || state.APIHeight != height || state.Hash != snap.Hash {
				return result, false
			}
		}
		result.tip, result.hash = height, snap.Hash
		var enableHeight int64
		var enableHash string
		for i, node := range peers {
			raw, err := rgb11RegtestContractRead(node, "/info/contract/"+contract)
			var r runtime
			var pool *wallet.Decimal
			if err != nil || json.Unmarshal(raw, &r) != nil ||
				r.Contract.TemplateName != wallet.TEMPLATE_CONTRACT_SWAP || r.Contract.AssetName != asset ||
				r.Contract.StartBlock != 0 || r.Contract.EndBlock != 0 || r.Status != wallet.CONTRACT_STATUS_READY ||
				r.CurrBlock != int(height) || r.PoolSats == nil || *r.PoolSats != 0 ||
				json.Unmarshal(r.PoolRGB, &pool) != nil || (pool != nil && !pool.IsZero()) ||
				r.EnableBlock <= 0 || r.EnableBlock == wallet.INIT_ENABLE_BLOCK || len(r.EnableTxId) != 64 {
				return result, false
			}
			active := r.IsActive_SatsNet()
			if i == 0 {
				result.enable, result.txid, result.active = r.EnableBlock, r.EnableTxId, active
			} else if r.EnableBlock != result.enable || r.EnableTxId != result.txid || active != result.active {
				return result, false
			}
			confirmed, err := indexes[i].GetTxInfo(result.txid)
			if err != nil || confirmed == nil || confirmed.TxID != result.txid || confirmed.Confirmations == 0 ||
				confirmed.BlockHeight <= 0 || confirmed.BlockHeight > int64(height) {
				return result, false
			}
			hash, err := node.Client.GetBlockHash(confirmed.BlockHeight)
			if err != nil {
				return result, false
			}
			block, err := node.Client.GetBlock(hash)
			if err != nil || block.BlockHash() != *hash {
				return result, false
			}
			found := false
			for _, tx := range block.Transactions {
				found = found || tx.TxID() == result.txid
			}
			if !found {
				return result, false
			}
			if i == 0 {
				enableHeight, enableHash = confirmed.BlockHeight, hash.String()
			} else if confirmed.BlockHeight != enableHeight || hash.String() != enableHash {
				return result, false
			}
		}
		if result.active {
			return result, true
		}
		if result.enable != int(result.tip)+1 || len(snap.MempoolTxIDs) != 0 {
			return result, false
		}
		pending, err := network.Core.Client.GetRawMempool()
		return result, err == nil && len(pending) == 0
	}
	var gate observed
	wait := func() {
		t.Helper()
		require.Eventually(t, func() bool {
			current, ok := read()
			if ok {
				gate = current
			}
			return ok
		}, rpcReadyTimeout, 250*time.Millisecond, "both READY empty swap runtimes must agree with their canonical indexed tip and enable receipt, already active or exactly one quiet block away")
	}
	wait()
	if gate.active {
		return
	}
	before := gate
	for _, node := range peers {
		orders, err := rgb11RegtestContractHistory(node, contract)
		require.NoError(t, err)
		require.Empty(t, orders, "clock setup may precede only the first browser order")
	}
	const amount = int64(1000)
	addr := buyer.GetWallet().GetAddress()
	plain := wallet.PLAIN_ASSET.String()
	require.GreaterOrEqual(t, rgbLimitAvailable(t, buyer, addr, plain),
		max(buyerRequired+wallet.DEFAULT_FEE_SATSNET, amount+wallet.DEFAULT_FEE_SATSNET),
		"the existing A0 must afford the plain self-send and retain the original browser buy budget")
	script, err := wallet.GetPkScriptFromAddress_SatsNet(addr)
	require.NoError(t, err)
	parent := blockAtHeight(t, network.Bootstrap, before.tip)
	parentHash := parent.BlockHash()
	require.Equal(t, before.hash, parentHash.String())

	wait() // Keep the last chain, runtime and mempool reads immediately before the one send.
	if gate.active {
		return
	}
	require.Equal(t, before, gate, "do not send after the agreed activation frontier changes")
	checkTip := func() {
		t.Helper()
		for _, node := range peers {
			hash, height, err := node.Client.GetBestBlock()
			require.NoError(t, err)
			require.Equal(t, before.tip, height, "%s tip advanced; do not send", node.role)
			require.Equal(t, parentHash, *hash, "%s tip changed branch; do not send", node.role)
		}
	}
	// RPC reads across peers are not atomic. Bracket the two mempool reads
	// and require an uncontaminated next block for evidence after the send.
	checkTip()
	for _, node := range peers {
		pending, err := node.Client.GetRawMempool()
		require.NoError(t, err)
		require.Empty(t, pending, "%s mempool is no longer empty; do not send", node.role)
	}
	checkTip()
	stamp := time.Now()
	tx, err := buyer.SendAssets_SatsNet(addr, plain, strconv.FormatInt(amount, 10), nil)
	require.NoError(t, err, "one ordinary A0 self-payment; do not retry even if the result is unknown")
	require.NotNil(t, tx)
	require.NotEmpty(t, tx.TxOut)
	require.Equal(t, script, tx.TxOut[0].PkScript)
	require.Equal(t, amount, tx.TxOut[0].Value)
	require.Empty(t, tx.TxOut[0].Assets)
	txid := tx.TxID()
	hash, height, _, _ := waitForScheduledSatsNetTx(t, network, txid, stamp, before.tip, &parentHash, parent.Header.Timestamp)
	require.EqualValues(t, before.enable, height, "only the negotiated next canonical block may contain the clock transaction")
	for _, node := range peers {
		block := blockAtHeight(t, node, height)
		require.Equal(t, hash, block.BlockHash().String())
		require.Equal(t, parentHash, block.Header.PrevBlock)
		require.Len(t, block.Transactions, 2, "%s next block must contain only its coinbase and this clock transaction", node.role)
		require.True(t, blockchain.IsCoinBaseTx(block.Transactions[0]), "%s first transaction must be coinbase", node.role)
		require.Equal(t, txid, block.Transactions[1].TxID(), "%s second transaction must be the exact A0 self-payment", node.role)
	}
	t.Logf("Limit fixture clock only: enable_txid=%s self_txid=%s height=%d hash=%s (not a Market order)", before.txid, txid, height, hash)
}

func rgbLimitSTP(t *testing.T, node *testHarness) string {
	t.Helper()
	host, port, err := net.SplitHostPort(node.stpAddr)
	require.NoError(t, err)
	require.True(t, net.ParseIP(host).IsLoopback() && port != "", "fixture STP must be loopback")
	return (&url.URL{Scheme: "http", Host: node.stpAddr, Path: "/regtest"}).String()
}

func rgbLimitAvailable(t *testing.T, actor *wallet.Manager, address, asset string) int64 {
	t.Helper()
	available, _, err := actor.GetAssetAmountForJS_SatsNet(address, asset)
	require.NoError(t, err, "read actual spendable L2 fixture balance")
	require.NotNil(t, available)
	return available.Int64()
}

// Only the intentionally empty buyer baseline has a nil SDK balance.
// Confirm the same chain and exact asset/address over the existing indexer
// endpoint: the SDK's UTXO helper also returns nil on a failed HTTP read.
func rgbLimitEmpty(t *testing.T, net *realSatoshiNet, buyer *wallet.Manager, addr, asset string) {
	t.Helper()
	for _, node := range []*testHarness{net.Core, net.Bootstrap} {
		base, err := node.IndexerURL("regtest")
		require.NoError(t, err)
		path := base + "/v3/address/asset/" + url.PathEscape(addr) + "/" + url.PathEscape(asset)
		var result struct {
			Code  *int              `json:"code"`
			Start *int64            `json:"start"`
			Total *uint64           `json:"total"`
			Data  []json.RawMessage `json:"data"`
		}
		require.NoError(t, posPWAReadJSON(path, &result))
		require.NotNil(t, result.Code)
		require.Zero(t, *result.Code, "the indexer must acknowledge the exact buyer/asset query")
		require.NotNil(t, result.Start)
		require.Zero(t, *result.Start)
		require.NotNil(t, result.Total)
		require.Zero(t, *result.Total)
		require.NotNil(t, result.Data)
		require.Empty(t, result.Data, "the buyer must have no indexed RGB outpoints")
	}
	available, locked, err := buyer.GetAssetAmountForJS_SatsNet(addr, asset)
	require.NoError(t, err, "the buyer SDK must also recognize the exact RGB asset")
	require.True(t, available == nil || available.IsZero(), "buyer has available units before the order")
	require.True(t, locked == nil || locked.IsZero(), "buyer has locked units before the order")
}

func rgbLimitMarketRead(t *testing.T, stp, contract string, asset indexer.AssetName) {
	t.Helper()
	type marketRow struct {
		Contract string            `json:"contractURL"`
		Asset    indexer.AssetName `json:"assetName"`
		Status   int               `json:"status"`
	}
	var list struct {
		Code int         `json:"code"`
		Data []marketRow `json:"data"`
	}
	require.NoError(t, posPWAReadJSON(stp+"/info/market/swap", &list))
	require.Zero(t, list.Code)
	var matches int
	for _, row := range list.Data {
		if row.Contract == contract {
			matches++
			require.Equal(t, asset, row.Asset)
			require.Equal(t, wallet.CONTRACT_STATUS_READY, row.Status)
		}
	}
	require.Equal(t, 1, matches, "the actual Market must list this exact RGB pair")
	var detail struct {
		Code int       `json:"code"`
		Data marketRow `json:"data"`
	}
	query := url.Values{"asset": {asset.String()}, "url": {contract}}
	require.NoError(t, posPWAReadJSON(stp+"/info/market/swap/detail?"+query.Encode(), &detail))
	require.Zero(t, detail.Code)
	require.Equal(t, marketRow{Contract: contract, Asset: asset, Status: wallet.CONTRACT_STATUS_READY}, detail.Data)
}
