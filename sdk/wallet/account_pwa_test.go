package wallet

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/account"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/chaincfg"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

func TestAccountAmountPerBlockCoversRecoveryRecords(t *testing.T) {
	defaults := dkvsindexer.NetworkDefaults{
		Enabled:                  true,
		AutopayMinAmountPerBlock: "1",
		FullRecordFeePerBlock:    "0.1",
	}
	amount, err := accountAmountPerBlock(defaults, 100)
	require.NoError(t, err)
	require.Equal(t, "10", amount)
}

func TestAccountAmountPerBlockRespectsNetworkMinimum(t *testing.T) {
	defaults := dkvsindexer.NetworkDefaults{
		Enabled:                  true,
		AutopayMinAmountPerBlock: "12",
		FullRecordFeePerBlock:    "0.1",
	}
	amount, err := accountAmountPerBlock(defaults, 100)
	require.NoError(t, err)
	require.Equal(t, "12", amount)
}

func TestAccountStorageTestnetDefaultsProduceContinuousQuote(t *testing.T) {
	defaults := dkvsindexer.NetworkDefaultsForParams(&chaincfg.TestNetParams)
	require.Equal(t, "1", defaults.AutopayMinAmountPerBlock)
	require.Equal(t, "0.1", defaults.FullRecordFeePerBlock)
	amount, err := accountAmountPerBlock(defaults, 0)
	require.NoError(t, err)
	require.Equal(t, "10", amount)
	cost, err := multiplyDecimal(amount, accountPaidDefaultFundingBlocks)
	require.NoError(t, err)
	require.Equal(t, "10000", cost)
	annual, err := multiplyDecimal(amount, 2_628_000)
	require.NoError(t, err)
	require.Equal(t, "26280000", annual)
}

func TestAccountRecordCountRejectsInsufficientCapacity(t *testing.T) {
	_, err := normalizeAccountRecordCount(accountMinimumRecordCount - 1)
	require.Error(t, err)
	require.Less(t, accountRequiredRecords, accountMinimumRecordCount)
}

func TestAccountPaidStorageAuthorizationCanReuseActiveDelegate(t *testing.T) {
	defaults := dkvsindexer.NetworkDefaultsForParams(&chaincfg.TestNetParams)
	authorization := accountPaidStorageAuthorization(AccountIndexerLocation{
		Scheme: "https", Host: "indexer.test", Proxy: "satsnet/testnet",
	}, defaults, 100, "10", "10000", "", true, 1, 1)
	require.Empty(t, authorization.TransactionID)
	require.Equal(t, defaults.AutopayContract, authorization.Summary.ContractAddress)
	require.Contains(t, authorization.Summary.Description, "复用")
	require.Equal(t, "10", authorization.Summary.AmountPerBlock)
}

func TestPrepareAccountRestoreRejectsDuplicateIdentityWithoutWriting(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	database := newMemoryKVDB()
	manager := &Manager{
		db: database, status: &Status{SoftwareVer: SOFTWARE_VERSION, DBver: DB_VERSION, CurrentChain: "testnet"},
		walletInfoMap: make(map[int64]*WalletInfo),
	}
	backup := account.Backup{Version: account.BackupVersion, Wallets: []account.WalletBackup{
		{Name: "Root", Type: account.WalletMnemonic, Secret: []byte(mnemonic), AccountCount: 1, SubAccounts: []account.SubAccount{{Index: 0, Name: "Account 1"}}},
		{Name: "Duplicate", Type: account.WalletMnemonic, Secret: []byte(mnemonic), AccountCount: 1, SubAccounts: []account.SubAccount{{Index: 0, Name: "Account 1"}}},
	}}
	_, err := manager.prepareAccountRestoreLocked(backup, "password123")
	if err == nil {
		t.Fatal("duplicate wallet identity was accepted")
	}
	wallets, loadErr := loadAllWalletFromDB(database)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if len(wallets) != 0 {
		t.Fatalf("prepare phase wrote partial wallets: %d", len(wallets))
	}
}

