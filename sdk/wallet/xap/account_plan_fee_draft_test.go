//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math/big"
	"testing"
	"time"

	btc "github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// BTC 116 has one T debit, one foreign T receipt and no other paid activity.
const firstBTCCut = 10 + 5 + wantCrossFee

// Start with the first interval on a fresh local pool, then follow and
// recover both the spent output and the paid-through position.
func TestAccountPlanFeeDraft(t *testing.T) {
	r, peer, first := paidBTCInterval(t)
	checkNextBTCCut(t, r, peer, first)
}

func paidBTCInterval(t *testing.T) (*planChainRun, *planChainRun, indexapi.TransactionBlock) {
	t.Helper()
	r, op, credit := planRegisteredGas(t, 25)
	n := r.native
	n.confirm(t, r.replay(t))
	r.replay(t)
	pool, err := r.c.FeePoolAt(t.Context(), r.x.Chain, n.tip())
	planOK(t, err)
	if pool.Native.Height != 33 || pool.Chain != r.x.Chain || pool.Start != 102 || pool.Tip != 122 ||
		pool.Through == nil || pool.Through.Height != 116 || pool.Mature.Cmp(acctGas(firstBTCCut)) != 0 || pool.Pending.Sign() != 0 {
		t.Fatal("BTC gross fees differ at the mature cutoff")
	}
	peer := r.peer(t)
	settleFeeCut(t, r, peer, r.f.host, op, pool, firstBTCCut)
	src, err := r.c.BTCTransaction(t.Context(), credit.Registration.Source)
	planOK(t, err)
	r.spend = acctSpend{prev: src.Host.Original, vout: 0}
	return r, peer, *pool.Through
}

