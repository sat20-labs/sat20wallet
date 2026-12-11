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
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	indexerdb "github.com/sat20-labs/indexer/common"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snpsbt "github.com/sat20-labs/satoshinet/btcutil/psbt"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type compactProof struct {
	p *txcore.Prover
	v *txcore.Verifier
}
type compactPublication struct {
	Chain    uint32 `json:"chain"`
	HostTxID string `json:"host_txid"`
	Height   uint64 `json:"height"`
	Hash     string `json:"hash"`
	TxID     string `json:"txid"`
	Bytes    int    `json:"xap_bytes"`
	Fee      string `json:"gas_fee"`
}
type compactLive struct {
	firstSigned          xapsdk.SignedCarrier
	psxtReport           map[string]any
	t                    *testing.T
	ctx                  context.Context
	dir                  string
	manifest             config.CompactParameters
	network              xapsdk.CompactNetwork
	proofs               map[string]compactProof
	ethFull              *config.EthereumLocalFullProofs // only the paired local ETH F fixture
	nativeMBasket        *txcore.SemiVerifier
	nativeMToT           *txcore.SemiVerifier
	ethSemi              *etSemiCase // only the tagged paired local ETH M fixture
	client               *xapsdk.IndexClient
	instance, endpoint   string
	nativeT              bool // explicitly selected owned two-host test profile
	stop                 func()
	session              int
	root                 *satwallet.InternalWallet
	signer               *xapsdk.HostWallet
	ethWallet            walletcommon.EthereumWallet
	ethAddress           string
	keys                 map[uint32]*xapsdk.PersonalKeys
	btc, sn, eth         string
	ethID                ethereumIdentity
	funding              [2][]byte
	fundIndex            [2]uint32
	mining               string
	publications         []compactPublication
	gasCoins             map[byte]xapsdk.CompactCoin
	business             map[byte]xapsdk.CompactCoin
	secondary            map[byte]xapsdk.CompactCoin
	assets               map[asset.Ref]txcore.Asset
	gasRef               asset.Ref
	xapStore             *compactXAPStore
	xapLocker            *xapsdk.SUTXOLocker
	xapScope             xapsdk.LockerScope
	appManager           *satwallet.Manager
	appDB                indexerdb.KVDB
	appDBPath            string
	appWalletConfig      *walletcommon.Config
	appCleanupRegistered bool
	appXAPConfig         satwallet.XAPAssetConfig
	appCoin              xapsdk.CompactCoin
	appGasCoin           xapsdk.CompactCoin
	xapLocker4           *xapsdk.SUTXOLocker
	xap4ReservationID    string
	xap3ReservationID    string
}

