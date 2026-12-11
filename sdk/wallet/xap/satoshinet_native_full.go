//go:build xapnative

package xap

import (
	"bytes"
	"fmt"
	"math/big"

	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// BuildDevNativeFMove constructs one native F sweep using a startup-loaded
// relation and local wallet capabilities. The caller authenticates the
// registry, predecessor, receiving slot and height in one held chain view.
// Successful construction and local proof verification do not imply admission.
func BuildDevNativeFMove(params *txcore.DevNativeFToFParameters, view txcore.View,
	prior txcore.DevNativeFToFPrior, previous *snwire.TxOut, slot byte,
	opening txcore.FullNativeOpening, owner *PersonalKeys, recipient txcore.Recipient,
	seed [32]byte) (*snwire.NativeXAPFrame, *big.Int, error) {
	defer clear(seed[:])
	return BuildNativeFPayment(params, view, prior, previous, map[byte]uint32{slot: view.Context.Chain}, opening, owner,
		[]txcore.DevNativeFRecipient{{SpendChain: view.Context.Chain, Recipient: recipient, Seed: seed}})
}

// BuildNativeFPayment signs one SatoshiNet payment from an authenticated
// F predecessor. The recipients select a local payment, a split or a D3 exit.
func BuildNativeFPayment(params *txcore.DevNativeFToFParameters, view txcore.View,
	prior txcore.DevNativeFToFPrior, previous *snwire.TxOut, slots map[byte]uint32,
	opening txcore.FullNativeOpening, owner *PersonalKeys, recipients []txcore.DevNativeFRecipient) (*snwire.NativeXAPFrame, *big.Int, error) {
	slot, err := xwire.ResolveChainSlot(slots, view.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	if params == nil || owner == nil || owner.Universe != view.Context.Universe || previous == nil {
		return nil, nil, indexapi.ErrRequest
	}
	budget := min(params.Budget().Bytes, indexapi.MaxSignedTransactionBytes)
	tag, err := envelope.EncodeChainTag(view.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	ctx := snwire.NativeXAPContext{Universe: view.Context.Universe, ExecChain: tag}
	prev := snwire.OutPoint{Hash: snhash.Hash(prior.NativeOutput.Hash), Index: prior.NativeOutput.Index}
	want, err := params.PreviousCommitment(view, prior)
	if err != nil {
		return nil, nil, fmt.Errorf("native F move: authenticate predecessor: %w", err)
	}
	got, err := snwire.ExtractNativeXAPFullLock(previous.PkScript)
	if err != nil || got != want {
		return nil, nil, indexapi.ErrChanged
	}
	if _, err := snwire.EncodeNativeXAPFullLocalOutput(previous, slot, budget); err != nil {
		return nil, nil, err
	}
	outs, data, err := params.BuildOutputs(view, prior, opening, owner.SpendSecret, owner.SenderRecovery, recipients)
	if err != nil {
		return nil, nil, fmt.Errorf("native F recipient outputs: %w", err)
	}
	outputs := make([]*snwire.TxOut, len(outs))
	owners := make([]txcore.Recipient, len(outs))
	for i, o := range outs {
		dest, err := xwire.ResolveChainSlot(slots, o.SpendChain)
		if err != nil {
			return nil, nil, err
		}
		out, err := snwire.NewNativeXAPFullLocalOutput(o.Commitment, dest, o.Recovery)
		if err != nil {
			return nil, nil, err
		}
		if o.SpendChain != view.Context.Chain {
			out.PkScript, err = xwire.FullD3Script(o.SpendChain, o.Commitment)
			if err != nil {
				return nil, nil, err
			}
		}
		outputs[i], owners[i] = out, recipients[i].Recipient
	}
	base, err := snwire.NewNativeXAPSpendBase(ctx, snwire.TxVersion, []*snwire.TxIn{snwire.NewTxIn(&prev, nil, nil)}, outputs, data, 0, budget)
	if err != nil {
		return nil, nil, err
	}
	digest, err := snscript.CalcDevNativeXAPFullMoveSignatureHash(base.BaseBytes(), ctx, prev, slot, previous, 0, snscript.SigHashDefault, budget)
	if err != nil {
		return nil, nil, err
	}
	if len(digest) != 32 {
		return nil, nil, indexapi.ErrChanged
	}
	witness, err := params.ProveOutputs(view, prior, outs, data, [32]byte(digest), opening, owner.SpendSecret, owner.SenderRecovery, owners)
	if err != nil {
		return nil, nil, err
	}
	msg, _, err := snwire.ParseNativeFBase(base.BaseBytes(), ctx, prev, slot, budget)
	if err != nil {
		return nil, nil, err
	}
	msg.TxIn[0].Witness = snwire.TxWitness{witness.AuthTag[:], witness.Proof[:]}
	full, err := snwire.EncodeNativeXAPSpendFull(msg, ctx, snwire.TxVersion, budget)
	if err != nil {
		return nil, nil, err
	}
	fee, _, err := NativeFSuccessors(params, view, prior, previous, slots, full)
	if err != nil {
		return nil, nil, err
	}
	var tx snwire.MsgTx
	if err := tx.DeserializeBytes(full.FullBytes()); err != nil {
		return nil, nil, err
	}
	var round bytes.Buffer
	if err := tx.Serialize(&round); err != nil {
		return nil, nil, err
	}
	if tx.TxHash() != full.TxID() || tx.WitnessHash() != full.WitnessID() ||
		!bytes.Equal(round.Bytes(), full.FullBytes()) {
		return nil, nil, indexapi.ErrChanged
	}
	return full, fee, nil
}

// NativeFSuccessors checks the exact native frame and binds the proof to the
// previous lock and every created output. Inclusion and maturity come from the ledger.
func NativeFSuccessors(params *txcore.DevNativeFToFParameters, v txcore.View, prior txcore.DevNativeFToFPrior,
	prev *snwire.TxOut, slots map[byte]uint32, frame *snwire.NativeXAPFrame) (*big.Int, []txcore.DevVerifiedNativeFOutput, error) {
	if frame == nil || params == nil || prev == nil {
		return nil, nil, indexapi.ErrRequest
	}
	slot, err := xwire.ResolveChainSlot(slots, v.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	tag, err := xwire.EncodeChainTag(v.Context.Chain)
	if err != nil {
		return nil, nil, err
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: tag}
	id := snwire.OutPoint{Hash: snhash.Hash(prior.NativeOutput.Hash), Index: prior.NativeOutput.Index}
	limit := params.Budget().Bytes
	msg, actual, err := snwire.ParseNativeXAPSpendFull(frame.FullBytes(), ctx, snwire.TxVersion, limit)
	if err != nil || actual.TxID() != frame.TxID() || !msg.IsNativeXAPFullMove() || msg.TxIn[0].PreviousOutPoint != id {
		return nil, nil, indexapi.ErrRequest
	}
	want, err := params.PreviousCommitment(v, prior)
	if err != nil {
		return nil, nil, err
	}
	got, err := snwire.ExtractNativeXAPFullLock(prev.PkScript)
	if err != nil || want != got {
		return nil, nil, indexapi.ErrChanged
	}
	digest, err := snscript.CalcDevNativeXAPFullMoveSignatureHash(frame.BaseBytes(), ctx, id, slot, prev, 0, snscript.SigHashDefault, limit)
	if err != nil || len(digest) != 32 {
		return nil, nil, indexapi.ErrRequest
	}
	outs, err := txcore.NativeFOutputs(v.Context, slots, msg.TxOut)
	if err != nil {
		return nil, nil, err
	}
	_, data, _ := msg.NativeXAPFields()
	stack := msg.TxIn[0].Witness
	if len(stack[0]) != 32 {
		return nil, nil, indexapi.ErrRequest
	}
	return params.VerifyOutputs(v, prior, outs, data, [32]byte(digest), txcore.DevNativeFToFWitness{AuthTag: [32]byte(stack[0]), Proof: [128]byte(stack[1])})
}
