//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"encoding/hex"
	"github.com/sat20-labs/satoshinet/wire"
	"math/big"
	"slices"
	"strings"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// PlanHolding is a wallet-local total. No opening or signing material is
// returned. Confirmed balances are before any local transaction reservations.
type PlanHolding struct {
	Ticker              string
	Precision           uint8
	Spendable, Immature *big.Int `json:"-"`
}

func (PlanHolding) String() string   { return "<XAP private holding>" }
func (PlanHolding) GoString() string { return "<XAP private holding>" }

// RecoverPlan reads one chain and one mode. Only external C identifies
// a public ticker in the request. Never query a locally discovered M/F name.
func (c *IndexClient) RecoverPlan(ctx context.Context, w *HostWallet, keys *txcore.PlanKeys, chain uint32, mode txcore.DisclosureTier, ticker string) ([]PlanHolding, error) {
	view, err := c.RecoverPlanView(ctx, w, keys, chain, mode, ticker)
	if err != nil {
		return nil, err
	}
	return view.Totals, nil
}

// PlanBalance keeps the outputs behind the displayed totals in wallet memory.
// The browser gets only formatted balances and an opaque reference.
type PlanBalance struct {
	Totals []PlanHolding          `json:"-"`
	Coins  BasketWallet           `json:"-"`
	Status indexapi.AccountStatus `json:"-"`
	// Public terms and signed deployment identities already checked during
	// recovery. Reuse only at this exact instance, replay and three heads.
	registry []account.Asset
}

func (c *IndexClient) RecoverPlanView(ctx context.Context, w *HostWallet, keys *txcore.PlanKeys, chain uint32, mode txcore.DisclosureTier, ticker string) (*PlanBalance, error) {
	if c == nil || w == nil || nilWallet(w.backend) || keys == nil || chain != uint32(envelope.Regtest) && chain != accounteth.Chain && chain != account.PlanNativeChain {
		return nil, indexapi.ErrRequest
	}
	native := chain == account.PlanNativeChain
	if mode == txcore.TierAmountHidden && !native {
		if asset.ValidateTicker(ticker) != nil {
			return nil, indexapi.ErrRequest
		}
		if keys.C == nil {
			return nil, indexapi.ErrUnsupported
		}
		rows, err := c.recoverPublicName(ctx, w, *keys.C, chain, ticker)
		if err != nil {
			return nil, err
		}
		return &PlanBalance{Totals: rows}, nil
	}
	if ticker != "" {
		return nil, indexapi.ErrRequest
	}
	if c.semi == nil || keys.Set == nil || c.semi.Verifiers() != keys.Set {
		return nil, indexapi.ErrInstance
	}
	var wallet BasketWallet
	var err error
	switch mode {
	case txcore.TierAmountHidden:
		wallet, err = c.RestoreNativeCBaskets(ctx, w)
	case txcore.TierAssetHidden:
		switch chain {
		case account.PlanNativeChain:
			wallet, err = c.RestoreNativeBaskets(ctx, w, indexapi.MaxItems)
		case accounteth.Chain:
			wallet, err = c.RestoreETHBaskets(ctx, w, indexapi.MaxItems)
		default:
			wallet, err = c.RestoreBTCBaskets(ctx, w, indexapi.MaxItems)
		}
	case txcore.TierFullyHidden:
		if native {
			wallet, err = c.RestoreNativeF(ctx, w, indexapi.MaxItems)
		} else {
			wallet, err = c.RestoreAccountF(ctx, w, chain, indexapi.MaxItems)
		}
	default:
		return nil, indexapi.ErrRequest
	}
	if err != nil {
		return nil, err
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return nil, err
	}
	q.Limit = 1
	if _, err = c.readPlanView(ctx, q, &wallet.Heads); err != nil {
		return nil, err
	}
	registry, err := c.publicMRegistry(ctx, s, wallet.Heads)
	if err != nil {
		return nil, err
	}
	totals := make([]PlanHolding, 0)
	for _, a := range registry {
		name := a.Terms.Ticker
		ready, pending := wallet.Spendable[name], wallet.Immature[name]
		if ready == nil && pending == nil {
			continue
		}
		if ready == nil {
			ready = new(big.Int)
		}
		if pending == nil {
			pending = new(big.Int)
		}
		totals = append(totals, PlanHolding{name, a.Terms.Precision, ready, pending})
		delete(wallet.Spendable, name)
		delete(wallet.Immature, name)
	}
	if len(wallet.Spendable)+len(wallet.Immature) != 0 {
		return nil, indexapi.ErrChanged
	}
	if _, err = c.readPlanView(ctx, q, &wallet.Heads); err != nil {
		return nil, err
	}
	slices.SortFunc(totals, func(a, b PlanHolding) int { return strings.Compare(a.Ticker, b.Ticker) })
	return &PlanBalance{Totals: totals, Coins: BasketWallet{Heads: wallet.Heads, Outputs: wallet.Outputs}, Status: s, registry: registry}, nil
}

