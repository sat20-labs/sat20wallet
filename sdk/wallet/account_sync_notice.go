package wallet

import (
	"bytes"
	"context"
	"errors"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

type accountSyncOutcome uint8

const (
	accountSyncApplied accountSyncOutcome = iota + 1
	accountSyncAligned
	accountSyncNoBackup
)

type accountSyncNotice struct {
	provider     string
	scope        string
	outcome      accountSyncOutcome
	accountID    string
	generation   uint64
	walletID     int64
	accountIndex uint32
	manager      *dkvsManager
	client       *SatsNetDKVSClient
	session      string
	run          chan struct{}
	ctx          context.Context
	applied      *accountScopeResult
	aligned      accountAlignRev
	echo         bool
	echoEpoch    uint64
	echoProof    *accountEchoProof
}

// Each observer receives its confirmed scopes together, after a successful
// pass. Callbacks must not wait on account sync.
type accountSyncObserver interface {
	onAccountSync([]accountSyncNotice)
}

// Keep fingerprints and generations, not the potentially large value bodies.
type accountScopeResult struct {
	notice        accountSyncNotice
	entry         account.ManagedEntry
	rowGeneration uint64
	confirmed     uint64
	captured      uint64
	recordHash    string
	baseOnly      bool
	ackHash       string
}

type accountEchoProof struct {
	result *accountScopeResult
	scope  string
	write  *byte
	prefix string
	part   dkvsindexer.ActiveMeta
}

// Exact signed row observed before dispatch; the RGB cold worker never
// attaches a delayed notification to a newer row with the same session.
type accountAlignRev struct {
	entry                              account.ManagedEntry
	rowGeneration, confirmed, captured uint64
	seq                                uint64
	recordHash                         string
}

func accountAlignRevision(entry account.ManagedEntry, row *accountLocalKV, recordHash string, seq uint64) accountAlignRev {
	return accountAlignRev{entry: entry, rowGeneration: row.Generation, confirmed: row.Confirmed,
		captured: row.Captured, seq: seq, recordHash: recordHash}
}

func (p *Manager) alignedNoticeCurrentLocked(n accountSyncNotice) bool {
	rev := n.aligned
	if n.outcome != accountSyncAligned || rev.recordHash == "" ||
		rev.entry.Provider != n.provider || rev.entry.Scope != n.scope {
		return false
	}
	row, err := p.readAccountLocal(n.accountID, n.provider, n.scope)
	return err == nil && row != nil && row.Key == rev.entry.Key && row.Codec == rev.entry.Codec &&
		row.Generation == rev.rowGeneration && row.Confirmed == rev.confirmed && row.Captured == rev.captured &&
		!row.Deleted && !row.Restoring && !row.Conflict && row.LastError == "" && len(row.ConflictValue) == 0 &&
		row.Baseline != nil && row.Baseline.Seq == rev.seq && dkvsindexer.RecordHash(row.Baseline).String() == rev.recordHash
}

// A successful Import can be a no-op. Only the provider can report whether
// its committed business data actually changed.
type accountImportReporter interface {
	importWithChanges(AccountManagedDataCatalog, []AccountManagedDataPayload) (bool, error)
}

// The caller holds the Manager mutex. Resolve the scope from the pass's
// current catalog so changes to other scopes do not invalidate it.
func (p *Manager) accountNoticeScopeLocked(catalog AccountManagedDataCatalog, root, scope string) bool {
	if p.accountProfile == nil || p.accountProfile.AccountID != catalog.AccountID ||
		p.accountProfile.RootFingerprint != root || p.cfg == nil || p.cfg.Chain != catalog.Network {
		return false
	}
	if scope == AccountManagedDataGlobalScope {
		return true
	}
	selected, err := accountScopeCatalog(catalog, scope)
	return err == nil && accountWalletHasScope(p.walletInfoMap[selected.Scopes[0].WalletID], catalog.Network, scope)
}

// A fresh receive or a current, verified Watch replica can establish alignment.
// Equal payloads alone may describe a migration or an earlier generation.
func (p *Manager) stageAccountResult(results *[]accountScopeResult, store *dkvsStore, snapshot *accountManagementSyncSnapshot,
	catalog AccountManagedDataCatalog, entry account.ManagedEntry, outcome accountSyncOutcome,
	observed *dkvsValue, row *accountLocalKV, reused, baseOnly bool) {
	_, ok := p.accountProvider(entry.Provider).(accountSyncObserver)
	if !ok || entry.Deleted ||
		catalog.AccountID != snapshot.profile.AccountID || catalog.Network != snapshot.network ||
		(observed != nil && (observed.record == nil || observed.record.Key != entry.Key || dkvsindexer.IsTombstone(observed.record.Flags))) {
		return
	}
	result := accountScopeResult{entry: entry, baseOnly: baseOnly}
	verified := func() bool {
		p.mutex.RLock()
		defer p.mutex.RUnlock()
		if p.wallet == nil || p.status == nil || p.accountDBFailure() != nil || p.dkvs != store.manager ||
			!p.accountNoticeScopeLocked(catalog, snapshot.profile.RootFingerprint, entry.Scope) ||
			(store.readCtx != nil && store.readCtx.Err() != nil) {
			return false
		}
		client, err := store.manager.primaryClient()
		if err != nil || client != store.client || (reused && (!store.watchCovers(entry.Key) ||
			store.accountWatch.accountID != catalog.AccountID || store.accountWatch.generation != snapshot.generation)) {
			return false
		}
		live, err := p.readAccountLocal(snapshot.profile.AccountID, entry.Provider, entry.Scope)
		if err != nil {
			return false
		}
		current, err := store.getConfirmedVerified(entry.Key, dkvsindexer.RecordVerificationOptions{})
		if store.manager.requireOnlineGroup(store.client, []string{entry.Key}) != nil || (reused && !store.watchCovers(entry.Key)) {
			return false
		}
		var verified bool
		if observed == nil {
			verified = errors.Is(err, ErrDKVSRecordNotFound) && (!reused || store.moduleAbsenceAtCurrentHeight(entry.Key)) &&
				((live == nil && row == nil) || (live != nil && row != nil && live.Generation == row.Generation &&
					live.Confirmed == 0 && live.Baseline == nil && !live.Deleted && !live.Restoring && !live.Conflict &&
					live.LastError == "" && len(live.ConflictValue) == 0))
		} else if err == nil && current != nil && current.record != nil && live != nil && row != nil &&
			live.Generation == row.Generation && live.Codec == entry.Codec &&
			dkvsindexer.RecordHash(current.record) == dkvsindexer.RecordHash(observed.record) {
			verified = sameConfirmedAccountRecord(live, observed, p.accountProfile)
			if baseOnly {
				// The normal merge compared this baseline with the incoming
				// payload after clearing pending sends. A newer local capture
				// does not change the exact remote baseline for that comparison.
				verified = live.Key == entry.Key && !live.Deleted && !live.Restoring && !live.Conflict && live.LastError == "" &&
					len(live.ConflictValue) == 0 && live.Confirmed != 0 && live.Confirmed == row.Confirmed && live.Confirmed < live.Generation &&
					live.Captured == row.Captured && live.Captured >= live.Confirmed && live.Baseline != nil && row.Baseline != nil &&
					dkvsindexer.RecordHash(live.Baseline) == dkvsindexer.RecordHash(row.Baseline) &&
					dkvsindexer.RecordHash(row.Baseline) == dkvsindexer.RecordHash(observed.record)
			}
		}
		if !verified {
			return false
		}
		result.notice = accountSyncNotice{provider: entry.Provider, scope: entry.Scope, outcome: outcome,
			accountID: catalog.AccountID, generation: p.accountGeneration,
			walletID: p.status.CurrentWallet, accountIndex: p.status.CurrentAccount,
			manager: store.manager, client: client, session: store.manager.sessionKey(client, "read")}
		if live != nil {
			result.rowGeneration = live.Generation
			result.confirmed, result.captured = live.Confirmed, live.Captured
		}
		if observed == nil {
			result.notice.outcome = accountSyncNoBackup
		} else {
			result.recordHash = dkvsindexer.RecordHash(observed.record).String()
		}
		store.manager.mu.Lock()
		result.notice.run = store.manager.done
		if baseOnly {
			result.notice.echoEpoch = store.manager.accountEchoEpoch
		}
		store.manager.mu.Unlock()
		return true
	}()
	if verified {
		*results = append(*results, result)
	}
}

// The caller holds p.mutex.
func (p *Manager) accountNoticeCurrentLocked(notice accountSyncNotice) bool {
	if notice.ctx != nil && notice.ctx.Err() != nil ||
		p.wallet == nil || p.status == nil || p.accountProfile == nil || p.accountDBFailure() != nil ||
		p.accountProfile.AccountID != notice.accountID || p.accountGeneration != notice.generation ||
		p.status.CurrentWallet != notice.walletID || p.status.CurrentAccount != notice.accountIndex ||
		p.dkvs == nil || p.dkvs != notice.manager {
		return false
	}
	client, err := notice.manager.primaryClient()
	if err != nil || client != notice.client || notice.manager.sessionKey(client, "read") != notice.session {
		return false
	}
	notice.manager.mu.Lock()
	defer notice.manager.mu.Unlock()
	return notice.manager.done == notice.run && !notice.manager.stopping &&
		(!notice.echo || notice.echoEpoch == notice.manager.accountEchoEpoch)
}

// Caller owns m.mu. This only revokes the in-memory offer to deliver an old
// successful pass's notification, not the original account/transport grants.
func (m *dkvsManager) invalidateAccountEchoLocked() {
	m.accountEchoEpoch++
	m.accountAlignedEcho = nil
}

// Caller owns the Manager mutex; account and wallet selection already use it.
func (p *Manager) invalidateAccountEcho() {
	if m := p.dkvs; m != nil {
		m.mu.Lock()
		m.invalidateAccountEchoLocked()
		m.mu.Unlock()
	}
}

// A later normal account pass may reconfirm the exact receipt of a committed
// import whose original pass failed elsewhere. Keep no payload or retry work.
func (p *Manager) rememberAppliedResults(results []accountScopeResult) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	for key, result := range p.accountAppliedResults {
		if !p.accountNoticeCurrentLocked(result.notice) {
			delete(p.accountAppliedResults, key)
		}
	}
	for _, result := range results {
		if result.notice.outcome != accountSyncApplied || !p.accountNoticeCurrentLocked(result.notice) {
			continue
		}
		if p.accountAppliedResults == nil {
			p.accountAppliedResults = make(map[string]*accountScopeResult)
		}
		p.accountAppliedResults[result.entry.Key] = &result
	}
}

