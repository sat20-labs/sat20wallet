package wallet

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

type WalletCatalogAccount struct {
	Index     uint32 `json:"index"`
	Name      string `json:"name"`
	DID       string `json:"did,omitempty"`
	Address   string `json:"address,omitempty"`
	PubKey    string `json:"pub_key,omitempty"`
	AccountID string `json:"account_id,omitempty"`
	SPEnabled bool   `json:"sp_enabled"`
}

type WalletCatalogEntry struct {
	ID          int64                  `json:"id"`
	Name        string                 `json:"name"`
	Fingerprint string                 `json:"fingerprint,omitempty"`
	Accounts    []WalletCatalogAccount `json:"accounts"`
}

// WalletCatalogSnapshot keeps the catalog and its selected identity in one
// read of the Manager. Clients need no separately persisted wallet view.
type WalletCatalogSnapshot struct {
	Wallets             []WalletCatalogEntry
	CurrentWalletID     int64
	CurrentAccountIndex uint32
	RootAccountID       string
}

func (p *Manager) GetWalletCatalogSnapshot() (WalletCatalogSnapshot, error) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	result := WalletCatalogSnapshot{Wallets: p.walletCatalogLocked(),
		CurrentWalletID: p.status.CurrentWallet, CurrentAccountIndex: p.status.CurrentAccount}
	var root *WalletInfo
	var err error
	if p.accountProfile == nil {
		if first := p.firstWalletLocked(); first != nil && first.Type == WALLET_TYPE_PRIVKEY {
			return result, nil
		}
		root, err = p.accountManagementCandidateRootLocked()
	} else {
		root, err = p.accountManagementRootWalletLocked()
	}
	if err != nil {
		if p.wallet != nil {
			return result, err
		}
		return result, nil
	}
	if root != nil && root.Wallet != nil {
		result.RootAccountID, err = dkvsAccountID(cloneWalletAtAccountZero(root.Wallet))
	}
	return result, err
}

func defaultWalletName(position int) string {
	return fmt.Sprintf("Wallet %d", position+1)
}

func defaultAccountName(index uint32) string {
	return fmt.Sprintf("Account %d", index+1)
}

func normalizeWalletInfoMetadata(info *WalletInfo, position int) bool {
	if info == nil {
		return false
	}
	changed := false
	if info.Accounts < 1 {
		info.Accounts = 1
		changed = true
	}
	if strings.TrimSpace(info.Name) == "" {
		info.Name = defaultWalletName(position)
		changed = true
	}
	if info.AccountNames == nil {
		info.AccountNames = make(map[uint32]string)
		changed = true
	}
	if info.AccountDIDs == nil {
		info.AccountDIDs = make(map[uint32]string)
		changed = true
	}
	for index := uint32(0); index < uint32(info.Accounts); index++ {
		if strings.TrimSpace(info.AccountNames[index]) == "" {
			info.AccountNames[index] = defaultAccountName(index)
			changed = true
		}
	}
	return changed
}

func walletFingerprint(value common.Wallet) string {
	if value == nil || value.GetNodePubKey() == nil {
		return ""
	}
	hash := sha256.Sum256(value.GetNodePubKey().SerializeCompressed())
	return fmt.Sprintf("%x", hash[:])
}

