package wallet

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgb11StartupReservations struct {
	pending   []*rgb11wallet.PendingTransfer
	frozen    map[string]bool
	disputed  map[string]bool
	conflicts map[string]*RGB11TransferReservation
	releaseOn map[string]map[string]bool
}

func (s *rgb11StartupReservations) allowRelease(owner, point string) {
	if s.releaseOn[owner] == nil {
		s.releaseOn[owner] = make(map[string]bool)
	}
	s.releaseOn[owner][point] = true
}

// Identify the RGB inputs after verifying the saved witness and its PSBT commitments.
func rgb11SignedCarrierInputs(pending *rgb11wallet.PendingTransfer) (map[string]bool, error) {
	if err := checkRGB11PendingTxInputs(pending, true); err != nil {
		return nil, err
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(pending.SignedPSBT), false)
	if err != nil || packet == nil || packet.UnsignedTx == nil {
		return nil, ErrRGB11Inconsistent
	}
	tx, err := decodeRGB11BroadcastTx(pending.SignedTx)
	if err != nil || !tx.HasWitness() || !sameRGB11UnsignedTx(packet.UnsignedTx, tx) {
		return nil, ErrRGB11Inconsistent
	}
	bindings, err := readRGB11SpendBindings(packet)
	if err != nil {
		return nil, err
	}
	carriers := make(map[string]bool)
	prev := txscript.NewMultiPrevOutFetcher(nil)
	for i, item := range bindings {
		prev.AddPrevOut(packet.UnsignedTx.TxIn[i].PreviousOutPoint, item.prev)
		if len(item.opouts) != 0 {
			carriers[item.point] = true
		}
	}
	if err := VerifySignedTx(tx, prev); err != nil {
		return nil, fmt.Errorf("%w: contradictory reservation does not retain a valid signed witness: %v", ErrRGB11Inconsistent, err)
	}
	return carriers, nil
}

// Trigger the shared arbiter from either representation. Potential terminal
// rows with an owner token need the arbiter to distinguish compact history
// from an exact lease which would otherwise be released.
func rgb11MayHaveReserveDispute(pendings []*rgb11wallet.PendingTransfer,
	common []*RGB11TransferReservation, heldOwners ...map[string]bool) (bool, error) {
	hasLease := func(owner string) bool {
		return owner != "" && (len(heldOwners) == 0 || heldOwners[0][owner])
	}
	byID := make(map[string]*RGB11TransferReservation)
	for _, row := range common {
		if id, send := strings.CutPrefix(row.Identity, "send:"); send {
			if id == "" || byID[id] != nil {
				return false, ErrRGB11Inconsistent
			}
			byID[id] = row
		}
	}
	for _, pending := range pendings {
		id := pending.State.TransferID
		row := byID[id]
		delete(byID, id)
		if row == nil || row.State == nil {
			if rgb11TransferHasExpectedSpend(&pending.State) || hasLease(pending.ReservationID) ||
				row != nil && hasLease(row.LockOwner) {
				return true, nil
			}
			continue
		}
		if !rgb11TransferHasExpectedSpend(&pending.State) && !rgb11TransferHasExpectedSpend(row.State) &&
			!hasLease(pending.ReservationID) && !hasLease(row.LockOwner) {
			continue
		}
		same, _, err := rgb11wallet.CompareReservationState(&pending.State, row.State)
		if err != nil || !same || pending.ReservationID != row.LockOwner {
			return true, err
		}
	}
	for _, row := range byID {
		if rgb11TransferHasExpectedSpend(row.State) || hasLease(row.LockOwner) {
			return true, nil
		}
	}
	return false, nil
}

// Compare both locally stored representations before classifying a send as
// active or terminal. A common row on its own is not an unlock authorization.
func (p *rgb11Manager) rgb11StartupSendReservations(records []rgb11wallet.SnapshotRecord,
	locked map[string]*LockedUtxo, proofs map[string]struct{}) (*rgb11StartupReservations, error) {
	pendings, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	common, err := p.loadRGB11Reservations()
	if err != nil {
		return nil, err
	}
	return p.rgb11PlanSendReservations(pendings, common, locked, proofs)
}

