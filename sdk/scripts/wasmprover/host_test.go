//go:build xap_account_regtest && xap_plan_chain && xap_wasm_bench

package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/xap-indexer/api"
	"github.com/sat20-labs/xap-indexer/indexer"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var webVariant = flag.String("web.variant", "", "go, gc, mcl, g1-check, g1, gpu-check, gpu or pwa")
var webDir = flag.String("web.dir", "", "temporary build folder")
var webPin = flag.String("web.pin", "", "catalog digest")
var webPWA = flag.String("web.pwa", "immediate", "immediate or review")

type webArchive struct {
	*sn.BlockChain
	pin string
}

func (a webArchive) PlanProofPin() string { return a.pin }

// Serve the public proving key from the same instance used for settlement.
// Use a fresh ledger on restart rather than reusing previous query results.
func webStart(t *testing.T, r *planChainRun, dir string) indexapi.AccountStatus {
	t.Helper()
	r.stop()
	ctx, cancel := context.WithCancel(t.Context())
	defer func() {
		if t.Failed() {
			cancel()
		}
	}()
	n := r.native
	cfg, rules := planAccountConfig(r.x, r.id, r.g.network.Genesis, nil, n.semi)
	planOK(t, rules.UseBaskets(r.baskets))
	rules.NativeM, rules.NativeSlot = true, n.semi.Slot()
	planOK(t, rules.UseC(*r.cVerifier))
	source, err := indexer.NewBTCAccountSource(r.f.node.rpcURI(), cfg)
	planOK(t, err)
	ledger, err := state.OpenAccountLedger(r.dir, cfg, rules, 10000, nil)
	planOK(t, err)
	var s *http.Server
	var wg sync.WaitGroup
	r.stop = sync.OnceFunc(func() {
		if s != nil {
			s.Close()
		}
		cancel()
		wg.Wait()
		planOK(t, ledger.Close())
	})
	t.Cleanup(r.stop)
	owner := &indexer.BTCAccountIndexer{Ledger: ledger, Source: source}
	svc, err := indexer.NewPlanAccounts(ctx, owner, r.g.source, webArchive{n.node, *webPin}, n.base, n.chains, n.tip, n.poolOwner)
	planOK(t, err)
	n.live = svc
	handler, err := api.WithWebKeys(api.LocalWalletAPI(api.NewPlanPoolHandler(svc, n.pool)), dir, *webPin)
	planOK(t, err)
	s = &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second}
	listener, err := net.Listen("tcp", "127.0.0.1:18088")
	planOK(t, err)
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := s.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
	}()
	go func() { defer wg.Done(); svc.Run(ctx, 50*time.Millisecond, r.f.indexWait(), 32) }()
	r.endpoint = "http://127.0.0.1:18088"
	r.c, err = xap.NewIndexClient(r.endpoint, svc.Waiting().Instance, nil)
	planOK(t, err)
	r.c, err = r.c.WithNativeM(n.semi)
	planOK(t, err)
	return liveReady(t, r.f, r.c)
}

type webReply struct {
	Step, Mode, TxID string
	M                xap.BTCMInvoice
	F                xap.PersonalRecipient
	Bytes            int
}

