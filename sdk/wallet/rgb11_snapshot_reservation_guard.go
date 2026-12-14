package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Disagreement is private local evidence, not a new persistent record. A
// normal snapshot may change other operations, never reconcile the disputed
// pair just by re-encoding the private phase as a common reservation.
type rgb11SnapshotReservationGuard struct {
	window        bool
	previous      []*RGB11TransferReservation // decoded at the same read as baseline
	original      map[int64][]byte            // all common rows, local deltas only
	projection    map[string][]byte           // original private DB rows, by relative key
	common        map[int64][]byte            // only protected common rows
	baseline      map[int64][]byte            // all observed common sends
	privateBefore []rgb11wallet.SnapshotRecord
	checkPrivate  bool
	locks         map[string]*LockedUtxo
	owners        map[string]bool
}

// Capture the current private and common journals under the same local gate.
// The candidate's private snapshot predates its network verification and
// cannot be compared directly with a newer common reservation.
func (p *rgb11Manager) readRGB11SnapshotGuard(expected, next *RGB11WalletSnapshot, local bool) (*rgb11SnapshotReservationGuard, error) {
	release := p.beginRGB11ReservationRead()
	defer release()
	baseline := make(map[int64][]byte)
	var original map[int64][]byte
	if local {
		original = make(map[int64][]byte)
	}
	var common []*RGB11TransferReservation
	var err error
	if expected.IsWindow() {
		// A delivery ACK or another refresh may have committed while we
		// checked Bitcoin. Never compare journals from different revisions.
		r, scope := p.scopeStates, p.rgb11ScopeKey()
		r.mu.RLock()
		current := expected.WindowMatches(scope, r.revisions[scope])
		r.mu.RUnlock()
		if !current {
			return nil, errRGB11StaleLocal
		}
		common, err = p.windowReservations(expected, next, baseline, original)
	} else {
		common, err = p.readRGB11Reservations(baseline, original)
	}
	if err != nil {
		return nil, err
	}
	guard, err := p.captureRGB11SnapshotGuard(expected, next, common, baseline)
	if err != nil {
		return nil, err
	}
	guard.original = original
	guard.window = expected.IsWindow()
	if guard.window {
		if err := guard.protectLeases(p); err != nil {
			return nil, err
		}
	}
	return guard, nil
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
		if !ok || !bytes.Equal(actual.Value, row.Value) {
			return errRGB11StaleLocal
		}
		delete(private, row.Key)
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
	guard := &rgb11SnapshotReservationGuard{previous: common, baseline: baseline}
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
	if expected.IsWindow() {
		// The exact pending bytes and their objects are independently checked
		// by CheckWindow under the commit gate.
		for _, r := range records {
			if strings.HasPrefix(r.Key, "pending-") {
				private = append(private, r)
			}
		}
	} else if expected != nil {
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
	if p.Manager.utxoLockerL1 == nil {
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
	proofs := view.Proofs
	points := make(map[string]struct{}, len(proofs))
	for _, proof := range proofs {
		points[proof.OutPoint] = struct{}{}
	}
	locks := p.Manager.utxoLockerL1.GetLockedUtxoList()
	protected, err := p.rgb11PlanSendReservations(pendings, common, locks, points)
	if err != nil || len(protected.conflicts) == 0 {
		return guard, err
	}
	guard.projection, guard.common = make(map[string][]byte), make(map[int64][]byte)
	guard.locks, guard.owners = make(map[string]*LockedUtxo), make(map[string]bool)
	guard.privateBefore, guard.checkPrivate = private, !expected.IsWindow()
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
		if !bytes.Equal(wanted[row.Key], row.Value) {
			return nil, fmt.Errorf("%w: snapshot would overwrite a disputed RGB11 send", ErrRGB11Inconsistent)
		}
		if strings.HasPrefix(row.Key, "pending-") {
			// Keep the exact private bytes from this same read epoch.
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
	if g.window {
		for id, want := range g.baseline {
			raw, err := p.Manager.db.Read([]byte(GetResvKey(RESV_TYPE_RGB11, id)))
			if errors.Is(err, indexer.ErrKeyNotFound) {
				if want == nil {
					continue
				}
				return errRGB11StaleLocal
			}
			if err != nil {
				return err
			}
			if want == nil || !bytes.Equal(raw, want) {
				return errRGB11StaleLocal
			}
		}
		return nil
	}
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
		if _, err := p.readRGB11Reservations(current, nil); err != nil {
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

// Limit both removal and replacement to identities in this window. Record
// absence in the CAS map too, including first-time receive reservations.
func (p *rgb11Manager) windowReservations(before, next *RGB11WalletSnapshot, baseline, original map[int64][]byte) ([]*RGB11TransferReservation, error) {
	scope := p.rgb11ScopeKey()
	ids := make(map[int64]string)
	add := func(identity string) error {
		id := rgb11TransferResvID(scope, identity)
		if old := ids[id]; old != "" && old != identity {
			return ErrRGB11Inconsistent
		}
		ids[id] = identity
		return nil
	}
	for _, s := range []*RGB11WalletSnapshot{before, next} {
		for _, r := range s.EngineRecords {
			if err := add("receive:" + strings.TrimPrefix(r.Key, "wallet/receive/")); err != nil {
				return nil, err
			}
		}
		for _, r := range s.ProjectionRecords {
			if id, ok := strings.CutPrefix(r.Key, "receive-reservation-"); ok {
				if err := add("receive:" + id); err != nil {
					return nil, err
				}
			}
		}
		transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(s.ProjectionRecords)
		if err != nil {
			return nil, err
		}
		for _, t := range transfers {
			id := t.TransferID
			if t.Direction == "receive" && t.ReceiveRequestID != "" {
				id = t.ReceiveRequestID
			}
			if err := add(t.Direction + ":" + id); err != nil {
				return nil, err
			}
		}
	}
	var out []*RGB11TransferReservation
	for id, identity := range ids {
		raw, err := p.Manager.db.Read([]byte(GetResvKey(RESV_TYPE_RGB11, id)))
		if errors.Is(err, indexer.ErrKeyNotFound) {
			baseline[id] = nil
			continue
		}
		if err != nil {
			return nil, err
		}
		var r RGB11TransferReservation
		if err := DecodeFromBytes(raw, &r); err != nil {
			return nil, err
		}
		if r.Scope != scope || r.Identity != identity || r.Id != id || rgb11StorageScope(r.WalletId.Id, r.WalletId.SubAccountId) != scope {
			return nil, ErrRGB11Inconsistent
		}
		original[id] = bytes.Clone(raw)
		baseline[id] = original[id]
		out = append(out, &r)
	}
	return out, nil
}

// An independently held lease must still have its common journal. A missing
// row is an unresolved ownership failure even if the edit is an unrelated
// invoice. Keep these rows strictly read-only, outside the replacement set.
func (g *rgb11SnapshotReservationGuard) protectLeases(p *rgb11Manager) error {
	locker := p.Manager.utxoLockerL1
	if locker == nil {
		return nil
	}
	r, scope := p.scopeStates, p.rgb11ScopeKey()
	held := make(map[int64]string)
	locker.mutex.RLock()
	r.mu.RLock()
	if l := r.ledgers[scope]; l != nil {
		for owner := range locker.leased {
			for key := range l.byOwner[owner] {
				transfer := strings.TrimPrefix(key, "pending-")
				id := rgb11TransferResvID(scope, "send:"+transfer)
				if _, checked := g.baseline[id]; !checked {
					held[id] = transfer
				}
			}
		}
	}
	r.mu.RUnlock()
	locker.mutex.RUnlock()
	for id, transfer := range held {
		raw, err := p.Manager.db.Read([]byte(GetResvKey(RESV_TYPE_RGB11, id)))
		if errors.Is(err, indexer.ErrKeyNotFound) {
			return ErrRGB11Inconsistent
		}
		if err != nil {
			return err
		}
		var row RGB11TransferReservation
		if err := DecodeFromBytes(raw, &row); err != nil {
			return err
		}
		if row.Id != id || row.Scope != scope || row.Identity != "send:"+transfer || row.State == nil ||
			row.State.Direction != "send" || row.State.TransferID != transfer ||
			rgb11StorageScope(row.WalletId.Id, row.WalletId.SubAccountId) != scope {
			return ErrRGB11Inconsistent
		}
		g.baseline[id] = bytes.Clone(raw)
	}
	return nil
}
