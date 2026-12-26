//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"crypto/rand"
	"math/big"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeMPayment selects a T address or a signed C/M invoice.
// Use sorted Assets for a basket, or Amount for a single asset.
// Each amount is expressed in smallest units.
type NativeMPayment struct {
	ToT          string
	PublicTicker bool // C, restricted to one named asset
	Invoice      NativeMInvoice
	Amount       *big.Int
	Assets       []txcore.SemiEntry
}

// Specify one of ToT, ToC and ToM. C uses the same authenticated
// view and payment keys as M. A single C source keeps C change.
// Only change may fund an explicitly allocated private payment.
type NativeMRequest struct {
	market *marketAuth
	// Destroy is an explicit local C/M debit, never a payment.
	Destroy []txcore.SemiEntry `json:"-"`
	Source  wire.OutPoint
	Gas     *wire.OutPoint
	ToM     *NativeMInvoice
	ToC     *NativeMInvoice
	ToT     string
	Amount  *big.Int
	Assets  []txcore.SemiEntry
	// MoreInputs follow Source in physical order. T, C and M inputs from
	// this wallet share one allocation. Additional preserves the actual
	// output order. Multiple recipients require explicit positive amounts.
	MoreInputs []wire.OutPoint
	Additional []NativeMPayment
	// Optional ordinary funding from this wallet. Return any unused
	// sats separately. Charge only the remaining minimum in GAS.
	SatInputs []wire.OutPoint
	SatFee    int64
}

func (c *IndexClient) SignNativeM(ctx context.Context, w *HostWallet, q NativeMRequest) (*wire.NativeXAPSemiSpendFull, error) {
	return c.signNativeM(ctx, w, q, nil)
}
func (c *IndexClient) signNativeM(ctx context.Context, w *HostWallet, q NativeMRequest, exit *nativeExit) (signed *wire.NativeXAPSemiSpendFull, err error) {
	return c.buildNativeM(ctx, w, q, exit, paymentModes.supported)
}

