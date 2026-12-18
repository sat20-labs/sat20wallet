//go:build xap_account_regtest && xap_plan_chain && xap_m_account_research && xap_m_compact && xap_m_plan_a && (darwin || linux)

package xap_test

import (
	"errors"
	"reflect"
	"testing"

	btc "github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Only the two wallets see the 30 in transit. The independent public
// deposit pays the target chain's fee and must stay out of the M history.
func TestAccountPlanMExport(t *testing.T) {
	ctx, net := t.Context(), &btc.RegressionNetParams
	r, prover := startETHM(t)
	f, g, n := r.f, r.g, r.native
	wallet := func() *xap.HostWallet {
		w, err := xap.NewHostWallet(f.root, 0)
		planOK(t, err)
		return w
	}
	// Source and target use distinct host payment identities and roots,
	// including for a user transferring between their own two accounts.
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
	btcBalance := func(want int64) *xap.BTCMAccount {
		t.Helper()
		a, err := r.c.RestoreBTCM(ctx, wallet(), prover)
		planOK(t, err)
		if a.Balance(r.id).Cmp(acctGas(want)) != 0 {
			t.Fatalf("BTC M balance differs from %d", want)
		}
		return a
	}
	source := btcBalance(100)
	planOK(t, source.PrepareIncome(ctx, account.SendM, r.id))
	s, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	to, err := wallet().ETHMInvoice(x, s.Instance, g.network.Genesis)
	planOK(t, err)
	if to.Address != g.payer {
		t.Fatal("invoice is not for the funded ETH host")
	}
	base = acctReq(acctChange(t, f, fund), accountbtc.Instruction{})
	pay := xap.BTCMRequest{Mode: account.SendM, Source: source, DeployID: r.id, Amount: acctGas(30),
		GasFee: acctGas(230), Funding: base.Funding, Budget: base.Budget}
	wrong := to
	wrong.Address[0] ^= 1
	if _, err := r.c.PrepareBTCMExport(ctx, f.host, prover, pay, wrong); err == nil {
		t.Fatal("address changed without a new ETH invoice")
	}
	req, err := r.c.PrepareBTCMExport(ctx, f.host, prover, pay, to)
	planOK(t, err)
	if len(req.Recipients) != 0 || !req.Instruction.Private.ForeignM() {
		t.Fatal("foreign recipient allocated a BTC output")
	}
	short := req
	short.Instruction.GasFee = acctGas(229)
	if tx, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, short); tx != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("below 230 GAS: %v", err)
	}
	signed, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req)
	planOK(t, err)
	e := sendAcct(t, f, r.c, signed, 117)
	checkAcctFee(t, e, acctGas(230), true)
	p := e.Result.Private
	if p == nil || p.Credit != nil || p.Debit == nil || p.Statement.Intent.Amount != nil || p.Statement.Intent.Index != 0 ||
		len(p.Statement.Intent.Proof) != 256 || e.Result.Outcomes[0].Ticker != "" || len(e.Result.Changes) != 1 ||
		e.Result.Minimum.Cmp(acctGas(230)) != 0 {
		t.Fatal("BTC M export did not settle as a single private debit")
	}
	btcBalance(70)
	before, err := r.c.ETHMDeposits(ctx, to.Address, nil, 1)
	planOK(t, err)
	if before.Total != 1 || len(before.Rows) != 1 || before.Rows[0].Event.TxID != e.TxID ||
		before.Rows[0].Delivered() || before.Rows[0].Registration != nil || before.Rows[0].Mature {
		t.Fatal("incorrect unregistered private entitlement")
	}
	original := before.Rows[0]
	if len(original.ExportTerms.Native) != 0 || len(original.Markers) != 1 || len(original.Body.Outputs) != 1 ||
		original.Body.Outputs[0].Commitment != p.Statement.Intent.Delta || len(original.Body.Outputs[0].PublicAssets) != 0 {
		t.Fatal("exposed a public asset or created a native balance")
	}
	t.Logf("BTC 117 M export XAP payload=%d B added=%d B signed=%d B fee=230 GAS", original.PayloadBytes, original.AddedBytes, len(signed.Bytes()))
	r.spend = acctChange(t, f, signed)
	plain := payPlanItem(t, r, 117, true, "", []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(485)}})
	claimPlanItem(t, r, plain, "")
	claim, err := original.Anchor(0)
	planOK(t, err)
	member := sendPlanAnchor(t, r, claim, true)
	n.accept(t, r.replay(t), n.templates(t, n.pool)(claim))
	n.pool.RemoveTransaction(member, false)
	liveReady(t, f, r.c)
	checkPlanAnchorState(t, r.c, claim, "mined", 33)
	if _, err := r.c.BroadcastBTCAnchor(ctx, claim); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("registered item resubmitted: %v", err)
	}
	known, err := r.c.TrackBTCExport(ctx, e.TxID, 0)
	planOK(t, err)
	if known.Registration == nil || known.Registration.ETHAt != 129 || known.Registration.XAP != original.XAPTxID.String() ||
		known.FirstSpend != 130 || known.Delivered() {
		t.Fatal("wrong combined registration or target boundary")
	}
	restore := func(want int64) *xap.ETHMAccount {
		t.Helper()
		a, err := r.c.RestoreETHM(ctx, wallet(), prover)
		planOK(t, err)
		if a.Balance(r.id).Cmp(acctGas(want)) != 0 {
			t.Fatalf("ETH M balance differs from %d", want)
		}
		return a
	}
	restore(0)
	r.ethThrough(t, 129)
	end := restore(30)
	if value, err := end.Spendable(r.id); !errors.Is(err, indexapi.ErrNotReady) || value != nil {
		t.Fatalf("H=E became a reusable private source: %v", err)
	}
	posted, err := r.c.TrackBTCExport(ctx, e.TxID, 0)
	planOK(t, err)
	if !posted.Delivered() || posted.Ethereum.Height != 129 || posted.Native != nil {
		t.Fatal("missing exact ETH receipt or spendable native intermediate")
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	covered := restore(30)
	if value, err := covered.Spendable(r.id); err != nil || value.Cmp(acctGas(30)) != 0 {
		t.Fatalf("covered private receipt not spendable: %v", err)
	}
	keys, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, x.Universe)
	planOK(t, err)
	defer keys.Clear()
	history, err := r.c.ViewETHM(ctx, to.Address, keys, prover)
	planOK(t, err)
	if len(history.Movements) != 1 || history.Movements[0].TxID != e.TxID || history.Movements[0].ETHAt != 129 {
		t.Fatal("missing M arrival in destination statement")
	}
	disclosure, err := r.c.DiscloseETHM(ctx, to.Address, keys, prover, history.Movements[0])
	planOK(t, err)
	planOK(t, r.c.VerifyETHMDisclosure(ctx, disclosure))
	back := xap.ETHMRequest{Mode: account.ToT, DeployID: r.id, Amount: acctGas(20), GasFee: acctGas(25),
		Source: covered, Recipient: xap.ETHMInvoice{Address: to.Address}}
	draft, err := r.c.PrepareETHM(ctx, wallet(), prover, back)
	planOK(t, err)
	tx, err := wallet().SignETHM(ctx, r.c, g.network, prover, draft, ethMBudget(0))
	planOK(t, err)
	converted := r.sendETHM(t, tx, 130, 25, true)
	remainder := restore(10)
	reverse := xap.ETHMRequest{Mode: account.SendM, DeployID: r.id, Amount: acctGas(7), GasFee: acctGas(230), Source: remainder}
	bad := invoice
	bad.View[0] ^= 1
	if got, err := r.c.PrepareETHMExport(ctx, wallet(), prover, reverse, bad); err == nil || got != nil {
		t.Fatal("accepted a different BTC view key under the same invoice")
	}
	foreign, err := r.c.PrepareETHMExport(ctx, wallet(), prover, reverse, invoice)
	planOK(t, err)
	ret, err := wallet().SignETHM(ctx, r.c, g.network, prover, foreign, ethMBudget(1))
	planOK(t, err)
	outgoing := r.sendETHM(t, ret, 131, 230, true)
	effect := outgoing.Result.Private
	if effect == nil || effect.Credit != nil || effect.Debit == nil || outgoing.From != outgoing.To || len(outgoing.Result.Changes) != 1 ||
		!effect.Statement.Intent.ForeignM() || effect.Statement.Intent.Amount != nil || outgoing.Result.Outcomes[0].Ticker != "" {
		t.Fatal("ETH private export changed the sender or exposed the principal")
	}
	rest := restore(3)
	btcBalance(70)
	page, err := r.c.BTCMFromETH(ctx, invoice.Address, nil, 1)
	planOK(t, err)
	if page.Total != 1 || len(page.Rows) != 1 || page.Rows[0].Event.TxID != outgoing.TxID || page.Rows[0].Registration != nil ||
		page.Rows[0].Body.Outputs[0].Commitment != effect.Statement.Intent.Delta || len(page.Rows[0].Body.Outputs[0].PublicAssets) != 0 {
		t.Fatal("BTC recipient could not recover the sole unregistered ETH M debit")
	}
	sent, err := r.c.ETHExportHistory(ctx, to.Address, nil, indexapi.MaxItems)
	planOK(t, err)
	if sent.Next != nil || len(sent.Rows) != 1 || sent.Rows[0].XAPTxID != page.Rows[0].XAPTxID || sent.Heads != page.Heads {
		t.Fatal("ETH sender recovered a different private export")
	}
	t.Logf("ETH 131 M export XAP calldata=%d B signed=%d B fee=230 GAS", page.Rows[0].PayloadBytes, len(ret.Bytes()))
	// The next private receipt belongs to a fresh BTC account. Register
	// it first, keeping the same target E. Source order is not leaf order.
	_, offline := offlineBTCAccount(t)
	otherInvoice, err := offline().BTCMInvoice(r.x)
	planOK(t, err)
	reverse.Source, reverse.Amount = rest, acctGas(3)
	third, err := r.c.PrepareETHMExport(ctx, wallet(), prover, reverse, otherInvoice)
	planOK(t, err)
	signedThird, err := wallet().SignETHM(ctx, r.c, g.network, prover, third, ethMBudget(2))
	planOK(t, err)
	extra := r.sendETHM(t, signedThird, 132, 230, true)
	restore(0)
	r.ethThrough(t, 260)
	r.replay(t)
	earlier, err := r.c.ETHExport(ctx, extra.TxID)
	planOK(t, err)
	firstClaim, err := earlier.Anchor(0)
	planOK(t, err)
	submit, err := r.c.BroadcastETHAnchor(ctx, firstClaim)
	planOK(t, err)
	if submit.Result != "submitted" || submit.HostTxID != firstClaim.TxHash().String() {
		t.Fatal("wrong offline receipt")
	}
	n.accept(t, r.replay(t), n.templates(t, n.pool)(firstClaim))
	n.pool.RemoveTransaction(btcutil.NewTx(firstClaim), false)
	r.replay(t)
	header, err := page.Rows[0].Anchor(0)
	planOK(t, err)
	ack, err := r.c.BroadcastETHAnchor(ctx, header)
	planOK(t, err)
	if ack.Result != "submitted" || ack.HostTxID != header.TxHash().String() {
		t.Fatal("wrong return registration")
	}
	n.accept(t, r.replay(t), n.templates(t, n.pool)(header))
	n.pool.RemoveTransaction(btcutil.NewTx(header), false)
	r.replay(t)
	pending, err := r.c.TrackETHExport(ctx, outgoing.TxID, 0)
	planOK(t, err)
	if pending.Registration == nil || pending.Registration.BTCAt != 130 || pending.Registration.XAP != page.Rows[0].XAPTxID.String() ||
		pending.FirstSpend != 131 || pending.Delivered() || !pending.Mature {
		t.Fatal("wrong target position or early delivery on BTC")
	}
	if _, err := r.c.BroadcastETHAnchor(ctx, header); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("registered ETH item submitted again: %v", err)
	}
	btcBalance(70)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 130)
	received := btcBalance(77)
	if spend, err := received.Spendable(r.id); err != nil || spend.Cmp(acctGas(70)) != 0 {
		t.Fatalf("H=E must preserve only the previously certified 70: %v", err)
	}
	beforeOwner, err := r.c.BTCMFromETH(ctx, otherInvoice.Address, nil, 1)
	planOK(t, err)
	if beforeOwner.Total != 1 || len(beforeOwner.Rows) != 1 || beforeOwner.Rows[0].Event.TxID != extra.TxID ||
		beforeOwner.Rows[0].Registration == nil || beforeOwner.Rows[0].Registration.Native.Height >= pending.Registration.Native.Height ||
		beforeOwner.Rows[0].Bitcoin == nil || beforeOwner.Rows[0].Bitcoin.Height != 130 {
		t.Fatal("same-E claims merged or sorted by ETH height")
	}
	arrived, err := r.c.BTCMFromETH(ctx, invoice.Address, nil, 1)
	planOK(t, err)
	if len(arrived.Rows) != 1 || arrived.Rows[0].Bitcoin == nil || arrived.Rows[0].Bitcoin.Height != 130 || arrived.Rows[0].Native != nil {
		t.Fatal("wrong target block or native intermediate on reverse transfer")
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	// Replace only the destination block. The native registration
	// survives, but the reference for the original E must not.
	old := btcBalance(77)
	first := acctReady(t, f, r.c, 130)
	f.node.call(t, ctx, "", "invalidateblock", []any{first.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{invoice.Address, []string{}}, nil)
	second := acctReady(t, f, r.c, 130)
	again, err := r.c.TrackETHExport(ctx, outgoing.TxID, 0)
	planOK(t, err)
	if second.Head == first.Head || again.Bitcoin == nil || again.Bitcoin.Hash != second.Head.Hash || again.Registration == nil ||
		*again.Registration != *pending.Registration || second.Fees.Cmp(first.Fees) != 0 {
		t.Fatal("replacing the target block changed the source or registration")
	}
	if result, err := r.c.RestoreBTCMAt(ctx, wallet(), prover, old.ProofRef()); result != nil || !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("replaced target reference still available: %v", err)
	}
	r.dir = t.TempDir()
	r.start(t)
	planOK(t, prover.PlanSystem().ResetIncome())
	r.replay(t)
	restored := btcBalance(77)
	if old.State() != restored.State() || old.ProofRef() == restored.ProofRef() {
		t.Fatal("withdrawn reference or changed binding after cold recovery")
	}
	restore(0)
	planOK(t, r.c.VerifyETHMDisclosure(ctx, disclosure))
	fresh, err := r.c.RestoreBTCM(ctx, offline(), prover)
	planOK(t, err)
	if fresh.State().Ref != extra.TxID || fresh.Balance(r.id).Cmp(acctGas(3)) != 0 || fresh.ProofRef() != restored.ProofRef() {
		t.Fatal("fresh BTC account needs its own history to recover the correct global root")
	}
	if value, err := fresh.Spendable(r.id); err != nil || value.Cmp(acctGas(3)) != 0 {
		t.Fatalf("unusable offline BTC receipt: %v", err)
	}
	viewer := planViewer(t, wallet(), keys)
	view, err := r.c.ViewBTCM(ctx, viewer, prover)
	planOK(t, err)
	if len(view.Movements) != 3 || view.Movements[2].TxID != outgoing.TxID || view.Movements[2].BTCAt != 130 ||
		!view.Movements[2].Incoming || view.Movements[2].Amount.Cmp(acctGas(7)) != 0 || view.Binding.Ref != outgoing.TxID {
		t.Fatal("cold replay lost or duplicated the private return")
	}
	opened, err := r.c.DiscloseBTCM(ctx, viewer, prover, view.Movements[2])
	planOK(t, err)
	planOK(t, r.c.VerifyBTCMDisclosure(ctx, opened))
	other := *opened
	other.Item.BTCAt--
	if err := r.c.VerifyBTCMDisclosure(ctx, &other); err == nil {
		t.Fatal("verified an incorrect target height")
	}
	if spend, err := restored.Spendable(r.id); err != nil || spend.Cmp(acctGas(77)) != 0 {
		t.Fatalf("covered return did not preserve the original debit: %v", err)
	}
	prev, err := r.c.BTCTransaction(ctx, plain.HostTxID)
	planOK(t, err)
	base = acctReq(acctSpend{prev: prev.Host.Original, vout: 0}, accountbtc.Instruction{})
	planOK(t, restored.PrepareIncome(ctx, account.ToT, r.id))
	unshield, err := r.c.PrepareBTCM(ctx, wallet(), prover, xap.BTCMRequest{Source: restored, Mode: account.ToT, DeployID: r.id,
		Recipient: xap.BTCMInvoice{Address: f.addr}, Amount: acctGas(77), GasFee: acctGas(25), Funding: base.Funding, Budget: base.Budget})
	planOK(t, err)
	final, err := r.c.SignBTCAccount(ctx, wallet(), net, r.x, unshield)
	planOK(t, err)
	settled := sendAcct(t, f, r.c, final, 131)
	checkAcctFee(t, settled, acctGas(25), true)
	btcBalance(0)
	supply, _, err := r.c.AccountSupply(ctx, "gas")
	planOK(t, err)
	if supply.Bitcoin.NetToM.Cmp(acctGas(23)) != 0 || supply.Ethereum.NetToM.Cmp(acctGas(-20)) != 0 ||
		supply.Ethereum.Spendable.Cmp(acctGas(20)) != 0 || supply.Bitcoin.CollectedFees().Cmp(acctGas(490)) != 0 ||
		supply.Ethereum.CollectedFees().Cmp(acctGas(485)) != 0 || supply.Bitcoin.InTransit.Sign() != 0 || supply.Ethereum.InTransit.Sign() != 0 {
		t.Fatal("public conversions and host fees do not match the two recovered account balances")
	}
	// Reconstruct the same host tips from a shorter native history. The
	// public 485 already covers all three ETH fees before the M receipt.
	peer := r.peer(t)
	steps := 0
	check := func(s uint64) {
		t.Helper()
		status := acctReady(t, f, peer.c, 131)
		b := acctTx(t, peer.c, status, settled.TxID)
		checkAcctFee(t, b, acctGas(25), s == 37)
		if s == 37 {
			if !reflect.DeepEqual(b, settled) {
				t.Fatal("BTC return changed the accepted payment")
			}
		} else if b.Result.Private != nil || len(b.Result.Changes) != 1 {
			t.Fatal("unconfirmed return moved BTC principal")
		}
		for _, want := range []indexapi.ETHEvent{converted, outgoing, extra} {
			got, err := peer.c.ETHTransaction(ctx, want.TxID)
			planOK(t, err)
			ev := got.Event
			if ev == nil || got.Heads.Native.Height != s || ev.Result.Fee == nil || ev.Result.Fee.Cmp(want.Result.Fee) != 0 {
				t.Fatalf("ETH fee changed at S=%d for ETH %d", s, want.Height)
			}
			if s == 32 {
				if ev.Result.Accepted() || ev.Result.Private != nil || len(ev.Result.Changes) != 1 {
					t.Fatal("unregistered M transfer funded a private successor")
				}
			} else if !reflect.DeepEqual(*ev, want) {
				t.Fatalf("ETH original not restored at S=%d for ETH %d", s, want.Height)
			}
		}
		now, heads, err := peer.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if heads.Native.Height != s || heads.Bitcoin.Height != 131 || heads.Ethereum.Height != 260 ||
			now.Bitcoin.CollectedFees().Cmp(acctGas(490)) != 0 || now.Ethereum.CollectedFees().Cmp(acctGas(485)) != 0 {
			t.Fatalf("wrong host tips or fees at S=%d", s)
		}
		if s == 37 && !reflect.DeepEqual(now, supply) {
			t.Fatal("independent replay disagrees on final supply")
		}
		steps++
	}
	peer.native.followBlocks(t, n, func(block *btcutil.Block) {
		switch block.Height() {
		case 33, 35:
			check(uint64(block.Height() - 1))
		}
	})
	check(37)
	if steps != 3 {
		t.Fatal("missing intermediate check for late M registration")
	}
	planOK(t, peer.c.VerifyETHMDisclosure(ctx, disclosure))
	planOK(t, peer.c.VerifyBTCMDisclosure(ctx, opened))
	t.Log("late private registration at S33 restored ETH 130..132, returns at S35/S36 and coverage at S37 restored BTC 131, same fees throughout")
	t.Log("BTC M 100 -> 70 -> 77 -> 0, offline BTC M 3, ETH M 0 -> 30 -> 10 -> 3 -> 0, ETH E=129 and BTC E=130, cold recovery and both target payments")
}
