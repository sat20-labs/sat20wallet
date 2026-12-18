//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Each row is one successful public T action on the source chain.
// Payments preserves the signed order for this deployment only. Shared
// debits have no To. SplitCredits then holds the independent receipts.
// Fee is the GAS paid for the entire transaction, including other tickers.
type AccountTransfer struct {
	TxID, FeePayer string
	Block          indexapi.TransactionBlock
	Position       uint32
	Operation      envelope.Operation
	Payments       []account.Payment
	SplitCredits   []account.Payment
	Fee            *big.Int
}

type TransferCursor struct {
	last     indexapi.TransferAfter
	block    indexapi.TransactionBlock
	position uint32
	burned   *big.Int
}

type AccountTransferPage struct {
	Heads  accounteth.Heads
	Supply indexapi.AccountSupply
	Chain  uint32
	Total  int
	Rows   []AccountTransfer
	Next   *TransferCursor
}

// AccountTransfers discovers accepted public transfers and burns without
// knowing the current or former holders. An export is a source action,
// not evidence that its recipient has already received the funds.
func (c *IndexClient) AccountTransfers(ctx context.Context, chain uint32, ticker string, after *TransferCursor, limit int) (AccountTransferPage, error) {
	var z AccountTransferPage
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	q.Supply = ticker
	q.Transfers = &indexapi.TransferQuery{Chain: chain, Limit: limit}
	cur := TransferCursor{burned: new(big.Int)}
	if after != nil {
		if after.burned == nil {
			return z, indexapi.ErrRequest
		}
		cur = *after
		cur.burned = new(big.Int).Set(after.burned)
		last := after.last
		q.Transfers.After = &last
	}
	p, err := c.supplyPage(ctx, s, q)
	if err != nil {
		return z, err
	}
	a, refs := p.Supply.Asset, p.Transfers
	if refs.Total < cur.last.Offset || len(refs.IDs) != min(limit, refs.Total-cur.last.Offset) ||
		after != nil && (cur.last.Heads != p.Heads || cur.last.Total != refs.Total || cur.last.DeployID != a.TxID) {
		return z, indexapi.ErrChanged
	}
	out := AccountTransferPage{Heads: p.Heads, Supply: *p.Supply, Chain: chain, Total: refs.Total}
	for _, id := range refs.IDs {
		if !chainindex.ValidHash(id) || id == cur.last.TxID {
			return z, indexapi.ErrChanged
		}
		v, err := c.confirmedAction(ctx, s, p.Heads, chain, id)
		if err != nil {
			return z, err
		}
		if v.block.Height < cur.block.Height || v.block.Height == cur.block.Height &&
			(v.block.Hash != cur.block.Hash || v.position <= cur.position) {
			return z, indexapi.ErrChanged
		}
		row, err := v.transfer(s.Rules, a)
		if err != nil {
			return z, err
		}
		if row.Operation == envelope.Burn {
			for _, pay := range row.Payments {
				cur.burned.Add(cur.burned, pay.Amount)
			}
		}
		cur.block, cur.position = v.block, v.position
		cur.last = indexapi.TransferAfter{Instance: s.Instance, Heads: p.Heads, Chain: chain, Ticker: ticker,
			DeployID: a.TxID, TxID: id, Offset: cur.last.Offset + 1, Total: refs.Total}
		out.Rows = append(out.Rows, row)
	}
	burned := p.Supply.Bitcoin.Burned
	if chain == accounteth.Chain {
		burned = p.Supply.Ethereum.Burned
	}
	if cur.burned.Cmp(burned) > 0 || cur.last.Offset == refs.Total && cur.burned.Cmp(burned) != 0 {
		return z, indexapi.ErrChanged
	}
	if cur.last.Offset < refs.Total {
		out.Next = &cur
	}
	return out, ctx.Err()
}

func (v accountAction) transfer(rules account.Rules, a account.Asset) (AccountTransfer, error) {
	var z AccountTransfer
	tx, r := v.tx, v.result
	if !r.Accepted() || tx.Private != nil || r.Private != nil || tx.Basket != nil ||
		!tx.Operation.IsTransfer() && tx.Operation != envelope.Burn {
		return z, indexapi.ErrChanged
	}
	row := AccountTransfer{TxID: tx.TxID, FeePayer: tx.FeePayer, Block: v.block, Position: v.position,
		Operation: tx.Operation, Fee: tx.GasFee}
	// Check gross flows for both the signed parties and the reported
	// changes. A fee sponsor can be distinct from all principal senders.
	payments := tx.Payments
	if tx.Confidential != nil {
		if !tx.Operation.IsTransfer() || len(payments)+len(tx.SplitCredits) != 0 || !r.MatchesC(*tx) {
			return z, indexapi.ErrChanged
		}
		for i := range r.Outcomes {
			e := r.CAt(i)
			if e.DeployID != a.TxID || !e.Transfer.Transparent() {
				continue
			}
			c := e.Transfer
			to := c.To
			if c.Destination != 0 {
				_, lock, err := indexapi.AccountRowLock(&c, tx.Context.Chain)
				if err != nil {
					return z, indexapi.ErrChanged
				}
				to = hex.EncodeToString(lock)
			}
			// Keep the signed list ordinal, even after omitting private
			// receipts and rows for other deployments.
			payments = append(payments, account.Payment{From: c.From, To: to, Output: uint32(i), Ticker: a.Terms.Ticker,
				Amount: c.Public, Precision: a.Terms.Precision, Destination: c.Destination})
		}
	}
	owners := map[string]bool{tx.FeePayer: true}
	for _, pay := range payments {
		if pay.Ticker != a.Terms.Ticker {
			continue
		}
		owners[pay.From] = true
		if pay.Destination == 0 && tx.Operation.IsTransfer() && pay.To != "" {
			owners[pay.To] = true
		}
		row.Payments = append(row.Payments, pay)
	}
	for _, pay := range tx.SplitCredits {
		if pay.Ticker == a.Terms.Ticker {
			if pay.Destination == 0 {
				owners[pay.To] = true
			}
			row.SplitCredits = append(row.SplitCredits, pay)
		}
	}
	if len(row.Payments) == 0 || len(tx.SplitCredits) != 0 && len(row.SplitCredits) == 0 {
		return z, indexapi.ErrChanged
	}
	for _, change := range r.Changes {
		if change.DeployID == a.TxID {
			owners[change.Owner] = true
		}
	}
	for owner := range owners {
		if _, ok := r.PublicFlow(*tx, rules, a, owner); !ok {
			return z, indexapi.ErrChanged
		}
	}
	return row, nil
}
