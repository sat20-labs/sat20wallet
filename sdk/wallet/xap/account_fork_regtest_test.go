//go:build xap_account_regtest

package xap_test

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Bitcoin confirms both deployment transactions. XAP must select the first
// successful registration in each branch and derive its issuer from that
// transaction. A ticker-only payment can be included in either history.
func exerciseTickerFork(t *testing.T, f *btcRegFixture, client *xap.IndexClient, xctx envelope.Context, fund xap.BitcoinFeeInput) {
	t.Helper()
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	other, err := xap.NewHostWallet(f.root, 1)
	if err != nil {
		t.Fatal(err)
	}
	script := acctScript(t, other.Address(), net)
	transfer := func(ticker string, precision uint8, amount *big.Int) accountbtc.Instruction {
		return accountbtc.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15),
			Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{
				{Ticker: ticker, Amount: amount, Precision: precision},
			}}}}
	}
	start := liveReady(t, f, client).Head.Height
	gas, err := client.SignBTCAccount(ctx, f.host, net, xctx, acctReq(
		acctSpend{prev: fund.PreviousTransaction, vout: fund.OutputIndex},
		transfer("gas", acctGasPrec, acctGas(10105)), []string{other.Address()}))
	if err != nil {
		t.Fatal(err)
	}
	checkAcctFee(t, sendAcct(t, f, client, gas, int(start+1)), acctGas(15), true)
	bFunds := acctFundRecipient(t, f, other.Address(), script, int(start+2), client)
	base := liveReady(t, f, client)
	broadcast := func(tx *xap.SignedBTCAccount) {
		t.Helper()
		got, err := client.BroadcastBTCAccount(ctx, tx)
		if err != nil || got.Result != "submitted" || got.HostTxID != tx.HostTxID() {
			t.Fatalf("deployment fork submission: %v %v", got, err)
		}
	}
	deploy := func(w *xap.HostWallet, funds acctSpend, batch int64) *xap.SignedBTCAccount {
		t.Helper()
		terms := acctTerms("branch", batch)
		terms.Supply = big.NewInt(100)
		tx, err := client.SignBTCAccount(ctx, w, net, xctx, acctReq(funds,
			accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
		if err != nil {
			t.Fatal(err)
		}
		broadcast(tx)
		return tx
	}
	a := deploy(f.host, acctChange(t, f, gas), 100)
	b := deploy(other, bFunds, 50)
	block := func(ids ...string) {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, append([]string{}, ids...)}, nil)
	}
	claim := func(first, second string, batch int64) indexapi.AccountStatus {
		t.Helper()
		block(first, second)
		s := acctReady(t, f, client, base.Head.Height+1)
		winner, loser := acctTx(t, client, s, first), acctTx(t, client, s, second)
		checkAcctFee(t, winner, acctGas(10000), true)
		checkAcctFee(t, loser, acctGas(10000), false)
		def := acctAsset(t, client, s, "branch")
		if winner.Position >= loser.Position || winner.FeePayer == loser.FeePayer ||
			def.TxID != first || def.Issuer != winner.FeePayer || def.Terms.MintAmount.Cmp(big.NewInt(batch)) != 0 ||
			def.Issued.Sign() != 0 || new(big.Int).Sub(s.Fees, base.Fees).Cmp(acctGas(20000)) != 0 {
			t.Fatal("ticker did not follow the first valid deployment or retained orphaned fees")
		}
		return s
	}
	old := claim(a.HostTxID(), b.HostTxID(), 100)
	req := acctReq(acctChange(t, f, a), transfer("branch", 0, big.NewInt(25)), []string{other.Address()})
	if tx, err := client.SignBTCAccount(ctx, f.host, net, xctx, req); tx != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("registration alone created spendable value: %v", err)
	}
	payment, err := xap.SignBTCAccount(ctx, f.host, net, xctx, req)
	if err != nil {
		t.Fatal(err)
	}
	rejected := sendAcct(t, f, client, payment, int(old.Head.Height+1))
	checkAcctFee(t, rejected, acctGas(15), false)
	if len(rejected.Result.Changes) != 1 {
		t.Fatal("unfunded transfer changed business balances")
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{old.Head.Hash}, nil)
	replacement := claim(b.HostTxID(), a.HostTxID(), 50)
	if !f.node.inMempool(t, ctx, payment.HostTxID()) {
		t.Fatal("original ticker payment was not requeued")
	}
	// Keep the identical payment in the mempool until the new issuer's
	// mint has matured. Empty blocks must not consume or fund the payment.
	for i := 0; i < 5; i++ {
		block()
	}
	acctReady(t, f, client, replacement.Head.Height+5)
	mint := acctMint("branch", 50, acctGas(105))
	minted, err := client.SignBTCAccount(ctx, other, net, xctx,
		acctReq(acctSpend{prev: b.Bytes(), vout: 0}, mint, []string{f.addr}))
	if err != nil {
		t.Fatal(err)
	}
	broadcast(minted)
	block(minted.HostTxID())
	s := liveReady(t, f, client)
	checkAcctFee(t, acctTx(t, client, s, minted.HostTxID()), acctGas(105), true)
	for i := 0; i < 6; i++ {
		block()
	}
	s = liveReady(t, f, client)
	if balance := acctBalance(t, client, s, f.script, "branch"); balance.DeployID != b.HostTxID() ||
		balance.Spendable.Cmp(big.NewInt(50)) != 0 {
		t.Fatal("mint did not mature under the replacement deployment")
	}
	block(payment.HostTxID())
	s = liveReady(t, f, client)
	checkAcctFee(t, acctTx(t, client, s, payment.HostTxID()), acctGas(15), true)
	for _, owner := range [][]byte{f.script, script} {
		bal := acctBalance(t, client, s, owner, "branch")
		if bal.DeployID != b.HostTxID() || bal.Spendable.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("ticker payment used an orphaned identity")
		}
	}
	// The original winner has spendable GAS and half a batch remains.
	// Only the issuer check prevents a new SelfMint here.
	badReq := acctReq(acctChange(t, f, payment), mint, []string{f.addr})
	if tx, err := client.SignBTCAccount(ctx, f.host, net, xctx, badReq); tx != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("old issuer received a signed SelfMint: %v", err)
	}
	bad, err := xap.SignBTCAccount(ctx, f.host, net, xctx, badReq)
	if err != nil {
		t.Fatal(err)
	}
	event := sendAcct(t, f, client, bad, int(s.Head.Height+1))
	checkAcctFee(t, event, acctGas(105), false)
	s = liveReady(t, f, client)
	if len(event.Result.Outcomes) != 1 || event.Result.Outcomes[0].Reason != "unauthorized SelfMint" ||
		acctAsset(t, client, s, "branch").Issued.Cmp(big.NewInt(50)) != 0 ||
		new(big.Int).Sub(s.Fees, base.Fees).Cmp(acctGas(20225)) != 0 {
		t.Fatal("incorrect issuer authorization, supply, or charges after deployment replacement")
	}
	t.Logf("ticker moved from %s to %s; unchanged payment %s spent only replacement funds, old issuer rejected", a.HostTxID(), b.HostTxID(), payment.HostTxID())
}

