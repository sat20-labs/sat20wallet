//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	btc "github.com/btcsuite/btcd/chaincfg"
	btctx "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Debit the BTC account once, then register one original output in PoS.
func registerPlanGas(t *testing.T, quantity int64, toETH bool, nativeReceiver string) (*planChainRun, xap.BTCExportPreview, *wire.MsgTx) {
	t.Helper()
	r := planFunded(t, nil, 1, newPlanPOS(t))
	r.native.confirm(t, r.replay(t))
	assets := []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(quantity), Precision: acctGasPrec}}
	preview := payPlanItem(t, r, 115, toETH, nativeReceiver, assets)
	return r, preview, claimPlanItem(t, r, preview, nativeReceiver)
}

// Keep the actual BTC debit separate from the registration so a caller
// can reconcile supply while its only recipient is still in transit.
// Deploy a second asset at 116 and mature the issuer's batch by 128.
func planLocalMint(t *testing.T, r *planChainRun, terms asset.PublicDeployTerms) *xap.SignedBTCAccount {
	t.Helper()
	return planMintAfter(t, r, terms, 115)
}

func planMintAfter(t *testing.T, r *planChainRun, terms asset.PublicDeployTerms, height int) *xap.SignedBTCAccount {
	t.Helper()
	ctx, net, f := t.Context(), &btc.RegressionNetParams, r.f
	reg, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend,
		accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, reg, height+1), acctGas(10000), true)
	acctBlocks(t, f, 5)
	acctReady(t, f, r.c, int64(height+6))
	mint, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(acctChange(t, f, reg),
		acctMint(terms.Ticker, terms.MintAmount.Int64(), acctGas(105)), []string{f.addr}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, mint, height+7), acctGas(105), true)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, int64(height+13))
	r.spend = acctChange(t, f, mint)
	return reg
}

func payPlanItem(t *testing.T, r *planChainRun, height int64, toETH bool, nativeReceiver string, assets []txcore.TieredPublicAsset) xap.BTCExportPreview {
	t.Helper()
	preview := submitPlanItem(t, r, height, toETH, nativeReceiver, assets)
	confirmPlanItem(t, r, height, preview)
	return preview
}

