//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/indexapi"
)

// The local BTC change, GAS and token all use the same P2TR script.
// The native scan must preserve the two distinct ordinals across pages.
func mixedDeposits(t *testing.T, r *planChainRun, expected string, height int64) {
	t.Helper()
	ctx := t.Context()
	a, err := r.c.NativeTDeposits(ctx, r.f.addr, nil, 1)
	planOK(t, err)
	b, err := r.c.ETHTDeposits(ctx, r.g.payer, nil, 1)
	planOK(t, err)
	if a.Heads != b.Heads || b.Next != nil || b.Total != len(b.Rows) {
		t.Fatal("inconsistent destinations of the mixed payment")
	}
	if expected == "" {
		if a.Total != 0 || len(a.Rows) != 0 || a.Next != nil || b.Total != 0 {
			t.Fatal("fee-only or detached source appeared as a deposit")
		}
		return
	}
	if a.Total != 2 || len(a.Rows) != 1 || a.Next == nil || a.Rows[0].Index != 2 || b.Total != 1 || b.Rows[0].Index != 1 {
		t.Fatal("changed source ordinals or included the BTC change")
	}
	last, err := r.c.NativeTDeposits(ctx, r.f.addr, a.Next, 1)
	planOK(t, err)
	if last.Total != 2 || last.Heads != a.Heads || len(last.Rows) != 1 || last.Next != nil || last.Rows[0].Index != 3 ||
		last.Rows[0].XAPTxID != a.Rows[0].XAPTxID || b.Rows[0].XAPTxID != a.Rows[0].XAPTxID {
		t.Fatal("lost the second native registration across pages")
	}
	for _, row := range []xap.BTCExportProgress{a.Rows[0], last.Rows[0], b.Rows[0]} {
		if row.Event.TxID != expected || row.Event.Block.Height != height || row.Registration != nil ||
			row.Delivered() || row.FirstSpend != 0 || row.Mature || row.Heads != a.Heads {
			t.Fatal("unregistered transfer already credited or found in the wrong source block")
		}
	}
	native := a.Rows[0].Body.Outputs[2].PublicAssets
	token := last.Rows[0].Body.Outputs[3].PublicAssets
	eth := b.Rows[0].Body.Outputs[1].PublicAssets
	if len(native) != 1 || native[0].Ticker != "gas" || native[0].Amount.Cmp(acctGas(75)) != 0 ||
		len(token) != 1 || token[0].Ticker != "xaproute" || token[0].Amount.Cmp(big.NewInt(70)) != 0 ||
		len(eth) != 1 || eth[0].Ticker != "gas" || eth[0].Amount.Cmp(acctGas(1000)) != 0 {
		t.Fatal("wrong unregistered GAS, token or ETH item")
	}
}

func rejectDepositCursor(t *testing.T, c *xap.IndexClient, owner [20]byte, after *xap.BTCDepositCursor) {
	t.Helper()
	page, err := c.ETHTDeposits(t.Context(), owner, after, 1)
	if !errors.Is(err, indexapi.ErrChanged) || len(page.Rows) != 0 || page.Next != nil {
		t.Fatalf("recipient cursor continued under a different address or view: %v", err)
	}
}

// Cross the page boundary between two equal items. Compare each with its
// independently tracked H:n even when item 1 was confirmed before item 0.
func ethDepositPair(t *testing.T, c *xap.IndexClient, owner [20]byte, first string, left, right xap.BTCExportProgress) (xap.BTCExportProgress, *xap.BTCDepositCursor) {
	t.Helper()
	ctx := t.Context()
	a, err := c.ETHTDeposits(ctx, owner, nil, 2)
	planOK(t, err)
	if a.Total != 3 || len(a.Rows) != 2 || a.Next == nil || a.Rows[0].Event.TxID != first || a.Rows[0].Index != 1 ||
		a.Rows[0].Registration == nil || a.Rows[0].Registration.ETHAt != 129 || !reflect.DeepEqual(a.Rows[1], left) {
		t.Fatal("ETH recipient lost the first source or the unregistered sibling")
	}
	b, err := c.ETHTDeposits(ctx, owner, a.Next, 1)
	planOK(t, err)
	if b.Heads != a.Heads || b.Total != 3 || len(b.Rows) != 1 || b.Next != nil || !reflect.DeepEqual(b.Rows[0], right) {
		t.Fatal("ETH recipient lost the second original ordinal")
	}
	return a.Rows[1], a.Next
}
