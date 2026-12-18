//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type cSpend struct {
	// Borrowed for a joint payment, cleared by the enclosing team.
	holder   *PersonalKeys
	registry txcore.View
	coin     *account.BasketCoin
	input    txcore.BasketSpend
}

func (p *cSpend) signer(primary *PersonalKeys) *PersonalKeys {
	if p.holder != nil {
		return p.holder
	}
	return primary
}

func (p *cSpend) clear() {
	clear(p.input.Seed[:])
	clear(p.input.Secret[:])
	p.input.Assets = nil
	p.holder = nil
}

// Other assets need not be payees. Even a one-entry return can
// come from a payment in another denomination. Resolve the same public
// registry once per transaction without querying any hidden ticker.
func (p *cSpend) selectCoin(ctx context.Context, c *IndexClient, status indexapi.AccountStatus, heads accounteth.Heads, state *account.StateView, v *txcore.View, row *account.CTransfer, coin account.BasketCoin) error {
	in := row.Input
	if in == nil || !coin.ValidTier(in.Full) || coin.Previous.ID != in.Point || coin.SpentBy != "" || coin.MatureAt > v.Height ||
		coin.Height >= v.Height || !in.Full && coin.Owner != row.From {
		return indexapi.ErrRequest
	}
	count := coin.Previous.Output.EntryCount
	if in.Full {
		count = coin.Previous.Full.Entries
	}
	if count < 1 {
		return indexapi.ErrRequest
	}
	if v.NativeAssets == nil {
		facts, book, err := c.basketRegistry(ctx, status, heads, v.Context, v.Height)
		if err != nil {
			return err
		}
		for name, a := range state.Assets {
			if facts.Assets[name].TxID != a.TxID {
				return indexapi.ErrChanged
			}
			// Keep the account ledger's own issuance at this position.
			facts.Assets[name] = a
		}
		state.Assets, *v = facts.Assets, book
	}
	if state.Coins == nil {
		state.Coins = make(map[envelope.OutPoint]account.BasketCoin)
	}
	if _, exists := state.Coins[in.Point]; exists {
		return indexapi.ErrRequest
	}
	p.registry = *v
	p.coin = &coin
	state.Coins[in.Point] = coin
	return nil
}

func (p *cSpend) openFull(ctx context.Context, c *IndexClient, status indexapi.AccountStatus, heads accounteth.Heads, v txcore.View, k *PersonalKeys) error {
	var f fullWitness
	defer f.clear()
	if _, err := f.spend(ctx, c, status, heads, v, k, *p.coin); err != nil {
		return err
	}
	p.input = f.spends[p.coin.Previous.ID]
	return nil
}

func (p *cSpend) allocate(row *account.CTransfer, ticker string, q *big.Int) error {
	if p.coin == nil {
		return nil
	}
	var available *big.Int
	for _, a := range p.input.Assets {
		if a.Amount == nil || a.Amount.Sign() <= 0 {
			return indexapi.ErrRequest
		}
		if a.Name.Ticker == ticker {
			available = a.Amount
		}
	}
	if available == nil || q == nil || q.Sign() <= 0 || available.Cmp(q) < 0 {
		return indexapi.ErrRequest
	}
	change := len(p.input.Assets) > 1 || available.Cmp(q) > 0
	row.MOutput = change && !row.Input.Full
	row.FChange = change && row.Input.Full
	return nil
}

func (p *cSpend) prove(prover *txcore.CProver, st txcore.CStatement, opening txcore.COpening, q *big.Int, k *PersonalKeys, to *PersonalRecipient) (txcore.CReceipt, error) {
	k = p.signer(k)
	if to != nil {
		dest := txcore.Recipient{View: to.ViewPublicKey, OwnerRoot: to.Owner}
		if p.coin != nil || to.Universe != st.Context.Universe || dest.Validate() != nil {
			return txcore.CReceipt{}, indexapi.ErrRequest
		}
		return prover.ProveToF(st, opening, q, k.SenderRecovery, dest)
	}
	if p.coin == nil {
		return prover.Prove(st, opening, q, k.SenderRecovery)
	}
	var change *txcore.Recipient
	if st.Semi != nil && p.coin.Previous.Full != nil {
		to, err := CompactRecipient(k)
		if err != nil {
			return txcore.CReceipt{}, err
		}
		change = &to
	}
	return prover.ProveFromBasket(p.registry, st, p.input, q, k.SenderRecovery, change)
}
