package wallet

import (
	"crypto/sha256"
	"errors"
	"strings"

	secpecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
)

var _ common.EthereumNamingWallet = (*InternalWallet)(nil)

// SignXAPNaming uses the existing detached BIP44/60 subaccount key. Its typed,
// domain-separated registration request cannot authorize a host transaction.
// Keys stay local; no generic raw-digest signer or export is added.
func (p *InternalWallet) SignXAPNaming(ctx envelope.Context, r asset.Registration, expected string) (asset.Registration, error) {
	if ctx.Chain>>8 != 2 || ctx.Universe == ([32]byte{}) || len(r.Naming.Signature) != 0 || r.Naming.Kind > asset.NameAddress {
		return asset.Registration{}, errors.New("invalid Ethereum naming request")
	}
	key, err := p.ethereumPrivateKey()
	if err != nil {
		return asset.Registration{}, err
	}
	defer key.Zero()
	address := ethereumKeyAddress(key).Hex()
	if !strings.EqualFold(address, expected) {
		return asset.Registration{}, errors.New("naming account differs from pinned Ethereum address")
	}
	r = r.Clone()
	r.Naming = asset.NameAuthorization{Kind: asset.NameAddress}
	copy(r.Naming.PublicKey[:], key.PubKey().SerializeCompressed())
	message, err := r.NamingMessage(ctx)
	if err != nil {
		return asset.Registration{}, err
	}
	digest := sha256.Sum256(message)
	r.Naming.Signature = secpecdsa.Sign(key, digest[:]).Serialize()
	if err = r.VerifyNaming(ctx); err != nil {
		return asset.Registration{}, err
	}
	actual, err := asset.NamingAddress(ctx.Chain, r.Naming.PublicKey)
	if err != nil || actual != strings.ToLower(address) {
		return asset.Registration{}, errors.New("naming address self-check failed")
	}
	return r, nil
}
