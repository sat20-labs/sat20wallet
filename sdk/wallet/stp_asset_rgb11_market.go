package wallet

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	swire "github.com/sat20-labs/satoshinet/wire"
)

func (rgb11STPProtocol) prepareAssetMarketDeposit(p *Manager, name *indexer.AssetName) (*assetMarketDepositPlan, error) {
	binding, err := p.resolveRGB11ChainAsset(name, true)
	if err != nil {
		return nil, err
	}
	if err := p.requireRGB11PublicRegistrationForID(&binding.name, binding.contractID); err != nil {
		return nil, err
	}
	return &assetMarketDepositPlan{name: binding.name,
		submit: func(contract ContractRuntime, recipient, amount string, feeRate int64) (string, error) {
			return p.submitRGB11Deposit(contract, recipient, binding.name.String(), amount, feeRate, binding)
		}}, nil
}

func (rgb11STPProtocol) submitAssetMarketInvoke(p *Manager, contract ContractRuntime, name *indexer.AssetName, request, amount string, feeRate int64) (string, error) {
	var invoke InvokeParam
	if json.Unmarshal([]byte(request), &invoke) != nil || invoke.Action != INVOKE_API_DEPOSIT {
		return "", fmt.Errorf("RGB11 L1 contract funding requires an authenticated deposit intent")
	}
	return p.submitRGB11Deposit(contract, p.GetWallet().GetAddress(), name.String(), amount, feeRate, nil)
}

func (rgb11STPProtocol) prepareAssetMarketWithdrawal(p *Manager, name *indexer.AssetName) (*assetMarketWithdrawal, error) {
	ticker := p.GetSendTickerInfo_SatsNet(name)
	if ticker == nil {
		return nil, fmt.Errorf("can't get ticker info %s", name.String())
	}
	address := p.wallet.GetAddress()
	return &assetMarketWithdrawal{ticker: ticker, useRuntimeTicker: true, readBalance: func() (*Decimal, error) {
		return p.GetAssetBalance_SatsNet(address, name), nil
	}}, nil
}

func (rgb11STPProtocol) checkAssetMarketInvoke(p *Manager, runtime ContractRuntime, param *InvokeParam) error {
	if runtime.GetRuntimeBase().rgb11PublicContract() {
		return p.checkRGBWithdrawRoot(param)
	}
	return nil
}

func (rgb11STPProtocol) registerAssetMarketName(p *Manager, name *indexer.AssetName) (*indexer.AssetName, error) {
	registered, err := p.RGB11ChainAsset(name, true)
	if err != nil {
		return nil, err
	}
	if err := p.requireRGB11PublicRegistration(registered); err != nil {
		return nil, err
	}
	return registered, nil
}

func (p *Manager) submitRGB11Deposit(contract ContractRuntime, recipient, asset, amount string, feeRate int64,
	binding *rgb11VerifiedChainAsset) (string, error) {
	ctx := context.Background()
	owner, err := p.captureWalletIdentity()
	if err != nil {
		return "", err
	}
	deposit, err := p.prepareRGB11DepositWithBinding(ctx, contract, recipient, asset, amount, feeRate, owner, false, binding)
	if err != nil {
		return "", err
	}
	txid, err := p.resumeRGB11ContractDeposit(ctx, deposit.TransferID, true)
	if err == nil || txid != "" {
		return txid, err
	}
	// Cancel only the original account's prepared transfer, even after a UI switch.
	_, cancelErr := runRGB11ManagedOperationWithManager(p, ctx, rgb11ManagedOperationContinue,
		func() (*rgb11Manager, error) { return p.stpRGB11Scope(owner) },
		func(rgb *rgb11Manager) (struct{}, error) {
			return struct{}{}, rgb.cancelRGB11OutOfBand(deposit.TransferID, false)
		})
	if errors.Is(cancelErr, ErrRGB11OutOfBandRequired) || errors.Is(cancelErr, ErrRGB11BatchAckRequired) {
		return "", err
	}
	if cancelErr == nil {
		cancelErr = p.GetDB().Delete(rgb11DepositKey("send", deposit.TransferID))
	}
	if cancelErr != nil {
		return "", errors.Join(err, fmt.Errorf("cancel RGB11 deposit: %w", cancelErr))
	}
	return "", err
}

