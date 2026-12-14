package wallet

import (
	"context"
	"errors"
	"fmt"
	"time"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

const rgb11ChainReconciliationRetryDelay = 10 * time.Minute

func (r *rgb11ScopeStateRegistry) reconciliation(scope string) *rgb11ScopeReconciliation {
	if r == nil || scope == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.reconciliations[scope]
	if item == nil {
		item = &rgb11ScopeReconciliation{}
		r.reconciliations[scope] = item
	}
	return item
}

func (r *rgb11ScopeStateRegistry) startReconciliation(scope string) (*rgb11ScopeReconciliation, bool) {
	return r.claimReconciliation(scope, true)
}

func (r *rgb11ScopeStateRegistry) claimReconciliation(scope string, wakeRunning bool) (*rgb11ScopeReconciliation, bool) {
	item := r.reconciliation(scope)
	if item == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping {
		return item, false
	}
	if item.running {
		if wakeRunning {
			select {
			case item.wake <- struct{}{}:
			default:
			}
		}
		return item, false
	}
	item.running = true
	item.stopped = false
	item.stop = make(chan struct{})
	item.wake = make(chan struct{}, 1)
	r.reconciliationWG.Add(1)
	return item, true
}

func (r *rgb11ScopeStateRegistry) finishReconciliation(scope string, item *rgb11ScopeReconciliation) {
	if r == nil || item == nil {
		return
	}
	r.mu.Lock()
	if r.reconciliations[scope] == item {
		item.running = false
		item.stopped = false
		item.stop = nil
		item.wake = nil
	}
	r.mu.Unlock()
	r.reconciliationWG.Done()
}

func (r *rgb11ScopeStateRegistry) wakeReconciliation(scope string) {
	if r == nil || scope == "" {
		return
	}
	r.mu.RLock()
	item := r.reconciliations[scope]
	if item != nil && item.running {
		select {
		case item.wake <- struct{}{}:
		default:
		}
	}
	r.mu.RUnlock()
}

func (r *rgb11ScopeStateRegistry) stopReconciliations() {
	if r == nil {
		return
	}
	r.reconciliationLifecycle.Lock()
	defer r.reconciliationLifecycle.Unlock()
	r.mu.Lock()
	r.stopping = true
	for _, item := range r.reconciliations {
		if item.running && !item.stopped && item.stop != nil {
			close(item.stop)
			item.stopped = true
		}
	}
	r.mu.Unlock()
	r.reconciliationWG.Wait()
}

func (r *rgb11ScopeStateRegistry) resumeReconciliations() bool {
	if r == nil {
		return false
	}
	// Stop retains this gate until all previous workers finish. A late
	// cancellation cannot overwrite values from a replacement worker.
	r.reconciliationLifecycle.Lock()
	defer r.reconciliationLifecycle.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.stopping {
		return false
	}
	r.stopping = false
	r.coldRetryAfter = time.Time{}
	return true
}

func (r *rgb11ScopeStateRegistry) reconciliationDelay() time.Duration {
	if r == nil {
		return rgb11ChainReconciliationRetryDelay
	}
	r.mu.RLock()
	delay := r.retryDelay
	r.mu.RUnlock()
	if delay <= 0 {
		return rgb11ChainReconciliationRetryDelay
	}
	return delay
}

func (p *rgb11Manager) setRGB11ReconciliationState(status string) {
	client := !p.accountManagementOwner().IsServerMode()
	p.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) {
		if client && state.ReconciliationState == "reorging" && status != "reorging" {
			return // only the scoped chain monitor can acknowledge a fork
		}
		state.ReconciliationState = status
	})
}

func (p *rgb11Manager) hasPendingRGB11ChainReconciliation() (bool, error) {
	if p == nil || p.projectionStore == nil {
		return false, ErrRGB11Inconsistent
	}
	view, err := p.localL1AssetView()
	return view != nil && view.pendingChain, err
}

func (p *rgb11Manager) fixedRGB11ScopeAccount() (localRGB11Account, error) {
	if p == nil || p.scopeAccount().Wallet == nil || p.scopeAccount().WalletID == 0 {
		return localRGB11Account{}, ErrRGB11WalletLocked
	}
	fixedWallet := p.scopeAccount().Wallet.Clone()
	if fixedWallet != nil {
		fixedWallet.SetSubAccount(p.scopeAccount().AccountIndex)
	}
	if fixedWallet == nil || fixedWallet.GetPubKey() == nil || fixedWallet.GetAddress() == "" {
		if p.scopeAccount().Wallet.GetSubAccount() != p.scopeAccount().AccountIndex ||
			p.scopeAccount().Wallet.GetPubKey() == nil || p.scopeAccount().Wallet.GetAddress() == "" {
			return localRGB11Account{}, ErrRGB11WalletLocked
		}
		fixedWallet = p.scopeAccount().Wallet
	}
	return localRGB11Account{
		WalletID: p.scopeAccount().WalletID, AccountIndex: p.scopeAccount().AccountIndex,
		Address: fixedWallet.GetAddress(), Wallet: fixedWallet,
	}, nil
}

