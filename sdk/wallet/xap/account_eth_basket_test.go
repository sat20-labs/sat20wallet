//go:build xapnative && xap_account_regtest && xap_plan_chain && (darwin || linux)

package xap_test

import (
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
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Compare the actual signed calldata with its full proof body. All
// receipt frames in these fixtures are below the CompactSize threshold.
func signedETHBasket(t *testing.T, label string, host *types.Transaction, x envelope.Context, req xap.ETHBasketRequest) envelope.MsgTx {
	t.Helper()
	e := planETHBytes(t, label, host)
	if host.To() == nil || len(e.Proofs) != 128 {
		t.Fatal("missing ETH recipient or basket proof")
	}
	from, err := types.Sender(types.NewLondonSigner(host.ChainId()), host)
	planOK(t, err)
	full, err := txcore.ExpandETHHost(x, e, from, *host.To(), acctMaxData)
	planOK(t, err)
	frame, err := envelope.Decode(full, acctMaxData)
	planOK(t, err)
	msg, err := envelope.DecodeTransaction(frame.Data, acctMaxData)
	planOK(t, err)
	if msg.Context != x || !slices.Equal(e.Authorization, frame.Authorization) || !slices.Equal(e.Proofs, frame.Proofs) {
		t.Fatal("ETH expansion changed context, authorization or proof")
	}
	want := 0
	if xwire.NativeFEnabled {
		want = 41 // three version bytes, 34-byte context, four-byte locktime
		switch {
		case req.ToM != nil:
			want += 32
		case req.ToT != ([20]byte{}):
			want += 22
		}
		receipts := len(req.Additional) + len(req.Exports)
		if len(req.Assets) != 0 {
			receipts++
		}
		if len(req.Exports) != 0 && len(req.Points) > 0 && len(req.FPoints) == 0 && len(msg.TxOut) > receipts {
			want += 20
		}
	}
	if got := len(frame.Data) - len(e.Data); got != want {
		t.Fatalf("ETH basket body removed %d bytes, want %d", got, want)
	}
	t.Logf("%s signed body=%d B expanded body=%d B omitted=%d B", label, len(e.Data), len(frame.Data), want)
	return msg
}

func TestAccountBasketETH(t *testing.T) {
	ctx := t.Context()
	m2 := txcore.SemiInputLayout{Tier: txcore.TierAssetHidden, Entries: 2}
	set := basketParameters(t, txcore.NativeTToMBasketLayout(), txcore.NativeMToTBasketLayout(),
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m2}, Transparent: []int{2}, Groups: [][]int{{2}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m2}, Groups: [][]int{{1}, {2}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m2}, Transparent: []int{1}, Groups: [][]int{{1}, {2}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{{Tier: txcore.TierAssetHidden, Entries: 1}}, Transparent: []int{1}})
	t.Logf("ETH basket parameter digest %s", set.AccountKey())
	r := planBasketsWithin(t, 3*time.Minute, nil, 1, newPlanPOS(t), "", nil, set, nil)
	g, f := r.g, r.f
	terms := acctTerms("xapbirch", 25)
	planLocalMint(t, r, terms)
	units := func(gas, other int64) []txcore.TieredPublicAsset {
		out := []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(gas)}}
		if other > 0 {
			out = append(out, txcore.TieredPublicAsset{Ticker: terms.Ticker, Precision: terms.Precision, Amount: big.NewInt(other)})
		}
		return out
	}
	r.native.confirm(t, r.replay(t))
	const awayFee = wantMInput + 5 + 2*(5+wantCrossFee) + wantMOutput
	const depositFee = 10 + wantMOutput
	const exportMFee = wantMInput + 2*wantMOutput + 5 + 2*wantCrossFee
	const funding = 500 + awayFee + depositFee + exportMFee
	const sendFee = wantMInput + 2*wantMOutput
	const backFee = wantMInput + 5
	const collected = depositFee + sendFee + 15 + 2*backFee + awayFee
	source := payPlanItem(t, r, 128, true, "", units(funding, 25))
	claimPlanItem(t, r, source, "")
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	bobAddr, bob, readerB := offlineAccountReader(t)
	alice := func() *xap.HostWallet { w, err := xap.NewHostWallet(f.root, 0); planOK(t, err); return w }
	status, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	a, err := alice().ETHMInvoice(x, status.Instance, g.network.Genesis)
	planOK(t, err)
	b, err := bob().ETHMInvoice(x, status.Instance, g.network.Genesis)
	planOK(t, err)
	g.fundETHM(t, b.Address)
	r.ethThrough(t, 129)
	r.replay(t)
	pay := func(w *xap.HostWallet, req xap.ETHBasketRequest, h uint64, fee int64) indexapi.ETHEvent {
		t.Helper()
		c := r.c
		var check func(string, int)
		if h == 131 {
			base, begin, done := paymentClient(t, r)
			scan := base.CaptureBalance()
			held, err := scan.RestoreETHBaskets(ctx, w, indexapi.MaxItems)
			planOK(t, err)
			if len(held.Outputs) != 1 || held.Outputs[0].Point != req.Points[0] {
				t.Fatal("wrong restored ETH input")
			}
			planOK(t, scan.KeepBalance(ctx))
			begin()
			c, err = base.ForPayment(ctx)
			planOK(t, err)
			check = done
		}
		draft, err := c.PrepareETHBasket(ctx, w, set, req)
		if err != nil {
			t.Fatalf("ETH %d prepare: %v", h, err)
		}
		q := draft.Quote()
		nonce, err := indexapi.DecimalUint(q.Nonce)
		planOK(t, err)
		gas, err := indexapi.DecimalUint(q.EstimatedGas)
		planOK(t, err)
		if bad, err := w.SignETHBasket(ctx, c, g.network, draft, ethMBudget(nonce+1)); bad != nil || !errors.Is(err, indexapi.ErrChanged) {
			t.Fatal("changed nonce accepted")
		}
		tx, err := w.SignETHBasket(ctx, c, g.network, draft, ethMBudget(nonce))
		planOK(t, err)
		var host types.Transaction
		planOK(t, host.UnmarshalBinary(tx.Bytes()))
		msg := signedETHBasket(t, "ETH basket", &host, x, req)
		if len(msg.TxIn) != len(req.Points) {
			t.Fatal("unexpected T previous")
		}
		for i, id := range req.Points {
			if msg.TxIn[i].PreviousOutPoint != id {
				t.Fatal("wrong P:n")
			}
		}
		event := r.sendViaETH(t, c, tx, h, fee, true)
		if check != nil {
			check("ETH M", 5)
		}
		if event.GasUsed != gas || event.Result.Private != nil || len(event.Result.Consumed) != len(req.Points) {
			t.Fatal("ETH basket effects or gas mismatch")
		}
		return event
	}
	restore := func(w *xap.HostWallet, gas, birch int64) envelope.OutPoint {
		t.Helper()
		v, err := r.c.RestoreETHBaskets(ctx, w, 1)
		planOK(t, err)
		if gas == 0 {
			if len(v.Outputs) != 0 || len(v.Spendable) != 0 {
				t.Fatal("spent basket returned")
			}
			return envelope.OutPoint{}
		}
		if len(v.Outputs) != 1 || v.Spendable["gas"] == nil || v.Spendable["gas"].Cmp(acctGas(gas)) != 0 ||
			birch > 0 && (v.Spendable[terms.Ticker] == nil || v.Spendable[terms.Ticker].Cmp(big.NewInt(birch)) != 0) || birch == 0 && v.Spendable[terms.Ticker] != nil {
			t.Fatal("wrong ETH private holdings")
		}
		return v.Outputs[0].Point
	}
	req := xap.ETHBasketRequest{Debit: units(100, 5), Assets: units(100, 5), ToM: &a, GasFee: acctGas(depositFee)}
	first := pay(alice(), req, 130, depositFee)
	origin := restore(alice(), 100, 5)
	if origin.Index != 0 || origin.Hash.String() == first.TxID || origin != first.Result.Created[0].Previous.ID {
		t.Fatal("wrong hosted reference")
	}
	move := xap.ETHBasketRequest{Points: []envelope.OutPoint{origin}, ToM: &b, Assets: units(30, 0), GasFee: acctGas(sendFee)}
	if d, err := r.c.PrepareETHBasket(ctx, bob(), set, move); d != nil || err == nil {
		t.Fatal("foreign basket selected")
	}
	sent := pay(alice(), move, 131, sendFee)
	if len(sent.Result.Created) != 2 {
		t.Fatal("missing M change")
	}
	left := restore(alice(), 70, 5)
	bobCoin := restore(bob(), 30, 0)
	if left.Hash != bobCoin.Hash || left.Index != 1 || bobCoin.Index != 0 {
		t.Fatal("wrong output ordinals")
	}
	viewB := readerB(true)
	defer viewB.Clear()
	sender := basketViewKeys(t, r)
	defer sender.Clear()
	receipt := checkBasketDisclosure(t, r.c, viewB, accounteth.Chain, bobCoin, true, "gas", acctGas(30))
	payment := checkBasketDisclosure(t, r.c, sender, accounteth.Chain, bobCoin, false, "gas", acctGas(30))
	if receipt.Origin != sent.TxID || receipt.Ordinal != 0 || receipt.BasketMReference != payment.BasketMReference || receipt.Blind != payment.Blind {
		t.Fatal("ETH local M opening lost the signed creator or P:n")
	}
	if d, err := r.c.PrepareETHBasket(ctx, alice(), set, move); d != nil || err == nil {
		t.Fatal("spent reference accepted")
	}
	back := xap.ETHBasketRequest{Points: []envelope.OutPoint{bobCoin}, ToT: a.Address, Assets: units(30, 0), GasFee: acctGas(backFee)}
	if d, err := r.c.PrepareETHBasket(ctx, bob(), set, back); d != nil || !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("M GAS paid fees: %v", err)
	}
	base, begin, checkCalls := paymentClient(t, r)
	scan := base.CaptureBalance()
	funds, err := scan.ETHTHoldings(ctx, a.Address, nil, indexapi.MaxItems)
	planOK(t, err)
	planOK(t, scan.KeepBalance(ctx))
	begin()
	payer := base.ForTPayment()
	action := accounteth.Instruction{Operation: envelope.Transfer, Assets: units(backFee, 0), GasFee: acctGas(15)}
	for i := 0; i < 2; i++ {
		quote, err := payer.ETHAccountFees(ctx, action, a.Address, b.Address)
		planOK(t, err)
		preview, err := payer.PreviewETH(ctx, action, a.Address, b.Address)
		planOK(t, err)
		if quote.Heads != funds.Heads || preview.Heads != funds.Heads || quote.Nonce != "2" || !preview.Result.Accepted() {
			t.Fatal("ETH preview changed")
		}
	}
	plain, err := alice().SignETHAccount(ctx, payer, g.network, x, b.Address, action, ethMBudget(2))
	planOK(t, err)
	r.sendViaETH(t, payer, plain, 132, 15, true)
	checkCalls("ETH T", 5)
	r.dir = t.TempDir()
	r.reopenNative(t)
	if restore(alice(), 70, 5) != left || restore(bob(), 30, 0) != bobCoin {
		t.Fatal("replay changed P:n")
	}
	pay(bob(), back, 133, backFee)
	planOK(t, r.c.VerifyBasketMDisclosure(ctx, receipt))
	// Pay Bob 5 T GAS, export 30 GAS and 2 birch and keep 35 GAS
	// and 3 birch as M change. Only slots 1 and 2 can be registered.
	legs := units(30, 2)
	away := pay(alice(), xap.ETHBasketRequest{Points: []envelope.OutPoint{left}, GasFee: acctGas(awayFee),
		ToT: b.Address, Assets: units(5, 0),
		Exports: []xap.ETHBasketExport{
			{Target: account.PlanNativeChain, PkScript: f.script, Asset: legs[0]},
			{Target: r.x.Chain, PkScript: f.script, Asset: legs[1]},
		}}, 134, awayFee)
	change := restore(alice(), 35, 3)
	if change.Index != 3 || len(away.Result.Created) != 1 || len(away.Result.Departed) != 2 ||
		away.Result.Created[0].Previous.ID != change || len(away.Result.Changes) != 2 ||
		away.To != hex.EncodeToString(b.Address[:]) || away.Result.Changes[1].Owner != away.To || away.Result.Changes[1].Delta.Cmp(acctGas(5)) != 0 {
		t.Fatal("wrong transfer principal, registration slots or change")
	}
	for _, local := range []uint32{0, 3} {
		if _, err := r.c.TrackETHExport(ctx, away.TxID, local); !errors.Is(err, indexapi.ErrRequest) {
			t.Fatalf("local slot %d tracked as a registration %v", local, err)
		}
	}
	pay(alice(), xap.ETHBasketRequest{Points: []envelope.OutPoint{change}, ToT: a.Address, Assets: units(35, 3), GasFee: acctGas(backFee)}, 135, backFee)
	r.ethThrough(t, 262)
	n := r.native
	n.confirm(t, r.replay(t))
	r.replay(t)
	for _, i := range []uint32{2, 1} {
		item, err := r.c.TrackETHExport(ctx, away.TxID, i)
		planOK(t, err)
		if !item.Mature || item.Registration != nil || !slices.Equal(item.Unregistered(), []uint32{1, 2}[:i]) ||
			item.XAPTxID != change.Hash || len(item.Body.Outputs[i].PublicAssets) != 1 ||
			item.Body.Outputs[i].PublicAssets[0].Ticker != legs[i-1].Ticker {
			t.Fatal("wrong independent source or registration order")
		}
		tx, err := item.Anchor(i)
		planOK(t, err)
		reply, err := r.c.BroadcastETHAnchor(ctx, tx)
		planOK(t, err)
		if reply.HostTxID != tx.TxHash().String() || reply.Result != "submitted" {
			t.Fatal("wrong registration")
		}
		n.accept(t, r.replay(t), n.templates(t, n.pool)(tx))
		n.pool.RemoveTransaction(btcutil.NewTx(tx), false)
		r.replay(t)
	}
	pending, err := r.c.TrackETHExport(ctx, away.TxID, 2)
	planOK(t, err)
	if pending.Registration == nil || pending.FirstSpend <= pending.Heads.Bitcoin.Height+1 {
		t.Fatal("wrong BTC boundary")
	}
	at := pending.FirstSpend - 1
	acctBlocks(t, f, int(at-pending.Heads.Bitcoin.Height))
	acctReady(t, f, r.c, int64(at))
	r.replay(t)
	check := func() {
		t.Helper()
		restore(alice(), 0, 0)
		restore(bob(), 0, 0)
		s, _, err := r.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if s.Ethereum.NetToM.Sign() != 0 || s.Ethereum.InTransit.Sign() != 0 || s.Native.Cmp(acctGas(30)) != 0 || s.Ethereum.Spendable.Cmp(acctGas(funding-collected-30)) != 0 || s.Ethereum.CollectedFees().Cmp(acctGas(collected)) != 0 {
			t.Fatal("ETH GAS supply mismatch")
		}
		btc, err := r.c.TrackETHExport(ctx, away.TxID, 2)
		planOK(t, err)
		native, err := r.c.TrackETHExport(ctx, away.TxID, 1)
		planOK(t, err)
		if btc.Bitcoin == nil || btc.Bitcoin.Height != at || native.Native == nil ||
			len(btc.Receipts) != 2 || len(btc.Unregistered()) != 0 || native.Registration.TxID == btc.Registration.TxID {
			t.Fatal("registration or delivery changed")
		}
		birch, _, err := r.c.AccountSupply(ctx, terms.Ticker)
		planOK(t, err)
		if birch.Bitcoin.Spendable.Cmp(big.NewInt(2)) != 0 || birch.Ethereum.InTransit.Sign() != 0 ||
			birch.Ethereum.NetToM.Sign() != 0 || birch.Ethereum.Spendable.Cmp(big.NewInt(23)) != 0 {
			t.Fatal("wrong split birch supply")
		}
		bobT, err := r.c.ETHTHistory(ctx, b.Address, "gas", nil, indexapi.MaxItems)
		planOK(t, err)
		if bobT.Next != nil || bobT.Balance == nil || bobT.Balance.Spendable.Cmp(acctGas(5)) != 0 {
			t.Fatal("missing ETH local payment from routed basket")
		}
		for name, want := range map[string]*big.Int{"gas": acctGas(funding - collected - 30 - 5), terms.Ticker: big.NewInt(23)} {
			history, err := r.c.ETHTHistory(ctx, a.Address, name, nil, indexapi.MaxItems)
			planOK(t, err)
			if history.Next != nil || history.Balance == nil || history.Balance.Spendable.Cmp(want) != 0 {
				t.Fatalf("ETH T statement mismatch: %s", name)
			}
		}
	}
	check()
	r.start(t)
	check()
	r.dir = t.TempDir()
	r.reopenNative(t)
	check()
	t.Logf("ETH %d GAS = %d T + %d fees + 30 native, 25 birch = 23 ETH + 2 BTC, two independent registrations and local two-asset change", funding, funding-collected-30, collected)

	// Reuse a real, unbound Bitcoin output. The target vout is 1 but
	// the original ETH recipient ordinal is 0, and both are independent
	// of the SatoshiNet registration's transaction ID.
	funded, err := r.c.BTCTransaction(ctx, source.HostTxID)
	planOK(t, err)
	coins, _ := btcTOutputs(t, f, acctSpend{prev: funded.Host.Original, vout: 0}, 2, 10_000)
	acctReady(t, f, r.c, int64(at+1))
	r.replay(t)
	parent := boundaryTx(t, coins[1].PreviousTransaction)
	point := envelope.OutPoint{Hash: parent.TxHash(), Index: coins[1].OutputIndex}
	inv, err := alice().BTCMInvoice(r.x)
	planOK(t, err)
	pay(alice(), req, 263, depositFee)
	input := restore(alice(), 100, 5)
	// Slot 1 pays an independent T account on BTC. Invalidating the
	// physical M binding at slot 0 must not discard the T credit.
	net := &chaincfg.RegressionNetParams
	bobScript := acctScript(t, bobAddr, net)
	target := xap.BTCBasketDestination{Point: point, Invoice: inv}
	outbound := xap.ETHBasketRequest{Points: []envelope.OutPoint{input}, GasFee: acctGas(exportMFee),
		Exports: []xap.ETHBasketExport{
			{Target: r.x.Chain, Asset: legs[1], ToBTCM: &target},
			{Target: r.x.Chain, Asset: units(25, 0)[0], PkScript: bobScript},
		}}
	target.Invoice, err = bob().BTCMInvoice(r.x)
	planOK(t, err)
	if d, err := r.c.PrepareETHBasket(ctx, alice(), set, outbound); d != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("foreign target accepted or unexpected preflight error: %v", err)
	}
	target.Invoice = inv
	m := pay(alice(), outbound, 264, exportMFee)
	if !slices.Equal(m.Result.ExportedM, []uint32{0}) || len(m.Result.Departed) != 1 || m.Result.Departed[0].Amount.Cmp(acctGas(25)) != 0 ||
		len(m.Result.Created) != 1 || m.Result.Created[0].Previous.ID.Index != 2 || len(m.Result.Changes) != 1 {
		t.Fatal("ETH M export exposed principal or credited the source")
	}
	rest := restore(alice(), 75, 3)
	if m.Result.Created[0].Previous.ID != rest {
		t.Fatal("private change reference mismatch")
	}
	r.ethThrough(t, 392)
	n.confirm(t, r.replay(t))
	r.replay(t)
	discover := func() xap.ETHExportProgress {
		p, err := r.c.BTCMFromETH(ctx, inv.Address, nil, 1)
		planOK(t, err)
		if p.Total != 1 || p.Next != nil || len(p.Rows) != 1 || p.Rows[0].Event.TxID != m.TxID || p.Rows[0].Index != 0 {
			t.Fatal("wrong ETH M source from BTC address")
		}
		return p.Rows[0]
	}
	before := discover()
	if !before.Mature || before.Registration != nil || before.Delivered() || before.Basket != nil || before.XAPTxID != rest.Hash {
		t.Fatal("wrong ETH M maturity or source")
	}
	claim, err := before.Anchor(0)
	planOK(t, err)
	ack, err := r.c.BroadcastETHAnchor(ctx, claim)
	planOK(t, err)
	if ack.HostTxID != claim.TxHash().String() || ack.Result != "submitted" {
		t.Fatal("ETH M registration was not submitted")
	}
	n.accept(t, r.replay(t), n.templates(t, n.pool)(claim))
	n.pool.RemoveTransaction(btcutil.NewTx(claim), false)
	r.replay(t)
	wait := discover()
	if wait.Registration == nil || wait.FirstSpend != wait.Heads.Bitcoin.Height+7 || wait.Basket != nil || wait.Delivered() {
		t.Fatal("wrong registered ETH M arrival boundary")
	}
	due := wait.FirstSpend
	if !slices.Equal(wait.Unregistered(), []uint32{1}) {
		t.Fatal("M registration also took the T receipt")
	}
	second, err := wait.Anchor(1)
	planOK(t, err)
	secondAck, err := r.c.BroadcastETHAnchor(ctx, second)
	planOK(t, err)
	if secondAck.Result != "submitted" || secondAck.HostTxID != second.TxHash().String() {
		t.Fatal("T registration not submitted")
	}
	n.accept(t, r.replay(t), n.templates(t, n.pool)(second))
	n.pool.RemoveTransaction(btcutil.NewTx(second), false)
	r.replay(t)
	sibling, err := r.c.TrackETHExport(ctx, m.TxID, 1)
	planOK(t, err)
	if sibling.Registration == nil || sibling.FirstSpend != due || sibling.XAPTxID != wait.XAPTxID ||
		sibling.Registration.Index != 1 || len(sibling.Unregistered()) != 0 || sibling.Delivered() {
		t.Fatal("independent T registration changed its position")
	}
	checkSibling := func(h, amount int64) {
		t.Helper()
		other, err := r.c.TrackETHExport(ctx, m.TxID, 1)
		planOK(t, err)
		s := acctReady(t, f, r.c, h)
		if !other.Delivered() || other.InvalidTarget || other.Bitcoin == nil || other.Bitcoin.Height != due-1 ||
			other.Registration == nil || *other.Registration != *sibling.Registration ||
			acctBalance(t, r.c, s, bobScript, "gas").Spendable.Cmp(acctGas(amount)) != 0 {
			t.Fatal("T sibling was lost or applied twice")
		}
	}
	feeInput := acctFundRecipient(t, f, bobAddr, bobScript, int(due-6), r.c)
	acctBlocks(t, f, 4)
	acctReady(t, f, r.c, int64(due-2))
	r.replay(t)
	missing, err := r.c.RestoreBTCBaskets(ctx, alice(), 1)
	planOK(t, err)
	if len(missing.Outputs) != 0 {
		t.Fatal("BTC basket became available before E")
	}
	acctBlocks(t, f, 1)
	acctReady(t, f, r.c, int64(due-1))
	r.replay(t)
	r.dir = t.TempDir()
	r.reopenNative(t)
	live, err := r.c.RestoreBTCBaskets(ctx, alice(), 1)
	planOK(t, err)
	if len(live.Outputs) != 1 || live.Outputs[0].Point != point || live.Outputs[0].MatureAt != due ||
		live.Immature[terms.Ticker] == nil || live.Immature[terms.Ticker].Cmp(big.NewInt(2)) != 0 || len(live.Spendable) != 0 {
		t.Fatal("wrong BTC physical point, E maturity or recovered opening")
	}
	depositProof := checkBasketDisclosure(t, r.c, sender, r.x.Chain, point, true, terms.Ticker, big.NewInt(2))
	if depositProof.Source != accounteth.Chain || depositProof.Origin != m.TxID || depositProof.Ordinal != 0 || depositProof.Point.Index != 1 {
		t.Fatal("ETH to BTC disclosure conflated ordinal and vout")
	}
	if d, err := r.c.PrepareETHBasket(ctx, alice(), set, xap.ETHBasketRequest{
		Points: []envelope.OutPoint{rest}, GasFee: acctGas(exportMFee), Exports: outbound.Exports}); d != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("occupied BTC target preflight: %v", err)
	}
	const spendFee = wantMInput + 5
	spend := xap.BTCBasketRequest{Points: []envelope.OutPoint{point}, Funding: coins[:1], GasFee: acctGas(spendFee),
		Budget:  xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee},
		Outputs: []xap.BTCBasketRecipient{{ToT: inv.Address, Assets: legs[1:]}}}
	signed, err := r.c.SignBTCBasket(ctx, alice(), set, spend)
	planOK(t, err)
	host := boundaryTx(t, signed.Bytes())
	if len(host.TxIn) != 2 || host.TxIn[1].PreviousOutPoint != point {
		t.Fatal("BTC spend did not consume the target")
	}
	event := sendAcct(t, f, r.c, signed, int(due))
	checkAcctFee(t, event, acctGas(spendFee), true)
	if !slices.Equal(event.Result.Consumed, []envelope.OutPoint{point}) || len(event.Result.Created) != 0 {
		t.Fatal("BTC binding was not spent exactly once")
	}
	r.replay(t)
	verify := func() {
		got := discover()
		checkSibling(int64(got.Heads.Bitcoin.Height), 25)
		planOK(t, r.c.VerifyBasketMDisclosure(ctx, depositProof))
		if !got.Delivered() || got.Basket == nil || got.Basket.SpentBy != signed.HostTxID() || got.Basket.Previous.ID != point {
			t.Fatal("spent physical output lost the ETH source or the registration")
		}
		view, err := r.c.RestoreBTCBaskets(ctx, alice(), 1)
		planOK(t, err)
		if len(view.Outputs) != 0 {
			t.Fatal("spent physical BTC output was restored")
		}
		supply, _, err := r.c.AccountSupply(ctx, terms.Ticker)
		planOK(t, err)
		if supply.Bitcoin.Spendable.Cmp(big.NewInt(4)) != 0 || supply.Bitcoin.NetToM.Cmp(big.NewInt(-2)) != 0 ||
			supply.Ethereum.Spendable.Cmp(big.NewInt(18)) != 0 || supply.Ethereum.NetToM.Cmp(big.NewInt(5)) != 0 ||
			supply.Ethereum.InTransit.Sign() != 0 || restore(alice(), 75, 3) != rest {
			t.Fatal("wrong ETH M conversion or BTC supply after spend")
		}
	}
	verify()
	f.node.call(t, ctx, "", "invalidateblock", []any{event.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	acctReady(t, f, r.c, int64(due))
	r.replay(t)
	recovered, err := r.c.RestoreBTCBaskets(ctx, alice(), 1)
	planOK(t, err)
	if len(recovered.Outputs) != 1 || recovered.Outputs[0].Point != point || recovered.Spendable[terms.Ticker] == nil ||
		recovered.Spendable[terms.Ticker].Cmp(big.NewInt(2)) != 0 {
		t.Fatal("rollback failed to restore the original BTC output")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(signed.Bytes())}}, nil)
	checkAcctFee(t, acctTx(t, r.c, acctReady(t, f, r.c, int64(due+1)), signed.HostTxID()), acctGas(spendFee), true)
	r.replay(t)
	r.dir = t.TempDir()
	r.reopenNative(t)
	verify()
	// Replay the very same physical spend in E, before the foreign
	// receipt could become effective at block end. Only the BTC binding
	// disappears. The signed ETH debit and its registration survive.
	delivered := discover()
	if delivered.Registration == nil || delivered.Bitcoin == nil || delivered.Bitcoin.Height != due-1 || delivered.InvalidTarget {
		t.Fatal("wrong original target boundary")
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{delivered.Bitcoin.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(signed.Bytes())}}, nil)
	acctBlocks(t, f, 2)
	acctReady(t, f, r.c, int64(due+1))
	r.replay(t)
	checkInvalid := func() {
		t.Helper()
		checkSibling(int64(due+1), 25)
		now := acctReady(t, f, r.c, int64(due+1))
		failed := acctTx(t, r.c, now, signed.HostTxID())
		checkAcctFee(t, failed, acctGas(spendFee), false)
		if failed.Block.Height != int64(due-1) || len(failed.Result.Created)+len(failed.Result.Consumed) != 0 || len(failed.Result.Changes) != 1 ||
			acctBalance(t, r.c, now, f.script, terms.Ticker).Spendable.Cmp(big.NewInt(2)) != 0 {
			t.Fatal("early spend must retain the valid fee but no principal")
		}
		invalid, e := r.c.TrackETHExport(ctx, m.TxID, 0)
		planOK(t, e)
		if !invalid.InvalidTarget || invalid.Delivered() || invalid.Basket != nil || invalid.FirstSpend != 0 ||
			invalid.Registration == nil || *invalid.Registration != *delivered.Registration || invalid.Registration.BTCAt != due-1 || invalid.XAPTxID != delivered.XAPTxID {
			t.Fatal("ineffective target changed the original debit or registration")
		}
		if e := r.c.VerifyBasketMDisclosure(ctx, depositProof); !errors.Is(e, indexapi.ErrNotFound) {
			t.Fatalf("lost BTC receipt still verifies: %v", e)
		}
		if d, e := r.c.DiscloseBasketM(ctx, sender, r.x.Chain, point, true); d != nil || !errors.Is(e, indexapi.ErrNotFound) {
			t.Fatalf("invalid target has an opening: %v", e)
		}
		empty, e := r.c.RestoreBTCBaskets(ctx, alice(), 1)
		planOK(t, e)
		if len(empty.Outputs) != 0 || restore(alice(), 75, 3) != rest {
			t.Fatal("invalid BTC target was restored or ETH change was lost")
		}
	}
	checkInvalid()
	r.dir = t.TempDir()
	r.reopenNative(t)
	checkInvalid()
	added := host.TxOut[len(host.TxOut)-1].SerializeSize()
	// Bob can still pay 10 and spend the remaining 15 as his T fee.
	paymentReq := acctReq(feeInput, oneTransfer("gas", acctGas(10).Int64(), acctGasPrec), []string{f.addr})
	paymentTx, err := r.c.SignBTCAccount(ctx, bob(), net, r.x, paymentReq)
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, paymentTx, int(due+2)), acctGas(15), true)
	checkSibling(int64(due+2), 0)
	if p, err := r.c.TrackETHExport(ctx, m.TxID, 0); err != nil || !p.InvalidTarget || p.Delivered() {
		t.Fatalf("spending a T sibling revived a failed M binding: %v", err)
	}
	t.Logf("ETH M h264:0 -> BTC vout 1, E=%d, spent at %d, re-mined %d, fee %d T GAS, BTC host %d B XAP +%d B signed %d B",
		due-1, due, due+1, spendFee, host.SerializeSize()-added, added, host.SerializeSize())
}
