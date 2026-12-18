//go:build xap_account_regtest && xap_plan_chain

package xap_test

import (
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// The same two signed batches swap positions. The issuer, final supply
// and both balances stay the same, but their old order must not survive.
func TestAccountPlanMints(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	f, c, net := r.f, r.c, &chaincfg.RegressionNetParams
	other, err := xap.NewHostWallet(f.root, 1)
	planOK(t, err)
	owner := hex.EncodeToString(f.script)
	dest := hex.EncodeToString(acctScript(t, other.Address(), net))
	gas, err := c.AccountMints(ctx, "gas", nil, 1)
	planOK(t, err)
	if gas.Next != nil || len(gas.Rows) != 1 || gas.Chain != r.x.Chain || gas.Supply.Asset.TxID != r.id ||
		gas.Rows[0].Block.Height != 109 || gas.Rows[0].MatureAt != 115 || gas.Rows[0].Fee.Sign() != 0 ||
		gas.Rows[0].Recipient != owner || gas.Rows[0].Issued.Cmp(gas.Supply.Asset.Issued) != 0 {
		t.Fatal("fixed GAS issuance was not recovered from its accepted zero-fee original")
	}
	terms := acctTerms("xapbatches", 100)
	terms.Supply = big.NewInt(200)
	terms.MintWindow, terms.MintStart, terms.MintEnd = true, 122, 122
	if _, err := c.AccountMints(ctx, terms.Ticker, nil, 1); !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("missing asset confused with empty issuance: %v", err)
	}
	d, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend, accountbtc.Instruction{
		Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, d, 116), acctGas(10000), true)
	second := acctFundRecipient(t, f, f.addr, f.script, 117, c)
	acctBlocks(t, f, 3)
	acctReady(t, f, c, 120)
	if _, err := c.BTCMintBatch(ctx, f.addr, terms.Ticker); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("premature SelfMint quote: %v", err)
	}
	acctBlocks(t, f, 1)
	acctReady(t, f, c, 121)
	if _, err := c.BTCMintBatch(ctx, other.Address(), terms.Ticker); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("wrong SelfMint issuer: %v", err)
	}
	quote, err := c.BTCMintBatch(ctx, f.addr, terms.Ticker)
	planOK(t, err)
	if quote.Opening != 122 || quote.Height != 122 || quote.Asset.Issuer != owner ||
		quote.Amount.Cmp(big.NewInt(100)) != 0 || quote.Minimum.Cmp(acctGas(105)) != 0 {
		t.Fatal("unexpected SelfMint batch at the first eligible height")
	}
	empty, err := c.AccountMints(ctx, terms.Ticker, nil, 1)
	planOK(t, err)
	if empty.Heads != quote.Heads || empty.Supply.Asset.TxID != d.HostTxID() || empty.Supply.Asset.Issued.Sign() != 0 || len(empty.Rows) != 0 || empty.Next != nil {
		t.Fatal("unissued asset already has a batch")
	}
	issue := func(spend acctSpend, to string, fee int64) string {
		t.Helper()
		tx, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(spend, acctMint(terms.Ticker, 100, acctGas(fee)), []string{to}))
		planOK(t, err)
		receipt, err := c.BroadcastBTCAccount(ctx, tx)
		planOK(t, err)
		if receipt.Result != "submitted" || receipt.HostTxID != tx.HostTxID() {
			t.Fatal("mint original was not submitted once")
		}
		return receipt.HostTxID
	}
	a, b := issue(acctChange(t, f, d), f.addr, 105), issue(second, other.Address(), 107)
	recipients := map[string]string{a: owner, b: dest}
	fees := map[string]*big.Int{a: acctGas(105), b: acctGas(107)}
	mine := func(first, second string) {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{first, second}}, nil)
		acctReady(t, f, c, 122)
	}
	check := func(reader *xap.IndexClient, first, second string) *xap.MintCursor {
		t.Helper()
		s := acctReady(t, f, reader, 122)
		var next *xap.MintCursor
		for j, id := range []string{first, second} {
			p, err := reader.AccountMints(ctx, terms.Ticker, next, 1)
			planOK(t, err)
			if p.Chain != r.x.Chain || p.Heads.Bitcoin.Height != 122 || p.Supply.Asset.TxID != d.HostTxID() ||
				p.Supply.Asset.Issued.Cmp(big.NewInt(200)) != 0 || p.Supply.Bitcoin.Immature.Cmp(big.NewInt(200)) != 0 ||
				len(p.Rows) != 1 || (p.Next != nil) != (j == 0) {
				t.Fatal("wrong issuance page, maturity or total")
			}
			row := p.Rows[0]
			if row.TxID != id || row.Payer != owner || row.Recipient != recipients[id] || row.Block.Hash != s.Head.Hash ||
				row.Block.Height != 122 || row.Position != uint32(j+1) || row.MatureAt != 128 ||
				row.Fee.Cmp(fees[id]) != 0 || row.Amount.Cmp(big.NewInt(100)) != 0 || row.Issued.Cmp(big.NewInt(int64(j+1)*100)) != 0 {
				t.Fatalf("wrong signed batch at position %d: %+v", j+1, row)
			}
			if j == 0 {
				next = p.Next
				row.Issued.SetInt64(0) // the returned page is caller-owned
			}
		}
		return next
	}
	stale := func(reader *xap.IndexClient, old *xap.MintCursor) {
		t.Helper()
		page, err := reader.AccountMints(ctx, terms.Ticker, old, 1)
		if !errors.Is(err, indexapi.ErrChanged) || page.Next != nil || len(page.Rows) != 0 {
			t.Fatalf("accepted a stale mint continuation: %v", err)
		}
	}
	mine(a, b)
	old := check(c, a, b)
	if _, err := c.AccountMints(ctx, "gas", old, 1); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("mixed ticker continuation: %v", err)
	}
	head := acctReady(t, f, c, 122)
	f.node.call(t, ctx, "", "invalidateblock", []any{head.Head.Hash}, nil)
	mine(b, a)
	stale(c, old)
	before := check(c, b, a)
	r.dir = t.TempDir()
	r.start(t)
	stale(r.c, before)
	check(r.c, b, a)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 128)
	p, err := r.c.AccountMints(ctx, terms.Ticker, nil, indexapi.MaxItems)
	planOK(t, err)
	if len(p.Rows) != 2 || p.Next != nil || p.Rows[0].TxID != b || p.Rows[1].TxID != a ||
		p.Supply.Bitcoin.Immature.Sign() != 0 || p.Supply.Bitcoin.Spendable.Cmp(big.NewInt(200)) != 0 {
		t.Fatal("maturity changed issuance or canonical order")
	}
	t.Log("recovered GAS and two BTC batches from originals, reversed same-block order at 122, cold replay and both batches mature at 128")
}
