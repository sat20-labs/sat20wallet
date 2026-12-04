package rgb11wallet

import (
	"bytes"
	"strings"
)

// SelectIdenticalWitnessRecovery accepts just one kind of concurrent change:
// two complete copies of the same business operation differ in whether that
// exact witness has settled. It returns an already supplied image, never a
// union of backup material. The caller must still verify settlement on chain.
func SelectIdenticalWitnessRecovery(local, remote *RecoveryPackage) (useRemote bool, witness *PendingTransfer, ok bool) {
	if local == nil || remote == nil || local.WalletID != remote.WalletID || local.AccountIndex != remote.AccountIndex ||
		local.EngineBuildID != remote.EngineBuildID || len(local.EngineRecords) != len(remote.EngineRecords) ||
		len(local.ProjectionRecords) != len(remote.ProjectionRecords) {
		return false, nil, false
	}
	for i, left := range local.EngineRecords {
		right := remote.EngineRecords[i]
		if left.Key != right.Key || !bytes.Equal(left.Value, right.Value) {
			return false, nil, false
		}
	}
	confirmed := make(map[string]*PendingTransfer)
	transferChanges := make(map[string]bool)
	chosenTxID := ""
	for i, left := range local.ProjectionRecords {
		right := remote.ProjectionRecords[i]
		if left.Key != right.Key {
			return false, nil, false
		}
		if bytes.Equal(left.Value, right.Value) {
			continue
		}
		switch {
		case strings.HasPrefix(left.Key, "pending-"):
			var l, r PendingTransfer
			if decode(left.Value, &l) != nil || decode(right.Value, &r) != nil ||
				l.State.TransferID == "" || left.Key != "pending-"+l.State.TransferID ||
				!sameReconciledStatus(l.State, r.State) || len(l.SignedTx) == 0 ||
				!bytes.Equal(l.SignedTx, r.SignedTx) || len(l.SignedPSBT) == 0 ||
				!bytes.Equal(l.SignedPSBT, r.SignedPSBT) ||
				l.ChannelSend != nil || r.ChannelSend != nil ||
				l.RecipientObjectHash == "" || l.RecipientObjectHash != r.RecipientObjectHash ||
				l.RecipientObjectHash != l.State.ConsignmentHash || r.RecipientObjectHash != r.State.ConsignmentHash {
				return false, nil, false
			}
			source := &l
			remoteSettled := r.State.Status == "settled"
			if remoteSettled {
				source = &r
			}
			if chosenTxID != "" && (chosenTxID != source.State.WitnessTxID || useRemote != remoteSettled ||
				!bytes.Equal(witness.SignedTx, source.SignedTx) || !bytes.Equal(witness.SignedPSBT, source.SignedPSBT)) {
				return false, nil, false
			}
			chosenTxID, useRemote, witness = source.State.WitnessTxID, remoteSettled, source
			confirmed[source.State.TransferID] = source
			l, r = recoveryPendingForCompare(l), recoveryPendingForCompare(r)
			lRaw, lErr := encode(&l)
			rRaw, rErr := encode(&r)
			if lErr != nil || rErr != nil || !bytes.Equal(lRaw, rRaw) {
				return false, nil, false
			}
		case strings.HasPrefix(left.Key, "transfer-"):
			var l, r TransferState
			if decode(left.Value, &l) != nil || decode(right.Value, &r) != nil ||
				l.TransferID == "" || left.Key != "transfer-"+l.TransferID || !sameReconciledStatus(l, r) {
				return false, nil, false
			}
			transferChanges[l.TransferID] = r.Status == "settled"
		default:
			// Includes committed consignment, receipt, exact Opout/assignment,
			// output amount, ownership and all unrelated backup records.
			return false, nil, false
		}
	}
	for id, remoteSettled := range transferChanges {
		if confirmed[id] == nil || remoteSettled != useRemote {
			return false, nil, false
		}
	}
	if witness == nil {
		return false, nil, false
	}
	// A batch is one signed witness. Do not combine different partial
	// settlement decisions for its participants.
	for _, id := range witness.State.BatchTransferIDs {
		if confirmed[id] == nil {
			return false, nil, false
		}
	}
	return useRemote, witness, true
}

func sameReconciledStatus(left, right TransferState) bool {
	if left.Direction != "send" || right.Direction != "send" ||
		left.WitnessTxID == "" || left.WitnessTxID != right.WitnessTxID ||
		left.RejectReason != "" || right.RejectReason != "" {
		return false
	}
	observable := func(status string) bool { return status == "pending" || status == "broadcast" }
	if !(left.Status == "settled" && observable(right.Status) || right.Status == "settled" && observable(left.Status)) {
		return false
	}
	left, right = recoveryTerminalTransfer(left), recoveryTerminalTransfer(right)
	left.Status, right.Status = "settled", "settled"
	l, lErr := encode(&left)
	r, rErr := encode(&right)
	return lErr == nil && rErr == nil && bytes.Equal(l, r)
}

func recoveryPendingForCompare(pending PendingTransfer) PendingTransfer {
	pending.State.Status = "settled"
	return recoveryPendingMaterial(pending)
}
