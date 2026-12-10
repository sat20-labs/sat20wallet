package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sort"
	"strings"

	corewallet "github.com/sat20-labs/rgb11/wallet"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// rgb11SnapshotConsumerInput is a wallet-side index of a typed core report;
// it is not parsed from RGB wire fields in this package.
type rgb11SnapshotConsumerInput struct {
	ConsignmentHash     string
	ContractID          string
	WitnessTxID         string
	InputOperationID    string
	AssignmentType      uint32
	AssignmentIndex     uint32
	ConsumerOperationID string
	WitnessState        uint8
}

// No live proof or journal can ask for an index in this scope. Require every
// receive and receipt allocation to be positively matched to retained history;
// if any local reference is ambiguous, use the ordinary full validation.
func (p *rgb11Manager) rgb11PureHistoryObjects(snapshot *RGB11WalletSnapshot, historyOnly map[string]bool,
	transfers []*rgb11wallet.TransferState, receipts map[string]*rgb11wallet.ValidationReceipt,
	objects map[string][]byte) map[string]bool {
	if len(historyOnly) == 0 || len(historyOnly) != len(transfers) || len(receipts) != len(transfers) ||
		len(snapshot.EngineRecords) != len(transfers) {
		return nil
	}
	skipped := make(map[string]bool, len(transfers))
	requests := make(map[string]*rgb11wallet.TransferState, len(transfers))
	contracts := make(map[string]string)
	for _, state := range transfers {
		hash := state.ConsignmentHash
		receipt := receipts[hash]
		if state.Direction != "receive" || state.Status != "settled" || !historyOnly[state.TransferID] ||
			len(state.InputOutPoints) != 0 || state.ReceiveRequestID == "" || requests[state.ReceiveRequestID] != nil ||
			len(objects[hash]) == 0 || skipped[hash] || receipt == nil || len(receipt.Allocations) != len(state.OutputOutPoints) {
			return nil
		}
		points := make(map[string]bool, len(state.OutputOutPoints))
		for _, point := range state.OutputOutPoints {
			points[point] = true
		}
		for _, allocation := range receipt.Allocations {
			if allocation.AssetName != state.Asset.Name || !points[allocation.OutPoint] {
				return nil
			}
			delete(points, allocation.OutPoint)
		}
		skipped[hash] = true
		requests[state.ReceiveRequestID] = state
		digest := sha256.Sum256([]byte(receipt.ContractID))
		contracts[hex.EncodeToString(digest[:])] = hash
	}
	for _, record := range snapshot.EngineRecords {
		request, err := corewallet.DecodeReceiveRequest(record.Value)
		if err != nil || request == nil {
			return nil
		}
		state := requests[request.RequestID]
		if state == nil || state.TransferID != request.TransferID || state.ConsignmentHash != request.ObjectHash {
			return nil
		}
	}
	contractObjects := make(map[string]bool)
	for _, record := range snapshot.ProjectionRecords {
		switch {
		case strings.HasPrefix(record.Key, "prepared-receive-"), strings.HasPrefix(record.Key, "receive-reservation-"):
			return nil
		case strings.HasPrefix(record.Key, "contract-object-"):
			// Only the derived witness-free genesis can accompany this scope;
			// keep its original eager validation even when it matches exactly.
			hash := string(record.Value)
			history := contracts[strings.TrimPrefix(record.Key, "contract-object-")]
			if history == "" || skipped[hash] {
				return nil
			}
			genesis, _, err := rgb11ContractFromValidatedHistory(objects[history], receipts[history].ContractID)
			if err != nil || !bytes.Equal(genesis, objects[hash]) {
				return nil
			}
			contractObjects[hash] = true
		}
	}
	for hash := range objects {
		if !skipped[hash] && !contractObjects[hash] {
			return nil
		}
	}
	reservations, err := p.loadRGB11Reservations()
	if err != nil {
		return nil
	}
	oldOwners := make(map[string]bool)
	seen := make(map[string]bool)
	for _, row := range reservations {
		state := requests[row.RequestID]
		if row.Status != RS_CONFIRMED || row.State == nil || state == nil || seen[row.RequestID] ||
			row.State.Direction != "receive" || row.State.Status != "settled" ||
			row.State.TransferID != state.TransferID || row.State.ReceiveRequestID != state.ReceiveRequestID ||
			row.State.ConsignmentHash != state.ConsignmentHash || row.State.WitnessTxID != state.WitnessTxID ||
			len(row.State.InputOutPoints) != 0 || !slices.Equal(row.State.OutputOutPoints, state.OutputOutPoints) ||
			(row.LockOutpoint != "" && !slices.Contains(state.OutputOutPoints, row.LockOutpoint)) {
			return nil
		}
		seen[row.RequestID] = true
		if row.LockOwner != "" {
			oldOwners[row.LockOwner] = true
		}
	}
	locks, err := p.utxoLockerL1.lockedUtxoSnapshot(true)
	if err != nil {
		return nil
	}
	for _, lock := range locks {
		if lock != nil && oldOwners[lock.ReservationID] {
			return nil
		}
	}
	for _, state := range transfers {
		for _, point := range state.OutputOutPoints {
			if lock := locks[point]; lock != nil && (lock.ReservationID != "" || isRGB11CarrierLock(lock)) {
				return nil
			}
		}
	}
	return skipped
}

