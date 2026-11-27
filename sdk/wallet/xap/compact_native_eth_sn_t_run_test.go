//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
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

	"github.com/btcsuite/btcd/btcutil"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	ethcommon "github.com/ethereum/go-ethereum/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snbtcec "github.com/sat20-labs/satoshinet/btcec"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/config"
	ethraw "github.com/sat20-labs/xap-indexer/indexer/ethereum"
	"github.com/sat20-labs/xap-indexer/indexer/ethereum/rpcclient"
	indexstate "github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
)

const (
	ethSNLaunchEnv = "SATOSHINET_XAP_ETH_T_"
	ethSNStampName = "compact-native-eth-sn-t-session"
	ethSNStamp     = "XAP-SDK-ETH-SN-NATIVE-T-1\n"
	ethSNReport    = "compact-native-eth-sn-t-report.json"
	ethSNReadPath  = "/eth-ascend/source-result"
	ethSNReadMax   = 8 << 10
)

type ethSNObserve func(*compactLive, indexapi.Query, ethSNClaim, ethSNPhase) bool

func ethSNOwnedDir(t *testing.T, prepared bool) (string, string) {
	t.Helper()
	mode, set := os.LookupEnv(ethSNMode)
	if !set || mode == "0" {
		t.Skip("explicit named Ethereum to SatoshiNet native T fixture required")
	}
	if mode != "1" || os.Getenv("XAP_SDK_COMPACT") != "1" || os.Getenv("XAP_SDK_BTC_SN") != "1" || os.Getenv("XAP_SDK_G19_ETHEREUM") != "1" {
		t.Fatal("ETH→SN requires the exact named owned three-host runner")
	}
	for _, name := range []string{"XAP_SDK_ET", etLocalTEnv, etFullEnv, etSemiEnv, compactNativeMMode, "XAP_SDK_BTC_NATIVE_M2", compactNativeFMode,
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
	for _, part := range []string{ethSNLiveData, ethSNColdData, ethSNReport, "compact-networks.toml", "es"} {
		if _, err := os.Lstat(filepath.Join(phys, part)); !os.IsNotExist(err) {
			t.Fatal("ETH→SN requires unused source/cold fixture paths", part)
		}
	}
	return dir, phys
}

// Use no new relation and never activate the old E-T phase just for its
// two actual Gas MINTs. Only a separately selected offline stage calls this.
func TestCompactPrepareNativeETHSNT(t *testing.T) {
	dir, phys := ethSNOwnedDir(t, false)
	prepareCompactRegtest(t, func(m *config.CompactParameters, _ string) {
		b := m.Gas.Registration.Definition.MintAmount
		cap := m.Gas.Registration.Definition.Supply
		if !etD3ManifestOK(*m) || b == nil || b.Sign() <= 0 || cap == nil || cap.Cmp(b) != 0 {
			t.Fatal("ETH→SN must prepare only stock Compact and one explicitly known Gas batch definition")
		}
		m.Gas.Registration.Definition.Supply = new(big.Int).Mul(b, big.NewInt(2))
	})
	if current, err := filepath.EvalSymlinks(dir); err != nil || current != phys {
		t.Fatal("ETH→SN owned preparation directory changed")
	}
	safetySave(t, filepath.Join(phys, ethSNStampName), []byte(ethSNStamp))
}

func TestCompactNativeETHSNTRegtest(t *testing.T) {
	dir, phys := ethSNOwnedDir(t, true)
	params := filepath.Join(phys, "compact-params")
	checkCompactFOwned(t, params, os.ModeDir, 0700)
	checkCompactFOwned(t, filepath.Join(params, "compact.gob"), 0, 0600)
	m, err := config.ReadCompactManifest(params)
	compactOK(t, err)
	b := m.Gas.Registration.Definition.MintAmount
	cap := m.Gas.Registration.Definition.Supply
	if !etD3ManifestOK(m) || b == nil || b.Sign() <= 0 || cap == nil || cap.Cmp(new(big.Int).Mul(b, big.NewInt(2))) != 0 {
		t.Fatal("ETH→SN requires its existing baseline and exact two-batch Gas supply, not runtime preparation")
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
			safetySave(t, filepath.Join(phys, ethSNReport), raw)
		}
	})
	report := ethSNRunOwned(t, dir, phys, owner)
	raw, err = json.MarshalIndent(report, "", "  ")
	compactOK(t, err)
}