func (p *Manager) canonicalWalletInfosLocked() []*WalletInfo {
	ids := make([]int64, 0, len(p.walletInfoMap))
	for id := range p.walletInfoMap {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	result := make([]*WalletInfo, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		info := p.walletInfoMap[id]
		if info == nil {
			continue
		}
		fingerprint := walletFingerprint(info.Wallet)
		if fingerprint != "" {
			if _, ok := seen[fingerprint]; ok {
				continue
			}
			seen[fingerprint] = struct{}{}
		}
		result = append(result, info)
	}
	return result
}

func (p *Manager) normalizeWalletCatalogLocked() error {
	ids := make([]int64, 0, len(p.walletInfoMap))
	for id := range p.walletInfoMap {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for position, id := range ids {
		info := p.walletInfoMap[id]
		if normalizeWalletInfoMetadata(info, position) {
			if err := saveWallet(p.db, &info.WalletInDB); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Manager) GetWalletCatalog() []WalletCatalogEntry {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.walletCatalogLocked()
}

func (p *Manager) walletCatalogLocked() []WalletCatalogEntry {
	ids := make([]int64, 0, len(p.walletInfoMap))
	for id := range p.walletInfoMap {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	result := make([]WalletCatalogEntry, 0, len(ids))
	for position, id := range ids {
		info := p.walletInfoMap[id]
		if info == nil {
			continue
		}
		name := strings.TrimSpace(info.Name)
		if name == "" {
			name = defaultWalletName(position)
		}
		entry := WalletCatalogEntry{
			ID:          id,
			Name:        name,
			Fingerprint: walletFingerprint(info.Wallet),
			Accounts:    make([]WalletCatalogAccount, 0, info.Accounts),
		}
		for index := uint32(0); index < uint32(info.Accounts); index++ {
			account := WalletCatalogAccount{
				Index:     index,
				Name:      strings.TrimSpace(info.AccountNames[index]),
				DID:       strings.TrimSpace(info.AccountDIDs[index]),
				SPEnabled: info.SPEnabled[index],
			}
			if account.Name == "" {
				account.Name = defaultAccountName(index)
			}
			if info.Wallet != nil {
				account.Address = info.Wallet.GetAddressByIndex(index)
				if pubKey := info.Wallet.GetPubKeyByIndex(index); pubKey != nil {
					compressed := pubKey.SerializeCompressed()
					account.PubKey = fmt.Sprintf("%x", compressed)
					if accountID, err := dkvsindexer.CanonicalAccountID(compressed); err == nil {
						account.AccountID = accountID
					}
				}
			}
			entry.Accounts = append(entry.Accounts, account)
		}
		result = append(result, entry)
	}
	return result
}

// Validate the candidate without mutating the live catalog or its database.
func (p *Manager) validateWalletCatalogChangeLocked(candidate *WalletInfo) error {
	if err := p.requireAccountManagedWriteLocked(); err != nil {
		return err
	}
	infos := p.canonicalWalletInfosLocked()
	found := false
	for index, info := range infos {
		if info.Id == candidate.Id {
			infos[index], found = candidate, true
		}
	}
	if !found {
		infos = append(infos, candidate)
	}
	if len(infos) > account.MaxManagedStateItems {
		return fmt.Errorf("wallet catalog exceeds recovery limit")
	}
	names := make(map[string]struct{}, len(infos))
	for _, info := range infos {
		if info.Type == WALLET_TYPE_PRIVKEY && info.Accounts != 1 {
			return fmt.Errorf("private wallet has only account zero")
		}
		name := strings.Join(strings.Fields(info.Name), " ")
		if name == "" || len(name) > account.MaxManagedStateString ||
			info.Accounts < 1 || info.Accounts > account.MaxManagedStateItems {
			return fmt.Errorf("wallet metadata exceeds recovery limit")
		}
		if _, duplicate := names[name]; duplicate {
			return fmt.Errorf("duplicate wallet name")
		}
		names[name] = struct{}{}
		for index := uint32(0); index < uint32(info.Accounts); index++ {
			if len(info.AccountNames[index]) > account.MaxManagedStateString ||
				len(info.AccountDIDs[index]) > account.MaxManagedStateString {
				return fmt.Errorf("account metadata exceeds recovery limit")
			}
		}
	}
	if p.accountProfile != nil && p.accountPassword != "" {
		return p.validateWalletRecoverySizeLocked(infos)
	}
	return nil
}

// WalletInfo carries only process-local evidence about unchanged, decrypted
// credentials: their canonical size and a tag keyed by the open account.
// WalletInDB, backup contents and password KDF are unchanged.
type walletCatalogMaterial struct {
	tag  [sha256.Size]byte
	kind account.WalletType
	size int
}

func (p *Manager) walletCatalogCredentialTagLocked(info *WalletInfo) (tag [sha256.Size]byte) {
	mac := hmac.New(sha256.New, p.accountSecret)
	mac.Write([]byte("sat20/wallet/verified-catalog-material/v1"))
	mac.Write([]byte(p.accountPassword))
	var kind [8]byte
	binary.LittleEndian.PutUint64(kind[:], uint64(info.Type))
	mac.Write(kind[:])
	salt, encrypted := sha256.Sum256(info.Salt), sha256.Sum256(info.Mnemonic)
	mac.Write(salt[:])
	mac.Write(encrypted[:])
	mac.Sum(tag[:0])
	return tag
}

func (p *Manager) verifyWalletCatalogMaterialLocked(info *WalletInfo, secret []byte,
	tag [sha256.Size]byte) (walletCatalogMaterial, error) {
	kind, material, err := accountRecordMaterial(info.Type, secret)
	if err != nil {
		return walletCatalogMaterial{}, err
	}
	defer zeroBytes(material)
	size, err := account.ManagedMaterialSize(kind, material)
	if err != nil {
		return walletCatalogMaterial{}, err
	}
	proof := walletCatalogMaterial{tag: tag, kind: kind, size: size}
	info.catalogMaterial = proof
	return proof, nil
}

// Cold unlock has already authenticated the same encrypted row, so record
// its size evidence before the unlock operation wipes the temporary plaintext.
func (p *Manager) rememberWalletCatalogMaterialLocked(info *WalletInfo, decrypted []byte) {
	if len(p.accountSecret) == 32 && p.accountPassword != "" {
		_, _ = p.verifyWalletCatalogMaterialLocked(info, decrypted, p.walletCatalogCredentialTagLocked(info))
	}
}

func (p *Manager) walletCatalogMaterialLocked(info *WalletInfo) (walletCatalogMaterial, error) {
	if info == nil || info.Wallet == nil {
		return walletCatalogMaterial{}, fmt.Errorf("unlocked wallet is required")
	}
	tag := p.walletCatalogCredentialTagLocked(info)
	if proof := info.catalogMaterial; proof.size != 0 && hmac.Equal(proof.tag[:], tag[:]) {
		return proof, nil
	}
	secret, err := p.decryptWalletSecretBytes(&info.WalletInDB, p.accountPassword)
	if err != nil {
		return walletCatalogMaterial{}, err
	}
	defer zeroBytes(secret)
	return p.verifyWalletCatalogMaterialLocked(info, secret, tag)
}

func managedWalletCatalogMetadata(info *WalletInfo, kind account.WalletType) account.ManagedWallet {
	item := account.ManagedWallet{
		Fingerprint: walletFingerprint(info.Wallet), Name: info.Name, Type: kind,
		AccountCount: uint32(info.Accounts), SubAccounts: make([]account.SubAccount, 0, info.Accounts),
	}
	for index := uint32(0); index < item.AccountCount; index++ {
		item.SubAccounts = append(item.SubAccounts, account.SubAccount{
			Index: index, Name: info.AccountNames[index], DID: info.AccountDIDs[index],
		})
		if info.SPEnabled[index] {
			item.SPEnabled = append(item.SPEnabled, index)
		}
	}
	return item
}

func (p *Manager) validateWalletRecoverySizeLocked(infos []*WalletInfo) error {
	// Retain confirmed tombstones from the wallet module's durable value.
	var previous account.ManagedState
	value, err := p.readAccountLocal(p.accountProfile.AccountID, "wallets", AccountManagedDataGlobalScope)
	if err != nil {
		return err
	}
	if value != nil && len(value.Value) != 0 {
		previous, err = account.OpenManagedState(p.accountSecret, p.accountProfile.AccountID, value.Value)
		if err != nil {
			return err
		}
		defer func() {
			for _, wallet := range previous.Wallets {
				zeroBytes(wallet.Secret)
			}
		}()
	}
	retainTombstones := func(state *account.ManagedState) {
		for _, wallet := range previous.Wallets {
			if findManagedWallet(state, wallet.Fingerprint) == nil {
				state.Wallets = append(state.Wallets, account.ManagedWallet{Fingerprint: wallet.Fingerprint, Deleted: true})
			}
		}
	}

	if len(p.accountSecret) == 32 {
		state := account.ManagedState{
			Version: account.ManagedStateVersion, RootFingerprint: p.accountProfile.RootFingerprint,
			Wallets: make([]account.ManagedWallet, 0, len(infos)+len(previous.Wallets)),
		}
		sizes := make(map[string]int, len(infos))
		for _, info := range infos {
			proof, err := p.walletCatalogMaterialLocked(info)
			if err != nil {
				return err
			}
			item := managedWalletCatalogMetadata(info, proof.kind)
			state.Wallets = append(state.Wallets, item)
			sizes[item.Fingerprint] = proof.size
		}
		retainTombstones(&state)
		fits, err := account.ManagedStateMetadataFits(state, sizes)
		if err != nil || fits {
			return err
		}
	}

	// Near the envelope limit, only the actual canonical compression can
	// decide. Keep the existing path and error rather than rejecting a bound.
	state, err := p.buildInitialManagedStateFromInfosLocked(p.accountPassword, p.accountProfile.RootFingerprint, infos)
	if err != nil {
		return err
	}
	defer func() {
		for _, wallet := range state.Wallets {
			zeroBytes(wallet.Secret)
		}
	}()
	retainTombstones(&state)
	return account.ValidateManagedState(state)
}

func (p *Manager) UpdateWalletName(id int64, name string) (opErr error) {
	opLogID := p.beginWalletLog("wallet", "rename_wallet", "Rename wallet", map[string]string{"name": name})
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return fmt.Errorf("wallet name is required")
	}
	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	p.mutex.Lock()
	defer p.mutex.Unlock()
	info := p.walletInfoMap[id]
	if info == nil {
		return fmt.Errorf("can't find wallet %d", id)
	}
	if strings.TrimSpace(info.Name) == name {
		return nil
	}
	candidate := cloneWalletInfoForAccountSync(info)
	candidate.Name = name
	if err := p.validateWalletCatalogChangeLocked(candidate); err != nil {
		return err
	}
	return p.commitWalletCatalogMutationLocked(candidate, nil, accountManagementMutation{
		Type: accountMutationWalletName, Fingerprint: walletFingerprint(info.Wallet),
		WalletID: id, Name: name,
	})
}

func (p *Manager) EnsureAccount(id int64, index uint32, name, did string) (opErr error) {
	opLogID := p.beginWalletLog("account", "create_account", "Create wallet account")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	if index >= account.MaxManagedStateItems {
		return fmt.Errorf("account index exceeds recovery limit")
	}
	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	p.mutex.Lock()
	defer p.mutex.Unlock()
	info := p.walletInfoMap[id]
	if info == nil {
		return fmt.Errorf("can't find wallet %d", id)
	}
	info = cloneWalletInfoForAccountSync(info)
	changed := normalizeWalletInfoMetadata(info, 0)
	if info.Accounts <= int(index) {
		info.Accounts = int(index) + 1
		changed = true
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = defaultAccountName(index)
	}
	did = strings.TrimSpace(did)
	if info.AccountNames[index] != name || info.AccountDIDs[index] != did {
		info.AccountNames[index] = name
		info.AccountDIDs[index] = did
		changed = true
	}
	if !changed {
		return nil
	}
	if err := p.validateWalletCatalogChangeLocked(info); err != nil {
		return err
	}
	return p.commitWalletCatalogMutationLocked(info, nil, accountManagementMutation{
		Type: accountMutationEnsureAccount, Fingerprint: walletFingerprint(info.Wallet),
		WalletID: id, Account: index, Name: name, DID: did,
	})
}

func (p *Manager) UpdateAccountMetadata(id int64, index uint32, name, did string) (opErr error) {
	opLogID := p.beginWalletLog("account", "update_account", "Update wallet account")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	p.mutex.Lock()
	defer p.mutex.Unlock()
	info := p.walletInfoMap[id]
	if info == nil {
		return fmt.Errorf("can't find wallet %d", id)
	}
	if uint64(index) >= uint64(info.Accounts) {
		return fmt.Errorf("account index %d is not enabled", index)
	}
	info = cloneWalletInfoForAccountSync(info)
	changed := normalizeWalletInfoMetadata(info, 0)
	name = strings.TrimSpace(name)
	if name == "" {
		name = defaultAccountName(index)
	}
	did = strings.TrimSpace(did)
	if info.AccountNames[index] != name || info.AccountDIDs[index] != did {
		info.AccountNames[index] = name
		info.AccountDIDs[index] = did
		changed = true
	}
	if !changed {
		return nil
	}
	if err := p.validateWalletCatalogChangeLocked(info); err != nil {
		return err
	}
	return p.commitWalletCatalogMutationLocked(info, nil, accountManagementMutation{
		Type: accountMutationMetadata, Fingerprint: walletFingerprint(info.Wallet),
		WalletID: id, Account: index, Name: name, DID: did,
	})
}

// Commit the catalog record and its sync overlay together. Callers own p.mutex;
// no live catalog, selection or generation changes until Flush succeeds.
func (p *Manager) commitWalletCatalogMutationLocked(candidate *WalletInfo, status *Status,
	mutation accountManagementMutation) error {
	live := p.walletInfoMap[candidate.Id]
	firstNew := 0
	if live != nil {
		firstNew = max(live.Accounts, 1)
	}
	if mutation.Type == accountMutationEnsureAccount && candidate.Accounts <= firstNew {
		mutation.Type = accountMutationMetadata
	}
	if mutation.Type == accountMutationAddWallet {
		id, err := randomAccountMutationID()
		if err != nil {
			return err
		}
		mutation.ID = id
	}
	profile, err := p.prepareAccountMutationLocked(mutation)
	if err != nil {
		return err
	}
	if profile != nil && mutation.Type == accountMutationAddWallet {
		// This is a new instance, including when its key matches a deleted
		// wallet. Retain its new ID, never an older add/rename/delete overlay.
		pending := profile.Pending[:0]
		for _, previous := range profile.Pending {
			if previous.Fingerprint != mutation.Fingerprint {
				pending = append(pending, previous)
			}
		}
		profile.Pending = append(pending, mutation)
	}
	// EnsureAccount can create several consecutive accounts. Persist only the
	// actual new indices as creation intents; editing an existing index is metadata.
	if profile != nil && mutation.Type == accountMutationEnsureAccount {
		for index := firstNew; index < candidate.Accounts; index++ {
			if uint32(index) == mutation.Account {
				continue
			}
			id, err := randomAccountMutationID()
			if err != nil {
				return err
			}
			profile.Pending = append(profile.Pending, accountManagementMutation{
				ID: id, Type: accountMutationEnsureAccount, Fingerprint: mutation.Fingerprint,
				WalletID: candidate.Id, Account: uint32(index),
				Name: candidate.AccountNames[uint32(index)], DID: candidate.AccountDIDs[uint32(index)],
			})
		}
	}
	encoded, err := EncodeToBytes(&candidate.WalletInDB)
	if err != nil {
		return err
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put([]byte(getWalletDBKey(candidate.Id)), encoded); err != nil {
		return err
	}
	if profile != nil {
		encoded, err := EncodeToBytes(profile)
		if err != nil {
			return err
		}
		if err := batch.Put(accountManagementProfileKey(), encoded); err != nil {
			return err
		}
	}
	if status != nil {
		encoded, err := encodeStatusToBytes(status)
		if err != nil {
			return err
		}
		if err := batch.Put([]byte(DB_KEY_STATUS), encoded); err != nil {
			return err
		}
	}
	walletChanged := live == nil || live.Name != candidate.Name || live.Accounts != candidate.Accounts ||
		!reflect.DeepEqual(live.AccountNames, candidate.AccountNames) ||
		!reflect.DeepEqual(live.AccountDIDs, candidate.AccountDIDs) || !maps.Equal(live.SPEnabled, candidate.SPEnabled)
	if walletChanged {
		if err := p.stageAccountChange(batch, "wallets", AccountManagedDataGlobalScope); err != nil {
			return err
		}
	}
	if err := p.stageNewWalletScopes(batch, candidate, firstNew); err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	if live := p.walletInfoMap[candidate.Id]; live != nil {
		live.WalletInDB = candidate.WalletInDB
		live.catalogMaterial = candidate.catalogMaterial
	} else {
		p.walletInfoMap[candidate.Id] = candidate
	}
	p.accountProfile = profile
	if profile != nil {
		Log.Debugf("account catalog committed: activation_pending=%t",
			profile.ManagedEntered && !profile.RecoveryConfigured)
	}
	if status != nil {
		applyStatusSnapshot(p.status, status)
	}
	p.bumpAccountGenerationLocked()
	p.queueNewAccountAssetViews(candidate.Id, firstNew, candidate.Accounts)
	if profile != nil {
		p.scheduleAccountManagedStateSync()
	}
	return nil
}

func (p *Manager) firstWalletLocked() *WalletInfo {
	var selected *WalletInfo
	var selectedID int64
	for id, info := range p.walletInfoMap {
		if info == nil || (selected != nil && id >= selectedID) {
			continue
		}
		selected = info
		selectedID = id
	}
	return selected
}

func (p *Manager) DeleteWallet(id int64) (opErr error) {
	opLogID := p.beginWalletLog("wallet", "delete_wallet", "Delete wallet")
	defer func() { p.finishWalletLog(opLogID, opErr, nil) }()

	p.rgbManagedExecutionMu.Lock()
	defer p.rgbManagedExecutionMu.Unlock()
	p.channelIdentityMu.Lock()
	defer p.channelIdentityMu.Unlock()
	releaseRGB := p.beginRGB11ScopeChange()
	defer releaseRGB()
	p.rgbReservationMu.Lock()
	defer p.rgbReservationMu.Unlock()
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.checkAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
		return err
	}
	if len(p.walletInfoMap) <= 1 {
		return fmt.Errorf("the last wallet cannot be deleted")
	}
	info := p.walletInfoMap[id]
	if info == nil {
		return fmt.Errorf("can't find wallet %d", id)
	}
	if p.isAccountManagementRootLocked(info) {
		return fmt.Errorf("the account management wallet cannot be deleted")
	}
	profile, err := p.prepareAccountMutationLocked(accountManagementMutation{
		Type: accountMutationDeleteWallet, Fingerprint: walletFingerprint(info.Wallet), WalletID: id,
	})
	if err != nil {
		return err
	}
	status := cloneStatusForAccountRestore(p.status)
	var next *WalletInfo
	if status.CurrentWallet == id {
		for candidateID, candidate := range p.walletInfoMap {
			if candidateID != id && candidate != nil && (next == nil || candidateID < next.Id) {
				next = candidate
			}
		}
		if next == nil || next.Wallet == nil {
			return fmt.Errorf("no unlocked wallet is available after deletion")
		}
		status.CurrentWallet, status.CurrentAccount = next.Id, 0
	}
	status.TotalWallet = len(p.walletInfoMap) - 1
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if profile != nil {
		encoded, err := EncodeToBytes(profile)
		if err != nil {
			return err
		}
		if err := batch.Put(accountManagementProfileKey(), encoded); err != nil {
			return err
		}
	}
	if err := batch.Delete([]byte(getWalletDBKey(id))); err != nil {
		return err
	}
	encodedStatus, err := encodeStatusToBytes(status)
	if err != nil {
		return err
	}
	if err := batch.Put([]byte(DB_KEY_STATUS), encodedStatus); err != nil {
		return err
	}
	if err := p.stageAccountChange(batch, "wallets", AccountManagedDataGlobalScope); err != nil {
		return err
	}
	if err := p.stageAccountWalletDelete(batch, walletFingerprint(info.Wallet)); err != nil {
		return err
	}
	finish, err := p.stageWalletRemoval(batch, []*WalletInfo{info})
	if err != nil {
		return err
	}
	defer func() {
		if finish != nil {
			finish(false)
		}
	}()
	if err := batch.Flush(); err != nil {
		return err
	}
	finish(true)
	finish = nil
	if p.btcLuckyMiner != nil && p.accountProfile == nil && p.firstWalletLocked() == info {
		p.clearLuckyMiner()
	}
	delete(p.walletInfoMap, id)
	p.accountProfile = profile
	applyStatusSnapshot(p.status, status)
	p.bumpAccountGenerationLocked()
	if profile != nil {
		p.scheduleAccountManagedStateSync()
	}
	if next != nil {
		p.wallet = next.Wallet
		p.wallet.SetSubAccount(0)
		_ = p.rgbManager.selectRGB11Scope()
		_ = p.rgbManager.rebuildRGB11Locks()
	}
	p.markDKVSStateDirty()
	p.wakeChannelHeartbeat()
	return nil
}
