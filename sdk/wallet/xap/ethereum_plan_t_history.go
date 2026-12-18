//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Requested and GasFee come from the signed instruction. Requested is nil
// for a GAS fee on an operation in other assets. Only TFlow affects this
// owner's balance. Fee is in GAS base units on every asset statement.
type ETHTEntry struct {
	account.TFlow
	TxID, From, To             string   // To is the EIP-1559 recipient.
	Additional                 []string // Later local destinations, one per output.
	Block                      indexapi.TransactionBlock
	Position                   uint32
	Operation                  envelope.Operation
	Requested, GasFee, Minimum *big.Int
	Precision                  uint8
	Accepted                   bool
	FeeFailure                 string
	MatureAt                   uint64
}

// Only signed public T legs belong on a T statement. For the payer
// prefer its authorized debit over a local return of the same asset.
// Actual gross amounts (including self-payments) are checked by PublicFlow.
func (row *ETHTEntry) publicRequest(tx *account.Transaction, owner, ticker string, precision uint8) {
	add := func(n *big.Int, p uint8) {
		if row.Requested == nil {
			row.Requested = new(big.Int)
		}
		row.Requested.Add(row.Requested, n)
		row.Precision = p
	}
	for _, p := range tx.Payments {
		if p.Ticker == ticker && (p.From == owner || p.To == owner) {
			add(p.Amount, p.Precision)
		}
	}
	if !tx.Operation.IsTransfer() {
		return
	}
	if b := tx.Basket; b != nil {
		if len(b.Owners) > 0 && b.Owners[0] == owner {
			for _, u := range b.Move.Debit {
				if u.Ticker == ticker {
					add(u.Amount, u.Precision)
				}
			}
			if row.Requested != nil {
				return
			}
		}
		for i, out := range b.Move.Body.Outputs {
			if out.SpendChain != accounteth.Chain || len(out.PublicAssets) == 0 || hex.EncodeToString(b.Scripts[i]) != owner {
				continue
			}
			for _, u := range out.PublicAssets {
				if u.Ticker == ticker {
					add(u.Amount, u.Precision)
				}
			}
		}
		return
	}
	if tx.Confidential != nil {
		for i := 0; i <= len(tx.CMore); i++ {
			part := tx.CPart(i)
			c := part.Confidential
			if part.Ticker != ticker || c.Public == nil {
				continue
			}
			pays := !c.FromC && c.Input == nil && c.From == owner
			receives := !c.ToC && !c.MOutput && !c.ToF && c.Destination == 0 && c.To == owner
			if pays || receives {
				add(c.Public, precision)
			}
		}
	}
}

type ETHTPage struct {
	Heads            accounteth.Heads
	Ticker, DeployID string
	Rows             []ETHTEntry
	Deposits         []ETHDeposit
	Balance          *indexapi.AccountBalance
	Next             *ETHTCursor
}

type ETHTCursor struct {
	tReplay
	last      indexapi.ETHCursor
	blockHash string
	deposits  []ETHDeposit
}

