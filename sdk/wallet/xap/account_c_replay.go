//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"math/big"
	"slices"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// CAccountBalance only returns local amounts at the verified tip.
type CAccountBalance struct {
	Spendable, Immature *big.Int `json:"-"`
	Burned              *big.Int `json:"-"` // This owner and chain only, excluded from Spendable.
}

func (CAccountBalance) String() string   { return "<XAP C balance>" }
func (CAccountBalance) GoString() string { return "<XAP C balance>" }

// Never copy spend authority. The incoming view suffices for credits.
// When a sealed debit requires the missing sender material, Open fails
// and the caller must not receive a subtotal for the earlier credits.
func cViewer(keys *PersonalKeys, limit int) (*PersonalKeys, error) {
	view, err := basketViewer(keys, limit)
	if err != nil {
		return nil, err
	}
	view.SenderRecovery = keys.SenderRecovery
	return view, nil
}

type cPending struct {
	height uint64
	st     txcore.CStatement
	delta  txcore.COpening
	point  [32]byte
}

type cReplay struct {
	pending  []cPending
	arrivals []cPending
	opening  txcore.COpening
	burned   *big.Int
	point    [32]byte
}

func newCReplay() cReplay {
	return cReplay{burned: new(big.Int), opening: txcore.EmptyC(), point: encryption.EmptyCommitment()}
}

func (r *cReplay) balance() *CAccountBalance {
	b := &CAccountBalance{Burned: new(big.Int).Set(r.burned), Spendable: new(big.Int).Set(r.opening.Amount), Immature: new(big.Int)}
	for _, p := range r.pending {
		b.Immature.Add(b.Immature, p.delta.Amount)
	}
	return b
}

// Mints mature at block start. Cross-chain credits apply only at block
// end, after every host action in E. Both queues are in canonical order.
func (r *cReplay) mature(height uint64) error { return r.advance(height, false) }

func (r *cReplay) advance(height uint64, end bool) error {
	for {
		rows := &r.pending
		if len(r.arrivals) > 0 && (len(r.pending) == 0 || r.arrivals[0].height < r.pending[0].height) {
			rows = &r.arrivals
		}
		if len(*rows) == 0 {
			break
		}
		p := (*rows)[0]
		if p.height > height || p.height == height && rows == &r.arrivals && !end {
			break
		}
		next, err := encryption.AddCommitments(r.point, p.point)
		if err != nil {
			return err
		}
		sum, err := p.st.Advance(r.opening, p.delta, true, next)
		if err != nil {
			return err
		}
		r.point, r.opening = next, sum
		(*rows)[0] = cPending{}
		*rows = (*rows)[1:]
	}
	return nil
}

