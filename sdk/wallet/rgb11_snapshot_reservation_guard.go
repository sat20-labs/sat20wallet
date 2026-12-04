package wallet

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Disagreement is private local evidence, not a new persistent record. A
// normal snapshot may change other operations, never reconcile the disputed
// pair just by re-encoding the private phase as a common reservation.
type rgb11SnapshotReservationGuard struct {
	projection    map[string][]byte // original private DB rows, by relative key
	common        map[int64][]byte  // only protected common rows
	baseline      map[int64][]byte  // all observed common sends
	privateBefore []rgb11wallet.SnapshotRecord
	checkPrivate  bool
	locks         map[string]*LockedUtxo
	owners        map[string]bool
}

// Capture the current private and common journals under the same local gate.
// The candidate's private snapshot predates its network verification and
// cannot be compared directly with a newer common reservation.
func (p *rgb11Manager) readRGB11SnapshotGuard(expected, next *RGB11WalletSnapshot) ([]*RGB11TransferReservation, *rgb11SnapshotReservationGuard, error) {
	release := p.beginRGB11ReservationRead()
	defer release()
	baseline := make(map[int64][]byte)
	common, err := p.readRGB11Reservations(baseline)
	if err != nil {
		return nil, nil, err
	}
	guard, err := p.captureRGB11SnapshotGuard(expected, next, common, baseline)
	return common, guard, err
}

func compareRGB11ExpectedPendingRows(expected, current []rgb11wallet.SnapshotRecord) error {
	private := make(map[string]rgb11wallet.SnapshotRecord, len(current))
	for _, row := range current {
		private[row.Key] = row
	}
	for _, row := range expected {
		if !strings.HasPrefix(row.Key, "pending-") {
			continue
		}
		actual, ok := private[row.Key]
		if !ok {
			return errRGB11StaleLocal
		}
		delete(private, row.Key)
		if bytes.Equal(actual.Value, row.Value) {
			continue
		}
		// Exported recovery snapshots may move redundant inline consignments
		// to content-addressed objects. This comparison preserves every
		// business field, including delivery and confirmation state.
		same, err := rgb11wallet.SamePendingSnapshotRecord(row, actual)
		if err != nil {
			return err
		}
		if !same {
			return errRGB11StaleLocal
		}
	}
	if len(private) != 0 {
		return errRGB11StaleLocal
	}
	return nil
}

