//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Discover paid ETH outputs before registration, including every matching
// sibling on the same signed transaction. No host ID or asset list is needed.
type ETHDepositPage struct {
	Heads accounteth.Heads
	Total int
	Rows  []ETHExportProgress
	Next  *ETHDepositCursor
}
type ETHDepositCursor BTCDepositCursor

func validMSource(r indexapi.PlanReceipt, external uint32, native bool) bool {
	if r.Source == "" {
		return native && r.SourceChain == 0 && r.XAP == "" && r.Index == 0 && chainindex.ValidHash(r.TxID)
	}
	return r.SourceChain == external && chainindex.ValidHash(r.Source)
}

// A position in the destination tree depends on every item, ordered by
// registration, including other people's receipts in the same block.
func (c *IndexClient) btcMArrivals(ctx context.Context, v nativeTView) ([]indexapi.PlanReceipt, error) {
	d := indexapi.BTCDepositQuery{Chain: v.status.Chain, Private: true, Limit: indexapi.MaxItems}
	q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch, Deposits: &d}
	var rows []indexapi.PlanReceipt
	seen := make(map[string]bool)
	total := -1
	for {
		page, err := c.readPlanView(ctx, q, &v.heads)
		if err != nil {
			return nil, err
		}
		b := page.Deposits
		if b == nil || len(b.Items) != 0 || b.Total < d.Offset || total >= 0 && total != b.Total ||
			len(b.Receipts) != min(d.Limit, b.Total-d.Offset) {
			return nil, indexapi.ErrChanged
		}
		total = b.Total
		for _, r := range b.Receipts {
			if !validMSource(r, accounteth.Chain, v.status.Rules.NativeM) || r.ETHAt != 0 || r.BTCAt < v.status.StartHeight || r.BTCAt > v.heads.Bitcoin.Height ||
				seen[r.TxID] || !chainindex.ValidHash(r.TxID) {
				return nil, indexapi.ErrChanged
			}
			if n := len(rows); n > 0 && (!earlierReceipt(rows[n-1], r) || rows[n-1].BTCAt > r.BTCAt) {
				return nil, indexapi.ErrChanged
			}
			rows = append(rows, r)
			seen[r.TxID] = true
		}
		d.Offset = len(rows)
		if d.Offset == total {
			return rows, ctx.Err()
		}
	}
}

func (c *IndexClient) BTCFromETH(ctx context.Context, address string, after *ETHDepositCursor, limit int) (ETHDepositPage, error) {
	dest, err := btcAccountRecipient(address, &chaincfg.RegressionNetParams)
	if err != nil {
		return ETHDepositPage{}, err
	}
	return c.ethDeposits(ctx, uint32(envelope.Regtest), dest.PkScript, txcore.TierTransparent, after, limit)
}

// BTCCFromETH uses the P2TR account itself. There is no BTC asset input.
func (c *IndexClient) BTCCFromETH(ctx context.Context, address string, after *ETHDepositCursor, limit int) (ETHDepositPage, error) {
	dest, err := btcAccountRecipient(address, &chaincfg.RegressionNetParams)
	if err != nil {
		return ETHDepositPage{}, err
	}
	return c.ethDeposits(ctx, uint32(envelope.Regtest), dest.PkScript, xwire.TierAmountHidden, after, limit)
}

func (c *IndexClient) BTCMFromETH(ctx context.Context, address string, after *ETHDepositCursor, limit int) (ETHDepositPage, error) {
	dest, err := btcAccountRecipient(address, &chaincfg.RegressionNetParams)
	if err != nil {
		return ETHDepositPage{}, err
	}
	return c.ethDeposits(ctx, uint32(envelope.Regtest), dest.PkScript, txcore.TierAssetHidden, after, limit)
}

func (c *IndexClient) NativeFromETH(ctx context.Context, address string, after *ETHDepositCursor, limit int) (ETHDepositPage, error) {
	script, err := nativeLock(address, limit)
	if err != nil {
		return ETHDepositPage{}, err
	}
	return c.ethDeposits(ctx, uint32(envelope.SatoshiNet)<<8|uint32(envelope.Regtest), script, txcore.TierTransparent, after, limit)
}

func (c *IndexClient) ethDeposits(ctx context.Context, chain uint32, lock []byte, tier txcore.DisclosureTier, after *ETHDepositCursor, limit int) (ETHDepositPage, error) {
	var z ETHDepositPage
	d := indexapi.BTCDepositQuery{Private: tier == txcore.TierAssetHidden, Confidential: tier == xwire.TierAmountHidden, Owner: hex.EncodeToString(lock), SourceChain: accounteth.Chain, Chain: chain, Limit: limit}
	if _, err := d.Condition(); err != nil || d.Tier() != tier || limit < 1 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	cur, items, err := c.depositRefs(ctx, v, d, (*BTCDepositCursor)(after))
	if err != nil {
		return z, err
	}
	out := ETHDepositPage{Heads: v.heads, Total: cur.total}
	var src ETHExportStatus
	var recipients []txcore.TieredTransferOutput
	for _, ref := range items {
		if !chainindex.ValidHash(ref.Source) {
			return z, indexapi.ErrChanged
		}
		if src.Event.TxID != ref.Source {
			src, err = c.ethExport(ctx, v, ref.Source)
			if err != nil {
				return z, err
			}
			recipients = src.Body.Outputs
			if d.Private && chain == v.status.Chain && v.status.Rules.BasketKey != "" {
				// Resolve only for sibling matching. The original body must
				// still encode the Bitcoin outpoint when opening the group.
				recipients = slices.Clone(recipients)
				for i, row := range recipients {
					if id, ok := row.BTCBasketPoint(); ok {
						_, script, err := c.btcTargetScript(ctx, v.status, v.heads, id, v.heads.Bitcoin.Height)
						if err != nil {
							return z, err
						}
						recipients[i].PublicCondition = script
					}
				}
			}
		}
		e := src.Event
		block := indexapi.Frontier{Height: int64(e.Height), Hash: e.BlockHash}
		if err := cur.accept(e.TxID, block, e.Position, recipients, lock, ref); err != nil {
			return z, err
		}
		row, err := c.ethProgress(ctx, v, src, ref.Index)
		if err != nil {
			return z, err
		}
		out.Rows = append(out.Rows, row)
	}
	if cur.offset < cur.total {
		out.Next = (*ETHDepositCursor)(&cur)
	} else if cur.next.Source != "" {
		return z, indexapi.ErrChanged
	}
	return out, ctx.Err()
}
