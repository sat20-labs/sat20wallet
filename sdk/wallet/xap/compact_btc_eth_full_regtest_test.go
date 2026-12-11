//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

	btcparams "github.com/btcsuite/btcd/chaincfg"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	ethcommon "github.com/ethereum/go-ethereum/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/xap-indexer/config"
	ethraw "github.com/sat20-labs/xap-indexer/indexer/ethereum"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	btcETHFLaunchEnv = "SATOSHINET_XAP_BTC_ETH_F_"
	btcETHFReport    = "compact-btc-eth-full-f-report.json"
)

func btcETHFSpawn(t *testing.T, root, role, endpoint, l1, pub, words, binding string) *nativeMNode {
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
		"SATOSHINET_RPCTEST_XAP_COMBINED_F_ETH="+binding, "SATOSHINET_RPCTEST_XAP_COMBINED_F_ETH_FD=3")
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	compactOK(t, err)
	parent := os.NewFile(uintptr(fds[0]), "xap-btc-eth-f-owner")
	child := os.NewFile(uintptr(fds[1]), "xap-btc-eth-f-node")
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
	path := filepath.Join(dir, "btc-eth-f.log")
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

func btcETHFAccepted(c *compactLive, d btcETHFSourceDraft) indexapi.TransactionResponse {
	c.t.Helper()
	var result indexapi.TransactionResponse
	c.boundaryWait(func() bool {
		r, err := c.client.TransactionStatus(c.ctx, btcETHFOriginChain, d.host.String())
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if r.XAPState == "rejected" || r.XAPState == "mixed" {
			c.t.Fatalf("BTC→ETH F source H reached a terminal non-accepted outcome: H=%s state=%s actions=%+v",
				d.host, r.XAPState, r.Actions)
		}
		if r.HostState != "mined" || r.Block == nil || r.XAPState != "accepted" {
			return false
		}
		result = r
		return true
	})
	if result.View == nil || len(result.Actions) != 1 || result.Actions[0].State != "accepted" ||
		result.Actions[0].TxID != d.original.Hash.String() || !bytes.Equal(result.Actions[0].Envelope, d.routed) ||
		!bytes.Equal(result.Actions[0].Base, d.canonicalBase) || !slices.Contains(result.Actions[0].SUTXOIDs, d.original.String()) {
		c.t.Fatalf("BTC→ETH F source H/P is not the exact accepted original: H=%s P=%s actions=%+v",
			d.host, d.original, result.Actions)
	}
	return result
}

func btcETHFSourceProjection(c *compactLive, q indexapi.Query, d btcETHFSourceDraft,
	status indexapi.TransactionResponse, src btcETHFSourceRead) (indexapi.CompactBlock, indexapi.PublicationResponse) {
	c.t.Helper()
	if q.ExpectedView == nil || status.Block == nil || status.Block.Height != src.at.Height || status.Block.Hash != src.at.BlockHash {
		c.t.Fatal("BTC→ETH F source projection is not pinned to the actual original H")
	}
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: btcETHFOriginChain,
		Height: src.at.Height, BlockHash: src.at.BlockHash, Limit: indexapi.MaxItems})
	compactOK(c.t, err)
	if !page.Done || page.Chain != btcETHFOriginChain || page.Height != src.at.Height || page.BlockHash != src.at.BlockHash ||
		len(page.Actions) != 1 || page.Actions[0].TxID != d.original.Hash.String() ||
		!bytes.Equal(page.Actions[0].Envelope, d.routed) || !bytes.Equal(page.Actions[0].Base, d.canonicalBase) ||
		page.TotalFee != d.fee.String() {
		c.t.Fatalf("BTC→ETH F original H did not debit its exact XAP fee once: H=%s P=%s fee=%s total=%s actions=%+v",
			d.host, d.original, d.fee, page.TotalFee, page.Actions)
	}
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: d.original.Hash.String()})
	compactOK(c.t, err)
	if !origin.View.Equal(*q.ExpectedView) || origin.TxID != d.original.Hash.String() || origin.Chain != btcETHFOriginChain ||
		origin.HostTxID != d.host.String() || origin.Block.Height != src.at.Height || origin.Block.Hash != src.at.BlockHash || origin.System {
		c.t.Fatal("BTC→ETH F P:1 origin differs from the exact accepted Bitcoin H")
	}
	pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: d.original.String()})
	compactOK(c.t, err)
	if !pub.View.Equal(*q.ExpectedView) || pub.SUTXOID != d.original.String() || pub.TxID != d.original.Hash.String() ||
		pub.Chain != btcETHFOriginChain || pub.HostTxID != d.host.String() || pub.Block != *status.Block ||
		pub.Output != d.original.Index || !pub.Current || pub.System || !bytes.Equal(pub.Envelope, d.routed) ||
		!bytes.Equal(pub.Base, d.canonicalBase) {
		c.t.Fatal("BTC→ETH F P:1 publication is not the exact current original H and canonical Base")
	}
	return page, pub
}

