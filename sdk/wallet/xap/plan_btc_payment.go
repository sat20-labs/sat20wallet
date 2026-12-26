//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"encoding/hex"
	"io/fs"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BTCReviewPlan holds the local public material for one reviewed payment.
// No signing authority or fee input is acquired during preparation.
type BTCReviewPlan struct {
	client  *IndexClient
	balance *PlanBalance
	keys    *txcore.PlanKeys
	pin     string
}

// PrepareBTCReview uses the same verified rules as the visible balance.
// Before proving, the live snapshot must still match them and the local pin.
func (c *IndexClient) PrepareBTCReview(ctx context.Context, b *PlanBalance, pin [32]byte, files fs.FS, relation string) (*BTCReviewPlan, error) {
	if c == nil || b == nil || len(b.registry) == 0 || b.Status.Instance != c.instance || !b.Status.Ready ||
		b.Status.Rules.BasketKey == "" || b.Status.Genesis != chaincfg.RegressionNetParams.GenesisHash.String() ||
		checkBTCAccountNetwork(&chaincfg.RegressionNetParams, b.Status.Rules.Bitcoin) != nil {
		return nil, indexapi.ErrInstance
	}
	client, keys, err := c.bindAccountPlan(ctx, b.Status, func() (*txcore.PlanKeys, error) {
		if files == nil {
			return txcore.ReuseWebPlan(pin, relation)
		}
		return txcore.LoadPlanKeys(files, pin, true, relation)
	})
	if err != nil {
		return nil, err
	}
	return &BTCReviewPlan{client: client, balance: b, keys: keys, pin: indexapi.Hex(pin)}, nil
}

// Send uses one short-lived copy of the client, so an original can only
// answer lookups for this payment. All original transaction validators run.
func (r *BTCReviewPlan) Send(ctx context.Context, w *HostWallet, q BTCBasketRequest, plain map[string]int64, outputs int,
	check func([]wire.OutPoint, bool) error) (string, indexapi.BroadcastResponse, error) {
	var z indexapi.BroadcastResponse
	if r == nil || r.client == nil || w == nil || check == nil || outputs < 0 || outputs > 2 || q.Budget.FeeSat <= 0 || q.Budget.FeeSat > btcutil.MaxSatoshi ||
		q.Mint || len(q.Debit)+len(q.Destroy)+len(q.Funding) != 0 || q.DebitC != nil || (len(q.Points) == 0) == (len(q.FPoints) == 0) {
		return "", z, indexapi.ErrRequest
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return "", z, err
	}
	client := *r.client
	pay := &btcPayment{client: &client, view: r.balance, pin: r.pin, script: script, check: check}
	q.payment = pay
	q.Funding, err = pay.fund(ctx, q, plain, outputs)
	if err != nil {
		return "", z, err
	}
	if err = check(pay.plain, false); err != nil {
		return "", z, err
	}
	signed, err := client.SignBTCBasket(ctx, w, r.keys.Set, q)
	if err != nil {
		return "", z, err
	}
	if signed.FeeSat() != q.Budget.FeeSat || signed.xctx != r.balance.Status.Rules.Bitcoin || signed.genesis != r.balance.Status.Genesis {
		return "", z, indexapi.ErrChanged
	}
	// The signer just checked the complete live status and three heads
	// after refreshing locks. No signed bytes escape to a later caller.
	id := signed.HostTxID()
	ack, err := client.broadcastBytes(ctx, r.balance.Status.HostQuery, signed.raw, id)
	return id, ack, err
}

func (p *btcPayment) fund(ctx context.Context, q BTCBasketRequest, plain map[string]int64, outputs int) ([]BitcoinFeeInput, error) {
	s, h := p.view.Status, p.view.Coins.Heads
	selected := make(map[wire.OutPoint]int64, len(q.Points))
	for _, id := range q.Points {
		selected[id] = 0
	}
	points := slices.Concat(q.Points, q.FPoints)
	read := func(after *indexapi.BTCFundCursor, ids []string) (BTCFundingPage, error) {
		var z BTCFundingPage
		f := &indexapi.BTCFundQuery{Script: hex.EncodeToString(p.script), Limit: indexapi.MaxItems, After: after, Candidates: ids}
		request := indexapi.BTCPaymentQuery{Funding: f}
		if after == nil {
			request.Points = points[:min(len(points), indexapi.MaxItems)]
		}
		page, err := p.query(ctx, request)
		if err != nil {
			return z, err
		}
		if after == nil {
			p.coins, p.gas, p.supply = page.Coins, page.Gas, page.Supply
			p.client.originals = &paymentOriginals{heads: h, rows: page.Originals}
			for _, id := range points[len(p.coins):] {
				coin, e := p.client.basketCoin(ctx, s, id)
				if e != nil {
					return z, e
				}
				p.coins = append(p.coins, coin)
			}
		}
		v := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: h.ReplayEpoch, Funding: f}
		result, err := fundingPage(ctx, s, indexapi.PlanViewPage{Request: v, Heads: h, Funding: page.Funding}, p.script)
		if err != nil {
			return z, err
		}
		for i := range result.Coins {
			result.Coins[i].reserved = page.Reserved[i]
		}
		return result, nil
	}
	coins, err := collectFeeCoins(h, plain, selected, read)
	if err != nil {
		return nil, err
	}
	inputs, ids, _, err := pickFeeCoins(coins, selected, q.Budget.FeeSat, outputs, nil)
	p.plain = ids
	return inputs, err
}
