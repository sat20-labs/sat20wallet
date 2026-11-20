package wallet

import (
	"context"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
)

// XAPPlanTransfer uses the unlocked runtime and returns a preview without signing
// secrets: exact whole-basket inputs, payments, change and XAP Gas. The amounts
// and holdings are still private wallet information. It neither reserves
// the inputs nor authorizes signing/submission, and does not depend on DKVS.
func (p *Manager) XAPPlanTransfer(ctx context.Context, config XAPAssetConfig, request xapsdk.TransferRequest) (xapsdk.TransferPlan, error) {
	session, manager, err := p.xapAssets(ctx, config)
	if err != nil {
		return xapsdk.TransferPlan{}, err
	}
	keys, err := p.xapKeys(session)
	if err != nil {
		return xapsdk.TransferPlan{}, err
	}
	defer keys.Clear()
	plan, err := manager.PlanTransfer(ctx, keys, request)
	if err != nil {
		return xapsdk.TransferPlan{}, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return xapsdk.TransferPlan{}, err
	}
	return plan, nil
}
