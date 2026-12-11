package xap_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/txcore"
)

var compactUniverse = sha256.Sum256([]byte("XAP-NoteID-basket-three-real-devchains-20261109"))
var liveBudget = txcore.Budget{Bytes: 64000, Work: 4000000}

const (
	compactNativeTMode = "XAP_SDK_BTC_NATIVE_T"
	btcETHFullMode     = "XAP_SDK_BTC_ETH_FULL_F"
	btcETHFullLive     = "compact-btc-eth-full-f-data"
)

func checkBTCETHFullSelect(t *testing.T) bool {
	t.Helper()
	mode := os.Getenv(btcETHFullMode)
	if mode == "" || mode == "0" {
		return false
	}
	if mode != "1" || os.Getenv("XAP_SDK_COMPACT") != "1" || runtime.GOOS != "darwin" ||
		compactETMode() || os.Getenv(compactNativeMMode) == "1" || compactM2Enabled() ||
		os.Getenv(compactNativeFMode) == "1" || os.Getenv(compactNativeTMode) == "1" ||
		os.Getenv("XAP_SDK_NATIVE_T_ETH_D3") == "1" || os.Getenv(ethSNMode) == "1" ||
		os.Getenv("XAP_SDK_ET_LOCAL_T") == "1" || os.Getenv("XAP_SDK_ET_LOCAL_F") == "1" ||
		os.Getenv("XAP_SDK_ET_LOCAL_M") == "1" || os.Getenv("XAP_DEPLOYMENT") == "1" ||
		os.Getenv("XAP_DEPLOYMENT_BOUNDARY") == "1" || os.Getenv("XAP_GAS_MULTIBATCH") == "1" ||
		os.Getenv("XAP_PSXT") == "1" {
		t.Fatal("BTC→ETH F requires its exclusive owned Darwin three-host fixture")
	}
	return true
}