func TestWebMF(t *testing.T) {
	if *webDir == "" || !slices.Contains([]string{"go", "gc", "mcl", "g1-check", "g1", "gpu-check", "gpu", "pwa"}, *webVariant) {
		t.Fatal("run via scripts/wasmprover/check.sh")
	}
	dir := *webDir + "/plan/proofs"

	pin, err := indexapi.ParseID(*webPin)
	planOK(t, err)
	fs := os.DirFS(dir)
	verify, err := txcore.LoadPlanKeys(fs, pin, false)
	planOK(t, err)
	trans := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}
	semi := txcore.PaymentSemiLayout([]txcore.BasketRow{trans}, txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 1})
	full := txcore.BasketLayout{Inputs: []txcore.BasketRow{trans}, Outputs: []txcore.BasketRow{{Tier: txcore.TierFullyHidden, Entries: 1}}}
	issue, err := txcore.LoadPlanKeys(fs, pin, true, semi.Relation(), full.AccountRelation())
	planOK(t, err)
	t.Log("Temporary chain launch", *webVariant)
	r := planBasketsWithin(t, 2*time.Minute, nil, 1, newPlanPOS(t), "", verify.Set, verify.Set, verify.C)
	status := webStart(t, r, dir)
	ctx := t.Context()
	progress, err := r.c.PlanProgress(ctx)
	planOK(t, err)
	if progress.Proofs != *webPin || status.Head.Height != 115 {
		t.Fatal("wrong instance")
	}
	f := r.f
	cmd := exec.CommandContext(ctx, "node", "../../scripts/wasmprover/run.cjs", *webDir, status.Instance, *webVariant, dir, *webPin)
	if *webVariant == "pwa" {
		cmd = exec.CommandContext(ctx, "node", "../../scripts/wasmprover/pwa.mjs", *webDir, status.Instance, status.Rules.ETHGenesis, *webPin, *webPWA)
	}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	planOK(t, err)
	out, err := cmd.StdoutPipe()
	planOK(t, err)
	planOK(t, cmd.Start())
	closed := false
	defer func() {
		if !closed {
			in.Close()
			_ = cmd.Wait()
		}
	}()
	writer, reader := json.NewEncoder(in), json.NewDecoder(out)
	read := func(step string) webReply {
		t.Helper()
		var m webReply
		if e := reader.Decode(&m); e != nil {
			t.Fatalf("browser stage %s: %v", step, e)
		}
		if m.Step != step {
			t.Fatalf("expected %s got %s", step, m.Step)
		}
		return m
	}
	user := read("fund")
	if *webVariant == "pwa" {
		user.F.Universe = r.x.Universe
	}
	network := &chaincfg.RegressionNetParams
	addr := user.M.Address
	lock := acctScript(t, addr, network)
	send := func(signed *xap.SignedBTCAccount, h int, fee int64) indexapi.AccountEvent {
		t.Helper()
		evt := sendAcct(t, f, r.c, signed, h)
		checkAcctFee(t, evt, acctGas(fee), true)
		r.spend = acctChange(t, f, signed)
		return evt
	}
	funding, err := r.c.SignBTCAccount(ctx, f.host, network, r.x, acctReq(r.spend, oneTransfer("gas", acctGas(1000).Int64(), acctGasPrec), []string{addr}))
	planOK(t, err)
	send(funding, 116, 15)
	h := 116
	refs := make(map[string][]wire.OutPoint)
	for _, mode := range []string{"M", "F"} {
		for _, units := range []int64{40, 60} {
			h++
			items := []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(units)}}
			dst := xap.BTCBasketRecipient{Assets: items}
			fee := int64(35)
			if mode == "M" {
				dst.ToM = &user.M
			} else {
				dst.ToF = &user.F
				fee = 60
			}
			req := xap.BTCBasketRequest{Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}}, Budget: xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}, GasFee: acctGas(fee), Debit: items, Outputs: []xap.BTCBasketRecipient{dst}}
			signed, e := r.c.SignBTCBasket(ctx, f.host, issue.Set, req)
			planOK(t, e)
			evt := send(signed, h, fee)
			if len(evt.Result.Created) != 1 {
				t.Fatal("missing private receipt")
			}
			refs[mode] = append(refs[mode], evt.Result.Created[0].Previous.ID)
		}
	}
	plain := map[string]int64{}
	for i := 0; i < 2; i++ {
		h++
		fund := acctFundRecipient(t, f, addr, lock, h, r.c)
		var tx wire.MsgTx
		planOK(t, tx.Deserialize(bytes.NewReader(fund.prev)))
		op := wire.OutPoint{Hash: tx.TxHash(), Index: fund.vout}
		plain[op.String()] = tx.TxOut[op.Index].Value
	}
	checkT := func(st indexapi.AccountStatus, whole int64) {
		t.Helper()
		bal := acctBalance(t, r.c, st, lock, "gas")
		if bal.Spendable.Cmp(acctGas(whole)) != 0 || bal.Immature.Sign() != 0 {
			t.Fatal("wrong T balance")
		}
	}
	checkT(acctReady(t, f, r.c, int64(h)), 1000)
	t.Log("BTC 122 funded M and F")
	planOK(t, writer.Encode(map[string]any{"Action": "funded", "Plain": plain, "Script": lock}))
	left := int64(1000)
	events := make(map[string]indexapi.AccountEvent)
	for _, mode := range []string{"M", "F"} {
		if *webVariant == "pwa" && *webPWA == "review" && mode == "F" {
			// Only the head changes. The reviewed inputs and fees are still valid.
			read("advance")
			acctBlocks(t, f, 1)
			h++
			checkT(acctReady(t, f, r.c, int64(h)), left)
			planOK(t, writer.Encode(map[string]any{"Action": "advanced"}))
		}
		receipt := read("sent")
		begin := time.Now()
		if receipt.Mode != mode || len(receipt.TxID) != 64 {
			t.Fatal("unexpected receipt")
		}
		var pool []string
		f.node.call(t, ctx, "", "getrawmempool", nil, &pool)
		if len(pool) != 1 || pool[0] != receipt.TxID {
			t.Fatal("expected exactly one submission")
		}
		acctBlocks(t, f, 1)
		h++
		st := acctReady(t, f, r.c, int64(h))
		ev := acctTx(t, r.c, st, receipt.TxID)
		events[mode] = ev
		fee := int64(150)
		inputs := 3
		if mode == "F" {
			fee = 300
			inputs = 1
		}
		checkAcctFee(t, ev, acctGas(fee), true)
		left -= fee
		checkT(st, left)
		if ev.Block.Hash != st.Head.Hash || ev.Block.Height != int64(h) || ev.TxID != receipt.TxID || len(ev.Result.Created) != 2 || len(ev.Result.Consumed) != 2 || ev.Result.Consumed[0] == ev.Result.Consumed[1] {
			t.Fatal("missing settlement effects")
		}
		for _, p := range refs[mode] {
			if !slices.Contains(ev.Result.Consumed, p) {
				t.Fatal("incorrect consumption")
			}
		}
		var rawHex string
		f.node.call(t, ctx, "", "getrawtransaction", []any{receipt.TxID, false}, &rawHex)
		data, e := hex.DecodeString(rawHex)
		planOK(t, e)
		tx, e := indexapi.ReadBTCOriginal(receipt.TxID, data)
		planOK(t, e)
		raw, ok, e := accountbtc.Recognize(tx, acctMaxData)
		planOK(t, e)
		env, e := envelope.Decode(raw, acctMaxData)
		planOK(t, e)
		if !ok || len(env.Proofs) != 128 || len(data) != receipt.Bytes || len(tx.TxIn) != inputs {
			t.Fatal("wrong signed size/proof/host inputs")
		}
		for _, in := range tx.TxIn {
			if len(in.Witness) != 1 || len(in.Witness[0]) != 64 {
				t.Fatal("missing signature")
			}
		}
		extra := tx.TxOut[len(tx.TxOut)-1].SerializeSize()
		t.Logf("BTC %d %s signed=%d XAP=%d proof=%d fee=%d T=%d inclusion=%v", h, mode, len(data), extra, len(env.Proofs), fee, left, time.Since(begin))
		planOK(t, writer.Encode(map[string]any{"Action": "settle" + mode}))
		if read("verified").Mode != mode {
			t.Fatal("HD verification")
		}
	}
	r.stop()
	r.dir = t.TempDir()
	after := webStart(t, r, dir)
	if after.Head.Height != int64(h) || after.Instance != status.Instance {
		t.Fatal("bad replay head")
	}
	checkT(after, 550)
	for mode, ev := range events {
		fresh := acctTx(t, r.c, after, ev.TxID)
		if !fresh.Result.Accepted() || fresh.Block != ev.Block || !slices.Equal(fresh.Result.Consumed, ev.Result.Consumed) || len(fresh.Result.Created) != 2 || fresh.Result.Fee.Cmp(ev.Result.Fee) != 0 {
			t.Fatalf("replay changed %s payment", mode)
		}
	}
	planOK(t, writer.Encode(map[string]any{"Action": "replay"}))
	read("done")
	in.Close()
	err = cmd.Wait()
	closed = true
	planOK(t, err)
	t.Logf("M and F restored after replay to BTC %d", h)
}
