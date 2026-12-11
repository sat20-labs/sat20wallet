//go:build xapnative

package xap

import (
	"math/big"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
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
	return prepareNativeSemiPayment(v, slots, prover, source, gas, gasLock, []NativeSemiRecipient{recipient}, sender, spend)
}

type NativeSemiRecipient struct {
	PkScript []byte
	View     [32]byte
	Opening  txcore.SemiOpening
}

// PrepareNativeSemiSplit constructs two local M payments and one T GAS
// change. Each recipient has a separate recovery group at its actual vout.
func PrepareNativeSemiSplit(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	private, gas txcore.SemiPrevious, gasLock []byte, recipients [2]NativeSemiRecipient,
	sender [32]byte, spend txcore.SemiOpening) (*wire.NativeXAPFrame, []byte, error) {
	return prepareNativeSemiPayment(v, slots, prover, private, gas, gasLock, recipients[:], sender, &spend)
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
	return prepareNativeSemiPayment(v, slots, prover, private, gas, gasLock, payments, sender, &spend)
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

func prepareNativeSemiPayment(v txcore.View, slots map[byte]uint32, prover *txcore.SemiVerifier,
	source, gas txcore.SemiPrevious, gasLock []byte, payments []NativeSemiRecipient,
	sender [32]byte, spend *txcore.SemiOpening) (*wire.NativeXAPFrame, []byte, error) {
	chain := v.Context.Chain
	if prover == nil || !v.GasReady ||
		gas.Output.Tier != txcore.TierTransparent || source.Output.SpendChain != chain || gas.Output.SpendChain != chain ||
		len(gas.Output.PublicAssets) != 1 || gas.Output.PublicAssets[0].Ticker != "gas" ||
		gas.Output.PublicAssets[0].Amount == nil || !txscript.IsPayToTaproot(gas.Output.PublicCondition) {
		return nil, nil, indexapi.ErrRequest
	}
	gasChain, gasCondition, err := semiPaymentLock(chain, gasLock)
	if err != nil || len(payments) == 0 {
		return nil, nil, indexapi.ErrRequest
	}
	exit := gasChain != chain
	entries := source.Output.EntryCount
	var spends map[envelope.OutPoint]txcore.SemiOpening
	if spend == nil {
		if source.Output.Tier != txcore.TierTransparent || len(source.Output.PublicAssets) != 1 ||
			!txscript.IsPayToTaproot(source.Output.PublicCondition) || exit || len(payments) != 1 {
			return nil, nil, indexapi.ErrRequest
		}
		entries = 1
	} else {
		if source.Output.Tier != txcore.TierAssetHidden {
			return nil, nil, indexapi.ErrRequest
		}
		spends = map[envelope.OutPoint]txcore.SemiOpening{source.ID: *spend}
	}
	code, err := envelope.EncodeChainTag(chain)
	if err != nil || code[0] != envelope.SatoshiNet {
		return nil, nil, indexapi.ErrRequest
	}
	ids := []envelope.OutPoint{source.ID, gas.ID}
	in := nativeSemiFeeInputs{
		source.ID: {Tier: source.Output.Tier, SpendChain: chain, Entries: entries},
		gas.ID:    {Tier: gas.Output.Tier, SpendChain: chain, Entries: 1},
	}
	outputFees := make([]txcore.TieredFeeRecord, 0, len(payments)+1)
	shape := txcore.Shape{Operation: envelope.Transfer, Inputs: []int{entries, 1}}
	openings := make([]txcore.SemiOpening, 0, len(payments))
	body := txcore.TieredTransfer{Context: v.Context, ExtraFee: new(big.Int)}
	for i, payment := range payments {
		opening := payment.Opening
		if opening.Index != uint32(i) {
			return nil, nil, indexapi.ErrRequest
		}
		dest, lock, err := semiPaymentLock(chain, payment.PkScript)
		if err != nil || (dest != chain) != exit {
			return nil, nil, indexapi.ErrRequest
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
		outputFees = append(outputFees, txcore.TieredFeeRecord{Tier: txcore.TierAssetHidden, SpendChain: dest, Entries: entries})
		shape.Outputs = append(shape.Outputs, entries)
		openings = append(openings, opening)
		body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: dest,
			PaymentCommitment: commitment, EncryptionKey: payment.View, Group: uint32(i)})
	}
	outputFees = append(outputFees, txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: gasChain, Entries: 1})
	shape.Outputs = append(shape.Outputs, 1)
	quote := new(big.Int)
	if !exit {
		quote, err = v.Policy.QuoteTiered(envelope.Transfer, chain, v.Height, ids, in, outputFees, body.ExtraFee)
		if err != nil {
			return nil, nil, err
		}
	}
	change := gas.Output.PublicAssets[0]
	change.Amount = new(big.Int).Sub(change.Amount, quote)
	if change.Amount.Sign() <= 0 {
		return nil, nil, indexapi.ErrRequest
	}
	body.Fee = quote
	inputs := make([]*wire.TxIn, len(ids))
	for i, id := range ids {
		point := wire.OutPoint{Hash: chainhash.Hash(id.Hash), Index: id.Index}
		inputs[i] = wire.NewTxIn(&point, nil, nil)
		body.Inputs = append(body.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: inputs[i].Sequence})
	}
	body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent,
		SpendChain: gasChain, PublicCondition: gasCondition, PublicAssets: []txcore.TieredPublicAsset{change}})
	budget := prover.Budget()
	draft, err := txcore.EncodeSemiTransfer(v, body, shape, budget, sender, openings)
	if err != nil {
		return nil, nil, err
	}
	sealed, err := txcore.DecodeTieredTransfer(draft, budget.Bytes)
	if err != nil {
		return nil, nil, err
	}
	outputs := make([]*wire.TxOut, 0, len(payments)+1)
	for i, payment := range payments {
		desc, recovery := sealed.Outputs[i], sealed.Recovery[i]
		slot, err := xwire.ResolveChainSlot(slots, desc.SpendChain)
		if err != nil {
			return nil, nil, err
		}
		out, err := xwire.NewNativeXAPSemiOutput(payment.PkScript, uint32(slot), xwire.NativeXAPSemiOutputData{
			EntryCount: uint64(desc.EntryCount), EncryptionKey: desc.EncryptionKey, Commitment: desc.Commitment,
			Ephemeral: sealed.Ephemeral, Ciphertext: recovery.Ciphertext, Tag: recovery.Tag,
		}, budget.Bytes)
		if err != nil {
			return nil, nil, err
		}
		outputs = append(outputs, out)
	}
	gasOutput := wire.NewTxOut(0, wire.TxAssets{{Name: wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}}}, gasLock)
	gasOutput.Assets[0].Amount.Value, gasOutput.Assets[0].Amount.Precision = change.Amount, int(change.Precision)
	outputs = append(outputs, gasOutput)
	data, err := txcore.EncodeNativeTransferData(quote, new(big.Int))
	if err != nil {
		return nil, nil, err
	}
	frame, err := wire.NewNativeXAPSpendBase(wire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: code}, wire.TxVersion,
		inputs, outputs, data, 0, min(budget.Bytes, indexapi.MaxSignedTransactionBytes))
	if err != nil {
		return nil, nil, err
	}
	proof, err := prover.ProveNativeSemi(v, []*txcore.SemiPrevious{&source, &gas}, frame.BaseBytes(), slots, spends, sender)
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
