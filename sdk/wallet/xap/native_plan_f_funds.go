//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"bytes"
	"context"
	"math/big"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func (c *IndexClient) nativeFGas(ctx context.Context, w *HostWallet, v nativeTView, gas wire.OutPoint) (txscript.NativeXAPPrevout, error) {
	status, err := c.nativeTTransaction(ctx, v, gas.Hash.String())
	if err != nil {
		return txscript.NativeXAPPrevout{}, err
	}
	if uint64(gas.Index) >= uint64(len(status.Outputs)) || status.Spent[gas.Index] || status.exported(gas.Index) {
		return txscript.NativeXAPPrevout{}, indexapi.ErrChanged
	}
	if !status.Spendable(gas.Index) {
		return txscript.NativeXAPPrevout{}, indexapi.ErrNotReady
	}
	t := status.Outputs[gas.Index]
	out := t.Output
	lock, err := nativeLock(w.Address(), 1)
	if err != nil || out == nil || !bytes.Equal(lock, out.PkScript) || out.Value != 0 || out.SAssets != nil || len(out.Assets) != 1 {
		return txscript.NativeXAPPrevout{}, indexapi.ErrRequest
	}
	a := out.Assets[0]
	if a.Name != (wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}) || t.Assets[a.Name] != c.semi.Gas() || a.Amount.Value == nil {
		return txscript.NativeXAPPrevout{}, indexapi.ErrRequest
	}
	return t, nil
}

func nativeFPublic(book txcore.View, lock []byte, entries []txcore.SemiEntry) (txcore.TieredTransferOutput, error) {
	out := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: book.Context.Chain, PublicCondition: lock}
	for _, unit := range entries {
		d, ok := book.NativeAssets[unit.Name.Ticker]
		if !ok {
			return txcore.TieredTransferOutput{}, indexapi.ErrChanged
		}
		out.PublicAssets = append(out.PublicAssets, txcore.TieredPublicAsset{Ticker: unit.Name.Ticker, Precision: d.Precision, Amount: new(big.Int).Set(unit.Amount)})
	}
	return out, nil
}