func compactOK(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func compactHD(t *testing.T, sub uint32) *xapsdk.PersonalKeys {
	return compactHDIn(t, sub, compactUniverse)
}
func compactHDIn(t *testing.T, sub uint32, universe [32]byte) *xapsdk.PersonalKeys {
	t.Helper()
	root := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if root == nil {
		t.Fatal("wallet unavailable")
	}
	k, e := xapsdk.DerivePersonalKeys(root, sub, universe)
	compactOK(t, e)
	t.Cleanup(k.Clear)
	return k
}
func shape(op envelope.Operation, role byte, ins, outs []int) txcore.Shape {
	return txcore.Shape{Operation: op, Role: role, Inputs: ins, Outputs: outs}
}
func TestCompactPrepareRegtest(t *testing.T) {
	if mode, set := os.LookupEnv(ethSNMode); set && mode != "0" {
		t.Fatal("use the separately named ETH→SN setup entrypoint")
	}
	if os.Getenv("XAP_SDK_COMPACT") != "1" {
		t.Skip("explicit owned NoteID node runner required")
	}
	if os.Getenv(compactNativeFMode) == "1" {
		t.Fatal("use the explicit owned native F setup entrypoint")
	}
	if os.Getenv(btcETHFullMode) == "1" {
		t.Fatal("use the explicit owned BTC→ETH F setup entrypoint")
	}
	if os.Getenv(compactNativeTMode) == "1" {
		t.Fatal("use the explicit owned native T setup entrypoint")
	}
	prepareCompactRegtest(t, nil)
}

func prepareCompactRegtest(t *testing.T, isolated func(*config.CompactParameters, string)) {
	t.Helper()
	dir := regtestRunDir(t)
	nativeM := os.Getenv(compactNativeMMode) == "1"
	nativeM2 := compactM2Enabled()
	if nativeM2 && !nativeM {
		t.Fatal("native M2 needs its existing owned native M runner")
	}
	if nativeM && (runtime.GOOS != "darwin" || compactETMode() || os.Getenv("XAP_DEPLOYMENT") == "1" ||
		os.Getenv("XAP_GAS_MULTIBATCH") == "1" || os.Getenv("XAP_PSXT") == "1") {
		t.Fatal("native M proof provisioning is only for its owned Darwin fixture")
	}
	universe := compactUniverse
	if compactETMode() || nativeM || isolated != nil {
		var err error
		universe, err = envelope.NetworkUniverse(envelope.Regtest)
		compactOK(t, err)
	}
	alice, pool := compactHDIn(t, 3, universe), compactHDIn(t, 5, universe)
	a, e := xapsdk.CompactRecipient(alice)
	compactOK(t, e)
	f, e := xapsdk.CompactRecipient(pool)
	compactOK(t, e)
	reg := asset.Registration{Ticker: "gas", IssuerRoot: a.OwnerRoot, Nonce: sha256.Sum256([]byte("noteid-gas-genesis")), Definition: asset.Definition{Mode: asset.Transparent, Precision: 2, MintAmount: big.NewInt(1000000000000), SelfMint: true, Supply: big.NewInt(1000000000000), Authority: a.OwnerRoot}}
	m := config.CompactParameters{TickerRule: asset.TickerRule{Version: 1, Height: 109}, Version: 2, Budget: liveBudget, Slots: map[byte]uint32{0: 2, 1: 258, 2: 514}, Gas: gas.Params{Context: envelope.Context{Universe: universe, Chain: 2}, Registration: reg, Pool: gas.Pool{Owner: f.OwnerRoot}}}
	if os.Getenv("XAP_DEPLOYMENT") == "1" && os.Getenv("XAP_GAS_MULTIBATCH") != "1" {
		m.TickerRule.Height = 200 // fixed activation boundary for non-retroactivity
	}
	// M2 exercises two independent ordinary business flows from real Gas batches.
	if os.Getenv("XAP_GAS_MULTIBATCH") == "1" || compactETMode() || nativeM2 {
		m.Gas.Registration.Definition.Supply = new(big.Int).Mul(m.Gas.Registration.Definition.MintAmount, big.NewInt(2))
	}
	if compactETMode() {
		m.Gas.Registration.Definition.Supply = new(big.Int).Mul(m.Gas.Registration.Definition.MintAmount, big.NewInt(int64(etGasBatches())))
	}
	path := filepath.Join(dir, "compact-params")
	compactOK(t, os.Mkdir(path, 0700))
	shapes := []txcore.Shape{
		shape(envelope.Deploy, 0, nil, nil), shape(envelope.Deploy, 0, []int{1}, []int{1}),
		shape(envelope.Mint, 0, nil, []int{1, 1, 1}), shape(envelope.Mint, 0, []int{1}, []int{1, 1, 1}),
		shape(envelope.Transfer, 0, []int{1, 1}, []int{1, 1, 1}), shape(envelope.Transfer, 0, []int{1}, []int{1}), shape(envelope.Transfer, 0, []int{1}, []int{1, 1}),
		shape(envelope.Transfer, 0, []int{1, 1}, []int{2}), shape(envelope.Transfer, 0, []int{2}, []int{2, 2}), shape(envelope.Transfer, 0, []int{2, 2}, []int{2}), shape(envelope.Transfer, 0, []int{2}, []int{2}),
		// Preview one payment while preserving the other real basket asset.
		// Generated only in this owned run, never a production parameter change.
		shape(envelope.Transfer, 0, []int{2}, []int{1, 2}),
		// The base basket/preview checks create an account-scoped maker offer
		// even when the optional PSXT/deep-reorg batch is disabled.
		shape(envelope.Transfer, txcore.PSXTMaker, []int{2}, []int{2, 1}),
	}
	if os.Getenv("XAP_DEPLOYMENT") == "1" {
		shapes = []txcore.Shape{
			shape(envelope.Deploy, 0, nil, nil), shape(envelope.Deploy, 0, []int{1}, []int{1}),
			shape(envelope.Mint, 0, nil, []int{1, 1, 1}), shape(envelope.Mint, 0, []int{1}, []int{1, 1, 1}),
			shape(envelope.Mint, 0, []int{1}, []int{1, 1}),
			shape(envelope.Transfer, 0, []int{1}, []int{1}), shape(envelope.Transfer, 0, []int{1}, []int{1, 1}),
			shape(envelope.Transfer, 0, []int{1, 1}, []int{1, 1}),
		}
	}
	if os.Getenv("XAP_PSXT") == "1" {
		shapes = append(shapes, shape(envelope.Transfer, txcore.PSXTMaker, []int{1}, []int{1, 1}), shape(envelope.Transfer, txcore.PSXTTaker, []int{1, 1}, []int{1, 1, 1}))
	}
	if compactETMode() || nativeM || isolated != nil { // The public profile still requires one Compact manifest relation.
		shapes = shapes[:1]
	}
	for _, s := range shapes {
		p, _, e := txcore.NewDevelopment(s, liveBudget)
		compactOK(t, e)
		raw, digest, e := p.DevelopmentParameters()
		compactOK(t, e)
		profile := config.CompactProfile{Shape: s, Digest: digest}
		safetySave(t, filepath.Join(path, profile.File()), raw)
		m.Profiles = append(m.Profiles, profile)
		t.Logf("OFFLINE_NOTEID op=%d role=%d inputs=%v outputs=%v constraints=%d parameter_bytes=%d", s.OperationKind(), s.Role, s.Inputs, s.Outputs, p.Constraints(), len(raw))
	}
	if nativeM {
		layouts := []txcore.SemiLayout{compactNativeMSemiLayout(nativeM2)}
		if nativeM2 {
			layouts = append(layouts, compactNativeM2Layout())
		}
		for _, layout := range layouts {
			raw, digest, err := txcore.PrepareSemiDevelopment(layout, liveBudget)
			compactOK(t, err)
			safetySave(t, filepath.Join(path, layout.Relation()+".bin"), raw)
			m.SemiProfiles = append(m.SemiProfiles, config.SemiProfile{Layout: layout, Digest: digest})
		}
	}
	if compactETPrivateBTCMints() {
		for _, tier := range []txcore.DisclosureTier{txcore.TierAssetHidden, txcore.TierFullyHidden} {
			relation, raw, digest, err := txcore.PrepareBTCPrivateMintDev(tier, 1, true, liveBudget)
			compactOK(t, err)
			profile := config.MintProfile{Relation: relation, Tier: tier, GasInputs: 1, HasChange: true, Digest: digest}
			safetySave(t, filepath.Join(path, profile.File()), raw)
			m.MintProfiles = append(m.MintProfiles, profile)
		}
		if *btcBasketCase {
			for _, layout := range btcBasketLayouts() {
				_, raw, digest, err := txcore.PrepareBasketDev(layout, liveBudget)
				compactOK(t, err)
				profile := config.BasketProfile{Layout: layout, Digest: digest}
				safetySave(t, filepath.Join(path, profile.File()), raw)
				m.BasketProfiles = append(m.BasketProfiles, profile)
			}
		} else {
			layout := etBTCSemiSpendLayout()
			raw, digest, err := txcore.PrepareSemiDevelopment(layout, liveBudget)
			compactOK(t, err)
			safetySave(t, filepath.Join(path, layout.Relation()+".bin"), raw)
			m.SemiProfiles = append(m.SemiProfiles, config.SemiProfile{Layout: layout, Digest: digest})
			relation, raw, digest, err := txcore.PrepareBTCFullMintSpendDev(true, liveBudget)
			compactOK(t, err)
			safetySave(t, filepath.Join(path, relation+".bin"), raw)
			m.BTCFullMintSpendPin = digest
		}
	}
	if isolated != nil {
		isolated(&m, path)
	}
	var encoded bytes.Buffer
	compactOK(t, gob.NewEncoder(&encoded).Encode(m))
	safetySave(t, filepath.Join(path, "compact.gob"), encoded.Bytes())
	seed, e := envelope.Encode(envelope.Envelope{Operation: envelope.Burn, Data: []byte("owned host bootstrap before NoteID activation")}, 10000)
	compactOK(t, e)
	for h := 102; h <= 108; h++ {
		safetySave(t, filepath.Join(dir, fmt.Sprintf("%d.bin", h)), seed)
	}
	if !nativeM && isolated == nil {
		prepareSatoshiNetFunding(t)
	}
	t.Log("NOTEID_PARAMETERS_READY: offline fixed relations only; no runtime setup or original parameter overwrite")
}
