package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// A changed verified wallet-catalog baseline needs a fresh SDK merge before
// another publication. It is not a conflict between the business fields yet.
var errWalletBaselineChanged = fmt.Errorf("wallet publication baseline changed: %w", dkvsindexer.ErrWriteConflict)

// captureAccountValue freezes exactly the count exported by the provider. A
// newer business commit keeps its marker and forces a new export instead.
func (p *Manager) captureAccountValue(accountID, provider, scope, key, codec string,
	encoded []byte, generation uint64) (*accountLocalKV, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.accountProfile == nil || p.accountProfile.AccountID != accountID || len(p.accountSecret) != 32 {
		return nil, errAccountSnapshotChanged
	}
	value, err := p.readAccountLocal(accountID, provider, scope)
	if err != nil {
		return nil, err
	}
	if value == nil || value.Generation != generation {
		return nil, errAccountSnapshotChanged
	}
	if value.Key == key && value.Codec == codec && value.Captured == generation && bytes.Equal(value.Value, encoded) {
		return value, nil
	}
	value.Key, value.Codec = key, codec
	value.Value = bytes.Clone(encoded)
	value.Captured = generation
	if err := p.writeAccountLocal(nil, value); err != nil {
		return nil, err
	}
	return value, nil
}

func (p *Manager) publishAccountValue(store *dkvsStore, value *accountLocalKV,
	root common.Wallet, profile accountManagementProfile, relay ...*accountScopeResult) error {
	return p.sendAccountValue(store, value, root, profile, false, relay...)
}