func (c *IndexClient) buildNativeM(ctx context.Context, w *HostWallet, q NativeMRequest, exit *nativeExit, accept func(paymentModes) bool) (signed *wire.NativeXAPSemiSpendFull, err error) {
	modes := paymentModes{c: q.ToC != nil, m: q.ToM != nil}
	if exit != nil {
		modes = exit.modes()
	}
	modes.nativePayments(q.Additional)
	if !accept(modes) {
		return nil, indexapi.ErrUnsupported
	}
	burn := len(q.Destroy) > 0
	if burn {
		if !xwire.NativeBurnEnabled || exit != nil || q.Amount != nil || q.ToM != nil || q.ToC != nil || q.ToT != "" ||
			len(q.MoreInputs)+len(q.Additional)+len(q.Assets) != 0 {
			return nil, indexapi.ErrRequest
		}
		q.Assets = q.Destroy
	}
	if q.ToC != nil {
		if exit != nil || q.ToM != nil || q.ToT != "" {
			return nil, indexapi.ErrRequest
		}
		q.ToM = q.ToC // shared recipient and opening construction
	}
	if len(q.MoreInputs) != 0 && (exit != nil && (!xwire.NativeExitChangeEnabled) || q.ToM == nil && !xwire.NativeCEnabled) ||
		len(q.Additional) != 0 && (exit != nil || q.ToM == nil && !xwire.NativeCEnabled) ||
		len(q.Additional) != 0 && q.Amount == nil && len(q.Assets) == 0 || len(q.Additional) >= envelope.MaxTxOutputs ||
		len(q.Assets) != 0 && (exit != nil || q.ToM == nil && !xwire.NativeCEnabled || q.Amount != nil) {
		return nil, indexapi.ErrRequest
	}
	if q.SatFee < 0 || (q.SatFee == 0) != (len(q.SatInputs) == 0) || exit != nil && len(q.SatInputs) != 0 {
		return nil, indexapi.ErrRequest
	}
	if c.semi == nil || exit == nil && !burn && (q.ToM == nil) == (q.ToT == "") || q.Gas != nil && *q.Gas == q.Source {
		return nil, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := nativeMKeys(w, v)
	if err != nil {
		return nil, err
	}
	defer keys.Clear()
	owner, err := nativeLock(w.Address(), 1)
	if err != nil {
		return nil, err
	}
	var lock []byte
	if exit != nil {
		if q.Gas != nil {
			return nil, indexapi.ErrRequest
		}
		if err := exit.check(c.semi, v); err != nil {
			return nil, err
		}
		if dst := exit.btc; dst != nil {
			if err := c.checkBTCTarget(ctx, v.status, v.heads, dst.Point, dst.Invoice.Address); err != nil {
				return nil, err
			}
		}
	} else if q.ToM == nil && !burn {
		lock, err = nativeLock(q.ToT, 1)
		if err != nil {
			return nil, err
		}
	}

	previous := make(map[wire.OutPoint]txscript.NativeXAPPrevout)
	facts := make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset)
	input := func(op wire.OutPoint) (*NativeTStatus, error) {
		if _, ok := previous[op]; ok {
			return nil, indexapi.ErrRequest
		}
		r, err := c.nativeTTransaction(ctx, v, op.Hash.String())
		if err != nil {
			return nil, err
		}
		if uint64(op.Index) >= uint64(len(r.Outputs)) || r.Spent[op.Index] || r.exported(op.Index) {
			return nil, indexapi.ErrChanged
		}
		if !r.Spendable(op.Index) {
			return nil, indexapi.ErrNotReady
		}
		row := r.Outputs[op.Index]
		if !modes.recordInput(row) || !accept(modes) {
			return nil, indexapi.ErrUnsupported
		}
		if row.Full != nil {
			if exit == nil || c.semi.Full() == nil || !c.semi.UsesBaskets() || len(exit.pay) == 0 && row.Full.Entries != 1 {
				return nil, indexapi.ErrUnsupported
			}
		} else if !bytes.Equal(row.Output.PkScript, owner) {
			return nil, indexapi.ErrRequest
		}
		previous[op] = row
		for n, f := range row.Assets {
			if old, ok := facts[n]; ok && old != f {
				return nil, indexapi.ErrChanged
			}
			facts[n] = f
		}
		return r, nil
	}
	if q.Amount != nil && (exit != nil || q.ToM == nil && !xwire.NativeCEnabled || q.Amount.Sign() <= 0) {
		return nil, indexapi.ErrRequest
	}
	source, err := input(q.Source)
	if err != nil {
		return nil, err
	}
	src := previous[q.Source]
	if burn && (src.Output.SAssets == nil || src.Full != nil) {
		return nil, indexapi.ErrRequest
	}
	ops := append([]wire.OutPoint{q.Source}, q.MoreInputs...)
	if src.Output.SAssets != nil || len(ops) > 1 || exit != nil {
		// Reserve whole inputs, including assets due back as change.
		reserved := ops
		if q.market != nil && q.Gas != nil {
			reserved = append(append(append([]wire.OutPoint(nil), ops...), *q.Gas), q.SatInputs...)
		}
		points := make([]envelope.OutPoint, 0, len(reserved))
		for _, op := range reserved {
			points = append(points, envelope.OutPoint{Hash: envelope.TxID(op.Hash), Index: op.Index})
		}
		hold, err := c.holds.claim(account.PlanNativeChain, points)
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
	}
	// A multi-input private C payment uses the joint layout even when
	// the caller loaded a C prover for other payments as well.
	if exit != nil && len(ops) > 1 && (exit.credit != nil || exit.jointC) {
		exit.jointC = src.Output.SAssets != nil || src.Full != nil
		if !exit.jointC && exit.credit == nil {
			return nil, indexapi.ErrUnsupported
		}
	}
	if exit != nil && (exit.full != nil || exit.jointC) {
		statuses := []*NativeTStatus{source}
		for _, op := range ops[1:] {
			r, e := input(op)
			if e != nil {
				return nil, e
			}
			statuses = append(statuses, r)
		}
		return c.signJointExit(ctx, w, v, keys, *exit, ops, statuses, previous)
	}
	if src.Full != nil {
		statuses := []*NativeTStatus{source}
		for _, op := range ops[1:] {
			r, e := input(op)
			if e != nil {
				return nil, e
			}
			statuses = append(statuses, r)
		}
		return c.signFExit(ctx, v, statuses, ops, keys, *exit)
	}
	// Load the public registry once if a private input needs opening.
	// Never choose a registry lookup based on a recovered asset name.
	var book nativeBook
	sources := make([]nativeSemiInput, len(ops))
	openings := make([]txcore.SemiOpening, len(ops))
	defer clear(openings)
	totals := make(basketAmounts)
	explicit := q.Amount != nil || len(q.Assets) != 0
	for i, op := range ops {
		row := source
		if i != 0 {
			row, err = input(op)
			if err != nil {
				return nil, err
			}
		}
		out := previous[op].Output
		if previous[op].Full != nil {
			return nil, indexapi.ErrRequest
		}
		if out.SAssets == nil {
			if len(out.Assets) == 0 || exit != nil && !c.semi.UsesBaskets() ||
				!xwire.NativeCEnabled && (len(ops) != 1 || explicit) {
				return nil, indexapi.ErrRequest
			}
			for _, a := range out.Assets {
				if err := totals.collect([]txcore.SemiEntry{{Name: a.Name, Amount: a.Amount.Value}}); err != nil {
					return nil, err
				}
			}
			continue
		}
		if book.NativeAssets == nil {
			book, err = c.nativeMBook(ctx, v)
			if err != nil {
				return nil, err
			}
		}
		openings[i], err = openNativeM(book, row, op.Index, keys)
		if err != nil {
			return nil, err
		}
		sources[i].opening = &openings[i]
		if err := totals.collect(openings[i].Assets); err != nil {
			return nil, err
		}
	}
	private := book.NativeAssets != nil
	if !private && q.ToT != "" && len(q.Additional) == 0 {
		return nil, indexapi.ErrRequest
	}
	entries, err := totals.remaining()
	if err != nil || len(entries) == 0 {
		return nil, indexapi.ErrRequest
	}
	if len(entries) != 1 && (exit != nil && len(exit.pay) == 0 || q.Amount != nil) {
		return nil, indexapi.ErrUnsupported
	}
	if q.Gas != nil {
		if _, err := input(*q.Gas); err != nil {
			return nil, err
		}
	}
	sats, err := c.nativeSatFunding(ctx, v, q.SatInputs, q.SatFee, owner, previous)
	if err != nil {
		return nil, err
	}
	if m := q.market; m != nil {
		if v.heads != m.heads || !private || burn || exit != nil || q.Gas == nil || q.SatFee != m.funding.Value || len(q.Additional) != 0 || q.ToT != w.Address() {
			return nil, indexapi.ErrChanged
		}
		if sats == nil {
			sats = &nativeSatFee{}
		}
		sats.paid -= m.funding.Value
		sats.market = &m.marketFunding
	}
	p := c.semi
	view := book.View
	if !private {
		view, err = p.View(v.heads.Native.Height+1, facts)
		if err != nil {
			return nil, err
		}
	}
	for i, op := range ops {
		sources[i].prev, err = p.Previous(view, op, previous[op])
		if err != nil {
			return nil, err
		}
	}
	a := sources[0].prev
	limit := min(p.Verifiers().Budget().Bytes, indexapi.MaxSignedTransactionBytes)
	sign := func(base *wire.NativeXAPFrame, proof []byte) (*wire.NativeXAPSemiSpendFull, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return w.SignNativeXAPSemi(base, v.native, previous, txscript.SigHashDefault, proof, limit, p.Slot())
	}
	if exit != nil {
		entry := entries[0]
		var change []txcore.SemiEntry
		if len(exit.pay) != 0 {
			entry = exit.pay[0]
			if err := totals.allocate(exit.pay); err != nil {
				return nil, err
			}
			change, err = totals.remaining()
			if err != nil {
				return nil, err
			}
		}
		base, proof, err := exit.prepare(view, p, sources, entry, keys.SenderRecovery, src.Output, change)
		if err != nil {
			return nil, err
		}
		return sign(base, proof)
	}
	if q.ToM == nil && !explicit && len(ops) == 1 && len(entries) == 1 && q.Gas == nil && sats == nil && !src.Output.SAssets.IsProofAnchor() {
		hasGas := false
		for _, entry := range entries {
			hasGas = hasGas || entry.Name.Ticker == "gas"
		}
		if !hasGas {
			return nil, indexapi.ErrRequest
		}
		layout := txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{{Tier: txcore.TierAssetHidden, Entries: len(entries)}}, Transparent: []int{len(entries)}}
		prover := p.Verifiers().PaymentVerifier(layout)
		if prover == nil {
			return nil, indexapi.ErrUnsupported
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		full, _, err := w.BuildNativeMToT(view, p.Slots(), prover, a, src.Output, openings[0], lock)
		return full, err
	}
	var gas *txcore.SemiPrevious
	if q.Gas != nil {
		row, err := p.Previous(view, *q.Gas, previous[*q.Gas])
		if err != nil {
			return nil, err
		}
		if row.Output.Tier != txcore.TierTransparent || len(row.Output.PublicAssets) != 1 || row.Output.PublicAssets[0].Ticker != "gas" {
			return nil, indexapi.ErrRequest
		}
		gas = &row
	}
	first := NativeMPayment{Amount: q.Amount, Assets: q.Assets, ToT: q.ToT, PublicTicker: q.ToC != nil}
	if q.ToM != nil {
		first.Invoice = *q.ToM
	}
	if burn {
		first.PublicTicker = a.Output.NativeTicker != ""
	}
	targets := append([]NativeMPayment{first}, q.Additional...)
	recipients, e := nativeRecipients(v, keys, owner, entries, modes.c && !modes.m, targets, burn)
	defer clear(recipients)
	if e != nil {
		return nil, e
	}
	if m := q.market; m != nil {
		script, e := xwire.MarketCondition(append([]*wire.TxOut{m.funding}, m.payload...))
		if e != nil {
			return nil, e
		}
		recipients[0].PkScript = script
		recipients[0].Opening.Assets = nil
		for _, a := range m.funding.Assets {
			recipients[0].Opening.Assets = append(recipients[0].Opening.Assets, txcore.SemiEntry{Name: a.Name, Amount: a.Amount.Value})
		}
	}
	fixed := 0
	if explicit {
		fixed = len(targets)
	}
	base, proof, err := assembleSemiPayment(modes.supported(), view, p.Slots(), p.Verifiers().PaymentVerifier, sources, gas, owner, recipients, keys.SenderRecovery, sats, fixed, burn)
	if err != nil {
		return nil, err
	}
	if q.market != nil {
		if err = q.market.check(base, v, previous); err != nil {
			return nil, err
		}
	}
	return sign(base, proof)
}

