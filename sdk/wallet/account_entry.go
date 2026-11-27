package wallet

import (
	"bytes"
	"context"
	"errors"
	"strings"

	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// Entry observations are local to this Manager lifetime, not durable service
// authorization. In particular "local" is not an assertion of remote absence.
func (p *Manager) accountDKVSConfigured() bool {
	return p != nil && p.cfg != nil && p.cfg.IndexerL2 != nil && strings.TrimSpace(p.cfg.IndexerL2.Host) != ""
}

func (p *Manager) accountDKVSActivated() bool {
	if !p.accountDKVSConfigured() || p.accountDBFailure() != nil {
		return false
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.accountProfile != nil && p.accountProfile.RecoveryConfigured
}

// Only the ordinary, already-started Manager lifecycle automatically resumes
// the worker. Explicit native StartDKVSSync does not retain a pre-start intent.
func (p *Manager) resumeActivatedDKVSRuntime() {
	if !p.accountDKVSActivated() {
		return
	}
	p.actionMonitorLock.Lock()
	defer p.actionMonitorLock.Unlock()
	if p.actionMonitorRunning {
		p.ensureDKVSManager().start()
	}
}

func (p *Manager) accountEntryRootLocked() string {
	if p.accountProfile != nil {
		return p.accountProfile.RootFingerprint
	}
	if root := p.firstWalletLocked(); root != nil && root.Type == WALLET_TYPE_MNEMONIC && root.Wallet != nil {
		return walletFingerprint(root.Wallet)
	}
	return ""
}

func (p *Manager) setAccountEntryLocked(root, state string) {
	current := p.accountEntryRootLocked()
	if root == "" || current != "" && current != root || current == "" && len(p.walletInfoMap) != 0 {
		return
	}
	p.accountEntryRoot, p.accountEntryState = root, state
}

func (p *Manager) setAccountEntry(root, state string) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.setAccountEntryLocked(root, state)
}

func (p *Manager) beginRootAccountEntry(mnemonic string) {
	if root := NewInternalWalletWithMnemonic(mnemonic, "", GetChainParam()); root != nil {
		p.setAccountEntry(walletFingerprint(root), "pending")
	}
}

func (p *Manager) accountEntryAbsent(root string) bool {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return root != "" && p.accountEntryRoot == root && p.accountEntryState == "inactive"
}

// The caller has already checked DB faults and incomplete local imports.
// A service intent can never silently fall back to the local-only path.
func (p *Manager) requireAccountLocalEntryLocked() error {
	if p.accountProfile != nil && (p.accountProfile.ManagedEntered || p.accountProfile.Activation != nil) {
		return ErrDKVSPathNotSynced
	}
	if !p.accountDKVSConfigured() {
		return nil
	}
	root := p.accountEntryRootLocked()
	if root == "" {
		if first := p.firstWalletLocked(); first != nil && first.Type != WALLET_TYPE_MNEMONIC {
			return nil // A real private-key wallet has no mnemonic discovery protocol.
		}
		return ErrDKVSPathNotSynced
	}
	if p.accountEntryRoot == root && (p.accountEntryState == "inactive" || p.accountEntryState == "local") {
		return nil
	}
	return ErrDKVSPathNotSynced
}

// A first import checks before installing a wallet. An explicit preceding root
// discovery may supply the same session's verified absence; it is not repeated.
func (p *Manager) prepareFirstMnemonicEntry(root common.Wallet, mnemonic, password string) (int64, bool, error) {
	p.mutex.RLock()
	first := p.accountProfile == nil && len(p.walletInfoMap) == 0
	p.mutex.RUnlock()
	fingerprint := walletFingerprint(root)
	if !first || !p.accountDKVSConfigured() || p.accountEntryAbsent(fingerprint) {
		return -1, false, nil
	}
	results, err := p.RecoverAccountManagementFromRootMnemonic(context.Background(), mnemonic, password)
	if errors.Is(err, ErrRootAccountNotFound) {
		if p.accountEntryAbsent(fingerprint) {
			return -1, false, nil
		}
		// The public recovery API can also classify a missing package as
		// not-found. Only the entry's verified root/state/index absence allows import.
		return -1, true, ErrRootAccountDiscoveryPending
	}
	if err != nil {
		return -1, true, err
	}
	for _, result := range results {
		if result.Fingerprint == fingerprint {
			if err := p.SwitchWallet(result.ID, password); err != nil {
				return -1, true, err
			}
			return result.ID, true, nil
		}
	}
	return -1, true, ErrAccountManagementWalletUnavailable
}

// Called only after the local authentication function has released its wallet,
// identity and RGB scope locks. Reauthentication of a completed entry is local.
func (p *Manager) finishAccountEntry(password string) error {
	p.mutex.RLock()
	root := p.accountEntryRootLocked()
	known := root != "" && p.accountEntryRoot == root &&
		(p.accountEntryState == "inactive" || p.accountEntryState == "local" || p.accountEntryState == "active")
	configured := p.accountProfile != nil && p.accountProfile.RecoveryConfigured
	pending := p.accountProfile != nil && p.accountProfile.Activation != nil
	entered := p.accountProfile != nil && p.accountProfile.ManagedEntered
	var secret []byte
	if pending && !known {
		secret = bytes.Clone(p.accountSecret)
	}
	p.mutex.RUnlock()
	defer zeroBytes(secret)
	if root == "" || known {
		return nil
	}
	if pending {
		p.setAccountEntry(root, "pending")
		err := p.runAccountOperation(nil, func() error {
			_, err := p.resumePendingActivation(secret, password)
			return err
		})
		if err == nil {
			p.setAccountEntry(root, "active")
		}
		return err
	}
	if configured {
		p.setAccountEntry(root, "active")
		p.resumeActivatedDKVSRuntime()
		p.requestAccountSync()
		return nil
	}
	if entered {
		return ErrDKVSPathNotSynced
	}
	if !p.accountDKVSConfigured() {
		p.setAccountEntry(root, "local")
		return nil
	}
	_, err := p.RecoverAccountManagementFromCurrentWallet(context.Background(), password)
	if errors.Is(err, ErrRootAccountNotFound) {
		if p.accountEntryAbsent(root) {
			return nil
		}
		return ErrRootAccountDiscoveryPending
	}
	return err
}
