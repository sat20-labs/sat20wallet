//go:build xapnative

package xap

import (
	"bytes"
	"math/big"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// BuildNativeFConversion sweeps the actual F basket to one local T, M or C
// recipient, deducting the tariff in GAS. The wallet supplies the paid F
// opening. The recipient uses a normal P2TR lock and an independent M view key.
func BuildNativeFConversion(v txcore.View, slots map[byte]uint32, prover *txcore.NativeFConversion,
	source txcore.NativeFSource, previous *snwire.TxOut, opening txcore.FullNativeOpening,
	owner *PersonalKeys, lock []byte, toView, seed [32]byte) (*snwire.NativeXAPSemiSpendFull, *big.Int, error) {
	defer clear(seed[:])
	if prover == nil || owner == nil || owner.Universe != v.Context.Universe || previous == nil ||
		!snscript.IsPayToTaproot(lock) || source.Entries != len(opening.Assets) {
		return nil, nil, indexapi.ErrRequest
	}
	tag, err := envelope.EncodeChainTag(v.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: tag}
	slot, err := xwire.ResolveChainSlot(slots, v.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	tier := txcore.TierTransparent
	var ticker string
	if opt, ok := txcore.NativeFToC.NativeFOption(source.Entries); ok && prover.Relation() == opt.Relation {
		if toView == ([32]byte{}) || opening.Assets[0].Name.Ticker != "gas" {
			return nil, nil, indexapi.ErrRequest
		}
		tier, ticker = txcore.TierAmountHidden, "gas"
	} else if toView != ([32]byte{}) {
		tier = txcore.TierAssetHidden
	}
	if singlePrivateMode && tier != txcore.TierTransparent {
		return nil, nil, indexapi.ErrUnsupported
	}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, []envelope.OutPoint{source.ID},
		nativeSemiFeeInputs{source.ID: {Tier: txcore.TierFullyHidden, SpendChain: v.Context.Chain, Entries: source.Entries}},
		[]txcore.TieredFeeRecord{{Tier: tier, SpendChain: v.Context.Chain, Entries: source.Entries}}, new(big.Int))
	if err != nil {
		return nil, nil, err
	}
	assets := make(snwire.TxAssets, len(opening.Assets))
	receipt := txcore.SemiOpening{Seed: seed}
	for i, a := range opening.Assets {
		if a.Amount == nil {
			return nil, nil, indexapi.ErrRequest
		}
		assets[i].Name = a.Name
		value := new(big.Int).Set(a.Amount)
		if a.Name.Ticker == "gas" {
			value.Sub(value, fee)
		}
		if value.Sign() <= 0 {
			return nil, nil, indexapi.ErrRequest
		}
		assets[i].Amount.Value, assets[i].Amount.Precision = value, int(a.Precision)
		receipt.Assets = append(receipt.Assets, txcore.SemiEntry{Name: a.Name, Amount: value})
	}
	id := snwire.OutPoint{Hash: snhash.Hash(source.ID.Hash), Index: source.ID.Index}
	in := snwire.NewTxIn(&id, nil, nil)
	out := snwire.NewTxOut(0, assets, lock)
	var assigned *txcore.SemiOpening
	budget := prover.Budget()
	if tier != txcore.TierTransparent {
		pay, err := txcore.BTCSemiPayment(lock)
		if err != nil {
			return nil, nil, err
		}
		body := txcore.TieredTransfer{Context: v.Context, Fee: fee, ExtraFee: new(big.Int),
			Inputs: []envelope.TxIn{{PreviousOutPoint: source.ID, Sequence: in.Sequence}},
			Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierAssetHidden, NativeTicker: ticker, SpendChain: v.Context.Chain,
				PaymentCommitment: pay, EncryptionKey: toView}},
		}
		shape := txcore.Shape{Inputs: []int{source.Entries}, Outputs: []int{len(assets)}}
		out, err = sealNativeFConvertM(v, body, shape, budget, owner.SenderRecovery, receipt, lock, slot)
		if err != nil {
			return nil, nil, err
		}
		assigned = &receipt
	}
	data, err := txcore.EncodeNativeMToTTxData(fee)
	if err != nil {
		return nil, nil, err
	}
	limit := min(budget.Bytes, indexapi.MaxSignedTransactionBytes)
	base, err := snwire.NewNativeXAPSpendBase(ctx, snwire.TxVersion, []*snwire.TxIn{in}, []*snwire.TxOut{out}, data, 0, limit)
	if err != nil {
		return nil, nil, err
	}
	prev := map[snwire.OutPoint]snscript.NativeXAPPrevout{id: {Output: previous}}
	full, err := proveNativeFConvert(nil, v, slots, prover, source, prev, opening, owner, assigned, base, ctx, slot, limit, fee)
	if err != nil {
		return nil, nil, err
	}
	return full, fee, nil
}

