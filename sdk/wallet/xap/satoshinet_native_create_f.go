//go:build xapnative

package xap

import (
	"bytes"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// BuildNativeTToF creates an F receipt and signs the actual T input with the
// selected host account. The caller authenticates the prevout and deployment
// view. The returned Full can be sent through ordinary Indexer publication.
func (w *HostWallet) BuildNativeTToF(v txcore.View, slots map[byte]uint32, prover *txcore.FullNativeCreationProof,
	id snwire.OutPoint, prev snscript.NativeXAPPrevout, recipient txcore.Recipient, seed, sender [32]byte,
	limit int) (*snwire.NativeXAPFrame, error) {
	defer clear(seed[:])
	defer clear(sender[:])
	return w.buildNativeCreate(v, slots, prover, id, prev, nil, nil, recipient, seed, sender, limit)
}

// BuildNativeMToF uses the wallet's recovered M opening and actual P2TR key.
// birth and ordinal come from the verified predecessor's origin.
func (w *HostWallet) BuildNativeMToF(v txcore.View, slots map[byte]uint32, prover *txcore.FullNativeCreationProof,
	id snwire.OutPoint, prev *snwire.TxOut, birth envelope.Context, ordinal uint32, opening txcore.SemiOpening,
	recipient txcore.Recipient, seed, sender [32]byte, limit int) (*snwire.NativeXAPFrame, error) {
	defer clear(seed[:])
	defer clear(sender[:])
	if singlePrivateMode {
		return nil, indexapi.ErrUnsupported
	}
	p, err := txcore.NativeSemiPrevious(envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index},
		birth, ordinal, v.Context.Chain, slots, prev, limit)
	if err != nil {
		return nil, err
	}
	return w.buildNativeCreate(v, slots, prover, id, snscript.NativeXAPPrevout{Output: prev}, &p, &opening, recipient, seed, sender, limit)
}

func (w *HostWallet) buildNativeCreate(v txcore.View, slots map[byte]uint32, prover *txcore.FullNativeCreationProof,
	id snwire.OutPoint, prev snscript.NativeXAPPrevout, semi *txcore.SemiPrevious, opening *txcore.SemiOpening,
	recipient txcore.Recipient, seed, sender [32]byte, limit int) (*snwire.NativeXAPFrame, error) {
	defer clear(seed[:])
	defer clear(sender[:])
	if _, err := w.nativeCreateSigner(prover, limit); err != nil {
		return nil, err
	}
	slot, err := xwire.ResolveChainSlot(slots, v.Context.Chain)
	if err != nil {
		return nil, err
	}
	var out *snwire.TxOut
	var data, proof []byte
	if semi == nil {
		source, e := snscript.NativeTToFPrevious(v.Context, id, prev)
		if e != nil {
			return nil, e
		}
		out, data, proof, err = prover.BuildNativeTToF(v, source, slot, recipient, seed, sender)
	} else {
		out, data, proof, err = prover.BuildNativeMToF(v, *semi, *opening, slot, recipient, seed, sender)
	}
	if err != nil {
		return nil, err
	}
	return w.signNativeCreate(v, slots, prover, id, prev, semi, out, nil, data, proof, limit)
}

func (w *HostWallet) nativeCreateSigner(prover *txcore.FullNativeCreationProof, limit int) (common.NativeToFWallet, error) {
	if w == nil || nilWallet(w.backend) || prover == nil || limit <= 0 ||
		limit > indexapi.MaxSignedTransactionBytes || w.backend.GetWalletId() != w.id ||
		w.backend.GetSubAccount() != w.id.SubAccountId {
		return nil, indexapi.ErrRequest
	}
	signer, ok := w.backend.(common.NativeToFWallet)
	if !ok {
		return nil, indexapi.ErrUnsupported
	}
	return signer, nil
}

// Use the same reviewed Base and P2TR signature for a local F creation
// and a direct foreign F receipt. The verified input selects the key.
func (w *HostWallet) signNativeCreate(v txcore.View, slots map[byte]uint32, prover *txcore.FullNativeCreationProof,
	id snwire.OutPoint, prev snscript.NativeXAPPrevout, semi *txcore.SemiPrevious, out, back *snwire.TxOut, data, proof []byte, limit int) (*snwire.NativeXAPFrame, error) {
	signer, err := w.nativeCreateSigner(prover, limit)
	if err != nil {
		return nil, err
	}
	slot, err := xwire.ResolveChainSlot(slots, v.Context.Chain)
	if err != nil {
		return nil, err
	}
	tag, err := envelope.EncodeChainTag(v.Context.Chain)
	if err != nil {
		return nil, err
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: tag}
	outputs := []*snwire.TxOut{out}
	if back != nil {
		outputs = append(outputs, back)
	}
	base, err := snwire.NewNativeXAPSpendBase(ctx, snwire.TxVersion,
		[]*snwire.TxIn{snwire.NewTxIn(&id, nil, nil)}, outputs, data, 0, limit)
	if err != nil {
		return nil, err
	}
	raw, err := signer.SignNativeToF(common.NativeToFSignRequest{
		NativeXAPTransparentSignRequest: common.NativeXAPTransparentSignRequest{
			Wallet: w.id, PublicKey: bytes.Clone(w.publicKey), Context: ctx, Base: base.BaseBytes(),
			TxID: base.TxID(), Previous: map[snwire.OutPoint]snscript.NativeXAPPrevout{id: prev},
			HashType: snscript.SigHashDefault, MaxBytes: limit,
		},
		Proof: proof, SpendSlot: slot,
	})
	if err != nil {
		return nil, err
	}
	_, full, err := snwire.ParseNativeXAPSpendFull(raw, ctx, snwire.TxVersion, limit)
	if err != nil {
		return nil, err
	}
	if full.TxID() != base.TxID() || !bytes.Equal(full.BaseBytes(), base.BaseBytes()) {
		return nil, indexapi.ErrChanged
	}
	if semi == nil {
		_, _, err = snscript.VerifyNativeTToF(raw, ctx, full.TxID(), full.WitnessID(), v, prev, slots, prover, limit)
	} else {
		_, _, err = snscript.VerifyNativeMToF(raw, ctx, full.TxID(), full.WitnessID(), v, prev, semi.Context, semi.Num, slots, prover, limit)
	}
	if err != nil {
		return nil, err
	}
	return full, nil
}
