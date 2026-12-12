package wallet

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/btcsuite/btcwallet/snacl"
	db "github.com/sat20-labs/indexer/common"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

const (
	DB_KEY_STATUS = "wallet-status"
	DB_KEY_WALLET = "wallet-id-"

	DB_KEY_RESV        = "resv-"
	DB_KEY_TICKER_INFO = "t-"
	DB_KEY_CHANNEL     = "c-"

	DB_KEY_UTXO          = "u-"  // u-network-address-utxo
	DB_KEY_LOCKEDUTXO    = "l-"  // l-network-address-utxo
	DB_KEY_LOCK_LASTTIME = "lt-" // lt-network-address

	DB_KEY_TEMPLATE_CONTRACT        = "tc-"    // tc-url-
	DB_KEY_TC_INVOKE_HISTORY        = "tch-"   // tch-url-id
	DB_KEY_TC_INVOKE_ITEM           = "tci-"   // tci-url-inutxo -> id
	DB_KEY_TC_INVOKE_HISTORY_BACKUP = "tchbk-" // tchbk-url-id
	DB_KEY_TC_INVOKE_RESULT         = "tcr-"   // tcr-url-txid
	DB_KEY_TC_INVOKER_STATUS        = "tcu-"   // tcu-url-addr
	DB_KEY_TC_SWAP_RUNNINGDATA      = "tcsr-"  // tcsr-url-id
	DB_KEY_TC_LIQ_DATA              = "tclp-"  // tclp-url-id
)

const legacySTPStatusKey = "status"

var (
	ErrWalletRecordMissing = errors.New("local wallet record is missing")
	ErrWalletRecordRead    = errors.New("could not read local wallet data")
	ErrWalletPassword      = snacl.ErrInvalidPassword
)

const (
	bitcoinTestnet4InitialBlockHashWindow = 144
	defaultInitialBlockHashWindow         = 7
)

var _mode string  //
var _chain string // mainnet, testnet
var _env string   // dev, test, prd

type Status struct {
	SoftwareVer    string
	DBver          string
	TotalWallet    int
	CurrentWallet  int64  // wallet ID
	CurrentAccount uint32 // account ID (index)
	CurrentChain   string
	SyncHeight     int
	SyncHeightL2   int

	SyncHeightL1            int
	BlockHashMapL1          map[int]string
	BlockHashMapL2          map[int]string
	L1BranchRecovery        *l1BranchRecovery
	L1PendingEffects        *l1ApplyObligation
	MaxFeeRateL1            int64
	HasStaked               bool
	ContractSubAccountIndex uint32

	sync.RWMutex
}

type statusOnDisk struct {
	SoftwareVer    string
	DBver          string
	TotalWallet    int
	CurrentWallet  int64
	CurrentAccount uint32
	CurrentChain   string
	SyncHeight     int
	SyncHeightL2   int

	SyncHeightL1            int
	BlockHashMapL1          map[int]string
	BlockHashMapL2          map[int]string
	L1BranchRecovery        *l1BranchRecovery
	L1PendingEffects        *l1ApplyObligation
	MaxFeeRateL1            int64
	HasStaked               bool
	ContractSubAccountIndex uint32
}

type STPClientStatus struct {
	SoftwareVer  string
	DBver        string
	SyncHeightL1 int
	SyncHeightL2 int

	BlockHashMapL1 map[int]string
	BlockHashMapL2 map[int]string

	MaxFeeRateL1 int64
}

const (
	WALLET_TYPE_MNEMONIC int = 0
	WALLET_TYPE_PRIVKEY  int = 1
	WALLET_TYPE_MONITOR  int = 2
)

type WalletInDB struct {
	Id           int64  // 钱包id，也是创建时间
	Mnemonic     []byte // 加密后的数据
	Salt         []byte
	Accounts     int // 用户启用的子账户数量
	Type         int // 0: 默认钱包，有助记词；1: 私钥钱包； 2: 观察钱包
	Name         string
	AccountNames map[uint32]string
	AccountDIDs  map[uint32]string
	// BIP352 is opt-in for each existing mnemonic subaccount. Once public,
	// an SP address must remain discoverable after reload and device recovery.
	SPEnabled map[uint32]bool
}

func getWalletDBKey(id int64) string {
	return fmt.Sprintf("%s%d", DB_KEY_WALLET, id)
}

