//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"maps"
	"math/big"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/dgraph-io/badger/v4"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Compare the available address feed to one closed test ledger at the
// same tip. Supply only the public point behind each accepted reference,
// never a tree, a private opening, a preselected height or an event order.
func auditPlanRefs(t *testing.T, dir string, c *xap.IndexClient, s indexapi.AccountStatus,
	script []byte, orphan [32]byte) planRefPoints {
	t.Helper()
	page, err := c.AccountRead(context.Background(), indexapi.AccountHistoryPath, indexapi.AccountQuery{
		HostQuery: s.HostQuery, Head: s.Head, Owner: hex.EncodeToString(script), Limit: indexapi.MaxItems})
	if err != nil || page.Next != "" {
		t.Fatalf("expected a complete audit page: %v", err)
	}
	db, err := badger.Open(badger.DefaultOptions(filepath.Join(dir, "btc-account")).WithReadOnly(true).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	points := planRefPoints{host: s.HostQuery, head: s.Head, points: make(map[string]indexapi.Frontier)}
	err = db.View(func(tx *badger.Txn) error {
		var tip indexapi.Frontier
		readPlanRow(t, tx, "tip/", &tip)
		if tip != s.Head {
			t.Fatal("different canonical branches")
		}
		if _, err := tx.Get([]byte(planRowPrefix + "plan-ref/" + string(orphan[:]))); !errors.Is(err, badger.ErrKeyNotFound) {
			t.Fatal("orphaned block reference still available")
		}
		for _, e := range page.Events {
			effect := e.Result.Private
			if effect == nil || effect.Debit == nil {
				continue
			}
			ref := effect.Statement.Intent.Ref
			if _, ok := points.points[ref]; ok {
				continue
			}
			id, err := indexapi.ParseID(ref)
			if err != nil {
				return err
			}
			var history m.PlanHistory
			readPlanRow(t, tx, "plan-ref/"+string(id[:]), &history)
			cov := history.Coverage
			if !e.Result.Accepted() || !cov.Canonical || !cov.Continuous || !cov.Complete ||
				cov.Height >= cov.E || cov.Height >= uint64(e.Block.Height) {
				t.Fatal("unverified historical reference")
			}
			var block struct{ Point indexapi.Frontier }
			readPlanRow(t, tx, "block/"+string(binary.BigEndian.AppendUint64(nil, cov.Height)), &block)
			if block.Point.Height != int64(cov.Height) || block.Point.Hash != indexapi.Hex(cov.Block) {
				t.Fatal("certificate outside the active branch")
			}
			points.points[ref] = block.Point
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return points
}

// Whitepaper §§4.2, 4.3 and 5.3. No address event identifies either
// referenced empty block. A reorg changes its hash but none of the leaves.
func TestAccountMPlanABTCRefs(t *testing.T) {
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
	f, chain, client, peer, fund := setupAccountGas(t, snapshot.VerifierBytes())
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
	keys := func(invoice xap.BTCMInvoice) *xap.PersonalKeys {
		t.Helper()
		if invoice.Address == from.Address {
			return importKeys(words, 1)
		}
		k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
		ck(err)
		return k
	}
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
		Funding: draft.Funding, Budget: draft.Budget, GasFee: acctGas(20)})
	ck(err)
	issue(deposit, 116)
	issue(acctReq(fund, oneTransfer("gas", 9000, acctGasPrec), []string{from.Address}), 117)
	input := acctFundRecipient(t, f, from.Address, script, 118, client, peer)
	send := planABTCHost{node: f.node, chain: chain, from: from, to: to, payer: wallet(), funding: input, height: 119}
	scan := func(c *xap.IndexClient, who xap.BTCMInvoice, points *planRefPoints, want error) planScan {
		t.Helper()
		k := keys(who)
		defer k.Clear()
		observed, finish := planHTTP(t, c, acctScript(t, who.Address, net))
		r, err := readPlanScope(t, observed, who, k, sys, snapshot, prefix, 1, nil, points)
		if !errors.Is(err, want) {
			t.Fatalf("recovery error %v, expected %v", err, want)
		}
		if want != nil && !reflect.DeepEqual(r, planScan{}) {
			t.Fatal("incomplete recovery published a partial state")
		}
		if want == nil && (len(r.byDeployment) != 1 || r.byDeployment[gasID] == nil) {
			t.Fatal("missing GAS recovery")
		}
		finish()
		return r
	}
	pay := func(h *planABTCHost, r planScan, amount int64, state *xap.BTCMAccount) (indexapi.AccountEvent, m.RunPayment, *xap.SignedBTCAccount) {
		t.Helper()
		source := acctScript(t, h.from.Address, net)
		v, a := r.view, r.byDeployment[gasID]
		q := m.Request{Domain: v.Domain, StateRef: v.Ref, From: sha256.Sum256(source),
			To: sha256.Sum256(acctScript(t, h.to.Address, net)), SenderView: h.from.View, RecipientView: h.to.View}
		start := time.Now()
		if state == nil {
			state = restorePlanAccount(t, client, h.payer, source, snapshot)
		}
		if state.Balance(gasID).Cmp(a.available()) != 0 {
			t.Fatal("single endpoint and independent replay disagree")
		}
		restored := time.Now()
		ck(state.PrepareIncome(ctx, account.SendM, gasID))
		confirmed := time.Now()
		base := acctReq(h.funding, accountbtc.Instruction{})
		wanted := xap.BTCMRequest{Mode: account.SendM, Source: state, DeployID: gasID, Amount: acctGas(amount),
			Funding: base.Funding, Budget: base.Budget, Recipient: h.to, GasFee: acctGas(30)}
		draft, err := client.PrepareBTCM(ctx, h.payer, snapshot, wanted)
		ck(err)
		p, err := m.PlanPayment(*draft.Instruction.Private)
		ck(err)
		ck(sys.Verify(v, q, p))
		got, decoded, tx := planCoreOriginal(t, *h, v, p, confirmed, client, draft)
		if got != q || !reflect.DeepEqual(p, decoded) {
			t.Fatal("signed a different payment")
		}
		h.height++
		e := sendAcct(t, f, client, tx, h.height)
		t.Logf("h%d receipts=%d SDK restore=%s accumulation and preparation=%s confirm to indexed=%s",
			h.height, len(a.receipts), restored.Sub(start), confirmed.Sub(restored), time.Since(confirmed))
		if _, err := client.PrepareBTCM(ctx, h.payer, snapshot, wanted); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("reused one-time preparation: %v", err)
		}
		checkAcctFee(t, e, acctGas(30), true)
		checkPlanEvent(t, e, gasID)
		if e.Result.Private.Statement.Intent.Ref != indexapi.Hex(v.Ref) {
			t.Fatal("indexed a different reference")
		}
		h.funding = acctChangeFor(t, source, tx)
		ck(sys.ResetIncome())
		return e, p, tx
	}
	empty := func(height int64) indexapi.AccountStatus {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
		acctReady(t, f, peer, height)
		return acctReady(t, f, client, height)
	}
	old := empty(119)
	oldView := scan(client, from, nil, nil)
	first, original, signed := pay(&send, oldView, 60, nil)
	at120 := acctReady(t, f, peer, 120)
	if !reflect.DeepEqual(acctTx(t, peer, at120, first.TxID), first) {
		t.Fatal("second Indexer missed the original payment")
	}
	scan(peer, from, nil, errPlanRefMissing)
	recovered := restorePlanAccount(t, peer, wallet(), script, snapshot)
	if recovered.Balance(gasID).Cmp(acctGas(40)) != 0 || recovered.State().Ref != first.TxID {
		t.Fatal("single-endpoint recovery missed h119 before maturity")
	}
	t.Log("h120 address feed lacks h119, complete SDK recovery returned 40 from one endpoint")

	// Replace the empty reference block and mine the original signed
	// transaction at its old height. The fee survives but the M debit cannot.
	f.node.call(t, ctx, "", "invalidateblock", []any{old.Head.Hash}, nil)
	now := empty(119)
	if now.Head == old.Head || now.Fees.Cmp(old.Fees) != 0 {
		t.Fatal("failed to replace the empty block or remove the fee")
	}
	if _, err := client.AccountRead(ctx, indexapi.AccountHistoryPath, indexapi.AccountQuery{
		HostQuery: old.HostQuery, Head: old.Head, Owner: hex.EncodeToString(script), Limit: 1}); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("orphaned query remained usable: %v", err)
	}
	replacement := scan(peer, from, nil, nil)
	if oldView.view.Ref == replacement.view.Ref || oldView.lastOwned.Ref != replacement.lastOwned.Ref ||
		!reflect.DeepEqual(oldView.byDeployment, replacement.byDeployment) {
		t.Fatal("only the empty block reference should change")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{first.TxID}}, nil)
	s := acctReady(t, f, client, 120)
	stale := acctTx(t, client, s, first.TxID)
	var raw string
	f.node.call(t, ctx, "", "getrawtransaction", []any{first.TxID, false, s.Head.Hash}, &raw)
	checkAcctFee(t, stale, acctGas(30), false)
	checkPlanEvent(t, stale, gasID)
	if raw != hex.EncodeToString(send.funding.prev) || stale.Block == first.Block || stale.Result.Private != nil ||
		stale.Result.Outcomes[0].Reason != "invalid M proof" {
		t.Fatal("old reference affected the replacement branch or the original bytes changed")
	}
	if _, err := client.BroadcastBTCAccount(ctx, signed); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("SDK did not reject the removed h119 reference: %v", err)
	}
	if state, err := client.RestoreBTCMAt(ctx, send.payer, snapshot, indexapi.Hex(oldView.view.Ref)); state != nil || !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("recovered a reference removed by the empty-block fork: %v", err)
	}
	// Recover h119 from the replacement branch after the fee-only h120.
	replacementAccount := restorePlanAt(t, client, send.payer, script, snapshot, replacement.view.Ref)
	live, accepted, _ := pay(&send, replacement, 60, replacementAccount)
	if original.NF != accepted.NF || original.Seal == accepted.Seal {
		t.Fatal("orphaned debit consumed the marker or the new proof reused a seal")
	}
	t.Log("h121 new h119 reference paid 60 after the old original charged only its fee at h120")

	// The reference audit runs on a stopped test process. The active SDK
	// still uses its normal address endpoint, without a txid or ticker.
	audit := func(height int64, count int) planRefPoints {
		t.Helper()
		dir := t.TempDir()
		cold, stop := liveStart(t, f, chain, gasID, dir)
		status := acctReady(t, f, cold, height)
		stop()
		acctReady(t, f, peer, height)
		refs := auditPlanRefs(t, dir, client, status, script, oldView.view.Ref)
		other := auditPlanRefs(t, dir, peer, status, f.script, oldView.view.Ref)
		if !reflect.DeepEqual(refs, other) || len(refs.points) != count ||
			refs.points[indexapi.Hex(replacement.view.Ref)] != now.Head {
			t.Fatal("unexpected ledger reference set")
		}
		return refs
	}
	another := empty(122)
	one := audit(122, 1)
	scan(client, from, nil, errPlanRefMissing)
	fork := one
	fork.points = maps.Clone(one.points)
	fork.points[indexapi.Hex(replacement.view.Ref)] = old.Head
	scan(client, from, &fork, indexapi.ErrChanged)
	restored := scan(peer, from, &one, nil)
	a := restored.byDeployment[gasID]
	if a.debit.Total().Cmp(acctGas(60)) != 0 || a.debit.Version() != 1 || a.available().Cmp(acctGas(40)) != 0 {
		t.Fatal("wrong first debit after empty block recovery")
	}
	send.payer, send.height = wallet(), 122
	second, next, _ := pay(&send, restored, 40, nil)
	if next.NF == accepted.NF || restored.view.Ref == restored.lastOwned.Ref {
		t.Fatal("second payment did not use the new empty block and independent debit")
	}

	two := audit(123, 2)
	k := keys(from)
	incomplete, err := readPlanScope(t, client, from, k, sys, snapshot, prefix, 1, nil, &one)
	k.Clear()
	if !errors.Is(err, indexapi.ErrChanged) || !reflect.DeepEqual(incomplete, planScan{}) {
		t.Fatal("reused the previous tip's evidence")
	}
	if two.points[indexapi.Hex(restored.view.Ref)] != another.Head {
		t.Fatal("missing second empty block")
	}
	missing := two
	missing.points = maps.Clone(two.points)
	delete(missing.points, indexapi.Hex(restored.view.Ref))
	scan(client, to, &missing, errPlanRefMissing)
	cold, _ := liveStart(t, f, chain, gasID, t.TempDir())
	acctReady(t, f, cold, 123)
	scan(cold, to, nil, errPlanRefMissing)
	both := scan(cold, to, &two, nil)
	b := both.byDeployment[gasID]
	if len(b.receipts) != 2 || b.receipts[0].position != 1 || b.receipts[1].position != 2 ||
		b.receipts[0].note.Amount.Cmp(acctGas(60)) != 0 || b.receipts[1].note.Amount.Cmp(acctGas(40)) != 0 ||
		b.available().Cmp(acctGas(100)) != 0 {
		t.Fatal("incomplete recipient recovery")
	}
	back := planABTCHost{node: f.node, chain: chain, from: to, to: from, payer: f.host, funding: fund, height: 123}
	last, _, _ := pay(&back, both, 100, nil)
	refs := audit(124, 3)
	replay, _ := liveStart(t, f, chain, gasID, t.TempDir())
	for _, c := range []*xap.IndexClient{client, peer, cold, replay} {
		s := acctReady(t, f, c, 124)
		for _, e := range []indexapi.AccountEvent{stale, live, second, last} {
			if !reflect.DeepEqual(acctTx(t, c, s, e.TxID), e) {
				t.Fatalf("incorrect outcome at h%d", e.Block.Height)
			}
		}
		x, y := scan(c, from, &refs, nil), scan(c, to, &refs, nil)
		a, b := x.byDeployment[gasID], y.byDeployment[gasID]
		sdkA := restorePlanAccount(t, c, wallet(), script, snapshot)
		sdkB := restorePlanAccount(t, c, f.host, f.script, snapshot)
		if sdkA.Balance(gasID).Cmp(a.available()) != 0 || sdkB.Balance(gasID).Cmp(b.available()) != 0 ||
			sdkA.State().Ref != last.TxID || sdkB.State().Ref != last.TxID {
			t.Fatal("online SDK disagrees with independent replay across the two empty blocks")
		}
		if x.view.Ref != y.view.Ref || a.debit.Version() != 2 || b.debit.Version() != 1 ||
			a.debit.Total().Cmp(acctGas(100)) != 0 || b.debit.Total().Cmp(acctGas(100)) != 0 ||
			a.available().Cmp(acctGas(100)) != 0 || b.available().Sign() != 0 {
			t.Fatal("wrong final balance, debit or reference")
		}
		checkFeeRange(t, c, indexapi.FeeRangeRequest{Chain: chain.Chain, From: 116, To: 124}, 3500, 12000)
		total := new(big.Int).Set(s.Fees)
		for _, addr := range [][]byte{script, f.script} {
			bal := acctBalance(t, c, s, addr, "gas")
			total.Add(total, bal.Spendable).Add(total, bal.Immature)
		}
		total.Add(total, a.available()).Add(total, b.available())
		if new(big.Int).Sub(s.Fees, initial.Fees).Cmp(acctGas(155)) != 0 ||
			total.Cmp(acctAsset(t, c, s, "gas").Issued) != 0 {
			t.Fatal("wrong supply or fee total")
		}
	}
	t.Logf("rules=%d profile=%s h124: four Indexers agree, references h119 and h122 reconstructed, 60+40 returned as 100, total fees 155 GAS",
		initial.Rules.TickerRule.Version, initial.Rules.MProfile)
}
