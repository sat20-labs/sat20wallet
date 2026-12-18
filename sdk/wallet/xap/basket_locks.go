//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"math/big"
	"strings"
	"sync"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// The IndexClient pins one instance. Client copies made by WithNativeM
// share this in-memory book. It never stores an opening or a signed body.
type basketKey struct {
	chain uint32
	point envelope.OutPoint
}
type basketLocks struct {
	mu      sync.Mutex
	byPoint map[basketKey]*basketHold
}
type basketHold struct {
	book            *basketLocks
	keys            []basketKey
	signing, closed bool
	host            string
}

func (b *basketLocks) claim(chain uint32, points []envelope.OutPoint) (*basketHold, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := &basketHold{book: b}
	for _, point := range points {
		k := basketKey{chain, point}
		if b.byPoint[k] != nil {
			return nil, ErrSUTXOLocked
		}
		h.keys = append(h.keys, k)
	}
	for _, k := range h.keys {
		b.byPoint[k] = h
	}
	return h, nil
}

func (h *basketHold) begin(b *basketLocks) error {
	if h == nil || h.book != b {
		return indexapi.ErrInstance
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if h.closed || h.signing || h.host != "" {
		return ErrSUTXOLocked
	}
	h.signing = true
	return nil
}
func (h *basketHold) finish(host string) {
	h.book.mu.Lock()
	defer h.book.mu.Unlock()
	h.signing = false
	h.host = strings.TrimPrefix(host, "0x")
}
func (h *basketHold) removeLocked() {
	for _, k := range h.keys {
		if h.book.byPoint[k] == h {
			delete(h.book.byPoint, k)
		}
	}
	h.closed = true
}

func (h *basketHold) discard() bool {
	h.book.mu.Lock()
	defer h.book.mu.Unlock()
	if h.closed || h.signing || h.host != "" {
		return false
	}
	h.removeLocked()
	return true
}

// A signed but unobserved original might still be submitted. Never
// silently unlock it following a lost reply or an incomplete view.
// An explicit local release does not revoke a host signature.
func (c *IndexClient) ReleaseBasket(ctx context.Context, chain uint32, host string) error {
	host = strings.TrimPrefix(host, "0x")
	if c == nil || ctx == nil || !chainindex.ValidHash(host) || chain != uint32(envelope.Regtest) && chain != accounteth.Chain && chain != account.PlanNativeChain {
		return indexapi.ErrRequest
	}
	b := c.holds
	b.mu.Lock()
	var held *basketHold
	for k, h := range b.byPoint {
		if k.chain == chain && h.host == host {
			held = h
			break
		}
	}
	b.mu.Unlock()
	if held == nil {
		return indexapi.ErrNotFound
	}
	var state string
	if chain == account.PlanNativeChain {
		st, err := c.TrackNativeT(ctx, host)
		if err != nil {
			return err
		}
		state = st.State
	} else if chain == accounteth.Chain {
		st, err := c.ETHTransaction(ctx, host)
		if err != nil {
			return err
		}
		state = st.Host.State
	} else {
		st, err := c.BTCTransaction(ctx, host)
		if err != nil {
			return err
		}
		state = st.Host.State
	}
	if state == "pending" {
		return ErrSUTXOLocked
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if held.closed || held.host != host {
		return indexapi.ErrChanged
	}
	held.removeLocked()
	return nil
}

// Recheck signed reservations only for references still present in the
// current unspent view. A reorg can put a previously spent input back.
// Pending and unknown results stay locked. A confirmed ETH failure leaves
// the previous baskets available; a physical BTC spend never does.
func (c *IndexClient) reconcileBaskets(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, chain uint32, points []envelope.OutPoint) error {
	b := c.holds
	check := make(map[*basketHold]string)
	b.mu.Lock()
	for _, point := range points {
		if h := b.byPoint[basketKey{chain, point}]; h != nil && h.host != "" {
			check[h] = h.host
		}
	}
	b.mu.Unlock()
	for h, host := range check {
		if chain == account.PlanNativeChain {
			st, err := c.TrackNativeT(ctx, host)
			if err != nil {
				return err
			}
			if st.Heads != heads || st.State == "mined" {
				return indexapi.ErrChanged
			}
			continue
		}
		if chain == accounteth.Chain {
			st, _, err := c.ethTransaction(ctx, s, heads.ReplayEpoch, host, &heads)
			if err != nil {
				return err
			}
			if st.Host.State == "pending" || st.Host.State == "unknown" {
				continue
			}
			if st.Event != nil && st.Event.Result.Accepted() {
				return indexapi.ErrChanged
			}
		} else {
			st, _, err := c.btcTransaction(ctx, s, heads.ReplayEpoch, host, &heads)
			if err != nil {
				return err
			}
			if st.Host.State != "mined" {
				continue
			}
			if st.Host.Event != nil && st.Host.Event.Result.Accepted() {
				return indexapi.ErrChanged
			}
			// A rejected F directive does not spend virtual inputs.
			// Only release a hold after all its coins are still live F.
			for _, key := range h.keys {
				coin, err := c.basketCoin(ctx, s, key.point)
				if err != nil {
					return err
				}
				if !coin.ValidTier(true) || coin.SpentBy != "" {
					return indexapi.ErrChanged
				}
			}
		}
		b.mu.Lock()
		if !h.closed && h.host == host {
			h.removeLocked()
		}
		b.mu.Unlock()
	}
	return ctx.Err()
}

func (c *IndexClient) basketAvailability(ctx context.Context, s indexapi.AccountStatus, chain uint32, w *BasketWallet) error {
	points := make([]envelope.OutPoint, len(w.Outputs))
	for i, o := range w.Outputs {
		points[i] = o.Point
	}
	if err := c.reconcileBaskets(ctx, s, w.Heads, chain, points); err != nil {
		return err
	}
	w.Frozen = make(map[string]*big.Int)
	w.Available = make(map[string]*big.Int)
	for ticker, n := range w.Spendable {
		w.Available[ticker] = new(big.Int).Set(n)
	}
	height := w.Heads.Bitcoin.Height
	if chain == accounteth.Chain {
		height = w.Heads.Ethereum.Height
	} else if chain == account.PlanNativeChain {
		height = w.Heads.Native.Height + 1
	}
	b := c.holds
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, o := range w.Outputs {
		h := b.byPoint[basketKey{chain, o.Point}]
		if h == nil || o.MatureAt > height {
			continue
		}
		w.Outputs[i].Frozen = true
		w.Outputs[i].PendingTxID = h.host
		for _, entry := range o.Assets {
			name := entry.Name.Ticker
			if w.Frozen[name] == nil {
				w.Frozen[name] = new(big.Int)
			}
			w.Frozen[name].Add(w.Frozen[name], entry.Amount)
			w.Available[name].Sub(w.Available[name], entry.Amount)
		}
	}
	return ctx.Err()
}
