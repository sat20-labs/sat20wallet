package wallet

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

var errRGBSpliceCatalogHeld = errors.New("wallet removal deferred until the local RGB splice recipient is settled")

// Automatic catalog changes are not a decision about a signed RGB send.
// Caller holds the catalog and reservation write gates through the same
// wallet deletion commit. Only the wallet whose scope would disappear is
// held back; a caller's explicit local DeleteWallet retains its own semantics.
func (p *Manager) protectRGB11CatalogScopes(removals map[string]accountCatalogRemoval,
	blocked map[int64]bool) (*walletRemovalKeys, error) {
	affected := make(map[string]bool)
	fingerprints := make(map[string]bool)
	byScope := make(map[string]int64)
	for fingerprint, removal := range removals {
		if blocked[removal.walletID] {
			continue
		}
		if removal.keep == 0 {
			fingerprints[fingerprint] = true
		}
		for i := removal.keep; i < removal.previous; i++ {
			scope := rgb11StorageScope(removal.walletID, uint32(i))
			affected[scope], byScope[scope] = true, removal.walletID
		}
	}
	if len(affected) == 0 {
		return nil, nil
	}
	prefixes := []string{GetDBKeyPrefix()}
	var keys *walletRemovalKeys
	if len(fingerprints) != 0 {
		var err error
		// Whole wallet deletion already discovers old chain/environment
		// partitions. Reuse that exact result when staging the allowed
		// subset; a scope shrink never needs the legacy whole key scan.
		keys, err = p.scanWalletDeleteKeys(fingerprints)
		if err != nil {
			return nil, err
		}
		prefixes = prefixes[:0]
		for prefix := range keys.partitions {
			prefixes = append(prefixes, prefix)
		}
	}
	unsafe, err := p.disputedRGB11RemovalScopes(affected, prefixes)
	if err != nil {
		return nil, err
	}
	for scope := range unsafe {
		blocked[byScope[scope]] = true
	}
	return keys, nil
}

