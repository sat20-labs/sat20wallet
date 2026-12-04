package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"

	spsbt "github.com/sat20-labs/satoshinet/btcutil/psbt"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"

	db "github.com/sat20-labs/indexer/common"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/account"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
)

var (
	ErrWalletAlreadyExists        = errors.New("wallet already exists")
	ErrWalletCatalogUnverifiable  = errors.New("wallet catalog cannot be verified")
	ErrInPlaceChainSwitchDisabled = errors.New("in-place chain switch is disabled; release and recreate the manager")
)

// rejectDuplicateWalletLocked compares the stable node-key fingerprint while
// holding Manager.mutex. Locked mnemonic/private-key entries are decrypted in
// memory with the import password; no catalog entry is switched or rewritten.
func (p *Manager) rejectDuplicateWalletLocked(candidate common.Wallet, password string) error {
	want := walletFingerprint(candidate)
	if want == "" {
		return ErrWalletCatalogUnverifiable
	}
	for id, info := range p.walletInfoMap {
		if info == nil {
			return fmt.Errorf("%w: wallet %d is nil", ErrWalletCatalogUnverifiable, id)
		}
		value := info.Wallet
		if value == nil {
			if info.Type == WALLET_TYPE_MONITOR {
				continue
			}
			secret, err := p.loadWalletSecret(info, password)
			if err != nil {
				return fmt.Errorf("%w: wallet %d", ErrWalletCatalogUnverifiable, id)
			}
			switch info.Type {
			case WALLET_TYPE_MNEMONIC:
				value = NewInternalWalletWithMnemonic(secret, "", GetChainParam())
			case WALLET_TYPE_PRIVKEY:
				privateKey, decodeErr := hex.DecodeString(secret)
				if decodeErr == nil {
					value, _, decodeErr = NewInternalWalletWithPrivKey(privateKey, GetChainParam())
				}
				if decodeErr != nil {
					return fmt.Errorf("%w: wallet %d", ErrWalletCatalogUnverifiable, id)
				}
			default:
				return fmt.Errorf("%w: wallet %d type %d", ErrWalletCatalogUnverifiable, id, info.Type)
			}
		}
		fingerprint := walletFingerprint(value)
		if fingerprint == "" {
			return fmt.Errorf("%w: wallet %d", ErrWalletCatalogUnverifiable, id)
		}
		if fingerprint == want {
			return fmt.Errorf("%w: wallet %d", ErrWalletAlreadyExists, id)
		}
	}
	return nil
}

func NewManager(cfg *common.Config, db db.KVDB) *Manager {
	Log.Infof("sat20wallet_ver:%s, DB_ver:%s", SOFTWARE_VERSION, DB_VERSION)

	//////////
	indexer.CHAIN = cfg.Chain

	http := NewHTTPClient()
	l1IndexerMgr := NewIndexerRPCClientMgr()
	l1 := NewIndexerClient(cfg.IndexerL1.Scheme, cfg.IndexerL1.Host, cfg.IndexerL1.Proxy, http)
	l1IndexerMgr.Set(l1)

	l2IndexerMgr := NewIndexerRPCClientMgr()
	l2 := NewIndexerClient(cfg.IndexerL2.Scheme, cfg.IndexerL2.Host, cfg.IndexerL2.Proxy, http)
	l2IndexerMgr.Set(l2)

	var l12, l22 *IndexerClient
	if cfg.SlaveIndexerL1 != nil {
		l12 = NewIndexerClient(cfg.SlaveIndexerL1.Scheme, cfg.SlaveIndexerL1.Host, cfg.SlaveIndexerL1.Proxy, http)
		l1IndexerMgr.Set(l12)
	}
	if cfg.SlaveIndexerL2 != nil {
		l22 = NewIndexerClient(cfg.SlaveIndexerL2.Scheme, cfg.SlaveIndexerL2.Host, cfg.SlaveIndexerL2.Proxy, http)
		l2IndexerMgr.Set(l22)
	}

	mgr := &Manager{
		cfg:                  cfg,
		debugID:              managerDiagSeq.Add(1),
		walletInfoMap:        nil,
		tickerInfoMap:        make(map[string]*indexer.TickerInfo),
		utxoLockerL1:         NewUtxoLocker(db, l1, L1_NETWORK_BITCOIN),
		utxoLockerL2:         NewUtxoLocker(db, l2, L2_NETWORK_SATOSHI),
		http:                 http,
		l1IndexerClient:      l1IndexerMgr,
		l2IndexerClient:      l2IndexerMgr,
		channelBackupHandler: noopChannelBackupHandler{},
		bInited:              false,
	}

	_env = cfg.Env
	_chain = cfg.Chain
	_mode = cfg.Mode

	if cfg.Chain == "testnet" {
		LAUNCHPOOL_MIN_SATS = 1000
	}

	mgr.db = db
	if mgr.db == nil {
		Log.Errorf("NewKVDB failed")
		return nil
	}
	rgbManager, err := newRGB11Manager(mgr, db, mgr.utxoLockerL1, newIndexerBitcoinEvidenceProvider(l1IndexerMgr))
	if err != nil {
		Log.Errorf("create RGB11 manager failed: %v", err)
		return nil
	}
	mgr.rgbManager = rgbManager
	l1IndexerMgr.localAssets = mgr
	if err := mgr.RegisterAccountManagedDataProvider(&rgb11AccountManagedDataProvider{owner: mgr}); err != nil {
		Log.Errorf("register RGB11 account-managed data provider failed: %v", err)
		return nil
	}
	mgr.ensureDKVSManager()
	mgr.registerDKVSDomainObservers()
	err = mgr.init()
	if err != nil {
		return nil
	}
	// initDB only loads the encrypted wallet catalog.  Until Create, Import or
	// Unlock installs a real wallet object, RGB11 must remain unscoped.  In
	// particular, CurrentWallet's zero value is not a valid wallet identifier.

	return mgr
}

func (p *Manager) Start() {
	p.resumeAccountStorageRuntime()
	p.resumeAccountBackgroundTasks()
	p.l1IndexerClient.Start()
	p.l2IndexerClient.Start()
	if p.watchTower != nil {
		p.watchTower.Start()
	}
	p.startStatusBootstrap()
	if !p.IsServerMode() && p.rgbManager != nil && p.rgbManager.scopeStates.resumeReconciliations() {
		p.startRGB11ColdCheck(p.localRGB11Accounts())
		p.rgbManager.scheduleRGB11ChainReconciliation()
	}
	p.startActionMonitor()
	p.startChannelHeartbeat()
	if p.IsServerMode() && p.rgbManager != nil && p.rgbManager.scopeStates.resumeReconciliations() {
		p.retryRGB11ColdCheck()
		p.rgbManager.scheduleRGB11ChainReconciliation()
	}
	if err := p.refreshDKVSRegistrations(); err != nil {
		Log.Warningf("register DKVS paths at startup failed: %v", err)
	}
	p.startAccountRuntime(true)
}