// Select only the authorized principal and return any remainder in its
// original mode. The second signature pays from the independent T input.
func (c *IndexClient) signPaidSelection(ctx context.Context, w *HostWallet, v nativeTView, state nativeBook, from *NativeTStatus, q NativeFRequest, keys *PersonalKeys, target txcore.Recipient, seed [32]byte) (*wire.NativeXAPFrame, error) {
	defer clear(seed[:])
	payer, err := c.nativeFGas(ctx, w, v, *q.Gas)
	if err != nil {
		return nil, err
	}
	src := from.Outputs[q.Source.Index]
	prev := map[wire.OutPoint]txscript.NativeXAPPrevout{q.Source: src, *q.Gas: payer}
	var open *txcore.SemiOpening
	var back *wire.TxOut
	var pay *txcore.SemiEntry
	if src.Output.SAssets != nil {
		row, e := openNativeM(state, from, q.Source.Index, keys)
		if e != nil {
			return nil, e
		}
		defer clear(row.Seed[:])
		pay, open = &q.Assets[0], &row
		rest, e := txcore.FExitRemainder(row.Assets, *pay)
		if e != nil {
			return nil, e
		}
		if len(rest) == 0 {
			q.Assets = nil
			return c.fundNativeF(ctx, w, v, state, from, q, nil, keys, target, seed)
		}
	} else {
		_, back, err = nativeTExitParts(src.Output, q.Assets[0].Name, q.Assets[0].Amount)
		if err != nil {
			return nil, err
		}
		if back == nil {
			q.Assets = nil
			return c.fundNativeF(ctx, w, v, state, from, q, nil, keys, target, seed)
		}
	}
	plan, err := c.semi.PaidSelection(state.View, [2]wire.OutPoint{q.Source, *q.Gas}, prev)
	if err != nil {
		return nil, err
	}
	if back != nil {
		debit, e := plan.Source.Public[0].FPaymentFunding(back, new(big.Int))
		if e != nil {
			return nil, e
		}
		if plan.Refund == nil && len(back.Assets) == 1 && back.Assets[0].Name.Ticker == "gas" {
			// The receipt uses the established funded F recovery coordinates.
			// Only the T principal can supply this GAS change.
			order := [2]wire.OutPoint{q.Source, *q.Gas}
			body := fundedFBody(state.View, order, plan.Fee, txcore.TierFullyHidden, back.PkScript, c.semi.Gas().Precision, back.Assets[0].Amount.Value)
			return c.signFundedCreate(ctx, w, v, state.View, order, prev, back, nil, body, target, keys, seed)
		}
		plan.Source.Public[0] = debit
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, change, data, proof, err := plan.Key.BuildFPayment(state.View, plan.Source, open, pay, src.Output.PkScript, state.Context.Chain, plan.Fee, c.semi.Slots(), target, seed, keys.SenderRecovery)
	if err != nil {
		return nil, err
	}
	if change != nil {
		back = change
	}
	outs := []*wire.TxOut{out, back}
	if plan.Refund != nil {
		outs = append(outs, plan.Refund)
	}
	if !xwire.HasPaidFChange(outs) {
		return nil, indexapi.ErrUnsupported
	}
	ins := []*wire.TxIn{wire.NewTxIn(&q.Source, nil, nil), wire.NewTxIn(q.Gas, nil, nil)}
	limit := min(indexapi.MaxSignedTransactionBytes, c.semi.Verifiers().Budget().Bytes)
	base, err := wire.NewNativeXAPSpendBase(v.native, wire.TxVersion, ins, outs, data, 0, limit)
	if err != nil {
		return nil, err
	}
	return c.signFCreateBase(ctx, w, v, state.View, prev, base, proof, plan.Fee)
}

func (c *IndexClient) signFCreateBase(ctx context.Context, w *HostWallet, v nativeTView, book txcore.View, prev map[wire.OutPoint]txscript.NativeXAPPrevout, base *wire.NativeXAPFrame, proof []byte, want *big.Int) (*wire.NativeXAPFrame, error) {
	limit := min(indexapi.MaxSignedTransactionBytes, c.semi.Verifiers().Budget().Bytes)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	signed, err := w.SignNativeXAPSemi(base, v.native, prev, txscript.SigHashDefault, proof, limit, c.semi.Slot())
	if err != nil {
		return nil, err
	}
	tx, frame, err := parseNativePayment(signed.FullBytes(), v.native)
	if err != nil {
		return nil, err
	}
	fee, rows, err := c.semi.CheckFull(book, tx, signed.FullBytes(), prev)
	if err != nil {
		return nil, err
	}
	if fee.Cmp(want) != 0 || len(rows) != 1 || !bytes.Equal(frame.BaseBytes(), base.BaseBytes()) {
		return nil, indexapi.ErrChanged
	}
	return frame, nil
}

func fundedFBody(book txcore.View, order [2]wire.OutPoint, cost *big.Int, tier txcore.DisclosureTier, lock []byte, precision uint8, change *big.Int) txcore.TieredTransfer {
	t := txcore.TieredTransfer{Context: book.Context, Fee: cost, ExtraFee: new(big.Int), Outputs: []txcore.TieredTransferOutput{
		{Tier: tier, SpendChain: book.Context.Chain},
		{Tier: txcore.TierTransparent, SpendChain: book.Context.Chain, PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: precision, Amount: change}}}}}
	if change == nil {
		t.Outputs = t.Outputs[:1]
	}
	for _, p := range order {
		t.Inputs = append(t.Inputs, envelope.TxIn{PreviousOutPoint: envelope.OutPoint{Hash: envelope.TxID(p.Hash), Index: p.Index}, Sequence: ^uint32(0)})
	}
	return t
}

