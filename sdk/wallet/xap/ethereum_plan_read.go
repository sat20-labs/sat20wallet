//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"slices"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

func ethRowValid(row indexapi.ETHRow, t string, rules account.Rules, heads accounteth.Heads) bool {
	if row.Ticker != t {
		return false
	}
	a := row.Asset
	if a == nil {
		return row.Spendable == nil && row.Immature == nil && row.Due == nil
	}
	if a.Terms.Ticker != t || !chainindex.ValidHash(a.TxID) || a.Height > heads.Bitcoin.Height ||
		a.Terms.Supply == nil || a.Terms.MintAmount == nil || a.Terms.MintAmount.Sign() <= 0 ||
		a.Terms.Precision > asset.MaxNativePrecision || t == "gas" && (a.TxID != rules.GasTxID || a.Terms.Precision != rules.GasPrecision) {
		return false
	}
	for _, n := range []*big.Int{a.Issued, row.Spendable, row.Immature, row.Due} {
		if n == nil || n.Sign() < 0 || n.BitLen() > 128 {
			return false
		}
	}
	supply, err := a.Terms.EffectiveSupply()
	return err == nil && a.Issued.Cmp(supply) <= 0 && row.Due.Cmp(row.Immature) <= 0 &&
		new(big.Int).Add(row.Spendable, row.Immature).Cmp(a.Issued) <= 0
}

// Use the existing ordinary-account check for every extra recipient
// without sending the proposed baskets or collecting a second view.
func (c *IndexClient) checkETHRecipients(ctx context.Context, q indexapi.PlanViewRequest, h accounteth.Heads, tx account.Transaction) error {
	return c.checkETHAdditional(ctx, q, h, accounteth.AdditionalOwners(tx))
}

func (c *IndexClient) checkETHAdditional(ctx context.Context, q indexapi.PlanViewRequest, h accounteth.Heads, owners []string) error {
	if len(owners) == 0 {
		return nil
	}
	seen := map[string]bool{q.Owner: true, q.To: true}
	q.FeeFacts = false
	q.Tickers = []string{"gas"}
	for _, owner := range owners {
		if seen[owner] {
			continue
		}
		q.To = owner
		if _, err := c.readPlanView(ctx, q, &h); err != nil {
			return err
		}
		seen[owner] = true
	}
	return nil
}

// The SDK queries terms, eligibility and spendable balances. It never
// sends the proposed quantities, fee, nonce or unsigned transaction.
func (c *IndexClient) PreviewETH(ctx context.Context, i accounteth.Instruction, from, to [20]byte) (accounteth.Preview, error) {
	var out accounteth.Preview
	s, q, err := c.planRead(ctx)
	if err != nil {
		return out, err
	}
	x := envelope.Context{Universe: s.Rules.Bitcoin.Universe, Chain: accounteth.Chain}
	raw, err := accounteth.Encode(x, i, s.MaxActionBytes)
	if err != nil {
		return out, err
	}
	h, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return out, err
	}
	tx, err := accounteth.Resolve(x, raw, from, to, sha256.Sum256(raw), heads.Ethereum.Height+1, s.MaxActionBytes)
	if err != nil {
		return out, err
	}
	q.Owner, q.To = tx.FeePayer, hex.EncodeToString(to[:])
	if err := c.checkETHRecipients(ctx, q, heads, tx); err != nil {
		return out, err
	}
	names := []string{"gas"}
	if tx.Ticker != "" {
		names = append(names, tx.Ticker)
	}
	for _, p := range tx.Payments {
		names = append(names, p.Ticker)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	view := account.StateView{Assets: make(map[string]account.Asset), Balances: make(map[account.Holding]*big.Int)}
	for len(names) > 0 {
		n := min(len(names), indexapi.MaxItems)
		q.Tickers = names[:n]
		p, err := c.readPlanView(ctx, q, &heads)
		if err != nil {
			return out, err
		}
		for j, row := range p.Rows {
			if !ethRowValid(row, names[j], s.Rules, heads) {
				return out, indexapi.ErrChanged
			}
			if row.Asset == nil {
				continue
			}
			if err := c.checkBTCDeployment(ctx, s, heads, row.Asset); err != nil {
				return out, err
			}
			view.Assets[row.Ticker] = *row.Asset
			key := account.Holding{Owner: q.Owner, DeployID: row.Asset.TxID}
			if view.Balances[key] != nil {
				return out, indexapi.ErrChanged
			}
			view.Balances[key] = new(big.Int).Add(row.Spendable, row.Due)
		}
		names = names[n:]
	}
	result, err := account.EvaluateETH(tx, view, s.Rules, h)
	if err != nil {
		return out, err
	}
	return accounteth.Preview{Heads: heads, Context: x, MaxBytes: s.MaxActionBytes, Result: result}, ctx.Err()
}

