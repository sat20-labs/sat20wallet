//go:build xap_account_regtest && xapnative && xap_plan_chain && xap_m_account_research && xap_m_compact && xap_m_plan_a && (darwin || linux)

package xap_test

import (
	"errors"
	"reflect"
	"testing"

	btc "github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Split one real holding. The two D3s consume different outputs, carry
// no public principal and introduce no intermediate or destination UTXO.
func TestAccountPlanMExit(t *testing.T) {
	ctx := t.Context()
	r, prover := startPlanWallets(t, planMVerifiers(t))
	f, n, g := r.f, r.native, r.g
	alice, importA, _ := offlineAccountReader(t)
	wallet := func() *xap.HostWallet {
		w, err := xap.NewHostWallet(f.root, 0)
		planOK(t, err)
		return w
	}
	gas := func(n int64) []txcore.TieredPublicAsset {
		return []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(n)}}
	}
	n.confirm(t, r.replay(t))
	first := payPlanItem(t, r, 115, false, alice, gas(220))
	claimPlanItem(t, r, first, alice)
	payFrom := func(preview xap.BTCExportPreview) acctSpend {
		tx, err := r.c.BTCTransaction(ctx, preview.HostTxID)
		planOK(t, err)
		return acctSpend{prev: tx.Host.Original, vout: 0}
	}
	r.spend = payFrom(first)
	second := payPlanItem(t, r, 122, true, "", gas(25))
	n.confirm(t, r.replay(t))
	claimAt(t, r, second, "", 34)

	fuel := splitNativeGas(t, r, importA(), 20, 100, 100)
	self, err := r.c.NativeMInvoice(ctx, importA())
	planOK(t, err)
	hidden := payNativeM(t, r, importA(), xap.NativeMRequest{Source: wire.OutPoint{Hash: fuel.TxID()}, Gas: &wire.OutPoint{Hash: fuel.TxID(), Index: 1}, ToM: &self}, 35)
	_, importB, _ := offlineAccountReader(t)
	other, err := r.c.NativeMInvoice(ctx, importB())
	planOK(t, err)
	left := payNativeM(t, r, importA(), xap.NativeMRequest{Source: hidden, Gas: &wire.OutPoint{Hash: hidden.Hash, Index: 1}, Amount: acctGas(40), ToM: &other}, 55)
	right := wire.OutPoint{Hash: left.Hash, Index: 1}

	// The follower sees all host blocks, but its native node is still at
	// the split when both host payments arrive.
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	b, err := wallet().BTCMInvoice(r.x)
	planOK(t, err)
	status, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	e, err := wallet().ETHMInvoice(envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, status.Instance, g.network.Genesis)
	planOK(t, err)
	confirm := func(signed *wire.NativeXAPSemiSpendFull) {
		t.Helper()
		p, err := r.c.NativeTOutputs(ctx, alice, nil, 1)
		planOK(t, err)
		before := n.submits.Load()
		ack, err := r.c.BroadcastNativeM(ctx, signed)
		planOK(t, err)
		id := confirmPlanPayment(t, r, p, signed, 0, before, ack)
		item, err := r.c.NativeTTransaction(ctx, id)
		planOK(t, err)
		if len(item.Outputs) != 1 || !item.Spent[0] || item.Spendable(0) || item.Outputs[0].Output.SAssets == nil ||
			len(item.Outputs[0].Output.Assets) != 0 || item.SatFee != 0 || len(signed.ProofBytes()) != 128 {
			t.Fatal("unexpected D3 shape")
		}
		if _, err := r.c.BroadcastNativeM(ctx, signed); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != before+1 {
			t.Fatalf("repeated D3: %v", err)
		}
		t.Logf("private D3 S=%d signed=%d B proof=%d B BTCAt=%d ETHAt=%d", item.Block.Height, len(signed.FullBytes()), len(signed.ProofBytes()), item.BTCAt, item.ETHAt)
	}
	wrong := b
	wrong.View[0] ^= 1
	if signed, err := r.c.SignNativeMToBTC(ctx, importB(), left, wrong); err == nil || signed != nil {
		t.Fatal("changed BTC invoice signed")
	}
	bt, err := r.c.SignNativeMToBTC(ctx, importB(), left, b)
	planOK(t, err)
	confirm(bt)
	bad := e
	bad.Address[0] ^= 1
	if signed, err := r.c.SignNativeMToETH(ctx, importA(), right, bad); err == nil || signed != nil {
		t.Fatal("changed ETH invoice signed")
	}
	et, err := r.c.SignNativeMToETH(ctx, importA(), right, e)
	planOK(t, err)
	confirm(et)
	p, err := r.c.BTCMFromNative(ctx, b.Address, nil, 1)
	planOK(t, err)
	q, err := r.c.ETHMFromNative(ctx, e.Address, nil, 1)
	planOK(t, err)
	if p.Total != 1 || q.Total != 1 || p.Rows[0].TxID != bt.TxID().String() || q.Rows[0].TxID != et.TxID().String() ||
		p.Rows[0].BTCAt != 135 || q.Rows[0].ETHAt != 129 || p.Heads.Bitcoin.Height != 129 || q.Heads.Ethereum.Height != 1 {
		t.Fatal("wrong pending private receipts")
	}
	recoverBoth := func(run *planChainRun, x, y int64) (*xap.BTCMAccount, *xap.ETHMAccount) {
		t.Helper()
		bm, err := run.c.RestoreBTCM(ctx, wallet(), prover)
		planOK(t, err)
		em, err := run.c.RestoreETHM(ctx, wallet(), prover)
		planOK(t, err)
		if bm.Balance(r.id).Cmp(acctGas(x)) != 0 || em.Balance(r.id).Cmp(acctGas(y)) != 0 {
			t.Fatalf("expected BTC %d ETH %d", x, y)
		}
		return bm, em
	}
	recoverBoth(r, 0, 0)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 135)
	r.ethThrough(t, 129)
	r.replay(t)
	bm, em := recoverBoth(r, 40, 60)
	if _, err := bm.Spendable(r.id); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("certified BTC H=E: %v", err)
	}
	if _, err := em.Spendable(r.id); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("certified ETH H=E: %v", err)
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	r.dir = t.TempDir()
	r.reopenNative(t)
	bm, em = recoverBoth(r, 40, 60)
	keys, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, r.x.Universe)
	planOK(t, err)
	viewer := planViewer(t, wallet(), keys)
	bh, err := r.c.ViewBTCM(ctx, viewer, prover)
	planOK(t, err)
	eh, err := r.c.ViewETHM(ctx, e.Address, viewer, prover)
	planOK(t, err)
	if len(bh.Movements) != 1 || len(eh.Movements) != 1 || !bh.Movements[0].FromNative || !eh.Movements[0].FromNative {
		t.Fatal("missing native movements")
	}
	bd, err := r.c.DiscloseBTCM(ctx, viewer, prover, bh.Movements[0])
	planOK(t, err)
	ed, err := r.c.DiscloseETHM(ctx, e.Address, viewer, prover, eh.Movements[0])
	planOK(t, err)
	planOK(t, r.c.VerifyBTCMDisclosure(ctx, bd))
	planOK(t, r.c.VerifyETHMDisclosure(ctx, ed))
	wrongItem := *ed
	wrongItem.Blind = bd.Blind
	if err := r.c.VerifyETHMDisclosure(ctx, &wrongItem); err == nil {
		t.Fatal("accepted a different destination opening")
	}

	base := acctReq(payFrom(second), accountbtc.Instruction{})
	planOK(t, bm.PrepareIncome(ctx, account.ToT, r.id))
	req, err := r.c.PrepareBTCM(ctx, wallet(), prover, xap.BTCMRequest{Source: bm, Mode: account.ToT, DeployID: r.id, Recipient: xap.BTCMInvoice{Address: f.addr}, Amount: acctGas(40), GasFee: acctGas(25), Funding: base.Funding, Budget: base.Budget})
	planOK(t, err)
	final, err := r.c.SignBTCAccount(ctx, wallet(), &btc.RegressionNetParams, r.x, req)
	planOK(t, err)
	btcPaid := sendAcct(t, f, r.c, final, 136)
	checkAcctFee(t, btcPaid, acctGas(25), true)
	draft, err := r.c.PrepareETHM(ctx, wallet(), prover, xap.ETHMRequest{Mode: account.ToT, DeployID: r.id, Amount: acctGas(60), GasFee: acctGas(25), Source: em, Recipient: xap.ETHMInvoice{Address: e.Address}})
	planOK(t, err)
	tx, err := wallet().SignETHM(ctx, r.c, g.network, prover, draft, ethMBudget(0))
	planOK(t, err)
	ethPaid := r.sendETHM(t, tx, 130, 25, true)
	lag := acctReady(t, f, peer.c, 136)
	pending := acctTx(t, peer.c, lag, btcPaid.TxID)
	checkAcctFee(t, pending, acctGas(25), false)
	peer.replay(t)
	waiting, err := peer.c.ETHTransaction(ctx, ethPaid.TxID)
	planOK(t, err)
	if pending.Result.Private != nil || len(pending.Result.Changes) != 1 || waiting.Event == nil ||
		waiting.Event.Result.Accepted() || waiting.Event.Result.Private != nil || waiting.Event.Result.Fee == nil ||
		waiting.Event.Result.Fee.Cmp(acctGas(25)) != 0 || len(waiting.Event.Result.Changes) != 1 {
		t.Fatal("unverified principal or lost host fee before receiving the D3 blocks")
	}
	if err := peer.c.VerifyBTCMDisclosure(ctx, bd); err == nil {
		t.Fatal("verified an absent native receipt")
	}
	peer.native.follow(t, n)
	peer.replay(t)
	after := acctReady(t, f, peer.c, 136)
	restored, err := peer.c.ETHTransaction(ctx, ethPaid.TxID)
	planOK(t, err)
	if lag.Head != after.Head || lag.Fees.Cmp(after.Fees) != 0 || !reflect.DeepEqual(acctTx(t, peer.c, after, btcPaid.TxID), btcPaid) ||
		restored.Event == nil || !reflect.DeepEqual(*restored.Event, ethPaid) {
		t.Fatal("D3 catch-up changed a signed payment or charged twice")
	}
	planOK(t, peer.c.VerifyBTCMDisclosure(ctx, bd))
	planOK(t, peer.c.VerifyETHMDisclosure(ctx, ed))
	for _, run := range []*planChainRun{r, peer} {
		run.replay(t)
		recoverBoth(run, 0, 0)
		supply, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		x, y := supply.Supply, supply.Inventory
		if x.Native.Cmp(acctGas(220)) != 0 || x.Bitcoin.NetToM.Cmp(acctGas(-40)) != 0 || x.Ethereum.NetToM.Cmp(acctGas(-60)) != 0 ||
			y.NetToPrivate == nil || y.NetToPrivate.Cmp(acctGas(100)) != 0 || y.Payments.Amount.Cmp(acctGas(10)) != 0 || y.Rewards.Amount.Cmp(acctGas(110)) != 0 ||
			x.Bitcoin.CollectedFees().Cmp(acctGas(455)) != 0 || x.Ethereum.CollectedFees().Cmp(acctGas(25)) != 0 {
			t.Fatal("wrong aggregate private flow or fees")
		}
	}
	t.Log("hidden native 100 split to BTC 40 and ETH 60, no local change on either D3, cold and follower agree, H=E not certified, both paid at E+1")
}