func submitPlanItem(t *testing.T, r *planChainRun, height int64, toETH bool, nativeReceiver string, assets []txcore.TieredPublicAsset) xap.BTCExportPreview {
	t.Helper()
	ctx, c, f := t.Context(), r.c, r.f
	s := acctReady(t, f, c, height)
	nativeTag, err := envelope.ChainTag(envelope.SatoshiNet, envelope.Regtest)
	planOK(t, err)
	in := xap.BitcoinFeeInput{PreviousTransaction: r.spend.prev, OutputIndex: r.spend.vout}
	prev := boundaryTx(t, in.PreviousTransaction)
	id := btctx.OutPoint{Hash: prev.TxHash(), Index: in.OutputIndex}
	tx := btctx.NewMsgTx(2)
	tx.AddTxIn(btctx.NewTxIn(&id, nil, nil))
	tx.AddTxOut(btctx.NewTxOut(prev.TxOut[id.Index].Value-acctHostFee, f.script))
	out := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: nativeTag, PublicCondition: f.script}
	if toETH {
		out.SpendChain = accounteth.Chain
		out.PublicCondition, err = txcore.EncodeEthereumEOACondition(accounteth.Chain, r.g.payer)
		planOK(t, err)
	} else if nativeReceiver != "" {
		out.PublicCondition = acctScript(t, nativeReceiver, &btc.RegressionNetParams)
	}
	body := txcore.TieredTransfer{Context: r.x, Inputs: []envelope.TxIn{{PreviousOutPoint: id, Sequence: ^uint32(0)}},
		Fee: acctGas(10 + int64(len(assets))*(5+wantCrossFee)), ExtraFee: new(big.Int)}
	for _, a := range assets {
		out.PublicAssets = []txcore.TieredPublicAsset{a}
		body.Outputs = append(body.Outputs, out)
	}
	funding := []xap.BitcoinFeeInput{in}
	tx, err = xap.BuildBTCAccountExport(tx, r.x, body, make([]uint64, len(assets)),
		map[uint32]bool{r.x.Chain: true, nativeTag: true, accounteth.Chain: true}, f.host, funding, acctHostFee, acctMaxData)
	planOK(t, err)
	preview, err := c.PreviewBTCExport(ctx, f.addr, tx, funding)
	planOK(t, err)
	if preview.Signed || preview.FeeFailure != "" || preview.PaymentFailure != "" || len(preview.Debits) != len(assets) ||
		len(preview.Body.Outputs) != len(assets) || preview.Minimum.Cmp(body.Fee) != 0 {
		t.Fatal("BTC native funding preflight")
	}
	for i, d := range preview.Debits {
		if d.Ticker != assets[i].Ticker || d.Precision != assets[i].Precision || d.Outbound.Cmp(assets[i].Amount) != 0 ||
			d.Local.Sign() != 0 || (d.Ticker == "gas") != (d.DeployID == s.Rules.GasTxID) {
			t.Fatal("BTC source changed the recipient basket or fee identity")
		}
	}
	pkt, err := psbt.NewFromUnsignedTx(tx.Copy())
	planOK(t, err)
	pkt.Inputs[0].NonWitnessUtxo, pkt.Inputs[0].WitnessUtxo = prev, prev.TxOut[id.Index]
	signed, err := f.host.SignBitcoinPSBT(pkt)
	planOK(t, err)
	planOK(t, psbt.MaybeFinalizeAll(signed))
	final, err := psbt.Extract(signed)
	planOK(t, err)
	raw := boundaryBytes(t, final)
	review, err := c.ReviewBTCExport(ctx, preview.HostTxID, raw)
	planOK(t, err)
	if !review.Signed || review.FeeFailure != "" || review.PaymentFailure != "" || review.XAPTxID != preview.XAPTxID {
		t.Fatal("signed BTC native funding changed")
	}
	ack, err := c.BroadcastBTCExport(ctx, preview.HostTxID, raw)
	planOK(t, err)
	if ack.Validate(s.HostQuery) != nil || ack.HostTxID != preview.HostTxID || ack.Result != "submitted" {
		t.Fatal("BTC native source submission")
	}
	return preview
}

func confirmPlanItem(t *testing.T, r *planChainRun, height int64, preview xap.BTCExportPreview) {
	t.Helper()
	ctx, f, c := t.Context(), r.f, r.c
	acctBlocks(t, f, 7)
	acctReady(t, f, c, height+7)
	src, err := c.BTCExport(ctx, preview.HostTxID)
	planOK(t, err)
	if !src.Event.Result.Accepted() || src.Event.Operation != envelope.Transfer || src.Event.Block.Height != height+1 || src.Event.Result.Fee.Cmp(acctGas(10+int64(len(preview.Body.Outputs))*(5+wantCrossFee))) != 0 || src.XAPTxID != preview.XAPTxID {
		t.Fatal("unpaid or changed BTC native source")
	}
	unseen, err := c.TrackBTCExport(ctx, preview.HostTxID, 0)
	planOK(t, err)
	if unseen.Heads != src.Heads || unseen.Confirmations != 7 || unseen.Seen || unseen.Mature ||
		unseen.Registration != nil || unseen.Delivered() || unseen.FirstSpend != 0 {
		t.Fatal("BTC confirmations substituted for the native observation")
	}
}

func claimPlanItem(t *testing.T, r *planChainRun, preview xap.BTCExportPreview, nativeReceiver string) *wire.MsgTx {
	t.Helper()
	return claimAt(t, r, preview, nativeReceiver, 32)
}