func EncodeToBytes(data interface{}) ([]byte, error) {
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	err := enc.Encode(data)
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func DecodeFromBytes(data []byte, target interface{}) error {
	buf := bytes.NewBuffer(data)
	dec := gob.NewDecoder(buf)
	return dec.Decode(target)
}

func GetItemsFromDB(prefix []byte, db db.KVDB) (map[string][]byte, error) {
	result := make(map[string][]byte, 0)
	err := db.BatchRead(prefix, false, func(k, v []byte) error {
		result[string(k)] = v
		return nil
	})

	return result, err
}

func (p *Manager) initDB() error {

	// Status.DBver is the historical STP database schema version for shared
	// core/bootstrap databases. Wallet owns the migrated Status object, but it
	// must not rewrite that version before STP has upgraded channel data.
	if _, err := p.loadStatus(); err != nil {
		return err
	}

	wallets, err := loadAllWalletFromDB(p.db)
	if err != nil {
		return err
	}
	p.walletInfoMap = wallets
	if err := p.normalizeWalletCatalogLocked(); err != nil {
		return err
	}
	if err := p.loadAccountManagementProfileLocked(); err != nil {
		return err
	}

	// Wallet secrets are still locked here.  Reservation runtime state is
	// restored only after UnlockWallet has released p.mutex.
	loadedResv, err := LoadAllResvFromDB(p.db, nil)
	if err != nil {
		return err
	}
	for _, resv := range loadedResv {
		p.addResvLocked(resv)
	}

	if err := p.utxoLockerL1.Init(); err != nil {
		return err
	}
	if err := p.utxoLockerL2.Init(); err != nil {
		return err
	}
	// The L1 locker loads claims atomically saved with current channel and
	// contract records. Never decode business state again to reconstruct them.
	// The dedicated local consumer checks its durable branch after startup.
	// Until then an exact previously confirmed spend is never a new input,
	// even if a stale indexer temporarily reports it unspent.

	p.repair()

	return nil
}

func (p *Manager) repair() bool {

	return false
}

func loadAllWalletFromDB(db db.KVDB) (map[int64]*WalletInfo, error) {
	prefix := []byte(DB_KEY_WALLET)

	result := make(map[int64]*WalletInfo, 0)
	err := db.BatchRead(prefix, false, func(k, v []byte) error {

		var walletInfo WalletInDB
		err := DecodeFromBytes(v, &walletInfo)
		if err != nil {
			Log.Errorf("DecodeFromBytes failed. %v", err)
			return err
		}

		Log.Infof("wallet %d loaded", walletInfo.Id)

		result[walletInfo.Id] = &WalletInfo{
			WalletInDB: walletInfo,
		}
		return nil
	})

	return result, err
}

func saveWallet(db db.KVDB, wallet *WalletInDB) error {

	buf, err := EncodeToBytes(wallet)
	if err != nil {
		return err
	}

	err = db.Write([]byte(getWalletDBKey(wallet.Id)), buf)
	if err != nil {
		Log.Infof("saveWallet failed. %v", err)
		return err
	}
	Log.Infof("saveWallet succ")

	return nil
}

func loadWallet(db db.KVDB, id int64) (*WalletInDB, error) {
	buf, err := db.Read([]byte(getWalletDBKey(id)))
	if err != nil {
		Log.Infof("Read %s failed. %v", getWalletDBKey(id), err)
		if errors.Is(err, indexer.ErrKeyNotFound) {
			return nil, fmt.Errorf("%w: %w", ErrWalletRecordMissing, err)
		}
		return nil, fmt.Errorf("%w: %w", ErrWalletRecordRead, err)
	}

	var result WalletInDB
	err = DecodeFromBytes(buf, &result)
	if err != nil {
		Log.Errorf("DecodeFromBytes failed. %v", err)
		return nil, fmt.Errorf("%w: %w", ErrWalletRecordRead, err)
	}

	return &result, nil
}

func (p *Manager) loadStatus() (*Status, error) {
	status, loaded, err := loadStatusWithLegacyMigrationResult(p.db)
	if err != nil {
		return nil, err
	}
	if !loaded {
		wallets, err := loadAllWalletFromDB(p.db)
		if err != nil {
			return nil, err
		}
		if len(wallets) != 0 {
			return nil, fmt.Errorf("wallet selection is missing for an existing wallet")
		}
	}
	targetChain := _chain
	if p.cfg != nil && p.cfg.Chain != "" {
		targetChain = p.cfg.Chain
	}
	chainChanged := statusChainChanged(status, targetChain)
	if chainChanged {
		resetStatusChainState(status, targetChain)
	}
	needsTips := !loaded || chainChanged || statusChainTipsMissing(status)
	if needsTips {
		if err := saveStatusToDB(p.db, status); err != nil {
			return nil, fmt.Errorf("save initialized wallet status: %w", err)
		}
	}
	p.status = status
	return status, nil
}

func statusChainChanged(status *Status, targetChain string) bool {
	if status == nil || targetChain == "" {
		return false
	}
	status.RLock()
	defer status.RUnlock()
	return status.CurrentChain != "" && status.CurrentChain != targetChain
}

func statusChainTipsMissing(status *Status) bool {
	if status == nil {
		return true
	}
	status.RLock()
	defer status.RUnlock()
	return status.SyncHeightL1 < 0 || status.SyncHeightL2 < 0
}

func resetStatusChainState(status *Status, chain string) {
	if status == nil {
		return
	}
	status.Lock()
	status.CurrentChain = chain
	status.SyncHeight = -1
	status.SyncHeightL1 = -1
	status.SyncHeightL2 = -1
	status.BlockHashMapL1 = make(map[int]string)
	status.BlockHashMapL2 = make(map[int]string)
	status.L1BranchRecovery = nil
	status.L1PendingEffects = nil
	status.Unlock()
}

func loadStatusFromDB(kvdb db.KVDB) *Status {
	result := newDefaultStatus()
	if status, ok, _ := readStatusFromDB(kvdb, DB_KEY_STATUS); ok {
		return status
	}
	if status, ok, _ := readLegacySTPStatusFromDB(kvdb); ok {
		return status
	}
	return result
}

func loadStatusWithLegacyMigration(kvdb db.KVDB) *Status {
	status, _, _ := loadStatusWithLegacyMigrationResult(kvdb)
	return status
}

func loadStatusWithLegacyMigrationResult(kvdb db.KVDB) (*Status, bool, error) {
	legacyStatus, hasLegacy, err := readLegacySTPStatusFromDB(kvdb)
	if err != nil {
		return nil, false, err
	}
	var status *Status
	var hasStatus bool
	if !hasLegacy {
		status, hasStatus, err = readStatusFromDB(kvdb, DB_KEY_STATUS)
		if err != nil {
			return nil, false, err
		}
	}

	// Legacy STP nodes used one wallet and account zero. Recover that wallet
	// ID from the catalog while preserving the STP runtime and schema fields.
	if hasLegacy {
		status = legacyStatus
		wallets, err := loadAllWalletFromDB(kvdb)
		if err != nil {
			return nil, false, fmt.Errorf("load legacy STP wallet: %w", err)
		}
		if len(wallets) != 1 {
			return nil, false, fmt.Errorf("legacy STP requires one wallet, found %d", len(wallets))
		}
		for id := range wallets {
			status.CurrentWallet = id
		}
		status.CurrentAccount = 0
		status.TotalWallet = 1
	} else if !hasStatus {
		status = newDefaultStatus()
	}
	normalizeStatus(status)

	if hasLegacy {
		if err := saveStatusToDB(kvdb, status); err != nil {
			return nil, false, fmt.Errorf("migrate legacy status: %w", err)
		} else if err := kvdb.Delete([]byte(legacySTPStatusDBKey())); err != nil {
			return nil, false, fmt.Errorf("delete migrated legacy status: %w", err)
		} else {
			Log.Infof("legacy status migrated")
		}
	}

	return status, hasStatus || hasLegacy, nil
}

func newDefaultStatus() *Status {
	result := &Status{
		SoftwareVer:  SOFTWARE_VERSION,
		DBver:        DB_VERSION,
		SyncHeight:   -1,
		SyncHeightL1: -1,
		SyncHeightL2: -1,
	}
	normalizeStatus(result)
	return result
}

func readStatusFromDB(kvdb db.KVDB, key string) (*Status, bool, error) {
	buf, err := kvdb.Read([]byte(key))
	if err != nil {
		if errors.Is(err, db.ErrKeyNotFound) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read %s: %w", key, err)
	}

	status := &Status{}
	if err := decodeStatusFromBytes(buf, status); err != nil {
		return nil, false, fmt.Errorf("decode %s: %w", key, err)
	}
	normalizeStatus(status)
	return status, true, nil
}

func readLegacySTPStatusFromDB(kvdb db.KVDB) (*Status, bool, error) {
	key := legacySTPStatusDBKey()
	if key == DB_KEY_STATUS {
		return nil, false, nil
	}
	return readStatusFromDB(kvdb, key)
}

func legacySTPStatusDBKey() string {
	return GetDBKeyPrefix() + legacySTPStatusKey
}

func mergeLegacySTPStatus(status, legacy *Status) {
	if status == nil || legacy == nil {
		return
	}
	if legacy.SyncHeight != 0 {
		status.SyncHeight = legacy.SyncHeight
	}
	if legacy.SyncHeightL1 != 0 {
		status.SyncHeightL1 = legacy.SyncHeightL1
	} else if legacy.SyncHeight != 0 {
		status.SyncHeightL1 = legacy.SyncHeight
	}
	if legacy.SyncHeightL2 != 0 {
		status.SyncHeightL2 = legacy.SyncHeightL2
	}
	if len(legacy.BlockHashMapL1) != 0 {
		status.BlockHashMapL1 = legacy.BlockHashMapL1
	}
	if len(legacy.BlockHashMapL2) != 0 {
		status.BlockHashMapL2 = legacy.BlockHashMapL2
	}
	if legacy.MaxFeeRateL1 != 0 {
		status.MaxFeeRateL1 = legacy.MaxFeeRateL1
	}
	if legacy.HasStaked {
		status.HasStaked = true
	}
	if legacy.ContractSubAccountIndex != 0 {
		status.ContractSubAccountIndex = legacy.ContractSubAccountIndex
	}
}

func saveStatusToDB(kvdb db.KVDB, status *Status) error {
	// Keep a normal status save from overwriting a newer monitor checkpoint
	// after it has released the snapshot's read lock.
	status.RLock()
	defer status.RUnlock()
	onDisk := snapshotStatusLocked(status)
	buf, err := EncodeToBytes(&onDisk)
	if err != nil {
		return err
	}
	return kvdb.Write([]byte(DB_KEY_STATUS), buf)
}

// Caller owns Manager.mutex. Keep checkpoint writers excluded until the new
// selection is durable, then publish just the two selection fields.
func (p *Manager) saveAccountSelectionLocked(walletID int64, accountID uint32) error {
	p.status.Lock()
	defer p.status.Unlock()
	candidate := snapshotStatusLocked(p.status)
	candidate.CurrentWallet, candidate.CurrentAccount = walletID, accountID
	encoded, err := EncodeToBytes(&candidate)
	if err != nil {
		return err
	}
	if err := p.db.Write([]byte(DB_KEY_STATUS), encoded); err != nil {
		return err
	}
	if p.status.CurrentWallet != walletID || p.status.CurrentAccount != accountID {
		p.invalidateAccountEcho()
	}
	p.status.CurrentWallet, p.status.CurrentAccount = walletID, accountID
	return nil
}

func encodeStatusToBytes(status *Status) ([]byte, error) {
	status.RLock()
	onDisk := snapshotStatusLocked(status)
	status.RUnlock()
	return EncodeToBytes(&onDisk)
}

func snapshotStatusLocked(status *Status) statusOnDisk {
	return statusOnDisk{
		SoftwareVer:             status.SoftwareVer,
		DBver:                   status.DBver,
		TotalWallet:             status.TotalWallet,
		CurrentWallet:           status.CurrentWallet,
		CurrentAccount:          status.CurrentAccount,
		CurrentChain:            status.CurrentChain,
		SyncHeight:              status.SyncHeight,
		SyncHeightL2:            status.SyncHeightL2,
		SyncHeightL1:            status.SyncHeightL1,
		BlockHashMapL1:          cloneIntStringMap(status.BlockHashMapL1),
		BlockHashMapL2:          cloneIntStringMap(status.BlockHashMapL2),
		L1BranchRecovery:        cloneL1BranchRecovery(status.L1BranchRecovery),
		L1PendingEffects:        cloneL1ApplyObligation(status.L1PendingEffects),
		MaxFeeRateL1:            status.MaxFeeRateL1,
		HasStaked:               status.HasStaked,
		ContractSubAccountIndex: status.ContractSubAccountIndex,
	}
}

func decodeStatusFromBytes(buf []byte, status *Status) error {
	onDisk := &statusOnDisk{}
	if err := DecodeFromBytes(buf, onDisk); err == nil {
		*status = Status{
			SoftwareVer:             onDisk.SoftwareVer,
			DBver:                   onDisk.DBver,
			TotalWallet:             onDisk.TotalWallet,
			CurrentWallet:           onDisk.CurrentWallet,
			CurrentAccount:          onDisk.CurrentAccount,
			CurrentChain:            onDisk.CurrentChain,
			SyncHeight:              onDisk.SyncHeight,
			SyncHeightL2:            onDisk.SyncHeightL2,
			SyncHeightL1:            onDisk.SyncHeightL1,
			BlockHashMapL1:          onDisk.BlockHashMapL1,
			BlockHashMapL2:          onDisk.BlockHashMapL2,
			L1BranchRecovery:        onDisk.L1BranchRecovery,
			L1PendingEffects:        onDisk.L1PendingEffects,
			MaxFeeRateL1:            onDisk.MaxFeeRateL1,
			HasStaked:               onDisk.HasStaked,
			ContractSubAccountIndex: onDisk.ContractSubAccountIndex,
		}
		return nil
	}
	return DecodeFromBytes(buf, status)
}

func cloneIntStringMap(src map[int]string) map[int]string {
	if src == nil {
		return nil
	}
	dst := make(map[int]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// applyStatusSnapshot updates status data without replacing the destination
// object or copying its embedded mutex. Manager.status is shared with upper
// layers, so its pointer must remain stable after initialization.
func applyStatusSnapshot(dst, src *Status) {
	if dst == nil || src == nil || dst == src {
		return
	}

	src.RLock()
	snapshot := statusOnDisk{
		SoftwareVer:             src.SoftwareVer,
		DBver:                   src.DBver,
		TotalWallet:             src.TotalWallet,
		CurrentWallet:           src.CurrentWallet,
		CurrentAccount:          src.CurrentAccount,
		CurrentChain:            src.CurrentChain,
		SyncHeight:              src.SyncHeight,
		SyncHeightL2:            src.SyncHeightL2,
		SyncHeightL1:            src.SyncHeightL1,
		BlockHashMapL1:          cloneIntStringMap(src.BlockHashMapL1),
		BlockHashMapL2:          cloneIntStringMap(src.BlockHashMapL2),
		L1BranchRecovery:        cloneL1BranchRecovery(src.L1BranchRecovery),
		L1PendingEffects:        cloneL1ApplyObligation(src.L1PendingEffects),
		MaxFeeRateL1:            src.MaxFeeRateL1,
		HasStaked:               src.HasStaked,
		ContractSubAccountIndex: src.ContractSubAccountIndex,
	}
	src.RUnlock()

	dst.Lock()
	dst.SoftwareVer = snapshot.SoftwareVer
	dst.DBver = snapshot.DBver
	dst.TotalWallet = snapshot.TotalWallet
	dst.CurrentWallet = snapshot.CurrentWallet
	dst.CurrentAccount = snapshot.CurrentAccount
	dst.CurrentChain = snapshot.CurrentChain
	dst.SyncHeight = snapshot.SyncHeight
	dst.SyncHeightL2 = snapshot.SyncHeightL2
	dst.SyncHeightL1 = snapshot.SyncHeightL1
	dst.BlockHashMapL1 = snapshot.BlockHashMapL1
	dst.BlockHashMapL2 = snapshot.BlockHashMapL2
	dst.L1BranchRecovery = snapshot.L1BranchRecovery
	dst.L1PendingEffects = snapshot.L1PendingEffects
	dst.MaxFeeRateL1 = snapshot.MaxFeeRateL1
	dst.HasStaked = snapshot.HasStaked
	dst.ContractSubAccountIndex = snapshot.ContractSubAccountIndex
	dst.Unlock()
}

func (p *Manager) saveStatus() error {
	if p.status != nil {
		if err := saveStatusToDB(p.db, p.status); err != nil {
			Log.Infof("saveStatus failed. %v", err)
			return err
		}
		legacyKey := legacySTPStatusDBKey()
		if legacyKey != DB_KEY_STATUS {
			_ = p.db.Delete([]byte(legacyKey))
		}
		Log.Infof("saveStatus succ")
	}

	return nil
}

func normalizeStatus(status *Status) {
	if status.SoftwareVer == "" {
		status.SoftwareVer = SOFTWARE_VERSION
	}
	if status.DBver == "" {
		status.DBver = DB_VERSION
	}
	if status.CurrentChain == "" {
		status.CurrentChain = _chain
	}
	if status.BlockHashMapL1 == nil {
		status.BlockHashMapL1 = make(map[int]string)
	}
	if status.BlockHashMapL2 == nil {
		status.BlockHashMapL2 = make(map[int]string)
	}
	if status.SyncHeightL1 == 0 {
		if status.SyncHeight != 0 {
			status.SyncHeightL1 = status.SyncHeight
		} else if len(status.BlockHashMapL1) == 0 {
			status.SyncHeight = -1
			status.SyncHeightL1 = -1
		}
	}
	if status.SyncHeightL2 == 0 && len(status.BlockHashMapL2) == 0 {
		status.SyncHeightL2 = -1
	}
}

func initialStatusBlockHashWindow(chain string, l1 bool) int {
	if l1 && chain == "testnet" {
		return bitcoinTestnet4InitialBlockHashWindow
	}
	return defaultInitialBlockHashWindow
}

func loadBlockHashWindow(height, window int, client interface {
	GetBlockHash(int) (string, error)
}) map[int]string {
	result := make(map[int]string)
	if client == nil || height < 0 || window <= 0 {
		return result
	}
	start := height - window + 1
	if start < 0 {
		start = 0
	}
	for h := start; h <= height; h++ {
		hash, err := client.GetBlockHash(h)
		if err != nil {
			continue
		}
		result[h] = hash
	}
	return result
}

func (p *Manager) GetStatus() *Status {
	return p.status
}

func LoadStatusFromDB(kvdb db.KVDB) *Status {
	return loadStatusFromDB(kvdb)
}

func (p *Manager) SaveStatus() error {
	// Catalog batches own mutex until their durable selection is also live.
	// Never persist an earlier Status snapshot in that publication window.
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.saveStatus()
}

// SaveBlockMonitorProgress commits only the monitor checkpoint, not contract or
// locker state. Publish height and hash together only after the status write
// succeeds, keeping the shared Status object unchanged on failure.
func (p *Manager) SaveBlockMonitorProgress(l1 bool, height int, hash string, hashWindow int) error {
	return p.saveBlockMonitorProgress(l1, height, hash, hashWindow, false, nil)
}

// SaveL1BranchRollback publishes the verified ancestor and completed Core
// rollback together, in the existing checkpoint's DB write.
func (p *Manager) SaveL1BranchRollback(height int, hash string, hashWindow int) error {
	return p.saveBlockMonitorProgress(true, height, hash, hashWindow, true, nil)
}

// L1MonitorIdleRevision is sampled before inspecting local block work.
func (p *Manager) L1MonitorIdleRevision() uint64 {
	return p.l1CarrierPublicationGeneration.Load()
}

// SaveIdleL1MonitorProgress never fast-forwards across local work that was
// published after the caller's empty-work observation.
func (p *Manager) SaveIdleL1MonitorProgress(height, hashWindow int, idleRevision uint64) error {
	return p.saveBlockMonitorProgress(true, height, "", hashWindow, false, &idleRevision)
}

func (p *Manager) saveBlockMonitorProgress(l1 bool, height int, hash string, hashWindow int, branchRollback bool, idleRevision *uint64) error {
	var blockReceipt *coreSpliceApply
	defer func() {
		if blockReceipt != nil {
			p.applySpliceBlockOutputs(blockReceipt.pendingCtx, blockReceipt.block, blockReceipt.epoch, blockReceipt.pending)
		}
	}()
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if l1 {
		p.l1CarrierFrontierMu.Lock()
		defer p.l1CarrierFrontierMu.Unlock()
		if idleRevision != nil && *idleRevision != p.l1CarrierPublicationGeneration.Load() {
			return ErrL1BlockApplyDeferred
		}
	}
	p.status.Lock()
	defer p.status.Unlock()
	onDisk := snapshotStatusLocked(p.status)
	if pending := onDisk.L1PendingEffects; l1 && pending != nil {
		if !pending.Block.valid() || int(pending.Block.Height) != onDisk.SyncHeightL1+1 ||
			onDisk.BlockHashMapL1[onDisk.SyncHeightL1] != pending.ParentHash {
			return fmt.Errorf("invalid L1 application obligation")
		}
		if !branchRollback && (idleRevision != nil ||
			height != int(pending.Block.Height) || hash != pending.Block.Hash ||
			p.l1CarrierApplyActive != 0 || p.l1CarrierAppliedEffect != pending.Block) {
			return fmt.Errorf("L1 application obligation has not completed for %s", pending.Block)
		}
		onDisk.L1PendingEffects = nil
	}
	var spliceChanges map[string]coreSpliceTrack
	var seenSplice *coreSpliceApply
	if branchRollback {
		fork := onDisk.L1BranchRecovery
		ancestor := l1CarrierPoint{Height: int64(height), Hash: hash}
		if fork == nil || !ancestor.valid() || ancestor.Height >= fork.OldTip.Height ||
			p.status.BlockHashMapL1[height] != hash {
			return fmt.Errorf("invalid L1 recovery checkpoint")
		}
		if !fork.EarliestAncestor.valid() || ancestor.Height < fork.EarliestAncestor.Height {
			fork.EarliestAncestor = ancestor
		}
		fork.RolledBack = true
		if p.IsServerMode() {
			var err error
			if spliceChanges, err = p.coreSpliceRewind(ancestor, p.status.BlockHashMapL1); err != nil {
				return err
			}
		}
	} else if l1 && idleRevision == nil && p.coreSpliceApplied != nil {
		seen := p.coreSpliceApplied
		if seen.block == (l1CarrierPoint{Height: int64(height), Hash: hash}) && seen.epoch == p.l1CarrierReorgEpoch.Load() &&
			p.l1CarrierApplyActive == 0 && height == onDisk.SyncHeightL1+1 &&
			onDisk.BlockHashMapL1[onDisk.SyncHeightL1] == seen.parent {
			var err error
			if spliceChanges, err = p.checkCoreSpliceApply(seen); err != nil {
				return err
			}
			if len(seen.pending) != 0 {
				seenSplice = seen
			}
		}
	}
	progress, hashes := &onDisk.SyncHeightL2, &onDisk.BlockHashMapL2
	if l1 {
		progress, hashes = &onDisk.SyncHeightL1, &onDisk.BlockHashMapL1
	}
	rewind := l1 && height < *progress
	*progress = height
	if hash != "" {
		if *hashes == nil {
			*hashes = make(map[int]string)
		}
		(*hashes)[height] = hash
	}
	if hashWindow > 0 {
		for h := range *hashes {
			if h <= height-hashWindow || (rewind && h > height) {
				delete(*hashes, h)
			}
		}
	}
	buf, err := EncodeToBytes(&onDisk)
	if err != nil {
		return err
	}
	if err := p.saveCoreSpliceProgress(buf, spliceChanges); err != nil {
		return err
	}
	blockReceipt = seenSplice // only after successful authoritative ACK
	if l1 {
		p.coreSpliceApplied = nil
		p.status.SyncHeightL1, p.status.BlockHashMapL1 = *progress, *hashes
		p.status.L1PendingEffects = onDisk.L1PendingEffects
		p.l1CarrierAppliedEffect = l1CarrierPoint{}
		if branchRollback {
			p.status.L1BranchRecovery = onDisk.L1BranchRecovery
		}
	} else {
		p.status.SyncHeightL2, p.status.BlockHashMapL2 = *progress, *hashes
	}
	return nil
}

func (p *Manager) saveMnemonic(mn, password string, wallet common.Wallet) error {
	return p.saveSecret(mn, password, WALLET_TYPE_MNEMONIC, wallet)
}

func (p *Manager) saveSecret(secret, password string, ty int, w common.Wallet) error {
	wallet, err := p.prepareWalletSecret(secret, password, ty, w)
	if err != nil {
		return err
	}
	if ty == WALLET_TYPE_MNEMONIC {
		if err := p.validateWalletCatalogChangeLocked(&WalletInfo{WalletInDB: *wallet, Wallet: w}); err != nil {
			return err
		}
	}
	if err := saveWallet(p.db, wallet); err != nil {
		return err
	}
	p.walletInfoMap[wallet.Id] = &WalletInfo{WalletInDB: *wallet, Wallet: w}
	return nil
}

func (p *Manager) prepareWalletSecret(secret, password string, ty int, w common.Wallet) (*WalletInDB, error) {
	key, err := p.newSnaclKey(password)
	if err != nil {
		Log.Errorf("newSnaclKey failed. %v", err)
		return nil, err
	}

	en, err := key.Encrypt([]byte(secret))
	if err != nil {
		Log.Errorf("Encrypt failed. %v", err)
		return nil, err
	}

	salt := key.Marshal()

	wallet := &WalletInDB{
		Id:           w.GetId(),
		Mnemonic:     en,
		Salt:         salt,
		Accounts:     1,
		Type:         ty,
		Name:         defaultWalletName(len(p.walletInfoMap)),
		AccountNames: map[uint32]string{0: defaultAccountName(0)},
		AccountDIDs:  make(map[uint32]string),
	}
	// Deletions and user renames can leave the next numbered name occupied.
	for position := len(p.walletInfoMap); ; position++ {
		name := defaultWalletName(position)
		if p.accountProfile != nil {
			// The wallet identity is already unique across devices. A derived
			// suffix avoids coordinating independently allocated default names.
			name += " " + walletFingerprint(w)
		}
		used := false
		for _, existing := range p.walletInfoMap {
			if strings.Join(strings.Fields(existing.Name), " ") == name {
				used = true
				break
			}
		}
		if !used {
			wallet.Name = name
			break
		}
	}

	return wallet, nil
}

func (p *Manager) saveWalletSecretWithPassword(mn, password string, wallet *WalletInDB) error {
	updated, err := p.encryptWalletSecretWithPassword(mn, password, wallet)
	if err != nil {
		return err
	}
	if err := saveWallet(p.db, updated); err != nil {
		return err
	}
	*wallet = *updated
	return nil
}

func (p *Manager) encryptWalletSecretWithPassword(mn, password string, wallet *WalletInDB) (*WalletInDB, error) {
	if wallet == nil {
		return nil, fmt.Errorf("wallet is unavailable")
	}
	key, err := p.newSnaclKey(password)
	if err != nil {
		Log.Errorf("NewSecretKey failed. %v", err)
		return nil, err
	}

	en, err := key.Encrypt([]byte(mn))
	if err != nil {
		Log.Errorf("Encrypt failed. %v", err)
		return nil, err
	}

	updated := *wallet
	updated.Mnemonic = en
	updated.Salt = key.Marshal()
	return &updated, nil
}

func (p *Manager) loadWalletSecret(w *WalletInfo, password string) (string, error) {
	secret, err := p.loadWalletSecretBytes(w, password)
	if err != nil {
		return "", err
	}
	defer zeroBytes(secret)
	return string(secret), nil
}

func (p *Manager) loadWalletSecretBytes(w *WalletInfo, password string) ([]byte, error) {
	stored, err := p.readWalletRecord(w)
	if err != nil {
		return nil, err
	}
	return p.decryptWalletSecretBytes(stored, password)
}

func (p *Manager) readWalletRecord(w *WalletInfo) (*WalletInDB, error) {
	if w == nil {
		return nil, ErrWalletRecordMissing
	}
	stored, err := loadWallet(p.db, w.Id)
	if err != nil {
		return nil, err
	}
	if stored.Id != w.Id || stored.Type != w.Type {
		return nil, fmt.Errorf("%w: persisted wallet identity changed", ErrWalletRecordRead)
	}
	return stored, nil
}

func (p *Manager) refreshWalletCredentialCacheLocked(password string) error {
	return p.refreshWalletCredentialCacheExceptLocked(password, nil)
}

// alreadyRead was authenticated by this unlock under the same wallet lock.
func (p *Manager) refreshWalletCredentialCacheExceptLocked(password string, alreadyRead *WalletInDB) error {
	stored := make(map[int64]*WalletInDB, len(p.walletInfoMap))
	for id, info := range p.walletInfoMap {
		if alreadyRead != nil && id == alreadyRead.Id {
			stored[id] = alreadyRead
			continue
		}
		value, err := p.readWalletRecord(info)
		if err != nil {
			return err
		}
		if value.Id != id {
			return fmt.Errorf("%w: persisted wallet identity changed", ErrWalletRecordRead)
		}
		secret, err := p.decryptWalletSecretBytes(value, password)
		zeroBytes(secret)
		if err != nil {
			return err
		}
		stored[id] = value
	}
	p.applyWalletCredentialCacheLocked(stored)
	return nil
}

func (p *Manager) applyWalletCredentialCacheLocked(stored map[int64]*WalletInDB) {
	for id, value := range stored {
		p.walletInfoMap[id].Mnemonic = append([]byte(nil), value.Mnemonic...)
		p.walletInfoMap[id].Salt = append([]byte(nil), value.Salt...)
	}
}

// Prepared catalog entries have not been committed yet. Only those snapshot
// builders decrypt supplied ciphertext; password authentication reads the DB.
func (p *Manager) decryptWalletSecretBytes(w *WalletInDB, password string) ([]byte, error) {
	key, err := p.restoreSnaclKey(w.Salt, password)
	if err != nil {
		if errors.Is(err, ErrWalletPassword) {
			return nil, err
		}
		Log.Errorf("restoreSnaclKey failed. %v", err)
		return nil, fmt.Errorf("%w: %w", ErrWalletRecordRead, err)
	}

	mnemonic, err := key.Decrypt(w.Mnemonic)
	if err != nil {
		Log.Errorf("Decrypt failed. %v", err)
		return nil, fmt.Errorf("%w: %w", ErrWalletRecordRead, err)
	}

	return mnemonic, nil
}

func (p *Manager) restoreSnaclKey(salt []byte, password string) (*snacl.SecretKey, error) {
	pw := []byte(password)
	var sk snacl.SecretKey
	err := sk.Unmarshal(salt)
	if err == nil {
		err = sk.DeriveKey(&pw)
		if err == nil {
			return &sk, nil
		}
	}

	return nil, err
}

func (p *Manager) newSnaclKey(password string) (*snacl.SecretKey, error) {
	pw := []byte(password)
	key, err := snacl.NewSecretKey(&pw, snacl.DefaultN, snacl.DefaultR, snacl.DefaultP)
	if err != nil {
		Log.Errorf("NewSecretKey failed. %v", err)
		return nil, err
	}

	return key, nil
}

func (p *Manager) IsWalletExist() bool {
	return len(p.walletInfoMap) != 0
}

func dbNetworkKeyPrefix(env, chain string) string {
	return env + "-" + chain + "-"
}

func GetDBKeyPrefix() string {
	if _mode == LIGHT_NODE {
		return dbNetworkKeyPrefix(_env, _chain)
	}
	return ""
}

// 暂时不考虑地址
func GetLockedUtxoKey(network, utxo string) string {
	return GetDBKeyPrefix() + DB_KEY_LOCKEDUTXO + network + "-" + utxo
}

func ParseLockedUtxoKey(key string) (string, string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_LOCKEDUTXO
	if !strings.HasPrefix(key, prefix) {
		return "", "", fmt.Errorf("not a locked utxo key: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)
	parts := strings.Split(key, "-")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid format: %s", key)
	}
	return parts[0], parts[1], nil
}

func saveLockedUtxo(db db.KVDB, network, utxo string, value *LockedUtxo) error {
	buf, err := EncodeToBytes(value)
	if err != nil {
		Log.Errorf("saveLockedUtxo EncodeToBytes failed. %v", err)
		return err
	}

	err = db.Write([]byte(GetLockedUtxoKey(network, utxo)), buf)
	if err != nil {
		Log.Errorf("saveLockedUtxo failed. %v", err)
		return err
	}
	Log.Infof("saveLockedUtxo succ. %s", utxo)
	return nil
}

func DeleteLockedUtxo(db db.KVDB, network, utxo string) error {
	Log.Infof("DeleteLockedUtxo succ. %s", utxo)
	return db.Delete([]byte(GetLockedUtxoKey(network, utxo)))
}

func DeleteAllLockedUtxo(db db.KVDB, network string) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_LOCKEDUTXO + network)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	if err != nil {
		return err
	}
	return deleteAllLastLockTime(db, network)
}

// 暂时不考虑地址
func loadAllLockedUtxoFromDB(db db.KVDB, network string) (map[string]*LockedUtxo, error) {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_LOCKEDUTXO + network + "-")

	result := make(map[string]*LockedUtxo, 0)
	err := db.BatchRead(prefix, false, func(k, v []byte) error {
		_, utxo, err := ParseLockedUtxoKey(string(k))
		if err != nil {
			Log.Errorf("ParseLockedUtxoKey failed. %v", err)
			return err
		}

		var value LockedUtxo
		err = DecodeFromBytes(v, &value)
		if err != nil {
			Log.Errorf("DecodeFromBytes %s failed. %v", string(k), err)
			return err
		}

		result[utxo] = &value
		return nil
	})

	return result, err
}

// 暂时不考虑地址
func GeLastLockTimeKey(network string) string {
	//return GetDBKeyPrefix() + DB_KEY_LOCK_LASTTIME + network + "-" + address
	return GetDBKeyPrefix() + DB_KEY_LOCK_LASTTIME + network
}

func ParseLastLockTimeKey(key string) (string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_LOCK_LASTTIME
	if !strings.HasPrefix(key, prefix) {
		return "", fmt.Errorf("not a key of lasttime of lock: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)
	parts := strings.Split(key, "-")
	if len(parts) != 1 {
		return "", fmt.Errorf("invalid format: %s", key)
	}
	return parts[0], nil
}

func saveLastLockTime(db db.KVDB, network string, t int64) error {
	buf, err := EncodeToBytes(t)
	if err != nil {
		Log.Errorf("saveLastLockTime EncodeToBytes failed. %v", err)
		return err
	}

	err = db.Write([]byte(GeLastLockTimeKey(network)), buf)
	if err != nil {
		Log.Errorf("saveLastLockTime failed. %v", err)
		return err
	}
	Log.Infof("saveLastLockTime succ. %d", t)
	return nil
}

func loadLastLockTime(db db.KVDB, network string) (int64, error) {
	key := GeLastLockTimeKey(network)

	buf, err := db.Read([]byte(key))
	if err != nil {
		//Log.Errorf("Read %s failed. %v", key, err)
		return 0, err
	}
	var value int64
	err = DecodeFromBytes(buf, &value)
	if err != nil {
		Log.Errorf("DecodeFromBytes %s failed. %v", key, err)
		return 0, err
	}

	return value, nil
}

func deleteAllLastLockTime(db db.KVDB, network string) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_LOCK_LASTTIME + network)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	return err
}

func DeleteAllKeysWithPrefix(db db.KVDB, prefix []byte) ([]string, error) {
	keys := make([]string, 0)
	err := db.BatchRead(prefix, false, func(k, v []byte) error {
		keys = append(keys, string(k))
		return nil
	})

	if err != nil {
		return nil, err
	}

	batch := db.NewWriteBatch()
	if batch == nil {
		Log.Errorf("NewBatchWrite failed")
		return nil, fmt.Errorf("NewBatchWrite failed")
	}
	defer batch.Close()

	for _, key := range keys {
		err := batch.Delete([]byte(key))
		if err != nil {
			Log.Errorf("db.Remove %s failed. %v", key, err)
			return nil, err
		}
	}
	err = batch.Flush()
	if err != nil {
		return nil, err
	}
	Log.Infof("deleted %d keys with prefix %s", len(keys), string(prefix))
	return keys, nil
}

func GetTickerInfoKey(name string) string {
	return fmt.Sprintf("%s%s%s", GetDBKeyPrefix(), DB_KEY_TICKER_INFO, name)
}

func ParseTickerInfoKey(key string) (string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_TICKER_INFO
	if !strings.HasPrefix(key, prefix) {
		return "", fmt.Errorf("not a ticker info key: %s", key)
	}
	return strings.TrimPrefix(key, prefix), nil
}

func saveTickerInfo(db db.KVDB, ticker *indexer.TickerInfo) error {
	if ticker == nil {
		return fmt.Errorf("missing ticker metadata")
	}
	if ticker.AssetName.Protocol == "rgb11" {
		rgb11TickerWriteMu.Lock()
		defer rgb11TickerWriteMu.Unlock()
		batch, err := NewAtomicWriteBatch(db)
		if err != nil {
			return err
		}
		defer batch.Close()
		if err := stageRGB11TickerInfo(db, batch, ticker); err != nil {
			return err
		}
		return batch.Flush()
	}
	buf, err := EncodeToBytes(ticker)
	if err != nil {
		return err
	}
	err = db.Write([]byte(GetTickerInfoKey(ticker.AssetName.String())), buf)
	if err != nil {
		Log.Errorf("saveRuneInfo failed. %v", err)
		return err
	}
	Log.Infof("saveTickerInfo succ. %s", ticker.AssetName.String())
	return nil
}

func loadTickerInfo(db db.KVDB, name *swire.AssetName) (*indexer.TickerInfo, error) {
	if name.Protocol == "rgb11" {
		return loadRGB11TickerInfo(db, name)
	}
	key := GetTickerInfoKey(name.String())

	buf, err := db.Read([]byte(key))
	if err != nil {
		Log.Warningf("Read %s failed. %v", key, err)
		return nil, err
	}
	var value indexer.TickerInfo
	err = DecodeFromBytes(buf, &value)
	if err != nil {
		Log.Errorf("DecodeFromBytes %s failed. %v", key, err)
		return nil, err
	}

	return &value, nil
}

func deleteAllTickerInfoFromDB(db db.KVDB) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TICKER_INFO)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	return err
}

