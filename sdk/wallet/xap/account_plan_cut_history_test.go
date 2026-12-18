//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	btc "github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// The source can be independent of the unresolved ETH mint (BTC), or
// an earlier complete interval on the same host (ETH).
func TestAccountPlanHistoricalCut(t *testing.T) {
	t.Run("BTC", func(t *testing.T) { historicalCut(t, uint32(envelope.Regtest)) })
	t.Run("ETH", func(t *testing.T) { historicalCut(t, accounteth.Chain) })
}

func historicalCut(t *testing.T, chain uint32) {
	t.Helper()
	r, funding, registered := planRegisteredGas(t, 25)
	ctx, n, f := t.Context(), r.native, r.f
	source, err := r.c.BTCTransaction(ctx, registered.Registration.Source)
	planOK(t, err)
	r.spend = acctSpend{prev: source.Host.Original, vout: 0}
	// Each scenario reserves exactly 105 GAS for the later mint.
	const single = 10 + 5 + wantCrossFee
	creditAmount, fee, next := int64(105), int64(2*single), int64(10000)
	cutoff, payAt, mintAt := uint64(123), uint64(35), uint64(130)
	if chain == accounteth.Chain {
		creditAmount, fee, next = 105+25+single, single, 0
		cutoff, payAt, mintAt = 130, 36, 387
	}
	credit := payPlanItem(t, r, 122, true, "", []txcore.TieredPublicAsset{
		{Ticker: "gas", Amount: acctGas(creditAmount), Precision: acctGasPrec},
	})
	n.confirm(t, r.replay(t))
	claimAt(t, r, credit, "", 34)
	var outbound string
	if chain == accounteth.Chain {
		r.ethThrough(t, 129)
		dest := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: r.x.Chain, PublicCondition: f.script,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(25), Precision: acctGasPrec}}}
		item := sendCutETH(t, r, accounteth.Instruction{Operation: envelope.Transfer, GasFee: acctGas(single),
			Exports: []txcore.TieredTransferOutput{dest}}, 130)
		outbound = item.Event.TxID
		r.ethThrough(t, 258)
		n.confirm(t, r.replay(t))
		r.replay(t)
	}
	parent := n.tip()
	pool, err := r.c.FeePoolAt(ctx, chain, parent)
	planOK(t, err)
	if parent.Height+1 != payAt || pool.Through == nil || pool.Through.Height != cutoff || pool.Mature.Cmp(acctGas(fee)) != 0 {
		t.Fatalf("wrong mature fees before withdrawal at S%d", payAt)
	}
	late := r.peer(t)
	late.native.follow(t, n)
	late.replay(t)
	early := r.peer(t)
	settleFeeCut(t, r, early, f.host, funding, pool, fee)
	paid := n.tip()
	if paid.Height != payAt || early.native.tip() != paid {
		t.Fatal("early observer did not accept the original withdrawal")
	}

	// In the ETH case the observer has already imported the payout, but
	// has not seen the registration of the source whose fee it collected.
	if chain == accounteth.Chain {
		item, err := r.c.ETHExport(ctx, outbound)
		planOK(t, err)
		tx, err := item.Anchor(0)
		planOK(t, err)
		ack, err := r.c.BroadcastETHAnchor(ctx, tx)
		planOK(t, err)
		if ack.Result != "submitted" || ack.HostTxID != tx.TxHash().String() {
			t.Fatal("wrong registration in the native pool")
		}
		n.accept(t, r.replay(t), n.templates(t, n.pool)(tx))
		n.pool.RemoveTransaction(btcutil.NewTx(tx), false)
		r.replay(t)
	}

	// Only the final block observes six successors of the deployment.
	in := acctFundRecipient(t, f, f.addr, f.script, 130, r.c)
	terms := acctTerms("xapcut", 100)
	terms.SelfMint, terms.MintChain = false, accounteth.Chain
	deploy, err := r.c.SignBTCAccount(ctx, f.host, &btc.RegressionNetParams, r.x, acctReq(in,
		accountbtc.Instruction{Operation: envelope.Deploy, GasFee: acctGas(10000), Terms: &terms}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, deploy, 131), acctGas(10000), true)
	acctBlocks(t, f, 6)
	n.confirm(t, r.replay(t))
	r.ethThrough(t, mintAt-1)
	q, err := r.c.ETHMintBatch(ctx, terms.Ticker)
	planOK(t, err)
	if q.Opening != mintAt || q.Height != mintAt || q.Minimum.Cmp(acctGas(105)) != 0 {
		t.Fatalf("expected mint eligibility at ETH %d", mintAt)
	}
	mint := accounteth.Instruction{Operation: envelope.Mint, GasFee: q.Minimum,
		Assets: []txcore.TieredPublicAsset{{Ticker: terms.Ticker, Amount: q.Amount}}}
	from := r.g.payer
	included := sendCutETH(t, r, mint, mintAt)
	if included.Heads.Bitcoin.Height != 137 || included.Heads.Ethereum.Height != mintAt || included.Event.Result.Fee.Cmp(acctGas(105)) != 0 {
		t.Fatal("the complete view failed to settle the mint")
	}
	check := func(run *planChainRun) {
		t.Helper()
		run.replay(t)
		got, err := run.c.FeePoolAt(ctx, chain, n.tip())
		planOK(t, err)
		bal, err := run.c.ETHBalance(ctx, from, terms.Ticker)
		planOK(t, err)
		gas, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if got.Heads != gas.Heads || gas.Heads.ReplayEpoch == "" {
			t.Fatal("fee pool and GAS supply must share one local replay view")
		}
		want := included.Heads
		if run != r {
			if gas.Heads.ReplayEpoch == want.ReplayEpoch {
				t.Fatal("independent ledger reused the original replay epoch")
			}
			want.ReplayEpoch = gas.Heads.ReplayEpoch
		}
		if got.Heads != want {
			t.Fatalf("historical replay view mismatch: got %+v, want %+v", got.Heads, want)
		}
		checkCutProgress(t, run, want.Native, cutPoint(want.Bitcoin), cutPoint(want.Ethereum), 0)
		if got.PaidThrough == nil || *got.PaidThrough != *pool.Through ||
			got.Withdrawn.Cmp(acctGas(fee)) != 0 || got.Mature.Cmp(acctGas(next)) != 0 ||
			bal.DeployID != deploy.HostTxID() || bal.Immature.Cmp(big.NewInt(100)) != 0 || bal.Spendable.Sign() != 0 ||
			gas.Supply.Ethereum.PendingFees.Cmp(acctGas(105)) != 0 || gas.Supply.Native.Cmp(acctGas(25+fee)) != 0 {
			t.Fatal("the historical payment, mint or fee was lost or counted twice")
		}
		if chain == accounteth.Chain {
			item, err := run.c.TrackETHExport(ctx, outbound, 0)
			planOK(t, err)
			if item.Heads != gas.Heads || item.Bitcoin == nil || item.Bitcoin.Height != 135 ||
				len(item.Receipts) != 1 || item.Receipts[0].Native.Height != 37 ||
				gas.Supply.Ethereum.InTransit.Sign() != 0 || gas.Supply.Ethereum.MatureFees.Sign() != 0 ||
				gas.Supply.Bitcoin.MatureFees.Cmp(acctGas(10000+2*single)) != 0 || gas.Supply.Bitcoin.Withdrawn.Sign() != 0 {
				t.Fatal("settled ETH fees affected the BTC fee pool or the registered principal")
			}
		}
	}
	check(r)
	btcHead := cutPoint(included.Heads.Bitcoin)
	ethHead := indexapi.Frontier{Height: int64(mintAt), Hash: included.Event.BlockHash}
	if chain == accounteth.Chain {
		waitCutOrigin(t, early, paid, btcHead, ethHead, mintAt, terms.Ticker)
		prev, err := early.native.live.PlanExport(ctx, accounteth.Chain, outbound)
		planOK(t, err)
		if prev.ETHHead != ethHead || prev.ETH == nil || prev.ETH.Height != cutoff || prev.ETH.TxID != outbound ||
			prev.ETH.Result.Fee.Cmp(acctGas(fee)) != 0 {
			t.Fatal("missing previously settled debit before the mint gap")
		}
	}
	early.native.follow(t, n)
	check(early)
	t.Logf("prior S%d withdrawal retained through mint at ETH %d, both views agree", payAt, mintAt)

	waitCutOrigin(t, late, parent, btcHead, ethHead, mintAt, terms.Ticker)
	l := late.native
	prev, receipt, err := l.live.NativePrevious(parent, btcHead, funding)
	planOK(t, err)
	if receipt.TxID != registered.Registration.TxID || len(prev.Output.Assets) != 1 ||
		prev.Output.Assets[0].Amount.Value.Cmp(acctGas(25)) != 0 {
		t.Fatal("missing mature withdrawal funding on the native parent")
	}
	cut := indexapi.ExternalCut{Chain: chain, Native: parent, Block: *pool.Through}
	_, cutErr := l.live.NativeFeeCut(ctx, btcHead, cut)
	if !errors.Is(cutErr, chainview.ErrNotReady) {
		t.Fatalf("an incomplete ledger authorized a new withdrawal: %v", cutErr)
	}
	checkCutEvidence(t, l, btcHead, ethHead, cut, fee)
	original, err := n.node.BlockByHeight(int32(payAt))
	planOK(t, err)
	raw, err := original.Bytes()
	planOK(t, err)
	block, err := btcutil.NewBlockFromBytes(raw)
	planOK(t, err)
	block.SetHeight(int32(payAt))
	if *block.Hash() != paid.Hash || block.MsgBlock().Header.PrevBlock != parent.Hash || len(block.Transactions()) != 2 {
		t.Fatal("wrong historical withdrawal block or parent")
	}
	if src, ok := txscript.NativeXAPWithdrawSource(block.Transactions()[1].MsgTx()); !ok || src != chain {
		t.Fatal("historical block has no withdrawal")
	}
	if install, err := l.node.PrepareIndexedNativeSpend(block.Transactions()[1]); install != nil || !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("pool preparation used incomplete settlement evidence: %v", err)
	}
	// Recreate the original unsigned proposal on a separate copy. The
	// historical import below must still check the actual signed bytes.
	planOK(t, sn.ValidatePOSWitnessCommitment(block, false))
	proposal := block.MsgBlock().Copy()
	input := proposal.Transactions[0].TxIn[0]
	input.Witness = input.Witness[:1]
	planOK(t, sn.ValidatePOSWitnessCommitment(btcutil.NewBlock(proposal), true))
	if err := l.node.CheckPlanCandidate(proposal); !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("late observer permitted a proposal before the mint evidence: %v", err)
	}
	if err := l.node.CheckConnectBlockTemplate(btcutil.NewBlock(proposal.Copy())); !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("template used incomplete settlement evidence: %v", err)
	}
	l.refuseApproval(t, proposal, func(err error) bool { return errors.Is(err, chainview.ErrNotReady) })
	t.Logf("S%d pinned BTC 137 and ETH %d, mature 25 GAS input, chain %d through %d paid %d at S%d on two nodes, new withdrawal blocked: %v", parent.Height, mintAt, chain, cutoff, fee, payAt, cutErr)
	if chain == uint32(envelope.Regtest) {
		included = forkAfterCut(t, r, late, block, included, cut, terms.Ticker)
		ethHead = cutPoint(included.Heads.Ethereum)
		check(r)
		check(early)
		// The failed import did not consume the input or advance the fee pool.
		if _, _, err := l.live.NativePrevious(parent, btcHead, funding); err != nil {
			t.Fatalf("funding no longer available after ETH replacement: %v", err)
		}
		facts, err := l.live.HistoricalFeeCut(ctx, btcHead, ethHead, cut)
		planOK(t, err)
		if facts.PaidThrough != nil || facts.Withdrawn.Sign() != 0 || facts.Collected.Cmp(acctGas(fee)) != 0 {
			t.Fatal("uncommitted withdrawal changed the BTC fee interval")
		}
	}
	main, orphan, err := l.node.ProcessBlock(block, sn.BFNone)
	if err != nil || !main || orphan || l.tip() != paid {
		t.Fatalf("historical S%d withdrawal before mint evidence: main=%v orphan=%v tip=%d error=%v", payAt, main, orphan, l.tip().Height, err)
	}
	l.advanceSorter(t, int32(payAt))
	waitCutOrigin(t, late, paid, btcHead, ethHead, mintAt, terms.Ticker)
	if _, err := l.live.HistoricalFeeCut(ctx, btcHead, ethHead, cut); !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("previous parent still supplied historical fees: %v", err)
	}
	cut.Native = paid
	paidFacts, err := l.live.HistoricalFeeCut(ctx, btcHead, ethHead, cut)
	planOK(t, err)
	if paidFacts.PaidThrough == nil || *paidFacts.PaidThrough != cut.Block || paidFacts.Withdrawn.Cmp(acctGas(fee)) != 0 {
		t.Fatal("historical replay lost the paid interval")
	}
	if _, err := paidFacts.Claim(chain); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("settled historical interval was reusable: %v", err)
	}
	var gapDir string
	if chain == accounteth.Chain {
		// Keep this stopped writer's real store, where 387 is collected
		// and the last fully executed ETH block is 386. Continue normal
		// catch-up on an independent empty index with the same node.
		saved, err := l.live.InspectRecovery()
		planOK(t, err)
		if saved.AppliedETH.Height != ethHead.Height-1 || saved.LastETH.Height >= ethHead.Height {
			t.Fatalf("missing pending execution position: %+v", saved)
		}
		late.stop()
		gapDir, late.dir = late.dir, t.TempDir()
		late.servePlan(t)
		waitCutOrigin(t, late, paid, btcHead, ethHead, mintAt, terms.Ticker)
	}
	l.follow(t, n)
	check(late)
	late.dir = t.TempDir()
	late.reopenNative(t)
	check(late)
	t.Logf("S%d imported before mint evidence, settled %d GAS once, caught up at S%d and cold replay agreed", payAt, fee, n.tip().Height)
	if gapDir != "" {
		early.stop()
		r.stop()
		late.stop()
		late.dir = gapDir
		late.forkPastMint(t, ethHead)
	}
}

