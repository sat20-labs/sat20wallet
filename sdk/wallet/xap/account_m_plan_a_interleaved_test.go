//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"math/big"
	"reflect"
	"slices"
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

// A and C are two known, independently keyed subaccounts of one wallet.
// B belongs to another wallet. Through h126 all private events involve
// A or C. The independent replay also covers actions neither can observe.
func TestAccountMPlanABTCInterleaved(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	prefix := planLongPrefix(t)
	sys := localIncomeSystem(t)
	conversion, err := m.NewSnapshotSystem(1)
	ck(err)
	snapshot, err := sys.PlanConversions(conversion)
	ck(err)
	f, chain, client, peer, spend := setupAccountGas(t, snapshot.VerifierBytes())
	start := acctReady(t, f, client, 115)
	gasID := start.Rules.GasTxID
	domain, err := indexapi.ParseID(start.Instance)
	ck(err)
	universe, _, words, importKeys := freshMAccounts(t)
	const (
		b = iota
		a
		c
	)
	wallet := func(id int) *xap.HostWallet {
		t.Helper()
		if id == b {
			return f.host
		}
		w, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), uint32(id))
		ck(err)
		return w
	}
	keys := func(id int) *xap.PersonalKeys {
		t.Helper()
		if id != b {
			return importKeys(words, uint32(id))
		}
		k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
		ck(err)
		return k
	}
	var invoice [3]xap.BTCMInvoice
	var script [3][]byte
	for id := range invoice {
		invoice[id], err = wallet(id).BTCMInvoice(chain)
		ck(err)
		script[id] = acctScript(t, invoice[id].Address, net)
		ck(accountbtc.CheckInvoice(chain, script[id], invoice[id].View, invoice[id].Signature))
	}
	// Independent test oracle only. Neither the address scanner nor
	// the separate cold replay receives this wallet's transaction list.
	trees := m.NewPlanTrees()
	gas := acctAsset(t, client, start, "gas")
	ck(trees.Register(chain, gas))
	var expected [32]byte
	certified := make(map[[32]byte]bool)
	height := 115
	funds := [3]acctSpend{b: spend}
	certify := func(point indexapi.Frontier) {
		t.Helper()
		block, err := indexapi.ParseID(point.Hash)
		ck(err)
		h := uint64(point.Height)
		expected, _, err = trees.Certify(domain, prefix.btcCoverage(h, h, block, block))
		ck(err)
		certified[expected] = true
	}
	post := func(id int, tx *xap.SignedBTCAccount, fee int64) indexapi.AccountEvent {
		t.Helper()
		height++
		e := sendAcct(t, f, client, tx, height)
		checkAcctFee(t, e, acctGas(fee), true)
		funds[id] = acctChangeFor(t, script[id], tx)
		if e.Result.Private != nil {
			ck(trees.Record(domain, e.Result.Private))
			certify(e.Block)
		}
		return e
	}
	for _, id := range []int{a, c} {
		q := int64(30)
		if id == a {
			q = 60
		}
		r := acctReq(funds[b], oneTransfer("gas", acctGas(q).Int64(), acctGasPrec), []string{invoice[id].Address})
		tx, err := client.SignBTCAccount(ctx, f.host, net, chain, r)
		ck(err)
		post(b, tx, 15)
	}
	for _, id := range []int{a, c} {
		height++
		funds[id] = acctFundRecipient(t, f, invoice[id].Address, script[id], height, client, peer)
	}
	deposit := func(to int, amount int64) {
		t.Helper()
		req := acctReq(funds[b], accountbtc.Instruction{})
		r, err := client.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{Mode: account.ToM,
			DeployID: gasID, Amount: acctGas(amount), Recipient: invoice[to], Funding: req.Funding, Budget: req.Budget, GasFee: acctGas(20)})
		ck(err)
		tx, err := client.SignBTCAccount(ctx, f.host, net, chain, r)
		ck(err)
		if post(b, tx, 20).Result.Private == nil {
			t.Fatal("missing conversion credit")
		}
	}
	deposit(a, 100)
	scan := func(node *xap.IndexClient, id int, other *xap.BTCMInvoice) planScan {
		t.Helper()
		acctReady(t, f, node, int64(height))
		k := keys(id)
		defer k.Clear()
		return scanPlanScope(t, node, invoice[id], k, sys, snapshot, prefix, 1, other)
	}
	// Only the test control reads the independent Indexer's closed DB.
	// The client below reads one address on one live endpoint.
	dir := t.TempDir()
	audit := func() planRefPoints {
		t.Helper()
		node, stop := liveStart(t, f, chain, gasID, dir)
		s := acctReady(t, f, node, int64(height))
		stop()
		return auditPlanActions(t, f, dir, s)
	}
	recoverAt := func(node *xap.IndexClient, id int, facts *planRefPoints, want error) planScan {
		t.Helper()
		acctReady(t, f, node, int64(height))
		reader, finish := planHTTP(t, node, script[id])
		k := keys(id)
		defer k.Clear()
		got, err := readPlanScope(t, reader, invoice[id], k, sys, snapshot, prefix, 1, nil, facts)
		finish()
		if !errors.Is(err, want) || want != nil && !reflect.DeepEqual(got, planScan{}) {
			t.Fatalf("h%d recovery returned %v, expected %v with no partial result on error", height, err, want)
		}
		return got
	}
	check := func(s planScan, available, paid int64, version uint64, positions ...uint64) *planBalance {
		t.Helper()
		bal := s.byDeployment[gasID]
		if s.view.Ref != expected || bal == nil || len(s.byDeployment) != 1 || len(bal.receipts) != len(positions) ||
			bal.debit.Version() != version || bal.debit.Total().Cmp(acctGas(paid)) != 0 || bal.available().Cmp(acctGas(available)) != 0 {
			t.Fatalf("h%d wrong reference, recovered balance or debit version", height)
		}
		for j, pos := range positions {
			if bal.receipts[j].position != pos || bal.receipts[j].note.AssetIndex != 0 {
				t.Fatal("wrong global income position or asset")
			}
		}
		return bal
	}
	send := func(s planScan, from, to int, amount int64, prior *xap.BTCMAccount) indexapi.AccountEvent {
		t.Helper()
		if !certified[s.view.Ref] {
			t.Fatal("refusing to prepare against an incomplete history")
		}
		bal := s.byDeployment[gasID]
		req := m.Request{Domain: domain, StateRef: s.view.Ref, From: sha256.Sum256(script[from]), To: sha256.Sum256(script[to]),
			SenderView: invoice[from].View, RecipientView: invoice[to].View}
		payer := wallet(from)
		if prior == nil {
			prior = restorePlanAccount(t, client, payer, script[from], snapshot)
		}
		if prior.Balance(gasID).Cmp(bal.available()) != 0 {
			t.Fatal("independent history and the SDK disagree on the debit balance")
		}
		ck(prior.PrepareIncome(ctx, account.SendM, gasID))
		k := keys(from)
		defer k.Clear()
		over := new(big.Int).Add(bal.available(), big.NewInt(1))
		if _, err := sys.Pay(s.view, req, bal.debit, k.ViewSecret, 0, over); err == nil || err.Error() != "insufficient authenticated income" {
			t.Fatalf("expected rejection of an extra minimal unit, got %v", err)
		}
		confirmed := time.Now()
		base := acctReq(funds[from], accountbtc.Instruction{})
		draft, err := client.PrepareBTCM(ctx, payer, snapshot, xap.BTCMRequest{
			Source: prior, Mode: account.SendM, DeployID: gasID, Amount: acctGas(amount), Recipient: invoice[to],
			Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(30)})
		ck(err)
		p, err := m.PlanPayment(*draft.Instruction.Private)
		ck(err)
		ck(sys.Verify(s.view, req, p))
		host := planABTCHost{node: f.node, chain: chain, payer: payer, from: invoice[from], to: invoice[to],
			funding: funds[from], height: height}
		got, decoded, signed := planCoreOriginal(t, host, s.view, p, confirmed, client, draft)
		if got != req || !reflect.DeepEqual(decoded, p) {
			t.Fatal("signed different payment")
		}
		e := post(from, signed, 30)
		checkPlanEvent(t, e, gasID)
		intent := e.Result.Private.Statement.Intent
		actual, err := m.PlanPayment(intent)
		ck(err)
		if !reflect.DeepEqual(actual, p) || intent.Ref != indexapi.Hex(s.view.Ref) {
			t.Fatal("unexpected accepted proof or reference")
		}
		return e
	}

	first := scan(client, a, nil)
	check(first, 100, 0, 0, 0)
	send(first, a, b, 60, nil)
	incoming := scan(peer, b, nil)
	check(incoming, 60, 0, 0, 1)
	send(incoming, b, c, 25, nil)
	// Nothing in A's own history changed at h122. Even the correct
	// balance and last binding do not establish the global block-end root.
	partial := scan(client, a, nil)
	full := scan(peer, a, &invoice[c])
	known := check(full, 40, 60, 1, 0)
	if certified[partial.view.Ref] || !reflect.DeepEqual(partial.byDeployment[gasID], known) {
		t.Fatal("expected identical personal state but a different global reference")
	}
	at122 := audit()
	check(recoverAt(client, a, &at122, nil), 40, 60, 1, 0)
	// Omitting the last (unrelated) transfer leaves A's amounts correct.
	// The check against the independently certified tip must still fail.
	without := *at122.audit
	without.order = without.order[:len(without.order)-1]
	missing := at122
	missing.audit = &without
	recoverAt(client, a, &missing, errPlanRows)
	t.Log("h122 A recovered 40 and version 1, missing B to C rejected against the certified tip")
	other := scan(client, b, nil)
	check(other, 35, 25, 1, 1)
	next := send(other, b, a, 10, nil)
	if next.Result.Private.Statement.Intent.Ref != indexapi.Hex(full.view.Ref) {
		t.Fatal("the next confirmed debit did not use the complete h122 reference")
	}
	issuer := scan(peer, b, nil)
	balanceB := check(issuer, 25, 35, 2, 1)
	ck(sys.ResetIncome())
	cold, _ := liveStart(t, f, chain, gasID, t.TempDir())
	started := time.Now()
	restored := scan(cold, a, &invoice[c])
	check(restored, 50, 60, 1, 0, 3)
	t.Logf("h123 cold address scan A=%s, restored 50, paid 60, version 1", time.Since(started))
	recoverAt(cold, a, nil, errPlanRefMissing)
	at123 := audit()
	independent := recoverAt(cold, a, &at123, nil)
	check(independent, 50, 60, 1, 0, 3)
	if !reflect.DeepEqual(independent.byDeployment, restored.byDeployment) {
		t.Fatal("A's openings differ between the two recovery paths")
	}
	// Keep the latest event and the correct full replay. The earlier
	// receipt and debit must each be present in the actual address feed.
	owner := hex.EncodeToString(script[a])
	page, err := cold.AccountRead(ctx, indexapi.AccountHistoryPath, indexapi.AccountQuery{
		HostQuery: at123.host, Head: at123.head, Owner: owner, Limit: indexapi.MaxItems})
	ck(err)
	var skipped int
	for j, e := range page.Events {
		if e.Result.Private == nil || e.Block == at123.head {
			continue
		}
		cut := slices.Delete(slices.Clone(page.Events), j, j+1)
		if rows, err := at123.audit.reconcile(owner, cut); !errors.Is(err, errPlanRows) || rows != nil {
			t.Fatal("a missing local receipt or debit was silently replaced")
		}
		skipped++
	}
	if page.Next != "" || skipped != 2 {
		t.Fatal("expected the earlier A receipt and debit")
	}
	send(independent, a, c, 50, nil)

	ck(sys.ResetIncome())
	replay, _ := liveStart(t, f, chain, gasID, t.TempDir())
	started = time.Now()
	received := scan(replay, c, &invoice[a])
	check(received, 75, 0, 0, 2, 4)
	t.Logf("h124 cold address scan C=%s, deduplicated A to C, restored 75 at positions 2 and 4", time.Since(started))
	recoverAt(replay, c, nil, errPlanRefMissing)
	at124 := audit()
	single := recoverAt(replay, c, &at124, nil)
	check(single, 75, 0, 0, 2, 4)
	if !reflect.DeepEqual(single.byDeployment, received.byDeployment) {
		t.Fatal("C's openings differ between the two recovery paths")
	}
	send(single, c, a, 75, nil)
	ck(sys.ResetIncome())

	// B has no visibility of the two intervening A/C transfers. Recover
	// the last local block from B's own pages, with no supplied height.
	// The test oracle must confirm this specific prefix before spending.
	old := scan(replay, b, nil)
	if certified[old.view.Ref] || old.lastOwned.Ref != issuer.view.Ref || !reflect.DeepEqual(old.byDeployment[gasID], balanceB) {
		t.Fatal("expected h123 to remain reconstructible and the current root to be incomplete for B")
	}
	old.view = old.lastOwned
	issuerAccount := restorePlanAt(t, replay, wallet(b), script[b], snapshot, old.view.Ref)
	if send(old, b, a, 25, issuerAccount).Result.Private.Statement.Intent.Ref != indexapi.Hex(issuer.view.Ref) {
		t.Fatal("B did not use the recovered historical reference")
	}
	t.Log("h126 B used its recovered h123 reference after two unrelated payments and paid the remaining 25")
	ck(sys.ResetIncome())
	if height != 126 || trees.Income.Next != 7 || trees.Debits.Next != 6 {
		t.Fatal("unexpected final history sizes")
	}
	for _, node := range []*xap.IndexClient{client, peer, cold, replay} {
		status := acctReady(t, f, node, int64(height))
		lastA := check(scan(node, a, &invoice[c]), 100, 110, 2, 0, 3, 5, 6)
		lastC := check(scan(node, c, &invoice[a]), 0, 75, 1, 2, 4)
		// B's local amounts and version are recoverable, but its current
		// global tree (including its last debit position) is incomplete.
		partialB := scan(node, b, nil)
		lastB := partialB.byDeployment[gasID]
		if certified[partialB.view.Ref] || lastB == nil || len(lastB.receipts) != 1 ||
			lastB.available().Sign() != 0 || lastB.debit.Total().Cmp(acctGas(60)) != 0 || lastB.debit.Version() != 3 {
			t.Fatal("wrong B balance, version or history coverage")
		}
		total := new(big.Int).Set(status.Fees)
		for id, private := range []*planBalance{lastB, lastA, lastC} {
			public := acctBalance(t, node, status, script[id], "gas")
			total.Add(total, public.Spendable).Add(total, public.Immature).Add(total, private.available())
		}
		issued := acctAsset(t, node, status, "gas").Issued
		if new(big.Int).Sub(status.Fees, start.Fees).Cmp(acctGas(230)) != 0 ||
			total.Cmp(issued) != 0 || issued.Cmp(gas.Issued) != 0 {
			t.Fatal("wrong fee pool or supply after interleaved payments")
		}
	}
	t.Log("h126 four Indexers agree, A=100 B=0 C=0, seven credits, six debits, fees=230 GAS and supply conserved")

	// B's last debit follows two payments between A and C. Reuse the
	// actual debit after another deposit, with an empty block as the tip.
	deposit(b, 11)
	height++
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	empty := acctReady(t, f, client, int64(height))
	certify(empty.Head)
	baseTrees, emptyRef := trees, expected
	at128 := audit()
	onlyB := scan(cold, b, nil).byDeployment[gasID]
	repaired := recoverAt(cold, b, &at128, nil)
	current := check(repaired, 11, 60, 3, 1, 7)
	if onlyB == nil || len(onlyB.receipts) != 2 || onlyB.available().Cmp(current.available()) != 0 ||
		onlyB.debit.Version() != 3 || onlyB.debit.Total().Cmp(current.debit.Total()) != 0 ||
		onlyB.debit == current.debit || onlyB.receipts[1].position == current.receipts[1].position {
		t.Fatal("expected equal B amounts but different positions after two missing payments")
	}
	eligible, err := current.forProof()
	ck(err)
	src := sha256.Sum256(script[b])
	for _, item := range eligible {
		ck(sys.Accumulate(repaired.view, src, item.position, item.note))
	}
	k := keys(b)
	intent := m.Request{Domain: domain, StateRef: repaired.view.Ref, From: src, To: sha256.Sum256(script[a]),
		SenderView: invoice[b].View, RecipientView: invoice[a].View}
	_, err = sys.Pay(repaired.view, intent, onlyB.debit, k.ViewSecret, 0, acctGas(11))
	k.Clear()
	if err == nil || err.Error() != "unconfirmed debit state" {
		t.Fatalf("the address-only debit position must fail against the real root: %v", err)
	}
	t.Logf("h128 B has 11, paid 60, version 3, deposit position %d corrected to %d and old debit path rejected",
		onlyB.receipts[1].position, current.receipts[1].position)
	paid := send(repaired, b, a, 11, nil)
	paidRef := expected
	recoverAt(peer, b, nil, errPlanRefMissing)
	at129 := audit()
	check(recoverAt(peer, b, &at129, nil), 0, 71, 4, 1, 7)
	if at129.points[indexapi.Hex(emptyRef)] != empty.Head || paid.Result.Private.Statement.Intent.Ref != indexapi.Hex(emptyRef) {
		t.Fatal("payment did not use the independently recovered empty block")
	}
	noPoint := at129
	noPoint.points = maps.Clone(at129.points)
	delete(noPoint.points, indexapi.Hex(emptyRef))
	recoverAt(peer, b, &noPoint, errPlanRefMissing)

	// Change only the referenced block and its successor. The same
	// original now pays the fee but cannot advance B's debit or marker.
	f.node.call(t, ctx, "", "invalidateblock", []any{empty.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{invoice[a].Address, []string{}}, nil)
	if acctReady(t, f, client, 128).Head == empty.Head {
		t.Fatal("empty branch did not change")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{paid.TxID}}, nil)
	replaced := acctReady(t, f, client, 129)
	stale := acctTx(t, client, replaced, paid.TxID)
	checkAcctFee(t, stale, acctGas(30), false)
	checkPlanEvent(t, stale, gasID)
	if stale.Block == paid.Block || stale.Result.Outcomes[0].Reason != "invalid M proof" ||
		new(big.Int).Sub(replaced.Fees, start.Fees).Cmp(acctGas(280)) != 0 {
		t.Fatal("wrong orphaned reference result or fee")
	}
	trees = baseTrees
	delete(certified, emptyRef)
	delete(certified, paidRef)
	certify(replaced.Head)
	k = keys(b)
	invalid, err := readPlanScope(t, client, invoice[b], k, sys, snapshot, prefix, 1, nil, &at129)
	k.Clear()
	if !errors.Is(err, indexapi.ErrChanged) || !reflect.DeepEqual(invalid, planScan{}) {
		t.Fatal("the previous branch's replay returned a partial wallet")
	}
	branch := audit()
	for _, ref := range [][32]byte{emptyRef, paidRef} {
		if _, found := branch.points[indexapi.Hex(ref)]; found {
			t.Fatal("replacement replay retained a withdrawn certificate")
		}
	}
	resumed := recoverAt(replay, b, &branch, nil)
	check(resumed, 11, 60, 3, 1, 7)
	again := send(resumed, b, a, 11, nil)
	oldPayment, err := m.PlanPayment(paid.Result.Private.Statement.Intent)
	ck(err)
	newPayment, err := m.PlanPayment(again.Result.Private.Statement.Intent)
	ck(err)
	if oldPayment.NF != newPayment.NF || oldPayment.Seal == newPayment.Seal {
		t.Fatal("the reverted debit version or one-time commitment was not restored correctly")
	}
	ck(sys.ResetIncome())
	dir = t.TempDir()
	final := audit()
	if height != 130 || trees.Income.Next != 9 || trees.Debits.Next != 7 {
		t.Fatal("wrong history after replacement and re-payment")
	}
	for _, node := range []*xap.IndexClient{client, peer, cold, replay} {
		s := acctReady(t, f, node, 130)
		if !reflect.DeepEqual(acctTx(t, node, s, paid.TxID), stale) ||
			!reflect.DeepEqual(acctTx(t, node, s, again.TxID), again) {
			t.Fatal("replay differs from the original results")
		}
		left := check(recoverAt(node, a, &final, nil), 111, 110, 2, 0, 3, 5, 6, 8)
		middle := check(recoverAt(node, b, &final, nil), 0, 71, 4, 1, 7)
		right := check(recoverAt(node, c, &final, nil), 0, 75, 1, 2, 4)
		total := new(big.Int).Set(s.Fees)
		for id, value := range []*planBalance{middle, left, right} {
			fromSDK := restorePlanAccount(t, node, wallet(id), script[id], snapshot)
			if fromSDK.Balance(gasID).Cmp(value.available()) != 0 {
				t.Fatal("single endpoint did not recover the interleaved payment history")
			}
			public := acctBalance(t, node, s, script[id], "gas")
			total.Add(total, public.Spendable).Add(total, public.Immature).Add(total, value.available())
		}
		if new(big.Int).Sub(s.Fees, start.Fees).Cmp(acctGas(310)) != 0 || total.Cmp(gas.Issued) != 0 {
			t.Fatal("fees or supply diverged after closing the address gaps")
		}
	}
	t.Log("h130 single-address imports plus independent replay agree on four Indexers, A=111 B=0 C=0, fees=310 GAS")
}