// Resolve the same P2TR coins for M and F payments and bind change to
// the signing wallet. The caller holds all points until signing ends.
func (c *IndexClient) nativeSatFunding(ctx context.Context, v nativeTView, points []wire.OutPoint, paid int64, owner []byte, previous map[wire.OutPoint]txscript.NativeXAPPrevout) (*nativeSatFee, error) {
	var sats *nativeSatFee
	if paid > 0 {
		sats = &nativeSatFee{paid: paid, points: points}
		var total int64
		for _, op := range points {
			if _, dup := previous[op]; dup {
				return nil, indexapi.ErrRequest
			}
			parent, err := c.nativeParent(ctx, v, op.Hash.String())
			if err != nil {
				return nil, err
			}
			if uint64(op.Index) >= uint64(len(parent.Outputs)) || parent.Spent[op.Index] || parent.exported(op.Index) {
				return nil, indexapi.ErrChanged
			}
			if !parent.Spendable(op.Index) {
				return nil, indexapi.ErrNotReady
			}
			out := parent.Outputs[op.Index].Output
			if !txscript.PlanSat(out) || !bytes.Equal(out.PkScript, owner) || out.Value > btcutil.MaxSatoshi-total {
				return nil, indexapi.ErrRequest
			}
			total += out.Value
			previous[op] = parent.Outputs[op.Index]
		}
		if total < paid {
			return nil, indexapi.ErrRequest
		}
		if total > paid {
			sats.change = wire.NewTxOut(total-paid, nil, owner)
		}
	}
	return sats, nil
}

