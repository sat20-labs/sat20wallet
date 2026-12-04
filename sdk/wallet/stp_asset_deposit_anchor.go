package wallet

import (
	"context"

	swire "github.com/sat20-labs/satoshinet/wire"
)

type stpAssetDepositAnchorAdapter interface {
	buildContractDepositAnchor(*Manager, context.Context, ContractRuntime, string, *TxOutput, *AssetName, []byte) (*swire.MsgTx, error)
}

func RequiresContractDepositProof(asset *AssetName) bool {
	if asset == nil {
		return false
	}
	_, ok := stpAssetProtocols.byName[asset.Protocol].(stpAssetDepositAnchorAdapter)
	return ok
}

func (p *Manager) BuildAssetContractDepositAnchor(ctx context.Context, contract ContractRuntime, destination string,
	output *TxOutput, asset *AssetName, memo []byte) (*swire.MsgTx, error) {
	if !RequiresContractDepositProof(asset) {
		return nil, nil
	}
	adapter := stpAssetProtocols.byName[asset.Protocol].(stpAssetDepositAnchorAdapter)
	return adapter.buildContractDepositAnchor(p, ctx, contract, destination, output, asset, memo)
}
