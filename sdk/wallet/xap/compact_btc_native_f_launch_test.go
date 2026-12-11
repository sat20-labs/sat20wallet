//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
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
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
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
func nativeFSpawn(t *testing.T, root, role, endpoint, l1, pub, words string, binding []byte, reopen bool) *nativeMNode {
	t.Helper()
	dir := filepath.Join(root, "satoshinet", role)
	checkCompactFOwned(t, dir, os.ModeDir, 0700)
	listen := compactFLocal(t, endpoint, true)
	cmd := exec.Command(filepath.Join(dir, "satoshinet-rpctest"), "--regtest", "--notls", "--nolisten", "--nodnsseed",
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
	logName := "native-f.log"
	if reopen {
		logName = "native-f-reopen.log"
	}
	path := filepath.Join(dir, logName)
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

// invalidateOwnedNativeF exercises the real administrator RPC. The existing
// legacy asset indexer deliberately terminates the node after consensus undo.
// Accept only that exact operator-recovery exit, never a generic RPC error,
// transport failure, panic or timeout as evidence of successful rollback.
func invalidateOwnedNativeF(t *testing.T, ctx context.Context, n *nativeMNode, block snhash.Hash, parentHeight int) {
	t.Helper()
	if n == nil || n.cmd == nil || block == (snhash.Hash{}) {
		t.Fatal("missing owned native F rollback node")
	}
	compactFLocal(t, n.endpoint, true)
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "invalidateblock",
		"params": []any{block.String()},
	})
	compactOK(t, err)
	work, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(work, http.MethodPost, n.endpoint, bytes.NewReader(raw))
	compactOK(t, err)
	req.Header.Set("Content-Type", "application/json")
	response, requestErr := http.DefaultClient.Do(req)
	if response != nil {
		var reply struct { Error *regtestRPCFailure }
		decodeErr := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&reply)
		_ = response.Body.Close()
		if requestErr == nil && decodeErr == nil && reply.Error != nil {
			t.Fatalf("native F invalidateblock rejected with RPC code %d", reply.Error.Code)
		}
	}
	select {
	case <-n.done:
	case <-work.Done():
		t.Fatal("native F operator rollback did not terminate the owned node")
	}
	want := fmt.Sprintf("indexer reorg to height %d is forbidden; stop the node and handle recovery manually", parentHeight)
	if n.err == nil || n.cmd.ProcessState == nil || n.cmd.ProcessState.ExitCode() != 1 ||
		!strings.Contains(serviceLog(n.logPath), want) {
		t.Fatal("native F rollback did not reach the existing operator-recovery boundary")
	}
	if n.conn != nil {
		_ = n.conn.Close()
	}
	t.Log("XAP_NATIVE_F_STAGE: operator_rollback_committed")
}

