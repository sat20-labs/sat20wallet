package wallet

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// One local attempt, never persisted. A nil selection is reserved for a
// recovery that must independently authenticate the supplied snapshot.
type rgb11LocalWork struct {
	points, objects, transfers, owners map[string]bool
}

type rgb11ReplayKey struct{}
type rgb11SplicePointKey struct{}

// Ordinary tip observations only need the witnesses and seals in flight.
// A hit selects work; it never authorizes a balance or releases an input.
func (p *rgb11Manager) rgb11MonitorHits(view *l1AssetView, pending []string, sameTip bool) (rgbSelection, bool) {
	source, ok := p.evidence.(*indexerBitcoinEvidenceProvider)
	if !ok || len(view.faults) != 0 {
		return rgbSelection{}, false
	}
	batch, ok := source.bitcoinBatchRPC()
	if !ok {
		return rgbSelection{}, false
	}
	r, scope := p.scopeStates, p.rgb11ScopeKey()
	r.mu.RLock()
	l := r.ledgers[scope]
	if l == nil || r.assetViews[scope] != view || len(l.uncertain) != 0 || view.pendingChain && len(l.active) == 0 {
		r.mu.RUnlock()
		return rgbSelection{}, false
	}
	txs := make(map[string]bool)
	spends := make(map[string]bool)
	for key := range l.active {
		e := l.rows[key]
		if e.tx == "" || e.direction != "" && e.status != "pending" || e.depth != 0 {
			r.mu.RUnlock()
			return rgbSelection{}, false // first observation or a depth transition
		}
		if _, seen := txs[e.tx]; !seen {
			txs[e.tx] = true
		}
		if e.direction == "send" {
			// A returning witness may spend the very same inputs as the
			// displaced transaction. The input bitmap alone will not change.
			for row := range l.byTx[e.tx] {
				if l.rows[row].status == "orphaned" {
					txs[e.tx] = false
					break
				}
			}
			for _, point := range e.inputs {
				// A pending send may have disappeared. If its carrier was
				// restored, seeing it spent again must wake the resolver.
				spends[point] = !slices.ContainsFunc(view.index.Allocations(point), func(proof *rgb11wallet.AllocationProof) bool {
					return proof.Status != "spending"
				})
			}
		} else if e.direction == "" && !spends[e.outputs[0]] {
			// Each active proof has exactly one seal. A pending child may already spend it.
			spends[e.outputs[0]] = false
		}
	}
	// At the same tip a still-spent seal stays protected.
	// A new block must recheck it unless its settled consumer is already known.
	var hits rgbSelection
	points := slices.Collect(maps.Keys(spends))
	for _, point := range pending {
		if _, tracked := spends[point]; tracked {
			continue
		}
		known := false
		for key := range l.byPoint[point] {
			e := l.rows[key]
			if e.direction == "send" && e.status == "settled" && l.locations[e.tx] != 0 && slices.Contains(e.inputs, point) {
				known = true
				break
			}
		}
		if !sameTip && !known {
			hits.points = append(hits.points, point)
			continue
		}
		spends[point] = true
		points = append(points, point)
	}
	r.mu.RUnlock()
	ids := slices.Collect(maps.Keys(txs))
	status, err := batch.GetBitcoinTxStatuses(ids)
	if err != nil {
		return rgbSelection{}, false
	}
	out, err := batch.GetBitcoinUTXOStatuses(points)
	if err != nil {
		return rgbSelection{}, false
	}
	for _, id := range ids {
		row := status[id]
		if !txs[id] || row == nil || row.TxID != id || row.Error != "" || !row.Exists || !row.InMempool || row.Confirmed || row.Confirmations != 0 {
			hits.txs = append(hits.txs, id)
		}
	}
	for _, point := range points {
		row := out[point]
		if row == nil || row.Outpoint != point || !row.Exists || row.Error != "" || row.Unspent == spends[point] {
			hits.points = append(hits.points, point)
		}
	}
	return hits, true
}

