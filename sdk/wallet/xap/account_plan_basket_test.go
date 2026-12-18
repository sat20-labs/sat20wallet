//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	btc "github.com/btcsuite/btcd/chaincfg"
	eth "github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func checkNativeHoldings(t *testing.T, h []xap.NativeTHolding, gasID, tokenID, ticker string, gas, tokens int64, mature bool) {
	t.Helper()
	if len(h) != 2 || h[0].DeployID >= h[1].DeployID {
		t.Fatalf("expected two native assets in deployment order, got %v", h)
	}
	for _, row := range h {
		name, id, precision, amount := ticker, tokenID, uint8(0), big.NewInt(tokens)
		if row.DeployID == gasID {
			name, id, precision, amount = "gas", gasID, acctGasPrec, acctGas(gas)
		}
		value, other := row.Spendable, row.Immature
		if !mature {
			value, other = other, value
		}
		if row.Ticker != name || row.DeployID != id || row.Precision != precision || value.Cmp(amount) != 0 || other.Sign() != 0 {
			t.Fatalf("unexpected native holding for %s: %+v", name, row)
		}
	}
}

// Continue from the mixed BTC export and use only coins recovered by
// address. The return payment spends both outputs of a restored wallet.
func checkNativeBasket(t *testing.T, r, peer *planChainRun, anchor, second indexapi.PlanReceipt, ticker, tokenID string) {
	t.Helper()
	ctx := t.Context()
	owner := r.f.host.Address()
	dest, restore := offlineBTCAccount(t)
	read := func(run *planChainRun, address string, after *xap.NativeHistoryCursor, limit int) xap.NativeHistoryPage {
		t.Helper()
		p, err := run.c.NativeTHistory(ctx, address, after, limit)
		planOK(t, err)
		if p.Heads.Native != run.native.tip() || p.Next != nil && p.Holdings != nil {
			t.Fatal("native statement changed view or published an intermediate balance")
		}
		return p
	}
	reject := func(address string, cursor *xap.NativeHistoryCursor) {
		t.Helper()
		p, err := r.c.NativeTHistory(ctx, address, cursor, 1)
		if !errors.Is(err, indexapi.ErrChanged) || p.Next != nil || len(p.Rows) != 0 || p.Holdings != nil {
			t.Fatalf("native statement accepted a foreign or expired cursor: %v", err)
		}
	}
	if p := read(r, dest, nil, 1); p.Total != 0 || len(p.Rows) != 0 || p.Next != nil || len(p.Holdings) != 0 {
		t.Fatal("unused address has history")
	}
	pay := func(w *xap.HostWallet, split bool) string {
		t.Helper()
		page, err := r.c.NativeTOutputs(ctx, w.Address(), nil, indexapi.MaxItems)
		planOK(t, err)
		if page.Next != nil || len(page.Coins) != 2 {
			t.Fatal("unexpected number of recovered inputs")
		}
		if !split {
			coin := page.Coins[0]
			route, err := sncommon.EncodeDescendD3(sncommon.DescendD3Payload{Destination: sncommon.DevXAPBTCChain,
				Kind: sncommon.DescendD3XAP, PayScript: r.f.script})
			planOK(t, err)
			if bad, err := xap.PrepareNativeDeAnchor(page.Context, coin.OutPoint, coin.Previous.Output, route, acctMaxData); !errors.Is(err, indexapi.ErrRequest) || bad != nil {
				t.Fatalf("offered a two-asset DeAnchor: %v", err)
			}
		}
		var inputs []*wire.TxIn
		previous := make(map[wire.OutPoint]txscript.NativeXAPPrevout)
		var fixed txscript.NativeXAPRegisteredAsset
		units := make(wire.TxAssets, 2)
		for _, coin := range page.Coins {
			a := coin.Previous.Output.Assets
			if !coin.Spendable || split && len(a) != 1 || !split && len(a) != 2 {
				t.Fatal("unexpected maturity or asset count on a recovered input")
			}
			for _, item := range a {
				ref := coin.Previous.Assets[item.Name]
				switch ref.Deployment.HostTxID {
				case r.id:
					if item.Name.Ticker != "gas" || split && coin.OutPoint.Hash.String() != anchor.TxID {
						t.Fatal("unexpected GAS registration")
					}
					fixed, units[0] = ref, item
				case tokenID:
					if item.Name.Ticker != ticker || split && coin.OutPoint.Hash.String() != second.TxID {
						t.Fatal("unexpected token registration")
					}
					units[1] = item
				default:
					t.Fatal("unexpected asset identity")
				}
			}
			id := coin.OutPoint
			previous[id] = coin.Previous
			inputs = append(inputs, wire.NewTxIn(&id, nil, nil))
		}
		if units[0].Name.Ticker != "gas" || units[1].Name.Ticker != ticker {
			t.Fatal("missing one of the two registered assets")
		}
		out := func(addr string, gas, tokens int64) *wire.TxOut {
			assets := units.Clone()
			assets[0].Amount.Value, assets[1].Amount.Value = acctGas(gas), big.NewInt(tokens)
			return wire.NewTxOut(0, assets, acctScript(t, addr, &btc.RegressionNetParams))
		}
		prepare := func(fee *big.Int, outputs ...*wire.TxOut) (*wire.NativeXAPFrame, error) {
			return xap.PrepareNativeTransfer(page.Context, page.Heads.Native.Height+1, inputs, outputs, previous, &fixed, fee, new(big.Int), 0, acctMaxData)
		}
		outputs := []*wire.TxOut{out(owner, 10, 50)}
		fee := int64(25)
		if split {
			fee = 35
			a, b := out(dest, 18, 20), out(dest, 17, 30)
			if bad, err := prepare(acctGas(fee), a, b, out(owner, 5, 21)); err == nil || bad != nil {
				t.Fatal("selected one more token than the registered basket")
			}
			change := out(owner, 5, 20)
			change.Assets[0].Amount.Value.Add(change.Assets[0].Amount.Value, big.NewInt(1))
			if bad, err := prepare(new(big.Int).Sub(acctGas(fee), big.NewInt(1)), a, b, change); err == nil || bad != nil {
				t.Fatal("accepted a balanced transfer one atomic GAS unit below the tariff")
			}
			outputs = []*wire.TxOut{a, b, out(owner, 5, 20)}
		}
		base, err := prepare(acctGas(fee), outputs...)
		planOK(t, err)
		signed, err := w.SignNativeXAPTransparent(base, page.Context, previous, txscript.SigHashDefault, acctMaxData)
		planOK(t, err)
		id := settleNativePayment(t, r, page, signed, fee, false)
		t.Logf("mixed T at %d: inputs=%d outputs=%d full=%d bytes miner=%d GAS", r.native.tip().Height, len(inputs), len(outputs), len(signed.FullBytes()), fee)
		return id
	}
	paid := pay(r.f.host, true)
	old := read(r, owner, nil, 1)
	if old.Next == nil || old.Total != 3 || len(old.Rows) != 1 {
		t.Fatal("two registrations and change must yield three entries")
	}
	reject(dest, old.Next)
	wallet := restore()
	received := read(r, wallet.Address(), nil, 1)
	if received.Total != 1 || len(received.Rows) != 1 || received.Rows[0].TxID != paid || received.Next != nil {
		t.Fatal("two outputs to one address must yield a single history entry")
	}
	checkNativeHoldings(t, received.Holdings, r.id, tokenID, ticker, 35, 50, true)
	returned := pay(wallet, false)
	reject(owner, old.Next)
	entry := func(row xap.NativeTEntry, id string, height uint64, inGas, outGas, inToken, outToken, fee int64) {
		t.Helper()
		if row.TxID != id || row.Block.Height != height || row.Slot == 0 || row.GasFee.Cmp(acctGas(fee)) != 0 ||
			len(row.Flows) != 2 || row.Flows[0].DeployID >= row.Flows[1].DeployID ||
			row.Registration != nil {
			t.Fatalf("wrong native statement entry at %d: %+v", height, row)
		}
		for _, flow := range row.Flows {
			name, deploy, prec, in, out := ticker, tokenID, uint8(0), big.NewInt(inToken), big.NewInt(outToken)
			if flow.DeployID == r.id {
				name, deploy, prec, in, out = "gas", r.id, acctGasPrec, acctGas(inGas), acctGas(outGas)
			}
			if flow.Ticker != name || flow.DeployID != deploy || flow.Precision != prec || flow.Inputs.Cmp(in) != 0 || flow.Outputs.Cmp(out) != 0 {
				t.Fatalf("wrong %s flows at %d: %+v", name, height, flow)
			}
		}
	}
	check := func(run *planChainRun) *xap.NativeHistoryCursor {
		t.Helper()
		liveReady(t, run.f, run.c)
		a := read(run, owner, nil, 2)
		if a.Total != 4 || len(a.Rows) != 2 || a.Next == nil {
			t.Fatal("missing first native history page")
		}
		b := read(run, owner, a.Next, 2)
		if b.Heads != a.Heads || b.Total != 4 || len(b.Rows) != 2 || b.Next != nil {
			t.Fatal("inconsistent owner history after the return")
		}
		for i, receipt := range []indexapi.PlanReceipt{anchor, second} {
			row := a.Rows[i]
			id, name, amount, scale := r.id, "gas", acctGas(75), uint8(acctGasPrec)
			if i == 1 {
				id, name, amount, scale = tokenID, ticker, big.NewInt(70), 0
			}
			if row.TxID != receipt.TxID || row.Block.Height != uint64(32+i) || row.Slot == 0 || row.GasFee.Sign() != 0 ||
				len(row.Flows) != 1 || row.Registration == nil || *row.Registration != receipt ||
				row.Flows[0].DeployID != id || row.Flows[0].Ticker != name || row.Flows[0].Precision != scale ||
				row.Flows[0].Inputs.Sign() != 0 || row.Flows[0].Outputs.Cmp(amount) != 0 {
				t.Fatalf("wrong registration for %s", name)
			}
		}
		entry(b.Rows[0], paid, 35, 75, 5, 70, 20, 35)
		entry(b.Rows[1], returned, 36, 0, 10, 0, 50, 25)
		checkNativeHoldings(t, b.Holdings, r.id, tokenID, ticker, 15, 70, true)
		fees, err := run.c.NativeMinerFees(ctx, run.native.pos.reward.EncodeAddress(), nil, 2)
		planOK(t, err)
		if fees.Heads != a.Heads || fees.Total != 2 || len(fees.Rows) != 2 || fees.Next != nil ||
			fees.Rows[0].Block != b.Rows[0].Block || fees.Rows[1].Block != b.Rows[1].Block ||
			fees.Rows[0].Gas.Cmp(b.Rows[0].GasFee) != 0 || fees.Rows[1].Gas.Cmp(b.Rows[1].GasFee) != 0 ||
			fees.Earned == nil || fees.Earned.Cmp(acctGas(60)) != 0 {
			t.Fatal("mixed T transaction fees must reach the miner once each")
		}
		gas, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		token, err := run.c.NativeTSupply(ctx, ticker)
		planOK(t, err)
		if gas.Heads != a.Heads || token.Heads != a.Heads || gas.Supply.Asset.TxID != r.id || token.Supply.Asset.TxID != tokenID ||
			gas.Inventory.Registrations.Count != 0 || gas.Inventory.Payments.Count != 2 || gas.Inventory.Payments.Amount.Cmp(acctGas(15)) != 0 ||
			gas.Inventory.Rewards.Count != 2 || gas.Inventory.Rewards.Amount.Cmp(fees.Earned) != 0 ||
			token.Inventory.Registrations.Count != 0 || token.Inventory.Payments.Count != 2 ||
			token.Inventory.Payments.Amount.Cmp(big.NewInt(70)) != 0 || token.Inventory.Rewards.Count != 0 {
			t.Fatal("mixed outputs or rewards do not reconcile with each deployment")
		}
		empty := read(run, dest, nil, 2)
		if empty.Total != 2 || empty.Heads != a.Heads || len(empty.Rows) != 2 || empty.Next != nil || len(empty.Holdings) != 0 {
			t.Fatal("fully spent wallet lost history or still holds an asset")
		}
		entry(empty.Rows[0], paid, 35, 0, 35, 0, 50, 35)
		entry(empty.Rows[1], returned, 36, 35, 0, 50, 0, 25)
		return a.Next
	}
	cursor := check(r)
	peer.native.follow(t, r.native)
	check(peer)
	r.dir = t.TempDir()
	r.reopenNative(t)
	reject(owner, cursor)
	check(r)
	t.Log("mixed T address histories recovered through empty balance, follower and cold replay; owner has 15 GAS and 70 tokens, miners received 60 GAS")
}

