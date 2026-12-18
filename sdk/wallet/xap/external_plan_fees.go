//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

// ObservedFees splits current gross collections at the selected native
// observation. Through is nil until at least the activation block is mature.
// Mature and Pending exclude prior payments through Native. Collected
// retains the entire verified gross from the current canonical branch.
type ObservedFees struct {
	Chain                      uint32
	Native                     chainview.Point
	Heads                      accounteth.Heads
	Start, Tip                 uint64
	Through                    *indexapi.TransactionBlock
	PoolOwner                  string
	PaidThrough                *indexapi.TransactionBlock
	Withdrawn                  *big.Int
	Collected, Mature, Pending *big.Int
}

// FeePoolAt uses T at Native, even when the host has since advanced or T
// has fallen below an earlier observation. E governs credits, not fee depth.
func (c *IndexClient) FeePoolAt(ctx context.Context, chain uint32, native chainview.Point) (ObservedFees, error) {
	var z ObservedFees
	if native.Height == 0 || native.Hash == ([32]byte{}) {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	if chain != s.Chain && chain != accounteth.Chain {
		return z, indexapi.ErrUnsupported
	}
	gas, heads, err := c.accountSupply(ctx, s, q, "gas")
	if err != nil {
		return z, err
	}
	head, totals := heads.Bitcoin, gas.Bitcoin
	if chain == accounteth.Chain {
		head, totals = heads.Ethereum, gas.Ethereum
	}
	cut := indexapi.ExternalCut{Chain: chain, Native: native,
		Block: indexapi.TransactionBlock{Height: head.Height, Hash: indexapi.Hex(head.Hash)}}
	end, err := c.externalPosition(ctx, s, q, cut, &heads)
	if err != nil {
		return z, err
	}
	if totals.CollectedFees().Cmp(end.Collected) != 0 || end.Withdrawn.Cmp(totals.Withdrawn) > 0 ||
		native == heads.Native && end.Withdrawn.Cmp(totals.Withdrawn) != 0 {
		return z, indexapi.ErrChanged
	}
	source := end.Bitcoin
	if chain == accounteth.Chain {
		source = end.Ethereum
	}
	out := ObservedFees{Chain: chain, Native: native, Heads: heads, Start: end.Start,
		Tip: source.Tip(), Collected: end.Collected, Mature: new(big.Int), PoolOwner: end.PoolOwner, PaidThrough: end.PaidThrough, Withdrawn: end.Withdrawn}
	if end.PaidThrough != nil {
		cut.Block = *end.PaidThrough
		paid, err := c.externalPosition(ctx, s, q, cut, &heads)
		if err != nil {
			return z, err
		}
		if paid.Collected.Cmp(out.Withdrawn) != 0 || paid.PoolOwner != out.PoolOwner {
			return z, indexapi.ErrChanged
		}
	}
	if source.Mature(end.Start) {
		depth, err := chainview.Depth(byte(chain >> 8))
		if err != nil {
			return z, err
		}
		h := source.Tip() - depth
		if h > head.Height {
			return z, indexapi.ErrNotReady
		}
		front := end
		if h != head.Height {
			cut.Block = indexapi.TransactionBlock{Height: h}
			front, err = c.externalPosition(ctx, s, q, cut, &heads)
			if err != nil {
				return z, err
			}
		}
		if !front.Mature || front.Start != end.Start || front.Bitcoin != end.Bitcoin || front.Ethereum != end.Ethereum {
			return z, indexapi.ErrChanged
		}
		out.Through = &front.Block
		out.Mature.Set(front.Collected)
	}
	out.Mature.Sub(out.Mature, out.Withdrawn)
	if out.Mature.Sign() < 0 {
		out.Mature.SetInt64(0)
	}
	out.Pending = new(big.Int).Sub(out.Collected, out.Withdrawn)
	out.Pending.Sub(out.Pending, out.Mature)
	cmp := out.Mature.Cmp(totals.MatureFees)
	if out.Pending.Sign() < 0 || native == heads.Native && (out.Tip <= head.Height && cmp > 0 || out.Tip >= head.Height && cmp < 0) {
		return z, indexapi.ErrChanged
	}
	return out, ctx.Err()
}

// MatureFees covers From through Cut.Block, inclusive. Total is a gross
// collection in GAS base units. Even a zero interval has a definite cutoff.
type MatureFees struct {
	Heads accounteth.Heads
	Cut   indexapi.ExternalCut
	From  uint64
	Total *big.Int
}

func matchesFeeView(r indexapi.FeeRange, s indexapi.AccountStatus, heads accounteth.Heads) bool {
	btc, ok := r.View.Tip(s.Chain)
	src, found := r.View.Tip(r.Chain)
	want := heads.Bitcoin
	if r.Chain == accounteth.Chain {
		want = heads.Ethereum
	}
	return ok && btc == s.Head && found && src.Height == int64(want.Height) &&
		src.Hash == indexapi.Hex(want.Hash) && r.View.ReplayEpoch == heads.ReplayEpoch
}

// MatureFeeRange audits the canonical blocks after a supplied boundary,
// or from activation if after is nil. Both boundaries require block hashes.
// It does not establish withdrawal progress or authorize a payout.
func (c *IndexClient) MatureFeeRange(ctx context.Context, cut indexapi.ExternalCut, after *indexapi.TransactionBlock) (MatureFees, error) {
	var z MatureFees
	if !chainindex.ValidHash(cut.Block.Hash) || after != nil &&
		(!chainindex.ValidHash(after.Hash) || after.Height >= cut.Block.Height) {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	end, err := c.externalPosition(ctx, s, q, cut, nil)
	if err != nil {
		return z, err
	}
	if !end.Mature {
		return z, indexapi.ErrNotReady
	}
	out := MatureFees{Heads: end.Heads, Cut: cut, From: end.Start, Total: new(big.Int).Set(end.Collected)}
	if after != nil {
		prev := cut
		prev.Block = *after
		start, err := c.externalPosition(ctx, s, q, prev, &end.Heads)
		if err != nil {
			return z, err
		}
		if !start.Mature || start.Start != end.Start || start.Bitcoin != end.Bitcoin || start.Ethereum != end.Ethereum {
			return z, indexapi.ErrChanged
		}
		out.From = start.Block.Height + 1
		out.Total.Sub(out.Total, start.Collected)
	}
	// FeeRange splits at the live frontier. Only its gross amounts apply
	// here, since the selected native block determines maturity.
	batch := indexapi.FeeRangeRequest{Query: indexapi.Query{Scope: indexapi.Live}, Chain: cut.Chain}
	sum := new(big.Int)
	for batch.From = out.From; batch.From <= cut.Block.Height; batch.From = batch.To + 1 {
		batch.To = min(cut.Block.Height, batch.From+indexapi.MaxItems-1)
		r, err := c.FeeRange(ctx, batch)
		if err != nil {
			return z, err
		}
		if batch.ExpectedView == nil {
			if !matchesFeeView(r, s, end.Heads) {
				return z, indexapi.ErrChanged
			}
			batch.ExpectedView = &r.View
		}
		n, ok := new(big.Int).SetString(r.Total, 10)
		if !ok {
			return z, indexapi.ErrChanged
		}
		sum.Add(sum, n)
	}
	if sum.Cmp(out.Total) != 0 {
		return z, indexapi.ErrChanged
	}
	// The fee endpoint on its own cannot detect a native-only advance.
	q.Cut = &cut
	last, err := c.readPlanView(ctx, q, &end.Heads)
	if err != nil {
		return z, err
	}
	if !last.Cut.Mature || last.Cut.Block != cut.Block || last.Cut.Start != end.Start ||
		last.Cut.Collected == nil || last.Cut.Collected.Cmp(end.Collected) != 0 {
		return z, indexapi.ErrChanged
	}
	return out, ctx.Err()
}
