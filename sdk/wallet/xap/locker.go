package xap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"io"
	"sort"
	"sync"

	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// LocalStore is the existing wallet KVDB adapter. Missing means (nil, nil),
// never a swallowed read error. Save atomically replaces one complete value.
type LocalStore interface {
	Load(string) ([]byte, error)
	Save(string, []byte) error
}

type LockerScope struct {
	Wallet   string `json:"wallet"`
	Account  uint32 `json:"account"`
	Network  string `json:"network"`
	Universe string `json:"universe"`
}

// LockReservation stores public lock metadata only. All records have already
// been exposed; there is deliberately no draft-release or packet-storage API.
type LockReservation struct {
	ReservationID string   `json:"reservation_id"`
	Reason        string   `json:"reason"`
	Inputs        []string `json:"inputs"`
	Chain         uint32   `json:"chain"`
	Expiry        uint64   `json:"expiry"`
	Exported      bool     `json:"exported"`
}

type LockSnapshot struct {
	Scope        LockerScope       `json:"scope"`
	Ready        bool              `json:"ready"`
	View         indexapi.View     `json:"view"`
	Reservations []LockReservation `json:"reservations"`
	// Active includes unresolved reservations: it means blocked, not proven valid.
	Active       map[string]bool `json:"active"`
	Unresolved   []string        `json:"unresolved"`
	LockedInputs []string        `json:"locked_inputs"`
}

// SUTXOLocker requires a single SDK writer per scope. Its mutex does not
// coordinate different SDK processes or browser workers sharing the KVDB.
type SUTXOLocker struct {
	mu       sync.Mutex
	store    LocalStore
	scope    LockerScope
	key      string
	records  []LockReservation
	snapshot LockSnapshot
}

var ErrSUTXOLocked = errors.New("XAP sUTXO is reserved")

func NewSUTXOLocker(store LocalStore, scope LockerScope) (*SUTXOLocker, error) {
	if store == nil || scope.Network == "" || scope.Account >= 1<<31 {
		return nil, indexapi.ErrRequest
	}
	wallet, err := indexapi.ParseID(scope.Wallet)
	if err != nil {
		return nil, err
	}
	universe, err := indexapi.ParseID(scope.Universe)
	if err != nil {
		return nil, err
	}
	if wallet == ([32]byte{}) || universe == ([32]byte{}) {
		return nil, indexapi.ErrRequest
	}
	var key bytes.Buffer
	key.Write(wallet[:])
	_ = binary.Write(&key, binary.BigEndian, scope.Account)
	_ = binary.Write(&key, binary.BigEndian, uint64(len(scope.Network)))
	key.WriteString(scope.Network)
	key.Write(universe[:])
	l := &SUTXOLocker{store: store, scope: scope, key: "xap-lock:" + indexapi.Hex(sha256.Sum256(key.Bytes()))}
	raw, err := store.Load(l.key)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		d := gob.NewDecoder(bytes.NewReader(raw))
		if err = d.Decode(&l.records); err != nil {
			return nil, err
		}
		var extra any
		if d.Decode(&extra) != io.EOF {
			return nil, indexapi.ErrRequest
		}
		seen := make(map[string]bool)
		for _, r := range l.records {
			if err = validateLock(r); err != nil {
				return nil, err
			}
			if seen[r.ReservationID] {
				return nil, indexapi.ErrRequest
			}
			seen[r.ReservationID] = true
		}
	}
	l.snapshot = LockSnapshot{Reservations: cloneLocks(l.records)}
	// Until a consistent view is available, conservatively block every saved input.
	blocked := make(map[string]bool)
	for _, r := range l.records {
		for _, id := range r.Inputs {
			blocked[id] = true
		}
	}
	for id := range blocked {
		l.snapshot.LockedInputs = append(l.snapshot.LockedInputs, id)
	}
	sort.Strings(l.snapshot.LockedInputs)
	return l, nil
}

