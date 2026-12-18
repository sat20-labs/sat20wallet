package wallet

import (
	"errors"
	"sort"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"

	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// UtxoLockView is a serialization-only wrapper. LockedUtxo's persisted shape
// and the locker's write/release behavior remain unchanged.
type UtxoLockView struct {
	*LockedUtxo
	Category string `json:"category"` // manual, rgb, or other; not an unlock permission
}

func DescribeUtxoLock(lock *LockedUtxo) UtxoLockView {
	view := UtxoLockView{LockedUtxo: cloneLockedUtxo(lock), Category: "other"}
	if lock == nil {
		return view
	}
	switch lock.Reason {
	case common.UtxoLockRGB, common.UtxoLockRGBPending, common.UtxoLockRGBWithdrawal:
		view.Category = "rgb"
	case common.UtxoLockManual:
		view.Category = "manual"
	}
	if isRGB11CarrierLock(lock) {
		// Another operation can temporarily hold an RGB carrier. Retain its
		// actual reason, but never offer it as a generic unlockable row.
		view.Category = "rgb"
	}
	return view
}

func (p *Manager) captureRGBLockState() (*RGB11State, RGBLockScope, []RGBLockView, error) {
	state, scope, locks, _, err := p.captureRGBViewState()
	return state, scope, locks, err
}

func (p *Manager) captureRGBViewState() (*RGB11State, RGBLockScope, []RGBLockView, bool, error) {
	var scope RGBLockScope
	releaseObservation := p.beginRGB11ReadObservation()
	defer releaseObservation()
	runtime, err := p.synchronizedRGB11Manager()
	if err != nil {
		return nil, scope, nil, false, err
	}
	p.mutex.RLock()
	account, err := runtime.fixedRGB11ScopeAccount()
	if err == nil {
		scope = RGBLockScope{Network: p.GetChain(), WalletID: account.WalletID, AccountIndex: account.AccountIndex}
	}
	p.mutex.RUnlock()
	if err != nil {
		return nil, scope, nil, false, err
	}
	if runtime.projectionStore == nil || runtime.Manager.utxoLockerL1 == nil {
		return nil, scope, nil, false, ErrRGB11Inconsistent
	}
	releaseReservations := runtime.beginRGB11ReservationRead()
	defer releaseReservations()
	reservations, err := runtime.loadRGB11Reservations()
	if err != nil {
		return nil, scope, nil, false, err
	}
	carrierLocks := runtime.Manager.utxoLockerL1.GetLockedUtxoList()
	// The detailed snapshot can fall back to an unpublished projection.
	// Prove that the same publication was present throughout this read.
	published, _ := runtime.publishedView()
	state, err := runtime.rgb11StateSnapshot(reservations, carrierLocks)
	if err != nil {
		return nil, scope, nil, false, err
	}

	damaged := make(map[string]bool)
	scopeState := runtime.rgb11ScopeState()
	for _, fault := range scopeState.ProofFaults {
		if errors.Is(fault.Cause, rgb11wallet.ErrInvalidProof) {
			damaged[fault.OutPoint] = true
		}
	}
	points := make(map[string]bool)
	history := make(map[string]bool)
	live := make(map[string]bool)
	pointIDs := make(map[string]map[string]bool)
	ownerIDs := make(map[string]map[string]bool)
	knownOwners := make(map[string]bool)
	assets := make(map[string][]AssetAmount)
	addID := func(index map[string]map[string]bool, key, id string) {
		if key == "" || id == "" {
			return
		}
		if index[key] == nil {
			index[key] = make(map[string]bool)
		}
		index[key][id] = true
	}
	for _, output := range state.Outputs {
		points[output.OutPointStr] = true
		for _, asset := range output.Assets {
			assets[output.OutPointStr] = append(assets[output.OutPointStr], rgbDisplayAmount(asset))
		}
	}
	for _, proof := range state.Proofs {
		points[proof.OutPoint] = true
		if proof.Status == "spending" || proof.Status == "inconsistent" {
			history[proof.OutPoint] = true
		} else {
			live[proof.OutPoint] = true
		}
	}
	transferIDs := make(map[string]bool)
	for _, transfer := range state.Transfers {
		if transfer.Direction == "send" {
			transferIDs[transfer.TransferID] = true
		}
		for _, point := range append(append([]string(nil), transfer.InputOutPoints...), transfer.OutputOutPoints...) {
			points[point] = true
			if transfer.Direction == "send" {
				addID(pointIDs, point, transfer.TransferID)
			}
		}
	}
	for _, reservation := range reservations {
		if reservation.LockOutpoint != "" {
			points[reservation.LockOutpoint] = true
		}
		if reservation.LockOwner != "" {
			knownOwners[reservation.LockOwner] = true
			if reservation.State != nil && transferIDs[reservation.State.TransferID] {
				addID(ownerIDs, reservation.LockOwner, reservation.State.TransferID)
			}
		}
	}

	rows := make([]RGBLockView, 0)
	appendLocks := func(chain string, locks map[string]*LockedUtxo) {
		for outpoint, lock := range locks {
			if lock == nil || DescribeUtxoLock(lock).Category != "rgb" {
				continue
			}
			row := RGBLockView{Outpoint: outpoint, Chain: chain, Scope: "unknown", Reason: lock.Reason, LockedTime: lock.LockedTime, TransferIDs: []string{}}
			if lock.Value > 0 {
				value := lock.Value
				row.Value = &value
			}
			for _, asset := range lock.Assets {
				row.Assets = append(row.Assets, rgbDisplayAmount(asset))
			}
			// The L1 records above establish associations, not a claim of
			// ownership. L2 withdrawal locks lack that evidence and stay unknown.
			if chain == "btc" && (points[outpoint] || knownOwners[lock.ReservationID] || damaged[outpoint]) {
				row.Scope = "current"
				row.Damaged = damaged[outpoint]
				row.VerificationPending = scopeState.ReservationConflicts[outpoint] ||
					history[outpoint] && !live[outpoint] && isRGB11ExactCarrierMarker(lock)
				if len(assets[outpoint]) > 0 {
					row.Assets = append([]AssetAmount(nil), assets[outpoint]...)
				}
				if row.VerificationPending {
					row.Assets, row.Value = nil, nil
				}
				ids := make(map[string]bool)
				for id := range pointIDs[outpoint] {
					ids[id] = true
				}
				for id := range ownerIDs[lock.ReservationID] {
					ids[id] = true
				}
				for id := range ids {
					row.TransferIDs = append(row.TransferIDs, id)
				}
				sort.Strings(row.TransferIDs)
			}
			rows = append(rows, row)
		}
	}
	visible, err := runtime.Manager.utxoLockerL1.lockedUtxoView(true, true)
	if err != nil {
		return nil, scope, nil, false, err
	}
	appendLocks("btc", visible)
	if runtime.Manager.utxoLockerL2 != nil {
		visible, err := runtime.Manager.utxoLockerL2.lockedUtxoView(true, true)
		if err != nil {
			return nil, scope, nil, false, err
		}
		appendLocks("satsnet", visible)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Chain != rows[j].Chain {
			return rows[i].Chain < rows[j].Chain
		}
		return rows[i].Outpoint < rows[j].Outpoint
	})
	key := rgb11StorageScope(scope.WalletID, scope.AccountIndex)
	complete := runtime.rgbAssetListComplete(key, state, published, rows)
	return state, scope, rows, complete, nil
}

func (p *rgb11Manager) rgbAssetListComplete(key string, state *RGB11State, published *l1AssetView, locks []RGBLockView) bool {
	if published == nil || published.index == nil || len(published.faults) != 0 ||
		!state.Initialized || state.ConsistencyStatus != "ok" || state.SyncStatus != "idle" {
		return false
	}
	registry := p.scopeStates
	registry.mu.RLock()
	current := !registry.stopping && registry.assetViews[key] == published
	health := registry.states[key]
	registry.mu.RUnlock()
	if !current || health.coldStartup != 0 || health.coldAligned != nil || health.ColdCarrierCheck != "" ||
		(health.ReconciliationState != "" && health.ReconciliationState != "idle") ||
		len(health.ProofFaults) != 0 || len(health.ReservationConflicts) != 0 {
		return false
	}
	for _, lock := range locks {
		if lock.Scope == "current" && (lock.VerificationPending || lock.Damaged) {
			return false
		}
	}
	return true
}
