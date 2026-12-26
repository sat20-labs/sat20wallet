//go:build xap_account_regtest && xap_plan_chain && xap_wasm_bench

package xap_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	eth "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcjson"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/xaplocal"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

var webStack = flag.Bool("web.stack", false, "use the full local node, L1 and standalone account service")

func l1Height(ctx context.Context) int {
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(c, http.MethodGet, "http://127.0.0.1:30143/btc/regtest/bestheight", nil)
	if err != nil {
		return -1
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return -1
	}
	defer res.Body.Close()
	var v struct {
		Code int
		Data struct{ Height int }
	}
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&v) != nil || v.Code != 0 {
		return -1
	}
	return v.Data.Height
}

func waitL1(t *testing.T, h int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	for {
		if at := l1Height(ctx); at == h {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("L1 did not reach %d", h)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// The first ten coinbases belong to xap-funder. Reward 3 was immature
// when the initial funding transaction was mined at 102. By 120 it is
// mature, outside Vintage, and its interior is still independently checked.
func stackReward(t *testing.T, r *planChainRun, l1 *wallet.IndexerClient) *wallet.TxOutput {
	t.Helper()
	ctx, n := t.Context(), r.f.node
	h := n.tip(t, ctx)
	if h != 120 {
		t.Fatalf("BTC height before stack funding = %d, want 120", h)
	}
	waitL1(t, h)
	const reward = 3
	var hash string
	n.call(t, ctx, "", "getblockhash", []any{reward}, &hash)
	var block struct {
		Height, Confirmations int
		Tx                    []string
	}
	n.call(t, ctx, "", "getblock", []any{hash, 1}, &block)
	if block.Height != reward || block.Confirmations != h-reward+1 || block.Confirmations < int(chaincfg.RegressionNetParams.CoinbaseMaturity) || len(block.Tx) != 1 {
		t.Fatal("wrong reward height or immature stack funding")
	}
	point := block.Tx[0] + ":0"
	source, err := l1.GetTxOutput(point)
	planOK(t, err)
	if source == nil || source.OutPointStr != point {
		t.Fatal("missing xap-funder reward at BTC 3")
	}
	return source
}

func fundStackSats(t *testing.T, r *planChainRun, addr string, lock []byte) (int, map[string]int64) {
	t.Helper()
	started := time.Now()
	ctx, n := t.Context(), r.f.node
	l1 := wallet.NewIndexerClient("http", "127.0.0.1:30143", "btc/regtest", &wallet.NetClient{Client: n.http})
	source := stackReward(t, r, l1)

	// Keep the rare prefix and change with the miner.
	const prefix, amount, fee = 330, 100_000, 1000
	_, tail, err := source.Cut(prefix)
	planOK(t, err)
	coins, change, err := tail.Cut(2 * amount)
	planOK(t, err)
	if len(coins.Assets) != 0 || change == nil || change.Value() <= fee {
		t.Fatal("BTC 3 reward lacks two plain fee outputs and change")
	}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(source.OutPoint(), nil, nil))
	tx.AddTxOut(wire.NewTxOut(prefix, source.OutValue.PkScript))
	tx.AddTxOut(wire.NewTxOut(amount, lock))
	tx.AddTxOut(wire.NewTxOut(amount, lock))
	tx.AddTxOut(wire.NewTxOut(change.Value()-fee, source.OutValue.PkScript))
	var signed struct {
		Hex      string
		Complete bool
	}
	n.call(t, ctx, "/wallet/xap-funder", "signrawtransactionwithwallet", []any{hex.EncodeToString(boundaryBytes(t, tx))}, &signed)
	if !signed.Complete {
		t.Fatal("incomplete signature on stack funding")
	}
	var id string
	n.call(t, ctx, "", "sendrawtransaction", []any{signed.Hex}, &id)
	if id != tx.TxHash().String() {
		t.Fatal("stack funding txid changed")
	}
	acctBlocks(t, r.f, 1)
	const height = 121
	waitL1(t, height)
	rows, err := l1.GetCompleteL1PlainOutputs(addr)
	planOK(t, err)
	plain := make(map[string]int64)
	for _, row := range rows {
		if row == nil || len(row.Assets) != 0 || !bytes.Equal(row.PkScript, lock) {
			t.Fatal("unexpected L1 plain output for the payer")
		}
		if h, _, _ := common.FromUtxoId(row.UtxoId); h != height {
			t.Fatalf("plain funding confirmed at BTC %d, want %d", h, height)
		}
		plain[row.OutPoint] = row.Value
	}
	if len(rows) != 2 || plain[id+":1"] != amount || plain[id+":2"] != amount {
		t.Fatalf("L1 returned %d plain outputs, want both 100000 sat funding outputs", len(rows))
	}
	t.Logf("BTC 120 to %d, L1 confirmed two plain fee outputs in %v", height, time.Since(started))
	return height, plain
}

// Reuse the existing rpctest-only bootstrap and plugin. The browser reads
// actual L1 classification. All submitted transactions go to cmd/plan.
func startStack(t *testing.T, r *planChainRun) (indexapi.AccountStatus, func(), func()) {
	t.Helper()
	r.stop()
	ctx := t.Context()
	root := *webDir
	path := func(names ...string) string { return filepath.Join(root, filepath.Join(names...)) }
	for _, port := range []int{30143, 18088, 4179} {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		planOK(t, err)
		planOK(t, l.Close())
	}
	write := func(name, body string) { planOK(t, os.WriteFile(path(name), []byte(body), 0600)) }
	launch := func(cmd *exec.Cmd, ready func() bool) func() {
		cmd.Dir = filepath.Dir(cmd.Path)
		log, err := os.OpenFile(cmd.Path+".log", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		planOK(t, err)
		defer log.Close()
		cmd.Stdout, cmd.Stderr = log, log
		// The plugin's full log can contain private fixture data. Keep
		// only known startup milestones in the test report on failure.
		t.Cleanup(func() {
			if !t.Failed() {
				return
			}
			raw, err := os.ReadFile(cmd.Path + ".log")
			if err != nil {
				return
			}
			lines := strings.ToLower(string(raw))
			for _, marker := range []string{"rpc started", "config file:", "failed to decode", "failed to open", "address already in use", "invalid chain", "connection refused", "plugin.open", "different version", "unknown flag", "wallet started", "pos miner started", "unauthorized", "panic:", "fatal error", "not ready", "exiting"} {
				if strings.Contains(lines, marker) {
					t.Log(filepath.Base(cmd.Path), marker)
				}
			}
		})
		t.Log("starting", filepath.Base(cmd.Path))
		return startPlanChild(t, cmd, ready)
	}
	n := r.f.node
	pub := common.GetBootstrapPubKeyForChain("regtest")
	write("l1/conf.yaml", fmt.Sprintf(`chain: regtest
db:
  path: %s
  badger_block_cache_total_mb: 64
  badger_index_cache_total_mb: 16
  badger_num_compactors: 2
  badger_flatten_workers: 1
share_rpc:
  bitcoin:
    host: 127.0.0.1
    port: %d
    user: %q
    password: %q
log:
  level: info
  path: %s
basic_index:
  period_flush_to_db: 12
rpc_service:
  addr: 127.0.0.1:30143
  proxy: btc/regtest
  log_path: %s
pubkey: %s
`, path("l1/db"), n.rpcPort, n.user, n.pass, path("l1/logs"), path("l1/logs"), pub))
	stopL1 := launch(exec.Command(path("l1/indexer"), "-env", path("l1/conf.yaml")), func() bool { return l1Height(ctx) == 115 })
	target, err := url.Parse(r.g.url)
	planOK(t, err)
	gate, err := net.Listen("tcp", "127.0.0.1:18545")
	planOK(t, err)
	proxy := &http.Server{Handler: httputil.NewSingleHostReverseProxy(target), ReadHeaderTimeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() { done <- proxy.Serve(gate) }()
	closeProxy := sync.OnceFunc(func() {
		planOK(t, proxy.Close())
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	t.Cleanup(closeProxy)
	write("eth-dev.genesis", r.g.network.Genesis+"\n")
	write("plan.toml", fmt.Sprintf("bitcoin_rpc=%q\ngas_txid=%q\ngas_precision=%d\nproofs_sha256=%q\npool_owner=%q\n[regtest.bitcoin]\nactivation_height=102\n[regtest.ethereum]\nactivation_height=1\n[regtest.satoshinet]\nactivation_height=1\n", n.rpcURI(), r.id, acctGasPrec, *webPin, indexapi.Hex(r.native.poolOwner)))
	args := []string{"-data", root, "-config", path("plan.toml")}
	init := exec.CommandContext(ctx, path("service"), append(args, "-init")...)
	init.Stderr = os.Stderr
	planOK(t, init.Run())
	link, err := xaplocal.Open(path("plan"))
	planOK(t, err)
	port, _ := btcPorts(t)
	write("node/conf.yaml", fmt.Sprintf(`env: dev
chain: regtest
mode: local
log: info
db: ""
indexer_layer1:
  scheme: http
  host: 127.0.0.1:30143
  proxy: btc/regtest
indexer_layer2:
  scheme: http
  host: 127.0.0.1:%d
  proxy: regtest
rpc:
  scheme: http
  host: 127.0.0.1:1
  proxy: regtest
wallet:
  mode: local
  password: rpctest
peers:
  - b@%s@http://127.0.0.1:1/regtest
`, port+1, pub))
	// Use only the pre-existing disposable local role of the native runner.
	fixture := exec.CommandContext(ctx, "python3", "-c", "import runpy; print(runpy.run_path('../../../../xap-indexer/scripts/satoshinet-regtest.py')['BOOTSTRAP'])")
	words, err := fixture.Output()
	planOK(t, err)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	node := exec.Command(path("node/satoshinet"), "--regtest", "--notls", "--nolisten", "--nodnsseed", "--maxpeers=0", "--txindex", "--generate", "--homedir="+path("node/data"), "--datadir="+path("node/data"), "--logdir="+path("node/logs"), "--rpclisten="+addr, "--rpcuser=user", "--rpcpass=pass", "--miningpubkey="+pub, "--indexerscheme=http", "--indexerhost=127.0.0.1:30143", "--indexerproxy=btc/regtest", "--xapplan="+path("plan"))
	for _, name := range []string{"PATH", "HOME", "TMPDIR", "LANG"} {
		if v, ok := os.LookupEnv(name); ok {
			node.Env = append(node.Env, name+"="+v)
		}
	}
	node.Env = append(node.Env, "SATOSHINET_RPCTEST_NODE_ROLE=bootstrap", "SATOSHINET_RPCTEST_STP_MNEMONIC="+strings.TrimSpace(string(words)), "SATOSHINET_RPCTEST_STP_PASSWORD=rpctest")
	clear(words)
	archive := xaplocal.Native{Context: ctx, Peer: link.Peer(xaplocal.Archive)}
	stopNode := launch(node, func() bool { return archive.Tip().Hash != ([32]byte{}) })
	r.endpoint = "http://127.0.0.1:18088"
	r.c, err = xap.NewIndexClient(r.endpoint, link.Instance, nil)
	planOK(t, err)
	r.c, err = r.c.WithNativeM(link.Profile)
	planOK(t, err)
	startService := func() func() {
		return startPlanChild(t, exec.Command(path("service"), args...), func() bool {
			status, e := r.c.AccountStatus(ctx)
			return e == nil && status.Ready && status.Instance == link.Instance
		})
	}
	stopService := startService()
	r.stop = sync.OnceFunc(func() { stopService(); stopNode(); closeProxy(); stopL1() })
	t.Cleanup(r.stop)
	var mining bool
	rpc := "http://user:pass@" + addr
	// The miner starts asynchronously after the native indexer catches up.
	minerCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	for minerCtx.Err() == nil {
		regtestRPC(t, rpc, "getgenerate", []any{}, false, &mining)
		if mining {
			break
		}
		select {
		case <-minerCtx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	if err := minerCtx.Err(); err != nil {
		t.Fatalf("waiting for native miner getgenerate=true: %v", err)
	}
	// A single miner cannot schedule a multi-miner round. Use the
	// existing regtest RPC only while the node allows discrete blocks.
	var ignored any
	regtestRPC(t, rpc, "setgenerate", []any{false, 1}, false, &ignored)
	mine := func() {
		prev := archive.Tip()
		if prev.Hash == ([32]byte{}) {
			t.Fatal("missing native tip")
		}
		if archive.ChainParams().POSV2Active(int32(prev.Height + 1)) {
			t.Log("PoS v2 requires a multi-miner network. No block requested.")
			return
		}
		before, err := r.c.PlanProgress(ctx)
		planOK(t, err)
		parent := snhash.Hash(prev.Hash).String()
		if !before.Ready || before.Observed == nil || before.Observed.Native.Height != int64(prev.Height) ||
			before.Observed.Native.Hash != parent {
			t.Fatal("published native head does not match the mining parent")
		}
		// The node adopts the published external heads asynchronously.
		wait, cancel := context.WithTimeout(ctx, r.f.indexWait())
		defer cancel()
		var tmpl btcjson.GetBlockTemplateResult
		params := []any{btcjson.TemplateRequest{Capabilities: []string{"coinbasetxn"}}}
		for wait.Err() == nil {
			failure := regtestRPCOutcome(t, rpc, "getblocktemplate", params, false, &tmpl)
			if failure == nil {
				break
			}
			if failure.Code != -32603 || failure.Message != "Failed to create new block template: external history or ledger not ready" {
				t.Fatal("getblocktemplate rejected", failure.Code, failure.Message)
			}
			select {
			case <-wait.Done():
			case <-time.After(250 * time.Millisecond):
			}
		}
		if err := wait.Err(); err != nil {
			t.Fatalf("waiting for native block template on %s: %v", parent, err)
		}
		if tmpl.Height != int64(prev.Height+1) || tmpl.PreviousHash != parent {
			t.Fatalf("unexpected native template at %d on %s", tmpl.Height, tmpl.PreviousHash)
		}
		if tmpl.CoinbaseTxn == nil {
			t.Fatal("native template missing coinbase transaction")
		}
		var hashes []string
		regtestRPC(t, rpc, "generate", []any{1}, false, &hashes)
		liveReady(t, r.f, r.c)
		s, e := r.c.PlanProgress(ctx)
		planOK(t, e)
		if !s.Ready || s.Observed == nil || len(hashes) != 1 || s.Observed.Native.Height != int64(prev.Height+1) ||
			s.Observed.Native.Hash != hashes[0] {
			t.Fatal("native block was not indexed at its signed height and hash")
		}
		block, err := archive.BlockByHeight(int32(prev.Height + 1))
		planOK(t, err)
		msg := block.MsgBlock()
		if block.Hash().String() != hashes[0] || msg.Header.PrevBlock != prev.Hash || len(msg.Transactions) == 0 {
			t.Fatal("archived native block does not match the generated block and parent")
		}
		tips, err := chainview.ReadCommitment(link.Chains(), prev.Height+1, msg.Transactions[0].TxOut)
		planOK(t, err)
		wantBTC, wantETH := before.Observed.Bitcoin.Height, before.Observed.Ethereum.Height
		if len(tips) != 2 || tips[0].Height != uint64(wantBTC) || tips[1].Height != uint64(wantETH) {
			t.Fatalf("native commitment %v, want BTC %d ETH %d", tips, wantBTC, wantETH)
		}
	}
	t.Log("independent L1, Geth, Core, native node and XAP ready")
	return acctReady(t, r.f, r.c, 115), func() {
		stopService()
		stopService = startService()
	}, mine
}

// Exercise native ETH with two unrelated browser HD wallets. Only the
// host process can access the temporary local Geth funding account.
func stackPayment(t *testing.T, r *planChainRun, send *json.Encoder, read func(string) webReply) {
	t.Helper()
	pair := read("ethPair")
	if !eth.IsHexAddress(pair.From) || !eth.IsHexAddress(pair.To) || strings.EqualFold(pair.From, pair.To) {
		t.Fatal("expected two Ethereum wallets")
	}
	var dev []string
	regtestRPC(t, r.g.url, "eth_accounts", []any{}, false, &dev)
	if len(dev) == 0 {
		t.Fatal("missing regtest Ethereum funding account")
	}
	var id string
	regtestRPC(t, r.g.url, "eth_sendTransaction", []any{map[string]string{
		"from": dev[0], "to": pair.From, "value": "0xde0b6b3a7640000", "gas": "0x5208"}}, false, &id)
	r.g.receipt(t, id)
	planOK(t, send.Encode(map[string]string{"Action": "ethReady"}))
	payment := read("ethSend")
	height := r.g.receipt(t, payment.TxID)
	var receipt struct {
		From, To          string
		GasUsed, Type     hexutil.Uint64
		EffectiveGasPrice hexutil.Big
	}
	regtestRPC(t, r.g.url, "eth_getTransactionReceipt", []any{payment.TxID}, false, &receipt)
	if !strings.EqualFold(receipt.From, pair.From) || !strings.EqualFold(receipt.To, pair.To) ||
		receipt.Type != 2 || receipt.GasUsed != 21000 || receipt.EffectiveGasPrice.ToInt().Sign() <= 0 {
		t.Fatal("unexpected ETH sender, recipient or fee")
	}
	fee := new(big.Int).Mul(receipt.EffectiveGasPrice.ToInt(), big.NewInt(21000))
	value := big.NewInt(125000000000000000)
	remaining := new(big.Int).Sub(big.NewInt(1000000000000000000), value)
	remaining.Sub(remaining, fee)
	for address, want := range map[string]*big.Int{pair.From: remaining, pair.To: value} {
		var got hexutil.Big
		regtestRPC(t, r.g.url, "eth_getBalance", []any{address, "latest"}, false, &got)
		if got.ToInt().Cmp(want) != 0 {
			t.Fatal("ETH payment balance mismatch")
		}
	}
	t.Logf("PWA ETH included at %d, amount=0.125 ETH gas=21000 fee=%s wei", height, fee)
	planOK(t, send.Encode(map[string]any{"Action": "ethPaid", "Fee": fee.String(), "Height": height, "Remaining": remaining.String()}))
	read("ethDone")
}

func sealStackETH(t *testing.T, r *planChainRun) {
	t.Helper()
	var height hexutil.Uint64
	regtestRPC(t, r.g.url, "eth_blockNumber", []any{}, false, &height)
	want := r.sealThrough(t, uint64(height)+1)
	liveReady(t, r.f, r.c)
	s, err := r.c.PlanProgress(t.Context())
	planOK(t, err)
	if !s.Ready || s.Observed == nil || s.Observed.Ethereum.Height != int64(want.Height) ||
		s.Observed.Ethereum.Hash != indexapi.Hex(want.Hash) {
		t.Fatal("Geth block did not match the published ETH head")
	}
}

// Manual sessions own their nodes and terminate on EOF. Keep the node
// RPC authentication in the test process, separate from the browser.
func serveStack(t *testing.T, r *planChainRun, mineNative func()) {
	t.Helper()
	t.Log("Temporary PWA http://127.0.0.1:4179/  XAP http://127.0.0.1:18088/v1/xap/account/status")
	t.Log("Local regtest only. Enter btc, eth or native for a block, status to check readiness or quit to shut down.")
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		switch strings.TrimSpace(input.Text()) {
		case "btc":
			acctBlocks(t, r.f, 1)
			h := r.f.node.tip(t, t.Context())
			waitL1(t, h)
			acctReady(t, r.f, r.c, int64(h))
		case "eth":
			sealStackETH(t, r)
		case "native":
			mineNative()
		case "quit":
			return
		case "status":
			s, err := r.c.PlanProgress(t.Context())
			if err != nil || s.Observed == nil {
				t.Logf("waiting for indexer, reason=%s err=%v", s.Reason, err)
				continue
			}
			v := s.Observed
			t.Logf("ready=%v BTC=%d ETH=%d SatoshiNet=%d reason=%s", s.Ready, v.Bitcoin.Height, v.Ethereum.Height, v.Native.Height, s.Reason)
		default:
			t.Log("btc | eth | native | status | quit")
		}
	}
	planOK(t, input.Err())
}