// Caller pins the account and the reservation gate. Scan only the existing,
// non-empty RGB reservation family in each relevant storage partition, plus
// pending- prefixes of scopes actually being removed.
func (p *Manager) disputedRGB11RemovalScopes(affected map[string]bool, prefixes []string) (map[string]bool, error) {
	blocked := make(map[string]bool)
	if len(affected) == 0 {
		return blocked, nil
	}
	common := make(map[string][]*RGB11TransferReservation)
	for _, prefix := range prefixes {
		root := prefix + DB_KEY_RESV + RESV_TYPE_RGB11 + "-"
		if err := p.db.BatchRead([]byte(root), false, func(key, raw []byte) error {
			var row RGB11TransferReservation
			if err := DecodeFromBytes(raw, &row); err != nil {
				return err
			}
			id, send := strings.CutPrefix(row.Identity, "send:")
			if !send {
				return nil
			}
			scope := rgb11StorageScope(row.WalletId.Id, row.WalletId.SubAccountId)
			if !affected[scope] {
				if affected[row.Scope] {
					blocked[row.Scope] = true
				}
				return nil
			}
			if id == "" || row.Scope != scope || row.Id != rgb11TransferResvID(scope, row.Identity) ||
				string(key) != root+strconv.FormatInt(row.Id, 10) {
				blocked[scope] = true
				return nil
			}
			common[scope] = append(common[scope], &row)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	// A compact terminal row alone is harmless, unless it still has a lock.
	// Only these ambiguous terminal cases need to read the Locker owner index.
	var held map[string]bool
	for scope := range affected {
		if blocked[scope] {
			continue
		}
		store := rgb11wallet.NewProjectionStore(p.db, nil)
		if err := store.SetScope(scope); err != nil {
			return nil, err
		}
		records, err := store.ReadLocalPendingRecords()
		if err != nil {
			return nil, err
		}
		pending, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(records)
		if err != nil {
			blocked[scope] = true
			continue
		}
		possible, err := rgb11MayHaveReserveDispute(pending, common[scope])
		if !possible && err == nil {
			continue
		}
		if err != nil {
			blocked[scope] = true
			continue
		}
		if inconsistent, err := rgb11MayHaveReserveDispute(pending, common[scope], nil); inconsistent || err != nil {
			blocked[scope] = true
			continue
		}
		if held == nil {
			held = make(map[string]bool)
			for _, prefix := range prefixes {
				root := []byte(prefix + DB_KEY_LOCKEDUTXO + L1_NETWORK_BITCOIN + "-")
				if err := p.db.BatchRead(root, false, func(_, raw []byte) error {
					var row LockedUtxo
					if err := DecodeFromBytes(raw, &row); err != nil {
						return err
					}
					if row.ReservationID != "" {
						held[row.ReservationID] = true
					}
					return nil
				}); err != nil {
					return nil, err
				}
			}
		}
		if inconsistent, err := rgb11MayHaveReserveDispute(pending, common[scope], held); inconsistent || err != nil {
			blocked[scope] = true
		}
	}
	return blocked, nil
}

// Resolve a signed managed-module scope to the existing local projection.
// An already removed wallet has no local business scope left to protect.
func (p *Manager) accountRGB11RemovalStorage(provider, scope string) string {
	if provider != rgb11AccountManagedProviderID || p.cfg == nil {
		return ""
	}
	parts := strings.Split(scope, "/")
	if len(parts) != 3 {
		return ""
	}
	info := p.walletInfoByFingerprintLocked(parts[1])
	index, err := strconv.ParseUint(parts[2], 10, 32)
	if err != nil || info == nil ||
		(AccountManagedDataScope{Network: p.cfg.Chain, WalletFingerprint: parts[1], AccountIndex: uint32(index)}).ID() != scope {
		return ""
	}
	// A previously synchronized subaccount shrink may have hidden, but not
	// destroyed, this exact scope. The stable wallet ID still anchors it.
	return rgb11StorageScope(info.Id, uint32(index))
}

// Keep both payloads and the baseline intact even when a previous automatic
// directory receive had already lowered the local Deleted bit.
func retainDisputedRGB11Module(value *accountLocalKV) bool {
	if hasRGB11ManualReview(value) && !value.Deleted && !value.Restoring {
		return false
	}
	// This is a cleanup disagreement, not a conflict in all RGB wallet
	// operations. Keep a preexisting business conflict, but do not create
	// one for otherwise usable points and unrelated actions in this scope.
	value.Deleted, value.Restoring = false, false
	value.LastErrorCode, value.LastError = accountManualReviewRequired, ErrRGB11ConflictNeedsReview.Error()
	return true
}

// Caller owns the Manager mutex and the reservation gate, in that order of
// acquisition: reservation first, then Manager.
func (p *Manager) disputedRGB11ModuleDeletion(provider, scope string) (bool, error) {
	local := p.accountRGB11RemovalStorage(provider, scope)
	if local == "" {
		return false, nil
	}
	unsafe, err := p.disputedRGB11RemovalScopes(map[string]bool{local: true}, []string{GetDBKeyPrefix()})
	return unsafe[local], err
}

// Read only the live receipt families during a destructive import. Completed
// history is not a hold: the open row is removed with the originating terminal
// reservation, not when the recipient projection is first materialized.
func (p *Manager) spliceCatalogHolds(removals map[string]accountCatalogRemoval) (map[string]uint32, error) {
	held := make(map[string]uint32)
	for fingerprint, removal := range removals {
		prefix := rgb11SpliceCatalogPrefix() + strings.ToLower(p.cfg.Chain) + "/" + fingerprint + "/"
		err := p.readSpliceCatalogHolds(prefix, func(r *rgb11SpliceRecipient) {
			if r.Scope.WalletFingerprint == fingerprint && p.matchesSpliceCatalogScope(p.walletInfoMap[removal.walletID], r) {
				end := r.Scope.AccountIndex + 1
				held[fingerprint] = max(end, held[fingerprint])
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return held, nil
}

func (p *Manager) readSpliceCatalogHolds(prefix string, examine func(*rgb11SpliceRecipient)) error {
	return p.db.BatchRead([]byte(prefix), false, func(key, raw []byte) error {
		var r rgb11SpliceRecipient
		if err := json.Unmarshal(raw, &r); err != nil || !bytes.Equal(key, rgb11SpliceCatalogKey(&r)) {
			return ErrRGB11Inconsistent
		}
		examine(&r)
		return nil
	})
}

func (p *Manager) matchesSpliceCatalogScope(info *WalletInfo, r *rgb11SpliceRecipient) bool {
	if info == nil || info.Wallet == nil || uint64(r.Scope.AccountIndex) >= uint64(max(info.Accounts, 1)) {
		return false
	}
	owned := info.Wallet.Clone()
	owned.SetSubAccount(r.Scope.AccountIndex)
	if p.localAccountScopeForWallet(owned).ID() != r.Scope.ID() || owned.GetAddress() != r.Address {
		return false
	}
	script, err := AddrToPkScript(r.Address, GetChainParam())
	point, pointErr := wire.NewOutPointFromString(r.Point)
	return err == nil && pointErr == nil && point.String() == r.Point && bytes.Equal(script, r.Script)
}

// This must be exact; a higher protected subaccount does not make an
// unrelated module tombstone at a lower index a receiving obligation.
func (p *Manager) spliceModuleHeld(provider, scope string) (bool, error) {
	if p.accountRGB11RemovalStorage(provider, scope) == "" {
		return false, nil
	}
	var held bool
	err := p.readSpliceCatalogHolds(rgb11SpliceCatalogPrefix()+scope+"/", func(r *rgb11SpliceRecipient) {
		if r.Scope.ID() == scope {
			held = held || p.matchesSpliceCatalogScope(p.walletInfoByFingerprintLocked(r.Scope.WalletFingerprint), r)
		}
	})
	return held, err
}
