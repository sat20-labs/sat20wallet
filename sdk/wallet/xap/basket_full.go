//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (w *HostWallet) AccountFRecipient(btc envelope.Context) (PersonalRecipient, error) {
	if w == nil || nilWallet(w.backend) {
		return PersonalRecipient{}, indexapi.ErrRequest
	}
	k, err := btcMKeys(w, btc)
	if err != nil {
		return PersonalRecipient{}, err
	}
	defer k.Clear()
	return k.Recipient()
}

// Every scanned coin is checked against its signed creator and the
// complete original output ordinal, even if it belongs to someone else.
func (c *IndexClient) openAccountF(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, v txcore.View, coin account.BasketCoin, view, owner [32]byte) (txcore.FullNativeOpening, error) {
	return c.openFOriginal(ctx, s, heads, v, coin, view, owner, "")
}

// Live selection requires an unspent coin. Historical recovery must
// name the exact confirmed spender before comparing creation fields.
func (c *IndexClient) openFOriginal(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, v txcore.View, coin account.BasketCoin, view, owner [32]byte, spentBy string) (txcore.FullNativeOpening, error) {
	var z txcore.FullNativeOpening
	p := coin.Previous
	if !coin.ValidTier(true) || coin.SpentBy != spentBy || coin.Height >= v.Height || coin.MatureAt < coin.Height || p.Context.Universe != v.Context.Universe || p.Output.SpendChain != v.Context.Chain {
		return z, indexapi.ErrChanged
	}
	if p.Context != v.Context {
		return c.openRemoteF(ctx, s, heads, v, coin, view, owner)
	}
	coin.SpentBy = "" // Local copy, as recorded at creation.
	fact, err := c.confirmedAction(ctx, s, heads, v.Context.Chain, coin.Origin)
	if err != nil {
		return z, err
	}
	tx, r, id := fact.tx, fact.result, p.ID.Hash
	if tx.Confidential != nil {
		original := tx
		part, e, ok := cCoinPart(tx, r, coin, s.Rules.GasTxID)
		if !ok || tx.Context != v.Context || !e.Transfer.FChange && (!e.Transfer.ToF || e.Transfer.Destination != 0) ||
			e.DeployID != v.NativeDeployments[part.Ticker].HostTxID {
			return z, indexapi.ErrChanged
		}
		tx = &part
		// The C denomination is public in this signed transaction. Look up
		// the same deployment for every scan, including non-recipients.
		row, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Ticker: tx.Ticker})
		if err != nil {
			return z, err
		}
		if row.Asset == nil || row.Asset.TxID != e.DeployID {
			return z, indexapi.ErrChanged
		}
		var domain [32]byte
		if tx.Context.Chain == accounteth.Chain {
			domain, err = accounteth.HistoryDomain(s.Instance, heads.Genesis)
		} else {
			domain, err = indexapi.ParseID(s.Instance)
		}
		if err != nil {
			return z, err
		}
		// A return is bound to the actual spent point. The opening of
		// the old coin and its creator's history are not needed.
		var prior *account.BasketCoin
		if in := tx.Confidential.Input; in != nil {
			if tx.Context.Chain == accounteth.Chain {
				q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: heads.ReplayEpoch}
				record, err := c.ethCSource(ctx, ethBasketSession{read: q, heads: heads}, in.Point)
				if err != nil {
					return z, err
				}
				prior = &record.Coin
			} else {
				spent, err := c.basketCoin(ctx, s, in.Point)
				if err != nil {
					return z, err
				}
				prior = &spent
			}
			if prior.SpentBy != tx.TxID {
				return z, indexapi.ErrChanged
			}
		}
		st, err := tx.CStatement(domain, s.Rules.ETHGenesis, *row.Asset, e.Before, prior)
		if err != nil {
			return z, err
		}
		want, err := original.CPrivateAt(p.Num, st)
		if err != nil || !reflect.DeepEqual(want, coin) {
			return z, indexapi.ErrChanged
		}
		opened, err := st.OpenBasketF(v, e.Transfer.Receipt, view, owner)
		if err != nil {
			return z, err
		}
		if len(original.CMore) != 0 && !e.Transfer.FChange {
			opened.Index = p.Num
		}
		if opened.Index != p.Num || opened.Rho != p.Full.Rho {
			return z, indexapi.ErrChanged
		}
		return opened, nil
	}
	if tx.Basket == nil || tx.Basket.InvalidRoute || !r.Accepted() || !r.MatchesBasketCredits(*tx) || tx.Context != v.Context || !validBasketDue(*tx, coin.MatureAt) {
		return z, indexapi.ErrChanged
	}
	if v.Context == s.Rules.Bitcoin {
		if tx.Basket.FullID != id.String() {
			return z, indexapi.ErrChanged
		}
	} else if v.Context.Chain == accounteth.Chain {
		base, err := accounteth.BasketResultID(*tx, r, s.MaxActionBytes)
		if err != nil || base != id {
			return z, indexapi.ErrChanged
		}
	} else {
		return z, indexapi.ErrUnsupported
	}
	if tx.Operation == envelope.Mint {
		a := r.Registration
		if a == nil || !validAccountAmount(a.Issued) || !validAccountAmount(tx.MintAmount) || a.Issued.Cmp(tx.MintAmount) < 0 || a.TxID != v.NativeDeployments[tx.Ticker].HostTxID {
			return z, indexapi.ErrChanged
		}
		prior := *a
		prior.Issued = new(big.Int).Sub(a.Issued, tx.MintAmount)
		var history *chainview.History
		if tx.Context.Chain == accounteth.Chain {
			var actual accounteth.Heads
			history, actual, err = c.nativeFrames(ctx, s, heads.ReplayEpoch)
			if err != nil {
				return z, err
			}
			if actual != heads {
				return z, indexapi.ErrChanged
			}
		}
		if !r.MatchesMint(*tx, s.Rules, prior, history) {
			return z, indexapi.ErrChanged
		}
	}
	expected, err := tx.FullCoin(id, p.Num, s.MaxActionBytes)
	if err != nil || !reflect.DeepEqual(expected, coin) {
		return z, indexapi.ErrChanged
	}
	// C increments and remote receipts have recovery groups, but only
	// local M and F receipts create spendable outputs.
	local := 0
	for i, out := range tx.Basket.Move.Body.Outputs[:p.Num] {
		if tx.Basket.Move.Burn && i == 0 {
			continue
		}
		if out.SpendChain == v.Context.Chain && (out.Tier == txcore.TierAssetHidden || out.Tier == txcore.TierFullyHidden) {
			local++
		}
	}
	if local >= len(r.Created) || !reflect.DeepEqual(r.Created[local], coin) {
		return z, indexapi.ErrChanged
	}
	return tx.Basket.Move.Body.OpenAccountF(v, p.Num, s.MaxActionBytes, view, owner)
}

