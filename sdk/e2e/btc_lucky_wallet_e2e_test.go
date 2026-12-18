package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	btcchaincfg "github.com/btcsuite/btcd/chaincfg"
	indexercommon "github.com/sat20-labs/indexer/common"
	indexerdb "github.com/sat20-labs/indexer/indexer/db"
	"github.com/sat20-labs/indexer/share/btclucky"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	satschaincfg "github.com/sat20-labs/satoshinet/chaincfg"
	sindexercommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tyler-smith/go-bip39"
)

type luckyMgrFixture struct {
	core            *spRealCoreRPC
	coreWallet      *spRealCoreRPC
	network         *realSatoshiNet
	seeds           map[string]string
	corePub         string
	primary         *luckyIndexerProc
	backup          *luckyIndexerProc
	l1Probe         *luckyMgrProbe
	settlementProbe *luckyMgrProbe
	l2Probe         *luckyMgrProbe
}

type luckyMgrProbe struct {
	server *httptest.Server
	proxy  *httputil.ReverseProxy
	target *url.URL

	mu          sync.Mutex
	counts      map[string]int
	failHeight  bool
	hardBits    bool
	singleBlock bool
	submitted   bool
}

const (
	luckyPOSV2Height     int32 = 1
	luckyManagerMaturity       = 10
)

func TestBTCLuckyManagerRegtestE2E(t *testing.T) {
	configureLuckyPOSV2(t)
	f := newLuckyMgrFixture(t)
	t.Run("provider_and_receiving_address", func(t *testing.T) {
		testLuckyProvider(t, f)
	})
	t.Run("concurrent_lifecycle_and_switch", func(t *testing.T) {
		testLuckyLifecycle(t, f)
	})
	t.Run("immature_reward_disappears_after_bitcoin_reorg", func(t *testing.T) {
		testLuckyReorgBeforeSettlement(t, f)
	})
	t.Run("public_maturity_and_restart_settlement", func(t *testing.T) {
		testLuckyPublicSettlement(t, f)
	})
}

func configureLuckyPOSV2(t *testing.T) {
	t.Helper()
	oldRegtest := satschaincfg.RegressionNetParams.POSV2Height
	oldTestnet := satschaincfg.TestNetParams.POSV2Height
	satschaincfg.RegressionNetParams.POSV2Height = luckyPOSV2Height
	satschaincfg.TestNetParams.POSV2Height = luckyPOSV2Height
	t.Setenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT", strconv.FormatInt(int64(luckyPOSV2Height), 10))
	t.Cleanup(func() {
		satschaincfg.RegressionNetParams.POSV2Height = oldRegtest
		satschaincfg.TestNetParams.POSV2Height = oldTestnet
	})
}

func newLuckyMgrFixture(t *testing.T, coreArgs ...string) *luckyMgrFixture {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	require.True(t, ok)
	if os.Getenv("SAT20_REAL_TEST_WALLETS") == "" {
		t.Setenv("SAT20_REAL_TEST_WALLETS", filepath.Join(filepath.Dir(source), "testdata", "regtest", "wallets.json"))
	}
	t.Setenv("SAT20_REAL_REGTEST_RUNTIME", testCaseDirectory(t))
	t.Setenv("SAT20_REAL_SATOSHINET_ATTACH", "")

	core, coreWallet, mine := spRealBitcoind(t, coreArgs...)
	coreWallet.client.Timeout = 2 * time.Minute
	mine()
	var address string
	require.NoError(t, coreWallet.call("getnewaddress", nil, &address))
	var blocks []string
	require.NoError(t, coreWallet.call("generatetoaddress", []any{101, address}, &blocks))
	require.Len(t, blocks, 101)

	seeds := readSDKPWARegtestMnemonics(t)
	coreKey := keyFromMnemonic(t, seeds["core"], 0)
	backupKey := keyFromMnemonic(t, seeds["core"], 1)
	corePub := hex.EncodeToString(coreKey.PubKey().SerializeCompressed())
	backupPub := hex.EncodeToString(backupKey.PubKey().SerializeCompressed())
	bootstrapPub := keyFromMnemonic(t, seeds["bootstrap"], 0).PubKey().SerializeCompressed()
	poolAddress, err := indexercommon.GetChannelAddress(coreKey.PubKey().SerializeCompressed(), bootstrapPub, &btcchaincfg.RegressionNetParams)
	require.NoError(t, err)
	primary := newLuckyIndexer(t, core, corePub, poolAddress)
	setLuckyMaturity(t, primary, luckyManagerMaturity)
	primary.start(t)
	backup := newLuckyIndexer(t, core, backupPub, poolAddress)
	setLuckyMaturity(t, backup, luckyManagerMaturity)
	backup.start(t)
	waitLuckyIndexer(t, primary, core)
	waitLuckyIndexer(t, backup, core)
	// The node and the ordinary wallet have separate probes. This lets
	// the test distinguish a public Core settlement scan from any legacy
	// scan performed by a private miner wallet.
	settlementProbe := newLuckyMgrProbe(t, primary.url)
	t.Setenv("SAT20_REAL_L1_INDEXER", settlementProbe.server.URL+"/btc/regtest")

	t.Setenv("SAT20_REAL_SATOSHINET_PORT_BASE", strconv.Itoa(luckyNodePortBase(t)))
	network := prepareSDKPWARegtestNodes(t)
	require.Equal(t, luckyPOSV2Height, wallet.GetChainParam_SatsNet().POSV2Height,
		"SDK and rpctest nodes must use the same private POS v2 activation height")
	_, l2Height, err := network.Bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	require.Zero(t, l2Height, "the first valid output-bound lucky anchor must be included in the first scheduled L2 block")
	l1Probe := newLuckyMgrProbe(t, primary.url)
	l2URL, err := network.Core.IndexerURL("regtest")
	require.NoError(t, err)
	l2Probe := newLuckyMgrProbe(t, l2URL)
	return &luckyMgrFixture{
		core: core, coreWallet: coreWallet, network: network, seeds: seeds,
		corePub: corePub, primary: primary, backup: backup,
		l1Probe: l1Probe, settlementProbe: settlementProbe, l2Probe: l2Probe,
	}
}

