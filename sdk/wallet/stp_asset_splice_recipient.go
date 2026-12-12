package wallet

import (
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

// Some assets need a locally recoverable destination before a splice-out
// signature can escape, independently of the channel's own settlement.
type stpSpliceRecipient interface {
	checkSpliceRecipient(*Manager, *Channel, string) error
	protectSpliceRecipient(*Manager, *SplicingReservation, *wire.MsgTx) error
	settleSpliceRecipient(*Manager, *SplicingReservation, func() error, func(indexer.WriteBatch) error) error
}

func splicingRecipientProtocol(asset *AssetName) stpSpliceRecipient {
	if asset == nil {
		return nil
	}
	recipient, _ := stpAssetProtocols.byName[asset.Protocol].(stpSpliceRecipient)
	return recipient
}

// A monitored splice has either no owner-local gate, an outstanding owner
// settlement, or an accepted result. The channel does not know its storage key.
type stpSpliceSettlementState uint8

const (
	stpSpliceUnmanaged stpSpliceSettlementState = iota
	stpSpliceWaiting
	stpSpliceReady
)

type stpMonitoredSpliceSettlement interface {
	spliceSettlementState(*Manager, *SplicingReservation) stpSpliceSettlementState
	spliceInChecksJointConfirmation(*Manager, *SplicingReservation) bool
	finishMonitoredSplice(*Manager, *SplicingReservation, func(map[string][]byte) error) (bool, error)
}

func monitoredSpliceState(p *Manager, resv *SplicingReservation) stpSpliceSettlementState {
	for _, protocol := range stpAssetProtocols.ordered {
		if owner, ok := protocol.(stpMonitoredSpliceSettlement); ok {
			if state := owner.spliceSettlementState(p, resv); state != stpSpliceUnmanaged {
				return state
			}
		}
	}
	return stpSpliceUnmanaged
}

func spliceInChecksJointConfirmation(p *Manager, resv *SplicingReservation) bool {
	if owner, ok := splicingRecipientProtocol(resv.AssetName).(stpMonitoredSpliceSettlement); ok {
		return owner.spliceInChecksJointConfirmation(p, resv)
	}
	return false
}

// Finish only owner-monitored operations here. The legacy, unmanaged
// settlement route remains responsible for its own imports and finalization.
func finishMonitoredSplice(p *Manager, resv *SplicingReservation, remaining func(map[string][]byte) error) (bool, error) {
	for _, protocol := range stpAssetProtocols.ordered {
		if owner, ok := protocol.(stpMonitoredSpliceSettlement); ok {
			if handled, err := owner.finishMonitoredSplice(p, resv, remaining); handled || err != nil {
				return handled, err
			}
		}
	}
	return false, nil
}