// Replace six real blocks including a paid operation. The replacement
// deliberately leaves the requeued transaction out of its first block.
func exerciseAccountFork(t *testing.T, f *btcRegFixture, client *xap.IndexClient, id string) {
	t.Helper()
	ctx := context.Background()
	current := func() indexapi.AccountStatus {
		t.Helper()
		var hash string
		f.node.call(t, ctx, "", "getbestblockhash", nil, &hash)
		until := time.Now().Add(30 * time.Second)
		var status indexapi.AccountStatus
		for time.Now().Before(until) {
			var err error
			status, err = client.AccountStatus(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if status.Ready && status.Head.Hash == hash {
				return status
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("account index did not reach %s: %v %s", hash, status.Head, status.Reason)
		return status
	}
	lookup := func(s indexapi.AccountStatus) (indexapi.AccountEvent, error) {
		page, err := client.AccountRead(ctx, indexapi.AccountTxPath, indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, TxID: id})
		if err != nil {
			return indexapi.AccountEvent{}, err
		}
		return page.Events[0], nil
	}
	included := current()
	event, err := lookup(included)
	if err != nil || event.Block != included.Head || !event.Result.Accepted() || event.Result.Fee.Sign() <= 0 {
		t.Fatalf("fork requires a paid transfer or burn in the last block: %v, %v", event.Block, err)
	}
	h := uint64(included.Head.Height)
	fees := indexapi.FeeRangeRequest{Chain: included.Chain, From: h, To: h}
	original := checkFeeRange(t, client, fees, 0, event.Result.Fee.Int64())
	delta := make(map[account.Holding]*big.Int)
	for _, c := range event.Result.Changes {
		if delta[c.Holding] == nil {
			delta[c.Holding] = new(big.Int)
		}
		delta[c.Holding].Add(delta[c.Holding], c.Delta)
	}
	funds := func(s indexapi.AccountStatus, h account.Holding) *big.Int {
		t.Helper()
		q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: h.Owner, Limit: indexapi.MaxItems}
		for {
			page, err := client.AccountRead(ctx, indexapi.AccountBalancePath, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range page.Balances {
				if b.DeployID == h.DeployID {
					return new(big.Int).Add(b.Spendable, b.Immature)
				}
			}
			if page.Next == "" {
				return new(big.Int)
			}
			q.After = page.Next
		}
	}
	confirmed := make(map[account.Holding]*big.Int)
	for h := range delta {
		confirmed[h] = funds(included, h)
	}
	f.node.call(t, ctx, "", "generatetoaddress", []any{5, f.addr}, nil)
	old := current()
	if old.Head.Height-included.Head.Height != 5 {
		t.Fatal("unexpected old branch depth")
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{included.Head.Hash}, nil)
	if !f.node.inMempool(t, ctx, id) {
		t.Fatal("orphaned transfer did not re-enter the Bitcoin mempool")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	removed := current()
	if removed.Head.Height != included.Head.Height || removed.Head.Hash == included.Head.Hash {
		t.Fatalf("expected same height replacement of %v, got %v", included.Head, removed.Head)
	}
	if _, err := lookup(included); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("stale view error: %v", err)
	}
	if _, err := lookup(removed); !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("orphaned result survived: %v", err)
	}
	if new(big.Int).Add(removed.Fees, event.Result.Fee).Cmp(included.Fees) != 0 {
		t.Fatal("orphaned fee survived")
	}
	checkFeeRange(t, client, fees, 0, 0)
	pinned := fees
	pinned.ExpectedView = &original
	if _, err := client.FeeRange(ctx, pinned); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("same-height replacement accepted orphaned fee view: %v", err)
	}
	for h, d := range delta {
		if new(big.Int).Add(funds(removed, h), d).Cmp(confirmed[h]) != 0 {
			t.Fatalf("invalid reverted balance for deployment %s", h.DeployID)
		}
	}
	f.node.call(t, ctx, "", "generatetoaddress", []any{1, f.addr}, nil)
	restored := current()
	replay, err := lookup(restored)
	if err != nil || replay.Block != restored.Head || replay.TxID != event.TxID ||
		!reflect.DeepEqual(event.Result, replay.Result) || restored.Fees.Cmp(included.Fees) != 0 {
		t.Fatalf("re-inclusion changed the business result or charged twice: %v", err)
	}
	fees.To = uint64(restored.Head.Height)
	checkFeeRange(t, client, fees, 0, event.Result.Fee.Int64())
	for h, b := range confirmed {
		if funds(restored, h).Cmp(b) != 0 {
			t.Fatalf("re-inclusion balance mismatch for deployment %s", h.DeployID)
		}
	}
	t.Logf("six-block replacement removed %s and its fee, then included it once at %d", id, restored.Head.Height)
}

