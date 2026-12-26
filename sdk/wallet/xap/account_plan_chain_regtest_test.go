//go:build xap_account_regtest && xap_plan_chain

package xap_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	btc "github.com/btcsuite/btcd/chaincfg"
	eth "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/database"
	_ "github.com/sat20-labs/satoshinet/database/ffldb"
	"github.com/sat20-labs/satoshinet/mempool"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/api"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/indexer"
	ethraw "github.com/sat20-labs/xap-indexer/indexer/ethereum"
	"github.com/sat20-labs/xap-indexer/indexer/ethereum/rpcclient"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var planGeth = flag.String("xap.plan-geth", "../../../../xap-indexer/data/cache/geth", "local disposable Geth dev executable")

func planOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func planAccountConfig(x envelope.Context, id, genesis string, v account.MVerifier, profile *txscript.PlanM) (chainreader.HostConfig, account.Rules) {
	cfg := chainreader.HostConfig{Chain: x.Chain, Network: "regtest", Genesis: btc.RegressionNetParams.GenesisHash.String(), ActivationHeight: 102}
	rules := account.Rules{Bitcoin: x, Enabled: map[uint32]bool{x.Chain: true, accounteth.Chain: true},
		TickerRule: asset.TickerRule{Version: 1, Height: cfg.ActivationHeight}, GasTxID: id, GasPrecision: acctGasPrec}
	rules.ETHStart, rules.NativeStart = 1, 1
	rules.ETHGenesis = genesis
	if v != nil {
		rules.MProfile = v.Profile()
		if profile != nil {
			rules.NativeM = true
			rules.NativeSlot = profile.Slot()
		}
	}
	return cfg, rules
}

// Run the actual account HTTP handler and single writer in this process.
// Both external services and all databases belong exclusively to this test.
func (r *planChainRun) openPlan(t *testing.T) (*indexer.PlanAccounts, *state.AccountLedger) {
	if r.stop != nil {
		r.stop()
	}
	f, x, id := r.f, r.x, r.id
	t.Helper()
	cfg, rules := planAccountConfig(x, id, r.g.network.Genesis, r.verifier, r.native.semi)
	if r.baskets != nil {
		planOK(t, rules.UseBaskets(r.baskets))
		if r.native.semi != nil {
			rules.NativeM, rules.NativeSlot = true, r.native.semi.Slot()
		}
	}
	if r.cVerifier != nil {
		planOK(t, rules.UseC(*r.cVerifier))
	}
	source, err := indexer.NewBTCAccountSource(f.node.rpcURI(), cfg)
	planOK(t, err)
	ledger, err := state.OpenAccountLedger(r.dir, cfg, rules, 10000, r.verifier)
	planOK(t, err)
	m := &indexer.BTCAccountIndexer{Ledger: ledger, Source: source}
	n := r.native
	serviceIndex, err := indexer.NewPlanAccounts(t.Context(), m, r.g.source, n.node, n.base, n.chains, n.tip, n.poolOwner)
	if err != nil {
		planOK(t, ledger.Close())
		t.Fatal(err)
	}
	return serviceIndex, ledger
}

func (r *planChainRun) start(t *testing.T) {
	t.Helper()
	r.servePlan(t)
	liveReady(t, r.f, r.c)
}

func (r *planChainRun) servePlan(t *testing.T) {
	t.Helper()
	serviceIndex, ledger := r.openPlan(t)
	n := r.native
	n.live = serviceIndex
	status := serviceIndex.Waiting()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	// Allow a full history replay within the same deadline as liveReady.
	budget := r.f.indexWait()
	n.replayWait = budget
	go func() { defer close(done); serviceIndex.Run(ctx, 50*time.Millisecond, budget, 32) }()
	handler := api.NewPlanAccountHandler(serviceIndex)
	if n.pool != nil {
		local := api.NewPlanPoolHandler(serviceIndex, n.pool)
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/xap/broadcast" {
				n.submits.Add(1)
			}
			local.ServeHTTP(w, r)
		})
	}
	service := httptest.NewServer(handler)
	r.stop = sync.OnceFunc(func() {
		service.Close()
		cancel()
		<-done
		planOK(t, ledger.Close())
	})
	t.Cleanup(r.stop)
	c, err := xap.NewIndexClient(service.URL, status.Instance, nil)
	planOK(t, err)
	if n.semi != nil {
		c, err = c.WithNativeM(n.semi)
		planOK(t, err)
	}

	r.c, r.endpoint = c, service.URL
}

type planGethHost struct {
	url      string
	network  xap.EthereumNetwork
	source   *indexer.NodeSource
	endpoint string
	payer    eth.Address
	offline  atomic.Bool
	reads    atomic.Uint64
}

func (g *planGethHost) open(t *testing.T) {
	t.Helper()
	cfg := chainreader.HostConfig{Chain: accounteth.Chain, Network: "regtest", Genesis: g.network.Genesis, ActivationHeight: 1}
	source, err := indexer.OpenEthereumNodeSource(t.TempDir(), g.endpoint, "0x539", cfg, 32)
	planOK(t, err)
	g.source = source
}

func planEthStart(t *testing.T, w *xap.HostWallet) *planGethHost {
	t.Helper()
	port, auth := btcPorts(t)
	dir := t.TempDir()
	cmd := exec.Command(*planGeth, "--dev", "--dev.period", "0", "--datadir", dir,
		// Keep Geth's local tracker from resubmitting detached funding after a fork.
		"--txpool.nolocals",
		"--http", "--http.addr", "127.0.0.1", "--http.port", strconv.Itoa(port), "--http.api", "eth,net,web3,debug,dev",
		"--http.vhosts", "localhost,127.0.0.1", "--authrpc.addr", "127.0.0.1", "--authrpc.port", strconv.Itoa(auth),
		"--ipcdisable", "--nodiscover", "--maxpeers", "0", "--port", "0", "--cache", "128", "--state.scheme", "hash", "--gcmode", "archive")
	planOK(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		if err := cmd.Process.Signal(os.Interrupt); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(20 * time.Second):
			t.Error("owned Geth failed to exit")
			_ = cmd.Process.Kill()
			<-done
		}
	})
	g := &planGethHost{url: fmt.Sprintf("http://127.0.0.1:%d", port)}
	rpc, err := rpcclient.New(g.url)
	planOK(t, err)
	wait, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	var id string
	for {
		select {
		case <-wait.Done():
			t.Fatal("Geth dev readiness timed out")
		case err := <-done:
			t.Fatalf("Geth dev exited before readiness: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		if err := rpc.Call(wait, "eth_chainId", []any{}, &id); err == nil {
			break
		}
	}
	if id != "0x539" {
		t.Fatal("unexpected development chain")
	}
	var genesis struct{ Hash string }
	regtestRPC(t, g.url, "eth_getBlockByNumber", []any{"0x0", false}, false, &genesis)
	g.network = xap.EthereumNetwork{ChainID: big.NewInt(1337), Genesis: strings.TrimPrefix(genesis.Hash, "0x")}
	// Interrupt only the account reader. Real dev transactions and the
	// receipt observer keep using Geth while account publication is paused.
	target, err := url.Parse(g.url)
	planOK(t, err)
	upstream := httputil.NewSingleHostReverseProxy(target)
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		upstream.ServeHTTP(w, r)
		g.reads.Add(1)
	}))
	t.Cleanup(gate.Close)
	g.endpoint = gate.URL
	g.open(t)
	t.Cleanup(func() { planOK(t, g.source.Close()) })
	owner, err := w.EthereumAddress()
	planOK(t, err)
	g.payer = eth.HexToAddress(owner)
	var dev []string
	regtestRPC(t, g.url, "eth_accounts", []any{}, false, &dev)
	if len(dev) == 0 {
		t.Fatal("missing local host funder")
	}
	var txid string
	regtestRPC(t, g.url, "eth_sendTransaction", []any{map[string]string{
		"from": dev[0], "to": owner, "value": "0xde0b6b3a7640000", "gas": "0x5208"}}, false, &txid)
	g.receipt(t, txid)
	return g
}