// Only these actual no-peer node roles receive the matching paired scope and
// their own anonymous connected FD. No original node env or PoS override.
func ethSNSpawn(t *testing.T, root, role, endpoint, l1, key, words string, binding []byte) *nativeMNode {
	t.Helper()
	dir := filepath.Join(root, "satoshinet", role)
	checkCompactFOwned(t, dir, os.ModeDir, 0700)
	listen := compactFLocal(t, endpoint, true)
	cmd := exec.Command(filepath.Join(root, "satoshinet-rpctest"), "--regtest", "--notls", "--nolisten", "--nodnsseed",
		"--maxpeers=0", "--txindex", "--generate", "--homedir="+filepath.Join(dir, "data"), "--datadir="+filepath.Join(dir, "data"),
		"--logdir="+filepath.Join(dir, "logs"), "--rpclisten="+listen, "--rpcuser=user", "--rpcpass=pass", "--miningpubkey="+key,
		"--indexerscheme=http", "--indexerhost="+l1, "--indexerproxy=btc/regtest")
	cmd.Dir = dir
	cmd.Env = append(compactFBaseEnv(), "SATOSHINET_RPCTEST_STP_MNEMONIC="+words, "SATOSHINET_RPCTEST_STP_PASSWORD=rpctest",
		"SATOSHINET_RPCTEST_XAP_ETH_NATIVE_T="+string(binding), "SATOSHINET_RPCTEST_XAP_ETH_NATIVE_T_FD=3")
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	compactOK(t, err)
	parent := os.NewFile(uintptr(fds[0]), "xap-eth-sn-t-owner")
	child := os.NewFile(uintptr(fds[1]), "xap-eth-sn-t-node")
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
	path := filepath.Join(dir, "native-eth-sn-t.log")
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

type ethSNStock struct {
	owner     *compactLive
	boot      *nativeMNode
	core      *nativeMNode
	bootstrap snbtcec.SerializedKey
}

func (x ethSNStock) control(n *nativeMNode, op byte, h int, parent, r, b snhash.Hash, body []byte) (snhash.Hash, []byte) {
	c := x.owner
	c.t.Helper()
	compactOK(c.t, c.ctx.Err())
	var zero snhash.Hash
	const signedPlain = 4096 + sncommon.MaxPOSApprovalSignatureSize + 2
	member := (h == 33 || h == 35) && r != zero && (op == 1 && n == x.boot && b == zero && len(body) != 0 && len(body) <= snchain.MaxBlockBaseSize ||
		op == 2 && n == x.core && b != zero && len(body) != 0 && len(body) <= snwire.MaxBlockPayload)
	plain := (h == 32 && r == zero || (h == 34 || h == 36) && r != zero) && (op == 3 && n == x.core && b == zero && len(body) == 0 ||
		op == 4 && n == x.boot && b != zero && len(body) > 2 && len(body) <= signedPlain)
	if os.Getenv(ethSNMode) != "1" || n == nil || n.conn == nil || x.boot == x.core || parent == zero || !(member || plain) {
		c.t.Fatal("invalid paired XER1 operation, actual role, or phase")
	}
	var req [105]byte
	copy(req[:4], "XER1")
	req[4] = op
	copy(req[5:37], parent[:])
	copy(req[37:69], r[:])
	copy(req[69:101], b[:])
	binary.BigEndian.PutUint32(req[101:], uint32(len(body)))
	deadline := time.Now().Add(65 * time.Second)
	if end, ok := c.ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	compactOK(c.t, n.conn.SetDeadline(deadline))
	sent, err := n.conn.Write(append(req[:], body...))
	compactOK(c.t, err)
	if sent != len(req)+len(body) {
		c.t.Fatal("incomplete paired control request")
	}
	var resp [77]byte
	width, magic := 73, "XEA1"
	if op == 3 {
		width, magic = len(resp), "XEP1"
	}
	_, err = io.ReadFull(n.conn, resp[:width])
	compactOK(c.t, err)
	got, named := snhash.Hash(resp[9:41]), snhash.Hash(resp[41:73])
	if string(resp[:4]) != magic || resp[4] != 0 || binary.BigEndian.Uint32(resp[5:9]) != uint32(h) || got == zero || named != r || b != zero && got != b {
		c.t.Fatalf("paired ETH→SN controller did not confirm exact op %d, height %d; see %s", op, h, n.logPath)
	}
	var proposal []byte
	if op == 3 {
		size := binary.BigEndian.Uint32(resp[73:77])
		if size <= 2 || size > signedPlain {
			c.t.Fatal("paired stock Core proposal has an invalid bound")
		}
		proposal = make([]byte, size)
		_, err = io.ReadFull(n.conn, proposal)
		compactOK(c.t, err)
	}
	compactOK(c.t, n.conn.SetDeadline(time.Time{}))
	return got, proposal
}

func (x ethSNStock) plain(h int, parent, r snhash.Hash) snhash.Hash {
	c := x.owner
	c.t.Helper()
	b, proposal := x.control(x.core, 3, h, parent, r, snhash.Hash{}, nil)
	x.control(x.boot, 4, h, parent, r, b, proposal)
	_, _, raw := nativeMSNBlock(c.t, x.boot, h, b.String())
	verified, err := chainreader.VerifySatoshiNetRegtestFinalPOSV2(raw, uint64(h), *snparams.RegressionNetParams.GenesisHash, b, parent, x.bootstrap)
	compactOK(c.t, err)
	if len(verified.Transactions) != 1 || !snchain.IsCoinBaseTx(verified.Transactions[0]) {
		c.t.Fatal("paired plain block is not the actual approved stock successor")
	}
	nativeMSubmitPlain(c.t, x.core, h, b, raw)
	return b
}

func (x ethSNStock) member(h int, parent, r snhash.Hash, member []byte, afterBoot func(snhash.Hash)) snhash.Hash {
	c := x.owner
	c.t.Helper()
	b, _ := x.control(x.boot, 1, h, parent, r, snhash.Hash{}, member)
	_, msg, raw := nativeMSNBlock(c.t, x.boot, h, b.String())
	if msg.Header.PrevBlock != parent || len(msg.Transactions) != 2 || msg.Transactions[1].TxHash() != r || msg.Transactions[1].WitnessHash() != r {
		c.t.Fatal("paired Bootstrap block does not have the literal witnessless R in its actual slot and ancestry")
	}
	var literal bytes.Buffer
	compactOK(c.t, msg.Transactions[1].Serialize(&literal))
	if !bytes.Equal(literal.Bytes(), member) {
		c.t.Fatal("paired Bootstrap changed the actual member bytes")
	}
	afterBoot(b) // Bind the unchanged source cut. This path never mines or advances any host.
	x.control(x.core, 2, h, parent, r, b, raw)
	_, _, owned := nativeMSNBlock(c.t, x.core, h, b.String())
	if !bytes.Equal(owned, raw) {
		c.t.Fatal("paired Core committed different exact approved block bytes")
	}
	return b
}

func ethSNFund(c *compactLive) {
	c.t.Helper()
	c.root = satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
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

func (x ethSNStock) seed(h32 snhash.Hash, btcGenesis string, src *ethraw.RawIndex) ethSNSeed {
	c := x.owner
	c.t.Helper()
	ethSNFund(c)
	forDeploy, forH, gasRef := c.etFixedGas()
	terms := asset.PublicDeployTerms{Ticker: "walletetlive", Precision: 2, Supply: big.NewInt(250), MintAmount: big.NewInt(125), MintChain: c.chain(2)}
	deploy := c.etDeployBusiness(forDeploy, terms)
	o := c.prepareBTCETHCombinedOriginal(forH, compactETFeeSat, big.NewInt(100))
	old, err := o.registration()
	compactOK(c.t, err)
	var reg bytes.Buffer
	compactOK(c.t, old.Serialize(&reg))
	c.etSendBTC(o.raw, o.hostID.String())
	b := c.mineBTC(o.hostID.String())
	h := c.tip(0)
	e, tx := nativeMBTCBlock(c, btcGenesis, h, b)
	if len(tx) != 2 || tx[1].TxHash() != o.hostID || tx[1].WitnessHash() != o.witness {
		c.t.Fatal("stock paired h33 requires the actual exact confirmed BTC original in slot one")
	}
	var literal bytes.Buffer
	compactOK(c.t, tx[1].Serialize(&literal))
	if !bytes.Equal(literal.Bytes(), o.raw) {
		c.t.Fatal("BTC original changed signed bytes before paired admission")
	}
	c.etPendingOriginal(o, h, b, h, nativeMBridge)
	h33 := x.member(33, h32, old.TxHash(), reg.Bytes(), func(snhash.Hash) {
		c.etPendingOriginal(o, h, b, h, nativeMRegister)
	})
	depth := c.etBTCDepth()
	if c.tip(0) != h+compactETBTCDepth || etD3Head(c, 0).Hash != depth[len(depth)-1] {
		c.t.Fatal("paired original BTC did not reach its exact actual H+6")
	}
	c.etPendingOriginal(o, h, b, h+compactETBTCDepth, nativeMRegister)
	h34 := x.plain(34, h33, old.TxHash())
	etD3Wait(c, etD3Head(c, 0), etD3Head(c, 2), 34, h34, func(q indexapi.Query) bool {
		r, err := c.etBTCMixedStatus(o)
		return err == nil && r.View != nil && r.View.Equal(*q.ExpectedView) && r.XAPState == "accepted"
	})
	return ethSNSeed{boot: x.boot, core: x.core, bootstrap: x.bootstrap, h32: h32, h33: h33, h34: h34,
		btc: e, old: o, deploy: deploy, gas: gasRef, src: src}
}

// This protected per-role archive only proves the admitted member and true
// stock ancestry. It cannot claim one live balance, source maturity or a fee.
func ethSNNodeArchives(c *compactLive, w ethSNClaim, child bool) {
	c.t.Helper()
	s := w.seed
	o := s.old
	old, err := o.registration()
	compactOK(c.t, err)
	e, at := ethSNHostProof(c, s.src, w.transfer)
	if at.TxIndex != w.transfer.slot || uint64(at.TxIndex) >= uint64(len(e.Receipts)) {
		c.t.Fatal("paired Ethereum receipt lost its actual slot")
	}
	sha := indexapi.Hex(sha256.Sum256(e.Receipts[at.TxIndex]))
	genesis := *snparams.RegressionNetParams.GenesisHash
	ethGenesis := strings.TrimPrefix(c.ethID.Genesis, "0x")
	b, height, confirm := w.b35.String(), int32(35), ""
	if child {
		b, height, confirm = w.b36.String(), 36, w.b36.String()
	}
	for _, n := range []*nativeMNode{s.boot, s.core} {
		rpc, err := rpcclient.New(n.endpoint)
		compactOK(c.t, err)
		raw, err := rpc.ReadNativeETHInboundTArchive(c.ctx, rpcclient.NativeFArchiveQuery{HostTxID: w.transfer.hash, SourceInstance: c.instance,
			SourceGenesis: ethGenesis, Universe: indexapi.Hex(o.universe)})
		compactOK(c.t, err)
		var reply snchain.DevETHNativeTRegistrationRead
		compactOK(c.t, json.Unmarshal(raw, &reply))
		canonical, err := json.Marshal(reply)
		compactOK(c.t, err)
		r := reply.Registration
		if !bytes.Equal(canonical, raw) || reply.Mode != snchain.DevETHNativeTRegistrationMode || reply.TipHeight != height || reply.TipHash != b ||
			reply.SourceInstance != c.instance || reply.SourceGenesis != ethGenesis || reply.BitcoinGenesis != s.btc.Genesis ||
			reply.SatoshiNetGenesis != genesis.String() || reply.Universe != indexapi.Hex(o.universe) || r == nil {
			c.t.Fatal("missing exact paired scoped ETH native archive")
		}
		a := r.Antecedent
		epoch, err := indexapi.ParseID(r.SourceReplayEpoch)
		compactOK(c.t, err)
		if uint32(r.OriginChain) != ethSNChain || r.OriginHostTxID != w.transfer.hash || r.OriginReceiptSHA256 != sha ||
			uint64(r.OriginHeight) != w.transfer.block.Height || r.OriginBlockHash != w.transfer.block.Hash || r.OriginParentHash != w.transfer.parent ||
			r.OriginTxIndex != w.transfer.slot || r.OriginCarrierIndex != 0 || r.XAPTxID != w.original.Hash.String() || r.XAPVout != 0 ||
			uint32(r.DestinationChain) != c.chain(1) || r.RegistrationTxID != w.r.String() || r.RegistrationWTxID != w.r.String() ||
			r.RegistrationVout != 0 || r.RegistrationHeight != 35 || r.RegistrationTxIndex != 1 || r.RegistrationBlockHash != w.b35.String() ||
			r.RegistrationParentHash != s.h34.String() || r.ConfirmationBlockHash != confirm || epoch == ([32]byte{}) ||
			uint64(r.SourceTipHeight) != w.transfer.block.Height || r.SourceTipHash != w.transfer.block.Hash ||
			a.BitcoinHostTxID != o.hostID.String() || a.BitcoinXAPTxID != o.imported.Hash.String() || a.BitcoinXAPVout != o.imported.Index ||
			a.RegistrationTxID != old.TxHash().String() || a.RegistrationHeight != 33 || a.RegistrationTxIndex != 1 ||
			a.RegistrationBlockHash != s.h33.String() || a.ConfirmationBlockHash != s.h34.String() {
			c.t.Fatal("actual paired archive moved origination, h33/h34 antecedent, h35/R, or its authentic child")
		}
		for i, previous := range r.SourceSpends {
			if previous.TxID != w.inputs[i].Hash.String() || previous.Vout != w.inputs[i].Index {
				c.t.Fatal("paired archive changed the signed ordered original ETH debits")
			}
		}
	}
}

type ethSNResultRequest struct {
	Version      uint32        `json:"version"`
	Instance     string        `json:"instance"`
	Universe     string        `json:"universe"`
	BTCGenesis   string        `json:"btc_genesis"`
	SNGenesis    string        `json:"sn_genesis"`
	ETHGenesis   string        `json:"eth_genesis"`
	Host         string        `json:"host_txid"`
	Registration string        `json:"registration_txid"`
	View         indexapi.View `json:"expected_view"`
}

// The three private paths must be positively enrolled before starting the
// stock nodes or claiming a typed effective ledger. No public-route fallback.
func ethSNOpen(c *compactLive, socket string, hosts [3]indexapi.Host) ethSNObserve {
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
			return errors.New("paired ETH→SN listener is no longer its actual owned socket")
		}
		return nil
	}
	compactOK(c.t, repin())
	dial := net.Dialer{Timeout: 5 * time.Second}
	client := &http.Client{Timeout: 25 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		DisableCompression: true, MaxResponseHeaderBytes: ethSNReadMax,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != "localhost:80" {
				return nil, indexapi.ErrRequest
			}
			if err := repin(); err != nil {
				return nil, err
			}
			conn, err := dial.DialContext(ctx, "unix", socket)
			if err == nil {
				if proof := repin(); proof != nil {
					_ = conn.Close()
					return nil, proof
				}
			}
			return conn, err
		}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	read := func(method, path string, payload []byte) (int, http.Header, []byte) {
		c.t.Helper()
		if len(payload) > indexapi.MaxRequestBytes {
			c.t.Fatal("paired ETH→SN request exceeds the private cap")
		}
		req, err := http.NewRequestWithContext(c.ctx, method, "http://localhost"+path, bytes.NewReader(payload))
		compactOK(c.t, err)
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		r, err := client.Do(req)
		compactOK(c.t, err)
		defer r.Body.Close()
		body, err := io.ReadAll(io.LimitReader(r.Body, ethSNReadMax+1))
		compactOK(c.t, err)
		compactOK(c.t, repin())
		if len(body) > ethSNReadMax || r.Header.Get("Cache-Control") != "no-store" || r.Header.Get("Content-Encoding") != "" {
			c.t.Fatal("paired ETH→SN must return a bounded uncached response on its own listener")
		}
		return r.StatusCode, r.Header, body
	}
	for _, path := range []string{"/btc-ascend/source", "/eth-ascend/source", ethSNReadPath} {
		status, headers, raw := read(http.MethodHead, path, nil)
		if status != http.StatusMethodNotAllowed || headers.Get("Allow") != http.MethodPost || len(raw) != 0 {
			c.t.Fatal("the actual ETH→SN source/result is not enrolled; no stock-node startup", path)
		}
	}
	return func(owner *compactLive, q indexapi.Query, w ethSNClaim, phase ethSNPhase) bool {
		c.t.Helper()
		if owner != c || q.ExpectedView == nil || q.Scope != indexapi.Live || q.ExpectedView.Scope != indexapi.Live ||
			q.ExpectedView.Instance != c.instance || len(q.ExpectedView.Chains) != 3 || q.ExpectedView.Validate() != nil ||
			w.seed.old.instance != c.instance || w.b35 == (snhash.Hash{}) || w.r == (snhash.Hash{}) {
			c.t.Fatal("ETH→SN result needs the actual held three-host Live view and exact H/R")
		}
		request, err := json.Marshal(ethSNResultRequest{Version: 1, Instance: c.instance, Universe: indexapi.Hex(w.seed.old.universe),
			BTCGenesis: hosts[0].Genesis, SNGenesis: hosts[1].Genesis, ETHGenesis: hosts[2].Genesis,
			Host: w.transfer.hash, Registration: w.r.String(), View: *q.ExpectedView})
		compactOK(c.t, err)
		status, headers, raw := read(http.MethodPost, ethSNReadPath, request)
		if status == http.StatusServiceUnavailable && len(raw) == 0 {
			return false // the owner remains bounded by the same exact host cut
		}
		if status != http.StatusOK || headers.Get("Content-Type") != "application/json" || headers.Get("X-Content-Type-Options") != "nosniff" {
			c.t.Fatal("paired ETH→SN typed result contract rejected the exact request", status)
		}
		var r indexstate.DevNativeETHInboundTResult
		compactOK(c.t, json.Unmarshal(raw, &r))
		canon, err := json.Marshal(r)
		compactOK(c.t, err)
		if !bytes.Equal(canon, raw) || r.Version != 1 || !r.View.Equal(*q.ExpectedView) {
			c.t.Fatal("paired result is noncanonical or does not own the exact requested Live cut")
		}
		if r.State == "pending" {
			if r.Source != nil || r.Registration != nil || r.SourceConfirmation != nil || r.Output != nil || r.Fee != "" || r.ExtraFee != "" {
				c.t.Fatal("unverified pending ETH source cannot carry an output, fee, or positive archive result")
			}
			return false
		}
		return ethSNCheckResult(c, q, w, phase, r)
	}
}

