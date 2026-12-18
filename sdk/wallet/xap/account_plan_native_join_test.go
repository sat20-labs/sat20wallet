//go:build xap_plan_chain && xap_account_regtest && xapnative

package xap_test

import (
	"errors"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// The first payee alone gets more than either M input. The second
// payee and private change must be separate recoverable outputs.
func TestAccountPlanNativeJoin(t *testing.T) {
	ctx := t.Context()
	// Derive expectations from the physical vectors, independently of
	// the wallet quote. The join spends M,M,T and creates M,M,M,T.
	const (
		hideFee    = 10 + wantMOutput
		joinFee    = 2*wantMInput + 10 + 3*wantMOutput + 5
		openFee    = wantMInput + 5
		fundingGas = 25 + 2*(80+hideFee) + joinFee + 90
		rewards    = 25 + 2*hideFee + joinFee + openFee
	)
	m := txcore.SemiInputLayout{Tier: txcore.TierAssetHidden, Entries: 1}
	layout := txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m, m, {Tier: txcore.TierTransparent, Entries: 1}},
		Transparent: []int{1}, Groups: [][]int{{1}, {1}, {1}}}
	r := planWithNative(t, nil, 1, newPlanPOS(t), "", planMVerifiers(t, layout))
	n := r.native
	alice, importA, readA := offlineAccountReader(t)
	bob, importB, readB := offlineAccountReader(t)
	_, importC, readC := offlineAccountReader(t)
	n.confirm(t, r.replay(t))
	item := payPlanItem(t, r, 115, false, alice, []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(fundingGas), Precision: acctGasPrec}})
	claimPlanItem(t, r, item, alice)
	n.confirm(t, r.replay(t))
	r.replay(t)
	fund := splitNativeGas(t, r, importA(), 25, 80+hideFee, 80+hideFee, joinFee+90)
	self, err := r.c.NativeMInvoice(ctx, importA())
	planOK(t, err)
	b, err := r.c.NativeMInvoice(ctx, importB())
	planOK(t, err)
	c, err := r.c.NativeMInvoice(ctx, importC())
	planOK(t, err)
	funding := func(i uint32) wire.OutPoint { return wire.OutPoint{Hash: fund.TxID(), Index: i} }
	var income []wire.OutPoint
	for _, index := range []uint32{0, 1} {
		op := payNativeM(t, r, importA(), xap.NativeMRequest{Source: funding(index), ToM: &self}, hideFee)
		income = append(income, op)
	}
	r.dir = t.TempDir()
	r.reopenNative(t)
	state, err := r.c.RestoreNativeM(ctx, importA())
	planOK(t, err)
	if len(state.Coins) != 2 || state.Spent != 0 || state.Received != 2 {
		t.Fatal("lost an unspent receipt")
	}
	for _, coin := range state.Coins {
		if coin.OutPoint != income[0] && coin.OutPoint != income[1] || len(coin.Assets) != 1 || coin.Assets[0].Amount.Cmp(acctGas(80)) != 0 {
			t.Fatal("wrong private input after restart")
		}
	}
	gas := funding(2)
	q := xap.NativeMRequest{Source: income[1], Gas: &gas, ToM: &b, Amount: acctGas(90), Additional: []xap.NativeMPayment{{Invoice: c, Amount: acctGas(30)}}}
	reject := func() {
		t.Helper()
		if signed, err := r.c.SignNativeM(ctx, importA(), q); !errors.Is(err, indexapi.ErrRequest) || signed != nil {
			t.Fatalf("invalid aggregate signed: %v", err)
		}
	}
	reject()
	q.MoreInputs = []wire.OutPoint{income[1]}
	reject()
	q.MoreInputs[0] = income[0]
	q.Additional[0].Amount = acctGas(71)
	reject()
	q.Additional[0].Amount = acctGas(30)
	q.Additional[0].Invoice.View[0] ^= 1
	if signed, err := r.c.SignNativeM(ctx, importA(), q); err == nil || signed != nil {
		t.Fatal("last invoice was not checked")
	}
	q.Additional[0].Invoice = c
	first := payNativeM(t, r, importA(), q, joinFee)
	second := wire.OutPoint{Hash: first.Hash, Index: 1}
	change := wire.OutPoint{Hash: first.Hash, Index: 2}
	payment, err := r.c.NativeTTransaction(ctx, first.Hash.String())
	planOK(t, err)
	if len(payment.Inputs) != 3 || len(payment.Outputs) != 4 || payment.Outputs[3].Output.Assets[0].Amount.Value.Cmp(acctGas(90)) != 0 {
		t.Fatal("unexpected physical vector or T change")
	}
	open := func(k *xap.PersonalKeys, op wire.OutPoint, in bool, amount int64) *xap.NativeMDisclosure {
		t.Helper()
		defer k.Clear()
		d, err := r.c.DiscloseNativeM(ctx, k, op, in)
		planOK(t, err)
		if d.Amount.Cmp(acctGas(amount)) != 0 || d.Ticker != "gas" {
			t.Fatal("wrong opening")
		}
		return d
	}
	d1 := open(readB(true), first, true, 90)
	d2 := open(readC(true), second, true, 30)
	d3 := open(readA(true), change, true, 40)
	sent := open(readA(false), second, false, 30)
	if d1.Blind == d2.Blind || d1.Blind == d3.Blind || d2.Blind == d3.Blind || d2.Blind != sent.Blind {
		t.Fatal("openings must agree per output and differ between outputs")
	}
	recv := readB(true)
	wrong, err := r.c.DiscloseNativeM(ctx, recv, second, true)
	recv.Clear()
	if err == nil || wrong != nil {
		t.Fatal("one recipient opened a different recovery group")
	}
	payNativeM(t, r, importB(), xap.NativeMRequest{Source: first, ToT: bob}, openFee)
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		for _, d := range []*xap.NativeMDisclosure{d1, d2, d3} {
			planOK(t, run.c.VerifyNativeMDisclosure(ctx, d))
		}
		a, err := run.c.RestoreNativeM(ctx, importA())
		planOK(t, err)
		b, err := run.c.RestoreNativeM(ctx, importB())
		planOK(t, err)
		c, err := run.c.RestoreNativeM(ctx, importC())
		planOK(t, err)
		if a.Received != 3 || a.Spent != 2 || len(a.Coins) != 1 || a.Coins[0].OutPoint != change || b.Received != 1 || b.Spent != 1 || len(b.Coins) != 0 ||
			c.Received != 1 || c.Spent != 0 || len(c.Coins) != 1 || c.Coins[0].OutPoint != second {
			t.Fatal("joined payment disagrees after replay")
		}
		s, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if s.Supply.Native.Cmp(acctGas(fundingGas)) != 0 || s.Inventory.NetToPrivate == nil || s.Inventory.NetToPrivate.Cmp(acctGas(70)) != 0 ||
			s.Inventory.Payments.Amount.Cmp(acctGas(90+90-openFee)) != 0 || s.Inventory.Rewards.Amount.Cmp(acctGas(rewards)) != 0 {
			t.Fatalf("expected 70 M, %d T and %d miner GAS", 180-openFee, rewards)
		}
	}
	t.Logf("80+80 M -> 90 + 30 + 40 change, paid %d T GAS, first recipient later paid %d to convert to T", joinFee, openFee)
}