func (p *rgb11Manager) rgb11PlanSendReservations(pendings []*rgb11wallet.PendingTransfer, common []*RGB11TransferReservation,
	locked map[string]*LockedUtxo, proofs map[string]struct{}) (*rgb11StartupReservations, error) {
	rows := make(map[string][]string)
	for point, lock := range locked {
		if lock != nil && lock.ReservationID != "" {
			rows[lock.ReservationID] = append(rows[lock.ReservationID], point)
		}
	}
	sends := make(map[string]*RGB11TransferReservation)
	for _, reservation := range common {
		id, send := strings.CutPrefix(reservation.Identity, "send:")
		if !send {
			continue
		}
		if id == "" || sends[id] != nil {
			return nil, ErrRGB11Inconsistent
		}
		sends[id] = reservation
	}
	plan := &rgb11StartupReservations{
		frozen: make(map[string]bool), disputed: make(map[string]bool), releaseOn: make(map[string]map[string]bool),
		conflicts: make(map[string]*RGB11TransferReservation),
	}
	for _, pending := range pendings {
		state := &pending.State
		resv := sends[state.TransferID]
		delete(sends, state.TransferID)
		var authoritative *rgb11wallet.TransferState
		var owner string
		if resv != nil {
			authoritative, owner = resv.State, resv.LockOwner
		}
		if !rgb11TransferHasExpectedSpend(state) && !rgb11TransferHasExpectedSpend(authoritative) &&
			len(rows[pending.ReservationID]) == 0 && len(rows[owner]) == 0 {
			continue // compact terminal history without leases has nothing to repair
		}
		if authoritative == nil || state.Direction != "send" || authoritative.Direction != "send" ||
			(pending.ReservationID != owner && (pending.ReservationID != "" || len(rows[owner]) != 0)) {
			return nil, fmt.Errorf("%w: incomplete send reservation ownership for %s", ErrRGB11Inconsistent, state.TransferID)
		}
		same, phaseOnly, err := rgb11wallet.CompareReservationState(state, authoritative)
		if err != nil {
			return nil, err
		}
		if !same {
			// A realized witness and exact live scoped protection let us
			// quarantine the affected points without trusting either phase.
			if !phaseOnly || owner == "" || len(rows[owner]) == 0 || !rgb11PendingHasWitness(pending) {
				return nil, fmt.Errorf("%w: contradictory send reservation for %s", ErrRGB11Inconsistent, state.TransferID)
			}
			bound := *pending
			if !rgb11TransferHasExpectedSpend(&bound.State) {
				bound.State = *authoritative // solely to validate immutable facts below
			}
			bindings, err := rgb11SignedCarrierInputs(&bound)
			if err != nil {
				return nil, err
			}
			changes := rgb11PendingChangeOutpoints(pending)
			for _, change := range changes {
				if !slices.Contains(bound.State.OutputOutPoints, change) {
					return nil, ErrRGB11Inconsistent
				}
			}
			carrier := false
			for _, point := range bound.State.InputOutPoints {
				row := locked[point]
				spent, _ := p.Manager.utxoLockerL1.l1InputState(point)
				if !spent && (row == nil || row.ReservationID != owner) {
					return nil, fmt.Errorf("%w: contradictory reservation cannot protect signed input %s", ErrUtxoReservationOwner, point)
				}
				if _, scoped := proofs[point]; scoped && bindings[point] && (spent || isRGB11ExactCarrierMarker(row)) {
					carrier = true
				}
			}
			for _, point := range rows[owner] {
				if !slices.Contains(bound.State.InputOutPoints, point) && !slices.Contains(changes, point) {
					return nil, fmt.Errorf("%w: contradictory reservation has an unrelated lock %s", ErrUtxoReservationOwner, point)
				}
				plan.disputed[point] = true
			}
			if !carrier {
				return nil, fmt.Errorf("%w: contradictory reservation has no proven local carrier", ErrRGB11Inconsistent)
			}
			plan.frozen[owner] = true
			plan.conflicts[state.TransferID] = resv
			plan.pending = append(plan.pending, &bound)
			continue
		}
		if owner == "" || pending.ReservationID == "" {
			continue // an ownerless history cannot release an old owner token
		}
		for _, point := range state.InputOutPoints {
			plan.allowRelease(owner, point)
		}
		for _, point := range rgb11PendingChangeOutpoints(pending) {
			plan.allowRelease(owner, point)
		}
		if rgb11TransferHasExpectedSpend(state) {
			plan.pending = append(plan.pending, pending)
		}
	}
	for id, resv := range sends {
		if rgb11TransferHasExpectedSpend(resv.State) || len(rows[resv.LockOwner]) != 0 {
			return nil, fmt.Errorf("%w: common send reservation %s has no private journal", ErrRGB11Inconsistent, id)
		}
	}
	return plan, nil
}

