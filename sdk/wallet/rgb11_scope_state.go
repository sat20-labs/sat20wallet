package wallet

import (
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"golang.org/x/sync/singleflight"
	"maps"
	"slices"
	"sync"
	"time"
)

type rgb11ScopeBackupState struct {
	ReconciliationState  string
	ColdCarrierCheck     string
	ProofFaults          []rgb11wallet.ProofFault
	ReservationConflicts map[string]bool
	coldStartup          rgb11ColdStartup
	firstAnchor          *accountSyncNotice
	coldAligned          *rgb11ColdAuth
	coldRetry            *rgb11ColdRetry
}

type rgb11ColdRetry struct {
	tip      RGB11L1ChainPoint
	frontier l1PublicationView
	active   bool
}

type rgb11ColdStartup uint8

const (
	rgb11ColdAwaitAccount rgb11ColdStartup = iota + 1
	rgb11ColdReady
	rgb11ColdObservePending // Account aligned; allow observation while keeping spend protection.
)

type rgb11ScopeReconciliation struct {
	running  bool
	stopped  bool
	stop     chan struct{}
	wake     chan struct{}
	attempts uint64
}

type rgb11ScopeStateRegistry struct {
	mu                    sync.RWMutex
	sendFlights           singleflight.Group
	assetViewFlights      singleflight.Group
	ledgers               map[string]*rgbLedger
	revisions             map[string]uint64
	patches               map[string]*rgbViewPatch
	assetViews            map[string]*l1AssetView
	byPoint, byScript     assetOwners
	assetGenerations      map[string]uint64
	assetPublisher        *Manager
	assetPublishPending   map[string]struct{}
	assetPublishRunning   bool
	stpObservedTip        rgbSTPIndexTip
	stpReconciledTip      rgbSTPIndexTip
	stpIndexPending       rgbSTPIndexTip
	stpIndexRunning       bool
	stpWake               chan<- struct{}
	stpIndexRoots         map[string]*rgbSTPIndexRoot
	stpChannels, stpDirty map[string]*Channel
	stpFunding            assetOwners
	stpProjectionEpoch    uint64
	poolSources           rgbPoolSources
	// The reservation directory follows the manager maps under Manager.mutex.
	closeWork               map[int64]*ClosingReservation
	spliceWork              map[int64]*SplicingReservation
	forceSettleReady        map[[32]byte]rgbForceCloseReady
	spliceSettleReady       map[[32]byte]rgbSpliceReadyAt
	states                  map[string]rgb11ScopeBackupState
	reconciliations         map[string]*rgb11ScopeReconciliation
	retryDelay              time.Duration
	coldRetryAfter          time.Time
	reconciliationWG        sync.WaitGroup
	reconciliationLifecycle sync.Mutex
	chainRefresh            sync.Mutex
	stopping                bool
}

func newRGB11ScopeStateRegistry() *rgb11ScopeStateRegistry {
	return &rgb11ScopeStateRegistry{
		closeWork: make(map[int64]*ClosingReservation), spliceWork: make(map[int64]*SplicingReservation),
		stpIndexRoots: make(map[string]*rgbSTPIndexRoot), stpFunding: make(assetOwners),
		stpChannels: make(map[string]*Channel), stpDirty: make(map[string]*Channel),
		ledgers: make(map[string]*rgbLedger), revisions: make(map[string]uint64), patches: make(map[string]*rgbViewPatch),
		assetViews: make(map[string]*l1AssetView), byPoint: make(assetOwners), byScript: make(assetOwners),
		assetGenerations: make(map[string]uint64),
		states:           make(map[string]rgb11ScopeBackupState),
		reconciliations:  make(map[string]*rgb11ScopeReconciliation),
		retryDelay:       rgb11ChainReconciliationRetryDelay,
	}
}

func (r *rgb11ScopeStateRegistry) load(scope string) rgb11ScopeBackupState {
	if r == nil || scope == "" {
		return rgb11ScopeBackupState{ReconciliationState: "idle"}
	}
	r.mu.RLock()
	state := r.states[scope]
	r.mu.RUnlock()
	if state.ReconciliationState == "" {
		state.ReconciliationState = "idle"
	}
	// The startup wait overlays carrier health. Finishing a local-only
	// startup must reveal the previous result, including any error or partial check.
	if state.coldStartup != 0 && !rgb11ColdCarrierScopeUnverified(state.ColdCarrierCheck) {
		state.ColdCarrierCheck = "syncing"
	}
	return state
}