func setLuckyMaturity(t *testing.T, proc *luckyIndexerProc, maturity int) {
	t.Helper()
	data, err := os.ReadFile(proc.config)
	require.NoError(t, err)
	updated := strings.Replace(string(data), "coinbase_maturity: 100", fmt.Sprintf("coinbase_maturity: %d", maturity), 1)
	require.NotEqual(t, string(data), updated, "private indexer fixture must expose the requested maturity")
	require.NoError(t, os.WriteFile(proc.config, []byte(updated), 0600))
}

func newLuckyMgrProbe(t *testing.T, endpoint string) *luckyMgrProbe {
	t.Helper()
	upstream, err := url.Parse(endpoint)
	require.NoError(t, err)
	upstream.Path = ""
	upstream.RawPath = ""
	upstream.RawQuery = ""
	probe := &luckyMgrProbe{counts: make(map[string]int), target: upstream,
		proxy: httputil.NewSingleHostReverseProxy(upstream)}
	probe.server = httptest.NewServer(http.HandlerFunc(probe.serveHTTP))
	t.Cleanup(probe.server.Close)
	return probe
}

func (p *luckyMgrProbe) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	p.mu.Lock()
	p.counts[path]++
	failHeight := p.failHeight && strings.HasSuffix(path, "/bestheight")
	isTemplate := strings.HasSuffix(path, "/btc/lucky/template")
	blocked := isTemplate && p.singleBlock && p.submitted
	if p.singleBlock && strings.HasSuffix(path, "/v3/bitcoin/block/submit") {
		// Let a legitimate submit finish (and allow identical retries).
		// Suppress only fresh work so the miner cannot race past maturity.
		p.submitted = true
	}
	hardBits := p.hardBits && isTemplate
	p.mu.Unlock()
	if failHeight {
		// Simulate a reverse proxy whose /bestheight upstream is down. The
		// SDK recognizes connection refusal, not an arbitrary HTTP 503.
		http.Error(w, "dial tcp: connection refused", http.StatusBadGateway)
		return
	}
	if blocked {
		http.Error(w, "test upstream temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if !hardBits {
		p.proxy.ServeHTTP(w, r)
		return
	}
	remoteURL := *p.target
	remoteURL.Path = r.URL.Path
	remoteURL.RawPath = r.URL.RawPath
	remoteURL.RawQuery = r.URL.RawQuery
	request, err := http.NewRequestWithContext(r.Context(), r.Method, remoteURL.String(), r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	request.Header = r.Header.Clone()
	request.Header.Set("Accept-Encoding", "identity")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if response.StatusCode != http.StatusOK {
		copyLuckyHeaders(w.Header(), response.Header)
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(body)
		return
	}
	var payload btclucky.APIResponse[*btclucky.BlockTemplate]
	if err := json.Unmarshal(body, &payload); err != nil || payload.Data == nil {
		http.Error(w, "invalid template response", http.StatusBadGateway)
		return
	}
	payload.Data.Bits = "1d00ffff"
	payload.Data.Target = "00000000ffff0000000000000000000000000000000000000000000000000000"
	body, err = json.Marshal(payload)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	copyLuckyHeaders(w.Header(), response.Header)
	hash := sha256.Sum256(body)
	w.Header().Set("ETag", fmt.Sprintf("\"%x\"", hash))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func copyLuckyHeaders(dst, src http.Header) {
	for name, values := range src {
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func (p *luckyMgrProbe) countSuffix(suffix string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for path, value := range p.counts {
		if strings.HasSuffix(path, suffix) {
			count += value
		}
	}
	return count
}

func (p *luckyMgrProbe) countContains(fragment string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for path, value := range p.counts {
		if strings.Contains(path, fragment) {
			count += value
		}
	}
	return count
}

func (p *luckyMgrProbe) setHardBits(value bool) {
	p.mu.Lock()
	p.hardBits = value
	p.mu.Unlock()
}

func (p *luckyMgrProbe) setFailHeight(value bool) {
	p.mu.Lock()
	p.failHeight = value
	p.mu.Unlock()
}

func (p *luckyMgrProbe) startSingleBlock() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hardBits, p.singleBlock, p.submitted = false, true, false
}

func (p *luckyMgrProbe) stopSingleBlock() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.singleBlock, p.submitted = false, false
}

func newLuckyManager(t *testing.T, f *luckyMgrFixture, includeCore bool, userMnemonic ...string) (*wallet.Manager, func()) {
	t.Helper()
	primary, err := url.Parse(f.l1Probe.server.URL)
	require.NoError(t, err)
	backup, err := url.Parse(f.backup.url)
	require.NoError(t, err)
	l2, err := url.Parse(f.l2Probe.server.URL)
	require.NoError(t, err)
	bootstrapKey := keyFromMnemonic(t, f.seeds["bootstrap"], 0)
	portBase := sdkPWARegtestSatoshiNetPortBase(t)
	peers := []string{fmt.Sprintf("b@%s@http://127.0.0.1:%d/regtest",
		hex.EncodeToString(bootstrapKey.PubKey().SerializeCompressed()), portBase+3)}
	if includeCore {
		peers = append(peers, fmt.Sprintf("s@%s@http://127.0.0.1:%d/regtest", f.network.Core.nodePubKey, portBase+13))
	}
	config := &sdkcommon.Config{
		Env: "dev", Chain: "regtest", Mode: wallet.LIGHT_NODE, Peers: peers,
		IndexerL1:      &sdkcommon.Indexer{Scheme: primary.Scheme, Host: primary.Host, Proxy: "btc/regtest"},
		SlaveIndexerL1: &sdkcommon.Indexer{Scheme: backup.Scheme, Host: backup.Host, Proxy: "btc/regtest"},
		IndexerL2:      &sdkcommon.Indexer{Scheme: l2.Scheme, Host: l2.Host, Proxy: "regtest"},
	}
	database := indexerdb.NewKVDB(t.TempDir())
	require.NotNil(t, database)
	manager := wallet.NewManager(config, database)
	require.NotNil(t, manager)
	mnemonic := f.seeds["ordinary-1"]
	if len(userMnemonic) > 0 {
		mnemonic = userMnemonic[0]
	}
	_, err = manager.ImportWallet(mnemonic, "regtest-acceptance-only")
	require.NoError(t, err)
	return manager, func() {
		manager.Close()
		require.NoError(t, database.Close())
	}
}

func testLuckyProvider(t *testing.T, f *luckyMgrFixture) {
	t.Helper()
	f.l1Probe.setHardBits(true)
	t.Cleanup(func() { f.l1Probe.setHardBits(false) })
	// No STP signing peer is necessary. The primary template itself names
	// the actual public Core/Bootstrap channel; only payout is wallet-owned.
	manager, closeManager := newLuckyManager(t, f, false)
	defer closeManager()
	primaryURL, err := url.Parse(f.l1Probe.server.URL)
	require.NoError(t, err)
	indexer := manager.GetIndexerRPCClient()
	require.Equal(t, primaryURL.Host, indexer.Host(), "the ordinary indexer client must start on the primary")
	f.l1Probe.setFailHeight(true)
	pingErr := indexer.Ping()
	f.l1Probe.setFailHeight(false)
	require.NoError(t, pingErr, "the ordinary client must fail over after the primary refuses /bestheight")
	backupURL, err := url.Parse(f.backup.url)
	require.NoError(t, err)
	require.Equal(t, backupURL.Host, indexer.Host(),
		"the ordinary indexer client must be using the selected backup")

	primaryAPI := btclucky.NewHTTPTemplateBackend(f.primary.url, time.Second)
	backupAPI := btclucky.NewHTTPTemplateBackend(f.backup.url, time.Second)
	primaryInfo, err := primaryAPI.Info()
	require.NoError(t, err)
	backupInfo, err := backupAPI.Info()
	require.NoError(t, err)
	require.Equal(t, luckyPublicChannel(t, f), primaryInfo.Service.PublicChannelAddress)
	require.Equal(t, primaryInfo.Service.PublicChannelAddress, backupInfo.Service.PublicChannelAddress)
	require.Zero(t, backupInfo.Service.TemplateCacheSize)

	want := wallet.PublicKeyToP2TRAddress_SatsNet(manager.GetWallet().GetPubKey())
	require.NotEmpty(t, want)
	before := f.l1Probe.countSuffix("/btc/lucky/template")
	status, err := manager.StartBTCLuckyMining(wallet.BTCLuckyMiningConfig{Jobs: "1", LowPriority: true, LowPrioritySleep: "1h"})
	require.NoError(t, err)
	require.Equal(t, want, status.RewardAddress, "the configured provider does not determine the miner payout")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		state := manager.GetBTCLuckyMiningStatus()
		assert.Greater(c, f.l1Probe.countSuffix("/btc/lucky/template"), before, "expected a request to the primary template provider")
		assert.NotEmpty(c, state.TemplateID, "miner error: %s", state.LastError)
	}, 15*time.Second, 50*time.Millisecond)
	info, err := backupAPI.Info()
	require.NoError(t, err)
	require.Zero(t, info.Service.TemplateCacheSize, "templates stay pinned to the primary provider even during indexer failover")
	manager.StopBTCLuckyMining()
}

