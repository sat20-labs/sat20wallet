//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BasketCFunds describes an explicit account deduction, in ascending
// ticker order. Verifier is the pinned C key for opening earlier payments.
type BasketCFunds struct {
	Assets   []txcore.TieredPublicAsset
	Verifier txcore.CVerifier `json:"-"`
}

func (*BasketCFunds) String() string   { return "<XAP C principal>" }
func (*BasketCFunds) GoString() string { return "<XAP C principal>" }

func (p *fullWitness) fundC(rules account.Rules, d *BasketCFunds, owner string, state account.StateView, read func(string) (cReplay, error)) error {
	if owner == "" || len(d.Assets) == 0 || rules.CKey == "" || rules.UseC(d.Verifier) != nil {
		return indexapi.ErrRequest
	}
	last := ""
	for _, u := range d.Assets {
		a, ok := state.Assets[u.Ticker]
		if !ok || u.Ticker <= last || a.Terms.Precision != u.Precision || u.Amount == nil || u.Amount.Sign() <= 0 || u.Amount.BitLen() > 128 {
			return indexapi.ErrRequest
		}
		last = u.Ticker
		r, err := read(u.Ticker)
		if err != nil {
			return err
		}
		h := account.Holding{Owner: owner, DeployID: a.TxID}
		if r.opening.Amount.Cmp(u.Amount) < 0 || state.Commitments[h] != r.point {
			return indexapi.ErrRequest
		}
		p.debits = append(p.debits, txcore.BasketCDraft{Ticker: u.Ticker, Opening: r.opening, Amount: new(big.Int).Set(u.Amount)})
	}
	p.payer = owner
	return nil
}

// Do not silently convert an oversized account debit to private
// change. Only selected M/F predecessors may supply that remainder.
func basketChangeCovered(left []txcore.SemiEntry, spends map[envelope.OutPoint]txcore.SemiOpening) bool {
	principal := make(basketAmounts)
	for _, o := range spends {
		if principal.collect(o.Assets) != nil {
			return false
		}
	}
	return principal.allocate(left) == nil
}

// Only the public point is needed for a settlement preview. The same
// reads also pin the terminal point when restoring a C account.
func (c *IndexClient) btcCPoint(ctx context.Context, s btcBasketSession, owner, ticker string) ([32]byte, error) {
	q := indexapi.AccountQuery{HostQuery: s.status.HostQuery, Head: s.status.Head, Owner: owner, Ticker: ticker, Limit: 1}
	q.CBalance = true
	p, err := c.AccountRead(ctx, indexapi.AccountBalancePath, q)
	if err != nil {
		return [32]byte{}, err
	}
	if p.CPoint == nil {
		return [32]byte{}, indexapi.ErrChanged
	}
	if _, err = encryption.DecodePoint(*p.CPoint, true); err != nil {
		return [32]byte{}, err
	}
	s.state.Commitments[account.Holding{Owner: owner, DeployID: s.state.Assets[ticker].TxID}] = *p.CPoint
	return *p.CPoint, nil
}

// ETH uses the address page for both T and C. Resolve its deployment
// against the same BTC branch, then use only the ETH-local balance.
func (c *IndexClient) ethCRow(ctx context.Context, s ethBasketSession, owner, ticker string) ([32]byte, error) {
	var z [32]byte
	q := s.read
	q.Owner = owner
	row, err := c.ethBalanceRow(ctx, s.status, q, ticker, &s.heads)
	if err != nil {
		return z, err
	}
	prior, known := s.state.Assets[ticker]
	if row.CPoint == nil || known && row.Asset.TxID != prior.TxID {
		return z, indexapi.ErrChanged
	}
	if _, err = encryption.DecodePoint(*row.CPoint, true); err != nil {
		return z, err
	}
	h := account.Holding{Owner: owner, DeployID: row.Asset.TxID}
	if !known {
		s.state.Assets[ticker] = *row.Asset
	}
	s.state.Commitments[h] = *row.CPoint
	s.state.Balances[h] = new(big.Int).Add(row.Spendable, row.Due)
	return *row.CPoint, nil
}

// A named C receipt shares the basket proof and ephemeral key. The
// holder's existing signature authenticates the viewing key offline.
func (p *fullWitness) credit(t *txcore.TieredTransfer, target uint32, lock []byte, view [32]byte, signature []byte, units []txcore.TieredPublicAsset) error {
	if len(units) != 1 || len(signature) == 0 {
		return indexapi.ErrRequest
	}
	i := len(t.Outputs)
	seed, err := nativeOpening(uint32(i))
	if err != nil {
		return err
	}
	defer clear(seed.Seed[:])
	if p.plans == nil {
		p.plans = make(map[int]txcore.BasketReceipt)
	}
	if p.invoices == nil {
		p.invoices = make(map[int][]byte)
	}
	p.invoices[i] = signature
	p.plans[i] = txcore.BasketReceipt{Recipient: txcore.Recipient{View: view}, Seed: seed.Seed, Assets: basketEntries(units)}
	t.Outputs = append(t.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierAmountHidden, SpendChain: target, NativeTicker: units[0].Ticker, PublicCondition: lock, EncryptionKey: view, EntryCount: 1})
	return nil
}
