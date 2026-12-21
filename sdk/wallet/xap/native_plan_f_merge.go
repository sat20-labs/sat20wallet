//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"bytes"
	"context"
	"math/big"
	"reflect"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// NativeFPart groups a wallet's actual F inputs and its contribution
// before fees. Remainders are computed independently for each wallet.
type NativeFPart struct {
	Inputs []wire.OutPoint // F prefix
	Signed []wire.OutPoint // ordinary T/C/M principal, signed by this wallet
	Assets []txcore.SemiEntry
}

// Order all F inputs by participant, then all ordinary principal
// inputs in the same participant order. The final wallet pays fees.
type NativeFJoint struct {
	Heads      accounteth.Heads
	Parts      []NativeFPart
	Gas        *wire.OutPoint
	SatInputs  []wire.OutPoint
	SatFee     int64
	ToF        PersonalRecipient
	Additional []NativeFPayment
	Payments   []NativeMPayment // ordered T/C/M payments approved by all participants
	Fee        *big.Int         // approved GAS amount after accounting for SatFee
}

func (c *IndexClient) readFMerge(ctx context.Context, v nativeTView, book txcore.View, point wire.OutPoint, keys *PersonalKeys) (txscript.NativeXAPPrevout, txcore.FullNativeOpening, error) {
	var src txscript.NativeXAPPrevout
	var z txcore.FullNativeOpening
	status, err := c.nativeTTransaction(ctx, v, point.Hash.String())
	if err != nil {
		return src, z, err
	}
	if uint64(point.Index) >= uint64(len(status.Outputs)) || status.Spent[point.Index] || status.exported(point.Index) {
		return src, z, indexapi.ErrChanged
	}
	if !status.Spendable(point.Index) {
		return src, z, indexapi.ErrNotReady
	}
	row := status.Outputs[point.Index].Full
	if row == nil || row.ID != (envelope.OutPoint{Hash: envelope.TxID(point.Hash), Index: point.Index}) {
		return src, z, indexapi.ErrRequest
	}
	dest, err := keys.Recipient()
	if err != nil {
		return src, z, err
	}
	o, err := c.openNativeF(v, book, status, point.Index, keys.ViewSecret, dest.Owner)
	if err != nil {
		return src, z, err
	}
	if o.Rho != row.Rho || len(o.Assets) != row.Entries {
		clear(o.Seed[:])
		return src, z, indexapi.ErrChanged
	}
	return status.Outputs[point.Index], o, nil
}