func testLuckyLifecycle(t *testing.T, f *luckyMgrFixture) {
	t.Helper()
	f.l1Probe.setHardBits(true)
	t.Cleanup(func() { f.l1Probe.setHardBits(false) })
	manager, closeManager := newLuckyManager(t, f, true)
	defer closeManager()
	firstID := prepareLuckySubaccount(t, manager, f.network, f.seeds["ordinary-1"])
	rootAddress := wallet.PublicKeyToP2TRAddress_SatsNet(manager.GetWallet().GetPubKey())
	require.NotEmpty(t, rootAddress)

	templateBefore := f.l1Probe.countSuffix("/btc/lucky/template")
	startTogether := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-startTogether
			_, err := manager.StartBTCLuckyMining(wallet.BTCLuckyMiningConfig{Jobs: "1", LowPriority: true, LowPrioritySleep: "1h"})
			results <- err
		}()
	}
	close(startTogether)
	successes := 0
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err == nil {
				successes++
			} else {
				require.ErrorContains(t, err, "already running")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent miner start did not return")
		}
	}
	require.Equal(t, 1, successes, "exactly one concurrent start creates a miner")
	require.Equal(t, rootAddress, manager.GetBTCLuckyMiningStatus().RewardAddress)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		state := manager.GetBTCLuckyMiningStatus()
		assert.Greater(c, f.l1Probe.countSuffix("/btc/lucky/template"), templateBefore, "expected a new template request")
		assert.NotEmpty(c, state.TemplateID, "miner error: %s", state.LastError)
	}, 15*time.Second, 50*time.Millisecond)
	manager.StopBTCLuckyMining()
	requireLuckyTemplatePollingStops(t, f)

	require.NoError(t, manager.SwitchAccount(1))
	require.EqualValues(t, 1, manager.GetCurrentAccountId())
	selectedAddress := wallet.PublicKeyToP2TRAddress_SatsNet(manager.GetWallet().GetPubKey())
	require.NotEmpty(t, selectedAddress)
	require.NotEqual(t, rootAddress, selectedAddress)
	accountStatus, err := manager.StartBTCLuckyMining(wallet.BTCLuckyMiningConfig{Jobs: "1", LowPriority: true, LowPrioritySleep: "1h"})
	require.NoError(t, err)
	require.Equal(t, selectedAddress, accountStatus.RewardAddress, "a fresh start defaults to the selected wallet account")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		state := manager.GetBTCLuckyMiningStatus()
		assert.NotEmpty(c, state.TemplateID, "miner error: %s", state.LastError)
	}, 15*time.Second, 50*time.Millisecond)

	require.NoError(t, manager.SwitchAccount(0))
	require.EqualValues(t, 0, manager.GetCurrentAccountId())
	require.True(t, manager.GetBTCLuckyMiningStatus().Running)
	require.Equal(t, selectedAddress, manager.GetBTCLuckyMiningStatus().RewardAddress,
		"switching accounts must not change an already-running miner's payout")
	secondID, err := manager.ImportWallet(luckyMnemonic(t, "switch-wallet"), "regtest-acceptance-only")
	require.NoError(t, err)
	require.NotEqual(t, firstID, secondID)
	require.NoError(t, manager.SwitchWallet(firstID, ""))
	require.NoError(t, manager.SwitchWallet(secondID, ""))
	require.EqualValues(t, secondID, manager.GetCurrentWalletId())
	require.True(t, manager.GetBTCLuckyMiningStatus().Running)
	require.Equal(t, selectedAddress, manager.GetBTCLuckyMiningStatus().RewardAddress,
		"switching wallets must not change an already-running miner's payout")
	secondAddress := wallet.PublicKeyToP2TRAddress_SatsNet(manager.GetWallet().GetPubKey())
	require.NotEmpty(t, secondAddress)
	require.NotEqual(t, selectedAddress, secondAddress)
	manager.StopBTCLuckyMining()
	requireLuckyTemplatePollingStops(t, f)

	secondStatus, err := manager.StartBTCLuckyMining(wallet.BTCLuckyMiningConfig{
		Jobs: "1", LowPriority: true, LowPrioritySleep: "1h", RewardAddress: rootAddress,
	})
	require.NoError(t, err)
	require.Equal(t, rootAddress, secondStatus.RewardAddress, "explicit payout overrides the selected wallet's address")
	manager.StopBTCLuckyMining()
	requireLuckyTemplatePollingStops(t, f)
}

