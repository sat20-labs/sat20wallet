//go:build pwa

package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

const (
	mainWalletORDX         = "ordx:f:pwapos"
	mainWalletSpliceORDX   = 700
	mainWalletDepositORDX  = 600
	mainWalletDepositBTC   = 10_000
	mainWalletWithdrawORDX = 400
	mainWalletWithdrawBTC  = 4_000
)

type mainWalletBridge struct {
	DeployTxID       string `json:"deploy_txid,omitempty"`
	EnableTxID       string `json:"enable_txid"`
	EnableBlockHash  string `json:"enable_block_hash"`
	WithdrawAmount   int64  `json:"withdraw_amount"`
	PlannedInvokeFee int64  `json:"planned_invoke_fee"`
}

// Only installs fixture routes and funds B0. The original browser owns the
// private splice/unlock/lock and both public deposits and withdrawals.
func prepareMainWalletFixtures(t *testing.T, network *realSatoshiNet, a, b *wallet.Manager,
	mine func(string, int)) map[string]any {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.True(t, pwaPOSFromFirst(t), "use the existing owned PoS V2 chain from H1")
	require.NotNil(t, network)
	require.NotNil(t, network.Core)
	require.NotNil(t, network.Bootstrap)
	require.NotSame(t, network.Core, network.Bootstrap)
	require.Len(t, network.Nodes, 2)
	require.NotNil(t, mine)
	for _, endpoint := range []string{network.Core.managementAddr, network.Core.stpAddr, network.Bootstrap.stpAddr} {
		host, port, err := net.SplitHostPort(endpoint)
		require.NoError(t, err)
		require.True(t, net.ParseIP(host).IsLoopback() && port != "", "use only this group's owned endpoints")
	}
	for _, actor := range []*wallet.Manager{a, b} {
		require.NotNil(t, actor)
		require.NotNil(t, actor.GetWallet())
		require.Zero(t, actor.GetCurrentAccountId())
		attachRGB11RegtestWallet(t, actor, network)
		requireE2EAccountWrite(t, actor)
	}
	address := b.GetWallet().GetAddress()
	require.True(t, strings.HasPrefix(address, "bcrt1"))
	require.NotEqual(t, a.GetWallet().GetAddress(), address)
	requireRGBMarketQuiet(t, network)
	_, channelState := prepareSDKPWARegtestChannelPrerequisites(t, "l2-channel-v2-asset-splice", a, b, mine)
	require.Equal(t, sdkPWARegtestChannelReadyReused, channelState)
	prepareSDKPWARegtestL2PlainFunding(t, a, b, network, requireE2EFirstBackup)
	fundMainWalletPublicORDX(t, a, b, mine)

	btc, ordx := &indexer.ASSET_PLAIN_SAT, wallet.ParseAssetString(mainWalletORDX)
	require.NotNil(t, ordx)
	trackedAssets := []struct {
		name       *indexer.AssetName
		withdrawal int64
	}{{btc, mainWalletWithdrawBTC}, {ordx, mainWalletWithdrawORDX}}
	feeRate := b.GetFeeRate()
	require.Positive(t, feeRate, "use the actual local Bitcoin fee rate")
	btcFees := wallet.CalcFee_SendTx(2, 3, 1, &wallet.AssetName{AssetName: *btc}, indexer.NewDefaultDecimal(mainWalletDepositBTC), feeRate, false)
	ordxFees := wallet.CalcFee_SendTx(2, 3, 1, &wallet.AssetName{AssetName: *ordx, N: 1}, indexer.NewDefaultDecimal(mainWalletDepositORDX), feeRate, false)
	publicL1Reserve := mainWalletDepositBTC + btcFees + ordxFees
	prepareRegtestPlainCoins(t, a, b, 0, 1, publicL1Reserve, mine)

	corePub, err := hex.DecodeString(network.Core.nodePubKey)
	require.NoError(t, err)
	bootstrapPub, err := hex.DecodeString(network.Bootstrap.nodePubKey)
	require.NoError(t, err)
	channel, err := wallet.GetP2WSHaddress(bootstrapPub, corePub)
	require.NoError(t, err)
	require.Equal(t, channel, b.GetCoreChannelAddr(), "B0 must route the public operations to these two actual peers")
	coreKey := keyFromMnemonic(t, coreMnemonic, 0)
	require.Equal(t, network.Core.nodePubKey, hex.EncodeToString(coreKey.PubKey().SerializeCompressed()))
	coreAddress := wallet.PublicKeyToP2TRAddress_SatsNet(coreKey.PubKey())
	require.Equal(t, wallet.PublicKeyToP2TRAddress(coreKey.PubKey()), coreAddress, "Core's deployment lookup must use the funded address")
	require.NotEqual(t, coreAddress, address)

	// Bootstrap admits new public routes only after the owned Core stakes.
	prepareSDKPWARegtestCoreDogcoinStake(t, b, network, mine)
	// B0 paid the issuance fees; preserve the original browser BTC reserve.
	prepareRegtestPlainCoins(t, a, b, 0, 1, publicL1Reserve, mine)

	routes := make(map[string]string, len(trackedAssets))
	evidence := make(map[string]mainWalletBridge, len(trackedAssets))
	// The real quote checks the pool's L1 liquidity. Reserve the same fee
	// schedule before the browser deposits, then quote via the existing WASM
	// call against each exact route after its real deposit confirms.
	plainBudget := int64(mainWalletWithdrawBTC) + 4*wallet.DEFAULT_FEE_SATSNET
	for _, entry := range trackedAssets {
		assetKey := entry.name.String()
		contract := wallet.NewTranscendContract()
		contract.AssetName = *entry.name
		expected := wallet.GenerateContractURl(channel, assetKey, contract.GetTemplateName())
		selected, err := b.GetCrossLayerContractURL(assetKey)
		require.NoError(t, err)
		var deployTx string
		var deployID int64
		if selected == "" {
			deployFee, err := b.QueryFeeForDeployContract(contract.GetTemplateName(), contract.Content(), feeRate)
			require.NoError(t, err)
			// Local deployment pays no remote service fee. The enable notice
			// needs its own signed L2 transaction from the Core wallet.
			require.Greater(t, deployFee, wallet.DEFAULT_SERVICE_FEE_DEPLOY_CONTRACT)
			mainWalletPlainFunds(t, network, a, coreAddress,
				deployFee-wallet.DEFAULT_SERVICE_FEE_DEPLOY_CONTRACT+wallet.DEFAULT_FEE_SATSNET)
			deployTx, deployID = deployMainWalletBridge(t, network, contract, feeRate)
			waitRGB11RegtestL2Transaction(t, a, network, deployTx)
		} else {
			require.Equal(t, expected, selected, "do not replace a different live public route")
		}
		proof := waitMainWalletBridge(t, network, a, expected, channel, *entry.name, deployID)
		waitSDKPWARegtestIndexes(t, network)
		selected, err = b.GetCrossLayerContractURL(assetKey)
		require.NoError(t, err)
		require.Equal(t, expected, selected, "B0 must select the exact live Transcend deployment")
		feeAsset := &wallet.AssetName{AssetName: *entry.name, N: proof.N}
		fee := wallet.WITHDRAW_INVOKE_FEE + wallet.CalcFee_SendTx(2, 3, 1, feeAsset,
			indexer.NewDefaultDecimal(entry.withdrawal), feeRate, true)
		plainBudget += fee
		routes[assetKey] = expected
		evidence[assetKey] = mainWalletBridge{DeployTxID: deployTx, EnableTxID: proof.EnableTxId,
			EnableBlockHash: mainWalletConfirmedBlock(t, network, proof.EnableTxId),
			WithdrawAmount:  entry.withdrawal, PlannedInvokeFee: fee}
		if deployTx != "" {
			mainWalletConfirmedBlock(t, network, deployTx)
		}
	}
	mainWalletPlainFunds(t, network, a, address, plainBudget)
	requireRGBMarketQuiet(t, network)
	return map[string]any{
		"node_count": 2, "publicContracts": routes, "publicBridgeEvidence": evidence,
		"publicWithdrawFeeRate": feeRate, "publicWithdrawPlainBudget": plainBudget,
		"asset": map[string]string{"key": mainWalletORDX, "type": "ORDX", "ticker": "pwapos"},
		"amounts": map[string]string{"opening": "1000000", "splicing_btc": "100000", "splicing_asset": strconv.Itoa(mainWalletSpliceORDX),
			"deposit_btc": strconv.Itoa(mainWalletDepositBTC), "deposit_asset": strconv.Itoa(mainWalletDepositORDX)},
	}
}

