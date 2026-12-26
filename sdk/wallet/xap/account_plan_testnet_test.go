//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && xap_testnet && (darwin || linux)

package xap_test

import (
	"math/big"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	asset "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/satoshinet/xaplocal"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Exercise the testnet wallet and verifier, with no network connection or
// public activation configuration. Only the first native prevout is seeded.
// Spend both outputs of the reviewed transfer, one on each external route.
func TestAccountPlanTestnet(t *testing.T) {
	// Keep the named-file test independent of the regtest node fixtures.
	const acctGasPrec, acctMaxData = 2, 8192
	acctGas := func(whole int64) *big.Int {
		return new(big.Int).Mul(big.NewInt(whole), big.NewInt(100))
	}
	planOK := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pins := xaplocal.Pins{Start: 1, ETHStart: 1, NativeStart: 1, Genesis: envelope.SepoliaGenesis,
		Gas: strings.Repeat("1", 64), Precision: acctGasPrec, PoolOwner: strings.Repeat("2", 64)}
	s, _, err := pins.Accounts(t.TempDir())
	planOK(t, err)
	if s.Chain != 1 || envelope.PlanNative != 257 || envelope.PlanETH != 513 || envelope.PlanETHID != 11155111 {
		t.Fatal("wrong test network")
	}
	root, _, err := wallet.NewInteralWallet(envelope.PlanBTCParams())
	planOK(t, err)
	host, err := xap.NewHostWallet(root, 0)
	planOK(t, err)
	lock, err := wallet.GetP2TRpkScript(root.GetPubKey())
	planOK(t, err)
	ctx := wire.NativeXAPContext{Universe: s.Rules.Bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.PlanNetwork}}
	name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}
	gas := txscript.NativeXAPRegisteredAsset{Deployment: txscript.NativeXAPDeployment{Chain: [2]byte{0, envelope.Testnet}, HostTxID: pins.Gas}, Precision: acctGasPrec}
	facts := map[wire.AssetName]txscript.NativeXAPRegisteredAsset{name: gas}
	coin := func(q int64) *wire.TxOut {
		return wire.NewTxOut(0, wire.TxAssets{{Name: name, Amount: asset.Decimal{Precision: acctGasPrec, Value: acctGas(q)}}}, lock)
	}
	id := wire.OutPoint{Hash: chainhash.Hash{3}, Index: 1}
	prev := map[wire.OutPoint]txscript.NativeXAPPrevout{id: {Output: coin(100), Assets: facts}}
	base, err := xap.PrepareNativeTransfer(ctx, 10, []*wire.TxIn{wire.NewTxIn(&id, nil, nil)}, []*wire.TxOut{coin(30), coin(50)}, prev, &gas, acctGas(20), new(big.Int), 0, acctMaxData)
	planOK(t, err)
	signed, err := host.SignNativeXAPTransparent(base, ctx, prev, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	sats, fee, err := txscript.VerifyNativeXAPTransparentTransfer(signed.FullBytes(), ctx, wire.TxVersion, base.TxID(), signed.WitnessID(), prev, &gas, 10, acctMaxData)
	planOK(t, err)
	if sats != 0 || fee.Cmp(acctGas(20)) != 0 {
		t.Fatal("wrong native T fee")
	}
	parent, _, err := wire.ParseNativeXAPTransparentFull(signed.FullBytes(), ctx, wire.TxVersion, acctMaxData)
	planOK(t, err)
	other := ctx
	other.ExecChain[1] = envelope.Regtest
	if _, _, err := wire.ParseNativeXAPTransparentFull(signed.FullBytes(), other, wire.TxVersion, acctMaxData); err == nil {
		t.Fatal("testnet payment was accepted as regtest")
	}
	t.Logf("testnet T payment verified, %d B, 20 GAS", len(signed.FullBytes()))
	layout := txcore.PlanLayouts{Universal: true, CWidth: 2, Budget: txcore.Budget{Bytes: 64000, Work: 350000}}
	files := fstest.MapFS{}
	pin, err := txcore.PreparePlanKeys(layout, func(name string, raw []byte) error {
		files[name] = &fstest.MapFile{Data: raw}
		return nil
	})
	planOK(t, err)
	keys, err := txcore.LoadPlanKeys(files, pin, true)
	planOK(t, err)
	budget, ok := keys.UniversalBudget()
	if !ok || budget != layout.Budget || keys.Prover == nil || !keys.Baskets.Universal() ||
		len(keys.Set.Pins()) != 1 || len(keys.Conversions)+len(keys.Moves) > 0 ||
		keys.C.SourceRelation(3) == "" || keys.C.SourceRelation(3) == keys.C.SourceRelation(2) {
		t.Fatal("expected one general transfer key and wide C support")
	}
	s.Instance = ""
	_, profile, err := txscript.BindPlanKeys(s, pins.Genesis, keys)
	planOK(t, err)
	v, err := profile.View(11, facts)
	planOK(t, err)
	slots := profile.Slots()
	f, err := profile.Full().KeysFor(1)
	planOK(t, err)
	sender, err := xap.DerivePersonalKeys(root, 0, ctx.Universe)
	planOK(t, err)
	defer sender.Clear()
	receive, err := xap.DerivePersonalKeys(root, 1, ctx.Universe)
	planOK(t, err)
	defer receive.Clear()
	to, err := receive.Recipient()
	planOK(t, err)
	target := txcore.Recipient{View: to.ViewPublicKey, OwnerRoot: to.Owner}
	for i, dest := range []uint32{envelope.PlanBTC, envelope.PlanETH} {
		op := wire.OutPoint{Hash: parent.TxHash(), Index: uint32(i)}
		source := txscript.NativeXAPPrevout{Output: parent.TxOut[i], Assets: facts}
		input, err := txscript.NativeTToFPrevious(v.Context, op, source)
		planOK(t, err)
		var seed fr.Element
		_, err = seed.SetRandom()
		planOK(t, err)
		out, back, data, proof, err := f.SelectT.BuildFPayment(v, txcore.NativeFCreateInputs{Public: []txcore.FullNativePublicInput{input}}, nil, nil, lock, dest, new(big.Int), slots, target, seed.Bytes(), sender.SenderRecovery)
		planOK(t, err)
		got, _, err := xwire.ParseFullD3Script(out.PkScript)
		if err != nil || got != dest || back != nil || len(proof) == 0 {
			t.Fatalf("wrong F destination %d: %v", dest, err)
		}
		base, err := wire.NewNativeXAPSpendBase(ctx, wire.TxVersion, []*wire.TxIn{wire.NewTxIn(&op, nil, nil)}, []*wire.TxOut{out}, data, 0, acctMaxData)
		planOK(t, err)
		raw, err := root.SignNativeToF(common.NativeToFSignRequest{NativeXAPTransparentSignRequest: common.NativeXAPTransparentSignRequest{
			Wallet: root.GetWalletId(), PublicKey: root.GetPubKey().SerializeCompressed(), Context: ctx, Base: base.BaseBytes(), TxID: base.TxID(),
			Previous: map[wire.OutPoint]txscript.NativeXAPPrevout{op: source}, HashType: txscript.SigHashDefault, MaxBytes: acctMaxData},
			Proof: proof, SpendSlot: profile.Slot()})
		if err != nil {
			t.Fatalf("sign testnet native T to F on %d after %d B proof: %v", dest, len(proof), err)
		}
		_, full, err := wire.ParseNativeXAPSpendFull(raw, ctx, wire.TxVersion, acctMaxData)
		planOK(t, err)
		charged, creation, err := txscript.VerifyNativeTToF(raw, ctx, base.TxID(), full.WitnessID(), v, source, slots, f.SelectT, acctMaxData)
		planOK(t, err)
		if charged.Sign() != 0 || creation == nil {
			t.Fatal("invalid native F exit result")
		}
		if _, _, err := txscript.VerifyNativeTToF(raw, other, base.TxID(), full.WitnessID(), v, source, slots, f.SelectT, acctMaxData); err == nil {
			t.Fatal("testnet F exit was accepted as regtest")
		}
		foreign := profile.Slots()
		foreign[0], foreign[2] = foreign[2], foreign[0]
		if _, _, err := txscript.VerifyNativeTToF(raw, ctx, base.TxID(), full.WitnessID(), v, source, foreign, f.SelectT, acctMaxData); err == nil {
			t.Fatal("testnet F exit was accepted with swapped external slots")
		}
		t.Logf("testnet T to F verified, chain %d, %d B signed, %d B proof", dest, len(raw), len(proof))
	}
}