func (p *Manager) IsReady() bool {
	return p.bInited && p.actionMonitorRunning
}

// Stop shuts down the runtime, including channel safety workers and the miner.
// UI inactivity locking must leave this runtime running.
func (p *Manager) Stop() {
	// A stopped runtime must reject account-storage session work and must not
	// retain a user-approved grant. UI inactivity locking does not call Stop.
	p.stopAccountStorageRuntime()
	p.stopAccountBackgroundTasks()
	p.invalidateStatusBootstrap()
	p.stopChannelHeartbeat()
	p.stopActionMonitor()
	if p.watchTower != nil {
		p.watchTower.Stop()
	}
	if p.rgbManager != nil && p.rgbManager.scopeStates != nil {
		p.rgbManager.scopeStates.stopReconciliations()
	}
	if p.dkvs != nil {
		p.dkvs.stopAndWait()
		p.dkvs.configMu.Lock()
		p.dkvs.subscriptionConfigs = nil
		p.dkvs.configMu.Unlock()
	}
	p.clearAccountManagementSession()
	p.signalAccountBackupChange()
	p.channelIdentityMu.Lock()
	p.clearLuckyMiner()
	p.channelIdentityMu.Unlock()
	if p.l1IndexerClient != nil {
		p.l1IndexerClient.Stop()
	}
	if p.l2IndexerClient != nil {
		p.l2IndexerClient.Stop()
	}
}

func (p *Manager) Close() {
	p.Stop()
	p.clearRGBDirectPreviews()
	p.ClearSettingsUTXORelease()
	p.clearRecoverySessions()
	p.bInited = false
}

// 使用内部钱包
func (p *Manager) CreateWallet(password string) (opValue0 int64, opValue1 string, opErr error) {
	opLogID := p.beginWalletLog("wallet", "create_wallet", "Create wallet")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()
	first := false
	defer func() {
		if first && opErr == nil {
			p.startCreatedRootDiscovery(password)
		}
	}()

	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	releaseRGB11Scope := p.beginRGB11ScopeChange()
	defer releaseRGB11Scope()
	// if p.wallet != nil {
	// 	return "", fmt.Errorf("wallet has been created, please unlock it first")
	// }

	// if p.IsWalletExist() {
	// 	return "", fmt.Errorf("wallet has been created, please unlock it first")
	// }
	p.mutex.Lock()
	if err := p.checkAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
		p.mutex.Unlock()
		return -1, "", err
	}

	wallet, mnemonic, err := NewInteralWallet(GetChainParam())
	if err != nil {
		p.mutex.Unlock()
		return -1, "", err
	}

	first = p.firstRootEmptyLocked()
	if first && !p.IsServerMode() {
		if err := p.activateFirstMnemonicWalletLocked(nil, wallet, mnemonic, password); err != nil {
			p.mutex.Unlock()
			return -1, "", err
		}
	} else {
		if err := p.commitMnemonicWalletLocked(wallet, mnemonic, password); err != nil {
			p.mutex.Unlock()
			return -1, "", err
		}
	}
	_ = p.rgbManager.selectRGB11Scope()
	_ = p.rgbManager.rebuildRGB11Locks()
	p.markDKVSStateDirty()

	id := p.status.CurrentWallet
	p.mutex.Unlock()
	if err := p.refreshDKVSRegistrations(); err != nil {
		Log.Warningf("refresh DKVS registrations after wallet creation failed: %v", err)
	}
	p.wakeChannelHeartbeat()
	return id, mnemonic, nil
}

// TODO 未完成，还没有保存
func (p *Manager) CreateMonitorWallet(address string) (int64, error) {
	address = strings.TrimSpace(address)
	params := GetChainParam()
	decoded, err := btcutil.DecodeAddress(address, params)
	if err != nil {
		return -1, fmt.Errorf("invalid monitor address: %w", err)
	}
	if !decoded.IsForNet(params) {
		return -1, fmt.Errorf("monitor address belongs to a different network")
	}
	if _, err := txscript.PayToAddrScript(decoded); err != nil {
		return -1, fmt.Errorf("invalid monitor address script: %w", err)
	}
	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	releaseRGB11Scope := p.beginRGB11ScopeChange()
	defer releaseRGB11Scope()
	p.mutex.Lock()

	wallet := NewMonitorWallet(address)

	p.wallet = wallet
	p.status.CurrentWallet = wallet.GetId()
	p.status.CurrentAccount = 0
	_ = p.rgbManager.selectRGB11Scope()
	_ = p.rgbManager.rebuildRGB11Locks()
	p.saveStatus()
	id := p.status.CurrentWallet
	p.mutex.Unlock()
	p.wakeChannelHeartbeat()
	return id, nil
}

func (p *Manager) ImportWallet(mnemonic string, password string) (int64, error) {
	return p.importWallet(nil, mnemonic, password)
}

// ImportVerifiedRoot commits the foreground import only while the exact
// negative lookup still belongs to this account session and endpoint.
func (p *Manager) ImportVerifiedRoot(ctx context.Context, mnemonic, password string) (int64, error) {
	if p.IsServerMode() {
		return -1, errAccountManagementDisabled
	}
	if p == nil || ctx == nil {
		return -1, ErrRootAccountDiscoveryPending
	}
	if err := p.accountDBFailure(); err != nil {
		return -1, err
	}
	return p.importWallet(ctx, mnemonic, password)
}

// A foreground import can be cancelled after Put. Only an atomic batch
// keeps its writes private until the final validity check and Flush.
func (p *Manager) newImportBatch(foreground bool) (db.WriteBatch, error) {
	if foreground {
		return NewAtomicWriteBatch(p.db)
	}
	return p.db.NewWriteBatch(), nil
}