// Reuse the paid ETH transfer, issuance, transfer and burn on the export
// chain. Both native observations are queried against the same ETH head.
func checkETHFeeDraft(t *testing.T, r, peer *planChainRun, early chainview.Point, reg *xap.SignedBTCAccount, wallet *xap.HostWallet) {
	t.Helper()
	ctx, n := t.Context(), r.native
	if early.Height != 34 || n.tip().Height != 36 {
		t.Fatal("expected native observations before and after the ETH activity")
	}
	var last indexapi.TransactionBlock
	for _, c := range []*xap.IndexClient{r.c, peer.c} {
		past, err := c.FeePoolAt(ctx, accounteth.Chain, early)
		planOK(t, err)
		pool, err := c.FeePoolAt(ctx, accounteth.Chain, n.tip())
		planOK(t, err)
		if past.Native != early || past.Heads != pool.Heads || past.Heads.Ethereum.Height != 260 ||
			past.Start != 1 || past.Tip != 1 || past.Through != nil || past.Mature.Sign() != 0 ||
			past.Collected.Cmp(acctGas(145)) != 0 || past.Pending.Cmp(past.Collected) != 0 {
			t.Fatalf("old ETH observation used live maturity: %+v", past)
		}
		if pool.Native != n.tip() || pool.Heads.Native != n.tip() || pool.Start != 1 || pool.Tip != 260 ||
			pool.Through == nil || pool.Through.Height != 132 || pool.Collected.Cmp(past.Collected) != 0 ||
			pool.Mature.Cmp(acctGas(120)) != 0 || pool.Pending.Cmp(acctGas(25)) != 0 ||
			last.Hash != "" && last != *pool.Through {
			t.Fatalf("ETH fee cutoff differs on replay: %+v", pool)
		}
		last = *pool.Through
		cut := indexapi.ExternalCut{Chain: accounteth.Chain, Native: n.tip(), Block: indexapi.TransactionBlock{Height: 130}}
		at, err := c.ExternalPosition(ctx, cut)
		planOK(t, err)
		if at.Heads != pool.Heads || !at.Mature || at.BlockFees.Cmp(acctGas(15)) != 0 || at.Collected.Cmp(at.BlockFees) != 0 {
			t.Fatal("the unpaid ETH action or the first paid transfer changed gross fees")
		}
		cut.Block = at.Block
		first, err := c.MatureFeeRange(ctx, cut, nil)
		planOK(t, err)
		cut.Block = last
		tail, err := c.MatureFeeRange(ctx, cut, &at.Block)
		planOK(t, err)
		if first.Heads != pool.Heads || tail.Heads != pool.Heads || first.From != 1 || first.Cut.Block != at.Block ||
			tail.From != 131 || tail.Cut != cut || first.Total.Cmp(acctGas(15)) != 0 || tail.Total.Cmp(acctGas(105)) != 0 ||
			new(big.Int).Add(first.Total, tail.Total).Cmp(pool.Mature) != 0 {
			t.Fatal("non-overlapping ETH gross intervals do not reconcile")
		}
		cut.Native = early
		if part, err := c.MatureFeeRange(ctx, cut, nil); !errors.Is(err, indexapi.ErrNotReady) || part.Total != nil {
			t.Fatalf("immature ETH cutoff supplied a payout: %v", err)
		}
	}
	t.Log("ETH head 260, S=34 observed 1, S=36 observed 260: mature gross 0 -> 120 (15 + 105), pending 145 -> 25")

	// The mixed native change contains other assets. Fund the fixture
	// owner with a separate GAS-only UTXO through the usual BTC route.
	address := wallet.Address()
	r.spend = acctChange(t, r.f, reg)
	item := payPlanItem(t, r, 139, false, address, []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(25)}})
	n.confirm(t, r.replay(t))
	arrival := claimAt(t, r, item, address, 38)
	n.confirm(t, r.replay(t))
	peer.native.follow(t, n)
	r.dir = t.TempDir()
	r.reopenNative(t)
	op := wire.OutPoint{Hash: arrival.TxHash(), Index: 0}
	for _, run := range []*planChainRun{peer, r} {
		run.replay(t)
		checkPlanAnchorState(t, run.c, arrival, "mined", 38)
		stock, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if stock.Heads.Native != n.tip() || stock.Supply.Native.Cmp(acctGas(100)) != 0 ||
			stock.Inventory.Registrations.Count != 1 || stock.Inventory.Registrations.Amount.Cmp(acctGas(25)) != 0 ||
			stock.Inventory.Payments.Count != 2 || stock.Inventory.Payments.Amount.Cmp(acctGas(15)) != 0 ||
			stock.Inventory.Rewards.Count != 2 || stock.Inventory.Rewards.Amount.Cmp(acctGas(60)) != 0 {
			t.Fatal("registration, payments and miner outputs must reconcile before any withdrawal")
		}
		pool, err := run.c.FeePoolAt(ctx, accounteth.Chain, n.tip())
		planOK(t, err)
		if pool.Native.Height != 39 || pool.Chain != accounteth.Chain || pool.Start != 1 || pool.Tip != 260 ||
			pool.Through == nil || *pool.Through != last || pool.Mature.Cmp(acctGas(120)) != 0 || pool.Pending.Cmp(acctGas(25)) != 0 {
			t.Fatal("funding or replay changed the ETH fee interval")
		}
		if run == r {
			settleFeeCut(t, r, peer, wallet, op, pool, 120)
		}
	}

	// The existing ETH 259 transfer and 260 burn contribute 15 and
	// 10. Advancing Geth alone must not advance the native observation.
	r.ethThrough(t, 388)
	r.replay(t)
	old, err := r.c.FeePoolAt(ctx, accounteth.Chain, n.tip())
	planOK(t, err)
	if old.Tip != 260 || old.Heads.Ethereum.Height != 388 || old.Through == nil || *old.Through != last ||
		old.PaidThrough == nil || *old.PaidThrough != last || old.Mature.Sign() != 0 ||
		old.Pending.Cmp(acctGas(25)) != 0 || old.Withdrawn.Cmp(acctGas(120)) != 0 {
		t.Fatal("host advance changed the prior native fee observation")
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	next, err := r.c.FeePoolAt(ctx, accounteth.Chain, n.tip())
	planOK(t, err)
	if next.Tip != 388 || next.Through == nil || next.Through.Height != 260 || next.PaidThrough == nil ||
		*next.PaidThrough != last || next.Mature.Cmp(acctGas(25)) != 0 || next.Pending.Sign() != 0 ||
		next.Withdrawn.Cmp(acctGas(120)) != 0 || next.Collected.Cmp(acctGas(145)) != 0 {
		t.Fatal("ETH fee interval overlapped the first withdrawal")
	}
	settleNextCut(t, r, peer, wallet, next)
	checkETHExitPages(t, r, peer, wallet)
}

