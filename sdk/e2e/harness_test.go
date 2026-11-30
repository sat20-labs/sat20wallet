package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	btcbtcjson "github.com/btcsuite/btcd/btcjson"
	indexercommon "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/indexer/share/btclucky"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcec/schnorr"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/btcutil/hdkeychain"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexercommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/rpcclient"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
	"github.com/tyler-smith/go-bip39"
)

const (
	harnessPortStart  uint32 = 20000
	harnessPortEnd    uint32 = 29995 // Five-port blocks end at 29999, below Linux's default ephemeral range.
	bootstrapMnemonic        = "acquire pet news congress unveil erode paddle crumble blue fish match eye"
	coreMnemonic             = "uniform bulb body vital later special era tourist build chief devote annual"
	minerMnemonic            = "letter advice cage absurd amount doctor acoustic avoid letter advice cage above"
	rpcReadyTimeout          = 2 * time.Minute
)

var (
	satoshinetBuildMu        sync.Mutex
	satoshinetTestArtifacts  satoshinetArtifacts
	satoshinetNodeDirsMu     sync.Mutex
	activeSatoshiNetNodeDirs = make(map[string]bool)
	satoshinetRuntimeLocks   []*os.File
	nextHarnessPort          uint32 = harnessPortStart - 5
	lastHarnessPort                 = harnessPortEnd
	satoshinetTestConf              = `env: test
chain: testnet
mode: %s
log: info
db: ""
indexer_layer1:
  scheme: http
  host: %q
  proxy: testnet
indexer_layer2:
  scheme: http
  host: %q
  proxy: testnet
rpc:
  scheme: http
  host: %q
  proxy: testnet
management:
  listen: %q
wallet:
  mode: local
  password: rpctest
  psfile: wallet.pass
  mnemonic: %q
`
)

type satoshinetArtifacts struct {
	coreExecutable  string
	corePlugin      string
	minerExecutable string
	minerPlugin     string
}

type fakeL1Asset struct {
	Utxo     string
	UtxoID   uint64
	Value    int64
	Assets   map[string]string
	Metadata map[string]fakeL1AssetMeta
}

type fakeL1AssetMeta struct {
	Precision  int
	BindingSat int
}

type fakeL1Indexer struct {
	server    *httptest.Server
	btcLucky  *btclucky.TemplateService
	btcHeight func() int64
	namesMu   sync.RWMutex
	names     map[string]string
}

type testJSONRPCRequest struct {
	JSONRPC string            `json:"jsonrpc"`
	ID      json.RawMessage   `json:"id"`
	Method  string            `json:"method"`
	Params  []json.RawMessage `json:"params"`
}

type testJSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func decodeTestSubmitBlock(r *http.Request) (json.RawMessage, []byte, *testJSONRPCError) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 9<<20))
	if err != nil {
		return nil, nil, &testJSONRPCError{Code: -32600, Message: err.Error()}
	}
	var request testJSONRPCRequest
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, nil, &testJSONRPCError{Code: -32700, Message: err.Error()}
	}
	id := request.ID
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	if request.JSONRPC != "2.0" {
		return id, nil, &testJSONRPCError{Code: -32600, Message: "invalid JSON-RPC 2.0 request"}
	}
	if request.Method != "submitblock" {
		return id, nil, &testJSONRPCError{Code: -32601, Message: "method not found"}
	}
	if len(request.Params) != 1 {
		return id, nil, &testJSONRPCError{Code: -32602, Message: "submitblock requires block hex"}
	}
	var blockHex string
	if err := json.Unmarshal(request.Params[0], &blockHex); err != nil || blockHex == "" {
		return id, nil, &testJSONRPCError{Code: -32602, Message: "block data must be a hex string"}
	}
	raw, err := hex.DecodeString(blockHex)
	if err != nil {
		return id, nil, &testJSONRPCError{Code: -22, Message: err.Error()}
	}
	return id, raw, nil
}

func writeTestJSONRPC(w http.ResponseWriter, id json.RawMessage, result any, rpcErr *testJSONRPCError) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(testJSONRPCBody(id, result, rpcErr))
}

func testJSONRPCBody(id json.RawMessage, result any, rpcErr *testJSONRPCError) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	response := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		response["error"] = rpcErr
	} else {
		response["result"] = result
	}
	body, _ := json.Marshal(response)
	return append(body, '\n')
}

func jsonRPCError(err error) *testJSONRPCError {
	var rpcErr *btcbtcjson.RPCError
	if errors.As(err, &rpcErr) {
		return &testJSONRPCError{Code: int(rpcErr.Code), Message: rpcErr.Message}
	}
	return nil
}

// These synthetic channel funding transactions are already indexed as
// ordinary Bitcoin transactions. Give each a position after the coinbase,
// keeping every output's original vout. Unknown or coinbase fixtures must use
// newFakeL1Indexer directly with their own evidence.
func newFakeL1IndexerWithOrdinaryFunding(t *testing.T, indexerPubKey string, lockedPkScript []byte, assets []fakeL1Asset) *fakeL1Indexer {
	t.Helper()
	const fundingBlockHeight = 100
	confirmed := slices.Clone(assets)
	positions := make(map[string]int, len(confirmed))
	for i := range confirmed {
		asset := &confirmed[i]
		require.Zero(t, asset.UtxoID, "use newFakeL1Indexer directly for an explicit position")
		txid, vout, err := indexercommon.ParseUtxo(asset.Utxo)
		require.NoError(t, err)
		if positions[txid] == 0 {
			positions[txid] = len(positions) + 1
		}
		asset.UtxoID = indexercommon.ToUtxoId(fundingBlockHeight, positions[txid], vout)
	}
	return newFakeL1Indexer(t, indexerPubKey, lockedPkScript, confirmed)
}

