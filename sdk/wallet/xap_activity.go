//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"context"
	"io/fs"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

func (p *Manager) XAPActivity(ctx context.Context, instance string, chain uint32, files fs.FS, proofs string) ([]xap.PlanActivity, error) {
	s, err := p.planSession(instance)
	if err != nil {
		return nil, err
	}
	w, err := p.xapWallet(s)
	if err != nil {
		return nil, err
	}
	h, err := xap.NewHostWallet(w, s.scope.Account)
	if err != nil {
		return nil, err
	}
	c, err := devPlanClient(ctx, s, files, proofs)
	if err != nil {
		return nil, err
	}
	rows, err := c.ReadActivity(ctx, h, chain)
	if err != nil {
		return nil, err
	}
	if err := p.checkXAPScope(s); err != nil {
		return nil, err
	}
	return rows, nil
}

func (p *Manager) TrackXAPItem(ctx context.Context, chain uint32, instance, genesis, id string, n uint32, register bool, files fs.FS, proofs string) (DevPaymentView, error) {
	if chain == envelope.PlanBTC {
		return p.trackBTCItem(ctx, instance, id, &n, register, files, proofs)
	}
	if chain != envelope.PlanETH {
		return DevPaymentView{}, indexapi.ErrRequest
	}
	s, err := p.planSession(instance)
	if err != nil {
		return DevPaymentView{}, err
	}
	c, err := devPlanClient(ctx, s, files, proofs)
	if err != nil {
		return DevPaymentView{}, err
	}
	return p.trackXAPETH(ctx, s, c, genesis, id, register, &n)
}