func requireLuckyTemplatePollingStops(t *testing.T, f *luckyMgrFixture) {
	t.Helper()
	settled := f.l1Probe.countSuffix("/btc/lucky/template")
	require.Never(t, func() bool { return f.l1Probe.countSuffix("/btc/lucky/template") > settled },
		11*time.Second, 100*time.Millisecond, "Stop leaves no untracked worker polling the template provider")
}

func prepareLuckySubaccount(t *testing.T, manager *wallet.Manager, network *realSatoshiNet, mnemonic string) int64 {
	t.Helper()
	attachRGB11RegtestWallet(t, manager, network)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, discoveryErr := manager.RecoverAccountManagementFromRootMnemonic(ctx, mnemonic, "regtest-acceptance-only")
	require.ErrorIs(t, discoveryErr, wallet.ErrRootAccountNotFound,
		"use an isolated root whose real DKVS discovery confirms no existing wrapper")
	ensureRGB11RegtestAccountManagement(t, manager)
	authorization, err := manager.ConfirmAccountStorage(wallet.AccountStorageTemporary, 100)
	require.NoError(t, err)
	ensureRGB11RegtestRecoveryPackage(t, manager, authorization)
	require.NoError(t, manager.SyncAccountManagementState(ctx))
	require.NoError(t, manager.SyncAccountRootWrapper(ctx))
	require.NoError(t, manager.WaitAccountManagedDataReady(ctx))
	rootID := manager.GetCurrentWalletId()
	require.NoError(t, manager.EnsureAccount(rootID, 1, "Lucky Mining", ""))
	require.NoError(t, manager.SyncAccountManagementState(ctx))
	require.NoError(t, manager.WaitAccountManagedDataReady(ctx))
	return rootID
}