func sealNativeFConvertM(v txcore.View, body txcore.TieredTransfer, shape txcore.Shape, budget txcore.Budget,
	sender [32]byte, receipt txcore.SemiOpening, lock []byte, slot byte) (*snwire.TxOut, error) {
	draft, err := txcore.EncodeSemiTransfer(v, body, shape, budget, sender, []txcore.SemiOpening{receipt})
	if err != nil {
		return nil, err
	}
	sealed, err := txcore.DecodeTieredTransfer(draft, budget.Bytes)
	if err != nil {
		return nil, err
	}
	d, r := sealed.Outputs[receipt.Index], sealed.Recovery[0]
	data := xwire.NativeXAPSemiOutputData{
		EntryCount: uint64(d.EntryCount), EncryptionKey: d.EncryptionKey, Commitment: d.Commitment,
		Ephemeral: sealed.Ephemeral, Ciphertext: r.Ciphertext, Tag: r.Tag,
	}
	if d.NativeTicker != "" {
		return xwire.NewNativeCOutput(lock, slot, d.NativeTicker, data, budget.Bytes)
	}
	return xwire.NewNativeXAPSemiOutput(lock, uint32(slot), data, budget.Bytes)
}

func proveNativeFConvert(wallet *HostWallet, v txcore.View, slots map[byte]uint32, prover *txcore.NativeFConversion,
	source txcore.NativeFSource, prev map[snwire.OutPoint]snscript.NativeXAPPrevout, opening txcore.FullNativeOpening,
	owner *PersonalKeys, assigned *txcore.SemiOpening, base *snwire.NativeXAPFrame, ctx snwire.NativeXAPContext,
	slot byte, limit int, fee *big.Int) (*snwire.NativeXAPSemiSpendFull, error) {
	baseBytes := base.BaseBytes()
	inputs, err := snscript.PrepNativeFConvertInputs(baseBytes, ctx, prev, source, slot, limit)
	if err != nil {
		return nil, err
	}
	w, err := prover.ProveNativeFConversion(v, inputs, baseBytes, slots, opening, owner.SpendSecret, assigned, owner.SenderRecovery)
	if err != nil {
		return nil, err
	}
	return signNativeFConvert(wallet, v, slots, prover, source, prev, base, ctx, slot, limit, fee, w)
}

