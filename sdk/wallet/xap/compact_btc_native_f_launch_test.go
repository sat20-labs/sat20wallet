//go:build darwin && xapnative

package xap_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snbtcec "github.com/sat20-labs/satoshinet/btcec"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
)

const compactFLaunchEnv = "SATOSHINET_XAP_F_"

func compactFLocal(t *testing.T, endpoint string, admin bool) string {
	t.Helper()
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Opaque != "" || u.Path != "" ||
		u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || (u.User != nil) != admin {
		t.Fatal("native F requires the owned literal loopback RPC endpoint")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != u.Port() {
		t.Fatal("native F requires a concrete canonical loopback port")
	}
	if admin {
		pass, ok := u.User.Password()
		if !ok || pass == "" || u.User.Username() == "" {
			t.Fatal("native F requires its scoped local admin RPC")
		}
	}
	return u.Host
}

func compactFPublicKey(t *testing.T, s string) snbtcec.SerializedKey {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != snbtcec.PubKeyBytesLenCompressed || hex.EncodeToString(raw) != s {
		t.Fatal("noncanonical native F fixture public key")
	}
	k, err := snbtcec.ParsePubKey(raw)
	if err != nil || !slices.Equal(raw, k.SerializeCompressed()) {
		t.Fatal("invalid native F fixture public key")
	}
	return snbtcec.SerializedKey(raw)
}

func compactFBaseEnv() []string {
	env := []string{}
	for _, entry := range os.Environ() {
		if !compactFOmitEnv(entry) {
			env = append(env, entry)
		}
	}
	return env
}

// A role sees only its own already authorized fixture mnemonic and the one
// live F issuer scope. Other children never inherit either fixture mnemonic.
func nativeFSpawn(t *testing.T, root, role, endpoint, l1, pub, words string, binding []byte) *nativeMNode {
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
		"SATOSHINET_RPCTEST_XAP_NATIVE_F="+string(binding), "SATOSHINET_RPCTEST_XAP_NATIVE_F_FD=3")
	// Only this node inherits one end as FD 3. No named or listening ctl socket.
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	compactOK(t, err)
	parent := os.NewFile(uintptr(fds[0]), "xap-native-f-owner")
	child := os.NewFile(uintptr(fds[1]), "xap-native-f-node")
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
	path := filepath.Join(dir, "native-f.log")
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

// The managed runner supplies the owned real BTC/L1/Geth substrates, two
// stock RegNet role capabilities, and already prepared disposable pins.
func TestCompactBTCNativeFRegtest(t *testing.T) {
	dir := requireCompactF(t)
	marker := filepath.Join(dir, "compact-native-f-session")
	checkCompactFOwned(t, marker, 0, 0600)
	stamp, err := os.ReadFile(marker)
	compactOK(t, err)
	if string(stamp) != compactFMarker {
		t.Fatal("native F fixture must use its separate prepared session")
	}
	scope, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(scope, 16*time.Minute)
	t.Cleanup(cancel)
	var report []byte
	t.Cleanup(func() {
		if !t.Failed() && len(report) != 0 {
			safetySave(t, filepath.Join(dir, "compact-native-f-report.json"), report)
		}
	})
	get := func(name string) string { return os.Getenv(compactFLaunchEnv + name) }
	c := &compactLive{t: t, ctx: ctx, dir: dir, btc: get("BTC_RPC"), sn: get("BOOT_RPC"), eth: get("ETH_RPC"), proofs: make(map[string]compactProof)}
	coreRPC, l1, point := get("CORE_RPC"), get("L1_HOST"), get("L1_OUTPOINT")
	bootPub, corePub := get("BOOTSTRAP_PUBKEY"), get("CORE_PUBKEY")
	bootPin := compactFPublicKey(t, bootPub)
	corePin := compactFPublicKey(t, corePub)
	bootWords, coreWords := get("BOOTSTRAP_MNEMONIC"), get("CORE_MNEMONIC")
	l1Addr := compactFLocal(t, "http://"+l1, false)
	_, err = indexapi.ParseOutPoint(point)
	compactOK(t, err)
	if bootPin == corePin || bootWords == "" || coreWords == "" || bootWords == coreWords {
		t.Fatal("native F requires the independent stock Bootstrap and Core fixture roles")
	}
	addrs := map[string]struct{}{l1Addr: {}}
	for _, endpoint := range []struct {
		url   string
		admin bool
	}{{c.btc, true}, {c.sn, true}, {coreRPC, true}, {c.eth, false}} {
		a := compactFLocal(t, endpoint.url, endpoint.admin)
		if _, same := addrs[a]; same {
			t.Fatal("native F requires distinct actual node and L1 services")
		}
		addrs[a] = struct{}{}
	}
	params := filepath.Join(dir, "compact-params")
	checkCompactFOwned(t, params, os.ModeDir, 0700)
	checkCompactFOwned(t, filepath.Join(params, "compact.gob"), 0, 0600)
	c.manifest, err = config.ReadCompactManifest(params)
	compactOK(t, err)
	f := compactNativeFShape()
	if len(c.manifest.Profiles) != 1 || len(c.manifest.SemiProfiles) != 0 || len(c.manifest.FullNativeProfiles) != 1 ||
		c.manifest.Profiles[0].Shape.Relation() != shape(envelope.Deploy, 0, nil, nil).Relation() ||
		c.manifest.FullNativeProfiles[0].Shape.Relation() != f.Relation() || c.manifest.FullNativeProfiles[0].FullIndex != 1 {
		t.Fatal("native F requires one exact Compact and one Creation-only development profile")
	}
	cp, fp := c.manifest.Profiles[0], c.manifest.FullNativeProfiles[0]
	if fp.Relation == "" || filepath.Base(fp.Relation) != fp.Relation {
		t.Fatal("invalid native F manifest relation")
	}
	checkCompactFOwned(t, filepath.Join(params, cp.File()), 0, 0600)
	checkCompactFOwned(t, filepath.Join(params, fp.Relation+".bin"), 0, 0600)
	policy, err := gas.NewPolicy(c.manifest.Gas)
	compactOK(t, err)
	c.network = xapsdk.CompactNetwork{Policy: policy, Slots: c.manifest.Slots, Budget: c.manifest.Budget}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(t, err)
	if policy.Instance() != (envelope.Context{Universe: u, Chain: 2}) || len(c.network.Slots) != 3 ||
		c.chain(0) != 2 || c.chain(1) != 258 || c.chain(2) != 514 || c.network.Budget != liveBudget {
		t.Fatal("native F did not load the fixed three Regtest hosts")
	}
	p, v, err := config.LoadCompactProfile(params, cp, c.manifest.Budget)
	compactOK(t, err)
	c.proofs[cp.Shape.Relation()] = compactProof{p: p, v: v}
	pins, err := config.LoadBTCFullSourcePins(params, fp, c.manifest.Budget)
	compactOK(t, err)
	if pins.Pin().Name != fp.Relation || pins.Creation(f, 1) == nil {
		t.Fatal("native F manifest and audited Creation relation differ")
	}
	var btcGenesis string
	regtestRPC(t, c.btc, "getblockhash", []any{0}, false, &btcGenesis)
	if btcGenesis != btcparams.RegressionNetParams.GenesisHash.String() {
		t.Fatal("native F launcher did not obtain the actual Bitcoin regtest genesis")
	}
	regtestRPC(t, c.eth, "eth_chainId", []any{}, false, &c.ethID.ChainID)
	var eth0 struct{ Hash string }
	regtestRPC(t, c.eth, "eth_getBlockByNumber", []any{"0x0", false}, false, &eth0)
	c.ethID.Genesis = eth0.Hash
	ethGenesis := strings.TrimPrefix(eth0.Hash, "0x")
	if c.ethID.ChainID != "0x539" || !strings.HasPrefix(eth0.Hash, "0x") || !chainindex.ValidHash(ethGenesis) {
		t.Fatal("native F launcher did not obtain actual Geth developer identity")
	}
	snGenesis := *snparams.RegressionNetParams.GenesisHash // Independently read back from each node after binding.
	var cfg strings.Builder
	fmt.Fprintf(&cfg, "[regtest.bitcoin]\nactivation_height = 109\nrpc_env = \"XAP_NETWORK_BTC_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n\n", btcGenesis)
	fmt.Fprintf(&cfg, "[regtest.satoshinet]\nactivation_height = 32\nrpc_env = \"XAP_NETWORK_SN_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n\n", snGenesis.String())
	fmt.Fprintf(&cfg, "[regtest.ethereum]\nactivation_height = 1\nrpc_env = \"XAP_NETWORK_ETH_RPC\"\ngenesis = %q\nchain_id = \"0x539\"\n", eth0.Hash)
	safetySave(t, filepath.Join(dir, "compact-networks.toml"), []byte(cfg.String()))
	phys, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	private := filepath.Join(phys, "f")
	compactOK(t, os.Mkdir(private, 0700))
	socket := filepath.Join(private, "s")
	env := append(compactFBaseEnv(), "XAP_DEV_ASCEND_SOCKET="+socket,
		"XAP_NETWORK_BTC_RPC="+c.btc, "XAP_NETWORK_SN_RPC="+c.sn, "XAP_NETWORK_ETH_RPC="+c.eth)
	c.startCompactSidecar(boundaryService{data: "compact-native-f-data", partial: true, btcPublic: true, ascendSocket: socket},
		"", []indexapi.Relation{pins.Pin()}, &compactFStart{bootPub, env, compactFReadStatus, compactFHTTP()})
	status, err := c.client.Status(ctx)
	compactOK(t, err)
	bound, slots, policyPin, _, err := status.Identity.Binding()
	compactOK(t, err)
	wantPin, err := policy.Fingerprint()
	compactOK(t, err)
	if !status.Ready || status.Identity.Instance != c.instance || status.Identity.Universe != indexapi.Hex(u) ||
		status.Identity.IssuanceChain != c.chain(0) || len(status.Identity.Hosts) != 3 || len(slots) != 3 ||
		bound != c.network.Budget || policyPin != wantPin || len(status.Identity.Relations) != 2 || !slices.Contains(status.Identity.Relations, pins.Pin()) {
		t.Fatal("actual native F issuer identity does not match the pinned private fixture")
	}
	for i, h := range status.Identity.Hosts {
		if h.Network != "regtest" || h.Chain != c.chain(byte(i)) || h.Chain != slots[byte(i)] ||
			h.Genesis != [...]string{btcGenesis, snGenesis.String(), ethGenesis}[i] || h.StartHeight != [...]uint64{109, 32, 1}[i] {
			t.Fatal("native F issuer did not retain the actual pinned host identities")
		}
	}
	for _, view := range []indexapi.View{status.LiveView, status.StableView} {
		if v, ok := view.Tip(c.chain(1)); !ok || v.Height != -1 || v.Hash != "" {
			t.Fatal("native F issuer must bind before either stock SatoshiNet node starts")
		}
	}
	checkCompactFOwned(t, socket, os.ModeSocket, 0600)
	binding, err := json.Marshal(struct {
		Socket          string `json:"socket"`
		Instance        string `json:"instance"`
		BitcoinGenesis  string `json:"bitcoin_genesis"`
		Universe        string `json:"universe"`
		BootstrapPubKey string `json:"bootstrap_pubkey"`
	}{socket, status.Identity.Instance, btcGenesis, status.Identity.Universe, bootPub})
	compactOK(t, err)
	var boot, core *nativeMNode
	// LIFO cleanup drains both child authorities before stopping their issuer.
	t.Cleanup(func() { nativeMDrain(t, boot, core) })
	boot = nativeFSpawn(t, dir, "node", c.sn, l1, bootPub, bootWords, binding)
	core = nativeFSpawn(t, dir, "core", coreRPC, l1, corePub, coreWords, binding)
	bootWords, coreWords = "", ""
	nativeMWaitNode(t, ctx, boot, snGenesis.String(), true)
	nativeMWaitNode(t, ctx, core, snGenesis.String(), false)
	// Existing warm helper propagates each literal approved block to Core; it
	// strips the entire SATOSHINET_ namespace and thus all F launch bindings.
	warm, _ := nativeMWarm(c, boot, core, snGenesis, point, nil)
	c.root = satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if c.root == nil {
		t.Fatal("native F fixture funding wallet unavailable")
	}
	c.signer, err = xapsdk.NewHostWallet(c.root, 3)
	compactOK(t, err)
	regtestRPC(t, c.btc, "getnewaddress", []any{}, true, &c.mining)
	one := big.NewInt(1)
	seedNumber, err := rand.Int(rand.Reader, new(big.Int).Sub(fr.Modulus(), one))
	compactOK(t, err)
	var seed [32]byte
	defer clear(seed[:])
	seedNumber.Add(seedNumber, one).FillBytes(seed[:]) // canonical nonzero field scalar
	seedNumber.SetInt64(0)
	result := c.runCompactNativeF(compactNativeFRun{boot: boot, core: core, warm: warm, bootstrap: bootPin,
		pins: pins, sender: compactHDIn(t, 3, u), receiver: compactHDIn(t, 4, u), seed: seed, feeSat: compactETFeeSat, exportGas: big.NewInt(1000)})
	o := result.original
	report, err = json.MarshalIndent(map[string]any{
		"instance": o.instance, "bitcoin_host": o.host.String(), "bitcoin_witness": o.witness.String(),
		"bitcoin_block": result.birth, "bitcoin_h_plus_6": result.depth, "original": o.original.String(),
		"satoshinet_bridge": result.bridge.String(), "satoshinet_registration": result.r.String() + ":0",
		"satoshinet_r_block": result.block.String(), "satoshinet_r_plus_1": result.child.String(),
		"btc_xap_fee": o.fee.String(), "btc_miner_fee_sat": o.feeSat, "btc_physical_change": o.change.String(),
		"no_btc_effect_at_h_plus_6_without_r_plus_1": true,
	}, "", "  ")
	compactOK(t, err)
}
