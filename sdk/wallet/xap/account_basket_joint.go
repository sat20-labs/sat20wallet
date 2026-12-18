//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"reflect"
	"slices"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// AccountBasketPart is a local agreement, never a field of the host
// transaction. Assets excludes the payer's T debit and both fees.
type AccountBasketPart struct {
	Points, FPoints []envelope.OutPoint
	Assets          []txcore.TieredPublicAsset
}

type basketTeam struct {
	heads   accounteth.Heads
	wallets []*HostWallet
	parts   []AccountBasketPart
	scripts [][]byte // Only needed for Bitcoin inputs.
	keys    []*PersonalKeys
	byPoint map[envelope.OutPoint]int
}

func sameApproval[T any](wallets []*HostWallet, approvals []T) bool {
	if len(wallets) < 2 || len(wallets) != len(approvals) {
		return false
	}
	for _, other := range approvals[1:] {
		if !reflect.DeepEqual(approvals[0], other) {
			return false
		}
	}
	return true
}

// M precedes F in the existing proof layout. Ethereum assigns all M
// sources to from. F ownership is established by the spend proof.
func (t *basketTeam) sources(eth bool) (m, f []envelope.OutPoint, err error) {
	if len(t.parts) != len(t.wallets) {
		return nil, nil, indexapi.ErrRequest
	}
	t.byPoint = make(map[envelope.OutPoint]int)
	last := len(t.wallets) - 1
	for i, part := range t.parts {
		if eth && i != last && len(part.Points) != 0 {
			return nil, nil, indexapi.ErrRequest
		}
		if len(part.Points)+len(part.FPoints) == 0 {
			if i != last || len(part.Assets) != 0 {
				return nil, nil, indexapi.ErrRequest
			}
			continue
		}
		if len(part.Assets) == 0 {
			return nil, nil, indexapi.ErrRequest
		}
		for _, id := range slices.Concat(part.Points, part.FPoints) {
			if _, ok := t.byPoint[id]; ok {
				return nil, nil, indexapi.ErrRequest
			}
			t.byPoint[id] = i
		}
		m = append(m, part.Points...)
		f = append(f, part.FPoints...)
	}
	return m, f, nil
}

func (t *basketTeam) prepareKeys(heads accounteth.Heads, bitcoin envelope.Context, payer *HostWallet, keys *PersonalKeys) error {
	if t.heads != heads || t.wallets[len(t.wallets)-1] != payer {
		return indexapi.ErrChanged
	}
	owners := make(map[[32]byte]bool)
	for i, w := range t.wallets {
		if w == nil || nilWallet(w.backend) || w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
			return indexapi.ErrRequest
		}
		k := keys
		if i != len(t.wallets)-1 {
			var err error
			k, err = btcMKeys(w, bitcoin)
			if err != nil {
				return err
			}
		}
		t.keys = append(t.keys, k)
		code, err := k.Recipient()
		if err != nil {
			return err
		}
		if owners[code.Owner] {
			return indexapi.ErrRequest
		}
		owners[code.Owner] = true
	}
	return nil
}

func (t *basketTeam) clear() {
	// The caller clears the final wallet's key.
	for i, k := range t.keys {
		if i < len(t.wallets)-1 {
			k.Clear()
		}
	}
	clear(t.keys)
}

// Check each balance before making any joint proof. Remaining assets
// belong to this wallet even when another wallet holds the same ticker.
func (part AccountBasketPart) remainder(state account.StateView, spent map[envelope.OutPoint]txcore.SemiOpening) ([]txcore.SemiEntry, error) {
	if len(part.Points)+len(part.FPoints) == 0 {
		return nil, nil
	}
	left := make(basketAmounts)
	for _, id := range slices.Concat(part.Points, part.FPoints) {
		row, ok := spent[id]
		if !ok {
			return nil, indexapi.ErrChanged
		}
		if err := left.collect(row.Assets); err != nil {
			return nil, err
		}
	}
	for _, a := range part.Assets {
		d, ok := state.Assets[a.Ticker]
		if !ok || d.Terms.Precision != a.Precision {
			return nil, indexapi.ErrRequest
		}
	}
	if err := left.allocate(basketEntries(part.Assets)); err != nil {
		return nil, err
	}

	return left.remaining()
}
