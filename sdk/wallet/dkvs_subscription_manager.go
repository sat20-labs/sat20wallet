package wallet

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	indexercommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	dkvscore "github.com/sat20-labs/sat20wallet/sdk/wallet/dkvs"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// dkvsManager is the only coordination layer for domain data, the confirmed
// subscription replica, and the durable client outbox. Reads never subscribe
// implicitly; background transport does not own business-state mutexes.
type dkvsManager struct {
	owner                    *Manager
	mu                       sync.Mutex
	runMu                    sync.Mutex
	runActive                bool
	runDone                  chan struct{}
	stop                     chan struct{}
	done                     chan struct{}
	wake                     chan struct{}
	requestCtx               context.Context
	cancelRequests           context.CancelFunc
	stopping                 bool
	callback                 func()
	statusCallback           func()
	observers                []func([]string)
	pendingNotifies          map[string]struct{}
	notifyQueued             bool
	jobs                     map[string]func(*dkvsStore) error
	jobDue                   map[string]time.Time
	jobDeadline              map[string]time.Time
	clients                  map[string]*SatsNetDKVSClient
	paths                    map[string]struct{}
	ready                    map[string]*byte // Session-only grant identity; never persisted.
	rootOnline               *byte            // Independent of starting the backup worker.
	onlineEpoch              uint64           // Counts connectivity events, including during a cold check.
	recheckOnOnline          bool             // One failed discovery can be retried on reconnect.
	lastSyncErrorCode        string
	lastSyncError            string
	lastSyncErrorAt          int64
	mailboxPollAt            time.Time
	mailboxPollAccount       string
	verifyMu                 sync.RWMutex
	verifyHeight             uint64
	verifyHeightKnown        bool
	verifyHeightFromEndpoint bool
}

const dkvsUnmanagedReadTimeout = 5 * time.Second

type dkvsSignatureMode uint8

const (
	dkvsSignatureAccount dkvsSignatureMode = iota
	dkvsSignatureLegacy
)

type dkvsStoragePolicy struct {
	TTL       uint64
	FreeLocal bool
	Autopay   *DKVSAutopayOptions
}
type dkvsValue struct {
	Key         string
	Value       []byte
	Seq         uint64
	IssueHeight uint64
	TTL         uint64
	Flags       uint32
	Hash        string
	Signer      []byte
	record      *swire.DKVSRecord
}
type dkvsValueMutation struct {
	Key         string
	Value       []byte
	BuildValue  func(nextSeq uint64) ([]byte, error)
	Owner       common.Wallet
	Policy      dkvsStoragePolicy
	Signature   dkvsSignatureMode
	Tombstone   bool
	IssueHeight uint64
}
type dkvsUpdateBuilder func(current map[string]*dkvsValue, nextSequence map[string]uint64) ([]dkvsValueMutation, error)
type dkvsStore struct {
	readCtx context.Context // set only on an operation's private store
	manager *dkvsManager
	client  *SatsNetDKVSClient
}

var ErrDKVSVerificationHeightRequired = errors.New("DKVS record verification requires a trusted L2 height")

func (m *dkvsManager) observeVerificationHeight(height uint64, known bool) {
	if m == nil || !known {
		return
	}
	m.verifyMu.Lock()
	defer m.verifyMu.Unlock()
	if !m.verifyHeightFromEndpoint && (!m.verifyHeightKnown || height > m.verifyHeight) {
		m.verifyHeight = height
	}
	if !m.verifyHeightFromEndpoint {
		m.verifyHeightKnown = true
	}
}
func (m *dkvsManager) setEndpointVerificationHeight(height uint64, known bool) {
	if m == nil || !known {
		return
	}
	m.verifyMu.Lock()
	m.verifyHeight, m.verifyHeightKnown, m.verifyHeightFromEndpoint = height, true, true
	m.verifyMu.Unlock()
}

// A collection view is an observation, not a current-chain-height query.
// Only an authoritative best-height refresh may lower the endpoint height.
func (m *dkvsManager) observeEndpointVerificationHeight(height uint64) {
	if m == nil {
		return
	}
	m.verifyMu.Lock()
	defer m.verifyMu.Unlock()
	if !m.verifyHeightFromEndpoint || !m.verifyHeightKnown || height > m.verifyHeight {
		m.verifyHeight = height
	}
	m.verifyHeightKnown, m.verifyHeightFromEndpoint = true, true
}
func (m *dkvsManager) endpointVerificationHeight() (uint64, bool) {
	if m == nil {
		return 0, false
	}
	m.verifyMu.RLock()
	defer m.verifyMu.RUnlock()
	return m.verifyHeight, m.verifyHeightKnown && m.verifyHeightFromEndpoint
}
func (m *dkvsManager) refreshVerificationBestHeight(client *SatsNetDKVSClient) (uint64, error) {
	return m.readEndpointHeight(client, "")
}