func (c *compactLive) chain(slot byte) uint32 { return c.network.Slots[slot] }
func (c *compactLive) cap(sub uint32) txcore.Recipient {
	r, e := xapsdk.CompactRecipient(c.keys[sub])
	compactOK(c.t, e)
	// Real issuance/transfers use the public address boundary, not a test-only
	// recipient object. Universe and target spend chain remain external.
	address, e := c.keys[sub].Address(envelope.Regtest)
	compactOK(c.t, e)
	decoded, e := txcore.DecodeAddress(address, envelope.Regtest)
	compactOK(c.t, e)
	if decoded != r {
		c.t.Fatal("address boundary changed the actual HD recipient")
	}
	return decoded
}
func (c *compactLive) tip(slot byte) uint64 {
	var h uint64
	if slot == 2 {
		var q string
		regtestRPC(c.t, c.eth, "eth_blockNumber", []any{}, false, &q)
		h = ethQuantity(c.t, q)
	} else {
		u := c.btc
		if slot == 1 {
			u = c.sn
		}
		regtestRPC(c.t, u, "getblockcount", []any{}, false, &h)
	}
	return h
}
func (c *compactLive) waitHeads() {
	c.t.Helper()
	want := map[uint32]uint64{}
	hashes := map[uint32]string{}
	slots := []byte{0, 1, 2}
	if c.nativeT {
		slots = slots[:2]
	}
	for _, slot := range slots {
		height := c.tip(slot)
		want[c.chain(slot)] = height
		if slot == 2 {
			var b struct {
				Hash string `json:"hash"`
			}
			regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{fmt.Sprintf("0x%x", height), false}, false, &b)
			hashes[c.chain(slot)] = strings.TrimPrefix(b.Hash, "0x")
		} else {
			u := c.btc
			if slot == 1 {
				u = c.sn
			}
			var hash string
			regtestRPC(c.t, u, "getblockhash", []any{height}, false, &hash)
			hashes[c.chain(slot)] = hash
		}
	}
	deadline := time.Now().Add(90 * time.Second)
	var previous *indexapi.View
	var last indexapi.Status
	var lastErr error
	steady := 0
	for time.Now().Before(deadline) {
		status, e := c.client.Status(c.ctx)
		last, lastErr = status, e
		ready := e == nil && status.Ready
		if ready {
			for chain, height := range want {
				tip, ok := status.LiveView.Tip(chain)
				if !ok || tip.Height < int64(height) || (tip.Height == int64(height) && tip.Hash != hashes[chain]) {
					ready = false
					break
				}
			}
		}
		if ready {
			if previous != nil && previous.Equal(status.LiveView) {
				steady++
			} else {
				steady = 0
			}
			v := status.LiveView
			previous = &v
			if steady >= 3 {
				return
			}
		}
		select {
		case <-c.ctx.Done():
			c.t.Fatal(c.ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	c.t.Fatalf("CompactTx service did not catch up: want=%v last_ready=%t last_view=%+v status_error=%v; log=%s",
		want, last.Ready, last.LiveView.Chains, lastErr, serviceLog(filepath.Join(c.dir, fmt.Sprintf("compact-service-%d.log", c.session))))
}
func (c *compactLive) start() { c.startWith(boundaryService{}) }
func (c *compactLive) startWith(o boundaryService) {
	c.startWithProfile(o, "")
}

func (c *compactLive) nativeMBasketPins() []indexapi.Relation {
	c.t.Helper()
	if c.nativeMBasket == nil {
		return nil
	}
	var pins []indexapi.Relation
	for _, v := range []*txcore.SemiVerifier{c.nativeMBasket, c.nativeMToT} {
		fp, err := v.Fingerprint()
		compactOK(c.t, err)
		pins = append(pins, indexapi.Relation{Name: v.Relation(), Fingerprint: indexapi.Hex(fp)})
	}
	return pins
}

func (c *compactLive) startWithProfile(o boundaryService, nativeMBootstrap string, nativeMRelations ...indexapi.Relation) {
	c.startCompactSidecar(o, nativeMBootstrap, nativeMRelations, nil)
}

// The tagged fixtures supply their explicit, scope-specific launch authority.
// The ordinary and M entrypoints cannot select F or T by environment alone.
type compactPrivateStart struct {
	bootstrap  string
	env        []string
	status     func(context.Context, string) (indexapi.Status, error)
	transport  http.RoundTripper
	btcETHFull bool
}

type compactFStart = compactPrivateStart
type compactTStart compactPrivateStart

const (
	etSemiEnv       = "XAP_SDK_ET_LOCAL_M"
	etSemiLiveData  = "compact-et-semi-live"
	etSemiColdData  = "compact-et-semi-cold"
	etExactColdData = "compact-et-semi-exact-cold"
)

// Only the tagged named fixture may supply the loaded verified pins and
// scenario. Ordinary builds need no provisional M prover or key type.
type etSemiCase struct {
	pins []indexapi.Relation
	run  func(*compactLive, string, string, asset.Ref) func(*compactLive) map[string]any
}

var nativeMultiD3 = flag.Bool("xap.sn-multi-d3", false, "Run the owned three-tier native departure fixture")
var btcBasketExportCase = flag.Bool("xap.btc-basket-export", false, "Run the live three-chain BTC basket export")

func checkETSemiSelection(t *testing.T) bool {
	t.Helper()
	v, set := os.LookupEnv(etSemiEnv)
	if !set || v == "0" {
		return false
	}
	localT, hasT := os.LookupEnv(etLocalTEnv)
	full, hasF := os.LookupEnv(etFullEnv)
	if v != "1" || !compactETMode() && os.Getenv(ethSNMode) != "1" || os.Getenv("XAP_SDK_COMPACT") != "1" || os.Getenv("XAP_SDK_BTC_SN") != "1" ||
		hasT && localT != "0" || hasF && full != "0" && !*nativeMultiD3 && !*btcBasketExportCase || os.Getenv(compactNativeMMode) == "1" || compactM2Enabled() ||
		os.Getenv(compactNativeFMode) == "1" || os.Getenv(compactNativeTMode) == "1" || os.Getenv(compactNativeTETHD3Mode) == "1" ||
		os.Getenv("XAP_SDK_BTC_NATIVE_T_D3") != "" || os.Getenv("XAP_DEPLOYMENT") == "1" || os.Getenv("XAP_DEPLOYMENT_BOUNDARY") == "1" ||
		os.Getenv("XAP_GAS_MULTIBATCH") == "1" || os.Getenv("XAP_PSXT") == "1" {
		t.Fatal("local ETH M requires its exclusive named owned E-T fixture")
	}
	return true
}

func checkETSemiLive(t *testing.T) bool {
	t.Helper()
	if !checkETSemiSelection(t) {
		return false
	}
	if os.Getenv("XAP_SDK_ET_TOPOLOGY") != "1" && os.Getenv(ethSNMode) != "1" {
		t.Fatal("local ETH M requires the actual owned E-T live topology")
	}
	return true
}

const (
	compactNativeTETHD3Mode = "XAP_SDK_NATIVE_T_ETH_D3"
	etD3Data                = "compact-native-t-eth-d3-data"
	ethSNMode               = "XAP_SDK_ETH_SN_NATIVE_T"
	ethSNLiveData           = "compact-native-eth-sn-t-data"
	ethSNCoreData           = "compact-native-eth-sn-t-core"
	ethSNColdData           = "compact-native-eth-sn-t-cold"
	btcForkColdData         = ethSNColdData + "-fork"
	ethMixedColdData        = "compact-eth-mixed-reorg-cold"
	btcD3RejectColdData     = "compact-btc-d3-reject-cold"
	btcMixedColdData        = "compact-btc-mixed-cold"
	ethBTCFColdData         = "compact-native-eth-btc-f-cold"
)

func (c *compactLive) startCompactSidecar(o boundaryService, nativeMBootstrap string, pins []indexapi.Relation, f *compactFStart) {
	c.startScopedSidecar(o, nativeMBootstrap, pins, f, false, false, false, false)
}

func (c *compactLive) startCompactTSidecar(o boundaryService, t *compactTStart, d3 bool) {
	c.startScopedSidecar(o, "", nil, (*compactPrivateStart)(t), true, d3, false, false)
}

func (c *compactLive) startETD3Sidecar(o boundaryService, t *compactTStart) {
	c.startScopedSidecar(o, "", nil, (*compactPrivateStart)(t), true, false, true, false)
}

func (c *compactLive) startETHSNSidecar(o boundaryService, x *compactPrivateStart) {
	c.startScopedSidecar(o, "", nil, x, false, false, false, true)
}

func (c *compactLive) startBTCETHFullSidecar(o boundaryService, x *compactPrivateStart) {
	if x == nil {
		c.t.Fatal("BTC→ETH F requires its owned source profile")
	}
	x.btcETHFull = true
	c.startScopedSidecar(o, "", nil, x, false, false, false, false)
}

func (c *compactLive) startScopedSidecar(o boundaryService, nativeMBootstrap string, pins []indexapi.Relation, f *compactPrivateStart, transparent, d3, ethD3, ethSN bool) {
	c.t.Helper()
	nativeM := nativeMBootstrap != ""
	btcETHFull := f != nil && f.btcETHFull
	m2 := nativeM && compactM2Enabled()
	localET := checkETLocalTMode(c.t)
	localFull := c.ethFull != nil
	localSemi := c.ethSemi != nil
	if checkETFullMode(c.t) != localFull {
		c.t.Fatal("local ETH F requires the paired fixture's loaded proofs")
	}
	if checkETSemiLive(c.t) != localSemi {
		c.t.Fatal("local ETH M requires its paired named fixture and actual loaded proof handles")
	}
	if checkBTCETHFullSelect(c.t) != btcETHFull {
		c.t.Fatal("BTC→ETH F requires its paired named fixture and exact two loaded proof handles")
	}
	if localSemi && !ethSN {
		live := o.data == etSemiLiveData && o.ascendSocket != ""
		cold := (o.data == etSemiColdData || o.data == etExactColdData) && o.ascendSocket == ""
		if localET || localFull || !o.btcPublic || o.partial || o.btc != "" || nativeM || f != nil || transparent || d3 || ethD3 || len(pins) != 0 ||
			(!live && !cold) ||
			c.ethSemi.run == nil || len(c.ethSemi.pins) != txcore.EthereumSemiLocalProofCount ||
			c.ethSemi.pins[0].Name >= c.ethSemi.pins[1].Name || c.ethSemi.pins[1].Name >= c.ethSemi.pins[2].Name {
			c.t.Fatal("local ETH M requires its fixed pinned relations and a named sidecar")
		}
		if _, err := os.Lstat(filepath.Join(c.dir, o.data)); !os.IsNotExist(err) {
			c.t.Fatal("local ETH M must start each sidecar with a fresh owned workspace")
		}
		pins = c.ethSemi.pins
	}
	if localFull && !ethSN {
		if localET || !o.btcPublic || o.partial || o.btc != "" || nativeM || f != nil || transparent || d3 || len(pins) != 0 ||
			(o.data != etFullLiveData || o.ascendSocket == "") && (o.data != etFullColdData || o.ascendSocket != "") {
			c.t.Fatal("local ETH F requires its named live or fresh replay sidecar")
		}
		if _, err := os.Lstat(filepath.Join(c.dir, o.data)); !os.IsNotExist(err) {
			c.t.Fatal("local ETH F must start with a fresh owned workspace")
		}
		want := etFullProofPins(c.t, c.ethFull)
		pins = want[:]
	}
	if localET && (!o.btcPublic || o.partial || nativeM || f != nil || transparent ||
		o.data != "compact-et-live" && o.data != "compact-et-cold") {
		c.t.Fatal("local ETH T requires the named owned E-T sidecars only")
	}
	if nativeM && (os.Getenv(compactNativeMMode) != "1" || !o.partial || !o.btcPublic || o.ascendSocket == "" ||
		!m2 && len(pins) != 1 || m2 && len(pins) != 2) {
		c.t.Fatal("native M indexer requires its separate listener-first test profile")
	}
	tMode := os.Getenv(compactNativeTMode) == "1"
	if ethD3 != (os.Getenv(compactNativeTETHD3Mode) == "1") {
		c.t.Fatal("the ETH D3 mode requires its named sidecar, with no fallback to another fixture")
	}
	paired, set := os.LookupEnv(ethSNMode)
	if set && paired != "0" && paired != "1" || ethSN != (paired == "1") {
		c.t.Fatal("ETH→SN requires its exact named sidecar with no ordinary fallback")
	}
	transparentReplay := !localFull && !localSemi &&
		(o.data == ethMixedColdData || o.data == btcD3RejectColdData || o.data == btcMixedColdData)
	forkReplay := o.data == btcForkColdData
	if ethSN && (transparent || d3 || ethD3 || tMode || nativeM || localET || c.nativeT || btcETHFull || f == nil ||
		!o.partial || !o.btcPublic || o.btc != "" || o.ascendSocket == "" || len(pins) != 0 ||
		(o.data != ethSNLiveData && o.data != ethSNCoreData && o.data != ethSNColdData &&
			!forkReplay && !transparentReplay && !(localFull && o.data == ethBTCFColdData)) ||
		c.eth == "" || len(c.network.Slots) != 3 ||
		c.chain(0) != 2 || c.chain(1) != 258 || c.chain(2) != 514 || f.bootstrap == "" || len(f.env) == 0 || f.status == nil || f.transport == nil) {
		c.t.Fatal("ETH→SN requires the paired three-host profile and a named node-owned or cold sidecar")
	}
	if ethSN && localFull {
		want := etFullProofPins(c.t, c.ethFull)
		pins = append(want[:], c.nativeMBasketPins()...)
	}
	if ethSN && localSemi {
		pins = append(pins, c.ethSemi.pins...)
	}
	if ethD3 && (!transparent || d3 || tMode || o.data != etD3Data ||
		c.eth == "" || len(c.network.Slots) != 3 || c.chain(0) != 2 || c.chain(1) != 258 || c.chain(2) != 514) {
		c.t.Fatal("ETH D3 indexer requires its separately named, explicit three-host native T fixture")
	}
	if transparent && (!c.nativeT || f == nil || nativeM || !ethD3 && !tMode || !o.partial || !o.btcPublic ||
		o.ascendSocket == "" || len(pins) != 0 || f.bootstrap == "" || len(f.env) == 0 || f.status == nil || f.transport == nil) {
		c.t.Fatal("native T indexer requires its separate listener-first test profile")
	}
	if d3 && !transparent {
		c.t.Fatal("native T D3 requires the explicit native T public fixture")
	}
	if btcETHFull && (transparent || ethSN || nativeM || os.Getenv(btcETHFullMode) != "1" || !o.partial || !o.btcPublic ||
		o.ascendSocket == "" || len(pins) != 2 || f.bootstrap == "" || len(f.env) == 0 || f.status == nil || f.transport == nil ||
		o.data != btcETHFullLive || c.eth == "" || len(c.network.Slots) != 3 || c.chain(0) != 2 || c.chain(1) != 258 || c.chain(2) != 514) {
		c.t.Fatal("BTC→ETH F indexer requires its exact named three-host source and loaded proof pins")
	}
	if !transparent && !ethSN && !btcETHFull && f != nil && (nativeM || os.Getenv(compactNativeFMode) != "1" || !o.partial || !o.btcPublic || o.ascendSocket == "" ||
		len(pins) != 2 || f.bootstrap == "" || len(f.env) == 0 || f.status == nil || f.transport == nil) {
		c.t.Fatal("native F indexer requires its separate listener-first test profile")
	}
	if o.data == "" {
		o.data = "compact-service-data"
	}
	if o.batch == "" {
		o.batch = "256"
	}
	if o.listen == "" {
		o.listen = "127.0.0.1:0"
	}
	c.session++
	logPath := filepath.Join(c.dir, fmt.Sprintf("compact-service-%d.log", c.session))
	log, e := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	compactOK(c.t, e)
	universe := c.network.Policy.Instance().Universe
	args := []string{"-trusted-regtest", "-config", filepath.Join(c.dir, "compact-networks.toml"), "-data", filepath.Join(c.dir, o.data), "-universe", indexapi.Hex(universe), "-compact-params", filepath.Join(c.dir, "compact-params"), "-listen", o.listen, "-poll", "100ms", "-batch", o.batch}
	if o.btcPublic {
		args = append(args, "-btc-public-regtest")
	}
	if compactETMode() && os.Getenv("XAP_SDK_ET_TOPOLOGY") == "1" && o.btcPublic {
		bootstrap := os.Getenv("XAP_SDK_ET_BOOTSTRAP_PUBKEY")
		if len(bootstrap) != 66 {
			c.t.Fatal("E-T fixture requires its independently pinned Bootstrap key")
		}
		args = append(args, "--sn-et-regtest-bootstrap-pubkey="+bootstrap)
	}
	if localET {
		args = append(args, "-eth-local-transparent-regtest")
	}
	if localFull {
		args = append(args, "--eth-local-full-regtest")
	}
	if localSemi {
		args = append(args, "--eth-local-semi-regtest")
	}
	if nativeM {
		args = append(args, "-btc-native-m-regtest", "-sn-native-m-bootstrap-pubkey="+nativeMBootstrap)
	}
	if transparent {
		args = append(args, "-btc-native-t-regtest", "-sn-native-t-bootstrap-pubkey="+f.bootstrap)
		if d3 {
			args = append(args, "--btc-native-t-d3-regtest")
		}
		if ethD3 {
			args = append(args, "--native-t-eth-d3-regtest")
		}
	} else if ethSN {
		args = append(args, "--native-eth-t-regtest", "--sn-native-eth-t-bootstrap-pubkey="+f.bootstrap)
	} else if btcETHFull {
		args = append(args, "--btc-eth-full-combined-regtest", "--sn-btc-eth-full-bootstrap-pubkey="+f.bootstrap)
	} else if f != nil {
		args = append(args, "-btc-native-f-regtest", "-btc-native-f-slotted-regtest", "-sn-native-f-bootstrap-pubkey="+f.bootstrap)
	}
	cmd := exec.Command(filepath.Join(c.dir, "xap-indexer"), args...)
	if f != nil {
		cmd.Env = f.env
	} else if o.btc != "" || o.btcPublic {
		cmd.Env = []string{}
		for _, entry := range os.Environ() {
			if o.btc != "" && strings.HasPrefix(entry, "XAP_NETWORK_BTC_RPC=") || o.btcPublic && strings.HasPrefix(entry, "XAP_DEV_ASCEND_SOCKET=") {
				continue
			}
			if nativeM && strings.HasPrefix(entry, "XAP_NATIVE_M_") {
				continue // Do not pass either node's fixture credentials to the sidecar.
			}
			if nativeM && strings.HasPrefix(entry, "XAP_DEV_NATIVE_M_TO_T_PROOF=") {
				continue // This is selected only by the explicit M2 fixture.
			}
			if (localFull || localSemi) && (strings.HasPrefix(entry, "XAP_DEV_") || strings.HasPrefix(entry, "XAP_NATIVE_") ||
				strings.HasPrefix(entry, "SATOSHINET_") || strings.HasPrefix(entry, "XAP_NETWORK_")) {
				continue // Named local ETH cases do not inherit a native scope or unrelated endpoint.
			}
			cmd.Env = append(cmd.Env, entry)
		}
		if localFull || localSemi {
			cmd.Env = append(cmd.Env, "XAP_NETWORK_BTC_RPC="+c.btc, "XAP_NETWORK_SN_RPC="+c.sn, "XAP_NETWORK_ETH_RPC="+c.eth)
		}
		if o.btc != "" {
			cmd.Env = append(cmd.Env, "XAP_NETWORK_BTC_RPC="+o.btc)
		}
		if o.ascendSocket != "" {
			cmd.Env = append(cmd.Env, "XAP_DEV_ASCEND_SOCKET="+o.ascendSocket)
		}
		if m2 {
			cmd.Env = append(cmd.Env, "XAP_DEV_NATIVE_M_TO_T_PROOF=1")
		}
	}
	cmd.Stdout, cmd.Stderr = log, log
	if e := cmd.Start(); e != nil {
		_ = log.Close()
		c.t.Fatal(e)
	}
	done := make(chan struct{})
	var result error
	go func() { result = cmd.Wait(); close(done) }()
	var once sync.Once
	c.stop = func() {
		once.Do(func() {
			select {
			case <-done:
			default:
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				c.t.Error("owned compact service needed forced stop")
			}
			_ = log.Close()
			if result != nil {
				c.t.Error("compact service exit", result, serviceLog(logPath))
			}
		})
	}
	c.t.Cleanup(c.stop)
	deadline := time.Now().Add(120 * time.Second)
	endpoint := ""
	for endpoint == "" && time.Now().Before(deadline) {
		select {
		case <-done:
			c.t.Fatal("compact service startup", result, serviceLog(logPath))
		default:
		}
		for _, line := range strings.Split(serviceLog(logPath), "\n") {
			if strings.HasPrefix(line, "XAP_REGTEST_SERVICE_LISTEN=") {
				endpoint = "http://" + strings.TrimPrefix(line, "XAP_REGTEST_SERVICE_LISTEN=")
			}
		}
		if endpoint == "" {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if endpoint == "" {
		c.t.Fatal("compact service startup deadline", serviceLog(logPath))
	}
	// Test enrollment validates all offline relation fingerprints and host identity
	// before pinning this endpoint. Restart must retain the identical instance ID.
	var status indexapi.Status
	var transport http.RoundTripper
	if f != nil {
		status, e = f.status(c.ctx, endpoint)
		transport = f.transport
	} else if localFull || localSemi {
		status, e = readETFullStatus(c.ctx, endpoint)
		transport = etHTTPClient.Transport
	} else {
		response, err := http.Get(endpoint + "/v1/xap/status")
		compactOK(c.t, err)
		e = json.NewDecoder(io.LimitReader(response.Body, indexapi.MaxBytes)).Decode(&status)
		response.Body.Close()
	}
	compactOK(c.t, e)
	compactOK(c.t, status.Validate())
	if status.Identity.Universe != indexapi.Hex(universe) {
		c.t.Fatal("service universe mismatch")
	}
	// The private BTC fixture pins its two mint and two spend relations.
	if compactETPrivateBTCMints() {
		legacy := len(c.manifest.SemiProfiles) == 1 &&
			c.manifest.SemiProfiles[0].Layout.Relation() == etBTCSemiSpendLayout().Relation() &&
			c.manifest.BTCFullMintSpendPin != ([32]byte{})
		basket := *btcBasketCase && len(c.manifest.BasketProfiles) == len(btcBasketLayouts())
		if len(c.manifest.MintProfiles) != 2 || !legacy && !basket {
			c.t.Fatal("private BTC fixture is missing its exact offline mint and spend profiles")
		}
		semiSet, err := config.LoadSemiProfiles(filepath.Join(c.dir, "compact-params"), c.manifest.SemiProfiles, c.manifest.Budget)
		compactOK(c.t, err)
		for _, pin := range semiSet.Pins() {
			pins = append(pins, indexapi.Relation{Name: pin.Relation, Fingerprint: indexapi.Hex(pin.Fingerprint)})
		}
		seen := make(map[txcore.DisclosureTier]bool)
		for _, profile := range c.manifest.MintProfiles {
			if seen[profile.Tier] || profile.GasInputs != 1 || !profile.HasChange {
				c.t.Fatal("unexpected private BTC mint proof profile")
			}
			seen[profile.Tier] = true
			semi, full, err := config.LoadMintProfile(filepath.Join(c.dir, "compact-params"), profile, c.manifest.Budget)
			compactOK(c.t, err)
			var fp [32]byte
			switch profile.Tier {
			case txcore.TierAssetHidden:
				fp, err = semi.Fingerprint()
			case txcore.TierFullyHidden:
				fp, err = full.Fingerprint()
			default:
				c.t.Fatal("unexpected private BTC mint mode")
			}
			compactOK(c.t, err)
			pins = append(pins, indexapi.Relation{Name: profile.Relation, Fingerprint: indexapi.Hex(fp)})
		}
		if legacy {
			proof, err := config.LoadBTCFullMintSpend(filepath.Join(c.dir, "compact-params"), c.manifest.BTCFullMintSpendPin, c.manifest.Budget)
			compactOK(c.t, err)
			fp, err := proof.Fingerprint()
			compactOK(c.t, err)
			pins = append(pins, indexapi.Relation{Name: txcore.BTCFullMintSpendRelation, Fingerprint: indexapi.Hex(fp)})
		}
	} else if len(c.manifest.MintProfiles) != 0 || c.manifest.BTCFullMintSpendPin != ([32]byte{}) {
		c.t.Fatal("private BTC issuance parameters outside its selected case")
	}
	pins = append(pins, c.btcBasketPins()...)
	wantRelations := len(c.proofs) + len(pins)
	for _, pin := range pins {
		found := false
		for _, r := range status.Identity.Relations {
			found = found || r == pin
		}
		if !found {
			if f != nil {
				c.t.Fatal("native F offline/service verifier mismatch")
			}
			if localFull {
				c.t.Fatal("local ETH F offline/service verifier mismatch")
			}
			if localSemi {
				c.t.Fatal("local ETH M offline/service verifier mismatch")
			}
			c.t.Fatal("native M offline/service verifier mismatch")
		}
	}
	if len(status.Identity.Relations) != wantRelations {
		c.t.Fatal("wrong configured parameter set")
	}
	for _, profile := range c.manifest.Profiles {
		v := c.proofs[profile.Shape.Relation()].v
		fp, e := v.Fingerprint()
		compactOK(c.t, e)
		found := false
		for _, r := range status.Identity.Relations {
			if r.Name == profile.Shape.Relation() && r.Fingerprint == indexapi.Hex(fp) {
				found = true
			}
		}
		if !found {
			c.t.Fatal("offline/service verifier mismatch")
		}
	}
	if c.instance != "" && c.instance != status.Identity.Instance {
		c.t.Fatal("restart changed instance")
	}
	c.instance = status.Identity.Instance
	c.endpoint = endpoint
	c.client, e = xapsdk.NewIndexClient(endpoint, c.instance, transport)
	compactOK(c.t, e)
	if !o.partial {
		c.waitHeads()
	}
}

func (c *compactLive) btcBasketPins() []indexapi.Relation {
	c.t.Helper()
	var pins []indexapi.Relation
	for _, profile := range c.manifest.BasketProfiles {
		proof, err := config.LoadBasketProfile(filepath.Join(c.dir, "compact-params"), profile, c.manifest.Budget)
		compactOK(c.t, err)
		fp, err := proof.Fingerprint()
		compactOK(c.t, err)
		pins = append(pins, indexapi.Relation{Name: proof.Relation(), Fingerprint: indexapi.Hex(fp)})
	}
	return pins
}
func (c *compactLive) tickSN() {
	c.t.Helper()
	raw, _ := c.submitSNFundingTick()
	var blocks []string
	regtestRPC(c.t, c.sn, "generate", []any{1}, false, &blocks)
	if len(blocks) != 1 {
		c.t.Fatal("no actual SN tick block")
	}
	c.funding[1] = raw
	c.fundIndex[1] = 0
}
func (c *compactLive) submitSNFundingTick() ([]byte, string) {
	return c.submitSNFundingChild(c.funding[1], c.fundIndex[1])
}

func (c *compactLive) submitSNFundingChild(rawParent []byte, index uint32) ([]byte, string) {
	c.t.Helper()
	var prev snwire.MsgTx
	compactOK(c.t, prev.Deserialize(bytes.NewReader(rawParent)))
	out := prev.TxOut[index]
	tx := snwire.NewMsgTx(snwire.TxVersion)
	point := snwire.OutPoint{Hash: prev.TxHash(), Index: index}
	tx.AddTxIn(snwire.NewTxIn(&point, nil, nil))
	tx.AddTxOut(snwire.NewTxOut(out.Value-1000, nil, bytes.Clone(out.PkScript)))
	packet, e := snpsbt.NewFromUnsignedTx(tx)
	compactOK(c.t, e)
	packet.Inputs[0].WitnessUtxo = out
	packet.Inputs[0].NonWitnessUtxo = &prev
	signed, e := c.signer.SignSatoshiNetPSBT(packet)
	compactOK(c.t, e)
	compactOK(c.t, snpsbt.MaybeFinalizeAll(signed))
	final, e := snpsbt.Extract(signed)
	compactOK(c.t, e)
	var raw bytes.Buffer
	compactOK(c.t, final.Serialize(&raw))
	var id string
	regtestRPC(c.t, c.sn, "sendrawtransaction", []any{hex.EncodeToString(raw.Bytes()), false}, false, &id)
	if id != final.TxHash().String() {
		c.t.Fatal("SatoshiNet returned a different native funding tick")
	}
	return raw.Bytes(), id
}
func (c *compactLive) tickETH() ethereumReceipt {
	c.t.Helper()
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{c.ethAddress, "pending"}, false, &nonce)
	to := ethcommon.HexToAddress(c.ethAddress)
	id := big.NewInt(1337)
	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: id, Nonce: ethQuantity(c.t, nonce), Gas: 21000, GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &to, Value: new(big.Int)})
	raw, e := tx.MarshalBinary()
	compactOK(c.t, e)
	raw, e = c.ethWallet.SignEthereumTransaction(walletcommon.EthereumSignRequest{UnsignedTransaction: raw, ChainID: id, From: c.ethAddress, MaxFeeWei: big.NewInt(420000000000000)})
	compactOK(c.t, e)
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	var hash string
	regtestRPC(c.t, c.eth, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(raw)}, false, &hash)
	if !strings.EqualFold(hash, signed.Hash().Hex()) {
		c.t.Fatalf("ETH tick returned a different transaction: got %s want %s", hash, signed.Hash())
	}
	return c.ethReceipt(hash)
}
func (c *compactLive) ethReceipt(hash string) ethereumReceipt {
	c.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var r *ethereumReceipt
		regtestRPC(c.t, c.eth, "eth_getTransactionReceipt", []any{hash}, false, &r)
		if r != nil {
			if r.Status != "0x1" {
				c.t.Fatal("host ETH transaction reverted", r)
			}
			if !strings.EqualFold(r.TransactionHash, hash) || r.BlockHash == "" || r.BlockNumber == "" {
				c.t.Fatalf("ETH receipt does not identify the submitted transaction: %s %+v", hash, r)
			}
			// A receipt can become visible before the node publishes its head.
			// Wait for the actual canonical containing block, not just a receipt.
			var head, containing *struct{ Hash, Number string }
			regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{"latest", false}, false, &head)
			regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{r.BlockNumber, false}, false, &containing)
			if head != nil && containing != nil && containing.Hash == r.BlockHash &&
				containing.Number == r.BlockNumber && ethQuantity(c.t, head.Number) >= ethQuantity(c.t, r.BlockNumber) {
				return *r
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	c.t.Fatalf("canonical Ethereum receipt unavailable for %s", hash)
	return ethereumReceipt{}
}
func (c *compactLive) advance(slot byte, target uint64) {
	c.t.Helper()
	height := c.tip(slot)
	if slot == 0 && height < target {
		for height < target {
			c.mineBTC()
			height = c.tip(0)
		}
	} else {
		for height < target {
			if slot == 1 {
				c.tickSN()
			} else {
				c.tickETH()
			}
			height = c.tip(slot)
		}
	}
	c.waitHeads()
}
func (c *compactLive) prepare(r xapsdk.CompactRequest) *xapsdk.PreparedAction {
	c.t.Helper()
	op := envelope.Transfer
	if r.Deployment != nil {
		op = envelope.Deploy
	}
	if r.Mint != nil {
		op = envelope.Mint
	}
	s := shape(op, 0, nil, nil)
	for _, in := range r.Inputs {
		s.Inputs = append(s.Inputs, len(in.Coin.SUTXO.Assets))
	}
	for _, out := range r.Outputs {
		s.Outputs = append(s.Outputs, len(out.Assets))
	}
	proof := c.proofs[s.Relation()]
	if proof.p == nil {
		c.t.Fatal("missing offline test profile", s)
	}
	if r.ExtraFee == nil {
		r.ExtraFee = new(big.Int)
	}
	if r.Sender == ([32]byte{}) {
		r.Sender = c.keys[3].SenderRecovery
	}
	c.waitHeads()
	for attempt := 0; attempt < 3; attempt++ {
		p, e := c.client.PrepareCompact(c.ctx, r, c.network, proof.p, proof.v)
		if e == nil {
			return p
		}
		if !errors.Is(e, indexapi.ErrChanged) {
			c.t.Fatal("prepare CompactTx", op, r.Chain, e)
		}
		c.t.Log("read-only proof view changed; explicitly rebuild before signing")
		c.waitHeads()
	}
	c.t.Fatal("unstable compact construction view")
	return nil
}
func (c *compactLive) post(slot byte, p *xapsdk.PreparedAction) (indexapi.CompactBlock, []xapsdk.CompactCoin) {
	c.t.Helper()
	var txid string
	switch slot {
	case 0:
		signed, e := c.client.SignBitcoinCarrier(c.ctx, p, c.signer, &btcparams.RegressionNetParams, []xapsdk.BitcoinFeeInput{{PreviousTransaction: c.funding[0], OutputIndex: c.fundIndex[0]}}, xapsdk.BitcoinFeeBudget{FeeSat: 5000, MaxFeeSat: 6000, MinChangeSat: 330})
		compactOK(c.t, e)
		result, e := c.broadcastChecked(p, signed)
		compactOK(c.t, e)
		if result.Result != "submitted" {
			c.t.Fatal(result)
		}
		txid = result.HostTxID
		c.funding[0] = signed.Bytes()
		c.fundIndex[0] = 1
		c.mineBTC(txid)
	case 1:
		signed, e := c.client.SignSatoshiNetCarrier(c.ctx, p, c.signer, &snparams.RegressionNetParams, []xapsdk.SatoshiNetFeeInput{{PreviousTransaction: c.funding[1], OutputIndex: c.fundIndex[1]}}, xapsdk.SatoshiNetFeeBudget{FeeSat: 1000, MaxFeeSat: 2000, MinChangeSat: 330})
		compactOK(c.t, e)
		result, e := c.broadcastChecked(p, signed)
		compactOK(c.t, e)
		if result.Result != "submitted" {
			c.t.Fatal(result)
		}
		txid = result.HostTxID
		c.funding[1] = signed.Bytes()
		c.fundIndex[1] = 1
		var hashes []string
		regtestRPC(c.t, c.sn, "generate", []any{1}, false, &hashes)
		if len(hashes) != 1 {
			c.t.Fatal("SN carrier not mined")
		}
	case 2:
		var nonce string
		regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{c.ethAddress, "pending"}, false, &nonce)
		signed, e := c.client.SignEthereumCarrier(c.ctx, p, c.signer, xapsdk.EthereumNetwork{ChainID: big.NewInt(1337), Genesis: strings.TrimPrefix(c.ethID.Genesis, "0x")}, xapsdk.EthereumFeeBudget{Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: big.NewInt(5000000000000000)})
		compactOK(c.t, e)
		result, e := c.broadcastChecked(p, signed)
		compactOK(c.t, e)
		if result.Result != "submitted" {
			c.t.Fatal(result)
		}
		txid = result.HostTxID
		c.ethReceipt("0x" + txid)
	}
	c.waitHeads()
	var receipt indexapi.TransactionResponse
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var e error
		receipt, e = c.client.TransactionStatus(c.ctx, c.chain(slot), txid)
		if e == nil && receipt.XAPState == "accepted" {
			break
		}
		if e == nil && (receipt.XAPState == "rejected" || receipt.XAPState == "mixed") {
			c.t.Fatal("real carrier rejected by XAP", receipt)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if receipt.XAPState != "accepted" || receipt.Block == nil {
		c.t.Fatal("accepted real transaction not observed", receipt)
	}
	c.checkPublicationLinks(p, receipt)
	page, e := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: c.chain(slot), Height: receipt.Block.Height, BlockHash: receipt.Block.Hash, Limit: 100})
	compactOK(c.t, e)
	if !page.Done || len(page.Actions) != 1 || page.Actions[0].TxID != indexapi.Hex(p.TxID()) || !bytes.Equal(page.Actions[0].Envelope, p.Bytes()) {
		c.t.Fatal("actual hosted payload/accepted action mismatch")
	}
	got := map[envelope.OutPoint]xapsdk.CompactCoin{}
	for sub := range c.keys {
		if c.keys[sub] == nil {
			continue
		}
		coins, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, c.chain(slot), page.Actions[0], c.network, c.keys[sub])
		compactOK(c.t, err)
		for _, coin := range coins {
			if _, exists := got[coin.ID]; exists {
				c.t.Fatal("output recovered by multiple distinct recipients", coin.ID)
			}
			got[coin.ID] = coin
		}
	}
	ids := p.SUTXOIDs()
	notes := make([]xapsdk.CompactCoin, len(ids))
	for i, id := range ids {
		coin, ok := got[id]
		if !ok {
			c.t.Fatal("published output did not recover", i)
		}
		notes[i] = coin
	}
	fee := c.feeForActionAt(p, page.Height).String()
	if page.Fee != nil {
		c.t.Fatal("synthetic fee output in accepted block")
	}
	c.publications = append(c.publications, compactPublication{Chain: c.chain(slot), HostTxID: txid, Height: page.Height, Hash: page.BlockHash, TxID: indexapi.Hex(p.TxID()), Bytes: len(p.Bytes()), Fee: fee})
	c.t.Logf("REAL_COMPACT chain=%d height=%d tx=%s xap_bytes=%d fee=%s", c.chain(slot), page.Height, txid, len(p.Bytes()), fee)
	return page, notes
}