// Even a manual refresh can normally finish on the published generation.
// Expiring invoices and explicit recovery have separate local obligations.
func (p *rgb11Manager) rgb11RefreshWork(ctx context.Context) ([]string, bool) {
	if ctx == nil || ctx.Err() != nil || rgb11FirstAnchorFrom(ctx) != nil || ctx.Value(rgb11ReplayKey{}) != nil ||
		ctx.Value(rgb11RecoveryAnchorKey{}) != nil || ctx.Value(rgb11SplicePointKey{}) != nil {
		return nil, false
	}
	r := p.scopeStates
	if r == nil {
		return nil, false
	}
	scope := p.rgb11ScopeKey()
	r.mu.RLock()
	view := r.assetViews[scope]
	idle := view != nil && !view.pendingChain && !view.pendingProxy && !view.pendingSend && !view.refreshLocal &&
		len(view.faults) == 0 && len(r.states[scope].ProofFaults) == 0
	r.mu.RUnlock()
	points := p.rgb11PendingSpends(view)
	return points, idle && len(points) == 0
}

// A peer's mempool spend can disappear without a block. Follow only pending
// carrier locks in this account, never the full history of spent proofs.
func (p *rgb11Manager) rgb11PendingSpends(view *l1AssetView) []string {
	if view == nil || view.index == nil || p.Manager.utxoLockerL1 == nil {
		return nil
	}
	locker := p.Manager.utxoLockerL1
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	var points []string
	for point := range locker.pendingRGB {
		if locker.confirmedCarrierSpends[point] != 0 {
			continue
		}
		for _, proof := range view.index.Allocations(point) {
			if proof.Status == "spending" {
				points = append(points, point)
				break
			}
		}
	}
	return points
}

func newRGB11LocalWork(ctx context.Context) *rgb11LocalWork {
	if ctx.Value(rgb11ReplayKey{}) != nil && ctx.Value(rgb11ForkCommitKey{}) == nil || ctx.Value(rgb11RecoveryAnchorKey{}) != nil {
		return nil
	}
	w := &rgb11LocalWork{
		points: make(map[string]bool), objects: make(map[string]bool),
		transfers: make(map[string]bool), owners: make(map[string]bool),
	}
	if point, ok := ctx.Value(rgb11SplicePointKey{}).(string); ok && point != "" {
		w.points[point] = true
	}
	// A mempool observation may already have marked these proofs spending.
	// Include the verified inputs even when confirmation changes no proof bytes.
	if facts := rgb11TrackedCandidateFacts(ctx); facts != nil && facts.spliceIn != nil {
		for point := range facts.spliceIn.sources {
			w.points[point] = true
		}
	}
	return w
}

func (w *rgb11LocalWork) idle() bool {
	return w != nil && len(w.points) == 0 && len(w.transfers) == 0 && len(w.objects) == 0
}

// Compare against the same baseline that the reservation gate will CAS.
// Include both sides of removed reservations, even when the new snapshot
// contains no other trace of the old owner.
func (w *rgb11LocalWork) changes(before, after []rgb11wallet.SnapshotRecord) error {
	old := make(map[string][]byte, len(before))
	for _, r := range before {
		old[r.Key] = r.Value
	}
	for _, r := range after {
		prev := old[r.Key]
		delete(old, r.Key)
		if bytes.Equal(prev, r.Value) {
			continue
		}
		if err := w.changedRow(r.Key, prev, r.Value); err != nil {
			return err
		}
	}
	for key, prev := range old {
		if err := w.changedRow(key, prev, nil); err != nil {
			return err
		}
	}
	return nil
}

