//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
)

const (
	etD3StampName = "compact-native-t-eth-d3-session"
	etD3Stamp     = "XAP-SDK-NATIVE-T-ETH-D3-1\n"
	etD3Report    = "compact-native-t-eth-d3-report.json"
	etD3ReadPath  = "/btc-ascend/native-t-eth-d3-result"
	etD3ReadMax   = 8 << 10
)

// These are inputs from the named owner, not discovery of endpoints
// or files. The existing baseline manifest/relation arrives authenticated; no
// new relation, setup, material loader, or automatic mode is introduced here.
type etD3Owner struct {
	btc, boot, core, eth, l1, point string
	bootPub, corePub                string
	bootWords, coreWords            string
	manifest                        config.CompactParameters
	baseline                        compactProof
	ethID                           ethereumIdentity
}

func etD3OwnedDir(t *testing.T, prepared bool) (string, string) {
	t.Helper()
	mode := os.Getenv(compactNativeTETHD3Mode)
	if mode == "" || mode == "0" {
		t.Skip("explicit isolated native T to ETH D3 fixture required")
	}
	if mode != "1" || os.Getenv("XAP_SDK_COMPACT") != "1" || os.Getenv(compactNativeTMode) == "1" || os.Getenv("XAP_SDK_G19_ETHEREUM") != "1" ||
		compactETMode() || nativeTD3Mode(t) != "" || os.Getenv(compactNativeMMode) == "1" || compactM2Enabled() ||
		os.Getenv(compactNativeFMode) == "1" || os.Getenv(etLocalTEnv) == "1" || os.Getenv("XAP_SDK_ET_LOCAL_F") == "1" ||
		os.Getenv("XAP_SDK_ET_TOPOLOGY") != "" || os.Getenv("XAP_DEPLOYMENT_BOUNDARY") == "1" ||
		os.Getenv("XAP_DEPLOYMENT") == "1" || os.Getenv("XAP_GAS_MULTIBATCH") == "1" || os.Getenv("XAP_PSXT") == "1" {
		t.Fatal("ETH D3 runner requires its own explicit three-host native T case")
	}
	dir := regtestRunDir(t)
	phys, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	if filepath.Dir(phys) != "/private/tmp" || !strings.HasPrefix(filepath.Base(phys), "xap-sdk-btc-sn.") {
		t.Fatal("ETH D3 requires its separately named fresh owned physical scenario")
	}
	checkCompactFOwned(t, phys, os.ModeDir, 0700)
	path := filepath.Join(phys, etD3StampName)
	if prepared {
		if mark := etD3ReadOwned(t, path, len(etD3Stamp)); !bytes.Equal(mark, []byte(etD3Stamp)) {
			t.Fatal("ETH D3 was not prepared as its own owned case")
		}
	} else if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("ETH D3 preparation requires a fresh scenario marker")
	}
	for _, name := range []string{etD3Data, "compact-networks.toml", "te"} {
		if _, err := os.Lstat(filepath.Join(phys, name)); !os.IsNotExist(err) {
			t.Fatal("ETH D3 requires an unused sidecar, config and socket directory")
		}
	}
	return dir, phys
}

func etD3ReadOwned(t *testing.T, path string, max int) []byte {
	t.Helper()
	checkCompactFOwned(t, path, 0, 0600)
	f, err := os.Open(path)
	compactOK(t, err)
	b, err := io.ReadAll(io.LimitReader(f, int64(max+1)))
	ce := f.Close()
	compactOK(t, err)
	compactOK(t, ce)
	if len(b) == 0 || len(b) > max {
		t.Fatal("invalid size for owned ETH D3 fixture artifact", filepath.Base(path))
	}
	return b
}

