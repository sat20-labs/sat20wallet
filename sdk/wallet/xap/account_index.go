package xap

import (
	"context"
	"encoding/hex"
	"math/big"

	"github.com/btcsuite/btcd/txscript"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
)

// AccountStatus reads the committed account ledger's pinned host, rules and
// readiness. Its head is the view token for the associated account reads.
func (c *IndexClient) AccountStatus(ctx context.Context) (indexapi.AccountStatus, error) {
	if c == nil || ctx == nil {
		return indexapi.AccountStatus{}, indexapi.ErrRequest
	}
	return c.client.AccountStatus(ctx)
}

// AccountRead reads T account balances, deployment facts, transaction results,
// or history against the caller's selected AccountStatus head. Balances are
// selected by ticker and checked against the current branch locator.
func (c *IndexClient) AccountRead(ctx context.Context, path string, q indexapi.AccountQuery) (indexapi.AccountPage, error) {
	var zero indexapi.AccountPage
	if c == nil || ctx == nil {
		return zero, indexapi.ErrRequest
	}
	page, err := c.client.AccountRead(ctx, path, q)
	if err != nil {
		return zero, err
	}
	switch path {
	case indexapi.AccountBalancePath:
		if page.Asset != nil || len(page.Events) != 0 {
			return zero, indexapi.ErrRequest
		}
		for _, b := range page.Balances {
			if _, err := indexapi.ParseID(b.DeployID); err != nil || asset.ValidateTicker(b.Ticker) != nil && !validRuneRow(q, b.Ticker, nil) ||
				q.Ticker != "" && b.Ticker != q.Ticker || !validAccountAmount(b.Spendable) || !validAccountAmount(b.Immature) {
				return zero, indexapi.ErrRequest
			}
		}
	case indexapi.AccountAssetPath:
		a := page.Asset
		if page.Next != "" || len(page.Balances) != 0 || len(page.Events) != 0 ||
			a.Height > uint64(q.Head.Height) || !validAccountAmount(a.Issued) {
			return zero, indexapi.ErrRequest
		}
		if _, err := indexapi.ParseID(a.TxID); err != nil {
			return zero, indexapi.ErrRequest
		}
		if asset.ValidateTicker(a.Terms.Ticker) != nil {
			if !validRuneRow(q, q.Ticker, a) {
				return zero, indexapi.ErrRequest
			}
			return page, nil
		}
		if q.Chain>>8 == 0 {
			script, err := hex.DecodeString(a.Issuer)
			if err != nil || !txscript.IsPayToTaproot(script) || a.Issuer != hex.EncodeToString(script) {
				return zero, indexapi.ErrRequest
			}
		}
		limit, err := a.Terms.EffectiveSupply()
		if err != nil || a.Issued.Cmp(limit) > 0 {
			return zero, indexapi.ErrRequest
		}
	case indexapi.AccountTxPath, indexapi.AccountHistoryPath:
		if page.Asset != nil || len(page.Balances) != 0 || path == indexapi.AccountTxPath && page.Next != "" {
			return zero, indexapi.ErrRequest
		}
		for _, e := range page.Events {
			if _, err := indexapi.ParseID(e.TxID); err != nil || e.Block.Validate() != nil || e.Block.Height < 0 ||
				e.Block.Height > q.Head.Height || e.Block.Height == q.Head.Height && e.Block != q.Head {
				return zero, indexapi.ErrRequest
			}
		}
	}
	return page, nil
}

func validAccountAmount(n *big.Int) bool {
	return n != nil && n.Sign() >= 0 && n.BitLen() <= 128
}

func (c *IndexClient) accountRegistry(ctx context.Context, s indexapi.AccountStatus) ([]account.Asset, error) {
	q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Limit: indexapi.MaxItems}
	var assets []account.Asset
	seen := make(map[string]bool)
	for {
		page, err := c.AccountRead(ctx, indexapi.AccountRegistryPath, q)
		if err != nil {
			return nil, err
		}
		for _, a := range page.Registry {
			if _, err := indexapi.ParseID(a.TxID); err != nil || asset.ValidateTicker(a.Terms.Ticker) != nil || seen[a.Terms.Ticker] ||
				a.Height > uint64(s.Head.Height) || !validAccountAmount(a.Issued) {
				return nil, indexapi.ErrRequest
			}
			if cap, err := a.Terms.EffectiveSupply(); err != nil || a.Issued.Cmp(cap) > 0 {
				return nil, indexapi.ErrRequest
			}
			seen[a.Terms.Ticker] = true
			assets = append(assets, a)
		}
		if page.Next == "" {
			return assets, nil
		}
		q.After = page.Next
	}
}
func (c *IndexClient) accountMState(ctx context.Context, s indexapi.AccountStatus, owner string) (account.MState, error) {
	page, err := c.AccountRead(ctx, indexapi.AccountBalancePath, indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: owner, Limit: 1})
	if err != nil || page.Private == nil {
		return account.MState{}, err
	}
	if _, err := indexapi.ParseID(page.Private.Ref); err != nil {
		return account.MState{}, err
	}
	return *page.Private, nil
}
