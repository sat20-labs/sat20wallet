//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"maps"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
)

// A single deployment in a single account. Cursor copies share only the
// immutable amounts waiting for the first spendable block of a mint.
type tReplay struct {
	ticker, id string
	spendable  *big.Int
	due        map[uint64]*big.Int
}

func newTReplay(ticker, id string) tReplay {
	return tReplay{ticker: ticker, id: id, spendable: new(big.Int), due: make(map[uint64]*big.Int)}
}

func (p tReplay) clone() tReplay {
	p.spendable, p.due = new(big.Int).Set(p.spendable), maps.Clone(p.due)
	return p
}

func (p *tReplay) mature(height uint64) {
	for at, n := range p.due {
		if at <= height {
			p.spendable.Add(p.spendable, n)
			delete(p.due, at)
		}
	}
}

// Mature before the first action of the block. Check the full debit,
// including any T GAS fee, before crediting even a self-payment.
func (p *tReplay) apply(f account.TFlow, height, matureAt uint64) bool {
	p.mature(height)
	if p.ticker == "gas" {
		p.spendable.Sub(p.spendable, f.Fee)
	}
	p.spendable.Sub(p.spendable, f.Sent)
	if !validAccountAmount(p.spendable) {
		return false
	}
	if matureAt == 0 {
		p.spendable.Add(p.spendable, f.Received)
	} else {
		n := new(big.Int).Set(f.Received)
		if prior := p.due[matureAt]; prior != nil {
			n.Add(n, prior)
		}
		p.due[matureAt] = n
	}
	return validAccountAmount(p.spendable)
}

func (p *tReplay) balance(height uint64) indexapi.AccountBalance {
	p.mature(height)
	b := indexapi.AccountBalance{Ticker: p.ticker, DeployID: p.id, Spendable: p.spendable, Immature: new(big.Int)}
	for _, n := range p.due {
		b.Immature.Add(b.Immature, n)
	}
	return b
}
