//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	ethcommon "github.com/ethereum/go-ethereum/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snbtcec "github.com/sat20-labs/satoshinet/btcec"
	snjson "github.com/sat20-labs/satoshinet/btcjson"
	snbtcutil "github.com/sat20-labs/satoshinet/btcutil"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/config"
	ethraw "github.com/sat20-labs/xap-indexer/indexer/ethereum"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var ethBTCOnly = flag.Bool("xap.eth-btc-direct", false, "exercise only the BTC foreign destination for the ETH departure")

const (
	ethSNLaunchEnv = "SATOSHINET_XAP_ETH_T_"
	ethSNStampName = "compact-native-eth-sn-t-session"
	ethSNStamp     = "XAP-SDK-ETH-SN-NATIVE-T-1\n"
	ethSNReport    = "compact-native-eth-sn-t-report.json"
	ethSNFullGas   = 5000
	ethSNMintFee   = 120
)

func (c *compactLive) ethSNSeedGas() *big.Int {
	if c.ethFull != nil {
		return c.etFixtureGas(ethSNFullGas + ethSNMintFee + 2*etFullPayFee + etFullMint.shape().fee + etFullMix.shape().fee)
	}
	return c.etFixtureGas(etFixtureFundingWhole)
}

func ethSNOwnedDir(t *testing.T, prepared bool) (string, string) {
	t.Helper()
	mode, set := os.LookupEnv(ethSNMode)
	if !set || mode == "0" {
		t.Skip("explicit named Ethereum to SatoshiNet native T fixture required")
	}
	if mode != "1" || os.Getenv("XAP_SDK_COMPACT") != "1" || os.Getenv("XAP_SDK_BTC_SN") != "1" || os.Getenv("XAP_SDK_G19_ETHEREUM") != "1" {
		t.Fatal("ETH→SN requires the exact named owned three-host runner")
	}
	for _, name := range []string{"XAP_SDK_ET", etLocalTEnv, compactNativeMMode, "XAP_SDK_BTC_NATIVE_M2", compactNativeFMode,
		compactNativeTMode, compactNativeTETHD3Mode, "XAP_DEPLOYMENT", "XAP_DEPLOYMENT_BOUNDARY", "XAP_GAS_MULTIBATCH", "XAP_PSXT"} {
		if v, exists := os.LookupEnv(name); exists && v != "0" {
			t.Fatal("ETH→SN cannot share or fall back to another independent profile", name)
		}
	}
	if os.Getenv("XAP_SDK_BTC_NATIVE_T_D3") != "" || os.Getenv("XAP_SDK_ET_TOPOLOGY") != "" {
		t.Fatal("ETH→SN cannot use the old T/D3 or E-T topology")
	}
	dir := regtestRunDir(t)
	phys, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	if filepath.Dir(phys) != "/private/tmp" || !strings.HasPrefix(filepath.Base(phys), "xap-sdk-btc-sn.") {
		t.Fatal("ETH→SN requires a fresh owned physical scenario")
	}
	checkCompactFOwned(t, phys, os.ModeDir, 0700)
	mark := filepath.Join(phys, ethSNStampName)
	if prepared {
		if !bytes.Equal(etD3ReadOwned(t, mark, len(ethSNStamp)), []byte(ethSNStamp)) {
			t.Fatal("ETH→SN was not prepared as its own named case")
		}
	} else if _, err := os.Lstat(mark); !os.IsNotExist(err) {
		t.Fatal("ETH→SN preparation requires an unused named marker")
	}
	for _, part := range []string{ethSNLiveData, ethSNColdData, ethBTCFColdData, ethMixedColdData,
		btcD3RejectColdData, btcMixedColdData, ethSNReport, "compact-networks.toml", "es"} {
		if _, err := os.Lstat(filepath.Join(phys, part)); !os.IsNotExist(err) {
			t.Fatal("ETH→SN requires unused source/cold fixture paths", part)
		}
	}
	return dir, phys
}

// Each independent BTC funding spend starts with its own matured GAS mint.
func ethSNBatchCount(semi, full bool) int {
	if semi {
		return compactETMaxBTCBatches
	}
	if full {
		return 8
	}
	return 6
}

func TestCompactPrepareNativeETHSNT(t *testing.T) {
	dir, phys := ethSNOwnedDir(t, false)
	semi := checkETSemiSelection(t)
	full := checkETFullMode(t)
	prepareCompactRegtest(t, func(m *config.CompactParameters, path string) {
		b := m.Gas.Registration.Definition.MintAmount
		cap := m.Gas.Registration.Definition.Supply
		if !etD3ManifestOK(*m) || b == nil || b.Sign() <= 0 || cap == nil || cap.Cmp(b) != 0 {
			t.Fatal("ETH→SN must prepare only stock Compact and one explicitly known Gas batch definition")
		}
		m.Gas.Registration.Definition.Supply = new(big.Int).Mul(b, big.NewInt(int64(ethSNBatchCount(semi, full))))
		if !semi && !full {
			wallet := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
			script, err := satwallet.GetP2TRpkScript(wallet.GetPubKeyByIndex(5))
			compactOK(t, err)
			m.Gas.Pool.Owner = sha256.Sum256(script)
		}
		for _, layout := range ethSNLayouts(semi, full) {
			raw, digest, err := txcore.PrepareSemiDevelopment(layout, m.Budget)
			compactOK(t, err)
			safetySave(t, filepath.Join(path, layout.Relation()+".bin"), raw)
			m.SemiProfiles = append(m.SemiProfiles, config.SemiProfile{Layout: layout, Digest: digest})
		}
		for _, layout := range ethSNBasketLayouts() {
			_, raw, digest, err := txcore.PrepareBasketDev(layout, m.Budget)
			compactOK(t, err)
			p := config.BasketProfile{Layout: layout, Digest: digest}
			safetySave(t, filepath.Join(path, p.File()), raw)
			m.BasketProfiles = append(m.BasketProfiles, p)
		}
	})
	if current, err := filepath.EvalSymlinks(dir); err != nil || current != phys {
		t.Fatal("ETH→SN owned preparation directory changed")
	}
	if full {
		prepareETFullParameters(t, filepath.Join(phys, "compact-params"))
	}
	if semi {
		prepareETSemiParameters(t, filepath.Join(phys, "compact-params"))
	}
	safetySave(t, filepath.Join(phys, ethSNStampName), []byte(ethSNStamp))
}

func TestCompactNativeETHSNTRegtest(t *testing.T) {
	runETHSNFixture(t, ethSNReport, nil)
}

func runETHSNFixture(t *testing.T, reportName string,
	scenario func(*ethSNStock, ethSNBlock, ethSNSeed, etSemiProofs, *txcore.SemiVerifier) map[string]any) {
	dir, phys := ethSNOwnedDir(t, true)
	params := filepath.Join(phys, "compact-params")
	checkCompactFOwned(t, params, os.ModeDir, 0700)
	checkCompactFOwned(t, filepath.Join(params, "compact.gob"), 0, 0600)
	m, err := config.ReadCompactManifest(params)
	compactOK(t, err)
	b := m.Gas.Registration.Definition.MintAmount
	cap := m.Gas.Registration.Definition.Supply
	semi, full := checkETSemiSelection(t), checkETFullMode(t)
	count := ethSNBatchCount(semi, full)
	if !ethSNManifestOK(m, semi, full) || b == nil || b.Sign() <= 0 || cap == nil || cap.Cmp(new(big.Int).Mul(b, big.NewInt(int64(count)))) != 0 {
		t.Fatal("ETH→SN setup supply does not fund all independent BTC transactions")
	}
	cp := m.Profiles[0]
	checkCompactFOwned(t, filepath.Join(params, cp.File()), 0, 0600)
	p, v, err := config.LoadCompactProfile(params, cp, m.Budget)
	compactOK(t, err)
	var ethID ethereumIdentity
	compactOK(t, json.Unmarshal(etD3ReadOwned(t, filepath.Join(phys, "ethereum-identity.json"), 1024), &ethID))
	get := func(k string) string { return os.Getenv(ethSNLaunchEnv + k) }
	owner := etD3Owner{btc: get("BTC_RPC"), boot: get("BOOT_RPC"), core: get("CORE_RPC"), eth: get("ETH_RPC"), l1: get("L1_HOST"),
		point: get("L1_OUTPOINT"), bootPub: get("BOOTSTRAP_PUBKEY"), corePub: get("CORE_PUBKEY"), bootWords: get("BOOTSTRAP_MNEMONIC"),
		coreWords: get("CORE_MNEMONIC"), manifest: m, baseline: compactProof{p: p, v: v}, ethID: ethID}
	var raw []byte
	t.Cleanup(func() {
		if !t.Failed() && len(raw) != 0 {
			safetySave(t, filepath.Join(phys, reportName), raw)
		}
	})
	report := ethSNRunOwned(t, dir, phys, owner, scenario)
	raw, err = json.MarshalIndent(report, "", "  ")
	compactOK(t, err)
}

func ethSNManifestOK(m config.CompactParameters, semi, full bool) bool {
	if !slices.EqualFunc(m.BasketProfiles, ethSNBasketLayouts(), func(p config.BasketProfile, l txcore.BasketLayout) bool {
		return p.Layout.Relation() == l.Relation()
	}) {
		return false
	}
	if semi && full {
		if !ethSNJointProfilesOK(m.SemiProfiles) {
			return false
		}
		m.SemiProfiles = nil
	} else if semi {
		if !ethSNSemiProfilesOK(m.SemiProfiles) {
			return false
		}
		m.SemiProfiles = nil
	} else if full {
		if !ethSNFullSemiProfilesOK(m.SemiProfiles) {
			return false
		}
		m.SemiProfiles = nil
	}
	return etD3ManifestOK(m)
}

func ethSNBasketLayouts() []txcore.BasketLayout {
	switch {
	case *btcBasketExportCase:
		return btcBasketExportLayouts()
	case *btcReplayCase:
		return []txcore.BasketLayout{btcReplayLayout()}
	case *btcSharedCase:
		return btcSharedLayouts()
	default:
		return nil
	}
}

// These owned stock nodes use the public Indexer endpoint and ordinary RPC.
func ethSNSpawn(t *testing.T, root, role, endpoint, l1, key, words, binding, combined, p2p, tag string, mining bool) *nativeMNode {
	t.Helper()
	dir := filepath.Join(root, "satoshinet", role)
	checkCompactFOwned(t, dir, os.ModeDir, 0700)
	listen := compactFLocal(t, endpoint, true)
	args := []string{"--regtest", "--notls", "--nodnsseed", "--txindex", "--homedir=" + filepath.Join(dir, "data"),
		"--datadir=" + filepath.Join(dir, "data"), "--logdir=" + filepath.Join(dir, "logs"), "--rpclisten=" + listen,
		"--rpcuser=user", "--rpcpass=pass", "--miningpubkey=" + key, "--indexerscheme=http", "--indexerhost=" + l1,
		"--indexerproxy=btc/regtest"}
	if p2p == "" {
		args = append(args, "--nolisten", "--maxpeers=0")
	} else if role == "node" {
		args = append(args, "--listen="+p2p, "--maxpeers=1")
	} else {
		args = append(args, "--nolisten", "--maxpeers=1", "--connect="+p2p)
	}
	if mining {
		args = append(args, "--generate")
	}
	cmd := exec.Command(filepath.Join(dir, "satoshinet-rpctest"), args...)
	cmd.Dir = dir
	cmd.Env = append(compactFBaseEnv(), "SATOSHINET_RPCTEST_STP_MNEMONIC="+words, "SATOSHINET_RPCTEST_STP_PASSWORD=rpctest",
		"SATOSHINET_RPCTEST_XAP_ETH_NATIVE_T="+binding, "SATOSHINET_RPCTEST_XAP_COMBINED="+combined)
	name := "native-eth-sn-t.log"
	path := filepath.Join(dir, name)
	flags := os.O_CREATE | os.O_EXCL | os.O_WRONLY
	if tag != "" {
		checkCompactFOwned(t, path, 0, 0600)
		flags = os.O_APPEND | os.O_WRONLY
	}
	log, err := os.OpenFile(path, flags, 0600)
	compactOK(t, err)
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	compactOK(t, cmd.Start())
	n := &nativeMNode{endpoint: endpoint, logPath: path, cmd: cmd, done: make(chan struct{})}
	go func() { n.err = cmd.Wait(); close(n.done) }()
	return n
}

