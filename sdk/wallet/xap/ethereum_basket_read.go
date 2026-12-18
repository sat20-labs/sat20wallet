//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"reflect"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type ethBasketSession struct {
	status  indexapi.AccountStatus
	read    indexapi.PlanViewRequest
	heads   accounteth.Heads
	owner   string
	from    [20]byte
	state   account.StateView
	view    txcore.View
	domain  [32]byte
	history *chainview.History
}

func (c *IndexClient) ethAccountSession(ctx context.Context, w *HostWallet) (ethBasketSession, error) {
	var z ethBasketSession
	if w == nil || nilWallet(w.backend) {
		return z, indexapi.ErrRequest
	}
	addr, err := w.EthereumAddress()
	if err != nil {
		return z, err
	}
	return c.ethAccountAt(ctx, common.HexToAddress(addr))
}

func (c *IndexClient) ethAccountAt(ctx context.Context, from [20]byte) (ethBasketSession, error) {
	var z ethBasketSession
	if from == ([20]byte{}) {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	h, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return z, err
	}
	x := envelope.Context{Chain: accounteth.Chain, Universe: s.Rules.Bitcoin.Universe}
	domain, err := accounteth.HistoryDomain(s.Instance, heads.Genesis)
	if err != nil {
		return z, err
	}
	return ethBasketSession{status: s, read: q, heads: heads, owner: hex.EncodeToString(from[:]), from: from,
		view: txcore.View{Context: x, Height: heads.Ethereum.Height + 1}, domain: domain, history: h}, nil
}

func (c *IndexClient) ethBasketSession(ctx context.Context, w *HostWallet) (ethBasketSession, error) {
	s, err := c.ethAccountSession(ctx, w)
	if err != nil {
		return s, err
	}
	return c.ethBasketRegistry(ctx, s)
}

func (c *IndexClient) ethBasketRegistry(ctx context.Context, s ethBasketSession) (ethBasketSession, error) {
	if s.status.Rules.BasketKey == "" {
		return ethBasketSession{}, indexapi.ErrUnsupported
	}
	var err error
	s.state, s.view, err = c.basketRegistry(ctx, s.status, s.heads, s.view.Context, s.view.Height)
	return s, err
}

// Point reads include spent records. Recovery checks the exact spender
// while signing requires a live record in the same pinned view.
func (c *IndexClient) ethCSource(ctx context.Context, s ethBasketSession, id envelope.OutPoint) (indexapi.ETHBasketRecord, error) {
	q := s.read
	q.Baskets = &indexapi.ETHBasketQuery{Heads: s.heads, Point: &id, Limit: 1}
	page, err := c.readPlanView(ctx, q, &s.heads)
	if err != nil {
		return indexapi.ETHBasketRecord{}, err
	}
	if len(page.Baskets) != 1 || page.Baskets[0].Coin.Previous.ID != id {
		return indexapi.ETHBasketRecord{}, indexapi.ErrChanged
	}
	return page.Baskets[0], nil
}

func (c *IndexClient) ethCPriors(ctx context.Context, s ethBasketSession, r account.Result, owner string) (map[int]*account.BasketCoin, error) {
	return readCPriors(r, owner, func(in account.CInput) (account.BasketCoin, error) {
		rec, err := c.ethCSource(ctx, s, in.Point)
		return rec.Coin, err
	})
}

func (c *IndexClient) openETHBasket(ctx context.Context, s ethBasketSession, k *PersonalKeys, row indexapi.ETHBasketRecord) (txcore.SemiOpening, error) {
	var z txcore.SemiOpening
	coin := row.Coin
	p := coin.Previous
	if coin.Owner != s.owner || coin.SpentBy != "" || coin.Height > s.heads.Ethereum.Height || coin.MatureAt < coin.Height || p.Output.Tier != txcore.TierAssetHidden || p.Output.SpendChain != s.view.Context.Chain {
		return z, indexapi.ErrChanged
	}
	if p.Context.Chain == account.PlanNativeChain {
		row, _, err := c.openDeparture(ctx, s.heads, row.Origin, coin, k)
		return row, err
	}
	if p.Context == s.status.Rules.Bitcoin {
		return c.openBTCToETH(ctx, s, k, row)
	}
	if p.Context != s.view.Context {
		return z, indexapi.ErrChanged
	}
	st, tx, err := c.ethTransaction(ctx, s.status, s.read.ReplayEpoch, row.Origin, &s.heads)
	if err != nil {
		return z, err
	}
	if st.Event == nil || tx == nil || !validBasketDue(*tx, coin.MatureAt) || tx.Height != coin.Height || !st.Event.Result.Accepted() {
		return z, indexapi.ErrChanged
	}
	if out := tx.Confidential; out != nil {
		var prior *account.BasketCoin
		part := tx.CPart(tx.COutputPart(p.Num)).Confidential
		if part == nil {
			return z, indexapi.ErrChanged
		}
		if part.Input != nil {
			rec, err := c.ethCSource(ctx, s, part.Input.Point)
			if err != nil {
				return z, err
			}
			prior = &rec.Coin
		}
		return openCMReceipt(s.view, tx, st.Event.Result, coin, prior, s.state, s.status, s.domain, k)
	}
	if tx.Basket == nil {
		return z, indexapi.ErrChanged
	}
	if tx.Operation == envelope.Mint {
		reg := st.Event.Result.Registration
		if reg == nil || !validAccountAmount(reg.Issued) || tx.MintAmount == nil || reg.Issued.Cmp(tx.MintAmount) < 0 {
			return z, indexapi.ErrChanged
		}
		prior := *reg
		prior.Issued = new(big.Int).Sub(reg.Issued, tx.MintAmount)
		if !st.Event.Result.MatchesMint(*tx, s.status.Rules, prior, s.history) {
			return z, indexapi.ErrChanged
		}
	}
	// ethTransaction has reconstructed the hosted Base, all payment
	// commitments and every ordinal, including any transparent receipt.
	found := false
	for _, created := range st.Event.Result.Created {
		if reflect.DeepEqual(created, coin) {
			found = true
			break
		}
	}
	if !found {
		return z, indexapi.ErrChanged
	}
	rows, err := txcore.OpenSemiGroup(s.view, tx.Basket.Move.BodyBytes, s.status.MaxActionBytes, p.Output.Group, k.ViewSecret)
	if err != nil {
		return z, err
	}
	if len(rows) != 1 || rows[0].Index != p.Num || len(rows[0].Assets) != p.Output.EntryCount {
		return z, indexapi.ErrChanged
	}
	return rows[0], nil
}

