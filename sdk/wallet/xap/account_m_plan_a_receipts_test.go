//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"context"
	"crypto/sha256"
	"math/big"
	"reflect"
	"runtime/pprof"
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

// Two disjoint sets of receipts for one asset fund the same payment. Each
// candidate is first in a separate block at the same height. All signatures,
// keys, references and funding outpoints survive the order changes.
func TestAccountMPlanABTCReceipts(t *testing.T) {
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
	initial := acctReady(t, f, client, 115)
	gasID := initial.Rules.GasTxID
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
	ck(accountbtc.CheckInvoice(chain, script, from.View, from.Signature))
	ck(accountbtc.CheckInvoice(chain, f.script, to.View, to.Signature))
	owner, dest := sha256.Sum256(script), sha256.Sum256(f.script)
	request := func(v m.RunView) m.Request {
		return m.Request{Domain: v.Domain, StateRef: v.Ref, From: owner, To: dest, SenderView: from.View, RecipientView: to.View}
	}
	height := 115
	issue := func(req xap.BTCAccountRequest) {
		t.Helper()
		tx, err := client.SignBTCAccount(ctx, f.host, net, chain, req)
		ck(err)
		height++
		event := sendAcct(t, f, client, tx, height)
		checkAcctFee(t, event, req.Instruction.GasFee, true)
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
		req, err := client.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{
			Mode: account.ToM, DeployID: gasID, Amount: acctGas(q), Recipient: from,
			Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20),
		})
		ck(err)
		issue(req)
	}
	scan := func(c *xap.IndexClient, count int, version uint64) (m.RunView, *planBalance) {
		t.Helper()
		acctReady(t, f, c, int64(height))
		start := time.Now()
		k := importKeys(words, 1)
		defer k.Clear()
		s := scanPlanPair(t, c, from, k, sys, snapshot, prefix)
		a := s.byDeployment[gasID]
		if len(s.byDeployment) != 1 || a == nil || len(a.receipts) != count || a.debit.Version() != version ||
			a.debit.Total().Cmp(acctGas(int64(version)*1000)) != 0 {
			t.Fatal("incorrect receipt or debit history")
		}
		for j, item := range a.receipts {
			q := int64(100)
			if j == 10 {
				q = 1000
			}
			if item.position != uint64(j) || item.note.AssetIndex != 0 || item.note.Amount.Cmp(acctGas(q)) != 0 {
				t.Fatal("wrong asset, amount or canonical receipt position")
			}
		}
		t.Logf("h%d HD import and address scan=%s receipts=%d version=%d", height, time.Since(start), count, version)
		return s.view, a
	}
	accumulate := func(v m.RunView, receipts []planReceipt) time.Duration {
		t.Helper()
		start := time.Now()
		pprof.Do(ctx, pprof.Labels("phase", "accumulate"), func(context.Context) {
			for _, r := range receipts {
				ck(sys.Accumulate(v, owner, r.position, r.note))
			}
		})
		return time.Since(start)
	}
	insufficient := func(v m.RunView, d m.RunDebit, q int64) {
		t.Helper()
		k := importKeys(words, 1)
		defer k.Clear()
		if _, err := sys.Pay(v, request(v), d, k.ViewSecret, 0, acctGas(q)); err == nil || err.Error() != "insufficient authenticated income" {
			t.Fatalf("expected insufficient authenticated income, got %v", err)
		}
	}
	sign := func(v m.RunView, d m.RunDebit, input acctSpend, label string) planASpend {
		t.Helper()
		start := time.Now()
		var pay func(m.RunView, m.Request, m.RunDebit, [32]byte, int, *big.Int) (m.RunPayment, error)
		pprof.Do(ctx, pprof.Labels("phase", "terminal"), func(context.Context) {
			var err error
			pay, err = sys.PrepareIncome(v, owner, 0)
			ck(err)
		})
		prepared := time.Since(start)
		confirmed := time.Now()
		k := importKeys(words, 1)
		defer k.Clear()
		req, amount := request(v), acctGas(1000)
		var p m.RunPayment
		pprof.Do(ctx, pprof.Labels("phase", "debit"), func(context.Context) {
			var err error
			p, err = pay(v, req, d, k.ViewSecret, 0, amount)
			ck(err)
		})
		generated := time.Since(confirmed)
		start = time.Now()
		ck(sys.Verify(v, req, p))
		t.Logf("%s prepare=%s HD import and generation=%s verify=%s", label, prepared, generated, time.Since(start))
		h := planABTCHost{node: f.node, chain: chain, payer: wallet(), from: from, to: to, funding: input, height: height}
		got, decoded, tx := planACoreTimed(t, h, v, p, confirmed)
		if got != req || !reflect.DeepEqual(decoded, p) || p.Steps != 0 || p.Size() != 484 {
			t.Fatal("signed different payment or exposed the receipt count")
		}
		return planASpend{view: v, payment: p, tx: tx, asset: 0, amount: amount}
	}
	for j := 0; j < 9; j++ {
		deposit(100)
	}
	before, nine := scan(client, 9, 0)
	firstNine := accumulate(before, nine.receipts)
	insufficient(before, nine.debit, 1000)
	t.Logf("nine credits=%s, cannot yet spend 1000", firstNine)
	deposit(100)
	deposit(1000)
	view, full := scan(peer, 11, 0)
	if view.Ref == before.Ref || full.available().Cmp(acctGas(2000)) != 0 {
		t.Fatal("unexpected extended history")
	}
	last := accumulate(view, full.receipts[9:10])
	t.Logf("extension plus tenth credit=%s, total incremental sync=%s", last, firstNine+last)
	insufficient(view, full.debit, 1001)
	incremental := sign(view, full.debit, funds[0], "nine plus one")

	ck(sys.ResetIncome())
	single := accumulate(view, full.receipts[10:])
	t.Logf("one credit=%s", single)
	insufficient(view, full.debit, 1001)
	one := sign(view, full.debit, funds[1], "single")

	ck(sys.ResetIncome())
	cold, _ := liveStart(t, f, chain, gasID, t.TempDir())
	restored, ten := scan(cold, 11, 0)
	if restored.Ref != view.Ref {
		t.Fatal("cold replay changed the reference")
	}
	rebuilt := accumulate(restored, ten.receipts[:10])
	t.Logf("cold ten credits=%s", rebuilt)
	insufficient(restored, ten.debit, 1001)
	tenPay := sign(restored, ten.debit, funds[2], "ten after cold scan")
	choices := []planASpend{incremental, tenPay, one}
	for j, x := range choices {
		for _, y := range choices[:j] {
			if x.payment.NF != y.payment.NF || x.payment.Seal == y.payment.Seal ||
				x.tx.HostTxID() == y.tx.HostTxID() || x.tx.VBytes() != y.tx.VBytes() || len(x.tx.Bytes()) != len(y.tx.Bytes()) {
				t.Fatal("receipt count changed marker or size, or reused a seal or transaction")
			}
		}
		r, err := client.BroadcastBTCAccount(ctx, x.tx)
		ck(err)
		if r.Result != "submitted" || r.HostTxID != x.tx.HostTxID() {
			t.Fatal("missing transaction submission")
		}
	}

	height++
	receiver, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
	ck(err)
	defer receiver.Clear()
	var previous indexapi.Frontier
	for j := range choices {
		if j > 0 {
			f.node.call(t, ctx, "", "invalidateblock", []any{previous.Hash}, nil)
		}
		var ids []string
		for n := range choices {
			ids = append(ids, choices[(j+n)%len(choices)].tx.HostTxID())
		}
		started := time.Now()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, ids}, nil)
		var head indexapi.Frontier
		for _, c := range []*xap.IndexClient{client, peer, cold} {
			status := acctReady(t, f, c, int64(height))
			if head.Hash != "" && head != status.Head || status.Head == previous ||
				new(big.Int).Sub(status.Fees, initial.Fees).Cmp(acctGas(325)) != 0 ||
				acctBalance(t, c, status, script, "gas").Spendable.Cmp(acctGas(30)) != 0 {
				t.Fatal("different branches or wrong fees after reorder")
			}
			head = status.Head
			var pos uint32
			for n, id := range ids {
				e := acctTx(t, c, status, id)
				checkAcctFee(t, e, acctGas(30), n == 0)
				if e.Block != head || n > 0 && e.Position <= pos {
					t.Fatal("wrong payment order")
				}
				pos = e.Position
				effect := e.Result.Private
				if n == 0 {
					if effect == nil || effect.Credit == nil || effect.Debit == nil || effect.Statement.Intent.Ref != indexapi.Hex(view.Ref) {
						t.Fatal("missing accepted payment")
					}
					p, err := m.PlanPayment(effect.Statement.Intent)
					ck(err)
					if !reflect.DeepEqual(p, choices[j].payment) {
						t.Fatal("settlement did not use the winning signed proof")
					}
					got, err := view.Open(request(view), p, receiver.ViewSecret, true)
					ck(err)
					if got.AssetIndex != choices[j].asset || got.Amount.Cmp(choices[j].amount) != 0 {
						t.Fatal("wrong recovered income on replacement branch")
					}
				} else if effect != nil || len(e.Result.Outcomes) != 1 || e.Result.Outcomes[0].Reason != "invalid M proof" {
					t.Fatal("unexpected effect from a conflicting debit")
				}
			}
		}
		previous = head
		t.Logf("h%d winner=%s, local mining to settlement checks on three Indexers=%s, one payment and three fees",
			height, []string{"nine plus one", "cold ten", "single"}[j], time.Since(started))
	}
	// Only the first ten receipts are in the current private credential.
	// Its entire value has been debited. Add just the last receipt and
	// keep the recovered debit even though different originals won earlier.
	current, a := scan(cold, 11, 1)
	insufficient(current, a.debit, 1)
	startRestore := time.Now()
	payer := wallet()
	source := restorePlanAccount(t, cold, payer, script, snapshot)
	if source.Balance(gasID).Cmp(acctGas(1000)) != 0 {
		t.Fatal("SDK did not preserve the debit after receipt order changes")
	}
	t.Logf("h%d SDK HD import and full recovery=%s", height, time.Since(startRestore))
	host := planABTCHost{node: f.node, chain: chain, payer: payer, from: from, to: to, funding: funds[3], height: height}
	final := sdkPlanSpend(t, client, snapshot, source, host, gasID, 0, acctGas(1000), current)
	insufficient(current, a.debit, 1001)
	if final.payment.NF == one.payment.NF || final.payment.Seal == one.payment.Seal {
		t.Fatal("debit failed to advance")
	}
	height++
	started := time.Now()
	checkAcctFee(t, sendAcct(t, f, client, final.tx, height), acctGas(30), true)
	t.Logf("h%d final submission through mining and indexed settlement=%s", height, time.Since(started))
	ck(sys.ResetIncome())
	empty, _ := liveStart(t, f, chain, gasID, t.TempDir())
	for _, c := range []*xap.IndexClient{client, peer, cold, empty} {
		status := acctReady(t, f, c, int64(height))
		if new(big.Int).Sub(status.Fees, initial.Fees).Cmp(acctGas(355)) != 0 ||
			acctBalance(t, c, status, script, "gas").Spendable.Sign() != 0 {
			t.Fatal("wrong final fee balance")
		}
	}
	end, left := scan(empty, 11, 2)
	k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
	ck(err)
	defer k.Clear()
	other := scanPlanPair(t, peer, to, k, sys, snapshot, prefix)
	received := other.byDeployment[gasID]
	if left.available().Sign() != 0 || other.view.Ref != end.Ref || received == nil || len(received.receipts) != 2 ||
		received.available().Cmp(acctGas(2000)) != 0 || received.debit.Version() != 0 {
		t.Fatal("recovered histories did not conserve the two payments")
	}
	t.Log("cold payer version 2, paid 2000 GAS, recipient recovered 2000, four Indexers agree on 355 GAS fees")
}
