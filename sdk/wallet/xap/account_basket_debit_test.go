//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && (darwin || linux)

package xap_test

import (
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// A single C payer deducts two amounts into one private output on each
// external chain. Keep the same allocation for BTC F and ETH M. Spend
// each output, including a native C credit between two local recipients.
func TestAccountBasketDebit(t *testing.T) {
	t1 := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}
	c1 := txcore.BasketRow{Tier: txcore.TierAmountHidden, Entries: 1}
	m1 := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 1}
	f1 := txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 1}
	m2 := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 2}
	f2 := txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 2}
	first := txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{{Tier: c1.Tier, Entries: 1}}, Transparent: []int{1}}
	reveal := txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{{Tier: m2.Tier, Entries: 2}}, Transparent: []int{2}}
	keys := basketVerifiers(t, first, reveal)
	for _, layout := range []txcore.BasketLayout{
		{CDebits: 2, Outputs: []txcore.BasketRow{f2}},
		{CDebits: 2, Outputs: []txcore.BasketRow{m2}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{t1, c1, m1, f1}},
	} {
		key, err := txcore.NewAccountFDevelopment(layout, liveBudget)
		planOK(t, err)
		keys = append(keys, key)
	}
	set, err := txcore.NewSemiVerifiers(keys...)
	planOK(t, err)
	t.Logf("C basket parameter digest %s", set.AccountKey())
	params, pin, err := txcore.PrepareCDevelopment(liveBudget)
	planOK(t, err)
	p, err := txcore.LoadCDevelopment(liveBudget, params, pin)
	planOK(t, err)
	r := planBaskets(t, nil, 1, newPlanPOS(t), "", set, set, &p.CVerifier)
	runBasketDebit(t, r, set, p, nil)
}