func SaveInscribeResv(db db.KVDB, resv *InscribeResv) error {
	return SaveReservation(db, resv)
}

func LoadInscribeResv(db db.KVDB, id int64) (*InscribeResv, error) {
	resv, err := LoadReservation(db, nil, RESV_TYPE_INSC, id)
	if err != nil {
		return nil, err
	}
	insc, ok := resv.(*InscribeResv)
	if !ok {
		return nil, fmt.Errorf("reservation %d is not inscribe", id)
	}
	return insc, nil
}

func DeleteInscribeResv(db db.KVDB, id int64) error {
	return DeleteReservation(db, RESV_TYPE_INSC, id)
}

func GetResvKey(typ string, id int64) string {
	return fmt.Sprintf("%s%s%s-%d", GetDBKeyPrefix(), DB_KEY_RESV, typ, id)
}

func ParseResvKey(key string) (string, int64, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_RESV
	if !strings.HasPrefix(key, prefix) {
		return "", -1, fmt.Errorf("not a reservation: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)
	parts := strings.Split(key, "-")
	if len(parts) != 2 {
		return "", -1, fmt.Errorf("invalid reservation key: %s", key)
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", -1, err
	}
	return parts[0], id, nil
}

func LoadAllResvFromDB(db db.KVDB, _ *Manager) (map[int64]Reservation, error) {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_RESV)
	result := make(map[int64]Reservation, 0)
	invalidKeys := make([]string, 0)
	err := db.BatchRead(prefix, false, func(k, v []byte) error {
		typ, id, err := ParseResvKey(string(k))
		if err != nil {
			Log.Errorf("ParseResvKey failed. %v", err)
			return err
		}
		value := newResvFromType(typ)
		if value == nil {
			// The wallet SDK shares this reservation namespace with upper
			// layers such as transcend.  Those layers load their own types.
			return nil
		}
		err = DecodeFromBytes(v, value.GetStructInDB())
		if err != nil {
			invalidKeys = append(invalidKeys, string(k))
			if isIgnorableLegacyReservationDecodeError(typ, err) {
				Log.Warnf("ignore legacy reservation %s: %v", string(k), err)
				return nil
			}
			return fmt.Errorf("decode reservation %s: %w", string(k), err)
		}
		if value.GetStatus() <= RS_CLOSED {
			return nil
		}
		result[id] = value
		Log.Infof("LoadAllResvFromDB loaded. %d %s 0x%x", value.GetId(), value.GetType(), value.GetStatus())
		return nil
	})
	if err != nil {
		return nil, err
	}

	deleteInvalidKey := false
	if deleteInvalidKey && len(invalidKeys) > 0 {
		wb := db.NewWriteBatch()
		for _, k := range invalidKeys {
			wb.Delete([]byte(k))
		}
		wb.Flush()
	}
	return result, nil
}

func isIgnorableLegacyReservationDecodeError(typ string, err error) bool {
	if typ != RESV_TYPE_LOCALACTION || err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "wrong type (interface {}) for received field") &&
		strings.Contains(msg, ".ActionParam")
}

