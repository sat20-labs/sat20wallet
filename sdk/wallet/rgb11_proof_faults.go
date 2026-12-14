package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/txscript"
	indexer "github.com/sat20-labs/indexer/common"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// A committed reconciliation may report exact, already quarantined proof
// damage without failing unrelated receives or background reconciliation.
type rgb11IsolatedProofDamage struct {
	error
	requests map[string]bool
}

func (e *rgb11IsolatedProofDamage) Unwrap() error { return e.error }

// Only the spent, unconfirmed carrier with no validated RGB consumer has
// this cause. Retain the actual spender identity, not just its error message.
type rgb11MempoolSpend struct{ point, spender string }

func (e *rgb11MempoolSpend) Error() string {
	return fmt.Sprintf("RGB11 allocation %s has an unvalidated mempool spender", e.point)
}

func rgb11BackupFaults(faults []rgb11wallet.ProofFault) error {
	causes := []error{ErrRGB11Inconsistent}
	for _, fault := range faults {
		causes = append(causes, fault)
	}
	return fmt.Errorf("complete RGB11 backup pending: %w", errors.Join(causes...))
}

// A selected import compares complete normalized records and its exact
// diagnostic generation. Lock images are private to this apply/rollback:
// the original fault carriers plus just the rows this apply actually changed.
type rgb11ImportState struct {
	snapshot *RGB11WalletSnapshot
	faults   []rgb11wallet.ProofFault
	locks    map[string]*LockedUtxo
	// These exact receipts were observed during the selected apply; the
	// blockchain archive is independent from projection compensation.
	spliceReanchors map[string]rgbSpliceReanchor
}

type rgb11ImportSwap struct {
	from, to *rgb11ImportState
	undo     bool
}

func (s *rgb11ImportState) matches(faults []rgb11wallet.ProofFault) bool {
	return slices.EqualFunc(s.faults, faults, func(old, live rgb11wallet.ProofFault) bool {
		cause, ok := old.Cause.(*rgb11MempoolSpend)
		return ok && cause != nil && live.Cause == cause &&
			live.OutPoint == old.OutPoint && live.AssetName == old.AssetName
	})
}

func (p *rgb11Manager) readRGB11SelectedBase(walletID string) (*rgb11ImportState, error) {
	if p == nil || p.engineStore == nil || p.projectionStore == nil ||
		p.scopeAccount().Wallet == nil || walletID == "" {
		return nil, ErrRGB11Inconsistent
	}
	release := p.beginRGB11ReservationRead()
	defer release()
	snapshot, _, err := p.exportRGB11WalletSnapshotLocked(walletID)
	if err != nil {
		return nil, err
	}
	// Per-store export already validates both stores; also require all
	// cross-store references. Selected merge checks the full recovery closure.
	if err := rgb11wallet.ValidateWalletSnapshot(snapshot); err != nil {
		return nil, err
	}
	state := &rgb11ImportState{snapshot: snapshot, faults: slices.Clone(p.rgb11ScopeState().ProofFaults)}
	if len(state.faults) == 0 {
		return state, nil
	}
	state.locks = make(map[string]*LockedUtxo, len(state.faults))
	for _, f := range state.faults {
		cause, ok := f.Cause.(*rgb11MempoolSpend)
		if !ok || cause == nil || cause.point != f.OutPoint || cause.spender == "" {
			return nil, rgb11BackupFaults(state.faults)
		}
		state.locks[f.OutPoint] = nil
	}
	if err := p.Manager.utxoLockerL1.readRGB11FaultLocks(state.locks); err != nil {
		return nil, err
	}
	return state, nil
}

// Corrupt proof bytes remain in the database. This diagnostic cache retains
// localized validation failures while allowing unrelated valid carriers to work.
func (p *rgb11Manager) noteRGB11ProofFaults(view *rgb11wallet.LocalProjection) {
	if view == nil || len(view.Faults) == 0 {
		return
	}
	changed := false
	p.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) {
		changed = state.addProofFaults(view.Faults)
	})
	if changed {
		p.accountManagementOwner().queueLocalL1AssetUpdate()
	}
}

// Published scope state is immutable. Copy only when a new fault is found.
func (state *rgb11ScopeBackupState) addProofFaults(extra []rgb11wallet.ProofFault) bool {
	if len(extra) == 0 {
		return false
	}
	known := make(map[string]bool, len(state.ProofFaults))
	for _, fault := range state.ProofFaults {
		known[fault.OutPoint] = true
	}
	faults := state.ProofFaults[:len(state.ProofFaults):len(state.ProofFaults)]
	for _, fault := range extra {
		if !known[fault.OutPoint] {
			faults = append(faults, fault)
			known[fault.OutPoint] = true
		}
	}
	changed := len(faults) != len(state.ProofFaults)
	state.ProofFaults = faults
	return changed
}

