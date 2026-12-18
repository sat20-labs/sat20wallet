//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// The endorser and issuer sign independently. The endorser later
// contributes 40 from two host inputs. Only the issuer pays the GAS fee.
func TestAccountPlanShared(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	f, c, net := r.f, r.c, &chaincfg.RegressionNetParams
	address, restore := offlineBTCAccount(t)
	target, holder := offlineBTCAccount(t)
	other, next := offlineBTCAccount(t)
	script := acctScript(t, address, net)
	const ticker = "xapnamed"
	terms := acctTerms(ticker, 100)
	ins := accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}
	var err error
	ins.Naming, err = restore().AuthorizeBTCName(r.x, f.addr, terms)
	planOK(t, err)
	wrong := ins
	altered := acctTerms(ticker, 50)
	wrong.Terms = &altered
	if _, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend, wrong)); err == nil {
		t.Fatal("accepted a changed mint batch after endorsement")
	}
	named, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend, ins))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, named, 116), acctGas(10000), true)
	fund, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(acctChange(t, f, named),
		oneTransfer("gas", acctGas(40).Int64(), acctGasPrec), []string{address}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, fund, 117), acctGas(15), true)
	money := acctFundRecipient(t, f, address, script, 118, c)
	// An independent host transaction can authorize the same account
	// balance. Neither payment conflicts at the Bitcoin UTXO layer.
	altA := acctFundRecipient(t, f, address, script, 119, c)
	altB := acctFundRecipient(t, f, f.addr, f.script, 120, c)
	split := func(n int64) []accountbtc.Portion { return []accountbtc.Portion{{Ticker: "gas", Amount: acctGas(n)}} }
	request := func(n int64) xap.BTCSharedRequest {
		outputs := oneTransfer("gas", acctGas(45).Int64(), acctGasPrec).Outputs
		rest := oneTransfer("gas", acctGas(5).Int64(), acctGasPrec).Outputs[0]
		rest.Vout = 1
		return xap.BTCSharedRequest{
			Recipients: []string{target, other},
			Outputs:    append(outputs, rest),
			Funding: []xap.BTCSharedFunding{
				{Address: address, Parts: split(n), Inputs: []xap.BitcoinFeeInput{
					{PreviousTransaction: fund.Bytes(), OutputIndex: 0},
					{PreviousTransaction: money.prev, OutputIndex: money.vout}}},
				{Address: f.addr, Parts: split(50 - n), Inputs: acctReq(acctChange(t, f, fund), accountbtc.Instruction{}).Funding}},
			GasFee: acctGas(30), Budget: xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee},
		}
	}
	if _, err := c.AssembleBTCShared(ctx, request(41)); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("one payer exceeded its balance: %v", err)
	}
	req := request(40)
	d, err := c.AssembleBTCShared(ctx, req)
	planOK(t, err)
	if err := c.SignBTCShared(ctx, restore(), d, request(39)); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("wallet accepted a changed share: %v", err)
	}
	planOK(t, c.SignBTCShared(ctx, restore(), d, req))
	if _, err := c.FinishBTCShared(ctx, d); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("released a partial payment: %v", err)
	}
	planOK(t, c.SignBTCShared(ctx, f.host, d, req))
	signed, err := c.FinishBTCShared(ctx, d)
	planOK(t, err)
	again := request(40)
	again.Funding[0].Inputs = acctReq(altA, accountbtc.Instruction{}).Funding
	again.Funding[1].Inputs = acctReq(altB, accountbtc.Instruction{}).Funding
	d2, err := c.AssembleBTCShared(ctx, again)
	planOK(t, err)
	planOK(t, c.SignBTCShared(ctx, f.host, d2, again))
	planOK(t, c.SignBTCShared(ctx, restore(), d2, again))
	second, err := c.FinishBTCShared(ctx, d2)
	planOK(t, err)
	for _, tx := range []*xap.SignedBTCAccount{signed, second} {
		ack, err := c.BroadcastBTCAccount(ctx, tx)
		planOK(t, err)
		if ack.HostTxID != tx.HostTxID() || ack.Result != "submitted" {
			t.Fatal("joint submission changed the original")
		}
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{signed.HostTxID(), second.HostTxID()}}, nil)
	check := func(c *xap.IndexClient) {
		t.Helper()
		s := acctReady(t, f, c, 121)
		ev := acctTx(t, c, s, signed.HostTxID())
		later := acctTx(t, c, s, second.HostTxID())
		checkAcctFee(t, ev, acctGas(30), true)
		checkAcctFee(t, later, acctGas(30), false)
		if ev.FeePayer != hex.EncodeToString(f.script) || later.FeePayer != ev.FeePayer ||
			ev.Position != 1 || later.Position != 2 || ev.Block != s.Head || later.Block != s.Head ||
			len(later.Result.Outcomes) != 1 || later.Result.Outcomes[0].Reason != "insufficient spendable balance" ||
			len(later.Result.Changes) != 1 || later.Result.Changes[0].Owner != ev.FeePayer ||
			later.Result.Changes[0].DeployID != r.id || later.Result.Changes[0].Delta.Cmp(acctGas(-30)) != 0 ||
			s.Fees.Cmp(acctGas(10000+15+30+30)) != 0 {
			t.Fatal("same-block conflict did not retain exactly one fee per signed request")
		}
		name, id, err := c.BTCName(ctx, ticker)
		planOK(t, err)
		if name != address || id != named.HostTxID() {
			t.Fatal("independent naming address lost")
		}
		actions, err := c.AccountTransfers(ctx, r.x.Chain, "gas", nil, 4)
		planOK(t, err)
		if len(actions.Rows) != 2 || actions.Next != nil {
			t.Fatal("expected funding and one joint action")
		}
		joint := actions.Rows[1]
		if joint.TxID != signed.HostTxID() || len(joint.Payments) != 2 || len(joint.SplitCredits) != 2 ||
			joint.Payments[0].To != "" || joint.SplitCredits[0].From != "" ||
			joint.Payments[0].Amount.Cmp(acctGas(40)) != 0 || joint.SplitCredits[0].Amount.Cmp(acctGas(45)) != 0 {
			t.Fatal("joint receipts must be independent of each payer's debit")
		}
		for _, row := range []struct {
			who                 string
			sent, received, fee int64
		}{
			{address, 40, 0, 0}, {f.addr, 10, 0, 30}, {target, 0, 45, 0}, {other, 0, 5, 0},
		} {
			p, err := c.BTCTHistory(ctx, row.who, "gas", nil, 16)
			planOK(t, err)
			if p.Next != nil || len(p.Rows) == 0 || p.Balance == nil {
				t.Fatal("missing payer or recipient")
			}
			last := len(p.Rows) - 1
			if row.who == f.addr {
				y := p.Rows[last]
				if last == 0 || y.TxID != second.HostTxID() || y.Accepted || y.Sent.Sign() != 0 || y.Received.Sign() != 0 || y.Fee.Cmp(acctGas(30)) != 0 {
					t.Fatal("rejected payment left a principal movement or lost its fee")
				}
				last--
			} else if p.Balance.Spendable.Cmp(acctGas(row.received)) != 0 {
				t.Fatal("failed request changed a balance")
			}
			x := p.Rows[last]
			if !x.Accepted || x.TxID != signed.HostTxID() || x.Sent.Cmp(acctGas(row.sent)) != 0 || x.Received.Cmp(acctGas(row.received)) != 0 || x.Fee.Cmp(acctGas(row.fee)) != 0 {
				t.Fatal("wrong signed gross amounts or duplicated fee")
			}
		}
	}
	check(c)
	r.dir = t.TempDir()
	r.reopenNative(t)
	r.replay(t)
	check(r.c)
	checkOrdinalName(t, r, target, holder(), other, next())
}