type orderedPackageProbe struct {
	calls    int
	payloads [][]byte
}

func (c *compactLive) orderedPackageClient(dropFirstResponse bool) (*xapsdk.IndexClient, *orderedPackageProbe) {
	c.t.Helper()
	probe := &orderedPackageProbe{}
	transport := xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/xap/broadcast" {
			return http.DefaultTransport.RoundTrip(req)
		}
		raw, err := io.ReadAll(io.LimitReader(req.Body, indexapi.MaxRequestBytes+1))
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		var request indexapi.BroadcastRequest
		if err = json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		probe.calls++
		probe.payloads = append(probe.payloads, bytes.Clone(request.SignedTransaction))
		req.Body = io.NopCloser(bytes.NewReader(raw))
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil || !dropFirstResponse || probe.calls != 1 {
			return res, err
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, indexapi.MaxBytes))
		res.Body.Close()
		if err != nil {
			return nil, err
		}
		var accepted indexapi.BroadcastResponse
		if json.Unmarshal(body, &accepted) != nil || accepted.Result != "submitted" {
			c.t.Fatal("ordered-package response-loss injection did not follow actual host submission", res.StatusCode)
		}
		return nil, errors.New("injected response loss after actual ordered-package submission")
	})
	client, err := xapsdk.NewIndexClient(c.endpoint, c.instance, transport)
	compactOK(c.t, err)
	return client, probe
}

