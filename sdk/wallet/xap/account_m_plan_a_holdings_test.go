//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"context"
	"fmt"
	"math"
	"math/big"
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
	"github.com/sat20-labs/xaplib/txcore"
)

// Keep all ten balances nonzero across the partial debit, fresh import and
// next two payments. This exercises SendM, not the legacy ToT circuit.
func TestAccountMPlanABTCHoldings(t *testing.T) {
	runPlanHoldings(t, false)
}

func TestAccountMPlanABTCThousand(t *testing.T) {
	runPlanHoldings(t, true)
}

func runPlanHoldings(t *testing.T, large bool) {
	t.Helper()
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
	f := newBTCRegFixture(t)
	sizes := []int{1, 9, 10}
	payments := 7
	if large {
		// The thousand deployments and mints occupy one block each.
		// Bound the existing Indexer step separately from cold catch-up.
		f.indexTimeout = 2 * time.Minute
		sizes = append(sizes, 257, 1000)
		payments = 10
	}
	total := sizes[len(sizes)-1]
	f, chain, c, peer, spend := setupGasOn(t, f, snapshot.VerifierBytes(), 1)
	height := 115
	first := acctReady(t, f, c, int64(height))
	gasID := first.Rules.GasTxID
	universe, _, words, importKeys := freshMAccounts(t)
	payer := func() *xap.HostWallet {
		t.Helper()
		w, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
		ck(err)
		return w
	}
	from, err := payer().BTCMInvoice(chain)
	ck(err)
	to, err := f.host.BTCMInvoice(chain)
	ck(err)
	script := acctScript(t, from.Address, net)
	ck(accountbtc.CheckInvoice(chain, script, from.View, from.Signature))
	ck(accountbtc.CheckInvoice(chain, f.script, to.View, to.Signature))
	keys := func(issuer bool) *xap.PersonalKeys {
		t.Helper()
		if !issuer {
			return importKeys(words, 1)
		}
		k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
		ck(err)
		return k
	}
	scan := func(client *xap.IndexClient, issuer bool) planScan {
		t.Helper()
		k := keys(issuer)
		defer k.Clear()
		invoice := from
		if issuer {
			invoice = to
		}
		if large {
			return scanPlanPages(t, client, invoice, k, sys, snapshot, prefix, indexapi.MaxItems)
		}
		return scanPlanPair(t, client, invoice, k, sys, snapshot, prefix)
	}
	// Submit independent transactions with distinct confirmed inputs.
	// Assert actual inclusion order and the fee for every item.
	mine := func(client *xap.IndexClient, txs []*xap.SignedBTCAccount, fee int64, accepted int) {
		t.Helper()
		start := time.Now()
		var ids []string
		for _, tx := range txs {
			r, err := client.BroadcastBTCAccount(ctx, tx)
			ck(err)
			if r.Result != "submitted" || r.HostTxID != tx.HostTxID() {
				t.Fatal("missing local receipt")
			}
			ids = append(ids, r.HostTxID)
		}
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, ids}, nil)
		height++
		for _, node := range []*xap.IndexClient{client, peer} {
			status := acctReady(t, f, node, int64(height))
			if status.Instance != first.Instance {
				t.Fatal("changed proof profile or instance")
			}
			var last uint32
			for j, id := range ids {
				event := acctTx(t, node, status, id)
				checkAcctFee(t, event, acctGas(fee), j < accepted)
				if event.Block != status.Head || j > 0 && event.Position <= last {
					t.Fatal("incorrect inclusion order")
				}
				last = event.Position
				if j >= accepted && (event.Result.Private != nil || len(event.Result.Outcomes) != 1 ||
					event.Result.Outcomes[0].Reason != "invalid M proof") {
					t.Fatal("wrong repeated version result")
				}
				if fee == 30 && j < accepted {
					checkPlanEvent(t, event, gasID)
				}
			}
		}
		t.Logf("h%d both Indexers: %d of %d accepted, fee=%d each, submit and check=%s",
			height, accepted, len(txs), fee, time.Since(start).Round(time.Millisecond))
	}
	issue := func(req xap.BTCAccountRequest) *xap.SignedBTCAccount {
		t.Helper()
		tx, err := c.SignBTCAccount(ctx, f.host, net, chain, req)
		ck(err)
		return tx
	}
	deposit := func(funding acctSpend, id string, q *big.Int) *xap.SignedBTCAccount {
		t.Helper()
		base := acctReq(funding, accountbtc.Instruction{})
		req, err := c.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{Mode: account.ToM,
			DeployID: id, Amount: q, Recipient: from, Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20)})
		ck(err)
		return issue(req)
	}
	definitions := map[string]xap.BTCMHolding{gasID: {Ticker: "gas", Precision: acctGasPrec}}
	// Check the independently replayed balances, but never supply them,
	// the registry index, or the reference to SDK recovery.
	restore := func(client *xap.IndexClient, s planScan, issuer bool) *xap.BTCMAccount {
		t.Helper()
		w, source := f.host, f.script
		if !issuer {
			w, source = payer(), script
		}
		state := restorePlanAccount(t, client, w, source, snapshot)
		rows, err := state.Holdings()
		ck(err)
		shown := make(map[string]bool, len(rows))
		for j, row := range rows {
			d, ok := definitions[row.DeployID]
			b := s.byDeployment[row.DeployID]
			if !ok || b == nil || shown[row.DeployID] || row.Ticker != d.Ticker || row.Precision != d.Precision ||
				j > 0 && rows[j-1].Ticker >= row.Ticker || row.Balance == nil || row.Balance.Sign() <= 0 ||
				row.Spendable == nil || row.Balance.Cmp(b.available()) != 0 || row.Spendable.Cmp(row.Balance) != 0 {
				t.Fatalf("incorrect SDK holding at row %d", j)
			}
			shown[row.DeployID] = true
		}
		for id, bal := range s.byDeployment {
			left, err := state.Spendable(id)
			ck(err)
			want := bal.available()
			if shown[id] != (want.Sign() > 0) || state.Balance(id).Cmp(want) != 0 || left.Cmp(want) != 0 {
				t.Fatal("SDK and independent scan disagree on a holding")
			}
		}
		return state
	}
	host := func(input acctSpend, issuer bool) planABTCHost {
		h := planABTCHost{node: f.node, chain: chain, from: from, to: to, funding: input, height: height}
		if issuer {
			h.payer, h.from = f.host, to
		} else {
			h.payer = payer()
		}
		return h
	}
	prove := func(client *xap.IndexClient, state *xap.BTCMAccount, s planScan, id string, q *big.Int, h planABTCHost) planADraft {
		t.Helper()
		holding := s.byDeployment[id]
		if holding == nil || len(holding.receipts) == 0 || holding.available().Cmp(q) < 0 {
			t.Fatal("missing recovered funds")
		}
		pos := holding.receipts[0].note.AssetIndex
		draft, _ := sdkPlanDraft(t, client, snapshot, state, h, id, pos, q, s.view)
		return draft
	}
	sign := func(client *xap.IndexClient, draft planADraft, h planABTCHost) *xap.SignedBTCAccount {
		t.Helper()
		p := draft.sign(t, client, h, time.Time{})
		k := keys(true)
		defer k.Clear()
		note, err := p.view.Open(draft.want, p.payment, k.ViewSecret, true)
		ck(err)
		if note.AssetIndex != p.asset || note.Amount.Cmp(p.amount) != 0 {
			t.Fatal("wrong recovered private output")
		}
		return p.tx
	}
	var inputs []acctSpend
	fund := func(n int) {
		t.Helper()
		for range n {
			height++
			inputs = append(inputs, acctFundRecipient(t, f, from.Address, script, height, c, peer))
		}
	}

	one := big.NewInt(1)
	gasAmount := acctGas(100)
	firstCredit := deposit(spend, gasID, gasAmount)
	mine(c, []*xap.SignedBTCAccount{firstCredit}, 20, 1)
	single := scan(c, false)
	if len(single.byDeployment) != 1 {
		t.Fatal("expected just GAS")
	}
	// Pin h116. Obtain a real native input before building the first
	// payment. Its T GAS fee will be funded before the online signature.
	firstAccount := restore(c, single, false)
	fund(1)
	old := prove(c, firstAccount, single, gasID, one, host(inputs[0], false))
	t.Log("proved one minimum GAS unit before the other assets were deployed")

	names := []string{"amber", "clay", "coral", "jade", "ochre", "pearl", "ruby", "slate", "azure"}
	for len(names) < total-1 {
		names = append(names, fmt.Sprintf("plan%04d", len(names)+1))
	}
	limit := new(big.Int).Mul(big.NewInt(math.MaxInt64), big.NewInt(1_000_000_000_000_000_000))
	// Both cases fund each deploy/mint/conversion chain with 10,000 sat.
	width := 10
	if large {
		width = 1
	}
	funds, change := btcTOutputs(t, f, acctChange(t, f, firstCredit), width*len(names), 10_000/int64(width))
	height++
	acctReady(t, f, c, int64(height))
	var deployments, mints, credits []*xap.SignedBTCAccount
	var amounts []*big.Int
	for j, name := range names {
		terms := acctTerms(name, 100)
		if name == "azure" {
			terms.Precision, terms.Supply, terms.MintAmount = 18, limit, limit
		}
		req := acctReq(acctSpend{}, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)})
		req.Funding = funds[width*j : width*(j+1)]
		tx := issue(req)
		deployments = append(deployments, tx)
		definitions[tx.HostTxID()] = xap.BTCMHolding{Ticker: name, Precision: terms.Precision}
		amounts = append(amounts, terms.Supply)
	}
	mine(c, deployments, 10000, len(names))
	transfer := issue(acctReq(change, oneTransfer("gas", acctGas(int64(payments)*30).Int64(), acctGasPrec), []string{from.Address}))
	mine(c, []*xap.SignedBTCAccount{transfer}, 15, 1)
	fund(4)
	for j, name := range names {
		out := txcore.TieredPublicAsset{Ticker: name, Amount: amounts[j]}
		if name == "azure" {
			out.Precision = 18
		}
		ins := accountbtc.Instruction{Operation: envelope.Mint, Ticker: name, GasFee: acctGas(105),
			Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{out}}}}
		mints = append(mints, issue(acctReq(acctChange(t, f, deployments[j]), ins, []string{f.addr})))
	}
	mine(c, mints, 105, len(names))
	fund(payments - len(inputs))
	// Online signing uses the current head. The batches in h125 are
	// unavailable at h130 even if the next block would make them mature.
	acctBlocks(t, f, 130-height)
	pending := acctReady(t, f, c, 130)
	if b := acctBalance(t, c, pending, f.script, names[0]); b.Spendable.Sign() != 0 || b.Immature.Cmp(amounts[0]) != 0 {
		t.Fatal("incorrect pre-maturity balance at h130")
	}
	acctBlocks(t, f, 1)
	height = 131
	mature := acctReady(t, f, c, 131)
	if b := acctBalance(t, c, mature, f.script, names[0]); b.Spendable.Cmp(amounts[0]) != 0 || b.Immature.Sign() != 0 {
		t.Fatal("incorrect mature balance at h131")
	}
	for j, tx := range mints[:8] {
		credits = append(credits, deposit(acctChange(t, f, tx), deployments[j].HostTxID(), amounts[j]))
	}
	mine(c, credits, 20, 8)
	nine := scan(c, false)
	if len(nine.byDeployment) != 9 {
		t.Fatal("expected nine funded deployments")
	}
	// Do not create this draft yet. A prepared terminal proof checks the
	// seal of the reusable GAS credential again when the owner confirms.
	// A rebuild while preparing the other payments would change that seal.
	nineAccount := restore(c, nine, false)
	started := time.Now()
	ck(nineAccount.PrepareIncome(ctx, account.SendM, gasID))
	preparation := time.Since(started)

	azure, amber := deployments[8].HostTxID(), deployments[0].HostTxID()
	lastCredit := deposit(acctChange(t, f, mints[8]), azure, limit)
	mine(c, []*xap.SignedBTCAccount{lastCredit}, 20, 1)
	if large {
		checkPlanBook(t, c, snapshot, lastCredit.HostTxID(), total)
	}
	ten := scan(c, false)
	checkBalances := func(s planScan, count int, gasPaid int64, partial bool) {
		t.Helper()
		if len(s.byDeployment) != count {
			t.Fatalf("got %d holdings, want %d", len(s.byDeployment), count)
		}
		g := s.byDeployment[gasID]
		if g == nil || g.debit.Version() != uint64(gasPaid) || g.debit.Total().Cmp(big.NewInt(gasPaid)) != 0 ||
			g.available().Cmp(new(big.Int).Sub(gasAmount, big.NewInt(gasPaid))) != 0 {
			t.Fatal("wrong GAS position")
		}
		for j, tx := range deployments[:count-1] {
			a := s.byDeployment[tx.HostTxID()]
			want, version := amounts[j], uint64(0)
			if partial && j == 8 {
				want, version = one, 1
			}
			pos := uint64(j + 1)
			if j >= 9 {
				pos++ // the partial azure transfer credited the issuer first
			}
			if a == nil || len(a.receipts) != 1 || a.receipts[0].note.AssetIndex != j+1 || a.receipts[0].position != pos ||
				a.receipts[0].note.Amount.Cmp(amounts[j]) != 0 || a.available().Cmp(want) != 0 || a.debit.Version() != version {
				t.Fatalf("wrong balance, receipt or debit for %s", names[j])
			}
		}
	}
	checkBalances(ten, 10, 0, false)
	tenAccount := restore(c, ten, false)
	recent := prove(c, tenAccount, ten, gasID, one, host(inputs[2], false))
	versions := []planADraft{old, {}, recent}
	azureHost := host(inputs[len(sizes)], false)
	partial := prove(c, tenAccount, ten, azure, new(big.Int).Sub(limit, one), azureHost)
	mine(c, []*xap.SignedBTCAccount{sign(c, partial, azureHost)}, 30, 1)
	checkBalances(scan(peer, false), 10, 0, true)
	t.Log("partial P=18 debit left one minimum unit in the tenth holding")

	// The original GAS credential remains live across the other debit and
	// all subsequent real, confirmed conversions. The block grouping leaves
	// the final reference at H=141, inside the fixed E=142 fixture.
	credited := 9
	for _, target := range sizes[3:] {
		for credited < target-1 {
			// Fit the final 743 conversions in two blocks before E.
			n := min(375, target-1-credited)
			start := time.Now()
			credits = credits[:0]
			for range n {
				j := credited
				tx := deposit(acctChange(t, f, mints[j]), deployments[j].HostTxID(), amounts[j])
				credits = append(credits, tx)
				credited++
				if len(credits)%50 == 0 || len(credits) == n {
					t.Logf("h%d prepared %d/%d conversions in %s", height+1, len(credits), n, time.Since(start).Round(time.Second))
				}
			}
			mine(c, credits, 20, n)
		}
		more := scan(peer, false)
		checkBalances(more, target, 0, true)
		versions = append(versions, prove(c, restore(c, more, false), more, gasID, one, host(inputs[len(versions)], false)))
		t.Logf("h%d recovered %d funded deployments and proved GAS from the h116 credential", height, target)
	}

	versions[1], _ = sdkPreparedDraft(t, c, snapshot, nineAccount, host(inputs[1], false),
		gasID, 0, one, nine.view, preparation)
	t.Logf("h%d consumed the h132 GAS preparation after the other debit and growth to %d holdings", height, total)

	// Independently funded originals use the same payer, recipient,
	// amount and debit version, with different historical references.
	var same []*xap.SignedBTCAccount
	for j, p := range versions {
		for _, prior := range versions[:j] {
			if p.payment.NF != prior.payment.NF || p.view.Ref == prior.view.Ref || p.payment.Seal == prior.payment.Seal {
				t.Fatal("changed the GAS version or reused a seal or historical reference")
			}
		}
		tx := sign(c, p, host(inputs[j], false))
		if j > 0 && (len(same[0].Bytes()) != len(tx.Bytes()) || same[0].VBytes() != tx.VBytes()) {
			t.Fatal("number of holdings changed the signed size")
		}
		same = append(same, tx)
	}
	mine(c, same, 30, 1)
	ck(sys.ResetIncome())
	cold, _ := liveStart(t, f, chain, gasID, t.TempDir())
	restored := scan(cold, false)
	checkBalances(restored, total, 1, true)
	t.Logf("%v holdings, each signed=%d B, %d vB, first reference accepted and %d competing versions fee only",
		sizes, len(same[0].Bytes()), same[0].VBytes(), len(same)-1)

	// Restore from one endpoint. For every payment clear all credentials
	// and rebuild from the chosen deployment's receipt alone.
	var fresh []*xap.SignedBTCAccount
	ids := []string{amber, gasID, azure}
	if large {
		ids = append(ids, deployments[len(deployments)-1].HostTxID())
	}
	coldAccount := restore(cold, restored, false)
	for j, id := range ids {
		ck(sys.ResetIncome())
		h := host(inputs[1+len(same)+j], false)
		p := prove(cold, coldAccount, restored, id, one, h)
		if id == gasID && p.payment.NF == old.payment.NF || id == azure && p.payment.NF == partial.payment.NF {
			t.Fatal("cold wallet reused a spent marker")
		}
		fresh = append(fresh, sign(cold, p, h))
	}
	mine(cold, fresh, 30, len(ids))
	ck(sys.ResetIncome())
	payerEnd := scan(cold, false)
	received := scan(peer, true)
	if payerEnd.view.Ref != received.view.Ref {
		t.Fatal("payer and payee reconstructed different roots")
	}
	assert := func(s planScan, id string, balance, debit *big.Int, n uint64) {
		t.Helper()
		a := s.byDeployment[id]
		if a == nil || a.available().Cmp(balance) != 0 || a.debit.Version() != n || a.debit.Total().Cmp(debit) != 0 {
			t.Fatalf("wrong balance or debit for %s", id)
		}
	}
	zero, two := new(big.Int), big.NewInt(2)
	assert(payerEnd, gasID, new(big.Int).Sub(gasAmount, two), two, 2)
	assert(payerEnd, amber, big.NewInt(99), one, 1)
	assert(payerEnd, azure, zero, limit, 2)
	for j := 1; j < len(deployments); j++ {
		if j == 8 {
			continue
		}
		id := deployments[j].HostTxID()
		if large && j == len(deployments)-1 {
			assert(payerEnd, id, big.NewInt(99), one, 1)
			assert(received, id, one, zero, 0)
		} else {
			assert(payerEnd, id, amounts[j], zero, 0)
		}
	}
	assert(received, gasID, two, zero, 0)
	assert(received, amber, one, zero, 0)
	assert(received, azure, limit, zero, 0)
	t.Logf("h%d cold HD import paid %d assets, %d other holdings unchanged", height, len(ids), total-len(ids))

	// The recipient is the original issuer. Only that address sees both
	// subsequent self transfers, so the other wallet stays pinned here.
	input := acctChange(t, f, transfer)
	for n := int64(1); n <= 2; n++ {
		ck(sys.ResetIncome())
		h := host(input, true)
		p := prove(cold, restore(cold, received, true), received, azure, limit, h)
		tx := sign(cold, p, h)
		mine(cold, []*xap.SignedBTCAccount{tx}, 30, 1)
		input = acctChange(t, f, tx)
		received = scan(peer, true)
		assert(received, azure, limit, new(big.Int).Mul(limit, big.NewInt(n)), uint64(n))
	}
	ck(sys.ResetIncome())
	replayed, _ := liveStart(t, f, chain, gasID, t.TempDir())
	recovered := scan(replayed, true)
	if recovered.view.Ref != received.view.Ref || len(recovered.byDeployment) != len(ids) {
		t.Fatal("replay diverged after self transfers")
	}
	restore(replayed, recovered, true)
	restore(replayed, payerEnd, false)
	assert(recovered, azure, limit, new(big.Int).Mul(limit, two), 2)
	assert(recovered, gasID, two, zero, 0)
	assert(recovered, amber, one, zero, 0)
	if large {
		assert(recovered, ids[3], one, zero, 0)
	}
	// All mints have matured. This fixture has no burns, in-flight
	// transfers or withdrawals, and only these two accounts hold assets.
	if !large && height != 138 || large && height != 141 {
		t.Fatalf("unexpected final height %d", height)
	}
	fees := int64(len(names)*(10000+105) + total*20 + 15 + (payments+2)*30)
	for _, client := range []*xap.IndexClient{c, peer, cold, replayed} {
		s := acctReady(t, f, client, int64(height))
		if new(big.Int).Sub(s.Fees, first.Fees).Cmp(acctGas(fees)) != 0 ||
			acctBalance(t, client, s, script, "gas").Spendable.Sign() != 0 {
			t.Fatal("missing or duplicated fees")
		}
		for _, name := range append([]string{"gas"}, names...) {
			a := acctAsset(t, client, s, name)
			total := new(big.Int)
			for _, address := range [][]byte{script, f.script} {
				b := acctBalance(t, client, s, address, name)
				if b.Immature.Sign() != 0 {
					t.Fatal("unexpected immature balance")
				}
				total.Add(total, b.Spendable)
			}
			for _, wallet := range []planScan{payerEnd, recovered} {
				if b := wallet.byDeployment[a.TxID]; b != nil {
					total.Add(total, b.available())
				}
			}
			if name == "gas" {
				total.Add(total, s.Fees)
			}
			if total.Cmp(a.Issued) != 0 {
				t.Fatalf("supply mismatch for %s", name)
			}
		}
	}
	t.Logf("h%d two self transfers of %d-bit maximum, cumulative debit=%s, balance unchanged; %d supplies and %d GAS fees agree on four Indexers",
		height, limit.BitLen(), recovered.byDeployment[azure].debit.Total(), total, fees)
}