func (p *Manager) importWallet(ctx context.Context, mnemonic, password string) (opValue0 int64, opErr error) {
	opLogID := p.beginWalletLog("wallet", "import_wallet", "Import wallet")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()
	first := false
	defer func() {
		if first && opErr == nil {
			p.discoverNewRootWithImportEvidence(password, ctx != nil)
		}
	}()

	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	releaseRGB11Scope := p.beginRGB11ScopeChange()
	defer releaseRGB11Scope()
	// Log.Infof("ImportWallet %s %s", mnemonic, password)
	// if p.wallet != nil {
	// 	return fmt.Errorf("wallet exists, not allow to import new wallet")
	// }

	// if p.IsWalletExist() {
	// 	return fmt.Errorf("wallet exists, not allow to import new wallet")
	// }

	wallet := NewInternalWalletWithMnemonic(mnemonic, "", GetChainParam())
	if wallet == nil {
		return -1, fmt.Errorf("NewWalletWithMnemonic failed")
	}

	p.mutex.Lock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			p.mutex.Unlock()
			return -1, err
		}
		if !p.firstRootEmptyLocked() {
			p.mutex.Unlock()
			return -1, ErrRootAccountDiscoveryPending
		}
	}
	if err := p.checkAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
		p.mutex.Unlock()
		return -1, err
	}

	if err := p.rejectDuplicateWalletLocked(wallet, password); err != nil {
		p.mutex.Unlock()
		return -1, err
	}

	first = p.firstRootEmptyLocked()
	if first && !p.IsServerMode() {
		if err := p.activateFirstMnemonicWalletLocked(ctx, wallet, mnemonic, password); err != nil {
			p.mutex.Unlock()
			return -1, err
		}
	} else {
		if err := p.commitMnemonicWalletLocked(wallet, mnemonic, password); err != nil {
			p.mutex.Unlock()
			return -1, err
		}
	}
	_ = p.rgbManager.selectRGB11Scope()
	_ = p.rgbManager.rebuildRGB11Locks()
	p.markDKVSStateDirty()

	id := p.status.CurrentWallet
	p.mutex.Unlock()
	if err := p.refreshDKVSRegistrations(); err != nil {
		Log.Warningf("refresh DKVS registrations after wallet import failed: %v", err)
	}
	p.wakeChannelHeartbeat()
	return id, nil
}

// commitMnemonicWalletLocked adds a wallet, selects it and queues its sync
// mutation in one transaction. The first-wallet activation uses its own batch.
func (p *Manager) commitMnemonicWalletLocked(wallet common.Wallet, mnemonic, password string) error {
	return p.commitTypedWalletLocked(wallet, mnemonic, password, WALLET_TYPE_MNEMONIC)
}

func (p *Manager) commitTypedWalletLocked(wallet common.Wallet, secret, password string, typ int) error {
	record, err := p.prepareWalletSecret(secret, password, typ, wallet)
	if err != nil {
		return err
	}
	candidate := &WalletInfo{WalletInDB: *record, Wallet: wallet}
	if err := p.validateWalletCatalogChangeLocked(candidate); err != nil {
		return err
	}
	status := cloneStatusForAccountRestore(p.status)
	status.CurrentWallet, status.CurrentAccount = wallet.GetId(), 0
	status.TotalWallet = len(p.walletInfoMap) + 1
	if err := p.commitWalletCatalogMutationLocked(candidate, status, accountManagementMutation{
		Type: accountMutationAddWallet, Fingerprint: walletFingerprint(wallet), WalletID: wallet.GetId(),
	}); err != nil {
		return err
	}
	p.wallet = wallet
	return nil
}

// activateFirstMnemonicWalletLocked persists the first mnemonic wallet,
// selected status and account-management profile in one database transaction.
// The live manager is changed only after the batch commits.
func (p *Manager) activateFirstMnemonicWalletLocked(ctx context.Context, wallet common.Wallet, mnemonic, password string) error {
	walletRecord, err := p.prepareWalletSecret(mnemonic, password, WALLET_TYPE_MNEMONIC, wallet)
	if err != nil {
		return err
	}
	walletInfo := &WalletInfo{WalletInDB: *walletRecord, Wallet: wallet}
	profile, secret, err := p.prepareInitialAccountManagementLocked(password, walletInfo,
		[]*WalletInfo{walletInfo})
	if err != nil {
		return fmt.Errorf("initialize account management: %w", err)
	}
	defer zeroBytes(secret)

	status := cloneStatusForAccountRestore(p.status)
	status.CurrentWallet = wallet.GetId()
	status.CurrentAccount = 0
	status.TotalWallet = 1
	walletBytes, err := EncodeToBytes(walletRecord)
	if err != nil {
		return err
	}
	statusBytes, err := encodeStatusToBytes(status)
	if err != nil {
		return err
	}
	profileBytes, err := EncodeToBytes(profile)
	if err != nil {
		return err
	}
	batch, err := p.newImportBatch(ctx != nil)
	if err != nil {
		return err
	}
	if batch == nil {
		return fmt.Errorf("create first wallet batch")
	}
	defer batch.Close()
	if err := batch.Put([]byte(getWalletDBKey(wallet.GetId())), walletBytes); err != nil {
		return err
	}
	if err := batch.Put([]byte(DB_KEY_STATUS), statusBytes); err != nil {
		return err
	}
	if err := batch.Put(accountManagementProfileKey(), profileBytes); err != nil {
		return err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		key, keyErr := accountRootWrapperKey(wallet)
		client, sourceErr := p.accountDKVSClient()
		if keyErr != nil || sourceErr != nil || p.rootCheck.active ||
			p.rootCheck.generation != p.accountGeneration || !p.rootCheck.matches(client, key) {
			return ErrRootAccountDiscoveryPending
		}
		if err := p.accountDBFailure(); err != nil {
			return err
		}
	}
	if err := batch.Flush(); err != nil {
		return err
	}

	p.walletInfoMap[wallet.GetId()] = walletInfo
	p.wallet = wallet
	applyStatusSnapshot(p.status, status)
	p.accountProfile = profile
	zeroBytes(p.accountSecret)
	p.accountSecret = append([]byte(nil), secret...)
	p.accountPassword = password
	p.bumpAccountGenerationLocked()
	return nil
}

