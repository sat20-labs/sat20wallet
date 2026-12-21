//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"reflect"
	"slices"

	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// PlanProgress is available before the service can publish balances.
// The ETH head can be at or beyond the first unresolved mint block.
func (c *IndexClient) PlanProgress(ctx context.Context) (indexapi.PlanProgress, error) {
	var out, z indexapi.PlanProgress
	if c == nil || ctx == nil {
		return z, indexapi.ErrRequest
	}
	if err := c.call(ctx, indexapi.PlanProgressPath, nil, &out); err != nil {
		return z, err
	}
	if out.Instance != c.instance || out.HostQuery.Validate() != nil || out.Chain != uint32(envelope.Regtest) {
		return z, indexapi.ErrInstance
	}
	if out.Ready != (out.Reason == "") {
		return z, indexapi.ErrChanged
	}
	h := out.Observed
	if h == nil {
		if out.Ready || out.Reason == indexapi.PendingETHMint {
			return z, indexapi.ErrChanged
		}
		return out, ctx.Err()
	}
	for _, f := range []indexapi.Frontier{h.Native, h.Bitcoin, h.Ethereum} {
		if f.Height < 0 || f.Validate() != nil || f.Hash == indexapi.Hex([32]byte{}) {
			return z, indexapi.ErrChanged
		}
	}
	if !ethCarrierGenesis(h.ETHGenesis) || h.PendingMint > uint64(h.Ethereum.Height) ||
		(h.PendingMint == 0) != out.Ready || !out.Ready && out.Reason != indexapi.PendingETHMint {
		return z, indexapi.ErrChanged
	}
	return out, ctx.Err()
}

// The first response must match the instance manifest. Subsequent pages
// compare the complete heads, including genesis, with that response.
func (c *IndexClient) accountPlanView(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest, heads *accounteth.Heads) (indexapi.PlanViewPage, error) {
	if q.HostQuery != s.HostQuery || q.Head != s.Head || s.Instance != c.instance {
		return indexapi.PlanViewPage{}, indexapi.ErrChanged
	}
	p, err := c.readPlanView(ctx, q, heads)
	if err == nil && (p.Heads.Genesis != s.Rules.ETHGenesis || p.Heads.Ethereum.Height < s.Rules.ETHStart) {
		return indexapi.PlanViewPage{}, indexapi.ErrInstance
	}
	return p, err
}

func (c *IndexClient) readPlanView(ctx context.Context, q indexapi.PlanViewRequest, heads *accounteth.Heads) (indexapi.PlanViewPage, error) {
	var p indexapi.PlanViewPage
	if err := q.Validate(); err != nil {
		return p, err
	}
	if err := c.planPage(ctx, q, &p, heads != nil); err != nil {
		return indexapi.PlanViewPage{}, err
	}
	h := p.Heads
	history := q.Owner != "" && q.Limit > 0
	ethTrack := q.Track && q.TxID != ""
	nativePool := q.Track && q.NativeID != "" && p.Native == nil
	if q.Mints == nil && len(p.MintIDs) != 0 || q.Mints != nil && len(p.MintIDs) > q.Mints.Limit ||
		(p.BasketBurns != nil) != (q.BasketBurns != nil) || (p.Transfers != nil) != (q.Transfers != nil) || (p.Holders != nil) != (q.Holders != nil) ||
		(p.Origin != nil) != (q.Origin != nil) || (p.Cut != nil) != (q.Cut != nil) || (p.Funding != nil) != (q.Funding != nil) || (p.BTC != nil) != (q.BTCID != "") ||
		(p.NativePool != nil) != nativePool || (p.Native != nil) != (q.NativeID != "" && !nativePool) ||
		(p.Inventory != nil) != q.Inventory ||
		(p.Supply != nil) != (q.Supply != "") || (p.Inclusion != nil) != ethTrack ||
		(p.NativeFunds != nil) != (q.NativeFunds != nil) || (p.ETHFunds != nil) != (q.ETHFunds != nil) ||
		(p.Deposits != nil) != (q.Deposits != nil) ||
		!history && (len(p.History) != 0 || !q.ETHM && q.Baskets == nil && p.More) ||
		q.Baskets == nil && len(p.Baskets) != 0 ||
		q.Baskets != nil && (h != q.Baskets.Heads || len(p.Baskets) > q.Baskets.Limit || p.More && len(p.Baskets) == 0 || q.Baskets.Point != nil && (len(p.Baskets) != 1 || p.More || p.Baskets[0].Coin.Previous.ID != *q.Baskets.Point)) ||
		q.ETHM != (len(p.ETHM) != 0) || len(p.ETHM) > q.Limit ||
		history && (len(p.History) > q.Limit || p.More && len(p.History) == 0) ||
		q.After != nil && q.After.Heads != h ||
		(p.HostFees != nil) != q.FeeFacts || !reflect.DeepEqual(q, p.Request) || h.ReplayEpoch != q.ReplayEpoch || !ethCarrierGenesis(h.Genesis) ||
		h.Native.Hash == ([32]byte{}) || h.Ethereum.Hash == ([32]byte{}) || h.Ethereum.Height > chainindex.MaxHeight ||
		h.Bitcoin.Height != uint64(q.Head.Height) || indexapi.Hex(h.Bitcoin.Hash) != q.Head.Hash ||
		heads != nil && *heads != h || !ethTrack && (q.TxID != "") != (p.Event != nil) || len(p.Rows) != len(q.Tickers) ||
		len(p.Proofs) != len(p.Frames) || len(p.Frames) > q.Limit || (history || q.ETHM || q.Limit == 0) && (len(p.Frames) > 0 || len(p.Chains) > 0 || p.Base != (chainview.Point{})) {
		return indexapi.PlanViewPage{}, indexapi.ErrChanged
	}
	return p, nil
}

