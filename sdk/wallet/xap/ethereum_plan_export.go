//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math"
	"slices"
	"strings"

	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type ETHExportStatus struct {
	accountbtc.ExportTerms
	Heads    accounteth.Heads
	Event    indexapi.ETHEvent
	Receipts []indexapi.PlanReceipt
	cPriors  map[int]*account.BasketCoin
}

func (c *IndexClient) ETHExport(ctx context.Context, host string) (ETHExportStatus, error) {
	v, err := c.nativeTView(ctx)
	if err != nil {
		return ETHExportStatus{}, err
	}
	return c.ethExport(ctx, v, strings.TrimPrefix(host, "0x"))
}

// The same signed transaction may target both BTC and SatoshiNet.
// Registration is per original ordinal, even for identical baskets.
func (s ETHExportStatus) Anchor(n uint32) (*wire.MsgTx, error) {
	for _, r := range s.Receipts {
		if r.Index == n {
			return nil, indexapi.ErrChanged
		}
	}
	return buildPlanAnchor(s.Event.TxID, n, s.ExportTerms)
}

func (c *IndexClient) ethExport(ctx context.Context, v nativeTView, host string) (ETHExportStatus, error) {
	var z ETHExportStatus
	if !chainindex.ValidHash(host) {
		return z, indexapi.ErrRequest
	}
	st, fact, err := c.ethTransaction(ctx, v.status, v.heads.ReplayEpoch, host, &v.heads)
	if err != nil {
		return z, err
	}
	return c.ethExportFromStatus(ctx, v, st, fact)
}

// Use the exact signed original, action and receipts checked by the
// address scan. There is no second lookup by a potentially changed ID.
func (c *IndexClient) ethExportFromStatus(ctx context.Context, v nativeTView, st ETHAccountStatus, fact *account.Transaction) (ETHExportStatus, error) {
	var z ETHExportStatus
	s, heads := v.status, v.heads
	if st.Heads != heads {
		return z, indexapi.ErrChanged
	}
	if st.Host.State != "mined" || st.Event == nil || !st.Event.Result.Accepted() || fact == nil ||
		!fact.HasExport() {
		return z, indexapi.ErrNotReady
	}
	host := st.Event.TxID
	source := indexapi.ExportSource{Status: s, ETH: st.Event, Assets: make(map[string]account.Asset),
		ETHHead:  indexapi.Frontier{Height: int64(heads.Ethereum.Height), Hash: indexapi.Hex(heads.Ethereum.Hash)},
		Original: indexapi.PlanOriginal{Signed: st.Host.Original}}
	for _, p := range st.Event.Result.Outcomes {
		if fact.Private != nil || p.Ticker == "" && len(st.Event.Result.ExportedM) != 0 {
			break
		}
		if _, ok := source.Assets[p.Ticker]; ok {
			continue
		}
		page, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Ticker: p.Ticker})
		if err != nil {
			return z, err
		}
		if err := c.checkBTCDeployment(ctx, s, heads, page.Asset); err != nil {
			return z, err
		}
		source.Assets[p.Ticker] = *page.Asset
	}
	q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: heads.ReplayEpoch}
	priors, err := c.ethCPriors(ctx, ethBasketSession{read: q, heads: heads}, st.Event.Result, "")
	if err != nil {
		return z, err
	}
	source.CPriors = priors
	terms, height, err := sncommon.ResolvePlanSource(accounteth.Chain, host, source)
	if err != nil {
		return z, err
	}
	out := ETHExportStatus{ExportTerms: terms, Event: *st.Event, Heads: heads, Receipts: st.Host.Receipts, cPriors: source.CPriors}
	seen := make(map[uint32]bool)
	for i, r := range out.Receipts {
		w, err := v.history.At(accounteth.Chain, r.Native)
		if err != nil || !w.Mature(height) || r.SourceChain != accounteth.Chain || r.Source != host ||
			r.ETHAt != 0 || r.Slot == 0 || r.XAP != terms.XAPTxID.String() || seen[r.Index] ||
			i > 0 && !earlierReceipt(out.Receipts[i-1], r) {
			return z, indexapi.ErrChanged
		}
		seen[r.Index] = true
		tx, err := buildPlanAnchor(host, r.Index, terms)
		if err != nil || tx.TxHash().String() != r.TxID {
			return z, indexapi.ErrChanged
		}
		if tx.IsNativeXAP() {
			if r.BTCAt != 0 {
				return z, indexapi.ErrChanged
			}
		} else if btc, err := v.history.At(s.Chain, r.Native); err != nil || btc.Boundary() != r.BTCAt {
			return z, indexapi.ErrChanged
		} else if st.Event.Result.Private != nil || st.Event.Result.ArrivalC(r.Index) != nil || slices.Contains(st.Event.Result.ExportedM, r.Index) {
			if err := c.checkRegistration(ctx, v, tx, r); err != nil {
				return z, err
			}
		}
	}
	return out, ctx.Err()
}