// Reopen the same datadir, executable, instance and verifier configuration.
// Do not copy state or erase an index. The actual consensus and asset index
// startup must recover the persisted parent before any UTXO claim is made.
func waitReopenedNativeF(t *testing.T, ctx context.Context, n *nativeMNode, genesis string,
	parent snhash.Hash, height int, bootstrap bool) {
	t.Helper()
	work, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	for !strings.Contains(serviceLog(n.logPath), "StartWalletMgr completed") {
		select {
		case <-n.done:
			t.Fatal("owned native F node exited during cold rollback recovery")
		case <-work.Done():
			t.Fatal("native F cold rollback recovery deadline")
		case <-time.After(100*time.Millisecond):
		}
	}
	var actualGenesis, best string
	var actualHeight, peers int
	var generating bool
	var role struct { IsBootstrap bool `json:"isbootstrap"` }
	regtestRPC(t, n.endpoint, "getblockhash", []any{0}, false, &actualGenesis)
	regtestRPC(t, n.endpoint, "getbestblockhash", nil, false, &best)
	regtestRPC(t, n.endpoint, "getblockcount", nil, false, &actualHeight)
	regtestRPC(t, n.endpoint, "getconnectioncount", nil, false, &peers)
	regtestRPC(t, n.endpoint, "getgenerate", nil, false, &generating)
	regtestRPC(t, n.endpoint, "getnodestats", nil, false, &role)
	if actualGenesis != genesis || best != parent.String() || actualHeight != height ||
		peers != 0 || generating || role.IsBootstrap != bootstrap {
		t.Fatal("native F cold recovery did not reopen the exact canonical parent and role")
	}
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
	if len(c.manifest.Profiles) != 1 || len(c.manifest.SemiProfiles) != 0 || len(c.manifest.FullNativeProfiles) != 2 ||
		c.manifest.Profiles[0].Shape.Relation() != shape(envelope.Deploy, 0, nil, nil).Relation() ||
		c.manifest.FullNativeProfiles[0].Shape.Relation() != f.Relation() || c.manifest.FullNativeProfiles[0].FullIndex != 1 {
		t.Fatal("native F requires one exact Compact and one Creation and one Move development profile")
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
	mp := c.manifest.FullNativeProfiles[1]
	if filepath.Base(mp.Relation) != mp.Relation || mp.Relation == "" {
		t.Fatal("invalid native F move relation")
	}
	checkCompactFOwned(t, filepath.Join(params, mp.Relation+".bin"), 0, 0600)
	pins, err := config.LoadBTCFullSourceWithMove(params, fp, mp, c.manifest.Budget)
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
	fmt.Fprintf(&cfg, "[regtest.bitcoin]\nactivation_height = 0\nrpc_env = \"XAP_NETWORK_BTC_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n\n", btcGenesis)
	fmt.Fprintf(&cfg, "[regtest.satoshinet]\nactivation_height = 0\nrpc_env = \"XAP_NETWORK_SN_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n\n", snGenesis.String())
	fmt.Fprintf(&cfg, "[regtest.ethereum]\nactivation_height = 0\nrpc_env = \"XAP_NETWORK_ETH_RPC\"\ngenesis = %q\nchain_id = \"0x539\"\n", eth0.Hash)
	safetySave(t, filepath.Join(dir, "compact-networks.toml"), []byte(cfg.String()))
	phys, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	private := filepath.Join(phys, "f")
	compactOK(t, os.Mkdir(private, 0700))
	socket := filepath.Join(private, "s")
	coreSocket := filepath.Join(private, "c")
	coreIndex := &compactLive{t: t, ctx: ctx, dir: dir, btc: c.btc, sn: coreRPC, eth: c.eth,
		manifest: c.manifest, network: c.network, proofs: c.proofs}
	startIndex := func(side *compactLive, data, sourceSocket string) indexapi.Status {
		t.Helper()
		env := append(compactFBaseEnv(), "XAP_DEV_ASCEND_SOCKET="+sourceSocket,
			"XAP_NETWORK_BTC_RPC="+side.btc, "XAP_NETWORK_SN_RPC="+side.sn, "XAP_NETWORK_ETH_RPC="+side.eth)
		side.session = c.session
		side.startCompactSidecar(boundaryService{data: data, partial: true, btcPublic: true, ascendSocket: sourceSocket},
			"", append([]indexapi.Relation{pins.Pin()}, pins.MovePins()...), &compactFStart{
				bootstrap: bootPub, env: env, status: compactFReadStatus, transport: compactFHTTP(),
			})
		c.session = side.session
		checkCompactFOwned(t, sourceSocket, os.ModeSocket, 0600)
		status, err := side.client.Status(ctx)
		compactOK(t, err)
		if status.Ready {
			t.Fatal("native F Indexer reported ready before its SatoshiNet node was reachable")
		}
		for _, view := range []indexapi.View{status.LiveView, status.StableView} {
			if v, ok := view.Tip(c.chain(1)); !ok || v.Height != -1 || v.Hash != "" {
				t.Fatal("native F Indexer must bind before its SatoshiNet node starts")
			}
		}
		return status
	}
	status := startIndex(c, "compact-native-f-data", socket)
	coreStatus := startIndex(coreIndex, "compact-native-f-core", coreSocket)
	bound, slots, policyPin, _, err := status.Identity.Binding()
	compactOK(t, err)
	wantPin, err := policy.Fingerprint()
	compactOK(t, err)
	if status.Identity.Instance != c.instance || status.Identity.Universe != indexapi.Hex(u) ||
		status.Identity.IssuanceChain != c.chain(0) || len(status.Identity.Hosts) != 3 || len(slots) != 3 ||
		bound != c.network.Budget || policyPin != wantPin || len(status.Identity.Relations) != 3 || !slices.Contains(status.Identity.Relations, pins.Pin()) || len(pins.MovePins()) != 1 || !slices.Contains(status.Identity.Relations, pins.MovePins()[0]) {
		t.Fatal("actual native F issuer identity does not match the pinned private fixture")
	}
	for i, h := range status.Identity.Hosts {
		if h.Network != "regtest" || h.Chain != c.chain(byte(i)) || h.Chain != slots[byte(i)] ||
			h.Genesis != [...]string{btcGenesis, snGenesis.String(), ethGenesis}[i] || h.StartHeight != 0 {
			t.Fatal("native F issuer did not retain the actual pinned host identities")
		}
	}
	instanceManifest, err := status.Identity.Manifest()
	compactOK(t, err)
	coreManifest, err := coreStatus.Identity.Manifest()
	compactOK(t, err)
	if c.endpoint == coreIndex.endpoint || !bytes.Equal(instanceManifest, coreManifest) {
		t.Fatal("native F nodes require separate Indexers with the same pinned instance")
	}
	bind := func(side *compactLive, sourceSocket string) []byte {
		t.Helper()
		binding, err := json.Marshal(struct {
			Socket           string `json:"socket"`
			Instance         string `json:"instance"`
			BitcoinGenesis   string `json:"bitcoin_genesis"`
			Universe         string `json:"universe"`
			BootstrapPubKey  string `json:"bootstrap_pubkey"`
			InstanceManifest []byte `json:"instance_manifest"`
			IndexerEndpoint  string `json:"indexer_endpoint,omitempty"`
			FullParameters   string `json:"full_parameters,omitempty"`
		}{sourceSocket, status.Identity.Instance, btcGenesis, status.Identity.Universe, bootPub, instanceManifest, side.endpoint, params})
		compactOK(t, err)
		return binding
	}
	bootBinding, coreBinding := bind(c, socket), bind(coreIndex, coreSocket)
	var boot, core *nativeMNode
	// LIFO cleanup drains both node authorities before stopping their Indexers.
	t.Cleanup(func() { nativeMDrain(t, boot, core) })
	boot = nativeFSpawn(t, dir, "node", c.sn, l1, bootPub, bootWords, bootBinding, false)
	core = nativeFSpawn(t, dir, "core", coreRPC, l1, corePub, coreWords, coreBinding, false)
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
	rollback := func(block, parent snhash.Hash, height int) (*nativeMNode, *nativeMNode) {
		invalidateOwnedNativeF(t, ctx, core, block, height)
		core = nil // this intentional exit has already been checked
		invalidateOwnedNativeF(t, ctx, boot, block, height)
		boot = nil
		boot = nativeFSpawn(t, dir, "node", c.sn, l1, bootPub, get("BOOTSTRAP_MNEMONIC"), bootBinding, true)
		core = nativeFSpawn(t, dir, "core", coreRPC, l1, corePub, get("CORE_MNEMONIC"), coreBinding, true)
		waitReopenedNativeF(t, ctx, boot, snGenesis.String(), parent, height, true)
		waitReopenedNativeF(t, ctx, core, snGenesis.String(), parent, height, false)
		return boot, core
	}
	result := c.runCompactNativeF(compactNativeFRun{boot: boot, core: core, coreIndex: coreIndex, warm: warm, bootstrap: bootPin, rollback: rollback,
		pins: pins, sender: compactHDIn(t, 3, u), receiver: compactHDIn(t, 4, u), seed: seed, feeSat: compactETFeeSat, exportGas: big.NewInt(40000)})
	o := result.original
	report, err = json.MarshalIndent(map[string]any{
		"instance": o.instance, "bitcoin_host": o.host.String(), "bitcoin_witness": o.witness.String(),
		"bitcoin_block": result.birth, "bitcoin_h_plus_6": result.depth, "original": o.original.String(),
		"satoshinet_bridge": result.bridge.String(), "satoshinet_registration": result.r.String() + ":0",
		"satoshinet_r_block": result.block.String(), "satoshinet_r_plus_1": result.child.String(),
		"btc_xap_fee": o.fee.String(), "btc_miner_fee_sat": o.feeSat, "btc_physical_change": o.change.String(),
		"btc_source_effect_verified_at_h": true,
		"ordinary_registration_verified": true,
		"native_f_spend_proof_verified": result.moveProof, "native_f_node_preflight_verified": true, "native_f_spend_committed": true,
		"native_f_respend_rollback_cold_reopen_verified": true,
	}, "", "  ")
	compactOK(t, err)
}
