//go:build xap_plan_chain && xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"encoding/hex"
	"math/big"

	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// ETHMDisclosure opens a single item at its original block and slot. The
// verifier checks the signed host transaction and the canonical effect.
// This proves neither the owner's identity nor any remaining balance.
type ETHMDisclosure struct {
	Instance, Genesis string
	Owner             [20]byte
	Item              BTCMMovement
	Blind             [32]byte
}

func (c *IndexClient) DiscloseETHM(ctx context.Context, owner [20]byte, keys *PersonalKeys, sys *m.SnapshotSystem, item BTCMMovement) (*ETHMDisclosure, error) {
	if !item.validItem() || item.Block.Height == 0 {
		return nil, indexapi.ErrRequest
	}
	item.Amount = new(big.Int).Set(item.Amount)
	pick := btcMSelection{item: item}
	report, err := c.viewETHM(ctx, owner, keys, sys, &pick)
	if err != nil {
		return nil, err
	}
	if pick.result == nil {
		return nil, indexapi.ErrNotFound
	}
	return &ETHMDisclosure{Instance: pick.result.Instance, Genesis: report.Heads.Genesis,
		Owner: owner, Item: item, Blind: pick.result.Blind}, nil
}

func (c *IndexClient) VerifyETHMDisclosure(ctx context.Context, d *ETHMDisclosure) error {
	if d == nil || d.Item.BTCAt != 0 || !d.Item.validItem() || d.Item.Block.Height == 0 || d.Owner == ([20]byte{}) {
		return indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return err
	}
	if d.Instance != s.Instance || s.Rules.MProfile == "" {
		return indexapi.ErrInstance
	}
	item := d.Item
	if item.ETHAt != 0 {
		return c.verifyETHMDeposit(ctx, s, q, d)
	}
	receipt, tx, err := c.ethTransaction(ctx, s, q.ReplayEpoch, item.TxID, nil)
	if err != nil {
		return err
	}
	if receipt.Heads.Genesis != d.Genesis {
		return indexapi.ErrInstance
	}
	e := receipt.Event
	if tx == nil || tx.Private == nil || e == nil || e.Result.Private == nil || e.Height != uint64(item.Block.Height) ||
		e.BlockHash != item.Block.Hash || e.Position != item.Position || !e.Result.Accepted() {
		return indexapi.ErrChanged
	}
	var at uint64
	if tx.Private.Mode.IsMint() {
		depth, err := asset.MintDepth(accounteth.Chain)
		if err != nil {
			return err
		}
		at = e.Height + depth
	}
	if item.Mode != tx.Private.Mode || item.MatureAt != at {
		return indexapi.ErrRequest
	}
	assets, err := c.publicMRegistry(ctx, s, receipt.Heads)
	if err != nil {
		return err
	}
	pos := btcMDeployment(assets, item.DeployID)
	if pos < 0 || assets[pos].Terms.Ticker != item.Ticker || assets[pos].Terms.Precision != item.Precision {
		return indexapi.ErrRequest
	}
	rows := assets
	if item.Mode.IsMint() {
		rows = assets[pos : pos+1]
	}
	book, err := m.NewSnapshotBook(s.Rules.Bitcoin, rows)
	if err != nil {
		return err
	}
	note := m.Recovered{AssetIndex: pos, Amount: item.Amount, Blind: new(big.Int).SetBytes(d.Blind[:])}
	i := *tx.Private
	if i.Mode.IsMint() {
		if e.Result.MintPosition(assets) != pos {
			return indexapi.ErrRequest
		}
		note.AssetIndex = 0
	}
	if err := book.CheckPlanItem(i, item.selector(hex.EncodeToString(d.Owner[:])), note); err != nil {
		return err
	}
	return ctx.Err()
}
