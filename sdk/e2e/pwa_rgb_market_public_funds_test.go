//go:build pwa

package e2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	btcwire "github.com/btcsuite/btcd/wire"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rgbMarketBridge struct {
	wallet.ContractRuntimeBase
	Contract struct {
		Template string            `json:"contractType"`
		Asset    indexer.AssetName `json:"assetName"`
	} `json:"Contract"`
}

// This is the successful public-Deposit funding path, not the test's trade.
// The separate private channel witness/Unlock path is not used here and
// its failure remains part of the original private-channel test evidence.
func fundRGBMarketViaDeposit(t *testing.T, network *realSatoshiNet, seller *wallet.Manager,
	ticker, title string, amount, feeRate int64, mine func(string, int)) *indexer.AssetName {
	t.Helper()
	return runRGBPublicDeposit(t, network, seller, ticker, title, amount, feeRate, mine, nil)
}

func runRGBPublicDeposit(t *testing.T, network *realSatoshiNet, seller *wallet.Manager,
	ticker, title string, amount, feeRate int64, mine func(string, int), native *nativeRGBDepositProbe) *indexer.AssetName {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.NotNil(t, network)
	require.NotNil(t, network.Core)
	require.NotNil(t, network.Bootstrap)
	require.NotNil(t, mine)
	requireE2EAccountWrite(t, seller)
	addr := seller.GetWallet().GetAddress()
	require.True(t, strings.HasPrefix(addr, "bcrt1"))
	require.Equal(t, addr, wallet.PublicKeyToP2TRAddress_SatsNet(seller.GetWallet().GetPubKey()))
	const issuedSupply = 1000 // Same witness issue shape as the public PWA round-trip.
	require.Greater(t, amount, int64(0))
	require.Less(t, amount, int64(issuedSupply))
	issued, err := seller.IssueRGB11Asset(t.Context(), wallet.RGB11IssueRequest{
		Schema: "NIA", Ticker: ticker, Name: title, Precision: 0,
		Amounts: []uint64{issuedSupply}, MinConfirmations: 1,
	})
	require.NoError(t, err, "create the fixture's actual public-deposit RGB carrier")
	require.NotNil(t, issued)
	require.Len(t, issued.OutPoints, 1)
	name := &issued.AssetName
	require.Equal(t, "rgb11", name.Protocol)
	require.Equal(t, "f", name.Type)
	key := name.String()
	if native != nil {
		native.checkIssue(t, seller, issued)
	}
	current, err := seller.GetCrossLayerContractURL(key)
	require.NoError(t, err)
	require.Empty(t, current, "do not reuse or switch any market route for the fresh asset")

	quote, err := seller.QuoteAssetMarket(key, feeRate)
	require.NoError(t, err)
	require.NotNil(t, quote)
	require.Positive(t, quote.ServiceFee)
	require.Equal(t, quote.ServiceFee+quote.NetworkFee, quote.TotalFee)
	white, _, err := seller.GetAssetAmountForJS_SatsNet(addr, wallet.PLAIN_ASSET.String())
	require.NoError(t, err)
	require.NotNil(t, white)
	require.GreaterOrEqual(t, white.Int64(), quote.TotalFee, "existing seller sats must fund the reviewed Transcend quote")
	payment, err := seller.DeployAssetMarket(key, feeRate, quote.ServiceFee)
	require.NoError(t, err, "deploy the public Transcend using its exact service quote")
	waitRGB11RegtestL2Transaction(t, seller, network, payment)

	var bridge string
	require.Eventually(t, func() bool {
		url, err := seller.GetCrossLayerContractURL(key)
		if err != nil || !strings.HasSuffix(url, "_"+key+"_transcend.tc") {
			return false
		}
		bridge = url
		return true
	}, rpcReadyTimeout, 250*time.Millisecond, "the fresh asset must select its own Transcend route before an AMM can exist")
	canonical, err := seller.RGB11ChainAsset(name, false)
	require.NoError(t, err, "read back registration made by the existing deployment workflow")
	require.NotNil(t, canonical)
	require.Equal(t, *name, *canonical)
	if native != nil {
		native.checkReg(t, seller, issued)
	}
	peers := []*testHarness{network.Core, network.Bootstrap}
	read := func(node *testHarness) (rgbMarketBridge, bool) {
		var status rgbMarketBridge
		raw, err := rgb11RegtestContractRead(node, "/info/contract/"+bridge)
		if err != nil || json.Unmarshal(raw, &status) != nil {
			return status, false
		}
		return status, true
	}

	// Reproduce the same actual L1-then-L2 activation as the successful
	// public browser case. Requiring L2 active before its Deposit Anchor
	// would wait for a genuine future block on a transaction-gated chain.
	var enable, enableL2 int
	var enabledBy string
	require.Eventually(t, func() bool {
		status, ok := read(network.Core)
		if !ok || status.Contract.Template != wallet.TEMPLATE_CONTRACT_TRANSCEND ||
			status.Contract.Asset != *name || status.EnableBlockL1 <= 0 ||
			status.EnableBlockL1 == wallet.INIT_ENABLE_BLOCK || len(status.EnableTxId) != 64 ||
			status.EnableBlock <= 0 || status.EnableBlock == wallet.INIT_ENABLE_BLOCK {
			return false
		}
		enable, enableL2, enabledBy = status.EnableBlockL1, status.EnableBlock, status.EnableTxId
		return true
	}, rpcReadyTimeout, 250*time.Millisecond, "Transcend deployment must advertise the original L1 enable transaction")
	miner := seller.GetWallet().GetAddressByIndex(1)
	var pending []string
	readPool := func() {
		t.Helper()
		if native != nil {
			require.NoError(t, native.core.call("getrawmempool", nil, &pending))
			return
		}
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pending))
	}
	emptyBlock := func() {
		t.Helper()
		if native != nil {
			var block struct{ Hash string }
			require.NoError(t, native.core.call("generateblock", []any{miner, []string{}}, &block))
			require.Len(t, block.Hash, 64)
			return
		}
		rgbMarketEmptyBlock(t, miner)
	}
	readPool()
	require.Empty(t, pending, "the activation block must not confirm unrelated L1 transactions")
	emptyBlock()
	require.Eventually(t, func() bool {
		for _, node := range peers {
			status, ok := read(node)
			if !ok || !status.IsActive() || status.EnableBlockL1 != enable || status.EnableTxId != enabledBy ||
				status.EnableBlock != enableL2 ||
				status.Contract.Template != wallet.TEMPLATE_CONTRACT_TRANSCEND || status.Contract.Asset != *name {
				return false
			}
		}
		return true
	}, rpcReadyTimeout, 250*time.Millisecond, "both peers must agree on the exact L1-active Transcend and its scheduled L2 enable height")
	selected, err := seller.GetCrossLayerContractURL(key)
	require.NoError(t, err)
	require.Equal(t, bridge, selected, "the earlier Transcend route must still be selected at deposit time")

	_, before, err := network.Bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	quantity := strconv.FormatInt(amount, 10)
	if native != nil {
		// Match the browser's pre-Deposit successful address summary.
		balance := seller.GetIndexerRPCClient_SatsNet().GetAssetSummaryWithAddress(addr)
		require.NotNil(t, balance, "an unavailable L2 summary cannot certify a zero starting balance")
		plain := false
		for _, row := range balance.Data {
			require.NotNil(t, row)
			if row.Name == *name {
				require.True(t, row.Amount.IsZero(), "the fresh asset must have no L2 allocation before Deposit")
			}
			if row.Name.Protocol == "" && row.Name.Type == "*" {
				plain = true
			}
		}
		require.True(t, plain, "the actual funded sender must have a complete L2 summary")
		readPool()
		require.Empty(t, pending, "start public Deposit with an empty BTC mempool")
	}
	funding, err := seller.DepositWithContract(addr, key, quantity, feeRate)
	require.NoError(t, err, "use the ordinary B0 public Deposit, never private Unlock or evidence repair")
	require.Len(t, funding, 64)
	readPool()
	require.Equal(t, []string{funding}, pending, "only the exact reviewed public deposit may be in the real Bitcoin mempool")
	var btc *btcwire.MsgTx
	if native != nil {
		native.confirmL1(t, seller, funding)
		btc = nativeIfaceRawL1(t, native.nativeIfaceChain, funding)
	} else {
		confirmRGB11RegtestL1Tx(t, seller, funding, miner, mine)
		rawTx := strings.TrimSpace(string(realRegtestBitcoinCLI(t, "getrawtransaction", funding, "false")))
		btc, err = wallet.DecodeMsgTx(rawTx)
		require.NoError(t, err)
	}
	point := funding + ":1" // The original RGB deposit's signed carrier outpoint.
	require.Equal(t, funding, btc.TxID())
	require.Greater(t, len(btc.TxOut), 1)
	require.EqualValues(t, 330, btc.TxOut[1].Value, "the actual Bitcoin RGB carrier keeps the original 330 sats")

	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	require.NoError(t, waitRGBPeerDeposit(ctx, network, bridge, point))
	emptyBlock() // Same post-ACK coinbase-only pacing as the browser controller.
	var anchor posPWAAnchorEvidence
	require.Eventually(t, func() bool {
		snapshot, err := readSDKPWARegtestSatoshiNetSnapshot(network, before)
		if err != nil || len(snapshot.Nodes) != 2 {
			return false
		}
		for _, node := range snapshot.Nodes {
			if node.Height != snapshot.Height || node.Hash != snapshot.Hash || node.APIHeight != snapshot.Height {
				return false
			}
		}
		matches := 0
		for _, candidate := range snapshot.Anchors {
			if candidate.FundingOutpoint == point {
				matches++
				anchor = candidate
			}
		}
		return matches == 1
	}, 3*time.Minute, 250*time.Millisecond, "the exact native-proof deposit must Anchor on the same two indexed L2 nodes")
	require.True(t, anchor.NativeProof)
	require.Zero(t, anchor.Value, "original RGB Anchor carries no plain sats")
	script, err := wallet.GetPkScriptFromAddress_SatsNet(addr)
	require.NoError(t, err)
	matched := 0
	for _, out := range anchor.Outputs {
		if out.PkScript != hex.EncodeToString(script) {
			continue
		}
		matched++
		require.Zero(t, out.Value, "B0's RGB credit is not an extra white-sat payment")
		require.Len(t, out.Assets, 1)
		require.Equal(t, *name, out.Assets[0].Name)
		require.Equal(t, quantity, out.Assets[0].Amount.String())
		require.Zero(t, out.Assets[0].BindingSat)
	}
	require.Equal(t, 1, matched, "confirmed Anchor must credit only one exact B0 RGB output")
	if native != nil {
		native.observeChange(t, seller, name, quantity, btc, script)
	}
	for _, node := range peers {
		l2 := sdkPWARegtestL2Indexer(t, node)
		binding, err := l2.GetAscendData(point)
		require.NoError(t, err)
		require.NotNil(t, binding)
		require.Equal(t, point, binding.FundingUtxo)
		require.Equal(t, anchor.TxID, binding.AnchorTxId)
		require.EqualValues(t, anchor.Height, binding.Height)
		known := l2.GetTickInfo(name)
		require.NotNil(t, known)
		require.Equal(t, *name, known.AssetName)
		require.Zero(t, known.Divisibility)
		require.Zero(t, known.N)
	}
	require.GreaterOrEqual(t, int(anchor.Height), enableL2, "confirmed Anchor must reach the negotiated L2 enable height")
	// The two STP contract monitors catch up independently of the L2 indexers.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, node := range peers {
			status, ok := read(node)
			assert.True(c, ok && status.IsActive_SatsNet() && status.EnableBlock == enableL2 &&
				status.EnableTxId == enabledBy && status.Contract.Template == wallet.TEMPLATE_CONTRACT_TRANSCEND && status.Contract.Asset == *name,
				"%s Transcend L2: read=%t status=%d current=%d enable=%d anchor=%d",
				node.role, ok, status.Status, status.CurrBlock, status.EnableBlock, anchor.Height)
		}
	}, rpcReadyTimeout, 250*time.Millisecond, "the exact Transcend must become L2 active on both peers after the confirmed Anchor")
	available, locked, err := seller.GetAssetAmountForJS_SatsNet(addr, key)
	require.NoError(t, err)
	require.NotNil(t, available)
	require.Equal(t, quantity, available.String(), "B0 must really have the staged RGB spendable before market setup")
	require.True(t, locked == nil || locked.IsZero())
	t.Logf("market RGB fixture ready via public Transcend: asset=%s amount=%s deploy=%s funding=%s anchor=%s",
		key, quantity, payment, funding, anchor.TxID)
	return name
}

func rgbMarketEmptyBlock(t *testing.T, address string) {
	t.Helper()
	var block struct {
		Hash string `json:"hash"`
	}
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "generateblock", address, "[]"), &block))
	require.Len(t, block.Hash, 64)
}
