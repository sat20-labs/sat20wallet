package wallet

import (
	"errors"

	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// Private wallet purpose, not a registered BIP number. 1017 is already used by
// channel keys and 1018 by account recovery; neither may be reused for XAP.
const xapSeedPurpose uint32 = 1019

var _ common.XAPKeySource = (*InternalWallet)(nil)

// DeriveXAPSeed uses m/1019'/0'/subAccount'/0'/0', all hardened. The first 0 is
// derivation version zero, NOT Bitcoin coin type. XAP protocol-universe and
// spend/view/NF/sender domain separation is applied in wallet/xap. Do not vary
// this root when a Note moves between BTC, SatoshiNet and Ethereum.
// The result is sensitive temporary key material; only local XAP code consumes
// it. No account management, DKVS, selected-address cache or network is used.
func (p *InternalWallet) DeriveXAPSeed(subAccount uint32) ([32]byte, error) {
	var result [32]byte
	if p == nil || subAccount >= hdkeychain.HardenedKeyStart {
		return result, errors.New("invalid XAP HD subaccount")
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.masterkey == nil {
		return result, errors.New("XAP seed requires a private HD master; imported single keys are unsupported")
	}
	h := uint32(hdkeychain.HardenedKeyStart)
	key, err := derivePersonalPath(p.masterkey, []uint32{h + xapSeedPurpose, h, h + subAccount, h, h})
	if err != nil {
		return result, err
	}
	defer key.Zero()
	material := key.Serialize()
	defer zeroBytes(material)
	copy(result[:], material)
	return result, nil
}
