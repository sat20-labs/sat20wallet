package wallet

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	indexercommon "github.com/sat20-labs/indexer/common"
	dkvscore "github.com/sat20-labs/sat20wallet/sdk/wallet/dkvs"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

const (
	dkvsIdleSyncInterval = time.Minute
	dkvsSyncRetryDelay   = 5 * time.Second
)

var ErrDKVSPathNotSynced = errors.New("DKVS managed path is not synchronized")

var errDKVSActivePageChanged = errors.New("DKVS active prefix changed during page collection")

func (p *Manager) dkvsReplicaNamespace() string {
	if p == nil || p.cfg == nil {
		return ""
	}
	return strings.Join([]string{p.cfg.Env, p.cfg.Chain}, ":")
}
func (p *Manager) dkvsReplicaNamespaceFor(_, _, _ string) string { return p.dkvsReplicaNamespace() }

func (m *dkvsManager) desiredPrefixes(store *dkvsReplicaStore, namespace string) ([]string, error) {
	persisted, err := store.LoadRegisteredPrefixes(namespace)
	if err != nil && !errors.Is(err, indexercommon.ErrKeyNotFound) {
		return nil, err
	}
	m.mu.Lock()
	memory := make([]string, 0, len(m.paths))
	for prefix := range m.paths {
		memory = append(memory, prefix)
	}
	m.mu.Unlock()
	prefixes, err := mergeSubscriptionPrefixes(persisted, memory)
	if err != nil {
		return nil, err
	}
	if !sameStringList(persisted, prefixes) {
		if err := store.PersistRegisteredPrefixes(namespace, prefixes); err != nil {
			return nil, err
		}
		m.invalidateJointReceiveForPrefixes(namespace, prefixes)
	}
	return prefixes, nil
}

func (m *dkvsManager) subscriptionEndpointConfig(ctx context.Context, client *SatsNetDKVSClient) (*dkvsindexer.ClientConfig, error) {
	if client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	config, err := client.fetchDKVSClientConfigContext(ctx)
	if err != nil {
		return nil, err
	}
	if config == nil || strings.TrimSpace(config.EndpointID) == "" {
		return nil, dkvsindexer.ErrStaleEndpoint
	}
	return config, nil
}

func (m *dkvsManager) validateSubscriptionEndpointSwitch(store *dkvsReplicaStore, namespace string,
	state *DKVSSubscriptionState, config *dkvsindexer.ClientConfig) error {
	if state == nil || state.EndpointID == "" || config == nil || state.EndpointID == config.EndpointID {
		return nil
	}
	active, err := store.HasActiveFreeLocal(namespace)
	if err != nil {
		return err
	}
	pending, err := store.PendingFreeLocalOutbox(namespace)
	if err != nil {
		return err
	}
	if active || pending {
		return dkvsindexer.ErrLocalOnlyEndpointMismatch
	}
	// A new source requires an explicit source/baseline decision. A larger
	// counter on another endpoint never authorizes destructive replacement.
	return dkvsindexer.ErrEndpointMismatch
}

func prefixStateReady(state *DKVSSubscriptionState, prefixes []string) bool {
	if state == nil || (state.Status != DKVSSubscriptionReady && state.Status != DKVSSubscriptionOfflineReady) || state.EndpointID == "" || !sameStringList(state.Prefixes, prefixes) {
		return false
	}
	for _, prefix := range prefixes {
		if _, found := state.Generations[prefix]; !found {
			return false
		}
	}
	return true
}

func (m *dkvsManager) syncManagedPrefixes(client *SatsNetDKVSClient, store *dkvsReplicaStore, prefixes []string, force bool) (changed []string, err error) {
	return m.syncPrefixSet(client.requestCtx, client, store, prefixes, force, true, nil, 0)
}

