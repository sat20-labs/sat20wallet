//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"maps"
	"math/big"
	"slices"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Inputs and Outputs are gross amounts for this lock, including change.
// The difference already accounts for any fee paid by this lock.
type NativeTFlow struct {
	Ticker, DeployID string
	Precision        uint8
	Inputs, Outputs  *big.Int
	Burned           *big.Int // Portion of Inputs destroyed, excluding the miner fee.
}

type NativeTEntry struct {
	TxID         string
	Block        chainview.Point
	Slot         uint32
	Registration *indexapi.PlanReceipt
	SatFee       int64
	GasFee       *big.Int // Whole transaction, counted once regardless of asset count.
	Flows        []NativeTFlow
}

type NativeTHolding struct {
	indexapi.AccountBalance
	Precision uint8
}

type NativeHistoryPage struct {
	Heads    accounteth.Heads
	Total    int
	Rows     []NativeTEntry
	Next     *NativeHistoryCursor
	Holdings []NativeTHolding // Only on the final page.
}

type nativeHeldOutput struct {
	prev             txscript.NativeXAPPrevout
	spent, spendable bool
}

type NativeHistoryCursor struct {
	instance, script string
	heads            accounteth.Heads
	height           uint64
	slot             uint32
	total, offset    int
	owned            map[indexapi.NativeCoinRef]nativeHeldOutput
}

// Keep a lock's outputs until their actual spending transaction occurs in
// the scan, even if the final view already reports those outputs spent.
func (cur *NativeHistoryCursor) apply(lock []byte, id string, tx *NativeTStatus) (NativeTEntry, error) {
	var z NativeTEntry
	if tx.Block.Height < cur.height || tx.Block.Height == cur.height && tx.Slot <= cur.slot {
		return z, indexapi.ErrChanged
	}
	flows := make(map[string]NativeTFlow)
	add := func(prev txscript.NativeXAPPrevout, input bool) {
		for _, a := range prev.Output.Assets {
			fact := prev.Assets[a.Name]
			key := fact.Deployment.HostTxID
			f, ok := flows[key]
			if !ok {
				f = NativeTFlow{Ticker: a.Name.Ticker, DeployID: key, Precision: fact.Precision, Inputs: new(big.Int), Outputs: new(big.Int), Burned: new(big.Int)}
				flows[key] = f
			}
			if input {
				f.Inputs.Add(f.Inputs, a.Amount.Value)
			} else {
				f.Outputs.Add(f.Outputs, a.Amount.Value)
			}
		}
	}
	for op, prev := range tx.Inputs {
		if len(prev.Output.Assets) == 0 || !bytes.Equal(prev.Output.PkScript, lock) {
			continue
		}
		ref := indexapi.NativeCoinRef{TxID: op.Hash.String(), Vout: op.Index}
		if !cur.owned[ref].spent {
			return z, indexapi.ErrChanged
		}
		delete(cur.owned, ref)
		add(prev, true)
	}
	for _, a := range tx.Burned {
		key := tx.Outputs[0].Assets[a.Name].Deployment.HostTxID
		f, ok := flows[key]
		if !ok || f.Ticker != a.Name.Ticker || f.Inputs.Cmp(a.Amount.Value) < 0 {
			return z, indexapi.ErrChanged
		}
		f.Burned.Set(a.Amount.Value)
	}
	for i, prev := range tx.Outputs {
		if len(prev.Output.Assets) == 0 || !bytes.Equal(prev.Output.PkScript, lock) {
			continue
		}
		ref := indexapi.NativeCoinRef{TxID: id, Vout: uint32(i)}
		if _, exists := cur.owned[ref]; exists {
			return z, indexapi.ErrChanged
		}
		cur.owned[ref] = nativeHeldOutput{prev: prev, spent: tx.Spent[i], spendable: tx.Spendable(uint32(i))}
		add(prev, false)
	}
	if len(flows) == 0 {
		return z, indexapi.ErrChanged
	}
	row := NativeTEntry{TxID: id, Block: tx.Block, Slot: tx.Slot, Registration: tx.Registration, SatFee: tx.SatFee, GasFee: tx.GasFee}
	for _, key := range slices.Sorted(maps.Keys(flows)) {
		row.Flows = append(row.Flows, flows[key])
	}
	cur.height, cur.slot = tx.Block.Height, tx.Slot
	cur.offset++
	return row, nil
}