func (c *IndexClient) signFundedCreate(ctx context.Context, w *HostWallet, v nativeTView, book txcore.View, order [2]wire.OutPoint, prev map[wire.OutPoint]txscript.NativeXAPPrevout, principalBack *wire.TxOut, open *txcore.SemiOpening, plan txcore.TieredTransfer, target txcore.Recipient, keys *PersonalKeys, seed [32]byte) (*wire.NativeXAPFrame, error) {
	defer clear(seed[:])
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	in, key, e := c.semi.FundedCreation(book, order, prev, principalBack, len(plan.Outputs) == 1)
	if e != nil {
		return nil, e
	}
	raw, proof, e := key.BuildFundedCreation(book, in, open, plan, c.semi.Slots(), target, seed, keys.SenderRecovery)
	if e != nil {
		return nil, e
	}
	limit := min(indexapi.MaxSignedTransactionBytes, c.semi.Verifiers().Budget().Bytes)
	_, base, e := wire.ParseNativeXAPSpendBase(raw, v.native, wire.TxVersion, limit)
	if e != nil {
		return nil, e
	}
	return c.signFCreateBase(ctx, w, v, book, prev, base, proof, plan.Fee)
}

func (c *IndexClient) fundNativeF(ctx context.Context, w *HostWallet, v nativeTView, state nativeBook,
	from *NativeTStatus, q NativeFRequest, full *txcore.FullNativeOpening, keys *PersonalKeys,
	target txcore.Recipient, seed [32]byte) (*wire.NativeXAPFrame, error) {
	defer clear(seed[:])
	gas := *q.Gas
	book := state.View
	src := from.Outputs[q.Source.Index]
	t, err := c.nativeFGas(ctx, w, v, gas)
	if err != nil {
		return nil, err
	}
	a, lock := t.Output.Assets[0], t.Output.PkScript
	id := envelope.OutPoint{Hash: envelope.TxID(q.Source.Hash), Index: q.Source.Index}
	gid := envelope.OutPoint{Hash: envelope.TxID(gas.Hash), Index: gas.Index}
	input := txcore.TieredFeeRecord{SpendChain: book.Context.Chain}
	var open *txcore.SemiOpening
	switch {
	case full != nil:
		src.Output, err = src.ProofF()
		if err != nil {
			return nil, err
		}
		input.Tier, input.Entries = txcore.TierFullyHidden, src.Full.Entries
	case src.Output.SAssets != nil:
		m, e := openNativeM(state, from, q.Source.Index, keys)
		if e != nil {
			return nil, e
		}
		defer clear(m.Seed[:])
		open = &m
		input.Tier, input.Entries = txcore.TierAssetHidden, len(m.Assets)
		if src.Output.SAssets.IsNativeC() {
			input.Tier = txcore.TierAmountHidden
		}
	default:
		input.Tier, input.Entries = txcore.TierTransparent, len(src.Output.Assets)
	}
	trow := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: book.Context.Chain, Entries: 1}
	payment := input
	payment.Tier = txcore.TierFullyHidden
	switch {
	case q.ToC != nil:
		payment.Tier = txcore.TierAmountHidden
	case q.ToM != nil:
		payment.Tier = txcore.TierAssetHidden
	case q.ToT != "":
		payment.Tier = txcore.TierTransparent
	}
	outFees := []txcore.TieredFeeRecord{payment, trow}
	var back []txcore.SemiEntry
	if len(q.Assets) > 0 {
		if full == nil {
			return nil, indexapi.ErrRequest
		}
		rest, e := nativeFBalance(*full, q.Assets)
		if e != nil {
			return nil, e
		}
		back, err = rest.remaining()
		if err != nil {
			return nil, err
		}
		defer clear(back)
		if len(back) != 0 {
			outFees = []txcore.TieredFeeRecord{payment, input, trow}
			outFees[0].Entries, outFees[1].Entries = len(q.Assets), len(back)
			if q.ToF == nil {
				outFees[0], outFees[1] = outFees[1], outFees[0]
			}
		} else if len(q.Additional) != 0 {
			return nil, indexapi.ErrRequest
		}
	}
	cost, err := book.Policy.QuoteTiered(envelope.Transfer, book.Context.Chain, book.Height, []envelope.OutPoint{id, gid}, nativeSemiFeeInputs{id: input, gid: trow}, outFees, new(big.Int))
	if err != nil {
		return nil, err
	}
	change := new(big.Int).Sub(a.Amount.Value, cost)
	// An exact T fee leaves no public output. Reprice all actual F
	// rows in the general allocator, which requires an exact fee or a
	// positive refund. A short payment can never become an implicit tip.
	if full != nil && q.ToF != nil && (change.Sign() <= 0 || q.needsFChange(back)) {
		return c.mergeNativeF(ctx, w, v, book, from.Outputs[q.Source.Index], *full, q, keys, txcore.BasketReceipt{Recipient: target, Seed: seed, Assets: q.Assets})
	}
	if change.Sign() <= 0 {
		// Keep every actual recipient and principal return. Only the
		// final fee refund can disappear, and only on exact payment.
		cost, err = book.Policy.QuoteTiered(envelope.Transfer, book.Context.Chain, book.Height, []envelope.OutPoint{id, gid}, nativeSemiFeeInputs{id: input, gid: trow}, outFees[:len(outFees)-1], new(big.Int))
		if err != nil {
			return nil, err
		}
		if a.Amount.Value.Cmp(cost) != 0 {
			return nil, indexapi.ErrRequest
		}
		change = nil
	}
	prev := map[wire.OutPoint]txscript.NativeXAPPrevout{q.Source: src, gas: t}
	order := [2]wire.OutPoint{q.Source, gas}
	plan := fundedFBody(book, order, cost, payment.Tier, lock, c.semi.Gas().Precision, change)
	if full == nil {
		return c.signFundedCreate(ctx, w, v, book, order, prev, nil, open, plan, target, keys, seed)
	}
	var got *wire.NativeXAPSemiSpendFull
	if len(back) != 0 && q.ToF == nil {
		got, err = c.partialFromF(w, v, book, q, prev, plan, *full, keys, seed, back)
	} else if len(back) != 0 {
		k, e := c.semi.Full().KeysFor(src.Full.Entries)
		if e != nil {
			return nil, e
		}
		prover := k.Split(len(q.Assets), len(back))
		if prover == nil {
			return nil, indexapi.ErrUnsupported
		}
		second, e := q.secondFRecipient(v.native.Universe, full.Recipient, back)
		if e != nil {
			return nil, e
		}
		next, e := nativeOpening(1)
		if e != nil {
			return nil, e
		}
		defer clear(next.Seed[:])
		to := txcore.DevNativeFRecipient{SpendChain: book.Context.Chain, Recipient: target, Seed: seed, Assets: nativeFFields(q.Assets)}
		defer clear(to.Assets)
		other := txcore.DevNativeFRecipient{SpendChain: book.Context.Chain, Recipient: second, Seed: next.Seed, Assets: nativeFFields(back)}
		defer clear(other.Assets)
		got, err = w.buildNativeFundedF(book, c.semi.Slots(), prover, *src.Full, prev, plan, *full, keys, to, &other)
	} else {
		got, err = c.spendFundedF(w, v, book, q, prev, *full, keys, target, seed, plan)
	}
	if err != nil {
		return nil, err
	}
	_, signed, err := parseNativePayment(got.FullBytes(), v.native)
	return signed, err
}