func (p *Manager) sendAccountValue(store *dkvsStore, value *accountLocalKV,
	root common.Wallet, profile accountManagementProfile, renew bool, relay ...*accountScopeResult) error {
	if value == nil || value.Captured == 0 || value.Key == "" || !value.Deleted && len(value.Value) == 0 {
		return fmt.Errorf("account snapshot is not captured")
	}
	if err := p.pendingAccountSend(store, value.Key); err != nil {
		return err
	}
	ttl := profile.RecordTTL
	if profile.StorageMode == AccountStorageTemporary && !value.Deleted {
		ctx := store.readCtx
		if ctx == nil {
			ctx = store.client.requestContext()
		}
		config := (*dkvsindexer.ClientConfig)(nil)
		if renew && store.accountRenewal != nil {
			if !store.accountRenewal.matches(store) {
				return errAccountSnapshotChanged
			}
			config = store.accountRenewal.config
		} else {
			var err error
			config, err = store.storageConfig(ctx)
			if err != nil {
				return err
			}
		}
		if err := store.manager.validateVerificationEndpoint(store.client, config.EndpointID); err != nil {
			return err
		}
		if !config.FreeLocal.Enabled || config.FreeLocal.MaxTTL == 0 {
			return dkvsindexer.ErrFreeLocalDisabled
		}
		ttl = min(ttl, config.FreeLocal.MaxTTL)
	}
	var issueHeight uint64
	if renew {
		issueHeight, _ = store.manager.verificationHeight()
		if store.accountRenewal != nil {
			issueHeight = store.accountRenewal.height
		}
		// A smaller policy or a reorg must never shorten a valid lease.
		if estimatedDKVSExpiryHeight(issueHeight, ttl) <= dkvsindexer.RecordExpiryHeight(value.Baseline) {
			return nil
		}
	}
	source := store.manager.sessionKey(store.client, "write")
	store.manager.mu.Lock()
	run := store.manager.done
	store.manager.mu.Unlock()
	values, err := store.updateWithOutboxOrigin([]string{value.Key}, func(observed map[string]*dkvsValue,
		_ map[string]uint64) ([]dkvsValueMutation, error) {
		p.mutex.RLock()
		current := p.accountProfile != nil && p.accountProfile.AccountID == profile.AccountID &&
			p.accountProfile.RootFingerprint == profile.RootFingerprint && p.dkvs == store.manager &&
			p.accountProfile.Location == profile.Location && p.cfg.Chain == value.Network &&
			p.accountProfile.PackageID == profile.PackageID && p.accountProfile.StorageMode == profile.StorageMode &&
			p.accountProfile.RecordTTL == profile.RecordTTL && p.accountProfile.AutopayContract == profile.AutopayContract
		var readErr error
		if current {
			var live *accountLocalKV
			live, readErr = p.readAccountLocal(value.AccountID, value.Provider, value.Scope)
			current = readErr == nil && live != nil && live.Deleted == value.Deleted &&
				live.Generation == value.Generation && live.Captured == value.Captured
		}
		p.mutex.RUnlock()
		if readErr != nil {
			return nil, readErr
		}
		client, clientErr := store.manager.primaryClient()
		store.manager.mu.Lock()
		sameRun := store.manager.done == run
		store.manager.mu.Unlock()
		current = current && clientErr == nil && client == store.client && sameRun &&
			store.manager.sessionKey(store.client, "write") == source
		if !current {
			return nil, errAccountSnapshotChanged
		}
		actual := observed[value.Key]
		if value.Baseline == nil && actual != nil || value.Baseline != nil &&
			(actual == nil || actual.Hash != dkvsindexer.RecordHash(value.Baseline).String()) {
			expectedSeq, actualSeq := uint64(0), uint64(0)
			expectedTag, actualTag := "none", "none"
			if value.Baseline != nil {
				expectedSeq = value.Baseline.Seq
				expectedTag = accountTraceScope(dkvsindexer.RecordHash(value.Baseline).String())
			}
			if actual != nil {
				actualSeq, actualTag = actual.Seq, accountTraceScope(actual.Hash)
			}
			Log.Warningf("account baseline diagnostic: at_ns=%d manager=%d branch=publish-baseline key_tag=%s scope_tag=%s generation=%d captured=%d confirmed=%d expected_seq=%d expected_record_tag=%s actual_seq=%d actual_record_tag=%s",
				time.Now().UnixNano(), p.debugID, accountTraceScope(value.Key), accountTraceScope(value.Scope),
				value.Generation, value.Captured, value.Confirmed, expectedSeq, expectedTag, actualSeq, actualTag)
			if value.Provider == "wallets" && value.Scope == AccountManagedDataGlobalScope && !value.Deleted {
				return nil, errWalletBaselineChanged
			}
			// A peer can receive Direct mail while this device is publishing.
			// Re-read the verified backup through the same bounded rebase.
			if value.Provider == rgb11AccountManagedProviderID && !value.Deleted && actual != nil && !dkvsindexer.IsTombstone(actual.Flags) {
				return nil, errWalletBaselineChanged
			}
			return nil, dkvsindexer.ErrWriteConflict
		}
		content := value.Value
		if value.Deleted {
			content = []byte{1}
		}
		mutation, err := accountStateMutation(&profile, root, value.Key, content)
		if err != nil {
			return nil, err
		}
		mutation.Tombstone = value.Deleted
		mutation.Policy.TTL = ttl
		mutation.IssueHeight = issueHeight
		return []dkvsValueMutation{mutation}, nil
	}, dkvsOutboxOrigin{Key: value.Key, Domain: accountKVOutboxDomain, Generation: value.Captured})
	if err == nil && !renew && len(relay) == 1 && relay[0] != nil && len(values) == 1 {
		staged, ack := relay[0], values[0]
		if staged.baseOnly && staged.notice.outcome == accountSyncAligned && ack != nil && ack.freshACK &&
			ack.Key == staged.entry.Key && ack.Key == value.Key && value.Baseline != nil &&
			dkvsindexer.RecordHash(value.Baseline).String() == staged.recordHash &&
			value.Generation == staged.rowGeneration && value.Captured == staged.rowGeneration &&
			value.Confirmed == staged.confirmed {
			staged.ackHash = ack.Hash
		}
	}
	return err
}

