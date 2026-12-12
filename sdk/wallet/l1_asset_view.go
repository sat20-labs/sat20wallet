package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/btcsuite/btcd/txscript"

	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// ErrL1AssetBalanceUnavailable distinguishes a failed/unknown balance from zero.
var ErrL1AssetBalanceUnavailable = errors.New("L1 asset balance unavailable")

var errL1ViewUnpublished = fmt.Errorf("%w: RGB index not published", ErrL1AssetBalanceUnavailable)

var errL1CarrierUnverified = errors.New("local L1 carrier cannot be verified")

// ErrL1OutputLocalOnly accompanies an output with locally verified assets.
// Its public assets and current UTXO status are unknown and it cannot authorize spending.
var ErrL1OutputLocalOnly = errors.New("only local L1 output data is available")

// l1AssetView is the wallet-local overlay on the public L1 index. It owns no
// durable state; RGB publishes/invalidate its scope after successful writes.
type localL1AssetProtocol interface {
	resolveWalletL1Asset(*Manager, *indexer.AssetName) (*indexer.AssetName, error)
	selectWalletL1Asset(*Manager, string, *indexer.AssetName, *Decimal, map[string]bool) ([]string, error)
	walletL1AssetAmounts(*Manager, string, *indexer.AssetName, map[string]bool, bool) (*Decimal, *Decimal, error)
}

func walletL1AssetProtocol(name *indexer.AssetName) localL1AssetProtocol {
	if name == nil {
		return nil
	}
	adapter, _ := stpAssetProtocols.byName[name.Protocol].(localL1AssetProtocol)
	return adapter
}

// l1TickerKey selects a physical carrier script, not an account's balance.
type l1TickerKey struct {
	asset  indexer.AssetName
	script string
}

type l1AssetView struct {
	indexedTicker    map[l1TickerKey][]*TxOutput
	outputs          map[string]*TxOutput
	faults           map[string]error
	available        indexer.TxAssets
	locked           indexer.TxAssets
	frozenByPoint    map[string]indexer.TxAssets
	outputsByAsset   map[indexer.AssetName][]*TxOutput
	availableByPoint map[string]map[indexer.AssetName]bool
	carriers         map[string]l1AssetCarrier
	channelInventory bool
	pendingChain     bool
	pendingProxy     bool
	pendingSend      bool
	points           map[string]struct{}
}

type l1AssetCarrier struct {
	script  []byte
	value   int64
	binding *rgb11wallet.CarrierBinding // optional independent ownership for Settings
}

func (p *rgb11Manager) invalidateL1AssetView() {
	if p == nil || p.scopeStates == nil {
		return
	}
	p.invalidateL1AssetScope(p.rgb11ScopeKey())
}

func (p *rgb11Manager) invalidateL1AssetScope(key string) {
	r := p.scopeStates
	r.mu.Lock()
	r.invalidateColdViewLocked(key)
	r.mu.Unlock()
	p.accountManagementOwner().queueLocalL1AssetUpdate()
}

func (p *rgb11Manager) localL1AssetView() (*l1AssetView, error) {
	for {
		view, err := p.loadL1AssetViewOnce()
		if view != nil || err != nil {
			return view, err
		}
	}
}

