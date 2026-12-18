//go:build xap_plan_chain && xap_account_regtest && xapnative

package xap_test

import (
	"errors"
	"math/big"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Spend one part of a real private basket, then spend the whole change.
// Each hop pays the miner from the same GAS entry.
func TestAccountPlanNativeBasket(t *testing.T) {
	ctx := t.Context()
	split := txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{{Tier: txcore.TierAssetHidden, Entries: 2}}, Groups: [][]int{{1}, {2}}}
	params := basketParameters(t, txcore.NativeTToMBasketLayout(), split, txcore.NativeMToTBasketLayout())
	r := planWithNative(t, nil, 1, newPlanPOS(t), "", params)
	n := r.native
	terms := acctTerms("xapbirch", 25)
	planLocalMint(t, r, terms)
	alice, importA, _ := offlineAccountReader(t)
	_, importB, readB := offlineAccountReader(t)
	p := planBirchDeposit(t, r, importA(), terms, birchGas)
	coin := p.Coins[0]

	invoice, err := r.c.NativeMInvoice(ctx, importB())
	planOK(t, err)
	const (
		hideFee  = 10 + wantMOutput
		splitFee = wantMInput + 2*wantMOutput
		openFee  = wantMInput + 5
		rewards  = hideFee + splitFee + openFee
		left     = birchGas - 30 - rewards
	)
	hidden := payNativeM(t, r, importA(), xap.NativeMRequest{Source: coin.OutPoint, ToM: &invoice}, hideFee)
	checkM := func(run *planChainRun) {
		t.Helper()
		s, err := run.c.RestoreNativeM(ctx, importB())
		planOK(t, err)
		if s.Received != 1 || s.Spent != 0 || len(s.Coins) != 1 || s.Coins[0].OutPoint != hidden {
			t.Fatal("missing recovered private basket")
		}
		a := s.Coins[0].Assets
		if len(a) != 2 || a[0].Name.Ticker != "gas" || a[0].Amount.Cmp(acctGas(birchGas-hideFee)) != 0 || a[1].Name.Ticker != terms.Ticker || a[1].Amount.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("wrong recovered basket or T to M fee")
		}
	}
	checkM(r)
	reader := readB(true)
	d, err := r.c.DiscloseNativeM(ctx, reader, hidden, true)
	reader.Clear()
	if !errors.Is(err, indexapi.ErrUnsupported) || d != nil {
		t.Fatalf("shared opening released as a single disclosure: %v", err)
	}
	if signed, err := r.c.SignNativeM(ctx, importB(), xap.NativeMRequest{Source: hidden, Amount: big.NewInt(1), ToM: &invoice}); !errors.Is(err, indexapi.ErrUnsupported) || signed != nil {
		t.Fatalf("ambiguous partial basket amount: %v", err)
	}
	r.dir = t.TempDir()
	r.reopenNative(t)
	checkM(r)
	_, importC, _ := offlineAccountReader(t)
	recipient, err := r.c.NativeMInvoice(ctx, importC())
	planOK(t, err)
	first, second := coin.Previous.Output.Assets[0].Name, coin.Previous.Output.Assets[1].Name
	q := xap.NativeMRequest{Source: hidden, ToM: &recipient, Assets: []txcore.SemiEntry{{Name: second, Amount: big.NewInt(26)}}}
	if bad, err := r.c.SignNativeM(ctx, importB(), q); bad != nil || !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("asset shortfall: %v", err)
	}
	q.Assets = []txcore.SemiEntry{{Name: first, Amount: acctGas(30)}}
	paid := payNativeM(t, r, importB(), q, splitFee)
	change := paid
	change.Index = 1
	restored, err := r.c.RestoreNativeM(ctx, importB())
	planOK(t, err)
	if restored.Spent != 1 || restored.Received != 2 || len(restored.Coins) != 1 || restored.Coins[0].OutPoint != change {
		t.Fatal("missing M change")
	}
	rest := restored.Coins[0].Assets
	if len(rest) != 2 || rest[0].Name != first || rest[0].Amount.Cmp(acctGas(birchGas-hideFee-splitFee-30)) != 0 || rest[1].Name != second || rest[1].Amount.Cmp(big.NewInt(25)) != 0 {
		t.Fatal("incorrect residual basket")
	}
	out := payNativeM(t, r, importB(), xap.NativeMRequest{Source: change, ToT: alice}, openFee)
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		state, err := run.c.RestoreNativeM(ctx, importB())
		planOK(t, err)
		if state.Received != 2 || state.Spent != 2 || len(state.Coins) != 0 {
			t.Fatal("replayed spent basket")
		}
		received, err := run.c.RestoreNativeM(ctx, importC())
		planOK(t, err)
		if len(received.Coins) != 1 || received.Coins[0].OutPoint != paid || len(received.Coins[0].Assets) != 1 || received.Coins[0].Assets[0].Name != first || received.Coins[0].Assets[0].Amount.Cmp(acctGas(30)) != 0 {
			t.Fatal("recipient amount changed")
		}
		page, err := run.c.NativeTOutputs(ctx, alice, nil, 2)
		planOK(t, err)
		if len(page.Coins) != 1 || !page.Coins[0].Spendable || page.Coins[0].OutPoint != out {
			t.Fatal("missing returned basket")
		}
		a := page.Coins[0].Previous.Output.Assets
		if len(a) != 2 || a[0].Name.Ticker != "gas" || a[0].Amount.Value.Cmp(acctGas(left)) != 0 ||
			a[1].Name.Ticker != terms.Ticker || a[1].Amount.Precision != int(terms.Precision) || a[1].Amount.Value.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("M to T changed the other entry or charged twice")
		}
		g, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		b, err := run.c.NativeTSupply(ctx, terms.Ticker)
		planOK(t, err)
		if g.Heads != b.Heads || g.Inventory.Rewards.Count != 4 || g.Inventory.Rewards.Amount.Cmp(acctGas(rewards+birchMergeFee)) != 0 ||
			g.Inventory.Payments.Amount.Cmp(acctGas(left)) != 0 || g.Supply.Native.Cmp(acctGas(birchGas+birchMergeFee)) != 0 ||
			b.Inventory.Payments.Amount.Cmp(big.NewInt(25)) != 0 || b.Supply.Native.Cmp(big.NewInt(25)) != 0 ||
			g.Inventory.NetToPrivate == nil || g.Inventory.NetToPrivate.Cmp(acctGas(30)) != 0 || b.Inventory.NetToPrivate == nil || b.Inventory.NetToPrivate.Sign() != 0 {
			t.Fatal("round trip did not balance both assets")
		}
	}
	t.Logf("%d GAS = %d T + 30 M + %d miner, 25 birch preserved through M split, restart and peer replay", birchGas+birchMergeFee, left, rewards+birchMergeFee)
}
