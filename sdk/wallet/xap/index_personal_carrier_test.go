package xap_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/indexapi"
)

type observingPersonalWallet struct {
	common.Wallet
	calls     *int
	mutate    bool
	afterSign func()
}

func (w *observingPersonalWallet) Clone() common.Wallet {
	return &observingPersonalWallet{Wallet: w.Wallet.Clone(), calls: w.calls, mutate: w.mutate, afterSign: w.afterSign}
}
func (w *observingPersonalWallet) SignPsbt(p *psbt.Packet) error {
	*w.calls++
	if w.mutate {
		p.UnsignedTx.TxOut[1].Value--
	}
	err := w.Wallet.SignPsbt(p)
	if w.afterSign != nil {
		w.afterSign()
	}
	return err
}
func personalTestFunding(t *testing.T, sub uint32, values ...int64) (*satwallet.InternalWallet, []xapsdk.BitcoinFeeInput) {
	t.Helper()
	root := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &chaincfg.RegressionNetParams)
	if root == nil {
		t.Fatal("existing wallet unavailable")
	}
	script, err := satwallet.GetP2TRpkScript(root.GetPubKeyByIndex(sub))
	if err != nil {
		t.Fatal(err)
	}
	inputs := make([]xapsdk.BitcoinFeeInput, len(values))
	for i, value := range values {
		prev := wire.NewMsgTx(2)
		prev.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{byte(i + 1)}, Index: 0}, nil, nil))
		prev.AddTxOut(wire.NewTxOut(value, script))
		var raw bytes.Buffer
		if err := prev.Serialize(&raw); err != nil {
			t.Fatal(err)
		}
		inputs[i] = xapsdk.BitcoinFeeInput{PreviousTransaction: raw.Bytes(), OutputIndex: 0}
	}
	return root, inputs
}
func (c *compactLive) checkBitcoinCarrier(t *testing.T) {
	p := c.checkAction(0)
	root, inputs := personalTestFunding(t, 3, 100000, 50000)
	calls := 0
	backend := &observingPersonalWallet{Wallet: root, calls: &calls}
	w, err := xapsdk.NewHostWallet(backend, 3)
	if err != nil {
		t.Fatal(err)
	}
	budget := xapsdk.BitcoinFeeBudget{FeeSat: 5000, MaxFeeSat: 6000, MinChangeSat: 330}
	signed, err := c.client.SignBitcoinCarrier(c.ctx, p, w, &chaincfg.RegressionNetParams, inputs, budget)
	if err != nil {
		t.Fatal("SDK P2TR carrier", err)
	}
	if calls != 1 || signed.FeeSat() != 5000 || signed.ChangeSat() != 145000 || signed.VBytes() <= 0 || root.GetSubAccount() != 0 {
		t.Fatal("signer or fee result differs", calls)
	}
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(signed.Bytes())); err != nil {
		t.Fatal(err)
	}
	if len(tx.TxIn) != 2 || len(tx.TxOut) != 2 || tx.TxOut[0].Value != 0 || tx.TxOut[1].Value != 145000 || tx.TxHash().String() != signed.HostTxID() {
		t.Fatal("carrier shape/fee")
	}
	payload, found, err := chainindex.OPReturn(tx.TxOut[0].PkScript, chainindex.MaxRecordBytes)
	if err != nil || !found || !bytes.Equal(payload, p.Bytes()) {
		t.Fatal("approved XAP action changed", err)
	}
	if signed.TxID() != p.TxID() || len(p.SUTXOIDs()) != 2 {
		t.Fatal("gas inputs replaced asset input/output identities")
	}
	for _, in := range tx.TxIn {
		if len(in.Witness) != 1 || len(in.Witness[0]) != 64 {
			t.Fatal("not a P2TR key-path signature")
		}
	}
	leaked := signed.Bytes()
	leaked[0] ^= 1
	if bytes.Equal(leaked, signed.Bytes()) {
		t.Fatal("signed bytes alias")
	}
	c.assertSpent(2, p.InputIDs(), false)
	c.psxtAbsent(p)
	t.Log("real SAT20 P2TR signer + local script verification; native 150000 -> change145000+fee5000; actual NoteID action and current input/output identities unchanged; no broadcast")
}
func (c *compactLive) checkBitcoinFunding(t *testing.T) {
	p := c.checkAction(0)
	root, base := personalTestFunding(t, 3, 100000)
	calls := 0
	w, err := xapsdk.NewHostWallet(&observingPersonalWallet{Wallet: root, calls: &calls}, 3)
	if err != nil {
		t.Fatal(err)
	}
	good := xapsdk.BitcoinFeeBudget{FeeSat: 5000, MaxFeeSat: 6000, MinChangeSat: 330}
	for _, name := range []string{"duplicate", "wrong-owner", "missing-output", "bad-previous", "trailing-bytes", "fee-exceeds-limit", "insufficient", "small-change", "wrong-network"} {
		t.Run(name, func(t *testing.T) {
			inputs := append([]xapsdk.BitcoinFeeInput(nil), base...)
			budget := good
			network := &chaincfg.RegressionNetParams
			switch name {
			case "duplicate":
				inputs = append(inputs, inputs[0])
			case "wrong-owner":
				_, other := personalTestFunding(t, 7, 100000)
				inputs = other
			case "missing-output":
				inputs[0].OutputIndex = 1
			case "bad-previous":
				inputs[0].PreviousTransaction = []byte{1, 2, 3}
			case "trailing-bytes":
				inputs[0].PreviousTransaction = append(bytes.Clone(inputs[0].PreviousTransaction), 0)
			case "fee-exceeds-limit":
				budget.MaxFeeSat = 4999
			case "insufficient":
				budget.FeeSat = 100001
				budget.MaxFeeSat = 100001
			case "small-change":
				budget.FeeSat = 99900
				budget.MaxFeeSat = 99900
			case "wrong-network":
				network = &chaincfg.TestNet3Params
			}
			got, err := c.client.SignBitcoinCarrier(c.ctx, p, w, network, inputs, budget)
			if err == nil || got != nil || calls != 0 {
				t.Fatal("invalid funding returned signed partial transaction", err, calls)
			}
		})
	}
}
func (c *compactLive) checkBitcoinMutation(t *testing.T) {
	for _, name := range []string{"signer-mutation", "view-changed-during-sign"} {
		t.Run(name, func(t *testing.T) {
			p := c.checkAction(0)
			root, inputs := personalTestFunding(t, 3, 100000)
			calls := 0
			backend := &observingPersonalWallet{Wallet: root, calls: &calls, mutate: name == "signer-mutation"}
			if name == "view-changed-during-sign" {
				backend.afterSign = func() { c.mineBTC(); c.waitHeads() }
			}
			w, err := xapsdk.NewHostWallet(backend, 3)
			if err != nil {
				t.Fatal(err)
			}
			signed, err := c.client.SignBitcoinCarrier(c.ctx, p, w, &chaincfg.RegressionNetParams, inputs, xapsdk.BitcoinFeeBudget{FeeSat: 5000, MaxFeeSat: 6000, MinChangeSat: 330})
			if err == nil || signed != nil || calls != 1 {
				t.Fatal("mutated/stale signature returned usable transaction", err)
			}
			if name == "view-changed-during-sign" && !errors.Is(err, indexapi.ErrChanged) {
				t.Fatal("expected changed view", err)
			}
		})
	}
}
func (c *compactLive) checkCanceledCarrier(t *testing.T) {
	p := c.checkAction(0)
	ctx, cancel := context.WithCancel(c.ctx)
	cancel()
	if err := c.client.CheckPrepared(ctx, p); err == nil {
		t.Fatal("canceled operation continued")
	}
	var missing *xapsdk.IndexClient
	if err := missing.CheckPrepared(c.ctx, p); err == nil {
		t.Fatal("nil client accepted")
	}
}