// The observer calls this under p.mutex after accepting the actual result.
func (p *Manager) consumeAppliedResult(notice accountSyncNotice) {
	if applied := notice.applied; applied != nil && p.accountAppliedResults[applied.entry.Key] == applied {
		delete(p.accountAppliedResults, applied.entry.Key)
	}
}

func (p *Manager) deliverAccountResults(ctx context.Context, store *dkvsStore, snapshot *accountManagementSyncSnapshot,
	catalog AccountManagedDataCatalog, results []accountScopeResult) {
	byProvider := make(map[string][]accountSyncNotice)
	for _, result := range results {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		var aligned accountAlignRev
		if p.accountResultStillCurrent(ctx, store, snapshot, catalog, result, &aligned) {
			notice := result.notice
			p.mutex.Lock()
			if applied := p.accountAppliedResults[result.entry.Key]; applied != nil {
				result.notice.outcome = accountSyncApplied
				if notice.outcome != accountSyncNoBackup && *applied == result {
					notice.outcome, notice.applied = accountSyncApplied, applied
				} else {
					delete(p.accountAppliedResults, result.entry.Key)
				}
			}
			p.mutex.Unlock()
			if notice.outcome == accountSyncAligned {
				notice.aligned = aligned
			}
			notice.ctx = ctx
			byProvider[notice.provider] = append(byProvider[notice.provider], notice)
		}
	}
	p.notifyAccountScopes(ctx, byProvider)
}

