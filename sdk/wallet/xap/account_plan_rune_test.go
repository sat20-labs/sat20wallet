//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/indexer/indexer/runes/runestone"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"lukechampine.com/uint128"
)

// One source asset. Burn 35, then 15, finally 50 without XAP. The last
// payment cannot be recovered by presenting an earlier burn or its change.
func TestAccountPlanRune(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	f, c, net := r.f, r.c, &chaincfg.RegressionNetParams
	recipient, _ := offlineBTCAccount(t)
	target := acctScript(t, recipient, net)
	name, err := runestone.RuneFromString("SATXAPREPLAYRUNE")
	planOK(t, err)
	premine := uint128.From64(100)
	precision := uint8(2)
	etching := &runestone.Etching{Rune: name, Premine: &premine, Divisibility: &precision}
	script, err := (&runestone.Runestone{Etching: etching}).Encipher()
	planOK(t, err)
	first := planInscription(t, r, 116, f.addr, satwallet.InscriptionData{ContentType: "application/octet-stream", Body: name.Commitment(), RevealTxNullData: script}, 6)
	var reveal wire.MsgTx
	planOK(t, reveal.Deserialize(bytes.NewReader(first.prev)))
	stone, err := new(runestone.Runestone).DecipherFromTx(&reveal)
	planOK(t, err)
	if stone.Runestone == nil || stone.Runestone.Etching == nil || stone.Runestone.Etching.Rune == nil || *stone.Runestone.Etching.Rune != *name {
		t.Fatal("etching not committed")
	}
	const ticker = "123:1#runes"
	req := func(coin acctSpend, q int64) xap.BTCAccountRequest {
		i := oneTransfer(ticker, q, precision)
		i.Operation, i.Ticker, i.GasFee = envelope.Mint, ticker, acctGas(105)
		return acctReq(coin, i)
	}
	sign := func(coin acctSpend, n int64) *xap.SignedBTCAccount {
		t.Helper()
		signed, err := c.SignBTCAccount(ctx, f.host, net, r.x, req(coin, n))
		planOK(t, err)
		tx, err := indexapi.ReadBTCOriginal(signed.HostTxID(), signed.Bytes())
		planOK(t, err)
		b, err := new(runestone.Runestone).DecipherFromTx(tx)
		planOK(t, err)
		if b.Runestone == nil || len(b.Runestone.Edicts) != 1 || b.Runestone.Edicts[0].Output != 1 || b.Runestone.Edicts[0].Amount != uint128.From64(uint64(n)) ||
			b.Runestone.Edicts[0].ID.String() != "123:1" || len(tx.TxOut) != 3 || !bytes.Equal(tx.TxOut[0].PkScript, f.script) {
			t.Fatal("wrong burn or beneficiary")
		}
		payload, found, err := chainindex.OPReturn(tx.TxOut[2].PkScript, acctMaxData)
		planOK(t, err)
		if !found {
			t.Fatal("missing XAP mint")
		}
		t.Logf("BTC Rune %d units: host without data outputs %d B, Runes output %d B, XAP output %d B (payload %d B), signed %d B", n, tx.SerializeSize()-tx.TxOut[1].SerializeSize()-tx.TxOut[2].SerializeSize(), tx.TxOut[1].SerializeSize(), tx.TxOut[2].SerializeSize(), len(payload), tx.SerializeSize())
		return signed
	}
	reject := func(q xap.BTCAccountRequest) {
		t.Helper()
		if _, err := c.SignBTCAccount(ctx, f.host, net, r.x, q); !errors.Is(err, xap.ErrBTCAccountPreflight) {
			t.Fatalf("source preflight: %v", err)
		}
	}
	if _, err := xap.SignBTCAccount(ctx, f.host, net, r.x, req(first, 35)); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("offline burn: %v", err)
	}
	reject(req(first, 101))
	wrong := req(first, 35)
	wrong.Instruction.GasFee = acctGas(104)
	reject(wrong)
	a := sign(first, 35)
	ev := sendAcct(t, f, c, a, 124)
	checkAcctFee(t, ev, acctGas(105), true)
	pending := acctBalance(t, c, acctReady(t, f, c, 124), f.script, ticker)
	if pending.Spendable.Sign() != 0 || pending.Immature.Cmp(big.NewInt(35)) != 0 {
		t.Fatal("external mint maturity")
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{ev.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	back := acctReady(t, f, c, 124)
	if back.Head.Hash == ev.Block.Hash {
		t.Fatal("empty replacement retained the original BTC 124 block")
	}
	if back.Fees.Sign() != 0 {
		t.Fatal("burn fee survived rewind")
	}
	if _, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{HostQuery: back.HostQuery, Head: back.Head, Ticker: ticker}); !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("origin survived rewind: %v", err)
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(a.Bytes())}}, nil)
	checkAcctFee(t, acctTx(t, c, acctReady(t, f, c, 125), a.HostTxID()), acctGas(105), true)
	second := acctChange(t, f, a)
	reject(req(second, 66))
	b := sign(second, 15)
	checkAcctFee(t, sendAcct(t, f, c, b, 126), acctGas(105), true)
	// An ordinary Runes-only transaction burns the remainder. It has
	// no XAP envelope. A subsequent attempt cannot claim that event.
	prev, err := indexapi.ReadBTCOriginal(b.HostTxID(), b.Bytes())
	planOK(t, err)
	data, err := req(acctChange(t, f, b), 50).Instruction.RuneScript()
	planOK(t, err)
	tx := wire.NewMsgTx(2)
	op := wire.OutPoint{Hash: prev.TxHash(), Index: 0}
	tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
	tx.AddTxOut(wire.NewTxOut(prev.TxOut[0].Value-acctHostFee, f.script))
	tx.AddTxOut(wire.NewTxOut(0, data))
	fetch := txscript.NewMultiPrevOutFetcher(map[wire.OutPoint]*wire.TxOut{op: prev.TxOut[0]})
	planOK(t, f.root.(*satwallet.InternalWallet).SignTx(tx, fetch))
	raw, err := satwallet.GetTxHex(tx)
	planOK(t, err)
	var id string
	f.node.call(t, ctx, "", "sendrawtransaction", []any{raw}, &id)
	if id != tx.TxHash().String() {
		t.Fatal("rune-only burn changed")
	}
	acctBlocks(t, f, 1)
	acctReady(t, f, c, 127)
	original, err := hex.DecodeString(raw)
	planOK(t, err)
	reject(req(acctSpend{prev: original}, 1))
	acctBlocks(t, f, 4)
	s := acctReady(t, f, c, 131)
	bal := acctBalance(t, c, s, f.script, ticker)
	if bal.Spendable.Cmp(big.NewInt(35)) != 0 || bal.Immature.Cmp(big.NewInt(15)) != 0 {
		t.Fatal("separate burn maturation")
	}
	acctBlocks(t, f, 1)
	acctReady(t, f, c, 132)
	send, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend, oneTransfer(ticker, 20, precision), []string{recipient}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, send, 133), acctGas(15), true)
	check := func() {
		t.Helper()
		s := acctReady(t, f, r.c, 133)
		reg := acctAsset(t, r.c, s, ticker)
		origin, ok := reg.Origin()
		if !ok || origin.Chain != r.x.Chain || origin.ID != "123:1" ||
			origin.Protocol != "runes" || reg.TxID != reveal.TxHash().String() || reg.Terms.Precision != precision || reg.Issued.Cmp(big.NewInt(50)) != 0 ||
			s.Fees.Cmp(acctGas(225)) != 0 {
			t.Fatal("wrong source, issue total or fee after replay")
		}
		for i, mint := range []*xap.SignedBTCAccount{a, b} {
			st, err := r.c.BTCTransaction(ctx, mint.HostTxID())
			planOK(t, err)
			if st.Host.Event == nil || !st.Host.Event.Result.Accepted() {
				t.Fatal("external mint disappeared")
			}
			if st.Host.Event.Block.Height != int64(125+i) || !bytes.Equal(st.Host.Original, mint.Bytes()) {
				t.Fatal("external mint height or signed original changed")
			}
		}
		if acctBalance(t, r.c, s, f.script, ticker).Spendable.Cmp(big.NewInt(30)) != 0 || acctBalance(t, r.c, s, target, ticker).Spendable.Cmp(big.NewInt(20)) != 0 {
			t.Fatal("wrong external transfer")
		}
		// A Rune has no XAP DEPLOY or fixed mint batch. Recover it from
		// the recipient address and independently replay the issuer's debits.
		funds, err := r.c.BTCTHoldings(ctx, recipient, nil, indexapi.MaxItems)
		planOK(t, err)
		// Reconcile both variable issuance amounts on separate pages
		// with the confirmed public transfer and both remaining balances.
		var after *xap.MintCursor
		for i, id := range []string{a.HostTxID(), b.HostTxID()} {
			page, e := r.c.AccountMints(ctx, ticker, after, 1)
			planOK(t, e)
			if page.Heads != funds.Heads || page.Chain != r.x.Chain || len(page.Rows) != 1 || (page.Next == nil) != (i == 1) || page.Supply.Asset.TxID != reg.TxID {
				t.Fatal("external mint cursor or etching changed")
			}
			row := page.Rows[0]
			if row.TxID != id || row.Amount.Cmp(big.NewInt([]int64{35, 15}[i])) != 0 || row.Issued.Cmp(big.NewInt([]int64{35, 50}[i])) != 0 || row.MatureAt != uint64(131+i) || row.Fee.Cmp(acctGas(105)) != 0 {
				t.Fatal("external mint must preserve actual burn, cumulative issuance and fee")
			}
			after = page.Next
		}
		flows, e := r.c.AccountTransfers(ctx, r.x.Chain, ticker, nil, 1)
		planOK(t, e)
		if flows.Heads != funds.Heads || flows.Total != 1 || len(flows.Rows) != 1 || flows.Next != nil || flows.Rows[0].TxID != send.HostTxID() || len(flows.Rows[0].Payments) != 1 || flows.Rows[0].Fee.Cmp(acctGas(15)) != 0 {
			t.Fatal("external public transfer missing or counted a mint")
		}
		pay := flows.Rows[0].Payments[0]
		if pay.From != hex.EncodeToString(f.script) || pay.To != hex.EncodeToString(target) || pay.Amount.Cmp(big.NewInt(20)) != 0 || pay.Precision != precision {
			t.Fatal("wrong source or public beneficiary for external transfer")
		}
		holders, e := r.c.AccountHolders(ctx, r.x.Chain, ticker, nil, 2)
		planOK(t, e)
		want := map[string]int64{pay.From: 30, pay.To: 20}
		if holders.Heads != funds.Heads || holders.Total != 2 || len(holders.Rows) != 2 || holders.Next != nil {
			t.Fatal("external holder coverage")
		}
		for _, row := range holders.Rows {
			n, ok := want[row.Owner]
			if !ok || row.Spendable.Cmp(big.NewInt(n)) != 0 || row.Immature.Sign() != 0 {
				t.Fatal("external holder balance")
			}
			delete(want, row.Owner)
		}
		if funds.Next != nil || len(funds.Rows) != 1 || funds.Rows[0].Ticker != ticker || funds.Rows[0].Precision != precision ||
			funds.Rows[0].Spendable.Cmp(big.NewInt(20)) != 0 || funds.Rows[0].Immature.Sign() != 0 {
			t.Fatal("external holding missing from wallet")
		}
		history, err := r.c.BTCTHistory(ctx, f.addr, ticker, nil, indexapi.MaxItems)
		planOK(t, err)
		if history.Next != nil || history.Heads != funds.Heads || history.Balance == nil || history.Balance.Spendable.Cmp(big.NewInt(30)) != 0 ||
			len(history.Rows) != 3 || history.Rows[0].Received.Cmp(big.NewInt(35)) != 0 || history.Rows[1].Received.Cmp(big.NewInt(15)) != 0 ||
			history.Rows[2].Sent.Cmp(big.NewInt(20)) != 0 || history.Rows[0].MatureAt != 131 || history.Rows[1].MatureAt != 132 {
			t.Fatal("external transfer history did not reconcile")
		}
	}
	check()
	r.dir = t.TempDir()
	r.reopenNative(t)
	r.replay(t)
	check()
	t.Log("100 source units, 50 minted in two burns, 50 burned without XAP, 20 transferred, total fees 225 GAS, cold replay agreed")
}