// Only the unexecuted block makes the depth 129 instead of 128.
// Reconnect the same stopped database to Geth after the replacement.
func (r *planChainRun) forkPastMint(t *testing.T, old indexapi.Frontier) {
	t.Helper()
	common := uint64(old.Height) - 129
	var ignored any
	regtestRPC(t, r.g.url, "debug_setHead", []any{fmt.Sprintf("0x%x", common)}, false, &ignored)
	var dev []string
	regtestRPC(t, r.g.url, "eth_accounts", []any{}, false, &dev)
	if len(dev) == 0 {
		t.Fatal("missing Geth faucet")
	}
	var replacement string
	regtestRPC(t, r.g.url, "eth_sendTransaction", []any{map[string]string{
		"from": dev[0], "to": r.g.payer.Hex(), "value": "0x0", "gas": "0x5208"}}, false, &replacement)
	if r.g.receipt(t, replacement) != common+1 {
		t.Fatal("wrong first replacement block")
	}
	r.servePlan(t)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	for {
		status, err := r.c.AccountStatus(ctx)
		planOK(t, err)
		if status.Ready || status.Fees != nil {
			t.Fatal("old applied prefix was served after replacement of 129 raw blocks")
		}
		if status.Reason == "reorg_exceeds_limit" {
			break
		}
		if status.Reason != "indexing_or_reorganizing" || ctx.Err() != nil {
			t.Fatalf("missing deep fork stop: %s", status.Reason)
		}
		time.Sleep(25 * time.Millisecond)
	}
	halt := r.checkHalt(t, 0, 129)
	if halt.Ethereum.Indexed != old || halt.Ethereum.Ancestor.Height != int64(common) ||
		halt.AppliedETH.Height != old.Height-1 || halt.AppliedETH.Hash == "" || halt.LastETH.Height >= old.Height {
		t.Fatalf("depth computed from the lower applied or published position: %+v", halt)
	}
	t.Logf("reopened with ETH applied at %d, indexed at %d, ancestor %d: stopped at 129 raw blocks", halt.AppliedETH.Height, old.Height, common)
}

