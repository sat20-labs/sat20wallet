package wallet

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/account"
)

// A shared SilentPay address remains enabled when an older wallet snapshot
// omits its opt-in. Keep the subaccount rows needed to scan that address.
func (p *Manager) keepAccountSilentPay(accountID string, payload []byte) ([]byte, []byte, error) {
	return p.prepareAccountWalletImport(accountID, payload, nil)
}

func (p *Manager) prepareAccountWalletImport(accountID string, payload []byte, destructive *bool) ([]byte, []byte, error) {
	state, err := account.DecodeManagedState(payload)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		for _, wallet := range state.Wallets {
			zeroBytes(wallet.Secret)
		}
	}()
	changed := false
	p.mutex.RLock()
	if p.accountProfile == nil || p.accountProfile.AccountID != accountID || len(p.accountSecret) != 32 {
		p.mutex.RUnlock()
		return nil, nil, errAccountSnapshotChanged
	}
	for i := range state.Wallets {
		wallet := &state.Wallets[i]
		info := p.walletInfoByFingerprintLocked(wallet.Fingerprint)
		if mergeWalletSilentPay(wallet, info) {
			changed = true
		}
	}
	ranges := p.accountCatalogRemovalRanges(state)
	if destructive != nil {
		*destructive = len(ranges) != 0
	}
	blocked, err := p.accountManualCatalogRemovals(ranges)
	if err != nil {
		p.mutex.RUnlock()
		return nil, nil, err
	}
	var manual error
	if len(blocked) != 0 {
		manual = ErrRGB11ConflictNeedsReview
	}
	var secret []byte
	if changed {
		secret = slices.Clone(p.accountSecret)
	}
	p.mutex.RUnlock()
	if !changed {
		return nil, nil, manual
	}
	defer zeroBytes(secret)
	repaired, err := account.EncodeManagedState(state)
	if err != nil {
		return nil, nil, err
	}
	encoded, err := account.SealManagedState(secret, accountID, state, nil)
	if err != nil {
		zeroBytes(repaired)
		return nil, nil, err
	}
	return encoded, repaired, manual
}

func mergeWalletSilentPay(wallet *account.ManagedWallet, info *WalletInfo) bool {
	if wallet == nil || info == nil || wallet.Deleted || wallet.Type != account.WalletMnemonic {
		return false
	}
	changed := false
	for index, enabled := range info.SPEnabled {
		if !enabled || index >= uint32(info.Accounts) || slices.Contains(wallet.SPEnabled, index) {
			continue
		}
		wallet.SPEnabled = append(wallet.SPEnabled, index)
		for wallet.AccountCount <= index {
			sub := wallet.AccountCount
			wallet.SubAccounts = append(wallet.SubAccounts, account.SubAccount{
				Index: sub, Name: info.AccountNames[sub], DID: info.AccountDIDs[sub],
			})
			wallet.AccountCount++
		}
		changed = true
	}
	return changed
}

// Only failed database writes stop account sync. Removal also reads records.
type accountRemovalBatch struct{ indexer.WriteBatch }

func (b accountRemovalBatch) Put(key, value []byte) error {
	return accountDBWriteError(b.WriteBatch.Put(key, value))
}

func (b accountRemovalBatch) Delete(key []byte) error {
	return accountDBWriteError(b.WriteBatch.Delete(key))
}

// SetWalletCatalogUpdateCallback notifies clients after an account sync changes
// the local wallet catalog. Generic DKVS and RGB updates are separate signals.
func (p *Manager) SetWalletCatalogUpdateCallback(callback func()) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.walletCatalogUpdateCallback = callback
}

// Existing wallet IDs retain the same Wallet instance during import. Compare
// the catalog metadata without deriving public keys or touching credentials.
func managedWalletCatalogChanged(old, next map[int64]*WalletInfo) bool {
	if len(old) != len(next) {
		return true
	}
	for id, after := range next {
		before, found := old[id]
		if !found || (before == nil) != (after == nil) {
			return true
		}
		if before == nil {
			continue
		}
		if before.Accounts != after.Accounts || (before.Wallet == nil) != (after.Wallet == nil) {
			return true
		}
		nameBefore, nameAfter := strings.TrimSpace(before.Name), strings.TrimSpace(after.Name)
		if nameBefore != nameAfter {
			if nameBefore != "" && nameAfter != "" {
				return true
			}
			// The public catalog derives a missing wallet label from its
			// position in the sorted, unchanged set of IDs.
			position := 0
			for other := range next {
				if other < id {
					position++
				}
			}
			if nameBefore+nameAfter != defaultWalletName(position) {
				return true
			}
		}
		for i := 0; i < after.Accounts; i++ {
			index := uint32(i)
			nameBefore, nameAfter := strings.TrimSpace(before.AccountNames[index]), strings.TrimSpace(after.AccountNames[index])
			if nameBefore != nameAfter {
				if nameBefore == "" {
					nameBefore = defaultAccountName(index)
				}
				if nameAfter == "" {
					nameAfter = defaultAccountName(index)
				}
				if nameBefore != nameAfter {
					return true
				}
			}
			// Materializing an empty DID or false SP flag does not change
			// what the public catalog reports.
			if strings.TrimSpace(before.AccountDIDs[index]) != strings.TrimSpace(after.AccountDIDs[index]) ||
				before.SPEnabled[index] != after.SPEnabled[index] {
				return true
			}
		}
	}
	return false
}