func newFakeL1Indexer(t *testing.T, indexerPubKey string, lockedPkScript []byte, assets []fakeL1Asset) *fakeL1Indexer {
	t.Helper()

	utxos := make(map[string]*indexercommon.AssetsInUtxo, len(assets))
	tickers := make(map[string]*indexercommon.TickerInfo)
	for _, asset := range assets {
		displayAssets := make([]*indexercommon.DisplayAsset, 0, len(asset.Assets))
		names := make([]string, 0, len(asset.Assets))
		for name := range asset.Assets {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			meta := asset.Metadata[name]
			displayAssets = append(displayAssets, displayAssetWithMeta(name, asset.Assets[name], meta.Precision, meta.BindingSat))
			if _, ok := tickers[name]; !ok {
				tickers[name] = fakeTickerInfo(name, asset.Assets[name], meta.Precision, meta.BindingSat)
			}
		}
		utxos[asset.Utxo] = &indexercommon.AssetsInUtxo{
			OutPoint: asset.Utxo,
			UtxoId:   asset.UtxoID,
			Value:    asset.Value,
			PkScript: lockedPkScript,
			Assets:   displayAssets,
		}
	}

	fake := &fakeL1Indexer{names: make(map[string]string)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/testnet/kv/register" || (r.Method == http.MethodGet && r.URL.Path == "/testnet/v3/indexer/pubkey") {
			require.NoError(t, json.NewEncoder(w).Encode(indexerwire.RegisterPubKeyResp{
				BaseResp: indexerwire.BaseResp{Code: 0, Msg: "ok"},
				PubKey:   indexerPubKey,
			}))
			return
		}

		if r.URL.Path == "/testnet/bestheight" {
			height := int64(0)
			if fake.btcHeight != nil {
				height = fake.btcHeight()
			}
			require.NoError(t, json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"msg":  "ok",
				"data": map[string]int64{"height": height},
			}))
			return
		}

		if strings.HasPrefix(r.URL.Path, "/testnet/btc/block/blockhash/") {
			require.NoError(t, json.NewEncoder(w).Encode(indexerwire.BlockHashResp{
				BaseResp: indexerwire.BaseResp{Code: 0, Msg: "ok"},
				Data:     strings.Repeat("0", 64),
			}))
			return
		}

		if r.URL.Path == "/testnet/btc/tx/test" {
			require.NoError(t, json.NewEncoder(w).Encode(indexerwire.TestRawTxResp{
				BaseResp: indexerwire.BaseResp{Code: 0, Msg: "ok"},
			}))
			return
		}

		if strings.HasPrefix(r.URL.Path, "/testnet/btc/tx/simpleinfo/") {
			// Channel safety monitoring may probe commitment transactions that
			// are not part of this fake L1 fixture. Return a normal indexer
			// not-found response so the SDK can treat the probe as unresolved;
			// do not turn the background probe into a test-handler assertion.
			require.NoError(t, json.NewEncoder(w).Encode(indexerwire.TxSimpleInfoResp{
				BaseResp: indexerwire.BaseResp{Code: -1, Msg: "tx not found"},
			}))
			return
		}

		if strings.HasPrefix(r.URL.Path, "/testnet/ns/name/") {
			name, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/testnet/ns/name/"))
			require.NoError(t, err)
			fake.namesMu.RLock()
			address, ok := fake.names[name]
			fake.namesMu.RUnlock()
			if !ok || address == "" {
				w.WriteHeader(http.StatusNotFound)
				require.NoError(t, json.NewEncoder(w).Encode(map[string]interface{}{
					"code": -1,
					"msg":  "name not found",
				}))
				return
			}
			require.NoError(t, json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"msg":  "ok",
				"data": map[string]string{
					"name":    name,
					"address": address,
				},
			}))
			return
		}

		if r.URL.Path == "/testnet/btc/lucky/template" {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			resp := btclucky.APIResponse[*btclucky.BlockTemplate]{Code: -1, Msg: "btc lucky template service is not enabled"}
			if fake.btcLucky == nil || !fake.btcLucky.IsReady() {
				require.NoError(t, json.NewEncoder(w).Encode(resp))
				return
			}
			body, etag, err := fake.btcLucky.TemplateBytes()
			if err != nil {
				resp.Msg = err.Error()
				require.NoError(t, json.NewEncoder(w).Encode(resp))
				return
			}
			w.Header().Set("ETag", etag)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, err = w.Write(body)
			require.NoError(t, err)
			return
		}

		if r.URL.Path == "/testnet/v3/bitcoin/block/submit" {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			id, raw, rpcErr := decodeTestSubmitBlock(r)
			if rpcErr != nil {
				writeTestJSONRPC(w, id, nil, rpcErr)
				return
			}
			if contentType := strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]); contentType != "application/json" {
				writeTestJSONRPC(w, id, nil, &testJSONRPCError{Code: -32600, Message: "submitblock requires application/json"})
				return
			}
			if fake.btcLucky == nil || !fake.btcLucky.IsReady() {
				w.WriteHeader(http.StatusServiceUnavailable)
				writeTestJSONRPC(w, id, nil, &testJSONRPCError{Code: -28, Message: "block submission temporarily unavailable"})
				return
			}
			found, err := fake.btcLucky.SubmitBlock(raw)
			if err != nil {
				if errors.Is(err, btclucky.ErrCoreUnavailable) {
					w.WriteHeader(http.StatusServiceUnavailable)
					writeTestJSONRPC(w, id, nil, &testJSONRPCError{Code: -28, Message: err.Error()})
					return
				}
				if rpcErr := jsonRPCError(err); rpcErr != nil {
					writeTestJSONRPC(w, id, nil, rpcErr)
					return
				}
				if found == nil {
					writeTestJSONRPC(w, id, nil, &testJSONRPCError{Code: -22, Message: err.Error()})
					return
				}
			}
			var result any
			if found != nil && found.SubmitResult != "accepted" {
				result = found.SubmitResult
			}
			writeTestJSONRPC(w, id, result, nil)
			return
		}

		if r.URL.Path == "/testnet/btc/lucky/info" {
			resp := btclucky.APIResponse[btclucky.InfoResponse]{Code: -1, Msg: "btc lucky template service is not enabled"}
			if fake.btcLucky != nil {
				resp.Code = 0
				resp.Msg = "ok"
				resp.Data = btclucky.InfoResponse{
					Service:     fake.btcLucky.Status(),
					FoundBlocks: fake.btcLucky.FoundBlocks(),
				}
			}
			require.NoError(t, json.NewEncoder(w).Encode(resp))
			return
		}

		const tickPrefix = "/testnet/v3/tick/info/"
		if strings.HasPrefix(r.URL.Path, tickPrefix) {
			name, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, tickPrefix))
			require.NoError(t, err)
			info := tickers[name]
			if info == nil {
				require.NoError(t, json.NewEncoder(w).Encode(indexerwire.TickerInfoResp{
					BaseResp: indexerwire.BaseResp{Code: 404, Msg: "missing ticker"},
				}))
				return
			}
			require.NoError(t, json.NewEncoder(w).Encode(indexerwire.TickerInfoResp{
				BaseResp: indexerwire.BaseResp{Code: 0, Msg: "ok"},
				Data:     info,
			}))
			return
		}

		const allUtxosAddressPrefix = "/testnet/allutxos/address/"
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, allUtxosAddressPrefix) {
			address := strings.TrimPrefix(r.URL.Path, allUtxosAddressPrefix)
			if address != "" && !strings.Contains(address, "/") {
				// The fake L1 owns no plain UTXOs, so background address scans are empty.
				require.NoError(t, json.NewEncoder(w).Encode(indexerwire.AllUtxosResp{
					BaseResp:   indexerwire.BaseResp{Code: 0, Msg: "ok"},
					PlainUtxos: []*indexerwire.PlainUtxo{},
					OtherUtxos: []*indexerwire.PlainUtxo{},
				}))
				return
			}
		}

		const addressAssetPrefix = "/testnet/v3/address/asset/"
		if strings.HasPrefix(r.URL.Path, addressAssetPrefix) {
			// The fake L1 only owns the explicitly configured locked UTXOs.
			// Runtime channel-health checks may query arbitrary addresses for
			// plain-sat funding, which is a valid empty result in this fixture.
			require.NoError(t, json.NewEncoder(w).Encode(indexerwire.UtxosWithAssetRespV3{
				BaseResp: indexerwire.BaseResp{Code: 0, Msg: "ok"},
				Data:     nil,
			}))
			return
		}

		if r.URL.Path == "/testnet/v3/utxos/existing" {
			// Channel safety monitoring may ask whether a persisted outpoint
			// still exists. This fixture has no L1 indexer state beyond the
			// explicitly configured UTXO endpoints, so an empty result is the
			// correct response for those background probes.
			require.NoError(t, json.NewEncoder(w).Encode(indexerwire.ExistingUtxoResp{
				BaseResp:      indexerwire.BaseResp{Code: 0, Msg: "ok"},
				ExistingUtxos: []string{},
			}))
			return
		}

		const prefix = "/testnet/v3/utxo/info/"
		require.True(t, strings.HasPrefix(r.URL.Path, prefix), r.URL.Path)
		utxo := strings.TrimPrefix(r.URL.Path, prefix)
		data, ok := utxos[utxo]
		if !ok {
			require.NoError(t, json.NewEncoder(w).Encode(indexerwire.TxOutputRespV3{
				BaseResp: indexerwire.BaseResp{Code: 404, Msg: "missing utxo"},
			}))
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(indexerwire.TxOutputRespV3{
			BaseResp: indexerwire.BaseResp{Code: 0, Msg: "ok"},
			Data:     data,
		}))
	}))
	t.Cleanup(server.Close)
	fake.server = server
	return fake
}

