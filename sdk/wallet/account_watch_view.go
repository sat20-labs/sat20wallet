package wallet

import (
	"bytes"
	"context"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// The subscription worker has checked and atomically installed this
// collection vector. Reuse it for one Watch notification or local upload
// only; never use it to qualify a new session.
type accountWatchView struct {
	manager    *dkvsManager
	client     *SatsNetDKVSClient
	run        chan struct{}
	scope      string
	endpoint   string
	write      *byte
	receive    *dkvsJointReceive
	accountID  string
	generation uint64
	startup    bool
	parts      map[string]accountControlVersion
}

// Capture a currently qualified replica, after Watch installation or before
// a queued local upload. Each use rechecks the captured vector, ACK and grant;
// no version from an older endpoint or cursor is inferred.
func (m *dkvsManager) captureAccountWatchView(client *SatsNetDKVSClient, replica *dkvsReplicaStore) *accountWatchView {
	return m.captureAccountReplicaView(client, replica, false)
}

// A startup task can consume a replica just installed by the subscription
// worker before its own account grant exists. The account import/restore
// gates, including when to publish that grant, still run in the baseline.
func (m *dkvsManager) captureAccountReplicaView(client *SatsNetDKVSClient, replica *dkvsReplicaStore, startup bool) *accountWatchView {
	p := m.owner
	p.mutex.RLock()
	profile := p.accountProfile
	if p.dkvs != m || profile == nil || !profile.RecoveryConfigured || profile.Activation != nil ||
		profile.InitialBackupPending || !p.accountDiscoveryUnlockedLocked() ||
		(!startup && !m.scopeReady(p.accountWriteScopeLocked())) {
		p.mutex.RUnlock()
		return nil
	}
	accountID, generation := profile.AccountID, p.accountGeneration
	p.mutex.RUnlock()
	scope := m.sessionKey(client, "write")
	m.mu.Lock()
	run, write, receive := m.done, m.ready[scope], m.jointReceive
	m.mu.Unlock()
	if run == nil || write == nil || receive == nil || receive.run != run ||
		receive.source != client.RESTClient || receive.scope != scope || receive.namespace != client.replicaNamespace {
		return nil
	}
	prefixes, err := replica.LoadRegisteredPrefixes(client.replicaNamespace)
	if err != nil || len(prefixes) == 0 || len(prefixes) != len(receive.parts) {
		return nil
	}
	state, err := replica.LoadSubscriptionState(client.replicaNamespace)
	if err != nil || !prefixStateReady(state, prefixes) {
		return nil
	}
	view := &accountWatchView{manager: m, client: client, run: run, scope: scope, write: write,
		receive: receive, endpoint: state.EndpointID, accountID: accountID, generation: generation, startup: startup,
		parts: make(map[string]accountControlVersion, len(prefixes))}
	for _, prefix := range prefixes {
		verified, ok := receive.parts[prefix]
		if !ok {
			return nil
		}
		meta, err := replica.LoadActiveMeta(client.replicaNamespace, dkvsindexer.ActiveScope{Prefix: prefix})
		if err != nil || meta.EndpointID != state.EndpointID || state.Generations[prefix] != meta.Generation ||
			!sameDKVSActiveMeta(verified, *meta) {
			return nil
		}
		ack, err := replica.AckGeneration(client.replicaNamespace, prefix, meta.EndpointID)
		if err != nil || ack > meta.Generation {
			return nil
		}
		view.parts[prefix] = accountControlVersion{meta: meta, ack: ack}
	}
	if !view.current(&dkvsStore{manager: m, client: client}) {
		return nil
	}
	return view
}

func (v *accountWatchView) current(s *dkvsStore) bool {
	if v == nil || s == nil || v.manager != s.manager || v.client != s.client ||
		s.manager.sessionKey(s.client, "write") != v.scope {
		return false
	}
	m := v.manager
	m.mu.Lock()
	valid := m.done == v.run && !m.stopping && m.ready[v.scope] == v.write && m.jointReceive == v.receive
	m.mu.Unlock()
	if !valid || (s.readCtx != nil && s.readCtx.Err() != nil) {
		return false
	}
	client, err := m.primaryClient()
	return err == nil && client == s.client
}

func (s *dkvsStore) watchCovers(keys ...string) bool {
	if !s.accountWatch.current(s) {
		return false
	}
	for _, key := range keys {
		prefix, _, err := dkvsManagedPathForKey(key)
		if err != nil {
			return false
		}
		previous, ok := s.accountWatch.parts[prefix]
		if !ok {
			return false
		}
		current, err := s.accountControlVersion(key)
		if err != nil || !previous.matches(current) {
			return false
		}
	}
	return s.accountWatch.current(s)
}

// Control readers require live records. Module reconciliation can separately
// consume absence proved by a complete, current view.
func (s *dkvsStore) watchRecords(keys ...string) (map[string]*dkvsValue, bool) {
	return s.readWatchRecords(false, keys...)
}

func (s *dkvsStore) readWatchRecords(moduleRead bool, keys ...string) (map[string]*dkvsValue, bool) {
	if !s.watchCovers(keys...) || s.manager.requireOnlineGroup(s.client, keys) != nil {
		return nil, false
	}
	records, err := newDKVSReplicaStore(s.manager.owner.db).ReadSnapshot(s.client.replicaNamespace, keys)
	if err != nil {
		return nil, false
	}
	values := make(map[string]*dkvsValue, len(keys))
	for _, key := range keys {
		record := records[key]
		if record == nil {
			// A complete, current collection view also proves absence.
			// Only module reconciliation may consume it; cold restore and
			// control-key validation continue to require live records.
			if !moduleRead || !s.moduleAbsenceAtCurrentHeight(key) {
				return nil, false
			}
			values[key] = nil
			continue
		}
		if dkvsindexer.IsTombstone(record.Flags) {
			return nil, false
		}
		value, err := s.verifiedValue(record, key, dkvsindexer.RecordVerificationOptions{})
		if err != nil {
			return nil, false
		}
		values[key] = value
	}
	return values, s.watchCovers(keys...)
}

func (s *dkvsStore) moduleAbsenceAtCurrentHeight(key string) bool {
	prefix, _, err := dkvsManagedPathForKey(key)
	if err != nil || s.accountWatch == nil || s.accountWatch.startup {
		return false
	}
	part, ok := s.accountWatch.parts[prefix]
	height, known := s.manager.endpointVerificationHeight()
	// A record that was absent because of expiry can become live after
	// rollback. Do not use an absence from a later height in that case.
	return ok && known && part.meta != nil && height >= part.meta.ViewHeight
}

func (s *dkvsStore) prefetchModuleRecords(entries []account.ManagedEntry) {
	s.moduleSnapshot = nil
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.Deleted {
			keys = append(keys, entry.Key)
		}
	}
	if len(keys) > 0 {
		if records, ok := s.readWatchRecords(true, keys...); ok {
			s.moduleSnapshot = records
		}
	}
}