var (
	ErrRGBWithdrawRoot          = errors.New("RGB withdrawal requires the root account. Transfer the asset to your root account on SatoshiNet before withdrawing.")
	ErrRGBWithdrawNotRegistered = errors.New("The root account is not registered for RGB withdrawals. Open Account Management and retry account service setup before withdrawing.")
)

func (p *Manager) checkRGBWithdrawRoot(param *InvokeParam) error {
	if param.Action != INVOKE_API_WITHDRAW {
		return nil
	}
	root, err := p.accountManagementRootWallet()
	if err != nil || p.wallet.GetAddress() != root.GetAddress() {
		return ErrRGBWithdrawRoot
	}
	raw, err := base64.StdEncoding.DecodeString(param.Param)
	if err != nil {
		return err
	}
	var withdrawal WithdrawInvokeParam
	if err := withdrawal.Decode(raw); err != nil {
		return err
	}
	if withdrawal.DestAddr != "" && !strings.EqualFold(withdrawal.DestAddr, root.GetAddress()) {
		return ErrRGBWithdrawRoot
	}
	key, err := dkvsindexer.AccountMappingKey(GetChainParam().Name, root.GetAddress())
	if err != nil {
		return err
	}
	client, err := p.ensureDKVSManager().primaryClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(client.requestContext(), dkvsUnmanagedReadTimeout)
	defer cancel()
	record, err := client.GetRecordDirectContext(ctx, key)
	if errors.Is(err, dkvsindexer.ErrRecordNotFound) {
		return ErrRGBWithdrawNotRegistered
	}
	if err != nil {
		return fmt.Errorf("verify RGB withdrawal account registration: %w", err)
	}
	_, _, binding, err := dkvsindexer.ValidateAccountMappingBindingRecord(record)
	if err != nil {
		return fmt.Errorf("verify RGB withdrawal account registration: %w", err)
	}
	if binding.Capabilities&accountServiceCapabilityRGB11Direct == 0 {
		return ErrRGBWithdrawNotRegistered
	}
	return nil
}

func (rgb11STPProtocol) usesContractDepositMaterial(contract ContractRuntime) bool {
	return contract.GetRuntimeBase().rgb11PublicContract()
}

func (rgb11STPProtocol) hasContractDepositMaterial(p *Manager, contract ContractRuntime, point string) (bool, error) {
	return p.HasRGB11DepositMaterial(contract.URL(), point)
}

func (adapter rgb11STPProtocol) resolveSpliceFundingAsset(p *Manager, name *indexer.AssetName) (*indexer.AssetName, error) {
	return adapter.registerAssetMarketName(p, name)
}

func (rgb11STPProtocol) checkFundingAdmission(p *Manager, name *indexer.AssetName) error {
	return p.requireRGB11PublicRegistration(name)
}

func (adapter rgb11STPProtocol) preselectSpliceFunding(p *Manager, request STPAssetInputRequest) (*STPAssetInputs, error) {
	return adapter.PrepareInputs(p, request)
}

func (rgb11STPProtocol) localSpliceFunding(p *Manager, channel *Channel, name *indexer.AssetName,
	points []string, evidence *ChannelReservationEvidence) ([]*TxOutput, error) {
	facts, err := stpRGBPriorReservationEvidence(evidence)
	if err != nil || facts == nil || facts.channel != channel {
		return nil, errSTPRGBEvidenceMissing
	}
	channel.Mutex.RLock()
	owner := channel.LocalWallet()
	channel.Mutex.RUnlock()
	if owner == nil {
		return nil, ErrRGB11OperationScopeChanged
	}
	scope, err := p.stpRGB11Scope(owner)
	if err != nil {
		return nil, err
	}
	local, err := facts.useView().localFundingAsset(p, name)
	if err != nil {
		return nil, err
	}
	return scope.ownedSpliceOutputs(local, points)
}

