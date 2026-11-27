//go:build darwin && xapnative

package xap_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
)

const compactTMarker = "XAP-SDK-BTC-NATIVE-T-1\n"
const compactTLaunchEnv = "SATOSHINET_XAP_T_"

func requireCompactT(t *testing.T) string {
	t.Helper()
	if os.Getenv(compactNativeTMode) != "1" || os.Getenv("XAP_SDK_COMPACT") != "1" {
		t.Skip("explicit owned native T fixture required")
	}
	if compactETMode() || os.Getenv(compactNativeMMode) == "1" || compactM2Enabled() || os.Getenv(compactNativeFMode) == "1" ||
		os.Getenv("XAP_SDK_G19_ETHEREUM") == "1" || os.Getenv("XAP_DEPLOYMENT") == "1" || os.Getenv("XAP_GAS_MULTIBATCH") == "1" || os.Getenv("XAP_PSXT") == "1" {
		t.Fatal("native T requires its isolated two-host Darwin fixture")
	}
	dir := regtestRunDir(t)
	phys, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	if filepath.Dir(phys) != "/private/tmp" || !strings.HasPrefix(filepath.Base(phys), "xap-sdk-btc-sn.") {
		t.Fatal("native T requires the fresh owned physical /private/tmp scenario")
	}
	checkCompactFOwned(t, phys, os.ModeDir, 0700)
	return dir
}

// Use the existing single Compact setup; the transparent original has no
// Semi or Full proof relation and this profile has no Ethereum slot.
func TestCompactPrepareNativeT(t *testing.T) {
	dir := requireCompactT(t)
	prepareCompactRegtest(t, func(m *config.CompactParameters, _ string) {
		delete(m.Slots, 2)
	})
	safetySave(t, filepath.Join(dir, "compact-native-t-session"), []byte(compactTMarker))
}

// Only this local role receives its fixture credentials and one capacitated
// inherited end. Ordinary warm-up tools strip the SATOSHINET_ namespace.
func nativeTSpawn(t *testing.T, root, role, endpoint, l1, pub, words string, binding []byte) *nativeMNode {
	t.Helper()
	dir := filepath.Join(root, "satoshinet", role)
	checkCompactFOwned(t, dir, os.ModeDir, 0700)
	listen := compactFLocal(t, endpoint, true)
	cmd := exec.Command(filepath.Join(root, "satoshinet-rpctest"), "--regtest", "--notls", "--nolisten", "--nodnsseed",
		"--maxpeers=0", "--txindex", "--generate", "--homedir="+filepath.Join(dir, "data"),
		"--datadir="+filepath.Join(dir, "data"), "--logdir="+filepath.Join(dir, "logs"),
		"--rpclisten="+listen, "--rpcuser=user", "--rpcpass=pass", "--miningpubkey="+pub,
		"--indexerscheme=http", "--indexerhost="+l1, "--indexerproxy=btc/regtest")
	cmd.Dir = dir
	cmd.Env = append(compactFBaseEnv(), "SATOSHINET_RPCTEST_STP_MNEMONIC="+words, "SATOSHINET_RPCTEST_STP_PASSWORD=rpctest",
		"SATOSHINET_RPCTEST_XAP_NATIVE_T="+string(binding), "SATOSHINET_RPCTEST_XAP_NATIVE_T_FD=3")
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	compactOK(t, err)
	parent := os.NewFile(uintptr(fds[0]), "xap-native-t-owner")
	child := os.NewFile(uintptr(fds[1]), "xap-native-t-node")
	defer child.Close()
	conn, err := net.FileConn(parent)
	_ = parent.Close()
	compactOK(t, err)
	keep := false
	defer func() {
		if !keep {
			_ = conn.Close()
		}
	}()
	path := filepath.Join(dir, "native-t.log")
	log, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	compactOK(t, err)
	defer log.Close()
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = log, log, []*os.File{child}
	compactOK(t, cmd.Start())
	n := &nativeMNode{endpoint: endpoint, logPath: path, cmd: cmd, conn: conn, done: make(chan struct{})}
	go func() { n.err = cmd.Wait(); close(n.done) }()
	keep = true
	return n
}