func ethSNCheckResult(c *compactLive, q indexapi.Query, w ethSNClaim, phase ethSNPhase, r indexstate.DevNativeETHInboundTResult) bool {
	c.t.Helper()
	h := w.transfer
	s, n := r.Source, r.Registration
	if s == nil || n == nil || s.Host != h.hash || s.Virtual.TxID != w.original.Hash.String() || s.Virtual.Vout != w.original.Index ||
		s.Height != h.block.Height || s.BlockHash != h.block.Hash || s.ParentHash != h.parent || s.Index != h.slot || s.Carrier != 0 ||
		n.TxID != w.r.String() || n.Vout != 0 || n.Height != 35 || n.BlockHash != w.b35.String() || n.ParentHash != w.seed.h34.String() || n.Index != 1 {
		c.t.Fatal("paired result changed the actual source H/P:0, original receipt slot, or later physical R:0")
	}
	e, at := ethSNHostProof(c, w.seed.src, h)
	if uint64(at.TxIndex) >= uint64(len(e.Receipts)) || s.ReceiptSHA != indexapi.Hex(sha256.Sum256(e.Receipts[at.TxIndex])) {
		c.t.Fatal("paired result did not bind the independently authenticated successful Ethereum receipt")
	}
	for i, in := range s.Inputs {
		if in.TxID != w.inputs[i].Hash.String() || in.Vout != w.inputs[i].Index {
			c.t.Fatal("paired result changed the two actual ordered paid MINT predecessors")
		}
	}
	sn, snOK := q.ExpectedView.Tip(c.chain(1))
	eth, ethOK := q.ExpectedView.Tip(ethSNChain)
	if !snOK || !ethOK {
		c.t.Fatal("paired result lacks either held chain frontier")
	}
	pending := r.SourceConfirmation == nil && r.Output == nil && r.Fee == "" && r.ExtraFee == ""
	switch phase {
	case ethSNRegistered:
		if r.State != "registered" || !pending || n.Child != "" || w.b36 != (snhash.Hash{}) ||
			sn != (indexapi.Frontier{Height: 35, Hash: w.b35.String()}) || eth != (indexapi.Frontier{Height: int64(h.block.Height), Hash: h.block.Hash}) {
			c.t.Fatal("paired h35 must authenticate the original and R without child, spendability, or fee")
		}
	case ethSNSourceImmature:
		if r.State != "awaiting_maturity" || !pending || w.b36 == (snhash.Hash{}) || n.Child != w.b36.String() ||
			sn != (indexapi.Frontier{Height: 36, Hash: n.Child}) || eth.Height != int64(h.block.Height)+127 || eth != etD3Head(c, 2) {
			c.t.Fatal("ETH→SN at genuine h36+127 must be positively authenticated but have no credit or fee")
		}
	case ethSNReady:
		depth, out := r.SourceConfirmation, r.Output
		if r.State != "ready" || depth == nil || out == nil || r.Fee != w.fee.String() || r.ExtraFee != "0" ||
			w.b36 == (snhash.Hash{}) || n.Child != w.b36.String() || sn != (indexapi.Frontier{Height: 36, Hash: n.Child}) ||
			eth != w.depth || eth != etD3Head(c, 2) || eth.Height != int64(h.block.Height)+128 || depth.Chain != ethSNChain ||
			depth.Height != uint64(eth.Height) || depth.Hash != eth.Hash {
			c.t.Fatal("ready ETH→SN requires the actual h36 child, exact proven +128 ancestor and only the original XAP fee")
		}
		id, err := sutxo.NewShortID(1, 35, 1, 0)
		compactOK(c.t, err)
		if out.Version != 3 || out.TxID != w.r.String() || out.Vout != 0 || out.ShortID != strconv.FormatUint(uint64(id), 10) ||
			out.Chain != c.chain(1) || out.BlockHash != w.b35.String() || out.Height != 35 || out.TxIndex != 1 || out.ValueSat != 0 ||
			!bytes.Equal(out.PayScript, w.lock) || len(w.basket) != len(out.Assets) {
			c.t.Fatal("effective ETH→SN is not exactly physical typed R:0 at its canonical stock slot")
		}
		g := etD3GasView(c, q, ethSNChain, w.seed.gas, 2).NativeDeployments["gas"]
		for i, got := range out.Assets {
			want := w.basket[i]
			deploy := w.seed.deploy
			if want.Name.Ticker == "gas" {
				deploy = g.HostTxID
			}
			a := c.etAccepted(c.chain(0), deploy)
			if a.View == nil || !a.View.Equal(*q.ExpectedView) || a.Block.Height != got.DeploymentHeight || a.Block.Hash != got.DeploymentBlock ||
				got.Deployment != deploy || got.Ticker != want.Name.Ticker || int(got.Precision) != want.Amount.Precision ||
				want.Amount.Value == nil || got.Amount != want.Amount.Value.String() {
				c.t.Fatal("effective ETH→SN changed the actual basket, BTC definition precision, or deployed asset identity")
			}
		}
	default:
		c.t.Fatal("unknown paired result phase")
	}
	return true
}

