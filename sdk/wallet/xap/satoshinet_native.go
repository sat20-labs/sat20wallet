package xap

import (
	"bytes"
	"context"
	"errors"
	"math/big"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// ETHDeAnchorOutput reads a transparent ETH payment from its signed
// SatoshiNet transaction. The recipient can get full from a node or the
// sender. The accepted native TxID commits to the output's complete Base.
func (c *IndexClient) ETHDeAnchorOutput(ctx context.Context, q indexapi.Query,
	eth uint32, id wire.OutPoint, full []byte) (*wire.TxOut, error) {
	if c == nil || ctx == nil || q.Scope.Normalized() != indexapi.Live || eth>>8 != uint32(envelope.Ethereum) {
		return nil, indexapi.ErrRequest
	}
	q, status, err := c.pin(ctx, q)
	if err != nil {
		return nil, err
	}
	sn, err := envelope.ChainTag(envelope.SatoshiNet, byte(eth))
	if err != nil {
		return nil, err
	}
	if _, ok := q.ExpectedView.Tip(eth); !ok {
		return nil, indexapi.ErrUnsupported
	}
	universe, err := indexapi.ParseID(status.Identity.Universe)
	if err != nil {
		return nil, err
	}
	budget, _, _, _, err := status.Identity.Binding()
	if err != nil {
		return nil, err
	}
	native := wire.NativeXAPContext{Universe: universe, ExecChain: [2]byte{byte(envelope.SatoshiNet), byte(eth)}}
	tx, frame, err := wire.ParseNativeXAPTransparentFull(full, native, wire.TxVersion, min(budget.Bytes, indexapi.MaxSignedTransactionBytes))
	if err != nil || frame.TxID() != id.Hash || uint64(id.Index) >= uint64(len(tx.TxOut)) || !txscript.NativeTransparentD3(tx) {
		return nil, indexapi.ErrRequest
	}
	if _, ok := txscript.NativeETHExportLock(byte(eth), tx.TxOut[id.Index]); !ok {
		return nil, indexapi.ErrRequest
	}
	origin, err := c.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: id.Hash.String()})
	if err != nil {
		return nil, err
	}
	if origin.System || origin.Chain != sn || origin.HostTxID != id.Hash.String() {
		return nil, indexapi.ErrChanged
	}
	if !q.ExpectedView.MatureBlock(sn, origin.Block) {
		return nil, indexapi.ErrNotReady
	}
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: q, Chain: eth, IDs: []string{id.String()}}); err != nil {
		return nil, err
	}
	return tx.TxOut[id.Index], nil
}