func (r *rgb11ScopeStateRegistry) update(scope string, apply func(*rgb11ScopeBackupState)) {
	if r == nil || scope == "" || apply == nil {
		return
	}
	r.mu.Lock()
	state := r.states[scope]
	if state.ReconciliationState == "" {
		state.ReconciliationState = "idle"
	}
	oldFaults := state.ProofFaults
	oldConflicts := state.ReservationConflicts
	apply(&state)
	r.states[scope] = state
	if !slices.EqualFunc(oldFaults, state.ProofFaults, func(a, b rgb11wallet.ProofFault) bool {
		return a.OutPoint == b.OutPoint && a.AssetName == b.AssetName
	}) || !maps.Equal(oldConflicts, state.ReservationConflicts) {
		d := r.pendingRGBPatch(scope)
		if d.base != nil && r.ledgers[scope] != nil {
			for point := range oldConflicts {
				d.points[point] = true
			}
			for point := range state.ReservationConflicts {
				d.points[point] = true
			}
			r.queueRGBPatch(scope, d)
			r.queueAssetPublishLocked(scope)
		} else {
			r.invalidateColdViewLocked(scope)
		}
	}
	r.mu.Unlock()
}

func (p *rgb11Manager) rgb11ScopeKey() string {
	if p == nil {
		return ""
	}
	account := p.scopeAccount()
	if account.WalletID == 0 {
		return ""
	}
	return rgb11StorageScope(account.WalletID, account.AccountIndex)
}

func (p *rgb11Manager) rgb11ScopeState() rgb11ScopeBackupState {
	if p == nil || p.scopeStates == nil {
		return rgb11ScopeBackupState{ReconciliationState: "idle"}
	}
	return p.scopeStates.load(p.rgb11ScopeKey())
}

func (p *rgb11Manager) updateRGB11ScopeState(apply func(*rgb11ScopeBackupState)) {
	if p == nil || p.scopeStates == nil {
		return
	}
	p.scopeStates.update(p.rgb11ScopeKey(), apply)
}

// The contradictory rows themselves stay durable and unchanged. Rebuild
// this exact diagnostic on startup; it never blocks a whole account.
func (p *rgb11Manager) setRGB11ReservationConflicts(points map[string]bool) {
	changed := false
	p.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) {
		changed = !maps.Equal(state.ReservationConflicts, points)
		state.ReservationConflicts = points
	})
	if changed {
		p.accountManagementOwner().queueLocalL1AssetUpdate()
	}
}

// Cold-carrier health is independent of pending-transfer reconciliation. It
// invalidates only the local RGB view, never the wallet or other L1 assets.
func (r *rgb11ScopeStateRegistry) setColdCarrierCheck(key, status string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setColdCarrierCheckLocked(key, status)
}

func (r *rgb11ScopeStateRegistry) setColdCarrierCheckLocked(key, status string) {
	state := r.states[key]
	if state.ColdCarrierCheck == status {
		return
	}
	state.ColdCarrierCheck = status
	r.states[key] = state
	r.invalidateColdViewLocked(key)
}

func (r *rgb11ScopeStateRegistry) invalidateColdViewLocked(key string) {
	r.retireAssetViewLocked(key)
	r.queueAssetPublishLocked(key)
	// A cold check can finish after channel installation and advance the
	// projection epoch while the first local index is being prepared.
	if state := r.states[key]; state.coldStartup == 0 && state.ColdCarrierCheck == "" {
		r.wakeSTPIndexLocked()
	}
}

func (r *rgb11ScopeStateRegistry) retireAssetViewLocked(key string) uint64 {
	r.stpProjectionEpoch++
	if d := r.patches[key]; d != nil {
		r.linkView(key, d.base, false)
		delete(r.patches, key)
	}
	r.linkView(key, r.assetViews[key], false)
	delete(r.assetViews, key)
	r.assetGenerations[key]++
	return r.assetGenerations[key]
}

func (r *rgb11ScopeStateRegistry) startColdStartup(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if state.coldStartup == 0 {
		r.invalidateColdViewLocked(key)
	}
	previous := state.coldAligned
	state.coldStartup = rgb11ColdAwaitAccount
	state.firstAnchor, state.coldAligned = nil, nil
	state.coldRetry = nil
	r.states[key] = state
	if previous != nil && (state.ColdCarrierCheck == "syncing" || state.ColdCarrierCheck == "error") {
		r.setColdCarrierCheckLocked(key, "")
	}
}

