//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	btc "github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/indexer"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

// The second signer starts with only its restored HD account and the
// public Indexer. Never supply a previous transaction ID to discovery.
func TestAccountPlanNativeFunds(t *testing.T) {
	owner, importOwner := offlineBTCAccount(t)
	r, op, source := planGasTo(t, 65, owner)
	n, ctx := r.native, t.Context()
	addr, restore := offlineBTCAccount(t)
	if owner == r.f.host.Address() {
		t.Fatal("expected an independent native recipient")
	}
	read := func(run *planChainRun, address string, after *xap.NativeTCursor) xap.NativeTPage {
		t.Helper()
		page, err := run.c.NativeTOutputs(ctx, address, after, 1)
		planOK(t, err)
		if page.Heads.Native != run.native.tip() || len(page.Coins) != min(1, page.Total) {
			t.Fatal("wrong native funding page")
		}
		return page
	}
	checkCoin := func(p xap.NativeTPage, q int64, height uint64, spendable bool) {
		t.Helper()
		if len(p.Coins) != 1 {
			t.Fatalf("expected one recovered output, got %d", len(p.Coins))
		}
		coin := p.Coins[0]
		a := coin.Previous.Output.Assets
		if coin.Height != height || coin.Spendable != spendable || len(a) != 1 || a[0].Name.Ticker != "gas" ||
			a[0].Amount.Value.Cmp(acctGas(q)) != 0 || coin.Previous.Assets[a[0].Name].Deployment.HostTxID != r.id {
			t.Fatalf("recovered output differs from %d GAS at %d", q, height)
		}
	}
	rejectCursor := func(address string, cursor *xap.NativeTCursor) {
		t.Helper()
		page, err := r.c.NativeTOutputs(ctx, address, cursor, 1)
		if !errors.Is(err, indexapi.ErrChanged) || page.Next != nil || len(page.Coins) != 0 {
			t.Fatalf("accepted stale or foreign native cursor: %v", err)
		}
	}
	pay := func(w *xap.HostWallet, p xap.NativeTPage, coins []xap.NativeTCoin, to string, fee int64, amounts ...int64) string {
		t.Helper()
		signed := signPlanGas(t, w, p, coins, to, fee, amounts...)
		return settleNativePayment(t, r, p, signed, fee, len(coins) > 1)
	}
	first := read(r, owner, nil)
	unrelated, err := r.c.NativeTDeposits(ctx, r.f.addr, nil, 1)
	planOK(t, err)
	if unrelated.Heads != first.Heads || unrelated.Total != 0 || len(unrelated.Rows) != 0 || unrelated.Next != nil {
		t.Fatal("payer was also credited with the independent recipient's deposit")
	}
	checkCoin(first, 65, 32, false)
	if first.Total != 1 || first.Coins[0].OutPoint != op || read(r, addr, nil).Total != 0 {
		t.Fatal("registration discovery used a different owner")
	}
	r.reopenNative(t)
	checkCoin(read(r, owner, nil), 65, 32, false)
	n.confirm(t, r.replay(t))
	r.replay(t)
	ready := read(r, owner, nil)
	checkCoin(ready, 65, 32, true)
	paid := pay(importOwner(), ready, ready.Coins, addr, 20, 20, 25)
	if read(r, owner, nil).Total != 0 {
		t.Fatal("spent registration remained in the address view")
	}
	old := read(r, addr, nil)
	checkCoin(old, 20, 34, true)
	if old.Total != 2 || old.Next == nil {
		t.Fatal("two receipts did not produce a cursor")
	}
	rejectCursor(owner, old.Next)
	r.dir = t.TempDir()
	r.reopenNative(t)
	rejectCursor(addr, old.Next)
	current := read(r, addr, nil)
	if current.Next == nil || current.Heads.Native != old.Heads.Native {
		t.Fatal("cold replay changed the native tip or lost an output")
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	rejectCursor(addr, current.Next)
	fresh := restore()
	a := read(r, fresh.Address(), nil)
	if a.Total != 2 || a.Next == nil {
		t.Fatal("restored wallet did not find both receipts")
	}
	b := read(r, fresh.Address(), a.Next)
	checkCoin(a, 20, 34, true)
	checkCoin(b, 25, 34, true)
	left, right := a.Coins[0], b.Coins[0]
	if a.Heads != b.Heads || b.Next != nil || b.Total != 2 || left.OutPoint.Hash != right.OutPoint.Hash ||
		left.OutPoint.Hash.String() != paid || left.OutPoint.Index != 0 || right.OutPoint.Index != 1 {
		t.Fatal("lost native txid:vout identity across the restored pages")
	}
	returned := pay(fresh, a, []xap.NativeTCoin{left, right}, owner, 25, 20)
	miner := n.pos.reward.EncodeAddress()
	check := func(run *planChainRun) *xap.NativeMinerCursor {
		t.Helper()
		s := liveReady(t, run.f, run.c)
		back := read(run, owner, nil)
		receipts, err := run.c.NativeTDeposits(ctx, owner, nil, 1)
		planOK(t, err)
		if receipts.Heads != back.Heads || receipts.Total != 1 || len(receipts.Rows) != 1 || receipts.Next != nil ||
			receipts.Rows[0].Registration == nil || *receipts.Rows[0].Registration != *source.Registration ||
			receipts.Rows[0].Native == nil || !receipts.Rows[0].Native.Spent[0] || receipts.Rows[0].Native.Spendable(0) {
			t.Fatal("address scan lost the delivery or restored an already spent registration")
		}
		checkCoin(back, 20, 36, true)
		if back.Total != 1 || back.Coins[0].OutPoint.Hash.String() != returned || read(run, addr, nil).Total != 0 || s.Fees.Cmp(acctGas(firstBTCCut)) != 0 {
			t.Fatal("wrong recovered balance or repeated BTC fee")
		}
		supply, h, err := run.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if h != back.Heads || supply.Native.Cmp(acctGas(65)) != 0 || supply.Bitcoin.InTransit.Sign() != 0 {
			t.Fatal("wrong native supply after re-spend")
		}
		held, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if held.Heads != h || held.Supply.Native.Cmp(supply.Native) != 0 || held.Inventory.Registrations.Count != 0 ||
			held.Inventory.Payments.Count != 1 || held.Inventory.Payments.Amount.Cmp(acctGas(20)) != 0 ||
			held.Inventory.Rewards.Count != 2 || held.Inventory.Rewards.Amount.Cmp(acctGas(45)) != 0 {
			t.Fatal("spent registration or split output counted in the recovered native supply")
		}
		first, err := run.c.TrackNativeT(ctx, paid)
		planOK(t, err)
		if first.Heads != h || first.State != "mined" || first.Confirmations != 3 || first.Confirmed == nil ||
			len(first.Confirmed.Spent) != 2 || !first.Confirmed.Spent[0] || !first.Confirmed.Spent[1] ||
			first.Confirmed.GasFee.Cmp(acctGas(20)) != 0 {
			t.Fatal("spent native outputs lost their confirmed payment or depth")
		}
		income, err := run.c.NativeMinerFees(ctx, miner, nil, 1)
		planOK(t, err)
		if income.Heads != h || income.DeployID != r.id || income.Precision != acctGasPrec ||
			income.Total != 2 || len(income.Rows) != 1 || income.Next == nil || income.Earned != nil {
			t.Fatal("expected two mining receipts on separate pages")
		}
		tail, err := run.c.NativeMinerFees(ctx, miner, income.Next, 1)
		planOK(t, err)
		if tail.Heads != h || tail.DeployID != r.id || tail.Precision != acctGasPrec ||
			tail.Total != 2 || len(tail.Rows) != 1 || tail.Next != nil || tail.Earned == nil || tail.Earned.Cmp(acctGas(45)) != 0 ||
			new(big.Int).Add(tail.Earned, back.Coins[0].Previous.Output.Assets[0].Amount.Value).Cmp(supply.Native) != 0 {
			t.Fatal("65 GAS must equal the recovered payouts of 20 and 25 plus the returned 20")
		}
		for i, fee := range []xap.NativeMinerFee{income.Rows[0], tail.Rows[0]} {
			height := int32(34 + 2*i)
			block, err := run.native.node.BlockByHeight(height)
			planOK(t, err)
			tx := block.MsgBlock().Transactions[0]
			if fee.Block.Height != uint64(height) || fee.Block.Hash != *block.Hash() ||
				fee.OutPoint != (wire.OutPoint{Hash: tx.TxHash()}) || fee.Gas.Cmp(acctGas(int64(20+5*i))) != 0 ||
				len(tx.TxOut[0].Assets) != 1 || fee.Gas.Cmp(tx.TxOut[0].Assets[0].Amount.Value) != 0 {
				t.Fatalf("miner receipt differs from block %d", height)
			}
		}
		return income.Next
	}
	rejectMiner := func(client *xap.IndexClient, address string, cursor *xap.NativeMinerCursor) {
		t.Helper()
		p, err := client.NativeMinerFees(ctx, address, cursor, 1)
		if !errors.Is(err, indexapi.ErrChanged) || len(p.Rows) != 0 || p.Total != 0 || p.Next != nil || p.Earned != nil {
			t.Fatalf("inconsistent miner page exposed income: %v", err)
		}
	}
	cursor := check(r)
	rejectMiner(r.c, owner, cursor)
	// Force a page boundary after the first reward. The wallet must
	// finish the prefix even when the requested result page is full.
	cut, lost := false, false
	broken := planViewClient(t, r, func(p *indexapi.PlanViewPage) error {
		for i, frame := range p.Frames {
			switch frame.Height {
			case 34:
				p.Frames, p.Proofs = p.Frames[:i+1], p.Proofs[:i+1]
				cut = true
				return nil
			case 36:
				p.Proofs[i].Coinbase = nil
				lost = true
			}
		}
		return nil
	})
	rejectMiner(broken, miner, nil)
	if !cut || !lost {
		t.Fatal("expected both the first reward and the incomplete final proof")
	}
	peer := r.peer(t)
	peer.native.follow(t, n)
	check(peer)
	r.dir = t.TempDir()
	r.reopenNative(t)
	rejectMiner(r.c, miner, cursor)
	cursor = check(r)
	t.Log("65 GAS into 20 + 25, miner 20; HD restore via two pages, merged and returned 20, miner 25; 45 GAS recovered from both coinbases; stale cursors and partial proof refused; follower and cold replay agree")
	checkNativeSourceFork(t, r, peer, *source.Registration, owner, func(run *planChainRun) {
		if run == r {
			rejectMiner(run.c, miner, cursor)
		}
		check(run)
	})
}

func signPlanGas(t *testing.T, w *xap.HostWallet, p xap.NativeTPage, coins []xap.NativeTCoin,
	to string, fee int64, amounts ...int64) *wire.NativeXAPFrame {
	t.Helper()
	previous := make(map[wire.OutPoint]txscript.NativeXAPPrevout)
	var inputs []*wire.TxIn
	for _, coin := range coins {
		if !coin.Spendable {
			t.Fatal("selected immature output")
		}
		id := coin.OutPoint
		previous[id] = coin.Previous
		inputs = append(inputs, wire.NewTxIn(&id, nil, nil))
	}
	var outputs []*wire.TxOut
	script := acctScript(t, to, &btc.RegressionNetParams)
	for _, v := range amounts {
		assets := coins[0].Previous.Output.Assets.Clone()
		assets[0].Amount.Value = acctGas(v)
		outputs = append(outputs, wire.NewTxOut(0, assets, script))
	}
	fixed := coins[0].Previous.Assets[outputs[0].Assets[0].Name]
	base, err := xap.PrepareNativeTransfer(p.Context, p.Heads.Native.Height+1, inputs, outputs, previous, &fixed, acctGas(fee), new(big.Int), 0, acctMaxData)
	planOK(t, err)
	signed, err := w.SignNativeXAPTransparent(base, p.Context, previous, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	return signed
}

func settleNativePayment(t *testing.T, r *planChainRun, p xap.NativeTPage, signed *wire.NativeXAPFrame, fee int64, lose bool) string {
	t.Helper()
	n, ctx := r.native, t.Context()
	var err error
	before := n.submits.Load()
	var ack indexapi.BroadcastResponse
	if !lose {
		ack, err = r.c.BroadcastNativeT(ctx, signed)
		planOK(t, err)
	} else {
		// Only the reply to the restored wallet is lost. Observe the
		// actual node response separately and look up the local TxID.
		client := losePlanReply(t, r, &ack)
		unknown, err := client.BroadcastNativeT(ctx, signed)
		if !errors.Is(err, xap.ErrBroadcastUnknown) || unknown.HostTxID != signed.TxID().String() ||
			unknown.Result != "unknown" || ack.Validate(unknown.HostQuery) != nil {
			t.Fatalf("lost native reply: wallet=%s node=%s err=%v", unknown.Result, ack.Result, err)
		}
		found, err := client.TrackNativeT(ctx, unknown.HostTxID)
		planOK(t, err)
		if found.State != "pending" || found.Heads != p.Heads || found.Confirmed != nil || found.ProposedFee == nil ||
			found.ProposedFee.Cmp(acctGas(fee)) != 0 || !bytes.Equal(found.Pending, signed.FullBytes()) {
			t.Fatal("lost reply did not resolve to the two-input native payment")
		}
		t.Log("lost the merged payment reply, found the original and its proposed fee by local TxID")
	}
	return confirmPlanPayment(t, r, p, signed, fee, before, ack)
}

type planSignedPayment interface {
	TxID() chainhash.Hash
	WitnessID() chainhash.Hash
	FullBytes() []byte
}

func confirmPlanPayment(t *testing.T, r *planChainRun, p xap.NativeTPage, signed planSignedPayment, fee int64, before uint64, ack indexapi.BroadcastResponse) string {
	t.Helper()
	ctx, n := t.Context(), r.native
	tracked, err := r.c.TrackNativeT(ctx, signed.TxID().String())
	planOK(t, err)
	if tracked.Heads != p.Heads || tracked.State != "pending" || tracked.ProposedFee == nil || tracked.ProposedFee.Cmp(acctGas(fee)) != 0 || !bytes.Equal(tracked.Pending, signed.FullBytes()) {
		t.Fatal("pending original or proposed fee changed")
	}
	pending := n.pool.TxDescs()
	if len(pending) != 1 || n.submits.Load() != before+1 || ack.Result != "submitted" || ack.HostTxID != signed.TxID().String() ||
		*pending[0].Tx.Hash() != signed.TxID() || *pending[0].Tx.WitnessHash() != signed.WitnessID() {
		t.Fatal("recovered inputs were not submitted exactly once")
	}
	tip := r.replay(t)
	block := n.templates(t, n.pool)(pending[0].Tx.MsgTx())
	reward := block.Transactions[0].TxOut[0].Assets
	if fee == 0 && len(reward) != 0 || fee != 0 && (len(reward) != 1 || reward[0].Name.Ticker != "gas" || reward[0].Amount.Value.Cmp(acctGas(fee)) != 0) {
		t.Fatal("wrong recovered payment fee")
	}
	n.accept(t, tip, block)
	n.pool.RemoveTransaction(pending[0].Tx, false)
	liveReady(t, r.f, r.c)
	receipt, err := r.c.NativeTTransaction(ctx, signed.TxID().String())
	planOK(t, err)
	if n.submits.Load() != before+1 || receipt.Block != n.tip() || receipt.GasFee.Cmp(acctGas(fee)) != 0 || !bytes.Equal(receipt.Original, signed.FullBytes()) {
		t.Fatal("recovered payment changed after mining")
	}
	return signed.TxID().String()
}

// Both replacements are within D. The second would remove the debit
// supporting an already registered output and two confirmed payments.
func checkNativeSourceFork(t *testing.T, r, peer *planChainRun, receipt indexapi.PlanReceipt, owner string, check func(*planChainRun)) {
	t.Helper()
	ctx, f := t.Context(), r.f
	before := acctReady(t, f, r.c, 122).Head
	var origin, child, dest string
	f.node.call(t, ctx, "", "getblockhash", []any{116}, &origin)
	f.node.call(t, ctx, "", "getblockhash", []any{117}, &child)
	f.node.call(t, ctx, "/wallet/xap-funder", "getnewaddress", []any{"", "bech32m"}, &dest)
	f.node.call(t, ctx, "", "invalidateblock", []any{child}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{dest, []string{}}, nil)
	short := acctReady(t, f, r.c, 117).Head
	if short.Hash == child {
		t.Fatal("expected a distinct successor of the BTC debit")
	}
	for _, run := range []*planChainRun{r, peer} {
		if acctReady(t, f, run.c, 117).Head != short {
			t.Fatal("different successor branches")
		}
		src, err := run.c.BTCExport(ctx, receipt.Source)
		planOK(t, err)
		if src.Event.Block.Hash != origin || len(src.Receipts) != 1 || src.Receipts[0] != receipt {
			t.Fatal("a shorter BTC branch changed the confirmed native registration")
		}
		check(run)
	}
	t.Log("six old BTC successors replaced; at BTC 117 both nodes retained the receipt and the two native payments")

	f.node.call(t, ctx, "", "invalidateblock", []any{origin}, nil)
	// Explicitly mine an empty 116. The detached source remains pending.
	f.node.call(t, ctx, "", "generateblock", []any{dest, []string{}}, nil)
	if !f.node.inMempool(t, ctx, receipt.Source) {
		t.Fatal("detached registration source missing from Core's pool")
	}
	wait, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	for _, run := range []*planChainRun{r, peer} {
		for {
			status, err := run.c.AccountStatus(wait)
			planOK(t, err)
			if !status.Ready && status.Reason == "reorg_exceeds_limit" && status.Head == short && status.Fees == nil {
				break
			}
			if status.Ready || status.Reason != "indexing_or_reorganizing" || wait.Err() != nil {
				t.Fatalf("registered source removed: head=%v ready=%v reason=%s", status.Head, status.Ready, status.Reason)
			}
			time.Sleep(100 * time.Millisecond)
		}
		page, err := run.c.NativeTOutputs(ctx, owner, nil, 1)
		if !errors.Is(err, indexapi.ErrNotReady) || len(page.Coins) != 0 || page.Next != nil {
			t.Fatalf("removed source exposed a spendable balance: %v", err)
		}
		history, err := run.c.NativeTHistory(ctx, owner, nil, 1)
		if !errors.Is(err, indexapi.ErrNotReady) || len(history.Rows) != 0 || history.Next != nil || history.Holdings != nil {
			t.Fatalf("removed source exposed a native statement: %v", err)
		}
		held, err := run.c.NativeTSupply(ctx, "gas")
		if !errors.Is(err, indexapi.ErrNotReady) || held.Supply.Native != nil || held.Inventory.Rewards.Amount != nil {
			t.Fatalf("removed source exposed a native supply breakdown: %v", err)
		}
		income, err := run.c.NativeMinerFees(ctx, run.native.pos.reward.EncodeAddress(), nil, 1)
		if !errors.Is(err, indexapi.ErrNotReady) || len(income.Rows) != 0 || income.Next != nil || income.Earned != nil {
			t.Fatalf("removed source exposed miner income: %v", err)
		}
		items, err := run.c.NativeTDeposits(ctx, owner, nil, 1)
		if !errors.Is(err, indexapi.ErrNotReady) || len(items.Rows) != 0 || items.Next != nil {
			t.Fatalf("removed source exposed a deposit: %v", err)
		}
		if _, err := run.native.ready(); !errors.Is(err, chainview.ErrNotReady) {
			t.Fatalf("removed source still allowed a native proposal: %v", err)
		}
	}
	t.Log("next replacement removed BTC 116 with only two old blocks; both nodes stopped publication and block preparation")

	// The registration block observed BTC 122. Moving the same original
	// to 117 is too late even if today's host subsequently reaches 123.
	halt := peer.stoppedPlan(t, 2, 0)
	if halt.Member != receipt.TxID || halt.Conflict != receipt.Native {
		t.Fatal("missing the conflicting native registration")
	}
	reject := func(s *indexer.PlanAccounts) {
		t.Helper()
		if _, err := s.ReviewRecovery(ctx); !errors.Is(err, state.ErrRecoveryBoundary) {
			t.Fatalf("accepted registration without its original maturity: %v", err)
		}
		next, err := s.InspectRecovery()
		planOK(t, err)
		if next.Active != halt.Active || next.LastBTC != halt.LastBTC || !next.Manual ||
			next.Phase != state.PlanStopped || next.Member != receipt.TxID || next.Conflict != receipt.Native {
			t.Fatal("review of a conflicting registration lost the stop")
		}
	}
	peer.offlinePlan(t, reject)
	var empty string
	f.node.call(t, ctx, "", "getbestblockhash", nil, &empty)
	f.node.call(t, ctx, "", "generateblock", []any{dest, []string{receipt.Source}}, nil)
	acctBlocks(t, f, 6)
	if f.node.tip(t, ctx) != 123 {
		t.Fatal("late source not reconfirmed at 117 with six successors")
	}
	peer.offlinePlan(t, reject)
	f.node.call(t, ctx, "", "invalidateblock", []any{empty}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{dest, []string{receipt.Source}}, nil)
	var sameHeight string
	f.node.call(t, ctx, "", "getbestblockhash", nil, &sameHeight)
	if sameHeight == origin || f.node.tip(t, ctx) != 116 {
		t.Fatal("expected a different BTC block for on-time reconfirmation")
	}
	acctBlocks(t, f, 6)
	peer.confirmPlan(t, halt)
	check(peer)
	src, err := peer.c.BTCExport(ctx, receipt.Source)
	planOK(t, err)
	if src.Event.Block.Hash != sameHeight || len(src.Receipts) != 1 || src.Receipts[0] != receipt {
		t.Fatal("manual review lost the same source or repeated registration")
	}
	peer.stop()
	t.Log("mempool only and 117+6 refused for T=122, 116+6 accepted with both native payments and one source fee")
	// Restore the original BTC branch for the other independent node.
	f.node.call(t, ctx, "", "invalidateblock", []any{sameHeight}, nil)
	f.node.call(t, ctx, "", "reconsiderblock", []any{origin}, nil)
	f.node.call(t, ctx, "", "reconsiderblock", []any{child}, nil)
	var head string
	f.node.call(t, ctx, "", "getbestblockhash", nil, &head)
	if head != before.Hash {
		t.Fatal("could not restore the authenticated BTC branch")
	}
	stopped, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	if stopped.Ready || stopped.Reason != "reorg_exceeds_limit" {
		t.Fatal("a stopped view automatically resumed after restoring Core")
	}
	r.confirmPlan(t, r.stoppedPlan(t, 2, 0))
	check(r)
	t.Log("manual confirmation on the restored BTC branch recovered the same balances and fees")
}