func (f *fakeL1Indexer) setNameOwner(name, address string) {
	f.namesMu.Lock()
	defer f.namesMu.Unlock()
	if f.names == nil {
		f.names = make(map[string]string)
	}
	f.names[name] = address
}

func (f *fakeL1Indexer) host() string {
	return strings.TrimPrefix(f.server.URL, "http://")
}

type realSatoshiNet struct {
	rgbDepositFork func(context.Context, string, string, string) error
	Bootstrap      *testHarness
	Core           *testHarness
	Miner          *testHarness
	Nodes          []*testHarness
	fakeL1         *fakeL1Indexer
	scheduledOnly  bool
}

func newRealSatoshiNet(t *testing.T, fakeL1 *fakeL1Indexer) *realSatoshiNet {
	return newRealSatoshiNetWithArgs(t, fakeL1, nil, nil, nil)
}

func newRealSatoshiNetWithArgs(t *testing.T, fakeL1 *fakeL1Indexer, bootstrapArgs, coreArgs, minerArgs []string) *realSatoshiNet {
	t.Helper()
	configureFastPOSTimers(t)

	bootstrap := startSatoshiNetNodeWithArgs(t, fakeL1, "bootstrap", bootstrapMnemonic, bootstrapArgs)
	core := startSatoshiNetNodeWithArgs(t, fakeL1, "core", coreMnemonic, coreArgs)
	miner := startSatoshiNetNodeWithArgs(t, fakeL1, "miner", minerMnemonic, minerArgs)

	require.NoError(t, connectNode(core, bootstrap))
	require.NoError(t, connectNode(miner, bootstrap))

	nodes := []*testHarness{bootstrap, core, miner}
	require.NoError(t, joinBlocks(nodes))
	return &realSatoshiNet{
		Bootstrap: bootstrap,
		Core:      core,
		Miner:     miner,
		Nodes:     nodes,
		fakeL1:    fakeL1,
	}
}

func startSatoshiNetNode(t *testing.T, fakeL1 *fakeL1Indexer, role, mnemonic string) *testHarness {
	return startSatoshiNetNodeWithArgs(t, fakeL1, role, mnemonic, nil)
}

