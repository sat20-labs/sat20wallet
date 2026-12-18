//go:build xap_account_regtest && xap_plan_chain && xap_m_account_research && xap_m_compact && xap_m_plan_a && (darwin || linux)

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"testing"

	btc "github.com/btcsuite/btcd/chaincfg"
	eth "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
	"github.com/sat20-labs/xaplib/wire"
)

func TestAccountPlanETHM(t *testing.T) {
	ctx := t.Context()
	r, prover := startETHM(t)
	n, g, f := r.native, r.g, r.f
	// One additional BTC deployment gives the same ETH owner two real
	// holdings. Both arrive in a single registered basket.
	cedar := acctTerms("xapcedar", 25)
	reg := planLocalMint(t, r, cedar)
	n.confirm(t, r.replay(t))
	src := payPlanItem(t, r, 128, true, "", []txcore.TieredPublicAsset{
		{Ticker: "gas", Amount: acctGas(190), Precision: acctGasPrec},
		{Ticker: cedar.Ticker, Amount: big.NewInt(25), Precision: cedar.Precision},
	})
	claimPlanItem(t, r, src, "")
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	_, bob := offlineBTCAccount(t)
	alice := func() *xap.HostWallet {
		w, err := xap.NewHostWallet(f.root, 0)
		planOK(t, err)
		return w
	}
	status, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	domain, err := accounteth.HistoryDomain(status.Instance, g.network.Genesis)
	planOK(t, err)
	other := domain
	other[0] ^= 1
	a, err := alice().ETHMInvoice(x, status.Instance, g.network.Genesis)
	planOK(t, err)
	b, err := bob().ETHMInvoice(x, status.Instance, g.network.Genesis)
	planOK(t, err)
	if a.Address != g.payer || a.Address == b.Address ||
		accounteth.CheckInvoice(x, other, b.Address, b.View, b.Signature) == nil ||
		accounteth.CheckInvoice(x, domain, a.Address, b.View, b.Signature) == nil ||
		accounteth.CheckInvoice(x, domain, b.Address, a.View, b.Signature) == nil {
		t.Fatal("ETH invoice did not bind the address and view")
	}
	g.fundETHM(t, b.Address)
	r.ethThrough(t, 129)
	restore := func(w *xap.HostWallet, want int64) *xap.ETHMAccount {
		t.Helper()
		got, err := r.c.RestoreETHM(ctx, w, prover)
		planOK(t, err)
		if got.Balance(r.id).Cmp(acctGas(want)) != 0 {
			t.Fatalf("restored ETH M balance differs from %d GAS", want)
		}
		return got
	}
	reconcile := func(ta, tb, private, fees int64) {
		t.Helper()
		s, heads, err := r.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if s.Ethereum.NetToM.Cmp(acctGas(private)) != 0 || s.Ethereum.CollectedFees().Cmp(acctGas(fees)) != 0 ||
			s.Ethereum.Spendable.Cmp(acctGas(ta+tb)) != 0 || ta+tb+private+fees != 190 {
			t.Fatal("ETH principal, private net and public fees do not reconcile")
		}
		for who, want := range map[[20]byte]int64{a.Address: ta, b.Address: tb} {
			h, err := r.c.ETHTHistory(ctx, who, "gas", nil, indexapi.MaxItems)
			planOK(t, err)
			if h.Heads != heads || h.Next != nil || h.Balance == nil || h.Balance.Spendable.Cmp(acctGas(want)) != 0 {
				t.Fatalf("signed T statement differs from %d GAS", want)
			}
		}
	}
	req := xap.ETHMRequest{Mode: account.ToM, DeployID: r.id, Amount: acctGas(100), GasFee: acctGas(20), Recipient: b}
	if d, err := r.c.PrepareETHM(ctx, bob(), prover, req); !errors.Is(err, xap.ErrETHMPreflight) || d != nil {
		t.Fatalf("host ETH alone authorized a private payment: %v", err)
	}
	op := accounteth.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15),
		Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(25), Precision: acctGasPrec}}}
	plain, err := alice().SignETHAccount(ctx, r.c, g.network, x, b.Address, op, ethMBudget(0))
	planOK(t, err)
	r.sendETHM(t, plain, 130, 15, true)
	var public types.Transaction
	planOK(t, public.UnmarshalBinary(plain.Bytes()))
	planETHBytes(t, "ETH T", &public)
	reconcile(150, 25, 0, 15)
	pay := func(w *xap.HostWallet, req xap.ETHMRequest, at uint64, fee int64) (*xap.SignedEthereumCarrier, indexapi.ETHEvent) {
		t.Helper()
		draft, err := r.c.PrepareETHM(ctx, w, prover, req)
		planOK(t, err)
		q := draft.Quote()
		nonce, err := indexapi.DecimalUint(q.Nonce)
		planOK(t, err)
		gas, err := indexapi.DecimalUint(q.EstimatedGas)
		planOK(t, err)
		if tx, err := w.SignETHM(ctx, r.c, g.network, prover, draft, ethMBudget(nonce+1)); !errors.Is(err, indexapi.ErrChanged) || tx != nil {
			t.Fatal("changed ETH nonce reached signer")
		}
		if req.Mode == account.SendM {
			// Advance the canonical host after proof preparation without
			// consuming this nonce or changing the available principal.
			r.ethThrough(t, at-1)
		}
		tx, err := w.SignETHM(ctx, r.c, g.network, prover, draft, ethMBudget(nonce))
		planOK(t, err)
		e := r.sendETHM(t, tx, at, fee, true)
		if e.Result.Private == nil || e.Result.Private.Statement.Intent.Mode != req.Mode || gas != e.GasUsed {
			t.Fatalf("mode or actual host gas differs at %d", at)
		}
		var signed types.Transaction
		planOK(t, signed.UnmarshalBinary(tx.Bytes()))
		t.Logf("ETH height=%d mode=%d XAP calldata=%d B signed host=%d B gasUsed=%d", at, req.Mode, len(signed.Data()), len(tx.Bytes()), gas)
		return tx, e
	}
	req.Recipient = a
	pay(alice(), req, 131, 20)
	reconcile(30, 25, 100, 35)
	uncovered := restore(alice(), 100)
	if amount, err := uncovered.Spendable(r.id); !errors.Is(err, indexapi.ErrNotReady) || amount != nil || uncovered.ProofRef() != "" {
		t.Fatal("uncovered income was spendable")
	}
	uncertified := indexapi.TransactionBlock{Height: 131, Hash: indexapi.Hex(uncovered.Heads().Ethereum.Hash)}
	if got, err := r.c.RestoreETHMBlock(ctx, alice(), prover, uncertified); got != nil || !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("ETH block acquired a proof before native coverage: %v", err)
	}
	// The newest covered position must be an empty block, not the last
	// transaction involving this address.
	r.ethThrough(t, 132)
	n.confirm(t, r.replay(t))
	r.replay(t)
	srcM := restore(alice(), 100)
	empty, coverage := srcM.ProofPosition()
	height, hash := coverage.Block()
	if srcM.ProofRef() == "" || empty.Height != 132 || empty.Hash != indexapi.Hex(srcM.Heads().Ethereum.Hash) ||
		height != n.tip().Height || hash != n.tip().Hash || coverage.Boundary() != 260 || !coverage.Covers(empty.Height) {
		t.Fatal("wrong ETH block end or first covering native observation")
	}
	req.Mode, req.Source, req.GasFee, req.Recipient = account.SendM, srcM, acctGas(30), b
	original, paid := pay(alice(), req, 134, 30)
	i := paid.Result.Private.Statement.Intent
	if i.RootAt != 132 || i.Prior || i.Ref != srcM.ProofRef() || i.Index != 0 || i.Amount != nil || i.Count != 1 || len(i.Proof) != 256 ||
		len(paid.Result.Changes) != 1 || paid.Result.Outcomes[0].Ticker != "" {
		t.Fatal("ETH M payment disclosed a holding or charged public principal")
	}
	reconcile(0, 25, 100, 65)
	keys, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, x.Universe)
	planOK(t, err)
	view := &xap.PersonalKeys{Universe: x.Universe, ViewSecret: keys.ViewSecret}
	keys.Clear()
	history, err := r.c.ViewETHM(ctx, a.Address, view, prover)
	defer view.Clear()
	planOK(t, err)
	if len(history.Holdings) != 0 || len(history.Movements) != 2 || !history.Movements[0].Incoming ||
		history.Movements[1].Incoming || history.Movements[1].TxID != paid.TxID ||
		history.Movements[0].Amount.Cmp(acctGas(100)) != 0 || history.Movements[1].Amount.Cmp(acctGas(100)) != 0 {
		t.Fatal("view-only ETH recovery did not match confirmed income and debit")
	}
	for _, item := range history.Movements {
		d, err := r.c.DiscloseETHM(ctx, a.Address, view, prover, item)
		planOK(t, err)
		planOK(t, r.c.VerifyETHMDisclosure(ctx, d))
		other := *d
		other.Item.Amount = acctGas(99)
		if err := r.c.VerifyETHMDisclosure(ctx, &other); err == nil {
			t.Fatal("accepted an incorrect disclosed ETH amount")
		}
		other = *d
		other.Blind[31] ^= 1
		if err := r.c.VerifyETHMDisclosure(ctx, &other); err == nil {
			t.Fatal("accepted an incorrect ETH opening")
		}
		other = *d
		other.Item.Incoming = !item.Incoming
		if err := r.c.VerifyETHMDisclosure(ctx, &other); err == nil {
			t.Fatal("accepted the opposite ETH direction")
		}
	}
	view.Clear()
	// Selecting the previous empty block must reproduce its reference,
	// while still applying the subsequent canonical debit.
	older, err := r.c.RestoreETHMBlock(ctx, alice(), prover, empty)
	planOK(t, err)
	selected, coveredBy := older.ProofPosition()
	if selected != empty || coveredBy != coverage || older.ProofRef() != srcM.ProofRef() ||
		older.Heads().Ethereum.Height != paid.Height || older.Balance(r.id).Sign() != 0 {
		t.Fatal("restoring an empty block changed its proof or lost the later ETH debit")
	}
	if amount, err := older.Spendable(r.id); amount != nil || !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("restoring an empty block made the old debit version spendable: %v", err)
	}
	restore(alice(), 0)
	dstM := restore(bob(), 100)
	if dstM.ProofRef() == "" || dstM.ProofRef() == srcM.ProofRef() {
		t.Fatal("ETH debit and receipt did not advance the history")
	}
	// A later unrelated BTC registration must not alter ETH 132 or 134.
	source, err := r.c.BTCTransaction(ctx, src.HostTxID)
	planOK(t, err)
	term := acctTerms("amber", 25)
	deploy, err := r.c.SignBTCAccount(ctx, f.host, &btc.RegressionNetParams, r.x, acctReq(acctSpend{prev: source.Host.Original, vout: 0},
		accountbtc.Instruction{Operation: envelope.Deploy, Terms: &term, GasFee: acctGas(10000)}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, deploy, 136), acctGas(10000), true)
	req.Mode, req.Source, req.GasFee, req.Recipient = account.ToT, dstM, acctGas(25), xap.ETHMInvoice{Address: a.Address}
	if fresh := restore(bob(), 100); fresh.ProofRef() != dstM.ProofRef() || fresh.Heads() == dstM.Heads() {
		t.Fatal("unrelated BTC deployment changed an existing ETH history root")
	}
	// Keep the original recovery. Prepare must check its reference on
	// the new view without silently replacing it with newer income.
	back, out := pay(bob(), req, 135, 25)
	if out.Result.Private.Statement.Intent.Ref != dstM.ProofRef() {
		t.Fatal("an unrelated deployment forced a different ETH reference")
	}
	reconcile(100, 0, 0, 90)
	detachedState := restore(bob(), 0)
	removed, _ := detachedState.ProofPosition()
	if removed.Height != out.Height || removed.Hash != out.BlockHash || detachedState.ProofRef() == "" {
		t.Fatal("missing ETH reference before the fork")
	}

	// A second genuine host signature cannot spend the same debit twice.
	// This temporary branch pays the legitimate fee for a failed business.
	var prev types.Transaction
	planOK(t, prev.UnmarshalBinary(original.Bytes()))
	repeat, err := alice().SignEthereumIntent(ctx, types.NewTx(&types.DynamicFeeTx{ChainID: g.network.ChainID, Nonce: prev.Nonce() + 1,
		To: prev.To(), Value: new(big.Int), Data: prev.Data(), Gas: prev.Gas(), GasTipCap: prev.GasTipCap(), GasFeeCap: prev.GasFeeCap()}), ethMBudget(0).MaxFeeWei)
	planOK(t, err)
	failed := r.sendETHM(t, repeat, 136, 30, false)
	if failed.Result.FeeFailure != "" || len(failed.Result.Outcomes) != 1 || failed.Result.Outcomes[0].Reason != "invalid M proof" {
		t.Fatal("duplicate ETH debit failed for an unrelated reason")
	}
	reconcile(70, 0, 0, 120)
	restore(bob(), 0)
	var ignored any
	regtestRPC(t, g.url, "debug_setHead", []any{fmt.Sprintf("0x%x", paid.Height)}, false, &ignored)
	r.ethThrough(t, 136)
	for _, detached := range []string{out.TxID, failed.TxID} {
		if _, err := r.c.ETHEvent(ctx, detached); !errors.Is(err, indexapi.ErrNotFound) {
			t.Fatalf("detached ETH effect remained visible: %v", err)
		}
	}
	reconcile(0, 25, 100, 65)
	restore(bob(), 100)
	if a, err := r.c.RestoreETHMBlock(ctx, bob(), prover, removed); a != nil || !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("replaced ETH block selected the new branch at the same height: %v", err)
	}
	if a, err := r.c.RestoreETHMAt(ctx, bob(), prover, detachedState.ProofRef()); a != nil || !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("detached ETH reference remained selectable: %v", err)
	}
	// The signed payment still cites the surviving common ancestor. A
	// new draft from the detached wallet view cannot switch to it silently.
	stale := req
	stale.Source = detachedState
	if d, err := r.c.PrepareETHM(ctx, bob(), prover, stale); d != nil || !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("detached ETH reference reached proof preparation: %v", err)
	}
	again := r.sendETHM(t, back, 137, 25, true)
	if again.TxID != out.TxID || again.BlockHash == out.BlockHash {
		t.Fatal("ETH rollback did not release the detached debit marker")
	}
	reconcile(100, 0, 0, 90)
	r.dir = t.TempDir()
	r.start(t)
	// Drop only the local prover's ephemeral income credentials. The
	// canonical transactions must restore the original debit as well.
	planOK(t, prover.PlanSystem().ResetIncome())
	reconcile(100, 0, 0, 90)
	before := restore(alice(), 0)
	restore(bob(), 0)

	// A new GAS credit must preserve the debit of 100. The second
	// deployment starts its own debit history on the same account.
	req = xap.ETHMRequest{Mode: account.ToM, DeployID: r.id, Amount: acctGas(5), GasFee: acctGas(20), Recipient: a}
	pay(alice(), req, 138, 20)
	late := xap.ETHMRequest{Mode: account.SendM, Source: before, DeployID: r.id, Amount: acctGas(5), GasFee: acctGas(30), Recipient: b}
	if d, err := r.c.PrepareETHM(ctx, alice(), prover, late); d != nil || !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("later GAS income funded an earlier ETH reference: %v", err)
	}
	req.DeployID, req.Amount = reg.HostTxID(), big.NewInt(25)
	pay(alice(), req, 139, 20)
	both := restore(alice(), 5)
	if both.ProofRef() == "" || both.Balance(req.DeployID).Cmp(big.NewInt(25)) != 0 {
		t.Fatal("missing second holding on the shared ETH reference")
	}
	reconcile(55, 0, 5, 130)
	req.Mode, req.Source, req.GasFee, req.Recipient = account.ToT, both, acctGas(25), xap.ETHMInvoice{Address: b.Address}
	req.Amount = big.NewInt(26)
	if d, err := r.c.PrepareETHM(ctx, alice(), prover, req); d != nil || !errors.Is(err, xap.ErrETHMPreflight) {
		t.Fatalf("other holdings covered an insufficient ETH M balance: %v", err)
	}
	req.Amount = big.NewInt(10)
	_, converted := pay(alice(), req, 140, 25)
	second := converted.Result.Private.Statement.Intent
	if second.Ref != both.ProofRef() || converted.Result.Outcomes[0].Ticker != cedar.Ticker || second.Amount.Cmp(req.Amount) != 0 {
		t.Fatal("wrong ETH conversion holding or reference")
	}
	reconcile(30, 0, 5, 155)
	// The live balance still covers another 10 and the fee. Only the
	// already-used debit version makes the old reference unusable here.
	after := restore(alice(), 5)
	left, err := after.Spendable(req.DeployID)
	planOK(t, err)
	if left.Cmp(big.NewInt(15)) != 0 || after.ProofRef() == both.ProofRef() {
		t.Fatal("wrong ETH debit or remaining spendable balance")
	}
	if d, err := r.c.PrepareETHM(ctx, alice(), prover, req); d != nil || !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("stale version of the debited ETH holding reached signing: %v", err)
	}
	// Recover by reference on a fresh wallet. Only the asset spent at
	// height 140 needs a newer reference for its next payment.
	pinned, err := r.c.RestoreETHMAt(ctx, alice(), prover, both.ProofRef())
	planOK(t, err)
	point, _ := pinned.ProofPosition()
	ready, err := pinned.Spendable(r.id)
	planOK(t, err)
	if point.Height != 139 || point.Hash != indexapi.Hex(both.Heads().Ethereum.Hash) || pinned.Heads() != after.Heads() ||
		pinned.ProofRef() != both.ProofRef() || ready.Cmp(acctGas(5)) != 0 || pinned.Balance(reg.HostTxID()).Cmp(big.NewInt(15)) != 0 {
		t.Fatal("restoring the chosen ETH reference changed either balance or the selected proof")
	}
	if amount, err := pinned.Spendable(reg.HostTxID()); amount != nil || !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("explicit ETH selection revived a consumed debit version: %v", err)
	}
	late.Source = pinned
	last, delivered := pay(alice(), late, 141, 30)
	final := delivered.Result.Private.Statement.Intent
	var host types.Transaction
	planOK(t, host.UnmarshalBinary(last.Bytes()))
	oldGas, err := m.PlanPayment(i)
	planOK(t, err)
	otherAsset, err := m.PlanPayment(second)
	planOK(t, err)
	newGas, err := m.PlanPayment(final)
	planOK(t, err)
	if final.Ref != both.ProofRef() || final.Amount != nil || final.Index != 0 || delivered.Result.Outcomes[0].Ticker != "" ||
		oldGas.NF == newGas.NF || otherAsset.NF == oldGas.NF || otherAsset.NF == newGas.NF ||
		final.RootAt != 139 || !final.Prior || len(final.Proof) != len(i.Proof) || len(prev.Data())-len(host.Data()) != 32+len(b.Signature) {
		t.Fatal("unrelated ETH debit changed the GAS reference, proof size, invoice reuse or debit marker sequence")
	}
	firstWire := planETHBytes(t, "ETH SendM first", &prev)
	lastWire := planETHBytes(t, "ETH SendM bound", &host)
	if !bytes.Equal(firstWire.Authorization, b.Signature) || len(lastWire.Authorization) != 0 ||
		len(firstWire.Data) != len(lastWire.Data)+32 || len(firstWire.Proofs) != 256 || len(lastWire.Proofs) != 256 || len(newGas.Proof) != 192 || len(oldGas.Proof) != 192 ||
		bytes.Contains(lastWire.Data, b.View[:]) || bytes.Contains(lastWire.Data, a.View[:]) || bytes.Contains(lastWire.Data, x.Universe[:]) {
		t.Fatal("repeated historical fields in the second ETH transfer")
	}
	// The signed selector is not replaceable by a different reference at
	// replay. An unbound recipient must never acquire its first key here.
	fact, err := accounteth.ResolveHost(x, domain, host.Data(), a.Address, b.Address, host.Nonce(), host.Hash(), delivered.Height, acctMaxData)
	planOK(t, err)
	if fact.Private == nil || fact.Private.Ref != "" || fact.Private.Sender != ([32]byte{}) ||
		fact.Private.Recipient != ([32]byte{}) || fact.Private.RootAt != 139 || !fact.Private.Prior {
		t.Fatal("wire decoder supplied unauthenticated historical data")
	}
	wrongBlock := final
	wrongBlock.RootAt = 132
	if fact.MatchIntent(&wrongBlock) || !fact.MatchIntent(&final) {
		t.Fatal("wrong signed ETH history selector")
	}
	t.Logf("ETH SendM first %d B, bound %d B, pure proof %d B, exact invoice saving %d B", len(prev.Data()), len(host.Data()), len(newGas.Fold)+len(newGas.Proof), len(prev.Data())-len(host.Data()))
	reconcile(0, 0, 5, 185)
	supply, heads, err := r.c.AccountSupply(ctx, cedar.Ticker)
	planOK(t, err)
	statement, err := r.c.ETHTHistory(ctx, b.Address, cedar.Ticker, nil, indexapi.MaxItems)
	planOK(t, err)
	restoredA, restoredB := restore(alice(), 0), restore(bob(), 5)
	if restoredA.Heads() != heads || restoredB.Heads() != heads ||
		statement.Heads != heads || statement.Next != nil || statement.Balance == nil ||
		statement.Balance.Spendable.Cmp(big.NewInt(10)) != 0 || supply.Ethereum.Spendable.Cmp(big.NewInt(10)) != 0 ||
		supply.Ethereum.NetToM.Cmp(big.NewInt(15)) != 0 || supply.Ethereum.CollectedFees().Sign() != 0 ||
		restoredA.Balance(reg.HostTxID()).Cmp(big.NewInt(15)) != 0 || restoredB.Balance(reg.HostTxID()).Sign() != 0 {
		t.Fatal("ETH holdings, private net and public balances do not reconcile independently")
	}
}

