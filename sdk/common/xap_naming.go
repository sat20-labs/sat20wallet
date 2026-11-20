package common

import (
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
)

// EthereumNamingWallet is optional and signs ONLY an exact XAP registration,
// not an arbitrary transaction digest. The caller retains unlock/consent and
// selected-subaccount lifecycle responsibilities. It does not broadcast.
type EthereumNamingWallet interface {
	SignXAPNaming(envelope.Context, asset.Registration, string) (asset.Registration, error)
}