func cloneFundingReservationForRuntime(resv *FundingReservation) *FundingReservation {
	if resv == nil {
		return nil
	}
	clone := *resv
	clone.Channel = nil
	return &clone
}

// initializeLocalReadyChannels installs persisted idle channels once their
// wallet keys are available. It does not sync with a peer or rewrite channel
// data. Existing runtimes and unfinished operations retain their ownership.
// The caller holds channelIdentityMu while unlocking the wallet catalog.
func (p *Manager) initializeLocalReadyChannels() error {
	return p.initializeLocalChannels(false)
}

// DeferChannelStartupRestore is configured before unlock by the embedded STP
// service, which may need to migrate legacy channel records before restoration.
func (p *Manager) DeferChannelStartupRestore() {
	p.deferChannelStartupRestore = true
}

// RestoreSTPChannels restores all active states after STP's DB migration,
// before STP starts its monitors. The SDK owns the live channel registry.
func (p *Manager) RestoreSTPChannels() error {
	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	p.mutex.RLock()
	initialized := p.localReadyChannelsInitialized
	p.mutex.RUnlock()
	if initialized {
		return nil
	}
	p.restorePendingChannelRuntime()
	return p.initializeLocalChannels(true)
}

func (p *Manager) restorePendingChannelRuntime() {
	p.rehydratePendingFundingRuntime()
	p.rehydratePendingClosingRuntime()
	if err := p.rehydratePendingSplicingRuntime(); err != nil {
		Log.Warningf("restore pending splicing channels failed: %v", err)
	}
	if err := p.rehydratePendingLocalActionRuntime(); err != nil {
		Log.Warningf("restore pending local action channels failed: %v", err)
	}
	if err := p.rehydratePendingPaymentRuntime(); err != nil {
		Log.Warningf("restore pending payment channels failed: %v", err)
	}
}

func (p *Manager) initializeLocalChannels(includeInFlight bool) error {
	p.mutex.RLock()
	initialized := p.localReadyChannelsInitialized
	p.mutex.RUnlock()
	if initialized {
		return nil
	}
	channels, refs, err := p.loadStartupChannelSnapshots()
	if err != nil {
		return err
	}
	var initializationErrors []error
	for id, stored := range channels {
		if stored.Status <= CS_CLOSED || (!includeInFlight && (stored.Status != CS_READY || p.GetChannel(id) != nil)) {
			continue
		}
		current := p.GetChannel(id)
		recoveredCommitment, pendingReady := false, false
		if stored.Status == CS_READY && current == nil {
			pending, err := p.inspectSTPReadyJournals(stored)
			if errors.Is(err, errInvalidSTPReadyJournal) {
				Log.Warningf("quarantine channel %s at startup: %v", id, err)
				continue
			}
			if err != nil {
				initializationErrors = append(initializationErrors, fmt.Errorf("channel %s recovery read: %w", id, err))
				continue
			}
			pendingReady = pending
			if pending && !includeInFlight {
				Log.Warningf("channel %s requires signed recovery before READY installation", id)
				continue
			}
		}
		if includeInFlight {
			recovered, err := p.LoadSTPRevocationRecovery(stored)
			if err != nil {
				initializationErrors = append(initializationErrors, fmt.Errorf("channel %s recovery: %w", id, err))
				continue
			}
			if recovered != nil {
				stored = recovered
				recoveredCommitment = true
			}
			if current != nil && !recoveredCommitment {
				continue
			}
		}

		owner := p.FindWalletById(stored.LocalWalletId)
		if stored.LocalWalletId == 0 || (includeInFlight && owner == nil) {
			owner = p.findWalletByChannelLocalKey(&Channel{ChannelInDB: *stored})
		} else if owner != nil {
			owner = owner.Clone()
			owner.SetSubAccount(stored.LocalChanCfg.WalletId)
		}
		if owner == nil {
			initializationErrors = append(initializationErrors, fmt.Errorf("channel %s local wallet is unavailable", id))
			continue
		}
		if stored.LocalChanCfg.PaymentKey == nil || stored.RemoteChanCfg.PaymentKey == nil ||
			!stored.LocalChanCfg.PaymentKey.IsEqual(owner.GetPaymentPubKey()) {
			initializationErrors = append(initializationErrors, fmt.Errorf("channel %s local wallet key mismatch", id))
			continue
		}
		expectedID, err := GetP2WSHaddress(stored.LocalChanCfg.PaymentKey.SerializeCompressed(),
			stored.RemoteChanCfg.PaymentKey.SerializeCompressed())
		if err != nil || expectedID != id || stored.ChannelId != id {
			initializationErrors = append(initializationErrors, fmt.Errorf("channel %s payment keys do not match channel id", id))
			continue
		}
		channel := current
		p.mutex.Lock()
		if p.channelMap[id] != current || (!includeInFlight && p.rejectUnfinishedChannelLifecycleLocked(id,
			owner.GetWalletId(), owner.GetPaymentPubKey().SerializeCompressed()) != nil) {
			p.mutex.Unlock()
			continue
		}
		if includeInFlight && channel == nil {
			channel = p.pendingStartupChannelLocked(stored)
		}
		// Keep the same object and data for an already restored operation.
		if channel == nil {
			channel = &Channel{ChannelInDB: *stored, manager: p,
				localWallet: owner.Clone(), PeerRPC: p.GetPeerNodeClient(stored)}
			if !recoveredCommitment {
				channel.setRGBOwnerRef(refs[id].owner)
			}
			if includeInFlight {
				channel.LocalWalletId = owner.GetId()
			}
			if !recoveredCommitment && channel.Status == CS_READY {
				if old := refs[id].legacy; !pendingReady && old != ([32]byte{}) {
					if err := p.compactLegacyRGBReady(channel, old); err != nil {
						p.mutex.Unlock()
						initializationErrors = append(initializationErrors, fmt.Errorf("channel %s local RGB owner: %w", id, err))
						continue
					}
				}
				channel.stripOwnedRGBLive()
			}
		} else if channel.localWallet == nil || channel.localWallet.GetWalletId() != owner.GetWalletId() {
			p.mutex.Unlock()
			initializationErrors = append(initializationErrors, fmt.Errorf("channel %s in-flight wallet mismatch", id))
			continue
		} else if recoveredCommitment {
			// Apply the verified journal overlay to the same runtime object.
			channel.ChannelInDB = *stored
			channel.setRGBOwnerRef([32]byte{})
			channel.LocalWalletId = owner.GetId()
		}
		p.installChannelLocked(channel)
		p.mutex.Unlock()
		if tower := p.GetWatchTower(); tower != nil {
			tower.CleanCurrentRemoteCommitTx(channel)
		}
	}
	p.reconcileReadyOpenChannelOperationLogs(channels)
	if len(initializationErrors) == 0 {
		p.mutex.Lock()
		p.localReadyChannelsInitialized = true
		p.mutex.Unlock()
	}
	// A bad record must not block recovery of other installed channels.
	p.startSTPChannelMaterialRestore()
	return errors.Join(initializationErrors...)
}