func (p *Manager) ImportWalletWithPrivateKey(privKey string, password string) (opValue0 int64, opErr error) {
	opLogID := p.beginWalletLog("wallet", "import_wallet_private_key", "Import wallet")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	releaseRGB11Scope := p.beginRGB11ScopeChange()
	defer releaseRGB11Scope()

	privKeyBytes, err := hex.DecodeString(privKey)
	if err != nil || account.ValidatePrivateKey(privKeyBytes) != nil {
		zeroBytes(privKeyBytes)
		return -1, fmt.Errorf("invalid private key")
	}
	defer zeroBytes(privKeyBytes)

	wallet, _, err := NewInternalWalletWithPrivKey(privKeyBytes, GetChainParam())
	if err != nil {
		return -1, err
	}

	p.mutex.Lock()
	// The first key is the minimum identity needed for discovery. Subsequent
	// imports are ordinary local business and require that discovery baseline.
	if len(p.walletInfoMap) != 0 {
		if err := p.prepareAccountWriteLocked(); err != nil {
			p.mutex.Unlock()
			return -1, err
		}
	}
	if err := p.rejectDuplicateWalletLocked(wallet, password); err != nil {
		p.mutex.Unlock()
		return -1, err
	}

	if len(p.walletInfoMap) == 0 {
		// Keep existing first-private-wallet behavior; no new root protocol.
		err = p.saveSecret(hex.EncodeToString(privKeyBytes), password, WALLET_TYPE_PRIVKEY, wallet)
		if err == nil {
			p.wallet = wallet
			p.status.CurrentWallet, p.status.CurrentAccount = wallet.GetId(), 0
			err = p.saveStatus()
		}
	} else if err = p.refreshWalletCredentialCacheLocked(password); err == nil {
		err = p.commitTypedWalletLocked(wallet, hex.EncodeToString(privKeyBytes), password, WALLET_TYPE_PRIVKEY)
	}
	if err != nil {
		p.mutex.Unlock()
		return -1, err
	}
	_ = p.rgbManager.selectRGB11Scope()
	_ = p.rgbManager.rebuildRGB11Locks()
	p.markDKVSStateDirty()

	id := p.status.CurrentWallet
	p.mutex.Unlock()
	if err := p.refreshDKVSRegistrations(); err != nil {
		Log.Warningf("refresh DKVS registrations after private key import failed: %v", err)
	}
	p.wakeChannelHeartbeat()
	return id, nil
}

func (p *Manager) ChangePassword(oldPS, newPS string) (opErr error) {
	opLogID := p.beginWalletLog("security", "change_password", "Change wallet password")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.prepareAccountWriteLocked(); err != nil {
		return err
	}

	return p.changePasswordLocked(oldPS, newPS)
}

func (p *Manager) changePasswordLocked(oldPS, newPS string) error {
	if p.accountProfile != nil && len(p.accountSecret) != 32 {
		return fmt.Errorf("account management is locked")
	}

	updatedWallets := make(map[int64]*WalletInDB, len(p.walletInfoMap))
	for id, v := range p.walletInfoMap {
		mnemonic, err := p.loadWalletSecret(v, oldPS)
		if err != nil {
			Log.Errorf("loadMnemonic %d failed, %v", id, err)
			return err
		}
		stored, err := loadWallet(p.db, id)
		if err != nil {
			return err
		}
		updated, err := p.encryptWalletSecretWithPassword(mnemonic, newPS, stored)
		if err != nil {
			Log.Errorf("encrypt wallet secret %d failed, %v", id, err)
			return err
		}
		updatedWallets[id] = updated
	}

	var updatedProfile *accountManagementProfile
	if p.accountProfile != nil {
		secret, err := p.decryptAccountManagementSecretLocked(oldPS)
		if err != nil {
			return err
		}
		defer zeroBytes(secret)
		ciphertext, salt, err := p.encryptAccountManagementSecret(newPS, secret)
		if err != nil {
			return err
		}
		encoded, err := p.db.Read(accountManagementProfileKey())
		if err != nil {
			return err
		}
		var profile accountManagementProfile
		if err := DecodeFromBytes(encoded, &profile); err != nil {
			return err
		}
		profile.SecretCipher = ciphertext
		profile.SecretSalt = salt
		updatedProfile = &profile
	}

	batch := p.db.NewWriteBatch()
	if batch == nil {
		return fmt.Errorf("create password change batch")
	}
	defer batch.Close()
	for id, wallet := range updatedWallets {
		encoded, err := EncodeToBytes(wallet)
		if err != nil {
			return err
		}
		if err := batch.Put([]byte(getWalletDBKey(id)), encoded); err != nil {
			return err
		}
	}
	if updatedProfile != nil {
		encoded, err := EncodeToBytes(updatedProfile)
		if err != nil {
			return err
		}
		if err := batch.Put(accountManagementProfileKey(), encoded); err != nil {
			return err
		}
	}
	if err := batch.Flush(); err != nil {
		return err
	}

	for id, wallet := range updatedWallets {
		p.walletInfoMap[id].WalletInDB = *wallet
	}
	if updatedProfile != nil {
		p.accountProfile.SecretCipher = append([]byte(nil), updatedProfile.SecretCipher...)
		p.accountProfile.SecretSalt = append([]byte(nil), updatedProfile.SecretSalt...)
		p.accountPassword = newPS
		p.bumpAccountGenerationLocked()
	}
	return nil
}

func (p *Manager) UnlockWallet(password string) (opValue0 int64, opErr error) {
	coldStartup := false
	// Registered before identity/scope defers, so startup runs after their
	// release. A same-page reauthentication must not repeat root discovery.
	defer func() {
		if coldStartup && opErr == nil {
			p.startAccountRuntime(true)
		}
	}()

	// Reauthentication changes no wallet scope. Serialize it with local data,
	// while only cold initialization takes the identity lifecycle gate.
	p.mutex.Lock()
	if p.wallet == nil {
		p.mutex.Unlock()
		p.channelIdentityMu.Lock()
		defer p.channelIdentityMu.Unlock()
		p.mutex.Lock()
	}
	// UI locking does not stop the runtime wallet. Re-authenticate without
	// replacing keys, rebuilding reservations or disturbing background workers.
	if p.wallet != nil {
		id := p.status.CurrentWallet
		info := p.walletInfoMap[id]
		stored, err := p.readWalletRecord(info)
		if err == nil {
			var secret []byte
			secret, err = p.decryptWalletSecretBytes(stored, password)
			zeroBytes(secret)
		}
		if err != nil {
			p.mutex.Unlock()
			return -1, err
		}
		if err := p.unlockAccountManagementLocked(password); err != nil {
			p.mutex.Unlock()
			return -1, fmt.Errorf("unlock account management: %w", err)
		}
		if err := p.refreshWalletCredentialCacheExceptLocked(password, stored); err != nil {
			p.mutex.Unlock()
			return -1, err
		}
		profile := p.accountProfile
		needsSync := profile != nil && (profile.Activation != nil || profile.RecoveryConfigured &&
			(len(profile.Pending) != 0 || p.dkvs == nil || !p.dkvs.scopeReady(p.accountWriteScopeLocked())))
		p.mutex.Unlock()
		if profile != nil {
			if needsSync {
				p.scheduleAccountManagedStateSync()
			}
			// Stop/Start on this Manager preserves the wallet object, so a
			// successful re-authentication must resume configured sync here.
			// Do not rediscover an inactive root on the re-authentication path.
			p.startAccountRuntime(false)
		}
		return id, nil
	}
	p.mutex.Unlock()
	releaseRGB11Scope := p.beginRGB11ScopeChange()
	defer releaseRGB11Scope()
	p.mutex.Lock()
	id, err := p.unlockWallet(password)
	coldStartup = err == nil
	pendingAccountSync := err == nil && p.accountProfile != nil &&
		(p.accountProfile.RecoveryConfigured || p.accountProfile.Activation != nil)
	p.mutex.Unlock()
	if err == nil {
		if !p.deferChannelStartupRestore {
			p.restorePendingChannelRuntime()
			if recoveryErr := p.initializeLocalReadyChannels(); recoveryErr != nil {
				Log.Warningf("initialize local ready channels failed: %v", recoveryErr)
			}
		}
		if recoveryErr := p.rehydratePendingRemoteActionRuntime(true); recoveryErr != nil {
			Log.Warningf("restore pending remote action signers failed: %v", recoveryErr)
		}
		p.startRGB11ColdCheck(p.localRGB11Accounts())
		if refreshErr := p.refreshDKVSRegistrations(); refreshErr != nil {
			Log.Warningf("refresh DKVS registrations after unlock failed: %v", refreshErr)
		}
		p.wakeChannelHeartbeat()
	}
	if err == nil && pendingAccountSync {
		// Runtime jobs and write qualification disappear on a PWA reload.
		// Even a clean account needs real synchronization after authentication.
		p.scheduleAccountManagedStateSync()
	}
	return id, err
}

