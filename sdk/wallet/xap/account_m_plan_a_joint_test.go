//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Two otherwise valid orders share only Bob's debit. The host inputs
// are disjoint. Reordering the same signed transactions changes the winner.
func TestAccountMPlanABTCJoint(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	sys := regtestIncomeSystem(t)
	conv, err := m.NewSnapshotSystem(1)
	ck(err)
	snapshot, err := sys.PlanJoint(conv)
	ck(err)
	f, chain, c, peer, spend := setupAccountGas(t, snapshot.VerifierBytes())
	height := 115
	gas := acctReady(t, f, c, int64(height)).Rules.GasTxID
	_, one, two, _ := freshMAccounts(t)
	_, three, four, _ := freshMAccounts(t)
	words := []string{one, two, three, four}
	const (
		alice = iota
		bob
		carol
		dan
	)
	wallet := func(n int) *xap.HostWallet {
		t.Helper()
		w, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words[n], "", net), 1)
		ck(err)
		return w
	}
	var inv [4]xap.BTCMInvoice
	for n := range inv {
		inv[n], err = wallet(n).BTCMInvoice(chain)
		ck(err)
	}
	issue := func(req xap.BTCAccountRequest) string {
		t.Helper()
		tx, err := c.SignBTCAccount(ctx, f.host, net, chain, req)
		ck(err)
		height++
		e := sendAcct(t, f, c, tx, height)
		checkAcctFee(t, e, req.Instruction.GasFee, true)
		spend = acctChange(t, f, tx)
		return e.TxID
	}
	deposit := func(n int, id string, q *big.Int) {
		t.Helper()
		base := acctReq(spend, accountbtc.Instruction{})
		req, err := c.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{Mode: account.ToM, DeployID: id, Amount: q,
			Recipient: inv[n], Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20)})
		ck(err)
		issue(req)
	}
	advance := func(n int) { t.Helper(); acctBlocks(t, f, n); height += n; acctReady(t, f, c, int64(height)) }
	deposit(alice, gas, acctGas(35))
	deposit(bob, gas, acctGas(20))
	terms := acctTerms("amber", 100)
	amber := issue(acctReq(spend, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
	advance(5)
	issue(acctReq(spend, acctMint("amber", 100, acctGas(105)), []string{f.addr}))
	advance(6)
	deposit(alice, amber, big.NewInt(6))

	fund := func(addr string, utxo acctSpend, count uint32) xap.BTCJointFunding {
		return xap.BTCJointFunding{Address: addr, Inputs: acctReq(utxo, accountbtc.Instruction{}).Funding, Count: count}
	}
	newFund := func(addr string, count uint32) xap.BTCJointFunding {
		t.Helper()
		height++
		return fund(addr, acctFundRecipient(t, f, addr, acctScript(t, addr, net), height, c, peer), count)
	}
	recipient := func(n int, count uint32) xap.BTCJointRecipient {
		return xap.BTCJointRecipient{BTCMInvoice: inv[n], Count: count}
	}
	budget := xap.BitcoinFeeBudget{FeeSat: 8000, MaxFeeSat: 8000, MinChangeSat: 330}
	req := xap.BTCJointRequest{
		Funding:    []xap.BTCJointFunding{newFund(inv[alice].Address, 2), newFund(inv[bob].Address, 1), fund(f.addr, spend, 0)},
		Recipients: []xap.BTCJointRecipient{recipient(carol, 1), recipient(dan, 2)}, Budget: budget, GasFee: acctGas(60)}
	alt := xap.BTCJointRequest{
		Funding:    []xap.BTCJointFunding{newFund(inv[dan].Address, 0), newFund(inv[bob].Address, 1), newFund(f.addr, 0)},
		Recipients: []xap.BTCJointRecipient{recipient(bob, 1), recipient(dan, 1)}, Budget: budget, GasFee: acctGas(40)}
	next := xap.BTCJointRequest{
		Funding:    []xap.BTCJointFunding{newFund(inv[carol].Address, 1), newFund(f.addr, 0)},
		Recipients: []xap.BTCJointRecipient{recipient(carol, 1), recipient(bob, 1)}, Budget: budget, GasFee: acctGas(40)}
	before := acctReady(t, f, c, int64(height))
	restored := func(client *xap.IndexClient, n int, wantGas, wantAmber int64) *xap.BTCMAccount {
		t.Helper()
		a, err := client.RestoreBTCM(ctx, wallet(n), snapshot)
		ck(err)
		if a.Balance(gas).Cmp(acctGas(wantGas)) != 0 || a.Balance(amber).Cmp(big.NewInt(wantAmber)) != 0 {
			t.Fatalf("wallet %d after replay has GAS %v amber %v", n, a.Balance(gas), a.Balance(amber))
		}
		return a
	}
	start := time.Now()
	a, b := restored(c, alice, 35, 6), restored(c, bob, 20, 0)
	if a.ProofRef() != b.ProofRef() {
		t.Fatal("different proof references on the same prefix")
	}
	t.Logf("h%d deposits, funding and two wallet imports ready, restore=%v", height, time.Since(start))
	g := func(q int64) xap.BTCJointAmount { return xap.BTCJointAmount{DeployID: gas, Amount: acctGas(q)} }
	am := xap.BTCJointAmount{DeployID: amber, Amount: big.NewInt(5)}
	aPay, bPay := []xap.BTCJointAmount{g(10), am, g(20)}, []xap.BTCJointAmount{g(20)}
	start = time.Now()
	pa, err := c.OfferBTCJoint(ctx, wallet(alice), snapshot, a, aPay)
	ck(err)
	pb, err := c.OfferBTCJoint(ctx, wallet(bob), snapshot, b, bPay)
	ck(err)
	t.Logf("independent offers including preparation, 3 debits=%v", time.Since(start))
	start = time.Now()
	d, err := c.AssembleBTCJoint(ctx, req, []*xap.BTCJointOffer{pa, pb}, [][]xap.BTCJointAmount{{g(40)}, {am, g(10)}})
	ck(err)
	assembled := time.Since(start)
	wrong := req
	wrong.Budget.FeeSat--
	if c.SignBTCJoint(ctx, wallet(alice), d, wrong, a, aPay, nil) == nil {
		t.Fatal("signed changed funding agreement")
	}
	if c.SignBTCJoint(ctx, wallet(alice), d, req, a, []xap.BTCJointAmount{g(29), am}, nil) == nil {
		t.Fatal("signed different gross debit")
	}
	start = time.Now()
	ck(c.SignBTCJoint(ctx, wallet(alice), d, req, a, aPay, nil))
	ck(c.SignBTCJoint(ctx, wallet(bob), d, req, b, bPay, nil))
	if _, err := c.FinishBTCJoint(ctx, d); err == nil {
		t.Fatal("missing sponsor signature accepted")
	}
	ck(c.SignBTCJoint(ctx, f.host, d, req, nil, nil, nil))
	joint, err := c.FinishBTCJoint(ctx, d)
	ck(err)
	if joint.FeeSat() != budget.FeeSat {
		t.Fatal("wrong host fee")
	}
	t.Logf("2 payers, 2 recipients, 1 sponsor, assemble=%v sign and finalize=%v bytes=%d vbytes=%d", assembled, time.Since(start), len(joint.Bytes()), joint.VBytes())

	split := func(client *xap.IndexClient, n int, a *xap.BTCMAccount, r xap.BTCJointRequest, total int64) *xap.SignedBTCAccount {
		t.Helper()
		pay, self := []xap.BTCJointAmount{g(total)}, []xap.BTCJointAmount{g(10)}
		p, err := client.OfferBTCJoint(ctx, wallet(n), snapshot, a, pay)
		ck(err)
		draft, err := client.AssembleBTCJoint(ctx, r, []*xap.BTCJointOffer{p}, [][]xap.BTCJointAmount{self, {g(total - 10)}})
		ck(err)
		if client.SignBTCJoint(ctx, wallet(n), draft, r, a, pay, nil) == nil {
			t.Fatal("unreviewed self receipt")
		}
		ck(client.SignBTCJoint(ctx, wallet(n), draft, r, a, pay, self))
		if n == bob {
			// Dan has no prior M holdings. His first BTC input is
			// refunded in full and cannot authorize Bob's M debit.
			fresh := restored(client, dan, 0, 0)
			if client.SignBTCJoint(ctx, wallet(dan), draft, r, fresh, nil, []xap.BTCJointAmount{am}) == nil {
				t.Fatal("accepted a different asset for a first-time recipient")
			}
			ck(client.SignBTCJoint(ctx, wallet(dan), draft, r, fresh, nil, []xap.BTCJointAmount{g(10)}))
		}
		ck(client.SignBTCJoint(ctx, f.host, draft, r, nil, nil, nil))
		tx, err := client.FinishBTCJoint(ctx, draft)
		ck(err)
		return tx
	}
	competing := split(c, bob, b, alt, 20)

	start = time.Now()
	for _, tx := range []*xap.SignedBTCAccount{joint, competing} {
		response, err := c.BroadcastBTCAccount(ctx, tx)
		ck(err)
		if response.Result != "submitted" || response.HostTxID != tx.HostTxID() {
			t.Fatal("missing BTC submission")
		}
	}
	mine := func(first, second *xap.SignedBTCAccount) {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{first.HostTxID(), second.HostTxID()}}, nil)
	}
	height++
	ordered := func(client *xap.IndexClient, ok bool) indexapi.AccountStatus {
		t.Helper()
		s := acctReady(t, f, client, int64(height))
		e := acctTx(t, client, s, joint.HostTxID())
		other := acctTx(t, client, s, competing.HostTxID())
		checkAcctFee(t, e, acctGas(60), ok)
		checkAcctFee(t, other, acctGas(40), !ok)
		if (e.Position < other.Position) != ok || e.Block != s.Head || other.Block != s.Head ||
			new(big.Int).Sub(s.Fees, before.Fees).Cmp(acctGas(100)) != 0 {
			t.Fatal("wrong host order or fees")
		}
		good, bad := e, other
		markers := 3
		if !ok {
			good, bad = other, e
			markers = 1
		}
		effect := good.Result.Private
		if effect == nil || effect.JointRef != good.TxID || effect.Statement.Intent.Joint == nil ||
			bad.Result.Private != nil || len(bad.Result.Outcomes) != 1 || bad.Result.Outcomes[0].Reason == "" {
			t.Fatal("partial effect or missing failure")
		}
		ids, err := m.JointMarkers(effect.Statement.Intent)
		ck(err)
		if len(ids) != markers {
			t.Fatal("wrong number of debit markers")
		}
		for _, event := range []indexapi.AccountEvent{good, bad} {
			changes := event.Result.Changes
			if len(changes) != 1 || changes[0].Owner != event.FeePayer || changes[0].DeployID != gas ||
				new(big.Int).Neg(changes[0].Delta).Cmp(event.Result.Fee) != 0 {
				t.Fatal("public side must contain exactly one sponsor charge")
			}
		}
		return s
	}
	mine(competing, joint)
	old := ordered(c, false)
	ordered(peer, false)
	t.Logf("two host submissions, inclusion and two indexers=%v", time.Since(start))
	restored(c, alice, 35, 6)
	restored(c, bob, 10, 0)
	restored(peer, dan, 10, 0)
	f.node.call(t, ctx, "", "invalidateblock", []any{old.Head.Hash}, nil)
	mine(joint, competing)
	if ordered(c, true).Head == old.Head {
		t.Fatal("same branch after reordering")
	}
	ordered(peer, true)
	ck(snapshot.PlanSystem().ResetIncome())
	start = time.Now()
	cold, _ := liveStart(t, f, chain, gas, t.TempDir())
	ordered(cold, true)
	restored(cold, alice, 5, 1)
	restored(cold, bob, 0, 0)
	restored(cold, dan, 10, 5)
	recovered := restored(cold, carol, 40, 0)
	t.Logf("reordered branch, cold Indexer and four fresh wallet imports=%v", time.Since(start))
	tx := split(cold, carol, recovered, next, 40)
	height++
	checkAcctFee(t, sendAcct(t, f, cold, tx, height), acctGas(40), true)
	acctReady(t, f, peer, int64(height))
	restored(peer, bob, 30, 0)
	restored(cold, carol, 10, 0)
	t.Log("recovered recipient spent all 40 GAS with 10 GAS self-receipt and 30 GAS to Bob")
}