// Group receiving retains the existing subscription-wide publication check.
// A targeted Refresh/SyncCurrent only installs the explicitly requested set.
func (m *dkvsManager) syncPrefixSet(caller context.Context, client *SatsNetDKVSClient, store *dkvsReplicaStore, prefixes []string,
	force, expand bool, first *dkvsindexer.ActivePage, firstAfter uint64) (changed []string, err error) {
	if m == nil || client == nil || store == nil || len(prefixes) == 0 {
		return nil, ErrDKVSPathNotSynced
	}
	prefixes, err = normalizeWalletSubscriptionPrefixes(prefixes)
	if err != nil {
		return nil, err
	}
	ctx := caller
	if ctx == nil {
		ctx = m.requestContext()
	}
	m.mu.Lock()
	run := m.done
	m.mu.Unlock()
	wasWritable := m.scopeReady(m.sessionKey(client, "write"))
	defer func() {
		if caller != nil && caller.Err() != nil {
			return
		}
		if err != nil {
			m.markNotReady(m.sessionKey(client, "write"))
		}
		if errors.Is(err, dkvsindexer.ErrEndpointMismatch) {
			// Retain the more specific warning for saved node-local data;
			// the replacement endpoint need not be queried to identify it.
			if active, lookupErr := store.HasActiveFreeLocal(client.replicaNamespace); lookupErr != nil {
				err = errors.Join(err, lookupErr)
			} else if active {
				err = errors.Join(err, dkvsindexer.ErrLocalOnlyEndpointMismatch)
			}
		}
		if err != nil && isDKVSNetworkFailure(err) {
			m.mu.Lock()
			m.rootOnline = nil
			m.mu.Unlock()
			replica := newDKVSReplicaStore(m.owner.db)
			if !m.scopeReady(m.sessionKey(client, "read")) {
				if cacheErr := replica.ValidateActiveCache(client.replicaNamespace); cacheErr != nil {
					err = errors.Join(err, cacheErr)
					return
				}
			}
			if replica.MarkOfflineReady(client.replicaNamespace) == nil {
				m.markReady(m.sessionKey(client, "read"))
			}
		}
	}()
	config, err := m.cachedSubscriptionConfig(ctx, client)
	if err != nil {
		return nil, err
	}
	state, err := store.LoadSubscriptionState(client.replicaNamespace)
	if err != nil && !errors.Is(err, indexercommon.ErrKeyNotFound) {
		return nil, err
	}
	if err := m.validateSubscriptionEndpointSwitch(store, client.replicaNamespace, state, config); err != nil {
		return nil, err
	}
	registered, err := store.LoadRegisteredPrefixes(client.replicaNamespace)
	if err != nil {
		return nil, err
	}
	all, err := mergeSubscriptionPrefixes(registered, prefixes)
	if err != nil {
		return nil, err
	}
	// Refreshing a complete replica does not invalidate its confirmed data.
	// A new prefix set or source still requires the normal initial-sync gate.
	complete := prefixStateReady(state, all) && state.EndpointID == config.EndpointID
	if !complete {
		if err := store.PreparePrefixSync(client.replicaNamespace, config.EndpointID, all, state == nil || state.EndpointID == ""); err != nil {
			return nil, err
		}
		m.invalidateJointReceiveForPrefixes(client.replicaNamespace, all)
	}
	requested := make(map[string]bool, len(prefixes))
	for _, prefix := range prefixes {
		requested[prefix] = true
	}
	targets := prefixes
	if expand {
		targets = all
	}
	var installed []dkvscore.ActiveInstall
	for attempt := 0; attempt < 3; attempt++ {
		watchPage := first
		first = nil // A retry must use a fresh source view, not a consumed Page.
		usedWatchPage := false
		candidates := make([]dkvscore.ActiveInstall, 0, len(targets))
		for _, prefix := range targets {
			scope := dkvsindexer.ActiveScope{Prefix: prefix}
			baseline, e := store.ActiveBaseline(client.replicaNamespace, scope)
			if e != nil {
				return nil, e
			}
			previous, e := store.LoadActiveMeta(client.replicaNamespace, scope)
			if e != nil && !errors.Is(e, indexercommon.ErrKeyNotFound) {
				return nil, e
			}
			var initial *dkvsindexer.ActivePage
			// Unaffected collections need only a metadata read when unchanged.
			// Still include their baseline/root in the atomic publication check.
			if complete && !force && !requested[prefix] && previous != nil {
				page, e := client.GetActivePage(ctx, dkvsindexer.ActiveSyncRequest{Scope: scope, EndpointID: config.EndpointID, After: previous.Generation, PageSize: 1})
				if e != nil {
					return nil, e
				}
				if page.Meta.Generation == previous.Generation && page.Meta.Root == previous.Root && page.Meta.ViewHeight == previous.ViewHeight {
					candidates = append(candidates, dkvscore.ActiveInstall{Baseline: baseline, Meta: page.Meta})
					continue
				}
				initial = page // Reuse a changed sibling's probe instead of downloading it again.
			}
			request := dkvsindexer.ActiveSyncRequest{Scope: scope, EndpointID: config.EndpointID, Full: force || previous == nil}
			if previous != nil {
				request.After = previous.Generation
			}
			if !request.Full && watchPage != nil && dkvsindexer.SameActiveScope(watchPage.Meta.Scope, scope) {
				if previous.Generation >= watchPage.Meta.Generation && previous.Root == watchPage.Meta.Root && previous.ViewHeight >= watchPage.Meta.ViewHeight {
					// A foreground receive already installed this content. The group
					// validation below still checks the current source before commit.
					candidates = append(candidates, dkvscore.ActiveInstall{Baseline: baseline, Meta: *previous})
					continue
				}
				if previous.Generation == firstAfter {
					initial, usedWatchPage = watchPage, true
				}
			}
			meta, records, e := client.collectActivePages(ctx, request, initial)
			if e != nil {
				// Only a stale continuation is a transient receive race. A source
				// rollback on the first page has no verified meta and stays rejected.
				if errors.Is(e, dkvsindexer.ErrStaleGeneration) && meta.EndpointID != "" {
					e = errors.Join(e, errDKVSActivePageChanged)
				}
				if complete && (caller == nil || caller.Err() == nil) && isDKVSNetworkFailure(e) {
					e = errors.Join(e, store.MarkOfflineReady(client.replicaNamespace))
				}
				return nil, e
			}
			candidates = append(candidates, dkvscore.ActiveInstall{Baseline: baseline, Meta: meta, Records: records, Full: request.Full})
		}
		// Collect first, then validate the whole vector. With monotonic source
		// generations this rejects a transaction straddling the collection reads.
		consistent := true
		if len(candidates) > 1 {
			for _, candidate := range candidates {
				page, e := client.GetActivePage(ctx, dkvsindexer.ActiveSyncRequest{Scope: candidate.Meta.Scope, EndpointID: config.EndpointID, After: candidate.Meta.Generation, PageSize: 1})
				if e != nil {
					return nil, e
				}
				if page.Meta.Generation != candidate.Meta.Generation || page.Meta.Root != candidate.Meta.Root || page.Meta.ViewHeight != candidate.Meta.ViewHeight {
					consistent = false
					break
				}
			}
		}
		if !consistent {
			continue
		}
		changed, err = m.installReceivedStates(ctx, store, client.replicaNamespace, candidates)
		if usedWatchPage && errors.Is(err, dkvsindexer.ErrStaleEndpoint) {
			// A foreground ACK may have completed after Watch captured its Page.
			// Discard that response once; fresh reads keep all source/ACK checks.
			continue
		}
		if errors.Is(err, dkvsindexer.ErrPathDiverged) && !force {
			force = true
			continue
		}
		if errors.Is(err, dkvsindexer.ErrConcurrentUpdate) || errors.Is(err, dkvsindexer.ErrStaleGeneration) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, candidate := range candidates {
			m.observeEndpointVerificationHeight(candidate.Meta.ViewHeight)
		}
		installed = candidates
		break
	}
	if err != nil {
		return nil, err
	}
	if installed == nil {
		return nil, dkvsindexer.ErrConcurrentUpdate
	}
	if caller != nil && caller.Err() != nil {
		return changed, caller.Err()
	}

	joint := sameStringList(targets, all)
	if !joint {
		// A partial refresh is not a cold-start/reconnect grant for unreceived
		// subscriptions. The existing background initial sync owns that gate.
		if !wasWritable {
			return changed, nil
		}
		current, loadErr := store.LoadSubscriptionState(client.replicaNamespace)
		if loadErr != nil {
			return changed, loadErr
		}
		for _, prefix := range all {
			if _, found := current.Generations[prefix]; !found {
				return changed, nil
			}
		}
	}
	if err := store.CompletePrefixSync(client.replicaNamespace, config.EndpointID, all); err != nil {
		return changed, err
	}
	m.markReady(m.sessionKey(client, "read"))
	// A continuing online session permits newer local edits while its current
	// request is in flight. Startup/recovery must first reconcile old requests.
	if wasWritable {
		m.markReady(m.sessionKey(client, "write"))
	} else if err := m.grantReconciledWriteSession(client, store); err != nil {
		return changed, err
	}
	if joint {
		m.rememberJointReceive(run, client, installed)
	}
	return changed, nil
}

