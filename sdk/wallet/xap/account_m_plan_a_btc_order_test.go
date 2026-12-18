//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"bytes"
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
	"github.com/sat20-labs/xap-indexer/indexer"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Whitepaper §4.2. Both signed originals predate a credit of the same
// asset. Neither a receipt nor cancellation of a block can consume a debit.
func TestAccountMPlanABTCOrder(t *testing.T) {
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
	initial := acctReady(t, f, client, 115)
	gasID := initial.Rules.GasTxID
	prefix := planLongPrefix(t)
	universe, _, words, importKeys := freshMAccounts(t)
	wallet := func() *xap.HostWallet {
		t.Helper()
		w, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
		ck(err)
		return w
	}
	from, err := wallet().BTCMInvoice(chain)
	ck(err)
	to, err := f.host.BTCMInvoice(chain)
	ck(err)
	script := acctScript(t, from.Address, net)
	owner, dest := sha256.Sum256(script), sha256.Sum256(f.script)
	req := func(v m.RunView) m.Request {
		return m.Request{Domain: v.Domain, StateRef: v.Ref, From: owner, To: dest, SenderView: from.View, RecipientView: to.View}
	}
	height := 115
	issue := func(r xap.BTCAccountRequest) {
		t.Helper()
		tx, err := client.SignBTCAccount(ctx, f.host, net, chain, r)
		ck(err)
		height++
		checkAcctFee(t, sendAcct(t, f, client, tx, height), r.Instruction.GasFee, true)
		spend = acctChange(t, f, tx)
	}
	issue(acctReq(spend, oneTransfer("gas", acctGas(120).Int64(), acctGasPrec), []string{from.Address}))
	var funds [4]acctSpend
	for j := range funds {
		height++
		funds[j] = acctFundRecipient(t, f, from.Address, script, height, client, peer)
	}
	deposit := func(q int64) {
		t.Helper()
		base := acctReq(spend, accountbtc.Instruction{})
		r, err := client.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{
			Mode: account.ToM, DeployID: gasID, Amount: acctGas(q), Recipient: from,
			Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20),
		})
		ck(err)
		issue(r)
	}
	scan := func(c *xap.IndexClient, income, debit int64, version uint64) (m.RunView, *planBalance) {
		t.Helper()
		acctReady(t, f, c, int64(height))
		k := importKeys(words, 1)
		defer k.Clear()
		s := scanPlanPair(t, c, from, k, sys, snapshot, prefix)
		a := s.byDeployment[gasID]
		if a == nil || len(s.byDeployment) != 1 || a.debit.Version() != version ||
			a.debit.Total().Cmp(acctGas(debit)) != 0 || a.available().Cmp(acctGas(income-debit)) != 0 ||
			len(a.receipts) != 1 && len(a.receipts) != 2 {
			t.Fatalf("h%d wrong restored income, debit or version", height)
		}
		for j, r := range a.receipts {
			if r.position != uint64(j) || r.note.Amount.Cmp(acctGas([...]int64{100, 7}[j])) != 0 {
				t.Fatal("wrong conversion order")
			}
		}
		t.Logf("h%d recovered income=%d debit=%d version=%d available=%d", height, income, debit, version, income-debit)
		return s.view, a
	}
	reject := func(v m.RunView, d m.RunDebit, q int64) {
		t.Helper()
		k := importKeys(words, 1)
		defer k.Clear()
		if _, err := sys.Pay(v, req(v), d, k.ViewSecret, 0, acctGas(q)); err == nil || err.Error() != "insufficient authenticated income" {
			t.Fatalf("expected insufficient proved income for %d GAS, got %v", q, err)
		}
	}
	sign := func(c *xap.IndexClient, src *xap.BTCMAccount, v m.RunView, q int64, input acctSpend) planASpend {
		t.Helper()
		h := planABTCHost{node: f.node, chain: chain, payer: wallet(), from: from, to: to, funding: input, height: height}
		return sdkPlanSpend(t, c, snapshot, src, h, gasID, 0, acctGas(q), v)
	}
	// Keep a prover-level control for the one payment that deliberately
	// uses only the first 100 even though a further 7 are now certified.
	prefixSpend := func(v m.RunView, d m.RunDebit, q int64, input acctSpend) planASpend {
		t.Helper()
		start := time.Now()
		pay, err := sys.PrepareIncome(v, owner, 0)
		ck(err)
		t.Logf("h%d version=%d prepare=%s", height, d.Version(), time.Since(start))
		confirmed := time.Now()
		k := importKeys(words, 1)
		defer k.Clear()
		p, err := pay(v, req(v), d, k.ViewSecret, 0, acctGas(q))
		ck(err)
		ck(sys.Verify(v, req(v), p))
		h := planABTCHost{node: f.node, chain: chain, payer: wallet(), from: from, to: to, funding: input, height: height}
		got, decoded, tx := planACoreTimed(t, h, v, p, confirmed)
		if got != req(v) || !reflect.DeepEqual(decoded, p) {
			t.Fatal("signed a different payment")
		}
		return planASpend{view: v, payment: p, tx: tx, amount: acctGas(q)}
	}

	deposit(100)
	base, _ := scan(client, 100, 0, 0)
	src := restorePlanAccount(t, client, wallet(), script, snapshot)
	if src.ProofRef() != indexapi.Hex(base.Ref) || src.ProofRef() == src.State().Ref {
		t.Fatal("the payment reference must identify the covered block end, not the deposit")
	}
	first := sign(client, src, base, 30, funds[0])
	old := sign(client, src, base, 40, funds[1])
	originals := [][]byte{first.tx.Bytes(), old.tx.Bytes()}
	if first.payment.NF != old.payment.NF || first.payment.Next == old.payment.Next || first.payment.Seal == old.payment.Seal {
		t.Fatal("the two pending debits must share only the debit version")
	}
	deposit(7)
	later, a := scan(peer, 107, 0, 0)
	if later.Ref == base.Ref || sys.Accumulate(base, owner, 1, a.receipts[1].note) == nil {
		t.Fatal("additional income was already available at the old reference")
	}
	reject(base, a.debit, 101)
	prior := restorePlanAt(t, peer, wallet(), script, snapshot, base.Ref)
	usable, err := prior.Spendable(gasID)
	ck(err)
	if prior.Balance(gasID).Cmp(acctGas(107)) != 0 || usable.Cmp(acctGas(100)) != 0 {
		t.Fatal("choosing h121 hid the later receipt or let it fund the old proof")
	}
	// Keep the Indexer and BTC tip fixed, varying only how many of the
	// fixture's confirmed blocks the importing wallet has checked.
	t.Run("receipt_coverage", func(t *testing.T) {
		k := importKeys(words, 1)
		defer k.Clear()
		read := func(count int) (planScan, error) {
			t.Helper()
			reader, finish := planHTTP(t, peer, script)
			walletPrefix := planPrefixLimit(t, count, ^uint64(0))
			r, err := readPlanScope(t, reader, from, k, sys, snapshot, walletPrefix, 1, nil, nil)
			finish()
			return r, err
		}
		if r, err := read(1); !errors.Is(err, indexapi.ErrNotReady) || !reflect.DeepEqual(r, planScan{}) {
			t.Fatalf("expected no usable block before E=116, got %v", err)
		}
		r, err := read(6)
		if err != nil || r.view.Ref != base.Ref || r.byDeployment[gasID] == nil {
			t.Fatalf("failed to recover the h121 reference with E=122: %v", err)
		}
		x := r.byDeployment[gasID]
		ready, err := x.forProof()
		if err != nil || len(ready) != 1 || !reflect.DeepEqual(ready[0], a.receipts[0]) ||
			!reflect.DeepEqual(x.receipts, a.receipts) || x.debit.Version() != 0 || x.available().Cmp(acctGas(107)) != 0 {
			t.Fatal("h122 receipt changed the status of the covered h121 income")
		}
		all, err := a.forProof()
		if err != nil || len(all) != 2 || all[1].note.Amount.Cmp(acctGas(7)) != 0 {
			t.Fatal("h122 income unavailable after advancing the confirmed prefix")
		}
		t.Log("same h122, E=116 not_ready, E=122 eligible 100 of 107, E=142 eligible 107")
	})
	// Stop a third, caught-up Indexer immediately before the two debits.
	dir := t.TempDir()
	watch, stop := liveStart(t, f, chain, gasID, dir)
	parent := acctReady(t, f, watch, int64(height))
	if _, err := watch.BroadcastBTCAccount(ctx, first.tx); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("accepted a different replay after the additional receipt: %v", err)
	}
	stop()
	var ids []string
	for j, draft := range []planASpend{first, old} {
		resp, err := client.BroadcastBTCAccount(ctx, draft.tx)
		ck(err)
		if resp.Result != "submitted" || resp.HostTxID != draft.tx.HostTxID() || !bytes.Equal(draft.tx.Bytes(), originals[j]) {
			t.Fatal("wrong original submitted after additional income")
		}
		ids = append(ids, resp.HostTxID)
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, ids}, nil)
	height++
	settled := acctReady(t, f, client, int64(height))
	for j, id := range ids {
		var raw string
		f.node.call(t, ctx, "", "getrawtransaction", []any{id, false, settled.Head.Hash}, &raw)
		if raw != hex.EncodeToString(originals[j]) {
			t.Fatal("the mined witness or payment differs from the signed original")
		}
	}
	checkPlanCancellation(t, f, dir, parent, ids, client)
	watch, _, crash := liveLaunch(t, f, chain, gasID, dir)
	// Compare all public results against the signed originals, including
	// the independent T fee on the unsuccessful second payment.
	check := func(c *xap.IndexClient, drafts ...planASpend) {
		t.Helper()
		status := acctReady(t, f, c, int64(height))
		fees := int64(len(drafts)) * 30
		if new(big.Int).Sub(status.Fees, initial.Fees).Cmp(acctGas(55+fees)) != 0 ||
			acctBalance(t, c, status, script, "gas").Spendable.Cmp(acctGas(120-fees)) != 0 {
			t.Fatal("wrong cumulative fees or T balance")
		}
		for j, draft := range drafts {
			e := acctTx(t, c, status, draft.tx.HostTxID())
			checkAcctFee(t, e, acctGas(30), j != 1)
			r := e.Result
			if e.Block.Height != [...]int64{123, 123, 124, 125}[j] || len(r.Outcomes) != 1 || r.Outcomes[0].Ticker != "" ||
				len(r.Changes) != 1 || r.Changes[0].Owner != hex.EncodeToString(script) || r.Changes[0].DeployID != gasID ||
				r.Changes[0].Delta.Cmp(acctGas(-30)) != 0 {
				t.Fatal("unexpected location, public asset or fee change")
			}
			if j == 1 {
				if r.Private != nil || r.Outcomes[0].Reason != "invalid M proof" {
					t.Fatal("spent the old version twice")
				}
				continue
			}
			if r.Private == nil || r.Private.Debit == nil || r.Private.Credit == nil ||
				r.Private.Statement.Intent.Ref != indexapi.Hex(draft.view.Ref) {
				t.Fatal("missing original payment reference")
			}
			p, err := m.PlanPayment(r.Private.Statement.Intent)
			ck(err)
			if !reflect.DeepEqual(p, draft.payment) {
				t.Fatal("posted payment differs from the original")
			}
		}
	}
	for _, c := range []*xap.IndexClient{client, peer, watch} {
		check(c, first, old)
	}
	crash()
	reopened, _ := liveStart(t, f, chain, gasID, dir)
	check(reopened, first, old)
	current, a := scan(reopened, 107, 30, 1)
	prior = restorePlanAt(t, reopened, wallet(), script, snapshot, base.Ref)
	if prior.State().Ref != first.tx.HostTxID() || prior.Balance(gasID).Cmp(acctGas(77)) != 0 {
		t.Fatal("old reference lost the current debit or binding")
	}
	if left, err := prior.Spendable(gasID); left != nil || !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("used a reference older than the successful debit: %v", err)
	}
	// The first 100 alone still cover a fresh 40. Leave the extra 7
	// unproved until the wallet actually needs them.
	reject(current, a.debit, 71)
	fresh := prefixSpend(current, a.debit, 40, funds[2])
	if fresh.payment.NF == old.payment.NF {
		t.Fatal("fresh 40 reused the stale debit marker")
	}
	height++
	checkAcctFee(t, sendAcct(t, f, client, fresh.tx, height), acctGas(30), true)
	v, a := scan(peer, 107, 70, 2)
	reject(v, a.debit, 37)
	ck(sys.ResetIncome())
	var output planOutput
	observed := *f
	observed.indexOutput = &output
	cold, stopCold := liveStart(t, &observed, chain, gasID, t.TempDir())
	restored, a := scan(cold, 107, 70, 2)
	if restored.Ref != v.Ref {
		t.Fatal("replay changed the certified reference")
	}
	eligible, err := a.forProof()
	ck(err)
	if len(eligible) != 2 {
		t.Fatal("cold recovery did not certify both deposits")
	}
	src = restorePlanAccount(t, cold, wallet(), script, snapshot)
	left, err := src.Spendable(gasID)
	ck(err)
	if left.Cmp(acctGas(37)) != 0 || src.Balance(gasID).Cmp(left) != 0 {
		t.Fatal("SDK did not recover the remaining 37 after replay")
	}
	last := sign(cold, src, restored, 37, funds[3])
	reject(restored, a.debit, 38)
	height++
	checkAcctFee(t, sendAcct(t, f, cold, last.tx, height), acctGas(30), true)
	for _, c := range []*xap.IndexClient{client, peer, reopened, cold} {
		check(c, first, old, fresh, last)
	}
	end, a := scan(cold, 107, 107, 3)
	reject(end, a.debit, 1)
	keys, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
	ck(err)
	defer keys.Clear()
	s := scanPlanPair(t, peer, to, keys, sys, snapshot, prefix)
	b := s.byDeployment[gasID]
	if s.view.Ref != end.Ref || b == nil || b.debit.Version() != 0 || b.available().Cmp(acctGas(107)) != 0 || len(b.receipts) != 3 {
		t.Fatal("recipient disagrees with the recovered sender")
	}
	for j, p := range []planASpend{first, fresh, last} {
		if b.receipts[j].note.Amount.Cmp(p.amount) != 0 {
			t.Fatal("recipient opened a different amount")
		}
	}
	t.Logf("rules=%d profile=%s h125 payer 0, recipient 107, debit version 3, four Indexers agree on 175 GAS fees",
		initial.Rules.TickerRule.Version, initial.Rules.MProfile)
	stopCold()
	output.check(t, 2+3*2) // two conversions, two proofs per accepted SendM
}

