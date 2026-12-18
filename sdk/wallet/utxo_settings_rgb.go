package wallet

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/rgb11/seals"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type settingsRGBDetach struct {
	output   *TxOutput
	changes  []*rgb11wallet.PendingTransfer
	identity [32]byte
}

// The caller has verified the generic lock guards and copied the row under the Locker's lock.
func checkSettingsRGBRelease(chain string, row *LockedUtxo, scopeMatches, independent bool) (bool, error) {
	if chain != "btc" || !rgb11CarrierLockReason(row.Reason) {
		return false, nil
	}
	if independent || row.ManualL1Scope != "" || row.ModuleActionID != "" ||
		(row.ModuleScope != "" && !scopeMatches) || len(row.RGB11AddedAssignments) != 0 {
		return false, ErrUtxoLockOwner
	}
	return true, nil
}

// Caller holds the reservation gate.
func (p *Manager) settingsRGBProjection(intent *settingsUTXOReleaseIntent) (*settingsRGBDetach, error) {
	point := intent.view.Outpoint
	manager, err := p.synchronizedRGB11Manager()
	if err != nil {
		return nil, err
	}
	if manager.rgb11ScopeKey() != rgb11StorageScope(intent.walletID, intent.view.AccountIndex) {
		return nil, ErrRGB11OperationScopeChanged
	}
	records, err := manager.projectionStore.ReadLocalRecords()
	if err != nil {
		return nil, err
	}
	state := manager.rgb11ScopeState()
	local, err := rgb11wallet.SplitLocalProjection(records, state.ProofFaults...)
	if err != nil {
		return nil, err
	}
	output := local.Outputs[point]
	if output == nil || local.Points[point] || state.ReservationConflicts[point] || len(output.Assets) == 0 ||
		!txscript.IsPayToTaproot(output.OutValue.PkScript) {
		return nil, ErrUtxoLockOwner
	}
	proofs := local.Proofs
	matched := 0
	required := make(map[string]*rgb11wallet.AllocationProof)
	for _, proof := range proofs {
		if proof.OutPoint != point {
			continue
		}
		binding := proof.CarrierBinding
		if binding == nil || !rgb11ProofIsAvailable(proof, nil) {
			return nil, ErrUtxoLockOwner
		}
		if binding.CommitmentMethod == "tapret1st" {
			return nil, fmt.Errorf("Tapret RGB outputs cannot be released: %w", ErrUtxoLockOwner)
		}
		if _, owned := manager.rgb11StandardSpliceKey(proof, output); !owned {
			return nil, ErrUtxoLockOwner
		}
		if binding.CommitmentMethod != "genesis" {
			seal := string(proof.SealDisclosure)
			if proof.WitnessTxID == "" || required[seal] != nil {
				return nil, ErrUtxoLockOwner
			}
			required[seal] = proof
		}
		matched++
	}
	if matched != len(output.Assets) {
		return nil, ErrUtxoLockOwner
	}
	changes, err := settingsRGBChanges(records, point, required)
	if err != nil {
		return nil, err
	}
	reservations, err := rgb11wallet.ReceiveReservationsFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	for _, reservation := range reservations {
		if reservation.OutPoint == point {
			return nil, ErrUtxoLockOwner
		}
	}
	journalKeys := make(map[string]bool, len(changes))
	for _, pending := range changes {
		journalKeys["pending-"+pending.State.TransferID] = true
	}
	selected := make([]rgb11wallet.SnapshotRecord, 0, matched+1+len(journalKeys))
	for _, record := range local.Records {
		if record.Key == "output-"+point || strings.HasPrefix(record.Key, "proof-"+point+"-") || journalKeys[record.Key] {
			selected = append(selected, record)
		}
	}
	if len(selected) != matched+1+len(journalKeys) {
		return nil, ErrUtxoLockOwner
	}
	// Bind the confirmation to the exact reviewed allocations, including
	// carrier markers that predate the protection IDs in the Locker row.
	raw, err := EncodeToBytes(selected)
	if err != nil {
		return nil, err
	}
	return &settingsRGBDetach{output: output, changes: changes, identity: sha256.Sum256(raw)}, nil
}

