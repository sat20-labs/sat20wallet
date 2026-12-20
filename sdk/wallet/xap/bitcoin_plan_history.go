//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"encoding/hex"
	"reflect"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

func (c *IndexClient) planAddressRows(ctx context.Context, s indexapi.AccountStatus, owner string) ([]indexapi.AccountEvent, error) {
	q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: owner, Limit: indexapi.MaxItems}
	var out []indexapi.AccountEvent
	var last indexapi.AccountEvent
	for {
		page, err := c.AccountRead(ctx, indexapi.AccountHistoryPath, q)
		if err != nil {
			return nil, err
		}
		for _, e := range page.Events {
			h := e.Block.Height
			if uint64(h) < s.StartHeight || last.TxID != "" && (h < last.Block.Height ||
				h == last.Block.Height && (last.Block != e.Block || e.Position <= last.Position)) {
				return nil, indexapi.ErrChanged
			}
			last = e
			if e.Result.Private != nil {
				out = append(out, e)
			}
		}
		if page.Next == "" {
			return out, nil
		}
		if len(page.Events) == 0 {
			return nil, indexapi.ErrRequest
		}
		q.After = page.Next
	}
}

// The address feed must account for every local event, including fee-only
// sponsorship of other accounts. Never fill an omitted local row with a
// copy from global history.
func matchPlanAddress(owner string, local []indexapi.AccountEvent, rows []indexapi.AccountEvent) ([]indexapi.AccountEvent, error) {
	for _, e := range rows {
		if e.Result.Private == nil {
			return nil, errPlanRows
		}
		i := e.Result.Private.Statement.Intent
		if i.From != owner && i.To != owner && e.FeePayer != owner && e.Result.Private.State(owner) == nil {
			continue
		}
		if len(local) == 0 || !reflect.DeepEqual(local[0], e) {
			return nil, errPlanRows
		}
		local = local[1:]
	}
	return local, nil
}

// Check the host authorizations and invoice using the same interpretation
// as the original signed submission. The pinned Indexer supplies block
// membership and the ordered historical previous outputs.
func checkPlanOriginal(s indexapi.AccountStatus, e indexapi.AccountEvent, original indexapi.PlanOriginal) error {
	fact, err := original.ResolveBTC(s, e)
	if err != nil || e.Result.Private == nil {
		return errPlanRows
	}
	st := e.Result.Private.Statement
	if fact.Private == nil || fact.Private.InvalidRecipient ||
		fact.Context != st.Context || st.FeePayer != e.FeePayer ||
		st.Fee == nil || fact.GasFee.Cmp(st.Fee) != 0 ||
		!reflect.DeepEqual(fact.Private, &st.Intent) {
		return errPlanRows
	}
	if fact.Private.Mode.IsMint() && !checkMintOriginal(s, e, fact) {
		return errPlanRows
	}
	return nil
}

// Keep only the current block across page boundaries. Header, event total,
// positions and the parent link must agree before a block can reach visit.
func (c *IndexClient) walkBTCPlan(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanRead,
	visit func(indexapi.PlanBlock) error) error {
	q.HostQuery, q.Head = s.HostQuery, s.Head
	if q.Offset != 0 || q.Validate() != nil {
		return indexapi.ErrRequest
	}
	var previous string
	var partial indexapi.PlanBlock
	for q.Height <= uint64(s.Head.Height) {
		page, next, err := c.client.PlanHistory(ctx, q)
		if err != nil {
			return err
		}
		for _, block := range page.Blocks {
			if previous != "" && block.Parent != previous {
				return indexapi.ErrChanged
			}
			if q.WithOriginals {
				for j, original := range block.Originals {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := checkPlanOriginal(s, block.Events[j], original); err != nil {
						return err
					}
				}
			}
			if partial.RowCount() != 0 {
				if block.Point != partial.Point || block.Parent != partial.Parent || block.Ref != partial.Ref ||
					block.Total != partial.Total || partial.RowCount() != int(q.Offset) || block.RowCount() == 0 ||
					len(partial.Events) > 0 && block.Events[0].Position <= partial.Events[len(partial.Events)-1].Position {
					return indexapi.ErrChanged
				}
				block.Events = append(partial.Events, block.Events...)
				block.Originals = append(partial.Originals, block.Originals...)
				block.Markers = append(partial.Markers, block.Markers...)
				partial = indexapi.PlanBlock{}
			}
			if uint32(block.RowCount()) < block.Total {
				partial = block
				continue
			}
			if err := visit(block); err != nil {
				return err
			}
			previous = block.Point.Hash
		}
		q = next
	}
	if previous != s.Head.Hash || partial.RowCount() != 0 {
		return indexapi.ErrChanged
	}
	return ctx.Err()
}

