//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"strconv"
	"testing"

	btc "github.com/btcsuite/btcd/chaincfg"
	common "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/contract/template"
	idx "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func marketWallets(t *testing.T, r *planChainRun, b *xap.HostWallet, ticker string) {
	t.Helper()
	ctx, n := t.Context(), r.native
	planSatFunding(t, r)
	terms := acctTerms(ticker, 2000)
	planMintAfter(t, r, terms, 116)
	n.confirm(t, r.replay(t))
	src := payPlanItem(t, r, 129, false, b.Address(), []txcore.TieredPublicAsset{
		{Ticker: "gas", Amount: acctGas(50020), Precision: acctGasPrec},
		{Ticker: ticker, Amount: big.NewInt(2000), Precision: 0},
	})
	claimPlanItem(t, r, src, b.Address())
	n.confirm(t, r.replay(t))
	r.replay(t)
	page, err := r.c.NativeTOutputs(ctx, b.Address(), nil, 5)
	planOK(t, err)
	if len(page.Coins) != 2 {
		t.Fatal("expected two independent asset registrations")
	}
	gas, asset := page.Coins[0], page.Coins[1]
	if gas.Previous.Output.Assets[0].Name.Ticker != "gas" {
		gas, asset = asset, gas
	}
	fixed := gas.Previous.Assets[gas.Previous.Output.Assets[0].Name]
	prev := map[wire.OutPoint]txscript.NativeXAPPrevout{gas.OutPoint: gas.Previous}
	payout := func(address string, units int64) *wire.TxOut {
		a := gas.Previous.Output.Assets.Clone()
		a[0].Amount.Value = acctGas(units)
		return wire.NewTxOut(0, a, acctScript(t, address, &btc.RegressionNetParams))
	}
	base, err := xap.PrepareNativeTransfer(page.Context, page.Heads.Native.Height+1, []*wire.TxIn{wire.NewTxIn(&gas.OutPoint, nil, nil)},
		[]*wire.TxOut{payout(r.f.addr, 40000), payout(b.Address(), 10000)}, prev, &fixed, acctGas(20), new(big.Int), 0, acctMaxData)
	planOK(t, err)
	tx, err := b.SignNativeXAPTransparent(base, page.Context, prev, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	settleNativePayment(t, r, page, tx, 20, false)
	gasID := wire.OutPoint{Hash: tx.TxID(), Index: 1}
	invoice, err := r.c.NativeMInvoice(ctx, b)
	planOK(t, err)
	payNativeM(t, r, b, xap.NativeMRequest{Source: asset.OutPoint, Gas: &gasID, ToC: &invoice}, 35)
}

