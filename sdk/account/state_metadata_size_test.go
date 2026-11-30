package account

import (
	"bytes"
	"compress/flate"
	"math/rand"
	"strings"
	"testing"
)

func TestManagedStateMetadataSizeMatchesCanonicalPlaintext(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	root, deleted := strings.Repeat("a", 64), strings.Repeat("b", 64)
	wallet := ManagedWallet{
		Fingerprint: root, Name: " Root  wallet ", Type: WalletMnemonic,
		Secret:       []byte(" " + strings.ReplaceAll(mnemonic, " ", "  ") + " "),
		AccountCount: 2, SubAccounts: []SubAccount{
			{Index: 0, Name: "  First  account "},
			{Index: 1, DID: "did:example:other"},
		},
		SPEnabled: []uint32{1},
	}
	state := ManagedState{Version: ManagedStateVersion, RootFingerprint: root, Wallets: []ManagedWallet{
		{Fingerprint: deleted, Deleted: true}, wallet,
	}}
	n, err := ManagedMaterialSize(wallet.Type, wallet.Secret)
	if err != nil || n != len(mnemonic) {
		t.Fatalf("canonical material size: %d, %v", n, err)
	}
	sizes := map[string]int{root: n}
	old, err := normalizedManagedState(state)
	if err != nil {
		t.Fatal(err)
	}
	_, expected, err := marshalManagedState(old, nil)
	if err != nil {
		t.Fatal(err)
	}
	state.Wallets[1].Secret = nil
	shape, err := normalizeManagedState(state, false)
	if err != nil {
		t.Fatal(err)
	}
	_, size, err := marshalManagedState(shape, sizes)
	if err != nil || expected != size {
		t.Fatalf("metadata and canonical plaintext lengths differ: %d/%d %v", size, expected, err)
	}
	if fits, err := ManagedStateMetadataFits(state, sizes); err != nil || !fits {
		t.Fatalf("small valid catalog: %t, %v", fits, err)
	}

	for i := range state.Wallets[1].SubAccounts {
		state.Wallets[1].SubAccounts[i].DID = "did:example:duplicate"
	}
	if _, err := ManagedStateMetadataFits(state, sizes); err == nil {
		t.Fatal("did not preserve DID uniqueness")
	}
}

func TestManagedStateMetadataNearLimitRequiresExactCompression(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	root := strings.Repeat("a", 64)
	state := ManagedState{Version: ManagedStateVersion, RootFingerprint: root, Wallets: []ManagedWallet{{
		Fingerprint: root, Name: "Wallet", Type: WalletMnemonic, Secret: []byte(mnemonic),
		AccountCount: 2, SubAccounts: []SubAccount{
			{Index: 0, Name: strings.Repeat("a", 4000), DID: strings.Repeat("b", 4000)},
			{Index: 1, Name: "second"},
		},
	}}}
	state.Wallets[0].SubAccounts[1].DID = strings.Repeat("c", 2000)
	plain, err := normalizedManagedState(state)
	if err != nil {
		t.Fatal(err)
	}
	_, size, err := marshalManagedState(plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	state.Wallets[0].SubAccounts[1].DID += strings.Repeat("c", MaxRecoveryObjectSize-size)
	sizes := map[string]int{root: len(mnemonic)}
	if fits, err := ManagedStateMetadataFits(state, sizes); err != nil || fits {
		t.Fatalf("near-limit catalog should use exact codec: %t, %v", fits, err)
	}
	if err := ValidateManagedState(state); err != nil {
		t.Fatalf("canonical compression rejected a valid near-limit catalog: %v", err)
	}
	state.Wallets[0].SubAccounts[1].DID += "c"
	if _, err := ManagedStateMetadataFits(state, sizes); err == nil {
		t.Fatal("fast path accepted too much decompressed recovery data")
	}
}

// This exercises the conservative bound against the pinned Go codec, including
// incompressible input and boundaries around DEFLATE's match granularity.
func TestManagedStateSmallDeflateBound(t *testing.T) {
	rng := rand.New(rand.NewSource(212))
	for _, size := range []int{1, 257, 258, 260, 4095, 4096, MaxRecoveryObjectSize - 42, MaxRecoveryObjectSize} {
		raw := make([]byte, size)
		_, _ = rng.Read(raw)
		var out bytes.Buffer
		writer, err := flate.NewWriter(&out, flate.BestCompression)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if out.Len() > size+10 {
			t.Fatalf("best compression exceeded validated envelope bound: %d -> %d", size, out.Len())
		}
	}
}
