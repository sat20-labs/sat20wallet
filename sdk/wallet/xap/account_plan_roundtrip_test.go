//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"slices"
	"testing"

	btc "github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// One ETH debit produces two distinct registrations. Both routes end
// at a BTC account which owns no Bitcoin outpoint at registration time.
func TestAccountPlanRoundTrip(t *testing.T) {
	// Recheck a settled BTC payout before relying on a historical ETH
	// debit. The later mint must not prevent replay of this earlier cut.
	r, peer, firstCut := paidBTCInterval(t)
	ctx, n := t.Context(), r.native
	// Fund two identical two-destination transfers and one intervening mint.
	const (
		awayFee = 10 + 2*(5+wantCrossFee)
		oneSend = 50 + awayFee
		reserve = oneSend + 105
	)
	credit := payPlanItem(t, r, 122, true, "", []txcore.TieredPublicAsset{
		{Ticker: "gas", Amount: acctGas(oneSend + reserve), Precision: acctGasPrec},
	})
	n.confirm(t, r.replay(t))
	claimAt(t, r, credit, "", 36)
	const btcArrival = 135 // BTC 129 observed at both receipts, plus six
	owner, restore := offlineBTCAccount(t)
	script := acctScript(t, owner, &btc.RegressionNetParams)
	r.ethThrough(t, 129)
	r.replay(t)
	item := func(chain uint32, lock []byte) txcore.TieredTransferOutput {
		return txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: chain, PublicCondition: lock,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(25), Precision: acctGasPrec}}}
	}
	instr := accounteth.Instruction{Operation: envelope.Transfer, GasFee: acctGas(awayFee),
		Exports: []txcore.TieredTransferOutput{item(uint32(sncommon.DevXAPSNChain), r.f.script), item(r.x.Chain, script)}}
	sender := r.g.payer
	// Exports are self-addressed on the host. A different to must fail
	// before the wallet signs or submits the transaction.
	wrong := sender
	wrong[0] ^= 1
	if _, err := r.c.PreviewETH(ctx, instr, sender, wrong); !errors.Is(err, accounteth.ErrCarrier) {
		t.Fatalf("ETH export accepted a different host recipient: %v", err)
	}
	sendETH := func(op accounteth.Instruction, height uint64) string {
		t.Helper()
		quote, err := r.c.ETHAccountFees(ctx, op, sender, sender)
		planOK(t, err)
		nonce, err := indexapi.DecimalUint(quote.Nonce)
		planOK(t, err)
		budget := xap.EthereumFeeBudget{Nonce: nonce, GasLimit: 120000, MaxPriorityFeePerGas: big.NewInt(1000000000),
			MaxFeePerGas: big.NewInt(5000000000), MaxFeeWei: big.NewInt(600000000000000)}
		signed, err := r.f.host.SignETHAccount(ctx, r.c, r.g.network, envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, sender, op, budget)
		planOK(t, err)
		ack, err := r.c.BroadcastETHAccount(ctx, r.g.network, signed)
		planOK(t, err)
		if ack.Result != "submitted" || "0x"+ack.HostTxID != signed.HostTxID() || r.g.receipt(t, signed.HostTxID()) != height {
			t.Fatalf("unexpected ETH inclusion at %d", height)
		}
		return ack.HostTxID
	}
	host := sendETH(instr, 130)
	r.ethThrough(t, 258)
	n.confirm(t, r.replay(t))
	r.replay(t)
	history, err := r.c.ETHTHistory(ctx, sender, "gas", nil, 2)
	planOK(t, err)
	if history.Next != nil || len(history.Rows) != 1 || len(history.Deposits) != 1 || history.Balance == nil ||
		history.Deposits[0].ETHAt != 129 || history.Deposits[0].Amount.Cmp(acctGas(oneSend+reserve)) != 0 ||
		history.Rows[0].TxID != host || !history.Rows[0].Accepted ||
		history.Rows[0].Requested == nil || history.Rows[0].Requested.Cmp(acctGas(50)) != 0 ||
		history.Rows[0].Sent.Cmp(acctGas(50)) != 0 || history.Rows[0].Received.Sign() != 0 ||
		history.Rows[0].Fee.Cmp(acctGas(awayFee)) != 0 || history.Balance.Spendable.Cmp(acctGas(reserve)) != 0 {
		t.Fatal("ETH statement counted the self-addressed carrier as a receipt or lost an output")
	}
	checkSource := func(c *xap.IndexClient) {
		t.Helper()
		page, err := c.AccountTransfers(ctx, accounteth.Chain, "gas", nil, 1)
		planOK(t, err)
		if page.Next != nil || page.Total != 1 || len(page.Rows) != 1 || page.Rows[0].TxID != host ||
			len(page.Rows[0].Payments) != 2 || page.Rows[0].Fee.Cmp(acctGas(awayFee)) != 0 {
			t.Fatal("ETH export was omitted or charged the wrong two-destination fee")
		}
		for i, item := range instr.Exports {
			p := page.Rows[0].Payments[i]
			if p.Destination != item.SpendChain || p.Output != uint32(i) ||
				p.To != hex.EncodeToString(item.PublicCondition) || p.Amount.Cmp(acctGas(25)) != 0 {
				t.Fatal("ETH export destination, ordinal or amount changed")
			}
		}
	}
	checkSource(r.c)
	var ids [2]string
	checkTasks := func(run *planChainRun, txid string, registered int) {
		t.Helper()
		before := run.native.submits.Load()
		rows, err := run.c.ReadActivity(ctx, r.f.host, accounteth.Chain)
		planOK(t, err)
		next := 0
		for _, a := range rows {
			if a.TxID != "0x"+txid {
				continue
			}
			if next >= len(ids) || a.Index == nil || *a.Index != uint32(next) || a.Destination != instr.Exports[next].SpendChain {
				t.Fatalf("wrong recovered ETH item %+v", a)
			}
			if next < registered {
				if a.Anchor != ids[next] || a.State != "delivered" {
					t.Fatalf("lost ETH confirmation %+v", a)
				}
			} else if a.Anchor != "" || a.State != "unregistered" {
				t.Fatalf("unexpected ETH registration %+v", a)
			}
			next++
		}
		if next != 2 || run.native.submits.Load() != before {
			t.Fatal("ETH history must find both items without submitting")
		}
	}
	var op wire.OutPoint
	for i := range ids {
		var received xap.ETHDepositPage
		var err error
		if i == 0 {
			received, err = r.c.NativeFromETH(ctx, r.f.addr, nil, 1)
		} else {
			received, err = r.c.BTCFromETH(ctx, owner, nil, 1)
		}
		planOK(t, err)
		if received.Next != nil || received.Total != 1 || len(received.Rows) != 1 || received.Rows[0].Event.TxID != host || received.Rows[0].Index != uint32(i) {
			t.Fatal("target address did not discover the correct ETH source")
		}
		src := received.Rows[0]
		if !src.Mature || !src.Seen || src.Successors != 128 || src.Confirmations != 129 || src.Delivered() || src.Registration != nil || len(src.Receipts) != i || src.Event.Result.Fee.Cmp(acctGas(awayFee)) != 0 {
			t.Fatal("unexpected ETH debit or registration")
		}
		// An imported sender has neither the host ID nor any local record
		// of which of the two equal outputs has already been registered.
		sent, err := r.c.ETHExportHistory(ctx, sender, nil, 1)
		planOK(t, err)
		if sent.Heads != received.Heads || sent.Next != nil || len(sent.Rows) != 1 ||
			!reflect.DeepEqual(sent.Rows[0], src.ETHExportStatus) ||
			!slices.Equal(sent.Rows[0].Unregistered(), []uint32{0, 1}[i:]) {
			t.Fatal("sender recovery disagrees with target or changed an unregistered ordinal")
		}
		checkTasks(r, host, i)
		tx, err := src.Anchor(uint32(i))
		planOK(t, err)
		ids[i] = tx.TxHash().String()
		if i == 0 {
			op.Hash = tx.TxHash()
		}
		before := n.submits.Load()
		got, err := r.c.BroadcastETHAnchor(ctx, tx)
		planOK(t, err)
		pending, err := r.c.TrackETHAnchor(ctx, ids[i])
		planOK(t, err)
		if got.HostTxID != ids[i] || got.Result != "submitted" || pending.State != "pending" || pending.Source != host || pending.Index != uint32(i) {
			t.Fatal("wrong ETH anchor in pool")
		}
		n.accept(t, r.replay(t), n.templates(t, n.pool)(tx))
		n.pool.RemoveTransaction(btcutil.NewTx(tx), false)
		r.replay(t)
		mined, err := r.c.TrackETHAnchor(ctx, ids[i])
		planOK(t, err)
		if mined.State != "mined" || mined.Registration == nil || mined.Registration.Native != n.tip() ||
			mined.SourceChain != accounteth.Chain || mined.Source != host || mined.Index != uint32(i) {
			t.Fatal("ETH anchor status lost the source after confirmation")
		}
		if _, err := r.c.BroadcastETHAnchor(ctx, tx); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != before+1 {
			t.Fatalf("registered item submitted twice: %v", err)
		}
	}
	local, err := r.c.NativeTTransaction(ctx, ids[0])
	planOK(t, err)
	if ids[0] == ids[1] || !local.Spendable(0) || local.Registration == nil || local.Registration.Source != host || !bytes.Equal(local.Outputs[0].Output.PkScript, r.f.script) {
		t.Fatal("missing native output from ETH")
	}
	page, err := r.c.NativeTOutputs(ctx, r.f.addr, nil, 1)
	planOK(t, err)
	route, err := sncommon.EncodeDescendD3(sncommon.DescendD3Payload{Destination: sncommon.DevXAPBTCChain, Kind: sncommon.DescendD3XAP, PayScript: script})
	planOK(t, err)
	base, err := xap.PrepareNativeDeAnchor(page.Context, op, local.Outputs[0].Output, route, acctMaxData)
	planOK(t, err)
	full, err := r.f.host.SignNativeXAPTransparent(base, page.Context, map[wire.OutPoint]txscript.NativeXAPPrevout{op: local.Outputs[0]}, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	exit := settleNativePayment(t, r, page, full, 0, false)
	check := func(run *planChainRun, height uint64, balance int64) {
		t.Helper()
		run.replay(t)
		fromNative, err := run.c.BTCFromNative(ctx, owner, nil, 1)
		planOK(t, err)
		if fromNative.Total != 1 || len(fromNative.Rows) != 1 || fromNative.Next != nil || fromNative.Rows[0].BTCAt != btcArrival ||
			!bytes.Equal(fromNative.Rows[0].Original, full.FullBytes()) {
			t.Fatal("native D3 not recoverable from the BTC address")
		}
		view, err := run.c.BTCTHistory(ctx, owner, "gas", nil, 2)
		planOK(t, err)
		if view.Next != nil || view.Heads.Bitcoin.Height != height || view.Balance == nil || view.Balance.Spendable.Cmp(acctGas(balance)) != 0 {
			t.Fatalf("wrong BTC account at %d", height)
		}
		ds := view.Deposits
		var flying int64
		if height < btcArrival {
			flying = 25
			if len(ds) != 0 {
				t.Fatal("BTC credited before E")
			}
			ds = view.Incoming
		} else if len(view.Incoming) != 0 {
			t.Fatal("settled BTC still incoming")
		}
		if len(ds) != 2 || ds[0].TxID != ids[1] || ds[0].Source != host || ds[0].Index != 1 || ds[1].TxID != exit || ds[1].Source != "" {
			t.Fatal("BTC recovery lost the source or the original ordinal")
		}
		for _, d := range ds {
			if d.BTCAt != btcArrival || d.Amount.Cmp(acctGas(25)) != 0 {
				t.Fatal("BTC arrival changed")
			}
		}
		item, err := run.c.TrackETHExport(ctx, host, 1)
		planOK(t, err)
		if len(item.Receipts) != 2 || item.FirstSpend != btcArrival+1 || (height >= btcArrival) != (item.Bitcoin != nil) {
			t.Fatal("wrong BTC position")
		}
		funds, err := run.c.ETHBalance(ctx, sender, "gas")
		planOK(t, err)
		supply, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		if funds.Spendable.Cmp(acctGas(reserve)) != 0 || supply.Supply.Native.Cmp(acctGas(25+firstBTCCut)) != 0 || supply.Supply.Ethereum.MatureFees.Cmp(acctGas(awayFee)) != 0 ||
			supply.Supply.Ethereum.PendingFees.Sign() != 0 || supply.Supply.Ethereum.InTransit.Cmp(acctGas(flying)) != 0 ||
			supply.Supply.NativeInTransit.Cmp(acctGas(flying)) != 0 {
			t.Fatal("incorrect fee, in-flight amount or duplicate credit")
		}
	}
	acctBlocks(t, r.f, 5)
	check(r, btcArrival-1, 0)
	// Only the following spend needs a Bitcoin fee input.
	spend := acctFundRecipient(t, r.f, owner, script, btcArrival, r.c)
	check(r, btcArrival, 50)
	req := acctReq(spend, oneTransfer("gas", acctGas(35).Int64(), acctGasPrec), []string{r.f.addr})
	pay, err := r.c.SignBTCAccount(ctx, restore(), &btc.RegressionNetParams, r.x, req)
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, r.f, r.c, pay, btcArrival+1), acctGas(15), true)
	check(r, btcArrival+1, 0)
	r.reopenNative(t)
	check(r, btcArrival+1, 0)
	// A follower knows the BTC payment before either receipt. At the
	// first late E credit it can cover only the fee. The second one
	// changes that same canonical payment to a successful debit.
	original := acctReady(t, r.f, peer.c, btcArrival+1)
	before := acctTx(t, peer.c, original, pay.HostTxID())
	if before.Result.FeeFailure != "insufficient spendable T GAS" || before.Result.Fee.Sign() != 0 || len(before.Result.Changes) != 0 {
		t.Fatal("BTC destination spent before either registration arrived")
	}
	partial := false
	peer.native.followBlocks(t, n, func(block *btcutil.Block) {
		if *block.Hash() != n.tip().Hash {
			return
		}
		s := acctReady(t, r.f, peer.c, btcArrival+1)
		e := acctTx(t, peer.c, s, pay.HostTxID())
		checkAcctFee(t, e, acctGas(15), false)
		if s.Head != original.Head || len(e.Result.Changes) != 1 || len(e.Result.Outcomes) != 1 ||
			e.Result.Outcomes[0].Reason != "insufficient spendable balance" ||
			acctBalance(t, peer.c, s, script, "gas").Spendable.Cmp(acctGas(10)) != 0 {
			t.Fatal("one late credit must cover only the existing fee")
		}
		partial = true
	})
	final := acctReady(t, r.f, peer.c, btcArrival+1)
	checkAcctFee(t, acctTx(t, peer.c, final, pay.HostTxID()), acctGas(15), true)
	if !partial || final.Head != original.Head || new(big.Int).Sub(final.Fees, original.Fees).Cmp(acctGas(15)) != 0 {
		t.Fatal("same BTC payment was charged again when the second receipt arrived")
	}
	r.dir = t.TempDir()
	r.reopenNative(t)
	for _, run := range []*planChainRun{peer, r} {
		check(run, btcArrival+1, 0)
		checkSource(run.c)
	}

	checkBTCReceiptFork(t, r, peer, host, spend, pay, check)

	// A new follower already sees both ETH debits. The later one is
	// behind a mint whose opening depends on the final native block.
	fund := acctFundRecipient(t, r.f, r.f.addr, r.f.script, btcArrival+2, r.c)
	terms := acctTerms("xaplateeth", 100)
	terms.SelfMint, terms.MintChain = false, accounteth.Chain
	deploy, err := r.c.SignBTCAccount(ctx, r.f.host, &btc.RegressionNetParams, r.x, acctReq(fund,
		accountbtc.Instruction{Operation: envelope.Deploy, GasFee: acctGas(10000), Terms: &terms}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, r.f, r.c, deploy, btcArrival+3), acctGas(10000), true)
	acctBlocks(t, r.f, 6)
	n.confirm(t, r.replay(t))
	r.ethThrough(t, 386)
	r.replay(t)
	q, err := r.c.ETHMintBatch(ctx, terms.Ticker)
	planOK(t, err)
	if q.Opening != 387 || q.Height != 387 || q.Minimum.Cmp(acctGas(105)) != 0 {
		t.Fatal("late deployment did not open at E+1")
	}
	mint := sendETH(accounteth.Instruction{Operation: envelope.Mint, GasFee: q.Minimum,
		Assets: []txcore.TieredPublicAsset{{Ticker: terms.Ticker, Amount: q.Amount}}}, 387)
	r.replay(t)
	paid, err := r.c.ETHExportHistory(ctx, sender, nil, 1)
	planOK(t, err)
	if paid.Next == nil || len(paid.Rows) != 1 || paid.Rows[0].Event.TxID != host || len(paid.Rows[0].Unregistered()) != 0 {
		t.Fatal("settled ETH source still pending or missing continuation")
	}
	if _, err := r.c.ETHExportHistory(ctx, wrong, paid.Next, 1); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("a different ETH sender reused the export cursor: %v", err)
	}
	after := sendETH(instr, 388)
	r.replay(t)
	if old, err := r.c.ETHExportHistory(ctx, sender, paid.Next, 1); !errors.Is(err, indexapi.ErrChanged) || len(old.Rows) != 0 || old.Next != nil {
		t.Fatalf("advanced ETH head accepted the old export cursor: %v", err)
	}
	late := r.peer(t)
	seen := 0
	late.native.followBlocks(t, n, func(b *btcutil.Block) {
		for _, tx := range b.Transactions() {
			if tx.Hash().String() != ids[0] && tx.Hash().String() != ids[1] {
				continue
			}
			l := late.native
			parent, head, err := l.live.ETHOrigin()
			planOK(t, err)
			if parent != l.tip() || parent.Hash != b.MsgBlock().Header.PrevBlock || head.Height != 388 {
				t.Fatal("historical ETH evidence has the wrong parent or branch")
			}
			first, err := l.live.PlanExport(ctx, accounteth.Chain, host)
			planOK(t, err)
			if first.ETHHead != head || first.ETH == nil || first.ETH.Height != 130 || first.ETH.TxID != host {
				t.Fatal("missing verified ETH debit before the gap")
			}
			for _, id := range []string{mint, after} {
				if _, err := l.live.PlanExport(ctx, accounteth.Chain, id); !errors.Is(err, state.ErrNotReady) {
					t.Fatalf("item at or after the unresolved mint available: %v", err)
				}
			}
			_, btcHead, err := l.live.BTCOrigin()
			planOK(t, err)
			cut := indexapi.ExternalCut{Chain: r.x.Chain, Native: parent, Block: firstCut}
			if _, err := l.live.NativeFeeCut(ctx, btcHead, cut); !errors.Is(err, chainview.ErrNotReady) {
				t.Fatalf("historical debit exposed a new withdrawal view: %v", err)
			}
			// ETH 388 is already on the raw branch, but it follows the
			// unresolved mint in 387. No part of that block may settle.
			beyond := indexapi.ExternalCut{Chain: accounteth.Chain, Native: parent,
				Block: indexapi.TransactionBlock{Height: 388, Hash: head.Hash}}
			if _, err := l.live.HistoricalFeeCut(ctx, btcHead, head, beyond); !errors.Is(err, state.ErrNotReady) {
				t.Fatalf("fees past unresolved ETH mint available: %v", err)
			}
			status, err := late.c.AccountStatus(ctx)
			planOK(t, err)
			if status.Ready || status.Fees != nil {
				t.Fatal("prefix exposed an incomplete wallet ledger")
			}
			if _, err := late.c.ETHBalance(ctx, sender, "gas"); !errors.Is(err, indexapi.ErrNotReady) {
				t.Fatalf("prefix exposed the wallet balance: %v", err)
			}
			if err := l.node.CheckPlanCandidate(b.MsgBlock()); !errors.Is(err, chainview.ErrNotReady) {
				t.Fatalf("prefix authorized a candidate: %v", err)
			}
			if _, err := l.node.PrepareDevXAPCombinedRelay(tx); !errors.Is(err, chainview.ErrNotReady) {
				t.Fatalf("prefix authorized pool admission: %v", err)
			}
			seen++
		}
	})
	if seen != len(ids) {
		t.Fatal("missing historical ETH registrations")
	}
	for _, run := range []*planChainRun{late, r} {
		s := acctReady(t, r.f, run.c, btcArrival+9)
		checkAcctFee(t, acctTx(t, run.c, s, pay.HostTxID()), acctGas(15), true)
		e, err := run.native.live.PlanExport(ctx, accounteth.Chain, after)
		planOK(t, err)
		if e.ETH == nil || e.ETH.TxID != after || e.ETH.Height != 388 || !e.ETH.Result.Accepted() {
			t.Fatal("later ETH export did not resume")
		}
		first, err := run.c.ETHExportHistory(ctx, sender, nil, 1)
		planOK(t, err)
		if first.Next == nil || len(first.Rows) != 1 || first.Rows[0].Event.TxID != host ||
			len(first.Rows[0].Receipts) != 2 || len(first.Rows[0].Unregistered()) != 0 {
			t.Fatal("sender replay lost an ETH settlement")
		}
		checkTasks(run, host, 2)
		checkTasks(run, after, 0)
		middle, err := run.c.ETHExportHistory(ctx, sender, first.Next, 1)
		planOK(t, err)
		if middle.Heads != first.Heads || middle.Next == nil || len(middle.Rows) != 0 {
			t.Fatal("sender replay counted the mint as an export or stopped on an empty page")
		}
		last, err := run.c.ETHExportHistory(ctx, sender, middle.Next, 1)
		planOK(t, err)
		if last.Heads != first.Heads || last.Next != nil || len(last.Rows) != 1 || last.Rows[0].Event.TxID != after ||
			last.Rows[0].XAPTxID == first.Rows[0].XAPTxID || !slices.Equal(last.Rows[0].Unregistered(), []uint32{0, 1}) {
			t.Fatal("equal ETH instructions in different transactions shared a registration")
		}
		bal, err := run.c.ETHBalance(ctx, sender, terms.Ticker)
		planOK(t, err)
		gas, err := run.c.ETHBalance(ctx, sender, "gas")
		planOK(t, err)
		supply, err := run.c.NativeTSupply(ctx, "gas")
		planOK(t, err)
		progress, err := run.c.FeePoolAt(ctx, r.x.Chain, n.tip())
		planOK(t, err)
		if progress.PaidThrough == nil || *progress.PaidThrough != firstCut ||
			progress.Withdrawn.Cmp(acctGas(firstBTCCut)) != 0 || supply.Supply.Native.Cmp(acctGas(25+firstBTCCut)) != 0 {
			t.Fatal("historical import lost or repeated the prior BTC withdrawal")
		}
		eth := supply.Supply.Ethereum
		if bal.DeployID != deploy.HostTxID() || bal.Immature.Cmp(big.NewInt(100)) != 0 || bal.Spendable.Sign() != 0 ||
			gas.Spendable.Sign() != 0 || eth.MatureFees.Cmp(acctGas(awayFee)) != 0 || eth.PendingFees.Cmp(acctGas(105+awayFee)) != 0 ||
			eth.InTransit.Cmp(acctGas(50)) != 0 {
			t.Fatal("resuming after deployment evidence changed a balance or charged the wrong fees")
		}
	}
	checkPlanProjection(t, r.native)
}