func (g *planGethHost) receipt(t *testing.T, txid string) uint64 {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		var r *struct{ BlockNumber, TransactionHash, Status string }
		failure := regtestRPCOutcome(t, g.url, "eth_getTransactionReceipt", []any{txid}, false, &r)
		if failure != nil && (failure.Code != -32000 || failure.Message != "transaction indexing is in progress") {
			t.Fatalf("receipt query failed: %v", failure)
		}
		if r == nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if r.Status != "0x1" || r.TransactionHash != txid {
			t.Fatal("host execution failed or changed")
		}
		n, err := ethraw.Quantity(r.BlockNumber)
		planOK(t, err)
		return n
	}
	t.Fatal("receipt timeout")
	return 0
}

func (g *planGethHost) send(t *testing.T, s *xap.SignedEthereumCarrier) uint64 {
	t.Helper()
	var id string
	regtestRPC(t, g.url, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(s.Bytes())}, false, &id)
	if id != s.HostTxID() {
		t.Fatal("Geth transaction differs from signed intent")
	}
	return g.receipt(t, id)
}

// Both the short prefixes and the PoS registration flow use the actual
// regression network parameters. Each node owns its database and sorter.
type planNativeHost struct {
	semi        *txscript.PlanM
	poolOwner   [32]byte
	configID    [32]byte
	blockDir    string
	closeDB     func()
	pool        *mempool.TxPool
	submits     atomic.Uint64
	sourceReads atomic.Uint64
	afterCut    func(context.Context, indexapi.Frontier) // synchronous, after a verified historical read
	node        *sn.BlockChain
	pos         *planPOS
	base        chainview.Point
	chains      []chainview.Activation
	live        *indexer.PlanAccounts
	replayWait  time.Duration
	incomplete  bool
}

func planNativeStart(t *testing.T, pos *planPOS, owner [32]byte, semi *txscript.PlanM, configID [32]byte) *planNativeHost {
	t.Helper()
	params := chaincfg.RegressionNetParams
	n := &planNativeHost{configID: configID, semi: semi, poolOwner: owner, pos: pos, base: chainview.Point{Hash: *params.GenesisHash}, chains: []chainview.Activation{
		{Chain: uint32(envelope.Regtest), Start: 1}, {Chain: accounteth.Chain, Start: 1}}}
	n.blockDir = filepath.Join(t.TempDir(), "blocks")
	db, err := database.Create("ffldb", n.blockDir, params.Net)
	planOK(t, err)
	n.openPlanNode(t, db)
	return n
}

func (n *planNativeHost) openPlanNode(t *testing.T, db database.DB) {
	t.Helper()
	n.closeDB = sync.OnceFunc(func() { planOK(t, db.Close()) })
	t.Cleanup(n.closeDB)
	params, pos := chaincfg.RegressionNetParams, n.pos
	cfg := sn.Config{DB: db, ChainParams: &params, TimeSource: sn.NewMedianTime(), SigCache: txscript.NewSigCache(64)}
	if pos != nil {
		if pos.seq == nil {
			pos.bind(t, &params)
		}
		cfg.AssetIndexReadiness = pos
		if pos.market != nil {
			pos.market.configure(t, &cfg)
		}
	}
	cfg.XAPPlan = &sn.PlanSource{ConfigID: n.configID, Chains: n.chains, Current: n.ready, PoolOwner: n.poolOwner,
		FeeCut: func(ctx context.Context, head indexapi.Frontier, q indexapi.ExternalCut) (indexapi.CutFacts, error) {
			if n.live == nil {
				return indexapi.CutFacts{}, chainview.ErrNotReady
			}
			return n.live.NativeFeeCut(ctx, head, q)
		},
		HistoricalFeeCut: func(ctx context.Context, btc, eth indexapi.Frontier, q indexapi.ExternalCut) (indexapi.CutFacts, error) {
			if n.live == nil {
				return indexapi.CutFacts{}, chainview.ErrNotReady
			}
			facts, err := n.live.HistoricalFeeCut(ctx, btc, eth, q)
			if err == nil && n.afterCut != nil {
				n.afterCut(ctx, eth)
			}
			return facts, err
		},
		Previous: func(parent chainview.Point, head indexapi.Frontier, id wire.OutPoint) (txscript.NativeXAPPrevout, indexapi.PlanReceipt, error) {
			if n.live == nil {
				return txscript.NativeXAPPrevout{}, indexapi.PlanReceipt{}, chainview.ErrNotReady
			}
			return n.live.NativePrevious(parent, head, id)
		},
		Origin: func() (chainview.Point, indexapi.Frontier, error) {
			if n.live == nil {
				return chainview.Point{}, indexapi.Frontier{}, chainview.ErrNotReady
			}
			return n.live.BTCOrigin()
		},
		ETHOrigin: func() (chainview.Point, indexapi.Frontier, error) {
			if n.live == nil {
				return chainview.Point{}, indexapi.Frontier{}, chainview.ErrNotReady
			}
			return n.live.ETHOrigin()
		},
		Export: func(ctx context.Context, chain uint32, id string) (indexapi.ExportSource, error) {
			n.sourceReads.Add(1)
			if n.live == nil {
				return indexapi.ExportSource{}, chainview.ErrNotReady
			}
			return n.live.PlanExport(ctx, chain, id)
		}}
	if n.semi != nil {
		cfg.XAPPlan.M = n.semi
		cfg.XAPPlan.Registered = func(parent chainview.Point, head indexapi.Frontier, name wire.AssetName) (txscript.NativeXAPRegisteredAsset, error) {
			if n.live == nil {
				return txscript.NativeXAPRegisteredAsset{}, chainview.ErrNotReady
			}
			return n.live.NativeRegistered(parent, head, name)
		}
		if n.node != nil {
			mismatch := *cfg.XAPPlan
			mismatch.PoolOwner[0] ^= 1
			wrong := cfg
			wrong.XAPPlan = &mismatch
			if _, err := sn.New(&wrong); !errors.Is(err, sn.ErrDevXAPCombinedDisabled) {
				t.Fatalf("wrong native instance was not rejected at open: %v", err)
			}
		}
	}
	node, err := sn.New(&cfg)
	planOK(t, err)
	n.node = node
	if pos != nil && pos.key != nil {
		n.pool = planSatPool(n.node)
	}
}

// Stop the account service before closing its native archive. Retain
// the independently advanced miner schedule, never the UTXO cache.
func (r *planChainRun) reopenNative(t *testing.T) {
	t.Helper()
	n := r.native
	parent := n.tip()
	if n.pool != nil && n.pool.Count() != 0 {
		t.Fatal("expected an empty pool before closing the native node")
	}
	r.stop()
	n.live = nil
	planOK(t, n.node.FlushUtxoCache(sn.FlushRequired))
	n.closeDB()
	db, err := database.Open("ffldb", n.blockDir, chaincfg.RegressionNetParams.Net)
	planOK(t, err)
	n.openPlanNode(t, db)
	if n.tip() != parent {
		t.Fatal("reopened native archive has a different parent")
	}
	r.start(t)
	t.Logf("reopened native ffldb and rebuilt the transaction pool at %d", parent.Height)
}

func (n *planNativeHost) ready() (chainview.View, error) {
	if n.live == nil {
		return chainview.View{}, chainview.ErrNotReady
	}
	v, err := n.live.CurrentNative()
	if err == nil && n.incomplete {
		v.Hosts[1].Complete = false
	}
	return v, err
}

func (n *planNativeHost) tip() chainview.Point {
	b := n.node.BestSnapshot()
	return chainview.Point{Height: uint64(b.Height), Hash: b.Hash}
}

func (n *planNativeHost) history(t *testing.T) *chainview.History {
	t.Helper()

	h, err := chainreader.ReadPlanPrefix(t.Context(), n.node, n.base, n.tip(), n.chains, nil)
	planOK(t, err)
	return h
}

func (n *planNativeHost) confirm(t *testing.T, p *state.ETHLedger, more ...*wire.MsgTx) {
	t.Helper()
	msg := n.candidate(t, p, more...)
	n.accept(t, p, msg)
}