func luckyMnemonic(t *testing.T, role string) string {
	t.Helper()
	seed := sha256.Sum256([]byte("sat20-lucky-manager-" + role))
	phrase, err := bip39.NewMnemonic(seed[:16])
	require.NoError(t, err)
	return phrase
}

func luckyPublicChannel(t *testing.T, f *luckyMgrFixture) string {
	t.Helper()
	coreKey := keyFromMnemonic(t, f.seeds["core"], 0)
	bootstrapKey := keyFromMnemonic(t, f.seeds["bootstrap"], 0)
	address, err := wallet.GetP2WSHaddress(coreKey.PubKey().SerializeCompressed(), bootstrapKey.PubKey().SerializeCompressed())
	require.NoError(t, err)
	require.NotEmpty(t, address)
	return address
}

func mineLuckyManagerBlock(t *testing.T, f *luckyMgrFixture, manager *wallet.Manager, address string) (btclucky.FoundBlockRecord, string) {
	t.Helper()
	f.l1Probe.startSingleBlock()
	defer f.l1Probe.stopSingleBlock()
	status, err := manager.StartBTCLuckyMining(wallet.BTCLuckyMiningConfig{Jobs: "1", RewardAddress: address})
	require.NoError(t, err)
	defer manager.StopBTCLuckyMining()
	require.Equal(t, address, status.RewardAddress)

	minerScript, err := wallet.GetPkScriptFromAddress_SatsNet(address)
	require.NoError(t, err)
	var found btclucky.FoundBlockRecord
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		state := manager.GetBTCLuckyMiningStatus()
		for _, record := range state.FoundBlocks {
			if record.Submitted && bytes.Equal(record.RewardScript, minerScript) {
				found = record
				return
			}
		}
		c.Errorf("no accepted block for the requested payout (template=%q, found=%d, submit=%q, error=%q)",
			state.TemplateID, len(state.FoundBlocks), state.LastSubmitResult, state.LastError)
	}, 90*time.Second, 100*time.Millisecond, "isolated Bitcoin Core must accept the SDK miner's block")
	require.Equal(t, uint32(0), found.Vout)
	var best string
	require.NoError(t, f.core.call("getbestblockhash", nil, &best))
	require.Equal(t, found.BlockHash, best, "the test publishes only one Lucky template")
	waitLuckyIndexer(t, f.primary, f.core)
	requireLuckyIndexedBTCHash(t, manager, int(found.BlockHeight), found.BlockHash)

	publicChannel := luckyPublicChannel(t, f)
	require.Equal(t, publicChannel, found.PublicChannelAddress)
	var coinbaseHex string
	require.NoError(t, f.core.call("getrawtransaction", []any{found.CoinbaseTxID, false, found.BlockHash}, &coinbaseHex))
	coinbase := spRealDecodeTx(t, coinbaseHex)
	require.Equal(t, found.CoinbaseTxID, coinbase.TxID())
	require.Len(t, coinbase.TxIn, 1)
	require.NotEmpty(t, coinbase.TxOut)
	publicScript, err := wallet.GetPkScriptFromAddress(publicChannel)
	require.NoError(t, err)
	require.Equal(t, publicScript, coinbase.TxOut[found.Vout].PkScript, "the Bitcoin coinbase pays only the public channel")
	require.Equal(t, found.Amount, coinbase.TxOut[found.Vout].Value, "the public source keeps the gross reward")
	for _, output := range coinbase.TxOut[1:] {
		require.Zero(t, output.Value, "every other coinbase output is metadata only")
	}
	committed, err := btclucky.ParseCoinbaseRewardScript(coinbase.TxIn[0].SignatureScript)
	require.NoError(t, err)
	require.Equal(t, minerScript, committed, "the coinbase commits the chosen SatoshiNet payment script, not the Bitcoin output address")
	return found, fmt.Sprintf("%s:%d", found.CoinbaseTxID, found.Vout)
}

func requireLuckyIndexedBTCHash(t *testing.T, manager *wallet.Manager, height int, hash string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		got, err := manager.GetIndexerClient().GetBlockHash(height)
		if assert.NoError(c, err) {
			assert.Equal(c, hash, got)
		}
	}, 60*time.Second, 250*time.Millisecond, "Bitcoin indexer must resolve height %d to %s", height, hash)
}

func mineOrdinaryBitcoinBlocks(t *testing.T, f *luckyMgrFixture, count int) []string {
	t.Helper()
	require.Positive(t, count)
	var address string
	require.NoError(t, f.coreWallet.call("getnewaddress", nil, &address))
	blocks := make([]string, 0, count)
	for len(blocks) < count {
		n := min(100, count-len(blocks))
		var batch []string
		require.NoError(t, f.coreWallet.call("generatetoaddress", []any{n, address}, &batch))
		require.Len(t, batch, n)
		blocks = append(blocks, batch...)
	}
	require.Len(t, blocks, count)
	waitLuckyIndexer(t, f.primary, f.core)
	return blocks
}