func (s *dkvsStore) watchModuleRecord(key string) (*dkvsValue, bool) {
	if value, ok := s.moduleSnapshot[key]; ok && s.watchCovers(key) &&
		(value != nil || s.moduleAbsenceAtCurrentHeight(key)) {
		if value == nil {
			return nil, true
		}
		// The trusted height can change without a new collection version.
		if value, err := s.verifiedValue(value.record, key, dkvsindexer.RecordVerificationOptions{}); err == nil && s.watchCovers(key) {
			return value, true
		}
	}
	values, ok := s.watchRecords(key)
	return values[key], ok
}

func accountWatchedKeys(accountID string, changes []string) []string {
	if accountID == "" {
		return nil
	}
	var relevant []string
	for _, key := range changes {
		target, err := dkvsindexer.CollectionPathForKey(key)
		if err != nil {
			continue
		}
		parsed, err := dkvsindexer.ParsePrefix(target)
		if err == nil && len(parsed.Segments) >= 2 && parsed.Segments[0] == accountID &&
			(parsed.Namespace == "blob" || parsed.Namespace == "personal" && parsed.Segments[1] == "account") {
			relevant = append(relevant, key)
		}
	}
	return relevant
}

func (p *Manager) scheduleAccountWatchSync(changes []string, view *accountWatchView) {
	m := p.dkvs
	if m == nil || p.IsServerMode() || p.accountDBFailure() != nil {
		return
	}
	keys := accountWatchedKeys(p.rootDKVSAccountID(), changes)
	if len(keys) == 0 {
		return
	}
	job := func(store *dkvsStore) error {
		ctx := m.requestContext()
		evidence := view
		if evidence == nil || !evidence.current(store) {
			// A normal startup receive also emits notifications. By the time
			// that job runs the installed group may already have been applied.
			evidence = m.captureAccountWatchView(store.client, newDKVSReplicaStore(p.db))
		}
		if !evidence.current(store) {
			return p.refreshAccountService(ctx, false)
		}
		copy := *store
		copy.accountWatch = evidence
		if p.accountWatchEcho(ctx, &copy, keys) {
			return nil
		}
		p.mutex.RLock()
		profile := p.accountProfile
		valid := profile != nil && profile.AccountID == evidence.accountID && p.accountGeneration == evidence.generation &&
			!profile.InitialBackupPending && profile.Activation == nil && len(profile.Pending) == 0 &&
			p.dkvs.scopeReady(p.accountWriteScopeLocked())
		p.mutex.RUnlock()
		if !valid {
			return p.refreshAccountService(ctx, false)
		}
		return p.refreshAccountServiceFromWatch(ctx, false, evidence)
	}
	m.mu.Lock()
	if _, pending := m.jobs[accountManagedStateJobID]; pending {
		// Merge every notification through account management, even without
		// a Watch view. A full pass covers the pending and newly changed keys.
		m.mu.Unlock()
		p.requestAccountSync()
		return
	}
	m.jobs[accountManagedStateJobID] = job
	delete(m.jobDue, accountManagedStateJobID)
	delete(m.jobDeadline, accountManagedStateJobID)
	m.mu.Unlock()
	m.wakeSync()
}