// Called while the transport coordinator is owned, after verified receiving.
// Read readiness alone is not permission to submit a new recovery-session intent.
func (m *dkvsManager) grantReconciledWriteSession(client *SatsNetDKVSClient, store *dkvsReplicaStore) error {
	entries, err := store.LoadOutbox(client.replicaNamespace)
	if err != nil {
		if errors.Is(err, dkvsindexer.ErrInvalidRecord) || errors.Is(err, dkvsindexer.ErrBatchTooLarge) {
			return err
		}
		return &dkvsLocalOutboxReadError{cause: err}
	}
	// Every unresolved request is checked at the exact dependency boundary by
	// requireWritePaths. A verified online receiver can grant unrelated keys.
	for _, entry := range entries {
		if _, err := dkvsOutboxEntryDependencies(entry); err != nil {
			return err
		}
		switch entry.State {
		case DKVSOutboxPending, DKVSOutboxInflight, DKVSOutboxAcknowledged,
			DKVSOutboxConflict, DKVSOutboxTerminal:
		default:
			return dkvsindexer.ErrInvalidRecord
		}
	}
	if m.scopeReady(m.sessionKey(client, "read")) {
		m.markReady(m.sessionKey(client, "write"))
	}
	return nil
}

func (m *dkvsManager) ensureCurrentSubscription(client *SatsNetDKVSClient) error {
	return m.ensureSubscription(nil, client)
}

