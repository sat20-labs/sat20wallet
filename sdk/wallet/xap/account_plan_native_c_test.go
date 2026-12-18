//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap_test

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Use the ordinary signed path with real independent registrations.
// The same holder receives C and M at the same script in a single payment.
func TestAccountPlanNativeC(t *testing.T) {
	ctx := t.Context()
	toC := txcore.NativeTToMLayout()
	toC.CGroups = []int{0}
	split := txcore.NativeSemiSplitLayout()
	split.CGroups = []int{0, 1}
	mixed := txcore.NativeSemiSplitLayout()
	mixed.CGroups = []int{0}
	reveal := txcore.EthereumSemiLocalMoveLayout()
	reveal.Groups = nil
	reveal.Transparent = []int{1, 1}
	// Local C opens like M, while the physical input is still priced as C.
	pub := txcore.SemiInputLayout{Tier: txcore.TierTransparent, Entries: 1}
	priv := txcore.SemiInputLayout{Tier: txcore.TierAssetHidden, Entries: 1}
	fromT := txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{pub, pub}, Transparent: []int{1},
		Groups: [][]int{{1}, {1}, {1}}, CGroups: []int{0}}
	toT := txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{priv, priv, pub}, Transparent: []int{1, 1}}
	join := txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{pub, priv, priv, pub}, Transparent: []int{1}, Groups: [][]int{{1}}}
	set := basketParameters(t, toC, split, txcore.EthereumSemiLocalMoveLayout(), mixed, reveal, fromT, toT, join)
	r := planWithNative(t, nil, 1, newPlanPOS(t), "", set)
	terms := acctTerms("xapbirch", 25)
	planLocalMint(t, r, terms)
	alice, importA, readA := offlineAccountReader(t)
	bob, importB, readB := offlineAccountReader(t)
	const (
		splitT   = 10 + 10 + 10 + 2*25 + 5
		mergeM   = 2*50 + 10 + 2*5
		combined = 10 + 20 + 50 + 10 + 25 + 5
		extra    = splitT + mergeM + combined
	)
	const reserve = 15 + 55 + 90 + 30 + 20 // fee funding, C and M burns, first public destruction and its fee
	funds := planBirchCoins(t, r, importA(), terms, birchGas+extra+reserve)
	var asset, gas wire.OutPoint
	for _, coin := range funds.Coins {
		if !coin.Spendable || len(coin.Previous.Output.Assets) != 1 {
			t.Fatal("expected two single-asset registrations")
		}
		switch coin.Previous.Output.Assets[0].Name.Ticker {
		case terms.Ticker:
			asset = coin.OutPoint
		case "gas":
			gas = coin.OutPoint
		default:
			t.Fatal("unexpected registration")
		}
	}
	a, err := r.c.NativeMInvoice(ctx, importA())
	planOK(t, err)
	b, err := r.c.NativeMInvoice(ctx, importB())
	planOK(t, err)
	at := func(op wire.OutPoint, i uint32) *wire.OutPoint { return &wire.OutPoint{Hash: op.Hash, Index: i} }
	first := payNativeM(t, r, importA(), xap.NativeMRequest{Source: asset, Gas: &gas, ToC: &a}, 35)
	receipt, err := r.c.NativeTTransaction(ctx, first.Hash.String())
	planOK(t, err)
	if len(receipt.Outputs) != 2 || receipt.Outputs[0].Output.SAssets.NativeTicker() != terms.Ticker || bytes.Count(receipt.Original, []byte(terms.Ticker)) != 1 {
		t.Fatal("C must publish just its own name once")
	}
	var encoded bytes.Buffer
	planOK(t, xwire.WriteTxOutput(&encoded, receipt.Outputs[0].Output, acctMaxData))
	if len(receipt.Outputs[0].Output.SAssets.Recovery) != 128 || len(receipt.Outputs[0].Output.Assets) != 0 {
		t.Fatal("C must seal only seed and amount")
	}
	divided := payNativeM(t, r, importA(), xap.NativeMRequest{Source: first, Gas: at(first, 1), ToC: &b, Amount: big.NewInt(10)}, 55)
	check := func(s xap.NativeMState, recv, spent int, op wire.OutPoint, n int64) {
		t.Helper()
		if s.Received != recv || s.Spent != spent || len(s.Coins) != recv-spent {
			t.Fatal("incorrect C/M history or spent set")
		}
		if n > 0 && (len(s.Coins) != 1 || s.Coins[0].OutPoint != op || len(s.Coins[0].Assets) != 1 || s.Coins[0].Assets[0].Name.Ticker != terms.Ticker || s.Coins[0].Assets[0].Amount.Cmp(big.NewInt(n)) != 0) {
			t.Fatal("incorrect native receipt")
		}
	}
	change := *at(divided, 1)
	state, err := r.c.RestoreNativeC(ctx, importA())
	planOK(t, err)
	check(state, 2, 1, change, 15)
	hidden := payNativeM(t, r, importA(), xap.NativeMRequest{Source: change, Gas: at(divided, 2), ToM: &a}, 60)
	both := payNativeM(t, r, importA(), xap.NativeMRequest{Source: hidden, Gas: at(hidden, 1), ToC: &a, Amount: big.NewInt(4)}, 100)
	state, err = r.c.RestoreNativeC(ctx, importA())
	planOK(t, err)
	check(state, 3, 2, both, 4)
	mixedTx, err := r.c.NativeTTransaction(ctx, both.Hash.String())
	planOK(t, err)
	if len(mixedTx.Outputs) != 3 || mixedTx.Outputs[0].Output.SAssets.NativeTicker() != terms.Ticker || mixedTx.Outputs[1].Output.SAssets.NativeTicker() != "" || bytes.Count(mixedTx.Original, []byte(terms.Ticker)) != 1 {
		t.Fatal("mixed C/M public names are wrong")
	}
	sender := readA(false)
	d, err := r.c.DiscloseNativeM(ctx, sender, both, false)
	sender.Clear()
	planOK(t, err)
	if d.Amount.Cmp(big.NewInt(4)) != 0 || d.Ticker != terms.Ticker {
		t.Fatal("sender recovered wrong C output")
	}
	public := payNativeM(t, r, importA(), xap.NativeMRequest{Source: both, Gas: at(both, 2), ToT: alice}, 40)
	peer := r.peer(t)
	peer.native.follow(t, r.native)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		planOK(t, run.c.VerifyNativeMDisclosure(ctx, d))
		recv := readB(true)
		state, err := run.c.ViewNativeC(ctx, bob, recv)
		recv.Clear()
		planOK(t, err)
		check(state, 1, 0, divided, 10)
		state, err = run.c.RestoreNativeM(ctx, importB())
		planOK(t, err)
		check(state, 0, 0, wire.OutPoint{}, 0)
		state, err = run.c.RestoreNativeC(ctx, importA())
		planOK(t, err)
		check(state, 3, 3, wire.OutPoint{}, 0)
		state, err = run.c.RestoreNativeM(ctx, importA())
		planOK(t, err)
		check(state, 2, 1, *at(both, 1), 11)
		s, err := run.c.NativeTSupply(ctx, terms.Ticker)
		planOK(t, err)
		g, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if s.Heads != g.Heads || s.Inventory.NetToPrivate == nil || s.Inventory.NetToPrivate.Cmp(big.NewInt(21)) != 0 || s.Inventory.Payments.Amount.Cmp(big.NewInt(4)) != 0 || s.Supply.Native.Cmp(big.NewInt(25)) != 0 || g.Inventory.NetToPrivate == nil || g.Inventory.NetToPrivate.Sign() != 0 || g.Inventory.Payments.Amount.Cmp(acctGas(35+extra+reserve)) != 0 || g.Inventory.Rewards.Count != 5 || g.Inventory.Rewards.Amount.Cmp(acctGas(290)) != 0 {
			t.Fatal("native supply or miner rewards changed")
		}
	}
	// Spend 4 T as 1 C, 1 M and 2 M change at three distinct vouts.
	separate := payNativeM(t, r, importA(), xap.NativeMRequest{
		Source: public, Gas: at(public, 1), ToC: &a, Amount: big.NewInt(1),
		Additional: []xap.NativeMPayment{{Invoice: a, Amount: big.NewInt(1)}},
	}, splitT)
	for i, n := range []int64{1, 1, 2} {
		key := readA(true)
		item, err := r.c.DiscloseNativeM(ctx, key, *at(separate, uint32(i)), true)
		key.Clear()
		planOK(t, err)
		if item.Ticker != terms.Ticker || item.Amount.Cmp(big.NewInt(n)) != 0 {
			t.Fatal("allocation changed an explicit amount or its change")
		}
	}
	// Reverse the two M positions, then spend the resulting T along
	// with the C sibling and the original 11 M in one payment.
	opened := payNativeM(t, r, importA(), xap.NativeMRequest{
		Source: *at(separate, 2), MoreInputs: []wire.OutPoint{*at(separate, 1)}, Gas: at(separate, 3), ToT: alice,
	}, mergeM)
	joined := payNativeM(t, r, importA(), xap.NativeMRequest{
		Source: opened, MoreInputs: []wire.OutPoint{separate, *at(both, 1)}, Gas: at(opened, 1), ToM: &b,
	}, combined)
	peer.native.follow(t, r.native)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		state, err := run.c.RestoreNativeC(ctx, importA())
		planOK(t, err)
		check(state, 4, 4, wire.OutPoint{}, 0)
		state, err = run.c.RestoreNativeM(ctx, importA())
		planOK(t, err)
		check(state, 4, 4, wire.OutPoint{}, 0)
		state, err = run.c.RestoreNativeM(ctx, importB())
		planOK(t, err)
		check(state, 1, 0, joined, 15)
		state, err = run.c.RestoreNativeC(ctx, importB())
		planOK(t, err)
		check(state, 1, 0, divided, 10)
		s, err := run.c.NativeTSupply(ctx, terms.Ticker)
		planOK(t, err)
		g, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if s.Heads != g.Heads || s.Supply.Native.Cmp(big.NewInt(25)) != 0 || s.Inventory.NetToPrivate == nil ||
			s.Inventory.NetToPrivate.Cmp(big.NewInt(25)) != 0 || s.Inventory.Payments.Amount.Sign() != 0 ||
			g.Inventory.NetToPrivate == nil || g.Inventory.NetToPrivate.Sign() != 0 || g.Inventory.Payments.Amount.Cmp(acctGas(35+reserve)) != 0 ||
			g.Inventory.Rewards.Count != 8 || g.Inventory.Rewards.Amount.Cmp(acctGas(290+extra)) != 0 {
			t.Fatal("mixed input payment did not reconcile with receipts and miner rewards")
		}
	}
	t.Logf("C output %d B, signed T to C %d B. Eight payments conserved 25 birch as 10 C and 15 M. Fees %d GAS.", encoded.Len(), len(receipt.Original), 290+extra)
	// Settle the final T GAS with Bob, then use the same confirmed
	// outputs to burn part of the C holding and the entire M holding.
	page, err := r.c.NativeTOutputs(ctx, alice, nil, 2)
	planOK(t, err)
	if len(page.Coins) != 1 || page.Coins[0].OutPoint != *at(joined, 1) {
		t.Fatal("missing fee balance after join")
	}
	send := signPlanGas(t, importA(), page, page.Coins, bob, 15, 35+reserve-15)
	settleNativePayment(t, r, page, send, 15, false)
	funding := wire.OutPoint{Hash: send.TxID()}
	destroy := func(q int64) []txcore.SemiEntry {
		return []txcore.SemiEntry{{Name: wire.AssetName{Protocol: "xap", Type: "f", Ticker: terms.Ticker}, Amount: big.NewInt(q)}}
	}
	if tx, e := r.c.SignNativeM(ctx, importB(), xap.NativeMRequest{Source: divided, Gas: &funding, Destroy: destroy(11)}); tx != nil || e == nil {
		t.Fatal("C destruction exceeded the confirmed holding")
	}
	cBurn := payNativeM(t, r, importB(), xap.NativeMRequest{Source: divided, Gas: &funding, Destroy: destroy(4)}, 55)
	mBurn := payNativeM(t, r, importB(), xap.NativeMRequest{Source: joined, Gas: at(cBurn, 2), Destroy: destroy(15)}, 90)

	// The public gas burn pays a real fee in addition to destruction.
	// The second original consumes the exact 35 GAS return.
	burnGas := func(point wire.OutPoint, amount, fee int64) wire.OutPoint {
		t.Helper()
		p, e := r.c.NativeTOutputs(ctx, bob, nil, 2)
		planOK(t, e)
		if len(p.Coins) != 1 || p.Coins[0].OutPoint != point || !p.Coins[0].Spendable {
			t.Fatal("wrong public change before destruction")
		}
		req := xap.NativeTBurnRequest{Heads: p.Heads, Inputs: []wire.OutPoint{point}, GasFee: acctGas(fee),
			Destroy: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(amount)}}}
		if tx, e := r.c.SignNativeTBurn(ctx, importA(), req); tx != nil || e == nil {
			t.Fatal("other wallet authorized T destruction")
		}
		signed, e := r.c.SignNativeTBurn(ctx, importB(), req)
		planOK(t, e)
		settleNativePayment(t, r, p, signed, fee, false)
		return wire.OutPoint{Hash: signed.TxID()}
	}
	tFirst := burnGas(*at(mBurn, 1), 30, 20)
	tLast := burnGas(*at(tFirst, 1), 20, 15)
	peer.native.follow(t, r.native)
	peer.replay(t)
	r.dir = t.TempDir()
	r.reopenNative(t)
	for _, run := range []*planChainRun{r, peer} {
		recv := readB(true)
		state, e := run.c.ViewNativeC(ctx, bob, recv)
		planOK(t, e)
		check(state, 2, 1, *at(cBurn, 1), 6)
		if state.Burned[terms.Ticker] == nil || state.Burned[terms.Ticker].Cmp(big.NewInt(4)) != 0 {
			t.Fatal("C destruction treated as a receipt")
		}
		state, e = run.c.RestoreNativeM(ctx, importB())
		planOK(t, e)
		check(state, 1, 1, wire.OutPoint{}, 0)
		if state.Burned[terms.Ticker] == nil || state.Burned[terms.Ticker].Cmp(big.NewInt(15)) != 0 {
			t.Fatal("lost M destruction on replay")
		}
		for i, op := range []wire.OutPoint{cBurn, mBurn, tFirst, tLast} {
			tx, e := run.c.NativeTTransaction(ctx, op.Hash.String())
			planOK(t, e)
			if len(tx.Outputs) != []int{3, 2, 2, 1}[i] || !tx.Spent[0] || tx.Spendable(0) || tx.PrivateBurn != (i < 2) {
				t.Fatal("destruction created spendable income")
			}
			if i < 2 {
				if len(tx.Burned) != 0 {
					t.Fatal("private burn disclosed a public amount")
				}
				if d, e := run.c.DiscloseNativeM(ctx, recv, op, true); e == nil || d != nil {
					t.Fatal("destruction was disclosed as a native payment")
				}
			} else if len(tx.Burned) != 1 || tx.Burned[0].Name.Ticker != "gas" || tx.Burned[0].Amount.Value.Cmp(acctGas([]int64{30, 20}[i-2])) != 0 {
				t.Fatal("GAS destruction included a miner fee")
			}
		}
		recv.Clear()
		stock, e := run.c.NativeTSupply(ctx, terms.Ticker)
		planOK(t, e)
		fees, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		if stock.Heads != fees.Heads || stock.Supply.Asset.Issued.Cmp(big.NewInt(25)) != 0 || stock.Supply.NativeBurned.Sign() != 0 ||
			stock.Inventory.NetToPrivate.Cmp(big.NewInt(25)) != 0 || fees.Supply.NativeBurned.Cmp(acctGas(50)) != 0 ||
			fees.Inventory.Payments.Amount.Sign() != 0 || fees.Inventory.Rewards.Count != 13 || fees.Inventory.Rewards.Amount.Cmp(acctGas(290+extra+15+55+90+20+15)) != 0 {
			t.Fatal("native burns changed issuance, private flow or miner revenue")
		}
	}
}