func (c *IndexClient) recoverPublicName(ctx context.Context, w *HostWallet, v txcore.CVerifier, chain uint32, ticker string) ([]PlanHolding, error) {
	var state nativeTView
	var terms account.Asset
	var amount *CAccountBalance
	if chain == accounteth.Chain {
		s, err := c.ethCSession(ctx, w, v, ticker)
		if err != nil {
			return nil, err
		}
		k, err := btcMKeys(w, s.status.Rules.Bitcoin)
		if err != nil {
			return nil, err
		}
		defer k.Clear()
		amount, err = c.readETHBalanceC(ctx, s, v, k, ticker, indexapi.MaxItems)
		if err != nil {
			return nil, err
		}
		state.status, state.heads, terms = s.status, s.heads, s.state.Assets[ticker]
	} else {
		s, err := c.btcCSession(ctx, w, v, ticker)
		if err != nil {
			return nil, err
		}
		k, err := btcMKeys(w, s.view.Context)
		if err != nil {
			return nil, err
		}
		defer k.Clear()
		amount, err = c.readBTCBalanceC(ctx, s, v, k, ticker, indexapi.MaxItems)
		if err != nil {
			return nil, err
		}
		state.status, state.heads, terms = s.status, s.heads, s.state.Assets[ticker]
	}
	if terms.Terms.Ticker != ticker || amount == nil || amount.Spendable == nil || amount.Immature == nil {
		return nil, indexapi.ErrChanged
	}
	if err := c.checkPlanView(ctx, state); err != nil {
		return nil, err
	}
	return []PlanHolding{{ticker, terms.Terms.Precision, amount.Spendable, amount.Immature}}, nil
}

func (c *IndexClient) RestoreNativeCBaskets(ctx context.Context, w *HostWallet) (BasketWallet, error) {
	if c.semi == nil {
		return BasketWallet{}, indexapi.ErrUnsupported
	}
	v, e := c.nativeTView(ctx)
	if e != nil {
		return BasketWallet{}, e
	}
	lock, e := nativeLock(w.Address(), indexapi.MaxItems)
	if e != nil {
		return BasketWallet{}, e
	}
	personal, e := nativeMKeys(w, v)
	if e != nil {
		return BasketWallet{}, e
	}
	defer personal.Clear()
	f := indexapi.NativeFunds{Private: true, PublicTicker: true, Script: hex.EncodeToString(lock), Limit: indexapi.MaxItems}
	return c.liveNativeBaskets(ctx, v, personal, f, lock, [32]byte{})

}

// A fee-free F departure has no clear payer. Check the original receipt
// with this wallet even after its output has left the unspent set.
func (c *IndexClient) OwnNativeFInput(ctx context.Context, w *HostWallet, heads accounteth.Heads, op wire.OutPoint) error {
	v, e := c.nativeTView(ctx)
	if e != nil {
		return e
	}
	if v.heads != heads {
		return indexapi.ErrChanged
	}
	keys, e := nativeMKeys(w, v)
	if e != nil {
		return e
	}
	defer keys.Clear()
	recv, e := keys.Recipient()
	if e != nil {
		return e
	}
	book, e := c.nativeMBook(ctx, v)
	if e != nil {
		return e
	}
	parent, e := c.nativeTTransaction(ctx, v, op.Hash.String())
	if e != nil {
		return e
	}
	_, e = c.openNativeF(v, book.View, parent, op.Index, keys.ViewSecret, recv.Owner)
	return e
}
