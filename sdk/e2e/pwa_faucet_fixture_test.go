//go:build pwa

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wire"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

const (
	pwaFaucetFeature = "faucet-regtest"
	pwaFaucetEnv     = "SAT20_REAL_PWA_FAUCET"
	pwaFaucetCase    = "Tools PWA: Faucet cancels without broadcast and settles one confirmed Regtest GAS payout"
	pwaFaucetAsset   = "brc20:f:sgas"
	pwaFaucetPrice   = "0.001"
	pwaFaucetSend    = int64(1_000)
	pwaFaucetPay     = int64(990_000)
	pwaFaucetSeed    = int64(1_000_000)
	pwaFaucetFeeRate = int64(1)
)

func TestPWARegtestFaucetBrowser(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" || os.Getenv(pwaFaucetEnv) != "1" {
		t.Skip("use only the exact owned pwa-faucet-regtest workspace stage")
	}
	pwaFaucetScope(t)
	runSDKPWARealRegtestBrowser(t, pwaFaucetFeature)
}

func pwaFaucetScope(t *testing.T) {
	t.Helper()
	require.Equal(t, "TestPWARegtestFaucetBrowser", t.Name())
	require.Equal(t, "linux", runtime.GOOS, "Faucet execution requires the owned Linux Regtest runner")
	require.Equal(t, "1", os.Getenv(pwaFaucetEnv))
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.Empty(t, os.Getenv(pwaSharedRequestEnv))
	require.True(t, pwaPOSFromFirst(t), "the Faucet uses only this group's H1 Regtest")
}

type pwaFaucetFixture struct {
	Route          string `json:"route"`
	Channel        string `json:"channel"`
	Receiver       string `json:"receiver"`
	ReceiverScript string `json:"receiverScript"`
	CoreSTP        string `json:"coreSTP"`
	BootstrapSTP   string `json:"bootstrapSTP"`
	DeployTx       string `json:"deployTx"`
	EnableTx       string `json:"enableTx"`
	InventoryTx    string `json:"inventoryTx"`
}

func pwaFaucetAddress(t *testing.T, m *wallet.Manager) string {
	t.Helper()
	require.NotNil(t, m.GetWallet())
	require.Zero(t, m.GetCurrentAccountId())
	address := m.GetWallet().GetAddress()
	require.True(t, strings.HasPrefix(address, "bcrt1p"))
	require.Equal(t, address, wallet.PublicKeyToP2TRAddress_SatsNet(m.GetWallet().GetPubKey()))
	return address
}

func pwaFaucetEndpoint(t *testing.T, value string) string {
	t.Helper()
	host, port, err := net.SplitHostPort(value)
	require.NoError(t, err)
	require.True(t, net.ParseIP(host).IsLoopback() && port != "", "Faucet requires a private loopback service")
	return "http://" + value
}

func pwaFaucetCatalog(node *testHarness) ([]string, error) {
	var result wire.DeployedContractResp
	err := posPWAReadJSON("http://"+node.stpAddr+"/regtest"+wire.QUERY_INFO_DEPLOYED_CONTRACTS, &result)
	if err != nil || result.Code != 0 {
		return nil, fmt.Errorf("read owned %s Faucet catalog: %v", node.role, err)
	}
	return result.ContractURLs, nil
}

func pwaFaucetDeploy(t *testing.T, endpoint string, contract *wallet.FaucetContract) (string, int64) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"index": 1, "template": contract.GetTemplateName(), "content": contract.Content(),
		"feeRate": pwaFaucetFeeRate, "local": true,
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		endpoint+"/local/contract/deploy", bytes.NewReader(data))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	reply, err := client.Do(req)
	require.NoError(t, err)
	defer reply.Body.Close()
	require.Equal(t, http.StatusOK, reply.StatusCode)
	var result struct {
		Code *int   `json:"code"`
		TxID string `json:"txId"`
		ID   int64  `json:"resvId"`
	}
	decoder := json.NewDecoder(io.LimitReader(reply.Body, 32<<10))
	require.NoError(t, decoder.Decode(&result))
	require.ErrorIs(t, decoder.Decode(new(json.RawMessage)), io.EOF)
	require.NotNil(t, result.Code)
	require.Zero(t, *result.Code, "owned Core must accept the exclusive Faucet deployment")
	require.Positive(t, result.ID)
	pwaFaucetHash(t, result.TxID)
	return result.TxID, result.ID
}