// SignNativeFJoint runs inside one trusted SDK. Each wallet supplies its
// own agreement. No spend capability leaves the local prover.
func (c *IndexClient) SignNativeFJoint(ctx context.Context, wallets []*HostWallet, approvals []NativeFJoint) (signed *wire.NativeXAPFrame, err error) {
	if c.semi.Full() == nil {
		return nil, indexapi.ErrUnsupported
	}
	if len(wallets) == 0 || len(wallets) != len(approvals) {
		return nil, indexapi.ErrRequest
	}
	q := approvals[0]
	modes := paymentModes{f: true}
	modes.nativePayments(q.Payments)
	if !modes.supported() {
		return nil, indexapi.ErrUnsupported
	}
	if len(q.Parts) != len(wallets) || q.Fee == nil || q.Fee.Sign() < 0 || q.Fee.BitLen() > 128 || q.Fee.Sign() == 0 && (q.SatFee == 0 || q.Gas != nil) ||
		q.SatFee < 0 || (q.SatFee == 0) != (len(q.SatInputs) == 0) || len(q.Additional) > envelope.MaxTxOutputs-len(q.Payments) {
		return nil, indexapi.ErrRequest
	}
	for _, other := range approvals[1:] {
		if !reflect.DeepEqual(q, other) {
			return nil, indexapi.ErrRequest
		}
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	if q.Heads != v.heads {
		return nil, indexapi.ErrChanged
	}
	var points []wire.OutPoint
	for _, part := range q.Parts {
		if len(part.Inputs)+len(part.Signed) == 0 || len(part.Assets) == 0 {
			return nil, indexapi.ErrRequest
		}
		points = append(points, part.Inputs...)
	}
	count := len(points)
	for _, part := range q.Parts {
		points = append(points, part.Signed...)
	}
	mixed := len(points) > count
	if count == 0 || !mixed && len(wallets) < 2 && q.Gas == nil && q.SatFee == 0 || mixed && len(q.Parts[len(wallets)-1].Signed) == 0 && q.Gas == nil && len(q.SatInputs) == 0 {
		return nil, indexapi.ErrRequest
	}
	to := txcore.Recipient{OwnerRoot: q.ToF.Owner, View: q.ToF.ViewPublicKey}
	named := q.ToF != (PersonalRecipient{})
	if named && (q.ToF.Universe != v.native.Universe || to.Validate() != nil) || !named && len(q.Payments) == 0 {
		return nil, indexapi.ErrRequest
	}
	last := len(wallets) - 1
	hold, err := c.holdNativeJoint(points, q.Gas, q.SatInputs)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err == nil && signed != nil {
			hold.finish(signed.TxID().String())
		} else {
			hold.discard()
		}
	}()
	state, err := c.nativeMBook(ctx, v)
	if err != nil {
		return nil, err
	}
	plan := fMergePlan{payer: wallets[last], gas: q.Gas, points: points, prev: make([]txscript.NativeXAPPrevout, len(points))}
	if err := c.selectFSats(ctx, v, &plan, q.SatInputs, q.SatFee); err != nil {
		return nil, err
	}
	spends := make([]txcore.BasketSpend, len(points))
	defer clear(spends)
	owners := make(map[[32]byte]bool, len(wallets))
	fpos := 0
	var sender [32]byte
	defer clear(sender[:])
	total := make(basketAmounts)
	var change []txcore.BasketReceipt
	for i, w := range wallets {
		k, e := nativeMKeys(w, v)
		if e != nil {
			return nil, e
		}
		defer k.Clear()
		if i == last {
			sender = k.SenderRecovery
		}
		code, e := k.Recipient()
		if e != nil {
			return nil, e
		}
		if owners[code.Owner] {
			return nil, indexapi.ErrRequest
		}
		owners[code.Owner] = true
		// Only this wallet's openings may fund its agreed contribution,
		// change and (for the final wallet) any private fee.
		part := q.Parts[i]
		left := make(basketAmounts)
		back := txcore.Recipient{OwnerRoot: code.Owner, View: code.ViewPublicKey}
		for _, point := range part.Inputs {
			source, o, e := c.readFMerge(ctx, v, state.View, point, k)
			if e != nil {
				return nil, e
			}
			j := fpos
			fpos++
			plan.prev[j] = source
			spends[j] = txcore.BasketSpend{Seed: o.Seed, Secret: k.SpendSecret, Assets: fullEntries(o).Assets}
			clear(o.Seed[:])
			if e := left.collect(spends[j].Assets); e != nil {
				return nil, e
			}
		}
		if len(part.Signed) > 0 {
			lock, e := nativeLock(w.Address(), 1)
			if e != nil {
				return nil, e
			}
			for _, point := range part.Signed {
				j := count + len(plan.ordinary)
				var open txcore.SemiOpening
				row, prior, e := c.readJointInput(ctx, v, state, point, k, lock, left, &open)
				if e != nil {
					return nil, e
				}
				if !modes.nativeInput(row) {
					clear(open.Seed[:])
					return nil, indexapi.ErrUnsupported
				}
				plan.prev[j] = row
				spends[j] = txcore.BasketSpend{Seed: open.Seed, Assets: open.Assets}
				clear(open.Seed[:])
				plan.ordinary = append(plan.ordinary, prior)
				plan.signers = append(plan.signers, w)
			}
		}
		if i == last && q.Gas == nil && q.Fee.Sign() > 0 {
			if e := left.allocate(nativeFCharge(q.Fee)); e != nil {
				return nil, e
			}
		}
		if e := left.allocate(part.Assets); e != nil {
			return nil, e
		}
		if e := total.collect(part.Assets); e != nil {
			return nil, e
		}
		rest, e := left.remaining()
		if e != nil {
			return nil, e
		}
		if len(rest) != 0 {
			change = append(change, txcore.BasketReceipt{Assets: rest, Recipient: back})
		}
	}
	if err := plan.allocatePayments(total, q.Payments); err != nil {
		return nil, err
	}
	extra, err := nativeFRecipients(v.native.Universe, total, q.Additional)
	if err != nil {
		return nil, err
	}
	payment, err := total.remaining()
	if err != nil || named != (len(payment) > 0) {
		return nil, indexapi.ErrRequest
	}
	if named {
		extra = append([]txcore.BasketReceipt{{Recipient: to, Assets: payment}}, extra...)
	}
	return c.finishFMerge(ctx, v, state.View, plan, spends, append(extra, change...), sender, q.Fee)
}

