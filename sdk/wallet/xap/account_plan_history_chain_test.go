//go:build xap_account_regtest && xap_plan_chain && xap_m_account_research && xap_m_compact && xap_m_plan_a && (darwin || linux)

package xap_test

import (
	"bytes"
	"errors"
	"io"
	"math/big"
	"net/http"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// A same-database reopen preserves the head and accepted transaction but
// must invalidate both forms of continuation, even across empty blocks.
func checkPlanReopen(t *testing.T, r *planChainRun, s indexapi.AccountStatus) {
	t.Helper()
	ctx := t.Context()
	pageClient := func() *indexapi.Client {
		t.Helper()
		c, err := indexapi.NewClient(r.endpoint, s.Instance, nil)
		planOK(t, err)
		return c
	}
	epoch := func() string {
		t.Helper()
		fees, err := r.c.FeeRange(ctx, indexapi.FeeRangeRequest{Chain: s.Chain, From: 122, To: 122})
		planOK(t, err)
		return fees.View.ReplayEpoch
	}
	start := indexapi.PlanRead{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: epoch(), Height: 121, Limit: 1}
	old := pageClient()
	var cursors []indexapi.PlanRead
	for _, markers := range []bool{false, true} {
		start.WithOriginals, start.MarkersOnly = !markers, markers
		p, next, err := old.PlanHistory(ctx, start)
		planOK(t, err)
		if len(p.Blocks) != 1 || p.Blocks[0].Ref == "" || next.Height != 122 || next.Offset != 0 ||
			markers && p.Blocks[0].Total != 0 || !markers && len(p.Blocks[0].Originals) != 1 {
			t.Fatal("missing original deposit or unexpected debit marker before restart")
		}
		cursors = append(cursors, next)
	}
	r.start(t)
	live := acctReady(t, r.f, r.c, 122)
	fresh := epoch()
	if live.Head != s.Head || live.Fees.Cmp(s.Fees) != 0 || fresh == start.ReplayEpoch {
		t.Fatal("same-database reopen changed accounting or reused its previous replay epoch")
	}
	client := pageClient()
	for _, q := range cursors {
		page, next, err := client.PlanHistory(ctx, q)
		if !errors.Is(err, indexapi.ErrChanged) || len(page.Blocks) != 0 || next != (indexapi.PlanRead{}) {
			t.Fatalf("old M continuation published data after restart: %v", err)
		}
		q.ReplayEpoch = fresh
		p, _, err := client.PlanHistory(ctx, q)
		planOK(t, err)
		if len(p.Blocks) != 1 || p.Blocks[0].Total != 1 || p.Blocks[0].Point != s.Head ||
			q.MarkersOnly && len(p.Blocks[0].Markers) != 1 || q.WithOriginals && len(p.Blocks[0].Originals) != 1 {
			t.Fatal("missing accepted debit after same-head restart")
		}
	}
	t.Log("same-head database restart rejected both old M continuations and retained the M to T original and marker")
}

// The two deposits straddle the actual E derived from SatoshiNet. The
// second becomes usable solely through an empty native block. The same HTTP
// client stays open through the first payment. After cold replay, a
// second asset arrives beyond E while the first can still be spent.
func TestAccountPlanMHistory(t *testing.T) {
	ctx := t.Context()
	sys := regtestIncomeSystem(t)
	conv, err := m.NewSnapshotSystem(1)
	planOK(t, err)
	snapshot, err := sys.PlanConversions(conv)
	planOK(t, err)
	v, err := m.ReadPlanVerifier(snapshot.VerifierBytes())
	planOK(t, err)
	r := planChainGas(t, v)
	f, net := r.f, &chaincfg.RegressionNetParams
	advance := func() {
		t.Helper()
		q := indexapi.FeeRangeRequest{Query: indexapi.Query{Scope: indexapi.Live}, Chain: r.x.Chain, From: 103, To: 103}
		before, err := r.c.FeeRange(ctx, q)
		planOK(t, err)
		r.native.confirm(t, r.replay(t))
		liveReady(t, f, r.c)
		q.ExpectedView = &before.View
		if _, err := r.c.FeeRange(ctx, q); !errors.Is(err, indexapi.ErrChanged) {
			t.Fatalf("previous native view remained usable: %v", err)
		}
	}
	advance()
	firstNative := r.native.tip()
	_, _, words, derive := freshMAccounts(t)
	wallet := func() *xap.HostWallet {
		t.Helper()
		host, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
		planOK(t, err)
		return host
	}
	from, err := wallet().BTCMInvoice(r.x)
	planOK(t, err)
	script := acctScript(t, from.Address, net)
	issue := func(req xap.BTCAccountRequest, height int) string {
		t.Helper()
		signed, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req)
		planOK(t, err)
		checkAcctFee(t, sendAcct(t, f, r.c, signed, height), req.Instruction.GasFee, true)
		r.spend = acctChange(t, f, signed)
		return signed.HostTxID()
	}
	issue(acctReq(r.spend, oneTransfer("gas", acctGas(60).Int64(), acctGasPrec), []string{from.Address}), 116)
	// Only the funder uses Core. The reimported payer has no original
	// transaction or outpoint and must discover both from the endpoint.
	addFunds := func(height int64) {
		t.Helper()
		f.node.call(t, ctx, "/wallet/xap-funder", "sendtoaddress", []any{from.Address, 0.01}, nil)
		acctBlocks(t, f, 1)
		acctReady(t, f, r.c, height)
	}
	findFunds := func() acctSpend {
		t.Helper()
		funds, err := r.c.BTCFunding(ctx, wallet().Address(), nil, indexapi.MaxItems)
		planOK(t, err)
		var chosen acctSpend
		for _, u := range funds.Coins {
			if u.HostReady && u.ValueSat == 1_000_000 {
				if chosen.prev != nil {
					t.Fatal("ambiguous fee payment after cold restore")
				}
				chosen = acctSpend{prev: u.Input.PreviousTransaction, vout: u.Input.OutputIndex}
			}
		}
		if funds.Next != nil || chosen.prev == nil {
			t.Fatal("missing restored BTC funding")
		}
		return chosen
	}
	checkOriginal := func(tx *xap.SignedBTCAccount, e indexapi.AccountEvent) {
		t.Helper()
		h, err := r.c.BTCTransaction(ctx, tx.HostTxID())
		planOK(t, err)
		if h.Confirmations != 1 || !bytes.Equal(h.Host.Original, tx.Bytes()) || !reflect.DeepEqual(h.Host.Event, &e) {
			t.Fatal("private transaction and XAP result disagree")
		}
	}
	addFunds(117)
	deposit := func(id string, q *big.Int, height int) {
		t.Helper()
		base := acctReq(r.spend, accountbtc.Instruction{})
		req, err := r.c.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{
			Mode: account.ToM, DeployID: id, Amount: q, Recipient: from,
			Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20)})
		planOK(t, err)
		issue(req, height)
	}
	deposit(r.id, acctGas(100), 118)
	acctBlocks(t, f, 2)
	empty := acctReady(t, f, r.c, 120)
	deposit(r.id, acctGas(50), 121)
	restore := func(total, ready int64) *xap.BTCMAccount {
		t.Helper()
		a, err := r.c.RestoreBTCM(ctx, wallet(), snapshot)
		planOK(t, err)
		n, err := a.Spendable(r.id)
		planOK(t, err)
		if a.Balance(r.id).Cmp(acctGas(total)) != 0 || n.Cmp(acctGas(ready)) != 0 {
			t.Fatalf("M funds %s/%s, want %d/%d GAS", a.Balance(r.id), n, total, ready)
		}
		return a
	}
	checkSupply := func(net, mature, pending int64) {
		t.Helper()
		s, _, err := r.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if s.Asset.TxID != r.id || s.Bitcoin.NetToM.Cmp(acctGas(net)) != 0 ||
			s.Bitcoin.PendingFees.Cmp(acctGas(pending)) != 0 || s.Bitcoin.MatureFees.Cmp(acctGas(mature)) != 0 {
			t.Fatalf("wrong conversion or fee totals: %+v", s.Bitcoin)
		}
	}
	holdings := func(a *xap.BTCMAccount, want ...xap.BTCMHolding) {
		t.Helper()
		got, err := a.Holdings()
		planOK(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("wrong restored holdings: got %+v, want %+v", got, want)
		}
		// Editing a display amount cannot affect the recovered wallet.
		if len(got) > 0 {
			got[0].Balance.SetInt64(0)
			if a.Balance(got[0].DeployID).Cmp(want[0].Balance) != 0 {
				t.Fatal("holdings exposed a mutable wallet amount")
			}
		}
	}
	gasHolding := func(q int64, ready *big.Int) xap.BTCMHolding {
		return xap.BTCMHolding{Ticker: "gas", Precision: acctGasPrec, DeployID: r.id, Balance: acctGas(q), Spendable: ready}
	}
	initial := restore(150, 100)
	holdings(initial, gasHolding(150, acctGas(100)))
	checkSupply(150, 0, 55)
	checkPosition := func(a *xap.BTCMAccount, block indexapi.TransactionBlock, native chainview.Point, end uint64) {
		t.Helper()
		got, win := a.ProofPosition()
		height, hash := win.Block()
		if got != block || height != native.Height || hash != native.Hash || win.Boundary() != end || !win.Covers(block.Height) {
			t.Fatalf("wrong block or earliest covering native observation for BTC %d", block.Height)
		}
	}
	prior := initial.ProofRef()
	block120 := indexapi.TransactionBlock{Height: 120, Hash: empty.Head.Hash}
	checkPosition(initial, block120, firstNative, 121)
	before := acctReady(t, f, r.c, 121)
	block121 := indexapi.TransactionBlock{Height: 121, Hash: before.Head.Hash}
	if a, err := r.c.RestoreBTCMBlock(ctx, wallet(), snapshot, block121); !errors.Is(err, indexapi.ErrNotReady) || a != nil {
		t.Fatalf("H == E acquired a reusable reference: %v", err)
	}
	advance()
	secondNative := r.native.tip()
	after := acctReady(t, f, r.c, 121)
	if before.Head != after.Head || before.Fees.Cmp(after.Fees) != 0 {
		t.Fatal("native advance moved BTC or charged fees twice")
	}
	a := restore(150, 150)
	if a.ProofRef() == prior {
		t.Fatal("deposit at old E did not acquire a new reference")
	}
	checkPosition(a, block121, secondNative, 127)
	older, err := r.c.RestoreBTCMAt(ctx, wallet(), snapshot, prior)
	planOK(t, err)
	checkPosition(older, block120, firstNative, 121)
	available, err := older.Spendable(r.id)
	planOK(t, err)
	if available.Cmp(acctGas(100)) != 0 {
		t.Fatal("old history acquired a later credit")
	}
	atBlock, err := r.c.RestoreBTCMBlock(ctx, wallet(), snapshot, block121)
	planOK(t, err)
	if atBlock.ProofRef() != a.ProofRef() {
		t.Fatal("block lookup and latest verified root disagree")
	}
	planOK(t, atBlock.PrepareIncome(ctx, account.ToT, r.id))
	base := acctReq(findFunds(), accountbtc.Instruction{})
	payer := wallet()
	req, err := r.c.PrepareBTCM(ctx, payer, snapshot, xap.BTCMRequest{
		Source: atBlock, Mode: account.ToT, DeployID: r.id, Amount: acctGas(120), Recipient: xap.BTCMInvoice{Address: f.addr},
		GasFee: acctGas(25), Funding: base.Funding, Budget: base.Budget})
	planOK(t, err)
	tx, err := r.c.SignBTCAccount(ctx, payer, net, r.x, req)
	planOK(t, err)
	paid := sendAcct(t, f, r.c, tx, 122)
	checkAcctFee(t, paid, acctGas(25), true)
	conversion := planBTCBytes(t, "BTC two deposits to T", tx)
	if paid.Result.Private == nil || len(conversion.Proofs) != 256 || len(conversion.Authorization) != 0 || paid.Result.Private.Statement.Intent.Amount.Cmp(acctGas(120)) != 0 {
		t.Fatal("two deposits must fund one 120 GAS payment with a single private proof")
	}
	check := func() indexapi.AccountStatus {
		t.Helper()
		s := acctReady(t, f, r.c, 122)
		checkOriginal(tx, paid)
		if !reflect.DeepEqual(acctTx(t, r.c, s, tx.HostTxID()), paid) ||
			acctBalance(t, r.c, s, script, "gas").Spendable.Cmp(acctGas(35)) != 0 {
			t.Fatal("changed M debit or fee payer T balance")
		}
		restore(30, 30)
		// At height 122 the transfer fee of 15 from block 116 has
		// matured. The conversion fees at 118, 121 and 122 have not.
		checkSupply(30, 15, 65)
		return s
	}
	paidState := check()
	checkPlanReopen(t, r, paidState)
	r.dir = t.TempDir()
	r.start(t)
	cold := check()
	if cold.Head != paidState.Head || cold.Fees.Cmp(paidState.Fees) != 0 {
		t.Fatal("cold replay changed head or fees")
	}
	public, err := r.c.BTCTHistory(ctx, f.addr, "gas", nil, 10)
	planOK(t, err)
	if public.Balance == nil || len(public.Rows) != 6 ||
		public.Rows[3].Sent.Cmp(acctGas(100)) != 0 || public.Rows[4].Sent.Cmp(acctGas(50)) != 0 ||
		public.Rows[5].TxID != tx.HostTxID() || public.Rows[5].Received.Cmp(acctGas(120)) != 0 ||
		public.Rows[5].Fee.Sign() != 0 || public.Balance.Spendable.Cmp(acctBalance(t, r.c, cold, f.script, "gas").Spendable) != 0 {
		t.Fatal("public history lost the two T debits or the M to T receipt after cold replay")
	}
	old, err := r.c.RestoreBTCMBlock(ctx, wallet(), snapshot, block120)
	planOK(t, err)
	checkPosition(old, block120, firstNative, 121)
	holdings(old, gasHolding(30, nil))
	if old.ProofRef() != prior || old.State().Ref != paid.TxID {
		t.Fatal("selecting the empty block reset a later debit or changed the certified root")
	}
	t.Log("S1 BTC 115 E=121, receipt at 121 visible only, S2 BTC 121 E=127, M to T 120, cold balance 30, fee 25 once")

	terms := acctTerms("amber", 100)
	id := issue(acctReq(r.spend, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}), 123)
	// Replace an empty BTC block without changing any M leaves. Identity
	// must change even though its native window and debit version survive.
	acctBlocks(t, f, 3)
	orphan := acctReady(t, f, r.c, 126)
	old126 := indexapi.TransactionBlock{Height: 126, Hash: orphan.Head.Hash}
	previous := restore(30, 30)
	checkPosition(previous, old126, secondNative, 127)
	f.node.call(t, ctx, "", "invalidateblock", []any{old126.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{from.Address, []string{}}, nil)
	replaced := acctReady(t, f, r.c, 126)
	if replaced.Head == orphan.Head || replaced.Fees.Cmp(orphan.Fees) != 0 {
		t.Fatal("empty block replacement did not preserve fees")
	}
	// Distinguish a failed read from an incorrect reference selection.
	// Keep the original order and require the exact rejection for each.
	var path string
	var code int
	probe, err := xap.NewIndexClient(r.endpoint, replaced.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		path, code = req.URL.Path, 0
		res, err := http.DefaultTransport.RoundTrip(req)
		if res != nil {
			code = res.StatusCode
		}
		return res, err
	}))
	planOK(t, err)
	if a, err := probe.RestoreBTCMBlock(ctx, wallet(), snapshot, old126); !errors.Is(err, indexapi.ErrChanged) || a != nil {
		now, statusErr := r.c.AccountStatus(ctx)
		t.Fatalf("detached block: returned account=%t err=%v, last read %s HTTP %d, current head matches=%t ready=%t reason=%s statusErr=%v",
			a != nil, err, path, code, now.Head == replaced.Head, now.Ready, now.Reason, statusErr)
	}
	if a, err := r.c.RestoreBTCMAt(ctx, wallet(), snapshot, previous.ProofRef()); !errors.Is(err, indexapi.ErrNotFound) || a != nil {
		t.Fatalf("detached proof reference: returned account=%t err=%v", a != nil, err)
	}
	block126 := indexapi.TransactionBlock{Height: 126, Hash: replaced.Head.Hash}
	active, err := r.c.RestoreBTCMBlock(ctx, wallet(), snapshot, block126)
	planOK(t, err)
	checkPosition(active, block126, secondNative, 127)
	if active.ProofRef() == previous.ProofRef() || active.State() != previous.State() {
		t.Fatal("empty block replacement must change the root and preserve the debit")
	}
	acctBlocks(t, f, 2)
	acctReady(t, f, r.c, 128)
	issue(acctReq(r.spend, acctMint("amber", 100, acctGas(105)), []string{f.addr}), 129)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 135)
	holdings(restore(30, 30), gasHolding(30, acctGas(30)))
	deposit(id, big.NewInt(100), 136)
	addFunds(137)
	source, err := r.c.RestoreBTCMBlock(ctx, wallet(), snapshot, block126)
	planOK(t, err)
	checkPosition(source, block126, secondNative, 127)
	if source.ProofRef() != active.ProofRef() || source.State() == (account.MState{}) {
		t.Fatal("later activity changed the replacement root or lost the viewing binding")
	}
	if a, err := r.c.RestoreBTCMBlock(ctx, wallet(), snapshot, old126); !errors.Is(err, indexapi.ErrChanged) || a != nil {
		t.Fatalf("detached block after new deposits: returned account=%t err=%v", a != nil, err)
	}
	amber := xap.BTCMHolding{Ticker: "amber", DeployID: id, Balance: big.NewInt(100)}
	holdings(source, amber, gasHolding(30, acctGas(30)))
	if err := source.PrepareIncome(ctx, account.SendM, id); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("uncertified amber was available for payment: %v", err)
	}
	// The same wallet is still entitled to use its covered GAS income.
	dest, err := f.host.BTCMInvoice(r.x)
	planOK(t, err)
	planOK(t, source.PrepareIncome(ctx, account.SendM, r.id))
	input := acctReq(findFunds(), accountbtc.Instruction{})
	pay, err := r.c.PrepareBTCM(ctx, wallet(), snapshot, xap.BTCMRequest{
		Source: source, Mode: account.SendM, DeployID: r.id, Amount: acctGas(5), Recipient: dest,
		GasFee: acctGas(30), Funding: input.Funding, Budget: input.Budget})
	planOK(t, err)
	signed, err := r.c.SignBTCAccount(ctx, wallet(), net, r.x, pay)
	planOK(t, err)
	e := sendAcct(t, f, r.c, signed, 138)
	checkAcctFee(t, e, acctGas(30), true)
	checkOriginal(signed, e)
	body := planBTCBytes(t, "BTC SendM first", signed)
	if !bytes.Equal(body.Authorization, dest.Signature) || len(body.Proofs) != 256 || len(body.Data) != 104 || e.Result.Private == nil || e.Result.Private.Statement.Intent.Prior {
		t.Fatal("first BTC receipt did not include exactly one authorization")
	}
	public, err = r.c.BTCTHistory(ctx, from.Address, "gas", nil, 10)
	planOK(t, err)
	if public.Balance == nil || len(public.Rows) != 3 || public.Balance.Spendable.Cmp(acctGas(5)) != 0 ||
		public.Rows[0].Received.Cmp(acctGas(60)) != 0 || public.Rows[1].Fee.Cmp(acctGas(25)) != 0 ||
		public.Rows[2].TxID != e.TxID || public.Rows[2].Fee.Cmp(acctGas(30)) != 0 ||
		public.Rows[2].Sent.Sign() != 0 || public.Rows[2].Received.Sign() != 0 {
		t.Fatal("M receipts or the hidden payment were counted as transparent GAS")
	}
	t.Log("public history verified both conversions, then isolated the 30 GAS SendM fee from the private amount")
	if e.Result.Private == nil || e.Result.Private.Statement.Intent.Ref != source.ProofRef() {
		t.Fatal("payment did not use the covered GAS proof reference")
	}
	read := func(w *xap.HostWallet) *xap.BTCMAccount {
		t.Helper()
		s, err := r.c.RestoreBTCM(ctx, w, snapshot)
		planOK(t, err)
		return s
	}
	holdings(read(wallet()), amber, gasHolding(25, nil))
	holdings(read(f.host), gasHolding(5, nil))
	checkSupply(30, 10185, 50)
	advance()
	amber.Spendable = big.NewInt(100)
	holdings(restore(25, 25), amber, gasHolding(25, acctGas(25)))
	holdings(read(f.host), gasHolding(5, acctGas(5)))
	stale, err := r.c.RestoreBTCMAt(ctx, wallet(), snapshot, source.ProofRef())
	planOK(t, err)
	amber.Spendable = nil
	holdings(stale, amber, gasHolding(25, nil))
	checkPosition(stale, block126, secondNative, 127)
	byHeight, err := r.c.RestoreBTCMBlock(ctx, wallet(), snapshot, block126)
	planOK(t, err)
	holdings(byHeight, amber, gasHolding(25, nil))
	if byHeight.ProofRef() != stale.ProofRef() || byHeight.State() != stale.State() || byHeight.State().Ref != e.TxID {
		t.Fatal("the same certified block lost the later GAS debit")
	}
	t.Log("empty BTC blocks 120 and 126 restored with their first native coverage, replacement at 126 invalidated the old root and preserved the debit")
	checkSupply(30, 10185, 50)
	supply, _, err := r.c.AccountSupply(ctx, "amber")
	planOK(t, err)
	if supply.Asset.TxID != id || supply.Bitcoin.NetToM.Cmp(big.NewInt(100)) != 0 {
		t.Fatal("unrelated GAS payment changed the public amber conversion total")
	}
	// This address holds amber only in M. Neither lookup receives a
	// ticker list. Observe copies of the actual requests, never log them.
	status := acctReady(t, f, r.c, 138)
	observer, err := xap.NewIndexClient(r.endpoint, status.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.RawQuery != "" {
			return nil, indexapi.ErrRequest
		}
		if req.Method == http.MethodPost {
			if req.GetBody == nil {
				return nil, indexapi.ErrRequest
			}
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			defer body.Close()
			raw, err := io.ReadAll(body)
			if err != nil {
				return nil, err
			}
			if bytes.Contains(raw, []byte(amber.Ticker)) || bytes.Contains(raw, []byte(amber.DeployID)) {
				return nil, errors.New("address discovery requested an M-only holding")
			}
		}
		return http.DefaultTransport.RoundTrip(req)
	}))
	planOK(t, err)
	visible, err := observer.BTCTHoldings(ctx, from.Address, nil, indexapi.MaxItems)
	planOK(t, err)
	if len(visible.Rows) != 1 || visible.Next != nil || visible.Rows[0].Ticker != "gas" ||
		visible.Rows[0].Precision != acctGasPrec || !reflect.DeepEqual(visible.Rows[0].AccountBalance, *public.Balance) {
		t.Fatal("discovered T balances included a private asset or quantity")
	}
	reader := planViewer(t, wallet(), derive(words, 1))
	report, err := observer.ViewBTCM(ctx, reader, snapshot)
	planOK(t, err)
	tip, ok := report.View.Tip(r.x.Chain)
	if !ok || tip != status.Head || report.View.ReplayEpoch != visible.Heads.ReplayEpoch ||
		visible.Heads.Native != r.native.tip() || indexapi.Hex(visible.Heads.Bitcoin.Hash) != status.Head.Hash {
		t.Fatal("discovery and local M recovery read different views")
	}
	t.Log("same address returned only 5 public T GAS, recovered M locally without requesting amber by ticker or deployment")
	amber.Spendable = big.NewInt(100)
	if !reflect.DeepEqual(report.Holdings, []xap.BTCMHolding{amber, gasHolding(25, acctGas(25))}) ||
		len(report.Movements) != 5 || report.Binding.Ref != e.TxID {
		t.Fatal("view-only report differs from the spending wallet after two conversions and a payment")
	}
	for j, amount := range []*big.Int{acctGas(100), acctGas(50), acctGas(120), big.NewInt(100), acctGas(5)} {
		row := report.Movements[j]
		wantID, mode := r.id, account.ToM
		switch j {
		case 2:
			mode = account.ToT
		case 3:
			wantID = id
		case 4:
			mode = account.SendM
		}
		if row.Mode != mode || row.Incoming != (mode == account.ToM) || row.DeployID != wantID || row.Amount.Cmp(amount) != 0 {
			t.Fatalf("wrong private movement at %d", j)
		}
	}
	t.Log("h138 paid 5 M GAS while amber awaited coverage, S3 released 100 amber and M GAS 25/5, prior root cannot reuse the debit")
}
