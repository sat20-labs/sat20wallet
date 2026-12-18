//go:build xap_account_regtest && xap_plan_chain

package xap_test

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Compare the public buckets to independent wallet and fee expectations.
// Neither migrations nor native XAP outputs are enabled on this chain.
func TestAccountPlanSupply(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	peer := r.peer(t)
	f, net := r.f, &chaincfg.RegressionNetParams
	recipient, err := xap.NewHostWallet(f.root, 1)
	planOK(t, err)
	other := acctScript(t, recipient.Address(), net)
	terms := acctTerms("xapbalance", 100)
	if _, _, err := r.c.AccountSupply(ctx, terms.Ticker); !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("unregistered supply: %v", err)
	}
	send := func(height int, op accountbtc.Instruction, dest ...string) indexapi.AccountEvent {
		t.Helper()
		tx, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend, op, dest))
		planOK(t, err)
		e := sendAcct(t, f, r.c, tx, height)
		checkAcctFee(t, e, op.GasFee, true)
		r.spend = acctChange(t, f, tx)
		return e
	}
	staleTransfers(t, r.c, r.x.Chain, terms.Ticker, nil, indexapi.ErrNotFound)
	d := send(116, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)})
	verifyHolders := func(c *xap.IndexClient, heads accounteth.Heads, a indexapi.AccountSupply, left, right indexapi.AccountBalance) {
		t.Helper()
		expected := map[string]indexapi.AccountBalance{}
		if left.Spendable.Sign() != 0 || left.Immature.Sign() != 0 {
			expected[hex.EncodeToString(f.script)] = left
		}
		if right.Spendable.Sign() != 0 || right.Immature.Sign() != 0 {
			expected[hex.EncodeToString(other)] = right
		}
		total := len(expected)
		var prev string
		var cursor *xap.HolderCursor
		for {
			p, err := c.AccountHolders(ctx, r.x.Chain, terms.Ticker, cursor, 1)
			planOK(t, err)
			if p.Heads != heads || p.Chain != r.x.Chain || p.Total != total || !reflect.DeepEqual(p.Supply, a) ||
				len(p.Rows) != min(len(expected), 1) {
				t.Fatal("holder page disagrees with canonical supply")
			}
			for _, row := range p.Rows {
				want, ok := expected[row.Owner]
				if !ok || row.Owner <= prev || row.Spendable.Cmp(want.Spendable) != 0 || row.Immature.Cmp(want.Immature) != 0 {
					t.Fatal("incorrect public T holder or amount")
				}
				prev = row.Owner
				delete(expected, row.Owner)
			}
			if (p.Next == nil) != (len(expected) == 0) {
				t.Fatal("incorrect public T holder continuation")
			}
			if p.Next == nil {
				break
			}
			cursor = p.Next
		}
	}
	cursor := func() *xap.HolderCursor {
		t.Helper()
		p, err := r.c.AccountHolders(ctx, r.x.Chain, terms.Ticker, nil, 1)
		planOK(t, err)
		if p.Next == nil || p.Total != 2 {
			t.Fatal("expected another public holder")
		}
		return p.Next
	}
	stale := func(after *xap.HolderCursor) {
		t.Helper()
		got, err := r.c.AccountHolders(ctx, r.x.Chain, terms.Ticker, after, 1)
		if !errors.Is(err, indexapi.ErrChanged) || got.Next != nil || len(got.Rows) != 0 {
			t.Fatalf("stale holder page survived branch or replay change: %v", err)
		}
	}
	check := func(height, own, received, pending, burned, matureFees, pendingFees int64) {
		t.Helper()
		var first, firstGas indexapi.AccountSupply
		for j, run := range []*planChainRun{r, peer} {
			s := acctReady(t, f, run.c, height)
			a, h, err := run.c.AccountSupply(ctx, terms.Ticker)
			planOK(t, err)
			gas, gh, err := run.c.AccountSupply(ctx, "gas")
			planOK(t, err)
			if h != gh || h.Bitcoin.Height != uint64(height) || indexapi.Hex(h.Bitcoin.Hash) != s.Head.Hash ||
				a.Asset.TxID != d.TxID || a.Asset.Issued.Cmp(big.NewInt(own+received+pending+burned)) != 0 ||
				a.Bitcoin.Spendable.Cmp(big.NewInt(own+received)) != 0 || a.Bitcoin.Immature.Cmp(big.NewInt(pending)) != 0 ||
				a.Bitcoin.Burned.Cmp(big.NewInt(burned)) != 0 || a.Bitcoin.NetToM.Sign() != 0 {
				t.Fatalf("wrong public supply at %d: %+v", height, a)
			}
			left := acctBalance(t, run.c, s, f.script, terms.Ticker)
			right := acctBalance(t, run.c, s, other, terms.Ticker)
			if left.Spendable.Cmp(big.NewInt(own)) != 0 || left.Immature.Cmp(big.NewInt(pending)) != 0 ||
				right.Spendable.Cmp(big.NewInt(received)) != 0 || right.Immature.Sign() != 0 {
				t.Fatalf("individual holdings disagree with totals at %d", height)
			}
			verifyHolders(run.c, h, a, left, right)
			wantGas := new(big.Int).Sub(gas.Asset.Issued, acctGas(matureFees+pendingFees))
			if gas.Asset.TxID != r.id || gas.Bitcoin.Spendable.Cmp(wantGas) != 0 ||
				gas.Bitcoin.MatureFees.Cmp(acctGas(matureFees)) != 0 || gas.Bitcoin.PendingFees.Cmp(acctGas(pendingFees)) != 0 {
				t.Fatalf("wrong pool or GAS balance at %d: %+v", height, gas)
			}
			checkFeeRange(t, run.c, indexapi.FeeRangeRequest{Chain: r.x.Chain, From: s.StartHeight, To: uint64(height)},
				acctGas(matureFees).Int64(), acctGas(pendingFees).Int64())
			if j != 0 && (!reflect.DeepEqual(first, a) || !reflect.DeepEqual(firstGas, gas)) {
				t.Fatalf("independent supply results differ at %d", height)
			}
			first, firstGas = a, gas
		}
	}
	check(116, 0, 0, 0, 0, 0, 10000)
	acctBlocks(t, f, 5)
	acctReady(t, f, r.c, 121)
	mint := acctMint(terms.Ticker, 100, acctGas(105))
	firstMint := send(122, mint, f.addr)
	check(122, 0, 0, 100, 0, 10000, 105)
	statement := func(after *xap.BTCTCursor, size int) xap.BTCTPage {
		t.Helper()
		out, err := r.c.BTCTHistory(ctx, f.addr, terms.Ticker, after, size)
		planOK(t, err)
		if out.DeployID != d.TxID || out.Ticker != terms.Ticker || (out.Balance == nil) != (out.Next != nil) {
			t.Fatal("incorrect statement identity or premature reconciliation")
		}
		return out
	}
	// A restored address knows no ticker. Discover both public assets in
	// deployment order, then reconcile the non-GAS row with signed flows.
	discover := func(p xap.BTCTPage) *xap.BTCTHoldingsCursor {
		t.Helper()
		a, err := r.c.BTCTHoldings(ctx, f.addr, nil, 1)
		planOK(t, err)
		if a.Heads != p.Heads || len(a.Rows) != 1 || a.Next == nil || p.Balance == nil {
			t.Fatal("missing first address page or balance")
		}
		b, err := r.c.BTCTHoldings(ctx, f.addr, a.Next, 1)
		planOK(t, err)
		if b.Heads != p.Heads || len(b.Rows) != 1 || b.Next != nil || b.Rows[0].DeployID <= a.Rows[0].DeployID {
			t.Fatal("T holdings are incomplete or out of order")
		}
		gas, token := a.Rows[0], b.Rows[0]
		if gas.DeployID != r.id {
			gas, token = token, gas
		}
		if gas.DeployID != r.id || gas.Ticker != "gas" || gas.Precision != acctGasPrec ||
			gas.Spendable.Sign() <= 0 || gas.Immature.Sign() != 0 ||
			token.Precision != terms.Precision || !reflect.DeepEqual(token.AccountBalance, *p.Balance) {
			t.Fatal("discovered holdings disagree with deployment or statement")
		}
		return a.Next
	}
	staleAssets := func(cur *xap.BTCTHoldingsCursor) {
		t.Helper()
		got, err := r.c.BTCTHoldings(ctx, f.addr, cur, 1)
		if cur == nil || !errors.Is(err, indexapi.ErrChanged) || !reflect.DeepEqual(got, xap.BTCTHoldingsPage{}) {
			t.Fatalf("old address page continued under a new view: %v", err)
		}
	}
	pendingMint := statement(nil, 2)
	assets := discover(pendingMint)
	if _, err := r.c.BTCTHoldings(ctx, recipient.Address(), assets, 1); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("mixed addresses across holdings pages: %v", err)
	}
	if pendingMint.Balance == nil || len(pendingMint.Rows) != 2 || pendingMint.Rows[1].TxID != firstMint.TxID ||
		pendingMint.Rows[1].MatureAt != 128 || pendingMint.Balance.Immature.Cmp(big.NewInt(100)) != 0 ||
		pendingMint.Balance.Spendable.Sign() != 0 {
		t.Fatal("immature signed batch was not segregated in the address history")
	}
	empty, err := r.c.AccountHolders(ctx, accounteth.Chain, terms.Ticker, nil, 1)
	planOK(t, err)
	if empty.Chain != accounteth.Chain || empty.Total != 0 || len(empty.Rows) != 0 || empty.Next != nil || empty.Supply.Asset.TxID != d.TxID {
		t.Fatal("BTC immature issuance leaked into ETH holdings")
	}
	acctBlocks(t, f, 6)
	check(128, 100, 0, 0, 0, 10105, 0)
	staleAssets(assets)
	matureMint := statement(nil, 2)
	discover(matureMint)
	if matureMint.Balance == nil || matureMint.Balance.Spendable.Cmp(big.NewInt(100)) != 0 || matureMint.Balance.Immature.Sign() != 0 {
		t.Fatal("empty blocks did not mature the address's batch")
	}
	sent := send(129, oneTransfer(terms.Ticker, 35, 0), recipient.Address())
	burn := accountbtc.Instruction{Operation: envelope.Burn, GasFee: acctGas(10),
		Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{{Ticker: terms.Ticker, Amount: big.NewInt(20)}}}}}
	b := send(130, burn)
	check(130, 45, 35, 0, 20, 10105, 25)
	req := acctReq(r.spend, mint, []string{f.addr})
	if signed, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, req); !errors.Is(err, xap.ErrBTCAccountPreflight) || signed != nil {
		t.Fatalf("burn reopened exhausted issuance: %v", err)
	}
	// Use the host-only signer for the negative inclusion, as in the
	// ordinary account lifecycle case. The failed mint still owes 105.
	tx, err := xap.SignBTCAccount(ctx, f.host, net, r.x, req)
	planOK(t, err)
	rejected := sendAcct(t, f, r.c, tx, 131)
	checkAcctFee(t, rejected, acctGas(105), false)
	if len(rejected.Result.Outcomes) != 1 || rejected.Result.Outcomes[0].Reason != "insufficient remaining XAP supply" {
		t.Fatalf("wrong rejection after burn: %+v", rejected.Result)
	}
	tracked, err := r.c.BTCTransaction(ctx, tx.HostTxID())
	planOK(t, err)
	if len(tracked.Host.Prevouts) != 1 || tracked.Host.Event == nil || !reflect.DeepEqual(*tracked.Host.Event, rejected) ||
		tracked.Host.Event.Result.Registration != nil || len(tracked.Host.Event.Result.Changes) != 1 {
		t.Fatal("charged mint rejection lost its authorization or changed issuance")
	}
	check(131, 45, 35, 0, 20, 10105, 130)
	movements := func(c *xap.IndexClient, at uint64) *xap.TransferCursor {
		t.Helper()
		return transferAndBurn(t, c, r.x.Chain, terms.Ticker, d.TxID, sent.TxID, b.TxID, at)
	}
	oldTransfers := movements(r.c, 130)
	staleTransfers(t, r.c, accounteth.Chain, terms.Ticker, oldTransfers, indexapi.ErrRequest)
	staleTransfers(t, r.c, r.x.Chain, "gas", oldTransfers, indexapi.ErrRequest)
	none, err := r.c.AccountTransfers(ctx, r.x.Chain, "gas", nil, 1)
	planOK(t, err)
	if none.Total != 0 || len(none.Rows) != 0 || none.Next != nil || none.Supply.Asset.TxID != r.id {
		t.Fatal("GAS issuance or fees appeared as a public transfer")
	}
	assets = discover(statement(nil, indexapi.MaxItems))
	r.native.confirm(t, r.replay(t))
	peer.native.follow(t, r.native)
	liveReady(t, f, r.c)
	staleAssets(assets)
	staleTransfers(t, r.c, r.x.Chain, terms.Ticker, oldTransfers, indexapi.ErrChanged)
	oldTransfers = movements(r.c, 130)
	compare := func(cut indexapi.ExternalCut, mature bool, block, total int64) {
		t.Helper()
		for _, p := range []*planChainRun{r, peer} {
			liveReady(t, f, p.c)
			out, err := p.c.ExternalPosition(ctx, cut)
			planOK(t, err)
			if !out.Seen || out.Mature != mature || out.BlockFees.Cmp(acctGas(block)) != 0 ||
				out.Collected.Cmp(acctGas(total)) != 0 {
				t.Fatalf("wrong fee cutoff at BTC %d, native %d: %+v", cut.Block.Height, cut.Native.Height, out)
			}
		}
	}
	source := indexapi.ExternalCut{Chain: r.x.Chain, Native: r.native.tip(),
		Block: indexapi.TransactionBlock{Height: 131, Hash: rejected.Block.Hash}}
	compare(source, false, 105, 10235)
	compare(indexapi.ExternalCut{Chain: r.x.Chain, Native: source.Native, Block: indexapi.TransactionBlock{Height: 125}},
		true, 0, 10105)
	before := cursor()
	assets = discover(statement(nil, indexapi.MaxItems))
	history := statement(nil, 2)
	if history.Next == nil || history.Balance != nil || len(history.Rows) != 2 {
		t.Fatal("expected a statement cursor after the mint")
	}
	if _, err := r.c.BTCTHistory(ctx, f.addr, "gas", history.Next, 2); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("statement cursor accepted for another ticker: %v", err)
	}
	rejectOld := func(old *xap.BTCTCursor) {
		t.Helper()
		bad, err := r.c.BTCTHistory(ctx, f.addr, terms.Ticker, old, 2)
		if old == nil || !errors.Is(err, indexapi.ErrChanged) || !reflect.DeepEqual(bad, xap.BTCTPage{}) {
			t.Fatalf("old statement survived a replacement or replay: %v", err)
		}
	}
	if _, err := r.c.AccountHolders(ctx, r.x.Chain, "gas", before, 1); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("accepted holder cursor for another asset: %v", err)
	}
	if _, err := r.c.AccountHolders(ctx, accounteth.Chain, terms.Ticker, before, 1); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("accepted holder cursor for another chain: %v", err)
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{b.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	check(130, 65, 35, 0, 0, 10105, 15)
	only, err := r.c.AccountTransfers(ctx, r.x.Chain, terms.Ticker, nil, 1)
	planOK(t, err)
	if only.Total != 1 || len(only.Rows) != 1 || only.Next != nil || only.Rows[0].TxID != sent.TxID ||
		only.Supply.Bitcoin.Burned.Sign() != 0 {
		t.Fatal("detached burn remained in public circulation")
	}
	acctBlocks(t, f, 1)
	check(131, 45, 35, 0, 20, 10105, 130)
	stale(before)
	staleAssets(assets)
	rejectOld(history.Next)
	for _, p := range []*planChainRun{r, peer} {
		s := acctReady(t, f, p.c, 131)
		if !acctTx(t, p.c, s, b.TxID).Result.Accepted() || acctTx(t, p.c, s, rejected.TxID).Result.Accepted() {
			t.Fatal("re-inclusion changed burn or excess mint outcome")
		}
	}
	staleTransfers(t, r.c, r.x.Chain, terms.Ticker, oldTransfers, indexapi.ErrChanged)
	movements(peer.c, 131)
	oldTransfers = movements(r.c, 131)
	before = cursor()
	assets = discover(statement(nil, indexapi.MaxItems))
	history = statement(nil, 2)
	r.dir = t.TempDir()
	r.start(t)
	staleTransfers(t, r.c, r.x.Chain, terms.Ticker, oldTransfers, indexapi.ErrChanged)
	movements(r.c, 131)
	t.Log("BTC transfer 35 and burn 20 at 130 -> detached -> 131, no fee-only GAS rows, stale cursors rejected after native advance, branch change and cold replay")
	stale(before)
	staleAssets(assets)
	rejectOld(history.Next)
	history = statement(nil, 2)
	if history.Next == nil || len(history.Rows) != 2 {
		t.Fatal("missing first page after a cold replay")
	}
	history.Rows[1].Received.SetInt64(0)
	end := statement(history.Next, 3)
	if len(end.Rows) != 3 || end.Balance == nil || end.Balance.Spendable.Cmp(big.NewInt(45)) != 0 ||
		end.Balance.Immature.Sign() != 0 || end.Rows[0].Sent.Cmp(big.NewInt(35)) != 0 ||
		end.Rows[1].TxID != b.TxID || end.Rows[1].Sent.Cmp(big.NewInt(20)) != 0 || end.Rows[2].TxID != rejected.TxID ||
		end.Rows[1].Block != end.Rows[2].Block || end.Rows[1].Position >= end.Rows[2].Position ||
		end.Rows[2].Accepted || end.Rows[2].Received.Sign() != 0 || end.Rows[2].Fee.Cmp(acctGas(105)) != 0 {
		t.Fatal("cold statement lost the burn, the charged rejection or same-block ordering")
	}
	discover(end)
	t.Log("T address discovery matched two deployments, pending and spendable amounts, fork and cold replay")
	t.Log("T address replay reconciled the 100-unit batch, 35 sent, 20 burned and a fee-only mint rejection")
	batches, err := r.c.AccountMints(ctx, terms.Ticker, nil, indexapi.MaxItems)
	planOK(t, err)
	if len(batches.Rows) != 1 || batches.Rows[0].TxID != firstMint.TxID || batches.Next != nil ||
		batches.Rows[0].Issued.Cmp(big.NewInt(100)) != 0 || batches.Supply.Bitcoin.Burned.Cmp(big.NewInt(20)) != 0 {
		t.Fatal("a paid rejection or burn changed the confirmed mint history")
	}
	check(131, 45, 35, 0, 20, 10105, 130)
	t.Log("SDK reconciled public holder pages with spendable and immature supply, rejected a stale branch and a stale replay")
	t.Log("issued=100, holders=45+35, burned=20, GAS fees mature=10105 pending=130 after replacement and cold replay")
	if _, err := r.c.ExternalPosition(ctx, source); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("detached BTC fee cutoff survived replay: %v", err)
	}
	// Both the burn and the rejected mint now appear in the same block.
	source.Block.Hash = acctReady(t, f, r.c, 131).Head.Hash
	compare(source, false, 115, 10235)
	acctBlocks(t, f, 6)
	check(137, 45, 35, 0, 20, 10235, 0)
	r.native.confirm(t, r.replay(t))
	peer.native.follow(t, r.native)
	compare(source, false, 115, 10235)
	// The live tip has advanced six blocks, but the original observation
	// has not. Only a newer native commitment can mature this cutoff.
	if seen, err := r.c.MatureFeeRange(ctx, source, nil); !errors.Is(err, indexapi.ErrNotReady) || seen.Total != nil {
		t.Fatalf("a later live tip matured an older fee observation: %v", err)
	}
	source.Native = r.native.tip()
	compare(source, true, 115, 10235)
	t.Log("both readers retained the failed mint fee, recomputed 105 to 115 in the replacement block and matured F(131)=10235 at T=137")
	base := source
	base.Block = indexapi.TransactionBlock{Height: 122, Hash: firstMint.Block.Hash}
	old := indexapi.TransactionBlock{Height: 130, Hash: b.Block.Hash}
	for _, c := range []*xap.IndexClient{r.c, peer.c} {
		first, err := c.MatureFeeRange(ctx, base, nil)
		planOK(t, err)
		rest, err := c.MatureFeeRange(ctx, source, &base.Block)
		planOK(t, err)
		if first.Heads != rest.Heads || first.From != 102 || first.Cut != base || first.Total.Cmp(acctGas(10105)) != 0 ||
			rest.From != 123 || rest.Cut != source || rest.Total.Cmp(acctGas(130)) != 0 {
			t.Fatal("fee intervals missed or duplicated a boundary, burn or failed mint")
		}
		if bad, err := c.MatureFeeRange(ctx, source, &old); !errors.Is(err, indexapi.ErrChanged) || bad.Total != nil {
			t.Fatalf("detached starting block used for fee calculation: %v", err)
		}
		if bad, err := c.MatureFeeRange(ctx, source, &source.Block); !errors.Is(err, indexapi.ErrRequest) || bad.Total != nil {
			t.Fatalf("repeated cutoff produced another interval: %v", err)
		}
	}
	// Keep a real fee in the final block of a two-page interval.
	acctBlocks(t, f, 64)
	acctReady(t, f, r.c, 201)
	r.spend = acctChange(t, f, tx)
	final := send(202, oneTransfer(terms.Ticker, 1, 0), recipient.Address())
	acctBlocks(t, f, 6)
	head := acctReady(t, f, r.c, 208)
	r.native.confirm(t, r.replay(t))
	liveReady(t, f, r.c)
	cut := indexapi.ExternalCut{Chain: source.Chain, Native: r.native.tip(),
		Block: indexapi.TransactionBlock{Height: 202, Hash: final.Block.Hash}}
	all, err := r.c.MatureFeeRange(ctx, cut, nil)
	planOK(t, err)
	tail, err := r.c.MatureFeeRange(ctx, cut, &source.Block)
	planOK(t, err)
	if all.Total.Cmp(acctGas(10250)) != 0 || all.Total.Cmp(head.Fees) != 0 || tail.Total.Cmp(acctGas(15)) != 0 ||
		all.From != 102 || tail.From != 132 || all.Cut != cut || tail.Cut != cut || all.Heads != tail.Heads {
		t.Fatal("last page of a 101-block interval did not reconcile with the source ledger")
	}
	moved := false
	changing, err := xap.NewIndexClient(r.endpoint, head.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == indexapi.FeeRangePath {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			defer body.Close()
			var q indexapi.FeeRangeRequest
			if err := json.NewDecoder(body).Decode(&q); err != nil {
				return nil, err
			}
			if q.From == 202 && q.To == 202 && q.ExpectedView != nil && !moved {
				moved = true
				r.native.confirm(t, r.replay(t))
				liveReady(t, f, r.c)
			}
		}
		return http.DefaultTransport.RoundTrip(req)
	}))
	planOK(t, err)
	if bad, err := changing.MatureFeeRange(ctx, cut, nil); !moved || !errors.Is(err, indexapi.ErrChanged) ||
		!reflect.DeepEqual(bad, xap.MatureFees{}) {
		t.Fatalf("mixed native views returned a fee range: moved=%v err=%v", moved, err)
	}
	t.Log("mature BTC gross fees 10105 + 130 + 15 GAS, 102..202 spans two reads, native-only advance rejected")
}
