package xap

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

var ErrBTCAccountPreflight = errors.New("Bitcoin XAP account preflight rejected")

// The same business checks apply before releasing signed bytes and to a
// history-backed preview. Only spendable funds at Head are available.
func (c *IndexClient) preflightBTCAccount(ctx context.Context, status indexapi.AccountStatus, tx account.Transaction,
	verifier account.MVerifier, history *account.MView) error {
	// A nil owner set selects the registration only. Never offset a
	// payer's debit with this transaction's incoming funds.
	needed := make(map[string]map[string]bool)
	require := func(ticker, owner string) {
		if needed[ticker] == nil {
			needed[ticker] = make(map[string]bool)
		}
		needed[ticker][owner] = true
	}
	if tx.Terms != nil {
		needed[tx.Terms.Ticker] = nil
	}
	if tx.Ticker != "" {
		needed[tx.Ticker] = nil
	}
	if tx.GasFee.Sign() > 0 {
		require("gas", tx.FeePayer)
	}
	for _, item := range tx.Payments {
		if item.From == "" {
			return indexapi.ErrRequest
		}
		require(item.Ticker, item.From)
	}
	view := account.StateView{Assets: make(map[string]account.Asset), Balances: make(map[account.Holding]*big.Int)}
	q := indexapi.AccountQuery{HostQuery: status.HostQuery, Head: status.Head}
	// A joint transfer has individually authenticated payers and no
	// single From. It must carry a pinned history verifier.
	if m := tx.Private; m != nil && (verifier == nil || verifier.Profile() != status.Rules.MProfile ||
		m.From != tx.FeePayer && (m.From != "" || history == nil)) {
		return indexapi.ErrInstance
	}
	if history != nil {
		if tx.Private == nil || tx.Private.Mode.CreditOnly() || history.Verifier != verifier {
			return indexapi.ErrRequest
		}
		view.Private = history
	} else if m := tx.Private; m != nil {
		var reg []account.Asset
		var err error
		if !m.Mode.IsMint() {
			reg, err = c.accountRegistry(ctx, status)
			if err != nil {
				return err
			}
		}
		mv := &account.MView{Verifier: verifier, Registry: reg}
		if !m.Mode.CreditOnly() {
			mv.Source, err = c.accountMState(ctx, status, m.From)
			if err != nil {
				return err
			}
			mv.Reference = mv.Source
			if m.Ref != mv.Source.Ref {
				rq := q
				rq.TxID = m.Ref
				page, err := c.AccountRead(ctx, indexapi.AccountTxPath, rq)
				if err != nil {
					return err
				}
				ref := page.Events[0].Result.Private.State(m.From)
				if ref == nil {
					return ErrBTCAccountPreflight
				}
				mv.Reference = *ref
			}
		}
		if m.Mode != account.ToT {
			mv.Target, err = c.accountMState(ctx, status, m.To)
			if err != nil {
				return err
			}
		}
		if m.Mode == account.ToM && uint64(m.Index) < uint64(len(reg)) {
			require(reg[m.Index].Terms.Ticker, m.From)
		}
		view.Private = mv
	}
	for ticker, owners := range needed {
		q.Ticker = ticker
		page, err := c.AccountRead(ctx, indexapi.AccountAssetPath, q)
		if errors.Is(err, indexapi.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		a := *page.Asset
		view.Assets[ticker] = a
		for owner := range owners {
			balanceQuery := q
			balanceQuery.Owner, balanceQuery.Limit = owner, 2
			balances, err := c.AccountRead(ctx, indexapi.AccountBalancePath, balanceQuery)
			if err != nil {
				return err
			}
			if len(balances.Balances) > 1 || balances.Next != "" {
				return indexapi.ErrRequest
			}
			if len(balances.Balances) == 1 {
				b := balances.Balances[0]
				if b.DeployID != a.TxID {
					return indexapi.ErrRequest
				}
				view.Balances[account.Holding{Owner: owner, DeployID: a.TxID}] = b.Spendable
			}
		}
	}
	gas := view.Assets["gas"]
	if tx.Nonce != nil && gas.TxID == status.Rules.GasTxID && gas.Issuer == tx.FeePayer {
		used, err := c.btcGasNonceUsed(ctx, status, tx.FeePayer, *tx.Nonce)
		if err != nil {
			return err
		}
		view.GasNonceUsed = used
	}
	result, err := account.Evaluate(tx, view, status.Rules)
	if err != nil {
		return err
	}
	if result.FeeFailure != "" {
		return fmt.Errorf("%w: %s", ErrBTCAccountPreflight, result.FeeFailure)
	}
	for _, outcome := range result.Outcomes {
		if outcome.Reason != "" {
			return fmt.Errorf("%w: %s", ErrBTCAccountPreflight, outcome.Reason)
		}
	}
	if !result.Accepted() {
		return ErrBTCAccountPreflight
	}
	return nil
}

func (c *IndexClient) btcGasNonceUsed(ctx context.Context, status indexapi.AccountStatus, payer string, nonce uint64) (bool, error) {
	q := indexapi.AccountQuery{HostQuery: status.HostQuery, Head: status.Head, Owner: payer, Ticker: "gas", Limit: indexapi.MaxItems}
	seen := make(map[string]bool)
	for {
		page, err := c.AccountRead(ctx, indexapi.AccountHistoryPath, q)
		if err != nil {
			return false, err
		}
		for _, event := range page.Events {
			used := event.Result.GasNonce
			if used != nil && event.FeePayer == payer {
				registration := event.Result.Registration
				if event.Operation != envelope.Mint || registration == nil || registration.TxID != status.Rules.GasTxID || !event.Result.Accepted() {
					return false, indexapi.ErrRequest
				}
				if *used == nonce {
					return true, nil
				}
			}
		}
		if page.Next == "" {
			return false, nil
		}
		if seen[page.Next] {
			return false, indexapi.ErrRequest
		}
		seen[page.Next], q.After = true, page.Next
	}
}
