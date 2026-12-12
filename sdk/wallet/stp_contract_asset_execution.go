package wallet

import (
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// Public-channel runtimes own contract state and business validation; the
// selected asset protocol owns reconstruction and proof-backed settlement.
type stpContractAssetExecution interface {
	rebuildContractAssetSend(*ContractRuntimeBase, *wire.MsgTx, *wwire.RemoteSignMoreData_Contract) (*contractAssetSendView, error)
}

type contractAssetSendView struct {
	inputs, outputs     []*TxOutput
	outputAsset         *indexer.AssetName
	metadataOutsideTx   bool
	omitAssetlessChange bool
}

type stpProofBackedPublicSettlement interface {
	verifyLaunchPoolInstall(*LaunchPoolContractRunTime, *wwire.RemoteSignMoreData_Contract) (*DealInfo, error)
	registerSigningReceipts(*ContractRuntimeBase, *wwire.RemoteSignMoreData_Contract) error
	verifyContractWithdrawal(*ContractRuntimeBase, *wwire.RemoteSignMoreData_Contract, *swire.MsgTx, *DealInfo) error
	planContractWithdrawal(*SwapContractRuntime, int, []int64) (*DealInfo, error)
	stageContractWithdrawal(*SwapContractRuntime, *DealInfo) error
	dispatchContractWithdrawal(*SwapContractRuntime) error
	hasContractDepositAnchor(*wwire.RemoteSignMoreData_Contract) bool
	prepareContractDepositDispatch(*ContractRuntimeBase, *swire.MsgTx) (stpDepositDispatch, error)
	deferPublicInvokeResult(reason string) bool
	publicSettlementLiquidity(*SwapContractRuntime) (*Decimal, bool, error)
}

// Bound to one otherwise authorized deposit anchor. The contract supplies
// its own ledger height; zero means a deployment that has no invoke item.
// At dispatch, each policy checks only the actual signed transactions.
type stpDepositDispatch func(height int, signed []*swire.MsgTx) error

func publicContractAssetExecution(runtime ContractRuntime) stpContractAssetExecution {
	if runtime == nil {
		return nil
	}
	asset := runtime.GetAssetName()
	if asset == nil {
		return nil
	}
	adapter, _ := stpAssetProtocols.byName[asset.Protocol].(stpContractAssetExecution)
	return adapter
}

// Public contract ledger inputs are normalized only after the owning adapter
// has authenticated the chain location and beneficiary. No proof encoding is
// retained in the shared block/invoke data structure.
type authenticatedContractInput struct {
	protocol, contractURL, recipient, outpoint string
	invokeParam                                string
	output                                     *TxOutput
	// Ephemeral RGB owner capability; only forwarded within the current L1 call.
	depositAnchor *rgb11DepositHandoff
}

type stpPublicAssetMetadata interface {
	initializePublicTicker(*ContractRuntimeBase)
	restorePublicMetadata(*ContractRuntimeBase) error
}

type stpPublicTickerLookup interface {
	fallbackPublicTicker(*ContractRuntimeBase, *indexer.AssetName) *indexer.TickerInfo
}

type stpPublicDepositLedger interface {
	reconcilePublicSettlements(*ContractRuntimeBase)
	preparePublicL1Invokes(*ContractRuntimeBase, *InvokeDataInBlock) error
	loadPublicInvokeOutput(*ContractRuntimeBase, *SwapHistoryItem) *TxOutput
}

// A protocol may account for BTC carrier sats separately from the assets it
// credits on SatoshiNet. Proof verification alone does not imply this policy.
type stpPublicDepositPolicy interface {
	l1DepositServiceFee(carrierSats int64) int64
	l1DepositPlannedValue(remainingSats int64) int64
	l1DepositAnchoredValue(remainingSats, signedAnchorSats int64) int64
	depositAnchorAsset(*ContractRuntimeBase) *AssetName
}

func publicContractProtocol(runtime ContractRuntime) STPAssetProtocol {
	if runtime == nil {
		return nil
	}
	asset := runtime.GetAssetName()
	if asset == nil || indexer.IsPlainAsset(asset) {
		return nil
	}
	switch runtime.GetTemplateName() {
	case TEMPLATE_CONTRACT_TRANSCEND, TEMPLATE_CONTRACT_AMM, TEMPLATE_CONTRACT_SWAP, TEMPLATE_CONTRACT_DAO, TEMPLATE_CONTRACT_FAUCET, TEMPLATE_CONTRACT_LAUNCHPOOL:
		return stpAssetProtocols.byName[asset.Protocol]
	}
	return nil
}

func proofBackedPublicSettlement(runtime ContractRuntime) stpProofBackedPublicSettlement {
	adapter, _ := publicContractProtocol(runtime).(stpProofBackedPublicSettlement)
	return adapter
}

func publicDepositLedger(runtime ContractRuntime) stpPublicDepositLedger {
	adapter, _ := publicContractProtocol(runtime).(stpPublicDepositLedger)
	return adapter
}

func publicDepositPolicy(runtime ContractRuntime) stpPublicDepositPolicy {
	adapter, _ := publicContractProtocol(runtime).(stpPublicDepositPolicy)
	return adapter
}

func (p *ContractRuntimeBase) contractDepositAnchorAsset(output *TxOutput) *AssetName {
	if adapter := publicDepositPolicy(p.runtime); adapter != nil {
		return adapter.depositAnchorAsset(p)
	}
	if !output.HasAsset() {
		return &AssetName{AssetName: indexer.ASSET_PLAIN_SAT, N: 1}
	}
	return &AssetName{
		AssetName: output.Assets[0].Name, // TODO 可能有brc20在前面？
		N:         int(output.Assets[0].BindingSat),
	}
}

func (p *ContractRuntimeBase) contractAssetTicker() *indexer.TickerInfo {
	if p.stp == nil || p.runtime == nil || p.runtime.GetAssetName() == nil {
		return nil
	}
	name := p.runtime.GetAssetName()
	info := p.stp.GetTickerInfo(name)
	if info == nil {
		// Preserve ordinary ticker lookup; only a protocol with an independent
		// authenticated registry may opt into a fallback.
		if lookup, ok := stpAssetProtocols.byName[name.Protocol].(stpPublicTickerLookup); ok {
			info = lookup.fallbackPublicTicker(p, name)
		}
	}
	if info != nil && info.AssetName != *name {
		return nil
	}
	return info
}

func (p *ContractRuntimeBase) restorePublicAssetMetadata() error {
	if adapter, ok := publicContractProtocol(p.runtime).(stpPublicAssetMetadata); ok {
		return adapter.restorePublicMetadata(p)
	}
	return nil
}
