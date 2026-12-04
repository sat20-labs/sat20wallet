package wallet

import (
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

type stpAssetCoSendRequest struct {
	wallet                                  common.Wallet
	destinations                            []*SendAssetInfo
	name, channel, reason, action, contract string
	feeRate, invokeCount                    int64
	memo, staticRoot, runtimeRoot           []byte
	payFeeLocally, excludeRecent, descend   bool
	maxConfirmedInputHeight                 int
}

// Public and private channel code request a co-send using the same UTXO
// intent. Protocols with an independent delivery/receipt lifecycle own it.
type stpAssetCoSendAdapter interface {
	maxAssetContractMemo() int
	sendChannelAsset(*Manager, stpAssetCoSendRequest) (string, int64, error)
}

func assetCoSendAdapter(name *indexer.AssetName) stpAssetCoSendAdapter {
	if name == nil {
		return nil
	}
	adapter, _ := stpAssetProtocols.byName[name.Protocol].(stpAssetCoSendAdapter)
	return adapter
}
