//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

type planASpend struct {
	view    m.RunView
	payment m.RunPayment
	tx      *xap.SignedBTCAccount
	asset   int
	amount  *big.Int
	online  bool
}

// The draft can predate later deployments and other successful debits.
// Keep the independent expectation out of the SDK request.
type planADraft struct {
	planASpend
	request xap.BTCAccountRequest
	want    m.Request
}

// Exercise the SDK without giving it the separately replayed reference,
// receipt positions, amounts already debited or private openings.
func sdkPlanDraft(t *testing.T, c *xap.IndexClient, snapshot *m.SnapshotSystem, state *xap.BTCMAccount,
	h planABTCHost, id string, pos int, amount *big.Int, view m.RunView) (planADraft, time.Time) {
	t.Helper()
	ctx := context.Background()
	started := time.Now()
	if err := state.PrepareIncome(ctx, account.SendM, id); err != nil {
		t.Fatal(err)
	}
	return sdkPreparedDraft(t, c, snapshot, state, h, id, pos, amount, view, time.Since(started))
}

// Use a previously prepared proof as-is. The delay before the owner
// confirms the payment is not part of either phase's execution time.
func sdkPreparedDraft(t *testing.T, c *xap.IndexClient, snapshot *m.SnapshotSystem, state *xap.BTCMAccount,
	h planABTCHost, id string, pos int, amount *big.Int, view m.RunView, preparation time.Duration) (planADraft, time.Time) {
	t.Helper()
	ctx := context.Background()
	confirmed := time.Now()
	base := acctReq(h.funding, accountbtc.Instruction{})
	draft, err := c.PrepareBTCM(ctx, h.payer, snapshot, xap.BTCMRequest{
		Source: state, Mode: account.SendM, DeployID: id, Amount: amount, Recipient: h.to,
		Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(30)})
	if err != nil {
		t.Fatal(err)
	}
	generated := time.Now()
	p, err := m.PlanPayment(*draft.Instruction.Private)
	if err != nil {
		t.Fatal(err)
	}
	source := acctScript(t, h.from.Address, &chaincfg.RegressionNetParams)
	target := acctScript(t, h.to.Address, &chaincfg.RegressionNetParams)
	want := m.Request{Domain: view.Domain, StateRef: view.Ref, From: sha256.Sum256(source),
		To: sha256.Sum256(target), SenderView: h.from.View, RecipientView: h.to.View}
	if err := snapshot.PlanSystem().Verify(view, want, p); err != nil {
		t.Fatal(err)
	}
	if p.Steps != 0 || p.Size() != 484 || draft.Instruction.Private.Ref != indexapi.Hex(view.Ref) {
		t.Fatal("the SDK changed the compact shape or historical reference")
	}
	t.Logf("h%d SDK sync and preparation=%s confirmation through draft=%s separate verification=%s",
		h.height, preparation, generated.Sub(confirmed), time.Since(generated))
	payment := planASpend{view: view, payment: p, asset: pos, amount: new(big.Int).Set(amount)}
	return planADraft{planASpend: payment, request: draft, want: want}, confirmed
}

func (d planADraft) sign(t *testing.T, c *xap.IndexClient, h planABTCHost, confirmed time.Time) planASpend {
	t.Helper()
	req, decoded, tx := planCoreOriginal(t, h, d.view, d.payment, confirmed, c, d.request)
	if req != d.want || !reflect.DeepEqual(decoded, d.payment) {
		t.Fatal("the online signer changed the approved payment")
	}
	d.tx, d.online = tx, true
	return d.planASpend
}

func sdkPlanSpend(t *testing.T, c *xap.IndexClient, snapshot *m.SnapshotSystem, state *xap.BTCMAccount,
	h planABTCHost, id string, pos int, amount *big.Int, view m.RunView) planASpend {
	t.Helper()
	draft, confirmed := sdkPlanDraft(t, c, snapshot, state, h, id, pos, amount, view)
	return draft.sign(t, c, h, confirmed)
}