// A receipt only locates the transaction. Reopen the signed source,
// check its accepted effect and exact native member, and verify the proof
// with the source transcript and recipient's local viewing capability.
func (c *IndexClient) loadCCredits(ctx context.Context, r *cReplay, view nativeTView, chain uint32, owner string, a account.Asset, v txcore.CVerifier, k *PersonalKeys, limit int) error {
	s, heads := view.status, view.heads
	rows, err := c.cReceipts(ctx, s, heads, chain, owner, a.TxID, limit)
	if err != nil || len(rows) == 0 {
		return err
	}
	if view.history == nil {
		h, current, err := c.nativeFrames(ctx, s, heads.ReplayEpoch)
		if err != nil {
			return err
		}
		if current != heads {
			return indexapi.ErrChanged
		}
		view.history = h
	}
	var domain [32]byte
	if chain == s.Chain {
		domain, err = accounteth.HistoryDomain(s.Instance, s.Rules.ETHGenesis)
	} else {
		domain, err = indexapi.ParseID(s.Instance)
	}
	if err != nil {
		return err
	}
	view.native.Universe = s.Rules.Bitcoin.Universe
	view.native.ExecChain = [2]byte{envelope.SatoshiNet, envelope.PlanNetwork}
	for _, receipt := range rows {
		if receipt.SourceChain == 0 {
			status, err := c.nativeExit(ctx, view, receipt, chain, owner)
			if err != nil {
				return err
			}
			src, effect := status.outC, status.cEffect
			if src == nil || effect == nil || src.Ticker != a.Terms.Ticker || effect.DeployID != a.TxID ||
				effect.Transfer.Destination != chain || !effect.Transfer.ToC || effect.Transfer.To != owner ||
				src.Statement.Precision != a.Terms.Precision || effect.Credit != src.Receipt.Delta {
				return indexapi.ErrChanged
			}
			var delta txcore.COpening
			if status.joint != nil {
				book, e := c.nativeMBook(ctx, view)
				if e != nil {
					return e
				}
				_, delta, err = status.joint.OpenBasketCredit(book.View, 0, c.semi.Verifiers().Budget().Bytes, k.ViewSecret)
			} else {
				delta, err = v.Open(src.Statement, src.Receipt, k.ViewSecret, true)
			}
			if err != nil {
				return err
			}
			r.arrivals = append(r.arrivals, cPending{max(receipt.BTCAt, receipt.ETHAt), src.Statement, delta, effect.Credit})
			continue
		}
		var t *account.Transaction
		n := int(receipt.Index)
		var effect *account.CEffect
		var prior *account.BasketCoin
		var receipts []indexapi.PlanReceipt
		if chain == s.Chain {
			st, tx, err := c.ethTransaction(ctx, s, heads.ReplayEpoch, receipt.Source, &heads)
			if err != nil {
				return err
			}
			source, err := c.ethExportFromStatus(ctx, view, st, tx)
			if err != nil {
				return err
			}
			t, effect, receipts, prior = tx, source.Event.Result.ArrivalC(receipt.Index), source.Receipts, source.cPriors[n]
		} else {
			st, tx, err := c.btcTransaction(ctx, s, heads.ReplayEpoch, receipt.Source, &heads)
			if err != nil {
				return err
			}
			source, err := c.exportFromStatus(ctx, s, view.history, st)
			if err != nil {
				return err
			}
			t, effect, receipts, prior = tx, source.Event.Result.ArrivalC(receipt.Index), source.Receipts, source.cPriors[n]
		}
		if !slices.Contains(receipts, receipt) || t == nil ||
			effect == nil || effect.DeployID != a.TxID || !effect.Transfer.ToC || effect.Transfer.Destination != chain ||
			effect.Transfer.To != owner || t.Context.Chain != receipt.SourceChain {
			return indexapi.ErrChanged
		}
		if t.Basket != nil {
			move := t.Basket.Move
			if uint64(receipt.Index) >= uint64(len(move.Body.Outputs)) {
				return indexapi.ErrChanged
			}
			o := move.Body.Outputs[receipt.Index]
			if o.SpendChain != chain || o.NativeTicker != a.Terms.Ticker || o.Commitment != effect.Credit {
				return indexapi.ErrChanged
			}
			reg, err := s.Rules.BasketRegistry(t.Height, map[string]account.Asset{a.Terms.Ticker: a})
			if err != nil {
				return err
			}
			reg.Context = t.Context
			st, delta, err := move.Body.OpenBasketCredit(reg, receipt.Index, indexapi.MaxBytes, k.ViewSecret)
			if err != nil {
				return err
			}
			st.Cap, err = a.Terms.EffectiveSupply()
			if err != nil {
				return err
			}
			r.arrivals = append(r.arrivals, cPending{max(receipt.BTCAt, receipt.ETHAt), st, delta, effect.Credit})
			continue
		}
		if t.Confidential == nil || n > len(t.CMore) {
			return indexapi.ErrChanged
		}
		part := t.CPart(n)
		if part.Confidential.Input == nil {
			prior = nil
		}
		st, err := part.CStatement(domain, s.Rules.ETHGenesis, a, effect.Before, prior)
		if err != nil {
			return err
		}
		delta, err := v.Open(st, part.Confidential.Receipt, k.ViewSecret, true)
		if err != nil {
			return err
		}
		r.arrivals = append(r.arrivals, cPending{max(receipt.BTCAt, receipt.ETHAt), st, delta, effect.Credit})
	}
	return nil
}

// Called only after the signed host, ordinal and exact replay have
// been matched. Self-payments use both authenticated directions.
func (r *cReplay) apply(t *account.Transaction, result account.Result, rules account.Rules, a account.Asset, owner string, domain [32]byte, history *chainview.History, v txcore.CVerifier, k *PersonalKeys, priors map[int]*account.BasketCoin) error {
	if t == nil || !result.HasCAsset(a.TxID) || !result.MatchesC(*t) {
		return indexapi.ErrChanged
	}
	if _, ok := result.PublicFlow(*t, rules, a, owner); !ok {
		return indexapi.ErrChanged
	}
	if err := r.mature(t.Height); err != nil {
		return err
	}
	if t.Operation == envelope.Mint {
		reg := result.Registration
		if reg == nil || reg.Issued == nil || a.Issued == nil || a.Terms.MintAmount == nil ||
			reg.Issued.Cmp(a.Issued) > 0 || reg.Issued.Cmp(a.Terms.MintAmount) < 0 {
			return indexapi.ErrChanged
		}
		prior := a
		prior.Issued = new(big.Int).Sub(reg.Issued, a.Terms.MintAmount)
		if !result.MatchesMint(*t, rules, prior, history) {
			return indexapi.ErrChanged
		}
	}
	for i, credit := range result.CMovements() {
		effect := result.CAt(i)
		if effect.DeployID != a.TxID {
			continue
		}
		part := t.CPart(i)
		if err := r.applyCPart(part, effect, rules, a, owner, domain, v, k, priors[i], credit); err != nil {
			return err
		}
	}
	return nil
}