// The normal sync has verified the current receipts on the bound node.
// Renew confirmed live values with the same ciphertext and CAS baseline.
func (p *Manager) renewAccountCache(store *dkvsStore, snapshot *accountManagementSyncSnapshot, failedKeys map[string]bool) error {
	if snapshot.profile.StorageMode != AccountStorageTemporary {
		return nil
	}
	height, known := store.manager.verificationHeight()
	if !known {
		return ErrDKVSVerificationHeightRequired
	}
	strict := store.accountRenewal != nil
	if strict {
		if !store.accountRenewal.matches(store) {
			return errAccountRenewalFullSync
		}
		height = store.accountRenewal.height
	}
	p.mutex.RLock()
	// Sync may already have imported a new wallet catalog. Renewal uses
	// current confirmed rows and pins the recovery target, not the catalog.
	profile := p.accountProfile
	if profile == nil || !profile.RecoveryConfigured || profile.Activation != nil ||
		p.dkvs != store.manager || _chain != snapshot.network ||
		profile.AccountID != snapshot.profile.AccountID || profile.RootFingerprint != snapshot.profile.RootFingerprint ||
		profile.Location != snapshot.profile.Location || profile.PackageID != snapshot.profile.PackageID ||
		profile.StorageMode != snapshot.profile.StorageMode || profile.RecordTTL != snapshot.profile.RecordTTL ||
		profile.AutopayContract != snapshot.profile.AutopayContract ||
		p.accountPassword != snapshot.password || !bytes.Equal(p.accountSecret, snapshot.secret) {
		p.mutex.RUnlock()
		return errAccountSnapshotChanged
	}
	client, err := store.manager.primaryClient()
	if err != nil || client != store.client {
		p.mutex.RUnlock()
		return errAccountSnapshotChanged
	}
	if strict && (profile.InitialBackupPending || len(profile.Pending) != 0 ||
		!store.manager.scopeReady(p.accountWriteScopeLocked())) {
		p.mutex.RUnlock()
		return errAccountRenewalFullSync
	}
	controls, err := p.accountControlKeysLocked()
	if err != nil {
		p.mutex.RUnlock()
		return err
	}
	values, err := p.listAccountLocal(snapshot.profile.AccountID)
	var deletedEntries map[string]account.ManagedEntry
	if strict && err == nil {
		deletedEntries = p.confirmedAccountDeletions(values)
	}
	p.mutex.RUnlock()
	if err != nil {
		return err
	}
	if strict {
		outbox, err := newDKVSReplicaStore(p.db).LoadOutbox(store.client.replicaNamespace)
		if err != nil || len(outbox) != 0 {
			return errAccountRenewalFullSync
		}
	}
	var failures []error
	var next uint64
	var dueRows []*accountLocalKV
	for _, value := range values {
		if value.Provider == "account" && !controls[value.Key] {
			continue
		}
		if value.Deleted {
			if strict && (failedKeys[value.Key] || !store.accountDeletionComplete(value, deletedEntries)) {
				return errAccountRenewalFullSync
			}
			// The directory keeps its tombstone. A reclaimed module/blob
			// has no data or lease to renew.
			continue
		}
		if failedKeys[value.Key] || value.Restoring || value.Conflict || hasRGB11ManualReview(value) || strict && value.LastError != "" ||
			value.Generation != value.Confirmed || !accountStorageConfirmed(value, &snapshot.profile) {
			if strict {
				return errAccountRenewalFullSync
			}
			continue
		}
		record := value.Baseline
		if !bytes.Equal(value.Value, record.Value) || dkvsindexer.RecordExpiryHeight(record) <= height {
			if strict {
				return errAccountRenewalFullSync
			}
			continue
		}
		due := accountRecordRenewAt(value)
		if due > height {
			next = earliestAccountRenewal(next, due)
			continue
		}
		if strict {
			remote, err := store.getConfirmedVerified(value.Key, dkvsindexer.RecordVerificationOptions{})
			if err != nil || !sameConfirmedAccountRecord(value, remote, &snapshot.profile) {
				return errAccountRenewalFullSync
			}
		}
		dueRows = append(dueRows, value)
	}
	if strict && len(dueRows) != 0 {
		// Reuse only a Watch mapping verified at or above the timer's pinned
		// height. A behind/uncovered view keeps the original direct check.
		binding := *store
		binding.accountWatch = nil
		view := store.manager.captureAccountWatchView(store.client, newDKVSReplicaStore(p.db))
		if view != nil && view.accountID == snapshot.profile.AccountID && view.generation == snapshot.generation &&
			view.endpoint == store.accountRenewal.config.EndpointID {
			key, keyErr := dkvsindexer.AccountMappingKey(GetChainParam().Name, snapshot.root.GetAddress())
			prefix, _, prefixErr := dkvsManagedPathForKey(key)
			part := view.parts[prefix]
			if keyErr == nil && prefixErr == nil && part.meta != nil && part.meta.ViewHeight >= height {
				binding.accountWatch = view
			}
		}
		err := verifyAccountBinding(store.readCtx, &binding, snapshot.root, p.rootMessageNode(snapshot.root), store.accountRenewal.config.EndpointID)
		if err != nil {
			return err
		}
	}
	for _, value := range dueRows {
		if err := p.sendAccountValue(store, value, snapshot.root, snapshot.profile, true); err != nil {
			if err = p.stopAccountDB(err); accountSyncInterrupted(err) {
				return err
			}
			if value.Provider != "account" {
				err = &accountModuleError{provider: value.Provider, scope: value.Scope, cause: err}
			}
			failures = append(failures, err)
			next = earliestAccountRenewal(next, height+1)
			continue
		}
		// The accepted lease is read from the durable business ACK. A
		// successful call can also mean no extension, so never guess it.
		p.mutex.RLock()
		live, readErr := p.readAccountLocal(value.AccountID, value.Provider, value.Scope)
		p.mutex.RUnlock()
		if readErr != nil {
			return readErr
		}
		due := height + 1
		if live != nil && live.Key == value.Key && live.Generation == value.Generation &&
			live.Captured == value.Captured && live.Confirmed == value.Confirmed &&
			live.Baseline != nil && live.Baseline.Seq > value.Baseline.Seq &&
			bytes.Equal(live.Value, value.Value) && bytes.Equal(live.Baseline.Value, value.Value) &&
			dkvsindexer.RecordExpiryHeight(live.Baseline) > dkvsindexer.RecordExpiryHeight(value.Baseline) {
			due = max(due, accountRecordRenewAt(live))
		}
		next = earliestAccountRenewal(next, due)
	}

	if next != 0 && store.manager.workerRunning() {
		p.scheduleFreeAccountRenewal(store, snapshot.profile.AccountID, height, next)
	}
	return errors.Join(failures...)
}