func TestCompactPrepareNativeTETHD3(t *testing.T) {
	dir, phys := etD3OwnedDir(t, false)
	// Keep the actual three RegNet slots. The owned setup only supplies the
	// existing one baseline verifier, never a D3 relation or key.
	prepareCompactRegtest(t, func(m *config.CompactParameters, _ string) {
		if len(m.Slots) != 3 || m.Slots[0] != 2 || m.Slots[1] != 258 || m.Slots[2] != etD3Chain || len(m.Profiles) != 1 {
			t.Fatal("ETH D3 preparation requires the stock three-host Compact manifest")
		}
	})
	if current, err := filepath.EvalSymlinks(dir); err != nil || current != phys {
		t.Fatal("ETH D3 owned preparation directory changed")
	}
	safetySave(t, filepath.Join(phys, etD3StampName), []byte(etD3Stamp))
}

func TestCompactNativeTETHD3(t *testing.T) {
	dir, phys := etD3OwnedDir(t, true)
	params := filepath.Join(phys, "compact-params")
	checkCompactFOwned(t, params, os.ModeDir, 0700)
	checkCompactFOwned(t, filepath.Join(params, "compact.gob"), 0, 0600)
	m, err := config.ReadCompactManifest(params)
	compactOK(t, err)
	if !etD3ManifestOK(m) {
		t.Fatal("ETH D3 fixture requires only the already prepared baseline")
	}
	cp := m.Profiles[0]
	checkCompactFOwned(t, filepath.Join(params, cp.File()), 0, 0600)
	p, v, err := config.LoadCompactProfile(params, cp, m.Budget)
	compactOK(t, err)
	var ethID ethereumIdentity
	compactOK(t, json.Unmarshal(etD3ReadOwned(t, filepath.Join(phys, "ethereum-identity.json"), 1024), &ethID))
	get := func(k string) string { return os.Getenv(compactTLaunchEnv + k) }
	owner := etD3Owner{btc: get("BTC_RPC"), boot: get("BOOT_RPC"), core: get("CORE_RPC"), eth: get("ETH_RPC"),
		l1: get("L1_HOST"), point: get("L1_OUTPOINT"), bootPub: get("BOOTSTRAP_PUBKEY"), corePub: get("CORE_PUBKEY"),
		bootWords: get("BOOTSTRAP_MNEMONIC"), coreWords: get("CORE_MNEMONIC"), manifest: m, baseline: compactProof{p: p, v: v}, ethID: ethID}
	var raw []byte
	t.Cleanup(func() {
		if !t.Failed() && len(raw) != 0 {
			safetySave(t, filepath.Join(phys, etD3Report), raw)
		}
	})
	report := etD3RunOwned(t, dir, phys, owner)
	raw, err = json.MarshalIndent(report, "", "  ")
	compactOK(t, err)
}

func etD3SameIssuer(c *compactLive, actual indexapi.Status, pinned indexapi.Identity) {
	c.t.Helper()
	i := actual.Identity
	wantCount := 1 + len(c.nativeMBasketPins()) + len(c.manifest.BasketProfiles)
	if c.ethFull != nil {
		wantCount += len(c.ethFull.Pins())
	}
	if c.ethSemi != nil {
		wantCount += len(c.ethSemi.pins)
	}
	if i.Validate() != nil || !slices.Equal(i.Hosts, pinned.Hosts) || len(i.Hosts) != 3 ||
		!slices.Equal(i.Relations, pinned.Relations) || len(i.Relations) != wantCount || i.Instance != pinned.Instance || i.Instance != c.instance ||
		i.Universe != pinned.Universe || i.CompactBinding != pinned.CompactBinding ||
		i.IssuanceChain != pinned.IssuanceChain || i.MaxActionBytes != pinned.MaxActionBytes ||
		actual.LiveView.Instance != i.Instance || actual.StableView.Instance != i.Instance {
		c.t.Fatal("the exact authenticated ETH D3 three-host issuer changed")
	}
}

func etD3VerifyIssuer(c *compactLive, s indexapi.Status, hosts [3]indexapi.Host, baseline indexapi.Relation) {
	etD3VerifyIssuerPrefix(c, s, hosts, baseline, true)
}

