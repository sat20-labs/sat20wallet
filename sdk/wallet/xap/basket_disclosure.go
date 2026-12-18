//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math/big"
	"reflect"

	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BasketMReference identifies both the destination outpoint and the
// signed source receipt. Physical vout, P:n and source slot may differ.
type BasketMReference struct {
	Instance, Owner, Origin          string
	Chain, Source, Ordinal, Position uint32
	Point                            envelope.OutPoint
	Block                            indexapi.TransactionBlock
}

// BasketMDisclosure opens just one historical single-asset M receipt.
// This does not assert ownership, maturity or an unspent balance.
type BasketMDisclosure struct {
	BasketMReference
	Ticker, DeployID string
	Precision        uint8
	Amount           *big.Int
	Blind            [32]byte
}

type basketMReceipt struct {
	BasketMReference
	book   txcore.View
	out    txcore.TieredTransferOutput
	body   *txcore.TieredTransfer
	credit *txcore.NativeCSource
	native *NativeTStatus
	limit  int
}

func (c *IndexClient) basketMItem(ctx context.Context, n nativeTView, chain uint32, pt envelope.OutPoint) (*basketMReceipt, error) {
	if pt.Hash == (envelope.TxID{}) {
		return nil, indexapi.ErrRequest
	}
	if n.status.Rules.BasketKey == "" {
		return nil, indexapi.ErrUnsupported
	}
	coin, id, err := c.historyBasket(ctx, n, chain, pt)
	if err != nil {
		return nil, err
	}
	p := coin.Previous
	if !coin.ValidTier(false) || p.Output.NativeTicker != "" || p.Output.EntryCount != 1 {
		return nil, indexapi.ErrUnsupported
	}
	if p.ID != pt || p.Context.Universe != n.native.Universe || p.Output.SpendChain != chain ||
		!chainindex.ValidHash(id) || coin.SpentBy != "" && !chainindex.ValidHash(coin.SpentBy) ||
		coin.Height == 0 || coin.MatureAt < coin.Height {
		return nil, indexapi.ErrChanged
	}
	r := &basketMReceipt{BasketMReference: BasketMReference{Instance: n.status.Instance, Owner: coin.Owner, Origin: id,
		Chain: chain, Source: p.Context.Chain, Ordinal: p.Num, Point: pt}, out: p.Output, limit: n.status.MaxActionBytes}
	if r.Source == account.PlanNativeChain {
		err = c.nativeMOriginal(ctx, n, coin, r)
	} else {
		state, book, e := c.historyBook(ctx, n, chain)
		if e != nil {
			return nil, e
		}
		r.book = book
		if r.Source == chain {
			err = c.localMOriginal(ctx, n, coin, state, r)
		} else {
			err = c.foreignMOriginal(ctx, n, coin, r)
		}
	}
	if err != nil {
		return nil, err
	}
	r.book.Context = p.Context
	r.book.Height = r.Block.Height
	return r, nil
}

