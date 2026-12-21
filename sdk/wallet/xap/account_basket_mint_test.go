//go:build xapnative && xap_account_regtest && xap_plan_chain && xap_rules_20261216 && (darwin || linux)

package xap_test

import (
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	"github.com/sat20-labs/xaplib/wire"
)

// One parameter set and two real issuer paths. Neither account owns
// the asset before issuance. The first T credit is a conversion.
func TestAccountBasketMint(t *testing.T) {
	ctx := t.Context()
	t1 := txcore.SemiInputLayout{Tier: txcore.TierTransparent, Entries: 1}
	m1 := txcore.SemiInputLayout{Tier: txcore.TierAssetHidden, Entries: 1}
	set := basketParameters(t,
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{t1}, Groups: [][]int{{1}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m1}, Transparent: []int{1}})
	params, pin, err := txcore.PrepareCDevelopment(liveBudget)
	planOK(t, err)
	prover, err := txcore.LoadCDevelopment(liveBudget, params, pin)
	planOK(t, err)
	r := planBaskets(t, nil, 1, newPlanPOS(t), "", nil, set, &prover.CVerifier)
	f, g := r.f, r.g
	btc, eth := "xapcedar", "xapfir"
	issuer := func() *xap.HostWallet { w, err := xap.NewHostWallet(f.root, 0); planOK(t, err); return w }
	cb, ce := "xapbirch", "xapelm"
	for j, name := range []string{btc, eth, cb, ce} {
		terms := acctTerms(name, 25)
		terms.MintMode = txcore.TierAssetHidden
		if name == cb || name == ce {
			terms.MintMode = wire.TierAmountHidden
		}
		if name == eth || name == ce {
			terms.MintChain, terms.SelfMint = accounteth.Chain, false
		}
		signed, err := r.c.SignBTCAccount(ctx, f.host, &chaincfg.RegressionNetParams, r.x, acctReq(r.spend,
			accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
		planOK(t, err)
		checkAcctFee(t, sendAcct(t, f, r.c, signed, 116+j), acctGas(10000), true)
		r.spend = acctChange(t, f, signed)
	}
	acctBlocks(t, f, 2)
	acctReady(t, f, r.c, 121)
	assets := func(name string) []txcore.TieredPublicAsset {
		return []txcore.TieredPublicAsset{{Ticker: name, Amount: big.NewInt(25)}}
	}
	check := func(name string, immature, private bool) {
		t.Helper()
		s, _, err := r.c.AccountSupply(ctx, name)
		planOK(t, err)
		totals := s.Bitcoin
		if name == eth {
			totals = s.Ethereum
		}
		if s.Asset.Issued.Cmp(big.NewInt(25)) != 0 || totals.Immature.Sign() != 0 || totals.InTransit.Sign() != 0 ||
			immature && totals.ImmatureM.Cmp(big.NewInt(25)) != 0 ||
			!immature && private && totals.NetToM.Cmp(big.NewInt(25)) != 0 ||
			!private && totals.Spendable.Cmp(big.NewInt(25)) != 0 {
			t.Fatalf("wrong %s supply after issuing one M batch", name)
		}
		page, err := r.c.AccountMints(ctx, name, nil, 1)
		planOK(t, err)
		if len(page.Rows) != 1 || page.Next != nil || page.Rows[0].Fee.Cmp(acctGas(125)) != 0 || page.Rows[0].Amount.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("wrong signed private mint in history")
		}
	}
	invoice, err := issuer().BTCMInvoice(r.x)
	planOK(t, err)
	fund := func(fee int64) xap.BTCBasketRequest {
		return xap.BTCBasketRequest{Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}},
			Budget: xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}, GasFee: acctGas(fee)}
	}
	mint := fund(125)
	mint.Mint = true
	mint.Outputs = []xap.BTCBasketRecipient{{ToM: &invoice, Assets: assets(btc)}}
	raw, err := r.c.SignBTCBasket(ctx, issuer(), set, mint)
	planOK(t, err)
	ev := sendAcct(t, f, r.c, raw, 122)
	checkAcctFee(t, ev, acctGas(125), true)
	if ev.Operation != envelope.Mint || len(ev.Result.Created) != 1 || len(ev.Result.Changes) != 1 {
		t.Fatal("wrong BTC mint effects")
	}
	r.spend = acctChange(t, f, raw)
	check(btc, true, true)
	view, err := r.c.RestoreBTCBaskets(ctx, issuer(), 1)
	planOK(t, err)
	if len(view.Outputs) != 1 || view.Outputs[0].MatureAt != 128 || view.Immature[btc] == nil || view.Immature[btc].Cmp(big.NewInt(25)) != 0 || view.Spendable[btc] != nil {
		t.Fatal("BTC maturity")
	}
	mintKeys := basketViewKeys(t, r)
	defer mintKeys.Clear()
	btcReceipt := checkBasketDisclosure(t, r.c, mintKeys, r.x.Chain, view.Outputs[0].Point, true, btc, big.NewInt(25))
	back := fund(55)
	back.Points = []envelope.OutPoint{view.Outputs[0].Point}
	back.Outputs = []xap.BTCBasketRecipient{{ToT: f.addr, Assets: assets(btc)}}
	if got, err := r.c.SignBTCBasket(ctx, issuer(), set, back); err == nil || got != nil {
		t.Fatal("spent immature BTC output")
	}
	acctBlocks(t, f, 5)
	acctReady(t, f, r.c, 127)
	signed, err := r.c.SignBTCBasket(ctx, issuer(), set, back)
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, signed, 128), acctGas(55), true)
	planOK(t, r.c.VerifyBasketMDisclosure(ctx, btcReceipt))
	check(btc, false, false)
	r.spend = acctChange(t, f, signed)
	r.native.confirm(t, r.replay(t))
	source := payPlanItem(t, r, 128, true, "", []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(425)}})
	claimPlanItem(t, r, source, "")
	r.ethThrough(t, 129)
	r.replay(t)
	status, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	code, err := issuer().ETHMInvoice(x, status.Instance, g.network.Genesis)
	planOK(t, err)
	pay := func(req xap.ETHBasketRequest, height, nonce uint64, fee int64) {
		t.Helper()
		w := issuer()
		draft, err := r.c.PrepareETHBasket(ctx, w, set, req)
		planOK(t, err)
		tx, err := w.SignETHBasket(ctx, r.c, g.network, draft, ethMBudget(nonce))
		planOK(t, err)
		e := r.sendETHM(t, tx, height, fee, true)
		if req.Mint && (e.Operation != envelope.Mint || len(e.Result.Created) != 1 || len(e.Result.Changes) != 1) {
			t.Fatal("wrong ETH mint effects")
		}
	}
	pay(xap.ETHBasketRequest{Mint: true, Assets: assets(eth), ToM: &code, GasFee: acctGas(125)}, 130, 0, 125)
	check(eth, true, true)
	recovered, err := r.c.RestoreETHBaskets(ctx, issuer(), 1)
	planOK(t, err)
	if len(recovered.Outputs) != 1 || recovered.Outputs[0].MatureAt != 258 || recovered.Immature[eth] == nil || recovered.Immature[eth].Cmp(big.NewInt(25)) != 0 || recovered.Spendable[eth] != nil {
		t.Fatal("ETH maturity")
	}
	ethReceipt := checkBasketDisclosure(t, r.c, mintKeys, accounteth.Chain, recovered.Outputs[0].Point, true, eth, big.NewInt(25))
	cMint := func(name string, pending bool) {
		t.Helper()
		var b *xap.CAccountBalance
		var err error
		s, _, err := r.c.AccountSupply(ctx, name)
		planOK(t, err)
		totals := s.Bitcoin
		if name == cb {
			b, err = r.c.RestoreBTCC(ctx, issuer(), prover.CVerifier, name, 1)
		} else {
			totals = s.Ethereum
			b, err = r.c.RestoreETHC(ctx, issuer(), prover.CVerifier, name, 1)
		}
		planOK(t, err)
		public, due := int64(25), int64(0)
		if pending {
			public, due = 0, 25
		}
		if b.Spendable.Sign() != 0 || b.Immature.Cmp(big.NewInt(due)) != 0 || totals.NetToC.Sign() != 0 ||
			totals.ImmatureC.Cmp(big.NewInt(due)) != 0 || totals.Spendable.Cmp(big.NewInt(public)) != 0 ||
			totals.Immature.Sign() != 0 || s.Asset.Issued.Cmp(big.NewInt(25)) != 0 {
			t.Fatalf("C mint supply or reimport %s pending=%v", name, pending)
		}
		page, err := r.c.AccountMints(ctx, name, nil, 1)
		planOK(t, err)
		if len(page.Rows) != 1 || page.Next != nil || page.Rows[0].Fee.Cmp(acctGas(110)) != 0 || page.Rows[0].Amount.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("C mint history or fee")
		}
	}
	ethC := func(mint bool, nonce, height uint64) {
		t.Helper()
		w := issuer()
		q := xap.ETHCRequest{Ticker: ce, Amount: big.NewInt(25), GasFee: acctGas(25), FromC: !mint, Mint: mint}
		fee := int64(25)
		if mint {
			fee, q.GasFee, q.ToC = 110, acctGas(110), &code
		} else {
			q.ToT = code.Address
		}
		draft, err := r.c.PrepareETHC(ctx, w, prover, q)
		planOK(t, err)
		tx, err := w.SignETHBasket(ctx, r.c, g.network, draft, ethMBudget(nonce))
		planOK(t, err)
		e := r.sendETHM(t, tx, height, fee, true)
		if e.Result.Confidential == nil || (e.Operation == envelope.Mint) != mint ||
			mint && (len(e.Result.Changes) != 1 || e.Result.Confidential.MatureAt != height+128) {
			t.Fatal("ETH C mint effects")
		}
	}
	ethC(true, 1, 131)
	cMint(ce, true)
	r.ethThrough(t, 257)
	r.replay(t)
	pay(xap.ETHBasketRequest{Points: []envelope.OutPoint{recovered.Outputs[0].Point}, ToT: code.Address, Assets: assets(eth), GasFee: acctGas(55)}, 258, 2, 55)
	planOK(t, r.c.VerifyBasketMDisclosure(ctx, ethReceipt))
	cMint(ce, true)
	ethC(false, 3, 259)
	cMint(ce, false)
	check(eth, false, false)
	r.dir = t.TempDir()
	r.reopenNative(t)
	check(btc, false, false)
	check(eth, false, false)
	t.Log("BTC SelfMint and ETH PublicMint each issued 25 into one M output and paid 125 GAS, converted to T at h+6 and h+128 and replayed")
	// Continue with the same 25 units and real host funding. Only the
	// recipient description is available while the payment is made.
	orig, err := r.c.BTCTransaction(ctx, source.HostTxID)
	planOK(t, err)
	r.spend = acctSpend{prev: orig.Host.Original, vout: 0}
	verifyETH := checkETHConversions(t, r, prover, issuer, code, eth)
	checkBTCConversions(t, r, prover, issuer, btc, invoice)
	status, err = r.c.AccountStatus(ctx)
	planOK(t, err)
	height := status.Head.Height + 1
	cReq := func(mint bool) xap.BTCCRequest {
		u := fund(25)
		q := xap.BTCCRequest{Funding: u.Funding, Budget: u.Budget, Ticker: cb, GasFee: u.GasFee, Amount: big.NewInt(25), FromC: !mint, Mint: mint}
		if mint {
			q.ToC, q.GasFee = &invoice, acctGas(110)
		} else {
			q.ToT = f.addr
		}
		return q
	}
	first, err := r.c.SignBTCC(ctx, issuer(), prover, cReq(true))
	planOK(t, err)
	e := sendAcct(t, f, r.c, first, int(height))
	checkAcctFee(t, e, acctGas(110), true)
	if e.Operation != envelope.Mint || e.Result.Confidential == nil || e.Result.Confidential.MatureAt != uint64(height+6) || len(e.Result.Changes) != 1 {
		t.Fatal("BTC C mint effects")
	}
	r.spend = acctChange(t, f, first)
	acctBlocks(t, f, 4)
	acctReady(t, f, r.c, height+4)
	cMint(cb, true)
	if got, err := r.c.SignBTCC(ctx, issuer(), prover, cReq(false)); got != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("BTC premature C spend %v", err)
	}
	acctBlocks(t, f, 1)
	acctReady(t, f, r.c, height+5)
	last, err := r.c.SignBTCC(ctx, issuer(), prover, cReq(false))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, last, int(height+6)), acctGas(25), true)
	cMint(cb, false)
	r.dir = t.TempDir()
	r.reopenNative(t)
	cMint(cb, false)
	cMint(ce, false)
	verifyETH()
	t.Log("BTC and ETH direct C mint, first mature spend and cold replay")
}

