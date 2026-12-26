//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// The page counts original BTC recipient ordinals, not assets, transactions
// or registrations. Rows are in BTC source order, even after later spends.
type BTCDepositPage struct {
	Heads accounteth.Heads
	Total int
	Rows  []BTCExportProgress
	Next  *BTCDepositCursor
}

type BTCDepositCursor struct {
	tier            txcore.DisclosureTier
	instance, owner string
	chain, source   uint32
	heads           accounteth.Heads
	total, offset   int
	block           indexapi.Frontier
	position        uint32
	next            indexapi.BTCDepositRef
}

// NativeTDeposits discovers BTC items sent to a native regtest P2TR lock.
// An item can be known before the registration exists or is mature.
func (c *IndexClient) NativeTDeposits(ctx context.Context, address string, after *BTCDepositCursor, limit int) (BTCDepositPage, error) {
	script, err := nativeLock(address, limit)
	if err != nil {
		return BTCDepositPage{}, err
	}
	chain, err := envelope.ChainTag(envelope.SatoshiNet, envelope.PlanNetwork)
	if err != nil {
		return BTCDepositPage{}, err
	}
	return c.btcDeposits(ctx, indexapi.BTCDepositQuery{Chain: chain, Owner: hex.EncodeToString(script), Limit: limit}, after)
}

// ETHTDeposits discovers BTC items addressed to this ETH recipient.
// Registration alone does not imply delivery at the end of E.
func (c *IndexClient) ETHTDeposits(ctx context.Context, owner [20]byte, after *BTCDepositCursor, limit int) (BTCDepositPage, error) {
	if limit < 1 || limit > indexapi.MaxItems {
		return BTCDepositPage{}, indexapi.ErrRequest
	}
	return c.btcDeposits(ctx, indexapi.BTCDepositQuery{Chain: accounteth.Chain, Owner: hex.EncodeToString(owner[:]), Limit: limit}, after)
}

// ETHCDeposits discovers BTC-funded C payments, including those
// awaiting registration. Neither a source ID nor a viewing key is needed.
func (c *IndexClient) ETHCDeposits(ctx context.Context, owner [20]byte, after *BTCDepositCursor, limit int) (BTCDepositPage, error) {
	if limit < 1 || limit > indexapi.MaxItems {
		return BTCDepositPage{}, indexapi.ErrRequest
	}
	return c.btcDeposits(ctx, indexapi.BTCDepositQuery{Chain: accounteth.Chain, Owner: hex.EncodeToString(owner[:]), Confidential: true, Limit: limit}, after)
}

// ETHMDeposits discovers BTC M receipts for one Ethereum address.
func (c *IndexClient) ETHMDeposits(ctx context.Context, owner [20]byte, after *BTCDepositCursor, limit int) (BTCDepositPage, error) {
	if limit < 1 || limit > indexapi.MaxItems {
		return BTCDepositPage{}, indexapi.ErrRequest
	}
	return c.btcDeposits(ctx, indexapi.BTCDepositQuery{Chain: accounteth.Chain, Owner: hex.EncodeToString(owner[:]), Private: true, Limit: limit}, after)
}

// The signed source establishes all sibling ordinals for this lock. Carry
// the next one across page boundaries so none may be skipped or collapsed.
func (cur *BTCDepositCursor) accept(txid string, block indexapi.Frontier, pos uint32, outputs []txcore.TieredTransferOutput, lock []byte, ref indexapi.BTCDepositRef) error {
	first := 0
	if cur.next.Source != "" {
		if ref != cur.next || block != cur.block || pos != cur.position {
			return indexapi.ErrChanged
		}
		first = int(cur.next.Index)
	} else if block.Height < cur.block.Height || block.Height == cur.block.Height && (block != cur.block || pos <= cur.position) {
		return indexapi.ErrChanged
	}
	cur.next = indexapi.BTCDepositRef{}
	matched := false
	for i := first; i < len(outputs); i++ {
		item := outputs[i]
		if item.Tier != cur.tier || item.SpendChain != cur.chain || !bytes.Equal(item.PublicCondition, lock) {
			continue
		}
		if matched {
			cur.next = indexapi.BTCDepositRef{Source: txid, Index: uint32(i)}
			break
		}
		if txid != ref.Source || uint32(i) != ref.Index {
			return indexapi.ErrChanged
		}
		matched = true
	}
	if !matched {
		return indexapi.ErrChanged
	}
	cur.block, cur.position = block, pos
	cur.offset++
	return nil
}

func (c *IndexClient) btcDeposits(ctx context.Context, d indexapi.BTCDepositQuery, after *BTCDepositCursor) (BTCDepositPage, error) {
	var z BTCDepositPage
	lock, err := d.Condition()
	if err != nil {
		return z, err
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	cur, items, err := c.depositRefs(ctx, v, d, after)
	if err != nil {
		return z, err
	}
	result := BTCDepositPage{Heads: v.heads, Total: cur.total}
	var src BTCExportStatus
	for _, ref := range items {
		if !chainindex.ValidHash(ref.Source) {
			return z, indexapi.ErrChanged
		}
		if src.Event.TxID != ref.Source {
			src, err = c.confirmedExport(ctx, v.status, v.history, v.heads, ref.Source)
			if err != nil {
				return z, err
			}
		}
		if err := cur.accept(src.Event.TxID, src.Event.Block, src.Event.Position, src.Body.Outputs, lock, ref); err != nil {
			return z, err
		}
		progress, err := c.btcProgress(ctx, v, src, ref.Index)
		if err != nil {
			return z, err
		}
		result.Rows = append(result.Rows, progress)
	}
	if cur.offset < cur.total {
		result.Next = &cur
	} else if cur.next.Source != "" {
		return z, indexapi.ErrChanged
	}
	if err := ctx.Err(); err != nil {
		return z, err
	}
	return result, nil
}

func (c *IndexClient) depositRefs(ctx context.Context, v nativeTView, d indexapi.BTCDepositQuery, after *BTCDepositCursor) (BTCDepositCursor, []indexapi.BTCDepositRef, error) {
	cur := BTCDepositCursor{tier: d.Tier(), instance: v.status.Instance, owner: d.Owner, chain: d.Chain, source: d.SourceChain, heads: v.heads}
	if after != nil {
		if after.tier != cur.tier || after.instance != cur.instance || after.heads != cur.heads || after.owner != cur.owner || after.chain != cur.chain || after.source != cur.source {
			return BTCDepositCursor{}, nil, indexapi.ErrChanged
		}
		cur = *after
		d.Offset = cur.offset
	}
	q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch, Deposits: &d}
	p, err := c.readPlanView(ctx, q, &v.heads)
	if err != nil {
		return BTCDepositCursor{}, nil, err
	}
	b := p.Deposits
	if len(b.Receipts) != 0 || b.Total < d.Offset || after != nil && (cur.total != b.Total || b.Total == d.Offset) || len(b.Items) != min(b.Total-d.Offset, d.Limit) {
		return BTCDepositCursor{}, nil, indexapi.ErrChanged
	}
	cur.total = b.Total
	return cur, b.Items, nil
}
