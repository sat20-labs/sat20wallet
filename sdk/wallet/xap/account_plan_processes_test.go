//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && (darwin || linux)

package xap_test

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"sync"
	"syscall"
	"testing"
	"time"

	btc "github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/xaplocal"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var planServiceBin = flag.String("xap.plan-service", "", "local regtest cmd/plan executable")
var planArchiveDB = flag.String("xap.test-archive", "", "reopen the test-owned native archive")
var planLinkDir = flag.String("xap.test-link", "", "public regtest link directory")

// The child only hosts the real regtest chain, mempool and local socket.
// It has no wallet, service pointer, or external chain reads of its own.
func servePlanArchive(t *testing.T) {
	ctx, cancel := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	link, err := xaplocal.Open(*planLinkDir)
	planOK(t, err)
	params := chaincfg.RegressionNetParams
	db, err := database.Open("ffldb", *planArchiveDB, params.Net)
	planOK(t, err)
	defer func() { planOK(t, db.Close()) }()
	reader := link.Reader()
	cfg := sn.Config{DB: db, ChainParams: &params, TimeSource: sn.NewMedianTime(), SigCache: txscript.NewSigCache(64)}
	cfg.XAPPlan = reader.Source(link)
	node, err := sn.New(&cfg)
	planOK(t, err)
	srv, err := link.Serve(xaplocal.Archive, xaplocal.NativeHandler(node, planSatPool(node)))
	planOK(t, err)
	reader.Run(ctx)
	planOK(t, srv.Close())
	planOK(t, node.FlushUtxoCache(sn.FlushRequired))
}

func startPlanChild(t *testing.T, cmd *exec.Cmd, ready func() bool) func() {
	t.Helper()
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	planOK(t, cmd.Start())
	done := make(chan struct{})
	var result error
	go func() { result = cmd.Wait(); close(done) }()
	stop := sync.OnceFunc(func() {
		if err := cmd.Process.Signal(os.Interrupt); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		select {
		case <-done:
		case <-time.After(45 * time.Second):
			t.Error("regtest child did not exit")
			_ = cmd.Process.Kill()
			<-done
		}
		if result != nil {
			t.Errorf("regtest %s: %v", filepath.Base(cmd.Path), result)
		}
	})
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for !ready() {
		select {
		case <-done:
			t.Fatalf("regtest %s exited during startup: %v", filepath.Base(cmd.Path), result)
		case <-ctx.Done():
			t.Fatalf("regtest %s did not start", filepath.Base(cmd.Path))
		case <-time.After(100 * time.Millisecond):
		}
	}
	return stop
}