func ethSNRunOwned(t *testing.T, dir, phys string, owner etD3Owner) map[string]any {
	t.Helper()
	if os.Getenv(ethSNMode) != "1" || owner.baseline.v == nil || !etD3ManifestOK(owner.manifest) {
		t.Fatal("ETH→SN requires its exact named launch and real private effective read")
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
	ctx, cancel := context.WithTimeout(scope, 16*time.Minute)
	t.Cleanup(cancel)
	c := &compactLive{t: t, ctx: ctx, dir: dir, btc: owner.btc, sn: owner.boot, eth: owner.eth, ethID: owner.ethID,
		manifest: m, network: xapsdk.CompactNetwork{Policy: policy, Slots: m.Slots, Budget: m.Budget},
		proofs: map[string]compactProof{relation.Name: owner.baseline}}
	hosts, cfg := etD3HostConfig(c)
	safetySave(t, filepath.Join(phys, "compact-networks.toml"), []byte(cfg))
	private := filepath.Join(phys, "es")
	compactOK(t, os.Mkdir(private, 0700))
	checkCompactFOwned(t, private, os.ModeDir, 0700)
	startOwned := func(data, socket string) ethSNObserve {
		if _, err := os.Lstat(filepath.Join(phys, data)); !os.IsNotExist(err) {
			t.Fatal("ETH→SN sidecar path must be fresh for each independent stage")
		}
		if _, err := os.Lstat(socket); !os.IsNotExist(err) {
			t.Fatal("ETH→SN source listener path must be unused")
		}
		env := append(compactFBaseEnv(), "XAP_DEV_ASCEND_SOCKET="+socket, "XAP_NETWORK_BTC_RPC="+c.btc,
			"XAP_NETWORK_SN_RPC="+c.sn, "XAP_NETWORK_ETH_RPC="+c.eth)
		c.startETHSNSidecar(boundaryService{data: data, partial: true, btcPublic: true, ascendSocket: socket},
			&compactPrivateStart{bootstrap: owner.bootPub, env: env, status: compactFReadStatus, transport: compactFHTTP()})
		if c.client == nil || c.stop == nil || c.instance == "" {
			t.Fatal("ETH→SN did not start the actual paired source")
		}
		checkCompactFOwned(t, socket, os.ModeSocket, 0600)
		observe := ethSNOpen(c, socket, hosts)
		if observe == nil {
			t.Fatal("ETH→SN has no actual typed effect reader")
		}
		return observe
	}
	socket := filepath.Join(private, "s")
	observe := startOwned(ethSNLiveData, socket)
	s, err := c.client.Status(ctx)
	compactOK(t, err)
	etD3VerifyIssuer(c, s, hosts, relation)
	binding, err := json.Marshal(struct {
		Socket                string `json:"socket"`
		Instance              string `json:"instance"`
		BitcoinGenesis        string `json:"bitcoin_genesis"`
		Universe              string `json:"universe"`
		BootstrapPubKey       string `json:"bootstrap_pubkey"`
		EthereumSourceGenesis string `json:"ethereum_source_genesis"`
	}{socket, c.instance, hosts[0].Genesis, s.Identity.Universe, owner.bootPub, hosts[2].Genesis})
	compactOK(t, err)
	stock := ethSNStock{owner: c, bootstrap: bootPin}
	t.Cleanup(func() { nativeMDrain(t, stock.boot, stock.core) })
	stock.boot = ethSNSpawn(t, dir, "node", owner.boot, owner.l1, owner.bootPub, owner.bootWords, binding)
	stock.core = ethSNSpawn(t, dir, "core", owner.core, owner.l1, owner.corePub, owner.coreWords, binding)
	owner.bootWords, owner.coreWords = "", ""
	snGenesis := *snparams.RegressionNetParams.GenesisHash
	nativeMWaitNode(t, ctx, stock.boot, snGenesis.String(), true)
	nativeMWaitNode(t, ctx, stock.core, snGenesis.String(), false)
	warm, _ := nativeMWarm(c, stock.boot, stock.core, snGenesis, owner.point, nil)
	h32 := stock.plain(32, warm, snhash.Hash{})
	c.waitHeads()
	reader, err := ethraw.NewReader(c.eth, c.ethID.ChainID, c.ethID.Genesis, hosts[2].StartHeight)
	compactOK(t, err)
	raw, err := ethraw.OpenRawIndex(filepath.Join(t.TempDir(), "eth-sn-raw"), reader, ethSNChain)
	compactOK(t, err)
	t.Cleanup(func() { compactOK(t, raw.Close()) })
	seed := stock.seed(h32, hosts[0].Genesis, raw)
	register := func(c *compactLive, w ethSNClaim) snhash.Hash {
		btc, eth := etD3Head(c, 0), etD3Head(c, 2)
		w.b35 = stock.member(35, seed.h34, w.r, w.base, func(b snhash.Hash) {
			w.b35 = b
			etD3Wait(c, btc, eth, 35, b, func(q indexapi.Query) bool { return observe(c, q, w, ethSNRegistered) })
		})
		ethSNNodeArchives(c, w, false)
		for _, n := range []*nativeMNode{stock.boot, stock.core} {
			nativeTD3CheckR(c, n, w.r, true) // Physical and typed at h35, not yet an effective asset note.
		}
		return w.b35
	}
	child := func(c *compactLive, w ethSNClaim) snhash.Hash {
		w.b36 = stock.plain(36, w.b35, w.r)
		ethSNNodeArchives(c, w, true)
		return w.b36
	}
	report := map[string]any{"scope": "owned Bitcoin/SatoshiNet/Geth; actual paired h33/h34/h35/h36; independent empty effective replay",
		"instance": c.instance, "btc_antecedent_host": seed.old.hostID.String(), "btc_antecedent_block": seed.btc.Hash,
		"btc_public_deployment": seed.deploy, "satoshinet_h33": seed.h33.String(), "satoshinet_h34": seed.h34.String()}
	w := ethSNRun(c, seed, ethSNPair{register: register, child: child, observe: observe}, report)
	btc := etD3Head(c, 0)
	live, err := c.client.Status(ctx)
	compactOK(t, err)
	c.stop()
	// Both original native nodes stay at their actual agreed h36. Only an
	// independent empty sidecar is opened; no second host admission or send.
	replayObserve := startOwned(ethSNColdData, filepath.Join(private, "r"))
	q := etD3Wait(c, btc, w.depth, 36, w.b36, func(q indexapi.Query) bool {
		return replayObserve(c, q, w, ethSNReady) && ethSNOutcome(c, q, w, true, nil) &&
			nativeTD3Input(c, q, []string{seed.old.predecessor.String()}, []bool{true})
	})
	cold, err := c.client.Status(ctx)
	compactOK(t, err)
	etD3SameIssuer(c, cold, live.Identity)
	// Compare only the canonical heads here: Stable/Mature fields nested in
	// either View can advance after the bounded, exact effect read above.
	sameHeads := func(a, b indexapi.ChainView) bool { return a.Chain == b.Chain && a.Live == b.Live }
	if cold.LiveView.ReplayEpoch != q.ExpectedView.ReplayEpoch || cold.LiveView.ReplayEpoch == live.LiveView.ReplayEpoch ||
		!slices.EqualFunc(cold.LiveView.Chains, q.ExpectedView.Chains, sameHeads) ||
		!slices.EqualFunc(cold.LiveView.Chains, live.LiveView.Chains, sameHeads) {
		t.Fatal("ETH→SN cold rebuild did not rederive the same canonical Live heads in a new replay epoch")
	}
	ethSNNodeArchives(c, w, true)
	for _, n := range []*nativeMNode{stock.boot, stock.core} {
		nativeTD3CheckR(c, n, w.r, true)
	}
	report["cold_replay_epoch"] = cold.LiveView.ReplayEpoch
	return report
}