func (r *rgb11ScopeStateRegistry) moveColdStartup(key string, from, to rgb11ColdStartup) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if r.stopping || state.coldStartup != from {
		return false
	}
	state.coldStartup = to
	state.firstAnchor, state.coldAligned = nil, nil
	state.coldRetry = nil
	r.states[key] = state
	if from == 0 || to == 0 {
		r.invalidateColdViewLocked(key)
	}
	return true
}

func (r *rgb11ScopeStateRegistry) finishAlignedColdStartup(key string, view *l1AssetView, from rgb11ColdStartup,
	firstAnchor *accountSyncNotice) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if r.stopping || state.coldStartup != from || state.coldAligned != nil ||
		view == nil || r.assetViews[key] != view || state.ColdCarrierCheck != "" ||
		state.ReconciliationState != "" && state.ReconciliationState != "idle" ||
		len(state.ProofFaults) != 0 || len(state.ReservationConflicts) != 0 ||
		firstAnchor == nil && view.pendingChain && state.firstAnchor != nil {
		return false
	}
	state.firstAnchor = firstAnchor
	if view.pendingChain && from == rgb11ColdObservePending && firstAnchor == nil {
		// The monitor matched our checkpoint. Check independent carriers
		// once, leaving the pending transaction to the regular monitor.
		state.coldStartup = rgb11ColdReady
	} else if firstAnchor != nil || view.pendingChain {
		state.coldStartup = rgb11ColdObservePending
	} else {
		state.coldStartup = 0
	}
	r.states[key] = state
	if state.coldStartup == 0 {
		r.invalidateColdViewLocked(key)
	}
	return true
}

func (r *rgb11ScopeStateRegistry) firstRGB11AnchorReady(key string, auth *accountSyncNotice) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	state := r.states[key]
	return !r.stopping && state.coldStartup == rgb11ColdObservePending && state.firstAnchor == auth &&
		auth != nil && state.ColdCarrierCheck == "" && state.ReconciliationState != "reorging" &&
		len(state.ProofFaults) == 0 && len(state.ReservationConflicts) == 0
}

// Retain only the authenticated scope identity, never a transport-specific job.
func (r *rgb11ScopeStateRegistry) queueColdAligned(key string, auth, prev *rgb11ColdAuth) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if r.stopping || state.coldAligned != prev || prev == nil && state.coldStartup != rgb11ColdAwaitAccount &&
		(state.coldStartup != rgb11ColdObservePending || state.firstAnchor == nil) {
		return false
	}
	state.coldStartup, state.coldAligned = rgb11ColdReady, auth
	state.firstAnchor, state.coldRetry = nil, nil
	r.states[key] = state
	return true
}

// Write only the replacement checkpoint. The original signed revision
// must still pass the carrier check before any spend protection is lifted.
func (r *rgb11ScopeStateRegistry) finishColdFork(key string, auth *rgb11ColdAuth, save func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if r.stopping || state.coldAligned != auth || state.coldStartup == rgb11ColdAwaitAccount ||
		state.ReconciliationState != "reorging" || len(state.ProofFaults) != 0 || len(state.ReservationConflicts) != 0 {
		return errRGB11StaleLocal
	}
	if err := save(); err != nil {
		return err
	}
	state.ReconciliationState, state.coldStartup, state.coldRetry = "idle", rgb11ColdReady, nil
	r.states[key] = state
	r.invalidateColdViewLocked(key)
	return nil
}

func (r *rgb11ScopeStateRegistry) beginColdCheck(key string, startup bool, expected *rgb11ColdAuth) (bool, *rgb11ColdAuth) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if r.stopping || startup && state.coldStartup != rgb11ColdReady ||
		!startup && (state.coldAligned != expected || expected != nil &&
			(state.coldStartup != 0 || state.ColdCarrierCheck != "error" && state.coldRetry == nil)) {
		return false, nil
	}
	if startup {
		state.coldStartup = 0
	}
	state.coldRetry = nil
	r.states[key] = state
	if startup || state.ColdCarrierCheck != "partial" {
		r.setColdCarrierCheckLocked(key, "syncing")
	}
	return true, state.coldAligned
}

