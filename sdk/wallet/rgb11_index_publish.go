package wallet

import (
	"maps"
	"slices"
	"strings"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// A retired view is immutable. Coalesce successive commits until the publisher
// or the first reader installs a single new generation.
type rgbViewPatch struct {
	base                  *l1AssetView
	points, scripts, keys map[string]bool
}

// Called with the publication lock held. Consumers see the same view
// for a complete rebuild and for a patch of a few carriers.
func (r *rgb11ScopeStateRegistry) publishAssetView(scope string, view *l1AssetView) {
	r.assetViews[scope] = view
	if r.onView != nil {
		r.onView(scope, view)
	}
}

func (r *rgb11ScopeStateRegistry) pendingRGBPatch(scope string) *rgbViewPatch {
	d := &rgbViewPatch{base: r.assetViews[scope], points: make(map[string]bool), scripts: make(map[string]bool), keys: make(map[string]bool)}
	if old := r.patches[scope]; old != nil {
		d.base = old.base
		maps.Copy(d.points, old.points)
		maps.Copy(d.keys, old.keys)
		maps.Copy(d.scripts, old.scripts)
	}
	if d.base != nil {
		for point := range d.base.faults {
			d.points[point] = true
		}
	}
	for _, fault := range r.states[scope].ProofFaults {
		d.points[fault.OutPoint] = true
	}
	return d
}

func (r *rgb11ScopeStateRegistry) queueRGBPatch(scope string, d *rgbViewPatch) {
	r.projectionEpoch++
	for point := range d.points {
		if r.onPoint != nil {
			r.onPoint(point)
		}
	}
	r.assetGenerations[scope]++
	r.patches[scope] = d
	delete(r.assetViews, scope)
}

func (p *rgb11Manager) RecordsCommitted(scope string, rows map[string][]byte) {
	p.publishRGBRows(scope, rows, nil)
}

// The batch has flushed and its lock rows are live. Prepare the new
// in-memory allocation set while readers still have the prior complete
// generation. Do not perform database or network reads in this callback.
func (p *rgb11Manager) committedAssetView(scope string, c *committedProjection) (base, next *l1AssetView) {
	if c == nil || c.validated == nil || len(c.validated.Frozen) != 0 ||
		len(c.validated.Faults) != 0 || len(c.validated.DamagedCarriers) != 0 {
		return nil, nil
	}
	r := p.scopeStates
	r.mu.RLock()
	base = r.assetViews[scope]
	r.mu.RUnlock()
	if base == nil || len(base.faults) != 0 {
		return nil, nil
	}
	state := p.rgb11ScopeState()
	if len(state.ProofFaults) != 0 || len(state.ReservationConflicts) != 0 {
		return nil, nil
	}
	next, _, err := p.indexLocalView(c.local, c.validated, state)
	if err != nil || len(next.faults) != 0 {
		// The committed generation must undergo the normal isolated read.
		return nil, nil
	}
	return base, next
}

// Some windows include a sibling proof solely to authenticate a receipt.
// Replace an output only when the same window contains all its indexed rows,
// including other assignments and the transfers that determine availability.
func (l *rgbLedger) coversPatch(d *rgbViewPatch, next *l1AssetView, rows []rgb11wallet.SnapshotRecord) bool {
	included := make(map[string]bool, len(rows))
	for _, row := range rows {
		included[row.Key] = true
	}
	for point := range next.points {
		d.points[point] = true
	}
	for point := range d.points {
		for key := range l.byPoint[point] {
			if !included[key] {
				return false
			}
		}
	}
	return true
}

func (p *rgb11Manager) publishRGBRows(scope string, rows map[string][]byte, stage *rgb11SnapshotReservations) {
	var committed *committedProjection
	if stage != nil {
		committed = stage.projection
	}
	r := p.scopeStates
	if r == nil || scope == "" {
		return
	}
	var base, next *l1AssetView
	if len(rows) != 0 || stage != nil && len(stage.spendPoints) != 0 {
		base, next = p.committedAssetView(scope, committed)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Observing the same pending witness must not invalidate an overlapping
	// refresh. Keep all publication callbacks and the normal commit checks.
	if stage == nil || !stage.samePending || len(rows) != 0 {
		r.revisions[scope]++
	}
	if len(rows) == 0 && (committed == nil || committed.records == nil) && (stage == nil || len(stage.spendPoints) == 0) {
		if l := r.ledgers[scope]; l != nil && stage != nil {
			l.recordBlock(stage)
		}
		// A fault or reservation conflict can invalidate the view without
		// changing a single projection byte. Join that generation as well.
		if committed != nil && r.assetViews[scope] == nil {
			committed.key, committed.generation = scope, r.assetGenerations[scope]
		}
		return
	}
	l := r.ledgers[scope]
	d := r.pendingRGBPatch(scope)
	if l != nil {
		for key, raw := range rows {
			if script := l.rows[key].script; script != "" {
				d.scripts[script] = true
			}
			if strings.HasPrefix(key, "receive-key-") {
				d.keys[key] = true
			}
			if err := l.replace(key, raw, d.points, r.evidence); err != nil {
				delete(r.ledgers, scope)
				l = nil
				break
			}
		}
	}
	if l != nil {
		for key := range rows {
			kind, hash, _ := strings.Cut(key, "-")
			if kind != "object" && kind != "validation" {
				continue
			}
			for k := range l.byHash[hash] {
				if strings.HasPrefix(k, "proof-") {
					for _, pt := range l.rows[k].outputs {
						d.points[pt] = true
					}
				}
			}
		}
		if stage != nil {
			l.recordBlock(stage)
			for point := range stage.spendPoints {
				d.points[point] = true
			}
		}
		l.updateDepth(d.points)
	}
	if l != nil && d.base != nil && (committed == nil || committed.records == nil) {
		install := next != nil && r.assetViews[scope] == base && l.coversPatch(d, next, committed.local)
		r.queueRGBPatch(scope, d)
		if install {
			r.installRGBPatch(scope, d, next)
			r.publishAssetView(scope, next)
		}
	} else {
		r.retireAssetViewLocked(scope)
	}
	if committed != nil {
		committed.key, committed.generation = scope, r.assetGenerations[scope]
	} else {
		r.queueAssetPublishLocked(scope)
	}
}

func (p *rgb11Manager) readRGBPatch(key string, generation uint64, d *rgbViewPatch, committed *committedProjection) ([]rgb11wallet.SnapshotRecord, error) {
	r := p.scopeStates
	r.mu.RLock()
	l := r.ledgers[key]
	if l == nil || r.assetGenerations[key] != generation {
		r.mu.RUnlock()
		return nil, errL1ViewUnpublished
	}
	keys, _ := l.selectRows(rgbSelection{points: slices.Collect(maps.Keys(d.points)), keys: slices.Collect(maps.Keys(d.keys))}, true)
	rev := r.revisions[key]
	r.mu.RUnlock()
	// A local commit already owns authenticated bytes for most of the patch.
	// A racing commit may have coalesced other keys. Read only the remainder.
	var cached []rgb11wallet.SnapshotRecord
	if committed != nil {
		for _, row := range committed.local {
			if keys[row.Key] {
				cached = append(cached, row)
				delete(keys, row.Key)
			}
		}
	}
	var snapshot RGB11WalletSnapshot
	if err := snapshot.ReadWindow(p.Manager.db, key, rev, keys, nil); err != nil {
		return nil, err
	}
	records := append(snapshot.ProjectionRecords, cached...)
	if len(cached) != 0 {
		slices.SortFunc(records, func(a, b rgb11wallet.SnapshotRecord) int { return strings.Compare(a.Key, b.Key) })
	}
	return records, nil
}

func updatePoints[T any](base, next map[string]T, points map[string]bool) map[string]T {
	if len(base) == 0 {
		return next
	}
	m := maps.Clone(base)
	for pt := range points {
		delete(m, pt)
	}
	maps.Copy(m, next)
	return m
}

// Caller holds registry.mu and has checked the generation. Only changed
// points and scripts can enter or leave the cross-account directory.
func (r *rgb11ScopeStateRegistry) installRGBPatch(scope string, d *rgbViewPatch, v *l1AssetView) {
	base, l := d.base, r.ledgers[scope]
	scripts := maps.Clone(d.scripts)
	for point := range d.points {
		_, ok := v.points[point]
		r.byPoint.set(point, scope, ok)
		if prev := base.carriers[point]; len(prev.script) > 0 {
			scripts[string(prev.script)] = true
		}
	}
	v.index.Scripts(func(s string) { scripts[s] = true })
	v.index = base.index.WithChanges(v.index, d.points, d.scripts)
	for script := range scripts {
		r.byScript.set(script, scope, v.index.Holdings([]byte(script)) != nil)
	}
	v.carriers = updatePoints(base.carriers, v.carriers, d.points)
	v.points = updatePoints(base.points, v.points, d.points)
	v.splice = updatePoints(base.splice, v.splice, d.points)
	v.pool = updatePoints(base.pool, v.pool, d.points)
	v.pendingChain = v.pendingChain || len(l.active) != 0
	v.pendingProxy = len(l.proxy) != 0
	v.pendingSend = len(l.sends) != 0
	v.refreshLocal = len(l.invoices)+len(l.uncertain) != 0
	delete(r.patches, scope)
}