// Run only after comparing the live, reopened and rebuilt ledgers. A fork
// beyond D is a service stop, so there must be no later payment in this test.
func exerciseDeepAccountFork(t *testing.T, f *btcRegFixture, c *xap.IndexClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var old []string
	f.node.call(t, ctx, "", "generatetoaddress", []any{7, f.addr}, &old)
	if len(old) != 7 {
		t.Fatal("expected seven confirmed blocks for the deep fork")
	}
	wait := func(stopped bool) indexapi.AccountStatus {
		t.Helper()
		for ctx.Err() == nil {
			s, err := c.AccountStatus(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if stopped && !s.Ready && s.Reason == "reorg_exceeds_limit" || !stopped && s.Ready && s.Head.Hash == old[6] {
				return s
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("account index failed to reach expected stop state %t", stopped)
		return indexapi.AccountStatus{}
	}
	before := wait(false)
	f.node.call(t, ctx, "", "invalidateblock", []any{old[0]}, nil)
	// A distinct coinbase destination guarantees a different replacement
	// even when both blocks are generated within the same second.
	var dest string
	f.node.call(t, ctx, "/wallet/xap-funder", "getnewaddress", []any{"", "bech32m"}, &dest)
	var replacement []string
	f.node.call(t, ctx, "", "generatetoaddress", []any{7, dest}, &replacement)
	if len(replacement) != 7 || replacement[0] == old[0] {
		t.Fatal("expected a conflicting seven-block branch")
	}
	after := wait(true)
	if after.Head != before.Head || after.Fees != nil {
		t.Fatal("deep reorg changed the committed head or exposed unverified fees")
	}
	_, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{
		HostQuery: before.HostQuery, Head: before.Head, Ticker: "gas",
	})
	if !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("deep reorg left account reads available: %v", err)
	}
	if _, err := c.FeeRange(ctx, indexapi.FeeRangeRequest{Chain: before.Chain, From: 102, To: 102}); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("deep reorg left fee reads available: %v", err)
	}
	// Restore the known branch on this disposable Core. The caller reopens
	// the stopped index and checks its committed fee and issuance totals.
	f.node.call(t, ctx, "", "invalidateblock", []any{replacement[0]}, nil)
	f.node.call(t, ctx, "", "reconsiderblock", []any{old[0]}, nil)
	var head string
	f.node.call(t, ctx, "", "getbestblockhash", nil, &head)
	if head != before.Head.Hash {
		t.Fatal("test node did not return to the original authenticated branch")
	}
	t.Logf("seven-block replacement stopped account service at %d without partial rollback", before.Head.Height)
}