// One generation per call lets the publisher yield to newer events. A
// cold reader may retry, but readers and the publisher install one shared
// pointer per generation, inside the same singleflight.
func (p *rgb11Manager) loadL1AssetViewOnce() (*l1AssetView, error) {
	r, key := p.scopeStates, p.rgb11ScopeKey()
	if r == nil || key == "" {
		return nil, ErrRGB11WalletLocked
	}
	r.mu.RLock()
	view, generation := r.assetViews[key], r.assetGenerations[key]
	r.mu.RUnlock()
	if view != nil {
		return view, nil
	}
	_, err, _ := r.assetViewFlights.Do(key+":"+strconv.FormatUint(generation, 10), func() (any, error) {
		r.mu.RLock()
		current, cached := r.assetGenerations[key] == generation, r.assetViews[key]
		r.mu.RUnlock()
		if !current || cached != nil {
			return nil, nil
		}
		built, err := p.buildL1AssetView()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.assetGenerations[key] != generation {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		r.assetViews[key] = built
		return nil, nil
	})
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.assetGenerations[key] != generation {
		return nil, nil
	}
	if view := r.assetViews[key]; view != nil {
		return view, nil
	}
	return nil, err
}

func (p *rgb11Manager) buildL1AssetView() (*l1AssetView, error) {
	view := &l1AssetView{
		indexedTicker: make(map[l1TickerKey][]*TxOutput),
		outputs:       make(map[string]*TxOutput), faults: make(map[string]error), points: make(map[string]struct{}),
		outputsByAsset:   make(map[indexer.AssetName][]*TxOutput),
		availableByPoint: make(map[string]map[indexer.AssetName]bool),
		carriers:         make(map[string]l1AssetCarrier),
		frozenByPoint:    make(map[string]indexer.TxAssets),
	}
	// Capture one local projection snapshot. A malformed proof must not
	// truncate the read or make an unrelated carrier unusable. Reuse the
	// same key/output-bound quarantine as local RGB selection and recovery.
	records, err := p.projectionStore.ReadLocalRecords()
	if err != nil {
		return nil, err
	}
	local, err := rgb11wallet.SplitLocalProjection(records, p.rgb11ScopeState().ProofFaults...)
	if err != nil {
		return nil, err
	}
	damaged, err := p.protectedRGB11DamagedOutputs(local)
	if err != nil {
		return nil, err
	}
	for point := range local.DamagedOutputs {
		if lock := damaged[point]; lock != nil {
			binding := local.DamagedCarriers[point]
			view.carriers[point] = l1AssetCarrier{script: binding.ActualPkScript, value: lock.Value, binding: binding}
		}
	}
	outputs := local.Outputs
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(local.Records)
	if err != nil {
		return nil, err
	}
	// Reservation protection must also include transfers touching a
	// quarantined carrier until their local state can be recovered.
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	for point := range local.Points {
		view.points[point] = struct{}{}
		view.faults[point] = fmt.Errorf("%w: RGB carrier %s is quarantined", ErrRGB11Inconsistent, point)
	}
	proofIndex := make(map[string]map[indexer.AssetName]*rgb11wallet.AllocationProof)
	for _, proof := range proofs {
		if proof == nil {
			continue
		}
		if proofIndex[proof.OutPoint] == nil {
			proofIndex[proof.OutPoint] = make(map[indexer.AssetName]*rgb11wallet.AllocationProof)
		}
		proofIndex[proof.OutPoint][proof.AssetName] = proof
	}
	requirements := rgb11ProofConfirmationRequirements(transfers)
	healthyTransfers, err := rgb11wallet.TransfersFromProjectionSnapshot(local.Records)
	if err != nil {
		return nil, err
	}
	for _, state := range healthyTransfers {
		if state == nil {
			continue
		}
		if rgb11ChainPendingSend(state) ||
			(state.Direction == "receive" && (state.Status == "awaiting_broadcast" || state.Status == "pending")) {
			view.pendingChain = true
		}
		if state.Direction == "send" && !state.AddressMode && state.TransportMode == RGB11ProxyTransport &&
			(state.Status == "prepared" || state.Status == "relayed" || state.Status == rgb11StatusBroadcastAttempted) {
			view.pendingProxy = true
		}
		if rgb11TransferKeepsInputsLocked(state) && !rgb11ChainPendingSend(state) {
			view.pendingSend = true
		}
	}
	coreSplices := p.accountManagementOwner().cachedCoreSpliceState()
	for _, proof := range proofs {
		if proof == nil {
			continue
		}
		view.points[proof.OutPoint] = struct{}{}
		if proof.Status == "valid" && !rgb11ProofIsAvailable(proof, requirements) {
			if coreSplices != nil && proof.Confirmations == 0 {
				if track, exists := coreSplices.points[proof.OutPoint]; exists {
					identity, err := rgb11SpliceRecvProofID(proof)
					if err == nil && track.Allocation == identity {
						continue // exact Core block worker, not an ordinary pending scan
					}
				}
			}
			view.pendingChain = true
		}
	}

	reserved := rgb11ReservedInputOutpoints(transfers)
	retired := p.retiredRGB11ProjectionPoints(local, reserved)
	scopeState := p.rgb11ScopeState()
	coldCheckPending := rgb11ColdCarrierScopeUnverified(scopeState.ColdCarrierCheck)
	disputed := scopeState.ReservationConflicts
	for _, output := range outputs {
		if output == nil {
			continue
		}
		point := output.OutPointStr
		if retired[point] {
			continue
		}
		projected := output.Clone()
		projected.Assets = nil
		// Locally owned standard RGB outputs are taproot; projected
		// P2WSH outputs are channel inventory, not L1 wallet balance.
		channel := txscript.IsPayToWitnessScriptHash(output.OutValue.PkScript)
		protectCarrier := local.Points[point]
		// A receipt fault can leave the output and independently verified
		// physical binding intact. Keep that ownership evidence for exact
		// custody review without projecting the allocation as spendable.
		carrierBinding := local.DamagedCarriers[point]
		if carrierBinding != nil && (!local.Points[point] || carrierBinding.OutPoint != point ||
			!bytes.Equal(carrierBinding.ActualPkScript, projected.OutValue.PkScript)) {
			carrierBinding = nil
		}
		for _, asset := range output.Assets {
			if asset.Name.Protocol != rgb11wallet.Protocol {
				continue
			}
			if local.Points[point] {
				if !channel && p.knownFrozenRGB11Amount(local, point, asset.Name) {
					if err := view.locked.Add(&asset); err != nil {
						return nil, err
					}
					frozen := view.frozenByPoint[point]
					if err := frozen.Add(&asset); err != nil {
						return nil, err
					}
					view.frozenByPoint[point] = frozen
				}
				continue
			}
			proof := proofIndex[point][asset.Name]
			if proof == nil {
				view.faults[point] = fmt.Errorf("%w: proof missing for %s %s", ErrRGB11Inconsistent, point, asset.Name.String())
				protectCarrier = true
				view.points[point] = struct{}{}
				continue
			}
			if !rgb11ProofIsCurrent(proof) {
				if proof.Status != "spending" {
					protectCarrier = true
				}
				continue
			}
			protectCarrier = true
			carrierBinding = proof.CarrierBinding
			projected.Assets = append(projected.Assets, *asset.Clone())
		}
		if protectCarrier {
			view.carriers[point] = l1AssetCarrier{script: projected.OutValue.PkScript, value: projected.OutValue.Value, binding: carrierBinding}
			view.outputs[point] = projected
		}
		if view.faults[point] != nil {
			continue
		}
		script := string(projected.OutValue.PkScript)
		for _, asset := range projected.Assets {
			if projected.GetAsset(&asset.Name) == nil {
				continue
			}
			key := l1TickerKey{asset: asset.Name, script: script}
			rows := view.indexedTicker[key]
			if n := len(rows); n == 0 || rows[n-1] != projected {
				view.indexedTicker[key] = append(rows, projected)
			}
		}
		if channel {
			continue // channel inventory is visible by script, not in account balances
		}
		for _, asset := range projected.Assets {
			proof := proofIndex[point][asset.Name]
			amounts := &view.locked
			if !coldCheckPending && !reserved[point] && !disputed[point] && rgb11ProofIsAvailable(proof, requirements) {
				amounts = &view.available
				if view.availableByPoint[point] == nil {
					view.availableByPoint[point] = make(map[indexer.AssetName]bool)
				}
				view.availableByPoint[point][asset.Name] = true
			}
			if err := amounts.Add(&asset); err != nil {
				return nil, err
			}
			view.outputsByAsset[asset.Name] = append(view.outputsByAsset[asset.Name], projected)
		}
	}
	for _, outputs := range view.outputsByAsset {
		sort.Slice(outputs, func(i, j int) bool { return outputs[i].OutPointStr < outputs[j].OutPointStr })
	}
	for _, outputs := range view.indexedTicker {
		sort.Slice(outputs, func(i, j int) bool { return outputs[i].OutPointStr < outputs[j].OutPointStr })
	}
	return view, nil
}

// An account's primary address represents its wallet balance. An explicit
// derived or channel address represents only outputs with that physical script.
func (p *Manager) l1AddressQuery(address string) (*l1AssetView, []byte, error) {
	return p.l1AddressView(address, false)
}

func (p *Manager) l1AddressView(address string, published bool) (*l1AssetView, []byte, error) {
	readView := p.localL1AssetView
	if published {
		readView = p.readPublishedL1AssetView
	}
	if _, known := p.localRGB11ScopeForAddress(address); known {
		view, err := readView(address)
		return view, nil, err
	}
	script, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		return nil, nil, nil // preserve the public indexer's address validation
	}
	if p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return nil, script, nil
	}
	active, ok := p.localRGB11ScopeForAddress("")
	if !ok {
		return nil, script, nil
	}
	channelScript := txscript.IsPayToWitnessScriptHash(script)
	var waiting bool
	for _, account := range p.localL1AssetAddresses() {
		scope, ok := p.localRGB11ScopeForAddress(account)
		if !ok || scope.walletID != active.walletID || scope.generation != active.generation {
			continue
		}
		key := rgb11StorageScope(scope.walletID, scope.accountIndex)
		registry := p.rgbManager.scopeStates
		registry.mu.RLock()
		cached := registry.assetViews[key]
		registry.mu.RUnlock()
		if cached == nil && channelScript {
			if published {
				waiting = true
				continue
			}
			// Legacy UI consumers may materialize the local view on a cold read.
			cached, err = readView(account)
			if err != nil {
				return nil, script, err
			}
		}
		if cached != nil {
			for _, carrier := range cached.carriers {
				if bytes.Equal(carrier.script, script) {
					view, err := readView(account)
					return view, script, err
				}
			}
		}
		if channelScript {
			continue
		}
		// Witness receive keys are already indexed by their exact script.
		store := rgb11wallet.NewProjectionStore(p.db, nil)
		if err := store.SetScope(key); err != nil {
			return nil, script, err
		}
		if _, err := store.LoadReceiveKey(script); errors.Is(err, indexer.ErrKeyNotFound) {
			continue
		} else if err != nil {
			return nil, script, err
		}
		view, err := readView(account)
		return view, script, err
	}
	if waiting {
		// An unpublished scope cannot yet rule out this pool script.
		return nil, script, ErrL1AssetBalanceUnavailable
	}
	return nil, script, nil
}