// The node derives this same relation from the actual recipient output.
func (q NativeFRequest) paymentKind() (txcore.EthereumLocalFullProofKind, txcore.DisclosureTier) {
	switch {
	case q.ToC != nil:
		return txcore.NativeFPayC, txcore.TierAmountHidden
	case q.ToM != nil:
		return txcore.NativeFPayM, txcore.TierAssetHidden
	default:
		return txcore.NativeFPayT, txcore.TierTransparent
	}
}

// The private return is vout 0. Vout 1 is the payment. Only a separate
// fee source has a third output. Both private groups bind the same body.
func (c *IndexClient) partialFromF(w *HostWallet, v nativeTView, book txcore.View, q NativeFRequest,
	prev map[wire.OutPoint]txscript.NativeXAPPrevout, plan txcore.TieredTransfer, full txcore.FullNativeOpening,
	keys *PersonalKeys, seed [32]byte, back []txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	defer clear(seed[:])
	src := prev[q.Source].Full
	k, err := c.semi.Full().KeysFor(src.Entries)
	if err != nil {
		return nil, err
	}
	kind, _ := q.paymentKind()
	proof := k.Payment(kind, len(q.Assets), len(back), q.Gas != nil)
	if q.Gas != nil && len(plan.Outputs) == 1 {
		proof = k.ExactPayment(kind, len(q.Assets), len(back))
	}
	if proof == nil {
		return nil, indexapi.ErrUnsupported
	}
	dest, view, err := q.nativeFDestination(v)
	if err != nil {
		return nil, err
	}
	chain := book.Context.Chain
	change := txcore.BasketReceipt{Recipient: full.Recipient, Seed: seed, Assets: back}
	defer clear(change.Seed[:])
	receipts := []*txcore.BasketReceipt{&change, nil}
	receiver := txcore.TieredTransferOutput{SpendChain: chain}
	var script []byte
	if q.ToM != nil {
		other, e := nativeOpening(1)
		if e != nil {
			return nil, e
		}
		defer clear(other.Seed[:])
		receiver.Tier = txcore.TierAssetHidden
		receiver.PaymentCommitment, e = txcore.BTCSemiPayment(dest)
		if e != nil {
			return nil, e
		}
		if q.ToC != nil {
			receiver.NativeTicker = q.Assets[0].Name.Ticker
		}
		receipts[1] = &txcore.BasketReceipt{Recipient: txcore.Recipient{View: view}, Seed: other.Seed, Assets: q.Assets}
		defer clear(receipts[1].Seed[:])
		script = dest
	} else {
		receiver, err = nativeFPublic(book, dest, q.Assets)
		if err != nil {
			return nil, err
		}
	}
	inputs := []txcore.BasketInput{{Anchor: src.ID, Source: src.ID, Birth: book.Context, Ordinal: src.ID.Index, Rho: src.Rho,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierFullyHidden, SpendChain: chain, EntryCount: src.Entries, Commitment: src.Commitment}}}
	outputs := []txcore.TieredTransferOutput{{Tier: txcore.TierFullyHidden, SpendChain: chain}, receiver}
	if q.Gas != nil {
		gas, e := txscript.NativeTToFPrevious(book.Context, *q.Gas, prev[*q.Gas])
		if e != nil {
			return nil, e
		}
		inputs = append(inputs, txcore.BasketInput{Anchor: gas.ID, Source: gas.ID, Birth: gas.Context, Ordinal: gas.ID.Index, Output: gas.Output})
		if len(plan.Outputs) == 2 {
			outputs = append(outputs, plan.Outputs[1])
			receipts = append(receipts, nil)
		}
	}
	plan.Outputs = outputs
	draft, secret, err := txcore.DraftBasket(book, plan, inputs, receipts, proof.Budget(), keys.SenderRecovery)
	clear(secret[:])
	if err != nil {
		return nil, err
	}
	if draft.Fee.Cmp(plan.Fee) != 0 {
		return nil, indexapi.ErrChanged
	}
	body, err := txcore.EncodeTieredTransfer(draft, proof.Budget().Bytes)
	if err != nil {
		return nil, err
	}
	return w.authorizeFundedF(book, c.semi.Slots(), proof, *src, prev, plan, body, full, keys, []txcore.Recipient{full.Recipient}, script)
}