func (c *compactLive) prepareOrderedPackagePair(slot byte) (*xapsdk.PreparedAction, *xapsdk.PreparedAction) {
	c.t.Helper()
	gas := c.gasCoins[slot]
	c.mature(gas)
	fee := c.fee(slot, envelope.Transfer, []int{1}, []int{1}, 0, 0)
	parent := c.prepare(xapsdk.CompactRequest{
		Chain:   c.chain(slot),
		Inputs:  []xapsdk.CompactSpend{c.spend(gas, 3)},
		Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(gas, c.gasRef), fee), slot, 3)},
	})
	coins, err := c.client.RecoverPreparedAction(c.ctx, parent, c.network, c.keys[3])
	compactOK(c.t, err)
	if len(coins) != 1 {
		c.t.Fatal("ordered package parent output recovery", len(coins))
	}
	childFee := c.fee(slot, envelope.Transfer, []int{1}, []int{1}, 0, 0)
	child := c.prepare(xapsdk.CompactRequest{
		Chain:   c.chain(slot),
		Inputs:  []xapsdk.CompactSpend{c.spend(coins[0], 3)},
		Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(coins[0], c.gasRef), childFee), slot, 3)},
		Parents: []*xapsdk.PreparedAction{parent},
	})
	return parent, child
}

func (c *compactLive) signOrderedPackagePair(slot byte, parent, child *xapsdk.PreparedAction) (xapsdk.SignedCarrier, xapsdk.SignedCarrier) {
	c.t.Helper()
	switch slot {
	case 0:
		parentCarrier, err := c.client.SignBitcoinCarrier(c.ctx, parent, c.signer, &btcparams.RegressionNetParams,
			[]xapsdk.BitcoinFeeInput{{PreviousTransaction: c.funding[0], OutputIndex: c.fundIndex[0]}},
			xapsdk.BitcoinFeeBudget{FeeSat: 5000, MaxFeeSat: 6000, MinChangeSat: 330})
		compactOK(c.t, err)
		childCarrier, err := c.client.SignBitcoinCarrier(c.ctx, child, c.signer, &btcparams.RegressionNetParams,
			[]xapsdk.BitcoinFeeInput{{PreviousTransaction: parentCarrier.Bytes(), OutputIndex: 1}},
			xapsdk.BitcoinFeeBudget{FeeSat: 5000, MaxFeeSat: 6000, MinChangeSat: 330})
		compactOK(c.t, err)
		return parentCarrier, childCarrier
	case 1:
		parentCarrier, err := c.client.SignSatoshiNetCarrier(c.ctx, parent, c.signer, &snparams.RegressionNetParams,
			[]xapsdk.SatoshiNetFeeInput{{PreviousTransaction: c.funding[1], OutputIndex: c.fundIndex[1]}},
			xapsdk.SatoshiNetFeeBudget{FeeSat: 1000, MaxFeeSat: 2000, MinChangeSat: 330})
		compactOK(c.t, err)
		childCarrier, err := c.client.SignSatoshiNetCarrier(c.ctx, child, c.signer, &snparams.RegressionNetParams,
			[]xapsdk.SatoshiNetFeeInput{{PreviousTransaction: parentCarrier.Bytes(), OutputIndex: 1}},
			xapsdk.SatoshiNetFeeBudget{FeeSat: 1000, MaxFeeSat: 2000, MinChangeSat: 330})
		compactOK(c.t, err)
		return parentCarrier, childCarrier
	case 2:
		var nonce string
		regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{c.ethAddress, "pending"}, false, &nonce)
		n := ethQuantity(c.t, nonce)
		network := xapsdk.EthereumNetwork{ChainID: big.NewInt(1337), Genesis: strings.TrimPrefix(c.ethID.Genesis, "0x")}
		budget := func(nonce uint64) xapsdk.EthereumFeeBudget {
			return xapsdk.EthereumFeeBudget{Nonce: nonce, GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: big.NewInt(5000000000000000)}
		}
		parentCarrier, err := c.client.SignEthereumCarrier(c.ctx, parent, c.signer, network, budget(n))
		compactOK(c.t, err)
		childCarrier, err := c.client.SignEthereumCarrier(c.ctx, child, c.signer, network, budget(n+1))
		compactOK(c.t, err)
		return parentCarrier, childCarrier
	default:
		c.t.Fatal("unknown ordered-package host slot", slot)
		return nil, nil
	}
}

