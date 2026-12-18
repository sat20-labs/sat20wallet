//go:build xap_account_regtest

package xap_test

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/indexapi"
)

func checkFeeRange(t *testing.T, c *xap.IndexClient, q indexapi.FeeRangeRequest, mature, pending int64) indexapi.View {
	t.Helper()
	got, err := c.FeeRange(context.Background(), q)
	if err != nil || got.Total != big.NewInt(mature+pending).String() || got.Mature != big.NewInt(mature).String() ||
		got.Immature != big.NewInt(pending).String() {
		t.Fatalf("fees [%d,%d]: %+v, error %v, want mature %d pending %d", q.From, q.To, got, err, mature, pending)
	}
	return got.View
}

func TestAccountBTCRegtestFees(t *testing.T) {
	f, xctx, c, peer, spend := setupGasBatches(t, nil, 2)
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	const batch = 500_000_000_000
	// The second valid GAS mint has no minimum. Its voluntary 0.01 GAS
	// must come from the already matured first batch.
	nonce := liveMintNonce(t)
	mint := acctMint("gas", batch, big.NewInt(1))
	mint.Nonce = &nonce
	mint.Outputs[0].Assets[0].Precision = acctGasPrec
	tx, err := c.SignBTCAccount(ctx, f.host, net, xctx, acctReq(spend, mint, []string{f.addr}))
	if err != nil {
		t.Fatal(err)
	}
	paid := sendAcct(t, f, c, tx, 116).Result
	if !paid.Accepted() || paid.Minimum.Sign() != 0 || paid.Fee.Cmp(big.NewInt(1)) != 0 ||
		paid.GasNonce == nil || *paid.GasNonce != nonce {
		t.Fatalf("voluntary mint fee: %+v", paid)
	}
	checkGas := func(height, available, locked int64) indexapi.AccountStatus {
		t.Helper()
		s := acctReady(t, f, c, height)
		b := acctBalance(t, c, s, f.script, "gas")
		if b.Spendable.Cmp(big.NewInt(available)) != 0 || b.Immature.Cmp(big.NewInt(locked)) != 0 {
			t.Fatalf("h=%d GAS available=%s locked=%s, want %d and %d", height, b.Spendable, b.Immature, available, locked)
		}
		return s
	}
	checkGas(116, batch-1, batch)
	// Sending the entire spendable balance to self still requires the fee
	// up front. Neither the mint nor the self-credit can cover the shortfall.
	transfer := oneTransfer("gas", batch-1, acctGasPrec)
	transfer.GasFee = big.NewInt(1501)
	req := acctReq(acctChange(t, f, tx), transfer, []string{f.addr})
	if signed, err := c.SignBTCAccount(ctx, f.host, net, xctx, req); signed != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("GAS overdraft preflight: %v", err)
	}
	failed, err := xap.SignBTCAccount(ctx, f.host, net, xctx, req)
	if err != nil {
		t.Fatal(err)
	}
	r := sendAcct(t, f, c, failed, 117).Result
	if r.Accepted() || r.Minimum.Cmp(acctGas(15)) != 0 || r.Fee.Cmp(transfer.GasFee) != 0 ||
		len(r.Changes) != 1 || r.Changes[0].Delta.Cmp(big.NewInt(-1501)) != 0 {
		t.Fatalf("GAS payment should fail after charging the declared fee: %+v", r)
	}
	checkGas(117, batch-1502, batch)
	q := indexapi.FeeRangeRequest{Chain: xctx.Chain, From: 102, To: 117}
	view := checkFeeRange(t, c, q, 0, 1502)
	pinned := q
	pinned.ExpectedView = &view
	checkFeeRange(t, c, pinned, 0, 1502)
	acctBlocks(t, f, 4)
	checkGas(121, batch-1502, batch)
	checkFeeRange(t, c, q, 0, 1502)
	if _, err := c.FeeRange(ctx, pinned); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("stale live fee view: %v", err)
	}
	acctBlocks(t, f, 1)
	checkGas(122, 2*batch-1502, 0)
	acctReady(t, f, peer, 122)
	for _, svc := range []*xap.IndexClient{c, peer} {
		split := checkFeeRange(t, svc, q, 1, 1501)
		if split.Chains[0].Mature.Height != 116 {
			t.Fatalf("maturity frontier: %+v", split)
		}
	}
	stable := q
	stable.Scope = indexapi.Stable
	if _, err := c.FeeRange(ctx, stable); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("stable fee view returned pending block: %v", err)
	}
	stable.To = 116
	checkFeeRange(t, c, stable, 1, 0)
	acctBlocks(t, f, 1)
	s := checkGas(123, 2*batch-1502, 0)
	checkFeeRange(t, c, q, 1502, 0)
	dir := t.TempDir()
	replay, stop := liveStart(t, f, xctx, s.Rules.GasTxID, dir)
	acctReady(t, f, replay, 123)
	before := checkFeeRange(t, replay, q, 1502, 0)
	stop()
	reopened, _ := liveStart(t, f, xctx, s.Rules.GasTxID, dir)
	acctReady(t, f, reopened, 123)
	checkFeeRange(t, reopened, q, 1502, 0)
	q.ExpectedView = &before
	if _, err := reopened.FeeRange(ctx, q); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("fee view survived restart: %v", err)
	}
	t.Log("0.01 voluntary fee and 15.01 on a failed transfer matured separately at h=122 and h=123, replay and reopen agree")
}