func etD3VerifyIssuerPrefix(c *compactLive, s indexapi.Status, hosts [3]indexapi.Host, baseline indexapi.Relation, requireEmptyPrefix bool) {
	c.t.Helper()
	i := s.Identity
	etD3SameIssuer(c, s, i)
	pins := []indexapi.Relation{baseline}
	if c.ethFull != nil {
		pins = append(pins, c.ethFull.Pins()...)
	}
	if c.ethSemi != nil {
		pins = append(pins, c.ethSemi.pins...)
	}
	pins = append(pins, c.nativeMBasketPins()...)
	pins = append(pins, c.btcBasketPins()...)
	slices.SortFunc(pins, func(a, b indexapi.Relation) int { return strings.Compare(a.Name, b.Name) })
	if !slices.Equal(i.Hosts, hosts[:]) || i.IssuanceChain != c.chain(0) || i.Universe != indexapi.Hex(c.network.Policy.Instance().Universe) ||
		!slices.Equal(i.Relations, pins) {
		c.t.Fatal("ETH D3 requires its exact BTC/SatoshiNet/Geth genesis, activation and baseline verifier identity")
	}
	budget, slots, fp, rule, err := i.Binding()
	compactOK(c.t, err)
	wantFP, err := c.network.Policy.Fingerprint()
	compactOK(c.t, err)
	if budget != c.network.Budget || fp != wantFP || rule != c.manifest.TickerRule || len(slots) != 3 {
		c.t.Fatal("ETH D3 sidecar did not pin the same three-host Gas policy and budget")
	}
	for idx, host := range hosts {
		if slots[byte(idx)] != host.Chain {
			c.t.Fatal("ETH D3 sidecar did not enable the exact source/target slots")
		}
	}
	if requireEmptyPrefix {
		for _, v := range []indexapi.View{s.LiveView, s.StableView} {
			frontier, ok := v.Tip(c.chain(1))
			if !ok || frontier != (indexapi.Frontier{Height: -1}) || len(v.Chains) != 3 {
				c.t.Fatal("the ETH D3 issuer must bind listener-first with no preexisting SatoshiNet prefix")
			}
		}
	}
}

func etD3HostConfig(c *compactLive) ([3]indexapi.Host, string) {
	c.t.Helper()
	var actualBTC, chainID, geth string
	var eth struct{ Hash string }
	regtestRPC(c.t, c.btc, "getblockhash", []any{0}, false, &actualBTC)
	regtestRPC(c.t, c.eth, "eth_chainId", []any{}, false, &chainID)
	regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{"0x0", false}, false, &eth)
	regtestRPC(c.t, c.eth, "web3_clientVersion", []any{}, false, &geth)
	genesis := strings.TrimPrefix(eth.Hash, "0x")
	if actualBTC != btcparams.RegressionNetParams.GenesisHash.String() || chainID != "0x539" || chainID != c.ethID.ChainID ||
		eth.Hash != "0x"+genesis || eth.Hash != c.ethID.Genesis || !chainindex.ValidHash(genesis) || genesis == strings.Repeat("0", 64) ||
		!strings.HasPrefix(geth, "Geth/") || geth != c.ethID.Version || c.ethID.Mode != "geth-dev-real-execution-simulated-consensus" {
		c.t.Fatal("ETH D3 did not retain the actual owned Bitcoin regtest and Geth dev identity")
	}
	// SN is not running yet. The stock expected hash is checked against both
	// independently started nodes before either T block is produced.
	snGenesis := snparams.RegressionNetParams.GenesisHash.String()
	hosts := [3]indexapi.Host{{Chain: c.chain(0), Network: "regtest", Genesis: actualBTC},
		{Chain: c.chain(1), Network: "regtest", Genesis: snGenesis},
		{Chain: c.chain(2), Network: "regtest", Genesis: genesis}}
	var cfg strings.Builder
	for idx, h := range hosts {
		name := [3]string{"bitcoin", "satoshinet", "ethereum"}[idx]
		env := [3]string{"XAP_NETWORK_BTC_RPC", "XAP_NETWORK_SN_RPC", "XAP_NETWORK_ETH_RPC"}[idx]
		want := h.Genesis
		if idx == 2 {
			want = eth.Hash
		}
		fmt.Fprintf(&cfg, "[regtest.%s]\nactivation_height = %d\nrpc_env = %q\ngenesis = %q\n", name, h.StartHeight, env, want)
		if idx < 2 {
			cfg.WriteString("rpc_network = \"regtest\"\n\n")
		} else {
			fmt.Fprintf(&cfg, "chain_id = %q\n", chainID)
		}
	}
	return hosts, cfg.String()
}

