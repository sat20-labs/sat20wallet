//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && (darwin || linux)

package xap_test

import (
	"encoding/hex"
	"math/big"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// One instance, two external hosts. The same prover set covers both.
// The ETH leg routes T principal only after the BTC baskets have closed.
func TestAccountBasketFull(t *testing.T) {
	ctx := t.Context()
	var verifiers []*txcore.SemiVerifier
	t1, t2 := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}, txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 2}
	f1, f2 := txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 1}, txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 2}
	m1 := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 1}
	m2 := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 2}
	c1 := txcore.BasketRow{Tier: txcore.TierAmountHidden, Entries: 1}
	m3 := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 3}
	f3 := txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 3}
	for _, l := range []txcore.BasketLayout{
		{CDebits: 2, Outputs: []txcore.BasketRow{m2}},
		{CDebits: 2, Outputs: []txcore.BasketRow{f2}},
		{CDebits: 1, Inputs: []txcore.BasketRow{t1}, Outputs: []txcore.BasketRow{m2}},
		{CDebits: 1, Inputs: []txcore.BasketRow{t1}, Outputs: []txcore.BasketRow{f2}},
		{CDebits: 1, Inputs: []txcore.BasketRow{m1}, Outputs: []txcore.BasketRow{c1, m1}},
		{CDebits: 1, Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{t1}},
		{CDebits: 1, Inputs: []txcore.BasketRow{m2}, Outputs: []txcore.BasketRow{m2}},
		{CDebits: 1, Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{t1, c1, m1, f1}},
		{CDebits: 2, Inputs: []txcore.BasketRow{t1, m1, f1}, Outputs: []txcore.BasketRow{t1, c1, m1, f1}},
		{Inputs: []txcore.BasketRow{m1}, Outputs: []txcore.BasketRow{c1, m1}},
		{Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{c1, f1}},
		{Inputs: []txcore.BasketRow{m1}, Outputs: []txcore.BasketRow{c1}},
		{Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{c1}},
		{Inputs: []txcore.BasketRow{m2}, Outputs: []txcore.BasketRow{c1, c1, m2}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{t1, c1, m1, f1}},
		{Inputs: []txcore.BasketRow{m3}, Outputs: []txcore.BasketRow{c1, m3}},
		{Inputs: []txcore.BasketRow{f3}, Outputs: []txcore.BasketRow{c1, f3}},
		{Inputs: []txcore.BasketRow{t1}, Outputs: []txcore.BasketRow{f1}},
		{Inputs: []txcore.BasketRow{t1, f1}, Outputs: []txcore.BasketRow{m1, f1}},
		{Inputs: []txcore.BasketRow{t1, m1, f1}, Outputs: []txcore.BasketRow{f1}},
		{Inputs: []txcore.BasketRow{t2}, Outputs: []txcore.BasketRow{f2}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{f1, f2}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{f2, f1, m1, t1}},
		{Inputs: []txcore.BasketRow{m1, f1}, Outputs: []txcore.BasketRow{t1}},
		{Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{f1, f1, f1}},
		{Inputs: []txcore.BasketRow{f1, f1, f1}, Outputs: []txcore.BasketRow{t1}},
		{Inputs: []txcore.BasketRow{f1, f2}, Outputs: []txcore.BasketRow{t2}},
		{Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{t1}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{t2}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{m2}},
		{Inputs: []txcore.BasketRow{m2}, Outputs: []txcore.BasketRow{f2}},
		{Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{m1, f1}},
		{Inputs: []txcore.BasketRow{m1}, Outputs: []txcore.BasketRow{f1}},
		// A private burn uses the same one- or two-asset layouts as
		// a split, reserving the first F row for the destruction.
		{Inputs: []txcore.BasketRow{m1}, Outputs: []txcore.BasketRow{f1, m1}},
		{Inputs: []txcore.BasketRow{m2}, Outputs: []txcore.BasketRow{f1, m1}},
		{Inputs: []txcore.BasketRow{m2}, Outputs: []txcore.BasketRow{f1, m2}},
		{Inputs: []txcore.BasketRow{m2}, Outputs: []txcore.BasketRow{f2, m1}},
		{Inputs: []txcore.BasketRow{m2}, Outputs: []txcore.BasketRow{f2, m2}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{f2}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{f1, f1}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{f2, f1}},
		{Inputs: []txcore.BasketRow{f2}, Outputs: []txcore.BasketRow{f2, f2}},
		{Inputs: []txcore.BasketRow{f1, f1}, Outputs: []txcore.BasketRow{t1}},
		{Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{f1, f1}},
		{Inputs: []txcore.BasketRow{f1}, Outputs: []txcore.BasketRow{f1}},
	} {
		v, err := txcore.NewAccountFDevelopment(l, liveBudget)
		planOK(t, err)
		verifiers = append(verifiers, v)
	}
	set, err := txcore.NewSemiVerifiers(verifiers...)
	planOK(t, err)
	params, pin, err := txcore.PrepareCDevelopment(liveBudget)
	planOK(t, err)
	prover, err := txcore.LoadCDevelopment(liveBudget, params, pin)
	planOK(t, err)
	r := planBasketsWithin(t, 3*time.Minute, nil, 1, newPlanPOS(t), "", nil, set, &prover.CVerifier)
	f, g := r.f, r.g
	const birch = "xapbirch"
	const deposit = 60
	const split = 200
	const merge = 205
	const release = 105
	const partialF = 100 + 10 + 50
	const ethCrossC = deposit + partialF + wantCrossFee + 110 + 25
	const cfFee = 70 + wantCrossFee
	const ethCFFee = cfFee + 10 // one additional local C receipt
	const mixedSplit, mixedJoin = 10 + 100 + 25 + 50, 10 + 50 + 100 + 50
	const mixedFees = deposit + mixedSplit + mixedJoin + release
	const pairFees = deposit + 2*partialF + 110
	const mintFee = 150
	const ethSplit = 100 + 2*50 + 25 + 5
	const bobRelease = 50 + 100 + 5
	const exportSplit = 100 + 3*50 + wantCrossFee
	const ethMerge = 3*100 + 5
	const fees = 2*deposit + ethSplit + 15 + bobRelease + 2*release + mintFee + 125 + 100 + exportSplit + ethMerge
	const conversions = deposit + 175 + 60 + 110 + 45 + 85 + 60 + 2*70 + partialF + 110 + 25
	const ethBurnBudget = 2*20 + 5 + deposit + 150 + 100 // two C burns and 5 GAS deposited to F, then burned in two steps
	const ethFunding = 3530 + partialF + ethCrossC + ethCFFee + release + mixedFees + pairFees + ethBurnBudget
	planLocalMint(t, r, acctTerms(birch, 5))
	units := func(gas, other int64) []txcore.TieredPublicAsset {
		a := []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(gas)}}
		if other > 0 {
			a = append(a, txcore.TieredPublicAsset{Ticker: birch, Amount: big.NewInt(other)})
		}
		return a
	}
	alice := func() *xap.HostWallet { w, err := xap.NewHostWallet(f.root, 0); planOK(t, err); return w }
	_, bob, readBob := offlineAccountReader(t)
	a, err := alice().AccountFRecipient(r.x)
	planOK(t, err)
	b, err := bob().AccountFRecipient(r.x)
	planOK(t, err)
	restore := func(w *xap.HostWallet, chain uint32, n int, gas, other int64) xap.BasketWallet {
		t.Helper()
		holdings, err := r.c.RestoreAccountF(ctx, w, chain, 1)
		planOK(t, err)
		if len(holdings.Outputs) != n || len(holdings.Immature) != 0 {
			t.Fatal("unexpected F references")
		}
		for name, want := range map[string]*big.Int{"gas": acctGas(gas), birch: big.NewInt(other)} {
			got := holdings.Spendable[name]
			if want.Sign() == 0 && got != nil || want.Sign() > 0 && (got == nil || got.Cmp(want) != 0) {
				t.Fatalf("wrong F balance on %d for %s", chain, name)
			}
		}
		for _, row := range holdings.Outputs {
			if row.Frozen && (chain != r.x.Chain || holdings.Heads.Bitcoin.Height != 130 || row.PendingTxID == "") {
				t.Fatal("unexpected private hold")
			}
		}
		if len(holdings.Frozen) == 0 && !reflect.DeepEqual(holdings.Available, holdings.Spendable) {
			t.Fatal("wrong available F principal")
		}
		return holdings
	}
	btc := func(h int, fee int64, points []envelope.OutPoint, receiver *xap.PersonalRecipient, assets []txcore.TieredPublicAsset) *xap.SignedBTCAccount {
		t.Helper()
		dst := xap.BTCBasketRecipient{ToF: receiver, Assets: assets}
		if receiver == nil {
			dst.ToT = f.addr
		}
		q := xap.BTCBasketRequest{FPoints: points, GasFee: acctGas(fee), Outputs: []xap.BTCBasketRecipient{dst},
			Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}}, Budget: xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}}
		if len(points) == 0 {
			q.Debit = assets
		}
		signed, err := r.c.SignBTCBasket(ctx, alice(), set, q)
		planOK(t, err)
		host, err := indexapi.ReadBTCOriginal(signed.HostTxID(), signed.Bytes())
		planOK(t, err)
		raw, ok, err := accountbtc.Recognize(host, acctMaxData)
		planOK(t, err)
		e, err := envelope.Decode(raw, acctMaxData)
		planOK(t, err)
		if !ok || len(host.TxIn) != 1 || len(e.Proofs) != 128 || len(points) > 0 && len(e.Authorization) != 1+32 {
			t.Fatal("F references became BTC funding or lost authorization")
		}
		event := sendAcct(t, f, r.c, signed, h)
		checkAcctFee(t, event, acctGas(fee), true)
		if !slices.Equal(event.Result.Consumed, points) {
			t.Fatal("wrong BTC F inputs")
		}
		for _, coin := range event.Result.Created {
			if !coin.ValidTier(true) || coin.Origin != event.TxID || coin.Previous.ID.Hash.String() == event.TxID {
				t.Fatal("F bound to physical vout or owner")
			}
		}
		extra := host.TxOut[len(host.TxOut)-1].SerializeSize()
		t.Logf("BTC F h=%d base host=%d B XAP added=%d B payload=%d B proof=%d B signed=%d B", h, len(signed.Bytes())-extra, extra, len(raw), len(e.Proofs), len(signed.Bytes()))
		r.spend = acctChange(t, f, signed)
		return signed
	}
	btc(129, deposit, nil, &a, units(100, 5))
	first := restore(alice(), r.x.Chain, 1, 100, 5).Outputs[0].Point
	restore(bob(), r.x.Chain, 0, 0, 0)
	// Independently fund a payment of 2 birch out of the same F basket
	// that supplies the 30 GAS payment. Use a mature coinbase, never
	// the change output reserved for the first transaction.
	var separate xap.BitcoinFeeInput
	var fundCursor *indexapi.BTCFundCursor
	for {
		p, err := r.c.BTCFunding(ctx, f.addr, fundCursor, indexapi.MaxItems)
		planOK(t, err)
		for _, coin := range p.Coins {
			if coin.Coinbase && coin.HostReady {
				separate = coin.Input
				break
			}
		}
		if len(separate.PreviousTransaction) != 0 {
			break
		}
		if p.Next == nil {
			t.Fatal("no mature independent BTC input")
		}
		fundCursor = p.Next
	}
	otherUnits := []txcore.TieredPublicAsset{{Ticker: birch, Amount: big.NewInt(2)}}
	// Two wallets can each have a signed candidate at the same tip.
	// One SDK session must keep its local reservation until reconciliation.
	competing, err := xap.NewIndexClient(r.endpoint, acctReady(t, f, r.c, 129).Instance, nil)
	planOK(t, err)
	otherMove, err := competing.SignBTCBasket(ctx, alice(), set, xap.BTCBasketRequest{
		FPoints: []envelope.OutPoint{first}, GasFee: acctGas(split), Outputs: []xap.BTCBasketRecipient{{ToF: &a, Assets: otherUnits}},
		Funding: []xap.BitcoinFeeInput{separate}, Budget: xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}})
	planOK(t, err)
	move := btc(130, split, []envelope.OutPoint{first}, &a, units(30, 0))
	live := restore(alice(), r.x.Chain, 2, 100, 5)
	if live.Pages != 2 || live.Outputs[0].Point.Hash != live.Outputs[1].Point.Hash || live.Outputs[0].Point.Index != 0 || live.Outputs[1].Point.Index != 1 {
		t.Fatal("lost F change or page")
	}
	checkSplit := func(got xap.BasketWallet, paid, change []txcore.TieredPublicAsset) {
		t.Helper()
		for i, want := range [][]txcore.TieredPublicAsset{paid, change} {
			row := got.Outputs[i]
			if row.Point.Index != uint32(i) || len(row.Assets) != len(want) {
				t.Fatalf("F output %d lost its reference or changed asset count", i)
			}
			for j, u := range want {
				entry := row.Assets[j]
				if entry.Name.Ticker != u.Ticker || entry.Amount == nil || entry.Amount.Cmp(u.Amount) != 0 {
					t.Fatalf("F output %d asset %d: want %s %s, got %s %v", i, j, u.Ticker, u.Amount, entry.Name.Ticker, entry.Amount)
				}
			}
		}
	}
	checkSplit(live, units(30, 0), units(70, 5))
	f.node.call(t, ctx, "", "invalidateblock", []any{indexapi.Hex(live.Heads.Bitcoin.Hash)}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	acctReady(t, f, r.c, 130)
	rolled := restore(alice(), r.x.Chain, 1, 100, 5).Outputs[0]
	if rolled.Point != first || !rolled.Frozen || rolled.PendingTxID != move.HostTxID() {
		t.Fatal("F spend survived rollback")
	}
	// The two host inputs are disjoint. Reversing storage order can
	// change which asset is paid, but never spend the same basket twice.
	compete := func(win, lose *xap.SignedBTCAccount) (indexapi.AccountStatus, xap.BasketWallet) {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(win.Bytes()), hex.EncodeToString(lose.Bytes())}}, nil)
		tip := acctReady(t, f, r.c, 131)
		paid := acctTx(t, r.c, tip, win.HostTxID())
		failed := acctTx(t, r.c, tip, lose.HostTxID())
		checkAcctFee(t, paid, acctGas(split), true)
		checkAcctFee(t, failed, acctGas(split), false)
		if paid.Block != tip.Head || failed.Block != tip.Head || paid.Position >= failed.Position ||
			!slices.Equal(paid.Result.Consumed, []envelope.OutPoint{first}) || len(paid.Result.Created) != 2 ||
			failed.Result.HasBaskets() || len(failed.Result.Changes) != 1 ||
			failed.Result.Changes[0].Delta.Cmp(new(big.Int).Neg(acctGas(split))) != 0 ||
			tip.Fees.Cmp(acctGas(10000+105+deposit+2*split)) != 0 {
			t.Fatal("competing asset payments partially spent one F basket")
		}
		got := restore(alice(), r.x.Chain, 2, 100, 5)
		for i, row := range got.Outputs {
			if row.Point != paid.Result.Created[i].Previous.ID {
				t.Fatalf("F output %d does not belong to the winning payment", i)
			}
		}
		return tip, got
	}
	branch, otherSplit := compete(otherMove, move)
	checkSplit(otherSplit, otherUnits, units(100, 3))
	f.node.call(t, ctx, "", "invalidateblock", []any{branch.Head.Hash}, nil)
	_, backSplit := compete(move, otherMove)
	checkSplit(backSplit, units(30, 0), units(70, 5))
	for i := range backSplit.Outputs {
		if backSplit.Outputs[i].Point != live.Outputs[i].Point {
			t.Fatal("re-inclusion changed the original F references")
		}
	}
	btc(132, merge, []envelope.OutPoint{live.Outputs[0].Point, live.Outputs[1].Point}, nil, units(100, 5))
	restore(alice(), r.x.Chain, 0, 0, 0)
	status := acctReady(t, f, r.c, 132)
	if status.Fees.Cmp(acctGas(10000+105+deposit+2*split+merge)) != 0 || acctBalance(t, r.c, status, f.script, birch).Spendable.Cmp(big.NewInt(5)) != 0 {
		t.Fatal("BTC F fee or principal mismatch")
	}

	const cedar, elm = "xapcedar", "xapelm"
	for i, ticker := range []string{cedar, elm} {
		terms := acctTerms(ticker, 25)
		terms.MintMode = txcore.TierFullyHidden
		if ticker == elm {
			terms.SelfMint, terms.MintChain = false, accounteth.Chain
		}
		req := acctReq(r.spend, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)})
		signed, err := r.c.SignBTCAccount(ctx, alice(), &chaincfg.RegressionNetParams, r.x, req)
		planOK(t, err)
		checkAcctFee(t, sendAcct(t, f, r.c, signed, 133+i), acctGas(10000), true)
		r.spend = acctChange(t, f, signed)
	}
	batch := func(name string) []txcore.TieredPublicAsset {
		return []txcore.TieredPublicAsset{{Ticker: name, Amount: big.NewInt(25)}}
	}
	issued := func(chain uint32, ticker string, due uint64) envelope.OutPoint {
		t.Helper()
		v, err := r.c.RestoreAccountF(ctx, alice(), chain, 1)
		planOK(t, err)
		if len(v.Outputs) != 1 || v.Outputs[0].MatureAt != due || v.Immature[ticker] == nil || v.Immature[ticker].Cmp(big.NewInt(25)) != 0 || len(v.Spendable) != 0 {
			t.Fatal("wrong immature F batch")
		}
		page, err := r.c.AccountMints(ctx, ticker, nil, 1)
		planOK(t, err)
		if len(page.Rows) != 1 || page.Next != nil || page.Supply.Asset.Issued.Cmp(big.NewInt(25)) != 0 ||
			page.Rows[0].Recipient != "" || page.Rows[0].MatureAt != due || page.Rows[0].Fee.Cmp(acctGas(mintFee)) != 0 || page.Rows[0].Issued.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("F mint identity, fee or issuance mismatch")
		}
		return v.Outputs[0].Point
	}
	acctBlocks(t, f, 4)
	preMint := acctReady(t, f, r.c, 138)
	mint := xap.BTCBasketRequest{Mint: true, GasFee: acctGas(mintFee), Outputs: []xap.BTCBasketRecipient{{ToF: &a, Assets: batch(cedar)}},
		Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}}, Budget: xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}}
	minted, err := r.c.SignBTCBasket(ctx, alice(), set, mint)
	planOK(t, err)
	mintedEvent := sendAcct(t, f, r.c, minted, 139)
	checkAcctFee(t, mintedEvent, acctGas(mintFee), true)
	if len(mintedEvent.Result.Changes) != 1 || len(mintedEvent.Result.Created) != 1 {
		t.Fatal("F issuance debited T principal")
	}
	r.spend = acctChange(t, f, minted)
	point := issued(r.x.Chain, cedar, 145)
	// A06. Replace the issuance with an empty block, then include the
	// identical signed original on a distinct branch at the same height.
	f.node.call(t, ctx, "", "invalidateblock", []any{mintedEvent.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	emptyMint := acctReady(t, f, r.c, 139)
	revoked, err := r.c.AccountMints(ctx, cedar, nil, 1)
	planOK(t, err)
	if emptyMint.Head == mintedEvent.Block || emptyMint.Fees.Cmp(preMint.Fees) != 0 ||
		revoked.Supply.Asset.Issued.Sign() != 0 || len(revoked.Rows) != 0 || revoked.Next != nil {
		t.Fatal("orphaned F issuance, history or fee survived")
	}
	restore(alice(), r.x.Chain, 0, 0, 0)
	f.node.call(t, ctx, "", "invalidateblock", []any{emptyMint.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{bob().Address(), []string{hex.EncodeToString(minted.Bytes())}}, nil)
	reissued := acctReady(t, f, r.c, 139)
	repeatMint := acctTx(t, r.c, reissued, minted.HostTxID())
	checkAcctFee(t, repeatMint, acctGas(mintFee), true)
	if repeatMint.Block == mintedEvent.Block || repeatMint.Block != reissued.Head || !reflect.DeepEqual(repeatMint.Result, mintedEvent.Result) ||
		new(big.Int).Sub(reissued.Fees, preMint.Fees).Cmp(acctGas(mintFee)) != 0 || issued(r.x.Chain, cedar, 145) != point {
		t.Fatal("re-included F mint changed the output, maturity, issuance or fee")
	}
	acctBlocks(t, f, 5)
	acctReady(t, f, r.c, 144)
	// Mixed receipts use H:vout for the physical M and P:n for F
	// change, even though both originate in the same transaction.
	invoice, err := alice().BTCMInvoice(r.x)
	planOK(t, err)
	part := batch(cedar)
	part[0].Amount = big.NewInt(20)
	convert := func(h int, fee int64, id envelope.OutPoint, fromF bool, out xap.BTCBasketRecipient) indexapi.AccountEvent {
		t.Helper()
		q := xap.BTCBasketRequest{Points: []envelope.OutPoint{id}, GasFee: acctGas(fee), Outputs: []xap.BTCBasketRecipient{out},
			Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}}, Budget: xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}}
		if fromF {
			q.FPoints, q.Points = q.Points, nil
		}
		signed, err := r.c.SignBTCBasket(ctx, alice(), set, q)
		planOK(t, err)
		ev := sendAcct(t, f, r.c, signed, h)
		checkAcctFee(t, ev, acctGas(fee), true)
		if !slices.Equal(ev.Result.Consumed, []envelope.OutPoint{id}) || len(ev.Result.Changes) != 1 {
			t.Fatal("F and M converted through T")
		}
		r.spend = acctChange(t, f, signed)
		return ev
	}
	partial := convert(145, 175, point, true, xap.BTCBasketRecipient{ToM: &invoice, Assets: part})
	m, err := r.c.RestoreBTCBaskets(ctx, alice(), 1)
	planOK(t, err)
	remainder, err := r.c.RestoreAccountF(ctx, alice(), r.x.Chain, 1)
	planOK(t, err)
	if len(m.Outputs) != 1 || len(remainder.Outputs) != 1 || m.Outputs[0].Point.Hash.String() != partial.TxID || remainder.Outputs[0].Point.Hash.String() == partial.TxID || remainder.Outputs[0].Point.Index != 1 || m.Spendable[cedar].Cmp(big.NewInt(20)) != 0 || remainder.Spendable[cedar].Cmp(big.NewInt(5)) != 0 {
		t.Fatal("wrong physical M or virtual F change")
	}
	folded := convert(146, 100, m.Outputs[0].Point, false, xap.BTCBasketRecipient{ToF: &a, Assets: part})
	if len(folded.Result.Created) != 1 || !folded.Result.Created[0].ValidTier(true) {
		t.Fatal("missing F receipt")
	}
	btc(147, merge, []envelope.OutPoint{folded.Result.Created[0].Previous.ID, remainder.Outputs[0].Point}, nil, batch(cedar))
	r.native.confirm(t, r.replay(t))
	source := payPlanItem(t, r, 147, true, "", units(ethFunding, 5))
	claimPlanItem(t, r, source, "")
	addr, err := bob().EthereumAddress()
	planOK(t, err)
	toBob := common.HexToAddress(addr)
	g.fundETHM(t, toBob)
	r.ethThrough(t, 148)
	r.replay(t)
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	pay := func(w *xap.HostWallet, h uint64, fee int64, q xap.ETHBasketRequest) indexapi.ETHEvent {
		t.Helper()
		q.GasFee = acctGas(fee)
		d, err := r.c.PrepareETHBasket(ctx, w, set, q)
		planOK(t, err)
		nonce, err := indexapi.DecimalUint(d.Quote().Nonce)
		planOK(t, err)
		tx, err := w.SignETHBasket(ctx, r.c, g.network, d, ethMBudget(nonce))
		planOK(t, err)
		var host types.Transaction
		planOK(t, host.UnmarshalBinary(tx.Bytes()))
		msg := signedETHBasket(t, "ETH F", &host, x, q)
		if len(msg.TxIn) != len(q.Points)+len(q.FPoints) {
			t.Fatal("unexpected ETH inputs")
		}
		ev := r.sendETHM(t, tx, h, fee, true)
		if !slices.Equal(ev.Result.Consumed, slices.Concat(q.Points, q.FPoints)) {
			t.Fatal("wrong ETH F consumption")
		}
		return ev
	}
	pay(alice(), 149, deposit, xap.ETHBasketRequest{ToF: &a, Debit: units(100, 5), Assets: units(100, 5)})
	origin := restore(alice(), accounteth.Chain, 1, 100, 5).Outputs[0].Point
	ethOther, err := bob().ETHMInvoice(x, status.Instance, g.network.Genesis)
	planOK(t, err)
	// A single F input pays two F recipients and Bob's M and T. The
	// self-addressed host alone does not identify either public payee.
	second := xap.ETHBasketRequest{FPoints: []envelope.OutPoint{origin}, ToF: &a, Assets: units(70, 5), GasFee: acctGas(ethSplit),
		Additional: []xap.ETHBasketRecipient{
			{ToF: &b, Assets: units(10, 0)},
			{ToM: &ethOther, Assets: units(10, 0)},
			{ToT: toBob, Assets: units(10, 0)},
		}}
	tooMuch := second
	tooMuch.Additional = slices.Clone(second.Additional)
	tooMuch.Additional[2].Assets = units(11, 0)
	if d, err := r.c.PrepareETHBasket(ctx, alice(), set, tooMuch); d != nil || err != indexapi.ErrRequest {
		t.Fatalf("excess allocation in last receipt: %v", err)
	}
	if d, err := r.c.PrepareETHBasket(ctx, bob(), set, second); err == nil || d != nil {
		t.Fatal("foreign F opening accepted")
	}
	all := pay(alice(), 150, ethSplit, second)
	bobAddress := hex.EncodeToString(toBob[:])
	if all.From != all.To || !slices.Equal(all.Additional, []string{bobAddress, bobAddress}) ||
		len(all.Result.Created) != 3 || !all.Result.Created[0].ValidTier(true) || !all.Result.Created[1].ValidTier(true) ||
		all.Result.Created[2].Owner != bobAddress || len(all.Result.Changes) != 2 ||
		all.Result.Changes[1].Owner != bobAddress || all.Result.Changes[1].Delta.Cmp(acctGas(10)) != 0 {
		t.Fatal("ETH F split lost a payee or identified an F recipient")
	}
	if d, err := r.c.PrepareETHBasket(ctx, alice(), set, second); err == nil || d != nil {
		t.Fatal("spent F output accepted")
	}
	left := restore(alice(), accounteth.Chain, 1, 70, 5).Outputs[0].Point
	paid := restore(bob(), accounteth.Chain, 1, 10, 0).Outputs[0].Point
	bobM := all.Result.Created[2].Previous.ID
	if left.Index != 0 || paid.Index != 1 || bobM.Index != 2 || left.Hash != paid.Hash || paid.Hash != bobM.Hash {
		t.Fatal("wrong ETH F ordinals")
	}
	r.dir = t.TempDir()
	r.reopenNative(t)
	restore(alice(), r.x.Chain, 0, 0, 0)
	if restore(alice(), accounteth.Chain, 1, 70, 5).Outputs[0].Point != left || restore(bob(), accounteth.Chain, 1, 10, 0).Outputs[0].Point != paid {
		t.Fatal("cold replay changed F references")
	}
	statement, err := r.c.ETHTHistory(ctx, toBob, "gas", nil, indexapi.MaxItems)
	planOK(t, err)
	if statement.Next != nil || statement.Balance == nil || statement.Balance.Spendable.Cmp(acctGas(10)) != 0 ||
		len(statement.Rows) != 1 || statement.Rows[0].TxID != all.TxID || statement.Rows[0].Requested == nil ||
		statement.Rows[0].Requested.Cmp(acctGas(10)) != 0 || statement.Rows[0].Received.Cmp(acctGas(10)) != 0 ||
		statement.Rows[0].Sent.Sign() != 0 || statement.Rows[0].Fee.Sign() != 0 {
		t.Fatal("additional T payee lost the payment or inherited private principal")
	}
	bobView, err := r.c.RestoreETHBaskets(ctx, bob(), 1)
	planOK(t, err)
	checkView := func(want xap.BasketWallet) {
		t.Helper()
		view := readBob(true)
		defer view.Clear()
		got, err := r.c.ViewETHBaskets(ctx, toBob, view, 1)
		planOK(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Fatal("ETH incoming capability disagrees with full recovery")
		}
		private, err := r.c.ViewAccountF(ctx, accounteth.Chain, 1, view.ViewSecret, b.Owner)
		planOK(t, err)
		live, err := r.c.RestoreAccountF(ctx, bob(), accounteth.Chain, 1)
		planOK(t, err)
		if !reflect.DeepEqual(private, live) {
			t.Fatal("ETH F scan disagrees with full recovery")
		}
	}
	checkView(bobView)
	if len(bobView.Outputs) != 1 || bobView.Outputs[0].Point != bobM || bobView.Spendable["gas"] == nil || bobView.Spendable["gas"].Cmp(acctGas(10)) != 0 {
		t.Fatal("cold replay changed the additional M receipt")
	}
	back := xap.ETHBasketRequest{Points: []envelope.OutPoint{bobM}, FPoints: []envelope.OutPoint{paid}, ToT: g.payer, Assets: units(20, 0), GasFee: acctGas(bobRelease)}
	if d, err := r.c.PrepareETHBasket(ctx, bob(), set, back); err == nil || d != nil {
		t.Fatal("private principal paid the T fee")
	}
	gas, err := alice().SignETHAccount(ctx, r.c, g.network, x, toBob, accounteth.Instruction{Operation: envelope.Transfer, Assets: units(bobRelease-10, 0), GasFee: acctGas(15)}, ethMBudget(2))
	planOK(t, err)
	r.sendETHM(t, gas, 151, 15, true)
	pay(bob(), 152, bobRelease, back)
	bobView, err = r.c.RestoreETHBaskets(ctx, bob(), 1)
	planOK(t, err)
	checkView(bobView)
	if len(bobView.Outputs) != 0 || len(bobView.Spendable) != 0 {
		t.Fatal("spent additional M receipt reappeared")
	}
	inv, err := alice().ETHMInvoice(x, status.Instance, g.network.Genesis)
	planOK(t, err)
	pay(alice(), 153, 125, xap.ETHBasketRequest{FPoints: []envelope.OutPoint{left}, ToM: &inv, Assets: units(70, 5)})
	ethM, err := r.c.RestoreETHBaskets(ctx, alice(), 1)
	planOK(t, err)
	if len(ethM.Outputs) != 1 || ethM.Spendable[birch].Cmp(big.NewInt(5)) != 0 || ethM.Spendable["gas"].Cmp(acctGas(70)) != 0 {
		t.Fatal("ETH F to M changed principal")
	}
	pay(alice(), 154, 100, xap.ETHBasketRequest{Points: []envelope.OutPoint{ethM.Outputs[0].Point}, ToF: &a, Assets: units(70, 5)})
	again := restore(alice(), accounteth.Chain, 1, 70, 5).Outputs[0].Point
	pay(alice(), 155, release, xap.ETHBasketRequest{FPoints: []envelope.OutPoint{again}, ToT: g.payer, Assets: units(70, 5)})
	restore(alice(), accounteth.Chain, 0, 0, 0)
	restore(bob(), accounteth.Chain, 0, 0, 0)
	pay(alice(), 156, mintFee, xap.ETHBasketRequest{Mint: true, Assets: batch(elm), ToF: &a})
	evm := issued(accounteth.Chain, elm, 284)
	withdraw := xap.ETHBasketRequest{FPoints: []envelope.OutPoint{evm}, ToT: g.payer, Assets: batch(elm), GasFee: acctGas(release)}
	if d, err := r.c.PrepareETHBasket(ctx, alice(), set, withdraw); d != nil || err == nil {
		t.Fatal("spent immature ETH F batch")
	}
	r.ethThrough(t, 283)
	r.replay(t)
	pay(alice(), 284, release, withdraw)
	// Keep two local F outputs and export the third. Only P:2
	// registers on BTC and it can be sent straight back to ETH.
	const exportAll = 100 + 50 + wantCrossFee
	toPrivate := pay(alice(), 285, deposit, xap.ETHBasketRequest{Debit: batch(elm), Assets: batch(elm), ToF: &a})
	start := toPrivate.Result.Created[0].Previous.ID
	unit := batch(elm)[0]
	unit.Amount = big.NewInt(20)
	qty := func(name string, n int64) []txcore.TieredPublicAsset {
		return []txcore.TieredPublicAsset{{Ticker: name, Amount: big.NewInt(n)}}
	}
	depart := pay(alice(), 286, exportSplit, xap.ETHBasketRequest{FPoints: []envelope.OutPoint{start},
		ToF: &a, Assets: qty(elm, 2), Additional: []xap.ETHBasketRecipient{{ToF: &a, Assets: qty(elm, 3)}},
		Exports: []xap.ETHBasketExport{{Target: r.x.Chain, ToBTCF: &a, Asset: unit}}})
	if !slices.Equal(depart.Result.ExportedM, []uint32{2}) || len(depart.Result.Created) != 2 || len(depart.Result.Changes) != 1 || len(depart.Result.Departed) != 0 {
		t.Fatal("ETH private export changed public balances or local receipt count")
	}
	rest, extraElm := depart.Result.Created[0].Previous.ID, depart.Result.Created[1].Previous.ID
	ethRemainder, err := r.c.RestoreAccountF(ctx, alice(), accounteth.Chain, 1)
	planOK(t, err)
	if rest.Index != 0 || extraElm.Index != 1 || rest.Hash != extraElm.Hash || len(ethRemainder.Outputs) != 2 ||
		ethRemainder.Outputs[0].Point != rest || ethRemainder.Outputs[1].Point != extraElm || ethRemainder.Spendable[elm].Cmp(big.NewInt(5)) != 0 {
		t.Fatal("ETH local F receipts did not keep their original ordinals")
	}
	r.ethThrough(t, 414)
	n := r.native
	n.confirm(t, r.replay(t))
	r.replay(t)
	fromETH, err := r.c.TrackETHExport(ctx, depart.TxID, 2)
	planOK(t, err)
	if !fromETH.Mature || fromETH.Delivered() || fromETH.XAPTxID != rest.Hash || !slices.Equal(fromETH.Unregistered(), []uint32{2}) {
		t.Fatal("wrong ETH private source")
	}
	claim, err := fromETH.Anchor(2)
	planOK(t, err)
	checkMarker := func(script []byte, target uint32) {
		t.Helper()
		chain, extra, err := xwire.ParseXAPDescendD3Script(script)
		planOK(t, err)
		if chain != target || len(extra) != 0 {
			t.Fatal("F registration repeated recipient data")
		}
	}
	checkMarker(claim.TxOut[0].PkScript, r.x.Chain)
	ack, err := r.c.BroadcastETHAnchor(ctx, claim)
	planOK(t, err)
	if ack.HostTxID != claim.TxHash().String() || ack.Result != "submitted" {
		t.Fatal("wrong ETH F registration")
	}
	n.accept(t, r.replay(t), n.templates(t, n.pool)(claim))
	n.pool.RemoveTransaction(btcutil.NewTx(claim), false)
	r.replay(t)
	wait, err := r.c.TrackETHExport(ctx, depart.TxID, 2)
	planOK(t, err)
	if wait.Registration == nil || wait.FirstSpend != wait.Heads.Bitcoin.Height+7 || wait.Delivered() {
		t.Fatal("early BTC F arrival")
	}
	btcDue := wait.FirstSpend
	acctBlocks(t, f, 5)
	acctReady(t, f, r.c, int64(btcDue-2))
	r.replay(t)
	restore(alice(), r.x.Chain, 0, 0, 0)
	acctBlocks(t, f, 1)
	acctReady(t, f, r.c, int64(btcDue-1))
	r.replay(t)
	r.dir = t.TempDir()
	r.reopenNative(t)
	received, err := r.c.RestoreAccountF(ctx, alice(), r.x.Chain, 1)
	planOK(t, err)
	wantPoint := envelope.OutPoint{Hash: fromETH.XAPTxID, Index: 2}
	if len(received.Outputs) != 1 || received.Outputs[0].Point != wantPoint || received.Outputs[0].MatureAt != btcDue ||
		received.Immature[elm].Cmp(big.NewInt(20)) != 0 || len(received.Spendable) != 0 {
		t.Fatal("wrong BTC F arrival at E")
	}
	fund, err := r.c.BTCTransaction(ctx, source.HostTxID)
	planOK(t, err)
	q := xap.BTCBasketRequest{FPoints: []envelope.OutPoint{wantPoint}, GasFee: acctGas(exportAll),
		Funding: []xap.BitcoinFeeInput{{PreviousTransaction: fund.Host.Original, OutputIndex: 0}},
		Budget:  xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee},
		Outputs: []xap.BTCBasketRecipient{{ToETHF: &a, Assets: []txcore.TieredPublicAsset{unit}}}}
	returned, err := r.c.SignBTCBasket(ctx, alice(), set, q)
	planOK(t, err)
	event := sendAcct(t, f, r.c, returned, int(btcDue))
	checkAcctFee(t, event, acctGas(exportAll), true)
	if !slices.Equal(event.Result.Consumed, q.FPoints) || !slices.Equal(event.Result.ExportedM, []uint32{0}) ||
		len(event.Result.Created)+len(event.Result.Departed) != 0 || len(event.Result.Changes) != 1 {
		t.Fatal("BTC F return did not consume the exact receipt")
	}
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, int64(btcDue+6))
	n.confirm(t, r.replay(t))
	r.replay(t)
	fromBTC, err := r.c.TrackBTCExport(ctx, returned.HostTxID(), 0)
	planOK(t, err)
	if !fromBTC.Mature || fromBTC.Delivered() {
		t.Fatal("wrong BTC F maturity")
	}
	backClaim, err := fromBTC.Anchor(0)
	planOK(t, err)
	checkMarker(backClaim.TxOut[0].PkScript, accounteth.Chain)
	member := sendPlanAnchor(t, r, backClaim, false)
	n.accept(t, r.replay(t), n.templates(t, n.pool)(backClaim))
	n.pool.RemoveTransaction(member, false)
	r.replay(t)
	waitETH, err := r.c.TrackBTCExport(ctx, returned.HostTxID(), 0)
	planOK(t, err)
	if waitETH.Registration == nil || waitETH.FirstSpend != waitETH.Heads.Ethereum.Height+129 || waitETH.Delivered() {
		t.Fatal("early ETH F arrival")
	}
	r.ethThrough(t, waitETH.FirstSpend-1)
	r.replay(t)
	joined, err := r.c.RestoreAccountF(ctx, alice(), accounteth.Chain, 1)
	planOK(t, err)
	if len(joined.Outputs) != 3 || joined.Pages != 3 || joined.Immature[elm].Cmp(big.NewInt(20)) != 0 || joined.Spendable[elm].Cmp(big.NewInt(5)) != 0 {
		t.Fatal("wrong ETH F return or local change")
	}
	final := pay(alice(), waitETH.FirstSpend, ethMerge, xap.ETHBasketRequest{FPoints: []envelope.OutPoint{{Hash: fromBTC.XAPTxID}, extraElm, rest}, ToT: g.payer, Assets: batch(elm)})
	checkBTC, err := r.c.TrackETHExport(ctx, depart.TxID, 2)
	planOK(t, err)
	checkETH, err := r.c.TrackBTCExport(ctx, returned.HostTxID(), 0)
	planOK(t, err)
	if checkBTC.Basket == nil || checkETH.Basket == nil || checkBTC.Basket.SpentBy != event.TxID || checkETH.Basket.SpentBy != final.TxID {
		t.Fatal("lost spent status across hosts")
	}
	restore(alice(), accounteth.Chain, 0, 0, 0)
	restore(alice(), r.x.Chain, 0, 0, 0)
	for _, ticker := range []string{cedar, elm} {
		s, _, err := r.c.AccountSupply(ctx, ticker)
		planOK(t, err)
		amounts := s.Bitcoin
		if ticker == elm {
			amounts = s.Ethereum
		}
		if amounts.Spendable.Cmp(big.NewInt(25)) != 0 || amounts.ImmatureM.Sign() != 0 || amounts.NetToM.Sign() != 0 || s.Asset.Issued.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("wrong released F batch")
		}
	}
	supply, _, err := r.c.AccountSupply(ctx, "gas")
	planOK(t, err)
	if supply.Bitcoin.NetToM.Sign() != 0 || supply.Ethereum.NetToM.Sign() != 0 || supply.Ethereum.Spendable.Cmp(acctGas(ethFunding-fees)) != 0 || supply.Ethereum.CollectedFees().Cmp(acctGas(fees)) != 0 {
		t.Fatal("private principal or fees counted twice")
	}

	// On each host split 25 into an M payment and F change. Credit the
	// two original references to C, then pay out after a cold replay.
	r.spend = acctChange(t, f, returned)
	h := int(btcDue) + 7
	btc(h, deposit, nil, &a, batch(cedar))
	initial, err := r.c.RestoreAccountF(ctx, alice(), r.x.Chain, 1)
	planOK(t, err)
	if len(initial.Outputs) != 1 {
		t.Fatal("missing BTC F source")
	}
	physical := convert(h+1, 175, initial.Outputs[0].Point, true, xap.BTCBasketRecipient{ToM: &invoice, Assets: part})
	j := waitETH.FirstSpend + 1
	seed := pay(alice(), j, deposit, xap.ETHBasketRequest{Debit: batch(elm), Assets: batch(elm), ToF: &a})
	virtual := pay(alice(), j+1, 175, xap.ETHBasketRequest{FPoints: []envelope.OutPoint{seed.Result.Created[0].Previous.ID}, ToM: &inv, Assets: []txcore.TieredPublicAsset{unit}})
	if len(physical.Result.Created) != 2 || len(virtual.Result.Created) != 2 {
		t.Fatal("missing M or F allocation")
	}
	btcOther, err := bob().BTCMInvoice(r.x)
	planOK(t, err)
	type routeC byte
	const (
		toC routeC = iota
		toOtherC
		toM
		toF
		toOtherF
		remoteC
		remoteF
		toT
		otherAsset
	)
	var btcCF, ethCF string
	sendBTC := func(height int, in *account.CInput, q, fee int64, route routeC) account.Result {
		t.Helper()
		req := xap.BTCCRequest{Input: in, ToC: &invoice, Ticker: cedar, Amount: big.NewInt(q), GasFee: acctGas(fee),
			Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}},
			Budget:  xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}}
		switch route {
		case otherAsset:
			req.Ticker, req.Amount = "gas", acctGas(q)
		case remoteF:
			req.Ticker, req.ToC, req.FromC, req.ToETHF = elm, nil, true, &a
		case remoteC:
			req.ToC, req.ToETHC = nil, &inv
		case toOtherC:
			req.ToC = &btcOther
		case toF:
			req.FromC, req.ToF, req.ToC = true, &a, nil
		case toOtherF:
			req.FromC, req.ToF, req.ToC = true, &b, nil
		case toM:
			req.FromC, req.ToM, req.ToC = true, &invoice, nil
		case toT:
			req.FromC, req.ToT, req.ToC = true, f.addr, nil
		}
		signed, err := r.c.SignBTCC(ctx, alice(), prover, req)
		planOK(t, err)
		host, err := indexapi.ReadBTCOriginal(signed.HostTxID(), signed.Bytes())
		planOK(t, err)
		if in != nil && (in.Full && len(host.TxIn) != 1 || !in.Full && (len(host.TxIn) != 2 || host.TxIn[0].PreviousOutPoint != in.Point)) {
			t.Fatal("incorrect BTC C source")
		}
		raw, extra, err := accountbtc.CCarrier(host, acctMaxData)
		planOK(t, err)
		t.Logf("BTC C h=%d host=%d B XAP added=%d B payload=%d B signed=%d B", height, host.SerializeSize()-extra, extra, len(raw), host.SerializeSize())
		ev := sendAcct(t, f, r.c, signed, height)
		if route == remoteF {
			btcCF = ev.TxID
		}
		checkAcctFee(t, ev, acctGas(fee), true)
		r.spend = acctChange(t, f, signed)
		return ev.Result
	}
	sendETH := func(height uint64, in *account.CInput, q, fee int64, route routeC) account.Result {
		t.Helper()
		req := xap.ETHCRequest{Input: in, ToC: &inv, Ticker: elm, Amount: big.NewInt(q), GasFee: acctGas(fee)}
		switch route {
		case otherAsset:
			req.Ticker = birch
		case remoteF:
			req.Ticker, req.FromC, req.Amount = cedar, true, big.NewInt(1)
			req.More = []xap.ETHCPayment{{Ticker: cedar, FromC: true, Amount: big.NewInt(q), ToBTCF: &a}}
		case remoteC:
			req.ToC, req.ToBTCC = nil, &invoice
		case toOtherC:
			req.ToC = &ethOther
		case toF:
			req.FromC, req.ToF, req.ToC = true, &a, nil
		case toOtherF:
			req.FromC, req.ToF, req.ToC = true, &b, nil
		case toM:
			req.FromC, req.ToM, req.ToC = true, &inv, nil
		case toT:
			req.FromC, req.ToT, req.ToC = true, g.payer, nil
		}
		w := alice()
		d, err := r.c.PrepareETHC(ctx, w, prover, req)
		planOK(t, err)
		nonce, err := indexapi.DecimalUint(d.Quote().Nonce)
		planOK(t, err)
		tx, err := w.SignETHBasket(ctx, r.c, g.network, d, ethMBudget(nonce))
		planOK(t, err)
		var host types.Transaction
		planOK(t, host.UnmarshalBinary(tx.Bytes()))
		planETHBytes(t, "ETH C", &host)
		ev := r.sendETHM(t, tx, height, fee, true)
		if route == remoteF {
			ethCF = ev.TxID
		}
		return ev.Result
	}
	checkSource := func(r account.Result, in account.CInput) {
		t.Helper()
		if r.Confidential == nil || r.Confidential.Transfer.Input == nil || *r.Confidential.Transfer.Input != in ||
			r.Confidential.Transfer.Public != nil || len(r.Confidential.Transfer.Receipt.Proof) != 128 ||
			!slices.Equal(r.Consumed, []envelope.OutPoint{in.Point}) || len(r.Changes) != 1 || len(r.Created) != 0 {
			t.Fatal("C receipt did not consume the exact private source with one independent fee")
		}
	}
	for i, n := range []int64{20, 5} {
		fee := []int64{60, 110}[i]
		bi := account.CInput{Point: physical.Result.Created[i].Previous.ID, Full: i == 1}
		ei := account.CInput{Point: virtual.Result.Created[i].Previous.ID, Full: i == 1}
		checkSource(sendBTC(h+2+i, &bi, n, fee, toC), bi)
		checkSource(sendETH(j+2+uint64(i), &ei, n, fee, toC), ei)
	}
	r.dir = t.TempDir()
	r.reopenNative(t)
	checkC := func(w func() *xap.HostWallet, want int64) {
		t.Helper()
		b, err := r.c.RestoreBTCC(ctx, w(), prover.CVerifier, cedar, 1)
		planOK(t, err)
		e, err := r.c.RestoreETHC(ctx, w(), prover.CVerifier, elm, 1)
		planOK(t, err)
		if b.Spendable.Cmp(big.NewInt(want)) != 0 || e.Spendable.Cmp(big.NewInt(want)) != 0 || b.Immature.Sign() != 0 || e.Immature.Sign() != 0 {
			t.Fatal("wrong recovered C principal")
		}
	}
	checkC(alice, 25)
	outputM := func(r account.Result, ordinal uint32) account.CInput {
		t.Helper()
		if r.Confidential == nil || !r.Confidential.Transfer.MOutput || r.Confidential.Transfer.Public != nil ||
			len(r.Created) != 1 || !r.Created[0].ValidTier(false) || r.Created[0].Previous.Num != ordinal ||
			r.Created[0].Previous.ID.Index != ordinal || len(r.Changes) != 1 || len(r.Consumed) != int(ordinal) {
			t.Fatal("wrong local M receipt or change")
		}
		return account.CInput{Point: r.Created[0].Previous.ID}
	}
	bm := outputM(sendBTC(h+4, nil, 25, 45, toM), 0)
	em := outputM(sendETH(j+4, nil, 25, 45, toM), 0)
	checkC(alice, 0)
	bchange := outputM(sendBTC(h+5, &bm, 10, 85, toOtherC), 1)
	echange := outputM(sendETH(j+5, &em, 10, 85, toOtherC), 1)
	r.dir = t.TempDir()
	r.reopenNative(t)
	checkC(bob, 10)
	checkC(alice, 0)
	// Incoming-only is enough for Bob. Alice's history also includes
	// a sealed C → M debit. It must never appear as an unspent credit.
	checkCView := func(btc string, eth [20]byte, keys *xap.PersonalKeys, want int64) {
		t.Helper()
		for _, read := range []func() (*xap.CAccountBalance, error){
			func() (*xap.CAccountBalance, error) { return r.c.ViewBTCC(ctx, btc, keys, prover.CVerifier, cedar, 1) },
			func() (*xap.CAccountBalance, error) { return r.c.ViewETHC(ctx, eth, keys, prover.CVerifier, elm, 1) },
		} {
			got, err := read()
			if want < 0 {
				if err == nil || got != nil {
					t.Fatal("incomplete C view exposed a partial balance")
				}
				continue
			}
			planOK(t, err)
			if got == nil || got.Spendable.Cmp(big.NewInt(want)) != 0 || got.Immature.Sign() != 0 {
				t.Fatal("C view differs from full recovery")
			}
		}
	}
	func() {
		incoming := readBob(true)
		defer incoming.Clear()
		checkCView(btcOther.Address, ethOther.Address, incoming, 10)
		k, err := xap.DerivePersonalKeys(f.root.(sdkcommon.XAPKeySource), 0, r.x.Universe)
		planOK(t, err)
		defer k.Clear()
		view := &xap.PersonalKeys{Universe: k.Universe, ViewSecret: k.ViewSecret}
		defer view.Clear()
		checkCView(invoice.Address, inv.Address, view, -1)
		view.SenderRecovery = k.SenderRecovery
		k.Clear()
		checkCView(invoice.Address, inv.Address, view, 0)
	}()
	bwallet, err := r.c.RestoreBTCBaskets(ctx, alice(), 1)
	planOK(t, err)
	ewallet, err := r.c.RestoreETHBaskets(ctx, alice(), 1)
	planOK(t, err)
	if len(bwallet.Outputs) != 1 || len(ewallet.Outputs) != 1 || bwallet.Outputs[0].Point != bchange.Point ||
		ewallet.Outputs[0].Point != echange.Point || bwallet.Spendable[cedar].Cmp(big.NewInt(15)) != 0 || ewallet.Spendable[elm].Cmp(big.NewInt(15)) != 0 {
		t.Fatal("lost M change after recovery")
	}
	checkSource(sendBTC(h+6, &bchange, 15, 60, toC), bchange)
	checkSource(sendETH(j+6, &echange, 15, 60, toC), echange)
	checkC(alice, 15)
	fullPoint := func(r account.Result) envelope.OutPoint {
		t.Helper()
		if r.Confidential == nil || !r.Confidential.Transfer.ToF || len(r.Created) != 1 || !r.Created[0].ValidTier(true) ||
			r.Confidential.Transfer.Recipient != ([32]byte{}) || len(r.Confidential.Transfer.Invoice) != 0 ||
			r.Confidential.Transfer.Public != nil || len(r.Changes) != 1 || len(r.Consumed) != 0 {
			t.Fatal("missing private F receipt or unexpected public recipient")
		}
		return r.Created[0].Previous.ID
	}
	bOther := fullPoint(sendBTC(h+7, nil, 5, 70, toOtherF))
	eOther := fullPoint(sendETH(j+7, nil, 5, 70, toOtherF))
	bSelf := fullPoint(sendBTC(h+8, nil, 10, 70, toF))
	eSelf := fullPoint(sendETH(j+8, nil, 10, 70, toF))
	r.dir = t.TempDir()
	r.reopenNative(t)
	checkC(alice, 0)
	scan := func(w func() *xap.HostWallet, chain uint32, ticker string, qty int64, point envelope.OutPoint) {
		t.Helper()
		v, err := r.c.RestoreAccountF(ctx, w(), chain, 1)
		planOK(t, err)
		if len(v.Outputs) != 1 || v.Outputs[0].Point != point || v.Spendable[ticker] == nil || v.Spendable[ticker].Cmp(big.NewInt(qty)) != 0 {
			t.Fatal("C to F recipient scan or amount mismatch")
		}
	}
	scan(bob, r.x.Chain, cedar, 5, bOther)
	scan(bob, accounteth.Chain, elm, 5, eOther)
	scan(alice, r.x.Chain, cedar, 10, bSelf)
	scan(alice, accounteth.Chain, elm, 10, eSelf)
	bFull := account.CInput{Point: bSelf, Full: true}
	eFull := account.CInput{Point: eSelf, Full: true}
	returnPoint := func(result account.Result, in account.CInput, target uint32) account.CInput {
		t.Helper()
		e := result.Confidential
		if e == nil || e.Transfer.Input == nil || *e.Transfer.Input != in || !e.Transfer.ToC ||
			e.Transfer.Destination != target || e.Transfer.ToF || e.Transfer.FChange != in.Full || e.Transfer.MOutput == in.Full ||
			e.Transfer.Public != nil || e.Transfer.Receipt.Semi == nil || len(e.Transfer.Receipt.Proof) != 128 ||
			len(result.Changes) != 1 || !slices.Equal(result.Consumed, []envelope.OutPoint{in.Point}) ||
			len(result.Created) != 1 || len(result.ExportedM) != 0 {
			t.Fatal("C payment lost its source, change or independent fee")
		}
		coin := result.Created[0]
		p := coin.Previous
		if !coin.ValidTier(in.Full) || p.Num != 1 || p.Output.SpendChain != p.Context.Chain ||
			p.Output.Commitment != e.Transfer.Receipt.Semi.Commitment || p.ID == in.Point ||
			in.Full && (p.ID.Index != 1 || p.ID.Hash.String() == coin.Origin || p.Output.EncryptionKey != ([32]byte{}) ||
				p.Output.PaymentCommitment != ([32]byte{})) {
			t.Fatal("C change has wrong ordinal, chain or private owner")
		}
		return account.CInput{Point: p.ID, Full: in.Full}
	}
	bRest := returnPoint(sendBTC(h+9, &bFull, 6, partialF, toC), bFull, 0)
	eRest := returnPoint(sendETH(j+9, &eFull, 6, partialF, toC), eFull, 0)
	r.dir = t.TempDir()
	r.reopenNative(t)
	checkC(alice, 6)
	scan(alice, r.x.Chain, cedar, 4, bRest.Point)
	scan(alice, accounteth.Chain, elm, 4, eRest.Point)
	scan(bob, r.x.Chain, cedar, 5, bOther)
	scan(bob, accounteth.Chain, elm, 5, eOther)
	checkSource(sendBTC(h+10, &bRest, 4, 110, toC), bRest)
	checkSource(sendETH(j+10, &eRest, 4, 110, toC), eRest)
	checkC(alice, 10)
	sendBTC(h+11, nil, 10, 25, toT)
	sendETH(j+11, nil, 10, 25, toT)
	checkC(alice, 0)
	checkC(bob, 10)
	for _, name := range []string{cedar, elm} {
		st, _, err := r.c.AccountSupply(ctx, name)
		planOK(t, err)
		totals := st.Bitcoin
		if name == elm {
			totals = st.Ethereum
		}
		if totals.NetToM.Cmp(big.NewInt(25)) != 0 || totals.NetToC.Cmp(big.NewInt(-10)) != 0 || totals.Spendable.Cmp(big.NewInt(10)) != 0 || st.Asset.Issued.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("hidden conversion changed public supply")
		}
	}
	// Export six units. Spend the four-unit source return before
	// registration. Neither change output may appear at the target.
	sendBTC(h+12, nil, 10, 20, toC)
	physicalM := outputM(sendBTC(h+13, nil, 10, 45, toM), 0)
	bLocal := returnPoint(sendBTC(h+14, &physicalM, 6, 85+wantCrossFee, remoteC), physicalM, accounteth.Chain)
	ten := batch(elm)
	ten[0].Amount = big.NewInt(10)
	funder := pay(alice(), j+12, deposit, xap.ETHBasketRequest{Debit: ten, Assets: ten, ToF: &a})
	if len(funder.Result.Created) != 1 || !funder.Result.Created[0].ValidTier(true) {
		t.Fatal("missing ETH F principal for C export")
	}
	virtualF := account.CInput{Point: funder.Result.Created[0].Previous.ID, Full: true}
	eLocal := returnPoint(sendETH(j+13, &virtualF, 6, partialF+wantCrossFee, remoteC), virtualF, r.x.Chain)
	r.dir = t.TempDir()
	r.reopenNative(t)
	bwallet, err = r.c.RestoreBTCBaskets(ctx, alice(), 1)
	planOK(t, err)
	if len(bwallet.Outputs) != 1 || bwallet.Outputs[0].Point != bLocal.Point || bLocal.Point.Index != 0 ||
		bwallet.Spendable[cedar] == nil || bwallet.Spendable[cedar].Cmp(big.NewInt(4)) != 0 {
		t.Fatal("BTC M change must use the first physical vout for a foreign C destination")
	}
	scan(alice, accounteth.Chain, elm, 4, eLocal.Point)
	checkSource(sendBTC(h+15, &bLocal, 4, 60, toC), bLocal)
	checkSource(sendETH(j+14, &eLocal, 4, 110, toC), eLocal)
	checkC(alice, 4)
	advanceHosts := func(bHeight int, eHeight uint64) {
		t.Helper()
		acctBlocks(t, f, 6)
		acctReady(t, f, r.c, int64(bHeight))
		r.ethThrough(t, eHeight)
		r.replay(t)
	}
	advanceHosts(h+21, j+14+128)
	n.confirm(t, r.replay(t))
	r.replay(t)
	toE, err := r.c.ETHCDeposits(ctx, inv.Address, nil, 1)
	planOK(t, err)
	toB, err := r.c.BTCCFromETH(ctx, f.addr, nil, 1)
	planOK(t, err)
	if toE.Total != 1 || toB.Total != 1 || len(toE.Rows) != 1 || len(toB.Rows) != 1 {
		t.Fatal("missing C destination for hidden source")
	}
	if returnPoint(toE.Rows[0].Event.Result, physicalM, accounteth.Chain) != bLocal ||
		returnPoint(toB.Rows[0].Event.Result, virtualF, r.x.Chain) != eLocal {
		t.Fatal("export query changed the already spent return")
	}
	btcMarker, err := toE.Rows[0].Anchor(0)
	planOK(t, err)
	ethMarker, err := toB.Rows[0].Anchor(0)
	planOK(t, err)
	registerPair := func(btcMarker, ethMarker *wire.MsgTx) {
		t.Helper()
		member := sendPlanAnchor(t, r, btcMarker, false)
		n.accept(t, r.replay(t), n.templates(t, n.pool)(btcMarker))
		n.pool.RemoveTransaction(member, false)
		r.replay(t)
		ack, err := r.c.BroadcastETHAnchor(ctx, ethMarker)
		planOK(t, err)
		if ack.Result != "submitted" || ack.HostTxID != ethMarker.TxHash().String() {
			t.Fatal("wrong ETH registration")
		}
		n.accept(t, r.replay(t), n.templates(t, n.pool)(ethMarker))
		n.pool.RemoveTransaction(btcutil.NewTx(ethMarker), false)
		r.replay(t)
	}
	registerPair(btcMarker, ethMarker)
	incoming := func(want int64) {
		t.Helper()
		btcC, err := r.c.RestoreBTCC(ctx, alice(), prover.CVerifier, elm, 1)
		planOK(t, err)
		ethC, err := r.c.RestoreETHC(ctx, alice(), prover.CVerifier, cedar, 1)
		planOK(t, err)
		if btcC.Spendable.Cmp(big.NewInt(want)) != 0 || ethC.Spendable.Cmp(big.NewInt(want)) != 0 {
			t.Fatal("C credit disagrees with the external boundary")
		}
	}
	incoming(0)
	advanceHosts(h+27, j+14+2*128)
	r.dir = t.TempDir()
	r.reopenNative(t)
	incoming(6)
	checkC(alice, 4)
	for _, ticker := range []string{cedar, elm} {
		stock, _, err := r.c.AccountSupply(ctx, ticker)
		planOK(t, err)
		if stock.Asset.Issued.Cmp(big.NewInt(25)) != 0 || stock.Bitcoin.InTransit.Sign() != 0 ||
			stock.Ethereum.InTransit.Sign() != 0 || stock.Bitcoin.Spendable.Sign() != 0 || stock.Ethereum.Spendable.Sign() != 0 {
			t.Fatal("private export created public principal or counted the receipt twice")
		}
	}
	// At E+1 pay each C receipt back into an F output on its original
	// chain. Recover and spend BTC P:0 and ETH P:1 on the target chain.
	checkFExport := func(result account.Result, n uint32) {
		t.Helper()
		e := result.CAt(int(n))
		if e == nil || !e.Transfer.ToF || e.Transfer.Receipt.Full == nil || e.Transfer.Public != nil ||
			len(result.Created)+len(result.Consumed) != 0 || !slices.Equal(result.ExportedM, []uint32{n}) ||
			len(result.Changes) != 1 || len(e.Transfer.Invoice) != 0 || e.Transfer.Recipient != ([32]byte{}) {
			t.Fatal("C to F export created a local recipient, a public amount or an extra payment")
		}
	}
	bStart, eStart := h+28, j+14+2*128+1
	checkFExport(sendBTC(bStart, nil, 6, cfFee, remoteF), 0)
	checkFExport(sendETH(eStart, nil, 6, ethCFFee, remoteF), 1)
	incoming(0)
	advanceHosts(bStart+6, eStart+128)
	n.confirm(t, r.replay(t))
	r.replay(t)
	bOrigin, err := r.c.TrackBTCExport(ctx, btcCF, 0)
	planOK(t, err)
	eOrigin, err := r.c.TrackETHExport(ctx, ethCF, 1)
	planOK(t, err)
	if bOrigin.FOutputs[0] == nil || eOrigin.FOutputs[1] == nil || !bOrigin.Mature || !eOrigin.Mature {
		t.Fatal("missing C proof or source maturity")
	}
	btcMarker, err = bOrigin.Anchor(0)
	planOK(t, err)
	ethMarker, err = eOrigin.Anchor(1)
	planOK(t, err)
	checkMarker(btcMarker.TxOut[0].PkScript, accounteth.Chain)
	checkMarker(ethMarker.TxOut[0].PkScript, r.x.Chain)
	registerPair(btcMarker, ethMarker)
	restore(alice(), r.x.Chain, 0, 0, 0)
	restore(alice(), accounteth.Chain, 0, 0, 0)
	advanceHosts(bStart+12, eStart+256)
	r.dir = t.TempDir()
	r.reopenNative(t)
	backBTC := envelope.OutPoint{Hash: eOrigin.XAPTxID, Index: 1}
	backETH := envelope.OutPoint{Hash: bOrigin.XAPTxID}
	checkArrival := func(chain uint32, name string, point envelope.OutPoint, due uint64) {
		t.Helper()
		coins, err := r.c.RestoreAccountF(ctx, alice(), chain, 1)
		planOK(t, err)
		if len(coins.Outputs) != 1 || coins.Outputs[0].Point != point || coins.Outputs[0].MatureAt != due ||
			coins.Immature[name] == nil || coins.Immature[name].Cmp(big.NewInt(6)) != 0 || len(coins.Spendable) != 0 {
			t.Fatal("wrong cross-chain F opening at E")
		}
	}
	checkArrival(r.x.Chain, cedar, backBTC, uint64(bStart+13))
	checkArrival(accounteth.Chain, elm, backETH, eStart+257)
	btc(bStart+13, release, []envelope.OutPoint{backBTC}, nil, qty(cedar, 6))
	pay(alice(), eStart+257, release, xap.ETHBasketRequest{FPoints: []envelope.OutPoint{backETH}, ToT: g.payer, Assets: qty(elm, 6)})
	sendBTC(bStart+14, nil, 4, 25, toT)
	sendETH(eStart+258, nil, 4, 25, toT)
	checkC(alice, 0)
	restore(alice(), r.x.Chain, 0, 0, 0)
	restore(alice(), accounteth.Chain, 0, 0, 0)
	for _, ticker := range []string{cedar, elm} {
		stock, _, err := r.c.AccountSupply(ctx, ticker)
		planOK(t, err)
		totals := stock.Bitcoin
		if ticker == elm {
			totals = stock.Ethereum
		}
		if totals.Spendable.Cmp(big.NewInt(10)) != 0 || stock.Asset.Issued.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("wrong released C to F principal")
		}
	}
	// Both hosts use the same principal. 8 T -> 8 F, 1 T + 8 F -> 6 M + 3 F,
	// then 1 T + 6 M + 3 F -> 10 F. The T debit is never in Consumed.
	bUnits := qty(cedar, 10)
	signMixed := func(c *xap.IndexClient, fund xap.BitcoinFeeInput, fee int64, q xap.BTCBasketRequest) *xap.SignedBTCAccount {
		t.Helper()
		q.Funding = []xap.BitcoinFeeInput{fund}
		q.Budget = xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}
		q.GasFee = acctGas(fee)
		signed, err := c.SignBTCBasket(ctx, alice(), set, q)
		planOK(t, err)
		host, err := indexapi.ReadBTCOriginal(signed.HostTxID(), signed.Bytes())
		planOK(t, err)
		raw, ok, err := accountbtc.Recognize(host, acctMaxData)
		planOK(t, err)
		msg, err := envelope.Decode(raw, acctMaxData)
		planOK(t, err)
		if !ok || len(host.TxIn) != 1+len(q.Points) || len(msg.Proofs) != 128 {
			t.Fatal("mixed payment duplicated an input or proof")
		}
		extra := host.TxOut[len(host.TxOut)-1].SerializeSize()
		t.Logf("BTC mixed host=%d B XAP added=%d B payload=%d B proof=%d B signed=%d B", len(signed.Bytes())-extra, extra, len(raw), len(msg.Proofs), len(signed.Bytes()))
		return signed
	}
	bAt, eAt := bStart+15, eStart+259
	btc(bAt, deposit, nil, &a, qty(cedar, 8))
	pay(alice(), eAt, deposit, xap.ETHBasketRequest{ToF: &a, Debit: qty(elm, 8), Assets: qty(elm, 8)})
	mixedF := func(chain uint32, ticker string, want int64) []envelope.OutPoint {
		t.Helper()
		v, err := r.c.RestoreAccountF(ctx, alice(), chain, 1)
		planOK(t, err)
		if len(v.Outputs) != 1 || len(v.Spendable) != 1 || v.Spendable[ticker] == nil || v.Spendable[ticker].Cmp(big.NewInt(want)) != 0 {
			t.Fatal("wrong mixed F opening")
		}
		return []envelope.OutPoint{v.Outputs[0].Point}
	}
	// Two wallets restored from the same root sign at one head. Their BTC
	// inputs are disjoint. Only the selected F reference conflicts.
	funds, change := btcTOutputs(t, f, r.spend, 1, 20*acctHostFee)
	prior := acctReady(t, f, r.c, int64(bAt+1))
	otherClient, err := xap.NewIndexClient(r.endpoint, prior.Instance, nil)
	planOK(t, err)
	splitRequest := xap.BTCBasketRequest{Debit: qty(cedar, 1), FPoints: mixedF(r.x.Chain, cedar, 8), Outputs: []xap.BTCBasketRecipient{{ToM: &invoice, Assets: qty(cedar, 6)}}}
	firstSigned := signMixed(r.c, xap.BitcoinFeeInput{PreviousTransaction: change.prev, OutputIndex: change.vout}, mixedSplit, splitRequest)
	otherSigned := signMixed(otherClient, funds[0], mixedSplit, splitRequest)
	for _, signed := range []*xap.SignedBTCAccount{firstSigned, otherSigned} {
		ack, err := r.c.BroadcastBTCAccount(ctx, signed)
		planOK(t, err)
		if ack.HostTxID != signed.HostTxID() || ack.Result != "submitted" {
			t.Fatal("independent BTC funding did not reach the pool")
		}
	}
	ordered := func(first, last *xap.SignedBTCAccount, h int) indexapi.AccountEvent {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(first.Bytes()), hex.EncodeToString(last.Bytes())}}, nil)
		tip := acctReady(t, f, r.c, int64(h))
		win := acctTx(t, r.c, tip, first.HostTxID())
		lost := acctTx(t, r.c, tip, last.HostTxID())
		checkAcctFee(t, win, acctGas(mixedSplit), true)
		checkAcctFee(t, lost, acctGas(mixedSplit), false)
		if win.Block != tip.Head || lost.Block != tip.Head || win.Position >= lost.Position || !slices.Equal(win.Result.Consumed, splitRequest.FPoints) ||
			lost.Result.HasBaskets() || len(lost.Result.Departed) != 0 || len(lost.Result.Changes) != 1 || lost.Result.Changes[0].Delta.Cmp(new(big.Int).Neg(acctGas(mixedSplit))) != 0 ||
			new(big.Int).Sub(tip.Fees, prior.Fees).Cmp(acctGas(2*mixedSplit)) != 0 || acctBalance(t, r.c, tip, f.script, cedar).Spendable.Cmp(big.NewInt(1)) != 0 {
			t.Fatal("competing F payment changed principal, paid twice or retained a stale branch")
		}
		return win
	}
	won := ordered(firstSigned, otherSigned, bAt+2)
	f.node.call(t, ctx, "", "invalidateblock", []any{won.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	reverted := acctReady(t, f, r.c, int64(bAt+2))
	if reverted.Fees.Cmp(prior.Fees) != 0 || acctBalance(t, r.c, reverted, f.script, cedar).Spendable.Cmp(big.NewInt(2)) != 0 {
		t.Fatal("mixed debit survived rollback")
	}
	bSplit := ordered(otherSigned, firstSigned, bAt+3).Result
	r.spend = acctChange(t, f, otherSigned)
	eSplit := pay(alice(), eAt+1, mixedSplit, xap.ETHBasketRequest{Debit: qty(elm, 1), FPoints: mixedF(accounteth.Chain, elm, 8), ToM: &inv, Assets: qty(elm, 6)}).Result
	checkMixed := func(result account.Result, wantM bool) {
		t.Helper()
		count := 1
		if wantM {
			count++
		}
		if len(result.Changes) != 2 || result.Changes[1].Delta.Cmp(big.NewInt(-1)) != 0 || len(result.Created) != count || !result.Created[0].ValidTier(!wantM) || !result.Created[count-1].ValidTier(true) {
			t.Fatal("mixed account and basket effects did not settle together")
		}
	}
	checkMixed(bSplit, true)
	checkMixed(eSplit, true)
	r.dir = t.TempDir()
	r.reopenNative(t)
	bwallet, err = r.c.RestoreBTCBaskets(ctx, alice(), 1)
	planOK(t, err)
	ewallet, err = r.c.RestoreETHBaskets(ctx, alice(), 1)
	planOK(t, err)
	findM := func(v xap.BasketWallet, name string, prior account.Result) []envelope.OutPoint {
		t.Helper()
		point := prior.Created[0].Previous.ID
		if len(v.Outputs) != 1 || v.Outputs[0].Point != point || v.Spendable[name] == nil || v.Spendable[name].Cmp(big.NewInt(6)) != 0 {
			t.Fatal("missing M payment after mixed replay")
		}
		return []envelope.OutPoint{point}
	}
	bJoin := xap.BTCBasketRequest{Debit: qty(cedar, 1), Points: findM(bwallet, cedar, bSplit), FPoints: mixedF(r.x.Chain, cedar, 3), Outputs: []xap.BTCBasketRecipient{{ToF: &a, Assets: bUnits}}}
	eJoin := xap.ETHBasketRequest{Debit: qty(elm, 1), Points: findM(ewallet, elm, eSplit), FPoints: mixedF(accounteth.Chain, elm, 3), ToF: &a, Assets: ten}
	if bJoin.FPoints[0] != bSplit.Created[1].Previous.ID || eJoin.FPoints[0] != eSplit.Created[1].Previous.ID {
		t.Fatal("mixed F change lost its original ordinal")
	}
	wrong := eJoin
	wrong.Points, wrong.FPoints, wrong.GasFee = eJoin.FPoints, eJoin.Points, acctGas(mixedJoin)
	if d, err := r.c.PrepareETHBasket(ctx, alice(), set, wrong); err == nil || d != nil {
		t.Fatal("M and F authorizations interchanged")
	}
	joinedBTC := signMixed(r.c, xap.BitcoinFeeInput{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}, mixedJoin, bJoin)
	combined := sendAcct(t, f, r.c, joinedBTC, bAt+4)
	checkAcctFee(t, combined, acctGas(mixedJoin), true)
	if !slices.Equal(combined.Result.Consumed, slices.Concat(bJoin.Points, bJoin.FPoints)) {
		t.Fatal("wrong mixed BTC references")
	}
	checkMixed(combined.Result, false)
	r.spend = acctChange(t, f, joinedBTC)
	checkMixed(pay(alice(), eAt+2, mixedJoin, eJoin).Result, false)
	btc(bAt+5, release, mixedF(r.x.Chain, cedar, 10), nil, bUnits)
	pay(alice(), eAt+3, release, xap.ETHBasketRequest{FPoints: mixedF(accounteth.Chain, elm, 10), ToT: g.payer, Assets: ten})
	restore(alice(), r.x.Chain, 0, 0, 0)
	restore(alice(), accounteth.Chain, 0, 0, 0)
	for _, name := range []string{cedar, elm} {
		stock, _, err := r.c.AccountSupply(ctx, name)
		planOK(t, err)
		totals := stock.Bitcoin
		if name == elm {
			totals = stock.Ethereum
		}
		if totals.Spendable.Cmp(big.NewInt(10)) != 0 || stock.Asset.Issued.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("mixed payment changed released principal")
		}
	}
	// Spend the second denomination of an intact basket. First retain
	// both entries, then only the first. Re-import and spend that final
	// return under a different public ticker from the creator's.
	bPair := append(units(1, 0), qty(cedar, 10)...)
	ePair := append(qty(birch, 5), qty(elm, 10)...)
	btc(bAt+6, deposit, nil, &a, bPair)
	sourceF, err := r.c.RestoreAccountF(ctx, alice(), r.x.Chain, 1)
	planOK(t, err)
	if len(sourceF.Outputs) != 1 {
		t.Fatal("missing BTC two-asset source")
	}
	bPairM := convert(bAt+7, 125, sourceF.Outputs[0].Point, true, xap.BTCBasketRecipient{ToM: &invoice, Assets: bPair})
	ePairF := pay(alice(), eAt+4, deposit, xap.ETHBasketRequest{Debit: ePair, Assets: ePair, ToF: &a})
	if len(bPairM.Result.Created) != 1 || len(ePairF.Result.Created) != 1 {
		t.Fatal("original basket was split")
	}
	bIn := account.CInput{Point: bPairM.Result.Created[0].Previous.ID}
	eIn := account.CInput{Point: ePairF.Result.Created[0].Previous.ID, Full: true}
	for i, amount := range []int64{4, 6} {
		bRes := sendBTC(bAt+8+i, &bIn, amount, 85, toC)
		eRes := sendETH(eAt+5+uint64(i), &eIn, amount, partialF, toC)
		bIn, eIn = returnPoint(bRes, bIn, 0), returnPoint(eRes, eIn, 0)
		want := 2 - i
		if bRes.Created[0].Previous.Output.EntryCount != want || eRes.Created[0].Previous.Full.Entries != want ||
			len(bRes.Confidential.Transfer.Receipt.Semi.ChangeCipher()) != want*32 || len(eRes.Confidential.Transfer.Receipt.Semi.ChangeCipher()) != want*32 {
			t.Fatal("wrong return width or asset count")
		}
		r.dir = t.TempDir()
		r.reopenNative(t)
		bBack, err := r.c.RestoreBTCBaskets(ctx, alice(), 1)
		planOK(t, err)
		eBack, err := r.c.RestoreAccountF(ctx, alice(), accounteth.Chain, 1)
		planOK(t, err)
		wantB := map[string]*big.Int{"gas": acctGas(1)}
		wantE := map[string]*big.Int{birch: big.NewInt(5)}
		if i == 0 {
			wantB[cedar], wantE[elm] = big.NewInt(6), big.NewInt(6)
		}
		if len(bBack.Outputs) != 1 || bBack.Outputs[0].Point != bIn.Point || !reflect.DeepEqual(bBack.Spendable, wantB) ||
			len(eBack.Outputs) != 1 || eBack.Outputs[0].Point != eIn.Point || !reflect.DeepEqual(eBack.Spendable, wantE) {
			t.Fatal("C payment changed the unselected denomination or lost a return")
		}
	}
	checkC(alice, 10)
	checkSource(sendBTC(bAt+10, &bIn, 1, 60, otherAsset), bIn)
	checkSource(sendETH(eAt+7, &eIn, 5, 110, otherAsset), eIn)
	gasC, err := r.c.RestoreBTCC(ctx, alice(), prover.CVerifier, "gas", 1)
	planOK(t, err)
	birchC, err := r.c.RestoreETHC(ctx, alice(), prover.CVerifier, birch, 1)
	planOK(t, err)
	if gasC.Spendable.Cmp(acctGas(1)) != 0 || birchC.Spendable.Cmp(big.NewInt(5)) != 0 {
		t.Fatal("wrong credit from the final private returns")
	}
	after, _, err := r.c.AccountSupply(ctx, "gas")
	planOK(t, err)
	if fees+conversions+ethCrossC+ethCFFee+release+mixedFees+pairFees != ethFunding-ethBurnBudget || after.Ethereum.CollectedFees().Cmp(acctGas(ethFunding-ethBurnBudget)) != 0 || after.Ethereum.Spendable.Cmp(acctGas(ethBurnBudget)) != 0 {
		t.Fatal("ETH private conversions did not consume exactly the independent T fee budget")
	}

	// H06. The two C balances above are the final intact returns from
	// the multi-asset conversion. No extra issuance or synthetic receipt.
	burnCBTC := xap.BTCCRequest{Burn: true, FromC: true, Amount: acctGas(1), Ticker: "gas", GasFee: acctGas(20),
		Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}},
		Budget:  xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}}
	wrongC := burnCBTC
	wrongC.ToT = f.addr
	if s, e := r.c.SignBTCC(ctx, alice(), prover, wrongC); s != nil || e == nil {
		t.Fatal("accepted a recipient on C burn")
	}
	closeC, err := r.c.SignBTCC(ctx, alice(), prover, burnCBTC)
	planOK(t, err)
	burnedC := sendAcct(t, f, r.c, closeC, bAt+11)
	checkAcctFee(t, burnedC, acctGas(20), true)
	checkDestroyedC(t, burnedC.Operation, burnedC.Result)
	r.spend = acctChange(t, f, closeC)
	for i, n := range []int64{2, 3} {
		req := xap.ETHCRequest{Burn: true, FromC: true, Amount: big.NewInt(n), Ticker: birch, GasFee: acctGas(20)}
		d, e := r.c.PrepareETHC(ctx, alice(), prover, req)
		planOK(t, e)
		nonce, e := indexapi.DecimalUint(d.Quote().Nonce)
		planOK(t, e)
		signed, e := alice().SignETHBasket(ctx, r.c, g.network, d, ethMBudget(nonce))
		planOK(t, e)
		event := r.sendETHM(t, signed, eAt+8+uint64(i), 20, true)
		checkDestroyedC(t, event.Operation, event.Result)
		got, e := r.c.RestoreETHC(ctx, alice(), prover.CVerifier, birch, 1)
		planOK(t, e)
		if got.Spendable.Cmp(big.NewInt(3-int64(i)*3)) != 0 || got.Burned.Cmp(big.NewInt(2+int64(i)*3)) != 0 {
			t.Fatal("C burn changed another amount or reused the old balance")
		}
	}

	// A 5 GAS deposit gives the owner one 3 GAS M and one 2 GAS F.
	// Destroy 1 then 2 from the M return, and finish with the F output.
	btc(bAt+12, deposit, nil, &a, units(5, 0))
	fromF := restore(alice(), r.x.Chain, 1, 5, 0).Outputs[0].Point
	splitBurn := convert(bAt+13, 175, fromF, true, xap.BTCBasketRecipient{ToM: &invoice, Assets: units(3, 0)})
	if len(splitBurn.Result.Created) != 2 || !splitBurn.Result.Created[0].ValidTier(false) || !splitBurn.Result.Created[1].ValidTier(true) {
		t.Fatal("wrong M and F burn sources")
	}
	burnBTC := func(height int, id envelope.OutPoint, full bool, n, fee int64) indexapi.AccountEvent {
		t.Helper()
		req := xap.BTCBasketRequest{Destroy: units(n, 0), GasFee: acctGas(fee), Points: []envelope.OutPoint{id},
			Funding: []xap.BitcoinFeeInput{{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}},
			Budget:  xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}}
		if full {
			req.FPoints, req.Points = req.Points, nil
		}
		if n == 1 {
			bad := req
			bad.Destroy = units(4, 0)
			if s, e := r.c.SignBTCBasket(ctx, alice(), set, bad); s != nil || e == nil {
				t.Fatal("accepted an excessive M burn")
			}
			bad = req
			bad.Outputs = []xap.BTCBasketRecipient{{ToM: &invoice, Assets: units(1, 0)}}
			if s, e := r.c.SignBTCBasket(ctx, alice(), set, bad); s != nil || e == nil {
				t.Fatal("accepted a payment on a private burn")
			}
		}
		tx, e := r.c.SignBTCBasket(ctx, alice(), set, req)
		planOK(t, e)
		event := sendAcct(t, f, r.c, tx, height)
		checkAcctFee(t, event, acctGas(fee), true)
		checkDestroyedBasket(t, event.Operation, event.Result, id, full, n == 1)
		r.spend = acctChange(t, f, tx)
		return event
	}
	beforeBurn := acctReady(t, f, r.c, int64(bAt+13))
	bOne := burnBTC(bAt+14, splitBurn.Result.Created[0].Previous.ID, false, 1, 75)
	bLeft, err := r.c.RestoreBTCBaskets(ctx, alice(), 1)
	planOK(t, err)
	if len(bLeft.Outputs) != 1 || bLeft.Outputs[0].Point != bOne.Result.Created[0].Previous.ID || bLeft.Spendable["gas"] == nil || bLeft.Spendable["gas"].Cmp(acctGas(2)) != 0 {
		t.Fatal("BTC burn lost the M return")
	}
	bTwo := burnBTC(bAt+15, bLeft.Outputs[0].Point, false, 2, 50)
	bDestroyF := burnBTC(bAt+16, splitBurn.Result.Created[1].Previous.ID, true, 2, 100)
	// Revoke the entire dependency chain, including the burn of the
	// first transaction's M change. Mempool holds are not confirmed burns.
	burns := []indexapi.AccountEvent{bOne, bTwo, bDestroyF}
	rawBurns := make([]string, len(burns))
	for i, event := range burns {
		st, e := r.c.BTCTransaction(ctx, event.TxID)
		planOK(t, e)
		rawBurns[i] = hex.EncodeToString(st.Host.Original)
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{bOne.Block.Hash}, nil)
	for range burns {
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	}
	replaced := acctReady(t, f, r.c, bDestroyF.Block.Height)
	if replaced.Fees.Cmp(beforeBurn.Fees) != 0 {
		t.Fatal("orphaned burn fee remained in the BTC pool")
	}
	none, err := r.c.RestoreBasketBurns(ctx, alice(), r.x.Chain, 1)
	planOK(t, err)
	unspentM, err := r.c.RestoreBTCBaskets(ctx, alice(), 1)
	planOK(t, err)
	unspentF, err := r.c.RestoreAccountF(ctx, alice(), r.x.Chain, 1)
	planOK(t, err)
	if len(none.IDs)+len(none.Burned) != 0 || len(unspentM.Outputs) != 1 || len(unspentF.Outputs) != 1 ||
		unspentM.Outputs[0].Point != splitBurn.Result.Created[0].Previous.ID ||
		unspentF.Outputs[0].Point != splitBurn.Result.Created[1].Previous.ID ||
		unspentM.Spendable["gas"] == nil || unspentM.Spendable["gas"].Cmp(acctGas(3)) != 0 ||
		unspentF.Spendable["gas"] == nil || unspentF.Spendable["gas"].Cmp(acctGas(2)) != 0 {
		t.Fatal("withdrawn burns did not restore the original M and F holdings")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, rawBurns}, nil)
	remined := acctReady(t, f, r.c, replaced.Head.Height+1)
	if new(big.Int).Sub(remined.Fees, beforeBurn.Fees).Cmp(acctGas(75+50+100)) != 0 {
		t.Fatal("re-inclusion did not charge the three private burns exactly once")
	}
	for i, prior := range burns {
		now := acctTx(t, r.c, remined, prior.TxID)
		want := prior.Result
		want.Created = slices.Clone(want.Created)
		for j := range want.Created {
			want.Created[j].Height = uint64(remined.Head.Height)
			want.Created[j].MatureAt = uint64(remined.Head.Height)
		}
		if now.Block != remined.Head || now.Position != uint32(i+1) || now.Operation != envelope.Burn ||
			now.FeePayer != prior.FeePayer || !reflect.DeepEqual(now.Result, want) {
			t.Fatalf("private burn %d changed its result on another branch", i)
		}
	}
	eSeed := pay(alice(), eAt+10, deposit, xap.ETHBasketRequest{Debit: units(5, 0), Assets: units(5, 0), ToF: &a})
	if len(eSeed.Result.Created) != 1 {
		t.Fatal("missing ETH F source")
	}
	eSource := eSeed.Result.Created[0].Previous.ID
	eOne := pay(alice(), eAt+11, 150, xap.ETHBasketRequest{FPoints: []envelope.OutPoint{eSource}, Destroy: units(2, 0)})
	checkDestroyedBasket(t, eOne.Operation, eOne.Result, eSource, true, true)
	eReturn := restore(alice(), accounteth.Chain, 1, 3, 0).Outputs[0].Point
	if eReturn != eOne.Result.Created[0].Previous.ID {
		t.Fatal("ETH F return has another reference")
	}
	eTwo := pay(alice(), eAt+12, 100, xap.ETHBasketRequest{FPoints: []envelope.OutPoint{eReturn}, Destroy: units(3, 0)})
	checkDestroyedBasket(t, eTwo.Operation, eTwo.Result, eReturn, true, false)
	checkBurns := func() {
		t.Helper()
		checkBurnHistory(t, r, r.x.Chain, alice, bob, []string{bOne.TxID, bTwo.TxID, bDestroyF.TxID}, []int64{1, 2, 2})
		checkBurnHistory(t, r, accounteth.Chain, alice, bob, []string{eOne.TxID, eTwo.TxID}, []int64{2, 3})
		restore(alice(), r.x.Chain, 0, 0, 0)
		restore(alice(), accounteth.Chain, 0, 0, 0)
		bm, e := r.c.RestoreBTCBaskets(ctx, alice(), 1)
		planOK(t, e)
		cg, e := r.c.RestoreBTCC(ctx, alice(), prover.CVerifier, "gas", 1)
		planOK(t, e)
		ce, e := r.c.RestoreETHC(ctx, alice(), prover.CVerifier, birch, 1)
		planOK(t, e)
		if len(bm.Outputs) != 0 || cg.Spendable.Sign() != 0 || ce.Spendable.Sign() != 0 || cg.Burned.Cmp(acctGas(1)) != 0 || ce.Burned.Cmp(big.NewInt(5)) != 0 {
			t.Fatal("destroyed holding or missing C destruction after replay")
		}
		final, heads, e := r.c.AccountSupply(ctx, "gas")
		planOK(t, e)
		tree, same, e := r.c.AccountSupply(ctx, birch)
		planOK(t, e)
		if heads != same || final.Bitcoin.CBurned != burnedC.Result.Confidential.Transfer.Receipt.Delta || tree.Ethereum.CBurned == encryption.EmptyCommitment() ||
			final.Ethereum.Spendable.Sign() != 0 || final.Ethereum.CollectedFees().Cmp(acctGas(ethFunding-5)) != 0 ||
			final.Asset.Issued.Cmp(after.Asset.Issued) != 0 || tree.Asset.Issued.Cmp(big.NewInt(5)) != 0 ||
			final.Bitcoin.Burned.Sign() != 0 || final.Ethereum.Burned.Sign() != 0 || tree.Ethereum.Burned.Sign() != 0 {
			t.Fatal("private destruction changed issuance, public burn amounts or ETH fee collection")
		}
	}
	checkBurns()
	r.dir = t.TempDir()
	r.reopenNative(t)
	checkBurns()
}