// Check a real accepted conversion before and after changing unrelated
// public registrations. The count and the converted asset stay fixed.
func checkPlanBook(t *testing.T, c *xap.IndexClient, sys *m.SnapshotSystem, id string, count int) {
	t.Helper()
	ctx := context.Background()
	status, err := c.AccountStatus(ctx)
	if err != nil || !status.Ready {
		t.Fatalf("registry not ready: %v", err)
	}
	event := acctTx(t, c, status, id)
	if event.Result.Private == nil || !event.Result.Accepted() {
		t.Fatal("missing confirmed conversion")
	}
	st := event.Result.Private.Statement
	q := indexapi.AccountQuery{HostQuery: status.HostQuery, Head: status.Head, Limit: indexapi.MaxItems}
	var assets []account.Asset
	for {
		page, err := c.AccountRead(ctx, indexapi.AccountRegistryPath, q)
		if err != nil {
			t.Fatal(err)
		}
		assets = append(assets, page.Registry...)
		if page.Next == "" {
			break
		}
		q.After = page.Next
	}
	if len(assets) != count || st.Intent.Count != uint64(count) || st.Intent.Mode != account.ToM || st.Intent.Index != 9 {
		t.Fatal("wrong confirmed conversion or deployment order")
	}
	check := func(want bool) {
		t.Helper()
		if err := sys.VerifyM(st, assets); (err == nil) != want {
			t.Fatalf("unexpected conversion verification for registry, want %t: %v", want, err)
		}
	}
	check(true)
	assets[1], assets[2] = assets[2], assets[1]
	check(false)
	assets[1], assets[2] = assets[2], assets[1]
	check(true)
	original := assets[1].Terms.Supply
	assets[1].Terms.Supply = new(big.Int).Lsh(original, 1)
	check(false)
	assets[1].Terms.Supply = original
	check(true)
	t.Log("confirmed T to M conversion rejected on changed registration order or supply with the same count")
}