func settleMarket(t *testing.T, r *planChainRun, w *xap.HostWallet, q xap.MarketOrder, state string) xap.MarketReview {
	t.Helper()
	ctx, n := t.Context(), r.native
	t.Logf("S=%d %s %s %s", n.tip().Height+1, q.Template, q.Action, q.Mode)
	before := n.submits.Load()
	draft, err := r.c.PreviewMarket(ctx, w, q, nil)
	if err != nil {
		t.Fatalf("preview %s: %v", q.Action, err)
	}
	review := draft.Review()
	if review.MarketOrder != q || review.Height != n.tip().Height+1 || review.ContractID == "" || n.submits.Load() != before {
		t.Fatal("wrong market review")
	}
	if q.Action == "cancel" && (review.Side != "sell" || review.Remaining != "600" || review.UnitPrice != "100") {
		t.Fatal("wrong cancellation review")
	}
	signed, err := r.c.SignMarket(ctx, w, draft, nil)
	if err != nil {
		t.Fatalf("sign %s: %v", q.Action, err)
	}
	if (q.Mode != "T" && (q.Action == "add" || q.Action == "sell")) != (signed.Private != nil) {
		t.Fatal("unexpected funding mode")
	}
	ack, err := r.c.BroadcastMarket(ctx, signed)
	if err != nil {
		t.Fatalf("submit %s: %v", q.Action, err)
	}
	pending := n.pool.TxDescs()
	if len(pending) != 1 || n.submits.Load() != before+1 || ack.HostTxID != signed.TxID() || pending[0].Tx.Hash().String() != signed.TxID() || ack.Result != "submitted" {
		t.Fatalf("market funding acknowledgment %s, requests %d, pending %d, id matches %t", ack.Result, n.submits.Load()-before, len(pending), ack.HostTxID == signed.TxID())
	}
	ledger := r.replay(t)
	g, err := mining.NewPlanTestGenerator(n.node, n.pool, n.pos.sign, n.pos.market.builder())
	planOK(t, err)
	tmpl, err := g.NewBlockTemplate(n.pos.reward)
	if err != nil {
		t.Fatalf("assemble %s: %v", q.Action, err)
	}
	block := tmpl.Block
	if len(block.Transactions) < 3 || block.Transactions[1].TxHash().String() != signed.TxID() {
		t.Fatalf("expected call and result, got %d transactions", len(block.Transactions))
	}
	for _, tx := range block.Transactions[2:] {
		if !contract.ResultTag(tx) {
			t.Fatal("unrecognized market settlement")
		}
	}
	want := new(big.Int)
	for _, s := range []string{review.NetworkGas, review.ExecutionGas, review.ResultGas} {
		d, err := common.NewDecimalFromString(s, int(acctGasPrec))
		planOK(t, err)
		want.Add(want, d.Value)
	}
	reward := block.Transactions[0].TxOut[0].Assets
	if len(reward) != 1 || reward[0].Name.Ticker != "gas" || reward[0].Amount.Value.Cmp(want) != 0 {
		t.Fatalf("unexpected miner revenue %v, wanted %s atomic GAS", reward, want)
	}
	n.accept(t, ledger, block)
	n.pool.RemoveTransaction(pending[0].Tx, false)
	liveReady(t, r.f, r.c)
	record, err := r.c.NativeTTransaction(ctx, signed.TxID())
	if err != nil {
		t.Fatalf("read receipt %s: %v", q.Action, err)
	}
	if record.Block != n.tip() || n.submits.Load() != before+1 {
		t.Fatal("market submission lost or repeated")
	}
	if record.MarketState != state {
		t.Fatalf("unexpected market receipt %s: got %q, want %q", q.Action, record.MarketState, state)
	}
	return review
}

func marketBalance(t *testing.T, r *planChainRun, w *xap.HostWallet, ticker, mode string) int64 {
	t.Helper()
	var sum big.Int
	if mode == "T" {
		p, err := r.c.NativeTOutputs(t.Context(), w.Address(), nil, 32)
		planOK(t, err)
		if p.Next != nil {
			t.Fatal("incomplete balance page")
		}
		for _, u := range p.Coins {
			for _, a := range u.Previous.Output.Assets {
				if a.Name.Ticker == ticker {
					sum.Add(&sum, a.Amount.Value)
				}
			}
		}
	} else {
		restore := r.c.RestoreNativeM
		if mode == "C" {
			restore = r.c.RestoreNativeC
		}
		s, err := restore(t.Context(), w)
		planOK(t, err)
		for _, u := range s.Coins {
			for _, a := range u.Assets {
				if a.Name.Ticker == ticker {
					sum.Add(&sum, a.Amount)
				}
			}
		}
	}
	if !sum.IsInt64() {
		t.Fatal("market quantity overflow")
	}
	return sum.Int64()
}

