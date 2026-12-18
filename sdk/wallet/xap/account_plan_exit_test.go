//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	eth "github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Move a whole, mature T registration to the same wallet's ETH account.
// No target height is provided to the signer.
func TestAccountPlanNativeExit(t *testing.T) {
	r, op, arrival := planRegisteredGas(t, 25)
	n := r.native
	n.confirm(t, r.replay(t))
	r.replay(t)
	credit, err := r.c.NativeTTransaction(t.Context(), op.Hash.String())
	planOK(t, err)
	if !credit.Spendable(0) || credit.Heads.Native != n.tip() || *credit.Registration != *arrival.Registration {
		t.Fatal("missing mature credit")
	}
	expected, err := txcore.EncodeEthereumEOACondition(accounteth.Chain, [20]byte(r.g.payer))
	planOK(t, err)
	route, err := sncommon.EncodeDescendD3(sncommon.DescendD3Payload{Destination: sncommon.DevXAPETHChain, Kind: sncommon.DescendD3XAP, PayScript: expected})
	planOK(t, err)
	native := wire.NativeXAPContext{Universe: r.x.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	base, err := xap.PrepareNativeDeAnchor(native, op, credit.Outputs[0].Output, route, acctMaxData)
	planOK(t, err)
	previous := map[wire.OutPoint]txscript.NativeXAPPrevout{op: credit.Outputs[0]}
	full, err := r.f.host.SignNativeXAPTransparent(base, native, previous, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	tx, frame, err := wire.ParseNativeXAPTransparentFull(full.FullBytes(), native, wire.TxVersion, acctMaxData)
	planOK(t, err)
	if frame.TxID() != base.TxID() || len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != op || len(tx.TxOut) != 1 || !txscript.NativeTransparentD3(tx) {
		t.Fatal("native exit changed the input or route")
	}
	lock, ok := txscript.NativeETHExportLock(envelope.Regtest, tx.TxOut[0])
	if !ok || !bytes.Equal(lock, expected) {
		t.Fatal("ETH recipient differs")
	}
	fixed := credit.Outputs[0].Assets[tx.TxOut[0].Assets[0].Name]
	sats, fee, err := txscript.CheckNativeXAPTransparentTransferBalance(tx, previous, &fixed, n.tip().Height+1)
	planOK(t, err)
	if sats != 0 || fee.Sign() != 0 || tx.TxOut[0].Assets[0].Amount.Value.Cmp(acctGas(25)) != 0 {
		t.Fatal("charged or changed native exit")
	}
	t.Logf("native %d R:0 mature, SDK signed %d B D3, 25 GAS to ETH, zero native fee", n.tip().Height, len(full.FullBytes()))
	ctx := t.Context()
	before, err := r.c.NativeTOutputs(ctx, r.f.addr, nil, 1)
	planOK(t, err)
	id := settleNativePayment(t, r, before, full, 0, false)
	if n.tip().Height != 34 {
		t.Fatalf("exit height %d", n.tip().Height)
	}
	at := uint64(129)
	check := func(run *planChainRun, left, inFlight, charged int64) {
		t.Helper()
		run.replay(t)
		found, err := run.c.ETHFromNative(ctx, r.g.payer, nil, 1)
		planOK(t, err)
		if found.Total != 1 || len(found.Rows) != 1 || found.Next != nil || found.Rows[0].ETHAt != at ||
			(found.Heads.Ethereum.Height < at) != (inFlight > 0) || !bytes.Equal(found.Rows[0].Original, full.FullBytes()) {
			t.Fatal("ETH address recovery lost the departure or changed when the balance was spent")
		}
		st, err := run.c.NativeTTransaction(ctx, id)
		planOK(t, err)
		if st.Heads != found.Heads || st.Slot != found.Rows[0].Slot || st.Block != found.Rows[0].Block {
			t.Fatal("address and original disagree on the native exit")
		}
		if st.Block != n.tip() || st.ETHAt != at || st.Registration != nil || len(st.Spent) != 1 || !st.Spent[0] || st.Spendable(0) || st.GasFee.Sign() != 0 || !bytes.Equal(st.Original, full.FullBytes()) {
			t.Fatal("wrong native departure")
		}
		for _, spent := range []wire.OutPoint{op, {Hash: full.TxID()}} {
			out, err := run.native.node.FetchUtxoEntry(spent)
			planOK(t, err)
			if out != nil && !out.IsSpent() {
				t.Fatal("departed value survived as native UTXO")
			}
		}
		h, err := run.c.NativeTHistory(ctx, r.f.addr, nil, 2)
		planOK(t, err)
		if h.Total != 2 || h.Next != nil || len(h.Rows) != 2 || h.Rows[1].TxID != id || h.Rows[1].GasFee.Sign() != 0 || len(h.Holdings) != 0 {
			t.Fatal("wrong native address replay")
		}
		stock, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if stock.Supply.Native.Sign() != 0 || stock.Supply.NativeInTransit.Cmp(acctGas(inFlight)) != 0 || stock.Supply.Bitcoin.InTransit.Sign() != 0 ||
			stock.Inventory.Rewards.Count != 0 || stock.Supply.Ethereum.PendingFees.Cmp(acctGas(charged)) != 0 ||
			stock.Supply.Ethereum.Spendable.Cmp(acctGas(25-inFlight-charged)) != 0 {
			t.Fatal("departure or destination counted twice")
		}
		hist, err := run.c.ETHTHistory(ctx, r.g.payer, "gas", nil, 2)
		planOK(t, err)
		if hist.Balance == nil || hist.Balance.Spendable.Cmp(acctGas(left)) != 0 || hist.Next != nil ||
			inFlight > 0 && len(hist.Deposits) != 0 || inFlight == 0 && (len(hist.Deposits) != 1 || hist.Deposits[0].Source != "" || hist.Deposits[0].TxID != id || hist.Deposits[0].ETHAt != at || hist.Deposits[0].Amount.Cmp(acctGas(25)) != 0) {
			t.Fatal("wrong verified ETH history for the native exit")
		}
	}
	check(r, 0, 25, 0)
	// Before arrival, the native commitment alone fixes the destination
	// height. The first ETH block containing a payment is not required.
	wrongBlock := false
	stale := planViewClient(t, r, func(p *indexapi.PlanViewPage) error {
		if p.Deposits != nil && len(p.Deposits.Receipts) == 1 {
			p.Deposits.Receipts[0].ETHAt++
			wrongBlock = true
		}
		return nil
	})
	if got, err := stale.ETHFromNative(ctx, r.g.payer, nil, 1); !wrongBlock || !errors.Is(err, indexapi.ErrChanged) ||
		len(got.Rows) != 0 || got.Next != nil {
		t.Fatalf("unverified ETH target block returned: %v", err)
	}
	calls := n.submits.Load()
	if _, err := r.c.BroadcastNativeT(ctx, full); err == nil || calls != n.submits.Load() {
		t.Fatal("SDK resubmitted the consumed UTXO")
	}
	if rows, err := n.pool.ProcessTransaction(btcutil.NewTx(tx), false, false, 0); err == nil || len(rows) != 0 || n.pool.Count() != 0 {
		t.Fatal("departure admitted twice")
	}
	r.ethThrough(t, at-1)
	funds, err := r.c.ETHTHoldings(ctx, r.g.payer, nil, 1)
	planOK(t, err)
	if len(funds.Rows) != 1 || funds.Rows[0].Incoming.Cmp(acctGas(25)) != 0 || funds.Rows[0].Spendable.Sign() != 0 {
		t.Fatal("incoming departure spent too early")
	}
	// One extra base unit must still fail the supply check.
	changed := false
	excess := planViewClient(t, r, func(p *indexapi.PlanViewPage) error {
		if p.ETHFunds != nil && len(p.ETHFunds.Rows) == 1 {
			p.ETHFunds.Rows[0].Incoming.Add(p.ETHFunds.Rows[0].Incoming, big.NewInt(1))
			changed = true
		}
		return nil
	})
	if rows, err := excess.ETHTHoldings(ctx, r.g.payer, nil, 1); !changed || !errors.Is(err, indexapi.ErrChanged) || len(rows.Rows) != 0 {
		t.Fatalf("excess incoming amount returned: %v", err)
	}
	_, restore := offlineBTCAccount(t)
	addr, err := restore().EthereumAddress()
	planOK(t, err)
	to := eth.HexToAddress(addr)
	unrelated, err := r.c.ETHFromNative(ctx, to, nil, 1)
	planOK(t, err)
	if unrelated.Total != 0 || len(unrelated.Rows) != 0 || unrelated.Next != nil {
		t.Fatal("unrelated ETH recipient inherited another account's exit")
	}
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	action := accounteth.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15), Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(10), Precision: acctGasPrec}}}
	budget := xap.EthereumFeeBudget{GasLimit: 120000, MaxPriorityFeePerGas: big.NewInt(1000000000), MaxFeePerGas: big.NewInt(5000000000), MaxFeeWei: big.NewInt(600000000000000)}
	sign := func() (*xap.SignedEthereumCarrier, error) {
		terms, err := r.c.ETHAccountFees(ctx, action, r.g.payer, to)
		planOK(t, err)
		budget.Nonce, err = indexapi.DecimalUint(terms.Nonce)
		planOK(t, err)
		return r.f.host.SignETHAccount(ctx, r.c, r.g.network, x, to, action, budget)
	}
	if signed, err := sign(); err == nil || signed != nil {
		t.Fatal("departure funded an ETH signature for block E")
	}
	r.ethThrough(t, at)
	check(r, 25, 0, 0)
	signed, err := sign()
	planOK(t, err)
	ack, err := r.c.BroadcastETHAccount(ctx, r.g.network, signed)
	planOK(t, err)
	if ack.Result != "submitted" || "0x"+ack.HostTxID != signed.HostTxID() || r.g.receipt(t, signed.HostTxID()) != at+1 {
		t.Fatal("ETH payment did not enter E+1")
	}
	peer := r.peer(t)
	peer.native.follow(t, n)
	r.dir = t.TempDir()
	r.reopenNative(t)
	for _, run := range []*planChainRun{peer, r} {
		check(run, 0, 0, 15)
		st, err := run.c.ETHTransaction(ctx, ack.HostTxID)
		planOK(t, err)
		balance, err := run.c.ETHBalance(ctx, to, "gas")
		planOK(t, err)
		if st.Event == nil || !st.Event.Result.Accepted() || st.Event.Height != at+1 || st.Event.Result.Fee.Cmp(acctGas(15)) != 0 || balance.Spendable.Cmp(acctGas(10)) != 0 {
			t.Fatal("ETH settlement changed on replay")
		}
	}
	t.Log("S=34 native exit 25 GAS, fee 0, no local UTXO, replay rejected, ETH 128 pending, 129 credited, 130 paid 10 plus 15 fee, follower and cold replay agree")
}