func fundMainWalletPublicORDX(t *testing.T, a, b *wallet.Manager, mine func(string, int)) {
	t.Helper()
	asset := wallet.ParseAssetString(mainWalletORDX)
	before := b.GetAssetBalance("", asset)
	require.NotNil(t, before)
	if before.Int64() < mainWalletSpliceORDX+mainWalletDepositORDX {
		// The original 1200-unit fixture suffices for the private cases alone.
		// The public ORDX Deposit runs before the browser's private SpliceOut.
		// Give it a separate confirmed carrier, preserving both original amounts.
		source := a.GetAssetBalance("", asset)
		require.NotNil(t, source)
		require.GreaterOrEqual(t, source.Int64(), int64(mainWalletDepositORDX), "A0 must have a real additional PWAPOS carrier for B0")
		tx, err := a.SendAssets(b.GetWallet().GetAddress(), mainWalletORDX, strconv.Itoa(mainWalletDepositORDX), 2, nil)
		require.NoError(t, err)
		require.NotNil(t, tx)
		confirmSDKPWARegtestL1SDKTransaction(t, a, tx.TxID(), mine)
		final := b.GetAssetBalance("", asset)
		require.NotNil(t, final)
		require.Equal(t, before.Int64()+mainWalletDepositORDX, final.Int64())
	}
}