func startETHM(t *testing.T) (*planChainRun, *m.SnapshotSystem) {
	t.Helper()
	return startPlanWallets(t, nil)
}
func startPlanWallets(t *testing.T, native *txcore.SemiVerifiers) (*planChainRun, *m.SnapshotSystem) {
	t.Helper()
	sys := regtestIncomeSystem(t)
	conversion, err := m.NewSnapshotSystem(1)
	planOK(t, err)
	prover, err := sys.PlanConversions(conversion)
	planOK(t, err)
	verifier, err := m.ReadPlanVerifier(prover.VerifierBytes())
	planOK(t, err)
	r := planWithNative(t, verifier, 1, newPlanPOS(t), "", native)
	return r, prover
}

// This deployment issues directly on Ethereum. Neither party ever holds
// transparent principal before the beneficiary's later M-to-T payment.
func TestAccountPlanETHMintM(t *testing.T) {
	ctx := t.Context()
	r, prover := startETHM(t)
	n, g, f := r.native, r.g, r.f
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	terms := acctTerms("xapethissue", 25)
	terms.MintMode, terms.SelfMint, terms.MintChain = wire.TierAssetHidden, false, accounteth.Chain
	terms.MintWindow, terms.MintStart, terms.MintEnd = true, 131, 133
	deploy, err := r.c.SignBTCAccount(ctx, f.host, &btc.RegressionNetParams, r.x, acctReq(r.spend,
		accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, deploy, 116), acctGas(10000), true)
	r.spend = acctChange(t, f, deploy)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 122)
	n.confirm(t, r.replay(t))
	item := payPlanItem(t, r, 122, true, "", []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(260), Precision: acctGasPrec}})
	claimPlanItem(t, r, item, "")
	_, bob, read := offlineAccountReader(t)
	s, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	invoice, err := bob().ETHMInvoice(x, s.Instance, g.network.Genesis)
	planOK(t, err)
	g.fundETHM(t, invoice.Address)
	r.ethThrough(t, 129)
	if _, err := r.c.ETHMintBatch(ctx, terms.Ticker); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("batch before signed window: %v", err)
	}
	funds, err := f.host.SignETHAccount(ctx, r.c, g.network, x, invoice.Address, accounteth.Instruction{
		Operation: envelope.Transfer, GasFee: acctGas(15), Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(25), Precision: acctGasPrec}},
	}, ethMBudget(0))
	planOK(t, err)
	r.sendETHM(t, funds, 130, 15, true)
	q, err := r.c.ETHMintBatch(ctx, terms.Ticker)
	planOK(t, err)
	if q.Opening != 130 || q.Height != 131 || q.Asset.TxID != deploy.HostTxID() || q.Amount.Cmp(big.NewInt(25)) != 0 || q.Minimum.Cmp(acctGas(110)) != 0 {
		t.Fatal("wrong ETH private batch or opening")
	}
	req := xap.ETHMRequest{Mode: account.MintM, DeployID: q.Asset.TxID, Amount: q.Amount, GasFee: acctGas(109), Recipient: invoice}
	if d, err := r.c.PrepareETHM(ctx, f.host, prover, req); d != nil || !errors.Is(err, xap.ErrETHMPreflight) {
		t.Fatalf("underpaid M issuance reached signing: %v", err)
	}
	req.GasFee = q.Minimum
	d, err := r.c.PrepareETHM(ctx, f.host, prover, req)
	planOK(t, err)
	signed, err := f.host.SignETHM(ctx, r.c, g.network, prover, d, ethMBudget(1))
	planOK(t, err)
	issue := r.sendETHM(t, signed, 131, 110, true)
	if issue.Operation != envelope.Mint || issue.Result.Private == nil || issue.Result.Private.Debit != nil || len(issue.Result.Changes) != 1 {
		t.Fatal("direct ETH issue charged principal or missed its receipt")
	}
	// A genuine host signature on the next nonce is not a second mint
	// authorization. The independent grant only covered nonce one.
	var tx types.Transaction
	planOK(t, tx.UnmarshalBinary(signed.Bytes()))
	next, err := f.host.SignEthereumIntent(ctx, types.NewTx(&types.DynamicFeeTx{ChainID: g.network.ChainID, Nonce: 2,
		To: tx.To(), Value: new(big.Int), Data: tx.Data(), Gas: tx.Gas(), GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap()}), ethMBudget(2).MaxFeeWei)
	planOK(t, err)
	bad := r.sendETHM(t, next, 132, 110, false)
	if bad.Result.Registration != nil || len(bad.Result.Outcomes) != 1 || bad.Result.Outcomes[0].Reason != "invalid M mint authorization or output" {
		t.Fatal("independent ETH issuance authorization was not checked")
	}
	check := func(issued, waiting, private, transparent, fees int64) {
		t.Helper()
		supply, heads, err := r.c.AccountSupply(ctx, terms.Ticker)
		planOK(t, err)
		fee, h, err := r.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		e := supply.Ethereum
		if heads != h || fee.Ethereum.CollectedFees().Cmp(acctGas(fees)) != 0 || supply.Asset.Issued.Cmp(big.NewInt(issued)) != 0 ||
			e.Immature.Sign() != 0 || e.ImmatureM.Cmp(big.NewInt(waiting)) != 0 || e.NetToM.Cmp(big.NewInt(private)) != 0 ||
			e.Spendable.Cmp(big.NewInt(transparent)) != 0 || supply.Bitcoin.ImmatureM.Sign() != 0 || supply.Bitcoin.NetToM.Sign() != 0 {
			t.Fatalf("ETH issuance, fees or conversion disagreed at %d", heads.Ethereum.Height)
		}
	}
	check(25, 25, 0, 0, 235)
	view := read(true)
	statement, err := r.c.ViewETHM(ctx, invoice.Address, view, prover)
	planOK(t, err)
	if len(statement.Movements) != 1 || statement.Movements[0].MatureAt != 259 {
		t.Fatal("missing the pending private issue at its original height")
	}
	prior, err := r.c.DiscloseETHM(ctx, invoice.Address, view, prover, statement.Movements[0])
	view.Clear()
	planOK(t, err)
	planOK(t, r.c.VerifyETHMDisclosure(ctx, prior))
	var ignored any
	regtestRPC(t, g.url, "debug_setHead", []any{fmt.Sprintf("0x%x", issue.Height-1)}, false, &ignored)
	r.ethThrough(t, 132)
	check(0, 0, 0, 0, 15)
	missing, err := r.c.RestoreETHM(ctx, bob(), prover)
	planOK(t, err)
	if missing.Balance(req.DeployID).Sign() != 0 {
		t.Fatal("withdrawn issuance survived branch replacement")
	}
	second := r.sendETHM(t, signed, 133, 110, true)
	if second.TxID != issue.TxID || second.BlockHash == issue.BlockHash {
		t.Fatal("wrong ETH batch on replacement branch")
	}
	if err := r.c.VerifyETHMDisclosure(ctx, prior); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("detached mint disclosure followed its transaction into another block: %v", err)
	}
	mints, err := r.c.AccountMints(ctx, terms.Ticker, nil, 1)
	planOK(t, err)
	if len(mints.Rows) != 1 || mints.Next != nil || mints.Rows[0].TxID != issue.TxID || mints.Rows[0].MatureAt != 261 {
		t.Fatal("wrong batch count or maturity after branch replacement")
	}
	n.confirm(t, r.replay(t))
	r.ethThrough(t, 260)
	check(25, 25, 0, 0, 125)
	wait := func(immature bool) {
		t.Helper()
		a, err := r.c.RestoreETHM(ctx, bob(), prover)
		planOK(t, err)
		rows, err := a.Holdings()
		planOK(t, err)
		if len(rows) != 1 || rows[0].DeployID != req.DeployID || rows[0].Balance.Cmp(q.Amount) != 0 ||
			(rows[0].Immature != nil) != immature || rows[0].Spendable != nil {
			t.Fatal("maturity and certified spendability were conflated")
		}
		if amt, err := a.Spendable(req.DeployID); amt != nil || !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("premature private batch spend: %v", err)
		}
	}
	wait(true)
	r.ethThrough(t, 261)
	check(25, 0, 25, 0, 125)
	wait(false) // H == E, mature but outside the reusable prefix
	n.confirm(t, r.replay(t))
	r.dir = t.TempDir()
	r.start(t)
	balance, err := r.c.RestoreETHM(ctx, bob(), prover)
	planOK(t, err)
	ready, err := balance.Spendable(req.DeployID)
	planOK(t, err)
	if ready.Cmp(q.Amount) != 0 {
		t.Fatal("cold replay lost a mature ETH M issuance")
	}
	req.Mode, req.Source, req.GasFee, req.Recipient = account.ToT, balance, acctGas(25), xap.ETHMInvoice{Address: g.payer}
	out, err := r.c.PrepareETHM(ctx, bob(), prover, req)
	planOK(t, err)
	payment, err := bob().SignETHM(ctx, r.c, g.network, prover, out, ethMBudget(0))
	planOK(t, err)
	r.sendETHM(t, payment, 262, 25, true)
	check(25, 0, 0, 25, 150)
	totals, err := r.c.ETHTHistory(ctx, g.payer, terms.Ticker, nil, indexapi.MaxItems)
	planOK(t, err)
	if totals.Balance == nil || totals.Balance.Spendable.Cmp(q.Amount) != 0 {
		t.Fatal("M to T receipt after direct ETH issuance not reconciled")
	}
}