func startSatoshiNetNodeWithArgs(t *testing.T, fakeL1 *fakeL1Indexer, role, mnemonic string, extraArgs []string) *testHarness {
	t.Helper()

	nodeKey := keyFromMnemonic(t, mnemonic, 0)
	nodePubKey := hex.EncodeToString(nodeKey.PubKey().SerializeCompressed())
	p2pAddr, rpcAddr, stpAddr, managementAddr := nextNodeAddresses(t)
	nodeDir := prepareSatoshiNetNodeDir(t, satoshinetBuildArtifacts(t), role)
	dataDir := filepath.Join(nodeDir, "data")
	logDir := filepath.Join(nodeDir, "logs")
	args := []string{
		"--notls",
		"--nocheckpoints",
		"--nodnsseed",
		"--testnet",
		"--listen=" + p2pAddr,
		"--rpclisten=" + rpcAddr,
		"--rpcuser=user",
		"--rpcpass=pass",
		"--datadir=" + dataDir,
		"--logdir=" + logDir,
		"--indexerscheme=http",
		"--indexerhost=" + fakeL1.host(),
		"--indexerproxy=testnet",
	}
	if role != "miner" {
		args = append(args,
			"--generate",
			"--miningpubkey="+nodePubKey,
		)
	}
	args = append(args, extraArgs...)
	env := []string{
		"SATOSHINET_RPCTEST_NODE_ROLE=" + role,
		"SATOSHINET_RPCTEST_STP_MNEMONIC=" + mnemonic,
		"SATOSHINET_RPCTEST_STP_PASSWORD=rpctest",
	}
	for _, name := range []string{
		"SATOSHINET_POS_MINER_INTERVAL",
		"SATOSHINET_POS_PREWARNING_INTERVAL",
		"SATOSHINET_POS_CHECKING_INTERVAL",
	} {
		if value := os.Getenv(name); value != "" {
			env = append(env, name+"="+value)
		}
	}

	harness := newTestHarness(t, stageSatoshiNetNodeRuntime(t, role, mnemonic, fakeL1.host(), l2IndexerHost(t, rpcAddr), stpAddr, managementAddr, nodeDir), nodeDir, p2pAddr, rpcAddr, args, env)
	harness.role = role
	harness.nodePubKey = nodePubKey
	harness.stpAddr = stpAddr
	harness.managementAddr = managementAddr
	t.Logf("started %s node: pid=%d rpc=%s p2p=%s log=%s",
		role, harness.NodePID(), harness.RPCAddress(), harness.P2PAddress(), harness.LogFile())
	return harness
}

type testHarness struct {
	Client         *rpcclient.Client
	cmd            *exec.Cmd
	exited         <-chan struct{}
	exitErr        error
	nodeDir        string
	p2pAddr        string
	rpcAddr        string
	managementAddr string
	stpAddr        string
	role           string
	nodePubKey     string
	logFile        string
	extraLogFiles  []*os.File
}

func newTestHarness(t *testing.T, exe, nodeDir, p2pAddr, rpcAddr string, args, env []string) *testHarness {
	t.Helper()
	defer e2ePhase(t, "node_start")()
	if len(satoshinetRuntimeLocks) == 2 {
		t.Logf("E2E pilot node RPC %s", rpcAddr)
	}
	require.NoError(t, os.MkdirAll(filepath.Join(nodeDir, "logs"), 0o755))
	logPath := filepath.Join(nodeDir, "btcd.stdout.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)

	cmd := exec.Command(exe, args...)
	cmd.Dir = nodeDir
	cmd.ExtraFiles = satoshinetRuntimeLocks
	cmd.Env = append(os.Environ(), env...)
	if slices.Contains(args, "--regtest") {
		cmd.Env = append(cmd.Env,
			"SATOSHINET_POS_MINER_INTERVAL=1",
			"SATOSHINET_POS_CHECKING_INTERVAL=1",
			"SATOSHINET_POS_PREWARNING_INTERVAL=1",
		)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	h := &testHarness{
		nodeDir: nodeDir,
		p2pAddr: p2pAddr,
		rpcAddr: rpcAddr,
		logFile: logPath,
	}
	t.Cleanup(func() {
		defer e2ePhase(t, "node_close_wait")()
		require.NoError(t, h.TearDown())
		require.NoError(t, logFile.Close())
	})
	require.NoError(t, h.startProcess(cmd))
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	require.NoError(t, h.waitForRPC(ctx))
	return h
}

func (h *testHarness) startProcess(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan struct{})
	h.cmd, h.exited = cmd, exited
	go func() {
		h.exitErr = cmd.Wait()
		close(exited)
	}()
	return nil
}

func (h *testHarness) waitForRPC(ctx context.Context) error {
	conf := rpcclient.ConnConfig{
		Host:                 h.rpcAddr,
		Endpoint:             "ws",
		User:                 "user",
		Pass:                 "pass",
		DisableTLS:           true,
		DisableAutoReconnect: true,
	}
	probe := time.NewTicker(100 * time.Millisecond)
	defer probe.Stop()
	for {
		client, err := rpcclient.New(&conf, &rpcclient.NotificationHandlers{})
		if err == nil {
			if _, _, err = client.GetBestBlock(); err == nil {
				h.Client = client
				return nil
			}
			client.Shutdown()
		}
		select {
		case <-h.exited:
			return fmt.Errorf("node exited before RPC %s was ready (%v); log: %s", h.rpcAddr, h.exitErr, h.logFile)
		case <-ctx.Done():
			return fmt.Errorf("RPC %s was not ready: %w (last probe: %v); log: %s", h.rpcAddr, ctx.Err(), err, h.logFile)
		case <-probe.C:
		}
	}
}

func TestSatoshiNetEarlyExit(t *testing.T) {
	artifacts := satoshinetCoreBuildArtifacts(t)
	node := &testHarness{rpcAddr: "127.0.0.1:" + spRealFreePort(t)}
	cmd := exec.Command(artifacts.coreExecutable, "--invalid-sdk-e2e-option")
	cmd.Dir = t.TempDir()
	t.Cleanup(func() { require.NoError(t, node.TearDown()) })
	require.NoError(t, node.startProcess(cmd))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.ErrorContains(t, node.waitForRPC(ctx), "exited before RPC")
	var exit *exec.ExitError
	require.ErrorAs(t, node.exitErr, &exit)
}

func (h *testHarness) IndexerURL(proxy string) (string, error) {
	host, portText, err := net.SplitHostPort(h.rpcAddr)
	if err != nil {
		return "", err
	}
	port, err := net.LookupPort("tcp", portText)
	if err != nil {
		return "", err
	}
	if proxy == "" {
		proxy = "testnet"
	}
	return fmt.Sprintf("http://%s:%d/%s", host, port+1, proxy), nil
}

func (h *testHarness) NodePID() int {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return 0
	}
	return h.cmd.Process.Pid
}

func (h *testHarness) RPCAddress() string {
	return h.rpcAddr
}

func (h *testHarness) P2PAddress() string {
	return h.p2pAddr
}

func (h *testHarness) LogFile() string {
	return h.logFile
}

func (h *testHarness) TearDown() error {
	if h.Client != nil {
		h.Client.Shutdown()
		h.Client = nil
	}
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
		<-h.exited
	}
	h.cmd = nil
	for _, file := range h.extraLogFiles {
		if file != nil {
			_ = file.Close()
		}
	}
	h.extraLogFiles = nil
	return nil
}

