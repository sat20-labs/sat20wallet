package wallet

import (
	"errors"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	corewallet "github.com/sat20-labs/rgb11/wallet"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// A settled receive without local custody is retained for history and
// delivery idempotency. It has no assignment to maintain on this branch.
// Use the full validated local snapshot, including the quarantined rows.
func (p *rgb11Manager) rgb11HistoryOnlyReceives(snapshot *RGB11WalletSnapshot, view *rgb11wallet.LocalProjection) map[string]bool {
	locker := p.utxoLockerL1
	if p.accountManagementOwner().IsServerMode() || locker == nil {
		return nil
	}
	records := snapshot.ProjectionRecords
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil
	}
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil
	}
	exact := make(map[rgb11RecvRef]bool, len(proofs))
	projected := make(map[string]bool, len(proofs))
	for _, proof := range proofs {
		exact[rgb11ProofRecvRef(proof)] = true
		if rgb11ProofIsCurrent(proof) {
			projected[proof.OutPoint] = true
		}
	}
	conflicts := p.rgb11ScopeState().ReservationConflicts
	var candidates []*rgb11wallet.TransferState
	for _, receive := range transfers {
		if receive.Direction == "receive" && receive.Status == "settled" &&
			canonicalSettlementTxID(receive.WitnessTxID) && receive.ReceiveRequestID != "" &&
			len(receive.OutputOutPoints) != 0 && !view.Requests[receive.ReceiveRequestID] &&
			!slices.ContainsFunc(receive.OutputOutPoints, func(point string) bool {
				ref := rgb11RecvRef{point, receive.ConsignmentHash, receive.Asset.Name}
				return exact[ref] || view.Points[point] || conflicts[point]
			}) {
			candidates = append(candidates, receive)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	candidatePoints := make(map[string]bool)
	for _, receive := range candidates {
		for _, point := range receive.OutputOutPoints {
			candidatePoints[point] = true
		}
	}
	receipts, err := rgb11wallet.ValidationReceiptsFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil
	}
	pendings, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil
	}
	reservations, err := rgb11wallet.ReceiveReservationsFromProjectionSnapshot(records)
	if err != nil {
		return nil
	}
	held := make(map[string]bool)
	obligations := make(map[string]bool)
	sends := make(map[string]*rgb11wallet.PendingTransfer)
	for _, pending := range pendings {
		if pending.State.Direction == "send" {
			sends[pending.State.TransferID] = pending
		}
		for _, point := range rgb11PendingChangeOutpoints(pending) {
			held[point] = true
		}
	}
	for _, state := range transfers {
		var carriers map[string]bool
		if state.Direction == "send" && state.Status == "settled" &&
			slices.ContainsFunc(state.InputOutPoints, func(point string) bool { return candidatePoints[point] }) {
			// Only an authenticated, settled spend can identify a historical input as fee-only.
			// Missing or unusable signed material leaves the original replay obligation in place.
			carriers, _ = rgb11SignedCarrierInputs(sends[state.TransferID])
		}
		for _, point := range state.InputOutPoints {
			if carriers == nil || carriers[point] {
				held[point] = true
			}
		}
		if state.Status != "settled" {
			for _, point := range state.OutputOutPoints {
				held[point] = true
			}
		}
	}
	for _, reservation := range reservations {
		held[reservation.OutPoint] = true
		obligations[reservation.RequestID] = true
	}
	for _, record := range records {
		if strings.HasPrefix(record.Key, "prepared-receive-") {
			obligations[record.Key] = true
		}
	}
	witnesses := rgb11ReceiveWitnesses(transfers)
	requests := make(map[string][]byte, len(snapshot.EngineRecords))
	for _, record := range snapshot.EngineRecords {
		requests[record.Key] = record.Value
	}
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return nil
	}
	result := make(map[string]bool)
	for _, receive := range candidates {
		receipt := receipts[receive.ConsignmentHash]
		if receipt == nil || obligations[receive.ReceiveRequestID] || obligations["prepared-receive-"+receive.TransferID] {
			continue
		}
		request, err := corewallet.DecodeReceiveRequest(requests["wallet/receive/"+receive.ReceiveRequestID])
		if err != nil || request == nil || request.TransferID != receive.TransferID ||
			request.ObjectHash != receive.ConsignmentHash ||
			(request.WitnessTxID != "" && request.WitnessTxID != receive.WitnessTxID) ||
			(request.Status != corewallet.ReceiveAccepted && request.Status != corewallet.ReceiveAcknowledged &&
				request.Status != corewallet.ReceiveSettled) {
			continue
		}
		if !slices.ContainsFunc(receive.OutputOutPoints, func(point string) bool {
			parsed, err := wire.NewOutPointFromString(point)
			if err != nil || parsed.String() != point || held[point] ||
				locker.rgb11HistoryGuard(point, projected[point]) ||
				witnesses[rgb11RecvRef{point, receive.ConsignmentHash, receive.Asset.Name}] != receive.WitnessTxID {
				return true
			}
			if !slices.ContainsFunc(receipt.Allocations, func(allocation rgb11wallet.ValidatedAllocation) bool {
				return allocation.OutPoint == point && allocation.AssetName == receive.Asset.Name
			}) {
				return true
			}
			// A completed splice can still own a separate exact replay.
			_, err = p.db.Read(rgb11SpliceRecipientCompleteKey(point))
			return !errors.Is(err, indexer.ErrKeyNotFound)
		}) {
			result[receive.TransferID] = true
		}
	}
	return result
}

// Caller holds the Locker mutex. A plain marker can follow a different
// verified RGB allocation at this point. Independent RGB claims still hold.
func (locker *UtxoLocker) rgb11HistoryGuard(point string, projected bool) bool {
	protocol := rgb11wallet.Protocol
	if locker.rgbSpendPins[point] != "" || locker.confirmedCarrierSpends[point] != 0 ||
		locker.channelCarriers[point].protocol == protocol ||
		locker.recordedAcceptedCarrierProtocol(point) == protocol ||
		locker.recordedContractCarrierProtocol(point) == protocol {
		return true
	}
	if _, claimed := locker.protectedSources[string(rgb11SpliceRecipientKey(point))][point]; claimed {
		return true
	}
	if locker.recordedInputProofProtocol(point) != protocol {
		return false
	}
	row := locker.lockmap[point]
	return !projected || row == nil || !rgb11CarrierLockReason(row.Reason) ||
		row.ReservationID != "" || len(row.RGB11AddedAssignments) != 0
}