// ETHTHistory replays one public holding from the address's signed ETH
// attempts. Limit counts source events. An unrelated page may have no
// matching rows. Only the final page returns a reconciled balance.
func (c *IndexClient) ETHTHistory(ctx context.Context, owner [20]byte, ticker string, after *ETHTCursor, limit int) (ETHTPage, error) {
	var z ETHTPage
	if owner == ([20]byte{}) || limit < 1 || limit > indexapi.MaxItems || asset.ValidateTicker(ticker) != nil {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	q.Owner = hex.EncodeToString(owner[:])
	if after != nil && (after.last.Instance != s.Instance || after.last.Owner != q.Owner || after.ticker != ticker) {
		return z, indexapi.ErrRequest
	}
	history, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return z, err
	}
	if after != nil && after.last.Heads != heads {
		return z, indexapi.ErrChanged
	}
	b, err := c.ethBalanceRow(ctx, s, q, ticker, &heads)
	if err != nil {
		return z, err
	}
	depth, err := asset.MintDepth(accounteth.Chain)
	if err != nil {
		return z, err
	}
	cur := ETHTCursor{tReplay: newTReplay(ticker, b.Asset.TxID)}
	if after != nil {
		if after.id != b.Asset.TxID {
			return z, indexapi.ErrChanged
		}
		cur = *after
		cur.tReplay = after.tReplay.clone()
		q.After = &cur.last
	} else {
		cur.deposits, err = c.ethTransfers(ctx, s, history, heads, b, owner)
		if err != nil {
			return z, err
		}
	}
	q.Limit = limit
	out := ETHTPage{Heads: heads, Ticker: ticker, DeployID: cur.id}
	creditThrough := func(height uint64) {
		for len(cur.deposits) != 0 && cur.deposits[0].ETHAt <= height {
			d := cur.deposits[0]
			cur.spendable.Add(cur.spendable, d.Amount)
			out.Deposits = append(out.Deposits, d)
			cur.deposits = cur.deposits[1:]
		}
	}
	visit := func(st ETHAccountStatus, tx *account.Transaction) error {
		e := *st.Event
		creditThrough(e.Height - 1)
		cur.blockHash = e.BlockHash
		if e.Invalid != "" {
			if tx != nil {
				return indexapi.ErrChanged
			}
			return nil
		}
		if tx == nil {
			return indexapi.ErrChanged
		}
		f, ok := e.Result.PublicFlow(*tx, s.Rules, *b.Asset, q.Owner)
		if !ok {
			return indexapi.ErrChanged
		}
		row := ETHTEntry{TFlow: f, TxID: e.TxID, From: e.From, To: e.To, Additional: e.Additional,
			Block: indexapi.TransactionBlock{Height: e.Height, Hash: e.BlockHash}, Position: e.Position,
			Operation: e.Operation, Accepted: e.Result.Accepted(), FeeFailure: e.Result.FeeFailure,
			GasFee: tx.GasFee, Minimum: e.Result.Minimum}
		if tx.Operation == envelope.Mint && tx.Ticker == ticker {
			row.Requested, row.Precision = tx.MintAmount, tx.Precision
			if tx.Confidential != nil {
				row.Requested, row.Precision = b.Asset.Terms.MintAmount, b.Asset.Terms.Precision
			}
			if row.Accepted {
				reg := e.Result.Registration
				if reg == nil || !validAccountAmount(reg.Issued) || reg.Issued.Cmp(b.Asset.Issued) > 0 ||
					row.Requested == nil || reg.Issued.Cmp(row.Requested) < 0 {
					return indexapi.ErrChanged
				}
				prior := *b.Asset
				prior.Issued = new(big.Int).Sub(reg.Issued, row.Requested)
				if !e.Result.MatchesMint(*tx, s.Rules, prior, history) {
					return indexapi.ErrChanged
				}
				if f.Received.Sign() > 0 {
					row.MatureAt = e.Height + depth
				}
			}
		}
		if i := tx.Private; i != nil && row.Accepted && i.Mode != account.SendM &&
			e.Result.Outcomes[0].Ticker == ticker {
			row.Requested, row.Precision = new(big.Int).Set(i.Amount), b.Asset.Terms.Precision
		}
		row.publicRequest(tx, q.Owner, ticker, b.Asset.Terms.Precision)
		if !cur.apply(f, e.Height, row.MatureAt) {
			return indexapi.ErrChanged
		}
		feeOwner := ticker == "gas" && tx.FeePayer == q.Owner
		if feeOwner && row.FeeFailure == "insufficient spendable T GAS" && cur.spendable.Cmp(tx.GasFee) >= 0 {
			return indexapi.ErrChanged
		}
		if row.Requested != nil || feeOwner {
			out.Rows = append(out.Rows, row)
		}
		return nil
	}
	page, err := c.readETHHistory(ctx, s, q, cur.blockHash, visit)
	if err != nil {
		return z, err
	}
	if page.Heads != heads {
		return z, indexapi.ErrChanged
	}
	if page.Next != nil {
		cur.last = *page.Next
		out.Next = &cur
	} else {
		creditThrough(heads.Ethereum.Height)
		total := cur.balance(heads.Ethereum.Height)
		if total.Spendable.Cmp(b.Spendable) != 0 || total.Immature.Cmp(b.Immature) != 0 {
			return z, indexapi.ErrChanged
		}
		out.Balance = &total
	}
	return out, nil
}