func (c *IndexClient) holdNativeJoint(inputs []wire.OutPoint, gas *wire.OutPoint, sats []wire.OutPoint) (*basketHold, error) {
	all := append([]wire.OutPoint(nil), inputs...)
	if gas != nil {
		all = append(all, *gas)
	}
	all = append(all, sats...)
	seen := make(map[wire.OutPoint]bool, len(all))
	points := make([]envelope.OutPoint, len(all))
	for i, op := range all {
		if seen[op] {
			return nil, indexapi.ErrRequest
		}
		seen[op] = true
		points[i] = envelope.OutPoint{Hash: envelope.TxID(op.Hash), Index: op.Index}
	}
	return c.holds.claim(account.PlanNativeChain, points)
}

func nativeFCharge(fee *big.Int) []txcore.SemiEntry {
	return basketEntries([]txcore.TieredPublicAsset{{Ticker: "gas", Amount: fee}})
}

type fMergePlan struct {
	burn     bool
	prev     []txscript.NativeXAPPrevout
	points   []wire.OutPoint
	payer    *HostWallet
	gas      *wire.OutPoint
	sats     *nativeSatFee
	coins    map[wire.OutPoint]txscript.NativeXAPPrevout
	payments []NativeMPayment
	ordinary []txcore.SemiPrevious
	signers  []*HostWallet
}

func (plan *fMergePlan) allocatePayments(total basketAmounts, rows []NativeMPayment) error {
	for _, row := range rows {
		if row.Amount != nil {
			if len(total) != 1 || len(row.Assets) != 0 {
				return indexapi.ErrRequest
			}
			for name := range total {
				row.Assets = []txcore.SemiEntry{{Name: name, Amount: row.Amount}}
			}
		}
		if row.PublicTicker && len(row.Assets) != 1 {
			return indexapi.ErrRequest
		}
		if err := total.allocate(row.Assets); err != nil {
			return err
		}
		plan.payments = append(plan.payments, row)
	}
	return nil
}

func (plan *fMergePlan) mergeFee(book txcore.View, sources []txcore.NativeFSource, widths []int, gas *txcore.FullNativePublicInput, sats *nativeSatFee) (*big.Int, error) {
	fees := make(nativeSemiFeeInputs)
	var ids []envelope.OutPoint
	for _, s := range sources {
		ids = append(ids, s.ID)
		fees[s.ID] = txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: book.Context.Chain, Entries: s.Entries}
	}
	for _, p := range plan.ordinary {
		ids = append(ids, p.ID)
		n := p.Output.EntryCount
		if p.Output.Tier == txcore.TierTransparent {
			n = len(p.Output.PublicAssets)
		}
		fees[p.ID] = txcore.TieredFeeRecord{Tier: p.Output.FeeTier(), SpendChain: book.Context.Chain, Entries: n}
	}
	var outputs []txcore.TieredFeeRecord
	for _, pay := range plan.payments {
		entries := len(pay.Assets)
		// A C sweep may still contain its pending GAS deduction.
		// Only the final single-asset payment is eligible for signing.
		if pay.PublicTicker {
			entries = 1
		}
		outputs = append(outputs, txcore.TieredFeeRecord{Tier: pay.nativeTier(), SpendChain: book.Context.Chain, Entries: entries})
	}
	for _, entries := range widths {
		if entries != 0 {
			outputs = append(outputs, txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: book.Context.Chain, Entries: entries})
		}
	}
	var payer *txcore.SemiPrevious
	if gas != nil {
		ids = append(ids, gas.ID)
		fees[gas.ID] = txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: book.Context.Chain, Entries: 1}
		payer = &txcore.SemiPrevious{ID: gas.ID, Output: gas.Output}
	}
	fee, _, err := sats.quote(book, ids, fees, outputs, payer)
	if err != nil {
		return nil, err
	}
	if gas != nil && fee.Sign() == 0 {
		return nil, indexapi.ErrRequest
	}
	return fee, nil
}