// Spend the original 50-token / 10-GAS output, then use the real
// change outpoint for a second single-asset exit to the same E.
func checkBasketExit(t *testing.T, r, peer *planChainRun, ticker, tokenID string) {
	t.Helper()
	ctx := t.Context()
	_, restore := offlineBTCAccount(t)
	address, err := restore().EthereumAddress()
	planOK(t, err)
	target := eth.HexToAddress(address)
	lock, err := txcore.EncodeEthereumEOACondition(accounteth.Chain, target)
	planOK(t, err)
	route, err := sncommon.EncodeDescendD3(sncommon.DescendD3Payload{Destination: sncommon.DevXAPETHChain, Kind: sncommon.DescendD3XAP, PayScript: lock})
	planOK(t, err)
	var change wire.OutPoint
	var ids [2]string
	for step, n := range []int64{30, 20} {
		page, err := r.c.NativeTOutputs(ctx, r.f.addr, nil, indexapi.MaxItems)
		planOK(t, err)
		var coin *xap.NativeTCoin
		for i := range page.Coins {
			c := &page.Coins[i]
			if step == 0 && c.Height == 36 && c.OutPoint.Index == 0 || step == 1 && c.OutPoint == change {
				coin = c
			}
		}
		if coin == nil || !coin.Spendable || len(coin.Previous.Output.Assets) != 2 {
			t.Fatal("missing spendable mixed basket or its exact return")
		}
		input := coin.Previous.Output
		base, err := xap.PrepareNativeTExit(page.Context, coin.OutPoint, input, route, ticker, big.NewInt(n), acctMaxData)
		planOK(t, err)
		prev := map[wire.OutPoint]txscript.NativeXAPPrevout{coin.OutPoint: coin.Previous}
		if step == 0 {
			tx, _, err := wire.ParseNativeXAPTransparentBase(base.BaseBytes(), page.Context, wire.TxVersion, acctMaxData)
			planOK(t, err)
			if !txscript.NativeTChange(tx) {
				t.Fatal("missing single D3 plus local change")
			}
			other, _ := offlineBTCAccount(t)
			tx.TxOut[1].PkScript = acctScript(t, other, &btc.RegressionNetParams)
			_, data, _ := tx.NativeXAPFields()
			redirected, err := wire.NewNativeXAPTransparentSpendBase(page.Context, wire.TxVersion, tx.TxIn, tx.TxOut, data, 0, acctMaxData)
			planOK(t, err)
			if bad, err := r.f.host.SignNativeXAPTransparent(redirected, page.Context, prev, txscript.SigHashDefault, acctMaxData); err == nil || bad != nil {
				t.Fatal("a local third-party payment qualified as fee-free change")
			}
		}
		full, err := r.f.host.SignNativeXAPTransparent(base, page.Context, prev, txscript.SigHashDefault, acctMaxData)
		planOK(t, err)
		ids[step] = settleNativePayment(t, r, page, full, 0, false)
		st, err := r.c.NativeTTransaction(ctx, ids[step])
		planOK(t, err)
		if len(st.Outputs) != 2 || st.Spendable(0) || !st.Spendable(1) || st.ETHAt != 516 || st.SatFee != 0 ||
			len(st.Outputs[0].Output.Assets) != 1 || st.Outputs[0].Output.Assets[0].Name.Ticker != ticker ||
			st.Outputs[0].Output.Assets[0].Amount.Value.Cmp(big.NewInt(n)) != 0 {
			t.Fatal("wrong single-asset exit or maturity")
		}
		change = wire.OutPoint{Hash: full.TxID(), Index: 1}
		back, err := r.native.node.FetchUtxoEntry(change)
		planOK(t, err)
		if back == nil || back.IsSpent() || !back.IsNativeXAPTransparent() || !bytes.Equal(back.PkScript(), r.f.script) ||
			len(back.TxAssets()) != 2-step || back.TxAssets()[0].Name.Ticker != "gas" || back.TxAssets()[0].Amount.Value.Cmp(acctGas(10)) != 0 {
			t.Fatal("local return lost its lock or unrelated GAS")
		}
	}
	check := func(run *planChainRun, due bool) {
		t.Helper()
		run.replay(t)
		hist, err := run.c.NativeTHistory(ctx, r.f.addr, nil, indexapi.MaxItems)
		planOK(t, err)
		checkNativeHoldings(t, hist.Holdings, r.id, tokenID, ticker, 15, 20, true)
		remote, err := run.c.ETHFromNative(ctx, target, nil, 2)
		planOK(t, err)
		if remote.Total != 2 || len(remote.Rows) != 2 || remote.Rows[0].TxID != ids[0] || remote.Rows[1].TxID != ids[1] ||
			!remote.Rows[0].Spent[1] || !remote.Rows[1].Spendable(1) || remote.Rows[1].Spendable(0) {
			t.Fatal("departure replay lost local spend state")
		}
		stock, err := run.c.NativeTSupply(ctx, ticker)
		planOK(t, err)
		flight := int64(50)
		if due {
			flight = 0
		}
		if stock.Supply.Native.Cmp(big.NewInt(20)) != 0 || stock.Supply.NativeInTransit.Cmp(big.NewInt(flight)) != 0 ||
			stock.Inventory.Payments.Count != 1 || stock.Inventory.Payments.Amount.Cmp(big.NewInt(20)) != 0 {
			t.Fatal("crossed quantity or spent change counted as local stock")
		}
		if due {
			h, err := run.c.ETHTHistory(ctx, target, ticker, nil, indexapi.MaxItems)
			planOK(t, err)
			if h.Next != nil || h.Balance == nil || h.Balance.Spendable.Cmp(big.NewInt(50)) != 0 || len(h.Deposits) != 2 ||
				h.Deposits[0].TxID != ids[0] || h.Deposits[0].Amount.Cmp(big.NewInt(30)) != 0 ||
				h.Deposits[1].TxID != ids[1] || h.Deposits[1].Amount.Cmp(big.NewInt(20)) != 0 {
				t.Fatal("ETH replay counted the local change as a deposit")
			}
		}
	}
	check(r, false)
	peer.native.follow(t, r.native)
	r.ethThrough(t, 516)
	check(peer, true)
	r.dir = t.TempDir()
	r.reopenNative(t)
	check(r, true)
	t.Log("two single-ticker exits from a mixed T basket, 30 + 20 tokens to ETH, 10 GAS returned intact at vout 1")
}
