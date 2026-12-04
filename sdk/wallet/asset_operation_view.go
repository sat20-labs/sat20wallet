package wallet

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"

	indexer "github.com/sat20-labs/indexer/common"
)

// AssetOperationView is for presentation only. The SDK still validates the
// actual transaction and resolves its eligible inputs at submission.
type AssetOperationView struct {
	Status              string `json:"status"`
	Destination         string `json:"destination,omitempty"`
	Precision           int    `json:"precision"`
	MaximumAmount       string `json:"maximumAmount,omitempty"`
	SuggestedMaxAmount  string `json:"suggestedMaxAmount,omitempty"`
	ServiceFeeSats      string `json:"serviceFeeSats,omitempty"`
	ExitReserveSats     string `json:"exitReserveSats,omitempty"`
	WithdrawalFeeNotice bool   `json:"withdrawalFeeNotice,omitempty"`
	AdvancedSend        bool   `json:"advancedSend"`
}

type AssetMarketQuote struct {
	ServiceFee int64 `json:"serviceFee"`
	NetworkFee int64 `json:"networkFee"`
	TotalFee   int64 `json:"totalFee"`
}

var (
	ErrAssetChannelNotReady    = errors.New("channel is not ready")
	ErrAssetMarketMissing      = errors.New("no cross-layer market for this asset")
	ErrAssetMarketInactive     = errors.New("the cross-layer market is not active")
	ErrAssetMarketExists       = errors.New("the cross-layer market is already deployed")
	ErrAssetMarketQuoteChanged = errors.New("the market deployment fee changed; request a new quote")
)

// Optional asset policy. Neither the WASM adapter nor the business screen
// interprets protocol names or reconstructs a registered asset identity.
type crossLayerAssetPolicy interface {
	checkCrossLayerOperation(*Manager, *indexer.AssetName, string, string) error
}

func (p *Manager) checkAssetMarketPolicy(name *indexer.AssetName, operation, destination string) error {
	if policy, ok := stpAssetProtocols.byName[name.Protocol].(crossLayerAssetPolicy); ok {
		return policy.checkCrossLayerOperation(p, name, operation, destination)
	}
	return nil
}

func (p *Manager) PrepareAssetOperation(operation, network, asset, channelID string) (*AssetOperationView, error) {
	wallet := p.GetWallet()
	if wallet == nil {
		return nil, fmt.Errorf("wallet is not unlocked")
	}
	name := ParseAssetString(asset)
	if name == nil {
		return nil, fmt.Errorf("invalid asset name")
	}
	view := &AssetOperationView{Status: "ready", Destination: wallet.GetAddress()}
	var info *indexer.TickerInfo
	switch operation {
	case "send":
		switch network {
		case "l1":
			info = p.GetTickerInfo(name)
			view.AdvancedSend = canSplitWalletAsset(name)
		case "l2":
			info = p.GetSendTickerInfo_SatsNet(name)
		default:
			return nil, fmt.Errorf("unsupported send network")
		}
	case "lock", "unlock", "splicing_in", "splicing_out":
		ops := map[string]STPAssetOperation{"lock": STPOpLock, "unlock": STPOpUnlock, "splicing_in": STPOpSpliceIn, "splicing_out": STPOpSpliceOut}
		if err := ValidateSTPAsset(name, ops[operation]); err != nil {
			return nil, err
		}
		if channelID == "" && (operation == "lock" || operation == "splicing_in") {
			return &AssetOperationView{Status: "channel_required"}, nil
		}
		channel := p.GetChannel(channelID)
		if err := checkAssetChannelPreviewReady(channel); err != nil {
			return nil, err
		}
		channel.Mutex.RLock()
		if channel.FeeCfg != nil {
			if operation == "splicing_out" {
				view.ServiceFeeSats = strconv.FormatInt(channel.FeeCfg.SplicingOutFee, 10)
			}
		}
		if operation == "unlock" && indexer.IsPlainAsset(name) {
			// Preserve the existing Max safety margin for a unilateral exit.
			// It is a recommendation, not a fee on the regular L2 payment.
			const exitReserveSats = int64(3000)
			view.ExitReserveSats = strconv.FormatInt(exitReserveSats, 10)
			if channel.FeeCfg != nil && channel.LocalCommitment != nil {
				available := max(int64(0), channel.GetAvalaiblePlainSats())
				visible := channel.GetCommitLocalValue(&PLAIN_ASSET)
				suggested := int64(0)
				if visible != nil {
					suggested = min(available, max(int64(0), visible.Int64()-exitReserveSats))
				}
				view.MaximumAmount = strconv.FormatInt(available, 10)
				view.SuggestedMaxAmount = strconv.FormatInt(suggested, 10)
			}
		}
		channel.Mutex.RUnlock()
		if operation == "lock" || operation == "splicing_in" {
			view.Destination = channelID
		}
		if operation == "lock" || operation == "unlock" {
			info = p.GetSendTickerInfo_SatsNet(name)
		} else {
			info = p.fundingTicker(name)
		}
	case "deposit", "withdraw":
		if err := p.checkAssetMarketPolicy(name, operation, view.Destination); err != nil {
			return nil, err
		}
		url, err := p.GetCrossLayerContractURL(name.String())
		if err != nil {
			return nil, err
		}
		if url == "" {
			if operation == "deposit" {
				return &AssetOperationView{Status: "market_required"}, nil
			}
			return nil, ErrAssetMarketMissing
		}
		runtime := p.getRemoteDeployedContract(url)
		if err := validateAssetMarketRuntime(url, name, runtime, operation); err != nil {
			return nil, err
		}
		if operation == "withdraw" {
			view.WithdrawalFeeNotice = true
			info = p.GetSendTickerInfo_SatsNet(name)
		} else {
			info = p.GetTickerInfo(name)
		}
	default:
		return nil, fmt.Errorf("unsupported asset operation %s", operation)
	}
	if indexer.IsPlainAsset(name) {
		view.Precision = 0
		return view, nil
	}
	if info == nil || info.Divisibility < 0 || info.Divisibility > 64 {
		return nil, fmt.Errorf("asset precision is unavailable")
	}
	view.Precision = info.Divisibility
	return view, nil
}