type accountCatalogRemoval struct {
	walletID       int64
	keep, previous int
}

func (p *Manager) accountCatalogRemovalRanges(state account.ManagedState) map[string]accountCatalogRemoval {
	removed := make(map[string]accountCatalogRemoval)
	for _, next := range state.Wallets {
		old := p.walletInfoByFingerprintLocked(next.Fingerprint)
		if old == nil || old.Wallet == nil {
			continue
		}
		keep := 0
		if !next.Deleted {
			keep = max(int(next.AccountCount), 1)
		}
		if keep < max(old.Accounts, 1) {
			removed[next.Fingerprint] = accountCatalogRemoval{walletID: old.Id, keep: keep, previous: max(old.Accounts, 1)}
		}
	}
	return removed
}

func (p *Manager) accountManualCatalogRemovals(removed map[string]accountCatalogRemoval) (map[int64]bool, error) {
	blocked := make(map[int64]bool)
	if len(removed) == 0 {
		return blocked, nil
	}
	rows, err := p.listAccountLocal(p.accountProfile.AccountID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if !hasRGB11ManualReview(row) {
			continue
		}
		parts := strings.Split(row.Scope, "/")
		if len(parts) != 3 {
			return nil, ErrRGB11ConflictNeedsReview
		}
		removal, removing := removed[parts[1]]
		if !removing {
			continue
		}
		index, err := strconv.ParseUint(parts[2], 10, 32)
		if err != nil || index >= uint64(removal.keep) {
			blocked[removal.walletID] = true
		}
	}
	return blocked, nil
}