// A foreign creation uses the original recovery group and context.
// Reconstruct H:n, registration and the current unspent P:n first.
func (c *IndexClient) openRemoteF(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, v txcore.View, coin account.BasketCoin, view, owner [32]byte) (txcore.FullNativeOpening, error) {
	var z txcore.FullNativeOpening
	p := coin.Previous
	var body txcore.TieredTransfer
	var fromC *txcore.NativeCSource
	var actual *account.BasketCoin
	switch p.Context.Chain {
	case account.PlanNativeChain:
		native, err := c.nativeTView(ctx)
		if err != nil {
			return z, err
		}
		if native.heads != heads || native.status.HostQuery != s.HostQuery || c.semi.Full() == nil {
			return z, indexapi.ErrChanged
		}
		r, err := c.nativeTTransaction(ctx, native, coin.Origin)
		if err != nil {
			return z, err
		}
		coin.SpentBy = "" // The native departure predates any external spend.
		if r.departure == nil || !reflect.DeepEqual(*r.departure, coin) || len(r.fields) == 0 || len(r.fields) != len(r.Outputs) || r.fields[0].Index != 0 || r.GasFee == nil || r.GasFee.Sign() != 0 {
			return z, indexapi.ErrChanged
		}
		v.Context = p.Context
		if r.joint != nil {
			return r.joint.OpenAccountF(v, 0, c.semi.Verifiers().Budget().Bytes, view, owner)
		}
		return txcore.OpenDevNativeFToFReceived(v, r.fields[0], c.semi.Verifiers().Budget().Bytes, view, owner)
	case accounteth.Chain:
		src, err := c.TrackETHExport(ctx, coin.Origin, p.Num)
		if err != nil {
			return z, err
		}
		if src.Heads != heads || !src.Delivered() {
			return z, indexapi.ErrChanged
		}
		body, actual, fromC = src.Body, src.Basket, src.FOutputs[p.Num]
	case s.Chain:
		src, err := c.TrackBTCExport(ctx, coin.Origin, p.Num)
		if err != nil {
			return z, err
		}
		if src.Heads != heads || !src.Delivered() {
			return z, indexapi.ErrChanged
		}
		body, actual, fromC = src.Body, src.Basket, src.FOutputs[p.Num]
	default:
		return z, indexapi.ErrChanged
	}
	if actual == nil || !reflect.DeepEqual(*actual, coin) || body.Context != p.Context {
		return z, indexapi.ErrChanged
	}
	if fromC != nil {
		st := fromC.Statement
		if fromC.Ordinal != p.Num || st.FullChain != v.Context.Chain || st.Context != p.Context ||
			v.NativeDeployments[fromC.Ticker].HostTxID != hex.EncodeToString(st.Deployment[:]) {
			return z, indexapi.ErrChanged
		}
		opened, err := st.OpenF(fromC.Receipt, view, owner)
		if err != nil {
			return z, err
		}
		if opened.Rho != p.Full.Rho {
			return z, indexapi.ErrChanged
		}
		opened.Index = fromC.Ordinal
		return opened, nil
	}
	v.Context = body.Context
	return body.OpenAccountF(v, p.Num, s.MaxActionBytes, view, owner)
}