// An already-confirmed exact receipt has no business work to replay. A change
// from another device, a pending publish/recovery, or uncertain provenance all
// fall through to synchronization without modifying or clearing any intent.
func (p *Manager) accountWatchEcho(ctx context.Context, store *dkvsStore, keys []string) bool {
	if len(keys) == 0 || !store.accountWatch.current(store) {
		return false
	}
	p.mutex.RLock()
	var notices map[string][]accountSyncNotice
	defer func() {
		p.mutex.RUnlock()
		p.notifyAccountScopes(ctx, notices)
	}()
	profile := p.accountProfile
	if p.dkvs != store.manager || profile == nil || profile.AccountID != store.accountWatch.accountID ||
		p.accountGeneration != store.accountWatch.generation || !profile.RecoveryConfigured ||
		profile.Activation != nil || profile.InitialBackupPending || len(profile.Pending) != 0 ||
		!p.accountDiscoveryUnlockedLocked() || !p.dkvs.scopeReady(p.accountWriteScopeLocked()) ||
		len(accountWatchedKeys(profile.AccountID, keys)) != len(keys) {
		return false
	}
	outbox, err := newDKVSReplicaStore(p.db).LoadOutbox(store.client.replicaNamespace)
	if err != nil || len(outbox) != 0 {
		return false
	}
	rows, err := p.listAccountLocal(profile.AccountID)
	if err != nil {
		return false
	}
	deletedEntries := p.confirmedAccountDeletions(rows)
	byKey := make(map[string]*accountLocalKV, len(rows))
	for _, row := range rows {
		// A historical, already reclaimed blob cannot make every later
		// positive receipt look dirty. An incomplete deletion still can.
		if row.Deleted {
			if !store.accountDeletionComplete(row, deletedEntries) {
				return false
			}
		} else if row.Restoring || row.Conflict || row.LastError != "" || row.Generation != row.Confirmed {
			return false
		}
		byKey[row.Key] = row
	}
	liveKeys := make([]string, 0, len(keys))
	for _, key := range keys {
		row := byKey[key]
		if row == nil {
			return false
		}
		if !row.Deleted {
			liveKeys = append(liveKeys, key)
		}
	}
	var records map[string]*dkvsValue
	if len(liveKeys) != 0 {
		var ok bool
		records, ok = store.watchRecords(liveKeys...)
		if !ok {
			return false
		}
		for _, key := range liveKeys {
			if !sameConfirmedAccountRecord(byKey[key], records[key], profile) {
				return false
			}
		}
	}
	if !store.watchCovers(keys...) {
		return false
	}
	echoes := p.takeAccountEchoLocked(ctx, store, liveKeys, byKey, records)
	if p.needsRGB11WatchSync(liveKeys, byKey, echoes[rgb11AccountManagedProviderID]) {
		return false
	}
	notices = echoes
	return true
}