func claimAt(t *testing.T, r *planChainRun, preview xap.BTCExportPreview, nativeReceiver string, height uint64) *wire.MsgTx {
	t.Helper()
	ctx, n, c, f := t.Context(), r.native, r.c, r.f
	for n.node.BestSnapshot().Height+1 < n.node.ChainParams().POSV2Height {
		n.confirm(t, r.replay(t))
	}
	r.replay(t)
	ready, err := c.TrackBTCExport(ctx, preview.HostTxID, 0)
	planOK(t, err)
	if ready.Observation != n.tip() || !ready.Seen || !ready.Mature || ready.Successors != 6 ||
		ready.Registration != nil || ready.Delivered() || ready.FirstSpend != 0 {
		t.Fatal("a mature BTC source was confused with a registered receipt")
	}
	// The receiving side has no sender address or transaction ID.
	count := len(preview.Body.Outputs)
	var incoming xap.BTCDepositPage
	if preview.Body.Outputs[0].SpendChain == accounteth.Chain {
		incoming, err = c.ETHTDeposits(ctx, r.g.payer, nil, count)
	} else {
		if nativeReceiver == "" {
			nativeReceiver = f.addr
		}
		incoming, err = c.NativeTDeposits(ctx, nativeReceiver, nil, count)
	}
	planOK(t, err)
	if incoming.Heads != ready.Heads || incoming.Total != count || incoming.Next != nil || len(incoming.Rows) != count {
		t.Fatal("recipient did not discover every paid output")
	}
	pool := n.pool
	arrivals := make([]*wire.MsgTx, count)
	members := make([]*btcutil.Tx, count)
	for i, row := range incoming.Rows {
		if row.Index != uint32(i) || row.Event.TxID != preview.HostTxID || row.XAPTxID != preview.XAPTxID || !row.Mature ||
			row.Successors != 6 || row.Registration != nil || row.Delivered() || len(row.Body.Outputs[i].PublicAssets) != 1 {
			t.Fatal("wrong source or registration status in recovered recipient view")
		}
		arrivals[i], err = row.Anchor(row.Index)
		planOK(t, err)
		members[i] = sendPlanAnchor(t, r, arrivals[i], false)
	}
	n.accept(t, r.replay(t), n.templates(t, pool)(arrivals...))
	for _, member := range members {
		pool.RemoveTransaction(member, false)
	}
	liveReady(t, f, c)
	for _, arrival := range arrivals {
		checkPlanAnchorState(t, c, arrival, "mined", height)
		before := n.submits.Load()
		if _, err := c.BroadcastBTCAnchor(ctx, arrival); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != before {
			t.Fatalf("already registered item was submitted again: %v", err)
		}
	}
	return arrivals[0]
}

// Fund an actual zero-sat R:0 with GAS from the BTC account.
func planRegisteredGas(t *testing.T, quantity int64) (*planChainRun, wire.OutPoint, *xap.NativeTStatus) {
	t.Helper()
	return planGasTo(t, quantity, "")
}

func planGasTo(t *testing.T, quantity int64, receiver string) (*planChainRun, wire.OutPoint, *xap.NativeTStatus) {
	t.Helper()
	r, preview, arrival := registerPlanGas(t, quantity, false, receiver)
	ctx, n, f, c := t.Context(), r.native, r.f, r.c
	lock := f.script
	if receiver != "" {
		lock = acctScript(t, receiver, &btc.RegressionNetParams)
	}
	registered, err := c.BTCExport(ctx, preview.HostTxID)
	planOK(t, err)
	op := wire.OutPoint{Hash: arrival.TxHash(), Index: 0}
	entry, err := n.node.FetchUtxoEntry(op)
	planOK(t, err)
	if len(registered.Receipts) != 1 || registered.Receipts[0].TxID != op.Hash.String() || registered.Heads.Native != n.tip() ||
		entry == nil || !entry.IsNativeXAPTransparent() || entry.IsSpent() || entry.Amount() != 0 || len(entry.TxAssets()) != 1 ||
		entry.TxAssets()[0].Name.Ticker != "gas" || entry.TxAssets()[0].Amount.Value.Cmp(acctGas(quantity)) != 0 ||
		!bytes.Equal(entry.PkScript(), lock) {
		t.Fatalf("missing %d GAS in the registered R:0", quantity)
	}
	fixed := txscript.NativeXAPRegisteredAsset{Precision: preview.Debits[0].Precision,
		Deployment: txscript.NativeXAPDeployment{Chain: [2]byte{envelope.Bitcoin, envelope.Regtest}, HostTxID: preview.Debits[0].DeployID}}
	source, err := c.NativeTTransaction(ctx, op.Hash.String())
	planOK(t, err)
	if source.Heads != registered.Heads || source.Registration == nil || *source.Registration != registered.Receipts[0] ||
		len(source.Outputs) != 1 || source.Spent[0] || source.Spendable(0) || source.GasFee.Sign() != 0 ||
		source.Outputs[0].Assets[entry.TxAssets()[0].Name] != fixed {
		t.Fatal("SDK failed to recover the immature payment input from the Indexer")
	}
	progress, err := c.TrackBTCExport(ctx, preview.HostTxID, 0)
	planOK(t, err)
	if !progress.Delivered() || progress.Native == nil || progress.Ethereum != nil || progress.Native.Spendable(0) ||
		progress.Registration == nil || *progress.Registration != *source.Registration || progress.FirstSpend != 34 {
		t.Fatal("registration and first permitted payment height differ")
	}
	return r, op, source
}