func accountRecordRenewAt(value *accountLocalKV) uint64 {
	record := value.Baseline
	return max(record.IssueHeight+1, dkvsindexer.RecordExpiryHeight(record)-max(uint64(1), record.TTL/4))
}

var errAccountRenewalFullSync = errors.New("renewal requires complete account reconciliation")

// A timed probe is evidence for this exact source/run only. It is not a new
// authorization and must not survive a replacement client or endpoint.
type accountRenewalEndpoint struct {
	manager *dkvsManager
	client  *SatsNetDKVSClient
	run     chan struct{}
	config  *dkvsindexer.ClientConfig
	height  uint64
}

func (e *accountRenewalEndpoint) matches(store *dkvsStore) bool {
	if e == nil || store == nil || e.manager != store.manager || e.client != store.client || e.config == nil {
		return false
	}
	e.manager.mu.Lock()
	sameRun := e.manager.done == e.run && !e.manager.stopping
	e.manager.mu.Unlock()
	primary, err := e.manager.primaryClient()
	if err != nil || !sameRun || primary != e.client {
		return false
	}
	e.client.endpointMu.RLock()
	endpoint := e.client.endpointID
	e.client.endpointMu.RUnlock()
	return endpoint != "" && endpoint == e.config.EndpointID
}

func (p *Manager) renewDueFreeAccount(ctx context.Context, store *dkvsStore, accountID string) error {
	err := p.runAccountOperation(ctx, func() error {
		p.mutex.RLock()
		snapshot, _, err := p.captureAccountManagementSyncSnapshotBaseLocked()
		p.mutex.RUnlock()
		if err != nil {
			return err
		}
		if snapshot == nil {
			return nil
		}
		defer zeroBytes(snapshot.secret)
		if snapshot.profile.AccountID != accountID || snapshot.profile.StorageMode != AccountStorageTemporary {
			return nil
		}
		return p.renewAccountCache(store, snapshot, nil)
	})
	if errors.Is(err, errAccountRenewalFullSync) || errors.Is(err, errWalletBaselineChanged) || isDKVSRebaseError(err) {
		// Uncertain/moved/expired records retain full synchronization. Reuse
		// only the config already fetched from this exact source in this run.
		return p.refreshAccountServiceWithEvidence(ctx, false, nil, store.accountRenewal)
	}
	return p.stopAccountDB(err)
}

func earliestAccountRenewal(previous, candidate uint64) uint64 {
	if previous == 0 {
		return candidate
	}
	return min(previous, candidate)
}

