//go:build xap_account_regtest && xap_plan_chain

package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// An independent PublicMint payer mints two batches for the issuer.
// Move the second signed original past the window without resubmitting it.
func TestAccountPlanIssuance(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	f, c, net := r.f, r.c, &chaincfg.RegressionNetParams
	other, err := xap.NewHostWallet(f.root, 1)
	planOK(t, err)
	address := other.Address()
	script := acctScript(t, address, net)

	terms := acctTerms("xapwindow", 25)
	terms.SelfMint, terms.Supply = false, big.NewInt(50)
	terms.MintWindow, terms.MintStart, terms.MintEnd = true, 123, 125
	unavailable := func(ticker string, want error) {
		t.Helper()
		q, err := c.BTCMintBatch(ctx, address, ticker)
		if !errors.Is(err, want) || q.Amount != nil || q.Minimum != nil || q.Asset.TxID != "" {
			t.Fatalf("unexpected %s batch or error, got %v, want %v", ticker, err, want)
		}
	}
	unavailable(terms.Ticker, indexapi.ErrNotFound)
	deploy, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend, accountbtc.Instruction{
		Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, deploy, 116), acctGas(10000), true)
	pay, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(acctChange(t, f, deploy),
		oneTransfer("gas", acctGas(210).Int64(), acctGasPrec), []string{address}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, pay, 117), acctGas(15), true)
	spend := acctFundRecipient(t, f, address, script, 118, c)
	acctBlocks(t, f, 2)
	acctReady(t, f, c, 120)
	unavailable(terms.Ticker, indexapi.ErrNotReady)
	acctBlocks(t, f, 1)
	acctReady(t, f, c, 121)
	unavailable(terms.Ticker, indexapi.ErrNotReady) // mature next block, window still closed
	acctBlocks(t, f, 1)
	acctReady(t, f, c, 122)
	quote := func(height uint64, issued int64) xap.BTCMintQuote {
		t.Helper()
		q, err := c.BTCMintBatch(ctx, address, terms.Ticker)
		planOK(t, err)
		if q.Heads.Bitcoin.Height+1 != height || q.Height != height || q.Opening != 122 ||
			q.Asset.TxID != deploy.HostTxID() || q.Asset.Issuer != hex.EncodeToString(f.script) ||
			q.Asset.Terms.SelfMint || q.Asset.Issued.Cmp(big.NewInt(issued)) != 0 ||
			q.Amount.Cmp(big.NewInt(25)) != 0 || q.Minimum.Cmp(acctGas(105)) != 0 {
			t.Fatalf("wrong prospective BTC batch for height %d", height)
		}
		return q
	}
	issue := func(q xap.BTCMintQuote) *xap.SignedBTCAccount {
		t.Helper()
		req := acctReq(spend, acctMint(terms.Ticker, q.Amount.Int64(), q.Minimum), []string{f.addr})
		tx, err := c.SignBTCAccount(ctx, other, net, r.x, req)
		planOK(t, err)
		e := sendAcct(t, f, c, tx, int(q.Height))
		checkAcctFee(t, e, acctGas(105), true)
		if e.FeePayer != hex.EncodeToString(script) || e.Result.Registration == nil ||
			e.Result.Registration.Issued.Cmp(new(big.Int).Add(q.Asset.Issued, q.Amount)) != 0 {
			t.Fatal("issued amount or independent payer changed")
		}
		spend = acctChangeFor(t, script, tx)
		return tx
	}
	first := issue(quote(123, 0))
	last := issue(quote(124, 25))
	unavailable(terms.Ticker, xap.ErrBTCAccountPreflight) // window open, no whole batch left
	full := acctReady(t, f, c, 124)
	f.node.call(t, ctx, "", "invalidateblock", []any{full.Head.Hash}, nil)
	mine := func(ids ...string) {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, append([]string{}, ids...)}, nil)
	}
	mine()
	// Share the readiness budget between the replacement tip and its supply view.
	wait, cancel := context.WithTimeout(ctx, max(40*time.Second, 5*f.indexTimeout))
	defer cancel()
	replacement := acctReady(t, f, c, 124)
	if replacement.Head.Hash == full.Head.Hash || replacement.Fees == nil || replacement.Fees.Cmp(acctGas(10120)) != 0 {
		t.Fatalf("wrong replacement at BTC 124: head=%s fees=%v", replacement.Head.Hash, replacement.Fees)
	}
	supply, heads, err := c.AccountSupply(wait, terms.Ticker)
	for errors.Is(err, indexapi.ErrNotReady) {
		select {
		case <-wait.Done():
			t.Fatalf("AccountSupply not ready at BTC 124 %s: %v", replacement.Head.Hash, wait.Err())
		case <-time.After(100 * time.Millisecond):
		}
		supply, heads, err = c.AccountSupply(wait, terms.Ticker)
	}
	if err != nil {
		t.Fatalf("AccountSupply at BTC 124 %s: %v", replacement.Head.Hash, err)
	}
	if heads.Bitcoin.Height != 124 || indexapi.Hex(heads.Bitcoin.Hash) != replacement.Head.Hash ||
		supply.Asset.TxID != deploy.HostTxID() || supply.Asset.Issued.Cmp(big.NewInt(25)) != 0 {
		t.Fatalf("wrong replacement supply: head=%+v deploy=%s issued=%v", heads.Bitcoin, supply.Asset.TxID, supply.Asset.Issued)
	}
	end := quote(125, 25)
	if end.Heads != heads {
		t.Fatalf("BTC mint quote changed view: supply=%+v quote=%+v", heads, end.Heads)
	}
	if indexapi.Hex(end.Heads.Bitcoin.Hash) == full.Head.Hash {
		t.Fatal("reverted batch kept the original block")
	}
	mine()
	acctReady(t, f, c, 125)
	unavailable(terms.Ticker, xap.ErrBTCAccountPreflight) // whole batch left, window closed
	mine(last.HostTxID())
	check := func(reader *xap.IndexClient) {
		t.Helper()
		s := acctReady(t, f, reader, 126)
		pos, err := reader.BTCTransaction(ctx, last.HostTxID())
		planOK(t, err)
		e := pos.Host.Event
		if e == nil || e.Block != s.Head || !bytes.Equal(pos.Host.Original, last.Bytes()) {
			t.Fatal("missing the same signed transaction after the window")
		}
		checkAcctFee(t, *e, acctGas(105), false)
		if len(e.Result.Outcomes) != 1 || e.Result.Outcomes[0].Reason != "outside mint height window" ||
			e.Result.Registration != nil || len(e.Result.Changes) != 1 || s.Fees.Cmp(acctGas(10225)) != 0 ||
			acctBalance(t, reader, s, script, "gas").Spendable.Sign() != 0 {
			t.Fatal("late mint affected issuance or charged an incorrect fee")
		}
		p, err := reader.AccountMints(ctx, terms.Ticker, nil, indexapi.MaxItems)
		planOK(t, err)
		if p.Heads != pos.Heads || len(p.Rows) != 1 || p.Next != nil || p.Rows[0].TxID != first.HostTxID() ||
			p.Rows[0].Recipient != hex.EncodeToString(f.script) || p.Rows[0].Payer != hex.EncodeToString(script) ||
			p.Rows[0].MatureAt != 129 || p.Supply.Asset.Issued.Cmp(big.NewInt(25)) != 0 ||
			p.Supply.Bitcoin.Immature.Cmp(big.NewInt(25)) != 0 || p.Supply.Bitcoin.Spendable.Sign() != 0 {
			t.Fatal("rejected batch survived in canonical supply or history")
		}
	}
	check(c)
	check(r.peer(t).c)
	t.Log("BTC PublicMint paid by a non-issuer, 123/124 issued 50, replacement at 126 kept 25 issued and charged each 105 GAS once")
}