// pendingStartupChannelLocked reuses the exact operation generation when a
// funding/closing reservation already restored it without publishing it.
func (p *Manager) pendingStartupChannelLocked(stored *ChannelInDB) *Channel {
	if resv := p.closingChannelMap[stored.UpdateTime]; resv != nil && resv.ChannelId == stored.ChannelId && resv.Channel != nil {
		return resv.Channel
	}
	if resv := p.fundingChannelMap[stored.FundingTime]; resv != nil && resv.ChannelId == stored.ChannelId && resv.Channel != nil {
		return resv.Channel
	}
	return nil
}

// rehydratePendingFundingRuntime restores only restart-safe open-channel
// reservations.  Other channel operations have additional transient ownership
// state and require their own recovery state machines.
func (p *Manager) rehydratePendingFundingRuntime() {
	p.mutex.RLock()
	reservations := make(map[int64]*FundingReservation, len(p.fundingChannelMap))
	for id, resv := range p.fundingChannelMap {
		reservations[id] = resv
	}
	p.mutex.RUnlock()

	channelCache := make(map[string]*Channel)
	for id, original := range reservations {
		if original == nil || original.Channel != nil {
			continue
		}
		replacement := cloneFundingReservationForRuntime(original)
		if replacement == nil {
			continue
		}
		if err := replacement.InitLocalWallet(p); err != nil {
			Log.Warnf("restore funding reservation %d local wallet failed. %v", id, err)
			continue
		}
		if replacement.WalletId.Id != 0 && replacement.LocalWallet() == nil {
			Log.Warnf("restore funding reservation %d local wallet %d is unavailable", id, replacement.WalletId.Id)
			continue
		}

		channel := channelCache[replacement.ChannelId]
		if channel == nil {
			var err error
			channel, err = p.loadPendingFundingChannel(replacement.ChannelId, replacement.Id, replacement.WalletId)
			if err != nil {
				Log.Warnf("restore funding reservation %d channel failed. %v", id, err)
				continue
			}
			channelCache[replacement.ChannelId] = channel
		}
		replacement.Channel = channel

		p.mutex.Lock()
		if current, ok := p.fundingChannelMap[id]; ok && current == original {
			p.addResvLocked(replacement)
		}
		p.mutex.Unlock()
	}
}

// rehydratePendingSplicingRuntime restores the persisted post-negotiation
// channel without signing, broadcasting or rewriting either database record.
// The caller holds channelIdentityMu after unlocking the wallet catalog.
func (p *Manager) rehydratePendingSplicingRuntime() error {
	reservations := p.GetSplicingReservations()
	var recoveryErrors []error
	for id, original := range reservations {
		if original == nil || original.Channel != nil || p.GetChannel(original.ChannelId) != nil {
			continue
		}
		in := original.Status >= RS_SPLICINGIN_STARTED && original.Status <= RS_SPLICINGIN_ANCHOR_BROADCASTED
		out := original.Status >= RS_SPLICINGOUT_STARTED && original.Status <= RS_SPLICINGOUT_BROADCASTED
		if !in && !out {
			continue
		}
		loaded, err := LoadReservation(p.db, p, RESV_TYPE_SPLICING, id)
		if err != nil {
			recoveryErrors = append(recoveryErrors, fmt.Errorf("reload splicing reservation %d: %w", id, err))
			continue
		}
		replacement, ok := loaded.(*SplicingReservation)
		if !ok || replacement == nil || replacement.Id != id || replacement.ChannelId != original.ChannelId ||
			replacement.WalletId != original.WalletId || replacement.Status != original.Status {
			recoveryErrors = append(recoveryErrors, fmt.Errorf("splicing reservation %d persisted identity or phase mismatch", id))
			continue
		}
		channel, err := p.loadPendingSplicingChannel(replacement)
		if err != nil {
			recoveryErrors = append(recoveryErrors, fmt.Errorf("restore splicing reservation %d: %w", id, err))
			continue
		}

		p.mutex.Lock()
		if p.splicingChannelMap[id] != original || original.Channel != nil ||
			original.Status != replacement.Status || p.channelMap[channel.ChannelId] != nil {
			p.mutex.Unlock()
			continue
		}
		conflict := false
		for otherID, other := range p.resvMap {
			if otherID != id && other != nil &&
				reservationMatchesChannelContext(other, channel.ChannelId, other.GetWalletId()) {
				conflict = true
				break
			}
		}
		if conflict {
			p.mutex.Unlock()
			recoveryErrors = append(recoveryErrors, fmt.Errorf("channel %s has another unfinished operation", channel.ChannelId))
			continue
		}
		replacement.Channel = channel
		p.addResvLocked(replacement)
		p.installChannelLocked(channel)
		p.mutex.Unlock()
		if tower := p.GetWatchTower(); tower != nil {
			tower.CleanCurrentRemoteCommitTx(channel)
		}
	}
	return errors.Join(recoveryErrors...)
}

func (p *Manager) loadPendingSplicingChannel(resv *SplicingReservation) (*Channel, error) {
	wallet := resv.LocalWallet()
	if resv.ChannelId == "" || resv.Id <= 0 || resv.WalletId.Id == 0 || wallet == nil ||
		wallet.GetWalletId() != resv.WalletId {
		return nil, fmt.Errorf("invalid splicing channel or local wallet identity")
	}
	p.mutex.RLock()
	info := p.walletInfoMap[resv.WalletId.Id]
	accountExists := info != nil && uint64(resv.WalletId.SubAccountId) < uint64(info.Accounts)
	p.mutex.RUnlock()
	if !accountExists {
		return nil, fmt.Errorf("splicing wallet account is unavailable")
	}
	var ref [32]byte
	stored, err := loadChannelWithRef(p.db, resv.ChannelId, &ref)
	if err != nil {
		return nil, err
	}
	if stored.ChannelId != resv.ChannelId || stored.Status != CS_READY || stored.UpdateTime != resv.Id {
		return nil, fmt.Errorf("channel %s identity, READY state or splicing generation mismatch", resv.ChannelId)
	}
	if err := p.requireSTPReadyJournals(stored); err != nil {
		return nil, err
	}
	if stored.LocalWalletId != resv.WalletId.Id || stored.LocalChanCfg.WalletId != resv.WalletId.SubAccountId {
		return nil, fmt.Errorf("channel %s wallet/account does not match splicing reservation", resv.ChannelId)
	}
	if stored.LocalChanCfg.PaymentKey == nil || stored.RemoteChanCfg.PaymentKey == nil ||
		wallet.GetPaymentPubKey() == nil || !stored.LocalChanCfg.PaymentKey.IsEqual(wallet.GetPaymentPubKey()) {
		return nil, fmt.Errorf("channel %s local payment key mismatch", resv.ChannelId)
	}
	expectedID, err := GetP2WSHaddress(stored.LocalChanCfg.PaymentKey.SerializeCompressed(),
		stored.RemoteChanCfg.PaymentKey.SerializeCompressed())
	if err != nil || expectedID != resv.ChannelId {
		return nil, fmt.Errorf("channel %s payment keys do not match channel id", resv.ChannelId)
	}
	in := resv.Status >= RS_SPLICINGIN_STARTED && resv.Status <= RS_SPLICINGIN_ANCHOR_BROADCASTED
	if (!in || resv.NeedSendSplicingTx) && resv.SplicingTx == nil {
		return nil, fmt.Errorf("splicing transaction is missing")
	}
	if resv.RecoverAscended {
		if !in || resv.NeedSendSplicingTx || resv.RecoveredAnchorTxId == "" ||
			resv.RecoveredAnchorOutpoint != resv.RecoveredAnchorTxId+":0" {
			return nil, fmt.Errorf("invalid recovered Anchor identity")
		}
	} else if resv.AnchorTx == nil {
		return nil, fmt.Errorf("splicing Anchor transaction is missing")
	}
	for _, tx := range resv.PreTxs {
		if tx == nil {
			return nil, fmt.Errorf("splicing prerequisite transaction is missing")
		}
	}
	channel := &Channel{ChannelInDB: *stored, manager: p, localWallet: wallet,
		PeerRPC: p.GetPeerNodeClient(stored)}
	channel.setRGBOwnerRef(ref)
	return channel, nil
}

func (p *Manager) rehydratePendingClosingRuntime() {
	p.mutex.RLock()
	reservations := make(map[int64]*ClosingReservation, len(p.closingChannelMap))
	for id, resv := range p.closingChannelMap {
		reservations[id] = resv
	}
	p.mutex.RUnlock()

	for id, original := range reservations {
		loaded, err := LoadReservation(p.db, p, RESV_TYPE_CLOSE, id)
		if err != nil {
			Log.Warnf("reload closing reservation %d failed. %v", id, err)
			continue
		}
		replacement, ok := loaded.(*ClosingReservation)
		if !ok || replacement == nil {
			Log.Warnf("reload closing reservation %d returned %T", id, loaded)
			continue
		}
		if replacement.WalletId.Id != 0 && replacement.LocalWallet() == nil {
			Log.Warnf("restore closing reservation %d local wallet %d is unavailable", id, replacement.WalletId.Id)
			continue
		}
		channel, terminal, err := p.loadPendingClosingChannel(replacement.ChannelId, replacement.Id, replacement.WalletId)
		if err != nil {
			Log.Warnf("restore closing reservation %d channel failed. %v", id, err)
			continue
		}
		if terminal {
			replacement.Status = RS_CLOSED
			if err := p.SaveWalletReservation(replacement); err != nil {
				Log.Warnf("close terminal reservation %d after restart failed. %v", id, err)
				continue
			}
			p.DelResvWithId(id)
			continue
		}
		if err := dropRGBCoopMirror(replacement, channel); err != nil {
			Log.Warnf("restore cooperative RGB proof owner %d failed. %v", id, err)
			continue
		}
		replacement.Channel = channel

		p.mutex.Lock()
		if current, ok := p.closingChannelMap[id]; ok && current == original {
			p.addResvLocked(replacement)
		}
		p.mutex.Unlock()
	}
}

// rehydratePendingLocalActionRuntime restores the local channel required by an
// active lock-with-expand action. Peer snapshots remain gated while the action
// is pending, so restart recovery must use only the wallet's persisted channel.
func (p *Manager) rehydratePendingLocalActionRuntime() error {
	if err := p.rehydrateClosedChannelIntents(); err != nil {
		return err
	}
	p.mutex.RLock()
	reservations := make(map[int64]*LocalActionPerformData, len(p.localActionPerformMap))
	for id, reservation := range p.localActionPerformMap {
		resv, ok := reservation.(*LocalActionPerformData)
		if ok {
			reservations[id] = resv
		}
	}
	p.mutex.RUnlock()

	var recoveryErrors []error
	for id, resv := range reservations {
		if resv == nil {
			continue
		}
		resv.Mutex().RLock()
		active := resv.Status > RS_CLOSED &&
			resv.Status != RS_PERFORM_ACTION_COMPLETED &&
			resv.Action == LOCAL_ACTION_LOCK_WITH_EXPAND &&
			p.localActionBelongsToCurrentWallet(resv)
		param, ok := resv.ActionParam.(*LocalActionParam_Expand)
		resv.Mutex().RUnlock()
		if !active {
			continue
		}
		if !ok || param == nil || param.ChannelId == "" {
			recoveryErrors = append(recoveryErrors,
				fmt.Errorf("restore local action %d channel: invalid lock-with-expand parameters", id))
			continue
		}

		if current := p.GetChannel(param.ChannelId); current != nil {
			if !localActionChannelOwnedByReservation(current, resv) {
				recoveryErrors = append(recoveryErrors, fmt.Errorf(
					"restore local action %d channel %s: channel belongs to another wallet",
					id, param.ChannelId))
			}
			continue
		}
		stored, err := p.LoadChannelInDB(param.ChannelId)
		if err != nil {
			recoveryErrors = append(recoveryErrors,
				fmt.Errorf("restore local action %d channel %s: %w", id, param.ChannelId, err))
			continue
		}
		if !localActionStoredChannelOwnedByReservation(stored, resv) {
			recoveryErrors = append(recoveryErrors, fmt.Errorf(
				"restore local action %d channel %s: persisted channel belongs to another wallet",
				id, param.ChannelId))
			continue
		}
		channel, err := p.LoadChannel(param.ChannelId)
		if err != nil {
			recoveryErrors = append(recoveryErrors,
				fmt.Errorf("restore local action %d channel %s: %w", id, param.ChannelId, err))
			continue
		}
		if !localActionChannelOwnedByReservation(channel, resv) {
			recoveryErrors = append(recoveryErrors, fmt.Errorf(
				"restore local action %d channel %s: channel belongs to another wallet",
				id, param.ChannelId))
			continue
		}
		if channel.Status == CS_READY {
			if err := p.requireSTPReadyJournals(&channel.ChannelInDB); err != nil {
				recoveryErrors = append(recoveryErrors, fmt.Errorf("restore local action %d channel %s: %w", id, param.ChannelId, err))
				continue
			}
		}

		p.mutex.RLock()
		current, stillPending := p.localActionPerformMap[id]
		stillPending = stillPending && current == resv
		p.mutex.RUnlock()
		resv.Mutex().RLock()
		stillPending = stillPending && resv.Status > RS_CLOSED &&
			resv.Status != RS_PERFORM_ACTION_COMPLETED
		resv.Mutex().RUnlock()
		if !stillPending {
			continue
		}
		if err := p.EnableChannel(channel); err != nil {
			recoveryErrors = append(recoveryErrors,
				fmt.Errorf("restore local action %d channel %s: %w", id, param.ChannelId, err))
		}
	}
	return errors.Join(recoveryErrors...)
}

