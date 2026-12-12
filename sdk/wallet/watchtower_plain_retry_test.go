package wallet

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func TestTowerRetriesPlainPunishFee(t *testing.T) {
	dir := t.TempDir()
	database := NewKVDB(dir)
	if database == nil {
		t.Fatal("fixture database unavailable")
	}
	t.Cleanup(func() { _ = database.Close() })
	wallet := NewInternalWalletWithMnemonic(channelHeartbeatTestMnemonic, "", GetChainParam())
	manager := &Manager{db: database, wallet: wallet}
	tower := newWatchTower(manager, false)
	manager.watchTower = tower
	channel := &Channel{ChannelInDB: *NewChannelInDB(), manager: manager, localWallet: wallet}
	channel.LocalChanCfg.PaymentKey = wallet.GetPaymentPubKey()
	_, other := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{9}, 32))
	channelID, err := GetP2WSHaddress(channel.LocalChanCfg.PaymentKey.SerializeCompressed(), other.SerializeCompressed())
	if err != nil {
		t.Fatal(err)
	}
	channel.ChannelId = channelID
	channel.RemoteCommitment = NewChannelCommitment()

	revocationKey, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{7}, 32))
	redeem, err := txscript.NewScriptBuilder().AddOp(txscript.OP_IF).
		AddData(revocationKey.PubKey().SerializeCompressed()).AddOp(txscript.OP_CHECKSIG).
		AddOp(txscript.OP_ELSE).AddOp(txscript.OP_FALSE).AddOp(txscript.OP_ENDIF).Script()
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(redeem)
	prevScript, err := txscript.NewScriptBuilder().AddOp(txscript.OP_0).AddData(hash[:]).Script()
	if err != nil {
		t.Fatal(err)
	}
	parent := wire.NewMsgTx(wire.TxVersion)
	parent.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 2}, nil, nil))
	parent.AddTxOut(wire.NewTxOut(100_000, prevScript))
	channel.RemoteCommitment.CommitTx = parent
	destination, err := GetP2TRpkScript(channel.LocalChanCfg.PaymentKey)
	if err != nil {
		t.Fatal(err)
	}
	redirect, err := GetP2TRpkScript(other)
	if err != nil {
		t.Fatal(err)
	}
	point := wire.OutPoint{Hash: parent.TxHash()}
	fetch := txscript.NewMultiPrevOutFetcher(map[wire.OutPoint]*wire.TxOut{point: parent.TxOut[0]})
	signed := func(fee int64, script []byte) *wire.MsgTx {
		t.Helper()
		spend := wire.NewMsgTx(wire.TxVersion)
		spend.AddTxIn(wire.NewTxIn(&point, nil, nil))
		spend.AddTxOut(wire.NewTxOut(parent.TxOut[0].Value-fee, script))
		sig, err := txscript.RawTxInWitnessSignature(spend, txscript.NewTxSigHashes(spend, fetch), 0,
			parent.TxOut[0].Value, redeem, txscript.SigHashAll, revocationKey)
		if err != nil {
			t.Fatal(err)
		}
		spend.TxIn[0].Witness = wire.TxWitness{sig, []byte{1}, redeem}
		if err := VerifySignedTx(spend, fetch); err != nil {
			t.Fatalf("fixture must actually sign the revoked output: %v", err)
		}
		return spend
	}
	old := signed(800, destination)
	retry := signed(1_500, destination)
	// The coordinator owns authorized fee changes. The signed-only tower
	// must not reinterpret or replace an already durable remedy.
	store := func(tx *wire.MsgTx) error {
		return manager.recordSTPRevocation(channel, parent, []*wire.MsgTx{tx}, nil)
	}
	if err := store(old); err != nil {
		t.Fatal(err)
	}
	if err := tower.AddCommitTx(channel, parent, []*wire.MsgTx{retry}); err != errSTPPunishChainChanged {
		t.Fatalf("signed-only Watchtower accepted a different remedy: %v", err)
	}
	if err := store(signed(1_500, redirect)); err == nil {
		t.Fatal("valid signatures could redirect the existing punishment")
	}
	invalid := retry.Copy()
	invalid.TxIn[0].Witness[0][5] ^= 1
	if err := store(invalid); err == nil {
		t.Fatal("a different fee with a failed signature escaped the retry gate")
	}
	channel.RemoteCommitment.RecoveryProofs = map[string][]byte{"rgb11": []byte("ambiguous old recovery")}
	if err := store(retry); err == nil {
		t.Fatal("an ambiguous old recovery obligation was treated as proof-free")
	}
	channel.RemoteCommitment.RecoveryProofs = nil
	if err := store(retry); err != nil {
		t.Fatalf("same authorized ordinary spend could not use the caller's different fee: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database = NewKVDB(dir)
	if database == nil {
		t.Fatal("failed cold reopen")
	}
	manager.db = database
	tower = newWatchTower(manager, false)
	gotChannel, got, err := tower.GetPunishTx(parent.TxID())
	if err != nil || gotChannel != channel.ChannelId || len(got) != 1 || !equalSTPBitcoinTx(got[0], retry) {
		t.Fatalf("fee replacement lost across restart: %v", err)
	}
}
