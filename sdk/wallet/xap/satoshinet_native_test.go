package xap_test

import (
	"bytes"
	"math/big"
	"testing"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	assetcommon "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
)

// Exercise the normal SDK account and the common native Base, not a
// fixture-specific key derivation or fixed R:0 signer.
func TestHostWalletNativeTransparentSign(t *testing.T) {
	root := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	owner, err := xapsdk.NewHostWallet(root, 4)
	if err != nil {
		t.Fatal(err)
	}
	other, err := xapsdk.NewHostWallet(root, 5)
	if err != nil {
		t.Fatal(err)
	}
	pay, err := satwallet.GetP2TRpkScript(root.GetPubKeyByIndex(4))
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := satwallet.GetP2TRpkScript(root.GetPubKeyByIndex(5))
	if err != nil {
		t.Fatal(err)
	}
	ctx := snwire.NativeXAPContext{Universe: [32]byte{1}, ExecChain: [2]byte{1, 2}}
	name := snwire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: "gas"}
	assets := snwire.TxAssets{{Name: name, Amount: assetcommon.Decimal{Precision: 2, Value: big.NewInt(300)}}}
	a := snwire.OutPoint{Hash: snhash.Hash{1}, Index: 2}
	b := snwire.OutPoint{Hash: snhash.Hash{2}, Index: 3}
	previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{
		a: {Output: snwire.NewTxOut(0, assets.Clone(), pay), Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{
			name: {Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: (snhash.Hash{3}).String()}, Precision: 2},
		}},
		b: {Output: snwire.NewTxOut(10000, nil, pay)},
	}
	const cap = 32 << 10
	inputs := []*snwire.TxIn{snwire.NewTxIn(&a, nil, nil), snwire.NewTxIn(&b, nil, nil)}
	outputs := []*snwire.TxOut{snwire.NewTxOut(0, assets.Clone(), receiver), snwire.NewTxOut(9900, nil, pay)}
	base, err := snwire.NewNativeXAPTransparentSpendBase(ctx, snwire.TxVersion, inputs, outputs, []byte{0, 0, 0}, 0, cap)
	if err != nil {
		t.Fatal(err)
	}
	raw := base.BaseBytes()
	for _, hashType := range []snscript.SigHashType{snscript.SigHashDefault, snscript.SigHashAll} {
		full, err := owner.SignNativeXAPTransparent(base, ctx, previous, hashType, cap)
		if err != nil {
			t.Fatal(err)
		}
		if full.TxID() != base.TxID() || full.WitnessID() == full.TxID() || !bytes.Equal(raw, full.BaseBytes()) ||
			!bytes.Equal(base.BaseBytes(), raw) || base.WitnessSize() != 0 {
			t.Fatal("native signing changed the reviewed Base")
		}
		tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, cap)
		if err != nil {
			t.Fatal(err)
		}
		for _, in := range tx.TxIn {
			if len(in.Witness) != 1 {
				t.Fatal("missing key path witness")
			}
			sig := in.Witness[0]
			if hashType == snscript.SigHashDefault && len(sig) != 64 ||
				hashType == snscript.SigHashAll && (len(sig) != 65 || sig[64] != byte(hashType)) {
				t.Fatal("unexpected signature hash type")
			}
		}
	}
	if signed, err := other.SignNativeXAPTransparent(base, ctx, previous, snscript.SigHashDefault, cap); err == nil || signed != nil {
		t.Fatal("different subaccount signed another account's input")
	}
	if signed, err := owner.SignNativeXAPTransparent(base, ctx, map[snwire.OutPoint]snscript.NativeXAPPrevout{a: previous[a]}, snscript.SigHashDefault, cap); err == nil || signed != nil {
		t.Fatal("incomplete previous-output snapshot was signed")
	}
	wrong := ctx
	wrong.Universe[0] = 2
	if signed, err := owner.SignNativeXAPTransparent(base, wrong, previous, snscript.SigHashDefault, cap); err == nil || signed != nil {
		t.Fatal("different execution context was signed")
	}
	if signed, err := owner.SignNativeXAPTransparent(base, ctx, previous, snscript.SigHashNone, cap); err == nil || signed != nil {
		t.Fatal("unsupported partial signature hash was accepted")
	}
}