// Match the independently queried live set to the remaining verified
// originals. Remove each reference once, including across page boundaries.
func (c *IndexClient) nativeHoldings(ctx context.Context, v nativeTView, cur *NativeHistoryCursor) ([]NativeTHolding, error) {
	totals := make(map[string]NativeTHolding)
	size := len(cur.owned)
	q := indexapi.NativeFunds{Script: cur.script, Limit: indexapi.MaxItems}
	for {
		page, err := c.nativeFundPage(ctx, v, q)
		if err != nil {
			return nil, err
		}
		if page.Total != size {
			return nil, indexapi.ErrChanged
		}
		for _, ref := range page.Coins {
			coin, ok := cur.owned[ref]
			if !ok || coin.spent {
				return nil, indexapi.ErrChanged
			}
			delete(cur.owned, ref)
			for _, a := range coin.prev.Output.Assets {
				fact := coin.prev.Assets[a.Name]
				key := fact.Deployment.HostTxID
				h, ok := totals[key]
				if !ok {
					h = NativeTHolding{Precision: fact.Precision, AccountBalance: indexapi.AccountBalance{
						Ticker: a.Name.Ticker, DeployID: key, Spendable: new(big.Int), Immature: new(big.Int)}}
					totals[key] = h
				}
				if coin.spendable {
					h.Spendable.Add(h.Spendable, a.Amount.Value)
				} else {
					h.Immature.Add(h.Immature, a.Amount.Value)
				}
			}
		}
		q.Offset += len(page.Coins)
		if q.Offset == size {
			break
		}
	}
	var result []NativeTHolding
	for _, key := range slices.Sorted(maps.Keys(totals)) {
		result = append(result, totals[key])
	}
	return result, nil
}

// NativeTHistory recovers confirmed T registrations and payments for one
// regtest address. It needs no prior transaction IDs or deployment list.
// The Indexer supplies discovery, including fully spent chains of outputs.
func (c *IndexClient) NativeTHistory(ctx context.Context, address string, after *NativeHistoryCursor, limit int) (NativeHistoryPage, error) {
	var z NativeHistoryPage
	lock, err := nativeLock(address, limit)
	if err != nil {
		return z, err
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	cur := NativeHistoryCursor{instance: v.status.Instance, script: hex.EncodeToString(lock), heads: v.heads}
	if after == nil {
		cur.owned = make(map[indexapi.NativeCoinRef]nativeHeldOutput)
	} else {
		if after.instance != cur.instance || after.script != cur.script || after.heads != cur.heads {
			return z, indexapi.ErrChanged
		}
		cur = *after
		cur.owned = maps.Clone(after.owned)
	}
	page, err := c.nativeFundPage(ctx, v, indexapi.NativeFunds{Script: cur.script, Offset: cur.offset, Limit: limit, History: true})
	if err != nil {
		return z, err
	}
	if after != nil && cur.total != page.Total {
		return z, indexapi.ErrChanged
	}
	cur.total = page.Total
	out := NativeHistoryPage{Heads: v.heads, Total: cur.total}
	for _, id := range page.Transactions {
		if !chainindex.ValidHash(id) {
			return z, indexapi.ErrChanged
		}
		tx, err := c.nativeTTransaction(ctx, v, id)
		if err != nil {
			return z, err
		}
		row, err := cur.apply(lock, id, tx)
		if err != nil {
			return z, err
		}
		out.Rows = append(out.Rows, row)
	}
	if cur.offset < cur.total {
		out.Next = &cur
	} else {
		out.Holdings, err = c.nativeHoldings(ctx, v, &cur)
		if err != nil {
			return z, err
		}
	}
	if err := ctx.Err(); err != nil {
		return z, err
	}
	return out, nil
}
