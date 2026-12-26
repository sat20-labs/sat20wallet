//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"reflect"
	"slices"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Unregistered returns original ordinals in source order. The candidate
// may already be in a pool, and an ETH receipt may still be awaiting E.
func (s BTCExportStatus) Unregistered() []uint32 {
	return unregisteredExports(s.Body, s.Receipts)
}

func unregisteredExports(body txcore.TieredTransfer, receipts []indexapi.PlanReceipt) []uint32 {
	registered := make(map[uint32]bool, len(receipts))
	for _, r := range receipts {
		registered[r.Index] = true
	}
	var indices []uint32
	for i, out := range body.Outputs {
		if out.SpendChain != body.Context.Chain && !registered[uint32(i)] {
			indices = append(indices, uint32(i))
		}
	}
	return indices
}

type BTCExportPage struct {
	Events []indexapi.AccountEvent
	Heads  accounteth.Heads
	Rows   []BTCExportStatus
	Next   *BTCExportCursor
}

type BTCExportCursor struct {
	heads                 accounteth.Heads
	instance, owner, seek string
	block                 indexapi.Frontier
	position              uint32
}

// BTCExportHistory recovers a sender's confirmed cross-chain debits without
// prior transaction IDs or a list of tickers. Each row keeps the complete
// source including its local items, so H:n always uses the original n.
// Limit counts address events. Follow Next even when Rows is empty.
func (c *IndexClient) BTCExportHistory(ctx context.Context, address string, after *BTCExportCursor, limit int) (BTCExportPage, error) {
	var z BTCExportPage
	if limit < 1 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	owner, s, q, err := c.planBTCAddress(ctx, address)
	if err != nil {
		return z, err
	}
	if after != nil && (after.instance != s.Instance || after.owner != owner || after.seek == "") {
		return z, indexapi.ErrRequest
	}
	h, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return z, err
	}
	cur := BTCExportCursor{heads: heads, instance: s.Instance, owner: owner}
	if after != nil {
		if after.heads != heads {
			return z, indexapi.ErrChanged
		}
		cur = *after
	}
	query := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: owner, After: cur.seek, Limit: limit}
	page, err := c.AccountRead(ctx, indexapi.AccountHistoryPath, query)
	if err != nil {
		return z, err
	}
	if len(page.Events) == 0 && (page.Next != "" || after != nil) {
		return z, indexapi.ErrChanged
	}
	out := BTCExportPage{Heads: heads, Events: page.Events}
	for _, e := range page.Events {
		if e.Block.Height < cur.block.Height || e.Block.Height == cur.block.Height &&
			(e.Block != cur.block || e.Position <= cur.position) {
			return z, indexapi.ErrChanged
		}
		cur.block, cur.position = e.Block, e.Position
		if !e.Operation.IsTransfer() || !e.Result.Accepted() || e.Result.Private != nil && !e.Result.Private.Statement.Intent.ForeignM() {
			continue
		}
		st, fact, err := c.btcTransaction(ctx, s, q.ReplayEpoch, e.TxID, &heads)
		if err != nil {
			return z, err
		}
		if fact == nil || !reflect.DeepEqual(st.Host.Event, &e) {
			return z, indexapi.ErrChanged
		}
		// The same history also includes fee sponsors and local recipients.
		// An asset basket or two equal outputs still refer to one source.
		sent := fact.Basket != nil && fact.HasExport() && (slices.Contains(fact.Basket.COwners, owner) || slices.Contains(fact.Basket.Owners, owner))
		if c := fact.Confidential; c != nil {
			sent = fact.HasExport() && c.From == owner
		}
		if fact.Private != nil {
			payers, _ := fact.Private.MExports()
			sent = slices.Contains(payers, owner)
		}
		for _, p := range fact.Payments {
			if p.From == owner && (p.Destination != 0 || len(fact.SplitCredits) != 0 && fact.HasExport()) {
				sent = true
				break
			}
		}
		if sent {
			row, err := c.exportFromStatus(ctx, s, h, st)
			if err != nil {
				return z, err
			}
			out.Rows = append(out.Rows, row)
		}
	}
	if page.Next != "" {
		cur.seek = page.Next
		out.Next = &cur
	}
	// The BTC address query pins only the BTC head. Close the three-chain
	// view even when the page contained no qualifying sender.
	q.Limit = 1
	if _, err := c.readPlanView(ctx, q, &heads); err != nil {
		return z, err
	}
	return out, ctx.Err()
}