func (c *IndexClient) restoreBTCM(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem,
	s indexapi.AccountStatus, k *PersonalKeys) (*BTCMAccount, error) {
	return c.restorePlanHistory(ctx, w, sys, s, k, btcPlanConfirmed, btcPlanTarget{})
}

// An empty selector uses the newest reusable reference. The two public
// alternatives below select by a known root or by an exact block identity.
type btcPlanTarget struct {
	ref   string
	block indexapi.TransactionBlock
}

// RestoreBTCMAt selects a previously certified reference for proving. As
// with RestoreBTCM, balances and debits are recovered through the live head.
// The chosen reference never appears in a query to the Indexer.
func (c *IndexClient) RestoreBTCMAt(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, ref string) (*BTCMAccount, error) {
	if id, err := indexapi.ParseID(ref); err != nil || id == ([32]byte{}) {
		return nil, indexapi.ErrRequest
	}
	return c.readPlanAccount(ctx, w, sys, btcPlanConfirmed, btcPlanTarget{ref: ref})
}

// RestoreBTCMBlock reconstructs a reference even when the BTC block
// contained no M activity. Never fall back to another block at that height.
// Selection is local and does not change the history or marker requests.
func (c *IndexClient) RestoreBTCMBlock(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem,
	block indexapi.TransactionBlock) (*BTCMAccount, error) {
	if id, err := indexapi.ParseID(block.Hash); err != nil || id == ([32]byte{}) {
		return nil, indexapi.ErrRequest
	}
	return c.readPlanAccount(ctx, w, sys, btcPlanConfirmed, btcPlanTarget{block: block})
}

func (c *IndexClient) readPlanAccount(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem,
	confirmed int, target btcPlanTarget) (*BTCMAccount, error) {
	s, k, err := c.btcMReader(ctx, w)
	if err != nil {
		return nil, err
	}
	defer k.Clear()
	return c.restorePlanHistory(ctx, w, sys, s, k, confirmed, target)
}

type btcPlanRead struct {
	owner     string
	confirmed int
	target    btcPlanTarget
	report    *BTCMStatement
	pick      *btcMSelection
}

func (c *IndexClient) restorePlanHistory(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem,
	s indexapi.AccountStatus, k *PersonalKeys, confirmed int, target btcPlanTarget) (*BTCMAccount, error) {
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	read := btcPlanRead{owner: hex.EncodeToString(script), confirmed: confirmed, target: target}
	return c.replayBTCM(ctx, s, sys, k, read)
}

