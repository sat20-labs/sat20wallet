//go:build xapnative

package xap

import (
	"bytes"
	"maps"
	"math/big"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// PrepareNativeSemiTransfer builds an unsigned native M payment and its
// proof using one confirmed M note and a transparent GAS input. The caller
// still signs and publishes the exact returned Base.
func PrepareNativeSemiTransfer(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	private, gas txcore.SemiPrevious, lock, gasLock []byte, key, sender [32]byte,
	spend, next txcore.SemiOpening) (*wire.NativeXAPFrame, []byte, error) {
	recipient := NativeSemiRecipient{PkScript: lock, View: key, Opening: next}
	return prepareNativeSemiLocal(v, slots, prover, private, gas, gasLock, recipient, sender, &spend)
}

// PrepareNativeTToM proves a local M payment using two confirmed transparent
// inputs. GAS change returns to its input's payment script.
func PrepareNativeTToM(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	business, gas txcore.SemiPrevious, recipient NativeSemiRecipient,
	sender [32]byte) (*wire.NativeXAPFrame, []byte, error) {
	return prepareNativeSemiLocal(v, slots, prover, business, gas, gas.Output.PublicCondition, recipient, sender, nil)
}

func prepareNativeSemiLocal(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	source, gas txcore.SemiPrevious, gasLock []byte, recipient NativeSemiRecipient,
	sender [32]byte, spend *txcore.SemiOpening) (*wire.NativeXAPFrame, []byte, error) {
	return prepareNativeSemiPayment(v, slots, fixedNativeProof(prover), []nativeSemiInput{{source, spend}}, &gas, gasLock, []NativeSemiRecipient{recipient}, sender, nil, 1, false)
}

type NativeSemiRecipient struct {
	// T has a public script and assets but no encrypted recovery group.
	Transparent bool
	// C publishes the sole entry's ticker while keeping the amount private.
	PublicTicker bool
	PkScript     []byte
	View         [32]byte
	Opening      txcore.SemiOpening
}

// PrepareNativeSemiSplit constructs two local M payments and one T GAS
// change. Each recipient has a separate recovery group at its actual vout.
func PrepareNativeSemiSplit(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	private, gas txcore.SemiPrevious, gasLock []byte, recipients [2]NativeSemiRecipient,
	sender [32]byte, spend txcore.SemiOpening) (*wire.NativeXAPFrame, []byte, error) {
	return prepareNativeSemiPayment(v, slots, fixedNativeProof(prover), []nativeSemiInput{{private, &spend}}, &gas, gasLock, recipients[:], sender, nil, len(recipients), false)
}

// PrepareNativeSemiETHExit creates a fee-free, two-output D3 to the same
// Ethereum recipient. It carries the separate GAS basket to fund the next
// Ethereum transaction. The signed Full still needs ordinary node admission.
func PrepareNativeSemiETHExit(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	private, gas txcore.SemiPrevious, address [20]byte, key, sender [32]byte,
	spend, next txcore.SemiOpening) (*wire.NativeXAPFrame, []byte, error) {
	target, err := envelope.ChainTag(envelope.Ethereum, byte(v.Context.Chain))
	if err != nil {
		return nil, nil, err
	}
	gasCondition, err := txcore.EncodeEthereumEOACondition(target, address)
	if err != nil {
		return nil, nil, err
	}
	lock, err := xwire.EncodeXAPDescendD3Script(target, gasCondition)
	if err != nil {
		return nil, nil, err
	}
	return PrepareNativeSemiExit(v, slots, prover, private, gas, lock,
		[]NativeSemiRecipient{{PkScript: lock, View: key, Opening: next}}, sender, spend)
}

// PrepareNativeSemiBTCExit proves a DeAnchor to exact Bitcoin D3 routes.
// The wallet must reserve and authenticate the targets before signing.
func PrepareNativeSemiBTCExit(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	private, gas txcore.SemiPrevious, privateRoute, gasRoute []byte, key, sender [32]byte,
	spend, next txcore.SemiOpening) (*wire.NativeXAPFrame, []byte, error) {
	chain, id, err := xwire.ParseBTCXAPDescendD3TM(privateRoute)
	if err != nil || byte(chain) != byte(v.Context.Chain) {
		return nil, nil, indexapi.ErrRequest
	}
	gasChain, gasID, err := xwire.ParseBTCXAPDescendD3TM(gasRoute)
	if err != nil || gasChain != chain {
		return nil, nil, indexapi.ErrRequest
	}
	condition := xwire.AppendOutPoint(nil, id)
	gasCondition := xwire.AppendOutPoint(nil, gasID)
	lock, err := xwire.EncodeXAPDescendD3Script(chain, condition)
	if err != nil {
		return nil, nil, err
	}
	gasLock, err := xwire.EncodeXAPDescendD3Script(chain, gasCondition)
	if err != nil {
		return nil, nil, err
	}
	return PrepareNativeSemiExit(v, slots, prover, private, gas, gasLock,
		[]NativeSemiRecipient{{PkScript: lock, View: key, Opening: next}}, sender, spend)
}

// PrepareNativeSemiExit builds one native departure. Each recipient and the
// GAS output provide their own D3 script. The wallet authenticates the
// target outpoints before signing.
func PrepareNativeSemiExit(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	private, gas txcore.SemiPrevious, gasLock []byte, payments []NativeSemiRecipient,
	sender [32]byte, spend txcore.SemiOpening) (*wire.NativeXAPFrame, []byte, error) {
	if txscript.IsPayToTaproot(gasLock) {
		return nil, nil, indexapi.ErrRequest
	}
	return prepareNativeSemiPayment(v, slots, fixedNativeProof(prover), []nativeSemiInput{{private, &spend}}, &gas, gasLock, payments, sender, nil, len(payments), false)
}

// semiPaymentLock projects a local payment or an individual foreign D3.
func semiPaymentLock(chain uint32, script []byte) (uint32, []byte, error) {
	if txscript.IsPayToTaproot(script) {
		return chain, script, nil
	}
	dest, condition, err := xwire.ParsePaymentD3Script(script)
	if err != nil || byte(dest) != byte(chain) {
		return 0, nil, indexapi.ErrRequest
	}
	return dest, condition, nil
}

// A conversion preserves the entire basket, except for a public fee
// taken from its GAS. Never mutate a recovered opening or an input.
func nativeAfterFee(entries []txcore.SemiEntry, fee *big.Int) ([]txcore.SemiEntry, error) {
	if fee.Sign() == 0 {
		return entries, nil
	}
	for i, a := range entries {
		if a.Name.Ticker != "gas" {
			continue
		}
		if a.Amount == nil || a.Amount.Cmp(fee) < 0 {
			return nil, indexapi.ErrRequest
		}
		if a.Amount.Cmp(fee) == 0 {
			if len(entries) == 1 {
				return nil, indexapi.ErrRequest
			}
			return append(entries[:i:i], entries[i+1:]...), nil
		}
		out := append([]txcore.SemiEntry(nil), entries...)
		out[i].Amount = new(big.Int).Sub(a.Amount, fee)
		return out, nil
	}
	return nil, indexapi.ErrRequest
}

// Only the account profile currently supplies sats. The asset projection
// retains its original coordinates. Funding and change follow those rows.
type marketFunding struct {
	funding           *wire.TxOut
	payload           []*wire.TxOut
	base, result, fee *big.Int
}

type nativeSatFee struct {
	market *marketFunding
	points []wire.OutPoint
	change *wire.TxOut
	paid   int64
}

// Price the actual outputs. An exact GAS input needs no change.
// Never turn the difference into an unrequested tip.
func (s *nativeSatFee) quote(v txcore.View, ids []envelope.OutPoint, in nativeSemiFeeInputs,
	outputs []txcore.TieredFeeRecord, gas *txcore.SemiPrevious) (*big.Int, *big.Int, error) {
	if s != nil {
		row := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain}
		for _, op := range s.points {
			id := envelope.OutPoint{Hash: envelope.TxID(op.Hash), Index: op.Index}
			if _, dup := in[id]; dup {
				return nil, nil, indexapi.ErrRequest
			}
			ids = append(ids, id)
			in[id] = row
		}
		if s.change != nil {
			outputs = append(outputs, row)
		}
	}
	paid := new(big.Int)
	if s != nil {
		var err error
		paid, err = amount.RescaleExact(big.NewInt(s.paid), 0, int(v.Policy.Gas.Precision))
		if err != nil {
			return nil, nil, err
		}
	}
	price := func(out []txcore.TieredFeeRecord) (*big.Int, error) {
		fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, ids, in, out, new(big.Int))
		if err != nil {
			return nil, err
		}
		if s != nil && s.market != nil {
			if paid.Sign() != 0 || gas == nil {
				return nil, indexapi.ErrRequest
			}
			return fee.Add(fee, s.market.base), nil
		}
		if fee.Cmp(paid) <= 0 {
			return new(big.Int), nil
		}
		return fee.Sub(fee, paid), nil
	}
	fee, err := price(outputs)
	if err != nil || gas == nil {
		return fee, nil, err
	}
	funds := gas.Output.PublicAssets[0].Amount
	if s != nil && s.market != nil {
		funds = new(big.Int).Sub(funds, s.market.result)
	}
	if funds.Cmp(fee) == 0 {
		return fee, nil, nil
	}
	if funds.Cmp(fee) < 0 {
		return nil, nil, indexapi.ErrRequest
	}
	fee, err = price(append(outputs, in[gas.ID]))
	if err != nil {
		return nil, nil, err
	}
	if funds.Cmp(fee) <= 0 {
		return nil, nil, indexapi.ErrRequest
	}
	return fee, new(big.Int).Sub(funds, fee), nil
}

