//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Only the ledger cursor goes to the Indexer. Keep the verified position
// and cumulative issuance independent of the caller's copy of the page.
type MintCursor struct {
	last     indexapi.MintAfter
	block    indexapi.TransactionBlock
	position uint32
	issued   *big.Int
}

type AccountMint struct {
	TxID, Payer, Recipient string
	Block                  indexapi.TransactionBlock
	Position               uint32
	MatureAt               uint64
	Amount, Issued, Fee    *big.Int
}

type AccountMintPage struct {
	Heads  accounteth.Heads
	Supply indexapi.AccountSupply
	Chain  uint32
	Rows   []AccountMint
	Next   *MintCursor
}

// AccountMints reads successful, public batches on the single issuance
// chain selected by the deployment or origin. Re-read each signed
// original in that same view. A paid rejection has no batch.
func (c *IndexClient) AccountMints(ctx context.Context, ticker string, after *MintCursor, limit int) (AccountMintPage, error) {
	var z AccountMintPage
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	q.Supply = ticker
	q.Mints = &indexapi.MintQuery{Limit: limit}
	cur := MintCursor{issued: new(big.Int)}
	if after != nil {
		if after.issued == nil {
			return z, indexapi.ErrRequest
		}
		cur = *after
		last := after.last
		q.Mints.After = &last
	}
	p, err := c.supplyPage(ctx, s, q)
	if err != nil {
		return z, err
	}
	a := p.Supply.Asset
	chain, err := a.Terms.MintChainFor(s.Chain)
	if err != nil || chain != s.Chain && chain != accounteth.Chain {
		return z, indexapi.ErrUnsupported
	}
	if after != nil && (cur.last.Heads != p.Heads || cur.last.DeployID != a.TxID || cur.issued.Cmp(a.Issued) >= 0) {
		return z, indexapi.ErrChanged
	}
	depth, err := asset.MintDepth(chain)
	if err != nil {
		return z, err
	}
	var history *chainview.History
	if chain == accounteth.Chain && len(p.MintIDs) > 0 {
		var heads accounteth.Heads
		history, heads, err = c.nativeFrames(ctx, s, q.ReplayEpoch)
		if err != nil {
			return z, err
		}
		if heads != p.Heads {
			return z, indexapi.ErrChanged
		}
	}
	out := AccountMintPage{Heads: p.Heads, Supply: *p.Supply, Chain: chain}
	for _, id := range p.MintIDs {
		if !chainindex.ValidHash(id) || id == cur.last.TxID {
			return z, indexapi.ErrChanged
		}
		a.Issued = cur.issued
		row, err := c.mintOriginal(ctx, s, p.Heads, chain, id, a, history)
		if err != nil {
			return z, err
		}
		if row.Block.Height < cur.block.Height ||
			row.Block.Height == cur.block.Height && (row.Block.Hash != cur.block.Hash || row.Position <= cur.position) {
			return z, indexapi.ErrChanged
		}
		row.MatureAt = row.Block.Height + depth
		cur.block, cur.position, cur.issued = row.Block, row.Position, new(big.Int).Set(row.Issued)
		cur.last = indexapi.MintAfter{Instance: s.Instance, Heads: p.Heads, Ticker: ticker, DeployID: a.TxID, TxID: id, Offset: cur.last.Offset + 1}
		out.Rows = append(out.Rows, row)
	}
	cmp := cur.issued.Cmp(out.Supply.Asset.Issued)
	if cmp > 0 || cmp < 0 && len(out.Rows) != limit {
		return z, indexapi.ErrChanged
	}
	if cmp < 0 {
		out.Next = &cur
	}
	return out, ctx.Err()
}

// Both issuance and circulation must resolve the signed original and
// actual inclusion on the page's branch, including the replay epoch.
type accountAction struct {
	tx       *account.Transaction
	result   account.Result
	block    indexapi.TransactionBlock
	position uint32
}

func (c *IndexClient) confirmedAction(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads,
	chain uint32, id string) (accountAction, error) {
	var z accountAction
	var fact *account.Transaction
	var result account.Result
	var block indexapi.TransactionBlock
	var position uint32
	if chain == s.Chain {
		status, tx, err := c.btcTransaction(ctx, s, heads.ReplayEpoch, id, &heads)
		if err != nil {
			return z, err
		}
		e := status.Host.Event
		if e == nil || status.Host.Block == nil || status.Host.State != "mined" {
			return z, indexapi.ErrChanged
		}
		fact, result, block, position = tx, e.Result, *status.Host.Block, e.Position
	} else {
		status, tx, err := c.ethTransaction(ctx, s, heads.ReplayEpoch, id, &heads)
		if err != nil {
			return z, err
		}
		e := status.Event
		if e == nil || status.Host.Block == nil || status.Host.State != "mined" {
			return z, indexapi.ErrChanged
		}
		fact, result, block, position = tx, e.Result, *status.Host.Block, e.Position
	}
	if fact == nil || fact.TxID != id || fact.Height != block.Height || fact.Context.Chain != chain {
		return z, indexapi.ErrChanged
	}
	return accountAction{fact, result, block, position}, nil
}

func (c *IndexClient) mintOriginal(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, chain uint32,
	id string, prior account.Asset, history *chainview.History) (AccountMint, error) {
	var z AccountMint
	v, err := c.confirmedAction(ctx, s, heads, chain, id)
	if err != nil {
		return z, err
	}
	if !v.result.MatchesMint(*v.tx, s.Rules, prior, history) {
		return z, indexapi.ErrChanged
	}
	amount := prior.Terms.MintAmount
	if v.tx.RuneBurn {
		amount = v.tx.MintAmount
	}
	return AccountMint{TxID: id, Payer: v.tx.FeePayer, Recipient: v.tx.MintTo, Block: v.block, Position: v.position,
		Amount: new(big.Int).Set(amount), Issued: v.result.Registration.Issued, Fee: v.tx.GasFee}, nil
}
