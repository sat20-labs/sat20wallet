package wallet

import (
	"bytes"
	"context"

	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

const rgb11StatusBroadcastAttempted = "broadcast-attempted"

// Only real RGB transaction paths call this gate. No Bitcoin read is required
// to identify the inputs and outputs of an already-bound local witness.
func (p *rgb11Manager) requireUnquarantinedRGB11Witness(tx *wire.MsgTx) error {
	return p.checkRGB11WitnessQuarantine(tx, false)
}

func (p *rgb11Manager) checkRGB11WitnessQuarantine(tx *wire.MsgTx, locked bool) error {
	if p.coldCarrierCheckPending() {
		return fmt.Errorf("RGB carriers have not passed startup verification")
	}
	if !locked {
		release := p.beginRGB11ReservationRead()
		defer release()
	}
	view, err := p.localL1AssetView()
	if err != nil {
		return err
	}
	for _, input := range tx.TxIn {
		if point := input.PreviousOutPoint.String(); view.faults[point] != nil {
			return fmt.Errorf("%w: quarantined RGB carrier %s", ErrRGB11Inconsistent, point)
		}
	}
	txid := tx.TxHash()
	for index := range tx.TxOut {
		if point := (&wire.OutPoint{Hash: txid, Index: uint32(index)}).String(); view.faults[point] != nil {
			return fmt.Errorf("%w: quarantined RGB carrier %s", ErrRGB11Inconsistent, point)
		}
	}
	return nil
}

// This trace only reads RAM qualification and emits fixed categories.
// Raw transactions, signatures, consignments and account identities stay private.
func (p *rgb11Manager) traceRGB11Broadcast(phase, txID string, err error) {
	if p == nil || p.scopeAccount().Wallet == nil || p.accountManagementOwner() == nil {
		return
	}
	txHash := sha256.Sum256([]byte(txID))
	scopeHash := sha256.Sum256([]byte(p.rgb11ScopeKey()))
	state := p.rgb11ScopeState()
	errorKind := "none"
	switch {
	case errors.Is(err, errRGB11StaleLocal):
		errorKind = "stale-local"
	case errors.Is(err, ErrRGB11Inconsistent):
		errorKind = "inconsistent"
	case errors.Is(err, ErrDKVSPathNotSynced):
		errorKind = "account-not-synced"
	case errors.Is(err, ErrRGB11OperationScopeChanged):
		errorKind = "scope-changed"
	case err != nil:
		errorKind = "other"
	}
	Log.Debugf("RGB broadcast diagnostic: manager=%d scope=%x tx=%x phase=%s faults=%d error=%s",
		p.accountManagementOwner().debugID, scopeHash[:8], txHash[:8], phase,
		len(state.ProofFaults), errorKind)
}

// Inspect only the already-read rejected pair. No raw transaction or private
// material is logged, and validation does not sign, persist or contact a peer.
func (p *rgb11Manager) logRGB11PendingCompare(branch string,
	before, after *rgb11wallet.PendingTransfer, allowSigning bool) {
	if p == nil || before == nil || after == nil || p.accountManagementOwner() == nil {
		return
	}
	oldTx := sha256.Sum256(before.SignedTx)
	newTx := sha256.Sum256(after.SignedTx)
	Log.Warnf("RGB pending comparison rejected: branch=%s manager=%d scope_tag=%s before_transfer_tag=%s after_transfer_tag=%s before_status=%q after_status=%q before_ack=%q after_ack=%q before_address=%t after_address=%t batch_equal=%t txid_equal=%t tx_equal=%t before_tx_tag=%x after_tx_tag=%x psbt_equal=%t owner_equal=%t channel_equal=%t operation_equal=%t before_witness=%t after_witness=%t allow_signing=%t valid_signing_transition=%t",
		branch, p.accountManagementOwner().debugID, accountTraceScope(p.rgb11ScopeKey()),
		accountTraceScope(before.State.TransferID), accountTraceScope(after.State.TransferID),
		rgb11DiffEnum(before.State.Status), rgb11DiffEnum(after.State.Status),
		rgb11DiffEnum(before.State.AckStatus), rgb11DiffEnum(after.State.AckStatus),
		before.State.AddressMode, after.State.AddressMode, before.State.BatchID == after.State.BatchID,
		before.State.WitnessTxID == after.State.WitnessTxID, bytes.Equal(before.SignedTx, after.SignedTx), oldTx[:6], newTx[:6],
		bytes.Equal(before.SignedPSBT, after.SignedPSBT), before.ReservationID == after.ReservationID,
		sameRGB11ChannelSend(before.ChannelSend, after.ChannelSend), sameRGB11BroadcastOperation(before, after),
		rgb11PendingHasWitness(before), rgb11PendingHasWitness(after), allowSigning,
		validRGB11SigningTransition(before, after))
	fields := make([]string, 0)
	a, b := reflect.ValueOf(*before), reflect.ValueOf(*after)
	for i := 0; i < a.NumField(); i++ {
		if a.Type().Field(i).Name != "State" && !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			fields = append(fields, a.Type().Field(i).Name)
		}
	}
	a, b = reflect.ValueOf(before.State), reflect.ValueOf(after.State)
	for i := 0; i < a.NumField(); i++ {
		if !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			fields = append(fields, "State."+a.Type().Field(i).Name)
		}
	}
	Log.Warnf("RGB pending comparison fields: branch=%s manager=%d scope_tag=%s transfer_tag=%s changed_fields=%s",
		branch, p.accountManagementOwner().debugID, accountTraceScope(p.rgb11ScopeKey()),
		accountTraceScope(before.State.TransferID), strings.Join(fields, ","))
}

