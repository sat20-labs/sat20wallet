//go:build xap_plan_chain && xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"encoding/hex"
	"math/big"
	"slices"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"

	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
)

// Credit at the end of the BTC block, before certification. The address
// history is an independent completeness check, never the leaf order.
func (c *IndexClient) btcMHistory(ctx context.Context, r *btcPlanReplay, epoch string, _ int) (*chainview.History, error) {
	s := r.status
	h, heads, err := c.nativeFrames(ctx, s, epoch)
	if err != nil {
		return nil, err
	}
	if s.Rules.ETHGenesis == "" {
		return h, nil
	}
	if heads.Genesis != s.Rules.ETHGenesis {
		return nil, indexapi.ErrChanged
	}
	domain, err := accounteth.HistoryDomain(s.Instance, heads.Genesis)
	if err != nil {
		return nil, err
	}
	v := nativeIncomeView(s, h, heads)
	rows, err := c.btcMArrivals(ctx, v)
	if err != nil {
		return nil, err
	}
	mine := make(map[indexapi.BTCDepositRef]indexapi.PlanReceipt)
	r.arrivals = make(map[uint64][]planIncome)
	var nativeRows []indexapi.PlanReceipt
	for _, a := range rows {
		if a.Source == "" {
			item, err := c.incomeFromNative(ctx, v, r, a)
			if err != nil {
				return nil, err
			}
			r.arrivals[a.BTCAt] = append(r.arrivals[a.BTCAt], item)
			if item.owner == r.owner {
				nativeRows = append(nativeRows, a)
			}
			continue
		}
		src, err := c.ethExport(ctx, v, a.Source)
		if err != nil {
			return nil, err
		}
		e := src.Event
		if e.Result.Private == nil || !slices.Contains(src.Receipts, a) {
			return nil, errPlanRows
		}
		i := e.Result.Private.Statement.Intent
		delivery, found := i.Delivery(a.Index)
		script, ok := delivery.BTCRoute()
		if !found || !ok || !s.ValidMExport(i) {
			return nil, errPlanRows
		}
		owner := hex.EncodeToString(script)
		ev := indexapi.AccountEvent{Block: indexapi.Frontier{Height: int64(e.Height), Hash: e.BlockHash}, Position: e.Position,
			TxID: e.TxID, Operation: e.Operation, FeePayer: e.From, Result: e.Result}
		r.arrivals[a.BTCAt] = append(r.arrivals[a.BTCAt], planIncome{event: ev, owner: owner, domain: domain, btcAt: a.BTCAt, delivery: delivery})
		if owner == r.owner {
			ref := indexapi.BTCDepositRef{Source: e.TxID, Index: a.Index}
			if _, ok := mine[ref]; ok {
				return nil, errPlanRows
			}
			mine[ref] = a
		}
	}
	if err := c.checkNativeIncome(ctx, v, r, nativeRows); err != nil {
		return nil, err
	}
	lock, err := hex.DecodeString(r.owner)
	if err != nil {
		return nil, err
	}
	var after *ETHDepositCursor
	for {
		p, err := c.ethDeposits(ctx, s.Chain, lock, txcore.TierAssetHidden, after, indexapi.MaxItems)
		if err != nil {
			return nil, err
		}
		if p.Heads != heads {
			return nil, indexapi.ErrChanged
		}
		for _, row := range p.Rows {
			if row.Bitcoin == nil {
				continue
			}
			ref := indexapi.BTCDepositRef{Source: row.Event.TxID, Index: row.Index}
			if row.Registration == nil || mine[ref] != *row.Registration {
				return nil, errPlanRows
			}
			delete(mine, ref)
		}
		if p.Next == nil {
			break
		}
		after = p.Next
	}
	if len(mine) != 0 {
		return nil, errPlanRows
	}
	return h, ctx.Err()
}

func (c *IndexClient) verifyBTCMDeposit(ctx context.Context, s indexapi.AccountStatus, d *BTCMDisclosure) error {
	v, err := c.nativeTView(ctx)
	if err != nil {
		return err
	}
	item := d.Item
	if !item.Incoming || item.MatureAt != 0 || v.status.HostQuery != s.HostQuery || v.status.Head != s.Head ||
		v.heads.Genesis != s.Rules.ETHGenesis || item.BTCAt > v.heads.Bitcoin.Height {
		return indexapi.ErrChanged
	}
	if item.FromNative {
		return c.verifyNativeIncome(ctx, v, d.Owner, item, d.Blind)
	}
	src, err := c.ethExport(ctx, v, item.TxID)
	if err != nil {
		return err
	}
	e := src.Event
	if e.Result.Private == nil || item.Block.Hash != e.BlockHash || uint64(item.Block.Height) != e.Height || item.Position != e.Position {
		return indexapi.ErrChanged
	}
	i := e.Result.Private.Statement.Intent
	delivery, receipt, ok := disclosedRow(i, src.Receipts, d.Owner, item.Ordinal)
	if !ok || i.Mode != item.Mode {
		return indexapi.ErrRequest
	}
	if receipt.BTCAt != item.BTCAt {
		return indexapi.ErrChanged
	}
	p, err := c.ethProgress(ctx, v, src, receipt.Index)
	if err != nil {
		return err
	}
	if p.Bitcoin == nil || p.Bitcoin.Height != item.BTCAt {
		return indexapi.ErrChanged
	}
	assets, err := c.publicMRegistry(ctx, s, v.heads)
	if err != nil {
		return err
	}
	pos := btcMDeployment(assets, item.DeployID)
	if pos < 0 || assets[pos].Height > item.BTCAt || assets[pos].Terms.Ticker != item.Ticker || assets[pos].Terms.Precision != item.Precision {
		return indexapi.ErrRequest
	}
	book, err := m.NewSnapshotBook(s.Rules.Bitcoin, assets)
	if err != nil {
		return err
	}
	note := m.Recovered{AssetIndex: pos, Amount: item.Amount, Blind: new(big.Int).SetBytes(d.Blind[:])}
	return book.CheckPlanItem(i, item.selector(delivery.Owner), note)
}
