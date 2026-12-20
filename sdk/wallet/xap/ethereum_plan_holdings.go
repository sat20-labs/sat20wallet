//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math/big"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/indexapi"
)

type ETHTHolding struct {
	indexapi.ETHFund
	Precision uint8
}

type ETHTHoldingsCursor struct {
	heads          accounteth.Heads
	owner          [20]byte
	instance, last string
	offset, total  int
}

type ETHTHoldingsPage struct {
	Heads accounteth.Heads
	Total int
	Rows  []ETHTHolding
	Next  *ETHTHoldingsCursor
}

// ETHTHoldings discovers public T assets by address. The source still
// owns the in-transit accounting entry until the target block closes.
// Only Spendable is confirmed and available at the current ETH tip.
func (c *IndexClient) ETHTHoldings(ctx context.Context, owner [20]byte, after *ETHTHoldingsCursor, limit int) (ETHTHoldingsPage, error) {
	var z ETHTHoldingsPage
	if owner == ([20]byte{}) || limit < 1 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	f := &indexapi.ETHFundQuery{Owner: hex.EncodeToString(owner[:]), Limit: limit}
	var last string
	var heads *accounteth.Heads
	if after != nil {
		if after.owner != owner || after.instance != s.Instance || after.heads.ReplayEpoch != q.ReplayEpoch {
			return z, indexapi.ErrChanged
		}
		f.Offset, last, heads = after.offset, after.last, &after.heads
	}
	read := q
	read.ETHFunds = f
	p, err := c.accountPlanView(ctx, s, read, heads)
	if err != nil {
		return z, err
	}
	page := p.ETHFunds
	if page.Total < f.Offset || len(page.Rows) != min(limit, page.Total-f.Offset) ||
		after != nil && (page.Total != after.total || len(page.Rows) == 0) {
		return z, indexapi.ErrChanged
	}
	out := ETHTHoldingsPage{Heads: p.Heads, Total: page.Total}
	for _, row := range page.Rows {
		if !chainindex.ValidHash(row.DeployID) || row.DeployID <= last || asset.ValidateTicker(row.Ticker) != nil ||
			!validAccountAmount(row.Spendable) || !validAccountAmount(row.Immature) || !validAccountAmount(row.Incoming) ||
			row.Spendable.Sign() == 0 && row.Immature.Sign() == 0 && row.Incoming.Sign() == 0 {
			return z, indexapi.ErrChanged
		}
		supply, view, err := c.accountSupply(ctx, s, q, row.Ticker)
		if err != nil {
			return z, err
		}
		// Incoming can contain both direct native departures and
		// registered BTC exports for this same deployment.
		inFlight := new(big.Int).Add(supply.Bitcoin.InTransit, supply.NativeInTransit)
		if view != out.Heads || supply.Asset.TxID != row.DeployID || row.Spendable.Cmp(supply.Ethereum.Spendable) > 0 ||
			row.Immature.Cmp(supply.Ethereum.Immature) > 0 || row.Incoming.Cmp(inFlight) > 0 {
			return z, indexapi.ErrChanged
		}
		out.Rows = append(out.Rows, ETHTHolding{ETHFund: row, Precision: supply.Asset.Terms.Precision})
		last = row.DeployID
	}
	if next := f.Offset + len(page.Rows); next < page.Total {
		out.Next = &ETHTHoldingsCursor{heads: out.Heads, owner: owner, instance: s.Instance, last: last, offset: next, total: page.Total}
	}
	return out, ctx.Err()
}
