//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http/httptrace"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Whitepaper §§3.1, 3.3, 4.2, 6.2 and 6.3. The sender holds M GAS, the
// recipient issued GAS, and the last native input belongs to a third wallet.
// All three wallets have different HD roots. Fee assertions use minor units.
func TestAccountMPlanABTCFees(t *testing.T) {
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
	f, chain, client, peer, fund := setupAccountGas(t, snapshot.VerifierBytes())
	initial := acctReady(t, f, client, 115)
	gasID := initial.Rules.GasTxID
	issued := acctAsset(t, client, initial, "gas").Issued
	prefix := planLongPrefix(t)
	universe, other, words, importKeys := freshMAccounts(t)
	sender, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
	ck(err)
	sponsor, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(other, "", net), 0)
	ck(err)
	from, err := sender.BTCMInvoice(chain)
	ck(err)
	to, err := f.host.BTCMInvoice(chain)
	ck(err)
	src := acctScript(t, from.Address, net)
	last := acctScript(t, sponsor.Address(), net)
	if bytes.Equal(src, last) || bytes.Equal(src, f.script) || bytes.Equal(last, f.script) {
		t.Fatal("expected independent sender, sponsor and recipient")
	}
	owner, issuer := sha256.Sum256(src), sha256.Sum256(f.script)
	issuerKeys := func() *xap.PersonalKeys {
		t.Helper()
		k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
		ck(err)
		return k
	}
	feeOwner := hex.EncodeToString(last)
	issue := func(req xap.BTCAccountRequest, height int) {
		t.Helper()
		tx, err := client.SignBTCAccount(ctx, f.host, net, chain, req)
		ck(err)
		checkAcctFee(t, sendAcct(t, f, client, tx, height), req.Instruction.GasFee, true)
		fund = acctChange(t, f, tx)
	}
	draft := acctReq(fund, accountbtc.Instruction{})
	deposit, err := client.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{
		Mode: account.ToM, DeployID: gasID, Amount: acctGas(100), Recipient: from,
		Funding: draft.Funding, Budget: draft.Budget, GasFee: acctGas(20),
	})
	ck(err)
	issue(deposit, 116)
	scan := func(c *xap.IndexClient, total int64, n uint64) (m.RunView, *planBalance) {
		t.Helper()
		k := importKeys(words, 1)
		defer k.Clear()
		s := scanPlanPair(t, c, from, k, sys, snapshot, prefix)
		a := s.byDeployment[gasID]
		if len(s.byDeployment) != 1 || a == nil || len(a.receipts) != 1 || a.receipts[0].position != 0 ||
			a.debit.Version() != n || a.debit.Total().Cmp(acctGas(total)) != 0 || a.available().Cmp(acctGas(100-total)) != 0 {
			t.Fatalf("wrong payer opening, expected debit %d version %d", total, n)
		}
		return s.view, a
	}
	base, a := scan(client, 0, 0)
	issue(acctReq(fund, oneTransfer("gas", 6001, acctGasPrec), []string{sponsor.Address()}), 117)
	h := planABTCHost{node: f.node, chain: chain, payer: sender, from: from, to: to,
		funding: acctFundRecipient(t, f, from.Address, src, 118, client, peer), height: 119}
	second := acctFundRecipient(t, f, sponsor.Address(), last, 119, client, peer)

	// The single-wallet account wrapper cannot hold a two-party PSBT.
	// Submit its signed bytes through the same pinned account endpoint.
	var addr string
	trace := &httptrace.ClientTrace{GetConn: func(host string) { addr = host }}
	status, err := client.AccountStatus(httptrace.WithClientTrace(ctx, trace))
	ck(err)
	if addr == "" || !status.Ready || status.Head.Height != 119 || status.HostQuery != initial.HostQuery {
		t.Fatal("wrong local submission endpoint or view")
	}
	transport, err := indexapi.NewClient("http://"+addr, status.Instance, nil)
	ck(err)
	checkFunds := func(c *xap.IndexClient, height, payerT, sponsorT, fees int64) indexapi.AccountStatus {
		t.Helper()
		s := acctReady(t, f, c, height)
		delta := new(big.Int).Sub(s.Fees, initial.Fees)
		if s.Instance != initial.Instance || delta.Cmp(big.NewInt(fees)) != 0 {
			t.Fatalf("h%d fee delta %s, want %d", height, delta, fees)
		}
		// Exactly 100 GAS remains in M across every private payment.
		sum := new(big.Int).Add(s.Fees, acctGas(100))
		want := []int64{payerT, sponsorT}
		for j, script := range [][]byte{src, last, f.script} {
			b := acctBalance(t, c, s, script, "gas")
			if b.Immature.Sign() != 0 || j < len(want) && b.Spendable.Cmp(big.NewInt(want[j])) != 0 {
				t.Fatalf("h%d wrong T GAS at role %d: %s", height, j, b.Spendable)
			}
			sum.Add(sum, b.Spendable)
		}
		if sum.Cmp(issued) != 0 {
			t.Fatalf("h%d T, M and fee pool do not conserve supply", height)
		}
		return s
	}
	checkFunds(client, 119, 0, 6001, 3500)
	seals := make(map[[32]byte]bool)
	prove := func(host planABTCHost, v m.RunView, d m.RunDebit, q int64) (m.RunPayment, time.Time) {
		t.Helper()
		source := sha256.Sum256(acctScript(t, host.from.Address, net))
		target := sha256.Sum256(acctScript(t, host.to.Address, net))
		start := time.Now()
		pay, err := sys.PrepareIncome(v, source, 0)
		ck(err)
		ready := time.Now()
		var k *xap.PersonalKeys
		switch source {
		case owner:
			k = importKeys(words, 1)
		case issuer:
			k = issuerKeys()
		default:
			t.Fatal("unknown private payer")
		}
		defer k.Clear()
		req := m.Request{Domain: v.Domain, StateRef: v.Ref, From: source, To: target,
			SenderView: host.from.View, RecipientView: host.to.View}
		p, err := pay(v, req, d, k.ViewSecret, 0, acctGas(q))
		ck(err)
		ck(sys.Verify(v, req, p))
		if seals[p.Seal] {
			t.Fatal("reused prepared income")
		}
		seals[p.Seal] = true
		t.Logf("version=%d prepare=%s", d.Version(), ready.Sub(start))
		return p, ready
	}
	// The SDK uses the specified authenticated reference but checks the
	// sender's live T GAS and latest successful private debit at signing.
	single := func(reader *xap.IndexClient, host *planABTCHost, v m.RunView, prior *planBalance, amount int64, funded bool) (m.RunPayment, indexapi.AccountEvent) {
		t.Helper()
		source := acctScript(t, host.from.Address, net)
		state := restorePlanAt(t, reader, host.payer, source, snapshot, v.Ref)
		if state.Balance(gasID).Cmp(prior.available()) != 0 {
			t.Fatal("sponsorship changed the recovered M balance")
		}
		d, ready := sdkPlanDraft(t, client, snapshot, state, *host, gasID, 0, acctGas(amount), v)
		if seals[d.payment.Seal] {
			t.Fatal("reused prepared income")
		}
		seals[d.payment.Seal] = true
		var signed *xap.SignedBTCAccount
		if funded {
			signed = d.sign(t, client, *host, ready).tx
		} else {
			if tx, err := client.SignBTCAccount(ctx, host.payer, net, chain, d.request); tx != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
				t.Fatalf("online signature without T GAS: %v", err)
			}
			// The existing offline control exercises the Indexer's own
			// fee refusal on an independently valid native transaction.
			req, got, tx := planACoreTimed(t, *host, v, d.payment, time.Time{})
			if req != d.want || !reflect.DeepEqual(got, d.payment) {
				t.Fatal("wrong signed single-wallet payment")
			}
			signed = tx
		}
		host.height++
		e := sendAcct(t, f, client, signed, host.height)
		host.funding = acctChangeFor(t, source, signed)
		return d.payment, e
	}
	noCharge := func(e indexapi.AccountEvent, payer, reason string) {
		t.Helper()
		r := e.Result
		if e.FeePayer != payer || r.Accepted() || r.Minimum.Cmp(acctGas(30)) != 0 || r.Fee.Sign() != 0 ||
			r.FeeFailure != reason || r.Private != nil || len(r.Changes) != 0 || len(r.Outcomes) != 0 {
			t.Fatalf("h%d wrong fee refusal: %s", e.Block.Height, r.FeeFailure)
		}
	}
	first, denied := single(client, &h, base, a, 60, false)
	noCharge(denied, hex.EncodeToString(src), "insufficient spendable T GAS")
	checkFunds(peer, 120, 0, 6001, 3500)

	checkOriginal := func(e indexapi.AccountEvent, raw []byte) {
		t.Helper()
		var mined string
		f.node.call(t, ctx, "", "getrawtransaction", []any{e.TxID, false, e.Block.Hash}, &mined)
		if mined != hex.EncodeToString(raw) {
			t.Fatalf("h%d mined bytes differ from the original signed PSBT", e.Block.Height)
		}
	}

	postPair := func(host *planABTCHost, feeWallet *xap.HostWallet, extra *acctSpend, view m.RunView,
		p m.RunPayment, fee int64, ready time.Time) indexapi.AccountEvent {
		t.Helper()
		source := acctScript(t, host.from.Address, net)
		target := acctScript(t, host.to.Address, net)
		feeScript := acctScript(t, feeWallet.Address(), net)
		payer := hex.EncodeToString(feeScript)
		if bytes.Equal(feeScript, source) || bytes.Equal(feeScript, target) {
			t.Fatal("expected a separate fee payer")
		}
		point := wire.OutPoint{Hash: boundaryTx(t, host.funding.prev).TxHash(), Index: host.funding.vout}
		intent := planMIntent(t, *host, view, p, point, source, target)
		ins := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: big.NewInt(fee), Private: &intent, Invoice: host.to.Signature}
		tx, prev := signWithSponsor(t, chain, ins, target, host.funding, *extra, host.payer, feeWallet, false)
		signed := time.Now()
		raw := boundaryBytes(t, tx)
		fact, err := accountbtc.Resolve(tx, prev, chain, uint64(host.height+1), acctMaxData)
		ck(err)
		if len(tx.TxIn) != 2 || len(tx.TxOut) != 4 || !bytes.Equal(prev[0].PkScript, source) ||
			!bytes.Equal(prev[1].PkScript, feeScript) || fact.FeePayer != payer || fact.GasFee.Cmp(ins.GasFee) != 0 ||
			!fact.MatchIntent(&intent) || fact.TxID != tx.TxHash().String() {
			t.Fatal("wrong sponsored payment, fee or authorization")
		}
		boundaryAllowed(t, f, raw, true)
		preflight := time.Now()
		s := acctReady(t, f, client, int64(host.height))
		sub := indexapi.BroadcastRequest{HostQuery: s.HostQuery, SignedTransaction: raw}
		ck(sub.Validate())
		var result indexapi.BroadcastResponse
		ck(transport.Call(ctx, "/v1/xap/broadcast", sub, &result))
		ck(result.Validate(s.HostQuery))
		if result.Result != "submitted" || result.HostTxID != fact.TxID {
			t.Fatal("sponsored submission did not return the signed txid")
		}
		host.height++
		acctBlocks(t, f, 1)
		s = acctReady(t, f, client, int64(host.height))
		e := acctTx(t, client, s, fact.TxID)
		indexed := time.Now()
		checkOriginal(e, raw)
		if e.Block != s.Head || e.FeePayer != payer || e.Result.Minimum.Cmp(acctGas(30)) != 0 {
			t.Fatalf("incorrect position, payer or minimum at h%d", host.height)
		}
		if effect := e.Result.Private; effect != nil && (!reflect.DeepEqual(effect.Statement.Intent, intent) ||
			effect.Statement.FeePayer != payer || effect.Statement.Fee.Cmp(ins.GasFee) != 0 || effect.State(payer) != nil) {
			t.Fatal("sponsor acquired a private effect or signed payment changed")
		}
		t.Logf("h%d fee=%d charged=%s accepted=%t signed=%d B vsize=%d confirm to dual signatures=%s Core=%s indexed=%s",
			host.height, fee, e.Result.Fee, e.Result.Accepted(), len(raw), (3*tx.SerializeSizeStripped()+len(raw)+3)/4,
			signed.Sub(ready), preflight.Sub(ready), indexed.Sub(ready))
		host.funding, *extra = acctSpend{raw, 1}, acctSpend{raw, 2}
		return e
	}
	// All three offers refer to the same debit version at block 116.
	sponsored := func(amount, fee int64) indexapi.AccountEvent {
		t.Helper()
		p, ready := prove(h, base, a.debit, amount)
		if p.NF != first.NF || (amount == 60) != (p.Next == first.Next) {
			t.Fatal("wrong debit marker or amount commitment")
		}
		return postPair(&h, sponsor, &second, base, p, fee, ready)
	}
	short := sponsored(60, 2999)
	noCharge(short, feeOwner, "below minimum fee")
	checkFunds(peer, 121, 0, 6001, 3500)
	scan(peer, 0, 0)
	charged := func(e indexapi.AccountEvent, fee int64, accepted bool) {
		t.Helper()
		r := e.Result
		if e.FeePayer != feeOwner || r.FeeFailure != "" || r.Minimum.Cmp(acctGas(30)) != 0 ||
			r.Fee.Cmp(big.NewInt(fee)) != 0 || r.Accepted() != accepted || (r.Private != nil) != accepted ||
			len(r.Changes) != 1 || r.Changes[0].Owner != feeOwner || r.Changes[0].DeployID != gasID ||
			r.Changes[0].Delta.Cmp(big.NewInt(-fee)) != 0 || len(r.Outcomes) != 1 ||
			!accepted && r.Outcomes[0].Reason != "invalid M proof" {
			t.Fatalf("h%d wrong sponsored fee or M outcome", e.Block.Height)
		}
	}
	paid := sponsored(60, 3001)
	charged(paid, 3001, true)
	checkFunds(peer, 122, 0, 3000, 6501)
	scan(peer, 60, 1)
	branch := indexapi.FeeRangeRequest{Chain: chain.Chain, From: 120, To: 122}
	before := checkFeeRange(t, client, branch, 0, 3001)
	// Replace this block with an empty sibling. Both the sponsor charge
	// and the private debit must disappear before the original is re-mined.
	f.node.call(t, ctx, "", "invalidateblock", []any{paid.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	online := []*xap.IndexClient{client, peer}
	for _, c := range online {
		s := checkFunds(c, 122, 0, 6001, 3500)
		_, err := c.AccountRead(ctx, indexapi.AccountTxPath, indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, TxID: paid.TxID})
		if s.Head == paid.Block || !errors.Is(err, indexapi.ErrNotFound) {
			t.Fatal("orphaned payment or charge retained")
		}
		scan(c, 0, 0)
		checkFeeRange(t, c, branch, 0, 0)
	}
	branch.ExpectedView = &before
	if _, err := client.FeeRange(ctx, branch); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("fee view from the orphaned block at the same height: %v", err)
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{paid.TxID}}, nil)
	h.height++
	replaced := acctTx(t, client, checkFunds(client, 123, 0, 3000, 6501), paid.TxID)
	checkOriginal(replaced, h.funding.prev)
	if replaced.Block.Height != 123 || !reflect.DeepEqual(replaced.Result, paid.Result) {
		t.Fatal("re-inclusion changed the payment or fee")
	}
	current, restored := scan(client, 60, 1)
	stale := sponsored(40, 3000)
	charged(stale, 3000, false)
	checkFunds(peer, 124, 0, 0, 9501)
	scan(peer, 60, 1)

	// Replenish only the sender's T fee balance and spend the remaining
	// 40 M GAS with its own BTC input and the previous effective debit.
	h.height++
	issue(acctReq(fund, oneTransfer("gas", 3000, acctGasPrec), []string{from.Address}), h.height)
	checkFunds(peer, 125, 3000, 0, 11001)
	next, done := single(client, &h, current, restored, 40, true)
	checkAcctFee(t, done, acctGas(30), true)
	if next.NF == first.NF || done.Result.Private == nil || done.FeePayer != hex.EncodeToString(src) ||
		done.Block.Height != 126 || len(seals) != 5 {
		t.Fatal("remaining balance was not paid under the new version")
	}
	checkFunds(peer, 126, 0, 0, 14001)
	scan(peer, 100, 2)

	// Source block 122 has no fee. The accepted, fee-only, top-up and
	// final transfer fees mature separately at heights 129 through 132.
	q := indexapi.FeeRangeRequest{Chain: chain.Chain, From: 120, To: 126}
	for j, matured := range []int64{0, 3001, 6001, 7501, 10501} {
		acctBlocks(t, f, 128+j-h.height)
		h.height = 128 + j
		for _, c := range online {
			checkFunds(c, int64(h.height), 0, 0, 14001)
			view := checkFeeRange(t, c, q, matured, 10501-matured)
			if view.Chains[0].Mature.Height != int64(122+j) {
				t.Fatal("wrong fee maturity boundary")
			}
		}
	}
	ck(sys.ResetIncome())
	recoverBoth := func(c *xap.IndexClient) planScan {
		t.Helper()
		s := checkFunds(c, 132, 0, 0, 14001)
		if acctAsset(t, c, s, "gas").Issued.Cmp(issued) != 0 {
			t.Fatal("GAS issuance changed during transfers or replay")
		}
		for _, prior := range []indexapi.AccountEvent{denied, short, replaced, stale, done} {
			if !reflect.DeepEqual(acctTx(t, c, s, prior.TxID), prior) {
				t.Fatalf("h%d changed on replay", prior.Block.Height)
			}
		}
		checkFeeRange(t, c, q, 10501, 0)
		stable := q
		stable.Scope, stable.From = indexapi.Stable, 116
		checkFeeRange(t, c, stable, 14001, 0)
		payerView, _ := scan(c, 100, 2)
		k := issuerKeys()
		defer k.Clear()
		r := scanPlanPair(t, c, to, k, sys, snapshot, prefix)
		b := r.byDeployment[gasID]
		if r.view.Ref != payerView.Ref || b == nil || len(b.receipts) != 2 || b.available().Cmp(acctGas(100)) != 0 ||
			b.receipts[0].note.Amount.Cmp(acctGas(60)) != 0 || b.receipts[1].note.Amount.Cmp(acctGas(40)) != 0 {
			t.Fatal("wrong receipt recovery or authenticated history")
		}
		untouched, err := c.AccountRead(ctx, indexapi.AccountBalancePath, indexapi.AccountQuery{
			HostQuery: s.HostQuery, Head: s.Head, Owner: feeOwner, Limit: 1})
		ck(err)
		if untouched.Private != nil {
			t.Fatal("sponsorship created an M account binding")
		}
		onlyFee := restorePlanAccount(t, c, sponsor, last, snapshot)
		if onlyFee.State() != (account.MState{}) || onlyFee.Balance(gasID).Sign() != 0 {
			t.Fatal("the SDK attributed private activity to a fee-only sponsor")
		}
		if q, err := onlyFee.Spendable(gasID); q != nil || !errors.Is(err, indexapi.ErrNotFound) {
			t.Fatalf("unexpected private holding for the fee-only sponsor: %v", err)
		}
		return r
	}
	for _, c := range online {
		recoverBoth(c)
	}
	dir := t.TempDir()
	cold, stop := liveStart(t, f, chain, gasID, dir)
	recoverBoth(cold)
	stop()
	reopened, _ := liveStart(t, f, chain, gasID, dir)
	restoredIssuer := recoverBoth(reopened)
	t.Logf("rules=%d profile=%s h132: four Indexers agree, M 60+40, sponsor fees 30.01+30, total fees 140.01 GAS",
		initial.Rules.TickerRule.Version, initial.Rules.MProfile)

	// Reverse roles. The original sender A will pay the T fee on B's
	// private self-transfer. A's address history includes the transaction
	// even though neither of its private legs belongs to A.
	issue(acctReq(fund, oneTransfer("gas", 6000, acctGasPrec), []string{from.Address}), 133)
	checkFunds(peer, 133, 6000, 0, 15501)
	back := planABTCHost{node: f.node, chain: chain, payer: f.host, from: to, to: from, funding: fund, height: 133}
	start := restoredIssuer.lastOwned // h126, visible on both addresses
	b := restoredIssuer.byDeployment[gasID]
	ret, returned := single(reopened, &back, start, b, 35, true)
	checkAcctFee(t, returned, acctGas(30), true)
	checkPlanEvent(t, returned, gasID)
	checkFunds(peer, 134, 6000, 0, 18501)

	// Each wallet sees only its own paginated address history. Compare
	// their block-end references only after both scans have finished.
	readBoth := func(c *xap.IndexClient) (planScan, planScan) {
		t.Helper()
		ka, kb := importKeys(words, 1), issuerKeys()
		defer ka.Clear()
		defer kb.Clear()
		left, checkLeft := planHTTP(t, c, src)
		x := scanPlanPair(t, left, from, ka, sys, snapshot, prefix)
		checkLeft()
		right, checkRight := planHTTP(t, c, f.script)
		y := scanPlanPair(t, right, to, kb, sys, snapshot, prefix)
		checkRight()
		if x.view.Ref != y.view.Ref || len(x.byDeployment) != 1 || len(y.byDeployment) != 1 ||
			x.byDeployment[gasID] == nil || y.byDeployment[gasID] == nil {
			t.Fatal("inconsistent full address histories")
		}
		return x, y
	}
	beforeA, beforeB := readBoth(peer)
	a, b = beforeA.byDeployment[gasID], beforeB.byDeployment[gasID]
	if len(a.receipts) != 2 || a.receipts[1].position != 3 || a.available().Cmp(acctGas(35)) != 0 ||
		a.debit.Total().Cmp(acctGas(100)) != 0 || a.debit.Version() != 2 ||
		len(b.receipts) != 2 || b.available().Cmp(acctGas(65)) != 0 ||
		b.debit.Total().Cmp(acctGas(35)) != 0 || b.debit.Version() != 1 {
		t.Fatal("wrong balances before sponsorship")
	}
	back.to = to
	self, ready := prove(back, beforeB.view, b.debit, 65)
	loop := postPair(&back, sender, &h.funding, beforeB.view, self, 3000, ready)
	checkAcctFee(t, loop, acctGas(30), true)
	checkPlanEvent(t, loop, gasID)
	if loop.Block.Height != 135 || loop.FeePayer != hex.EncodeToString(src) || ret.NF == self.NF ||
		loop.Result.Private.Statement.Intent.From != loop.Result.Private.Statement.Intent.To {
		t.Fatal("incorrect sponsor or self-transfer")
	}
	h.height = back.height
	checkFunds(peer, 135, 3000, 0, 21501)
	ck(sys.ResetIncome())
	replay, _ := liveStart(t, f, chain, gasID, t.TempDir())
	s := checkFunds(replay, 135, 3000, 0, 21501)
	if !reflect.DeepEqual(acctTx(t, replay, s, loop.TxID), loop) {
		t.Fatal("replayed self-transfer differs from original")
	}
	afterA, afterB := readBoth(replay)
	a, b = afterA.byDeployment[gasID], afterB.byDeployment[gasID]
	if afterA.view.Ref == beforeA.view.Ref || afterA.lastOwned.Ref != beforeA.view.Ref ||
		!reflect.DeepEqual(a, beforeA.byDeployment[gasID]) || afterB.lastOwned.Ref != afterB.view.Ref ||
		b.debit.Total().Cmp(acctGas(100)) != 0 || b.debit.Version() != 2 || b.available().Cmp(acctGas(65)) != 0 ||
		len(b.receipts) != 3 || b.receipts[2].position != 4 || b.receipts[2].note.Amount.Cmp(acctGas(65)) != 0 {
		t.Fatal("self-transfer must advance only B's debit and leave A's private history intact")
	}
	t.Log("h135 replay: A paid 30 T GAS, M balance 35, debit 100 v2 unchanged. B self-paid 65, balance 65, debit 100 v2")

	// Spend on the recovered h135 reference. Ignoring the fee-only row
	// would miss both appended leaves and give A an uncertified root.
	for _, r := range a.receipts {
		ck(sys.Accumulate(afterA.view, owner, r.position, r.note))
	}
	request := m.Request{Domain: afterA.view.Domain, StateRef: afterA.view.Ref, From: owner, To: issuer,
		SenderView: from.View, RecipientView: to.View}
	k := importKeys(words, 1)
	_, err = sys.Pay(afterA.view, request, a.debit, k.ViewSecret, 0, big.NewInt(3501))
	k.Clear()
	if err == nil || err.Error() != "insufficient authenticated income" {
		t.Fatalf("unexpected result paying 35.01 after sponsorship: %v", err)
	}
	h.payer, err = xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
	ck(err)
	lastPay, final := single(replay, &h, afterA.view, a, 35, true)
	checkAcctFee(t, final, acctGas(30), true)
	checkPlanEvent(t, final, gasID)
	if h.height != 136 || final.Result.Private.Statement.Intent.Ref != indexapi.Hex(afterA.view.Ref) ||
		lastPay.NF == next.NF || lastPay.NF == first.NF || len(seals) != 8 {
		t.Fatal("wrong recovered payment, reference or marker")
	}
	ck(sys.ResetIncome())
	for _, c := range []*xap.IndexClient{client, peer, reopened, replay} {
		s := checkFunds(c, 136, 0, 0, 24501)
		checkFeeRange(t, c, indexapi.FeeRangeRequest{Chain: chain.Chain, From: 133, To: 136}, 0, 10500)
		for _, prior := range []indexapi.AccountEvent{returned, loop, final} {
			if !reflect.DeepEqual(acctTx(t, c, s, prior.TxID), prior) {
				t.Fatalf("h%d changed on recovery", prior.Block.Height)
			}
		}
		x, y := readBoth(c)
		a, b := x.byDeployment[gasID], y.byDeployment[gasID]
		if a.available().Sign() != 0 || a.debit.Total().Cmp(acctGas(135)) != 0 || a.debit.Version() != 3 ||
			b.available().Cmp(acctGas(100)) != 0 || b.debit.Total().Cmp(acctGas(100)) != 0 || b.debit.Version() != 2 ||
			len(b.receipts) != 4 || b.receipts[3].position != 5 || b.receipts[3].note.Amount.Cmp(acctGas(35)) != 0 ||
			acctAsset(t, c, s, "gas").Issued.Cmp(issued) != 0 {
			t.Fatal("wrong final balances, debit progress or supply after sponsorship")
		}
	}
	t.Log("h136 four Indexers agree, A rejected 35.01 then paid 35 using h135, debit 135 v3, B recovered 100, fees 245.01 GAS")
}
