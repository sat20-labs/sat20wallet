package wallet

import (
	"context"
	"fmt"

	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// STPAssetDeploymentRequest supplies local deployment terms and opaque
// protocol inputs. Preparation may publish the fixed asset identity, but only
// the normal contract flow authorizes and signs a deployment.
type STPAssetDeploymentRequest struct {
	Owner             common.Wallet
	Template          string
	Content           string
	RequestID         string
	SubAccountIndex   int
	AssetDependencies map[string][]byte
}

type stpAssetDeploymentAdapter interface {
	prepareAssetDeployment(context.Context, *Manager, STPAssetDeploymentRequest, []byte) (string, error)
}

func (p *Manager) PrepareSTPAssetDeployment(ctx context.Context, request STPAssetDeploymentRequest) (string, error) {
	if len(request.AssetDependencies) == 0 {
		return request.Content, nil
	}
	// One preparation may mutate local asset state. Resolve and validate the
	// entire dependency set before attempting to prepare any of it.
	if len(request.AssetDependencies) != 1 {
		return "", fmt.Errorf("contract deployment requires at most one asset preparation")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for name, data := range request.AssetDependencies {
		adapter, ok := stpAssetProtocols.byName[name].(stpAssetDeploymentAdapter)
		if !ok || len(data) == 0 {
			return "", fmt.Errorf("unsupported or empty asset deployment dependency %q", name)
		}
		if !p.stpDeploymentOwnerCurrent(request.Owner) {
			return "", fmt.Errorf("asset deployment wallet identity changed")
		}
		return adapter.prepareAssetDeployment(ctx, p, request, data)
	}
	return "", fmt.Errorf("missing asset deployment dependency")
}

func (p *Manager) stpDeploymentOwnerCurrent(owner common.Wallet) bool {
	if owner == nil || owner.GetPaymentPubKey() == nil {
		return false
	}
	current, err := p.captureWalletIdentity()
	return err == nil && current.GetWalletId() == owner.GetWalletId() &&
		current.GetPaymentPubKey() != nil && current.GetPaymentPubKey().IsEqual(owner.GetPaymentPubKey())
}
