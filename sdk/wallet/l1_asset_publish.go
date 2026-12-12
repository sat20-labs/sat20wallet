package wallet

// startRGBAssetPublication warms existing RGB scopes from locally committed
// records. It is independent of UI subscribers and never polls Bitcoin.
func (p *Manager) startRGBAssetPublication() {
	if p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return
	}
	r := p.rgbManager.scopeStates
	// A concurrent catalog commit must either be in this snapshot or see
	// the installed publisher and enqueue its own new scopes.
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	accounts := rgb11AccountsForWallets(p.walletInfoMap, nil)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.assetPublisher = p
	for _, a := range accounts {
		r.queueAssetPublishLocked(rgb11StorageScope(a.WalletID, a.AccountIndex))
	}
}

// The catalog is committed before queuing; never read the projection while
// holding the catalog lock. A jump can create accounts that were not selected.
func (p *Manager) queueNewAccountAssetViews(walletID int64, first, count int) {
	if first >= count || p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.assetPublisher != p {
		return // startup warms the catalog if the publisher has not started
	}
	for index := first; index < count; index++ {
		r.queueAssetPublishLocked(rgb11StorageScope(walletID, uint32(index)))
	}
}

func (p *rgb11Manager) publishSelectedAssetScope(key string) {
	// A scoped manager created by the publisher must not queue itself.
	if p.scopeStates == nil || p.accountManagementOwner() != p.Manager {
		return
	}
	r := p.scopeStates
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queueAssetPublishLocked(key)
}

// Callers hold the registry lock. Projection callbacks may hold a commit
// lock as well, so they only enqueue, never read the projection here.
func (r *rgb11ScopeStateRegistry) queueAssetPublishLocked(key string) {
	p := r.assetPublisher
	if p == nil || key == "" {
		return
	}
	if r.assetPublishPending == nil {
		r.assetPublishPending = make(map[string]struct{})
	}
	r.assetPublishPending[key] = struct{}{}
	if r.assetPublishRunning {
		return
	}
	stop, ok := p.beginAccountBackgroundTask()
	if !ok {
		return
	}
	r.assetPublishRunning = true
	go p.publishRGBAssets(r, stop)
}

func (p *Manager) publishRGBAssets(r *rgb11ScopeStateRegistry, stop <-chan struct{}) {
	defer p.finishAccountBackgroundTask()
	for {
		r.mu.Lock()
		select {
		case <-stop:
			r.assetPublishRunning = false
			r.mu.Unlock()
			return
		default:
		}
		if len(r.assetPublishPending) == 0 {
			r.assetPublishRunning = false
			r.mu.Unlock()
			return
		}
		keys := r.assetPublishPending
		r.assetPublishPending = nil
		r.mu.Unlock()

		// Resolve the exact scope against the current catalog, not the
		// account currently selected in the UI.
	scopes:
		for _, address := range p.localL1AssetAddresses() {
			select {
			case <-stop:
				break scopes
			default:
			}
			scope, ok := p.localRGB11ScopeForAddress(address)
			if !ok {
				continue
			}
			key := rgb11StorageScope(scope.walletID, scope.accountIndex)
			if _, pending := keys[key]; pending {
				p.publishRGBAssetScope(scope)
			}
		}
	}
}

func (p *Manager) publishRGBAssetScope(scope localRGB11AddressScope) {
	release := p.beginRGB11Operation()
	defer release()
	account, exact := p.materializeLocalRGB11Scope(scope)
	if !exact {
		// A newer catalog commit can race a dequeued scope. Do not lose
		// its only publication request if it still names the same account.
		current, known := p.localRGB11ScopeForAddress(scope.address)
		if known && current.generation != scope.generation &&
			current.walletID == scope.walletID && current.accountIndex == scope.accountIndex {
			r := p.rgbManager.scopeStates
			r.mu.Lock()
			r.queueAssetPublishLocked(rgb11StorageScope(scope.walletID, scope.accountIndex))
			r.mu.Unlock()
		}
		return
	}
	manager, err := p.newScopedRGB11Manager(account)
	if err != nil {
		return
	}
	// Commits racing the build enqueue a new generation. Leave it to
	// the worker loop so shutdown and scope changes are not starved.
	view, err := manager.loadL1AssetViewOnce()
	if err == nil && view != nil {
		p.queueLocalL1AssetUpdate()
	}
}

// Indexer callers read the RGB manager's already published local view.
// An absent scope is distinct from a scope with no indexed holdings.
func (p *Manager) readPublishedL1AssetView(address string) (*l1AssetView, error) {
	scope, ok := p.localRGB11ScopeForAddress(address)
	if !ok || p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return nil, ErrL1AssetBalanceUnavailable
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.accountGeneration != scope.generation {
		return nil, ErrL1AssetBalanceUnavailable
	}
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	defer r.mu.RUnlock()
	view := r.assetViews[rgb11StorageScope(scope.walletID, scope.accountIndex)]
	if view == nil {
		return nil, errL1ViewUnpublished
	}
	return view, nil
}
