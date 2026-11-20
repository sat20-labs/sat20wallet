package xap_test

import (
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
)

type driftingEthereumWallet struct {
	common.Wallet
	override *string
	calls    *int
	after    bool
}

func (w *driftingEthereumWallet) Clone() common.Wallet {
	return &driftingEthereumWallet{w.Wallet.Clone(), w.override, w.calls, w.after}
}
func (w *driftingEthereumWallet) GetEthereumAddress() (string, error) {
	if *w.override != "" {
		return *w.override, nil
	}
	return w.Wallet.(common.EthereumWallet).GetEthereumAddress()
}
func (w *driftingEthereumWallet) SignEthereumTransaction(r common.EthereumSignRequest) ([]byte, error) {
	*w.calls++
	raw, err := w.Wallet.(common.EthereumWallet).SignEthereumTransaction(r)
	if w.after {
		*w.override = "0x0000000000000000000000000000000000001234"
	}
	return raw, err
}

func (c *compactLive) checkEthereumDrift(t *testing.T, p *xap.PreparedAction, network xap.EthereumNetwork, budget xap.EthereumFeeBudget) {
	root := c.root
	for _, phase := range []string{"before-sign", "after-sign"} {
		t.Run(phase, func(t *testing.T) {
			address := ""
			calls := 0
			backend := &driftingEthereumWallet{Wallet: root, override: &address, calls: &calls, after: phase == "after-sign"}
			w, err := xap.NewHostWallet(backend, 3)
			if err != nil {
				t.Fatal(err)
			}
			initial, err := w.EthereumAddress()
			if err != nil || initial == "" {
				t.Fatal(err)
			}
			if phase == "before-sign" {
				address = "0x0000000000000000000000000000000000001234"
			}
			got, err := c.client.SignEthereumCarrier(c.ctx, p, w, network, budget)
			if err == nil || got != nil {
				t.Fatal("changing ETH identity returned usable signed transaction")
			}
			if phase == "before-sign" && calls != 0 {
				t.Fatal("identity mismatch reached signer")
			}
			if phase == "after-sign" && calls != 1 {
				t.Fatal("test did not exercise post-sign identity check")
			}
			if root.GetSubAccount() != 0 {
				t.Fatal("derived view altered caller wallet")
			}
		})
	}
}
