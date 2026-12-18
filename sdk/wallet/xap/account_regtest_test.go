//go:build xap_account_regtest

package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/tyler-smith/go-bip39"
)

var btcPath = flag.String("xap.bitcoind", "../../../../xap-indexer/data/cache/bitcoin-download/bitcoin-31.0/bin/bitcoind", "Bitcoin Core regtest executable")

type btcRegNode struct {
	cmd      *exec.Cmd
	done     chan struct{}
	waitErr  error
	stopOnce sync.Once
	stopErr  error
	http     *http.Client
	rootURL  string
	user     string
	pass     string
	rpcPort  int
	cookie   string
}

type btcRPCReq struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type btcRPCErr struct {
	Code int `json:"code"`
}

type btcRPCResp struct {
	Result json.RawMessage `json:"result"`
	Error  *btcRPCErr      `json:"error"`
}

type btcUTXO struct {
	Confirmations int       `json:"confirmations"`
	Value         float64   `json:"value"`
	ScriptPubKey  btcScript `json:"scriptPubKey"`
}

type btcScript struct {
	Hex string `json:"hex"`
}

type btcRegFixture struct {
	mKey   []byte
	node   *btcRegNode
	root   common.Wallet
	host   *xapsdk.HostWallet
	addr   string
	script []byte
	txID   string
	vout   uint32
	value  int64
	prev   []byte
	block  string

	indexTimeout time.Duration
	indexOutput  io.Writer
}

func TestAccountBTCRegtestFundingAndReorg(t *testing.T) {
	f := newBTCRegFixture(t)
	ctx := context.Background()

	if got := f.node.tip(t, ctx); got != 102 {
		t.Fatalf("regtest height = %d, want 102", got)
	}
	utxo := f.node.utxo(t, ctx, f.txID, f.vout, false)
	if utxo == nil || utxo.Confirmations != 1 {
		t.Fatalf("P2TR funding output confirmations = %v, want 1", utxo)
	}
	if got := int64(utxo.Value * 100_000_000); got != f.value {
		t.Fatalf("P2TR funding value = %d sat, want %d", got, f.value)
	}
	if utxo.ScriptPubKey.Hex != hex.EncodeToString(f.script) {
		t.Fatal("confirmed funding output does not match the HD wallet P2TR script")
	}

	var hash string
	f.node.call(t, ctx, "", "getblockhash", []any{102}, &hash)
	if hash != f.block {
		t.Fatal("funding transaction block hash changed before reorg control")
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{f.block}, nil)
	f.node.waitTip(t, 101)
	if f.node.utxo(t, ctx, f.txID, f.vout, false) != nil {
		t.Fatal("invalidated funding output remained in the active chain UTXO view")
	}
	if !f.node.inMempool(t, ctx, f.txID) {
		t.Fatal("reorged funding transaction was not returned to the mempool")
	}

	f.node.call(t, ctx, "", "reconsiderblock", []any{f.block}, nil)
	f.node.waitTip(t, 102)
	var restored string
	f.node.call(t, ctx, "", "getblockhash", []any{102}, &restored)
	if restored != f.block {
		t.Fatal("reconsidered block did not restore the original active branch")
	}
	utxo = f.node.utxo(t, ctx, f.txID, f.vout, false)
	if utxo == nil || utxo.Confirmations != 1 {
		t.Fatalf("restored P2TR funding confirmations = %v, want 1", utxo)
	}
	t.Log("Bitcoin Core regtest funded the HD P2TR output and restored its confirmation after a real block reorg")
}

