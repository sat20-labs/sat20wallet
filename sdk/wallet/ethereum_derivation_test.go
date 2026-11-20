package wallet

import (
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
)

// Public mnemonic only. Expected private leaves were independently calculated
// with PBKDF2-HMAC-SHA512 and BIP32 CKDpriv, not with this wallet's HD helpers.
func TestEthereumWalletBIP4460Vectors(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	for _, tc := range []struct {
		index uint32
		leaf  string
	}{
		{0, "1ab42cc412b618bdea3a599e3c9bae199ebf030895b039e9db1e30dafb12b727"},
		{1, "9a983cb3d832fbde5ab49d692b7a8bf5b5d232479c99333d0fc8e1d21f1b55b6"},
		{3, "9ffce93c14680776a0c319c76b4c25e7ad03bd780bf47f27ae9153324dcac585"},
		{17, "763cd54858bbb95d9ae0988809b0860abc8ea9f5feca3a4402598dfec96a7191"},
	} {
		w := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.RegressionNetParams)
		w.SetSubAccount(tc.index)
		key, err := w.ethereumPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		got := hex.EncodeToString(key.Serialize())
		key.Zero()
		if got != tc.leaf {
			t.Fatalf("subaccount %d does not use m/44'/60'/0'/0/i", tc.index)
		}
		if w.GetSubAccount() != tc.index {
			t.Fatal("derivation changed selected subaccount")
		}
	}
}

func TestEthereumWalletBIP4460RejectsHardenedAddressIndex(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	for _, index := range []uint32{hdkeychain.HardenedKeyStart, ^uint32(0)} {
		w := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.RegressionNetParams)
		w.SetSubAccount(index)
		if _, err := w.GetEthereumAddress(); err == nil {
			t.Fatal("invalid address index was silently changed to a hardened path")
		}
	}
}

func TestXAPWalletFixedSeedBranch(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	w := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.RegressionNetParams)
	provider, ok := any(w).(interface {
		DeriveXAPSeed(uint32) ([32]byte, error)
	})
	if !ok {
		t.Fatal("wallet has no deterministic XAP seed branch")
	}
	for _, tc := range []struct {
		index uint32
		seed  string
	}{
		{0, "d79da8222acd4075d5cf2c8d21651cf0a29ca7058e3ad7991cf24bcbd41d293b"},
		{1, "712c2aa589ec9b1c43b7095763086820d8044bbfdfcfd81a42240708f5077505"},
		{3, "f08e3c5834f2d4290fba892bd9f297acc9726017a3f108dc8e1ac0281483a244"},
		{17, "051fcd0d602905b3d1e907c9b5e68050e74c7e68c2dfe24f66ab10af313641e3"},
	} {
		got, err := provider.DeriveXAPSeed(tc.index)
		if err != nil || hex.EncodeToString(got[:]) != tc.seed {
			t.Fatalf("XAP seed fixed-path vector %d failed: %v", tc.index, err)
		}
		clear(got[:])
	}
	if w.GetSubAccount() != 0 {
		t.Fatal("XAP derivation changed wallet selection")
	}
}