// ETHMintStart returns the first possible Ethereum height under the
// deployment maturity rule. Supply, the issuer's window and spendable
// fees still apply at inclusion. No payment intent or address is needed.
func (c *IndexClient) ETHMintStart(ctx context.Context, ticker string) (uint64, accounteth.Heads, error) {
	var z accounteth.Heads
	s, q, err := c.planRead(ctx)
	if err != nil {
		return 0, z, err
	}
	a, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{
		HostQuery: s.HostQuery, Head: s.Head, Ticker: ticker,
	})
	if err != nil {
		return 0, z, err
	}
	if a.Asset == nil || a.Asset.Terms.Ticker != ticker || a.Asset.Height < s.StartHeight || a.Asset.Height > uint64(s.Head.Height) {
		return 0, z, indexapi.ErrChanged
	}
	h, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return 0, z, err
	}
	if err := c.checkBTCDeployment(ctx, s, heads, a.Asset); err != nil {
		return 0, z, err
	}
	return ethOpening(ctx, s, h, heads, *a.Asset)
}

func ethOpening(ctx context.Context, s indexapi.AccountStatus, h *chainview.History, heads accounteth.Heads, asset account.Asset) (uint64, accounteth.Heads, error) {
	var z accounteth.Heads
	chain, err := asset.Terms.MintChainFor(s.Chain)
	if err != nil || chain != accounteth.Chain || asset.Terms.SelfMint {
		return 0, z, indexapi.ErrUnsupported
	}
	for _, a := range h.Chains() {
		if a.Start > heads.Native.Height {
			return 0, z, indexapi.ErrNotReady
		}
	}
	start, known, err := h.MintStart(s.Chain, chain, asset.Height)
	if err != nil {
		return 0, z, err
	}
	if !known {
		return 0, z, indexapi.ErrNotReady
	}
	return start, heads, ctx.Err()
}

// ETHMintQuote is for the next ETH block only. Opening is the deployment
// maturity boundary. The signed window and remaining whole batches are
// checked separately. No host or T GAS funds are implied.
type ETHMintQuote struct {
	Heads           accounteth.Heads
	Asset           account.Asset
	Opening, Height uint64
	Amount, Minimum *big.Int
}

// ETHMintBatch checks eligibility without sending a payer, recipient or
// intent. PreviewETH still checks both accounts and spendable ETH-chain GAS.
func (c *IndexClient) ETHMintBatch(ctx context.Context, ticker string) (ETHMintQuote, error) {
	var z ETHMintQuote
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	supply, heads, err := c.accountSupply(ctx, s, q, ticker)
	if err != nil {
		return z, err
	}
	h, pinned, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return z, err
	}
	if pinned != heads {
		return z, indexapi.ErrChanged
	}
	a := supply.Asset
	opening, _, err := ethOpening(ctx, s, h, heads, a)
	if err != nil {
		return z, err
	}
	height := heads.Ethereum.Height + 1
	if height < opening || a.Terms.MintWindow && height < uint64(a.Terms.MintStart) {
		return z, indexapi.ErrNotReady
	}
	tier := a.Terms.MintOutputTier()
	if s.Rules.CheckIssuance(a.Terms, a.Height) != nil {
		return z, indexapi.ErrUnsupported
	}
	batch, err := a.Terms.MintBatchAt(s.Chain, accounteth.Chain, height, tier, a.Issued)
	if err != nil {
		return z, err
	}
	fee, err := s.Rules.BatchMinimum(accounteth.Chain, height, tier)
	if err != nil {
		return z, err
	}
	return ETHMintQuote{Heads: heads, Asset: a, Opening: opening, Height: height, Amount: batch, Minimum: fee}, ctx.Err()
}

func (c *IndexClient) ETHBalance(ctx context.Context, owner [20]byte, ticker string) (indexapi.AccountBalance, error) {
	var z indexapi.AccountBalance
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	q.Owner = hex.EncodeToString(owner[:])
	row, err := c.ethBalanceRow(ctx, s, q, ticker, nil)
	if err != nil {
		return z, err
	}
	return indexapi.AccountBalance{Ticker: ticker, DeployID: row.Asset.TxID, Spendable: row.Spendable, Immature: row.Immature}, nil
}

func (c *IndexClient) ethBalanceRow(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest,
	ticker string, heads *accounteth.Heads) (indexapi.ETHRow, error) {
	var z indexapi.ETHRow
	q.Tickers = []string{ticker}
	p, err := c.accountPlanView(ctx, s, q, heads)
	if err != nil {
		return z, err
	}
	row := p.Rows[0]
	if !ethRowValid(row, ticker, s.Rules, p.Heads) {
		return z, indexapi.ErrChanged
	}
	if row.Asset == nil {
		return z, indexapi.ErrNotFound
	}
	if err := c.checkBTCDeployment(ctx, s, p.Heads, row.Asset); err != nil {
		return z, err
	}
	return row, nil
}

func (c *IndexClient) ETHEvent(ctx context.Context, txid string) (indexapi.ETHEvent, error) {
	var z indexapi.ETHEvent
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	q.TxID = txid
	p, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return z, err
	}
	e := *p.Event
	if e.TxID != txid || !validETHEvent(e, p.Heads, s.Rules) {
		return z, indexapi.ErrChanged
	}
	return e, nil
}