func ethSNMining(t *testing.T, ctx context.Context, n *nativeMNode, want bool) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for !ethSNLogHasSince(t, n.logPath, 0, "StartWalletMgr completed") {
		select {
		case <-n.done:
			t.Fatal("owned ETH→SN SatoshiNet node exited before wallet readiness", n.err, n.logPath)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("owned ETH→SN wallet readiness deadline", n.logPath)
		}
	}
	deadline = time.Now().Add(120 * time.Second)
	for {
		select {
		case <-n.done:
			t.Fatal("owned ETH→SN SatoshiNet node exited while waiting for scheduled mining", n.err, n.logPath)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		default:
		}
		var running bool
		regtestRPC(t, n.endpoint, "getgenerate", []any{}, false, &running)
		if running == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("owned ETH→SN scheduled miner state deadline", n.logPath)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func ethSNWaitPOS(t *testing.T, ctx context.Context, n *nativeMNode, logStart int64, genesis string, height int, hash string, peers int, bootstrap bool) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for !ethSNLogHasSince(t, n.logPath, logStart, "StartWalletMgr completed") {
		select {
		case <-n.done:
			t.Fatal("owned ETH→SN node exited before wallet readiness", n.err, n.logPath)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("owned ETH→SN wallet readiness deadline", n.logPath)
		}
	}
	for {
		var got, tip string
		var gotHeight, gotPeers int
		var generating bool
		var role struct {
			IsBootstrap bool `json:"isbootstrap"`
		}
		regtestRPC(t, n.endpoint, "getblockhash", []any{0}, false, &got)
		regtestRPC(t, n.endpoint, "getblockcount", []any{}, false, &gotHeight)
		regtestRPC(t, n.endpoint, "getconnectioncount", []any{}, false, &gotPeers)
		regtestRPC(t, n.endpoint, "getgenerate", []any{}, false, &generating)
		regtestRPC(t, n.endpoint, "getnodestats", []any{}, false, &role)
		if got != genesis || gotHeight > height || role.IsBootstrap != bootstrap {
			t.Fatalf("owned ETH→SN node changed its recorded genesis, height or role: genesis=%s height=%d bootstrap=%t", got, gotHeight, role.IsBootstrap)
		}
		if gotHeight == height && gotPeers == peers && generating {
			regtestRPC(t, n.endpoint, "getblockhash", []any{height}, false, &tip)
			if tip == hash {
				return
			}
			t.Fatal("owned ETH→SN node reopened a different warm-up tip")
		}
		if time.Now().After(deadline) {
			t.Fatal("owned ETH→SN scheduled node did not reach the pinned warm-up tip, peer and miner state", n.logPath)
		}
		select {
		case <-n.done:
			t.Fatal("owned ETH→SN node exited before scheduled readiness", n.err, n.logPath)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func ethSNLogHasSince(t *testing.T, path string, offset int64, want string) bool {
	t.Helper()
	f, err := os.Open(path)
	compactOK(t, err)
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(f)
	compactOK(t, err)
	return strings.Contains(string(b), want)
}

func ethSNP2P(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	compactOK(t, err)
	address := listener.Addr().String()
	compactOK(t, listener.Close())
	return address
}

func ethSNDrain(t *testing.T, nodes ...*nativeMNode) {
	t.Helper()
	for _, n := range nodes {
		if n == nil {
			continue
		}
		select {
		case <-n.done:
			continue
		default:
		}
		var ignored any
		regtestRPC(t, n.endpoint, "stop", []any{}, false, &ignored)
	}
	deadline := time.Now().Add(35 * time.Second)
	for _, n := range nodes {
		if n == nil {
			continue
		}
		select {
		case <-n.done:
			if n.err != nil {
				t.Error("owned ordinary ETH→SN node did not stop cleanly:", n.err, n.logPath)
			}
		case <-time.After(time.Until(deadline)):
			_ = n.cmd.Process.Kill()
			<-n.done
			t.Error("owned ordinary ETH→SN node did not stop after RPC stop:", n.logPath)
		}
	}
}

type ethSNStock struct {
	owner       *compactLive
	coreIndex   *compactLive
	boot        *nativeMNode
	core        *nativeMNode
	bootstrap   snbtcec.SerializedKey
	profile     *chainreader.SatoshiNetNativeETHInboundTProfile
	snGenesis   string
	fund        nativeM2Fund
	fundScript  []byte
	ticks       []ethSNBlock
	startCold   func(string) *compactLive
	reopenLive  func() indexapi.Status
	publicIndex *ethPublicIndex
}

type ethSNBlock struct {
	height uint64
	hash   snhash.Hash
	parent snhash.Hash
	txid   snhash.Hash
	fee    int64
	index  uint32
	raw    []byte
}

func ethSNLogReplay(t *testing.T, phase string, w ethSNClaim, full *snwire.NativeXAPFrame, spend ethSNBlock, fee int64) {
	t.Helper()
	t.Logf("ETH_SN_REPLAY_COORDS phase=%s H=%s H_block=%s:%d H_slot=%d P0=%s P1=%s P2=%s R=%s R_block=%s:%d R_slot=%d R_fee_sat=0 spend_tx=%s spends=%s:1 preserves=%s:0 spend_block=%s:%d spend_parent=%s spend_slot=%d export_xap_fee=%s export_gas_fee_wei=%s spend_fee_sat=%d spend_fee_gas_units=%s",
		phase, w.transfer.hash, w.transfer.block.Hash, w.transfer.block.Height, w.transfer.slot,
		w.pouts[0].String(), w.pouts[1].String(), w.pouts[2].String(), w.r,
		w.registration.hash.String(), w.registration.height, w.registration.index,
		full.TxID(), w.r, w.r, spend.hash.String(), spend.height, spend.parent.String(), spend.index,
		w.fee, w.transfer.wei, fee, w.respendGas)
}

func ethSNCheckRBlock(c *compactLive, w ethSNClaim) [2]*snwire.TxOut {
	c.t.Helper()
	if w.registration.height == 0 || w.registration.index == 0 || len(w.registration.raw) == 0 || w.r == (snhash.Hash{}) {
		c.t.Fatal("ETH→SN R check requires the actual registration block and transaction slot")
	}
	var owned []byte
	var expected [2]*snwire.TxOut
	for _, node := range []*nativeMNode{w.seed.boot, w.seed.core} {
		hash, block, raw := nativeMSNBlock(c.t, node, int(w.registration.height), w.registration.hash.String())
		if hash != w.registration.hash || block.Header.PrevBlock != w.registration.parent || int(w.registration.index) >= len(block.Transactions) ||
			!bytes.Equal(raw, w.registration.raw) {
			c.t.Fatal("Bootstrap and Core did not read the same actual native ETH→SN registration block")
		}
		tx := block.Transactions[w.registration.index]
		if tx.TxHash() != w.r || tx.WitnessHash() != w.r || len(tx.TxOut) != len(expected) {
			c.t.Fatal("actual registration block slot does not contain the exact witnessless R with two physical outputs")
		}
		var txRaw bytes.Buffer
		compactOK(c.t, tx.Serialize(&txRaw))
		if !bytes.Equal(txRaw.Bytes(), w.base) {
			c.t.Fatal("actual registration block changed the exact signed-source-derived R bytes")
		}
		for j, out := range tx.TxOut {
			if out.Value != 0 || out.SAssets != nil || !bytes.Equal(out.PkScript, w.locks[j]) || len(out.Assets) != len(w.baskets[j]) {
				c.t.Fatalf("actual R:%d differs from its zero-sat recipient script or complete asset basket", j)
			}
			for i, got := range out.Assets {
				want := w.baskets[j][i]
				if got.Name != want.Name || got.BindingSat != want.BindingSat || got.Amount.Value == nil || want.Amount.Value == nil ||
					got.Amount.Precision != want.Amount.Precision || got.Amount.Value.Cmp(want.Amount.Value) != 0 {
					c.t.Fatalf("actual R:%d changed asset identity, amount, precision or binding", j)
				}
			}
			expected[j] = out
		}
		if owned == nil {
			owned = raw
		} else if !bytes.Equal(owned, raw) {
			c.t.Fatal("Bootstrap and Core retained different exact native registration block bytes")
		}
	}
	return expected
}

func ethSNWalletOutMatches(w ethSNClaim, index int, out *snwire.TxOut) bool {
	if index < 0 || index >= len(w.locks) || out == nil || out.Value != 0 || out.SAssets != nil ||
		!bytes.Equal(out.PkScript, w.locks[index]) || len(out.Assets) != len(w.baskets[index]) {
		return false
	}
	for i, got := range out.Assets {
		want := w.baskets[index][i]
		if got.Name != want.Name || got.BindingSat != want.BindingSat || got.Amount.Value == nil || want.Amount.Value == nil ||
			got.Amount.Precision != want.Amount.Precision || got.Amount.Value.Cmp(want.Amount.Value) != 0 {
			return false
		}
	}
	return true
}

func ethSNCheckRAt(c *compactLive, node *nativeMNode, r snhash.Hash, index uint32, live bool) {
	c.t.Helper()
	var out *snjson.GetTxOutResult
	issue := regtestRPCOutcome(c.t, node.endpoint, "gettxout", []any{r.String(), index, false}, false, &out)
	if live {
		if issue == nil || issue.Code != int(snjson.ErrRPCUnimplemented) ||
			issue.Message != "native XAP output is not available through legacy gettxout" {
			c.t.Fatalf("actual native R:%d is not live at node %s", index, node.endpoint)
		}
	} else if issue != nil || out != nil {
		c.t.Fatalf("actual native R:%d remains spendable at node %s", index, node.endpoint)
	}
}

func (x *ethSNStock) tip() (int, snhash.Hash) {
	c := x.owner
	c.t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		var bootHeight, coreHeight int
		var bootHash, coreHash string
		regtestRPC(c.t, x.boot.endpoint, "getblockcount", []any{}, false, &bootHeight)
		regtestRPC(c.t, x.boot.endpoint, "getbestblockhash", []any{}, false, &bootHash)
		regtestRPC(c.t, x.core.endpoint, "getblockcount", []any{}, false, &coreHeight)
		regtestRPC(c.t, x.core.endpoint, "getbestblockhash", []any{}, false, &coreHash)
		if bootHeight == coreHeight && bootHash == coreHash {
			hash, err := snhash.NewHashFromStr(bootHash)
			compactOK(c.t, err)
			return bootHeight, *hash
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("ordinary Bootstrap/Core do not share a current tip: boot=%d/%s core=%d/%s", bootHeight, bootHash, coreHeight, coreHash)
		}
		select {
		case <-x.boot.done:
			c.t.Fatal("Bootstrap exited while waiting for shared tip", x.boot.err, x.boot.logPath)
		case <-x.core.done:
			c.t.Fatal("Core exited while waiting for shared tip", x.core.err, x.core.logPath)
		case <-c.ctx.Done():
			c.t.Fatal(c.ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func nativeMintDraft(c *compactLive, tx *snwire.MsgTx, ticker string) (*snwire.NativeXAPFrame, snwire.NativeXAPContext) {
	c.t.Helper()
	ctx, _, _ := tx.NativeXAPFields()
	inputs := make([]*snwire.TxIn, len(tx.TxIn))
	for i, in := range tx.TxIn {
		inputs[i] = snwire.NewTxIn(&in.PreviousOutPoint, nil, nil)
		inputs[i].Sequence = in.Sequence
	}
	draft, err := snwire.NewNativeXAPSpendBase(ctx, tx.Version, inputs, tx.TxOut, []byte(ticker), tx.LockTime, c.network.Budget.Bytes)
	compactOK(c.t, err)
	return draft, ctx
}

func (x *ethSNStock) rejectNativeMint(full []byte, ticker string, tier snwire.PrivacyMode) {
	c := x.owner
	c.t.Helper()
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.DeserializeBytes(full))
	match, mint := snscript.NativeXAPPublicMintTicker(tx)
	if !mint || match != ticker || len(tx.TxOut) == 0 || tx.TxOut[0].SAssets == nil || tx.TxOut[0].SAssets.Mode != tier ||
		(tier == snwire.PrivacyModeSemi && !tx.IsNativeXAPSemiSpend()) || (tier == snwire.PrivacyModeFull && !tx.IsNativeXAPFullMove()) {
		c.t.Fatal("private MINT candidate lacks the real native output and MINT frame")
	}
	height, parent := x.tip()
	c.waitNativeFPeer(x.coreIndex)
	query := c.etQuery()
	btc := c.chain(0)
	name := indexapi.NameRequest{Query: query, Name: ticker, TickerOnly: true, Chain: &btc}
	before, err := c.client.ResolvePublicDeployment(c.ctx, name, c.network)
	compactOK(c.t, err)
	if before.Issued == nil || before.Issued.Sign() <= 0 {
		c.t.Fatal("private MINT denial requires the actually issued external asset")
	}
	ids := make([]string, len(tx.TxIn))
	for i, in := range tx.TxIn {
		ids[i] = in.PreviousOutPoint.String()
	}

	// Probe the block's native input precheck before PoS approval. Build a
	// separately hashed direct child with the exact same forbidden Full.
	_, observed, _ := nativeMSNBlock(c.t, x.boot, height, parent.String())
	header := observed.Header
	header.PrevBlock = parent
	candidate := snwire.NewMsgBlock(&header)
	compactOK(c.t, candidate.AddTransaction(observed.Transactions[0]))
	compactOK(c.t, candidate.AddTransaction(tx))
	candidate.Header.MerkleRoot = snchain.CalcMerkleRoot(snbtcutil.NewBlock(candidate).Transactions(), false)
	var encoded bytes.Buffer
	compactOK(c.t, candidate.Serialize(&encoded))

	const reason = "native XAP minting is not allowed on SatoshiNet"
	for _, node := range []*nativeMNode{x.boot, x.core} {
		var accepted string
		failure := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction", []any{hex.EncodeToString(full)}, false, &accepted)
		if failure == nil || failure.Code != -25 || failure.Message != "TX rejected: "+reason || accepted != "" {
			c.t.Fatalf("node did not reject private MINT in the pool: %v result=%s", failure, accepted)
		}
		var rejected string
		regtestRPC(c.t, node.endpoint, "submitblock", []any{hex.EncodeToString(encoded.Bytes())}, false, &rejected)
		if rejected != "rejected: "+reason {
			c.t.Fatalf("node did not reject private MINT in block preparation: %q", rejected)
		}
		var pool []string
		regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pool)
		if slices.Contains(pool, tx.TxHash().String()) {
			c.t.Fatal("rejected private MINT entered a node mempool")
		}
	}
	if gotHeight, gotParent := x.tip(); gotHeight != height || gotParent != parent {
		c.t.Fatal("private MINT candidate changed the branch")
	}
	for _, side := range []*compactLive{c, x.coreIndex} {
		q := side.etQuery()
		name.Query = q
		after, err := side.client.ResolvePublicDeployment(c.ctx, name, c.network)
		compactOK(c.t, err)
		if after.Origin.HostTxID != before.Origin.HostTxID || after.Issued == nil || after.Issued.Cmp(before.Issued) != 0 ||
			!nativeTD3InputOnChain(side, q, c.chain(1), ids, make([]bool, len(ids))) {
			c.t.Fatal("private MINT changed issuance or spent a predecessor")
		}
		if _, err := side.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: tx.TxHash().String()}); !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("rejected private MINT action lookup: %v", err)
		}
	}
	c.t.Logf("XAP_NATIVE_PRIVATE_MINT_REJECTED tier=%d txid=%s issued=%s", tier, tx.TxHash(), before.Issued)
}

func (x *ethSNStock) mine(want *snwire.MsgTx, before int, parent snhash.Hash) ethSNBlock {
	c := x.owner
	c.t.Helper()
	if x.boot == nil || x.core == nil || x.boot == x.core || x.boot.conn != nil || x.core.conn != nil {
		c.t.Fatal("ordinary ETH→SN mining requires two normal RPC nodes")
	}
	if want == nil || want.TxHash() == (snhash.Hash{}) {
		c.t.Fatal("scheduled ETH→SN mining requires an actual admitted transaction")
	}
	if before < nativeMWarmHeight || parent == (snhash.Hash{}) {
		c.t.Fatal("scheduled ETH→SN mining requires an actual shared pre-submit parent")
	}
	var parentText string
	regtestRPC(c.t, x.boot.endpoint, "getblockhash", []any{before}, false, &parentText)
	if parentText != parent.String() {
		c.t.Fatal("scheduled ETH→SN mining baseline no longer matches its observed parent")
	}
	deadline := time.Now().Add(180 * time.Second)
	scanned := before
	previous := parent
	var targetHeight int
	var hash snhash.Hash
	var block *snwire.MsgBlock
	var raw []byte
	var index uint32
	for {
		var current int
		regtestRPC(c.t, x.boot.endpoint, "getblockcount", []any{}, false, &current)
		for scanned < current {
			height := scanned + 1
			var blockHash string
			regtestRPC(c.t, x.boot.endpoint, "getblockhash", []any{height}, false, &blockHash)
			candidateHash, candidate, candidateRaw := nativeMSNBlock(c.t, x.boot, height, blockHash)
			if candidate.Header.PrevBlock != previous {
				c.t.Fatal("ordinary Bootstrap scheduled block does not extend the observed parent chain")
			}
			previous, scanned = candidateHash, height
			for i, tx := range candidate.Transactions {
				if i == 0 || tx.TxHash() != want.TxHash() {
					continue
				}
				var literal bytes.Buffer
				compactOK(c.t, tx.Serialize(&literal))
				var expected bytes.Buffer
				compactOK(c.t, want.Serialize(&expected))
				if tx.WitnessHash() != want.WitnessHash() || !bytes.Equal(literal.Bytes(), expected.Bytes()) {
					c.t.Fatal("ordinary Bootstrap block changed the exact admitted signed transaction")
				}
				targetHeight, hash, block, raw, index = height, candidateHash, candidate, candidateRaw, uint32(i)
				break
			}
			if targetHeight != 0 {
				break
			}
		}
		if targetHeight != 0 {
			break
		}
		var pool []string
		regtestRPC(c.t, x.boot.endpoint, "getrawmempool", []any{false}, false, &pool)
		if !slices.Contains(pool, want.TxHash().String()) && time.Now().After(deadline) {
			c.t.Fatalf("scheduled Bootstrap neither mined nor retained the admitted transaction %s", want.TxHash())
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("scheduled Bootstrap did not mine the admitted transaction after parent %d/%s", before, parent)
		}
		select {
		case <-x.boot.done:
			c.t.Fatal("scheduled Bootstrap exited before mining", x.boot.err, x.boot.logPath)
		case <-x.core.done:
			c.t.Fatal("scheduled Core exited before Bootstrap mining", x.core.err, x.core.logPath)
		case <-c.ctx.Done():
			c.t.Fatal(c.ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	if len(block.Transactions) < 2 || !snchain.IsCoinBaseTx(block.Transactions[0]) {
		c.t.Fatal("ordinary scheduled PoS block lacks its canonical coinbase and admitted transaction")
	}
	if block.Transactions[index].TxHash() != want.TxHash() {
		c.t.Fatal("ordinary scheduled PoS template did not retain the admitted transaction at its observed slot")
	}
	if x.profile == nil || x.snGenesis == "" {
		c.t.Fatal("scheduled SatoshiNet blocks require the pinned native ETH observation profile")
	}
	verified, err := x.profile.ReadRawBlock(chainindex.Evidence{Chain: c.chain(1), Genesis: x.snGenesis,
		Height: uint64(targetHeight), Hash: hash.String(), ParentHash: block.Header.PrevBlock.String(),
		Encoding: "satoshinet-wire", Block: raw})
	compactOK(c.t, err)
	if verified.Directory.Height != uint64(targetHeight) || verified.Directory.Hash != hash.String() ||
		verified.Directory.ParentHash != block.Header.PrevBlock.String() {
		c.t.Fatal("native ETH observation verifier changed the scheduled block identity")
	}
	var coreHeight int
	deadline = time.Now().Add(180 * time.Second)
	for {
		regtestRPC(c.t, x.core.endpoint, "getblockcount", []any{}, false, &coreHeight)
		if coreHeight >= targetHeight {
			break
		}
		if time.Now().After(deadline) {
			var tip string
			regtestRPC(c.t, x.core.endpoint, "getbestblockhash", []any{}, false, &tip)
			c.t.Fatalf("Core did not receive the exact scheduled block over normal P2P: height=%d want>=%d tip=%s block=%s",
				coreHeight, targetHeight, tip, hash)
		}
		select {
		case <-x.core.done:
			c.t.Fatal("Core exited before receiving the scheduled block over P2P", x.core.err, x.core.logPath)
		case <-c.ctx.Done():
			c.t.Fatal(c.ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	var coreHash string
	regtestRPC(c.t, x.core.endpoint, "getblockhash", []any{targetHeight}, false, &coreHash)
	if coreHash != hash.String() {
		c.t.Fatal("Core accepted a different block at the scheduled height")
	}
	_, _, coreRaw := nativeMSNBlock(c.t, x.core, targetHeight, hash.String())
	if !bytes.Equal(coreRaw, raw) {
		c.t.Fatal("Bootstrap and Core did not validate the same full approved scheduled block")
	}
	c.t.Logf("ETH_SN_SCHEDULED_BLOCK_CORE_VALIDATED height=%d hash=%s txid=%s slot=%d", targetHeight, hash, want.TxHash(), index)
	return ethSNBlock{height: uint64(targetHeight), hash: hash, parent: block.Header.PrevBlock, txid: want.TxHash(), index: index, raw: raw}
}

func (x *ethSNStock) fundingTick() *snwire.MsgTx {
	c := x.owner
	c.t.Helper()
	const fee = int64(1000)
	if x.fund.out == nil || x.fund.id.Hash == (snhash.Hash{}) || x.fund.out.Value <= fee ||
		len(x.fund.out.Assets) != 0 || x.fund.out.SAssets != nil || !bytes.Equal(x.fund.out.PkScript, x.fundScript) {
		c.t.Fatal("scheduled tick requires the currently owned, ordinary Taproot funding output")
	}
	tx := snwire.NewMsgTx(snwire.TxVersion)
	tx.AddTxIn(snwire.NewTxIn(&x.fund.id, nil, nil))
	tx.AddTxOut(snwire.NewTxOut(x.fund.out.Value-fee, nil, x.fundScript))
	fetcher := snscript.NewCannedPrevOutputFetcher(x.fund.out.PkScript, x.fund.out.Value, x.fund.out.Assets)
	hashes := snscript.NewTxSigHashes(tx, fetcher)
	key := nativeM2PayKey(c)
	defer key.Zero()
	sig, err := snscript.RawTxInTaprootSignature(tx, hashes, 0, x.fund.out.Value, x.fund.out.Assets,
		x.fund.out.PkScript, nil, snscript.SigHashDefault, key)
	compactOK(c.t, err)
	tx.TxIn[0].Witness = snwire.TxWitness{sig}
	engine, err := snscript.NewEngine(x.fund.out.PkScript, tx, 0, snscript.StandardVerifyFlags, nil, hashes,
		x.fund.out.Value, x.fund.out.Assets, fetcher)
	compactOK(c.t, err)
	compactOK(c.t, engine.Execute())
	return tx
}

func (x *ethSNStock) plain(height int, parent snhash.Hash) ethSNBlock {
	c := x.owner
	c.t.Helper()
	tx := x.fundingTick()
	before, actualParent := x.tip()
	if actualParent != parent {
		c.t.Fatal("ordinary funding tick parent differs from the shared live tip")
	}
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	var accepted string
	regtestRPC(c.t, x.boot.endpoint, "sendrawtransaction", []any{fmt.Sprintf("%x", raw.Bytes())}, false, &accepted)
	if accepted != tx.TxHash().String() {
		c.t.Fatal("Bootstrap did not accept the exact ordinary signed funding tick")
	}
	b := x.mine(tx, before, actualParent)
	if b.height != uint64(height) || b.parent != parent {
		c.t.Fatalf("ordinary SatoshiNet child mismatch: got %d/%s parent %s, want %d parent %s",
			b.height, b.hash, b.parent, height, parent)
	}
	x.fund = nativeM2Fund{id: snwire.OutPoint{Hash: tx.TxHash()}, out: tx.TxOut[0]}
	b.fee = 1000
	x.ticks = append(x.ticks, b)
	return b
}

func (x *ethSNStock) member(height int, parent, txid snhash.Hash, member []byte) ethSNBlock {
	c := x.owner
	c.t.Helper()
	r := bytes.NewReader(member)
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.Deserialize(r))
	if r.Len() != 0 || tx.TxHash() != txid || tx.WitnessHash() != txid {
		c.t.Fatal("ordinary SatoshiNet registration bytes are not the expected witnessless transaction")
	}
	before, actualParent := x.tip()
	if actualParent != parent {
		c.t.Fatal("ordinary registration parent differs from the shared live tip")
	}
	c.etBroadcast(c.chain(1), member, txid.String())
	b := x.mine(tx, before, actualParent)
	if b.height != uint64(height) || b.parent != parent || b.index == 0 {
		c.t.Fatal("ordinary Bootstrap registration block has a different height, parent, or transaction slot")
	}
	return b
}

func ethSNFund(c *compactLive) {
	c.t.Helper()
	if c.root == nil {
		c.t.Fatal("missing actually owned regtest source wallet")
	}
	var err error
	c.signer, err = xapsdk.NewHostWallet(c.root, 3)
	compactOK(c.t, err)
	a := etD3Actor(c, 3)
	c.ethWallet, c.ethAddress = a.wallet, a.addr.Hex()
	// Cover the source's two explicit EIP-1559 budgets and all 128 ordinary
	// fee caps. This is real dev funding, not protocol Gas or a fallback.
	const value = uint64(100_000_000_000_000_000)
	var accounts []string
	regtestRPC(c.t, c.eth, "eth_accounts", []any{}, false, &accounts)
	if len(accounts) != 1 || !ethcommon.IsHexAddress(accounts[0]) || ethcommon.HexToAddress(accounts[0]) == a.addr {
		c.t.Fatal("ETH→SN requires the actual independent dev faucet")
	}
	var host string
	regtestRPC(c.t, c.eth, "eth_sendTransaction", []any{map[string]any{"from": accounts[0], "to": a.addr.Hex(), "value": fmt.Sprintf("0x%x", value), "gas": "0x5208"}}, false, &host)
	r := c.ethReceipt(host)
	var tx struct{ Hash, BlockHash, From, To, Value, Input string }
	regtestRPC(c.t, c.eth, "eth_getTransactionByHash", []any{host}, false, &tx)
	var balance, code string
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{a.addr.Hex(), r.BlockNumber}, false, &balance)
	regtestRPC(c.t, c.eth, "eth_getCode", []any{a.addr.Hex(), r.BlockNumber}, false, &code)
	if tx.Hash != host || r.TransactionHash != host || tx.BlockHash != r.BlockHash || ethcommon.HexToAddress(tx.From) != ethcommon.HexToAddress(accounts[0]) ||
		ethcommon.HexToAddress(tx.To) != a.addr || tx.Input != "0x" || ethQuantity(c.t, tx.Value) != value || ethQuantity(c.t, balance) < value || code != "0x" {
		c.t.Fatal("ETH→SN sender lacks the exact actually mined native-only fee sponsorship")
	}
	script, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(3))
	compactOK(c.t, err)
	addr, err := btcutil.NewAddressTaproot(script[2:], &btcparams.RegressionNetParams)
	compactOK(c.t, err)
	regtestRPC(c.t, c.btc, "getnewaddress", []any{}, true, &c.mining)
	var funding string
	regtestRPC(c.t, c.btc, "sendtoaddress", []any{addr.EncodeAddress(), 0.05}, true, &funding)
	c.mineBTC(funding)
	c.funding[0] = c.etRawBitcoin(funding)
	var f btcwire.MsgTx
	rd := bytes.NewReader(c.funding[0])
	compactOK(c.t, f.Deserialize(rd))
	change := -1
	for i, o := range f.TxOut {
		if o.Value == 5_000_000 && bytes.Equal(o.PkScript, script) {
			if change != -1 {
				c.t.Fatal("ambiguous funded Bitcoin P2TR")
			}
			change = i
		}
	}
	if rd.Len() != 0 || f.TxHash().String() != funding || change < 0 {
		c.t.Fatal("missing actual signed Bitcoin P2TR Gas funding")
	}
	c.fundIndex[0] = uint32(change)
	c.waitHeads()
}

func (x *ethSNStock) seed(parent ethSNBlock, btcGenesis string, src *ethraw.RawIndex) ethSNSeed {
	c := x.owner
	c.t.Helper()
	ethSNFund(c)
	funds, gasRef := c.etFixedGasBatches(ethSNBatchCount(c.ethSemi != nil, c.ethFull != nil))
	forDeploy, forH := funds[0], funds[1]
	terms := asset.PublicDeployTerms{Ticker: "walletetlive", Precision: 2, Supply: big.NewInt(250), MintAmount: big.NewInt(125), MintChain: c.chain(2)}
	deploy := c.etDeployBusiness(forDeploy, terms, false)
	o := c.prepareBTCETHCombinedOriginal(forH, compactETFeeSat, c.ethSNSeedGas())
	old := o.registration
	var reg bytes.Buffer
	compactOK(c.t, old.Serialize(&reg))
	c.etBroadcast(c.chain(0), o.raw, o.hostID.String())
	b := c.mineBTC(o.hostID.String())
	h := c.tip(0)
	e, tx := nativeMBTCBlock(c, btcGenesis, h, b)
	if len(tx) != 2 || tx[1].TxHash() != o.hostID || tx[1].WitnessHash() != o.witness {
		c.t.Fatal("expected the signed BTC funding transaction in its actual mined slot")
	}
	var literal bytes.Buffer
	compactOK(c.t, tx[1].Serialize(&literal))
	if !bytes.Equal(literal.Bytes(), o.raw) {
		c.t.Fatal("BTC original changed signed bytes before paired admission")
	}
	checkSource := func(btcTip, snTip uint64) {
		c.etCheckSource(o, h, b, btcTip, snTip)
		x.coreIndex.etCheckSource(o, h, b, btcTip, snTip)
	}
	checkSource(h, parent.height)
	preseed := x.member(int(parent.height+1), parent.hash, old.TxHash(), reg.Bytes())
	checkSource(h, preseed.height)
	depth := c.etBTCDepth()
	if c.tip(0) != h+compactETBTCDepth || etD3Head(c, 0).Hash != depth[len(depth)-1] {
		c.t.Fatal("paired original BTC did not reach its exact actual H+6")
	}
	checkSource(h+compactETBTCDepth, preseed.height)
	child := x.plain(int(preseed.height+1), preseed.hash)
	var observations int
	var lastErr error
	var lastRole, lastHost, lastState, lastActionState, lastReason, lastTxID string
	var lastOutputs []string
	var lastBlock *indexapi.TransactionBlock
	var lastViewMissing bool
	defer func() {
		if c.t.Failed() && observations != 0 {
			c.t.Logf("BTC→ETH combined accepted observation: role=%s tries=%d err=%v host=%s state=%s block=%+v view_missing=%t action_state=%s reason=%s txid=%s outputs=%v",
				lastRole, observations, lastErr, lastHost, lastState, lastBlock, lastViewMissing, lastActionState, lastReason, lastTxID, lastOutputs)
		}
	}()
	btc, eth := etD3Head(c, 0), etD3Head(c, 2)
	waitAccepted := func(role string, side *compactLive) {
		lastRole, observations = role, 0
		etD3Wait(side, btc, eth, child.height, child.hash, func(q indexapi.Query) bool {
			r, err := side.etBTCMixedStatus(o)
			observations++
			lastErr, lastHost, lastState, lastBlock, lastViewMissing = err, r.HostState, r.XAPState, r.Block, r.View == nil
			lastActionState, lastReason, lastTxID, lastOutputs = "", "", "", nil
			if len(r.Actions) != 0 {
				lastActionState, lastReason, lastTxID = r.Actions[0].State, r.Actions[0].Reason, r.Actions[0].TxID
				lastOutputs = slices.Clone(r.Actions[0].SUTXOIDs)
			}
			if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
				return false
			}
			compactOK(c.t, err)
			if r.View == nil || !r.View.Equal(*q.ExpectedView) || r.XAPState != "accepted" {
				return false
			}
			if r.Block == nil || r.Block.Height != h || r.Block.Hash != b {
				c.t.Fatal("Indexer moved the accepted BTC antecedent", role)
			}
			return true
		})
	}
	waitAccepted("Bootstrap", c)
	waitAccepted("Core", x.coreIndex)
	seed := ethSNSeed{boot: x.boot, core: x.core, bootstrap: x.bootstrap,
		preseedBlock: preseed, preseedChild: child,
		btc: e, old: o, direct: funds[2], route: funds[3], deploy: deploy, gas: gasRef, src: src}
	if c.ethSemi != nil {
		seed.returnGas = funds[4]
		seed.splitGas = funds[5]
		seed.mixedGas = funds[6]
		seed.convertGas = funds[7]
		seed.mixedMFees = [2]xapsdk.BitcoinFeeInput{funds[8], funds[9]}
		seed.mixedMInput = funds[10]
	} else if c.ethFull != nil {
		seed.convertGas = funds[4]
		seed.btcMixedGas = funds[5]
		seed.fundedFAsset, seed.fundedFGas = funds[6], funds[7]
	} else {
		seed.mixedGas = funds[4]
		seed.btcMixedGas = funds[5]
	}
	return seed
}

// Build one ordinary signed spend before the cross-chain output matures.
func (x *ethSNStock) prepareSpend(w ethSNClaim, fund nativeM2Fund, q indexapi.Query) (*snwire.NativeXAPFrame, []byte, int64, *big.Int) {
	c := x.owner
	c.t.Helper()
	_, reg, rawBlock := nativeMSNBlock(c.t, x.boot, int(w.registration.height), w.registration.hash.String())
	if w.registration.index == 0 || int(w.registration.index) >= len(reg.Transactions) || reg.Transactions[w.registration.index].TxHash() != w.r ||
		len(reg.Transactions[w.registration.index].TxOut) != 2 {
		c.t.Fatal("missing actual accepted incoming transaction")
	}
	if !bytes.Equal(rawBlock, w.registration.raw) {
		c.t.Fatal("Bootstrap registration block bytes changed before the spend candidate")
	}
	prev := reg.Transactions[w.registration.index].TxOut[1]
	if prev == nil || prev.Value != 0 || !bytes.Equal(prev.PkScript, w.locks[1]) || len(prev.Assets) != len(w.baskets[1]) ||
		fund.out == nil || fund.id.Hash == (snhash.Hash{}) || !bytes.Equal(fund.out.PkScript, w.locks[1]) {
		c.t.Fatal("missing exact actual R:1 asset and owned sats funding")
	}
	g := etD3GasView(c, q, c.chain(1), w.seed.gas, 2).NativeDeployments["gas"]
	registered := make(map[snwire.AssetName]snscript.NativeXAPRegisteredAsset)
	for i, a := range prev.Assets {
		want := w.baskets[1][i]
		if a.Name != want.Name || a.BindingSat != 0 || a.Amount.Precision != want.Amount.Precision || a.Amount.Value.Cmp(want.Amount.Value) != 0 {
			c.t.Fatal("actual input basket differs from the mature accepted asset")
		}
		host := w.seed.deploy
		if a.Name.Ticker == "gas" {
			host = g.HostTxID
		}
		registered[a.Name] = snscript.NativeXAPRegisteredAsset{
			Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: host}, Precision: uint8(a.Amount.Precision)}
	}
	parent, ok := q.ExpectedView.Tip(c.chain(1))
	if !ok || parent.Height != int64(w.confirmation.height) || parent.Hash != w.confirmation.hash.String() {
		c.t.Fatal("local respend requires the actual mature parent")
	}
	rates, err := amount.FeeRatesAt(c.chain(1), uint64(parent.Height)+1)
	compactOK(c.t, err)
	quote := rates.NewFee()
	for i := 0; i < 2; i++ {
		compactOK(c.t, quote.Add(amount.FeeTransparent, true))
		compactOK(c.t, quote.Add(amount.FeeTransparent, false))
	}
	fee, err := quote.Quote(0, 0, new(big.Int))
	compactOK(c.t, err)
	if !fee.IsInt64() || fee.Int64() < 2 {
		c.t.Fatal("mixed payment requires at least two whole units of network fee")
	}
	sats := fee.Int64() / 2
	payout := prev.Assets.Clone()
	gasName := snwire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}
	gasFact, ok := registered[gasName]
	if !ok {
		c.t.Fatal("the actual registration must contain the fixed GAS asset")
	}
	gasPaid, err := amount.RescaleExact(big.NewInt(fee.Int64()-sats), 0, int(gasFact.Precision))
	compactOK(c.t, err)
	gasOut, err := payout.Find(&gasName)
	compactOK(c.t, err)
	if fund.out.Value <= sats || gasOut.Amount.Value.Cmp(gasPaid) <= 0 {
		c.t.Fatal("insufficient actual sats or GAS to fund mixed payment and change")
	}
	gasOut.Amount.Value.Sub(gasOut.Amount.Value, gasPaid)
	recipient := w.locks[0]
	ctx := snwire.NativeXAPContext{Universe: w.seed.old.universe, ExecChain: [2]byte{1, 2}}
	r := snwire.OutPoint{Hash: w.r, Index: 1}
	const cap = 32 << 10
	previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{
		r: {Output: prev, Assets: registered}, fund.id: {Output: fund.out}}
	base, err := xapsdk.PrepareNativeTransfer(ctx, uint64(parent.Height)+1,
		[]*snwire.TxIn{snwire.NewTxIn(&r, nil, nil), snwire.NewTxIn(&fund.id, nil, nil)},
		[]*snwire.TxOut{snwire.NewTxOut(0, payout, recipient),
			snwire.NewTxOut(fund.out.Value-sats, nil, fund.out.PkScript)}, previous, &gasFact,
		gasPaid, new(big.Int), 0, cap)
	compactOK(c.t, err)
	signer, err := xapsdk.NewHostWallet(c.root, nativeMRecvSub)
	compactOK(c.t, err)
	full, err := signer.SignNativeXAPTransparent(base, ctx, previous, snscript.SigHashDefault, cap)
	compactOK(c.t, err)
	var signed snwire.MsgTx
	signedReader := bytes.NewReader(full.FullBytes())
	compactOK(c.t, signed.Deserialize(signedReader))
	if signedReader.Len() != 0 || len(signed.TxIn) != 2 || signed.TxIn[0].PreviousOutPoint.Hash != w.r ||
		signed.TxIn[0].PreviousOutPoint.Index != 1 || signed.TxIn[1].PreviousOutPoint != fund.id || len(signed.TxOut) != 2 ||
		signed.TxOut[0].Value != 0 || signed.TxOut[1].Value != fund.out.Value-sats || len(signed.TxOut[1].Assets) != 0 ||
		!bytes.Equal(signed.TxOut[0].PkScript, w.locks[0]) {
		c.t.Fatal("signed local respend does not pay the exact ordinary SatoshiNet network fee")
	}
	if !c.etQuery().ExpectedView.Equal(*q.ExpectedView) {
		c.t.Fatal("signed local respend escaped its pinned view")
	}
	rawFull := full.FullBytes()
	msg := new(snwire.MsgTx)
	txReader := bytes.NewReader(rawFull)
	compactOK(c.t, msg.Deserialize(txReader))
	if txReader.Len() != 0 || msg.TxHash() != full.TxID() || msg.WitnessHash() != full.WitnessID() {
		c.t.Fatal("local respend Full is not the exact signed native transaction")
	}
	return full, bytes.Clone(rawFull), sats, gasPaid
}

func (x *ethSNStock) rejectImmature(w ethSNClaim, q indexapi.Query, full *snwire.NativeXAPFrame, raw []byte) (int, string) {
	c := x.owner
	c.t.Helper()
	if full == nil || len(raw) == 0 || !bytes.Equal(full.FullBytes(), raw) || !ethSNOutcome(c, q, w, false, false) {
		c.t.Fatal("immature spend requires the exact signed candidate and the indexed locked R:1 view")
	}
	var rejectCode int
	var rejectMessage string
	for _, node := range []*nativeMNode{x.boot, x.core} {
		ethSNCheckRAt(c, node, w.r, 0, true)
		ethSNCheckRAt(c, node, w.r, 1, true)
		var best string
		regtestRPC(c.t, node.endpoint, "getbestblockhash", []any{}, false, &best)
		if best != w.confirmation.hash.String() {
			c.t.Fatal("node parent changed before the immature spend probe")
		}
		var accepted string
		rejection := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction", []any{fmt.Sprintf("%x", raw)}, false, &accepted)
		if rejection == nil || accepted != "" || rejection.Code != -25 ||
			!strings.Contains(rejection.Message, "asset indexer is not ready at") ||
			!strings.Contains(rejection.Message, "xap_index_not_ready") {
			c.t.Fatalf("ordinary node did not reject this otherwise valid R:1 spend for source maturity: code=%v result=%s", rejection, accepted)
		}
		rejectCode, rejectMessage = rejection.Code, rejection.Message
		var pool []string
		regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pool)
		if slices.Contains(pool, full.TxID().String()) {
			c.t.Fatal("immature R:1 spend entered an ordinary node mempool")
		}
		regtestRPC(c.t, node.endpoint, "getbestblockhash", []any{}, false, &best)
		if best != w.confirmation.hash.String() {
			c.t.Fatal("rejected immature spend changed the ordinary node tip")
		}
	}
	if !ethSNOutcome(c, q, w, false, false) {
		c.t.Fatal("immature spend changed the indexed source debit or target lock")
	}
	return rejectCode, rejectMessage
}