func etD3ManifestOK(m config.CompactParameters) bool {
	return len(m.Profiles) == 1 && m.Profiles[0].Shape.Relation() == shape(envelope.Deploy, 0, nil, nil).Relation() &&
		len(m.SemiProfiles) == 0 && len(m.FullNativeProfiles) == 0 && len(m.Slots) == 3 && m.Slots[0] == 2 &&
		m.Slots[1] == 258 && m.Slots[2] == etD3Chain && m.Budget == liveBudget
}

func etD3RunOwned(t *testing.T, dir, phys string, owner etD3Owner) map[string]any {
	t.Helper()
	if owner.baseline.v == nil || !etD3ManifestOK(owner.manifest) || os.Getenv(compactNativeTETHD3Mode) != "1" {
		t.Fatal("ETH D3 runner requires its named authority and prepared existing baseline")
	}
	roles := []string{owner.boot, owner.core, owner.btc}
	endpoints := make(map[string]bool)
	for i, endpoint := range append(roles, owner.eth, "http://"+owner.l1) {
		addr := compactFLocal(t, endpoint, i < len(roles))
		if endpoints[addr] {
			t.Fatal("ETH D3 requires distinct owned Bitcoin/SN/Core/Geth/L1 endpoints")
		}
		endpoints[addr] = true
	}
	bootPin, corePin := compactFPublicKey(t, owner.bootPub), compactFPublicKey(t, owner.corePub)
	if bootPin == corePin || owner.bootWords == "" || owner.coreWords == "" || owner.bootWords == owner.coreWords {
		t.Fatal("ETH D3 requires its two independent stock Bootstrap and Core roles")
	}
	_, err := indexapi.ParseOutPoint(owner.point)
	compactOK(t, err)
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(t, err)
	const btc = uint32(2)
	m := owner.manifest
	policy, err := gas.NewPolicy(m.Gas)
	compactOK(t, err)
	if policy.Instance() != (envelope.Context{Universe: u, Chain: btc}) {
		t.Fatal("ETH D3 has the wrong actual regtest Gas policy instance")
	}
	fp, err := owner.baseline.v.Fingerprint()
	compactOK(t, err)
	relation := indexapi.Relation{Name: m.Profiles[0].Shape.Relation(), Fingerprint: indexapi.Hex(fp)}
	scope, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(scope, 16*time.Minute)
	t.Cleanup(cancel)
	c := &compactLive{t: t, ctx: ctx, dir: dir, nativeT: true, btc: owner.btc, sn: owner.boot, eth: owner.eth, ethID: owner.ethID,
		manifest: m, network: xapsdk.CompactNetwork{Policy: policy, Slots: m.Slots, Budget: m.Budget},
		proofs: map[string]compactProof{relation.Name: owner.baseline}}
	hosts, cfg := etD3HostConfig(c)
	safetySave(t, filepath.Join(phys, "compact-networks.toml"), []byte(cfg))
	private := filepath.Join(phys, "te")
	compactOK(t, os.Mkdir(private, 0700))
	checkCompactFOwned(t, private, os.ModeDir, 0700)
	socket := filepath.Join(private, "s")
	env := append(compactFBaseEnv(), "XAP_DEV_ASCEND_SOCKET="+socket, "XAP_NETWORK_BTC_RPC="+c.btc,
		"XAP_NETWORK_SN_RPC="+c.sn, "XAP_NETWORK_ETH_RPC="+c.eth)
	c.startETD3Sidecar(boundaryService{data: etD3Data, partial: true, btcPublic: true, ascendSocket: socket},
		&compactTStart{bootstrap: owner.bootPub, env: env, status: compactFReadStatus, transport: compactFHTTP()})
	if c.client == nil || c.stop == nil || c.instance == "" {
		t.Fatal("ETH D3 did not get the actual paired owned sidecar")
	}
	s, err := c.client.Status(c.ctx)
	compactOK(t, err)
	etD3VerifyIssuer(c, s, hosts, relation)
	checkCompactFOwned(t, socket, os.ModeSocket, 0600)
	observe := etD3Open(c, socket)
	binding, err := json.Marshal(struct {
		Socket          string `json:"socket"`
		Instance        string `json:"instance"`
		BitcoinGenesis  string `json:"bitcoin_genesis"`
		Universe        string `json:"universe"`
		BootstrapPubKey string `json:"bootstrap_pubkey"`
		EthereumGenesis string `json:"ethereum_genesis,omitempty"`
	}{socket, s.Identity.Instance, hosts[0].Genesis, s.Identity.Universe, owner.bootPub, hosts[2].Genesis})
	compactOK(t, err)
	var boot, core *nativeMNode
	t.Cleanup(func() { nativeMDrain(t, boot, core) }) // Keep real issuer live until both FD owners are drained.
	boot = nativeTSpawn(t, dir, "node", owner.boot, owner.l1, owner.bootPub, owner.bootWords, binding, false)
	core = nativeTSpawn(t, dir, "core", owner.core, owner.l1, owner.corePub, owner.coreWords, binding, false)
	owner.bootWords, owner.coreWords = "", ""
	snGenesis := *snparams.RegressionNetParams.GenesisHash
	nativeMWaitNode(t, ctx, boot, snGenesis.String(), true)
	nativeMWaitNode(t, ctx, core, snGenesis.String(), false)
	warm, _ := nativeMWarm(c, boot, core, snGenesis, owner.point, nil)
	c.root = satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if c.root == nil {
		t.Fatal("missing actual ETH D3 source wallet")
	}
	c.signer, err = xapsdk.NewHostWallet(c.root, 3)
	compactOK(t, err)
	regtestRPC(t, c.btc, "getnewaddress", []any{}, true, &c.mining)
	report := make(map[string]any)
	in := etD3Inbound(c, boot, core, warm, snGenesis, bootPin, s.Identity, report)
	etD3Run(c, in, etD3BindControl(c, in, observe), observe, report)
	return report
}

