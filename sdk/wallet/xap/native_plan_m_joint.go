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
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Resolve the previous output, authenticate its script and add the
// complete opening only to this participant's balance.
func (c *IndexClient) readJointInput(ctx context.Context, v nativeTView, book nativeBook, op wire.OutPoint, keys *PersonalKeys, script []byte, left basketAmounts, opening *txcore.SemiOpening) (txscript.NativeXAPPrevout, txcore.SemiPrevious, error) {
	var empty txscript.NativeXAPPrevout
	var zero txcore.SemiPrevious
	status, e := c.nativeTTransaction(ctx, v, op.Hash.String())
	if e != nil {
		return empty, zero, e
	}
	if uint64(op.Index) >= uint64(len(status.Outputs)) || status.Spent[op.Index] || status.exported(op.Index) {
		return empty, zero, indexapi.ErrChanged
	}
	if !status.Spendable(op.Index) {
		return empty, zero, indexapi.ErrNotReady
	}
	r := status.Outputs[op.Index]
	if r.Full != nil || r.Output == nil || !bytes.Equal(r.Output.PkScript, script) {
		return empty, zero, indexapi.ErrRequest
	}
	prior, e := c.semi.Previous(book.View, op, r)
	if e != nil {
		return empty, zero, e
	}
	entries := basketEntries(prior.Output.PublicAssets)
	if r.Output.SAssets != nil {
		*opening, e = openNativeM(book, status, op.Index, keys)
		if e != nil {
			return empty, zero, e
		}
		entries = opening.Assets
	}
	if err := left.collect(entries); err != nil {
		return empty, zero, err
	}
	return r, prior, nil
}

// NativeMPart groups one wallet's inputs in actual vin order. Assets is
// its contribution before fees. Change defaults to M. Select C for a
// single named asset or T for a public principal return.
type NativeMPart struct {
	Inputs  []wire.OutPoint
	Assets  []txcore.SemiEntry
	ChangeC bool
	ChangeT bool
}

// NativeMJoint is shared by all participating wallets in a trusted SDK.
// Only the final participant provides fee inputs or pays from change.
type NativeMJoint struct {
	Heads     accounteth.Heads
	Parts     []NativeMPart
	Payments  []NativeMPayment
	Full      []NativeFPayment // local F payees follow ordinary payments and change
	Gas       *wire.OutPoint
	Fee       *big.Int
	SatInputs []wire.OutPoint
	SatFee    int64
}

type nativeMSigner interface {
	SignNativeMInput(common.NativeXAPSemiSignRequest, int) ([]byte, error)
}