func settleFeeCut(t *testing.T, r, peer *planChainRun, wallet *xap.HostWallet, op wire.OutPoint, pool xap.ObservedFees, want int64) {
	t.Helper()
	ctx, c, n := t.Context(), r.c, r.native
	script := acctScript(t, wallet.Address(), &btc.RegressionNetParams)
	owner := sha256.Sum256(script)
	before, count := n.tip(), n.submits.Load()
	if pool.PoolOwner != indexapi.Hex(owner) || pool.PaidThrough != nil || pool.Withdrawn.Sign() != 0 {
		t.Fatal("unverified pool owner or progress")
	}
	initial, err := c.NativeTSupply(ctx, "gas")
	planOK(t, err)
	page, err := c.NativeTOutputs(ctx, wallet.Address(), nil, 1)
	planOK(t, err)
	if page.Heads.Native != before || pool.Native != before || pool.Heads != page.Heads || page.Total != 1 || len(page.Coins) != 1 ||
		page.Coins[0].OutPoint != op || !page.Coins[0].Spendable {
		t.Fatal("expected the first mature 25 GAS registration")
	}
	cut := indexapi.ExternalCut{Chain: pool.Chain, Native: before, Block: *pool.Through}
	gross, err := c.MatureFeeRange(ctx, cut, nil)
	planOK(t, err)
	if gross.Heads != page.Heads || gross.From != pool.Start || gross.Cut != cut ||
		gross.Total.Cmp(pool.Mature) != 0 || gross.Total.Cmp(acctGas(want)) != 0 {
		t.Fatal("the first fee interval disagrees with the observed pool")
	}
	hash, err := indexapi.ParseID(cut.Block.Hash)
	planOK(t, err)
	prev := page.Coins[0].Previous
	previous := map[wire.OutPoint]txscript.NativeXAPPrevout{op: prev}
	if len(prev.Output.Assets) != 1 || prev.Output.Assets[0].Amount.Value.Cmp(acctGas(25)) != 0 {
		t.Fatal("wrong withdrawal funding")
	}
	fixed := prev.Assets[prev.Output.Assets[0].Name]
	if fixed.Deployment.HostTxID != r.id || fixed.Precision != acctGasPrec {
		t.Fatal("withdrawal funding used a different GAS deployment")
	}
	output := func(units *big.Int) *wire.TxOut {
		assets := prev.Output.Assets.Clone()
		assets[0].Amount.Value = new(big.Int).Set(units)
		return wire.NewTxOut(0, assets, script)
	}
	w := xwire.Withdraw{Chain: cut.Chain, Height: cut.Block.Height, Hash: hash, Fee: acctGas(20)}
	change := new(big.Int).Sub(prev.Output.Assets[0].Amount.Value, w.Fee)
	base, err := xap.PrepareNativeWithdraw(page.Context, before.Height+1,
		[]*wire.TxIn{wire.NewTxIn(&op, nil, nil)}, []*wire.TxOut{output(gross.Total), output(change)},
		previous, &fixed, w, owner, gross.Total, acctMaxData)
	planOK(t, err)
	signed, err := wallet.SignNativeXAPTransparent(base, page.Context, previous, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	raw := signed.FullBytes()
	tx, frame, err := wire.ParseNativeXAPTransparentFull(raw, page.Context, wire.TxVersion, acctMaxData)
	planOK(t, err)
	_, data, ok := tx.NativeXAPFields()
	decoded, err := xwire.ParseWithdraw(data)
	planOK(t, err)
	if !ok || decoded.Chain != w.Chain || decoded.Height != w.Height || decoded.Hash != w.Hash ||
		decoded.Fee.Cmp(w.Fee) != 0 || frame.TxID() != base.TxID() || frame.WitnessSize() == 0 ||
		len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != op || len(tx.TxOut) != 2 {
		t.Fatal("withdrawal signature changed its cutoff, fee or payment structure")
	}
	for i, amount := range []int64{want, 5} {
		out := tx.TxOut[i]
		if out.Value != 0 || !bytes.Equal(out.PkScript, script) || len(out.Assets) != 1 ||
			out.Assets[0].Name.Ticker != "gas" || out.Assets[0].Amount.Value.Cmp(acctGas(amount)) != 0 {
			t.Fatalf("unexpected withdrawal output %d", i)
		}
	}
	verify := func(lock [32]byte, total *big.Int) (int64, *big.Int, error) {
		return txscript.VerifyNativeXAPWithdraw(raw, page.Context, wire.TxVersion, frame.TxID(), frame.WitnessID(),
			previous, &fixed, before.Height+1, acctMaxData, lock, total)
	}
	sats, fee, err := verify(owner, gross.Total)
	planOK(t, err)
	if sats != 0 || fee.Cmp(acctGas(20)) != 0 {
		t.Fatal("wrong withdrawal network fee")
	}
	if _, _, err := verify(owner, new(big.Int).Add(gross.Total, big.NewInt(1))); err == nil {
		t.Fatal("withdrawal matched a different amount")
	}
	other, _ := offlineBTCAccount(t)
	if _, _, err := verify(sha256.Sum256(acctScript(t, other, &btc.RegressionNetParams)), gross.Total); err == nil {
		t.Fatal("withdrawal matched a different owner")
	}
	after, err := c.NativeTOutputs(ctx, wallet.Address(), nil, 1)
	planOK(t, err)
	if n.submits.Load() != count || n.pool.Count() != 0 || n.tip() != before || after.Heads != page.Heads ||
		len(after.Coins) != 1 || after.Coins[0].OutPoint != op || !after.Coins[0].Spendable {
		t.Fatal("a local withdrawal draft changed the pool, head or spendable input")
	}
	unchanged, err := c.FeePoolAt(ctx, pool.Chain, before)
	planOK(t, err)
	if unchanged.Heads != pool.Heads || unchanged.Through == nil || *unchanged.Through != cut.Block ||
		unchanged.Mature.Cmp(gross.Total) != 0 || unchanged.Pending.Cmp(pool.Pending) != 0 {
		t.Fatal("signing changed the external fee pool")
	}
	id := settleNativePayment(t, r, page, signed, 20, false)
	paidAt := n.tip()
	if paidAt.Height != before.Height+1 {
		t.Fatal("unexpected withdrawal block")
	}
	peer.native.follow(t, n)
	r.dir = t.TempDir()
	r.reopenNative(t)
	for _, run := range []*planChainRun{peer, r} {
		run.replay(t)
		now, err := run.c.FeePoolAt(ctx, pool.Chain, paidAt)
		planOK(t, err)
		if now.PoolOwner != pool.PoolOwner || now.PaidThrough == nil || *now.PaidThrough != cut.Block ||
			now.Collected.Cmp(pool.Collected) != 0 || now.Withdrawn.Cmp(gross.Total) != 0 || now.Pending.Cmp(pool.Pending) != 0 || now.Mature.Sign() != 0 {
			t.Fatalf("wrong fee pool after replay: %+v", now)
		}
		past, err := run.c.FeePoolAt(ctx, pool.Chain, before)
		planOK(t, err)
		if past.PaidThrough != nil || past.Withdrawn.Sign() != 0 || past.Mature.Cmp(gross.Total) != 0 {
			t.Fatal("later payment changed the earlier observation")
		}
		stock, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		supply := stock.Supply
		self, other, prior := supply.Bitcoin, supply.Ethereum, initial.Supply.Ethereum
		if pool.Chain == accounteth.Chain {
			self, other, prior = supply.Ethereum, supply.Bitcoin, initial.Supply.Bitcoin
		}
		if stock.Heads != now.Heads || supply.Asset.Issued.Cmp(initial.Supply.Asset.Issued) != 0 ||
			self.Withdrawn.Cmp(gross.Total) != 0 || self.MatureFees.Sign() != 0 || self.PendingFees.Cmp(pool.Pending) != 0 ||
			other.Withdrawn.Cmp(prior.Withdrawn) != 0 || other.MatureFees.Cmp(prior.MatureFees) != 0 ||
			supply.Native.Cmp(new(big.Int).Add(initial.Supply.Native, gross.Total)) != 0 ||
			stock.Inventory.Withdrawals.Count != 2 || stock.Inventory.Withdrawals.Amount.Cmp(acctGas(want+5)) != 0 ||
			stock.Inventory.Rewards.Amount.Cmp(new(big.Int).Add(initial.Inventory.Rewards.Amount, acctGas(20))) != 0 {
			t.Fatalf("payout changed issuance, other source, or miner amount: %+v", stock.Inventory)
		}
		receipt, err := run.c.TrackNativeT(ctx, id)
		planOK(t, err)
		if receipt.State != "mined" || receipt.Confirmed == nil || receipt.Confirmed.Block != paidAt ||
			receipt.Confirmed.GasFee.Cmp(acctGas(20)) != 0 || !bytes.Equal(receipt.Confirmed.Original, raw) {
			t.Fatal("wrong confirmed withdrawal")
		}
		funds, err := run.c.NativeTOutputs(ctx, wallet.Address(), nil, 2)
		planOK(t, err)
		if funds.Total != 2 || len(funds.Coins) != 2 || funds.Next != nil {
			t.Fatal("wrong owner outputs")
		}
		for i, coin := range funds.Coins {
			if coin.OutPoint.Hash != signed.TxID() || coin.OutPoint.Index != uint32(i) || !coin.Spendable ||
				coin.Previous.Output.Assets[0].Amount.Value.Cmp(acctGas([]int64{want, 5}[i])) != 0 {
				t.Fatal("wrong payout or change")
			}
		}
	}
	// The old cutoff must fail even with a fresh, sufficient owner input.
	// Rejection cannot be explained by reusing the already spent UTXO.
	fresh := wire.OutPoint{Hash: signed.TxID()}
	funds, err := r.c.NativeTOutputs(ctx, wallet.Address(), nil, 2)
	planOK(t, err)
	next := map[wire.OutPoint]txscript.NativeXAPPrevout{fresh: funds.Coins[0].Previous}
	dup, err := xap.PrepareNativeWithdraw(page.Context, paidAt.Height+1, []*wire.TxIn{wire.NewTxIn(&fresh, nil, nil)}, []*wire.TxOut{output(gross.Total), output(acctGas(want - 20))}, next, &fixed, w, owner, gross.Total, acctMaxData)
	planOK(t, err)
	again, err := wallet.SignNativeXAPTransparent(dup, page.Context, next, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	repeated, _, err := wire.ParseNativeXAPTransparentFull(again.FullBytes(), page.Context, wire.TxVersion, acctMaxData)
	planOK(t, err)
	calls := n.submits.Load()
	if _, err := r.c.BroadcastNativeT(ctx, again); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != calls {
		t.Fatalf("reused withdrawal cutoff reached broadcast: %v", err)
	}
	if _, err := n.node.PrepareIndexedNativeSpend(btcutil.NewTx(repeated)); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("node did not reject settled cutoff: %v", err)
	}
	if n.pool.Count() != 0 || n.tip() != paidAt {
		t.Fatal("rejected second claim changed state")
	}
	t.Logf("WITHDRAW %d B at S=%d, chain %d, %d..%d paid %d GAS, owner input 25 change 5 miner 20, repeated cutoff rejected with new input, follower and cold replay agree", len(raw), paidAt.Height, pool.Chain, gross.From, cut.Block.Height, want)
}

// After a cold replay, use the first proceeds as a real fee input. Only
// the newly matured ordinary payment may contribute to this withdrawal.
func checkNextBTCCut(t *testing.T, r, peer *planChainRun, first indexapi.TransactionBlock) {
	t.Helper()
	ctx, c, f, n := t.Context(), r.c, r.f, r.native
	pay, err := c.SignBTCAccount(ctx, f.host, &btc.RegressionNetParams, r.x, acctReq(r.spend, oneTransfer("gas", acctGas(1).Int64(), acctGasPrec), []string{f.addr}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, pay, 123), acctGas(15), true)
	pending, err := c.FeePoolAt(ctx, r.x.Chain, n.tip())
	planOK(t, err)
	if pending.PaidThrough == nil || *pending.PaidThrough != first || pending.Pending.Cmp(acctGas(15)) != 0 ||
		pending.Mature.Sign() != 0 || pending.Withdrawn.Cmp(acctGas(firstBTCCut)) != 0 {
		t.Fatal("new fee included in prior paid range")
	}
	acctBlocks(t, f, 6)
	acctReady(t, f, c, 129)
	n.confirm(t, r.replay(t))
	r.replay(t)
	pool, err := c.FeePoolAt(ctx, r.x.Chain, n.tip())
	planOK(t, err)
	if pool.PaidThrough == nil || *pool.PaidThrough != first || pool.Through == nil || pool.Through.Height != 123 || pool.Mature.Cmp(acctGas(15)) != 0 ||
		pool.Pending.Sign() != 0 || pool.Withdrawn.Cmp(acctGas(firstBTCCut)) != 0 {
		t.Fatal("previous withdrawal returned to mature balance")
	}
	settleNextCut(t, r, peer, f.host, pool)
	checkPaidFork(t, r, peer, pay.HostTxID(), *pool.Through)
}

// Both chains use the same native signing and settlement path. Use
// independently known amounts from the signed host activity.
func settleNextCut(t *testing.T, r, peer *planChainRun, wallet *xap.HostWallet, pool xap.ObservedFees) {
	t.Helper()
	ctx, c, n := t.Context(), r.c, r.native
	script := acctScript(t, wallet.Address(), &btc.RegressionNetParams)
	first, amount, native, rewards := int64(firstBTCCut), int64(15), int64(25+firstBTCCut+15), int64(40)
	if pool.Chain == accounteth.Chain {
		first, amount, native, rewards = 120, 25, 245, 100
	}
	cut := indexapi.ExternalCut{Chain: pool.Chain, Native: pool.Native, Block: *pool.Through}
	gross, err := c.MatureFeeRange(ctx, cut, pool.PaidThrough)
	planOK(t, err)
	if gross.From != pool.PaidThrough.Height+1 || gross.Total.Cmp(acctGas(amount)) != 0 || gross.Total.Cmp(pool.Mature) != 0 || gross.Heads != pool.Heads {
		t.Fatal("wrong next fee interval")
	}
	funds, err := c.NativeTOutputs(ctx, wallet.Address(), nil, 2)
	planOK(t, err)
	if funds.Heads != pool.Heads || len(funds.Coins) != 2 || !funds.Coins[0].Spendable || funds.Coins[0].Previous.Output.Assets[0].Amount.Value.Cmp(acctGas(first)) != 0 {
		t.Fatal("first proceeds unavailable")
	}
	coin := funds.Coins[0]
	prev := map[wire.OutPoint]txscript.NativeXAPPrevout{coin.OutPoint: coin.Previous}
	fixed := coin.Previous.Assets[coin.Previous.Output.Assets[0].Name]
	output := func(amount int64) *wire.TxOut {
		assets := coin.Previous.Output.Assets.Clone()
		assets[0].Amount.Value = acctGas(amount)
		return wire.NewTxOut(0, assets, script)
	}
	hash, err := indexapi.ParseID(cut.Block.Hash)
	planOK(t, err)
	w := xwire.Withdraw{Chain: cut.Chain, Height: cut.Block.Height, Hash: hash, Fee: acctGas(20)}
	draft, err := xap.PrepareNativeWithdraw(funds.Context, n.tip().Height+1, []*wire.TxIn{wire.NewTxIn(&coin.OutPoint, nil, nil)},
		[]*wire.TxOut{output(amount), output(first - 20)}, prev, &fixed, w, n.poolOwner, gross.Total, acctMaxData)
	planOK(t, err)
	signed, err := wallet.SignNativeXAPTransparent(draft, funds.Context, prev, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	id := settleNativePayment(t, r, funds, signed, 20, false)
	peer.native.follow(t, n)
	r.dir = t.TempDir()
	r.reopenNative(t)
	for _, run := range []*planChainRun{peer, r} {
		run.replay(t)
		paid, err := run.c.FeePoolAt(ctx, pool.Chain, n.tip())
		planOK(t, err)
		stock, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		receipt, err := run.c.NativeTTransaction(ctx, id)
		planOK(t, err)
		prior, err := run.c.FeePoolAt(ctx, pool.Chain, pool.Native)
		planOK(t, err)
		if prior.PaidThrough == nil || *prior.PaidThrough != *pool.PaidThrough || prior.Withdrawn.Cmp(acctGas(first)) != 0 ||
			prior.Mature.Cmp(acctGas(amount)) != 0 || prior.Pending.Sign() != 0 {
			t.Fatal("second withdrawal changed historical paid progress")
		}
		if paid.PaidThrough == nil || *paid.PaidThrough != cut.Block || paid.Withdrawn.Cmp(acctGas(first+amount)) != 0 ||
			paid.Collected.Cmp(paid.Withdrawn) != 0 || paid.Mature.Sign() != 0 || paid.Pending.Sign() != 0 ||
			stock.Supply.Native.Cmp(acctGas(native)) != 0 || stock.Inventory.Withdrawals.Count != 3 ||
			stock.Inventory.Withdrawals.Amount.Cmp(acctGas(first+amount-15)) != 0 || stock.Inventory.Rewards.Amount.Cmp(acctGas(rewards)) != 0 ||
			receipt.Block != n.tip() || receipt.GasFee.Cmp(acctGas(20)) != 0 || !bytes.Equal(receipt.Original, signed.FullBytes()) {
			t.Fatal("second payment or fee carry changed after replay")
		}
	}
	t.Logf("source %d %d..%d paid %d new GAS, cumulative %d, follower and cold replay agree", pool.Chain, gross.From, cut.Block.Height, amount, first+amount)
}

// Replace the six successors first, then the paid cutoff itself. The
// same transaction in another block yields identical fees, so a payout
// depending only on the total or transaction ID would go undetected.
func checkPaidFork(t *testing.T, r, peer *planChainRun, paidTx string, cut indexapi.TransactionBlock) {
	t.Helper()
	ctx, f := t.Context(), r.f
	hosts := []*planChainRun{r, peer}
	before := acctReady(t, f, r.c, 129).Head
	var child, dest string
	f.node.call(t, ctx, "", "getblockhash", []any{124}, &child)
	f.node.call(t, ctx, "/wallet/xap-funder", "getnewaddress", []any{"", "bech32m"}, &dest)
	f.node.call(t, ctx, "", "invalidateblock", []any{child}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{dest, []string{}}, nil)
	short := acctReady(t, f, r.c, 124).Head
	if short.Hash == child {
		t.Fatal("expected a replacement above the paid cutoff")
	}
	check := func(run *planChainRun, want indexapi.Frontier) {
		t.Helper()
		s := acctReady(t, f, run.c, want.Height)
		if s.Head != want {
			t.Fatal("different BTC branch")
		}
		e := acctTx(t, run.c, s, paidTx)
		checkAcctFee(t, e, acctGas(15), true)
		pool, err := run.c.FeePoolAt(ctx, r.x.Chain, run.native.tip())
		planOK(t, err)
		if e.Block.Hash != cut.Hash || pool.PaidThrough == nil || *pool.PaidThrough != cut ||
			pool.Withdrawn.Cmp(acctGas(firstBTCCut+15)) != 0 || pool.Pending.Sign() != 0 || pool.Mature.Sign() != 0 {
			t.Fatal("paid progress changed while the cutoff remained canonical")
		}
		stock, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if stock.Supply.Native.Cmp(acctGas(25+firstBTCCut+15)) != 0 || stock.Inventory.Withdrawals.Amount.Cmp(acctGas(firstBTCCut)) != 0 {
			t.Fatal("paid proceeds changed on replay")
		}
	}
	for _, run := range hosts {
		check(run, short)
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{cut.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{dest, []string{paidTx}}, nil)
	var replacement string
	f.node.call(t, ctx, "", "getbestblockhash", nil, &replacement)
	var block struct {
		Height uint64
		Tx     []string
	}
	f.node.call(t, ctx, "", "getblock", []any{replacement, 1}, &block)
	if replacement == cut.Hash || block.Height != cut.Height || len(block.Tx) != 2 || block.Tx[1] != paidTx {
		t.Fatal("expected the same payment in a different cutoff block")
	}
	wait, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	for _, run := range hosts {
		for {
			status, err := run.c.AccountStatus(wait)
			planOK(t, err)
			if status.Ready || status.Fees != nil || status.Head != short {
				t.Fatal("changed withdrawal source released a ledger or moved the last verified head")
			}
			if status.Reason == "ledger_or_evidence_failure" {
				break
			}
			if status.Reason != "indexing_or_reorganizing" || wait.Err() != nil {
				t.Fatalf("unexpected response to incompatible cutoff: %s", status.Reason)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if p, err := run.c.FeePoolAt(ctx, r.x.Chain, run.native.tip()); !errors.Is(err, indexapi.ErrNotReady) || p.Withdrawn != nil {
			t.Fatalf("incompatible fee observation returned a balance: %v", err)
		}
		if p, err := run.c.NativeTOutputs(ctx, f.addr, nil, 1); !errors.Is(err, indexapi.ErrNotReady) || len(p.Coins) != 0 {
			t.Fatalf("incompatible payout remained spendable: %v", err)
		}
		if _, err := run.native.ready(); !errors.Is(err, chainview.ErrNotReady) {
			t.Fatalf("incompatible payout authorized block production: %v", err)
		}
	}
	f.node.call(t, ctx, "", "reconsiderblock", []any{cut.Hash}, nil)
	f.node.call(t, ctx, "", "reconsiderblock", []any{child}, nil)
	var restored string
	f.node.call(t, ctx, "", "getbestblockhash", nil, &restored)
	if restored != before.Hash {
		t.Fatal("did not recover the original paid branch")
	}
	for _, run := range hosts {
		status, err := run.c.AccountStatus(ctx)
		planOK(t, err)
		if status.Ready || status.Reason != "ledger_or_evidence_failure" {
			t.Fatal("restoring the host automatically released a stopped ledger")
		}
		stop := run.stoppedPlan(t, 2, 0)
		if stop.Member == "" || stop.Conflict.Height == 0 || stop.Reason != "confirmed_fact_changed" {
			t.Fatal("missing conflicting withdrawal in the stop record")
		}
		run.confirmPlan(t, stop)
		check(run, before)
	}
}