func (m *dkvsManager) ensureSubscription(caller context.Context, client *SatsNetDKVSClient) error {
	if m == nil || m.owner == nil || m.owner.db == nil || client == nil {
		return ErrDKVSPathNotSynced
	}
	var changed []string
	err := m.runReadTransport(caller, func() error {
		store := newDKVSReplicaStore(m.owner.db)
		prefixes, err := m.desiredPrefixes(store, client.replicaNamespace)
		if err != nil {
			return err
		}
		if len(prefixes) == 0 {
			return ErrDKVSPathNotSynced
		}
		changed, err = m.syncPrefixSet(caller, client, store, prefixes, false, true, nil, 0)
		return err
	})
	if len(changed) != 0 {
		m.enqueueNotifications(changed)
	}
	return err
}

func (m *dkvsManager) forceCurrentPrefixes(client *SatsNetDKVSClient, prefixes []string) error {
	if m == nil || m.owner == nil || m.owner.db == nil || client == nil {
		return ErrDKVSPathNotSynced
	}
	var changed []string
	err := m.runTransport(func() error {
		var err error
		changed, err = m.syncManagedPrefixes(client, newDKVSReplicaStore(m.owner.db), prefixes, true)
		return err
	})
	if len(changed) != 0 {
		m.enqueueNotifications(changed)
	}
	return err
}

func (m *dkvsManager) refreshRequestedPrefixes(caller context.Context, client *SatsNetDKVSClient, prefixes []string, force bool) error {
	if m == nil || m.owner == nil || m.owner.db == nil || client == nil {
		return ErrDKVSPathNotSynced
	}
	var changed []string
	err := m.runReadTransport(caller, func() error {
		var err error
		changed, err = m.syncPrefixSet(caller, client, newDKVSReplicaStore(m.owner.db), prefixes, force, false, nil, 0)
		return err
	})
	if len(changed) != 0 {
		m.enqueueNotifications(changed)
	}
	return err
}

func notificationTargets(changes []string) []string {
	set := make(map[string]struct{})
	for _, key := range changes {
		if path, err := dkvsindexer.CollectionPathForKey(key); err == nil && path != "" {
			set[path] = struct{}{}
		} else if key != "" {
			set[key] = struct{}{}
		}
	}
	result := make([]string, 0, len(set))
	for target := range set {
		result = append(result, target)
	}
	sort.Strings(result)
	return result
}

func (p *Manager) syncDKVSOnce() (bool, error) {
	didWork, sendErr, receiveErr := p.syncDKVSOnceResult()
	err := errors.Join(receiveErr, sendErr)
	if p != nil && p.dkvs != nil && (p.dkvs.setLastSyncError(err) || didWork || err != nil) {
		p.dkvs.notifyStatusCallback()
	}
	return didWork, err
}

// Submission failures remain visible without deciding whether the confirmed
// replica can receive. Only receiving validates its own endpoint and baseline.
func (p *Manager) syncDKVSOnceResult() (bool, error, error) {
	return p.syncDKVSWork(true)
}

