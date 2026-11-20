package xap_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	idx "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil/psbt"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/indexapi"
)

type observingSNWallet struct {
	common.Wallet
	calls     *int
	mutation  string
	afterSign func()
}

func (w *observingSNWallet) Clone() common.Wallet {
	return &observingSNWallet{Wallet: w.Wallet.Clone(), calls: w.calls, mutation: w.mutation, afterSign: w.afterSign}
}
func (w *observingSNWallet) SignPsbt_SatsNet(p *psbt.Packet) error {
	*w.calls++
	switch w.mutation {
	case "value":
		p.UnsignedTx.TxOut[1].Value--
	case "assets":
		p.UnsignedTx.TxOut[1].Assets = wire.TxAssets{{Name: wire.AssetName{Protocol: "ordx", Type: "ft", Ticker: "injected"}, Amount: *idx.NewDecimal(1, 0)}}
	case "payload":
		p.UnsignedTx.TxOut[0].PkScript[len(p.UnsignedTx.TxOut[0].PkScript)-1] ^= 1
	}
	err := w.Wallet.SignPsbt_SatsNet(p)
	if err == nil && w.mutation == "signature" {
		p.Inputs[0].TaprootKeySpendSig[0] ^= 1
	}
	if w.afterSign != nil {
		w.afterSign()
	}
	return err
}
func snPersonalFunding(t *testing.T, sub uint32, values ...int64) (*satwallet.InternalWallet, []xapsdk.SatoshiNetFeeInput) {
	t.Helper()
	root := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if root == nil {
		t.Fatal("existing wallet unavailable")
	}
	script, err := satwallet.GetP2TRpkScript(root.GetPubKeyByIndex(sub))
	if err != nil {
		t.Fatal(err)
	}
	inputs := make([]xapsdk.SatoshiNetFeeInput, len(values))
	for i, value := range values {
		prev := wire.NewMsgTx(wire.TxVersion)
		prev.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{byte(i + 1)}}, nil, nil))
		prev.AddTxOut(wire.NewTxOut(value, nil, script))
		var raw bytes.Buffer
		if err := prev.Serialize(&raw); err != nil {
			t.Fatal(err)
		}
		inputs[i] = xapsdk.SatoshiNetFeeInput{PreviousTransaction: raw.Bytes()}
	}
	return root, inputs
}
func snBudget() xapsdk.SatoshiNetFeeBudget {
	return xapsdk.SatoshiNetFeeBudget{FeeSat: 1000, MaxFeeSat: 2000, MinChangeSat: 330}
}

func (c *compactLive) checkSNCarrier(t *testing.T) {
	p := c.checkAction(1)
	root, inputs := snPersonalFunding(t, 3, 100000, 50000)
	calls := 0
	w, err := xapsdk.NewHostWallet(&observingSNWallet{Wallet: root, calls: &calls}, 3)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := c.client.SignSatoshiNetCarrier(c.ctx, p, w, &chaincfg.RegressionNetParams, inputs, snBudget())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || signed.FeeSat() != 1000 || signed.ChangeSat() != 149000 || signed.VBytes() <= 0 || signed.TxID() != p.TxID() || root.GetSubAccount() != 0 {
		t.Fatal("wrong signing/fee result")
	}
	var tx wire.MsgTx
	r := bytes.NewReader(signed.Bytes())
	if err := tx.Deserialize(r); err != nil || r.Len() != 0 {
		t.Fatal("not canonical native bytes", err)
	}
	if len(tx.TxIn) != 2 || len(tx.TxOut) != 2 || tx.TxOut[0].Value != 0 || tx.TxOut[1].Value != 149000 || tx.TxHash().String() != signed.HostTxID() {
		t.Fatal("wrong native carrier")
	}
	for _, out := range tx.TxOut {
		if len(out.Assets) != 0 {
			t.Fatal("unexpected host asset movement")
		}
	}
	payload, found, err := chainindex.OPReturn(tx.TxOut[0].PkScript, chainindex.MaxRecordBytes)
	if err != nil || !found || !bytes.Equal(payload, p.Bytes()) {
		t.Fatal("approved action mutated", err)
	}
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	for i, in := range inputs {
		var prev wire.MsgTx
		if err := prev.Deserialize(bytes.NewReader(in.PreviousTransaction)); err != nil {
			t.Fatal(err)
		}
		point := wire.OutPoint{Hash: prev.TxHash(), Index: in.OutputIndex}
		if tx.TxIn[i].PreviousOutPoint != point {
			t.Fatal("fee input substituted")
		}
		fetcher.AddPrevOut(point, prev.TxOut[in.OutputIndex])
	}
	hashes := txscript.NewTxSigHashes(&tx, fetcher)
	for i, in := range tx.TxIn {
		prev := fetcher.FetchPrevOutput(in.PreviousOutPoint)
		vm, err := txscript.NewEngine(prev.PkScript, &tx, i, txscript.StandardVerifyFlags, nil, hashes, prev.Value, prev.Assets, fetcher)
		if err != nil {
			t.Fatal(err)
		}
		if err := vm.Execute(); err != nil {
			t.Fatal("independent native signature check", err)
		}
	}
	leak := signed.Bytes()
	leak[0] ^= 1
	if bytes.Equal(leak, signed.Bytes()) {
		t.Fatal("mutable signed result")
	}
	c.assertSpent(258, p.InputIDs(), false)
	c.psxtAbsent(p)
	t.Log("real SN signer and independent native script verification; current accepted XAP inputs unchanged; no broadcast")
}

