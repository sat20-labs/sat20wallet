//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"

	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Only public, confirmed reads belong here. A session publishes one immutable
// snapshot. Each approval has its own working set, never shared across signers.
type paymentPages struct {
	status        indexapi.AccountStatus
	heads         accounteth.Heads
	proofs        string
	plain         map[wire.OutPoint]bool
	active, mixed bool
	data          map[string][]byte
	bytes         int
}

func (p *paymentPages) query() indexapi.PlanViewRequest {
	return indexapi.PlanViewRequest{HostQuery: p.status.HostQuery, Head: p.status.Head, ReplayEpoch: p.heads.ReplayEpoch}
}

func (p *paymentPages) put(key string, b []byte) {
	const capacity = 4 << 20
	n := p.bytes + len(key) + len(b)
	if len(b) > 0 && key != "" && n <= capacity && p.data[key] == nil {
		p.data[key], p.bytes = b, n
	}
}

func (p *paymentPages) remember(key string, page any) {
	if key != "" && p.data[key] == nil {
		if b, e := json.Marshal(page); e == nil {
			p.put(key, b)
		}
	}
}

func pageKey(path string, q any) string {
	b, err := json.Marshal(q)
	if err != nil {
		return ""
	}
	return path + string(b)
}

// CaptureBalance records a single successful holdings scan. Until the scan
// is complete it uses the normal live reads, including all replay fences.
func (c *IndexClient) CaptureBalance() *IndexClient {
	copy := *c
	copy.pages = &paymentPages{proofs: c.catalog, data: make(map[string][]byte)}
	return &copy
}

// PaymentHeads returns only the snapshot identity, without enumerating T
// holdings for a private payment. The signer still checks its own gas funds.
func (c *IndexClient) PaymentHeads() (accounteth.Heads, bool) {
	if !c.usingBalance() {
		return accounteth.Heads{}, false
	}
	return c.pages.heads, true
}

func (c *IndexClient) KeepBalance() {
	p := c.pages
	if p == nil || p.active {
		return
	}
	c.pages = nil
	if c.balances == nil || p.mixed || !p.status.Ready || p.heads.ReplayEpoch == "" ||
		p.status.Head.Height < 0 || uint64(p.status.Head.Height) != p.heads.Bitcoin.Height ||
		p.status.Head.Hash != indexapi.Hex(p.heads.Bitcoin.Hash) || p.status.Rules.ETHGenesis != p.heads.Genesis {
		return
	}
	old := c.balances.Load()
	if old != nil && old.heads == p.heads && reflect.DeepEqual(old.status, p.status) {
		if p.proofs == "" {
			p.proofs = old.proofs
		}
		for key, b := range old.data {
			p.put(key, b)
		}
	}
	c.balances.Store(p)
}

func (c *IndexClient) usingBalance() bool { return c.pages != nil && c.pages.active }

// ForPayment scopes reuse to a single ordinary payment. No wallet, opening,
// signature, fee quote or pending transaction is stored in the balance.
func (c *IndexClient) ForPayment(ctx context.Context) (*IndexClient, error) {
	scoped := c.ForTPayment()
	if err := scoped.RefreshPayment(ctx); err != nil {
		return nil, err
	}
	return scoped, nil
}

// ForTPayment must be followed by a live BTC funding or ETH fee query
// before displaying the preview. That read provides the first view fence.
func (c *IndexClient) ForTPayment() *IndexClient {
	if c.balances == nil {
		return c
	}
	old := c.balances.Load()
	if old == nil {
		return c
	}
	p := *old
	p.active = true
	p.data = maps.Clone(old.data)
	copy := *c
	copy.pages = &p
	return &copy
}

// A scoped approval ends at the first submission, including unknown
// delivery. Tracking the receipt must use a new view. ETH has just checked
// the real sender and recipient against all heads in BroadcastETHAccount.
func (c *IndexClient) finishPayment(ctx context.Context, chain uint32) error {
	if !c.usingBalance() {
		return ctx.Err()
	}
	defer func() { c.pages = nil }()
	if chain == accounteth.Chain {
		return ctx.Err()
	}
	return c.RefreshPayment(ctx)
}

func (c *IndexClient) RefreshPayment(ctx context.Context) error {
	if !c.usingBalance() {
		return ctx.Err()
	}
	_, err := c.paymentRead(ctx, indexapi.BTCPaymentQuery{})
	return err
}

func (c *IndexClient) paymentRead(ctx context.Context, q indexapi.BTCPaymentQuery) (indexapi.BTCPaymentPage, error) {
	var page indexapi.BTCPaymentPage
	p := c.pages
	q.HostQuery, q.Head, q.ReplayEpoch = p.status.HostQuery, p.status.Head, p.heads.ReplayEpoch
	if err := q.Validate(); err != nil {
		return page, err
	}
	if err := c.call(ctx, indexapi.BTCPaymentPath, q, &page); err != nil {
		return page, err
	}
	if page.Status.HostQuery != p.status.HostQuery || p.proofs != "" && page.Proofs != p.proofs {
		return page, indexapi.ErrInstance
	}
	if !reflect.DeepEqual(p.status, page.Status) || p.heads != page.Heads {
		return page, indexapi.ErrChanged
	}
	p.proofs = page.Proofs
	return page, ctx.Err()
}

