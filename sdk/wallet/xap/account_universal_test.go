//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && (darwin || linux)

package xap_test

import (
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/satoshinet/xaplocal"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Use the same public catalog in the larger payment journeys. Only immutable
// parameters are shared by a test process. Each chain and wallet starts fresh.
// A short C width of two forces the wide path when spending three assets.
var paymentSetup = sync.OnceValues(func() (*txcore.PlanKeys, error) {
	layout := txcore.PlanLayouts{Universal: true, CWidth: 2, Budget: txcore.Budget{Bytes: liveBudget.Bytes, Work: 350000}}
	files := fstest.MapFS{}
	pin, err := txcore.PreparePlanKeys(layout, func(name string, raw []byte) error {
		files[name] = &fstest.MapFile{Data: raw}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return txcore.LoadPlanKeys(files, pin, true)
})

func paymentKeys(t *testing.T) *txcore.PlanKeys {
	t.Helper()
	k, err := paymentSetup()
	planOK(t, err)
	if k.Prover == nil || !k.Baskets.Universal() || len(k.Set.Pins()) != 1 || len(k.Conversions)+len(k.Moves) > 0 ||
		k.C.SourceRelation(3) == "" || k.C.SourceRelation(3) == k.C.SourceRelation(2) {
		t.Fatal("expected one general transfer key and wide C support")
	}
	t.Logf("empty shape lists, transfer=%s, C for 3 entries=%s", k.Set.AccountKey(), k.C.SourceRelation(3))
	return k
}

func paymentPlan(t *testing.T, k *txcore.PlanKeys, d time.Duration) *planChainRun {
	t.Helper()
	return planBasketsWithin(t, d, nil, 1, newPlanPOS(t), "", k.Set, k.Set, k.C, txscript.PlanFull{Baskets: k.Baskets})
}

// One offline setup for all hosts. Use a transaction work budget large
// enough for these flows, independent of their asset counts and ordering.
func TestAccountUniversal(t *testing.T) {
	runUniversal(t, txcore.Budget{Bytes: liveBudget.Bytes, Work: 250000})
}

// Full-size setup is intentionally separate from routine business regression.
func TestAccountUniversalDefault(t *testing.T) {
	runUniversal(t, liveBudget)
}

func runUniversal(t *testing.T, budget txcore.Budget) {
	root := t.TempDir()
	dir := filepath.Join(root, "proofs")
	planOK(t, os.Mkdir(dir, 0700))
	layout := txcore.PlanLayouts{
		Budget:    budget,
		Universal: true, CWidth: 3,
	}
	var bundles []string
	var verifier string
	var provingBytes, verifyingBytes int64
	pin, err := txcore.PreparePlanKeys(layout, func(name string, data []byte) error {
		path := filepath.Join(dir, name)
		if strings.HasSuffix(name, ".params") {
			bundles = append(bundles, path)
			provingBytes += int64(len(data))
			t.Logf("work=%d, bundle %d, %d B", budget.Work, len(bundles), len(data))
		}
		if strings.HasSuffix(name, ".vk") {
			verifier = path
			verifyingBytes += int64(len(data))
		}
		return os.WriteFile(path, data, 0600)
	})
	planOK(t, err)
	t.Logf("work=%d, proving bundles=%d B, verification keys=%d B", budget.Work, provingBytes, verifyingBytes)
	fs := os.DirFS(dir)
	sign, err := txcore.LoadPlanKeys(fs, pin, true)
	planOK(t, err)
	if sign.Prover == nil || len(bundles) != 6 || verifier == "" {
		t.Fatal("expected four C relations, wide C and a single transfer relation")
	}
	for _, path := range bundles {
		planOK(t, os.Remove(path))
	}
	read := func(t *testing.T) *txcore.PlanKeys {
		t.Helper()
		k, e := txcore.LoadPlanKeys(fs, pin, false)
		planOK(t, e)
		b, ok := k.UniversalBudget()
		if !ok || b != layout.Budget || k.Prover != nil || k.C == nil || k.C.PlanWidth() <= layout.CWidth ||
			len(k.Set.Pins()) != 1 || k.Set.AccountKey() != sign.Set.AccountKey() ||
			!k.Baskets.Universal() || len(k.Moves)+len(k.Conversions) != 0 {
			t.Fatal("unexpected verifier-only catalog")
		}
		return k
	}
	t.Logf("no layout list, work=%d, transfer=%s, verifier files only", layout.Budget.Work, read(t).Set.AccountKey())
	start := func(t *testing.T) (*planChainRun, *txscript.PlanM, func()) {
		t.Helper()
		v := read(t)
		r := planBaskets(t, nil, 1, newPlanPOS(t), "", v.Set, v.Set, v.C, txscript.PlanFull{Baskets: v.Baskets})
		status, e := r.c.AccountStatus(t.Context())
		planOK(t, e)
		_, wallet, e := txscript.BindPlanKeys(status, r.g.network.Genesis, sign)
		planOK(t, e)
		r.c, e = r.c.WithNativeM(wallet)
		planOK(t, e)
		return r, wallet, func() {
			r.stop()
			fresh := read(t)
			pins := xaplocal.Pins{Instance: status.Instance, Genesis: r.g.network.Genesis,
				Proofs: indexapi.Hex(pin), Gas: r.id, Precision: acctGasPrec, Start: status.StartHeight,
				ETHStart: status.Rules.ETHStart, NativeStart: status.Rules.NativeStart}
			current, node, e := pins.Accounts(root)
			planOK(t, e)
			if current.Instance != status.Instance || node == nil || node.Full() == nil ||
				node.Full().Pin() != wallet.Full().Pin() {
				t.Fatal("verifier-only reload changed the native profile")
			}
			r.baskets, r.cVerifier, r.native.semi = fresh.Set, fresh.C, node
		}
	}
	t.Run("WideC", func(t *testing.T) {
		r, _, cold := start(t)
		runWideC(t, r, sign, cold)
	})
	t.Run("NativeF", func(t *testing.T) {
		r, wallet, cold := start(t)
		runUniversalF(t, r, wallet, cold)
	})
	t.Run("MultiInput", func(t *testing.T) {
		runBasketBTC(t, sign.Set, read(t).Set)
	})
	t.Run("Mixed", func(t *testing.T) {
		r, _, cold := start(t)
		runBasketDebit(t, r, sign.Set, sign.Prover, cold)
	})
	planOK(t, os.Remove(verifier))
	if k, e := txcore.LoadPlanKeys(fs, pin, false); e == nil || k != nil {
		t.Fatal("missing verification key accepted")
	}
}

// Spend a real F predecessor one entry wider than the small C relation.
// Select an interior ticker, retain all other entries and verify cold replay.
func runWideC(t *testing.T, r *planChainRun, k *txcore.PlanKeys, cold func()) {
	t.Helper()
	ctx, f := t.Context(), r.f
	assets := []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(5), Precision: acctGasPrec}}
	h := 115
	for i, name := range []string{"xapbirch", "xapcedar", "xapelm"} {
		amount := int64(11 + i)
		planMintAfter(t, r, acctTerms(name, amount), h)
		h += 13
		assets = append(assets, txcore.TieredPublicAsset{Ticker: name, Amount: big.NewInt(amount)})
	}
	wallet := func() *xap.HostWallet { w, err := xap.NewHostWallet(f.root, 0); planOK(t, err); return w }
	to, err := wallet().AccountFRecipient(r.x)
	planOK(t, err)
	budget := xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}
	fund := func() []xap.BitcoinFeeInput {
		return []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}}
	}
	paid, err := r.c.SignBTCBasket(ctx, wallet(), k.Set, xap.BTCBasketRequest{Debit: assets, GasFee: acctGas(60), Outputs: []xap.BTCBasketRecipient{{ToF: &to, Assets: assets}}, Funding: fund(), Budget: budget})
	planOK(t, err)
	a := sendAcct(t, f, r.c, paid, h+1)
	checkAcctFee(t, a, acctGas(60), true)
	if len(a.Result.Created) != 1 || !a.Result.Created[0].ValidTier(true) || a.Result.Created[0].Previous.Full.Entries != 4 || k.C.SourceRelation(4) == "" || k.C.SourceRelation(4) == k.C.SourceRelation(3) {
		t.Fatal("missing four-asset predecessor or wide C relation")
	}
	r.spend = acctChange(t, f, paid)
	in := account.CInput{Point: a.Result.Created[0].Previous.ID, Full: true}
	invoice, err := wallet().BTCMInvoice(r.x)
	planOK(t, err)
	chosen := assets[2]
	req := xap.BTCCRequest{Input: &in, ToC: &invoice, Ticker: chosen.Ticker, Amount: chosen.Amount, GasFee: acctGas(160), Funding: fund(), Budget: budget}
	s, err := r.c.ProtocolBTCC(t, wallet(), k.Prover, req)
	planOK(t, err)
	b := sendAcct(t, f, r.c, s, h+2)
	checkAcctFee(t, b, acctGas(160), true)
	if len(b.Result.Consumed) != 1 || b.Result.Consumed[0] != in.Point || len(b.Result.Created) != 1 || !b.Result.Created[0].ValidTier(true) || b.Result.Created[0].Previous.Full.Entries != 3 {
		t.Fatal("wide source did not produce the expected F change")
	}
	r.dir = t.TempDir()
	cold()
	r.reopenNative(t)
	v, err := r.c.RestoreAccountF(ctx, wallet(), r.x.Chain, 1)
	planOK(t, err)
	if len(v.Outputs) != 1 || v.Outputs[0].Point != b.Result.Created[0].Previous.ID || len(v.Spendable) != 3 {
		t.Fatal("cold replay lost the F change")
	}
	for _, i := range []int{0, 1, 3} {
		a := assets[i]
		if got := v.Spendable[a.Ticker]; got == nil || got.Cmp(a.Amount) != 0 {
			t.Fatalf("wrong %s return", a.Ticker)
		}
	}
	c, err := r.c.RestoreBTCC(ctx, wallet(), *k.C, chosen.Ticker, 1)
	planOK(t, err)
	if c.Spendable.Cmp(chosen.Amount) != 0 || c.Immature.Sign() != 0 {
		t.Fatal("wide C credit changed at replay")
	}
	t.Logf("%s, 4 F entries to 1 C and 3 F, debit charged once, signed=%d B", k.C.SourceRelation(4), len(s.Bytes()))
}

