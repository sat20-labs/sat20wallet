//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && (darwin || linux)

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// T and C cross-chain account flows. Each exported item registers once.
// Both native credits can fund the same local spend.
func TestAccountCrossC(t *testing.T) {
	ctx := t.Context()
	k := paymentKeys(t)
	p := k.Prover
	r := paymentPlan(t, k, 8*time.Minute)
	n, f := r.native, r.f
	n.confirm(t, r.replay(t))
	r.replay(t)
	wallet := func() *xap.HostWallet { w, err := xap.NewHostWallet(f.root, 0); planOK(t, err); return w }
	invoice, err := wallet().BTCMInvoice(r.x)
	planOK(t, err)
	st, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	code, err := wallet().ETHMInvoice(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, st.Instance, r.g.network.Genesis)
	planOK(t, err)
	const cost = 25 + wantCrossFee
	const (
		reallocateFee = 2*100 + 2*50
		twoChanges    = 2*100 + 3*50
		fundedMerge   = reallocateFee + 10 + 5 // two F rows in and out, T payer and refund
		extraF        = 2*reallocateFee + twoChanges + 250 + 2*fundedMerge
	)
	const toC = 20 + wantCrossFee
	const hidden = 30 + wantCrossFee
	checkCredit := func(result account.Result, fromC bool, amount int64, chain uint32) {
		t.Helper()
		e := result.Confidential
		if !result.Accepted() || e == nil || e.Transfer.Destination != chain || !e.Transfer.ToC || e.Transfer.FromC != fromC ||
			e.Credit != e.Transfer.Receipt.Delta || e.Credit == ([32]byte{}) {
			t.Fatal("missing single C credit commitment")
		}
		if fromC {
			if len(result.Changes) != 1 || e.Transfer.Public != nil || result.Minimum.Cmp(acctGas(hidden)) != 0 {
				t.Fatal("C to C must hide quantity and debit only T fees")
			}
		} else if len(result.Changes) != 2 || e.Transfer.Public == nil || e.Transfer.Public.Cmp(acctGas(amount)) != 0 ||
			result.Changes[1].Delta.Cmp(acctGas(-amount)) != 0 || result.Minimum.Cmp(acctGas(toC)) != 0 {
			t.Fatal("T to foreign C must charge principal and fees once")
		}
	}
	checkDebit := func(result account.Result, amount int64, target uint32) {
		t.Helper()
		e := result.Confidential
		if !result.Accepted() || len(result.Changes) != 1 || e == nil || e.Transfer.Destination != target || e.Transfer.Public == nil ||
			e.Transfer.Public.Cmp(acctGas(amount)) != 0 || e.Transfer.ToC || !e.Transfer.FromC || result.Minimum.Cmp(acctGas(cost)) != 0 {
			t.Fatal("C departure must only charge T GAS and debit C")
		}
	}
	btc := func(q xap.BTCCRequest, h int, amount, fee int64) indexapi.AccountEvent {
		t.Helper()
		q.Ticker, q.Amount, q.GasFee = "gas", acctGas(amount), acctGas(fee)
		q.Funding = []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}}
		q.Budget = xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}
		if q.FromC && (h == 117 || h == 118) {
			short := q
			short.GasFee = acctGas(fee - 1)
			if bad, err := r.c.SignBTCC(ctx, wallet(), p, short); bad != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
				t.Fatalf("underpriced cross-chain payment: %v", err)
			}
		}
		if h == 118 {
			// The two foreign outputs total 600. A self-payment leaving
			// only 599 available must not finance the last output.
			short := q
			short.Amount = acctGas(1001 + extraF)
			if bad, err := r.c.SignBTCC(ctx, wallet(), p, short); bad != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
				t.Fatalf("same-transaction BTC C credit financed a debit: %v", err)
			}
		}
		var signed *xap.SignedBTCAccount
		var err error
		if q.Input != nil || slices.ContainsFunc(q.More, func(row xap.BTCCPayment) bool { return row.ToNativeF != nil }) {
			signed, err = r.c.ProtocolBTCC(t, wallet(), p, q)
		} else {
			signed, err = r.c.SignBTCC(ctx, wallet(), p, q)
		}
		planOK(t, err)
		if len(q.More) > 0 || q.ToNativeM != nil || q.ToNativeC != nil || q.ToETHC != nil || q.ToETHM != nil || q.ToETH != ([20]byte{}) || len(q.ToNative) != 0 || q.ToNativeF != nil {
			host, err := indexapi.ReadBTCOriginal(signed.HostTxID(), signed.Bytes())
			planOK(t, err)
			raw, added, err := accountbtc.CCarrier(host, acctMaxData)
			planOK(t, err)
			t.Logf("BTC cross h=%d XAP payload=%d B added=%d B host=%d B signed=%d B", h, len(raw), added, host.SerializeSize()-added, host.SerializeSize())
		}
		event := sendAcct(t, f, r.c, signed, h)
		checkAcctFee(t, event, acctGas(fee), true)
		r.spend = acctChange(t, f, signed)
		r.replay(t)
		return event
	}
	btc(xap.BTCCRequest{ToC: &invoice}, 116, 7700+extraF, 20)
	// Slot zero is a local self-payment. Its debit is visible to every
	// later proof, its credit only to subsequent transactions.
	checkSelf := func(r account.Result, count int) {
		t.Helper()
		e := r.CAt(0)
		if !r.Accepted() || len(r.Changes) != 1 || len(r.CExtras) != count || e == nil || !e.Transfer.FromC || !e.Transfer.ToC ||
			e.Transfer.Destination != 0 || e.Transfer.From != e.Transfer.To || e.Before == e.Debit {
			t.Fatal("wrong local C self-payment or repeated fee")
		}
		debit, err := encryption.SubCommitments(e.Before, e.Transfer.Receipt.Delta)
		planOK(t, err)
		if debit != e.Debit {
			t.Fatal("self-payment omitted its debit")
		}
		prev := e
		for i := 1; i <= count; i++ {
			x := r.CAt(i)
			if !x.Transfer.FromC || x.Before != prev.Debit || x.Transfer.Destination == 0 ||
				x.Transfer.ToC && (x.Transfer.Public != nil || x.Credit != x.Transfer.Receipt.Delta || x.Credit == ([32]byte{})) {
				t.Fatal("incorrect C proof order or foreign increment")
			}
			prev = x
		}
		credit, err := encryption.AddCommitments(prev.Debit, e.Transfer.Receipt.Delta)
		planOK(t, err)
		if credit != e.Credit {
			t.Fatal("self-payment credited before the last debit")
		}
	}
	toEth := btc(xap.BTCCRequest{FromC: true, ToC: &invoice, More: []xap.BTCCPayment{
		{Ticker: "gas", FromC: true, ToETH: r.g.payer, Amount: acctGas(6100)},
	}}, 117, 1, cost+10)
	cETH := btc(xap.BTCCRequest{FromC: true, ToC: &invoice, More: []xap.BTCCPayment{
		{Ticker: "gas", FromC: true, ToETHC: &code, Amount: acctGas(250)},
		{Ticker: "gas", FromC: true, ToETHC: &code, Amount: acctGas(350)},
	}}, 118, 1, 20+3*10+2*wantCrossFee)
	toNative := btc(xap.BTCCRequest{FromC: true, ToNative: f.script}, 119, 1000+extraF, cost)
	tETH := btc(xap.BTCCRequest{ToETHC: &code}, 120, 300, toC)
	checkSelf(cETH.Result, 2)
	if cETH.Result.CAt(1).Transfer.Destination != accounteth.Chain || cETH.Result.CAt(2).Transfer.Destination != accounteth.Chain ||
		cETH.Result.CAt(1).Credit == cETH.Result.CAt(2).Credit {
		t.Fatal("same-invoice increments must be independent")
	}
	checkCredit(tETH.Result, false, 300, accounteth.Chain)
	checkSelf(toEth.Result, 1)
	if out := toEth.Result.CAt(1).Transfer; out.Destination != accounteth.Chain || out.ToC || out.Public == nil || out.Public.Cmp(acctGas(6100)) != 0 {
		t.Fatal("wrong public ETH target in slot one")
	}
	checkDebit(toNative.Result, 1000+extraF, account.PlanNativeChain)
	check := func(run *planChainRun, lockedBTC, lockedETH, native, btcNet, ethNet, ethBalance int64) {
		t.Helper()
		stock, _, err := run.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if stock.Bitcoin.InTransit.Cmp(acctGas(lockedBTC)) != 0 || stock.Ethereum.InTransit.Cmp(acctGas(lockedETH)) != 0 ||
			stock.Native.Cmp(acctGas(native)) != 0 || stock.Bitcoin.NetToC.Cmp(acctGas(btcNet)) != 0 ||
			stock.Ethereum.NetToC.Cmp(acctGas(ethNet)) != 0 || stock.Ethereum.Spendable.Cmp(acctGas(ethBalance)) != 0 {
			t.Fatalf("unexpected supply BTC pending=%v ETH pending=%v native=%v BTC C=%v ETH C=%v ETH T=%v", stock.Bitcoin.InTransit, stock.Ethereum.InTransit, stock.Native, stock.Bitcoin.NetToC, stock.Ethereum.NetToC, stock.Ethereum.Spendable)
		}
	}
	check(r, 7400+extraF, 0, 0, 600, 0, 0)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 126)
	for n.node.BestSnapshot().Height+1 < n.node.ChainParams().POSV2Height {
		n.confirm(t, r.replay(t))
	}
	r.replay(t)
	first, err := r.c.ETHTDeposits(ctx, r.g.payer, nil, 1)
	planOK(t, err)
	second, err := r.c.NativeTDeposits(ctx, f.addr, nil, 1)
	planOK(t, err)
	if first.Total != 1 || len(first.Rows) != 1 || len(second.Rows) != 1 || first.Rows[0].Event.TxID != toEth.TxID || first.Rows[0].Index != 1 || second.Rows[0].Event.TxID != toNative.TxID || second.Rows[0].Index != 0 {
		t.Fatal("missing public receipts from BTC C")
	}
	register := func(tx *wire.MsgTx, eth bool) {
		t.Helper()
		if eth {
			ack, err := r.c.BroadcastETHAnchor(ctx, tx)
			planOK(t, err)
			if ack.Result != "submitted" || ack.HostTxID != tx.TxHash().String() {
				t.Fatal("ETH C registration")
			}
		} else {
			sendPlanAnchor(t, r, tx, false)
		}
		n.accept(t, r.replay(t), n.templates(t, n.pool)(tx))
		n.pool.RemoveTransaction(btcutil.NewTx(tx), false)
		r.replay(t)
	}
	if tx, err := first.Rows[0].Anchor(0); err == nil || tx != nil {
		t.Fatal("local payment was eligible for registration")
	}
	for _, row := range []xap.BTCExportProgress{first.Rows[0], second.Rows[0]} {
		tx, err := row.Anchor(row.Index)
		planOK(t, err)
		register(tx, false)
		t.Logf("BTC C transfer payload=%d B added=%d B fee_units=%s", row.PayloadBytes, row.AddedBytes, row.Event.Result.Fee)
	}
	// Discover all original items from the address alone, then register
	// in reverse source order at the same target boundary.
	firstC, err := r.c.ETHCDeposits(ctx, code.Address, nil, 1)
	planOK(t, err)
	if firstC.Total != 3 || len(firstC.Rows) != 1 || firstC.Rows[0].Index != 1 || firstC.Next == nil || firstC.Rows[0].Event.TxID != cETH.TxID || firstC.Rows[0].Registration != nil {
		t.Fatal("missing unregistered BTC C debit")
	}
	if _, err = r.c.ETHTDeposits(ctx, code.Address, firstC.Next, 1); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatal("C cursor reused for T")
	}
	sibling, err := r.c.ETHCDeposits(ctx, code.Address, firstC.Next, 1)
	planOK(t, err)
	if sibling.Total != 3 || len(sibling.Rows) != 1 || sibling.Next == nil || sibling.Rows[0].Index != 2 ||
		sibling.Rows[0].Event.TxID != cETH.TxID || sibling.Rows[0].XAPTxID != firstC.Rows[0].XAPTxID || sibling.Rows[0].Registration != nil {
		t.Fatal("lost second increment at the pagination boundary")
	}
	nextC, err := r.c.ETHCDeposits(ctx, code.Address, sibling.Next, 1)
	planOK(t, err)
	if nextC.Total != 3 || len(nextC.Rows) != 1 || nextC.Rows[0].Index != 0 || nextC.Next != nil || nextC.Rows[0].Event.TxID != tETH.TxID || nextC.Rows[0].Registration != nil {
		t.Fatal("missing unregistered BTC T debit to C")
	}
	for _, row := range []xap.BTCExportProgress{nextC.Rows[0], sibling.Rows[0], firstC.Rows[0]} {
		event := row.Event
		tx, err := row.Anchor(row.Index)
		planOK(t, err)
		register(tx, false)
		progress, err := r.c.TrackBTCExport(ctx, event.TxID, row.Index)
		planOK(t, err)
		if progress.Delivered() || progress.Registration == nil || progress.Registration.Index != row.Index || progress.FirstSpend != 130 {
			t.Fatal("ETH C cannot be credited before E")
		}
		t.Logf("BTC to ETH C fromC=%v payload=%d B added=%d B", event.Result.CAt(int(row.Index)).Transfer.FromC, row.PayloadBytes, row.AddedBytes)
	}
	check(r, 6400, 0, 1000+extraF, 600, 0, 0)
	r.ethThrough(t, 129)
	r.replay(t)
	check(r, 0, 0, 1000+extraF, 600, 300, 6100)
	ethReceived, err := r.c.RestoreETHC(ctx, wallet(), p.CVerifier, "gas", 1)
	planOK(t, err)
	progress, err := r.c.TrackBTCExport(ctx, cETH.TxID, 1)
	planOK(t, err)
	if ethReceived.Spendable.Cmp(acctGas(900)) != 0 || !progress.Delivered() || progress.Ethereum.Height != 129 {
		t.Fatal("ETH C receipts must accumulate at end of E")
	}
	nextETH := uint64(130)
	eth := func(q xap.ETHCRequest, nonce uint64, amount, fee int64) indexapi.ETHEvent {
		t.Helper()
		q.Ticker, q.Amount, q.GasFee = "gas", acctGas(amount), acctGas(fee)
		if nextETH == 132 {
			short := q
			short.Amount = acctGas(101) // only 600 available for 101 + 500
			if bad, err := r.c.PrepareETHC(ctx, wallet(), p, short); bad != nil || !errors.Is(err, indexapi.ErrRequest) {
				t.Fatalf("same-transaction ETH C credit financed a debit: %v", err)
			}
		}
		w := wallet()
		var d *xap.ETHBasketDraft
		var err error
		if q.Input != nil || q.ToNativeF != nil {
			d, err = r.c.ProtocolETHC(t, w, p, q)
		} else {
			d, err = r.c.PrepareETHC(ctx, w, p, q)
		}
		planOK(t, err)
		signed, err := w.SignETHBasket(ctx, r.c, r.g.network, d, ethMBudget(nonce))
		planOK(t, err)
		if len(q.More) > 0 || q.Target != 0 || q.ToBTCC != nil || q.ToBTCM != nil || q.ToNativeM != nil || q.ToNativeC != nil || q.ToNativeF != nil {
			var original types.Transaction
			planOK(t, original.UnmarshalBinary(signed.Bytes()))
			planETHBytes(t, "ETH cross", &original)
		}
		height := nextETH
		nextETH++
		return r.sendETHM(t, signed, height, fee, true)
	}
	toBTC := eth(xap.ETHCRequest{FromC: true, Target: r.x.Chain, PkScript: f.script}, 0, 800, cost)
	checkDebit(toBTC.Result, 800, r.x.Chain)
	check(r, 0, 800, 1000+extraF, 600, -500, 6100-cost)
	eth(xap.ETHCRequest{ToC: &code}, 1, 500, 20)
	cBTC := eth(xap.ETHCRequest{FromC: true, ToC: &code, More: []xap.ETHCPayment{
		{Ticker: "gas", FromC: true, ToBTCC: &invoice, Amount: acctGas(500)},
	}}, 2, 1, hidden+10)
	local := eth(xap.ETHCRequest{FromC: true, Target: account.PlanNativeChain, PkScript: f.script}, 3, 100, cost)
	checkDebit(local.Result, 100, account.PlanNativeChain)
	checkSelf(cBTC.Result, 1)
	if out := cBTC.Result.CAt(1).Transfer; !out.ToC || out.Destination != r.x.Chain {
		t.Fatal("wrong confidential BTC target")
	}
	check(r, 0, 900, 1000+extraF, 600, -100, 2490)
	native, err := r.c.NativeMInvoice(ctx, wallet())
	planOK(t, err)
	tBTC := eth(xap.ETHCRequest{ToBTCC: &invoice, More: []xap.ETHCPayment{
		{Ticker: "gas", ToNativeC: &native, Amount: acctGas(80)},
	}}, 4, 350, 10+2*10+2*wantCrossFee)
	if len(tBTC.Result.Changes) != 3 || len(tBTC.Result.CExtras) != 1 {
		t.Fatal("expected one fee and two T debits")
	}
	for i, units := range []int64{350, 80} {
		x := tBTC.Result.CAt(i)
		if x.Transfer.FromC || !x.Transfer.ToC || x.Transfer.Destination != []uint32{r.x.Chain, account.PlanNativeChain}[i] ||
			x.Credit != x.Transfer.Receipt.Delta || x.Transfer.Public == nil || x.Transfer.Public.Cmp(acctGas(units)) != 0 ||
			tBTC.Result.Changes[i+1].Delta.Cmp(acctGas(-units)) != 0 {
			t.Fatal("wrong T debit or destination")
		}
	}
	check(r, 0, 1330, 1000+extraF, 600, -100, 30)
	r.ethThrough(t, 263)
	r.replay(t)
	third, err := r.c.BTCFromETH(ctx, f.addr, nil, 1)
	planOK(t, err)
	fourth, err := r.c.NativeFromETH(ctx, f.addr, nil, 1)
	planOK(t, err)
	if third.Total != 1 || len(third.Rows) != 1 || len(fourth.Rows) != 1 || third.Rows[0].Event.TxID != toBTC.TxID || fourth.Rows[0].Event.TxID != local.TxID {
		t.Fatal("missing public receipts from ETH C")
	}
	for _, row := range []xap.ETHExportProgress{third.Rows[0], fourth.Rows[0]} {
		tx, err := row.Anchor(0)
		planOK(t, err)
		register(tx, true)
		t.Logf("ETH C transfer calldata=%d B fee=%d GAS", row.PayloadBytes, cost)
	}
	returns, err := r.c.BTCCFromETH(ctx, f.addr, nil, 2)
	planOK(t, err)
	if returns.Total != 2 || len(returns.Rows) != 2 || returns.Next != nil ||
		returns.Rows[0].Event.TxID != cBTC.TxID || returns.Rows[0].Index != 1 || returns.Rows[1].Event.TxID != tBTC.TxID || returns.Rows[1].Index != 0 ||
		returns.Rows[0].Registration != nil || returns.Rows[1].Registration != nil {
		t.Fatal("missing ETH C recipients")
	}
	for _, row := range returns.Rows {
		event := row.Event
		tx, err := row.Anchor(row.Index)
		planOK(t, err)
		register(tx, true)
		progress, err := r.c.TrackETHExport(ctx, event.TxID, row.Index)
		planOK(t, err)
		if progress.Delivered() || progress.Registration == nil || progress.FirstSpend != 133 {
			t.Fatal("BTC C cannot be credited before E")
		}
		t.Logf("ETH to BTC C fromC=%v calldata=%d B", event.Result.CAt(int(row.Index)).Transfer.FromC, row.PayloadBytes)
	}
	check(r, 0, 1230, 1100+extraF, 600, -100, 30)
	incoming, err := r.c.NativeCFromETH(ctx, f.addr, nil, 1)
	planOK(t, err)
	if incoming.Total != 1 || len(incoming.Rows) != 1 || incoming.Rows[0].Event.TxID != tBTC.TxID || incoming.Rows[0].Index != 1 || incoming.Rows[0].Registration != nil {
		t.Fatal("missing ETH T to native C")
	}
	ethAnchor, err := incoming.Rows[0].Anchor(1)
	planOK(t, err)
	register(ethAnchor, true)
	check(r, 0, 1150, 1180+extraF, 600, -100, 30)
	n.confirm(t, r.replay(t))
	r.replay(t)
	funds, err := r.c.NativeTOutputs(ctx, f.addr, nil, 2)
	planOK(t, err)
	if len(funds.Coins) != 2 || funds.Total != 2 {
		t.Fatal("expected two native receipts only")
	}
	merged := signPlanGas(t, wallet(), funds, funds.Coins, f.addr, 25, 1075+extraF)
	settleNativePayment(t, r, funds, merged, 25, false)
	acctBlocks(t, f, 5)
	acctReady(t, f, r.c, 131)
	r.replay(t)
	early, err := r.c.RestoreBTCC(ctx, wallet(), p.CVerifier, "gas", 1)
	planOK(t, err)
	if early.Spendable.Sign() != 0 {
		t.Fatal("BTC pending arrivals credited early")
	}
	// A local credit executes in E before two arriving increments.
	btc(xap.BTCCRequest{ToC: &invoice}, 132, 20, 20)
	check(r, 0, 0, 1180+extraF, 970, -100, 30)
	paid, err := r.c.TrackETHExport(ctx, cBTC.TxID, 1)
	planOK(t, err)
	if !paid.Delivered() || paid.Bitcoin.Height != 132 {
		t.Fatal("BTC C delivery at E")
	}
	btc(xap.BTCCRequest{FromC: true, ToT: f.addr}, 133, 870, 25)
	btc(xap.BTCCRequest{ToC: &invoice}, 134, 800, 20)
	// With the very same lock on both chains this is still a debit,
	// not a local self-payment.
	departure := btc(xap.BTCCRequest{FromC: true, ToNativeC: &native}, 135, 65, hidden)
	checkCredit(departure.Result, true, 65, account.PlanNativeChain)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 141)
	r.replay(t)
	deposits, err := r.c.NativeCDeposits(ctx, f.addr, nil, 1)
	planOK(t, err)
	if deposits.Total != 1 || len(deposits.Rows) != 1 || deposits.Rows[0].Event.TxID != departure.TxID || deposits.Rows[0].Registration != nil {
		t.Fatal("missing BTC C to native C")
	}
	btcAnchor, err := deposits.Rows[0].Anchor(0)
	planOK(t, err)
	register(btcAnchor, false)
	for _, tx := range []*wire.MsgTx{ethAnchor, btcAnchor} {
		if len(tx.TxOut) != 1 || !tx.TxOut[0].SAssets.IsCAnchor() {
			t.Fatal("receipt duplicated source fields")
		}
	}
	fromBTC := wire.OutPoint{Hash: btcAnchor.TxHash()}
	fromETH := wire.OutPoint{Hash: ethAnchor.TxHash()}
	pay := xap.NativeMRequest{Source: fromBTC, ToT: f.addr}
	if early, err := r.c.SignNativeM(ctx, wallet(), pay); early != nil || !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("immature C registration: %v", err)
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	state, err := r.c.RestoreNativeC(ctx, wallet())
	planOK(t, err)
	if state.Received != 2 || state.Spent != 0 || len(state.Coins) != 2 {
		t.Fatal("expected both unspent registrations")
	}
	expect := map[wire.OutPoint]int64{fromETH: 80, fromBTC: 65}
	for _, coin := range state.Coins {
		if len(coin.Assets) != 1 || coin.Assets[0].Name.Ticker != "gas" || expect[coin.OutPoint] == 0 || coin.Assets[0].Amount.Cmp(acctGas(expect[coin.OutPoint])) != 0 {
			t.Fatal("wrong registered C amount")
		}
		delete(expect, coin.OutPoint)
	}
	// Compare both fee sources on the same registered credit. Only the
	// separately funded original is submitted. The direct draft is signed
	// and locally checked, then explicitly released while still unobserved.
	codeF, err := r.c.NativeFRecipient(ctx, wallet())
	planOK(t, err)
	beforeSweep := n.submits.Load()
	if bad, e := r.c.FixtureNativeF(t, wallet(), xap.NativeFRequest{Source: fromBTC, ToF: &codeF}); bad != nil || !errors.Is(e, txcore.ErrProfile) {
		t.Fatalf("65 GAS cannot fund a 70 GAS conversion: %v", e)
	}
	sweep, err := r.c.FixtureNativeF(t, wallet(), xap.NativeFRequest{Source: fromETH, ToF: &codeF})
	planOK(t, err)
	nativeCtx := wire.NativeXAPContext{Universe: r.x.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	swept, _, err := wire.ParseNativeXAPSpendFull(sweep.FullBytes(), nativeCtx, wire.TxVersion, acctMaxData)
	planOK(t, err)
	_, sweepData, _ := swept.NativeXAPFields()
	sweepFee, err := txcore.DecodeDevNativeFToFTxData(sweepData)
	planOK(t, err)
	if len(swept.TxIn) != 1 || swept.TxIn[0].PreviousOutPoint != fromETH || len(swept.TxOut) != 1 ||
		!swept.IsNativeXAPFullMove() || sweepFee.Cmp(acctGas(70)) != 0 || n.submits.Load() != beforeSweep {
		t.Fatal("direct registered C to F must deduct exactly 70 GAS without a T input")
	}
	planOK(t, r.c.ReleaseBasket(ctx, account.PlanNativeChain, sweep.TxID().String()))
	refund := payNativeM(t, r, wallet(), pay, 25)
	// Spend directly into F with the merged T GAS, then convert back to C and T.
	hiddenF := payNativeF(t, r, wallet(), xap.NativeFRequest{Source: fromETH, Gas: &wire.OutPoint{Hash: merged.TxID()}, ToF: &codeF}, 85, codeF)
	beforeStale := n.submits.Load()
	if _, e := r.c.BroadcastNativeF(ctx, sweep); !errors.Is(e, indexapi.ErrChanged) || n.submits.Load() != beforeStale {
		t.Fatalf("direct draft on a spent C registration reached the pool: %v", e)
	}
	receivedF, err := r.c.RestoreNativeF(ctx, wallet(), 1)
	planOK(t, err)
	if len(receivedF.Outputs) != 1 || len(receivedF.Outputs[0].Assets) != 1 || receivedF.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(hiddenF.Hash)}) || len(receivedF.Spendable) != 1 || receivedF.Spendable["gas"] == nil || receivedF.Spendable["gas"].Cmp(acctGas(80)) != 0 {
		t.Fatal("registered C credit did not fund the full F output")
	}
	// The F principal cannot pay the split fee. Pay it entirely from
	// the separate T refund, then consume private change before payment.
	split := payNativeF(t, r, wallet(), xap.NativeFRequest{Source: hiddenF, Gas: &wire.OutPoint{Hash: hiddenF.Hash, Index: 1}, ToF: &codeF,
		Assets: []txcore.SemiEntry{{Name: receivedF.Outputs[0].Assets[0].Name, Amount: acctGas(30)}}}, 215, codeF)
	both, err := r.c.RestoreNativeF(ctx, wallet(), 1)
	planOK(t, err)
	if both.Pages != 2 || len(both.Outputs) != 2 || len(both.Spendable) != 1 || both.Spendable["gas"] == nil || both.Spendable["gas"].Cmp(acctGas(80)) != 0 {
		t.Fatal("funded F split changed the principal")
	}
	expectF := map[uint32]int64{0: 30, 1: 50}
	for _, o := range both.Outputs {
		want, ok := expectF[o.Point.Index]
		if !ok || o.Point.Hash != envelope.TxID(split.Hash) || len(o.Assets) != 1 || o.Assets[0].Name.Ticker != "gas" || o.Assets[0].Amount.Cmp(acctGas(want)) != 0 {
			t.Fatal("wrong funded F split ordinal or amount")
		}
		delete(expectF, o.Point.Index)
	}
	_, partner, _ := offlineAccountReader(t)
	otherF, err := r.c.NativeFRecipient(ctx, partner())
	planOK(t, err)
	part := func(n int64) []txcore.SemiEntry {
		return []txcore.SemiEntry{{Name: receivedF.Outputs[0].Assets[0].Name, Amount: acctGas(n)}}
	}
	signers := []*xap.HostWallet{partner(), wallet()}
	payTogether := func(q xap.NativeFJoint, fee int64) (wire.OutPoint, *wire.NativeXAPFrame) {
		t.Helper()
		page, e := r.c.NativeTOutputs(ctx, f.addr, nil, 2)
		planOK(t, e)
		if q.Heads != (accounteth.Heads{}) && q.Heads != page.Heads {
			t.Fatal("joint F funding view changed before signing")
		}
		q.Heads = page.Heads
		before := n.submits.Load()
		signed, e := r.c.SignNativeFJoint(ctx, signers, []xap.NativeFJoint{q, q})
		planOK(t, e)
		ack, e := r.c.BroadcastNativeF(ctx, signed)
		planOK(t, e)
		confirmPlanPayment(t, r, page, signed, fee, before, ack)
		if _, e := r.c.BroadcastNativeF(ctx, signed); !errors.Is(e, indexapi.ErrChanged) || n.submits.Load() != before+1 {
			t.Fatal("duplicate joint F submission")
		}
		return wire.OutPoint{Hash: signed.TxID()}, signed
	}
	// Neither 30+50 nor 20+60 can cover a 315 GAS fee. Preserve
	// the 80 in F through a single-holder merge and a joint one.
	feeCoin := wire.OutPoint{Hash: split.Hash, Index: 2}
	share := xap.NativeFRequest{Source: split, MoreInputs: []wire.OutPoint{{Hash: split.Hash, Index: 1}}, ToF: &otherF, Assets: part(20), Gas: &feeCoin}
	noPayer := share
	noPayer.Gas = nil
	if bad, e := r.c.SignNativeF(ctx, wallet(), noPayer); bad != nil || !errors.Is(e, indexapi.ErrRequest) {
		t.Fatalf("insufficient F principal covered its own fee: %v", e)
	}
	shared := payNativeF(t, r, wallet(), share, fundedMerge, codeF, otherF)
	feeCoin = wire.OutPoint{Hash: shared.Hash, Index: 2}
	approved := xap.NativeFJoint{Gas: &feeCoin, ToF: codeF, Fee: acctGas(fundedMerge), Parts: []xap.NativeFPart{
		{Inputs: []wire.OutPoint{shared}, Assets: part(20)},
		{Inputs: []wire.OutPoint{{Hash: shared.Hash, Index: 1}}, Assets: part(10)},
	}}
	unfunded := approved
	unfunded.Gas = nil
	beforeMerge := n.submits.Load()
	if bad, e := r.c.SignNativeFJoint(ctx, signers, []xap.NativeFJoint{approved, unfunded}); bad != nil || !errors.Is(e, indexapi.ErrRequest) || n.submits.Load() != beforeMerge {
		t.Fatalf("joint agreement omitted payer: %v", e)
	}
	returnedPair, signedMerge := payTogether(approved, fundedMerge)
	body, _, err := wire.ParseNativeXAPSpendFull(signedMerge.FullBytes(), funds.Context, wire.TxVersion, acctMaxData)
	planOK(t, err)
	if len(body.TxIn) != 3 || body.TxIn[2].PreviousOutPoint != feeCoin || len(body.TxIn[0].Witness) != 2 || len(body.TxIn[0].Witness[0]) != 64 ||
		len(body.TxIn[1].Witness) != 0 || len(body.TxIn[2].Witness) != 1 || len(body.TxIn[2].Witness[0]) != 64 ||
		len(body.TxOut) != 3 || !bytes.Equal(body.TxOut[2].PkScript, f.script) || len(body.TxOut[2].Assets) != 1 ||
		body.TxOut[2].Assets[0].Amount.Value.Cmp(acctGas(1075+extraF-85-215-2*fundedMerge)) != 0 {
		t.Fatal("joint merge did not bind both F owners and the T refund")
	}
	feeCoin = wire.OutPoint{Hash: returnedPair.Hash, Index: 2}
	var payouts [2]wire.OutPoint
	for _, i := range []uint32{1, 0} {
		returned := payNativeF(t, r, wallet(), xap.NativeFRequest{Source: wire.OutPoint{Hash: returnedPair.Hash, Index: i}, Gas: &feeCoin, ToC: &native}, 125, codeF)
		payouts[i] = payNativeM(t, r, wallet(), xap.NativeMRequest{Source: returned, ToT: f.addr}, 25)
		feeCoin = wire.OutPoint{Hash: returned.Hash, Index: 1}
	}
	reopen := func(run *planChainRun) {
		t.Helper()
		check(run, 0, 0, 1180+extraF, 900, -100, 30)
		history, err := run.c.RestoreNativeC(ctx, wallet())
		planOK(t, err)
		if history.Received != 4 || history.Spent != 4 || len(history.Coins) != 0 {
			t.Fatal("incorrect native C spend history")
		}
		endF, err := run.c.RestoreNativeF(ctx, wallet(), 1)
		planOK(t, err)
		if len(endF.Outputs) != 0 {
			t.Fatal("spent F still present after the registered C round trip")
		}
		stock, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		inv := stock.Inventory
		if inv.NetToPrivate == nil || inv.NetToPrivate.Cmp(acctGas(-65)) != 0 || inv.Payments.Amount.Cmp(acctGas(595+extraF-2*fundedMerge)) != 0 || inv.Rewards.Amount.Cmp(acctGas(650+2*fundedMerge)) != 0 {
			t.Fatal("incorrect aggregate after opening both C receipts")
		}
		for _, spent := range []wire.OutPoint{split, shared, returnedPair} {
			status, e := run.c.NativeTTransaction(ctx, spent.Hash.String())
			planOK(t, e)
			if len(status.Spent) != 3 || !status.Spent[0] || !status.Spent[1] || !status.Spent[2] {
				t.Fatal("replay lost an F spend or the separate fee input")
			}
		}
		bSrc, err := run.c.TrackBTCExport(ctx, departure.TxID, 0)
		planOK(t, err)
		eSrc, err := run.c.TrackETHExport(ctx, tBTC.TxID, 1)
		planOK(t, err)
		if bSrc.Native == nil || eSrc.Native == nil || bSrc.Native.Registration.TxID != fromBTC.Hash.String() || eSrc.Native.Registration.TxID != fromETH.Hash.String() || !bSrc.Native.Spent[0] || !eSrc.Native.Spent[0] {
			t.Fatal("lost original C registration")
		}

		b, err := run.c.RestoreBTCC(ctx, wallet(), p.CVerifier, "gas", 1)
		planOK(t, err)
		e, err := run.c.RestoreETHC(ctx, wallet(), p.CVerifier, "gas", 1)
		planOK(t, err)
		in, err := run.c.BTCCFromETH(ctx, f.addr, nil, 2)
		planOK(t, err)
		out, err := run.c.ETHCDeposits(ctx, code.Address, nil, 3)
		planOK(t, err)
		if len(in.Rows) != 2 || len(out.Rows) != 3 || !in.Rows[0].Delivered() || !in.Rows[1].Delivered() ||
			!out.Rows[0].Delivered() || !out.Rows[1].Delivered() || !out.Rows[2].Delivered() || out.Rows[0].Registration.Native.Height <= out.Rows[1].Registration.Native.Height || out.Rows[1].Registration.Native.Height <= out.Rows[2].Registration.Native.Height {
			t.Fatal("lost confirmed C registrations after spend or replay")
		}
		if b.Spendable.Cmp(acctGas(735)) != 0 || e.Spendable.Sign() != 0 {
			t.Fatal("wrong recovered C amounts")
		}
	}
	reopen(r)
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	reopen(peer)
	r.dir = t.TempDir()
	r.reopenNative(t)
	reopen(r)

	// The last T refund creates two receipts controlled by the same
	// wallet. Spend the second first and authenticate both in one merge.
	private := payNativeF(t, r, wallet(), xap.NativeFRequest{Source: feeCoin, ToF: &codeF}, 60, codeF)
	pair := payNativeF(t, r, wallet(), xap.NativeFRequest{Source: private, ToF: &codeF,
		Assets: []txcore.SemiEntry{{Name: receivedF.Outputs[0].Assets[0].Name, Amount: acctGas(125)}}}, 200, codeF)
	extra := wire.OutPoint{Hash: pair.Hash, Index: 1}
	mergeReq := xap.NativeFRequest{Source: extra, MoreInputs: []wire.OutPoint{extra}, ToF: &codeF}
	if signed, e := r.c.SignNativeF(ctx, wallet(), mergeReq); signed != nil || !errors.Is(e, indexapi.ErrRequest) {
		t.Fatalf("duplicate F input accepted %v", e)
	}
	mergeReq.MoreInputs[0] = pair
	// 125 and 1340 GAS can pay at most 1165 after the two-in two-out
	// mining fee. Split between two independent local wallets.
	mergeReq.Assets, mergeReq.ToF = part(1166), &otherF
	if bad, e := r.c.SignNativeF(ctx, wallet(), mergeReq); bad != nil || !errors.Is(e, indexapi.ErrRequest) {
		t.Fatalf("overallocated two-input F payment signed: %v", e)
	}
	// Ignoring the second payee would give the 210 to the first
	// wallet as change. The two allocations leave only the exact fee.
	mergeReq.ToF, mergeReq.Assets = &codeF, part(955)
	mergeReq.Additional = []xap.NativeFPayment{{ToF: otherF, Assets: part(211)}}
	if bad, e := r.c.SignNativeF(ctx, wallet(), mergeReq); bad != nil || !errors.Is(e, indexapi.ErrRequest) {
		t.Fatalf("second F allocation consumed miner GAS: %v", e)
	}
	mergeReq.Additional[0].Assets = part(210)
	allocated := payNativeF(t, r, wallet(), mergeReq, reallocateFee, codeF, otherF)
	mergeReq.Additional = nil
	for i, holder := range []*xap.HostWallet{wallet(), partner()} {
		all, e := r.c.RestoreNativeF(ctx, holder, 1)
		planOK(t, e)
		want := []int64{955, 210}[i]
		if len(all.Outputs) != 1 || all.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(allocated.Hash), Index: uint32(i)}) ||
			len(all.Spendable) != 1 || all.Spendable["gas"] == nil || all.Spendable["gas"].Cmp(acctGas(want)) != 0 {
			t.Fatal("incorrect independent private receipt after F allocation")
		}
	}
	bothPaid, _ := payTogether(xap.NativeFJoint{ToF: codeF, Fee: acctGas(twoChanges), Parts: []xap.NativeFPart{
		{Inputs: []wire.OutPoint{{Hash: allocated.Hash, Index: 1}}, Assets: part(100)},
		{Inputs: []wire.OutPoint{allocated}, Assets: part(150)},
	}}, twoChanges)
	for i, holder := range []*xap.HostWallet{partner(), wallet()} {
		set, e := r.c.RestoreNativeF(ctx, holder, 1)
		planOK(t, e)
		expect := []map[uint32]int64{{1: 110}, {0: 250, 2: 455}}[i]
		if len(set.Outputs) != len(expect) {
			t.Fatal("joint payment mixed two owners' change")
		}
		for _, out := range set.Outputs {
			amount, ok := expect[out.Point.Index]
			if !ok || out.Point.Hash != envelope.TxID(bothPaid.Hash) || len(out.Assets) != 1 || out.Assets[0].Name.Ticker != "gas" || out.Assets[0].Amount.Cmp(acctGas(amount)) != 0 {
				t.Fatal("joint payment gave change to the wrong owner or ordinal")
			}
			delete(expect, out.Point.Index)
		}
	}
	// Spend only the two change outputs, leaving vout 0 independent.
	// The first owner pays 110, the last pays 30 and the entire 300 fee.
	// A wrong agreement, an unrelated signer and a solvent aggregate
	// with an insolvent individual must all fail before submission.
	jointPage, err := r.c.NativeTOutputs(ctx, f.addr, nil, 2)
	planOK(t, err)
	joint := func() xap.NativeFJoint {
		return xap.NativeFJoint{Heads: jointPage.Heads, ToF: codeF, Fee: acctGas(reallocateFee), Parts: []xap.NativeFPart{
			{Inputs: []wire.OutPoint{{Hash: bothPaid.Hash, Index: 1}}, Assets: part(110)},
			{Inputs: []wire.OutPoint{{Hash: bothPaid.Hash, Index: 2}}, Assets: part(30)},
		}}
	}
	beforeJoint := n.submits.Load()
	rejectJoint := func(signers []*xap.HostWallet, a, b xap.NativeFJoint) {
		t.Helper()
		if got, e := r.c.SignNativeFJoint(ctx, signers, []xap.NativeFJoint{a, b}); e == nil || got != nil || n.submits.Load() != beforeJoint {
			t.Fatalf("unapproved F payment: %v", e)
		}
	}
	wrongJoint := joint()
	wrongJoint.ToF = otherF
	rejectJoint(signers, joint(), wrongJoint)
	rejectJoint([]*xap.HostWallet{wallet(), wallet()}, joint(), joint())
	wrongJoint = joint()
	wrongJoint.Parts[0].Assets, wrongJoint.Parts[1].Assets = part(111), part(29)
	rejectJoint(signers, wrongJoint, wrongJoint)
	wrongJoint = joint()
	wrongJoint.Parts[0], wrongJoint.Parts[1] = wrongJoint.Parts[1], wrongJoint.Parts[0]
	rejectJoint([]*xap.HostWallet{wallet(), partner()}, wrongJoint, wrongJoint)
	reallocated, signedJoint := payTogether(joint(), reallocateFee)
	singleOwner, e := r.c.NativeTTransaction(ctx, allocated.Hash.String())
	planOK(t, e)
	parsed, _, e := wire.ParseNativeXAPSpendFull(signedJoint.FullBytes(), funds.Context, wire.TxVersion, acctMaxData)
	planOK(t, e)
	earlier, _, e := wire.ParseNativeXAPSpendFull(singleOwner.Original, funds.Context, wire.TxVersion, acctMaxData)
	planOK(t, e)
	stack := parsed.TxIn[0].Witness
	if !parsed.IsNativeFullMerge() || len(stack) != 2 || len(stack[0]) != 64 || len(stack[1]) != 128 || len(parsed.TxIn[1].Witness) != 0 ||
		bytes.Equal(stack[0][:32], stack[0][32:]) || len(earlier.TxIn[0].Witness[0]) != 32 ||
		len(signedJoint.FullBytes()) != len(singleOwner.Original)+32 || bytes.Contains(signedJoint.FullBytes(), codeF.Owner[:]) || bytes.Contains(signedJoint.FullBytes(), otherF.Owner[:]) {
		t.Fatal("two-owner merge should add exactly one private authorization")
	}
	t.Logf("F two inputs, two outputs, one owner %d B, two owners %d B", len(singleOwner.Original), len(signedJoint.FullBytes()))
	after, err := r.c.RestoreNativeF(ctx, wallet(), 1)
	planOK(t, err)
	if len(after.Outputs) != 3 || len(after.Spendable) != 1 || after.Spendable["gas"] == nil || after.Spendable["gas"].Cmp(acctGas(515)) != 0 {
		t.Fatal("payment or change missing after F merge")
	}
	wantPair := map[uint32]int64{0: 140, 1: 125}
	for _, o := range after.Outputs {
		if o.Point == (envelope.OutPoint{Hash: envelope.TxID(bothPaid.Hash)}) {
			if len(o.Assets) != 1 || o.Assets[0].Amount.Cmp(acctGas(250)) != 0 {
				t.Fatal("other receipt was altered")
			}
			continue
		}
		value, ok := wantPair[o.Point.Index]
		if !ok || o.Point.Hash != envelope.TxID(reallocated.Hash) || len(o.Assets) != 1 || o.Assets[0].Name.Ticker != "gas" || o.Assets[0].Amount.Cmp(acctGas(value)) != 0 {
			t.Fatal("wrong ordinal or amount after allocating two F predecessors")
		}
		delete(wantPair, o.Point.Index)
	}
	if len(wantPair) != 0 {
		t.Fatal("lost joint F receipt")
	}
	mergeReq.Source = wire.OutPoint{Hash: reallocated.Hash, Index: 1}
	mergeReq.MoreInputs[0], mergeReq.Assets, mergeReq.ToF = bothPaid, nil, &codeF
	reduced := payNativeF(t, r, wallet(), mergeReq, 250, codeF)
	mergeReq.Source, mergeReq.MoreInputs[0] = reduced, reallocated
	combined := payNativeF(t, r, wallet(), mergeReq, 250, codeF)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		for op, want := range map[wire.OutPoint]int{pair: 2, allocated: 2, bothPaid: 3, reallocated: 2, reduced: 1} {
			previous, e := run.c.NativeTTransaction(ctx, op.Hash.String())
			planOK(t, e)
			if len(previous.Spent) != want {
				t.Fatal("missing historical F output")
			}
			for _, spent := range previous.Spent {
				if !spent {
					t.Fatal("F merge left a source unspent")
				}
			}
		}
		other, e := run.c.RestoreNativeF(ctx, partner(), 1)
		planOK(t, e)
		if len(other.Outputs) != 0 {
			t.Fatal("spent joint participant output restored")
		}
		final, e := run.c.RestoreNativeF(ctx, wallet(), 1)
		planOK(t, e)
		if len(final.Outputs) != 1 || final.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(combined.Hash)}) || len(final.Spendable) != 1 || final.Spendable["gas"] == nil || final.Spendable["gas"].Cmp(acctGas(15)) != 0 {
			t.Fatal("incorrect F merge after replay")
		}
		stock, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		inv := stock.Inventory
		if inv.NetToPrivate == nil || inv.NetToPrivate.Cmp(acctGas(-50)) != 0 || inv.Payments.Amount.Cmp(acctGas(70)) != 0 || inv.Rewards.Amount.Cmp(acctGas(1160+extraF)) != 0 {
			t.Fatal("incorrect aggregate after F merge")
		}
	}
	// A compact registration, a public predecessor and local C and M
	// fund independent D3 payments. No fresh BTC output is needed.
	round := btc(xap.BTCCRequest{FromC: true, ToNativeC: &native}, 142, 55, hidden)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 148)
	r.replay(t)
	origin, err := r.c.BTCExport(ctx, round.TxID)
	planOK(t, err)
	reg, err := origin.Anchor(0)
	planOK(t, err)
	register(reg, false)
	localOutput := payNativeM(t, r, wallet(), xap.NativeMRequest{Source: payouts[1], ToC: &native}, 20)
	hiddenOutput := payNativeM(t, r, wallet(), xap.NativeMRequest{Source: refund, ToM: &native}, 35)
	submitD3 := func(signed *wire.NativeXAPSemiSpendFull) *xap.NativeTStatus {
		t.Helper()
		outputs, err := r.c.NativeTOutputs(ctx, f.addr, nil, 1)
		planOK(t, err)
		before := n.submits.Load()
		ack, err := r.c.BroadcastNativeM(ctx, signed)
		planOK(t, err)
		id := confirmPlanPayment(t, r, outputs, signed, 0, before, ack)
		planOK(t, r.c.ReleaseBasket(ctx, account.PlanNativeChain, id))
		st, err := r.c.NativeTTransaction(ctx, id)
		planOK(t, err)
		if _, err := r.c.BroadcastNativeM(ctx, signed); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != before+1 {
			t.Fatalf("spent native D3 submitted twice %v", err)
		}
		return st
	}
	confirm := func(signed *wire.NativeXAPSemiSpendFull, change int64) *xap.NativeTStatus {
		t.Helper()
		st := submitD3(signed)
		want := 1
		if change != 0 {
			want++
		}
		if len(st.Inputs) != 1 || len(st.Outputs) != want || !st.Spent[0] || st.SatFee != 0 || st.GasFee.Sign() != 0 ||
			st.Outputs[0].Output.SAssets.NativeTicker() != "gas" || len(signed.ProofBytes()) != 128 {
			t.Fatal("C D3 output count, fee, proof or source mismatch")
		}
		if change != 0 {
			src, back := st.Inputs[payouts[0]].Output, st.Outputs[1].Output
			if src == nil || back == nil || !st.Spendable(1) || back.SAssets != nil || back.Value != 0 ||
				!bytes.Equal(src.PkScript, back.PkScript) || len(back.Assets) != 1 || back.Assets[0].Name.Ticker != "gas" ||
				back.Assets[0].Amount.Value.Cmp(acctGas(change)) != 0 {
				t.Fatal("C departure lost or redirected the transparent return")
			}
		}
		t.Logf("C D3 native S=%d BTCAt=%d ETHAt=%d signed=%d B proof=%d B", st.Block.Height, st.BTCAt, st.ETHAt, len(signed.FullBytes()), len(signed.ProofBytes()))
		return st
	}
	checkReturn := func(st *xap.NativeTStatus, ref, prior wire.OutPoint, ticker string, left int64) {
		t.Helper()
		src := st.Inputs[prior].Output
		if len(st.Inputs) != 1 || src == nil || len(st.Outputs) != 2 || !st.Spent[0] || !st.Spendable(1) || st.SatFee != 0 || st.GasFee.Sign() != 0 {
			t.Fatal("private departure changed the input, fee or output count")
		}
		back := st.Outputs[1].Output
		if back == nil || !back.SAssets.IsSemiReturn() || back.SAssets.NativeTicker() != ticker || !bytes.Equal(src.PkScript, back.PkScript) {
			t.Fatal("private departure changed the return mode or lock")
		}
		if ticker == "" {
			live, e := r.c.RestoreNativeBaskets(ctx, wallet(), 1)
			planOK(t, e)
			for _, o := range live.Outputs {
				if o.Point == (envelope.OutPoint{Hash: envelope.TxID(ref.Hash), Index: ref.Index}) && len(o.Assets) == 1 &&
					o.Assets[0].Name.Ticker == "gas" && o.Assets[0].Amount.Cmp(acctGas(left)) == 0 {
					return
				}
			}
			t.Fatal("missing M return in the unspent output query")
		}
		state, err := r.c.RestoreNativeC(ctx, wallet())
		planOK(t, err)
		for _, coin := range state.Coins {
			if coin.OutPoint == ref && len(coin.Assets) == 1 && coin.Assets[0].Name.Ticker == "gas" && coin.Assets[0].Amount.Cmp(acctGas(left)) == 0 {
				return
			}
		}
		t.Fatal("missing or incorrect private return after recovery")
	}
	privatePart := func(signed *wire.NativeXAPSemiSpendFull, prior wire.OutPoint, ticker string, left int64) (*xap.NativeTStatus, wire.OutPoint) {
		t.Helper()
		st := submitD3(signed)
		ref := wire.OutPoint{Hash: signed.TxID(), Index: 1}
		checkReturn(st, ref, prior, ticker, left)
		if st.Outputs[0].Output.SAssets.NativeTicker() != "gas" || len(signed.ProofBytes()) != 128 {
			t.Fatal("C D3 lost ticker or changed proof size")
		}
		return st, ref
	}
	toRemoteF := func(source wire.OutPoint) xap.NativeFRequest {
		return xap.NativeFRequest{Source: source, ToF: &otherF, Target: accounteth.Chain, Assets: part(1)}
	}
	payPartF := func(prior wire.OutPoint, ticker string, left int64, due uint64) wire.OutPoint {
		t.Helper()
		out := payNativeF(t, r, wallet(), toRemoteF(prior), 0, otherF)
		st, err := r.c.NativeTTransaction(ctx, out.Hash.String())
		planOK(t, err)
		ref := wire.OutPoint{Hash: out.Hash, Index: 1}
		checkReturn(st, ref, prior, ticker, left)
		if st.Outputs[0].Full == nil || st.Outputs[1].Full != nil || st.ETHAt != due || st.BTCAt != 0 {
			t.Fatal("mixed foreign F and local C/M outputs")
		}
		return ref
	}
	bad := invoice
	bad.View[0] ^= 1
	if wrong, err := r.c.SignNativeToBTCC(ctx, wallet(), p, localOutput, bad); err == nil || wrong != nil {
		t.Fatal("accepted an unauthenticated BTC C viewing key")
	}
	backB, err := r.c.SignNativeToBTCC(ctx, wallet(), p, localOutput, invoice, part(2)...)
	planOK(t, err)
	dB, refB := privatePart(backB, localOutput, "gas", 3)
	sweepB, err := r.c.SignNativeToBTCC(ctx, wallet(), p, refB, invoice)
	planOK(t, err)
	endB := confirm(sweepB, 0)
	registered := wire.OutPoint{Hash: reg.TxHash()}
	// Exercise the external C credit statement before spending the same
	// deposit to C. The two live F departures below spend local C and M.
	trial, err := r.c.FixtureNativeF(t, wallet(), toRemoteF(registered))
	planOK(t, err)
	draftF, _, err := wire.ParseNativeXAPSpendFull(trial.FullBytes(), nativeCtx, wire.TxVersion, acctMaxData)
	planOK(t, err)
	if len(draftF.TxOut) != 2 || !draftF.TxOut[1].SAssets.IsSemiReturn() || draftF.TxOut[1].SAssets.NativeTicker() != "gas" ||
		len(draftF.TxIn) != 1 || len(draftF.TxIn[0].Witness) != 2 || len(draftF.TxIn[0].Witness[1]) != 128 {
		t.Fatal("registered C departure must return C in the same proof")
	}
	planOK(t, r.c.ReleaseBasket(ctx, account.PlanNativeChain, trial.TxID().String()))
	backE, err := r.c.SignNativeToETHC(ctx, wallet(), p, registered, code, part(2)...)
	planOK(t, err)
	dE, refE := privatePart(backE, registered, "gas", 53)
	changeC := payPartF(refE, "gas", 52, dE.ETHAt)
	sweepE, err := r.c.SignNativeToETHC(ctx, wallet(), p, changeC, code)
	planOK(t, err)
	endE := confirm(sweepE, 0)
	// The 30 GAS F receipt became 5 T after the 25 GAS C -> T fee.
	// Split across two C arrivals, spending the native return directly.
	if wrong, e := r.c.SignNativeToBTCC(ctx, wallet(), p, payouts[0], invoice, part(6)...); e == nil || wrong != nil {
		t.Fatal("signed more than the T predecessor")
	}
	fromT, err := r.c.SignNativeToBTCC(ctx, wallet(), p, payouts[0], invoice, part(2)...)
	planOK(t, err)
	dT := confirm(fromT, 3)
	tChange := wire.OutPoint{Hash: fromT.TxID(), Index: 1}
	remainder, err := r.c.SignNativeToBTCC(ctx, wallet(), p, tChange, invoice)
	planOK(t, err)
	dRest := confirm(remainder, 0)
	if dRest.Inputs[tChange].Output == nil || dRest.BTCAt != dT.BTCAt {
		t.Fatal("T change did not fund the next C arrival in the same window")
	}
	if wrong, e := r.c.ProtocolETHCExit(t, wallet(), p, hiddenOutput, code, part(6)...); e == nil || wrong != nil {
		t.Fatal("signed more than the M predecessor")
	}
	changeM := payPartF(hiddenOutput, "", 4, dE.ETHAt)
	fromM, err := r.c.ProtocolETHCExit(t, wallet(), p, changeM, code, part(2)...)
	planOK(t, err)
	dM, refM := privatePart(fromM, changeM, "", 2)
	sweepM, err := r.c.ProtocolETHCExit(t, wallet(), p, refM, code)
	planOK(t, err)
	endM := confirm(sweepM, 0)
	if endB.Inputs[refB].Output == nil || endE.Inputs[changeC].Output == nil || endM.Inputs[refM].Output == nil ||
		endB.BTCAt != dB.BTCAt || endE.ETHAt != dE.ETHAt || endM.ETHAt != dM.ETHAt {
		t.Fatal("private return did not fund the next payment in the same window")
	}
	fromF, err := r.c.ProtocolBTCCExit(t, wallet(), p, combined, invoice, part(4)...)
	planOK(t, err)
	stacks := fromF.InputWitnesses()
	if len(stacks) != 1 || len(stacks[0]) != 1 || len(stacks[0][0]) != 32 {
		t.Fatal("F D3 must have exactly one F authorization")
	}
	dF := submitD3(fromF)
	refF := wire.OutPoint{Hash: fromF.TxID(), Index: 1}
	if len(dF.Inputs) != 1 || dF.Inputs[combined].Full == nil || len(dF.Outputs) != 2 || !dF.Spent[0] || !dF.Spendable(1) ||
		dF.SatFee != 0 || dF.GasFee.Sign() != 0 || len(fromF.ProofBytes()) != 128 || dF.Outputs[0].Output.SAssets.NativeTicker() != "gas" ||
		!dF.Outputs[1].Output.IsFCExitReturn() || dF.Outputs[1].Full == nil {
		t.Fatal("F to C changed the private return or charged an extra fee")
	}
	leftF, err := r.c.RestoreNativeF(ctx, wallet(), 1)
	planOK(t, err)
	if len(leftF.Outputs) != 1 || leftF.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(refF.Hash), Index: 1}) ||
		len(leftF.Spendable) != 1 || leftF.Spendable["gas"] == nil || leftF.Spendable["gas"].Cmp(acctGas(11)) != 0 {
		t.Fatal("incorrect F change from C departure")
	}
	foreignReturn, err := r.c.RestoreNativeF(ctx, partner(), 1)
	planOK(t, err)
	if len(foreignReturn.Outputs) != 0 {
		t.Fatal("another wallet claimed F change")
	}
	sweepF, err := r.c.ProtocolBTCCExit(t, wallet(), p, refF, invoice)
	planOK(t, err)
	endFC := confirm(sweepF, 0)
	if endFC.Inputs[refF].Full == nil || endFC.BTCAt != dF.BTCAt {
		t.Fatal("F return lost its original coordinates")
	}
	if dB.BTCAt != 154 || dB.ETHAt != 0 || dE.BTCAt != 0 || dE.ETHAt != dE.Heads.Ethereum.Height+128 ||
		dT.BTCAt != dB.BTCAt || dM.ETHAt != dE.ETHAt || dF.BTCAt != dB.BTCAt {
		t.Fatal("C D3 arrival inconsistent with committed tips")
	}
	restored := func(run *planChainRun, wantB, wantE int64) {
		t.Helper()
		bp, err := run.c.BTCCFromNative(ctx, f.addr, nil, 1)
		planOK(t, err)
		ep, err := run.c.ETHCFromNative(ctx, code.Address, nil, 1)
		planOK(t, err)
		if bp.Total != 6 || len(bp.Rows) != 1 || bp.Next == nil || bp.Rows[0].TxID != dB.TxID ||
			ep.Total != 4 || len(ep.Rows) != 1 || ep.Next == nil || ep.Rows[0].TxID != dE.TxID {
			t.Fatal("C D3 receipt missing or mixed with other routes")
		}
		if _, err := run.c.BTCMFromNative(ctx, f.addr, bp.Next, 1); !errors.Is(err, indexapi.ErrChanged) {
			t.Fatal("C arrival cursor accepted for M")
		}
		bp, err = run.c.BTCCFromNative(ctx, f.addr, bp.Next, 5)
		planOK(t, err)
		ep, err = run.c.ETHCFromNative(ctx, code.Address, ep.Next, 3)
		planOK(t, err)
		if len(bp.Rows) != 5 || bp.Next != nil || bp.Rows[0].TxID != endB.TxID || bp.Rows[1].TxID != dT.TxID || bp.Rows[2].TxID != dRest.TxID || bp.Rows[3].TxID != dF.TxID || bp.Rows[4].TxID != endFC.TxID ||
			len(ep.Rows) != 3 || ep.Next != nil || ep.Rows[0].TxID != endE.TxID || ep.Rows[1].TxID != dM.TxID || ep.Rows[2].TxID != endM.TxID {
			t.Fatal("lost a later delivery in the same E")
		}
		spent, err := run.c.NativeTTransaction(ctx, dT.TxID)
		planOK(t, err)
		if len(spent.Outputs) != 2 || !spent.Spent[0] || !spent.Spent[1] || spent.Spendable(1) {
			t.Fatal("replay resurrected spent T change")
		}
		for _, record := range []*xap.NativeTStatus{dB, endB, dE, endE, dT, dRest, dM, endM, dF, endFC} {
			progress, err := run.c.TrackNativeT(ctx, record.TxID)
			planOK(t, err)
			due := record.BTCAt != 0 && record.BTCAt <= bp.Heads.Bitcoin.Height ||
				record.ETHAt != 0 && record.ETHAt <= ep.Heads.Ethereum.Height
			if progress.State != "mined" || (progress.CReceipt != nil) != due || due && progress.CReceipt.TxID != record.TxID {
				t.Fatal("confused native inclusion with C delivery")
			}
		}
		b, err := run.c.RestoreBTCC(ctx, wallet(), p.CVerifier, "gas", 1)
		planOK(t, err)
		e, err := run.c.RestoreETHC(ctx, wallet(), p.CVerifier, "gas", 1)
		planOK(t, err)
		if b.Spendable.Cmp(acctGas(wantB)) != 0 || e.Spendable.Cmp(acctGas(wantE)) != 0 {
			t.Fatal("wrong recovered C D3 balances")
		}
		foreign, err := run.c.RestoreAccountF(ctx, partner(), accounteth.Chain, 1)
		planOK(t, err)
		head := ep.Heads.Ethereum.Height
		if head < dE.ETHAt {
			if len(foreign.Outputs) != 0 || len(foreign.Immature) != 0 || len(foreign.Spendable) != 0 {
				t.Fatal("early ETH F delivery")
			}
		} else {
			expected := map[envelope.OutPoint]bool{
				{Hash: envelope.TxID(changeC.Hash)}: true,
				{Hash: envelope.TxID(changeM.Hash)}: true,
			}
			for _, o := range foreign.Outputs {
				if !expected[o.Point] || o.MatureAt != dE.ETHAt+1 || len(o.Assets) != 1 || o.Assets[0].Name.Ticker != "gas" ||
					o.Assets[0].Amount.Cmp(acctGas(1)) != 0 {
					t.Fatal("wrong F delivery from private departure")
				}
				delete(expected, o.Point)
			}
			balance, empty := foreign.Immature, foreign.Spendable
			if head > dE.ETHAt {
				balance, empty = foreign.Spendable, foreign.Immature
			}
			if len(expected) != 0 || len(empty) != 0 || len(balance) != 1 || balance["gas"] == nil || balance["gas"].Cmp(acctGas(2)) != 0 {
				t.Fatal("wrong F delivery total or maturity")
			}
		}
		state, err := run.c.RestoreNativeC(ctx, wallet())
		planOK(t, err)
		if state.Received != 9 || state.Spent != 9 || len(state.Coins) != 0 {
			t.Fatal("spent C D3 inputs still available")
		}
		m, err := run.c.RestoreNativeM(ctx, wallet())
		planOK(t, err)
		if m.Received != 3 || m.Spent != 3 || len(m.Coins) != 0 {
			t.Fatal("spent M D3 input still available")
		}
		endF, err := run.c.RestoreNativeF(ctx, wallet(), 1)
		planOK(t, err)
		if len(endF.Outputs) != 0 {
			t.Fatal("spent F D3 input still available")
		}
		stock, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		inv := stock.Inventory
		if inv.NetToPrivate == nil || inv.NetToPrivate.Cmp(acctGas(-40)) != 0 || inv.Payments.Amount.Sign() != 0 || inv.Rewards.Amount.Cmp(acctGas(1215+extraF)) != 0 {
			t.Fatal("D3 changed the miner fee or native private net")
		}
		supply, _, err := run.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		transit, btcNet, ethNet := int64(0), int64(905), int64(-100)
		if bp.Heads.Bitcoin.Height < dB.BTCAt {
			transit, btcNet = 5, 900
		} else if wantB == 0 {
			btcNet -= 705
			ethNet -= 58
		}
		if supply.Native.Cmp(acctGas(1175+extraF)) != 0 || supply.NativeInTransit.Cmp(acctGas(transit)) != 0 ||
			supply.Bitcoin.NetToC.Cmp(acctGas(btcNet)) != 0 || supply.Ethereum.NetToC.Cmp(acctGas(ethNet)) != 0 {
			t.Fatal("D3 double counted public principal or assigned hidden amounts to a chain")
		}
	}
	restored(r, 680, 0)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 154)
	r.replay(t)
	restored(r, 705, 0)
	r.ethThrough(t, dE.ETHAt)
	r.replay(t)
	restored(r, 705, 58)
	peer.native.follow(t, n)
	peer.replay(t)
	restored(peer, 705, 58)
	r.dir = t.TempDir()
	r.reopenNative(t)
	restored(r, 705, 58)
	// Prove both restored balances can be spent in the first block
	// after delivery. Each host charges its own single local C -> T fee.
	btc(xap.BTCCRequest{FromC: true, ToT: f.addr}, int(dB.BTCAt+1), 705, 25)
	nextETH = dE.ETHAt + 1
	eth(xap.ETHCRequest{FromC: true, ToT: code.Address}, 5, 58, 25)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		restored(run, 0, 0)
		check(run, 0, 0, 1175+extraF, 200, -158, 63)
	}
	// Both accounts now have zero C. One BTC TRANSFER pays local C,
	// native F, local F, two local M, ETH T, ETH M and native M. Register 5 before 1.
	const cfFee = 70 + wantCrossFee
	const mOut = 25 + wantCrossFee
	const mReturn = 50 + 10 + 2*10                                      // M and T inputs, two C payments
	const ethReturn = mReturn + 50 + 10 + 25                            // one more M input, C credit and M change
	const ethFunding = 1300 + 2*mOut + 23 + 83 + ethReturn + 2 + 60 + 2 // 2 GAS went to the other wallet's F outputs
	height := int(dB.BTCAt) + 1
	btc(xap.BTCCRequest{ToC: &invoice}, height+1, 267+ethFunding+19+79, 20)
	localCode, err := wallet().AccountFRecipient(r.x)
	planOK(t, err)
	cfB := btc(xap.BTCCRequest{FromC: true, ToC: &invoice, More: []xap.BTCCPayment{
		{Ticker: "gas", FromC: true, ToNativeF: &codeF, Amount: acctGas(220)},
		{Ticker: "gas", FromC: true, ToF: &localCode, Amount: acctGas(17)},
		{Ticker: "gas", FromC: true, ToM: &invoice, Amount: acctGas(13)},
		{Ticker: "gas", FromC: true, ToM: &invoice, Amount: acctGas(16)},
		{Ticker: "gas", FromC: true, ToETH: r.g.payer, Amount: acctGas(ethFunding)},
		{Ticker: "gas", FromC: true, ToETHM: &code, Amount: acctGas(19)},
		{Ticker: "gas", FromC: true, ToNativeM: &native, Amount: acctGas(79)},
	}}, height+2, 1, 20+10+2*50+4*25+5+4*wantCrossFee)
	if len(cfB.Result.Created) != 3 || len(cfB.Result.CExtras) != 7 || cfB.Result.CAt(5).Transfer.Public == nil ||
		cfB.Result.CAt(5).Transfer.Public.Cmp(acctGas(ethFunding)) != 0 || cfB.Result.CAt(6).Transfer.Public != nil {
		t.Fatal("lost local F, ETH T or ETH M payment")
	}
	check(r, ethFunding, 0, 1175+extraF, 467+19+79, -158, 63)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, int64(height+8))
	r.replay(t)
	funding, err := r.c.BTCExport(ctx, cfB.TxID)
	planOK(t, err)
	localPoint := envelope.OutPoint{Hash: funding.XAPTxID, Index: 2}
	if cfB.Result.Created[0].Previous.ID != localPoint || funding.FOutputs[1] == nil || len(funding.FOutputs) != 1 {
		t.Fatal("confused local and remote F ordinals")
	}
	topUp, err := funding.Anchor(5)
	planOK(t, err)
	register(topUp, false)
	fp, err := r.c.TrackBTCExport(ctx, cfB.TxID, 5)
	planOK(t, err)
	if fp.Registration == nil || fp.Registration.ETHAt < nextETH {
		t.Fatal("missing ETH delivery boundary")
	}
	r.ethThrough(t, fp.Registration.ETHAt)
	r.replay(t)
	nextETH = fp.Registration.ETHAt + 1
	// C is account-based. The physical BTC vout for item 0 is still
	// unbound, while the M siblings already occupy vout 1 and 2.
	parent := boundaryTx(t, r.spend.prev)
	if parent.TxHash().String() != cfB.TxID || !bytes.Equal(parent.TxOut[0].PkScript, f.script) {
		t.Fatal("missing unbound BTC output")
	}
	targetM := xap.BTCBasketDestination{Point: envelope.OutPoint{Hash: parent.TxHash(), Index: 0}, Invoice: invoice}
	eth(xap.ETHCRequest{ToC: &code}, 6, 225+23+83, 20)
	cfE := eth(xap.ETHCRequest{FromC: true, ToNativeF: &codeF, More: []xap.ETHCPayment{
		{Ticker: "gas", FromC: true, ToM: &code, Amount: acctGas(5)},
		{Ticker: "gas", FromC: true, ToM: &code, Amount: acctGas(10)},
		{Ticker: "gas", FromC: true, ToBTCM: &targetM, Amount: acctGas(23)},
		{Ticker: "gas", FromC: true, ToNativeM: &native, Amount: acctGas(83)},
	}}, 7, 210, cfFee+2*25+2*mOut)
	r.ethThrough(t, cfE.Height+128)
	r.replay(t)
	bF, err := r.c.BTCExport(ctx, cfB.TxID)
	planOK(t, err)
	eF, err := r.c.ETHExport(ctx, cfE.TxID)
	planOK(t, err)
	btx, err := bF.Anchor(1)
	planOK(t, err)
	etx, err := eF.Anchor(0)
	planOK(t, err)
	registerF := func(tx *wire.MsgTx, result account.Result, index uint32, fromETH bool) wire.OutPoint {
		t.Helper()
		e := result.CAt(int(index))
		if e == nil || !e.Transfer.FromC || !e.Transfer.ToF || e.Transfer.Destination != account.PlanNativeChain ||
			e.Transfer.Public != nil || e.Transfer.Receipt.Full == nil || len(result.Changes) != 1 ||
			len(result.Consumed) != 0 || len(result.ExportedM) != 3 || result.ExportedM[0] != index || fromETH && len(result.Created) != 2 ||
			len(e.Transfer.Invoice) != 0 || e.Transfer.Recipient != ([32]byte{}) {
			t.Fatal("invalid C debit or native F destination")
		}
		var raw bytes.Buffer
		planOK(t, tx.Serialize(&raw))
		rr := e.Transfer.Receipt
		if len(tx.TxOut) != 1 || !tx.TxOut[0].IsFAnchor() || bytes.Contains(raw.Bytes(), rr.Full[:]) ||
			bytes.Contains(raw.Bytes(), rr.Ephemeral[:]) || bytes.Contains(raw.Bytes(), rr.Cipher[:]) || bytes.Contains(raw.Bytes(), codeF.Owner[:]) {
			t.Fatal("native F registration repeated private source fields")
		}
		register(tx, fromETH)
		return wire.OutPoint{Hash: tx.TxHash()}
	}
	pointB := registerF(btx, cfB.Result, 1, false)
	pointE := registerF(etx, cfE.Result, 0, true)
	n.confirm(t, r.replay(t))
	r.replay(t)
	peer.native.follow(t, n)
	peer.replay(t)
	checkPair := func(restored xap.BasketWallet, result account.Result, first, pos uint32, id string, a, b int64) {
		t.Helper()
		if len(restored.Outputs) != 2 || len(restored.Spendable) != 1 || restored.Spendable["gas"] == nil || restored.Spendable["gas"].Cmp(acctGas(a+b)) != 0 {
			t.Fatal("lost an M receipt for a repeated invoice")
		}
		want := map[uint32]int64{1: a, 2: b}
		for i := uint32(0); i < 2; i++ {
			coin := result.Created[pos+i]
			if !coin.ValidTier(false) || coin.Previous.Num != first+i || coin.Previous.ID.Hash.String() != id || coin.Previous.ID.Index != 1+i {
				t.Fatal("mixed up the M ordinal and its spend reference")
			}
		}
		for _, o := range restored.Outputs {
			value, ok := want[o.Point.Index]
			if !ok || o.Point.Hash.String() != id || len(o.Assets) != 1 || o.Assets[0].Name.Ticker != "gas" || o.Assets[0].Amount.Cmp(acctGas(value)) != 0 {
				t.Fatal("M recovery reused a sibling output")
			}
			delete(want, o.Point.Index)
		}
	}
	for _, run := range []*planChainRun{r, peer} {
		bm, e := run.c.RestoreBTCBaskets(ctx, wallet(), 1)
		planOK(t, e)
		checkPair(bm, cfB.Result, 3, 1, cfB.TxID, 13, 16)
		em, e := run.c.RestoreETHBaskets(ctx, wallet(), 1)
		planOK(t, e)
		checkPair(em, cfE.Result, 1, 0, eF.XAPTxID.String(), 5, 10)
		if run == r {
			keys := basketViewKeys(t, r)
			defer keys.Clear()
			// Repeated invoices in one C payment. The selected BTC item
			// is ordinal 3 at vout 1. The ETH receipt is P:2.
			btcD := checkBasketDisclosure(t, r.c, keys, r.x.Chain, cfB.Result.Created[1].Previous.ID, false, "gas", acctGas(13))
			ethD := checkBasketDisclosure(t, r.c, keys, accounteth.Chain, cfE.Result.Created[1].Previous.ID, true, "gas", acctGas(10))
			if btcD.Origin != cfB.TxID || btcD.Ordinal != 3 || ethD.Origin != cfE.TxID || ethD.Ordinal != 2 {
				t.Fatal("C to M disclosure mixed up repeated invoices")
			}
			planOK(t, peer.c.VerifyBasketMDisclosure(ctx, btcD))
			planOK(t, peer.c.VerifyBasketMDisclosure(ctx, ethD))
		}
		local, e := run.c.RestoreAccountF(ctx, wallet(), r.x.Chain, 1)
		planOK(t, e)
		if len(local.Outputs) != 1 || local.Outputs[0].Point != localPoint || local.Spendable["gas"] == nil || local.Spendable["gas"].Cmp(acctGas(17)) != 0 {
			t.Fatal("local F was lost or replaced by the exported sibling")
		}
		other, e := run.c.RestoreNativeF(ctx, partner(), 1)
		planOK(t, e)
		if len(other.Outputs) != 0 {
			t.Fatal("unrelated wallet recognized a C to F payment")
		}
		held, e := run.c.RestoreNativeF(ctx, wallet(), 1)
		planOK(t, e)
		if len(held.Outputs) != 2 || len(held.Spendable) != 1 || held.Spendable["gas"] == nil || held.Spendable["gas"].Cmp(acctGas(430)) != 0 {
			t.Fatal("native F recovery did not match both C balances")
		}
		want := map[envelope.TxID]int64{envelope.TxID(pointB.Hash): 220, envelope.TxID(pointE.Hash): 210}
		for _, o := range held.Outputs {
			value, ok := want[o.Point.Hash]
			if !ok || o.Point.Index != 0 || len(o.Assets) != 1 || o.Assets[0].Name.Ticker != "gas" || o.Assets[0].Amount.Cmp(acctGas(value)) != 0 {
				t.Fatal("native F recovery mixed source or registration identities")
			}
			delete(want, o.Point.Hash)
		}
	}
	for _, point := range []wire.OutPoint{pointB, pointE} {
		payNativeF(t, r, wallet(), xap.NativeFRequest{Source: point, ToT: f.addr}, 105, codeF)
	}
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		bp, e := run.c.TrackBTCExport(ctx, cfB.TxID, 1)
		planOK(t, e)
		ep, e := run.c.TrackETHExport(ctx, cfE.TxID, 0)
		planOK(t, e)
		for _, receipt := range []*xap.NativeTStatus{bp.Native, ep.Native} {
			if receipt == nil || len(receipt.Spent) != 1 || !receipt.Spent[0] {
				t.Fatal("spent C to F registration still available")
			}
		}
		final, e := run.c.RestoreNativeF(ctx, wallet(), 1)
		planOK(t, e)
		if len(final.Outputs) != 0 {
			t.Fatal("replayed an already consumed F registration")
		}
	}
	// A C-funded M anchor contains a real P2TR lock. Its recovery data
	// and commitment stay in the source, even on the first native spend.
	nativeB, err := r.c.NativeMDeposits(ctx, f.addr, nil, 1)
	planOK(t, err)
	nativeE, err := r.c.NativeMFromETH(ctx, f.addr, nil, 1)
	planOK(t, err)
	if nativeB.Total != 1 || len(nativeB.Rows) != 1 || nativeB.Rows[0].Index != 7 || nativeB.Rows[0].Event.TxID != cfB.TxID ||
		nativeE.Total != 1 || len(nativeE.Rows) != 1 || nativeE.Rows[0].Index != 4 || nativeE.Rows[0].Event.TxID != cfE.TxID {
		t.Fatal("wrong C-funded native M source")
	}
	anchorM := func(tx *wire.MsgTx, result account.Result, index uint32, eth bool) wire.OutPoint {
		t.Helper()
		e := result.CAt(int(index))
		if e == nil || !e.Transfer.MOutput || e.Transfer.ToC || e.Transfer.Public != nil || e.Transfer.Receipt.Semi == nil ||
			result.ExportedM[2] != index || len(tx.TxOut) != 1 || !tx.TxOut[0].SAssets.IsMAnchor() || !bytes.Equal(tx.TxOut[0].PkScript, f.script) {
			t.Fatal("invalid native M target")
		}
		var raw bytes.Buffer
		planOK(t, tx.Serialize(&raw))
		rec := e.Transfer.Receipt
		if bytes.Contains(raw.Bytes(), rec.Semi.Commitment[:]) || bytes.Contains(raw.Bytes(), rec.Cipher[:]) ||
			bytes.Contains(raw.Bytes(), rec.Ephemeral[:]) || bytes.Contains(raw.Bytes(), e.Transfer.Recipient[:]) {
			t.Fatal("duplicate M data in registration")
		}
		register(tx, eth)
		return wire.OutPoint{Hash: tx.TxHash()}
	}
	nativeTxB, err := nativeB.Rows[0].Anchor(7)
	planOK(t, err)
	nativeTxE, err := nativeE.Rows[0].Anchor(4)
	planOK(t, err)
	mb := anchorM(nativeTxB, cfB.Result, 7, false)
	me := anchorM(nativeTxE, cfE.Result, 4, true)
	n.confirm(t, r.replay(t))
	r.replay(t)
	peer.native.follow(t, n)
	peer.replay(t)
	const priorM = 3 // Already received and spent in D3.
	const totalM = priorM + 2
	for _, run := range []*planChainRun{r, peer} {
		state, e := run.c.RestoreNativeM(ctx, wallet())
		planOK(t, e)
		if state.Received != totalM || state.Spent != priorM || len(state.Coins) != 2 {
			t.Fatalf("after M registration: received=%d spent=%d unspent=%d", state.Received, state.Spent, len(state.Coins))
		}
		want := map[wire.OutPoint]int64{mb: 79, me: 83}
		for _, coin := range state.Coins {
			value, ok := want[coin.OutPoint]
			if !ok || len(coin.Assets) != 1 || coin.Assets[0].Name.Ticker != "gas" || coin.Assets[0].Amount.Cmp(acctGas(value)) != 0 {
				t.Fatal("wrong M opening at R:0")
			}
			delete(want, coin.OutPoint)
		}
		if len(want) != 0 {
			t.Fatalf("missing native M registrations: %v", want)
		}
	}
	public24 := payNativeM(t, r, wallet(), xap.NativeMRequest{Source: mb, ToT: f.addr}, 55)
	payNativeM(t, r, wallet(), xap.NativeMRequest{Source: me, ToT: f.addr}, 55)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		state, e := run.c.RestoreNativeM(ctx, wallet())
		planOK(t, e)
		if state.Received != totalM || state.Spent != totalM || len(state.Coins) != 0 {
			t.Fatalf("after spending C-funded M registrations: received=%d spent=%d unspent=%d", state.Received, state.Spent, len(state.Coins))
		}
	}
	// Select the second exported private ordinal in each original.
	// Registration, payment and recovery all use the signed ordinal.
	bmPage, err := r.c.BTCMFromETH(ctx, invoice.Address, nil, 1)
	planOK(t, err)
	emPage, err := r.c.ETHMDeposits(ctx, code.Address, nil, 1)
	planOK(t, err)
	if bmPage.Total != 1 || len(bmPage.Rows) != 1 || bmPage.Rows[0].Event.TxID != cfE.TxID || bmPage.Rows[0].Index != 3 ||
		emPage.Total != 1 || len(emPage.Rows) != 1 || emPage.Rows[0].Event.TxID != cfB.TxID || emPage.Rows[0].Index != 6 ||
		bF.MOutputs[6] == nil || eF.MOutputs[3] == nil || len(bF.Body.Recovery)+len(eF.Body.Recovery) != 0 ||
		cfB.Result.ExportedM[1] != 6 || cfE.Result.ExportedM[1] != 3 {
		t.Fatal("wrong C-funded M source or duplicated recovery data")
	}
	toETHM, err := bF.Anchor(6)
	planOK(t, err)
	toBTCM, err := eF.Anchor(3)
	planOK(t, err)
	register(toETHM, false)
	register(toBTCM, true)
	inB, err := r.c.TrackETHExport(ctx, cfE.TxID, 3)
	planOK(t, err)
	inE, err := r.c.TrackBTCExport(ctx, cfB.TxID, 6)
	planOK(t, err)
	if inB.Registration == nil || inE.Registration == nil || inB.Basket != nil || inE.Basket != nil ||
		inB.FirstSpend != inB.Heads.Bitcoin.Height+7 || inE.FirstSpend != inE.Registration.ETHAt+1 {
		t.Fatal("early M delivery or wrong maturity")
	}
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, int64(inB.FirstSpend-1))
	r.ethThrough(t, inE.FirstSpend-1)
	r.replay(t)
	peer.native.follow(t, n)
	peer.replay(t)
	ethPoint := envelope.OutPoint{Hash: bF.XAPTxID, Index: 6}
	for _, run := range []*planChainRun{r, peer} {
		bm, e := run.c.RestoreBTCBaskets(ctx, wallet(), 1)
		planOK(t, e)
		em, e := run.c.RestoreETHBaskets(ctx, wallet(), 1)
		planOK(t, e)
		if len(bm.Outputs) != 3 || len(em.Outputs) != 3 || bm.Immature["gas"] == nil || bm.Immature["gas"].Cmp(acctGas(23)) != 0 ||
			em.Immature["gas"] == nil || em.Immature["gas"].Cmp(acctGas(19)) != 0 || bm.Spendable["gas"] == nil ||
			em.Spendable["gas"] == nil || bm.Spendable["gas"].Cmp(acctGas(29)) != 0 || em.Spendable["gas"].Cmp(acctGas(15)) != 0 {
			t.Fatal("C-funded M outputs must mature separately from local siblings")
		}
	}
	// Consume each registered M once, adding a T-funded receipt on the same invoice.
	checkMixed := func(result account.Result, delta int64, returns int, points ...envelope.OutPoint) {
		t.Helper()
		if !result.Accepted() || !slices.Equal(result.Consumed, points) ||
			len(result.Created) != returns || len(result.Outcomes) != len(points)+1 || len(result.CExtras) != len(points) ||
			len(result.Changes) != 2 || result.Changes[1].Delta.Cmp(acctGas(delta)) != 0 ||
			result.CAt(0).Transfer.Input == nil || result.CAt(len(points)).Transfer.Input != nil {
			t.Fatal("mixed payment lost a source or failed to post the public leg and fee once")
		}
	}
	payB := btc(xap.BTCCRequest{Input: &account.CInput{Point: targetM.Point}, ToC: &invoice, More: []xap.BTCCPayment{
		{Ticker: "gas", ToC: &invoice, Amount: acctGas(2)},
	}}, int(inB.FirstSpend), 20, mReturn+25)
	checkMixed(payB.Result, -2, 1, targetM.Point)
	backM := payB.Result.Created[0]
	if !backM.ValidTier(false) || backM.Previous.Num != 2 || backM.Previous.ID.Index != 1 || backM.Previous.ID.Hash.String() != payB.TxID {
		t.Fatal("mixed BTC M return must use logical slot 2 and physical vout 1")
	}
	nextETH = inE.FirstSpend
	localE := cfE.Result.Created[0].Previous.ID
	reqE := xap.ETHCRequest{Input: &account.CInput{Point: ethPoint}, ToC: &code,
		Ticker: "gas", Amount: acctGas(19), GasFee: acctGas(ethReturn), More: []xap.ETHCPayment{
			{Ticker: "gas", Input: &account.CInput{Point: ethPoint}, ToC: &code, Amount: acctGas(1)},
			{Ticker: "gas", ToC: &code, Amount: acctGas(2)},
		}}
	if draft, err := r.c.ProtocolETHC(t, wallet(), p, reqE); draft != nil || !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("repeated ETH M input should fail before signing: %v", err)
	}
	reqE.More[0].Input.Point = localE
	payE := eth(reqE, 8, 19, ethReturn)
	checkMixed(payE.Result, -2, 1, ethPoint, localE)
	mETHReturn := payE.Result.Created[0]
	if !mETHReturn.ValidTier(false) || mETHReturn.Previous.Num != 3 || mETHReturn.Previous.ID.Index != 3 {
		t.Fatal("ETH M return must follow all three recipients")
	}
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		toB, e := run.c.TrackETHExport(ctx, cfE.TxID, 3)
		planOK(t, e)
		toE, e := run.c.TrackBTCExport(ctx, cfB.TxID, 6)
		planOK(t, e)
		if toB.Basket == nil || toE.Basket == nil || toB.Basket.SpentBy != payB.TxID || toE.Basket.SpentBy != payE.TxID ||
			toB.Basket.Previous.ID != targetM.Point || toE.Basket.Previous.ID != ethPoint {
			t.Fatal("C-funded M spend did not consume the registered output")
		}
		bm, e := run.c.RestoreBTCBaskets(ctx, wallet(), 1)
		planOK(t, e)
		if len(bm.Outputs) != 3 || bm.Spendable["gas"] == nil || bm.Spendable["gas"].Cmp(acctGas(32)) != 0 {
			t.Fatal("missing local M or its private return")
		}
		em, e := run.c.RestoreETHBaskets(ctx, wallet(), 1)
		planOK(t, e)
		if len(em.Outputs) != 2 || em.Spendable["gas"] == nil || em.Spendable["gas"].Cmp(acctGas(14)) != 0 {
			t.Fatal("missing ETH M return or unselected sibling")
		}
		b, e := run.c.RestoreBTCC(ctx, wallet(), p.CVerifier, "gas", 1)
		planOK(t, e)
		a, e := run.c.RestoreETHC(ctx, wallet(), p.CVerifier, "gas", 1)
		planOK(t, e)
		if b.Spendable.Cmp(acctGas(23)) != 0 || a.Spendable.Cmp(acctGas(22)) != 0 {
			t.Fatal("C balances after cross-chain M round trips")
		}
	}
	eth(xap.ETHCRequest{Input: &account.CInput{Point: mETHReturn.Previous.ID}, ToC: &code}, 9, 4, 60)
	// F is first in the payment order. Only the two M inputs occupy BTC
	// vin 0 and 1. All three returns are new and distinct from the payees.
	localM13 := cfB.Result.Created[1].Previous.ID
	payF := btc(xap.BTCCRequest{Input: &account.CInput{Point: localPoint, Full: true}, ToC: &invoice, More: []xap.BTCCPayment{
		{Ticker: "gas", Input: &account.CInput{Point: backM.Previous.ID}, ToC: &invoice, Amount: acctGas(1)},
		{Ticker: "gas", Input: &account.CInput{Point: localM13}, ToC: &invoice, Amount: acctGas(4)},
		{Ticker: "gas", FromC: true, ToT: f.addr, Amount: acctGas(7)},
	}}, int(inB.FirstSpend+1), 10, 100+2*50+20+3*10+5+50+2*25)
	checkMixed(payF.Result, 7, 3, backM.Previous.ID, localM13, localPoint)
	backF := payF.Result.Created[0]
	if !backF.ValidTier(true) || backF.Previous.Num != 4 || backF.Previous.ID.Index != 4 || backF.Origin != payF.TxID {
		t.Fatal("mixed F return must follow four payees")
	}
	for i, coin := range payF.Result.Created[1:] {
		if !coin.ValidTier(false) || coin.Previous.Num != uint32(5+i) ||
			coin.Previous.ID.Index != uint32(1+i) || coin.Previous.ID.Hash.String() != payF.TxID {
			t.Fatal("M return is not bound to its actual BTC output")
		}
	}
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		local, e := run.c.RestoreAccountF(ctx, wallet(), r.x.Chain, 1)
		planOK(t, e)
		if len(local.Outputs) != 1 || local.Outputs[0].Point != backF.Previous.ID ||
			local.Spendable["gas"] == nil || local.Spendable["gas"].Cmp(acctGas(7)) != 0 {
			t.Fatal("mixed F return was not recoverable at P:4")
		}
		bm, e := run.c.RestoreBTCBaskets(ctx, wallet(), 1)
		planOK(t, e)
		if len(bm.Outputs) != 3 || bm.Spendable["gas"] == nil || bm.Spendable["gas"].Cmp(acctGas(27)) != 0 {
			t.Fatal("wrong BTC M balance after two independent returns")
		}
	}
	// Reverse the physical order on re-spend, with F as the middle payment.
	a2, a9 := payF.Result.Created[1].Previous.ID, payF.Result.Created[2].Previous.ID
	reuse := btc(xap.BTCCRequest{Input: &account.CInput{Point: a9}, ToC: &invoice, More: []xap.BTCCPayment{
		{Ticker: "gas", Input: &account.CInput{Point: backF.Previous.ID, Full: true}, ToC: &invoice, Amount: acctGas(7)},
		{Ticker: "gas", Input: &account.CInput{Point: a2}, ToC: &invoice, Amount: acctGas(2)},
	}}, int(inB.FirstSpend+2), 9, 2*50+100+3*10)
	if !slices.Equal(reuse.Result.Consumed, []envelope.OutPoint{a9, a2, backF.Previous.ID}) ||
		len(reuse.Result.Created) != 0 || len(reuse.Result.Changes) != 1 {
		t.Fatal("re-spend mixed up input order or repeated the fee")
	}
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		local, e := run.c.RestoreAccountF(ctx, wallet(), r.x.Chain, 1)
		planOK(t, e)
		b, e := run.c.RestoreBTCC(ctx, wallet(), p.CVerifier, "gas", 1)
		planOK(t, e)
		a, e := run.c.RestoreETHC(ctx, wallet(), p.CVerifier, "gas", 1)
		planOK(t, e)
		bm, e := run.c.RestoreBTCBaskets(ctx, wallet(), 1)
		planOK(t, e)
		em, e := run.c.RestoreETHBaskets(ctx, wallet(), 1)
		planOK(t, e)
		if len(local.Outputs) != 0 || b.Spendable.Cmp(acctGas(49)) != 0 || a.Spendable.Cmp(acctGas(26)) != 0 ||
			len(bm.Outputs) != 1 || bm.Outputs[0].Point != cfB.Result.Created[2].Previous.ID ||
			len(em.Outputs) != 1 || em.Outputs[0].Point != cfE.Result.Created[1].Previous.ID {
			t.Fatal("mixed return re-spend lost a sibling or repeated a credit")
		}
	}
	// The first spend opens a registered C increment. The next one
	// opens a local C commitment at vout 1, with a different relation.
	addC := btc(xap.BTCCRequest{FromC: true, ToNativeC: &native}, int(inB.FirstSpend+3), 19, hidden)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, int64(inB.FirstSpend+9))
	r.replay(t)
	toSN, err := r.c.BTCExport(ctx, addC.TxID)
	planOK(t, err)
	regC, err := toSN.Anchor(0)
	planOK(t, err)
	register(regC, false)
	n.confirm(t, r.replay(t))
	r.replay(t)
	partnerM, err := partner().ETHMInvoice(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, st.Instance, r.g.network.Genesis)
	planOK(t, err)
	sourceC := wire.OutPoint{Hash: regC.TxHash()}
	dueM := map[string]int64{}
	var dueAt uint64
	for i, value := range []int64{7, 5} {
		send, e := r.c.ProtocolETHMExit(t, wallet(), sourceC, partnerM, part(value)...)
		planOK(t, e)
		row := submitD3(send)
		if row.Inputs[sourceC].Output == nil || len(row.Outputs) != 2 || !row.Spent[0] || !row.Spendable(1) ||
			row.Outputs[0].Output.SAssets == nil || row.Outputs[0].Output.SAssets.NativeTicker() != "" ||
			row.Outputs[1].Output.SAssets.NativeTicker() != "gas" || row.ETHAt == 0 || row.BTCAt != 0 ||
			i > 0 && row.ETHAt != dueAt || row.GasFee.Sign() != 0 || row.SatFee != 0 || len(send.ProofBytes()) != 128 {
			t.Fatal("C to M changed the private output mode, fee or arrival")
		}
		dueAt = row.ETHAt
		dueM[row.TxID] = value
		sourceC = wire.OutPoint{Hash: send.TxID(), Index: 1}
		state, e := r.c.RestoreNativeC(ctx, wallet())
		planOK(t, e)
		if len(state.Coins) != 1 || state.Coins[0].OutPoint != sourceC || len(state.Coins[0].Assets) != 1 ||
			state.Coins[0].Assets[0].Amount.Cmp(acctGas([]int64{12, 7}[i])) != 0 {
			t.Fatal("C local change missing from native wallet")
		}
	}
	// T -> M exposes only the difference between the public predecessor
	// and change. It must move through transit without creating a T credit.
	preM, _, err := r.c.AccountSupply(ctx, "gas")
	planOK(t, err)
	sendT, err := r.c.SignNativeMToETH(ctx, wallet(), public24, partnerM, part(4)...)
	planOK(t, err)
	depT := submitD3(sendT)
	if depT.ETHAt != dueAt || len(depT.Outputs) != 2 || !depT.Spent[0] || !depT.Spendable(1) ||
		depT.Outputs[1].Output.SAssets != nil || len(depT.Outputs[1].Output.Assets) != 1 ||
		depT.Outputs[1].Output.Assets[0].Amount.Value.Cmp(acctGas(20)) != 0 || depT.SatFee != 0 || depT.GasFee.Sign() != 0 {
		t.Fatal("T to ETH M did not return the public remainder")
	}
	dueM[depT.TxID] = 4
	wantNative := new(big.Int).Sub(preM.Native, acctGas(4))
	pendingM, _, err := r.c.AccountSupply(ctx, "gas")
	planOK(t, err)
	if pendingM.Native.Cmp(wantNative) != 0 || pendingM.NativeInTransit.Cmp(new(big.Int).Add(preM.NativeInTransit, acctGas(4))) != 0 ||
		pendingM.Ethereum.NetToM.Cmp(preM.Ethereum.NetToM) != 0 {
		t.Fatal("T to M counted outside transit before E")
	}
	r.ethThrough(t, dueAt)
	r.replay(t)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		delivered, _, e := run.c.AccountSupply(ctx, "gas")
		planOK(t, e)
		if delivered.Native.Cmp(wantNative) != 0 || delivered.NativeInTransit.Cmp(preM.NativeInTransit) != 0 ||
			delivered.Ethereum.NetToM.Cmp(new(big.Int).Add(preM.Ethereum.NetToM, acctGas(4))) != 0 ||
			delivered.Ethereum.Spendable.Cmp(preM.Ethereum.Spendable) != 0 {
			t.Fatal("T to M transit or target supply mismatch")
		}
		m, e := run.c.RestoreETHBaskets(ctx, partner(), 1)
		planOK(t, e)
		if len(m.Outputs) != 3 || m.Immature["gas"] == nil || m.Immature["gas"].Cmp(acctGas(16)) != 0 {
			t.Fatal("C and T to ETH M did not arrive at E")
		}
		for _, out := range m.Outputs {
			want, ok := dueM[out.Point.Hash.String()]
			if !ok || out.Point.Index != 0 || out.MatureAt != dueAt+1 || len(out.Assets) != 1 ||
				out.Assets[0].Amount.Cmp(acctGas(want)) != 0 {
				t.Fatal("recipient opened the wrong native M delivery")
			}
		}
		state, e := run.c.RestoreNativeC(ctx, wallet())
		planOK(t, e)
		if len(state.Coins) != 1 || state.Coins[0].OutPoint != sourceC || len(state.Coins[0].Assets) != 1 ||
			state.Coins[0].Assets[0].Amount.Cmp(acctGas(7)) != 0 {
			t.Fatal("replay lost or duplicated local C change")
		}
	}
	// A public D3 funded by C belongs to the recipient's T history,
	// even when its private change is later consumed by a second D3.
	condition, err := txcore.EncodeEthereumEOACondition(accounteth.Chain, partnerM.Address)
	planOK(t, err)
	route, err := xwire.EncodeXAPDescendD3(accounteth.Chain, condition)
	planOK(t, err)
	startT, err := r.c.NativeTSupply(ctx, "gas")
	planOK(t, err)
	partial, err := r.c.SignNativePrivateToT(ctx, wallet(), sourceC, route, part(2)...)
	planOK(t, err)
	firstT := submitD3(partial)
	if firstT.Inputs[sourceC].Output == nil || len(firstT.Outputs) != 2 || !firstT.Spent[0] || !firstT.Spendable(1) ||
		firstT.Outputs[1].Output.SAssets.NativeTicker() != "gas" || firstT.ETHAt <= dueAt {
		t.Fatal("public D3 lost the native C return")
	}
	backC := wire.OutPoint{Hash: partial.TxID(), Index: 1}
	restC, err := r.c.RestoreNativeC(ctx, wallet())
	planOK(t, err)
	if len(restC.Coins) != 1 || restC.Coins[0].OutPoint != backC || len(restC.Coins[0].Assets) != 1 ||
		restC.Coins[0].Assets[0].Amount.Cmp(acctGas(5)) != 0 {
		t.Fatal("C change did not open at physical output 1")
	}
	wholeC, err := r.c.SignNativePrivateToT(ctx, wallet(), backC, route)
	planOK(t, err)
	secondT := submitD3(wholeC)
	if secondT.Inputs[backC].Output == nil || len(secondT.Outputs) != 1 || !secondT.Spent[0] || secondT.ETHAt != firstT.ETHAt {
		t.Fatal("whole C to T changed the receipt or left a native output")
	}
	checkPublic := func(run *planChainRun, delivered bool) {
		t.Helper()
		page, e := run.c.ETHFromNative(ctx, partnerM.Address, nil, 2)
		planOK(t, e)
		if page.Total != 2 || len(page.Rows) != 2 || page.Next != nil {
			t.Fatal("C to T missing from ETH account history")
		}
		for i, row := range page.Rows {
			o := row.Outputs[0].Output
			if row.TxID != []string{firstT.TxID, secondT.TxID}[i] || row.SatFee != 0 || row.GasFee.Sign() != 0 ||
				o.SAssets != nil || len(o.Assets) != 1 || o.Assets[0].Name.Ticker != "gas" ||
				o.Assets[0].Amount.Value.Cmp(acctGas([]int64{2, 5}[i])) != 0 {
				t.Fatal("incorrect public D3 receipt")
			}
		}
		stock, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		transit, credited := int64(7), int64(0)
		if delivered {
			transit, credited = 0, 7
		}
		if stock.Inventory.NetToPrivate.Cmp(new(big.Int).Sub(startT.Inventory.NetToPrivate, acctGas(7))) != 0 ||
			stock.Supply.Native.Cmp(new(big.Int).Sub(startT.Supply.Native, acctGas(7))) != 0 ||
			stock.Supply.NativeInTransit.Cmp(new(big.Int).Add(startT.Supply.NativeInTransit, acctGas(transit))) != 0 ||
			stock.Supply.Ethereum.Spendable.Cmp(new(big.Int).Add(startT.Supply.Ethereum.Spendable, acctGas(credited))) != 0 {
			t.Fatal("private source counted twice in native inventory, transit or ETH supply")
		}
		own, e := run.c.RestoreNativeC(ctx, wallet())
		planOK(t, e)
		if len(own.Coins) != 0 {
			t.Fatal("spent C return survived replay")
		}
	}
	checkPublic(r, false)
	r.ethThrough(t, firstT.ETHAt)
	r.replay(t)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		checkPublic(run, true)
		bal, e := run.c.ETHBalance(ctx, partnerM.Address, "gas")
		planOK(t, e)
		if bal.Spendable.Cmp(acctGas(7)) != 0 {
			t.Fatal("wrong ETH T balance at the end of E")
		}
	}
	// Follow one real registration through all three local sources.
	// The F payments receive 10 + 20 + 30. The original payment
	// scripts keep the C/T/M residues until their next actual spend.
	headF, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	// Only rows 1 and 2 are public transfers. The T to C export at
	// row 0 shares the same payer and the same fee, but no public payee.
	publicBefore, err := r.c.AccountTransfers(ctx, r.x.Chain, "gas", nil, indexapi.MaxItems)
	planOK(t, err)
	otherT := partner().Address()
	const mixedFee = 10 + 10 + 2*5 + wantCrossFee
	purchase := btc(xap.BTCCRequest{ToNativeC: &native, More: []xap.BTCCPayment{
		{Ticker: "gas", ToT: f.addr, Amount: acctGas(2)},
		{Ticker: "gas", ToT: otherT, Amount: acctGas(3)},
	}}, int(headF.Head.Height)+1, 500, mixedFee)
	if purchase.Result.Minimum.Cmp(acctGas(mixedFee)) != 0 {
		t.Fatal("repeated T funding counted as separate payers")
	}
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, int64(headF.Head.Height)+7)
	r.replay(t)
	depositF, err := r.c.BTCExport(ctx, purchase.TxID)
	planOK(t, err)
	beginF, err := depositF.Anchor(0)
	planOK(t, err)
	register(beginF, false)
	n.confirm(t, r.replay(t))
	r.replay(t)
	baseF, err := r.c.NativeTSupply(ctx, "gas")
	planOK(t, err)
	start := wire.OutPoint{Hash: beginF.TxHash()}
	feeShort := xap.NativeFRequest{Source: start, ToF: &otherF, Assets: part(421)}
	if bad, e := r.c.FixtureNativeF(t, wallet(), feeShort); bad != nil || !errors.Is(e, indexapi.ErrRequest) {
		t.Fatalf("C principal short of payment and return fee: %v", e)
	}
	paySelectedF := func(src wire.OutPoint, value, cost int64) wire.OutPoint {
		t.Helper()
		item := payNativeF(t, r, wallet(), xap.NativeFRequest{Source: src, ToF: &otherF, Assets: part(value)}, cost, otherF)
		return wire.OutPoint{Hash: item.Hash, Index: 1}
	}
	fromCChange := paySelectedF(start, 10, 80)
	plainF := payNativeM(t, r, wallet(), xap.NativeMRequest{Source: fromCChange, ToT: f.addr}, 25)
	fromTChange := paySelectedF(plainF, 20, 65)
	hiddenFSource := payNativeM(t, r, wallet(), xap.NativeMRequest{Source: fromTChange, ToM: &native}, 35)
	fromMChange := paySelectedF(hiddenFSource, 30, 125)
	finalPublicF := payNativeM(t, r, wallet(), xap.NativeMRequest{Source: fromMChange, ToT: f.addr}, 55)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		public, e := run.c.AccountTransfers(ctx, r.x.Chain, "gas", nil, indexapi.MaxItems)
		planOK(t, e)
		if public.Total != publicBefore.Total+1 || public.Next != nil || len(public.Rows) != public.Total {
			t.Fatal("mixed payment did not appear exactly once")
		}
		entry := public.Rows[len(public.Rows)-1]
		payerT := hex.EncodeToString(f.script)
		if entry.TxID != purchase.TxID || entry.Operation != envelope.Transfer || entry.FeePayer != payerT || entry.Fee.Cmp(acctGas(mixedFee)) != 0 ||
			len(entry.Payments) != 2 || len(entry.SplitCredits) != 0 {
			t.Fatal("wrong public rows or total fee for mixed payment")
		}
		for i, to := range []string{payerT, hex.EncodeToString(acctScript(t, otherT, &chaincfg.RegressionNetParams))} {
			row := entry.Payments[i]
			if row.Output != uint32(1+i) || row.From != payerT || row.To != to || row.Destination != 0 || row.Ticker != "gas" || row.Amount.Cmp(acctGas(int64(2+i))) != 0 {
				t.Fatal("public allocation lost its original ordinal, amount or destination")
			}
		}
		wantF := map[envelope.OutPoint]int64{}
		for i, op := range []wire.OutPoint{fromCChange, fromTChange, fromMChange} {
			state, e := run.c.NativeTTransaction(ctx, op.Hash.String())
			planOK(t, e)
			if len(state.Outputs) != 2 || state.BTCAt != 0 || state.ETHAt != 0 || state.Outputs[0].Full == nil || !state.Spendable(0) || !state.Spent[1] {
				t.Fatal("local F payment was exported or its return was not spent")
			}
			rest := state.Outputs[1].Output
			if rest == nil || !bytes.Equal(rest.PkScript, f.script) ||
				i == 1 && (rest.SAssets != nil || len(rest.Assets) != 1 || rest.Assets[0].Amount.Value.Cmp(acctGas(300)) != 0) ||
				i != 1 && (!rest.SAssets.IsSemiReturn() || rest.SAssets.IsNativeC() != (i == 0)) {
				t.Fatal("changed script, amount or mode of local F payment return")
			}
			wantF[envelope.OutPoint{Hash: envelope.TxID(op.Hash)}] = int64(i+1) * 10
		}
		all, e := run.c.RestoreNativeF(ctx, partner(), 1)
		planOK(t, e)
		for _, item := range all.Outputs {
			if value, ok := wantF[item.Point]; ok {
				if len(item.Assets) != 1 || item.Assets[0].Name.Ticker != "gas" || item.Assets[0].Amount.Cmp(acctGas(value)) != 0 {
					t.Fatal("F recipient recovered an incorrect net payment")
				}
				delete(wantF, item.Point)
			}
		}
		final, e := run.c.NativeTTransaction(ctx, finalPublicF.Hash.String())
		planOK(t, e)
		stock, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		if len(wantF) != 0 || len(final.Outputs) != 1 || len(final.Outputs[0].Output.Assets) != 1 ||
			final.Outputs[0].Output.Assets[0].Amount.Value.Cmp(acctGas(55)) != 0 ||
			new(big.Int).Sub(stock.Inventory.Rewards.Amount, baseF.Inventory.Rewards.Amount).Cmp(acctGas(385)) != 0 ||
			stock.Supply.Native.Cmp(baseF.Supply.Native) != 0 {
			t.Fatal("partial F conversion lost principal or counted the network fee twice")
		}
	}
	t.Log("C exports, standalone D3, both E boundaries, cold recovery, mixed M, F and account payments")
}
