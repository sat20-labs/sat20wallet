package wallet

import (
	"context"
	"errors"
)

var (
	ErrRGB11ManagedOperationActive = errors.New("an RGB11 recovery operation is already active")
	ErrRGB11OperationScopeChanged  = errors.New("RGB11 operation source changed during account synchronization")
)

type rgb11ManagedOperationMode uint8

const (
	rgb11ManagedOperationNew rgb11ManagedOperationMode = iota
	rgb11ManagedOperationContinue
	// Refresh reconciles local projections from current Bitcoin facts.
	rgb11ManagedOperationRefresh
	// Reconcile is used only for a locally recorded, observed settlement.
	// It cannot prepare, sign or broadcast a new external action.
	rgb11ManagedOperationReconcile
)

func (p *Manager) accountManagedRecoveryConfigured() bool {
	return p.accountRecoveryConfigured()
}

// Refresh may receive proofs and change managed balances, so it has the same
// qualification as New and Continue. Only an already observed settlement uses
// the internal reconciliation check.
func (p *rgb11Manager) checkRGB11Account(mode rgb11ManagedOperationMode) error {
	scope, err := p.rgb11AccountManagedScopeID()
	if err != nil {
		return err
	}
	owner := p.accountManagementOwner()
	if mode == rgb11ManagedOperationReconcile {
		return owner.CheckAccountRestore(rgb11AccountManagedProviderID, scope)
	}
	return owner.CheckAccountWrite(rgb11AccountManagedProviderID, scope)
}

// checkRGB11OperationSource checks only local authorization/catalog state. A
// selected-account change does not retarget the captured wallet; deleting or
// replacing that wallet must prevent a new external action with its old keys.
func (p *rgb11Manager) checkRGB11OperationSource() error {
	if p == nil || p.scopeAccount().Wallet == nil || p.scopeAccount().WalletID == 0 {
		return ErrRGB11OperationScopeChanged
	}
	owner := p.accountManagementOwner()
	owner.mutex.RLock()
	defer owner.mutex.RUnlock()
	if err := p.checkRGB11CatalogIDLocked(owner); err != nil {
		return err
	}
	return owner.checkAccountRestore("wallets", AccountManagedDataGlobalScope)
}

func (p *rgb11Manager) checkRGB11LocalCatalogIdentity() error {
	if p == nil || p.scopeAccount().Wallet == nil || p.scopeAccount().WalletID == 0 {
		return ErrRGB11OperationScopeChanged
	}
	owner := p.accountManagementOwner()
	owner.mutex.RLock()
	defer owner.mutex.RUnlock()
	return p.checkRGB11CatalogIDLocked(owner)
}

func (p *rgb11Manager) checkRGB11CatalogIDLocked(owner *Manager) error {
	info := owner.walletInfoMap[p.scopeAccount().WalletID]
	if info == nil || info.Wallet == nil || max(info.Accounts, 1) <= int(p.scopeAccount().AccountIndex) ||
		walletFingerprint(info.Wallet) != walletFingerprint(p.scopeAccount().Wallet) {
		return ErrRGB11OperationScopeChanged
	}
	return nil
}

func (p *rgb11Manager) checkRGB11Write() error {
	return p.checkRGB11OperationAccess(rgb11ManagedOperationNew)
}

func (p *rgb11Manager) checkRGB11OperationAccess(mode rgb11ManagedOperationMode) error {
	if err := p.checkRGB11OperationSource(); err != nil {
		return err
	}
	return p.checkRGB11Account(mode)
}

// Public RGB operations use a captured scope and existing local candidate
// publication gates. The background account transport coordinator is separate:
// a slow backup cannot serialize or change the result of a local business commit.
func runRGB11ManagedOperation[T any](p *Manager, ctx context.Context,
	mode rgb11ManagedOperationMode,
	operation func(*rgb11Manager) (T, error)) (T, error) {
	return runRGB11ManagedOperationWithManager(p, ctx, mode,
		func() (*rgb11Manager, error) { return p.captureRGB11NetworkScope(false) }, operation)
}

func runRootRGB11ManagedOperation[T any](p *Manager, ctx context.Context,
	mode rgb11ManagedOperationMode,
	operation func(*rgb11Manager) (T, error)) (T, error) {
	return runRGB11ManagedOperationWithManager(p, ctx, mode,
		func() (*rgb11Manager, error) { return p.captureRGB11NetworkScope(true) }, operation)
}

func runRGB11ManagedOperationWithManager[T any](p *Manager, ctx context.Context,
	mode rgb11ManagedOperationMode, selectManager func() (*rgb11Manager, error),
	operation func(*rgb11Manager) (T, error)) (T, error) {

	var zero T
	if p == nil || selectManager == nil || operation == nil {
		return zero, ErrRGB11Inconsistent
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !p.rgbManagedExecutionMu.TryRLock() {
		return zero, ErrAccountManagedDataImportIncomplete
	}
	defer p.rgbManagedExecutionMu.RUnlock()
	manager, err := selectManager()
	if err != nil {
		return zero, err
	}
	if manager == nil {
		return zero, ErrRGB11Inconsistent
	}
	if err := manager.checkRGB11OperationAccess(mode); err != nil {
		return zero, err
	}
	defer manager.publishRGB11ConsistencyStatus()
	result, err := operation(manager)
	// A successful mutation should be visible to an immediate local query.
	// Reuse the same generation and flight as the background publisher. A
	// projection failure cannot turn a committed broadcast into a retry.
	if err == nil && manager.scopeStates != nil {
		if _, publishErr := manager.localL1AssetView(); publishErr != nil {
			Log.Warnf("RGB asset publication failed: %v", publishErr)
		}
	}
	return result, err
}