func (c *IndexClient) localMOriginal(ctx context.Context, n nativeTView, coin account.BasketCoin, state account.StateView, r *basketMReceipt) error {
	a, err := c.confirmedAction(ctx, n.status, n.heads, r.Chain, r.Origin)
	if err != nil {
		return err
	}
	t := a.tx
	if t.Context != coin.Previous.Context || !a.result.Accepted() || t.Height != coin.Height || !validBasketDue(*t, coin.MatureAt) ||
		r.Chain == n.status.Chain && (coin.Origin != "" || r.Point.Hash.String() != t.TxID) {
		return indexapi.ErrChanged
	}
	r.Block, r.Position = a.block, a.position
	// Only this local copy is projected to its state at creation.
	coin.SpentBy = ""
	i := r.Ordinal
	if t.Confidential != nil {
		part := t.CPart(t.COutputPart(i)).Confidential
		if part == nil {
			return indexapi.ErrChanged
		}
		var prior *account.BasketCoin
		if part.Input != nil {
			src, _, e := c.historyBasket(ctx, n, r.Chain, part.Input.Point)
			if e != nil {
				return e
			}
			prior = &src
		}
		var domain [32]byte
		if r.Chain == accounteth.Chain {
			domain, err = accounteth.HistoryDomain(n.status.Instance, n.heads.Genesis)
		} else {
			domain, err = indexapi.ParseID(n.status.Instance)
		}
		if err != nil {
			return err
		}
		r.credit, err = cmOriginal(t, a.result, coin, prior, state, n.status, domain)
		return err
	}
	b := t.Basket
	if b == nil || b.InvalidRoute || uint64(i) >= uint64(len(b.Move.Body.Outputs)) || uint64(i) >= uint64(len(b.Scripts)) ||
		hex.EncodeToString(b.Scripts[i]) != r.Owner || !reflect.DeepEqual(b.Move.Body.Outputs[i], r.out) ||
		r.Chain == n.status.Chain && (uint64(i) >= uint64(len(b.Move.Vouts)) || b.Move.Vouts[i] != r.Point.Index) {
		return indexapi.ErrChanged
	}
	if t.Operation == envelope.Mint {
		reg := a.result.Registration
		if reg == nil || !validAccountAmount(reg.Issued) || !validAccountAmount(t.MintAmount) || reg.Issued.Cmp(t.MintAmount) < 0 {
			return indexapi.ErrChanged
		}
		prior := *reg
		prior.Issued = new(big.Int).Sub(reg.Issued, t.MintAmount)
		if !a.result.MatchesMint(*t, n.status.Rules, prior, n.history) {
			return indexapi.ErrChanged
		}
	}
	for _, created := range a.result.Created {
		if reflect.DeepEqual(created, coin) {
			r.body = &b.Move.Body
			return nil
		}
	}
	return indexapi.ErrChanged
}

func (c *IndexClient) foreignMOriginal(ctx context.Context, n nativeTView, coin account.BasketCoin, r *basketMReceipt) error {
	switch r.Source {
	case n.status.Chain:
		p, err := c.TrackBTCExport(ctx, r.Origin, r.Ordinal)
		if err != nil {
			return err
		}
		if p.Heads != n.heads || p.Ethereum == nil || !reflect.DeepEqual(p.Basket, &coin) {
			return indexapi.ErrChanged
		}
		r.Block = indexapi.TransactionBlock{Height: uint64(p.Event.Block.Height), Hash: p.Event.Block.Hash}
		r.Position, r.body, r.credit = p.Event.Position, &p.Body, p.MOutputs[r.Ordinal]
	case accounteth.Chain:
		p, err := c.TrackETHExport(ctx, r.Origin, r.Ordinal)
		if err != nil {
			return err
		}
		if p.Heads != n.heads || p.Bitcoin == nil || p.InvalidTarget || !reflect.DeepEqual(p.Basket, &coin) {
			return indexapi.ErrChanged
		}
		r.Block = indexapi.TransactionBlock{Height: p.Event.Height, Hash: p.Event.BlockHash}
		r.Position, r.body, r.credit = p.Event.Position, &p.Body, p.MOutputs[r.Ordinal]
	default:
		return indexapi.ErrChanged
	}
	if r.credit != nil {
		return checkRoutedCM(r.book, coin.Previous, r.credit)
	}
	return nil
}

func (c *IndexClient) nativeMOriginal(ctx context.Context, n nativeTView, coin account.BasketCoin, r *basketMReceipt) error {
	src, err := c.nativeTTransaction(ctx, n, r.Origin)
	if err != nil {
		return err
	}
	if src.TxID != r.Origin || src.departure == nil || !src.semi.IsExit() || src.Registration != nil || r.Ordinal != 0 || src.InvalidTarget {
		return indexapi.ErrChanged
	}
	want := *src.departure
	if r.Chain == n.status.Chain {
		target, _, err := c.btcArrivalCoin(ctx, n, want)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(target, &coin) {
			return indexapi.ErrChanged
		}
	} else {
		want.SpentBy = coin.SpentBy
		if !reflect.DeepEqual(want, coin) {
			return indexapi.ErrChanged
		}
	}
	book, err := c.nativeMBook(ctx, n)
	if err != nil {
		return err
	}
	r.native, r.book = src, book.View
	r.Block = indexapi.TransactionBlock{Height: src.Block.Height, Hash: indexapi.Hex(src.Block.Hash)}
	r.Position = src.Slot
	return nil
}