// rehydratePendingRemoteActionRuntime restores the saved local identity.
// For an initiator, ReqPubKey must match the local signer. For a responder,
// ReqPubKey belongs to the peer; use the saved local wallet/account instead.
func (p *Manager) rehydratePendingRemoteActionRuntime(includeResponders bool) error {
	p.mutex.RLock()
	reservations := make(map[int64]*RemoteActionPerformReservation, len(p.remoteActionPerformMap))
	for id, reservation := range p.remoteActionPerformMap {
		resv, ok := reservation.(*RemoteActionPerformReservation)
		if ok {
			reservations[id] = resv
		}
	}
	p.mutex.RUnlock()

	var recoveryErrors []error
	for id, resv := range reservations {
		if resv == nil {
			continue
		}
		resv.Mutex().RLock()
		active := needsRemoteActionSignerRecovery(resv, includeResponders)
		initiator, expected := resv.IsInitiator, resv.WalletId
		resv.Mutex().RUnlock()
		if !active {
			continue
		}

		var signer common.Wallet
		var err error
		if initiator {
			signer, err = p.findRemoteActionSigningWallet(resv)
		} else {
			signer, err = p.findRemoteActionResponderWallet(expected)
		}
		if err != nil {
			recoveryErrors = append(recoveryErrors,
				fmt.Errorf("restore remote action %d signer: %w", id, err))
			continue
		}

		p.mutex.RLock()
		current, stillActive := p.remoteActionPerformMap[id]
		stillActive = stillActive && current == resv
		p.mutex.RUnlock()
		resv.Mutex().Lock()
		stillActive = stillActive && resv.IsInitiator == initiator && resv.WalletId == expected &&
			needsRemoteActionSignerRecovery(resv, includeResponders)
		if stillActive {
			resv.SetLocalWallet(signer)
		}
		resv.Mutex().Unlock()
	}
	return errors.Join(recoveryErrors...)
}

func needsRemoteActionSignerRecovery(resv *RemoteActionPerformReservation, includeResponders bool) bool {
	if resv.IsInitiator {
		return resv.Status > RS_CLOSED
	}
	if !includeResponders {
		return false
	}
	switch resv.Status {
	case RS_PERFORM_ACTION_STARTED, RS_PERFORM_ACTION_TX_BROADCASTED,
		RS_PERFORM_ACTION_TX_CONFIRMED, RS_PERFORM_ACTION_RUN_STARTED:
		return true
	default:
		return false
	}
}

func (p *Manager) findRemoteActionResponderWallet(expected common.WalletId) (common.Wallet, error) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	info := p.walletInfoMap[expected.Id]
	if expected.Id == 0 || info == nil || info.Wallet == nil {
		return nil, fmt.Errorf("persisted responder wallet %d is unavailable", expected.Id)
	}
	if uint64(expected.SubAccountId) >= uint64(max(info.Accounts, 1)) {
		return nil, fmt.Errorf("persisted responder wallet %d account %d is unavailable", expected.Id, expected.SubAccountId)
	}
	w := info.Wallet.Clone()
	w.SetSubAccount(expected.SubAccountId)
	if w.GetWalletId() != expected || w.GetPaymentPubKey() == nil {
		return nil, fmt.Errorf("persisted responder wallet %d account %d cannot sign", expected.Id, expected.SubAccountId)
	}
	return w, nil
}

func (p *Manager) findRemoteActionSigningWallet(resv *RemoteActionPerformReservation) (common.Wallet, error) {
	if resv == nil {
		return nil, errors.New("reservation is unavailable")
	}
	resv.Mutex().RLock()
	expected := resv.WalletId
	reqPubKey := append([]byte(nil), resv.ReqPubKey...)
	resv.Mutex().RUnlock()
	if expected.Id == 0 {
		return nil, errors.New("persisted wallet id is missing")
	}
	if len(reqPubKey) == 0 {
		return nil, errors.New("persisted request signer is missing")
	}

	type catalogWallet struct {
		wallet   common.Wallet
		accounts int
	}
	p.mutex.RLock()
	catalog := make(map[int64]catalogWallet, len(p.walletInfoMap))
	for id, info := range p.walletInfoMap {
		if info == nil || info.Wallet == nil {
			continue
		}
		accounts := info.Accounts
		if accounts < 1 {
			accounts = 1
		}
		catalog[id] = catalogWallet{wallet: info.Wallet.Clone(), accounts: accounts}
	}
	p.mutex.RUnlock()

	expectedRoot, ok := catalog[expected.Id]
	if !ok || expectedRoot.wallet == nil {
		return nil, fmt.Errorf("wallet %d is unavailable", expected.Id)
	}
	if uint64(expected.SubAccountId) >= uint64(expectedRoot.accounts) {
		return nil, fmt.Errorf("wallet %d account %d is unavailable", expected.Id, expected.SubAccountId)
	}
	expectedSigner := expectedRoot.wallet.Clone()
	expectedSigner.SetSubAccount(expected.SubAccountId)
	if expectedSigner.GetPaymentPubKey() == nil ||
		!bytes.Equal(expectedSigner.GetPaymentPubKey().SerializeCompressed(), reqPubKey) {
		return nil, fmt.Errorf("wallet %d account %d does not match request signer", expected.Id, expected.SubAccountId)
	}

	var matched common.Wallet
	for _, root := range catalog {
		for account := 0; account < root.accounts; account++ {
			candidate := root.wallet.Clone()
			candidate.SetSubAccount(uint32(account))
			pubKey := candidate.GetPaymentPubKey()
			if pubKey == nil || !bytes.Equal(pubKey.SerializeCompressed(), reqPubKey) {
				continue
			}
			if matched != nil {
				return nil, errors.New("request signer matches multiple wallet identities")
			}
			matched = candidate
		}
	}
	if matched == nil || matched.GetWalletId() != expected {
		return nil, fmt.Errorf("request signer does not resolve to wallet %d account %d", expected.Id, expected.SubAccountId)
	}
	return matched, nil
}

func localActionStoredChannelOwnedByReservation(channel *ChannelInDB, resv *LocalActionPerformData) bool {
	if channel == nil || resv == nil {
		return false
	}
	if len(resv.ReqPubKey) != 0 {
		return channel.LocalChanCfg.PaymentKey != nil && bytes.Equal(
			channel.LocalChanCfg.PaymentKey.SerializeCompressed(), resv.ReqPubKey)
	}
	return resv.WalletId == (common.WalletId{}) ||
		channel.LocalWalletId == 0 || channel.LocalWalletId == resv.WalletId.Id
}

func localActionChannelOwnedByReservation(channel *Channel, resv *LocalActionPerformData) bool {
	if channel == nil || resv == nil || channel.LocalWallet() == nil ||
		channel.LocalWallet().GetPaymentPubKey() == nil {
		return false
	}
	channelKey := channel.LocalWallet().GetPaymentPubKey().SerializeCompressed()
	if len(resv.ReqPubKey) != 0 {
		return bytes.Equal(channelKey, resv.ReqPubKey)
	}
	return resv.WalletId == (common.WalletId{}) ||
		channel.LocalWallet().GetWalletId() == resv.WalletId
}

func (p *Manager) loadPendingClosingChannel(channelID string, reservationID int64, walletID common.WalletId) (*Channel, bool, error) {
	if channelID == "" {
		return nil, false, fmt.Errorf("closing reservation has empty channel id")
	}
	var ref [32]byte
	stored, err := loadChannelWithRef(p.db, channelID, &ref)
	if err != nil {
		return nil, false, fmt.Errorf("load channel %s: %w", channelID, err)
	}
	if stored.ChannelId != channelID {
		return nil, false, fmt.Errorf("channel key %s contains channel %s", channelID, stored.ChannelId)
	}
	if stored.UpdateTime != 0 && stored.UpdateTime != reservationID {
		return nil, false, fmt.Errorf("channel %s closing generation %d does not match reservation %d",
			channelID, stored.UpdateTime, reservationID)
	}
	if walletID.Id != 0 && stored.LocalWalletId != 0 && stored.LocalWalletId != walletID.Id {
		return nil, false, fmt.Errorf("channel %s local wallet %d does not match reservation wallet %d",
			channelID, stored.LocalWalletId, walletID.Id)
	}
	if stored.Status == CS_CLOSED || stored.Status == CS_CLOSED_FORCELY {
		return nil, true, nil
	}
	if stored.Status != CS_ANCHOR_CONFIRMED &&
		(stored.Status < CS_CLOSING_STARTED || stored.Status > CS_CLOSE_FORCELY_SWEEP_CONFIRMED) {
		return nil, false, fmt.Errorf("channel %s status %d is not a restart-safe closing state", channelID, stored.Status)
	}
	channel := NewChannel(stored, p)
	channel.setRGBOwnerRef(ref)
	return channel, false, nil
}

func (p *Manager) loadPendingFundingChannel(channelID string, reservationID int64, walletID common.WalletId) (*Channel, error) {
	if channelID == "" {
		return nil, fmt.Errorf("funding reservation has empty channel id")
	}
	var ref [32]byte
	stored, err := loadChannelWithRef(p.db, channelID, &ref)
	if err != nil {
		return nil, fmt.Errorf("load channel %s: %w", channelID, err)
	}
	if !((stored.Status >= CS_FUNDING_BROADCASTED && stored.Status <= CS_ANCHOR_RECOVERABLE) ||
		stored.Status == CS_READY) {
		return nil, fmt.Errorf("channel %s status %d is not a restart-safe funding state", channelID, stored.Status)
	}
	if stored.ChannelId != channelID {
		return nil, fmt.Errorf("channel key %s contains channel %s", channelID, stored.ChannelId)
	}
	if stored.FundingTime != reservationID {
		return nil, fmt.Errorf("channel %s funding generation %d does not match reservation %d",
			channelID, stored.FundingTime, reservationID)
	}
	if stored.Status == CS_READY {
		if err := p.requireSTPReadyJournals(stored); err != nil {
			return nil, err
		}
	}
	if walletID.Id != 0 && stored.LocalWalletId != 0 && stored.LocalWalletId != walletID.Id {
		return nil, fmt.Errorf("channel %s local wallet %d does not match reservation wallet %d",
			channelID, stored.LocalWalletId, walletID.Id)
	}
	if stored.LocalWalletId != 0 {
		if p.FindWalletById(stored.LocalWalletId) == nil {
			return nil, fmt.Errorf("channel %s local wallet %d is unavailable", channelID, stored.LocalWalletId)
		}
	} else {
		probe := &Channel{ChannelInDB: *stored}
		if p.findWalletByChannelLocalKey(probe) == nil {
			return nil, fmt.Errorf("channel %s local wallet cannot be recovered from its payment key", channelID)
		}
	}
	channel := NewChannel(stored, p)
	channel.setRGBOwnerRef(ref)
	return channel, nil
}

func (p *Manager) SaveWalletReservation(resv Reservation) error {
	if resv == nil {
		return nil
	}
	return SaveReservation(p.db, resv)
}

func SaveReservation(db db.KVDB, resv Reservation) error {
	if resv == nil {
		return nil
	}
	buf, err := EncodeToBytes(resv.GetStructInDB())
	if err != nil {
		Log.Errorf("SaveReservation EncodeToBytes failed. %v", err)
		return err
	}
	key := GetResvKey(resv.GetType(), resv.GetId())
	err = db.Write([]byte(key), buf)
	if err != nil {
		Log.Errorf("SaveReservation failed. %v", err)
		return err
	}
	Log.Infof("SaveReservation %d succ. %s %x", resv.GetId(), resv.GetType(), resv.GetStatus())
	return nil
}

func LoadReservation(db db.KVDB, walletMgr *Manager, typ string, id int64) (Reservation, error) {
	key := GetResvKey(typ, id)
	value := newResvFromType(typ)
	if value == nil {
		return nil, fmt.Errorf("newResvFromType %s failed", typ)
	}
	buf, err := db.Read([]byte(key))
	if err != nil {
		return nil, err
	}
	err = DecodeFromBytes(buf, value.GetStructInDB())
	if err != nil {
		Log.Errorf("DecodeFromBytes %s failed. %v", key, err)
		return nil, err
	}
	if walletMgr != nil {
		err = value.InitLocalWallet(walletMgr)
		if err != nil {
			return nil, err
		}
	}
	return value, nil
}

func DeleteReservation(db db.KVDB, typ string, id int64) error {
	key := GetResvKey(typ, id)
	return db.Delete([]byte(key))
}

func GetUtxoKey(network, addr, utxo string) string {
	return GetDBKeyPrefix() + DB_KEY_UTXO + network + "-" + addr + "-" + utxo
}