func (p *Manager) notifyAccountScopes(ctx context.Context, byProvider map[string][]accountSyncNotice) {
	for provider, notices := range byProvider {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		if observer, ok := p.accountProvider(provider).(accountSyncObserver); ok {
			observer.onAccountSync(notices)
		}
	}
}

// Caller holds the Manager read lock and just proved the entire Echo from
// the original Watch vector. Only the observer's final gate may consume it.
func (p *Manager) takeAccountEchoLocked(ctx context.Context, store *dkvsStore, keys []string,
	rows map[string]*accountLocalKV, records map[string]*dkvsValue) map[string][]accountSyncNotice {
	m, view := store.manager, store.accountWatch
	session := m.sessionKey(store.client, "read")
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.accountAlignedEcho) == 0 || view.receive == nil || p.wallet == nil || p.status == nil || p.accountDBFailure() != nil ||
		(ctx != nil && ctx.Err() != nil) || m.done != view.run || m.stopping ||
		m.ready[view.scope] != view.write || m.jointReceive != view.receive {
		return nil
	}
	var byProvider map[string][]accountSyncNotice
	for _, key := range keys {
		result := m.accountAlignedEcho[key]
		if result == nil {
			continue
		}
		notice, row, record := result.notice, rows[key], records[key]
		prefix, _, err := dkvsManagedPathForKey(key)
		part, covered := view.receive.parts[prefix]
		if notice.manager != m || notice.client != store.client || notice.run != view.run ||
			notice.session != session || notice.echoEpoch != m.accountEchoEpoch ||
			notice.accountID != view.accountID || notice.generation != view.generation ||
			notice.walletID != p.status.CurrentWallet || notice.accountIndex != p.status.CurrentAccount ||
			row == nil || row.Generation != result.rowGeneration || row.Captured != result.rowGeneration ||
			row.Provider != result.entry.Provider || row.Scope != result.entry.Scope || row.Codec != result.entry.Codec ||
			record == nil || record.Hash != result.ackHash || err != nil || !covered {
			delete(m.accountAlignedEcho, key)
			continue
		}
		if p.accountAppliedResults[key] != nil {
			continue // An ordinary Applied result has priority.
		}
		if byProvider == nil {
			byProvider = make(map[string][]accountSyncNotice)
		}
		notice.echo, notice.ctx = true, ctx
		notice.echoProof = &accountEchoProof{result: result, scope: view.scope, write: view.write, prefix: prefix, part: part}
		byProvider[notice.provider] = append(byProvider[notice.provider], notice)
	}
	return byProvider
}

