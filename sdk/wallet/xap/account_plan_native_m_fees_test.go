//go:build xap_plan_chain && xap_account_regtest && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	l1 "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Split one registered GAS basket using the actual output vector.
func splitNativeGas(t *testing.T, r *planChainRun, w *xap.HostWallet, fee int64, values ...int64) *wire.NativeXAPFrame {
	t.Helper()
	ctx := t.Context()
	page, err := r.c.NativeTOutputs(ctx, w.Address(), nil, 2)
	planOK(t, err)
	if len(page.Coins) != 1 || !page.Coins[0].Spendable {
		t.Fatal("missing mature funding")
	}
	coin := page.Coins[0]
	a := coin.Previous.Output.Assets.Clone()
	fixed := coin.Previous.Assets[a[0].Name]
	prev := map[wire.OutPoint]txscript.NativeXAPPrevout{coin.OutPoint: coin.Previous}
	lock := coin.Previous.Output.PkScript
	var outputs []*wire.TxOut
	for _, value := range values {
		next := a.Clone()
		next[0].Amount.Value = acctGas(value)
		outputs = append(outputs, wire.NewTxOut(0, next, lock))
	}
	unsigned, err := xap.PrepareNativeTransfer(page.Context, page.Heads.Native.Height+1, []*wire.TxIn{wire.NewTxIn(&coin.OutPoint, nil, nil)},
		outputs, prev, &fixed, acctGas(fee), new(big.Int), 0, acctMaxData)
	planOK(t, err)
	fuel, err := w.SignNativeXAPTransparent(unsigned, page.Context, prev, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	settleNativePayment(t, r, page, fuel, fee, false)

	return fuel
}

// The same physical sat change must be usable by the next payment.
// No sats-only output is an XAP holding or a private recovery entry.
func TestAccountPlanNativeMFees(t *testing.T) {
	// Count each real sat input and change as T. Preserve 40 M for Bob
	// and 50 T for Alice to convert using the exact independent fee input.
	const (
		hideSats   = 2*10 + wantMOutput + 5
		splitGas   = wantMInput + 2*10 + 2*wantMOutput + 2*5 - 20
		openGas    = wantMInput + 10 + 2*5 - 15
		exactGas   = 3*10 + wantMOutput + 5 - 10
		principal  = 40 + openGas + exactGas
		fundingGas = 20 + principal + splitGas + 50
		rewards    = 20 + splitGas + openGas
		satLeft    = 999000 - hideSats
	)
	old := l1.CHAIN
	l1.CHAIN = l1.ChainRegtest
	t.Cleanup(func() { l1.CHAIN = old })
	exact := txcore.NativeTToMLayout()
	exact.Transparent = nil
	r := planWithNative(t, nil, 1, newPlanPOS(t), "", planMVerifiers(t, exact))
	ctx, n, f := t.Context(), r.native, r.f
	funding := planSatFunding(t, r)
	preview := payPlanItem(t, r, 116, false, "", []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(fundingGas), Precision: acctGasPrec}})
	claimPlanItem(t, r, preview, "")
	n.confirm(t, r.replay(t))
	r.replay(t)
	fuel := splitNativeGas(t, r, f.host, 20, principal, splitGas+50)
	self, err := r.c.NativeMInvoice(ctx, f.host)
	planOK(t, err)
	_, bob, _ := offlineAccountReader(t)
	receiver, err := r.c.NativeMInvoice(ctx, bob())
	planOK(t, err)
	submit := func(q xap.NativeMRequest, gas int64, change int64, index uint32) wire.OutPoint {
		t.Helper()
		c := r.c
		signed, err := c.SignNativeM(ctx, f.host, q)
		planOK(t, err)
		id := signed.TxID().String()
		before := n.submits.Load()
		ack, err := c.BroadcastNativeM(ctx, signed)
		planOK(t, err)
		all := n.pool.TxDescs()
		if len(all) != 1 || all[0].Fee != q.SatFee || n.submits.Load() != before+1 || ack.HostTxID != id || ack.Result != "submitted" {
			t.Fatal("unexpected pool entry or sat fee")
		}
		row := all[0]
		if gas == 0 && len(row.FeeAssets) != 0 || gas > 0 && (len(row.FeeAssets) != 1 || row.FeeAssets[0].Amount.Value.Cmp(acctGas(gas)) != 0) {
			t.Fatal("wrong pending GAS component")
		}
		pending, err := c.TrackNativeT(ctx, id)
		planOK(t, err)
		if pending.State != "pending" || pending.ProposedSats != q.SatFee || pending.ProposedFee == nil ||
			pending.ProposedFee.Cmp(acctGas(gas)) != 0 || !bytes.Equal(pending.Pending, signed.FullBytes()) {
			t.Fatal("SDK and pool disagree on fee")
		}
		block := n.templateFee(t, n.pool, q.SatFee)(row.Tx.MsgTx())
		reward := block.Transactions[0].TxOut[0]
		if gas == 0 && len(reward.Assets) != 0 ||
			gas > 0 && (len(reward.Assets) != 1 || reward.Assets[0].Name.Ticker != "gas" || reward.Assets[0].Amount.Value.Cmp(acctGas(gas)) != 0) {
			t.Fatal("wrong miner GAS component")
		}
		n.accept(t, r.replay(t), block)
		n.pool.RemoveTransaction(row.Tx, false)
		r.replay(t)
		paid, err := c.NativeTTransaction(ctx, id)
		planOK(t, err)
		if paid.SatFee != q.SatFee || paid.GasFee.Cmp(acctGas(gas)) != 0 ||
			!bytes.Equal(paid.Original, signed.FullBytes()) || !paid.Spendable(index) ||
			!txscript.PlanSat(paid.Outputs[index].Output) || paid.Outputs[index].Output.Value != change {
			t.Fatal("lost M payment, sat change or fee")
		}
		if _, err := c.BroadcastNativeM(ctx, signed); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != before+1 {
			t.Fatalf("duplicate mixed payment: %v", err)
		}
		t.Logf("S=%d paid %d sat and %d GAS, change %d sat, signed %d B", n.tip().Height, q.SatFee, gas, change, len(signed.FullBytes()))
		return wire.OutPoint{Hash: signed.TxID(), Index: index}
	}
	q := xap.NativeMRequest{Source: wire.OutPoint{Hash: fuel.TxID()}, SatInputs: []wire.OutPoint{funding}, SatFee: hideSats - 1, ToM: &self}
	if xwire.NativeCEnabled {
		// Pin the principal so the missing sat cannot be paid from the GAS input.
		q.Amount = acctGas(principal)
	}
	if signed, err := r.c.SignNativeM(ctx, f.host, q); !errors.Is(err, indexapi.ErrRequest) || signed != nil {
		t.Fatalf("accepted a T to M payment one sat short: %v", err)
	}
	q.SatFee = hideSats
	sat1 := submit(q, 0, satLeft, 1)
	gas := wire.OutPoint{Hash: fuel.TxID(), Index: 1}
	q = xap.NativeMRequest{Source: wire.OutPoint{Hash: sat1.Hash}, ToM: &receiver, Gas: &gas, Amount: acctGas(40), SatFee: 20, SatInputs: []wire.OutPoint{sat1, sat1}}
	if signed, err := r.c.SignNativeM(ctx, f.host, q); !errors.Is(err, indexapi.ErrRequest) || signed != nil {
		t.Fatalf("reused the same sat output: %v", err)
	}
	q.SatInputs = q.SatInputs[:1]
	sat2 := submit(q, splitGas, satLeft-20, 3)
	sat3 := submit(xap.NativeMRequest{Source: wire.OutPoint{Hash: sat2.Hash, Index: 1}, ToT: f.addr, SatInputs: []wire.OutPoint{sat2}, SatFee: 15}, openGas, satLeft-35, 1)
	check := func() {
		t.Helper()
		c := r.c
		page, err := c.NativeSatOutputs(ctx, f.addr, nil, 2)
		planOK(t, err)
		if len(page.Coins) != 1 || page.Coins[0].OutPoint != sat3 || page.Coins[0].Previous.Output.Value != satLeft-35 {
			t.Fatal("sat change on replay")
		}
		state, err := c.RestoreNativeM(ctx, bob())
		planOK(t, err)
		if len(state.Coins) != 1 || len(state.Coins[0].Assets) != 1 || state.Coins[0].Assets[0].Amount.Cmp(acctGas(40)) != 0 {
			t.Fatal("wrong split recipient recovery")
		}
		supply, err := c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		inv := supply.Inventory
		if supply.Supply.Native.Cmp(acctGas(fundingGas)) != 0 || inv.NetToPrivate == nil || inv.NetToPrivate.Cmp(acctGas(40)) != 0 || inv.Payments.Amount.Cmp(acctGas(50+exactGas)) != 0 || inv.Rewards.Amount.Cmp(acctGas(rewards)) != 0 {
			t.Fatalf("expected T %d, net M 40 and miner GAS %d", 50+exactGas, rewards)
		}
		for i, op := range []wire.OutPoint{sat1, sat2, sat3} {
			st, err := c.NativeTTransaction(ctx, op.Hash.String())
			planOK(t, err)
			if st.SatFee != []int64{hideSats, 20, 15}[i] || st.GasFee.Cmp(acctGas([]int64{0, splitGas, openGas}[i])) != 0 {
				t.Fatal("replayed fee mismatch")
			}
		}
	}
	check()
	r.dir = t.TempDir()
	r.reopenNative(t)
	check()

	// Three T inputs fund M and sat change. One more sat would leave
	// one GAS, insufficient to fund the extra T change output.
	credit := wire.OutPoint{Hash: sat3.Hash}
	q = xap.NativeMRequest{Source: wire.OutPoint{Hash: sat2.Hash, Index: 2}, Gas: &credit, ToM: &self, SatInputs: []wire.OutPoint{sat3}, SatFee: 11}
	if signed, err := r.c.SignNativeM(ctx, f.host, q); !errors.Is(err, indexapi.ErrRequest) || signed != nil {
		t.Fatalf("silently converted unreturnable GAS into a tip: %v", err)
	}
	q.SatFee = 10
	last := submit(q, exactGas, satLeft-45, 1)
	r.dir = t.TempDir()
	r.reopenNative(t)
	tx, err := r.c.NativeTTransaction(ctx, last.Hash.String())
	planOK(t, err)
	if len(tx.Inputs) != 3 || len(tx.Outputs) != 2 || tx.GasFee.Cmp(acctGas(exactGas)) != 0 || tx.SatFee != 10 ||
		!tx.Spendable(1) || tx.Outputs[1].Output.Value != satLeft-45 {
		t.Fatal("extra GAS change or wrong final fee")
	}
	state, err := r.c.RestoreNativeM(ctx, f.host)
	planOK(t, err)
	if len(state.Coins) != 1 || state.Coins[0].OutPoint != (wire.OutPoint{Hash: last.Hash}) || len(state.Coins[0].Assets) != 1 || state.Coins[0].Assets[0].Amount.Cmp(acctGas(50)) != 0 {
		t.Fatal("exact fee changed the 50 GAS principal")
	}
	s, err := r.c.NativeTSupply(ctx, "gas")
	planOK(t, err)
	if s.Inventory.NetToPrivate == nil || s.Inventory.NetToPrivate.Cmp(acctGas(90)) != 0 || s.Inventory.Payments.Amount.Sign() != 0 || s.Inventory.Rewards.Amount.Cmp(acctGas(rewards+exactGas)) != 0 || s.Supply.Native.Cmp(acctGas(fundingGas)) != 0 {
		t.Fatal("final exact fee did not reconcile with registered GAS")
	}
}
