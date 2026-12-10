//go:build pwa

package e2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/stretchr/testify/require"
)

type rgbAmmFixture struct {
	Asset    string `json:"asset"`
	Contract string `json:"contract"`
	STP      string `json:"stpURL"`
	Address  string `json:"address"`
	PkScript string `json:"pkScript"`
	BuySats  string `json:"buySats"`
	SellRGB  string `json:"sellRgb"`
}

// Reuse A0's live sats and both local nodes. B0 receives its RGB through
// its public Transcend Deposit before AMM can take priority. Setup then seeds the AMM;
// not a single tested Swap is constructed or broadcast here.
func prepareRGBAmmFixture(t *testing.T, network *realSatoshiNet, lp, trader *wallet.Manager,
	_ string, mine func(string, int)) rgbAmmFixture {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "AMM uses only the runner's real Regtest")
	require.NotNil(t, network)
	require.NotNil(t, network.Core)
	require.NotNil(t, network.Bootstrap)
	require.NotNil(t, mine)
	for _, node := range []*testHarness{network.Core, network.Bootstrap} {
		host, port, err := net.SplitHostPort(node.stpAddr)
		require.NoError(t, err)
		require.True(t, net.ParseIP(host).IsLoopback() && port != "", "AMM STP must be loopback")
	}
	for _, actor := range []*wallet.Manager{lp, trader} {
		require.NotNil(t, actor)
		require.NotNil(t, actor.GetWallet())
		require.Zero(t, actor.GetCurrentAccountId(), "use the fixture's original account-zero actors")
		attachRGB11RegtestWallet(t, actor, network)
		requireE2EAccountWrite(t, actor)
	}
	lpAddr, traderAddr := lp.GetWallet().GetAddress(), trader.GetWallet().GetAddress()
	require.NotEqual(t, lpAddr, traderAddr)
	for _, address := range []string{lpAddr, traderAddr} {
		require.True(t, strings.HasPrefix(address, "bcrt1"))
	}
	const issuedAmt, reserveRGB, reserveSats, buySats, sellRGB, feeRate = 150, 100, int64(10000), int64(2000), 5, int64(2)
	name := fundRGBMarketViaDeposit(t, network, lp, "MKTAMM", "Regtest RGB Market AMM", issuedAmt, feeRate, mine)
	key := name.String()
	for _, node := range []*testHarness{network.Core, network.Bootstrap} {
		rgbAmmEmptyIndex(t, node, traderAddr, key)
	}
	require.EqualValues(t, issuedAmt, rgbAmmAvailable(t, lp, lpAddr, key))

	amm := wallet.NewAmmContract()
	amm.AssetName, amm.AssetAmt, amm.SatValue = *name, strconv.Itoa(reserveRGB), reserveSats
	amm.K = strconv.FormatInt(int64(reserveRGB)*reserveSats, 10)
	deployFee, err := lp.QueryFeeForDeployContract(amm.TemplateName, amm.Content(), feeRate)
	require.NoError(t, err)
	plain := wallet.PLAIN_ASSET.String()
	seedNeed := reserveSats + wallet.INVOKE_FEE + 3*wallet.DEFAULT_FEE_SATSNET
	// The deploy payment and the optional activation self-payment each pay one L2 fee.
	lpNeed := seedNeed + deployFee + 2*wallet.DEFAULT_FEE_SATSNET
	tradeNeed := buySats + wallet.CalcSwapFee(buySats) + 3*wallet.DEFAULT_FEE_SATSNET
	gap := lpNeed - rgbAmmAvailable(t, lp, lpAddr, plain)
	if gap > 0 {
		require.GreaterOrEqual(t, rgbAmmAvailable(t, trader, traderAddr, plain), gap+tradeNeed+wallet.DEFAULT_FEE_SATSNET)
		tx, err := trader.SendAssets_SatsNet(lpAddr, plain, strconv.FormatInt(gap, 10), nil)
		require.NoError(t, err)
		require.NotNil(t, tx)
		waitRGB11RegtestL2Transaction(t, trader, network, tx.TxID())
	}
	require.GreaterOrEqual(t, rgbAmmAvailable(t, lp, lpAddr, plain), lpNeed)
	require.GreaterOrEqual(t, rgbAmmAvailable(t, trader, traderAddr, plain), tradeNeed)

	deploy, _, contract, err := lp.DeployContract_Remote(amm.TemplateName, amm.Content(), feeRate, false)
	require.NoError(t, err, "current Market Create cannot choose RGB; use its existing native deploy for setup")
	require.True(t, strings.HasSuffix(contract, "_"+key+"_amm.tc"))
	waitRGB11RegtestL2Transaction(t, lp, network, deploy)
	checkSeed := rgbAmmSeedGate(t, network, lp, lpAddr, contract, *name, seedNeed)
	require.GreaterOrEqual(t, rgbAmmAvailable(t, lp, lpAddr, plain), seedNeed, "real LP still needs its original seed amount and fee budget")
	require.EqualValues(t, issuedAmt, rgbAmmAvailable(t, lp, lpAddr, key), "the activation clock cannot consume any of the LP's RGB")

	inner, err := json.Marshal(wallet.AddLiqInvokeParam{
		OrderType: wallet.ORDERTYPE_ADDLIQUIDITY, AssetName: key, Amt: amm.AssetAmt, Value: reserveSats,
	})
	require.NoError(t, err)
	liquidity, err := json.Marshal(wallet.InvokeParam{Action: wallet.INVOKE_API_ADDLIQUIDITY, Param: string(inner)})
	require.NoError(t, err)
	checkSeed()
	seed, err := lp.InvokeContractV2_Satsnet(contract, string(liquidity), key, amm.AssetAmt, feeRate)
	require.NoError(t, err, "seed both real reserves; do not count this as PWA Add Liquidity acceptance")
	waitRGB11RegtestL2Transaction(t, lp, network, seed)
	for _, node := range []*testHarness{network.Core, network.Bootstrap} {
		rgbAmmReady(t, node, contract, *name, reserveRGB, reserveSats)
		rows, err := rgb11RegtestContractHistory(node, contract)
		require.NoError(t, err)
		require.Len(t, rows, 1, "the first test swap must be the first actual trade")
		row := rows[0]
		require.Equal(t, wallet.ORDERTYPE_ADDLIQUIDITY, row.OrderType)
		require.Equal(t, wallet.ITEM_STATUS_DEALT, row.Done)
		require.Equal(t, lpAddr, row.Address)
		require.Equal(t, key, row.AssetName)
		require.Empty(t, row.Reason)
		require.True(t, strings.HasPrefix(row.InUtxo, seed+":"))
	}
	a, l, err := trader.GetAssetAmountForJS_SatsNet(traderAddr, key)
	require.NoError(t, err, "the trader SDK must recognize the registered RGB")
	require.True(t, a == nil || a.IsZero())
	require.True(t, l == nil || l.IsZero())
	pkScript, err := wallet.GetPkScriptFromAddress(traderAddr)
	require.NoError(t, err)
	return rgbAmmFixture{Asset: key, Contract: contract, STP: "http://" + network.Core.stpAddr + "/regtest",
		Address: traderAddr, PkScript: hex.EncodeToString(pkScript),
		BuySats: strconv.FormatInt(buySats, 10), SellRGB: strconv.Itoa(sellRGB)}
}

