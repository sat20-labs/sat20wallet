//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"reflect"

	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Only the immediate review-and-send path can construct this object.
// Neither a standalone signer nor a rebroadcast can reuse its checks.
type btcPayment struct {
	client *IndexClient
	view   *PlanBalance
	pin    string
	script []byte
	coins  []account.BasketCoin
	gas    *indexapi.AccountPage
	supply *indexapi.AccountSupply
	plain  []wire.OutPoint
	check  func([]wire.OutPoint, bool) error
}

func (p *btcPayment) session() (btcBasketSession, error) {
	s, h := p.view.Status, p.view.Coins.Heads
	state, v, err := basketState(s, s.Rules.Bitcoin, h.Bitcoin.Height+1, p.view.registry)
	if err != nil {
		return btcBasketSession{}, err
	}
	return btcBasketSession{status: s, heads: h, script: p.script, owner: hex.EncodeToString(p.script), state: state, view: v}, nil
}

func (p *btcPayment) query(ctx context.Context, q indexapi.BTCPaymentQuery) (indexapi.BTCPaymentPage, error) {
	var z, page indexapi.BTCPaymentPage
	s, h := p.view.Status, p.view.Coins.Heads
	q.HostQuery, q.Head, q.ReplayEpoch = s.HostQuery, s.Head, h.ReplayEpoch
	if err := q.Validate(); err != nil {
		return z, err
	}
	if err := p.client.call(ctx, indexapi.BTCPaymentPath, q, &page); err != nil {
		return z, err
	}
	if page.Status.HostQuery != s.HostQuery || page.Proofs != p.pin {
		return z, indexapi.ErrInstance
	}
	if !page.Status.Ready || !reflect.DeepEqual(s, page.Status) || page.Heads != h {
		return z, indexapi.ErrChanged
	}
	first := q.Funding != nil && q.Funding.After == nil
	if (page.Fees != nil) != (len(q.Inputs) != 0) || (page.Funding != nil) != (q.Funding != nil) ||
		(page.Gas != nil) != first || (page.Supply != nil) != first ||
		len(page.Coins) > len(q.Points) || len(page.Originals) > len(page.Coins) ||
		page.Funding == nil && len(page.Reserved) > 0 || page.Funding != nil && len(page.Reserved) != len(page.Funding.Coins) {
		return z, indexapi.ErrChanged
	}
	if first {
		if err := checkPaymentGas(s, page.Gas); err != nil {
			return z, err
		}
	}
	return page, ctx.Err()
}

func (p *btcPayment) checkFees(ctx context.Context, q indexapi.FeeRequest) (indexapi.FeeResponse, error) {
	page, err := p.query(ctx, indexapi.BTCPaymentQuery{Inputs: q.Inputs})
	if err != nil {
		return indexapi.FeeResponse{}, err
	}
	return verifyHostFees(q, *page.Fees)
}

func (p *btcPayment) finalCheck(ctx context.Context) error {
	if err := p.check(p.plain, true); err != nil {
		return err
	}
	if _, err := p.query(ctx, indexapi.BTCPaymentQuery{}); err != nil {
		return err
	}
	return p.check(p.plain, false)
}
