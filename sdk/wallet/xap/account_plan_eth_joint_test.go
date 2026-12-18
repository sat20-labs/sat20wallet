//go:build xap_account_regtest && xap_plan_chain && xap_m_account_research && xap_m_compact && xap_m_plan_a && (darwin || linux)

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
)

func startJointPlan(t *testing.T) (*planChainRun, *m.SnapshotSystem) {
	t.Helper()
	sys := regtestIncomeSystem(t)
	conv, err := m.NewSnapshotSystem(1)
	planOK(t, err)
	prover, err := sys.PlanJoint(conv)
	planOK(t, err)
	verifier, err := m.ReadPlanVerifier(prover.VerifierBytes())
	planOK(t, err)
	r := planFunded(t, verifier, 1, newPlanPOS(t))
	return r, prover
}

// One authorized ETH payer, two assets, two offline recipients. The second
// account never occurs as the host destination of a private transfer.
func TestAccountPlanETHJoint(t *testing.T) {
	ctx := t.Context()
	r, prover := startJointPlan(t)
	g, n, alice := r.g, r.native, r.f.host
	terms := acctTerms("xapbirch", 25)
	deploy := planLocalMint(t, r, terms).HostTxID()
	n.confirm(t, r.replay(t))
	deposit := payPlanItem(t, r, 128, true, "", []txcore.TieredPublicAsset{
		{Ticker: "gas", Amount: acctGas(300), Precision: acctGasPrec},
		{Ticker: terms.Ticker, Amount: big.NewInt(25), Precision: terms.Precision}})
	claimPlanItem(t, r, deposit, "")
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	status, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	_, bob, _ := offlineAccountReader(t)
	_, carol, readC := offlineAccountReader(t)
	invoice := func(w *xap.HostWallet) xap.ETHMInvoice {
		t.Helper()
		i, err := w.ETHMInvoice(x, status.Instance, g.network.Genesis)
		planOK(t, err)
		return i
	}
	a, b, c := invoice(alice), invoice(bob()), invoice(carol())
	g.fundETHM(t, c.Address)
	r.ethThrough(t, 129)
	r.replay(t)
	// Give the second account the public fee for its eventual conversion.
	plain, err := alice.SignETHAccount(ctx, r.c, g.network, x, c.Address, accounteth.Instruction{
		Operation: envelope.Transfer, GasFee: acctGas(15), Assets: []txcore.TieredPublicAsset{
			{Ticker: "gas", Amount: acctGas(25), Precision: acctGasPrec}}}, ethMBudget(0))
	planOK(t, err)
	r.sendETHM(t, plain, 130, 15, true)
	sign := func(w *xap.HostWallet, req xap.ETHMRequest, advance uint64) *xap.SignedEthereumCarrier {
		t.Helper()
		d, err := r.c.PrepareETHM(ctx, w, prover, req)
		planOK(t, err)
		q := d.Quote()
		nonce, err := indexapi.DecimalUint(q.Nonce)
		planOK(t, err)
		if advance != 0 {
			r.ethThrough(t, advance)
			r.replay(t)
		}
		gas, err := indexapi.DecimalUint(q.EstimatedGas)
		planOK(t, err)
		budget := ethMBudget(nonce)
		budget.GasLimit = gas
		budget.MaxFeeWei = new(big.Int).Mul(new(big.Int).SetUint64(gas), budget.MaxFeePerGas)
		tx, err := w.SignETHM(ctx, r.c, g.network, prover, d, budget)
		planOK(t, err)
		return tx
	}
	for j, row := range []xap.BTCJointAmount{{DeployID: r.id, Amount: acctGas(100)}, {DeployID: deploy, Amount: big.NewInt(25)}} {
		tx := sign(alice, xap.ETHMRequest{Mode: account.ToM, DeployID: row.DeployID, Amount: row.Amount, GasFee: acctGas(20), Recipient: a}, 0)
		r.sendETHM(t, tx, 131+uint64(j), 20, true)
	}
	r.ethThrough(t, 133)
	n.confirm(t, r.replay(t))
	r.replay(t)
	source, err := r.c.RestoreETHM(ctx, alice, prover)
	planOK(t, err)
	if source.ProofRef() == "" {
		t.Fatal("missing covered block")
	}
	req := xap.ETHMRequest{Mode: account.JointM, GasFee: acctGas(40), Source: source, Receipts: []xap.ETHMReceipt{
		{Recipient: b, Assets: []xap.BTCJointAmount{
			{DeployID: deploy, Amount: big.NewInt(10)}, {DeployID: r.id, Amount: acctGas(10)}, {DeployID: r.id, Amount: acctGas(25)}}},
		{Recipient: c, Assets: []xap.BTCJointAmount{
			{DeployID: r.id, Amount: acctGas(25)}, {DeployID: deploy, Amount: big.NewInt(15)}}},
	}}
	reject := func(v xap.ETHMRequest, preflight bool) {
		t.Helper()
		d, err := r.c.PrepareETHM(ctx, alice, prover, v)
		if d != nil || err == nil || preflight && !errors.Is(err, xap.ErrETHMPreflight) {
			t.Fatalf("invalid joint draft: %v", err)
		}
	}
	bad := req
	bad.GasFee = acctGas(39)
	reject(bad, true)
	bad = req
	bad.Receipts = slices.Clone(req.Receipts)
	bad.Receipts[1].Recipient.Signature = b.Signature
	reject(bad, false)
	bad.Receipts[1] = req.Receipts[1]
	bad.Receipts[1].Assets = slices.Clone(req.Receipts[1].Assets)
	bad.Receipts[1].Assets[1].Amount = big.NewInt(16)
	reject(bad, true)

	// Recheck the original root against a newer tip before signing.
	signed := sign(alice, req, 134)
	e := r.sendETHM(t, signed, 135, 40, true)
	var original types.Transaction
	planOK(t, original.UnmarshalBinary(signed.Bytes()))
	if e.Result.Private == nil || len(e.Result.Changes) != 1 || len(e.Result.Outcomes) != 1 || e.Result.Outcomes[0].Ticker != "" ||
		e.To != hex.EncodeToString(b.Address[:]) || !slices.Equal(e.Additional, []string{hex.EncodeToString(c.Address[:])}) {
		t.Fatal("private principal appeared in T postings or changed route")
	}
	i := e.Result.Private.Statement.Intent
	if i.Ref != source.ProofRef() || i.Mode != account.JointM || i.Amount != nil || i.Joint == nil || len(i.Joint.Payers) != 1 ||
		i.Joint.Payers[0].Count != 2 || len(i.Joint.Recipients) != 2 || i.Joint.Recipients[0].Count != 2 || i.Joint.Recipients[1].Count != 2 ||
		bytes.Contains(original.Data(), []byte(terms.Ticker)) {
		t.Fatal("changed proof shape, ref or private basket")
	}
	ids, err := m.JointMarkers(i)
	planOK(t, err)
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatal("expected two independent debits")
	}
	if len(i.Proof) != 800 || len(original.Data()) >= 1727 || len(signed.Bytes()) >= 1843 {
		t.Fatal("packed proof failed to reduce the original one-payer two-receipt sample")
	}
	t.Logf("ETH 135, one M payer, two receipts, two assets, fee 40 GAS, proofs 512 B, Proofs field %d B, XAP calldata %d B, signed host %d B",
		len(i.Proof), len(original.Data()), len(signed.Bytes()))

	// Use a distinct, independently signed host transaction to submit
	// the same private debit state. Only the new fee may be posted.
	repeat, err := alice.SignEthereumIntent(ctx, types.NewTx(&types.DynamicFeeTx{ChainID: g.network.ChainID, Nonce: original.Nonce() + 1,
		To: original.To(), Value: new(big.Int), Data: original.Data(), Gas: original.Gas(), GasTipCap: original.GasTipCap(), GasFeeCap: original.GasFeeCap()}), signed.MaxFeeWei())
	planOK(t, err)
	second := r.sendETHM(t, repeat, 136, 40, false)
	if second.Result.FeeFailure != "" || len(second.Result.Outcomes) != 1 || second.Result.Outcomes[0].Reason != "invalid joint payment" {
		t.Fatal("expected a stale joint debit after valid fee payment")
	}

	// A new wallet recovers the later receipt by address, without an
	// original draft. Its two entries have different disclosure ordinals.
	r.dir = t.TempDir()
	r.reopenNative(t)
	k := readC(true)
	defer k.Clear()
	report, err := r.c.ViewETHM(ctx, c.Address, k, prover)
	planOK(t, err)
	if len(report.Movements) != 2 || len(report.Holdings) != 2 {
		t.Fatal("lost or duplicated a private receipt")
	}
	for j, item := range report.Movements {
		if item.TxID != e.TxID || !item.Incoming || item.Mode != account.JointM || uint64(item.Ordinal) != uint64(j) ||
			item.DeployID != []string{r.id, deploy}[j] || item.Amount.Cmp([]*big.Int{acctGas(25), big.NewInt(15)}[j]) != 0 {
			t.Fatalf("wrong receipt %d", j)
		}
	}
	disclosure, err := r.c.DiscloseETHM(ctx, c.Address, k, prover, report.Movements[1])
	planOK(t, err)
	planOK(t, r.c.VerifyETHMDisclosure(ctx, disclosure))
	wrong := *disclosure
	wrong.Item.Ordinal = 0
	if err := r.c.VerifyETHMDisclosure(ctx, &wrong); err == nil {
		t.Fatal("one disclosure opened a sibling receipt")
	}
	restored, err := r.c.RestoreETHM(ctx, carol(), prover)
	planOK(t, err)
	back := sign(carol(), xap.ETHMRequest{Mode: account.ToT, Source: restored, Recipient: xap.ETHMInvoice{Address: c.Address},
		Ticker: terms.Ticker, Amount: big.NewInt(15), GasFee: acctGas(25)}, 0)
	r.sendETHM(t, back, 137, 25, true)
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	for _, run := range []*planChainRun{r, peer} {
		planOK(t, run.c.VerifyETHMDisclosure(ctx, disclosure))
		for _, want := range []struct {
			wallet     *xap.HostWallet
			gas, birch int64
		}{{alice, 40, 0}, {bob(), 35, 10}, {carol(), 25, 0}} {
			state, err := run.c.RestoreETHM(ctx, want.wallet, prover)
			planOK(t, err)
			if state.Balance(r.id).Cmp(acctGas(want.gas)) != 0 || state.Balance(deploy).Cmp(big.NewInt(want.birch)) != 0 {
				t.Fatal("joint replay changed balances")
			}
		}
		for _, v := range []struct {
			ticker               string
			fee, public, private *big.Int
		}{
			{"gas", acctGas(160), acctGas(40), acctGas(100)}, {terms.Ticker, new(big.Int), big.NewInt(15), big.NewInt(10)}} {
			s, _, err := run.c.AccountSupply(ctx, v.ticker)
			planOK(t, err)
			if s.Ethereum.CollectedFees().Cmp(v.fee) != 0 || s.Ethereum.Spendable.Cmp(v.public) != 0 || s.Ethereum.NetToM.Cmp(v.private) != 0 {
				t.Fatal("ETH aggregate supply or cumulative fees changed")
			}
		}
		hist, err := run.c.ETHTHistory(ctx, a.Address, "gas", nil, indexapi.MaxItems)
		planOK(t, err)
		if hist.Next != nil || hist.Balance == nil || hist.Balance.Spendable.Cmp(acctGas(40)) != 0 {
			t.Fatal("public T fees and principal do not reconcile")
		}
	}
	t.Log("after replay: 40 T, 100 M, 160 fees in GAS; 10 M and 15 T birch; later recipient converted the full 15")
}