// Prove the first debit before the second deployment exists. Change only
// Bitcoin order across branches, then rebuild both debits from one cold node.
func TestAccountMPlanABTCIndependent(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	sys := localIncomeSystem(t)
	conversion, err := m.NewSnapshotSystem(1)
	ck(err)
	snapshot, err := sys.PlanConversions(conversion)
	ck(err)
	f, chain, client, peer, spend := setupAccountGas(t, snapshot.VerifierBytes())
	start := acctReady(t, f, client, 115)
	domain, err := indexapi.ParseID(start.Instance)
	ck(err)
	universe, _, words, importKeys := freshMAccounts(t)
	newWallet := func() *xap.HostWallet {
		t.Helper()
		w, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
		ck(err)
		return w
	}
	from, err := newWallet().BTCMInvoice(chain)
	ck(err)
	to, err := f.host.BTCMInvoice(chain)
	ck(err)
	script := acctScript(t, from.Address, net)
	ck(accountbtc.CheckInvoice(chain, script, from.View, from.Signature))
	ck(accountbtc.CheckInvoice(chain, f.script, to.View, to.Signature))
	owner, dest := sha256.Sum256(script), sha256.Sum256(f.script)
	recipient, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
	ck(err)
	defer recipient.Clear()
	height := 115
	issue := func(req xap.BTCAccountRequest) indexapi.AccountEvent {
		t.Helper()
		tx, err := client.SignBTCAccount(ctx, f.host, net, chain, req)
		ck(err)
		height++
		e := sendAcct(t, f, client, tx, height)
		checkAcctFee(t, e, req.Instruction.GasFee, true)
		spend = acctChange(t, f, tx)
		return e
	}
	deposit := func(id string, q *big.Int) {
		t.Helper()
		base := acctReq(spend, accountbtc.Instruction{})
		req, err := client.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{Mode: account.ToM, DeployID: id, Amount: q,
			Recipient: from, Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20)})
		ck(err)
		e := issue(req)
		if e.Result.Private == nil || e.Result.Private.Credit == nil || len(e.Result.Changes) != 2 || e.Result.Changes[1].DeployID != id {
			t.Fatal("wrong confirmed asset conversion")
		}
	}
	advance := func(n int) {
		t.Helper()
		acctBlocks(t, f, n)
		height += n
		acctReady(t, f, client, int64(height))
	}
	prefix := planLongPrefix(t)
	scanPayer := func(c *xap.IndexClient) planScan {
		t.Helper()
		k := importKeys(words, 1)
		defer k.Clear()
		reader, check := planHTTP(t, c, script)
		s := scanPlanPair(t, reader, from, k, sys, snapshot, prefix)
		check()
		return s
	}
	assertBalance := func(scan planScan, id string, n int, version uint64, due, left *big.Int) *planBalance {
		t.Helper()
		a := scan.byDeployment[id]
		if a == nil || len(a.receipts) != n || a.debit.Version() != version || a.debit.Total().Cmp(due) != 0 || a.available().Cmp(left) != 0 {
			t.Fatalf("unexpected recovered state for deployment %s", id)
		}
		return a
	}
	accumulate := func(v m.RunView, who [32]byte, list []planReceipt) {
		t.Helper()
		for _, r := range list {
			ck(sys.Accumulate(v, who, r.position, r.note))
		}
	}
	request := func(v m.RunView) m.Request {
		return m.Request{Domain: domain, StateRef: v.Ref, From: owner, To: dest, SenderView: from.View, RecipientView: to.View}
	}
	type payFunc func(m.RunView, m.Request, m.RunDebit, [32]byte, int, *big.Int) (m.RunPayment, error)
	attempt := func(pay payFunc, v m.RunView, d m.RunDebit, asset int, q *big.Int) (m.RunPayment, error) {
		t.Helper()
		k := importKeys(words, 1)
		defer k.Clear()
		return pay(v, request(v), d, k.ViewSecret, asset, q)
	}
	prove := func(pay payFunc, v m.RunView, d m.RunDebit, asset int, q *big.Int) planASpend {
		t.Helper()
		p, err := attempt(pay, v, d, asset, q)
		ck(err)
		ck(sys.Verify(v, request(v), p))
		return planASpend{view: v, payment: p, asset: asset, amount: q}
	}
	gasID := start.Rules.GasTxID
	deposit(gasID, acctGas(100))
	only := scanPayer(client)
	ga := assertBalance(only, gasID, 1, 0, new(big.Int), acctGas(100))
	accumulate(only.view, owner, ga.receipts)
	a := prove(sys.Pay, only.view, ga.debit, ga.receipts[0].note.AssetIndex, acctGas(60))
	t.Log("first payment proved at h116 before the second deployment")
	terms := acctTerms("amber", 100)
	deploy := issue(acctReq(spend, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
	advance(5)
	issue(acctReq(spend, acctMint("amber", 100, acctGas(105)), []string{f.addr}))
	advance(6)
	deposit(deploy.TxID, big.NewInt(100))
	both := scanPayer(client)
	ga = assertBalance(both, gasID, 1, 0, new(big.Int), acctGas(100))
	am := assertBalance(both, deploy.TxID, 1, 0, new(big.Int), big.NewInt(100))
	if ga.receipts[0].note.AssetIndex != 0 || am.receipts[0].note.AssetIndex != 1 ||
		ga.receipts[0].position != 0 || am.receipts[0].position != 1 {
		t.Fatal("wrong recovered conversion positions")
	}
	accumulate(both.view, owner, am.receipts)
	// Both assets are funded. The ordinary control below proves the same
	// GAS request that the amber preparation must reject.
	gasIndex, amberIndex := ga.receipts[0].note.AssetIndex, am.receipts[0].note.AssetIndex
	amberPay, err := sys.PrepareIncome(both.view, owner, amberIndex)
	ck(err)
	if _, err := attempt(amberPay, both.view, ga.debit, gasIndex, acctGas(70)); err == nil {
		t.Fatal("used prepared amber income for a GAS payment")
	}
	b := prove(amberPay, both.view, am.debit, amberIndex, big.NewInt(25))
	competing := prove(sys.Pay, both.view, ga.debit, gasIndex, acctGas(70))
	t.Log("prepared amber rejected a funded GAS payment and still paid amber")
	if a.payment.NF == b.payment.NF || a.payment.NF != competing.payment.NF || a.view.Ref == b.view.Ref {
		t.Fatal("wrong marker or reference scope")
	}
	issue(acctReq(spend, oneTransfer("gas", acctGas(150).Int64(), acctGasPrec), []string{from.Address}))
	var inputs [3]acctSpend
	for i := range inputs {
		height++
		inputs[i] = acctFundRecipient(t, f, from.Address, script, height, client, peer)
	}
	sign := func(p *planASpend, funding acctSpend) {
		t.Helper()
		host := planABTCHost{node: f.node, chain: chain, payer: newWallet(), from: from, to: to, funding: funding, height: height}
		req, decoded, tx := planACoreCheck(t, host, p.view, p.payment)
		if req != request(p.view) || !reflect.DeepEqual(decoded, p.payment) {
			t.Fatal("signed different payment")
		}
		p.tx = tx
	}
	for i, p := range []*planASpend{&a, &b, &competing} {
		sign(p, inputs[i])
	}

	broadcast := func(c *xap.IndexClient, payments ...planASpend) {
		t.Helper()
		submitter, check := planHTTP(t, c, nil, payments...)
		for _, p := range payments {
			if len(p.tx.Bytes()) != len(a.tx.Bytes()) || p.tx.VBytes() != a.tx.VBytes() {
				t.Fatal("same invoice and host shape changed size with the selected asset or amount")
			}
			r, err := submitter.BroadcastBTCAccount(ctx, p.tx)
			ck(err)
			if r.HostTxID != p.tx.HostTxID() || r.Result != "submitted" {
				t.Fatal("missing local submission")
			}
		}
		check()
	}
	mine := func(payments ...planASpend) {
		t.Helper()
		var ids []string
		for _, p := range payments {
			ids = append(ids, p.tx.HostTxID())
		}
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, ids}, nil)
	}
	checkPayment := func(c *xap.IndexClient, s indexapi.AccountStatus, p planASpend, ok bool) indexapi.AccountEvent {
		t.Helper()
		e := acctTx(t, c, s, p.tx.HostTxID())
		checkAcctFee(t, e, acctGas(30), ok)
		checkPlanEvent(t, e, gasID)
		if !ok {
			if e.Result.Private != nil || len(e.Result.Outcomes) != 1 || e.Result.Outcomes[0].Reason != "invalid M proof" {
				t.Fatal("an already spent version had private effects")
			}
			return e
		}
		if e.Result.Private == nil || e.Result.Private.Debit == nil || e.Result.Private.Credit == nil {
			t.Fatal("incomplete private effects")
		}
		intent := e.Result.Private.Statement.Intent
		got, err := m.PlanPayment(intent)
		ck(err)
		if intent.Ref != indexapi.Hex(p.view.Ref) || !reflect.DeepEqual(got, p.payment) {
			t.Fatal("indexed a different proof")
		}
		note, err := p.view.Open(request(p.view), got, recipient.ViewSecret, true)
		ck(err)
		if note.AssetIndex != p.asset || note.Amount.Cmp(p.amount) != 0 {
			t.Fatal("recipient recovered another payment")
		}
		return e
	}
	before := acctReady(t, f, client, 134)
	checkOrder := func(c *xap.IndexClient, x, y planASpend) indexapi.AccountStatus {
		t.Helper()
		s := acctReady(t, f, c, 135)
		one, two := checkPayment(c, s, x, true), checkPayment(c, s, y, true)
		rejected := checkPayment(c, s, competing, false)
		if one.Block != s.Head || two.Block != s.Head || rejected.Block != s.Head ||
			one.Position >= two.Position || two.Position >= rejected.Position ||
			new(big.Int).Sub(s.Fees, before.Fees).Cmp(acctGas(90)) != 0 ||
			acctBalance(t, c, s, script, "gas").Spendable.Cmp(acctGas(60)) != 0 {
			t.Fatal("wrong ordered private settlement or fee pool")
		}
		fees, err := c.FeeRange(ctx, indexapi.FeeRangeRequest{Query: indexapi.Query{Scope: indexapi.Live},
			Chain: s.Chain, From: 135, To: 135})
		ck(err)
		// Limit one forces a page break inside this block. The wallet can
		// publish its reference only after both successful debits.
		blocks := 0
		rows := indexapi.PlanRead{ReplayEpoch: fees.View.ReplayEpoch, Height: 135, Limit: 1, WithOriginals: true}
		var certified string
		ck(xap.WalkPlanForTest(c, ctx, s, rows, func(b indexapi.PlanBlock) error {
			certified = b.Ref
			blocks++
			if b.Point != s.Head || b.Parent != before.Head.Hash || b.Total != 2 || b.Ref == "" ||
				!reflect.DeepEqual(b.Events, []indexapi.AccountEvent{one, two}) ||
				len(b.Originals) != 2 || !bytes.Equal(b.Originals[0].Signed, x.tx.Bytes()) ||
				!bytes.Equal(b.Originals[1].Signed, y.tx.Bytes()) {
				t.Fatal("split block did not reproduce the two successful payments in order")
			}
			return nil
		}))
		if blocks != 1 {
			t.Fatal("the split history block was not delivered exactly once")
		}
		// The signing read must reproduce both markers in their current
		// branch order without either full event or the charged rejection.
		rows.WithOriginals, rows.MarkersOnly = false, true
		wantMarkers := []string{indexapi.Hex(x.payment.NF), indexapi.Hex(y.payment.NF)}
		seen := 0
		ck(xap.WalkPlanForTest(c, ctx, s, rows, func(b indexapi.PlanBlock) error {
			seen++
			if b.Point != s.Head || b.Parent != before.Head.Hash || b.Ref != certified || b.Total != 2 ||
				len(b.Events) != 0 || len(b.Originals) != 0 || !reflect.DeepEqual(b.Markers, wantMarkers) {
				t.Fatal("wrong signing history across a split block")
			}
			return nil
		}))
		if seen != 1 {
			t.Fatal("split marker block was not delivered exactly once")
		}
		state := restorePlanAccount(t, c, newWallet(), script, snapshot)
		if state.Balance(gasID).Cmp(acctGas(40)) != 0 || state.Balance(deploy.TxID).Cmp(big.NewInt(75)) != 0 ||
			state.State().Ref != two.TxID {
			t.Fatal("SDK recovery after reordering changed the remaining balances or last binding")
		}
		return s
	}
	broadcast(client, a, b, competing)
	mine(a, b, competing)
	first := checkOrder(client, a, b)
	checkOrder(peer, a, b)
	f.node.call(t, ctx, "", "invalidateblock", []any{first.Head.Hash}, nil)
	mine(b, a, competing)
	if checkOrder(client, b, a).Head == first.Head {
		t.Fatal("expected a different Bitcoin branch")
	}
	checkOrder(peer, b, a)
	height++
	t.Log("both orders settled the original payments, rejected competing GAS, charged 90 GAS on the active branch")

	// A cold wallet receives no TxIDs, proof objects or prior transaction
	// order. The original signed payments serve only as checkOrder's oracle.
	ck(sys.ResetIncome())
	cold, _ := liveStart(t, f, chain, gasID, t.TempDir())
	checkOrder(cold, b, a)
	recovered := scanPayer(cold)
	ga = assertBalance(recovered, gasID, 1, 1, acctGas(60), acctGas(40))
	am = assertBalance(recovered, deploy.TxID, 1, 1, big.NewInt(25), big.NewInt(75))
	gasIndex = ga.receipts[0].note.AssetIndex
	accumulate(recovered.view, owner, ga.receipts)
	// Rebuild the same amount from the same receipt at exactly the same
	// reference. An outstanding preparation belongs to the prior opening.
	stale, err := sys.PrepareIncome(recovered.view, owner, gasIndex)
	ck(err)
	ck(sys.ResetIncome())
	accumulate(recovered.view, owner, ga.receipts)
	if _, err := attempt(stale, recovered.view, ga.debit, gasIndex, ga.available()); err == nil {
		t.Fatal("used prepared income after replacing the active credential")
	}
	stale = nil
	state := restorePlanAccount(t, cold, newWallet(), script, snapshot)
	if state.Balance(gasID).Cmp(ga.available()) != 0 || state.Balance(deploy.TxID).Cmp(am.available()) != 0 {
		t.Fatal("SDK and control disagree before the second payments")
	}
	// New native funding is independent of local signed transaction caches.
	newFund := func(invoice xap.BTCMInvoice, script []byte) acctSpend {
		t.Helper()
		height++
		return acctFundRecipient(t, f, invoice.Address, script, height, cold, peer, client)
	}
	fundA, fundB := newFund(from, script), newFund(from, script)
	host := planABTCHost{node: f.node, chain: chain, payer: newWallet(), from: from, to: to, funding: fundA, height: height}
	nextA := sdkPlanSpend(t, cold, snapshot, state, host, gasID, gasIndex, ga.available(), recovered.view)
	t.Log("rebuilt GAS rejected the old preparation at the same reference and paid with a fresh one")
	ck(sys.ResetIncome())
	host.funding = fundB
	nextB := sdkPlanSpend(t, cold, snapshot, state, host, deploy.TxID, am.receipts[0].note.AssetIndex, am.available(), recovered.view)
	broadcast(cold, nextA, nextB)
	mine(nextA, nextB)
	height++
	final, _ := liveStart(t, f, chain, gasID, t.TempDir())
	for _, c := range []*xap.IndexClient{client, peer, cold, final} {
		s := acctReady(t, f, c, 138)
		paidA, paidB := checkPayment(c, s, nextA, true), checkPayment(c, s, nextB, true)
		if paidA.Block != s.Head || paidB.Block != s.Head || paidA.Position >= paidB.Position ||
			new(big.Int).Sub(s.Fees, before.Fees).Cmp(acctGas(150)) != 0 || acctBalance(t, c, s, script, "gas").Spendable.Sign() != 0 {
			t.Fatal("incorrect second debits or fees")
		}
	}
	ck(sys.ResetIncome())
	empty := scanPayer(final)
	assertBalance(empty, gasID, 1, 2, acctGas(100), new(big.Int))
	assertBalance(empty, deploy.TxID, 1, 2, big.NewInt(100), new(big.Int))
	t.Log("single-address replay and fresh BTC inputs paid remaining GAS 40 and amber 75, both versions 2, five payments charged 150 GAS")

	// Scan independently from the other address. First count the later
	// GAS receipt only, then rebuild income after a successful debit.
	receive := func(c *xap.IndexClient) planScan {
		t.Helper()
		k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
		ck(err)
		defer k.Clear()
		reader, check := planHTTP(t, c, f.script)
		s := scanPlanPair(t, reader, to, k, sys, snapshot, prefix)
		check()
		return s
	}
	returnGas := func(c *xap.IndexClient, scan planScan, bal *planBalance, amount int64, btc acctSpend) m.RunPayment {
		t.Helper()
		k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
		ck(err)
		defer k.Clear()
		req := m.Request{Domain: domain, StateRef: scan.view.Ref, From: dest, To: owner, SenderView: to.View, RecipientView: from.View}
		index := bal.receipts[0].note.AssetIndex
		host := planABTCHost{node: f.node, chain: chain, payer: f.host, from: to, to: from, funding: btc, height: height}
		var payment planASpend
		if bal.debit.Version() == 0 {
			// Intentionally count only the later receipt in this control.
			p, err := sys.Pay(scan.view, req, bal.debit, k.ViewSecret, index, acctGas(amount))
			ck(err)
			ck(sys.Verify(scan.view, req, p))
			got, proof, tx := planACoreCheck(t, host, scan.view, p)
			if got != req || !reflect.DeepEqual(proof, p) {
				t.Fatal("changed return payment")
			}
			payment = planASpend{payment: p, tx: tx}
		} else {
			// Keep the later-only credential. Its full value was already
			// debited. The SDK must rebuild it when the earlier credit returns.
			if _, err := sys.Pay(scan.view, req, bal.debit, k.ViewSecret, index, acctGas(1)); err == nil || err.Error() != "insufficient authenticated income" {
				t.Fatalf("later receipt alone still spendable: %v", err)
			}
			state := restorePlanAccount(t, c, f.host, f.script, snapshot)
			if state.Balance(gasID).Cmp(acctGas(amount)) != 0 {
				t.Fatal("SDK lost a debit while restoring a missed receipt")
			}
			payment = sdkPlanSpend(t, c, snapshot, state, host, gasID, index, acctGas(amount), scan.view)
		}
		if _, err := sys.Pay(scan.view, req, bal.debit, k.ViewSecret, index, acctGas(amount+1)); err == nil || err.Error() != "insufficient authenticated income" {
			t.Fatalf("incorrect authenticated income less restored debits: %v", err)
		}
		submitter, check := planHTTP(t, c, nil, payment)
		height++
		event := sendAcct(t, f, submitter, payment.tx, height)
		check()
		checkAcctFee(t, event, acctGas(30), true)
		checkPlanEvent(t, event, gasID)
		if event.Result.Private == nil || event.Result.Private.Statement.Intent.Ref != indexapi.Hex(scan.view.Ref) {
			t.Fatal("missing accepted return payment")
		}
		return payment.payment
	}
	incoming := receive(final)
	if incoming.view.Ref != empty.view.Ref {
		t.Fatal("counterparties reconstructed different roots")
	}
	back := assertBalance(incoming, gasID, 2, 0, new(big.Int), acctGas(100))
	assertBalance(incoming, deploy.TxID, 2, 0, new(big.Int), big.NewInt(100))
	if back.receipts[0].note.Amount.Cmp(acctGas(60)) != 0 || back.receipts[1].note.Amount.Cmp(acctGas(40)) != 0 {
		t.Fatal("wrong GAS receipt order")
	}
	accumulate(incoming.view, dest, back.receipts[1:])
	btc := newFund(to, f.script)
	acctReady(t, f, final, int64(height))
	partial := returnGas(final, incoming, back, 40, btc)
	dir := t.TempDir()
	var output planOutput
	watch := *f
	watch.indexOutput = &output
	secondCold, stop := liveStart(t, &watch, chain, gasID, dir)
	rebuilt := receive(secondCold)
	back = assertBalance(rebuilt, gasID, 2, 1, acctGas(40), acctGas(60))
	// The issuer's native change from the public fee transfer at height
	// 131 is independent of both restored private payments.
	full := returnGas(secondCold, rebuilt, back, 60, spend)
	if full.NF == partial.NF {
		t.Fatal("rebuilding income reused the previous debit version")
	}
	ck(sys.ResetIncome())
	for _, c := range []*xap.IndexClient{client, peer, final, secondCold} {
		s := acctReady(t, f, c, 141)
		if new(big.Int).Sub(s.Fees, before.Fees).Cmp(acctGas(210)) != 0 {
			t.Fatal("wrong combined payment fees")
		}
	}
	active := scanPayer(client)
	returned := receive(secondCold)
	if active.view.Ref != returned.view.Ref {
		t.Fatal("final branch references differ")
	}
	assertBalance(active, gasID, 3, 2, acctGas(100), acctGas(100))
	assertBalance(active, deploy.TxID, 1, 2, big.NewInt(100), new(big.Int))
	assertBalance(returned, gasID, 2, 2, acctGas(100), new(big.Int))
	assertBalance(returned, deploy.TxID, 2, 0, new(big.Int), big.NewInt(100))
	t.Log("recipient spent the later 40, recovered debit version 1 after cold replay, rebuilt both credits and paid the remaining 60")
	stop()
	output.check(t, 2+6*2) // two conversions, two proofs per accepted SendM
	checkPlanStore(t, dir, client, acctReady(t, f, client, 141), script, active.view.Ref)
}