func (w *rgb11LocalWork) changedRow(key string, before, after []byte) error {
	kind, id, _ := strings.Cut(key, "-")
	switch kind {
	case "proof":
		point, _, _ := strings.Cut(id, "-")
		w.points[point] = true
	case "output":
		w.points[id] = true
	case "object", "validation":
		w.objects[id] = true
	case "transfer", "pending":
		w.transfers[id] = true
		if kind == "pending" && before != nil {
			rows, err := rgb11wallet.PendingTransfersFromProjectionSnapshot([]rgb11wallet.SnapshotRecord{{Key: key, Value: before}})
			if err != nil {
				return err
			}
			for _, row := range rows {
				w.owners[row.ReservationID] = true
				for _, point := range row.State.InputOutPoints {
					w.points[point] = true
				}
			}
		}
	case "receive":
		if !strings.HasPrefix(key, "receive-reservation-") {
			return nil
		}
		for _, raw := range [][]byte{before, after} {
			if raw == nil {
				continue
			}
			rows, err := rgb11wallet.ReceiveReservationsFromProjectionSnapshot([]rgb11wallet.SnapshotRecord{{Key: key, Value: raw}})
			if err != nil {
				return err
			}
			for _, row := range rows {
				w.owners[row.ReservationID] = true
				w.points[row.OutPoint] = true
			}
		}
	}
	return nil
}

// A payment batch shares a Bitcoin witness. Check every member, every
// allocation on each input, and every preserved change object together.
// Do not walk from a spent input back into unrelated completed payments.
func (w *rgb11LocalWork) include(ctx context.Context, view *rgb11wallet.LocalProjection, refresh bool) error {
	states, err := rgb11wallet.TransfersFromProjectionSnapshot(view.Records)
	if err != nil {
		return err
	}
	pendings, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(view.Records)
	if err != nil {
		return err
	}
	witnesses := make(map[string]bool)
	// Proof resolution can settle a send before the local block consumer
	// reaches it. Its leases stay held until that consumer sees the spend.
	// Include only the actual spending transaction, even when no journal
	// bytes changed. The ordinary owner and change checks still apply.
	if block, _ := ctx.Value(rgbSpendBlockKey{}).(*rgbSpendBlock); block != nil {
		for point := range w.points {
			if tx := block.consumers[point]; tx != "" {
				witnesses[tx] = true
			}
		}
	}
	observing, _ := ctx.Value(rgb11ChainObservationKey{}).(bool)
	requirements := rgb11ProofConfirmationRequirements(states)
	for _, proof := range view.Proofs {
		if refresh && (proof.Status == "inconsistent" || proof.Status == "valid" && !rgb11ProofIsAvailable(proof, requirements)) {
			w.points[proof.OutPoint] = true
			if proof.WitnessTxID != "" {
				witnesses[proof.WitnessTxID] = true
			}
		}
	}
	for _, state := range states {
		if !w.transfers[state.TransferID] && !(refresh && (rgb11ChainPending(state) ||
			!observing && rgb11TransferKeepsInputsLocked(state))) {
			continue
		}
		if observing && state.Status == rgb11StatusBroadcastAttempted {
			i := slices.IndexFunc(pendings, func(row *rgb11wallet.PendingTransfer) bool {
				return row.State.TransferID == state.TransferID
			})
			if i < 0 || checkRGB11PendingTxInputs(pendings[i], true) != nil {
				return ErrRGB11Inconsistent
			}
			if !rgb11PendingHasWitness(pendings[i]) {
				continue
			}
		}
		w.transfers[state.TransferID] = true
		if state.WitnessTxID != "" {
			witnesses[state.WitnessTxID] = true
		}
	}
	for _, state := range states {
		if !w.transfers[state.TransferID] && !witnesses[state.WitnessTxID] {
			continue
		}
		w.transfers[state.TransferID] = true
		for _, point := range state.InputOutPoints {
			w.points[point] = true
		}
		for _, point := range state.OutputOutPoints {
			w.points[point] = true
		}
		w.objects[state.ConsignmentHash] = true
	}
	for _, pending := range pendings {
		if w.transfers[pending.State.TransferID] {
			w.owners[pending.ReservationID] = true
		} else {
			// A pending producer may already have settled children. Their
			// consignments prove the spend, but do not give this operation
			// authority over the children's locks or lifecycle.
			if pending.State.Status != "settled" || !w.spendsPoint(&pending.State) {
				continue
			}
		}
		w.objects[pending.RecipientObjectHash] = true
		w.objects[pending.LocalObjectHash] = true
		for _, change := range pending.PreservedChanges {
			w.objects[change.ObjectHash] = true
		}
	}
	for _, proof := range view.Proofs {
		if w.points[proof.OutPoint] {
			w.objects[proof.ConsignmentHash] = true
		}
	}
	delete(w.points, "")
	delete(w.objects, "")
	delete(w.owners, "")
	return nil
}