func (r *basketMReceipt) open(keys *PersonalKeys, incoming bool, views [][32]byte) (txcore.SemiOpening, error) {
	if len(views) != 0 && (incoming || r.credit != nil) {
		return txcore.SemiOpening{}, indexapi.ErrRequest
	}
	key := keys.SenderRecovery
	if incoming {
		key = keys.ViewSecret
	}
	if key == ([32]byte{}) {
		return txcore.SemiOpening{}, indexapi.ErrRequest
	}
	if s := r.credit; s != nil {
		if incoming {
			return s.Statement.OpenBasketM(r.book, s.Receipt, key)
		}
		return s.Statement.OpenSentM(s.Receipt, key)
	}
	if r.native != nil {
		if incoming {
			return openNativeM(nativeBook{View: r.book}, r.native, 0, keys)
		}
		return r.native.semi.OpenNativeSent(r.book, 0, key, views...)
	}
	return r.body.OpenSingleM(r.book, r.Ordinal, r.limit, key, incoming, views...)
}

func (r *basketMReceipt) check(d *BasketMDisclosure) error {
	if d.BasketMReference != r.BasketMReference {
		return indexapi.ErrChanged
	}
	id, ok := r.book.NativeDeployments[d.Ticker]
	asset, found := r.book.NativeAssets[d.Ticker]
	if !ok || !found || id.HostTxID != d.DeployID || asset.Precision != d.Precision {
		return indexapi.ErrRequest
	}
	name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: d.Ticker}
	row := txcore.SemiOpening{Index: r.Ordinal, Seed: d.Blind, Assets: []txcore.SemiEntry{{Name: name, Amount: d.Amount}}}
	defer clear(row.Seed[:])
	if err := r.out.CheckSingleM(r.book, row); err != nil {
		return err
	}
	if r.native != nil {
		return r.native.checkItem(r.book, row)
	}
	return nil
}

// DiscloseBasketM opens a confirmed BTC or ETH output locally. For a
// mixed outgoing payment views contains the F public viewing keys in
// original output order. No viewing or recovery key is exported.
func (c *IndexClient) DiscloseBasketM(ctx context.Context, keys *PersonalKeys, chain uint32, point envelope.OutPoint, incoming bool, views ...[32]byte) (*BasketMDisclosure, error) {
	if keys == nil {
		return nil, indexapi.ErrRequest
	}
	n, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	if keys.Universe != n.native.Universe {
		return nil, indexapi.ErrInstance
	}
	r, err := c.basketMItem(ctx, n, chain, point)
	if err != nil {
		return nil, err
	}
	o, err := r.open(keys, incoming, views)
	if err != nil {
		return nil, err
	}
	defer clear(o.Seed[:])
	if o.Index != r.Ordinal || len(o.Assets) != 1 || o.Assets[0].Amount == nil {
		return nil, indexapi.ErrChanged
	}
	entry := o.Assets[0]
	name := entry.Name.Ticker
	d := &BasketMDisclosure{BasketMReference: r.BasketMReference, Ticker: name,
		DeployID: r.book.NativeDeployments[name].HostTxID, Precision: r.book.NativeAssets[name].Precision,
		Amount: new(big.Int).Set(entry.Amount), Blind: o.Seed}
	if err := r.check(d); err != nil {
		return nil, err
	}
	if err := c.checkPlanView(ctx, n); err != nil {
		return nil, err
	}
	return d, nil
}

// VerifyBasketMDisclosure independently resolves the public original.
// The opening stays local even when the index has changed branch.
func (c *IndexClient) VerifyBasketMDisclosure(ctx context.Context, d *BasketMDisclosure) error {
	if d == nil || d.Amount == nil || d.Amount.Sign() <= 0 {
		return indexapi.ErrRequest
	}
	n, err := c.nativeTView(ctx)
	if err != nil {
		return err
	}
	if d.Instance != n.status.Instance {
		return indexapi.ErrInstance
	}
	r, err := c.basketMItem(ctx, n, d.Chain, d.Point)
	if err != nil {
		return err
	}
	if err := r.check(d); err != nil {
		return err
	}
	return c.checkPlanView(ctx, n)
}