func (c *IndexClient) RestoreAccountF(ctx context.Context, w *HostWallet, chain uint32, limit int) (BasketWallet, error) {
	var z BasketWallet
	if w == nil || nilWallet(w.backend) {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	k, err := btcMKeys(w, s.Rules.Bitcoin)
	if err != nil {
		return z, err
	}
	defer k.Clear()
	to, err := k.Recipient()
	if err != nil {
		return z, err
	}
	return c.scanAccountF(ctx, s, q, chain, limit, k.ViewSecret, to.Owner)
}

// ViewAccountF deliberately accepts no spend capability. Both hosts
// read identical pages for all recipients, then decrypt on this device.
func (c *IndexClient) ViewAccountF(ctx context.Context, chain uint32, limit int, view, owner [32]byte) (BasketWallet, error) {
	s, q, err := c.planRead(ctx)
	if err != nil {
		return BasketWallet{}, err
	}
	return c.scanAccountF(ctx, s, q, chain, limit, view, owner)
}

func (c *IndexClient) scanAccountF(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest, chain uint32, limit int, view, owner [32]byte) (BasketWallet, error) {
	var z BasketWallet
	defer clear(view[:])
	if limit < 1 || limit > indexapi.MaxItems || view == ([32]byte{}) || owner == ([32]byte{}) || chain != s.Rules.Bitcoin.Chain && chain != accounteth.Chain {
		return z, indexapi.ErrRequest
	}
	if s.Rules.BasketKey == "" {
		return z, indexapi.ErrUnsupported
	}
	q.Limit = 1
	tip, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return z, err
	}
	h := tip.Heads
	height := h.Bitcoin.Height
	if chain == accounteth.Chain {
		height = h.Ethereum.Height
	}
	host := envelope.Context{Universe: s.Rules.Bitcoin.Universe, Chain: chain}
	_, v, err := c.basketRegistry(ctx, s, h, host, height+1)
	if err != nil {
		return z, err
	}
	out := BasketWallet{Heads: h, Spendable: make(map[string]*big.Int), Immature: make(map[string]*big.Int)}
	btc := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Limit: limit}
	btc.Full, btc.Unspent = true, true
	eth := q
	eth.Limit = 0
	eth.Baskets = &indexapi.ETHBasketQuery{Heads: h, Full: true, Limit: limit}
	var last []byte
	for {
		var rows []account.BasketCoin
		var more bool
		if chain == accounteth.Chain {
			page, err := c.readPlanView(ctx, eth, &h)
			if err != nil {
				return z, err
			}
			for _, row := range page.Baskets {
				if row.Origin != row.Coin.Origin {
					return z, indexapi.ErrChanged
				}
				rows = append(rows, row.Coin)
			}
			eth.Baskets.Offset += uint64(len(rows))
			more = page.More
		} else {
			page, err := c.AccountRead(ctx, indexapi.AccountBalancePath, btc)
			if err != nil {
				return z, err
			}
			rows, btc.After, more = page.Baskets, page.Next, page.Next != ""
		}
		if len(rows) == 0 && (more || out.Pages > 0) {
			return z, indexapi.ErrChanged
		}
		out.Pages++
		for _, coin := range rows {
			key := envelope.AppendOutPoint(nil, coin.Previous.ID)
			if bytes.Compare(last, key) >= 0 {
				return z, indexapi.ErrChanged
			}
			last = key
			opened, err := c.openAccountF(ctx, s, h, v, coin, view, owner)
			if errors.Is(err, txcore.ErrNotRecipient) {
				continue
			}
			if err != nil {
				return z, err
			}
			clear(opened.Seed[:])
			out.add(coin, fullEntries(opened), height)
		}
		if !more {
			break
		}
	}
	if err = c.basketAvailability(ctx, s, chain, &out); err != nil {
		return z, err
	}
	if _, err = c.readPlanView(ctx, q, &h); err != nil {
		return z, err
	}
	return out, ctx.Err()
}

func fullEntries(o txcore.FullNativeOpening) txcore.SemiOpening {
	row := txcore.SemiOpening{Index: o.Index}
	for _, a := range o.Assets {
		row.Assets = append(row.Assets, txcore.SemiEntry{Name: a.Name, Amount: a.Amount})
	}
	return row
}
