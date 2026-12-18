//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Each of the two host histories transfers an issued token, burns 20
// and also contains a payment of GAS which must remain a separate fee.
func transferAndBurn(t *testing.T, c *xap.IndexClient, chain uint32, ticker, deploy, sent, burn string, burnHeight uint64) *xap.TransferCursor {
	t.Helper()
	ctx := t.Context()
	first, err := c.AccountTransfers(ctx, chain, ticker, nil, 1)
	planOK(t, err)
	payHeight, n := uint64(129), int64(35)
	burned := first.Supply.Bitcoin.Burned
	if chain == accounteth.Chain {
		payHeight, n, burned = 259, 40, first.Supply.Ethereum.Burned
	}
	if first.Total != 2 || first.Chain != chain || first.Next == nil || len(first.Rows) != 1 ||
		first.Supply.Asset.TxID != deploy || burned.Cmp(big.NewInt(20)) != 0 {
		t.Fatalf("wanted a transfer and a burn for %s, got %d", ticker, first.Total)
	}
	row := first.Rows[0]
	if row.TxID != sent || row.Block.Height != payHeight || row.Operation != envelope.Transfer ||
		row.Fee.Cmp(acctGas(15)) != 0 || len(row.Payments) != 1 || row.Payments[0].Amount.Cmp(big.NewInt(n)) != 0 ||
		row.Payments[0].From != row.FeePayer || row.Payments[0].To == "" || row.Payments[0].Ticker != ticker {
		t.Fatal("first public movement differs from the signed transfer")
	}
	row.Payments[0].Amount.SetInt64(0)
	burned.SetInt64(0)
	last, err := c.AccountTransfers(ctx, chain, ticker, first.Next, 2)
	planOK(t, err)
	if last.Next != nil || last.Heads != first.Heads || len(last.Rows) != 1 || last.Total != 2 || last.Supply.Asset.TxID != deploy {
		t.Fatal("public transfer continuation lost the original deployment or view")
	}
	b := last.Rows[0]
	if b.Operation != envelope.Burn || b.Block.Height != burnHeight || b.TxID != burn || b.Fee.Cmp(acctGas(10)) != 0 ||
		len(b.Payments) != 1 || b.Payments[0].To != "" || b.Payments[0].From != row.Payments[0].From ||
		b.Payments[0].Amount.Cmp(big.NewInt(20)) != 0 {
		t.Fatal("unexpected burn amount, source, fee or position")
	}
	return first.Next
}

func staleTransfers(t *testing.T, c *xap.IndexClient, chain uint32, ticker string, after *xap.TransferCursor, want error) {
	t.Helper()
	page, err := c.AccountTransfers(t.Context(), chain, ticker, after, 2)
	if !errors.Is(err, want) || !reflect.DeepEqual(page, xap.AccountTransferPage{}) {
		t.Fatalf("unexpected transfer continuation for %s: %v, want %v", ticker, err, want)
	}
}

// Distinguish the final vin's fee from the principal and keep both
// sides of a self-payment after the former holder has exited entirely.
func checkSponsorTransfers(t *testing.T, r *planChainRun, script []byte, ids ...string) {
	t.Helper()
	page, err := r.c.AccountTransfers(t.Context(), r.x.Chain, "gas", nil, indexapi.MaxItems)
	planOK(t, err)
	if page.Next != nil || page.Total != 4 || len(page.Rows) != 4 || len(ids) != 4 {
		t.Fatal("expected exactly four transfers after the final sponsor payment")
	}
	payer, sponsor := hex.EncodeToString(r.f.script), hex.EncodeToString(script)
	for i, row := range page.Rows {
		from, to, fee := []string{payer, payer, sponsor, sponsor}[i], []string{sponsor, sponsor, sponsor, payer}[i], sponsor
		if i == 0 {
			fee = payer
		}
		if row.TxID != ids[i] || row.FeePayer != fee || row.Fee.Cmp(acctGas(15)) != 0 || len(row.Payments) != 1 ||
			row.Payments[0].From != from || row.Payments[0].To != to ||
			row.Payments[0].Amount.Cmp(acctGas([]int64{15, 50, 35, 20}[i])) != 0 {
			t.Fatalf("transfer %d: fee and principal or self-payment lost", i)
		}
	}
	t.Log("asset-only GAS history recovered 15, sponsored 50, self 35 and final 20 even with a zero ending balance")
}

func checkExportTransfers(t *testing.T, c *xap.IndexClient, chain uint32, asset string, mixed, twins xap.BTCExportPreview) {
	t.Helper()
	tokens, err := c.AccountTransfers(t.Context(), chain, asset, nil, 1)
	planOK(t, err)
	gas, err := c.AccountTransfers(t.Context(), chain, "gas", nil, indexapi.MaxItems)
	planOK(t, err)
	if tokens.Heads != gas.Heads || tokens.Total != 1 || gas.Total != 2 || len(tokens.Rows) != 1 || len(gas.Rows) != 2 ||
		tokens.Next != nil || gas.Next != nil || tokens.Rows[0].TxID != mixed.HostTxID || gas.Rows[0].TxID != mixed.HostTxID ||
		gas.Rows[1].TxID != twins.HostTxID || tokens.Rows[0].Fee.Cmp(acctGas(32+3*wantCrossFee)) != 0 ||
		gas.Rows[0].Fee.Cmp(acctGas(32+3*wantCrossFee)) != 0 || gas.Rows[1].Fee.Cmp(acctGas(20+2*wantCrossFee)) != 0 {
		t.Fatal("expected one mixed transaction per asset and a second GAS source")
	}
	match := func(row xap.AccountTransfer, draft xap.BTCExportPreview, ordinals ...uint32) {
		t.Helper()
		if len(row.Payments) != len(ordinals) {
			t.Fatal("wrong number of transfer allocations")
		}
		for j, p := range row.Payments {
			o := draft.Body.Outputs[ordinals[j]]
			wantChain := o.SpendChain
			if wantChain == chain {
				wantChain = 0
			}
			if p.Output != ordinals[j] || p.Destination != wantChain || p.To != hex.EncodeToString(o.PublicCondition) {
				t.Fatal("original recipient index, destination or lock changed")
			}
			found := false
			for _, a := range o.PublicAssets {
				if p.Ticker == a.Ticker && p.Amount.Cmp(a.Amount) == 0 && a.Precision == p.Precision {
					found = true
				}
			}
			if !found {
				t.Fatal("asset quantity differs from the reviewed output")
			}
		}
	}
	match(tokens.Rows[0], mixed, 0, 3)
	match(gas.Rows[0], mixed, 1, 2)
	match(gas.Rows[1], twins, 0, 1)
}
