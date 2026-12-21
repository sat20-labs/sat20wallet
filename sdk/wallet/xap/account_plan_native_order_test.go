//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && (darwin || linux)

package xap_test

import (
	"math/big"
	"testing"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/txcore"
)

// Check the protocol-only ordering against confirmed prevouts. Private
// outputs at 0, 1 and 3 must survive replay and be independently spendable.
func TestAccountPlanNativeOrder(t *testing.T) {
	ctx := t.Context()
	r := paymentPlan(t, paymentKeys(t), 3*time.Minute)
	addr, load, _ := offlineAccountReader(t)
	n := r.native
	n.confirm(t, r.replay(t))
	item := payPlanItem(t, r, 115, false, addr, []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(1770), Precision: acctGasPrec}})
	claimPlanItem(t, r, item, addr)
	n.confirm(t, r.replay(t))
	r.replay(t)
	split := splitNativeGas(t, r, load(), 30, 300, 560, 320, 560)
	point := func(i uint32) wire.OutPoint { return wire.OutPoint{Hash: split.TxID(), Index: i} }
	invoice, err := r.c.NativeMInvoice(ctx, load())
	planOK(t, err)
	code, err := r.c.NativeFRecipient(ctx, load())
	planOK(t, err)
	f := func(i uint32) wire.OutPoint {
		return payNativeF(t, r, load(), xap.NativeFRequest{Source: point(i), ToF: &code}, 60, code)
	}
	ops := [4]wire.OutPoint{point(0), f(1), payNativeM(t, r, load(), xap.NativeMRequest{Source: point(2), ToC: &invoice}, 20), f(3)}
	page, err := r.c.NativeTOutputs(ctx, addr, nil, 2)
	planOK(t, err)
	before := n.submits.Load()
	const fee = 10 + 100 + 20 + 100 + 50 + 25 + 5 + 50 + 5
	values := [5]*big.Int{acctGas(310), acctGas(111), acctGas(270), acctGas(400), acctGas(144)}
	signed := r.c.OrderedPayment(t, load(), ops, values, acctGas(fee))
	ack, err := r.c.BroadcastNativeF(ctx, signed)
	planOK(t, err)
	confirmPlanPayment(t, r, page, signed, fee, before, ack)
	at := func(i uint32) wire.OutPoint { return wire.OutPoint{Hash: signed.TxID(), Index: i} }
	check := func() {
		t.Helper()
		st, e := r.c.NativeTTransaction(ctx, signed.TxID().String())
		planOK(t, e)
		if len(st.Outputs) != 5 || st.GasFee.Cmp(acctGas(fee)) != 0 || st.Outputs[0].Full == nil || st.Outputs[3].Full == nil {
			t.Fatal("wrong interleaved settlement")
		}
		for _, i := range []int{2, 4} {
			if len(st.Outputs[i].Output.Assets) != 1 || st.Outputs[i].Output.Assets[0].Amount.Value.Cmp(values[i]) != 0 {
				t.Fatalf("lost T output %d", i)
			}
		}
		funds, e := r.c.RestoreNativeF(ctx, load(), 1)
		planOK(t, e)
		if len(funds.Outputs) != 2 || funds.Spendable["gas"] == nil || funds.Spendable["gas"].Cmp(acctGas(710)) != 0 {
			t.Fatal("F history lost a receipt or counted a predecessor")
		}
		m, e := r.c.RestoreNativeM(ctx, load())
		planOK(t, e)
		if len(m.Coins) != 1 || m.Coins[0].OutPoint != at(1) || len(m.Coins[0].Assets) != 1 || m.Coins[0].Assets[0].Amount.Cmp(values[1]) != 0 {
			t.Fatal("M receipt did not recover at output 1")
		}
		c, e := r.c.RestoreNativeC(ctx, load())
		planOK(t, e)
		if len(c.Coins) != 0 || c.Spent != 1 {
			t.Fatal("C source remained spendable")
		}
	}
	check()
	r.dir = t.TempDir()
	r.reopenNative(t)
	check()
	paid := payNativeF(t, r, load(), xap.NativeFRequest{Source: at(3), MoreInputs: []wire.OutPoint{at(0)}, ToT: addr}, 205, code)
	freed := payNativeM(t, r, load(), xap.NativeMRequest{Source: at(1), ToT: addr}, 55)
	r.dir = t.TempDir()
	r.reopenNative(t)
	for op, n := range map[wire.OutPoint]int64{paid: 505, freed: 56} {
		st, e := r.c.NativeTTransaction(ctx, op.Hash.String())
		planOK(t, e)
		if len(st.Outputs) != 1 || !st.Spendable(0) || len(st.Outputs[0].Output.Assets) != 1 || st.Outputs[0].Output.Assets[0].Amount.Value.Cmp(acctGas(n)) != 0 {
			t.Fatal("replayed net T amount changed")
		}
	}
	after, e := r.c.RestoreNativeF(ctx, load(), 1)
	planOK(t, e)
	m, e := r.c.RestoreNativeM(ctx, load())
	planOK(t, e)
	if len(after.Outputs) != 0 || len(m.Coins) != 0 || m.Spent != 1 {
		t.Fatal("a spent private receipt survived cold replay")
	}
	t.Logf("T F C F -> F M T F T, fee %d GAS, signed %d B, recovered and re-spent all three private receipts", fee, len(signed.FullBytes()))
}