func waitLuckyManagerReward(t *testing.T, manager *wallet.Manager, address, funding, status string, confirmations uint64) *wallet.BTCLuckyReward {
	t.Helper()
	var found *wallet.BTCLuckyReward
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		rewards, err := manager.GetBTCLuckyRewardsForAddress(address)
		if !assert.NoError(c, err) {
			return
		}
		for _, reward := range rewards {
			if reward.FundingUtxo == funding {
				found = reward
				assert.Equal(c, status, reward.Status)
				if confirmations > 0 {
					assert.Equal(c, confirmations, reward.Confirmations)
				}
				return
			}
		}
		c.Errorf("outpoint %s was absent from the %d returned rewards", funding, len(rewards))
	}, 45*time.Second, 250*time.Millisecond, "reward %s must be %s at %d confirmations", funding, status, confirmations)
	return found
}

func anyLuckyAnchor(t *testing.T, f *luckyMgrFixture, outpoint string, baselineHeight int32) *wire.MsgTx {
	t.Helper()
	for _, node := range f.network.Nodes {
		if node.Client != nil {
			if tx := findAnchorTxInMempool(t, node, outpoint); tx != nil {
				return tx
			}
		}
	}

	// The scheduled miner can win the race against a mempool poll. An already
	// confirmed transaction is equally strong evidence when checking timing.
	bootstrap := f.network.Bootstrap
	_, height, err := bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	for h := baselineHeight + 1; h <= height; h++ {
		for _, tx := range blockAtHeight(t, bootstrap, h).Transactions {
			if len(tx.TxIn) != 0 {
				invoice, err := wallet.ParseStandardAnchorScript(tx.TxIn[0].SignatureScript)
				if err == nil && invoice.Utxo == outpoint {
					return tx
				}
			}
		}
	}
	return nil
}

func settledLuckyHistory(t *testing.T, f *luckyMgrFixture, address string) *sindexercommon.BTCLuckyBlocks {
	t.Helper()
	query := url.Values{"address": {address}, "start": {"0"}, "limit": {"1"}}
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(f.l2Probe.server.URL + "/regtest/v3/btc/lucky/blocks?" + query.Encode())
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	var payload btclucky.APIResponse[*sindexercommon.BTCLuckyBlocks]
	require.NoError(t, json.NewDecoder(res.Body).Decode(&payload))
	require.Zero(t, payload.Code, payload.Msg)
	require.NotNil(t, payload.Data)
	return payload.Data
}

func testLuckyReorgBeforeSettlement(t *testing.T, f *luckyMgrFixture) {
	t.Helper()
	manager, closeManager := newLuckyManager(t, f, true, luckyMnemonic(t, "before-settlement-reorg"))
	defer closeManager()
	address := wallet.PublicKeyToP2TRAddress_SatsNet(manager.GetWallet().GetPubKey())
	_, baselineL2, err := f.network.Bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	source, funding := mineLuckyManagerBlock(t, f, manager, address)
	pending := waitLuckyManagerReward(t, manager, address, funding, "immature", 1)
	require.EqualValues(t, luckyManagerMaturity, pending.Maturity)
	require.Empty(t, pending.AnchorTxID)
	require.Empty(t, settledLuckyHistory(t, f, address).Items)

	// Replace one unconfirmed-reward source block with an ordinary Bitcoin
	// branch. Verify both height and hash so an old same-height index view is
	// never mistaken for evidence that the source disappeared.
	require.NoError(t, f.core.call("invalidateblock", []any{source.BlockHash}, nil))
	alternate := mineOrdinaryBitcoinBlocks(t, f, 2)
	require.NotEqual(t, source.BlockHash, alternate[0])
	requireLuckyIndexedBTCHash(t, manager, int(source.BlockHeight), alternate[0])
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		rewards, err := manager.GetBTCLuckyRewardsForAddress(address)
		if !assert.NoError(c, err) {
			return
		}
		for _, reward := range rewards {
			if reward.FundingUtxo == funding {
				c.Errorf("reorged outpoint %s still present: %s at %d confirmations", funding, reward.Status, reward.Confirmations)
			}
		}
	}, 45*time.Second, 250*time.Millisecond, "an immature, reorged UTXO must leave the pending list")
	require.Nil(t, anyLuckyAnchor(t, f, funding, baselineL2))
	require.Empty(t, settledLuckyHistory(t, f, address).Items)
}

