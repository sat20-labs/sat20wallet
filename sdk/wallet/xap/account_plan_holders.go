//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
)

// The running sums stay in the SDK. A continuation must not combine
// different replays or rely on a caller's estimate of prior balances.
type HolderCursor struct {
	last                indexapi.HolderAfter
	spendable, immature *big.Int
}

type AccountHolderPage struct {
	Heads  accounteth.Heads
	Supply indexapi.AccountSupply
	Chain  uint32
	Total  int
	Rows   []indexapi.PublicHolder
	Next   *HolderCursor
}

// AccountHolders lists confirmed public T balances in script or address
// order. Completing the last page reconciles both sums with supply. M
// recovery and private payment preparation never use this query.
func (c *IndexClient) AccountHolders(ctx context.Context, chain uint32, ticker string, after *HolderCursor, limit int) (AccountHolderPage, error) {
	var z AccountHolderPage
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	q.Supply = ticker
	q.Holders = &indexapi.HolderQuery{Chain: chain, Limit: limit}
	spendable, immature := new(big.Int), new(big.Int)
	offset, owner := 0, ""
	if after != nil {
		if after.spendable == nil || after.immature == nil {
			return z, indexapi.ErrRequest
		}
		last := after.last
		q.Holders.After = &last
		offset, owner = last.Offset, last.Owner
		spendable.Set(after.spendable)
		immature.Set(after.immature)
	}
	p, err := c.supplyPage(ctx, s, q)
	if err != nil {
		return z, err
	}
	rows, total := p.Holders.Rows, p.Holders.Total
	if total < offset || len(rows) != min(limit, total-offset) ||
		after != nil && (after.last.Heads != p.Heads || after.last.Total != total || after.last.DeployID != p.Supply.Asset.TxID) {
		return z, indexapi.ErrChanged
	}
	for _, row := range rows {
		if row.Owner <= owner || !row.Valid(chain) {
			return z, indexapi.ErrChanged
		}
		owner = row.Owner
		spendable.Add(spendable, row.Spendable)
		immature.Add(immature, row.Immature)
	}
	sums := p.Supply.Bitcoin
	if chain == accounteth.Chain {
		sums = p.Supply.Ethereum
	}
	offset += len(rows)
	spendCmp, immatureCmp := spendable.Cmp(sums.Spendable), immature.Cmp(sums.Immature)
	if spendCmp > 0 || immatureCmp > 0 || (offset == total) != (spendCmp == 0 && immatureCmp == 0) {
		return z, indexapi.ErrChanged
	}
	out := AccountHolderPage{Heads: p.Heads, Supply: *p.Supply, Chain: chain, Total: total, Rows: rows}
	if offset < total {
		last := indexapi.HolderAfter{Instance: s.Instance, Ticker: ticker, DeployID: p.Supply.Asset.TxID, Owner: owner,
			Heads: p.Heads, Chain: chain, Offset: offset, Total: total}
		out.Next = &HolderCursor{last: last, spendable: spendable, immature: immature}
	}
	return out, ctx.Err()
}