// Apply checks cancellation before each action and again before certifying
// the block. This fixture has no maturing outputs in the two-action block.
type planCancel struct {
	context.Context
	cancel context.CancelFunc
	left   int
}

func (c *planCancel) Err() error {
	c.left--
	if c.left == 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func checkPlanCancellation(t *testing.T, f *btcRegFixture, dir string, parent indexapi.AccountStatus, ids []string, live *xap.IndexClient) {
	t.Helper()
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	in := interruptInput{Parent: parent, Key: f.mKey, RPC: f.node.rpcURI()}
	verifier, err := m.ReadPlanVerifier(in.Key)
	ck(err)
	source, err := indexer.NewBTCAccountSource(in.RPC, in.host())
	ck(err)
	ctx, done := context.WithTimeout(context.Background(), 40*time.Second)
	defer done()
	b, err := source.ReadBlock(ctx, uint64(parent.Head.Height+1), parent.Rules.Bitcoin, parent.MaxActionBytes)
	ck(err)
	if b.Parent != parent.Head.Hash || len(b.Actions) != 2 || b.Actions[0].Position >= b.Actions[1].Position {
		t.Fatal("expected the two originals immediately after the checkpoint")
	}
	var owners []string
	for j, action := range b.Actions {
		if action.TxID != ids[j] || action.Invalid != "" || action.Tx.Private == nil || action.Tx.Private.Mode != account.SendM {
			t.Fatal("unexpected confirmed transaction")
		}
		if j == 0 {
			owners = []string{action.Tx.Private.From, action.Tx.Private.To}
		}
	}
	l := in.open(t, dir, verifier)
	defer func() {
		if l != nil {
			ck(l.Close())
		}
	}()
	read := func() []indexapi.AccountPage {
		t.Helper()
		var pages []indexapi.AccountPage
		for _, owner := range owners {
			q := indexapi.AccountQuery{HostQuery: parent.HostQuery, Head: parent.Head, Owner: owner, Limit: indexapi.MaxItems}
			for _, path := range []string{indexapi.AccountHistoryPath, indexapi.AccountBalancePath} {
				page, err := l.Query(ctx, path, q)
				ck(err)
				if page.Next != "" {
					t.Fatal("incomplete checkpoint")
				}
				pages = append(pages, page)
			}
		}
		return pages
	}
	before := read()
	unchanged := func() {
		t.Helper()
		s, err := l.Status()
		ck(err)
		if s.Head != parent.Head || s.Fees.Cmp(parent.Fees) != 0 || !reflect.DeepEqual(before, read()) {
			t.Fatal("incomplete block changed durable state")
		}
		for _, id := range ids {
			q := indexapi.AccountQuery{HostQuery: parent.HostQuery, Head: parent.Head, TxID: id}
			if _, err := l.Query(ctx, indexapi.AccountTxPath, q); !errors.Is(err, state.ErrNotFound) {
				t.Fatalf("uncommitted transaction became visible: %v", err)
			}
		}
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := &planCancel{Context: child, cancel: cancel, left: len(b.Actions) + 1}
	if err := l.Apply(stop, b); !errors.Is(err, context.Canceled) || stop.left != 0 {
		t.Fatalf("expected cancellation at the final block check: %v", err)
	}
	unchanged()
	// Verify the on-disk parent after cancellation, before starting the
	// normal polling loop with an incomplete local archive.
	err = l.Close()
	l = nil
	ck(err)
	l = in.open(t, dir, verifier)
	unchanged()
	t.Logf("h%d canceled before certification, durable h%d history, balances and fees unchanged", b.Point.Height, parent.Head.Height)
	checkPlanEvidence(t, ctx, f, in, l, b, unchanged, live)
}