func (c *compactLive) checkOrderedPackageCarrierLink(slot byte, parent, child xapsdk.SignedCarrier) {
	c.t.Helper()
	switch slot {
	case 0:
		var ptx, ctx btcwire.MsgTx
		if ptx.Deserialize(bytes.NewReader(parent.Bytes())) != nil || ctx.Deserialize(bytes.NewReader(child.Bytes())) != nil || len(ctx.TxIn) != 1 || ctx.TxIn[0].PreviousOutPoint.Hash != ptx.TxHash() || ctx.TxIn[0].PreviousOutPoint.Index != 1 || !bytes.Equal(ptx.TxOut[1].PkScript, ctx.TxOut[1].PkScript) {
			c.t.Fatal("BTC ordered package child does not spend parent change")
		}
	case 1:
		var ptx, ctx snwire.MsgTx
		if ptx.Deserialize(bytes.NewReader(parent.Bytes())) != nil || ctx.Deserialize(bytes.NewReader(child.Bytes())) != nil || len(ctx.TxIn) != 1 || ctx.TxIn[0].PreviousOutPoint.Hash != ptx.TxHash() || ctx.TxIn[0].PreviousOutPoint.Index != 1 || !bytes.Equal(ptx.TxOut[1].PkScript, ctx.TxOut[1].PkScript) {
			c.t.Fatal("SatoshiNet ordered package child does not spend parent change")
		}
	case 2:
		var ptx, ctx ethtypes.Transaction
		if ptx.UnmarshalBinary(parent.Bytes()) != nil || ctx.UnmarshalBinary(child.Bytes()) != nil || ptx.Nonce() == ^uint64(0) || ctx.Nonce() != ptx.Nonce()+1 || ptx.ChainId().Cmp(ctx.ChainId()) != 0 {
			c.t.Fatal("Ethereum ordered package does not use consecutive nonces")
		}
		fromParent, errParent := ethtypes.Sender(ethtypes.NewLondonSigner(ptx.ChainId()), &ptx)
		fromChild, errChild := ethtypes.Sender(ethtypes.NewLondonSigner(ctx.ChainId()), &ctx)
		if errParent != nil || errChild != nil || fromParent != fromChild {
			c.t.Fatal("Ethereum ordered package changed sender")
		}
	}
}

