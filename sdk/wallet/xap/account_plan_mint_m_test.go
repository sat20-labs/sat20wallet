//go:build xap_account_regtest && xap_plan_chain && xap_m_account_research && xap_m_compact && xap_m_plan_a && (darwin || linux)

package xap_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
	"github.com/sat20-labs/xaplib/wire"
)

// Replay one signed MINT after both the winning deployment and its
// local registry position change. The new cap still allows the same batch.
func checkMintReorder(t *testing.T, r *planChainRun, prover *m.SnapshotSystem) {
	t.Helper()
	ctx, net, f := t.Context(), &chaincfg.RegressionNetParams, r.f
	head, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	h := head.Head.Height + 4
	fund := func(at int64) acctSpend {
		t.Helper()
		return acctFundRecipient(t, f, f.addr, f.script, int(at), r.c)
	}
	a, b, c := fund(h-3), fund(h-2), fund(h-1)
	const name = "maple"
	deploy := func(spend acctSpend, ticker string, cap int64) *xap.SignedBTCAccount {
		t.Helper()
		terms := acctTerms(ticker, 25)
		terms.Supply, terms.MintMode, terms.SelfMint = big.NewInt(cap), wire.TierAssetHidden, false
		req := acctReq(spend, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)})
		d, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req)
		planOK(t, err)
		reply, err := r.c.BroadcastBTCAccount(ctx, d)
		planOK(t, err)
		if reply.Result != "submitted" || reply.HostTxID != d.HostTxID() {
			t.Fatal("deployment submission mismatch")
		}
		return d
	}
	one, two := deploy(a, name, 25), deploy(b, name, 50)
	extra := deploy(c, "oak", 25)
	feeTotal := func(n int64) *big.Int { return new(big.Int).Add(head.Fees, acctGas(n)) }
	mine := func(h int64, ids ...string) indexapi.AccountStatus {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, append([]string{}, ids...)}, nil)
		return acctReady(t, f, r.c, h)
	}
	choose := func(first, second string, otherFirst bool) string {
		t.Helper()
		ids := []string{first, second, extra.HostTxID()}
		cap := int64(25)
		if otherFirst {
			ids = []string{extra.HostTxID(), first, second}
			cap = 50
		}
		s := mine(h, ids...)
		checkAcctFee(t, acctTx(t, r.c, s, extra.HostTxID()), acctGas(10000), true)
		winner, loser := acctTx(t, r.c, s, first), acctTx(t, r.c, s, second)
		checkAcctFee(t, winner, acctGas(10000), true)
		checkAcctFee(t, loser, acctGas(10000), false)
		a := acctAsset(t, r.c, s, name)
		if a.TxID != first || winner.Position >= loser.Position || a.Terms.Supply.Cmp(big.NewInt(cap)) != 0 || a.Issued.Sign() != 0 || s.Fees.Cmp(feeTotal(30000)) != 0 {
			t.Fatal("first valid deployment did not win or old branch issuance survived")
		}
		for i := h + 1; i < h+6; i++ {
			mine(i)
		}
		return s.Head.Hash
	}
	old := choose(one.HostTxID(), two.HostTxID(), false)
	_, restore := offlineBTCAccount(t)
	to, err := restore().BTCMInvoice(r.x)
	planOK(t, err)
	base := acctReq(acctChange(t, f, one), accountbtc.Instruction{})
	req, err := r.c.PrepareBTCM(ctx, f.host, prover, xap.BTCMRequest{Mode: account.MintM, Ticker: name, Amount: big.NewInt(25), Recipient: to, Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(110)})
	planOK(t, err)
	mint, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req)
	planOK(t, err)
	// Submit while D1 is active, at h+5. Mining first would make the
	// deployment seven blocks deep and require manual recovery.
	ack, err := r.c.BroadcastBTCAccount(ctx, mint)
	planOK(t, err)
	if ack.Result != "submitted" || ack.HostTxID != mint.HostTxID() {
		t.Fatal("first branch did not accept the exact mint submission")
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{old}, nil)
	// The shorter common prefix alone cannot establish a fork.
	if choose(two.HostTxID(), one.HostTxID(), true) == old {
		t.Fatal("reordered deployments retained the original block")
	}
	prefix, err := r.c.FeeRange(ctx, indexapi.FeeRangeRequest{Chain: r.x.Chain, From: 116, To: uint64(h - 1)})
	planOK(t, err)
	if prefix.Total != head.Fees.String() {
		t.Fatalf("fees through BTC %d after six-block rollback: got %s, want %s", h-1, prefix.Total, head.Fees)
	}
	s := mine(h+6, hex.EncodeToString(mint.Bytes()))
	e := acctTx(t, r.c, s, mint.HostTxID())
	checkAcctFee(t, e, acctGas(110), true)
	actual, err := r.c.BTCTransaction(ctx, mint.HostTxID())
	planOK(t, err)
	winner := acctAsset(t, r.c, s, name)
	if !bytes.Equal(actual.Host.Original, mint.Bytes()) || e.TxID != mint.HostTxID() || e.Result.Registration == nil ||
		e.Result.Registration.TxID != two.HostTxID() || winner.TxID != two.HostTxID() ||
		winner.Issued.Cmp(big.NewInt(25)) != 0 || s.Fees.Cmp(feeTotal(30110)) != 0 {
		t.Fatal("signed mint was not applied exactly once to the current ticker")
	}
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, h+12)
	r.native.confirm(t, r.replay(t))
	r.replay(t)
	recovered, err := r.c.RestoreBTCM(ctx, restore(), prover)
	planOK(t, err)
	rows, err := recovered.Holdings()
	planOK(t, err)
	if recovered.Balance(name).Cmp(big.NewInt(25)) != 0 || recovered.Balance(one.HostTxID()).Sign() != 0 || len(rows) != 1 ||
		rows[0].Ticker != name || rows[0].DeployID != two.HostTxID() || rows[0].Balance.Cmp(big.NewInt(25)) != 0 {
		t.Fatal("recovery split or duplicated the balance after a ticker reorder")
	}
	t.Log("same M mint bytes before and after deployment reorder, one maple balance of 25, current source D2, 30110 additional GAS")
}