func (t NativeMPayment) paymentScript(v nativeTView, many bool) ([]byte, error) {
	address := t.Invoice.Address
	if t.ToT != "" {
		if t.PublicTicker || address != "" || t.Invoice.View != ([32]byte{}) || len(t.Invoice.Signature) != 0 || !xwire.NativeCEnabled && many {
			return nil, indexapi.ErrRequest
		}
		address = t.ToT
	}
	lock, err := nativeLock(address, 1)
	if err != nil {
		return nil, err
	}
	if t.ToT == "" {
		if err := accountbtc.CheckInvoice(nativeMContext(v), lock, t.Invoice.View, t.Invoice.Signature); err != nil {
			return nil, err
		}
	}

	return lock, nil
}

// Each output has an independent opening. Keep any payer change last
// so it can disappear when its entire GAS balance pays the fee.
func nativeRecipients(v nativeTView, keys *PersonalKeys, owner []byte, entries []txcore.SemiEntry, changeC bool, targets []NativeMPayment, burn bool) ([]NativeSemiRecipient, error) {
	var out []NativeSemiRecipient
	left := make(basketAmounts)
	if err := left.collect(entries); err != nil {
		return nil, err
	}
	for i, t := range targets {
		lock := owner
		if burn {
			if len(targets) != 1 || t.ToT != "" || t.PublicTicker != changeC {
				return out, indexapi.ErrRequest
			}
			self, err := keys.Recipient()
			if err != nil {
				return out, err
			}
			t.Invoice.View = self.ViewPublicKey
		} else {
			var err error
			lock, err = t.paymentScript(v, len(targets) > 1)
			if err != nil {
				return out, err
			}
		}
		pay := t.Assets
		if t.Amount != nil {
			if len(entries) != 1 || len(pay) > 0 {
				return out, indexapi.ErrRequest
			}
			pay = []txcore.SemiEntry{{Name: entries[0].Name, Amount: t.Amount}}
		} else if len(pay) == 0 && len(targets) == 1 {
			pay = entries
		}
		if t.PublicTicker && len(pay) != 1 {
			return out, indexapi.ErrRequest
		}
		if err := left.allocate(pay); err != nil {
			return out, err
		}
		if t.ToT != "" {
			out = append(out, NativeSemiRecipient{Transparent: true, PkScript: lock, Opening: txcore.SemiOpening{Index: uint32(i), Assets: pay}})
			continue
		}
		next, err := nativeOpening(uint32(i), pay...)
		if err != nil {
			return out, err
		}
		out = append(out, NativeSemiRecipient{PkScript: lock, View: t.Invoice.View, Opening: next, PublicTicker: t.PublicTicker})
	}
	rest, err := left.remaining()
	if err != nil {
		return out, err
	}
	if len(rest) > 0 {
		if changeC && len(rest) != 1 {
			return out, indexapi.ErrUnsupported
		}
		if len(out) >= envelope.MaxTxOutputs {
			return out, indexapi.ErrTooLarge
		}
		self, err := keys.Recipient()
		if err != nil {
			return out, err
		}
		change, err := nativeOpening(uint32(len(out)), rest...)
		if err != nil {
			return out, err
		}
		out = append(out, NativeSemiRecipient{PkScript: owner, View: self.ViewPublicKey, Opening: change, PublicTicker: changeC})
	}
	return out, nil
}

func nativeOpening(i uint32, entries ...txcore.SemiEntry) (txcore.SemiOpening, error) {
	one := big.NewInt(1)
	random, err := rand.Int(rand.Reader, new(big.Int).Sub(fr.Modulus(), one))
	if err != nil {
		return txcore.SemiOpening{}, err
	}
	next := txcore.SemiOpening{Index: i, Assets: entries}
	random.Add(random, one).FillBytes(next.Seed[:])
	return next, nil
}