// Prepare wallet keys and serialization outside the short publication gate.
// A module-local restoring marker, written by the caller first, owns resumption.
func (p *Manager) importAccountWallets(state account.ManagedState) error {
	p.mutex.RLock()
	if p.accountProfile == nil || p.accountProfile.RootFingerprint != state.RootFingerprint {
		p.mutex.RUnlock()
		return ErrAccountManagementSecretConflict
	}
	generation, password := p.accountGeneration, p.accountPassword
	wallets := make(map[int64]*WalletInfo, len(p.walletInfoMap))
	for id, info := range p.walletInfoMap {
		wallets[id] = cloneWalletInfoForAccountSync(info)
	}
	p.mutex.RUnlock()
	puts := make(map[int64][]byte)
	var deletes []*WalletInfo
	for _, remote := range state.Wallets {
		info := walletInfoByFingerprintInMap(wallets, remote.Fingerprint)
		if remote.Deleted {
			if info != nil {
				if remote.Fingerprint == state.RootFingerprint {
					return fmt.Errorf("the account root cannot be deleted")
				}
				delete(wallets, info.Id)
				deletes = append(deletes, info)
			}
			continue
		}
		if info == nil {
			var err error
			info, err = p.newWalletInfoFromManagedWalletLocked(remote, password)
			if err != nil {
				return err
			}
			if previous := wallets[info.Id]; previous != nil {
				return fmt.Errorf("managed wallet identifier collision")
			}
			wallets[info.Id] = info
		}
		info.Name, info.Accounts = remote.Name, int(remote.AccountCount)
		info.AccountNames, info.AccountDIDs = make(map[uint32]string), make(map[uint32]string)
		for _, sub := range remote.SubAccounts {
			info.AccountNames[sub.Index], info.AccountDIDs[sub.Index] = sub.Name, sub.DID
		}
		info.SPEnabled = make(map[uint32]bool, len(remote.SPEnabled))
		for _, index := range remote.SPEnabled {
			info.SPEnabled[index] = true
		}
		encoded, err := EncodeToBytes(&info.WalletInDB)
		if err != nil {
			return err
		}
		puts[info.Id] = encoded
	}
	var notifyCatalog func()
	var manualRemoval, spliceRemoval bool
	err := p.withAccountLocalState(false, func() error {
		p.rgbReservationMu.Lock()
		defer p.rgbReservationMu.Unlock()
		p.mutex.Lock()
		defer p.mutex.Unlock()
		if p.accountGeneration != generation || p.accountProfile == nil ||
			p.accountProfile.RootFingerprint != state.RootFingerprint {
			return errAccountSnapshotChanged
		}
		removals := p.accountCatalogRemovalRanges(state)
		blocked, err := p.accountManualCatalogRemovals(removals)
		if err != nil {
			return err
		}
		keys, err := p.protectRGB11CatalogScopes(removals, blocked)
		if err != nil {
			return err
		}
		if len(blocked) != 0 {
			manualRemoval = true
			for id := range blocked {
				delete(puts, id)
				wallets[id] = p.walletInfoMap[id]
			}
			deletes = slices.DeleteFunc(deletes, func(info *WalletInfo) bool { return blocked[info.Id] })
			if len(puts) == 0 && len(deletes) == 0 {
				return ErrRGB11ConflictNeedsReview
			}
		}
		if len(removals) != 0 {
			held, err := p.spliceCatalogHolds(removals)
			if err != nil {
				return err
			}
			retained := make(map[int64]bool)
			for fingerprint, removal := range removals {
				keep := int(held[fingerprint])
				if blocked[removal.walletID] || keep <= removal.keep {
					continue
				}
				spliceRemoval = true
				id := removal.walletID
				old := p.walletInfoMap[id]
				if removal.keep == 0 {
					wallets[id] = old
					retained[id] = true
					continue
				}
				next := wallets[id]
				// Only restore the needed contiguous suffix; retain the
				// authenticated update to all other wallet metadata.
				next.Accounts = keep
				for i := uint32(removal.keep); i < uint32(keep); i++ {
					next.AccountNames[i], next.AccountDIDs[i] = old.AccountNames[i], old.AccountDIDs[i]
					if old.SPEnabled[i] {
						next.SPEnabled[i] = true
					}
				}
				encoded, err := EncodeToBytes(&next.WalletInDB)
				if err != nil {
					return err
				}
				puts[id] = encoded
			}
			deletes = slices.DeleteFunc(deletes, func(info *WalletInfo) bool { return retained[info.Id] })
		}
		status := cloneStatusForAccountRestore(p.status)
		if status == nil {
			return ErrAccountManagementWalletUnavailable
		}
		status.TotalWallet = len(wallets)
		selected := wallets[status.CurrentWallet]
		if selected == nil {
			selected = walletInfoByFingerprintInMap(wallets, state.RootFingerprint)
			if selected == nil {
				return ErrAccountManagementWalletUnavailable
			}
			status.CurrentWallet, status.CurrentAccount = selected.Id, 0
		}
		if status.CurrentAccount >= uint32(selected.Accounts) {
			status.CurrentAccount = 0
		}
		encodedStatus, err := encodeStatusToBytes(status)
		if err != nil {
			return err
		}
		batch, err := NewAtomicWriteBatch(p.db)
		if err != nil {
			return err
		}
		defer batch.Close()
		for id, encoded := range puts {
			if err := batch.Put([]byte(getWalletDBKey(id)), encoded); err != nil {
				return accountDBWriteError(err)
			}
		}
		for _, info := range deletes {
			if err := p.stageAccountWalletDelete(batch, walletFingerprint(info.Wallet)); err != nil {
				return err
			}
			if err := batch.Delete([]byte(getWalletDBKey(info.Id))); err != nil {
				return accountDBWriteError(err)
			}
		}
		if err := batch.Put([]byte(DB_KEY_STATUS), encodedStatus); err != nil {
			return accountDBWriteError(err)
		}
		finish, err := p.stageWalletRemoval(accountRemovalBatch{batch}, deletes, keys)
		if err != nil {
			return err
		}
		defer func() {
			if finish != nil {
				finish(false)
			}
		}()
		if err := batch.Flush(); err != nil {
			return accountDBWriteError(err)
		}
		finish(true)
		finish = nil
		selectionChanged := status.CurrentWallet != p.status.CurrentWallet || status.CurrentAccount != p.status.CurrentAccount
		if selectionChanged {
			p.clearRGBDirectPreviews()
		}
		if callback := p.walletCatalogUpdateCallback; callback != nil &&
			(selectionChanged || managedWalletCatalogChanged(p.walletInfoMap, wallets)) {
			notifyCatalog = callback
		}
		p.walletInfoMap = wallets
		applyStatusSnapshot(p.status, status)
		p.wallet = selected.Wallet
		p.wallet.SetSubAccount(status.CurrentAccount)
		p.bumpAccountGenerationLocked()
		return nil
	})
	if err != nil {
		return err
	}
	if notifyCatalog != nil {
		// The database committed even if the subsequent RGB rebind fails.
		defer notifyCatalog()
	}
	// Rebind the existing selected scope before dependent providers import.
	// No transport is performed and no Manager mutex spans these operations.
	if err := p.rgbManager.selectRGB11Scope(); err != nil {
		if manualRemoval {
			return errors.Join(ErrRGB11ConflictNeedsReview, err)
		}
		return err
	}
	if err := p.rgbManager.rebuildRGB11Locks(); err != nil {
		if manualRemoval {
			return errors.Join(ErrRGB11ConflictNeedsReview, err)
		}
		return err
	}
	if manualRemoval {
		return ErrRGB11ConflictNeedsReview
	}
	if spliceRemoval {
		return errRGBSpliceCatalogHeld
	}
	return nil
}
