package wallet

import (
	"errors"
	"fmt"

	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// Only a definite rejection ends a frozen attempt. Unknown network outcomes
// keep the original signed request for reconciliation; no business is replayed.
func accountSendCanRebase(entry *DKVSBatchOutboxEntry) bool {
	if entry == nil || entry.OriginDomain != accountKVOutboxDomain || entry.State != DKVSOutboxConflict {
		return false
	}
	return isDKVSRebaseError(&DKVSError{Code: dkvsindexer.ErrorCode(entry.LastErrorCode), Message: entry.LastError})
}

func (p *Manager) accountSendFailure(entry *DKVSBatchOutboxEntry) error {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.accountProfile == nil {
		return ErrDKVSPathNotSynced
	}
	value, err := p.accountLocalForKey(p.accountProfile.AccountID, entry.OriginKey)
	if err != nil {
		return err
	}
	if value == nil || value.Provider == "account" {
		return fmt.Errorf("account control request refused: %w", dkvsOutboxEntryError(entry))
	}
	return &accountModuleError{provider: value.Provider, scope: value.Scope,
		cause: dkvsOutboxEntryError(entry)}
}

// An explicit retry may replace a definitely refused backup request. Its
// business data and dirty count stay intact; unknown outcomes and ACKs stay put.
func (p *Manager) retryAccountBackup(client *SatsNetDKVSClient) error {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.accountProfile == nil {
		return nil
	}
	store := newDKVSReplicaStore(p.db)
	entries, err := store.LoadOutbox(client.replicaNamespace)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.OriginDomain != accountKVOutboxDomain || entry.State != DKVSOutboxConflict {
			continue
		}
		switch dkvsindexer.ErrorCode(entry.LastErrorCode) {
		case dkvsindexer.ErrorCodeQuotaExceeded:
		case dkvsindexer.ErrorCodeInvalidRecord:
			// Expired AUTOPAY entitlement is reported as INVALID_RECORD.
			// Explicit retry rebuilds this refused backup from current data;
			// the node still validates its payment proof and record normally.
			mutations, err := entry.DecodeMutations()
			if err != nil {
				return err
			}
			if !batchContainsAutopay(mutations) {
				continue
			}
		default:
			continue
		}
		local, err := p.accountLocalForKey(p.accountProfile.AccountID, entry.OriginKey)
		if err != nil {
			return err
		}
		if local == nil {
			continue
		}
		if err := store.DiscardOutbox(entry); err != nil {
			return err
		}
	}
	return nil
}

type accountModuleOutbox struct {
	version uint64
	byKey   map[string][]*DKVSBatchOutboxEntry
}

func (b *accountModuleOutbox) entries(replica *dkvsReplicaStore, namespace, key string) ([]*DKVSBatchOutboxEntry, error) {
	if b == nil {
		return replica.LoadOutbox(namespace)
	}
	version, stable := replica.OutboxVersion(namespace)
	if stable && b.byKey != nil && b.version == version {
		return b.byKey[key], nil
	}
	b.byKey = nil
	entries, err := replica.LoadOutbox(namespace)
	if err != nil {
		return nil, err
	}
	if current, quiet := replica.OutboxVersion(namespace); !stable || !quiet || current != version {
		// A concurrent mutation prevented reuse. Process this read just as
		// the unbatched path does; the next lookup must read the DB again.
		return entries, nil
	}
	b.version = version
	b.byKey = make(map[string][]*DKVSBatchOutboxEntry)
	for _, entry := range entries {
		if entry.OriginDomain == accountKVOutboxDomain {
			b.byKey[entry.OriginKey] = append(b.byKey[entry.OriginKey], entry)
		}
	}
	return b.byKey[key], nil
}