func (c *IndexClient) selectFSats(ctx context.Context, v nativeTView, plan *fMergePlan, points []wire.OutPoint, paid int64) error {
	var err error
	if paid > 0 {
		if plan.payer == nil {
			return indexapi.ErrRequest
		}
		lock, e := nativeLock(plan.payer.Address(), 1)
		if e != nil {
			return e
		}
		plan.coins = make(map[wire.OutPoint]txscript.NativeXAPPrevout)
		plan.sats, err = c.nativeSatFunding(ctx, v, points, paid, lock, plan.coins)
		if err != nil {
			return err
		}
	}

	return nil
}

func nativeFRecipients(universe [32]byte, totals basketAmounts, additional []NativeFPayment) ([]txcore.BasketReceipt, error) {
	var trailing []txcore.BasketReceipt
	for _, row := range additional {
		to := txcore.Recipient{OwnerRoot: row.ToF.Owner, View: row.ToF.ViewPublicKey}
		if row.ToF.Universe != universe || to.Validate() != nil {
			return nil, indexapi.ErrRequest
		}
		if err := totals.allocate(row.Assets); err != nil {
			return nil, err
		}

		trailing = append(trailing, txcore.BasketReceipt{Recipient: to, Assets: row.Assets})
	}

	return trailing, nil
}

// Same-owner payments combine selected baskets before allocating GAS.
func (c *IndexClient) mergeNativeF(ctx context.Context, w *HostWallet, v nativeTView, book txcore.View, first txscript.NativeXAPPrevout, opening txcore.FullNativeOpening, q NativeFRequest, keys *PersonalKeys, receipt txcore.BasketReceipt) (*wire.NativeXAPFrame, error) {
	defer clear(receipt.Seed[:])
	plan := fMergePlan{burn: len(q.Destroy) > 0, payer: w, gas: q.Gas, points: append([]wire.OutPoint{q.Source}, q.MoreInputs...), prev: []txscript.NativeXAPPrevout{first}}
	sources := []txcore.NativeFSource{*first.Full}
	spends := make([]txcore.BasketSpend, len(plan.points))
	defer clear(spends)
	totals := make(basketAmounts)
	if err := c.selectFSats(ctx, v, &plan, q.SatInputs, q.SatFee); err != nil {
		return nil, err
	}
	var err error
	for i, op := range plan.points {
		held := opening
		if i > 0 {
			var row txscript.NativeXAPPrevout
			row, held, err = c.readFMerge(ctx, v, book, op, keys)
			if err != nil {
				return nil, err
			}
			plan.prev = append(plan.prev, row)
			sources = append(sources, *row.Full)
		}
		spends[i] = txcore.BasketSpend{Seed: held.Seed, Secret: keys.SpendSecret, Assets: fullEntries(held).Assets}
		clear(held.Seed[:])
		if err := totals.collect(spends[i].Assets); err != nil {
			return nil, err
		}
	}
	addressed := q.ToF == nil
	sweep := len(receipt.Assets) == 0
	primary := NativeMPayment{ToT: q.ToT, Assets: receipt.Assets, PublicTicker: q.ToC != nil}
	if q.ToM != nil {
		primary.Invoice = *q.ToM
	}
	if addressed && !sweep {
		q.Payments = append([]NativeMPayment{primary}, q.Payments...)
	}
	if err := plan.allocatePayments(totals, q.Payments); err != nil {
		return nil, err
	}
	var widths []int
	if !addressed {
		if receipt.Recipient.Validate() != nil {
			return nil, indexapi.ErrRequest
		}
		if !sweep {
			if err := totals.allocate(receipt.Assets); err != nil {
				return nil, err
			}
		}
		widths = append(widths, max(1, len(receipt.Assets)))
	} else if sweep {
		// The last GAS unit may go to the miner. Check the final
		// output widths and recompute the quote before signing.
		paid, e := totals.remaining()
		if e != nil || len(paid) == 0 {
			return nil, indexapi.ErrRequest
		}
		primary.Assets = paid
		plan.payments = append([]NativeMPayment{primary}, plan.payments...)
	}
	trailing, err := nativeFRecipients(book.Context.Universe, totals, q.Additional)
	if err != nil {
		return nil, err
	}
	for _, row := range trailing {
		widths = append(widths, len(row.Assets))
	}
	// With an independent T input all F principal stays with the payees
	// or returns as F change. Otherwise reserve the actual F change fee.
	var fee *big.Int
	if q.Gas == nil {
		fee, err = plan.mergeFee(book, sources, widths, nil, plan.sats)
		if err != nil {
			return nil, err
		}
		if !sweep {
			gas := nativeFCharge(fee)[0].Name
			for name, n := range totals {
				if name == gas && n.Cmp(fee) > 0 || name != gas && n.Sign() > 0 {
					widths = append(widths, 1)
					fee, err = plan.mergeFee(book, sources, widths, nil, plan.sats)
					if err != nil {
						return nil, err
					}
					break
				}
			}
		}
		if fee.Sign() > 0 {
			if err := totals.allocate(nativeFCharge(fee)); err != nil {
				return nil, err
			}
		}
	}
	rest, err := totals.remaining()
	if err != nil || sweep && len(rest) == 0 {
		return nil, indexapi.ErrRequest
	}
	if sweep {
		if addressed {
			if primary.PublicTicker && len(rest) != 1 {
				return nil, indexapi.ErrRequest
			}
			plan.payments[0].Assets = rest
		} else {
			receipt.Assets = rest
		}
	} else if len(rest) > 0 {
		trailing = append(trailing, txcore.BasketReceipt{Recipient: opening.Recipient, Assets: rest})
	}
	if !addressed {
		trailing = append([]txcore.BasketReceipt{receipt}, trailing...)
	}
	return c.finishFMerge(ctx, v, book, plan, spends, trailing, keys.SenderRecovery, fee)
}