func TestAccountPlanNativePayment(t *testing.T) {
	r, op, source := planRegisteredGas(t, 25)
	ctx := t.Context()
	n, c, f, pool := r.native, r.c, r.f, r.native.pool
	nativeTag, err := envelope.ChainTag(envelope.SatoshiNet, envelope.Regtest)
	planOK(t, err)
	previous := map[wire.OutPoint]txscript.NativeXAPPrevout{op: source.Outputs[0]}
	native := wire.NativeXAPContext{Universe: r.x.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	dest, _ := offlineBTCAccount(t)
	lock := acctScript(t, dest, &btc.RegressionNetParams)
	payout := source.Outputs[0].Output.Assets.Clone()
	fixed := source.Outputs[0].Assets[payout[0].Name]
	payout[0].Amount.Value = acctGas(10)
	base, err := xap.PrepareNativeTransfer(native, source.Heads.Native.Height+2, []*wire.TxIn{wire.NewTxIn(&op, nil, nil)},
		[]*wire.TxOut{wire.NewTxOut(0, payout, lock)}, previous, &fixed, acctGas(15), new(big.Int), 0, acctMaxData)
	planOK(t, err)
	full, err := f.host.SignNativeXAPTransparent(base, native, previous, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	payment, frame, err := wire.ParseNativeXAPTransparentFull(full.FullBytes(), native, wire.TxVersion, acctMaxData)
	planOK(t, err)
	if base.TxID() != frame.TxID() || payment.TxIn[0].PreviousOutPoint != op || frame.WitnessSize() == 0 {
		t.Fatal("native spend did not authorize the registered output")
	}
	t.Logf("BTC 116 debit 25 + %d, native %d R:0 25, SDK signed %d B, payment 10 and fee 15 GAS", 15+wantCrossFee, n.tip().Height, len(full.FullBytes()))
	gas := func(assets wire.TxAssets, value int64) bool {
		return len(assets) == 1 && assets[0].Name == payout[0].Name && assets[0].Amount.Precision == int(fixed.Precision) &&
			assets[0].Amount.Value.Cmp(acctGas(value)) == 0
	}
	before := n.submits.Load()
	if _, err := c.BroadcastNativeT(ctx, full); !errors.Is(err, indexapi.ErrNotReady) || n.submits.Load() != before {
		t.Fatalf("SDK released an immature payment: %v", err)
	}
	rows, err := pool.ProcessTransaction(btcutil.NewTx(payment.Copy()), false, false, 0)
	var rule sn.RuleError
	if n.tip().Height != 32 || !errors.As(err, &rule) || rule.ErrorCode != sn.ErrImmatureSpend || len(rows) != 0 || pool.Count() != 0 {
		t.Fatalf("expected immature R:0 at candidate 33: %v", err)
	}
	frames := 0
	reuse := planViewClient(t, r, func(p *indexapi.PlanViewPage) error {
		if p.Request.Limit == indexapi.MaxItems {
			frames += len(p.Frames)
		}
		return nil
	})
	recoverSource := func(want int, spendable bool) {
		t.Helper()
		frames = 0
		scan := reuse.CaptureBalance()
		view, err := scan.NativeTTransaction(ctx, op.Hash.String())
		planOK(t, err)
		planOK(t, scan.KeepBalance(ctx))
		if view.Heads.Native != n.tip() || view.Spendable(0) != spendable || frames != want {
			t.Fatalf("native tip=%d spendable=%t frames=%d, want %d", view.Heads.Native.Height, view.Spendable(0), frames, want)
		}
		t.Logf("native recovery tip=%d spendable=%t history frames=%d", view.Heads.Native.Height, spendable, frames)
	}
	recoverSource(32, false)
	recoverSource(0, false)
	n.confirm(t, r.replay(t))
	ledger := r.replay(t)
	recoverSource(1, true)
	mature, err := c.NativeTTransaction(ctx, op.Hash.String())
	planOK(t, err)
	if !mature.Spendable(0) || mature.Heads.Native != n.tip() || mature.Spent[0] || !bytes.Equal(mature.Original, source.Original) {
		t.Fatal("missing mature Indexer input")
	}
	available, err := c.TrackBTCExport(ctx, source.Registration.Source, 0)
	planOK(t, err)
	if available.Heads != mature.Heads || available.Native == nil || !available.Native.Spendable(0) ||
		available.Observation != source.Block || available.FirstSpend != n.tip().Height+1 {
		t.Fatal("the original registration did not mature for the next block")
	}
	unseen, err := c.TrackNativeT(ctx, full.TxID().String())
	planOK(t, err)
	if unseen.State != "unknown" || unseen.Heads != mature.Heads || unseen.Confirmed != nil || unseen.Confirmations != 0 ||
		len(unseen.Pending) != 0 || unseen.ProposedFee != nil || n.submits.Load() != before {
		t.Fatal("unsubmitted native payment was reported or sent")
	}
	baseClient, begin, checkCalls := paymentClient(t, r)
	reader := baseClient.CaptureBalance()
	funds, err := reader.NativeTOutputs(ctx, f.addr, nil, indexapi.MaxItems)
	planOK(t, err)
	if funds.Heads != mature.Heads || len(funds.Coins) == 0 {
		t.Fatal("missing native input")
	}
	planOK(t, reader.KeepBalance(ctx))
	begin()
	pay, err := baseClient.ForPayment(ctx)
	planOK(t, err)
	parent, err := pay.NativeTTransaction(ctx, op.Hash.String())
	planOK(t, err)
	if parent.Heads != mature.Heads || !parent.Spendable(0) {
		t.Fatal("unavailable native input")
	}
	result, err := pay.BroadcastNativeT(ctx, full)
	planOK(t, err)
	checkCalls("native T already signed", 3)
	rows = pool.TxDescs()
	if result.Chain != nativeTag || result.HostTxID != frame.TxID().String() || result.Result != "submitted" || n.submits.Load() != before+1 ||
		len(rows) != 1 || *rows[0].Tx.Hash() != frame.TxID() || *rows[0].Tx.WitnessHash() != frame.WitnessID() || rows[0].Fee != 0 || !gas(rows[0].FeeAssets, 15) {
		t.Fatalf("native payment admission: %s, rows=%d", result.Result, len(rows))
	}
	spend := rows[0].Tx
	if _, err := c.NativeTTransaction(ctx, result.HostTxID); !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("mempool-only payment appeared confirmed: %v", err)
	}
	pending, err := c.TrackNativeT(ctx, result.HostTxID)
	planOK(t, err)
	if pending.State != "pending" || pending.Heads != mature.Heads || pending.Confirmed != nil || pending.Confirmations != 0 ||
		!bytes.Equal(pending.Pending, full.FullBytes()) || pending.ProposedFee == nil || pending.ProposedFee.Cmp(acctGas(15)) != 0 ||
		n.submits.Load() != before+1 {
		t.Fatal("pending payment lost its signed original, appeared settled or was submitted again")
	}
	unspent, err := c.NativeTTransaction(ctx, op.Hash.String())
	planOK(t, err)
	if unspent.Heads != mature.Heads || unspent.Spent[0] {
		t.Fatal("pending payment changed confirmed ownership")
	}
	miner := n.pos.reward.EncodeAddress()
	beforeBlock, err := c.NativeMinerFees(ctx, miner, nil, 1)
	planOK(t, err)
	if beforeBlock.Heads != mature.Heads || beforeBlock.Total != 0 || beforeBlock.Next != nil || len(beforeBlock.Rows) != 0 ||
		beforeBlock.Earned == nil || beforeBlock.Earned.Sign() != 0 {
		t.Fatal("a registration or a pending payment credited the miner")
	}
	block := n.templates(t, pool)(payment)
	if !gas(block.Transactions[0].TxOut[0].Assets, 15) {
		t.Fatal("template did not pay the producer 15 GAS")
	}
	bad := block.Copy()
	bad.Transactions[0].TxOut[0].Assets = nil
	bad.Header.MerkleRoot = sn.CalcMerkleRoot(btcutil.NewBlock(bad).Transactions(), false)
	n.refuseApproval(t, bad, func(err error) bool {
		return errors.As(err, &rule) && rule.ErrorCode == sn.ErrBadCoinbaseValue
	})
	n.accept(t, ledger, block)
	pool.RemoveTransaction(spend, false)
	n.checkStoredAck(t, block)
	check := func(run *planChainRun) {
		t.Helper()
		host := run.native
		status := liveReady(t, run.f, run.c)
		tip := host.tip()
		if tip.Height != 34 || tip.Hash != block.BlockHash() || status.Fees.Cmp(acctGas(15+wantCrossFee)) != 0 {
			t.Fatalf("unexpected payment head %+v or BTC fees %v", tip, status.Fees)
		}
		confirmed, err := host.node.BlockByHeight(34)
		planOK(t, err)
		journal, err := host.node.FetchSpendJournal(confirmed)
		planOK(t, err)
		if len(journal) != 1 || !journal[0].NativeT || journal[0].Height != 32 || journal[0].Amount != 0 ||
			!gas(journal[0].Assets, 25) || !bytes.Equal(journal[0].PkScript, f.script) {
			t.Fatal("native payment lost the 25 GAS registration in the spend journal")
		}
		ok, err := host.node.PlanOrdinary(confirmed)
		planOK(t, err)
		if !ok {
			t.Fatal("native fee replay did not recognize payment")
		}
		old, err := host.node.FetchUtxoEntry(op)
		planOK(t, err)
		id := wire.OutPoint{Hash: frame.TxID()}
		paid, err := host.node.FetchUtxoEntry(id)
		planOK(t, err)
		reward, err := host.node.FetchUtxoEntry(wire.OutPoint{Hash: block.Transactions[0].TxHash()})
		planOK(t, err)
		if old != nil && !old.IsSpent() || paid == nil || paid.IsSpent() || !paid.IsNativeXAPTransparent() ||
			paid.Amount() != 0 || !bytes.Equal(paid.PkScript(), lock) || !gas(paid.TxAssets(), 10) ||
			reward == nil || reward.IsSpent() || !reward.IsCoinBase() || !gas(reward.TxAssets(), 15) {
			t.Fatal("native UTXOs did not settle 25 into recipient 10 and miner 15")
		}
		src, err := run.c.BTCExport(ctx, source.Registration.Source)
		planOK(t, err)
		if len(src.Receipts) != 1 || src.Receipts[0] != *source.Registration || src.Heads.Native != tip {
			t.Fatal("native spend changed the original registration")
		}
		item, err := run.c.TrackBTCExport(ctx, source.Registration.Source, 0)
		planOK(t, err)
		if !item.Delivered() || item.Native == nil || !item.Native.Spent[0] || item.Native.Spendable(0) ||
			item.Heads != src.Heads || item.Observation != source.Block || item.FirstSpend != 34 {
			t.Fatal("a later spend changed the original delivery or its maturity")
		}
		from, err := run.c.NativeTTransaction(ctx, op.Hash.String())
		planOK(t, err)
		to, err := run.c.NativeTTransaction(ctx, result.HostTxID)
		planOK(t, err)
		mined, err := run.c.TrackNativeT(ctx, result.HostTxID)
		planOK(t, err)
		if mined.State != "mined" || mined.Heads != to.Heads || mined.Confirmations != 1 || mined.Confirmed == nil ||
			mined.Confirmed.Block != tip || !bytes.Equal(mined.Confirmed.Original, full.FullBytes()) ||
			mined.Confirmed.GasFee.Cmp(acctGas(15)) != 0 || len(mined.Pending) != 0 || mined.ProposedFee != nil {
			t.Fatal("native host tracking disagrees with confirmed fee or inclusion")
		}
		if from.Heads != src.Heads || !from.Spent[0] || from.Spendable(0) || to.Heads != src.Heads || to.Block != tip || to.Slot != 1 ||
			to.Registration != nil || !to.Spendable(0) || !bytes.Equal(to.Original, full.FullBytes()) || to.GasFee.Cmp(acctGas(15)) != 0 ||
			!gas(to.Outputs[0].Output.Assets, 10) || !bytes.Equal(to.Outputs[0].Output.PkScript, lock) || to.Outputs[0].Assets[payout[0].Name] != fixed {
			t.Fatal("SDK native receipt, fee or spent state changed")
		}
		if _, _, err := host.live.NativePrevious(tip, status.Head, op); !errors.Is(err, chainview.ErrHistory) {
			t.Fatalf("spent registration still available: %v", err)
		}
		row, receipt, err := host.live.NativePrevious(tip, status.Head, id)
		planOK(t, err)
		if receipt.TxID != "" || !gas(row.Output.Assets, 10) || !bytes.Equal(row.Output.PkScript, lock) || row.Assets[payout[0].Name] != fixed {
			t.Fatal("recipient evidence changed the amount, script or deployment")
		}
		income, err := run.c.NativeMinerFees(ctx, miner, nil, 1)
		planOK(t, err)
		if income.Heads != to.Heads || income.DeployID != run.id || income.Precision != fixed.Precision ||
			income.Total != 1 || len(income.Rows) != 1 || income.Next != nil || income.Rows[0].Block != tip ||
			income.Rows[0].OutPoint != (wire.OutPoint{Hash: block.Transactions[0].TxHash()}) ||
			income.Rows[0].Gas.Cmp(reward.TxAssets()[0].Amount.Value) != 0 || income.Earned == nil || income.Earned.Cmp(to.GasFee) != 0 {
			t.Fatal("recovered miner income disagrees with payment and actual coinbase output")
		}
		other, err := run.c.NativeMinerFees(ctx, dest, nil, 1)
		planOK(t, err)
		if other.Heads != income.Heads || other.Total != 0 || len(other.Rows) != 0 || other.Next != nil || other.Earned == nil || other.Earned.Sign() != 0 {
			t.Fatal("ordinary receipt counted as a mining fee")
		}
		supply, heads, err := run.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if heads != income.Heads || supply.Bitcoin.InTransit.Sign() != 0 || supply.Native.Cmp(acctGas(25)) != 0 ||
			new(big.Int).Add(income.Earned, to.Outputs[0].Output.Assets[0].Amount.Value).Cmp(supply.Native) != 0 {
			t.Fatalf("GAS supply after registration spend: pending %v, native %v", supply.Bitcoin.InTransit, supply.Native)
		}
	}
	check(r)
	if _, err := c.BroadcastNativeT(ctx, full); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != before+1 {
		t.Fatalf("SDK released a spent payment input: %v", err)
	}
	if rows, err := pool.ProcessTransaction(btcutil.NewTx(payment.Copy()), false, false, 0); err == nil || len(rows) != 0 || pool.Count() != 0 {
		t.Fatal("reused the spent R:0")
	}
	peer := r.peer(t)
	peer.native.follow(t, n)
	check(peer)
	r.dir = t.TempDir()
	r.start(t)
	check(r)
	t.Log("R:0 immature at 33, one native SDK submission, unknown -> pending -> mined at 34, recipient 10, miner recovered 15 via coinbase, repeated spend refused, peer and fresh Indexer agree")
}