// Background job wakes do not imply a new remote version. Explicit sync keeps
// receiving; startup, registration changes and lost online grants also receive
// before the existing outbox/job work is allowed to resume.
func (p *Manager) syncDKVSWork(receive bool) (bool, error, error) {
	if p == nil || p.dkvs == nil || p.db == nil {
		return false, nil, ErrDKVSPathNotSynced
	}
	if err := p.accountDBFailure(); err != nil {
		return false, nil, err
	}
	var client *SatsNetDKVSClient
	var changed []string
	var submitted bool
	var sendErr error
	localClient, err := p.dkvs.primaryClient()
	if err != nil {
		return false, nil, err
	}
	localErr := p.stopAccountDB(p.finishLocalAccountACKs(localClient))
	if localErr != nil && !accountACKCleanupOnly(localErr) {
		return false, nil, localErr
	}
	err = p.dkvs.runTransport(func() error {
		var err error
		client, err = p.dkvs.primaryClient()
		if err != nil {
			return err
		}
		store := newDKVSReplicaStore(p.db)
		prefixes, err := p.dkvs.desiredPrefixes(store, client.replicaNamespace)
		if err != nil {
			return err
		}
		received := false
		if len(prefixes) != 0 {
			state, stateErr := store.LoadSubscriptionState(client.replicaNamespace)
			if stateErr != nil && !errors.Is(stateErr, indexercommon.ErrKeyNotFound) {
				return stateErr
			}
			if receive || !p.dkvs.scopeReady(p.dkvs.sessionKey(client, "write")) ||
				!p.dkvs.scopeReady(p.dkvs.sessionKey(client, "read")) || !prefixStateReady(state, prefixes) {
				changed, err = p.dkvs.syncManagedPrefixes(client, store, prefixes, false)
				if err != nil {
					return err
				}
				received = true
			}
		}
		submitted, sendErr = p.flushDKVSOutbox(client, store, received)
		if sendErr == nil {
			sendErr = localErr
		}
		if isDKVSOutboxGlobalTransportFailure(sendErr) {
			p.dkvs.invalidateOnlineSession()
		}
		return nil
	})
	if len(changed) != 0 {
		p.dkvs.enqueueNotifications(changed)
	}
	if err != nil {
		return submitted, sendErr, err
	}
	if err := p.stopAccountDB(sendErr); errors.Is(err, ErrAccountDBStopped) {
		return submitted, sendErr, err
	}
	ranJobs, jobErr := p.dkvs.runDueJobs(&dkvsStore{manager: p.dkvs, client: client})
	// Domain tasks retain their own failure/retry state. Their result must not
	// stop the independently validated receiver. Not-yet-due jobs are not work.
	if jobErr != nil {
		sendErr = errors.Join(sendErr, jobErr)
	}
	if err := p.accountDBFailure(); err != nil {
		return submitted || ranJobs, sendErr, err
	}
	mailbox, err := p.pollRootAccountMailboxIfDue(client)
	return submitted || ranJobs || mailbox || len(changed) != 0, errors.Join(sendErr, err), nil
}

func (p *Manager) SubscribeDKVSPrefix(prefix string) error {
	if p == nil || p.db == nil {
		return ErrDKVSPathNotSynced
	}
	manager := p.ensureDKVSManager()
	scope, err := dkvsindexer.NormalizeActiveScope(dkvsindexer.ActiveScope{Prefix: prefix})
	if err != nil {
		return err
	}
	err = manager.runTransport(func() error {
		client, err := manager.primaryClient()
		if err != nil {
			return err
		}
		if err := newDKVSReplicaStore(p.db).AddRegisteredPrefix(client.replicaNamespace, scope.Prefix); err != nil {
			return err
		}
		manager.mu.Lock()
		manager.paths[scope.Prefix] = struct{}{}
		if proof := manager.jointReceive; proof != nil && proof.namespace == client.replicaNamespace {
			if _, covered := proof.parts[scope.Prefix]; !covered {
				manager.jointReceive = nil
			}
		}
		manager.mu.Unlock()
		return nil
	})
	if err == nil {
		manager.wakeSync()
	}
	return err
}

func (p *Manager) UnsubscribeDKVSPrefix(prefix string) error {
	if p == nil || p.db == nil {
		return ErrDKVSPathNotSynced
	}
	manager := p.ensureDKVSManager()
	prefixes, err := normalizeWalletSubscriptionPrefixes([]string{prefix})
	if err != nil || len(prefixes) != 1 {
		return dkvsindexer.ErrInvalidKey
	}
	err = manager.runTransport(func() error {
		client, err := manager.primaryClient()
		if err != nil {
			return err
		}
		store := newDKVSReplicaStore(p.db)
		if err := store.RemoveRegisteredPrefix(client.replicaNamespace, prefixes[0]); err != nil {
			return err
		}
		remaining, err := store.LoadRegisteredPrefixes(client.replicaNamespace)
		if err != nil {
			return err
		}
		manager.invalidateJointReceiveForPrefixes(client.replicaNamespace, remaining)
		if err := store.PruneToPrefixes(client.replicaNamespace, remaining); err != nil {
			return err
		}
		manager.mu.Lock()
		delete(manager.paths, prefixes[0])
		manager.mu.Unlock()
		return nil
	})
	if err == nil {
		manager.wakeSync()
	}
	return err
}

