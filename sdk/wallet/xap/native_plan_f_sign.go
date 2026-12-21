//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"bytes"
	"context"
	"math/big"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// NativeFPayment specifies one additional local F payee.
type NativeFPayment struct {
	ToF    PersonalRecipient
	Assets []txcore.SemiEntry
}

// Select one target mode. For a local payment without a fee input the
// basket pays GAS. A D3 exports just one asset, with no native fee.
// Explicit allocations return the remainder to the original owner.
type NativeFRequest struct {
	// Destroy selects a local F burn. No payee or additional principal.
	Destroy    []txcore.SemiEntry `json:"-"`
	Source     wire.OutPoint
	MoreInputs []wire.OutPoint  // additional F inputs for a local payment
	Additional []NativeFPayment // further local F payees in output order
	Payments   []NativeMPayment // extra local T/C/M payments precede F receipts
	Gas        *wire.OutPoint   // optional T GAS input for local payments
	SatInputs  []wire.OutPoint  // ordinary local P2TR inputs for F payments
	SatFee     int64            // satoshis, with change to the fee wallet
	ToF        *PersonalRecipient
	Target     uint32 // Zero is local. One external allocation in Assets, or a single-asset sweep.
	ToM        *NativeMInvoice
	ToC        *NativeMInvoice // One named asset. Without an independent T input, the basket pays GAS.
	ToT        string
	Assets     []txcore.SemiEntry
}

func (c *IndexClient) SignNativeF(ctx context.Context, w *HostWallet, q NativeFRequest) (signed *wire.NativeXAPFrame, err error) {
	return c.buildNativeF(ctx, w, q, paymentModes.supported)
}

