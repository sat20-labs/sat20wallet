//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"math/big"
	"sort"

	"github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// One allocation per transaction, after matching every input to the same
// deployment registry. Never modify a recovered opening or a caller's amount.
type basketAmounts map[common.AssetName]*big.Int

func (b basketAmounts) collect(entries []txcore.SemiEntry) error {
	for _, a := range entries {
		if a.Name.Protocol != "xap" || a.Name.Type != common.ASSET_TYPE_FT || a.Name.Ticker == "" || a.Amount == nil || a.Amount.Sign() <= 0 || a.Amount.BitLen() > 128 {
			return indexapi.ErrRequest
		}
		if b[a.Name] == nil {
			b[a.Name] = new(big.Int)
		}
		b[a.Name].Add(b[a.Name], a.Amount)
	}
	return nil
}

// A recipient has at most one entry for each asset, in canonical order.
func (b basketAmounts) allocate(entries []txcore.SemiEntry) error {
	if len(entries) == 0 {
		return indexapi.ErrRequest
	}
	last := ""
	for _, a := range entries {
		n := b[a.Name]
		if n == nil || a.Name.Ticker <= last || a.Amount == nil || a.Amount.Sign() <= 0 || a.Amount.BitLen() > 128 || n.Cmp(a.Amount) < 0 {
			return indexapi.ErrRequest
		}
		n.Sub(n, a.Amount)
		last = a.Name.Ticker
	}
	return nil
}

func (b basketAmounts) remaining() ([]txcore.SemiEntry, error) {
	var out []txcore.SemiEntry
	for name, n := range b {
		if n.Sign() == 0 {
			continue
		}
		if n.BitLen() > 128 {
			return nil, indexapi.ErrRequest
		}
		out = append(out, txcore.SemiEntry{Name: name, Amount: new(big.Int).Set(n)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name.Ticker < out[j].Name.Ticker })
	return out, nil
}

func basketEntries(units []txcore.TieredPublicAsset) []txcore.SemiEntry {
	entries := make([]txcore.SemiEntry, 0, len(units))
	for _, a := range units {
		entries = append(entries, txcore.SemiEntry{Name: common.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: a.Ticker}, Amount: a.Amount})
	}
	return entries
}

// BasketRemainder uses the signing allocation rules for the wallet preview.
// The returned amounts are independent of the recovered holdings.
func BasketRemainder(inputs []BasketHolding, pay txcore.TieredPublicAsset) ([]txcore.SemiEntry, error) {
	totals := make(basketAmounts)
	for _, input := range inputs {
		if err := totals.collect(input.Assets); err != nil {
			return nil, err
		}
	}
	if err := totals.allocate(basketEntries([]txcore.TieredPublicAsset{pay})); err != nil {
		return nil, err
	}
	return totals.remaining()
}