func (p *Manager) ListSubscribedDKVSPrefixes() ([]string, error) {
	if p == nil || p.db == nil {
		return nil, ErrDKVSPathNotSynced
	}
	manager := p.ensureDKVSManager()
	client, err := manager.primaryClient()
	if err != nil {
		return nil, err
	}
	return manager.desiredPrefixes(newDKVSReplicaStore(p.db), client.replicaNamespace)
}

func (p *Manager) GetDKVSSubscriptionStatus() (*DKVSSubscriptionState, error) {
	if p == nil || p.db == nil {
		return nil, ErrDKVSPathNotSynced
	}
	manager := p.ensureDKVSManager()
	client, err := manager.primaryClient()
	if err != nil {
		return nil, err
	}
	state, err := newDKVSReplicaStore(p.db).LoadSubscriptionState(client.replicaNamespace)
	if errors.Is(err, indexercommon.ErrKeyNotFound) {
		return &DKVSSubscriptionState{Status: DKVSSubscriptionSyncing}, nil
	}
	if err == nil && !manager.scopeReady(manager.sessionKey(client, "write")) && state.Status == DKVSSubscriptionReady {
		state.Status = DKVSSubscriptionSyncing
	}
	return state, err
}

func (p *Manager) SetDKVSUpdateCallback(callback func()) {
	if manager := p.ensureDKVSManager(); manager != nil {
		manager.setCallback(callback)
	}
}

// SetDKVSStatusUpdateCallback notifies the UI after a background sync status change.
func (p *Manager) SetDKVSStatusUpdateCallback(callback func()) {
	if manager := p.ensureDKVSManager(); manager != nil {
		manager.setStatusCallback(callback)
	}
}

// Cold discovery and activation still use the registered account prefix for
// explicit reads. Only an activated account watches that prefix continuously.
func (m *dkvsManager) watchPrefixes(store *dkvsReplicaStore, namespace string) ([]string, error) {
	prefixes, err := m.desiredPrefixes(store, namespace)
	if err != nil || m.owner.IsServerMode() {
		return prefixes, err
	}
	p := m.owner
	p.mutex.RLock()
	if p.accountProfile != nil && p.accountProfile.RecoveryConfigured {
		p.mutex.RUnlock()
		return prefixes, nil
	}
	root, err := p.accountDiscoveryRootLocked()
	p.mutex.RUnlock()
	if err != nil {
		return prefixes, nil
	}
	key, err := accountRootWrapperKey(root)
	if err != nil {
		return nil, err
	}
	prefix, _, err := dkvsManagedPathForKey(key)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(prefixes, func(candidate string) bool { return candidate == prefix }), nil
}

