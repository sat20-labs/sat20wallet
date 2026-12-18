//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"strings"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BasketBurnHistory is local to this wallet and branch. Public supply
// cannot infer these amounts from a destruction commitment.
type BasketBurnHistory struct {
	Heads  accounteth.Heads
	Chain  uint32
	IDs    []string            `json:"-"`
	Burned map[string]*big.Int `json:"-"`
}

type burnReader struct {
	native  nativeTView
	book    txcore.View
	keys    *PersonalKeys
	owner   [32]byte
	address string
}

func (c *IndexClient) burnReader(ctx context.Context, w *HostWallet, chain uint32) (*burnReader, error) {
	n, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	if w == nil || nilWallet(w.backend) {
		return nil, indexapi.ErrRequest
	}
	r := &burnReader{native: n}
	switch chain {
	case account.PlanNativeChain:
		if c.semi == nil || c.semi.Full() == nil {
			return nil, indexapi.ErrUnsupported
		}
		book, err := c.nativeMBook(ctx, n)
		if err != nil {
			return nil, err
		}
		r.book = book.View
	case n.status.Chain, accounteth.Chain:
		_, r.book, err = c.historyBook(ctx, n, chain)
		if err != nil {
			return nil, err
		}
		if chain == accounteth.Chain {
			addr, err := w.EthereumAddress()
			if err != nil {
				return nil, err
			}
			r.address = strings.ToLower(strings.TrimPrefix(addr, "0x"))
		} else {
			script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
			if err != nil {
				return nil, err
			}
			r.address = hex.EncodeToString(script)
		}
	default:
		return nil, indexapi.ErrUnsupported
	}
	k, err := nativeMKeys(w, n)
	if err != nil {
		return nil, err
	}
	to, err := k.Recipient()
	if err != nil {
		k.Clear()
		return nil, err
	}
	r.keys, r.owner = k, to.Owner
	return r, nil
}

func (c *IndexClient) historyBook(ctx context.Context, n nativeTView, chain uint32) (account.StateView, txcore.View, error) {
	if chain != n.status.Chain && chain != accounteth.Chain || n.status.Rules.BasketKey == "" || checkBTCAccountNetwork(&chaincfg.RegressionNetParams, n.status.Rules.Bitcoin) != nil {
		return account.StateView{}, txcore.View{}, indexapi.ErrUnsupported
	}
	height := n.heads.Bitcoin.Height
	if chain == accounteth.Chain {
		height = n.heads.Ethereum.Height
	}
	host := envelope.Context{Universe: n.native.Universe, Chain: chain}
	return c.basketRegistry(ctx, n.status, n.heads, host, height+1)
}

// History reads retain the actual spend marker. Only a creator comparison
// may project a spent output back to its state at creation.
func (c *IndexClient) historyBasket(ctx context.Context, n nativeTView, chain uint32, pt envelope.OutPoint) (account.BasketCoin, string, error) {
	if chain == accounteth.Chain {
		record, err := c.ethCSource(ctx, ethBasketSession{read: n.planRequest(), heads: n.heads}, pt)
		return record.Coin, record.Origin, err
	}
	if chain != n.status.Chain {
		return account.BasketCoin{}, "", indexapi.ErrUnsupported
	}
	coin, err := c.basketCoin(ctx, n.status, pt)
	origin := coin.Origin
	if origin == "" {
		origin = pt.Hash.String()
	}
	return coin, origin, err
}

type burnRecord struct {
	block    indexapi.TransactionBlock
	position uint32
	assets   []txcore.SemiEntry
}

// A sender can encrypt the burn record for a third party. Recognize
// the source independently before counting the burn as our own.
func (c *IndexClient) burnSource(ctx context.Context, r *burnReader, fact accountAction) error {
	n := r.native
	tx := fact.tx
	pt := fact.result.Consumed[0]
	coin, _, err := c.historyBasket(ctx, n, tx.Context.Chain, pt)
	if err != nil {
		return err
	}
	full := tx.Basket.Move.IsFInput(0)
	if !coin.ValidTier(full) || coin.Previous.ID != pt || coin.SpentBy != tx.TxID || coin.Owner != tx.Basket.Owners[0] ||
		coin.MatureAt < coin.Height || coin.MatureAt > tx.Height || coin.Previous.Output.SpendChain != tx.Context.Chain ||
		coin.Previous.Context.Universe != tx.Context.Universe {
		return indexapi.ErrChanged
	}
	if full {
		src, err := c.openFOriginal(ctx, n.status, n.heads, r.book, coin, r.keys.ViewSecret, r.owner, tx.TxID)
		clear(src.Seed[:])
		return err
	}
	if coin.Owner != r.address {
		return txcore.ErrNotRecipient
	}
	return nil
}

func (c *IndexClient) nativeBurnSource(ctx context.Context, r *burnReader, tx *NativeTStatus) error {
	for op, prev := range tx.Inputs {
		if prev.Full == nil {
			continue
		}
		parent, err := c.nativeTTransaction(ctx, r.native, op.Hash.String())
		if err != nil {
			return err
		}
		if uint64(op.Index) >= uint64(len(parent.Outputs)) || !parent.Spent[op.Index] ||
			!reflect.DeepEqual(parent.Outputs[op.Index].Full, prev.Full) {
			return indexapi.ErrChanged
		}
		book := r.book
		book.Height = parent.Block.Height
		src, err := c.openNativeF(r.native, book, parent, op.Index, r.keys.ViewSecret, r.owner)
		clear(src.Seed[:])
		return err
	}
	return indexapi.ErrChanged
}