func (n *planNativeHost) accept(t *testing.T, p *state.ETHLedger, msg *wire.MsgBlock) {
	t.Helper()
	height := n.node.BestSnapshot().Height + 1
	active := n.node.ChainParams().POSV2Active(height)
	n.incomplete = true
	if !errors.Is(n.node.CheckPlanCandidate(msg), chainview.ErrNotReady) {
		t.Fatal("incomplete ETH ledger allowed a candidate")
	}
	if active {
		n.refuseApproval(t, msg, func(err error) bool { return errors.Is(err, chainview.ErrNotReady) })
	}
	n.incomplete = false
	planOK(t, n.node.CheckPlanCandidate(msg))
	if active {
		n.approve(t, msg, height)
	} else {
		block := btcutil.NewBlock(msg)
		block.SetHeight(height)
		main, orphan, err := n.node.ProcessBlock(block, sn.BFNone)
		planOK(t, err)
		if !main || orphan || n.tip().Hash != *block.Hash() {
			t.Fatal("native block not accepted")
		}
	}
	n.advanceSorter(t, height)
	if _, err := p.NativeView(t.Context()); !errors.Is(err, state.ErrViewChanged) {
		t.Fatalf("old native parent accepted: %v", err)
	}
}

func (n *planNativeHost) candidate(t *testing.T, p *state.ETHLedger, more ...*wire.MsgTx) *wire.MsgBlock {
	t.Helper()
	return n.candidateFee(t, p, 0, more...)
}

func (n *planNativeHost) candidateFee(t *testing.T, p *state.ETHLedger, fee int64, more ...*wire.MsgTx) *wire.MsgBlock {
	t.Helper()
	pt := n.node.BestSnapshot()
	height := pt.Height + 1
	pinned, err := p.NativeView(t.Context())
	planOK(t, err)
	current, err := n.ready()
	planOK(t, err)
	if pinned.Parent != current.Parent || !slices.Equal(pinned.Hosts, current.Hosts) {
		t.Fatal("candidate and account views differ")
	}
	out, err := n.node.PlanOutput(pt.Hash, height)
	planOK(t, err)
	if out == nil {
		t.Fatal("missing active height commitment")
	}
	reward, signature := []byte{txscript.OP_TRUE}, []byte("XAP")
	if n.pos != nil {
		reward, signature = n.pos.coinbase(t, height)
	}
	script, err := txscript.NewScriptBuilder().AddInt64(int64(height)).AddInt64(0).AddData(signature).Script()
	planOK(t, err)
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, script, nil))
	tx.AddTxOut(wire.NewTxOut(sn.CalcBlockSubsidy(height, n.node.ChainParams())+fee, nil, reward))
	tx.AddTxOut(out)
	txs := append([]*wire.MsgTx{tx}, more...)
	leaves := make([]*btcutil.Tx, len(txs))
	for j, member := range txs {
		leaves[j] = btcutil.NewTx(member)
	}
	if n.pos != nil && n.pos.market != nil && n.node.ChainParams().POSV2Active(height) {
		n.pos.market.commit(t, n, leaves, height)
	}
	if n.node.ChainParams().POSV2Active(height) || slices.ContainsFunc(more, (*wire.MsgTx).HasWitness) {
		mining.AddWitnessCommitment(leaves[0], leaves)
	}
	header := wire.BlockHeader{Version: 4, PrevBlock: pt.Hash, MerkleRoot: sn.CalcMerkleRoot(leaves, false), Bits: n.node.ChainParams().PowLimitBits,
		Timestamp: pt.MedianTime.Add(time.Second)}
	target := sn.CompactToBig(header.Bits)
	for {
		id := header.BlockHash()
		if sn.HashToBig(&id).Cmp(target) <= 0 {
			break
		}
		header.Nonce++
	}
	return &wire.MsgBlock{Header: header, Transactions: txs}
}

type planChainRun struct {
	f         *btcRegFixture
	g         *planGethHost
	native    *planNativeHost
	x         envelope.Context
	id, dir   string
	verifier  account.MVerifier
	baskets   *txcore.SemiVerifiers
	cVerifier *txcore.CVerifier
	c         *xap.IndexClient
	endpoint  string
	spend     acctSpend
	stop      func()
}

func (r *planChainRun) replay(t *testing.T) *state.ETHLedger {
	t.Helper()
	start, reads := time.Now(), r.g.reads.Load()
	next := 40 * time.Second
	report := func(s indexapi.AccountStatus) {
		if elapsed := time.Since(start); elapsed >= next {
			activity := "direct Geth"
			if r.g.endpoint != r.g.url {
				activity = fmt.Sprintf("Geth proxy calls=%d", r.g.reads.Load()-reads)
			}
			t.Logf("replay S%d elapsed=%v last BTC=%d reason=%s %s", r.native.tip().Height, elapsed, s.Head.Height, s.Reason, activity)
			next += 40 * time.Second
		}
	}
	status := watchLiveReady(t, r.f, r.c, report)
	s, err := r.native.live.Read(t.Context())
	planOK(t, err)
	if elapsed := time.Since(start); elapsed >= 40*time.Second {
		t.Logf("replay S%d ready BTC=%d elapsed=%v", r.native.tip().Height, status.Head.Height, elapsed)
	}
	return s.ETH
}

func planChainGas(t *testing.T, v account.MVerifier) *planChainRun {
	t.Helper()
	return planGasBatches(t, v, 1)
}

func planGasBatches(t *testing.T, v account.MVerifier, batches int64) *planChainRun {
	t.Helper()
	return planFunded(t, v, batches, nil)
}

func planFunded(t *testing.T, v account.MVerifier, batches int64, pos *planPOS) *planChainRun {
	t.Helper()
	return planFundedOwner(t, v, batches, pos, "")
}

func planFundedOwner(t *testing.T, v account.MVerifier, batches int64, pos *planPOS, owner string) *planChainRun {
	t.Helper()
	return planWithNative(t, v, batches, pos, owner, nil)
}

func planWithNative(t *testing.T, v account.MVerifier, batches int64, pos *planPOS, owner string, verifiers *txcore.SemiVerifiers) *planChainRun {
	t.Helper()
	return planBaskets(t, v, batches, pos, owner, verifiers, nil, nil)
}

func planBaskets(t *testing.T, v account.MVerifier, batches int64, pos *planPOS, owner string, verifiers, baskets *txcore.SemiVerifiers, cv *txcore.CVerifier, full ...txscript.PlanFull) *planChainRun {
	t.Helper()
	return planBasketsWithin(t, 0, v, batches, pos, owner, verifiers, baskets, cv, full...)
}

