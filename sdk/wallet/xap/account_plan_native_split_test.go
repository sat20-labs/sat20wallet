//go:build xap_plan_chain && xap_account_regtest && xapnative

package xap_test

import (
	"errors"
	"math/big"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Cover every hop, including the separate GAS input and change in the split.
const (
	birchGas      = 300
	birchMergeFee = 25 // two real registrations, one local basket
)

func planBirchCoins(t *testing.T, r *planChainRun, w *xap.HostWallet, terms asset.PublicDeployTerms, gas int64) xap.NativeTPage {
	t.Helper()
	ctx, n, alice := t.Context(), r.native, w.Address()
	n.confirm(t, r.replay(t))
	receipt := payPlanItem(t, r, 128, false, alice, []txcore.TieredPublicAsset{
		{Ticker: "gas", Amount: acctGas(gas + birchMergeFee), Precision: acctGasPrec},
		{Ticker: terms.Ticker, Amount: big.NewInt(25), Precision: terms.Precision},
	})
	claimPlanItem(t, r, receipt, alice)
	n.confirm(t, r.replay(t))
	r.replay(t)
	p, err := r.c.NativeTOutputs(ctx, alice, nil, 2)
	planOK(t, err)
	if p.Total != 2 || p.Next != nil || len(p.Coins) != 2 {
		t.Fatal("missing one of two independent registrations")
	}
	return p
}

func planBirchDeposit(t *testing.T, r *planChainRun, w *xap.HostWallet, terms asset.PublicDeployTerms, gas int64) xap.NativeTPage {
	t.Helper()
	ctx, alice := t.Context(), w.Address()
	p := planBirchCoins(t, r, w, terms, gas)
	var inputs []*wire.TxIn
	previous := make(map[wire.OutPoint]txscript.NativeXAPPrevout)
	var fixed txscript.NativeXAPRegisteredAsset
	basket := make(wire.TxAssets, 2)
	for _, coin := range p.Coins {
		if !coin.Spendable || len(coin.Previous.Output.Assets) != 1 {
			t.Fatal("expected a mature single-asset registration")
		}
		id := coin.OutPoint
		inputs = append(inputs, wire.NewTxIn(&id, nil, nil))
		previous[id] = coin.Previous
		a := coin.Previous.Output.Assets.Clone()[0]
		switch a.Name.Ticker {
		case "gas":
			if a.Amount.Value.Cmp(acctGas(gas+birchMergeFee)) != 0 {
				t.Fatal("wrong GAS amount on registration")
			}
			a.Amount.Value = acctGas(gas)
			fixed, basket[0] = coin.Previous.Assets[a.Name], a
		case terms.Ticker:
			basket[1] = a
		default:
			t.Fatal("unexpected registration")
		}
	}
	if basket[0].Name.Ticker != "gas" || basket[1].Name.Ticker != terms.Ticker || basket[1].Amount.Value.Cmp(big.NewInt(25)) != 0 {
		t.Fatal("wrong independent native receipts")
	}
	out := wire.NewTxOut(0, basket, p.Coins[0].Previous.Output.PkScript)
	base, err := xap.PrepareNativeTransfer(p.Context, p.Heads.Native.Height+1, inputs, []*wire.TxOut{out}, previous, &fixed, acctGas(birchMergeFee), new(big.Int), 0, acctMaxData)
	planOK(t, err)
	signed, err := w.SignNativeXAPTransparent(base, p.Context, previous, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	merge := settleNativePayment(t, r, p, signed, birchMergeFee, false)
	p, err = r.c.NativeTOutputs(ctx, alice, nil, 2)
	planOK(t, err)
	if p.Total != 1 || len(p.Coins) != 1 || !p.Coins[0].Spendable || p.Coins[0].OutPoint.Hash.String() != merge || len(p.Coins[0].Previous.Output.Assets) != 2 {
		t.Fatal("missing mature local basket")
	}
	return p
}

// A second asset must survive both private change and a public exit.
// Start with one locally merged basket; each subsequent input is a real UTXO.
func TestAccountPlanNativeSplit(t *testing.T) {
	ctx := t.Context()
	r := planWithNative(t, nil, 1, newPlanPOS(t), "", planMVerifiers(t))
	n := r.native
	terms := acctTerms("xapbirch", 25)
	reg := planLocalMint(t, r, terms)
	alice, importA, readA := offlineAccountReader(t)
	_, importB, readB := offlineAccountReader(t)
	p := planBirchDeposit(t, r, importA(), terms, birchGas)
	coin := p.Coins[0]
	basket := coin.Previous.Output.Assets.Clone()
	if basket[0].Name.Ticker != "gas" || basket[1].Name.Ticker != terms.Ticker {
		t.Fatal("the local merge changed the basket")
	}
	lock := coin.Previous.Output.PkScript
	gas := coin.Previous.Assets[basket[0].Name]
	basket[0].Amount.Value = acctGas(birchGas - 20)
	previous := map[wire.OutPoint]txscript.NativeXAPPrevout{coin.OutPoint: coin.Previous}
	base, err := xap.PrepareNativeTransfer(p.Context, p.Heads.Native.Height+1,
		[]*wire.TxIn{wire.NewTxIn(&coin.OutPoint, nil, nil)},
		[]*wire.TxOut{wire.NewTxOut(0, basket[1:], lock), wire.NewTxOut(0, basket[:1], lock)},
		previous, &gas, acctGas(20), new(big.Int), 0, acctMaxData)
	planOK(t, err)
	signed, err := importA().SignNativeXAPTransparent(base, p.Context, previous, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	settleNativePayment(t, r, p, signed, 20, false)
	at := func(op wire.OutPoint, i uint32) *wire.OutPoint {
		return &wire.OutPoint{Hash: op.Hash, Index: i}
	}
	first := wire.OutPoint{Hash: signed.TxID()}
	invoice, err := r.c.NativeMInvoice(ctx, importA())
	planOK(t, err)
	const (
		hideFee  = 2*10 + wantMOutput + 5
		splitFee = wantMInput + 10 + 2*wantMOutput + 5
		openFee  = wantMInput + 10 + 2*5
		rewards  = 20 + hideFee + splitFee + openFee
	)
	hidden := payNativeM(t, r, importA(), xap.NativeMRequest{Source: first, Gas: at(first, 1), ToM: &invoice}, hideFee)
	bob, err := r.c.NativeMInvoice(ctx, importB())
	planOK(t, err)
	req := xap.NativeMRequest{Source: hidden, Gas: at(hidden, 1), ToM: &bob, Amount: big.NewInt(26)}
	if draft, err := r.c.SignNativeM(ctx, importA(), req); !errors.Is(err, indexapi.ErrRequest) || draft != nil {
		t.Fatalf("used GAS to make up a non-GAS shortfall: %v", err)
	}
	req.Amount = big.NewInt(10)
	split := payNativeM(t, r, importA(), req, splitFee)
	change := *at(split, 1)
	check := func(run *planChainRun, w *xap.HostWallet, want wire.OutPoint, value int64) {
		t.Helper()
		state, err := run.c.RestoreNativeM(ctx, w)
		planOK(t, err)
		if len(state.Coins) != 1 || state.Coins[0].OutPoint != want || len(state.Coins[0].Assets) != 1 ||
			state.Coins[0].Assets[0].Name.Ticker != terms.Ticker || state.Coins[0].Assets[0].Amount.Cmp(big.NewInt(value)) != 0 {
			t.Fatal("recovered the wrong original private output")
		}
	}
	check(r, importA(), change, 15)
	check(r, importB(), split, 10)
	recv := readB(true)
	d, err := r.c.DiscloseNativeM(ctx, recv, split, true)
	planOK(t, err)
	if wrong, err := r.c.DiscloseNativeM(ctx, recv, change, true); err == nil || wrong != nil {
		t.Fatal("recipient could disclose private change")
	}
	recv.Clear()
	send := readA(false)
	left, err := r.c.DiscloseNativeM(ctx, send, change, false)
	send.Clear()
	planOK(t, err)
	if d.Amount.Cmp(big.NewInt(10)) != 0 || left.Amount.Cmp(big.NewInt(15)) != 0 ||
		d.DeployID != reg.HostTxID() || d.Blind == left.Blind {
		t.Fatal("split openings were not independent")
	}
	if tx, err := r.c.SignNativeM(ctx, importA(), xap.NativeMRequest{Source: change, ToT: alice}); !errors.Is(err, indexapi.ErrRequest) || tx != nil {
		t.Fatalf("non-GAS output paid its own fee: %v", err)
	}
	payNativeM(t, r, importA(), xap.NativeMRequest{Source: change, Gas: at(split, 2), ToT: alice}, openFee)
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		planOK(t, run.c.VerifyNativeMDisclosure(ctx, d))
		planOK(t, run.c.VerifyNativeMDisclosure(ctx, left))
		check(run, importB(), split, 10)
		a, err := run.c.RestoreNativeM(ctx, importA())
		planOK(t, err)
		if a.Received != 2 || a.Spent != 2 || len(a.Coins) != 0 {
			t.Fatal("spent private change survived replay")
		}
		asset, err := run.c.NativeTSupply(ctx, terms.Ticker)
		planOK(t, err)
		g, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if asset.Heads != g.Heads || asset.Inventory.NetToPrivate == nil || asset.Inventory.NetToPrivate.Cmp(big.NewInt(10)) != 0 ||
			asset.Inventory.Payments.Amount.Cmp(big.NewInt(15)) != 0 || asset.Supply.Native.Cmp(big.NewInt(25)) != 0 ||
			g.Inventory.NetToPrivate == nil || g.Inventory.NetToPrivate.Sign() != 0 || g.Inventory.Payments.Amount.Cmp(acctGas(birchGas-rewards)) != 0 ||
			g.Inventory.Rewards.Count != 5 || g.Inventory.Rewards.Amount.Cmp(acctGas(rewards+birchMergeFee)) != 0 {
			t.Fatal("native split did not reconcile both deployments and five fee payments")
		}
	}
	t.Logf("25 birch became 10 M and 15 T via two private outputs, %d GAS became %d T and %d in rewards", birchGas+birchMergeFee, birchGas-rewards, rewards+birchMergeFee)
}
