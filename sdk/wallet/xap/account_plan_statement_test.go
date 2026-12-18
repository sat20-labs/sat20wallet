//go:build xap_account_regtest && xap_plan_chain

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Measure the incremental output in the actual signed original. Funding,
// recipient and change outputs, signatures and inputs belong to BTC.
func planBTCBytes(t *testing.T, label string, signed *xap.SignedBTCAccount) envelope.Envelope {
	t.Helper()
	raw := signed.Bytes()
	tx := boundaryTx(t, raw)
	payload, found, err := accountbtc.Recognize(tx, acctMaxData)
	planOK(t, err)
	if !found || len(tx.TxOut) == 0 || len(tx.TxOut) >= 253 {
		t.Fatal("unexpected sample carrier or output count")
	}
	last := tx.TxOut[len(tx.TxOut)-1]
	if last.Value != 0 || len(last.PkScript) == 0 || last.PkScript[0] != 0x6a {
		t.Fatal("missing final OP_RETURN")
	}
	e, err := envelope.Decode(payload, acctMaxData)
	planOK(t, err)
	added := last.SerializeSize()
	tx.TxOut = tx.TxOut[:len(tx.TxOut)-1]
	if tx.SerializeSize()+added != len(raw) {
		t.Fatal("wrong incremental BTC byte count")
	}
	t.Logf("%s XAP payload=%d B authorization=%d B Proofs=%d B added=%d B base host=%d B signed=%d B", label, len(payload), len(e.Authorization), len(e.Proofs), added, tx.SerializeSize(), len(raw))
	return e
}

