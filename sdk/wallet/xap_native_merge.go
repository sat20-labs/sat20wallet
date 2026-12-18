//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// SignNativeFMerge uses the same active payment key and regtest
// restrictions as the single-F conversion signer.
func (p *InternalWallet) SignNativeFMerge(req common.NativeXAPSemiSignRequest, tags []byte) ([]byte, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if req.HashType != txscript.SigHashDefault {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	key, err := p.nativeXAPSigningKey(req.NativeXAPTransparentSignRequest)
	if err != nil {
		return nil, err
	}
	full, err := txscript.SignNativeMergeBase(req.Base, req.Context, req.TxID, req.Previous, key, tags, req.Proof, req.SpendSlot, req.MaxBytes)
	if err != nil {
		return nil, err
	}
	return full.FullBytes(), nil
}

// SignNativeFInput signs the selected ordinary input of a mixed payment.
func (p *InternalWallet) SignNativeFInput(req common.NativeXAPSemiSignRequest, tags []byte, vin int) ([]byte, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if req.HashType != txscript.SigHashDefault {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	key, err := p.nativeXAPSigningKey(req.NativeXAPTransparentSignRequest)
	if err != nil {
		return nil, err
	}
	return txscript.SignNativeMergeInput(req.Base, req.Context, req.TxID, req.Previous, key, tags, req.Proof, req.SpendSlot, req.MaxBytes, vin)
}

// SignNativeMInput uses the existing ordered semi-spend projection.
// The selected input must match the active account's P2TR script.
func (p *InternalWallet) SignNativeMInput(req common.NativeXAPSemiSignRequest, vin int) ([]byte, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if req.HashType != txscript.SigHashDefault || len(req.Proof) != wire.NativeXAPSemiSpendProofSize {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	key, err := p.nativeXAPSigningKey(req.NativeXAPTransparentSignRequest)
	if err != nil {
		return nil, err
	}
	return txscript.SignNativeXAPSemiInput(req.Base, req.Context, wire.TxVersion, req.TxID, req.Previous, vin, req.HashType, key, req.MaxBytes, req.SpendSlot)
}

// SignNativeTInputs reuses the selected regtest payment key. No other
// signer's key material is needed to authorize this wallet's inputs.
func (p *InternalWallet) SignNativeTInputs(req common.NativeXAPTransparentSignRequest, positions []int) ([]wire.TxWitness, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if req.HashType != txscript.SigHashDefault {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	key, err := p.nativeXAPSigningKey(req)
	if err != nil {
		return nil, err
	}
	return txscript.SignPlanTInputs(req.Base, req.Context, req.TxID, req.Previous, positions, key, req.MaxBytes)
}
