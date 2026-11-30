package wallet

import (
	"bytes"
	"context"
	"errors"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// A root observation belongs to the selected source and this unlocked session.
// It never grants permission to publish a record.
type accountRootCheck struct {
	client     *SatsNetDKVSClient
	key        string
	endpoint   string
	active     bool
	online     *byte
	generation uint64
}

func (r accountRootCheck) matches(client *SatsNetDKVSClient, key string) bool {
	if r.client != client || r.key != key || r.endpoint == "" {
		return false
	}
	if !r.active {
		client.manager.mu.Lock()
		online := r.online != nil && r.online == client.manager.rootOnline
		client.manager.mu.Unlock()
		if !online {
			return false
		}
	}
	client.endpointMu.RLock()
	defer client.endpointMu.RUnlock()
	return client.endpointID == r.endpoint
}

// Online grants authorize service activation. A verified cached wrapper still
// identifies an activated account whose local backup import is incomplete.
func (p *Manager) accountDiscoveryRootInfoLocked() (*WalletInfo, error) {
	if p.accountProfile != nil {
		return p.accountManagementRootWalletLocked()
	}
	info := p.firstWalletLocked()
	if info == nil || info.Wallet == nil {
		return nil, ErrAccountManagementWalletUnavailable
	}
	return info, nil
}

func (p *Manager) accountDiscoveryRootLocked() (common.Wallet, error) {
	info, err := p.accountDiscoveryRootInfoLocked()
	if err != nil {
		return nil, err
	}
	return cloneWalletAtAccountZero(info.Wallet), nil
}

// Caller owns the profile gate. Only the verified dependency-group replica is
// read here. Network work belongs to the existing background account task.
func (p *Manager) accountServiceStateLocked() (string, error) {
	if p.IsServerMode() || p.dkvs == nil {
		return p.accountServiceStateForRootLocked(nil, nil)
	}
	root, rootErr := p.accountDiscoveryRootLocked()
	return p.accountServiceStateForRootLocked(root, rootErr)
}

func (p *Manager) accountServiceStateForRootLocked(root common.Wallet, rootErr error) (string, error) {
	if p.IsServerMode() {
		return "inactive", nil
	}
	if p.dkvs == nil {
		return "unknown", ErrDKVSPathNotSynced
	}
	if rootErr != nil {
		return "unknown", rootErr
	}
	client, err := p.dkvs.primaryClient()
	if err != nil {
		return "unknown", err
	}
	wrapperKey, err := accountRootWrapperKey(root)
	if err != nil {
		return "unknown", err
	}
	stateKey, err := p.accountManagedStateKey(root)
	if err != nil {
		return "unknown", err
	}
	accountID, err := dkvsAccountID(root)
	if err != nil {
		return "unknown", err
	}
	dataKey, err := account.ManagedIndexKey(accountID)
	if err != nil {
		return "unknown", err
	}
	keys := []string{wrapperKey, stateKey, dataKey}
	values, err := newDKVSReplicaStore(p.db).ReadSnapshot(client.replicaNamespace, keys)
	if err != nil {
		return "unknown", err
	}
	wrapper := values[wrapperKey]
	if wrapper == nil {
		checked := p.rootCheck.matches(client, wrapperKey)
		if checked && p.rootCheck.active {
			return "active-waiting-backup", ErrRootAccountDiscoveryPending
		}
		if values[stateKey] != nil || values[dataKey] != nil ||
			p.accountProfile != nil && (p.accountProfile.RecoveryConfigured || p.accountProfile.Activation != nil) {
			return "unknown", ErrDKVSPathNotSynced
		}
		if !checked {
			if err := p.dkvs.requireOnlineGroup(client, keys); err != nil {
				return "unknown", err
			}
		}
		return "inactive", nil
	}
	payload, err := openAccountRootWrapper(root, _chain, accountID, wrapper.Value)
	if err != nil {
		return "unknown", err
	}
	defer zeroBytes(payload.Secret)
	// A verified, bound wrapper is durable evidence of activation even when
	// this device has not restored the backup or reopened an online session.
	if p.accountProfile == nil || !p.accountProfile.RecoveryConfigured {
		return "active-waiting-backup", ErrRootAccountDiscoveryPending
	}
	if err := p.dkvs.requireOnlineGroup(client, keys); err != nil {
		return "unknown", err
	}
	if !bytes.Equal(payload.Secret, p.accountSecret) ||
		!accountRootWrapperMetadataMatchesProfile(payload, *p.accountProfile) {
		return "active-waiting-backup", ErrDKVSPathNotSynced
	}
	return "active", nil
}

// Only an explicit entry/retry discovers an inactive account. Ordinary
// replaceable backup jobs never rediscover or resume an unactivated account.
func (p *Manager) refreshAccountService(ctx context.Context, discover bool) error {
	return p.refreshAccountServiceWithEvidence(ctx, discover, nil, nil)
}

func (p *Manager) refreshAccountServiceFromWatch(ctx context.Context, discover bool, view *accountWatchView) error {
	return p.refreshAccountServiceWithEvidence(ctx, discover, view, nil)
}

func (p *Manager) refreshAccountServiceWithEvidence(ctx context.Context, discover bool, view *accountWatchView, endpoint *accountRenewalEndpoint) (resultErr error) {
	finish := p.accountSyncResult("service")
	defer func() { finish(resultErr) }()
	p.mutex.RLock()
	if !p.accountDiscoveryUnlockedLocked() {
		p.mutex.RUnlock()
		return nil
	}
	pending := p.accountProfile != nil && p.accountProfile.Activation != nil
	configured := p.accountProfile != nil && p.accountProfile.RecoveryConfigured
	password := p.accountPassword
	secret := bytes.Clone(p.accountSecret)
	p.mutex.RUnlock()
	defer zeroBytes(secret)
	if !configured && !discover {
		return nil
	}
	if pending {
		return p.runAccountOperation(ctx, func() error {
			_, err := p.resumePendingActivation(ctx, secret, password)
			return err
		})
	}
	if !configured {
		_, err := p.RecoverAccountManagementFromCurrentWallet(ctx, password)
		if errors.Is(err, ErrRootAccountNotFound) {
			return nil
		}
		return err
	}
	root, err := p.accountManagementRootWallet()
	if err != nil {
		return err
	}
	store, err := p.ensureDKVSManager().primaryStore()
	if err != nil {
		return err
	}
	store.accountWatch = view
	store.readCtx = ctx
	ep := ""
	if endpoint != nil && endpoint.matches(store) {
		ep = endpoint.config.EndpointID
	}
	if err := verifyAccountBinding(ctx, store, root, p.rootMessageNode(root), ep); err != nil {
		return err
	}
	if !view.current(store) {
		// A stale or missing view keeps the existing complete receive path.
		return p.syncAccountManagementState(ctx, false)
	}
	return p.runAccountOperation(ctx, func() error {
		return p.syncAccountModulesFromWatch(ctx, view)
	})
}
