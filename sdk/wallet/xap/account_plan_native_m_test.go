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

func planMVerifiers(t *testing.T, extra ...txcore.SemiLayout) *txcore.SemiVerifiers {
	t.Helper()
	// One local setup per actual layout, shared by the independent readers.
	exit := txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{{Tier: txcore.TierAssetHidden, Entries: 1}}, Groups: [][]int{{1}}}
	paid := txcore.EthereumSemiLocalMoveLayout()
	paid.Groups = nil
	paid.Transparent = []int{1, 1}
	// Without a GAS input or GAS change, plain funding stays outside
	// the asset proof. One M to one M already shares the exit shape.
	satMint := txcore.NativeTToMLayout()
	satMint.Inputs, satMint.Transparent = satMint.Inputs[:1], nil
	satSplit := txcore.NativeSemiSplitLayout()
	satSplit.Inputs, satSplit.Transparent = satSplit.Inputs[:1], nil
	layouts := []txcore.SemiLayout{satMint, satSplit, txcore.NativeTToMLayout(), txcore.EthereumSemiLocalMoveLayout(), txcore.NativeSemiSplitLayout(),
		{Inputs: []txcore.SemiInputLayout{{Tier: txcore.TierAssetHidden, Entries: 1}}, Transparent: []int{1}}, paid, exit}
	return basketParameters(t, append(layouts, extra...)...)
}

func basketVerifiers(t *testing.T, layouts ...txcore.SemiLayout) []*txcore.SemiVerifier {
	t.Helper()
	var set []*txcore.SemiVerifier
	for _, layout := range layouts {
		raw, pin, err := txcore.PrepareSemiDevelopment(layout, liveBudget)
		planOK(t, err)
		verifier, err := txcore.LoadSemiDevelopment(layout, liveBudget, raw, pin)
		planOK(t, err)
		set = append(set, verifier)
	}
	return set
}

func basketParameters(t *testing.T, layouts ...txcore.SemiLayout) *txcore.SemiVerifiers {
	t.Helper()
	v, err := txcore.NewSemiVerifiers(basketVerifiers(t, layouts...)...)
	planOK(t, err)
	return v
}

func payNativeM(t *testing.T, r *planChainRun, wallet *xap.HostWallet, q xap.NativeMRequest, fee int64) wire.OutPoint {
	t.Helper()
	return payNativeSigned(t, r, wallet, fee, func() (*wire.NativeXAPSemiSpendFull, error) {
		return r.c.SignNativeM(t.Context(), wallet, q)
	})
}

func payNativeSigned(t *testing.T, r *planChainRun, wallet *xap.HostWallet, fee int64, sign func() (*wire.NativeXAPSemiSpendFull, error)) wire.OutPoint {
	t.Helper()
	ctx, n := t.Context(), r.native
	page, err := r.c.NativeTOutputs(ctx, wallet.Address(), nil, 2)
	planOK(t, err)
	before := n.submits.Load()
	signed, err := sign()
	if err != nil {
		t.Fatalf("native M signing at parent %d: %v", n.tip().Height, err)
	}
	ack, err := r.c.BroadcastNativeM(ctx, signed)
	if err != nil {
		t.Fatalf("native M submission at parent %d: %v", n.tip().Height, err)
	}
	confirmPlanPayment(t, r, page, signed, fee, before, ack)
	if _, err := r.c.BroadcastNativeM(ctx, signed); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != before+1 {
		t.Fatalf("spent private payment was submitted twice: %v", err)
	}
	t.Logf("S=%d native payment fee=%d GAS signed=%d B", n.tip().Height, fee, len(signed.FullBytes()))
	return wire.OutPoint{Hash: signed.TxID()}
}