func mainWalletPlainFunds(t *testing.T, network *realSatoshiNet, source *wallet.Manager, address string, minimum int64) {
	t.Helper()
	require.NotEqual(t, address, source.GetWallet().GetAddress())
	core := sdkPWARegtestL2Indexer(t, network.Core)
	bootstrap := sdkPWARegtestL2Indexer(t, network.Bootstrap)
	before := sdkPWARegtestL2PlainBalance(t, core, address)
	require.Equal(t, before, sdkPWARegtestL2PlainBalance(t, bootstrap, address))
	if gap := minimum - before; gap > 0 {
		tx, err := source.SendAssets_SatsNet(address, wallet.PLAIN_ASSET.String(), strconv.FormatInt(gap, 10), nil)
		require.NoError(t, err, "fund only the real shortfall on the shared L2")
		require.NotNil(t, tx)
		waitRGB11RegtestL2Transaction(t, source, network, tx.TxID())
		mainWalletConfirmedBlock(t, network, tx.TxID())
		require.Equal(t, minimum, sdkPWARegtestL2PlainBalance(t, core, address))
		require.Equal(t, minimum, sdkPWARegtestL2PlainBalance(t, bootstrap, address))
	}
}

func deployMainWalletBridge(t *testing.T, network *realSatoshiNet, contract *wallet.TranscendContract, feeRate int64) (string, int64) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"index": 0, "template": contract.GetTemplateName(),
		"content": contract.Content(), "feeRate": feeRate, "local": true})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+network.Core.managementAddr+"/local/contract/deploy", bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: rpcReadyTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}).Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var result struct {
		Code *int
		TxID string `json:"txId"`
		ID   int64  `json:"resvId"`
	}
	require.NoError(t, json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result))
	require.NotNil(t, result.Code)
	require.Zero(t, *result.Code, "the owned Core must accept the actual deployment")
	require.Positive(t, result.ID)
	hash, err := chainhash.NewHashFromStr(result.TxID)
	require.NoError(t, err)
	require.Equal(t, hash.String(), result.TxID, "local non-RGB deployment returns its actual L2 fee transaction")
	return result.TxID, result.ID
}