func (p *Manager) prepareAssetMarketDeployment(asset string, feeRate int64) (string, *AssetMarketQuote, error) {
	name := ParseAssetString(asset)
	if name == nil {
		return "", nil, fmt.Errorf("invalid asset name")
	}
	if err := p.checkAssetMarketPolicy(name, "deposit", ""); err != nil {
		return "", nil, err
	}
	url, err := p.GetCrossLayerContractURL(name.String())
	if err != nil {
		return "", nil, err
	}
	if url != "" {
		return "", nil, ErrAssetMarketExists
	}
	content, err := json.Marshal(struct {
		ContractType string             `json:"contractType"`
		AssetName    *indexer.AssetName `json:"assetName"`
	}{TEMPLATE_CONTRACT_TRANSCEND, name})
	if err != nil {
		return "", nil, err
	}
	fee, err := p.QueryFeeForDeployContract(TEMPLATE_CONTRACT_TRANSCEND, string(content), feeRate)
	if err != nil {
		return "", nil, err
	}
	if fee <= 0 || fee > math.MaxInt64-DEFAULT_FEE_SATSNET {
		return "", nil, fmt.Errorf("asset market deployment fee is unavailable")
	}
	return string(content), &AssetMarketQuote{ServiceFee: fee, NetworkFee: DEFAULT_FEE_SATSNET, TotalFee: fee + DEFAULT_FEE_SATSNET}, nil
}

func (p *Manager) QuoteAssetMarket(asset string, feeRate int64) (*AssetMarketQuote, error) {
	_, quote, err := p.prepareAssetMarketDeployment(asset, feeRate)
	return quote, err
}

func (p *Manager) DeployAssetMarket(asset string, feeRate, reviewedServiceFee int64) (string, error) {
	content, quote, err := p.prepareAssetMarketDeployment(asset, feeRate)
	if err != nil {
		return "", err
	}
	if quote.ServiceFee != reviewedServiceFee {
		return "", ErrAssetMarketQuoteChanged
	}
	txID, _, _, err := p.deployContractRemote(TEMPLATE_CONTRACT_TRANSCEND, content, feeRate, false, &reviewedServiceFee)
	return txID, err
}

type stpExactAddressPreviewPolicy interface {
	requiresExactAddressPreview() bool
}

// RequiresExactAssetSendPreview is the browser's common-send policy. Native
// integration and channel callers have their own authenticated entry points.
func RequiresExactAssetSendPreview(name *indexer.AssetName) bool {
	if name == nil {
		return false
	}
	policy, ok := stpAssetProtocols.byName[name.Protocol].(stpExactAddressPreviewPolicy)
	return ok && policy.requiresExactAddressPreview()
}

func canSplitWalletAsset(name *indexer.AssetName) bool {
	if name.Protocol == indexer.PROTOCOL_NAME_RUNES {
		return false // the existing advanced form cannot build a runes split
	}
	return !RequiresExactAssetSendPreview(name)
}

type stpTickerPresentationAdapter interface {
	presentAssetTicker(*indexer.TickerInfo)
}

// AssetTickerPresentation returns a copy so presentation cannot mutate the
// wallet cache. The caller does not choose any protocol behavior.
func AssetTickerPresentation(info *indexer.TickerInfo) *indexer.TickerInfo {
	if info == nil {
		return nil
	}
	view := *info
	if adapter, ok := stpAssetProtocols.byName[view.AssetName.Protocol].(stpTickerPresentationAdapter); ok {
		adapter.presentAssetTicker(&view)
	}
	return &view
}
