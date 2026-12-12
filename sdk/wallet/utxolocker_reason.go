package wallet

import (
	"time"
)

// SetLockReason atomically creates or updates a persistent UTXO lock. It is
// used by RGB11 receivers to move a carrier from pending-rgb (mempool) to rgb
// (confirmed) without an unlock window in which ordinary coin selection could
// consume the output.
func (p *UtxoLocker) SetLockReason(utxo, reason string) error {
	if p == nil || utxo == "" || reason == "" {
		return nil
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	if rgb11CarrierLockReason(reason) && p.retiredRGB11CarrierLocked(utxo) {
		return nil
	}
	locked := cloneLockedUtxo(p.lockmap[utxo])
	if locked == nil {
		locked = &LockedUtxo{LockedTime: time.Now().Unix()}
	}
	if rgb11CarrierLockReason(reason) && locked.Reason != "" && !rgb11CarrierLockReason(locked.Reason) {
		if locked.RGB11CarrierReason == reason {
			return nil
		}
		locked.RGB11CarrierReason = reason
		return p.persistReservationChangesLocked(map[string]*LockedUtxo{utxo: locked}, nil)
	}
	if locked.Reason == reason {
		return nil
	}
	locked.Reason = reason
	return p.persistReservationChangesLocked(map[string]*LockedUtxo{utxo: locked}, nil)
}