func (c *compactLive) checkOrderedPackageAction(slot byte, p *xapsdk.PreparedAction, carrier xapsdk.SignedCarrier) xapsdk.CompactCoin {
	c.t.Helper()
	id := strings.TrimPrefix(carrier.HostTxID(), "0x")
	deadline := time.Now().Add(30 * time.Second)
	var receipt indexapi.TransactionResponse
	for time.Now().Before(deadline) {
		var err error
		receipt, err = c.client.TransactionStatus(c.ctx, c.chain(slot), id)
		if err == nil && receipt.XAPState == "accepted" && receipt.Block != nil {
			break
		}
		if err == nil && (receipt.XAPState == "rejected" || receipt.XAPState == "mixed") {
			c.t.Fatal("ordered package action was rejected", slot, receipt)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if receipt.XAPState != "accepted" || receipt.Block == nil {
		c.t.Fatal("ordered package action not accepted", slot, receipt)
	}
	c.checkPublicationLinks(p, receipt)
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: c.chain(slot), Height: receipt.Block.Height, BlockHash: receipt.Block.Hash, Limit: 100})
	compactOK(c.t, err)
	var hosted *indexapi.Action
	for i := range page.Actions {
		if page.Actions[i].TxID == indexapi.Hex(p.TxID()) {
			if hosted != nil || !bytes.Equal(page.Actions[i].Envelope, p.Bytes()) {
				c.t.Fatal("ordered package changed or duplicated original action", slot, id)
			}
			hosted = &page.Actions[i]
		}
	}
	if !page.Done || hosted == nil {
		c.t.Fatal("ordered package action missing from actual host block", slot, id)
	}
	coins, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, c.chain(slot), *hosted, c.network, c.keys[3])
	compactOK(c.t, err)
	if len(coins) != 1 {
		c.t.Fatal("ordered package child output recovery", slot, len(coins))
	}
	fee := c.feeForActionAt(p, page.Height).String()
	if page.Fee != nil {
		c.t.Fatal("synthetic fee output in accepted package block")
	}
	c.publications = append(c.publications, compactPublication{Chain: c.chain(slot), HostTxID: id, Height: page.Height, Hash: page.BlockHash, TxID: indexapi.Hex(p.TxID()), Bytes: len(p.Bytes()), Fee: fee})
	return coins[0]
}

func (c *compactLive) runOrderedPackageChain(slot byte) {
	c.t.Helper()
	parent, child := c.prepareOrderedPackagePair(slot)
	parentCarrier, childCarrier := c.signOrderedPackagePair(slot, parent, child)
	c.checkOrderedPackageCarrierLink(slot, parentCarrier, childCarrier)
	items := []xapsdk.SignedPackageItem{{Action: parent, Carrier: parentCarrier}, {Action: child, Carrier: childCarrier}}
	client, probe := c.orderedPackageClient(false)
	for _, tc := range []struct {
		name  string
		items []xapsdk.SignedPackageItem
	}{
		{name: "child-without-parent", items: items[1:]},
		{name: "reverse-order", items: []xapsdk.SignedPackageItem{items[1], items[0]}},
		{name: "duplicate-parent", items: []xapsdk.SignedPackageItem{items[0], items[0], items[1]}},
	} {
		responses, err := client.BroadcastPackage(c.ctx, tc.items)
		if !errors.Is(err, indexapi.ErrRequest) || len(responses) != 0 || probe.calls != 0 {
			c.t.Fatal("invalid ordered package was not rejected before any broadcast", slot, tc.name, responses, err, probe.calls)
		}
	}
	responses, err := client.BroadcastPackage(c.ctx, items)
	compactOK(c.t, err)
	if len(responses) != 2 || probe.calls != 2 || len(probe.payloads) != 2 || !bytes.Equal(probe.payloads[0], parentCarrier.Bytes()) || !bytes.Equal(probe.payloads[1], childCarrier.Bytes()) {
		c.t.Fatal("ordered package did not broadcast each original carrier once in parent-first order", slot, responses, probe.calls)
	}
	for i, carrier := range []xapsdk.SignedCarrier{parentCarrier, childCarrier} {
		id := strings.TrimPrefix(carrier.HostTxID(), "0x")
		if responses[i].HostTxID != id || responses[i].Result != "submitted" {
			c.t.Fatal("ordered package response order or host identity mismatch", slot, i, responses[i], id)
		}
	}
	parentID := strings.TrimPrefix(parentCarrier.HostTxID(), "0x")
	childID := strings.TrimPrefix(childCarrier.HostTxID(), "0x")
	switch slot {
	case 0:
		c.mineBTC(parentID, childID)
		c.funding[0], c.fundIndex[0] = childCarrier.Bytes(), 1
	case 1:
		var hashes []string
		regtestRPC(c.t, c.sn, "generate", []any{1}, false, &hashes)
		if len(hashes) != 1 {
			c.t.Fatal("SatoshiNet ordered package not mined")
		}
		c.funding[1], c.fundIndex[1] = childCarrier.Bytes(), 1
	case 2:
		c.ethReceipt("0x" + parentID)
		c.ethReceipt("0x" + childID)
	}
	c.waitHeads()
	var parentState, childState indexapi.TransactionResponse
	if slot != 2 {
		parentState, err = c.client.TransactionStatus(c.ctx, c.chain(slot), parentID)
		compactOK(c.t, err)
		childState, err = c.client.TransactionStatus(c.ctx, c.chain(slot), childID)
		compactOK(c.t, err)
		if parentState.Block == nil || childState.Block == nil || parentState.Block.Height != childState.Block.Height || parentState.Block.Hash != childState.Block.Hash {
			c.t.Fatal("BTC/SatoshiNet package members were not included in the same block in order", slot, parentState.Block, childState.Block)
		}
		page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: c.chain(slot), Height: parentState.Block.Height, BlockHash: parentState.Block.Hash, Limit: 100})
		compactOK(c.t, err)
		if !page.Done || len(page.Actions) != 2 || page.Actions[0].TxID != indexapi.Hex(parent.TxID()) || page.Actions[1].TxID != indexapi.Hex(child.TxID()) {
			c.t.Fatal("BTC/SatoshiNet package block did not retain both accepted actions", slot, len(page.Actions))
		}
		wantFee := new(big.Int).Add(c.feeForActionAt(parent, page.Height), c.feeForActionAt(child, page.Height))
		if slot == 1 {
			wantFee.SetInt64(0) // native network fees are not XAP pool income
		}
		if page.Fee != nil || page.TotalFee != wantFee.String() {
			c.t.Fatal("same-block package protocol fee mismatch", slot, page.TotalFee, wantFee)
		}
		c.absentFee(page.BlockHash + ":0")
	} else {
		parentState, err := c.client.TransactionStatus(c.ctx, c.chain(slot), parentID)
		compactOK(c.t, err)
		childState, err := c.client.TransactionStatus(c.ctx, c.chain(slot), childID)
		compactOK(c.t, err)
		if parentState.Block == nil || childState.Block == nil || childState.Block.Height < parentState.Block.Height {
			c.t.Fatal("Ethereum package nonce order not reflected in inclusion order", parentState.Block, childState.Block)
		}
	}
	c.assertSpent(c.chain(slot), parent.InputIDs(), true)
	c.assertSpent(c.chain(slot), parent.SUTXOIDs(), true)
	parentCoin := c.checkOrderedPackageAction(slot, parent, parentCarrier)
	childCoin := c.checkOrderedPackageAction(slot, child, childCarrier)
	if len(parent.SUTXOIDs()) != 1 || parentCoin.ID != parent.SUTXOIDs()[0] {
		c.t.Fatal("ordered package parent publication recovered an unexpected NoteID", slot, parentCoin.ID, parent.SUTXOIDs())
	}
	c.gasCoins[slot] = childCoin
	c.t.Logf("ORDERED_PACKAGE_%d_PASS: parent-first native ordering and real indexed outputs", c.chain(slot))
}