// The commitment and cipher belong to the original BTC statement.
// The spend reference is the actual ETH projection of that output.
func (c *IndexClient) openBTCToETH(ctx context.Context, s ethBasketSession, k *PersonalKeys, row indexapi.ETHBasketRecord) (txcore.SemiOpening, error) {
	var z txcore.SemiOpening
	prev := row.Coin.Previous
	src, err := c.TrackBTCExport(ctx, row.Origin, prev.Num)
	if err != nil {
		return z, err
	}
	if src.Heads != s.heads || src.Ethereum == nil || src.Basket == nil || !reflect.DeepEqual(*src.Basket, row.Coin) {
		return z, indexapi.ErrChanged
	}
	if fromC := src.MOutputs[prev.Num]; fromC != nil {
		return openRoutedCM(s.view, prev, fromC, k)
	}
	raw, err := txcore.EncodeTieredTransfer(src.Body, s.status.MaxActionBytes)
	if err != nil {
		return z, err
	}
	v := s.view
	v.Context = prev.Context
	v.Height = uint64(src.Event.Block.Height)
	rows, err := txcore.OpenSemiGroup(v, raw, s.status.MaxActionBytes, prev.Output.Group, k.ViewSecret)
	if err != nil {
		return z, err
	}
	if len(rows) != 1 || rows[0].Index != prev.Num || len(rows[0].Assets) != 1 {
		return z, indexapi.ErrChanged
	}
	return rows[0], nil
}

func (c *IndexClient) RestoreETHBaskets(ctx context.Context, w *HostWallet, limit int) (BasketWallet, error) {
	var z BasketWallet
	if limit < 1 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	s, err := c.ethBasketSession(ctx, w)
	if err != nil {
		return z, err
	}
	k, err := btcMKeys(w, s.status.Rules.Bitcoin)
	if err != nil {
		return z, err
	}
	defer k.Clear()
	return c.liveETHBaskets(ctx, s, k, limit)
}

// ViewETHBaskets takes the raw EOA and only the incoming capability.
// Signed originals and P:n are checked as for a full wallet import.
func (c *IndexClient) ViewETHBaskets(ctx context.Context, owner [20]byte, keys *PersonalKeys, limit int) (BasketWallet, error) {
	var z BasketWallet
	view, err := basketViewer(keys, limit)
	if err != nil {
		return z, err
	}
	defer view.Clear()
	s, err := c.ethAccountAt(ctx, owner)
	if err != nil {
		return z, err
	}
	if view.Universe != s.view.Context.Universe {
		return z, indexapi.ErrInstance
	}
	s, err = c.ethBasketRegistry(ctx, s)
	if err != nil {
		return z, err
	}
	return c.liveETHBaskets(ctx, s, view, limit)
}

func (c *IndexClient) liveETHBaskets(ctx context.Context, s ethBasketSession, k *PersonalKeys, limit int) (BasketWallet, error) {
	var z BasketWallet
	out := BasketWallet{Heads: s.heads, Spendable: make(map[string]*big.Int), Immature: make(map[string]*big.Int)}
	q := s.read
	q.Baskets = &indexapi.ETHBasketQuery{Heads: s.heads, Owner: s.owner, Limit: limit}
	var last []byte
	for {
		p, err := c.readPlanView(ctx, q, &s.heads)
		if err != nil {
			return z, err
		}
		if q.Baskets.Offset > 0 && len(p.Baskets) == 0 {
			return z, indexapi.ErrChanged
		}
		out.Pages++
		for _, record := range p.Baskets {
			key := envelope.AppendOutPoint(nil, record.Coin.Previous.ID)
			if bytes.Compare(key, last) <= 0 {
				return z, indexapi.ErrChanged
			}
			last = key
			opening, err := c.openETHBasket(ctx, s, k, record)
			if err != nil {
				return z, err
			}
			out.add(record.Coin, opening, s.heads.Ethereum.Height)
			clear(opening.Seed[:])
		}
		if !p.More {
			break
		}
		q.Baskets.Offset += uint64(len(p.Baskets))
	}
	if _, err := c.readPlanView(ctx, q, &s.heads); err != nil {
		return z, err
	}
	if err := c.basketAvailability(ctx, s.status, s.view.Context.Chain, &out); err != nil {
		return z, err
	}
	return out, ctx.Err()
}
