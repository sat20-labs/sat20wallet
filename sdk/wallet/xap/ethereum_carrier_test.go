package xap_test

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
)

type ethObservedWallet struct {
	common.Wallet
	calls  *int
	mutate bool
	after  func()
}

func (w *ethObservedWallet) Clone() common.Wallet {
	return &ethObservedWallet{w.Wallet.Clone(), w.calls, w.mutate, w.after}
}
func (w *ethObservedWallet) GetEthereumAddress() (string, error) {
	return w.Wallet.(common.EthereumWallet).GetEthereumAddress()
}
func (w *ethObservedWallet) SignEthereumTransaction(r common.EthereumSignRequest) ([]byte, error) {
	*w.calls++
	if w.mutate {
		var old types.Transaction
		if err := old.UnmarshalBinary(r.UnsignedTransaction); err != nil {
			return nil, err
		}
		raw, err := types.NewTx(&types.DynamicFeeTx{ChainID: old.ChainId(), Nonce: old.Nonce(), Gas: old.Gas(), GasTipCap: old.GasTipCap(), GasFeeCap: old.GasFeeCap(), To: old.To(), Value: big.NewInt(1), Data: old.Data()}).MarshalBinary()
		if err != nil {
			return nil, err
		}
		r.UnsignedTransaction = raw
	}
	b, e := w.Wallet.(common.EthereumWallet).SignEthereumTransaction(r)
	if w.after != nil {
		w.after()
	}
	return b, e
}
func (c *compactLive) checkEthereumCarrier(t *testing.T, p *xap.PreparedAction, n xap.EthereumNetwork, b xap.EthereumFeeBudget) {
	root := c.root
	calls := 0
	w, err := xap.NewHostWallet(&ethObservedWallet{Wallet: root, calls: &calls}, 3)
	if err != nil {
		t.Fatal(err)
	}
	address, err := w.EthereumAddress()
	if err != nil {
		t.Fatal(err)
	}
	signed, err := c.client.SignEthereumCarrier(c.ctx, p, w, n, b)
	if err != nil {
		t.Fatal(err)
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(signed.Bytes()); err != nil {
		t.Fatal(err)
	}
	from, err := types.Sender(types.NewLondonSigner(n.ChainID), &tx)
	if err != nil || calls != 1 || from.Hex() != address || tx.To() == nil || tx.To().Hex() != address || tx.Value().Sign() != 0 || !bytes.Equal(tx.Data(), p.Bytes()) || tx.Nonce() != 7 || signed.HostTxID() != tx.Hash().Hex() || signed.TxID() != p.TxID() {
		t.Fatal("wrong signed carrier", err)
	}
	if signed.MaxFeeWei().Cmp(b.MaxFeeWei) != 0 || root.GetSubAccount() != 0 {
		t.Fatal("fee or selected account changed")
	}
	raw := signed.Bytes()
	raw[0] ^= 1
	if bytes.Equal(raw, signed.Bytes()) {
		t.Fatal("mutable result")
	}
	fee := signed.MaxFeeWei()
	fee.SetInt64(0)
	if signed.MaxFeeWei().Sign() == 0 {
		t.Fatal("mutable fee")
	}
	c.assertSpent(514, p.InputIDs(), false)
	c.psxtAbsent(p)
}
func (c *compactLive) checkEthereumInvalid(t *testing.T, p *xap.PreparedAction, network xap.EthereumNetwork, budget xap.EthereumFeeBudget) {
	root := c.root
	for _, name := range []string{"chain-zero", "chain-negative", "missing-genesis", "wrong-genesis", "missing-cap", "tip-too-high", "negative-tip", "zero-gas", "over-budget", "unsupported-wallet", "mutated-value", "view-changed", "canceled"} {
		t.Run(name, func(t *testing.T) {
			n, b := network, budget
			calls := 0
			backend := &ethObservedWallet{Wallet: root, calls: &calls}
			ctx := c.ctx
			var signer common.Wallet = backend
			switch name {
			case "chain-zero":
				n.ChainID = new(big.Int)
			case "chain-negative":
				n.ChainID = big.NewInt(-1)
			case "missing-genesis":
				n.Genesis = ""
			case "wrong-genesis":
				n.Genesis = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			case "missing-cap":
				b.MaxFeePerGas = nil
			case "tip-too-high":
				b.MaxPriorityFeePerGas = big.NewInt(21e9)
			case "negative-tip":
				b.MaxPriorityFeePerGas = big.NewInt(-1)
			case "zero-gas":
				b.GasLimit = 0
			case "over-budget":
				b.MaxFeeWei = big.NewInt(1)
			case "unsupported-wallet":
				signer = &nonEthereumWallet{Wallet: root}
			case "mutated-value":
				backend.mutate = true
			case "view-changed":
				backend.after = func() { c.tickETH(); c.waitHeads() }
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(c.ctx)
				cancel()
			}
			w, err := xap.NewHostWallet(signer, 3)
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.client.SignEthereumCarrier(ctx, p, w, n, b)
			if err == nil || got != nil {
				t.Fatal("invalid carrier returned usable transaction", name, err)
			}
			if name != "mutated-value" && name != "view-changed" && calls != 0 {
				t.Fatal("invalid request reached signer")
			}
		})
	}
}

type nonEthereumWallet struct{ common.Wallet }

func (w *nonEthereumWallet) Clone() common.Wallet {
	return &nonEthereumWallet{Wallet: w.Wallet.Clone()}
}