var ErrRGB11BroadcastResultUnknown = errors.New("RGB11 transaction broadcast result is unknown")

// RGB11BroadcastResultUnknownError means the signed transaction may already
// have reached the Bitcoin network, but the backend response did not establish
// a reliable result. Callers must retain TxID and must not treat this error as
// proof that rebroadcast or cancellation is safe.
type RGB11BroadcastResultUnknownError struct {
	TxID string
	Err  error
}

func (e *RGB11BroadcastResultUnknownError) Error() string {
	if e == nil {
		return ErrRGB11BroadcastResultUnknown.Error()
	}
	return fmt.Sprintf("%s: txid=%s: %v", ErrRGB11BroadcastResultUnknown, e.TxID, e.Err)
}

func (e *RGB11BroadcastResultUnknownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *RGB11BroadcastResultUnknownError) Is(target error) bool {
	return target == ErrRGB11BroadcastResultUnknown
}

func rgb11BroadcastCompleteStatus(status string) bool {
	switch status {
	case "broadcast", "pending", "settled":
		return true
	default:
		return false
	}
}

func sameRGB11ChannelSendIntent(left, right *rgb11wallet.ChannelSendData) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.ChannelID == right.ChannelID && left.Reason == right.Reason &&
		left.PayFeeByLocal == right.PayFeeByLocal &&
		bytes.Equal(left.WitnessScript, right.WitnessScript) &&
		bytes.Equal(left.PeerPubKey, right.PeerPubKey) && bytes.Equal(left.MoreData, right.MoreData)
}

func sameRGB11BroadcastOperation(left, right *rgb11wallet.PendingTransfer) bool {
	if left == nil || right == nil {
		return left == right
	}
	a, b := left.State, right.State
	return a.TransferID == b.TransferID && a.Direction == b.Direction &&
		a.TransportMode == b.TransportMode && a.AddressMode == b.AddressMode &&
		a.BatchID == b.BatchID && a.WitnessTxID == b.WitnessTxID &&
		a.ConsignmentHash == b.ConsignmentHash && a.RecipientID == b.RecipientID &&
		a.SenderAccountID == b.SenderAccountID && a.ReceiverAccountID == b.ReceiverAccountID &&
		a.AddressMessageID == b.AddressMessageID &&
		slices.Equal(a.BatchTransferIDs, b.BatchTransferIDs) &&
		slices.Equal(a.InputOutPoints, b.InputOutPoints) &&
		slices.Equal(a.OutputOutPoints, b.OutputOutPoints) &&
		left.ReservationID == right.ReservationID &&
		left.RecipientObjectHash == right.RecipientObjectHash &&
		left.LocalObjectHash == right.LocalObjectHash &&
		left.SamePreservedChanges(right) &&
		sameRGB11ChannelSendIntent(left.ChannelSend, right.ChannelSend)
}

func sameRGB11BroadcastIntent(left, right *rgb11wallet.PendingTransfer) bool {
	if left == nil || right == nil {
		return left == right
	}
	return sameRGB11BroadcastOperation(left, right) &&
		bytes.Equal(left.SignedTx, right.SignedTx) &&
		bytes.Equal(left.SignedPSBT, right.SignedPSBT) &&
		sameRGB11ChannelSend(left.ChannelSend, right.ChannelSend)
}

func cloneRGB11BroadcastIntent(pending *rgb11wallet.PendingTransfer) *rgb11wallet.PendingTransfer {
	if pending == nil {
		return nil
	}
	cloned := *pending
	cloned.State.BatchTransferIDs = append([]string(nil), pending.State.BatchTransferIDs...)
	cloned.State.InputOutPoints = append([]string(nil), pending.State.InputOutPoints...)
	cloned.State.OutputOutPoints = append([]string(nil), pending.State.OutputOutPoints...)
	cloned.SignedTx = append([]byte(nil), pending.SignedTx...)
	cloned.SignedPSBT = append([]byte(nil), pending.SignedPSBT...)
	cloned.PreservedChanges = slices.Clone(pending.PreservedChanges)
	if pending.ChannelSend != nil {
		channel := *pending.ChannelSend
		channel.WitnessScript = append([]byte(nil), pending.ChannelSend.WitnessScript...)
		channel.PeerPubKey = append([]byte(nil), pending.ChannelSend.PeerPubKey...)
		channel.MoreData = append([]byte(nil), pending.ChannelSend.MoreData...)
		cloned.ChannelSend = &channel
	}
	return &cloned
}

