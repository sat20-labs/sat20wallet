//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && (darwin || linux)

package xap

import (
	"errors"
	"testing"

	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// These test-only entry points require a wallet policy rejection, then
// build the same original for the independent Indexer acceptance test.
// Keep the normal preflight, proof, host signature and submission path.
func (c *IndexClient) ProtocolBTCBasket(t *testing.T, w *HostWallet, set *txcore.SemiVerifiers, q BTCBasketRequest) (*SignedBTCAccount, error) {
	t.Helper()
	if tx, err := c.SignBTCBasket(t.Context(), w, set, q); tx != nil || !errors.Is(err, indexapi.ErrUnsupported) {
		t.Fatalf("BTC mixed-mode wallet policy: %v", err)
	}
	return c.buildBTCBasket(t.Context(), w, set, q, nil)
}

func (c *IndexClient) ProtocolETHBasket(t *testing.T, w *HostWallet, set *txcore.SemiVerifiers, q ETHBasketRequest) (*ETHBasketDraft, error) {
	t.Helper()
	if draft, err := c.PrepareETHBasket(t.Context(), w, set, q); draft != nil || !errors.Is(err, indexapi.ErrUnsupported) {
		t.Fatalf("ETH mixed-mode wallet policy: %v", err)
	}
	return c.buildETHBasket(t.Context(), w, set, q, nil)
}

func (c *IndexClient) ProtocolBTCC(t *testing.T, w *HostWallet, p *txcore.CProver, q BTCCRequest) (*SignedBTCAccount, error) {
	t.Helper()
	if tx, err := c.SignBTCC(t.Context(), w, p, q); tx != nil || !errors.Is(err, indexapi.ErrUnsupported) {
		t.Fatalf("BTC mixed C wallet policy: %v", err)
	}
	return c.buildBTCC(t.Context(), w, p, q, nil, nil)
}

func (c *IndexClient) ProtocolETHC(t *testing.T, w *HostWallet, p *txcore.CProver, q ETHCRequest) (*ETHBasketDraft, error) {
	t.Helper()
	if draft, err := c.PrepareETHC(t.Context(), w, p, q); draft != nil || !errors.Is(err, indexapi.ErrUnsupported) {
		t.Fatalf("ETH mixed C wallet policy: %v", err)
	}
	return c.buildETHC(t.Context(), w, p, q, nil)
}
