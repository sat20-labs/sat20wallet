package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"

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

// l1AssetView is the SDK publication for a single account. Asset facts are
// owned by the RGB index, while monitor work and custody belong to the host.
type l1AssetView struct {
	index        *rgb11wallet.AssetIndex
	faults       map[string]error
	splice       map[string]bool
	carriers     map[string]l1AssetCarrier
	pool         map[string]*rgbPoolEntry
	poolFaults   map[rgbPoolQuery]error
	pendingChain bool
	pendingProxy bool
	pendingSend  bool
	refreshLocal bool
	points       map[string]struct{}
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
	p.ProjectionCommitted(key)
	p.Manager.queueLocalL1AssetUpdate()
}

func (p *rgb11Manager) ProjectionCommitted(key string) {
	if p.scopeStates == nil || key == "" {
		return
	}
	r := p.scopeStates
	r.mu.Lock()
	delete(r.ledgers, key)
	r.revisions[key]++
	r.invalidateColdViewLocked(key)
	r.mu.Unlock()
}

func (p *rgb11Manager) localL1AssetView() (*l1AssetView, error) {
	return p.startupAssetView(nil, 0)
}

func (p *rgb11Manager) startupAssetView(repair *rgb11StartupRepair, revision uint64) (*l1AssetView, error) {
	for {
		view, err := p.readAssetView(nil, repair, revision)
		if view != nil || err != nil {
			return view, err
		}
	}
}

// A complete committed snapshot can supply the very records the cold
// publisher would otherwise read. The caller owns them until publication
// returns. Only decoded index facts survive that call.
type committedProjection struct {
	key        string
	generation uint64
	records    []rgb11wallet.SnapshotRecord
	local      []rgb11wallet.SnapshotRecord
	validated  *rgb11wallet.LocalProjection
}

// One generation per call lets the publisher yield to newer events. A
// cold reader may retry, but readers and the publisher install one shared
// pointer per generation, inside the same singleflight.
func (p *rgb11Manager) loadL1AssetViewOnce(committed *committedProjection) (*l1AssetView, error) {
	return p.readAssetView(committed, nil, 0)
}