// Caller holds the observer's final Manager lock and checked the delegating
// notice. The exact proved collection part may survive a newer joint Watch
// of unrelated collections, but neither a new write grant nor a changed row.
func (p *Manager) consumeAccountEchoLocked(notice *accountSyncNotice) bool {
	proof := notice.echoProof
	if proof == nil {
		return true
	}
	result, m := proof.result, notice.manager
	if p.accountAppliedResults[result.entry.Key] != nil {
		return false
	}
	row, err := p.readAccountLocal(notice.accountID, notice.provider, notice.scope)
	if err != nil || row == nil || row.Key != result.entry.Key || row.Codec != result.entry.Codec ||
		row.Generation != result.rowGeneration || row.Confirmed != row.Generation || row.Captured != row.Generation ||
		row.Deleted || row.Restoring || row.Conflict || row.LastError != "" || len(row.ConflictValue) != 0 ||
		!accountStorageConfirmed(row, p.accountProfile) || row.Baseline == nil ||
		!bytes.Equal(row.Value, row.Baseline.Value) || dkvsindexer.RecordHash(row.Baseline).String() != result.ackHash {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	receive := m.jointReceive
	if m.accountAlignedEcho[result.entry.Key] != result || m.accountEchoEpoch != notice.echoEpoch ||
		m.done != notice.run || m.stopping || m.ready[proof.scope] != proof.write || receive == nil ||
		receive.run != notice.run || receive.scope != proof.scope || receive.source != notice.client.RESTClient ||
		receive.namespace != notice.client.replicaNamespace || (notice.ctx != nil && notice.ctx.Err() != nil) {
		return false
	}
	part, present := receive.parts[proof.prefix]
	if !present || !sameDKVSActiveMeta(part, proof.part) {
		return false
	}
	delete(m.accountAlignedEcho, result.entry.Key)
	notice.aligned = accountAlignRevision(result.entry, row, result.ackHash, row.Baseline.Seq)
	notice.echo, notice.echoProof = false, nil // Drop the transient Watch proof after consuming the exact row.
	return true
}

func (p *Manager) accountResultStillCurrent(ctx context.Context, store *dkvsStore, snapshot *accountManagementSyncSnapshot,
	catalog AccountManagedDataCatalog, result accountScopeResult, aligned *accountAlignRev) (matched bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	defer func() {
		if matched {
			m := store.manager
			m.mu.Lock()
			delete(m.accountAlignedEcho, result.entry.Key)
			m.mu.Unlock()
		}
	}()
	notice, entry := result.notice, result.entry
	if !p.accountNoticeCurrentLocked(notice) ||
		!p.accountNoticeScopeLocked(catalog, snapshot.profile.RootFingerprint, entry.Scope) ||
		(store.readCtx != nil && store.readCtx.Err() != nil) {
		return false
	}
	live, err := p.readAccountLocal(notice.accountID, notice.provider, notice.scope)
	if err != nil || live != nil && (live.Generation != result.rowGeneration || live.Deleted || live.Restoring ||
		live.Conflict || live.LastError != "" || len(live.ConflictValue) != 0) {
		return false
	}
	current, err := store.getConfirmedVerified(entry.Key, dkvsindexer.RecordVerificationOptions{})
	if store.manager.requireOnlineGroup(notice.client, []string{entry.Key}) != nil {
		return false
	}
	if notice.outcome == accountSyncNoBackup && errors.Is(err, ErrDKVSRecordNotFound) {
		return live == nil && result.rowGeneration == 0 || live != nil && live.Confirmed == 0 && live.Baseline == nil
	}
	if err != nil || live == nil || live.Codec != entry.Codec || current == nil || current.record == nil {
		return false
	}
	currentHash := dkvsindexer.RecordHash(current.record).String()
	if result.baseOnly && currentHash == result.recordHash && live.Baseline != nil && live.Key == entry.Key &&
		live.Confirmed == result.confirmed && live.Captured == result.captured {
		if dkvsindexer.RecordHash(live.Baseline).String() != result.recordHash {
			return false
		}
		if notice.outcome == accountSyncAligned {
			*aligned = accountAlignRevision(entry, live, result.recordHash, current.record.Seq)
		}
		return true
	}
	// First backup or republishing an already compared local edit during the
	// pass does not replace the verified input that originally staged it.
	confirmed := (currentHash == result.recordHash || result.baseOnly || notice.outcome == accountSyncNoBackup) &&
		sameConfirmedAccountRecord(live, current, p.accountProfile)
	if !confirmed && result.baseOnly && notice.outcome == accountSyncAligned &&
		result.ackHash != "" && currentHash == result.recordHash && currentHash != result.ackHash &&
		!bytes.Equal(live.Value, current.Value) && live.Key == entry.Key && live.Baseline != nil &&
		live.Confirmed == result.rowGeneration && live.Captured == result.rowGeneration &&
		live.Captured == live.Confirmed && dkvsindexer.RecordHash(live.Baseline).String() == result.ackHash &&
		(ctx == nil || ctx.Err() == nil) {
		// installReceivedStates takes the same owner mutex for writing.
		// Arm while the original old-replica check is still protected; an
		// earlier exact Watch instead lets the ordinary result win above.
		m := store.manager
		m.mu.Lock()
		if notice.run != nil && m.done == notice.run && !m.stopping && notice.echoEpoch == m.accountEchoEpoch {
			if m.accountAlignedEcho == nil {
				m.accountAlignedEcho = make(map[string]*accountScopeResult)
			}
			m.accountAlignedEcho[entry.Key] = &result
		}
		m.mu.Unlock()
	}
	if confirmed && notice.outcome == accountSyncAligned {
		*aligned = accountAlignRevision(entry, live, currentHash, current.record.Seq)
	}
	return confirmed
}