func testLuckyPublicSettlement(t *testing.T, f *luckyMgrFixture) {
	t.Helper()
	manager, closeManager := newLuckyManager(t, f, true, luckyMnemonic(t, "settlement-payout"))
	defer closeManager()
	address := wallet.PublicKeyToP2TRAddress_SatsNet(manager.GetWallet().GetPubKey())
	coreKey := keyFromMnemonic(t, f.seeds["core"], 0)
	bootstrapKey := keyFromMnemonic(t, f.seeds["bootstrap"], 0)
	addresses := []string{address,
		wallet.PublicKeyToP2TRAddress_SatsNet(coreKey.PubKey()),
		wallet.PublicKeyToP2TRAddress_SatsNet(bootstrapKey.PubKey()),
	}
	baselineBalance := luckySatoshiNetBalance(manager, address)
	require.Zero(t, baselineBalance, "the ordinary recipient wallet starts with no balance")
	privateAddress, err := wallet.GetP2WSHaddress(manager.GetWallet().GetPubKey().SerializeCompressed(), coreKey.PubKey().SerializeCompressed())
	require.NoError(t, err)
	privateScan := "/allutxos/address/" + privateAddress
	privateScansBefore := f.l1Probe.countSuffix(privateScan)
	l1Ticks := make(chan struct{}, 4)
	manager.RegisterMonitorTickCallback(func(sendTxInL1 bool) {
		if sendTxInL1 {
			select {
			case l1Ticks <- struct{}{}:
			default:
			}
		}
	})
	manager.Start()
	require.Eventually(t, manager.IsReady, 30*time.Second, 100*time.Millisecond)
	select {
	case <-l1Ticks:
	case <-time.After(25 * time.Second):
		t.Fatal("did not observe the ordinary wallet's L1 monitor")
	}
	require.Equal(t, privateScansBefore, f.l1Probe.countSuffix(privateScan), "ordinary monitor does not scan private reward channels")
	active, err := manager.AnchorOutputsActive()
	require.NoError(t, err)
	require.True(t, active)

	baseHash, baseHeight, err := f.network.Bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	baseBlock := blockAtHeight(t, f.network.Bootstrap, baseHeight)
	scanPath := "/allutxos/address/" + luckyPublicChannel(t, f)
	priorScans := f.settlementProbe.countSuffix(scanPath)
	source, funding := mineLuckyManagerBlock(t, f, manager, address)
	mineOrdinaryBitcoinBlocks(t, f, luckyManagerMaturity-2)
	immature := waitLuckyManagerReward(t, manager, address, funding, "immature", luckyManagerMaturity-1)
	require.EqualValues(t, luckyManagerMaturity, immature.Maturity)
	require.Empty(t, immature.AnchorTxID)
	sourcePath := "/btc/rawtx/" + source.CoinbaseTxID
	require.Eventually(t, func() bool {
		return f.settlementProbe.countSuffix(scanPath) > priorScans && f.settlementProbe.countSuffix(sourcePath) > 0
	}, 45*time.Second, 250*time.Millisecond, "Core must check its public coinbase before maturity")
	require.Nil(t, anyLuckyAnchor(t, f, funding, baseHeight), "the real Core must not broadcast before maturity")
	require.Empty(t, settledLuckyHistory(t, f, address).Items)

	// While Core is down the reward reaches the threshold. On restart it
	// must discover the mature BTC UTXO from scratch, without miner action
	// or any wallet-side request to generate a payout.
	stopLuckyCore(t, f)
	mineOrdinaryBitcoinBlocks(t, f, 1)
	submittedAfter := time.Now()
	startLuckyCore(t, f)

	var anchorTx *wire.MsgTx
	require.Eventually(t, func() bool {
		anchorTx = anyLuckyAnchor(t, f, funding, baseHeight)
		return anchorTx != nil
	}, 90*time.Second, 250*time.Millisecond, "the restarted Core must automatically settle the mature source")
	require.Equal(t, privateScansBefore, f.l1Probe.countSuffix(privateScan), "payout requires no private miner scan")
	anchorID := anchorTx.TxID()
	invoice, err := wallet.ParseStandardAnchorScript(anchorTx.TxIn[0].SignatureScript)
	require.NoError(t, err)
	require.Equal(t, funding, invoice.Utxo)
	require.Equal(t, source.Amount, invoice.Value)
	witness, _, err := wallet.GetP2WSHscript(coreKey.PubKey().SerializeCompressed(), bootstrapKey.PubKey().SerializeCompressed())
	require.NoError(t, err)
	require.Equal(t, witness, invoice.WitnessScript, "the invoice is authorized by Core and Bootstrap public channel identity")
	coreAmount, bootstrapAmount := source.Amount/10, source.Amount/20
	amounts := []int64{source.Amount - coreAmount - bootstrapAmount, coreAmount, bootstrapAmount}
	require.Len(t, anchorTx.TxOut, len(addresses)+2, "only three payments and two zero-value metadata outputs")
	for i, addr := range addresses {
		script, err := wallet.GetPkScriptFromAddress_SatsNet(addr)
		require.NoError(t, err)
		require.Equal(t, script, anchorTx.TxOut[i].PkScript, "payment output %d", i)
		require.Equal(t, amounts[i], anchorTx.TxOut[i].Value, "payment amount %d", i)
		require.Empty(t, anchorTx.TxOut[i].Assets, "Lucky payout is ordinary SatoshiNet value")
	}
	for _, metadata := range anchorTx.TxOut[len(addresses):] {
		require.Zero(t, metadata.Value)
		require.Empty(t, metadata.Assets)
	}
	marker, err := sindexercommon.BTCLuckyMetadataFromOutputs(anchorTx.TxOut)
	require.NoError(t, err)
	require.NotNil(t, marker)
	require.EqualValues(t, source.BlockHeight, marker.BlockHeight)
	require.Equal(t, source.BlockHash, marker.BlockHash.String())
	_, anchorHeight, _, _ := waitForScheduledSatsNetTx(t, f.network, anchorID,
		submittedAfter, baseHeight, baseHash, baseBlock.Header.Timestamp)

	mapped, err := manager.GetIndexerRPCClient_SatsNet().GetAscendData(funding)
	require.NoError(t, err)
	require.NotNil(t, mapped)
	require.Equal(t, funding, mapped.FundingUtxo)
	require.Equal(t, anchorID, mapped.AnchorTxId)
	require.EqualValues(t, anchorHeight, mapped.Height)
	require.NotNil(t, mapped.BTCLucky)
	require.Equal(t, marker.BlockHash, mapped.BTCLucky.BlockHash)
	require.Equal(t, baselineBalance+amounts[0], luckySatoshiNetBalance(manager, address), "payment is spendable-format wallet balance, not an unclaimed channel output")
	luckyTxOut := &struct{ Coinbase bool }{}
	require.NoError(t, f.core.call("gettxout", []any{source.CoinbaseTxID, source.Vout, true}, &luckyTxOut))
	require.NotNil(t, luckyTxOut, "settlement does not spend the Bitcoin collateral")
	require.True(t, luckyTxOut.Coinbase)

	history := settledLuckyHistory(t, f, address)
	require.Equal(t, 1, history.Total)
	require.Equal(t, 1, history.MinedBlockCount)
	require.Equal(t, source.Amount, history.TotalRewardSats)
	require.Equal(t, amounts[0], history.TotalMinerRewardSats)
	require.Len(t, history.Items, 1)
	item := history.Items[0]
	require.Equal(t, address, item.RewardAddress)
	require.Equal(t, source.Amount, item.RewardSats)
	require.Equal(t, amounts[0], item.MinerRewardSats)
	require.Equal(t, f.corePub, item.ServicePubKey)
	require.Equal(t, funding, item.FundingUtxo)
	require.Equal(t, anchorID, item.AnchorTxID)
	require.Equal(t, source.BlockHash, item.BTCBlockHash)
	settled := waitLuckyManagerReward(t, manager, address, funding, "settled", 0)
	require.Equal(t, address, settled.ReceivingAddress)
	require.Equal(t, amounts[0], settled.ReceivedAmount)
	require.Equal(t, anchorID, settled.AnchorTxID)

	// The original source remains unspent; a fresh process must re-discover
	// it and use the stored Ascend record to skip it, not pay it again.
	stopLuckyCore(t, f)
	priorScans = f.settlementProbe.countSuffix(scanPath)
	priorSourceReads := f.settlementProbe.countSuffix(sourcePath)
	startLuckyCore(t, f)
	require.Eventually(t, func() bool {
		return f.settlementProbe.countSuffix(scanPath) > priorScans && f.settlementProbe.countSuffix(sourcePath) > priorSourceReads
	}, 45*time.Second, 250*time.Millisecond, "the restarted Core must revisit its public collateral")
	const tipPath = "/v3/bitcoin/tip"
	priorTips := f.settlementProbe.countSuffix(tipPath)
	require.Eventually(t, func() bool { return f.settlementProbe.countSuffix(tipPath) >= priorTips+2 },
		45*time.Second, 250*time.Millisecond, "unchanged tip observations must not repeat public collateral discovery")
	require.Equal(t, priorScans+1, f.settlementProbe.countSuffix(scanPath))
	require.Equal(t, priorSourceReads+1, f.settlementProbe.countSuffix(sourcePath))
	require.Nil(t, anyLuckyAnchor(t, f, funding, anchorHeight))
	require.Equal(t, []sindexercommon.BTCLuckyBlock{item}, settledLuckyHistory(t, f, address).Items)
	require.Equal(t, baselineBalance+amounts[0], luckySatoshiNetBalance(manager, address))

	// A later Bitcoin-only reorg invalidates backing, not the already
	// confirmed SatoshiNet chain. The history must still carry the old hash
	// and txid for audit, never rebind that payment to the replacement hash.
	require.NoError(t, f.core.call("invalidateblock", []any{source.BlockHash}, nil))
	alternate := mineOrdinaryBitcoinBlocks(t, f, luckyManagerMaturity+1)
	require.NotEqual(t, source.BlockHash, alternate[0])
	requireLuckyIndexedBTCHash(t, manager, int(source.BlockHeight), alternate[0])
	require.NoError(t, f.core.call("gettxout", []any{source.CoinbaseTxID, source.Vout, true}, &luckyTxOut))
	require.Nil(t, luckyTxOut, "the old BTC source is no longer part of the active chain")
	require.Equal(t, []sindexercommon.BTCLuckyBlock{item}, settledLuckyHistory(t, f, address).Items)
	require.Nil(t, anyLuckyAnchor(t, f, funding, anchorHeight))
	require.Equal(t, baselineBalance+amounts[0], luckySatoshiNetBalance(manager, address),
		"the test must not pretend a BTC rollback also rolled back confirmed SatoshiNet payouts")
}

func luckySatoshiNetBalance(manager *wallet.Manager, address string) int64 {
	if balance := manager.GetAssetBalance_SatsNet(address, &wallet.ASSET_PLAIN_SAT); balance != nil {
		return balance.Int64()
	}
	return 0
}

func stopLuckyCore(t *testing.T, f *luckyMgrFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	require.NoError(t, posPWAStopNode(ctx, f.network.Core), "stop only this test's isolated Core")
}

func startLuckyCore(t *testing.T, f *luckyMgrFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), rpcReadyTimeout)
	defer cancel()
	require.NoError(t, posPWARestartNode(ctx, f.network.Core), "restart the same isolated Core with its original state")
	waitSDKPWARegtestManagerHealth(t, f.network.Core)
	require.NoError(t, connectNode(f.network.Core, f.network.Bootstrap))
	require.NoError(t, joinBlocks(f.network.Nodes))
	waitSDKPWARegtestIndexes(t, f.network)
}