// Change only ETH's branch after a successful BTC fee lookup. The BTC
// head, the native parent and the pending mint all remain identical.
func forkAfterCut(t *testing.T, r, late *planChainRun, block *btcutil.Block, mint xap.ETHAccountStatus, cut indexapi.ExternalCut, ticker string) xap.ETHAccountStatus {
	t.Helper()
	l := late.native
	parent := l.tip()
	btcHead := cutPoint(mint.Heads.Bitcoin)
	height := mint.Event.Height + 1
	read := func(forked bool) (xap.ETHAccountStatus, indexapi.Frontier) {
		t.Helper()
		got, err := r.c.ETHTransaction(t.Context(), mint.Event.TxID)
		planOK(t, err)
		want := mint.Heads
		want.Ethereum = got.Heads.Ethereum
		if forked {
			if got.Heads.ReplayEpoch == "" || got.Heads.ReplayEpoch == want.ReplayEpoch {
				t.Fatal("ETH replacement must publish a new replay epoch")
			}
			want.ReplayEpoch = got.Heads.ReplayEpoch
		}
		if got.Heads != want || got.Heads.Ethereum.Height != height || got.Event == nil ||
			got.Event.BlockHash != mint.Event.BlockHash || got.Event.Height != mint.Event.Height ||
			!got.Event.Result.Accepted() || !bytes.Equal(got.Host.Original, mint.Host.Original) {
			t.Fatal("ETH tip change must preserve the signed mint and both other branches")
		}
		head := cutPoint(got.Heads.Ethereum)
		waitCutOrigin(t, late, parent, btcHead, head, mint.Event.Height, ticker)
		return got, head
	}
	r.ethThrough(t, height)
	_, old := read(false)
	var replaced xap.ETHAccountStatus
	l.afterCut = func(ctx context.Context, pinned indexapi.Frontier) {
		l.afterCut = nil
		if pinned != old {
			t.Fatal("withdrawal was not prepared against the original ETH tip")
		}
		// Replace the empty marker block with an actual zero-value self
		// transfer. Neither block contains an XAP operation.
		var reply any
		regtestRPC(t, r.g.url, "debug_setHead", []any{fmt.Sprintf("0x%x", mint.Event.Height)}, false, &reply)
		r.ethSelfThrough(t, height)
		var next indexapi.Frontier
		replaced, next = read(true)
		if next == old || ctx.Err() != nil {
			t.Fatalf("ETH replacement did not complete inside the fee read: %v", ctx.Err())
		}
	}
	main, orphan, err := l.node.ProcessBlock(block, sn.BFNone)
	if replaced.Event == nil || !errors.Is(err, chainview.ErrNotReady) || main || orphan ||
		l.tip() != parent || l.node.MainChainHasBlock(block.Hash()) {
		t.Fatalf("expected stale fee evidence refusal: main=%v orphan=%v tip=%d error=%v", main, orphan, l.tip().Height, err)
	}
	if _, err := l.live.HistoricalFeeCut(t.Context(), btcHead, old, cut); !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("replaced ETH branch still supplied historical fees: %v", err)
	}
	t.Logf("ETH %d changed after BTC fee lookup, S%d stayed at its parent", height, block.Height())
	return replaced
}