func (m *dkvsManager) readEndpointHeight(client *SatsNetDKVSClient, expected string) (uint64, error) {
	if m == nil || client == nil {
		return 0, ErrDKVSPathNotSynced
	}
	config, err := m.subscriptionEndpointConfig(nil, client)
	if err != nil {
		return 0, err
	}
	if err := m.validateVerificationEndpoint(client, config.EndpointID); err != nil {
		return 0, err
	}
	if expected != "" && expected != config.EndpointID {
		return 0, dkvsindexer.ErrEndpointMismatch
	}
	height, err := client.GetBestHeight()
	if err != nil {
		return 0, err
	}
	if previous, known := m.endpointVerificationHeight(); known && height < previous && m.owner != nil && m.owner.db != nil {
		// A confirmed L2 rollback makes previously observed registry
		// membership stale. Keep local contract identities intact.
		if _, err := DeleteAllKeysWithPrefix(m.owner.db, []byte(rgb11NameDBPrefix())); err != nil {
			return 0, fmt.Errorf("clear RGB11 registered name cache after L2 rollback: %w", err)
		}
	}
	m.setEndpointVerificationHeight(height, true)
	return height, nil
}
func (m *dkvsManager) validateVerificationEndpoint(client *SatsNetDKVSClient, endpointID string) error {
	if m.owner == nil || m.owner.db == nil || client.replicaNamespace == "" {
		return nil
	}
	state, err := m.subscriptionStateForClient(client)
	if errors.Is(err, indexercommon.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return validateDKVSSubscriptionEndpoint(state, endpointID)
}
func (m *dkvsManager) observeVerificationOptions(options dkvsindexer.RecordVerificationOptions) {
	if options.Height != 0 {
		m.observeVerificationHeight(options.Height, true)
	}
}
func (m *dkvsManager) verificationHeight() (uint64, bool) {
	if m == nil {
		return 0, false
	}
	m.verifyMu.RLock()
	defer m.verifyMu.RUnlock()
	return m.verifyHeight, m.verifyHeightKnown
}
func normalizeDKVSRecordVerification(record *swire.DKVSRecord, key string, options dkvsindexer.RecordVerificationOptions,
	fallbackHeight uint64, heightKnown bool) (dkvsindexer.RecordVerificationOptions, error) {
	options.ExpectedKey = key
	if options.Height != 0 {
		fallbackHeight, heightKnown = options.Height, true
	}
	expiry := dkvsindexer.RecordExpiryHeight(record)
	if expiry != 0 {
		if !heightKnown {
			return options, ErrDKVSVerificationHeightRequired
		}
		options.Height = fallbackHeight
		if fallbackHeight >= expiry {
			return options, dkvsindexer.ErrExpiredRecord
		}
	} else if heightKnown {
		options.Height = fallbackHeight
	}
	return options, nil
}
func (s *dkvsStore) ObserveVerificationOptions(options dkvsindexer.RecordVerificationOptions) {
	if s != nil && s.manager != nil {
		s.manager.observeVerificationOptions(options)
	}
}
func (s *dkvsStore) verificationOptions(record *swire.DKVSRecord, key string, options dkvsindexer.RecordVerificationOptions) (dkvsindexer.RecordVerificationOptions, error) {
	if s == nil || s.manager == nil {
		return options, ErrDKVSPathNotSynced
	}
	s.ObserveVerificationOptions(options)
	height, known := s.manager.verificationHeight()
	return normalizeDKVSRecordVerification(record, key, options, height, known)
}
func cloneDKVSValue(record *swire.DKVSRecord) *dkvsValue {
	if record == nil {
		return nil
	}
	copyRecord := cloneDKVSRecord(record)
	return &dkvsValue{Key: record.Key, Value: append([]byte(nil), record.Value...), Seq: record.Seq,
		IssueHeight: record.IssueHeight, TTL: record.TTL, Flags: record.Flags,
		Hash: dkvsindexer.RecordHash(record).String(), Signer: append([]byte(nil), record.PubKey...), record: copyRecord}
}
func cloneDKVSRecord(record *swire.DKVSRecord) *swire.DKVSRecord {
	if record == nil {
		return nil
	}
	copyRecord := *record
	copyRecord.Value = append([]byte(nil), record.Value...)
	copyRecord.PubKey = append([]byte(nil), record.PubKey...)
	copyRecord.Signature = append([]byte(nil), record.Signature...)
	copyRecord.FeeProof = append([]byte(nil), record.FeeProof...)
	return &copyRecord
}
func dkvsManagedPathForKey(key string) (string, bool, error) {
	if _, err := dkvsindexer.ParseKey(key); err != nil {
		return "", false, err
	}
	path, err := dkvsindexer.CollectionPathForKey(key)
	if err == nil && path != "" {
		return path, true, nil
	}
	if err != nil && !errors.Is(err, dkvsindexer.ErrInvalidKey) {
		return "", false, err
	}
	return key, true, nil
}
func (m *dkvsManager) managesKey(key string) bool {
	_, _, err := dkvsManagedPathForKey(key)
	return err == nil
}
func (m *dkvsManager) managesMutations(mutations []dkvsindexer.CASMutation) bool {
	if len(mutations) == 0 {
		return false
	}
	for _, mutation := range mutations {
		if mutation.Record == nil || !m.managesKey(mutation.Record.Key) {
			return false
		}
	}
	return true
}
func (m *dkvsManager) desiredPrefixContainsKey(client *SatsNetDKVSClient, key string) bool {
	if m == nil || client == nil || m.owner == nil || m.owner.db == nil {
		return false
	}
	store := newDKVSReplicaStore(m.owner.db)
	if subscribed, err := store.KeyIsSubscribed(client.replicaNamespace, key); err == nil && subscribed {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for prefix := range m.paths {
		if walletSubscriptionMatches(prefix, key) {
			return true
		}
	}
	return false
}
func (m *dkvsManager) subscriptionStateForClient(client *SatsNetDKVSClient) (*DKVSSubscriptionState, error) {
	if m == nil || m.owner == nil || m.owner.db == nil || client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	return newDKVSReplicaStore(m.owner.db).LoadSubscriptionState(client.replicaNamespace)
}

// Confirmed reads share the synchronization source and completeness boundary.
// An unknown client identity can read the last confirmed offline view, but an
// observed different identity cannot claim that view as its own.
func (m *dkvsManager) requirePathsReady(client *SatsNetDKVSClient, keys []string) error {
	if m == nil || client == nil || len(keys) == 0 {
		return ErrDKVSPathNotSynced
	}
	state, err := m.subscriptionStateForClient(client)
	if errors.Is(err, indexercommon.ErrKeyNotFound) {
		Log.Debugf("DKVS paths rejected: phase=no_subscription keys=%d", len(keys))
		return ErrDKVSPathNotSynced
	}
	if err != nil {
		return err
	}
	client.endpointMu.RLock()
	endpointID := client.endpointID
	client.endpointMu.RUnlock()
	if endpointID != "" {
		if err := validateDKVSSubscriptionEndpoint(state, endpointID); err != nil {
			return err
		}
	}
	if !m.scopeReady(m.sessionKey(client, "read")) {
		Log.Debugf("DKVS paths rejected: phase=read_session state_present=%t keys=%d", state != nil, len(keys))
		return ErrDKVSPathNotSynced
	}
	registered, err := newDKVSReplicaStore(m.owner.db).LoadRegisteredPrefixes(client.replicaNamespace)
	if err != nil {
		return err
	}
	prefixes, err := mergeSubscriptionPrefixes(registered, m.managedPaths())
	if err != nil {
		return err
	}
	if !prefixStateReady(state, prefixes) {
		if state == nil {
			Log.Debugf("DKVS paths rejected: phase=missing_prefix_state desired=%d keys=%d", len(prefixes), len(keys))
			return ErrDKVSPathNotSynced
		}
		newCount := 0
		missingGen := 0
		missingKind := "none"
		missingRequired := 0
		for _, prefix := range prefixes {
			if _, found := state.Generations[prefix]; !found {
				missingGen++
				kind := "unknown"
				if parsed, parseErr := dkvsindexer.ParsePrefix(prefix); parseErr == nil {
					kind = parsed.Namespace
				}
				if missingKind == "none" {
					missingKind = kind
				} else if missingKind != kind {
					missingKind = "mixed"
				}
				for _, key := range keys {
					if walletSubscriptionMatches(prefix, key) {
						missingRequired++
						break
					}
				}
			}
			found := false
			for _, current := range state.Prefixes {
				if current == prefix {
					found = true
					break
				}
			}
			if !found {
				newCount++
			}
		}
		Log.Debugf("DKVS paths rejected: phase=prefix_state state=%s stored=%d desired=%d registered=%d new=%d missing_generation=%d missing_kind=%s missing_required=%d keys=%d",
			state.Status, len(state.Prefixes), len(prefixes), len(registered),
			newCount, missingGen, missingKind, missingRequired, len(keys))
		return ErrDKVSPathNotSynced
	}
	for _, key := range keys {
		covered := false
		for _, prefix := range prefixes {
			if walletSubscriptionMatches(prefix, key) {
				covered = true
				break
			}
		}
		if !covered {
			Log.Debugf("DKVS paths rejected: phase=key_coverage keys=%d desired=%d", len(keys), len(prefixes))
			return ErrDKVSPathNotSynced
		}
	}
	// Restore only an eligible persisted view, including height zero. A newer
	// online observation (or an authoritative reorg height) takes precedence.
	m.verifyMu.Lock()
	if !m.verifyHeightKnown {
		m.verifyHeight, m.verifyHeightKnown, m.verifyHeightFromEndpoint = state.ViewHeight, true, true
	}
	m.verifyMu.Unlock()
	return nil
}

// Account-local edits use only the confirmed account dependency group. An
// unrelated newly registered directory may still be receiving its baseline.
// Endpoint and online-session checks remain separate from this local view.
func (m *dkvsManager) requireGroupReady(client *SatsNetDKVSClient, keys []string) error {
	if m == nil || client == nil || len(keys) == 0 {
		return ErrDKVSPathNotSynced
	}
	state, err := m.subscriptionStateForClient(client)
	if errors.Is(err, indexercommon.ErrKeyNotFound) {
		return ErrDKVSPathNotSynced
	}
	if err != nil {
		return err
	}
	client.endpointMu.RLock()
	endpointID := client.endpointID
	client.endpointMu.RUnlock()
	if endpointID == "" || state == nil || state.EndpointID == "" {
		return ErrDKVSPathNotSynced
	}
	if err := validateDKVSSubscriptionEndpoint(state, endpointID); err != nil {
		return err
	}
	if !m.scopeReady(m.sessionKey(client, "read")) ||
		(state.Status != DKVSSubscriptionReady && state.Status != DKVSSubscriptionSyncing) {
		return ErrDKVSPathNotSynced
	}
	registered, err := newDKVSReplicaStore(m.owner.db).LoadRegisteredPrefixes(client.replicaNamespace)
	if err != nil {
		return err
	}
	ready := make([]string, 0, len(state.Prefixes))
	for _, prefix := range state.Prefixes {
		if _, ok := state.Generations[prefix]; !ok {
			continue
		}
		for _, owned := range registered {
			if owned == prefix {
				ready = append(ready, prefix)
				break
			}
		}
	}
	for _, key := range keys {
		if !keyCoveredByPrefixes(key, ready) {
			Log.Debugf("DKVS group rejected: phase=required_baseline required=%d ready=%d", len(keys), len(ready))
			return ErrDKVSPathNotSynced
		}
	}
	return nil
}
func (m *dkvsManager) pathsReady(client *SatsNetDKVSClient, keys []string) bool {
	if m == nil || client == nil || len(keys) == 0 {
		return false
	}
	var managed []string
	for _, key := range keys {
		if m.desiredPrefixContainsKey(client, key) {
			managed = append(managed, key)
		}
	}
	if len(managed) == 0 {
		return true
	}
	return m.requirePathsReady(client, managed) == nil
}
func (s *dkvsStore) IsReady(keys ...string) bool {
	return s != nil && s.manager != nil && s.client != nil && s.manager.pathsReady(s.client, keys)
}
func (m *dkvsManager) waitPathsReady(caller context.Context, client *SatsNetDKVSClient, keys []string) error {
	if m == nil || client == nil || len(keys) == 0 {
		return ErrDKVSPathNotSynced
	}
	if caller != nil && caller.Err() != nil {
		return caller.Err()
	}
	for _, key := range keys {
		if !m.desiredPrefixContainsKey(client, key) {
			return ErrDKVSPathNotSynced
		}
	}
	err := m.requirePathsReady(client, keys)
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrDKVSPathNotSynced) {
		return err
	}
	if err := m.ensureSubscription(caller, client); err != nil {
		if caller != nil && caller.Err() != nil {
			return caller.Err()
		}
		if m.scopeReady(m.sessionKey(client, "read")) {
			return m.requirePathsReady(client, keys)
		}
		return err
	}
	return m.requirePathsReady(client, keys)
}
func (s *dkvsStore) WaitReady(keys ...string) error {
	if s == nil || s.manager == nil || s.client == nil {
		return ErrDKVSPathNotSynced
	}
	return s.manager.waitPathsReady(s.readCtx, s.client, keys)
}
func (s *dkvsStore) SyncCurrent(keys ...string) error {
	if s == nil || s.manager == nil || s.client == nil || len(keys) == 0 {
		return ErrDKVSPathNotSynced
	}
	prefixes := make([]string, 0, len(keys))
	for _, key := range keys {
		if !s.manager.desiredPrefixContainsKey(s.client, key) {
			return ErrDKVSPathNotSynced
		}
		prefix, _, err := dkvsManagedPathForKey(key)
		if err != nil {
			return err
		}
		prefixes = append(prefixes, prefix)
	}
	return s.manager.refreshRequestedPrefixes(s.readCtx, s.client, prefixes, false)
}
func (s *dkvsStore) hasLocalRecordEvidence(keys ...string) (bool, error) {
	if s == nil || s.manager == nil || s.manager.owner == nil || s.manager.owner.db == nil || s.client == nil {
		return false, ErrDKVSPathNotSynced
	}
	store := newDKVSReplicaStore(s.manager.owner.db)
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if _, err := dkvsindexer.ParseKey(key); err != nil {
			return false, err
		}
		wanted[key] = struct{}{}
		if _, err := store.LoadLocalKeyState(s.client.replicaNamespace, key); err == nil {
			return true, nil
		} else if !errors.Is(err, indexercommon.ErrKeyNotFound) {
			return false, err
		}
	}
	entries, err := store.LoadOutbox(s.client.replicaNamespace)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		mutations, err := entry.DecodeMutations()
		if err != nil {
			return false, err
		}
		for _, mutation := range mutations {
			if mutation.Record != nil {
				if _, ok := wanted[mutation.Record.Key]; ok {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
func (m *dkvsManager) primaryStore() (*dkvsStore, error) {
	client, err := m.primaryClient()
	if err != nil {
		return nil, err
	}
	return &dkvsStore{manager: m, client: client}, nil
}
func (m *dkvsManager) storeFor(scheme, host, proxy string, http HttpClient) (*dkvsStore, error) {
	client, err := m.clientFor(scheme, host, proxy, http)
	if err != nil {
		return nil, err
	}
	client.manager = m
	client.replicaNamespace = m.owner.dkvsReplicaNamespaceFor(scheme, host, proxy)
	return &dkvsStore{manager: m, client: client}, nil
}
func (s *dkvsStore) Get(key string) (*dkvsValue, error) {
	return s.GetVerified(key, dkvsindexer.RecordVerificationOptions{})
}
func (s *dkvsStore) GetVerified(key string, options dkvsindexer.RecordVerificationOptions) (*dkvsValue, error) {
	if s == nil || s.manager == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	if s.manager.desiredPrefixContainsKey(s.client, key) {
		if err := s.WaitReady(key); err != nil {
			return nil, err
		}
		return s.getConfirmedVerified(key, options)
	}
	ctx := s.readCtx
	if ctx == nil {
		ctx = s.client.requestContext()
	}
	ctx, cancel := context.WithTimeout(ctx, dkvsUnmanagedReadTimeout)
	defer cancel()
	record, err := s.client.GetRecordDirectContext(ctx, key)
	if err != nil {
		return nil, err
	}
	height, err := s.client.getBestHeightContext(ctx)
	if err != nil {
		return nil, err
	}
	return verifiedDKVSValueAtHeight(record, key, options, height, true)
}

// Local readiness checks must never fall through to on-demand HTTP or wait on
// the shared transport. Recheck eligibility even if subscriptions changed.
func (s *dkvsStore) getConfirmedVerified(key string, options dkvsindexer.RecordVerificationOptions) (*dkvsValue, error) {
	if s == nil || s.manager == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	if err := s.manager.requirePathsReady(s.client, []string{key}); err != nil {
		return nil, err
	}
	records, err := newDKVSReplicaStore(s.manager.owner.db).ReadSnapshot(s.client.replicaNamespace, []string{key})
	record := records[key]
	if err == nil && record == nil {
		err = indexercommon.ErrKeyNotFound
	}
	if errors.Is(err, indexercommon.ErrKeyNotFound) {
		return nil, ErrDKVSRecordNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.verifiedValue(record, key, options)
}
func (s *dkvsStore) verifiedValue(record *swire.DKVSRecord, key string, options dkvsindexer.RecordVerificationOptions) (*dkvsValue, error) {
	s.ObserveVerificationOptions(options)
	height, known := s.manager.verificationHeight()
	return verifiedDKVSValueAtHeight(record, key, options, height, known)
}

// A direct read's height belongs to its selected source and this request. It
// cannot update the manager's confirmed-replica verification authority.
func verifiedDKVSValueAtHeight(record *swire.DKVSRecord, key string, options dkvsindexer.RecordVerificationOptions,
	height uint64, known bool) (*dkvsValue, error) {
	if record == nil {
		return nil, ErrDKVSRecordNotFound
	}
	options, err := normalizeDKVSRecordVerification(record, key, options, height, known)
	if err != nil {
		return nil, err
	}
	if err := dkvsindexer.VerifyRecordForClient(record, options); err != nil {
		return nil, err
	}
	return cloneDKVSValue(record), nil
}

// A direct authoritative read does not advance or replace an entire prefix.
func (s *dkvsStore) GetAuthoritativeVerified(key string, options dkvsindexer.RecordVerificationOptions) (*dkvsValue, error) {
	if s == nil || s.manager == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	_, record, err := s.manager.authoritativeKeyState(s.client, key, options)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, ErrDKVSRecordNotFound
	}
	return cloneDKVSValue(record), nil
}
func (s *dkvsStore) GetAuthoritative(key string) (*dkvsValue, error) {
	return s.GetAuthoritativeVerified(key, dkvsindexer.RecordVerificationOptions{})
}
func (s *dkvsStore) Put(mutation dkvsValueMutation) (*dkvsValue, error) {
	values, err := s.PutBatch([]dkvsValueMutation{mutation})
	if err != nil {
		return nil, err
	}
	if len(values) != 1 {
		return nil, dkvsindexer.ErrInvalidRecord
	}
	return values[0], nil
}
func (s *dkvsStore) PutBatch(mutations []dkvsValueMutation) ([]*dkvsValue, error) {
	if s == nil || s.manager == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	return s.manager.putValues(s.client, mutations)
}
func (s *dkvsStore) Update(keys []string, builder dkvsUpdateBuilder) ([]*dkvsValue, error) {
	if s == nil || s.manager == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	return s.manager.updateValues(s.readCtx, s.client, keys, builder)
}
func (s *dkvsStore) updateWithOutboxOrigin(keys []string, builder dkvsUpdateBuilder, origin dkvsOutboxOrigin) ([]*dkvsValue, error) {
	if s == nil || s.manager == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	return s.manager.updateValuesWithOrigin(nil, s.client, keys, builder, origin, false)
}
func (s *dkvsStore) updateAuthoritativeWithOutboxOrigin(keys []string, builder dkvsUpdateBuilder, origin dkvsOutboxOrigin) ([]*dkvsValue, error) {
	if s == nil || s.manager == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	return s.manager.updateValuesWithOrigin(nil, s.client, keys, builder, origin, true)
}
func (s *dkvsStore) Config() (*AccountFreeLocalPolicy, error) {
	if s == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	return s.client.GetConfig()
}
func (s *dkvsStore) ConfigWithVerificationHeight() (*AccountFreeLocalPolicy, uint64, bool, error) {
	if s == nil || s.client == nil {
		return nil, 0, false, ErrDKVSPathNotSynced
	}
	config, err := s.storageConfig(s.client.requestContext(), s.client)
	if err != nil {
		return nil, 0, false, err
	}
	policy := AccountFreeLocalPolicy(config.FreeLocal)
	if s.manager == nil {
		return &policy, 0, false, nil
	}
	// Config has already identified the policy's source. Check it before a
	// transient refresh failure can fall back to the replica's trusted height.
	if err := s.manager.validateVerificationEndpoint(s.client, config.EndpointID); err != nil {
		return nil, 0, false, err
	}
	if height, err := s.manager.readEndpointHeight(s.client, config.EndpointID); err == nil {
		return &policy, height, true, nil
	} else if errors.Is(err, dkvsindexer.ErrEndpointMismatch) {
		return nil, 0, false, err
	}
	height, known := s.manager.verificationHeight()
	return &policy, height, known, nil
}
func (s *dkvsStore) ConfigureFreeLocalRetention(options *dkvsindexer.RecordOptions) (*AccountFreeLocalPolicy, error) {
	policy, err := s.Config()
	if err != nil {
		return nil, err
	}
	if err := dkvscore.ApplyFreeLocalRetention(policy, options); err != nil {
		return nil, err
	}
	return policy, nil
}
func (s *dkvsStore) List(prefix string) ([]*dkvsValue, error) {
	return s.ListVerified(prefix, dkvsindexer.RecordVerificationOptions{})
}
func (s *dkvsStore) ListVerified(prefix string, options dkvsindexer.RecordVerificationOptions) ([]*dkvsValue, error) {
	if s == nil || s.manager == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	prefix = strings.TrimSuffix(strings.TrimSpace(prefix), "/")
	if _, err := dkvsindexer.ParsePrefix(prefix); err != nil {
		return nil, err
	}
	if !s.manager.desiredPrefixContainsKey(s.client, prefix) {
		return nil, ErrDKVSPathNotSynced
	}
	if err := s.manager.waitDirectoriesReady(s.client, []string{prefix}); err != nil {
		return nil, err
	}
	records, err := newDKVSReplicaStore(s.manager.owner.db).ListSubscriptionRecords(s.client.replicaNamespace)
	if err != nil {
		return nil, err
	}
	values := make([]*dkvsValue, 0)
	for _, record := range records {
		if record == nil || !walletSubscriptionMatches(prefix, record.Key) {
			continue
		}
		verify, err := s.verificationOptions(record, record.Key, options)
		if errors.Is(err, dkvsindexer.ErrExpiredRecord) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := dkvsindexer.VerifyRecordForClient(record, verify); errors.Is(err, dkvsindexer.ErrExpiredRecord) {
			continue
		} else if err != nil {
			return nil, err
		}
		values = append(values, cloneDKVSValue(record))
	}
	return values, nil
}
func (s *dkvsStore) ListMailboxVerified(accountID string, options dkvsindexer.RecordVerificationOptions) ([]*dkvsValue, error) {
	if s == nil || s.manager == nil || s.client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	target, err := mailboxSubscriptionTarget(accountID)
	if err != nil {
		return nil, err
	}
	values, err := s.ListVerified(target, options)
	if err != nil {
		return nil, err
	}
	filtered := values[:0]
	for _, value := range values {
		if value != nil && strings.HasPrefix(value.Key, target+"/msg/") {
			filtered = append(filtered, value)
		}
	}
	return filtered, nil
}
func (s *dkvsStore) Refresh(keys ...string) error {
	if s == nil || s.manager == nil || s.client == nil {
		return ErrDKVSPathNotSynced
	}
	return s.manager.refreshPaths(s.client, keys)
}
func statePrecondition(state *dkvsindexer.DKVSKeyState) (dkvsindexer.WritePrecondition, error) {
	if state == nil || state.Status == dkvsindexer.KeyStateNeverSeen {
		return dkvsindexer.WritePrecondition{ExpectAbsent: true}, nil
	}
	if state.ETag == "" {
		return dkvsindexer.WritePrecondition{}, dkvsindexer.ErrInvalidRecord
	}
	hash, err := chainhash.NewHashFromStr(state.ETag)
	if err != nil {
		return dkvsindexer.WritePrecondition{}, dkvsindexer.ErrInvalidRecord
	}
	return dkvsindexer.WritePrecondition{ExpectedHash: hash}, nil
}
func (m *dkvsManager) currentKeyState(client *SatsNetDKVSClient, key string) (*dkvsindexer.DKVSKeyState, *swire.DKVSRecord, error) {
	if !m.desiredPrefixContainsKey(client, key) {
		return m.authoritativeKeyState(client, key, dkvsindexer.RecordVerificationOptions{})
	}
	records, err := newDKVSReplicaStore(m.owner.db).ReadSnapshot(client.replicaNamespace, []string{key})
	if err != nil {
		return nil, nil, err
	}
	return m.localKeyState(key, records[key])
}
func (m *dkvsManager) localKeyState(key string, record *swire.DKVSRecord) (*dkvsindexer.DKVSKeyState, *swire.DKVSRecord, error) {
	height, known := m.verificationHeight()
	if record == nil || (known && dkvsindexer.IsExpired(record, height)) {
		return &dkvsindexer.DKVSKeyState{Key: key, Status: dkvsindexer.KeyStateNeverSeen}, nil, nil
	}
	if _, err := verifiedDKVSValueAtHeight(record, key, dkvsindexer.RecordVerificationOptions{}, height, known); err != nil {
		return nil, nil, err
	}
	return &dkvsindexer.DKVSKeyState{Key: key, Status: dkvsindexer.KeyStateActive, Seq: record.Seq, ETag: dkvsindexer.RecordHash(record).String(), Record: record}, record, nil
}

func (m *dkvsManager) authoritativeKeyState(client *SatsNetDKVSClient, key string, options dkvsindexer.RecordVerificationOptions) (*dkvsindexer.DKVSKeyState, *swire.DKVSRecord, error) {
	if m == nil || client == nil {
		return nil, nil, ErrDKVSPathNotSynced
	}
	ctx, cancel := context.WithTimeout(client.requestContext(), dkvsUnmanagedReadTimeout)
	defer cancel()
	state, err := client.getKeyStateContext(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	if state == nil || state.Key != key {
		return nil, nil, dkvsindexer.ErrInvalidRecord
	}
	if state.Status != dkvsindexer.KeyStateActive {
		if state.Status != dkvsindexer.KeyStateNeverSeen {
			return nil, nil, dkvsindexer.ErrInvalidRecord
		}
		return state, nil, nil
	}
	record := state.Record
	if record == nil {
		record, err = client.GetRecordDirectContext(ctx, key)
		if err != nil {
			return nil, nil, err
		}
	}
	if record == nil || record.Key != key || record.Seq != state.Seq || state.ETag == "" || dkvsindexer.RecordHash(record).String() != state.ETag {
		return nil, nil, dkvsindexer.ErrInvalidRecord
	}
	height, err := client.getBestHeightContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	options, err = normalizeDKVSRecordVerification(record, key, options, height, true)
	if err != nil {
		return nil, nil, err
	}
	if err := dkvsindexer.VerifyRecordForClient(record, options); err != nil {
		return nil, nil, err
	}
	return state, record, nil
}
func nextDKVSRecordSequence(existing *swire.DKVSRecord, currentSeq uint64) (uint64, error) {
	if existing != nil && existing.Seq > currentSeq {
		currentSeq = existing.Seq
	}
	if currentSeq == ^uint64(0) {
		return 0, dkvsindexer.ErrInvalidSequence
	}
	return currentSeq + 1, nil
}
func (m *dkvsManager) confirmedRecordState(client *SatsNetDKVSClient, key string) (*swire.DKVSRecord, uint64, error) {
	state, record, err := m.currentKeyState(client, key)
	if err != nil {
		return nil, 0, err
	}
	if state == nil || state.Status == dkvsindexer.KeyStateNeverSeen {
		return nil, 0, nil
	}
	return record, state.Seq, nil
}
func (m *dkvsManager) confirmedRecord(client *SatsNetDKVSClient, key string) (*swire.DKVSRecord, error) {
	record, _, err := m.confirmedRecordState(client, key)
	return record, err
}
func (m *dkvsManager) putRecord(client *SatsNetDKVSClient, record *swire.DKVSRecord) (*swire.DKVSRecord, error) {
	if m == nil || client == nil || record == nil {
		return nil, dkvsindexer.ErrInvalidRecord
	}
	if err := m.prepareManagedWrite(client, []string{record.Key}); err != nil {
		return nil, err
	}
	var result *swire.DKVSRecord
	err := m.runTransport(func() error { var err error; result, err = m.putRecordCoordinated(client, record); return err })
	return result, err
}
func (m *dkvsManager) putRecordCoordinated(client *SatsNetDKVSClient, record *swire.DKVSRecord) (*swire.DKVSRecord, error) {
	if err := m.requireWritePaths(client, []string{record.Key}); err != nil {
		return nil, err
	}
	state, existing, err := m.currentKeyState(client, record.Key)
	if err != nil {
		return nil, err
	}
	if existing != nil && dkvsindexer.RecordHash(existing) == dkvsindexer.RecordHash(record) {
		return existing, nil
	}
	prepared := cloneDKVSRecord(record)
	if prepared.IssueHeight == 0 {
		height, err := m.refreshVerificationBestHeight(client)
		if err != nil {
			return nil, err
		}
		prepared.IssueHeight, prepared.Signature = height, nil
		if m.owner == nil {
			return nil, dkvsindexer.ErrInvalidSignature
		}
		m.owner.mutex.RLock()
		var signer common.Wallet
		if m.owner.wallet != nil {
			signer = m.owner.wallet.Clone()
		}
		m.owner.mutex.RUnlock()
		if signer == nil {
			return nil, dkvsindexer.ErrInvalidSignature
		}
		if err := SignDKVSRecord(signer, prepared); err != nil {
			return nil, err
		}
	}
	next := uint64(1)
	if state != nil && state.Status != dkvsindexer.KeyStateNeverSeen {
		if state.Seq == ^uint64(0) {
			return nil, dkvsindexer.ErrInvalidSequence
		}
		next = state.Seq + 1
	}
	if prepared.Seq != next {
		return nil, dkvsindexer.ErrInvalidSequence
	}
	precondition, err := statePrecondition(state)
	if err != nil {
		return nil, err
	}
	result, err := m.putBatchCASLocked(client, []dkvsindexer.CASMutation{{Record: prepared, Precondition: precondition}})
	if err != nil {
		return nil, err
	}
	if len(result.Records) != 1 {
		return nil, dkvsindexer.ErrInvalidRecord
	}
	return result.Records[0], nil
}
func (m *dkvsManager) putBatchCAS(client *SatsNetDKVSClient, mutations []dkvsindexer.CASMutation) (*DKVSBatchCASResult, error) {
	if m == nil || client == nil || len(mutations) == 0 {
		return nil, fmt.Errorf("DKVS manager write is unavailable")
	}
	keys := make([]string, 0, len(mutations))
	for _, mutation := range mutations {
		if mutation.Record == nil {
			return nil, dkvsindexer.ErrInvalidRecord
		}
		keys = append(keys, mutation.Record.Key)
	}
	if err := m.prepareManagedWrite(client, keys); err != nil {
		return nil, err
	}
	var result *DKVSBatchCASResult
	err := m.runTransport(func() error {
		if err := m.requireWritePaths(client, keys); err != nil {
			return err
		}
		var err error
		result, err = m.putBatchCASLocked(client, mutations)
		return err
	})
	return result, err
}
func (m *dkvsManager) putBatchCASLocked(client *SatsNetDKVSClient, mutations []dkvsindexer.CASMutation) (*DKVSBatchCASResult, error) {
	if len(mutations) == 0 || mutations[0].Record == nil {
		return nil, dkvsindexer.ErrInvalidRecord
	}
	return m.putBatchCASLockedWithOrigin(client, mutations, dkvsOutboxOrigin{Key: mutations[0].Record.Key})
}
func (m *dkvsManager) putBatchCASLockedWithOrigin(client *SatsNetDKVSClient, mutations []dkvsindexer.CASMutation, origin dkvsOutboxOrigin) (*DKVSBatchCASResult, error) {
	if m == nil || client == nil || len(mutations) == 0 {
		return nil, dkvsindexer.ErrInvalidRecord
	}
	result, err := client.putRecordBatchCASWithOrigin(mutations, origin)
	if err != nil {
		return nil, err
	}
	m.wakeSync()
	return writeResultToBatchResult(result), nil
}

func (m *dkvsManager) buildValueRecord(mutation dkvsValueMutation, seq uint64) (*swire.DKVSRecord, error) {
	if mutation.Owner == nil || mutation.Key == "" || seq == 0 {
		return nil, dkvsindexer.ErrInvalidRecord
	}
	if mutation.Tombstone {
		// The caller supplies the captured current record hash. Deletion is a
		// signed target-bound operation, without storage TTL or a fee proof.
		if len(mutation.Value) != chainhash.HashSize {
			return nil, dkvsindexer.ErrInvalidRecord
		}
		return NewDKVSSignedRecord(mutation.Owner, mutation.Key, mutation.Value,
			dkvsindexer.RecordOptions{Seq: seq, IssueHeight: mutation.IssueHeight, Flags: dkvsindexer.FlagTombstone})
	}
	value := append([]byte(nil), mutation.Value...)
	if mutation.BuildValue != nil {
		var err error
		value, err = mutation.BuildValue(seq)
		if err != nil {
			return nil, err
		}
	}
	options := dkvsindexer.RecordOptions{Seq: seq, IssueHeight: mutation.IssueHeight, TTL: mutation.Policy.TTL}
	switch mutation.Signature {
	case dkvsSignatureAccount:
		switch {
		case mutation.Policy.FreeLocal:
			return newDKVSAccountSignedRecordWithFreeLocal(mutation.Owner, mutation.Key, value, options)
		case mutation.Policy.Autopay != nil:
			return newDKVSAccountSignedRecordWithAutopay(mutation.Owner, mutation.Key, value, options, *mutation.Policy.Autopay)
		default:
			return NewDKVSAccountSignedRecord(mutation.Owner, mutation.Key, value, options)
		}
	case dkvsSignatureLegacy:
		switch {
		case mutation.Policy.FreeLocal:
			record, err := NewDKVSSignedRecord(mutation.Owner, mutation.Key, value, options)
			if err != nil {
				return nil, err
			}
			parsed, err := dkvsindexer.ParseKey(record.Key)
			if err != nil {
				return nil, err
			}
			proof, err := dkvsindexer.NewFreeLocalFeeProof(record.Key, parsed.Namespace, uint32(dkvsindexer.RecordSize(record)), dkvsindexer.RecordExpiryHeight(record))
			if err != nil {
				return nil, err
			}
			if err := AttachDKVSFeeProof(record, proof); err != nil {
				return nil, err
			}
			if err := SignDKVSRecord(mutation.Owner, record); err != nil {
				return nil, err
			}
			return record, nil
		case mutation.Policy.Autopay != nil:
			return newSignedRecordWithAutopay(mutation.Owner, mutation.Key, value, options, *mutation.Policy.Autopay)
		default:
			return NewDKVSSignedRecord(mutation.Owner, mutation.Key, value, options)
		}
	default:
		return nil, dkvsindexer.ErrInvalidSignature
	}
}
func (m *dkvsManager) putValues(client *SatsNetDKVSClient, values []dkvsValueMutation) ([]*dkvsValue, error) {
	if m == nil || client == nil || len(values) == 0 {
		return nil, ErrDKVSPathNotSynced
	}
	keys := make([]string, 0, len(values))
	for _, value := range values {
		if value.Key == "" || value.Owner == nil {
			return nil, dkvsindexer.ErrInvalidRecord
		}
		keys = append(keys, value.Key)
	}
	return m.updateValues(nil, client, keys, func(_ map[string]*dkvsValue, _ map[string]uint64) ([]dkvsValueMutation, error) { return values, nil })
}
func (m *dkvsManager) updateValues(ctx context.Context, client *SatsNetDKVSClient, keys []string, builder dkvsUpdateBuilder) ([]*dkvsValue, error) {
	if len(keys) == 0 {
		return nil, ErrDKVSPathNotSynced
	}
	return m.updateValuesWithOrigin(ctx, client, keys, builder, dkvsOutboxOrigin{Key: keys[0]}, false)
}

type accountCASGrant struct {
	scope, root    string
	worker         chan struct{}
	account, write *byte
}

func (m *dkvsManager) accountCASGrant(client *SatsNetDKVSClient) accountCASGrant {
	p := m.owner
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.dkvs != m || p.accountProfile == nil || !p.accountProfile.RecoveryConfigured ||
		len(p.accountSecret) != 32 || p.accountPassword == "" || client.replicaNamespace == "" {
		return accountCASGrant{}
	}
	primary, err := m.primaryClient()
	if err != nil || primary != client {
		return accountCASGrant{}
	}
	client.endpointMu.RLock()
	known := client.endpointID != ""
	client.endpointMu.RUnlock()
	if !known {
		return accountCASGrant{}
	}
	scope := m.sessionKey(client, "write")
	accountScope := m.sessionKey(client, "account-write:"+p.accountProfile.AccountID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return accountCASGrant{}
	}
	return accountCASGrant{scope: scope, root: p.accountProfile.RootFingerprint, worker: m.done,
		account: m.ready[accountScope], write: m.ready[scope]}
}

func (m *dkvsManager) updateValuesWithOrigin(ctx context.Context, client *SatsNetDKVSClient, keys []string, builder dkvsUpdateBuilder, origin dkvsOutboxOrigin, authoritativeFirst bool) ([]*dkvsValue, error) {
	if m == nil || client == nil || len(keys) == 0 || builder == nil {
		return nil, ErrDKVSPathNotSynced
	}
	if err := m.prepareManagedWriteContext(ctx, client, keys); err != nil {
		return nil, err
	}
	if authoritativeFirst {
		if err := m.ensureSubscription(ctx, client); err != nil {
			return nil, err
		}
	}
	var result []*dkvsValue
	var pendingReply *DKVSRequestPendingError
	err := m.runReadTransport(ctx, func() error {
		if err := m.requireWritePaths(client, keys); err != nil {
			return err
		}
		var grant accountCASGrant
		if origin.Domain == accountKVOutboxDomain {
			grant = m.accountCASGrant(client)
		}
		var err error
		result, err = m.updateValuesCoordinated(client.withRequestContext(ctx), keys, builder, origin)
		if pending, ok := err.(*DKVSRequestPendingError); ok && !pending.Committed && !pending.Durable &&
			pending.RequestID != "" && grant.write != nil && grant.account != nil {
			if _, backup := pending.Cause.(*backupSubmitError); backup && m.accountCASGrant(client) == grant {
				// Account sync retains the pending upload. Its refusal does not
				// revoke the previously verified session used by local business.
				pendingReply = pending
				return nil
			}
		}
		return err
	})
	if pendingReply != nil {
		return nil, pendingReply
	}
	return result, err
}
func (m *dkvsManager) updateValuesCoordinated(client *SatsNetDKVSClient, keys []string, builder dkvsUpdateBuilder, origin dkvsOutboxOrigin) ([]*dkvsValue, error) {
	managedKeys := keys
	allowed := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		allowed[key] = struct{}{}
	}
	for attempt := 0; attempt < 3; attempt++ {
		if origin.Domain == accountKVOutboxDomain {
			Log.Infof("account rebase diagnostic: at_ns=%d manager=%d phase=attempt key_tag=%s attempt=%d local_count=%d",
				time.Now().UnixNano(), m.owner.debugID, accountTraceScope(origin.Key), attempt+1, origin.Generation)
		}
		current := make(map[string]*dkvsValue, len(keys))
		nextSequence := make(map[string]uint64, len(keys))
		states := make(map[string]*dkvsindexer.DKVSKeyState, len(keys))
		records, readErr := newDKVSReplicaStore(m.owner.db).ReadSnapshot(client.replicaNamespace, keys)
		if readErr != nil {
			return nil, readErr
		}
		for _, key := range keys {
			state, record, err := m.localKeyState(key, records[key])
			if err != nil {
				return nil, err
			}
			states[key], current[key] = state, cloneDKVSValue(record)
			if state == nil || state.Status == dkvsindexer.KeyStateNeverSeen {
				nextSequence[key] = 1
			} else {
				if state.Seq == ^uint64(0) {
					return nil, dkvsindexer.ErrInvalidSequence
				}
				nextSequence[key] = state.Seq + 1
			}
		}
		values, err := builder(current, nextSequence)
		if err != nil {
			return nil, err
		}
		if len(values) == 0 {
			output := make([]*dkvsValue, 0, len(keys))
			for _, key := range keys {
				if current[key] != nil {
					output = append(output, current[key])
				}
			}
			return output, nil
		}
		writeHeight := uint64(0)
		for _, value := range values {
			if _, ok := allowed[value.Key]; !ok {
				return nil, fmt.Errorf("DKVS update returned unregistered key %s", value.Key)
			}
			if value.IssueHeight == 0 && writeHeight == 0 {
				writeHeight, err = m.refreshVerificationBestHeight(client)
				if err != nil {
					return nil, err
				}
			}
		}
		cas := make([]dkvsindexer.CASMutation, 0, len(values))
		for _, value := range values {
			seq := nextSequence[value.Key]
			if seq == 0 {
				return nil, dkvsindexer.ErrInvalidSequence
			}
			if value.IssueHeight == 0 {
				value.IssueHeight = writeHeight
			}
			if value.Tombstone {
				if current[value.Key] == nil || current[value.Key].record == nil {
					return nil, dkvsindexer.ErrRecordNotFound
				}
				target := dkvsindexer.RecordHash(current[value.Key].record)
				value.Value = append([]byte(nil), target[:]...)
			}
			record, err := m.buildValueRecord(value, seq)
			if err != nil {
				return nil, err
			}
			precondition, err := statePrecondition(states[value.Key])
			if err != nil {
				return nil, err
			}
			cas = append(cas, dkvsindexer.CASMutation{Record: record, Precondition: precondition})
		}
		result, err := m.putBatchCASLockedWithOrigin(client, cas, origin)
		if origin.Domain == accountKVOutboxDomain {
			Log.Infof("account rebase diagnostic: at_ns=%d manager=%d phase=submit-result key_tag=%s attempt=%d error_code=%s error_type=%T",
				time.Now().UnixNano(), m.owner.debugID, accountTraceScope(origin.Key), attempt+1, dkvsSyncErrorCode(err), err)
		}
		if err != nil {
			var pending *DKVSRequestPendingError
			if errors.As(err, &pending) {
				return nil, err
			}
			if attempt < 2 && isDKVSRebaseError(err) {
				if origin.Domain == accountKVOutboxDomain {
					Log.Infof("account rebase diagnostic: at_ns=%d phase=rebase-start key_tag=%s attempt=%d error_code=%s",
						time.Now().UnixNano(), accountTraceScope(origin.Key), attempt+1, dkvsSyncErrorCode(err))
				}
				if (errors.Is(err, dkvsindexer.ErrStaleGeneration) || IsDKVSErrorCode(err, dkvsindexer.ErrorCodeStaleGeneration)) && len(managedKeys) != 0 {
					prefixes := make([]string, 0, len(managedKeys))
					for _, key := range managedKeys {
						prefix, _, pathErr := dkvsManagedPathForKey(key)
						if pathErr != nil {
							return nil, pathErr
						}
						prefixes = append(prefixes, prefix)
					}
					prefixes, pathErr := normalizeWalletSubscriptionPrefixes(prefixes)
					if pathErr != nil {
						return nil, pathErr
					}
					if _, pathErr = m.syncManagedPrefixes(client, newDKVSReplicaStore(m.owner.db), prefixes, true); pathErr != nil {
						if origin.Domain == accountKVOutboxDomain {
							Log.Infof("account rebase diagnostic: at_ns=%d phase=rebase-prefix-failed key_tag=%s attempt=%d error_code=%s error_type=%T",
								time.Now().UnixNano(), accountTraceScope(origin.Key), attempt+1, dkvsSyncErrorCode(pathErr), pathErr)
						}
						return nil, pathErr
					}
				}
				if _, syncErr := m.syncManagedPrefixes(client, newDKVSReplicaStore(m.owner.db), m.managedPaths(), false); syncErr != nil {
					if origin.Domain == accountKVOutboxDomain {
						Log.Infof("account rebase diagnostic: at_ns=%d phase=rebase-receive-failed key_tag=%s attempt=%d error_code=%s error_type=%T",
							time.Now().UnixNano(), accountTraceScope(origin.Key), attempt+1, dkvsSyncErrorCode(syncErr), syncErr)
					}
					return nil, syncErr
				}
				if origin.Domain == accountKVOutboxDomain {
					Log.Infof("account rebase diagnostic: at_ns=%d phase=rebase-end key_tag=%s attempt=%d",
						time.Now().UnixNano(), accountTraceScope(origin.Key), attempt+1)
				}
				continue
			}
			return nil, err
		}
		output := make([]*dkvsValue, 0, len(result.Records))
		for _, record := range result.Records {
			output = append(output, cloneDKVSValue(record))
		}
		return output, nil
	}
	return nil, dkvsindexer.ErrWriteConflict
}
func (m *dkvsManager) registerDirectoriesLocked(client *SatsNetDKVSClient, store *dkvsReplicaStore, directories []string) error {
	if m == nil || client == nil || store == nil {
		return ErrDKVSPathNotSynced
	}
	prefixes, err := normalizeWalletSubscriptionPrefixes(directories)
	if err != nil {
		return err
	}
	m.mu.Lock()
	for _, prefix := range prefixes {
		m.paths[prefix] = struct{}{}
	}
	m.mu.Unlock()
	desired, err := m.desiredPrefixes(store, client.replicaNamespace)
	if err != nil {
		return err
	}
	if len(desired) == 0 {
		return nil
	}
	return m.refreshRequestedPrefixes(nil, client, prefixes, true)
}
func (m *dkvsManager) registerKeysLocked(client *SatsNetDKVSClient, store *dkvsReplicaStore, keys []string) error {
	prefixes := make([]string, 0, len(keys))
	for _, key := range keys {
		prefix, _, err := dkvsManagedPathForKey(key)
		if err != nil {
			return err
		}
		prefixes = append(prefixes, prefix)
	}
	return m.registerDirectoriesLocked(client, store, prefixes)
}
func (m *dkvsManager) refreshPaths(client *SatsNetDKVSClient, keys []string) error {
	if m == nil || m.owner == nil || m.owner.db == nil || client == nil {
		return ErrDKVSPathNotSynced
	}
	return m.registerKeysLocked(client, newDKVSReplicaStore(m.owner.db), keys)
}
func (m *dkvsManager) waitDirectoriesReady(client *SatsNetDKVSClient, directories []string) error {
	for _, directory := range directories {
		if _, err := dkvsindexer.ParsePrefix(directory); err != nil {
			return err
		}
	}
	// Child prefixes filter their registered collection; they do not own a
	// separate generation. Keys and directories use the same readiness gate.
	return m.waitPathsReady(nil, client, directories)
}
func (m *dkvsManager) rememberDirectories(directories []string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, prefix := range directories {
		prefix = strings.TrimSuffix(strings.TrimSpace(prefix), "/")
		if _, err := dkvsindexer.ParsePrefix(prefix); err == nil {
			m.paths[prefix] = struct{}{}
		}
	}
}
func (m *dkvsManager) rememberPaths(keys []string) {
	if m == nil {
		return
	}
	var prefixes []string
	for _, key := range keys {
		if prefix, _, err := dkvsManagedPathForKey(key); err == nil {
			prefixes = append(prefixes, prefix)
		}
	}
	m.rememberDirectories(prefixes)
}
func (m *dkvsManager) managedPaths() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]string, 0, len(m.paths))
	for path := range m.paths {
		result = append(result, path)
	}
	sort.Strings(result)
	return result
}

const dkvsBackgroundSyncErrorCode = "DKVS_SYNC_ERROR"

func dkvsSyncErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrAccountDBStopped) {
		return accountDBFailureCode
	}
	code := dkvsindexer.ErrorCodeOf(err)
	if code != dkvsindexer.ErrorCodeInvalidRecord {
		return string(code)
	}
	switch {
	case errors.Is(err, dkvsindexer.ErrInvalidRecord), errors.Is(err, dkvsindexer.ErrInvalidKey),
		errors.Is(err, dkvsindexer.ErrInvalidNamespace), errors.Is(err, dkvsindexer.ErrInvalidSignature),
		errors.Is(err, dkvsindexer.ErrInvalidCheckpoint), errors.Is(err, dkvsindexer.ErrInvalidSnapshot):
		return string(code)
	default:
		return dkvsBackgroundSyncErrorCode
	}
}
func (m *dkvsManager) setLastSyncError(err error) bool {
	if m == nil {
		return false
	}
	code, message, at := "", "", int64(0)
	if err != nil {
		code, message, at = dkvsSyncErrorCode(err), err.Error(), time.Now().UnixMilli()
	}
	m.mu.Lock()
	changed := m.lastSyncErrorCode != code || m.lastSyncError != message
	m.lastSyncErrorCode, m.lastSyncError, m.lastSyncErrorAt = code, message, at
	m.mu.Unlock()
	return changed
}
func (m *dkvsManager) lastSyncErrorStatus() (string, string, int64) {
	if m == nil {
		return "", "", 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastSyncErrorCode, m.lastSyncError, m.lastSyncErrorAt
}
func (m *dkvsManager) markReady(scope string) {
	if m == nil || scope == "" {
		return
	}
	m.mu.Lock()
	m.ready[scope] = new(byte)
	m.mu.Unlock()
}
func (m *dkvsManager) readyToken(scope string) *byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ready[scope]
}

