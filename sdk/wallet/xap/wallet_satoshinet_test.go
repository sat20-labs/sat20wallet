package xap_test

import (
	"bytes"
	"errors"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	spsbt "github.com/sat20-labs/satoshinet/btcutil/psbt"
	stxscript "github.com/sat20-labs/satoshinet/txscript"
	swire "github.com/sat20-labs/satoshinet/wire"
)

func TestSatoshiNetPSBTUsesSAT20Signer(t *testing.T) {
	root := satwallet.NewInternalWalletWithMnemonic(testMnemonic, "", &chaincfg.RegressionNetParams)
	w, err := xapsdk.NewHostWallet(root, 2)
	if err != nil {
		t.Fatal(err)
	}
	script, err := satwallet.GetP2TRpkScript(root.GetPubKeyByIndex(2))
	if err != nil {
		t.Fatal(err)
	}
	prev := swire.NewMsgTx(2)
	prev.AddTxIn(&swire.TxIn{})
	prev.AddTxOut(swire.NewTxOut(10000, swire.TxAssets{{Name: swire.AssetName{Protocol: "ordx", Type: "ft", Ticker: "test"}, Amount: *indexer.NewDecimal(100, 0)}}, script))
	tx := swire.NewMsgTx(2)
	tx.AddTxIn(&swire.TxIn{PreviousOutPoint: swire.OutPoint{Hash: prev.TxHash()}, Sequence: swire.MaxTxInSequenceNum})
	out := prev.Copy().TxOut[0]
	out.Value = 9000
	tx.AddTxOut(out)
	packet := &spsbt.Packet{UnsignedTx: tx, Inputs: []spsbt.PInput{{WitnessUtxo: prev.Copy().TxOut[0], NonWitnessUtxo: prev}}, Outputs: []spsbt.POutput{{}}}
	var before bytes.Buffer
	if err := packet.Serialize(&before); err != nil {
		t.Fatal(err)
	}
	signed, err := w.SignSatoshiNetPSBT(packet)
	if err != nil {
		t.Fatal(err)
	}
	var after bytes.Buffer
	if err := packet.Serialize(&after); err != nil || !bytes.Equal(before.Bytes(), after.Bytes()) {
		t.Fatal("caller packet changed", err)
	}
	if len(signed.Inputs[0].TaprootKeySpendSig) != 64 {
		t.Fatal("missing SatoshiNet signature")
	}
	signed.UnsignedTx.TxIn[0].Witness = swire.TxWitness{signed.Inputs[0].TaprootKeySpendSig}
	u := prev.TxOut[0]
	fetcher := stxscript.NewCannedPrevOutputFetcher(u.PkScript, u.Value, u.Assets)
	hashes := stxscript.NewTxSigHashes(signed.UnsignedTx, fetcher)
	vm, err := stxscript.NewEngine(u.PkScript, signed.UnsignedTx, 0, stxscript.StandardVerifyFlags, nil, hashes, u.Value, u.Assets, fetcher)
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.Execute(); err != nil {
		t.Fatal("native signature verification", err)
	}
	packet.Inputs[0].WitnessUtxo.Assets[0].Amount = *indexer.NewDecimal(101, 0)
	if result, err := w.SignSatoshiNetPSBT(packet); err == nil || result != nil {
		t.Fatal("conflicting asset prevout accepted")
	}
	if root.GetSubAccount() != 0 {
		t.Fatal("root account selection changed")
	}
}

// These doubles inject only backend failures; successful signature coverage
// above uses the real imported SDK and both native script engines.
type failingHostWallet struct{ common.Wallet }

func (w *failingHostWallet) Clone() common.Wallet {
	return &failingHostWallet{Wallet: w.Wallet.Clone()}
}
func (w *failingHostWallet) SignPsbt(p *psbt.Packet) error {
	p.Inputs[0].TaprootKeySpendSig = []byte{1}
	return errors.New("injected signer failure")
}

type nonCloningHostWallet struct{ common.Wallet }

func (w *nonCloningHostWallet) Clone() common.Wallet { return w }

func TestHostWalletRejectsAliasingClone(t *testing.T) {
	root := satwallet.NewInternalWalletWithMnemonic(testMnemonic, "", &chaincfg.RegressionNetParams)
	if _, err := xapsdk.NewHostWallet(&nonCloningHostWallet{Wallet: root}, 4); err == nil {
		t.Fatal("aliasing clone accepted")
	}
	if root.GetSubAccount() != 0 {
		t.Fatal("rejected clone mutated original")
	}
}

func TestHostWalletConcurrentSigning(t *testing.T) {
	root := satwallet.NewInternalWalletWithMnemonic(testMnemonic, "", &chaincfg.RegressionNetParams)
	w, err := xapsdk.NewHostWallet(root, 3)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			root.SetSubAccount(uint32(i))
			msg := []byte{1, byte(i)}
			sig, err := w.SignHostMessage(msg)
			if err != nil || !satwallet.VerifyMessageWithPubKey(w.PublicKey(), msg, sig) {
				t.Error("concurrent host signature", err)
			}
		}(i)
	}
	wg.Wait()
	if w.ID().SubAccountId != 3 {
		t.Fatal("adapter account drift")
	}
}