// A newly deployed standalone AMM is ADJUSTING before initial liquidity.
// Its original invocation is still blocked until the native L2 Enable height.
func rgbAmmSeedGate(t *testing.T, network *realSatoshiNet, lp *wallet.Manager, lpAddr, contract string, asset indexer.AssetName, seedNeed int64) func() {
	t.Helper()
	type venue struct {
		wallet.ContractRuntimeBase
		Contract wallet.ContractBase
		RGB      *wallet.Decimal `json:"AssetAmtInPool"`
		Sats     int64           `json:"SatsValueInPool"`
	}
	peers := []*testHarness{network.Core, network.Bootstrap}
	clients := []*wallet.IndexerClient{sdkPWARegtestL2Indexer(t, peers[0]), sdkPWARegtestL2Indexer(t, peers[1])}
	type seedEvidence struct {
		tip                  *posPWASnapshot
		enable, enableL1     int
		enableTx, enableHash string
		enableHeight         int64
		active, quiet        bool
	}
	observe := func() *seedEvidence {
		_, height, err := network.Bootstrap.Client.GetBestBlock()
		if err != nil || height <= 0 {
			return nil
		}
		tip, err := readSDKPWARegtestSatoshiNetSnapshot(network, height)
		if err != nil || tip.Height != height || len(tip.Nodes) != len(peers) {
			return nil
		}
		for _, cursor := range tip.Nodes {
			if cursor.Height != tip.Height || cursor.Hash != tip.Hash || cursor.APIHeight != tip.Height {
				return nil
			}
		}
		var views [2]venue
		for i, node := range peers {
			raw, err := rgb11RegtestContractRead(node, "/info/contract/"+contract)
			r := &views[i]
			if err != nil || json.Unmarshal(raw, r) != nil || r.Contract.TemplateName != wallet.TEMPLATE_CONTRACT_AMM ||
				r.Contract.AssetName != asset || r.Contract.StartBlock != 0 || r.CurrBlock != int(height) ||
				r.Status != wallet.CONTRACT_STATUS_ADJUSTING || r.Sats != 0 || (r.RGB != nil && !r.RGB.IsZero()) ||
				r.EnableBlock <= 0 || r.EnableBlock == wallet.INIT_ENABLE_BLOCK || len(r.EnableTxId) != 64 {
				return nil
			}
		}
		a, b := views[0], views[1]
		if a.EnableBlock != b.EnableBlock || a.EnableBlockL1 != b.EnableBlockL1 || a.EnableTxId != b.EnableTxId {
			return nil
		}
		// Even an already-active AMM must prove the original signed ENABLE.
		var enableHeight int64
		var enableHash string
		for i, node := range peers {
			receipt, err := clients[i].GetTxInfo(a.EnableTxId)
			if err != nil || receipt == nil || receipt.TxID != a.EnableTxId || receipt.Confirmations == 0 ||
				receipt.BlockHeight <= 0 || receipt.BlockHeight > int64(height) || receipt.BlockHeight > int64(a.EnableBlock) {
				return nil
			}
			hash, err := node.Client.GetBlockHash(receipt.BlockHeight)
			if err != nil || (i != 0 && (receipt.BlockHeight != enableHeight || hash.String() != enableHash)) {
				return nil
			}
			block, err := node.Client.GetBlock(hash)
			if err != nil || block.BlockHash() != *hash {
				return nil
			}
			matches := 0
			for _, tx := range block.Transactions {
				if tx.TxID() == a.EnableTxId {
					if !rgbLaunchEnable(tx, contract, network.Core.nodePubKey, a.EnableBlockL1, a.EnableBlock) {
						return nil
					}
					matches++
				}
			}
			if matches != 1 {
				return nil
			}
			enableHeight, enableHash = receipt.BlockHeight, hash.String()
		}
		quiet := len(tip.MempoolTxIDs) == 0
		for _, node := range peers {
			rows, err := rgb11RegtestContractHistory(node, contract)
			head, h, headErr := node.Client.GetBestBlock()
			if err != nil || len(rows) != 0 || headErr != nil || h != height || head.String() != tip.Hash {
				return nil
			}
			pool, poolErr := node.Client.GetRawMempool()
			if poolErr != nil {
				return nil
			}
			quiet = quiet && len(pool) == 0
		}
		return &seedEvidence{tip: tip, enable: a.EnableBlock, enableL1: a.EnableBlockL1, enableTx: a.EnableTxId,
			enableHeight: enableHeight, enableHash: enableHash, active: a.IsActive_SatsNet() && b.IsActive_SatsNet(), quiet: quiet}
	}
	var initial *seedEvidence
	require.Eventually(t, func() bool {
		got := observe()
		if got == nil || !got.active && (got.enable != int(got.tip.Height)+1 || !got.quiet) {
			return false
		}
		initial = got
		return true
	}, rpcReadyTimeout, 250*time.Millisecond, "exact AMM deployment did not reach matching ADJUSTING/Enable state on both local nodes")
	// Every post-observation check uses one deadline, including the last
	// read immediately before the original AddLiquidity transaction.
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	t.Cleanup(cancel)
	var proof rgbLaunchClockEvidence
	clocked := false
	sameActive := func() (ok, wrongChild bool) {
		if ctx.Err() != nil {
			return false, false
		}
		got := observe()
		if got == nil || !got.active || got.enable != initial.enable || got.enableL1 != initial.enableL1 ||
			got.enableTx != initial.enableTx || got.enableHeight != initial.enableHeight || got.enableHash != initial.enableHash ||
			(clocked && !got.quiet) {
			return false, false
		}
		for _, node := range peers {
			parent, err := node.Client.GetBlockHash(int64(initial.tip.Height))
			if err != nil || parent.String() != initial.tip.Hash {
				return false, false
			}
			if clocked {
				child, err := node.Client.GetBlockHash(int64(proof.height))
				if err != nil {
					return false, false
				}
				if child.String() != proof.hash {
					return false, true
				}
			}
		}
		return ctx.Err() == nil, false
	}
	checkSeed := func() {
		defer cancel()
		ok, wrongChild := sameActive()
		require.False(t, wrongChild, "the previously certified activation clock child is no longer canonical")
		require.NoError(t, ctx.Err(), "original AMM activation gate expired before seeding")
		require.True(t, ok, "same signed Enable and certified child must still qualify immediately before seeding")
	}
	if initial.active {
		return checkSeed
	} // Natural activation makes no payment.

	// The existing Launch clock on B0 returns the main output to B0,
	// but the fee must leave the original seed budget intact.
	const clockAmount = int64(1000)
	plain := wallet.PLAIN_ASSET.String()
	require.GreaterOrEqual(t, rgbAmmAvailable(t, lp, lpAddr, plain),
		max(clockAmount+wallet.DEFAULT_FEE_SATSNET, seedNeed+wallet.DEFAULT_FEE_SATSNET),
		"LP cannot fund the single ordinary activation clock without using its original seed budget")
	pacer := &rgbLaunchPacer{network: network, clock: lp, peers: [2]*testHarness{network.Core, network.Bootstrap}, clockEvidence: &proof}
	var err error
	clocked, err = pacer.clockOne(ctx, initial.tip)
	require.NoError(t, err, "single ordinary LP self-payment must not be retried: %s", pacer.endReason)
	if clocked {
		require.Equal(t, int32(initial.enable), proof.height, "the certified child must be the exact Enable height")
		require.Len(t, proof.hash, 64)
		require.Len(t, proof.txID, 64)
	}

	// A false/nil means no submission occurred. In either branch this wait
	// is read-only; a replaced canonical child cannot satisfy it.
	deadline, _ := ctx.Deadline()
	remaining := time.Until(deadline)
	require.Positive(t, remaining, "original AMM activation wait expired")
	var wrongChild bool
	require.Eventually(t, func() bool {
		var ok bool
		ok, wrongChild = sameActive()
		return ok || wrongChild
	}, remaining, 250*time.Millisecond, "same signed AMM Enable must be active on the original canonical branch before seeding")
	require.False(t, wrongChild, "the previously certified activation clock child is no longer canonical")
	require.NoError(t, ctx.Err(), "original AMM activation gate expired")
	return checkSeed
}

