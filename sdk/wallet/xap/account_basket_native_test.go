//go:build xap_plan_chain && xap_account_regtest && xapnative

package xap_test

import (
	"encoding/hex"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// A BTC transfer funds ETH and a private native receiver independently.
// The second leg must spend R:0 with the original commitment at ordinal 1.
// The ETH payer then sends a second private receipt to the same wallet.
func TestAccountBasketNative(t *testing.T) {
	ctx := t.Context()
	t1 := txcore.SemiInputLayout{Tier: txcore.TierTransparent, Entries: 1}
	m1 := txcore.SemiInputLayout{Tier: txcore.TierAssetHidden, Entries: 1}
	set := basketParameters(t,
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m1}, Groups: [][]int{{1}, {1}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m1}, Groups: [][]int{{1}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{t1}, Transparent: []int{1}, Groups: [][]int{{1}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{t1}, Groups: [][]int{{1}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m1}, Transparent: []int{1}})
	r := planBaskets(t, nil, 1, newPlanPOS(t), "", set, set, nil)
	n, f := r.native, r.f
	n.confirm(t, r.replay(t))
	r.replay(t)
	owner, restore, read := offlineAccountReader(t)
	invoice, err := r.c.NativeMInvoice(ctx, restore())
	planOK(t, err)
	units := func(amount int64) []txcore.TieredPublicAsset {
		return []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(amount), Precision: acctGasPrec}}
	}
	const btcFee = 10 + 5 + wantMOutput + 2*wantCrossFee
	const ethFee = 10 + wantMOutput + wantCrossFee
	const nativeFee = wantMInput + 5
	const funding = ethFee + 125 + nativeFee
	b := xap.BTCBasketRequest{
		Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}},
		Budget:  xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee},
		GasFee:  acctGas(btcFee), Debit: units(funding + 100),
		Outputs: []xap.BTCBasketRecipient{{ToETH: r.g.payer, Assets: units(funding)}, {ToNativeM: &invoice, Assets: units(100)}}}
	signed, err := r.c.SignBTCBasket(ctx, f.host, set, b)
	planOK(t, err)
	e := sendAcct(t, f, r.c, signed, 116)
	checkAcctFee(t, e, acctGas(btcFee), true)
	if !slices.Equal(e.Result.ExportedM, []uint32{1}) || len(e.Result.Created) != 0 || len(e.Result.Departed) != 1 {
		t.Fatal("wrong BTC export effects")
	}
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 122)
	for n.node.BestSnapshot().Height+1 < n.node.ChainParams().POSV2Height {
		n.confirm(t, r.replay(t))
	}
	r.replay(t)
	page, err := r.c.NativeMDeposits(ctx, owner, nil, 1)
	planOK(t, err)
	if len(page.Rows) != 1 || page.Rows[0].Event.TxID != e.TxID || page.Rows[0].Delivered() || page.Rows[0].Index != 1 {
		t.Fatal("BTC native discovery before registration")
	}
	src := page.Rows[0]
	t.Logf("BTC two destinations signed=%d B XAP payload=%d B added=%d B fee=%d GAS", len(signed.Bytes()), src.PayloadBytes, src.AddedBytes, btcFee)
	register := func(tx *wire.MsgTx) {
		t.Helper()
		member := sendPlanAnchor(t, r, tx, false)
		n.accept(t, r.replay(t), n.templates(t, n.pool)(tx))
		n.pool.RemoveTransaction(member, false)
		r.replay(t)
	}
	public, err := src.Anchor(0)
	planOK(t, err)
	register(public)
	anchor, err := src.Anchor(1)
	planOK(t, err)
	if len(anchor.TxOut) != 1 || anchor.TxOut[0].SAssets == nil || len(anchor.TxOut[0].Assets) != 0 ||
		anchor.TxOut[0].SAssets.Commitment != src.Body.Outputs[1].Commitment {
		t.Fatal("wrong private native output")
	}
	register(anchor)
	if _, err := r.c.BroadcastBTCAnchor(ctx, anchor); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("repeat BTC registration: %v", err)
	}
	first := wire.OutPoint{Hash: anchor.TxHash()}
	if _, err := r.c.SignNativeM(ctx, restore(), xap.NativeMRequest{Source: first, ToT: owner}); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("immature native spend: %v", err)
	}
	view := read(true)
	disclosure, err := r.c.DiscloseNativeM(ctx, view, first, true)
	view.Clear()
	planOK(t, err)
	planOK(t, r.c.VerifyNativeMDisclosure(ctx, disclosure))
	r.ethThrough(t, 129)
	r.replay(t)
	draft, err := r.c.PrepareETHBasket(ctx, f.host, set, xap.ETHBasketRequest{
		GasFee: acctGas(ethFee), Debit: units(125),
		Exports: []xap.ETHBasketExport{{Target: account.PlanNativeChain, ToNativeM: &invoice, Asset: units(125)[0]}}})
	planOK(t, err)
	nonce, err := indexapi.DecimalUint(draft.Quote().Nonce)
	planOK(t, err)
	paid, err := f.host.SignETHBasket(ctx, r.c, r.g.network, draft, ethMBudget(nonce))
	planOK(t, err)
	export := r.sendETHM(t, paid, 130, ethFee, true)
	if !slices.Equal(export.Result.ExportedM, []uint32{0}) || len(export.Result.Created)+len(export.Result.Departed) != 0 {
		t.Fatal("ETH native export posted twice")
	}
	r.ethThrough(t, 258)
	r.replay(t)
	ethPage, err := r.c.NativeMFromETH(ctx, owner, nil, 1)
	planOK(t, err)
	if len(ethPage.Rows) != 1 || ethPage.Rows[0].Delivered() || ethPage.Rows[0].Event.TxID != export.TxID {
		t.Fatal("ETH native discovery before registration")
	}
	t.Logf("ETH signed=%d B XAP calldata=%d B fee=%d GAS", len(paid.Bytes()), ethPage.Rows[0].PayloadBytes, ethFee)
	arrival, err := ethPage.Rows[0].Anchor(0)
	planOK(t, err)
	ack, err := r.c.BroadcastETHAnchor(ctx, arrival)
	planOK(t, err)
	if ack.Result != "submitted" || ack.HostTxID != arrival.TxHash().String() {
		t.Fatal("wrong ETH registration")
	}
	n.accept(t, r.replay(t), n.templates(t, n.pool)(arrival))
	n.pool.RemoveTransaction(btcutil.NewTx(arrival), false)
	r.replay(t)
	second := wire.OutPoint{Hash: arrival.TxHash()}
	wrong := *disclosure
	wrong.OutPoint = second
	if err := r.c.VerifyNativeMDisclosure(ctx, &wrong); err == nil {
		t.Fatal("wrong receipt accepted disclosure")
	}
	restored, err := r.c.RestoreNativeM(ctx, restore())
	planOK(t, err)
	if len(restored.Coins) != 2 || restored.Received != 2 || restored.Spent != 0 {
		t.Fatal("missing independent native outputs")
	}
	for _, coin := range restored.Coins {
		amount, ok := map[wire.OutPoint]int64{first: 100, second: 125}[coin.OutPoint]
		if !ok || len(coin.Assets) != 1 || coin.Assets[0].Name.Ticker != "gas" || coin.Assets[0].Amount.Cmp(acctGas(amount)) != 0 {
			t.Fatal("wrong receipt opening")
		}
	}
	live, err := r.c.RestoreNativeBaskets(ctx, restore(), 1)
	planOK(t, err)
	view = read(true)
	watched, err := r.c.ViewNativeBaskets(ctx, owner, view, 1)
	view.Clear()
	planOK(t, err)
	if !reflect.DeepEqual(live, watched) || len(live.Outputs) != 2 || live.Pages != 2 ||
		live.Spendable["gas"] == nil || live.Spendable["gas"].Cmp(acctGas(100)) != 0 ||
		live.Immature["gas"] == nil || live.Immature["gas"].Cmp(acctGas(125)) != 0 ||
		live.Available["gas"] == nil || live.Available["gas"].Cmp(acctGas(100)) != 0 || len(live.Frozen) != 0 {
		t.Fatal("native live and view-only pages must agree on both maturities")
	}
	one := payNativeM(t, r, restore(), xap.NativeMRequest{Source: first, ToT: owner}, nativeFee)
	planOK(t, r.c.ReleaseBasket(ctx, account.PlanNativeChain, one.Hash.String()))
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	r.dir = t.TempDir()
	r.reopenNative(t)
	two := payNativeM(t, r, restore(), xap.NativeMRequest{Source: second, ToT: owner}, nativeFee)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		balance, err := run.c.RestoreNativeM(ctx, restore())
		planOK(t, err)
		if balance.Spent != 2 || balance.Received != 2 || len(balance.Coins) != 0 {
			t.Fatal("spent native receipts after replay")
		}
		for op, amount := range map[wire.OutPoint]int64{one: 100 - nativeFee, two: 125 - nativeFee} {
			tx, err := run.c.NativeTTransaction(ctx, op.Hash.String())
			planOK(t, err)
			if len(tx.Outputs) != 1 || len(tx.Outputs[0].Output.Assets) != 1 || tx.Outputs[0].Output.Assets[0].Amount.Value.Cmp(acctGas(amount)) != 0 {
				t.Fatal("incorrect native T payout")
			}
		}
	}
	t.Log("two independent registrations spent after maturity, cold replay and follower agree")

	// Convert both real payouts and return each as an independent native
	// D3. BTC binds an actual output. ETH spends the signed native id:0.
	const hideFee = 10 + wantMOutput
	const leftGas, toETH = 100 - nativeFee - hideFee, 125 - nativeFee - hideFee
	toBTC := int64(leftGas)
	var part []txcore.SemiEntry
	if xwire.NativeExitChangeEnabled {
		toBTC -= 4
		part = []txcore.SemiEntry{{Name: wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}, Amount: acctGas(toBTC)}}
	}
	left := payNativeM(t, r, restore(), xap.NativeMRequest{Source: one, ToM: &invoice}, hideFee)
	right := payNativeM(t, r, restore(), xap.NativeMRequest{Source: two, ToM: &invoice}, hideFee)
	coins, _ := btcTOutputs(t, f, acctChange(t, f, signed), 2, 10_000)
	acctReady(t, f, r.c, 123)
	r.replay(t)
	parent := boundaryTx(t, coins[1].PreviousTransaction)
	point := envelope.OutPoint{Hash: parent.TxHash(), Index: coins[1].OutputIndex}
	btcInvoice, err := f.host.BTCMInvoice(r.x)
	planOK(t, err)
	status, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	ethInvoice, err := f.host.ETHMInvoice(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, status.Instance, r.g.network.Genesis)
	planOK(t, err)
	confirm := func(tx *wire.NativeXAPSemiSpendFull, change bool) *xap.NativeTStatus {
		t.Helper()
		outputs, err := r.c.NativeTOutputs(ctx, owner, nil, 1)
		planOK(t, err)
		before := n.submits.Load()
		ack, err := r.c.BroadcastNativeM(ctx, tx)
		planOK(t, err)
		if err := r.c.ReleaseBasket(ctx, account.PlanNativeChain, tx.TxID().String()); !errors.Is(err, xap.ErrSUTXOLocked) {
			t.Fatalf("pending native release: %v", err)
		}
		id := confirmPlanPayment(t, r, outputs, tx, 0, before, ack)
		planOK(t, r.c.ReleaseBasket(ctx, account.PlanNativeChain, id))
		item, err := r.c.NativeTTransaction(ctx, id)
		planOK(t, err)
		count := 1
		if change {
			count++
		}
		if len(item.Outputs) != count || item.Spendable(1) != change || !item.Spent[0] || item.Spendable(0) || item.Outputs[0].Output.SAssets == nil || len(item.Outputs[0].Output.Assets) != 0 || item.SatFee != 0 || len(tx.ProofBytes()) != 128 {
			t.Fatal("D3 must not leave a spendable intermediate output")
		}
		if _, err := r.c.BroadcastNativeM(ctx, tx); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != before+1 {
			t.Fatalf("repeated D3: %v", err)
		}
		t.Logf("native D3 S=%d signed=%d B proof=%d B BTCAt=%d ETHAt=%d", item.Block.Height, len(tx.FullBytes()), len(tx.ProofBytes()), item.BTCAt, item.ETHAt)
		return item
	}
	dst := xap.BTCBasketDestination{Point: point, Invoice: btcInvoice}
	wrongDst := dst
	wrongDst.Invoice.View[0] ^= 1
	if bad, err := r.c.SignNativeBasketToBTC(ctx, restore(), left, wrongDst); err == nil || bad != nil {
		t.Fatal("signed altered invoice")
	}
	bt, err := r.c.SignNativeBasketToBTC(ctx, restore(), left, dst, part...)
	planOK(t, err)
	if other, err := r.c.SignNativeM(ctx, restore(), xap.NativeMRequest{Source: left, ToT: owner}); !errors.Is(err, xap.ErrSUTXOLocked) || other != nil {
		t.Fatalf("local payment reused a signed D3 source: %v", err)
	}
	live, err = r.c.RestoreNativeBaskets(ctx, restore(), 1)
	planOK(t, err)
	if len(live.Outputs) != 2 || live.Frozen["gas"] == nil || live.Frozen["gas"].Cmp(acctGas(leftGas)) != 0 ||
		live.Available["gas"] == nil || live.Available["gas"].Cmp(acctGas(toETH)) != 0 ||
		live.Spendable["gas"] == nil || live.Spendable["gas"].Cmp(acctGas(leftGas+toETH)) != 0 {
		t.Fatal("native D3 reserved more or less than the selected M basket")
	}
	for _, o := range live.Outputs {
		held := o.Point.Hash == envelope.TxID(left.Hash) && o.Point.Index == left.Index
		if o.Frozen != held || held && o.PendingTxID != bt.TxID().String() || !held && o.PendingTxID != "" {
			t.Fatal("wrong native source or signed reference")
		}
	}
	depBTC := confirm(bt, len(part) > 0)
	var changeID string
	if len(part) > 0 {
		back := wire.OutPoint{Hash: bt.TxID(), Index: 1}
		held, e := r.c.RestoreNativeM(ctx, restore())
		planOK(t, e)
		if len(held.Coins) != 2 {
			t.Fatal("M exit detached the other input or lost its local return")
		}
		found := false
		for _, coin := range held.Coins {
			if coin.OutPoint == back && len(coin.Assets) == 1 && coin.Assets[0].Amount.Cmp(acctGas(4)) == 0 {
				found = true
			}
		}
		if !found {
			t.Fatal("missing four GAS M return at actual vout 1")
		}
		self, e := restore().ETHMInvoice(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, status.Instance, r.g.network.Genesis)
		planOK(t, e)
		change, e := r.c.SignNativeMToETH(ctx, restore(), back, self)
		planOK(t, e)
		changeID = confirm(change, false).TxID
	}
	et, err := r.c.SignNativeMToETH(ctx, restore(), right, ethInvoice)
	planOK(t, err)
	depETH := confirm(et, false)
	bp, err := r.c.BTCMFromNative(ctx, btcInvoice.Address, nil, 1)
	planOK(t, err)
	ep, err := r.c.ETHMFromNative(ctx, ethInvoice.Address, nil, 1)
	planOK(t, err)
	if len(bp.Rows) != 1 || len(ep.Rows) != 1 || bp.Rows[0].TxID != depBTC.TxID || ep.Rows[0].TxID != depETH.TxID ||
		depBTC.BTCAt != 129 || depBTC.ETHAt != 0 || depETH.ETHAt != 386 || depETH.BTCAt != 0 {
		t.Fatal("wrong native source or arrival position")
	}
	balances := func(run *planChainRun, live bool) {
		t.Helper()
		local, err := run.c.RestoreNativeBaskets(ctx, restore(), 1)
		planOK(t, err)
		if len(local.Outputs)+len(local.Available)+len(local.Frozen)+len(local.Immature) != 0 {
			t.Fatal("native D3 left a local balance")
		}
		bm, err := run.c.RestoreBTCBaskets(ctx, f.host, 1)
		planOK(t, err)
		em, err := run.c.RestoreETHBaskets(ctx, f.host, 1)
		planOK(t, err)
		if !live {
			if len(bm.Outputs)+len(em.Outputs) != 0 {
				t.Fatal("external basket present before E or after spend")
			}
			return
		}
		if changeID != "" {
			mine, e := run.c.RestoreETHBaskets(ctx, restore(), 1)
			planOK(t, e)
			if len(mine.Outputs) != 1 || mine.Outputs[0].Point.Hash.String() != changeID || mine.Immature["gas"] == nil || mine.Immature["gas"].Cmp(acctGas(4)) != 0 {
				t.Fatal("replayed M return missing at ETH E")
			}
		}
		if len(bm.Outputs) != 1 || bm.Outputs[0].Point != point || bm.Outputs[0].MatureAt != depBTC.BTCAt+1 ||
			len(em.Outputs) != 1 || em.Outputs[0].Point.Hash.String() != depETH.TxID || em.Outputs[0].Point.Index != 0 || em.Outputs[0].MatureAt != depETH.ETHAt+1 ||
			bm.Immature["gas"] == nil || bm.Immature["gas"].Cmp(acctGas(toBTC)) != 0 || em.Immature["gas"] == nil || em.Immature["gas"].Cmp(acctGas(toETH)) != 0 {
			t.Fatal("wrong D3 target reference, maturity or amount")
		}
	}
	balances(r, false)
	acctBlocks(t, f, 6)
	targetHead := acctReady(t, f, r.c, 129)
	r.ethThrough(t, 386)
	r.replay(t)
	balances(r, true)
	keys := basketViewKeys(t, r)
	defer keys.Clear()
	paidBTC := checkBasketDisclosure(t, r.c, keys, r.x.Chain, point, true, "gas", acctGas(toBTC))
	paidETH := checkBasketDisclosure(t, r.c, keys, accounteth.Chain, envelope.OutPoint{Hash: envelope.TxID(et.TxID())}, true, "gas", acctGas(toETH))
	if paidBTC.Source != account.PlanNativeChain || paidBTC.Origin != depBTC.TxID || paidETH.Source != account.PlanNativeChain || paidETH.Origin != depETH.TxID {
		t.Fatal("wrong D3 source for M disclosure")
	}
	peer.native.follow(t, n)
	peer.replay(t)
	balances(peer, true)
	spend := xap.BTCBasketRequest{Points: []envelope.OutPoint{point}, Funding: coins[:1], GasFee: acctGas(nativeFee), Budget: b.Budget,
		Outputs: []xap.BTCBasketRecipient{{ToT: f.addr, Assets: units(toBTC)}}}
	back, err := r.c.SignBTCBasket(ctx, f.host, set, spend)
	planOK(t, err)
	actual, err := indexapi.ReadBTCOriginal(back.HostTxID(), back.Bytes())
	planOK(t, err)
	if len(actual.TxIn) != 2 || actual.TxIn[1].PreviousOutPoint != point {
		t.Fatal("wrong physical BTC input")
	}
	checkAcctFee(t, sendAcct(t, f, r.c, back, 130), acctGas(nativeFee), true)
	r.replay(t)
	next, err := r.c.PrepareETHBasket(ctx, f.host, set, xap.ETHBasketRequest{
		Points: []envelope.OutPoint{{Hash: envelope.TxID(et.TxID())}}, Assets: units(toETH), ToT: ethInvoice.Address, GasFee: acctGas(nativeFee)})
	planOK(t, err)
	nonce, err = indexapi.DecimalUint(next.Quote().Nonce)
	planOK(t, err)
	backETH, err := f.host.SignETHBasket(ctx, r.c, r.g.network, next, ethMBudget(nonce))
	planOK(t, err)
	r.sendETHM(t, backETH, 387, nativeFee, true)
	peer.replay(t)
	balances(peer, false)
	r.dir = t.TempDir()
	r.reopenNative(t)
	balances(r, false)
	planOK(t, r.c.VerifyBasketMDisclosure(ctx, paidBTC))
	planOK(t, r.c.VerifyBasketMDisclosure(ctx, paidETH))
	t.Logf("native D3 BTC %d GAS and ETH %d GAS spent at E+1, replay agrees", toBTC, toETH)

	// Move the physical spend into E. Its BTC input is now spent before
	// the target could bind at block end. The independent ETH exit and
	// the native departure must not be rolled back with the BTC credit.
	f.node.call(t, ctx, "", "invalidateblock", []any{targetHead.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(back.Bytes())}}, nil)
	acctBlocks(t, f, 1)
	checkEarly := func(run *planChainRun) {
		t.Helper()
		tip := acctReady(t, f, run.c, 130)
		failed := acctTx(t, run.c, tip, back.HostTxID())
		checkAcctFee(t, failed, acctGas(nativeFee), false)
		if failed.Block.Height != 129 || len(failed.Result.Created)+len(failed.Result.Consumed) != 0 ||
			len(failed.Result.Changes) != 1 || failed.Result.Changes[0].Delta.Cmp(acctGas(-nativeFee)) != 0 {
			t.Fatal("early BTC spend applied business or lost the fee")
		}
		old, err := run.c.NativeTTransaction(ctx, depBTC.TxID)
		planOK(t, err)
		if !old.InvalidTarget || old.BTCAt != depBTC.BTCAt || old.Block != depBTC.Block || !old.Spent[0] || old.Spendable(0) {
			t.Fatal("BTC target invalidation changed the native departure")
		}
		if err := run.c.VerifyBasketMDisclosure(ctx, paidBTC); !errors.Is(err, indexapi.ErrNotFound) {
			t.Fatalf("invalid native BTC receipt still verifies: %v", err)
		}
		planOK(t, run.c.VerifyBasketMDisclosure(ctx, paidETH))
		unchanged, err := run.c.ETHTransaction(ctx, backETH.HostTxID())
		planOK(t, err)
		if unchanged.Event == nil || !unchanged.Event.Result.Accepted() ||
			!slices.Equal(unchanged.Event.Result.Consumed, []envelope.OutPoint{{Hash: envelope.TxID(et.TxID())}}) {
			t.Fatal("independent ETH receipt was lost or consumed differently")
		}
		balances(run, false)
	}
	checkEarly(r)
	r.dir = t.TempDir()
	r.reopenNative(t)
	checkEarly(r)
}