func (v *l1AssetView) forScript(script []byte) (*l1AssetView, error) {
	if v == nil || script == nil {
		return v, nil
	}
	view := &l1AssetView{outputsByAsset: make(map[indexer.AssetName][]*TxOutput), availableByPoint: v.availableByPoint}
	if txscript.IsPayToWitnessScriptHash(script) {
		// Channel inventory is excluded from the account totals. An exact
		// script query exposes it as locked, using the same verified outputs
		// as the ticker list.
		view.channelInventory = true
		for point := range v.outputs {
			output, err := v.verifiedOutput(point)
			if err != nil || output == nil || !bytes.Equal(output.OutValue.PkScript, script) {
				continue
			}
			for _, asset := range output.Assets {
				if err := view.locked.Add(&asset); err != nil {
					return nil, err
				}
			}
		}
		return view, nil
	}
	for point, assets := range v.frozenByPoint {
		if bytes.Equal(v.carriers[point].script, script) {
			for _, asset := range assets {
				if err := view.locked.Add(&asset); err != nil {
					return nil, err
				}
			}
		}
	}
	for name, outputs := range v.outputsByAsset {
		for _, output := range outputs {
			if !bytes.Equal(output.OutValue.PkScript, script) {
				continue
			}
			asset, err := output.Assets.Find(&name)
			if err != nil {
				return nil, err
			}
			amounts := &view.locked
			if v.availableByPoint[output.OutPointStr][name] {
				amounts = &view.available
			}
			if err := amounts.Add(asset); err != nil {
				return nil, err
			}
			view.outputsByAsset[name] = append(view.outputsByAsset[name], output)
		}
	}
	return view, nil
}

