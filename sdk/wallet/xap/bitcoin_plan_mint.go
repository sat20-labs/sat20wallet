//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"fmt"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
)

// BTCMintQuote describes one whole batch at Height. Opening is the
// deployment maturity boundary, independent of the signed mint window.
type BTCMintQuote struct {
	Heads           accounteth.Heads
	Asset           account.Asset
	Opening, Height uint64
	Amount, Minimum *big.Int
}

// BTCMintBatch checks the next block against the signed deployment and
// current issuance. The prospective last input's address stays local.
// A quote neither reserves supply nor authorizes a fee exemption. Signing
// still checks the actual inputs, T GAS and any fixed GAS batch nonce.
func (c *IndexClient) BTCMintBatch(ctx context.Context, payer, ticker string) (BTCMintQuote, error) {
	var z BTCMintQuote
	owner, s, q, err := c.planBTCAddress(ctx, payer)
	if err != nil {
		return z, err
	}
	supply, heads, err := c.accountSupply(ctx, s, q, ticker)
	if err != nil {
		return z, err
	}
	a := supply.Asset
	t := a.Terms
	chain, err := t.MintChainFor(s.Chain)
	tier := t.MintOutputTier()
	if err != nil || chain != s.Chain || s.Rules.CheckIssuance(t, a.Height) != nil {
		return z, indexapi.ErrUnsupported
	}
	if t.SelfMint && a.Issuer != owner {
		return z, fmt.Errorf("%w: unauthorized SelfMint", ErrBTCAccountPreflight)
	}
	height := heads.Bitcoin.Height + 1
	mature, err := asset.MintMature(chain, a.Height, height)
	if err != nil {
		return z, err
	}
	if !mature || t.MintWindow && height < uint64(t.MintStart) {
		return z, indexapi.ErrNotReady
	}
	depth, err := asset.MintDepth(chain)
	if err != nil {
		return z, err
	}
	quote := BTCMintQuote{Heads: heads, Asset: a, Opening: a.Height + depth, Height: height}
	if ticker == "gas" {
		// accountSupply verified the pinned GAS registration and its terms.
		quote.Amount, err = t.MintQuantity(a.Issued)
		quote.Minimum = new(big.Int)
	} else {
		quote.Amount, err = t.MintBatchAt(s.Chain, chain, height, tier, a.Issued)
		if err == nil {
			quote.Minimum, err = s.Rules.BatchMinimum(chain, height, tier)
		}
	}
	if err != nil {
		return z, fmt.Errorf("%w: %v", ErrBTCAccountPreflight, err)
	}
	return quote, ctx.Err()
}

// Recheck the signed authorization, terms, height and fee for this event.
// The replay separately derives cumulative issuance in canonical order.
func checkMintOriginal(s indexapi.AccountStatus, e indexapi.AccountEvent, tx account.Transaction) bool {
	a := e.Result.Registration
	if a == nil || !validAccountAmount(a.Issued) || !validAccountAmount(tx.MintAmount) || a.Issued.Cmp(tx.MintAmount) < 0 {
		return false
	}
	prior := *a
	prior.Issued = new(big.Int).Sub(a.Issued, tx.MintAmount)
	return e.Result.MatchesMint(tx, s.Rules, prior, nil)
}