func ParseUtxoKey(key string) (string, string, string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_UTXO
	if !strings.HasPrefix(key, prefix) {
		return "", "", "", fmt.Errorf("not a utxo key: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)
	parts := strings.Split(key, "-")
	if len(parts) != 3 {
		return "", "", "", fmt.Errorf("invalid format: %s", key)
	}
	return parts[0], parts[1], parts[2], nil
}

func saveUtxo(db db.KVDB, network, addr, utxo string, value *TxOutput_SatsNet) error {
	buf, err := EncodeToBytes(value)
	if err != nil {
		Log.Errorf("saveLockedUtxo EncodeToBytes failed. %v", err)
		return err
	}

	err = db.Write([]byte(GetUtxoKey(network, addr, utxo)), buf)
	if err != nil {
		Log.Errorf("saveLockedUtxo failed. %v", err)
		return err
	}
	Log.Infof("saveLockedUtxo succ. %s", utxo)
	return nil
}

func DeleteUtxo(db db.KVDB, network, addr, utxo string) error {
	return db.Delete([]byte(GetUtxoKey(network, addr, utxo)))
}

func DeleteAllUtxoInAddress(db db.KVDB, network, addr string) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_UTXO + network + "-" + addr)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	if err != nil {
		return err
	}
	return deleteAllLastLockTime(db, network)
}

func loadAllUtxoFromDB(db db.KVDB, network string) map[string]map[string]*TxOutput_SatsNet {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_UTXO + network)

	result := make(map[string]map[string]*TxOutput_SatsNet)
	db.BatchRead(prefix, false, func(k, v []byte) error {
		_, addr, utxo, err := ParseUtxoKey(string(k))
		if err != nil {
			Log.Errorf("ParseLockedUtxoKey failed. %v", err)
			return err
		}

		var value TxOutput_SatsNet
		err = DecodeFromBytes(v, &value)
		if err != nil {
			Log.Errorf("DecodeFromBytes %s failed. %v", string(k), err)
			return err
		}

		utxos, ok := result[addr]
		if !ok {
			utxos = make(map[string]*TxOutput_SatsNet)
			result[addr] = utxos
		}
		utxos[utxo] = &value
		return nil
	})

	return result
}

func GetContractRuntimeKey(url string) string {
	return GetDBKeyPrefix() + DB_KEY_TEMPLATE_CONTRACT + url
}

func ParseContractRuntimeKey(key string) (string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_TEMPLATE_CONTRACT
	if !strings.HasPrefix(key, prefix) {
		return "", fmt.Errorf("not a template contract key: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)

	strings.Split(key, "-")

	return key, nil
}

func saveContractRuntime(db db.KVDB, value ContractRuntime) error {
	buf := value.RuntimeContent()
	err := db.Write([]byte(GetContractRuntimeKey(value.URL())), buf)
	if err != nil {
		Log.Infof("saveTemplateContract failed. %v", err)
		return err
	}
	Log.Infof("saveTemplateContract succ. %s", value.GetContractName())
	return nil
}

func loadContractRuntime(stp ContractManager, url string) (ContractRuntime, error) {
	key := GetContractRuntimeKey(url)

	buf, err := stp.GetDB().Read([]byte(key))
	if err != nil {
		//Log.Errorf("Read %s failed. %v", key, err)
		return nil, err
	}
	c, err := ContractRuntimeUnMarsh(stp, ExtractContractType(url), (buf))
	if err != nil {
		Log.Errorf("ContractRuntimeUnMarsh %s failed. %v", key, err)
		return nil, err
	}

	return c, nil
}

func deleteContractRuntime(db db.KVDB, url string) error {
	return db.Delete([]byte(GetContractRuntimeKey(url)))
}

func deleteAllContractRuntime(db db.KVDB, channelId string) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TEMPLATE_CONTRACT + channelId)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	if err != nil {
		return err
	}
	return nil
}

func loadAllContractRuntimeFromDB(stp ContractManager, channelId string) map[string]ContractRuntime {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TEMPLATE_CONTRACT + channelId)

	result := make(map[string]ContractRuntime, 0)
	stp.GetDB().BatchRead(prefix, false, func(k, v []byte) error {
		ct := ExtractContractType(string(k))

		c, err := ContractRuntimeUnMarsh(stp, ct, (v))
		if err != nil {
			Log.Errorf("ContractJsonUnMarsh failed. %v", err)
			return nil
		}

		result[ct] = c
		return nil
	})

	return result
}

func GetSwapContractRunningDataKey(url string, id int) string {
	return fmt.Sprintf("%s%s-%d", GetDBKeyPrefix()+DB_KEY_TC_SWAP_RUNNINGDATA, url, id)
}

func ParseSwapContractRunningDataKey(key string) (string, int, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_TC_SWAP_RUNNINGDATA
	if !strings.HasPrefix(key, prefix) {
		return "", 0, fmt.Errorf("not a swap contract running data key: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)

	parts := strings.Split(key, "-")
	if len(parts) != 2 {
		return "", 0, fmt.Errorf("invalid key of swap contract running data: %s", key)
	}
	id, err := strconv.ParseInt(parts[1], 10, 32)
	if err != nil {
		return "", 0, err
	}

	return parts[0], int(id), nil
}

func saveSwapContractRunningData(db db.KVDB, url string, id int, value *SwapContractRunningData) error {
	buf, err := EncodeToBytes(value)
	if err != nil {
		Log.Errorf("saveSwapContractRunningData EncodeToBytes failed. %v", err)
		return err
	}
	err = db.Write([]byte(GetSwapContractRunningDataKey(url, id)), buf)
	if err != nil {
		Log.Infof("saveSwapContractRunningData failed. %v", err)
		return err
	}
	Log.Infof("saveSwapContractRunningData succ. %s %d", url, id)
	return nil
}

func loadSwapContractRunningData(db db.KVDB, url string, id int) (*SwapContractRunningData, error) {
	key := GetSwapContractRunningDataKey(url, id)

	buf, err := db.Read([]byte(key))
	if err != nil {
		//Log.Errorf("Read %s failed. %v", key, err)
		return nil, err
	}
	var value SwapContractRunningData
	err = DecodeFromBytes(buf, &value)
	if err != nil {
		Log.Errorf("DecodeFromBytes %s failed. %v", key, err)
		return nil, err
	}

	return &value, nil
}

func deleteSwapContractRunningData(db db.KVDB, url string, id int) error {
	return db.Delete([]byte(GetSwapContractRunningDataKey(url, id)))
}

func deleteAllSwapContractRunningData(db db.KVDB, url string) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_SWAP_RUNNINGDATA + url)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	if err != nil {
		return err
	}
	return nil
}

func loadAllSwapContractRunningDataFromDB(db db.KVDB, channelId string) map[int]*SwapContractRunningData {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_SWAP_RUNNINGDATA + channelId)

	result := make(map[int]*SwapContractRunningData, 0)
	db.BatchRead(prefix, false, func(k, v []byte) error {
		_, id, err := ParseSwapContractRunningDataKey(string(k))
		if err != nil {
			return nil
		}

		var value SwapContractRunningData
		err = DecodeFromBytes(v, &value)
		if err != nil {
			Log.Errorf("DecodeFromBytes %s failed. %v", string(k), err)
			return nil
		}

		result[id] = &value
		return nil
	})

	return result
}

func GetLiquidityDataKey(url string, id int) string {
	return fmt.Sprintf("%s%s-%d", GetDBKeyPrefix()+DB_KEY_TC_LIQ_DATA, url, id)
}

func ParseLiquidityDataKey(key string) (string, int, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_TC_LIQ_DATA
	if !strings.HasPrefix(key, prefix) {
		return "", 0, fmt.Errorf("not a swap contract stake key: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)

	parts := strings.Split(key, "-")
	if len(parts) != 2 {
		return "", 0, fmt.Errorf("invalid key of swap contract stake data: %s", key)
	}
	id, err := strconv.ParseInt(parts[1], 10, 32)
	if err != nil {
		return "", 0, err
	}

	return parts[0], int(id), nil
}

func saveLiquidityData(db db.KVDB, url string, value *LiquidityData) error {
	buf, err := EncodeToBytes(value)
	if err != nil {
		Log.Errorf("saveLiquidityData EncodeToBytes failed. %v", err)
		return err
	}
	// 0 表示当前池子的流动性提供者数据
	err = db.Write([]byte(GetLiquidityDataKey(url, 0)), buf)
	if err != nil {
		Log.Infof("saveLiquidityData failed. %v", err)
		return err
	}
	if value.Height%5000 == 0 {
		// 作为历史记录
		err = db.Write([]byte(GetLiquidityDataKey(url, value.Height/5000)), buf)
		if err != nil {
			Log.Infof("saveLiquidityData failed. %v", err)
			return err
		}
	}
	Log.Debugf("saveLiquidityData succ. %s", url)
	return nil
}

func loadLiquidityData(db db.KVDB, url string) (*LiquidityData, error) {
	key := GetLiquidityDataKey(url, 0)

	buf, err := db.Read([]byte(key))
	if err != nil {
		//Log.Errorf("Read %s failed. %v", key, err)
		return nil, err
	}
	var value LiquidityData
	err = DecodeFromBytes(buf, &value)
	if err != nil {
		Log.Errorf("DecodeFromBytes %s failed. %v", key, err)
		return nil, err
	}

	return &value, nil
}

func deleteLiquidityData(db db.KVDB, url string, id int) error {
	return db.Delete([]byte(GetLiquidityDataKey(url, id)))
}

func deleteAllLiquidityData(db db.KVDB, url string) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_LIQ_DATA + url)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	if err != nil {
		return err
	}
	return nil
}

func loadAllLiquidityDataFromDB(db db.KVDB, channelAddr string) map[int]*LiquidityData {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_LIQ_DATA + channelAddr)

	result := make(map[int]*LiquidityData, 0)
	db.BatchRead(prefix, false, func(k, v []byte) error {
		_, id, err := ParseLiquidityDataKey(string(k))
		if err != nil {
			return nil
		}

		var value LiquidityData
		err = DecodeFromBytes(v, &value)
		if err != nil {
			Log.Errorf("DecodeFromBytes %s failed. %v", string(k), err)
			return nil
		}

		result[id] = &value
		return nil
	})

	return result
}

func GetContractInvokeHistoryKey(url, key string) string {
	return GetDBKeyPrefix() + DB_KEY_TC_INVOKE_HISTORY + url + "-" + key
}

func ParseContractInvokeHistoryKey(key string) (string, string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_TC_INVOKE_HISTORY
	if !strings.HasPrefix(key, prefix) {
		return "", "", fmt.Errorf("not a template contract invoke key: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)
	parts := strings.Split(key, "-")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid format: %s", key)
	}
	return parts[0], parts[1], nil
}

func GetContractInvokeHistoryKey2(url, inutxo string) string {
	return GetDBKeyPrefix() + DB_KEY_TC_INVOKE_ITEM + url + "-" + inutxo
}

func SaveContractInvokeHistoryItem(db db.KVDB, url string, value InvokeHistoryItem) error {
	buf, err := EncodeToBytes(value)
	if err != nil {
		Log.Errorf("saveContractInvokeHistoryItem EncodeToBytes failed. %v", err)
		return err
	}
	batch := db.NewWriteBatch()
	if batch == nil {
		return fmt.Errorf("create contract invoke history batch")
	}
	defer batch.Close()
	if err := batch.Put([]byte(GetContractInvokeHistoryKey(url, value.GetKey())), buf); err != nil {
		return err
	}
	if err := batch.Put([]byte(GetContractInvokeHistoryKey2(url, value.GetInvokeUtxo())),
		[]byte(value.GetKey())); err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}

	Log.Infof("saveContractInvokeHistoryItem succ. %s", value.GetKey())
	return nil
}

func loadContractInvokeHistoryItem(db db.KVDB, url, inkey string) (InvokeHistoryItem, error) {
	key := GetContractInvokeHistoryKey(url, inkey)

	buf, err := db.Read([]byte(key))
	if err != nil {
		Log.Errorf("Read %s failed. %v", key, err)
		return nil, err
	}
	item := NewInvokeHistoryItem(ExtractContractType(url))
	if item == nil {
		Log.Errorf("NewInvokeHistoryItem %s failed", url)
		return nil, err
	}
	err = DecodeFromBytes(buf, item)
	if err != nil {
		Log.Errorf("DecodeFromBytes %s failed. %v", key, err)
		return nil, err
	}

	return item, nil
}

func loadContractInvokeHistoryItemByInUtxo(db db.KVDB, url, inUtxo string) (InvokeHistoryItem, error) {
	key := GetContractInvokeHistoryKey2(url, inUtxo)
	buf, err := db.Read([]byte(key))
	if err != nil {
		Log.Errorf("Read %s failed. %v", key, err)
		return nil, err
	}
	return loadContractInvokeHistoryItem(db, url, string(buf))
}

func deleteContractInvokeHistoryItem(db db.KVDB, url string, value InvokeHistoryItem) error {
	batch := db.NewWriteBatch()
	if batch == nil {
		return fmt.Errorf("create contract invoke history delete batch")
	}
	defer batch.Close()
	if err := batch.Delete([]byte(GetContractInvokeHistoryKey(url, value.GetKey()))); err != nil {
		return err
	}
	if err := batch.Delete([]byte(GetContractInvokeHistoryKey2(url, value.GetInvokeUtxo()))); err != nil {
		return err
	}
	return batch.Flush()
}

