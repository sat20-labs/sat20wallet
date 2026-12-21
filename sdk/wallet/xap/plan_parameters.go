//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"io/fs"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// WithPlanKeys binds local parameters to the existing pinned IndexClient.
// The catalog digest must come from local configuration, never the endpoint.
// Use verifier-only files for recovery and the prover bundles for signing.
func (c *IndexClient) WithPlanKeys(ctx context.Context, dir fs.FS, pin [32]byte, prove bool, relations ...string) (*IndexClient, *txcore.PlanKeys, error) {
	return c.bindPlan(ctx, pin, func() (*txcore.PlanKeys, error) {
		return txcore.LoadPlanKeys(dir, pin, prove, relations...)
	})
}

// WithWebPlan reuses public material only. Repeat the live instance, catalog
// and rule checks for every payment, including a change of amount.
func (c *IndexClient) WithWebPlan(ctx context.Context, pin [32]byte, relation string) (*IndexClient, *txcore.PlanKeys, error) {
	return c.bindPlan(ctx, pin, func() (*txcore.PlanKeys, error) {
		return txcore.ReuseWebPlan(pin, relation)
	})
}

func (c *IndexClient) bindPlan(ctx context.Context, pin [32]byte, load func() (*txcore.PlanKeys, error)) (*IndexClient, *txcore.PlanKeys, error) {
	s, err := c.AccountStatus(ctx)
	if err != nil {
		return nil, nil, err
	}
	if s.Rules.BasketKey == "" && s.Rules.CKey == "" {
		return nil, nil, indexapi.ErrInstance
	}
	if c.usingBalance() {
		if c.pages.proofs == "" {
			if err := c.RefreshPayment(ctx); err != nil {
				return nil, nil, err
			}
		}
		if c.pages.proofs != indexapi.Hex(pin) {
			return nil, nil, indexapi.ErrInstance
		}
		return c.bindAccountPlan(ctx, s, load)
	}
	progress, err := c.PlanProgress(ctx)
	if err != nil {
		return nil, nil, err
	}
	if progress.HostQuery != s.HostQuery || progress.Proofs != indexapi.Hex(pin) {
		return nil, nil, indexapi.ErrInstance
	}
	client, keys, err := c.bindAccountPlan(ctx, s, load)
	if err != nil {
		return nil, nil, err
	}
	// Keep the verified catalog identity with the public read session.
	bound := *client
	bound.catalog = progress.Proofs
	return &bound, keys, nil
}

func (c *IndexClient) bindAccountPlan(ctx context.Context, s indexapi.AccountStatus, load func() (*txcore.PlanKeys, error)) (*IndexClient, *txcore.PlanKeys, error) {
	keys, err := load()
	if err != nil {
		return nil, nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, nil, err
	}
	_, profile, err := txscript.BindPlanKeys(s, s.Rules.ETHGenesis, keys)
	if err != nil {
		return nil, nil, err
	}
	if profile == nil {
		if c.semi != nil {
			return nil, nil, indexapi.ErrInstance
		}
		return c, keys, nil
	}
	client, err := c.WithNativeM(profile)
	if err != nil {
		return nil, nil, err
	}
	return client, keys, nil
}