func (r *rgb11ScopeStateRegistry) doneColdAligned(key string, auth *rgb11ColdAuth, healthy, chainPending bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if r.stopping || state.coldAligned != auth || state.coldStartup != 0 || state.ColdCarrierCheck != "syncing" {
		return false
	}
	if !healthy {
		if state.coldRetry == nil {
			r.setColdCarrierCheckLocked(key, "error")
		}
		return true
	}
	if state.ReconciliationState != "" && state.ReconciliationState != "idle" &&
		(!chainPending || state.ReconciliationState != "syncing") ||
		len(state.ProofFaults) != 0 || len(state.ReservationConflicts) != 0 {
		return false
	}
	state.coldAligned = nil
	r.states[key] = state
	r.setColdCarrierCheckLocked(key, "")
	return true
}

// A different account session or an actual import cannot inherit this proof.
func (r *rgb11ScopeStateRegistry) resetColdAligned(key string, auth *rgb11ColdAuth) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if state.coldAligned != nil && (auth == nil || state.coldAligned == auth) {
		state.coldStartup, state.coldAligned = rgb11ColdAwaitAccount, nil
		state.coldRetry = nil
		r.states[key] = state
		if state.ColdCarrierCheck == "syncing" || state.ColdCarrierCheck == "error" {
			r.setColdCarrierCheckLocked(key, "")
		}
	}
}

// A confirmed change processed by the original monitor can make a prior
// attempt verifiable. Never retry merely because another tick arrived.
func (r *rgb11ScopeStateRegistry) requeueColdAligned(key string, auth *rgb11ColdAuth) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if r.stopping || auth == nil || state.coldAligned != auth || state.coldStartup != 0 {
		return false
	}
	state.coldStartup = rgb11ColdReady
	state.coldRetry = nil
	r.states[key] = state
	return true
}

func (r *rgb11ScopeStateRegistry) deferColdAligned(key string, auth *rgb11ColdAuth, retry rgb11ColdRetry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if !r.stopping && state.coldAligned == auth && state.coldStartup == 0 &&
		state.ColdCarrierCheck == "syncing" && state.ReconciliationState != "reorging" {
		state.coldRetry = &retry
		r.states[key] = state
	}
}

func (r *rgb11ScopeStateRegistry) wakeColdAlignedTip(key string, auth *rgb11ColdAuth,
	tip RGB11L1ChainPoint, now l1PublicationView) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	retry := state.coldRetry
	if r.stopping || state.coldAligned != auth || state.coldStartup != 0 ||
		state.ReconciliationState == "reorging" || retry == nil || now.reorg != retry.frontier.reorg ||
		tip.Height < retry.tip.Height || (tip.Height == retry.tip.Height && tip.Hash != retry.tip.Hash) ||
		(!retry.active && now == retry.frontier && tip.Height == retry.tip.Height) {
		return false
	}
	// The caller proved that apply is now idle. An active-to-idle transition
	// is useful even if that apply already began at the observed generation.
	// Consume the old observation before scheduling; a tick alone cannot retry it.
	state.coldStartup, state.coldRetry = rgb11ColdReady, nil
	r.states[key] = state
	return true
}

func (r *rgb11ScopeStateRegistry) abortColdCheck(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.states[key]
	if state.ColdCarrierCheck == "syncing" && state.coldStartup != rgb11ColdReady {
		r.setColdCarrierCheckLocked(key, "error")
	}
}

func (r *rgb11ScopeStateRegistry) hasColdStartup(stage rgb11ColdStartup) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.stopping {
		for _, state := range r.states {
			if state.coldStartup == stage {
				return true
			}
		}
	}
	return false
}

func (r *rgb11ScopeStateRegistry) allowColdRetry() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.stopping || now.Before(r.coldRetryAfter) {
		return false
	}
	for _, state := range r.states {
		if state.ColdCarrierCheck == "error" || state.ColdCarrierCheck == "partial" || state.coldRetry != nil {
			r.coldRetryAfter = now.Add(time.Minute)
			return true
		}
	}
	return false
}

func (p *rgb11Manager) coldCarrierCheckPending() bool {
	return rgb11ColdCarrierScopeUnverified(p.rgb11ScopeState().ColdCarrierCheck)
}

func rgb11ColdCarrierScopeUnverified(status string) bool {
	return status != "" && status != "partial"
}
