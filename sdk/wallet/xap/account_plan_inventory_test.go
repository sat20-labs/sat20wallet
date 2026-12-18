//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"errors"
	"math/big"
	"testing"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/mining"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Two independent spends of the same split arrive in one real template.
// Their fees differ. The miner receives a single, aggregated UTXO.
func TestAccountPlanNativeBlock(t *testing.T) {
	r, _, _ := planRegisteredGas(t, 65)
	n, ctx := r.native, t.Context()
	owner := r.f.host.Address()
	other, restore := offlineBTCAccount(t)
	stock := func(run *planChainRun, paid, earned int64, rewards uint64) {
		t.Helper()
		x, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if x.Heads.Native != run.native.tip() || x.Supply.Asset.TxID != r.id || x.Supply.Native.Cmp(acctGas(65)) != 0 ||
			x.Inventory.Registrations.Count != 0 || x.Inventory.Payments.Count != 2 ||
			x.Inventory.Payments.Amount.Cmp(acctGas(paid)) != 0 || x.Inventory.Rewards.Count != rewards ||
			x.Inventory.Rewards.Amount.Cmp(acctGas(earned)) != 0 {
			t.Fatalf("wrong inventory at S=%d: %+v", x.Heads.Native.Height, x.Inventory)
		}
	}
	first, err := r.c.NativeTSupply(ctx, "gas")
	planOK(t, err)
	if first.Heads.Native != n.tip() || first.Heads.Native.Height != 32 || first.Inventory.Registrations.Count != 1 ||
		first.Inventory.Registrations.Amount.Cmp(acctGas(65)) != 0 || first.Inventory.Payments.Count != 0 || first.Inventory.Rewards.Count != 0 {
		t.Fatal("immature registration missing from confirmed unspent supply")
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	funds, err := r.c.NativeTOutputs(ctx, owner, nil, 1)
	planOK(t, err)
	if len(funds.Coins) != 1 || !funds.Coins[0].Spendable {
		t.Fatal("registration not spendable after the first successor")
	}
	base := signPlanGas(t, r.f.host, funds, funds.Coins, other, 20, 20, 25)
	settleNativePayment(t, r, funds, base, 20, false)
	stock(r, 45, 20, 1)
	wallet := restore()
	split, err := r.c.NativeTOutputs(ctx, wallet.Address(), nil, 2)
	planOK(t, err)
	if split.Next != nil || len(split.Coins) != 2 || split.Heads.Native != n.tip() {
		t.Fatal("missing the split outputs")
	}
	before := n.submits.Load()
	payments := make(map[string]*wire.NativeXAPFrame)
	for i, fee := range []int64{15, 16} {
		frame := signPlanGas(t, wallet, split, split.Coins[i:i+1], owner, fee, int64(20+5*i)-fee)
		ack, err := r.c.BroadcastNativeT(ctx, frame)
		planOK(t, err)
		if ack.Result != "submitted" || ack.HostTxID != frame.TxID().String() {
			t.Fatal("native payment did not reach the local pool")
		}
		payments[ack.HostTxID] = frame
	}
	if n.submits.Load() != before+2 || n.pool.Count() != 2 || len(payments) != 2 {
		t.Fatal("expected exactly two submissions of distinct payments")
	}
	stock(r, 45, 20, 1)
	parent := r.replay(t)
	gen, err := mining.NewPlanTestGenerator(n.node, n.pool, n.pos.sign)
	planOK(t, err)
	tmpl, err := gen.NewBlockTemplate(n.pos.reward)
	planOK(t, err)
	block := tmpl.Block
	if len(block.Transactions) != 3 || tmpl.Height != 35 || block.Header.PrevBlock != split.Heads.Native.Hash {
		t.Fatalf("expected two payments in the same block, got %d", len(block.Transactions)-1)
	}
	for _, tx := range block.Transactions[1:] {
		id := tx.TxHash().String()
		frame := payments[id]
		if frame == nil || tx.WitnessHash() != frame.WitnessID() {
			t.Fatal("miner changed a signed payment")
		}
		delete(payments, id)
	}
	reward := block.Transactions[0].TxOut[0].Assets
	if len(reward) != 1 || reward[0].Name.Ticker != "gas" || reward[0].Amount.Value.Cmp(acctGas(31)) != 0 {
		t.Fatal("the 15 and 16 GAS payments must yield one 31 GAS reward")
	}
	n.accept(t, parent, block)
	for _, tx := range block.Transactions[1:] {
		n.pool.RemoveTransaction(btcutil.NewTx(tx), false)
	}
	old := split.Coins[0]
	if _, err := n.node.PlanUnspent(split.Heads.Native, old.OutPoint, old.Height, false, old.Previous.Output); !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("node accepted the prior head for a spent output: %v", err)
	}
	check := func(run *planChainRun) {
		t.Helper()
		run.replay(t)
		stock(run, 14, 51, 2)
		income, err := run.c.NativeMinerFees(ctx, n.pos.reward.EncodeAddress(), nil, 2)
		planOK(t, err)
		if income.Heads.Native != n.tip() || len(income.Rows) != 2 || income.Next != nil || income.Earned == nil || income.Earned.Cmp(acctGas(51)) != 0 ||
			income.Rows[1].OutPoint != (wire.OutPoint{Hash: block.Transactions[0].TxHash()}) || income.Rows[1].Gas.Cmp(acctGas(31)) != 0 {
			t.Fatal("same-block payments duplicate or omit a miner receipt")
		}
	}
	check(r)
	changed := false
	client := planViewClient(t, r, func(p *indexapi.PlanViewPage) error {
		if p.Inventory != nil {
			p.Inventory.Rewards.Amount.Add(p.Inventory.Rewards.Amount, big.NewInt(1))
			changed = true
		}
		return nil
	})
	bad, err := client.NativeTSupply(ctx, "gas")
	if !changed || !errors.Is(err, indexapi.ErrChanged) || bad.Supply.Native != nil || bad.Inventory.Rewards.Amount != nil {
		t.Fatalf("wallet published inconsistent unspent supply: %v", err)
	}
	peer := r.peer(t)
	peer.native.follow(t, n)
	check(peer)
	r.dir = t.TempDir()
	r.reopenNative(t)
	check(r)
	t.Log("S=32 registration 65, S=34 payouts 20+25 and miner 20, S=35 payouts 5+9 and one miner output 31, peer and cold replay agree")
}