func (p *Manager) localL1AssetView(address string) (*l1AssetView, error) {
	if p.rgbManager == nil {
		return nil, nil
	}
	scope, ok := p.localRGB11ScopeForAddress(address)
	if !ok {
		return nil, nil
	}
	r := p.rgbManager.scopeStates
	if r != nil {
		r.mu.RLock()
		view := r.assetViews[rgb11StorageScope(scope.walletID, scope.accountIndex)]
		r.mu.RUnlock()
		if view != nil {
			p.mutex.RLock()
			current := scope.generation == p.accountGeneration
			p.mutex.RUnlock()
			if !current {
				return nil, ErrRGB11OperationScopeChanged
			}
			return view, nil
		}
	}
	account, ok := p.materializeLocalRGB11Scope(scope)
	if !ok {
		return nil, ErrRGB11OperationScopeChanged
	}
	manager, err := p.newScopedRGB11Manager(account)
	if err != nil {
		return nil, err
	}
	view, err := manager.localL1AssetView()
	p.mutex.RLock()
	current := scope.generation == p.accountGeneration
	p.mutex.RUnlock()
	if !current {
		return nil, ErrRGB11OperationScopeChanged
	}
	return view, err
}

func (v *l1AssetView) amount(name *indexer.AssetName, excluded map[string]bool, locks map[string]*LockedUtxo) (available, locked *Decimal) {
	if v == nil {
		return nil, nil
	}
	if asset, _ := v.available.Find(name); asset != nil {
		available = asset.Amount.Clone()
	}
	if asset, _ := v.locked.Find(name); asset != nil {
		locked = asset.Amount.Clone()
	}
	for _, output := range v.outputsByAsset[*name] {
		point := output.OutPointStr
		_, skip := excluded[point]
		if !v.availableByPoint[point][*name] || (!skip && rgb11CarrierLockAllowsSpend(locks[point])) {
			continue
		}
		amount := output.GetAsset(name)
		available = available.Sub(amount)
		locked = locked.AddAlignPrecision(amount)
	}
	return available, locked
}