func planBasketsWithin(t *testing.T, budget time.Duration, v account.MVerifier, batches int64, pos *planPOS, owner string, verifiers, baskets *txcore.SemiVerifiers, cv *txcore.CVerifier, full ...txscript.PlanFull) *planChainRun {
	t.Helper()
	ctx := t.Context()
	f := newBTCRegFixture(t)
	f.indexTimeout = budget / indexWaitFactor
	g := planEthStart(t, f.host)
	if owner == "" {
		owner = f.addr
	}
	lock := acctScript(t, owner, &btc.RegressionNetParams)

	universe, err := envelope.NetworkUniverse(envelope.Regtest)
	planOK(t, err)
	x := envelope.Context{Universe: universe, Chain: uint32(envelope.Regtest)}
	spend := acctSpend{prev: f.prev, vout: f.vout}
	gas := liveGasReg(t, f, x)
	gas.Definition.MintAmount = new(big.Int).Quo(gas.Definition.Supply, big.NewInt(batches))
	reg, err := xap.SignBTCAccount(ctx, f.host, &btc.RegressionNetParams, x, acctReq(spend,
		accountbtc.Instruction{Operation: envelope.Deploy, Gas: &gas, GasFee: new(big.Int)}))
	planOK(t, err)
	var profile *txscript.PlanM
	if verifiers != nil {
		profile, err = txscript.NewPlanM(account.Rules{Bitcoin: x, GasTxID: reg.HostTxID(), GasPrecision: acctGasPrec, TickerRule: asset.TickerRule{Version: 1, Height: 102}},
			map[byte]uint32{0: x.Chain, 1: uint32(envelope.SatoshiNet)<<8 | uint32(envelope.Regtest), 2: accounteth.Chain}, verifiers)
		planOK(t, err)
	}
	if profile != nil && (v != nil || baskets != nil) {
		cfg, rules := planAccountConfig(x, reg.HostTxID(), g.network.Genesis, v, profile)
		if baskets != nil {
			planOK(t, rules.UseBaskets(baskets))
			rules.NativeM, rules.NativeSlot = true, profile.Slot()
		}
		if cv != nil {
			planOK(t, rules.UseC(*cv))
		}
		profile, err = profile.WithAccounts(indexapi.AccountStatus{HostQuery: indexapi.HostQuery{Chain: cfg.Chain, Genesis: cfg.Genesis}, StartHeight: cfg.ActivationHeight, MaxActionBytes: 10000, Rules: rules})
		planOK(t, err)
	}
	if len(full) > 1 || len(full) == 1 && profile == nil {
		t.Fatal("expected one local F profile with its native registry")
	}
	if len(full) == 1 {
		profile, err = profile.WithFull(full[0])
		planOK(t, err)
	}
	cfg, rules := planAccountConfig(x, reg.HostTxID(), g.network.Genesis, nil, nil)
	manifest, err := (indexapi.AccountStatus{HostQuery: indexapi.HostQuery{Chain: cfg.Chain, Genesis: cfg.Genesis}, StartHeight: cfg.ActivationHeight, MaxActionBytes: 10000, Rules: rules}).AccountManifest()
	planOK(t, err)
	native := planNativeStart(t, pos, sha256.Sum256(lock), profile, sha256.Sum256(append(manifest, g.network.Genesis...)))
	r := &planChainRun{f: f, g: g, native: native, x: x, id: reg.HostTxID(), dir: t.TempDir(), verifier: v, baskets: baskets, cVerifier: cv}
	r.start(t)
	c := r.c
	d := sendAcct(t, f, c, reg, 103)
	checkAcctFee(t, d, new(big.Int), true)
	acctBlocks(t, f, 5)
	acctReady(t, f, c, 108)
	nonce := liveMintNonce(t)
	mintGas := accountbtc.Instruction{Operation: envelope.Mint, Ticker: "gas", Nonce: &nonce, GasFee: new(big.Int),
		Outputs: []accountbtc.Output{{Vout: 0, Assets: []txcore.TieredPublicAsset{{
			Ticker: "gas", Precision: acctGasPrec, Amount: gas.Definition.MintAmount}}}}}
	mt, err := c.SignBTCAccount(ctx, f.host, &btc.RegressionNetParams, x, acctReq(acctChange(t, f, reg), mintGas, []string{f.addr}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, mt, 109), new(big.Int), true)
	acctBlocks(t, f, 6)
	acctReady(t, f, c, 115)
	r.spend = acctChange(t, f, mt)
	return r
}

// A zero-value withdrawal seals one dev block without txpool notifications
// that can otherwise produce extra blocks across an exact maturity cut.
func (r *planChainRun) sealThrough(t *testing.T, target uint64) chainview.Point {
	t.Helper()
	type block struct {
		Number           hexutil.Uint64
		Hash, ParentHash eth.Hash
		Transactions     []eth.Hash
		Withdrawals      []*types.Withdrawal
	}
	latest := func() block {
		t.Helper()
		var b block
		regtestRPC(t, r.g.url, "eth_getBlockByNumber", []any{"latest", false}, false, &b)
		if b.Hash == (eth.Hash{}) || b.Transactions == nil {
			t.Fatal("missing canonical Geth block or transaction list")
		}
		return b
	}
	head := latest()
	if uint64(head.Number) > target {
		t.Fatalf("Geth already at %d %s, past target %d", head.Number, head.Hash, target)
	}
	for uint64(head.Number) < target {
		w := types.Withdrawal{Index: uint64(head.Number) + 1, Address: r.g.payer}
		var ignored any
		regtestRPC(t, r.g.url, "dev_addWithdrawal", []any{w}, false, &ignored)
		deadline := time.Now().Add(30 * time.Second)
		next := latest()
		for next.Hash == head.Hash && next.Number == head.Number {
			if time.Now().After(deadline) {
				t.Fatalf("Geth did not seal marker %d after %d %s", w.Index, head.Number, head.Hash)
			}
			select {
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			case <-time.After(10 * time.Millisecond):
			}
			next = latest()
		}
		if uint64(next.Number) != w.Index || next.ParentHash != head.Hash || next.Hash == head.Hash {
			t.Fatalf("expected Geth child of %d %s, got %d %s parent %s",
				head.Number, head.Hash, next.Number, next.Hash, next.ParentHash)
		}
		if len(next.Transactions) != 0 || len(next.Withdrawals) != 1 || next.Withdrawals[0] == nil || *next.Withdrawals[0] != w {
			t.Fatalf("ETH %d %s: expected only zero-value marker %+v, got %d transactions and %d withdrawals",
				next.Number, next.Hash, w, len(next.Transactions), len(next.Withdrawals))
		}
		head = next
	}
	return chainview.Point{Height: target, Hash: head.Hash}
}

func (r *planChainRun) ethThrough(t *testing.T, target uint64) {
	t.Helper()
	want := r.sealThrough(t, target)
	liveReady(t, r.f, r.c)
	view, err := r.native.ready()
	planOK(t, err)
	_, err = view.Ready(r.native.chains, r.native.tip())
	planOK(t, err)
	if len(view.Hosts) != 2 || view.Hosts[1].Chain != accounteth.Chain || view.Hosts[1].Applied != want {
		t.Fatalf("expected indexed ETH %d %s, got %+v", target, want.Hash, view.Hosts)
	}
}

// The short fork fixture needs real self-transfers to advance the payer nonce.
func (r *planChainRun) ethSelfThrough(t *testing.T, target uint64) {
	t.Helper()
	g := r.g
	var next string
	regtestRPC(t, g.url, "eth_getTransactionCount", []any{g.payer.Hex(), "pending"}, false, &next)
	nonce, err := ethraw.Quantity(next)
	planOK(t, err)
	var blockNumber string
	regtestRPC(t, g.url, "eth_blockNumber", []any{}, false, &blockNumber)
	h, err := ethraw.Quantity(blockNumber)
	planOK(t, err)
	if h > target {
		t.Fatal("passed required ETH observation")
	}
	for h < target {
		tx := types.NewTx(&types.DynamicFeeTx{ChainID: g.network.ChainID, Nonce: nonce, To: &g.payer, Value: new(big.Int),
			Gas: 21000, GasTipCap: big.NewInt(1000000000), GasFeeCap: big.NewInt(5000000000)})
		signed, err := r.f.host.SignEthereumIntent(t.Context(), tx, big.NewInt(105000000000000))
		planOK(t, err)
		if got := g.send(t, signed); got != h+1 {
			t.Fatalf("Geth height %d, want %d", got, h+1)
		}
		nonce++
		h++
	}
	liveReady(t, r.f, r.c)
}