// Exercise the same local source as the node. Checking the incomplete ETH
// block here prevents a prior maturity rejection from masking the boundary.
func checkCutEvidence(t *testing.T, l *planNativeHost, btcHead, ethHead indexapi.Frontier, cut indexapi.ExternalCut, fee int64) {
	t.Helper()
	ctx := t.Context()
	facts, err := l.live.HistoricalFeeCut(ctx, btcHead, ethHead, cut)
	planOK(t, err)
	claim, err := facts.Claim(cut.Chain)
	planOK(t, err)
	if facts.Block != cut.Block || facts.PaidThrough != nil || claim.Amount != acctGas(fee).String() {
		t.Fatal("wrong amount or cutoff in the historical source")
	}
	gap := indexapi.ExternalCut{Chain: accounteth.Chain, Native: cut.Native,
		Block: indexapi.TransactionBlock{Height: uint64(ethHead.Height), Hash: ethHead.Hash}}
	if _, err := l.live.HistoricalFeeCut(ctx, btcHead, ethHead, gap); !errors.Is(err, state.ErrNotReady) {
		t.Fatalf("first unresolved ETH block released its fees: %v", err)
	}
	wrong := cut
	wrong.Block.Hash = indexapi.Hex(cut.Native.Hash)
	if _, err := l.live.HistoricalFeeCut(ctx, btcHead, ethHead, wrong); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("historical source accepted wrong cutoff hash: %v", err)
	}
	for _, host := range []string{"BTC", "ETH"} {
		b, e := btcHead, ethHead
		if host == "BTC" {
			b.Hash = wrong.Block.Hash
		} else {
			e.Hash = wrong.Block.Hash
		}
		if _, err := l.live.HistoricalFeeCut(ctx, b, e, cut); !errors.Is(err, chainview.ErrNotReady) {
			t.Fatalf("historical source accepted a different %s branch: %v", host, err)
		}
	}
}