func (p *rgb11Manager) captureRGB11SnapshotGuard(expected, next *RGB11WalletSnapshot,
	common []*RGB11TransferReservation, baseline map[int64][]byte) (*rgb11SnapshotReservationGuard, error) {
	var records, private []rgb11wallet.SnapshotRecord
	var err error
	if expected != nil {
		records = expected.ProjectionRecords
	} else {
		private, err = p.projectionStore.ReadLocalPendingRecords()
		if err != nil {
			return nil, err
		}
		records = private
	}
	pendings, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	guard := &rgb11SnapshotReservationGuard{baseline: baseline}
	if expected == nil {
		guard.privateBefore, guard.checkPrivate = private, true
	}
	// Also track absence for candidate send IDs. A new unrelated common
	// row cannot be overwritten by this batch, but any row we are about
	// to create or replace must match its observed preimage.
	for _, set := range [][]rgb11wallet.SnapshotRecord{records, next.ProjectionRecords} {
		sends, err := rgb11wallet.TransfersFromProjectionSnapshot(set)
		if err != nil {
			return nil, err
		}
		for _, send := range sends {
			if send.Direction == "send" {
				key := rgb11TransferResvID(p.rgb11ScopeKey(), "send:"+send.TransferID)
				if _, found := baseline[key]; !found {
					baseline[key] = nil
				}
			}
		}
	}
	if len(pendings) == 0 && len(baseline) == 0 {
		// A new send's absence still belongs to the final common CAS.
		return guard, nil
	}
	possible, err := rgb11MayHaveReserveDispute(pendings, common)
	if !possible && err == nil {
		// The normal expected-snapshot path already compares the complete
		// projection at FlushWith; do not add another journal range read.
		return guard, nil
	}
	if expected != nil {
		private, err = p.projectionStore.ReadLocalPendingRecords()
		if err != nil {
			return nil, err
		}
		if err := compareRGB11ExpectedPendingRows(records, private); err != nil {
			return nil, err
		}
		pendings, err = rgb11wallet.PendingTransfersFromProjectionSnapshot(private)
		if err != nil {
			return nil, err
		}
		possible, err = rgb11MayHaveReserveDispute(pendings, common)
	}
	if err != nil || !possible {
		return guard, err
	}
	if p.utxoLockerL1 == nil {
		return nil, ErrRGB11Inconsistent
	}
	if expected == nil {
		records, err = p.projectionStore.ReadLocalRecords()
		if err != nil {
			return nil, err
		}
	}
	view, err := rgb11wallet.SplitLocalProjection(records, p.rgb11ScopeState().ProofFaults...)
	if err != nil {
		return nil, err
	}
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil, err
	}
	points := make(map[string]struct{}, len(proofs))
	for _, proof := range proofs {
		points[proof.OutPoint] = struct{}{}
	}
	locks := p.utxoLockerL1.GetLockedUtxoList()
	protected, err := p.rgb11PlanSendReservations(pendings, common, locks, points)
	if err != nil || len(protected.conflicts) == 0 {
		return guard, err
	}
	guard.projection, guard.common = make(map[string][]byte), make(map[int64][]byte)
	guard.locks, guard.owners = make(map[string]*LockedUtxo), make(map[string]bool)
	guard.privateBefore, guard.checkPrivate = private, true
	byID := make(map[string]*rgb11wallet.PendingTransfer, len(pendings))
	for _, pending := range pendings {
		byID[pending.State.TransferID] = pending
	}
	wanted := make(map[string][]byte, len(next.ProjectionRecords))
	for _, row := range next.ProjectionRecords {
		wanted[row.Key] = row.Value
	}
	protectedKeys := make(map[string]bool)
	preimage := make(map[string][]byte, len(private))
	for _, row := range private {
		preimage[row.Key] = row.Value
	}
	for id, resv := range protected.conflicts {
		protectedKeys["pending-"+id] = true
		pending := byID[id]
		for _, hash := range []string{pending.RecipientObjectHash, pending.LocalObjectHash} {
			if hash != "" {
				protectedKeys["object-"+hash] = true
			}
		}
		for _, change := range pending.PreservedChanges {
			protectedKeys["object-"+change.ObjectHash] = true
		}
		guard.common[resv.Id], guard.owners[resv.LockOwner] = baseline[resv.Id], true
	}
	for _, row := range records {
		if !protectedKeys[row.Key] {
			continue
		}
		pending := strings.HasPrefix(row.Key, "pending-")
		same := bytes.Equal(wanted[row.Key], row.Value)
		if pending && !same {
			var err error
			same, err = rgb11wallet.SamePendingSnapshotRecord(row, rgb11wallet.SnapshotRecord{Key: row.Key, Value: wanted[row.Key]})
			if err != nil {
				return nil, err
			}
		}
		if !same {
			return nil, fmt.Errorf("%w: snapshot would overwrite a disputed RGB11 send", ErrRGB11Inconsistent)
		}
		if pending {
			// Keep the exact private bytes from this same read epoch, not a
			// normalized snapshot or an independently reloaded row.
			guard.projection[row.Key] = preimage[row.Key]
		}
	}
	for point := range protected.disputed {
		guard.locks[point] = locks[point]
	}
	return guard, nil
}

// Called inside the reservation commit gate. The Locker independently checks
// the exact rows under its own mutex through flush (reservation -> Locker).
func (g *rgb11SnapshotReservationGuard) check(p *rgb11Manager) error {
	if g.checkPrivate {
		current, err := p.projectionStore.ReadLocalPendingRecords()
		if err != nil {
			return err
		}
		if !slices.EqualFunc(current, g.privateBefore, func(a, b rgb11wallet.SnapshotRecord) bool {
			return a.Key == b.Key && bytes.Equal(a.Value, b.Value)
		}) {
			return errRGB11StaleLocal
		}
	}
	// A single non-empty reservation-family read collects the same scoped
	// common rows as the baseline; the WASM DB never snapshots all IndexedDB
	// keys or performs one transaction per historical transfer.
	if len(g.baseline) != 0 {
		current := make(map[int64][]byte, len(g.baseline))
		if _, err := p.readRGB11Reservations(current); err != nil {
			return err
		}
		for id, raw := range current {
			if !bytes.Equal(raw, g.baseline[id]) {
				return errRGB11StaleLocal
			}
		}
		for id, want := range g.baseline {
			if !bytes.Equal(current[id], want) {
				return errRGB11StaleLocal
			}
		}
	}
	return nil
}