// Submit the same bytes through the wallet's Indexer once the source reaches H+128.
func (x *ethSNStock) spend(w ethSNClaim, q indexapi.Query) (*snwire.NativeXAPFrame, ethSNBlock, int64) {
	c := x.owner
	c.t.Helper()
	full, raw, fee := w.respend, w.respendRaw, w.respendFee
	if full == nil || len(raw) == 0 || fee <= 0 || !bytes.Equal(full.FullBytes(), raw) || !ethSNOutcome(c, q, w, true, false) {
		c.t.Fatal("mature respend requires the same signed bytes and the public spendable R:1 view")
	}
	parent, ok := q.ExpectedView.Tip(c.chain(1))
	if !ok || parent.Height != int64(w.confirmation.height) || parent.Hash != w.confirmation.hash.String() {
		c.t.Fatal("mature respend requires the exact actual R+1 SatoshiNet parent")
	}
	var msg snwire.MsgTx
	reader := bytes.NewReader(raw)
	compactOK(c.t, msg.Deserialize(reader))
	if reader.Len() != 0 || msg.TxHash() != full.TxID() || msg.WitnessHash() != full.WitnessID() {
		c.t.Fatal("mature respend bytes no longer match the pre-signed Full transaction")
	}
	before, actualParent := x.tip()
	if actualParent.String() != parent.Hash {
		c.t.Fatal("mature respend parent differs from the actual shared node tip")
	}
	resp, err := c.client.BroadcastRaw(c.ctx, c.chain(1), raw, full.TxID().String())
	compactOK(c.t, err)
	if resp.Result != "submitted" || resp.HostTxID != full.TxID().String() {
		c.t.Fatalf("public Indexer did not submit the exact original mature R:1 spend: %+v", resp)
	}
	var bootPool, corePool []string
	regtestRPC(c.t, x.boot.endpoint, "getrawmempool", []any{false}, false, &bootPool)
	regtestRPC(c.t, x.core.endpoint, "getrawmempool", []any{false}, false, &corePool)
	if slices.Contains(bootPool, full.TxID().String()) && slices.Contains(corePool, full.TxID().String()) {
		c.t.Logf("ETH_SN_H128_RESEND_BOTH_POOLS txid=%s", full.TxID())
	} else {
		c.t.Logf("ETH_SN_H128_RESEND_WAITING_FOR_BLOCK txid=%s bootstrap_pool=%v core_pool=%v",
			full.TxID(), bootPool, corePool)
	}
	block := x.mine(&msg, before, actualParent)
	if block.height != uint64(parent.Height+1) || block.parent.String() != parent.Hash || block.index == 0 {
		c.t.Fatal("ordinary Bootstrap/Core did not commit the exact signed local respend as the next block")
	}
	for _, node := range []*nativeMNode{x.boot, x.core} {
		ethSNCheckRAt(c, node, w.r, 0, true)
		ethSNCheckRAt(c, node, w.r, 1, false)
		nativeTD3CheckR(c, node, full.TxID(), true)
	}
	x.fund = nativeM2Fund{id: snwire.OutPoint{Hash: full.TxID(), Index: 1}, out: msg.TxOut[1]}
	return full, block, fee
}