// A first backup can be acknowledged before Watch sees the new record.
// If the cold scope still needs its alignment notice, let the normal sync
// verify the whole batch before notifying any observer. Caller holds p.mutex.
func (p *Manager) needsRGB11WatchSync(keys []string, rows map[string]*accountLocalKV, echoes []accountSyncNotice) bool {
	if p.rgbManager == nil || p.rgbManager.scopeStates == nil ||
		!p.rgbManager.scopeStates.hasColdStartup(rgb11ColdAwaitAccount) {
		return false
	}
	missing := make(map[string]bool)
	for _, key := range keys {
		if row := rows[key]; row.Provider == rgb11AccountManagedProviderID {
			missing[row.Scope] = true
		}
	}
	for _, notice := range echoes {
		delete(missing, notice.scope)
	}
	if len(missing) == 0 {
		return false
	}
	catalog, err := p.accountManagedCatalogLocked()
	if err != nil {
		return true
	}
	for _, scope := range catalog.Scopes {
		if !missing[scope.ID()] {
			continue
		}
		key := rgb11StorageScope(scope.WalletID, scope.AccountIndex)
		if p.rgbManager.scopeStates.load(key).coldStartup == rgb11ColdAwaitAccount {
			return true
		}
	}
	return false
}

func sameConfirmedAccountRecord(row *accountLocalKV, remote *dkvsValue, profile *accountManagementProfile) bool {
	return row != nil && remote != nil && remote.record != nil && row.Baseline != nil &&
		row.Key == remote.Key && row.Generation != 0 && row.Generation == row.Confirmed && row.Generation == row.Captured &&
		!row.Deleted && !row.Restoring && !row.Conflict && row.LastError == "" && len(row.ConflictValue) == 0 &&
		bytes.Equal(row.Value, remote.Value) && accountRecordMatchesStorage(remote, profile) &&
		dkvsindexer.RecordHash(row.Baseline) == dkvsindexer.RecordHash(remote.record)
}

// The root's subscribed mapping is part of the same verified group. Keep the
// same authority checks as a direct binding read, with the original path as
// fallback when the snapshot can't prove the exact mapping.
func verifyAccountBindingFromWatch(ctx context.Context, store *dkvsStore, rootAddress, accountID, coreID string) bool {
	if store.accountWatch == nil || ctx != nil && ctx.Err() != nil {
		return false
	}
	key, err := dkvsindexer.AccountMappingKey(GetChainParam().Name, rootAddress)
	if err != nil {
		return false
	}
	records, ok := store.watchRecords(key)
	if !ok {
		return false
	}
	_, _, descriptor, err := dkvsindexer.ValidateAccountMappingBindingRecord(records[key].record)
	return err == nil && descriptor.AccountID == accountID && descriptor.CoreNodeID == coreID &&
		store.accountWatch.endpoint == coreID
}