// 同时解锁所有的钱包
func (p *Manager) unlockWallet(password string) (int64, error) {

	if p.wallet != nil {
		return -1, fmt.Errorf("wallet has been unlocked")
	}
	if len(p.walletInfoMap) == 0 {
		return -1, ErrWalletRecordMissing
	}
	// Another Manager may have committed a different selection after this
	// instance initialized. Authentication adopts that selection without writing
	// a stale status snapshot back to the shared database.
	encodedStatus, err := p.db.Read([]byte(DB_KEY_STATUS))
	if err != nil {
		return -1, fmt.Errorf("%w: read current wallet selection: %w", ErrWalletRecordRead, err)
	}
	var selectedStatus Status
	if err := decodeStatusFromBytes(encodedStatus, &selectedStatus); err != nil {
		return -1, fmt.Errorf("%w: decode current wallet selection: %w", ErrWalletRecordRead, err)
	}
	targetChain := _chain
	if p.cfg != nil && p.cfg.Chain != "" {
		targetChain = p.cfg.Chain
	}
	if selectedStatus.CurrentChain != targetChain {
		return -1, fmt.Errorf("current wallet selection belongs to a different chain")
	}
	selectedWalletID, selectedAccount := selectedStatus.CurrentWallet, selectedStatus.CurrentAccount
	selectedInfo := p.walletInfoMap[selectedWalletID]
	if selectedInfo == nil || selectedAccount >= account.MaxManagedStateItems || int(selectedAccount) >= selectedInfo.Accounts {
		return -1, fmt.Errorf("current wallet selection is unavailable; reload the wallet")
	}

	decryptedSecrets := make(map[int64][]byte, len(p.walletInfoMap))
	storedCredentials := make(map[int64]*WalletInDB, len(p.walletInfoMap))
	defer func() {
		for _, secret := range decryptedSecrets {
			zeroBytes(secret)
		}
	}()
	for id, walletInfo := range p.walletInfoMap {
		stored, err := p.readWalletRecord(walletInfo)
		if err != nil {
			return -1, err
		}
		if stored.Id != id {
			return -1, fmt.Errorf("%w: persisted wallet identity changed", ErrWalletRecordRead)
		}
		secret, err := p.decryptWalletSecretBytes(stored, password)
		if err != nil {
			return -1, err
		}
		decryptedSecrets[id], storedCredentials[id] = secret, stored
	}
	accountSecret, err := p.decryptAccountManagementSecretLocked(password)
	if err != nil {
		return -1, fmt.Errorf("unlock account management: %w", err)
	}
	defer func() { zeroBytes(accountSecret) }()

	preparedWallets := make(map[int64]common.Wallet, len(p.walletInfoMap))
	for id, walletInfo := range p.walletInfoMap {
		secret := decryptedSecrets[id]
		var prepared common.Wallet
		switch walletInfo.Type {
		case WALLET_TYPE_MNEMONIC:
			prepared = NewInternalWalletWithMnemonic(string(secret), "", GetChainParam())
		case WALLET_TYPE_PRIVKEY:
			privKeyBytes, err := hex.DecodeString(string(secret))
			if err != nil {
				return -1, fmt.Errorf("wallet %d private key is invalid", id)
			}
			prepared, _, err = NewInternalWalletWithPrivKey(privKeyBytes, GetChainParam())
			zeroBytes(privKeyBytes)
			if err != nil {
				return -1, fmt.Errorf("wallet %d private key is invalid", id)
			}
		default:
			return -1, fmt.Errorf("wallet %d type %d cannot be unlocked", id, walletInfo.Type)
		}
		if prepared == nil {
			return -1, fmt.Errorf("wallet %d cannot be unlocked", id)
		}
		prepared.(*InternalWallet).id = id
		preparedWallets[id] = prepared
	}

	prepared := preparedWallets[selectedWalletID]
	if prepared == nil {
		return -1, fmt.Errorf("can't unlock wallet %d", selectedWalletID)
	}
	prepared.SetSubAccount(selectedAccount)
	// The encrypted catalog is already authenticated. Rebuild all local
	// carrier markers before installing an identity that can sign L1 inputs.
	accounts := rgb11AccountsForWallets(p.walletInfoMap, preparedWallets)
	if err := p.restoreLocalRGB11CarrierLocks(accounts); err != nil {
		return -1, fmt.Errorf("restore local RGB carrier locks: %w", err)
	}
	if !p.IsServerMode() && p.rgbManager != nil && p.rgbManager.scopeStates != nil {
		p.l1CarrierFrontierMu.Lock()
		for _, account := range accounts {
			key := rgb11StorageScope(account.WalletID, account.AccountIndex)
			p.rgbManager.scopeStates.setColdCarrierCheck(key, "syncing")
		}
		p.l1CarrierFrontierMu.Unlock()
	}
	p.applyWalletCredentialCacheLocked(storedCredentials)
	for id, walletInfo := range p.walletInfoMap {
		walletInfo.Wallet = preparedWallets[id]
	}
	p.wallet = prepared
	p.status.CurrentWallet = selectedWalletID
	p.status.CurrentAccount = selectedAccount
	zeroBytes(p.accountSecret)
	p.accountSecret = accountSecret
	accountSecret = nil
	p.accountPassword = password
	for id, info := range p.walletInfoMap {
		p.rememberWalletCatalogMaterialLocked(info, decryptedSecrets[id])
	}
	p.bumpAccountGenerationLocked()
	if err := p.rgbManager.selectRGB11Scope(); err == nil && p.utxoLockerL1 != nil {
		p.rgbManager.consistencyStatus = "ok"
		if view, err := p.rgbManager.localL1AssetView(); err != nil || len(view.faults) != 0 {
			p.rgbManager.consistencyStatus = "broken"
		}
	}

	return p.status.CurrentWallet, nil
}