func TestAccountPlanChain(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	f, g, native, x, c := r.f, r.g, r.native, r.x, r.c
	ex := envelope.Context{Universe: x.Universe, Chain: accounteth.Chain}
	terms := acctTerms("xapethdev", 100)
	terms.SelfMint = false
	terms.MintChain = accounteth.Chain
	// Geth starts at block 1. Give this deployment a single legal
	// inclusion block so both ends of the signed window are observable.
	terms.MintWindow, terms.MintStart, terms.MintEnd = true, 130, 130
	dep, err := c.SignBTCAccount(ctx, f.host, &btc.RegressionNetParams, x, acctReq(r.spend,
		accountbtc.Instruction{Operation: envelope.Deploy, GasFee: acctGas(10000), Terms: &terms}))
	planOK(t, err)
	deployed := sendAcct(t, f, c, dep, 116)
	checkAcctFee(t, deployed, acctGas(10000), true)
	if deployed.Result.Registration == nil || deployed.Result.Registration.Terms.MintChain != ex.Chain {
		t.Fatal("ETH deployment lost")
	}

	acctBlocks(t, f, 5)
	acctReady(t, f, c, 121)
	p := r.replay(t)
	native.confirm(t, p)
	h := native.history(t)
	if _, yes, err := h.MintStart(x.Chain, ex.Chain, 116); err != nil || yes {
		t.Fatalf("early BTC maturity %v %v", yes, err)
	}
	liveReady(t, f, c)
	deployCut := indexapi.ExternalCut{Chain: x.Chain, Native: h.Head(),
		Block: indexapi.TransactionBlock{Height: 116, Hash: deployed.Block.Hash}}
	early, err := c.ExternalPosition(ctx, deployCut)
	planOK(t, err)
	if early.Mature || !early.Seen || !early.Covered || early.Bitcoin.Tip() != 121 || early.Bitcoin.Boundary() != 127 ||
		early.BlockFees.Cmp(acctGas(10000)) != 0 || early.Collected.Cmp(early.BlockFees) != 0 {
		t.Fatal("incorrect BTC deployment facts at the fifth successor")
	}
	if _, _, err := c.ETHMintStart(ctx, terms.Ticker); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("ETH opening before a mature observation: %v", err)
	}
	if _, err := c.ETHMintBatch(ctx, terms.Ticker); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("batch before a mature BTC observation: %v", err)
	}
	if _, _, err := c.ETHMintStart(ctx, "gas"); !errors.Is(err, indexapi.ErrUnsupported) {
		t.Fatalf("GAS should stay a BTC mint: %v", err)
	}
	acctBlocks(t, f, 1)
	acctReady(t, f, c, 122)
	checkFeeRange(t, c, indexapi.FeeRangeRequest{Chain: x.Chain, From: 116, To: 116}, acctGas(10000).Int64(), 0)
	earlier, err := c.ExternalPosition(ctx, deployCut)
	planOK(t, err)
	if earlier.Mature || earlier.Bitcoin != early.Bitcoin || earlier.Heads.Bitcoin.Height != 122 {
		t.Fatal("a new live fee frontier changed an earlier native observation")
	}
	p = r.replay(t)
	native.confirm(t, p)
	h = native.history(t)
	open, yes, err := h.MintStart(x.Chain, ex.Chain, 116)
	planOK(t, err)
	w, err := h.At(ex.Chain, h.Head())
	planOK(t, err)
	if !yes || open != w.Tip()+129 || w.Covers(open-1) || !w.Covers(open-2) {
		t.Fatal("incorrect ETH boundary or early certification")
	}
	t.Logf("BTC deployment 116, native observations 121 and 122, ETH T=%d E=%d first eligible=%d", w.Tip(), w.Boundary(), open)
	p = r.replay(t)
	deployCut.Native = h.Head()
	ready, err := c.ExternalPosition(ctx, deployCut)
	planOK(t, err)
	first, err := ready.Ethereum.FirstSpend()
	planOK(t, err)
	if !ready.Mature || ready.Bitcoin.Tip() != 122 || ready.Bitcoin.Boundary() != 128 ||
		ready.Ethereum != w || first != open {
		t.Fatal("SDK windows do not match canonical deployment maturity or ETH opening")
	}
	for _, observation := range []xap.ExternalPosition{earlier, ready} {
		status, err := c.ExternalEvent(ctx, x.Chain, deployed.TxID, observation.Native)
		planOK(t, err)
		if status.Confirmations != 7 || status.Successors != observation.Bitcoin.Tip()-116 ||
			status.TxID != deployed.TxID || status.Block != observation.Block || status.Position != deployed.Position ||
			!status.Result.Accepted() || status.Operation != envelope.Deploy || status.Mature != observation.Mature ||
			status.Heads != ready.Heads || status.Native != observation.Native || status.Result.Fee.Cmp(acctGas(10000)) != 0 {
			t.Fatal("BTC event used live confirmations instead of native observation")
		}
	}
	checkNativePages(t, r, deployCut)
	wrong := deployCut
	wrong.Native.Hash = early.Native.Hash
	if _, err := c.ExternalPosition(ctx, wrong); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("wrong native block accepted: %v", err)
	}
	wrong = deployCut
	wrong.Native.Height++
	if _, err := c.ExternalPosition(ctx, wrong); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("unconfirmed native block was available: %v", err)
	}
	op := accounteth.Instruction{Operation: envelope.Mint, GasFee: acctGas(105),
		Assets: []txcore.TieredPublicAsset{{Ticker: terms.Ticker, Amount: terms.MintAmount, Precision: terms.Precision}}}
	budget := xap.EthereumFeeBudget{GasLimit: 120000, MaxPriorityFeePerGas: big.NewInt(1000000000),
		MaxFeePerGas: big.NewInt(5000000000), MaxFeeWei: big.NewInt(600000000000000)}
	preview, err := c.PreviewETH(ctx, op, g.payer, g.payer)
	planOK(t, err)
	if preview.Result.FeeFailure != "insufficient spendable T GAS" || preview.Result.Fee.Sign() != 0 {
		t.Fatalf("unexpected local fee result %+v", preview.Result)
	}
	if signed, err := f.host.SignETHAccount(ctx, c, g.network, ex, g.payer, op, budget); err == nil || signed != nil {
		t.Fatal("SDK signed without local T GAS")
	}
	// A valid host signature alone cannot create XAP funds. Use the host
	// signer to submit the deliberately unfunded XAP request on this dev chain.
	data, err := accounteth.Encode(ex, op, acctMaxData)
	planOK(t, err)
	unsigned := types.NewTx(&types.DynamicFeeTx{ChainID: g.network.ChainID, To: &g.payer, Value: new(big.Int), Data: data,
		Gas: budget.GasLimit, GasTipCap: budget.MaxPriorityFeePerGas, GasFeeCap: budget.MaxFeePerGas})
	raw, err := f.host.SignEthereumIntent(ctx, unsigned, budget.MaxFeeWei)
	planOK(t, err)
	g.offline.Store(true)
	if out, err := c.BroadcastETHAccount(ctx, g.network, raw); !errors.Is(err, indexapi.ErrNotReady) || out.Result != "" {
		t.Fatalf("ETH relay during Geth outage: %+v %v", out, err)
	}
	g.offline.Store(false)
	liveReady(t, f, c)
	result, err := c.BroadcastETHAccount(ctx, g.network, raw)
	planOK(t, err)
	if result.Result != "submitted" || "0x"+result.HostTxID != raw.HostTxID() || result.Chain != ex.Chain || result.Genesis != g.network.Genesis {
		t.Fatal("wrong ETH mint submission response")
	}
	g.offline.Store(true)
	at := g.receipt(t, raw.HostTxID())
	status, err := c.AccountStatus(ctx)
	planOK(t, err)
	if status.Ready || status.Fees != nil || status.Reason != "indexing_or_reorganizing" {
		t.Fatalf("BTC still available while Geth unavailable: %+v", status)
	}
	if _, err := c.FeeRange(ctx, indexapi.FeeRangeRequest{Chain: x.Chain, From: 116, To: 116}); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("BTC fees remained available: %v", err)
	}
	if _, err := native.node.PlanOutput(native.node.BestSnapshot().Hash, int32(native.tip().Height)+1); !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("candidate allowed without Geth: %v", err)
	}
	if _, err := c.ETHBalance(ctx, g.payer, terms.Ticker); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("stale HTTP view: %v", err)
	}
	if _, err := p.NativeView(ctx); err == nil {
		t.Fatal("old Ethereum view remained available")
	}
	g.offline.Store(false)
	t.Log("Geth read interruption withheld BTC fees, ETH balances and native candidates")
	for pass := 0; pass < 2; pass++ {
		if pass == 1 {
			r.stop()
			planOK(t, g.source.Close())
			g.open(t)
			r.start(t)
			c = r.c
		}
		p = r.replay(t)
		fees := indexapi.FeeRangeRequest{Chain: ex.Chain, From: at, To: at}
		ethView := checkFeeRange(t, c, fees, 0, 0)
		if len(ethView.Chains) != 2 || ethView.Chains[1].Live.Height != int64(at) || ethView.Chains[1].Mature.Height != -1 {
			t.Fatal("ETH fee view does not reflect canonical Geth history")
		}
		fees.Scope = indexapi.Stable
		if _, err := c.FeeRange(ctx, fees); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("premature ETH fee window: %v", err)
		}
		ev, err := c.ETHEvent(ctx, result.HostTxID)
		planOK(t, err)
		observed, err := c.ETHTransaction(ctx, result.HostTxID)
		planOK(t, err)
		if observed.Host.State != "mined" || observed.Event == nil || observed.Event.TxID != ev.TxID ||
			observed.Event.Height != at || !slices.Equal(observed.Host.Original, raw.Bytes()) {
			t.Fatal("ETH submission, receipt and indexed original disagree")
		}
		if ev.Height != at || ev.Invalid != "" || ev.Result.FeeFailure != preview.Result.FeeFailure ||
			ev.Result.Registration != nil || len(ev.Result.Changes) != 0 || ev.Result.Fee.Sign() != 0 {
			t.Fatalf("ETH action result %+v", ev)
		}
		address, err := c.ETHHistory(ctx, g.payer, nil, 1)
		planOK(t, err)
		if address.Heads != observed.Heads || address.Next != nil || len(address.Events) != 1 ||
			address.Events[0].TxID != ev.TxID || address.Events[0].Result.FeeFailure != preview.Result.FeeFailure {
			t.Fatal("address recovery lost the unfunded mint or returned an inconsistent receipt")
		}
		// The token statement shows the signed quantity, the GAS statement
		// shows only the attempted fee. Neither has a credit or a charge.
		for ticker, id := range map[string]string{terms.Ticker: deployed.TxID, "gas": r.id} {
			page, err := c.ETHTHistory(ctx, g.payer, ticker, nil, 1)
			planOK(t, err)
			if page.Heads != observed.Heads || len(page.Rows) != 1 || page.Next != nil || page.DeployID != id ||
				page.Balance == nil || page.Balance.DeployID != id || page.Balance.Ticker != ticker ||
				page.Balance.Spendable.Sign() != 0 || page.Balance.Immature.Sign() != 0 {
				t.Fatal("unfunded mint changed the ETH statement")
			}
			row := page.Rows[0]
			if row.Accepted || row.TxID != ev.TxID || row.Operation != envelope.Mint || row.Block != *observed.Host.Block ||
				row.GasFee.Cmp(op.GasFee) != 0 || row.Minimum.Cmp(acctGas(105)) != 0 || row.FeeFailure != preview.Result.FeeFailure ||
				row.MatureAt != 0 || row.Sent.Sign() != 0 || row.Received.Sign() != 0 || row.Fee.Sign() != 0 ||
				ticker == "gas" && row.Requested != nil || ticker != "gas" && (row.Requested == nil ||
				row.Requested.Cmp(terms.MintAmount) != 0 || row.Precision != terms.Precision) {
				t.Fatal("ETH statement confused requested issuance, authorization and settlement")
			}
		}
		if p, err := c.ETHTHistory(ctx, g.payer, "absent", nil, 1); !errors.Is(err, indexapi.ErrNotFound) || p.Balance != nil {
			t.Fatalf("unknown ETH statement returned zero balance: %v", err)
		}
		batches, err := c.AccountMints(ctx, terms.Ticker, nil, 1)
		planOK(t, err)
		if batches.Chain != ex.Chain || batches.Heads != observed.Heads || batches.Supply.Asset.TxID != deployed.TxID ||
			batches.Supply.Asset.Issued.Sign() != 0 || len(batches.Rows) != 0 || batches.Next != nil {
			t.Fatal("unfunded EIP-1559 inclusion became an issued ETH batch")
		}
		if _, err := c.ETHBalance(ctx, g.payer, "absent"); !errors.Is(err, indexapi.ErrNotFound) {
			t.Fatalf("unknown deployment: %v", err)
		}
		a, err := c.ETHBalance(ctx, g.payer, terms.Ticker)
		planOK(t, err)
		mature, pending, err := p.FeeTotals(ctx)
		planOK(t, err)
		if a.Spendable.Sign() != 0 || a.Immature.Sign() != 0 || mature.Sign() != 0 || pending.Sign() != 0 {
			t.Fatal("replayed unbacked value")
		}
	}
	native.confirm(t, p)
	if after, ok, err := native.history(t).MintStart(x.Chain, ex.Chain, 116); err != nil || !ok || after != open {
		t.Fatal("later observation shifted opening")
	}
	t.Log("original EIP-1559 transaction, receipt, ordinary prestate, unfunded fee rejection and cold replay agree")
	liveReady(t, f, c)
	if at+128 != open {
		t.Fatalf("unexpected ETH action height %d or opening %d", at, open)
	}
	fees := indexapi.FeeRangeRequest{Chain: ex.Chain, From: at, To: at}
	original := checkFeeRange(t, c, fees, 0, 0)
	ethCut := indexapi.ExternalCut{Chain: ex.Chain, Native: deployCut.Native,
		Block: indexapi.TransactionBlock{Height: at, Hash: original.Chains[1].Live.Hash}}
	var oldEnd indexapi.ExternalCut
	for _, height := range []uint64{open - 2, open - 1, open} {
		r.ethThrough(t, height)
		start, heads, err := c.ETHMintStart(ctx, terms.Ticker)
		planOK(t, err)
		if start != open || heads.Ethereum.Height != height || heads.Native != native.tip() {
			t.Fatalf("SDK mint boundary %d at %+v", start, heads)
		}
		quote, err := c.ETHMintBatch(ctx, terms.Ticker)
		switch height + 1 {
		case open - 1:
			if !errors.Is(err, indexapi.ErrNotReady) || quote.Amount != nil {
				t.Fatalf("early ETH batch at %d: %v", height+1, err)
			}
		case open:
			planOK(t, err)
			if quote.Heads != heads || quote.Opening != open || quote.Height != open || quote.Asset.TxID != dep.HostTxID() ||
				quote.Asset.Issuer != deployed.FeePayer || quote.Amount.Cmp(terms.MintAmount) != 0 ||
				quote.Asset.Issued.Sign() != 0 || quote.Minimum.Cmp(acctGas(105)) != 0 {
				t.Fatal("ETH batch differs from signed BTC terms or fee schedule")
			}
			eligible, err := c.PreviewETH(ctx, op, g.payer, g.payer)
			planOK(t, err)
			if eligible.Heads != heads || eligible.Result.FeeFailure != "insufficient spendable T GAS" ||
				eligible.Result.Minimum.Cmp(quote.Minimum) != 0 || eligible.Result.Accepted() {
				t.Fatal("a valid issuance window must not supply the ETH payer's GAS")
			}
		case open + 1:
			if err == nil || err.Error() != "outside mint height window" || quote.Amount != nil {
				t.Fatalf("closed ETH batch at %d: %v", height+1, err)
			}
		}
		pinned := fees
		pinned.ExpectedView = &original
		if _, err := c.FeeRange(ctx, pinned); !errors.Is(err, indexapi.ErrChanged) {
			t.Fatalf("ETH fee query accepted a stale Geth height: %v", err)
		}
		view := checkFeeRange(t, c, fees, 0, 0)
		cut := int64(height) - 128
		if cut < 1 {
			cut = -1
		}
		if view.Chains[1].Mature.Height != cut || view.Chains[1].Live.Hash != indexapi.Hex(heads.Ethereum.Hash) {
			t.Fatalf("unexpected ETH fee maturity at %d: %+v", height, view)
		}
		stable := fees
		stable.Scope = indexapi.Stable
		if height < open {
			if _, err := c.FeeRange(ctx, stable); !errors.Is(err, indexapi.ErrNotReady) {
				t.Fatalf("ETH height %d exposed premature fee: %v", height, err)
			}
		} else {
			checkFeeRange(t, c, stable, 0, 0)
		}
		end := indexapi.ExternalCut{Chain: ex.Chain, Native: deployCut.Native, Block: indexapi.TransactionBlock{Height: height}}
		pos, err := c.ExternalPosition(ctx, end)
		planOK(t, err)
		if pos.Seen || pos.Mature || pos.Covered != (height < open-1) || pos.Ethereum != w ||
			pos.Block.Hash != view.Chains[1].Live.Hash || pos.Collected.Sign() != 0 {
			t.Fatalf("incorrect strict coverage at ETH %d for historical E=%d", height, open-1)
		}
		end.Block = pos.Block
		oldEnd = end
		t.Logf("Geth head %d, first mint height %d, mature fee frontier %d", height, start, cut)
	}
	observed, err := c.ExternalPosition(ctx, ethCut)
	planOK(t, err)
	if observed.Mature || observed.Seen || observed.Ethereum.Tip() != 1 || observed.BlockFees.Sign() != 0 {
		t.Fatal("live Geth maturity leaked into the pre-inclusion observation")
	}
	native.confirm(t, r.replay(t))
	liveReady(t, f, c)
	ethCut.Native = native.tip()
	mature, err := c.ExternalPosition(ctx, ethCut)
	planOK(t, err)
	if !mature.Mature || !mature.Seen || mature.Ethereum.Tip() != open || mature.Ethereum.Boundary() != open+128 ||
		mature.Collected.Sign() != 0 {
		t.Fatal("ETH source was not mature at exactly 128 successors or charged an unfunded fee")
	}
	if start, _, err := c.ETHMintStart(ctx, terms.Ticker); err != nil || start != open {
		t.Fatalf("a later native block shifted the original mint opening: %d %v", start, err)
	}
	for _, observation := range []xap.ExternalPosition{observed, mature} {
		status, err := c.ExternalEvent(ctx, ex.Chain, raw.HostTxID(), observation.Native)
		planOK(t, err)
		pool, err := c.FeePoolAt(ctx, ex.Chain, observation.Native)
		planOK(t, err)
		if pool.Heads != status.Heads || pool.Tip != observation.Ethereum.Tip() || pool.Collected.Sign() != 0 ||
			pool.Mature.Sign() != 0 || pool.Pending.Sign() != 0 || (pool.Through != nil) != observation.Mature ||
			pool.Through != nil && *pool.Through != observation.Block {
			t.Fatal("an empty mature ETH interval was confused with no mature block")
		}
		interval, err := c.MatureFeeRange(ctx, indexapi.ExternalCut{Chain: ex.Chain, Native: observation.Native, Block: observation.Block}, nil)
		if !observation.Mature {
			if !errors.Is(err, indexapi.ErrNotReady) || interval.Total != nil {
				t.Fatalf("reported premature ETH fee interval: %v", err)
			}
		} else if err != nil || interval.Heads != pool.Heads || interval.From != pool.Start ||
			interval.Cut != ethCut || interval.Total == nil || interval.Total.Sign() != 0 {
			t.Fatalf("unfunded ETH mint yielded a fee or lost its mature interval: %v", err)
		}
		n := uint64(0)
		if observation.Seen {
			n = 128
		}
		if status.Confirmations != 129 || status.Successors != n || status.Mature != observation.Mature ||
			status.Seen != observation.Seen || status.Block != observation.Block || status.TxID != result.HostTxID ||
			status.Operation != envelope.Mint || status.Result.Accepted() || status.Result.FeeFailure != preview.Result.FeeFailure {
			t.Fatal("ETH event conflated host depth, historical observation and business acceptance")
		}
	}
	t.Log("SDK checked BTC 5/6 successors, ETH 128 successors, the strict boundary and unchanged historical windows")
	post, err := c.PreviewETH(ctx, op, g.payer, g.payer)
	planOK(t, err)
	if post.Result.FeeFailure != preview.Result.FeeFailure || post.Result.Fee.Sign() != 0 {
		t.Fatal("mint opening must not create T GAS")
	}
	// With the old Geth tip at 130 the protected pivot is height 2.
	// Observe a shorter matching prefix before creating any other block.
	oldBTC, err := c.AccountStatus(ctx)
	planOK(t, err)
	var dev []string
	regtestRPC(t, g.url, "eth_accounts", []any{}, false, &dev)
	if len(dev) == 0 {
		t.Fatal("missing Geth faucet")
	}
	replace := func(common uint64) {
		t.Helper()
		var ignored any
		regtestRPC(t, g.url, "debug_setHead", []any{fmt.Sprintf("0x%x", common)}, false, &ignored)
		short, err := c.AccountStatus(ctx)
		planOK(t, err)
		if short.Ready || short.Fees != nil || short.Reason != "indexing_or_reorganizing" || short.Head != oldBTC.Head {
			t.Fatalf("short ETH prefix changed committed state: %+v", short)
		}
		var replacement string
		regtestRPC(t, g.url, "eth_sendTransaction", []any{map[string]string{
			"from": dev[0], "to": g.payer.Hex(), "value": "0x0", "gas": "0x5208"}}, false, &replacement)
		if g.receipt(t, replacement) != common+1 {
			t.Fatal("unexpected ETH replacement block")
		}
	}
	prior := checkFeeRange(t, c, fees, 0, 0)
	replace(2)
	r.ethThrough(t, open)
	recovered := checkFeeRange(t, c, fees, 0, 0)
	if prior.Chains[1].Live.Hash == recovered.Chains[1].Live.Hash {
		t.Fatalf("ETH 128-block replacement kept the old tip: prior=%+v recovered=%+v", prior.Chains[1].Live, recovered.Chains[1].Live)
	}
	if prior.Chains[1].Mature != recovered.Chains[1].Mature {
		t.Fatalf("ETH 128-block replacement moved the mature pivot: prior=%+v recovered=%+v", prior.Chains[1].Mature, recovered.Chains[1].Mature)
	}
	if prior.Chains[0] != recovered.Chains[0] {
		t.Fatalf("ETH 128-block replacement moved BTC: prior=%+v recovered=%+v", prior.Chains[0], recovered.Chains[0])
	}
	pinned := fees
	pinned.ExpectedView = &prior
	if _, err := c.FeeRange(ctx, pinned); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("pre-recovery ETH fee pin accepted: %v", err)
	}
	if _, err := c.ExternalPosition(ctx, oldEnd); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("old ETH source hash accepted after replacement: %v", err)
	}
	keptCut, err := c.ExternalPosition(ctx, ethCut)
	planOK(t, err)
	if !keptCut.Mature || keptCut.Block != mature.Block || keptCut.Ethereum != mature.Ethereum {
		t.Fatal("canonical ETH source at the shared pivot changed")
	}
	kept, err := c.ETHEvent(ctx, strings.TrimPrefix(raw.HostTxID(), "0x"))
	planOK(t, err)
	if kept.Height != at || kept.Result.FeeFailure != preview.Result.FeeFailure || kept.Result.Fee.Sign() != 0 {
		t.Fatal("action at the common ancestor changed")
	}
	t.Log("replayed exactly 128 old Geth blocks, preserving the action and maturity hash at height 2")
	replace(1)
	for until := time.Now().Add(30 * time.Second); ; {
		s, err := c.AccountStatus(ctx)
		planOK(t, err)
		if s.Ready || s.Fees != nil || s.Head != oldBTC.Head || time.Now().After(until) {
			t.Fatalf("ETH deep replacement did not stop publication: %+v", s)
		}
		if s.Reason == "reorg_exceeds_limit" {
			progress, err := c.PlanProgress(ctx)
			planOK(t, err)
			if progress.Ready || progress.Reason != s.Reason || progress.Observed != nil {
				t.Fatal("progress retained a branch after a deep ETH replacement")
			}
			break
		}
		if s.Reason != "indexing_or_reorganizing" {
			t.Fatalf("wrong ETH recovery state %s", s.Reason)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := c.ETHEvent(ctx, strings.TrimPrefix(raw.HostTxID(), "0x")); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("ETH deep replacement still returned old events: %v", err)
	}
	if _, err := native.ready(); !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("ETH deep replacement left native production enabled: %v", err)
	}
	r.stoppedPlan(t, 0, 129)
	t.Log("a shorter ETH prefix waited, then a conflict at H-128 stopped the 129-block replacement across restart")
}