// The old Conflict/Terminal label may come from a previous refusal or
// from a local guard that was once misclassified. It cannot by itself prove
// non-delivery. Archive only when the exact RGB module is now durably live
// at a higher generation, with no unresolved current disagreement.
func (p *Manager) retireStaleAccountTombstone(replica *dkvsReplicaStore, entry *DKVSBatchOutboxEntry) (bool, error) {
	if entry.OriginDomain != accountKVOutboxDomain ||
		(entry.State != DKVSOutboxConflict && entry.State != DKVSOutboxTerminal) {
		return false, nil
	}
	mutations, err := entry.DecodeMutations()
	if err != nil || len(mutations) != 1 || mutations[0].Record.Key != entry.OriginKey ||
		!dkvsindexer.IsTombstone(mutations[0].Record.Flags) {
		return false, err
	}
	p.rgbReservationMu.RLock()
	defer p.rgbReservationMu.RUnlock()
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	live, err := p.accountTombstoneOwnerLocked(entry, mutations[0])
	if err != nil || live.Provider != rgb11AccountManagedProviderID {
		return false, err
	}
	if hasRGB11ManualReview(live) {
		return false, ErrRGB11ConflictNeedsReview
	}
	directory, err := p.accountTombstoneDirectoryLocked(live)
	if err != nil {
		return false, err
	}
	replaced, err := p.hasLiveTombstoneSuccessorLocked(live, entry, directory)
	if err != nil || !replaced {
		return false, err
	}
	if err := replica.RetireSupersededAccountTombstone(entry, false); err != nil {
		return false, err
	}
	return true, nil
}

func (p *Manager) pendingAccountSend(store *dkvsStore, key string) error {
	replica := newDKVSReplicaStore(p.db)
	entries, err := store.moduleOutbox.entries(replica, store.client.replicaNamespace, key)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.OriginDomain != accountKVOutboxDomain || entry.OriginKey != key {
			continue
		}
		if entry.State == DKVSOutboxAcknowledged {
			if err := store.manager.finishAcknowledgedWrite(store.client, replica, entry); err != nil {
				return err
			}
			continue
		}
		if entry.State == DKVSOutboxConflict || entry.State == DKVSOutboxTerminal {
			mutations, err := entry.DecodeMutations()
			if err != nil {
				return err
			}
			if len(mutations) == 1 && dkvsindexer.IsTombstone(mutations[0].Record.Flags) {
				var retired bool
				if err := store.manager.runTransport(func() error {
					var err error
					retired, err = p.retireStaleAccountTombstone(replica, entry)
					return err
				}); err != nil {
					return err
				}
				if retired {
					continue
				}
			}
		}
		if accountSendCanRebase(entry) {
			if err := replica.DiscardOutbox(entry); err != nil {
				return err
			}
			continue
		}
		if entry.State == DKVSOutboxConflict || entry.State == DKVSOutboxTerminal {
			return p.accountSendFailure(entry)
		}
		mutations, err := entry.DecodeMutations()
		if err != nil {
			return err
		}
		if len(mutations) == 1 && dkvsindexer.IsTombstone(mutations[0].Record.Flags) {
			// A new live generation need not wait for the background
			// replay loop to discover that the old delete is superseded.
			// Use the same short transport serialization as real replay,
			// but do not submit or inspect remote state here.
			retired := false
			err := store.manager.runTransport(func() error {
				qualification := p.allowAccountModuleTombstone(entry, mutations[0])
				switch {
				case errors.Is(qualification, errModuleTombstoneSuperseded):
					knownUnsent := entry.State == DKVSOutboxPending && entry.Attempts == 0
					if err := replica.RetireSupersededAccountTombstone(entry, knownUnsent); err != nil {
						return err
					}
					retired = true
					return nil
				case qualification != nil:
					return qualification
				default:
					return nil
				}
			})
			if err != nil {
				return err
			}
			if retired {
				continue
			}
		}
		return &DKVSRequestPendingError{RequestID: entry.RequestID, Cause: ErrDKVSPathNotSynced}
	}
	return nil
}