func (p *Manager) GetAllWallets() map[int64]int {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	result := make(map[int64]int, 0)
	for k, v := range p.walletInfoMap {
		result[k] = v.Accounts
	}
	return result
}

// 不再需要密码
func (p *Manager) SwitchWallet(id int64, password string) error {
	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	releaseRGB11Scope := p.beginRGB11ScopeChange()
	defer releaseRGB11Scope()
	p.mutex.Lock()

	if p.status.CurrentWallet == id {
		p.mutex.Unlock()
		p.wakeChannelHeartbeat()
		return nil
	}
	w, ok := p.walletInfoMap[id]
	if !ok {
		// 不再考虑js模块存在两个模块的问题，由js模块自己重新加载
		// 插件钱包有两个钱包对象，需要做数据同步，简单加载就行
		//p.initDB()
		//_, ok := p.walletInfoMap[id]
		//if !ok {
		p.mutex.Unlock()
		return fmt.Errorf("can't find wallet %d", id)
		//}
	}

	if err := p.checkAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
		p.mutex.Unlock()
		return err
	}
	if w.Wallet == nil {
		p.mutex.Unlock()
		return ErrAccountManagementWalletUnavailable
	}
	if err := p.saveAccountSelectionLocked(id, 0); err != nil {
		p.mutex.Unlock()
		return err
	}
	p.wallet = w.Wallet
	p.wallet.SetSubAccount(0)
	_ = p.rgbManager.selectRGB11Scope()
	_ = p.rgbManager.rebuildRGB11Locks()

	p.mutex.Unlock()
	if err := p.refreshDKVSRegistrations(); err != nil {
		Log.Warningf("refresh DKVS registrations after wallet switch failed: %v", err)
	}
	p.rgbManager.scheduleRGB11ChainReconciliation()
	p.wakeChannelHeartbeat()
	return nil
}

