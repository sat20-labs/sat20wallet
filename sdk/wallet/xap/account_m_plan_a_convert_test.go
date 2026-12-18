//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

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

// §§4.2-4.3. The same debit version competes across M and T outputs.
// The T recipient has never needed an M binding. Use a nonzero asset
// index so a single-item Count cannot be mistaken for a registry size.
func TestAccountMPlanABTCConvert(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	prefix := planLongPrefix(t)
	sys := regtestIncomeSystem(t)
	conversion, err := m.NewSnapshotSystem(1)
	ck(err)
	snapshot, err := sys.PlanConversions(conversion)
	ck(err)
	f, chain, client, peer, spend := setupAccountGas(t, snapshot.VerifierBytes())
	start := acctReady(t, f, client, 115)
	gas := start.Rules.GasTxID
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
	owner, target := sha256.Sum256(script), sha256.Sum256(f.script)
	issue := func(req xap.BTCAccountRequest, h int) indexapi.AccountEvent {
		t.Helper()
		signed, err := client.SignBTCAccount(ctx, f.host, net, chain, req)
		ck(err)
		e := sendAcct(t, f, client, signed, h)
		checkAcctFee(t, e, req.Instruction.GasFee, true)
		spend = acctChange(t, f, signed)
		return e
	}
	terms := acctTerms("amber", 100)
	asset := issue(acctReq(spend, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}), 116).TxID
	issue(acctReq(spend, oneTransfer("gas", acctGas(160).Int64(), acctGasPrec), []string{from.Address}), 117)
	var funds []acctSpend
	for _, h := range []int{118, 119, 120, 121, 123, 124} {
		if h == 123 {
			issue(acctReq(spend, acctMint("amber", 100, acctGas(105)), []string{f.addr}), 122)
		}
		funds = append(funds, acctFundRecipient(t, f, from.Address, script, h, client, peer))
	}
	acctBlocks(t, f, 4)
	acctReady(t, f, client, 128)
	base := acctReq(spend, accountbtc.Instruction{})
	deposit, err := client.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{
		Mode: account.ToM, DeployID: asset, Amount: big.NewInt(100), Recipient: from,
		Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20)})
	ck(err)
	issue(deposit, 129)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	empty := acctReady(t, f, client, 130)

	scan := func(c *xap.IndexClient, h int64, facts *planRefPoints, wantErr error) planScan {
		t.Helper()
		acctReady(t, f, c, h)
		observed, finish := planHTTP(t, c, script)
		started := time.Now()
		k := importKeys(words, 1)
		defer k.Clear()
		state, err := readPlanScope(t, observed, from, k, sys, snapshot, prefix, 1, nil, facts)
		finish()
		if !errors.Is(err, wantErr) || wantErr != nil && !reflect.DeepEqual(state, planScan{}) {
			t.Fatalf("h%d scan got %v, want %v and no partial wallet on error", h, err, wantErr)
		}
		t.Logf("h%d payer import and scan=%s", h, time.Since(started))
		return state
	}
	balance := func(scan planScan, version uint64, paid int64) *planBalance {
		t.Helper()
		a := scan.byDeployment[asset]
		if a == nil || len(scan.byDeployment) != 1 || a.debit.Version() != version ||
			a.debit.Total().Cmp(big.NewInt(paid)) != 0 || a.available().Cmp(big.NewInt(100-paid)) != 0 ||
			len(a.receipts) != 1 || a.receipts[0].note.AssetIndex != 1 || a.receipts[0].position != 0 {
			t.Fatal("wrong converted balance, asset, version or private credit count")
		}
		return a
	}
	initial := scan(client, 130, nil, nil)
	a := balance(initial, 0, 0)
	host := planABTCHost{node: f.node, chain: chain, payer: wallet(), from: from, to: to, height: 130}
	request := func(v m.RunView) m.Request {
		return m.Request{Domain: v.Domain, StateRef: v.Ref, From: owner, To: target, SenderView: from.View, RecipientView: to.View}
	}
	source := restorePlanAccount(t, client, host.payer, script, snapshot)
	if source.Balance(asset).Cmp(big.NewInt(100)) != 0 {
		t.Fatal("SDK did not restore the initial deposit")
	}
	// Both competing candidates use the same private income credential.
	// The public conversion and the private payment have distinct seals.
	started := time.Now()
	ck(source.PrepareIncome(ctx, account.ToT, asset))
	confirmed := time.Now()
	seed := acctReq(funds[0], accountbtc.Instruction{})
	convert, err := client.PrepareBTCM(ctx, host.payer, snapshot, xap.BTCMRequest{
		Source: source, Mode: account.ToT, DeployID: asset, Amount: big.NewInt(40),
		Recipient: xap.BTCMInvoice{Address: to.Address}, GasFee: acctGas(25), Funding: seed.Funding, Budget: seed.Budget})
	ck(err)
	p, err := m.PlanPayment(*convert.Instruction.Private)
	ck(err)
	req := request(initial.view)
	req.RecipientView = from.View
	k := importKeys(words, 1)
	ck(sys.Verify(initial.view, req, p))
	if _, err := initial.view.Open(req, p, k.ViewSecret, true); err == nil {
		t.Fatal("conversion unexpectedly has a private credit")
	}
	signPublic := func(coin acctSpend, index uint32, amount int64, addr string, online bool) *xap.SignedBTCAccount {
		t.Helper()
		prev := boundaryTx(t, coin.prev)
		point := wire.OutPoint{Hash: prev.TxHash(), Index: coin.vout}
		intent := planMIntent(t, host, initial.view, p, point, script, acctScript(t, addr, net))
		intent.Mode, intent.Index, intent.Amount, intent.Recipient = account.ToT, index, big.NewInt(amount), from.View
		ins := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: acctGas(25), Private: &intent}
		draft := acctReq(coin, ins, []string{addr})
		var tx *xap.SignedBTCAccount
		var err error
		if online {
			tx, err = client.SignBTCAccount(ctx, host.payer, net, chain, convert)
		} else {
			tx, err = xap.SignBTCAccount(ctx, host.payer, net, chain, draft)
		}
		ck(err)
		raw := boundaryTx(t, tx.Bytes())
		resolved, err := accountbtc.Resolve(raw, []*wire.TxOut{prev.TxOut[coin.vout]}, chain, 131, draft.MaxCarrierBytes)
		ck(err)
		if resolved.TxID != tx.HostTxID() || !resolved.MatchIntent(&intent) {
			t.Fatal("signed public conversion differs from the requested one")
		}
		return tx
	}
	k.Clear()
	valid := signPublic(funds[0], 1, 40, to.Address, true)
	signedAt := time.Now()
	var verdict []struct {
		Allowed bool   `json:"allowed"`
		ID      string `json:"txid"`
		Size    int64  `json:"vsize"`
	}
	f.node.call(t, ctx, "", "testmempoolaccept", []any{[]string{hex.EncodeToString(valid.Bytes())}}, &verdict)
	if len(verdict) != 1 || !verdict[0].Allowed || verdict[0].ID != valid.HostTxID() || verdict[0].Size != valid.VBytes() {
		t.Fatal("Core did not accept the signed ToT candidate")
	}
	t.Logf("ToT accumulation and preparation=%s confirmation through signed check=%s through Core verdict=%s material=%d signed=%d vsize=%d",
		confirmed.Sub(started), signedAt.Sub(confirmed), time.Since(confirmed), p.Size(), len(valid.Bytes()), valid.VBytes())
	// Check the mode distinction with even the two viewing keys held
	// constant. This fixture uses the same signed data fields as SendM.
	point := wire.OutPoint{Hash: boundaryTx(t, funds[0].prev).TxHash(), Index: funds[0].vout}
	hidden := planMIntent(t, host, initial.view, p, point, script, f.script)
	hidden.Recipient = from.View
	plain, err := m.PlanPayment(hidden)
	ck(err)
	if sys.Verify(initial.view, req, plain) == nil {
		t.Fatal("conversion proof also verified without disclosure")
	}
	private := func(src *xap.BTCMAccount, v m.RunView, a *planBalance, q int64, funding acctSpend, h int) planASpend {
		t.Helper()
		started := time.Now()
		ck(src.PrepareIncome(ctx, account.SendM, asset))
		confirmed := time.Now()
		k := importKeys(words, 1)
		defer k.Clear()
		over := new(big.Int).Add(a.available(), big.NewInt(1))
		if _, err := sys.Pay(v, request(v), a.debit, k.ViewSecret, 1, over); err == nil || err.Error() != "insufficient authenticated income" {
			t.Fatalf("expected rejection above remaining balance, got %v", err)
		}
		base := acctReq(funding, accountbtc.Instruction{})
		draft, err := client.PrepareBTCM(ctx, host.payer, snapshot, xap.BTCMRequest{
			Source: src, Mode: account.SendM, DeployID: asset, Amount: big.NewInt(q), Recipient: to,
			Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(30)})
		ck(err)
		proof, err := m.PlanPayment(*draft.Instruction.Private)
		ck(err)
		ck(sys.Verify(v, request(v), proof))
		hst := host
		hst.funding, hst.height = funding, h
		got, decoded, signed := planCoreOriginal(t, hst, v, proof, confirmed, client, draft)
		if got != request(v) || !reflect.DeepEqual(proof, decoded) {
			t.Fatal("wrong private transfer after conversion")
		}
		t.Logf("SendM amount=%d prepared in %s", q, confirmed.Sub(started))
		return planASpend{view: v, payment: proof, tx: signed, asset: 1, amount: big.NewInt(q)}
	}
	rival := private(source, initial.view, a, 50, funds[1], 130)
	if p.NF != rival.payment.NF || p.Seal == rival.payment.Seal {
		t.Fatal("ToT and SendM did not compete for the same debit version")
	}
	ck(sys.ResetIncome())

	// Give every candidate its own real prevout and signature. The first
	// three must fail their business checks before the shared NF is used.
	invalid := []*xap.SignedBTCAccount{
		signPublic(funds[2], 1, 41, to.Address, false),
		signPublic(funds[3], 0, 40, to.Address, false),
		signPublic(funds[4], 1, 40, from.Address, false),
	}
	for _, candidate := range append(invalid, valid, rival.tx) {
		reply, err := client.BroadcastBTCAccount(ctx, candidate)
		ck(err)
		if reply.HostTxID != candidate.HostTxID() || reply.Result != "submitted" {
			t.Fatal("failed to submit the original")
		}
	}
	mine := func(first, second *xap.SignedBTCAccount) indexapi.AccountStatus {
		t.Helper()
		ids := []string{invalid[0].HostTxID(), invalid[1].HostTxID(), invalid[2].HostTxID(), first.HostTxID(), second.HostTxID()}
		started := time.Now()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, ids}, nil)
		var tip indexapi.AccountStatus
		for _, node := range []*xap.IndexClient{client, peer} {
			status := acctReady(t, f, node, 131)
			if tip.Ready && tip.Head != status.Head {
				t.Fatal("different branches")
			}
			tip = status
			var pos uint32
			for j, id := range ids {
				e := acctTx(t, node, status, id)
				if e.Block != status.Head || e.Position <= pos {
					t.Fatal("wrong order on replacement branch")
				}
				pos = e.Position
				cost := int64(25)
				if id == rival.tx.HostTxID() {
					cost = 30
					checkPlanEvent(t, e, gas)
				}
				checkAcctFee(t, e, acctGas(cost), j == 3)
				r := e.Result
				if j != 3 {
					if r.Private != nil || len(r.Changes) != 1 || len(r.Outcomes) != 1 || r.Outcomes[0].Reason != "invalid M proof" {
						t.Fatal("failed conversion or competing debit changed the ledger")
					}
					continue
				}
				if id != valid.HostTxID() {
					continue
				}
				if r.Private == nil || r.Private.Credit != nil || r.Private.Debit == nil || len(r.Changes) != 2 ||
					r.Changes[1].Owner != hex.EncodeToString(f.script) || r.Changes[1].DeployID != asset || r.Changes[1].Delta.Cmp(big.NewInt(40)) != 0 {
					t.Fatal("conversion did not create exactly the intended public credit")
				}
				decoded, err := m.PlanPayment(r.Private.Statement.Intent)
				ck(err)
				if !reflect.DeepEqual(decoded, p) {
					t.Fatal("conversion used different proof data")
				}
			}
			want := int64(0)
			if first == valid {
				want = 40
			}
			// Deploy 10000 + public transfer 15 + mint 105 + deposit 20
			// + four conversions 100 + private transfer 30.
			if acctBalance(t, node, status, f.script, "amber").Spendable.Cmp(big.NewInt(want)) != 0 ||
				acctBalance(t, node, status, script, "gas").Spendable.Cmp(acctGas(30)) != 0 ||
				new(big.Int).Sub(status.Fees, start.Fees).Cmp(acctGas(10270)) != 0 {
				t.Fatal("wrong public proceeds or fees after branch selection")
			}
			page, err := node.AccountRead(ctx, indexapi.AccountBalancePath, indexapi.AccountQuery{
				HostQuery: status.HostQuery, Head: status.Head, Owner: hex.EncodeToString(f.script), Limit: 1})
			ck(err)
			if (page.Private == nil) != (first == valid) {
				t.Fatal("unexpected private binding for the recipient")
			}
		}
		t.Logf("h131 ToT won=%v, 3 mismatches and conflicting debit charged only, local mining through two Indexer checks=%s", first == valid, time.Since(started))
		return tip
	}
	old := mine(rival.tx, valid)
	if _, err := client.BroadcastBTCAccount(ctx, valid); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("expected a spent debit marker before submitting the old conversion: %v", err)
	}
	winner := restorePlanAccount(t, peer, wallet(), script, snapshot)
	if winner.Balance(asset).Cmp(big.NewInt(50)) != 0 || winner.State().Ref != rival.tx.HostTxID() {
		t.Fatal("SDK did not recover the first branch's private debit")
	}
	// The original funding is spent. A separate unspent prevout isolates
	// the already-used debit marker as the reason to refuse a new signature.
	stale := convert
	stale.Funding = acctReq(funds[5], accountbtc.Instruction{}).Funding
	again := *stale.Instruction.Private
	again.Funding = envelope.OutPointBytes(wire.OutPoint{Hash: boundaryTx(t, funds[5].prev).TxHash(), Index: funds[5].vout})
	stale.Instruction.Private = &again
	if tx, err := client.SignBTCAccount(ctx, host.payer, net, chain, stale); tx != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("online signer accepted an already used debit or failed for a different reason: %v", err)
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{old.Head.Hash}, nil)
	var commonHash string
	f.node.call(t, ctx, "", "getbestblockhash", nil, &commonHash)
	if commonHash != empty.Head.Hash || f.node.tip(t, ctx) != 130 {
		t.Fatal("Core did not return to the common empty block")
	}
	// A shorter copy of the same prefix alone cannot establish a fork.
	// Keep the ledger unpublished until the replacement block exists.
	for _, node := range []*xap.IndexClient{client, peer} {
		pending, err := node.AccountStatus(ctx)
		ck(err)
		if pending.Ready || pending.Fees != nil || pending.Head != old.Head || pending.Reason != "indexing_or_reorganizing" {
			t.Fatal("published or discarded the old ledger while Core exposed only its prefix")
		}
		_, err = node.AccountRead(ctx, indexapi.AccountTxPath, indexapi.AccountQuery{
			HostQuery: old.HostQuery, Head: old.Head, TxID: rival.tx.HostTxID()})
		if !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("old payment remained queryable during the shorter view: %v", err)
		}
	}
	t.Log("h130 common prefix withheld fees and payments on both Indexers")
	current := mine(valid, rival.tx)
	if old.Head == current.Head {
		t.Fatal("expected a different winning payment")
	}
	scan(peer, 131, nil, errPlanRefMissing)
	currentAccount := restorePlanAccount(t, peer, wallet(), script, snapshot)
	if currentAccount.Balance(asset).Cmp(big.NewInt(60)) != 0 || currentAccount.State().Ref != valid.HostTxID() {
		t.Fatal("replacement conversion did not replace the old private debit in SDK recovery")
	}
	// With no auxiliary data the pinned mature point becomes H=130
	// at H=136. Neither the txid nor H=130 is passed to the scanner.
	acctBlocks(t, f, 5)
	cold, _ := liveStart(t, f, chain, gas, t.TempDir())
	restored := scan(cold, 136, nil, nil)
	recovered := balance(restored, 1, 40)
	if restored.lastOwned.Ref == initial.view.Ref || restored.view.Ref == restored.lastOwned.Ref {
		t.Fatal("expected a new debit reference followed by empty blocks")
	}
	t.Log("h136 cold single endpoint reconstructed empty h130, debit 40, version 1, balance 60")
	// Spend against the covered block containing that debit. The later
	// empty heads do not invalidate a still-canonical reference.
	acctReady(t, f, client, 136)
	selected := restorePlanAt(t, cold, wallet(), script, snapshot, restored.lastOwned.Ref)
	if selected.State() != currentAccount.State() || selected.Balance(asset).Cmp(currentAccount.Balance(asset)) != 0 {
		t.Fatal("cold selection of h131 did not retain the public conversion")
	}
	next := private(selected, restored.lastOwned, recovered, 60, funds[5], 136)
	if next.payment.NF == p.NF {
		t.Fatal("successful conversion did not advance the debit version")
	}
	submitted := time.Now()
	e := sendAcct(t, f, client, next.tx, 137)
	checkAcctFee(t, e, acctGas(30), true)
	checkPlanEvent(t, e, gas)
	t.Logf("h137 remaining 60 paid, submission through settlement=%s", time.Since(submitted))
	ck(sys.ResetIncome())
	// Prove that the public side can actually be spent by the original
	// recipient. This debit is ordinary T and cannot create another M leaf.
	issue(acctReq(spend, oneTransfer("amber", 40, 0), []string{from.Address}), 138)
	dir := t.TempDir()
	oracle, stop := liveStart(t, f, chain, gas, dir)
	tip := acctReady(t, f, oracle, 138)
	stop()
	verified := auditPlanActions(t, f, dir, tip)
	if len(verified.audit.order) != 3 || verified.points[indexapi.Hex(initial.view.Ref)] != empty.Head {
		t.Fatal("unexpected number of M actions or missing empty reference")
	}
	// The earlier empty block is no longer the mature point at h138.
	scan(client, 138, nil, errPlanRefMissing)
	replay, _ := liveStart(t, f, chain, gas, t.TempDir())
	for _, node := range []*xap.IndexClient{client, peer, cold, replay} {
		status := acctReady(t, f, node, 138)
		end := scan(node, 138, &verified, nil)
		balance(end, 2, 100)
		src := restorePlanAccount(t, node, wallet(), script, snapshot)
		rcv := restorePlanAccount(t, node, f.host, f.script, snapshot)
		if src.Balance(asset).Sign() != 0 || rcv.Balance(asset).Cmp(big.NewInt(60)) != 0 {
			t.Fatal("single-endpoint recovery disagrees with the private re-spend")
		}
		key, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
		ck(err)
		dest, err := readPlanScope(t, node, to, key, sys, snapshot, prefix, 1, nil, &verified)
		key.Clear()
		ck(err)
		b := dest.byDeployment[asset]
		if end.view.Ref != dest.view.Ref || len(dest.byDeployment) != 1 || b == nil || len(b.receipts) != 1 ||
			b.receipts[0].position != 1 || b.debit.Version() != 0 || b.available().Cmp(big.NewInt(60)) != 0 ||
			acctBalance(t, node, status, script, "amber").Spendable.Cmp(big.NewInt(40)) != 0 ||
			acctBalance(t, node, status, f.script, "amber").Spendable.Sign() != 0 ||
			acctAsset(t, node, status, "amber").Issued.Cmp(big.NewInt(100)) != 0 ||
			new(big.Int).Sub(status.Fees, start.Fees).Cmp(acctGas(10315)) != 0 {
			t.Fatal("cold replay disagrees on conversion, remaining private payment or total fees")
		}
		total := new(big.Int).Set(status.Fees)
		for _, addr := range [][]byte{script, f.script} {
			bal := acctBalance(t, node, status, addr, "gas")
			total.Add(total, bal.Spendable).Add(total, bal.Immature)
		}
		if total.Cmp(acctAsset(t, node, status, "gas").Issued) != 0 || acctBalance(t, node, status, script, "gas").Spendable.Sign() != 0 {
			t.Fatal("GAS supply or fee payer balance changed")
		}
	}
	t.Logf("rules=%d profile=%s h138 four Indexers agree, amber T=40 after actual re-spend, M=60, payer D=100 n=2, fees 10315 GAS", start.Rules.TickerRule.Version, start.Rules.MProfile)
}