func checkBTCConversions(t *testing.T, r *planChainRun, p *txcore.CProver, issuer func() *xap.HostWallet, ticker string, self xap.BTCMInvoice) {
	t.Helper()
	ctx, f := t.Context(), r.f
	_, other := offlineBTCAccount(t)
	offline, err := other().BTCMInvoice(r.x)
	planOK(t, err)
	initial, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	height := initial.Head.Height
	payment := func(fromC bool, to *xap.BTCMInvoice, n, fee int64) xap.BTCCRequest {
		q := xap.BTCCRequest{Ticker: ticker, Amount: big.NewInt(n), FromC: fromC, ToC: to, GasFee: acctGas(fee),
			Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}},
			Budget:  xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}}
		if to == nil {
			q.ToT = f.addr
		}
		return q
	}
	send := func(q xap.BTCCRequest) *xap.SignedBTCAccount {
		t.Helper()
		c := r.c
		var check func(string, int)
		if q.FromC && q.ToC != nil && len(q.More) == 0 {
			base, begin, done := paymentClient(t, r)
			scan := base.CaptureBalance()
			_, err := scan.RestoreBTCC(ctx, issuer(), p.CVerifier, ticker, indexapi.MaxItems)
			planOK(t, err)
			_, err = scan.BTCTHoldings(ctx, f.addr, nil, indexapi.MaxItems)
			planOK(t, err)
			planOK(t, scan.KeepBalance(ctx))
			begin()
			c = base.ForTPayment()
			check = done
		}
		signed, err := c.SignBTCC(ctx, issuer(), p, q)
		planOK(t, err)
		height++
		e := sendAcct(t, f, c, signed, int(height))
		if check != nil {
			check("BTC C with funding selected", 5)
		}
		checkAcctFee(t, e, q.GasFee, true)
		if e.Result.Confidential == nil || e.Result.Private != nil || len(e.Result.Departed) != 0 {
			t.Fatal("missing local C effect")
		}
		if len(e.Result.CExtras) != len(q.More) || len(e.Result.Outcomes) != 1+len(q.More) {
			t.Fatal("incomplete BTC C settlement")
		}
		if len(q.More) > 0 {
			next := e.Result.CExtras[0]
			if len(e.Result.Changes) != 2 || next.Before != e.Result.Confidential.Debit || next.Transfer.Public != nil ||
				!next.Transfer.FromC || !next.Transfer.ToC || next.Transfer.Output != 1 || next.DeployID != e.Result.Confidential.DeployID {
				t.Fatal("BTC C settlement lost its ordered debit or charged a second fee")
			}
		}
		row := e.Result.Confidential.Transfer
		if row.FromC != q.FromC || row.ToC != (q.ToC != nil) || (row.Public == nil) != (row.FromC && row.ToC) ||
			row.Public != nil && row.Public.Cmp(q.Amount) != 0 || e.Result.Minimum.Cmp(q.GasFee) != 0 {
			t.Fatal("wrong public payment or fee")
		}
		host, err := indexapi.ReadBTCOriginal(signed.HostTxID(), signed.Bytes())
		planOK(t, err)
		raw, found, err := accountbtc.Recognize(host, acctMaxData)
		planOK(t, err)
		if !found {
			t.Fatal("missing C payment")
		}
		payload, err := envelope.Decode(raw, acctMaxData)
		planOK(t, err)
		if len(payload.Proofs) != 128*(1+len(q.More)) {
			t.Fatal("wrong BTC C proof count")
		}
		_, added, err := accountbtc.CCarrier(host, acctMaxData)
		planOK(t, err)
		t.Logf("BTC h=%d receipts=%d host %d B XAP +%d B payload %d B proofs %d B signed %d B", height, len(q.More)+1, host.SerializeSize()-added, added, len(raw), len(payload.Proofs), host.SerializeSize())
		r.spend = acctChange(t, f, signed)
		return signed
	}
	check := func(left, received, public, fee int64) {
		t.Helper()
		for _, v := range []struct {
			wallet func() *xap.HostWallet
			want   int64
		}{{issuer, left}, {other, received}} {
			amount, err := r.c.RestoreBTCC(ctx, v.wallet(), p.CVerifier, ticker, 1)
			planOK(t, err)
			if amount.Spendable.Cmp(big.NewInt(v.want)) != 0 || amount.Immature.Sign() != 0 {
				t.Fatal("C balance after reimport")
			}
		}
		s, _, err := r.c.AccountSupply(ctx, ticker)
		planOK(t, err)
		if s.Bitcoin.NetToC.Cmp(big.NewInt(left+received)) != 0 || s.Bitcoin.Spendable.Cmp(big.NewInt(public)) != 0 ||
			s.Bitcoin.NetToM.Sign() != 0 || s.Bitcoin.InTransit.Sign() != 0 || s.Asset.Issued.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("C conversion changed supply or transit")
		}
		status := acctReady(t, f, r.c, height)
		if new(big.Int).Sub(status.Fees, initial.Fees).Cmp(acctGas(fee)) != 0 {
			t.Fatal("wrong C fees")
		}
		history, err := r.c.BTCTHistory(ctx, f.addr, ticker, nil, indexapi.MaxItems)
		planOK(t, err)
		if history.Next != nil || history.Balance == nil || history.Balance.Spendable.Cmp(big.NewInt(public)) != 0 {
			t.Fatal("C conversion missing from T history")
		}
	}
	send(payment(false, &self, 16, 20))
	if signed, err := r.c.SignBTCC(ctx, issuer(), p, payment(true, &offline, 17, 30)); signed != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("C overdraft: %v", err)
	}
	send(payment(true, &offline, 9, 30))
	check(7, 9, 9, 50)
	// One C payment, two receipts: 20 + 5 + 10. The second
	// proof must use the three-unit debit's actual residual point.
	split := payment(true, nil, 3, 35)
	split.More = []xap.BTCCPayment{{Ticker: ticker, Amount: big.NewInt(5), FromC: true, ToC: &offline}}
	if signed, e := r.c.SignBTCC(ctx, issuer(), p, split); signed != nil || !errors.Is(e, xap.ErrBTCAccountPreflight) {
		t.Fatalf("overspent the aggregate of two C receipts: %v", e)
	}
	split.More[0].Amount = big.NewInt(4)
	exit := send(split)
	check(0, 13, 12, 85)
	head := acctReady(t, f, r.c, height)
	f.node.call(t, ctx, "", "invalidateblock", []any{head.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	acctReady(t, f, r.c, height)
	check(7, 9, 9, 50)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(exit.Bytes())}}, nil)
	height++
	acctReady(t, f, r.c, height)
	r.dir = t.TempDir()
	r.reopenNative(t)
	check(0, 13, 12, 85)
}