func (p *rgb11Manager) scheduleRGB11ChainReconciliation() {
	p.scheduleRGB11Reconciliation(true)
}

func (p *rgb11Manager) scheduleRGB11Reconciliation(wakeRunning bool) {
	if p == nil || p.scopeStates == nil {
		return
	}
	pending, err := p.hasPendingRGB11ChainReconciliation()
	if err != nil {
		p.setRGB11ReconciliationState("error")
		Log.Warningf("inspect RGB11 chain reconciliation failed: %v", err)
		return
	}
	if !pending {
		p.setRGB11ReconciliationState("idle")
		return
	}
	account, err := p.fixedRGB11ScopeAccount()
	if err != nil {
		p.setRGB11ReconciliationState("error")
		Log.Warningf("capture RGB11 reconciliation scope failed: %v", err)
		return
	}
	scope := rgb11StorageScope(account.WalletID, account.AccountIndex)
	worker, started := p.scopeStates.claimReconciliation(scope, wakeRunning)
	if !started {
		return
	}
	scoped, err := p.accountManagementOwner().newScopedRGB11Manager(account)
	if err != nil {
		p.scopeStates.finishReconciliation(scope, worker)
		p.setRGB11ReconciliationState("error")
		Log.Warningf("create RGB11 reconciliation scope failed: %v", err)
		return
	}
	// Scoped managers must use the same Bitcoin evidence policy as their owner.
	// This keeps standard RGB and SAT20 transport paths on one chain view.
	scoped.evidence = p.evidence
	scoped.setRGB11ReconciliationState("syncing")
	go scoped.runRGB11ChainReconciliation(scope, worker)
}

func (p *rgb11Manager) runRGB11ChainReconciliation(scope string, worker *rgb11ScopeReconciliation) {
	defer p.scopeStates.finishReconciliation(scope, worker)
	for {
		p.scopeStates.mu.Lock()
		worker.attempts++
		p.scopeStates.mu.Unlock()
		_, refreshErr := runRGB11ManagedOperationWithManager(p.accountManagementOwner(),
			context.Background(), rgb11ManagedOperationReconcile,
			func() (*rgb11Manager, error) { return p, nil },
			func(manager *rgb11Manager) (*RGB11RefreshResult, error) {
				return nil, manager.refreshRGB11OnHealthyTip(context.Background())
			})

		pending, inspectErr := p.hasPendingRGB11ChainReconciliation()
		if inspectErr != nil {
			refreshErr = errors.Join(refreshErr, inspectErr)
			pending = true
		}
		if refreshErr != nil {
			p.setRGB11ReconciliationState("error")
			Log.Warningf("RGB11 chain reconciliation wallet=%d account=%d failed: %v",
				p.scopeAccount().WalletID, p.scopeAccount().AccountIndex, refreshErr)
		} else if !pending {
			p.setRGB11ReconciliationState("idle")
			p.notifyRGB11ChainUpdate()
			return
		} else {
			p.setRGB11ReconciliationState("syncing")
		}
		p.notifyRGB11ChainUpdate()
		if errors.Is(refreshErr, rgb11wallet.ErrRGB11Inconsistent) {
			return
		}

		timer := time.NewTimer(p.scopeStates.reconciliationDelay())
		select {
		case <-worker.stop:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-worker.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
}

func (p *rgb11Manager) notifyRGB11ChainUpdate() {
	if p != nil {
		p.accountManagementOwner().notifyAccountData()
	}
}

func (p *rgb11Manager) wakeRGB11ChainReconciliation() {
	if p != nil && p.scopeStates != nil {
		p.scopeStates.wakeReconciliation(p.rgb11ScopeKey())
	}
}

func (p *rgb11Manager) lockRGB11ChainRefresh(ctx context.Context) (func(), error) {
	if p == nil || p.scopeStates == nil {
		return nil, fmt.Errorf("%w: RGB11 scope registry unavailable", ErrRGB11Inconsistent)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if p.scopeStates.chainRefresh.TryLock() {
			return p.scopeStates.chainRefresh.Unlock, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