func runBasketDebit(t *testing.T, r *planChainRun, set *txcore.SemiVerifiers, p *txcore.CProver, cold func()) {
	ctx := t.Context()
	f, n := r.f, r.native
	wallet := func() *xap.HostWallet {
		w, e := xap.NewHostWallet(f.root, 0)
		planOK(t, e)
		return w
	}
	const token = "xapbirch"
	units := func(g, b int64) []txcore.TieredPublicAsset {
		a := []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(g)}}
		if b > 0 {
			a = append(a, txcore.TieredPublicAsset{Ticker: token, Amount: big.NewInt(b)})
		}
		return a
	}
	planLocalMint(t, r, acctTerms(token, 100))
	n.confirm(t, r.replay(t))
	source := payPlanItem(t, r, 128, true, "", units(500, 50))
	claimPlanItem(t, r, source, "")
	funding, err := r.c.BTCTransaction(ctx, source.HostTxID)
	planOK(t, err)
	r.spend = acctSpend{prev: funding.Host.Original, vout: 0}
	r.ethThrough(t, 129)
	r.replay(t)
	btc, err := wallet().BTCMInvoice(r.x)
	planOK(t, err)
	view := acctReady(t, f, r.c, 135)
	eth, err := wallet().ETHMInvoice(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, view.Instance, r.g.network.Genesis)
	planOK(t, err)
	full, err := wallet().AccountFRecipient(r.x)
	planOK(t, err)
	payBTC := func(s *xap.SignedBTCAccount, h int, fee int64) indexapi.AccountEvent {
		t.Helper()
		ev := sendAcct(t, f, r.c, s, h)
		checkAcctFee(t, ev, acctGas(fee), true)
		r.spend = acctChange(t, f, s)
		return ev
	}
	payETH := func(d *xap.ETHBasketDraft, h uint64, fee int64) indexapi.ETHEvent {
		t.Helper()
		nonce, e := indexapi.DecimalUint(d.Quote().Nonce)
		planOK(t, e)
		s, e := wallet().SignETHBasket(ctx, r.c, r.g.network, d, ethMBudget(nonce))
		planOK(t, e)
		return r.sendETHM(t, s, h, fee, true)
	}
	host := func() []xap.BitcoinFeeInput {
		return []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}}
	}
	budget := xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}
	b, err := r.c.SignBTCC(ctx, wallet(), p, xap.BTCCRequest{
		Funding: host(), Budget: budget, ToC: &btc, Ticker: "gas", Amount: acctGas(100), GasFee: acctGas(30),
		More: []xap.BTCCPayment{{ToC: &btc, Ticker: token, Amount: big.NewInt(50)}},
	})
	planOK(t, err)
	payBTC(b, 136, 30)
	d, err := r.c.PrepareETHC(ctx, wallet(), p, xap.ETHCRequest{
		ToC: &eth, Ticker: "gas", Amount: acctGas(100), GasFee: acctGas(30),
		More: []xap.ETHCPayment{{ToC: &eth, Ticker: token, Amount: big.NewInt(50)}},
	})
	planOK(t, err)
	payETH(d, 130, 30)
	checkC := func(gas, birch int64) {
		t.Helper()
		for _, u := range units(gas, birch) {
			left, e := r.c.RestoreBTCC(ctx, wallet(), p.CVerifier, u.Ticker, 1)
			planOK(t, e)
			right, e := r.c.RestoreETHC(ctx, wallet(), p.CVerifier, u.Ticker, 1)
			planOK(t, e)
			if left.Spendable.Cmp(u.Amount) != 0 || right.Spendable.Cmp(u.Amount) != 0 {
				t.Fatalf("%s C balances BTC=%v ETH=%v want %v", u.Ticker, left.Spendable, right.Spendable, u.Amount)
			}
		}
	}
	checkC(100, 50)
	debit := &xap.BasketCFunds{Assets: units(30, 10), Verifier: p.CVerifier}
	req := xap.BTCBasketRequest{DebitC: debit, Funding: host(), Budget: budget, GasFee: acctGas(70),
		Outputs: []xap.BTCBasketRecipient{{ToF: &full, Assets: units(30, 10)}}}
	b, err = r.c.ProtocolBTCBasket(t, wallet(), set, req)
	planOK(t, err)
	paid := payBTC(b, 137, 70)
	// Replace the C debit with an empty block, then mine the same signed
	// original on a different branch before touching the ETH balances.
	included := acctReady(t, f, r.c, 137)
	f.node.call(t, ctx, "", "invalidateblock", []any{paid.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	empty := acctReady(t, f, r.c, 137)
	if included.Head != paid.Block || empty.Head == paid.Block || new(big.Int).Sub(included.Fees, empty.Fees).Cmp(acctGas(70)) != 0 {
		t.Fatal("replacing the C debit did not reverse exactly 70 GAS")
	}
	checkC(100, 50)
	revoked, err := r.c.RestoreAccountF(ctx, wallet(), r.x.Chain, 1)
	planOK(t, err)
	if len(revoked.Outputs) != 0 || len(revoked.Spendable) != 0 || len(revoked.Immature) != 0 {
		t.Fatal("orphaned C-funded F receipt survived")
	}
	miner, _, _ := offlineAccountReader(t)
	f.node.call(t, ctx, "", "invalidateblock", []any{empty.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{miner, []string{hex.EncodeToString(b.Bytes())}}, nil)
	remined := acctReady(t, f, r.c, 137)
	repeat := acctTx(t, r.c, remined, b.HostTxID())
	checkAcctFee(t, repeat, acctGas(70), true)
	if repeat.Block == paid.Block || repeat.Block != remined.Head || repeat.TxID != paid.TxID || remined.Fees.Cmp(included.Fees) != 0 ||
		!reflect.DeepEqual(repeat.Result, paid.Result) {
		t.Fatal("re-inclusion changed the C debit identity, fee or F receipt")
	}
	d, err = r.c.ProtocolETHBasket(t, wallet(), set, xap.ETHBasketRequest{DebitC: debit, ToM: &eth, Assets: units(30, 10), GasFee: acctGas(45)})
	planOK(t, err)
	received := payETH(d, 131, 45)
	checkDebit := func(res account.Result, hidden bool, fee int64) envelope.OutPoint {
		t.Helper()
		if len(res.Consumed) != 0 || len(res.Changes) != 1 || len(res.BasketDebits) != 2 ||
			res.BasketDebits[0].DeployID == res.BasketDebits[1].DeployID || res.Minimum.Cmp(acctGas(fee)) != 0 ||
			len(res.Created) != 1 || !res.Created[0].ValidTier(hidden) {
			t.Fatal("expected two C deductions, one fee, one whole basket and no basket inputs")
		}
		return res.Created[0].Previous.ID
	}
	fPoint := checkDebit(repeat.Result, true, 70)
	mPoint := checkDebit(received.Result, false, 45)
	checkC(70, 40)
	btcF, err := r.c.RestoreAccountF(ctx, wallet(), r.x.Chain, 1)
	planOK(t, err)
	initialM, err := r.c.RestoreETHBaskets(ctx, wallet(), 1)
	planOK(t, err)
	checkOpened := func(id envelope.OutPoint, holdings xap.BasketWallet) {
		t.Helper()
		if len(holdings.Outputs) != 1 || holdings.Outputs[0].Point != id || len(holdings.Spendable) != 2 ||
			holdings.Spendable["gas"] == nil || holdings.Spendable["gas"].Cmp(acctGas(30)) != 0 ||
			holdings.Spendable[token] == nil || holdings.Spendable[token].Cmp(big.NewInt(10)) != 0 {
			t.Fatal("reopening C-funded basket lost an asset")
		}
	}
	checkOpened(fPoint, btcF)
	checkOpened(mPoint, initialM)
	d, err = r.c.PrepareETHBasket(ctx, wallet(), set, xap.ETHBasketRequest{Points: []envelope.OutPoint{mPoint},
		ToT: eth.Address, Assets: units(30, 10), GasFee: acctGas(55)})
	planOK(t, err)
	opened := payETH(d, 132, 55)
	if len(opened.Result.Consumed) != 1 || opened.Result.Consumed[0] != mPoint || len(opened.Result.Created) != 0 {
		t.Fatal("ETH did not consume the full M receipt")
	}
	native, err := r.c.NativeMInvoice(ctx, wallet())
	planOK(t, err)
	const splitFee = 100 + 5 + 10 + 25 + 50 + wantCrossFee
	b, err = r.c.ProtocolBTCBasket(t, wallet(), set, xap.BTCBasketRequest{FPoints: []envelope.OutPoint{fPoint},
		Funding: host(), Budget: budget, GasFee: acctGas(splitFee), Outputs: []xap.BTCBasketRecipient{
			{ToT: f.addr, Assets: units(1, 0)}, {ToNativeC: &native, Assets: units(27, 0)}, {ToM: &btc, Assets: units(2, 0)},
		}})
	planOK(t, err)
	mixed := payBTC(b, 138, splitFee)
	out := mixed.Result
	if len(out.Consumed) != 1 || out.Consumed[0] != fPoint || len(out.BasketCredits) != 1 ||
		out.BasketCredits[0].Ordinal != 1 || out.BasketCredits[0].Destination != account.PlanNativeChain ||
		len(out.Created) != 2 || !out.Created[0].ValidTier(false) || out.Created[0].Previous.Num != 2 ||
		!out.Created[1].ValidTier(true) || out.Created[1].Previous.Num != 3 {
		t.Fatal("mixed payment lost the original ordinal, local M receipt or F return")
	}
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 144)
	r.replay(t)
	incoming, err := r.c.NativeCDeposits(ctx, f.addr, nil, 1)
	planOK(t, err)
	if incoming.Total != 1 || len(incoming.Rows) != 1 || incoming.Rows[0].Index != 1 || incoming.Rows[0].Event.TxID != mixed.TxID {
		t.Fatal("native C deposit missing from mixed payment")
	}
	anchor, err := incoming.Rows[0].Anchor(1)
	planOK(t, err)
	member := sendPlanAnchor(t, r, anchor, false)
	n.accept(t, r.replay(t), n.templates(t, n.pool)(anchor))
	n.pool.RemoveTransaction(member, false)
	r.replay(t)
	before := n.submits.Load()
	if _, e := r.c.BroadcastBTCAnchor(ctx, anchor); !errors.Is(e, indexapi.ErrChanged) || n.submits.Load() != before {
		t.Fatalf("duplicate C registration reached the pool or returned the wrong status: %v", e)
	}
	use := xap.NativeMRequest{Source: wire.OutPoint{Hash: anchor.TxHash()}, ToT: f.addr}
	if early, e := r.c.SignNativeM(ctx, wallet(), use); early != nil || !errors.Is(e, indexapi.ErrNotReady) {
		t.Fatalf("immature native C spend: %v", e)
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	arrived, err := r.c.RestoreNativeC(ctx, wallet())
	planOK(t, err)
	if len(arrived.Coins) != 1 || arrived.Coins[0].OutPoint != use.Source || len(arrived.Coins[0].Assets) != 1 ||
		arrived.Coins[0].Assets[0].Amount.Cmp(acctGas(27)) != 0 {
		t.Fatal("mixed C receipt did not open at registration output zero")
	}
	refund := payNativeM(t, r, wallet(), use, 25)
	r.dir = t.TempDir()
	if cold != nil {
		cold()
	}
	r.reopenNative(t)
	checkC(70, 40)
	nativeT, err := r.c.NativeTOutputs(ctx, f.addr, nil, 2)
	planOK(t, err)
	if len(nativeT.Coins) != 1 || nativeT.Coins[0].OutPoint != refund || len(nativeT.Coins[0].Previous.Output.Assets) != 1 ||
		nativeT.Coins[0].Previous.Output.Assets[0].Name.Ticker != "gas" || nativeT.Coins[0].Previous.Output.Assets[0].Amount.Value.Cmp(acctGas(2)) != 0 {
		t.Fatal("native C spend did not return 27 minus 25 GAS to T")
	}
	for _, u := range units(500-100-30-45-55+30, 10) {
		supply, _, e := r.c.AccountSupply(ctx, u.Ticker)
		planOK(t, e)
		if supply.Ethereum.Spendable.Cmp(u.Amount) != 0 {
			t.Fatalf("ETH T %s after reopening: got %v, want %v", u.Ticker, supply.Ethereum.Spendable, u.Amount)
		}
	}
	spent, err := r.c.RestoreNativeC(ctx, wallet())
	planOK(t, err)
	btcM, err := r.c.RestoreBTCBaskets(ctx, wallet(), 1)
	planOK(t, err)
	ethM, err := r.c.RestoreETHBaskets(ctx, wallet(), 1)
	planOK(t, err)
	change, err := r.c.RestoreAccountF(ctx, wallet(), r.x.Chain, 1)
	planOK(t, err)
	if spent.Received != 1 || spent.Spent != 1 || len(spent.Coins)+len(ethM.Outputs) != 0 ||
		len(btcM.Outputs) != 1 || btcM.Outputs[0].Point != out.Created[0].Previous.ID || btcM.Spendable["gas"] == nil || btcM.Spendable["gas"].Cmp(acctGas(2)) != 0 ||
		len(change.Outputs) != 1 || change.Outputs[0].Point != out.Created[1].Previous.ID || change.Spendable[token] == nil || change.Spendable[token].Cmp(big.NewInt(10)) != 0 {
		t.Fatal("replay lost a local return or resurrected a spent receipt")
	}
}