func pwaFaucetHash(t *testing.T, txid string) *chainhash.Hash {
	t.Helper()
	hash, err := chainhash.NewHashFromStr(txid)
	require.NoError(t, err)
	require.Equal(t, hash.String(), txid)
	return hash
}

func pwaFaucetCanonical(t *testing.T, network *realSatoshiNet, txid string) *swire.MsgTx {
	t.Helper()
	hash := pwaFaucetHash(t, txid)
	mainWalletConfirmedBlock(t, network, txid)
	core, err := network.Core.Client.GetRawTransactionVerbose(hash)
	require.NoError(t, err)
	bootstrap, err := network.Bootstrap.Client.GetRawTransactionVerbose(hash)
	require.NoError(t, err)
	require.Equal(t, core.Hex, bootstrap.Hex, "both owned nodes must hold the same witness-bearing bytes")
	tx, err := network.Core.Client.GetRawTransaction(hash)
	require.NoError(t, err)
	require.NotNil(t, tx)
	require.Equal(t, txid, tx.MsgTx().TxID())
	return tx.MsgTx()
}

type pwaFaucetState struct {
	wallet.ContractRuntimeBase
	Contract struct {
		Template string            `json:"contractType"`
		Asset    indexer.AssetName `json:"assetName"`
		Price    string            `json:"price"`
	} `json:"Contract"`
	AssetAmtInPool *indexer.Decimal
}

func pwaFaucetStateRead(node *testHarness, route string) (pwaFaucetState, error) {
	var state pwaFaucetState
	raw, err := rgb11RegtestContractRead(node, "/info/contract/"+url.PathEscape(route))
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(raw, &state)
	return state, err
}

func pwaFaucetActive(t *testing.T, network *realSatoshiNet, a *wallet.Manager,
	f pwaFaucetFixture, reservation int64) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	asset := wallet.ParseAssetString(pwaFaucetAsset)
	for {
		core, err0 := pwaFaucetStateRead(network.Core, f.Route)
		boot, err1 := pwaFaucetStateRead(network.Bootstrap, f.Route)
		match := func(s pwaFaucetState) bool {
			return s.ResvId == reservation && s.ChannelAddr == f.Channel &&
				s.Contract.Template == wallet.TEMPLATE_CONTRACT_FAUCET &&
				s.Contract.Asset == *asset && s.Contract.Price == pwaFaucetPrice &&
				s.EnableBlock > 0 && s.EnableBlock != wallet.INIT_ENABLE_BLOCK &&
				s.EnableBlockL1 > 0 && s.EnableBlockL1 != wallet.INIT_ENABLE_BLOCK &&
				len(s.EnableTxId) == 64
		}
		if err0 == nil && err1 == nil && match(core) && match(boot) &&
			core.EnableTxId == boot.EnableTxId && core.EnableBlock == boot.EnableBlock && core.EnableBlockL1 == boot.EnableBlockL1 {
			if core.IsActive() && boot.IsActive() && core.IsActive_SatsNet() && boot.IsActive_SatsNet() {
				for _, node := range []*testHarness{network.Core, network.Bootstrap} {
					catalog, err := pwaFaucetCatalog(node)
					require.NoError(t, err)
					require.Contains(t, catalog, f.Route, "only the actual deployed Faucet route counts")
				}
				enable := pwaFaucetCanonical(t, network, core.EnableTxId)
				require.True(t, rgbLaunchEnable(enable, f.Route, network.Core.nodePubKey,
					core.EnableBlockL1, core.EnableBlock), "the signed activation must authorize this exact Faucet route")
				return core.EnableTxId
			}
			_, height, err := network.Bootstrap.Client.GetBestBlock()
			require.NoError(t, err)
			if int(height) < core.EnableBlock {
				require.NoError(t, rgbLaunchPulse(ctx, network, a))
			}
			var bitcoinHeight int
			require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblockcount"), &bitcoinHeight))
			if bitcoinHeight < core.EnableBlockL1 ||
				bitcoinHeight == core.EnableBlockL1 && (!core.IsActive() || !boot.IsActive()) {
				var pending []string
				require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pending))
				require.Empty(t, pending, "fixture activation must not mine unrelated Bitcoin transactions")
				rgbMarketEmptyBlock(t, a.GetWallet().GetAddressByIndex(1))
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("both owned nodes must independently report the same active Faucet deployment")
		case <-tick.C:
		}
	}
}