// Bootstrap the existing disposable hosts. Feed cmd/plan its actual loopback
// addresses, keeping the fixture's Geth outage control between the processes.
func TestAccountPlanProcesses(t *testing.T) {
	if *planArchiveDB != "" {
		servePlanArchive(t)
		return
	}
	if *planServiceBin == "" {
		t.Fatal("use scripts/xap-plan-chain-e2e.sh PlanProcesses")
	}
	ctx := t.Context()
	r := planChainGas(t, nil)
	f := r.f
	r.native.confirm(t, r.replay(t))
	r.native.confirm(t, r.replay(t))
	r.replay(t)
	status := acctReady(t, f, r.c, 115)
	root, err := os.MkdirTemp(filepath.Dir(*planServiceBin), "chain-")
	planOK(t, err)
	t.Cleanup(func() { planOK(t, os.RemoveAll(root)) })
	dir := filepath.Join(root, "plan")
	path := filepath.Join(root, "plan.toml")
	data := fmt.Sprintf("bitcoin_rpc=%q\ngas_txid=%q\ngas_precision=%d\npool_owner=%q\n[regtest.bitcoin]\nactivation_height=102\n[regtest.ethereum]\nactivation_height=1\n[regtest.satoshinet]\nactivation_height=1\n", f.node.rpcURI(), r.id, acctGasPrec, indexapi.Hex(r.native.poolOwner))
	planOK(t, os.WriteFile(path, []byte(data), 0600))
	planOK(t, os.WriteFile(filepath.Join(root, "eth-dev.genesis"), []byte(r.g.network.Genesis+"\n"), 0600))
	upstream, err := url.Parse(r.g.endpoint)
	planOK(t, err)
	gate, err := net.Listen("tcp", "127.0.0.1:18545")
	planOK(t, err)
	proxy := &http.Server{Handler: httputil.NewSingleHostReverseProxy(upstream), ReadHeaderTimeout: 5 * time.Second}
	closed := make(chan error, 1)
	go func() { closed <- proxy.Serve(gate) }()
	t.Cleanup(func() {
		planOK(t, proxy.Close())
		if err := <-closed; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	args := []string{"-data", root, "-config", path}
	init := exec.CommandContext(ctx, *planServiceBin, append(args, "-init")...)
	init.Stderr = os.Stderr
	planOK(t, init.Run())
	link, err := xaplocal.Open(dir)
	planOK(t, err)
	if link.Instance != status.Instance {
		t.Fatal("separate service bound a different account instance")
	}
	// The independent follower imports the two height commitments
	// under the cmd/plan instance seal and closes before its first cold open.
	n := planNativeStart(t, nil, r.native.poolOwner, link.Profile, link.Reader().Source(link).ConfigID)
	n.follow(t, r.native)
	tip := n.tip()
	r.stop()
	planOK(t, r.native.node.FlushUtxoCache(sn.FlushRequired))
	r.native.closeDB()
	planOK(t, n.node.FlushUtxoCache(sn.FlushRequired))
	n.closeDB()
	exe, err := os.Executable()
	planOK(t, err)
	c, err := xap.NewIndexClient("http://127.0.0.1:18088", status.Instance, nil)
	planOK(t, err)
	start := func() func() {
		t.Helper()
		ln, e := net.Listen("tcp", "127.0.0.1:18088")
		planOK(t, e)
		planOK(t, ln.Close())
		archive := xaplocal.Native{Context: ctx, Peer: link.Peer(xaplocal.Archive)}
		stopNode := startPlanChild(t, exec.Command(exe, "-test.run=^TestAccountPlanProcesses$", "-xap.test-archive="+n.blockDir, "-xap.test-link="+dir), func() bool { return archive.Tip() == tip })
		stopIndex := startPlanChild(t, exec.Command(*planServiceBin, args...), func() bool {
			s, e := c.AccountStatus(ctx)
			return e == nil && s.Instance == status.Instance
		})
		return func() { stopIndex(); stopNode() }
	}
	check := func(height int64) indexapi.AccountStatus {
		t.Helper()
		s := acctReady(t, f, c, height)
		progress, e := c.PlanProgress(ctx)
		planOK(t, e)
		if !progress.Ready || progress.Observed == nil || progress.Observed.Native.Hash != chainhash.Hash(tip.Hash).String() || progress.Observed.Native.Height != int64(tip.Height) || progress.Observed.ETHGenesis != r.g.network.Genesis {
			t.Fatal("separate processes did not agree on the three host chains")
		}
		return s
	}
	// Pin the same real history for initial sync, a one-block advance
	// and a restart. Count all observed Geth requests, including readiness.
	point := r.sealThrough(t, 129)
	measure := func(stage string) func() {
		now, before := time.Now(), r.g.reads.Load()
		return func() {
			progress, err := c.PlanProgress(ctx)
			planOK(t, err)
			if !progress.Ready || progress.Observed == nil || progress.Observed.Ethereum.Height != int64(point.Height) || progress.Observed.Ethereum.Hash != indexapi.Hex(point.Hash) {
				t.Fatalf("%s: published unexpected Ethereum head", stage)
			}
			t.Logf("%s ETH=%d elapsed=%v Geth requests=%d", stage, point.Height, time.Since(now), r.g.reads.Load()-before)
		}
	}
	finish := measure("initial")
	stop := start()
	base := check(115)
	finish()
	point = r.sealThrough(t, 130)
	finish = measure("append")
	check(115)
	finish()
	stop()
	finish = measure("reopen")
	stop = start()
	check(115)
	finish()
	to, _, _ := offlineAccountReader(t)
	owner := acctScript(t, to, &btc.RegressionNetParams)
	transfer := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15), Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(7)}}}}}
	signed, err := c.SignBTCAccount(ctx, f.host, &btc.RegressionNetParams, r.x, acctReq(r.spend, transfer, []string{to}))
	planOK(t, err)
	finish = measure("BTC payment")
	first := sendAcct(t, f, c, signed, 116)
	checkAcctFee(t, first, acctGas(15), true)
	checkPaid := func(s indexapi.AccountStatus) {
		t.Helper()
		replay := acctTx(t, c, s, first.TxID)
		if !reflect.DeepEqual(replay.Result, first.Result) || new(big.Int).Sub(s.Fees, base.Fees).Cmp(acctGas(15)) != 0 || acctBalance(t, c, s, owner, "gas").Spendable.Cmp(acctGas(7)) != 0 {
			t.Fatal("cold replay changed the transfer, balance or fee")
		}
	}
	checkPaid(check(116))
	finish()
	stop()
	r.g.offline.Store(true)
	stop = start()
	if s, e := c.AccountStatus(ctx); e != nil || s.Ready {
		t.Fatalf("service published during Geth outage: %v", e)
	}
	r.g.offline.Store(false)
	checkPaid(check(116))
	stop()
	f.node.call(t, ctx, "", "invalidateblock", []any{first.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	stop = start()
	removed := check(116)
	if removed.Head == first.Block || removed.Fees.Cmp(base.Fees) != 0 || acctBalance(t, c, removed, owner, "gas").Spendable.Sign() != 0 {
		t.Fatal("offline fork retained the payment or fee")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(signed.Bytes())}}, nil)
	checkPaid(check(117))
	stop()
	t.Logf("independent archive S=%d, Geth outage, BTC 116 rollback and 117 replay, 7 GAS received, 15 GAS charged once", tip.Height)
}