func (c *IndexClient) buildNativeF(ctx context.Context, w *HostWallet, q NativeFRequest, accept func(paymentModes) bool) (signed *wire.NativeXAPFrame, err error) {
	p := c.semi.Full()
	if p == nil {
		return nil, indexapi.ErrUnsupported
	}
	modes := paymentModes{f: true, m: q.ToM != nil, c: q.ToC != nil}
	modes.nativePayments(q.Payments)
	if !accept(modes) {
		return nil, indexapi.ErrUnsupported
	}
	burn := len(q.Destroy) > 0
	if burn {
		if q.ToF != nil || q.ToM != nil || q.ToC != nil || q.ToT != "" || q.Target != 0 ||
			len(q.Assets)+len(q.Additional)+len(q.Payments)+len(q.MoreInputs) != 0 {
			return nil, indexapi.ErrRequest
		}
		q.Assets = q.Destroy
	}
	if q.ToC != nil {
		if q.ToM != nil || len(q.Assets) > 1 {
			return nil, indexapi.ErrRequest
		}
		q.ToM = q.ToC
	}
	exit := q.Target != 0 && q.Target != account.PlanNativeChain
	if exit && (q.ToF == nil || q.Gas != nil || len(q.Assets) > 1 || !c.semi.UsesBaskets()) {
		return nil, indexapi.ErrRequest
	}
	if q.SatFee < 0 || (q.SatFee == 0) != (len(q.SatInputs) == 0) {
		return nil, indexapi.ErrRequest
	}
	if len(q.MoreInputs) > 0 || q.SatFee > 0 || len(q.Payments) > 0 {
		if exit || len(q.Payments) >= envelope.MaxTxOutputs {
			return nil, indexapi.ErrRequest
		}
		seen := map[wire.OutPoint]bool{q.Source: true}
		for _, point := range append(append([]wire.OutPoint(nil), q.MoreInputs...), q.SatInputs...) {
			if seen[point] || q.Gas != nil && *q.Gas == point {
				return nil, indexapi.ErrRequest
			}
			seen[point] = true
		}
	}
	if len(q.Additional) > 0 && (exit || q.ToF == nil || len(q.Assets) == 0 || len(q.Additional) >= envelope.MaxTxOutputs) {
		return nil, indexapi.ErrRequest
	}
	if q.Gas != nil && *q.Gas == q.Source {
		return nil, indexapi.ErrRequest
	}
	if q.ToF != nil && (q.ToM != nil || q.ToT != "") || !burn && q.ToF == nil && (q.ToM != nil) == (q.ToT != "") {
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
	if burn {
		self, e := keys.Recipient()
		if e != nil {
			return nil, e
		}
		q.ToF = &self
	}
	op := q.Source
	status, err := c.nativeTTransaction(ctx, v, op.Hash.String())
	if err != nil {
		return nil, err
	}
	if uint64(op.Index) >= uint64(len(status.Outputs)) || status.Spent[op.Index] || status.exported(op.Index) {
		return nil, indexapi.ErrChanged
	}
	if !status.Spendable(op.Index) {
		return nil, indexapi.ErrNotReady
	}
	src := status.Outputs[op.Index]
	if !modes.recordInput(src) || !accept(modes) {
		return nil, indexapi.ErrUnsupported
	}
	if src.Output == nil || (burn || q.ToF == nil) && src.Full == nil {
		return nil, indexapi.ErrUnsupported
	}
	if exit && (src.Full != nil && len(q.Assets) == 0 && src.Full.Entries != 1 || q.Target != v.status.Chain && q.Target != accounteth.Chain) {
		return nil, indexapi.ErrUnsupported
	}
	if src.Full == nil {
		if len(q.Assets) > 1 || len(q.MoreInputs) != 0 || q.SatFee != 0 || len(q.Payments) != 0 || len(q.Additional) != 0 {
			return nil, indexapi.ErrUnsupported
		}
		lock, e := nativeLock(w.Address(), 1)
		if e != nil || !bytes.Equal(src.Output.PkScript, lock) {
			return nil, indexapi.ErrRequest
		}
	}
	id := envelope.OutPoint{Hash: envelope.TxID(op.Hash), Index: op.Index}
	selected := exit || src.Full == nil && len(q.Assets) == 1
	if src.Output.SAssets != nil || q.Gas != nil || selected {
		points := []envelope.OutPoint{id}
		for _, extra := range q.MoreInputs {
			points = append(points, envelope.OutPoint{Hash: envelope.TxID(extra.Hash), Index: extra.Index})
		}
		if q.Gas != nil {
			points = append(points, envelope.OutPoint{Hash: envelope.TxID(q.Gas.Hash), Index: q.Gas.Index})
		}
		for _, coin := range q.SatInputs {
			points = append(points, envelope.OutPoint{Hash: envelope.TxID(coin.Hash), Index: coin.Index})
		}
		hold, e := c.holds.claim(account.PlanNativeChain, points)
		if e != nil {
			return nil, e
		}
		defer func() {
			if err == nil && signed != nil {
				hold.finish(signed.TxID().String())
			} else {
				hold.discard()
			}
		}()
	}
	book, err := c.nativeMBook(ctx, v)
	if err != nil {
		return nil, err
	}
	budget := c.semi.Verifiers().Budget()
	limit := min(indexapi.MaxSignedTransactionBytes, budget.Bytes)
	slots := c.semi.Slots()
	seed, err := nativeOpening(0)
	if err != nil {
		return nil, err
	}
	defer clear(seed.Seed[:])
	var target txcore.Recipient
	if to := q.ToF; to != nil {
		if to.Universe != v.native.Universe || to.Owner == ([32]byte{}) || to.ViewPublicKey == ([32]byte{}) {
			return nil, indexapi.ErrRequest
		}
		target = txcore.Recipient{View: to.ViewPublicKey, OwnerRoot: to.Owner}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dest, fee := q.Target, new(big.Int)
	if selected && !exit && q.Gas == nil {
		dest = book.Context.Chain
		tier := txcore.TierTransparent
		if src.Output.SAssets != nil {
			tier = txcore.TierAssetHidden
			if src.Output.SAssets.IsNativeC() {
				tier = txcore.TierAmountHidden
			}
		}
		fee, err = txcore.FSelectionFee(book.View, id, tier)
		if err != nil {
			return nil, err
		}
	}
	signSelected := func(key *txcore.FullNativeCreationProof, input txcore.NativeFCreateInputs, open *txcore.SemiOpening, back *wire.TxOut) (*wire.NativeXAPFrame, error) {
		if _, e := w.nativeCreateSigner(key, limit); e != nil {
			return nil, e
		}
		var pay *txcore.SemiEntry
		if open != nil && len(q.Assets) == 1 {
			pay = &q.Assets[0]
			if rest, e := txcore.FPayRemainder(open.Assets, *pay, fee); e != nil || !exit && len(rest) == 0 {
				return nil, indexapi.ErrRequest
			}
		}
		out, change, data, proof, e := key.BuildFPayment(book.View, input, open, pay, src.Output.PkScript, dest, fee, slots, target, seed.Seed, keys.SenderRecovery)
		if change != nil {
			if back != nil {
				return nil, indexapi.ErrRequest
			}
			back = change
		}
		if e != nil {
			return nil, e
		}
		if e = ctx.Err(); e != nil {
			return nil, e
		}
		return w.signNativeCreate(book.View, slots, key, op, src, input.Semi, out, back, data, proof, limit)
	}
	switch {
	case q.Gas != nil && src.Full == nil && selected:
		return c.signPaidSelection(ctx, w, v, book, status, q, keys, target, seed.Seed)
	case q.Gas != nil && src.Full == nil:
		return c.fundNativeF(ctx, w, v, book, status, q, nil, keys, target, seed.Seed)
	case src.Output.SAssets == nil:
		width := len(src.Output.Assets)
		if selected {
			width = 1
		}
		conversion, e := p.KeysFor(width)
		if e != nil {
			return nil, indexapi.ErrUnsupported
		}
		if selected {
			var back *wire.TxOut
			if len(q.Assets) == 1 {
				_, back, e = nativeTExitParts(src.Output, q.Assets[0].Name, q.Assets[0].Amount)
				if e != nil {
					return nil, e
				}
			} else if len(src.Output.Assets) != 1 {
				return nil, indexapi.ErrUnsupported
			}
			if !exit {
				if back == nil {
					return nil, indexapi.ErrRequest
				}
				_, back, e = nativeTExitParts(back, wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}, fee)
				if e != nil || back == nil {
					return nil, indexapi.ErrRequest
				}
			}
			pub, e := txscript.NativeTFPayment(book.View.Context, op, src, back, fee)
			if e != nil {
				return nil, e
			}
			input := txcore.NativeFCreateInputs{Public: []txcore.FullNativePublicInput{pub}}
			return signSelected(conversion.SelectT, input, nil, back)
		}
		return w.BuildNativeTToF(book.View, slots, conversion.FromT, op, src, target, seed.Seed, keys.SenderRecovery, limit)
	case src.Full == nil:
		prev, e := c.semi.Previous(book.View, op, src)
		if e != nil {
			return nil, e
		}
		conversion, e := p.KeysFor(prev.Output.EntryCount)
		if e != nil {
			return nil, indexapi.ErrUnsupported
		}
		opened, e := openNativeM(book, status, op.Index, keys)
		if e != nil {
			return nil, e
		}
		defer clear(opened.Seed[:])
		if !exit && src.Output.SAssets.IsNativeC() && prev.Output.NativeTicker != "gas" {
			return nil, indexapi.ErrRequest
		}
		key := conversion.FromM
		if selected {
			if prev.Output.EntryCount != 1 && len(q.Assets) == 0 {
				return nil, indexapi.ErrUnsupported
			}
			key = conversion.SelectM
			if key == nil {
				return nil, indexapi.ErrUnsupported
			}
		}
		if src.Output.SAssets.IsCAnchor() {
			if !c.semi.UsesBaskets() || prev.ProofTier() != txcore.TierAmountHidden {
				return nil, indexapi.ErrUnsupported
			}
			key = conversion.SweepCredit
			if selected {
				key = conversion.SelectCredit
			}
		}
		if selected {
			input := txcore.NativeFCreateInputs{Semi: &prev}
			return signSelected(key, input, &opened, nil)
		}
		return w.buildNativeCreate(book.View, slots, key, op, src, &prev, &opened, target, seed.Seed, keys.SenderRecovery, limit)
	}
	if src.Full.ID != id {
		return nil, indexapi.ErrChanged
	}
	recv, err := keys.Recipient()
	if err != nil {
		return nil, err
	}
	opening, err := c.openNativeF(v, book.View, status, op.Index, keys.ViewSecret, recv.Owner)
	if err != nil {
		return nil, err
	}
	defer clear(opening.Seed[:])
	if opening.Rho != src.Full.Rho || len(opening.Assets) != src.Full.Entries {
		return nil, indexapi.ErrChanged
	}
	wide := txcore.FundedFKind(src.Full.Entries) == 0
	// The general local builder can sweep an F input to an addressed output.
	// Explicit allocations retain their existing physical change order.
	if q.ToM != nil && len(q.Assets) == 0 || burn || len(q.MoreInputs) != 0 || q.SatFee > 0 || len(q.Payments) > 0 || len(q.Additional) > 1 ||
		q.ToC != nil && len(q.Assets) == 0 && src.Full.Entries > 1 ||
		wide && (q.ToF != nil && q.Gas != nil || q.ToF == nil) {
		return c.mergeNativeF(ctx, w, v, book.View, src, opening, q, keys, txcore.BasketReceipt{Recipient: target, Seed: seed.Seed, Assets: q.Assets})
	}
	if q.Gas != nil {
		return c.fundNativeF(ctx, w, v, book, status, q, &opening, keys, target, seed.Seed)
	}
	src.Output, err = src.ProofF()
	if err != nil {
		return nil, err
	}
	if q.ToF != nil {
		var prior txcore.DevNativeFToFPrior
		if r := status.Registration; r != nil {
			original, e := chainhash.NewHashFromStr(r.XAP)
			if e != nil || original.String() != r.XAP || opening.Index != r.Index {
				return nil, indexapi.ErrChanged
			}
			gas := c.semi.Gas()
			prior = txcore.DevNativeFToFPrior{NativeOutput: id, Creation: txcore.BTCMixedFullCreationPriorFacts{
				OriginalOutput: envelope.OutPoint{Hash: *original, Index: r.Index}, Commitment: src.Full.Commitment, Rho: src.Full.Rho, EntryCount: src.Full.Entries,
				GasDeployment: txcore.NativeDeployment{HostChain: v.status.Chain, HostTxID: gas.Deployment.HostTxID}, GasPrecision: gas.Precision}}
		} else {
			prior, err = status.full[op.Index].DetachedSuccessorAt(id)
			if err != nil {
				return nil, err
			}
		}
		to := account.PlanNativeChain
		if exit {
			to = q.Target
		}
		payment, change, e := nativeFSplit(book.View, id, opening, q.Assets, exit)
		if e != nil {
			return nil, e
		}
		defer clear(change)
		if q.needsFChange(change) {
			return c.mergeNativeF(ctx, w, v, book.View, status.Outputs[op.Index], opening, q, keys, txcore.BasketReceipt{Recipient: target, Seed: seed.Seed, Assets: q.Assets})
		}
		second, e := q.secondFRecipient(v.native.Universe, opening.Recipient, change)
		if e != nil {
			return nil, e
		}
		recipients := []txcore.DevNativeFRecipient{{SpendChain: to, Recipient: target, Seed: seed.Seed, Assets: nativeFFields(payment)}}
		if len(change) != 0 {
			back, e := nativeOpening(1)
			if e != nil {
				return nil, e
			}
			defer clear(back.Seed[:])
			recipients = append(recipients, txcore.DevNativeFRecipient{SpendChain: account.PlanNativeChain, Recipient: second, Seed: back.Seed, Assets: nativeFFields(change)})
		}
		defer func() {
			for i := range recipients {
				clear(recipients[i].Seed[:])
				clear(recipients[i].Assets)
			}
		}()
		key := p.MoveKey(src.Full.Entries, len(payment), len(change), exit)
		if key == nil {
			return nil, indexapi.ErrUnsupported
		}
		signed, _, err = BuildNativeFPayment(key, book.View, prior, src.Output, slots, opening, keys, recipients)
		return signed, err
	}
	if len(q.Assets) > 0 {
		return c.payFromF(w, v, book.View, q, src, opening, keys, seed.Seed)
	}
	conversion, e := p.KeysFor(src.Full.Entries)
	if e != nil {
		return nil, indexapi.ErrUnsupported
	}
	lock, view, err := q.nativeFDestination(v)
	if err != nil {
		return nil, err
	}
	key := conversion.ToT
	if q.ToC != nil {
		if len(opening.Assets) != 1 || opening.Assets[0].Name.Ticker != "gas" {
			return nil, indexapi.ErrRequest
		}
		key = conversion.SweepC
	} else if q.ToM != nil {
		key = conversion.ToM
	}
	converted, _, err := BuildNativeFConversion(book.View, slots, key, *src.Full, src.Output, opening, keys, lock, view, seed.Seed)
	if err != nil {
		return nil, err
	}
	_, signed, err = parseNativePayment(converted.FullBytes(), v.native)
	return signed, err
}

func (q NativeFRequest) nativeFDestination(v nativeTView) ([]byte, [32]byte, error) {
	dest := q.ToT
	var view [32]byte
	if q.ToM != nil {
		dest, view = q.ToM.Address, q.ToM.View
	}
	lock, err := nativeLock(dest, 1)
	if err == nil && q.ToM != nil {
		err = accountbtc.CheckInvoice(nativeMContext(v), lock, view, q.ToM.Signature)
	}
	return lock, view, err
}

// Route a second payee with a separate remainder to the general
// allocation path. There all payees are debited before pricing change.
func (q NativeFRequest) needsFChange(rest []txcore.SemiEntry) bool {
	if len(q.Additional) == 0 {
		return false
	}
	if len(q.Additional) != 1 || len(q.Additional[0].Assets) != len(rest) {
		return true
	}
	for i, entry := range q.Additional[0].Assets {
		if entry.Name != rest[i].Name || entry.Amount == nil || entry.Amount.Cmp(rest[i].Amount) != 0 {
			return true
		}
	}
	return false
}

// A two-output proof has no third slot for change. An explicit second
// payee must receive exactly the remaining assets after paying the fee.
func (q NativeFRequest) secondFRecipient(universe [32]byte, self txcore.Recipient, rest []txcore.SemiEntry) (txcore.Recipient, error) {
	if len(q.Additional) == 0 {
		return self, nil
	}
	row := q.Additional[0]
	to := txcore.Recipient{OwnerRoot: row.ToF.Owner, View: row.ToF.ViewPublicKey}
	if row.ToF.Universe != universe || to.Validate() != nil || len(rest) == 0 || q.needsFChange(rest) {
		return txcore.Recipient{}, indexapi.ErrRequest
	}
	return to, nil
}

// An omitted amount sends every positive entry left after the fee.
// An explicit payment may produce the very same one-output transfer.
func nativeFSplit(v txcore.View, id envelope.OutPoint, opening txcore.FullNativeOpening, pay []txcore.SemiEntry, exit bool) ([]txcore.SemiEntry, []txcore.SemiEntry, error) {
	sweep := len(pay) == 0
	if exit && sweep {
		return fullEntries(opening).Assets, nil, nil
	}
	var rest basketAmounts
	var err error
	if sweep {
		rest = make(basketAmounts)
		err = rest.collect(fullEntries(opening).Assets)
	} else {
		rest, err = nativeFBalance(opening, pay)
	}
	if err != nil {
		return nil, nil, err
	}
	if exit {
		change, e := rest.remaining()
		return pay, change, e
	}
	record := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: v.Context.Chain, Entries: len(opening.Assets)}
	quote := func(outputs ...txcore.TieredFeeRecord) (*big.Int, error) {
		return v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, []envelope.OutPoint{id}, nativeSemiFeeInputs{id: record}, outputs, new(big.Int))
	}
	single, err := quote(record)
	if err != nil {
		return nil, nil, err
	}
	if sweep {
		all, e := nativeFAfterFee(rest, single)
		return all, nil, e
	}
	gas := nativeFCharge(single)[0].Name
	if amount := rest[gas]; amount != nil && amount.Cmp(single) == 0 {
		for name, value := range rest {
			if name != gas && value.Sign() != 0 {
				return nil, nil, indexapi.ErrRequest
			}
		}
		return pay, nil, nil
	}
	fee, err := quote(record, record)
	if err != nil {
		return nil, nil, err
	}
	change, err := nativeFAfterFee(rest, fee)
	return pay, change, err
}

