package common

import (
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
)

// NativeXAPTransparentSignRequest contains a reviewed native transaction and
// the complete authenticated input snapshot. It never carries a private key.
// The caller owns these values and must not mutate them during signing.
type NativeXAPTransparentSignRequest struct {
	Wallet    WalletId
	PublicKey []byte
	Context   wire.NativeXAPContext
	Base      []byte
	TxID      chainhash.Hash
	Previous  map[wire.OutPoint]txscript.NativeXAPPrevout
	HashType  txscript.SigHashType
	MaxBytes  int
}

// NativeXAPTransparentWallet is an optional capability of an unlocked wallet.
// The ordinary Wallet interface and PSBT signing contracts are unchanged.
type NativeXAPTransparentWallet interface {
	SignNativeXAPTransparent(NativeXAPTransparentSignRequest) ([]byte, error)
}

// NativeXAPSemiSignRequest adds the independently prepared proof and the
// authenticated local chain slot to the same reviewed Base/prevout contract.
type NativeXAPSemiSignRequest struct {
	NativeXAPTransparentSignRequest
	Proof     []byte
	SpendSlot byte
}

// NativeXAPSemiWallet is an optional unlocked wallet capability. It does
// not expose keys or add a generic digest-signing interface.
type NativeXAPSemiWallet interface {
	SignNativeXAPSemi(NativeXAPSemiSignRequest) ([]byte, error)
}

type NativeToFSignRequest NativeXAPSemiSignRequest

// NativeToFWallet signs a reviewed local F creation using the selected payment key.
type NativeToFWallet interface {
	SignNativeToF(NativeToFSignRequest) ([]byte, error)
}

type NativeFConvertSignRequest struct {
	NativeXAPSemiSignRequest
	AuthTag [32]byte
}

// NativeFConvertWallet signs the transparent input of an F conversion.
type NativeFConvertWallet interface {
	SignNativeFConvert(NativeFConvertSignRequest) ([]byte, error)
}
