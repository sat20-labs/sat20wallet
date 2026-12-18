//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && (darwin || linux)

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"testing"
	"time"

	btc "github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Use the existing development relations. Keep every setup in memory
// for this instance and share it with the independent follower.
func planFullKeys(t *testing.T) txscript.PlanFull {
	t.Helper()
	f := txscript.PlanFull{Conversions: make([]txcore.NativeFKeys, 3)}
	for i := range f.Conversions {
		keys, err := txcore.PrepareNativeFKeys(i+1, liveBudget)
		planOK(t, err)
		f.Conversions[i] = keys
	}
	add := func(inputs, full []int, prefix ...txcore.BasketRow) {
		rows := append([]txcore.BasketRow(nil), prefix...)
		for _, n := range full {
			rows = append(rows, txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: n})
		}
		planOK(t, f.Baskets.AddMerge(liveBudget, inputs, rows))
	}
	// Enroll only layouts used by this local instance. This includes
	// joining two baskets into three assets, then paying or splitting it.
	for _, layout := range []struct{ in, out []int }{
		{[]int{1, 1}, []int{1}}, {[]int{1, 1}, []int{2}},
		{[]int{1, 2}, []int{2}}, {[]int{2, 1}, []int{2}}, {[]int{2, 2}, []int{2}},
		{[]int{1, 1}, []int{1, 1}}, {[]int{1, 1}, []int{1, 1, 1}},
		{[]int{1, 1, 1}, []int{1}}, {[]int{1, 2}, []int{3}}, {[]int{2, 1}, []int{3}},
		{[]int{3}, []int{1, 1, 1}},
	} {
		add(layout.in, layout.out)
	}
	for n := 1; n <= len(f.Conversions); n++ {
		for _, tier := range []txcore.DisclosureTier{txcore.TierTransparent, txcore.TierAssetHidden} {
			for back := n - 1; back <= n; back++ {
				planOK(t, f.Baskets.AddExit(liveBudget, n, back, tier))
			}
		}
		add([]int{n}, []int{1, 1, n})
	}
	// T principal precedes F receipts. Public output widths exclude any GAS refund.
	for _, layout := range []struct{ in, out, public []int }{
		{[]int{1}, nil, []int{1}},
		{[]int{2}, nil, []int{2}},
		{[]int{3}, nil, []int{3}},
		{[]int{3}, nil, []int{1, 2}},
		{[]int{1, 1}, nil, []int{1}},
		{[]int{1, 1}, nil, []int{1, 1}},
		{[]int{1, 2}, nil, []int{3}},
		{[]int{1}, []int{1}, []int{1}},
		{[]int{2}, []int{1}, []int{1}},
		{[]int{3}, []int{2}, []int{1}},
		{[]int{3}, []int{3}, []int{1}},
		{[]int{3}, []int{1}, []int{2}},
		{[]int{3}, []int{1}, []int{1, 1}},
		{[]int{1, 1}, []int{1}, []int{1}},
		{[]int{1, 1}, []int{1, 1}, []int{1}},
		{[]int{1, 2}, []int{1}, []int{1, 1}},
	} {
		var prefix []txcore.BasketRow
		for _, n := range layout.public {
			prefix = append(prefix, txcore.BasketRow{Tier: txcore.TierTransparent, Entries: n})
		}
		add(layout.in, layout.out, prefix...)
	}
	// Each local C or M payee has a separate recovery group. T outputs
	// have no group, even when they precede both C and M.
	c1 := txcore.BasketRow{Tier: txcore.TierAmountHidden, Entries: 1}
	m1 := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 1}
	t1 := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}
	for _, row := range []txcore.BasketRow{c1, m1} {
		add([]int{1}, nil, row)
		add([]int{1}, []int{1}, row)
		add([]int{2}, nil, row)
		add([]int{2}, []int{1}, row)
		add([]int{3}, []int{2}, row)
		add([]int{3}, []int{3}, row)
		add([]int{1, 1}, nil, row)
		add([]int{1, 1}, []int{1}, row)
		add([]int{1, 1}, []int{1, 1}, row)
	}
	for _, n := range []int{2, 3} {
		add([]int{n}, nil, txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: n})
	}
	add([]int{1, 1}, nil, c1, m1)
	add([]int{1, 1}, []int{1}, c1, m1)
	add([]int{1, 2}, nil, t1, c1, m1)
	add([]int{1, 2}, []int{1}, t1, c1, m1)
	// T/C/M inputs authorize local creations with ordinary signatures.
	// A local C source uses the M opening. Registered C uses the credit.
	f1 := txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 1}
	f2 := txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 2}
	create := func(in []txcore.BasketRow, out ...txcore.BasketRow) {
		planOK(t, f.Baskets.AddCreation(liveBudget, in, out))
	}
	for _, row := range []txcore.BasketRow{t1, m1, c1} {
		create([]txcore.BasketRow{row}, f1)
		create([]txcore.BasketRow{row}, f1, f1)
		create([]txcore.BasketRow{row, t1}, f1)
		create([]txcore.BasketRow{row, t1}, f2)
		create([]txcore.BasketRow{row, t1}, t1, f1)
		create([]txcore.BasketRow{row, t1}, t1, f1, f1)
	}
	create([]txcore.BasketRow{t1, m1}, f2)
	create([]txcore.BasketRow{m1, m1}, f1)
	create([]txcore.BasketRow{m1, m1}, m1, f1)
	create([]txcore.BasketRow{c1, m1}, c1, f1)
	create([]txcore.BasketRow{t1, m1, t1}, t1, f2)
	create([]txcore.BasketRow{c1, m1, t1}, t1, f2)
	create([]txcore.BasketRow{m1, m1, t1}, m1, m1, t1, f1)
	create([]txcore.BasketRow{m1, m1, t1}, t1, c1, m1, t1, f1)
	// The F tag covers the complete allocation. Each ordinary input
	// still has its own signature, even when it shares the same owner.
	for _, row := range []txcore.BasketRow{t1, c1, m1} {
		in := []txcore.BasketRow{f1, row}
		for _, out := range [][]txcore.BasketRow{{f1}, {f2}, {t1}, {c1, f1}, {m1, f1}, {f1, f1}} {
			planOK(t, f.Baskets.AddJoint(liveBudget, in, out))
		}
	}
	planOK(t, f.Baskets.AddJoint(liveBudget, []txcore.BasketRow{f1, m1, t1}, []txcore.BasketRow{t1, c1, m1, f1}))
	planOK(t, f.Baskets.AddJoint(liveBudget, []txcore.BasketRow{f1, t1, c1, m1}, []txcore.BasketRow{t1, c1, m1, f1}))
	add([]int{3}, nil, txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 2})
	add([]int{3}, nil, txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 2})
	add([]int{3}, []int{1}, txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 2})
	// The single-input move proof has the same local widths. D3
	// always pays one foreign denomination and charges no native fee.
	moveLayout := func(in, out, change int, exit bool) {
		s := txcore.Shape{Operation: envelope.Transfer, Inputs: []int{in}, Outputs: []int{out}}
		if change > 0 {
			s.Outputs = append(s.Outputs, change)
		}
		prepare, load := txcore.PrepareFullNativeMoveDevelopment, txcore.LoadFullNativeMoveProof
		if exit {
			prepare, load = txcore.PrepareFullNativeExitDevelopment, txcore.LoadFullNativeExitProof
		}
		name, bundle, pin, err := prepare(s, liveBudget)
		planOK(t, err)
		if name != txcore.NativeFLayout(in, out, change, exit) {
			t.Fatal("wrong native F layout")
		}
		move, err := load(s, liveBudget, bundle, pin)
		planOK(t, err)
		fp, err := move.Fingerprint()
		planOK(t, err)
		key, err := txcore.BindDevNativeFToFParameters(move, fp)
		planOK(t, err)
		f.Moves = append(f.Moves, key)
	}
	local := func(n, pay, back int) {
		out := []int{pay}
		if back > 0 {
			out = append(out, back)
		}
		add([]int{n}, out)
		moveLayout(n, pay, back, false)
	}
	for n := 1; n <= len(f.Conversions); n++ {
		// Only GAS can disappear when the F input pays the network fee.
		local(n, n, 0)
		if n > 1 {
			local(n, n-1, 0)
		}
		for pay := 1; pay <= n; pay++ {
			for back := max(1, n-1-pay); back <= n; back++ {
				local(n, pay, back)
			}
		}
		moveLayout(n, 1, n-1, true)
		moveLayout(n, 1, n, true)
	}
	return f
}

func payNativeF(t *testing.T, r *planChainRun, w *xap.HostWallet, q xap.NativeFRequest, fee int64, codes ...xap.PersonalRecipient) wire.OutPoint {
	t.Helper()
	ctx := t.Context()
	page, err := r.c.NativeTOutputs(ctx, w.Address(), nil, 2)
	planOK(t, err)
	before := r.native.submits.Load()
	signed, err := r.c.SignNativeF(ctx, w, q)
	planOK(t, err)
	raw := signed.FullBytes()
	for _, code := range codes {
		if bytes.Contains(raw, code.Owner[:]) {
			t.Fatal("exposed F owner")
		}
	}
	ack, err := r.c.BroadcastNativeF(ctx, signed)
	planOK(t, err)
	confirmPlanPayment(t, r, page, signed, fee, before, ack)
	if _, e := r.c.BroadcastNativeF(ctx, signed); !errors.Is(e, indexapi.ErrChanged) || r.native.submits.Load() != before+1 {
		t.Fatalf("spent F original resubmitted %v", e)
	}
	t.Logf("S=%d native F payment signed=%d B fee=%d GAS", r.native.tip().Height, len(raw), fee)
	return wire.OutPoint{Hash: signed.TxID()}
}

