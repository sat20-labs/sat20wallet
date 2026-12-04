package wallet

import (
	"encoding/json"
	"testing"

	"github.com/btcsuite/btcd/wire"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

func TestSTPAssetSignWire(t *testing.T) {
	manager := &Manager{}
	call := func(reason, raw string) (*STPAssetSignContext, error) {
		return manager.ValidateSTPAssetSignRequest(&wwire.SignReq{SignRequest: wwire.SignRequest{
			Reason: reason, CommitHeight: -1, MoreData: []byte(raw),
		}})
	}
	if ctx, err := call("contract", `{"tx1":[]}`); err != nil || ctx != nil {
		t.Fatalf("ordinary envelope unexpectedly dispatches a protocol: %v", err)
	}
	for _, malformed := range []string{
		`{"AssetDependencies":{}}`,
		`{"assetDependencies":{},"AssetDependencies":{}}`,
		`{"assetDependencies":{"rgb11":"AQ==","RGB11":"Ag=="}}`,
		`{"assetDependencies":{"unknown":"AQ=="}}`,
		`{"assetDependencies":{"rgb11":""}}`,
		`{"assetDependencies":{"RGB11":"e30="}}`,
		`{"assetDependencies":{"rgb11":"e30=","RGB11":"e30="}}`,
		`{"assetDependencies":{"rgb11":null}}`,
	} {
		if _, err := call("contract", malformed); err == nil {
			t.Fatalf("accepted invalid dependency envelope %s", malformed)
		}
	}

	proof := &RGB11SigningProof{Consignment: []byte("protocol payload")}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	rawTx, err := EncodeMsgTx(tx)
	if err != nil {
		t.Fatal(err)
	}
	dependencies, err := rgbSignToWire(rgb11SigningDependency{Proof: proof})
	if err != nil {
		t.Fatal(err)
	}
	more, err := json.Marshal(&wwire.RemoteSignMoreData{
		Tx: []*wwire.TxSignInfo{{Tx: rawTx, L1Tx: true}}, Action: "unstake", AssetDependencies: dependencies,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := call("unstake", string(more))
	if err != nil || ctx == nil {
		t.Fatalf("authorized unstake route did not select asset dependency: %v", err)
	}
	wrong := tx.Copy()
	wrong.TxOut[0].Value--
	if _, err := ctx.RebuildChannelSend(wrong); err == nil {
		t.Fatal("unstake dependency was reused for another transaction")
	}
	if _, err := call("stub", string(more)); err == nil {
		t.Fatal("an unrelated signing route accepted the same dependency")
	}
}
