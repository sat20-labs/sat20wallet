package wallet

import (
	"reflect"
	"time"

	db "github.com/sat20-labs/indexer/common"
)

// The UI only needs the most recent pending or broadcast ID for each payer.
// Store neither transaction material nor operation history in this index.
type operationAutopayLogKey struct{ network, payer, contract string }
type operationAutopayLogRef struct {
	id string
	at int64
}
type operationAutopayLogRefs struct{ pending, broadcast operationAutopayLogRef }
type operationAutopayLogIndex struct {
	source  db.KVDB
	prefix  string
	epoch   uint64
	expires time.Time
	refs    map[operationAutopayLogKey]operationAutopayLogRefs
}

func newestAutopayLog(old operationAutopayLogRef, record *OperationLogRecord) operationAutopayLogRef {
	if record.UpdatedAt > old.at || record.UpdatedAt == old.at && record.ID > old.id || old.id == "" {
		return operationAutopayLogRef{id: record.ID, at: record.UpdatedAt}
	}
	return old
}

func (p *Manager) findAutopayLogForView(contract, payer string) (*OperationLogRecord, error) {
	m := p.operationLogManager()
	if m == nil || m.db == nil {
		return nil, nil
	}
	operationLogMu.Lock()
	defer operationLogMu.Unlock()
	cached := &p.accountAutopayLogIndex
	prefix := string(operationLogRecordPrefix())
	now := time.Now()
	sourceType := reflect.TypeOf(m.db)
	sameDB := sourceType != nil && sourceType.Comparable() && cached.source == m.db
	if !sameDB || cached.prefix != prefix || cached.epoch != operationAutopayLogEpoch || !now.Before(cached.expires) {
		refs := make(map[operationAutopayLogKey]operationAutopayLogRefs)
		err := m.db.BatchRead([]byte(prefix), false, func(_, value []byte) error {
			var record OperationLogRecord
			if err := DecodeFromBytes(value, &record); err != nil || record.Action != "account_autopay_fund" {
				return nil
			}
			key := operationAutopayLogKey{record.Parameters["network"], record.Parameters["payer"], record.Parameters["contract"]}
			ref := refs[key]
			if accountAutopayLogPending(&record) {
				ref.pending = newestAutopayLog(ref.pending, &record)
			}
			if record.TxID != "" {
				ref.broadcast = newestAutopayLog(ref.broadcast, &record)
			}
			refs[key] = ref
			return nil
		})
		if err != nil {
			return nil, err
		}
		// In-process writes are visible immediately. The horizon picks up
		// changes from another process; payment operations never use this view index.
		*cached = operationAutopayLogIndex{m.db, prefix, operationAutopayLogEpoch, now.Add(time.Minute), refs}
	}
	refs := cached.refs[operationAutopayLogKey{_chain, payer, contract}]
	id := refs.pending.id
	if id == "" {
		id = refs.broadcast.id
	}
	return m.getLocked(id)
}