func (m *dkvsManager) markNotReady(scope string) {
	if m == nil || scope == "" {
		return
	}
	m.mu.Lock()
	delete(m.ready, scope)
	m.mu.Unlock()
}
func (m *dkvsManager) scopeReady(scope string) bool {
	if m == nil || scope == "" {
		return false
	}
	m.mu.Lock()
	_, ok := m.ready[scope]
	m.mu.Unlock()
	return ok
}
func newDKVSManager(owner *Manager) *dkvsManager {
	manager := &dkvsManager{owner: owner, clients: make(map[string]*SatsNetDKVSClient), paths: make(map[string]struct{}),
		jobs: make(map[string]func(*dkvsStore) error), jobDue: make(map[string]time.Time),
		jobDeadline: make(map[string]time.Time), ready: make(map[string]*byte),
		pendingNotifies: make(map[string]struct{})}
	runtimeForDKVSManager(manager)
	return manager
}

// Only the coordinator slot is held across transport operations. Data-state
// mutexes remain available to the UI, cancellation, and domain callbacks.
func (m *dkvsManager) runTransport(operation func() error) (err error) {
	return m.runReadTransport(nil, operation)
}

func (m *dkvsManager) runReadTransport(caller context.Context, operation func() error) (err error) {
	if m == nil || operation == nil {
		return ErrDKVSPathNotSynced
	}
	ctx := caller
	if ctx == nil {
		ctx = m.requestContext()
	}
	for {
		if caller != nil && caller.Err() != nil {
			return caller.Err()
		}
		m.runMu.Lock()
		if !m.runActive {
			m.runActive, m.runDone = true, make(chan struct{})
			done := m.runDone
			m.runMu.Unlock()
			defer func() {
				if err != nil && (caller == nil || caller.Err() == nil) && isDKVSNetworkFailure(err) {
					// A failed submission can return an HTTP refusal over a
					// healthy connection. It still revokes remote write readiness.
					m.revokeOnlineGrants(isDKVSOutboxGlobalTransportFailure(err))
				}
				m.runMu.Lock()
				defer m.runMu.Unlock()
				if m.runDone == done {
					m.runActive, m.runDone = false, nil
					close(done)
				}
			}()
			return operation()
		}
		done := m.runDone
		m.runMu.Unlock()
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
func (p *Manager) ensureDKVSManager() *dkvsManager {
	if p == nil {
		return nil
	}
	p.dkvsInitMu.Lock()
	defer p.dkvsInitMu.Unlock()
	if p.dkvs == nil {
		p.dkvs = newDKVSManager(p)
	}
	return p.dkvs
}
func dkvsEndpointKey(scheme, host, proxy string) string {
	return strings.Join([]string{strings.TrimSpace(scheme), strings.TrimSpace(host), strings.TrimSpace(proxy)}, "\x00")
}
func (m *dkvsManager) clientFor(scheme, host, proxy string, http HttpClient) (*SatsNetDKVSClient, error) {
	if m == nil || strings.TrimSpace(host) == "" {
		return nil, fmt.Errorf("DKVS endpoint is not configured")
	}
	key := dkvsEndpointKey(scheme, host, proxy)
	m.mu.Lock()
	defer m.mu.Unlock()
	if client := m.clients[key]; client != nil {
		return client, nil
	}
	client := NewSatsNetDKVSClient(scheme, host, proxy, http)
	client.manager, client.replicaNamespace = m, m.owner.dkvsReplicaNamespaceFor(scheme, host, proxy)
	m.clients[key] = client
	return client, nil
}
func (m *dkvsManager) primaryClient() (*SatsNetDKVSClient, error) {
	if m == nil || m.owner == nil || m.owner.cfg == nil || m.owner.cfg.IndexerL2 == nil {
		return nil, fmt.Errorf("SatoshiNet DKVS indexer is not configured")
	}
	config := m.owner.cfg.IndexerL2
	if strings.TrimSpace(config.Host) == "" {
		return nil, fmt.Errorf("DKVS endpoint is not configured")
	}
	key := dkvsEndpointKey(config.Scheme, config.Host, config.Proxy)
	m.mu.Lock()
	defer m.mu.Unlock()
	client := m.clients[key]
	if client == nil {
		client = NewSatsNetDKVSClient(config.Scheme, config.Host, config.Proxy, m.owner.http)
		client.manager, client.replicaNamespace = m, m.owner.dkvsReplicaNamespace()
		m.clients[key] = client
	}
	return client, nil
}
func (m *dkvsManager) setCallback(callback func()) {
	if m != nil {
		m.mu.Lock()
		m.callback = callback
		m.mu.Unlock()
	}
}
func (m *dkvsManager) setStatusCallback(callback func()) {
	if m != nil {
		m.mu.Lock()
		m.statusCallback = callback
		m.mu.Unlock()
	}
}
func (m *dkvsManager) notifyStatusCallback() {
	if m == nil {
		return
	}
	m.mu.Lock()
	callback := m.statusCallback
	m.mu.Unlock()
	if callback != nil {
		callback()
	}
}
func (m *dkvsManager) notifyCallback() {
	if m == nil {
		return
	}
	m.mu.Lock()
	callback := m.callback
	m.mu.Unlock()
	if callback != nil {
		callback()
	}
}
func (m *dkvsManager) addObserver(observer func([]string)) {
	if m == nil || observer == nil {
		return
	}
	m.mu.Lock()
	m.observers = append(m.observers, observer)
	m.mu.Unlock()
}
func (m *dkvsManager) notifyObservers(paths []string) {
	if m == nil || len(paths) == 0 {
		return
	}
	m.mu.Lock()
	observers := append([]func([]string){}, m.observers...)
	m.mu.Unlock()
	for _, observer := range observers {
		observer(append([]string(nil), paths...))
	}
}

const dkvsNotificationJobID = "dkvs-notifications"

var errDKVSJobDeferred = errors.New("DKVS job dependency is not ready")

func (m *dkvsManager) enqueueNotifications(changes []string) {
	if m == nil {
		return
	}
	targets := notificationTargets(changes)
	if len(targets) == 0 {
		return
	}
	m.mu.Lock()
	for _, target := range targets {
		m.pendingNotifies[target] = struct{}{}
	}
	if !m.notifyQueued {
		m.notifyQueued = true
		m.jobs[dkvsNotificationJobID] = func(*dkvsStore) error { m.deliverNotifications(); return nil }
	}
	m.mu.Unlock()
	m.wakeSync()
}
func (m *dkvsManager) deliverNotifications() {
	if m == nil {
		return
	}
	m.mu.Lock()
	paths := make([]string, 0, len(m.pendingNotifies))
	for path := range m.pendingNotifies {
		paths = append(paths, path)
	}
	m.pendingNotifies, m.notifyQueued = make(map[string]struct{}), false
	observers, callback := append([]func([]string){}, m.observers...), m.callback
	m.mu.Unlock()
	sort.Strings(paths)
	for _, observer := range observers {
		observer(append([]string(nil), paths...))
	}
	if callback != nil {
		callback()
	}
}
func (m *dkvsManager) schedule(id string, job func(*dkvsStore) error) {
	if m == nil || strings.TrimSpace(id) == "" || job == nil {
		return
	}
	m.mu.Lock()
	m.jobs[id] = job
	delete(m.jobDue, id)
	delete(m.jobDeadline, id)
	m.mu.Unlock()
	m.wakeSync()
}

// Coalesce a replaceable snapshot job in the existing job map. Every local
// business mutation has already committed its dirty generation; only the
// network publication waits for a quiet interval, bounded by the first edit.
func (m *dkvsManager) scheduleCoalesced(id string, quiet, maximum time.Duration, job func(*dkvsStore) error) {
	if m == nil || strings.TrimSpace(id) == "" || job == nil || quiet <= 0 || maximum < quiet {
		return
	}
	now := time.Now()
	m.mu.Lock()
	// A later local notification must not postpone an explicit retry or wait.
	if _, pending := m.jobs[id]; pending && m.jobDue[id].IsZero() {
		m.jobs[id] = job
		m.mu.Unlock()
		m.wakeSync()
		return
	}
	deadline := m.jobDeadline[id]
	if deadline.IsZero() {
		deadline = now.Add(maximum)
		m.jobDeadline[id] = deadline
	}
	due := now.Add(quiet)
	if due.After(deadline) {
		due = deadline
	}
	m.jobs[id], m.jobDue[id] = job, due
	m.mu.Unlock()
	m.wakeSync()
}

func (m *dkvsManager) nextJobDue() time.Time {
	if m == nil {
		return time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var earliest time.Time
	for id, due := range m.jobDue {
		if _, pending := m.jobs[id]; pending && !due.IsZero() && (earliest.IsZero() || due.Before(earliest)) {
			earliest = due
		}
	}
	return earliest
}
func (m *dkvsManager) runPendingJobs(store *dkvsStore) error {
	if m == nil || store == nil {
		return nil
	}
	m.mu.Lock()
	jobs := make(map[string]func(*dkvsStore) error)
	now := time.Now()
	for id, job := range m.jobs {
		if due := m.jobDue[id]; !due.IsZero() && due.After(now) {
			continue
		}
		jobs[id] = job
		delete(m.jobs, id)
		delete(m.jobDue, id)
		delete(m.jobDeadline, id)
	}
	m.mu.Unlock()
	ids := make([]string, 0, len(jobs))
	for id := range jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var jobErr error
	for _, id := range ids {
		if err := m.owner.accountDBFailure(); err != nil &&
			(id == accountManagedStateJobID || id == accountRootWrapperJobID || id == "account-module-cleanup") {
			jobErr = errors.Join(jobErr, err)
			continue
		}
		job := jobs[id]
		if err := job(store); err != nil {
			if errors.Is(err, ErrAccountDBStopped) {
				// Recovery resumes from durable state in a fresh Manager, not
				// from a timer or a manual retry in this failed storage session.
				jobErr = errors.Join(jobErr, err)
				continue
			}
			deferred := errors.Is(err, errDKVSJobDeferred)
			m.mu.Lock()
			if _, replaced := m.jobs[id]; !replaced {
				m.jobs[id] = job
				if !isDKVSNonRetryableSyncError(err) {
					m.jobDue[id] = time.Now().Add(dkvsSyncRetryDelay)
				}
			}
			m.mu.Unlock()
			if !deferred {
				jobErr = errors.Join(jobErr, err)
			}
			// Keep the failed task, but let independent tasks (especially
			// confirmed-change notifications) finish this round.
		}
	}
	return jobErr
}
func (m *dkvsManager) start() bool {
	return m.startWorker(false)
}

func (m *dkvsManager) startWorker(discover bool) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startWorkerLocked(discover, discover)
}

func (m *dkvsManager) startWorkerLocked(discover, allowRecheck bool) bool {
	if m.stop != nil {
		return false
	}
	m.recheckOnOnline = false
	stop, done, wake := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	if discover {
		// A new discovery run must verify an earlier root miss against the node.
		m.rootOnline = nil
	}
	m.ready = make(map[string]*byte)
	m.stop, m.done, m.wake, m.stopping = stop, done, wake, false
	requestCtx := m.requestContextLocked()
	if discover {
		go m.runDiscovery(requestCtx, stop, done, wake, m.onlineEpoch, allowRecheck)
	} else {
		go m.run(stop, done, wake)
	}
	return true
}

// Each attempt ends its worker. Only a connectivity event can trigger the
// single follow-up to a cold check that failed while the network was down.
func (m *dkvsManager) runDiscovery(session context.Context, stop, done, wake chan struct{}, onlineEpoch uint64, allowRecheck bool) {
	ctx, cancel := context.WithTimeout(session, accountManagedDataReadyTimeout)
	err := m.owner.refreshAccountService(ctx, true)
	if err == nil {
		err = m.owner.ensureAccountCoreBindingForSync(ctx)
	}
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	cancel()
	m.setLastSyncError(err)
	if err != nil && session.Err() == nil && m.owner.cfg != nil && m.owner.cfg.Mode == SERVER_NODE {
		Log.Warningf("register Core wallet at startup: %v", err)
	}
	m.notifyStatusCallback()
	// Pair the activation check with completion: an activation racing this
	// boundary either continues this owned lifetime or starts after its release.
	m.owner.actionMonitorLock.Lock()
	running := m.owner.actionMonitorRunning
	m.owner.actionMonitorLock.Unlock()
	m.owner.mutex.RLock()
	m.mu.Lock()
	profile := m.owner.accountProfile
	configured := profile != nil && profile.RecoveryConfigured
	recheck := allowRecheck && !m.stopping && !configured && (profile == nil || profile.Activation == nil) &&
		(isDKVSNetworkFailure(err) || timedOut)
	if (configured || running && err == nil) && !m.stopping && m.done == done && m.owner.accountDBFailure() == nil {
		m.mu.Unlock()
		m.owner.mutex.RUnlock()
		if configured {
			m.owner.requestAccountSync()
		}
		m.run(stop, done, wake)
		return
	}
	if m.done == done && !m.stopping {
		m.stop, m.done, m.wake = nil, nil, nil
		if recheck {
			m.recheckAfterOnlineLocked(onlineEpoch)
		}
		// The Manager remains usable after discovery. Its per-key mutex
		// identities must survive concurrent explicit activation/recovery.
	}
	close(done)
	m.mu.Unlock()
	m.owner.mutex.RUnlock()
}

func (m *dkvsManager) recheckAfterOnlineLocked(epoch uint64) {
	if m.onlineEpoch != epoch {
		m.startWorkerLocked(true, false)
	} else {
		m.recheckOnOnline = true
	}
}

func (m *dkvsManager) stopAndWait() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.recheckOnOnline = false
	stop, done := m.stop, m.done
	if m.cancelRequests != nil {
		m.cancelRequests()
	}
	if stop == nil {
		m.requestCtx, m.cancelRequests = nil, nil
		releaseDKVSManagerRuntime(m)
		m.mu.Unlock()
		return
	}
	if !m.stopping {
		m.stopping = true
		close(stop)
	}
	m.mu.Unlock()
	<-done
	m.mu.Lock()
	if m.done == done {
		m.stop, m.done, m.wake, m.requestCtx, m.cancelRequests, m.stopping = nil, nil, nil, nil, nil, false
		releaseDKVSManagerRuntime(m)
	}
	m.mu.Unlock()
}
func (m *dkvsManager) wakeSync() {
	if m == nil {
		return
	}
	m.mu.Lock()
	wake, stopping := m.wake, m.stopping
	m.mu.Unlock()
	if wake == nil || stopping {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}
func (m *dkvsManager) requestContext() context.Context {
	if m == nil {
		return context.Background()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requestContextLocked()
}

func (m *dkvsManager) requestContextLocked() context.Context {
	if m.requestCtx == nil {
		m.requestCtx, m.cancelRequests = context.WithCancel(context.Background())
	}
	return m.requestCtx
}

func (m *dkvsManager) requestScope(caller context.Context) (context.Context, context.CancelFunc) {
	session := m.requestContext()
	if caller == nil {
		return context.WithCancel(session)
	}
	ctx, cancel := context.WithCancel(caller)
	stop := context.AfterFunc(session, cancel)
	if session.Err() != nil {
		cancel()
	}
	return ctx, func() {
		stop()
		cancel()
	}
}
func (p *Manager) markDKVSStateDirty() {
	if manager := p.ensureDKVSManager(); manager != nil {
		manager.wakeSync()
	}
}

func (m *dkvsManager) sessionKey(client *SatsNetDKVSClient, kind string) string {
	client.endpointMu.RLock()
	endpoint := client.endpointID
	client.endpointMu.RUnlock()
	return kind + "\x00" + client.replicaNamespace + "\x00" + client.Scheme + "://" + client.Host + "/" + client.Proxy + "\x00" + endpoint
}
func (m *dkvsManager) prepareManagedWrite(client *SatsNetDKVSClient, keys []string) error {
	return m.prepareManagedWriteContext(nil, client, keys)
}

func (m *dkvsManager) prepareManagedWriteContext(ctx context.Context, client *SatsNetDKVSClient, keys []string) error {
	m.rememberPaths(keys)
	if err := m.requirePathsReady(client, keys); err != nil && !errors.Is(err, ErrDKVSPathNotSynced) {
		return err
	}
	if m.scopeReady(m.sessionKey(client, "read")) && !m.scopeReady(m.sessionKey(client, "write")) {
		return ErrDKVSPathNotSynced
	}
	if !m.scopeReady(m.sessionKey(client, "write")) || m.requirePathsReady(client, keys) != nil {
		if err := m.ensureSubscription(ctx, client); err != nil {
			return err
		}
	}
	return m.requireWritePaths(client, keys)
}

// Local catalog edits need an online verified session, but may create a newer
// overlay while an earlier signed write is in flight. Submission still checks
// the outbox separately, so an unresolved intent cannot be submitted again.
func (m *dkvsManager) requireOnlinePaths(client *SatsNetDKVSClient, keys []string) error {
	if !m.scopeReady(m.sessionKey(client, "write")) {
		Log.Debugf("DKVS paths rejected: phase=write_session read_ready=%t keys=%d",
			m.scopeReady(m.sessionKey(client, "read")), len(keys))
		return ErrDKVSPathNotSynced
	}
	return m.requirePathsReady(client, keys)
}
func (m *dkvsManager) requireOnlineGroup(client *SatsNetDKVSClient, keys []string) error {
	if !m.scopeReady(m.sessionKey(client, "write")) {
		return ErrDKVSPathNotSynced
	}
	return m.requireGroupReady(client, keys)
}
func (m *dkvsManager) requireWritePaths(client *SatsNetDKVSClient, keys []string) error {
	if err := m.requireOnlinePaths(client, keys); err != nil {
		return err
	}
	entries, err := newDKVSReplicaStore(m.owner.db).LoadOutbox(client.replicaNamespace)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.State == DKVSOutboxAcknowledged && entry.OriginDomain == accountKVOutboxDomain {
			covered, err := m.owner.accountKVACKCovered(entry)
			if err != nil {
				return err
			}
			if covered {
				continue
			}
		}
		dependencies, err := dkvsOutboxEntryDependencies(entry)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if _, blocked := dependencies[dkvsOutboxDependencyKey(key)]; blocked {
				return ErrDKVSPathNotSynced
			}
		}
	}
	return nil
}

func (m *dkvsManager) invalidateOnlineSession() {
	m.revokeOnlineGrants(true)
}

func (m *dkvsManager) revokeOnlineGrants(disconnected bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if disconnected {
		m.rootOnline = nil
	}
	for key := range m.ready {
		if strings.HasPrefix(key, "write\x00") {
			delete(m.ready, key)
		}
	}
	m.mu.Unlock()
	if m.owner != nil && m.owner.db != nil {
		_ = newDKVSReplicaStore(m.owner.db).MarkOfflineReady(m.owner.dkvsReplicaNamespace())
	}
}

// readSnapshot captures all activation keys in the existing local transaction.
func (s *dkvsStore) readSnapshot(keys ...string) (map[string]*dkvsValue, error) {
	if err := s.WaitReady(keys...); err != nil {
		return nil, err
	}
	records, err := newDKVSReplicaStore(s.manager.owner.db).ReadSnapshot(s.client.replicaNamespace, keys)
	if err != nil {
		return nil, err
	}
	values := make(map[string]*dkvsValue, len(keys))
	for _, key := range keys {
		if record := records[key]; record != nil {
			value, err := s.verifiedValue(record, key, dkvsindexer.RecordVerificationOptions{})
			if err != nil {
				return nil, err
			}
			values[key] = value
		}
	}
	return values, nil
}
