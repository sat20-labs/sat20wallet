package wallet

import (
	"errors"
	"fmt"
	"strings"
	"time"

	db "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// Store the height in the same batch that releases the lock. After a fork the
// original height, not the asynchronously refreshed balance, decides what
// must regain protection. The original proof remains in the RGB journal.
func (p *UtxoLocker) rgb11CarrierSpendPrefix() string {
	return GetDBKeyPrefix() + "rgb-l1-spent-" + p.network + "-"
}

// A separate revision avoids re-reading spent history on unrelated lock
// updates. The encompassing Locker revision also changes in the same batch.
func (p *UtxoLocker) carrierSpendRevisionKey() []byte {
	return []byte(GetDBKeyPrefix() + "rgb-l1-spent-revision-" + p.network)
}

func (p *UtxoLocker) readCarrierSpendRevision() (int64, error) {
	raw, err := p.db.Read(p.carrierSpendRevisionKey())
	if errors.Is(err, db.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var value int64
	err = DecodeFromBytes(raw, &value)
	return value, err
}

func (p *UtxoLocker) loadCarrierSpendHistory() (map[string]int64, error) {
	spends := make(map[string]int64)
	prefix := p.rgb11CarrierSpendPrefix()
	err := p.db.BatchRead([]byte(prefix), false, func(key, value []byte) error {
		point := strings.TrimPrefix(string(key), prefix)
		var height int64
		if point == "" || point == string(key) || DecodeFromBytes(value, &height) != nil || height <= 0 {
			return fmt.Errorf("invalid local L1 carrier spend record")
		}
		spends[point] = height
		return nil
	})
	return spends, err
}

// The caller holds the Locker mutex for the final read/modify/write. Only
// an applied Bitcoin rewind may remove this exact durable exclusion.
func (p *UtxoLocker) retiredRGB11CarrierLocked(point string) bool {
	return p.network == L1_NETWORK_BITCOIN && p.confirmedCarrierSpends[point] != 0
}

// Caller holds the Locker mutex. These are exclusions for an explicit
// candidate, not active claims/asset balances. A stale indexer can offer a
// retired coin before the monitor has observed the lag, even on startup.
func (p *UtxoLocker) confirmedL1InputSpent(point string) bool {
	return p.protectedSpent[point] != 0 || p.confirmedCarrierSpends[point] != 0
}

// Restoration of a signed historical transaction still checks the exact
// protocol, without treating an already spent ordinary input as an asset.
func (p *UtxoLocker) recordedInputProofProtocol(point string) string {
	if name := p.requiredInputProofProtocol(point); name != "" {
		return name
	}
	if p.confirmedCarrierSpends[point] != 0 {
		return "rgb11"
	}
	if p.protectedSpent[point] == 0 {
		return ""
	}
	if name := p.channelCarriers[point].protocol; name != "" {
		return name
	}
	if name := p.recordedAcceptedCarrierProtocol(point); name != "" {
		return name
	}
	return p.recordedContractCarrierProtocol(point)
}

func (p *UtxoLocker) stageRGB11CarrierSpend(batch db.WriteBatch, point string, height int64) error {
	if point == "" || height <= 0 {
		return fmt.Errorf("invalid carrier spend height")
	}
	value, err := EncodeToBytes(height)
	if err != nil {
		return err
	}
	return batch.Put([]byte(p.rgb11CarrierSpendPrefix()+point), value)
}

func (p *UtxoLocker) rewindRGB11CarrierSpends(commonHeight int64) error {
	if p == nil {
		return nil
	}
	p.mutex.Lock()
	unlock := true
	defer func() {
		if unlock {
			p.mutex.Unlock()
		}
	}()
	if err := p.reload(); err != nil {
		return err
	}
	prefix := p.rgb11CarrierSpendPrefix()
	spends, err := p.loadCarrierSpendHistory()
	if err != nil {
		return err
	}
	var restore []string
	for point, height := range spends {
		if height > commonHeight {
			restore = append(restore, point)
		}
	}
	if len(restore) == 0 {
		return nil
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	puts := make(map[string]*LockedUtxo, len(restore))
	for _, point := range restore {
		lock := cloneLockedUtxo(p.lockmap[point])
		if lock == nil {
			lock = &LockedUtxo{Reason: common.UtxoLockRGBPending, LockedTime: time.Now().Unix()}
		} else if !isRGB11CarrierLock(lock) {
			lock.RGB11CarrierReason = common.UtxoLockRGBPending
		}
		puts[point] = lock
		if err := batch.Delete([]byte(prefix + point)); err != nil {
			return err
		}
	}
	finish, err := p.stageRGB11LockRows(batch, puts, nil, true)
	if err != nil {
		return err
	}
	unlock = false // callback owns the mutex on both commit outcomes
	err = batch.Flush()
	if err == nil {
		for _, point := range restore {
			delete(p.confirmedCarrierSpends, point)
		}
	}
	finish(err == nil)
	return err
}

// The caller already refreshed the Locker before selecting monitor work.
// History remains relevant for reorg detection without fetching raw blocks
// when there are no active carriers.
func (p *UtxoLocker) hasL1CarrierSpendHistory() bool {
	if p == nil || p.db == nil {
		return false
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.loadErr != nil || len(p.confirmedCarrierSpends) != 0
}