const freeAccountRenewalJob = "account-free-renewal"

func freeAccountRenewalDelay(height, target uint64) time.Duration {
	// A timer is only a wake hint, never a verification height. Use the
	// fastest configured cadence as a conservative pacing estimate.
	const blockHint, maximum = 2 * time.Second, time.Hour
	if target <= height {
		return 20 * time.Second
	}
	return max(20*time.Second, time.Duration(min(target-height, uint64(maximum/blockHint)))*blockHint)
}

func (p *Manager) scheduleFreeAccountRenewal(store *dkvsStore, accountID string, height, target uint64) {
	m := store.manager
	store.client.endpointMu.RLock()
	endpoint := store.client.endpointID
	store.client.endpointMu.RUnlock()
	if endpoint == "" {
		return
	}
	m.scheduleAt(freeAccountRenewalJob, time.Now().Add(freeAccountRenewalDelay(height, target)), func(current *dkvsStore) error {
		m.mu.Lock()
		replaced := m.jobs[freeAccountRenewalJob] != nil
		m.mu.Unlock()
		if replaced {
			return nil
		}
		p.mutex.RLock()
		profile := p.accountProfile
		sameAccount := p.dkvs == m && profile != nil && profile.AccountID == accountID && profile.RecoveryConfigured &&
			profile.Activation == nil && profile.StorageMode == AccountStorageTemporary && p.accountDiscoveryUnlockedLocked()
		p.mutex.RUnlock()
		if !sameAccount || current.client != store.client {
			return nil
		}
		if err := p.accountDBFailure(); err != nil {
			return err
		}
		ctx := m.requestContext()
		m.mu.Lock()
		run := m.done
		m.mu.Unlock()
		// An advancing, qualified Watch view can defer an early timer without
		// any network request. A stale/unavailable view cannot defer forever;
		// a due renewal still gets authoritative height and node identity.
		if observed, known := m.endpointVerificationHeight(); known && observed > height && observed < target &&
			m.scopeReady(m.sessionKey(current.client, "write")) {
			current.client.endpointMu.RLock()
			sameEndpoint := current.client.endpointID == endpoint
			current.client.endpointMu.RUnlock()
			if sameEndpoint {
				p.scheduleFreeAccountRenewal(current, accountID, observed, target)
				return nil
			}
		}
		// Keep the startup configuration; fresh height and the endpoint-bound
		// signed record and CAS checks are still required for renewal.
		config, err := m.cachedSubscriptionConfig(ctx, current.client)
		if err != nil {
			return err
		}
		if config.EndpointID != endpoint {
			return dkvsindexer.ErrEndpointMismatch
		}
		actual, bound, err := m.pinnedEndpointHeight(ctx, current.client, endpoint)
		if err != nil {
			return err
		}
		if !bound {
			return ErrDKVSVerificationHeightRequired
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		primary, err := m.primaryClient()
		if err != nil {
			return err
		}
		if primary != current.client {
			return nil
		}
		known, _ := m.endpointVerificationHeight()
		if actual < target || actual < known {
			// Never renew using an estimated or pre-reorg height.
			p.scheduleFreeAccountRenewal(current, accountID, actual, target)
			return nil
		}
		m.observeEndpointVerificationHeight(actual)
		renewal := *current
		renewal.readCtx = ctx
		renewal.accountRenewal = &accountRenewalEndpoint{manager: m, client: current.client,
			run: run, config: config, height: actual}
		return p.renewDueFreeAccount(ctx, &renewal, accountID)
	})
}

// Equal content can still need a storage-policy migration. Reuse the exact
// observed ciphertext and baseline through the existing signed CAS sender.
func (p *Manager) confirmAccountValue(store *dkvsStore, snapshot *accountManagementSyncSnapshot,
	value *accountLocalKV, remote *dkvsValue) error {
	if accountRecordMatchesStorage(remote, &snapshot.profile) {
		return p.recordAccountEffect(value, remote)
	}
	value, err := p.setAccountBaseline(value, remote)
	if err != nil {
		return err
	}
	return p.publishAccountValue(store, value, snapshot.root, snapshot.profile)
}

// recordAccountEffect confirms equal content observed at the current service.
// It does not claim that an older request completed, and never clears N+1.
func (p *Manager) recordAccountEffect(value *accountLocalKV, remote *dkvsValue) error {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.accountProfile == nil || p.accountProfile.AccountID != value.AccountID ||
		remote == nil || remote.record == nil || !bytes.Equal(value.Value, remote.Value) {
		return errAccountSnapshotChanged
	}
	live, err := p.readAccountLocal(value.AccountID, value.Provider, value.Scope)
	if err != nil || live == nil {
		if err != nil {
			return err
		}
		return errAccountSnapshotChanged
	}
	if live.Generation < value.Captured {
		return errAccountSnapshotChanged
	}
	// Nothing can be acknowledged or cleared by the same verified record.
	// Avoid scanning the account again to save an unchanged receipt.
	if p.accountDBFailure() == nil && p.accountProfile.RecoveryConfigured && p.accountProfile.Activation == nil &&
		!p.accountProfile.InitialBackupPending && len(p.accountProfile.Pending) == 0 && live.Generation != 0 &&
		live.Generation == value.Captured && live.Captured == live.Generation && live.Confirmed == live.Generation &&
		!live.Restoring && !live.Deleted && !live.Conflict && live.LastError == "" && len(live.ConflictValue) == 0 &&
		live.Baseline != nil && bytes.Equal(live.Value, remote.Value) &&
		dkvsindexer.RecordHash(live.Baseline) == dkvsindexer.RecordHash(remote.record) {
		return nil
	}
	if live.Baseline != nil && (remote.record.Seq < live.Baseline.Seq ||
		remote.record.Seq == live.Baseline.Seq && dkvsindexer.RecordHash(remote.record) != dkvsindexer.RecordHash(live.Baseline)) {
		Log.Warningf("account baseline diagnostic: at_ns=%d manager=%d branch=record-effect key_tag=%s scope_tag=%s generation=%d captured=%d confirmed=%d before_seq=%d after_seq=%d before_record_tag=%s after_record_tag=%s",
			time.Now().UnixNano(), p.debugID, accountTraceScope(live.Key), accountTraceScope(live.Scope),
			live.Generation, live.Captured, live.Confirmed, live.Baseline.Seq, remote.record.Seq,
			accountTraceScope(dkvsindexer.RecordHash(live.Baseline).String()), accountTraceScope(dkvsindexer.RecordHash(remote.record).String()))
	}
	live.Baseline = cloneDKVSRecord(remote.record)
	if live.Confirmed < value.Captured {
		live.Confirmed = value.Captured
	}
	if live.Generation == value.Captured && !hasRGB11ManualReview(live) {
		live.LastError = ""
		live.Conflict, live.ConflictValue = false, nil
	}
	return p.saveAccountReceipt(live)
}

// Update only the baseline of the exact captured generation. Never write an
// earlier struct over a business StageChange that committed N+1 meanwhile.
func (p *Manager) setAccountBaseline(value *accountLocalKV, remote *dkvsValue) (*accountLocalKV, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	live, err := p.readAccountLocal(value.AccountID, value.Provider, value.Scope)
	if err != nil {
		return nil, err
	}
	if live == nil || live.Generation != value.Generation || live.Captured != value.Captured {
		return nil, errAccountSnapshotChanged
	}
	if live.Baseline != nil && remote != nil && remote.record != nil &&
		(remote.record.Seq < live.Baseline.Seq || remote.record.Seq == live.Baseline.Seq &&
			dkvsindexer.RecordHash(remote.record) != dkvsindexer.RecordHash(live.Baseline)) {
		Log.Warningf("account baseline diagnostic: at_ns=%d manager=%d branch=set-baseline key_tag=%s scope_tag=%s generation=%d captured=%d confirmed=%d before_seq=%d after_seq=%d before_record_tag=%s after_record_tag=%s",
			time.Now().UnixNano(), p.debugID, accountTraceScope(live.Key), accountTraceScope(live.Scope),
			live.Generation, live.Captured, live.Confirmed, live.Baseline.Seq, remote.record.Seq,
			accountTraceScope(dkvsindexer.RecordHash(live.Baseline).String()), accountTraceScope(dkvsindexer.RecordHash(remote.record).String()))
	}
	live.Baseline = nil
	if remote != nil {
		live.Baseline = cloneDKVSRecord(remote.record)
	}
	if err := p.writeAccountLocal(nil, live); err != nil {
		return nil, err
	}
	return live, nil
}