func checkDestroyedC(t *testing.T, op envelope.Operation, r account.Result) {
	t.Helper()
	if op != envelope.Burn || !r.Accepted() || r.Confidential == nil || !r.Confidential.Transfer.IsBurn() || len(r.Changes) != 1 ||
		len(r.Created)+len(r.Departed)+len(r.CExtras) != 0 || r.Destroyed != nil {
		t.Fatal("C destruction included a recipient or another business action")
	}
}

func checkDestroyedBasket(t *testing.T, op envelope.Operation, r account.Result, pt envelope.OutPoint, full, partial bool) {
	t.Helper()
	if op != envelope.Burn || !r.Accepted() || r.Destroyed == nil || *r.Destroyed == ([32]byte{}) || len(r.Consumed) != 1 || r.Consumed[0] != pt ||
		len(r.Changes) != 1 || len(r.Departed)+len(r.ExportedM) != 0 || len(r.Created) > 1 || (len(r.Created) == 1) != partial {
		t.Fatal("basket burn did not consume the selected original and only return change")
	}
	if partial {
		c := r.Created[0]
		if !c.ValidTier(full) || c.Previous.Num != 1 || c.Previous.ID == pt || c.Previous.Output.Commitment == *r.Destroyed {
			t.Fatal("destruction treated as a live receipt")
		}
	}
}

func checkBurnHistory(t *testing.T, r *planChainRun, chain uint32, mine, other func() *xap.HostWallet, ids []string, amounts []int64) {
	t.Helper()
	ctx := t.Context()
	got, err := r.c.RestoreBasketBurns(ctx, mine(), chain, 1)
	planOK(t, err)
	if got.Chain != chain || !slices.Equal(got.IDs, ids) || len(got.Burned) != 1 || got.Burned["gas"] == nil || got.Burned["gas"].Cmp(acctGas(5)) != 0 {
		t.Fatal("wrong private burn totals, order or cursor")
	}
	for i, id := range ids {
		row, err := r.c.OpenBasketBurn(ctx, mine(), chain, id)
		planOK(t, err)
		if len(row) != 1 || row[0].Name.Ticker != "gas" || row[0].Amount.Cmp(acctGas(amounts[i])) != 0 {
			t.Fatal("wrong amount in local burn recovery")
		}
	}
	empty, err := r.c.RestoreBasketBurns(ctx, other(), chain, 1)
	planOK(t, err)
	if empty.Heads != got.Heads || len(empty.IDs)+len(empty.Burned) != 0 {
		t.Fatal("private burn counted by another wallet")
	}
}