func (c *IndexClient) accountStatus(ctx context.Context) (indexapi.AccountStatus, error) {
	p := c.pages
	if c.usingBalance() {
		return p.status, ctx.Err()
	}
	s, err := c.client.AccountStatus(ctx)
	if p != nil && err == nil {
		if p.status.Instance != "" && !reflect.DeepEqual(s, p.status) {
			p.mixed = true
		}
		p.status = s
	}
	return s, err
}

func (c *IndexClient) accountPage(ctx context.Context, path string, q indexapi.AccountQuery) (indexapi.AccountPage, error) {
	p := c.pages
	if p == nil || path != indexapi.AccountBalancePath && path != indexapi.AccountAssetPath && path != indexapi.AccountHistoryPath && path != indexapi.AccountRegistryPath {
		return c.client.AccountRead(ctx, path, q)
	}
	key := pageKey(path, q)
	if p.active {
		var r indexapi.AccountPage
		if q.Head != p.status.Head || q.HostQuery != p.status.HostQuery {
			return r, indexapi.ErrChanged
		}
		if b := p.data[key]; b != nil {
			if err := json.Unmarshal(b, &r); err != nil {
				return r, err
			}
			return r, ctx.Err()
		}
	}
	r, err := c.client.AccountRead(ctx, path, q)
	if err == nil {
		p.remember(key, r)
		// All positive T rows also answer the exact single-ticker
		// preflight. Never infer an absent asset from an incomplete page.
		all := indexapi.AccountQuery{HostQuery: q.HostQuery, Head: q.Head, Owner: q.Owner, After: q.After, Limit: q.Limit}
		if path == indexapi.AccountBalancePath && q.Owner != "" && reflect.DeepEqual(q, all) {
			for _, row := range r.Balances {
				one := indexapi.AccountQuery{HostQuery: q.HostQuery, Head: q.Head, Owner: q.Owner, Ticker: row.Ticker, Limit: 2}
				only := indexapi.AccountPage{HostQuery: r.HostQuery, Head: r.Head, Balances: []indexapi.AccountBalance{row}}
				p.remember(pageKey(path, one), only)
			}
		}
	}
	return r, err
}

func (c *IndexClient) paymentFees(ctx context.Context, q indexapi.FeeRequest) (indexapi.FeeResponse, error) {
	if !c.usingBalance() {
		return c.readHostFees(ctx, q)
	}
	if q.HostQuery != c.pages.status.HostQuery || q.Validate() != nil {
		return indexapi.FeeResponse{}, indexapi.ErrRequest
	}
	p, e := c.paymentRead(ctx, indexapi.BTCPaymentQuery{Inputs: q.Inputs})
	if e != nil {
		return indexapi.FeeResponse{}, e
	}
	if p.Fees == nil {
		return indexapi.FeeResponse{}, indexapi.ErrChanged
	}
	return verifyHostFees(q, *p.Fees)
}

func (c *IndexClient) planPage(ctx context.Context, q indexapi.PlanViewRequest, out *indexapi.PlanViewPage, pinned bool) error {
	p := c.pages
	if p == nil {
		return c.call(ctx, indexapi.PlanViewPath, q, out)
	}
	var key string
	if !q.FeeFacts && q.Funding == nil && (!q.Track || pinned && q.TxID != "") {
		key = pageKey(indexapi.PlanViewPath, q)
	}
	if p.active {
		if q.HostQuery != p.status.HostQuery || q.Head != p.status.Head || q.ReplayEpoch != p.heads.ReplayEpoch {
			return indexapi.ErrChanged
		}
		if b := p.data[key]; b != nil {
			if err := json.Unmarshal(b, out); err != nil {
				return err
			}
			return ctx.Err()
		}
	}
	if err := c.call(ctx, indexapi.PlanViewPath, q, out); err != nil {
		return err
	}
	if p.heads.ReplayEpoch != "" && out.Heads != p.heads {
		if p.active {
			return indexapi.ErrChanged
		}
		p.mixed = true
	}
	p.heads = out.Heads
	// The ETH origin reader asks for inclusion even during recovery.
	// Only a confirmed original with a matching ledger event can be
	// reused. Pending, unknown and reverted observations stay live.
	if (out.BTC == nil || out.BTC.State == "mined") && (!q.Track ||
		out.Inclusion != nil && out.Inclusion.State == "mined" && out.Inclusion.Block != nil &&
			out.Event != nil && out.Event.TxID == q.TxID) {
		p.remember(key, out)
	}
	if q.FeeFacts && len(q.Tickers) > 0 {
		// Only confirmed rows survive. Nonce, balance in wei and fees
		// always require another live call.
		rows := *out
		rows.Request.FeeFacts = false
		rows.HostFees = nil
		p.remember(pageKey(indexapi.PlanViewPath, rows.Request), rows)
	}
	if q.Baskets != nil && q.Baskets.Point == nil {
		for _, record := range out.Baskets {
			id := record.Coin.Previous.ID
			read := p.query()
			read.Baskets = &indexapi.ETHBasketQuery{Heads: p.heads, Point: &id, Limit: 1}
			one := indexapi.PlanViewPage{Heads: p.heads, Request: read, Baskets: []indexapi.ETHBasketRecord{record}}
			p.remember(pageKey(indexapi.PlanViewPath, read), one)
		}
	}
	return ctx.Err()
}