func (c *compactLive) runOrderedPackageChecks() {
	for _, slot := range []byte{0, 1, 2} {
		c.runOrderedPackageChain(slot)
		if slot == 0 {
			c.runOrderedPackageResponseLoss()
		}
	}
}

func (c *compactLive) checkLockedParentPackageChild(parent *xapsdk.PreparedAction, businessRef asset.Ref) {
	c.t.Helper()
	coins, err := c.client.RecoverPreparedAction(c.ctx, parent, c.network, c.keys[3])
	compactOK(c.t, err)
	var business, gas *xapsdk.CompactCoin
	for i := range coins {
		for _, entry := range coins[i].SUTXO.Assets {
			switch entry.Ref {
			case businessRef:
				business = &coins[i]
			case c.gasRef:
				gas = &coins[i]
			}
		}
	}
	if business == nil || gas == nil {
		c.t.Fatal("cross-chain package parent recovery omitted business or Gas output", len(coins))
	}
	fee := c.fee(1, envelope.Transfer, []int{1, 1}, []int{2}, 0, 0)
	output := c.out(1, 3,
		c.entry(businessRef, c.amount(*business, businessRef)),
		c.entry(c.gasRef, new(big.Int).Sub(c.amount(*gas, c.gasRef), fee)),
	)
	s := shape(envelope.Transfer, 0, []int{1, 1}, []int{2})
	proof, ok := c.proofs[s.Relation()]
	if !ok || proof.p == nil || proof.v == nil {
		c.t.Fatal("missing offline package-child profile", s)
	}
	_, err = c.client.PrepareCompact(c.ctx, xapsdk.CompactRequest{
		Chain:    c.chain(1),
		Inputs:   []xapsdk.CompactSpend{c.spend(*business, 3), c.spend(*gas, 3)},
		Outputs:  []txcore.OutputWitness{output},
		Parents:  []*xapsdk.PreparedAction{parent},
		Sender:   c.keys[3].SenderRecovery,
		ExtraFee: new(big.Int),
	}, c.network, proof.p, proof.v)
	if !errors.Is(err, xapsdk.ErrPersonalImmature) {
		c.t.Fatal("same-chain package child bypassed an unripe cross-chain parent output", err)
	}
	c.t.Log("ORDERED_PACKAGE_INHERITED_LOCK_PASS: local long-ID child rejected before parent broadcast")
}

func (c *compactLive) runOrderedPackageResponseLoss() {
	c.t.Helper()
	parent, child := c.prepareOrderedPackagePair(0)
	parentCarrier, childCarrier := c.signOrderedPackagePair(0, parent, child)
	client, probe := c.orderedPackageClient(true)
	responses, err := client.BroadcastPackage(c.ctx, []xapsdk.SignedPackageItem{{Action: parent, Carrier: parentCarrier}, {Action: child, Carrier: childCarrier}})
	if !errors.Is(err, xapsdk.ErrBroadcastUnknown) || len(responses) != 1 || responses[0].Result != "unknown" || responses[0].HostTxID != strings.TrimPrefix(parentCarrier.HostTxID(), "0x") || probe.calls != 1 || len(probe.payloads) != 1 || !bytes.Equal(probe.payloads[0], parentCarrier.Bytes()) {
		c.t.Fatal("ordered package response loss did not stop after the one actual parent submission", responses, err, probe.calls)
	}
	parentID := strings.TrimPrefix(parentCarrier.HostTxID(), "0x")
	childID := strings.TrimPrefix(childCarrier.HostTxID(), "0x")
	pending, err := c.client.TransactionStatus(c.ctx, 2, parentID)
	compactOK(c.t, err)
	if pending.HostState != "pending" || pending.XAPState != "unobserved" || pending.Stable || len(pending.Actions) != 0 {
		c.t.Fatal("ordered package response-loss parent was not only a native pending transaction", pending)
	}
	c.assertSpent(2, parent.InputIDs(), false)
	c.mineBTC(parentID)
	c.funding[0], c.fundIndex[0] = parentCarrier.Bytes(), 1
	c.waitHeads()
	c.gasCoins[0] = c.checkOrderedPackageAction(0, parent, parentCarrier)
	c.t.Logf("ORDERED_PACKAGE_RESPONSE_LOSS_PASS: parent %s submitted once, child %s not sent, no automatic retry", parentID, childID)
}

func (c *compactLive) spend(coin xapsdk.CompactCoin, sub uint32) xapsdk.CompactSpend {
	return xapsdk.CompactSpend{Coin: coin, Keys: c.keys[sub]}
}
func TestCompactThreeChainRegtest(t *testing.T) {
	if mode, set := os.LookupEnv(btcETHFullMode); set && mode != "0" {
		t.Fatal("use the separately named BTC→ETH F fixture; no legacy three-chain fallback")
	}
	if mode, set := os.LookupEnv(ethSNMode); set && mode != "0" {
		t.Fatal("use the separately named ETH→SN fixture; no legacy three-chain fallback")
	}
	if mode, set := os.LookupEnv(compactNativeTETHD3Mode); set && mode != "0" {
		t.Fatal("use the separately named native T to ETH D3 fixture; no legacy three-chain fallback")
	}
	if mode, set := os.LookupEnv(etSemiEnv); set && mode != "0" {
		t.Fatal("use the separately named local ETH M fixture; no legacy three-chain fallback")
	}
	if checkETFullMode(t) {
		// Python uses this same entrypoint for the real E-T topology. The
		// explicitly selected F branch loads a prior offline setup, never
		// generating missing material or entering the ordinary fixture.
		testCompactThreeChain(t, loadETFullFixture(t))
		return
	}
	testCompactThreeChain(t, nil)
}

func testCompactThreeChain(t *testing.T, full *config.EthereumLocalFullProofs) {
	testCompactNamedET(t, full, nil)
}