func newBTCRegFixture(t *testing.T) *btcRegFixture {
	t.Helper()
	node := startBTCNode(t)
	ctx := context.Background()

	entropy, err := bip39.NewEntropy(128)
	if err != nil {
		t.Fatalf("create ephemeral HD wallet entropy: %v", err)
	}
	mnemonic, err := bip39.NewMnemonic(entropy)
	clear(entropy)
	if err != nil {
		t.Fatalf("create ephemeral HD wallet: %v", err)
	}
	root := satwallet.NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.RegressionNetParams)
	if root == nil {
		t.Fatal("create regtest HD wallet")
	}
	host, err := xapsdk.NewHostWallet(root, 0)
	if err != nil {
		t.Fatalf("pin HD host wallet: %v", err)
	}
	key := root.GetPubKeyByIndex(0)
	if key == nil {
		t.Fatal("HD host wallet has no payment key")
	}
	script, err := satwallet.GetP2TRpkScript(key)
	if err != nil || !txscript.IsPayToTaproot(script) {
		t.Fatalf("derive HD P2TR script: %v", err)
	}
	address, err := btcutil.NewAddressTaproot(script[2:], &chaincfg.RegressionNetParams)
	if err != nil {
		t.Fatalf("encode regtest P2TR address: %v", err)
	}

	var miner string
	node.call(t, ctx, "", "createwallet", []any{"xap-funder"}, nil)
	node.call(t, ctx, "/wallet/xap-funder", "getnewaddress", []any{"", "bech32m"}, &miner)
	// Keep each synchronous block-generation RPC within the node deadline.
	// Only the first two coinbases need to pay the funding wallet.
	for height := 0; height < 101; {
		count := min(10, 101-height)
		dest := miner
		if height > 0 {
			dest = address.EncodeAddress()
		}
		var mined []string
		node.call(t, ctx, "", "generatetoaddress", []any{count, dest}, &mined)
		if len(mined) != count {
			t.Fatalf("Bitcoin Core mined %d blocks at %d, want %d", len(mined), height, count)
		}
		height += count
	}
	node.waitTip(t, 101)

	var txID string
	node.call(t, ctx, "/wallet/xap-funder", "sendtoaddress", []any{address.EncodeAddress(), 0.25}, &txID)
	var next []string
	node.call(t, ctx, "", "generatetoaddress", []any{1, miner}, &next)
	if len(next) != 1 {
		t.Fatalf("Bitcoin Core mined %d funding blocks, want 1", len(next))
	}
	node.waitTip(t, 102)
	var block string
	node.call(t, ctx, "", "getblockhash", []any{102}, &block)
	var raw string
	node.call(t, ctx, "", "getrawtransaction", []any{txID, false}, &raw)
	prev, err := hex.DecodeString(raw)
	if err != nil {
		t.Fatalf("decode confirmed funding transaction: %v", err)
	}
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(prev)); err != nil {
		t.Fatalf("parse confirmed funding transaction: %v", err)
	}
	var vout uint32
	var value int64
	found := false
	for i, out := range tx.TxOut {
		if out != nil && bytes.Equal(out.PkScript, script) {
			if found {
				t.Fatal("funding transaction has multiple outputs for the HD P2TR account")
			}
			found, vout, value = true, uint32(i), out.Value
		}
	}
	if !found || value <= 0 {
		t.Fatal("funding transaction has no positive output to the HD P2TR account")
	}
	return &btcRegFixture{node: node, root: root, host: host, addr: address.EncodeAddress(),
		script: bytes.Clone(script), txID: txID, vout: vout, value: value, prev: bytes.Clone(prev), block: block}
}

func startBTCNode(t *testing.T) *btcRegNode {
	t.Helper()
	path, err := filepath.Abs(*btcPath)
	if err != nil {
		t.Fatalf("resolve Bitcoin Core path: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Mode()&0111 == 0 {
		t.Fatalf("Bitcoin Core executable is unavailable at %s", path)
	}
	rpcPort, p2pPort := btcPorts(t)
	dataDir := t.TempDir()
	args := []string{
		"-regtest=1", "-server=1", "-daemon=0", "-listen=1", "-discover=0", "-dnsseed=0",
		"-listenonion=0", "-natpmp=0", "-txindex=1", "-keypool=8", "-fallbackfee=0.00002000",
		"-rpcbind=127.0.0.1:" + strconv.Itoa(rpcPort), "-rpcallowip=127.0.0.1",
		"-rpcport=" + strconv.Itoa(rpcPort), "-bind=127.0.0.1:" + strconv.Itoa(p2pPort),
		"-port=" + strconv.Itoa(p2pPort), "-datadir=" + dataDir,
	}
	cmd := exec.Command(path, args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start owned Bitcoin Core regtest: %v", err)
	}
	node := &btcRegNode{cmd: cmd, done: make(chan struct{}), http: &http.Client{Timeout: 30 * time.Second},
		rootURL: "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(rpcPort)), rpcPort: rpcPort}
	go func() {
		node.waitErr = cmd.Wait()
		close(node.done)
	}()
	node.cookie = filepath.Join(dataDir, "regtest", ".cookie")
	t.Cleanup(func() {
		if err := node.stop(); err != nil {
			t.Errorf("stop owned Bitcoin Core regtest: %v", err)
		}
	})
	node.waitReady(t)
	return node
}

func btcPorts(t *testing.T) (int, int) {
	t.Helper()
	first, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve Bitcoin RPC port: %v", err)
	}
	second, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		first.Close()
		t.Fatalf("reserve Bitcoin P2P port: %v", err)
	}
	rpcPort := first.Addr().(*net.TCPAddr).Port
	p2pPort := second.Addr().(*net.TCPAddr).Port
	if rpcPort == p2pPort {
		second.Close()
		second, err = net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			first.Close()
			t.Fatalf("reserve distinct Bitcoin P2P port: %v", err)
		}
		p2pPort = second.Addr().(*net.TCPAddr).Port
	}
	first.Close()
	second.Close()
	return rpcPort, p2pPort
}

