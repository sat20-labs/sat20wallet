package xap_test

import (
	"bytes"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
)

func TestHostSignerFailureLeavesCallerUntouched(t *testing.T) {
	root := satwallet.NewInternalWalletWithMnemonic(testMnemonic, "", &chaincfg.RegressionNetParams)
	w, err := xapsdk.NewHostWallet(&failingHostWallet{Wallet: root}, 0)
	if err != nil {
		t.Fatal(err)
	}
	script, err := satwallet.GetP2TRpkScript(root.GetPubKeyByIndex(0))
	if err != nil {
		t.Fatal(err)
	}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{1}}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(9000, script))
	packet, err := psbt.NewFromUnsignedTx(tx)
	if err != nil {
		t.Fatal(err)
	}
	packet.Inputs[0].WitnessUtxo = wire.NewTxOut(10000, script)
	var before bytes.Buffer
	if err := packet.Serialize(&before); err != nil {
		t.Fatal(err)
	}
	if result, err := w.SignBitcoinPSBT(packet); err == nil || result != nil {
		t.Fatal("signer error returned partial success")
	}
	var after bytes.Buffer
	if err := packet.Serialize(&after); err != nil || !bytes.Equal(before.Bytes(), after.Bytes()) {
		t.Fatal("failed signer mutated caller", err)
	}
	packet.UnsignedTx.TxIn[0] = nil
	if result, err := w.SignBitcoinPSBT(packet); err == nil || result != nil {
		t.Fatal("nil transaction input accepted")
	}
}