func sendCutETH(t *testing.T, r *planChainRun, op accounteth.Instruction, height uint64) xap.ETHAccountStatus {
	t.Helper()
	ctx, from, f := t.Context(), r.g.payer, r.f
	cost, err := r.c.ETHAccountFees(ctx, op, from, from)
	planOK(t, err)
	nonce, err := indexapi.DecimalUint(cost.Nonce)
	planOK(t, err)
	budget := xap.EthereumFeeBudget{Nonce: nonce, GasLimit: 120000, MaxPriorityFeePerGas: big.NewInt(1000000000),
		MaxFeePerGas: big.NewInt(5000000000), MaxFeeWei: big.NewInt(600000000000000)}
	ex := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	signed, err := f.host.SignETHAccount(ctx, r.c, r.g.network, ex, from, op, budget)
	planOK(t, err)
	ack, err := r.c.BroadcastETHAccount(ctx, r.g.network, signed)
	planOK(t, err)
	if ack.Result != "submitted" || "0x"+ack.HostTxID != signed.HostTxID() || r.g.receipt(t, signed.HostTxID()) != height {
		t.Fatalf("wrong ETH inclusion at %d", height)
	}
	r.replay(t)
	included, err := r.c.ETHTransaction(ctx, ack.HostTxID)
	planOK(t, err)
	if included.Event == nil || !included.Event.Result.Accepted() || included.Event.Height != height ||
		included.Event.Result.Fee.Cmp(op.GasFee) != 0 {
		t.Fatalf("ETH instruction at %d was not settled at the signed fee", height)
	}
	return included
}