func nativeFBalance(opening txcore.FullNativeOpening, pay []txcore.SemiEntry) (basketAmounts, error) {
	if len(pay) == 0 || len(pay) > len(opening.Assets) {
		return nil, indexapi.ErrUnsupported
	}
	rest := make(basketAmounts)
	for _, a := range opening.Assets {
		if len(a.Name.Ticker) > 16 {
			return nil, indexapi.ErrChanged
		}
		if err := rest.collect([]txcore.SemiEntry{{Name: a.Name, Amount: a.Amount}}); err != nil {
			return nil, err
		}
	}
	if err := rest.allocate(pay); err != nil {
		return nil, err
	}
	return rest, nil
}

func nativeFAfterFee(rest basketAmounts, fee *big.Int) ([]txcore.SemiEntry, error) {
	if err := rest.allocate(nativeFCharge(fee)); err != nil {
		return nil, err
	}
	change, err := rest.remaining()
	if err != nil {
		return nil, err
	}
	if len(change) == 0 {
		return nil, indexapi.ErrUnsupported
	}
	return change, nil
}

// Callers have authenticated the opening and validated u128 amounts.
func nativeFFields(group []txcore.SemiEntry) []txcore.FullNativeFields {
	rows := make([]txcore.FullNativeFields, len(group))
	for i, a := range group {
		copy(rows[i].Ticker[:], a.Name.Ticker)
		a.Amount.FillBytes(rows[i].Amount[:])
	}
	return rows
}

// BroadcastNativeF rechecks the exact signed original against the active
// parent, then uses the same single-submission endpoint as T and M.
func (c *IndexClient) BroadcastNativeF(ctx context.Context, signed *wire.NativeXAPFrame) (indexapi.BroadcastResponse, error) {
	var z indexapi.BroadcastResponse
	if signed == nil || c.semi.Full() == nil {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	raw := signed.FullBytes()
	tx, frame, err := parseNativePayment(raw, v.native)
	if err != nil || !txscript.PlanLocalF(tx) || frame.TxID() != signed.TxID() || frame.WitnessID() != signed.WitnessID() {
		return z, indexapi.ErrRequest
	}
	if _, _, _, err := c.verifyNativeT(ctx, v, tx, raw, v.heads.Native.Height+1, nil); err != nil {
		return z, err
	}
	return c.submitNative(ctx, v, raw, frame.TxID().String())
}