func TestCompactBTCETHFullFRegtest(t *testing.T) {
	dir, phys := btcETHFullDir(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Minute)
	defer cancel()
	scope, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	get := func(name string) string { return os.Getenv(btcETHFLaunchEnv + name) }
	c := &compactLive{t: t, ctx: scope, dir: dir, proofs: make(map[string]compactProof),
		btc: get("BTC_RPC"), sn: get("BOOT_RPC"), eth: get("ETH_RPC"),
		funding: [2][]byte{}, gasCoins: make(map[byte]xapsdk.CompactCoin), business: make(map[byte]xapsdk.CompactCoin),
		secondary: make(map[byte]xapsdk.CompactCoin), assets: make(map[asset.Ref]txcore.Asset)}
	coreRPC, l1, point := get("CORE_RPC"), get("L1_HOST"), get("L1_OUTPOINT")
	bootPub, corePub := get("BOOTSTRAP_PUBKEY"), get("CORE_PUBKEY")
	bootWords, coreWords := get("BOOTSTRAP_MNEMONIC"), get("CORE_MNEMONIC")
	if bootPub == "" || corePub == "" || bootWords == "" || coreWords == "" || bootWords == coreWords || point == "" {
		t.Fatal("BTC→ETH F requires its separate actual Bootstrap and Core roles and BTC funding")
	}
	bootPin, corePin := compactFPublicKey(t, bootPub), compactFPublicKey(t, corePub)
	if bootPin == corePin {
		t.Fatal("BTC→ETH F requires distinct scheduled Bootstrap and Core identities")
	}
	_, err := indexapi.ParseOutPoint(point)
	compactOK(t, err)
	addrs := map[string]struct{}{}
	for _, endpoint := range []struct {
		url   string
		admin bool
	}{{c.btc, true}, {c.sn, true}, {coreRPC, true}, {c.eth, false}} {
		a := compactFLocal(t, endpoint.url, endpoint.admin)
		if _, exists := addrs[a]; exists {
			t.Fatal("BTC→ETH F requires distinct actual Bitcoin, Bootstrap, Core and Geth services")
		}
		addrs[a] = struct{}{}
	}
	params := filepath.Join(dir, "compact-params")
	checkCompactFOwned(t, params, os.ModeDir, 0700)
	checkCompactFOwned(t, filepath.Join(params, "compact.gob"), 0, 0600)
	c.manifest, err = config.ReadCompactManifest(params)
	compactOK(t, err)
	if len(c.manifest.Profiles) != 1 || len(c.manifest.SemiProfiles) != 0 || len(c.manifest.FullNativeProfiles) != 2 {
		t.Fatal("BTC→ETH F requires the existing baseline and exactly its two typed offline verifier bundles")
	}
	cp := c.manifest.Profiles[0]
	checkCompactFOwned(t, filepath.Join(params, cp.File()), 0, 0600)
	policy, err := gas.NewPolicy(c.manifest.Gas)
	compactOK(t, err)
	c.network = xapsdk.CompactNetwork{Policy: policy, Slots: c.manifest.Slots, Budget: c.manifest.Budget}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(t, err)
	if policy.Instance() != (envelope.Context{Universe: u, Chain: 2}) || c.network.Budget != liveBudget ||
		len(c.network.Slots) != 3 || c.chain(0) != 2 || c.chain(1) != 258 || c.chain(2) != 514 {
		t.Fatal("BTC→ETH F did not load its exact BTC/SatoshiNet/Geth Regtest host slots")
	}
	base, verifier, err := config.LoadCompactProfile(params, cp, c.manifest.Budget)
	compactOK(t, err)
	c.proofs[cp.Shape.Relation()] = compactProof{p: base, v: verifier}
	baseFP, err := verifier.Fingerprint()
	compactOK(t, err)
	basePin := indexapi.Relation{Name: cp.Shape.Relation(), Fingerprint: indexapi.Hex(baseFP)}
	full, err := config.LoadBTCETHFullCombinedProofs(params, c.manifest.Budget)
	compactOK(t, err)
	proofs := btcETHFProofs{budget: full.Budget(), creation: full.Creation(), move: full.Move()}
	if proofs.creation == nil || proofs.move == nil || len(full.Pins()) != 2 {
		t.Fatal("BTC→ETH F did not load its pinned Creation row and independent F1→F1 Move verifier")
	}
	var ethID ethereumIdentity
	compactOK(t, json.Unmarshal(etD3ReadOwned(t, filepath.Join(phys, "ethereum-identity.json"), 1024), &ethID))
	c.ethID = ethID
	var btcGenesis string
	regtestRPC(t, c.btc, "getblockhash", []any{0}, false, &btcGenesis)
	if btcGenesis != btcparams.RegressionNetParams.GenesisHash.String() {
		t.Fatal("BTC→ETH F runner did not provide the exact Bitcoin Regtest genesis")
	}
	var ethGenesis struct {
		Hash string `json:"hash"`
	}
	regtestRPC(t, c.eth, "eth_getBlockByNumber", []any{"0x0", false}, false, &ethGenesis)
	if c.ethID.ChainID != "0x539" || c.ethID.Genesis != ethGenesis.Hash || !chainindex.ValidHash(strings.TrimPrefix(ethGenesis.Hash, "0x")) {
		t.Fatal("BTC→ETH F runner did not preserve its actual Geth chain ID and genesis")
	}
	snGenesis := *snparams.RegressionNetParams.GenesisHash
	var cfg strings.Builder
	fmt.Fprintf(&cfg, "[regtest.bitcoin]\nactivation_height = 0\nrpc_env = \"XAP_NETWORK_BTC_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n\n", btcGenesis)
	fmt.Fprintf(&cfg, "[regtest.satoshinet]\nactivation_height = 0\nrpc_env = \"XAP_NETWORK_SN_RPC\"\ngenesis = %q\nrpc_network = \"regtest\"\n\n", snGenesis.String())
	fmt.Fprintf(&cfg, "[regtest.ethereum]\nactivation_height = 0\nrpc_env = \"XAP_NETWORK_ETH_RPC\"\ngenesis = %q\nchain_id = \"0x539\"\n", ethGenesis.Hash)
	safetySave(t, filepath.Join(dir, "compact-networks.toml"), []byte(cfg.String()))
	private := filepath.Join(phys, "btc-eth-full-f")
	compactOK(t, os.Mkdir(private, 0700))
	socket := filepath.Join(private, "s")
	env := append(compactFBaseEnv(), "XAP_DEV_ASCEND_SOCKET="+socket,
		"XAP_NETWORK_BTC_RPC="+c.btc, "XAP_NETWORK_SN_RPC="+c.sn, "XAP_NETWORK_ETH_RPC="+c.eth)
	c.startBTCETHFullSidecar(boundaryService{data: btcETHFullLive, partial: true, btcPublic: true, ascendSocket: socket},
		&compactPrivateStart{bootstrap: bootPub, env: env, status: compactFReadStatus, transport: compactFHTTP()})
	q := c.etQuery()
	proofs.check(c, q)
	status, err := c.client.Status(scope)
	compactOK(t, err)
	if len(status.Identity.Relations) != 3 || !slices.Contains(status.Identity.Relations, basePin) ||
		!slices.Contains(status.Identity.Relations, full.Pins()[0]) || !slices.Contains(status.Identity.Relations, full.Pins()[1]) {
		t.Fatal("BTC→ETH F issuer did not bind its actual baseline plus both separately pinned verifiers")
	}
	for _, view := range []indexapi.View{status.LiveView, status.StableView} {
		if head, ok := view.Tip(btcETHFSNChain); !ok || head.Height != -1 || head.Hash != "" {
			t.Fatal("BTC→ETH F sidecar must be bound before the stock SatoshiNet bridge")
		}
	}
	instance, err := json.Marshal(struct {
		Socket          string `json:"socket"`
		Instance        string `json:"instance"`
		BitcoinGenesis  string `json:"bitcoin_genesis"`
		Universe        string `json:"universe"`
		BootstrapPubKey string `json:"bootstrap_pubkey"`
		EthereumGenesis string `json:"ethereum_genesis"`
	}{socket, status.Identity.Instance, btcGenesis, status.Identity.Universe, bootPub, strings.TrimPrefix(ethGenesis.Hash, "0x")})
	compactOK(t, err)
	var boot, core *nativeMNode
	t.Cleanup(func() { nativeMDrain(t, boot, core) })
	boot = btcETHFSpawn(t, dir, "node", c.sn, l1, bootPub, bootWords, string(instance))
	core = btcETHFSpawn(t, dir, "core", coreRPC, l1, corePub, coreWords, string(instance))
	bootWords, coreWords = "", ""
	nativeMWaitNode(t, scope, boot, snGenesis.String(), true)
	nativeMWaitNode(t, scope, core, snGenesis.String(), false)
	c.root = satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if c.root == nil {
		t.Fatal("BTC→ETH F actual source wallet unavailable")
	}
	ethSNFund(c)
	warm, _ := nativeMWarm(c, boot, core, snGenesis, point, nil)
	c.waitHeads()
	stock := btcETHFStock{owner: c, boot: boot, core: core, bootstrap: bootPin, coreSigner: corePin}
	prefix := stock.bridge(warm)
	c.waitHeads()
	mint, gasRef := nativeMFixedGas(c)
	c.waitHeads()
	q = c.etQuery()
	proofs.check(c, q)
	sender := compactHDIn(t, 4, u)
	receiver := compactHDIn(t, 5, u)
	owner := compactHDIn(t, 5, u)
	moveReceiver := compactHDIn(t, 6, u)
	seedN, err := rand.Int(rand.Reader, new(big.Int).Sub(fr.Modulus(), big.NewInt(1)))
	compactOK(t, err)
	seedN.Add(seedN, big.NewInt(1))
	var seed [32]byte
	seedN.FillBytes(seed[:])
	seedN.SetInt64(0)
	defer clear(seed[:])
	draft := c.prepareBTCETHFSource(q, proofs, mint, sender, receiver, seed)
	c.t.Logf("BTC→ETH F source signed: H=%s W=%s P=%s GAS fee=%s BTC fee=%d sat", draft.host, draft.witness, draft.original, draft.fee, draft.feeSat)
	c.etBroadcast(btcETHFOriginChain, draft.raw, draft.host.String())
	stock.rejectUnconfirmed(prefix, draft)
	birth := c.mineBTC(draft.host.String())
	c.waitHeads()
	hHeight := c.tip(0)
	originBlock, txs := nativeMBTCBlock(c, btcGenesis, hHeight, birth)
	source := c.readBTCETHFSource(draft, proofs, hHeight, birth)
	if source.block.Hash != originBlock.Hash || len(txs) != 2 {
		t.Fatal("BTC→ETH F source reader and actual Bitcoin H block differ")
	}
	accepted := btcETHFAccepted(c, draft)
	q = c.etQuery()
	page, publication := btcETHFSourceProjection(c, q, draft, accepted, source)
	spent, err := c.client.Spent(scope, indexapi.SpentRequest{Query: q, Chain: btcETHFOriginChain, IDs: []string{draft.previous.Record.ID.String()}})
	compactOK(t, err)
	if len(spent.Items) != 1 || spent.Items[0].ID != draft.previous.Record.ID.String() || !spent.Items[0].Spent {
		t.Fatal("BTC→ETH F did not debit the actual accepted Gas MINT outpoint at H")
	}
	c.t.Logf("BTC→ETH F source accepted at H: H=%s P=%s XAP-fee=%s block-total=%s", draft.host, draft.original, draft.fee, page.TotalFee)
	registration := stock.register(prefix, source)
	child := stock.child(source, registration)
	c.waitHeads()
	for _, entry := range []struct {
		height int
		hash   snhash.Hash
	}{{btcETHFRegistrationHeight, registration.block}, {btcETHFChildHeight, child}} {
		block, err := c.client.CompactBlock(scope, indexapi.ScanRequest{Query: c.etQuery(), Chain: c.chain(1),
			Height: uint64(entry.height), BlockHash: entry.hash.String(), Limit: indexapi.MaxItems})
		compactOK(t, err)
		if !block.Done || len(block.Actions) != 0 || block.TotalFee != "0" {
			t.Fatal("BTC→ETH F stock metadata block created an XAP action or protocol fee", entry.height)
		}
	}
	depth := c.etGenerateBTC(6, c.mining)
	if len(depth) != 6 {
		t.Fatal("BTC→ETH F requires exactly six actual Bitcoin successors for H maturity")
	}
	parent := birth
	for i, hash := range depth {
		block, txs := nativeMBTCBlock(c, btcGenesis, hHeight+uint64(i)+1, hash)
		if block.ParentHash != parent || len(txs) != 1 {
			t.Fatal("BTC→ETH F H+6 history is not six actual empty successors")
		}
		parent = hash
	}
	c.waitHeads()
	q = c.etQuery()
	accepted = btcETHFAccepted(c, draft)
	page, publication = btcETHFSourceProjection(c, q, draft, accepted, source)
	spent, err = c.client.Spent(scope, indexapi.SpentRequest{Query: q, Chain: btcETHFOriginChain, IDs: []string{draft.previous.Record.ID.String()}})
	compactOK(t, err)
	if len(spent.Items) != 1 || !spent.Items[0].Spent || !spent.Items[0].StableSpent || !accepted.Stable {
		t.Fatal("BTC→ETH F source H and its exact Gas debit have not reached the six-block stable cut")
	}
	if publication.SUTXOID != draft.original.String() || page.TotalFee != draft.fee.String() {
		t.Fatal("BTC→ETH F source debit/fee changed after R+1 and H+6")
	}
	previous := txcore.FullNativePrevious{ID: draft.original, Birth: draft.terms.Context, HostTxID: publication.HostTxID,
		Carrier: bytes.Clone(publication.Envelope), Base: bytes.Clone(publication.Base), Slots: maps.Clone(c.network.Slots)}
	if previous.HostTxID != draft.host.String() || !bytes.Equal(previous.Carrier, draft.routed) || !bytes.Equal(previous.Base, draft.canonicalBase) {
		t.Fatal("BTC→ETH F F1 predecessor is not the same accepted and mature H/P publication")
	}
	c.etLocalTSpent(q, []envelope.OutPoint{previous.ID}, []bool{false})
	moveSeedN, err := rand.Int(rand.Reader, new(big.Int).Sub(fr.Modulus(), big.NewInt(1)))
	compactOK(t, err)
	moveSeedN.Add(moveSeedN, big.NewInt(1))
	var moveSeed [32]byte
	moveSeedN.FillBytes(moveSeed[:])
	moveSeedN.SetInt64(0)
	defer clear(moveSeed[:])
	move := c.prepareBTCETHFMove(q, proofs, source, previous, owner, moveReceiver, moveSeed)
	payerText, err := c.ethWallet.GetEthereumAddress()
	compactOK(t, err)
	payer := ethcommon.HexToAddress(payerText)
	host := c.postBTCETHFMove(q, proofs, move, payer)
	c.t.Logf("BTC→ETH F F1 submitted: source H=%s P=%s R=%s target H=%s XAP-fee=%s EVM-fee-wei=%s",
		draft.host, draft.original, registration.id, host.hash, move.fee, host.wei)
	reader, err := ethraw.NewReader(c.eth, c.ethID.ChainID, c.ethID.Genesis, 1)
	compactOK(t, err)
	raw, err := ethraw.OpenRawIndex(filepath.Join(t.TempDir(), "btc-eth-f-raw"), reader, btcETHFSpendChain)
	compactOK(t, err)
	t.Cleanup(func() { compactOK(t, raw.Close()) })
	observed := readBTCETHFMoveHost(c, raw, move, host)
	checked := verifyBTCETHFMoveHost(c, proofs, move, host, observed)
	q = c.etQuery()
	moveStatus := c.etAccepted(btcETHFSpendChain, host.hash)
	if moveStatus.Block == nil || moveStatus.Block.Height != host.block.Height || moveStatus.Block.Hash != host.block.Hash ||
		len(moveStatus.Actions) != 1 || moveStatus.Actions[0].TxID != checked.TxID.String() || !bytes.Equal(moveStatus.Actions[0].Envelope, move.data) ||
		!bytes.Equal(moveStatus.Actions[0].Base, checked.Base) {
		t.Fatal("BTC→ETH F actual F1 host did not admit the exact signed and verified Move")
	}
	movePage, err := c.client.CompactBlock(scope, indexapi.ScanRequest{Query: q, Chain: btcETHFSpendChain,
		Height: host.block.Height, BlockHash: host.block.Hash, Limit: indexapi.MaxItems})
	compactOK(t, err)
	if !movePage.Done || len(movePage.Actions) != 1 || movePage.Actions[0].TxID != checked.TxID.String() ||
		!bytes.Equal(movePage.Actions[0].Envelope, move.data) || movePage.TotalFee != move.fee.String() {
		t.Fatal("BTC→ETH F F1 block did not debit its exact XAP Move fee once")
	}
	origin, err := c.client.ActionOrigin(scope, indexapi.ActionOriginRequest{Query: q, TxID: checked.TxID.String()})
	compactOK(t, err)
	outputID := checked.Outputs[0]
	if !origin.View.Equal(*q.ExpectedView) || origin.Chain != btcETHFSpendChain || origin.HostTxID != host.hash ||
		origin.Block != *moveStatus.Block || origin.TxID != checked.TxID.String() || outputID.Index != 0 {
		t.Fatal("BTC→ETH F successor P:0 origin is not the exact accepted F1 host")
	}
	pub, err := c.client.NotePublication(scope, indexapi.PublicationRequest{Query: q, SUTXOID: outputID.String()})
	compactOK(t, err)
	if !pub.Current || pub.System || pub.TxID != checked.TxID.String() || pub.HostTxID != host.hash || pub.Output != outputID.Index ||
		pub.Block != *moveStatus.Block || !bytes.Equal(pub.Envelope, move.data) || !bytes.Equal(pub.Base, checked.Base) {
		t.Fatal("BTC→ETH F receiver publication differs from the original accepted F1 output")
	}
	c.etLocalTSpent(q, []envelope.OutPoint{previous.ID, outputID}, []bool{true, false})
	gasRefNumber, err := indexapi.DecimalUint(gasRef)
	compactOK(t, err)
	gasAsset := asset.Ref(gasRefNumber)
	compactOK(t, gasAsset.Validate())
	view := etD3GasView(c, q, btcETHFSpendChain, gasAsset, 2)
	open := btcETHFOpen(c, view, move.data, moveReceiver, owner, 0, draft.gas,
		new(big.Int).Sub(d3GasUnits(btcETHFExportGas, view.Policy.Gas.Precision), move.fee))
	clear(open.Seed[:])
	c.t.Logf("BTC→ETH F PASS: source H=%s P=%s fee=%s; metadata R=%s h=%s/h%d child=%s; H+6=%s; move H=%s P=%s fee=%s",
		draft.host, draft.original, draft.fee, registration.id, registration.block, btcETHFRegistrationHeight, child, parent,
		host.hash, checked.TxID, move.fee)
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	report := map[string]any{
		"scope":    "fixed-height BTC-to-ETH F; XBR1 test control creates stock SatoshiNet h32-h36; no ordinary mempool/P2P acceptance claim",
		"instance": c.instance, "btc_genesis": btcGenesis, "satoshinet_genesis": snGenesis.String(), "ethereum_genesis": ethGenesis.Hash,
		"source_H": draft.host.String(), "source_W": draft.witness.String(), "source_P": draft.original.String(),
		"source_block":       map[string]any{"height": source.at.Height, "hash": source.at.BlockHash, "tx_index": source.at.TxIndex, "carrier_index": source.at.CarrierIndex},
		"source_xap_fee_gas": draft.fee.String(), "source_bitcoin_miner_fee_sat": draft.feeSat,
		"source_input": draft.previous.Record.ID.String(), "source_input_spent_at_H": true, "source_input_stable_spent_at_H_plus_6": true,
		"registration_R": registration.id.String(), "registration_block": registration.block.String(), "registration_height": btcETHFRegistrationHeight,
		"registration_parent": registration.parent.String(), "registration_child": child.String(), "registration_R0_is_spendable": false,
		"btc_H_plus_6": parent, "source_output_P1_mature_unspent_before_move": true,
		"move_H": host.hash, "move_P": checked.TxID.String(), "move_block_hash": host.block.Hash, "move_height": host.block.Height,
		"move_tx_index": host.slot, "move_xap_fee_gas": move.fee.String(), "move_evm_fee_wei": host.wei.String(),
		"move_input_spent": previous.ID.String(), "move_output": outputID.String(), "receiver_opened_output": true,
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	compactOK(t, err)
	safetySave(t, filepath.Join(phys, btcETHFReport), encoded)
}

const btcETHFSNChain = uint32(envelope.SatoshiNet)<<8 | uint32(envelope.Regtest)