func cutPoint(p chainview.Point) indexapi.Frontier {
	return indexapi.Frontier{Height: int64(p.Height), Hash: indexapi.Hex(p.Hash)}
}

func checkCutProgress(t *testing.T, run *planChainRun, parent chainview.Point, b, e indexapi.Frontier, pending uint64) {
	t.Helper()
	out, err := run.c.PlanProgress(t.Context())
	planOK(t, err)
	hash, err := run.native.node.BlockHashByHeight(int32(parent.Height))
	planOK(t, err)
	if hash == nil || *hash != parent.Hash {
		t.Fatal("progress query lost the expected native parent")
	}
	want := indexapi.PlanPositions{Bitcoin: b, Ethereum: e,
		Native:     indexapi.Frontier{Height: int64(parent.Height), Hash: hash.String()},
		ETHGenesis: run.g.network.Genesis, PendingMint: pending}
	if out.Ready != (pending == 0) || pending != 0 && out.Reason != indexapi.PendingETHMint ||
		out.Observed == nil || *out.Observed != want || out.Genesis != btc.RegressionNetParams.GenesisHash.String() {
		t.Fatalf("wrong public progress: ready=%t reason=%q observed=%+v want=%+v", out.Ready, out.Reason, out.Observed, want)
	}
}

// A public ready check would wait for the missing deployment observation.
// Check both pinned heads and the exact native parent on the follower.
func waitCutOrigin(t *testing.T, run *planChainRun, parent chainview.Point, btcHead, ethHead indexapi.Frontier, pending uint64, ticker string) {
	t.Helper()
	ctx, l := t.Context(), run.native
	for until := time.Now().Add(40 * time.Second); ; {
		p, b, be := l.live.BTCOrigin()
		a, e, ee := l.live.ETHOrigin()
		if be == nil && ee == nil && p == parent && a == parent && b == btcHead && e == ethHead {
			break
		}
		if time.Now().After(until) || be != nil && !errors.Is(be, chainview.ErrNotReady) ||
			ee != nil && !errors.Is(ee, chainview.ErrNotReady) {
			t.Fatalf("historical sources not pinned: BTC %d (%v), ETH %d (%v)", b.Height, be, e.Height, ee)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	checkCutProgress(t, run, parent, btcHead, ethHead, pending)
	status, err := run.c.AccountStatus(ctx)
	planOK(t, err)
	if status.Ready || status.Fees != nil {
		t.Fatal("late observer published a ledger before the mint evidence")
	}
	if _, err := run.c.ETHBalance(ctx, run.g.payer, ticker); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("wallet received a pending balance: %v", err)
	}
}