func (c *IndexClient) payFromF(w *HostWallet, v nativeTView, book txcore.View, q NativeFRequest, src txscript.NativeXAPPrevout,
	full txcore.FullNativeOpening, keys *PersonalKeys, seed [32]byte) (*wire.NativeXAPFrame, error) {
	defer clear(seed[:])
	id := src.Full.ID
	hidden := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: book.Context.Chain, Entries: len(full.Assets)}
	_, tier := q.paymentKind()
	payment := txcore.TieredFeeRecord{Tier: tier, SpendChain: book.Context.Chain, Entries: len(q.Assets)}
	// Fees count actual inputs and outputs, independently of basket width.
	fee, err := book.Policy.QuoteTiered(envelope.Transfer, book.Context.Chain, book.Height, []envelope.OutPoint{id},
		nativeSemiFeeInputs{id: hidden}, []txcore.TieredFeeRecord{hidden, payment}, new(big.Int))
	if err != nil {
		return nil, err
	}
	rest, err := nativeFBalance(full, q.Assets)
	if err != nil {
		return nil, err
	}
	back, err := nativeFAfterFee(rest, fee)
	if err != nil {
		return nil, err
	}
	defer clear(back)
	plan := txcore.TieredTransfer{Context: book.Context, Fee: fee, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: id, Sequence: ^uint32(0)}}}
	got, err := c.partialFromF(w, v, book, q, map[wire.OutPoint]txscript.NativeXAPPrevout{q.Source: src}, plan, full, keys, seed, back)
	if err != nil {
		return nil, err
	}
	_, signed, err := parseNativePayment(got.FullBytes(), v.native)
	return signed, err
}

