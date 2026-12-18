//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (c *IndexClient) ethCSession(ctx context.Context, w *HostWallet, v txcore.CVerifier, ticker string) (ethBasketSession, error) {
	s, err := c.ethAccountSession(ctx, w)
	if err != nil {
		return s, err
	}
	return c.ethCState(ctx, s, v, ticker)
}

func (c *IndexClient) ethCState(ctx context.Context, s ethBasketSession, v txcore.CVerifier, ticker string) (ethBasketSession, error) {
	rules := s.status.Rules
	if rules.CKey == "" || rules.UseC(v) != nil {
		return s, indexapi.ErrInstance
	}
	s.state.CDomain = s.domain
	s.state.Assets = make(map[string]account.Asset)
	s.state.Balances = make(map[account.Holding]*big.Int)
	s.state.Commitments = make(map[account.Holding][32]byte)
	_, err := c.ethCRow(ctx, s, s.owner, ticker)
	return s, err
}

func (c *IndexClient) RestoreETHC(ctx context.Context, w *HostWallet, v txcore.CVerifier, ticker string, limit int) (*CAccountBalance, error) {
	if limit < 1 || limit > indexapi.MaxItems {
		return nil, indexapi.ErrRequest
	}
	s, err := c.ethCSession(ctx, w, v, ticker)
	if err != nil {
		return nil, err
	}
	k, err := btcMKeys(w, s.status.Rules.Bitcoin)
	if err != nil {
		return nil, err
	}
	defer k.Clear()
	return c.readETHBalanceC(ctx, s, v, k, ticker, limit)
}

// ViewETHC checks the original movements and final commitment for one EOA.
// It accepts no host signer and returns only mature and pending totals.
func (c *IndexClient) ViewETHC(ctx context.Context, owner [20]byte, keys *PersonalKeys, v txcore.CVerifier, ticker string, limit int) (*CAccountBalance, error) {
	view, err := cViewer(keys, limit)
	if err != nil {
		return nil, err
	}
	defer view.Clear()
	s, err := c.ethAccountAt(ctx, owner)
	if err != nil {
		return nil, err
	}
	if view.Universe != s.view.Context.Universe {
		return nil, indexapi.ErrInstance
	}
	s, err = c.ethCState(ctx, s, v, ticker)
	if err != nil {
		return nil, err
	}
	return c.readETHBalanceC(ctx, s, v, view, ticker, limit)
}

func (c *IndexClient) readETHBalanceC(ctx context.Context, s ethBasketSession, v txcore.CVerifier, k *PersonalKeys, ticker string, limit int) (*CAccountBalance, error) {
	o, err := c.ethCOpening(ctx, s, v, k, ticker, limit)
	if err != nil {
		return nil, err
	}
	return o.balance(), nil
}

func (c *IndexClient) ethCOpening(ctx context.Context, s ethBasketSession, v txcore.CVerifier, k *PersonalKeys, ticker string, limit int) (cReplay, error) {
	var z cReplay
	a := s.state.Assets[ticker]
	replay := newCReplay()
	view := nativeTView{status: s.status, heads: s.heads, history: s.history}
	if err := c.loadCCredits(ctx, &replay, view, s.view.Context.Chain, s.owner, a, v, k, limit); err != nil {
		return z, err
	}
	q := s.read
	q.Owner, q.Limit = s.owner, limit
	var block string
	for {
		page, err := c.readETHHistory(ctx, s.status, q, block, func(status ETHAccountStatus, t *account.Transaction) error {
			if status.Event == nil {
				return indexapi.ErrChanged
			}
			result := status.Event.Result
			if result.HasBasketC(s.owner, a.TxID) {
				return replay.applyBasket(t, result, s.status.Rules, a, s.owner, s.domain, k)
			}
			if effect := result.Confidential; effect != nil && result.HasCAsset(a.TxID) {
				priors, err := c.ethCPriors(ctx, s, result, s.owner)
				if err != nil {
					return err
				}
				return replay.apply(t, result, s.status.Rules, a, s.owner, s.domain, s.history, v, k, priors)
			}
			return nil
		})
		if err != nil {
			return z, err
		}
		if page.Heads != s.heads {
			return z, indexapi.ErrChanged
		}
		if page.Next == nil {
			break
		}
		if len(page.Events) == 0 {
			return z, indexapi.ErrChanged
		}
		block = page.Events[len(page.Events)-1].BlockHash
		q.After = page.Next
	}
	if err := replay.advance(s.view.Height-1, true); err != nil {
		return z, err
	}
	want, err := c.ethCRow(ctx, s, s.owner, ticker)
	if err != nil {
		return z, err
	}
	if want != replay.point {
		return z, indexapi.ErrChanged
	}
	return replay, nil
}