// The two outputs of the second withdrawal are independently spendable.
// This ETH recipient also has three combined BTC registrations. Only the
// new standalone exits should appear here, in native confirmation order.
func checkETHExitPages(t *testing.T, r, peer *planChainRun, wallet *xap.HostWallet) {
	t.Helper()
	ctx, owner := t.Context(), r.g.payer
	lock, err := txcore.EncodeEthereumEOACondition(accounteth.Chain, owner)
	planOK(t, err)
	route, err := sncommon.EncodeDescendD3(sncommon.DescendD3Payload{Destination: sncommon.DevXAPETHChain, Kind: sncommon.DescendD3XAP, PayScript: lock})
	planOK(t, err)
	var signed [2]*wire.NativeXAPFrame
	for i, amount := range []int64{25, 100} {
		funds, err := r.c.NativeTOutputs(ctx, wallet.Address(), nil, 3)
		planOK(t, err)
		for _, coin := range funds.Coins {
			if coin.Height != 42 || coin.OutPoint.Index != uint32(i) {
				continue
			}
			out := coin.Previous.Output
			if !coin.Spendable || len(out.Assets) != 1 || out.Assets[0].Name.Ticker != "gas" || out.Assets[0].Amount.Value.Cmp(acctGas(amount)) != 0 {
				t.Fatalf("wrong withdrawal output %d", i)
			}
			base, err := xap.PrepareNativeDeAnchor(funds.Context, coin.OutPoint, out, route, acctMaxData)
			planOK(t, err)
			prev := map[wire.OutPoint]txscript.NativeXAPPrevout{coin.OutPoint: coin.Previous}
			signed[i], err = wallet.SignNativeXAPTransparent(base, funds.Context, prev, txscript.SigHashDefault, acctMaxData)
			planOK(t, err)
			break
		}
		if signed[i] == nil {
			t.Fatalf("missing withdrawal output %d at S42", i)
		}
		settleNativePayment(t, r, funds, signed[i], 0, false)
	}
	check := func(run *planChainRun) *xap.ETHExitCursor {
		t.Helper()
		run.replay(t)
		first, err := run.c.ETHFromNative(ctx, owner, nil, 1)
		planOK(t, err)
		if first.Total != 2 || len(first.Rows) != 1 || first.Next == nil || first.Heads.Ethereum.Height != 388 {
			t.Fatal("combined registrations or missing native exits in ETH address history")
		}
		last, err := run.c.ETHFromNative(ctx, owner, first.Next, 1)
		planOK(t, err)
		if last.Heads != first.Heads || last.Total != 2 || len(last.Rows) != 1 || last.Next != nil {
			t.Fatal("lost native exit on ETH continuation")
		}
		for i, row := range []*xap.NativeTStatus{first.Rows[0], last.Rows[0]} {
			if row.Block.Height != 43+uint64(i) || row.ETHAt != 516 || row.BTCAt != 0 || row.Spendable(0) ||
				!bytes.Equal(row.Original, signed[i].FullBytes()) {
				t.Fatal("changed native exit order, target or signed original")
			}
		}
		stock, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if stock.Heads != first.Heads || stock.Supply.Native.Cmp(acctGas(120)) != 0 ||
			stock.Supply.NativeInTransit.Cmp(acctGas(125)) != 0 || stock.Supply.Ethereum.Withdrawn.Cmp(acctGas(145)) != 0 {
			t.Fatal("spent payout was counted as both native and in transit, or changed the paid fees")
		}
		return first.Next
	}
	cursor := check(r)
	reject := func(who [20]byte) {
		t.Helper()
		page, err := r.c.ETHFromNative(ctx, who, cursor, 1)
		if !errors.Is(err, indexapi.ErrChanged) || len(page.Rows) != 0 || page.Next != nil {
			t.Fatalf("stale ETH receipt continuation was accepted: %v", err)
		}
	}
	other := owner
	other[0] ^= 1
	reject(other)
	peer.native.follow(t, r.native)
	check(peer)
	r.reopenNative(t)
	r.replay(t)
	reject(owner)
	check(r)
	t.Log("S43/S44 returned 25 and 100 GAS to ETH at E=516, two pages distinct from BTC receipts, 120 native and 125 in transit")
}