// The long poll never holds the transport coordinator: a foreground write
// must remain able to commit while the wallet waits for remote changes.
func (m *dkvsManager) watchManagedActive(stop, wake <-chan struct{}, retryAt time.Time) (resultErr error) {
	select {
	case <-stop:
		return context.Canceled
	case <-wake:
		return context.Canceled // Local work is already queued; do not open another poll.
	default:
	}
	var client *SatsNetDKVSClient
	var request dkvsindexer.ActiveWatchRequest
	var prefixes []string
	var writeScope string
	var qualification *byte
	var run chan struct{}
	err := m.runTransport(func() error {
		var err error
		client, err = m.primaryClient()
		if err != nil {
			return err
		}
		config, err := m.cachedSubscriptionConfig(nil, client)
		if err != nil {
			return err
		}
		store := newDKVSReplicaStore(m.owner.db)
		prefixes, err = m.watchPrefixes(store, client.replicaNamespace)
		if err != nil {
			return err
		}
		if len(prefixes) == 0 {
			return ErrDKVSPathNotSynced
		}
		request.EndpointID = config.EndpointID
		for _, prefix := range prefixes {
			meta, err := store.LoadActiveMeta(client.replicaNamespace, dkvsindexer.ActiveScope{Prefix: prefix})
			if err != nil {
				return err
			}
			if meta.EndpointID != request.EndpointID {
				return dkvsindexer.ErrEndpointMismatch
			}
			request.Scopes = append(request.Scopes, dkvsindexer.ActiveWatchScope{Scope: meta.Scope, Generation: meta.Generation, Root: meta.Root})
		}
		writeScope = m.sessionKey(client, "write")
		m.mu.Lock()
		qualification, run = m.ready[writeScope], m.done
		m.mu.Unlock()
		return nil
	})
	if err != nil {
		return err
	}
	var ctx context.Context
	var cancel context.CancelFunc
	session := m.requestContext()
	if retryAt.IsZero() {
		ctx, cancel = context.WithCancel(session)
	} else {
		ctx, cancel = context.WithDeadline(session, retryAt)
	}
	finished := make(chan struct{})
	wakeChecked := make(chan struct{})
	woken := false
	go func() {
		defer close(wakeChecked)
		select {
		case <-stop:
			cancel()
		case <-wake:
			woken = true
			cancel()
		case <-finished:
		}
	}()
	response, err := client.WatchActive(ctx, request)
	close(finished)
	<-wakeChecked
	pollContextErr := ctx.Err()
	cancel()
	if !woken {
		select {
		case <-wake:
			woken = true
		default:
		}
	}
	select {
	case <-stop:
		return context.Canceled
	default:
	}
	if session.Err() != nil {
		return session.Err()
	}
	defer func() {
		// A valid response may win even after the poll consumed a wake.
		// Install it first, then return to the local worker before polling again.
		if woken && resultErr == nil {
			resultErr = context.Canceled
		} else if woken && !errors.Is(resultErr, context.Canceled) {
			m.wakeSync() // Keep the wake while the normal error path handles the failure.
		}
	}()
	matchesRun := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.done == run && !m.stopping && session.Err() == nil
	}
	// Wake/stop and the existing retry deadline cancel our own long poll.
	// They do not provide evidence that the endpoint has gone offline.
	ownedCancel := errors.Is(err, context.Canceled) || (errors.Is(err, context.DeadlineExceeded) && !retryAt.IsZero()) ||
		(woken && pollContextErr != nil)
	if err != nil && isDKVSNetworkFailure(err) && !ownedCancel {
		// The long poll belongs to the grant present when it started. A newer
		// completed sync (or another endpoint) must survive this late error.
		_ = m.runReadTransport(session, func() error {
			current, sourceErr := m.primaryClient()
			if sourceErr == nil && current == client && matchesRun() &&
				m.sessionKey(current, "write") == writeScope && m.readyToken(writeScope) == qualification {
				m.invalidateOnlineSession()
			}
			return nil
		})
	}
	if errors.Is(err, dkvsindexer.ErrEndpointMismatch) {
		// Only revoke the session that made this request. A replacement
		// endpoint or a newer receive must not be invalidated by a late poll.
		rejected := false
		if transportErr := m.runReadTransport(session, func() error {
			current, sourceErr := m.primaryClient()
			if sourceErr == nil && current == client && matchesRun() &&
				m.sessionKey(current, "write") == writeScope && m.readyToken(writeScope) == qualification &&
				m.rejectSubscriptionConfig(client, request.EndpointID) {
				m.invalidateOnlineSession()
				rejected = true
			}
			return nil
		}); transportErr != nil {
			return transportErr
		}
		if rejected {
			return dkvsindexer.ErrEndpointMismatch
		}
		return nil // A late response cannot park the subscriber for a newer session.
	}
	if err != nil {
		return err
	}
	if response.Page == nil {
		return nil
	}
	var changed []string
	var view *accountWatchView
	err = m.runReadTransport(session, func() error {
		if err := m.owner.accountDBFailure(); err != nil {
			return err
		}
		current, err := m.primaryClient()
		if err != nil {
			return err
		}
		if current != client || !matchesRun() || m.sessionKey(current, "write") != writeScope {
			return nil
		}
		store := newDKVSReplicaStore(m.owner.db)
		now, err := m.watchPrefixes(store, client.replicaNamespace)
		if err != nil {
			return err
		}
		if !sameStringList(now, prefixes) {
			return dkvsindexer.ErrResetRequired
		}
		var after uint64
		for _, item := range request.Scopes {
			if dkvsindexer.SameActiveScope(item.Scope, response.Page.Meta.Scope) {
				after = item.Generation
				break
			}
		}
		warm := qualification != nil && m.readyToken(writeScope) == qualification
		changed, err = m.syncPrefixSet(session, client, store, []string{response.Page.Meta.Scope.Prefix}, false, true, response.Page, after)
		if err == nil && warm && len(changed) != 0 {
			view = m.captureAccountWatchView(client, store)
		}
		return err
	})
	if len(changed) != 0 {
		m.enqueueReceivedNotifications(changed, view)
	}
	return err
}

