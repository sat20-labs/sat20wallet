package wallet

import (
	"bytes"
	"fmt"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/btcec"
	stxscript "github.com/sat20-labs/satoshinet/txscript"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
)

// SignNativeXAPTransparent uses the existing payment key within the wallet.
// Only the compiled native profile is enabled. No new
// key derivation, raw digest signing interface or key export is introduced.
func (p *InternalWallet) SignNativeXAPTransparent(req common.NativeXAPTransparentSignRequest) ([]byte, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	key, err := p.nativeXAPSigningKey(req)
	if err != nil {
		return nil, err
	}
	full, err := stxscript.SignNativeXAPTransparentBase(req.Base, req.Context,
		swire.TxVersion, req.TxID, req.Previous, req.HashType, key, req.MaxBytes)
	if err != nil {
		return nil, err
	}
	return full.FullBytes(), nil
}

var _ common.NativeXAPTransparentWallet = (*InternalWallet)(nil)

// SignNativeXAPSemi uses the existing selected payment key to authorize
// the complete M/T input vector. The supplied proof is independently
// checked by the transaction builder and by the node before admission.
func (p *InternalWallet) SignNativeXAPSemi(req common.NativeXAPSemiSignRequest) ([]byte, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	key, err := p.nativeXAPSigningKey(req.NativeXAPTransparentSignRequest)
	if err != nil {
		return nil, err
	}
	full, err := stxscript.SignNativeXAPSemiBase(req.Base, req.Context,
		swire.TxVersion, req.TxID, req.Previous, req.HashType, key, req.Proof, req.MaxBytes, req.SpendSlot)
	if err != nil {
		return nil, err
	}
	return full.FullBytes(), nil
}

var _ common.NativeXAPSemiWallet = (*InternalWallet)(nil)

func (p *InternalWallet) SignNativeToF(req common.NativeToFSignRequest) ([]byte, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	key, err := p.nativeXAPSigningKey(req.NativeXAPTransparentSignRequest)
	if err != nil {
		return nil, err
	}
	full, err := stxscript.SignNativeToF(req.Base, req.Context, req.TxID, req.Previous,
		req.HashType, key, req.Proof, req.MaxBytes, req.SpendSlot)
	if err != nil {
		return nil, err
	}
	return full.FullBytes(), nil
}

var _ common.NativeToFWallet = (*InternalWallet)(nil)

func (p *InternalWallet) SignNativeFConvert(req common.NativeFConvertSignRequest) ([]byte, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	key, err := p.nativeXAPSigningKey(req.NativeXAPTransparentSignRequest)
	if err != nil {
		return nil, err
	}
	full, err := stxscript.SignNativeFConvertBase(req.Base, req.Context, req.TxID, req.Previous,
		req.HashType, key, req.AuthTag, req.Proof, req.SpendSlot, req.MaxBytes)
	if err != nil {
		return nil, err
	}
	return full.FullBytes(), nil
}

var _ common.NativeFConvertWallet = (*InternalWallet)(nil)

func (p *InternalWallet) nativeXAPSigningKey(req common.NativeXAPTransparentSignRequest) (*btcec.PrivateKey, error) {
	if p.netParamsL1 == nil || p.netParamsL1.Net != envelope.PlanBTCParams().Net ||
		req.Context.ExecChain != ([2]byte{envelope.SatoshiNet, envelope.PlanNetwork}) {
		return nil, fmt.Errorf("native XAP signing requires the configured Bitcoin and SatoshiNet networks")
	}
	if req.Wallet.Id != p.id || req.Wallet.SubAccountId != p.currentIndex ||
		(p.masterkey == nil && p.currentIndex != 0) {
		return nil, fmt.Errorf("native XAP signing account differs")
	}
	key := p.getPaymentPrivKey()
	if key == nil || key.Key.IsZero() || !bytes.Equal(key.PubKey().SerializeCompressed(), req.PublicKey) {
		return nil, fmt.Errorf("native XAP payment key unavailable or changed")
	}
	return key, nil
}