func (rgb11STPProtocol) beginChannelAssetWrite(p *Manager) (func(), error) {
	return p.beginAccountWrite(rgb11AccountManagedProviderID, nil)
}

func (rgb11STPProtocol) validateManagedCarrier(p *Manager, channel *Channel, output *TxOutput, asset indexer.AssetInfo) error {
	return p.CheckRGB11ChannelUTXO(channel, output, asset)
}

func (rgb11STPProtocol) requirePublicAsset(p *Manager, name *indexer.AssetName) error {
	if _, err := dkvsindexer.RGB11NameKey(name.Ticker); err != nil {
		return ErrRGB11PublicIdentityMismatch
	}
	if p == nil || p.cfg == nil || p.cfg.IndexerL2 == nil {
		return fmt.Errorf("RGB11 public registration service is unavailable")
	}
	return p.VerifyRGB11PublicRegistration(name.String())
}

func (rgb11STPProtocol) validateAssetSignRequest(p *Manager, req *wwire.SignReq) (*STPAssetSignContext, error) {
	var envelope wwire.RemoteSignMoreData_Contract
	if err := json.Unmarshal(req.MoreData, &envelope); err != nil {
		return nil, err
	}
	dependency, err := rgbSignFromWire(&envelope)
	if err != nil {
		return nil, err
	}
	if dependency.Proof == nil {
		return nil, fmt.Errorf("missing RGB signing proof")
	}
	expected := 1
	if dependency.PairedDescend {
		expected = 2
		if req.Reason != "contract" || req.CommitHeight != -1 || len(envelope.Tx) != expected ||
			envelope.Tx[1] == nil || envelope.Tx[1].L1Tx || envelope.Tx[1].NotSign || envelope.Tx[1].Reason != "descend" {
			return nil, fmt.Errorf("RGB11 signing requires one Bitcoin transaction and its paired descend")
		}
	}
	if len(envelope.Tx) != expected || envelope.Tx[0] == nil || !envelope.Tx[0].L1Tx || envelope.Tx[0].NotSign || envelope.Tx[0].Reason != "" {
		return nil, fmt.Errorf("RGB11 signing requires one L1 transaction")
	}
	if req.Reason == "unstake" {
		if dependency.PairedDescend || len(dependency.Receipts) != 0 ||
			envelope.Action != "unstake" || req.CommitHeight != -1 {
			return nil, fmt.Errorf("unexpected asset proof for unstake request")
		}
		expectedTx, err := DecodeMsgTx(envelope.Tx[0].Tx)
		if err != nil {
			return nil, err
		}
		return &STPAssetSignContext{checkLocalDispatch: p.requireCoreL1Branch, rebuildChannelSend: func(tx *wire.MsgTx) ([]*TxOutput, error) {
			if !equalSTPBitcoinTx(tx, expectedTx) {
				return nil, fmt.Errorf("unstake asset proof does not match its transaction")
			}
			inputs, _, err := p.rebuildRGB11TxOutput(tx, dependency.Proof, false)
			return inputs, err
		}}, nil
	}
	if req.Reason != "contract" {
		return nil, fmt.Errorf("unexpected asset proof outside contract or unstake signing")
	}
	signing := &STPAssetSignContext{checkLocalDispatch: p.requireCoreL1Branch, verifyContract: func(contract ContractRuntime) error {
		if contract == nil || !contract.GetRuntimeBase().rgb11PublicContract() || contract.URL() != envelope.ContractURL {
			return fmt.Errorf("RGB contract does not match the authenticated signing request")
		}
		return nil
	}}
	if dependency.PairedDescend {
		signing.beforeBroadcast = func(contract ContractRuntime, bitcoin []*wire.MsgTx, satsnet []*swire.MsgTx) error {
			if err := signing.VerifyContract(contract); err != nil {
				return err
			}
			return p.recordRGB11ContractBroadcast(contract.GetRuntimeBase().GetLocalWallet(), envelope.ContractURL, bitcoin, satsnet, dependency.Proof, contract.GetRuntimeBase().GetCoreNodePubKey())
		}
	}
	return signing, nil
}

