//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/indexapi"
)

type NativeTCoin struct {
	OutPoint  wire.OutPoint
	Previous  txscript.NativeXAPPrevout
	Height    uint64
	Spendable bool
}

// Cursors are local to a single scan. Any host movement or replay
// invalidates the remainder, even when the address has not changed.
type NativeTCursor struct {
	instance, script string
	heads            accounteth.Heads
	total, offset    int
	sats             bool
	last             indexapi.NativeCoinRef
}

type NativeTPage struct {
	Heads   accounteth.Heads
	Context wire.NativeXAPContext
	Total   int
	Coins   []NativeTCoin
	Next    *NativeTCursor
}

func nativeAddress(address string, limit int) (btcutil.Address, error) {
	params := chaincfg.XAPParams()
	addr, err := btcutil.DecodeAddress(address, params)
	if err != nil || !addr.IsForNet(params) || limit < 1 || limit > indexapi.MaxItems {
		return nil, indexapi.ErrRequest
	}
	return addr, nil
}

func nativeLock(address string, limit int) ([]byte, error) {
	addr, err := nativeAddress(address, limit)
	if err != nil {
		return nil, err
	}
	if _, ok := addr.(*btcutil.AddressTaproot); !ok {
		return nil, indexapi.ErrUnsupported
	}
	return txscript.PayToAddrScript(addr)
}

func (c *IndexClient) nativeFundPage(ctx context.Context, v nativeTView, f indexapi.NativeFunds) (*indexapi.NativeFundPage, error) {
	q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch, NativeFunds: &f}
	p, err := c.readPlanView(ctx, q, &v.heads)
	if err != nil {
		return nil, err
	}
	b := p.NativeFunds
	if b.Total < f.Offset || f.Offset > 0 && b.Total == f.Offset {
		return nil, indexapi.ErrChanged
	}
	n := min(f.Limit, b.Total-f.Offset)
	if f.Markets != "" {
		if len(b.Markets) != n || len(b.Coins)+len(b.Transactions) != 0 {
			return nil, indexapi.ErrChanged
		}
		return b, nil
	}
	if len(b.Markets) != 0 || f.History && (len(b.Coins) != 0 || len(b.Transactions) != n) ||
		!f.History && (len(b.Transactions) != 0 || len(b.Coins) != n) {
		return nil, indexapi.ErrChanged
	}
	return b, nil
}

// NativeTOutputs discovers confirmed T outputs for a native P2TR address.
// Each result carries the full basket. No deployment list, transaction ID
// or saved wallet history is required to start a scan.
func (c *IndexClient) NativeTOutputs(ctx context.Context, address string, after *NativeTCursor, limit int) (NativeTPage, error) {
	return c.nativeOutputs(ctx, address, after, limit, false)
}

// NativeSatOutputs keeps plain P2TR funds and sat change out of the
// deployment balance, even if the scripts and native parent coincide.
func (c *IndexClient) NativeSatOutputs(ctx context.Context, address string, after *NativeTCursor, limit int) (NativeTPage, error) {
	return c.nativeOutputs(ctx, address, after, limit, true)
}

func (c *IndexClient) nativeOutputs(ctx context.Context, address string, after *NativeTCursor, limit int, sats bool) (NativeTPage, error) {
	var z NativeTPage
	lock, err := nativeLock(address, limit)
	if err != nil {
		return z, err
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	f := indexapi.NativeFunds{Sats: sats, Script: hex.EncodeToString(lock), Limit: limit}
	var last indexapi.NativeCoinRef
	if after != nil {
		if after.sats != sats || after.instance != v.status.Instance || after.script != f.Script || after.heads != v.heads {
			return z, indexapi.ErrChanged
		}
		f.Offset, last = after.offset, after.last
	}
	b, err := c.nativeFundPage(ctx, v, f)
	if err != nil {
		return z, err
	}
	if after != nil && after.total != b.Total {
		return z, indexapi.ErrChanged
	}
	page := NativeTPage{Heads: v.heads, Context: v.native, Total: b.Total}
	var tx *NativeTStatus
	for _, ref := range b.Coins {
		if !chainindex.ValidHash(ref.TxID) || ref.TxID < last.TxID || ref.TxID == last.TxID && ref.Vout <= last.Vout {
			return z, indexapi.ErrChanged
		}
		if tx == nil || ref.TxID != last.TxID {
			if sats {
				tx, err = c.nativeParent(ctx, v, ref.TxID)
			} else {
				tx, err = c.nativeTTransaction(ctx, v, ref.TxID)
			}
			if err != nil {
				return z, err
			}
		}
		hash, err := chainhash.NewHashFromStr(ref.TxID)
		if err != nil || uint64(ref.Vout) >= uint64(len(tx.Outputs)) || tx.Spent[ref.Vout] ||
			tx.Outputs[ref.Vout].Output == nil || tx.Outputs[ref.Vout].Output.SAssets != nil || txscript.PlanSat(tx.Outputs[ref.Vout].Output) != sats || !bytes.Equal(tx.Outputs[ref.Vout].Output.PkScript, lock) {
			return z, indexapi.ErrChanged
		}
		page.Coins = append(page.Coins, NativeTCoin{OutPoint: wire.OutPoint{Hash: *hash, Index: ref.Vout},
			Previous: tx.Outputs[ref.Vout], Height: tx.Block.Height, Spendable: tx.Spendable(ref.Vout)})
		last = ref
	}
	if next := f.Offset + len(page.Coins); next < page.Total {
		page.Next = &NativeTCursor{sats: sats, instance: v.status.Instance, script: f.Script, heads: v.heads, total: b.Total, offset: next, last: last}
	}
	return page, ctx.Err()
}