func pwaFaucetBalance(t *testing.T, client *wallet.IndexerClient, addr, assetKey string) int64 {
	t.Helper()
	list := client.GetAssetSummaryWithAddress(addr)
	require.NotNil(t, list, "owned L2 indexer did not prove wallet balance")
	for _, entry := range list.Data {
		if entry != nil && entry.Name.String() == assetKey {
			return entry.Amount.Int64()
		}
	}
	return 0
}

func prepPWAFaucet(t *testing.T, a, b *wallet.Manager, network *realSatoshiNet,
	mine func(string, int)) pwaFaucetFixture {
	t.Helper()
	pwaFaucetScope(t)
	require.Len(t, network.Nodes, 2)
	require.NotSame(t, network.Bootstrap, network.Core)
	for _, m := range []*wallet.Manager{a, b} {
		attachRGB11RegtestWallet(t, m, network)
		requireE2EAccountWrite(t, m)
	}
	require.NotEqual(t, pwaFaucetAddress(t, a), pwaFaucetAddress(t, b))
	t.Log("Faucet fixture: prepare genuine Core DOGCOIN stake and provider SGAS")
	prepareSDKPWARegtestCoreDogcoinStake(t, b, network, mine)

	// A0 receives genuine L1 SGAS from the previous native asset preparation.
	// Establish its ordinary private channel and unlock only the inventory.
	channel := ensureRGB11RegtestChannel(t, a, network, mine)
	ensureRGB11RegtestSgas(t, a, channel, network, mine, pwaFaucetSeed)

	corePub, err := hex.DecodeString(network.Core.nodePubKey)
	require.NoError(t, err)
	bootPub, err := hex.DecodeString(network.Bootstrap.nodePubKey)
	require.NoError(t, err)
	coreKey := keyFromMnemonic(t, readSDKPWARegtestMnemonics(t)["core"], 1)
	contractAddress, err := wallet.GetP2WSHaddress(bootPub, coreKey.PubKey().SerializeCompressed())
	require.NoError(t, err)
	sharedAddress, err := wallet.GetP2WSHaddress(bootPub, corePub)
	require.NoError(t, err)
	require.NotEqual(t, sharedAddress, contractAddress, "Faucet requires an unoccupied exclusive Core contract channel")
	require.NotEqual(t, channel.ChannelId, contractAddress)
	script, err := wallet.GetPkScriptFromAddress_SatsNet(b.GetWallet().GetAddress())
	require.NoError(t, err)
	faucet := wallet.NewFaucetContract()
	faucet.AssetName = *wallet.ParseAssetString(pwaFaucetAsset)
	faucet.Price = pwaFaucetPrice
	f := pwaFaucetFixture{
		Route: wallet.GenerateContractURl(contractAddress, pwaFaucetAsset, faucet.GetTemplateName()), Channel: contractAddress,
		Receiver: pwaFaucetAddress(t, b), ReceiverScript: hex.EncodeToString(script),
		CoreSTP:      pwaFaucetEndpoint(t, network.Core.stpAddr) + "/regtest",
		BootstrapSTP: pwaFaucetEndpoint(t, network.Bootstrap.stpAddr) + "/regtest",
	}
	for _, node := range []*testHarness{network.Core, network.Bootstrap} {
		catalog, err := pwaFaucetCatalog(node)
		require.NoError(t, err)
		for _, entry := range catalog {
			require.NotEqual(t, f.Channel, wallet.ExtractChannelId(entry), "do not reuse a channel with a different contract")
		}
	}
	coreP2TR := wallet.PublicKeyToP2TRAddress_SatsNet(keyFromMnemonic(t, readSDKPWARegtestMnemonics(t)["core"], 0).PubKey())
	quote, err := a.QueryFeeForDeployContract(faucet.GetTemplateName(), faucet.Content(), pwaFaucetFeeRate)
	require.NoError(t, err)
	require.Greater(t, quote, wallet.DEFAULT_SERVICE_FEE_DEPLOY_CONTRACT)
	mainWalletPlainFunds(t, network, a, coreP2TR,
		quote-wallet.DEFAULT_SERVICE_FEE_DEPLOY_CONTRACT+wallet.DEFAULT_FEE_SATSNET)
	t.Log("Faucet fixture: deploy and activate the exclusive Core faucet on both nodes")
	var id int64
	f.DeployTx, id = pwaFaucetDeploy(t, pwaFaucetEndpoint(t, network.Core.managementAddr), faucet)
	waitRGB11RegtestL2Transaction(t, a, network, f.DeployTx)
	pwaFaucetCanonical(t, network, f.DeployTx)
	f.EnableTx = pwaFaucetActive(t, network, a, f, id)

	// Setup signs only the provider's liquidity contribution. The buyer's
	// actual Faucet invocation is built and broadcast by the browser once.
	t.Log("Faucet fixture: confirm provider inventory and buyer funding")
	mainWalletPlainFunds(t, network, a, f.Receiver, pwaFaucetSend+10*wallet.DEFAULT_FEE_SATSNET)
	seed, err := a.SendAssets_SatsNet(f.Channel, pwaFaucetAsset, fmt.Sprint(pwaFaucetSeed), nil)
	require.NoError(t, err)
	require.NotNil(t, seed)
	f.InventoryTx = seed.TxID()
	waitRGB11RegtestL2Transaction(t, a, network, f.InventoryTx)
	seedTx := pwaFaucetCanonical(t, network, f.InventoryTx)
	channelScript, err := wallet.GetPkScriptFromAddress_SatsNet(f.Channel)
	require.NoError(t, err)
	require.Equal(t, pwaFaucetSeed, pwaFaucetGas(seedTx, channelScript))
	require.Eventually(t, func() bool {
		for _, node := range []*testHarness{network.Core, network.Bootstrap} {
			state, err := pwaFaucetStateRead(node, f.Route)
			if err != nil || state.AssetAmtInPool == nil || state.AssetAmtInPool.Int64() != pwaFaucetSeed {
				return false
			}
		}
		return true
	}, rpcReadyTimeout, 200*time.Millisecond, "the confirmed liquidity must become actual inventory on both peers")
	for _, node := range []*testHarness{network.Core, network.Bootstrap} {
		client := sdkPWARegtestL2Indexer(t, node)
		require.Equal(t, pwaFaucetSeed, pwaFaucetBalance(t, client, f.Channel, pwaFaucetAsset))
		require.Zero(t, pwaFaucetBalance(t, client, f.Receiver, pwaFaucetAsset))
	}
	requireRGBMarketQuiet(t, network)
	return f
}