func (s ETHExportStatus) Unregistered() []uint32 {
	return unregisteredExports(s.Body, s.Receipts)
}

type ETHExportPage struct {
	Events []indexapi.ETHEvent
	Heads  accounteth.Heads
	Rows   []ETHExportStatus
	Next   *ETHExportCursor
}

type ETHExportCursor struct {
	last  indexapi.ETHCursor
	block string
}

// ETHExportHistory recovers successful debits by sender without a local
// transaction list. Limit counts address events, including non-exports.
func (c *IndexClient) ETHExportHistory(ctx context.Context, owner [20]byte, after *ETHExportCursor, limit int) (ETHExportPage, error) {
	var z ETHExportPage
	if owner == ([20]byte{}) || limit < 1 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch,
		Owner: hex.EncodeToString(owner[:]), Limit: limit}
	var block string
	if after != nil {
		if after.last.Instance != v.status.Instance || after.last.Owner != q.Owner {
			return z, indexapi.ErrRequest
		}
		if after.last.Heads != v.heads {
			return z, indexapi.ErrChanged
		}
		q.After, block = &after.last, after.block
	}
	out := ETHExportPage{Heads: v.heads}
	visit := func(st ETHAccountStatus, tx *account.Transaction) error {
		e := st.Event
		if e.From != q.Owner || e.Invalid != "" || !e.Operation.IsTransfer() || !e.Result.Accepted() {
			return nil
		}
		if tx == nil {
			return indexapi.ErrChanged
		}
		if tx.Private != nil {
			if !tx.Private.ForeignM() {
				return nil
			}
		} else if tx.Basket == nil && tx.Confidential == nil && len(tx.Payments) == 0 {
			return indexapi.ErrChanged
		} else if !tx.HasExport() {
			return nil
		}
		row, err := c.ethExportFromStatus(ctx, v, st, tx)
		if err != nil {
			return err
		}
		out.Rows = append(out.Rows, row)
		return nil
	}
	p, err := c.readETHHistory(ctx, v.status, q, block, visit)
	if err != nil {
		return z, err
	}
	if p.Heads != v.heads {
		return z, indexapi.ErrChanged
	}
	out.Events = p.Events
	if p.Next != nil {
		out.Next = &ETHExportCursor{last: *p.Next, block: p.Events[len(p.Events)-1].BlockHash}
	}
	return out, ctx.Err()
}

type ETHExportProgress struct {
	ETHExportStatus
	exportTiming
	Bitcoin       *indexapi.TransactionBlock
	Basket        *account.BasketCoin
	InvalidTarget bool
	physical      BitcoinFeeInput
}

func (p ETHExportProgress) Delivered() bool { return p.Native != nil || p.Bitcoin != nil }

func (c *IndexClient) TrackETHExport(ctx context.Context, host string, n uint32) (ETHExportProgress, error) {
	return c.trackETHExport(ctx, host, &n)
}

// TrackSingleETHExport requires exactly one foreign payment in the original.
func (c *IndexClient) TrackSingleETHExport(ctx context.Context, host string) (ETHExportProgress, error) {
	return c.trackETHExport(ctx, host, nil)
}