// The named domain can only invoke the two stock h35 roles over their own
// already enrolled sockets. Inbound and plain h36 retain the old 1–4 path.
func etD3BindControl(owner *compactLive, in etD3Arrival, observe etD3Observe) etD3Control {
	return func(c *compactLive, n *nativeMNode, op byte, height int, parent, r, block snhash.Hash, body []byte) (snhash.Hash, []byte) {
		c.t.Helper()
		compactOK(c.t, c.ctx.Err())
		if c != owner || !c.nativeT || os.Getenv(compactNativeTETHD3Mode) != "1" || observe == nil ||
			height != etD3At || parent != in.parent || parent == (snhash.Hash{}) || r != in.anchor.TxHash() || r == (snhash.Hash{}) ||
			n == nil || n.conn == nil || len(body) == 0 || len(body) > snwire.MaxBlockPayload ||
			!(op == 9 && n == in.boot && block == (snhash.Hash{}) && len(body) <= 32<<10 || op == 10 && n == in.core && block != (snhash.Hash{})) {
			c.t.Fatal("ETH D3 XTR1 requires the actual isolated approved h35/R roles and exact bounded body")
		}
		return nativeTControlFrame(c, n, op, height, parent, r, block, body)
	}
}

type etD3ResultSource struct {
	TxID             string `json:"txid"`
	Vout             uint32 `json:"vout"`
	Witness          string `json:"wtxid"`
	Height           uint64 `json:"height"`
	Block            string `json:"block_hash"`
	Parent           string `json:"parent_hash"`
	Slot             uint32 `json:"tx_index"`
	Registration     string `json:"registration_txid"`
	RegistrationVout uint32 `json:"registration_vout"`
}