func (s *nativeSatFee) attach(inputs []*wire.TxIn, outputs []*wire.TxOut, prev []*txcore.SemiPrevious) ([]*wire.TxIn, []*wire.TxOut, []*txcore.SemiPrevious) {
	if s != nil {
		for _, op := range s.points {
			inputs = append(inputs, wire.NewTxIn(&op, nil, nil))
			prev = append(prev, nil)
		}
		if s.change != nil {
			outputs = append(outputs, s.change)
		}
	}
	return inputs, outputs, prev
}

// Single-layout builders keep the caller's supplied proof parameters.
func fixedNativeProof(p *txcore.SemiVerifier) func(txcore.SemiLayout) *txcore.SemiVerifier {
	if p == nil {
		return nil
	}
	return func(layout txcore.SemiLayout) *txcore.SemiVerifier {
		if p.Relation() != layout.Relation() {
			return nil
		}
		return p
	}
}

// The order here is the order of real asset inputs, including every M
// output selected by the holder. Only a public source has no opening.
type nativeSemiInput struct {
	prev    txcore.SemiPrevious
	opening *txcore.SemiOpening
}

func prepareNativeSemiPayment(v txcore.View, slots map[byte]uint32, lookup func(txcore.SemiLayout) *txcore.SemiVerifier,
	sources []nativeSemiInput, gas *txcore.SemiPrevious, gasLock []byte, payments []NativeSemiRecipient,
	sender [32]byte, sats *nativeSatFee, fixed int, burn bool) (*wire.NativeXAPFrame, []byte, error) {
	return assembleSemiPayment(singlePrivateMode, v, slots, lookup, sources, gas, gasLock, payments, sender, sats, fixed, burn)
}

