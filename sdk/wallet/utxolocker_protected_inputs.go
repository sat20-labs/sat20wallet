package wallet

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	db "github.com/sat20-labs/indexer/common"
)

type protectedInputSources map[string]map[string]struct{}

// These are ownership facts attached to a durable operation, not a second
// per-asset lookup. One source can release/replace its claims without touching
// another source or a user's manual lock.
func (p *UtxoLocker) protectedInputPrefix() string {
	return GetDBKeyPrefix() + "utxo-input-source-" + p.network + "-"
}

func (p *UtxoLocker) protectedInputRevisionKey() []byte {
	return []byte(GetDBKeyPrefix() + "utxo-input-source-revision-" + p.network)
}

func (p *UtxoLocker) readProtectedInputRevision() (int64, error) {
	raw, err := p.db.Read(p.protectedInputRevisionKey())
	if errors.Is(err, db.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var revision int64
	err = DecodeFromBytes(raw, &revision)
	return revision, err
}

func (p *UtxoLocker) loadProtectedInputSources() (protectedInputSources, map[string]int, stpChannelCarrierIndex, error) {
	sources := make(protectedInputSources)
	points := make(map[string]int)
	carriers := make(stpChannelCarrierIndex)
	prefix := p.protectedInputPrefix()
	err := p.db.BatchRead([]byte(prefix), false, func(key, raw []byte) error {
		source := strings.TrimPrefix(string(key), prefix)
		var saved []string
		if source == "" || DecodeFromBytes(raw, &saved) != nil || len(saved) == 0 {
			return errInvalidBusinessInputLock
		}
		protocol, owner, err := parseSTPChannelCarrierClaim(source)
		if err != nil {
			return err
		}
		inputs := make(map[string]struct{}, len(saved))
		for _, point := range saved {
			if point == "" {
				return errInvalidBusinessInputLock
			}
			if _, duplicate := inputs[point]; duplicate {
				return errInvalidBusinessInputLock
			}
			inputs[point] = struct{}{}
			points[point]++
			if protocol != "" {
				if err := carriers.add(point, protocol, owner); err != nil {
					return err
				}
			}
		}
		sources[source] = inputs
		return nil
	})
	return sources, points, carriers, err
}

func (p *UtxoLocker) isProtectedL1Input(point string) bool {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	row := p.lockmap[point]
	return p.loadErr != nil || p.protectedInputActive(point) ||
		(isRGB11CarrierLock(row) && !p.isSettingsOverrideEffective(point, row)) || p.confirmedL1InputSpent(point)
}

// The caller owns the source record's write/delete and this method joins its
// claims to the very same batch. Only this source's previous claims are removed.
func (p *UtxoLocker) persistProtectedInputs(batch db.WriteBatch, sources protectedInputSources) error {
	if len(sources) == 0 {
		return batch.Flush()
	}
	if p == nil || p.db == nil {
		return fmt.Errorf("L1 UTXO locker unavailable")
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	return p.persistProtectedInputsLocked(batch, sources)
}

// Caller holds the locker mutex and has refreshed durable ownership.
func (p *UtxoLocker) persistProtectedInputsLocked(batch db.WriteBatch, sources protectedInputSources) error {
	changed := make(protectedInputSources)
	for source, points := range sources {
		if source == "" {
			return errInvalidBusinessInputLock
		}
		if maps.Equal(points, p.protectedSources[source]) {
			continue
		}
		key := []byte(p.protectedInputPrefix() + source)
		if len(points) == 0 {
			if err := batch.Delete(key); err != nil {
				return err
			}
		} else {
			if _, invalid := points[""]; invalid {
				return errInvalidBusinessInputLock
			}
			payload, err := EncodeToBytes(slices.Sorted(maps.Keys(points)))
			if err != nil {
				return err
			}
			if err := batch.Put(key, payload); err != nil {
				return err
			}
		}
		changed[source] = points
	}
	if len(changed) == 0 {
		return batch.Flush()
	}
	carrierChanges, err := p.channelCarrierChanges(changed)
	if err != nil {
		return err
	}
	if len(carrierChanges) != 0 && p.network != L1_NETWORK_BITCOIN {
		return errInvalidBusinessInputLock
	}
	countChanges := make(map[string]int)
	for source, points := range changed {
		for point := range p.protectedSources[source] {
			countChanges[point]--
		}
		for point := range points {
			countChanges[point]++
		}
	}
	var retired []string
	for point, delta := range countChanges {
		if p.protectedInputs[point]+delta == 0 && p.protectedSpent[point] != 0 {
			if err := batch.Delete([]byte(p.protectedSpentPrefix() + point)); err != nil {
				return err
			}
			retired = append(retired, point)
		}
	}
	revision := newUTXOLockRevision()
	raw, err := EncodeToBytes(revision)
	if err != nil {
		return err
	}
	if err := batch.Put(p.protectedInputRevisionKey(), raw); err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	for source, points := range changed {
		for point := range p.protectedSources[source] {
			p.protectedInputs[point]--
			if p.protectedInputs[point] == 0 {
				delete(p.protectedInputs, point)
			}
		}
		if len(points) == 0 {
			delete(p.protectedSources, source)
			continue
		}
		p.protectedSources[source] = maps.Clone(points)
		for point := range points {
			p.protectedInputs[point]++
		}
	}
	for _, point := range retired {
		delete(p.protectedSpent, point)
	}
	for point, entry := range carrierChanges {
		if len(entry.owners) == 0 {
			delete(p.channelCarriers, point)
		} else {
			p.channelCarriers[point] = entry
		}
	}
	// Leave the last fully read revision in place. Reload verifies
	// cross-context writes instead of treating this local delta as complete.
	return nil
}

func (p *UtxoLocker) restoreProtectedInputs(sources protectedInputSources) error {
	if len(sources) == 0 {
		return nil
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	return p.persistProtectedInputs(batch, sources)
}

func (p *UtxoLocker) putWithProtectedInputs(key, raw []byte, points map[string]struct{}) error {
	return p.putWithProtectedInputSources(key, raw, protectedInputSources{string(key): points})
}

func (p *UtxoLocker) putWithProtectedInputSources(key, raw []byte, sources protectedInputSources) error {
	if p == nil || p.db == nil {
		return fmt.Errorf("L1 UTXO locker unavailable")
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put(key, raw); err != nil {
		return err
	}
	return p.persistProtectedInputs(batch, sources)
}

func (p *UtxoLocker) deleteWithProtectedInputs(key []byte) error {
	return p.deleteWithProtectedInputSources(key, protectedInputSources{string(key): nil})
}

func (p *UtxoLocker) deleteWithProtectedInputSources(key []byte, sources protectedInputSources) error {
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Delete(key); err != nil {
		return err
	}
	return p.persistProtectedInputs(batch, sources)
}

var errInvalidBusinessInputLock = errors.New("invalid business UTXO source")

func (p *Manager) isL1SendInputProtected(outpoint string) bool {
	return p.utxoLockerL1 == nil || p.utxoLockerL1.IsLocked(outpoint)
}

func (p *Manager) isL1ManagedInputProtected(outpoint string) bool {
	return p.utxoLockerL1 == nil || p.utxoLockerL1.isProtectedL1Input(outpoint)
}

// Confirmed spends deactivate only matching live claims. Keep the height while
// an owner still exists so the chain monitor can reactivate claims on rewind.
func (p *UtxoLocker) protectedSpentPrefix() string {
	return GetDBKeyPrefix() + "utxo-input-spent-" + p.network + "-"
}

func (p *UtxoLocker) loadProtectedSpends() (map[string]int64, error) {
	spent := make(map[string]int64)
	prefix := p.protectedSpentPrefix()
	err := p.db.BatchRead([]byte(prefix), false, func(key, raw []byte) error {
		point := strings.TrimPrefix(string(key), prefix)
		var height int64
		if point == "" || DecodeFromBytes(raw, &height) != nil || height <= 0 {
			return errInvalidBusinessInputLock
		}
		spent[point] = height
		return nil
	})
	return spent, err
}

func (p *UtxoLocker) protectedInputActive(point string) bool {
	return p.protectedInputs[point] > 0 && p.protectedSpent[point] == 0
}

// Positive heights mark a confirmed spend; zero undoes the observation.
// p.mutex is held, and in-memory state changes only after durable commit.
func (p *UtxoLocker) persistProtectedSpendsLocked(changes map[string]int64) error {
	if len(changes) == 0 {
		return nil
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	for point, height := range changes {
		key := []byte(p.protectedSpentPrefix() + point)
		if height == 0 {
			if err := batch.Delete(key); err != nil {
				return err
			}
			continue
		}
		value, err := EncodeToBytes(height)
		if err != nil {
			return err
		}
		if err := batch.Put(key, value); err != nil {
			return err
		}
	}
	revision := newUTXOLockRevision()
	value, err := EncodeToBytes(revision)
	if err != nil {
		return err
	}
	if err := batch.Put(p.protectedInputRevisionKey(), value); err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	for point, height := range changes {
		if height == 0 {
			delete(p.protectedSpent, point)
		} else {
			p.protectedSpent[point] = height
		}
	}
	// Leave the last fully read revision in place. Reload verifies
	// cross-context writes instead of treating this local delta as complete.
	return nil
}

func (p *UtxoLocker) rewindConfirmedInputs(commonHeight int64) error {
	if p == nil {
		return nil
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	changes := make(map[string]int64)
	for point, spentAt := range p.protectedSpent {
		if spentAt > commonHeight {
			changes[point] = 0
		}
	}
	return p.persistProtectedSpendsLocked(changes)
}

// HasL1MonitorWork lets the block producer skip idle wallets without knowing
// the asset protocols or origins that registered their UTXOs.
func (p *UtxoLocker) HasL1MonitorWork() bool {
	raw, history := p.L1MonitorWorkKinds()
	return raw || history
}

// L1MonitorWorkKinds separates work requiring block bodies from dormant
// Settings-accepted input history, which only needs its existing anchor
// checked until a verified rewind makes the corresponding input live again.
func (p *UtxoLocker) L1MonitorWorkKinds() (raw, settingsHistory bool) {
	rgbCarriers, managedInputs, settingsHistory, err := p.l1MonitorWork()
	// Never present an unreadable locker as idle. The application path
	// will surface and retry that error.
	return err != nil || rgbCarriers || managedInputs || p.hasL1CarrierSpendHistory(), settingsHistory
}