// Verify the fixed GAS exemption is conditional on the actual batch,
// then leave exactly one minimum unit below an implicit 8-decimal cap.
func TestAccountPlanMintLimits(t *testing.T) {
	ctx := t.Context()
	r := planGasBatches(t, nil, 2)
	f, c, net := r.f, r.c, &chaincfg.RegressionNetParams
	gas, err := c.BTCMintBatch(ctx, f.addr, "gas")
	planOK(t, err)
	first, err := c.AccountMints(ctx, "gas", nil, 1)
	planOK(t, err)
	if len(first.Rows) != 1 || first.Next != nil || first.Heads != gas.Heads || gas.Opening != 109 ||
		gas.Height != 116 || gas.Asset.TxID != r.id || gas.Minimum.Sign() != 0 ||
		gas.Amount.Cmp(big.NewInt(500_000_000_000)) != 0 || gas.Asset.Issued.Cmp(gas.Amount) != 0 {
		t.Fatal("wrong fixed GAS deployment or next batch")
	}
	original, err := c.BTCTransaction(ctx, first.Rows[0].TxID)
	planOK(t, err)
	if original.Heads != gas.Heads || original.Host.Event == nil || original.Host.Event.Result.GasNonce == nil {
		t.Fatal("missing first GAS batch evidence")
	}
	used := *original.Host.Event.Result.GasNonce
	i := acctMint("gas", gas.Amount.Int64(), big.NewInt(1))
	i.Nonce = &used
	i.Outputs[0].Assets[0].Precision = gas.Asset.Terms.Precision
	sign := func(spend acctSpend, mint accountbtc.Instruction) (*xap.SignedBTCAccount, error) {
		return c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(spend, mint, []string{f.addr}))
	}
	if tx, err := sign(r.spend, i); tx != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("reused GAS nonce released a signed batch: %v", err)
	}
	nonce := liveMintNonce(t)
	i.Nonce = &nonce
	second, err := sign(r.spend, i)
	planOK(t, err)
	result := sendAcct(t, f, c, second, 116).Result
	if !result.Accepted() || result.GasNonce == nil || *result.GasNonce != nonce ||
		result.Minimum.Sign() != 0 || result.Fee.Cmp(big.NewInt(1)) != 0 {
		t.Fatal("fixed GAS batch lost its nonce or voluntary fee")
	}
	if _, err := c.BTCMintBatch(ctx, f.addr, "gas"); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("fixed GAS exceeded its registered supply: %v", err)
	}
	limit := new(big.Int).Mul(big.NewInt(math.MaxInt64), big.NewInt(100_000_000))
	batch := new(big.Int).Sub(limit, big.NewInt(1))
	terms := acctTerms("xaptail", 1)
	terms.Precision, terms.MintChain = 8, 0
	terms.Supply, terms.MintAmount = new(big.Int), batch
	d, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(acctChange(t, f, second), accountbtc.Instruction{
		Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, d, 117), acctGas(10000), true)
	acctBlocks(t, f, 5)
	acctReady(t, f, c, 122)
	q, err := c.BTCMintBatch(ctx, f.addr, terms.Ticker)
	planOK(t, err)
	if q.Opening != 123 || q.Height != 123 || q.Asset.TxID != d.HostTxID() || q.Asset.Terms.Supply.Sign() != 0 ||
		q.Asset.Terms.Precision != 8 || q.Amount.Cmp(batch) != 0 || q.Minimum.Cmp(acctGas(105)) != 0 {
		t.Fatal("wrong implicit supply, precision or full batch")
	}
	issue := acctMint(terms.Ticker, 1, q.Minimum)
	item := &issue.Outputs[0].Assets[0]
	item.Precision, item.Amount = q.Asset.Terms.Precision, q.Amount
	mint, err := sign(acctChange(t, f, d), issue)
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, mint, 123), acctGas(105), true)
	if _, err := c.BTCMintBatch(ctx, f.addr, terms.Ticker); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("quoted an incomplete final batch: %v", err)
	}
	for _, n := range []*big.Int{batch, big.NewInt(1)} {
		item.Amount = n
		if tx, err := sign(acctChange(t, f, mint), issue); tx != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
			t.Fatalf("signed excess or fractional batch %s: %v", n, err)
		}
	}
	acctBlocks(t, f, 6)
	s := acctReady(t, f, c, 129)
	h, err := c.BTCTHistory(ctx, f.addr, terms.Ticker, nil, indexapi.MaxItems)
	planOK(t, err)
	p, err := c.AccountMints(ctx, terms.Ticker, nil, 1)
	planOK(t, err)
	if p.Heads != h.Heads || h.Balance == nil || h.Balance.Spendable.Cmp(batch) != 0 || h.Balance.Immature.Sign() != 0 ||
		len(p.Rows) != 1 || p.Next != nil || p.Rows[0].MatureAt != 129 || p.Rows[0].TxID != mint.HostTxID() ||
		new(big.Int).Sub(limit, p.Supply.Asset.Issued).Cmp(big.NewInt(1)) != 0 ||
		s.Fees.Cmp(new(big.Int).Add(acctGas(10105), big.NewInt(1))) != 0 {
		t.Fatal("wrong spendable balance, final remainder or actual fees")
	}
	holdings, err := c.BTCTHoldings(ctx, f.addr, nil, indexapi.MaxItems)
	planOK(t, err)
	if holdings.Heads != p.Heads || len(holdings.Rows) != 2 || holdings.Next != nil {
		t.Fatal("missing registered holdings at the mint limit")
	}
	for _, row := range holdings.Rows {
		if row.DeployID == r.id && row.Precision == acctGasPrec {
			continue
		}
		if row.DeployID != d.HostTxID() || row.Precision != 8 || row.Spendable.Cmp(batch) != 0 {
			t.Fatal("address discovery lost the 8-decimal batch or used GAS precision")
		}
	}
	t.Log("fixed GAS reused nonce refused, fresh nonce paid 0.01 GAS, 8-decimal implicit cap left exactly one unissued unit")
}
