//go:build xap_account_regtest

package xap_test

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	"github.com/tyler-smith/go-bip39"
)

func offlineBTCAccount(t *testing.T) (string, func() *xap.HostWallet) {
	t.Helper()
	address, restore, _ := offlineAccountReader(t)
	return address, restore
}

// Tests may request exactly one view capability from a separate HD import.
func offlineAccountReader(t *testing.T) (string, func() *xap.HostWallet, func(bool) *xap.PersonalKeys) {
	t.Helper()
	entropy, err := bip39.NewEntropy(128)
	if err != nil {
		t.Fatal(err)
	}
	phrase, err := bip39.NewMnemonic(entropy)
	clear(entropy)
	if err != nil {
		t.Fatal(err)
	}
	restore := func() *xap.HostWallet {
		t.Helper()
		root := satwallet.NewInternalWalletWithMnemonic(phrase, "", &chaincfg.RegressionNetParams)
		if root == nil {
			t.Fatal("cold HD import failed")
		}
		w, err := xap.NewHostWallet(root, 1)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	reader := func(incoming bool) *xap.PersonalKeys {
		t.Helper()
		u, err := envelope.NetworkUniverse(envelope.Regtest)
		if err != nil {
			t.Fatal(err)
		}
		root := satwallet.NewInternalWalletWithMnemonic(phrase, "", &chaincfg.RegressionNetParams)
		if root == nil {
			t.Fatal("view import failed")
		}
		k, err := xap.DerivePersonalKeys(root, 1, u)
		if err != nil {
			t.Fatal(err)
		}
		defer k.Clear()
		out := &xap.PersonalKeys{Universe: u}
		if incoming {
			out.ViewSecret = k.ViewSecret
		} else {
			out.SenderRecovery = k.SenderRecovery
		}
		return out
	}
	return restore().Address(), restore, reader
}

func oneTransfer(ticker string, q int64, precision uint8) accountbtc.Instruction {
	return accountbtc.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15),
		Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{{
			Ticker: ticker, Precision: precision, Amount: big.NewInt(q),
		}}}}}
}

func TestAccountBTCRegtestHoldings(t *testing.T) {
	f, xctx, c, observer, spend := setupAccountGas(t, nil)
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	addr, restore := offlineBTCAccount(t)
	script := acctScript(t, addr, net)
	owner := hex.EncodeToString(script)
	status := liveReady(t, f, c)
	ids := map[string]string{"gas": status.Rules.GasTxID}
	want := map[string]int64{"gas": 3000}
	height := int(status.Head.Height)
	send := func(wallet *xap.HostWallet, input acctSpend, ins accountbtc.Instruction, recipients ...string) (*xap.SignedBTCAccount, indexapi.AccountEvent) {
		t.Helper()
		signed, err := c.SignBTCAccount(ctx, wallet, net, xctx, acctReq(input, ins, recipients))
		if err != nil {
			t.Fatal(err)
		}
		height++
		event := sendAcct(t, f, c, signed, height)
		checkAcctFee(t, event, ins.GasFee, true)
		return signed, event
	}
	issue := func(ins accountbtc.Instruction, recipients ...string) string {
		t.Helper()
		signed, event := send(f.host, spend, ins, recipients...)
		spend = acctChange(t, f, signed)
		return event.TxID
	}
	advance := func(n int) {
		t.Helper()
		acctBlocks(t, f, n)
		height += n
		acctReady(t, f, c, int64(height))
	}
	check := func(client *xap.IndexClient) indexapi.AccountQuery {
		t.Helper()
		s := acctReady(t, f, client, int64(height))
		q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: owner, Limit: 3}
		seen := make(map[string]bool)
		first := q
		for {
			page, err := client.AccountRead(ctx, indexapi.AccountBalancePath, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range page.Balances {
				if seen[b.Ticker] || ids[b.Ticker] != b.DeployID || want[b.Ticker] <= 0 ||
					b.Spendable.Cmp(big.NewInt(want[b.Ticker])) != 0 || b.Immature.Sign() != 0 {
					t.Fatalf("unexpected restored balance at height %d: %+v", height, b)
				}
				seen[b.Ticker] = true
			}
			if page.Next == "" {
				break
			}
			if len(page.Balances) == 0 {
				t.Fatal("empty non-terminal balance page")
			}
			q.After = page.Next
			if first.After == "" {
				first.After = q.After
			}
		}
		if len(seen) != len(want) {
			t.Fatalf("got %d distinct balances, want %d", len(seen), len(want))
		}
		return first
	}

	issue(oneTransfer("gas", 3000, 2), addr)
	names := []string{"rosa", "rose", "rosi", "roso", "rosu", "rova", "rove", "rovi", "rovo"}
	deploy := func(name string) {
		terms := acctTerms(name, 100)
		ids[name] = issue(accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)})
	}
	mint := func(name string) {
		issue(acctMint(name, 100, acctGas(105)), addr)
		want[name] = 100
	}
	for _, name := range names[:8] {
		deploy(name)
	}
	for _, name := range names[:8] {
		mint(name)
	}
	depth := acctDepth(t, xctx.Chain)
	advance(depth)
	old := check(c)
	if old.After == "" {
		t.Fatal("no cursor for eight holdings")
	}
	deploy(names[8])
	if _, err := c.AccountRead(ctx, indexapi.AccountBalancePath, old); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("stale balance cursor after deployment: %v", err)
	}
	advance(depth - 1)
	mint(names[8])
	advance(depth)
	w := restore()
	if w.Address() != addr {
		t.Fatal("restored a different payment identity")
	}
	check(c)
	check(observer)
	input := acctFundRecipient(t, f, addr, script, height+1, c, observer)
	height++
	for _, name := range []string{names[0], names[8]} {
		signed, event := send(w, input, oneTransfer(name, 7, 0), f.addr)
		if len(event.Result.Changes) != 3 || len(event.Result.Outcomes) != 1 || event.Result.Outcomes[0].Ticker != name {
			t.Fatal("single payment changed unrelated holdings")
		}
		want[name] -= 7
		want["gas"] -= 1500
		if want["gas"] == 0 {
			delete(want, "gas")
		}
		check(observer)
		status = liveReady(t, f, c)
		b := acctBalance(t, c, status, f.script, name)
		if b.DeployID != ids[name] || b.Spendable.Cmp(big.NewInt(7)) != 0 {
			t.Fatalf("payment missing for %s", name)
		}
		input = acctChangeFor(t, script, signed)
	}
	replay, _ := liveStart(t, f, xctx, ids["gas"], t.TempDir())
	check(replay)
	s := liveReady(t, f, replay)
	if s.Head != status.Head || s.Fees.Cmp(status.Fees) != 0 || s.Fees.Cmp(acctGas(9*(10000+105)+3*15)) != 0 {
		t.Fatal("account fees differ after replay")
	}
	t.Log("cold HD import after ninth deployment: paid first and ninth, preserved seven others, exhausted T GAS, three Indexers agree")
}