// A wallet which received just enough GAS to sponsor a transfer signs as
// the last vin. Recover both gross sides and actually spend the remainder.
func TestAccountPlanStatement(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	f, net := r.f, &chaincfg.RegressionNetParams
	address, restore := offlineBTCAccount(t)
	script := acctScript(t, address, net)
	read := func(c *xap.IndexClient, who string, after *xap.BTCTCursor, limit int) xap.BTCTPage {
		t.Helper()
		p, err := c.BTCTHistory(ctx, who, "gas", after, limit)
		planOK(t, err)
		if p.DeployID != r.id || p.Ticker != "gas" || (p.Next == nil) != (p.Balance != nil) {
			t.Fatal("incomplete page exposed a balance or lost the deployment")
		}
		return p
	}
	check := func(p xap.BTCTPage, rows int, n int64) {
		t.Helper()
		if len(p.Rows) != rows || p.Next != nil || p.Balance == nil || p.Balance.Spendable.Cmp(acctGas(n)) != 0 ||
			p.Balance.Immature.Sign() != 0 || p.Balance.DeployID != r.id {
			t.Fatalf("wrong public GAS statement, want %d rows and %d GAS", rows, n)
		}
	}
	check(read(r.c, address, nil, 1), 0, 0)
	if _, err := r.c.BTCTHistory(ctx, address, "absent", nil, 1); !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("unknown asset was a zero balance: %v", err)
	}
	transfer := func(n int64) int64 { return acctGas(n).Int64() }
	fund, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend,
		oneTransfer("gas", transfer(15), acctGasPrec), []string{address}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, fund, 116), acctGas(15), true)
	e := planBTCBytes(t, "BTC T", fund)
	if len(e.Data) != 13 || len(e.Authorization) != 0 || len(e.Proofs) != 0 {
		t.Fatal("unexpected one-asset BTC T frame")
	}
	second := acctFundRecipient(t, f, address, script, 117, r.c)
	both, _ := signWithSponsor(t, r.x, oneTransfer("gas", transfer(50), acctGasPrec), script,
		acctChange(t, f, fund), second, f.host, restore(), false)
	raw := boundaryBytes(t, both)
	boundaryAllowed(t, f, raw, true)
	s := acctReady(t, f, r.c, 117)
	// The existing dual-signature fixture produces a PSBT, not a
	// single-owner SignedBTCAccount. Submit its exact bytes once.
	relay, err := indexapi.NewClient(r.endpoint, s.Instance, nil)
	planOK(t, err)
	req := indexapi.BroadcastRequest{HostQuery: s.HostQuery, SignedTransaction: raw}
	planOK(t, req.Validate())
	var ack indexapi.BroadcastResponse
	planOK(t, relay.Call(ctx, "/v1/xap/broadcast", req, &ack))
	if ack.Validate(s.HostQuery) != nil || ack.HostTxID != both.TxHash().String() || ack.Result != "submitted" {
		t.Fatal("sponsored original did not reach the local host")
	}
	acctBlocks(t, f, 1)
	s = acctReady(t, f, r.c, 118)
	checkAcctFee(t, acctTx(t, r.c, s, ack.HostTxID), acctGas(15), true)
	payer := read(r.c, f.addr, nil, 10)
	if len(payer.Rows) != 4 || payer.Rows[3].TxID != ack.HostTxID ||
		payer.Rows[3].Sent.Cmp(acctGas(50)) != 0 || payer.Rows[3].Fee.Sign() != 0 {
		t.Fatal("sponsored spending was charged to the first input")
	}
	first := read(r.c, address, nil, 1)
	if first.Next == nil || len(first.Rows) != 1 || first.Rows[0].Received.Cmp(acctGas(15)) != 0 {
		t.Fatal("missing sponsor's initial receipt")
	}
	first.Rows[0].Received.SetInt64(0)
	last := read(r.c, address, first.Next, 1)
	check(last, 1, 50)
	if last.Rows[0].TxID != ack.HostTxID || last.Rows[0].Received.Cmp(acctGas(50)) != 0 ||
		last.Rows[0].Fee.Cmp(acctGas(15)) != 0 || last.Rows[0].Sent.Sign() != 0 ||
		!reflect.DeepEqual(last, read(r.c, address, first.Next, 1)) {
		t.Fatal("sponsor receipt or cursor depended on a previous page's mutable data")
	}
	if _, err := r.c.BTCTHistory(ctx, f.addr, "gas", first.Next, 1); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("accepted another owner's cursor: %v", err)
	}
	// Close the page against the same native tip even if no BTC
	// transactions arrived between the last balance and deployment reads.
	moved := false
	changing, err := xap.NewIndexClient(r.endpoint, s.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		res, err := http.DefaultTransport.RoundTrip(req)
		if err == nil && !moved && req.URL.Path == indexapi.AccountBalancePath {
			moved = true
			r.native.confirm(t, r.replay(t))
			liveReady(t, f, r.c)
		}
		return res, err
	}))
	planOK(t, err)
	closed, err := changing.BTCTHistory(ctx, address, "gas", first.Next, 1)
	if !moved || !errors.Is(err, indexapi.ErrChanged) || !reflect.DeepEqual(closed, xap.BTCTPage{}) {
		t.Fatalf("changed native tip still released a BTC statement: %v", err)
	}
	emptyWallet, err := xap.NewHostWallet(f.root, 1)
	planOK(t, err)
	moved = false
	lost, err := changing.BTCTHoldings(ctx, emptyWallet.Address(), nil, 1)
	if !moved || !errors.Is(err, indexapi.ErrChanged) || !reflect.DeepEqual(lost, xap.BTCTHoldingsPage{}) {
		t.Fatalf("moving native view was reported as an empty portfolio: %v", err)
	}
	r.dir = t.TempDir()
	r.start(t)
	liveReady(t, f, r.c)
	found, err := r.c.BTCTHoldings(ctx, restore().Address(), nil, indexapi.MaxItems)
	planOK(t, err)
	if len(found.Rows) != 1 || found.Next != nil || found.Rows[0].Ticker != "gas" || found.Rows[0].DeployID != r.id {
		t.Fatal("cold sponsor could not discover GAS by address")
	}
	p, err := r.c.BTCTHistory(ctx, address, found.Rows[0].Ticker, nil, 10)
	planOK(t, err)
	check(p, 2, 50)
	if p.Heads != found.Heads || !reflect.DeepEqual(*p.Balance, found.Rows[0].AccountBalance) {
		t.Fatal("sponsor balance did not match the recovered actions")
	}
	coins, err := r.c.BTCFunding(ctx, address, nil, 10)
	planOK(t, err)
	var coin xap.BitcoinFeeInput
	for _, u := range coins.Coins {
		if u.TxID == ack.HostTxID && u.HostReady && u.ValueSat > acctHostFee+330 {
			coin = u.Input
		}
	}
	if coins.Heads != p.Heads || len(coin.PreviousTransaction) == 0 {
		t.Fatal("missing the recovered sponsor's native change")
	}
	spend := acctSpend{prev: coin.PreviousTransaction, vout: coin.OutputIndex}
	self := func(n int64) xap.BTCAccountRequest {
		return acctReq(spend, oneTransfer("gas", transfer(n), acctGasPrec), []string{address})
	}
	if signed, err := r.c.SignBTCAccount(ctx, restore(), net, r.x, self(36)); !errors.Is(err, xap.ErrBTCAccountPreflight) || signed != nil {
		t.Fatalf("self receipt funded its own gross debit: %v", err)
	}
	selfTx, err := r.c.SignBTCAccount(ctx, restore(), net, r.x, self(35))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, selfTx, 119), acctGas(15), true)
	p = read(r.c, address, nil, 10)
	check(p, 3, 35)
	row := p.Rows[2]
	if row.Sent.Cmp(acctGas(35)) != 0 || row.Received.Cmp(row.Sent) != 0 || row.Fee.Cmp(acctGas(15)) != 0 {
		t.Fatal("self transfer was netted before fee and balance checks")
	}
	amount := new(big.Int).Sub(p.Balance.Spendable, acctGas(15))
	all, err := r.c.SignBTCAccount(ctx, restore(), net, r.x, acctReq(acctChangeFor(t, script, selfTx),
		oneTransfer("gas", amount.Int64(), acctGasPrec), []string{f.addr}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, all, 120), acctGas(15), true)
	final := read(r.c, address, nil, 10)
	check(final, 4, 0)
	empty, err := r.c.BTCTHoldings(ctx, address, nil, 1)
	planOK(t, err)
	if empty.Heads != final.Heads || len(empty.Rows) != 0 || empty.Next != nil {
		t.Fatal("zero balance remained in nonzero T holdings")
	}
	checkSponsorTransfers(t, r, script, fund.HostTxID(), ack.HostTxID, selfTx.HostTxID(), all.HostTxID())
	t.Log("T statement recovered a 15 GAS sponsor, 50 received, 35 self-payment and 20 returned, ending at zero")

	// Fund the host before either new receipt exists. The outgoing amount
	// exceeds each receipt. Only the account balance can pay it in full.
	independent := acctFundRecipient(t, f, address, script, 121, r.c)
	change := acctSpend{prev: raw, vout: 1}
	var income [2]*xap.SignedBTCAccount
	for n := range income {
		income[n], err = r.c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(change, oneTransfer("gas", transfer(20), acctGasPrec), []string{address}))
		planOK(t, err)
		checkAcctFee(t, sendAcct(t, f, r.c, income[n], 122+n), acctGas(15), true)
		change = acctChange(t, f, income[n])
	}
	r.dir = t.TempDir()
	r.start(t)
	liveReady(t, f, r.c)
	check(read(r.c, restore().Address(), nil, 10), 6, 40)
	payment := func(n int64) xap.BTCAccountRequest {
		return acctReq(independent, oneTransfer("gas", transfer(n), acctGasPrec), []string{f.addr})
	}
	if s, err := r.c.SignBTCAccount(ctx, restore(), net, r.x, payment(26)); !errors.Is(err, xap.ErrBTCAccountPreflight) || s != nil {
		t.Fatal("aggregate account overspend including GAS")
	}
	merged, err := r.c.SignBTCAccount(ctx, restore(), net, r.x, payment(25))
	planOK(t, err)
	host := boundaryTx(t, merged.Bytes())
	if len(host.TxIn) != 1 || host.TxIn[0].PreviousOutPoint.Hash != boundaryTx(t, independent.prev).TxHash() || host.TxIn[0].PreviousOutPoint.Index != independent.vout {
		t.Fatal("unexpected host funding")
	}
	frame := planBTCBytes(t, "BTC T merged", merged)
	if len(frame.Data) != len(e.Data) || len(frame.Authorization) != 0 || len(frame.Proofs) != 0 || bytes.Contains(frame.Data, script) {
		t.Fatal("receipt history grew the T payment")
	}
	for _, prior := range income {
		h := boundaryTx(t, prior.Bytes()).TxHash()
		if bytes.Contains(frame.Data, h[:]) || host.TxIn[0].PreviousOutPoint.Hash == h {
			t.Fatal("past receipt became a spending input")
		}
	}
	debit := sendAcct(t, f, r.c, merged, 124)
	checkAcctFee(t, debit, acctGas(15), true)
	after := read(r.c, address, nil, 10)
	check(after, 7, 0)
	lastRow := after.Rows[6]
	if lastRow.Sent.Cmp(acctGas(25)) != 0 || lastRow.Fee.Cmp(acctGas(15)) != 0 || lastRow.Received.Sign() != 0 || len(debit.Result.Changes) != 3 {
		t.Fatal("wrong debit, GAS or asset change")
	}
	t.Log("cold T account 20 + 20 paid 25 + 15 GAS with one pre-existing BTC funding input and no XAP change")

}