func rgbAmmAvailable(t *testing.T, actor *wallet.Manager, address, asset string) int64 {
	t.Helper()
	available, _, err := actor.GetAssetAmountForJS_SatsNet(address, asset)
	require.NoError(t, err)
	require.NotNil(t, available, "funded balances must never be inferred from nil")
	return available.Int64()
}

func rgbAmmEmptyIndex(t *testing.T, node *testHarness, addr, asset string) {
	t.Helper()
	base, err := node.IndexerURL("regtest")
	require.NoError(t, err)
	var resp struct {
		Code  *int              `json:"code"`
		Start *int64            `json:"start"`
		Total *uint64           `json:"total"`
		Data  []json.RawMessage `json:"data"`
	}
	require.NoError(t, posPWAReadJSON(base+"/v3/address/asset/"+url.PathEscape(addr)+"/"+url.PathEscape(asset), &resp))
	require.NotNil(t, resp.Code)
	require.Zero(t, *resp.Code)
	require.NotNil(t, resp.Start)
	require.Zero(t, *resp.Start)
	require.NotNil(t, resp.Total)
	require.Zero(t, *resp.Total)
	require.NotNil(t, resp.Data)
	require.Empty(t, resp.Data, "the independent trader has no existing outpoint of the fixture RGB")
}

