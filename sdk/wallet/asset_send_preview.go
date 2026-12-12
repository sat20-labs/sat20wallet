package wallet

import (
	"context"
	"errors"
	"fmt"
	"strings"

	indexer "github.com/sat20-labs/indexer/common"
)

var (
	ErrInvalidAssetSendPreview = errors.New("send preview is missing, expired, or no longer matches this payment")
)

// AssetSendPreview contains only the information needed by the common send
// dialog. Candidate inputs, transport records and consignment stay in SDK.
type AssetSendPreview struct {
	Mode    string `json:"mode"`
	ID      string `json:"previewId,omitempty"`
	FeeSats string `json:"feeSats,omitempty"`
	Warning string `json:"warning,omitempty"`
	TxID    string `json:"-"` // exact witness identity for native callers; not needed by the dialog
}

type stpAddressPreviewAdapter interface {
	previewAddressSend(*Manager, context.Context, *indexer.AssetName, string, string, string, int64) (*AssetSendPreview, error)
	confirmAddressSend(*Manager, context.Context, string, string, string, string, int64) (string, error)
	discardAddressSend(*Manager, string)
}

func (p *Manager) PreviewAssetSend(ctx context.Context, address, asset, amount string, feeRate int64) (*AssetSendPreview, error) {
	name := ParseAssetString(asset)
	if name == nil {
		return nil, fmt.Errorf("invalid asset name %s", asset)
	}
	adapter, _ := stpAssetProtocols.byName[name.Protocol].(stpAddressPreviewAdapter)
	if adapter == nil {
		return &AssetSendPreview{Mode: "basic"}, nil
	}
	view, err := adapter.previewAddressSend(p, ctx, name, address, asset, amount, feeRate)
	if err != nil {
		return nil, err
	}
	view.ID = name.Protocol + "/" + view.ID
	return view, nil
}

// Preview tokens are opaque to callers. A supplied preview cannot fall back
// to rebuilding a transaction, even when it is stale or already consumed.
func (p *Manager) ConfirmAssetSend(ctx context.Context, token, address, asset, amount string, feeRate int64) (string, error) {
	protocol, id, ok := strings.Cut(token, "/")
	name := ParseAssetString(asset)
	adapter, _ := stpAssetProtocols.byName[protocol].(stpAddressPreviewAdapter)
	if !ok || id == "" || name == nil || name.Protocol != protocol || adapter == nil {
		return "", ErrInvalidAssetSendPreview
	}
	return adapter.confirmAddressSend(p, ctx, id, address, asset, amount, feeRate)
}

func (p *Manager) DiscardAssetSendPreview(token string) {
	protocol, id, ok := strings.Cut(token, "/")
	if !ok || id == "" {
		return
	}
	if adapter, ok := stpAssetProtocols.byName[protocol].(stpAddressPreviewAdapter); ok {
		adapter.discardAddressSend(p, id)
	}
}

type assetSendWithResumeReference interface{ assetSendResumeReference() string }

func AssetSendHasResumeReference(err error) bool {
	var resumable assetSendWithResumeReference
	return errors.As(err, &resumable) && resumable.assetSendResumeReference() != ""
}
