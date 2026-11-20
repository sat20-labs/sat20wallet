package xap_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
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

func compactOK(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func compactHD(t *testing.T, sub uint32) *xapsdk.PersonalKeys {
	t.Helper()
	root := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if root == nil {
		t.Fatal("wallet unavailable")
	}
	k, e := xapsdk.DerivePersonalKeys(root, sub, compactUniverse)
	compactOK(t, e)
	t.Cleanup(k.Clear)
	return k
}
func shape(op envelope.Operation, role byte, ins, outs []int) txcore.Shape {
	return txcore.Shape{Operation: op, Role: role, Inputs: ins, Outputs: outs}
}
func TestCompactPrepareRegtest(t *testing.T) {
	if os.Getenv("XAP_SDK_COMPACT") != "1" {
		t.Skip("explicit owned NoteID node runner required")
	}
	dir := regtestRunDir(t)
	alice, pool := compactHD(t, 3), compactHD(t, 5)
	a, e := xapsdk.CompactRecipient(alice)
	compactOK(t, e)
	f, e := xapsdk.CompactRecipient(pool)
	compactOK(t, e)
	reg := asset.Registration{Ticker: "gas", IssuerRoot: a.OwnerRoot, Nonce: sha256.Sum256([]byte("noteid-gas-genesis")), Definition: asset.Definition{Mode: asset.Transparent, Precision: 2, MintAmount: big.NewInt(1000000000000), SelfMint: true, Supply: big.NewInt(1000000000000), Authority: a.OwnerRoot}}
	m := config.CompactParameters{TickerRule: asset.TickerRule{Version: 1, Height: 109}, Version: 2, Budget: liveBudget, Slots: map[byte]uint32{0: 2, 1: 258, 2: 514}, Gas: gas.Params{Context: envelope.Context{Universe: compactUniverse, Chain: 2}, Registration: reg, Pool: gas.Pool{Owner: f.OwnerRoot}, SUTXOPrice: big.NewInt(2), EntryPrice: big.NewInt(1), DeployUnits: 3, MintUnits: 2}}
	if os.Getenv("XAP_DEPLOYMENT") == "1" && os.Getenv("XAP_GAS_MULTIBATCH") != "1" {
		m.TickerRule.Height = 200 // fixed activation boundary for non-retroactivity
	}
	if os.Getenv("XAP_GAS_MULTIBATCH") == "1" {
		m.Gas.Registration.Definition.Supply = new(big.Int).Mul(m.Gas.Registration.Definition.MintAmount, big.NewInt(2))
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
	var encoded bytes.Buffer
	compactOK(t, gob.NewEncoder(&encoded).Encode(m))
	safetySave(t, filepath.Join(path, "compact.gob"), encoded.Bytes())
	seed, e := envelope.Encode(envelope.Envelope{Operation: envelope.Burn, Data: []byte("owned host bootstrap before NoteID activation")}, 10000)
	compactOK(t, e)
	for h := 102; h <= 108; h++ {
		safetySave(t, filepath.Join(dir, fmt.Sprintf("%d.bin", h)), seed)
	}
	prepareSatoshiNetFunding(t)
	t.Log("NOTEID_PARAMETERS_READY: offline fixed relations only; no runtime setup or original parameter overwrite")
}