// Both a signing wallet and a view-only reader must check the same originals,
// all global positions, the address stream and the final replay epoch.
func (c *IndexClient) replayBTCM(ctx context.Context, s indexapi.AccountStatus, sys *m.SnapshotSystem,
	k *PersonalKeys, read btcPlanRead) (*BTCMAccount, error) {
	if sys == nil || sys.PlanSystem() == nil || sys.Profile() != s.Rules.MProfile {
		return nil, indexapi.ErrInstance
	}
	owner, target := read.owner, read.target
	pin, err := c.pinBTCPlan(ctx, s)
	if err != nil {
		return nil, err
	}
	assets, err := c.accountRegistry(ctx, s)
	if err != nil {
		return nil, err
	}
	local, err := c.planAddressRows(ctx, s, owner)
	if err != nil {
		return nil, err
	}
	binding, err := c.accountMState(ctx, s, owner)
	if err != nil {
		return nil, err
	}
	replay, err := newBTCPlanReplay(s, owner, k, assets, sys.PlanSystem(), sys)
	if err != nil {
		return nil, err
	}
	if read.report != nil && binding.Ref != "" && binding.View != replay.viewKey {
		return nil, indexapi.ErrInstance
	}
	replay.report, replay.pick = read.report, read.pick
	history, err := c.btcMHistory(ctx, replay, pin.ExpectedView.ReplayEpoch, read.confirmed)
	if err != nil {
		return nil, err
	}
	byBlock := target.block.Hash != ""
	latest := target.ref == "" && !byBlock
	if byBlock {
		if target.block.Height < s.StartHeight {
			return nil, indexapi.ErrRequest
		}
		if target.block.Height > uint64(s.Head.Height) {
			return nil, indexapi.ErrNotReady
		}
	}
	var refBlock indexapi.TransactionBlock
	var refWindow chainview.Window
	var changed bool
	q := indexapi.PlanRead{ReplayEpoch: pin.ExpectedView.ReplayEpoch, Height: s.StartHeight, Limit: indexapi.MaxItems, WithOriginals: true}
	err = c.walkBTCPlan(ctx, s, q, func(b indexapi.PlanBlock) error {
		h := uint64(b.Point.Height)
		var window chainview.Window
		if history.Observed(s.Chain) {
			w, err := history.Cover(s.Chain, h)
			if err != nil {
				return err
			}
			window = w
		}
		prefix := m.PlanWindow{Window: window}
		var coverage *m.RunCoverage
		if h < prefix.Boundary() && h >= assets[0].Height {
			hash, err := indexapi.ParseID(b.Point.Hash)
			if err != nil {
				return err
			}
			verified := prefix.Coverage(h, h, hash, hash)
			coverage = &verified
		}
		if (coverage != nil) != (b.Ref != "") {
			return indexapi.ErrNotReady
		}
		local, err = matchPlanAddress(owner, local, b.Events)
		if err != nil {
			return err
		}
		if err := replay.block(ctx, b.Point, b.Events, coverage, k); err != nil {
			return err
		}
		// Always walk through the live head, also for a replaced block.
		atBlock := byBlock && target.block.Height == h
		if atBlock && target.block.Hash != b.Point.Hash {
			changed = true
		}
		if coverage != nil {
			if indexapi.Hex(replay.result.view.Ref) != b.Ref {
				return indexapi.ErrChanged
			}
			if latest || target.ref == b.Ref || atBlock && !changed {
				refBlock = indexapi.TransactionBlock{Height: h, Hash: b.Point.Hash}
				refWindow = window
				if !latest {
					replay.selected = replay.result.view
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(local) != 0 {
		return nil, errPlanRows
	}
	scan, err := replay.finish(binding)
	if err != nil {
		return nil, err
	}
	if _, err := c.FeeRange(ctx, pin); err != nil {
		return nil, err
	}
	if changed {
		return nil, indexapi.ErrChanged
	}
	if !latest {
		if replay.selected.Ref == ([32]byte{}) {
			if byBlock {
				return nil, indexapi.ErrNotReady
			}
			return nil, indexapi.ErrNotFound
		}
		scan.view = replay.selected
	}
	if read.report != nil {
		read.report.View = *pin.ExpectedView
	}
	return &BTCMAccount{instance: s.Instance, owner: owner, state: binding, sys: sys.PlanSystem(),
		scan: scan, registry: assets, refBlock: refBlock, refWindow: refWindow}, nil
}
