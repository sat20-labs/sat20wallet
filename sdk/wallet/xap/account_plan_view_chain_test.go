//go:build xap_account_regtest && xap_plan_chain && xap_m_account_research && xap_m_compact && xap_m_plan_a && (darwin || linux)

package xap_test

import (
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Only the public payment key and the viewing capability reach the reader.
func planViewer(t *testing.T, w *xap.HostWallet, k *xap.PersonalKeys) *xap.PersonalKeys {
	t.Helper()
	defer k.Clear()
	pub, err := btcec.ParsePubKey(w.PublicKey())
	planOK(t, err)
	v := &xap.PersonalKeys{Universe: k.Universe, ViewSecret: k.ViewSecret}
	t.Cleanup(v.Clear)
	planOK(t, v.BindBitcoinAccount(pub))
	return v
}

// Three independent private parties and a T-only sponsor. Watch each
// address separately, without supplying a ticker, transaction or invoice.
func TestAccountPlanMViews(t *testing.T) {
	ctx, net := t.Context(), &chaincfg.RegressionNetParams
	sys := regtestIncomeSystem(t)
	conv, err := m.NewSnapshotSystem(1)
	planOK(t, err)
	snapshot, err := sys.PlanJoint(conv)
	planOK(t, err)
	v, err := m.ReadPlanVerifier(snapshot.VerifierBytes())
	planOK(t, err)
	r := planChainGas(t, v)
	f := r.f
	advance := func() {
		t.Helper()
		r.native.confirm(t, r.replay(t))
		liveReady(t, f, r.c)
	}
	advance()
	const (
		alice = iota
		bob
		carol
		sponsor
	)
	universe, one, two, derive := freshMAccounts(t)
	_, three, _, _ := freshMAccounts(t)
	var viewers [4]*xap.PersonalKeys
	var invoices [3]xap.BTCMInvoice
	words := []string{one, two, three}
	wallet := func(idx int) *xap.HostWallet {
		t.Helper()
		if idx == sponsor {
			return f.host
		}
		w, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words[idx], "", net), 1)
		planOK(t, err)
		return w
	}
	for n := range invoices {
		w := wallet(n)
		invoices[n], err = w.BTCMInvoice(r.x)
		planOK(t, err)
		viewers[n] = planViewer(t, w, derive(words[n], 1))
	}
	k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
	planOK(t, err)
	viewers[sponsor] = planViewer(t, f.host, k)
	issue := func(req xap.BTCAccountRequest, height int) indexapi.AccountEvent {
		t.Helper()
		tx, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req)
		planOK(t, err)
		e := sendAcct(t, f, r.c, tx, height)
		checkAcctFee(t, e, req.Instruction.GasFee, true)
		r.spend = acctChange(t, f, tx)
		return e
	}
	deposit := func(to, height int, amount int64) indexapi.AccountEvent {
		t.Helper()
		base := acctReq(r.spend, accountbtc.Instruction{})
		req, err := r.c.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{
			Mode: account.ToM, DeployID: r.id, Amount: acctGas(amount), Recipient: invoices[to],
			Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20)})
		planOK(t, err)
		return issue(req, height)
	}
	first := deposit(alice, 116, 100)
	second := deposit(bob, 117, 20)
	fees := issue(acctReq(r.spend, oneTransfer("gas", acctGas(30).Int64(), acctGasPrec),
		[]string{invoices[carol].Address}), 118)
	for _, inv := range invoices {
		f.node.call(t, ctx, "/wallet/xap-funder", "sendtoaddress", []any{inv.Address, 0.01}, nil)
	}
	acctBlocks(t, f, 1)
	acctReady(t, f, r.c, 119)
	// The issuer reuses change from its own signed transaction. Each
	// private payer has exactly one ordinary 0.01 BTC funding output.
	funding := func(idx int, change string) xap.BTCJointFunding {
		t.Helper()
		in := xap.BTCJointFunding{Address: wallet(idx).Address()}
		if idx != sponsor {
			in.Count = 1
		}
		var cursor *indexapi.BTCFundCursor
		for {
			p, err := r.c.BTCFunding(ctx, in.Address, cursor, indexapi.MaxItems)
			planOK(t, err)
			for _, coin := range p.Coins {
				if coin.HostReady && !coin.Coinbase && (idx == sponsor && coin.TxID == change ||
					idx != sponsor && coin.ValueSat == 1_000_000) {
					in.Inputs = append(in.Inputs, coin.Input)
				}
			}
			cursor = p.Next
			if cursor == nil {
				break
			}
		}
		if len(in.Inputs) != 1 {
			t.Fatalf("ambiguous BTC funding for party %d", idx)
		}
		return in
	}
	joint := func(height, payer int, debit, toBob int64, sponsorChange string) indexapi.AccountEvent {
		t.Helper()
		w := wallet(payer)
		a, err := r.c.RestoreBTCM(ctx, w, snapshot)
		planOK(t, err)
		item := func(n int64) []xap.BTCJointAmount {
			return []xap.BTCJointAmount{{DeployID: r.id, Amount: acctGas(n)}}
		}
		pay := item(debit)
		req := xap.BTCJointRequest{
			Funding:    []xap.BTCJointFunding{funding(payer, ""), funding(sponsor, sponsorChange)},
			Recipients: []xap.BTCJointRecipient{{BTCMInvoice: invoices[bob], Count: 1}, {BTCMInvoice: invoices[carol], Count: 1}},
			GasFee:     acctGas(40), Budget: xap.BitcoinFeeBudget{FeeSat: 8000, MaxFeeSat: 8000, MinChangeSat: 330}}
		outputs := [][]xap.BTCJointAmount{item(toBob), item(debit - toBob)}
		if payer == bob {
			// Two equally sized allocations to the SAME address.
			// Only the ordinal distinguishes them within this payment.
			req.Recipients = append(req.Recipients, req.Recipients[1])
			req.GasFee = acctGas(50)
			outputs = [][]xap.BTCJointAmount{item(toBob), item(15), item(15)}
		}
		offer, err := r.c.OfferBTCJoint(ctx, w, snapshot, a, pay)
		planOK(t, err)
		draft, err := r.c.AssembleBTCJoint(ctx, req, []*xap.BTCJointOffer{offer}, outputs)
		planOK(t, err)
		var mine []xap.BTCJointAmount
		if payer == bob {
			mine = item(toBob)
		}
		planOK(t, r.c.SignBTCJoint(ctx, w, draft, req, a, pay, mine))
		planOK(t, r.c.SignBTCJoint(ctx, f.host, draft, req, nil, nil, nil))
		tx, err := r.c.FinishBTCJoint(ctx, draft)
		planOK(t, err)
		e := sendAcct(t, f, r.c, tx, height)
		checkAcctFee(t, e, req.GasFee, true)
		if e.FeePayer != fees.FeePayer || e.Result.Private == nil || e.Result.Private.State(e.FeePayer) != nil {
			t.Fatal("T fee payer acquired a private effect")
		}
		return e
	}
	left := joint(120, alice, 50, 30, fees.TxID)
	right := joint(121, bob, 45, 15, left.TxID)
	bad := planViewer(t, wallet(alice), derive(two, 1))
	if out, err := r.c.ViewBTCM(ctx, bad, snapshot); !errors.Is(err, indexapi.ErrInstance) || out != nil {
		t.Fatalf("mismatched viewer inherited a statement: %v", err)
	}
	// Build the expected account history from the signed allocations,
	// independently of the wallet's reconstructed balances or tree state.
	line := func(e indexapi.AccountEvent, quantity int64) xap.BTCMMovement {
		t.Helper()
		return xap.BTCMMovement{Block: e.Block, Position: e.Position, TxID: e.TxID, Mode: e.Result.Private.Statement.Intent.Mode,
			Incoming: quantity > 0, DeployID: r.id, Ticker: "gas", Precision: acctGasPrec,
			Amount: new(big.Int).Abs(acctGas(quantity))}
	}
	read := func(idx int, total, spendable int64, rows ...xap.BTCMMovement) *xap.BTCMStatement {
		t.Helper()
		report, err := r.c.ViewBTCM(ctx, viewers[idx], snapshot)
		planOK(t, err)
		if !reflect.DeepEqual(report.Movements, rows) {
			t.Fatalf("wrong local movement order, role or amount for %d, got %d rows, want %d", idx, len(report.Movements), len(rows))
		}
		if total == 0 {
			if len(report.Holdings) != 0 {
				t.Fatalf("unexpected private holdings for %d", idx)
			}
		} else {
			var ready *big.Int
			if spendable >= 0 {
				ready = acctGas(spendable)
			}
			want := []xap.BTCMHolding{{Ticker: "gas", DeployID: r.id, Precision: acctGasPrec, Balance: acctGas(total), Spendable: ready}}
			if !reflect.DeepEqual(report.Holdings, want) {
				t.Fatalf("wrong balance or reusable income for %d", idx)
			}
		}
		if idx == sponsor {
			if report.Binding != (account.MState{}) {
				t.Fatal("fee-only account acquired an M viewing binding")
			}
		} else if report.Binding.View != invoices[idx].View || report.Binding.Ref != rows[len(rows)-1].TxID {
			t.Fatalf("wrong last binding for %d", idx)
		}
		return report
	}
	secondPart := line(right, 15)
	secondPart.Ordinal = 1
	check := func(height int64, last *indexapi.AccountEvent, sealed uint64) {
		t.Helper()
		s := acctReady(t, f, r.c, height)
		a := []xap.BTCMMovement{line(first, 100), line(left, -50)}
		b := []xap.BTCMMovement{line(second, 20), line(left, 30), line(right, -45), line(right, 15)}
		c := []xap.BTCMMovement{line(left, 20), line(right, 15), secondPart}
		leftA, leftC, readyB, readyC, paid := int64(50), int64(50), int64(20), int64(50), int64(145)
		if last != nil {
			a = append(a, line(*last, 50))
			c = append(c, line(*last, -50))
			leftA, leftC, readyC, paid = 100, 0, 0, 175
		} else if sealed < 121 {
			readyB, readyC = -1, 20
		}
		p := read(sponsor, 0, 0)
		head, ok := p.View.Tip(s.Chain)
		if !ok || head != s.Head || p.ProofBlock.Height != sealed || p.ProofRef == "" ||
			s.Fees.Cmp(acctGas(paid)) != 0 {
			t.Fatalf("incorrect pinned head, proof block or fees at %d", height)
		}
		for _, q := range []*xap.BTCMStatement{
			read(alice, leftA, leftA, a...), read(bob, 20, readyB, b...), read(carol, leftC, readyC, c...),
		} {
			if !q.View.Equal(p.View) || q.ProofBlock != p.ProofBlock || q.ProofRef != p.ProofRef {
				t.Fatal("independent readers reconstructed different global histories")
			}
		}
		gas, heads, err := r.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		public, err := r.c.AccountTransfers(ctx, r.x.Chain, "gas", nil, 1)
		planOK(t, err)
		if public.Heads != heads || public.Total != 1 || public.Next != nil || len(public.Rows) != 1 ||
			public.Rows[0].TxID != fees.TxID || len(public.Rows[0].Payments) != 1 ||
			public.Rows[0].Payments[0].Amount.Cmp(acctGas(30)) != 0 {
			t.Fatal("public GAS transfer history mixed private payments, conversions or fee-only debits into the T payment")
		}
		if gas.Bitcoin.NetToM.Cmp(acctGas(120)) != 0 ||
			new(big.Int).Add(gas.Bitcoin.MatureFees, gas.Bitcoin.PendingFees).Cmp(s.Fees) != 0 ||
			acctBalance(t, r.c, s, f.script, "gas").Spendable.Cmp(new(big.Int).Sub(gas.Asset.Issued, acctGas(295))) != 0 ||
			acctBalance(t, r.c, s, acctScript(t, invoices[carol].Address, net), "gas").Spendable.Cmp(acctGas(175-paid)) != 0 {
			t.Fatalf("public fees or conversion total diverged from local statements at %d", height)
		}
	}
	check(121, nil, 120)
	t.Log("h121 self payment counted as 45 out and 15 in, latest debit unavailable, unrelated 20 of 50 spendable, no M state for sponsor")
	advance()
	check(121, nil, 121)

	// The verifier uses no wallet, viewing key or proving parameters.
	disclose := func(idx int, item xap.BTCMMovement) *xap.BTCMDisclosure {
		t.Helper()
		d, err := r.c.DiscloseBTCM(ctx, viewers[idx], snapshot, item)
		planOK(t, err)
		if d == nil || !reflect.DeepEqual(d.Item, item) || d.Item.Amount == item.Amount {
			t.Fatal("opening did not return exactly the selected movement")
		}
		planOK(t, r.c.VerifyBTCMDisclosure(ctx, d))
		return d
	}
	reject := func(d xap.BTCMDisclosure) {
		t.Helper()
		if err := r.c.VerifyBTCMDisclosure(ctx, &d); err == nil {
			t.Fatal("accepted an opening for a different item or branch")
		}
	}
	disclose(alice, line(first, 100))
	debit := disclose(bob, line(right, -45))
	receipt := disclose(carol, secondPart)
	if d, err := r.c.DiscloseBTCM(ctx, viewers[sponsor], snapshot, receipt.Item); d != nil || !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("sponsor selected another party's receipt: %v", err)
	}
	wrong := *receipt
	wrong.Owner = debit.Owner
	reject(wrong)
	wrong = *receipt
	wrong.Blind[31] ^= 1
	reject(wrong)
	wrong = *receipt
	wrong.Item.Ordinal = 0
	reject(wrong)
	wrong = *debit
	wrong.Item.Incoming = true
	reject(wrong)
	wrong = *debit
	wrong.Item.Amount = acctGas(44)
	reject(wrong)
	wrong = *debit
	wrong.Item.DeployID = first.TxID
	reject(wrong)

	// Reimport the actual spending wallet independently of the read result.
	w := wallet(carol)
	source, err := r.c.RestoreBTCM(ctx, w, snapshot)
	planOK(t, err)
	planOK(t, source.PrepareIncome(ctx, account.SendM, "gas"))
	req, err := r.c.PrepareBTCM(ctx, w, snapshot, xap.BTCMRequest{Mode: account.SendM, Source: source, Ticker: "gas",
		Amount: acctGas(50), Recipient: invoices[alice], GasFee: acctGas(30), Funding: funding(carol, "").Inputs,
		Budget: xap.BitcoinFeeBudget{FeeSat: 8000, MaxFeeSat: 8000, MinChangeSat: 330}})
	planOK(t, err)
	signed, err := r.c.SignBTCAccount(ctx, w, net, r.x, req)
	planOK(t, err)
	last := sendAcct(t, f, r.c, signed, 122)
	checkAcctFee(t, last, acctGas(30), true)
	wirePayment := planBTCBytes(t, "BTC SendM bound", signed)
	if last.Result.Private == nil || !last.Result.Private.Statement.Intent.Prior || len(wirePayment.Proofs) != 256 ||
		len(wirePayment.Authorization) != 0 || len(wirePayment.Data) != 72 {
		t.Fatal("bound local BTC receipt repeated historical fields")
	}
	// Three independent receipts of 20, 15 and 15 produce the same
	// one-item wire proof as the single-receipt ETH case.
	opened, err := m.PlanPayment(last.Result.Private.Statement.Intent)
	planOK(t, err)
	if opened.Size() != 320 || len(opened.Proof) != 192 || len(opened.Fold) != 0 || opened.Seal != ([32]byte{}) || opened.Steps != 0 {
		t.Fatal("unexpected public income history")
	}
	check(122, &last, 122)
	old := disclose(alice, line(last, 50))
	f.node.call(t, ctx, "", "invalidateblock", []any{last.Block.Hash}, nil)
	if !f.node.inMempool(t, ctx, signed.HostTxID()) {
		t.Fatal("detached payment not available for re-inclusion")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	check(122, nil, 122)
	reject(*old)
	acctBlocks(t, f, 1)
	replayed := acctTx(t, r.c, acctReady(t, f, r.c, 123), last.TxID)
	checkAcctFee(t, replayed, acctGas(30), true)
	if replayed.Block.Height != 123 || replayed.TxID != last.TxID || replayed.Block.Hash == last.Block.Hash {
		t.Fatal("signed transaction failed to return on the replacement branch")
	}
	check(123, &replayed, 123)
	reject(*old)
	current := disclose(alice, line(replayed, 50))
	r.dir = t.TempDir()
	r.start(t)
	check(123, &replayed, 123)
	planOK(t, r.c.VerifyBTCMDisclosure(ctx, current))
	planOK(t, r.c.VerifyBTCMDisclosure(ctx, receipt))
	t.Log("public GAS circulation contained only the transparent 30, no T to M conversions or private debits")
	t.Log("three viewers agree after re-inclusion and cold replay: balances 100/20/0, T sponsor 145 GAS, sender 30 GAS")
}
