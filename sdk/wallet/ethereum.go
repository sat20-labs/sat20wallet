package wallet

import (
	"bytes"
	"errors"
	"math/big"

	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	secpecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

var _ common.EthereumWallet = (*InternalWallet)(nil)

// Local signing resource bound, not an Ethereum consensus limit.
const maxEthereumSigningBytes = 1 << 20

// HD wallets use m/44'/60'/0'/0/currentIndex, independently of Bitcoin
// payment/channel keys. Imported single-key wallets retain their explicit
// index-zero signing semantics; they are not presented as HD-derived wallets.
func (p *InternalWallet) ethereumPrivateKey() (*secp256k1.PrivateKey, error) {
	if p == nil {
		return nil, errors.New("Ethereum wallet unavailable")
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	var key *secp256k1.PrivateKey
	if p.masterkey == nil {
		if p.currentIndex != 0 {
			return nil, errors.New("imported-key wallet has only subaccount zero")
		}
		key = p.paymentPrivKeys[0]
	} else {
		var err error
		if p.currentIndex >= hdkeychain.HardenedKeyStart {
			return nil, errors.New("Ethereum address index must be below 2^31")
		}
		h := uint32(hdkeychain.HardenedKeyStart)
		key, err = derivePersonalPath(p.masterkey, []uint32{h + 44, h + 60, h, 0, p.currentIndex})
		if err != nil {
			return nil, errors.New("selected personal key unavailable")
		}
		defer key.Zero() // detached HD leaf; never wipe a shared payment-cache key.
	}
	if key == nil || key.Key.IsZero() {
		return nil, errors.New("selected personal key unavailable")
	}
	encoded := key.Serialize()
	defer zeroBytes(encoded)
	return secp256k1.PrivKeyFromBytes(encoded), nil
}

func ethereumKeyAddress(key *secp256k1.PrivateKey) ethcommon.Address {
	pub := key.PubKey().SerializeUncompressed()
	return ethcommon.BytesToAddress(crypto.Keccak256(pub[1:])[12:])
}

// GetEthereumAddress returns the checksummed EOA address at
// m/44'/60'/0'/0/currentIndex for an HD wallet. SAT20 subaccounts map to the
// final address index, not the hardened BIP44 account field. Bitcoin network
// selection does not change this ETH path; transaction chainID prevents replay.
func (p *InternalWallet) GetEthereumAddress() (string, error) {
	key, err := p.ethereumPrivateKey()
	if err != nil {
		return "", err
	}
	defer key.Zero()
	return ethereumKeyAddress(key).Hex(), nil
}

func ethereumUint256(n *big.Int, positive bool) bool {
	return n != nil && n.Sign() >= 0 && n.BitLen() <= 256 && (!positive || n.Sign() > 0)
}

// SignEthereumTransaction signs canonical EIP-1559 type-2 bytes only. It has no
// raw-digest/message fallback, private-key export, nonce allocation, RPC or
// broadcast. Network availability, intrinsic/execution gas and balance checks
// belong to the transaction preparation/submission layer, not this local signer.
func (p *InternalWallet) SignEthereumTransaction(request common.EthereumSignRequest) ([]byte, error) {
	if !ethereumUint256(request.ChainID, true) || !ethereumUint256(request.MaxFeeWei, false) || !ethcommon.IsHexAddress(request.From) || len(request.UnsignedTransaction) == 0 || len(request.UnsignedTransaction) > maxEthereumSigningBytes {
		return nil, errors.New("invalid Ethereum signing request")
	}
	chainID := new(big.Int).Set(request.ChainID)
	budget := new(big.Int).Set(request.MaxFeeWei)
	raw := bytes.Clone(request.UnsignedTransaction)
	var tx types.Transaction
	if err := tx.UnmarshalBinary(raw); err != nil || tx.Type() != types.DynamicFeeTxType {
		return nil, errors.New("expected unsigned Ethereum type-2 transaction")
	}
	canonical, err := tx.MarshalBinary()
	if err != nil || !bytes.Equal(canonical, raw) {
		return nil, errors.New("noncanonical Ethereum transaction")
	}
	v, r, s := tx.RawSignatureValues()
	if v.Sign() != 0 || r.Sign() != 0 || s.Sign() != 0 {
		return nil, errors.New("Ethereum transaction already signed")
	}
	if tx.ChainId().Cmp(chainID) != 0 || !ethereumUint256(tx.GasFeeCap(), false) || !ethereumUint256(tx.GasTipCap(), false) || !ethereumUint256(tx.Value(), false) || tx.GasTipCap().Cmp(tx.GasFeeCap()) > 0 || tx.Gas() < 21000 {
		return nil, errors.New("invalid Ethereum chain, value or gas parameters")
	}
	cost := new(big.Int).Mul(new(big.Int).SetUint64(tx.Gas()), tx.GasFeeCap())
	total := new(big.Int).Add(new(big.Int).Set(cost), tx.Value())
	if cost.Cmp(budget) > 0 || total.BitLen() > 256 {
		return nil, errors.New("Ethereum maximum fee exceeds approved budget")
	}
	key, err := p.ethereumPrivateKey()
	if err != nil {
		return nil, err
	}
	defer key.Zero()
	from := ethereumKeyAddress(key)
	if from != ethcommon.HexToAddress(request.From) {
		return nil, errors.New("Ethereum sender does not match selected subaccount")
	}
	signer := types.NewLondonSigner(chainID)
	digest := signer.Hash(&tx)
	// Pure-Go secp signing works in the native wallet and js/wasm. Compact uses
	// header 27+recoveryID; Ethereum encodes R||S||parity with parity 0 or 1.
	compact := secpecdsa.SignCompact(key, digest[:], false)
	if len(compact) != 65 || compact[0] < 27 || compact[0] > 28 {
		return nil, errors.New("unsupported Ethereum recovery parity")
	}
	sig := make([]byte, 65)
	copy(sig, compact[1:])
	sig[64] = compact[0] - 27
	signed, err := tx.WithSignature(signer, sig)
	if err != nil {
		return nil, err
	}
	recovered, err := types.Sender(signer, signed)
	if err != nil || recovered != from || signer.Hash(signed) != digest {
		return nil, errors.New("Ethereum signature self-check failed")
	}
	result, err := signed.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return result, nil
}