func TestPersistPreparedAccountRestoreCommitsCatalogAndStatusTogether(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	database := newMemoryKVDB()
	manager := &Manager{
		db: database, status: &Status{SoftwareVer: SOFTWARE_VERSION, DBver: DB_VERSION, CurrentChain: "testnet"},
		walletInfoMap: make(map[int64]*WalletInfo),
	}
	originalStatus := manager.status
	backup := account.Backup{Version: account.BackupVersion, Wallets: []account.WalletBackup{{
		Name: "Root", Type: account.WalletMnemonic, Secret: []byte(mnemonic), AccountCount: 2,
		SubAccounts: []account.SubAccount{{Index: 0, Name: "Primary", DID: "did:root"}, {Index: 1, Name: "Second", DID: "did:second"}},
	}}}
	prepared, err := manager.prepareAccountRestoreLocked(backup, "password123")
	if err == nil {
		manager.mutex.Lock()
		err = manager.persistPreparedAccountRestoreLocked(prepared, nil, nil)
		manager.mutex.Unlock()
	}
	if err != nil {
		t.Fatal(err)
	}
	wallets, err := loadAllWalletFromDB(database)
	if err != nil {
		t.Fatal(err)
	}
	if len(wallets) != 1 || manager.wallet == nil || manager.status.CurrentWallet == 0 {
		t.Fatalf("restored state is incomplete: wallets=%d status=%+v", len(wallets), manager.status)
	}
	if manager.status != originalStatus {
		t.Fatal("account restore replaced the live status pointer")
	}
	encodedStatus, err := database.Read([]byte(DB_KEY_STATUS))
	if err != nil || len(encodedStatus) == 0 {
		t.Fatalf("status was not committed with wallets: %v", err)
	}
}

func TestPreparedCatalogCannotDiscardAnInterruptedRGB11CoreBlock(t *testing.T) {
	t.Run("still-pending", func(t *testing.T) { testPreparedCatalogSurvivesRGB11CorePublication(t, false) })
	t.Run("already-acknowledged", func(t *testing.T) { testPreparedCatalogSurvivesRGB11CorePublication(t, true) })
}

func testPreparedCatalogSurvivesRGB11CorePublication(t *testing.T, acknowledge bool) {
	t.Helper()
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	database := newMemoryKVDB()
	owner := &Manager{
		db: database, status: newDefaultStatus(), walletInfoMap: make(map[int64]*WalletInfo),
		cfg:          &sdkcommon.Config{Mode: SERVER_NODE, Chain: "testnet"},
		utxoLockerL1: NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN),
	}
	parent := l1CarrierFixturePoint(50, "consumed before wallet restore")
	block, raw := l1CarrierFixtureBlock(t, parent, &wire.OutPoint{Index: 3}, 11)
	require.NoError(t, owner.SaveBlockMonitorProgress(true, int(parent.Height), parent.Hash, 7))
	backup := account.Backup{Version: account.BackupVersion, Wallets: []account.WalletBackup{{
		Name: "Root", Type: account.WalletMnemonic, Secret: []byte(mnemonic), AccountCount: 1,
		SubAccounts: []account.SubAccount{{Index: 0, Name: "Primary"}},
	}}}
	prepared, err := owner.prepareAccountRestoreLocked(backup, "password123")
	require.NoError(t, err)
	require.Nil(t, prepared.status.L1PendingEffects)

	view, err := owner.l1PublicationViewLocked()
	require.NoError(t, err)
	h := &rgb11DepositHandoff{view: view, obligation: l1ApplyObligation{Block: block, ParentHash: parent.Hash},
		scope: "test scope", contractURL: "test contract", outpoint: "point:0", witness: []byte("signed witness")}
	batch, err := NewAtomicWriteBatch(database)
	require.NoError(t, err)
	finish, err := h.stageFrontier(&rgb11Manager{Manager: owner}, batch, true)
	require.NoError(t, err)
	err = batch.Flush()
	finish(err == nil)
	batch.Close()
	require.NoError(t, err)
	if acknowledge {
		encoded, err := hex.DecodeString(raw)
		require.NoError(t, err)
		observation, err := btcutil.NewBlockFromBytes(encoded)
		require.NoError(t, err)
		require.NoError(t, owner.CheckL1BlockForCheckpoint(context.Background(), observation, block.Height))
		require.NoError(t, owner.SaveBlockMonitorProgress(true, int(block.Height), block.Hash, 7))
		require.Nil(t, owner.status.L1PendingEffects)
	}

	owner.mutex.Lock()
	err = owner.persistPreparedAccountRestoreLocked(prepared, nil, nil)
	owner.mutex.Unlock()
	require.NoError(t, err)
	require.NotZero(t, owner.status.CurrentWallet, "the original wallet catalog transaction must still complete")
	reopened := loadStatusFromDB(database)
	expected := parent
	if acknowledge {
		expected = block
	}
	require.Equal(t, int(expected.Height), reopened.SyncHeightL1)
	require.Equal(t, expected.Hash, reopened.BlockHashMapL1[int(expected.Height)])
	require.Equal(t, owner.status.L1PendingEffects, reopened.L1PendingEffects)
	if !acknowledge {
		require.NotNil(t, reopened.L1PendingEffects)
		require.Equal(t, block, reopened.L1PendingEffects.Block)
	}
}
