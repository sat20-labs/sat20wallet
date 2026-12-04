package wallet

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	indexer "github.com/sat20-labs/indexer/common"
)

var errAssetSendAwaitingDelivery = errors.New("waiting for recipient mailbox to save the transfer")

type assetSendPreviewBinding struct {
	address, asset, amount string
	feeRate                int64
	generation             uint64
}

func (rgb11STPProtocol) previewAddressSend(p *Manager, ctx context.Context, name *indexer.AssetName, address, asset, amount string, feeRate int64) (*AssetSendPreview, error) {
	if feeRate <= 0 {
		return nil, fmt.Errorf("send preview requires a positive fee rate")
	}
	p.mutex.RLock()
	generation := p.accountGeneration
	p.mutex.RUnlock()
	local, err := p.rgb11WalletAsset(name)
	if err != nil {
		return nil, err
	}
	info := p.GetTickerInfo(local)
	if info == nil {
		return nil, fmt.Errorf("asset ticker %s is unavailable", asset)
	}
	raw, err := rgbAmount(amount, uint8(info.Divisibility))
	if err != nil {
		return nil, err
	}
	binding := &assetSendPreviewBinding{address: address, asset: asset, amount: amount, feeRate: feeRate, generation: generation}
	view, err := p.previewBoundRGBDirectTransfer(ctx, RGB11AddressSendRequest{
		ReceiverAddress: address, AssetName: *local, AmountRaw: raw, FeeRate: feeRate, MinConfirmations: 1,
	}, binding)
	if err != nil {
		return nil, err
	}
	return &AssetSendPreview{Mode: "exact", ID: view.ID, FeeSats: strconv.FormatInt(view.FeeSats, 10), Warning: "recipient_carrier", TxID: view.TxID}, nil
}

func (rgb11STPProtocol) confirmAddressSend(p *Manager, ctx context.Context, id, address, asset, amount string, feeRate int64) (txid string, retErr error) {
	value, ok := p.rgbDirectPreviews.Load(id)
	if !ok {
		return "", ErrInvalidAssetSendPreview
	}
	preview := value.(*rgb11DirectPreview)
	preview.mu.Lock()
	defer preview.mu.Unlock()
	binding := preview.send
	if binding == nil || binding.address != address || binding.asset != asset ||
		binding.amount != amount || binding.feeRate != feeRate || preview.saved || preview.cancelled {
		return "", ErrInvalidAssetSendPreview
	}
	if err := p.adoptRGBDirectPreview(ctx, preview); err != nil {
		return "", err
	}
	defer p.rgbDirectPreviews.CompareAndDelete(id, preview)
	logOwner := preview.manager.Manager
	opLogID := logOwner.beginWalletLog("transfer", "send_asset_l1", "Send L1 asset",
		map[string]string{"destination": address, "asset": asset, "amount": amount})
	// Link the captured account's row before delivery. Immediate or
	// background broadcast updates this one row by transfer ID.
	logOwner.finishWalletLog(opLogID, nil, &RGBTransferView{ID: id, Status: "prepared"})
	defer func() {
		if retErr != nil {
			logOwner.finishWalletLog(opLogID, retErr, nil)
		}
	}()
	result, err := preview.manager.DeliverAndBroadcastConfiguredRGB11AddressTransfer(id)
	if err == nil && result != nil && result.Broadcast && result.TxID == preview.pending[0].State.WitnessTxID {
		return result.TxID, nil
	}
	if err == nil {
		err = errAssetSendAwaitingDelivery
	}
	return "", &RGB11SendPendingError{TransferID: id, TxID: preview.pending[0].State.WitnessTxID, Err: err}
}

func (rgb11STPProtocol) discardAddressSend(p *Manager, id string) {
	if value, ok := p.rgbDirectPreviews.Load(id); ok {
		preview := value.(*rgb11DirectPreview)
		preview.mu.Lock()
		defer preview.mu.Unlock()
		if preview.send != nil && !preview.saved {
			preview.cancelled = true
			p.rgbDirectPreviews.CompareAndDelete(id, preview)
		}
	}
}

func (rgb11STPProtocol) requiresExactAddressPreview() bool { return true }
