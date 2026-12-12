package wallet

import (
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// Only the owning protocol interprets the asset-specific tail of a LaunchPool
// contract. The wrapper handles shape, key selection and signed encoding.
type stpLaunchPoolAssetAdapter interface {
	validateLaunchPoolDependency(*LaunchPoolContract, []byte) error
	launchPoolDependencyPrecision([]byte) int
}

func (p *LaunchPoolContract) launchPoolAssetAdapter() stpLaunchPoolAssetAdapter {
	adapter, _ := stpAssetProtocols.byName[p.AssetName.Protocol].(stpLaunchPoolAssetAdapter)
	return adapter
}

func (p *LaunchPoolContract) launchPoolAssetDependency() ([]byte, error) {
	adapter := p.launchPoolAssetAdapter()
	if adapter == nil {
		if len(p.AssetDependencies) != 0 {
			return nil, fmt.Errorf("unexpected launchpool asset dependency for %q", p.AssetName.Protocol)
		}
		return nil, nil
	}
	raw := p.AssetDependencies[p.AssetName.Protocol]
	if len(p.AssetDependencies) != 1 || len(raw) == 0 {
		return nil, fmt.Errorf("launchpool requires one dependency for %q", p.AssetName.Protocol)
	}
	if err := adapter.validateLaunchPoolDependency(p, raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func (p *LaunchPoolContract) checkLaunchPoolAssetDependency() error {
	_, err := p.launchPoolAssetDependency()
	return err
}

func (p *LaunchPoolContract) launchPoolAssetPrecision() int {
	if adapter := p.launchPoolAssetAdapter(); adapter != nil {
		return adapter.launchPoolDependencyPrecision(p.AssetDependencies[p.AssetName.Protocol])
	}
	return 0
}

func (p *LaunchPoolContract) launchAssetAmount(value int64) *Decimal {
	return indexer.NewDecimal(value, p.launchPoolAssetPrecision())
}

// Arithmetic adapters supply the rules for a protocol's quantity and payment
// units. The LaunchPool still owns allocation, status, and refund handling.
type stpLaunchPoolAccounting interface {
	launchPoolRatioAmount(*LaunchPoolContract, int) *Decimal
	launchPoolDeployFee(*LaunchPoolContract, int, int64) int64
	launchPoolMintAmount(*LaunchPoolContract, int64) (*Decimal, error)
	launchPoolMintValue(*LaunchPoolContract, *Decimal) (int64, error)
	launchPoolReserveAllocations(*LaunchPoolContract, *Decimal) (deployer, foundation *Decimal)
	launchPoolMintCapacity(*LaunchPoolContract, *Decimal, *Decimal) *Decimal
}

func (p *LaunchPoolContract) launchPoolAccounting() stpLaunchPoolAccounting {
	adapter, _ := stpAssetProtocols.byName[p.AssetName.Protocol].(stpLaunchPoolAccounting)
	return adapter
}

func (p *LaunchPoolContract) assetRatioAmount(ratio int) *Decimal {
	if adapter := p.launchPoolAccounting(); adapter != nil {
		return adapter.launchPoolRatioAmount(p, ratio)
	}
	return p.launchAssetAmount(p.MaxSupply * int64(ratio) / 100)
}

// An asset with indivisible fixed issuance may fund and prove installation
// differently. The adapter returns transaction facts; the common runtime
// advances deployment states and persists the reservation at each barrier.
type stpLaunchPoolFunding interface {
	authorizeLaunchPoolAsset(*LaunchPoolContractRunTime) error
	initializeLaunchPoolAsset(*LaunchPoolContractRunTime)
	validateLaunchPoolFundingOutput(*LaunchPoolContractRunTime, int, *indexer.AssetInfo) error
	prepareLaunchPoolFunding(*LaunchPoolContractRunTime, int64) (*launchPoolFundingPlan, error)
}

type launchPoolFundingPlan struct {
	issuanceTxID, fundingTxID string
	prepareAndPublishAnchor   func(ContractDeployResvIF) (*swire.MsgTx, error)
}

func (p *LaunchPoolContract) launchPoolFunding() stpLaunchPoolFunding {
	adapter, _ := stpAssetProtocols.byName[p.AssetName.Protocol].(stpLaunchPoolFunding)
	return adapter
}

func installFundedLaunchPool(stp ContractManager, resv ContractDeployResvIF, _ any) (any, error) {
	pool, ok := resv.GetContract().(*LaunchPoolContractRunTime)
	if !ok {
		return nil, fmt.Errorf("invalid funded launchpool runtime")
	}
	adapter := pool.launchPoolFunding()
	if adapter == nil {
		return nil, fmt.Errorf("launchpool has no fixed funding installer")
	}
	if !resv.LocalIsInitiator() {
		return pool.InstallStatus(), nil
	}
	plan, err := adapter.prepareLaunchPoolFunding(pool, resv.GetFeeRate())
	if err != nil {
		return nil, err
	}
	if plan == nil || plan.issuanceTxID == "" || plan.fundingTxID == "" || plan.prepareAndPublishAnchor == nil {
		return nil, fmt.Errorf("launchpool funding plan is incomplete")
	}
	pool.DeployTickerTxId, pool.MintTxId = plan.issuanceTxID, plan.fundingTxID
	pool.HasDeployed, pool.HasMinted = 2, 1
	pool.Status = CONTRACT_STATUS_INIT + 2
	if err := stp.SaveReservation(resv); err != nil {
		return nil, err
	}
	anchor, err := plan.prepareAndPublishAnchor(resv)
	if err != nil {
		return nil, err
	}
	if anchor == nil {
		return nil, fmt.Errorf("launchpool funding anchor is missing")
	}
	pool.HasMinted, pool.HasExpanded, pool.Status, pool.AnchorTxId = 2, 1, CONTRACT_STATUS_INIT+3, anchor.TxID()
	resv.SetDeployContractTx(anchor)
	resv.SetDeployContractTxId(anchor.TxID())
	resv.SetHasSentDeployTx(1)
	resv.SetStatus(RS_DEPLOY_CONTRACT_INSTALL_STARTED + ResvStatus(pool.Status))
	if err := stp.SaveReservation(resv); err != nil {
		return nil, err
	}
	return pool.InstallStatus(), nil
}