func validateLock(r LockReservation) error {
	if _, err := indexapi.ParseID(r.ReservationID); err != nil {
		return err
	}
	if r.Reason != "psxt_offer" || !r.Exported || !indexapi.ValidChain(r.Chain) || len(r.Inputs) == 0 || r.Expiry > asset.MaxDeployHeight {
		return indexapi.ErrRequest
	}
	seen := make(map[string]bool)
	for _, id := range r.Inputs {
		p, err := indexapi.ParseOutPoint(id)
		if err != nil || p.String() != id || seen[id] {
			return indexapi.ErrRequest
		}
		seen[id] = true
	}
	return nil
}

func cloneLocks(rs []LockReservation) []LockReservation {
	out := append([]LockReservation(nil), rs...)
	for i := range out {
		out[i].Inputs = append([]string(nil), out[i].Inputs...)
	}
	return out
}

// Snapshot is a deep copy, valid only at its explicit View, not a claim about
// the current remote tip. Call Reconcile before selecting or using inputs.
func (l *SUTXOLocker) Snapshot() LockSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.snapshotLocked()
}
func (l *SUTXOLocker) snapshotLocked() LockSnapshot {
	s := l.snapshot
	s.Scope = l.scope
	s.View.Chains = append([]indexapi.ChainView(nil), s.View.Chains...)
	s.Reservations = cloneLocks(l.records)
	s.LockedInputs = append([]string(nil), s.LockedInputs...)
	s.Unresolved = append([]string(nil), s.Unresolved...)
	s.Active = make(map[string]bool, len(l.snapshot.Active))
	for k, v := range l.snapshot.Active {
		s.Active[k] = v
	}
	return s
}

func (l *SUTXOLocker) Reconcile(ctx context.Context, c *IndexClient) (LockSnapshot, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err := l.reconcileLocked(ctx, c, nil, nil)
	return l.snapshotLocked(), err
}