func (c *IndexClient) readBasketBurn(ctx context.Context, r *burnReader, id string) (burnRecord, error) {
	var row burnRecord
	n, book := r.native, r.book
	var opening txcore.FullNativeOpening
	var err error
	if book.Context.Chain == account.PlanNativeChain {
		tx, e := c.nativeTTransaction(ctx, n, id)
		if e != nil {
			return row, e
		}
		if !tx.PrivateBurn || len(tx.Outputs) == 0 || tx.Outputs[0].Full == nil {
			return row, indexapi.ErrChanged
		}
		row.block = indexapi.TransactionBlock{Height: tx.Block.Height, Hash: indexapi.Hex(tx.Block.Hash)}
		row.position = tx.Slot
		if e := c.nativeBurnSource(ctx, r, tx); e != nil {
			return row, e
		}
		book.Height = tx.Block.Height
		opening, err = c.openNativeF(n, book, tx, 0, r.keys.ViewSecret, r.owner)
	} else {
		fact, e := c.confirmedAction(ctx, n.status, n.heads, book.Context.Chain, id)
		if e != nil {
			return row, e
		}
		tx, result := fact.tx, fact.result
		if tx.Context != book.Context || tx.Basket == nil || tx.Basket.InvalidRoute || !result.Accepted() ||
			result.Destroyed == nil || !result.MatchesBasketBurn(*tx) {
			return row, indexapi.ErrChanged
		}
		row.block, row.position = fact.block, fact.position
		if e := c.burnSource(ctx, r, fact); e != nil {
			return row, e
		}
		book.Height = tx.Height
		opening, err = tx.Basket.Move.Body.OpenAccountF(book, 0, n.status.MaxActionBytes, r.keys.ViewSecret, r.owner)
	}
	defer clear(opening.Seed[:])
	// An unreadable destruction group on a verified own input must
	// not silently lower the restored total.
	if errors.Is(err, txcore.ErrNotRecipient) {
		return row, indexapi.ErrChanged
	}
	if err != nil {
		return row, err
	}
	if opening.Index != 0 || len(opening.Assets) == 0 {
		return row, indexapi.ErrChanged
	}
	row.assets = fullEntries(opening).Assets
	return row, nil
}

// OpenBasketBurn recovers one confirmed BTC/ETH M or F burn or native F
// burn. Neither the input opening nor a spendable output is returned.
func (c *IndexClient) OpenBasketBurn(ctx context.Context, w *HostWallet, chain uint32, id string) ([]txcore.SemiEntry, error) {
	if !chainindex.ValidHash(id) {
		return nil, indexapi.ErrRequest
	}
	r, err := c.burnReader(ctx, w, chain)
	if err != nil {
		return nil, err
	}
	defer r.keys.Clear()
	row, err := c.readBasketBurn(ctx, r, id)
	if err != nil {
		return nil, err
	}
	if err = c.checkPlanView(ctx, r.native); err != nil {
		return nil, err
	}
	return row.assets, nil
}

// RestoreBasketBurns scans the same public references for every wallet.
// Native C and M use their script histories in RestoreNativeC/M.
func (c *IndexClient) RestoreBasketBurns(ctx context.Context, w *HostWallet, chain uint32, limit int) (BasketBurnHistory, error) {
	var z BasketBurnHistory
	if limit < 1 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	r, err := c.burnReader(ctx, w, chain)
	if err != nil {
		return z, err
	}
	defer r.keys.Clear()
	out := BasketBurnHistory{Heads: r.native.heads, Chain: chain, Burned: make(map[string]*big.Int)}
	q := r.native.planRequest()
	q.BasketBurns = &indexapi.TransferQuery{Chain: chain, Limit: limit}
	var block indexapi.TransactionBlock
	var pos uint32
	var last indexapi.TransferAfter
	for {
		page, err := c.readPlanView(ctx, q, &out.Heads)
		if err != nil {
			return z, err
		}
		refs := page.BasketBurns
		if refs.Total < last.Offset || len(refs.IDs) != min(limit, refs.Total-last.Offset) ||
			last.Offset > 0 && last.Total != refs.Total {
			return z, indexapi.ErrChanged
		}
		for _, id := range refs.IDs {
			if !chainindex.ValidHash(id) || id == last.TxID {
				return z, indexapi.ErrChanged
			}
			row, err := c.readBasketBurn(ctx, r, id)
			if err != nil && !errors.Is(err, txcore.ErrNotRecipient) {
				return z, err
			}
			if row.block.Height < block.Height || row.block.Height == block.Height &&
				(row.block.Hash != block.Hash || row.position <= pos) {
				return z, indexapi.ErrChanged
			}
			if err == nil {
				for _, a := range row.assets {
					name := a.Name.Ticker
					if out.Burned[name] == nil {
						out.Burned[name] = new(big.Int)
					}
					out.Burned[name].Add(out.Burned[name], a.Amount)
				}
				out.IDs = append(out.IDs, id)
			}
			block, pos = row.block, row.position
			last = indexapi.TransferAfter{Instance: q.Instance, Heads: out.Heads, Chain: chain, TxID: id, Offset: last.Offset + 1, Total: refs.Total}
		}
		if last.Offset == refs.Total {
			break
		}
		q.BasketBurns.After = &last
	}
	if err = c.checkPlanView(ctx, r.native); err != nil {
		return z, err
	}
	return out, nil
}
