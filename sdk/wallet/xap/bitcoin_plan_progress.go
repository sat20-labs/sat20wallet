//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"github.com/sat20-labs/xaplib/account"
	"math"
	"reflect"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Confirmations includes the source block on the current BTC branch.
// Successors counts only observations at the registration block or, for
// an unregistered item, the latest confirmed native block. FirstSpend is
// the earliest target block allowed by time, independent of later spends.
type exportTiming struct {
	Index         uint32
	Confirmations uint64
	Observation   chainview.Point
	Seen, Mature  bool
	Successors    uint64
	Registration  *indexapi.PlanReceipt
	FirstSpend    uint64
	Native        *NativeTStatus
}

type BTCExportProgress struct {
	BTCExportStatus
	exportTiming
	Ethereum *indexapi.TransactionBlock
	// Only present once the target ETH basket exists. SpentBy remains
	// observable after a spend, without converting it to a new receipt.
	Basket *account.BasketCoin
}

// Delivered continues to hold after a subsequent payment by the recipient.
func (p BTCExportProgress) Delivered() bool {
	return p.Native != nil || p.Ethereum != nil
}

// TrackBTCExport follows one original recipient ordinal H:n. Only an
// accepted debit can start this lookup. No candidate or claim is sent.
func (c *IndexClient) TrackBTCExport(ctx context.Context, host string, n uint32) (BTCExportProgress, error) {
	var z BTCExportProgress
	if !chainindex.ValidHash(host) {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	s, h := v.status, v.history
	src, err := c.confirmedExport(ctx, s, h, v.heads, host)
	if err != nil {
		return z, err
	}
	if uint64(n) >= uint64(len(src.Body.Outputs)) || src.Body.Outputs[n].SpendChain == s.Chain {
		return z, indexapi.ErrRequest
	}
	return c.btcProgress(ctx, v, src, n)
}

// A private receipt does not appear in any public ticker query. Match
// exactly its original and registration in the pinned global M stream.
func (c *IndexClient) checkMReceipt(ctx context.Context, q indexapi.PlanViewRequest, heads accounteth.Heads, want indexapi.PlanReceipt, due bool) error {
	q.ETHM, q.Limit = true, indexapi.MaxItems
	found := false
	for {
		p, err := c.readPlanView(ctx, q, &heads)
		if err != nil {
			return err
		}
		for _, row := range p.ETHM {
			if a := row.Arrival; a != nil && a.Source == want.Source && a.Index == want.Index && (want.Source != "" || a.TxID == want.TxID) {
				if found || *a != want || row.Height != want.ETHAt {
					return indexapi.ErrChanged
				}
				found = true
			}
		}
		if !p.More {
			break
		}
		q.Offset += uint64(len(p.ETHM))
	}
	if found != due {
		return indexapi.ErrChanged
	}
	return ctx.Err()
}

func (c *IndexClient) btcProgress(ctx context.Context, v nativeTView, src BTCExportStatus, n uint32) (BTCExportProgress, error) {
	var z BTCExportProgress
	s, host := v.status, src.Event.TxID
	timing, err := c.exportTime(ctx, v, s.Chain, uint64(src.Event.Block.Height), n, src.Receipts)
	if err != nil {
		return z, err
	}
	out := BTCExportProgress{BTCExportStatus: src, exportTiming: timing}
	r := out.Registration
	if r == nil || out.Native != nil {
		return out, nil
	}
	if r.ETHAt == math.MaxUint64 {
		return z, indexapi.ErrChanged
	}
	out.FirstSpend = r.ETHAt + 1
	target := src.Body.Outputs[n]
	q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: v.heads.ReplayEpoch}
	due := v.heads.Ethereum.Height >= r.ETHAt
	read := q
	if e := src.Event.Result.ArrivalC(n); e != nil {
		if err := c.checkCCredit(ctx, v, e, *r, due); err != nil {
			return z, err
		}
	} else if (target.Tier == txcore.TierAssetHidden || target.Tier == txcore.TierFullyHidden) && s.Rules.BasketKey != "" {
		expected, err := r.ETHBasket(src.ExportTerms)
		if err != nil {
			return z, err
		}
		if due {
			query := q
			query.Baskets = &indexapi.ETHBasketQuery{Heads: v.heads, Point: &expected.Previous.ID, Limit: 1}
			page, err := c.readPlanView(ctx, query, &v.heads)
			if err != nil {
				return z, err
			}
			row := page.Baskets[0]
			expected.SpentBy = row.Coin.SpentBy
			if row.Origin != host || expected.SpentBy != "" && !chainindex.ValidHash(expected.SpentBy) ||
				!reflect.DeepEqual(expected, row.Coin) {
				return z, indexapi.ErrChanged
			}
			out.Basket = &row.Coin
		}
	} else if target.Tier == txcore.TierAssetHidden {
		if src.Event.Result.Private == nil || len(target.PublicAssets) != 0 {
			return z, indexapi.ErrChanged
		}
		if err := c.checkMReceipt(ctx, q, v.heads, *r, due); err != nil {
			return z, err
		}
	} else {
		owner, err := txcore.DecodeEthereumEOACondition(accounteth.Chain, target)
		if err != nil {
			return z, indexapi.ErrChanged
		}
		read.Owner = hex.EncodeToString(owner[:])
	}
	// A nonzero balance might belong to a different item, and a spent
	// deposit might leave no balance. Check this exact receipt per asset.
	for _, a := range target.PublicAssets {
		row, err := c.ethBalanceRow(ctx, s, read, a.Ticker, &v.heads)
		if err != nil {
			return z, err
		}
		found := false
		for _, receipt := range row.Receipts {
			if receipt.Source == host && receipt.Index == n {
				if found || receipt != *r {
					return z, indexapi.ErrChanged
				}
				found = true
			}
		}
		if found != due || row.Asset.Terms.Precision != a.Precision {
			return z, indexapi.ErrChanged
		}
	}
	if due {
		cut := indexapi.ExternalCut{Chain: accounteth.Chain, Native: r.Native, Block: indexapi.TransactionBlock{Height: r.ETHAt}}
		at, err := c.externalPosition(ctx, s, q, cut, &v.heads)
		if err != nil {
			return z, err
		}
		if at.Ethereum.Boundary() != r.ETHAt {
			return z, indexapi.ErrChanged
		}
		out.Ethereum = &at.Block
	}
	return out, nil
}