func restartTestHarness(t *testing.T, h *testHarness) {
	t.Helper()
	require.NotNil(t, h)
	require.NotNil(t, h.cmd)
	exe := h.cmd.Path
	args := append([]string(nil), h.cmd.Args[1:]...)
	env := append([]string(nil), h.cmd.Env...)
	dir := h.cmd.Dir
	require.NoError(t, h.TearDown())

	logFile, err := os.OpenFile(h.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.ExtraFiles = satoshinetRuntimeLocks
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	h.extraLogFiles = append(h.extraLogFiles, logFile)
	require.NoError(t, h.startProcess(cmd))
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	require.NoError(t, h.waitForRPC(ctx))
}

func nextNodeAddresses(t *testing.T) (string, string, string, string) {
	t.Helper()
	for {
		base := atomic.AddUint32(&nextHarnessPort, 5)
		if base > lastHarnessPort {
			t.Fatalf("SatoshiNet E2E port range exhausted: next block starts at %d, allowed blocks end at %d", base, lastHarnessPort)
		}
		p2p := fmt.Sprintf("127.0.0.1:%d", base)
		rpc := fmt.Sprintf("127.0.0.1:%d", base+1)
		indexer := fmt.Sprintf("127.0.0.1:%d", base+2)
		stpRPC := fmt.Sprintf("127.0.0.1:%d", base+3)
		management := fmt.Sprintf("127.0.0.1:%d", base+4)
		if portsAvailable(p2p, rpc, indexer, stpRPC, management) {
			return p2p, rpc, stpRPC, management
		}
	}
}

func portsAvailable(addrs ...string) bool {
	listeners := make([]net.Listener, 0, len(addrs))
	for _, addr := range addrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			for _, prev := range listeners {
				_ = prev.Close()
			}
			return false
		}
		listeners = append(listeners, ln)
	}
	for _, ln := range listeners {
		_ = ln.Close()
	}
	return true
}