// The same wallet holds the same deployment on both chains. The 425 GAS
// received on ETH paid 125+55 and 110+25, then 20+60. The last fee uses the
// remaining 25 before crediting the transparent leg.
func checkETHConversions(t *testing.T, r *planChainRun, p *txcore.CProver, issuer func() *xap.HostWallet, self xap.ETHMInvoice, ticker string) func() {
	t.Helper()
	ctx := t.Context()
	_, other := offlineBTCAccount(t)
	status, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	offline, err := other().ETHMInvoice(x, status.Instance, r.g.network.Genesis)
	planOK(t, err)
	_, additional := offlineBTCAccount(t)
	extra, err := additional().ETHMInvoice(x, status.Instance, r.g.network.Genesis)
	planOK(t, err)
	before := acctBalance(t, r.c, status, r.f.script, "gas").Spendable
	send := func(nonce uint64, fromC bool, to *xap.ETHMInvoice, n, fee int64, more ...xap.ETHCPayment) {
		t.Helper()
		w := issuer()
		q := xap.ETHCRequest{Ticker: "gas", Amount: acctGas(n), GasFee: acctGas(fee), FromC: fromC, ToC: to, More: more}
		if to == nil {
			q.ToT = self.Address
		}
		draft, err := r.c.PrepareETHC(ctx, w, p, q)
		planOK(t, err)
		signed, err := w.SignETHBasket(ctx, r.c, r.g.network, draft, ethMBudget(nonce))
		planOK(t, err)
		var original types.Transaction
		planOK(t, original.UnmarshalBinary(signed.Bytes()))
		body := planETHBytes(t, "ETH local C", &original)
		if len(body.Proofs) != 128*(1+len(more)) || len(more) > 0 && len(body.Authorization) != 2*65 {
			t.Fatal("wrong ETH C proof count or repeated invoice")
		}
		e := r.sendETHM(t, signed, 256+nonce, fee, true)
		if e.Result.Confidential == nil || (e.Result.Confidential.Transfer.Public == nil) != (fromC && to != nil) ||
			e.Result.Private != nil || len(e.Result.Departed) != 0 {
			t.Fatal("wrong ETH C effect")
		}
		if len(more) > 0 {
			if len(e.Result.CExtras) != 2 || len(e.Result.Changes) != 2 || len(e.Result.Outcomes) != 3 || len(e.Additional) != 1 ||
				e.Result.CExtras[0].Before != e.Result.Confidential.Debit || e.Result.CExtras[0].Transfer.Public != nil ||
				e.Result.CExtras[1].Transfer.To != hex.EncodeToString(extra.Address[:]) || e.Result.CExtras[1].Transfer.Public == nil ||
				e.Result.CExtras[1].Transfer.Public.Cmp(big.NewInt(4)) != 0 || e.Result.CExtras[1].DeployID == e.Result.Confidential.DeployID {
				t.Fatal("wrong ETH mixed C recipients or aggregate fee")
			}
		}
	}
	send(4, false, &self, 5, 20)
	// Two source modes, three C receipts. Adjacent payments reuse
	// the invoice. The additional EOA receives a different deployment.
	send(5, true, &offline, 1, 60,
		xap.ETHCPayment{Ticker: "gas", FromC: true, Amount: acctGas(2), ToC: &offline},
		xap.ETHCPayment{Ticker: ticker, Amount: big.NewInt(4), ToC: &extra})
	send(6, true, nil, 2, 25)
	current, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	if current.Head != status.Head || current.Fees.Cmp(status.Fees) != 0 || acctBalance(t, r.c, current, r.f.script, "gas").Spendable.Cmp(before) != 0 {
		t.Fatal("ETH payment changed BTC GAS")
	}
	verify := func() {
		t.Helper()
		got, err := r.c.RestoreETHC(ctx, other(), p.CVerifier, "gas", 1)
		planOK(t, err)
		empty, err := r.c.RestoreETHC(ctx, issuer(), p.CVerifier, "gas", 1)
		planOK(t, err)
		btc, err := r.c.RestoreBTCC(ctx, other(), p.CVerifier, "gas", 1)
		planOK(t, err)
		gas, err := r.c.ETHBalance(ctx, self.Address, "gas")
		planOK(t, err)
		if got.Spendable.Cmp(acctGas(3)) != 0 || got.Immature.Sign() != 0 || empty.Spendable.Sign() != 0 || btc.Spendable.Sign() != 0 || gas.Spendable.Cmp(acctGas(2)) != 0 {
			t.Fatal("ETH C reimport or fee")
		}
		supply, _, err := r.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if supply.Bitcoin.NetToC.Sign() != 0 || supply.Ethereum.NetToC.Cmp(acctGas(3)) != 0 || supply.Ethereum.InTransit.Sign() != 0 ||
			supply.Ethereum.CollectedFees().Cmp(acctGas(420)) != 0 {
			t.Fatal("ETH C supply or fee mismatch")
		}
		received, err := r.c.RestoreETHC(ctx, additional(), p.CVerifier, ticker, 1)
		planOK(t, err)
		stock, _, err := r.c.AccountSupply(ctx, ticker)
		planOK(t, err)
		if received.Spendable.Cmp(big.NewInt(4)) != 0 || received.Immature.Sign() != 0 ||
			stock.Ethereum.NetToC.Cmp(big.NewInt(4)) != 0 || stock.Ethereum.Spendable.Cmp(big.NewInt(21)) != 0 {
			t.Fatal("additional ETH C recipient or second asset missing after replay")
		}
	}
	verify()
	return verify
}