func waitMainWalletBridge(t *testing.T, network *realSatoshiNet, clock *wallet.Manager, route, channel string,
	asset indexer.AssetName, deployID int64) rgbMarketBridge {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		var states [2]rgbMarketBridge
		observed := true
		for i, node := range []*testHarness{network.Core, network.Bootstrap} {
			raw, err := rgb11RegtestContractRead(node, "/info/contract/"+url.PathEscape(route))
			state := &states[i]
			if err != nil || json.Unmarshal(raw, state) != nil || state.Contract.Template != wallet.TEMPLATE_CONTRACT_TRANSCEND ||
				state.Contract.Asset != asset || state.ChannelAddr != channel || state.ResvId <= 0 ||
				state.EnableBlock <= 0 || state.EnableBlock == wallet.INIT_ENABLE_BLOCK || state.EnableBlockL1 <= 0 ||
				state.EnableBlockL1 == wallet.INIT_ENABLE_BLOCK || len(state.EnableTxId) != 64 {
				observed = false
			}
		}
		core, bootstrap := states[0], states[1]
		if observed && (deployID == 0 || core.ResvId == deployID) && core.ResvId == bootstrap.ResvId &&
			core.EnableTxId == bootstrap.EnableTxId && core.EnableBlock == bootstrap.EnableBlock && core.EnableBlockL1 == bootstrap.EnableBlockL1 {
			if core.IsActive() && bootstrap.IsActive() && core.IsActive_SatsNet() && bootstrap.IsActive_SatsNet() {
				enable, err := chainhash.NewHashFromStr(core.EnableTxId)
				require.NoError(t, err)
				for _, node := range network.Nodes {
					tx, err := node.Client.GetRawTransaction(enable)
					require.NoError(t, err)
					require.NotNil(t, tx)
					require.True(t, rgbLaunchEnable(tx.MsgTx(), route, network.Core.nodePubKey, core.EnableBlockL1, core.EnableBlock),
						"enable must be the original Core-signed action for this exact route and schedule")
				}
				return core
			}
			_, tip, err := network.Bootstrap.Client.GetBestBlock()
			require.NoError(t, err)
			if int(tip) < core.EnableBlock {
				require.NoError(t, rgbLaunchPulse(ctx, network, clock), "advance only to the scheduled activation using an ordinary self-payment")
			}
			var bitcoinHeight int
			require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblockcount"), &bitcoinHeight))
			if bitcoinHeight < core.EnableBlockL1 ||
				bitcoinHeight == core.EnableBlockL1 && (!core.IsActive() || !bootstrap.IsActive()) {
				var pending []string
				require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pending))
				require.Empty(t, pending, "activation must not confirm an unrelated Bitcoin transaction")
				rgbMarketEmptyBlock(t, clock.GetWallet().GetAddressByIndex(1))
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("owned Core and Bootstrap did not agree on the active %s bridge", asset.String())
		case <-tick.C:
		}
	}
}

func mainWalletConfirmedBlock(t *testing.T, network *realSatoshiNet, id string) string {
	t.Helper()
	tx, err := chainhash.NewHashFromStr(id)
	require.NoError(t, err)
	require.Equal(t, tx.String(), id)
	var blockHash string
	for _, node := range []*testHarness{network.Core, network.Bootstrap} {
		confirmed, err := node.Client.GetRawTransactionVerbose(tx)
		require.NoError(t, err)
		require.NotNil(t, confirmed)
		require.Positive(t, confirmed.Confirmations)
		require.Equal(t, id, confirmed.Txid)
		block, err := chainhash.NewHashFromStr(confirmed.BlockHash)
		require.NoError(t, err)
		require.Equal(t, block.String(), confirmed.BlockHash)
		header, err := node.Client.GetBlockHeaderVerbose(block)
		require.NoError(t, err)
		require.NotNil(t, header)
		require.Positive(t, header.Height, "require a non-genesis deployment or funding block")
		require.Positive(t, header.Confirmations)
		require.Equal(t, confirmed.BlockHash, header.Hash)
		canonical, err := node.Client.GetBlockHash(int64(header.Height))
		require.NoError(t, err)
		require.NotNil(t, canonical)
		require.Equal(t, *canonical, *block)
		requireSDKPWARegtestTxIndexed(t, node, id, header.Height)
		if blockHash == "" {
			blockHash = canonical.String()
		}
		require.Equal(t, blockHash, canonical.String(), "both owned nodes must confirm the same transaction in the same canonical block")
	}
	return blockHash
}
