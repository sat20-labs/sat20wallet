package xap

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/big"
	"reflect"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	ed "github.com/consensys/gnark-crypto/ecc/bn254/twistededwards"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/sutxo"
)

const personalKeyDomain = "XAP/wallet/personal-keys/v1\x00"

// PersonalKeys are local witness capabilities, NOT an address, request or
// backup record. Keep them only for the unlocked operation and Clear after use.
// Array copies in an already running prover still belong to that caller. There
// is no account-management/DKVS dependency and no mutable key-rotation cursor.
// Mnemonic/passphrase + subaccount + pinned Universe reproduce these values.
type PersonalKeys struct {
	Universe       [32]byte `json:"-"`
	SpendSecret    [32]byte `json:"-"`
	ViewSecret     [32]byte `json:"-"`
	SenderRecovery [32]byte `json:"-"`
	bitcoinPayment [34]byte
}

func (PersonalKeys) String() string   { return "<XAP personal secrets>" }
func (PersonalKeys) GoString() string { return "<XAP personal secrets>" }
func (PersonalKeys) MarshalJSON() ([]byte, error) {
	return nil, errors.New("XAP private capabilities must not be serialized to JSON")
}
func (k *PersonalKeys) Clear() {
	if k != nil {
		*k = PersonalKeys{}
	}
}

// BindBitcoinAccount supplies the real account payment condition for T/M scans.
func (k *PersonalKeys) BindBitcoinAccount(public *btcec.PublicKey) error {
	if public == nil {
		return errors.New("Bitcoin account payment key unavailable")
	}
	script, err := txscript.PayToTaprootScript(txscript.ComputeTaprootKeyNoScript(public))
	if err != nil {
		return err
	}
	if len(script) != len(k.bitcoinPayment) {
		return errors.New("unexpected Bitcoin account payment script")
	}
	copy(k.bitcoinPayment[:], script)
	return nil
}

// DerivePersonalKeys uses the wallet's dedicated hardened XAP seed, never an
// ECDSA signature or a Bitcoin/ETH payment key. Universe is supplied by pinned
// application configuration, not chosen by an untrusted indexer response. All
// spend chains of the same Universe share one receiving identity; different
// Universes have different secrets. Proof-parameter fingerprints are NOT part
// of this KDF, so replacing a verifier does not rotate existing wallet keys.
func DerivePersonalKeys(source common.XAPKeySource, subAccount uint32, universe [32]byte) (*PersonalKeys, error) {
	if source == nil || subAccount >= 1<<31 || universe == ([32]byte{}) {
		return nil, errors.New("explicit HD XAP source, subaccount and universe required")
	}
	v := reflect.ValueOf(source)
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Func, reflect.Slice, reflect.Chan:
		if v.IsNil() {
			return nil, errors.New("XAP key source unavailable")
		}
	}
	seed, err := source.DeriveXAPSeed(subAccount)
	defer clear(seed[:])
	if err != nil {
		return nil, err
	}
	if seed == ([32]byte{}) {
		return nil, errors.New("XAP key source returned an empty seed")
	}
	k := &PersonalKeys{Universe: universe}
	curve := ed.GetEdwardsCurve()
	roles := []struct {
		role  byte
		out   *[32]byte
		bound *big.Int
	}{{0, &k.SpendSecret, fr.Modulus()}, {2, &k.ViewSecret, &curve.Order}, {3, &k.SenderRecovery, nil}}
	for _, r := range roles {
		secret, err := personalRoleSecret(seed, universe, r.role, r.bound)
		if err != nil {
			k.Clear()
			return nil, err
		}
		*r.out = secret
		clear(secret[:])
	}
	if _, err := k.Recipient(); err != nil {
		k.Clear()
		return nil, err
	}
	return k, nil
}

// Roles 0=spend, 2=view, 3=sender recovery retain their fixed derivation.
// Role 1 is no longer used; removing a use must not renumber existing keys. HMAC
// provides domain separation; exact rejection samples nonzero canonical field
// or subgroup scalars. Do not reduce a secp256k1 key modulo the proof field.
// Sender recovery instead retains the full nonzero 256-bit PRF output.
func personalRoleSecret(seed, universe [32]byte, role byte, bound *big.Int) ([32]byte, error) {
	var limit [32]byte
	excess := 0
	if bound != nil {
		if bound.Sign() <= 0 || bound.BitLen() > 256 {
			return [32]byte{}, errors.New("invalid XAP role bound")
		}
		bound.FillBytes(limit[:])
		excess = 256 - bound.BitLen()
	}
	for counter := uint32(0); counter < 256; counter++ {
		h := hmac.New(sha256.New, seed[:])
		h.Write([]byte(personalKeyDomain))
		h.Write(universe[:])
		h.Write([]byte{role})
		var encoded [4]byte
		binary.BigEndian.PutUint32(encoded[:], counter)
		h.Write(encoded[:])
		var candidate [32]byte
		h.Sum(candidate[:0])
		if bound != nil {
			for i := 0; i < excess/8; i++ {
				candidate[i] = 0
			}
			if excess%8 != 0 {
				candidate[excess/8] &= byte(255 >> uint(excess%8))
			}
		}
		if candidate != ([32]byte{}) && (bound == nil || bytes.Compare(candidate[:], limit[:]) < 0) {
			return candidate, nil
		}
		clear(candidate[:])
	}
	return [32]byte{}, errors.New("XAP key scalar rejection limit reached")
}

// Recipient returns only public capabilities in the existing descriptor format;
// this does not create a new address codec or authenticate a copied descriptor.
func (k *PersonalKeys) Recipient() (PersonalRecipient, error) {
	if k == nil || k.Universe == ([32]byte{}) {
		return PersonalRecipient{}, errors.New("XAP keys unavailable")
	}
	owner, err := sutxo.OwnerV0(k.SpendSecret)
	if err != nil {
		return PersonalRecipient{}, err
	}
	view, err := encryption.PublicKey(encryption.EdwardsPoseidon2V0, k.ViewSecret)
	if err != nil {
		return PersonalRecipient{}, err
	}
	return PersonalRecipient{Universe: k.Universe, Owner: owner, ViewPublicKey: view}, nil
}
