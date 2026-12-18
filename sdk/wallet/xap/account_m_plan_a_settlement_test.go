//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && !xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Only this dedicated build submits compact payments. Core and all Indexers
// start with empty temporary stores. No wallet proving key leaves the test.
func TestAccountMPlanABTCSettlement(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	system := localIncomeSystem(t)
	conversion, err := m.NewSnapshotSystem(1)
	ck(err)
	snapshot, err := system.PlanConversions(conversion)
	ck(err)
	f, chain, client, peer, fund := setupAccountGas(t, snapshot.VerifierBytes())
	initial := acctReady(t, f, client, 115)
	gasID := initial.Rules.GasTxID
	domain, err := indexapi.ParseID(initial.Instance)
	ck(err)
	universe, _, words, importKeys := freshMAccounts(t)
	if chain.Universe != universe || initial.Rules.MProfile != snapshot.Profile() {
		t.Fatal("wrong Plan A instance")
	}
	payer, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
	ck(err)
	from, err := payer.BTCMInvoice(chain)
	ck(err)
	to, err := f.host.BTCMInvoice(chain)
	ck(err)
	script := acctScript(t, from.Address, net)
	ck(accountbtc.CheckInvoice(chain, script, from.View, from.Signature))
	ck(accountbtc.CheckInvoice(chain, f.script, to.View, to.Signature))
	owner, dest := sha256.Sum256(script), sha256.Sum256(f.script)
	bindings := m.RunBindings{owner: from.View, dest: to.View}
	base := acctReq(fund, accountbtc.Instruction{})
	req, err := client.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{
		Mode: account.ToM, DeployID: gasID, Amount: acctGas(100), Recipient: from,
		Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20),
	})
	ck(err)
	deposit, err := client.SignBTCAccount(ctx, f.host, net, chain, req)
	ck(err)
	income := sendAcct(t, f, client, deposit, 116)
	checkAcctFee(t, income, acctGas(20), true)
	if income.Result.Private == nil || income.Result.Private.Credit == nil {
		t.Fatal("missing conversion credit")
	}
	asset := acctAsset(t, peer, acctReady(t, f, peer, 116), "gas")
	book, err := m.NewSnapshotBook(chain, []account.Asset{asset})
	ck(err)
	id, err := indexapi.ParseID(asset.TxID)
	ck(err)
	capacity, err := asset.Terms.EffectiveSupply()
	ck(err)
	reg := m.NewIncRegistry()
	ck(reg.Add(m.AssetID{Instance: universe, Chain: uint16(chain.Chain), Deployment: id}, capacity))

	// Independently follow the finite confirmed prefix, including the
	// decreasing last observation. The high-water mark is 116+6.
	prefix := planAPrefix{hash: sha256.Sum256([]byte("activation parent"))}
	for i, tip := range []uint64{110, 111, 113, 112, 116, 115} {
		prefix, err = prefix.advance(planABlock{height: uint64(i + 1), parent: prefix.hash,
			hash: sha256.Sum256([]byte{byte(i + 1)}), btc: tip, eth: 2000})
		ck(err)
	}
	certify := func(b *m.RunLedger, point indexapi.Frontier, coverage planAPrefix) m.RunView {
		t.Helper()
		block, err := indexapi.ParseID(point.Hash)
		ck(err)
		height := uint64(point.Height)
		view, err := b.Certify(coverage.btcCoverage(height, height, block, block), reg.Snapshot())
		ck(err)
		return view
	}
	openDeposit := func(b *m.RunLedger, event indexapi.AccountEvent) m.Recovered {
		t.Helper()
		k := importKeys(words, 1)
		defer k.Clear()
		st := event.Result.Private.Statement
		note, err := snapshot.RecoverM(st, book, k.ViewSecret, true)
		ck(err)
		pos, err := b.Credit(owner, st.Intent.Delta)
		ck(err)
		if pos != 0 || note.AssetIndex != 0 || note.Amount.Cmp(acctGas(100)) != 0 {
			t.Fatal("unexpected confirmed deposit")
		}
		return note
	}
	ledger := &m.RunLedger{Domain: domain, Bindings: bindings}
	note := openDeposit(ledger, income)
	startView := certify(ledger, income.Block, prefix)
	syncStart := time.Now()
	ck(system.Accumulate(startView, owner, 0, note))
	t.Logf("confirmed deposit accumulation=%s", time.Since(syncStart))
	gas, err := client.SignBTCAccount(ctx, f.host, net, chain, acctReq(acctChange(t, f, deposit),
		oneTransfer("gas", acctGas(180).Int64(), acctGasPrec), []string{from.Address}))
	ck(err)
	checkAcctFee(t, sendAcct(t, f, client, gas, 117), acctGas(15), true)
	host := planABTCHost{node: f.node, chain: chain, payer: payer, from: from, to: to,
		funding: acctFundRecipient(t, f, from.Address, script, 118, client, peer), height: 118}

	request := func(view m.RunView) m.Request {
		return m.Request{Domain: domain, StateRef: view.Ref, From: owner, To: dest, SenderView: from.View, RecipientView: to.View}
	}
	type payFunc func(m.RunView, m.Request, m.RunDebit, [32]byte, int, *big.Int) (m.RunPayment, error)
	prove := func(pay payFunc, view m.RunView, d m.RunDebit, q int64) m.RunPayment {
		t.Helper()
		k := importKeys(words, 1)
		defer k.Clear()
		start := time.Now()
		p, err := pay(view, request(view), d, k.ViewSecret, 0, acctGas(q))
		ck(err)
		ck(system.Verify(view, request(view), p))
		t.Logf("payment=%d GAS debit version=%d proved and verified in %s", q, d.Version(), time.Since(start))
		return p
	}
	checkAt := func(c *xap.IndexClient, height, charged int64) indexapi.AccountStatus {
		t.Helper()
		s := acctReady(t, f, c, height)
		bal := acctBalance(t, c, s, script, "gas")
		if s.Instance != initial.Instance || new(big.Int).Sub(s.Fees, initial.Fees).Cmp(acctGas(35+30*charged)) != 0 ||
			bal.Spendable.Cmp(acctGas(180-30*charged)) != 0 || bal.Immature.Sign() != 0 {
			t.Fatalf("wrong fee pool or payer T balance at height %d with %d charged payments", height, charged)
		}
		return s
	}
	submit := func(view m.RunView, p m.RunPayment, prepared *xap.BTCAccountRequest, confirmed time.Time) indexapi.AccountEvent {
		t.Helper()
		var signer *xap.IndexClient
		var draft xap.BTCAccountRequest
		if prepared != nil {
			signer, draft = client, *prepared
		}
		actual, decoded, tx := planCoreOriginal(t, host, view, p, confirmed, signer, draft)
		if actual != request(view) || !reflect.DeepEqual(decoded, p) {
			t.Fatal("signed payment mismatch")
		}
		host.height++
		sent := time.Now()
		event := sendAcct(t, f, client, tx, host.height)
		indexed := time.Now()
		accepted := prepared != nil
		checkAcctFee(t, event, acctGas(30), accepted)
		effect := event.Result.Private
		if accepted {
			if effect == nil || effect.Debit == nil || effect.Credit == nil || effect.Debit.Ref != event.TxID || effect.Credit.Ref != event.TxID ||
				effect.Debit.View != from.View || effect.Credit.View != to.View || effect.Statement.Intent.Ref != indexapi.Hex(view.Ref) {
				t.Fatal("missing or mismatched accepted history")
			}
			got, err := m.PlanPayment(effect.Statement.Intent)
			ck(err)
			if !reflect.DeepEqual(got, decoded) {
				t.Fatal("indexed payment differs from signed payment")
			}
			t.Logf("h%d submission through local mining and indexing=%s confirmation to indexed=%s",
				host.height, indexed.Sub(sent), indexed.Sub(confirmed))
		} else if effect != nil || len(event.Result.Outcomes) != 1 || event.Result.Outcomes[0].Reason != "invalid M proof" {
			t.Fatal("expected fee only for failed M payment")
		}
		host.funding = acctChangeFor(t, script, tx)
		return event
	}
	// Both accepted payments use the online SDK, including recovery at
	// an earlier reference. Keep the invalid originals as offline controls.
	sendReady := func(view m.RunView, d m.RunDebit, q int64, withdrawn *m.RunView) (m.RunPayment, indexapi.AccountEvent) {
		t.Helper()
		start := time.Now()
		state, err := client.RestoreBTCMAt(ctx, payer, snapshot, indexapi.Hex(view.Ref))
		ck(err)
		if state.ProofRef() != indexapi.Hex(view.Ref) ||
			state.Balance(gasID).Cmp(new(big.Int).Sub(acctGas(100), d.Total())) != 0 {
			t.Fatal("SDK disagrees with the confirmed income or latest debit")
		}
		restored := time.Now()
		ck(state.PrepareIncome(ctx, account.SendM, gasID))
		confirmed := time.Now()
		host.payer, err = xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
		ck(err)
		funding := acctReq(host.funding, accountbtc.Instruction{})
		r := xap.BTCMRequest{Mode: account.SendM, Source: state, DeployID: gasID, Amount: acctGas(q), Recipient: to,
			Funding: funding.Funding, Budget: funding.Budget, GasFee: acctGas(30)}
		draft, err := client.PrepareBTCM(ctx, host.payer, snapshot, r)
		ck(err)
		p, err := m.PlanPayment(*draft.Instruction.Private)
		ck(err)
		ck(system.Verify(view, request(view), p))
		t.Logf("SDK restore=%s preparation=%s HD import through verified draft=%s", restored.Sub(start),
			confirmed.Sub(restored), time.Since(confirmed))
		event := submit(view, p, &draft, confirmed)
		if _, err := client.PrepareBTCM(ctx, host.payer, snapshot, r); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("the SDK reused a consumed preparation: %v", err)
		}
		if withdrawn != nil {
			if system.Verify(*withdrawn, request(*withdrawn), p) == nil {
				t.Fatal("a fresh payment also verified at the withdrawn reference")
			}
			if bad, err := client.RestoreBTCMAt(ctx, payer, snapshot, indexapi.Hex(withdrawn.Ref)); bad != nil || !errors.Is(err, indexapi.ErrNotFound) {
				t.Fatalf("SDK reused a withdrawn payment reference: %v", err)
			}
		}
		return p, event
	}
	checkAt(client, 118, 0)
	bad := prove(system.Pay, startView, m.RunDebit{}, 60)
	bad.Fold[len(bad.Fold)-1] ^= 1
	if system.Verify(startView, request(startView), bad) == nil {
		t.Fatal("unexpected valid negative fixture")
	}
	invalid := submit(startView, bad, nil, time.Time{})
	checkAt(peer, 119, 1)
	// Compare two valid drafts using exactly the same reference, invoice,
	// amount, funding and debit version. Only the prepared one is submitted.
	t.Log("on-demand control, preflight only")
	confirmed := time.Now()
	control := prove(system.Pay, startView, m.RunDebit{}, 60)
	actual, decoded, controlTx := planACoreTimed(t, host, startView, control, confirmed)
	if actual != request(startView) || !reflect.DeepEqual(decoded, control) {
		t.Fatal("signed control mismatch")
	}
	first, original := sendReady(startView, m.RunDebit{}, 60, nil)
	if first.NF != control.NF || first.Seal == control.Seal || first.Seal == bad.Seal ||
		original.TxID == controlTx.HostTxID() || f.node.inMempool(t, ctx, controlTx.HostTxID()) {
		t.Fatal("unexpected control submission, debit marker or shared terminal commitment")
	}
	checkAt(peer, 120, 2)

	restore := func(b *m.RunLedger, d m.RunDebit, view m.RunView, p m.RunPayment) m.RunDebit {
		t.Helper()
		req := request(view)
		pos, credit, err := b.Apply(system, req, p)
		ck(err)
		if pos != d.Version() || credit != pos+1 {
			t.Fatal("noncanonical debit or credit position")
		}
		k := importKeys(words, 1)
		defer k.Clear()
		d, err = d.Restore(view, req, p, k.ViewSecret, pos)
		ck(err)
		return d
	}
	debit := restore(ledger, m.RunDebit{}, startView, first)
	orphan := certify(ledger, original.Block, prefix)
	oldPay := prove(system.Pay, orphan, debit, 40)

	// Replace the block by an empty sibling. Both live ledgers must undo
	// the marker, the income, the debit, the certificate and the fee.
	f.node.call(t, ctx, "", "invalidateblock", []any{original.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	for _, c := range []*xap.IndexClient{client, peer} {
		s := checkAt(c, 120, 1)
		_, err = c.AccountRead(ctx, indexapi.AccountTxPath, indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, TxID: original.TxID})
		if !errors.Is(err, indexapi.ErrNotFound) || s.Head == original.Block {
			t.Fatal("orphaned action survived rewind")
		}
	}
	ck(ledger.Rewind(startView.Ref))
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{original.TxID}}, nil)
	host.height++
	live := checkAt(client, 121, 2)
	moved := acctTx(t, client, live, original.TxID)
	checkAcctFee(t, moved, acctGas(30), true)
	if moved.Block != live.Head || !reflect.DeepEqual(moved.Result, original.Result) {
		t.Fatal("re-inclusion did not restore exactly one payment")
	}
	debit = restore(ledger, m.RunDebit{}, startView, first)
	current := certify(ledger, moved.Block, prefix)
	if current.Ref == orphan.Ref || debit.Total().Cmp(acctGas(60)) != 0 {
		t.Fatal("branch or debit mismatch")
	}
	stale := submit(orphan, oldPay, nil, time.Time{})
	checkAt(peer, 122, 3)
	// A different wallet fixture with one additional confirmed S block
	// can prove this payment. Our Indexers still have E=122.
	edgeHash, err := indexapi.ParseID(stale.Block.Hash)
	ck(err)
	if _, err = ledger.Certify(prefix.btcCoverage(122, 122, edgeHash, edgeHash), reg.Snapshot()); err == nil {
		t.Fatal("the fixture certified H = E")
	}
	ahead, err := prefix.advance(planABlock{height: prefix.height + 1, parent: prefix.hash,
		hash: sha256.Sum256([]byte("later coverage")), btc: 117, eth: 2000})
	ck(err)
	edge := certify(ledger, stale.Block, ahead)
	// Keep the direct one-use check independent of SDK draft handling.
	// The same amount and debit version cannot move a preparation to
	// the withdrawn block. A refused mismatch must leave it usable.
	pay, err := system.PrepareIncome(edge, owner, 0)
	ck(err)
	reject := func(v m.RunView) {
		t.Helper()
		k := importKeys(words, 1)
		defer k.Clear()
		if _, err := pay(v, request(v), debit, k.ViewSecret, 0, acctGas(40)); err == nil {
			t.Fatal("prepared income reused or applied to a different reference")
		}
	}
	reject(orphan)
	early := prove(pay, edge, debit, 40)
	reject(edge)
	uncovered := submit(edge, early, nil, time.Time{})
	ck(ledger.Rewind(current.Ref))
	checkAt(peer, 123, 4)
	last, second := sendReady(current, debit, 40, &orphan)
	if first.NF == last.NF || last.NF != oldPay.NF || last.NF != early.NF ||
		last.Seal == oldPay.Seal || last.Seal == early.Seal || last.Seal == first.Seal {
		t.Fatal("wrong independent debit progression")
	}
	checkAt(peer, 124, 5)

	// Start with an empty database, then reopen it before paying again.
	// A new Bitcoin input carries the first valid proof and marker.
	dir := t.TempDir()
	cold, stop := liveStart(t, f, chain, gasID, dir)
	coldHead := checkAt(cold, 124, 5)
	if !reflect.DeepEqual(acctTx(t, cold, coldHead, second.TxID), second) {
		t.Fatal("cold settlement differs")
	}
	stop()
	reopened, _ := liveStart(t, f, chain, gasID, dir)
	checkAt(reopened, 124, 5)
	// E is still 122. The h124 credit is visible but cannot increase
	// spendable funds. The matching debit must block reuse of the old root.
	credited, err := reopened.RestoreBTCM(ctx, f.host, snapshot)
	ck(err)
	usable, err := credited.Spendable(gasID)
	ck(err)
	if credited.Balance(gasID).Cmp(acctGas(100)) != 0 || usable.Cmp(acctGas(60)) != 0 {
		t.Fatal("uncovered income changed the spendable amount")
	}
	debited, err := reopened.RestoreBTCM(ctx, payer, snapshot)
	ck(err)
	if debited.State().Ref != second.TxID || debited.Balance(gasID).Sign() != 0 {
		t.Fatal("missing live debit at the certified boundary")
	}
	if q, err := debited.Spendable(gasID); q != nil || !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("uncovered debit returned a spendable amount: %v", err)
	}
	if err := debited.PrepareIncome(ctx, account.SendM, gasID); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("uncovered debit did not stop preparation: %v", err)
	}
	repeated := submit(startView, first, nil, time.Time{})
	if repeated.TxID == moved.TxID {
		t.Fatal("expected a distinct host transaction")
	}
	ck(system.ResetIncome())
	final, _ := liveStart(t, f, chain, gasID, t.TempDir())
	want := []indexapi.AccountEvent{income, invalid, moved, stale, uncovered, second, repeated}
	for _, c := range []*xap.IndexClient{client, peer, reopened, final} {
		s := checkAt(c, 125, 6)
		q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: hex.EncodeToString(script), Limit: 2}
		var history []indexapi.AccountEvent
		for {
			page, err := c.AccountRead(ctx, indexapi.AccountHistoryPath, q)
			ck(err)
			for _, e := range page.Events {
				if e.TxID != gas.HostTxID() {
					history = append(history, e)
				}
			}
			if page.Next == "" {
				break
			}
			if page.Next == q.After || len(history) > len(want) {
				t.Fatal("non-advancing account history")
			}
			q.After = page.Next
		}
		if !reflect.DeepEqual(history, want) {
			t.Fatalf("inconsistent accepted or fee-only history, got %d events", len(history))
		}
		rebuilt := &m.RunLedger{Domain: domain, Bindings: bindings}
		openDeposit(rebuilt, history[0])
		view := certify(rebuilt, history[0].Block, prefix)
		d := m.RunDebit{}
		total := new(big.Int)
		recipient, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
		ck(err)
		for _, e := range history[1:] {
			if !e.Result.Accepted() {
				continue
			}
			intent := e.Result.Private.Statement.Intent
			if intent.Ref != indexapi.Hex(view.Ref) {
				t.Fatal("cold replay reference differs")
			}
			p, err := m.PlanPayment(intent)
			ck(err)
			d = restore(rebuilt, d, view, p)
			got, err := view.Open(request(view), p, recipient.ViewSecret, true)
			ck(err)
			if got.AssetIndex != 0 || got.Amount.Cmp(acctGas([]int64{60, 40}[d.Version()-1])) != 0 {
				t.Fatal("wrong incoming note")
			}
			total.Add(total, got.Amount)
			if e.Block.Height == 121 {
				view = certify(rebuilt, e.Block, prefix)
			}
		}
		recipient.Clear()
		if d.Version() != 2 || d.Total().Cmp(acctGas(100)) != 0 || total.Cmp(acctGas(100)) != 0 {
			t.Fatal("reimported histories disagree")
		}
	}
	t.Log("h116 T to M 100, h120 rewound, h121 and h124 accepted 60+40, h119/122/123/125 fee only for invalid proof, orphan, H=E, reused NF")
	t.Log("two live Indexers, reopened and empty-store replay agree on 215 GAS fees, sender debit version 2 and recipient total 100 GAS")
}