// SignNativeMJoint authenticates the full allocation before collecting
// signatures. Openings stay local. The returned original is submitted
// once using BroadcastNativeM.
func (c *IndexClient) SignNativeMJoint(ctx context.Context, wallets []*HostWallet, approvals []NativeMJoint) (signed *wire.NativeXAPSemiSpendFull, err error) {
	if c.semi == nil || !c.semi.UsesBaskets() {
		return nil, indexapi.ErrUnsupported
	}
	if len(wallets) == 0 || len(approvals) != len(wallets) {
		return nil, indexapi.ErrRequest
	}
	q := approvals[0]
	create := len(q.Full) != 0
	modes := paymentModes{f: create}
	modes.nativePayments(q.Payments)
	if !modes.supported() {
		return nil, indexapi.ErrUnsupported
	}
	if create && c.semi.Full() == nil {
		return nil, indexapi.ErrUnsupported
	}
	if len(q.Parts) != len(wallets) || !create && (len(q.Payments) == 0 || len(wallets) == 1 && q.Gas == nil && q.SatFee == 0) || len(q.Payments) > envelope.MaxTxOutputs-len(q.Full) || q.Fee == nil || q.Fee.Sign() < 0 || q.Fee.BitLen() > 128 ||
		q.SatFee < 0 || (q.SatFee == 0) != (len(q.SatInputs) == 0) || q.Fee.Sign() == 0 && (q.SatFee == 0 || q.Gas != nil) {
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
		if len(part.Inputs) == 0 || part.ChangeT && (part.ChangeC || !create && len(wallets) != 1) {
			return nil, indexapi.ErrRequest
		}
		points = append(points, part.Inputs...)
	}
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
	book, err := c.nativeMBook(ctx, v)
	if err != nil {
		return nil, err
	}
	prev := make(map[wire.OutPoint]txscript.NativeXAPPrevout)
	owners := make(map[string]int, len(wallets))
	total := make(basketAmounts)
	sources := make([]nativeSemiInput, 0, len(points))
	openings := make([]txcore.SemiOpening, len(points))
	defer clear(openings)
	change := make([]NativeSemiRecipient, 0, len(wallets))
	defer func() { clear(change) }()
	var payer *PersonalKeys
	var lock []byte
	last := len(wallets) - 1
	chargeChange := false
	for i, w := range wallets {
		keys, e := nativeMKeys(w, v)
		if e != nil {
			return nil, e
		}
		defer keys.Clear()
		if _, ok := w.backend.(nativeMSigner); !ok {
			return nil, indexapi.ErrUnsupported
		}
		script, e := nativeLock(w.Address(), 1)
		if e != nil {
			return nil, e
		}
		if _, dup := owners[string(script)]; dup {
			return nil, indexapi.ErrRequest
		}
		owners[string(script)] = i
		if i == last {
			payer, lock = keys, script
		}
		part := q.Parts[i]
		left := make(basketAmounts)
		for _, op := range part.Inputs {
			n := len(sources)
			r, prior, e := c.readJointInput(ctx, v, book, op, keys, script, left, &openings[n])
			if e != nil {
				return nil, e
			}
			if !modes.nativeInput(r) {
				return nil, indexapi.ErrUnsupported
			}
			src := nativeSemiInput{prev: prior}
			if r.Output.SAssets != nil {
				src.opening = &openings[n]
			}
			sources = append(sources, src)
			prev[op] = r
		}
		if err := left.allocate(part.Assets); err != nil {
			return nil, err
		}
		if err := total.collect(part.Assets); err != nil {
			return nil, err
		}
		if create && i == last && q.Gas == nil && q.Fee.Sign() > 0 {
			if e := left.allocate(nativeFCharge(q.Fee)); e != nil {
				return nil, e
			}
		}
		rest, e := left.remaining()
		if e != nil {
			return nil, e
		}
		if len(rest) == 0 {
			continue
		}
		if len(q.Payments)+len(change) >= envelope.MaxTxOutputs-len(q.Full) {
			return nil, indexapi.ErrTooLarge
		}
		if part.ChangeT {
			change = append(change, NativeSemiRecipient{PkScript: script, Transparent: true, Opening: txcore.SemiOpening{Index: uint32(len(q.Payments) + len(change)), Assets: rest}})
			continue
		}
		modes.c = modes.c || part.ChangeC
		modes.m = modes.m || !part.ChangeC
		if !modes.supported() {
			return nil, indexapi.ErrUnsupported
		}
		self, e := keys.Recipient()
		if e != nil {
			return nil, e
		}
		open, e := nativeOpening(uint32(len(q.Payments)+len(change)), rest...)
		if e != nil {
			return nil, e
		}
		change = append(change, NativeSemiRecipient{PkScript: script, View: self.ViewPublicKey, Opening: open, PublicTicker: part.ChangeC})
		clear(open.Seed[:])
		chargeChange = !create && i == last && q.Gas == nil && q.Fee.Sign() > 0
	}
	full, err := nativeFRecipients(v.native.Universe, total, q.Full)
	if err != nil {
		return nil, err
	}
	defer clear(full)
	entries, err := total.remaining()
	if err != nil || (len(entries) == 0) != (len(q.Payments) == 0) {
		return nil, indexapi.ErrRequest
	}
	receipts, err := nativeRecipients(v, payer, lock, entries, false, q.Payments, false)
	if err != nil {
		clear(receipts)
		return nil, err
	}
	defer clear(receipts)
	// Contributions must be fully assigned to approved payments. Never
	// give an unallocated difference to the last signer.
	if len(receipts) != len(q.Payments) {
		return nil, indexapi.ErrRequest
	}
	out := append(receipts, change...)
	defer clear(out)
	fixed := len(out)
	if chargeChange {
		fixed--
	}
	var gas *txcore.SemiPrevious
	if q.Gas != nil {
		row, e := c.nativeFGas(ctx, wallets[last], v, *q.Gas)
		if e != nil {
			return nil, e
		}
		prior, e := c.semi.Previous(book.View, *q.Gas, row)
		if e != nil {
			return nil, e
		}
		gas = &prior
		prev[*q.Gas] = row
		points = append(points, *q.Gas)
	}
	sats, err := c.nativeSatFunding(ctx, v, q.SatInputs, q.SatFee, lock, prev)
	if err != nil {
		return nil, err
	}
	points = append(points, q.SatInputs...)
	if create {
		base, proof, e := c.prepareFAllocation(v, book.View, points, prev, sources, gas, sats, out, full, payer.SenderRecovery, q.Fee)
		if e != nil {
			return nil, e
		}
		return c.signJointSemi(ctx, v, book.View, wallets, owners, q, points, prev, base, proof)
	}
	base, proof, err := prepareNativeSemiPayment(book.View, c.semi.Slots(), c.semi.Verifiers().PaymentVerifier, sources, gas, lock, out, payer.SenderRecovery, sats, fixed, false)
	if err != nil {
		return nil, err
	}
	return c.signJointSemi(ctx, v, book.View, wallets, owners, q, points, prev, base, proof)
}