func (p *rgb11Manager) readAssetView(committed *committedProjection, repair *rgb11StartupRepair, revision uint64) (*l1AssetView, error) {
	r, key := p.scopeStates, p.rgb11ScopeKey()
	if r == nil || key == "" {
		return nil, ErrRGB11WalletLocked
	}
	r.mu.RLock()
	view, generation := r.assetViews[key], r.assetGenerations[key]
	r.mu.RUnlock()
	if committed != nil && (committed.key != key || committed.generation != generation) {
		return nil, nil
	}
	if view != nil {
		return view, nil
	}
	_, err, _ := r.assetViewFlights.Do(key+":"+strconv.FormatUint(generation, 10), func() (any, error) {
		r.mu.RLock()
		current, cached := r.assetGenerations[key] == generation, r.assetViews[key]
		d, needLedger := r.patches[key], r.ledgers[key] == nil
		// Cold protection changes availability but leaves the records intact.
		// A patch or quarantine still needs the original, unfiltered rows.
		if repair != nil && (d != nil || r.revisions[key] != revision || len(r.states[key].ProofFaults) != 0 ||
			len(repair.view.Frozen) != 0 || len(repair.view.Faults) != 0) {
			repair = nil
		}
		r.mu.RUnlock()
		if !current || cached != nil {
			return nil, nil
		}
		var records []rgb11wallet.SnapshotRecord
		if d != nil {
			var err error
			records, err = p.readRGBPatch(key, generation, d, committed)
			if err != nil {
				return nil, err
			}
		} else if repair != nil {
			records = repair.view.Records
		} else if committed != nil && committed.records != nil {
			records = committed.records
		} else {
			var err error
			records, err = p.projectionStore.ReadLocalRecords()
			if err != nil {
				return nil, err
			}
		}
		built, faults, err := p.buildL1AssetView(records, repair)
		var ledger *rgbLedger
		if err == nil && needLedger {
			ledger, err = newRGBLedger(records)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.assetGenerations[key] != generation {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		// A racing recovery can have repaired the old snapshot. Publish
		// diagnostics only after validating the exact generation.
		state := r.states[key]
		if state.addProofFaults(faults) {
			r.states[key] = state
		}
		if ledger != nil && r.ledgers[key] == nil {
			r.ledgers[key] = ledger
		}
		if d != nil {
			r.installRGBPatch(key, d, built)
		} else {
			r.linkView(key, built, true)
		}
		r.poolSources.link(key, built.pool)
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

func (p *rgb11Manager) buildL1AssetView(records []rgb11wallet.SnapshotRecord, repair *rgb11StartupRepair) (*l1AssetView, []rgb11wallet.ProofFault, error) {
	// Capture one local projection snapshot. A malformed proof must not
	// truncate the read or make an unrelated carrier unusable. Reuse the
	// same key/output-bound quarantine as local RGB selection and recovery.
	scopeState := p.rgb11ScopeState()
	if repair != nil {
		return p.indexAssetView(records, repair.view, scopeState, repair.transfers)
	}
	local, err := rgb11wallet.SplitLocalProjection(records, scopeState.ProofFaults...)
	if err != nil {
		return nil, nil, err
	}
	return p.indexLocalView(records, local, scopeState)
}

// A validated commit already owns the exact decoded projection used to
// calculate its lock plan. Reuse it for the corresponding asset view.
func (p *rgb11Manager) indexLocalView(records []rgb11wallet.SnapshotRecord, local *rgb11wallet.LocalProjection,
	scopeState rgb11ScopeBackupState) (*l1AssetView, []rgb11wallet.ProofFault, error) {
	// Reservation protection must also include transfers touching a
	// quarantined carrier until their local state can be recovered.
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil, nil, err
	}
	return p.indexAssetView(records, local, scopeState, transfers)
}

func (p *rgb11Manager) indexAssetView(records []rgb11wallet.SnapshotRecord, local *rgb11wallet.LocalProjection,
	scopeState rgb11ScopeBackupState, transfers []*rgb11wallet.TransferState) (*l1AssetView, []rgb11wallet.ProofFault, error) {
	view := &l1AssetView{
		faults: make(map[string]error), splice: make(map[string]bool), points: make(map[string]struct{}),
		carriers: make(map[string]l1AssetCarrier),
	}
	damaged, err := p.protectedRGB11DamagedOutputs(local)
	if err != nil {
		return nil, nil, err
	}
	for point := range local.DamagedOutputs {
		if lock := damaged[point]; lock != nil {
			binding := local.DamagedCarriers[point]
			view.carriers[point] = l1AssetCarrier{script: binding.ActualPkScript, value: lock.Value, binding: binding}
		}
	}
	for point := range local.Points {
		view.points[point] = struct{}{}
	}
	for _, row := range records {
		if strings.HasPrefix(row.Key, "receive-reservation-") {
			view.refreshLocal = true
			break
		}
	}
	requirements := rgb11ProofConfirmationRequirements(transfers)
	healthyTransfers := transfers
	if len(local.Frozen) != 0 {
		healthyTransfers, err = rgb11wallet.TransfersFromProjectionSnapshot(local.Records)
		if err != nil {
			return nil, nil, err
		}
	}
	for _, state := range healthyTransfers {
		if state == nil {
			continue
		}
		if rgb11ChainPending(state) {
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
	for _, proof := range local.Proofs {
		if proof == nil {
			continue
		}
		view.points[proof.OutPoint] = struct{}{}
		if proof.Status == "inconsistent" {
			view.refreshLocal = true
		}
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

	view.index, err = p.indexRGB11Projection(local, transfers, requirements, view.faults)
	if err != nil {
		return nil, nil, err
	}
	var poolOwner rgbPoolOwner
	for point, output := range view.index.Outputs() {
		binding := local.DamagedCarriers[point]
		if binding != nil && (!local.Points[point] || binding.OutPoint != point ||
			!bytes.Equal(binding.ActualPkScript, output.OutValue.PkScript)) {
			binding = nil
		}
		for _, asset := range output.Assets {
			proof := view.index.Allocation(point, asset.Name)
			binding = proof.CarrierBinding
			if !view.index.IsMixed(point) && view.index.IsAvailable(point) && (proof.Status == "valid" || proof.Status == "settled") {
				_, view.splice[point] = p.rgb11StandardSpliceKey(proof, output)
			}
		}
		if txscript.IsPayToWitnessScriptHash(output.OutValue.PkScript) {
			if poolOwner.scope == "" {
				poolOwner = rgbPoolOwnerOf(p.scopeAccount().Wallet)
			}
			if err := view.trackPoolOutput(poolOwner, output, scopeState.ReservationConflicts[point]); err != nil {
				return nil, nil, err
			}
		}
		view.carriers[point] = l1AssetCarrier{script: output.OutValue.PkScript, value: output.Value(), binding: binding}
		if view.faults[point] != nil {
			view.points[point] = struct{}{}
		}
	}
	// A quarantined carrier may have no decodable allocation left to
	// index. Its script and fault still prevent a false empty quote.
	for _, fault := range local.Faults {
		script := view.carriers[fault.OutPoint].script
		if !txscript.IsPayToWitnessScriptHash(script) {
			continue
		}
		channel, err := GetP2WSHaddressFromScript(script)
		if err != nil {
			return nil, nil, err
		}
		if view.poolFaults == nil {
			view.poolFaults = make(map[rgbPoolQuery]error)
		}
		view.poolFaults[rgbPoolQuery{channel, fault.AssetName}] = view.faults[fault.OutPoint]
	}
	return view, local.Faults, nil
}

// Share one set of availability and custody rules between the live index
// and a detailed snapshot captured under the reservation read gate.
func (p *rgb11Manager) indexRGB11Projection(local *rgb11wallet.LocalProjection, transfers []*rgb11wallet.TransferState,
	requirements map[string]int64, faults map[string]error) (*rgb11wallet.AssetIndex, error) {
	for point := range local.Points {
		faults[point] = fmt.Errorf("%w: RGB carrier %s is quarantined", ErrRGB11Inconsistent, point)
	}
	reserved := rgb11ReservedInputOutpoints(transfers)
	retired := p.retiredRGB11ProjectionPoints(local, reserved)
	scopeState := p.rgb11ScopeState()
	coldCheckPending := rgb11ColdCarrierScopeUnverified(scopeState.ColdCarrierCheck)
	disputed := scopeState.ReservationConflicts
	return rgb11wallet.BuildAssetIndex(local, rgb11wallet.IndexState{
		Retired: retired, Faults: faults, OwnsFrozen: p.ownsRGB11DamagedCarrier,
		Available: func(proof *rgb11wallet.AllocationProof) bool {
			return !coldCheckPending && !reserved[proof.OutPoint] && !disputed[proof.OutPoint] &&
				rgb11ProofIsAvailable(proof, requirements)
		},
	})
}

// An account's primary address represents its wallet balance. An explicit
// derived or channel address represents only outputs with that physical script.
func (p *Manager) l1AddressQuery(address string) (*l1AssetView, []byte, error) {
	if _, known := p.localRGB11ScopeForAddress(address); known {
		view, err := p.readPublishedL1AssetView(address)
		return view, nil, err
	}
	script, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		return nil, nil, nil
	}
	view, err := p.physicalAssetView("", script)
	return view, script, err
}

func (v *l1AssetView) forScript(script []byte) *rgb11wallet.Holdings {
	if v == nil {
		return nil
	}
	return v.index.Holdings(script)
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

// Reads borrow the live lock table under one read lock. The result never
// retains lock rows. Actual reservations still recheck under the write gate.
func (l *UtxoLocker) readAssetLocks(read func(map[string]*LockedUtxo)) error {
	if l == nil {
		return ErrL1AssetBalanceUnavailable
	}
	l.mutex.RLock()
	defer l.mutex.RUnlock()
	if l.loadErr != nil {
		return l.loadErr
	}
	read(l.lockmap)
	return nil
}

func assetLockFilter(excluded map[string]bool, locks map[string]*LockedUtxo) func(string) bool {
	if len(excluded) == 0 && len(locks) == 0 {
		return nil
	}
	return func(point string) bool {
		_, skip := excluded[point]
		return skip || !rgb11CarrierLockAllowsSpend(locks[point])
	}
}

func (p *Manager) selectLocalL1Asset(address string, name *indexer.AssetName, amount *Decimal, excluded map[string]bool) ([]string, error) {
	view, err := p.readPublishedL1AssetView(address)
	if err != nil {
		return nil, err
	}
	var points []string
	var total *Decimal
	err = p.utxoLockerL1.readAssetLocks(func(locks map[string]*LockedUtxo) {
		skip := assetLockFilter(excluded, locks)
		for _, output := range view.forScript(nil).Candidates(*name) {
			point := output.OutPointStr
			if skip != nil && skip(point) {
				continue
			}
			points = append(points, point)
			total = total.AddAlignPrecision(output.GetAsset(name))
			if total.Cmp(amount) >= 0 {
				return
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if total == nil || total.Cmp(amount) < 0 {
		return nil, fmt.Errorf(ERR_NO_ASSETS)
	}
	return points, nil
}

// Indexer address endpoints select the physical Bitcoin script. Account-level
// balance and selection include the account's derived scripts as well.
func (p *Manager) indexedTickerOutputs(address string, ticker *indexer.AssetName) ([]*indexerwire.TxOutputInfo, error) {
	script, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		return nil, err
	}
	view, _, err := p.l1AddressQuery(address)
	if err != nil || view == nil {
		return nil, err
	}
	if ticker == nil {
		return nil, nil
	}
	outputs := view.forScript(script).Rows(*ticker)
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
		known, err := p.localAssets.isLocalCarrier(row.OutPoint)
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
		local, localErr := p.findLocalL1Output(outpoint)
		if localErr != nil {
			return nil, localErr
		}
		if local != nil {
			out := rgb11wallet.CloneOutput(local)
			return out, errors.Join(ErrL1OutputLocalOnly, err)
		}
		return nil, err
	}
	return p.overlayKnownL1Output(outpoint, base)
}

func (p *Manager) overlayKnownL1Output(point string, base *TxOutput) (*TxOutput, error) {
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
	return p.overlayVerifiedL1Output(base)
}

func (p *Manager) overlayVerifiedL1Output(base *TxOutput) (*TxOutput, error) {
	point := base.OutPointStr
	projected, err := p.findLocalL1Output(point)
	if err != nil {
		return nil, err
	}
	if projected != nil && base.Value() == projected.Value() && bytes.Equal(base.OutValue.PkScript, projected.OutValue.PkScript) {
		return overlayL1Assets(base, projected)
	}
	return nil, fmt.Errorf("%w: %w at %s", ErrL1AssetBalanceUnavailable, errL1CarrierUnverified, point)
}

func (p *Manager) findLocalL1Output(point string) (*TxOutput, error) {
	known, err := p.isLocalCarrier(point)
	if err != nil || !known {
		return nil, err
	}
	view, err := p.physicalAssetView(point, nil)
	if err == nil && view != nil {
		var out *TxOutput
		out, err = view.verifiedOutput(point)
		if out != nil {
			return out, nil
		}
	}
	return nil, errors.Join(ErrL1AssetBalanceUnavailable, errL1CarrierUnverified, err)
}

func (p *rgb11Manager) overlayL1Output(outpoint string, base *TxOutput) (*TxOutput, error) {
	// Transfer preparation can commit policy changes between selection
	// and witness construction. Join that generation's publication here.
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
	output := v.index.Output(point)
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
	base, err := p.Manager.l1IndexerClient.getIndexedTxOutput(outpoint)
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

// The public L1 client depends only on wallet-local read operations.
// It cannot open a proof store, mutate reservations or initiate RGB sync.
type localL1Index interface {
	getL1TxOutput(string) (*TxOutput, error)
	indexedTicker(*indexer.AssetName) *indexer.TickerInfo
	indexedTickerOutputs(string, *indexer.AssetName) ([]*indexerwire.TxOutputInfo, error)
	indexedSummary(string) (*indexerwire.AssetSummary, error)
	plainOutputs(string, []*indexerwire.TxOutputInfo) ([]*indexerwire.TxOutputInfo, error)
	isLocalCarrier(string) (bool, error)
	overlayVerifiedL1Output(*TxOutput) (*TxOutput, error)
}

func (p *Manager) indexedSummary(address string) (*indexerwire.AssetSummary, error) {
	result, _, err := p.readOnlineL1AssetSummary(address, true)
	return result, err
}

func (p *Manager) plainOutputs(address string, rows []*indexerwire.TxOutputInfo) ([]*indexerwire.TxOutputInfo, error) {
	// Published carriers complement the Locker during pending transitions.
	// A cold RGB index never causes a scan on a plain Bitcoin query.
	view, _, err := p.l1AddressQuery(address)
	if err != nil && !errors.Is(err, errL1ViewUnpublished) {
		return nil, err
	}
	return p.classifyL1PlainRows(rows, view)
}

func (p *Manager) isLocalCarrier(point string) (bool, error) {
	return p.utxoLockerL1.mayHaveRGB11Carrier(point)
}

func (p *Manager) indexedTicker(name *indexer.AssetName) *indexer.TickerInfo {
	info := p.getTickerInfo(name)
	if info == nil {
		return nil
	}
	result := *info
	result.Content = bytes.Clone(info.Content)
	return &result
}
