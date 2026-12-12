package wallet

import (
	"context"
	"fmt"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

type STPAssetNoticeServices struct {
	FindContract func(string) ContractRuntime
	PeerKey      func() []byte
	Relay        func(common.Wallet, string, string) error
}

type stpAssetNoticeAdapter interface {
	assetNoticeStages() map[string]string
	handleAssetNotice(context.Context, *Manager, *wwire.ActionResultNotify, []byte, STPAssetNoticeServices) error
}

type stpAssetNoticeRoute struct {
	protocol string
	stage    string
}

// Convert only registered transport selectors before signing the peer message.
func encodeSTPAssetNotice(req *wwire.ActionResultNotify) {
	route, ok := stpAssetProtocols.noticeRoutes[req.Action]
	if !ok {
		return
	}
	req.AssetDependencies = map[string][]byte{route.protocol: []byte(req.Reason)}
	req.Action, req.Reason = route.stage, ""
}

// IsSTPAssetActionNotice reports whether the Go transport uses this selector.
func IsSTPAssetActionNotice(action string) bool {
	_, ok := stpAssetProtocols.noticeRoutes[action]
	return ok
}

func isAssetNoticeStage(action string) bool {
	return action == wwire.ContractDepositPrepare || action == wwire.ContractDepositPeerPrepare
}

// The transport authenticates the stage and dependency bytes. The registered
// adapter resolves the dependency against the actual local contract.
func (p *Manager) HandleSTPAssetActionNotice(ctx context.Context, req *wwire.ActionResultNotify, services STPAssetNoticeServices) (bool, error) {
	if req == nil {
		return false, nil
	}
	stage := isAssetNoticeStage(req.Action)
	if !stage && !IsSTPAssetActionNotice(req.Action) && len(req.AssetDependencies) == 0 {
		return false, nil
	}
	if !stage || req.Id != 0 || req.Result != 0 || req.Reason != "" || len(req.AssetDependencies) != 1 {
		return true, fmt.Errorf("invalid asset action notice")
	}
	for protocol, raw := range req.AssetDependencies {
		adapter, ok := stpAssetProtocols.byName[protocol].(stpAssetNoticeAdapter)
		if !ok || len(raw) == 0 {
			return true, fmt.Errorf("unsupported asset action dependency")
		}
		return true, adapter.handleAssetNotice(ctx, p, req, raw, services)
	}
	return true, fmt.Errorf("missing asset action dependency")
}