func ethSNRunOwned(t *testing.T, dir, phys string, owner etD3Owner,
	scenario func(*ethSNStock, ethSNBlock, ethSNSeed, etSemiProofs, *txcore.SemiVerifier) map[string]any) map[string]any {
	// Keep this orchestration frame visible in failure locations. Its callees
	// are helpers, so hiding it collapses failures into the outer test entry.
	if os.Getenv(ethSNMode) != "1" || owner.baseline.v == nil || !ethSNManifestOK(owner.manifest, checkETSemiSelection(t), checkETFullMode(t)) {
		t.Fatal("ETH→SN requires its exact named launch and real public Indexer endpoint")
	}
	seen := make(map[string]bool)
	for i, endpoint := range []string{owner.boot, owner.core, owner.btc, owner.eth, "http://" + owner.l1} {
		a := compactFLocal(t, endpoint, i < 3)
		if seen[a] {
			t.Fatal("ETH→SN requires distinct owned Bootstrap/Core/BTC/Geth/L1 endpoints")
		}
		seen[a] = true
	}
	bootPin, corePin := compactFPublicKey(t, owner.bootPub), compactFPublicKey(t, owner.corePub)
	if bootPin == corePin || owner.bootWords == "" || owner.coreWords == "" || owner.bootWords == owner.coreWords {
		t.Fatal("ETH→SN requires two independent stock node roles")
	}
	_, err := indexapi.ParseOutPoint(owner.point)
	compactOK(t, err)
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(t, err)
	m := owner.manifest
	policy, err := gas.NewPolicy(m.Gas)
	compactOK(t, err)
	if policy.Instance() != (envelope.Context{Universe: u, Chain: 2}) {
		t.Fatal("wrong actual regtest Gas source")
	}
	fp, err := owner.baseline.v.Fingerprint()
	compactOK(t, err)
	relation := indexapi.Relation{Name: m.Profiles[0].Shape.Relation(), Fingerprint: indexapi.Hex(fp)}
	scope, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	t.Cleanup(stop)
	// Reserve cleanup time within the test runner's deadline.
	deadline, bounded := t.Deadline()
	if !bounded {
		deadline = time.Now().Add(18 * time.Minute)
	}
	ctx, cancel := context.WithDeadline(scope, deadline.Add(-15*time.Second))
	t.Cleanup(cancel)
	c := &compactLive{t: t, ctx: ctx, dir: dir, btc: owner.btc, sn: owner.boot, eth: owner.eth, ethID: owner.ethID,
		manifest: m, network: xapsdk.CompactNetwork{Policy: policy, Slots: m.Slots, Budget: m.Budget},
		proofs: map[string]compactProof{relation.Name: owner.baseline}}
	hasFull, hasSemi := checkETFullMode(t), checkETSemiLive(t)
	var set *txcore.SemiVerifiers
	if hasFull || hasSemi {
		set, err = config.LoadSemiProfiles(filepath.Join(phys, "compact-params"), m.SemiProfiles, m.Budget)
		compactOK(t, err)
	}
	if hasFull {
		c.ethFull = loadETFullFixture(t)
		c.nativeMBasket = set.Lookup(txcore.NativeTToMBasketLayout().Relation())
		c.nativeMToT = set.Lookup(txcore.NativeMToTBasketLayout().Relation())
		if c.nativeMBasket == nil || c.nativeMToT == nil {
			t.Fatal("missing a pinned native basket conversion proof")
		}
	}
	var semi etSemiProofs
	var conversionProof *txcore.SemiVerifier
	if hasSemi {
		var pins []indexapi.Relation
		semi, pins = loadETSemiFixture(t)
		semi.split = set.Lookup(txcore.NativeSemiSplitLayout().Relation())
		conversionProof = set.Lookup(txcore.NativeTToMLayout().Relation())
		for _, pin := range set.Pins() {
			p := indexapi.Relation{Name: pin.Relation, Fingerprint: indexapi.Hex(pin.Fingerprint)}
			if !slices.Contains(c.nativeMBasketPins(), p) {
				pins = append(pins, p)
			}
		}
		c.ethSemi = &etSemiCase{pins: pins}
	}
	hosts, cfg := etD3HostConfig(c)
	safetySave(t, filepath.Join(phys, "compact-networks.toml"), []byte(cfg))
	private := filepath.Join(phys, "es")
	compactOK(t, os.Mkdir(private, 0700))
	checkCompactFOwned(t, private, os.ModeDir, 0700)
	coreIndex := &compactLive{t: t, ctx: ctx, dir: dir, btc: c.btc, sn: owner.core, eth: c.eth, ethID: c.ethID,
		manifest: m, network: c.network, proofs: c.proofs, ethFull: c.ethFull, ethSemi: c.ethSemi, nativeMBasket: c.nativeMBasket, nativeMToT: c.nativeMToT}
	var bootListen string
	startOwned := func(side *compactLive, data, socket string, reopen, requireEmptyPrefix bool) indexapi.Status {
		t := side.t
		dataPath := filepath.Join(phys, data)
		var listen string
		if reopen {
			checkCompactFOwned(t, dataPath, os.ModeDir, 0700)
			if side == c && c.ethSemi == nil {
				// The running Bootstrap node pins the Indexer endpoint at startup.
				listen = bootListen
				host, _, err := net.SplitHostPort(listen)
				compactOK(t, err)
				if host != "127.0.0.1" {
					t.Fatal("the reopening Indexer must retain its owned loopback endpoint")
				}
			}
		} else if _, err := os.Lstat(dataPath); !os.IsNotExist(err) {
			t.Fatal("ETH→SN independent sidecar path must be fresh")
		}
		if _, err := os.Lstat(socket); !os.IsNotExist(err) {
			t.Fatal("ETH→SN source listener path must be unused")
		}
		env := append(compactFBaseEnv(), "XAP_DEV_ASCEND_SOCKET="+socket, "XAP_NETWORK_BTC_RPC="+side.btc,
			"XAP_NETWORK_SN_RPC="+side.sn, "XAP_NETWORK_ETH_RPC="+side.eth)
		side.session = c.session // service log names share the test's sequence
		side.startETHSNSidecar(boundaryService{data: data, partial: true, btcPublic: true, ascendSocket: socket, listen: listen},
			&compactPrivateStart{bootstrap: owner.bootPub, env: env, status: compactFReadStatus, transport: compactFHTTP()})
		c.session = side.session
		if side.client == nil || side.stop == nil || side.instance == "" {
			t.Fatal("ETH→SN did not start its actual scoped Indexer")
		}
		if side == c && data == ethSNLiveData && !reopen {
			bootListen = strings.TrimPrefix(side.endpoint, "http://")
		}
		checkCompactFOwned(t, socket, os.ModeSocket, 0600)
		status, err := side.client.Status(side.ctx)
		compactOK(t, err)
		etD3VerifyIssuerPrefix(side, status, hosts, relation, requireEmptyPrefix)
		return status
	}
	bindNode := func(side *compactLive, status indexapi.Status, socket, endpoint string) (string, string) {
		var manifest, semiDir, fullDir string
		if c.ethFull != nil || c.ethSemi != nil {
			pinned, err := status.Identity.Manifest()
			compactOK(t, err)
			manifest = base64.StdEncoding.EncodeToString(pinned)
		}
		if c.ethSemi != nil || c.nativeMBasket != nil {
			semiDir = filepath.Join(phys, "compact-params")
		}
		if c.ethFull != nil {
			fullDir = filepath.Join(phys, "compact-params")
		}
		binding, err := json.Marshal(struct {
			Socket                string `json:"socket"`
			Instance              string `json:"instance"`
			BitcoinGenesis        string `json:"bitcoin_genesis"`
			Universe              string `json:"universe"`
			BootstrapPubKey       string `json:"bootstrap_pubkey"`
			EthereumSourceGenesis string `json:"ethereum_source_genesis"`
			InstanceManifest      string `json:"instance_manifest,omitempty"`
			IndexerEndpoint       string `json:"indexer_endpoint"`
			SemiParameters        string `json:"semi_parameters,omitempty"`
			FullParameters        string `json:"full_parameters,omitempty"`
		}{"", side.instance, hosts[0].Genesis, status.Identity.Universe, owner.bootPub, hosts[2].Genesis, manifest, endpoint, semiDir, fullDir})
		compactOK(t, err)
		_, combinedEnv := side.compactBTCETHSourceEnv(status.Identity, socket)
		combined, ok := strings.CutPrefix(combinedEnv, "SATOSHINET_RPCTEST_XAP_COMBINED=")
		if !ok || combined == "" {
			t.Fatal("the node's BTC→ETH source socket binding is missing")
		}
		return string(binding), combined
	}
	bootSocket, coreSocket := filepath.Join(private, "s"), filepath.Join(private, "k")
	s := startOwned(c, ethSNLiveData, bootSocket, false, true)
	coreStatus := startOwned(coreIndex, ethSNCoreData, coreSocket, false, true)
	etD3SameIssuer(coreIndex, coreStatus, s.Identity)
	for _, side := range []*compactLive{c, coreIndex} {
		status, err := side.client.Status(ctx)
		compactOK(t, err)
		if status.Ready {
			t.Fatal("XAP Indexer reported ready before its SatoshiNet node started")
		}
		_, err = side.client.CompactBlock(ctx, indexapi.ScanRequest{Chain: side.chain(1), Height: hosts[1].StartHeight, Limit: 1})
		if !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatal("XAP Indexer exposed a business query before all chain tips were indexed", err)
		}
		api, err := indexapi.NewClient(side.endpoint, side.instance, compactFHTTP())
		compactOK(t, err)
		request := indexapi.BroadcastRequest{
			HostQuery:         indexapi.HostQuery{Instance: side.instance, Chain: hosts[0].Chain, Genesis: hosts[0].Genesis},
			SignedTransaction: []byte{0},
		}
		var response indexapi.BroadcastResponse
		if err := api.Call(ctx, "/v1/xap/broadcast", request, &response); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatal("XAP Indexer forwarded Bitcoin broadcast before all chain tips were indexed", err)
		}
	}
	if c.endpoint == coreIndex.endpoint || coreStatus.LiveView.ReplayEpoch == s.LiveView.ReplayEpoch {
		t.Fatal("Bootstrap and Core must have independent running Indexers")
	}
	bootBinding, bootCombined := bindNode(c, s, bootSocket, c.endpoint)
	var publicIndex *ethPublicIndex
	coreEndpoint := coreIndex.endpoint
	if *ethRegPriorityCase {
		publicIndex = newETHPublicIndex(c, coreIndex)
		coreEndpoint = publicIndex.endpoint
	}
	coreBinding, coreCombined := bindNode(coreIndex, coreStatus, coreSocket, coreEndpoint)
	hostConfig := func(h indexapi.Host) chainreader.HostConfig {
		return chainreader.HostConfig{Chain: h.Chain, Network: h.Network, Genesis: h.Genesis, ActivationHeight: h.StartHeight}
	}
	profile, err := chainreader.NewSatoshiNetNativeETHInboundTProfile(
		hostConfig(hosts[0]), hostConfig(hosts[1]), hostConfig(hosts[2]), bootPin, u)
	compactOK(t, err)
	stock := ethSNStock{owner: c, coreIndex: coreIndex, bootstrap: bootPin, profile: profile, snGenesis: hosts[1].Genesis,
		publicIndex: publicIndex}
	t.Cleanup(func() { ethSNDrain(t, stock.boot, stock.core) })
	bootWords, coreWords := owner.bootWords, owner.coreWords
	stock.boot = ethSNSpawn(t, dir, "node", owner.boot, owner.l1, owner.bootPub, bootWords, bootBinding, bootCombined, "", "", true)
	stock.core = ethSNSpawn(t, dir, "core", owner.core, owner.l1, owner.corePub, coreWords, coreBinding, coreCombined, "", "", true)
	for _, n := range []*nativeMNode{stock.boot, stock.core} {
		ethSNMining(t, ctx, n, true)
		var ignored any
		regtestRPC(t, n.endpoint, "setgenerate", []any{false, 0}, false, &ignored)
		ethSNMining(t, ctx, n, false)
	}
	owner.bootWords, owner.coreWords = "", ""
	snGenesis := *snparams.RegressionNetParams.GenesisHash
	nativeMWaitNode(t, ctx, stock.boot, snGenesis.String(), true)
	nativeMWaitNode(t, ctx, stock.core, snGenesis.String(), false)
	c.root = satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if c.root == nil {
		t.Fatal("missing actually owned regtest source wallet")
	}
	coreIndex.root = c.root // verify the same test recipient script after its spend
	fundScript, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(nativeMRecvSub))
	compactOK(t, err)
	warm, fund := nativeMWarm(c, stock.boot, stock.core, snGenesis, owner.point, fundScript)
	stock.fund, stock.fundScript = fund, bytes.Clone(fundScript)
	p2p := ethSNP2P(t)
	bootLogInfo, err := os.Stat(stock.boot.logPath)
	compactOK(t, err)
	coreLogInfo, err := os.Stat(stock.core.logPath)
	compactOK(t, err)
	ethSNDrain(t, stock.boot, stock.core)
	stock.boot = ethSNSpawn(t, dir, "node", owner.boot, owner.l1, owner.bootPub, bootWords, bootBinding, bootCombined, p2p, "pos", true)
	stock.core = ethSNSpawn(t, dir, "core", owner.core, owner.l1, owner.corePub, coreWords, coreBinding, coreCombined, p2p, "pos", true)
	bootWords, coreWords = "", ""
	ethSNWaitPOS(t, ctx, stock.boot, bootLogInfo.Size(), snGenesis.String(), nativeMWarmHeight, warm.String(), 1, true)
	ethSNWaitPOS(t, ctx, stock.core, coreLogInfo.Size(), snGenesis.String(), nativeMWarmHeight, warm.String(), 1, false)
	activation := stock.plain(nativeMBridge, warm)
	// Include ordinary work after activation and before the BTC registration.
	parent := stock.plain(int(activation.height+1), activation.hash)
	c.waitHeads()
	coreIndex.waitHeads()
	reader, err := ethraw.NewReader(c.eth, c.ethID.ChainID, c.ethID.Genesis, hosts[2].StartHeight)
	compactOK(t, err)
	raw, err := ethraw.OpenRawIndex(filepath.Join(t.TempDir(), "eth-sn-raw"), reader, ethSNChain)
	compactOK(t, err)
	t.Cleanup(func() { compactOK(t, raw.Close()) })
	if scenario != nil {
		seed := ethSNSeed{src: raw}
		seed.btc.Genesis = hosts[0].Genesis
		stock.reopenLive = func() indexapi.Status {
			c.stop()
			return startOwned(c, ethSNLiveData, bootSocket, true, false)
		}
		stock.startCold = func(suffix string) *compactLive {
			cold := *c
			// startOwned checks the fresh directory before the service reads
			// history from the already running nodes.
			status := startOwned(&cold, ethSNColdData+suffix, filepath.Join(private, "c"+suffix), false, false)
			t.Cleanup(cold.stop)
			etD3SameIssuer(&cold, status, s.Identity)
			cold.waitHeads()
			return &cold
		}
		return scenario(&stock, parent, seed, semi, conversionProof)
	}
	t.Log("ETH→SN phase: create and settle BTC antecedent")
	seed := stock.seed(parent, hosts[0].Genesis, raw)
	coreIndex.ethWallet, coreIndex.ethAddress = c.ethWallet, c.ethAddress
	report := map[string]any{"scope": "owned Bitcoin/SatoshiNet/Geth; actual BTC→ETH antecedent; public ETH H/P, normal SatoshiNet R and child, signed native respend; independent empty replay",
		"instance": c.instance, "btc_antecedent_host": seed.old.hostID.String(), "btc_antecedent_block": seed.btc.Hash,
		"btc_public_deployment": seed.deploy, "btc_registration_block": seed.preseedBlock.hash.String(),
		"btc_registration_height": seed.preseedBlock.height, "btc_registration_slot": seed.preseedBlock.index,
		"btc_registration_child": seed.preseedChild.hash.String()}
	sameHead := func(a, b indexapi.ChainView) bool { return a.Chain == b.Chain && a.Live == b.Live }
	waitForReplay := func(side *compactLive) {
		t, ctx := side.t, side.ctx
		t.Helper()
		for {
			status, err := side.client.Status(ctx)
			compactOK(t, err)
			if status.Ready {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("genesis replay did not catch up: %v, heads %+v", ctx.Err(), status.LiveView.Chains)
			case <-time.After(time.Second):
			}
		}
	}
	if c.ethFull != nil && *ethBTCOnly {
		direct, check := stock.runETHBTCF(seed)
		check(c)
		check(coreIndex)
		coldIndex := *c
		startOwned(&coldIndex, ethBTCFColdData, filepath.Join(private, "f"), false, true)
		waitForReplay(&coldIndex)
		check(&coldIndex)
		coldIndex.stop()
		c.stop()
		startOwned(c, ethSNLiveData, bootSocket, true, false)
		check(c)
		report["scope"] = "ETH full-private mint and direct Bitcoin recipient spend; replacement Bitcoin block and cold replay"
		report["eth_to_btc_full"] = direct
		return report
	}
	if c.ethSemi != nil {
		m := ethSNRunM(c, seed, &stock, semi)
		btc := etD3Head(c, 0)
		end := func(side *compactLive) indexapi.View {
			q := etD3Wait(side, btc, m.reentry.depth, m.splitMature.height, m.splitMature.hash, func(q indexapi.Query) bool {
				for _, host := range hosts {
					genesis, ok := nativeTD3Page(side, q, host.Chain, 0, host.Genesis)
					if !ok {
						return false
					}
					if len(genesis.Actions) != 0 || genesis.TotalFee != "0" {
						t.Fatalf("unexpected XAP effect at regtest genesis on chain %d", host.Chain)
					}
				}
				return m.check(side, q)
			})
			return *q.ExpectedView
		}
		first, independent := end(c), end(coreIndex)
		// Keep the nodes' configured Indexer endpoints and Unix peer inodes
		// pinned until the last real registration is mined. The independent
		// Indexer must observe the first BTC binding before its first spend.
		coldIndex := *c
		coldSocket := filepath.Join(private, "c")
		startOwned(&coldIndex, ethSNColdData, coldSocket, false, true)
		// A genesis replay processes the full histories of three real nodes.
		// Allow the scenario's deadline for initial sync before checking the
		// ordinary per-transaction publication and exact canonical heads.
		waitForReplay(&coldIndex)
		replayed := end(&coldIndex)
		epochs := map[string]bool{first.ReplayEpoch: true}
		for _, cut := range []indexapi.View{independent, replayed} {
			if epochs[cut.ReplayEpoch] || first.Instance != cut.Instance || !slices.EqualFunc(first.Chains, cut.Chains, sameHead) {
				t.Fatal("ETH M registration differs between the three independent Indexers")
			}
			epochs[cut.ReplayEpoch] = true
		}
		defer clear(m.btcReturn.opening.Seed[:])
		defer clear(m.splitReturn.opening.Seed[:])
		splitMove := c.spendBTCReturn(m.splitReturn, seed.gas, m.deploy, semi, nativeTD3Sub)
		defer clear(splitMove.opening.Seed[:])
		move := c.spendBTCReturn(m.btcReturn, seed.gas, m.deploy, semi, nativeTD3Sub)
		defer clear(move.opening.Seed[:])
		btcFirst := move.tx.TxHash().String()
		coreIndex.waitHeads()
		coreIndex.etAccepted(c.chain(0), splitMove.tx.TxHash().String())
		other := coreIndex.etAccepted(c.chain(0), btcFirst)
		if len(other.Actions) != 1 || !slices.Equal(other.Actions[0].Inputs, etLocalTIDs(m.btcTargets[:])) {
			t.Fatal("second Indexer did not consume the same physical BTC targets")
		}
		btcToETH, reg, finalETH := stock.finishRouteMBTC(c, seed, semi, m, move)
		assertFinal := func(side *compactLive, directSpent bool) indexapi.View {
			side.waitHeads()
			side.etAccepted(c.chain(0), splitMove.tx.TxHash().String())
			side.etAccepted(c.chain(0), btcFirst)
			side.etAccepted(c.chain(0), btcToETH)
			q, _ := side.readETSemiAt(semi, finalETH, seed.gas, [2]bool{directSpent, false})
			btcChain := side.chain(0)
			ids := []envelope.OutPoint{
				{Hash: splitMove.tx.TxHash(), Index: splitMove.checked.Vouts[0]},
				{Hash: move.tx.TxHash(), Index: move.checked.Vouts[0]},
			}
			if !nativeTD3InputOnChain(side, q, btcChain, etLocalTIDs(ids), []bool{false, true}) {
				t.Fatal("could not reconcile the two final BTC business outpoints")
			}
			ticker := splitMove.opening.Assets[0].Name.Ticker
			dep, err := side.client.ResolvePublicDeployment(ctx, indexapi.NameRequest{
				Query: q, Name: ticker, TickerOnly: true, Chain: &btcChain,
			}, c.network)
			compactOK(t, err)
			total := new(big.Int).Add(splitMove.opening.Assets[0].Amount, m.ethAmount)
			if dep.Issued == nil || dep.Origin.HostTxID != m.deploy || dep.Issued.Cmp(total) != 0 || total.Cmp(big.NewInt(125)) != 0 {
				t.Fatal("terminal BTC and ETH balances differ from the original 125-unit issuance")
			}
			return *q.ExpectedView
		}
		final := assertFinal(c, false)
		for _, side := range []*compactLive{coreIndex, &coldIndex} {
			cut := assertFinal(side, false)
			if !slices.EqualFunc(final.Chains, cut.Chains, sameHead) {
				t.Fatal("the independent Indexer reached a different final chain view")
			}
		}
		if !*ethBTCOnly {
			report["bitcoin_mixed_semi"] = stock.runBTCMixedM(seed, semi, conversionProof, m.deploy)
		}
		departure, reportKey := stock.runETHMixedM, "eth_mixed_destinations_semi"
		if *ethBTCOnly {
			departure, reportKey = stock.runETHBTCM, "eth_to_btc_semi"
		}
		direct, directCheck := departure(seed, semi, m, finalETH, splitMove, &coldIndex)
		for _, side := range []*compactLive{c, coreIndex, &coldIndex} {
			directCheck(side)
		}
		conversion := stock.fundNativeTToM(seed)
		for _, side := range []*compactLive{c, coreIndex, &coldIndex} {
			conversion.check(side)
		}
		fund, ticks := stock.fund, len(stock.ticks)
		original := stock.runNativeTToM(conversion, seed.gas, conversionProof, semi.move)
		for _, side := range []*compactLive{c, coreIndex, &coldIndex} {
			original.check(side)
		}
		replacement := stock.rewindNativeTToM(original, fund, ticks, &coldIndex)
		converted := stock.runNativeTToM(conversion, seed.gas, conversionProof, semi.move)
		for _, side := range []*compactLive{c, coreIndex, &coldIndex} {
			converted.check(side)
		}
		final = assertFinal(c, true)
		coldIndex.stop()
		c.stop()
		opening := startOwned(c, ethSNLiveData, bootSocket, true, false)
		for i, prior := range final.Chains {
			got := opening.StableView.Chains[i]
			if got.Chain != prior.Chain || got.Stable.Height < prior.Stable.Height ||
				got.Stable.Height == prior.Stable.Height && got.Stable.Hash != prior.Stable.Hash {
				t.Fatalf("reopening the M ledger lost a durable frontier: before=%+v reopened=%+v", prior, got)
			}
		}
		reopened := assertFinal(c, true)
		directCheck(c)
		converted.check(c)
		if epochs[reopened.ReplayEpoch] || !slices.EqualFunc(final.Chains, reopened.Chains, sameHead) {
			t.Fatal("the reopened Indexer reached a different final chain view")
		}
		report["scope"] = "owned BTC deployment and ETH M issuance, SatoshiNet split, ETH round trip and local spends, two Bitcoin bindings and first spends, Bitcoin-to-ETH combined registration and ETH spend"
		report["activation"] = hosts
		report[reportKey] = direct
		report["native_t_to_m_inputs"] = etLocalTIDs(conversion.ids[:])
		report["native_t_to_m"] = map[string]any{"original": original.report(), "conversion_after_reorg": converted.report(),
			"replacement_head": replacement.hash.String(), "restored_inputs": etLocalTIDs(conversion.ids[:])}
		report["eth_to_sn_semi"] = map[string]any{"deployment": m.deploy, "mint": m.trace.mint.host, "local_move": m.trace.move.host,
			"split_btc_amount": splitMove.opening.Assets[0].Amount.String(), "onward_eth_amount": m.ethAmount.String(),
			"source_host": m.host.hash, "source_xap": m.source.String(), "source_block": m.host.block, "source_xap_fee": m.fee.String(),
			"btc_branch": m.btcBranch.String(), "eth_branch": m.spend.txid.String() + ":0",
			"registration": m.native.String(), "registration_block": m.block.hash.String(), "child": m.child.hash.String(),
			"native_m_payment": m.spend.txid.String(), "native_m_payment_block": m.spend.hash.String(),
			"native_eth_exit": m.exit.txid.String(), "native_eth_exit_block": m.exit.hash.String(), "eth_recipient_spend": m.ethPay.host,
			"eth_reentry_host": m.reentry.host.hash, "eth_reentry_xap": m.reentry.source.String(), "reentry_registration": m.reentry.native.String(),
			"reentry_registration_block": m.reentry.block.hash.String(), "reentry_confirmation": m.reentry.child.hash.String(),
			"reentry_native_payment": m.reentryMove.txid.String(), "reentry_native_payment_block": m.reentryMove.hash.String(),
			"native_btc_exit": m.btcExit.txid.String(), "native_btc_exit_block": m.btcExit.hash.String(),
			"btc_targets":     []string{m.btcTargets[0].String(), m.btcTargets[1].String()},
			"btc_first_spend": btcFirst,
			"split_btc_exit":  m.splitExit.txid.String(), "split_btc_first_spend": splitMove.tx.TxHash().String(),
			"btc_to_eth": btcToETH, "btc_to_eth_registration": reg.txid.String(), "btc_to_eth_recipient_spend": finalETH.host,
			"live_epoch": first.ReplayEpoch, "core_epoch": independent.ReplayEpoch, "reopen_epoch": reopened.ReplayEpoch, "cold_epoch": replayed.ReplayEpoch}
		return report
	}
	if c.ethFull != nil {
		f := ethSNFullRun(c, seed, &stock)
		checkRoute := func(side *compactLive, finalSpent bool) indexapi.View {
			var lastErr error
			defer func() {
				if t.Failed() && lastErr != nil {
					t.Logf("last ETH F ledger observation: %v", lastErr)
				}
			}()
			height, hash := stock.tip()
			q := etD3Wait(side, etD3Head(side, 0), etD3Head(side, 2), uint64(height), hash, func(q indexapi.Query) bool {
				lastErr = f.check(side, q, finalSpent)
				return lastErr == nil
			})
			return *q.ExpectedView
		}
		first, independent := checkRoute(c, false), checkRoute(coreIndex, false)
		if first.ReplayEpoch == independent.ReplayEpoch || first.Instance != independent.Instance ||
			!slices.EqualFunc(first.Chains, independent.Chains, sameHead) {
			t.Fatal("ETH F route did not reconcile across online Indexers")
		}
		reopenLive := func() {
			c.stop()
			startOwned(c, ethSNLiveData, bootSocket, true, false)
		}
		report["btc_source_reorg"] = f.reorgBTCSource(c, seed.btc.Genesis, reopenLive)
		var nativeSteps, hostSteps, regs, balances []map[string]any
		fees := new(big.Int).Set(f.fee)
		for _, n := range f.nativeStages {
			fees.Add(fees, n.fee)
			nativeSteps = append(nativeSteps, map[string]any{"height": n.block.height, "block": n.block.hash.String(), "input": n.input.String(), "output": n.id.String(), "target": n.target, "fee": n.fee.String()})
		}
		for _, h := range f.hostStages {
			fees.Add(fees, h.fee)
			hostSteps = append(hostSteps, map[string]any{"chain": h.chain, "target": h.target, "host_txid": h.host, "block": h.block, "input": h.input.String(), "output": h.output.String(), "fee": h.fee.String()})
		}
		for _, r := range f.registrations {
			regs = append(regs, map[string]any{"source_host": r.host, "txid": r.id, "height": r.block.height, "block": r.block.hash.String()})
		}
		for _, v := range f.finalOutputs {
			balances = append(balances, map[string]any{"chain": v.chain, "outpoint": v.id.String(), "business": v.business.String(), "gas": v.gas.String()})
		}
		report["scope"] = "BTC deployment and ETH full-private mint; two SatoshiNet recipients through BTC and ETH, local spends, re-entry, registration, and cold replay"
		report["full_route"] = map[string]any{"ticker": f.ticker, "deployment": f.deployment.HostTxID, "mint": f.mintHost, "funded_payment": f.fundedHost,
			"issued_minimal_units": "125", "gas_precision": f.gasPrecision, "initial_funded_gas": c.etFixtureGas(ethSNFullGas).String(), "route_gas_fees": fees.String(),
			"native_transfers": nativeSteps, "host_transfers": hostSteps, "registrations": regs, "final_outputs": balances}
		routeReport := map[string]any{"source_host": f.host.hash, "source_xap": f.original.String(),
			"source_block": f.host.block, "source_slot": f.host.slot, "source_xap_fee": f.fee.String(), "source_native_fee_wei": f.host.wei.String(),
			"registration": f.r.txid.String(), "registration_block": f.r.hash.String(), "registration_slot": f.r.index,
			"first_split": f.split.txid.String(), "first_split_block": f.split.hash.String(), "first_split_slot": f.split.index,
			"split_fee": f.splitFee.String(), "split_outputs": []string{f.splitOuts[0].String(), f.splitOuts[1].String()}}
		mixed, checkMixed, prior := stock.runETHMixedF(seed, f)
		checkMixed(c)
		checkMixed(coreIndex)
		conversion, checkConversion, receipt := stock.runNativeTToF(seed)
		mConversion, checkMConversion := stock.runNativeMToF(seed, receipt)
		btcMixed, checkBTCMixed := stock.runBTCMixedFRegistration(f, seed)
		abReport, checkBalances := stock.runFundedFBalance(seed, f, prior)
		checkFinal := func(side *compactLive) indexapi.View {
			cut := checkRoute(side, true)
			checkMixed(side)
			checkConversion(side)
			checkMConversion(side)
			checkBTCMixed(side)
			checkBalances(side)
			return cut
		}
		live, core := c.etQuery().ExpectedView, coreIndex.etQuery().ExpectedView
		coldIndex := *c
		startOwned(&coldIndex, ethBTCFColdData, filepath.Join(private, "f"), false, true)
		waitForReplay(&coldIndex)
		replayed := checkFinal(&coldIndex)
		coldIndex.stop()
		reopenLive()
		reopened := checkFinal(c)
		epochs := map[string]bool{live.ReplayEpoch: true}
		for _, cut := range []indexapi.View{*core, reopened, replayed} {
			if epochs[cut.ReplayEpoch] || live.Instance != cut.Instance || !slices.EqualFunc(live.Chains, cut.Chains, sameHead) {
				t.Fatal("ETH F results did not reconcile through independent, reopened and cold ledger cuts")
			}
			epochs[cut.ReplayEpoch] = true
		}
		routeReport["live_epoch"], routeReport["core_epoch"] = live.ReplayEpoch, core.ReplayEpoch
		routeReport["reopen_epoch"], routeReport["cold_epoch"] = reopened.ReplayEpoch, replayed.ReplayEpoch
		report["eth_to_sn_full"] = routeReport
		report["native_m_to_f"] = mConversion
		report["native_t_to_f"] = conversion
		report["eth_mixed_destinations_full"] = mixed
		report["bitcoin_mixed_full_registration"] = btcMixed
		report["funded_f_asset_balance"] = abReport
		return report
	}
	w := ethSNRun(c, seed, &stock, report)
	btc := etD3Head(c, 0)
	t.Log("ETH→SN phase: actual target respend")
	full, spendBlock, feeSat := stock.spend(w, c.etQuery())
	ethSNLogReplay(t, "respend_in_block", w, full, spendBlock, feeSat)
	etD3Wait(c, btc, w.depth, spendBlock.height, spendBlock.hash, func(q indexapi.Query) bool {
		return ethSNSpendOutcome(c, q, w, full, spendBlock)
	})
	report["target_respend"] = map[string]any{"txid": full.TxID().String(), "wtxid": full.WitnessID().String(),
		"spent": w.r.String() + ":1", "preserved": w.r.String() + ":0", "output": full.TxID().String() + ":0", "block": spendBlock.hash.String(),
		"height": spendBlock.height, "tx_index": spendBlock.index, "network_fee_sat": feeSat, "gas_debit": w.respendGas.String()}
	t.Log("ETH→SN phase: ordinary post-spend child")
	postSpend := stock.plain(int(spendBlock.height+1), spendBlock.hash)
	t.Logf("ETH_SN_POST_SPEND_CHILD parent_R=%s respend=%s child=%s:%d parent=%s slot=%d fee_sat=%d",
		w.r.String(), full.TxID().String(), postSpend.hash.String(), postSpend.height, postSpend.parent.String(), postSpend.index, postSpend.fee)
	q := etD3Wait(c, btc, w.depth, postSpend.height, postSpend.hash, func(q indexapi.Query) bool {
		page, ok := nativeTD3Page(c, q, c.chain(1), postSpend.height, postSpend.hash.String())
		return ok && len(page.Actions) == 0 && page.Fee == nil && page.TotalFee == "0" &&
			ethSNSpendOutcome(c, q, w, full, spendBlock)
	})
	if q.ExpectedView == nil {
		t.Fatal("post-spend child must be observed in one exact indexer view")
	}
	t.Log("BTC→SN phase: two recipients and normal wallet spend")
	direct := stock.payBTCPair(seed, postSpend)
	btc = etD3Head(c, 0)
	tail := direct.spend
	report["bitcoin_to_satoshinet"] = map[string]any{
		"source_host": direct.source.HostTxID.String(), "source_xap": direct.source.TxID.String(), "source_block": direct.birth,
		"source_fee": direct.source.Fee.String(), "registration": direct.reg.txid.String(), "registration_height": direct.reg.height,
		"registration_hash": direct.reg.hash.String(), "registration_slot": direct.reg.index, "spend": tail.txid.String(),
		"spend_block": tail.hash.String(), "spend_height": tail.height, "spend_slot": tail.index,
	}
	report["ordinary_satoshinet_to_ethereum"] = map[string]any{"departure": direct.departure.txid.String(),
		"block": direct.departure.hash.String(), "height": direct.departure.height, "child": direct.child.hash.String(),
		"ethereum_host": direct.ethSpend.host, "ethereum_xap": direct.ethSpend.p.String(), "ethereum_fee": direct.ethSpend.fee.String()}
	t.Log("XAP lifecycle T: 50/75 split across ordinary BTC, SatoshiNet and Ethereum")
	route := stock.startBusinessRoute(seed, direct.child)
	report["btc_asset_to_satoshinet"] = route.report
	checkRoute := func(side *compactLive, terminal bool) indexapi.Query {
		point := route.ethRespend
		if terminal {
			point = route.btcChild
		}
		q := etD3Wait(side, etD3Head(c, 0), etD3Head(c, 2), point.height, point.hash, func(q indexapi.Query) bool {
			if !terminal {
				for _, host := range hosts {
					genesis, ok := nativeTD3Page(side, q, host.Chain, 0, host.Genesis)
					if !ok {
						return false
					}
					if len(genesis.Actions) != 0 || genesis.TotalFee != "0" {
						t.Fatalf("independent genesis history changed on chain %d", host.Chain)
					}
				}
			}
			page, ok := nativeTD3Page(side, q, side.chain(1), postSpend.height, postSpend.hash.String())
			return ok && len(page.Actions) == 0 && page.Fee == nil && page.TotalFee == "0" &&
				ethSNSpendOutcome(side, q, w, full, spendBlock) && direct.check(side, q) && route.check(side, q, terminal) &&
				nativeTD3Input(side, q, []string{seed.old.predecessor.String()}, []bool{true})
		})
		side.readETLocalT(direct.ethSpend, seed.gas)
		if terminal {
			side.readETLocalT(route.finalETH, seed.gas)
		}
		return q
	}
	// An empty Indexer needs to see each D3 before its BTC target is spent.
	// Replay the earlier routes from genesis before producing either departure.
	t.Log("XAP lifecycle T: independent genesis replay before the first BTC binding")
	ethSNLogReplay(t, "before_independent_cold_replay", w, full, spendBlock, feeSat)
	coldIndex := *c
	startOwned(&coldIndex, ethSNColdData, filepath.Join(private, "c"), false, true)
	defer coldIndex.stop()
	waitForReplay(&coldIndex)
	ethSNCheckRBlock(&coldIndex, w)
	prefix := checkRoute(&coldIndex, false)
	report["independent_genesis_replay"] = map[string]any{"epoch": prefix.ExpectedView.ReplayEpoch, "frontiers": prefix.ExpectedView.Chains}
	reopen := func() {
		c.stop()
		startOwned(c, ethSNLiveData, bootSocket, true, false)
	}
	if !*ethBTCOnly {
		report["bitcoin_mixed_destinations"] = stock.runBTCMixedT(seed, &coldIndex, func(side *compactLive, reopen bool) {
			startOwned(side, btcMixedColdData, filepath.Join(private, "b"), reopen, !reopen)
			waitForReplay(side)
		})
		// Replay this source fork before the later BTC departures spend their
		// targets. Those departures use the observer already started above.
		report["eth_mixed_destinations"] = stock.runETHMixedT(seed, &coldIndex, func(side *compactLive, reopen bool) {
			startOwned(side, ethMixedColdData, filepath.Join(private, "r"), reopen, !reopen)
			waitForReplay(side)
		}, func(side *compactLive) {
			startOwned(side, btcD3RejectColdData, filepath.Join(private, "d"), false, true)
			waitForReplay(side)
		})
	}
	stock.finishRouteBTC(seed, &route, &coldIndex)

	ticks := make([]map[string]any, 0, len(stock.ticks))
	for _, tick := range stock.ticks {
		ticks = append(ticks, map[string]any{"height": tick.height, "txid": tick.txid.String(), "block": tick.hash.String(),
			"parent": tick.parent.String(), "tx_index": tick.index, "network_fee_sat": tick.fee})
	}
	report["ordinary_funding_ticks"] = ticks
	report["post_spend_child"] = map[string]any{"height": postSpend.height, "hash": postSpend.hash.String(),
		"parent": postSpend.parent.String(), "txid": postSpend.txid.String(), "network_fee_sat": postSpend.fee}
	coreCut := checkRoute(coreIndex, true)
	q = checkRoute(c, true)
	live, err := c.client.Status(ctx)
	compactOK(t, err)
	sameHeads := func(a, b indexapi.ChainView) bool { return a.Chain == b.Chain && a.Live == b.Live }
	coreLive, err := coreIndex.client.Status(ctx)
	compactOK(t, err)
	etD3SameIssuer(coreIndex, coreLive, live.Identity)
	if coreCut.ExpectedView == nil || coreLive.LiveView.ReplayEpoch != coreCut.ExpectedView.ReplayEpoch ||
		coreLive.LiveView.ReplayEpoch == live.LiveView.ReplayEpoch ||
		!slices.EqualFunc(coreLive.LiveView.Chains, live.LiveView.Chains, sameHeads) {
		t.Fatal("independent live Indexers did not retain the same verified histories at distinct epochs")
	}
	report["live_indexer_epochs"] = map[string]string{
		"bootstrap": live.LiveView.ReplayEpoch, "core": coreLive.LiveView.ReplayEpoch,
	}
	c.stop()
	// Only the stable prefix is durable. The live tail is rebuilt from nodes.
	t.Log("ETH→SN phase: same database reopen")
	ethSNLogReplay(t, "before_same_database_reopen", w, full, spendBlock, feeSat)
	same := startOwned(c, ethSNLiveData, bootSocket, true, false)
	for i, prior := range live.StableView.Chains {
		got := same.StableView.Chains[i]
		if got.Chain != prior.Chain || got.Stable.Height < prior.Stable.Height ||
			got.Stable.Height == prior.Stable.Height && got.Stable.Hash != prior.Stable.Hash {
			t.Fatalf("same database lost a durable frontier: before=%+v reopened=%+v", prior, got)
		}
	}
	ethSNCheckRBlock(c, w)
	q = checkRoute(c, true)
	same, err = c.client.Status(ctx)
	compactOK(t, err)
	etD3SameIssuer(c, same, live.Identity)
	for _, prior := range live.StableView.Chains {
		if prior.Stable.Height < 0 {
			continue
		}
		page, err := c.client.CompactBlock(ctx, indexapi.ScanRequest{Query: indexapi.Query{Scope: indexapi.Stable, ExpectedView: &same.StableView},
			Chain: prior.Chain, Height: uint64(prior.Stable.Height), BlockHash: prior.Stable.Hash, Limit: 1})
		compactOK(t, err)
		if page.BlockHash != prior.Stable.Hash || page.Height != uint64(prior.Stable.Height) {
			t.Fatalf("same database lost its original stable block: %+v", prior)
		}
	}
	if !slices.EqualFunc(same.LiveView.Chains, live.LiveView.Chains, sameHeads) {
		t.Fatal("same-database ETH→SN restart did not retain the exact canonical live heads")
	}
	report["same_database_replay_epoch"] = same.LiveView.ReplayEpoch
	t.Log("XAP lifecycle T: reconcile the independent first-binding observer")
	q = checkRoute(&coldIndex, true)
	cold, err := coldIndex.client.Status(ctx)
	compactOK(t, err)
	etD3SameIssuer(&coldIndex, cold, same.Identity)
	// Compare only the canonical heads here: Stable/Mature fields nested in
	// either View can advance after the bounded, exact effect read above.
	if cold.LiveView.ReplayEpoch != q.ExpectedView.ReplayEpoch || cold.LiveView.ReplayEpoch == same.LiveView.ReplayEpoch ||
		!slices.EqualFunc(cold.LiveView.Chains, q.ExpectedView.Chains, sameHeads) ||
		!slices.EqualFunc(cold.LiveView.Chains, same.LiveView.Chains, sameHeads) {
		t.Fatal("the independent first-binding observer did not retain the terminal canonical heads")
	}
	report["cold_replay_epoch"] = cold.LiveView.ReplayEpoch
	report["independent_final_reconciliation"] = map[string]any{"epoch": cold.LiveView.ReplayEpoch, "frontiers": cold.LiveView.Chains}

	t.Log("XAP lifecycle T: replace the stable BTC source and remine its exact bytes")
	orphan := route.btcExport.block
	var reorg map[string]any
	route, reorg = route.reorgBTC(c, seed, func() {
		c.stop()
		startOwned(c, ethSNLiveData, bootSocket, true, false)
	})
	checkRecovered := func() indexapi.Query {
		c.readETLocalT(route.finalETH, seed.gas)
		q := checkRoute(c, true)
		_, err := c.client.CompactBlock(ctx, indexapi.ScanRequest{Query: q, Chain: c.chain(0), Height: orphan.Height, BlockHash: orphan.Hash, Limit: 1})
		if !errors.Is(err, indexapi.ErrChanged) {
			t.Fatal("recovered ledger still serves the orphaned BTC block", err)
		}
		p, err := c.client.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: route.btcExport.out.String(), RequireBTCImport: true})
		compactOK(t, err)
		if !p.Current || p.Block != route.btcExport.block || p.Registration == nil ||
			p.Registration.Height != route.btcRegistration.height || p.Registration.Hash != route.btcRegistration.hash.String() {
			t.Fatal("the mature BTC publication lost its new occurrence or original registration")
		}
		return q
	}
	q = checkRecovered()
	reorg["online_epoch"] = q.ExpectedView.ReplayEpoch
	c.requireStable(c.chain(0), route.btcExport.block.Height)
	c.stop()
	startOwned(c, ethSNLiveData, bootSocket, true, false)
	reopened := checkRecovered()
	if reopened.ExpectedView.ReplayEpoch == q.ExpectedView.ReplayEpoch || !slices.EqualFunc(reopened.ExpectedView.Chains, q.ExpectedView.Chains, sameHeads) {
		t.Fatal("reopening the forked original database changed its recovered canonical totals or heads")
	}
	reorg["same_database_reopen_epoch"] = reopened.ExpectedView.ReplayEpoch
	t.Log("XAP lifecycle T: sparse empty-block fork after business-source recovery")
	reorg["sparse_empty_fork"] = route.sparseEmptyFork(c, seed.btc.Genesis, func() {
		c.stop()
		startOwned(c, ethSNLiveData, bootSocket, true, false)
	})
	report["btc_source_reorg"] = reorg
	if *ethBTCOnly {
		report["eth_to_btc_direct"] = stock.runETHBTCT(seed, route, &coldIndex, reopen)
		return report
	}
	claims, hits := stock.testFeeWithdraw(w, route.btcExport.block.Height, route.finalETH.block.Height)
	report["fee_withdraw"] = claims
	report["fee_withdraw_reorg"] = stock.testWithdrawReorg(w, hits, &coldIndex, reopen)
	return report
}