func assembleSemiPayment(singleMode bool, v txcore.View, slots map[byte]uint32, lookup func(txcore.SemiLayout) *txcore.SemiVerifier,
	sources []nativeSemiInput, gas *txcore.SemiPrevious, gasLock []byte, payments []NativeSemiRecipient,
	sender [32]byte, sats *nativeSatFee, fixed int, burn bool) (*wire.NativeXAPFrame, []byte, error) {
	chain := v.Context.Chain
	if lookup == nil || !v.GasReady || len(sources) == 0 || fixed < 0 || fixed > len(payments) || len(payments)-fixed > 1 {
		return nil, nil, indexapi.ErrRequest
	}
	if gas != nil && (gas.Output.Tier != txcore.TierTransparent || gas.Output.SpendChain != chain ||
		len(gas.Output.PublicAssets) != 1 || gas.Output.PublicAssets[0].Ticker != "gas" ||
		gas.Output.PublicAssets[0].Amount == nil || !txscript.IsPayToTaproot(gas.Output.PublicCondition)) {
		return nil, nil, indexapi.ErrRequest
	}
	gasChain, gasCondition, err := semiPaymentLock(chain, gasLock)
	if err != nil || len(payments) == 0 {
		return nil, nil, indexapi.ErrRequest
	}
	exit := gasChain != chain
	if exit && (gas == nil || sats != nil) {
		return nil, nil, indexapi.ErrRequest
	}
	code, err := envelope.EncodeChainTag(chain)
	if err != nil || code[0] != envelope.SatoshiNet {
		return nil, nil, indexapi.ErrRequest
	}
	var ids []envelope.OutPoint
	var prev []*txcore.SemiPrevious
	in := make(nativeSemiFeeInputs)
	shape := txcore.Shape{Operation: envelope.Transfer}
	var spends map[envelope.OutPoint]txcore.SemiOpening
	var hasC, hasM bool
	for j := range sources {
		x := &sources[j]
		source := &x.prev
		if _, duplicate := in[source.ID]; duplicate || source.Output.SpendChain != chain || gas != nil && source.ID == gas.ID {
			return nil, nil, indexapi.ErrRequest
		}
		entries := source.Output.EntryCount
		if x.opening == nil {
			if source.Output.Tier != txcore.TierTransparent || len(source.Output.PublicAssets) == 0 ||
				!txscript.IsPayToTaproot(source.Output.PublicCondition) || exit ||
				!xwire.NativeCEnabled && (len(sources) != 1 || len(payments) != 1) {
				return nil, nil, indexapi.ErrRequest
			}
			entries = len(source.Output.PublicAssets)
		} else {
			if source.Output.Tier != txcore.TierAssetHidden || len(x.opening.Assets) != entries {
				return nil, nil, indexapi.ErrRequest
			}
			hasC = hasC || source.Output.NativeTicker != ""
			hasM = hasM || source.Output.NativeTicker == ""
			if spends == nil {
				spends = make(map[envelope.OutPoint]txcore.SemiOpening, len(sources))
				defer clear(spends)
			}
			spends[source.ID] = *x.opening
		}
		ids = append(ids, source.ID)
		prev = append(prev, source)
		in[source.ID] = txcore.TieredFeeRecord{Tier: source.Output.FeeTier(), SpendChain: chain, Entries: entries}
		shape.Inputs = append(shape.Inputs, entries)
	}
	outputFees := make([]txcore.TieredFeeRecord, 0, len(payments)+1)
	if gas != nil {
		ids = append(ids, gas.ID)
		prev = append(prev, gas)
		in[gas.ID] = txcore.TieredFeeRecord{Tier: gas.Output.Tier, SpendChain: chain, Entries: 1}
		shape.Inputs = append(shape.Inputs, 1)
	}
	openings := make([]txcore.SemiOpening, 0, len(payments))
	body := txcore.TieredTransfer{Context: v.Context, ExtraFee: new(big.Int)}
	for i, payment := range payments {
		if !payment.Transparent {
			hasC = hasC || payment.PublicTicker
			hasM = hasM || !payment.PublicTicker
		}
		if singleMode && hasC && hasM {
			return nil, nil, indexapi.ErrUnsupported
		}
		opening := payment.Opening
		if opening.Index != uint32(i) {
			return nil, nil, indexapi.ErrRequest
		}
		dest, lock, err := semiPaymentLock(chain, payment.PkScript)
		if err != nil || (dest != chain) != exit {
			return nil, nil, indexapi.ErrRequest
		}
		if payment.Transparent {
			if exit || payment.PublicTicker || payment.View != ([32]byte{}) || len(opening.Assets) == 0 || opening.Seed != ([32]byte{}) {
				return nil, nil, indexapi.ErrRequest
			}
			entries := len(opening.Assets)
			outputFees = append(outputFees, txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: chain, Entries: entries})
			shape.Outputs = append(shape.Outputs, entries)
			openings = append(openings, opening)
			body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: chain, PublicCondition: lock})
			continue
		}
		var commitment [32]byte
		switch dest >> 8 {
		case uint32(envelope.Bitcoin):
			id, err := xwire.ParseOutPointBytes(lock)
			if err != nil {
				return nil, nil, err
			}
			commitment = txcore.BTCSemiTargetPayment(id)
		case uint32(envelope.Ethereum):
			addr, _ := xwire.EthereumSemiAddress(lock)
			commitment = txcore.EthereumSemiLocalPayment(addr)
		default:
			commitment, err = txcore.BTCSemiPayment(lock)
			if err != nil {
				return nil, nil, err
			}
		}
		entries := len(opening.Assets)
		out := txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: dest,
			PaymentCommitment: commitment, EncryptionKey: payment.View}
		if payment.PublicTicker {
			if exit || entries != 1 || !xwire.NativeCEnabled || !xwire.NativeXAPTickerValid(opening.Assets[0].Name.Ticker) {
				return nil, nil, indexapi.ErrRequest
			}
			out.NativeTicker = opening.Assets[0].Name.Ticker
		}
		outputFees = append(outputFees, txcore.TieredFeeRecord{Tier: out.FeeTier(), SpendChain: dest, Entries: entries})
		shape.Outputs = append(shape.Outputs, entries)
		openings = append(openings, opening)
		body.Outputs = append(body.Outputs, out)
	}
	quote := new(big.Int)
	var rest *big.Int
	if exit {
		rest = gas.Output.PublicAssets[0].Amount
	} else {
		paidInFull := false
		// A private change consisting only of GAS can disappear. Price
		// the transaction without it first, just as for a T fee input.
		if gas == nil && fixed > 0 && len(openings) == fixed+1 && bytes.Equal(payments[fixed].PkScript, gasLock) {
			tail := openings[fixed].Assets
			if len(tail) == 1 && tail[0].Name.Ticker == "gas" && tail[0].Amount != nil {
				cost, _, e := sats.quote(v, ids, maps.Clone(in), outputFees[:fixed:fixed], nil)
				if e != nil {
					return nil, nil, e
				}
				if cost.Sign() > 0 && tail[0].Amount.Cmp(cost) == 0 {
					quote, paidInFull = cost, true
					outputFees, openings, payments = outputFees[:fixed], openings[:fixed], payments[:fixed]
					shape.Outputs, body.Outputs = shape.Outputs[:fixed], body.Outputs[:fixed]
				}
			}
		}
		if !paidInFull {
			quote, rest, err = sats.quote(v, ids, in, outputFees, gas)
			if err != nil {
				return nil, nil, err
			}
			if gas == nil && quote.Sign() != 0 {
				// The fee may only reduce the automatically computed
				// remainder or a sweep, never any explicitly approved amount.
				if len(openings) != fixed+1 || fixed > 0 && !bytes.Equal(payments[fixed].PkScript, gasLock) {
					return nil, nil, indexapi.ErrRequest
				}
				assets, err := nativeAfterFee(openings[fixed].Assets, quote)
				if err != nil {
					return nil, nil, err
				}
				openings[fixed].Assets = assets
				shape.Outputs[fixed], outputFees[fixed].Entries = len(assets), len(assets)
			}
		}
	}
	body.Fee = quote
	inputs := make([]*wire.TxIn, len(ids))
	for i, id := range ids {
		point := wire.OutPoint{Hash: chainhash.Hash(id.Hash), Index: id.Index}
		inputs[i] = wire.NewTxIn(&point, nil, nil)
		body.Inputs = append(body.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: inputs[i].Sequence})
	}
	// The verifier relation must match the final basket widths and
	// change outputs. Sat-only rows do not enter this projection.
	layout := txcore.SemiLayout{}
	for i, id := range ids {
		// A first spend opens the source increment. Later C spends
		// open a local basket. The fee tier is C in both cases.
		layout.Inputs = append(layout.Inputs, txcore.SemiInputLayout{Tier: prev[i].ProofTier(), Entries: in[id].Entries})
	}
	// Output indexes include public rows. Only private rows consume
	// recovery groups, so the two indexes may differ.
	private := make([]txcore.SemiOpening, 0, len(openings))
	defer func() { clear(private) }()
	for i, entry := range outputFees {
		if entry.Tier == txcore.TierTransparent {
			layout.Transparent = append(layout.Transparent, entry.Entries)
			for _, a := range openings[i].Assets {
				def, ok := v.NativeAssets[a.Name.Ticker]
				if !ok {
					return nil, nil, txcore.ErrUnavailable
				}
				if a.Name.Protocol != "xap" || a.Name.Type != "f" || a.Amount == nil || a.Amount.Sign() <= 0 {
					return nil, nil, indexapi.ErrRequest
				}
				body.Outputs[i].PublicAssets = append(body.Outputs[i].PublicAssets, txcore.TieredPublicAsset{Ticker: a.Name.Ticker, Precision: def.Precision, Amount: a.Amount})
			}
			continue
		}
		group := len(private)
		body.Outputs[i].Group = uint32(group)
		if entry.Tier == txcore.TierAmountHidden {
			layout.CGroups = append(layout.CGroups, group)
		}
		layout.Groups = append(layout.Groups, []int{entry.Entries})
		private = append(private, openings[i])
	}
	if len(private) == 0 && len(spends) == 0 {
		return nil, nil, indexapi.ErrRequest
	}
	var change txcore.TieredPublicAsset
	if rest != nil {
		shape.Outputs = append(shape.Outputs, 1)
		layout.Transparent = append(layout.Transparent, 1)
		change = gas.Output.PublicAssets[0]
		change.Amount = rest
		body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: gasChain, PublicCondition: gasCondition, PublicAssets: []txcore.TieredPublicAsset{change}})
	}
	prover := lookup(layout)
	if prover == nil {
		return nil, nil, indexapi.ErrUnsupported
	}
	budget := prover.Budget()
	sealed := body
	if len(private) > 0 {
		draft, err := txcore.EncodeSemiTransfer(v, body, shape, budget, sender, private)
		if err != nil {
			return nil, nil, err
		}
		sealed, err = txcore.DecodeTieredTransfer(draft, budget.Bytes)
		if err != nil {
			return nil, nil, err
		}
	}
	outputs := make([]*wire.TxOut, 0, len(payments)+1)
	for i, payment := range payments {
		desc := sealed.Outputs[i]
		if payment.Transparent {
			basket := make(wire.TxAssets, len(desc.PublicAssets))
			for j, a := range desc.PublicAssets {
				basket[j].Name = wire.AssetName{Protocol: "xap", Type: "f", Ticker: a.Ticker}
				basket[j].Amount.Precision = int(a.Precision)
				basket[j].Amount.Value = new(big.Int).Set(a.Amount)
			}
			outputs = append(outputs, wire.NewTxOut(0, basket, payment.PkScript))
			continue
		}
		recovery := sealed.Recovery[desc.Group]
		slot, err := xwire.ResolveChainSlot(slots, desc.SpendChain)
		if err != nil {
			return nil, nil, err
		}
		data := xwire.NativeXAPSemiOutputData{
			EntryCount: uint64(desc.EntryCount), EncryptionKey: desc.EncryptionKey, Commitment: desc.Commitment,
			Ephemeral: sealed.Ephemeral, Ciphertext: recovery.Ciphertext, Tag: recovery.Tag}
		var out *wire.TxOut
		if desc.NativeTicker != "" {
			out, err = xwire.NewNativeCOutput(payment.PkScript, slot, desc.NativeTicker, data, budget.Bytes)
		} else {
			out, err = xwire.NewNativeXAPSemiOutput(payment.PkScript, uint32(slot), data, budget.Bytes)
		}
		if err != nil {
			return nil, nil, err
		}
		outputs = append(outputs, out)
	}
	if rest != nil {
		gasOutput := wire.NewTxOut(0, wire.TxAssets{{Name: wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}}}, gasLock)
		gasOutput.Assets[0].Amount.Value, gasOutput.Assets[0].Amount.Precision = change.Amount, int(change.Precision)
		outputs = append(outputs, gasOutput)
	}
	inputs, outputs, prev = sats.attach(inputs, outputs, prev)
	if sats != nil && sats.market != nil {
		m := sats.market
		if burn || exit || len(outputs) == 0 || !outputs[0].Assets.Equal(m.funding.Assets) || quote.Cmp(m.fee) != 0 {
			return nil, nil, indexapi.ErrChanged
		}
		outputs[0] = m.funding
		outputs = append(outputs, m.payload...)
	}
	var data []byte
	if burn {
		if exit || len(sources) != 1 || fixed != 1 {
			return nil, nil, indexapi.ErrRequest
		}
		data, err = xwire.NativeBurnData(quote)
	} else {
		data, err = txcore.EncodeNativeTransferData(quote, new(big.Int))
	}
	if err != nil {
		return nil, nil, err
	}
	frame, err := wire.NewNativeXAPSpendBase(wire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: code}, wire.TxVersion,
		inputs, outputs, data, 0, min(budget.Bytes, indexapi.MaxSignedTransactionBytes))
	if err != nil {
		return nil, nil, err
	}
	var proof []byte
	if len(private) == 0 {
		proof, err = prover.ProveNativeSemiToTransparent(v, prev, frame.BaseBytes(), spends)
	} else {
		proof, err = prover.ProveNativeSemi(v, prev, frame.BaseBytes(), slots, spends, sender)
	}
	if err != nil {
		return nil, nil, err
	}
	return frame, proof, nil
}

type nativeSemiFeeInputs map[envelope.OutPoint]txcore.TieredFeeRecord

func (t nativeSemiFeeInputs) ResolveTieredFeeInput(id envelope.OutPoint) (txcore.TieredFeeRecord, error) {
	out, ok := t[id]
	if !ok {
		return out, txcore.ErrUnavailable
	}
	return out, nil
}