func (c *IndexClient) trackETHExport(ctx context.Context, host string, ordinal *uint32) (ETHExportProgress, error) {
	var z ETHExportProgress
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	s, err := c.ethExport(ctx, v, strings.TrimPrefix(host, "0x"))
	if err != nil {
		return z, err
	}
	n, err := exportOrdinal(s.Body, accounteth.Chain, ordinal)
	if err != nil {
		return z, err
	}
	return c.ethProgress(ctx, v, s, n)
}

func (c *IndexClient) ethProgress(ctx context.Context, v nativeTView, s ETHExportStatus, n uint32) (ETHExportProgress, error) {
	var z ETHExportProgress
	if uint64(n) >= uint64(len(s.Body.Outputs)) || s.Body.Outputs[n].SpendChain == accounteth.Chain {
		return z, indexapi.ErrRequest
	}
	timing, err := c.exportTime(ctx, v, accounteth.Chain, s.Event.Height, n, s.Receipts)
	if err != nil {
		return z, err
	}
	out := ETHExportProgress{ETHExportStatus: s, exportTiming: timing}
	r := out.Registration
	if r == nil || out.Native != nil {
		return out, nil
	}
	if r.BTCAt == 0 || r.BTCAt == math.MaxUint64 {
		return z, indexapi.ErrChanged
	}
	out.FirstSpend = r.BTCAt + 1
	if e := s.Event.Result.ArrivalC(n); e != nil {
		if err := c.checkCCredit(ctx, v, e, *r, r.BTCAt <= v.heads.Bitcoin.Height); err != nil {
			return z, err
		}
	} else if (s.Body.Outputs[n].Tier == txcore.TierAssetHidden || s.Body.Outputs[n].Tier == txcore.TierFullyHidden) && v.status.Rules.BasketKey != "" {
		want, err := r.BTCBasket(s.ExportTerms)
		if err != nil {
			return z, err
		}
		if r.BTCAt <= v.heads.Bitcoin.Height {
			out.Basket, out.physical, err = c.btcArrivalCoin(ctx, v, want)
			if err != nil {
				return z, err
			}
			if out.Basket == nil {
				out.InvalidTarget = true
				out.FirstSpend = 0
			}
		}
	} else if s.Body.Outputs[n].Tier == txcore.TierAssetHidden {
		rows, err := c.btcMArrivals(ctx, v)
		if err != nil {
			return z, err
		}
		found := false
		for _, got := range rows {
			if got.Source != r.Source || got.Index != r.Index {
				continue
			}
			if got != *r || found {
				return z, indexapi.ErrChanged
			}
			found = true
		}
		if found != (r.BTCAt <= v.heads.Bitcoin.Height) {
			return z, indexapi.ErrChanged
		}
	}
	if r.BTCAt <= v.heads.Bitcoin.Height {
		q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch}
		cut := indexapi.ExternalCut{Chain: v.status.Chain, Native: r.Native, Block: indexapi.TransactionBlock{Height: r.BTCAt}}
		at, err := c.externalPosition(ctx, v.status, q, cut, &v.heads)
		if err != nil {
			return z, err
		}
		if at.Bitcoin.Boundary() != r.BTCAt {
			return z, indexapi.ErrChanged
		}
		target := s.Body.Outputs[n]
		for _, a := range target.PublicAssets {
			asset, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{HostQuery: v.status.HostQuery, Head: v.status.Head, Ticker: a.Ticker})
			if err != nil {
				return z, err
			}
			rows, err := c.btcTransfers(ctx, v.status, v.history, v.heads, *asset.Asset, hex.EncodeToString(target.PublicCondition))
			if err != nil {
				return z, err
			}
			match := false
			for _, row := range rows {
				if row.PlanReceipt == *r && row.Amount.Cmp(a.Amount) == 0 {
					match = true
				}
			}
			if !match {
				return z, indexapi.ErrChanged
			}
		}
		if !out.InvalidTarget {
			out.Bitcoin = &at.Block
		}
	}
	return out, nil
}