func TestAccountPlanNativeM(t *testing.T) {
	// The two equal registrations are interchangeable before payment.
	// Both private transfers spend a separate T input and return T change.
	const (
		hideFee = 2*10 + wantMOutput + 5
		sendFee = wantMInput + 10 + wantMOutput + 5
		openFee = wantMInput + 5
		start   = hideFee + sendFee + 20
		rewards = hideFee + sendFee + openFee
	)
	ctx := t.Context()
	alice, importA, readA := offlineAccountReader(t)
	bob, importB, readB := offlineAccountReader(t)
	r := planWithNative(t, nil, 1, newPlanPOS(t), "", planMVerifiers(t))
	n := r.native
	n.confirm(t, r.replay(t))
	basket := []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(start), Precision: acctGasPrec}}
	first := payPlanItem(t, r, 115, false, alice, basket)
	claimPlanItem(t, r, first, alice)
	original, err := r.c.BTCTransaction(ctx, first.HostTxID)
	planOK(t, err)
	r.spend = acctSpend{prev: original.Host.Original, vout: 0}
	second := payPlanItem(t, r, 122, false, alice, basket)
	n.confirm(t, r.replay(t))
	r.replay(t)
	src, err := r.c.BTCExport(ctx, second.HostTxID)
	planOK(t, err)
	arrival, err := src.Anchor(0)
	planOK(t, err)
	member := sendPlanAnchor(t, r, arrival, false)
	n.accept(t, r.replay(t), n.templates(t, n.pool)(arrival))
	n.pool.RemoveTransaction(member, false)
	liveReady(t, r.f, r.c)
	invoice, err := r.c.NativeMInvoice(ctx, importA())
	planOK(t, err)
	funds, err := r.c.NativeTOutputs(ctx, alice, nil, 2)
	planOK(t, err)
	if len(funds.Coins) != 2 || funds.Next != nil {
		t.Fatal("missing independent registrations")
	}
	request := xap.NativeMRequest{Source: funds.Coins[0].OutPoint, Gas: &funds.Coins[1].OutPoint, ToM: &invoice}
	if _, err := r.c.SignNativeM(ctx, importA(), request); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("immature registration: %v", err)
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	funds, err = r.c.NativeTOutputs(ctx, alice, nil, 2)
	planOK(t, err)
	if len(funds.Coins) != 2 || !funds.Coins[0].Spendable || !funds.Coins[1].Spendable {
		t.Fatal("missing mature registrations")
	}
	wrong := invoice
	wrong.View[0] ^= 1
	request.ToM = &wrong
	if _, err := r.c.SignNativeM(ctx, importA(), request); err == nil {
		t.Fatal("unbound recipient")
	}
	request.ToM = &invoice

	inventory := func(run *planChainRun, hidden, visible, reward int64, count uint64) {
		t.Helper()
		x, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		a := x.Inventory
		if x.Heads.Native != run.native.tip() || x.Supply.Asset.TxID != r.id || x.Supply.Native.Cmp(acctGas(2*start)) != 0 ||
			a.Registrations.Count != 0 || a.Withdrawals.Count != 0 || a.NetToPrivate == nil || a.NetToPrivate.Cmp(acctGas(hidden)) != 0 ||
			a.Payments.Amount.Cmp(acctGas(visible)) != 0 || a.Rewards.Count != count || a.Rewards.Amount.Cmp(acctGas(reward)) != 0 {
			t.Fatalf("native supply differs at %d: %+v", run.native.tip().Height, a)
		}
	}
	restore := func(run *planChainRun, wallet *xap.HostWallet, received, spent int, expected wire.OutPoint) {
		t.Helper()
		state, err := run.c.RestoreNativeM(ctx, wallet)
		planOK(t, err)
		if state.Heads.Native != run.native.tip() || state.Received != received || state.Spent != spent || len(state.Coins) != received-spent {
			t.Fatalf("wrong recovered counts at %d: received=%d spent=%d live=%d", run.native.tip().Height, state.Received, state.Spent, len(state.Coins))
		}
		if len(state.Coins) > 0 {
			coin := state.Coins[0]
			if coin.OutPoint != expected || len(coin.Assets) != 1 || coin.Assets[0].Name.Ticker != "gas" || coin.Assets[0].Amount.Cmp(acctGas(start)) != 0 {
				t.Fatal("recovered the wrong M output")
			}
		}
	}
	toM := payNativeM(t, r, importA(), request, hideFee)
	inventory(r, start, start-hideFee, hideFee, 1)
	r.dir = t.TempDir()
	r.reopenNative(t)
	inventory(r, start, start-hideFee, hideFee, 1)
	restore(r, importA(), 1, 0, toM)
	restore(r, importB(), 0, 0, wire.OutPoint{})
	funds, err = r.c.NativeTOutputs(ctx, alice, nil, 2)
	planOK(t, err)
	if len(funds.Coins) != 1 || funds.Coins[0].OutPoint.Hash != toM.Hash || funds.Coins[0].OutPoint.Index != 1 ||
		funds.Coins[0].Previous.Output.Assets[0].Amount.Value.Cmp(acctGas(start-hideFee)) != 0 {
		t.Fatal("public change included M")
	}
	receiver, err := r.c.NativeMInvoice(ctx, importB())
	planOK(t, err)
	send := payNativeM(t, r, importA(), xap.NativeMRequest{Source: toM, Gas: &funds.Coins[0].OutPoint, ToM: &receiver}, sendFee)
	inventory(r, start, 20, hideFee+sendFee, 2)
	restore(r, importA(), 1, 1, wire.OutPoint{})
	restore(r, importB(), 1, 0, send)
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	inventory(peer, start, 20, hideFee+sendFee, 2)
	restore(peer, importB(), 1, 0, send)
	view := readB(true)
	recovered, err := peer.c.ViewNativeM(ctx, bob, view)
	planOK(t, err)
	if len(recovered.Coins) != 1 || recovered.Coins[0].OutPoint != send || recovered.Spent != 0 || recovered.Received != 1 {
		t.Fatal("native viewing capability failed to recover the live output")
	}
	incoming, err := peer.c.DiscloseNativeM(ctx, view, send, true)
	planOK(t, err)
	if d, err := peer.c.DiscloseNativeM(ctx, view, send, false); !errors.Is(err, indexapi.ErrRequest) || d != nil {
		t.Fatal("recipient capability was used for sender recovery")
	}
	view.Clear()
	sender := readA(false)
	outgoing, err := r.c.DiscloseNativeM(ctx, sender, send, false)
	sender.Clear()
	planOK(t, err)
	if outgoing.Blind != incoming.Blind || incoming.Amount.Cmp(acctGas(start)) != 0 ||
		outgoing.Amount.Cmp(incoming.Amount) != 0 || incoming.DeployID != r.id {
		t.Fatal("sender and recipient did not recover the same native commitment")
	}
	planOK(t, r.c.VerifyNativeMDisclosure(ctx, incoming))
	planOK(t, peer.c.VerifyNativeMDisclosure(ctx, outgoing))
	altered := *incoming
	altered.Amount = acctGas(start - 1)
	if err := r.c.VerifyNativeMDisclosure(ctx, &altered); err == nil {
		t.Fatal("accepted another native amount")
	}
	altered = *incoming
	altered.OutPoint.Index = 1
	if err := r.c.VerifyNativeMDisclosure(ctx, &altered); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("accepted change as a private output: %v", err)
	}
	toT := payNativeM(t, r, importB(), xap.NativeMRequest{Source: send, ToT: bob}, openFee)
	peer.native.follow(t, n)
	peer.replay(t)
	r.dir = t.TempDir()
	r.reopenNative(t)
	for _, run := range []*planChainRun{r, peer} {
		inventory(run, 0, 20+start-openFee, rewards, 3)
		planOK(t, run.c.VerifyNativeMDisclosure(ctx, incoming))
		restore(run, importA(), 1, 1, wire.OutPoint{})
		restore(run, importB(), 1, 1, wire.OutPoint{})
		got, err := run.c.NativeTOutputs(ctx, bob, nil, 2)
		planOK(t, err)
		if len(got.Coins) != 1 || got.Coins[0].OutPoint != toT || !got.Coins[0].Spendable ||
			got.Coins[0].Previous.Output.Assets[0].Amount.Value.Cmp(acctGas(start-openFee)) != 0 {
			t.Fatal("missing spendable public recipient")
		}
	}
	t.Logf("two BTC registrations of %d, final T 20+%d, miner GAS %d+%d+%d, independent replay and reopen", start, start-openFee, hideFee, sendFee, openFee)
}