func testCompactNamedET(t *testing.T, full *config.EthereumLocalFullProofs, semi *etSemiCase) {
	t.Helper()
	if checkETSemiLive(t) != (semi != nil) || semi != nil && full != nil {
		t.Fatal("local ETH M requires its paired named runner; no other ETH fixture fallback")
	}
	if checkETFullMode(t) != (full != nil) {
		t.Fatal("local ETH F requires its paired prepared runner; no ordinary fixture fallback")
	}
	if full != nil {
		etFullProofPins(t, full)
		if os.Getenv("XAP_QUERY_RUN_DIR") == "" {
			t.Fatal("local ETH F requires its owned three-host run directory")
		}
	}
	checkETLocalTMode(t)
	if os.Getenv("XAP_SDK_COMPACT") != "1" {
		t.Skip("explicit owned real three-node runner required")
	}
	if compactETMode() && os.Getenv("XAP_SDK_ET_TOPOLOGY") != "1" {
		t.Fatal("E-T requires the existing owned runner's Bootstrap/Core phase")
	}
	dir := regtestRunDir(t)
	duration := 30 * time.Minute
	if os.Getenv("XAP_DEPLOYMENT") == "1" {
		duration = 45 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), duration)
	defer cancel()
	c := &compactLive{t: t, ctx: ctx, dir: dir, proofs: make(map[string]compactProof), keys: map[uint32]*xapsdk.PersonalKeys{}, btc: os.Getenv("XAP_NETWORK_BTC_RPC"), sn: os.Getenv("XAP_NETWORK_SN_RPC"), eth: os.Getenv("XAP_NETWORK_ETH_RPC"), gasCoins: map[byte]xapsdk.CompactCoin{}, business: map[byte]xapsdk.CompactCoin{}, secondary: map[byte]xapsdk.CompactCoin{}, assets: map[asset.Ref]txcore.Asset{}}
	c.ethFull = full
	c.ethSemi = semi
	if c.btc == "" || c.sn == "" || c.eth == "" {
		t.Fatal("missing owned node endpoints")
	}
	for _, sub := range []uint32{0, 3, 4, 5} {
		c.keys[sub] = compactHD(t, sub)
	}
	var err error
	c.manifest, err = config.ReadCompactManifest(filepath.Join(dir, "compact-params"))
	compactOK(t, err)
	if full != nil && (full.Budget() != c.manifest.Budget || len(c.manifest.Profiles) != 1 ||
		len(c.manifest.SemiProfiles) != 0 || len(c.manifest.FullNativeProfiles) != 0 ||
		len(c.manifest.Slots) != 3 || c.manifest.Slots[0] != 2 || c.manifest.Slots[1] != 258 || c.manifest.Slots[2] != etFullChain) {
		t.Fatal("local ETH F is not paired with the exact three-host Compact profile")
	}
	if semi != nil && (len(c.manifest.Profiles) != 1 || c.manifest.Budget != liveBudget || len(c.manifest.SemiProfiles) != 0 ||
		len(c.manifest.FullNativeProfiles) != 0 || len(c.manifest.Slots) != 3 ||
		c.manifest.Slots[0] != 2 || c.manifest.Slots[1] != 258 || c.manifest.Slots[2] != etFullChain) {
		t.Fatal("local ETH M is not paired with the exact three-host Compact profile")
	}
	policy, err := gas.NewPolicy(c.manifest.Gas)
	compactOK(t, err)
	c.network = xapsdk.CompactNetwork{Policy: policy, Slots: c.manifest.Slots, Budget: c.manifest.Budget}
	for _, profile := range c.manifest.Profiles {
		p, v, e := config.LoadCompactProfile(filepath.Join(dir, "compact-params"), profile, c.manifest.Budget)
		compactOK(t, e)
		c.proofs[profile.Shape.Relation()] = compactProof{p, v}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "ethereum-identity.json"))
	compactOK(t, err)
	compactOK(t, json.Unmarshal(raw, &c.ethID))
	c.root = satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if c.root == nil {
		t.Fatal("host wallet")
	}
	c.signer, err = xapsdk.NewHostWallet(c.root, 3)
	compactOK(t, err)
	eroot := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	eroot.SetSubAccount(3)
	c.ethWallet = eroot
	c.ethAddress, err = eroot.GetEthereumAddress()
	compactOK(t, err)
	script, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(3))
	compactOK(t, err)
	addr, err := btcutil.NewAddressTaproot(script[2:], &btcparams.RegressionNetParams)
	compactOK(t, err)
	var fundingID string
	regtestRPC(t, c.btc, "sendtoaddress", []any{addr.EncodeAddress(), 0.05}, true, &fundingID)
	regtestRPC(t, c.btc, "getnewaddress", []any{}, true, &c.mining)
	var hashes []string
	regtestRPC(t, c.btc, "generatetoaddress", []any{1, c.mining}, false, &hashes)
	var txhex string
	regtestRPC(t, c.btc, "getrawtransaction", []any{fundingID, false}, false, &txhex)
	c.funding[0], err = hex.DecodeString(txhex)
	compactOK(t, err)
	var funding btcwire.MsgTx
	compactOK(t, funding.Deserialize(bytes.NewReader(c.funding[0])))
	found := false
	for i, o := range funding.TxOut {
		if bytes.Equal(o.PkScript, script) {
			c.fundIndex[0] = uint32(i)
			found = true
			break
		}
	}
	if !found {
		t.Fatal("actual BTC funding missing")
	}
	c.funding[1], err = os.ReadFile(filepath.Join(dir, "satoshinet/transactions/20.bin"))
	compactOK(t, err)
	// The retained native funding transaction has OP_RETURN at index0 and
	// its owned P2TR output elsewhere. Locate by script/value, never assume0.
	var snFunding snwire.MsgTx
	compactOK(t, snFunding.Deserialize(bytes.NewReader(c.funding[1])))
	found = false
	for i, o := range snFunding.TxOut {
		if o.Value > 1000 && len(o.Assets) == 0 && bytes.Equal(o.PkScript, script) {
			if found {
				t.Fatal("ambiguous native funding")
			}
			c.fundIndex[1] = uint32(i)
			found = true
		}
	}
	if !found {
		t.Fatal("actual SN P2TR funding missing")
	}
	var faucets []string
	regtestRPC(t, c.eth, "eth_accounts", []any{}, false, &faucets)
	if len(faucets) != 1 {
		t.Fatal("unexpected dev faucet")
	}
	var ethFunding string
	regtestRPC(t, c.eth, "eth_sendTransaction", []any{map[string]any{"from": faucets[0], "to": c.ethAddress, "value": "0x8ac7230489e80000", "gas": "0x5208"}}, false, &ethFunding)
	c.ethReceipt(ethFunding)
	var cfg strings.Builder
	for _, slot := range []byte{0, 1, 2} {
		name, env, u := "bitcoin", "XAP_NETWORK_BTC_RPC", c.btc
		if slot == 1 {
			name, env, u = "satoshinet", "XAP_NETWORK_SN_RPC", c.sn
		}
		if slot == 2 {
			name, env = "ethereum", "XAP_NETWORK_ETH_RPC"
		}
		genesis := ""
		if slot == 2 {
			genesis = c.ethID.Genesis
		} else {
			regtestRPC(t, u, "getblockhash", []any{0}, false, &genesis)
		}
		fmt.Fprintf(&cfg, "[regtest.%s]\nactivation_height = 0\nrpc_env = %q\ngenesis = %q\n", name, env, genesis)
		if slot == 2 {
			fmt.Fprintf(&cfg, "chain_id = %q\n\n", c.ethID.ChainID)
		} else {
			cfg.WriteString("rpc_network = \"regtest\"\n\n")
		}
	}
	safetySave(t, filepath.Join(dir, "compact-networks.toml"), []byte(cfg.String()))
	if *btcWalletRestore {
		c.runBTCWalletRestore()
		return
	}
	if *btcBasketCase {
		c.runBTCBasket()
		return
	}
	if compactETMode() {
		c.runCompactET()
		return
	}
	c.start()
	if os.Getenv("XAP_DEPLOYMENT") == "1" {
		if os.Getenv("XAP_DEPLOYMENT_BOUNDARY") == "1" {
			c.runDeploymentBoundary()
		} else if os.Getenv("XAP_GAS_MULTIBATCH") == "1" {
			c.runGasBatches()
		} else {
			c.runDeploymentRules()
		}
		c.stop()
		return
	}
	c.runAddressChecks()
	c.runCore()
	c.runCarrierChecks()
	c.runBasketFlow()
	c.runTransferPlanChecks()
	// The public Go wallet scenarios use these newly funded wallet receipts.
	// Run them before unrelated PSXT cases deliberately restart the indexer
	// on new ports; a Manager correctly refuses to switch a pinned endpoint.
	goWallet := c.runWalletGoChecks()
	if os.Getenv("XAP_PSXT") == "1" {
		c.runPSXT()
		c.runPSXTAdditional()
		c.checkLockerScopesAfterReorg()
	}
	report := map[string]any{"psxt": c.psxtReport, "result": "PASS", "protocol": "explicit NoteID + multi-asset Note", "scope": "actual three host nodes + independent original Indexer process + SDK HTTP; no test ApplyBlock/Finalize", "service_processes": c.session, "transactions": c.publications, "production_consensus": false, "sdk_full_repository_tests": false, "xap_asset_manager_go_api": "existing default account read/recovery PASS", "xap_manager_new_subaccount_without_dkvs": "PASS by public Go wallet scenario", "xap_manager_go_wallet_scenarios": goWallet, "xap_manager_js_runtime": "NOT_RUN: Go-only acceptance"}
	if os.Getenv("XAP_PSXT") == "1" {
		report["xap_sutxo_locker"] = "PASS"
	}
	report["xap_transfer_preview_go_api"] = "manual/automatic whole-basket preview and original proof PASS; no managed signing/submission"
	report["xap_transfer_preparation_go_api"] = "PASS: reviewed plan, locally recovered witnesses, exact recipient/assets/fee, no writes/locks/broadcast; no managed signing/submission"
	report["xap_address_codec"] = "PASS: canonical v0 codec and ownership boundaries; original real three-chain receipts use decoded addresses"
	report["xap_fixed_universe_config"] = "PASS: exact approved constants, environment-separated HD recipients, Manager/service rejection of wrong Universe, existing regtest unchanged; main/test live networks NOT_RUN"
	data, err := json.MarshalIndent(report, "", "  ")
	compactOK(t, err)
	safetySave(t, filepath.Join(dir, "compact-threechain-report.json"), data)
	c.stop()
	t.Log("REAL_NOTEID_THREECHAIN_PASS: current protocol issuance, transfers, baskets, fees, PSXT, restore and reorg scenarios")
}
