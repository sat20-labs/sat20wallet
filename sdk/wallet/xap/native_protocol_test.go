//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Check B separately from protocol acceptance. Only admit the private
// modes named by the particular fixture, including its physical change.
func (p paymentModes) containsPart(x paymentModes) bool {
	return (!x.c || p.c) && (!x.m || p.m) && (!x.f || p.f)
}

func (c *IndexClient) ProtocolNativeM(t *testing.T, w *HostWallet, q NativeMRequest) (*wire.NativeXAPSemiSpendFull, error) {
	t.Helper()
	if s, e := c.SignNativeM(t.Context(), w, q); s != nil || !errors.Is(e, indexapi.ErrUnsupported) {
		t.Fatalf("native C/M wallet policy: %v", e)
	}
	return c.buildNativeM(t.Context(), w, q, nil, paymentModes{c: true, m: true}.containsPart)
}

// The same journey sweeps both transparent and private inputs into F.
// Decide from the confirmed prevout before attempting a signature.
func (c *IndexClient) FixtureNativeF(t *testing.T, w *HostWallet, q NativeFRequest) (*wire.NativeXAPFrame, error) {
	t.Helper()
	ctx := t.Context()
	p := paymentModes{f: true, c: q.ToC != nil, m: q.ToM != nil}
	p.nativePayments(q.Payments)
	prev, err := c.NativeTTransaction(ctx, q.Source.Hash.String())
	if err != nil {
		return nil, err
	}
	if uint64(q.Source.Index) >= uint64(len(prev.Outputs)) || !p.recordInput(prev.Outputs[q.Source.Index]) {
		t.Fatal("unavailable native F funding")
	}
	if !p.c && !p.m {
		return c.SignNativeF(ctx, w, q)
	}
	if s, e := c.SignNativeF(ctx, w, q); s != nil || !errors.Is(e, indexapi.ErrUnsupported) {
		t.Fatalf("native mixed F wallet policy: %v", e)
	}
	return c.buildNativeF(ctx, w, q, p.containsPart)
}

func (c *IndexClient) ProtocolBTCCExit(t *testing.T, w *HostWallet, p *txcore.CProver, op wire.OutPoint, to BTCMInvoice, pay ...txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	t.Helper()
	ctx := t.Context()
	if s, e := c.SignNativeToBTCC(ctx, w, p, op, to, pay...); s != nil || !errors.Is(e, indexapi.ErrUnsupported) {
		t.Fatalf("BTC C exit wallet policy: %v", e)
	}
	dst, e := btcAccountRecipient(to.Address, &chaincfg.RegressionNetParams)
	if e != nil {
		return nil, e
	}
	x := nativeExit{credit: p, pay: pay, dest: uint32(envelope.Regtest), condition: dst.PkScript, view: to.View, auth: to.Signature}
	return c.buildNativeM(ctx, w, NativeMRequest{Source: op}, &x, paymentModes{c: true, m: true, f: true}.containsPart)
}

func (c *IndexClient) ProtocolETHCExit(t *testing.T, w *HostWallet, p *txcore.CProver, op wire.OutPoint, to ETHMInvoice, pay ...txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	t.Helper()
	if s, e := c.SignNativeToETHC(t.Context(), w, p, op, to, pay...); s != nil || !errors.Is(e, indexapi.ErrUnsupported) {
		t.Fatalf("ETH C exit wallet policy: %v", e)
	}
	return c.ethTestExit(t, w, p, op, to, pay)
}

func (c *IndexClient) ProtocolETHMExit(t *testing.T, w *HostWallet, op wire.OutPoint, to ETHMInvoice, pay ...txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	t.Helper()
	if s, e := c.SignNativeMToETH(t.Context(), w, op, to, pay...); s != nil || !errors.Is(e, indexapi.ErrUnsupported) {
		t.Fatalf("ETH M exit wallet policy: %v", e)
	}
	return c.ethTestExit(t, w, nil, op, to, pay)
}

func (c *IndexClient) ethTestExit(t *testing.T, w *HostWallet, p *txcore.CProver, op wire.OutPoint, to ETHMInvoice, pay []txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	t.Helper()
	lock, e := txcore.EncodeEthereumEOACondition(accounteth.Chain, to.Address)
	if e != nil {
		return nil, e
	}
	x := nativeExit{credit: p, pay: pay, dest: accounteth.Chain, condition: lock, view: to.View, auth: to.Signature}
	return c.buildNativeM(t.Context(), w, NativeMRequest{Source: op}, &x, paymentModes{c: true, m: true, f: p == nil}.containsPart)
}
