//go:build xap_plan_chain && xap_account_regtest

package wallet

import (
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
)

// SignETHMInvoice authenticates only a recipient descriptor for this
// subaccount. It cannot sign caller-provided bytes or executable calldata.
func (p *InternalWallet) SignETHMInvoice(x envelope.Context, domain [32]byte, owner [20]byte, view [32]byte) ([]byte, error) {
	d, err := accounteth.InvoiceDigest(x, domain, owner, view)
	if err != nil {
		return nil, err
	}
	key, err := p.ethereumPrivateKey()
	if err != nil {
		return nil, err
	}
	defer key.Zero()
	if ethereumKeyAddress(key) != owner {
		return nil, accounteth.ErrCarrier
	}
	auth := ecdsa.SignCompact(key, d[:], false)
	if err := accounteth.CheckInvoice(x, domain, owner, view, auth); err != nil {
		return nil, err
	}
	return auth, nil
}

// SignETHMintGrant authorizes this exact public batch and private receipt.
// The host transaction and its fee budget still require their own signature.
func (p *InternalWallet) SignETHMintGrant(g accounteth.MintGrant, limit int) ([]byte, error) {
	d, err := g.Digest(limit)
	if err != nil {
		return nil, err
	}
	key, err := p.ethereumPrivateKey()
	if err != nil {
		return nil, err
	}
	defer key.Zero()
	if ethereumKeyAddress(key) != g.From {
		return nil, accounteth.ErrCarrier
	}
	return ecdsa.SignCompact(key, d[:], false), nil
}
