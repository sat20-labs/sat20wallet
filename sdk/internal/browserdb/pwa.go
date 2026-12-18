//go:build js && wasm && pwa_wallet

package browserdb

import (
	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/lightnode"
)

const PWA = true

func New(chain string) common.KVDB {
	return lightnode.NewPWAKVDB(chain)
}
