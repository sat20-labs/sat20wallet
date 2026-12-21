//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"reflect"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
)

// AccountSupply checks public issuance and supply on the account-only
// development chain. It is independent of address recovery and M signing.
func (c *IndexClient) AccountSupply(ctx context.Context, ticker string) (indexapi.AccountSupply, accounteth.Heads, error) {
	var z indexapi.AccountSupply
	var h accounteth.Heads
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, h, err
	}
	return c.accountSupply(ctx, s, q, ticker)
}

// NativeSupply breaks down the confirmed native total by creation path.
// A registration awaiting maturity already belongs to the UTXO set.
// Reward outputs contribute once, independently of their future use.
type NativeSupply struct {
	Heads     accounteth.Heads
	Supply    indexapi.AccountSupply
	Inventory indexapi.NativeInventory
}

func (c *IndexClient) NativeTSupply(ctx context.Context, ticker string) (NativeSupply, error) {
	var z NativeSupply
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	q.Supply, q.Inventory = ticker, true
	p, err := c.supplyPage(ctx, s, q)
	if err != nil {
		return z, err
	}
	if err := p.Inventory.Validate(p.Supply); err != nil {
		return z, err
	}
	if err := ctx.Err(); err != nil {
		return z, err
	}
	return NativeSupply{Heads: p.Heads, Supply: *p.Supply, Inventory: *p.Inventory}, nil
}

func (c *IndexClient) accountSupply(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest, ticker string) (indexapi.AccountSupply, accounteth.Heads, error) {
	var z indexapi.AccountSupply
	var h accounteth.Heads
	q.Supply = ticker
	p, err := c.supplyPage(ctx, s, q)
	if err != nil {
		return z, h, err
	}
	return *p.Supply, p.Heads, ctx.Err()
}

func (c *IndexClient) supplyPage(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest) (indexapi.PlanViewPage, error) {
	var z indexapi.PlanViewPage
	ticker := q.Supply
	if err := q.Validate(); err != nil {
		return z, err
	}
	a, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{
		HostQuery: s.HostQuery, Head: s.Head, Ticker: ticker,
	})
	if err != nil {
		return z, err
	}
	p, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return z, err
	}
	if err := matchPlanSupply(s, ticker, a.Asset, p.Supply); err != nil {
		return z, err
	}
	if err := c.checkBTCDeployment(ctx, s, p.Heads, a.Asset); err != nil {
		return z, err
	}
	return p, ctx.Err()
}

// The basket signer already checked the registry against the signed
// deployment originals. Share the remaining supply and fee checks.
func matchPlanSupply(s indexapi.AccountStatus, ticker string, d *account.Asset, b *indexapi.AccountSupply) error {
	if err := b.Validate(ticker, s.Rules); err != nil {
		return err
	}
	chain, err := d.Terms.MintChainFor(s.Chain)
	if err != nil || !s.Rules.Enabled[chain] || b.Asset.TxID != d.TxID || b.Asset.Height != d.Height ||
		b.Asset.Issuer != d.Issuer || !reflect.DeepEqual(b.Asset.Terms, d.Terms) ||
		chain == s.Chain && d.Issued.Cmp(b.Asset.Issued) != 0 || chain == accounteth.Chain && d.Issued.Sign() != 0 {
		return indexapi.ErrChanged
	}
	if ticker == "gas" && b.Bitcoin.CollectedFees().Cmp(s.Fees) != 0 {
		return indexapi.ErrChanged
	}
	return nil
}