// Even inactive exported records are reconsidered: a reorg can revive several
// conflicting offers. Their union blocks selection; none is silently canceled.
func (l *SUTXOLocker) reconcileLocked(ctx context.Context, c *IndexClient, expected *indexapi.View, extra []string) (map[string]indexapi.SUTXO, error) {
	l.snapshot.Ready = false
	q, s, err := c.pin(ctx, indexapi.Query{Scope: indexapi.Live, ExpectedView: expected})
	if err != nil {
		return nil, err
	}
	if s.Identity.Universe != l.scope.Universe {
		return nil, indexapi.ErrInstance
	}
	ids := make(map[string]bool)
	for _, r := range l.records {
		for _, id := range r.Inputs {
			ids[id] = true
		}
	}
	for _, id := range extra {
		ids[id] = true
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	known := make(map[string]indexapi.SUTXO, len(ids))
	for start := 0; start < len(ordered); start += indexapi.MaxItems {
		end := start + indexapi.MaxItems
		if end > len(ordered) {
			end = len(ordered)
		}
		response, e := c.SUTXOs(ctx, indexapi.IDsRequest{Query: q, IDs: ordered[start:end]})
		if e != nil {
			return nil, e
		}
		for _, item := range response.Items {
			// SUTXOs already validates that an item error is exactly NotFound.
			// A missing historical input blocks its basket, not unrelated assets.
			if item.Error != nil {
				continue
			}
			if item.SUTXO == nil {
				return nil, indexapi.ErrRequest
			}
			known[item.ID] = *item.SUTXO
		}
	}
	var unresolved []string
	active := make(map[string]bool, len(l.records))
	blocked := make(map[string]bool)
	for _, r := range l.records {
		tip, ok := q.ExpectedView.Tip(r.Chain)
		if !ok || tip.Height < 0 {
			return nil, indexapi.ErrNotReady
		}
		live := r.Expiry == 0 || uint64(tip.Height) <= r.Expiry
		missing := false
		for _, id := range r.Inputs {
			coin, found := known[id]
			if !found {
				missing = true
			}
			if coin.Spent {
				live = false
			}
		}
		// Unknown overrides both expiration and consumption of other inputs.
		if missing {
			live = true
			unresolved = append(unresolved, r.ReservationID)
		}
		active[r.ReservationID] = live
		if live {
			for _, id := range r.Inputs {
				blocked[id] = true
			}
		}
	}
	if err = c.current(ctx, *q.ExpectedView); err != nil {
		return nil, err
	}
	locked := make([]string, 0, len(blocked))
	for id := range blocked {
		locked = append(locked, id)
	}
	sort.Strings(locked)
	l.snapshot = LockSnapshot{Ready: true, View: *q.ExpectedView, Active: active, Unresolved: unresolved, LockedInputs: locked}
	return known, nil
}

// CreatePSXT verifies through the existing low-level API and commits the whole
// input basket before returning bytes. Save-success/response-loss remains a
// reservation, not permission to automatically release an exported offer.
func (l *SUTXOLocker) CreatePSXT(ctx context.Context, c *IndexClient, r PSXTOfferRequest, n CompactNetwork, p *txcore.Prover, v *txcore.Verifier) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.snapshot.Ready = false
	q, s, err := c.pin(ctx, r.Query)
	if err != nil {
		return nil, err
	}
	if q.Scope != indexapi.Live || s.Identity.Universe != l.scope.Universe {
		return nil, indexapi.ErrRequest
	}
	r.Query = q
	packet, err := c.CreatePSXT(ctx, r, n, p, v)
	if err != nil {
		return nil, err
	}
	// Derive the reserved basket from the verified packet, not mutable caller data.
	offer, err := txcore.DecodePSXTOffer(packet, n.Budget)
	if err != nil {
		return nil, err
	}
	av, body, err := c.psxtMakerView(ctx, q, offer, n)
	if err != nil {
		return nil, err
	}
	record := LockReservation{ReservationID: indexapi.Hex(sha256.Sum256(packet)), Reason: "psxt_offer", Chain: offer.Context.Chain, Expiry: offer.Expiry, Exported: true}
	for _, in := range body.Inputs {
		id, _, resolveErr := av.ResolveInput(in.ID)
		if resolveErr != nil {
			return nil, resolveErr
		}
		record.Inputs = append(record.Inputs, id.String())
	}
	if err = validateLock(record); err != nil {
		return nil, err
	}
	known, err := l.reconcileLocked(ctx, c, q.ExpectedView, record.Inputs)
	if err != nil {
		return nil, err
	}
	blocked := make(map[string]bool, len(l.snapshot.LockedInputs))
	for _, id := range l.snapshot.LockedInputs {
		blocked[id] = true
	}
	for _, id := range record.Inputs {
		if _, found := known[id]; !found {
			return nil, indexapi.ErrNotReady
		}
		if blocked[id] {
			return nil, ErrSUTXOLocked
		}
		if known[id].Spent {
			return nil, ErrPersonalSpent
		}
		if !known[id].Spendable {
			return nil, ErrPersonalImmature
		}
	}
	for _, old := range l.records {
		if old.ReservationID == record.ReservationID {
			return nil, ErrSUTXOLocked
		}
	}
	records := append(cloneLocks(l.records), record)
	var raw bytes.Buffer
	if err = gob.NewEncoder(&raw).Encode(records); err != nil {
		return nil, err
	}
	if err = l.store.Save(l.key, raw.Bytes()); err != nil {
		l.snapshot.Ready = false
		return nil, err
	}
	l.records = records
	l.snapshot.Active[record.ReservationID] = true
	for _, id := range record.Inputs {
		l.snapshot.LockedInputs = append(l.snapshot.LockedInputs, id)
	}
	sort.Strings(l.snapshot.LockedInputs)
	return packet, nil
}