// Confirmations describe the current source branch. Maturity is
// calculated at the registration itself, or at the latest observation
// until the item is actually registered.
func (c *IndexClient) exportTime(ctx context.Context, v nativeTView, chain uint32, height uint64, n uint32, receipts []indexapi.PlanReceipt) (exportTiming, error) {
	var z exportTiming
	head := v.heads.Bitcoin
	if chain == accounteth.Chain {
		head = v.heads.Ethereum
	}
	if height > head.Height || height == 0 {
		return z, indexapi.ErrChanged
	}
	out := exportTiming{Index: n, Confirmations: head.Height - height + 1}
	point := v.history.Head()
	for i := range receipts {
		if receipts[i].Index == n {
			out.Registration = &receipts[i]
			point = receipts[i].Native
			break
		}
	}
	if point != v.history.Parent() {
		w, err := v.history.At(chain, point)
		if err != nil {
			return z, indexapi.ErrChanged
		}
		out.Observation, out.Seen, out.Mature = point, w.Tip() >= height, w.Mature(height)
		if out.Seen {
			out.Successors = w.Tip() - height
		}
	}
	r := out.Registration
	if r == nil {
		return out, nil
	}
	if !out.Mature {
		return z, indexapi.ErrChanged
	}
	if r.ETHAt == 0 && r.BTCAt == 0 {
		tx, err := c.nativeTTransaction(ctx, v, r.TxID)
		if err != nil {
			return z, err
		}
		if tx.Registration == nil || *tx.Registration != *r || len(tx.Outputs) != 1 || r.Native.Height > math.MaxUint64-2 {
			return z, indexapi.ErrChanged
		}
		out.Native, out.FirstSpend = tx, r.Native.Height+2
	}
	return out, nil
}