// A SelfMint and a PublicMint pay a third, offline account. Their order
// and maturity change on a real BTC fork. Restore using only that account's
// HD keys and the live Indexer, then spend the first deployment back to T.
func TestAccountPlanMintM(t *testing.T) {
	ctx, net := t.Context(), &chaincfg.RegressionNetParams
	sys := regtestIncomeSystem(t)
	conversion, err := m.NewSnapshotSystem(1)
	planOK(t, err)
	snapshot, err := sys.PlanConversions(conversion)
	planOK(t, err)
	v, err := m.ReadPlanVerifier(snapshot.VerifierBytes())
	planOK(t, err)
	r := planFunded(t, v, 1, newPlanPOS(t))
	f := r.f
	public, err := xap.NewHostWallet(f.root, 1)
	planOK(t, err)
	_, _, words, derive := freshMAccounts(t)
	wallet := func() *xap.HostWallet {
		t.Helper()
		w, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
		planOK(t, err)
		return w
	}
	recipient, err := wallet().BTCMInvoice(r.x)
	planOK(t, err)
	receiver := acctScript(t, recipient.Address, net)
	other := acctScript(t, public.Address(), net)
	issue := func(req xap.BTCAccountRequest, h int) string {
		t.Helper()
		tx, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req)
		planOK(t, err)
		checkAcctFee(t, sendAcct(t, f, r.c, tx, h), req.Instruction.GasFee, true)
		r.spend = acctChange(t, f, tx)
		return tx.HostTxID()
	}
	deploy := func(ticker string, n int64, self bool, h int) string {
		t.Helper()
		d := acctTerms(ticker, n)
		d.MintMode, d.SelfMint = wire.TierAssetHidden, self
		return issue(acctReq(r.spend, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &d, GasFee: acctGas(10000)}), h)
	}
	amber := deploy("amber", 25, true, 116)
	cedar := deploy("cedar", 11, false, 117)
	issue(acctReq(r.spend, oneTransfer("gas", acctGas(110).Int64(), acctGasPrec), []string{public.Address()}), 118)
	publicCoin := acctFundRecipient(t, f, public.Address(), other, 119, r.c)
	issue(acctReq(r.spend, oneTransfer("gas", acctGas(25).Int64(), acctGasPrec), []string{recipient.Address}), 120)
	if _, err := r.c.BTCMintBatch(ctx, f.addr, "amber"); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("early quote at 121: %v", err)
	}
	acctFundRecipient(t, f, recipient.Address, receiver, 121, r.c)
	r.native.confirm(t, r.replay(t))
	liveReady(t, f, r.c)
	fee := acctGas(110)
	quote := func(w *xap.HostWallet, name, id string, n, h int64) {
		t.Helper()
		q, err := r.c.BTCMintBatch(ctx, w.Address(), name)
		planOK(t, err)
		if q.Asset.TxID != id || q.Asset.Terms.MintOutputTier() != wire.TierAssetHidden ||
			q.Amount.Cmp(big.NewInt(n)) != 0 || q.Minimum.Cmp(fee) != 0 || q.Height != uint64(h) {
			t.Fatal("incorrect private batch quote")
		}
	}
	quote(f.host, "amber", amber, 25, 122)
	prepare := func(w *xap.HostWallet, coin acctSpend, id string, n int64, gas *big.Int, mode account.MMode) (xap.BTCAccountRequest, error) {
		t.Helper()
		base := acctReq(coin, accountbtc.Instruction{})
		return r.c.PrepareBTCM(ctx, w, snapshot, xap.BTCMRequest{Mode: mode, DeployID: id, Amount: big.NewInt(n),
			Recipient: recipient, Funding: base.Funding, Budget: base.Budget, GasFee: gas})
	}
	if _, err := prepare(public, publicCoin, amber, 25, fee, account.MintM); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("non-issuer tried SelfMint: %v", err)
	}
	if _, err := prepare(f.host, r.spend, amber, 25, new(big.Int).Sub(fee, big.NewInt(1)), account.MintM); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("below 110 GAS: %v", err)
	}
	if _, err := prepare(f.host, r.spend, amber, 24, fee, account.MintM); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("partial private batch: %v", err)
	}
	plain := acctReq(r.spend, acctMint("amber", 25, acctGas(105)), []string{recipient.Address})
	if _, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, plain); !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("transparent output for M terms: %v", err)
	}
	// Submit only on our disposable chain. Both controls have valid host
	// signatures and fees. The second also has a valid independent mint
	// signature, but its proof was made for conversion, not issuance.
	rejected := func(req xap.BTCAccountRequest, h int, reason string) {
		t.Helper()
		if tx, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req); !errors.Is(err, xap.ErrBTCAccountPreflight) || tx != nil {
			t.Fatalf("invalid mint released by SDK at %d: %v", h, err)
		}
		tx, err := xap.SignBTCAccount(ctx, f.host, net, r.x, req)
		planOK(t, err)
		e := sendAcct(t, f, r.c, tx, h)
		checkAcctFee(t, e, fee, false)
		if e.Result.Private != nil || e.Result.Registration != nil || len(e.Result.Changes) != 1 ||
			len(e.Result.Outcomes) != 1 || e.Result.Outcomes[0].Reason != reason {
			t.Fatalf("wrong fee-only rejection at %d: %+v", h, e.Result.Outcomes)
		}
		r.spend = acctChange(t, f, tx)
	}
	bad, err := prepare(f.host, r.spend, amber, 25, fee, account.MintM)
	planOK(t, err)
	bad.Instruction.Invoice[len(bad.Instruction.Invoice)-1] ^= 1
	rejected(bad, 122, "invalid M mint authorization or output")
	bad, err = prepare(f.host, r.spend, amber, 25, fee, account.MintM)
	planOK(t, err)
	convert, err := prepare(f.host, r.spend, amber, 25, fee, account.ToM)
	planOK(t, err)
	i := convert.Instruction.Private
	i.Mode, i.Count, i.Index = account.MintM, 1, 0
	msg, err := accountbtc.MintMessage(r.x, "amber", 0, fee, i, recipient.Signature)
	planOK(t, err)
	sig, err := f.host.SignHostMessage(msg)
	planOK(t, err)
	auth := binary.AppendUvarint(nil, uint64(len(recipient.Signature)))
	auth = append(auth, recipient.Signature...)
	auth = append(auth, f.host.PublicKey()...)
	bad.Instruction.Private, bad.Instruction.Invoice = i, append(auth, sig...)
	rejected(bad, 123, "invalid M proof")
	t.Log("two independent rejections charged 110 GAS each without issuance")
	quote(f.host, "amber", amber, 25, 124)
	quote(public, "cedar", cedar, 11, 124)
	mint := func(w *xap.HostWallet, coin acctSpend, id string, n, gas int64) *xap.SignedBTCAccount {
		t.Helper()
		req, err := prepare(w, coin, id, n, acctGas(gas), account.MintM)
		planOK(t, err)
		tx, err := r.c.SignBTCAccount(ctx, w, net, r.x, req)
		planOK(t, err)
		res, err := r.c.BroadcastBTCAccount(ctx, tx)
		planOK(t, err)
		if res.Result != "submitted" || res.HostTxID != tx.HostTxID() {
			t.Fatal("unexpected MINT submission")
		}
		return tx
	}
	// Same minimum. Only the first wallet authorizes a voluntary extra GAS.
	self := mint(f.host, r.spend, amber, 25, 111)
	second := mint(public, publicCoin, cedar, 11, 110)
	mine := func(h int64, ids ...string) indexapi.AccountStatus {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, append([]string{}, ids...)}, nil)
		return acctReady(t, f, r.c, h)
	}
	before := mine(124, self.HostTxID(), second.HostTxID())
	check := func(s indexapi.AccountStatus, tx *xap.SignedBTCAccount, payer []byte, position uint32, n, gas int64) {
		t.Helper()
		e := acctTx(t, r.c, s, tx.HostTxID())
		if !e.Result.Accepted() || e.Result.Minimum == nil || e.Result.Minimum.Cmp(fee) != 0 ||
			e.Result.Fee == nil || e.Result.Fee.Cmp(acctGas(gas)) != 0 {
			t.Fatalf("expected 110 GAS minimum and %d charged", gas)
		}
		p := e.Result.Private
		if e.Position != position || e.Operation != envelope.Mint || e.FeePayer != hex.EncodeToString(payer) ||
			len(e.Result.Changes) != 1 || e.Result.Changes[0].DeployID != r.id || e.Result.Changes[0].Owner != e.FeePayer ||
			e.Result.Changes[0].Delta.Cmp(acctGas(-gas)) != 0 || e.Result.Registration == nil || e.Result.Registration.Issued.Cmp(big.NewInt(n)) != 0 ||
			p == nil || p.Debit != nil || p.Credit == nil || p.Credit.Ref != e.TxID || p.Statement.Intent.Mode != account.MintM {
			t.Fatal("direct issuance changed the wrong account or amount")
		}
		original, err := r.c.BTCTransaction(ctx, e.TxID)
		planOK(t, err)
		if !bytes.Equal(original.Host.Original, tx.Bytes()) || !reflect.DeepEqual(original.Host.Event, &e) {
			t.Fatal("mint original or result changed")
		}
	}
	check(before, self, f.script, 1, 25, 111)
	check(before, second, other, 2, 11, 110)
	supply := func(name string, issued, pending, mature, transparent int64) {
		t.Helper()
		a, _, err := r.c.AccountSupply(ctx, name)
		planOK(t, err)
		b := a.Bitcoin
		if a.Asset.Issued.Cmp(big.NewInt(issued)) != 0 || b.ImmatureM.Cmp(big.NewInt(pending)) != 0 ||
			b.NetToM.Cmp(big.NewInt(mature)) != 0 || b.Immature.Sign() != 0 || b.Spendable.Cmp(big.NewInt(transparent)) != 0 {
			t.Fatalf("unexpected supply of %s: %+v", name, b)
		}
	}
	supply("amber", 25, 25, 0, 0)
	supply("cedar", 11, 11, 0, 0)
	if before.Fees.Cmp(acctGas(20471)) != 0 {
		t.Fatal("wrong fees before fork")
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{before.Head.Hash}, nil)
	reverted := mine(124)
	if reverted.Fees.Cmp(acctGas(20250)) != 0 || reverted.Head == before.Head {
		t.Fatal("reorg failed to reverse both issuance fees")
	}
	supply("amber", 0, 0, 0, 0)
	supply("cedar", 0, 0, 0, 0)
	restore := func() *xap.BTCMAccount {
		t.Helper()
		a, err := r.c.RestoreBTCM(ctx, wallet(), snapshot)
		planOK(t, err)
		return a
	}
	if a := restore(); a.State().Ref != "" || a.Balance(amber).Sign() != 0 || a.Balance(cedar).Sign() != 0 {
		t.Fatal("orphaned mint left a viewing binding or credit")
	}
	again := mine(125, second.HostTxID(), self.HostTxID())
	check(again, second, other, 1, 11, 110)
	check(again, self, f.script, 2, 25, 111)
	if again.Fees.Cmp(before.Fees) != 0 || acctBalance(t, r.c, again, other, "gas").Spendable.Sign() != 0 {
		t.Fatal("re-inclusion charged the public minter more than once")
	}
	r.native.confirm(t, r.replay(t))
	liveReady(t, f, r.c)
	t.Logf("h125 re-included both originals in reverse order, SelfMint %d B, PublicMint %d B, E=131", len(self.Bytes()), len(second.Bytes()))
	viewer := planViewer(t, wallet(), derive(words, 1))
	pending := func(immature bool) {
		t.Helper()
		a := restore()
		if a.Balance(amber).Cmp(big.NewInt(25)) != 0 || a.Balance(cedar).Cmp(big.NewInt(11)) != 0 {
			t.Fatal("recipient missed an issued batch")
		}
		if _, err := a.Spendable(amber); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("uncertified batch became spendable: %v", err)
		}
		if err := a.PrepareIncome(ctx, account.ToT, cedar); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("uncertified batch supplied a proof: %v", err)
		}
		report, err := r.c.ViewBTCM(ctx, viewer, snapshot)
		planOK(t, err)
		if len(report.Movements) < 2 || len(report.Holdings) < 2 || report.Movements[0].TxID != second.HostTxID() ||
			report.Movements[1].TxID != self.HostTxID() || report.Binding != a.State() || report.ProofRef != a.ProofRef() {
			t.Fatal("view-only replay lost the original mint order")
		}
		for _, row := range report.Movements[:2] {
			if !row.Incoming || row.Mode != account.MintM || row.Block.Height != 125 || row.MatureAt != 131 {
				t.Fatal("mint receipt assigned to wrong height")
			}
		}
		for _, row := range report.Holdings[:2] {
			if row.Spendable != nil || (row.Immature != nil) != immature || immature && row.Immature.Cmp(row.Balance) != 0 {
				t.Fatal("maturity and coverage were conflated")
			}
		}
	}
	pending(true)
	acctBlocks(t, f, 5)
	acctReady(t, f, r.c, 130)
	pending(true) // original h124 + 6 must no longer apply
	supply("amber", 25, 25, 0, 0)
	batches, err := r.c.AccountMints(ctx, "amber", nil, 10)
	planOK(t, err)
	if len(batches.Rows) != 1 || batches.Rows[0].MatureAt != 131 || batches.Rows[0].TxID != self.HostTxID() ||
		batches.Rows[0].Recipient != hex.EncodeToString(receiver) || batches.Rows[0].Fee.Cmp(acctGas(111)) != 0 {
		t.Fatal("fee-only rejections or orphaned issuance entered mint history")
	}
	// The two mature leaves must precede this otherwise unrelated credit.
	r.spend = acctChange(t, f, self)
	extra, err := prepare(f.host, r.spend, r.id, acctGas(1).Int64(), acctGas(20), account.ToM)
	planOK(t, err)
	additional := issue(extra, 131)
	supply("amber", 25, 0, 25, 0)
	supply("cedar", 11, 0, 11, 0)
	pending(false) // H == E
	// Replacing only the maturity block must rewind the income frontier
	// and re-append the same two earlier batches, even in an empty block.
	full := acctReady(t, f, r.c, 131)
	f.node.call(t, ctx, "", "invalidateblock", []any{full.Head.Hash}, nil)
	empty := mine(131)
	if empty.Head == full.Head || empty.Fees.Cmp(again.Fees) != 0 {
		t.Fatal("maturity-only fork kept the conversion fee")
	}
	pending(false)
	if a := restore(); a.Balance(r.id).Sign() != 0 || a.State().Ref != self.HostTxID() {
		t.Fatal("empty maturity block retained the orphaned credit")
	}
	supply("amber", 25, 0, 25, 0)
	supply("cedar", 11, 0, 11, 0)
	f.node.call(t, ctx, "", "invalidateblock", []any{empty.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{recipient.Address, []string{additional}}, nil)
	rebuilt := acctReady(t, f, r.c, 131)
	if rebuilt.Head == full.Head || rebuilt.Head == empty.Head || rebuilt.Fees.Cmp(full.Fees) != 0 {
		t.Fatal("maturity replay failed to restore exactly one conversion")
	}
	pending(false)
	t.Log("h131 maturity replayed on empty and nonempty replacements with the h125 mints unchanged")
	r.native.confirm(t, r.replay(t))
	liveReady(t, f, r.c)
	spendable := func() *xap.BTCMAccount {
		t.Helper()
		a := restore()
		for id, n := range map[string]int64{amber: 25, cedar: 11, r.id: acctGas(1).Int64()} {
			got, err := a.Spendable(id)
			planOK(t, err)
			if got.Cmp(big.NewInt(n)) != 0 || a.Balance(id).Cmp(got) != 0 || a.State().Ref != additional {
				t.Fatal("matured mint missing or latest binding replaced")
			}
		}
		return a
	}
	ref := spendable().ProofRef()
	r.start(t)
	if spendable().ProofRef() != ref {
		t.Fatal("reopen changed the maturity root")
	}
	r.dir = t.TempDir()
	r.start(t)
	a := spendable()
	if a.ProofRef() != ref {
		t.Fatal("empty replay changed the maturity root")
	}
	t.Log("h130 pending, h131 mature but H=E, then covered before same-store reopen and cold replay")
	planOK(t, a.PrepareIncome(ctx, account.ToT, amber))
	funds, err := r.c.BTCFunding(ctx, recipient.Address, nil, indexapi.MaxItems)
	planOK(t, err)
	var coin acctSpend
	for _, u := range funds.Coins {
		if u.HostReady && u.ValueSat == 1_000_000 {
			coin = acctSpend{prev: u.Input.PreviousTransaction, vout: u.Input.OutputIndex}
		}
	}
	if coin.prev == nil {
		t.Fatal("no confirmed host funding after reimport")
	}
	base := acctReq(coin, accountbtc.Instruction{})
	out, err := r.c.PrepareBTCM(ctx, wallet(), snapshot, xap.BTCMRequest{Source: a, Mode: account.ToT, DeployID: amber,
		Amount: big.NewInt(25), Recipient: xap.BTCMInvoice{Address: f.addr}, Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(25)})
	planOK(t, err)
	tx, err := r.c.SignBTCAccount(ctx, wallet(), net, r.x, out)
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, tx, 132), acctGas(25), true)
	checkEnd := func() []xap.BTCMMovement {
		t.Helper()
		s := acctReady(t, f, r.c, 132)
		if s.Fees.Cmp(acctGas(20516)) != 0 || acctBalance(t, r.c, s, receiver, "gas").Spendable.Sign() != 0 ||
			acctBalance(t, r.c, s, f.script, "amber").Spendable.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("wrong restored transparent principal or fee")
		}
		supply("amber", 25, 0, 0, 25)
		supply("cedar", 11, 0, 11, 0)
		history, err := r.c.BTCTHistory(ctx, recipient.Address, "amber", nil, 10)
		planOK(t, err)
		if history.Balance == nil || history.Balance.Spendable.Sign() != 0 || history.Balance.Immature.Sign() != 0 {
			t.Fatal("private mint created a transparent balance")
		}
		report, err := r.c.ViewBTCM(ctx, viewer, snapshot)
		planOK(t, err)
		if len(report.Movements) != 4 || len(report.Holdings) != 2 || report.Holdings[0].DeployID != cedar ||
			report.Movements[3].Incoming || report.Movements[3].TxID != tx.HostTxID() ||
			report.Movements[3].Amount.Cmp(big.NewInt(25)) != 0 || report.Movements[3].MatureAt != 0 {
			t.Fatal("mint was counted twice, or the debit was lost")
		}
		return report.Movements
	}
	moves := checkEnd()
	// The same deployment and amount have independent openings for
	// direct issuance and the later public conversion.
	issued, err := r.c.DiscloseBTCM(ctx, viewer, snapshot, moves[1])
	planOK(t, err)
	spent, err := r.c.DiscloseBTCM(ctx, viewer, snapshot, moves[3])
	planOK(t, err)
	if issued.Item.Mode != account.MintM || issued.Item.MatureAt != 131 || spent.Item.Mode != account.ToT ||
		issued.Item.DeployID != amber || spent.Item.DeployID != amber || issued.Item.Amount.Cmp(spent.Item.Amount) != 0 {
		t.Fatal("wrong mint or conversion selected for disclosure")
	}
	r.dir = t.TempDir()
	r.start(t)
	checkEnd()
	planOK(t, r.c.VerifyBTCMDisclosure(ctx, issued))
	planOK(t, r.c.VerifyBTCMDisclosure(ctx, spent))
	wrong := *issued
	wrong.Item.MatureAt--
	if err := r.c.VerifyBTCMDisclosure(ctx, &wrong); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("mint opening accepted another maturity: %v", err)
	}
	wrong = *spent
	wrong.Blind = issued.Blind
	if err := r.c.VerifyBTCMDisclosure(ctx, &wrong); err == nil {
		t.Fatal("reused the mint opening for a separate conversion")
	}
	t.Log("cold HD import spent all 25 amber to T, 11 cedar unchanged, 20516 GAS total after second cold replay")

	// Only the converted public T balance is exported. Neither M issuance
	// nor the conversion itself may appear as a pending registration.
	change := checkMintRoute(t, r, wallet(), amber)
	if a := restore(); a.Balance(amber).Sign() != 0 || a.Balance(cedar).Cmp(big.NewInt(11)) != 0 ||
		a.Balance(r.id).Cmp(acctGas(1)) != 0 {
		t.Fatal("public cross-chain payment changed the restored M balances")
	}
	supply("cedar", 11, 0, 11, 0)
	checkMintReturn(t, r, wallet, snapshot, amber, change)
	supply("amber", 25, 0, 25, 0)
	supply("cedar", 11, 0, 11, 0)
	planOK(t, r.c.VerifyBTCMDisclosure(ctx, issued))
	planOK(t, r.c.VerifyBTCMDisclosure(ctx, spent))
	checkMintReorder(t, r, snapshot)
}