type etD3ResultAsset struct {
	Ticker     string `json:"ticker"`
	Precision  uint8  `json:"precision"`
	Amount     string `json:"amount"`
	Deploy     uint32 `json:"deployment_chain"`
	DeployHost string `json:"deployment_host_txid"`
}

type etD3ResultSpend struct {
	Host       string `json:"host_txid"`
	Height     uint64 `json:"height"`
	Block      string `json:"block_hash"`
	Slot       uint32 `json:"tx_index"`
	Carrier    uint32 `json:"carrier_index"`
	Successor  string `json:"successor_txid"`
	OutputVout uint32 `json:"successor_vout"`
}

type etD3Result struct {
	Version      uint8             `json:"version"`
	View         indexapi.View     `json:"view"`
	State        string            `json:"state"`
	Source       etD3ResultSource  `json:"source"`
	Confirmation string            `json:"confirmation_block_hash"`
	Destination  uint32            `json:"destination_chain"`
	Pay          []byte            `json:"pay_script"`
	Assets       []etD3ResultAsset `json:"assets"`
	Spend        *etD3ResultSpend  `json:"spend"`
}

// The result is a distinct bounded same-UID read of this actual reducer, not
// a marker, legacy status projection, mock authority, or a TCP fallback.
func etD3Open(c *compactLive, socket string) etD3Observe {
	c.t.Helper()
	info, err := os.Lstat(socket)
	compactOK(c.t, err)
	repin := func() error {
		current, err := os.Lstat(socket)
		if err != nil {
			return err
		}
		stat, ok := current.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Geteuid() || current.Mode().Type() != os.ModeSocket || current.Mode().Perm() != 0600 || !os.SameFile(info, current) {
			return errors.New("ETH D3 effective socket no longer matches the actual private listener")
		}
		return nil
	}
	compactOK(c.t, repin())
	dialer := net.Dialer{Timeout: 5 * time.Second}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: etD3ReadMax,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != "localhost:80" {
				return nil, indexapi.ErrRequest
			}
			if err := repin(); err != nil {
				return nil, err
			}
			conn, err := dialer.DialContext(ctx, "unix", socket)
			if err == nil {
				if proof := repin(); proof != nil {
					_ = conn.Close()
					return nil, proof
				}
			}
			return conn, err
		},
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	read := func(c *compactLive, method string, payload []byte) (int, http.Header, []byte) {
		c.t.Helper()
		request, err := http.NewRequestWithContext(c.ctx, method, "http://localhost"+etD3ReadPath, bytes.NewReader(payload))
		compactOK(c.t, err)
		if method == http.MethodPost {
			request.Header.Set("Content-Type", "application/json")
		}
		reply, err := client.Do(request)
		compactOK(c.t, err)
		defer reply.Body.Close()
		body, err := io.ReadAll(io.LimitReader(reply.Body, etD3ReadMax+1))
		compactOK(c.t, err)
		compactOK(c.t, repin())
		if len(body) > etD3ReadMax || reply.Header.Get("Cache-Control") != "no-store" || reply.Header.Get("Content-Encoding") != "" {
			c.t.Fatal("ETH D3 must return a bounded uncached result from its private listener")
		}
		return reply.StatusCode, reply.Header, body
	}
	status, headers, raw := read(c, http.MethodHead, nil)
	if status != http.StatusMethodNotAllowed || headers.Get("Allow") != http.MethodPost || len(raw) != 0 {
		c.t.Fatal("ETH D3 cannot start either node without the actual effective result route")
	}
	const pending, ready, consumed = 1, 2, 3
	phase := 0
	return func(c *compactLive, q indexapi.Query, want etD3Want) bool {
		c.t.Helper()
		if q.ExpectedView == nil || q.Scope != indexapi.Live || q.ExpectedView.Scope != indexapi.Live || q.ExpectedView.Instance != c.instance ||
			len(q.ExpectedView.Chains) != 3 || want.id.Hash == (envelope.TxID{}) || want.id.Index != 0 {
			c.t.Fatal("ETH D3 effective read requires the actual N:0 and exact held three-host Live view")
		}
		compactOK(c.t, q.ExpectedView.Validate())
		request, err := json.Marshal(nativeTD3ResultReq{1, c.instance, *q.ExpectedView, want.id.Hash.String(), want.id.Index})
		compactOK(c.t, err)
		if len(request) > etD3ReadMax {
			c.t.Fatal("ETH D3 scoped request exceeded its private bound")
		}
		status, headers, raw := read(c, http.MethodPost, request)
		if status == http.StatusServiceUnavailable && len(raw) == 0 {
			return false // no effective result at this cut, never a substitute for proof
		}
		if status != http.StatusOK || headers.Get("Content-Type") != "application/json" {
			c.t.Fatalf("ETH D3 private result query failed (HTTP %d)", status)
		}
		var a etD3Result
		compactOK(c.t, json.Unmarshal(raw, &a))
		canonical, err := json.Marshal(a)
		compactOK(c.t, err)
		if !bytes.Equal(raw, canonical) || a.Version != 1 || a.View.Validate() != nil || !a.View.Equal(*q.ExpectedView) {
			c.t.Fatal("ETH D3 result moved outside the exact canonical private view")
		}
		if a.State == "awaiting_binding" {
			if phase != 0 || a.Source != (etD3ResultSource{}) || a.Confirmation != "" || a.Destination != 0 || a.Pay != nil ||
				a.Assets == nil || len(a.Assets) != 0 || a.Spend != nil {
				c.t.Fatal("unbound ETH D3 route exposed unproved custody facts or replaced an already authenticated result")
			}
			return false
		}
		src := etD3ResultSource{want.id.Hash.String(), want.id.Index, want.witness.String(), etD3At, want.block.String(), want.parent.String(),
			1, want.reg.Hash.String(), want.reg.Index}
		if a.Source != src || a.Destination != etD3Chain || !bytes.Equal(a.Pay, want.condition) || want.amount == nil || len(a.Assets) != 1 ||
			a.Assets[0] != (etD3ResultAsset{"gas", want.precision, want.amount.String(), want.gas.HostChain, want.gas.HostTxID}) {
			c.t.Fatal("ETH D3 effective custody has different N/W/B/P/R, EOA lock or accepted Gas deployment/amount")
		}
		if want.child == (snhash.Hash{}) {
			if phase > pending || a.State != "pending" || a.Confirmation != "" || a.Spend != nil || want.first != nil {
				c.t.Fatal("ETH D3 exposed selectable custody without its real approved child")
			}
			phase = pending
			return true
		}
		if a.Confirmation != want.child.String() {
			c.t.Fatal("ETH D3 custody is not bound to the independently checked actual h36 child")
		}
		if want.first == nil {
			if phase < pending || phase > ready || a.State != "ready" || a.Spend != nil {
				c.t.Fatal("ETH D3 did not expose only the mature unspent N:0 after the actual h36")
			}
			phase = ready
			return true
		}
		x := want.first
		spend := etD3ResultSpend{strings.TrimPrefix(x.host, "0x"), x.block.Height, x.block.Hash, x.slot, 0, x.out.id.Hash.String(), x.out.id.Index}
		if phase < ready || a.State != "consumed" || a.Spend == nil || *a.Spend != spend {
			c.t.Fatal("ETH D3 did not preserve the actual accepting EIP slot and sole ETH-local P:0 successor")
		}
		phase = consumed
		return true
	}
}