func connectNode(from, to *testHarness) error {
	peerInfo, err := from.Client.GetPeerInfo()
	if err != nil {
		return err
	}
	numPeers := len(peerInfo)
	if err := from.Client.AddNode(to.p2pAddr, rpcclient.ANAdd); err != nil {
		return err
	}
	for i := 0; i < 200; i++ {
		peerInfo, err = from.Client.GetPeerInfo()
		if err != nil {
			return err
		}
		if len(peerInfo) > numPeers {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("node %s did not connect to %s", from.p2pAddr, to.p2pAddr)
}

func joinBlocks(nodes []*testHarness) error {
	for i := 0; i < 600; i++ {
		var prevHash *chainhash.Hash
		var prevHeight int32
		matched := true
		for _, node := range nodes {
			blockHash, blockHeight, err := node.Client.GetBestBlock()
			if err != nil {
				return err
			}
			if prevHash != nil && (*blockHash != *prevHash || blockHeight != prevHeight) {
				matched = false
				break
			}
			prevHash, prevHeight = blockHash, blockHeight
		}
		if matched {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("nodes did not sync to the same best block")
}

func satoshinetBuildArtifacts(t *testing.T) satoshinetArtifacts {
	return buildSatoshiNetTestArtifacts(t, false, "")
}

func satoshinetCoreBuildArtifacts(t *testing.T) satoshinetArtifacts {
	return buildSatoshiNetTestArtifacts(t, true, "")
}

func buildSatoshiNetTestArtifacts(t *testing.T, coreOnly bool, bundleDir string) satoshinetArtifacts {
	t.Helper()
	satoshinetBuildMu.Lock()
	defer satoshinetBuildMu.Unlock()
	coreReady := satoshinetTestArtifacts.coreExecutable != "" && satoshinetTestArtifacts.corePlugin != ""
	minerReady := satoshinetTestArtifacts.minerExecutable != "" && satoshinetTestArtifacts.minerPlugin != ""
	if coreReady && (coreOnly || minerReady) {
		return satoshinetTestArtifacts
	}
	if artifacts, prebuilt := stagePrebuiltSatoshiNetArtifacts(t, "normal", coreOnly); prebuilt {
		satoshinetTestArtifacts = artifacts
		return artifacts
	}
	defer e2ePhase(t, "node_plugin_build")()

	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	workspace := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
	satoshinetDir := filepath.Join(workspace, "satoshinet")
	require.FileExists(t, filepath.Join(satoshinetDir, "go.mod"))
	sdkPluginDir := filepath.Join(workspace, "sat20wallet", "sdk", "plugin")
	transcendPluginDir := filepath.Join(workspace, "transcend", "plugin")
	require.FileExists(t, filepath.Join(sdkPluginDir, "main.go"))
	require.FileExists(t, filepath.Join(transcendPluginDir, "main.go"))

	outputDir := bundleDir
	pluginName := "stpd-normal.so"
	if outputDir == "" {
		outputDir = filepath.Join(e2eRuntimeDirectory(t), "normal")
		pluginName = "stpd.so"
		require.NoError(t, os.MkdirAll(outputDir, 0o755))
	} else {
		require.NoError(t, os.Mkdir(outputDir, 0700))
	}

	artifacts := satoshinetArtifacts{
		coreExecutable:  filepath.Join(outputDir, "satoshinet-core-rpctest"),
		corePlugin:      filepath.Join(outputDir, pluginName),
		minerExecutable: filepath.Join(outputDir, "satoshinet-miner-rpctest"),
		minerPlugin:     filepath.Join(outputDir, "wallet.so"),
	}
	if runtime.GOOS == "windows" {
		artifacts.coreExecutable += ".exe"
		artifacts.minerExecutable += ".exe"
	}

	// Only published caches can donate files. Keep each variant's own paths so
	// prepareSatoshiNetNodeDir continues to allocate separate node slots.
	dkvsReady := dkvsNoPluginTestArtifacts.coreExecutable != "" && dkvsNoPluginTestArtifacts.corePlugin != "" &&
		dkvsNoPluginTestArtifacts.minerExecutable != "" && dkvsNoPluginTestArtifacts.minerPlugin != ""
	if !coreOnly {
		started := time.Now()
		if dkvsReady {
			copySatoshiNetRuntimeFile(t, dkvsNoPluginTestArtifacts.minerPlugin, artifacts.minerPlugin)
			copySatoshiNetRuntimeFile(t, dkvsNoPluginTestArtifacts.minerExecutable, artifacts.minerExecutable)
			t.Logf("artifact: variant=normal files=wallet.so,miner source=dkvs elapsed_seconds=%.3f", time.Since(started).Seconds())
		} else {
			cmd := exec.Command("go", "build", "-tags=rpctest", "-buildmode=plugin", "-o", artifacts.minerPlugin, "main.go")
			cmd.Dir = sdkPluginDir
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			t.Logf("artifact: variant=normal file=wallet.so source=build elapsed_seconds=%.3f", time.Since(started).Seconds())

			started = time.Now()
			cmd = exec.Command("go", "build", "-tags=rpctest,wallet_plugin", "-o", artifacts.minerExecutable, "github.com/sat20-labs/satoshinet")
			cmd.Dir = satoshinetDir
			output, err = cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			t.Logf("artifact: variant=normal file=miner source=build elapsed_seconds=%.3f", time.Since(started).Seconds())
		}
	} else {
		artifacts.minerExecutable, artifacts.minerPlugin = "", ""
	}

	if coreReady {
		// Extending coreOnly must not overwrite its valid Core pair, even if
		// building or copying the missing miner pair fails.
		artifacts.coreExecutable = satoshinetTestArtifacts.coreExecutable
		artifacts.corePlugin = satoshinetTestArtifacts.corePlugin
	} else {
		started := time.Now()
		cmd := exec.Command("go", "build", "-tags=rpctest", "-buildmode=plugin", "-o", artifacts.corePlugin, "main.go")
		cmd.Dir = transcendPluginDir
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
		t.Logf("artifact: variant=normal file=stpd.so source=build elapsed_seconds=%.3f", time.Since(started).Seconds())

		started = time.Now()
		if dkvsReady {
			copySatoshiNetRuntimeFile(t, dkvsNoPluginTestArtifacts.coreExecutable, artifacts.coreExecutable)
			t.Logf("artifact: variant=normal file=core source=dkvs elapsed_seconds=%.3f", time.Since(started).Seconds())
		} else {
			cmd = exec.Command("go", "build", "-tags=rpctest,stp_plugin", "-o", artifacts.coreExecutable, "github.com/sat20-labs/satoshinet")
			cmd.Dir = satoshinetDir
			output, err = cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			t.Logf("artifact: variant=normal file=core source=build elapsed_seconds=%.3f", time.Since(started).Seconds())
		}
	}
	satoshinetTestArtifacts = artifacts
	return satoshinetTestArtifacts
}

func satoshinetSTPMode(role string) string {
	switch role {
	case "core":
		return "server"
	case "bootstrap":
		return "bootstrap"
	default:
		return "local"
	}
}

// Each live node owns one stable slot. Its cleanup runs after newTestHarness
// has stopped and waited for the node, so the next case can safely reset state.
// Restarts do not call this function and therefore retain their configuration
// and databases. The two build variants have separate artifact roots.
func prepareSatoshiNetNodeDir(t *testing.T, artifacts satoshinetArtifacts, role string) string {
	t.Helper()
	require.Contains(t, []string{"bootstrap", "core", "miner"}, role)
	executable, plugin := artifacts.coreExecutable, artifacts.corePlugin
	if role == "miner" {
		executable, plugin = artifacts.minerExecutable, artifacts.minerPlugin
	}
	satoshinetNodeDirsMu.Lock()
	defer satoshinetNodeDirsMu.Unlock()
	var nodeDir string
	for slot := 1; ; slot++ {
		nodeDir = filepath.Join(filepath.Dir(executable), "nodes", fmt.Sprintf("%s-%d", role, slot))
		if !activeSatoshiNetNodeDirs[nodeDir] {
			activeSatoshiNetNodeDirs[nodeDir] = true
			break
		}
	}
	t.Cleanup(func() {
		satoshinetNodeDirsMu.Lock()
		defer satoshinetNodeDirsMu.Unlock()
		// Harness close/wait runs first. A retained failed slot is never reused;
		// its executables can be rebuilt and are not part of the failure scene.
		if keepFailedRuntime(t, nodeDir) {
			require.NoError(t, os.RemoveAll(filepath.Join(nodeDir, filepath.Base(executable))))
			require.NoError(t, os.RemoveAll(filepath.Join(nodeDir, filepath.Base(plugin))))
			return
		}
		// Keep verified binaries until process shutdown for successive cases.
		entries, err := os.ReadDir(nodeDir)
		require.NoError(t, err)
		for _, entry := range entries {
			if entry.Name() != filepath.Base(executable) && entry.Name() != filepath.Base(plugin) {
				require.NoError(t, os.RemoveAll(filepath.Join(nodeDir, entry.Name())))
			}
		}
		delete(activeSatoshiNetNodeDirs, nodeDir)
	})
	require.NoError(t, os.MkdirAll(nodeDir, 0o700))
	entries, err := os.ReadDir(nodeDir)
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.Name() == filepath.Base(executable) || entry.Name() == filepath.Base(plugin) {
			continue
		}
		require.NoError(t, os.RemoveAll(filepath.Join(nodeDir, entry.Name())))
	}
	copySatoshiNetRuntimeFile(t, executable, filepath.Join(nodeDir, filepath.Base(executable)))
	copySatoshiNetRuntimeFile(t, plugin, filepath.Join(nodeDir, filepath.Base(plugin)))
	return nodeDir
}

func stageSatoshiNetNodeRuntime(t *testing.T, role, mnemonic, l1IndexerHost, l2IndexerHost, rpcHost, managementHost, nodeDir string) string {
	t.Helper()
	artifacts := satoshinetBuildArtifacts(t)
	executable := artifacts.coreExecutable
	if role == "miner" {
		executable = artifacts.minerExecutable
	}

	stagedExecutable := filepath.Join(nodeDir, filepath.Base(executable))
	stageSatoshiNetNodeConfig(t, nodeDir)
	require.NoError(t, os.WriteFile(filepath.Join(nodeDir, "conf.yaml"), []byte(fmt.Sprintf(satoshinetTestConf, satoshinetSTPMode(role), l1IndexerHost, l2IndexerHost, rpcHost, managementHost, mnemonic)), 0o600))
	return stagedExecutable
}

func l2IndexerHost(t *testing.T, rpcAddr string) string {
	t.Helper()
	host, portText, err := net.SplitHostPort(rpcAddr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	return net.JoinHostPort(host, strconv.Itoa(port+1))
}

func copySatoshiNetRuntimeFile(t *testing.T, source, destination string) {
	t.Helper()
	in, err := os.Open(source)
	require.NoError(t, err)
	defer in.Close()

	info, err := in.Stat()
	require.NoError(t, err)
	// Preserve the verified file's inode and timestamps when the build has not
	// changed. Re-copying identical binaries triggers macOS verification again.
	existing, err := os.Open(destination)
	if err == nil {
		defer existing.Close()
		previous, err := existing.Stat()
		require.NoError(t, err)
		if previous.Size() == info.Size() && previous.Mode().Perm() == info.Mode().Perm() {
			sourceHash, destinationHash := sha256.New(), sha256.New()
			_, err = io.Copy(sourceHash, in)
			require.NoError(t, err)
			_, err = io.Copy(destinationHash, existing)
			require.NoError(t, err)
			if bytes.Equal(sourceHash.Sum(nil), destinationHash.Sum(nil)) {
				return
			}
			_, err = in.Seek(0, io.SeekStart)
			require.NoError(t, err)
		}
	} else {
		require.True(t, os.IsNotExist(err), "open runtime destination: %v", err)
	}
	out, err := os.CreateTemp(filepath.Dir(destination), ".runtime-*")
	require.NoError(t, err)
	defer os.Remove(out.Name())
	defer out.Close()
	require.NoError(t, out.Chmod(info.Mode().Perm()))
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())
	require.NoError(t, os.Rename(out.Name(), destination))
}

func stageSatoshiNetNodeConfig(t *testing.T, nodeDir string) {
	t.Helper()
	// The harness supplies all node settings through command-line arguments.
	// Create the default config explicitly so a staged binary does not try to
	// bootstrap it from a sample file that is intentionally not part of the
	// isolated runtime directory.
	require.NoError(t, os.WriteFile(filepath.Join(nodeDir, "satsnet.conf"),
		[]byte("[Application Options]\n"), 0o600))
}

func TestStageSatoshiNetNodeConfig(t *testing.T) {
	nodeDir := t.TempDir()
	stageSatoshiNetNodeConfig(t, nodeDir)

	path := filepath.Join(nodeDir, "satsnet.conf")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "[Application Options]\n", string(data))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func configureFastPOSTimers(t *testing.T) {
	t.Helper()
	if os.Getenv("SATOSHINET_POS_MINER_INTERVAL") == "" {
		t.Setenv("SATOSHINET_POS_MINER_INTERVAL", "1")
	}
	if os.Getenv("SATOSHINET_POS_PREWARNING_INTERVAL") == "" {
		t.Setenv("SATOSHINET_POS_PREWARNING_INTERVAL", "1")
	}
	if os.Getenv("SATOSHINET_POS_CHECKING_INTERVAL") == "" {
		t.Setenv("SATOSHINET_POS_CHECKING_INTERVAL", "1")
	}
}

func (n *realSatoshiNet) sendAndMine(t *testing.T, tx *wire.MsgTx, minHeight int32) {
	t.Helper()
	hash, err := n.Bootstrap.Client.SendRawTransaction(tx, true)
	require.NoError(t, err)
	require.Equal(t, tx.TxHash(), *hash)
	n.waitForTx(t, tx, minHeight)
}

func (n *realSatoshiNet) sendManyAndMine(t *testing.T, txs []*wire.MsgTx, minHeight int32) *wire.MsgBlock {
	t.Helper()
	require.NotEmpty(t, txs)
	for _, tx := range txs {
		hash, err := n.Bootstrap.Client.SendRawTransaction(tx, true)
		require.NoError(t, err)
		require.Equal(t, tx.TxHash(), *hash)
	}
	n.waitForTx(t, txs[len(txs)-1], minHeight)
	lastHash := txs[len(txs)-1].TxHash()
	verbose, err := n.Bootstrap.Client.GetRawTransactionVerbose(&lastHash)
	require.NoError(t, err)
	require.NotEmpty(t, verbose.BlockHash)
	blockHash, err := chainhash.NewHashFromStr(verbose.BlockHash)
	require.NoError(t, err)
	block, err := n.Bootstrap.Client.GetBlock(blockHash)
	require.NoError(t, err)
	return block
}

func (n *realSatoshiNet) waitForTx(t *testing.T, tx *wire.MsgTx, minHeight int32) {
	t.Helper()
	txHash := tx.TxHash()
	deadline := time.Now().Add(90 * time.Second)
	var lastStatus string
	for time.Now().Before(deadline) {
		verbose, err := n.Bootstrap.Client.GetRawTransactionVerbose(&txHash)
		if err == nil && verbose.Confirmations >= 1 {
			require.NoError(t, joinBlocks(n.Nodes))
			_, bestHeight, err := n.Bootstrap.Client.GetBestBlock()
			require.NoError(t, err)
			if bestHeight >= minHeight {
				return
			}
		}
		if err != nil {
			lastStatus = err.Error()
		} else {
			lastStatus = fmt.Sprintf("confirmations=%d block=%s", verbose.Confirmations, verbose.BlockHash)
		}
		// A successful lookup without a block hash means the transaction has
		// reached Bootstrap's mempool and can trigger manual block production.
		if err == nil && verbose.BlockHash == "" && !n.scheduledOnly {
			scheduled, err := n.Bootstrap.Client.GetGenerate()
			require.NoError(t, err)
			if !scheduled {
				_, err := n.Bootstrap.Client.Generate(1)
				require.NoError(t, err, "mine transaction %s (minimum height %d)", txHash, minHeight)
				continue
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("transaction %s was not mined, last status: %s", txHash, lastStatus)
}

func keyFromMnemonic(t *testing.T, mnemonic string, index uint32) *btcec.PrivateKey {
	t.Helper()
	require.True(t, bip39.IsMnemonicValid(mnemonic))
	seed := bip39.NewSeed(mnemonic, "")
	key, err := hdkeychain.NewMaster(seed, &chaincfg.TestNetParams)
	require.NoError(t, err)
	for _, child := range []uint32{
		hdkeychain.HardenedKeyStart + 86,
		hdkeychain.HardenedKeyStart,
		hdkeychain.HardenedKeyStart,
		0,
		index,
	} {
		key, err = key.Derive(child)
		require.NoError(t, err)
	}
	privKey, err := key.ECPrivKey()
	require.NoError(t, err)
	return privKey
}

func callerTaprootScript(t *testing.T, internalKey *btcec.PrivateKey) ([]byte, string, []byte, []byte) {
	t.Helper()
	redeemScript := callerSpendScript(t)
	leaf := txscript.NewBaseTapLeaf(redeemScript)
	tree := txscript.AssembleTaprootScriptTree(leaf)
	rootHash := tree.RootNode.TapHash()
	outputKey := txscript.ComputeTaprootOutputKey(internalKey.PubKey(), rootHash[:])
	addr, err := btcutil.NewAddressTaproot(schnorr.SerializePubKey(outputKey), &chaincfg.TestNetParams)
	require.NoError(t, err)
	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	control := tree.LeafMerkleProofs[0].ToControlBlock(internalKey.PubKey())
	controlBytes, err := control.ToBytes()
	require.NoError(t, err)
	return pkScript, addr.EncodeAddress(), redeemScript, controlBytes
}

func callerSpendScript(t *testing.T) []byte {
	t.Helper()
	script, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_DROP).
		AddOp(txscript.OP_TRUE).
		Script()
	require.NoError(t, err)
	return script
}

func signTaprootInputs(t *testing.T, tx *wire.MsgTx, signer *btcec.PrivateKey, redeemScript, controlBlock []byte) {
	t.Helper()
	for _, txIn := range tx.TxIn {
		txIn.SignatureScript = nil
		txIn.Witness = wire.TxWitness{
			signer.PubKey().SerializeCompressed(),
			redeemScript,
			controlBlock,
		}
	}
}

func signedAnchorScript(t *testing.T, utxo string, witnessScript []byte,
	value int64, assets wire.TxAssets, key *btcec.PrivateKey) []byte {

	t.Helper()
	invoice, err := standardAnchorScript(utxo, witnessScript, value, assets)
	require.NoError(t, err)
	sig := ecdsa.Sign(key, chainhash.HashB(invoice))
	assetsBuf, err := wire.SerializeTxAssets(&assets)
	require.NoError(t, err)
	script, err := txscript.NewScriptBuilder().
		AddData([]byte(utxo)).
		AddData(witnessScript).
		AddInt64(value).
		AddData(assetsBuf).
		AddData(sig.Serialize()).
		Script()
	require.NoError(t, err)
	return script
}

func getP2WSHScript(a, b []byte) ([]byte, []byte, error) {
	witnessScript, err := genMultiSigScript(a, b)
	if err != nil {
		return nil, nil, err
	}
	pkScript, err := witnessScriptHash(witnessScript)
	if err != nil {
		return nil, nil, err
	}
	return witnessScript, pkScript, nil
}

func genMultiSigScript(aPub, bPub []byte) ([]byte, error) {
	if len(aPub) != 33 || len(bPub) != 33 {
		return nil, fmt.Errorf("pubkey size error: compressed pubkeys only")
	}
	if bytes.Compare(aPub, bPub) == 1 {
		aPub, bPub = bPub, aPub
	}
	return txscript.NewScriptBuilder(txscript.WithScriptAllocSize(71)).
		AddOp(txscript.OP_2).
		AddData(aPub).
		AddData(bPub).
		AddOp(txscript.OP_2).
		AddOp(txscript.OP_CHECKMULTISIG).
		Script()
}

func witnessScriptHash(witnessScript []byte) ([]byte, error) {
	scriptHash := sha256.Sum256(witnessScript)
	return txscript.NewScriptBuilder(txscript.WithScriptAllocSize(34)).
		AddOp(txscript.OP_0).
		AddData(scriptHash[:]).
		Script()
}

func standardAnchorScript(fundingUtxo string, witnessScript []byte, value int64, assets wire.TxAssets) ([]byte, error) {
	assetsBuf, err := wire.SerializeTxAssets(&assets)
	if err != nil {
		return nil, err
	}
	return txscript.NewScriptBuilder().
		AddData([]byte(fundingUtxo)).
		AddData(witnessScript).
		AddInt64(value).
		AddData(assetsBuf).
		Script()
}

func buildAnchorTx(t *testing.T, lockedUtxo string, lockedValue int64, assets wire.TxAssets,
	ascendPayload string, witnessScript []byte, bootstrapKey *btcec.PrivateKey, spendScript []byte) *wire.MsgTx {

	t.Helper()
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{}, Index: wire.AnchorTxOutIndex},
		SignatureScript:  signedAnchorScript(t, lockedUtxo, witnessScript, lockedValue, assets, bootstrapKey),
	})
	tx.AddTxOut(wire.NewTxOut(lockedValue, assets, spendScript))
	ascendingScript, err := sindexercommon.NullDataScript(
		sindexercommon.CONTENT_TYPE_ASCENDING,
		[]byte(ascendPayload),
	)
	require.NoError(t, err)
	tx.AddTxOut(wire.NewTxOut(0, nil, ascendingScript))
	return tx
}

func txAsset(name string, amount int64) wire.TxAssets {
	assetName := wire.NewAssetNameFromString(name)
	return wire.TxAssets{{
		Name:   *assetName,
		Amount: *indexercommon.NewDefaultDecimal(amount),
	}}
}

func displayAsset(name string, amount string) *indexercommon.DisplayAsset {
	return displayAssetWithMeta(name, amount, 0, 0)
}

func displayAssetWithMeta(name string, amount string, precision int, bindingSat int) *indexercommon.DisplayAsset {
	assetName := indexercommon.NewAssetNameFromString(name)
	return &indexercommon.DisplayAsset{
		AssetName:  *assetName,
		Amount:     amount,
		Precision:  precision,
		BindingSat: bindingSat,
	}
}

func fakeTickerInfo(name string, amount string, precision int, bindingSat int) *indexercommon.TickerInfo {
	assetName := indexercommon.NewAssetNameFromString(name)
	return &indexercommon.TickerInfo{
		AssetName:    *assetName,
		DisplayName:  name,
		Divisibility: precision,
		Limit:        amount,
		N:            bindingSat,
		TotalMinted:  amount,
		MaxSupply:    amount,
		Status:       1,
	}
}