func validRGB11SigningTransition(unsigned, signed *rgb11wallet.PendingTransfer) bool {
	if unsigned == nil || signed == nil || !sameRGB11BroadcastOperation(unsigned, signed) || len(unsigned.SignedPSBT) == 0 ||
		!bytes.Equal(unsigned.SignedPSBT, signed.SignedPSBT) {
		return false
	}
	if signed.State.Status != rgb11StatusBroadcastAttempted && !rgb11BroadcastCompleteStatus(signed.State.Status) {
		return false
	}
	if unsigned.ChannelSend != nil && (unsigned.ChannelSend.Signed || signed.ChannelSend == nil || !signed.ChannelSend.Signed) {
		return false
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(unsigned.SignedPSBT), false)
	if err != nil || packet == nil || packet.UnsignedTx == nil ||
		packet.UnsignedTx.TxID() != unsigned.State.WitnessTxID {
		return false
	}
	unsignedTx, err := decodeRGB11BroadcastTx(unsigned.SignedTx)
	if err != nil || unsignedTx.HasWitness() || unsignedTx.TxID() != unsigned.State.WitnessTxID ||
		!sameRGB11UnsignedTx(packet.UnsignedTx, unsignedTx) {
		return false
	}
	signedTx, err := decodeRGB11BroadcastTx(signed.SignedTx)
	if err != nil || !signedTx.HasWitness() || signedTx.TxID() != unsigned.State.WitnessTxID ||
		!sameRGB11UnsignedTx(unsignedTx, signedTx) {
		return false
	}
	if len(packet.Inputs) != len(packet.UnsignedTx.TxIn) || len(signedTx.TxIn) != len(packet.Inputs) {
		return false
	}
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	for i, input := range packet.UnsignedTx.TxIn {
		if packet.Inputs[i].WitnessUtxo == nil ||
			input.PreviousOutPoint != signedTx.TxIn[i].PreviousOutPoint ||
			input.Sequence != signedTx.TxIn[i].Sequence {
			return false
		}
		prevFetcher.AddPrevOut(input.PreviousOutPoint, packet.Inputs[i].WitnessUtxo)
	}
	return VerifySignedTx(signedTx, prevFetcher) == nil
}

func rgb11PendingHasWitness(pending *rgb11wallet.PendingTransfer) bool {
	if pending == nil {
		return false
	}
	tx, err := decodeRGB11BroadcastTx(pending.SignedTx)
	return err == nil && tx.HasWitness() && (pending.ChannelSend == nil || pending.ChannelSend.Signed)
}

func cloneRGB11PendingBatch(pending []*rgb11wallet.PendingTransfer) []*rgb11wallet.PendingTransfer {
	result := make([]*rgb11wallet.PendingTransfer, len(pending))
	for i, value := range pending {
		result[i] = cloneRGB11BroadcastIntent(value)
	}
	return result
}

