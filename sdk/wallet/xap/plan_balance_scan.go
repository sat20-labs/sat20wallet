//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

// A single holdings read owns this state. Nothing in it is published before
// the closing view check. Never carry balances, decrypted entries or holds
// across reads.
type balanceScan struct {
	previous         *paymentPages
	prefix           *chainview.History
	registry         []account.Asset
	checked, extends bool
}

// CaptureBalance pins the first plan read, so a not-ready account can still
// return its ordinary status without reading any history.
func (c *IndexClient) CaptureBalance() *IndexClient {
	copy := *c
	scan := &balanceScan{}
	if c.balances != nil {
		scan.previous = c.balances.Load()
	}
	copy.pages = &paymentPages{proofs: c.catalog, scan: scan, data: make(map[string][]byte)}
	return &copy
}

func (c *IndexClient) pinBalance(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest) error {
	q.Limit = 1
	page, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return err
	}
	p := c.pages
	p.heads, p.active = page.Heads, true
	old := p.scan.previous
	if old == nil || old.status.HostQuery != s.HostQuery || old.heads.Genesis != p.heads.Genesis ||
		old.status.MaxActionBytes != s.MaxActionBytes || old.status.StartHeight != s.StartHeight ||
		!reflect.DeepEqual(old.status.Rules, s.Rules) || old.proofs != "" && p.proofs != "" && old.proofs != p.proofs {
		p.scan.checked = true
		return ctx.Err()
	}

	// Native headers and coinbase commitments depend on their own chain.
	// A new ledger epoch discards all indexed pages, even at the same tips.
	if h := old.history; h != nil && h.Head() == old.heads.Native {
		switch {
		case h.Head() == p.heads.Native:
			p.history = h
		case h.Head().Height < p.heads.Native.Height:
			p.scan.prefix = h
		}
	}
	if old.heads == p.heads {
		if !reflect.DeepEqual(old.status, s) {
			return indexapi.ErrChanged
		}
		for k, b := range old.data {
			p.put(k, b)
		}
		p.scan.checked = true
	}
	return ctx.Err()
}

// KeepBalance is the commit point for a successful scan. A publication
// during recovery must not expose partially updated results or evict a
// newer scan. The caller discards its totals on a closing check failure.
func (c *IndexClient) KeepBalance(ctx context.Context) error {
	p := c.pages
	if p == nil || p.scan == nil || !p.active || !p.status.Ready || p.heads.ReplayEpoch == "" {
		return indexapi.ErrNotReady
	}
	if err := c.RefreshPayment(ctx); err != nil {
		return err
	}
	prior := p.scan.previous
	c.pages = nil
	p.scan, p.active = nil, false
	if c.balances != nil {
		c.balances.CompareAndSwap(prior, p)
	}
	return nil
}

// A mined original can outlive the balance page that referred to it.
// Require a canonical prefix of all three chains, with the same replay
// epoch. Never reuse spent flags, current holdings, or a historical cursor.
func (c *IndexClient) extendsBalance(ctx context.Context) (bool, error) {
	p := c.pages
	scan := p.scan
	if scan.checked {
		return scan.extends, nil
	}
	old := scan.previous.heads
	now := p.heads
	if old.ReplayEpoch != now.ReplayEpoch || old.Native != now.Native || now.Native.Height == 0 ||
		now.Native.Height < p.status.Rules.NativeStart {
		return false, nil
	}
	for _, host := range []struct {
		chain         uint32
		before, after chainview.Point
	}{{p.status.Chain, old.Bitcoin, now.Bitcoin}, {accounteth.Chain, old.Ethereum, now.Ethereum}} {
		if host.before == host.after {
			continue
		}
		if host.before.Height >= host.after.Height {
			return false, nil
		}
		// Ask for the current canonical hash at the old height. A different
		// hash is a valid reorg: start fresh rather than mixing branches.
		q := p.query()
		q.Cut = &indexapi.ExternalCut{Chain: host.chain, Native: now.Native, Block: indexapi.TransactionBlock{Height: host.before.Height}}
		page, err := c.accountPlanView(ctx, p.status, q, &now)
		if err != nil {
			return false, err
		}
		block := page.Cut.Block
		if block.Height != host.before.Height {
			return false, indexapi.ErrChanged
		}
		if block.Hash != indexapi.Hex(host.before.Hash) {
			return false, nil
		}
	}
	return true, nil
}

func (c *IndexClient) recoverOriginal(ctx context.Context, q indexapi.PlanViewRequest, out *indexapi.PlanViewPage) (bool, error) {
	p := c.pages
	scan := p.scan
	if scan.previous == nil || scan.checked && !scan.extends {
		return false, nil
	}
	prev := scan.previous.query()
	prev.Track, prev.TxID, prev.BTCID = q.Track, q.TxID, q.BTCID
	b := scan.previous.data[pageKey(indexapi.PlanViewPath, prev)]
	if b == nil {
		return false, nil
	}
	if !scan.checked {
		ok, err := c.extendsBalance(ctx)
		if err != nil {
			return false, err
		}
		scan.checked, scan.extends = true, ok
		if !ok {
			return false, nil
		}
	}
	var prior indexapi.PlanViewPage
	if err := json.Unmarshal(b, &prior); err != nil {
		return false, err
	}
	if prior.Heads != scan.previous.heads || !reflect.DeepEqual(prior.Request, prev) {
		return false, indexapi.ErrChanged
	}
	// Project only the confirmed original and its inclusion evidence.
	// The ordinary readers still resolve the signed transaction, validate
	// its event and compute confirmations at the new height.
	if q.BTCID != "" {
		h := prior.BTC
		if h == nil || h.State != "mined" || h.Block == nil || h.Event == nil || h.Event.TxID != q.BTCID ||
			h.Block.Height > prior.Heads.Bitcoin.Height {
			return false, nil
		}
		*out = indexapi.PlanViewPage{Request: q, Heads: p.heads, BTC: h}
	} else {
		h := prior.Inclusion
		if h == nil || h.State != "mined" || h.Block == nil || prior.Event == nil || prior.Event.TxID != q.TxID ||
			h.Block.Height > prior.Heads.Ethereum.Height {
			return false, nil
		}
		*out = indexapi.PlanViewPage{Request: q, Heads: p.heads, Inclusion: h, Event: prior.Event}
	}
	return true, ctx.Err()
}
