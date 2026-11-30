package wallet

import (
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	"github.com/stretchr/testify/require"
)

func TestManagedWalletCatalogCallbackFollowsActualImportChange(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	w := NewInternalWalletWithMnemonic(mnemonic, "", GetChainParam())
	require.NotNil(t, w)
	id, fingerprint := w.GetId(), walletFingerprint(w)
	database := newMemoryKVDB()
	manager := &Manager{
		db:     database,
		wallet: w,
		status: &Status{CurrentWallet: id, CurrentChain: "testnet"},
		walletInfoMap: map[int64]*WalletInfo{id: {
			WalletInDB: WalletInDB{Id: id, Accounts: 1, Type: WALLET_TYPE_MNEMONIC,
				Name: "Local", AccountNames: map[uint32]string{0: "Account 1"}},
			Wallet: w,
		}},
		accountProfile: &accountManagementProfile{AccountID: "test-account", RootFingerprint: fingerprint},
	}
	manager.utxoLockerL1 = NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	rgb, err := newRGB11Manager(manager, database, manager.utxoLockerL1, nil)
	require.NoError(t, err)
	manager.rgbManager = rgb

	var published []WalletCatalogEntry
	manager.SetWalletCatalogUpdateCallback(func() {
		// An immediate client read must see the new catalog and hold no locks
		// from the publication. Even a metadata-only edit emits the event.
		published = append(published, manager.GetWalletCatalog()[0])
	})
	state := account.ManagedState{
		Version: account.ManagedStateVersion, RootFingerprint: fingerprint,
		Wallets: []account.ManagedWallet{syncTestWallet(fingerprint, "Local")},
	}
	require.NoError(t, manager.importAccountWallets(state))
	require.Empty(t, published)
	state.Wallets[0].Name = "Remote"
	require.NoError(t, manager.importAccountWallets(state))
	require.Len(t, published, 1)
	require.Equal(t, "Remote", published[0].Name)
	require.NoError(t, manager.importAccountWallets(state))
	require.Len(t, published, 1)
	state.Wallets[0].SubAccounts[0].DID = "did:example:updated"
	require.NoError(t, manager.importAccountWallets(state))
	require.Len(t, published, 2)
	require.Equal(t, "did:example:updated", published[1].Accounts[0].DID)
}