func (p *Manager) GetCurrentWalletId() int64 {
	if p == nil {
		return 0
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.status == nil {
		return 0
	}
	return p.status.CurrentWallet
}

func (p *Manager) GetCurrentAccountId() uint32 {
	if p == nil {
		return 0
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.status == nil {
		return 0
	}
	return p.status.CurrentAccount
}

// 不改变当前钱包和账户
func (p *Manager) FindWalletById(id int64) common.Wallet {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if id == 0 {
		return p.wallet
	}

	walletInfo, ok := p.walletInfoMap[id]
	if !ok {
		return nil
	}

	return walletInfo.Wallet
}

// 不改变当前钱包和账户
func (p *Manager) GetWalletId(w common.Wallet) int64 {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	for id, walletInfo := range p.walletInfoMap {
		if walletInfo.Wallet != nil && walletInfo.Wallet.GetNodePubKey().IsEqual(w.GetNodePubKey()) {
			return id
		}
	}

	return 0
}

// 不改变当前钱包和账户
func (p *Manager) FindWalletByPubKey(pubKey []byte) common.Wallet {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	for _, walletInfo := range p.walletInfoMap {
		if walletInfo == nil || walletInfo.Wallet == nil {
			continue
		}
		nodePubKey := walletInfo.Wallet.GetNodePubKey()
		if nodePubKey != nil && bytes.Equal(nodePubKey.SerializeCompressed(), pubKey) {
			return walletInfo.Wallet
		}
	}

	return nil
}

// 不改变当前钱包和账户
func (p *Manager) FindWalletByPubKeyWithDepth(pubKey []byte, depth uint32) common.Wallet {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	for _, walletInfo := range p.walletInfoMap {
		if walletInfo == nil || walletInfo.Wallet == nil {
			continue
		}
		nodePubKey := walletInfo.Wallet.GetNodePubKey()
		if nodePubKey != nil && bytes.Equal(nodePubKey.SerializeCompressed(), pubKey) {
			return walletInfo.Wallet
		}
		w := walletInfo.Wallet.Clone()
		if w == nil {
			continue
		}
		for i := uint32(1); i <= depth; i++ {
			w.SetSubAccount(i)
			paymentPubKey := w.GetPaymentPubKey()
			if paymentPubKey != nil && bytes.Equal(paymentPubKey.SerializeCompressed(), pubKey) {
				return w
			}
		}
	}

	return nil
}

func (p *Manager) SwitchAccount(id uint32) error {
	if id >= account.MaxManagedStateItems {
		return fmt.Errorf("account index exceeds recovery limit")
	}
	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	releaseRGB11Scope := p.beginRGB11ScopeChange()
	defer releaseRGB11Scope()
	p.mutex.Lock()

	if err := p.checkAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
		p.mutex.Unlock()
		return err
	}
	if current := p.walletInfoMap[p.status.CurrentWallet]; current != nil && current.Type == WALLET_TYPE_PRIVKEY && id != 0 {
		p.mutex.Unlock()
		return fmt.Errorf("private wallet has only account zero")
	}
	if p.status.CurrentAccount == id {
		p.mutex.Unlock()
		p.wakeChannelHeartbeat()
		return nil
	}

	statusSaved := false
	walletInfo, ok := p.walletInfoMap[p.status.CurrentWallet]
	if !ok || walletInfo == nil || walletInfo.Wallet == nil || p.wallet == nil {
		p.mutex.Unlock()
		return ErrAccountManagementWalletUnavailable
	}
	if ok {
		// 必须有
		if walletInfo.Accounts <= int(id) {
			candidate := cloneWalletInfoForAccountSync(walletInfo)
			normalizeWalletInfoMetadata(candidate, 0)
			candidate.Accounts = int(id) + 1
			candidate.AccountNames[id] = defaultAccountName(id)
			if err := p.validateWalletCatalogChangeLocked(candidate); err != nil {
				p.mutex.Unlock()
				return err
			}
			status := cloneStatusForAccountRestore(p.status)
			status.CurrentAccount = id
			if err := p.commitWalletCatalogMutationLocked(candidate, status, accountManagementMutation{
				Type: accountMutationEnsureAccount, Fingerprint: walletFingerprint(walletInfo.Wallet),
				WalletID: walletInfo.Id, Account: id, Name: candidate.AccountNames[id],
			}); err != nil {
				p.mutex.Unlock()
				return err
			}
			statusSaved = true
		}
	}
	if !statusSaved {
		if err := p.saveAccountSelectionLocked(p.status.CurrentWallet, id); err != nil {
			p.mutex.Unlock()
			return err
		}
	}

	p.wallet.SetSubAccount(id)
	p.status.CurrentAccount = id
	_ = p.rgbManager.selectRGB11Scope()
	_ = p.rgbManager.rebuildRGB11Locks()
	p.mutex.Unlock()
	if err := p.refreshDKVSRegistrations(); err != nil {
		Log.Warningf("refresh DKVS registrations after account switch failed: %v", err)
	}
	p.rgbManager.scheduleRGB11ChainReconciliation()
	p.wakeChannelHeartbeat()
	return nil
}

// SwitchChain is retained for source compatibility and always fails closed.
//
// Deprecated: call Stop/Close (or WASM release) and construct a new Manager
// with the complete target-network Config.
func (p *Manager) SwitchChain(chain, password string) (opErr error) {
	opLogID := p.beginWalletLog("wallet", "switch_chain", "Switch network")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	_ = chain
	_ = password
	return ErrInPlaceChainSwitchDisabled
}

func (p *Manager) GetChain() string {
	return _chain
}

func (p *Manager) GetMnemonic(id int64, password string) string {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	w, ok := p.walletInfoMap[id]
	if !ok {
		return ""
	}

	serect, err := p.loadWalletSecret(w, password)
	if err != nil {
		return ""
	}

	return serect
}

// private key
func (p *Manager) GetCommitRootKey(peer []byte) []byte {
	if p.wallet == nil {
		return nil
	}
	privkey := p.wallet.GetCommitSecret(peer, 0)
	return privkey.Serialize()
}

// private key
func (p *Manager) GetCommitSecret(peer []byte, index int) []byte {
	if p.wallet == nil {
		return nil
	}
	privkey := p.wallet.GetCommitSecret(peer, uint32(index))
	return privkey.Serialize()
}

// private key
func (p *Manager) DeriveRevocationPrivKey(commitsecret []byte) []byte {
	if p.wallet == nil {
		return nil
	}
	privSecret, _ := btcec.PrivKeyFromBytes(commitsecret)
	privkey := p.wallet.DeriveRevocationPrivKey(privSecret)
	return privkey.Serialize()
}

// pub key
func (p *Manager) GetRevocationBaseKey() []byte {
	if p.wallet == nil {
		return nil
	}
	pubKey := p.wallet.GetRevocationBaseKey()
	return pubKey.SerializeCompressed()
}

// pub key
func (p *Manager) GetNodePubKey() []byte {
	if p.wallet == nil {
		return nil
	}
	pubKey := p.wallet.GetNodePubKey()
	return pubKey.SerializeCompressed()
}

func (p *Manager) GetPublicKey(id uint32) []byte {
	if p.wallet == nil {
		return nil
	}

	pubkey := p.wallet.GetPubKeyByIndex(id)
	if pubkey == nil {
		return nil
	}

	return pubkey.SerializeCompressed()
}

func (p *Manager) GetPaymentPubKey() []byte {
	if p.wallet == nil {
		return nil
	}

	pubkey := p.wallet.GetPaymentPubKey()
	if pubkey == nil {
		return nil
	}

	return pubkey.SerializeCompressed()
}

func (p *Manager) SignMessage(msg []byte) (opValue0 []byte, opErr error) {
	opLogID := p.beginWalletLog("security", "sign_data", "Sign data")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	wallet, err := p.captureWalletIdentity()
	if err != nil {
		return nil, err
	}
	return wallet.SignMessage(msg)
}

func (p *Manager) SignWalletMessage(msg string) (opValue0 []byte, opErr error) {
	opLogID := p.beginWalletLog("security", "sign_message", "Sign message")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	wallet, err := p.captureWalletIdentity()
	if err != nil {
		return nil, err
	}
	return wallet.SignWalletMessage(msg)
}

func (p *Manager) SignPsbts(psbtsHex []string, bExtract bool) (opValue0 []string, opErr error) {
	opLogID := p.beginWalletLog("security", "sign_psbts_l1", "Sign Bitcoin transactions")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	wallet, err := p.captureWalletIdentity()
	if err != nil {
		return nil, err
	}
	release, gateErr := p.beginL1Send(wallet)
	if gateErr != nil {
		return nil, gateErr
	}
	defer release()

	result := make([]string, 0, len(psbtsHex))
	for i, psbt := range psbtsHex {
		signed, err := p.signPsbtWithWallet(wallet, psbt, bExtract)
		if err != nil {
			Log.Errorf("SignPsbt %d failed, %v", i, err)
			return nil, err
		}
		result = append(result, signed)
	}
	return result, nil
}

func (p *Manager) SignPsbt(psbtHex string, bExtract bool) (opValue0 string, opErr error) {
	opLogID := p.beginWalletLog("security", "sign_psbt_l1", "Sign Bitcoin transaction")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	wallet, err := p.captureWalletIdentity()
	if err != nil {
		return "", err
	}
	release, gateErr := p.beginL1Send(wallet)
	if gateErr != nil {
		return "", gateErr
	}
	defer release()

	return p.signPsbtWithWallet(wallet, psbtHex, bExtract)
}

func (p *Manager) signPsbtWithWallet(wallet common.Wallet, psbtHex string, bExtract bool) (string, error) {
	hexBytes, err := hex.DecodeString(psbtHex)
	if err != nil {
		return "", err
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(hexBytes), false)
	if err != nil {
		Log.Errorf("NewFromRawBytes failed, %v", err)
		return "", err
	}
	if err := p.utxoLockerL1.Reload(wallet.GetAddress()); err != nil {
		return "", err
	}
	for _, input := range packet.UnsignedTx.TxIn {
		if point := input.PreviousOutPoint.String(); p.isL1ManagedInputProtected(point) {
			return "", fmt.Errorf("PSBT input %s is protected", point)
		}
	}

	// for _, input := range packet.Inputs {
	// 	ty, addr, i, err := txscript.ExtractPkScriptAddrs(input.WitnessUtxo.PkScript, GetChainParam())
	// 	if err != nil {
	// 		continue
	// 	}
	// 	fmt.Printf("%d %s %d\n", ty, addr[0], i)
	// 	fmt.Printf("sig flag: %x\n", input.SighashType)
	// }

	err = wallet.SignPsbt(packet)
	if err != nil {
		Log.Errorf("SignPsbt failed, %v", err)
		return "", err
	}

	err = psbt.MaybeFinalizeAll(packet)
	if err != nil {
		Log.Errorf("MaybeFinalizeAll failed, %v", err)
		return "", err
	}

	if bExtract {
		finalTx, err := psbt.Extract(packet)
		if err != nil {
			Log.Errorf("Extract failed, %v", err)
			return "", err
		}

		return EncodeMsgTx(finalTx)
	}

	var buf bytes.Buffer
	err = packet.Serialize(&buf)
	if err != nil {
		Log.Errorf("Serialize failed, %v", err)
		return "", err
	}

	return hex.EncodeToString(buf.Bytes()), nil
}

func (p *Manager) SignPsbts_SatsNet(psbtsHex []string, bExtract bool) ([]string, error) {
	wallet, err := p.captureWalletIdentity()
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(psbtsHex))
	for i, psbt := range psbtsHex {
		signed, err := signPsbtSatsNetWithWallet(wallet, psbt, bExtract)
		if err != nil {
			Log.Errorf("SignPsbt_SatsNet %d failed, %v", i, err)
			return nil, err
		}
		result = append(result, signed)
	}
	return result, nil
}