// Only the same pinned endpoint supplies confirmed native observations.
// Rebuild E locally in order, including empty blocks and falling T values.
func (c *IndexClient) planPrefix(ctx context.Context, s indexapi.AccountStatus, epoch string, _ int) (*chainview.History, error) {
	h, _, err := c.nativeFrames(ctx, s, epoch)
	return h, err
}

func (c *IndexClient) nativeFrames(ctx context.Context, s indexapi.AccountStatus, epoch string) (*chainview.History, accounteth.Heads, error) {
	return c.scanNativeFrames(ctx, s, epoch, nil)
}

// A visitor sees the same verified coinbase as the commitment reader.
// Discard all collected rows unless the scan reaches the pinned tip.
func (c *IndexClient) scanNativeFrames(ctx context.Context, s indexapi.AccountStatus, epoch string,
	visit func(chainview.Point, *wire.MsgTx) error) (*chainview.History, accounteth.Heads, error) {
	var heads accounteth.Heads
	var history *chainview.History
	q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: epoch, Limit: indexapi.MaxItems}
	var prefix *chainview.History
	if visit == nil && c.usingBalance() && s.HostQuery == c.pages.status.HostQuery && s.Head == c.pages.status.Head && epoch == c.pages.heads.ReplayEpoch {
		if h := c.pages.history; h != nil && h.Head() == c.pages.heads.Native {
			return h.Snapshot(), c.pages.heads, ctx.Err()
		}
		if scan := c.pages.scan; scan != nil && scan.prefix != nil {
			prefix = scan.prefix
			q.Offset = prefix.Head().Height - prefix.Parent().Height
		}
	}
	for {
		p, err := c.accountPlanView(ctx, s, q, nil)
		if err != nil {
			return nil, heads, err
		}
		if history == nil {
			if err := checkNativeBase(s, p); err != nil {
				return nil, heads, err
			}
			if prefix != nil {
				if len(p.Frames) == 0 {
					return nil, heads, indexapi.ErrChanged
				}
				if prefix.Parent() != p.Base || !slices.Equal(prefix.Chains(), p.Chains) {
					return nil, heads, indexapi.ErrInstance
				}
				if p.Frames[0].Parent != prefix.Head().Hash {
					// A different branch can be taller than the cached one.
					// Start at genesis and verify the replacement in full.
					prefix = nil
					q.Offset = 0
					continue
				}
				history = prefix.Snapshot()
			} else {
				history, err = chainview.NewHistory(p.Base, p.Chains)
				if err != nil {
					return nil, heads, err
				}
			}
			heads = p.Heads
		} else if heads != p.Heads || history.Parent() != p.Base || !slices.Equal(history.Chains(), p.Chains) {
			return nil, heads, indexapi.ErrChanged
		}
		// A large coinbase can end a page at the response byte budget.
		// Always require progress through the pinned native head.
		left := heads.Native.Height - history.Head().Height
		if uint64(len(p.Frames)) > left || left > 0 && len(p.Frames) == 0 {
			return nil, heads, indexapi.ErrChanged
		}
		for j, f := range p.Frames {
			coinbase, err := readNativeFrame(p.Chains, f, p.Proofs[j])
			if err != nil {
				return nil, heads, err
			}
			if err := history.Append(f); err != nil {
				return nil, heads, indexapi.ErrChanged
			}
			if visit != nil {
				if err := visit(f.Point, coinbase); err != nil {
					return nil, heads, err
				}
			}
		}
		if history.Head().Height == heads.Native.Height {
			if history.Head() != heads.Native {
				return nil, heads, indexapi.ErrChanged
			}
			if visit == nil && c.usingBalance() && c.pages.scan != nil {
				// Keep only a bounded two-chain header history in memory.
				const maxFrames = 16384
				if history.Head().Height-history.Parent().Height <= maxFrames {
					c.pages.history = history.Snapshot()
				}
			}
			return history, heads, nil
		}
		q.Offset = history.Head().Height - history.Parent().Height
	}
}

func (v nativeTView) planRequest() indexapi.PlanViewRequest {
	return indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch}
}

func (c *IndexClient) checkPlanView(ctx context.Context, n nativeTView) error {
	q := n.planRequest()
	q.Limit = 1
	_, err := c.readPlanView(ctx, q, &n.heads)
	if err != nil {
		return err
	}
	return ctx.Err()
}

func (c *IndexClient) planRead(ctx context.Context) (indexapi.AccountStatus, indexapi.PlanViewRequest, error) {
	var q indexapi.PlanViewRequest
	s, err := c.AccountStatus(ctx)
	if err != nil {
		return s, q, err
	}
	if !s.Rules.Enabled[accounteth.Chain] {
		return s, q, indexapi.ErrInstance
	}
	if c.usingBalance() {
		return s, c.pages.query(), ctx.Err()
	}
	pin, err := c.pinBTCPlan(ctx, s)
	if err != nil {
		return s, q, err
	}
	q = indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: pin.ExpectedView.ReplayEpoch}
	if c.pages != nil && c.pages.scan != nil {
		if err := c.pinBalance(ctx, s, q); err != nil {
			return s, q, err
		}
	}
	return s, q, nil
}