// Historical projection rows are still needed to validate recovery, but not
// to recreate holdings or an active RGB lock. A previously validated spending
// row with no active reservation was already excluded from holdings; freezing
// it must not change that. The durable block-monitor spend is authoritative
// even if the old projection bytes are unreadable or an old indexer disagrees.
func (p *rgb11Manager) retiredRGB11ProjectionPoints(view *rgb11wallet.LocalProjection, active map[string]bool) map[string]bool {
	retired := make(map[string]bool)
	for point := range view.SpendingOutputs {
		if !active[point] {
			retired[point] = true
		}
	}
	locker := p.Manager.utxoLockerL1
	if locker != nil {
		locker.mutex.RLock()
		for point := range view.Outputs {
			if locker.confirmedCarrierSpends[point] != 0 {
				retired[point] = true
			}
		}
		for point := range view.DamagedCarriers {
			if locker.confirmedCarrierSpends[point] != 0 {
				retired[point] = true
			}
		}
		locker.mutex.RUnlock()
	}
	return retired
}

// No amount or script is recoverable from a malformed output body. The
// same-scope proof may quarantine it only with locally authenticated custody
// and a durable physical carrier/spend record, not an ordinary fee lease.
func (p *rgb11Manager) protectedRGB11DamagedOutputs(view *rgb11wallet.LocalProjection) (map[string]*LockedUtxo, error) {
	if view == nil || len(view.DamagedCarriers) == 0 {
		return nil, nil
	}
	if p.Manager.utxoLockerL1 == nil || p.scopeAccount().Wallet == nil {
		return nil, ErrRGB11Inconsistent
	}
	for point, binding := range view.DamagedCarriers {
		if !p.ownsRGB11DamagedCarrier(binding) {
			return nil, fmt.Errorf("%w: damaged RGB11 output %s is not bound to this account", ErrRGB11Inconsistent, point)
		}
	}
	locker := p.Manager.utxoLockerL1
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	rows := make(map[string]*LockedUtxo, len(view.DamagedCarriers))
	for point := range view.DamagedCarriers {
		if locker.confirmedCarrierSpends[point] != 0 {
			continue // spent history needs no revived active marker
		}
		row, err := locker.readRGB11LockRow(point)
		if err != nil {
			return nil, err
		}
		if !isRGB11ExactCarrierMarker(row) {
			return nil, fmt.Errorf("%w: damaged RGB11 output %s has no durable carrier lock", ErrRGB11Inconsistent, point)
		}
		rows[point] = row
	}
	return rows, nil
}

func (p *rgb11Manager) ownsRGB11DamagedCarrier(binding *rgb11wallet.CarrierBinding) bool {
	if binding == nil || binding.LogicalAddress != p.scopeAccount().Wallet.GetAddress() {
		return false
	}
	if !txscript.IsPayToWitnessScriptHash(binding.ActualPkScript) {
		// For a non-P2WSH script ownsRGB11Carrier does not enter channel
		// registries or reenter the Manager catalog lock used by Unlock.
		return p.ownsRGB11Carrier(binding, nil)
	}
	if binding.DerivationIndex != p.scopeAccount().Wallet.GetSubAccount() || binding.CommitmentMethod == "tapret1st" {
		return false
	}
	channel, err := AddrFromPkScript(binding.ActualPkScript)
	if err != nil {
		return false
	}
	// Validate against configured signer/public owner registration without
	// taking GetAllChannels' Manager lock during cold unlock.
	owner := p.accountManagementOwner()
	if _, _, err = owner.channelOwnerWitness(p.scopeAccount().Wallet, channel); err == nil {
		return true
	}
	// A persisted private channel can use a non-current peer after local
	// reconfiguration. Read exactly that record, never scan or take Manager
	// locks underneath startup. The account must still be one of the actual
	// keys in the saved address and redeem script.
	stored, err := LoadChannelInDB(owner.db, channel)
	if err != nil || stored.LocalWalletId != p.scopeAccount().Wallet.GetId() ||
		stored.LocalChanCfg.WalletId != p.scopeAccount().Wallet.GetSubAccount() ||
		stored.LocalChanCfg.PaymentKey == nil || stored.RemoteChanCfg.PaymentKey == nil ||
		!stored.LocalChanCfg.PaymentKey.IsEqual(p.scopeAccount().Wallet.GetPaymentPubKey()) {
		return false
	}
	redeem, script, err := GetP2WSHscript(stored.LocalChanCfg.PaymentKey.SerializeCompressed(),
		stored.RemoteChanCfg.PaymentKey.SerializeCompressed())
	return err == nil && bytes.Equal(redeem, stored.RedeemScript) && bytes.Equal(script, binding.ActualPkScript)
}

// The normal exact lookup retains contract-object precedence. If one local
// receipt is damaged, query the same classified healthy snapshot; never turn
// an unreadable/unknown store into an absent asset.
func (p *rgb11Manager) findLocalRGB11Contract(name indexer.AssetName) (string, []byte, error) {
	id, raw, err := p.projectionStore.FindValidatedContractByAssetName(name)
	if err == nil || errors.Is(err, indexer.ErrKeyNotFound) {
		return id, raw, err
	}
	_, view, viewErr := p.localRGB11LockProjection()
	if viewErr != nil || len(view.DamagedCarriers) == 0 {
		return "", nil, err
	}
	refs, viewErr := rgb11wallet.TickerRefsFromProjectionSnapshot(view.Records)
	if viewErr != nil {
		return "", nil, viewErr
	}
	for _, ref := range refs {
		if ref.AssetName == name.String() {
			raw, _, err := rgb11wallet.ContractObjectForTickerRef(view.Records, ref)
			return ref.ContractID, raw, err
		}
	}
	return "", nil, err
}
