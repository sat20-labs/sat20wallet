//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// PlanActivity is the public part of one confirmed action. No openings,
// viewing material or off-chain notes are included. A debit with multiple
// registrations has a row for each original foreign output.
type PlanActivity struct {
	TxID        string  `json:"txid"`
	Height      uint64  `json:"height"`
	Position    uint32  `json:"position"`
	Action      string  `json:"action"`
	State       string  `json:"state"`
	Index       *uint32 `json:"index,omitempty"`
	Destination uint32  `json:"destination,omitempty"`
	Anchor      string  `json:"anchor,omitempty"`
}

func activityRow(id string, height uint64, pos uint32, op envelope.Operation, r account.Result) PlanActivity {
	a := PlanActivity{TxID: id, Height: height, Position: pos, Action: "transfer", State: "settled"}
	switch op {
	case envelope.Deploy:
		a.Action = "deploy"
	case envelope.Mint:
		a.Action = "mint"
	case envelope.Burn:
		a.Action = "burn"
	case envelope.Withdraw:
		a.Action = "withdraw"
	}
	if !r.Accepted() {
		a.State = "failed"
	}
	return a
}

func (a PlanActivity) export(dest uint32, tm exportTiming, delivered, invalid bool) PlanActivity {
	a.Destination, a.Index = dest, &tm.Index
	if tm.Registration != nil {
		a.Anchor = tm.Registration.TxID
	}
	switch {
	case invalid:
		a.State = "invalidTarget"
	case delivered:
		a.State = "delivered"
	case tm.Registration != nil:
		a.State = "registered"
	case !tm.RegistrationOpen:
		a.State = "waitingActivation"
	default:
		a.State = "unregistered"
	}
	return a
}

// ReadActivity is an explicit, read-only rescan. It never submits a transaction.
// Filter by address before returning data and bind every page to one replay.
func (c *IndexClient) ReadActivity(ctx context.Context, w *HostWallet, chain uint32) ([]PlanActivity, error) {
	if c == nil || ctx == nil || w == nil {
		return nil, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]PlanActivity, 0)
	switch chain {
	case envelope.PlanBTC:
		var after *BTCExportCursor
		for {
			p, err := c.BTCExportHistory(ctx, w.Address(), after, indexapi.MaxItems)
			if err != nil {
				return nil, err
			}
			if p.Heads != v.heads {
				return nil, indexapi.ErrChanged
			}
			byID := make(map[string]*BTCExportStatus, len(p.Rows))
			for i := range p.Rows {
				byID[p.Rows[i].Event.TxID] = &p.Rows[i]
			}
			for _, e := range p.Events {
				a := activityRow(e.TxID, uint64(e.Block.Height), e.Position, e.Operation, e.Result)
				x := byID[e.TxID]
				if x == nil {
					rows = append(rows, a)
					continue
				}
				for n, o := range x.Body.Outputs {
					if o.SpendChain == chain {
						continue
					}
					progress, err := c.btcProgress(ctx, v, *x, uint32(n))
					if err != nil {
						return nil, err
					}
					rows = append(rows, a.export(o.SpendChain, progress.exportTiming, progress.Delivered(), false))
				}
			}
			after = p.Next
			if after == nil {
				break
			}
		}
	case accounteth.Chain:
		addr, err := w.EthereumAddress()
		if err != nil {
			return nil, err
		}
		var after *ETHExportCursor
		for {
			p, err := c.ETHExportHistory(ctx, common.HexToAddress(addr), after, indexapi.MaxItems)
			if err != nil {
				return nil, err
			}
			if p.Heads != v.heads {
				return nil, indexapi.ErrChanged
			}
			byID := make(map[string]*ETHExportStatus, len(p.Rows))
			for i := range p.Rows {
				byID[p.Rows[i].Event.TxID] = &p.Rows[i]
			}
			for _, e := range p.Events {
				a := activityRow("0x"+e.TxID, e.Height, e.Position, e.Operation, e.Result)
				if e.Invalid != "" || e.Reverted {
					a.State = "failed"
				}
				x := byID[e.TxID]
				if x == nil {
					rows = append(rows, a)
					continue
				}
				for n, o := range x.Body.Outputs {
					if o.SpendChain == chain {
						continue
					}
					progress, err := c.ethProgress(ctx, v, *x, uint32(n))
					if err != nil {
						return nil, err
					}
					rows = append(rows, a.export(o.SpendChain, progress.exportTiming, progress.Delivered(), progress.InvalidTarget))
				}
			}
			after = p.Next
			if after == nil {
				break
			}
		}
	case envelope.PlanNative:
		rows, err = c.nativeActivity(ctx, v, w.Address())
		if err != nil {
			return nil, err
		}
	default:
		return nil, indexapi.ErrRequest
	}
	q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch, Limit: 1}
	if _, err := c.readPlanView(ctx, q, &v.heads); err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, func(a, b PlanActivity) int {
		return cmp.Or(cmp.Compare(b.Height, a.Height), cmp.Compare(b.Position, a.Position))
	})
	return rows, ctx.Err()
}

