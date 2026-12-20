//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"strings"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/envelope"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

// ExternalPosition separates the current canonical block facts from the
// native observation. Covered is the strict H < E condition alone. Seen
// compares heights and cannot attest to a transaction on a former branch.
type ExternalPosition struct {
	indexapi.CutFacts
	Chain             uint32
	Native            chainview.Point
	Heads             accounteth.Heads
	Bitcoin, Ethereum chainview.Window
	Seen, Covered     bool
}

// ExternalPosition uses one account replay for the external source, its
// gross fees and both possible destination windows. A live fee frontier
// must never replace the observed height of the selected native block.
func (c *IndexClient) ExternalPosition(ctx context.Context, cut indexapi.ExternalCut) (ExternalPosition, error) {
	var z ExternalPosition
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	return c.externalPosition(ctx, s, q, cut, nil)
}

func (c *IndexClient) externalPosition(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest, cut indexapi.ExternalCut, pin *accounteth.Heads) (ExternalPosition, error) {
	var z ExternalPosition
	q.Cut = &cut
	page, err := c.accountPlanView(ctx, s, q, pin)
	if err != nil {
		return z, err
	}
	f, h := page.Cut, cut.Block.Height
	tip := page.Heads.Bitcoin
	if cut.Chain == accounteth.Chain {
		tip = page.Heads.Ethereum
		if f.Start == 0 || f.Start != s.Rules.ETHStart {
			return z, indexapi.ErrChanged
		}
	} else if f.Start != s.StartHeight || s.Fees == nil || f.Collected == nil ||
		f.Collected.Cmp(s.Fees) > 0 || h == tip.Height && f.Collected.Cmp(s.Fees) != 0 {
		return z, indexapi.ErrChanged
	}
	pool, err := indexapi.ParseID(f.PoolOwner)
	if err != nil || pool == ([32]byte{}) || f.Withdrawn == nil || f.Withdrawn.Sign() < 0 ||
		(f.PaidThrough == nil) != (f.Withdrawn.Sign() == 0) || f.PaidThrough != nil &&
		(!chainindex.ValidHash(f.PaidThrough.Hash) || f.PaidThrough.Height < f.Start || f.PaidThrough.Height > tip.Height) {
		return z, indexapi.ErrChanged
	}
	if f.Block.Height != h || h < f.Start || h > tip.Height || !chainindex.ValidHash(f.Block.Hash) ||
		cut.Block.Hash != "" && f.Block.Hash != cut.Block.Hash || h == tip.Height && f.Block.Hash != indexapi.Hex(tip.Hash) ||
		f.Collected == nil || f.BlockFees == nil || f.BlockFees.Sign() < 0 || f.Collected.Cmp(f.BlockFees) < 0 ||
		h == f.Start && f.Collected.Cmp(f.BlockFees) != 0 {
		return z, indexapi.ErrChanged
	}
	fees, err := c.FeeRange(ctx, indexapi.FeeRangeRequest{Query: indexapi.Query{Scope: indexapi.Live},
		Chain: cut.Chain, From: h, To: h})
	if err != nil {
		return z, err
	}
	if !matchesFeeView(fees, s, page.Heads) || fees.Total != f.BlockFees.String() {
		return z, indexapi.ErrChanged
	}
	hist, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return z, err
	}
	if heads != page.Heads {
		return z, indexapi.ErrChanged
	}
	btc, err := hist.At(s.Chain, cut.Native)
	if err != nil {
		return z, indexapi.ErrChanged
	}
	eth, err := hist.At(accounteth.Chain, cut.Native)
	if err != nil {
		return z, indexapi.ErrChanged
	}
	source := btc
	if cut.Chain == accounteth.Chain {
		source = eth
	}
	if source.Mature(h) != f.Mature {
		return z, indexapi.ErrChanged
	}
	return ExternalPosition{CutFacts: *f, Chain: cut.Chain, Native: cut.Native, Heads: heads,
		Bitcoin: btc, Ethereum: eth, Seen: h <= source.Tip(), Covered: source.Covers(h)}, nil
}

// ExternalEvent links a canonical account action to an exact native
// observation. Confirmations includes the host block. Successors excludes
// it and uses only T at Native. Maturity alone creates no entitlement.
type ExternalEvent struct {
	ExternalPosition
	TxID, HostState, Invalid  string
	Position                  uint32
	Operation                 envelope.Operation
	Result                    account.Result
	Confirmations, Successors uint64
}

// ExternalEvent reads an indexed event, including a paid rejection. Look
// up host-only transactions and pending bytes with BTC/ETHTransaction.
func (c *IndexClient) ExternalEvent(ctx context.Context, chain uint32, txid string, native chainview.Point) (ExternalEvent, error) {
	var z ExternalEvent
	if chain == accounteth.Chain {
		txid = strings.TrimPrefix(txid, "0x")
	}
	if !chainindex.ValidHash(txid) || native.Height == 0 || native.Hash == ([32]byte{}) {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	out := ExternalEvent{TxID: txid}
	var pin accounteth.Heads
	var block indexapi.TransactionBlock
	var live uint64
	switch chain {
	case s.Chain:
		btc, _, err := c.btcTransaction(ctx, s, q.ReplayEpoch, txid, nil)
		if err != nil {
			return z, err
		}
		if btc.Host.State == "pending" {
			return z, indexapi.ErrNotReady
		}
		e := btc.Host.Event
		if e == nil || btc.Host.Block == nil {
			return z, indexapi.ErrNotFound
		}
		out.HostState = btc.Host.State
		pin, block, live = btc.Heads, *btc.Host.Block, btc.Heads.Bitcoin.Height
		out.Position, out.Operation, out.Result = e.Position, e.Operation, e.Result
	case accounteth.Chain:
		eth, _, err := c.ethTransaction(ctx, s, q.ReplayEpoch, txid, nil)
		if err != nil {
			return z, err
		}
		if eth.Host.State == "pending" {
			return z, indexapi.ErrNotReady
		}
		e := eth.Event
		if e == nil || eth.Host.Block == nil {
			return z, indexapi.ErrNotFound
		}
		out.HostState, out.Invalid = eth.Host.State, e.Invalid
		pin, block, live = eth.Heads, *eth.Host.Block, eth.Heads.Ethereum.Height
		out.Position, out.Operation, out.Result = e.Position, e.Operation, e.Result
	default:
		return z, indexapi.ErrUnsupported
	}
	cut := indexapi.ExternalCut{Chain: chain, Native: native, Block: block}
	pos, err := c.externalPosition(ctx, s, q, cut, &pin)
	if err != nil {
		return z, err
	}
	out.ExternalPosition = pos
	out.Confirmations = live - block.Height + 1
	source := pos.Bitcoin
	if chain == accounteth.Chain {
		source = pos.Ethereum
	}
	if pos.Seen {
		out.Successors = source.Tip() - block.Height
	}
	return out, ctx.Err()
}