// Accepted receive history stays intact. Only private seals for settled
// sender change can recreate a detached projection or lock.
func settingsRGBChanges(records []rgb11wallet.SnapshotRecord, point string,
	required map[string]*rgb11wallet.AllocationProof) ([]*rgb11wallet.PendingTransfer, error) {
	outpoint, err := wire.NewOutPointFromString(point)
	if err != nil {
		return nil, err
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	obligations := make(map[string]bool)
	for _, record := range records {
		if strings.HasPrefix(record.Key, "prepared-receive-") || strings.HasPrefix(record.Key, "receive-reservation-") {
			obligations[record.Key] = true
		}
	}
	sources := make(map[string]bool)
	found := make(map[string]bool)
	for _, state := range transfers {
		if slices.Contains(state.InputOutPoints, point) {
			return nil, ErrUtxoLockOwner
		}
		if !slices.Contains(state.OutputOutPoints, point) {
			continue
		}
		if state.Status != "settled" {
			return nil, ErrUtxoLockOwner
		}
		switch state.Direction {
		case "receive":
			if state.ReceiveRequestID == "" || !canonicalSettlementTxID(state.WitnessTxID) ||
				obligations["prepared-receive-"+state.TransferID] ||
				obligations["receive-reservation-"+state.ReceiveRequestID] {
				return nil, ErrUtxoLockOwner
			}
			for seal, proof := range required {
				if proof.AssetName == state.Asset.Name && proof.ConsignmentHash == state.ConsignmentHash {
					found[seal] = true
				}
			}
		case "send":
			if state.WitnessTxID != outpoint.Hash.String() {
				return nil, ErrUtxoLockOwner
			}
			sources[state.TransferID] = true
		default:
			return nil, ErrUtxoLockOwner
		}
	}
	pendings, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	var changes []*rgb11wallet.PendingTransfer
	for _, pending := range pendings {
		state := &pending.State
		if slices.Contains(state.InputOutPoints, point) ||
			(state.Status != "settled" && slices.Contains(state.OutputOutPoints, point)) {
			return nil, ErrUtxoLockOwner
		}
		if !slices.Contains(rgb11PendingChangeOutpoints(pending), point) {
			continue
		}
		if !sources[state.TransferID] || state.Direction != "send" || state.Status != "settled" ||
			pending.ChannelSend != nil || !slices.Contains(state.OutputOutPoints, point) ||
			checkRGB11PendingTxInputs(pending, true) != nil || !rgb11PendingHasWitness(pending) {
			return nil, ErrUtxoLockOwner
		}
		for _, change := range pending.LocalChanges() {
			for _, seal := range change.Seals {
				if seal.Vout != outpoint.Index {
					continue
				}
				raw, err := seal.StrictBytes()
				proof := required[string(raw)]
				if err != nil || proof == nil || proof.ConsignmentHash != change.ObjectHash {
					return nil, ErrUtxoLockOwner
				}
				found[string(raw)] = true
			}
		}
		remove := func(seal seals.GraphBlindSeal) bool { return seal.Vout == outpoint.Index }
		pending.ChangeSeals = slices.DeleteFunc(pending.ChangeSeals, remove)
		for i := range pending.PreservedChanges {
			pending.PreservedChanges[i].Seals = slices.DeleteFunc(pending.PreservedChanges[i].Seals, remove)
		}
		pending.PreservedChanges = slices.DeleteFunc(pending.PreservedChanges,
			func(change rgb11wallet.LocalChange) bool { return len(change.Seals) == 0 })
		changes = append(changes, pending)
	}
	if len(found) != len(required) {
		return nil, fmt.Errorf("RGB carrier has no exact settled local record: %w", ErrUtxoLockOwner)
	}
	return changes, nil
}

func (p *Manager) commitSettingsRGBRelease(intent *settingsUTXOReleaseIntent, locker *UtxoLocker) error {
	p.rgbReservationMu.Lock()
	defer p.rgbReservationMu.Unlock()
	detach, err := p.settingsRGBProjection(intent)
	if err != nil {
		return err
	}
	if detach.identity != intent.projection {
		return ErrUtxoLockOwner
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.wallet == nil || p.wallet.GetId() != intent.walletID || p.localAccountScopeForWallet(p.wallet).ID() != intent.scope ||
		p.rgbManager.rgb11ScopeKey() != rgb11StorageScope(intent.walletID, intent.view.AccountIndex) {
		return ErrRGB11OperationScopeChanged
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := p.stageAccountChange(batch, rgb11AccountManagedProviderID, intent.scope); err != nil {
		return err
	}
	locker.mutex.Lock()
	var finish func(bool)
	committed := false
	defer func() {
		if finish == nil {
			locker.mutex.Unlock()
		} else {
			finish(committed)
		}
	}()
	if err := locker.reload(); err != nil {
		return err
	}
	point := intent.view.Outpoint
	row := locker.lockmap[point]
	if locker.refreshTime != intent.revision || settingsUTXORowIdentity(row, false) != intent.rowIdentity ||
		locker.rgbSpendPins[point] != "" || locker.protectedInputActive(point) ||
		locker.channelCarriers[point].protocol != "" || locker.confirmedL1InputSpent(point) ||
		locker.settingsOverrideReadFailed || locker.isSettingsOverrideEffective(point, row) {
		return ErrUtxoLockOwner
	}
	if err := p.rgbManager.projectionStore.StageDeleteCarrierProjection(batch, detach.output, detach.changes); err != nil {
		return err
	}
	if err := batch.Delete([]byte(locker.settingsOverridePrefix() + point)); err != nil {
		return err
	}
	finish, err = locker.stageRGB11LockRows(batch, nil, []string{point})
	if err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	committed = true
	delete(locker.settingsOverrides, point)
	p.rgbManager.invalidateL1AssetView()
	return nil
}