func (rgb11STPProtocol) buildContractDepositAnchor(p *Manager, ctx context.Context, contract ContractRuntime, destination string,
	output *TxOutput, asset *AssetName, memo []byte) (*swire.MsgTx, error) {
	return p.CreateRGB11DepositAnchor(ctx, contract, destination, output, asset, memo)
}

func expansionRGBSources(raw []byte) (map[string]indexer.AssetInfo, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	inventory, err := rgb11wallet.DecodeChannelInventory(raw)
	if err != nil {
		return nil, err
	}
	sources := make(map[string]indexer.AssetInfo, len(inventory.Sources))
	for _, source := range inventory.Sources {
		sources[source.OutPoint] = indexer.AssetInfo{Name: source.AssetName, Amount: source.Amount}
	}
	return sources, nil
}

func (rgb11STPProtocol) rebuildContractAssetSend(p *ContractRuntimeBase, tx *wire.MsgTx, req *wwire.RemoteSignMoreData_Contract) (*contractAssetSendView, error) {
	dependency, err := rgbSignFromWire(req)
	if err != nil {
		return nil, err
	}
	if dependency.Proof == nil {
		return nil, fmt.Errorf("RGB11 channel signing requires a validated proof")
	}
	manager := p.stp.GetWalletMgr()
	inputs, outputs, err := manager.rebuildRGB11TxOutput(tx, dependency.Proof, false)
	if err != nil {
		return nil, err
	}
	name := p.runtime.GetAssetName()
	local, err := manager.RGB11LocalAsset(name)
	if err != nil {
		return nil, err
	}
	for _, output := range outputs {
		if output.GetAsset(local) != nil {
			return &contractAssetSendView{inputs: inputs, outputs: outputs, outputAsset: local, metadataOutsideTx: true, omitAssetlessChange: true}, nil
		}
	}
	return nil, fmt.Errorf("RGB11 proof does not transfer the contract asset %s", name)
}

func (rgb11STPProtocol) registerSigningReceipts(p *ContractRuntimeBase, req *wwire.RemoteSignMoreData_Contract) error {
	return p.registerRGB11SigningReceipts(req)
}

func (rgb11STPProtocol) verifyContractWithdrawal(p *ContractRuntimeBase, req *wwire.RemoteSignMoreData_Contract, descend *swire.MsgTx, deal *DealInfo) error {
	return p.verifyRGB11ContractWithdrawal(req, descend, deal)
}

func (rgb11STPProtocol) planContractWithdrawal(p *SwapContractRuntime, height int, items []int64) (*DealInfo, error) {
	return p.genRGB11WithdrawInfo(height, items)
}

func (rgb11STPProtocol) stageContractWithdrawal(p *SwapContractRuntime, deal *DealInfo) error {
	return p.stageRGB11ContractWithdrawal(deal)
}

func (rgb11STPProtocol) dispatchContractWithdrawal(p *SwapContractRuntime) error {
	return p.withdrawRGB11Contract()
}

var _ stpPublicDepositPolicy = rgb11STPProtocol{}

func (rgb11STPProtocol) l1DepositServiceFee(_ int64) int64 {
	// The BTC carrier stays locked for the asset; it is not a fee.
	return 0
}

func (rgb11STPProtocol) l1DepositPlannedValue(_ int64) int64 {
	// Only the asset quantity crosses to SatoshiNet, not its carrier sats.
	return 0
}

func (rgb11STPProtocol) l1DepositAnchoredValue(_, signedAnchorSats int64) int64 {
	return signedAnchorSats
}

func (rgb11STPProtocol) depositAnchorAsset(p *ContractRuntimeBase) *AssetName {
	// The anchor maps the authenticated local holding to the public asset name.
	return p.GetAssetNameV2()
}

func (rgb11STPProtocol) deferPublicInvokeResult(reason string) bool {
	// A BTC withdrawal is not a result until its anchored pair can be
	// verified and atomically applied to the public contract ledger.
	return reason == INVOKE_RESULT_WITHDRAW
}