// Replace both E and the block containing the spend, keeping the same
// native registrations. Re-mine the same fee input and payment separately.
func checkBTCReceiptFork(t *testing.T, r, peer *planChainRun, source string, funding acctSpend,
	pay *xap.SignedBTCAccount, check func(*planChainRun, uint64, int64)) {
	t.Helper()
	ctx, f := t.Context(), r.f
	prev, err := r.c.TrackETHExport(ctx, source, 1)
	planOK(t, err)
	if prev.Bitcoin == nil || prev.FirstSpend != prev.Bitcoin.Height+1 || prev.Heads.Bitcoin.Height != prev.FirstSpend {
		t.Fatal("expected the original BTC receipt followed by its spend")
	}
	paid := acctReady(t, f, r.c, int64(prev.FirstSpend))
	var dest string
	f.node.call(t, ctx, "/wallet/xap-funder", "getnewaddress", []any{"", "bech32m"}, &dest)
	f.node.call(t, ctx, "", "invalidateblock", []any{prev.Bitcoin.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{dest, []string{hex.EncodeToString(funding.prev)}}, nil)
	var replacement string
	for _, run := range []*planChainRun{r, peer} {
		check(run, prev.Bitcoin.Height, 50)
		receipt, err := run.c.TrackETHExport(ctx, source, 1)
		planOK(t, err)
		if receipt.Bitcoin == nil || receipt.Bitcoin.Height != prev.Bitcoin.Height || receipt.Bitcoin.Hash == prev.Bitcoin.Hash ||
			replacement != "" && receipt.Bitcoin.Hash != replacement || !slices.Equal(receipt.Receipts, prev.Receipts) {
			t.Fatal("BTC replacement changed the registrations or retained the old block")
		}
		replacement = receipt.Bitcoin.Hash
		current := acctReady(t, f, run.c, int64(receipt.Bitcoin.Height))
		st, err := run.c.BTCTransaction(ctx, pay.HostTxID())
		planOK(t, err)
		if st.Host.Event != nil || st.Host.Block != nil || current.Head.Hash != replacement ||
			new(big.Int).Sub(paid.Fees, current.Fees).Cmp(acctGas(15)) != 0 {
			t.Fatal("detached BTC payment or its fee survived")
		}
	}
	f.node.call(t, ctx, "", "generateblock", []any{dest, []string{hex.EncodeToString(pay.Bytes())}}, nil)
	for _, run := range []*planChainRun{r, peer} {
		check(run, prev.FirstSpend, 0)
		current := acctReady(t, f, run.c, int64(prev.FirstSpend))
		st, err := run.c.BTCTransaction(ctx, pay.HostTxID())
		planOK(t, err)
		if current.Head == paid.Head || current.Fees.Cmp(paid.Fees) != 0 || st.Host.Event == nil ||
			st.Host.Event.Block != current.Head || !bytes.Equal(st.Host.Original, pay.Bytes()) {
			t.Fatal("BTC payment or fee changed on reinclusion")
		}
		checkAcctFee(t, *st.Host.Event, acctGas(15), true)
	}
}
