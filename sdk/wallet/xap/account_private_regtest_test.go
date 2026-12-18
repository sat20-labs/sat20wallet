//go:build xap_account_regtest && xap_m_account_research

package xap_test

import (
	"context"
	"errors"
	"flag"
	"math"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
)

var requireMCapacity = flag.Bool("xap.m-capacity", false, "require fresh debits above the snapshot circuit capacity")

func TestAccountBTCRegtestPrivate(t *testing.T) {
	if *interruptWriter {
		runInterruptedWriter(t)
		return
	}
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	sys, err := m.NewSnapshotSystem(9)
	if err != nil {
		t.Fatal(err)
	}
	f, xctx, c, watch, spend := setupAccountGas(t, sys.VerifierBytes())
	height := 115
	addr, restore := offlineBTCAccount(t)
	script := acctScript(t, addr, net)
	invoice, err := restore().BTCMInvoice(xctx)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := f.host.BTCMInvoice(xctx)
	if err != nil {
		t.Fatal(err)
	}
	if accountbtc.CheckInvoice(xctx, f.script, invoice.View, invoice.Signature) == nil {
		t.Fatal("recipient viewed under a different P2TR script")
	}
	submit := func(tx *xap.SignedBTCAccount, fee int64, success bool) indexapi.AccountEvent {
		t.Helper()
		height++
		event := sendAcct(t, f, c, tx, height)
		checkAcctFee(t, event, acctGas(fee), success)
		peer := acctTx(t, watch, acctReady(t, f, watch, int64(height)), event.TxID)
		if peer.Result.Accepted() != success || peer.Result.Fee.Cmp(event.Result.Fee) != 0 {
			t.Fatal("two services disagree")
		}
		return event
	}
	sendT := func(ins accountbtc.Instruction, recipients ...string) string {
		t.Helper()
		tx, err := c.SignBTCAccount(ctx, f.host, net, xctx, acctReq(spend, ins, recipients))
		if err != nil {
			t.Fatal(err)
		}
		event := submit(tx, ins.GasFee.Int64()/100, true)
		spend = acctChange(t, f, tx)
		return event.TxID
	}
	advance := func(n int) { acctBlocks(t, f, n); height += n; acctReady(t, f, c, int64(height)) }
	issue := func(name string, amount *big.Int, precision uint8) string {
		t.Helper()
		terms := asset.PublicDeployTerms{Ticker: name, Supply: amount, MintAmount: amount,
			Precision: precision, MintChain: xctx.Chain, SelfMint: true}
		id := sendT(accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)})
		advance(5)
		mint := accountbtc.Instruction{Operation: envelope.Mint, Ticker: name, GasFee: acctGas(105),
			Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{{
				Ticker: name, Amount: amount, Precision: precision,
			}}}}}
		sendT(mint, f.addr)
		advance(6)
		return id
	}
	id := issue("amber", big.NewInt(100), 0)
	sendT(oneTransfer("gas", 30000, 2), addr)
	fee := func(mode account.MMode) int64 {
		return map[account.MMode]int64{account.ToM: 20, account.SendM: 30, account.ToT: 25}[mode]
	}
	prepare := func(w *xap.HostWallet, snapshot *xap.BTCMAccount, in acctSpend, mode account.MMode, to xap.BTCMInvoice, deploy string, n *big.Int) xap.BTCAccountRequest {
		t.Helper()
		base := acctReq(in, accountbtc.Instruction{})
		req, err := c.PrepareBTCM(ctx, w, sys, xap.BTCMRequest{Source: snapshot, Mode: mode, DeployID: deploy, Amount: n, Recipient: to,
			Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(fee(mode))})
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	sign := func(w *xap.HostWallet, req xap.BTCAccountRequest) *xap.SignedBTCAccount {
		t.Helper()
		tx, err := c.SignBTCAccount(ctx, w, net, xctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	deposit := func(to xap.BTCMInvoice, deploy string, n *big.Int) {
		t.Helper()
		tx := sign(f.host, prepare(f.host, nil, spend, account.ToM, to, deploy, n))
		event := submit(tx, 20, true)
		if event.Result.Private == nil || event.Result.Private.Credit == nil || event.Result.Private.Debit != nil ||
			len(event.Result.Changes) != 2 || event.Result.Changes[1].DeployID != deploy || event.Result.Changes[1].Delta.Cmp(new(big.Int).Neg(n)) != 0 {
			t.Fatal("wrong T to M conversion")
		}
		spend = acctChange(t, f, tx)
	}
	type balances map[string]*big.Int
	check := func(client *xap.IndexClient, w *xap.HostWallet, version uint64, want balances) account.MState {
		t.Helper()
		liveReady(t, f, client)
		a, err := client.RestoreBTCM(ctx, w, sys)
		if err != nil {
			t.Fatal(err)
		}
		if a.State().Version != version {
			t.Fatalf("debit version %d, want %d", a.State().Version, version)
		}
		for id, n := range want {
			if a.Balance(id).Cmp(n) != 0 {
				t.Fatalf("restored %s amount %s want %d", id, a.Balance(id), n)
			}
		}
		return a.State()
	}
	deposit(invoice, id, big.NewInt(30))
	bob := restore()
	check(c, bob, 0, balances{id: big.NewInt(30)})
	fund := func() acctSpend { height++; return acctFundRecipient(t, f, addr, script, height, c, watch) }
	a, badInput, other := fund(), fund(), fund()
	snapshot, err := c.RestoreBTCM(ctx, bob, sys)
	if err != nil {
		t.Fatal(err)
	}
	pay := prepare(bob, snapshot, a, account.SendM, alice, id, big.NewInt(7))
	wrongRecipient := pay
	wrongRecipient.Instruction.Invoice = invoice.Signature
	if signed, err := c.SignBTCAccount(ctx, bob, net, xctx, wrongRecipient); signed != nil || err == nil {
		t.Fatal("recipient authentication for another script passed signing")
	}
	otherPay := prepare(bob, snapshot, other, account.SendM, alice, id, big.NewInt(9))
	broken := prepare(bob, snapshot, badInput, account.SendM, alice, id, big.NewInt(5))
	broken.Instruction.Private.Cipher[31] ^= 1
	if tx, err := c.SignBTCAccount(ctx, bob, net, xctx, broken); tx != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("corrupt ciphertext preflight: %v", err)
	}
	fail := func(input xap.BTCAccountRequest, reason string) {
		t.Helper()
		tx, err := xap.SignBTCAccount(ctx, bob, net, xctx, input)
		if err != nil {
			t.Fatal(err)
		}
		e := submit(tx, 30, false)
		checkFeeRange(t, c, indexapi.FeeRangeRequest{Chain: xctx.Chain, From: uint64(height), To: uint64(height)}, 0, 3000)
		if len(e.Result.Changes) != 1 || e.Result.Private != nil || len(e.Result.Outcomes) != 1 || e.Result.Outcomes[0].Reason != reason {
			t.Fatalf("bad rejection: %+v", e.Result)
		}
	}
	fail(broken, "invalid M proof")
	check(c, restore(), 0, balances{id: big.NewInt(30)})

	// Compare two actual sender histories under the same registration root
	// and pay the same invoice. Only the recovery step reads the ten receipts.
	coldAddr, coldImport := offlineBTCAccount(t)
	coldInvoice, err := coldImport().BTCMInvoice(xctx)
	if err != nil {
		t.Fatal(err)
	}
	sendT(oneTransfer("gas", 3000, acctGasPrec), coldAddr)
	for j := 0; j < 10; j++ {
		deposit(coldInvoice, id, big.NewInt(3))
	}
	height++
	coldInput := acctFundRecipient(t, f, coldAddr, acctScript(t, coldAddr, net), height, c, watch)
	cold := coldImport()
	many, err := c.RestoreBTCM(ctx, cold, sys)
	if err != nil || many.Balance(id).Cmp(big.NewInt(30)) != 0 || many.State().Version != 0 {
		t.Fatalf("cold recovery of ten payments: %v", err)
	}
	repeated := prepare(cold, many, coldInput, account.SendM, alice, id, big.NewInt(7))
	manyTx := sign(cold, repeated)
	submit(manyTx, 30, true)
	check(watch, coldImport(), 1, balances{id: big.NewInt(23)})
	check(watch, f.host, 0, balances{id: big.NewInt(7)})

	// The old proof stays valid across later income and deployments.
	// No new setup, no recipient input and no saved receipt openings.
	unchanged := make(balances)
	for j, name := range []string{"clay", "coral", "jade", "ochre", "pearl", "ruby", "slate"} {
		assetID := issue(name, big.NewInt(100), 0)
		q := big.NewInt(int64(j + 1))
		deposit(invoice, assetID, q)
		unchanged[assetID] = q
	}
	check(watch, restore(), 0, unchanged)
	limit := new(big.Int).Mul(big.NewInt(math.MaxInt64), big.NewInt(1_000_000_000_000_000_000))
	next := issue("azure", limit, 18)
	deposit(invoice, next, limit)
	deposit(invoice, id, big.NewInt(3))
	check(watch, restore(), 0, balances{id: big.NewInt(33), next: limit})
	tx := sign(bob, pay)
	e := submit(tx, 30, true)
	if e.Result.Private == nil || e.Result.Private.Statement.Intent.Amount != nil || e.Result.Outcomes[0].Ticker != "" || len(e.Result.Changes) != 1 {
		t.Fatal("M payment leaked its asset or affected T balances besides GAS")
	}
	if len(repeated.Instruction.Private.Proof) != len(pay.Instruction.Private.Proof) ||
		len(manyTx.Bytes()) != len(tx.Bytes()) || manyTx.VBytes() != tx.VBytes() {
		t.Fatalf("receipt count changed payment sizes: %d/%d bytes, %d/%d vbytes", len(tx.Bytes()), len(manyTx.Bytes()), tx.VBytes(), manyTx.VBytes())
	}
	t.Logf("M payments of 7 after 1x30 and 10x3: proof=%d, ciphertext=%d, signed=%d bytes, %d vbytes each", len(pay.Instruction.Private.Proof), len(pay.Instruction.Private.Cipher), len(tx.Bytes()), tx.VBytes())
	beforeCash := balances{id: big.NewInt(26), next: limit}
	redeemed := balances{id: big.NewInt(26), next: new(big.Int)}
	st := check(c, restore(), 1, beforeCash)
	check(watch, f.host, 0, balances{id: big.NewInt(14)})
	fail(otherPay, "stale M state")
	if check(c, restore(), 1, beforeCash) != st {
		t.Fatal("failed spend changed M state")
	}
	replayDir := t.TempDir()
	gasID := liveReady(t, f, c).Rules.GasTxID
	replay, stop := liveStart(t, f, xctx, gasID, replayDir)
	if check(replay, restore(), 1, beforeCash) != st {
		t.Fatal("replayed a different M state")
	}
	c = replay
	// Full debit of the new asset from a fresh HD import and empty-db replay.
	recovered := restore()
	check(replay, recovered, 1, unchanged)
	snapshot, err = c.RestoreBTCM(ctx, recovered, sys)
	if err != nil {
		t.Fatal(err)
	}
	cashRequest := prepare(recovered, snapshot, acctChangeFor(t, script, tx), account.ToT, xap.BTCMInvoice{Address: f.addr}, next, limit)
	if len(pay.Instruction.Private.Proof) != 128 || len(cashRequest.Instruction.Private.Proof) != len(pay.Instruction.Private.Proof) {
		t.Fatal("single proof size changed between one and nine holdings")
	}
	t.Logf("nine nonzero M assets, spending the ninth in full: P=18, amount=%s, %d proof bytes", limit, len(cashRequest.Instruction.Private.Proof))
	wrongAmount := cashRequest
	modified := *cashRequest.Instruction.Private
	modified.Amount = new(big.Int).Sub(limit, big.NewInt(1))
	wrongAmount.Instruction.Private = &modified
	if signed, err := c.SignBTCAccount(ctx, recovered, net, xctx, wrongAmount); signed != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("changed M to T quantity passed preflight: %v", err)
	}
	selfFunding := fund()
	cash := sign(recovered, cashRequest)
	payout := submit(cash, 25, true)
	check(c, restore(), 2, redeemed)
	status := liveReady(t, f, c)
	if acctBalance(t, c, status, f.script, "azure").Spendable.Cmp(limit) != 0 ||
		acctBalance(t, c, status, f.script, "amber").Spendable.Cmp(big.NewInt(37)) != 0 ||
		acctBalance(t, c, status, script, "gas").Spendable.Cmp(acctGas(300-3*30-25)) != 0 {
		t.Fatal("wrong public balances after M redemption")
	}
	// Prepare an exact successor from the authenticated state. Re-mine both
	// originals together to check intra-block lookup, with no synthetic states.
	afterCash, err := c.RestoreBTCM(ctx, recovered, sys)
	if err != nil {
		t.Fatal(err)
	}
	self := sign(recovered, prepare(recovered, afterCash, selfFunding, account.SendM, invoice, id, big.NewInt(1)))
	receipt, err := c.BroadcastBTCAccount(ctx, self)
	if err != nil || receipt.Result != "submitted" || receipt.HostTxID != self.HostTxID() {
		t.Fatalf("self payment submission: %v", err)
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{payout.Block.Hash}, nil)
	// A shorter prefix alone cannot prove a fork. Mine a competing block
	// without the payout, then re-include its identical signed original.
	if !f.node.inMempool(t, ctx, payout.TxID) {
		t.Fatal("payout did not return to mempool")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	removed := liveReady(t, f, watch)
	if removed.Head.Hash == payout.Block.Hash || removed.Head.Height != payout.Block.Height ||
		new(big.Int).Sub(status.Fees, removed.Fees).Cmp(acctGas(25)) != 0 ||
		acctBalance(t, watch, removed, f.script, "azure").Spendable.Sign() != 0 {
		t.Fatal("replacement branch retained the T credit or fee")
	}
	if check(watch, restore(), 1, beforeCash) != st {
		t.Fatal("rollback failed to restore M snapshot")
	}
	if liveReady(t, f, replay).Head != removed.Head {
		t.Fatal("replay service missed the replacement parent")
	}
	var previous []indexapi.AccountPage
	payment := payout.Result.Private.Statement.Intent
	for _, owner := range []string{payment.From, payment.To} {
		page, err := replay.AccountRead(ctx, indexapi.AccountBalancePath, indexapi.AccountQuery{
			HostQuery: removed.HostQuery, Head: removed.Head, Owner: owner, Limit: indexapi.MaxItems,
		})
		if err != nil || page.Next != "" {
			t.Fatalf("read pre-block balances: %v", err)
		}
		previous = append(previous, page)
	}
	stop()
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{payout.TxID, self.HostTxID()}}, nil)
	final := check(watch, restore(), 3, redeemed)
	if final.Sum != afterCash.State().Sum || final.Ref != self.HostTxID() {
		t.Fatal("self debit lost funds or did not advance")
	}
	check(watch, restore(), 3, unchanged)
	head := liveReady(t, f, watch)
	first := acctTx(t, watch, head, payout.TxID)
	second := acctTx(t, watch, head, self.HostTxID())
	checkAcctFee(t, first, acctGas(25), true)
	checkAcctFee(t, second, acctGas(30), true)
	checkFeeRange(t, watch, indexapi.FeeRangeRequest{Chain: xctx.Chain, From: uint64(payout.Block.Height), To: uint64(head.Head.Height)}, 0, 5500)
	if first.Block != head.Head || second.Block != head.Head || first.Position >= second.Position || second.Result.Private == nil || second.Result.Private.Statement.Reference != afterCash.State() {
		t.Fatal("same-block debit did not use its immediate predecessor")
	}
	if new(big.Int).Sub(head.Fees, status.Fees).Cmp(acctGas(30)) != 0 {
		t.Fatal("M fees charged twice after reorg")
	}
	interruptAccountBlock(t, f, replayDir, removed, previous, first, second)
	replay, _, crash := liveLaunch(t, f, xctx, gasID, replayDir)
	caughtUp := liveReady(t, f, replay)
	if caughtUp.Head != head.Head || caughtUp.Fees.Cmp(head.Fees) != 0 ||
		check(replay, restore(), 3, redeemed) != final {
		t.Fatal("interrupted service did not reproduce the replacement block exactly once")
	}
	checkFeeRange(t, replay, indexapi.FeeRangeRequest{Chain: xctx.Chain, From: uint64(head.Head.Height), To: uint64(head.Head.Height)}, 0, 5500)
	checkAcctFee(t, acctTx(t, replay, caughtUp, payout.TxID), acctGas(25), true)
	checkAcctFee(t, acctTx(t, replay, caughtUp, self.HostTxID()), acctGas(30), true)
	crash()
	reopened, _ := liveStart(t, f, xctx, gasID, replayDir)
	reopenedStatus := liveReady(t, f, reopened)
	if reopenedStatus.Head != head.Head || reopenedStatus.Fees.Cmp(head.Fees) != 0 ||
		check(reopened, restore(), 3, redeemed) != final {
		t.Fatal("M account mismatch after abrupt stop and same-directory reopen")
	}
	if acctBalance(t, reopened, reopenedStatus, f.script, "azure").Spendable.Cmp(limit) != 0 {
		t.Fatal("maximum precision redemption lost after re-inclusion or reopen")
	}
	check(reopened, restore(), 3, unchanged)
	check(reopened, coldImport(), 1, balances{id: big.NewInt(23)})
	check(reopened, f.host, 0, balances{id: big.NewInt(14)})
	t.Log("T to M, M to M, M to T, later income, proof failure fees, stale debit, cold replay, rollback, consecutive debits and same-db reopen passed")

	// Receive a tenth asset before preparing a payment from the real nine-asset
	// reference. A partial debit makes every reference of version 4 oversized.
	c, height = reopened, int(reopenedStatus.Head.Height)
	deposit(invoice, next, big.NewInt(2))
	owner := restore()
	nine, err := c.RestoreBTCM(ctx, owner, sys)
	if err != nil {
		t.Fatal(err)
	}
	deposit(invoice, gasID, big.NewInt(1))
	want := balances{id: big.NewInt(26), next: big.NewInt(2), gasID: big.NewInt(1)}
	for assetID, amount := range unchanged {
		want[assetID] = amount
	}
	if check(watch, restore(), 3, want).Ref == nine.State().Ref || len(want) != 10 {
		t.Fatal("tenth nonzero holding missing from cold recovery")
	}
	to := xap.BTCMInvoice{Address: f.addr}
	q := big.NewInt(2)
	if *requireMCapacity {
		q.SetInt64(1)
	}
	prior := sign(owner, prepare(owner, nine, fund(), account.ToT, to, next, q))
	if debit := submit(prior, 25, true); debit.Result.Private == nil || debit.Result.Private.Statement.Reference != nine.State() {
		t.Fatal("debit did not use the pre-income reference")
	}
	want[next] = new(big.Int).Sub(want[next], q)
	version := uint64(4)
	check(watch, restore(), version, want)
	t.Logf("ten M holdings recovered, older reference spent %s of 2 azure units, version %d", q, version)
	input := acctChangeFor(t, script, prior)
	// In the capacity check, keep all ten balances nonzero until the GAS debit.
	for _, item := range []struct{ name, deploy string }{{"amber", id}, {"gas", gasID}} {
		w := restore()
		current, err := c.RestoreBTCM(ctx, w, sys)
		if err != nil {
			t.Fatal(err)
		}
		base := acctReq(input, accountbtc.Instruction{})
		req, err := c.PrepareBTCM(ctx, w, sys, xap.BTCMRequest{Source: current, Mode: account.ToT,
			DeployID: item.deploy, Amount: big.NewInt(1), Recipient: to, Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(25)})
		if err != nil {
			t.Errorf("cold debit of %s at version %d: %v", item.name, version, err)
			continue
		}
		signed := sign(w, req)
		before := acctBalance(t, c, liveReady(t, f, c), f.script, item.name).Spendable
		submit(signed, 25, true)
		after := acctBalance(t, watch, liveReady(t, f, watch), f.script, item.name).Spendable
		if new(big.Int).Sub(after, before).Cmp(big.NewInt(1)) != 0 {
			t.Fatalf("wrong T credit for %s", item.name)
		}
		want[item.deploy] = new(big.Int).Sub(want[item.deploy], big.NewInt(1))
		version++
		check(watch, restore(), version, want)
		input = acctChangeFor(t, script, signed)
		t.Logf("cold debit of %s settled at version %d", item.name, version)
	}
}
