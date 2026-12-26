//go:build xap_account_regtest && xap_plan_chain && xap_wasm_bench

package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"math/big"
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
	common "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/contract/template"
	"github.com/sat20-labs/satoshinet/mining"
	snwire "github.com/sat20-labs/satoshinet/wire"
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
	local := api.NewPlanPoolHandler(svc, n.pool)
	counted := http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method == http.MethodPost && q.URL.Path == "/v1/xap/broadcast" {
			n.submits.Add(1)
		}
		local.ServeHTTP(w, q)
	})
	handler, err := api.WithWebKeys(api.LocalWalletAPI(counted), dir, *webPin)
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
	From, To         string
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
	pos := newPlanPOS(t)
	market := *webVariant == "pwa" && !*webStack
	if market {
		old := common.CHAIN
		common.CHAIN = common.ChainRegtest
		t.Cleanup(func() { common.CHAIN = old })
		pos.market = &planMarketNode{}
	}
	r := planBasketsWithin(t, 2*time.Minute, nil, 1, pos, "", verify.Set, verify.Set, verify.C)
	var status indexapi.AccountStatus
	var restart, mineNative func()
	if *webStack {
		status, restart, mineNative = startStack(t, r)
	} else {
		status = webStart(t, r, dir)
	}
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
	if *webStack && *webPWA == "serve" {
		read("ready")
		serveStack(t, r, mineNative)
		planOK(t, in.Close())
		err = cmd.Wait()
		closed = true
		planOK(t, err)
		return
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
	left := int64(1000)
	if market {
		left += wantCrossFee
	}
	if *webStack {
		left += 11000
	}
	funding, err := r.c.SignBTCAccount(ctx, f.host, network, r.x, acctReq(r.spend, oneTransfer("gas", acctGas(left).Int64(), acctGasPrec), []string{addr}))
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
	if *webStack {
		h, plain = fundStackSats(t, r, addr, lock)
	} else {
		for i := 0; i < 2; i++ {
			h++
			fund := acctFundRecipient(t, f, addr, lock, h, r.c)
			var tx wire.MsgTx
			planOK(t, tx.Deserialize(bytes.NewReader(fund.prev)))
			op := wire.OutPoint{Hash: tx.TxHash(), Index: fund.vout}
			plain[op.String()] = tx.TxOut[op.Index].Value
		}
	}
	checkT := func(st indexapi.AccountStatus, whole int64) {
		t.Helper()
		bal := acctBalance(t, r.c, st, lock, "gas")
		if bal.Spendable.Cmp(acctGas(whole)) != 0 || bal.Immature.Sign() != 0 {
			t.Fatal("wrong T balance")
		}
	}
	checkT(acctReady(t, f, r.c, int64(h)), left)
	t.Logf("BTC %d funded M and F", h)
	planOK(t, writer.Encode(map[string]any{"Action": "funded", "Plain": plain, "Script": lock, "Stack": *webStack, "Point": refs["M"][0].String()}))
	events := make(map[string]indexapi.AccountEvent)
	for _, mode := range []string{"M", "F"} {
		if *webVariant == "pwa" && *webPWA == "review" && mode == "F" {
			// Only the head changes. The reviewed inputs and fees are still valid.
			read("advance")
			acctBlocks(t, f, 1)
			h++
			checkT(acctReady(t, f, r.c, int64(h)), left)
			if *webStack {
				waitL1(t, h)
			}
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
		if *webStack {
			waitL1(t, h)
		}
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
		settled := map[string]any{"Action": "settle" + mode}
		if *webVariant == "pwa" && !*webStack && mode == "M" {
			if len(plain) != 2 {
				t.Fatalf("expected two initial plain outputs, got %d", len(plain))
			}
			for _, in := range tx.TxIn {
				delete(plain, in.PreviousOutPoint.String())
			}
			if len(plain) != 1 {
				t.Fatalf("M payment left %d plain outputs, want one", len(plain))
			}
			settled["Plain"] = plain
		}
		planOK(t, writer.Encode(settled))
		if read("verified").Mode != mode {
			t.Fatal("HD verification")
		}
	}
	if market {
		h = webMarket(t, r, user.M, h, writer, read)
		read("marketDone")
		h = webCross(t, r, addr, h, writer, read)
		left -= 25 + 15 + wantCrossFee
	}
	var after indexapi.AccountStatus
	if *webStack {
		for _, op := range []struct {
			name   string
			fee    int64
			blocks int
		}{{"deploy", 10000, 6}, {"mint", 105, 7}, {"burn", 10, 1}} {
			msg := read(op.name)
			var pool []string
			f.node.call(t, ctx, "", "getrawmempool", nil, &pool)
			if len(pool) != 1 || pool[0] != msg.TxID {
				t.Fatalf("%s requires exactly one signed transaction", op.name)
			}
			acctBlocks(t, f, op.blocks)
			h += op.blocks
			st := acctReady(t, f, r.c, int64(h))
			waitL1(t, h)
			checkAcctFee(t, acctTx(t, r.c, st, msg.TxID), acctGas(op.fee), true)
			left -= op.fee
			checkT(st, left)
			t.Logf("PWA %s settled, fee=%d T GAS, BTC head=%d", op.name, op.fee, h)
			planOK(t, writer.Encode(map[string]any{"Action": op.name}))
		}
		read("managed")
		stackPayment(t, r, writer, read)
		sealStackETH(t, r)
		mineNative()
		before, e := r.c.PlanProgress(ctx)
		planOK(t, e)
		restart()
		after = acctReady(t, f, r.c, int64(h))
		resumed, e := r.c.PlanProgress(ctx)
		planOK(t, e)
		if !before.Ready || !resumed.Ready || before.Observed == nil || resumed.Observed == nil ||
			before.Observed.Native.Height < 1 || before.Observed.Native != resumed.Observed.Native ||
			before.Observed.Bitcoin != resumed.Observed.Bitcoin || before.Observed.Ethereum != resumed.Observed.Ethereum {
			t.Fatal("reopening XAP changed a confirmed chain head")
		}
		t.Logf("restored BTC=%d ETH=%d SatoshiNet=%d", resumed.Observed.Bitcoin.Height, resumed.Observed.Ethereum.Height, resumed.Observed.Native.Height)
		supply, _, e := r.c.AccountSupply(ctx, "webasset")
		planOK(t, e)
		bal := acctBalance(t, r.c, after, lock, "webasset")
		if supply.Asset.Issued.Cmp(big.NewInt(100)) != 0 || supply.Bitcoin.Burned.Cmp(big.NewInt(20)) != 0 ||
			bal.Spendable.Cmp(big.NewInt(80)) != 0 || bal.Immature.Sign() != 0 {
			t.Fatal("wrong issuance, burn or spendable balance after restarting cmd/plan")
		}
	} else {
		r.stop()
		r.dir = t.TempDir()
		after = webStart(t, r, dir)
	}
	if after.Head.Height != int64(h) || after.Instance != status.Instance {
		t.Fatal("bad replay head")
	}
	checkT(after, left)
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

// Browser signs with the same temporary HD wallet used by the BTC flow.
// Regtest PoS and the contract services run in the host, while the stack
// profile checks the independent node through its ordinary RPCs.
func webMarket(t *testing.T, r *planChainRun, payer xap.BTCMInvoice, h int, writer *json.Encoder, read func(string) webReply) int {
	t.Helper()
	const ticker = "weborder"
	ctx, n := t.Context(), r.native
	addr := payer.Address
	lock := acctScript(t, addr, &chaincfg.RegressionNetParams)
	h++
	planSatFundingAt(t, r, lock, h)
	planMintAfter(t, r, acctTerms(ticker, 2000), h)
	h += 13
	n.confirm(t, r.replay(t))
	src := payPlanItem(t, r, int64(h), false, addr, []txcore.TieredPublicAsset{
		{Ticker: "gas", Amount: acctGas(18000), Precision: acctGasPrec},
		{Ticker: ticker, Amount: big.NewInt(2000)},
	})
	h += 7
	claimPlanItem(t, r, src, addr)
	n.confirm(t, r.replay(t))
	r.replay(t)
	planOK(t, writer.Encode(map[string]any{"Action": "market", "Source": src.HostTxID}))
	before := n.submits.Load()
	for _, step := range []string{"convert", "book", "ask", "cancel", "pool", "deposit", "swapBuy", "swapSell", "withdraw"} {
		m := read(step)
		rows := n.pool.TxDescs()
		before++
		if n.submits.Load() != before || len(rows) != 1 || rows[0].Tx.Hash().String() != m.TxID {
			t.Fatalf("PWA %s not in pool", step)
		}
		ledger := r.replay(t)
		g, err := mining.NewPlanTestGenerator(n.node, n.pool, n.pos.sign, n.pos.market.builder())
		planOK(t, err)
		tmpl, err := g.NewBlockTemplate(n.pos.reward)
		planOK(t, err)
		b := tmpl.Block
		if len(b.Transactions) < 2 || b.Transactions[1].TxHash().String() != m.TxID || (step == "convert") != (len(b.Transactions) == 2) {
			t.Fatalf("unexpected PWA template %s %d", step, len(b.Transactions))
		}
		for _, out := range b.Transactions[2:] {
			if !contract.ResultTag(out) {
				t.Fatal("unexpected non-contract result")
			}
		}
		n.accept(t, ledger, b)
		n.pool.RemoveTransaction(rows[0].Tx, false)
		r.replay(t)
		record, err := r.c.NativeTTransaction(ctx, m.TxID)
		planOK(t, err)
		if record.Block != n.tip() {
			t.Fatal("wrong transaction height")
		}
		list, _, err := r.c.Markets(ctx, r.f.host, ticker)
		planOK(t, err)
		reply := map[string]string{"Action": step}
		if step == "convert" {
			gas, err := r.c.NativeTOutputs(ctx, addr, nil, 8)
			planOK(t, err)
			if gas.Next != nil || len(gas.Coins) != 1 || len(gas.Coins[0].Previous.Output.Assets) != 1 {
				t.Fatal("missing independent T gas change")
			}
			change := gas.Coins[0].Previous.Output.Assets[0]
			if change.Name.Ticker != "gas" || change.Amount.Value.Cmp(acctGas(17950)) != 0 {
				t.Fatal("incorrect conversion or network fee")
			}
		}
		if step == "ask" {
			if len(list) != 2 || list[1].Order == "" || list[1].Amount != "800" || list[1].Mode != "" || list[1].Mine {
				t.Fatal("wrong third-party view of the PWA sell order")
			}
			reply["Order"] = list[1].Order
		} else if step == "convert" && len(list) != 0 || (step == "cancel" || step == "book") && len(list) != 1 {
			t.Fatalf("wrong order state after %s", step)
		}
		if step == "pool" || step == "deposit" || step == "swapBuy" || step == "swapSell" || step == "withdraw" {
			if len(list) != 2 || list[0].Template == list[1].Template {
				t.Fatalf("expected one AMM and one limit book after %s", step)
			}
			for _, row := range list {
				if row.Template != template.TemplateAMM {
					continue
				}
				if row.Owned != "" || row.Mode != "" || row.Creator || row.Ticker != ticker {
					t.Fatal("market reader confused two wallets")
				}
				if step == "deposit" && (!row.Ready || row.Reserve != "300" || row.Sats != "30000" || row.Shares == "") {
					t.Fatalf("incorrect AMM liquidity %+v", row)
				}
				if step == "swapSell" && (row.Reserve != "283" || row.Sats != "31888") {
					t.Fatalf("incorrect AMM reserves before withdrawal %+v", row)
				}
				if step == "withdraw" {
					lp, err := snwire.MarketLock(lock, append([]byte{'M'}, payer.View[:]...))
					planOK(t, err)
					reply["PaidM"], reply["Custody"] = webWithdrawal(t, n, row, lp)
				}
				reply["Pool"] = row.Reserve
				reply["Shares"] = row.Shares
			}
		}
		t.Logf("desktop PWA %s S%d, %d market rows", step, n.tip().Height, len(list))
		planOK(t, writer.Encode(reply))
	}
	return h
}

// The LP and deployer shares round separately, leaving one unit in custody.
func webWithdrawal(t *testing.T, n *planNativeHost, row indexapi.MarketRow, lp []byte) (string, string) {
	t.Helper()
	pool, err := contract.DecodeContractAddress(row.Contract)
	planOK(t, err)
	ct, err := contract.ContractPkScript(pool)
	planOK(t, err)
	tip := n.tip()
	block, err := n.node.BlockByHeight(int32(tip.Height))
	planOK(t, err)
	txs := block.MsgBlock().Transactions
	if tip.Height != 42 || *block.Hash() != tip.Hash || len(txs) < 3 {
		t.Fatal("unexpected withdrawal block")
	}
	var paid, held big.Int
	for _, tx := range txs[2:] {
		for _, out := range tx.TxOut {
			for _, a := range out.Assets {
				if a.Name.String() != "xap:f:"+row.Ticker {
					continue
				}
				if a.Amount.Precision != 0 || a.Amount.Sign() <= 0 {
					t.Fatal("invalid withdrawal amount")
				}
				switch {
				case bytes.Equal(out.PkScript, lp):
					paid.Add(&paid, a.Amount.Value)
				case bytes.Equal(out.PkScript, ct):
					held.Add(&held, a.Amount.Value)
				default:
					t.Fatal("unexpected withdrawal recipient")
				}
			}
		}
	}
	if paid.Cmp(big.NewInt(282)) != 0 || held.Cmp(big.NewInt(1)) != 0 {
		t.Fatalf("withdrawal M=%s CT=%s, want 282 and 1", &paid, &held)
	}
	return paid.String(), held.String()
}

// Reopen the browser while only the source debit exists. Recover the
// original ordinal from confirmed activity and register once from there.
func webCross(t *testing.T, r *planChainRun, addr string, h int, writer *json.Encoder, read func(string) webReply) int {
	t.Helper()
	ctx, n, c := t.Context(), r.native, r.c
	script := acctScript(t, addr, &chaincfg.RegressionNetParams)
	h++
	coin := acctFundRecipient(t, r.f, addr, script, h, c)
	var tx wire.MsgTx
	planOK(t, tx.Deserialize(bytes.NewReader(coin.prev)))
	op := wire.OutPoint{Hash: tx.TxHash(), Index: coin.vout}
	planOK(t, writer.Encode(map[string]any{"Action": "cross", "To": r.f.addr, "Outpoint": op.String(), "Value": tx.TxOut[op.Index].Value}))
	send := read("cross")
	acctBlocks(t, r.f, 7)
	h += 7
	acctReady(t, r.f, c, int64(h))
	src, err := c.BTCExport(ctx, send.TxID)
	planOK(t, err)
	if !src.Event.Result.Accepted() || src.Event.Block.Height != int64(h-6) || src.Event.Result.Fee.Cmp(acctGas(15+wantCrossFee)) != 0 || len(src.Body.Outputs) != 1 {
		t.Fatal("incorrect browser cross debit")
	}
	dst := src.Body.Outputs[0]
	if dst.SpendChain != envelope.PlanNative || !bytes.Equal(dst.PublicCondition, r.f.script) || len(dst.PublicAssets) != 1 || dst.PublicAssets[0].Ticker != "gas" || dst.PublicAssets[0].Amount.Cmp(acctGas(25)) != 0 {
		t.Fatal("wrong SatoshiNet destination")
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	progress, err := c.TrackBTCExport(ctx, send.TxID, 0)
	planOK(t, err)
	if !progress.Mature || progress.Registration != nil || progress.Delivered() {
		t.Fatal("source debit must await registration")
	}
	expected, err := progress.Anchor(0)
	planOK(t, err)
	count := n.submits.Load()
	planOK(t, writer.Encode(map[string]any{"Action": "debited", "Anchor": expected.TxHash().String()}))
	read("register")
	rows := n.pool.TxDescs()
	if n.submits.Load() != count+1 || len(rows) != 1 || *rows[0].Tx.Hash() != expected.TxHash() {
		t.Fatal("expected a single original registration")
	}
	n.accept(t, r.replay(t), n.templates(t, n.pool)(expected))
	n.pool.RemoveTransaction(rows[0].Tx, false)
	r.replay(t)
	credit, err := c.TrackBTCExport(ctx, send.TxID, 0)
	planOK(t, err)
	if !credit.Delivered() || credit.Native == nil || credit.Registration == nil || credit.Registration.TxID != expected.TxHash().String() || credit.Index != 0 {
		t.Fatal("missing target credit")
	}
	planOK(t, writer.Encode(map[string]any{"Action": "credited"}))
	read("tracked")
	if n.submits.Load() != count+1 {
		t.Fatal("receipt recovery sent the registration twice")
	}
	t.Logf("PWA restored BTC %d:0 after reload and delivered 25 T GAS to S%d", h-6, n.tip().Height)
	return h
}
