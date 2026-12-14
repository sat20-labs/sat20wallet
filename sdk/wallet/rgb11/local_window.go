package rgb11wallet

import (
	"bytes"
	"errors"
	"sort"

	indexer "github.com/sat20-labs/indexer/common"
)

// A window is a closed set of records, never a replacement for the account.
// Remember negative lookups as well so a concurrent insert cannot be lost.
type localWindow struct {
	scope    string
	revision uint64
	before   map[string][]byte
}

func (s *RGB11WalletSnapshot) IsWindow() bool { return s != nil && s.window != nil }

func (s *RGB11WalletSnapshot) WindowMatches(scope string, revision uint64) bool {
	return s.IsWindow() && s.window.scope == scope && s.window.revision == revision
}

func (s *RGB11WalletSnapshot) ReadWindow(db indexer.KVDB, scope string, revision uint64, keys, requests map[string]bool) error {
	if scope == "" || s.window != nil || len(s.ProjectionRecords)+len(s.EngineRecords) != 0 {
		return ErrWalletScope
	}
	w := &localWindow{scope: scope, revision: revision, before: make(map[string][]byte)}
	read := func(prefix string, names map[string]bool, dst *[]SnapshotRecord) error {
		for key := range names {
			raw, err := db.Read([]byte(prefix + key))
			if errors.Is(err, indexer.ErrKeyNotFound) {
				w.before[prefix+key] = nil
				continue
			}
			if err != nil {
				return err
			}
			w.before[prefix+key] = bytes.Clone(raw)
			*dst = append(*dst, SnapshotRecord{Key: key, Value: bytes.Clone(raw)})
		}
		sort.Slice(*dst, func(i, j int) bool { return (*dst)[i].Key < (*dst)[j].Key })
		return nil
	}
	if err := read("rgb11-"+scope+"-", keys, &s.ProjectionRecords); err != nil {
		return err
	}
	if err := read("rgb11-engine-"+scope+"-", requests, &s.EngineRecords); err != nil {
		return err
	}
	s.window = w
	return validateEngineSnapshot(s.EngineRecords)
}

// CheckWindow runs inside the commit gate. New keys outside the original
// read set must be absent, or contain exactly the same immutable bytes.
func (s *RGB11WalletSnapshot) CheckWindow(db indexer.KVDB, scope string, revision uint64, next *RGB11WalletSnapshot) error {
	w := s.window
	if !s.WindowMatches(scope, revision) {
		return ErrLocalSnapshotChanged
	}
	check := func(key string, want []byte, insert bool) error {
		raw, err := db.Read([]byte(key))
		if errors.Is(err, indexer.ErrKeyNotFound) {
			if insert || want == nil {
				return nil
			}
			return ErrLocalSnapshotChanged
		}
		if err != nil {
			return err
		}
		if want == nil || !bytes.Equal(raw, want) {
			return ErrLocalSnapshotChanged
		}
		return nil
	}
	for key, want := range w.before {
		if err := check(key, want, false); err != nil {
			return err
		}
	}
	for prefix, rows := range map[string][]SnapshotRecord{"rgb11-" + scope + "-": next.ProjectionRecords, "rgb11-engine-" + scope + "-": next.EngineRecords} {
		for _, row := range rows {
			if _, ok := w.before[prefix+row.Key]; !ok {
				if err := check(prefix+row.Key, row.Value, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// StageLocalChanges uses the very same preimage as the later gated CAS.
// Absence from a window never means deletion outside that window.
func (s *ProjectionStore) StageLocalChanges(batch indexer.WriteBatch, engine *EngineStore, before, next *RGB11WalletSnapshot, retained map[string][]byte) error {
	ep, err := engine.snapshotPrefix()
	if err != nil {
		return err
	}
	pp, err := s.snapshotPrefix()
	if err != nil {
		return err
	}
	if err = validateEngineSnapshot(next.EngineRecords); err != nil {
		return err
	}
	stage := func(prefix []byte, old, updated []SnapshotRecord, protected map[string][]byte) error {
		existing := make(map[string][]byte, len(old))
		for _, row := range old {
			existing[string(prefix)+row.Key] = row.Value
		}
		return stageRecordDiff(batch, prefix, updated, protected, existing)
	}
	if err := stage(ep, before.EngineRecords, next.EngineRecords, nil); err != nil {
		return err
	}
	return stage(pp, before.ProjectionRecords, next.ProjectionRecords, retained)
}

func ReadReceiveKey(raw []byte) (*ReceiveKey, error) {
	var key ReceiveKey
	if err := decode(raw, &key); err != nil {
		return nil, err
	}
	return &key, nil
}
func SameFrozen(before, next *LocalProjection) bool {
	return sameLocalRecords(before.Frozen, next.Frozen)
}