// Feed the same zero-value spend to an independent unconfigured regtest
// node and the active node. The accepted control supplies the real journal
// and inclusion path for the separate cold history check.
func TestAccountPlanNativeHistory(t *testing.T) {
	t.Run("two_leaves", func(t *testing.T) { checkNativePath(t, 1, 1) })
	t.Run("five_leaves", func(t *testing.T) { checkNativePath(t, 4, 3) })
}

func planSatPool(node *sn.BlockChain) *mempool.TxPool {
	return mempool.New(&mempool.Config{
		Policy: mempool.Policy{AcceptNonStd: true, MaxTxVersion: 2, DisableRelayPriority: true,
			MaxSigOpCostPerTx: sn.MaxBlockSigOpsCost / 5},
		ChainParams: node.ChainParams(), FetchUtxoView: node.FetchUtxoView,
		PrepareDevXAPCombined: node.PrepareDevXAPCombinedRelay, PrepareNativeSpend: node.PrepareIndexedNativeSpend,
		BestHeight:     func() int32 { return node.BestSnapshot().Height },
		MedianTimePast: func() time.Time { return node.BestSnapshot().MedianTime },
		CalcSequenceLock: func(tx *btcutil.Tx, view *sn.UtxoViewpoint) (*sn.SequenceLock, error) {
			return node.CalcSequenceLock(tx, view, true)
		},
		IsDeploymentActive: node.IsDeploymentActive, SigCache: txscript.NewSigCache(64), HashCache: txscript.NewHashCache(64),
	})
}

