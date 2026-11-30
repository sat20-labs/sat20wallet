package dkvs

import (
	"crypto/sha256"
	"errors"
	"strings"
	"sync"

	indexer "github.com/sat20-labs/indexer/common"
)

var ErrReplicaNotReady = errors.New("DKVS subscription has not completed initial synchronization")

// ReplicaStore owns confirmed current records, source-local ActiveMeta and
// the RequestID-keyed durable outbox. It stores no deletion history.
type ReplicaStore struct {
	db indexer.KVDB
}

type batchWriter interface {
	Put(key, value []byte) error
	Delete(key []byte) error
}

type OutboxOrigin struct {
	Key        string
	Domain     string
	Generation uint64
}

func NewReplicaStore(db indexer.KVDB) *ReplicaStore {
	return &ReplicaStore{db: db}
}

// This is only a process-local invalidation token, never a database index.
// Stripes bound memory; a collision can invalidate an unrelated snapshot
// but cannot make an old snapshot current. No lock is held over I/O.
type outboxRevision struct {
	mu      sync.Mutex
	version uint64
	writers int
}

var outboxRevisions [64]outboxRevision

func outboxRevisionFor(namespace string) *outboxRevision {
	h := sha256.Sum256([]byte(strings.TrimSpace(namespace)))
	return &outboxRevisions[int(h[0])%len(outboxRevisions)]
}

func beginOutboxMutation(namespace string) func() {
	r := outboxRevisionFor(namespace)
	r.mu.Lock()
	r.version++
	r.writers++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.writers--
		r.mu.Unlock()
	}
}

// OutboxVersion can validate a short-lived snapshot only while no durable
// outbox mutation is in progress on its stripe.
func (s *ReplicaStore) OutboxVersion(namespace string) (uint64, bool) {
	r := outboxRevisionFor(namespace)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.version, r.writers == 0
}
