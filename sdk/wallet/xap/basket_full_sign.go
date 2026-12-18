//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"context"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// This is a short-lived private witness. Never attach it to an ETH draft,
// a signed carrier, a wallet hold or an Indexer request.
type fullWitness struct {
	payer    string
	debits   []txcore.BasketCDraft
	invoices map[int][]byte
	spends   map[envelope.OutPoint]txcore.BasketSpend
	plans    map[int]txcore.BasketReceipt
}

func (p *fullWitness) clear() {
	clear(p.debits)
	clear(p.spends)
	clear(p.plans)
	clear(p.invoices)
}

func (p *fullWitness) spend(ctx context.Context, c *IndexClient, s indexapi.AccountStatus, h accounteth.Heads, v txcore.View, k *PersonalKeys, coin account.BasketCoin) (txcore.SemiOpening, error) {
	var z txcore.SemiOpening
	if coin.MatureAt > v.Height {
		return txcore.SemiOpening{}, indexapi.ErrNotReady
	}
	dest, err := k.Recipient()
	if err != nil {
		return z, err
	}
	o, err := c.openAccountF(ctx, s, h, v, coin, k.ViewSecret, dest.Owner)
	if err != nil {
		return z, err
	}
	if p.spends == nil {
		p.spends = make(map[envelope.OutPoint]txcore.BasketSpend)
	}
	row := fullEntries(o)
	p.spends[coin.Previous.ID] = txcore.BasketSpend{Seed: o.Seed, Secret: k.SpendSecret, Assets: row.Assets}
	clear(o.Seed[:])
	return row, nil
}

func (p *fullWitness) receipt(t *txcore.TieredTransfer, target uint32, to PersonalRecipient, entries []txcore.SemiEntry) error {
	dest := txcore.Recipient{View: to.ViewPublicKey, OwnerRoot: to.Owner}
	if to.Universe != t.Context.Universe || dest.Validate() != nil || len(entries) == 0 {
		return indexapi.ErrRequest
	}
	for _, a := range entries {
		if len(a.Name.Ticker) > 16 || a.Amount == nil || a.Amount.Sign() <= 0 || a.Amount.BitLen() > 128 {
			return indexapi.ErrRequest
		}
	}
	seed, err := nativeOpening(uint32(len(t.Outputs)))
	if err != nil {
		return err
	}
	defer clear(seed.Seed[:])
	if p.plans == nil {
		p.plans = make(map[int]txcore.BasketReceipt)
	}
	p.plans[len(t.Outputs)] = txcore.BasketReceipt{Recipient: dest, Seed: seed.Seed, Assets: entries}
	t.Outputs = append(t.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierFullyHidden, SpendChain: target})
	return nil
}

// Reuse the same physical M openings and F authorizations in either
// direction. The existing basket draft assigns every group by ordinal.
func (p *fullWitness) prove(set *txcore.SemiVerifiers, v txcore.View, t txcore.TieredTransfer, prev []txcore.SemiPrevious, spends map[envelope.OutPoint]txcore.SemiOpening, openings []txcore.SemiOpening, vouts []uint32, grant, sender [32]byte, mint, burn bool) ([]byte, []byte, error) {
	q := txcore.AccountFDraft{Transfer: t, COwner: p.payer, CDebits: p.debits, Invoices: p.invoices, Previous: prev, Vouts: vouts, Grant: grant, Mint: mint, Burn: burn,
		Spends: make([]txcore.BasketSpend, len(prev)), Receipts: make([]*txcore.BasketReceipt, len(t.Outputs))}
	defer clear(q.Spends)
	for i, in := range prev {
		switch in.Output.Tier {
		case txcore.TierFullyHidden:
			q.Spends[i] = p.spends[in.ID]
		case txcore.TierAssetHidden:
			o := spends[in.ID]
			q.Spends[i] = txcore.BasketSpend{Seed: o.Seed, Assets: o.Assets}
		}
	}
	for i, plan := range p.plans {
		q.Receipts[i] = &plan
	}
	for _, o := range openings {
		out := t.Outputs[o.Index]
		if out.Tier != txcore.TierAssetHidden {
			return nil, nil, indexapi.ErrRequest
		}
		q.Receipts[o.Index] = &txcore.BasketReceipt{Seed: o.Seed, Recipient: txcore.Recipient{View: out.EncryptionKey}, Assets: o.Assets}
	}
	defer func() {
		for _, r := range q.Receipts {
			if r != nil {
				clear(r.Seed[:])
			}
		}
	}()
	return set.ProveAccountF(v, q, sender)
}