func TestAccountPlanNativeF(t *testing.T) {
	ctx := t.Context()
	f1 := txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 1}
	t1 := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}
	outward, err := txcore.NewAccountFDevelopment(txcore.BasketLayout{Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{t1}}, liveBudget)
	planOK(t, err)
	inward, err := txcore.NewAccountFDevelopment(txcore.BasketLayout{Inputs: []txcore.BasketRow{t1}, Outputs: []txcore.BasketRow{f1}}, liveBudget)
	planOK(t, err)
	routed, err := txcore.NewAccountFDevelopment(txcore.BasketLayout{Inputs: []txcore.BasketRow{t1}, Outputs: []txcore.BasketRow{t1, f1}}, liveBudget)
	planOK(t, err)
	c1 := txcore.BasketRow{Tier: txcore.TierAmountHidden, Entries: 1}
	creditVerifier, err := txcore.NewAccountFDevelopment(txcore.BasketLayout{Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{t1, c1, f1}}, liveBudget)
	planOK(t, err)
	// All three chains must pin the same basket verifier manifest.
	private := []txcore.SemiInputLayout{{Tier: txcore.TierAssetHidden, Entries: 1}}
	native := basketVerifiers(t, txcore.NativeMToTBasketLayout(),
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{{Tier: txcore.TierTransparent, Entries: 1}}, Groups: [][]int{{1}}, CGroups: []int{0}},
		txcore.SemiLayout{Inputs: private, Groups: [][]int{{1}}},
		txcore.SemiLayout{Inputs: private, Transparent: []int{1}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{private[0], private[0]}, Transparent: []int{1}})
	external, err := txcore.NewSemiVerifiers(append(native, outward, inward, routed, creditVerifier)...)
	planOK(t, err)
	params, pin, err := txcore.PrepareCDevelopment(liveBudget)
	planOK(t, err)
	cProver, err := txcore.LoadCDevelopment(liveBudget, params, pin)
	planOK(t, err)
	r := planBasketsWithin(t, 3*time.Minute, nil, 1, newPlanPOS(t), "", external, external, &cProver.CVerifier, planFullKeys(t))
	terms := acctTerms("xapbirch", 25)
	planLocalMint(t, r, terms)
	alice, a, _ := offlineAccountReader(t)
	bob, b, reader := offlineAccountReader(t)
	funds := planBirchDeposit(t, r, a(), terms, 3465)
	// Split the registered T basket once to reserve a real T GAS
	// input for the later F payment. The ordinary native fee is 20.
	original := funds.Coins[0]
	inputs := []*wire.TxIn{wire.NewTxIn(&original.OutPoint, nil, nil)}
	prev := map[wire.OutPoint]txscript.NativeXAPPrevout{original.OutPoint: original.Previous}
	lock := original.Previous.Output.PkScript
	principal := original.Previous.Output.Assets.Clone()
	gas := principal.Clone()[:1]
	principal[0].Amount.Value = acctGas(2255)
	gas[0].Amount.Value = acctGas(1190)
	fixed := original.Previous.Assets[gas[0].Name]
	out := []*wire.TxOut{wire.NewTxOut(0, principal, lock), wire.NewTxOut(0, gas, lock)}
	base, err := xap.PrepareNativeTransfer(funds.Context, funds.Heads.Native.Height+1, inputs, out, prev, &fixed, acctGas(20), new(big.Int), 0, acctMaxData)
	planOK(t, err)
	split, err := a().SignNativeXAPTransparent(base, funds.Context, prev, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	settleNativePayment(t, r, funds, split, 20, false)
	reserve := wire.OutPoint{Hash: split.TxID(), Index: 1}
	codeA, err := r.c.NativeFRecipient(ctx, a())
	planOK(t, err)
	codeB, err := r.c.NativeFRecipient(ctx, b())
	planOK(t, err)
	m, err := r.c.NativeMInvoice(ctx, b())
	planOK(t, err)
	pay := func(w *xap.HostWallet, q xap.NativeFRequest, fee int64) wire.OutPoint {
		t.Helper()
		return payNativeF(t, r, w, q, fee, codeA, codeB)
	}
	check := func(s xap.BasketWallet, op wire.OutPoint, gas, birch int64) {
		t.Helper()
		if len(s.Outputs) != 1 || s.Outputs[0].Point.Hash.String() != op.Hash.String() || s.Outputs[0].Point.Index != op.Index || len(s.Spendable) != 2 || s.Spendable["gas"] == nil || s.Spendable["gas"].Cmp(acctGas(gas)) != 0 || s.Spendable[terms.Ticker] == nil || s.Spendable[terms.Ticker].Cmp(big.NewInt(birch)) != 0 {
			t.Fatal("wrong F basket or origin")
		}
	}
	first := pay(a(), xap.NativeFRequest{Source: wire.OutPoint{Hash: split.TxID()}, ToF: &codeB}, 60)
	view := reader(true)
	got, err := r.c.ViewNativeF(ctx, view, codeB.Owner, 1)
	view.Clear()
	planOK(t, err)
	check(got, first, 2195, 25)
	unrelated, err := r.c.RestoreNativeF(ctx, a(), 1)
	planOK(t, err)
	if len(unrelated.Outputs) != 0 {
		t.Fatal("wrong recipient credited")
	}
	if bad, e := r.c.SignNativeF(ctx, a(), xap.NativeFRequest{Source: first, ToT: alice}); bad != nil || !errors.Is(e, txcore.ErrNotRecipient) {
		t.Fatalf("non-owner F authorization %v", e)
	}
	r.dir = t.TempDir()
	r.reopenNative(t)
	got, err = r.c.RestoreNativeF(ctx, b(), 1)
	planOK(t, err)
	check(got, first, 2195, 25)
	items := funds.Coins[0].Previous.Output.Assets
	allocation := []txcore.SemiEntry{{Name: items[0].Name, Amount: acctGas(200)}, {Name: items[1].Name, Amount: big.NewInt(10)}}
	// Two independent receivers. Both declared baskets must exhaust
	// the source after the fee. Do not silently pay the signer instead.
	_, thirdWallet, thirdReader := offlineAccountReader(t)
	thirdCode, err := r.c.NativeFRecipient(ctx, thirdWallet())
	planOK(t, err)
	share := []txcore.SemiEntry{{Name: items[0].Name, Amount: acctGas(1795)}, {Name: items[1].Name, Amount: big.NewInt(14)}}
	splitF := xap.NativeFRequest{Source: first, ToF: &codeA, Assets: allocation,
		Additional: []xap.NativeFPayment{{ToF: thirdCode, Assets: share}}}
	if bad, e := r.c.SignNativeF(ctx, b(), splitF); bad != nil || !errors.Is(e, indexapi.ErrRequest) {
		t.Fatalf("unassigned asset in two-recipient payment: %v", e)
	}
	share[1].Amount = big.NewInt(15)
	sent := payNativeF(t, r, b(), splitF, 200, codeA, codeB, thirdCode)
	back := wire.OutPoint{Hash: sent.Hash, Index: 1}
	got, err = r.c.RestoreNativeF(ctx, a(), 1)
	planOK(t, err)
	check(got, sent, 200, 10)
	view = thirdReader(true)
	got, err = r.c.ViewNativeF(ctx, view, thirdCode.Owner, 1)
	view.Clear()
	planOK(t, err)
	check(got, back, 1795, 15)
	if got.Pages != 2 {
		t.Fatal("F recovery did not scan both global pages")
	}
	// Spend vout 1 first. The other holder must retain vout 0.
	remainder := []txcore.SemiEntry{{Name: items[0].Name, Amount: acctGas(1645)}, {Name: items[1].Name, Amount: big.NewInt(15)}}
	second := payNativeF(t, r, thirdWallet(), xap.NativeFRequest{Source: back, ToF: &codeA, Assets: remainder}, 150, codeA, thirdCode)
	public := pay(a(), xap.NativeFRequest{Source: sent, ToT: bob}, 105)
	got, err = r.c.RestoreNativeF(ctx, a(), 1)
	planOK(t, err)
	check(got, second, 1645, 15)
	funded := pay(a(), xap.NativeFRequest{Source: second, Gas: &reserve, ToF: &codeB, Assets: remainder}, 165)
	got, err = r.c.RestoreNativeF(ctx, b(), 1)
	planOK(t, err)
	check(got, funded, 1645, 15)
	third := pay(b(), xap.NativeFRequest{Source: funded, ToM: &m}, 125)
	basket, err := r.c.RestoreNativeBaskets(ctx, b(), 1)
	planOK(t, err)
	check(basket, third, 1520, 15)
	// The M input has two assets, but each departure has one target
	// entry. First review a full debit of one asset without submitting.
	selectM := xap.NativeFRequest{Source: third, ToF: &codeA, Target: r.x.Chain}
	if bad, e := r.c.SignNativeF(ctx, b(), selectM); bad != nil || !errors.Is(e, indexapi.ErrUnsupported) {
		t.Fatalf("ambiguous M basket departure signed: %v", e)
	}
	selectM.Assets = []txcore.SemiEntry{{Name: items[0].Name, Amount: acctGas(1520)}}
	draftM, e := r.c.SignNativeF(ctx, b(), selectM)
	planOK(t, e)
	mTx, _, e := wire.ParseNativeXAPSpendFull(draftM.FullBytes(), funds.Context, wire.TxVersion, acctMaxData)
	planOK(t, e)
	if len(mTx.TxOut) != 2 || !mTx.TxOut[1].SAssets.IsSemiReturn() || len(mTx.TxOut[1].SAssets.Recovery) != 32 {
		t.Fatal("exhausting GAS must leave exactly one M entry")
	}
	planOK(t, r.c.ReleaseBasket(ctx, account.PlanNativeChain, draftM.TxID().String()))
	// The same wallet pays a C account from both M and F. Neither
	// departure can publish the other entry or change its quantity.
	toBTC, err := a().BTCMInvoice(r.x)
	planOK(t, err)
	toAccount := func(src wire.OutPoint, full bool) (wire.OutPoint, uint64) {
		t.Helper()
		before, e := r.c.NativeTOutputs(ctx, bob, nil, 1)
		planOK(t, e)
		if _, e = r.c.SignNativeToBTCC(ctx, b(), cProver, src, toBTC); !errors.Is(e, indexapi.ErrUnsupported) {
			t.Fatalf("ambiguous C departure: %v", e)
		}
		signed, e := r.c.SignNativeToBTCC(ctx, b(), cProver, src, toBTC, txcore.SemiEntry{Name: items[1].Name, Amount: big.NewInt(1)})
		planOK(t, e)
		stacks := signed.InputWitnesses()
		if len(stacks) != 1 || len(stacks[0]) != 1 || len(stacks[0][0]) != map[bool]int{false: 64, true: 32}[full] || len(signed.ProofBytes()) != 128 {
			t.Fatal("wrong C departure authorization or proof count")
		}
		count := r.native.submits.Load()
		ack, e := r.c.BroadcastNativeM(ctx, signed)
		planOK(t, e)
		id := confirmPlanPayment(t, r, before, signed, 0, count, ack)
		planOK(t, r.c.ReleaseBasket(ctx, account.PlanNativeChain, id))
		st, e := r.c.NativeTTransaction(ctx, id)
		planOK(t, e)
		if len(st.Outputs) != 2 || st.BTCAt == 0 || st.ETHAt != 0 || !st.Spent[0] || !st.Spendable(1) ||
			st.Outputs[0].Output.SAssets.NativeTicker() != terms.Ticker || len(st.Outputs[1].Output.SAssets.Recovery) != 64 ||
			st.Outputs[1].Output.IsFCExitReturn() != full || st.Outputs[1].Output.SAssets.IsSemiReturn() == full ||
			st.SatFee != 0 || st.GasFee.Sign() != 0 {
			t.Fatal("wrong C destination, fee or return")
		}
		return wire.OutPoint{Hash: signed.TxID(), Index: 1}, st.BTCAt
	}
	afterM, mDue := toAccount(third, false)
	basket, err = r.c.RestoreNativeBaskets(ctx, b(), 1)
	planOK(t, err)
	check(basket, afterM, 1520, 14)
	selectM.Source = afterM
	// Pay two units of the same asset. Re-import with only
	// the viewing key and spend the two-entry M return as local F.
	selectM.Assets = []txcore.SemiEntry{{Name: items[1].Name, Amount: big.NewInt(2)}}
	paidM := pay(b(), selectM, 0)
	mSource := wire.OutPoint{Hash: paidM.Hash, Index: 1}
	mStatus, e := r.c.NativeTTransaction(ctx, paidM.Hash.String())
	planOK(t, e)
	if len(mStatus.Outputs) != 2 || mStatus.BTCAt == 0 || mStatus.ETHAt != 0 || !mStatus.Spent[0] || !mStatus.Spendable(1) ||
		mStatus.Outputs[0].Full == nil || !mStatus.Outputs[1].Output.SAssets.IsSemiReturn() ||
		len(mStatus.Outputs[1].Output.SAssets.Recovery) != 64 || mStatus.GasFee.Sign() != 0 || mStatus.SatFee != 0 {
		t.Fatal("M payment failed to preserve a two-entry return")
	}
	view = reader(true)
	basket, err = r.c.ViewNativeBaskets(ctx, bob, view, 1)
	view.Clear()
	planOK(t, err)
	check(basket, mSource, 1520, 12)
	fourth := pay(b(), xap.NativeFRequest{Source: mSource, ToF: &codeB}, 100)
	got, err = r.c.RestoreNativeF(ctx, b(), 1)
	planOK(t, err)
	check(got, fourth, 1420, 12)
	if bad, e := r.c.SignNativeF(ctx, b(), xap.NativeFRequest{Source: fourth, ToF: &codeA, Target: r.x.Chain}); bad != nil || !errors.Is(e, indexapi.ErrUnsupported) {
		t.Fatalf("two-asset D3 must be rejected before signing %v", e)
	}
	afterF, fDue := toAccount(fourth, true)
	got, err = r.c.RestoreNativeF(ctx, b(), 1)
	planOK(t, err)
	check(got, afterF, 1420, 11)
	if mDue != mStatus.BTCAt || fDue != mDue {
		t.Fatal("inconsistent BTC boundary for native C and F receipts")
	}
	// The F exit selects one more token. The remaining
	// ten and all GAS must belong to Bob at the actual vout 1.
	exit := pay(b(), xap.NativeFRequest{Source: afterF, ToF: &codeA, Target: r.x.Chain, Assets: []txcore.SemiEntry{{Name: items[1].Name, Amount: big.NewInt(1)}}}, 0)
	status, err := r.c.NativeTTransaction(ctx, exit.Hash.String())
	planOK(t, err)
	if status.BTCAt != mStatus.BTCAt || status.ETHAt != 0 || status.Spendable(0) || !status.Spendable(1) || len(status.Outputs) != 2 {
		t.Fatal("wrong F destination or local D3 spend")
	}
	got, err = r.c.RestoreNativeF(ctx, b(), 1)
	planOK(t, err)
	check(got, wire.OutPoint{Hash: exit.Hash, Index: 1}, 1420, 10)
	// The first F receipt has exactly enough GAS for a local sweep.
	// Only birch survives. Use the resulting one-entry F receipt again.
	reserved := payNativeF(t, r, b(), xap.NativeFRequest{Source: wire.OutPoint{Hash: exit.Hash, Index: 1}, ToF: &thirdCode,
		Assets: []txcore.SemiEntry{{Name: items[0].Name, Amount: acctGas(150)}, {Name: items[1].Name, Amount: big.NewInt(10)}}}, 200, codeB, thirdCode)
	plain := payNativeF(t, r, thirdWallet(), xap.NativeFRequest{Source: reserved, ToF: &codeA}, 150, thirdCode, codeA)
	clean, e := r.c.RestoreNativeF(ctx, a(), 1)
	planOK(t, e)
	if len(clean.Outputs) != 1 || clean.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(plain.Hash)}) ||
		len(clean.Outputs[0].Assets) != 1 || clean.Outputs[0].Assets[0].Name != items[1].Name ||
		clean.Outputs[0].Assets[0].Amount.Cmp(big.NewInt(10)) != 0 {
		t.Fatal("fee-only GAS did not leave an independent single-asset F receipt")
	}
	separate := wire.OutPoint{Hash: funded.Hash, Index: 1}
	toA, err := r.c.NativeMInvoice(ctx, a())
	planOK(t, err)
	mixed := pay(a(), xap.NativeFRequest{Source: plain, Gas: &separate, ToM: &toA}, 140)
	refund := wire.OutPoint{Hash: mixed.Hash, Index: 1}
	last := pay(b(), xap.NativeFRequest{Source: wire.OutPoint{Hash: reserved.Hash, Index: 1}, ToT: alice}, 105)
	pendingC, err := r.c.RestoreBTCC(ctx, a(), cProver.CVerifier, terms.Ticker, 1)
	planOK(t, err)
	if pendingC.Spendable.Sign() != 0 {
		t.Fatal("early BTC C arrival")
	}
	waiting, err := r.c.RestoreAccountF(ctx, a(), r.x.Chain, 1)
	planOK(t, err)
	if len(waiting.Outputs) != 0 || waiting.Heads.Bitcoin.Height+6 != status.BTCAt {
		t.Fatal("F arrival before the committed boundary")
	}
	acctBlocks(t, r.f, 6)
	acctReady(t, r.f, r.c, int64(status.BTCAt))
	r.replay(t)
	peer := r.peer(t)
	peer.native.follow(t, r.native)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		sentAway, err := run.c.RestoreNativeF(ctx, a(), 1)
		planOK(t, err)
		arrival, err := run.c.RestoreAccountF(ctx, a(), r.x.Chain, 1)
		planOK(t, err)
		balanceC, err := run.c.RestoreBTCC(ctx, a(), cProver.CVerifier, terms.Ticker, 1)
		planOK(t, err)
		if balanceC.Spendable.Cmp(big.NewInt(2)) != 0 {
			t.Fatal("two native credits failed to reach BTC C")
		}
		for _, change := range []wire.OutPoint{afterM, afterF} {
			record, e := run.c.NativeTTransaction(ctx, change.Hash.String())
			planOK(t, e)
			if len(record.Outputs) != 2 || !record.Spent[1] || record.Spendable(1) {
				t.Fatal("replay resurrected native C departure change")
			}
		}
		wantF := map[envelope.OutPoint]int64{
			{Hash: envelope.TxID(paidM.Hash)}: 2,
			{Hash: envelope.TxID(exit.Hash)}:  1,
		}
		for _, coin := range arrival.Outputs {
			want, ok := wantF[coin.Point]
			if !ok || coin.MatureAt != status.BTCAt+1 || len(coin.Assets) != 1 || coin.Assets[0].Name != items[1].Name || coin.Assets[0].Amount.Cmp(big.NewInt(want)) != 0 {
				t.Fatal("wrong foreign F asset, quantity, origin or maturity")
			}
			delete(wantF, coin.Point)
		}
		if len(sentAway.Outputs) != 0 || len(wantF) != 0 ||
			len(arrival.Spendable) != 0 || len(arrival.Immature) != 1 || arrival.Immature[terms.Ticker] == nil || arrival.Immature[terms.Ticker].Cmp(big.NewInt(3)) != 0 {
			t.Fatal("M and F departures did not deliver two distinct BTC receipts")
		}
		left, err := run.c.RestoreNativeF(ctx, b(), 1)
		planOK(t, err)
		final, err := run.c.NativeTOutputs(ctx, alice, nil, 2)
		planOK(t, err)
		if len(left.Outputs) != 0 || final.Total != 2 || len(final.Coins) != 2 {
			t.Fatal("wrong final spendable set")
		}
		var rows wire.TxAssets
		for _, coin := range final.Coins {
			if coin.OutPoint == last {
				rows = coin.Previous.Output.Assets
				continue
			}
			change := coin.Previous.Output.Assets
			if coin.OutPoint != refund || len(change) != 1 || change[0].Name != gas[0].Name || change[0].Amount.Value.Cmp(acctGas(885)) != 0 {
				t.Fatal("wrong independent T GAS change")
			}
		}
		if len(rows) != 1 || rows[0].Name.Ticker != "gas" || rows[0].Amount.Value.Cmp(acctGas(965)) != 0 {
			t.Fatal("F conversion lost change")
		}
		restored, err := run.c.RestoreNativeBaskets(ctx, a(), 1)
		planOK(t, err)
		if len(restored.Outputs) != 1 || restored.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(mixed.Hash)}) || len(restored.Spendable) != 1 || restored.Spendable[terms.Ticker] == nil || restored.Spendable[terms.Ticker].Cmp(big.NewInt(10)) != 0 {
			t.Fatal("independent GAS input changed the ordinary asset in M")
		}
		received, err := run.c.NativeTOutputs(ctx, bob, nil, 1)
		planOK(t, err)
		if received.Total != 1 || len(received.Coins) != 1 || received.Coins[0].OutPoint != public {
			t.Fatal("F payment lost while spending change")
		}
		pair := received.Coins[0].Previous.Output.Assets
		if len(pair) != 2 || pair[0].Name != items[0].Name || pair[0].Amount.Value.Cmp(acctGas(95)) != 0 || pair[1].Name != items[1].Name || pair[1].Amount.Value.Cmp(big.NewInt(10)) != 0 {
			t.Fatal("incorrect F split payment")
		}
		s, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if s.Inventory.NetToPrivate == nil || s.Inventory.NetToPrivate.Sign() != 0 || s.Inventory.Rewards.Amount.Cmp(acctGas(1545)) != 0 || s.Inventory.Payments.Amount.Cmp(acctGas(1945)) != 0 {
			t.Fatal("F supply after replay")
		}
	}

	// Use the actual BTC change from the public deposit. Register ordinal
	// one after the independent T funding at ordinal zero, then replay both
	// native inputs from a cold follower. No receiver identity goes to the server.
	n := r.native
	merge, err := r.c.NativeTTransaction(ctx, original.OutPoint.Hash.String())
	planOK(t, err)
	var funding []byte
	for id := range merge.Inputs {
		deposit, e := r.c.NativeTTransaction(ctx, id.Hash.String())
		planOK(t, e)
		if deposit.Registration == nil {
			t.Fatal("missing deposit source")
		}
		origin, e := r.c.BTCTransaction(ctx, deposit.Registration.Source)
		planOK(t, e)
		if len(funding) != 0 && !bytes.Equal(funding, origin.Host.Original) {
			t.Fatal("unexpected deposit funding")
		}
		funding = origin.Host.Original
	}
	units := func(n int64) []txcore.TieredPublicAsset {
		return []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(n), Precision: acctGasPrec}}
	}
	const btcFee = 10 + 5 + 50 + 2*wantCrossFee
	const privateExportFee = 10 + 50 + wantCrossFee
	const spendFee = 50 + 5
	const credit = 300 + privateExportFee + spendFee
	req := xap.BTCBasketRequest{
		Funding: []xap.BitcoinFeeInput{{PreviousTransaction: funding, OutputIndex: 0}},
		Budget:  xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee},
		Debit:   units(credit + 600), GasFee: acctGas(btcFee),
		Outputs: []xap.BTCBasketRecipient{{ToETH: r.g.payer, Assets: units(credit)}, {ToNativeF: &codeB, Assets: units(600)}}}
	paid, err := r.c.SignBTCBasket(ctx, r.f.host, external, req)
	planOK(t, err)
	event := sendAcct(t, r.f, r.c, paid, int(status.BTCAt)+1)
	checkAcctFee(t, event, acctGas(btcFee), true)
	if len(event.Result.ExportedM) != 1 || event.Result.ExportedM[0] != 1 || len(event.Result.Created) != 0 {
		t.Fatal("routed F ordinal changed")
	}
	acctBlocks(t, r.f, 6)
	acctReady(t, r.f, r.c, int64(status.BTCAt)+7)
	n.confirm(t, r.replay(t))
	r.replay(t)
	source, err := r.c.BTCExport(ctx, event.TxID)
	planOK(t, err)
	enroll := func(tx *wire.MsgTx, eth bool) wire.OutPoint {
		t.Helper()
		var member *btcutil.Tx
		if eth {
			ack, e := r.c.BroadcastETHAnchor(ctx, tx)
			planOK(t, e)
			if ack.Result != "submitted" || ack.HostTxID != tx.TxHash().String() {
				t.Fatal("wrong ETH F registration")
			}
			member = btcutil.NewTx(tx)
		} else {
			member = sendPlanAnchor(t, r, tx, false)
		}
		n.accept(t, r.replay(t), n.templates(t, n.pool)(tx))
		n.pool.RemoveTransaction(member, false)
		r.replay(t)
		return wire.OutPoint{Hash: tx.TxHash()}
	}
	var btcAnchor *wire.MsgTx
	for i := uint32(0); i < 2; i++ {
		anchor, e := source.Anchor(i)
		planOK(t, e)
		if i == 1 {
			btcAnchor = anchor
			var raw bytes.Buffer
			planOK(t, anchor.Serialize(&raw))
			lock := source.Body.Outputs[i]
			if len(anchor.TxOut) != 1 || !anchor.TxOut[0].IsFAnchor() || bytes.Contains(raw.Bytes(), lock.Commitment[:]) || bytes.Contains(raw.Bytes(), source.Body.Recovery[lock.Group].Ciphertext) {
				t.Fatal("repeated foreign F fields on native chain")
			}
			t.Logf("BTC signed=%d B XAP added=%d B registration=%d B", len(paid.Bytes()), source.AddedBytes, raw.Len())
		}
		enroll(anchor, false)
	}
	tracked, err := r.c.TrackBTCExport(ctx, event.TxID, 1)
	planOK(t, err)
	if tracked.Native == nil || tracked.Registration == nil || tracked.Registration.XAP != source.XAPTxID.String() || tracked.Registration.Index != 1 {
		t.Fatal("registered the wrong original F item")
	}
	one := wire.OutPoint{Hash: btcAnchor.TxHash()}
	if _, e := r.c.SignNativeF(ctx, b(), xap.NativeFRequest{Source: one, ToF: &codeA}); !errors.Is(e, indexapi.ErrNotReady) {
		t.Fatalf("immature F registration %v", e)
	}
	if _, e := r.c.BroadcastBTCAnchor(ctx, btcAnchor); !errors.Is(e, indexapi.ErrChanged) {
		t.Fatalf("repeated F registration %v", e)
	}
	r.ethThrough(t, 129)
	r.replay(t)
	draft, err := r.c.PrepareETHBasket(ctx, r.f.host, external, xap.ETHBasketRequest{GasFee: acctGas(privateExportFee), Debit: units(300),
		Exports: []xap.ETHBasketExport{{Target: account.PlanNativeChain, ToNativeF: &codeA, Asset: units(300)[0]}}})
	planOK(t, err)
	nonce, err := indexapi.DecimalUint(draft.Quote().Nonce)
	planOK(t, err)
	carrier, err := r.f.host.SignETHBasket(ctx, r.c, r.g.network, draft, ethMBudget(nonce))
	planOK(t, err)
	exported := r.sendETHM(t, carrier, 130, privateExportFee, true)
	r.ethThrough(t, 258)
	r.replay(t)
	fromETH, err := r.c.ETHExport(ctx, exported.TxID)
	planOK(t, err)
	ethAnchor, err := fromETH.Anchor(0)
	planOK(t, err)
	if !ethAnchor.TxOut[0].IsFAnchor() {
		t.Fatal("missing compact ETH F output")
	}
	two := enroll(ethAnchor, true)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		got, e := run.c.RestoreNativeF(ctx, b(), 1)
		planOK(t, e)
		held, e := run.c.RestoreNativeF(ctx, a(), 1)
		planOK(t, e)
		if got.Pages != 2 || len(got.Outputs) != 1 || got.Outputs[0].Point.Hash.String() != one.Hash.String() || got.Spendable["gas"] == nil || got.Spendable["gas"].Cmp(acctGas(600)) != 0 ||
			len(held.Outputs) != 1 || held.Outputs[0].Point.Hash.String() != two.Hash.String() || held.Immature["gas"] == nil || held.Immature["gas"].Cmp(acctGas(300)) != 0 {
			t.Fatal("wrong registration coordinate or maturity after replay")
		}
	}
	moved := pay(b(), xap.NativeFRequest{Source: one, ToF: &codeA}, 150)
	toETH := pay(a(), xap.NativeFRequest{Source: two, ToF: &codeB, Target: accounteth.Chain}, 0)
	// Keep the imported GAS in a one-asset basket across each native
	// conversion. The same authorization and fee rules apply at each hop.
	hidden := pay(a(), xap.NativeFRequest{Source: moved, ToM: &m}, 125)
	again := pay(b(), xap.NativeFRequest{Source: hidden, ToF: &codeB}, 100)
	visible := pay(b(), xap.NativeFRequest{Source: again, ToT: alice}, 105)
	finalF := pay(a(), xap.NativeFRequest{Source: visible, ToF: &codeA}, 60)
	arrival, err := r.c.NativeTTransaction(ctx, toETH.Hash.String())
	planOK(t, err)
	if arrival.ETHAt != 386 || arrival.BTCAt != 0 {
		t.Fatal("wrong ETH arrival boundary")
	}
	r.ethThrough(t, arrival.ETHAt)
	r.replay(t)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		local, e := run.c.RestoreNativeF(ctx, a(), 1)
		planOK(t, e)
		remote, e := run.c.RestoreAccountF(ctx, b(), accounteth.Chain, 1)
		planOK(t, e)
		if len(local.Outputs) != 1 || local.Outputs[0].Point.Hash.String() != finalF.Hash.String() || local.Spendable["gas"] == nil || local.Spendable["gas"].Cmp(acctGas(60)) != 0 ||
			len(remote.Outputs) != 1 || remote.Outputs[0].Point.Hash.String() != toETH.Hash.String() || remote.Immature["gas"] == nil || remote.Immature["gas"].Cmp(acctGas(300)) != 0 || remote.Outputs[0].MatureAt != arrival.ETHAt+1 {
			t.Fatal("native F move and ETH exit failed to reconcile")
		}
		supply, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		if supply.Inventory.Rewards.Amount.Cmp(acctGas(2085)) != 0 || supply.Inventory.Payments.Amount.Cmp(acctGas(1945)) != 0 || supply.Inventory.NetToPrivate == nil || supply.Inventory.NetToPrivate.Cmp(new(big.Int).Neg(acctGas(540))) != 0 {
			t.Fatal("native fees or signed private flow changed after the F imports")
		}
	}
	// The final F contains less than the F to T tariff. Spend it
	// intact using Alice's T refund from the earlier F to M payment.
	converted := pay(a(), xap.NativeFRequest{Source: finalF, Gas: &refund, ToT: bob}, 120)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		row, e := run.c.NativeTTransaction(ctx, converted.Hash.String())
		planOK(t, e)
		if len(row.Outputs) != 2 || !row.Spendable(0) || !row.Spendable(1) {
			t.Fatal("missing T receipt or GAS refund")
		}
		prior, e := run.c.NativeTTransaction(ctx, public.Hash.String())
		planOK(t, e)
		if len(prior.Outputs) != 1 {
			t.Fatal("missing previous Bob payment")
		}
		locks := [][]byte{prior.Outputs[0].Output.PkScript, lock}
		for i, want := range []int64{60, 765} {
			out := row.Outputs[i].Output
			if out == nil || len(out.Assets) != 1 || out.Assets[0].Name != gas[0].Name || out.Assets[0].Amount.Value.Cmp(acctGas(want)) != 0 || !bytes.Equal(out.PkScript, locks[i]) {
				t.Fatal("wrong full T principal or separate GAS refund")
			}
		}
		supply, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		if supply.Inventory.Rewards.Amount.Cmp(acctGas(2205)) != 0 || supply.Inventory.Payments.Amount.Cmp(acctGas(1885)) != 0 || supply.Inventory.NetToPrivate == nil || supply.Inventory.NetToPrivate.Cmp(new(big.Int).Neg(acctGas(600))) != 0 {
			t.Fatal("T funding did not conserve the native GAS supply")
		}
	}
	// Spend the ordinary asset received into M and the new GAS change
	// in separate funded creations. Both must restore from chain originals.
	residue := wire.OutPoint{Hash: converted.Hash, Index: 1}
	fromM := pay(a(), xap.NativeFRequest{Source: mixed, Gas: &residue, ToF: &codeA}, 115)
	fromT := pay(a(), xap.NativeFRequest{Source: last, Gas: &wire.OutPoint{Hash: fromM.Hash, Index: 1}, ToF: &codeB}, 75)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		prevM, e := run.c.RestoreNativeBaskets(ctx, a(), 1)
		planOK(t, e)
		if len(prevM.Outputs) != 0 {
			t.Fatal("M source still spendable after F creation")
		}
		for _, want := range []struct {
			w      *xap.HostWallet
			op     wire.OutPoint
			ticker string
			amount *big.Int
		}{{a(), fromM, terms.Ticker, big.NewInt(10)}, {b(), fromT, "gas", acctGas(965)}} {
			f, e := run.c.RestoreNativeF(ctx, want.w, 1)
			planOK(t, e)
			if len(f.Outputs) != 1 || f.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(want.op.Hash)}) || len(f.Spendable) != 1 || f.Spendable[want.ticker] == nil || f.Spendable[want.ticker].Cmp(want.amount) != 0 {
				t.Fatal("funded creation changed the F principal or owner")
			}
		}
		page, e := run.c.NativeTOutputs(ctx, alice, nil, 2)
		planOK(t, e)
		if len(page.Coins) != 1 || page.Coins[0].OutPoint != (wire.OutPoint{Hash: fromT.Hash, Index: 1}) || len(page.Coins[0].Previous.Output.Assets) != 1 || page.Coins[0].Previous.Output.Assets[0].Amount.Value.Cmp(acctGas(575)) != 0 {
			t.Fatal("T GAS refund differs after independent funding")
		}
		supply, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		if supply.Inventory.Rewards.Amount.Cmp(acctGas(2395)) != 0 || supply.Inventory.Payments.Amount.Cmp(acctGas(730)) != 0 || supply.Inventory.NetToPrivate == nil || supply.Inventory.NetToPrivate.Cmp(acctGas(365)) != 0 {
			t.Fatal("funded F creation fee or public inventory differs")
		}
	}
	// Move the same ten birch directly from F to C and back. The C
	// receipt publishes the ticker once. Both principals stay private.
	named := pay(a(), xap.NativeFRequest{Source: fromM, Gas: &wire.OutPoint{Hash: fromT.Hash, Index: 1}, ToC: &toA}, 125)
	cstate, e := r.c.RestoreNativeC(ctx, a())
	planOK(t, e)
	if cstate.Received != 1 || cstate.Spent != 0 || len(cstate.Coins) != 1 || cstate.Coins[0].OutPoint != named || len(cstate.Coins[0].Assets) != 1 || cstate.Coins[0].Assets[0].Name != items[1].Name || cstate.Coins[0].Assets[0].Amount.Cmp(big.NewInt(10)) != 0 {
		t.Fatal("F to C did not preserve the original asset and amount")
	}
	ct, e := r.c.NativeTTransaction(ctx, named.Hash.String())
	planOK(t, e)
	if len(ct.Outputs) != 2 || ct.Outputs[0].Output.SAssets.NativeTicker() != terms.Ticker || bytes.Count(ct.Original, []byte(terms.Ticker)) != 1 {
		t.Fatal("wrong C public name or repeated ticker")
	}
	backToF := pay(a(), xap.NativeFRequest{Source: named, Gas: &wire.OutPoint{Hash: named.Hash, Index: 1}, ToF: &codeA}, 85)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		f, e := run.c.RestoreNativeF(ctx, a(), 1)
		planOK(t, e)
		if len(f.Outputs) != 1 || f.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(backToF.Hash)}) || len(f.Spendable) != 1 || f.Spendable[terms.Ticker] == nil || f.Spendable[terms.Ticker].Cmp(big.NewInt(10)) != 0 {
			t.Fatal("C to F did not preserve the original asset and amount")
		}
		cstate, e := run.c.RestoreNativeC(ctx, a())
		planOK(t, e)
		if cstate.Received != 1 || cstate.Spent != 1 || len(cstate.Coins) != 0 {
			t.Fatal("spent C still present after replay")
		}
		page, e := run.c.NativeTOutputs(ctx, alice, nil, 2)
		planOK(t, e)
		if len(page.Coins) != 1 || page.Coins[0].OutPoint != (wire.OutPoint{Hash: backToF.Hash, Index: 1}) || len(page.Coins[0].Previous.Output.Assets) != 1 || page.Coins[0].Previous.Output.Assets[0].Amount.Value.Cmp(acctGas(365)) != 0 {
			t.Fatal("wrong refund after C and F conversions")
		}
		supply, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		if supply.Inventory.Rewards.Amount.Cmp(acctGas(2605)) != 0 || supply.Inventory.Payments.Amount.Cmp(acctGas(520)) != 0 || supply.Inventory.NetToPrivate == nil || supply.Inventory.NetToPrivate.Cmp(acctGas(365)) != 0 {
			t.Fatal("C and F conversions changed the native GAS supply")
		}
	}

	// Pay four birch from F, keep six in F, and only use the
	// independent fee coin for the two public transfers.
	remainderF := pay(a(), xap.NativeFRequest{Source: backToF, Gas: &wire.OutPoint{Hash: backToF.Hash, Index: 1},
		ToT: bob, Assets: []txcore.SemiEntry{{Name: items[1].Name, Amount: big.NewInt(4)}}}, 170)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		f, e := run.c.RestoreNativeF(ctx, a(), 1)
		planOK(t, e)
		if len(f.Outputs) != 1 || f.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(remainderF.Hash)}) ||
			len(f.Spendable) != 1 || f.Spendable[terms.Ticker] == nil || f.Spendable[terms.Ticker].Cmp(big.NewInt(6)) != 0 {
			t.Fatal("private six-unit return missing after public payment")
		}
		row, e := run.c.NativeTTransaction(ctx, remainderF.Hash.String())
		planOK(t, e)
		if len(row.Outputs) != 3 || !row.Spendable(0) || !row.Spendable(1) || !row.Spendable(2) {
			t.Fatal("missing F change, public payment or GAS refund")
		}
		payment, refund := row.Outputs[1].Output, row.Outputs[2].Output
		dest, e := run.c.NativeTTransaction(ctx, public.Hash.String())
		planOK(t, e)
		if len(dest.Outputs) != 1 || dest.Outputs[0].Output == nil || payment == nil || len(payment.Assets) != 1 || payment.Assets[0].Name != items[1].Name ||
			payment.Assets[0].Amount.Value.Cmp(big.NewInt(4)) != 0 || !bytes.Equal(payment.PkScript, dest.Outputs[0].Output.PkScript) ||
			refund == nil || len(refund.Assets) != 1 || refund.Assets[0].Name != gas[0].Name ||
			refund.Assets[0].Amount.Value.Cmp(acctGas(195)) != 0 || !bytes.Equal(refund.PkScript, lock) {
			t.Fatal("wrong T recipient, principal or fee payer refund")
		}
	}
	lastPublic := pay(a(), xap.NativeFRequest{Source: remainderF, Gas: &wire.OutPoint{Hash: remainderF.Hash, Index: 2}, ToT: bob}, 120)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		f, e := run.c.RestoreNativeF(ctx, a(), 1)
		planOK(t, e)
		row, e := run.c.NativeTTransaction(ctx, lastPublic.Hash.String())
		planOK(t, e)
		if len(f.Outputs) != 0 || len(row.Outputs) != 2 || row.Outputs[0].Output == nil || len(row.Outputs[0].Output.Assets) != 1 ||
			row.Outputs[0].Output.Assets[0].Name != items[1].Name || row.Outputs[0].Output.Assets[0].Amount.Value.Cmp(big.NewInt(6)) != 0 {
			t.Fatal("original change was not consumed for the remaining six units")
		}
		supply, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		if supply.Inventory.Rewards.Amount.Cmp(acctGas(2895)) != 0 || supply.Inventory.Payments.Amount.Cmp(acctGas(230)) != 0 ||
			supply.Inventory.NetToPrivate == nil || supply.Inventory.NetToPrivate.Cmp(acctGas(365)) != 0 {
			t.Fatal("wrong total fee or public GAS supply after spending F change")
		}
	}

	// The last 75 GAS refund creates a 55 GAS native C. The entire C
	// crosses directly to ETH M. Its E+1 fee comes from pre-existing T.
	cSource := payNativeM(t, r, a(), xap.NativeMRequest{Source: wire.OutPoint{Hash: lastPublic.Hash, Index: 1}, ToC: &toA}, 20)
	st, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	invoice, err := r.f.host.ETHMInvoice(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, st.Instance, r.g.network.Genesis)
	planOK(t, err)
	page, err := r.c.NativeTOutputs(ctx, alice, nil, 2)
	planOK(t, err)
	d3, err := r.c.SignNativeMToETH(ctx, a(), cSource, invoice)
	planOK(t, err)
	before := n.submits.Load()
	ack, err := r.c.BroadcastNativeM(ctx, d3)
	planOK(t, err)
	id := confirmPlanPayment(t, r, page, d3, 0, before, ack)
	row, err := r.c.NativeTTransaction(ctx, id)
	planOK(t, err)
	if row.ETHAt != 514 || row.BTCAt != 0 || len(row.Outputs) != 1 || !row.Spent[0] || row.Spendable(0) || row.Outputs[0].Output.SAssets == nil || row.Outputs[0].Output.SAssets.NativeTicker() != "" {
		t.Fatal("C to ETH M did not consume exactly one private output")
	}
	point := envelope.OutPoint{Hash: envelope.TxID(d3.TxID())}
	checkExit := func(run *planChainRun, atE bool) {
		t.Helper()
		w, err := xap.NewHostWallet(r.f.root, 0)
		planOK(t, err)
		c, err := run.c.RestoreNativeC(ctx, a())
		planOK(t, err)
		if len(c.Coins) != 0 || c.Received != 2 || c.Spent != 2 {
			t.Fatal("native C remained after D3")
		}
		state, err := run.c.RestoreETHBaskets(ctx, w, 1)
		planOK(t, err)
		if !atE {
			if len(state.Outputs) != 0 {
				t.Fatal("ETH M present before E or after its E+1 spend")
			}
			return
		}
		if len(state.Outputs) != 1 || state.Outputs[0].Point != point || state.Outputs[0].MatureAt != row.ETHAt+1 || len(state.Spendable) != 0 || len(state.Immature) != 1 || state.Immature["gas"] == nil || state.Immature["gas"].Cmp(acctGas(55)) != 0 {
			t.Fatal("C to M arrival changed the quantity, reference or maturity")
		}
	}
	checkExit(r, false)
	r.ethThrough(t, row.ETHAt)
	r.replay(t)
	peer.native.follow(t, n)
	peer.replay(t)
	checkExit(r, true)
	checkExit(peer, true)
	next, err := r.c.PrepareETHBasket(ctx, r.f.host, external, xap.ETHBasketRequest{
		Points: []envelope.OutPoint{point}, Assets: units(55), ToT: invoice.Address, GasFee: acctGas(spendFee)})
	planOK(t, err)
	nonce, err = indexapi.DecimalUint(next.Quote().Nonce)
	planOK(t, err)
	backETH, err := r.f.host.SignETHBasket(ctx, r.c, r.g.network, next, ethMBudget(nonce))
	planOK(t, err)
	r.sendETHM(t, backETH, row.ETHAt+1, spendFee, true)
	peer.replay(t)
	checkExit(r, false)
	checkExit(peer, false)

	// The direct BTC exit saved the local split fee of 200 GAS.
	// Export that amount from a single-entry F and spend its change.
	gasExit := pay(b(), xap.NativeFRequest{Source: fromT, ToF: &codeA, Target: accounteth.Chain, Assets: []txcore.SemiEntry{{Name: gas[0].Name, Amount: acctGas(200)}}}, 0)
	gasBack := wire.OutPoint{Hash: gasExit.Hash, Index: 1}
	gasRow, err := r.c.NativeTTransaction(ctx, gasExit.Hash.String())
	planOK(t, err)
	if gasRow.ETHAt == 0 || gasRow.BTCAt != 0 || gasRow.Spendable(0) || !gasRow.Spendable(1) {
		t.Fatal("ETH F exit lost the native GAS return")
	}
	// Spend Bob's 765 GAS successively as M, C and T. Both private
	// recipients are at vout 1, while every F return stays at vout 0.
	partialM := pay(b(), xap.NativeFRequest{Source: gasBack, ToM: &toA,
		Assets: []txcore.SemiEntry{{Name: gas[0].Name, Amount: acctGas(60)}}}, 175)
	partialC := pay(b(), xap.NativeFRequest{Source: partialM, ToC: &toA,
		Assets: []txcore.SemiEntry{{Name: gas[0].Name, Amount: acctGas(30)}}}, 160)
	mCoin := wire.OutPoint{Hash: partialM.Hash, Index: 1}
	cCoin := wire.OutPoint{Hash: partialC.Hash, Index: 1}
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		f, e := run.c.RestoreNativeF(ctx, b(), 1)
		planOK(t, e)
		if len(f.Outputs) != 1 || f.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(partialC.Hash)}) ||
			len(f.Spendable) != 1 || f.Spendable["gas"] == nil || f.Spendable["gas"].Cmp(acctGas(340)) != 0 {
			t.Fatal("mixed F payments lost the remaining 340 F GAS")
		}
		money, e := run.c.RestoreNativeM(ctx, a())
		planOK(t, e)
		credit, e := run.c.RestoreNativeC(ctx, a())
		planOK(t, e)
		for _, item := range []struct {
			state  xap.NativeMState
			ref    wire.OutPoint
			value  int64
			ticker string
		}{{money, mCoin, 60, ""}, {credit, cCoin, 30, "gas"}} {
			coins := item.state.Coins
			if len(coins) != 1 || coins[0].OutPoint != item.ref || len(coins[0].Assets) != 1 ||
				coins[0].Assets[0].Name != gas[0].Name || coins[0].Assets[0].Amount.Cmp(acctGas(item.value)) != 0 {
				t.Fatal("wrong M or C amount or receipt reference after F change")
			}
			paid, e := run.c.NativeTTransaction(ctx, item.ref.Hash.String())
			planOK(t, e)
			if len(paid.Inputs) != 1 || len(paid.Outputs) != 2 || paid.Outputs[0].Full == nil || !paid.Spendable(1) ||
				paid.Outputs[1].Output.SAssets == nil || paid.Outputs[1].Output.SAssets.NativeTicker() != item.ticker ||
				!bytes.Equal(paid.Outputs[1].Output.PkScript, lock) {
				t.Fatal("wrong private recipient, mode or funding after F change")
			}
		}
	}
	joined := payNativeM(t, r, a(), xap.NativeMRequest{Source: mCoin, MoreInputs: []wire.OutPoint{cCoin}, ToT: alice}, 75)
	small := pay(b(), xap.NativeFRequest{Source: partialC, ToT: alice,
		Assets: []txcore.SemiEntry{{Name: gas[0].Name, Amount: acctGas(3)}}}, 155)
	peer.native.follow(t, n)
	peer.replay(t)
	// Even after the payment and its F change have both been spent,
	// Bob can disclose just Alice's M receipt without any spending key.
	sender := reader(false)
	if bad, e := r.c.DiscloseNativeM(ctx, sender, mCoin, false, codeA.ViewPublicKey); e == nil || bad != nil {
		t.Fatal("unrelated F change key recovered an outgoing M payment")
	}
	item, e := r.c.DiscloseNativeM(ctx, sender, mCoin, false, codeB.ViewPublicKey)
	sender.Clear()
	planOK(t, e)
	if item.OutPoint != mCoin || item.Amount.Cmp(acctGas(60)) != 0 || item.Ticker != "gas" {
		t.Fatal("outgoing disclosure selected the wrong group")
	}
	planOK(t, peer.c.VerifyNativeMDisclosure(ctx, item))
	for _, run := range []*planChainRun{r, peer} {
		f, e := run.c.RestoreNativeF(ctx, b(), 1)
		planOK(t, e)
		if len(f.Outputs) != 1 || f.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(small.Hash)}) ||
			len(f.Spendable) != 1 || f.Spendable["gas"] == nil || f.Spendable["gas"].Cmp(acctGas(182)) != 0 {
			t.Fatal("single F input did not return the remaining 182 GAS to Bob")
		}
		paid, e := run.c.NativeTTransaction(ctx, small.Hash.String())
		planOK(t, e)
		if len(paid.Inputs) != 1 || paid.Inputs[partialC].Full == nil || len(paid.Outputs) != 2 || !paid.Spendable(0) || !paid.Spendable(1) ||
			paid.GasFee.Cmp(acctGas(155)) != 0 {
			t.Fatal("unexpected fee, funding input or change on self-funded F to T payment")
		}
		payment := paid.Outputs[1].Output
		if payment == nil || len(payment.Assets) != 1 || payment.Assets[0].Name != gas[0].Name ||
			payment.Assets[0].Amount.Value.Cmp(acctGas(3)) != 0 || !bytes.Equal(payment.PkScript, lock) {
			t.Fatal("self-funded transfer did not pay three T GAS to Alice")
		}
		combined, e := run.c.NativeTTransaction(ctx, joined.Hash.String())
		planOK(t, e)
		if len(combined.Inputs) != 2 || combined.Inputs[mCoin].Output == nil || combined.Inputs[cCoin].Output == nil ||
			len(combined.Outputs) != 1 || !combined.Spendable(0) || len(combined.Outputs[0].Output.Assets) != 1 ||
			combined.Outputs[0].Output.Assets[0].Name != gas[0].Name || combined.Outputs[0].Output.Assets[0].Amount.Value.Cmp(acctGas(15)) != 0 ||
			!bytes.Equal(combined.Outputs[0].Output.PkScript, lock) {
			t.Fatal("M and C proceeds did not settle as one spendable T payment")
		}
	}

	// The final F return and its local C successor pay their own fees.
	allC := pay(b(), xap.NativeFRequest{Source: small, ToC: &toA}, 110)
	leftC, err := r.c.RestoreNativeC(ctx, a())
	planOK(t, err)
	if len(leftC.Coins) != 1 || leftC.Coins[0].OutPoint != allC || len(leftC.Coins[0].Assets) != 1 ||
		leftC.Coins[0].Assets[0].Name != gas[0].Name || leftC.Coins[0].Assets[0].Amount.Cmp(acctGas(72)) != 0 {
		t.Fatal("self-funded F to C sweep did not leave 72 GAS")
	}
	allF := pay(a(), xap.NativeFRequest{Source: allC, ToF: &codeB}, 70)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		left, e := run.c.RestoreNativeC(ctx, a())
		planOK(t, e)
		f, e := run.c.RestoreNativeF(ctx, b(), 1)
		planOK(t, e)
		if len(left.Coins) != 0 || len(f.Outputs) != 1 || f.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(allF.Hash)}) ||
			len(f.Spendable) != 1 || f.Spendable["gas"] == nil || f.Spendable["gas"].Cmp(acctGas(2)) != 0 {
			t.Fatal("wrong owner, fee or inventory after F to C to F sweeps")
		}
	}
	// A private basket with only 2 GAS can fund three standalone exits.
	// No public fee input or pre-existing BTC target outpoint is needed.
	targetT, receiver, _ := offlineAccountReader(t)
	sendF := func(inputs xap.NativeTPage, signed *wire.NativeXAPSemiSpendFull) *xap.NativeTStatus {
		t.Helper()
		if len(signed.InputWitnesses()) != 1 || len(signed.InputWitnesses()[0]) != 1 || len(signed.InputWitnesses()[0][0]) != 32 || len(signed.ProofBytes()) != 128 {
			t.Fatal("F departure changed authorization or proof size")
		}
		count := n.submits.Load()
		accepted, e := r.c.BroadcastNativeM(ctx, signed)
		planOK(t, e)
		id := confirmPlanPayment(t, r, inputs, signed, 0, count, accepted)
		planOK(t, r.c.ReleaseBasket(ctx, account.PlanNativeChain, id))
		out, e := r.c.NativeTTransaction(ctx, id)
		planOK(t, e)
		return out
	}
	// Use the same two-unit basket throughout. The first D3 has
	// encrypted recovery groups 0 (ETH M) and 1 (native F).
	toRemote, e := receiver().ETHMInvoice(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, st.Instance, r.g.network.Genesis)
	planOK(t, e)
	beforeF, e := r.c.NativeTOutputs(ctx, bob, nil, 1)
	planOK(t, e)
	hiddenD3, e := r.c.SignNativeMToETH(ctx, b(), allF, toRemote, txcore.SemiEntry{Name: gas[0].Name, Amount: big.NewInt(50)})
	planOK(t, e)
	remoteD3 := sendF(beforeF, hiddenD3)
	if len(remoteD3.Outputs) != 2 || remoteD3.ETHAt == 0 || remoteD3.BTCAt != 0 || !remoteD3.Spent[0] || !remoteD3.Spendable(1) ||
		remoteD3.Outputs[0].Output.SAssets == nil || len(remoteD3.Outputs[0].Output.Assets) != 0 || remoteD3.Outputs[1].Full == nil {
		t.Fatal("F to M changed payout mode or return")
	}
	restF, e := r.c.RestoreNativeF(ctx, b(), 1)
	planOK(t, e)
	if len(restF.Outputs) != 1 || restF.Spendable["gas"] == nil || restF.Spendable["gas"].Cmp(big.NewInt(150)) != 0 {
		t.Fatal("did not open the second recovery group after F to M")
	}
	// The next D3 pays T instead. Its only recovery group is 0.
	routeT, err := xwire.EncodeXAPDescendD3(r.x.Chain, acctScript(t, targetT, &btc.RegressionNetParams))
	planOK(t, err)
	ref := wire.OutPoint{Hash: hiddenD3.TxID(), Index: 1}
	var boundary uint64
	var originals [2][]byte
	for i := range originals {
		var amount []txcore.SemiEntry
		if i == 0 {
			amount = []txcore.SemiEntry{{Name: gas[0].Name, Amount: big.NewInt(50)}}
		}
		inputs, e := r.c.NativeTOutputs(ctx, bob, nil, 1)
		planOK(t, e)
		signed, e := r.c.SignNativePrivateToT(ctx, b(), ref, routeT, amount...)
		planOK(t, e)
		originals[i] = signed.FullBytes()
		out := sendF(inputs, signed)
		if out.Inputs[ref].Full == nil || len(out.Outputs) != 2-i || !out.Spent[0] || out.ETHAt != 0 ||
			out.BTCAt == 0 || i != 0 && out.BTCAt != boundary || len(out.Outputs[0].Output.Assets) != 1 ||
			out.Outputs[0].Output.Assets[0].Amount.Value.Cmp(big.NewInt([]int64{50, 100}[i])) != 0 {
			t.Fatal("wrong public T departure from F")
		}
		boundary = out.BTCAt
		ref = wire.OutPoint{Hash: signed.TxID(), Index: 1}
		state, e := r.c.RestoreNativeF(ctx, b(), 1)
		planOK(t, e)
		if len(state.Outputs) != 1-i || i == 0 && (!out.Spendable(1) || state.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(ref.Hash), Index: 1}) ||
			state.Spendable["gas"] == nil || state.Spendable["gas"].Cmp(acctGas(1)) != 0) {
			t.Fatal("missing or duplicated private return at output one")
		}
	}
	// Transfer one of three T GAS to BTC F, then spend the native return.
	// Only the net principal of each transaction can enter transit.
	codeRemote, e := r.c.NativeFRecipient(ctx, receiver())
	planOK(t, e)
	beforeT, e := r.c.NativeTSupply(ctx, "gas")
	planOK(t, e)
	sourceT := wire.OutPoint{Hash: small.Hash, Index: 1}
	allocate := xap.NativeFRequest{Source: sourceT, ToF: &codeRemote, Target: r.x.Chain, Assets: []txcore.SemiEntry{{Name: gas[0].Name, Amount: acctGas(4)}}}
	if bad, e := r.c.SignNativeF(ctx, a(), allocate); bad != nil || !errors.Is(e, indexapi.ErrRequest) {
		t.Fatalf("overallocated T to F payment signed: %v", e)
	}
	allocate.Assets[0].Amount = acctGas(1)
	partialT := payNativeF(t, r, a(), allocate, 0, codeRemote)
	firstF, e := r.c.NativeTTransaction(ctx, partialT.Hash.String())
	planOK(t, e)
	if firstF.BTCAt != boundary || firstF.ETHAt != 0 || len(firstF.Outputs) != 2 || !firstF.Spent[0] || !firstF.Spendable(1) || firstF.Outputs[0].Full == nil ||
		firstF.Inputs[sourceT].Output == nil || firstF.Inputs[sourceT].Output.SAssets != nil || firstF.SatFee != 0 || firstF.GasFee.Sign() != 0 {
		t.Fatal("wrong source, fee or output positions for partial T to F")
	}
	backT := firstF.Outputs[1].Output
	if backT == nil || backT.SAssets != nil || !bytes.Equal(backT.PkScript, firstF.Inputs[sourceT].Output.PkScript) ||
		len(backT.Assets) != 1 || backT.Assets[0].Name != gas[0].Name || backT.Assets[0].Amount.Value.Cmp(acctGas(2)) != 0 {
		t.Fatal("T to F did not preserve native change")
	}
	duringT, e := r.c.NativeTSupply(ctx, "gas")
	planOK(t, e)
	if new(big.Int).Sub(beforeT.Supply.Native, duringT.Supply.Native).Cmp(acctGas(1)) != 0 ||
		new(big.Int).Sub(duringT.Supply.NativeInTransit, beforeT.Supply.NativeInTransit).Cmp(acctGas(1)) != 0 {
		t.Fatal("T change incorrectly entered transit")
	}
	changeT := wire.OutPoint{Hash: partialT.Hash, Index: 1}
	remoteF := payNativeF(t, r, a(), xap.NativeFRequest{Source: changeT, ToF: &codeRemote, Target: r.x.Chain}, 0, codeRemote)
	statusF, e := r.c.NativeTTransaction(ctx, remoteF.Hash.String())
	planOK(t, e)
	if statusF.BTCAt != boundary || statusF.ETHAt != 0 || len(statusF.Outputs) != 1 || !statusF.Spent[0] || statusF.Outputs[0].Full == nil ||
		statusF.Inputs[changeT].Output == nil || statusF.Inputs[changeT].Output.SAssets != nil {
		t.Fatal("wrong T source or direct BTC F receipt")
	}
	pendingF, e := r.c.RestoreAccountF(ctx, receiver(), r.x.Chain, 1)
	planOK(t, e)
	afterT, e := r.c.NativeTSupply(ctx, "gas")
	planOK(t, e)
	if len(pendingF.Outputs) != 0 || new(big.Int).Sub(beforeT.Supply.Native, afterT.Supply.Native).Cmp(acctGas(3)) != 0 ||
		new(big.Int).Sub(afterT.Supply.NativeInTransit, beforeT.Supply.NativeInTransit).Cmp(acctGas(3)) != 0 ||
		beforeT.Supply.Bitcoin.NetToM.Cmp(afterT.Supply.Bitcoin.NetToM) != 0 {
		t.Fatal("wrong pending T to F debit or early BTC F credit")
	}
	inFlight, err := r.c.BTCFromNative(ctx, targetT, nil, 2)
	planOK(t, err)
	if inFlight.Total != 2 || inFlight.Heads.Bitcoin.Height+6 != boundary {
		t.Fatal("wrong BTC T discovery before E")
	}
	acctBlocks(t, r.f, 6)
	acctReady(t, r.f, r.c, int64(boundary))
	r.ethThrough(t, remoteD3.ETHAt)
	r.replay(t)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		private, e := run.c.RestoreETHBaskets(ctx, receiver(), 1)
		planOK(t, e)
		if len(private.Outputs) != 1 || private.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(hiddenD3.TxID())}) ||
			private.Outputs[0].MatureAt != remoteD3.ETHAt+1 || private.Immature["gas"] == nil || private.Immature["gas"].Cmp(big.NewInt(50)) != 0 {
			t.Fatal("wrong F to M recipient, amount or maturity after replay")
		}
		page, e := run.c.BTCFromNative(ctx, targetT, nil, 2)
		planOK(t, e)
		if len(page.Rows) != 2 || page.Total != 2 || page.Next != nil || !bytes.Equal(page.Rows[0].Original, originals[0]) || !bytes.Equal(page.Rows[1].Original, originals[1]) {
			t.Fatal("F to T receipts changed order or content on replay")
		}
		received, e := run.c.BTCTHoldings(ctx, targetT, nil, 1)
		planOK(t, e)
		if len(received.Rows) != 1 || received.Next != nil || received.Rows[0].Spendable.Cmp(big.NewInt(150)) != 0 {
			t.Fatal("BTC T did not receive both F payments at E")
		}
		recoveredF, e := run.c.RestoreAccountF(ctx, receiver(), r.x.Chain, 1)
		planOK(t, e)
		atE, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		expectedF := map[envelope.OutPoint]int64{{Hash: envelope.TxID(partialT.Hash)}: 1, {Hash: envelope.TxID(remoteF.Hash)}: 2}
		for _, o := range recoveredF.Outputs {
			want, ok := expectedF[o.Point]
			if !ok || o.MatureAt != boundary+1 || len(o.Assets) != 1 || o.Assets[0].Name != gas[0].Name || o.Assets[0].Amount.Cmp(acctGas(want)) != 0 {
				t.Fatal("wrong BTC F credit or maturity")
			}
			delete(expectedF, o.Point)
		}
		spentT, e := run.c.NativeTTransaction(ctx, partialT.Hash.String())
		planOK(t, e)
		if len(spentT.Spent) != 2 || !spentT.Spent[0] || !spentT.Spent[1] || spentT.Spendable(1) {
			t.Fatal("replay resurrected the T return")
		}
		if len(expectedF) != 0 || recoveredF.Immature["gas"] == nil || recoveredF.Immature["gas"].Cmp(acctGas(3)) != 0 ||
			len(recoveredF.Spendable) != 0 || new(big.Int).Sub(atE.Supply.Bitcoin.NetToM, beforeT.Supply.Bitcoin.NetToM).Cmp(acctGas(3)) != 0 {
			t.Fatal("BTC F did not receive the three T GAS exactly once at E")
		}
	}

	// Pay one F directly from the BTC account, then consume the actual
	// registration and the returned vout in two native destructions.
	changeBTC := acctChange(t, r.f, paid)
	const destroyFunding = 2 + 200 + 3 + 150
	importF, err := r.c.SignBTCBasket(ctx, r.f.host, external, xap.BTCBasketRequest{
		Funding: []xap.BitcoinFeeInput{{PreviousTransaction: changeBTC.prev, OutputIndex: changeBTC.vout}},
		Budget:  req.Budget, Debit: units(destroyFunding), GasFee: acctGas(privateExportFee),
		Outputs: []xap.BTCBasketRecipient{{ToNativeF: &thirdCode, Assets: units(destroyFunding)}},
	})
	planOK(t, err)
	landing := sendAcct(t, r.f, r.c, importF, int(boundary)+1)
	checkAcctFee(t, landing, acctGas(privateExportFee), true)
	acctBlocks(t, r.f, 6)
	acctReady(t, r.f, r.c, int64(boundary)+7)
	n.confirm(t, r.replay(t))
	r.replay(t)
	foreign, err := r.c.BTCExport(ctx, landing.TxID)
	planOK(t, err)
	register, err := foreign.Anchor(0)
	planOK(t, err)
	fundedBurn := enroll(register, false)
	n.confirm(t, r.replay(t))
	r.replay(t)
	beforeBurn, err := r.c.NativeTSupply(ctx, "gas")
	planOK(t, err)
	burn := func(op wire.OutPoint, amount, fee int64) wire.OutPoint {
		t.Helper()
		return payNativeF(t, r, thirdWallet(), xap.NativeFRequest{Source: op, Destroy: []txcore.SemiEntry{{Name: gas[0].Name, Amount: acctGas(amount)}}}, fee, thirdCode)
	}
	part := burn(fundedBurn, 2, 200)
	backBurn := wire.OutPoint{Hash: part.Hash, Index: 1}
	held, err := r.c.RestoreNativeF(ctx, thirdWallet(), 1)
	planOK(t, err)
	if len(held.Outputs) != 1 || held.Outputs[0].Point != (envelope.OutPoint{Hash: envelope.TxID(part.Hash), Index: 1}) ||
		len(held.Spendable) != 1 || held.Spendable["gas"] == nil || held.Spendable["gas"].Cmp(acctGas(153)) != 0 {
		t.Fatal("F destruction did not preserve the exact change at vout one")
	}
	allBurn := burn(backBurn, 3, 150)
	peer.native.follow(t, n)
	peer.replay(t)
	r.dir = t.TempDir()
	r.reopenNative(t)
	for _, run := range []*planChainRun{r, peer} {
		ids := []string{part.Hash.String(), allBurn.Hash.String()}
		checkBurnHistory(t, run, account.PlanNativeChain, thirdWallet, a, ids, []int64{2, 3})
		for i, id := range ids {
			tx, e := run.c.NativeTTransaction(ctx, id)
			planOK(t, e)
			if !tx.PrivateBurn || len(tx.Burned) != 0 || len(tx.Outputs) != 2-i || tx.Outputs[0].Full == nil ||
				!tx.Spent[0] || tx.Spendable(0) || i == 0 && (!tx.Spent[1] || tx.Spendable(1)) {
				t.Fatal("F destruction or its spent return became available after replay")
			}
		}
		left, e := run.c.RestoreNativeF(ctx, thirdWallet(), 1)
		planOK(t, e)
		supply, e := run.c.NativeTSupply(ctx, "gas")
		planOK(t, e)
		if left.Heads != supply.Heads || len(left.Outputs)+len(left.Spendable)+len(left.Immature) != 0 ||
			supply.Supply.NativeBurned.Cmp(beforeBurn.Supply.NativeBurned) != 0 ||
			supply.Supply.Asset.Issued.Cmp(beforeBurn.Supply.Asset.Issued) != 0 ||
			new(big.Int).Sub(supply.Inventory.Rewards.Amount, beforeBurn.Inventory.Rewards.Amount).Cmp(acctGas(350)) != 0 {
			t.Fatal("F destruction changed public burn totals, issuance or miner fees")
		}
	}
}
