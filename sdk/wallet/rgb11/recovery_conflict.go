package rgb11wallet

import (
	"bytes"
	"maps"
	"strings"

	"github.com/sat20-labs/rgb11/invoicing"
	corewallet "github.com/sat20-labs/rgb11/wallet"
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

// Direct creates a synthetic witness request on each device. Only its random
// ID and local clock can differ. Keep the complete published request, never
// transplant a seal or a user-created invoice between devices.
func directRequest(state *TransferState, records map[string]SnapshotRecord) *corewallet.ReceiveRequest {
	if state.Direction != "receive" || !state.AddressMode || !state.SyntheticInvoiceRemoved ||
		state.TransportMode != "address-dkvs" || state.Invoice != "" || len(state.OutputOutPoints) != 1 ||
		(state.Status != "settled" && state.Status != "pending" && state.Status != "awaiting_broadcast") {
		return nil
	}
	req, err := corewallet.DecodeReceiveRequest(records["wallet/receive/"+state.ReceiveRequestID].Value)
	if err != nil || req.Mode != corewallet.ReceiveWitness || req.RequestID != state.ReceiveRequestID ||
		req.RecipientID != state.ReceiverAccountID || req.TransferID != state.TransferID ||
		req.ObjectHash != state.ConsignmentHash || req.WitnessTxID != "" && req.WitnessTxID != state.WitnessTxID {
		return nil
	}
	return req
}

// Align comparison maps only. Keep the remote request, transfer and any
// pre-broadcast reference together, after matching all nonlocal fields.
func alignDirectRequests(local, remote, left, right map[string]SnapshotRecord) {
	for key, row := range local {
		other, exists := remote[key]
		if !exists || !strings.HasPrefix(key, "transfer-") || bytes.Equal(row.Value, other.Value) {
			continue
		}
		var a, b TransferState
		if decode(row.Value, &a) != nil || decode(other.Value, &b) != nil || a.ReceiveRequestID == b.ReceiveRequestID {
			continue
		}
		l, r := directRequest(&a, left), directRequest(&b, right)
		if l == nil || r == nil {
			continue
		}
		a.ReceiveRequestID, a.Expiry, a.RelayExpiry = b.ReceiveRequestID, b.Expiry, b.RelayExpiry
		raw, err := encode(&a)
		if err != nil || !bytes.Equal(raw, other.Value) {
			continue
		}
		invoice, err := invoicing.Parse(l.Invoice)
		if err != nil || invoice.Expiry == nil || *invoice.Expiry != l.Expiry {
			continue
		}
		invoice.Expiry = &r.Expiry
		old := l.RequestID
		l.RequestID, l.CreatedAt, l.Expiry, l.Invoice = r.RequestID, r.CreatedAt, r.Expiry, invoice.String()
		requestKey := "wallet/receive/" + r.RequestID
		raw, err = corewallet.EncodeReceiveRequest(l)
		if _, exists := left[requestKey]; exists || err != nil || !bytes.Equal(raw, right[requestKey].Value) {
			continue
		}
		if b.Status == "awaiting_broadcast" {
			marker := "prepared-receive-" + b.TransferID
			if string(local[marker].Value) != old || string(remote[marker].Value) != r.RequestID {
				continue
			}
			local[marker] = remote[marker]
		}
		local[key] = other
		delete(left, "wallet/receive/"+old)
		left[requestKey] = right[requestKey]
	}
}

// Only additions may be merged. Never infer a deletion or resolve a
// competing update by choosing whichever copy happened to arrive last.
func recoveryAdditions(base, side []SnapshotRecord) map[string]SnapshotRecord {
	added := mapSnapshotRecords(side)
	for _, row := range base {
		if other, ok := added[row.Key]; !ok || !bytes.Equal(row.Value, other.Value) {
			return nil
		}
		delete(added, row.Key)
	}
	return added
}

// MergeDirectRecovery admits additive, independent receipts alongside at
// most one device's sends. All three packages have already passed decoding.
// A missing or modified baseline record stays on the strict conflict path.
func MergeDirectRecovery(base, local, remote *RecoveryPackage) *RecoveryPackage {
	if base == nil || local == nil || remote == nil || local.WalletID != base.WalletID || remote.WalletID != base.WalletID ||
		local.AccountIndex != base.AccountIndex || remote.AccountIndex != base.AccountIndex {
		return nil
	}
	ours := recoveryAdditions(base.ProjectionRecords, local.ProjectionRecords)
	theirs := recoveryAdditions(base.ProjectionRecords, remote.ProjectionRecords)
	left := recoveryAdditions(base.EngineRecords, local.EngineRecords)
	right := recoveryAdditions(base.EngineRecords, remote.EngineRecords)
	if ours == nil || theirs == nil || left == nil || right == nil {
		return nil
	}
	// The same Direct receipt can include a contract new to both devices.
	// If every byte agrees after request alignment, use the published package.
	alignDirectRequests(ours, theirs, left, right)
	equal := func(a, b SnapshotRecord) bool { return bytes.Equal(a.Value, b.Value) }
	if maps.EqualFunc(ours, theirs, equal) && maps.EqualFunc(left, right, equal) {
		return remote
	}

	outputs, inputs := make(map[string]bool), make(map[string]bool)
	var sending *RecoveryPackage
	for _, side := range []*RecoveryPackage{local, remote} {
		projection, engine := theirs, right
		if side == local {
			projection, engine = ours, left
		}
		engine = maps.Clone(engine)
		proofs := make(map[string]bool)
		for key, row := range projection {
			switch {
			case strings.HasPrefix(key, "transfer-"):
				var state TransferState
				if decode(row.Value, &state) != nil || key != "transfer-"+state.TransferID || directRequest(&state, engine) == nil {
					return nil
				}
				point := state.OutputOutPoints[0]
				if state.Status == "awaiting_broadcast" {
					if string(projection["prepared-receive-"+state.TransferID].Value) != state.ReceiveRequestID {
						return nil
					}
				} else {
					var proof AllocationProof
					if decode(projection["proof-"+point+"-"+state.Asset.Name.String()].Value, &proof) != nil ||
						proof.ConsignmentHash != state.ConsignmentHash || proof.WitnessTxID != state.WitnessTxID {
						return nil
					}
					proofs[state.ConsignmentHash] = true
				}
				delete(engine, "wallet/receive/"+state.ReceiveRequestID)
				outputs[point] = true
			case strings.HasPrefix(key, "pending-"):
				var send PendingTransfer
				if sending != nil && sending != side || decode(row.Value, &send) != nil ||
					key != "pending-"+send.State.TransferID || send.State.Direction != "send" || send.ChannelSend != nil ||
					(send.State.Status != "pending" && send.State.Status != "broadcast" && send.State.Status != "settled") ||
					len(send.SignedPSBT) == 0 {
					return nil
				}
				tx, ok := recoveryWitnessTx(send.SignedTx, send.State.WitnessTxID)
				if !ok {
					return nil
				}
				sending = side
				for _, input := range tx.TxIn {
					inputs[input.PreviousOutPoint.String()] = true
				}
				for _, change := range send.LocalChanges() {
					proofs[change.ObjectHash] = true
				}
			case strings.HasPrefix(key, "prepared-receive-"):
				var state TransferState
				if decode(projection["transfer-"+strings.TrimPrefix(key, "prepared-receive-")].Value, &state) != nil ||
					state.Status != "awaiting_broadcast" || state.ReceiveRequestID != string(row.Value) {
					return nil
				}
			case strings.HasPrefix(key, "object-"), strings.HasPrefix(key, "validation-"),
				strings.HasPrefix(key, "output-"), strings.HasPrefix(key, "proof-"):
			default:
				return nil
			}
		}
		if len(engine) != 0 {
			return nil
		}
		for key, row := range projection {
			if strings.HasPrefix(key, "proof-") {
				var proof AllocationProof
				if decode(row.Value, &proof) != nil || !proofs[proof.ConsignmentHash] {
					return nil
				}
			}
		}
	}
	if len(outputs) == 0 {
		return nil
	}
	for point := range outputs {
		if inputs[point] {
			return nil
		}
	}

	for key, row := range left {
		if other, exists := right[key]; exists && !bytes.Equal(row.Value, other.Value) {
			return nil
		}
		right[key] = row
	}
	// A self-send can reveal both change and payment to the sender, but
	// only the payment to the recipient. Select an existing superset only.
	expanded := false
	for key, row := range ours {
		if other, exists := theirs[key]; exists && !bytes.Equal(row.Value, other.Value) {
			if !strings.HasPrefix(key, "validation-") {
				return nil
			}
			expanded = true
			if compatibleSelectedRecoveryRecord(row, other) == nil {
				continue
			}
			if compatibleSelectedRecoveryRecord(other, row) != nil {
				return nil
			}
		}
		theirs[key] = row
	}
	for _, row := range base.EngineRecords {
		right[row.Key] = row
	}
	for _, row := range base.ProjectionRecords {
		theirs[row.Key] = row
	}
	merged := *remote
	merged.EngineRecords, merged.ProjectionRecords = snapshotRecordValues(right), snapshotRecordValues(theirs)
	if expanded {
		// Bind each proof to the selected receipt before import revalidates it.
		var err error
		merged.ProjectionRecords, err = canonicalizeRecoveryProjectionRecords(merged.ProjectionRecords)
		if err != nil {
			return nil
		}
	}
	return &merged
}
