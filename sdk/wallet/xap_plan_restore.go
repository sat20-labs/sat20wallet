//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"context"
	"io/fs"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/txcore"
)

// RestoreXAPPrivate uses the current HD account and the same local Indexer
// as the T wallet. A concurrent wallet or network change discards the result.
func (p *Manager) RestoreXAPPrivate(ctx context.Context, instance string, files fs.FS, pin [32]byte, chain uint32, mode txcore.DisclosureTier, ticker string) ([]xap.PlanHolding, error) {
	s, err := p.planSession(instance)
	if err != nil {
		return nil, err
	}
	c, k, err := s.client.WithPlanKeys(ctx, files, pin, false)
	if err != nil {
		return nil, err
	}
	w, err := p.xapWallet(s)
	if err != nil {
		return nil, err
	}
	host, err := xap.NewHostWallet(w, s.scope.Account)
	if err != nil {
		return nil, err
	}
	balances, err := c.RecoverPlan(ctx, host, k, chain, mode, ticker)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = p.checkXAPScope(s); err != nil {
		return nil, err
	}
	return balances, nil
}