// Every ordinary asset input is part of the same conservation proof.
// Keep T/C/M outputs in their approved order, before the F receipts.
func (c *IndexClient) prepareFAllocation(v nativeTView, book txcore.View, points []wire.OutPoint, previous map[wire.OutPoint]txscript.NativeXAPPrevout, sources []nativeSemiInput, gas *txcore.SemiPrevious, sats *nativeSatFee, out []NativeSemiRecipient, full []txcore.BasketReceipt, sender [32]byte, fee *big.Int) (*wire.NativeXAPFrame, []byte, error) {
	defer clear(sender[:])
	var prev []txcore.SemiPrevious
	spends := make([]txcore.BasketSpend, len(sources), len(sources)+1)
	defer clear(spends)
	for i, s := range sources {
		prev = append(prev, s.prev)
		if o := s.opening; o != nil {
			spends[i] = txcore.BasketSpend{Assets: o.Assets, Seed: o.Seed}
		}
	}
	if gas != nil {
		p := gas.Output
		if p.Tier != txcore.TierTransparent || len(p.PublicAssets) != 1 || p.PublicAssets[0].Ticker != "gas" || fee.Sign() <= 0 {
			return nil, nil, indexapi.ErrRequest
		}
		a := p.PublicAssets[0]
		a.Amount = new(big.Int).Sub(a.Amount, fee)
		if a.Amount.Sign() < 0 {
			return nil, nil, indexapi.ErrRequest
		}
		if a.Amount.Sign() > 0 {
			out = append(out, NativeSemiRecipient{Transparent: true, PkScript: p.PublicCondition, Opening: txcore.SemiOpening{Index: uint32(len(out)), Assets: basketEntries([]txcore.TieredPublicAsset{a})}})
		}
		prev = append(prev, *gas)
		spends = append(spends, txcore.BasketSpend{})
	}
	if len(full) == 0 || len(out)+len(full) > envelope.MaxTxOutputs {
		return nil, nil, indexapi.ErrRequest
	}
	receipts := make([]*txcore.BasketReceipt, len(out)+len(full))
	payments := make([]txcore.TieredTransferOutput, len(out))
	for i, row := range out {
		o := row.Opening
		if o.Index != uint32(i) || len(o.Assets) == 0 {
			return nil, nil, indexapi.ErrRequest
		}
		if row.Transparent {
			pub, e := nativeFPublic(book, row.PkScript, o.Assets)
			if e != nil {
				return nil, nil, e
			}
			payments[i] = pub
			continue
		}
		p := txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: book.Context.Chain, PublicCondition: row.PkScript}
		if row.PublicTicker {
			if len(o.Assets) != 1 {
				return nil, nil, indexapi.ErrRequest
			}
			p.NativeTicker = o.Assets[0].Name.Ticker
		}
		payments[i] = p
		receipts[i] = &txcore.BasketReceipt{Recipient: txcore.Recipient{View: row.View}, Seed: o.Seed, Assets: o.Assets}
		defer clear(receipts[i].Seed[:])
	}
	for i := range full {
		seed, e := nativeOpening(uint32(len(out) + i))
		if e != nil {
			return nil, nil, e
		}
		full[i].Seed = seed.Seed
		clear(seed.Seed[:])
		receipts[len(out)+i] = &full[i]
	}
	var funding *txcore.NativeFSats
	if sats != nil {
		funding = &txcore.NativeFSats{Paid: sats.paid, Change: sats.change}
		for _, op := range sats.points {
			funding.Inputs = append(funding.Inputs, envelope.OutPoint{Hash: envelope.TxID(op.Hash), Index: op.Index})
		}
	}
	// The second input may pay the exact charge. Reuse that relation
	// when there is a single principal and no change or sat payment.
	if len(points) == 2 && sats == nil && len(out) == 0 && len(full) == 1 && txscript.ExactFCharge(previous[points[1]].Output, fee) {
		order := [2]wire.OutPoint{points[0], points[1]}
		in, key, err := c.semi.FundedCreation(book, order, previous, nil, true)
		if err != nil {
			return nil, nil, err
		}
		plan := fundedFBody(book, order, fee, txcore.TierFullyHidden, nil, c.semi.Gas().Precision, nil)
		raw, proof, e := key.BuildFundedCreation(book, in, sources[0].opening, plan, c.semi.Slots(), full[0].Recipient, full[0].Seed, sender)
		if e != nil {
			return nil, nil, e
		}
		_, base, e := wire.ParseNativeXAPSpendBase(raw, v.native, wire.TxVersion, min(indexapi.MaxSignedTransactionBytes, c.semi.Verifiers().Budget().Bytes))
		return base, proof, e
	}
	draft, err := c.semi.Full().Baskets.BuildCreation(book, prev, spends, receipts, sender, c.semi.Slot(), fee, funding, payments)
	if err != nil {
		return nil, nil, err
	}
	limit := min(indexapi.MaxSignedTransactionBytes, c.semi.Verifiers().Budget().Bytes)
	tx, frame, e := wire.ParseNativeXAPSpendBase(draft.Base, v.native, wire.TxVersion, limit)
	if e != nil || !tx.IsNativeFAllocation() || len(draft.Tags) != 0 {
		return nil, nil, indexapi.ErrChanged
	}
	return frame, draft.Proof, nil
}