// Use the existing wallet commit/reveal path for both protocol origins.
// The first value-bearing reveal output is the destination.
func planInscription(t *testing.T, r *planChainRun, h int, addr string, data satwallet.InscriptionData, depth int) acctSpend {
	t.Helper()
	f, c, ctx := r.f, r.c, t.Context()
	coin := acctFundRecipient(t, f, f.addr, f.script, h, c)
	var parent wire.MsgTx
	planOK(t, parent.Deserialize(bytes.NewReader(coin.prev)))
	op := wire.OutPoint{Hash: parent.TxHash(), Index: coin.vout}
	req := &satwallet.InscriptionRequest{
		CommitTxPrevOutputList: satwallet.PrevOutputs{{OutPointStr: op.String(), OutValue: *parent.TxOut[coin.vout]}},
		CommitFeeRate:          2, RevealFeeRate: 2, RevealOutValue: 120000, MinChangeValue: 330,
		InscriptionData: data, DestAddress: addr, ChangeAddress: f.addr, Signer: f.root.(*satwallet.InternalWallet).SignTx,
	}
	batch, err := satwallet.NewInscriptionTool(&chaincfg.RegressionNetParams, req)
	planOK(t, err)
	for i, tx := range []*wire.MsgTx{batch.CommitTx, batch.RevealTx} {
		raw, err := satwallet.GetTxHex(tx)
		planOK(t, err)
		var id string
		f.node.call(t, ctx, "", "sendrawtransaction", []any{raw}, &id)
		if id != tx.TxHash().String() {
			t.Fatal("source transaction changed")
		}
		count := 1
		if i == 0 {
			count = depth
		}
		acctBlocks(t, f, count)
		h += count
		acctReady(t, f, c, int64(h))
	}
	var raw bytes.Buffer
	planOK(t, batch.RevealTx.Serialize(&raw))
	script := acctScript(t, addr, &chaincfg.RegressionNetParams)
	for i, o := range batch.RevealTx.TxOut {
		if o.Value == 0 {
			continue
		}
		if !bytes.Equal(o.PkScript, script) {
			t.Fatal("wrong inscription destination")
		}
		return acctSpend{prev: raw.Bytes(), vout: uint32(i)}
	}
	t.Fatal("missing inscription")
	return acctSpend{}
}