func (rgb11STPProtocol) prepareContractDepositDispatch(p *ContractRuntimeBase, tx *swire.MsgTx) (stpDepositDispatch, error) {
	return p.stp.GetWalletMgr().prepareRGB11DepositDispatch(context.Background(), p.runtime, tx)
}

// Classify the signed transaction's wire form, not a sender-controlled
// Action/Reason label. This does not authenticate any asset: it prevents a
// candidate from falling through if the strict proof checks reject it.
func (rgb11STPProtocol) hasContractDepositAnchor(req *wwire.RemoteSignMoreData_Contract) bool {
	for _, info := range req.Tx {
		if info == nil || info.L1Tx {
			continue
		}
		tx, err := DecodeMsgTx_SatsNet(info.Tx)
		if err != nil || tx == nil || len(tx.TxIn) != 1 || tx.TxIn[0] == nil {
			continue
		}
		// Same shape as SatoshiNet IsAnchorTx, without importing the
		// full node into WASM. The strict parser validates other fields.
		prev := tx.TxIn[0].PreviousOutPoint
		if prev.Index != swire.AnchorTxOutIndex || prev.Hash != (chainhash.Hash{}) {
			continue
		}
		for _, output := range tx.TxOut {
			for _, asset := range output.Assets {
				if asset.Name.Protocol == rgb11wallet.Protocol {
					return true
				}
			}
		}
		// The existing codec recognizes a witness-only or a damaged
		// commitment even when the transport omitted the claimed asset.
		if _, present, _ := sindexer.NativeAssetProof(tx); present {
			return true
		}
	}
	return false
}

func (rgb11STPProtocol) publicSettlementLiquidity(p *SwapContractRuntime) (*Decimal, bool, error) {
	// Only the pool owner can consult validated sources to quote liquidity.
	if p.localWallet == nil {
		return nil, false, nil
	}
	list, err := p.stp.GetWalletMgr().readRGBPoolList(p.localWallet, p.ChannelAddr, *p.GetAssetName())
	if err != nil {
		return nil, false, err
	}
	if list.amount == nil {
		return nil, true, nil
	}
	return list.amount.Clone(), true, nil
}

func (rgb11STPProtocol) verifyLaunchPoolInstall(p *LaunchPoolContractRunTime, req *wwire.RemoteSignMoreData_Contract) (*DealInfo, error) {
	return p.verifyRGB11LaunchAnchor(req)
}

func (rgb11STPProtocol) presentAssetTicker(info *indexer.TickerInfo) {
	info.DisplayName = info.AssetName.Ticker
}

func (rgb11STPProtocol) peerSpliceOutTicker(p *Manager, channel *Channel, name *indexer.AssetName) *indexer.TickerInfo {
	if info := localSpliceOutTicker(channel, name); info != nil {
		return info
	}
	return p.GetSendTickerInfo_SatsNet(name)
}

// Splice-out uses only the accepted L2 asset identity and precision, not
// registration, issuance, or an L1 ticker. Pending outputs are not metadata.
func localSpliceOutTicker(channel *Channel, name *indexer.AssetName) *indexer.TickerInfo {
	if channel == nil || name == nil {
		return nil
	}
	channel.Mutex.RLock()
	defer channel.Mutex.RUnlock()
	var info *indexer.TickerInfo
	for point, output := range channel.UtxosL2 {
		if output == nil || output.OutPointStr != point || output.Height() <= 0 {
			continue
		}
		asset, err := output.OutValue.Assets.Find(name)
		if err != nil || asset == nil {
			continue
		}
		if asset.BindingSat != 0 || asset.Amount.Validate() != nil || asset.Amount.Sign() <= 0 {
			return nil
		}
		if info != nil && info.Divisibility != asset.Amount.Precision {
			return nil
		}
		info = &indexer.TickerInfo{AssetName: asset.Name, Divisibility: asset.Amount.Precision}
	}
	return info
}
