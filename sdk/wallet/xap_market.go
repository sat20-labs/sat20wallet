//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"context"
	"io/fs"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (p *Manager) marketHost(instance string) (*xapSession, *xap.HostWallet, error) {
	s, e := p.planSession(instance)
	if e != nil {
		return nil, nil, e
	}
	w, e := p.xapWallet(s)
	if e != nil {
		return nil, nil, e
	}
	h, e := xap.NewHostWallet(w, s.scope.Account)
	return s, h, e
}

func (p *Manager) XAPMarkets(ctx context.Context, instance, ticker string) (map[string]any, error) {
	s, h, e := p.marketHost(instance)
	if e != nil {
		return nil, e
	}
	rows, heads, e := s.client.Markets(ctx, h, ticker)
	if e != nil {
		return nil, e
	}
	if e = p.checkXAPScope(s); e != nil {
		return nil, e
	}
	return map[string]any{"rows": rows, "height": heads.Native.Height, "enabled": wire.MarketGasEnabled()}, nil
}

// Bind the one-use approval to the exact reviewed invocation. Optional
// proof material may arrive later, but cannot change the chosen inputs.
func (p *Manager) QuoteMarket(ctx context.Context, instance string, q xap.MarketOrder, files fs.FS, proofs string) (xap.MarketReview, *DevApproval, *DevBTCReview, error) {
	var z xap.MarketReview
	s, h, e := p.marketHost(instance)
	if e != nil {
		return z, nil, nil, e
	}
	c, e := devPlanClient(ctx, s, files, proofs)
	if e != nil {
		return z, nil, nil, e
	}
	p.mutex.RLock()
	locker := p.utxoLockerL2
	p.mutex.RUnlock()
	if locker == nil || locker.Reload(h.Address()) != nil {
		return z, nil, nil, indexapi.ErrNotReady
	}
	draft, e := c.PreviewMarket(ctx, h, q, locker.IsLocked)
	if e != nil {
		return z, nil, nil, e
	}
	if e = p.checkXAPScope(s); e != nil {
		return z, nil, nil, e
	}
	review, expires := draft.Review(), time.Now().Add(2*time.Minute)
	approval := func(client *xap.IndexClient) *DevApproval {
		a := &DevApproval{scope: s, from: review.Owner, expires: expires}
		a.submit = func(ctx context.Context, m *Manager) (DevPaymentView, error) {
			var no DevPaymentView
			host, e := m.devHost(s, review.Owner)
			if e != nil {
				return no, e
			}
			check := func() error {
				if e := m.checkXAPScope(s); e != nil {
					return e
				}
				if time.Now().After(expires) || locker.Reload(review.Owner) != nil || draft.Locked(locker.IsLocked) {
					return indexapi.ErrChanged
				}
				return ctx.Err()
			}
			if e = check(); e != nil {
				return no, e
			}
			signed, e := client.SignMarket(ctx, host, draft, locker.IsLocked)
			if e != nil {
				return no, e
			}
			if e = check(); e != nil {
				return no, e
			}
			ack, e := client.BroadcastMarket(ctx, signed)
			return devSubmitted(review.Owner, signed.TxID(), ack, e)
		}
		return a
	}
	if review.Relation == "" {
		return review, approval(c), nil, nil
	}
	pin, e := indexapi.ParseID(proofs)
	if e != nil {
		return z, nil, nil, e
	}
	reuse := txcore.WebPlanReady(pin, review.Relation)
	plan := &DevBTCReview{Reuse: reuse}
	plan.Prepare = func(ctx context.Context, m *Manager, f fs.FS) (*DevApproval, error) {
		if e := m.checkXAPScope(s); e != nil {
			return nil, e
		}
		if reuse != (f == nil) || time.Now().After(expires) {
			return nil, indexapi.ErrChanged
		}
		var client *xap.IndexClient
		var err error
		if reuse {
			client, _, err = c.WithWebPlan(ctx, pin, review.Relation)
		} else {
			client, _, err = c.WithPlanKeys(ctx, f, pin, true, review.Relation)
		}
		if err != nil {
			return nil, err
		}
		if e := m.checkXAPScope(s); e != nil {
			return nil, e
		}
		return approval(client), nil
	}
	return review, nil, plan, nil
}