// One two-asset F becomes a single-asset receipt and a two-asset return.
// Reopen from the public files, then consume both in reverse physical order.
func runUniversalF(t *testing.T, r *planChainRun, wallet *txscript.PlanM, cold func()) {
	ctx := t.Context()
	terms := acctTerms("xapbirch", 25)
	planLocalMint(t, r, terms)
	alice, a, _ := offlineAccountReader(t)
	_, b, _ := offlineAccountReader(t)
	funds := planBirchDeposit(t, r, a(), terms, 1000)
	src := funds.Coins[0]
	code, err := r.c.NativeFRecipient(ctx, b())
	planOK(t, err)
	first := payNativeF(t, r, a(), xap.NativeFRequest{Source: src.OutPoint, ToF: &code}, 60, code)
	gas := src.Previous.Output.Assets[0].Name
	part := payNativeF(t, r, b(), xap.NativeFRequest{Source: first, ToF: &code, Assets: []txcore.SemiEntry{
		{Name: gas, Amount: acctGas(200)},
	}}, 200, code)
	change := wire.OutPoint{Hash: part.Hash, Index: 1}
	r.dir = t.TempDir()
	cold()
	r.reopenNative(t)
	got, err := r.c.RestoreNativeF(ctx, b(), 1)
	planOK(t, err)
	if len(got.Outputs) != 2 || len(got.Spendable) != 2 || got.Spendable["gas"] == nil ||
		got.Spendable["gas"].Cmp(acctGas(740)) != 0 || got.Spendable[terms.Ticker] == nil || got.Spendable[terms.Ticker].Cmp(big.NewInt(25)) != 0 {
		t.Fatal("cold F recovery lost split receipts or changed their totals")
	}
	for _, row := range got.Outputs {
		if row.Point.Hash.String() != part.Hash.String() || row.Point.Index > 1 {
			t.Fatal("recovered a different F origin")
		}
	}
	r.c, err = r.c.WithNativeM(wallet)
	planOK(t, err)
	paid := payNativeF(t, r, b(), xap.NativeFRequest{Source: change, MoreInputs: []wire.OutPoint{part}, ToT: alice}, 205, code)
	after, err := r.c.RestoreNativeF(ctx, b(), 1)
	planOK(t, err)
	out, err := r.c.NativeTOutputs(ctx, alice, nil, 2)
	planOK(t, err)
	if len(after.Outputs) != 0 || len(out.Coins) != 1 || out.Coins[0].OutPoint != paid {
		t.Fatal("F merge did not consume the two receipts exactly once")
	}
	assets := out.Coins[0].Previous.Output.Assets
	if len(assets) != 2 || assets[0].Name != gas || assets[0].Amount.Value.Cmp(acctGas(535)) != 0 ||
		assets[1].Name.Ticker != terms.Ticker || assets[1].Amount.Value.Cmp(big.NewInt(25)) != 0 {
		t.Fatal("wrong transparent balance after the reverse-order F merge")
	}
}
