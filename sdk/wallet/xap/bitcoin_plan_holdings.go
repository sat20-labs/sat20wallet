//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
)

type BTCTHolding struct {
	indexapi.AccountBalance
	Precision uint8
}

type BTCTHoldingsPage struct {
	Heads accounteth.Heads
	Rows  []BTCTHolding
	Next  *BTCTHoldingsCursor
}

type BTCTHoldingsCursor struct {
	heads                       accounteth.Heads
	instance, owner, last, seek string
}

func (c *IndexClient) planBTCAddress(ctx context.Context, address string) (string, indexapi.AccountStatus, indexapi.PlanViewRequest, error) {
	net := &chaincfg.RegressionNetParams
	dest, err := btcAccountRecipient(address, net)
	if err != nil {
		return "", indexapi.AccountStatus{}, indexapi.PlanViewRequest{}, err
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return "", s, q, err
	}
	if s.Genesis != net.GenesisHash.String() {
		return "", s, q, indexapi.ErrInstance
	}
	return hex.EncodeToString(dest.PkScript), s, q, nil
}

// BTCTHoldings discovers public T assets from a payment address. Only the
// public balance rows select tickers for supply and signed deployment checks.
// The ledger supplies the address totals. BTCTHistory can replay each one.
func (c *IndexClient) BTCTHoldings(ctx context.Context, address string, after *BTCTHoldingsCursor, limit int) (BTCTHoldingsPage, error) {
	var z BTCTHoldingsPage
	if limit < 1 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	owner, s, q, err := c.planBTCAddress(ctx, address)
	if err != nil {
		return z, err
	}
	if after != nil && (after.instance != s.Instance || after.owner != owner || after.seek == "" || after.last == "") {
		return z, indexapi.ErrRequest
	}
	// The balance API itself pins only BTC. Use the smallest native
	// history page to identify all three heads around that read.
	pin := q
	pin.Limit = 1
	view, err := c.accountPlanView(ctx, s, pin, nil)
	if err != nil {
		return z, err
	}
	read := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: owner, Limit: limit}
	cur := BTCTHoldingsCursor{instance: s.Instance, owner: owner, heads: view.Heads}
	if after != nil {
		if after.heads != cur.heads {
			return z, indexapi.ErrChanged
		}
		cur.last, read.After = after.last, after.seek
	}
	page, err := c.AccountRead(ctx, indexapi.AccountBalancePath, read)
	if err != nil {
		return z, err
	}
	out := BTCTHoldingsPage{Heads: cur.heads}
	if len(page.Balances) == 0 {
		if after != nil || page.Next != "" {
			return z, indexapi.ErrChanged
		}
		if _, err := c.readPlanView(ctx, pin, &cur.heads); err != nil {
			return z, err
		}
		return out, ctx.Err()
	}
	for _, b := range page.Balances {
		if b.DeployID <= cur.last || b.Spendable.Sign() == 0 && b.Immature.Sign() == 0 {
			return z, indexapi.ErrChanged
		}
		supply, heads, err := c.accountSupply(ctx, s, q, b.Ticker)
		if err != nil {
			return z, err
		}
		if heads != cur.heads || supply.Asset.TxID != b.DeployID ||
			b.Spendable.Cmp(supply.Bitcoin.Spendable) > 0 || b.Immature.Cmp(supply.Bitcoin.Immature) > 0 {
			return z, indexapi.ErrChanged
		}
		out.Rows = append(out.Rows, BTCTHolding{AccountBalance: b, Precision: supply.Asset.Terms.Precision})
		cur.last = b.DeployID
	}
	if page.Next != "" {
		cur.seek = page.Next
		out.Next = &cur
	}
	return out, ctx.Err()
}