func (c *IndexClient) signJointSemi(ctx context.Context, v nativeTView, book txcore.View, wallets []*HostWallet, owners map[string]int, q NativeMJoint, points []wire.OutPoint, prev map[wire.OutPoint]txscript.NativeXAPPrevout, base *wire.NativeXAPFrame, proof []byte) (*wire.NativeXAPSemiSpendFull, error) {
	limit := min(c.semi.Verifiers().Budget().Bytes, indexapi.MaxSignedTransactionBytes)
	raw := base.BaseBytes()
	tx, frame, err := wire.ParseNativeXAPSpendBase(raw, v.native, wire.TxVersion, limit)
	if err != nil {
		return nil, err
	}
	if frame.TxID() != base.TxID() || !bytes.Equal(frame.BaseBytes(), raw) || len(tx.TxIn) != len(points) || len(points) != len(prev) {
		return nil, indexapi.ErrChanged
	}
	_, data, _ := tx.NativeXAPFields()
	fee, err := txcore.DecodeNativeSemiFee(data)
	if err != nil || fee.Cmp(q.Fee) != 0 {
		return nil, indexapi.ErrRequest
	}
	if err := c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	stacks := make([]wire.TxWitness, len(points))
	for i, op := range points {
		row, ok := prev[op]
		if !ok || row.Output == nil || tx.TxIn[i].PreviousOutPoint != op {
			return nil, indexapi.ErrChanged
		}
		owner, ok := owners[string(row.Output.PkScript)]
		if !ok || i == len(points)-1 && owner != len(wallets)-1 {
			return nil, indexapi.ErrRequest
		}
		w := wallets[owner]
		signer, ok := w.backend.(nativeMSigner)
		if !ok {
			return nil, indexapi.ErrUnsupported
		}
		sig, err := signer.SignNativeMInput(common.NativeXAPSemiSignRequest{
			NativeXAPTransparentSignRequest: common.NativeXAPTransparentSignRequest{
				Wallet: w.id, PublicKey: bytes.Clone(w.publicKey), Context: v.native, Base: bytes.Clone(raw), TxID: base.TxID(), Previous: prev, HashType: txscript.SigHashDefault, MaxBytes: limit,
			}, Proof: bytes.Clone(proof), SpendSlot: c.semi.Slot(),
		}, i)
		if err != nil {
			return nil, err
		}
		if len(sig) != 64 {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		stacks[i] = wire.TxWitness{sig}
	}
	full, err := wire.EncodeNativeXAPSemiSpendFull(raw, stacks, proof, v.native, wire.TxVersion, limit)
	if err != nil {
		return nil, err
	}
	actual, _, err := parseNativePayment(full.FullBytes(), v.native)
	if err != nil {
		return nil, err
	}
	if full.TxID() != base.TxID() || !bytes.Equal(full.BaseBytes(), raw) {
		return nil, indexapi.ErrChanged
	}
	var gas *big.Int
	var sats int64
	if len(q.Full) > 0 {
		if !actual.IsNativeFAllocation() {
			return nil, indexapi.ErrChanged
		}
		gas, sats, _, err = c.semi.CheckFullPaid(book, actual, full.FullBytes(), prev)
	} else {
		_, gas, sats, err = c.semi.Check(book, actual, full.FullBytes(), prev)
	}
	if err != nil {
		return nil, err
	}
	if gas.Cmp(q.Fee) != 0 || sats != q.SatFee {
		return nil, indexapi.ErrChanged
	}
	if err := c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	return full, nil
}