func (p *Manager) selectLocalL1Asset(address string, name *indexer.AssetName, amount *Decimal, excluded map[string]bool) ([]string, error) {
	view, err := p.localL1AssetView(address)
	if err != nil {
		return nil, err
	}
	var points []string
	var total *Decimal
	if view != nil {
		locks := p.utxoLockerL1.GetLockedUtxoList()
		for _, output := range view.outputsByAsset[*name] {
			point := output.OutPointStr
			if _, skip := excluded[point]; skip || !view.availableByPoint[point][*name] || !rgb11CarrierLockAllowsSpend(locks[point]) {
				continue
			}
			points = append(points, point)
			total = total.AddAlignPrecision(output.GetAsset(name))
			if total.Cmp(amount) >= 0 {
				return points, nil
			}
		}
	}
	return nil, fmt.Errorf(ERR_NO_ASSETS)
}

// Indexer address endpoints select the physical Bitcoin script. Account-level
// balance and selection include the account's derived scripts as well.
func (p *Manager) indexedTickerOutputs(address string, ticker *indexer.AssetName) ([]*indexerwire.TxOutputInfo, error) {
	script, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		return nil, err
	}
	view, _, err := p.l1AddressView(address, true)
	if err != nil || view == nil {
		return nil, err
	}
	if ticker == nil {
		return nil, nil
	}
	outputs := view.indexedTicker[l1TickerKey{asset: *ticker, script: string(script)}]
	rows := make([]*indexerwire.TxOutputInfo, 0, len(outputs))
	for _, output := range outputs {
		row := output.Clone().ToAssetsInUtxo()
		row.PkScript = bytes.Clone(row.PkScript)
		rows = append(rows, row)
	}
	return rows, nil
}

// Both plain-sat balances and their outpoints use these custody rules.
func (p *Manager) classifyL1PlainRows(rows []*indexerwire.TxOutputInfo, view *l1AssetView) ([]*indexerwire.TxOutputInfo, error) {
	if rows == nil {
		return nil, nil
	}
	locker := p.utxoLockerL1
	if locker != nil {
		locker.mutex.Lock()
		defer locker.mutex.Unlock()
		if err := locker.reload(); err != nil {
			return nil, err
		}
	}
	plain := make([]*indexerwire.TxOutputInfo, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			return nil, fmt.Errorf("missing plain Bitcoin output")
		}
		if locker != nil && locker.confirmedL1InputSpent(row.OutPoint) {
			continue
		}
		if view != nil {
			if _, exists := view.carriers[row.OutPoint]; exists {
				continue
			}
		}
		if locker == nil || !locker.knownRGB11Carrier(row.OutPoint) {
			plain = append(plain, row)
		}
	}
	return plain, nil
}