// rgb11SnapshotConsignmentConsumers asks core to validate each complete
// historical graph against fresh Bitcoin evidence. Invalid/unresolved objects
// contribute no consumer edges; if an outpoint is positively reported spent
// by one of them, the caller will fail closed because no validated edge binds
// that spender to the exact input Opout.
func rgb11SnapshotConsignmentConsumers(ctx context.Context, validator *rgb11wallet.RGB11ConsensusValidator,
	evidence rgb11wallet.BitcoinEvidenceProvider, objects map[string][]byte) (
	[]rgb11SnapshotConsumerInput, map[string]*rgb11wallet.HistoricalValidation, error) {
	return rgb11SnapshotConsumersExcept(ctx, validator, evidence, objects, nil)
}

func rgb11SnapshotConsumersExcept(ctx context.Context, validator *rgb11wallet.RGB11ConsensusValidator,
	evidence rgb11wallet.BitcoinEvidenceProvider, objects map[string][]byte, skipHistory map[string]bool) (
	[]rgb11SnapshotConsumerInput, map[string]*rgb11wallet.HistoricalValidation, error) {
	if validator == nil || evidence == nil {
		return nil, nil, rgb11wallet.ErrConsensusValidatorUnavailable
	}
	consumers := make([]rgb11SnapshotConsumerInput, 0)
	validated := make(map[string]*rgb11wallet.HistoricalValidation)
	for objectHash, raw := range objects {
		digest := sha256.Sum256(raw)
		if objectHash != hex.EncodeToString(digest[:]) {
			return nil, nil, rgb11wallet.ErrInvalidProof
		}
		if skipHistory[objectHash] {
			continue // a history-only object still has to match its content hash
		}
		report, err := validator.ValidateHistoricalConsignmentReport(ctx, raw, evidence)
		if err != nil {
			continue
		}
		validated[objectHash] = report
		for _, edge := range report.Consumers {
			consumers = append(consumers, rgb11SnapshotConsumerInput{
				ConsignmentHash: edge.ConsignmentHash, ContractID: edge.ContractID,
				WitnessTxID: edge.WitnessTxID, InputOperationID: edge.InputOperationID,
				AssignmentType: edge.AssignmentType, AssignmentIndex: edge.AssignmentIndex,
				ConsumerOperationID: edge.ConsumerOperationID, WitnessState: edge.WitnessState,
			})
		}
	}
	sort.Slice(consumers, func(i, j int) bool {
		left, right := consumers[i], consumers[j]
		if left.ContractID != right.ContractID {
			return left.ContractID < right.ContractID
		}
		if left.InputOperationID != right.InputOperationID {
			return left.InputOperationID < right.InputOperationID
		}
		if left.AssignmentType != right.AssignmentType {
			return left.AssignmentType < right.AssignmentType
		}
		if left.AssignmentIndex != right.AssignmentIndex {
			return left.AssignmentIndex < right.AssignmentIndex
		}
		if left.ConsumerOperationID != right.ConsumerOperationID {
			return left.ConsumerOperationID < right.ConsumerOperationID
		}
		if left.WitnessTxID != right.WitnessTxID {
			return left.WitnessTxID < right.WitnessTxID
		}
		return left.ConsignmentHash < right.ConsignmentHash
	})
	return consumers, validated, nil
}
