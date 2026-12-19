//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// RestoreNativeBaskets opens only live outputs. RestoreNativeM is the
// separate full history reconciliation, including received/spent counts.
func (c *IndexClient) RestoreNativeBaskets(ctx context.Context, w *HostWallet, limit int) (BasketWallet, error) {
	var z BasketWallet
	if c.semi == nil {
		return z, indexapi.ErrUnsupported
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	keys, err := nativeMKeys(w, v)
	if err != nil {
		return z, err
	}
	defer keys.Clear()
	return c.liveNativeM(ctx, v, w.Address(), keys, limit)
}

// ViewNativeBaskets does not require the signing or sender recovery key.
func (c *IndexClient) ViewNativeBaskets(ctx context.Context, address string, keys *PersonalKeys, limit int) (BasketWallet, error) {
	var z BasketWallet
	if c.semi == nil {
		return z, indexapi.ErrUnsupported
	}
	if keys == nil || keys.ViewSecret == ([32]byte{}) {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	if keys.Universe != v.native.Universe {
		return z, indexapi.ErrInstance
	}
	view := &PersonalKeys{Universe: keys.Universe, ViewSecret: keys.ViewSecret}
	defer view.Clear()
	return c.liveNativeM(ctx, v, address, view, limit)
}

func (c *IndexClient) liveNativeM(ctx context.Context, v nativeTView, address string, keys *PersonalKeys, limit int) (BasketWallet, error) {
	var z BasketWallet
	lock, err := nativeLock(address, limit)
	if err != nil {
		return z, err
	}
	f := indexapi.NativeFunds{Private: true, Script: hex.EncodeToString(lock), Limit: limit}
	return c.liveNativeBaskets(ctx, v, keys, f, lock, [32]byte{})
}

func (c *IndexClient) liveNativeBaskets(ctx context.Context, v nativeTView, keys *PersonalKeys, f indexapi.NativeFunds, lock []byte, owner [32]byte) (BasketWallet, error) {
	var z BasketWallet
	result := BasketWallet{Heads: v.heads, Spendable: make(map[string]*big.Int), Immature: make(map[string]*big.Int)}
	var last indexapi.NativeCoinRef
	var source *NativeTStatus
	var book nativeBook
	total := -1
	for {
		page, err := c.nativeFundPage(ctx, v, f)
		if err != nil {
			return z, err
		}
		if total >= 0 && total != page.Total {
			return z, indexapi.ErrChanged
		}
		if total < 0 && page.Total > 0 {
			book, err = c.nativeMBook(ctx, v)
			if err != nil {
				return z, err
			}
		}
		total = page.Total
		result.Pages++
		for _, ref := range page.Coins {
			if !chainindex.ValidHash(ref.TxID) || ref.TxID < last.TxID || ref.TxID == last.TxID && ref.Vout <= last.Vout {
				return z, indexapi.ErrChanged
			}
			if source == nil || ref.TxID != last.TxID {
				source, err = c.nativeTTransaction(ctx, v, ref.TxID)
				if err != nil {
					return z, err
				}
			}
			hash, err := chainhash.NewHashFromStr(ref.TxID)
			if err != nil || hash.String() != ref.TxID || source.exported(ref.Vout) ||
				uint64(ref.Vout) >= uint64(len(source.Outputs)) || source.Spent[ref.Vout] {
				return z, indexapi.ErrChanged
			}
			out := source.Outputs[ref.Vout].Output
			last = ref
			if out == nil || out.SAssets == nil {
				return z, indexapi.ErrChanged
			}
			var opening txcore.SemiOpening
			if f.Full {
				row, e := c.openNativeF(v, book.View, source, ref.Vout, keys.ViewSecret, owner)
				if errors.Is(e, txcore.ErrNotRecipient) {
					continue
				}
				if e != nil {
					return z, e
				}
				clear(row.Seed[:])
				for _, a := range row.Assets {
					opening.Assets = append(opening.Assets, txcore.SemiEntry{Name: a.Name, Amount: a.Amount})
				}
			} else {
				if out.SAssets.IsNativeC() != f.PublicTicker || !bytes.Equal(out.PkScript, lock) {
					return z, indexapi.ErrChanged
				}
				opening, err = openNativeM(book, source, ref.Vout, keys)
				if err != nil {
					return z, err
				}
				clear(opening.Seed[:])
			}
			// SatoshiNet signs for the next candidate block, including the
			// first eligible block after an Anchor has its first successor.
			due := source.Block.Height + 1
			if source.Registration != nil {
				due++
			}
			if source.Spendable(ref.Vout) != (due <= v.heads.Native.Height+1) {
				return z, indexapi.ErrChanged
			}
			id := envelope.OutPoint{Hash: envelope.TxID(*hash), Index: ref.Vout}
			result.addOutput(id, due, opening, v.heads.Native.Height+1)
		}
		f.Offset += len(page.Coins)
		if f.Offset == total {
			break
		}
	}
	if err := c.basketAvailability(ctx, v.status, account.PlanNativeChain, &result); err != nil {
		return z, err
	}
	return result, nil
}