func (w *rgb11LocalWork) spendsPoint(state *rgb11wallet.TransferState) bool {
	for _, point := range state.InputOutPoints {
		if w.points[point] {
			return true
		}
	}
	return false
}

// Build the normal owner/conflict plan first. A settled journal outside
// the selected work cannot retire an input or reinstate a change lock.
func (w *rgb11LocalWork) limitLocks(plan *rgb11LockPlan) {
	if w == nil {
		return
	}
	maps.DeleteFunc(plan.Consumed, func(point string, _ struct{}) bool { return !w.points[point] })
	maps.DeleteFunc(plan.consumedBy, func(point, _ string) bool { return !w.points[point] })
	maps.DeleteFunc(plan.Reasons, func(point, _ string) bool { return !w.points[point] })
	maps.DeleteFunc(plan.DesiredOwners, func(point string, target rgb11ReservationLockTarget) bool {
		return !w.owners[target.ReservationID] && !w.points[point]
	})
	maps.DeleteFunc(plan.ReplacedOwners, func(owner string, _ struct{}) bool { return !w.owners[owner] })
}

// Select only chain obligations. Detached records are history. A durable
// consumption with no known transaction can be kept only while the seal is
// still spent. Its producer cannot identify the spender.
func (p *rgb11Manager) selectRGBBranch(ctx context.Context, snapshot *RGB11WalletSnapshot, view *rgb11wallet.LocalProjection, w *rgb11LocalWork, b *rgb11ForkCommit) error {
	states, err := rgb11wallet.TransfersFromProjectionSnapshot(view.Records)
	if err != nil {
		return err
	}
	history := p.rgb11HistoryOnlyReceives(snapshot, view)
	for _, state := range states {
		if (state.Status == "settled" || state.Status == "conflicted") && !history[state.TransferID] {
			w.transfers[state.TransferID] = true
		}
	}
	active := rgb11ReservedInputOutpoints(states)
	for _, state := range states {
		if state.Direction == "send" && state.Status == "settled" {
			for _, point := range state.InputOutPoints {
				active[point] = true
			}
		}
	}
	retired := p.retiredRGB11ProjectionPoints(view, active)
	// A live seal or a local send needs no external spending witness.
	// Reuse this attempt's outspend observations in proof resolution.
	if adapter := p.scopeStates.evidence; adapter != nil && b.bindings.inputs == nil {
		unknown := make(map[string]bool)
		facts := p.rgb11CandidateFactSource(ctx)
		for point := range view.Outputs {
			if active[point] {
				continue
			}
			spend, err := facts.GetOutspend(point)
			if err != nil {
				if bitcoinOutputIsAbsent(err) {
					continue // proof resolution handles an absent producer
				}
				return err
			}
			if spend != nil && spend.Spent {
				unknown[point] = true
			}
		}
		if len(unknown) != 0 {
			if _, err := adapter.bindRGBSpends(p, unknown, nil, &b.bindings); err != nil {
				return err
			}
		}
	}
	if len(view.Faults) > 0 {
		locker := p.Manager.utxoLockerL1
		locker.mutex.RLock()
		for _, fault := range view.Faults {
			if locker.confirmedCarrierSpends[fault.OutPoint] > 0 {
				retired[fault.OutPoint] = true
			}
		}
		locker.mutex.RUnlock()
	}
	for _, proof := range view.Proofs {
		if !retired[proof.OutPoint] || active[proof.OutPoint] || len(b.bindings.inputs[proof.OutPoint]) > 0 {
			w.points[proof.OutPoint] = true
		}
	}
	for point := range retired {
		if w.points[point] && !view.Points[point] {
			continue
		}
		spent, err := p.rgb11CandidateFactSource(ctx).GetOutspend(point)
		if err != nil || spent == nil || !spent.Spent {
			return errL1BranchRecoveryInProgress
		}
	}
	return nil
}