// Preserve public list order and isolate unverified carriers. Use the usual
// outpoint resolver for outputs that carry local assets.
func (p *IndexerRPCClientMgr) mergeAssetRows(rows []*indexerwire.TxOutputInfo) []*indexerwire.TxOutputInfo {
	if p.localAssets == nil || rows == nil {
		return rows
	}
	result := make([]*indexerwire.TxOutputInfo, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			return nil
		}
		known, err := p.localAssets.utxoLockerL1.mayHaveRGB11Carrier(row.OutPoint)
		if err != nil {
			Log.Warnf("L1 UTXO lookup for %s: %v", row.OutPoint, err)
			return nil
		}
		if known {
			output, err := p.localAssets.overlayVerifiedL1Output(row.ToTxOutput())
			if errors.Is(err, errL1CarrierUnverified) {
				Log.Warnf("L1 asset lookup for %s: %v", row.OutPoint, err)
				continue
			}
			if err != nil {
				Log.Warnf("L1 asset lookup for %s: %v", row.OutPoint, err)
				return nil
			}
			row = output.ToAssetsInUtxo()
		}
		result = append(result, row)
	}
	return result
}

func (p *Manager) getL1TxOutput(outpoint string) (*TxOutput, error) {
	base, err := p.l1IndexerClient.getIndexedTxOutput(outpoint)
	if err != nil || base == nil {
		local, localErr := p.findLocalL1Output(outpoint, "", true)
		if localErr != nil {
			return nil, localErr
		}
		if local != nil {
			out := local.Clone()
			out.OutValue.PkScript = bytes.Clone(local.OutValue.PkScript)
			return out, errors.Join(ErrL1OutputLocalOnly, err)
		}
		return nil, err
	}
	return p.overlayKnownL1With(outpoint, base, true)
}

func (p *Manager) overlayKnownL1Output(point string, base *TxOutput) (*TxOutput, error) {
	return p.overlayKnownL1With(point, base, false)
}

func (p *Manager) overlayKnownL1With(point string, base *TxOutput, published bool) (*TxOutput, error) {
	known, err := p.utxoLockerL1.mayHaveRGB11Carrier(point)
	if err != nil {
		return nil, err
	}
	if !known {
		return base, nil
	}
	if base.OutPointStr != point {
		return nil, fmt.Errorf("%w: indexer output does not match %s", ErrL1AssetBalanceUnavailable, point)
	}
	return p.overlayVerifiedL1With(base, published)
}

func (p *Manager) overlayVerifiedL1Output(base *TxOutput) (*TxOutput, error) {
	return p.overlayVerifiedL1With(base, false)
}

func (p *Manager) overlayVerifiedL1With(base *TxOutput, published bool) (*TxOutput, error) {
	point := base.OutPointStr
	address, _ := AddrFromPkScript(base.OutValue.PkScript)
	projected, err := p.findLocalL1Output(point, address, published)
	if err != nil {
		return nil, err
	}
	if projected != nil && base.Value() == projected.Value() && bytes.Equal(base.OutValue.PkScript, projected.OutValue.PkScript) {
		return overlayL1Assets(base, projected)
	}
	return nil, fmt.Errorf("%w: %w at %s", ErrL1AssetBalanceUnavailable, errL1CarrierUnverified, point)
}

