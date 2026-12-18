//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"reflect"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

type BTCTEntry struct {
	account.TFlow
	TxID      string
	Block     indexapi.Frontier
	Position  uint32
	Operation envelope.Operation
	Accepted  bool
	MatureAt  uint64
}

type BTCTPage struct {
	Heads    accounteth.Heads
	Ticker   string
	DeployID string
	Rows     []BTCTEntry
	Deposits []BTCDeposit
	Incoming []BTCDeposit
	Balance  *indexapi.AccountBalance
	Next     *BTCTCursor
}

// Only the existing history seek key leaves the wallet. Pending mint
// amounts are immutable and grouped by their first spendable height.
type BTCTCursor struct {
	tReplay
	heads                 accounteth.Heads
	instance, owner, seek string
	block                 indexapi.Frontier
	position              uint32
	deposits              []BTCDeposit
}

// BTCTHistory rebuilds a public balance from signed BTC account actions.
// Sent and Received exclude the owner's separate GAS fee. Only the last
// page provides a balance, after reconciliation with both ledger buckets.
func (c *IndexClient) BTCTHistory(ctx context.Context, address, ticker string, after *BTCTCursor, limit int) (BTCTPage, error) {
	var z BTCTPage
	_, external := asset.RuneID(ticker)
	if limit < 1 || limit > indexapi.MaxItems || asset.ValidateTicker(ticker) != nil && !external {
		return z, indexapi.ErrRequest
	}
	owner, s, q, err := c.planBTCAddress(ctx, address)
	if err != nil {
		return z, err
	}
	if after != nil && (after.instance != s.Instance || after.owner != owner || after.ticker != ticker || after.seek == "") {
		return z, indexapi.ErrRequest
	}
	history, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return z, err
	}
	if after != nil && after.heads != heads {
		return z, indexapi.ErrChanged
	}
	query := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Ticker: ticker}
	reg, err := c.AccountRead(ctx, indexapi.AccountAssetPath, query)
	if err != nil {
		return z, err
	}
	cur := BTCTCursor{heads: heads, instance: s.Instance, owner: owner, tReplay: newTReplay(ticker, reg.Asset.TxID)}
	if after != nil {
		if after.id != reg.Asset.TxID {
			return z, indexapi.ErrChanged
		}
		cur = *after
		cur.tReplay = after.tReplay.clone()
	} else if !external {
		cur.deposits, err = c.btcTransfers(ctx, s, history, heads, *reg.Asset, owner)
		if err != nil {
			return z, err
		}
	}
	query.Owner, query.Limit, query.After = owner, limit, cur.seek
	page, err := c.AccountRead(ctx, indexapi.AccountHistoryPath, query)
	if err != nil {
		return z, err
	}
	if len(page.Events) == 0 && (page.Next != "" || after != nil) || page.Next != "" && page.Next == cur.seek {
		return z, indexapi.ErrChanged
	}
	depth, err := asset.MintDepth(s.Chain)
	if err != nil {
		return z, err
	}
	out := BTCTPage{Heads: heads, Ticker: ticker, DeployID: cur.id}
	creditThrough := func(height uint64) {
		for len(cur.deposits) != 0 && cur.deposits[0].BTCAt <= height {
			d := cur.deposits[0]
			cur.spendable.Add(cur.spendable, d.Amount)
			out.Deposits = append(out.Deposits, d)
			cur.deposits = cur.deposits[1:]
		}
	}
	for _, e := range page.Events {
		if e.Block.Height < cur.block.Height || e.Block.Height == cur.block.Height &&
			(e.Block != cur.block || e.Position <= cur.position) {
			return z, indexapi.ErrChanged
		}
		status, fact, err := c.btcTransaction(ctx, s, q.ReplayEpoch, e.TxID, &heads)
		if err != nil {
			return z, err
		}
		if fact == nil || !reflect.DeepEqual(status.Host.Event, &e) {
			return z, indexapi.ErrChanged
		}
		flow, ok := e.Result.PublicFlow(*fact, s.Rules, *reg.Asset, owner)
		if !ok {
			return z, indexapi.ErrChanged
		}
		row := BTCTEntry{TFlow: flow, TxID: e.TxID, Block: e.Block, Position: e.Position,
			Operation: e.Operation, Accepted: e.Result.Accepted()}
		if e.Operation == envelope.Mint && flow.Received.Sign() > 0 {
			row.MatureAt = fact.Height + depth
		}
		if fact.Height > 0 {
			creditThrough(fact.Height - 1)
		}
		if !cur.apply(flow, fact.Height, row.MatureAt) {
			return z, indexapi.ErrChanged
		}
		cur.block, cur.position = row.Block, row.Position
		// The underlying address index also includes private recipients
		// and payments whose GAS was paid by someone else.
		if flow.Sent.Sign() != 0 || flow.Received.Sign() != 0 || e.FeePayer == owner {
			out.Rows = append(out.Rows, row)
		}
	}
	if page.Next != "" {
		cur.seek = page.Next
		out.Next = &cur
	} else {
		query.After, query.Limit = "", 2
		rows, err := c.AccountRead(ctx, indexapi.AccountBalancePath, query)
		if err != nil {
			return z, err
		}
		creditThrough(heads.Bitcoin.Height)
		b := cur.balance(heads.Bitcoin.Height)
		if rows.Next != "" || len(rows.Balances) > 1 ||
			len(rows.Balances) == 0 && (b.Spendable.Sign() != 0 || b.Immature.Sign() != 0) {
			return z, indexapi.ErrChanged
		}
		if len(rows.Balances) == 1 {
			got := rows.Balances[0]
			if got.DeployID != b.DeployID || got.Spendable.Cmp(b.Spendable) != 0 || got.Immature.Cmp(b.Immature) != 0 {
				return z, indexapi.ErrChanged
			}
		}
		out.Balance = &b
		out.Incoming = cur.deposits
	}
	// Close even an empty history with a read pinned to all three heads
	// and the replay epoch, after the BTC-only account queries.
	if err := c.checkBTCDeployment(ctx, s, heads, reg.Asset); err != nil {
		return z, err
	}
	return out, nil
}