func checkOrdinalName(t *testing.T, r *planChainRun, addr string, holder *xap.HostWallet, other string, next *xap.HostWallet) {
	t.Helper()
	ctx, f, c, net := t.Context(), r.f, r.c, &chaincfg.RegressionNetParams
	const did = "example.sats"
	coin := planInscription(t, r, 122, addr, satwallet.InscriptionData{ContentType: "text/plain;charset=utf-8", Body: []byte(did)}, 1)
	fee := acctFundRecipient(t, f, f.addr, f.script, 125, c)
	issue := func(w *xap.HostWallet, ticker string) accountbtc.Instruction {
		t.Helper()
		a := acctTerms(ticker, 25)
		n, err := w.AuthorizeBTCDID(r.x, f.addr, a, did)
		planOK(t, err)
		i := accountbtc.Instruction{Operation: envelope.Deploy, Terms: &a, GasFee: acctGas(10000)}
		i.DID, i.Naming = did, n
		return i
	}
	first := issue(holder, "didfirst")
	changed := first
	changed.DID = "different.sats"
	if _, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(fee, changed)); err == nil {
		t.Fatal("changed DID retained approval")
	}
	if _, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(fee, issue(next, "didfirst"))); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("non-controller approved: %v", err)
	}
	a, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(fee, first))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, a, 126), acctGas(10000), true)
	// Collect both signatures before inclusion. Move the inscribed sat
	// first in the next block. The obsolete endorsement must be charged
	// but cannot reserve the ticker for the former controller.
	old := issue(holder, "didnext")
	stale, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(acctChange(t, f, a), old))
	planOK(t, err)
	move, err := c.SignBTCAccount(ctx, holder, net, r.x, acctReq(coin, oneTransfer("gas", acctGas(1).Int64(), acctGasPrec), []string{other}))
	planOK(t, err)
	for _, tx := range []*xap.SignedBTCAccount{move, stale} {
		ack, err := c.BroadcastBTCAccount(ctx, tx)
		planOK(t, err)
		if ack.HostTxID != tx.HostTxID() || ack.Result != "submitted" {
			t.Fatal("DID submission changed")
		}
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{move.HostTxID(), stale.HostTxID()}}, nil)
	s := acctReady(t, f, c, 127)
	checkAcctFee(t, acctTx(t, c, s, move.HostTxID()), acctGas(15), true)
	bad := acctTx(t, c, s, stale.HostTxID())
	checkAcctFee(t, bad, acctGas(10000), false)
	if len(bad.Result.Outcomes) != 1 || bad.Result.Outcomes[0].Reason != "invalid naming authorization" {
		t.Fatal("DID mismatch rejected for another reason")
	}
	fee = acctChange(t, f, stale)
	if _, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(fee, old)); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("old DID accepted: %v", err)
	}
	b, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(fee, issue(next, "didnext")))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, b, 128), acctGas(10000), true)
	check := func() {
		t.Helper()
		for _, row := range []struct{ ticker, owner, id string }{{"didfirst", addr, a.HostTxID()}, {"didnext", other, b.HostTxID()}} {
			name, id, err := r.c.BTCDID(ctx, row.ticker)
			planOK(t, err)
			owner, tx, err := r.c.BTCName(ctx, row.ticker)
			planOK(t, err)
			if name != did || owner != row.owner || id != row.id || tx != id {
				t.Fatal("DID ownership did not follow deployment position")
			}
		}
		name, _, err := r.c.BTCDID(ctx, "xapnamed")
		planOK(t, err)
		if name != "" {
			t.Fatal("address only authorization promoted to a DID")
		}
	}
	check()
	r.dir = t.TempDir()
	r.reopenNative(t)
	r.replay(t)
	check()
	t.Log("Ordinals DID transferred before the second deployment, only the current controller endorsed it, old endorsement preserved on cold replay")
}
