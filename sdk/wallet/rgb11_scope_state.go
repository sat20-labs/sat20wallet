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
}

type rgb11ScopeReconciliation struct {
	running  bool
	stopped  bool
	stop     chan struct{}
	wake     chan struct{}
	attempts uint64
}

type rgb11ScopeStateRegistry struct {
	mu                      sync.RWMutex
	sendFlights             singleflight.Group
	assetViewFlights        singleflight.Group
	assetViews              map[string]*l1AssetView
	assetGenerations        map[string]uint64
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
		assetViews:       make(map[string]*l1AssetView),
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
		delete(r.assetViews, scope)
		r.assetGenerations[scope]++
	}
	r.mu.Unlock()
}

func (p *rgb11Manager) rgb11ScopeKey() string {
	if p == nil || p.status == nil {
		return ""
	}
	return rgb11StorageScope(p.status.CurrentWallet, p.status.CurrentAccount)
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
	state := r.states[key]
	if state.ColdCarrierCheck == status {
		return
	}
	state.ColdCarrierCheck = status
	r.states[key] = state
	delete(r.assetViews, key)
	r.assetGenerations[key]++
}

func (r *rgb11ScopeStateRegistry) allowColdRetry() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.stopping || now.Before(r.coldRetryAfter) {
		return false
	}
	for _, state := range r.states {
		if state.ColdCarrierCheck == "error" || state.ColdCarrierCheck == "partial" {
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
