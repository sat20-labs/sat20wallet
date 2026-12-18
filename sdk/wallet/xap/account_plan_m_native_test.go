//go:build xap_account_regtest && xapnative && xap_plan_chain && xap_m_account_research && xap_m_compact && xap_m_plan_a && (darwin || linux)

package xap_test

import (
	"bytes"
	"errors"
	"testing"

	btc "github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Neither recipient has a previous native output. The two imported
// commitments must be independently spendable using the existing proof.
func TestAccountPlanMNative(t *testing.T) {
	ctx, net := t.Context(), &btc.RegressionNetParams
	r, prover := startPlanWallets(t, planMVerifiers(t))
	f, g, n := r.f, r.g, r.native
	alice, importA, readA := offlineAccountReader(t)
	bob, importB, _ := offlineAccountReader(t)
	dest, err := r.c.NativeMInvoice(ctx, importA())
	planOK(t, err)
	invoice, err := f.host.BTCMInvoice(r.x)
	planOK(t, err)
	base := acctReq(r.spend, accountbtc.Instruction{})
	deposit, err := r.c.PrepareBTCM(ctx, f.host, prover, xap.BTCMRequest{Mode: account.ToM, DeployID: r.id,
		Recipient: invoice, Amount: acctGas(100), GasFee: acctGas(20), Funding: base.Funding, Budget: base.Budget})
	planOK(t, err)
	fund, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, deposit)
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, fund, 116), acctGas(20), true)
	n.confirm(t, r.replay(t))
	r.replay(t)
	sender, err := r.c.RestoreBTCM(ctx, f.host, prover)
	planOK(t, err)
	planOK(t, sender.PrepareIncome(ctx, account.SendM, r.id))
	base = acctReq(acctChange(t, f, fund), accountbtc.Instruction{})
	pay := xap.BTCMRequest{Mode: account.SendM, Source: sender, DeployID: r.id, Amount: acctGas(100), GasFee: acctGas(230), Funding: base.Funding, Budget: base.Budget}
	wrong := dest
	wrong.Address = bob
	if _, err := r.c.PrepareBTCMToNative(ctx, f.host, prover, pay, wrong); err == nil {
		t.Fatal("accepted changed native lock")
	}
	req, err := r.c.PrepareBTCMToNative(ctx, f.host, prover, pay, dest)
	planOK(t, err)
	i := *req.Instruction.Private
	if len(i.Proof) != 288 || len(req.Recipients) != 0 || i.Amount != nil || i.Index != 0 {
		t.Fatal("wrong native payment shape")
	}
	changed := req
	i.Proof = bytes.Clone(i.Proof)
	i.Proof[len(i.Proof)-1] ^= 1
	changed.Instruction.Private = &i
	if tx, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, changed); tx != nil || err == nil {
		t.Fatal("signed changed SAssets commitment")
	}
	signed, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req)
	planOK(t, err)
	e := sendAcct(t, f, r.c, signed, 117)
	checkAcctFee(t, e, acctGas(230), true)
	page, err := r.c.NativeMDeposits(ctx, alice, nil, 1)
	planOK(t, err)
	if len(page.Rows) != 1 || page.Rows[0].Event.TxID != e.TxID || page.Rows[0].Delivered() || page.Rows[0].NativeM == nil ||
		e.Result.Private == nil || e.Result.Private.Credit != nil || len(e.Result.Changes) != 1 || e.Result.Outcomes[0].Ticker != "" {
		t.Fatal("native M discovery or source debit differs")
	}
	original := page.Rows[0]
	t.Logf("BTC M to native XAP payload=%d B added=%d B signed=%d B fee=230 GAS", original.PayloadBytes, original.AddedBytes, len(signed.Bytes()))
	r.spend = acctChange(t, f, signed)
	plain := payPlanItem(t, r, 117, true, "", []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(310)}})
	claimPlanItem(t, r, plain, "")
	claim, err := original.Anchor(0)
	planOK(t, err)
	if len(claim.TxOut) != 1 || claim.TxOut[0].SAssets == nil || len(claim.TxOut[0].Assets) != 0 || claim.TxOut[0].SAssets.Commitment == i.Delta {
		t.Fatal("native receipt is not a distinct hidden commitment")
	}
	member := sendPlanAnchor(t, r, claim, true)
	n.accept(t, r.replay(t), n.templates(t, n.pool)(claim))
	n.pool.RemoveTransaction(member, false)
	r.replay(t)
	checkPlanAnchorState(t, r.c, claim, "mined", 33)
	if _, err := r.c.BroadcastBTCAnchor(ctx, claim); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("repeated native registration: %v", err)
	}
	first := wire.OutPoint{Hash: claim.TxHash()}
	if _, err := r.c.SignNativeM(ctx, importA(), xap.NativeMRequest{Source: first, ToT: alice}); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("immature native receipt: %v", err)
	}
	restored, err := r.c.RestoreNativeM(ctx, importA())
	planOK(t, err)
	if len(restored.Coins) != 1 || restored.Coins[0].OutPoint != first || len(restored.Coins[0].Assets) != 1 || restored.Coins[0].Assets[0].Amount.Cmp(acctGas(100)) != 0 {
		t.Fatal("BTC native recovery differs")
	}
	view := readA(true)
	open, err := r.c.DiscloseNativeM(ctx, view, first, true)
	view.Clear()
	planOK(t, err)
	planOK(t, r.c.VerifyNativeMDisclosure(ctx, open))
	other := *open
	other.Amount = acctGas(99)
	if err := r.c.VerifyNativeMDisclosure(ctx, &other); err == nil {
		t.Fatal("wrong native opening")
	}

	// ETH's own T GAS pays for the conversion and export. Only the
	// receiving native output can pay the later native fee.
	r.ethThrough(t, 129)
	s, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	to, err := f.host.ETHMInvoice(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, s.Instance, g.network.Genesis)
	planOK(t, err)
	draft, err := r.c.PrepareETHM(ctx, f.host, prover, xap.ETHMRequest{Mode: account.ToM, DeployID: r.id, Amount: acctGas(60), GasFee: acctGas(20), Recipient: to})
	planOK(t, err)
	dep, err := f.host.SignETHM(ctx, r.c, g.network, prover, draft, ethMBudget(0))
	planOK(t, err)
	r.sendETHM(t, dep, 130, 20, true)
	n.confirm(t, r.replay(t))
	r.replay(t)
	src, err := r.c.RestoreETHM(ctx, f.host, prover)
	planOK(t, err)
	toB, err := r.c.NativeMInvoice(ctx, importB())
	planOK(t, err)
	draft, err = r.c.PrepareETHMToNative(ctx, f.host, prover, xap.ETHMRequest{Mode: account.SendM, Source: src, DeployID: r.id, Amount: acctGas(60), GasFee: acctGas(230)}, toB)
	planOK(t, err)
	paid, err := f.host.SignETHM(ctx, r.c, g.network, prover, draft, ethMBudget(1))
	planOK(t, err)
	export := r.sendETHM(t, paid, 131, 230, true)
	if export.Result.Private == nil || export.Result.Private.Credit != nil || export.Result.Private.Statement.Intent.Amount != nil || len(export.Result.Changes) != 1 {
		t.Fatal("wrong ETH private debit")
	}
	r.ethThrough(t, 259)
	r.replay(t)
	ethPage, err := r.c.NativeMFromETH(ctx, bob, nil, 1)
	planOK(t, err)
	if len(ethPage.Rows) != 1 || ethPage.Rows[0].Delivered() || ethPage.Rows[0].Event.TxID != export.TxID || ethPage.Rows[0].NativeM == nil {
		t.Fatal("wrong ETH private discovery")
	}
	t.Logf("ETH M to native XAP calldata=%d B signed=%d B fee=230 GAS", ethPage.Rows[0].PayloadBytes, len(paid.Bytes()))
	arrival, err := ethPage.Rows[0].Anchor(0)
	planOK(t, err)
	ack, err := r.c.BroadcastETHAnchor(ctx, arrival)
	planOK(t, err)
	if ack.Result != "submitted" || ack.HostTxID != arrival.TxHash().String() {
		t.Fatal("wrong ETH registration")
	}
	n.accept(t, r.replay(t), n.templates(t, n.pool)(arrival))
	n.pool.RemoveTransaction(btcutil.NewTx(arrival), false)
	r.replay(t)
	second := wire.OutPoint{Hash: arrival.TxHash()}
	wrongOpen := *open
	wrongOpen.OutPoint = second
	if err := r.c.VerifyNativeMDisclosure(ctx, &wrongOpen); err == nil {
		t.Fatal("reused BTC opening for ETH arrival")
	}
	live := func(run *planChainRun) {
		t.Helper()
		state, err := run.c.RestoreNativeM(ctx, importB())
		planOK(t, err)
		if len(state.Coins) != 1 || state.Coins[0].OutPoint != second || len(state.Coins[0].Assets) != 1 || state.Coins[0].Assets[0].Amount.Cmp(acctGas(60)) != 0 {
			t.Fatal("ETH native recovery differs")
		}
	}
	live(r)
	one := payNativeM(t, r, importA(), xap.NativeMRequest{Source: first, ToT: alice}, 25)
	history, err := r.c.NativeMFromETH(ctx, bob, nil, 1)
	planOK(t, err)
	if len(history.Rows) != 1 || !history.Rows[0].Delivered() || history.Rows[0].Native == nil || history.Rows[0].FirstSpend != n.tip().Height+1 {
		t.Fatal("native maturity differs")
	}
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	live(peer)
	r.dir = t.TempDir()
	r.reopenNative(t)
	live(r)
	two := payNativeM(t, r, importB(), xap.NativeMRequest{Source: second, ToT: bob}, 25)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		supply, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		a, b := supply.Supply, supply.Inventory
		if a.Native.Sign() != 0 || a.Bitcoin.NetToM.Cmp(acctGas(100)) != 0 || a.Ethereum.NetToM.Cmp(acctGas(60)) != 0 ||
			a.Bitcoin.CollectedFees().Cmp(acctGas(465)) != 0 || a.Ethereum.CollectedFees().Cmp(acctGas(250)) != 0 ||
			b.NetToPrivate == nil || b.NetToPrivate.Cmp(acctGas(-160)) != 0 || b.Payments.Amount.Cmp(acctGas(110)) != 0 || b.Rewards.Amount.Cmp(acctGas(50)) != 0 || b.Registrations.Count != 0 {
			t.Fatal("private import counted twice or wrong fees")
		}
		for j, w := range []*xap.HostWallet{importA(), importB()} {
			state, err := run.c.RestoreNativeM(ctx, w)
			planOK(t, err)
			if state.Received != 1 || state.Spent != 1 || len(state.Coins) != 0 {
				t.Fatal("spent output is live")
			}
			p, err := run.c.NativeTOutputs(ctx, w.Address(), nil, 1)
			planOK(t, err)
			if len(p.Coins) != 1 || p.Coins[0].OutPoint != []wire.OutPoint{one, two}[j] || p.Coins[0].Previous.Output.Assets[0].Amount.Value.Cmp(acctGas([]int64{75, 35}[j])) != 0 {
				t.Fatal("wrong native payout")
			}
		}
		planOK(t, run.c.VerifyNativeMDisclosure(ctx, open))
	}
	t.Log("BTC M 100 and ETH M 60 registered without public principal, native T 75 + 35, miner 50, follower and cold recovery agree")
}
