//go:build xap_account_regtest && xap_plan_chain && xap_m_account_research && xap_m_compact && xap_m_plan_a && (darwin || linux)

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"slices"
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
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
)

// Reverse registration order deliberately differs from both signed orders.
// One fee and two asset debits per source, independent delivery per P:n.
func TestAccountPlanMRows(t *testing.T) {
	ctx, net := t.Context(), &btc.RegressionNetParams
	r, prover := startJointPlan(t)
	n, g, f := r.native, r.g, r.f
	terms := acctTerms("xapbirch", 25)
	deploy := planLocalMint(t, r, terms).HostTxID()
	btcLock, err := f.host.BTCMInvoice(r.x)
	planOK(t, err)
	basket := func(gas, birch int64) []xap.BTCJointAmount {
		rows := []xap.BTCJointAmount{{Ticker: "gas", Amount: acctGas(gas)}}
		if birch > 0 {
			rows = append(rows, xap.BTCJointAmount{Ticker: terms.Ticker, Amount: big.NewInt(birch)})
		}
		return rows
	}
	debits := basket(60, 25)
	for j, a := range debits {
		base := acctReq(r.spend, accountbtc.Instruction{})
		req, err := r.c.PrepareBTCM(ctx, f.host, prover, xap.BTCMRequest{Mode: account.ToM, Ticker: a.Ticker,
			Recipient: btcLock, Amount: a.Amount, GasFee: acctGas(20), Funding: base.Funding, Budget: base.Budget})
		planOK(t, err)
		tx, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req)
		planOK(t, err)
		checkAcctFee(t, sendAcct(t, f, r.c, tx, 129+j), acctGas(20), true)
		r.spend = acctChange(t, f, tx)
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	status, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	to, err := f.host.ETHMInvoice(x, status.Instance, g.network.Genesis)
	planOK(t, err)
	one, err := xap.ETHJointRecipient(status, to, 2)
	planOK(t, err)
	payer, err := r.c.RestoreBTCM(ctx, f.host, prover)
	planOK(t, err)
	offer, err := r.c.OfferBTCJoint(ctx, f.host, prover, payer, debits)
	planOK(t, err)
	pay := xap.BTCJointRequest{Funding: []xap.BTCJointFunding{{Address: f.addr, Count: 2, Inputs: acctReq(r.spend, accountbtc.Instruction{}).Funding}},
		Recipients: []xap.BTCJointRecipient{one, one}, GasFee: acctGas(440),
		Budget: xap.BitcoinFeeBudget{FeeSat: 8000, MaxFeeSat: 8000, MinChangeSat: 330}}
	draft, err := r.c.AssembleBTCJoint(ctx, pay, []*xap.BTCJointOffer{offer}, [][]xap.BTCJointAmount{basket(35, 10), basket(25, 15)})
	planOK(t, err)
	planOK(t, r.c.SignBTCJoint(ctx, f.host, draft, pay, payer, debits, nil))
	tx, err := r.c.FinishBTCJoint(ctx, draft)
	planOK(t, err)
	e := sendAcct(t, f, r.c, tx, 131)
	checkAcctFee(t, e, acctGas(440), true)
	check := func(res account.Result, entries, proofBytes int) {
		t.Helper()
		if res.Private == nil || res.Private.Credit != nil || res.Private.Debit != nil || len(res.Changes) != 1 || res.Outcomes[0].Ticker != "" {
			t.Fatal("unexpected public principal or source credit")
		}
		i := res.Private.Statement.Intent
		ids, err := m.JointMarkers(i)
		planOK(t, err)
		if !i.ForeignM() || len(ids) != 2 || ids[0] == ids[1] || len(i.Joint.Recipients) != entries || len(i.Proof) != proofBytes {
			t.Fatal("wrong private output count, independent markers or packed proofs")
		}
	}
	check(e.Result, 2, 800)
	empty, err := r.c.RestoreBTCM(ctx, f.host, prover)
	planOK(t, err)
	if empty.Balance(r.id).Sign() != 0 || empty.Balance(deploy).Sign() != 0 {
		t.Fatal("foreign receipts returned to the source")
	}
	page, err := r.c.ETHMDeposits(ctx, to.Address, nil, 1)
	planOK(t, err)
	if page.Total != 2 || len(page.Rows) != 1 || page.Next == nil || page.Rows[0].Delivered() || page.Rows[0].Index != 0 {
		t.Fatal("first private registration page")
	}
	second, err := r.c.ETHMDeposits(ctx, to.Address, page.Next, 1)
	planOK(t, err)
	if len(second.Rows) != 1 || second.Next != nil || second.Rows[0].Index != 1 || second.Rows[0].Event.TxID != e.TxID {
		t.Fatal("second private registration page")
	}
	src := second.Rows[0]
	if len(src.Markers) != 2 || len(src.Body.Outputs) != 2 || src.Body.Outputs[1].EntryCount != 2 || len(src.Body.Outputs[1].PublicAssets) != 0 ||
		bytes.Contains(tx.Bytes(), []byte(terms.Ticker)) {
		t.Fatal("missing destination or disclosed asset")
	}
	t.Logf("BTC M 2 debits / 4 credits: proofs 512 B, Proofs field %d B, XAP payload %d B, added %d B, signed %d B",
		len(e.Result.Private.Statement.Intent.Proof), src.PayloadBytes, src.AddedBytes, len(tx.Bytes()))
	r.spend = acctChange(t, f, tx)
	plain := payPlanItem(t, r, 131, true, "", []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(650)}})
	claimPlanItem(t, r, plain, "")
	for _, id := range []uint32{1, 0} {
		anchor, err := src.Anchor(id)
		planOK(t, err)
		member := sendPlanAnchor(t, r, anchor, false)
		n.accept(t, r.replay(t), n.templates(t, n.pool)(anchor))
		n.pool.RemoveTransaction(member, false)
		r.replay(t)
		got, err := r.c.BTCExport(ctx, e.TxID)
		planOK(t, err)
		if _, err := got.Anchor(id); !errors.Is(err, indexapi.ErrChanged) {
			t.Fatal("registered row was reusable")
		}
		if id == 1 && !slices.Equal(got.Unregistered(), []uint32{0}) || id == 0 && len(got.Unregistered()) != 0 {
			t.Fatal("one registration consumed a sibling")
		}
	}
	r.ethThrough(t, 129)
	r.replay(t)
	end, err := r.c.RestoreETHM(ctx, f.host, prover)
	planOK(t, err)
	if _, err = end.Spendable(deploy); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("E reused for ETH spend: %v", err)
	}
	n.confirm(t, r.replay(t))
	r.replay(t)
	keys, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, x.Universe)
	planOK(t, err)
	defer keys.Clear()
	view, err := r.c.ViewETHM(ctx, to.Address, keys, prover)
	planOK(t, err)
	verifyOrder := func(items []xap.BTCMMovement, host string, ordinals []uint32, amounts []*big.Int) {
		t.Helper()
		if len(items) != len(ordinals) {
			t.Fatalf("got %d private credits want %d", len(items), len(ordinals))
		}
		for j, item := range items {
			if item.TxID != host || !item.Incoming || item.Ordinal != ordinals[j] || item.Amount.Cmp(amounts[j]) != 0 {
				t.Fatalf("wrong signed position or amount at %d", j)
			}
		}
	}
	verifyOrder(view.Movements, e.TxID, []uint32{2, 3, 0, 1}, []*big.Int{acctGas(25), big.NewInt(15), acctGas(35), big.NewInt(10)})
	disclosure, err := r.c.DiscloseETHM(ctx, to.Address, keys, prover, view.Movements[1])
	planOK(t, err)
	planOK(t, r.c.VerifyETHMDisclosure(ctx, disclosure))
	other := *disclosure
	other.Item.Ordinal = 1
	if r.c.VerifyETHMDisclosure(ctx, &other) == nil {
		t.Fatal("disclosure opened another registration")
	}
	covered, err := r.c.RestoreETHM(ctx, f.host, prover)
	planOK(t, err)
	if covered.Balance(r.id).Cmp(acctGas(60)) != 0 || covered.Balance(deploy).Cmp(big.NewInt(25)) != 0 {
		t.Fatal("ETH credit totals")
	}
	// Seven entries cross a conservation group boundary. No other asset
	// or an extra transaction is needed for the last receipt.
	req := xap.ETHMRequest{Mode: account.JointM, GasFee: acctGas(649), Source: covered, Receipts: []xap.ETHMReceipt{
		{Bitcoin: &btcLock, Assets: basket(12, 10)}, {Bitcoin: &btcLock, Assets: basket(18, 15)}, {Bitcoin: &btcLock, Assets: basket(30, 0)}}}
	if d, err := r.c.PrepareETHM(ctx, f.host, prover, req); !errors.Is(err, xap.ErrETHMPreflight) || d != nil {
		t.Fatalf("charged fewer than three transfers: %v", err)
	}
	req.GasFee = acctGas(650)
	back, err := r.c.PrepareETHM(ctx, f.host, prover, req)
	planOK(t, err)
	ret, err := f.host.SignETHM(ctx, r.c, g.network, prover, back, ethMBudget(0))
	planOK(t, err)
	out := r.sendETHM(t, ret, 130, 650, true)
	check(out.Result, 3, 960)
	if out.From != out.To || len(out.Additional) > 0 || bytes.Contains(ret.Bytes(), []byte(terms.Ticker)) {
		t.Fatal("ETH foreign address or principal exposed as local")
	}
	r.ethThrough(t, 258)
	r.replay(t)
	reverse, err := r.c.ETHExport(ctx, out.TxID)
	planOK(t, err)
	if !slices.Equal(reverse.Unregistered(), []uint32{0, 1, 2}) {
		t.Fatal("ETH did not publish all transfer rows")
	}
	t.Logf("ETH M 2 debits / 5 credits: proofs 640 B, Proofs field %d B, calldata %d B, signed %d B",
		len(out.Result.Private.Statement.Intent.Proof), reverse.PayloadBytes, len(ret.Bytes()))
	for _, id := range []uint32{2, 0, 1} {
		a, err := reverse.Anchor(id)
		planOK(t, err)
		ack, err := r.c.BroadcastETHAnchor(ctx, a)
		planOK(t, err)
		if ack.Result != "submitted" || ack.HostTxID != a.TxHash().String() {
			t.Fatal("wrong registration")
		}
		n.accept(t, r.replay(t), n.templates(t, n.pool)(a))
		n.pool.RemoveTransaction(btcutil.NewTx(a), false)
		r.replay(t)
	}
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 144)
	n.confirm(t, r.replay(t))
	r.replay(t)
	r.dir = t.TempDir()
	r.start(t)
	planOK(t, prover.PlanSystem().ResetIncome())
	r.replay(t)
	wallet, err := xap.NewHostWallet(f.root, 0)
	planOK(t, err)
	viewer := planViewer(t, wallet, keys)
	cold, err := r.c.ViewBTCM(ctx, viewer, prover)
	planOK(t, err)
	var received []xap.BTCMMovement
	for _, v := range cold.Movements {
		if v.BTCAt != 0 {
			if v.BTCAt != 144 {
				t.Fatal("unexpected BTC target height")
			}
			received = append(received, v)
		}
	}
	verifyOrder(received, out.TxID, []uint32{4, 0, 1, 2, 3}, []*big.Int{acctGas(30), acctGas(12), big.NewInt(10), acctGas(18), big.NewInt(15)})
	proof, err := r.c.DiscloseBTCM(ctx, viewer, prover, received[4])
	planOK(t, err)
	planOK(t, r.c.VerifyBTCMDisclosure(ctx, proof))
	planOK(t, r.c.VerifyETHMDisclosure(ctx, disclosure))
	restored, err := r.c.RestoreBTCM(ctx, wallet, prover)
	planOK(t, err)
	if restored.Balance(r.id).Cmp(acctGas(60)) != 0 || restored.Balance(deploy).Cmp(big.NewInt(25)) != 0 {
		t.Fatal("return totals include debited income")
	}
	prev, err := r.c.BTCTransaction(ctx, plain.HostTxID)
	planOK(t, err)
	base := acctReq(acctSpend{prev: prev.Host.Original, vout: 0}, accountbtc.Instruction{})
	planOK(t, restored.PrepareIncome(ctx, account.ToT, deploy))
	reveal, err := r.c.PrepareBTCM(ctx, wallet, prover, xap.BTCMRequest{Source: restored, Mode: account.ToT, DeployID: deploy, Amount: big.NewInt(25),
		Recipient: xap.BTCMInvoice{Address: f.addr}, GasFee: acctGas(25), Funding: base.Funding, Budget: base.Budget})
	planOK(t, err)
	final, err := r.c.SignBTCAccount(ctx, wallet, net, r.x, reveal)
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, final, 145), acctGas(25), true)
	supply, _, err := r.c.AccountSupply(ctx, "gas")
	planOK(t, err)
	if supply.Bitcoin.CollectedFees().Cmp(acctGas(10825)) != 0 || supply.Ethereum.CollectedFees().Cmp(acctGas(650)) != 0 ||
		supply.Bitcoin.NetToM.Cmp(acctGas(60)) != 0 || supply.Ethereum.NetToM.Sign() != 0 {
		t.Fatal("cross-chain fees or net issuance counted twice")
	}
	t.Log("two and three registrations, out-of-order address recovery, cold replay, disclosure, BTC 145 spent all 25 xapbirch")
}
