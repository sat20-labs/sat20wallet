//go:build xapnative && xap_account_regtest && xap_plan_chain && xap_rules_20261216 && (darwin || linux)

package xap_test

import (
	"bytes"
	"math/big"
	"slices"
	"testing"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Exercise the same route through signed originals, not a synthetic
// projection. Only slots 1 and 2 must be visible to the registrar.
func TestAccountCross(t *testing.T) {
	ctx := t.Context()
	r := planFunded(t, nil, 1, newPlanPOS(t))
	before, err := amount.FeeRatesAt(r.x.Chain, 115)
	planOK(t, err)
	after, err := amount.FeeRatesAt(r.x.Chain, 116)
	planOK(t, err)
	if !slices.Equal(before.BindingValues(), []uint64{10, 5, 20, 10, 100, 50, 10000, 100, 200}) ||
		!slices.Equal(after.BindingValues(), []uint64{10, 5, 20, 10, 50, 25, 100, 50, 10000, 100, 1000}) {
		t.Fatal("wrong BTC fee release")
	}
	mix := after.NewFee()
	planOK(t, mix.Add(amount.FeeAmountHidden, true))
	planOK(t, mix.Add(amount.FeeAssetHidden, false))
	planOK(t, mix.Add(amount.FeeFullyHidden, false))
	total, err := mix.Quote(acctGasPrec, 0, new(big.Int))
	planOK(t, err)
	if total.Cmp(acctGas(95)) != 0 {
		t.Fatal("wrong mixed tariff")
	}

	units := func(n int64) []txcore.TieredPublicAsset {
		return []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(n)}}
	}
	r.native.confirm(t, r.replay(t))
	source := submitPlanItem(t, r, 115, true, "", units(2500))
	if source.Minimum.Cmp(acctGas(1015)) != 0 {
		t.Fatal("wrong BTC cross fee")
	}
	// Mine the submitted original on a replacement of the last old-price
	// block. Its 1015 GAS is voluntary overpayment there. Then include the
	// same bytes at activation, with no second submission or signature.
	f := r.f
	replace := func(hash string, ids ...string) indexapi.AccountStatus {
		t.Helper()
		var miner string
		f.node.call(t, ctx, "/wallet/xap-funder", "getnewaddress", []any{"", "bech32m"}, &miner)
		f.node.call(t, ctx, "", "invalidateblock", []any{hash}, nil)
		f.node.call(t, ctx, "", "generateblock", []any{miner, append([]string{}, ids...)}, nil)
		got := acctReady(t, f, r.c, 115)
		if got.Head.Hash == hash {
			t.Fatal("no BTC branch change at the fee switch")
		}
		return got
	}
	first := replace(acctReady(t, f, r.c, 115).Head.Hash, source.HostTxID)
	old, err := r.c.BTCExport(ctx, source.HostTxID)
	planOK(t, err)
	firstTx, err := r.c.BTCTransaction(ctx, source.HostTxID)
	planOK(t, err)
	if len(firstTx.Host.Original) == 0 || old.Event.Block.Height != 115 || old.XAPTxID != source.XAPTxID || old.Event.Operation != envelope.Transfer ||
		old.Minimum.Cmp(acctGas(215)) != 0 || old.Event.Result.Fee.Cmp(acctGas(1015)) != 0 {
		t.Fatal("old tariff changed the signed amount, transfer identity or minimum")
	}
	past := indexapi.FeeRangeRequest{Chain: r.x.Chain, From: 115, To: 115}
	checkFeeRange(t, r.c, past, 0, acctGas(1015).Int64())
	clean := replace(first.Head.Hash)
	if clean.Fees.Sign() != 0 || !f.node.inMempool(t, ctx, source.HostTxID) {
		t.Fatal("orphaned fee survived or the original was not requeued")
	}
	confirmPlanItem(t, r, 115, source)
	live, err := r.c.BTCExport(ctx, source.HostTxID)
	planOK(t, err)
	nextTx, err := r.c.BTCTransaction(ctx, source.HostTxID)
	planOK(t, err)
	if !bytes.Equal(firstTx.Host.Original, nextTx.Host.Original) || live.Minimum.Cmp(acctGas(1015)) != 0 || live.XAPTxID != old.XAPTxID {
		t.Fatal("re-inclusion failed to reprice the same signed transfer")
	}
	checkFeeRange(t, r.c, past, 0, 0)
	checkFeeRange(t, r.c, indexapi.FeeRangeRequest{Chain: r.x.Chain, From: 116, To: 116}, acctGas(1015).Int64(), 0)
	claimPlanItem(t, r, source, "")
	r.ethThrough(t, 129)
	r.replay(t)
	from := r.g.payer
	dest := from
	dest[0] ^= 1
	lock, err := txcore.EncodeEthereumEOACondition(accounteth.Chain, dest)
	planOK(t, err)
	i := accounteth.Instruction{GasFee: acctGas(2025),
		Exports: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: accounteth.Chain, PublicCondition: lock, PublicAssets: units(10)},
			{Tier: txcore.TierTransparent, SpendChain: r.x.Chain, PublicCondition: r.f.script, PublicAssets: units(20)},
			{Tier: txcore.TierTransparent, SpendChain: account.PlanNativeChain, PublicCondition: r.f.script, PublicAssets: units(30)},
		}}
	for _, op := range []envelope.Operation{envelope.Deploy, envelope.Mint, envelope.Withdraw, envelope.Burn, 6, 255} {
		bad := i
		bad.Operation = op
		bad.Exports = i.Exports[1:]
		if _, err := r.c.PreviewETH(ctx, bad, from, from); err == nil {
			t.Fatalf("accepted export with operation %d", op)
		}
	}
	bad := i
	bad.Exports = slices.Clone(i.Exports)
	bad.Exports[1].PublicAssets = append(units(20), txcore.TieredPublicAsset{Ticker: "xapbirch", Amount: big.NewInt(1)})
	if _, err := accounteth.Encode(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, bad, acctMaxData); err == nil {
		t.Fatal("accepted two assets in one ETH export slot")
	}
	bad.Exports = i.Exports[:1]
	if _, err := r.c.PreviewETH(ctx, bad, from, from); err == nil {
		t.Fatal("accepted routed encoding without a foreign destination")
	}
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	signed, err := r.f.host.SignETHAccount(ctx, r.c, r.g.network, x, from, i, ethMBudget(0))
	planOK(t, err)
	e := r.sendETHM(t, signed, 130, 2025, true)
	if e.Operation != envelope.Transfer {
		t.Fatal("lost signed operation")
	}
	check := func() {
		t.Helper()
		btc, err := r.c.BTCExport(ctx, source.HostTxID)
		planOK(t, err)
		if btc.Event.Block != live.Event.Block || btc.XAPTxID != live.XAPTxID || btc.Minimum.Cmp(acctGas(1015)) != 0 ||
			btc.Event.Result.Fee.Cmp(acctGas(1015)) != 0 || len(btc.Receipts) != 1 {
			t.Fatal("replay changed the repriced BTC transfer or its registration")
		}
		got, err := r.c.ETHExport(ctx, e.TxID)
		planOK(t, err)
		if !slices.Equal(got.Unregistered(), []uint32{1, 2}) || len(got.Markers) != 1 || got.Markers[0].Ordinal != 1 ||
			len(got.Native) != 1 || got.Native[0].Ordinal != 2 {
			t.Fatal("renumbered mixed receipts")
		}
		if _, err := got.Anchor(0); err == nil {
			t.Fatal("local receipt became a registration")
		}
		for _, n := range got.Unregistered() {
			_, err := got.Anchor(n)
			planOK(t, err)
		}
		for owner, want := range map[[20]byte]int64{from: 415, dest: 10} {
			rows, err := r.c.ETHTHistory(ctx, owner, "gas", nil, indexapi.MaxItems)
			planOK(t, err)
			if rows.Balance == nil || rows.Balance.Spendable.Cmp(acctGas(want)) != 0 || len(rows.Rows) != 1 {
				t.Fatalf("wrong ETH history at mixed output, expected %d GAS", want)
			}
		}
		s, _, err := r.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if s.Ethereum.CollectedFees().Cmp(acctGas(2025)) != 0 || s.Ethereum.InTransit.Cmp(acctGas(50)) != 0 ||
			s.Ethereum.Spendable.Cmp(acctGas(425)) != 0 {
			t.Fatal("ETH mixed source supply mismatch")
		}
	}
	check()
	r.dir = t.TempDir()
	r.reopenNative(t)
	check()
	t.Log("BTC h115 -> h116 minimum 215 -> 1015 GAS, one charge of 1015. ETH h130 charged 2025 GAS, credited local slot 0 and exported 1 and 2, cold replay agreed")
}