func (p *Manager) findLocalL1Output(point, address string, published bool) (*TxOutput, error) {
	known, err := p.utxoLockerL1.mayHaveRGB11Carrier(point)
	if err != nil {
		return nil, err
	}
	if !known {
		return nil, nil
	}
	if p.rgbManager == nil {
		if published {
			return nil, errors.Join(ErrL1AssetBalanceUnavailable, errL1CarrierUnverified)
		}
		return nil, nil
	}
	read := p.localL1AssetView
	if published {
		read = p.readPublishedL1AssetView
	}
	active, _ := p.localRGB11ScopeForAddress("")
	preferred, ok := p.localRGB11ScopeForAddress(address)
	if !ok || active.walletID != preferred.walletID || active.generation != preferred.generation {
		preferred = active
	}
	lookup := func(scope localRGB11AddressScope) (*TxOutput, error) {
		view, err := read(scope.address)
		if err != nil || view == nil {
			return nil, err
		}
		output, err := view.verifiedOutput(point)
		if err != nil {
			return nil, fmt.Errorf("%w: %w: %w", ErrL1AssetBalanceUnavailable, errL1CarrierUnverified, err)
		}
		return output, nil
	}
	var pending error
	if preferred.address != "" {
		if output, err := lookup(preferred); errors.Is(err, errL1ViewUnpublished) {
			// The selected account may not own this exact carrier.
			pending = err
		} else if err != nil || output != nil {
			return output, err
		}
	}
	// Only an already registered carrier reaches here. Check exact stored
	// outpoint keys before opening another account's asset view.
	for _, other := range p.localL1AssetAddresses() {
		if other == preferred.address {
			continue
		}
		scope, ok := p.localRGB11ScopeForAddress(other)
		if !ok || scope.walletID != active.walletID || scope.generation != active.generation {
			continue
		}
		if published {
			if output, err := lookup(scope); errors.Is(err, errL1ViewUnpublished) {
				pending = err
			} else if output != nil || err != nil {
				return output, err
			}
			continue
		}
		store := rgb11wallet.NewProjectionStore(p.db, nil)
		if err := store.SetScope(rgb11StorageScope(scope.walletID, scope.accountIndex)); err != nil {
			return nil, err
		}
		stored, err := store.LoadOutput(point)
		if errors.Is(err, indexer.ErrKeyNotFound) || err == nil && stored == nil {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrL1AssetBalanceUnavailable, err)
		}
		return lookup(scope)
	}
	if published {
		if pending != nil {
			return nil, errors.Join(pending, errL1CarrierUnverified)
		}
		return nil, fmt.Errorf("%w: %w at %s", ErrL1AssetBalanceUnavailable, errL1CarrierUnverified, point)
	}
	return nil, pending
}

func (p *rgb11Manager) overlayL1Output(outpoint string, base *TxOutput) (*TxOutput, error) {
	view, err := p.localL1AssetView()
	if err != nil {
		return nil, err
	}
	projected, err := view.verifiedOutput(outpoint)
	if err != nil {
		return nil, err
	}
	if projected == nil {
		return base, nil
	}
	if base.OutPointStr != outpoint || base.Value() != projected.Value() || !bytes.Equal(base.OutValue.PkScript, projected.OutValue.PkScript) {
		return nil, fmt.Errorf("%w: inconsistent carrier %s", ErrRGB11Inconsistent, outpoint)
	}
	return overlayL1Assets(base, projected)
}

func (v *l1AssetView) verifiedOutput(point string) (*TxOutput, error) {
	if err := v.faults[point]; err != nil {
		return nil, err
	}
	output := v.outputs[point]
	if output == nil || len(output.Assets) == 0 {
		return nil, nil
	}
	if output.OutPointStr != point {
		return nil, fmt.Errorf("%w: inconsistent carrier %s", ErrRGB11Inconsistent, point)
	}
	return output, nil
}

func overlayL1Assets(base, projected *TxOutput) (*TxOutput, error) {
	result := base.Clone()
	for _, asset := range projected.Assets {
		result.RemoveAsset(&asset.Name)
		if err := result.Assets.Add(&asset); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (p *rgb11Manager) getL1TxOutput(outpoint string) (*TxOutput, error) {
	base, err := p.l1IndexerClient.getIndexedTxOutput(outpoint)
	if err != nil || base == nil {
		return base, err
	}
	return p.overlayL1Output(outpoint, base)
}

// L1AssetLocalAvailability augments a generic summary with locally accounted
// amounts, without querying a protocol service or reading proofs again.
type L1AssetLocalAvailability struct {
	Name      indexer.AssetName
	Precision int
	Available string
	Locked    string
}