func signNativeFConvert(wallet *HostWallet, v txcore.View, slots map[byte]uint32, prover *txcore.NativeFConversion,
	source txcore.NativeFSource, prev map[snwire.OutPoint]snscript.NativeXAPPrevout, base *snwire.NativeXAPFrame,
	ctx snwire.NativeXAPContext, slot byte, limit int, fee *big.Int, w txcore.DevNativeFToFWitness) (*snwire.NativeXAPSemiSpendFull, error) {
	baseBytes := base.BaseBytes()
	var full *snwire.NativeXAPSemiSpendFull
	var err error
	if len(prev) == 1 {
		full, err = snwire.EncodeNativeXAPSemiSpendFull(baseBytes, []snwire.TxWitness{{w.AuthTag[:]}}, w.Proof[:], ctx, snwire.TxVersion, limit)
	} else {
		signer, ok := wallet.backend.(common.NativeFConvertWallet)
		if !ok {
			return nil, indexapi.ErrUnsupported
		}
		raw, signErr := signer.SignNativeFConvert(common.NativeFConvertSignRequest{
			NativeXAPSemiSignRequest: common.NativeXAPSemiSignRequest{
				NativeXAPTransparentSignRequest: common.NativeXAPTransparentSignRequest{
					Wallet: wallet.id, PublicKey: bytes.Clone(wallet.publicKey), Context: ctx, Base: baseBytes,
					TxID: base.TxID(), Previous: prev, HashType: snscript.SigHashDefault, MaxBytes: limit,
				},
				Proof: w.Proof[:], SpendSlot: slot,
			},
			AuthTag: w.AuthTag,
		})
		if signErr != nil {
			return nil, signErr
		}
		full, err = snwire.ParseNativeXAPSemiSpendFull(raw, ctx, snwire.TxVersion, limit)
	}
	if err != nil {
		return nil, err
	}
	if full.TxID() != base.TxID() || !bytes.Equal(full.BaseBytes(), baseBytes) {
		return nil, indexapi.ErrChanged
	}
	var actual snwire.MsgTx
	if err := actual.DeserializeBytes(full.FullBytes()); err != nil {
		return nil, err
	}
	checked, err := snscript.VerifyNativeFConversion(full.FullBytes(), &actual, ctx, prev,
		source.Rho, source.Entries, slots, v, prover)
	if err != nil {
		return nil, err
	}
	if checked.Cmp(fee) != 0 {
		return nil, indexapi.ErrChanged
	}
	return full, nil
}

// BuildNativeMToT pays a local transparent recipient from one M basket.
// The backend signs the actual previous P2TR lock after the wallet proves
// the opened assets match the exact, fee-paying transparent output.
func (w *HostWallet) BuildNativeMToT(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	source txcore.SemiPrevious, previous *snwire.TxOut, opening txcore.SemiOpening,
	lock []byte) (*snwire.NativeXAPSemiSpendFull, *big.Int, error) {
	if prover == nil || previous == nil || previous.SAssets == nil || !snscript.IsPayToTaproot(lock) ||
		source.Output.Tier != txcore.TierAssetHidden || len(opening.Assets) != source.Output.EntryCount {
		return nil, nil, indexapi.ErrRequest
	}
	slot, err := xwire.ResolveChainSlot(slots, v.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	tag, err := envelope.EncodeChainTag(v.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: tag}
	budget := prover.Budget()
	limit := min(budget.Bytes, indexapi.MaxSignedTransactionBytes)
	p, err := txcore.NativeSemiPrevious(source.ID, source.Context, source.Num, v.Context.Chain, slots, previous, limit)
	if err != nil || p.Output.Commitment != source.Output.Commitment || p.Output.FeeTier() != source.Output.FeeTier() {
		return nil, nil, indexapi.ErrChanged
	}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, []envelope.OutPoint{source.ID},
		nativeSemiFeeInputs{source.ID: {Tier: p.Output.FeeTier(), SpendChain: v.Context.Chain, Entries: source.Output.EntryCount}},
		[]txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: len(opening.Assets)}}, new(big.Int))
	if err != nil {
		return nil, nil, err
	}
	assets := make(snwire.TxAssets, len(opening.Assets))
	for i, a := range opening.Assets {
		terms, ok := v.NativeAssets[a.Name.Ticker]
		if !ok || a.Amount == nil {
			return nil, nil, txcore.ErrUnavailable
		}
		assets[i].Name = a.Name
		value := new(big.Int).Set(a.Amount)
		if a.Name.Ticker == "gas" {
			value.Sub(value, fee)
		}
		if value.Sign() <= 0 {
			return nil, nil, indexapi.ErrRequest
		}
		assets[i].Amount.Value, assets[i].Amount.Precision = value, int(terms.Precision)
	}
	point := snwire.OutPoint{Hash: snhash.Hash(source.ID.Hash), Index: source.ID.Index}
	data, err := txcore.EncodeNativeMToTTxData(fee)
	if err != nil {
		return nil, nil, err
	}
	base, err := snwire.NewNativeXAPSpendBase(ctx, snwire.TxVersion, []*snwire.TxIn{snwire.NewTxIn(&point, nil, nil)},
		[]*snwire.TxOut{snwire.NewTxOut(0, assets, lock)}, data, 0, limit)
	if err != nil {
		return nil, nil, err
	}
	proof, err := prover.ProveNativeSemiToTransparent(v, []*txcore.SemiPrevious{&p}, base.BaseBytes(),
		map[envelope.OutPoint]txcore.SemiOpening{source.ID: opening})
	if err != nil {
		return nil, nil, err
	}
	full, err := w.SignNativeXAPSemi(base, ctx, map[snwire.OutPoint]snscript.NativeXAPPrevout{point: {Output: previous}},
		snscript.SigHashDefault, proof, limit, slot)
	if err != nil {
		return nil, nil, err
	}
	return full, fee, nil
}