func DeleteContractInvokeHistory(db db.KVDB, url string) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_INVOKE_HISTORY + url)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	if err != nil {
		return err
	}
	prefix2 := []byte(GetDBKeyPrefix() + DB_KEY_TC_INVOKE_ITEM + url)
	_, err = DeleteAllKeysWithPrefix(db, prefix2)
	if err != nil {
		return err
	}
	return nil
}

func LoadContractInvokeHistory(db db.KVDB, url string, excludingDone, reverse bool) map[string]InvokeHistoryItem {
	return loadInvokeHistory(db, url, excludingDone, reverse, -1)
}

func loadInvokeHistory(db db.KVDB, url string, excludingDone, reverse bool, l1Cursor int) map[string]InvokeHistoryItem {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_INVOKE_HISTORY + url)

	ty := ExtractContractType(url)
	result := make(map[string]InvokeHistoryItem, 0)
	upgradedItems := make([]InvokeHistoryItem, 0)
	db.BatchRead(prefix, reverse, func(k, v []byte) error {
		_, inkey, err := ParseContractInvokeHistoryKey(string(k))
		if err != nil {
			Log.Errorf("ParseContractInvokeHistoryKey failed. %v", err)
			return nil
		}

		item := NewInvokeHistoryItem(ty)
		err = DecodeFromBytes(v, item)
		if err != nil {
			// try old version
			item = NewInvokeHistoryItem_old(ty)
			err = DecodeFromBytes(v, item)
			if err != nil {
				Log.Errorf("DecodeFromBytes %s failed. %v", string(k), err)
				return nil
			}
			item = item.ToNewVersion()
			upgradedItems = append(upgradedItems, item)
		}

		if excludingDone && item.Finished() && item.GetInvokeUtxoId() != REORG_UTXOID &&
			(l1Cursor < 0 || item.FromSatsNet() || item.GetHeight() <= l1Cursor) {
			return nil
		}

		result[inkey] = item
		return nil
	})

	if len(upgradedItems) != 0 {
		for _, item := range upgradedItems {
			SaveContractInvokeHistoryItem(db, url, item)
		}
	}

	return result
}

func findContractInvokeItem(db db.KVDB, url string, target string) *InvokeItem {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_INVOKE_HISTORY + url)

	ty := ExtractContractType(url)

	var result *InvokeItem
	db.BatchRead(prefix, false, func(k, v []byte) error {
		_, _, err := ParseContractInvokeHistoryKey(string(k))
		if err != nil {
			Log.Errorf("ParseContractInvokeHistoryKey failed. %v", err)
			return nil
		}

		item := NewInvokeHistoryItem(ty)
		err = DecodeFromBytes(v, item)
		if err != nil {
			return nil
		}
		i, ok := item.(*InvokeItem)
		if ok {
			if strings.Contains(i.InUtxo, target) || i.OutTxId == target || i.GetKey() == target {
				result = i
				return fmt.Errorf("found it")
			}
		}

		return nil
	})

	return result
}

// 从这个高度开始的交易都加载： TODO 需要优化下以高度有序，就不需要全部遍历
func loadContractInvokeHistoryFromHeight(db db.KVDB, url string, excludingDone bool,
	height int, bSatsNet bool) map[string]InvokeHistoryItem {
	items, err := readInvokeHistoryFrom(db, url, excludingDone, height, bSatsNet)
	if err != nil {
		Log.Errorf("read contract history %s: %v", url, err)
	}
	return items
}

func readInvokeHistoryFrom(db db.KVDB, url string, excludingDone bool,
	height int, bSatsNet bool) (map[string]InvokeHistoryItem, error) {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_INVOKE_HISTORY + url + "-")

	ty := ExtractContractType(url)
	result := make(map[string]InvokeHistoryItem, 0)
	upgradedItems := make([]InvokeHistoryItem, 0)
	var decodeErr error
	err := db.BatchRead(prefix, false, func(k, v []byte) error {
		item := NewInvokeHistoryItem(ty)
		err := DecodeFromBytes(v, item)
		if err != nil {
			// try old version
			item = NewInvokeHistoryItem_old(ty)
			err = DecodeFromBytes(v, item)
			if err != nil {
				if decodeErr == nil {
					decodeErr = fmt.Errorf("decode invoke %s: %w", k, err)
				}
				return nil
			}
			item = item.ToNewVersion()
			upgradedItems = append(upgradedItems, item)
		}

		if excludingDone && (item.Finished() && item.GetInvokeUtxoId() != REORG_UTXOID) {
			return nil
		}
		if item.FromSatsNet() != bSatsNet {
			return nil
		}
		if item.GetHeight() < height {
			return nil
		}

		result[item.GetInvokeUtxo()] = item
		return nil
	})

	if err != nil {
		return result, err
	}
	for _, item := range upgradedItems {
		if err := SaveContractInvokeHistoryItem(db, url, item); err != nil {
			return result, err
		}
	}

	return result, decodeErr
}

func loadContractInvokeHistoryWithRange(db db.KVDB, url string, start, limit int) map[string]InvokeHistoryItem {
	prefix := []byte(fmt.Sprintf("%s%s%s-", GetDBKeyPrefix(), DB_KEY_TC_INVOKE_HISTORY, url))
	seek := []byte(fmt.Sprintf("%s%s%s-%s", GetDBKeyPrefix(), DB_KEY_TC_INVOKE_HISTORY, url, GetKeyFromId(int64(start))))

	ty := ExtractContractType(url)
	result := make(map[string]InvokeHistoryItem, 0)

	db.BatchReadV2(prefix, seek, false, func(k, v []byte) error {
		_, inkey, err := ParseContractInvokeHistoryKey(string(k))
		if err != nil {
			Log.Errorf("ParseContractInvokeHistoryKey failed. %v", err)
			return err
		}

		item := NewInvokeHistoryItem(ty)
		err = DecodeFromBytes(v, item)
		if err != nil {
			Log.Errorf("DecodeFromBytes %s failed. %v", string(k), err)
			return err
		}

		result[inkey] = item
		if len(result) == limit {
			return fmt.Errorf("reach limit")
		}
		return nil
	})

	return result
}

func GetContractInvokeHistoryBackupKey(url, txId string) string {
	return GetDBKeyPrefix() + DB_KEY_TC_INVOKE_HISTORY_BACKUP + url + "-" + txId
}

// 将该记录从invoke history中删除，备份到backup history中
func backupContractInvokeHistoryItem(db db.KVDB, url string, value InvokeHistoryItem) error {
	key := GetContractInvokeHistoryBackupKey(url, value.GetKey())
	buf, err := EncodeToBytes(value)
	if err != nil {
		Log.Errorf("backupContractInvokeHistoryItem EncodeToBytes failed. %v", err)
		return err
	}
	batch := db.NewWriteBatch()
	if batch == nil {
		return fmt.Errorf("create contract invoke history backup batch")
	}
	defer batch.Close()
	// Write the recoverable backup in the same transaction as deleting both
	// forward and reverse history keys.
	if err := batch.Put([]byte(key), buf); err != nil {
		return err
	}
	if err := batch.Delete([]byte(GetContractInvokeHistoryKey(url, value.GetKey()))); err != nil {
		return err
	}
	if err := batch.Delete([]byte(GetContractInvokeHistoryKey2(url, value.GetInvokeUtxo()))); err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	Log.Infof("backupContractInvokeHistoryItem succ. %s", value.GetKey())
	return nil
}

func GetContractInvokeResultKey(url, txId string) string {
	return GetDBKeyPrefix() + DB_KEY_TC_INVOKE_RESULT + url + "-" + txId
}

func ParseContractInvokeResultKey(key string) (string, string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_TC_INVOKE_RESULT
	if !strings.HasPrefix(key, prefix) {
		return "", "", fmt.Errorf("not a template contract invoke result key: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)
	parts := strings.Split(key, "-")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid format: %s", key)
	}
	return parts[0], parts[1], nil
}

func saveContractInvokeResult(db db.KVDB, url string, txId, reason string) error {
	key := GetContractInvokeResultKey(url, txId)
	err := db.Write([]byte(key), []byte(reason))
	if err != nil {
		Log.Errorf("saveContractInvokeResult failed. %v", err)
		return err
	}
	Log.Infof("saveContractInvokeResult succ. %s", key)
	return nil
}

func loadContractInvokeResult(db db.KVDB, url, txId string) (string, bool) {
	buf, err := db.Read([]byte(GetContractInvokeResultKey(url, txId)))
	if err != nil || len(buf) == 0 {
		return "", false
	}
	return string(buf), true
}

func deleteContractInvokeResult(db db.KVDB, url, txId string) error {
	return db.Delete([]byte(GetContractInvokeResultKey(url, txId)))
}

func deleteContractAllInvokeResult(db db.KVDB, url string) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_INVOKE_RESULT + url)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	if err != nil {
		return err
	}
	return nil
}

func loadContractAllInvokeResult(db db.KVDB, url string) map[string]string {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_INVOKE_RESULT + url)

	result := make(map[string]string, 0)
	db.BatchRead(prefix, false, func(k, v []byte) error {
		_, txId, err := ParseContractInvokeResultKey(string(k))
		if err != nil {
			Log.Errorf("ParseContractInvokeResultKey failed. %v", err)
			return nil
		}

		result[txId] = string(v)
		return nil
	})

	return result
}

func GetContractInvokerStatusKey(url, address string) string {
	return GetDBKeyPrefix() + DB_KEY_TC_INVOKER_STATUS + url + "-" + address
}

func ParseContractInvokerStatusKey(key string) (string, string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_TC_INVOKER_STATUS
	if !strings.HasPrefix(key, prefix) {
		return "", "", fmt.Errorf("not a user template contract invoke status key: %s", key)
	}
	key = strings.TrimPrefix(key, prefix)
	parts := strings.Split(key, "-")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid format: %s", key)
	}
	return parts[0], parts[1], nil
}

func saveContractInvokerStatus(db db.KVDB, url string, value InvokerStatus) error {
	buf, err := EncodeToBytes(value)
	if err != nil {
		Log.Errorf("saveContractInvokerStatus EncodeToBytes failed. %v", err)
		return err
	}
	err = db.Write([]byte(GetContractInvokerStatusKey(url, value.GetKey())), buf)
	if err != nil {
		Log.Errorf("saveContractInvokerStatus failed. %v", err)
		return err
	}
	Log.Debugf("saveContractInvokerStatus succ. %s", value.GetKey())
	return nil
}

func SaveContractInvokerStatus(db db.KVDB, url string, value InvokerStatus) error {
	return saveContractInvokerStatus(db, url, value)
}

func loadContractInvokerStatus(db db.KVDB, url, address string) (InvokerStatus, error) {
	key := GetContractInvokerStatusKey(url, address)

	buf, err := db.Read([]byte(key))
	if err != nil {
		if err != indexer.ErrKeyNotFound {
			Log.Errorf("Read %s failed. %v", key, err)
		}
		return nil, err
	}

	status := NewInvokerStatus(ExtractContractType(url))
	if status == nil {
		Log.Errorf("NewInvokeStatus %s failed", url)
		return nil, err
	}
	err = DecodeFromBytes(buf, status)
	if err != nil {
		Log.Errorf("DecodeFromBytes %s failed. %v", key, err)
		return nil, err
	}

	return status, nil
}

func deleteContractInvokerStatus(db db.KVDB, url, address string) error {
	return db.Delete([]byte(GetContractInvokerStatusKey(url, address)))
}

func DeleteAllContractInvokerStatus(db db.KVDB, url string) error {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_INVOKER_STATUS + url)
	_, err := DeleteAllKeysWithPrefix(db, prefix)
	if err != nil {
		return err
	}
	return nil
}

func loadAllContractInvokerStatus(db db.KVDB, url string) map[string]InvokerStatus {
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_TC_INVOKER_STATUS + url)

	ct := ExtractContractType(url)
	result := make(map[string]InvokerStatus, 0)
	//upgradedItems := make([]InvokeHistoryItem, 0)
	db.BatchRead(prefix, false, func(k, v []byte) error {
		_, inkey, err := ParseContractInvokerStatusKey(string(k))
		if err != nil {
			Log.Errorf("ParseUserContractInvokeStatusKey failed. %v", err)
			return nil
		}

		item := NewInvokerStatus(ct)
		if item == nil {
			Log.Errorf("NewInvokeStatus %s failed", url)
			return nil
		}
		err = DecodeFromBytes(v, item)
		if err != nil {
			Log.Errorf("DecodeFromBytes %s failed. %v", string(k), err)
			return nil
		}

		result[inkey] = item
		return nil
	})

	// if len(upgradedItems) != 0 {
	// 	for _, item := range upgradedItems {
	// 		saveContractInvokeHistoryItem(db, url, item)
	// 	}
	// }

	return result
}

func DeleteContractRelatedDataFromDB(db db.KVDB, url string) {
	// 如果是无效的url，直接返回
	if IsValidContractURL(url) {
		// contract 本身由resv保存，需要去删除resv本身
		DeleteContractInvokeHistory(db, url)
		deleteContractAllInvokeResult(db, url)
		DeleteAllContractInvokerStatus(db, url)
		Log.Infof("contract %s related data deleted", url)
	}
}
