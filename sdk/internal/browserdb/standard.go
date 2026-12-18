//go:build wasm && !pwa_wallet

package browserdb

import (
	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/lightnode"
)

const PWA = false

func New(_ string) common.KVDB {
	return lightnode.NewKVDB()
}