func (m *dkvsManager) run(stop <-chan struct{}, done chan<- struct{}, wake <-chan struct{}) {
	defer close(done)
	for {
		select {
		case <-stop:
			return
		default:
		}
		didWork, sendErr, err := m.owner.syncDKVSWork(false)
		if err == nil {
			// A blocked outbox must not stop receiving. Rejected intents keep
			// their original authorization until explicitly reconciled.
			if m.setLastSyncError(sendErr) || didWork {
				m.notifyStatusCallback()
			}
			var retryAt time.Time
			var pendingRequest *DKVSRequestPendingError
			var localOutboxRead *dkvsLocalOutboxReadError
			var ackPersistence *dkvscore.AckPersistenceError
			// A verified ACK can be durable while its local outbox cleanup
			// fails once. An empty active watch will not wake the worker, so
			// retry reconciliation of the same request on a bounded timer.
			if sendErr != nil && (isDKVSNetworkFailure(sendErr) || errors.As(sendErr, &pendingRequest) ||
				errors.As(sendErr, &localOutboxRead) || errors.As(sendErr, &ackPersistence)) {
				retryAt = time.Now().Add(dkvsSyncRetryDelay)
			}
			if due := m.nextJobDue(); !due.IsZero() && (retryAt.IsZero() || due.Before(retryAt)) {
				retryAt = due
			}
			for {
				err = m.watchManagedActive(stop, wake, retryAt)
				if err != nil {
					if errors.Is(err, context.DeadlineExceeded) && !retryAt.IsZero() && !time.Now().Before(retryAt) {
						// The existing retry delay bounds this long-poll. Receiving
						// stays active until the next original-request attempt.
						err = dkvsindexer.ErrResetRequired
					}
					if errors.Is(err, ErrDKVSPathNotSynced) && sendErr != nil {
						err = sendErr
					}
					break
				}
				if !retryAt.IsZero() && !time.Now().Before(retryAt) {
					err = dkvsindexer.ErrResetRequired
					break
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}
		if errors.Is(err, context.Canceled) {
			if m.requestContext().Err() != nil {
				return
			}
			select {
			case <-stop:
				return
			default:
			}
			continue
		}
		if errors.Is(err, dkvsindexer.ErrResetRequired) || errors.Is(err, dkvsindexer.ErrConcurrentUpdate) {
			continue
		}
		if m.setLastSyncError(err) {
			m.notifyStatusCallback()
		}
		if isDKVSNonRetryableSyncError(err) && !errors.Is(err, errDKVSActivePageChanged) {
			if !m.waitForWake(stop, wake) {
				return
			}
		} else if !m.wait(stop, wake, dkvsSyncRetryDelay) {
			return
		}
	}
}

func dkvsPollJitter() time.Duration {
	n := time.Now().UnixNano()
	if n < 0 {
		n = -n
	}
	return time.Duration(n % int64(5*time.Second))
}

func isDKVSNonRetryableSyncError(err error) bool {
	return errors.Is(err, ErrAccountDBStopped) || errors.Is(err, ErrAccountAutopayFundingRequired) || errors.Is(err, dkvsindexer.ErrRecordNotFound) ||
		isDKVSConflictError(err) || errors.Is(err, dkvsindexer.ErrInvalidSequence) ||
		errors.Is(err, dkvsindexer.ErrLocalOnlyEndpointMismatch) || errors.Is(err, dkvsindexer.ErrEndpointMismatch)
}
func (m *dkvsManager) wait(stop, wake <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-stop:
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
}
func (m *dkvsManager) waitForWake(stop, wake <-chan struct{}) bool {
	select {
	case <-stop:
		return false
	case <-wake:
		return true
	}
}
func validateDKVSSubscriptionEndpoint(state *DKVSSubscriptionState, endpointID string) error {
	if state == nil || strings.TrimSpace(endpointID) == "" {
		return dkvsindexer.ErrStaleEndpoint
	}
	if state.EndpointID != "" && state.EndpointID != endpointID {
		return dkvsindexer.ErrEndpointMismatch
	}
	return nil
}
func subscriptionReadyForPrefixes(state *DKVSSubscriptionState, prefixes []string) bool {
	return prefixStateReady(state, prefixes)
}