func (p *rgb11Manager) requireRGB11DurableDispatch(pending *rgb11wallet.PendingTransfer) error {
	release := p.beginRGB11ReservationRead()
	defer release()
	return p.checkRGB11DurableDispatch(pending)
}

func (p *rgb11Manager) checkRGB11DurableDispatch(pending *rgb11wallet.PendingTransfer) error {
	return p.checkRGB11Dispatch(pending, nil)
}

type rgb11DirectDispatch struct {
	expected []*rgb11wallet.PendingTransfer
	current  []*rgb11wallet.PendingTransfer
	complete bool
}

// The read gate covers the exact private and common rows for every recipient.
// Direct also uses this observation as its post-sign state for completion.
func (p *rgb11Manager) checkRGB11Dispatch(pending *rgb11wallet.PendingTransfer, direct *rgb11DirectDispatch) error {
	ids := pending.State.BatchTransferIDs
	if len(ids) == 0 {
		ids = []string{pending.State.TransferID}
	}
	if !slices.Contains(ids, pending.State.TransferID) {
		return ErrRGB11Inconsistent
	}
	if direct != nil {
		if err := p.checkRGB11OperationSource(); err != nil {
			return err
		}
		if len(direct.expected) != len(ids) {
			return ErrRGB11Inconsistent
		}
		direct.current = make([]*rgb11wallet.PendingTransfer, len(ids))
		direct.complete = true
	}
	keepsLocks := true
	seen := make(map[string]bool, len(ids))
	scope := p.rgb11ScopeKey()
	for i, id := range ids {
		if id == "" || seen[id] {
			return ErrRGB11Inconsistent
		}
		seen[id] = true
		private, err := p.projectionStore.ReadPendingTransferRecord(id)
		if err != nil {
			return fmt.Errorf("%w: pending RGB witness: %w", ErrRGB11ConflictNeedsReview, err)
		}
		identity := "send:" + id
		keyID := rgb11TransferResvID(scope, identity)
		raw, err := p.Manager.db.Read([]byte(GetResvKey(RESV_TYPE_RGB11, keyID)))
		if err != nil {
			return fmt.Errorf("%w: common RGB witness: %w", ErrRGB11ConflictNeedsReview, err)
		}
		var common RGB11TransferReservation
		if err := DecodeFromBytes(raw, &common); err != nil {
			return fmt.Errorf("%w: common RGB witness: %w", ErrRGB11ConflictNeedsReview, err)
		}
		if common.Id != keyID || common.Scope != scope || common.Identity != identity ||
			rgb11StorageScope(common.WalletId.Id, common.WalletId.SubAccountId) != scope ||
			common.LockOwner != pending.ReservationID || private.ReservationID != pending.ReservationID ||
			private.State.Direction != "send" || private.State.WitnessTxID != pending.State.WitnessTxID ||
			!slices.Equal(private.State.BatchTransferIDs, pending.State.BatchTransferIDs) ||
			!bytes.Equal(private.SignedPSBT, pending.SignedPSBT) || !bytes.Equal(private.SignedTx, pending.SignedTx) {
			return ErrRGB11ConflictNeedsReview
		}
		same, _, err := rgb11wallet.CompareReservationState(&private.State, common.State)
		if err != nil || !same {
			return ErrRGB11ConflictNeedsReview
		}
		locked := rgb11TransferKeepsInputsLocked(&private.State)
		if direct == nil {
			if !locked {
				return ErrRGB11ConflictNeedsReview
			}
			continue
		}
		expected := direct.expected[i]
		if !sameRGB11BroadcastIntent(expected, private) {
			return ErrRGB11ConflictNeedsReview
		}
		complete := rgb11BroadcastCompleteStatus(private.State.Status)
		if !complete && (private.State.Status != rgb11StatusBroadcastAttempted || !rgbDeliveryReady(private)) {
			return ErrRGB11ConflictNeedsReview
		}
		// The references and seals still match the material read before signing.
		private.PreservedChanges = expected.PreservedChanges
		direct.current[i] = private
		direct.complete = direct.complete && complete
		keepsLocks = keepsLocks && locked
	}
	if direct != nil && !direct.complete && !keepsLocks {
		return ErrRGB11ConflictNeedsReview
	}
	return nil
}