func pwaFaucetGas(tx *swire.MsgTx, script []byte) int64 {
	var total int64
	for _, out := range tx.TxOut {
		if !bytes.Equal(out.PkScript, script) {
			continue
		}
		for _, asset := range out.Assets {
			if asset.Name.String() == pwaFaucetAsset {
				total += asset.Amount.Int64()
			}
		}
	}
	return total
}

func checkPWAFaucet(t *testing.T, network *realSatoshiNet, f pwaFaucetFixture, log string) {
	t.Helper()
	file, err := os.Open(filepath.Clean(log))
	require.NoError(t, err)
	defer file.Close()
	type receipt struct {
		Event   string `json:"event"`
		Payment string `json:"payment"`
		Payout  string `json:"payout"`
		Input   string `json:"input"`
	}
	reader := bufio.NewScanner(io.LimitReader(file, 1<<20))
	reader.Buffer(make([]byte, 64<<10), 256<<10)
	var result receipt
	found := 0
	for reader.Scan() {
		var row receipt
		if json.Unmarshal(reader.Bytes(), &row) == nil && row.Event == "faucet-regtest-settlement" {
			found++
			result = row
		}
	}
	require.NoError(t, reader.Err())
	require.Equal(t, 1, found, "require one actual browser Faucet settlement receipt")
	require.NotEqual(t, result.Payment, result.Payout)
	require.NotContains(t, []string{f.DeployTx, f.EnableTx, f.InventoryTx}, result.Payment)
	require.NotContains(t, []string{f.DeployTx, f.EnableTx, f.InventoryTx}, result.Payout)
	pay := pwaFaucetCanonical(t, network, result.Payment)
	got := pwaFaucetCanonical(t, network, result.Payout)
	channel, err := wallet.GetPkScriptFromAddress_SatsNet(f.Channel)
	require.NoError(t, err)
	receiver, err := hex.DecodeString(f.ReceiverScript)
	require.NoError(t, err)
	matches := 0
	for i, output := range pay.TxOut {
		if bytes.Equal(output.PkScript, channel) {
			matches++
			require.Equal(t, fmt.Sprintf("%s:%d", result.Payment, i), result.Input)
			require.Equal(t, pwaFaucetSend, output.Value)
			require.Empty(t, output.Assets, "real Faucet invoke must pay ordinary sats without token input")
		}
	}
	require.Equal(t, 1, matches)
	require.Equal(t, pwaFaucetPay, pwaFaucetGas(got, receiver))
	for _, node := range []*testHarness{network.Core, network.Bootstrap} {
		client := sdkPWARegtestL2Indexer(t, node)
		require.Equal(t, pwaFaucetPay, pwaFaucetBalance(t, client, f.Receiver, pwaFaucetAsset))
		require.Equal(t, pwaFaucetSeed-pwaFaucetPay, pwaFaucetBalance(t, client, f.Channel, pwaFaucetAsset))
		var buyerItems []wallet.InvokeItem
		require.Eventually(t, func() bool {
			history, err := rgb11RegtestContractHistory(node, f.Route)
			if err != nil {
				return false
			}
			buyerItems = buyerItems[:0]
			for _, item := range history {
				if item.Address == f.Receiver {
					buyerItems = append(buyerItems, item)
				}
			}
			return len(buyerItems) == 1 && buyerItems[0].Done == wallet.ITEM_STATUS_DEALT
		}, rpcReadyTimeout, 250*time.Millisecond, "each Faucet node must independently record one settled buyer invoke")
		item := buyerItems[0]
		require.Equal(t, result.Input, item.InUtxo)
		require.Equal(t, result.Payout, item.OutTxId)
		require.Equal(t, pwaFaucetAsset, item.AssetName)
		require.False(t, item.FromL1)
		require.False(t, item.ToL1)
		require.NotNil(t, item.OutAmt)
		require.Equal(t, pwaFaucetPay, item.OutAmt.Int64())
	}
	requireRGBMarketQuiet(t, network)
	t.Logf("Faucet confirmed by Core+Bootstrap: payment %s, payout %s, GAS %d", result.Payment, result.Payout, pwaFaucetPay)
}
