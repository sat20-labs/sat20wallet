package wallet

import "fmt"

// A point may be referenced by several accounts (including historical
// proofs). Only keys are shared here. The registry owns the immutable view.
type assetOwners map[string]map[string]struct{}

func (owners assetOwners) set(item, scope string, present bool) {
	scopes := owners[item]
	if present {
		if scopes == nil {
			scopes = make(map[string]struct{})
			owners[item] = scopes
		}
		scopes[scope] = struct{}{}
	} else {
		delete(scopes, scope)
		if len(scopes) == 0 {
			delete(owners, item)
		}
	}
}

func (r *rgb11ScopeStateRegistry) linkView(key string, view *l1AssetView, add bool) {
	if view == nil {
		return
	}
	for point := range view.points {
		r.byPoint.set(point, key, add)
		if r.onPoint != nil {
			r.onPoint(point)
		}
	}
	view.index.Scripts(func(script string) { r.byScript.set(script, key, add) })
}

// Catalog maps are replaced as a whole. They never retain wallet keys.
func (p *Manager) assetScopes() map[string]localRGB11AddressScope {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	p.l1AssetSummaryMu.Lock()
	defer p.l1AssetSummaryMu.Unlock()
	p.rebuildAssetAddressIndexLocked()
	return p.l1AssetScopeIndex
}

// Look up a physical carrier only in the active wallet. Never guess between
// conflicting claims, or serve a view from a removed account.
func (p *Manager) physicalAssetView(point string, script []byte) (*l1AssetView, error) {
	if p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return nil, nil
	}
	active, ok := p.localRGB11ScopeForAddress("")
	if !ok {
		return nil, nil
	}
	scopes := p.assetScopes()
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.accountGeneration != active.generation {
		return nil, ErrL1AssetBalanceUnavailable
	}
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	defer r.mu.RUnlock()
	owners := r.byPoint[point]
	if point == "" {
		owners = r.byScript[string(script)]
	}
	var result *l1AssetView
	for key := range owners {
		if scopes[key].walletID != active.walletID {
			continue
		}
		v := r.assetViews[key]
		if v == nil {
			return nil, errL1ViewUnpublished
		}
		if point != "" && v.faults[point] == nil && v.index.Output(point) == nil {
			continue
		}
		if result != nil {
			return nil, fmt.Errorf("%w: conflicting local asset owners", ErrL1AssetBalanceUnavailable)
		}
		result = v
	}
	if result == nil {
		// A missing view can own a derived receive script as well as a pool or point.
		for key, scope := range scopes {
			if scope.walletID == active.walletID && r.assetViews[key] == nil {
				return nil, errL1ViewUnpublished
			}
		}
	}
	return result, nil
}

func (p *rgb11Manager) publishedView() (*l1AssetView, error) {
	r := p.scopeStates
	if r == nil {
		return nil, errL1ViewUnpublished
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	v := r.assetViews[p.rgb11ScopeKey()]
	if v == nil {
		return nil, errL1ViewUnpublished
	}
	return v, nil
}