func (c *compactLive) checkSNFunding(t *testing.T) {
	p := c.checkAction(1)
	root, original := snPersonalFunding(t, 3, 100000)
	calls := 0
	w, err := xapsdk.NewHostWallet(&observingSNWallet{Wallet: root, calls: &calls}, 3)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"assets", "zero-valued-asset", "duplicate", "wrong-owner", "trailing", "bad-encoding", "missing-output", "negative", "insufficient", "small-change", "over-budget", "wrong-genesis", "wrong-family", "canceled"} {
		t.Run(name, func(t *testing.T) {
			inputs := append([]xapsdk.SatoshiNetFeeInput(nil), original...)
			budget := snBudget()
			net := chaincfg.RegressionNetParams
			action := p
			ctx := c.ctx
			switch name {
			case "assets", "zero-valued-asset", "negative":
				var prev wire.MsgTx
				if err := prev.Deserialize(bytes.NewReader(inputs[0].PreviousTransaction)); err != nil {
					t.Fatal(err)
				}
				if name == "negative" {
					prev.TxOut[0].Value = -1
				} else {
					amount := int64(1)
					if name == "zero-valued-asset" {
						amount = 0
					}
					prev.TxOut[0].Assets = wire.TxAssets{{Name: wire.AssetName{Protocol: "ordx", Type: "ft", Ticker: "protected"}, Amount: *idx.NewDecimal(amount, 0)}}
				}
				var raw bytes.Buffer
				if err := prev.Serialize(&raw); err != nil {
					t.Fatal(err)
				}
				inputs[0].PreviousTransaction = raw.Bytes()
			case "duplicate":
				inputs = append(inputs, inputs[0])
			case "wrong-owner":
				_, inputs = snPersonalFunding(t, 7, 100000)
			case "trailing":
				inputs[0].PreviousTransaction = append(bytes.Clone(inputs[0].PreviousTransaction), 0)
			case "bad-encoding":
				inputs[0].PreviousTransaction = []byte{1, 2, 3}
			case "missing-output":
				inputs[0].OutputIndex = 3
			case "insufficient":
				budget.FeeSat = 100001
				budget.MaxFeeSat = 100001
			case "small-change":
				budget.FeeSat = 99900
				budget.MaxFeeSat = 99900
			case "over-budget":
				budget.MaxFeeSat = 999
			case "wrong-genesis":
				h := chainhash.Hash{7}
				net.GenesisHash = &h
			case "wrong-family":
				action = c.checkAction(0)
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			out, err := c.client.SignSatoshiNetCarrier(ctx, action, w, &net, inputs, budget)
			if err == nil || out != nil || calls != 0 {
				t.Fatal("unsafe input reached signer or returned partial bytes", err, calls)
			}
		})
	}
}

func (c *compactLive) checkSNMutation(t *testing.T) {
	for _, name := range []string{"value", "assets", "payload", "signature", "changed-view"} {
		t.Run(name, func(t *testing.T) {
			p := c.checkAction(1)
			root, inputs := snPersonalFunding(t, 3, 100000)
			calls := 0
			backend := &observingSNWallet{Wallet: root, calls: &calls, mutation: name}
			if name == "changed-view" {
				backend.afterSign = func() { c.tickSN(); c.waitHeads() }
			}
			w, err := xapsdk.NewHostWallet(backend, 3)
			if err != nil {
				t.Fatal(err)
			}
			out, err := c.client.SignSatoshiNetCarrier(c.ctx, p, w, &chaincfg.RegressionNetParams, inputs, snBudget())
			if err == nil || out != nil || calls != 1 {
				t.Fatal("mutated or obsolete native signature accepted", err)
			}
			if name == "changed-view" && !errors.Is(err, indexapi.ErrChanged) {
				t.Fatal("missing view error", err)
			}
			c.assertSpent(258, p.InputIDs(), false)
		})
	}
}
