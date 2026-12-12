package wallet

import (
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
)

type assetMarketDepositPlan struct {
	name   indexer.AssetName
	submit func(ContractRuntime, string, string, int64) (string, error)
}

type assetMarketWithdrawal struct {
	ticker           *indexer.TickerInfo
	readBalance      func() (*Decimal, error)
	useRuntimeTicker bool
}

// A protocol with private proofs can override the public indexer's funding
// and settlement. The contract caller still uses a single deposit/withdraw
// operation; proof state and recipient validation stay behind the adapter.
type stpAssetMarketAdapter interface {
	prepareAssetMarketDeposit(*Manager, *indexer.AssetName) (*assetMarketDepositPlan, error)
	submitAssetMarketInvoke(*Manager, ContractRuntime, *indexer.AssetName, string, string, int64) (string, error)
	prepareAssetMarketWithdrawal(*Manager, *indexer.AssetName) (*assetMarketWithdrawal, error)
	checkAssetMarketInvoke(*Manager, ContractRuntime, *InvokeParam) error
	registerAssetMarketName(*Manager, *indexer.AssetName) (*indexer.AssetName, error)
}

func assetMarketAdapter(name *indexer.AssetName) stpAssetMarketAdapter {
	if name == nil {
		return nil
	}
	adapter, _ := stpAssetProtocols.byName[name.Protocol].(stpAssetMarketAdapter)
	return adapter
}

func (p *Manager) checkAssetMarketInvoke(runtime ContractRuntime, param *InvokeParam) error {
	if runtime == nil {
		return fmt.Errorf("asset market is unavailable")
	}
	if adapter := assetMarketAdapter(runtime.GetAssetName()); adapter != nil {
		return adapter.checkAssetMarketInvoke(p, runtime, param)
	}
	return nil
}

func (p *Manager) prepareAssetMarketWithdrawal(coreChannel string, name *indexer.AssetName) (*assetMarketWithdrawal, error) {
	if adapter := assetMarketAdapter(name); adapter != nil {
		return adapter.prepareAssetMarketWithdrawal(p, name)
	}
	ticker := p.GetTickerInfo(name)
	if ticker == nil {
		return nil, fmt.Errorf("can't get ticker info %s", name.String())
	}
	return &assetMarketWithdrawal{ticker: ticker, readBalance: func() (*Decimal, error) {
		return p.channelAssetBalanceWithoutLucky(coreChannel, name, false)
	}}, nil
}

// A contract block worker may defer an indexed output to a protocol-owned
// receipt without parsing the receipt or using a second protocol API itself.
type stpAssetDepositMaterialAdapter interface {
	usesContractDepositMaterial(ContractRuntime) bool
	hasContractDepositMaterial(*Manager, ContractRuntime, string) (bool, error)
}

func UsesContractAssetDepositMaterial(contract ContractRuntime) bool {
	if contract == nil || contract.GetAssetName() == nil {
		return false
	}
	adapter, ok := stpAssetProtocols.byName[contract.GetAssetName().Protocol].(stpAssetDepositMaterialAdapter)
	return ok && adapter.usesContractDepositMaterial(contract)
}

func (p *Manager) HasContractAssetDepositMaterial(contract ContractRuntime, point string) (bool, error) {
	if !UsesContractAssetDepositMaterial(contract) {
		return false, nil
	}
	adapter := stpAssetProtocols.byName[contract.GetAssetName().Protocol].(stpAssetDepositMaterialAdapter)
	return adapter.hasContractDepositMaterial(p, contract, point)
}

// The execution path uses the same check as preflight. Never trust a runtime
// returned for a URL to describe some other channel, template or asset.
func validateAssetMarketRuntime(url string, asset *indexer.AssetName, runtime ContractRuntime, operation string) error {
	if runtime == nil || asset == nil || runtime.GetAssetName() == nil || *runtime.GetAssetName() != *asset {
		return ErrAssetMarketInactive
	}
	base := runtime.GetRuntimeBase()
	channel, assetKey, template, err := ParseContractURL(url)
	if err != nil || base == nil || base.ChannelAddr != channel || assetKey != asset.String() || runtime.GetTemplateName() != template {
		return ErrAssetMarketInactive
	}
	if operation == "withdraw" {
		if !base.IsActive_SatsNet() {
			return ErrAssetMarketInactive
		}
	} else if !base.IsActive() {
		return ErrAssetMarketInactive
	}
	return nil
}