func rgbAmmReady(t *testing.T, node *testHarness, contract string, asset indexer.AssetName, rgb, sats int64) {
	t.Helper()
	base := "http://" + node.stpAddr + "/regtest"
	query := url.Values{"asset": {asset.String()}, "url": {contract}}
	require.Eventually(t, func() bool {
		var detail struct {
			Code int `json:"code"`
			Data struct {
				Contract string            `json:"contractURL"`
				Asset    indexer.AssetName `json:"assetName"`
				Status   int               `json:"status"`
				RGB      *wallet.Decimal   `json:"AssetAmtInPool"`
				Sats     int64             `json:"SatsValueInPool"`
				Trades   int64             `json:"TotalDealCount"`
			} `json:"data"`
		}
		err := posPWAReadJSON(base+"/info/market/amm/detail?"+query.Encode(), &detail)
		r := detail.Data
		return err == nil && detail.Code == 0 && r.Contract == contract && r.Asset == asset &&
			r.Status == wallet.CONTRACT_STATUS_READY && r.RGB != nil && r.RGB.String() == strconv.FormatInt(rgb, 10) &&
			r.Sats == sats && r.Trades == 0
	}, rpcReadyTimeout, 250*time.Millisecond, fmt.Sprintf("same-chain AMM must start ACTIVE with %d RGB and %d sats", rgb, sats))
}
