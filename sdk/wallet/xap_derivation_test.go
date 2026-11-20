package wallet

import (
	"bytes"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
)

func TestXAPWalletSeedRestoreAndIsolation(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	w := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.RegressionNetParams)
	before := w.masterkey.String() // public test root only; never printed or persisted
	seed, err := w.DeriveXAPSeed(3)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(seed[:])
	clone := w.Clone().(*InternalWallet)
	clone.SetSubAccount(17)
	got, err := clone.DeriveXAPSeed(3)
	if err != nil || got != seed {
		t.Fatal("selection changed explicit XAP account", err)
	}
	restored := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.MainNetParams)
	again, err := restored.DeriveXAPSeed(3)
	if err != nil || again != seed {
		t.Fatal("master restore or host selection changed XAP branch", err)
	}
	other, err := w.DeriveXAPSeed(4)
	if err != nil || other == seed {
		t.Fatal("subaccount separation", err)
	}
	changed := NewInternalWalletWithMnemonic(mnemonic, "other BIP39 passphrase", &chaincfg.RegressionNetParams)
	other, err = changed.DeriveXAPSeed(3)
	if err != nil || other == seed {
		t.Fatal("BIP39 passphrase ignored", err)
	}
	if w.masterkey.String() != before {
		t.Fatal("master was mutated or cleared")
	}
	// These paths deliberately are not the existing channel/account wrapper.
	for _, purpose := range []uint32{44, 86, 1017, 1018} {
		h := uint32(hdkeychain.HardenedKeyStart)
		key, err := derivePersonalPath(w.masterkey, []uint32{h + purpose, h, h + 3, h, h})
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(key.Serialize(), seed[:]) {
			key.Zero()
			t.Fatal("XAP reuses another purpose")
		}
		key.Zero()
	}
	if w.GetSubAccount() != 0 || clone.GetSubAccount() != 17 {
		t.Fatal("XAP changed wallet selection")
	}
}

func TestXAPWalletSeedUnsupportedSources(t *testing.T) {
	var absent *InternalWallet
	for _, w := range []*InternalWallet{absent, {}, ethTestWallet(t)} {
		if seed, err := w.DeriveXAPSeed(0); err == nil || seed != ([32]byte{}) {
			t.Fatal("non-HD source produced a seed")
		}
	}
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	w := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.RegressionNetParams)
	for _, index := range []uint32{hdkeychain.HardenedKeyStart, ^uint32(0)} {
		if seed, err := w.DeriveXAPSeed(index); err == nil || seed != ([32]byte{}) {
			t.Fatal("overflow index produced a seed")
		}
	}
	pub, err := w.masterkey.Neuter()
	if err != nil {
		t.Fatal(err)
	}
	watch := &InternalWallet{masterkey: pub}
	if seed, err := watch.DeriveXAPSeed(0); err == nil || seed != ([32]byte{}) {
		t.Fatal("xpub produced a private seed")
	}
}

func TestXAPWalletConcurrentCloneDerivations(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	// Do NOT pre-derive on this root: clones must also be safe before the shared
	// master has any cached public key. New paths derive only on detached copies.
	w := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.RegressionNetParams)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		clone := w.Clone().(*InternalWallet)
		clone.SetSubAccount(uint32(i))
		wg.Add(1)
		go func(index uint32, c *InternalWallet) {
			defer wg.Done()
			for j := 0; j < 3; j++ {
				a, err := c.GetEthereumAddress()
				if err != nil || a == "" {
					t.Error("ETH concurrent derive", err)
					return
				}
				k, err := c.DeriveXAPSeed(index)
				if err != nil || k == ([32]byte{}) {
					t.Error("XAP concurrent derive", err)
					return
				}
				clear(k[:])
			}
		}(uint32(i), clone)
	}
	wg.Wait()
	if w.GetSubAccount() != 0 {
		t.Fatal("clones altered root selection")
	}
}