func (c *IndexClient) finishFMerge(ctx context.Context, v nativeTView, book txcore.View, plan fMergePlan, spends []txcore.BasketSpend, rows []txcore.BasketReceipt, sender [32]byte, approved *big.Int) (*wire.NativeXAPFrame, error) {
	defer clear(sender[:])
	defer clear(rows)
	if len(rows) > envelope.MaxTxOutputs-len(plan.payments) || len(plan.points) != len(plan.prev) || len(plan.prev) != len(spends) || len(spends) < 1 || len(rows) == 0 && len(plan.payments) == 0 || !plan.burn && len(spends) == 1 && plan.sats == nil && plan.gas == nil && len(plan.payments) == 0 && len(rows) <= 2 {
		return nil, indexapi.ErrRequest
	}
	widths := make([]int, len(rows))
	for i := range rows {
		widths[i] = len(rows[i].Assets)
	}
	count := len(plan.prev) - len(plan.ordinary)
	if count < 1 || len(plan.signers) != len(plan.ordinary) {
		return nil, indexapi.ErrRequest
	}
	sources := make([]txcore.NativeFSource, count)
	inputs := make([]int, len(sources))
	prev := make(map[wire.OutPoint]txscript.NativeXAPPrevout, len(plan.prev))
	for i, row := range plan.prev {
		if i >= count {
			if row.Full != nil || row.Output == nil {
				return nil, indexapi.ErrRequest
			}
			prev[plan.points[i]] = row
			continue
		}
		if row.Full == nil {
			return nil, indexapi.ErrRequest
		}
		sources[i], inputs[i], prev[plan.points[i]] = *row.Full, row.Full.Entries, row
	}
	var gas *txcore.FullNativePublicInput
	if plan.gas != nil {
		p, err := c.nativeFGas(ctx, plan.payer, v, *plan.gas)
		if err != nil {
			return nil, err
		}
		payer, err := txscript.NativeTToFPrevious(book.Context, *plan.gas, p)
		if err != nil {
			return nil, err
		}
		prev[*plan.gas], gas = p, &payer
	}
	var funding *txcore.NativeFSats
	if plan.sats != nil {
		funding = &txcore.NativeFSats{Paid: plan.sats.paid, Change: plan.sats.change}
		for _, op := range plan.sats.points {
			if _, duplicate := prev[op]; duplicate {
				return nil, indexapi.ErrRequest
			}
			prev[op] = plan.coins[op]
			funding.Inputs = append(funding.Inputs, envelope.OutPoint{Hash: envelope.TxID(op.Hash), Index: op.Index})
		}
	}
	fee, err := plan.mergeFee(book, sources, widths, gas, plan.sats)
	if err != nil {
		return nil, err
	}
	if approved != nil && fee.Cmp(approved) != 0 {
		return nil, indexapi.ErrRequest
	}
	prefix := len(plan.payments)
	payments := make([]txcore.TieredTransferOutput, prefix)
	layout := make([]txcore.BasketRow, prefix+len(rows))
	receipts := make([]*txcore.BasketReceipt, len(layout))
	for i, pay := range plan.payments {
		lock, e := pay.paymentScript(v, prefix > 1)
		if e != nil {
			return nil, e
		}
		layout[i] = txcore.BasketRow{Tier: pay.nativeTier(), Entries: len(pay.Assets)}
		if pay.ToT != "" {
			payments[i], e = nativeFPublic(book, lock, pay.Assets)
			if e != nil {
				return nil, e
			}
			continue
		}
		d := txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: book.Context.Chain, PublicCondition: lock}
		if pay.PublicTicker {
			if len(pay.Assets) != 1 {
				return nil, indexapi.ErrRequest
			}
			d.NativeTicker = pay.Assets[0].Name.Ticker
		}
		payments[i] = d
		receipts[i] = &txcore.BasketReceipt{Recipient: txcore.Recipient{View: pay.Invoice.View}, Assets: pay.Assets}
	}
	for i := range rows {
		layout[prefix+i] = txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: len(rows[i].Assets)}
		receipts[prefix+i] = &rows[i]
	}
	for i, r := range receipts {
		if r == nil || r.Seed != ([32]byte{}) {
			continue
		}
		seed, e := nativeOpening(uint32(i))
		if e != nil {
			return nil, e
		}
		r.Seed = seed.Seed
		clear(seed.Seed[:])
		defer clear(r.Seed[:])
	}
	// The node sees only the physical inputs and outputs. An ordinary
	// final T GAS input can have the same shape as dedicated funding.
	// Classify it before selecting a key, preserving every signed vin.
	ordinary := plan.ordinary
	if gas == nil && len(ordinary) != 0 {
		op := plan.points[len(plan.points)-1]
		p := prev[op]
		var back *wire.TxOut
		if len(rows) == 0 && len(payments) > 1 {
			last := payments[len(payments)-1]
			if last.Tier == txcore.TierTransparent && len(last.PublicAssets) == 1 {
				a := last.PublicAssets[0]
				assets := make(wire.TxAssets, 1)
				assets[0].Name = plan.payments[len(payments)-1].Assets[0].Name
				assets[0].Amount.Precision = int(a.Precision)
				assets[0].Amount.Value = a.Amount
				back = wire.NewTxOut(0, assets, last.PublicCondition)
			}
		}
		if txscript.MergeCharge(p.Output, fee, back) {
			payer, err := txscript.NativeTToFPrevious(book.Context, op, p)
			if err != nil {
				return nil, err
			}
			gas = &payer
			ordinary = ordinary[:len(ordinary)-1]
			spends = spends[:len(spends)-1]
			if !txscript.ExactFCharge(p.Output, fee) {
				// BuildNativeMerge appends this exact refund.
				payments = payments[:len(payments)-1]
				layout = layout[:len(layout)-1]
				receipts = receipts[:len(receipts)-1]
			}
		}
	}
	key := c.semi.Full().Baskets.Merge(inputs, layout, ordinary...)
	if key == nil {
		return nil, indexapi.ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if approved != nil {
		if err := c.pinNativeJoint(ctx, v); err != nil {
			return nil, err
		}
	}
	draft, err := key.BuildNativeMerge(book, sources, spends, receipts, sender, c.semi.Slot(), gas, fee, funding, payments, plan.burn, ordinary...)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := min(indexapi.MaxSignedTransactionBytes, c.semi.Verifiers().Budget().Bytes)
	tx, base, err := wire.ParseNativeXAPSpendBase(draft.Base, v.native, wire.TxVersion, limit)
	if err != nil || len(tx.TxIn) != len(prev) {
		return nil, indexapi.ErrChanged
	}
	tx.TxIn[0].Witness = wire.TxWitness{draft.Tags, draft.Proof}
	if !tx.IsNativeFullMerge() || txscript.NativePrivateBurn(tx) != plan.burn {
		return nil, indexapi.ErrChanged
	}
	for i, point := range plan.points {
		if point != tx.TxIn[i].PreviousOutPoint {
			return nil, indexapi.ErrChanged
		}
	}
	var raw []byte
	if gas == nil && funding == nil && len(plan.signers) == 0 {
		frame, err := wire.EncodeNativeXAPSpendFull(tx, v.native, wire.TxVersion, limit)
		if err != nil {
			return nil, err
		}
		raw = frame.FullBytes()
	} else {
		if plan.gas != nil && tx.TxIn[len(plan.points)].PreviousOutPoint != *plan.gas {
			return nil, indexapi.ErrChanged
		}
		if plan.sats != nil {
			start := len(tx.TxIn) - len(plan.sats.points)
			for i, point := range plan.sats.points {
				if point != tx.TxIn[start+i].PreviousOutPoint {
					return nil, indexapi.ErrChanged
				}
			}
		}
		request := func(w *HostWallet) common.NativeXAPSemiSignRequest {
			return common.NativeXAPSemiSignRequest{
				NativeXAPTransparentSignRequest: common.NativeXAPTransparentSignRequest{
					Wallet: w.id, PublicKey: bytes.Clone(w.publicKey), Context: v.native, Base: base.BaseBytes(),
					TxID: base.TxID(), Previous: prev, HashType: txscript.SigHashDefault, MaxBytes: limit,
				}, Proof: draft.Proof, SpendSlot: c.semi.Slot(),
			}
		}
		if len(plan.signers) == 0 {
			w := plan.payer
			signer, ok := w.backend.(interface {
				SignNativeFMerge(common.NativeXAPSemiSignRequest, []byte) ([]byte, error)
			})
			if !ok {
				return nil, indexapi.ErrUnsupported
			}
			raw, err = signer.SignNativeFMerge(request(w), draft.Tags)
			if err != nil {
				return nil, err
			}
		} else {
			for i := count; i < len(tx.TxIn); i++ {
				w := plan.payer
				if i < len(plan.points) {
					w = plan.signers[i-count]
				}
				if i == len(tx.TxIn)-1 && w != plan.payer {
					return nil, indexapi.ErrRequest
				}
				signer, ok := w.backend.(interface {
					SignNativeFInput(common.NativeXAPSemiSignRequest, []byte, int) ([]byte, error)
				})
				if !ok {
					return nil, indexapi.ErrUnsupported
				}
				sig, e := signer.SignNativeFInput(request(w), draft.Tags, i)
				if e != nil {
					return nil, e
				}
				if len(sig) != 64 {
					return nil, wire.ErrInvalidNativeXAPFrame
				}
				tx.TxIn[i].Witness = wire.TxWitness{sig}
			}
			frame, e := wire.EncodeNativeXAPSpendFull(tx, v.native, wire.TxVersion, limit)
			if e != nil {
				return nil, e
			}
			raw = frame.FullBytes()
		}
	}
	signed, frame, err := parseNativePayment(raw, v.native)
	if err != nil || !bytes.Equal(frame.BaseBytes(), draft.Base) || txscript.NativePrivateBurn(signed) != plan.burn {
		return nil, indexapi.ErrChanged
	}
	paid, sats, outputs, err := c.semi.CheckFullPaid(book, signed, raw, prev)
	if err != nil {
		return nil, err
	}
	want := 0
	if len(rows) > 0 {
		want = len(receipts)
	}
	if paid.Cmp(fee) != 0 || len(outputs) != want || funding == nil && sats != 0 || funding != nil && sats != funding.Paid {
		return nil, indexapi.ErrChanged
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if approved != nil {
		if err := c.pinNativeJoint(ctx, v); err != nil {
			return nil, err
		}
	}
	return frame, nil
}