func decodeRGB11BroadcastTx(raw []byte) (*wire.MsgTx, error) {
	if len(raw) == 0 {
		return nil, ErrRGB11Inconsistent
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return tx, nil
}

func sameRGB11UnsignedTx(left, right *wire.MsgTx) bool {
	if left == nil || right == nil || left.TxID() != right.TxID() {
		return false
	}
	var leftRaw, rightRaw bytes.Buffer
	return left.SerializeNoWitness(&leftRaw) == nil && right.SerializeNoWitness(&rightRaw) == nil &&
		bytes.Equal(leftRaw.Bytes(), rightRaw.Bytes())
}

// reloadRGB11BroadcastIntent prevents a stack-local pending pointer from
// surviving a stable account sync that imported a cancellation or another
// device's newer phase. The CAS barrier proves the account bundle; this reload
// verifies that the exact tx/batch still has a broadcastable phase locally.
func (p *rgb11Manager) reloadRGB11BroadcastIntent(expected []*rgb11wallet.PendingTransfer) (
	[]*rgb11wallet.PendingTransfer, bool, error) {
	return p.reloadRGB11BroadcastIntentWithSigning(expected, false)
}

func (p *rgb11Manager) reloadRGB11BroadcastIntentWithSigning(
	expected []*rgb11wallet.PendingTransfer, allowSigning bool,
) ([]*rgb11wallet.PendingTransfer, bool, error) {
	current := make([]*rgb11wallet.PendingTransfer, 0, len(expected))
	allComplete := len(expected) != 0
	for _, old := range expected {
		if old == nil || old.State.TransferID == "" {
			return nil, false, ErrRGB11Inconsistent
		}
		pending, err := p.projectionStore.LoadPendingTransfer(old.State.TransferID)
		if err != nil {
			return nil, false, err
		}
		sameIntent := sameRGB11BroadcastIntent(old, pending)
		if !sameIntent && allowSigning {
			sameIntent = validRGB11SigningTransition(old, pending)
		}
		if !sameIntent {
			p.logRGB11PendingCompare("broadcast-intent-reload", old, pending, allowSigning)
			return nil, false, ErrRGB11Inconsistent
		}
		if rgb11BroadcastCompleteStatus(pending.State.Status) {
			current = append(current, pending)
			continue
		}
		allComplete = false
		if pending.State.Status != rgb11StatusBroadcastAttempted {
			p.logRGB11PendingCompare("broadcast-phase-reload", old, pending, allowSigning)
			return nil, false, ErrRGB11Inconsistent
		}
		current = append(current, pending)
	}
	return current, allComplete, nil
}

// Only contract Deposit supplies this extra validation of an observed witness.
type rgb11BroadcastObservedValidator func(*rgb11wallet.BitcoinTxStatus) ([]byte, error)

func (p *rgb11Manager) observeCompletedRGB11Witness(first *rgb11wallet.PendingTransfer,
	validate rgb11BroadcastObservedValidator) ([]byte, error) {
	if validate == nil {
		return nil, nil
	}
	// Recovery may find the transfer already complete. Observe the exact
	// transaction, or the output fallback, before trusting chain evidence.
	status, visible := p.expectedRGB11TransactionStatus(first)
	if !visible {
		return nil, nil
	}
	return validate(status)
}

func (p *rgb11Manager) recoverCompletedRGB11Witness(batch []*rgb11wallet.PendingTransfer,
	validate rgb11BroadcastObservedValidator) error {
	raw, err := p.observeCompletedRGB11Witness(batch[0], validate)
	if err != nil || rgb11PendingHasWitness(batch[0]) {
		return err
	}
	return p.recoverRGB11BroadcastWitness(batch, raw)
}

// broadcastRGB11PendingBatch persists an irreversible broadcast intent before
// calling the backend. All outcomes are keyed to the locally computed witness
// txid; a backend error or mismatched returned txid can never roll the state
// back to a safely cancellable pre-broadcast status.
func (p *rgb11Manager) broadcastRGB11PendingBatch(
	pendingList []*rgb11wallet.PendingTransfer,
	onBroadcast func(*rgb11wallet.PendingTransfer),
) (string, error) {
	return p.broadcastRGB11WithObservation(pendingList, nil, onBroadcast, nil)
}

func ordinaryRGB11DirectBatch(batch []*rgb11wallet.PendingTransfer) bool {
	for _, pending := range batch {
		if pending == nil || pending.ChannelSend != nil || !pending.State.AddressMode || pending.State.Direction != "send" ||
			(pending.State.TransportMode != RGB11AddressTransport && pending.State.TransportMode != rgbGroupTransport) {
			return false
		}
	}
	return true
}

func (p *rgb11Manager) broadcastRGB11WithObservation(
	pendingList, intentBaseline []*rgb11wallet.PendingTransfer,
	onBroadcast func(*rgb11wallet.PendingTransfer),
	validate rgb11BroadcastObservedValidator,
) (string, error) {
	if p == nil || p.projectionStore == nil || p.evidence == nil || len(pendingList) == 0 {
		return "", ErrRGB11Inconsistent
	}
	first := pendingList[0]
	if first == nil || first.State.WitnessTxID == "" || len(first.SignedTx) == 0 {
		return "", ErrRGB11Inconsistent
	}
	expectedTxID := first.State.WitnessTxID
	direct := onBroadcast == nil && validate == nil && ordinaryRGB11DirectBatch(pendingList)
	p.traceRGB11Broadcast("managed-operation-admitted", expectedTxID, nil)
	allComplete := true
	intentChanged := false
	if intentBaseline == nil {
		intentBaseline = cloneRGB11PendingBatch(pendingList)
	}
	for _, pending := range pendingList {
		if pending == nil || pending.State.TransferID == "" ||
			pending.State.WitnessTxID != expectedTxID ||
			!bytes.Equal(pending.SignedTx, first.SignedTx) {
			return "", ErrRGB11Inconsistent
		}
		if err := validateRGB11PendingTransaction(pending); err != nil {
			return "", err
		}
		if rgb11BroadcastCompleteStatus(pending.State.Status) {
			continue
		}
		allComplete = false
		if pending.State.Status != rgb11StatusBroadcastAttempted {
			pending.State.Status = rgb11StatusBroadcastAttempted
			intentChanged = true
		}
	}
	if allComplete {
		if err := p.recoverCompletedRGB11Witness(pendingList, validate); err != nil {
			return expectedTxID, &RGB11BroadcastResultUnknownError{TxID: expectedTxID, Err: err}
		}
		return expectedTxID, nil
	}
	var status *rgb11wallet.BitcoinTxStatus
	var visible bool
	var observedWitness []byte
	// Deposit's peer ACK is already durable. If this operation is about to
	// mark its first attempt, reject an invalid positive chain observation
	// before saving that irreversible state. The observation belongs only to
	// this exact intent, and a miss does not prove absence on chain.
	observedBeforeIntent := intentChanged
	if observedBeforeIntent {
		status, visible = p.expectedRGB11TransactionStatus(first)
		if visible && validate != nil {
			var err error
			observedWitness, err = validate(status)
			if err != nil {
				return "", err
			}
		}
	}
	if intentChanged && !visible {
		// Refuse stale input assignments before advancing the send journal.
		// An already observed witness is recovered below and never signed again.
		if err := p.withBoundRGB11Spend(first, nil); err != nil {
			return "", err
		}
	}
	if intentChanged {
		if err := p.projectionStore.CompareAndSavePendingTransferStates(intentBaseline, pendingList); err != nil {
			p.traceRGB11Broadcast("intent-persist-failed", expectedTxID, err)
			// No backend call has occurred, so a normal persistence error is
			// sufficient and the caller may safely retry after repairing storage.
			return "", err
		}
		p.accountManagementOwner().NotifyAccountChanged()
	}
	// The prepared transaction and every transition dependency must be accepted
	// by the account's CoreNode before the first irreversible backend call.
	if owner := p.accountManagementOwner(); owner != nil {
		if err := p.checkRGB11Write(); err != nil {
			return "", err
		}
	}
	currentPending, allComplete, reloadErr := p.reloadRGB11BroadcastIntent(pendingList)
	p.traceRGB11Broadcast("intent-reloaded", expectedTxID, reloadErr)
	if reloadErr != nil {
		return "", reloadErr
	}
	pendingList = currentPending
	if allComplete {
		if err := p.recoverCompletedRGB11Witness(pendingList, validate); err != nil {
			return expectedTxID, &RGB11BroadcastResultUnknownError{TxID: expectedTxID, Err: err}
		}
		return expectedTxID, nil
	}
	first = pendingList[0]
	if first.State.WitnessTxID != expectedTxID {
		return "", ErrRGB11Inconsistent
	}

	// A retry after an ambiguous response first resolves the locally computed
	// witness txid. This avoids treating an already accepted transaction as a
	// fresh operation merely because the previous response was lost.
	if !observedBeforeIntent || !bytes.Equal(first.SignedTx, intentBaseline[0].SignedTx) {
		observedWitness = nil
		status, visible = p.expectedRGB11TransactionStatus(first)
		if visible && validate != nil {
			var err error
			observedWitness, err = validate(status)
			if err != nil {
				return expectedTxID, &RGB11BroadcastResultUnknownError{TxID: expectedTxID, Err: err}
			}
		}
	}
	paired, pairErr := p.rgb11PairedDescendRequest(first)
	if pairErr != nil {
		return expectedTxID, pairErr
	}
	var backendTxID string
	var broadcastErr error
	backendEntered := false
	signedHere, completedElsewhere := false, false
	unsignedTx, decodeErr := decodeRGB11BroadcastTx(first.SignedTx)
	if decodeErr != nil {
		return "", decodeErr
	}
	needsSigning := !unsignedTx.HasWitness() || first.ChannelSend != nil && !first.ChannelSend.Signed
	if !visible && (!direct || needsSigning) {
		if err := p.requireUnquarantinedRGB11Witness(unsignedTx); err != nil {
			return "", err
		}
	}
	if !visible && needsSigning {
		var signBaseline []*rgb11wallet.PendingTransfer
		if !direct {
			signBaseline = cloneRGB11PendingBatch(pendingList)
		}
		p.traceRGB11Broadcast("sign-entered", expectedTxID, nil)
		if first.ChannelSend != nil {
			broadcastErr = p.signRGB11ChannelBatch(pendingList)
		} else {
			broadcastErr = p.signRGB11OrdinaryBatch(pendingList)
		}
		p.traceRGB11Broadcast("sign-returned", expectedTxID, broadcastErr)
		if broadcastErr == nil {
			// Signing changes the private pending payload after the initial
			// intent barrier. Persist that exact signed witness under the same
			// account CAS before making the local backend broadcast attempt.
			if owner := p.accountManagementOwner(); owner != nil {
				broadcastErr = p.checkRGB11Write()
			}
			if broadcastErr == nil && !direct {
				var allCompleteAfterSign bool
				pendingList, allCompleteAfterSign, broadcastErr =
					p.reloadRGB11BroadcastIntentWithSigning(signBaseline, true)
				p.traceRGB11Broadcast("signed-intent-reloaded", expectedTxID, broadcastErr)
				if broadcastErr == nil {
					first = pendingList[0]
					if allCompleteAfterSign {
						// A peer or another device may already have completed
						// this exact witness while signing was in flight.
						var validationErr error
						observedWitness, validationErr = p.observeCompletedRGB11Witness(first, validate)
						if validationErr != nil {
							return expectedTxID, &RGB11BroadcastResultUnknownError{TxID: expectedTxID, Err: validationErr}
						}
						visible, completedElsewhere = true, true
					} else {
						signedHere = true
					}
				}
			}
		}
	}
	if paired != nil && signedHere {
		// The peer may have accepted BTC while returning its signature.
		// Recheck only paired operations, as the old descend path did.
		seen, err := p.evidence.GetTxStatus(expectedTxID)
		visible = err == nil && seen != nil && seen.TxID == expectedTxID && (seen.Confirmed || seen.InMempool)
	}
	if !visible && broadcastErr == nil {
		// Signing (and a peer exchange for channel sends) may have taken
		// time. Recheck the exact witness before the local backend call.
		if !direct {
			if err := p.requireUnquarantinedRGB11Witness(unsignedTx); err != nil {
				return expectedTxID, &RGB11BroadcastResultUnknownError{TxID: expectedTxID, Err: err}
			}
			broadcastErr = p.checkRGB11OperationSource()
		}
		if broadcastErr == nil {
			backendTxID, broadcastErr = func() (string, error) {
				var dispatch *rgb11DirectDispatch
				if direct {
					dispatch = &rgb11DirectDispatch{expected: pendingList}
				}
				release, err := p.pinRGB11Spend(first, true, dispatch)
				if err != nil {
					return "", err
				}
				if dispatch != nil {
					pendingList = dispatch.current
					first = pendingList[0]
					if dispatch.complete {
						visible, completedElsewhere = true, true
						return "", nil
					}
				}
				defer release()
				if paired != nil {
					// Both submissions spend one fixed pair. Do not release
					// its exact permit after L2 and admit a changed input.
					if err := p.broadcastRGB11ContractDescend(first, paired, false); err != nil {
						return "", err
					}
					// The L2 reply may race a locally known dispute or fork.
					if err := p.requireRGB11DurableDispatch(first); err != nil {
						return "", err
					}
					if err := p.requireRGB11CurrentL1Branch(); err != nil {
						return "", err
					}
				}
				p.traceRGB11Broadcast("sdk-backend-entered", expectedTxID, nil)
				backendEntered = true
				return p.evidence.Broadcast(first.SignedTx)
			}()
			if !direct || backendEntered {
				p.traceRGB11Broadcast("sdk-backend-returned", expectedTxID, broadcastErr)
			}
		}
		if broadcastErr == nil && backendEntered && backendTxID != expectedTxID {
			broadcastErr = fmt.Errorf("RGB11 backend returned witness txid %s, expected %s",
				backendTxID, expectedTxID)
		}
	}
	if direct && broadcastErr != nil {
		if !backendEntered {
			return expectedTxID, broadcastErr
		}
		p.accountManagementOwner().NotifyAccountChanged()
		p.scheduleRGB11ChainReconciliation()
		return expectedTxID, &RGB11BroadcastResultUnknownError{TxID: expectedTxID, Err: broadcastErr}
	}
	if broadcastErr != nil {
		p.traceRGB11Broadcast("before-result-reconciliation", expectedTxID, broadcastErr)
		// The response may have been lost after the backend accepted the raw
		// transaction. Resolve immediately when evidence already sees it;
		// otherwise retain the durable ambiguous state for reconciliation.
		status, visible = p.expectedRGB11TransactionStatus(first)
		var validationErr error
		if visible && validate != nil {
			observedWitness, validationErr = validate(status)
		}
		if !visible || validationErr != nil {
			if validationErr != nil {
				broadcastErr = errors.Join(broadcastErr, validationErr)
			}
			p.accountManagementOwner().NotifyAccountChanged()
			p.scheduleRGB11ChainReconciliation()
			return expectedTxID, &RGB11BroadcastResultUnknownError{
				TxID: expectedTxID, Err: broadcastErr,
			}
		}
	}
	if paired != nil && visible && !completedElsewhere && rgb11PendingHasWitness(first) {
		// The witness is already published. Complete any missing L2 part
		// without obtaining new signatures or resending the Bitcoin bytes.
		if err := p.broadcastRGB11ContractDescend(first, paired, true); err != nil {
			return expectedTxID, &RGB11BroadcastResultUnknownError{TxID: expectedTxID, Err: err}
		}
	}
	if first.State.AddressMode {
		// A direct preview has no command log. Record a successfully accepted
		// (or already visible) witness here, including background ACK delivery.
		// Use the captured wallet identity, not whichever account the UI shows.
		p.Manager.finishRGBLog(first.State.TransferID, nil, &RGBTransferView{
			ID: first.State.TransferID, TxID: expectedTxID, Status: "pending_chain",
		})
	}
	if !rgb11PendingHasWitness(first) {
		if err := p.recoverRGB11BroadcastWitness(pendingList, observedWitness); err != nil {
			return expectedTxID, &RGB11BroadcastResultUnknownError{TxID: expectedTxID, Err: err}
		}
	}

	completionBaseline := cloneRGB11PendingBatch(pendingList)
	for _, pending := range pendingList {
		if !rgb11BroadcastCompleteStatus(pending.State.Status) {
			pending.State.Status = "broadcast"
			if onBroadcast != nil {
				onBroadcast(pending)
			}
		}
	}
	if err := p.projectionStore.CompareAndSavePendingTransferStates(completionBaseline, pendingList); err != nil {
		if errors.Is(err, rgb11wallet.ErrLocalSnapshotChanged) {
			// Observe the same raw row representation used by completion CAS,
			// without reservation-state overlays.
			release := p.beginRGB11ReservationRead()
			for _, previous := range completionBaseline {
				current, readErr := p.projectionStore.ReadPendingTransferRecord(previous.State.TransferID)
				if readErr != nil {
					Log.Warnf("RGB completion comparison unreadable: manager=%d scope_tag=%s transfer_tag=%s read_error=%T",
						p.accountManagementOwner().debugID, accountTraceScope(p.rgb11ScopeKey()),
						accountTraceScope(previous.State.TransferID), readErr)
					continue
				}
				p.logRGB11PendingCompare("broadcast-completion", previous, current, false)
			}
			release()
		}
		p.accountManagementOwner().NotifyAccountChanged()
		p.scheduleRGB11ChainReconciliation()
		return expectedTxID, &RGB11BroadcastPersistenceError{TxID: expectedTxID, Err: err}
	}
	p.accountManagementOwner().NotifyAccountChanged()
	p.scheduleRGB11ChainReconciliation()
	return expectedTxID, nil
}

// signRGB11OrdinaryBatch shares the channel path's durable broadcast boundary.
// Signing keys are rederived from the existing ownership proofs, including
// Tapret/internal receive carriers, so cold recovery needs no extra metadata.
func (p *rgb11Manager) signRGB11OrdinaryBatch(batch []*rgb11wallet.PendingTransfer) error {
	if len(batch) == 0 || p.scopeAccount().Wallet == nil {
		return ErrRGB11Inconsistent
	}
	first := batch[0]
	for _, item := range batch {
		if item == nil || item.ChannelSend != nil || item.State.Status != rgb11StatusBroadcastAttempted ||
			item.State.WitnessTxID != first.State.WitnessTxID || !bytes.Equal(item.SignedTx, first.SignedTx) || !bytes.Equal(item.SignedPSBT, first.SignedPSBT) {
			return ErrRGB11Inconsistent
		}
		switch item.State.TransportMode {
		case "out-of-band":
			if item.State.AckStatus != "accepted-out-of-band" {
				return ErrRGB11BatchAckRequired
			}
		case RGB11AddressTransport, rgbGroupTransport:
			if !rgbDeliveryReady(item) {
				return ErrRGB11AddressDeliveryRequired
			}
		case RGB11ProxyTransport:
			if item.State.AckStatus != "accepted" {
				return ErrRGB11BatchAckRequired
			}
		default:
			return ErrRGB11Inconsistent
		}
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(first.SignedPSBT), false)
	if err != nil {
		return err
	}
	unsigned, err := decodeRGB11BroadcastTx(first.SignedTx)
	if err != nil || unsigned.HasWitness() || !sameRGB11UnsignedTx(unsigned, packet.UnsignedTx) || len(packet.Inputs) != len(unsigned.TxIn) {
		p.traceRGB11Broadcast("sign-unsigned-shape", first.State.WitnessTxID, ErrRGB11Inconsistent)
		return ErrRGB11Inconsistent
	}
	view, err := p.localL1AssetView()
	if err != nil {
		return err
	}
	walletScript, err := AddrToPkScript(p.scopeAccount().Wallet.GetAddress(), GetChainParam())
	if err != nil {
		return err
	}
	keys := make(map[int]RGB11InputSigningKey)
	prev := txscript.NewMultiPrevOutFetcher(nil)
	for i, input := range unsigned.TxIn {
		point := input.PreviousOutPoint.String()
		if view.faults[point] != nil {
			p.traceRGB11Broadcast("sign-blocked-carrier", first.State.WitnessTxID, ErrRGB11Inconsistent)
			return ErrRGB11Inconsistent
		}
		utxo := packet.Inputs[i].WitnessUtxo
		if utxo == nil || len(input.SignatureScript) != 0 {
			p.traceRGB11Broadcast("sign-input-shape", first.State.WitnessTxID, ErrRGB11Inconsistent)
			return ErrRGB11Inconsistent
		}
		key := RGB11InputSigningKey{Index: p.scopeAccount().Wallet.GetSubAccount()}
		if !bytes.Equal(utxo.PkScript, walletScript) {
			found := false
			for _, proof := range view.index.Allocations(point) {
				if proof.CarrierBinding == nil {
					continue
				}
				binding := proof.CarrierBinding
				if !bytes.Equal(binding.ActualPkScript, utxo.PkScript) || !p.ownsRGB11Carrier(binding, walletScript) {
					return ErrRGB11Inconsistent
				}
				candidate := RGB11InputSigningKey{}
				candidate.Change, candidate.Index = rgb11CarrierPath(binding.DerivationIndex)
				if binding.CommitmentMethod == "tapret1st" {
					if len(binding.TapretRoot) != 32 {
						return ErrRGB11Inconsistent
					}
					candidate.TaprootMerkleRoot = append([]byte(nil), binding.TapretRoot...)
				}
				if found && (key.Change != candidate.Change || key.Index != candidate.Index || !bytes.Equal(key.TaprootMerkleRoot, candidate.TaprootMerkleRoot)) {
					return ErrRGB11Inconsistent
				}
				key, found = candidate, true
			}
			if !found {
				return ErrRGB11Inconsistent
			}
		}
		keys[i] = key
		prev.AddPrevOut(input.PreviousOutPoint, utxo)
	}
	signer, ok := p.scopeAccount().Wallet.(interface {
		SignRGB11Psbt(*psbt.Packet, map[int]RGB11InputSigningKey) error
	})
	if !ok {
		return fmt.Errorf("active wallet does not support RGB11 input signing")
	}
	if err := p.checkRGB11OperationSource(); err != nil {
		return err
	}
	if err := p.withBoundRGB11Spend(first, func() error { return signer.SignRGB11Psbt(packet, keys) }); err != nil {
		return err
	}
	if err := psbt.MaybeFinalizeAll(packet); err != nil {
		return err
	}
	signed, err := psbt.Extract(packet)
	if err != nil {
		return err
	}
	if !sameRGB11UnsignedTx(unsigned, signed) {
		return ErrRGB11Inconsistent
	}
	if err := VerifySignedTx(signed, prev); err != nil {
		return err
	}
	var raw bytes.Buffer
	if err := signed.Serialize(&raw); err != nil {
		return err
	}
	baseline := cloneRGB11PendingBatch(batch)
	for _, item := range batch {
		item.SignedTx = append([]byte(nil), raw.Bytes()...)
	}
	return p.projectionStore.CompareAndSavePendingTransferStates(baseline, batch)
}

// Ordinary sends have one RGB commitment followed only by payment and
// change outputs. A delivery acknowledgement by itself is not an authority
// for an extra commitment or a channel-controlled input.
func ordinaryRGBReplay(row *rgb11wallet.PendingTransfer, tx *wire.MsgTx) bool {
	s := &row.State
	if row.ChannelSend != nil || !rgb11ChainPendingSend(s) || s.Status == rgb11StatusBroadcastAttempted ||
		len(s.BatchTransferIDs) == 0 || s.BatchTransferIDs[0] != s.TransferID ||
		len(tx.TxOut) < 2 || !txscript.IsNullData(tx.TxOut[0].PkScript) {
		return false
	}
	for _, out := range tx.TxOut[1:] {
		if out.Value <= 0 || txscript.IsUnspendable(out.PkScript) {
			return false
		}
	}
	return rgbDeliveryReady(row) || !s.AddressMode && s.TransportMode == "out-of-band" &&
		s.AckStatus == "accepted-out-of-band" && s.BatchSize == 1 && len(s.BatchTransferIDs) == 1
}

// At most one attempt per accepted tip. No signing, coin selection or
// replacement. Always re-read the durable intent under the existing pin.
func (owner *Manager) resumeRGBSends(ctx context.Context, p *rgb11Manager) {
	source, ok := p.evidence.(*indexerBitcoinEvidenceProvider)
	if !ok || owner.IsServerMode() || p.checkRGB11OperationAccess(rgb11ManagedOperationContinue) != nil {
		return
	}
	states, err := p.rgbIndexedTransfers("active", "")
	if err != nil {
		return
	}
	for _, s := range states {
		if !rgb11ChainPendingSend(s) || s.Status == rgb11StatusBroadcastAttempted ||
			len(s.BatchTransferIDs) == 0 || s.BatchTransferIDs[0] != s.TransferID {
			continue
		}
		row, err := p.projectionStore.ReadPendingTransferRecord(s.TransferID)
		if err != nil || row.ChannelSend != nil || row.State.WitnessTxID != s.WitnessTxID {
			continue
		}
		if absent, err := source.spliceTxAbsent(s.WitnessTxID); err != nil || !absent {
			continue
		}
		if ctx.Err() != nil || p.checkRGB11OperationAccess(rgb11ManagedOperationContinue) != nil {
			continue
		}
		tx, err := decodeRGB11BroadcastTx(row.SignedTx)
		if err != nil || !tx.HasWitness() || tx.TxID() != s.WitnessTxID || !ordinaryRGBReplay(row, tx) {
			continue
		}
		release, err := p.pinRGB11Replay(row, tx)
		if err != nil {
			continue
		}
		id, err := source.Broadcast(row.SignedTx)
		release()
		if err != nil {
			Log.Warnf("RGB original send replay failed: %v", err)
		} else if id != row.State.WitnessTxID {
			Log.Warnf("RGB original send replay returned an unexpected txid")
		}
	}
}
