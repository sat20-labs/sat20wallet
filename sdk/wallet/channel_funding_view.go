package wallet

import (
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
)

// Review actions only choose an entry point. PreviewChannelFunding alone
// distinguishes existing anchors, control by a contract, and unanchored funds.
type ChannelFundingAction string

const (
	channelFundingReviewOpen    ChannelFundingAction = "review_open"
	channelFundingReviewRebuild ChannelFundingAction = "review_rebuild"
	channelFundingOpen          ChannelFundingAction = "open"
	channelFundingRebuild       ChannelFundingAction = "rebuild"
)

type channelStakeDisplayResult struct {
	info *sindexer.MinerInfo
	err  error
}

func (p *Manager) populateChannelFundingDisplay(w common.Wallet, view *ChannelFundingView) {
	if view.State == "active" {
		rows := make([]DisplayAsset, 0, len(view.OutsideAssets))
		for _, asset := range view.OutsideAssets {
			if asset.Amount.Sign() > 0 {
				rows = append(rows, channelFundingAsset(asset))
			}
		}
		view.AddressAssets = rows
		if channel := p.GetActiveChannelWithId(view.Address); len(rows) != 0 && channel != nil {
			channel.Mutex.RLock()
			initiator := channel.IsInitiator
			channel.Mutex.RUnlock()
			view.CanReviewExpand = initiator && checkAssetChannelPreviewReady(channel) == nil
		}
		return
	}
	// The inactive screen previously requested a Bitcoin address summary and,
	// when unresolved, one miner-info read in parallel. Keep that read budget.
	// This is display only: a missing miner row never authorizes opening.
	var stakeResult chan channelStakeDisplayResult
	if view.State == "unchecked" {
		stakeResult = make(chan channelStakeDisplayResult, 1)
		address := view.Address
		go func() {
			info, err := p.readChannelStakeDisplay(w, address)
			stakeResult <- channelStakeDisplayResult{info: info, err: err}
		}()
	}
	rows, err := p.readChannelAddressAssetDisplay(view.Address)
	if stakeResult != nil {
		stake := <-stakeResult
		if stake.err != nil {
			err = stake.err
		} else if stake.info != nil {
			view.State, view.StakeAsset, view.StakeAmount = "staked", stake.info.AssetName, stake.info.AssetAmt
		}
	}
	if err != nil {
		view.DisplayError = err.Error()
		return
	}
	view.AddressAssets = rows
	if view.State == "unchecked" {
		if len(rows) == 0 {
			view.FundingAction = channelFundingReviewOpen
		} else {
			view.FundingAction = channelFundingReviewRebuild
		}
	}
}

func (p *Manager) readChannelStakeDisplay(w common.Wallet, address string) (*sindexer.MinerInfo, error) {
	pubkey := w.GetPaymentPubKey()
	if pubkey == nil || p.l2IndexerClient == nil {
		return nil, fmt.Errorf("stake state is unavailable")
	}
	info, err := p.l2IndexerClient.GetMinerInfo(pubkey.SerializeCompressed())
	if errors.Is(err, errMinerInfoNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read stake state: %w", err)
	}
	if info == nil || info.MinerInfo == nil {
		return nil, fmt.Errorf("stake state is unavailable")
	}
	if info.ChannelAddr == address {
		return info.MinerInfo, nil
	}
	return nil, nil
}

func channelFundingAsset(asset indexer.AssetInfo) DisplayAsset {
	return DisplayAsset{AssetName: asset.Name, Amount: asset.Amount.String(), BindingSat: asset.BindingSat}
}

func (p *Manager) readChannelAddressAssetDisplay(address string) ([]DisplayAsset, error) {
	if p.l1IndexerClient == nil {
		return nil, fmt.Errorf("Bitcoin assets are unavailable")
	}
	summary, err := p.GetAssetSummary(address)
	if err != nil {
		return nil, err
	}
	rows := make([]DisplayAsset, 0, len(summary.Data))
	var btc *indexer.AssetInfo
	for _, asset := range summary.Data {
		if asset == nil || asset.Amount.Sign() <= 0 {
			continue
		}
		switch {
		case asset.Name.Protocol != "":
			rows = append(rows, channelFundingAsset(*asset))
		case asset.Name.Type == "*" && (btc == nil || btc.Name.Type != "*"):
			// Preserve the existing address-total preference over plain sats.
			btc = asset
		case asset.Name.Type == "" && btc == nil:
			btc = asset
		}
	}
	if btc != nil {
		rows = append([]DisplayAsset{channelFundingAsset(*btc)}, rows...)
	}
	return rows, nil
}
