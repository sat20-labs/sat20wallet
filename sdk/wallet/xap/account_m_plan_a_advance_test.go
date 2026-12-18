//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && xap_m_advance_regtest && (darwin || linux)

package xap_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/dgraph-io/badger/v4"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/api"
	"github.com/sat20-labs/xap-indexer/indexer"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// The executable under -xap.liveindex has six confirmed fixture blocks.
// This test links the same Indexer with all nine. Keep the same Core,
// account manifest, verifier, database layout and published HTTP handler.
func servePlanAhead(t *testing.T, f *btcRegFixture, base indexapi.AccountStatus, dir, addr string) *xap.IndexClient {
	t.Helper()
	cfg := interruptInput{Parent: base}.host()
	v, err := m.ReadPlanVerifier(f.mKey)
	if err != nil {
		t.Fatal(err)
	}
	source, err := indexer.NewBTCAccountSource(f.node.rpcURI(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	l, err := state.OpenAccountLedger(filepath.Join(dir, "btc-account"), cfg, base.Rules, base.MaxActionBytes, v)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
	mgr := &indexer.BTCAccountIndexer{Ledger: l, Source: source}
	service := httptest.NewUnstartedServer(api.NewBTCAccountHandler(mgr))
	if addr != "" {
		// Reopen on the previous local endpoint between two SDK requests.
		if err := service.Listener.Close(); err != nil {
			t.Fatal(err)
		}
		service.Listener, err = net.Listen("tcp4", addr)
		if err != nil {
			t.Fatal(err)
		}
	}
	service.Start()
	t.Cleanup(service.Close)
	c, err := xap.NewIndexClient(service.URL, base.Instance, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Even with an unchanged Core tip, clients must not see the old
	// balances or fees before the first check of the longer prefix.
	s, err := c.AccountStatus(context.Background())
	if err != nil || s.Ready || s.Fees != nil {
		t.Fatalf("served an unchecked account view at h%d: %v", s.Head.Height, err)
	}
	if s.Head.Height >= 0 {
		q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Ticker: "gas"}
		if _, err := c.AccountRead(context.Background(), indexapi.AccountAssetPath, q); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("unchecked SDK read: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.Run(ctx, 50*time.Millisecond, 10*time.Second, 64)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return c
}

// Exercise the full suffix write transaction on a closed h130 fixture.
// After undoing nine blocks and applying h122..124, cancel at the first
// action of h125. Reopening must still see the original fee-only results.
func cancelPlanReplay(t *testing.T, f *btcRegFixture, dir string, s indexapi.AccountStatus, events ...indexapi.AccountEvent) {
	t.Helper()
	input := interruptInput{Parent: s}
	v, err := m.ReadPlanVerifier(f.mKey)
	if err != nil {
		t.Fatal(err)
	}
	source, err := indexer.NewBTCAccountSource(f.node.rpcURI(), input.host())
	if err != nil {
		t.Fatal(err)
	}
	l := input.open(t, dir, v)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := &planCancel{Context: ctx, cancel: cancel}
	var count int
	err = l.ReplayPlan(stop, s.Head, func(_ context.Context, h uint64, chain envelope.Context, limit int) (state.AccountBlock, error) {
		if h != 122+uint64(count) {
			return state.AccountBlock{}, state.ErrViewChanged
		}
		count++
		block, err := source.ReadBlock(ctx, h, chain, limit)
		if h == 130 {
			stop.left = count + 3*2 + 1
		}
		return block, err
	})
	if closeErr := l.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, context.Canceled) || stop.left != 0 || count != 9 {
		t.Fatalf("expected cancellation inside the nine-block replay, read=%d left=%d err=%v", count, stop.left, err)
	}
	l = input.open(t, dir, v)
	defer func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, e := range events {
		q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, TxID: e.TxID}
		page, err := l.Query(context.Background(), indexapi.AccountTxPath, q)
		if err != nil || len(page.Events) != 1 || !reflect.DeepEqual(page.Events[0], e) {
			t.Fatalf("canceled replay changed h%d", e.Block.Height)
		}
	}
	t.Log("canceled after h124, reopened h130 with original outcomes, head and fees")
}

// Inspect only the closed, independently populated six-block fixture.
// Neither the wallet nor the new Indexer is given these records.
func checkPlanBefore(t *testing.T, dir string, before, edge [32]byte) {
	t.Helper()
	db, err := badger.Open(badger.DefaultOptions(filepath.Join(dir, "btc-account")).WithReadOnly(true).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	err = db.View(func(tx *badger.Txn) error {
		var h m.PlanHistory
		readPlanRow(t, tx, "plan-ref/"+string(before[:]), &h)
		if h.Coverage.Height != 121 || h.Coverage.E != 122 || !h.Coverage.Canonical ||
			!h.Coverage.Complete || !h.Coverage.Continuous {
			t.Fatal("wrong certificate for H=121")
		}
		if _, err := tx.Get([]byte(planRowPrefix + "plan-ref/" + string(edge[:]))); !errors.Is(err, badger.ErrKeyNotFound) {
			t.Fatal("expected the short Indexer build without a certificate for H=122")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Whitepaper §§4.2 and 5.3. Move the confirmed prefix forward without
// changing a single BTC block or adding any cross-chain registration.
func TestAccountMPlanABTCAdvance(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	sys := localIncomeSystem(t)
	conv, err := m.NewSnapshotSystem(1)
	ck(err)
	snapshot, err := sys.PlanConversions(conv)
	ck(err)
	f, chain, short, peer, fundB := setupAccountGas(t, snapshot.VerifierBytes())
	base := acctReady(t, f, short, 115)
	gas := base.Rules.GasTxID
	limited := planPrefixLimit(t, 6, ^uint64(0))
	full := planLongPrefix(t)
	if limited.height != 6 || limited.btc.Boundary() != 122 || full.height != 9 || full.btc.Boundary() != 142 {
		t.Fatal("incorrect confirmed BTC boundaries")
	}
	u, _, words, importKeys := freshMAccounts(t)
	wallet, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
	ck(err)
	a, err := wallet.BTCMInvoice(chain)
	ck(err)
	b, err := f.host.BTCMInvoice(chain)
	ck(err)
	scriptA := acctScript(t, a.Address, net)
	keys := func(who xap.BTCMInvoice) *xap.PersonalKeys {
		t.Helper()
		if who.Address == a.Address {
			return importKeys(words, 1)
		}
		k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, u)
		ck(err)
		return k
	}
	scanAt := func(t *testing.T, c *xap.IndexClient, who xap.BTCMInvoice, height int64, prefix planAPrefix) planScan {
		t.Helper()
		acctReady(t, f, c, height)
		k := keys(who)
		defer k.Clear()
		reader, finish := planHTTP(t, c, acctScript(t, who.Address, net))
		r := scanPlanPair(t, reader, who, k, sys, snapshot, prefix)
		finish()
		if len(r.byDeployment) != 1 || r.byDeployment[gas] == nil {
			t.Fatal("incomplete GAS recovery")
		}
		return r
	}
	scan := func(t *testing.T, c *xap.IndexClient, who xap.BTCMInvoice, height int64) planScan {
		t.Helper()
		return scanAt(t, c, who, height, full)
	}
	tx, err := short.SignBTCAccount(ctx, f.host, net, chain, acctReq(fundB,
		oneTransfer("gas", acctGas(90).Int64(), acctGasPrec), []string{a.Address}))
	ck(err)
	checkAcctFee(t, sendAcct(t, f, short, tx, 116), acctGas(15), true)
	fundB = acctChange(t, f, tx)
	fundA := acctFundRecipient(t, f, a.Address, scriptA, 117, short, peer)
	acctBlocks(t, f, 3)
	acctReady(t, f, short, 120)
	deposit := func(payer *xap.HostWallet, to xap.BTCMInvoice, input acctSpend, q int64, height int) acctSpend {
		t.Helper()
		req := acctReq(input, accountbtc.Instruction{})
		d, err := short.PrepareBTCM(ctx, payer, snapshot, xap.BTCMRequest{
			Mode: account.ToM, DeployID: gas, Amount: acctGas(q), Recipient: to,
			Funding: req.Funding, Budget: req.Budget, GasFee: acctGas(20)})
		ck(err)
		tx, err := short.SignBTCAccount(ctx, payer, net, chain, d)
		ck(err)
		checkAcctFee(t, sendAcct(t, f, short, tx, height), acctGas(20), true)
		return acctChangeFor(t, acctScript(t, payer.Address(), net), tx)
	}
	fundB = deposit(f.host, a, fundB, 100, 121)
	before := scanAt(t, short, a, 121, limited)
	fundA = deposit(wallet, b, fundA, 7, 122)
	// No cached view is supplied to either import. Only A's h121
	// income is reusable while the confirmed boundary stays at 122.
	resumed := scanAt(t, short, a, 122, limited)
	stateA, err := short.RestoreShortForTest(ctx, wallet, snapshot)
	ck(err)
	left, err := stateA.Spendable(gas)
	ck(err)
	if left.Cmp(acctGas(100)) != 0 || stateA.Balance(gas).Cmp(left) != 0 {
		t.Fatal("SDK did not retain A's covered h121 credit")
	}
	if state, err := short.RestoreBTCM(ctx, wallet, snapshot); state != nil || !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("long local prefix was paired with a short Indexer: %v", err)
	}
	if resumed.view.Ref != before.view.Ref || !reflect.DeepEqual(resumed.byDeployment, before.byDeployment) {
		t.Fatal("the h122 conversion displaced A's reusable income")
	}
	t.Run("tail_income", func(t *testing.T) {
		r := scanAt(t, short, b, 122, limited)
		bShort, err := short.RestoreShortForTest(ctx, f.host, snapshot)
		if err != nil || bShort.Balance(gas).Cmp(acctGas(7)) != 0 {
			t.Fatalf("SDK lost B's h122 credit: %v", err)
		}
		if q, err := bShort.Spendable(gas); q != nil || !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("SDK offered B the uncovered receipt at H=E: %v", err)
		}
		x := r.byDeployment[gas]
		if r.view.Ref != before.view.Ref || len(x.receipts) != 1 || x.receipts[0].position != 1 ||
			x.available().Cmp(acctGas(7)) != 0 || x.debit.Version() != 0 {
			t.Fatal("wrong h122 income or reusable reference")
		}
		if ready, err := x.forProof(); !errors.Is(err, indexapi.ErrNotReady) || len(ready) != 0 {
			t.Fatal("income at H=E was selected for proof")
		}
		receipt := x.receipts[0]
		if err := sys.Accumulate(r.view, sha256.Sum256(f.script), receipt.position, receipt.note); err == nil {
			t.Fatal("h121 root included h122 income")
		}
		t.Log("E=122, recovered h122 income 7 but could not accumulate it against h121")
	})
	live := servePlanAhead(t, f, base, t.TempDir(), "")
	edge := scan(t, live, b, 122)
	stateB := restorePlanAccount(t, live, f.host, f.script, snapshot)
	covered, err := stateB.Spendable(gas)
	ck(err)
	if covered.Cmp(acctGas(7)) != 0 {
		t.Fatal("advancing the prefix did not make B's h122 receipt spendable")
	}
	if before.view.Ref == edge.view.Ref ||
		before.byDeployment[gas].available().Cmp(acctGas(100)) != 0 || edge.byDeployment[gas].available().Cmp(acctGas(7)) != 0 {
		t.Fatal("expected two different authenticated income references")
	}

	// Every restart begins with its own ordinary short-prefix sync, never
	// a copy of another process's DB. The only change is the longer prefix.
	advance := func(t *testing.T, height int64, dir string, ids ...string) *xap.IndexClient {
		t.Helper()
		c, stop := liveStart(t, f, chain, gas, dir)
		status := acctReady(t, f, c, height)
		var prior []indexapi.AccountEvent
		for _, id := range ids {
			e := acctTx(t, c, status, id)
			checkAcctFee(t, e, acctGas(30), false)
			prior = append(prior, e)
		}
		stop()
		checkPlanBefore(t, dir, before.view.Ref, edge.view.Ref)
		if len(prior) != 0 {
			cancelPlanReplay(t, f, dir, status, prior...)
			checkPlanBefore(t, dir, before.view.Ref, edge.view.Ref)
		}
		ahead := servePlanAhead(t, f, base, dir, "")
		s := acctReady(t, f, ahead, height)
		if s.HostQuery != status.HostQuery || s.Head != status.Head || s.Fees.Cmp(status.Fees) != 0 {
			t.Fatal("prefix advance changed the instance, BTC branch or fees")
		}
		return ahead
	}
	old := advance(t, 122, t.TempDir())
	pay := func(h planABTCHost, r planScan, source *xap.BTCMAccount, amount int64) (indexapi.AccountEvent, acctSpend) {
		t.Helper()
		v := r.view
		eligible, err := r.byDeployment[gas].forProof()
		ck(err)
		receipt := eligible[len(eligible)-1]
		draft, confirmed := sdkPlanDraft(t, live, snapshot, source, h, gas, 0, acctGas(amount), v)
		payment := draft.sign(t, live, h, confirmed)
		e := sendAcct(t, f, live, payment.tx, h.height+1)
		checkAcctFee(t, e, acctGas(30), true)
		checkPlanEvent(t, e, gas)
		if e.Result.Private.Statement.Intent.Ref != indexapi.Hex(v.Ref) {
			t.Fatal("wrong indexed reference")
		}
		t.Logf("h%d paid %d, last receipt position %d, confirmation to indexed %s",
			e.Block.Height, amount, receipt.position, time.Since(confirmed))
		return e, acctChangeFor(t, acctScript(t, h.from.Address, net), payment.tx)
	}
	compare := func(t *testing.T, c *xap.IndexClient, height int64, events ...indexapi.AccountEvent) {
		t.Helper()
		s := acctReady(t, f, c, height)
		want := acctReady(t, f, live, height)
		if !reflect.DeepEqual(s, want) {
			t.Fatal("restart and continuous Indexer disagree on status or fees")
		}
		for _, e := range events {
			got := acctTx(t, c, s, e.TxID)
			if len(got.Result.Outcomes) != 1 {
				t.Fatal("missing payment outcome")
			}
			if !reflect.DeepEqual(got, e) {
				t.Errorf("ready h%d, same instance, BTC head and fees, h%d accepted=%v want true, reason=%q",
					height, e.Block.Height, got.Result.Accepted(), got.Result.Outcomes[0].Reason)
			}
		}
	}
	hostA := planABTCHost{node: f.node, chain: chain, payer: wallet, from: a, to: b, funding: fundA, height: 122}
	first, change := pay(hostA, resumed, stateA, 60)
	compare(t, short, 123, first)
	t.Run("old_reference", func(t *testing.T) { compare(t, old, 123, first) })
	t.Run("tail_debit", func(t *testing.T) {
		r := scanAt(t, short, a, 123, limited)
		pending, err := short.RestoreShortForTest(ctx, wallet, snapshot)
		if err != nil || pending.Balance(gas).Cmp(acctGas(40)) != 0 || pending.State().Ref != first.TxID {
			t.Fatalf("SDK lost A's h123 debit under the shorter prefix: %v", err)
		}
		if q, err := pending.Spendable(gas); q != nil || !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("SDK offered A a second payment on the earlier version: %v", err)
		}
		x := r.byDeployment[gas]
		if r.view.Ref != before.view.Ref || x.covered != 1 || x.debit.Version() != 1 ||
			x.debit.Total().Cmp(acctGas(60)) != 0 || x.available().Cmp(acctGas(40)) != 0 {
			t.Fatal("the uncovered debit was lost or included in the old root")
		}
		if ready, err := x.forProof(); !errors.Is(err, indexapi.ErrNotReady) || len(ready) != 0 {
			t.Fatal("uncovered debit selected for the next payment")
		}
		k := keys(a)
		defer k.Clear()
		req := m.Request{Domain: r.view.Domain, StateRef: r.view.Ref, From: sha256.Sum256(scriptA),
			To: sha256.Sum256(f.script), SenderView: a.View, RecipientView: b.View}
		if _, err := sys.Pay(r.view, req, x.debit, k.ViewSecret, 0, acctGas(40)); err == nil || err.Error() != "unconfirmed debit state" {
			t.Fatalf("expected the h123 debit to be absent from the h121 root, got %v", err)
		}
		t.Log("E=122, recovered h123 debit 60 version 1, payment of remaining 40 awaits coverage")
	})

	next := advance(t, 123, t.TempDir())
	hostB := planABTCHost{node: f.node, chain: chain, payer: f.host, from: b, to: a, funding: fundB, height: 123}
	second, _ := pay(hostB, edge, stateB, 7)
	// The unadvanced endpoint must not accept a reference at its own E.
	at124 := acctReady(t, f, short, 124)
	checkAcctFee(t, acctTx(t, short, at124, second.TxID), acctGas(30), false)
	t.Run("new_reference", func(t *testing.T) { compare(t, next, 124, first, second) })

	after := scan(t, live, a, 124)
	x := after.byDeployment[gas]
	if x.debit.Version() != 1 || x.debit.Total().Cmp(acctGas(60)) != 0 ||
		len(x.receipts) != 2 || x.receipts[1].position != 3 || x.available().Cmp(acctGas(47)) != 0 {
		t.Fatal("wrong credit or debit after the boundary payment")
	}
	hostA.height, hostA.funding = 124, change
	third, _ := pay(hostA, after, restorePlanAccount(t, live, wallet, scriptA, snapshot), 47)
	acctBlocks(t, f, 5)
	acctReady(t, f, peer, 130)
	ck(sys.ResetIncome())
	// H=122..130 is longer than the six-block fork limit. These are
	// additional confirmed facts, not a fork. Nothing in Core changed.
	final := func(t *testing.T, c *xap.IndexClient) {
		t.Helper()
		compare(t, c, 130, first, second, third)
		left := scan(t, c, a, 130)
		right := scan(t, c, b, 130)
		x, y := left.byDeployment[gas], right.byDeployment[gas]
		if left.view.Ref != right.view.Ref || x.debit.Version() != 2 || y.debit.Version() != 1 ||
			x.debit.Total().Cmp(acctGas(107)) != 0 || y.debit.Total().Cmp(acctGas(7)) != 0 ||
			x.available().Sign() != 0 || y.available().Cmp(acctGas(107)) != 0 {
			t.Errorf("h130 recovered balances %s/%s, debits %s/%s versions %d/%d in minimum units", x.available(), y.available(), x.debit.Total(), y.debit.Total(), x.debit.Version(), y.debit.Version())
		}
		s := acctReady(t, f, c, 130)
		checkFeeRange(t, c, indexapi.FeeRangeRequest{Chain: chain.Chain, From: 116, To: 130}, 11500, 3000)
		total := new(big.Int).Add(s.Fees, y.available())
		total.Add(total, x.available())
		for _, script := range [][]byte{scriptA, f.script} {
			bal := acctBalance(t, c, s, script, "gas")
			total.Add(total, bal.Spendable).Add(total, bal.Immature)
		}
		if new(big.Int).Sub(s.Fees, base.Fees).Cmp(acctGas(145)) != 0 || total.Cmp(acctAsset(t, c, s, "gas").Issued) != 0 {
			t.Fatal("wrong fee pool or issued supply")
		}
		t.Log("h130 A=0 B=107, debit versions 2/1, fees 145 GAS, supply conserved")
	}
	t.Run("cold", func(t *testing.T) { final(t, servePlanAhead(t, f, base, t.TempDir(), "")) })
	dir := t.TempDir()
	t.Run("same_head", func(t *testing.T) { final(t, advance(t, 130, dir, second.TxID, third.TxID)) })
	// Keep the client and URL fixed. A cursor can cross this restart, and
	// the entire account status (including fees) is unchanged afterwards.
	for _, tc := range []struct{ name, path string }{
		{"history_reopen", indexapi.AccountHistoryPath},
		{"binding_reopen", indexapi.AccountBalancePath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c, stop := liveStart(t, f, chain, gas, dir)
			status := acctReady(t, f, c, 130)
			checkAcctFee(t, acctTx(t, c, status, third.TxID), acctGas(30), false)
			initial := scanAt(t, c, a, 130, limited)
			pin, err := c.FeeRange(ctx, indexapi.FeeRangeRequest{Query: indexapi.Query{Scope: indexapi.Live},
				Chain: status.Chain, From: 130, To: 130})
			ck(err)
			prior := initial.byDeployment[gas]
			if initial.view.Ref != before.view.Ref || !prior.waitDebit || prior.debit.Version() != 1 || prior.available().Cmp(acctGas(40)) != 0 {
				t.Fatal("wrong short-prefix balance before reopening")
			}
			pages := 0
			reopened := false
			transport := xapRoundTrip(func(r *http.Request) (*http.Response, error) {
				if !reopened && pages > 0 && r.URL.Path == tc.path {
					stop()
					ahead := servePlanAhead(t, f, base, dir, r.URL.Host)
					if !reflect.DeepEqual(acctReady(t, f, ahead, 130), status) {
						t.Fatal("same-head reopen changed account status")
					}
					reopened = true
				}
				if r.URL.Path == indexapi.AccountHistoryPath {
					pages++
				}
				return http.DefaultTransport.RoundTrip(r)
			})
			reader, finish := observePlanHTTP(t, c, transport, scriptA, false)
			k := keys(a)
			defer k.Clear()
			mixed, err := readPlanScope(t, reader, a, k, sys, snapshot, limited, 1, nil, nil)
			finish()
			if !reopened || pages < 2 || !errors.Is(err, indexapi.ErrChanged) || !reflect.DeepEqual(mixed, planScan{}) {
				t.Fatalf("mixed recovery after %d history requests, reopened=%v err=%v", pages, reopened, err)
			}
			t.Logf("h130 old balance 40, %d history pages across reopen, view_changed with no partial result", pages)
			for _, markers := range []bool{false, true} {
				q := indexapi.PlanRead{ReplayEpoch: pin.View.ReplayEpoch, Height: 130, Limit: 1, WithOriginals: !markers, MarkersOnly: markers}
				err = xap.WalkPlanForTest(c, ctx, status, q, func(indexapi.PlanBlock) error {
					t.Fatal("a history request from the earlier epoch published a block")
					return nil
				})
				if !errors.Is(err, indexapi.ErrChanged) {
					t.Fatalf("old plan epoch after same-head reopen: %v", err)
				}
			}
			fresh := restorePlanAccount(t, c, wallet, scriptA, snapshot)
			if fresh.Balance(gas).Sign() != 0 {
				t.Fatal("SDK kept the pre-replay balance after history was revalidated")
			}
			final(t, c)
		})
	}
	t.Run("fork_limits", func(t *testing.T) {
		c := servePlanAhead(t, f, base, dir, "")
		final(t, c)
		// The h125 payment and its marker were added by the catch-up.
		// Replace exactly six blocks and reinclude the same signed bytes.
		f.node.call(t, ctx, "", "invalidateblock", []any{third.Block.Hash}, nil)
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
		removed := acctReady(t, f, c, 125)
		q := indexapi.AccountQuery{HostQuery: removed.HostQuery, Head: removed.Head, TxID: third.TxID}
		if _, err := c.AccountRead(ctx, indexapi.AccountTxPath, q); !errors.Is(err, indexapi.ErrNotFound) ||
			removed.Head.Hash == third.Block.Hash || new(big.Int).Sub(removed.Fees, base.Fees).Cmp(acctGas(115)) != 0 {
			t.Fatalf("six-block rollback left a result or fee: %v", err)
		}
		left := scan(t, c, a, 125).byDeployment[gas]
		right := scan(t, c, b, 125).byDeployment[gas]
		if left.debit.Version() != 1 || left.available().Cmp(acctGas(47)) != 0 ||
			right.debit.Version() != 1 || right.available().Cmp(acctGas(60)) != 0 {
			t.Fatal("withdrawn payment still affected balances or versions")
		}
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{third.TxID}}, nil)
		back := acctReady(t, f, c, 126)
		repeated := acctTx(t, c, back, third.TxID)
		if repeated.Block != back.Head || !reflect.DeepEqual(repeated.Result, third.Result) ||
			new(big.Int).Sub(back.Fees, base.Fees).Cmp(acctGas(145)) != 0 {
			t.Fatal("re-inclusion changed the original result or fees")
		}
		t.Log("six-block fork reversed 47 and its fee, original accepted exactly once at h126")
		exerciseDeepAccountFork(t, f, c)
	})
	t.Run("restored_branch", func(t *testing.T) {
		c := servePlanAhead(t, f, base, dir, "")
		s := acctReady(t, f, c, 133)
		left := scan(t, c, a, 133).byDeployment[gas]
		right := scan(t, c, b, 133).byDeployment[gas]
		if left.debit.Version() != 2 || left.available().Sign() != 0 ||
			right.debit.Version() != 1 || right.available().Cmp(acctGas(107)) != 0 ||
			new(big.Int).Sub(s.Fees, base.Fees).Cmp(acctGas(145)) != 0 {
			t.Fatal("restored branch changed a payment, marker or fee")
		}
	})
}
