package wallet

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/account"
	bip39 "github.com/tyler-smith/go-bip39"
)

func TestWalletCatalogMaterialProofRejectsChangedCiphertext(t *testing.T) {
	const password = "catalog-test-password"
	manager, _, _ := newInactiveAccountGroup(t, accountRootWrapperTestMnemonic, password)
	id := manager.GetCurrentWalletId()
	if err := manager.UpdateWalletName(id, "Verified"); err != nil {
		t.Fatal(err)
	}
	info := manager.walletInfoMap[id]
	proof := info.catalogMaterial
	if proof.size == 0 {
		t.Fatal("missing verified material size after the first edit")
	}
	persistedBefore, err := manager.db.Read([]byte(getWalletDBKey(id)))
	if err != nil {
		t.Fatal(err)
	}
	info.Mnemonic[0] ^= 1
	err = manager.UpdateWalletName(id, "Must not commit")
	info.Mnemonic[0] ^= 1
	if err == nil {
		t.Fatal("an unchanged cache tag accepted a different encrypted credential")
	}
	persistedAfter, err := manager.db.Read([]byte(getWalletDBKey(id)))
	if err != nil || !bytes.Equal(persistedBefore, persistedAfter) {
		t.Fatal("failed credential check modified the wallet row")
	}
	if err := manager.EnsureAccount(id, 1, "New subaccount", "did:example:one"); err != nil {
		t.Fatal(err)
	}
	if manager.walletInfoMap[id].catalogMaterial != proof {
		t.Fatal("metadata-only change did not preserve credential evidence")
	}
}

func BenchmarkWalletCatalogRecoveryValidation(b *testing.B) {
	for _, n := range []int{1, 5, 10} {
		b.Run(fmt.Sprintf("wallets_%d", n), func(b *testing.B) {
			const password = "catalog-test-password"
			manager := &Manager{
				db: newMemoryKVDB(), walletInfoMap: make(map[int64]*WalletInfo),
			}
			for i := 0; i < n; i++ {
				entropy := make([]byte, 16)
				entropy[0] = byte(i)
				mnemonic, err := bip39.NewMnemonic(entropy)
				if err != nil {
					b.Fatal(err)
				}
				wallet := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.TestNet4Params)
				wallet.id = int64(i + 1)
				record, err := manager.prepareWalletSecret(mnemonic, password, WALLET_TYPE_MNEMONIC, wallet)
				if err != nil {
					b.Fatal(err)
				}
				manager.walletInfoMap[wallet.id] = &WalletInfo{WalletInDB: *record, Wallet: wallet}
			}
			root := walletFingerprint(manager.walletInfoMap[1].Wallet)
			manager.accountProfile = &accountManagementProfile{RootFingerprint: root}
			manager.accountSecret = make([]byte, 32)
			manager.accountPassword = password
			infos := manager.canonicalWalletInfosLocked()
			if err := manager.validateWalletRecoverySizeLocked(infos); err != nil {
				b.Fatal(err)
			}

			b.Run("legacy", func(b *testing.B) {
				for b.Loop() {
					state, err := manager.buildInitialManagedStateFromInfosLocked(password, root, infos)
					if err != nil {
						b.Fatal(err)
					}
					err = account.ValidateManagedState(state)
					for _, wallet := range state.Wallets {
						zeroBytes(wallet.Secret)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("verified", func(b *testing.B) {
				for b.Loop() {
					if err := manager.validateWalletRecoverySizeLocked(infos); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