// Real BTC and Geth observations, two SDK wallets, a PoS miner, contract
// execution and a separate native/market replay. No preselected proof shapes.
func TestAccountPlanMarket(t *testing.T) {
	old := common.CHAIN
	common.CHAIN = common.ChainRegtest
	t.Cleanup(func() { common.CHAIN = old })
	k := paymentKeys(t)
	pos := newPlanPOS(t)
	pos.market = &planMarketNode{}
	r := planBasketsWithin(t, 0, nil, 1, pos, "", k.Set, k.Set, k.C, txscript.PlanFull{Baskets: k.Baskets})
	_, importB, _ := offlineAccountReader(t)
	a := r.f.host
	const ticker = "xapmarket"
	marketWallets(t, r, importB(), ticker)
	list := func(run *planChainRun, w *xap.HostWallet) []indexapi.MarketRow {
		t.Helper()
		rows, heads, e := run.c.Markets(t.Context(), w, "*")
		planOK(t, e)
		if heads.Native != run.native.tip() {
			t.Fatal("market view drift")
		}
		return rows
	}
	order := func(w *xap.HostWallet, q xap.MarketOrder) string {
		t.Helper()
		q.Ticker = ticker
		state := "marketDone"
		switch q.Action {
		case "sell", "buy":
			state = "marketFilled"
			if q.Template == template.TemplateLimitOrder && q.Action == "sell" {
				state = "marketOpen"
			}
		case "cancel":
			state = "marketCancel"
		}
		return settleMarket(t, r, w, q, state).ContractID
	}
	const limit = template.TemplateLimitOrder
	const amm = template.TemplateAMM
	book := order(a, xap.MarketOrder{Template: limit, Action: "deploy", Mode: "T"})
	order(importB(), xap.MarketOrder{Contract: book, Template: limit, Action: "sell", Mode: "C", Amount: "1000", Price: "100"})
	checkAsk := func(run *planChainRun, left string) string {
		t.Helper()
		for _, o := range list(run, importB()) {
			if o.Contract == book && o.Side == "sell" && o.Mine && o.Mode == "C" && o.Amount == left && o.Price == "100" && o.Order != "" {
				return o.Order
			}
		}
		t.Fatalf("C ask not restored at quantity %s", left)
		return ""
	}
	id := checkAsk(r, "1000")
	// A review from the previous tip must not cancel a newly partial fill.
	stale, err := r.c.PreviewMarket(t.Context(), importB(), xap.MarketOrder{Contract: book, Ticker: ticker, Template: limit, Action: "cancel", Mode: "C", Order: id}, nil)
	planOK(t, err)
	if stale.Review().Remaining != "1000" {
		t.Fatal("original order quantity not reviewed")
	}
	order(a, xap.MarketOrder{Contract: book, Template: limit, Action: "buy", Mode: "M", Amount: "400", Price: "100"})
	if checkAsk(r, "600") != id || marketBalance(t, r, a, ticker, "M") != 400 || marketBalance(t, r, importB(), ticker, "C") != 1000 {
		t.Fatal("wrong partial fill")
	}
	before := r.native.submits.Load()
	if sig, err := r.c.SignMarket(t.Context(), importB(), stale, nil); !errors.Is(err, indexapi.ErrChanged) || sig.TxID() != "" || r.native.submits.Load() != before {
		t.Fatalf("stale market review signed or submitted: %v", err)
	}
	checkState := func(run *planChainRun, state string) {
		t.Helper()
		rows, err := run.c.ReadActivity(t.Context(), importB(), envelope.PlanNative)
		planOK(t, err)
		for _, row := range rows {
			if row.Height == 37 && row.Action == "marketCall" && row.State == state {
				return
			}
		}
		t.Fatalf("missing ask status %q", state)
	}
	checkState(r, "marketPartial")
	peer := r.peer(t)
	peer.native.follow(t, r.native)
	peer.replay(t)
	checkState(peer, "marketPartial")
	if checkAsk(peer, "600") != id {
		t.Fatal("order changed on cold replay")
	}
	order(importB(), xap.MarketOrder{Contract: book, Template: limit, Action: "cancel", Mode: "C", Order: id})
	checkState(r, "marketReturn")
	if marketBalance(t, r, importB(), ticker, "C") != 1600 || marketBalance(t, r, importB(), ticker, "T") != 0 {
		t.Fatal("cancel did not restore C")
	}
	for _, o := range list(r, importB()) {
		if o.Order != "" {
			t.Fatal("cancelled order still active")
		}
	}
	pool := order(a, xap.MarketOrder{Template: amm, Action: "deploy", Mode: "T", Amount: "300", Sats: "30000"})
	order(a, xap.MarketOrder{Contract: pool, Template: amm, Action: "add", Mode: "M", Amount: "300", Sats: "30000"})
	read := func() indexapi.MarketRow {
		t.Helper()
		for _, o := range list(r, a) {
			if o.Contract == pool && o.Order == "" {
				return o
			}
		}
		t.Fatal("missing pool")
		return indexapi.MarketRow{}
	}
	lp := read()
	if !lp.Ready || lp.Mode != "M" || lp.Reserve != "300" || lp.Sats != "30000" || lp.Owned == "" || lp.Owned == "0" || marketBalance(t, r, a, ticker, "M") != 100 {
		t.Fatalf("wrong funded pool %+v", lp)
	}
	// The entire remaining M basket is tendered. The slippage refund
	// must reappear as M and be usable by the successful sale below.
	settleMarket(t, r, a, xap.MarketOrder{Ticker: ticker, Contract: pool, Template: amm, Action: "sell", Mode: "M", Amount: "100", Minimum: "999999"}, "marketReturn")
	if now := read(); now.Reserve != lp.Reserve || now.Sats != lp.Sats || now.Owned != lp.Owned || marketBalance(t, r, a, ticker, "M") != 100 || marketBalance(t, r, a, ticker, "T") != 0 {
		t.Fatal("slippage changed reserves or returned the wrong receipt")
	}
	order(a, xap.MarketOrder{Contract: pool, Template: amm, Action: "buy", Mode: "C", Sats: "2000", Minimum: "1"})
	bought := marketBalance(t, r, a, ticker, "C")
	if bought <= 1 || marketBalance(t, r, a, ticker, "T") != 0 {
		t.Fatal("C swap not recovered")
	}
	order(a, xap.MarketOrder{Contract: pool, Template: amm, Action: "sell", Mode: "C", Amount: "1", Minimum: "1"})
	if marketBalance(t, r, a, ticker, "C") != bought-1 {
		t.Fatal("C change mismatch")
	}
	order(a, xap.MarketOrder{Contract: pool, Template: amm, Action: "sell", Mode: "M", Amount: "20", Minimum: "1"})
	if marketBalance(t, r, a, ticker, "M") != 80 {
		t.Fatal("M change mismatch")
	}
	order(a, xap.MarketOrder{Contract: pool, Template: amm, Action: "buy", Mode: "T", Sats: "2000", Minimum: "1"})
	if marketBalance(t, r, a, ticker, "T") < 2 {
		t.Fatal("T swap not recovered")
	}
	order(a, xap.MarketOrder{Contract: pool, Template: amm, Action: "sell", Mode: "T", Amount: "1", Minimum: "1"})
	shares, err := common.NewDecimalFromString(lp.Owned, template.MaxPriceDivisibility)
	planOK(t, err)
	shares.Value.Quo(shares.Value, big.NewInt(2))
	if shares.Sign() <= 0 {
		t.Fatal("insufficient LP shares to exercise a partial redemption")
	}
	order(a, xap.MarketOrder{Contract: pool, Template: amm, Action: "remove", Mode: "M", Amount: shares.String()})
	balances := func() (int64, int64, int64) {
		return marketBalance(t, r, a, ticker, "M"), marketBalance(t, r, a, ticker, "C"), marketBalance(t, r, a, ticker, "T")
	}
	preM, preC, preT := balances()
	if preM <= 80 {
		t.Fatal("LP assets not returned to M")
	}
	remaining := read()
	if remaining.Mode != "M" || remaining.Owned == lp.Owned || remaining.Owned == "" || remaining.Owned == "0" {
		t.Fatal("remaining LP payout lost its mode")
	}
	reserve, err := strconv.ParseInt(remaining.Reserve, 10, 64)
	planOK(t, err)
	quantity := func(assets wire.TxAssets) int64 {
		for _, asset := range assets {
			if asset.Name.String() == "xap:f:"+ticker {
				if asset.Amount.Precision != 0 || !asset.Amount.Value.IsInt64() || asset.Amount.Sign() <= 0 {
					t.Fatal("invalid market settlement quantity")
				}
				return asset.Amount.Value.Int64()
			}
		}
		return 0
	}
	custody := func() int64 {
		var sum int64
		for id, coin := range pos.market.coins {
			if pos.market.owners[id] == pool {
				sum += quantity(coin.Assets)
			}
		}
		return sum
	}
	// The two rounded partial redemption shares leave one unit in custody
	// above the LP reserve. The deployer's share of that unit rounds down.
	held := custody()
	if reserve <= 0 || held != reserve+1 || preM+preC+preT+held != 400 {
		t.Fatalf("before close M=%d C=%d T=%d custody=%d reserve=%d", preM, preC, preT, held, reserve)
	}
	invoice, err := r.c.NativeMInvoice(t.Context(), a)
	planOK(t, err)
	lpScript, err := wire.MarketLock(r.f.script, append([]byte{'M'}, invoice.View[:]...))
	planOK(t, err)
	pub, err := hex.DecodeString(common.GetBootstrapPubKeyForChain("regtest"))
	planOK(t, err)
	bootstrap, err := idx.PubKeyBytesToP2TRAddress(pub, r.native.node.ChainParams())
	planOK(t, err)
	bootScript := acctScript(t, bootstrap, &btc.RegressionNetParams)
	parent := r.native.tip()
	order(a, xap.MarketOrder{Contract: pool, Template: amm, Action: "close", Mode: "T"})
	tip := r.native.tip()
	block, err := r.native.node.BlockByHeight(int32(tip.Height))
	planOK(t, err)
	msg := block.MsgBlock()
	if tip.Height != parent.Height+1 || *block.Hash() != tip.Hash || msg.Header.PrevBlock != parent.Hash || len(msg.Transactions) < 3 {
		t.Fatal("unexpected pool close block")
	}
	var paidM, paidBoot int64
	for _, tx := range msg.Transactions[2:] {
		if !contract.ResultTag(tx) {
			t.Fatal("extra call in pool close block")
		}
		for _, out := range tx.TxOut {
			amount := quantity(out.Assets)
			switch {
			case amount == 0:
				continue
			case bytes.Equal(out.PkScript, lpScript) && paidM == 0:
				paidM = amount
			case bytes.Equal(out.PkScript, bootScript) && paidBoot == 0:
				paidBoot = amount
			default:
				t.Fatal("unexpected or repeated pool close recipient")
			}
		}
	}
	postM, postC, postT := balances()
	left := custody()
	t.Logf("S%d close custody=%d->%d reserve=%d LP=%d bootstrap=%d M=%d->%d C=%d->%d T=%d->%d total=%d",
		tip.Height, held, left, reserve, paidM, paidBoot, preM, postM, preC, postC, preT, postT, postM+postC+postT+paidBoot)
	if now := read(); !now.Closed || now.Reserve != "" || now.Owned != "" || left != 0 || paidM != reserve || paidBoot != 1 ||
		postM-preM != reserve || postC != preC || postT != preT || postM+postC+postT+paidBoot != 400 {
		t.Fatalf("incorrect pool close settlement %+v", now)
	}
	// This sale consumes both the earlier cancellation and private change.
	order(importB(), xap.MarketOrder{Contract: book, Template: limit, Action: "sell", Mode: "C", Amount: "1200", Price: "100"})
	if nextID := checkAsk(r, "1200"); nextID == id || marketBalance(t, r, importB(), ticker, "C") != 400 {
		t.Fatal("second C order is not independent")
	}
	order(a, xap.MarketOrder{Contract: book, Template: limit, Action: "close", Mode: "T"})
	if marketBalance(t, r, importB(), ticker, "C") != 1600 || marketBalance(t, r, importB(), ticker, "T") != 0 {
		t.Fatal("close must restore C to the other owner")
	}

	peer.native.follow(t, r.native)
	peer.replay(t)
	snapshot := list(r, a)
	if !reflect.DeepEqual(snapshot, list(peer, a)) {
		t.Fatal("independent template replay disagrees")
	}
	r.reopenNative(t)
	checkState(r, "marketReturn")
	if !reflect.DeepEqual(snapshot, list(r, a)) {
		t.Fatal("market state changed after reopen")
	}
	if _, err := r.c.NativeTSupply(t.Context(), ticker); err != nil {
		t.Fatal(err)
	}
	activities, err := r.c.ReadActivity(t.Context(), a, envelope.PlanNative)
	planOK(t, err)
	if len(activities) < 5 {
		t.Fatal("missing native market history")
	}
}