func (c *IndexClient) spendFundedF(w *HostWallet, v nativeTView, book txcore.View, q NativeFRequest, prev map[wire.OutPoint]txscript.NativeXAPPrevout,
	opening txcore.FullNativeOpening, keys *PersonalKeys, target txcore.Recipient, seed [32]byte, plan txcore.TieredTransfer) (*wire.NativeXAPSemiSpendFull, error) {
	defer clear(seed[:])
	src, gas := prev[q.Source], *q.Gas
	k, e := c.semi.Full().KeysFor(src.Full.Entries)
	if e != nil {
		return nil, indexapi.ErrUnsupported
	}
	assets := make([]txcore.SemiEntry, len(opening.Assets))
	for i, row := range opening.Assets {
		assets[i] = txcore.SemiEntry{Name: row.Name, Amount: row.Amount}
	}
	if q.ToF != nil {
		pay := txcore.DevNativeFRecipient{SpendChain: book.Context.Chain, Recipient: target, Seed: seed, Assets: nativeFFields(assets)}
		defer clear(pay.Seed[:])
		defer clear(pay.Assets)
		return w.BuildNativeFundedF(book, c.semi.Slots(), k.Funded, *src.Full, prev, plan, opening, keys, pay)
	}
	cost := plan.Fee
	out := prev[gas].Output
	var back *wire.TxOut
	key := k.ExactT
	if len(plan.Outputs) == 2 {
		refund := out.Assets.Clone()
		refund[0].Amount.Value = plan.Outputs[1].PublicAssets[0].Amount
		back = wire.NewTxOut(0, refund, out.PkScript)
		key = k.FundedT
	}
	dest, view, e := q.nativeFDestination(v)
	if e != nil {
		return nil, e
	}
	order := [2]wire.OutPoint{q.Source, gas}
	if q.ToM != nil {
		key = k.FundedM
		if back == nil {
			key = k.ExactM
		}
		if q.ToC != nil {
			key = k.ToC
			if back == nil {
				key = k.ExactC
			}
		}
		to := NativeSemiRecipient{PublicTicker: q.ToC != nil, PkScript: dest, View: view, Opening: txcore.SemiOpening{Seed: seed, Assets: assets}}
		defer clear(to.Opening.Seed[:])
		got, _, err := w.BuildNativeFMixed(book, c.semi.Slots(), key, *src.Full, prev, order, opening, keys, to, back)
		return got, err
	}
	data, e := txcore.EncodeNativeMToTTxData(cost)
	if e != nil {
		return nil, e
	}
	public := make(wire.TxAssets, len(opening.Assets))
	for i, row := range opening.Assets {
		public[i].Name = row.Name
		public[i].Amount.Value = new(big.Int).Set(row.Amount)
		public[i].Amount.Precision = int(row.Precision)
	}
	limit := min(indexapi.MaxSignedTransactionBytes, key.Budget().Bytes)
	ins := []*wire.TxIn{wire.NewTxIn(&order[0], nil, nil), wire.NewTxIn(&order[1], nil, nil)}
	outs := []*wire.TxOut{wire.NewTxOut(0, public, dest)}
	if back != nil {
		outs = append(outs, back)
	}
	base, e := wire.NewNativeXAPSpendBase(v.native, wire.TxVersion, ins, outs, data, 0, limit)
	if e != nil {
		return nil, e
	}
	return proveNativeFConvert(w, book, c.semi.Slots(), key, *src.Full, prev, opening, keys, nil, base, v.native, c.semi.Slot(), limit, cost)
}