// BuildNativeFMixed constructs one local M or C payment and optional T
// change output, with one F opening and one ordinary T payment signature.
// The wallet provides both authenticated prevouts in the requested vin order.
func (w *HostWallet) BuildNativeFMixed(v txcore.View, slots map[byte]uint32, prover *txcore.NativeFConversion,
	source txcore.NativeFSource, previous map[snwire.OutPoint]snscript.NativeXAPPrevout, ordered [2]snwire.OutPoint,
	opening txcore.FullNativeOpening, owner *PersonalKeys, pay NativeSemiRecipient,
	change *snwire.TxOut) (*snwire.NativeXAPSemiSpendFull, *big.Int, error) {
	defer clear(pay.Opening.Seed[:])
	if singlePrivateMode {
		return nil, nil, indexapi.ErrUnsupported
	}
	if w == nil || nilWallet(w.backend) || w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId ||
		prover == nil || owner == nil || owner.Universe != v.Context.Universe || len(previous) != 2 ||
		pay.Opening.Index > 1 || !snscript.IsPayToTaproot(pay.PkScript) ||
		change == nil && (!xwire.NativeFEnabled || pay.Opening.Index != 0) ||
		change != nil && (change.Value != 0 || change.SAssets != nil || !snscript.IsPayToTaproot(change.PkScript)) {
		return nil, nil, indexapi.ErrRequest
	}
	tag, err := envelope.EncodeChainTag(v.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: tag}
	slot, err := xwire.ResolveChainSlot(slots, v.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	payment, err := txcore.BTCSemiPayment(pay.PkScript)
	if err != nil {
		return nil, nil, err
	}
	budget := prover.Budget()
	limit := min(budget.Bytes, indexapi.MaxSignedTransactionBytes)
	var sourceRows []envelope.OutPoint
	feeInputs := make(nativeSemiFeeInputs, len(ordered))
	var inputs []*snwire.TxIn
	body := txcore.TieredTransfer{Context: v.Context, ExtraFee: new(big.Int), Outputs: make([]txcore.TieredTransferOutput, 2)}
	shape := txcore.Shape{Inputs: make([]int, len(ordered)), Outputs: make([]int, 2)}
	for i, point := range ordered {
		out := previous[point].Output
		if out == nil {
			return nil, nil, indexapi.ErrRequest
		}
		id := envelope.OutPoint{Hash: envelope.TxID(point.Hash), Index: point.Index}
		tier, count := txcore.TierTransparent, len(out.Assets)
		if id == source.ID {
			tier, count = txcore.TierFullyHidden, source.Entries
		}
		feeInputs[id] = txcore.TieredFeeRecord{Tier: tier, SpendChain: v.Context.Chain, Entries: count}
		sourceRows = append(sourceRows, id)
		inputs = append(inputs, snwire.NewTxIn(&point, nil, nil))
		body.Inputs = append(body.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: inputs[i].Sequence})
		shape.Inputs[i] = count
	}
	var ticker string
	tier := txcore.TierAssetHidden
	if pay.PublicTicker {
		if !xwire.NativeFEnabled || source.Entries != 1 || pay.Opening.Index != 0 || len(pay.Opening.Assets) != 1 || !xwire.NativeXAPTickerValid(pay.Opening.Assets[0].Name.Ticker) {
			return nil, nil, indexapi.ErrRequest
		}
		ticker, tier = pay.Opening.Assets[0].Name.Ticker, txcore.TierAmountHidden
	}
	fees := []txcore.TieredFeeRecord{{Tier: tier, SpendChain: v.Context.Chain, Entries: len(pay.Opening.Assets)}}
	if change != nil {
		fees = append(fees, txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: len(change.Assets)})
		if pay.Opening.Index == 1 {
			fees[0], fees[1] = fees[1], fees[0]
		}
	} else {
		body.Outputs = body.Outputs[:1]
		shape.Outputs = shape.Outputs[:1]
	}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, sourceRows, feeInputs, fees, new(big.Int))
	if err != nil {
		return nil, nil, err
	}
	body.Fee = fee
	m := pay.Opening.Index
	body.Outputs[m] = txcore.TieredTransferOutput{NativeTicker: ticker, Tier: txcore.TierAssetHidden, SpendChain: v.Context.Chain,
		PaymentCommitment: payment, EncryptionKey: pay.View}
	shape.Outputs[m] = len(pay.Opening.Assets)
	if change != nil {
		public := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: change.PkScript}
		for _, a := range change.Assets {
			if a.Amount.Precision < 0 || a.Amount.Precision > 38 {
				return nil, nil, indexapi.ErrRequest
			}
			public.PublicAssets = append(public.PublicAssets, txcore.TieredPublicAsset{
				Ticker: a.Name.Ticker, Precision: uint8(a.Amount.Precision), Amount: a.Amount.Value,
			})
		}
		body.Outputs[1-m] = public
		shape.Outputs[1-m] = len(change.Assets)

	} else {
		// The independent input must be the exact fee. No recipient
		// amount can be reduced to make up a short payment.
		payer := previous[ordered[1]].Output
		if payer.SAssets != nil || len(payer.Assets) != 1 || payer.Assets[0].Name.Ticker != "gas" || payer.Assets[0].Amount.Value == nil || payer.Assets[0].Amount.Value.Cmp(fee) != 0 {
			return nil, nil, indexapi.ErrRequest
		}
	}
	sealed, err := sealNativeFConvertM(v, body, shape, budget, owner.SenderRecovery, pay.Opening, pay.PkScript, slot)
	if err != nil {
		return nil, nil, err
	}
	outputs := make([]*snwire.TxOut, len(body.Outputs))
	outputs[m] = sealed
	if change != nil {
		outputs[1-m] = change
	}
	data, err := txcore.EncodeNativeMToTTxData(fee)
	if err != nil {
		return nil, nil, err
	}
	base, err := snwire.NewNativeXAPSpendBase(ctx, snwire.TxVersion, inputs, outputs, data, 0, limit)
	if err != nil {
		return nil, nil, err
	}
	full, err := proveNativeFConvert(w, v, slots, prover, source, previous, opening, owner, &pay.Opening, base, ctx, slot, limit, fee)
	if err != nil {
		return nil, nil, err
	}
	return full, fee, nil
}