// PrepareNativeTransfer builds a transparent SatoshiNet payment from the
// selected inputs and reviewed outputs. Supply the actual prevouts and fixed
// GAS deployment from the same parent view and its candidate block height.
func PrepareNativeTransfer(ctx wire.NativeXAPContext, height uint64,
	inputs []*wire.TxIn, outputs []*wire.TxOut, previous map[wire.OutPoint]txscript.NativeXAPPrevout,
	fixedGas *txscript.NativeXAPRegisteredAsset, gasFee, extraFee *big.Int, lockTime uint32, maxBytes int) (*wire.NativeXAPFrame, error) {
	if maxBytes <= 0 || maxBytes > indexapi.MaxSignedTransactionBytes {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	data, err := txcore.EncodeNativeTransferData(gasFee, extraFee)
	if err != nil {
		return nil, err
	}
	base, err := wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion, inputs, outputs, data, lockTime, maxBytes)
	if err != nil {
		return nil, err
	}
	tx, _, err := wire.ParseNativeXAPTransparentBase(base.BaseBytes(), ctx, wire.TxVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	if _, _, err = txscript.CheckNativeXAPTransparentTransferBalance(tx, previous, fixedGas, height); err != nil {
		return nil, err
	}
	return base, nil
}

// PrepareNativeDeAnchor routes the entire transparent asset basket of a
// zero-sat SatoshiNet output to its external recipient. route is the XAP D3
// payload. The active profile validates the destination condition.
// The caller selects the mature prevout.
func PrepareNativeDeAnchor(ctx wire.NativeXAPContext, id wire.OutPoint, prev *wire.TxOut,
	route []byte, maxBytes int) (*wire.NativeXAPFrame, error) {
	return prepareDeAnchor(ctx, []*wire.TxIn{wire.NewTxIn(&id, nil, nil)}, prev, route, nil, maxBytes)
}

func prepareDeAnchor(ctx wire.NativeXAPContext, inputs []*wire.TxIn, prev *wire.TxOut,
	route []byte, change *wire.TxOut, maxBytes int) (*wire.NativeXAPFrame, error) {
	if maxBytes <= 0 || maxBytes > indexapi.MaxSignedTransactionBytes || prev == nil ||
		prev.Value != 0 || prev.SAssets != nil || len(prev.Assets) == 0 || planSingleExit && len(prev.Assets) != 1 || len(prev.PkScript) == 0 {
		return nil, indexapi.ErrRequest
	}
	dest, pay, err := xwire.ParseXAPDescendD3(route)
	if err != nil || byte(dest) != ctx.ExecChain[1] {
		return nil, indexapi.ErrRequest
	}
	script, err := xwire.EncodeXAPDescendD3Script(dest, pay)
	if err != nil {
		return nil, err
	}
	out := wire.NewTxOut(0, prev.Assets, script)
	switch byte(dest >> 8) {
	case xwire.Bitcoin:
		if chain, _, err := xwire.ParsePaymentD3Script(script); err != nil || chain != dest {
			return nil, indexapi.ErrRequest
		}
	case xwire.Ethereum:
		if _, ok := txscript.NativeETHExportLock(ctx.ExecChain[1], out); !ok {
			return nil, indexapi.ErrRequest
		}
	default:
		return nil, indexapi.ErrUnsupported
	}
	zero := new(big.Int)
	data, err := txcore.EncodeNativeTransferData(zero, zero)
	if err != nil {
		return nil, err
	}
	outputs := []*wire.TxOut{out}
	if change != nil {
		outputs = append(outputs, change)
	}
	return wire.NewNativeXAPTransparentSpendBase(ctx, wire.TxVersion,
		inputs, outputs, data, 0, maxBytes)
}

// SignNativeXAPTransparent authorizes the exact reviewed native Base with
// the selected SDK account. The prevouts and deployment identities must come
// from the caller's authenticated view. It returns only a complete, verified
// Full frame and leaves the input Base unchanged. Admission and broadcasting
// remain the responsibility of the transaction workflow.
func (w *HostWallet) SignNativeXAPTransparent(base *wire.NativeXAPFrame,
	ctx wire.NativeXAPContext, previous map[wire.OutPoint]txscript.NativeXAPPrevout,
	hashType txscript.SigHashType, maxBytes int) (*wire.NativeXAPFrame, error) {
	return w.signNativeTBase(base, ctx, previous, hashType, maxBytes, false)
}

// Burning requires a dedicated review. An ordinary payment or D3 caller
// cannot give a destruction marker to the ordinary signing entry point.
func (w *HostWallet) signNativeTBase(base *wire.NativeXAPFrame,
	ctx wire.NativeXAPContext, previous map[wire.OutPoint]txscript.NativeXAPPrevout,
	hashType txscript.SigHashType, maxBytes int, burn bool) (*wire.NativeXAPFrame, error) {

	if w == nil || nilWallet(w.backend) {
		return nil, errors.New("uninitialized host wallet")
	}
	if base == nil || base.WitnessSize() != 0 || maxBytes <= 0 ||
		maxBytes > indexapi.MaxSignedTransactionBytes || base.BaseSize() > maxBytes {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	signer, ok := w.backend.(common.NativeXAPTransparentWallet)
	if !ok {
		return nil, errors.New("wallet does not support native XAP signing")
	}
	if w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
		return nil, errors.New("native XAP signing account changed")
	}
	raw := base.BaseBytes()
	if planSingleExit || burn {
		tx, _, err := wire.ParseNativeXAPTransparentBase(raw, ctx, wire.TxVersion, maxBytes)
		if err != nil {
			return nil, err
		}
		if txscript.NativeTBurn(tx) != burn {
			return nil, indexapi.ErrRequest
		}
		for i, out := range tx.TxOut {
			if i == 0 && burn || len(out.Assets) == 0 || !txscript.IsUnspendable(out.PkScript) {
				continue
			}
			if !txscript.NativeTransparentD3(tx) || len(tx.TxOut) != 1 && !txscript.NativeTChange(tx) || len(tx.TxOut[0].Assets) != 1 {
				return nil, indexapi.ErrRequest
			}
			// An exit is fee free. Require exact conservation, including GAS,
			// against all original inputs, before requesting a wallet signature.
			if _, _, err := txscript.CheckNativeXAPTransparentTransferBalance(tx, previous, nil, 0); err != nil {
				return nil, err
			}
			break
		}
	}
	approved := base.TxID()
	fullBytes, err := signer.SignNativeXAPTransparent(common.NativeXAPTransparentSignRequest{
		Wallet: w.id, PublicKey: bytes.Clone(w.publicKey), Context: ctx,
		Base: bytes.Clone(raw), TxID: approved, Previous: previous,
		HashType: hashType, MaxBytes: maxBytes,
	})
	if err != nil {
		return nil, err
	}
	_, full, err := wire.ParseNativeXAPTransparentFull(fullBytes, ctx, wire.TxVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	if full.TxID() != approved || full.WitnessID() == approved ||
		!bytes.Equal(full.BaseBytes(), raw) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := txscript.CheckNativeXAPTransparentKeyPathSignatures(fullBytes, ctx,
		wire.TxVersion, approved, full.WitnessID(), previous, maxBytes); err != nil {
		return nil, err
	}
	return full, nil
}

// SignNativeXAPSemi authorizes an exact reviewed M-to-T Base using the
// selected SDK account. The caller supplies the proof from the same Base
// and independently authenticated previous outputs. This method verifies
// the returned Full and signatures, not the proof or source admission.
func (w *HostWallet) SignNativeXAPSemi(base *wire.NativeXAPFrame,
	ctx wire.NativeXAPContext, previous map[wire.OutPoint]txscript.NativeXAPPrevout,
	hashType txscript.SigHashType, proof []byte, maxBytes int, spendSlot byte) (*wire.NativeXAPSemiSpendFull, error) {

	if w == nil || nilWallet(w.backend) {
		return nil, errors.New("uninitialized host wallet")
	}
	if base == nil || base.WitnessSize() != 0 || maxBytes <= 0 ||
		maxBytes > indexapi.MaxSignedTransactionBytes || base.BaseSize() > maxBytes ||
		len(proof) != wire.NativeXAPSemiSpendProofSize {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	signer, ok := w.backend.(common.NativeXAPSemiWallet)
	if !ok {
		return nil, errors.New("wallet does not support native XAP semi signing")
	}
	if w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
		return nil, errors.New("native XAP signing account changed")
	}
	raw := base.BaseBytes()
	approved := base.TxID()
	fullBytes, err := signer.SignNativeXAPSemi(common.NativeXAPSemiSignRequest{
		NativeXAPTransparentSignRequest: common.NativeXAPTransparentSignRequest{
			Wallet: w.id, PublicKey: bytes.Clone(w.publicKey), Context: ctx,
			Base: bytes.Clone(raw), TxID: approved, Previous: previous,
			HashType: hashType, MaxBytes: maxBytes,
		},
		Proof: bytes.Clone(proof), SpendSlot: spendSlot,
	})
	if err != nil {
		return nil, err
	}
	full, err := wire.ParseNativeXAPSemiSpendFull(fullBytes, ctx, wire.TxVersion, maxBytes)
	if err != nil {
		return nil, err
	}
	if full.TxID() != approved || full.WitnessID() == approved ||
		!bytes.Equal(full.BaseBytes(), raw) || !bytes.Equal(full.ProofBytes(), proof) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := txscript.CheckNativeSemiSignatures(fullBytes, ctx,
		wire.TxVersion, approved, full.WitnessID(), previous, maxBytes, spendSlot); err != nil {
		return nil, err
	}
	return full, nil
}