func (n *btcRegNode) waitReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-n.done:
			t.Fatalf("owned Bitcoin Core exited before RPC became ready")
		default:
		}
		cookie, err := os.ReadFile(n.cookie)
		if err == nil {
			parts := strings.SplitN(strings.TrimSpace(string(cookie)), ":", 2)
			if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
				n.user, n.pass = parts[0], parts[1]
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				var info struct {
					Chain string `json:"chain"`
				}
				err = n.rpc(ctx, "", "getblockchaininfo", nil, &info)
				cancel()
				if err == nil && info.Chain == "regtest" {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = n.stop()
	t.Fatal("owned Bitcoin Core regtest RPC did not become ready")
}

func (n *btcRegNode) call(t *testing.T, ctx context.Context, path, method string, params []any, out any) {
	t.Helper()
	if err := n.rpc(ctx, path, method, params, out); err != nil {
		t.Fatalf("Bitcoin RPC %s failed: %v", method, err)
	}
}

func (n *btcRegNode) rpc(ctx context.Context, path, method string, params []any, out any) error {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(btcRPCReq{JSONRPC: "1.0", ID: "xap-account-regtest", Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("encode request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.rootURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(n.user, n.pass)
	resp, err := n.http.Do(req)
	if err != nil {
		return fmt.Errorf("connect to owned loopback node: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP status %d", resp.StatusCode)
	}
	var reply btcRPCResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&reply); err != nil {
		return fmt.Errorf("decode response")
	}
	if reply.Error != nil {
		return fmt.Errorf("node error code %d", reply.Error.Code)
	}
	if out != nil {
		if err := json.Unmarshal(reply.Result, out); err != nil {
			return fmt.Errorf("decode result")
		}
	}
	return nil
}

func (n *btcRegNode) tip(t *testing.T, ctx context.Context) int {
	t.Helper()
	var height int
	n.call(t, ctx, "", "getblockcount", nil, &height)
	return height
}

func (n *btcRegNode) waitTip(t *testing.T, height int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var got int
		err := n.rpc(ctx, "", "getblockcount", nil, &got)
		cancel()
		if err == nil && got == height {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("Bitcoin regtest did not reach height %d", height)
}

func (n *btcRegNode) utxo(t *testing.T, ctx context.Context, txID string, vout uint32, mem bool) *btcUTXO {
	t.Helper()
	var raw json.RawMessage
	n.call(t, ctx, "", "gettxout", []any{txID, vout, mem}, &raw)
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	var utxo btcUTXO
	if err := json.Unmarshal(raw, &utxo); err != nil {
		t.Fatalf("decode Bitcoin UTXO result: %v", err)
	}
	return &utxo
}

func (n *btcRegNode) inMempool(t *testing.T, ctx context.Context, txID string) bool {
	t.Helper()
	var txs []string
	n.call(t, ctx, "", "getrawmempool", nil, &txs)
	for _, item := range txs {
		if item == txID {
			return true
		}
	}
	return false
}

func (n *btcRegNode) stop() error {
	n.stopOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = n.rpc(ctx, "", "stop", nil, nil)
		cancel()
		select {
		case <-n.done:
			if n.waitErr != nil {
				n.stopErr = fmt.Errorf("node exit: %w", n.waitErr)
			}
		case <-time.After(10 * time.Second):
			n.stopErr = errors.New("node did not stop after RPC shutdown")
			if n.cmd.Process != nil {
				if err := n.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					n.stopErr = fmt.Errorf("stop timeout and process kill failed: %w", err)
				}
			}
			<-n.done
		}
	})
	return n.stopErr
}

func (n *btcRegNode) rpcURI() string {
	u := url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(n.rpcPort))}
	u.User = url.UserPassword(n.user, n.pass)
	return u.String()
}
