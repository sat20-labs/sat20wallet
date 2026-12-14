package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	indexer "github.com/sat20-labs/indexer/common"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type directMailboxReplay uint8

const (
	directReplayNew directMailboxReplay = iota
	directReplayWaiting
	directReplayDone
	directReplayKnownPending // Internal: the original ACK path still requires a healthy local branch.
)

// Only the authenticated single-Direct mailbox caller uses this classification.
// An exact settled replay uses the local receipt as a read-only identity check,
// never as a receipt to apply and never as evidence of current spendability.
func (p *rgb11Manager) settledDirectMailboxReplay(ctx context.Context, item *accountMessage) (directMailboxReplay, error) {
	container, err := coreconsignment.Decode(item.Body)
	if err != nil || container.Armor.ID == "" {
		return directReplayNew, nil
	}
	transferID := container.Armor.ID
	if id, err := rgb11AddressMessageID(transferID); err != nil || id != item.ID {
		return directReplayNew, nil // Existing batch/other identity rules stay in admission.
	}
	owner := p.accountManagementOwner()
	if owner == nil || !owner.rgbManagedExecutionMu.TryRLock() {
		return directReplayWaiting, nil
	}
	defer owner.rgbManagedExecutionMu.RUnlock()

	owner.l1CarrierFrontierMu.Lock()
	epoch, rewinding := owner.l1CarrierReorgEpoch.Load(), owner.l1CarrierRewinds != 0
	owner.l1CarrierFrontierMu.Unlock()

	release := p.beginRGB11ReservationRead()
	result, err := p.readSettledDirectMailboxReplay(item, container)
	release()
	if err != nil || result == directReplayNew || result == directReplayWaiting {
		return result, err
	}
	// These source/restore checks take the account lock and must not run
	// under the reservation read lock. The shared execution gate still
	// excludes a concurrent managed restore.
	if p.checkRGB11OperationSource() != nil || p.checkRGB11Account(rgb11ManagedOperationReconcile) != nil {
		return directReplayWaiting, nil
	}
	state := p.rgb11ScopeState()
	if rewinding || state.coldStartup == rgb11ColdAwaitAccount || state.coldStartup == rgb11ColdObservePending ||
		state.coldAligned != nil || p.requireRGB11CurrentL1Branch() != nil {
		return directReplayWaiting, nil
	}
	if err := ctx.Err(); err != nil {
		return directReplayWaiting, err
	}
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	if owner.l1CarrierReorgEpoch.Load() != epoch || owner.l1CarrierRewinds != 0 {
		return directReplayWaiting, nil
	}
	if result == directReplayKnownPending {
		return directReplayNew, nil // Keep healthy pending intake and ACK retry unchanged.
	}
	return directReplayDone, nil
}

// Caller holds the managed execution and reservation read gates, in that
// order. Never acquire the account lock from this point-read section.
func (p *rgb11Manager) readSettledDirectMailboxReplay(item *accountMessage,
	container *coreconsignment.Container) (directMailboxReplay, error) {
	transferID := container.Armor.ID
	scope := p.rgb11ScopeKey()

	// The projection shadow locates the request. LoadTransferState is not used
	// here because it resolves authority by scanning all common reservations.
	key := "transfer-" + transferID
	raw, err := p.Manager.db.Read([]byte("rgb11-" + scope + "-" + key))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return directReplayNew, nil
	}
	if err != nil {
		return directReplayWaiting, err
	}
	shadows, err := rgb11wallet.TransfersFromProjectionSnapshot([]rgb11wallet.SnapshotRecord{{Key: key, Value: raw}})
	if err != nil || len(shadows) != 1 {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	shadow := shadows[0]
	if shadow.Direction != "receive" || !shadow.AddressMode || shadow.TransportMode != RGB11AddressTransport {
		return directReplayNew, nil
	}
	if shadow.ReceiveRequestID == "" {
		return directReplayWaiting, nil
	}

	identity := "receive:" + shadow.ReceiveRequestID
	id := rgb11TransferResvID(scope, identity)
	loaded, err := LoadReservation(p.Manager.db, nil, RESV_TYPE_RGB11, id)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return directReplayWaiting, nil
	}
	if err != nil {
		return directReplayWaiting, err
	}
	row, ok := loaded.(*RGB11TransferReservation)
	if !ok || row.Id != id || row.Scope != scope || row.Identity != identity ||
		row.RequestID != shadow.ReceiveRequestID || rgb11StorageScope(row.WalletId.Id, row.WalletId.SubAccountId) != scope {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	state := row.State
	if state == nil {
		return directReplayWaiting, nil
	}
	if state.TransferID != transferID || state.ReceiveRequestID != row.RequestID {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	if state.BatchID != "" || len(state.BatchTransferIDs) != 0 || state.BatchSize > 1 {
		return directReplayNew, nil
	}
	switch state.Status {
	case "orphaned":
		return directReplayWaiting, nil
	case "settled":
		if row.Status != RS_CONFIRMED {
			return directReplayWaiting, nil
		}
	default:
		return directReplayKnownPending, nil
	}
	receiverID, err := accountWalletID(p.scopeAccount().Wallet)
	if err != nil || item.Recipient != receiverID || state.RecipientID != receiverID || len(state.OutputOutPoints) != 1 {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	witness, err := rgb11DirectMailboxWitness(container)
	if err != nil {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	point := state.OutputOutPoints[0]
	vout, ok := outpointVout(point)
	witnessID := witness.TxID()
	digest := sha256.Sum256(item.Body)
	hash := hex.EncodeToString(digest[:])
	if !ok || uint64(vout) >= uint64(len(witness.TxOut)) || allocationOutpointTxID(point) != witnessID ||
		!rgb11AddressACKStateIdentityMatches(state, state, item.Sender, receiverID, item.ID, hash, witnessID, point) {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	request, err := p.engine.LoadReceive(row.RequestID)
	if err != nil || request == nil {
		return directReplayWaiting, nil
	}
	script, err := AddrToPkScript(p.scopeAccount().Wallet.GetAddress(), GetChainParam())
	// Witness-mode requests store only the recipient script in the pinned
	// engine (the default zero seal is not an output index). When explicit
	// seal coordinates do exist, they must agree with the bound output.
	if err != nil || (request.Seal.TxID != nil || request.Seal.Vout != 0) && request.Seal.Vout != vout ||
		!rgb11AddressACKRequestMatchesState(request, state, receiverID, hash, witnessID, script) {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	receipt, err := p.projectionStore.LoadValidationReceipt(hash)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return directReplayWaiting, nil
	}
	if err != nil || receipt.TransferID != transferID {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	if row.ContractID != "" && row.ContractID != receipt.ContractID {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	// Reuse the established recipient carrier rule with the exact body witness.
	matched := false
	for i := range receipt.Allocations {
		a := &receipt.Allocations[i]
		if a.OutPoint == point && a.WitnessTxPtr && a.AssignmentType == 4000 &&
			rgb11AllocationControlledByWallet(p.scopeAccount().Wallet, a, witness.TxOut[vout].PkScript) {
			if matched {
				return directReplayWaiting, ErrRGB11Inconsistent
			}
			matched = true
		}
	}
	if !matched {
		return directReplayWaiting, ErrRGB11Inconsistent
	}
	return directReplayDone, nil
}
