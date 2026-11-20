package xap_test

import (
	"bytes"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
)

// Public test mnemonic, never use for real funds.
const testMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

func TestSAT20WalletReuse(t *testing.T) {
	root := satwallet.NewInternalWalletWithMnemonic(testMnemonic, "", &chaincfg.RegressionNetParams)
	if root == nil {
		t.Fatal("SDK wallet construction failed")
	}
	w, err := xapsdk.NewHostWallet(root, 3)
	if err != nil {
		t.Fatal(err)
	}
	if root.GetSubAccount() != 0 {
		t.Fatal("adapter mutated the SDK's selected subaccount")
	}
	if w.ID().Id != root.GetId() || w.ID().SubAccountId != 3 || w.Address() != root.GetAddressByIndex(3) {
		t.Fatal("adapter did not preserve the SDK identity/address")
	}
	pub := w.PublicKey()
	if !bytes.Equal(pub, root.GetPubKeyByIndex(3).SerializeCompressed()) {
		t.Fatal("different payment key")
	}
	pub[0] ^= 1
	if bytes.Equal(pub, w.PublicKey()) {
		t.Fatal("public key query aliases internal state")
	}
	message := []byte("XAP integration test: host signature, not a Note authorization")
	sig, err := w.SignHostMessage(message)
	if err != nil || !satwallet.VerifyMessageWithPubKey(w.PublicKey(), message, sig) {
		t.Fatal("host signature", err)
	}
	root.SetSubAccount(7)
	sig, err = w.SignHostMessage(message)
	if err != nil || !satwallet.VerifyMessageWithPubKey(w.PublicKey(), message, sig) || w.ID().SubAccountId != 3 {
		t.Fatal("external account selection changed adapter signing identity", err)
	}
	restored := satwallet.NewInternalWalletWithMnemonic(testMnemonic, "", &chaincfg.RegressionNetParams)
	other, err := xapsdk.NewHostWallet(restored, 3)
	if err != nil || other.Address() != w.Address() || !bytes.Equal(other.PublicKey(), w.PublicKey()) {
		t.Fatal("existing SDK derivation was not reused", err)
	}
	if _, err := xapsdk.NewHostWallet(nil, 0); err == nil {
		t.Fatal("nil backend accepted")
	}
	var typedNil *satwallet.InternalWallet
	if _, err := xapsdk.NewHostWallet(typedNil, 0); err == nil {
		t.Fatal("typed nil backend accepted")
	}
	if _, err := w.SignBitcoinPSBT(nil); err == nil {
		t.Fatal("nil packet accepted")
	}
	if _, err := w.SignSatoshiNetPSBT(nil); err == nil {
		t.Fatal("nil SatoshiNet packet accepted")
	}
}

func TestBitcoinPSBTUsesSAT20Signer(t *testing.T) {
	root := satwallet.NewInternalWalletWithMnemonic(testMnemonic, "", &chaincfg.RegressionNetParams)
	w, err := xapsdk.NewHostWallet(root, 2)
	if err != nil {
		t.Fatal(err)
	}
	pkScript, err := satwallet.GetP2TRpkScript(root.GetPubKeyByIndex(2))
	if err != nil {
		t.Fatal(err)
	}
	prev := wire.NewTxOut(10000, pkScript)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(9000, pkScript))
	packet, err := psbt.NewFromUnsignedTx(tx)
	if err != nil {
		t.Fatal(err)
	}
	packet.Inputs[0].WitnessUtxo = prev
	var before bytes.Buffer
	if err := packet.Serialize(&before); err != nil {
		t.Fatal(err)
	}
	signed, err := w.SignBitcoinPSBT(packet)
	if err != nil {
		t.Fatal(err)
	}
	var after bytes.Buffer
	if err := packet.Serialize(&after); err != nil || !bytes.Equal(before.Bytes(), after.Bytes()) {
		t.Fatal("signing mutated caller packet", err)
	}
	if len(signed.Inputs[0].TaprootKeySpendSig) != 64 {
		t.Fatal("missing actual SDK Taproot signature")
	}
	if err := psbt.MaybeFinalizeAll(signed); err != nil {
		t.Fatal(err)
	}
	final, err := psbt.Extract(signed)
	if err != nil {
		t.Fatal(err)
	}
	fetcher := txscript.NewMultiPrevOutFetcher(map[wire.OutPoint]*wire.TxOut{tx.TxIn[0].PreviousOutPoint: prev})
	hashes := txscript.NewTxSigHashes(final, fetcher)
	engine, err := txscript.NewEngine(prev.PkScript, final, 0, txscript.StandardVerifyFlags, nil, hashes, prev.Value, fetcher)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Execute(); err != nil {
		t.Fatal("real SDK signature fails script validation", err)
	}
	packet.Inputs[0].WitnessUtxo = nil
	if got, err := w.SignBitcoinPSBT(packet); err == nil || got != nil {
		t.Fatal("missing UTXO returned success")
	}
	if root.GetSubAccount() != 0 {
		t.Fatal("signing switched the root account")
	}
}
