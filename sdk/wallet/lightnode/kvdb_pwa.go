//go:build js && wasm && pwa_wallet

package lightnode

import "github.com/sat20-labs/indexer/common"

// NewPWAKVDB selects the complete wallet store for a canonical chain name.
func NewPWAKVDB(chain string) common.KVDB {
	switch chain {
	case "mainnet":
		return newKVDB("sat20-wallet-pwa-v1-mainnet")
	case "testnet":
		return newKVDB("sat20-wallet-pwa-v1-testnet4")
	case "regtest":
		return newKVDB("sat20-wallet-pwa-v1-regtest")
	default:
		return nil
	}
}