// Debit the payer before crediting any receipts. Both the
// original commitment and each cumulative result must match, even for
// several credits to the same account in one transfer.
func (r *cReplay) applyBasket(t *account.Transaction, result account.Result, rules account.Rules, a account.Asset, owner string, domain [32]byte, k *PersonalKeys) error {
	if t == nil || t.Basket == nil || t.Operation != envelope.Transfer || !result.Accepted() || !result.HasBasketC(owner, a.TxID) || k == nil {
		return indexapi.ErrChanged
	}
	if _, ok := result.PublicFlow(*t, rules, a, owner); !ok {
		return indexapi.ErrChanged
	}
	move := t.Basket.Move
	if err := rules.CheckBasketInvoices(move, domain, indexapi.MaxBytes); err != nil {
		return err
	}
	reg, err := rules.BasketRegistry(t.Height, map[string]account.Asset{a.Terms.Ticker: a})
	if err != nil {
		return err
	}
	reg.Context = t.Context
	cap, err := a.Terms.EffectiveSupply()
	if err != nil {
		return err
	}
	if err = r.mature(t.Height); err != nil {
		return err
	}
	for i, post := range result.BasketDebits {
		d := move.CDebits[i]
		if (d.Ticker == a.Terms.Ticker) != (post.DeployID == a.TxID) {
			return indexapi.ErrChanged
		}
		if post.Owner != owner || post.DeployID != a.TxID {
			continue
		}
		prior := txcore.BasketBalance{Owner: owner, Before: r.point}
		st, delta, err := move.OpenBasketDebit(reg, i, prior, indexapi.MaxBytes, k.SenderRecovery)
		if err != nil {
			return err
		}
		st.Cap = cap
		next, err := st.Advance(r.opening, delta, false, post.Point)
		if err != nil {
			return err
		}
		r.opening, r.point = next, post.Point
	}
	for _, row := range result.BasketCredits {
		o := move.Body.Outputs[row.Ordinal]
		if (o.NativeTicker == a.Terms.Ticker) != (row.DeployID == a.TxID) {
			return indexapi.ErrChanged
		}
		if row.Destination != 0 || row.Owner != owner || row.DeployID != a.TxID {
			continue
		}
		st, delta, err := move.Body.OpenBasketCredit(reg, row.Ordinal, indexapi.MaxBytes, k.ViewSecret)
		if err != nil {
			return err
		}
		st.Cap = cap
		next, err := st.Advance(r.opening, delta, true, row.Point)
		if err != nil {
			return err
		}
		r.opening, r.point = next, row.Point
	}
	return nil
}

func (r *cReplay) applyCPart(t account.Transaction, effect *account.CEffect, rules account.Rules, a account.Asset, owner string, domain [32]byte, v txcore.CVerifier, k *PersonalKeys, coin *account.BasketCoin, credit bool) error {
	row := t.Confidential
	if credit && row.To != owner || !credit && row.From != owner {
		return nil
	}
	if !credit && r.point != effect.Before {
		return indexapi.ErrChanged
	}
	if row.Input == nil {
		coin = nil
	}
	if coin != nil && (coin.SpentBy == "" || coin.SpentBy != t.TxID) {
		return indexapi.ErrChanged
	}
	st, err := t.CStatement(domain, rules.ETHGenesis, a, effect.Before, coin)
	if err != nil {
		return err
	}
	secret := k.SenderRecovery
	if credit {
		secret = k.ViewSecret
	}
	delta, err := v.Open(st, row.Receipt, secret, credit)
	if err != nil {
		return err
	}
	if t.Operation == envelope.Mint {
		if !credit || delta.Amount.Cmp(a.Terms.MintAmount) != 0 ||
			effect.Before != encryption.EmptyCommitment() || effect.Debit != effect.Before {
			return indexapi.ErrChanged
		}
		r.pending = append(r.pending, cPending{effect.MatureAt, st, delta, effect.Credit})
		return nil
	}
	expected := effect.Debit
	if credit {
		expected = effect.Credit
	}
	next, err := st.Advance(r.opening, delta, credit, expected)
	if err != nil {
		return err
	}
	if t.Operation == envelope.Burn {
		if credit || !row.IsBurn() || r.burned.Add(r.burned, delta.Amount).Cmp(st.Cap) > 0 {
			return indexapi.ErrChanged
		}
	}
	r.point, r.opening = expected, next
	return nil
}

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

func (c *IndexClient) fundBTCC(ctx context.Context, p *fullWitness, rules account.Rules, s btcBasketSession, d *BasketCFunds, keys *PersonalKeys) error {
	return p.fundC(rules, d, s.owner, s.state, func(name string) (cReplay, error) {
		return c.btcCOpening(ctx, s, d.Verifier, keys, name, indexapi.MaxItems)
	})
}

func (c *IndexClient) fundETHC(ctx context.Context, p *fullWitness, rules account.Rules, s ethBasketSession, d *BasketCFunds, keys *PersonalKeys) error {
	return p.fundC(rules, d, s.owner, s.state, func(name string) (cReplay, error) {
		return c.ethCOpening(ctx, s, d.Verifier, keys, name, indexapi.MaxItems)
	})
}