func (c *IndexClient) nativeActivity(ctx context.Context, v nativeTView, address string) ([]PlanActivity, error) {
	lock, err := nativeLock(address, 1)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	rows := make([]PlanActivity, 0)
	// F has no public owner. Never use its recipient as a search key.
	for _, q := range []indexapi.NativeFunds{{}, {Private: true}, {Private: true, PublicTicker: true}} {
		if q.Private && c.semi == nil {
			continue
		}
		q.Script, q.History, q.Limit = hex.EncodeToString(lock), true, indexapi.MaxItems
		total := -1
		for {
			p, err := c.nativeFundPage(ctx, v, q)
			if err != nil {
				return nil, err
			}
			if total >= 0 && total != p.Total {
				return nil, indexapi.ErrChanged
			}
			total = p.Total
			for _, id := range p.Transactions {
				if seen[id] {
					continue
				}
				r, err := c.nativeTTransaction(ctx, v, id)
				if err != nil {
					return nil, err
				}
				matches := func(prev txscript.NativeXAPPrevout) bool {
					o := prev.Output
					return o != nil && (len(o.Assets) > 0 || o.SAssets != nil) && bytes.Equal(o.PkScript, lock)
				}
				owned := false
				for _, prev := range r.Inputs {
					owned = owned || matches(prev)
				}
				for _, prev := range r.Outputs {
					owned = owned || matches(prev)
				}
				if !owned {
					return nil, indexapi.ErrChanged
				}
				seen[id] = true
				a := PlanActivity{TxID: id, Height: r.Block.Height, Position: r.Slot, Action: "transfer", State: "settled"}
				switch {
				case r.MarketState != "":
					a.Action, a.State = "marketCall", r.MarketState
				case r.market != nil:
					a.Action = "marketPayout"
				case r.Registration != nil:
					a.Action = "arrival"
				case r.PrivateBurn || len(r.Burned) > 0:
					a.Action = "burn"
				case r.BTCAt != 0 || r.ETHAt != 0:
					a.Destination, a.State = envelope.PlanBTC, "exiting"
					if r.ETHAt != 0 {
						a.Destination = envelope.PlanETH
					}
					if r.InvalidTarget {
						a.State = "invalidTarget"
					} else if r.BTCAt > 0 && r.BTCAt <= v.heads.Bitcoin.Height || r.ETHAt > 0 && r.ETHAt <= v.heads.Ethereum.Height {
						a.State = "delivered"
					}
				}
				rows = append(rows, a)
			}
			q.Offset += len(p.Transactions)
			if q.Offset == total {
				break
			}
			if q.Offset > total || len(p.Transactions) == 0 {
				return nil, indexapi.ErrChanged
			}
		}
	}
	return rows, nil
}