// MintMode controls issuance only. Follow the very same deployment from
// its M-to-T conversion to an actual native payment, then reopen both stores.
func checkMintRoute(t *testing.T, r *planChainRun, w *xap.HostWallet, amber string) acctSpend {
	t.Helper()
	ctx, address := t.Context(), w.Address()
	before, err := r.c.NativeTDeposits(ctx, address, nil, 1)
	planOK(t, err)
	if before.Total != 0 || len(before.Rows) != 0 || before.Next != nil {
		t.Fatal("a private receipt or local conversion appeared as a native deposit")
	}
	item := payPlanItem(t, r, 132, false, address, []txcore.TieredPublicAsset{
		{Ticker: "amber", Amount: big.NewInt(25)},
		{Ticker: "gas", Amount: acctGas(25), Precision: acctGasPrec},
	})
	if item.Debits[0].DeployID != amber || item.Debits[0].Spendable.Cmp(big.NewInt(25)) != 0 {
		t.Fatal("export did not use the converted T balance")
	}
	check := func(inTransit, native int64) {
		t.Helper()
		s := acctReady(t, r.f, r.c, 139)
		total, h, err := r.c.AccountSupply(ctx, "amber")
		planOK(t, err)
		b := total.Bitcoin
		if total.Asset.TxID != amber || total.Asset.Issued.Cmp(big.NewInt(25)) != 0 ||
			total.Asset.Terms.MintOutputTier() != wire.TierAssetHidden || h.Native != r.native.tip() ||
			b.ImmatureM.Sign() != 0 || b.NetToM.Sign() != 0 || b.Immature.Sign() != 0 || b.Spendable.Sign() != 0 ||
			b.InTransit.Cmp(big.NewInt(inTransit)) != 0 || total.Native.Cmp(big.NewInt(native)) != 0 ||
			s.Fees.Cmp(acctGas(20516+215)) != 0 {
			t.Fatal("wrong issuance, placement or BTC fees after public export")
		}
	}
	check(25, 0)
	arrival := claimPlanItem(t, r, item, address)
	check(0, 25)
	locked, err := r.c.NativeTHistory(ctx, address, nil, 1)
	planOK(t, err)
	checkNativeHoldings(t, locked.Holdings, r.id, amber, "amber", 25, 25, false)
	r.native.confirm(t, r.replay(t))
	r.replay(t)
	p, err := r.c.NativeTOutputs(ctx, address, nil, 1)
	planOK(t, err)
	if p.Total != 1 || p.Next != nil || len(p.Coins) != 1 || !p.Coins[0].Spendable ||
		p.Coins[0].OutPoint != (snwire.OutPoint{Hash: arrival.TxHash(), Index: 0}) {
		t.Fatal("restored wallet lost the mature registration")
	}
	coin := p.Coins[0]
	basket := coin.Previous.Output.Assets.Clone()
	if len(basket) != 2 || basket[0].Name.Ticker != "amber" || basket[1].Name.Ticker != "gas" ||
		coin.Previous.Assets[basket[0].Name].Deployment.HostTxID != amber ||
		basket[0].Amount.Value.Cmp(big.NewInt(25)) != 0 || basket[1].Amount.Value.Cmp(acctGas(25)) != 0 {
		t.Fatal("native output did not conserve the original basket")
	}
	fixed := coin.Previous.Assets[basket[1].Name]
	basket[1].Amount.Value = acctGas(10)
	prev := map[snwire.OutPoint]txscript.NativeXAPPrevout{coin.OutPoint: coin.Previous}
	inputs := []*snwire.TxIn{snwire.NewTxIn(&coin.OutPoint, nil, nil)}
	outputs := []*snwire.TxOut{snwire.NewTxOut(0, basket, r.f.script)}
	base, err := xap.PrepareNativeTransfer(p.Context, p.Heads.Native.Height+1, inputs, outputs, prev, &fixed, acctGas(15), new(big.Int), 0, acctMaxData)
	planOK(t, err)
	signed, err := w.SignNativeXAPTransparent(base, p.Context, prev, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	paid := settleNativePayment(t, r, p, signed, 15, false)
	settled := func() {
		t.Helper()
		check(0, 25)
		in, err := r.c.NativeTDeposits(ctx, address, nil, 1)
		planOK(t, err)
		if in.Total != 1 || len(in.Rows) != 1 || in.Rows[0].Event.TxID != item.HostTxID ||
			in.Rows[0].Native == nil || !in.Rows[0].Native.Spent[0] {
			t.Fatal("spent native deposit lost its unique BTC source")
		}
		to, err := r.c.NativeTHistory(ctx, r.f.addr, nil, 1)
		planOK(t, err)
		if to.Heads != in.Heads || to.Total != 1 || len(to.Rows) != 1 || to.Rows[0].TxID != paid ||
			to.Rows[0].Block.Height != 34 || to.Rows[0].GasFee.Cmp(acctGas(15)) != 0 {
			t.Fatal("native payment or miner fee changed")
		}
		checkNativeHoldings(t, to.Holdings, r.id, amber, "amber", 10, 25, true)
	}
	settled()
	r.dir = t.TempDir()
	r.reopenNative(t)
	settled()
	t.Log("25 amber from M through public BTC T at 132, in transit at 133, registered at 32 and spent at 34; BTC fee 215 GAS, miner 15 GAS, cold replay agrees")
	src, err := r.c.BTCTransaction(ctx, item.HostTxID)
	planOK(t, err)
	return acctSpend{prev: src.Host.Original, vout: 0}
}

// Public D3 returns the basket to BTC. One follower already has the
// signed T -> M conversion when it receives the missing native block.
func checkMintReturn(t *testing.T, r *planChainRun, wallet func() *xap.HostWallet,
	sys *m.SnapshotSystem, amber string, spend acctSpend) {
	t.Helper()
	ctx, n, f := t.Context(), r.native, r.f
	peer := r.peer(t)
	peer.native.follow(t, n)
	acctReady(t, f, peer.c, 139)
	page, err := r.c.NativeTOutputs(ctx, f.addr, nil, 1)
	planOK(t, err)
	if page.Total != 1 || len(page.Coins) != 1 || !page.Coins[0].Spendable {
		t.Fatal("missing native amber and GAS payment")
	}
	coin := page.Coins[0]
	route, err := sncommon.EncodeDescendD3(sncommon.DescendD3Payload{Destination: sncommon.DevXAPBTCChain,
		Kind: sncommon.DescendD3XAP, PayScript: f.script})
	planOK(t, err)
	base, err := xap.PrepareNativeDeAnchor(page.Context, coin.OutPoint, coin.Previous.Output, route, acctMaxData)
	planOK(t, err)
	prev := map[snwire.OutPoint]txscript.NativeXAPPrevout{coin.OutPoint: coin.Previous}
	signed, err := f.host.SignNativeXAPTransparent(base, page.Context, prev, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	exit := settleNativePayment(t, r, page, signed, 0, false)
	acctBlocks(t, f, 6)
	s := acctReady(t, f, r.c, 145)
	if acctBalance(t, r.c, s, f.script, "amber").Spendable.Cmp(big.NewInt(25)) != 0 {
		t.Fatal("basket did not arrive at E")
	}
	invoice, err := wallet().BTCMInvoice(r.x)
	planOK(t, err)
	fund := acctReq(spend, accountbtc.Instruction{})
	req, err := r.c.PrepareBTCM(ctx, f.host, sys, xap.BTCMRequest{Mode: account.ToM, DeployID: amber,
		Amount: big.NewInt(25), Recipient: invoice, Funding: fund.Funding, Budget: fund.Budget, GasFee: acctGas(20)})
	planOK(t, err)
	pay, err := r.c.SignBTCAccount(ctx, f.host, &chaincfg.RegressionNetParams, r.x, req)
	planOK(t, err)
	ev := sendAcct(t, f, r.c, pay, 146)
	checkAcctFee(t, ev, acctGas(20), true)

	// Without the return, the BTC payer has T GAS but no T amber.
	lag := acctReady(t, f, peer.c, 146)
	rejected := acctTx(t, peer.c, lag, pay.HostTxID())
	checkAcctFee(t, rejected, acctGas(20), false)
	if lag.Head != ev.Block || rejected.Result.Private != nil || len(rejected.Result.Changes) != 1 ||
		len(rejected.Result.Outcomes) != 1 || rejected.Result.Outcomes[0].Reason != "insufficient spendable balance" {
		t.Fatal("missing return created an M income or lost the authorized fee")
	}
	old, err := peer.c.RestoreBTCM(ctx, wallet(), sys)
	planOK(t, err)
	covered, _ := old.ProofPosition()
	if covered.Height != 144 || old.Balance(amber).Sign() != 0 {
		t.Fatal("late follower certified E or credited the rejected conversion")
	}
	check := func(run *planChainRun, ready bool) string {
		t.Helper()
		status := acctReady(t, f, run.c, 146)
		event := acctTx(t, run.c, status, pay.HostTxID())
		if status.Head != lag.Head || status.Fees.Cmp(lag.Fees) != 0 || !reflect.DeepEqual(event, ev) {
			t.Fatal("replay changed the original, repeated the fee or omitted the conversion")
		}
		statement, err := run.c.BTCTHistory(ctx, f.addr, "amber", nil, indexapi.MaxItems)
		planOK(t, err)
		if statement.Next != nil || statement.Balance == nil || statement.Balance.Spendable.Sign() != 0 ||
			len(statement.Deposits) != 1 || statement.Deposits[0].TxID != exit || statement.Deposits[0].BTCAt != 145 ||
			statement.Deposits[0].Amount.Cmp(big.NewInt(25)) != 0 {
			t.Fatal("return replay duplicated the basket or retained transparent amber")
		}
		restored, err := run.c.RestoreBTCM(ctx, wallet(), sys)
		planOK(t, err)
		if restored.State().Ref != pay.HostTxID() || restored.Balance(amber).Cmp(big.NewInt(25)) != 0 {
			t.Fatal("reimport did not recover the single new M credit")
		}
		left, err := restored.Spendable(amber)
		if !ready {
			if !errors.Is(err, indexapi.ErrNotReady) || restored.ProofRef() != old.ProofRef() {
				t.Fatal("uncovered credit was spendable or changed an earlier certified root")
			}
		} else {
			planOK(t, err)
			block, _ := restored.ProofPosition()
			if left.Cmp(big.NewInt(25)) != 0 || block.Height != 146 || restored.ProofRef() == old.ProofRef() {
				t.Fatal("advancing E failed to certify the recovered credit")
			}
		}
		return restored.ProofRef()
	}
	peer.native.follow(t, n)
	check(peer, false)
	n.confirm(t, r.replay(t))
	peer.native.follow(t, n)
	ref := check(peer, true)
	if check(r, true) != ref {
		t.Fatal("independent roots disagree after conversion replay")
	}
	r.dir = t.TempDir()
	r.reopenNative(t)
	if check(r, true) != ref {
		t.Fatal("cold replay changed the M history after the public return")
	}
}