func TestCompactBTCNativeTRegtest(t *testing.T) {
	dir := requireCompactT(t)
	d3 := nativeTD3Mode(t)
	marker := filepath.Join(dir, "compact-native-t-session")
	checkCompactFOwned(t, marker, 0, 0600)
	stamp, err := os.ReadFile(marker)
	compactOK(t, err)
	if string(stamp) != compactTMarker {
		t.Fatal("native T fixture must use its separately prepared session")
	}
	scope, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(scope, 16*time.Minute)
	t.Cleanup(cancel)
	var report []byte
	t.Cleanup(func() {
		if !t.Failed() && len(report) != 0 {
			safetySave(t, filepath.Join(dir, "compact-native-t-report.json"), report)
		}
	})
	get := func(name string) string { return os.Getenv(compactTLaunchEnv + name) }
	c := &compactLive{t: t, ctx: ctx, dir: dir, nativeT: true, btc: get("BTC_RPC"), sn: get("BOOT_RPC"), proofs: make(map[string]compactProof)}
	coreRPC, l1, point := get("CORE_RPC"), get("L1_HOST"), get("L1_OUTPOINT")
	bootPub, corePub := get("BOOTSTRAP_PUBKEY"), get("CORE_PUBKEY")
	bootPin, corePin := compactFPublicKey(t, bootPub), compactFPublicKey(t, corePub)
	bootWords, coreWords := get("BOOTSTRAP_MNEMONIC"), get("CORE_MNEMONIC")
	if bootPin == corePin || bootWords == "" || coreWords == "" || bootWords == coreWords {
		t.Fatal("native T requires the independent stock Bootstrap and Core fixture roles")
	}
	_, err = indexapi.ParseOutPoint(point)
	compactOK(t, err)
	addrs := map[string]struct{}{compactFLocal(t, "http://"+l1, false): {}}
	for _, endpoint := range []string{c.btc, c.sn, coreRPC} {
		a := compactFLocal(t, endpoint, true)
		if _, same := addrs[a]; same {
			t.Fatal("native T requires distinct node and L1 services")
		}
		addrs[a] = struct{}{}
	}
	params := filepath.Join(dir, "compact-params")
	checkCompactFOwned(t, params, os.ModeDir, 0700)
	checkCompactFOwned(t, filepath.Join(params, "compact.gob"), 0, 0600)
	c.manifest, err = config.ReadCompactManifest(params)
	compactOK(t, err)
	if len(c.manifest.Profiles) != 1 || len(c.manifest.SemiProfiles) != 0 || len(c.manifest.FullNativeProfiles) != 0 ||
		c.manifest.Profiles[0].Shape.Relation() != shape(envelope.Deploy, 0, nil, nil).Relation() {
		t.Fatal("native T fixture requires the one fixed Compact profile only")
	}
	cp := c.manifest.Profiles[0]
	checkCompactFOwned(t, filepath.Join(params, cp.File()), 0, 0600)
	policy, err := gas.NewPolicy(c.manifest.Gas)
	compactOK(t, err)
	c.network = xapsdk.CompactNetwork{Policy: policy, Slots: c.manifest.Slots, Budget: c.manifest.Budget}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(t, err)
	if policy.Instance() != (envelope.Context{Universe: u, Chain: 2}) || len(c.network.Slots) != 2 ||
		c.chain(0) != 2 || c.chain(1) != 258 || c.network.Budget != liveBudget {
		t.Fatal("native T fixture did not load the fixed BTC/SN hosts")
	}
	p, v, err := config.LoadCompactProfile(params, cp, c.manifest.Budget)
	compactOK(t, err)
	c.proofs[cp.Shape.Relation()] = compactProof{p: p, v: v}
	var btcGenesis string
	regtestRPC(t, c.btc, "getblockhash", []any{0}, false, &btcGenesis)
	if btcGenesis != btcparams.RegressionNetParams.GenesisHash.String() {
		t.Fatal("native T fixture did not obtain actual Bitcoin regtest genesis")
	}
	snGenesis := *snparams.RegressionNetParams.GenesisHash // Each node responds with this genesis below.
	var cfg strings.Builder
	fmt.Fprintf(&cfg, "[regtest.bitcoin]\nactivation_height = 109\nrpc_env = \"XAP_NETWORK_BTC_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n\n", btcGenesis)
	fmt.Fprintf(&cfg, "[regtest.satoshinet]\nactivation_height = 32\nrpc_env = \"XAP_NETWORK_SN_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n", snGenesis.String())
	safetySave(t, filepath.Join(dir, "compact-networks.toml"), []byte(cfg.String()))
	phys, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	private := filepath.Join(phys, "t")
	compactOK(t, os.Mkdir(private, 0700))
	socket := filepath.Join(private, "s")
	env := append(compactFBaseEnv(), "XAP_DEV_ASCEND_SOCKET="+socket, "XAP_NETWORK_BTC_RPC="+c.btc, "XAP_NETWORK_SN_RPC="+c.sn)
	c.startCompactTSidecar(boundaryService{data: "compact-native-t-data", partial: true, btcPublic: true, ascendSocket: socket},
		&compactTStart{bootPub, env, compactFReadStatus, compactFHTTP()}, d3 != "")
	status, err := c.client.Status(ctx)
	compactOK(t, err)
	bound, slots, policyPin, _, err := status.Identity.Binding()
	compactOK(t, err)
	wantPolicy, err := policy.Fingerprint()
	compactOK(t, err)
	if !status.Ready || status.Identity.Instance != c.instance || status.Identity.Universe != indexapi.Hex(u) ||
		status.Identity.IssuanceChain != c.chain(0) || len(status.Identity.Hosts) != 2 || len(slots) != 2 ||
		bound != c.network.Budget || policyPin != wantPolicy || len(status.Identity.Relations) != 1 {
		t.Fatal("actual T issuer identity does not match the pinned two-host fixture")
	}
	for i, host := range status.Identity.Hosts {
		if host.Network != "regtest" || host.Chain != c.chain(byte(i)) || host.Chain != slots[byte(i)] ||
			host.Genesis != [2]string{btcGenesis, snGenesis.String()}[i] || host.StartHeight != [2]uint64{109, 32}[i] {
			t.Fatal("native T issuer host identity differs before binding")
		}
	}
	for _, view := range []indexapi.View{status.LiveView, status.StableView} {
		if v, ok := view.Tip(c.chain(1)); !ok || v.Height != -1 || v.Hash != "" {
			t.Fatal("native T issuer must bind before either stock SatoshiNet node starts")
		}
	}
	checkCompactFOwned(t, socket, os.ModeSocket, 0600)
	var observeD3 nativeTD3Read
	if d3 != "" {
		// The same owned socket must expose the effective result endpoint
		// before either SatoshiNet node starts. No legacy status substitute.
		observeD3 = nativeTD3Open(c, socket)
	}
	binding, err := json.Marshal(struct {
		Socket          string `json:"socket"`
		Instance        string `json:"instance"`
		BitcoinGenesis  string `json:"bitcoin_genesis"`
		Universe        string `json:"universe"`
		BootstrapPubKey string `json:"bootstrap_pubkey"`
	}{socket, status.Identity.Instance, btcGenesis, status.Identity.Universe, bootPub})
	compactOK(t, err)
	var boot, core *nativeMNode
	t.Cleanup(func() { nativeMDrain(t, boot, core) }) // Drain both FD owners before the issuer.
	boot = nativeTSpawn(t, dir, "node", c.sn, l1, bootPub, bootWords, binding)
	core = nativeTSpawn(t, dir, "core", coreRPC, l1, corePub, coreWords, binding)
	bootWords, coreWords = "", ""
	nativeMWaitNode(t, ctx, boot, snGenesis.String(), true)
	nativeMWaitNode(t, ctx, core, snGenesis.String(), false)
	warm, _ := nativeMWarm(c, boot, core, snGenesis, point, nil)
	c.root = satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if c.root == nil {
		t.Fatal("native T fixture funding wallet unavailable")
	}
	c.signer, err = xapsdk.NewHostWallet(c.root, 3)
	compactOK(t, err)
	regtestRPC(t, c.btc, "getnewaddress", []any{}, true, &c.mining)
	feeReport := c.runCompactNativeT(boot, core, warm, bootPin, btcGenesis, u, d3, observeD3)
	report, err = json.MarshalIndent(feeReport, "", "  ")
	compactOK(t, err)
}