func (p *Manager) SignPsbt_SatsNet(psbtHex string, bExtract bool) (opValue0 string, opErr error) {
	opLogID := p.beginWalletLog("security", "sign_psbt_l2", "Sign SatoshiNet transaction")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	wallet, err := p.captureWalletIdentity()
	if err != nil {
		return "", err
	}
	return signPsbtSatsNetWithWallet(wallet, psbtHex, bExtract)
}

func signPsbtSatsNetWithWallet(wallet common.Wallet, psbtHex string, bExtract bool) (string, error) {
	hexBytes, err := hex.DecodeString(psbtHex)
	if err != nil {
		return "", err
	}
	packet, err := spsbt.NewFromRawBytes(bytes.NewReader(hexBytes), false)
	if err != nil {
		Log.Errorf("NewFromRawBytes failed, %v", err)
		return "", err
	}

	err = wallet.SignPsbt_SatsNet(packet)
	if err != nil {
		Log.Errorf("SignPsbt_SatsNet failed, %v", err)
		return "", err
	}

	err = spsbt.MaybeFinalizeAll(packet)
	if err != nil {
		Log.Errorf("MaybeFinalizeAll failed, %v", err)
		return "", err
	}

	if bExtract {
		finalTx, err := spsbt.Extract(packet)
		if err != nil {
			Log.Errorf("Extract failed, %v", err)
			return "", err
		}

		return EncodeMsgTx_SatsNet(finalTx)
	}

	var buf bytes.Buffer
	err = packet.Serialize(&buf)
	if err != nil {
		Log.Errorf("Serialize failed, %v", err)
		return "", err
	}

	return hex.EncodeToString(buf.Bytes()), nil
}

// 注册回调函数
func (p *Manager) RegisterCallback(callback NotifyCB) {
	p.msgCallbackMu.Lock()
	defer p.msgCallbackMu.Unlock()
	p.msgCallback = callback
}

// 发送消息
func (p *Manager) SendMessageToUpper(eventName string, data interface{}) {
	Log.Infof("message notified: %s", eventName)
	p.msgCallbackMu.RLock()
	callback := p.msgCallback
	p.msgCallbackMu.RUnlock()
	if callback != nil {
		callback(eventName, data)
	}
}

func (p *Manager) GetChannelAddrByPeerPubkey(pubkeyHex string) (string, string, error) {
	if p.wallet == nil {
		return "", "", fmt.Errorf("wallet is not created/unlocked")
	}

	pubkey, err := utils.ParsePubkey(pubkeyHex)
	if err != nil {
		return "", "", err
	}
	p2trAddr := PublicKeyToP2TRAddress(pubkey)

	channelAddr, err := GetP2WSHaddress(p.wallet.GetPubKey().SerializeCompressed(),
		pubkey.SerializeCompressed())
	if err != nil {
		return "", "", err
	}
	return channelAddr, p2trAddr, nil
}

func (p *Manager) GetUtxoWithAddressFromTx(txId, address string) (string, error) {
	raw, err := p.GetIndexerClient().GetRawTx(txId)
	if err != nil {
		return "", err
	}
	tx, err := DecodeMsgTx(raw)
	if err != nil {
		return "", err
	}

	for i, txOut := range tx.TxOut {
		addr, err := AddrFromPkScript(txOut.PkScript)
		if err != nil {
			continue
		}
		if address == addr {
			return fmt.Sprintf("%s:%d", txId, i), nil
		}
	}
	return "", fmt.Errorf("can't find utxo with address %s in tx %s", address, txId)
}

func (p *Manager) GetChannelAddress() (string, error) {
	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}
	if p.serverNode == nil || p.serverNode.Pubkey == nil {
		return "", fmt.Errorf("server node is not initialized")
	}
	return GetP2WSHaddress(p.serverNode.Pubkey.SerializeCompressed(),
		p.wallet.GetPaymentPubKey().SerializeCompressed())
}

// 对某个btc的名字设置属性
func (p *Manager) SetKeyValueToName(name string, key, value string, feeRate int64) (string, error) {
	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}

	insc, err := p.InscribeKeyValueInName(name, key, value, feeRate)
	if err != nil {
		if insc != nil && insc.CommitTx != nil {
			return insc.CommitTx.TxID(), fmt.Errorf("broadcast reveal tx failed, %v", err)
		}
		return "", fmt.Errorf("InscribeKeyValueInName failed, %v", err)
	}

	return insc.RevealTx.TxID(), nil
}

// 绑定推荐人地址
func (p *Manager) BindReferrer(referrerName, key string, serverPubkey []byte) (string, error) {
	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}

	referrerName = strings.ToLower(referrerName)
	referrerName = strings.TrimSpace(referrerName)

	// 检查该名字是否是有效的推荐人名字
	info, err := p.l1IndexerClient.GetNameInfo(referrerName)
	if err != nil {
		return "", err
	}
	// 检查是否有正确的签名key-value
	Log.Infof("%v", info)
	var sig string
	for _, kv := range info.KVItemList {
		if kv.Key == key {
			sig = kv.Value
		}
	}
	if sig == "" {
		return "", fmt.Errorf("can't find the value of %s", key)
	}
	sigBytes, err := hex.DecodeString(sig)
	if err != nil {
		return "", err
	}
	pubkey, err := utils.BytesToPublicKey(serverPubkey)
	if err != nil {
		return "", err
	}
	if !VerifyMessage(pubkey, []byte(referrerName), sigBytes) {
		return "", fmt.Errorf("referrer %s has no correct signatrue", referrerName)
	}

	nullDataScript, err := sindexer.NullDataScript(sindexer.CONTENT_TYPE_BINDREFERRER, []byte(referrerName))
	if err != nil {
		return "", err
	}

	txId, err := p.SendNullData_SatsNet(nullDataScript)
	if err != nil {
		Log.Errorf("SendNullData_SatsNet %s failed", referrerName)
		return "", err
	}
	Log.Infof("bind referrer %s with txId %s", referrerName, txId)
	return txId, nil
}