func checkNativePath(t *testing.T, count, levels int) {
	t.Helper()
	r := planChainGas(t, nil)
	n := r.native
	params := chaincfg.RegressionNetParams
	dir := filepath.Join(t.TempDir(), "control")
	db, err := database.Create("ffldb", dir, params.Net)
	planOK(t, err)
	t.Cleanup(func() {
		if db != nil {
			planOK(t, db.Close())
		}
	})
	cfg := sn.Config{DB: db, ChainParams: &params, TimeSource: sn.NewMedianTime(), SigCache: txscript.NewSigCache(64)}
	control, err := sn.New(&cfg)
	planOK(t, err)
	connect := func(b *wire.MsgBlock) {
		t.Helper()
		block := btcutil.NewBlock(b.Copy())
		block.SetHeight(control.BestSnapshot().Height + 1)
		main, orphan, err := control.ProcessBlock(block, sn.BFNone)
		if err != nil || !main || orphan || control.BestSnapshot().Hash != b.BlockHash() {
			t.Fatalf("unconfigured regtest control: %v", err)
		}
	}
	spends := make([]*wire.MsgTx, count)
	for j := range spends {
		n.confirm(t, r.replay(t))
		first, err := n.node.BlockByHeight(int32(j + 1))
		planOK(t, err)
		connect(first.MsgBlock())
		parent := first.MsgBlock().Transactions[0]
		if parent.TxOut[0].Value != 0 {
			t.Fatal("unexpected regression subsidy")
		}
		spend := wire.NewMsgTx(1)
		spend.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: parent.TxHash(), Index: 0}, nil, nil))
		spend.AddTxOut(wire.NewTxOut(0, nil, r.f.script))
		spends[j] = spend
	}
	parent := n.tip()
	proposal := n.candidate(t, r.replay(t), spends...)
	badFee := func(err error) bool {
		var rule sn.RuleError
		return errors.As(err, &rule) && rule.ErrorCode == sn.ErrBadFees
	}
	pool, stock := planSatPool(n.node), planSatPool(control)
	for _, spend := range spends {
		_, err := pool.ProcessTransaction(btcutil.NewTx(spend.Copy()), false, false, 0)
		var reject mempool.RuleError
		if !errors.As(err, &reject) || !badFee(reject.Err) || pool.Count() != 0 {
			t.Fatalf("zero fee not rejected by the tariff at admission: %v", err)
		}
		_, err = stock.ProcessTransaction(btcutil.NewTx(spend.Copy()), false, false, 0)
		planOK(t, err)
	}
	// A miner must recheck the fee even if its input queue already holds
	// transactions admitted under another policy.
	miner := newPlanPOS(t)
	miner.bind(t, &params)
	g, err := mining.NewPlanTestGenerator(n.node, stock, miner.sign)
	planOK(t, err)
	tmpl, err := g.NewBlockTemplate(miner.reward)
	planOK(t, err)
	if stock.Count() != count || len(tmpl.Block.Transactions) != 1 || len(tmpl.Fees) != 1 || tmpl.Fees[0] != 0 {
		t.Fatal("miner selected an unpaid ordinary transaction")
	}
	if err := n.node.CheckConnectBlockTemplate(btcutil.NewBlock(proposal.Copy())); !badFee(err) {
		t.Fatalf("unexpected unpaid template result: %v", err)
	}
	received := btcutil.NewBlock(proposal.Copy())
	received.SetHeight(int32(count + 1))
	if main, orphan, err := n.node.ProcessBlock(received, sn.BFNone); !badFee(err) || main || orphan || n.tip() != parent {
		t.Fatalf("unpaid received block: main=%v orphan=%v error=%v", main, orphan, err)
	}
	liveReady(t, r.f, r.c)
	if current, err := n.ready(); err != nil || current.Parent != parent {
		t.Fatalf("refusal changed the published native view: %v", err)
	}
	connect(proposal)
	planOK(t, control.FlushUtxoCache(sn.FlushRequired))
	planOK(t, db.Close())
	db, err = database.Open("ffldb", dir, params.Net)
	planOK(t, err)
	cfg.DB = db
	cfg.XAPPlan = &sn.PlanSource{Chains: n.chains, Current: func() (chainview.View, error) {
		t.Fatal("cold history requested a live view")
		return chainview.View{}, chainview.ErrNotReady
	}}
	archive, err := sn.New(&cfg)
	planOK(t, err)
	b, err := archive.BlockByHeight(int32(count + 1))
	planOK(t, err)
	// The transaction root is genuine even though this block fails the
	// separate fee check. Read the raw path without publishing this view.
	tips, err := chainview.ReadCommitment(n.chains, parent.Height+1, b.MsgBlock().Transactions[0].TxOut)
	planOK(t, err)
	frame := chainview.Frame{Point: chainview.Point{Height: parent.Height + 1, Hash: *b.Hash()}, Parent: parent.Hash, Tips: tips}
	evidence, err := chainreader.ReadNativeProofs(t.Context(), archive, indexapi.PlanViewPage{Chains: n.chains, Frames: []chainview.Frame{frame}})
	planOK(t, err)
	sibling := spends[0].TxHash()
	if len(evidence.Proofs) != 1 || len(evidence.Proofs[0].Siblings) != levels*len(sibling) ||
		!slices.Equal(evidence.Proofs[0].Siblings[:len(sibling)], sibling[:]) {
		t.Fatal("wrong sibling for the native coinbase")
	}
	root, err := evidence.Proofs[0].Root()
	planOK(t, err)
	if root != b.MsgBlock().Header.MerkleRoot {
		t.Fatal("wrong coinbase inclusion root")
	}
	prev, err := archive.FetchSpendJournal(b)
	planOK(t, err)
	if len(prev) != count {
		t.Fatal("missing native spend record")
	}
	for j, item := range prev {
		if !item.IsCoinBase || item.Height != int32(j+1) || item.Amount != 0 {
			t.Fatal("ordinary input did not resolve to its own native coinbase")
		}
	}
	if plain, err := archive.PlanOrdinary(b); plain || !errors.Is(err, chainview.ErrHistory) {
		t.Fatalf("unpaid native transfer accepted: %v", err)
	}
	if _, err := chainreader.ReadPlanPrefix(t.Context(), archive, n.base, frame.Point, n.chains, nil); !errors.Is(err, chainview.ErrHistory) {
		t.Fatalf("unpaid block advanced certified prefix: %v", err)
	}
	t.Log("zero fee rejected in pool, mining, template and block, prior view ready, cold control refused by journal replay")
}
