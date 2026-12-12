package wallet

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/rgb11/anchors"
	"github.com/sat20-labs/rgb11/baid64"
	"github.com/sat20-labs/rgb11/consensus"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/invoicing"
	coreissuance "github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/operations"
	"github.com/sat20-labs/rgb11/rejectlist"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/sat20-labs/rgb11/seals"
	corestorage "github.com/sat20-labs/rgb11/storage"
	"github.com/sat20-labs/rgb11/strict_types"
	corewallet "github.com/sat20-labs/rgb11/wallet"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
)

var (
	ErrRGB11Inconsistent         = rgb11wallet.ErrRGB11Inconsistent
	ErrRGB11STPUnavailable       = rgb11wallet.ErrRGB11STPUnavailable
	ErrRGB11BroadcastPersistence = errors.New("RGB11 transaction broadcast succeeded but local state persistence failed")
)

// RGB11BroadcastPersistenceError means the Bitcoin transaction was already
// accepted by the broadcast backend. Callers must retain TxID and must not
// interpret this as a safe signal to broadcast the transaction again.
type RGB11BroadcastPersistenceError struct {
	TxID string
	Err  error
}

func (e *RGB11BroadcastPersistenceError) Error() string {
	if e == nil {
		return ErrRGB11BroadcastPersistence.Error()
	}
	return fmt.Sprintf("%s: txid=%s: %v", ErrRGB11BroadcastPersistence, e.TxID, e.Err)
}

func (e *RGB11BroadcastPersistenceError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *RGB11BroadcastPersistenceError) Is(target error) bool {
	return target == ErrRGB11BroadcastPersistence
}

// rgb11Manager owns the wallet-local RGB11 runtime and synchronization state.
// It embeds the outer wallet Manager only as an infrastructure host; all RGB11
// behavior is implemented on this dedicated manager and exposed by thin API
// forwarding methods in rgb11_api.go.
type rgb11Manager struct {
	*Manager
	projectionStore   *rgb11wallet.ProjectionStore
	engineStore       *rgb11wallet.EngineStore
	engine            *corewallet.Engine
	evidence          rgb11wallet.BitcoinEvidenceProvider
	rejectLists       RGB11RejectListProvider
	consistencyStatus string
	accountOwner      *Manager
	scopeStates       *rgb11ScopeStateRegistry
	channelSend       *rgb11ChannelSendContext
	rgb11DepositMemo  []byte
	launchInputClaim  *rgb11LaunchInputClaim
	preview           *rgb11DirectPreview
}

func newRGB11Manager(owner *Manager, database indexer.KVDB, locker *UtxoLocker,
	evidence rgb11wallet.BitcoinEvidenceProvider) (*rgb11Manager, error) {
	projectionStore := rgb11wallet.NewProjectionStore(database, locker)
	engineStore := rgb11wallet.NewEngineStore(database)
	engine, err := corewallet.NewEngine(engineStore)
	if err != nil {
		return nil, err
	}
	manager := &rgb11Manager{
		Manager:         owner,
		projectionStore: projectionStore,
		engineStore:     engineStore,
		engine:          engine,
		evidence:        evidence,
		accountOwner:    owner,
		scopeStates:     newRGB11ScopeStateRegistry(),
	}
	projectionStore.SetReservationPersistence(manager)
	projectionStore.SetAssetChangeHook(manager.invalidateL1AssetScope)
	engineStore.SetReservationPersistence(manager)
	return manager, nil
}

func rejectRGB11STPAsset(asset *indexer.AssetName) error {
	if asset != nil && asset.Protocol == rgb11wallet.Protocol {
		return ErrRGB11STPUnavailable
	}
	return nil
}

func (p *rgb11Manager) selectRGB11Scope() error {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil ||
		p.rgbManager.engineStore == nil {
		return rgb11wallet.ErrWalletScope
	}
	// Clear the previous scope first.  If the new identity is incomplete or
	// inconsistent, RGB11 operations must fail instead of continuing to write
	// into the previously selected wallet's local namespace.
	p.rgbManager.projectionStore.ClearScope()
	p.rgbManager.engineStore.ClearScope()
	if p.status == nil || p.wallet == nil || p.status.CurrentWallet == 0 ||
		p.wallet.GetSubAccount() != p.status.CurrentAccount {
		return rgb11wallet.ErrWalletScope
	}
	info := p.walletInfoMap[p.status.CurrentWallet]
	if info == nil || info.Id != p.status.CurrentWallet || info.Wallet == nil ||
		walletFingerprint(info.Wallet) != walletFingerprint(p.wallet) {
		return rgb11wallet.ErrWalletScope
	}
	scope := rgb11StorageScope(p.status.CurrentWallet, p.status.CurrentAccount)
	if err := p.rgbManager.projectionStore.SetScope(scope); err != nil {
		return err
	}
	if err := p.rgbManager.engineStore.SetScope(scope); err != nil {
		p.rgbManager.projectionStore.ClearScope()
		return err
	}
	p.rgbManager.publishSelectedAssetScope(scope)

	return nil
}

func rgb11TransferHasExpectedSpend(state *rgb11wallet.TransferState) bool {
	if state == nil || state.Direction != "send" {
		return false
	}
	switch state.Status {
	case "prepared", "delivered", "relayed", rgb11StatusBroadcastAttempted, "broadcast", "pending", "settled":
		return true
	default:
		return false
	}
}

func rgb11TransferKeepsInputsLocked(state *rgb11wallet.TransferState) bool {
	return rgb11TransferHasExpectedSpend(state) && state.Status != "settled"
}

func validateRGB11PendingTransaction(pending *rgb11wallet.PendingTransfer) error {
	return checkRGB11PendingTxInputs(pending, false)
}

func checkRGB11PendingTxInputs(pending *rgb11wallet.PendingTransfer, exactInputs bool) error {
	if pending == nil || !rgb11TransferHasExpectedSpend(&pending.State) ||
		pending.State.WitnessTxID == "" || len(pending.SignedTx) == 0 ||
		len(pending.State.InputOutPoints) == 0 {
		return ErrRGB11Inconsistent
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	reader := bytes.NewReader(pending.SignedTx)
	if err := tx.Deserialize(reader); err != nil {
		return fmt.Errorf("%w: decode pending transaction: %v", ErrRGB11Inconsistent, err)
	}
	if tx.TxHash().String() != pending.State.WitnessTxID || (exactInputs && reader.Len() != 0) {
		return fmt.Errorf("%w: pending transaction id mismatch", ErrRGB11Inconsistent)
	}
	inputs := make(map[string]struct{}, len(tx.TxIn))
	for _, input := range tx.TxIn {
		inputs[input.PreviousOutPoint.String()] = struct{}{}
	}
	if exactInputs && (len(inputs) != len(tx.TxIn) || len(inputs) != len(pending.State.InputOutPoints)) {
		return fmt.Errorf("%w: pending transaction input set mismatch", ErrRGB11Inconsistent)
	}
	for _, outpoint := range pending.State.InputOutPoints {
		if _, ok := inputs[outpoint]; !ok {
			return fmt.Errorf("%w: pending transaction does not spend %s", ErrRGB11Inconsistent, outpoint)
		}
		if exactInputs {
			delete(inputs, outpoint)
		}
	}
	for _, outpoint := range pending.State.OutputOutPoints {
		parsed, err := wire.NewOutPointFromString(outpoint)
		if err != nil || parsed.Hash.String() != pending.State.WitnessTxID ||
			int(parsed.Index) >= len(tx.TxOut) {
			return fmt.Errorf("%w: pending transaction output %s is invalid", ErrRGB11Inconsistent, outpoint)
		}
	}
	return nil
}

func (p *rgb11Manager) rgb11ExpectedInputs() (map[string]string, error) {
	transfers, err := p.rgbManager.projectionStore.ListTransfers()
	if err != nil {
		return nil, err
	}
	expected := make(map[string]string)
	for _, state := range transfers {
		if !rgb11TransferHasExpectedSpend(state) {
			continue
		}
		pending, err := p.rgbManager.projectionStore.LoadPendingTransfer(state.TransferID)
		if err != nil {
			return nil, err
		}
		if err := validateRGB11PendingTransaction(pending); err != nil {
			return nil, err
		}
		for _, outpoint := range state.InputOutPoints {
			if txid := expected[outpoint]; txid != "" && txid != state.WitnessTxID {
				return nil, fmt.Errorf("%w: RGB11 input %s is reserved by multiple transactions",
					ErrRGB11Inconsistent, outpoint)
			}
			expected[outpoint] = state.WitnessTxID
		}
	}
	return expected, nil
}

func (p *rgb11Manager) rgb11ExpectedChangeOutpoints() (map[string]string, error) {
	transfers, err := p.rgbManager.projectionStore.ListTransfers()
	if err != nil {
		return nil, err
	}
	expected := make(map[string]string)
	for _, state := range transfers {
		if !rgb11TransferKeepsInputsLocked(state) {
			continue
		}
		pending, err := p.rgbManager.projectionStore.LoadPendingTransfer(state.TransferID)
		if err != nil {
			return nil, err
		}
		if err := validateRGB11PendingTransaction(pending); err != nil {
			return nil, err
		}
		for _, outpoint := range rgb11PendingChangeOutpoints(pending) {
			if txid := expected[outpoint]; txid != "" && txid != state.WitnessTxID {
				return nil, fmt.Errorf("%w: RGB11 change output %s is reserved by multiple transactions",
					ErrRGB11Inconsistent, outpoint)
			}
			expected[outpoint] = state.WitnessTxID
		}
	}
	return expected, nil
}

func rgb11ProofConfirmationRequirements(transfers []*rgb11wallet.TransferState) map[string]int64 {
	requirements := make(map[string]int64)
	for _, state := range transfers {
		if state == nil || state.Status == "rejected" || state.Status == "conflicted" {
			continue
		}
		required := int64(state.MinConfirmations)
		if required < 1 {
			required = 1
		}
		for _, outpoint := range state.OutputOutPoints {
			if requirements[outpoint] < required {
				requirements[outpoint] = required
			}
		}
	}
	return requirements
}

func rgb11ReservedInputOutpoints(transfers []*rgb11wallet.TransferState) map[string]bool {
	inputs := make(map[string]bool)
	for _, state := range transfers {
		if !rgb11TransferKeepsInputsLocked(state) {
			continue
		}
		for _, outpoint := range state.InputOutPoints {
			inputs[outpoint] = true
		}
	}
	return inputs
}

func rgb11ProofIsCurrent(proof *rgb11wallet.AllocationProof) bool {
	return proof != nil && proof.Status != "spending" && proof.Status != "inconsistent" &&
		proof.Status != "orphaned"
}

func rgb11ProofIsAvailable(proof *rgb11wallet.AllocationProof, requirements map[string]int64) bool {
	if !rgb11ProofIsCurrent(proof) {
		return false
	}
	required := requirements[proof.OutPoint]
	if required < 1 {
		required = 1
	}
	return proof.Confirmations >= required
}

type rgb11ActiveReservation struct {
	outpoints       map[string]struct{}
	previousReasons map[string]string
	changeOutpoints map[string]struct{}
	allSettled      bool
}

func rgb11PendingChangeOutpoints(pending *rgb11wallet.PendingTransfer) []string {
	if pending == nil {
		return nil
	}
	var result []string
	seen := make(map[uint32]bool)
	for _, change := range pending.LocalChanges() {
		for _, seal := range change.Seals {
			if !seen[seal.Vout] {
				result = append(result, fmt.Sprintf("%s:%d", pending.State.WitnessTxID, seal.Vout))
				seen[seal.Vout] = true
			}
		}
	}
	return result
}

func rgb11PendingReservationOutpoints(pendingList []*rgb11wallet.PendingTransfer) (string, []string, error) {
	reservationID := ""
	values := make(map[string]struct{})
	for _, pending := range pendingList {
		if pending == nil {
			continue
		}
		if pending.ReservationID != "" {
			if reservationID != "" && reservationID != pending.ReservationID {
				return "", nil, fmt.Errorf("%w: pending batch reservation owner mismatch", ErrRGB11Inconsistent)
			}
			reservationID = pending.ReservationID
		}
		for _, outpoint := range pending.State.InputOutPoints {
			values[outpoint] = struct{}{}
		}
		for _, outpoint := range rgb11PendingChangeOutpoints(pending) {
			values[outpoint] = struct{}{}
		}
	}
	outpoints := make([]string, 0, len(values))
	for outpoint := range values {
		outpoints = append(outpoints, outpoint)
	}
	sort.Strings(outpoints)
	return reservationID, outpoints, nil
}

func (p *rgb11Manager) releaseRGB11PendingReservation(pendingList []*rgb11wallet.PendingTransfer) error {
	reservationID, outpoints, err := rgb11PendingReservationOutpoints(pendingList)
	if err != nil {
		return err
	}
	if reservationID == "" {
		return fmt.Errorf("%w: pending RGB11 reservation has no owner", ErrRGB11Inconsistent)
	}
	return p.utxoLockerL1.ReleaseReservation(outpoints, reservationID)
}

func (p *rgb11Manager) finalizeRGB11PendingChangeReservation(pending *rgb11wallet.PendingTransfer) error {
	return p.finalizeRGB11PendingChangeReservationExcept(pending, nil)
}

func (p *rgb11Manager) finalizeRGB11PendingChangeReservationExcept(pending *rgb11wallet.PendingTransfer, historicalSpent map[string]bool) error {
	activeOwners, err := p.rgb11ActiveInputOwners(pending.State.TransferID)
	if err != nil {
		return err
	}
	locks := p.utxoLockerL1.GetLockedUtxoList()
	changes := make([]string, 0)
	for _, outpoint := range rgb11PendingChangeOutpoints(pending) {
		if historicalSpent[outpoint] {
			continue
		}
		if lock := locks[outpoint]; lock != nil && lock.ReservationID != "" &&
			lock.ReservationID != pending.ReservationID && activeOwners[outpoint] == lock.ReservationID {
			continue
		}
		changes = append(changes, outpoint)
	}
	if len(changes) == 0 {
		return nil
	}
	if pending.ReservationID == "" {
		return fmt.Errorf("%w: pending RGB11 reservation has no owner", ErrRGB11Inconsistent)
	}
	return p.utxoLockerL1.FinalizeReservation(changes, pending.ReservationID, sdkcommon.UtxoLockRGB)
}

func (p *rgb11Manager) rgb11ActiveInputOwners(exclude string) (map[string]string, error) {
	transfers, err := p.rgbManager.projectionStore.ListTransfers()
	if err != nil {
		return nil, err
	}
	owners := make(map[string]string)
	for _, state := range transfers {
		if state == nil || state.TransferID == exclude || !rgb11TransferKeepsInputsLocked(state) {
			continue
		}
		pending, err := p.rgbManager.projectionStore.LoadPendingTransfer(state.TransferID)
		if err != nil {
			return nil, err
		}
		if pending.ReservationID == "" {
			continue
		}
		if err := validateRGB11PendingTransaction(pending); err != nil {
			return nil, err
		}
		for _, outpoint := range state.InputOutPoints {
			if owner := owners[outpoint]; owner != "" && owner != pending.ReservationID {
				return nil, fmt.Errorf("%w: RGB11 input has multiple reservation owners: %s",
					ErrRGB11Inconsistent, outpoint)
			}
			owners[outpoint] = pending.ReservationID
		}
	}
	return owners, nil
}

// reconcileRGB11Reservations reconstructs operation ownership from persisted
// pending transfers and receive reservations, then removes owner tokens that
// no longer correspond to an active operation.
// Lock restoration is also called while a wallet lifecycle caller owns the
// reservation lock or Manager mutex. Read the atomic persisted projection
// directly; never reenter the reservation gate from this path.
func (p *rgb11Manager) localRGB11LockProjection() ([]rgb11wallet.SnapshotRecord, *rgb11wallet.LocalProjection, error) {
	records, err := p.projectionStore.ReadLocalRecords()
	if err != nil {
		return nil, nil, err
	}
	view, err := rgb11wallet.SplitLocalProjection(records, p.rgb11ScopeState().ProofFaults...)
	if err == nil {
		_, err = p.protectedRGB11DamagedOutputs(view)
	}
	return records, view, err
}

func (p *rgb11Manager) reconcileRGB11Reservations() error {
	_, err := p.reconcileRGB11StartupReserves()
	return err
}

type rgb11StartupRepair struct {
	view          *rgb11wallet.LocalProjection
	proofs        []*rgb11wallet.AllocationProof
	transfers     []*rgb11wallet.TransferState
	pendingPoints map[string]bool
	disputed      map[string]bool
}

func (p *rgb11Manager) reconcileRGB11StartupReserves() (*rgb11StartupRepair, error) {
	records, view, err := p.localRGB11LockProjection()
	if err != nil {
		return nil, err
	}
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil, err
	}
	blocked := view.Points
	proofOutpoints := make(map[string]struct{}, len(proofs))
	for _, proof := range proofs {
		if proof != nil {
			proofOutpoints[proof.OutPoint] = struct{}{}
		}
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	groups := make(map[string]*rgb11ActiveReservation)
	witnessOwners := make(map[string]string)
	inputOwners := make(map[string]string)
	inputWitnesses := make(map[string]string)
	locked := p.utxoLockerL1.GetLockedUtxoList()
	startup, err := p.rgb11StartupSendReservations(records, locked, proofOutpoints)
	if err != nil {
		return nil, err
	}
	frozenOwners := startup.frozen
	retired := p.retiredRGB11ProjectionPoints(view, rgb11ReservedInputOutpoints(transfers))
	for _, pending := range startup.pending {
		state := &pending.State
		frozen := frozenOwners[pending.ReservationID]
		for _, point := range state.InputOutPoints {
			frozen = frozen || blocked[point]
			if state.Status != "settled" && retired[point] {
				// A restored account snapshot can remember an older in-flight
				// owner. It must not re-create the retired physical claim.
				frozen = true
			}
			// Rewind reinstates a carrier without replaying the old owner
			// token. A stale settled record cannot consume that protection
			// or block wallet startup before chain recovery can run.
			row := locked[point]
			if state.Status == "settled" && isRGB11CarrierLock(row) && row.ReservationID != pending.ReservationID {
				frozen = true
			}
			if _, hasProof := proofOutpoints[point]; state.Status == "settled" && hasProof &&
				isRGB11CarrierLock(row) && row.ReservationID == pending.ReservationID {
				if spent, _ := p.utxoLockerL1.l1InputState(point); !spent {
					// A backup can record a settled lifecycle before this wallet
					// has a trusted inclusion for the physical spend. Match the
					// existing lease, not cached journal status, after restart.
					frozen = true
				}
			}
		}
		for _, point := range state.OutputOutPoints {
			frozen = frozen || blocked[point]
		}
		if frozen {
			frozenOwners[pending.ReservationID] = true
		}
		// A settled successor can still own a live lease while its Bitcoin
		// evidence is pending. Its exact input binding prevents the producer
		// from reclaiming it, but is not permission to apply the frozen group.
		if err := checkRGB11PendingTxInputs(pending, frozen); err != nil {
			if frozen {
				continue // preserve protections; do not trust this damaged journal as a successor
			}
			return nil, err
		}
		changes := rgb11PendingChangeOutpoints(pending)
		allChangesKnown := true
		for _, point := range changes {
			if !slices.Contains(state.OutputOutPoints, point) {
				if !frozen {
					return nil, fmt.Errorf("%w: RGB11 change is not a transaction output: %s", ErrRGB11Inconsistent, point)
				}
				allChangesKnown = false
				break
			}
		}
		if !allChangesKnown {
			continue
		}
		if owner := witnessOwners[state.WitnessTxID]; owner != "" && owner != pending.ReservationID {
			return nil, fmt.Errorf("%w: witness transaction has multiple reservation owners", ErrRGB11Inconsistent)
		}
		witnessOwners[state.WitnessTxID] = pending.ReservationID
		for _, point := range state.InputOutPoints {
			if owner := inputOwners[point]; owner != "" &&
				(owner != pending.ReservationID || inputWitnesses[point] != state.WitnessTxID) {
				return nil, fmt.Errorf("%w: RGB11 input has multiple reservation owners: %s", ErrRGB11Inconsistent, point)
			}
			inputOwners[point] = pending.ReservationID
			inputWitnesses[point] = state.WitnessTxID
		}
		if frozen {
			continue
		}
		group := groups[pending.ReservationID]
		if group == nil {
			group = &rgb11ActiveReservation{
				outpoints: make(map[string]struct{}), previousReasons: make(map[string]string),
				changeOutpoints: make(map[string]struct{}), allSettled: true,
			}
			groups[pending.ReservationID] = group
		}
		if state.Status != "settled" {
			group.allSettled = false
		}
		for _, outpoint := range state.InputOutPoints {
			group.outpoints[outpoint] = struct{}{}
			if _, ok := proofOutpoints[outpoint]; ok {
				group.previousReasons[outpoint] = sdkcommon.UtxoLockRGB
			}
		}
		for _, outpoint := range changes {
			group.changeOutpoints[outpoint] = struct{}{}
			if state.Status != "settled" {
				group.outpoints[outpoint] = struct{}{}
			}
		}
	}
	for owner := range frozenOwners {
		delete(groups, owner)
	}
	// A settled change can already be an input of a later operation. Build the
	// complete, transaction-bound ownership map before finalizing any old output.
	for reservationID, group := range groups {
		if group.allSettled {
			for outpoint := range group.changeOutpoints {
				if successor := inputOwners[outpoint]; successor != "" && successor != reservationID {
					if row := locked[outpoint]; row != nil && row.ReservationID != "" {
						_, hasProof := proofOutpoints[outpoint]
						if row.ReservationID != successor || (frozenOwners[successor] &&
							(!isRGB11ExactCarrierMarker(row) || (!hasProof && !blocked[outpoint]))) {
							return nil, fmt.Errorf("%w: %s", ErrUtxoReservationOwner, outpoint)
						}
					}
					delete(group.changeOutpoints, outpoint)
				} else if retired[outpoint] && locked[outpoint] == nil {
					// A retired change never needs a newly constructed lock.
					delete(group.changeOutpoints, outpoint)
				}
			}
		}
	}
	receiveReservations, err := p.rgbManager.projectionStore.ListReceiveReservations()
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	activeReceiveReservations := make([]*rgb11wallet.ReceiveReservation, 0, len(receiveReservations))
	for _, reservation := range receiveReservations {
		if reservation == nil || reservation.ReservationID == "" || reservation.OutPoint == "" {
			continue
		}
		startup.allowRelease(reservation.ReservationID, reservation.OutPoint)
		if blocked[reservation.OutPoint] {
			frozenOwners[reservation.ReservationID] = true
			continue
		}
		if reservation.Expiry != 0 && reservation.Expiry <= now {
			used, usedErr := p.rgb11ReceiveReservationUsed(reservation.RequestID)
			if usedErr != nil {
				return nil, usedErr
			}
			if !used {
				continue
			}
		}
		activeReceiveReservations = append(activeReceiveReservations, reservation)
	}
	// Reject contradictory journals or unknown live owners before EnsureReservation
	// can persist an earlier group's locks/refresh marker. Locker owner guards
	// still run again at write time; this is not a replacement for those guards.
	plannedOwners := make(map[string]string)
	checkOwner := func(outpoint, owner, previous string, finalize bool) error {
		if planned := plannedOwners[outpoint]; planned != "" && planned != owner {
			return fmt.Errorf("%w: overlapping RGB11 reservation plans: %s", ErrRGB11Inconsistent, outpoint)
		}
		plannedOwners[outpoint] = owner
		if current := locked[outpoint]; current != nil {
			if current.ReservationID != "" && current.ReservationID != owner {
				return fmt.Errorf("%w: %s", ErrUtxoReservationOwner, outpoint)
			}
			if !finalize && current.ReservationID == "" && current.Reason != sdkcommon.UtxoLockRGBPending &&
				(previous == "" || current.Reason != previous) {
				return fmt.Errorf("%w: %s", ErrUtxoReserved, outpoint)
			}
		}
		return nil
	}
	for reservationID, group := range groups {
		for outpoint := range group.outpoints {
			if err := checkOwner(outpoint, reservationID, group.previousReasons[outpoint], false); err != nil {
				return nil, err
			}
		}
		if group.allSettled {
			for outpoint := range group.changeOutpoints {
				if err := checkOwner(outpoint, reservationID, "", true); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, reservation := range activeReceiveReservations {
		if err := checkOwner(reservation.OutPoint, reservation.ReservationID, "", false); err != nil {
			return nil, err
		}
	}
	p.setRGB11ReservationConflicts(startup.disputed)
	pendingPoints := make(map[string]bool)
	active := make(map[string]map[string]struct{}, len(groups))
	for reservationID, group := range groups {
		outpoints := make([]string, 0, len(group.outpoints))
		for outpoint := range group.outpoints {
			outpoints = append(outpoints, outpoint)
		}
		if group.allSettled {
			if err := p.utxoLockerL1.ConsumeReservation(outpoints, reservationID); err != nil {
				return nil, err
			}
		} else {
			if err := p.utxoLockerL1.EnsureReservation(outpoints, sdkcommon.UtxoLockRGBPending,
				reservationID, group.previousReasons); err != nil {
				return nil, err
			}
			active[reservationID] = group.outpoints
			for point := range group.outpoints {
				pendingPoints[point] = true
			}
		}
		if group.allSettled && len(group.changeOutpoints) != 0 {
			changes := make([]string, 0, len(group.changeOutpoints))
			for outpoint := range group.changeOutpoints {
				changes = append(changes, outpoint)
			}
			if err := p.utxoLockerL1.FinalizeReservation(changes, reservationID, sdkcommon.UtxoLockRGB); err != nil {
				return nil, err
			}
		}
	}
	for _, reservation := range activeReceiveReservations {
		previous := map[string]string{}
		if err := p.utxoLockerL1.EnsureReservation([]string{reservation.OutPoint},
			sdkcommon.UtxoLockRGBPending, reservation.ReservationID, previous); err != nil {
			return nil, err
		}
		active[reservation.ReservationID] = map[string]struct{}{reservation.OutPoint: {}}
	}
	// Only paired, scoped records authorize releasing their exact outpoints.
	// Neither a bare common token nor absence from the active set is enough.
	stale := make(map[string][]string)
	for outpoint, lock := range p.utxoLockerL1.GetLockedUtxoList() {
		if lock == nil || lock.ReservationID == "" || blocked[outpoint] || frozenOwners[lock.ReservationID] {
			continue
		}
		if !startup.releaseOn[lock.ReservationID][outpoint] {
			continue
		}
		if values := active[lock.ReservationID]; values != nil {
			if _, ok := values[outpoint]; ok {
				continue
			}
		}
		stale[lock.ReservationID] = append(stale[lock.ReservationID], outpoint)
	}
	for reservationID, outpoints := range stale {
		if err := p.utxoLockerL1.ReleaseReservation(outpoints, reservationID); err != nil {
			return nil, err
		}
	}
	return &rgb11StartupRepair{view: view, proofs: proofs, transfers: transfers,
		pendingPoints: pendingPoints, disputed: startup.disputed}, nil
}

func (p *rgb11Manager) rebuildRGB11Locks() error {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil {
		return ErrRGB11Inconsistent
	}
	if p.utxoLockerL1 == nil {
		outputs, outputErr := p.rgbManager.projectionStore.ListOutputs()
		proofs, proofErr := p.rgbManager.projectionStore.ListProofs()
		transfers, transferErr := p.rgbManager.projectionStore.ListTransfers()
		reservations, reservationErr := p.rgbManager.projectionStore.ListReceiveReservations()
		if outputErr != nil || proofErr != nil || transferErr != nil || reservationErr != nil {
			p.rgbManager.consistencyStatus = "broken"
			return ErrRGB11Inconsistent
		}
		requiresLocker := len(outputs) != 0 || len(proofs) != 0 || len(reservations) != 0
		for _, state := range transfers {
			if rgb11TransferKeepsInputsLocked(state) || (state != nil && len(state.OutputOutPoints) != 0) {
				requiresLocker = true
				break
			}
		}
		if requiresLocker {
			p.rgbManager.consistencyStatus = "broken"
			return fmt.Errorf("%w: RGB11 UTXO locker is unavailable", ErrRGB11Inconsistent)
		}
		p.rgbManager.consistencyStatus = "ok"
		return nil
	}
	repair, err := p.reconcileRGB11StartupReserves()
	if err != nil {
		p.rgbManager.consistencyStatus = "broken"
		return err
	}
	view, proofs := repair.view, repair.proofs
	activeInputs, disputed := repair.pendingPoints, repair.disputed
	retired := p.retiredRGB11ProjectionPoints(view, activeInputs)
	outputs := view.Outputs
	proofIndex := make(map[string]*rgb11wallet.AllocationProof, len(proofs))
	for _, proof := range proofs {
		proofIndex[proof.OutPoint+"|"+proof.AssetName.String()] = proof
	}
	requirements := rgb11ProofConfirmationRequirements(repair.transfers)
	for _, output := range outputs {
		if retired[output.OutPointStr] || disputed[output.OutPointStr] || view.DamagedCarriers[output.OutPointStr] != nil {
			continue
		}
		if view.Points[output.OutPointStr] {
			if err := p.utxoLockerL1.SetLockReason(output.OutPointStr, sdkcommon.UtxoLockRGBPending); err != nil {
				p.rgbManager.consistencyStatus = "broken"
				return err
			}
			continue
		}
		for _, asset := range output.Assets {
			if asset.Name.Protocol != rgb11wallet.Protocol {
				continue
			}
			proof := proofIndex[output.OutPointStr+"|"+asset.Name.String()]
			if proof == nil {
				_ = p.utxoLockerL1.SetLockReason(output.OutPointStr, sdkcommon.UtxoLockRGB)
				p.rgbManager.consistencyStatus = "broken"
				return fmt.Errorf("%w: proof missing for %s %s",
					ErrRGB11Inconsistent, output.OutPointStr, asset.Name.String())
			}
			if proof.Status == "inconsistent" {
				_ = p.utxoLockerL1.SetLockReason(output.OutPointStr, sdkcommon.UtxoLockRGB)
				p.rgbManager.consistencyStatus = "broken"
				return fmt.Errorf("%w: RGB11 carrier %s is inconsistent",
					ErrRGB11Inconsistent, output.OutPointStr)
			}
			if proof.Status == "spending" && !activeInputs[output.OutPointStr] {
				continue
			}
			reason := sdkcommon.UtxoLockRGBPending
			if !activeInputs[output.OutPointStr] &&
				rgb11ProofIsAvailable(proof, requirements) {
				reason = sdkcommon.UtxoLockRGB
			}
			if err := p.utxoLockerL1.SetLockReason(output.OutPointStr, reason); err != nil {
				p.rgbManager.consistencyStatus = "broken"
				return err
			}
		}
	}
	p.rgbManager.consistencyStatus = "ok"
	if len(view.Faults) != 0 {
		p.rgbManager.consistencyStatus = "broken"
	}
	return nil
}

func (p *rgb11Manager) RebuildRGB11Locks() error {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil {
		return ErrRGB11Inconsistent
	}
	return p.rebuildRGB11Locks()
}

func (p *rgb11Manager) GetRGB11ConsistencyStatus() string {
	if p == nil || p.rgbManager == nil || p.rgbManager.consistencyStatus == "" {
		return "warning"
	}
	return p.rgbManager.consistencyStatus
}

func (p *rgb11Manager) ProjectRGB11Allocation(outpoint string, asset *indexer.AssetInfo, proof *rgb11wallet.AllocationProof) error {
	manager, err := p.fixedRGB11NetworkScope()
	if err != nil {
		return err
	}
	defer manager.publishRGB11ConsistencyStatus()
	return manager.projectRGB11Allocation(outpoint, asset, proof)
}

func (p *rgb11Manager) projectRGB11Allocation(outpoint string, asset *indexer.AssetInfo, proof *rgb11wallet.AllocationProof) error {
	if p == nil || p.wallet == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil ||
		asset == nil || proof == nil || outpoint == "" {
		return rgb11wallet.ErrProjectionMismatch
	}
	if p.rgbManager.evidence == nil || proof.OutPoint != outpoint || proof.AssetName != asset.Name ||
		asset.Name.Protocol != rgb11wallet.Protocol || asset.BindingSat != 0 ||
		(proof.Status != "valid" && proof.Status != "settled") {
		return rgb11wallet.ErrInvalidProof
	}
	ctx := context.Background()
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return err
	}
	current, err := p.readRGB11Local(walletID)
	if err != nil {
		return err
	}
	if len(current.ProjectionRecords) == 0 {
		return rgb11wallet.ErrValidationReceipt
	}
	raw := rgb11SnapshotObject(current.ProjectionRecords, proof.ConsignmentHash)
	if len(raw) == 0 {
		return rgb11wallet.ErrValidationReceipt
	}
	seal, err := seals.DecodeGraphBlindSeal(proof.SealDisclosure)
	if err != nil {
		return fmt.Errorf("decode RGB11 allocation seal: %w", err)
	}
	validator := rgb11wallet.NewRGB11ValidatorWithReveals(seal)
	fresh, err := rgb11wallet.ValidateWith(ctx, validator, raw, p.rgbManager.evidence)
	if err != nil {
		return err
	}
	if fresh.ConsignmentHash != proof.ConsignmentHash {
		return rgb11wallet.ErrValidationReceipt
	}
	history, err := validator.ValidateHistoricalConsignmentReport(ctx, raw, p.rgbManager.evidence)
	if err != nil || history == nil || history.MaterialReceipt == nil {
		return fmt.Errorf("validate RGB11 allocation history: %w", errRGB11ProjectionEvidence(err))
	}
	view, err := rgb11wallet.SplitLocalProjection(current.ProjectionRecords, p.rgb11ScopeState().ProofFaults...)
	if err != nil {
		return err
	}
	receipts, err := rgb11wallet.ValidationReceiptsFromProjectionSnapshot(view.Records)
	if err != nil {
		return err
	}
	base := receipts[proof.ConsignmentHash]
	if base != nil {
		if !sameRGB11ValidationReceiptIdentity(base, history.MaterialReceipt) {
			return rgb11wallet.ErrValidationReceipt
		}
		baseHash, hashErr := base.Hash()
		if hashErr != nil || proof.ValidationHash != baseHash {
			return rgb11wallet.ErrValidationReceipt
		}
	}
	var allocation *rgb11wallet.ValidatedAllocation
	for index := range fresh.Allocations {
		candidate := &fresh.Allocations[index]
		if candidate.OutPoint != outpoint || candidate.AssetName != asset.Name ||
			candidate.OperationID != proof.OperationID || candidate.AssignmentType != proof.AssignmentType ||
			candidate.AssignmentIndex != proof.AssignmentIndex {
			continue
		}
		if allocation != nil {
			return rgb11wallet.ErrInvalidProof
		}
		allocation = candidate
	}
	if allocation == nil || allocation.Amount.Precision != asset.Amount.Precision ||
		allocation.Amount.Cmp(&asset.Amount) != 0 {
		return rgb11wallet.ErrInvalidProof
	}
	producerTxID := allocationOutpointTxID(allocation.OutPoint)
	if proof.WitnessTxID != producerTxID {
		return rgb11wallet.ErrInvalidProof
	}
	utxo, err := p.rgbManager.evidence.GetUTXO(outpoint)
	if err != nil || utxo == nil || utxo.OutPoint != outpoint {
		return fmt.Errorf("resolve current RGB11 carrier %s: %w", outpoint,
			errRGB11ProjectionEvidence(err))
	}
	outspend, err := p.rgbManager.evidence.GetOutspend(outpoint)
	if err != nil || outspend == nil || outspend.Spent || outspend.SpendingTx != "" {
		return fmt.Errorf("RGB11 carrier %s is not positively unspent: %w", outpoint,
			errRGB11ProjectionEvidence(err))
	}
	status, err := p.rgbManager.evidence.GetTxStatus(producerTxID)
	if err != nil || !validRGB11ObservedTxStatus(status, producerTxID) ||
		(!status.Confirmed && !status.InMempool) {
		return fmt.Errorf("read RGB11 carrier producer %s: %w", producerTxID,
			errRGB11ProjectionEvidence(err))
	}
	binding, err := p.rgb11CarrierBinding(*allocation, utxo)
	if err != nil {
		return err
	}
	walletScript, err := AddrToPkScript(p.wallet.GetAddress(), GetChainParam())
	if err != nil {
		return err
	}
	if !p.ownsRGB11Carrier(binding, walletScript) || !sameRGB11CarrierBinding(proof.CarrierBinding, binding) {
		return rgb11wallet.ErrInvalidProof
	}
	output := indexer.NewTxOutput(utxo.Value)
	output.OutPointStr = outpoint
	output.OutValue.PkScript = append([]byte(nil), utxo.PkScript...)
	proofOutput := output.Clone()
	if err := proofOutput.Assets.Add(asset.Clone()); err != nil {
		return err
	}
	if !rgb11ProofMatchesValidatedAllocation(proof, fresh, proofOutput) {
		return rgb11wallet.ErrInvalidProof
	}
	selectedReceipt, err := rgb11wallet.SelectHistoricalValidationReceipt(history, base,
		[]rgb11wallet.ValidatedAllocation{*allocation})
	if err != nil {
		return err
	}
	selectedHash, err := selectedReceipt.Hash()
	if err != nil {
		return err
	}
	if base == nil && proof.ValidationHash != selectedHash {
		return rgb11wallet.ErrValidationReceipt
	}
	projectionRecords := current.ProjectionRecords
	if base != nil {
		baseHash, hashErr := base.Hash()
		if hashErr != nil {
			return hashErr
		}
		if selectedHash != baseHash {
			projectionRecords, err = rgb11wallet.RebindLocalReceipt(
				projectionRecords, base, selectedReceipt)
			if err != nil {
				return err
			}
		}
	}
	commitment := consensus.TaggedHash(consensus.SecretSealCommitmentTag, allocation.SealDisclosure)
	projectedProof := &rgb11wallet.AllocationProof{
		OutPoint: outpoint, AssetName: allocation.AssetName,
		OperationID: allocation.OperationID, AssignmentType: allocation.AssignmentType,
		AssignmentIndex: allocation.AssignmentIndex, StateClass: allocation.StateClass,
		StateData:       append([]byte(nil), allocation.StateData...),
		SealCommitment:  hex.EncodeToString(commitment[:]),
		SealDisclosure:  append([]byte(nil), allocation.SealDisclosure...),
		ConsignmentHash: selectedReceipt.ConsignmentHash, ValidationHash: selectedHash,
		WitnessTxID: producerTxID, CarrierBinding: binding, Status: "valid",
	}
	projectedAsset := &indexer.AssetInfo{Name: allocation.AssetName,
		Amount: *allocation.Amount.Clone(), BindingSat: 0}
	candidate := *current
	candidate.ProjectionRecords, err = rgb11wallet.AddLocalConsignment(
		projectionRecords, raw, selectedReceipt,
		[]rgb11wallet.ProjectionReplacement{{Output: output, Asset: projectedAsset, Proof: projectedProof}})
	if err != nil {
		return err
	}
	if _, err := p.applyRGB11CandidateSnapshot(ctx, current, &candidate); err != nil {
		return err
	}
	p.accountManagementOwner().NotifyAccountChanged()
	return nil
}

func (p *rgb11Manager) ListRGB11Outputs() ([]*TxOutput, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil {
		return nil, ErrRGB11Inconsistent
	}
	_, view, err := p.localRGB11LockProjection()
	if err != nil {
		return nil, err
	}
	result := make([]*TxOutput, 0, len(view.Outputs))
	for _, point := range sortedRGB11EvidenceKeys(view.Outputs) {
		result = append(result, view.Outputs[point])
	}
	return result, nil
}

func (p *rgb11Manager) GetRGB11AssetBalance(name *indexer.AssetName) (*Decimal, error) {
	if name == nil || name.Protocol != rgb11wallet.Protocol || p.rgbManager.projectionStore == nil {
		return nil, rgb11wallet.ErrInvalidRGB11Asset
	}
	view, err := p.localL1AssetView()
	if err != nil {
		return nil, err
	}
	available, locked := view.amount(name, nil, nil)
	return available.AddAlignPrecision(locked), nil
}

// rgb11CarrierLockAllowsSpend treats an unreserved RGB marker as the one lock
// RGB11 selection may claim. Any other lock is owned by an outside operation
// or is still pending, and must remain unavailable to RGB selection.
func rgb11CarrierLockAllowsSpend(lock *LockedUtxo) bool {
	return lock == nil || (lock.Reason == sdkcommon.UtxoLockRGB && lock.ReservationID == "")
}

func (p *rgb11Manager) RegisterRGB11TickerInfo(info *indexer.TickerInfo) error {
	if info == nil || info.AssetName.Protocol != rgb11wallet.Protocol {
		return rgb11wallet.ErrInvalidRGB11Asset
	}
	if err := validateRGB11TickerInfoName(info); err != nil {
		return err
	}
	info, err := p.withRGB11NamingOrigin(info)
	if err != nil {
		return err
	}
	if err := saveTickerInfo(p.db, info); err != nil {
		return err
	}
	p.mutex.Lock()
	p.tickerInfoMap[info.AssetName.String()] = info
	p.mutex.Unlock()
	return nil
}

// validateRGB11TickerInfoName binds imported RGB11 contract metadata to its
// immutable full-ContractID projection key; local labels are not identity.
func validateRGB11TickerInfoName(info *indexer.TickerInfo) error {
	var ext rgb11wallet.TickerExt
	if err := json.Unmarshal(info.Content, &ext); err != nil {
		return err
	}
	contractID := ext.ContractID
	if contractID == "" {
		return rgb11wallet.ErrInvalidRGB11Asset
	}
	// A human-readable registry name cannot be asserted by imported metadata.
	// RGB11 STP identity remains the immutable full ContractID projection key.
	if ext.CanonicalName != "" {
		return rgb11wallet.ErrRGB11STPUnavailable
	}
	if rgb11wallet.ContractAssetKeyMatches(info.AssetName, contractID, ext.Ticker) {
		return nil
	}
	return rgb11wallet.ErrInvalidRGB11Asset
}

// RGB11Output is the serializable projection view exposed to UI clients.
// Internal TxOutput offset maps use structured keys and are intentionally not
// part of this API.

// RGB11State exposes existing SAT20 assets plus RGB-only proof sidecars.
// Assets is rebuilt from Outputs and is never a second writable balance ledger.

func (p *rgb11Manager) GetRGB11State() (*RGB11State, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil || p.utxoLockerL1 == nil {
		return nil, ErrRGB11Inconsistent
	}
	releaseRGB11Snapshot := p.rgbManager.beginRGB11ReservationRead()
	defer releaseRGB11Snapshot()
	rows, err := p.loadRGB11Reservations()
	if err != nil {
		return nil, err
	}
	return p.rgb11StateSnapshot(rows, p.utxoLockerL1.GetLockedUtxoList())
}

// rgb11StateSnapshot requires the reservation read gate. The detailed UI
// view supplies the same reservations and locks used for the balance split.
func (p *rgb11Manager) rgb11StateSnapshot(rows []*RGB11TransferReservation, carrierLocks map[string]*LockedUtxo) (*RGB11State, error) {
	reservations, err := p.rgb11ReservationViewsUnlocked(rows)
	if err != nil {
		return nil, err
	}
	records, view, err := p.localRGB11LockProjection()
	if err != nil {
		return nil, err
	}
	p.noteRGB11ProofFaults(view)
	outputs, blocked := view.Outputs, view.Points
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil, err
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	proofIndex := make(map[string]*rgb11wallet.AllocationProof, len(proofs))
	for _, proof := range proofs {
		proofIndex[fmt.Sprintf("%s|%s", proof.OutPoint, proof.AssetName.String())] = proof
	}
	requirements := rgb11ProofConfirmationRequirements(transfers)
	reservedInputs := rgb11ReservedInputOutpoints(transfers)
	retired := p.retiredRGB11ProjectionPoints(view, reservedInputs)
	scopeState := p.rgb11ScopeState()

	var assets indexer.TxAssets
	var availableAssets indexer.TxAssets
	var pendingAssets indexer.TxAssets
	stateOutputs := make([]*RGB11Output, 0, len(outputs))
	for _, output := range outputs {
		if retired[output.OutPointStr] || p.ownsRGB11ChannelScript(output.OutValue.PkScript) {
			continue
		}
		var knownAssets indexer.TxAssets
		for index := range output.Assets {
			asset := &output.Assets[index]
			if asset.Name.Protocol != rgb11wallet.Protocol {
				continue
			}
			proof := proofIndex[fmt.Sprintf("%s|%s", output.OutPointStr, asset.Name.String())]
			if proof == nil {
				if !blocked[output.OutPointStr] {
					return nil, fmt.Errorf("%w: proof missing for %s %s", ErrRGB11Inconsistent, output.OutPointStr, asset.Name.String())
				}
				if !p.knownFrozenRGB11Amount(view, output.OutPointStr, asset.Name) {
					continue
				}
				knownAssets = append(knownAssets, *asset.Clone())
				if err := assets.Add(asset); err != nil {
					return nil, err
				}
				if err := pendingAssets.Add(asset); err != nil {
					return nil, err
				}
				continue
			}
			if !rgb11ProofIsCurrent(proof) {
				continue
			}
			knownAssets = append(knownAssets, *asset.Clone())
			if err := assets.Add(asset); err != nil {
				return nil, err
			}
			target := &pendingAssets
			if !rgb11ColdCarrierScopeUnverified(scopeState.ColdCarrierCheck) && !blocked[proof.OutPoint] && !reservedInputs[proof.OutPoint] &&
				!scopeState.ReservationConflicts[proof.OutPoint] &&
				rgb11CarrierLockAllowsSpend(carrierLocks[proof.OutPoint]) &&
				rgb11ProofIsAvailable(proof, requirements) {
				target = &availableAssets
			}
			if err := target.Add(asset); err != nil {
				return nil, err
			}
		}
		if len(knownAssets) != 0 {
			stateOutputs = append(stateOutputs, &RGB11Output{OutPointStr: output.OutPointStr, Assets: knownAssets})
		}
	}

	// Enumerate this scope's durable receipts so a cold metadata cache does
	// not hide local assets or trigger network access under the read gate.
	refs, err := rgb11wallet.TickerRefsFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil, err
	}
	knownTickers := make(map[string]*indexer.TickerInfo, len(refs))
	for _, ref := range refs {
		name := indexer.NewAssetNameFromString(ref.AssetName)
		info := p.getTickerInfo(name)
		if info == nil {
			raw, receipt, err := rgb11wallet.ContractObjectForTickerRef(view.Records, ref)
			if err != nil {
				return nil, err
			}
			genesis, _, err := rgb11ContractFromValidatedHistory(raw, receipt.ContractID)
			if err != nil {
				return nil, err
			}
			public, err := rgb11wallet.PublicRGB11Contract(genesis)
			if err != nil {
				return nil, err
			}
			id, err := rgb11wallet.RGB11ContractIDHex(receipt.ContractID)
			if err != nil {
				return nil, err
			}
			info, err = rgb11TickerInfoFromPublicContract(name, id, public)
			if err != nil {
				return nil, err
			}
		}
		knownTickers[info.AssetName.String()] = info
	}
	tickerNames := make([]string, 0, len(knownTickers))
	for name := range knownTickers {
		tickerNames = append(tickerNames, name)
	}
	sort.Strings(tickerNames)
	tickers := make([]*RGB11TickerInfo, 0, len(tickerNames))
	for _, name := range tickerNames {
		info := knownTickers[name]
		presentation, err := p.rgb11TickerPresentation(info)
		if err != nil {
			return nil, err
		}
		tickers = append(tickers, presentation)
	}

	consistency := p.GetRGB11ConsistencyStatus()
	if len(blocked) != 0 {
		consistency = "broken"
	}
	localizedDamage := len(blocked) != 0 && len(scopeState.ProofFaults) != 0
	for _, fault := range scopeState.ProofFaults {
		if !errors.Is(fault.Cause, rgb11wallet.ErrInvalidProof) {
			localizedDamage = false
			break
		}
	}
	status := scopeState.ReconciliationState
	if scopeState.ColdCarrierCheck != "" {
		status = scopeState.ColdCarrierCheck
	}
	return &RGB11State{
		Initialized:            true,
		SyncStatus:             status,
		ConsistencyStatus:      consistency,
		HasOnlyLocalizedDamage: localizedDamage,
		TickerInfos:            tickers,
		Assets:                 assets,
		AvailableAssets:        availableAssets,
		PendingAssets:          pendingAssets,
		Outputs:                stateOutputs,
		Proofs:                 proofs,
		Transfers:              transfers,
		Reservations:           reservations,
	}, nil
}

func (p *rgb11Manager) rgb11CarrierBinding(allocation rgb11wallet.ValidatedAllocation,
	utxo *rgb11wallet.BitcoinUTXO) (*rgb11wallet.CarrierBinding, error) {
	return p.rgb11CarrierBindingWithReceiveKey(allocation, utxo, nil)
}

func (p *rgb11Manager) rgb11CarrierBindingForRequest(allocation rgb11wallet.ValidatedAllocation,
	utxo *rgb11wallet.BitcoinUTXO, request *corewallet.ReceiveRequest) (*rgb11wallet.CarrierBinding, error) {
	if request == nil || len(request.WitnessScript) == 0 {
		return p.rgb11CarrierBinding(allocation, utxo)
	}
	walletScript, err := AddrToPkScript(p.wallet.GetAddress(), GetChainParam())
	if err != nil {
		return nil, err
	}
	// Fixed-address witness invoices use the current account key directly.
	// Standard-only witness invoices use the persisted independent ReceiveKey
	// path below.
	if bytes.Equal(request.WitnessScript, walletScript) {
		return p.rgb11CarrierBinding(allocation, utxo)
	}
	key, err := p.rgbManager.projectionStore.LoadReceiveKey(request.WitnessScript)
	if err != nil {
		return nil, err
	}
	if key.RequestID != request.RequestID {
		return nil, ErrRGB11InvoiceMismatch
	}
	return p.rgb11CarrierBindingWithReceiveKey(allocation, utxo, key)
}

func (p *rgb11Manager) rgb11CarrierBindingWithReceiveKey(allocation rgb11wallet.ValidatedAllocation,
	utxo *rgb11wallet.BitcoinUTXO, receiveKey *rgb11wallet.ReceiveKey) (*rgb11wallet.CarrierBinding, error) {
	if p == nil || p.wallet == nil || utxo == nil || allocation.OutPoint != utxo.OutPoint {
		return nil, rgb11wallet.ErrInvalidProof
	}
	method := allocation.CommitmentMethod
	if method == "" {
		method = "genesis"
	}
	derivationIndex := p.wallet.GetSubAccount()
	logicalAddress := p.wallet.GetAddress()
	internalPubKey := append([]byte(nil), allocation.CarrierInternalKey...)
	if receiveKey != nil {
		if receiveKey.ScopeIndex != p.wallet.GetSubAccount() ||
			receiveKey.LogicalAddress != logicalAddress ||
			!bytes.Equal(receiveKey.WitnessScript, utxo.PkScript) {
			return nil, ErrRGB11InvoiceMismatch
		}
		switch receiveKey.Change {
		case 0:
			if receiveKey.Index != p.wallet.GetSubAccount() {
				return nil, ErrRGB11InvoiceMismatch
			}
			derivationIndex = receiveKey.Index
		case 1:
			derivationIndex = rgb11InternalReceiveIndexFlag | receiveKey.Index
		default:
			return nil, ErrRGB11InvoiceMismatch
		}
		internalPubKey = append([]byte(nil), receiveKey.InternalPubKey...)
	}
	if logicalAddress == "" {
		return nil, ErrRGB11WalletLocked
	}
	binding := &rgb11wallet.CarrierBinding{
		DerivationIndex:  derivationIndex,
		LogicalAddress:   logicalAddress,
		OutPoint:         allocation.OutPoint,
		ActualPkScript:   append([]byte(nil), utxo.PkScript...),
		InternalPubKey:   internalPubKey,
		TapretRoot:       append([]byte(nil), allocation.TapretRoot...),
		TapretProof:      append([]byte(nil), allocation.TapretProof...),
		CommitmentMethod: method,
	}
	if txscript.IsPayToTaproot(utxo.PkScript) && len(utxo.PkScript) == 34 {
		binding.ActualOutputKey = append([]byte(nil), utxo.PkScript[2:]...)
	}
	if method == "tapret1st" {
		if len(binding.InternalPubKey) != 32 || len(binding.TapretRoot) != 32 || len(binding.ActualOutputKey) != 32 {
			return nil, rgb11wallet.ErrInvalidProof
		}
		internal, err := btcec.ParsePubKey(append([]byte{0x02}, binding.InternalPubKey...))
		if err != nil {
			return nil, err
		}
		output := txscript.ComputeTaprootOutputKey(internal, binding.TapretRoot)
		expected, err := txscript.PayToTaprootScript(output)
		if err != nil || !bytes.Equal(expected, binding.ActualPkScript) {
			return nil, fmt.Errorf("RGB11 Tapret carrier binding does not match %s", allocation.OutPoint)
		}
	}
	return binding, nil
}

func (p *rgb11Manager) ownsRGB11Carrier(binding *rgb11wallet.CarrierBinding, walletScript []byte) bool {
	if p == nil || p.wallet == nil || binding == nil {
		return false
	}
	if binding.LogicalAddress == "" || binding.LogicalAddress != p.wallet.GetAddress() {
		return false
	}
	if binding.CommitmentMethod != "tapret1st" && binding.DerivationIndex == p.wallet.GetSubAccount() && p.ownsRGB11ChannelScript(binding.ActualPkScript) {
		return true
	}
	change, index := rgb11CarrierPath(binding.DerivationIndex)
	var pubkey *secp256k1.PublicKey
	if change == 0 {
		if index != p.wallet.GetSubAccount() ||
			binding.LogicalAddress != p.wallet.GetAddressByIndex(index) {
			return false
		}
		pubkey = p.wallet.GetPubKeyByIndex(index)
	} else {
		pathWallet, ok := p.wallet.(rgb11PathWallet)
		if !ok {
			return false
		}
		pubkey = pathWallet.GetPubKeyByPath(change, index)
	}
	if pubkey == nil {
		return false
	}
	if binding.CommitmentMethod != "tapret1st" {
		expected, err := GetP2TRpkScript(pubkey)
		return err == nil && bytes.Equal(expected, binding.ActualPkScript)
	}
	compressed := pubkey.SerializeCompressed()
	return len(compressed) == 33 && bytes.Equal(binding.InternalPubKey, compressed[1:])
}

// rgb11BitcoinEvidenceRPC is intentionally separate from IndexerRPCClient.
// Production clients implement it with the /v3/bitcoin evidence endpoints;
// legacy test doubles can continue using the narrow compatibility fallback.
type rgb11BitcoinEvidenceRPC interface {
	GetBitcoinUTXOStatus(outpoint string) (*indexerwire.BitcoinUTXOStatus, error)
	GetBitcoinRawTx(txid string) (*indexerwire.BitcoinRawTx, error)
	GetBitcoinTxStatus(txid string) (*indexerwire.BitcoinTxStatus, error)
	GetBitcoinOutspend(outpoint string) (*indexerwire.BitcoinOutspend, error)
	GetBitcoinTip() (*indexerwire.BitcoinTip, error)
	BroadcastBitcoinTx(rawTx []byte) (string, error)
}

// indexerBitcoinEvidenceProvider is the single Wallet-side adapter for public
// Bitcoin facts. RGB11 validation never treats Indexer asset projections as
// authoritative state.
type indexerBitcoinEvidenceProvider struct {
	client  IndexerRPCClient
	genesis string
}

func newIndexerBitcoinEvidenceProvider(client IndexerRPCClient) rgb11wallet.BitcoinEvidenceProvider {
	return &indexerBitcoinEvidenceProvider{client: client, genesis: GetChainParam().GenesisHash.String()}
}

// ScopeBitcoinEvidence fixes the existing active endpoint for this operation.
// A failed read cannot mix facts from a different failover endpoint mid-proof;
// the next operation may select the manager's then-current healthy endpoint.
func (p *indexerBitcoinEvidenceProvider) ScopeBitcoinEvidence() rgb11wallet.BitcoinEvidenceProvider {
	if p == nil {
		return nil
	}
	client := p.client
	if manager, ok := client.(*IndexerRPCClientMgr); ok {
		client = manager.getActiveIndexer()
	}
	return &indexerBitcoinEvidenceProvider{client: client, genesis: p.genesis}
}

func (p *indexerBitcoinEvidenceProvider) GetGenesisHash() (string, error) {
	if p == nil || p.client == nil {
		return "", fmt.Errorf("Bitcoin evidence source is unavailable")
	}
	// The chain identity comes from the wallet configuration, not the proof endpoint.
	return p.genesis, nil
}

func (p *indexerBitcoinEvidenceProvider) GetUTXO(outpoint string) (*rgb11wallet.BitcoinUTXO, error) {
	if client, ok := p.client.(rgb11BitcoinEvidenceRPC); ok {
		status, err := client.GetBitcoinUTXOStatus(outpoint)
		if err != nil {
			return nil, err
		}
		if status == nil {
			return nil, fmt.Errorf("Bitcoin UTXO status is unavailable for %s", outpoint)
		}
		if !status.Exists || !status.Unspent {
			return nil, nil
		}
		script, err := hex.DecodeString(status.PkScript)
		if err != nil {
			return nil, err
		}
		return &rgb11wallet.BitcoinUTXO{
			OutPoint: outpoint, Value: status.Value, PkScript: script,
			Confirmations: status.Confirmations,
		}, nil
	}
	output, err := p.client.GetTxOutput(outpoint)
	if err != nil {
		return nil, err
	}
	if output == nil {
		return nil, nil
	}
	confirmations := int64(0)
	parts := strings.Split(outpoint, ":")
	if len(parts) == 2 {
		if status, statusErr := p.GetTxStatus(parts[0]); statusErr == nil {
			confirmations = status.Confirmations
		}
	}
	return &rgb11wallet.BitcoinUTXO{
		OutPoint:      outpoint,
		Value:         output.OutValue.Value,
		PkScript:      append([]byte(nil), output.OutValue.PkScript...),
		Confirmations: confirmations,
	}, nil
}

func (p *indexerBitcoinEvidenceProvider) GetRawTx(txid string) ([]byte, error) {
	if client, ok := p.client.(rgb11BitcoinEvidenceRPC); ok {
		item, err := client.GetBitcoinRawTx(txid)
		if err != nil {
			return nil, err
		}
		return hex.DecodeString(item.RawTx)
	}
	raw, err := p.client.GetRawTx(txid)
	if err != nil {
		return nil, err
	}
	return hex.DecodeString(raw)
}

func (p *indexerBitcoinEvidenceProvider) GetTxStatus(txid string) (*rgb11wallet.BitcoinTxStatus, error) {
	if client, ok := p.client.(rgb11BitcoinEvidenceRPC); ok {
		item, err := client.GetBitcoinTxStatus(txid)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return &rgb11wallet.BitcoinTxStatus{TxID: txid}, nil
		}
		return &rgb11wallet.BitcoinTxStatus{
			TxID: item.TxID, InMempool: item.InMempool, Confirmed: item.Confirmed,
			BlockHeight: item.BlockHeight, BlockHash: item.BlockHash,
			Confirmations: item.Confirmations,
		}, nil
	}
	info, err := p.client.GetTxInfo(txid)
	if err != nil {
		return nil, err
	}
	status := &rgb11wallet.BitcoinTxStatus{
		TxID:          txid,
		InMempool:     info.Confirmations == 0,
		Confirmed:     info.Confirmations > 0,
		BlockHeight:   info.BlockHeight,
		Confirmations: int64(info.Confirmations),
	}
	if status.Confirmed {
		status.BlockHash, err = p.blockHashAt(info.BlockHeight)
		if err != nil {
			return nil, err
		}
	}
	return status, nil
}

type spliceStatusReader interface {
	spliceTxAbsent(string) (bool, error)
}

// Read status for a previously authenticated, displaced splice receipt.
// The legacy amount/status adapters deliberately keep their old semantics.
func (p *indexerBitcoinEvidenceProvider) spliceTxAbsent(txid string) (bool, error) {
	client, ok := p.client.(spliceStatusReader)
	if !ok {
		return false, nil
	}
	return client.spliceTxAbsent(txid)
}

type spliceTxStatusRow struct {
	indexerwire.BitcoinTxStatus
	Present *bool `json:"exists"`
}

type spliceTxStatusResp struct {
	indexerwire.BaseResp
	Data []*spliceTxStatusRow `json:"data"`
}

func (p *IndexerClient) spliceTxAbsent(txid string) (bool, error) {
	request := indexerwire.BitcoinTxIDsReq{TxIDs: []string{txid}}
	var response spliceTxStatusResp
	if err := p.postBitcoinEvidence("/v3/bitcoin/tx/status/batch", &request, &response); err != nil {
		return false, err
	}
	if response.Code != 0 || len(response.Data) != 1 {
		return false, fmt.Errorf("unavailable exact Bitcoin splice status")
	}
	return decodeSpliceTxAbsence(txid, response.Data[0])
}

func (p *IndexerRPCClientMgr) spliceTxAbsent(txid string) (bool, error) {
	return withRGB11EvidenceFailover(p, func(client rgb11BitcoinEvidenceRPC) (bool, error) {
		strict, ok := client.(spliceStatusReader)
		if !ok {
			return false, nil
		}
		return strict.spliceTxAbsent(txid)
	})
}

func decodeSpliceTxAbsence(txid string, row *spliceTxStatusRow) (bool, error) {
	if row == nil || row.TxID != txid {
		return false, fmt.Errorf("unavailable exact Bitcoin splice status")
	}
	missing := (row.Present == nil || !*row.Present) && !row.Confirmed && !row.InMempool && row.Confirmations == 0 &&
		row.BlockHeight == 0 && row.BlockHash == ""
	if row.Error != "" {
		err := errors.New(row.Error)
		if missing && bitcoinOutputIsAbsent(err) {
			return true, nil
		}
		return false, err
	}
	return row.Present != nil && missing, nil
}

var errBTCOutpointAbsent = errors.New("Bitcoin output does not exist")

func (p *indexerBitcoinEvidenceProvider) GetOutspend(outpoint string) (*rgb11wallet.BitcoinOutspend, error) {
	if client, ok := p.client.(rgb11BitcoinEvidenceRPC); ok {
		item, err := client.GetBitcoinOutspend(outpoint)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return nil, fmt.Errorf("Bitcoin outpoint %s has no response", outpoint)
		}
		if !item.Exists {
			return nil, fmt.Errorf("%w: %s", errBTCOutpointAbsent, outpoint)
		}
		return &rgb11wallet.BitcoinOutspend{Spent: item.Spent, SpendingTx: item.SpendingTx}, nil
	}
	txid, err := p.client.GetUtxoSpentTx(outpoint)
	if err != nil {
		return nil, err
	}
	return &rgb11wallet.BitcoinOutspend{Spent: txid != "", SpendingTx: txid}, nil
}

func (p *indexerBitcoinEvidenceProvider) GetTip() (*rgb11wallet.BitcoinTip, error) {
	if client, ok := p.client.(rgb11BitcoinEvidenceRPC); ok {
		item, err := client.GetBitcoinTip()
		if err != nil {
			return nil, err
		}
		return &rgb11wallet.BitcoinTip{Height: item.Height, BlockHash: item.BlockHash}, nil
	}
	height := p.client.GetBestHeight()
	if height < 0 {
		return nil, fmt.Errorf("Bitcoin tip is unavailable")
	}
	hash, err := p.blockHashAt(height)
	if err != nil {
		return nil, err
	}
	return &rgb11wallet.BitcoinTip{Height: height, BlockHash: hash}, nil
}

func (p *indexerBitcoinEvidenceProvider) blockHashAt(height int64) (string, error) {
	if height == 0 {
		return p.GetGenesisHash()
	}
	return p.client.GetBlockHash(int(height))
}

func (p *indexerBitcoinEvidenceProvider) Broadcast(rawTx []byte) (string, error) {
	if client, ok := p.client.(rgb11BitcoinEvidenceRPC); ok {
		return client.BroadcastBitcoinTx(rawTx)
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(rawTx)); err != nil {
		return "", err
	}
	return p.client.BroadCastTx(tx)
}

var (
	ErrRGB11IssueUTXOUnavailable = errors.New("not enough confirmed plain Bitcoin UTXOs for RGB11 issuance")
	ErrRGB11IFAMainnet           = errors.New("IFA issuance is disabled on Bitcoin mainnet by the frozen wallet API")
)

// UnmarshalJSON accepts atomic u64 amounts as either JSON numbers or decimal
// strings. PWA callers use strings so values above JavaScript's safe-integer
// range remain exact.

// IssueRGB11Asset selects wallet-owned confirmed plain UTXOs, creates a
// canonical standard-schema genesis, validates it against Bitcoin evidence,
// and imports its allocations into the RGB11 wallet projection.
func (p *rgb11Manager) IssueRGB11Asset(ctx context.Context, request RGB11IssueRequest) (*RGB11IssueResult, error) {
	started := time.Now()
	defer func() {
		Log.Infof("RGB11 issue finished in %v", time.Since(started))
	}()
	if p == nil || p.wallet == nil || p.l1IndexerClient == nil || p.utxoLockerL1 == nil {
		return nil, ErrRGB11Inconsistent
	}
	kind, err := parseRGB11IssueSchema(request.Schema)
	if err != nil {
		return nil, err
	}
	params := GetChainParam()
	if kind == schemas.IFA && params.Net == chaincfg.MainNetParams.Net {
		return nil, ErrRGB11IFAMainnet
	}
	amountCount := len(request.Amounts) + len(request.InflationAmounts)
	if kind == schemas.UDA {
		if len(request.Amounts) == 0 {
			request.Amounts = []uint64{1}
		}
		amountCount = len(request.Amounts)
	}
	if amountCount <= 0 {
		return nil, coreissuance.ErrInvalidSpec
	}
	baseTicker, err := rgb11wallet.NormalizeRGB11Ticker(request.Ticker)
	if err != nil {
		return nil, err
	}
	if err := p.accountManagementOwner().checkRGB11LocalIssueTicker(baseTicker); err != nil {
		return nil, err
	}
	phaseStarted := time.Now()
	issue, selected, err := p.prepareRGB11Issue(ctx, amountCount)
	Log.Infof("RGB11 issue UTXO selection finished in %v (selected=%d, err=%v)", time.Since(phaseStarted), len(selected), err)
	if err != nil {
		return nil, err
	}
	issue.baseTicker = baseTicker
	phaseStarted = time.Now()
	allocations, err := rgb11IssueAllocations(selected[:len(request.Amounts)], request.Amounts)
	if err != nil {
		return nil, err
	}
	inflation, err := rgb11IssueAllocations(selected[len(request.Amounts):], request.InflationAmounts)
	if err != nil {
		return nil, err
	}
	Log.Infof("RGB11 issue allocation build finished in %v", time.Since(phaseStarted))
	phaseStarted = time.Now()
	issued, err := coreissuance.Issue(coreissuance.Spec{
		Kind: kind, Network: rgb11IssuanceNetwork(params),
		Ticker: request.Ticker, Name: request.Name, Details: request.Details,
		Precision: request.Precision, Terms: request.Terms,
		Allocations: allocations, InflationRights: inflation, RejectListURL: request.RejectListURL,
	})
	Log.Infof("RGB11 issue contract build finished in %v (err=%v)", time.Since(phaseStarted), err)
	if err != nil {
		return nil, err
	}
	phaseStarted = time.Now()
	imported, err := p.ImportRGB11Contract(rgb11IssueContext{Context: ctx, evidence: issue}, []byte(issued.Armor))
	Log.Infof("RGB11 issue contract import finished in %v (err=%v)", time.Since(phaseStarted), err)
	if err != nil {
		return nil, err
	}
	if imported.Projected != len(selected) {
		return nil, fmt.Errorf("%w: issued %d allocations but projected %d", ErrRGB11Inconsistent, len(selected), imported.Projected)
	}
	if issued.Container == nil || issued.Container.Armor == nil || len(issued.Container.Armor.Data) == 0 {
		return nil, fmt.Errorf("%w: issued contract has no strict consignment", ErrRGB11Inconsistent)
	}
	contractFile, err := coreconsignment.EncodeFile(issued.Container)
	if err != nil {
		return nil, err
	}
	return &RGB11IssueResult{
		ContractID: imported.ContractID, SchemaID: imported.SchemaID, AssetName: imported.AssetName,
		Armor:                     issued.Armor,
		ContractConsignmentBase64: base64.StdEncoding.EncodeToString(contractFile),
		OutPoints:                 selected, Receipt: imported.Receipt, Projected: imported.Projected,
	}, nil
}

func parseRGB11IssueSchema(value string) (schemas.Kind, error) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "NIA":
		return schemas.NIA, nil
	case "IFA":
		return schemas.IFA, nil
	case "UDA":
		return schemas.UDA, nil
	default:
		return "", coreissuance.ErrUnsupportedSchema
	}
}

func (p *rgb11Manager) selectRGB11IssueOutpoints(count int, minConfirmations int64) ([]string, error) {
	if count <= 0 {
		return nil, coreissuance.ErrInvalidSpec
	}
	address := p.wallet.GetAddress()
	walletScript, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		return nil, err
	}
	candidates := p.l1IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].OutPoint < candidates[j].OutPoint })
	reservedChanges, err := p.rgb11ExpectedChangeOutpoints()
	if err != nil {
		return nil, err
	}
	p.utxoLockerL1.Reload(address)
	selected := make([]string, 0, count)
	for _, candidate := range candidates {
		if candidate == nil || candidate.OutPoint == "" {
			continue
		}
		free, err := p.rgb11IssuePointFree(candidate.OutPoint, reservedChanges)
		if err != nil {
			return nil, err
		}
		if !free {
			continue
		}
		evidence, err := p.rgbManager.evidence.GetUTXO(candidate.OutPoint)
		if err != nil || evidence == nil {
			continue
		}
		if evidence.Confirmations < minConfirmations || !bytes.Equal(evidence.PkScript, walletScript) {
			continue
		}
		if _, err := wire.NewOutPointFromString(candidate.OutPoint); err != nil {
			continue
		}
		selected = append(selected, candidate.OutPoint)
		if len(selected) == count {
			return selected, nil
		}
	}
	return nil, fmt.Errorf("%w: need %d, found %d", ErrRGB11IssueUTXOUnavailable, count, len(selected))
}

// rgb11IssuePointFree checks local reservations without calling the indexer.
func (p *rgb11Manager) rgb11IssuePointFree(point string, changes map[string]string) (bool, error) {
	if p.utxoLockerL1.IsLocked(point) || changes[point] != "" {
		return false, nil
	}
	_, err := p.rgbManager.projectionStore.LoadOutput(point)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return true, nil
	}
	return false, err
}

func rgb11IssueAllocations(outpoints []string, amounts []uint64) ([]coreissuance.Allocation, error) {
	if len(outpoints) != len(amounts) {
		return nil, coreissuance.ErrInvalidSpec
	}
	allocations := make([]coreissuance.Allocation, 0, len(outpoints))
	for index, outpointText := range outpoints {
		outpoint, err := wire.NewOutPointFromString(outpointText)
		if err != nil {
			return nil, err
		}
		var entropy [8]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return nil, err
		}
		seal, err := seals.NewGraphBlindSeal(outpoint.Hash[:], outpoint.Index, binary.LittleEndian.Uint64(entropy[:]))
		if err != nil {
			return nil, err
		}
		allocations = append(allocations, coreissuance.Allocation{Seal: seal, Amount: amounts[index]})
	}
	return allocations, nil
}

func rgb11IssuanceNetwork(params *chaincfg.Params) coreissuance.ChainNet {
	if params != nil && params.Net == chaincfg.MainNetParams.Net {
		return coreissuance.BitcoinMainnet
	}
	if params != nil && params.Net == chaincfg.TestNet3Params.Net {
		return coreissuance.BitcoinTestnet3
	}
	if params != nil && params.Net == chaincfg.RegressionNetParams.Net {
		return coreissuance.BitcoinRegtest
	}
	if params != nil && params.Net == chaincfg.SigNetParams.Net {
		return coreissuance.BitcoinSignet
	}
	return coreissuance.BitcoinTestnet4
}

// ImportRGB11Contract validates a complete contract consignment and imports
// only revealed allocations whose Bitcoin output is controlled by the active
// wallet. The Indexer contributes UTXO facts only; it never contributes RGB
// balances or allocation state.
func (p *rgb11Manager) ImportRGB11Contract(ctx context.Context, raw []byte) (*RGB11ImportResult, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil || p.wallet == nil {
		return nil, ErrRGB11Inconsistent
	}
	if _, issuing := ctx.(rgb11IssueContext); !issuing && p.rgbManager.evidence == nil {
		return nil, ErrRGB11Inconsistent
	}
	container, err := coreconsignment.Decode(raw)
	if err != nil {
		return nil, err
	}
	manager, err := p.fixedRGB11NetworkScope()
	if err != nil {
		return nil, err
	}
	defer manager.publishRGB11ConsistencyStatus()
	return manager.importRGB11Contract(ctx, raw, container)
}

func (p *rgb11Manager) ImportRGB11ContractFile(ctx context.Context, raw []byte) (*RGB11ImportResult, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil || p.rgbManager.evidence == nil || p.wallet == nil {
		return nil, ErrRGB11Inconsistent
	}
	container, err := coreconsignment.DecodeFile(raw)
	if err != nil {
		return nil, err
	}
	manager, err := p.fixedRGB11NetworkScope()
	if err != nil {
		return nil, err
	}
	defer manager.publishRGB11ConsistencyStatus()
	return manager.importRGB11Contract(ctx, raw, container)
}

func rgb11StrictValuePointer(value *strict_types.Value, name string) *strict_types.Value {
	for value != nil && value.Kind == strict_types.ValueTuple && len(value.Items) == 1 {
		value = &value.Items[0]
	}
	if value == nil || value.Kind != strict_types.ValueStruct {
		return nil
	}
	for index := range value.Fields {
		if value.Fields[index].Name == name {
			return &value.Fields[index].Value
		}
	}
	return nil
}

func rgb11StrictUnwrapPointer(value *strict_types.Value) *strict_types.Value {
	for value != nil && value.Kind == strict_types.ValueTuple && len(value.Items) == 1 {
		value = &value.Items[0]
	}
	return value
}

// rgb11ContractFromValidatedHistory exports the validated genesis as a static
// contract. Witness bundles remain private wallet history.
func rgb11ContractFromValidatedHistory(raw []byte, contractID string) ([]byte, *coreconsignment.Container, error) {
	container, err := coreconsignment.Decode(raw)
	if err != nil {
		return nil, nil, err
	}
	if container.ContractID != contractID || container.Armor == nil {
		return nil, nil, rgb11wallet.ErrValidationReceipt
	}
	if container.Armor.Type != "contract" && container.Armor.Type != "transfer" {
		return nil, nil, rgb11wallet.ErrValidationReceipt
	}

	value := container.Value.Clone()
	transfer := rgb11StrictValuePointer(&value, "transfer")
	bundles := rgb11StrictUnwrapPointer(rgb11StrictValuePointer(&value, "bundles"))
	if transfer == nil || bundles == nil || bundles.Kind != strict_types.ValueList {
		return nil, nil, rgb11wallet.ErrValidationReceipt
	}
	if container.Armor.Type == "contract" && len(bundles.Items) == 0 {
		file, err := coreconsignment.EncodeFile(container)
		return file, container, err
	}
	*transfer = strict_types.Value{Kind: strict_types.ValueEnum, Name: "false", Text: "false", Tag: 0}
	bundles.Items = nil

	armor, err := coreconsignment.EncodeArmor(value)
	if err != nil {
		return nil, nil, err
	}
	contract, err := coreconsignment.DecodeArmor(armor)
	if err != nil {
		return nil, nil, err
	}
	if contract.Armor == nil || contract.Armor.Type != "contract" || contract.ContractID != contractID {
		return nil, nil, rgb11wallet.ErrValidationReceipt
	}
	file, err := coreconsignment.EncodeFile(contract)
	if err != nil {
		return nil, nil, err
	}
	return file, contract, nil
}

func (p *rgb11Manager) ExportRGB11Contract(contractID string) (*RGB11ContractExportResult, error) {
	contractID = strings.TrimSpace(contractID)
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil || contractID == "" {
		return nil, ErrRGB11Inconsistent
	}
	var derivedFile []byte
	var derivedContainer *coreconsignment.Container
	objectHash, err := p.rgbManager.projectionStore.LoadContractObjectReference(contractID)
	if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, err
	}
	if objectHash == "" {
		proofs, listErr := p.rgbManager.projectionStore.ListProofs()
		if listErr != nil {
			return nil, listErr
		}
		for _, proof := range proofs {
			if proof == nil || proof.ConsignmentHash == "" {
				continue
			}
			receipt, receiptErr := p.rgbManager.projectionStore.LoadValidationReceipt(proof.ConsignmentHash)
			if receiptErr != nil {
				return nil, receiptErr
			}
			if receipt.ContractID != contractID {
				continue
			}
			raw, loadErr := p.rgbManager.projectionStore.LoadObject(proof.ConsignmentHash)
			if loadErr != nil {
				return nil, loadErr
			}
			derivedFile, derivedContainer, err = rgb11ContractFromValidatedHistory(raw, contractID)
			if err != nil {
				return nil, err
			}
			digest := sha256.Sum256(derivedFile)
			objectHash = hex.EncodeToString(digest[:])
			break
		}
	}
	if objectHash == "" {
		return nil, fmt.Errorf("%w: RGB11 contract %s is not stored", indexer.ErrKeyNotFound, contractID)
	}
	container := derivedContainer
	if container == nil {
		raw, loadErr := p.rgbManager.projectionStore.LoadObject(objectHash)
		if loadErr != nil {
			return nil, loadErr
		}
		container, err = coreconsignment.Decode(raw)
		if err != nil {
			return nil, err
		}
	}
	if container.Armor == nil || container.Armor.Type != "contract" || container.ContractID != contractID {
		return nil, rgb11wallet.ErrValidationReceipt
	}
	file, err := coreconsignment.EncodeFile(container)
	if err != nil {
		return nil, err
	}
	armor, err := coreconsignment.EncodeArmor(container.Value)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(file)
	return &RGB11ContractExportResult{
		ContractID: contractID, SchemaID: container.SchemaID, Armor: armor,
		ContractConsignmentBase64: base64.StdEncoding.EncodeToString(file),
		SHA256:                    hex.EncodeToString(digest[:]),
	}, nil
}

func (p *rgb11Manager) importRGB11Contract(ctx context.Context, raw []byte,
	container *coreconsignment.Container) (*RGB11ImportResult, error) {
	if container.Armor == nil || container.Armor.Type != "contract" {
		return nil, fmt.Errorf("RGB11 import requires a contract consignment")
	}
	canonicalRaw, err := coreconsignment.EncodeFile(container)
	if err != nil {
		return nil, err
	}
	raw = canonicalRaw
	issue, issuing := ctx.(rgb11IssueContext)
	evidence := p.rgbManager.evidence
	if issuing {
		evidence = issue.evidence
	}
	validator := rgb11wallet.NewRGB11ConsensusValidator()
	receipt, err := rgb11wallet.ValidateWith(
		ctx, validator, raw, evidence,
	)
	if err != nil {
		return nil, err
	}
	info, err := rgb11TickerInfoFromValidatedContract(container, receipt)
	if err != nil {
		return nil, err
	}
	if issuing {
		err = p.accountManagementOwner().checkRGB11RegisteredIssueTicker(ctx, info)
	} else {
		err = p.accountManagementOwner().checkRGB11ImportName(ctx, info)
	}
	if err != nil {
		return nil, fmt.Errorf("check RGB11 contract name %s: %w", info.AssetName, err)
	}
	history, err := validator.ValidateHistoricalConsignmentReport(ctx, raw, evidence)
	if err != nil || history == nil || history.MaterialReceipt == nil {
		return nil, fmt.Errorf("validate imported RGB11 contract history: %w", errRGB11ProjectionEvidence(err))
	}
	walletScript, err := AddrToPkScript(p.wallet.GetAddress(), GetChainParam())
	if err != nil {
		return nil, err
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return nil, err
	}
	current, err := p.readRGB11Local(walletID)
	if err != nil {
		return nil, err
	}
	if issuing {
		if err := issue.evidence.confirmOutputs(ctx, p); err != nil {
			return nil, err
		}
	}
	projectionRecords := current.ProjectionRecords
	view, err := rgb11wallet.SplitLocalProjection(current.ProjectionRecords, p.rgb11ScopeState().ProofFaults...)
	if err != nil {
		return nil, err
	}
	receipts, err := rgb11wallet.ValidationReceiptsFromProjectionSnapshot(view.Records)
	if err != nil {
		return nil, err
	}
	existing := receipts[receipt.ConsignmentHash]
	if existing != nil && !sameRGB11ValidationReceiptIdentity(existing, history.MaterialReceipt) {
		return nil, rgb11wallet.ErrValidationReceipt
	}
	type importAllocation struct {
		allocation rgb11wallet.ValidatedAllocation
		utxo       *rgb11wallet.BitcoinUTXO
		binding    *rgb11wallet.CarrierBinding
	}
	owned := make([]importAllocation, 0, len(receipt.Allocations))
	needed := make([]rgb11wallet.ValidatedAllocation, 0, len(receipt.Allocations))
	for _, allocation := range receipt.Allocations {
		utxo, err := evidence.GetUTXO(allocation.OutPoint)
		if err != nil {
			return nil, err
		}
		if utxo == nil {
			continue
		}
		binding, err := p.rgb11CarrierBinding(allocation, utxo)
		if err != nil {
			return nil, err
		}
		if !p.ownsRGB11Carrier(binding, walletScript) {
			continue
		}
		owned = append(owned, importAllocation{allocation: allocation, utxo: utxo, binding: binding})
		needed = append(needed, allocation)
	}
	projectionReceipt, err := rgb11wallet.SelectHistoricalValidationReceipt(history, existing, needed)
	if err != nil {
		return nil, fmt.Errorf("select imported RGB11 contract receipt allocations: %w", err)
	}
	if existing != nil {
		oldHash, hashErr := existing.Hash()
		if hashErr != nil {
			return nil, hashErr
		}
		newHash, hashErr := projectionReceipt.Hash()
		if hashErr != nil {
			return nil, hashErr
		}
		if oldHash != newHash {
			projectionRecords, err = rgb11wallet.RebindLocalReceipt(
				projectionRecords, existing, projectionReceipt,
			)
			if err != nil {
				return nil, err
			}
		}
	}
	if issuing && len(owned) != len(issue.evidence.outputs) {
		return nil, ErrRGB11Inconsistent
	}
	receiptHash, err := projectionReceipt.Hash()
	if err != nil {
		return nil, err
	}
	replacements := make([]rgb11wallet.ProjectionReplacement, 0, len(owned))
	for _, candidate := range owned {
		allocation := candidate.allocation
		commitment := consensus.TaggedHash(consensus.SecretSealCommitmentTag, allocation.SealDisclosure)
		asset := &indexer.AssetInfo{
			Name: allocation.AssetName, Amount: *allocation.Amount.Clone(), BindingSat: 0,
		}
		proof := &rgb11wallet.AllocationProof{
			OutPoint: allocation.OutPoint, AssetName: allocation.AssetName,
			OperationID: allocation.OperationID, AssignmentType: allocation.AssignmentType,
			AssignmentIndex: allocation.AssignmentIndex, StateClass: allocation.StateClass,
			StateData:       append([]byte(nil), allocation.StateData...),
			SealCommitment:  hex.EncodeToString(commitment[:]),
			SealDisclosure:  append([]byte(nil), allocation.SealDisclosure...),
			ConsignmentHash: receipt.ConsignmentHash, ValidationHash: receiptHash,
			WitnessTxID: allocationOutpointTxID(allocation.OutPoint), Status: "valid",
			CarrierBinding: candidate.binding,
		}
		if issuing {
			proof.Confirmations = candidate.utxo.Confirmations
			if proof.Confirmations > 0 {
				proof.Status = "settled"
			}
		}
		output := indexer.NewTxOutput(candidate.utxo.Value)
		output.OutPointStr = allocation.OutPoint
		output.OutValue.PkScript = append([]byte(nil), candidate.utxo.PkScript...)
		replacements = append(replacements, rgb11wallet.ProjectionReplacement{
			Output: output, Asset: asset, Proof: proof,
		})
	}
	projectionRecords, err = rgb11wallet.AddLocalConsignment(
		projectionRecords, raw, projectionReceipt, replacements,
	)
	if err != nil {
		return nil, err
	}
	contractFile, _, err := rgb11ContractFromValidatedHistory(raw, receipt.ContractID)
	if err != nil {
		return nil, err
	}
	projectionRecords, err = rgb11wallet.AddLocalContract(
		projectionRecords, receipt.ContractID, contractFile,
	)
	if err != nil {
		return nil, err
	}
	candidate := *current
	candidate.ProjectionRecords = projectionRecords
	if issuing {
		err = p.commitRGB11Issue(ctx, current, &candidate, info, raw, issue.evidence)
	} else {
		_, err = p.applyRGB11CandidateSnapshot(ctx, current, &candidate)
	}
	if err != nil {
		return nil, err
	}
	result := &RGB11ImportResult{
		ContractID: container.ContractID, SchemaID: container.SchemaID,
		AssetName: info.AssetName, Receipt: receipt, Projected: len(replacements),
	}
	p.accountManagementOwner().NotifyAccountChanged()
	return result, nil
}

// sameRGB11ValidationReceiptIdentity compares the immutable identity fields
// that bind a validation to a raw consignment. EngineBuildID, StateHash,
// ValidatedAt, and Allocations are validation-time facts and can differ when
// the same contract consignment is revalidated against a later Bitcoin view.
// The original receipt remains stored because existing proof hashes bind it.
func sameRGB11ValidationReceiptIdentity(existing, fresh *rgb11wallet.ValidationReceipt) bool {
	return existing != nil && fresh != nil &&
		existing.Version == fresh.Version &&
		existing.ConsignmentHash == fresh.ConsignmentHash &&
		existing.ContractID == fresh.ContractID &&
		existing.SchemaID == fresh.SchemaID &&
		existing.TransferID == fresh.TransferID &&
		existing.Status == fresh.Status
}

// rgb11FreshAllocationsAreRetained permits current validation to return a
// subset of allocations from the original contract receipt (for example after
// its genesis carrier has been spent), but it never permits a new or changed
// full Opout, asset, amount, seal, state, or carrier commitment to reuse that
// historical receipt.
func rgb11FreshAllocationsAreRetained(retained, fresh []rgb11wallet.ValidatedAllocation) bool {
	used := make([]bool, len(retained))
	for _, candidate := range fresh {
		matched := false
		for index, previous := range retained {
			if used[index] || previous.OutPoint != candidate.OutPoint ||
				previous.AssetName != candidate.AssetName || previous.Amount.Cmp(&candidate.Amount) != 0 ||
				previous.OperationID != candidate.OperationID ||
				previous.AssignmentType != candidate.AssignmentType ||
				previous.AssignmentIndex != candidate.AssignmentIndex ||
				previous.StateClass != candidate.StateClass ||
				!bytes.Equal(previous.StateData, candidate.StateData) ||
				!bytes.Equal(previous.SealDisclosure, candidate.SealDisclosure) ||
				previous.SealBlinding != candidate.SealBlinding ||
				previous.WitnessTxPtr != candidate.WitnessTxPtr ||
				previous.CommitmentMethod != candidate.CommitmentMethod ||
				!bytes.Equal(previous.CarrierInternalKey, candidate.CarrierInternalKey) ||
				!bytes.Equal(previous.TapretRoot, candidate.TapretRoot) ||
				!bytes.Equal(previous.TapretProof, candidate.TapretProof) {
				continue
			}
			used[index] = true
			matched = true
			break
		}
		if !matched {
			return false
		}
	}
	return true
}

// RGBContract.AssetSpec commits optional details in genesis global 2000.
// This projection runs only after the schema and its globals were validated.
func rgb11AssetDescription(genesis strict_types.Value) string {
	const assetSpecGlobal = 2000
	globals, _ := genesis.Field("globals")
	for _, entry := range globals.Unwrap().Entries {
		id, ok := entry.Key.Unwrap().Uint64()
		if !ok || id != assetSpecGlobal {
			continue
		}
		states := entry.Value.Unwrap().Items
		if len(states) != 1 {
			break
		}
		raw, ok := states[0].Bytes()
		if !ok {
			break
		}
		registry, err := strict_types.RC2Registry()
		if err != nil {
			break
		}
		spec, err := registry.Decode("RGBContract", "AssetSpec", raw)
		if err != nil {
			break
		}
		details, ok := spec.Field("details")
		if ok && details.Name == "some" && details.Inner != nil {
			text, _ := details.Inner.TextValue()
			return text
		}
		break
	}
	return ""
}

func rgb11TickerInfoFromValidatedContract(container *coreconsignment.Container,
	receipt *rgb11wallet.ValidationReceipt) (*indexer.TickerInfo, error) {

	if container == nil || receipt == nil || container.ContractID == "" ||
		container.ContractID != receipt.ContractID || container.SchemaID != receipt.SchemaID {
		return nil, rgb11wallet.ErrValidationReceipt
	}
	descriptor, err := schemas.ByKind(container.GenesisReport.Kind)
	if err != nil {
		return nil, err
	}
	assetType := indexer.ASSET_TYPE_FT
	if !descriptor.Fungible {
		assetType = indexer.ASSET_TYPE_NFT
	}
	schemaValue, typeSystem := container.SchemaValues()
	genesisValue, _ := container.Value.Field("genesis")
	metadata, err := schemas.ExtractGenesisAssetMetadata(schemaValue, typeSystem, genesisValue)
	if err != nil {
		return nil, err
	}
	assetName, err := rgb11wallet.NewContractAssetKey(container.ContractID, assetType, metadata.Ticker)
	if err != nil {
		return nil, err
	}
	ext := rgb11wallet.TickerExt{
		AssetName: assetName, Ticker: metadata.Ticker,
		NormalizedTicker: rgb11wallet.NormalizeTicker(metadata.Ticker),
		DisplayTicker:    assetName.Ticker, NamingStatus: "origin-unavailable",
		OriginalAssetID: container.ContractID,
		SchemaID:        container.SchemaID, ContractID: container.ContractID,
		ContractHash: receipt.ConsignmentHash, RejectListURL: metadata.RejectListURL,
		ControlMode: descriptor.DefaultControlMode,
		STPAllowed:  ValidateSTPAsset(&assetName, STPOpCommit) == nil, ValidationStatus: "valid",
	}
	extContent, err := json.Marshal(ext)
	if err != nil {
		return nil, err
	}
	idHex, err := rgb11wallet.RGB11ContractIDHex(container.ContractID)
	if err != nil {
		return nil, err
	}
	return &indexer.TickerInfo{
		AssetName: assetName, DisplayName: metadata.DisplayName, Divisibility: int(metadata.Precision),
		ContractID:  idHex,
		Description: rgb11AssetDescription(genesisValue),
		DeployTx:    allocationOutpointTxID(firstAllocationOutpoint(receipt.Allocations)),
		TotalMinted: fmt.Sprintf("%d", metadata.IssuedSupply), MaxSupply: fmt.Sprintf("%d", metadata.MaxSupply), Content: extContent,
	}, nil
}

// withRGB11NamingOrigin runs on import/registration, never in UI observation.
// Failure to obtain a naming origin does not make a valid RGB contract invalid:
// the safe fallback is its complete ContractID, not an invented issuer/address.
func (p *rgb11Manager) withRGB11NamingOrigin(info *indexer.TickerInfo) (*indexer.TickerInfo, error) {
	if p == nil || p.Manager == nil || info == nil {
		return nil, ErrRGB11Inconsistent
	}
	var raw []byte
	var ext rgb11wallet.TickerExt
	if json.Unmarshal(info.Content, &ext) == nil && p.projectionStore != nil && ext.ContractHash != "" {
		raw, _ = p.projectionStore.LoadObject(ext.ContractHash)
	}
	return p.withRGB11NamingOriginFromRaw(info, raw)
}

// withRGB11NamingOriginFromRaw derives optional presentation metadata from an
// object already in a recovery candidate. It avoids requiring the object to be
// written to the live projection store before the candidate commit.
func (p *rgb11Manager) withRGB11NamingOriginFromRaw(info *indexer.TickerInfo, raw []byte) (*indexer.TickerInfo, error) {
	if p == nil {
		return nil, ErrRGB11Inconsistent
	}
	return p.withRGB11NamingOriginWithEvidence(info, raw, p.evidence)
}

func (p *rgb11Manager) withRGB11NamingOriginWithEvidence(info *indexer.TickerInfo, raw []byte,
	evidence rgb11wallet.BitcoinEvidenceProvider) (*indexer.TickerInfo, error) {
	if p == nil || p.Manager == nil || info == nil {
		return nil, ErrRGB11Inconsistent
	}
	var ext rgb11wallet.TickerExt
	if err := json.Unmarshal(info.Content, &ext); err != nil {
		return nil, err
	}
	ext.GenesisAddress = ""
	ext.GenesisOutpoint = ""
	ext.DisplayTicker = info.AssetName.Ticker
	ext.NamingStatus = "origin-unavailable"
	if len(raw) != 0 && evidence != nil && ext.ContractHash != "" {
		if container, err := coreconsignment.Decode(raw); err == nil &&
			container.ContractID == ext.ContractID && rgb11wallet.ContractAssetKeyMatches(info.AssetName, container.ContractID, ext.Ticker) {
			if genesis, ok := container.Value.Field("genesis"); ok {
				outpoints, outpointErr := rgb11wallet.GenesisNamingOutpoints(genesis)
				address, addressErr := rgb11wallet.ResolveGenesisNamingAddress(context.Background(), genesis, evidence, GetChainParam())
				if outpointErr == nil && len(outpoints) > 0 && addressErr == nil {
					if local, err := rgb11wallet.BuildLocalDisplayName(ext.Ticker, address, ""); err == nil {
						ext.GenesisAddress = address
						ext.GenesisOutpoint = outpoints[0].String()
						ext.DisplayTicker = local
						ext.NamingStatus = "local-address"
					}
				}
			}
		}
	}
	content, err := json.Marshal(ext)
	if err != nil {
		return nil, err
	}
	copy := *info
	copy.Content = content
	return &copy, nil
}

func (p *rgb11Manager) rgb11TickerPresentation(info *indexer.TickerInfo) (*RGB11TickerInfo, error) {
	if info == nil || p.projectionStore == nil {
		return nil, ErrRGB11Inconsistent
	}
	if err := validateRGB11TickerInfoName(info); err != nil {
		return nil, err
	}
	var ext rgb11wallet.TickerExt
	if err := json.Unmarshal(info.Content, &ext); err != nil {
		return nil, err
	}
	// Capability is determined by the installed protocol adapter. A persisted
	// pre-upgrade display flag is not an authorization or a permanent denial.
	ext.STPAllowed = ValidateSTPAsset(&info.AssetName, STPOpCommit) == nil
	content, err := json.Marshal(ext)
	if err != nil {
		return nil, err
	}
	copy := *info
	copy.Content = content
	info = &copy
	contractID := ext.ContractID
	label, status := ext.DisplayTicker, ext.NamingStatus
	if label == "" {
		label, status = info.AssetName.Ticker, "origin-unavailable"
	}
	if local, err := p.projectionStore.LoadLocalAssetName(contractID); err == nil {
		label, status = local, "local-custom"
	} else if !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, err
	}
	return &RGB11TickerInfo{
		TickerInfo: info, Ticker: info.AssetName.Ticker, DisplayTicker: label, AssetKey: info.AssetName.String(),
		ContractID: contractID, GenesisAddress: ext.GenesisAddress, NamingStatus: status,
		CanonicalName: info.AssetName.String(), Verified: false,
	}, nil
}

func (p *rgb11Manager) SetRGB11LocalAssetName(contractID, name string) error {
	if p == nil || p.Manager == nil || p.projectionStore == nil {
		return ErrRGB11Inconsistent
	}
	if _, err := p.projectionStore.LoadContractObjectReference(contractID); err != nil {
		if errors.Is(err, indexer.ErrKeyNotFound) {
			return rgb11wallet.ErrInvalidRGB11Asset
		}
		return err
	}
	if err := p.projectionStore.SaveLocalAssetName(contractID, name); err != nil {
		return err
	}
	p.accountManagementOwner().NotifyAccountChanged()
	return nil
}

func (p *rgb11Manager) rgb11ContractIDForAssetName(name indexer.AssetName) (string, error) {
	if p == nil || name.Protocol != rgb11wallet.Protocol {
		return "", rgb11wallet.ErrInvalidRGB11Asset
	}
	lookupName := name
	if name.Type == "control" {
		// An IFA control allocation has a separate projection key, but its
		// authenticated ticker metadata belongs to the fungible asset. Keep
		// the full ContractID check on the original control key below.
		lookupName.Type = indexer.ASSET_TYPE_FT
	}
	if p.projectionStore == nil || !rgb11wallet.IsCanonicalAssetName(lookupName) {
		return "", rgb11wallet.ErrInvalidRGB11Asset
	}
	id, _, err := p.findLocalRGB11Contract(lookupName)
	return id, err
}

// A spend must use the full identity bound by the allocation's validation
// receipt, not a ticker-cache hit (which is only metadata).
func (p *rgb11Manager) rgb11ProofContractID(proof *rgb11wallet.AllocationProof) (string, error) {
	if proof == nil || !rgb11wallet.IsCanonicalAssetName(proof.AssetName) {
		return "", rgb11wallet.ErrInvalidProof
	}
	receipt, err := p.projectionStore.LoadValidationReceipt(proof.ConsignmentHash)
	if err != nil {
		return "", err
	}
	h, err := receipt.Hash()
	if err != nil || h != proof.ValidationHash {
		return "", rgb11wallet.ErrInvalidProof
	}
	for _, allocation := range receipt.Allocations {
		if allocation.AssetName == proof.AssetName && allocation.OperationID == proof.OperationID &&
			allocation.AssignmentType == proof.AssignmentType && allocation.AssignmentIndex == proof.AssignmentIndex {
			return receipt.ContractID, nil
		}
	}
	return "", rgb11wallet.ErrInvalidProof
}

func allocationOutpointTxID(outpoint string) string {
	for index := len(outpoint) - 1; index >= 0; index-- {
		if outpoint[index] == ':' {
			return outpoint[:index]
		}
	}
	return ""
}

func firstAllocationOutpoint(allocations []rgb11wallet.ValidatedAllocation) string {
	if len(allocations) == 0 {
		return ""
	}
	return allocations[0].OutPoint
}

const (
	RGB11RejectReasonList = "reject-list"
	RGB11RejectReasonUser = "user-rejected"
)

var (
	ErrRGB11RejectListUnavailable = errors.New("RGB11 reject list is unavailable")
	ErrRGB11Rejected              = rgb11wallet.ErrRGB11Rejected
)

// RGB11RejectListProvider makes the network policy injectable for deterministic
// wallet tests. The default implementation permits plain HTTP only on loopback
// while the wallet is configured for regtest.

func (p *rgb11Manager) rgb11RejectListProvider() RGB11RejectListProvider {
	if p != nil && p.rgbManager != nil && p.rgbManager.rejectLists != nil {
		return p.rgbManager.rejectLists
	}
	params := GetChainParam()
	allowLoopback := params != nil && params.Net == chaincfg.RegressionNetParams.Net
	return rejectlist.Client{AllowLoopbackHTTP: allowLoopback}
}

func rgb11ContainerRejectListURL(container *coreconsignment.Container) (string, error) {
	if container == nil {
		return "", coreconsignment.ErrContainerType
	}
	schema, types := container.SchemaValues()
	genesis, okGenesis := container.Value.Field("genesis")
	if !okGenesis {
		return "", coreconsignment.ErrContainerType
	}
	metadata, err := schemas.ExtractGenesisAssetMetadata(schema, types, genesis)
	if err != nil {
		return "", err
	}
	return metadata.RejectListURL, nil
}

func (p *rgb11Manager) checkRGB11RejectPolicy(container *coreconsignment.Container,
	checked []operations.Opout) error {
	url, err := rgb11ContainerRejectListURL(container)
	if err != nil || url == "" {
		return err
	}
	list, err := p.rgb11RejectListProvider().Fetch(url)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRGB11RejectListUnavailable, err)
	}
	dag, err := container.OperationDAG()
	if err != nil {
		return err
	}
	for _, opout := range checked {
		if rejected, ok := list.RejectedAncestor(opout, dag); ok {
			return &RGB11RejectListViolation{Checked: opout, Rejected: rejected}
		}
	}
	return nil
}

func rgb11ProofOpout(proof *rgb11wallet.AllocationProof) (operations.Opout, error) {
	if proof == nil || proof.AssignmentType > 0xffff || proof.AssignmentIndex > 0xffff {
		return operations.Opout{}, rgb11wallet.ErrInvalidProof
	}
	operationID, err := hex.DecodeString(proof.OperationID)
	if err != nil || len(operationID) != 32 {
		return operations.Opout{}, rgb11wallet.ErrInvalidProof
	}
	return operations.ParseOpout(fmt.Sprintf("%s/%d/%d", proof.OperationID, proof.AssignmentType, proof.AssignmentIndex))
}

var ErrRGB11WalletLocked = errors.New("RGB11 wallet must be unlocked")

const rgb11InternalReceiveIndexFlag uint32 = 1 << 31

type rgb11PathWallet interface {
	GetPubKeyByPath(change, index uint32) *secp256k1.PublicKey
	GetAddressByPath(change, index uint32) string
	SignRGB11Psbt(*psbt.Packet, map[int]RGB11InputSigningKey) error
}

func rgb11CarrierPath(locator uint32) (change, index uint32) {
	if locator&rgb11InternalReceiveIndexFlag != 0 {
		return 1, locator &^ rgb11InternalReceiveIndexFlag
	}
	return 0, locator
}

func (p *rgb11Manager) newRGB11ReceiveKey() (*rgb11wallet.ReceiveKey, error) {
	pathWallet, ok := p.wallet.(rgb11PathWallet)
	if !ok {
		return nil, errors.New("wallet does not support independent RGB11 receive keys")
	}
	logicalAddress := p.wallet.GetAddress()
	if logicalAddress == "" {
		return nil, ErrRGB11WalletLocked
	}
	for attempt := 0; attempt < 16; attempt++ {
		var entropy [4]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return nil, err
		}
		index := binary.BigEndian.Uint32(entropy[:]) &^ rgb11InternalReceiveIndexFlag
		pubkey := pathWallet.GetPubKeyByPath(1, index)
		address := pathWallet.GetAddressByPath(1, index)
		if pubkey == nil || address == "" {
			return nil, errors.New("derive independent RGB11 receive key")
		}
		script, err := AddrToPkScript(address, GetChainParam())
		if err != nil {
			return nil, err
		}
		if _, err := p.rgbManager.projectionStore.LoadReceiveKey(script); err == nil {
			continue
		} else if !errors.Is(err, indexer.ErrKeyNotFound) {
			return nil, err
		}
		compressed := pubkey.SerializeCompressed()
		return &rgb11wallet.ReceiveKey{
			Version: 1, ScopeIndex: p.wallet.GetSubAccount(), Change: 1, Index: index,
			LogicalAddress: logicalAddress, WitnessScript: script,
			InternalPubKey: append([]byte(nil), compressed[1:]...),
		}, nil
	}
	return nil, errors.New("allocate independent RGB11 receive key")
}

func (p *rgb11Manager) newRGB11BlindReceiveSeal() (*seals.GraphBlindSeal, string, error) {
	selected, err := p.selectRGB11IssueOutpoints(1, 1)
	if err != nil || len(selected) != 1 {
		return nil, "", fmt.Errorf("standard RGB11 blind receive requires one confirmed plain UTXO: %w", err)
	}
	outpoint, err := wire.NewOutPointFromString(selected[0])
	if err != nil {
		return nil, "", err
	}
	var entropy [8]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return nil, "", err
	}
	seal, err := seals.NewGraphBlindSeal(
		outpoint.Hash[:], outpoint.Index, binary.LittleEndian.Uint64(entropy[:]),
	)
	if err != nil {
		return nil, "", err
	}
	return &seal, selected[0], nil
}

func releaseRGB11ReceiveReservationValue(locker *UtxoLocker,
	reservation *rgb11wallet.ReceiveReservation, deleteRecord func() error) error {

	if locker == nil || reservation == nil || strings.TrimSpace(reservation.OutPoint) == "" ||
		strings.TrimSpace(reservation.ReservationID) == "" || deleteRecord == nil {
		return fmt.Errorf("%w: receive reservation has no owner", ErrRGB11Inconsistent)
	}
	if err := locker.ReleaseReservation(
		[]string{reservation.OutPoint}, reservation.ReservationID,
	); err != nil {
		return err
	}
	return deleteRecord()
}

func (p *rgb11Manager) releaseRGB11ReceiveReservation(requestID string) error {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil {
		return ErrRGB11Inconsistent
	}
	reservation, err := p.rgbManager.projectionStore.LoadReceiveReservation(requestID)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return releaseRGB11ReceiveReservationValue(p.utxoLockerL1, reservation, func() error {
		return p.rgbManager.projectionStore.DeleteReceiveReservation(requestID)
	})
}

func (p *rgb11Manager) releaseExpiredRGB11ReceiveReservations(now int64) error {
	reservations, err := p.rgbManager.projectionStore.ListReceiveReservations()
	if err != nil {
		return err
	}
	for _, reservation := range reservations {
		if reservation.Expiry > now {
			continue
		}
		used, err := p.rgb11ReceiveReservationUsed(reservation.RequestID)
		if err != nil {
			return err
		}
		if used {
			continue
		}
		if err := p.releaseRGB11ReceiveReservation(reservation.RequestID); err != nil {
			return err
		}
	}
	// Witness invoices also have a resv even though they reserve no existing UTXO.
	resvs, err := p.loadRGB11Reservations()
	if err != nil {
		return err
	}
	for _, r := range resvs {
		if r.RequestID == "" || r.State != nil || r.Status == RS_CLOSED || r.Expiry == 0 || r.Expiry > now {
			continue
		}
		used, err := p.rgb11ReceiveReservationUsed(r.RequestID)
		if err != nil {
			return err
		}
		if used {
			continue
		}
		r.Status = RS_CLOSED
		if err := SaveReservation(p.db, r); err != nil {
			return err
		}
		p.rgb11ReservationOwner().AddResv(r)
	}
	return nil
}

func (p *rgb11Manager) CreateRGB11Invoice(request RGB11InvoiceRequest) (*corewallet.ReceiveRequest, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.engine == nil || p.wallet == nil {
		return nil, ErrRGB11WalletLocked
	}
	if request.Expiry == 0 {
		request.Expiry = time.Now().Add(24 * time.Hour).Unix()
	}
	network := rgb11InvoiceNetwork(GetChainParam())
	pubkey := p.wallet.GetPubKey()
	if pubkey == nil {
		return nil, ErrRGB11WalletLocked
	}
	amount, err := strconv.ParseUint(request.AmountRaw, 10, 64)
	if err != nil {
		return nil, err
	}
	mode := corewallet.ReceiveMode(strings.ToLower(strings.TrimSpace(request.Mode)))
	if mode == "" {
		mode = corewallet.ReceiveBlind
	}
	transports, standardOnly, err := rgb11ReceiveTransports(request)
	if err != nil {
		return nil, err
	}
	var witnessScript []byte
	var internalXOnly *[32]byte
	var receiveKey *rgb11wallet.ReceiveKey
	var blindSeal *seals.GraphBlindSeal
	var reservedOutpoint string
	var reservationID string
	if mode == corewallet.ReceiveWitness {
		if standardOnly {
			receiveKey, err = p.newRGB11ReceiveKey()
			if err != nil {
				return nil, err
			}
			witnessScript = append([]byte(nil), receiveKey.WitnessScript...)
			if len(receiveKey.InternalPubKey) != 32 {
				return nil, errors.New("invalid independent RGB11 receive public key")
			}
			var xonly [32]byte
			copy(xonly[:], receiveKey.InternalPubKey)
			internalXOnly = &xonly
		} else {
			logicalAddress := p.wallet.GetAddress()
			if logicalAddress == "" {
				return nil, ErrRGB11WalletLocked
			}
			witnessScript, err = AddrToPkScript(logicalAddress, GetChainParam())
			if err != nil {
				return nil, err
			}
			compressed := pubkey.SerializeCompressed()
			if len(compressed) != 33 {
				return nil, ErrRGB11WalletLocked
			}
			var xonly [32]byte
			copy(xonly[:], compressed[1:])
			internalXOnly = &xonly
		}
	} else if mode == corewallet.ReceiveBlind && standardOnly {
		blindSeal, reservedOutpoint, err = p.newRGB11BlindReceiveSeal()
		if err != nil {
			return nil, err
		}
		reservationID, err = newRGB11ReservationID(nil)
		if err != nil {
			return nil, err
		}
	}
	// Build in an ephemeral engine using the original RGB11 API; only the SDK
	// candidate below may publish this request with its recovery/lock records.
	receiveEngine, err := corewallet.NewEngine(corestorage.NewMemoryStore())
	if err != nil {
		return nil, err
	}
	receive, err := receiveEngine.CreateReceive(corewallet.ReceiveParams{
		Mode: mode, BlindSeal: blindSeal,
		ContractID: request.ContractID, SchemaID: request.SchemaID, Network: network,
		Amount: &amount, AssignmentName: request.AssignmentName,
		RecipientID: hex.EncodeToString(pubkey.SerializeCompressed()),
		WitnessVout: request.WitnessVout, WitnessScript: witnessScript,
		InternalXOnly: internalXOnly, Expiry: request.Expiry,
		Transports: transports, StandardOnly: standardOnly,
	})
	if err != nil {
		return nil, err
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return nil, err
	}
	current, err := p.readRGB11Local(walletID)
	if err != nil {
		return nil, err
	}
	candidate := *current
	candidate.EngineRecords, err = rgb11wallet.UpsertEngineSnapshotReceive(
		candidate.EngineRecords, receive,
	)
	if err != nil {
		return nil, err
	}
	if reservedOutpoint != "" {
		candidate.ProjectionRecords, err = rgb11wallet.UpsertLocalReservation(
			candidate.ProjectionRecords, &rgb11wallet.ReceiveReservation{
				Version: 1, RequestID: receive.RequestID,
				OutPoint: reservedOutpoint, ReservationID: reservationID, Expiry: request.Expiry,
			},
		)
		if err != nil {
			return nil, err
		}
	}
	if receiveKey != nil {
		receiveKey.RequestID = receive.RequestID
		candidate.ProjectionRecords, err = rgb11wallet.UpsertLocalReceiveKey(
			candidate.ProjectionRecords, receiveKey,
		)
		if err != nil {
			return nil, err
		}
	}
	if err := p.commitRGB11Local(context.Background(), current, &candidate); err != nil {
		return nil, err
	}
	// The receive request is externally shareable only after its complete local
	// closure (engine request, receive key when required, and reservation) is
	// durable in the local wallet database.
	p.accountManagementOwner().NotifyAccountChanged()
	return receive, nil
}

func rgb11InvoiceNetwork(params *chaincfg.Params) invoicing.ChainNet {
	if params == nil {
		return invoicing.BitcoinTestnet4
	}
	switch params.Net {
	case chaincfg.MainNetParams.Net:
		return invoicing.BitcoinMainnet
	case chaincfg.TestNet3Params.Net:
		return invoicing.BitcoinTestnet3
	case chaincfg.RegressionNetParams.Net:
		return invoicing.BitcoinRegtest
	case chaincfg.SigNetParams.Net:
		return invoicing.BitcoinSignet
	default:
		return invoicing.BitcoinTestnet4
	}
}

func (p *rgb11Manager) GetRGB11ReceiveRequest(requestID string) (*corewallet.ReceiveRequest, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.engine == nil {
		return nil, ErrRGB11Inconsistent
	}
	return p.rgbManager.engine.LoadReceive(requestID)
}

var (
	ErrRGB11InvoiceMismatch = errors.New("RGB11 consignment does not satisfy the wallet invoice")
	ErrRGB11NoAllocation    = errors.New("RGB11 consignment has no allocation for this wallet")
)

// ValidateRGB11Consignment validates and stores an immutable receipt without
// projecting any balance. It is useful for contract import and diagnostics.
func (p *rgb11Manager) ValidateRGB11Consignment(ctx context.Context, raw []byte) (*rgb11wallet.ValidationReceipt, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil || p.rgbManager.evidence == nil {
		return nil, ErrRGB11Inconsistent
	}
	return p.rgbManager.projectionStore.ValidateAndStoreConsignment(ctx, rgb11wallet.NewRGB11ConsensusValidator(), p.rgbManager.evidence, raw)
}

// AcceptRGB11Consignment validates the complete client-side history and then
// projects only the allocation matching the wallet's pre-persisted invoice
// seal. A valid consignment for another wallet never becomes local balance.
func (p *rgb11Manager) AcceptRGB11Consignment(ctx context.Context, requestID string, raw []byte) (*rgb11wallet.ValidationReceipt, error) {
	return p.acceptRGB11Consignment(ctx, requestID, raw, true, "", nil)
}

// PrepareRGB11Consignment validates and stages a standard out-of-band
// consignment before its witness transaction is broadcast. It does not project
// a spendable balance; AcceptRGB11Consignment finalizes the receive after the
// witness becomes visible to Bitcoin evidence.
func (p *rgb11Manager) PrepareRGB11Consignment(ctx context.Context, requestID string,
	raw []byte) (*rgb11wallet.ValidationReceipt, error) {

	if p == nil || p.rgbManager == nil || p.rgbManager.engine == nil {
		return nil, ErrRGB11Inconsistent
	}
	request, err := p.rgbManager.engine.LoadReceive(requestID)
	if err != nil {
		return nil, err
	}
	invoice, err := invoicing.Parse(request.Invoice)
	if err != nil {
		return nil, err
	}
	_, _, _, _, _, transport, err := validateRGB11SendInvoice(invoice, nil, nil)
	if err != nil || transport != "out-of-band" {
		return nil, ErrRGB11OutOfBandRequired
	}
	return p.prepareRGB11Consignment(ctx, requestID, raw, "", nil, true)
}

func (p *rgb11Manager) acceptRGB11Consignment(ctx context.Context, requestID string, raw []byte,
	autoBackup bool, expectedTxID string, expectedVout *uint32) (*rgb11wallet.ValidationReceipt, error) {
	return p.acceptRGB11ConsignmentWithID(ctx, requestID, raw, autoBackup, expectedTxID, expectedVout, "")
}

func (p *rgb11Manager) acceptRGB11ConsignmentWithID(ctx context.Context, requestID string, raw []byte,
	autoBackup bool, expectedTxID string, expectedVout *uint32, localTransferID string) (*rgb11wallet.ValidationReceipt, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.engine == nil {
		return nil, ErrRGB11Inconsistent
	}
	Log.Debugf("RGB snapshot operation: manager=%d source=accept phase=begin", p.rgb11ReservationOwner().debugID)
	result, err := p.runRGB11Candidate(ctx, rgb11CandidateOp{
		kind: rgb11AcceptCandidate, requestID: requestID, raw: raw,
		expectedTxID: expectedTxID, expectedVout: expectedVout, localTransferID: localTransferID,
	})
	if err != nil {
		return nil, err
	}
	Log.Debugf("RGB snapshot operation: manager=%d source=accept phase=committed", p.rgb11ReservationOwner().debugID)
	if autoBackup {
		p.accountManagementOwner().NotifyAccountChanged()
	}
	return result.receipt, nil
}

func (p *rgb11Manager) prepareRGB11Consignment(ctx context.Context, requestID string, raw []byte,
	expectedTxID string, expectedVout *uint32, autoBackup bool) (*rgb11wallet.ValidationReceipt, error) {
	return p.prepareRGB11ConsignmentWithID(ctx, requestID, raw, expectedTxID, expectedVout, autoBackup, "")
}

func (p *rgb11Manager) prepareRGB11ConsignmentWithID(ctx context.Context, requestID string, raw []byte,
	expectedTxID string, expectedVout *uint32, autoBackup bool, localTransferID string) (*rgb11wallet.ValidationReceipt, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.engine == nil {
		return nil, ErrRGB11Inconsistent
	}
	result, err := p.runRGB11Candidate(ctx, rgb11CandidateOp{
		kind: rgb11PrepareCandidate, requestID: requestID, raw: raw,
		expectedTxID: expectedTxID, expectedVout: expectedVout, localTransferID: localTransferID,
	})
	if err != nil {
		return nil, err
	}
	if autoBackup {
		p.accountManagementOwner().NotifyAccountChanged()
	}
	return result.receipt, nil
}

type rgb11ReceiveAllocationMatch struct {
	Allocation rgb11wallet.ValidatedAllocation
	UTXO       *rgb11wallet.BitcoinUTXO
	Binding    *rgb11wallet.CarrierBinding
	TxID       string
	Vout       *uint32
}

func (p *rgb11Manager) matchRGB11ReceiveAllocation(receipt *rgb11wallet.ValidationReceipt,
	request *corewallet.ReceiveRequest, invoice *invoicing.Invoice,
	preparedOutputs map[string]*rgb11wallet.BitcoinUTXO, expectedTxID string,
	expectedVout *uint32, scoped ...rgb11wallet.BitcoinEvidenceProvider) (*rgb11ReceiveAllocationMatch, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.evidence == nil ||
		receipt == nil || request == nil || invoice == nil {
		return nil, ErrRGB11Inconsistent
	}
	evidence := p.rgbManager.evidence
	if len(scoped) != 0 {
		evidence = scoped[0]
	}
	if expectedTxID != "" && !validRGB11TxID(expectedTxID) {
		return nil, ErrRGB11InvoiceMismatch
	}
	walletScript, err := AddrToPkScript(p.wallet.GetAddress(), GetChainParam())
	if err != nil {
		return nil, err
	}
	var invoiceSeal [32]byte
	var witnessScript []byte
	switch invoice.Beneficiary.Kind {
	case invoicing.BeneficiaryBlindedSeal:
		concealed, err := request.Seal.Conceal()
		if err != nil || !bytes.Equal(invoice.Beneficiary.BlindedSeal[:], concealed[:]) {
			return nil, ErrRGB11InvoiceMismatch
		}
		invoiceSeal = [32]byte(concealed)
	case invoicing.BeneficiaryWitnessVout:
		witnessScript, err = invoice.Beneficiary.WitnessScript()
		if err != nil || !bytes.Equal(request.WitnessScript, witnessScript) {
			return nil, ErrRGB11InvoiceMismatch
		}
	default:
		return nil, ErrRGB11InvoiceMismatch
	}

	matches := make([]*rgb11ReceiveAllocationMatch, 0, 1)
	for _, allocation := range receipt.Allocations {
		if allocation.AssignmentType != 4000 {
			continue
		}
		allocationTxID, _, ok := strings.Cut(allocation.OutPoint, ":")
		vout, validVout := outpointVout(allocation.OutPoint)
		if !ok || !validVout || !validRGB11TxID(allocationTxID) {
			continue
		}
		candidateTxID := allocationTxID
		candidateVout := (*uint32)(nil)
		switch invoice.Beneficiary.Kind {
		case invoicing.BeneficiaryBlindedSeal:
			matched, err := rgb11AllocationMatchesBlindSeal(allocation, request.Seal, invoiceSeal)
			if err != nil {
				return nil, err
			}
			if !matched {
				continue
			}
			if validRGB11TxID(allocation.WitnessTxID) {
				candidateTxID = allocation.WitnessTxID
			}
		case invoicing.BeneficiaryWitnessVout:
			if !allocation.WitnessTxPtr {
				continue
			}
			if allocation.WitnessTxID != "" &&
				(!validRGB11TxID(allocation.WitnessTxID) || allocation.WitnessTxID != allocationTxID) {
				continue
			}
			if expectedTxID != "" && allocationTxID != expectedTxID {
				continue
			}
			if expectedVout != nil && vout != *expectedVout {
				continue
			}
			value := vout
			candidateVout = &value
		}
		if expectedTxID != "" && candidateTxID != expectedTxID {
			continue
		}

		utxo := preparedOutputs[allocation.OutPoint]
		if utxo == nil {
			utxo, err = evidence.GetUTXO(allocation.OutPoint)
			if err != nil {
				return nil, err
			}
		}
		if utxo == nil || utxo.OutPoint != allocation.OutPoint ||
			(invoice.Beneficiary.Kind == invoicing.BeneficiaryWitnessVout &&
				!bytes.Equal(utxo.PkScript, witnessScript)) {
			continue
		}
		binding, err := p.rgb11CarrierBindingForRequest(allocation, utxo, request)
		if err != nil || !p.ownsRGB11Carrier(binding, walletScript) {
			if invoice.Beneficiary.Kind == invoicing.BeneficiaryBlindedSeal && err != nil {
				return nil, err
			}
			continue
		}
		if invoice.Assignment != nil {
			switch invoice.Assignment.Kind {
			case invoicing.StateAmount:
				if allocation.Amount.Value.Sign() < 0 || !allocation.Amount.Value.IsUint64() ||
					allocation.Amount.Value.Uint64() != uint64(invoice.Assignment.Amount) {
					continue
				}
			case invoicing.StateAllocation:
				if allocation.Amount.Value.Cmp(indexer.NewDefaultDecimal(1).Value) != 0 {
					continue
				}
			}
		}
		matches = append(matches, &rgb11ReceiveAllocationMatch{
			Allocation: allocation, UTXO: utxo, Binding: binding,
			TxID: candidateTxID, Vout: candidateVout,
		})
	}
	if len(matches) == 0 {
		return nil, ErrRGB11NoAllocation
	}
	if len(matches) != 1 {
		return nil, ErrRGB11InvoiceMismatch
	}
	return matches[0], nil
}

func rgb11ReceivedPolicyOpout(allocation rgb11wallet.ValidatedAllocation) ([]operations.Opout, error) {
	opout, err := operations.ParseOpout(fmt.Sprintf("%s/%d/%d",
		allocation.OperationID, allocation.AssignmentType, allocation.AssignmentIndex))
	if err != nil {
		return nil, err
	}
	return []operations.Opout{opout}, nil
}

func rgb11AllocationMatchesBlindSeal(allocation rgb11wallet.ValidatedAllocation,
	expected seals.GraphBlindSeal, invoiceSeal [32]byte) (bool, error) {
	if expected.TxID == nil {
		if !allocation.WitnessTxPtr {
			return false, nil
		}
		vout, ok := outpointVout(allocation.OutPoint)
		if !ok || vout != expected.Vout || allocation.SealBlinding != expected.Blinding {
			return false, nil
		}
		actual := seals.NewWitnessBlindSeal(vout, allocation.SealBlinding)
		concealed, err := actual.Conceal()
		if err != nil {
			return false, err
		}
		return bytes.Equal(concealed[:], invoiceSeal[:]), nil
	}
	actual, err := seals.DecodeGraphBlindSeal(allocation.SealDisclosure)
	if err != nil {
		return false, err
	}
	actualBytes, err := actual.StrictBytes()
	if err != nil {
		return false, err
	}
	expectedBytes, err := expected.StrictBytes()
	if err != nil {
		return false, err
	}
	if !bytes.Equal(actualBytes, expectedBytes) {
		return false, nil
	}
	concealed, err := actual.Conceal()
	if err != nil {
		return false, err
	}
	return bytes.Equal(concealed[:], invoiceSeal[:]), nil
}

func outpointVout(outpoint string) (uint32, bool) {
	_, text, ok := strings.Cut(outpoint, ":")
	if !ok {
		return 0, false
	}
	value, err := strconv.ParseUint(text, 10, 32)
	return uint32(value), err == nil
}

func decodeReceiptSchema(schemaID string) ([32]byte, error) {
	return baid64.Decode32(schemaID, baid64.SchemaIDOptions())
}

const rgb11CarrierValue int64 = 330

var (
	ErrRGB11InsufficientBalance = errors.New("insufficient RGB11 balance")
	ErrRGB11HistoryMerge        = errors.New("selected RGB11 allocations require a history merge")
	ErrRGB11AckRequired         = errors.New("valid recipient ACK is required before broadcast")
	ErrRGB11BatchAckRequired    = errors.New("all RGB11 batch recipient ACKs are required before broadcast")
	ErrRGB11OutOfBandRequired   = errors.New("RGB11 transfer is not a prepared out-of-band transfer")
	ErrRGB11AlreadyBroadcast    = errors.New("RGB11 transfer witness is already visible on Bitcoin")
	ErrRGB11ExpiredCancel       = errors.New("RGB11 transfer is not eligible for expired cancellation")
	ErrRGB11RelayEvidence       = errors.New("RGB11 relay or ACK evidence already exists")
	ErrRGB11AssetPreservation   = errors.New("RGB11 input contains another asset that cannot be preserved")
)

type rgb11SendRecipient struct {
	raw         string
	invoice     *invoicing.Invoice
	amount      uint64
	recipientID string
	relayKey    string
	ackKey      string
	script      []byte
	vout        uint32
	transport   string
}

type rgb11SpendAllocation struct {
	proof           *rgb11wallet.AllocationProof
	asset           *indexer.AssetInfo
	contractID      consensus.ContractID
	target          bool
	inputClaimOwner string
}

// rgb11SpendInputClaim inspects only the candidate selected by the protocol.
// For ordinary sends the locker is authoritative, with no receipt lookups.
func (p *rgb11Manager) rgb11SpendInputClaim(point, payoutContract string) (string, bool, error) {
	var source string
	if claim := p.launchInputClaim; claim != nil {
		if claim.point != point {
			return "", false, nil
		}
		source = string(rgb11LaunchPoolKey("source", point))
	} else if payoutContract != "" {
		source = string(rgb11DepositKey("receive", point))
	}
	protected, available, err := p.utxoLockerL1.inputClaimAvailability(point, source)
	if err != nil || !available {
		return "", false, err
	}
	if !protected {
		return "", p.launchInputClaim == nil, nil
	}
	if p.launchInputClaim != nil {
		// Its fixed source, supply and issuer were validated before selection.
		return source, true, nil
	}
	// A same-outpoint deposit into another contract on this channel does not
	// authorize spending its claim. This is a single exact local receipt read.
	owner := p.accountManagementOwner()
	deposit, err := owner.loadRGB11ContractDeposit(payoutContract, point)
	if errors.Is(err, ErrRGB11ContractInputNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if p.channelSend == nil || deposit.Source.ChannelID != p.channelSend.data.ChannelID {
		return "", false, ErrRGB11PublicIdentityMismatch
	}
	return source, true, nil
}

func (p *rgb11Manager) rgb11SpendInputClaims(selected []rgb11SpendAllocation, targetAmount uint64,
	directAddress bool) (map[string]string, error) {
	if claim := p.launchInputClaim; claim != nil {
		if directAddress || p.channelSend != nil || len(selected) != 1 || !selected[0].target ||
			selected[0].proof == nil || selected[0].proof.OutPoint != claim.point || selected[0].inputClaimOwner == "" ||
			selected[0].asset == nil || selected[0].asset.Name != claim.asset ||
			selected[0].asset.Amount.Value == nil || selected[0].asset.Amount.Precision != claim.value.Precision ||
			targetAmount != claim.value.Value.Uint64() || selected[0].asset.Amount.Cmp(claim.value) != 0 {
			return nil, fmt.Errorf("RGB11 launchpool installation must spend the exact reserved full-supply carrier")
		}
	}
	var sources map[string]string
	for _, allocation := range selected {
		if allocation.inputClaimOwner == "" {
			continue
		}
		if p.launchInputClaim == nil && !directAddress {
			return nil, fmt.Errorf("RGB11 contract input requires a direct public payout")
		}
		if sources == nil {
			sources = make(map[string]string)
		}
		sources[allocation.proof.OutPoint] = allocation.inputClaimOwner
	}
	return sources, nil
}

func groupRGB11Spends(selected []rgb11SpendAllocation, target consensus.ContractID) (
	map[consensus.ContractID][]rgb11SpendAllocation, []consensus.ContractID) {
	groups := make(map[consensus.ContractID][]rgb11SpendAllocation)
	var others []consensus.ContractID
	for _, allocation := range selected {
		id := allocation.contractID
		if id != target && len(groups[id]) == 0 {
			others = append(others, id)
		}
		groups[id] = append(groups[id], allocation)
	}
	sort.Slice(others, func(i, j int) bool { return bytes.Compare(others[i][:], others[j][:]) < 0 })
	return groups, append([]consensus.ContractID{target}, others...)
}

// PrepareRGB11Transfer sends one asset and preserves other RGB state on its inputs.
// A request may contain multiple witness invoices; all recipients share one
// Bitcoin transaction and one official RGB consignment, while transport and
// ACK state remains recipient-specific. It intentionally does not relay or
// broadcast. RBF replacement is outside the first release scope.
func (p *rgb11Manager) PrepareRGB11Transfer(ctx context.Context, request RGB11SendRequest) (*RGB11PreparedTransfer, error) {
	return p.prepareRGB11Transfer(ctx, request, false)
}

const rgb11SendTransition = 10_000

func (p *rgb11Manager) prepareRGB11Transfer(ctx context.Context, request RGB11SendRequest, direct bool) (*RGB11PreparedTransfer, error) {
	return p.prepareRGB11TransferMode(ctx, request, direct, nil, false, !direct)
}

func (p *rgb11Manager) PrepareRGB11Inflation(ctx context.Context, request RGB11InflationRequest) (*RGB11PreparedTransfer, error) {
	if strings.TrimSpace(request.Invoice) == "" {
		return nil, invoicing.ErrInvalidInvoice
	}
	return p.prepareRGB11TransferForEndpointsMode(ctx, RGB11SendRequest{
		Invoice: request.Invoice, FeeRate: request.FeeRate, MinConfirmations: request.MinConfirmations,
	}, false, nil, true)
}

func (p *rgb11Manager) prepareRGB11TransferForEndpoints(ctx context.Context, request RGB11SendRequest,
	direct bool, endpoints []*RGB11AddressEndpoint) (*RGB11PreparedTransfer, error) {
	return p.prepareRGB11TransferForEndpointsMode(ctx, request, direct, endpoints, false)
}

func (p *rgb11Manager) prepareRGB11TransferForEndpointsMode(ctx context.Context, request RGB11SendRequest,
	direct bool, endpoints []*RGB11AddressEndpoint, inflation bool, groups ...[]uint32) (*RGB11PreparedTransfer, error) {
	return p.prepareRGB11TransferMode(ctx, request, direct, endpoints, inflation, false, groups...)
}

func (p *rgb11Manager) prepareRGB11TransferMode(ctx context.Context, request RGB11SendRequest,
	direct bool, endpoints []*RGB11AddressEndpoint, inflation, allowNoExpiry bool, groups ...[]uint32) (*RGB11PreparedTransfer, error) {
	if p.coldCarrierCheckPending() {
		return nil, fmt.Errorf("RGB carriers have not passed startup verification")
	}

	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil || p.rgbManager.evidence == nil || p.wallet == nil {
		return nil, ErrRGB11Inconsistent
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	invoiceTexts := append([]string(nil), request.Invoices...)
	if len(invoiceTexts) == 0 && strings.TrimSpace(request.Invoice) != "" {
		invoiceTexts = []string{request.Invoice}
	}
	if len(invoiceTexts) == 0 || len(invoiceTexts) > 32 {
		return nil, invoicing.ErrInvalidInvoice
	}
	if inflation && len(invoiceTexts) != 1 {
		return nil, invoicing.ErrInvalidInvoice
	}
	if endpoints != nil && len(endpoints) != len(invoiceTexts) {
		return nil, ErrRGB11Inconsistent
	}
	var fallbackContract *consensus.ContractID
	var fallbackAmount *uint64
	if strings.TrimSpace(request.ContractID) != "" || strings.TrimSpace(request.AmountRaw) != "" {
		if len(invoiceTexts) != 1 {
			return nil, invoicing.ErrInvalidInvoice
		}
	}
	if value := strings.TrimSpace(request.ContractID); value != "" {
		contract, err := consensus.ParseContractID(value)
		if err != nil {
			return nil, invoicing.ErrInvalidInvoice
		}
		fallbackContract = &contract
	}
	if value := strings.TrimSpace(request.AmountRaw); value != "" {
		amount, err := strconv.ParseUint(value, 10, 64)
		if err != nil || amount == 0 {
			return nil, invoicing.ErrInvalidInvoice
		}
		fallbackAmount = &amount
	}
	// Only the ordinary manual send entry can accept a missing expiry.
	allowNoExpiry = allowNoExpiry && len(invoiceTexts) == 1 && p.channelSend == nil &&
		p.preview == nil && p.launchInputClaim == nil && len(p.rgb11DepositMemo) == 0
	recipients := make([]rgb11SendRecipient, 0, len(invoiceTexts))
	seenRecipient := make(map[string]struct{}, len(invoiceTexts))
	seenRelay := make(map[string]struct{}, len(invoiceTexts))
	seenAck := make(map[string]struct{}, len(invoiceTexts))
	var contractID consensus.ContractID
	var totalAmount uint64
	nextRecipientVout := uint32(1)
	for index, raw := range invoiceTexts {
		trimmed := strings.TrimSpace(raw)
		invoice, err := invoicing.Parse(trimmed)
		if err != nil {
			return nil, err
		}
		if err := invoice.Validate(time.Now().Unix()); err != nil {
			return nil, err
		}
		currentContract, amount, recipientID, relayKey, ackKey, transport, err :=
			validateRGB11InvoiceMode(invoice, fallbackContract, fallbackAmount, allowNoExpiry)
		if err != nil {
			return nil, err
		}
		if index == 0 {
			contractID = currentContract
		} else if currentContract != contractID {
			return nil, invoicing.ErrInvalidInvoice
		}
		if len(invoiceTexts) > 1 && invoice.Beneficiary.Kind != invoicing.BeneficiaryWitnessVout {
			return nil, fmt.Errorf("RGB11 batch send requires witness invoices")
		}
		if _, ok := seenRecipient[recipientID]; ok && !direct {
			return nil, fmt.Errorf("RGB11 batch contains duplicate recipient")
		}
		if index > 0 && transport != recipients[0].transport {
			return nil, fmt.Errorf("RGB11 batch cannot mix transport modes")
		}
		if relayKey != "" {
			if _, ok := seenRelay[relayKey]; ok {
				return nil, fmt.Errorf("RGB11 batch contains duplicate relay key")
			}
			seenRelay[relayKey] = struct{}{}
		}
		if ackKey != "" {
			if _, ok := seenAck[ackKey]; ok {
				return nil, fmt.Errorf("RGB11 batch contains duplicate ACK key")
			}
			seenAck[ackKey] = struct{}{}
		}
		seenRecipient[recipientID] = struct{}{}
		if ^uint64(0)-totalAmount < amount {
			return nil, rgb11wallet.ErrInvalidProof
		}
		totalAmount += amount
		var script []byte
		var recipientVout uint32
		if invoice.Beneficiary.Kind == invoicing.BeneficiaryWitnessVout {
			script, err = invoice.Beneficiary.WitnessScript()
			recipientVout = nextRecipientVout
			nextRecipientVout++
		}
		if err != nil {
			return nil, err
		}
		recipients = append(recipients, rgb11SendRecipient{
			raw: trimmed, invoice: invoice, amount: amount, recipientID: recipientID,
			relayKey: relayKey, ackKey: ackKey, script: script, vout: recipientVout, transport: transport,
		})
	}
	if request.MinConfirmations == 0 {
		request.MinConfirmations = 1
	}

	targetAssignment := uint32(4000)
	reads := newRGB11PrepareReads(p.rgbManager.evidence, request.MinConfirmations, inflation)
	if len(endpoints) != 0 && !inflation && p.channelSend == nil {
		reads.histories = make(map[consensus.ContractID]rgb11SpendHistory)
	}
	if inflation {
		targetAssignment = 4010
	}
	selected, _, targetAsset, targetClass, targetType, targetTotal, err :=
		p.selectRGB11AllocationsForAssignment(contractID.String(), totalAmount, request.MinConfirmations, targetAssignment, reads)
	if err != nil {
		return nil, err
	}
	if inflation {
		if targetClass != "fungible" || targetType != 4010 {
			return nil, rgb11wallet.ErrInvalidProof
		}
		targetAsset.Type = indexer.ASSET_TYPE_FT
	}
	if len(recipients) > 1 && targetClass != "fungible" {
		return nil, fmt.Errorf("RGB11 batch send supports fungible state only")
	}
	spendGroups, contracts := groupRGB11Spends(selected, contractID)
	base, parentStateHash, err := p.preparedSpendHistory(reads, contractID, spendGroups[contractID])
	if err != nil {
		return nil, err
	}
	if inflation && (base == nil || base.GenesisReport.Kind != schemas.IFA) {
		return nil, fmt.Errorf("RGB11 inflation requires an IFA contract")
	}

	var targetChange []rgb11ChangeSecret
	recipientSecrets := make([][32]byte, 0, 1)
	outputs := make([]operations.TransitionOutput, 0, len(recipients)+1)
	var structuredData []byte
	if targetClass == "structured" {
		for _, allocation := range selected {
			if allocation.target {
				structuredData = append([]byte(nil), allocation.proof.StateData...)
				break
			}
		}
	}
	for _, recipient := range recipients {
		outputType := uint16(targetType)
		if inflation {
			outputType = 4000
		}
		output := operations.TransitionOutput{
			AssignmentType: outputType, Class: targetClass, Amount: recipient.amount,
			Data: append([]byte(nil), structuredData...),
		}
		switch recipient.invoice.Beneficiary.Kind {
		case invoicing.BeneficiaryBlindedSeal:
			copy(output.SecretSeal[:], recipient.invoice.Beneficiary.BlindedSeal[:])
			recipientSecrets = append(recipientSecrets, [32]byte(recipient.invoice.Beneficiary.BlindedSeal))
		case invoicing.BeneficiaryWitnessVout:
			seal, err := seals.RandomWitnessBlindSeal(recipient.vout)
			if err != nil {
				return nil, err
			}
			output.RevealedSeal = &seal
		default:
			return nil, invoicing.ErrInvalidInvoice
		}
		outputs = append(outputs, output)
	}
	changeVout := nextRecipientVout
	if targetTotal > totalAmount {
		if targetClass != "fungible" {
			return nil, ErrRGB11InsufficientBalance
		}
		change, secret, err := newRGB11ChangeOutput(changeVout, uint16(targetType), targetClass, targetTotal-totalAmount, nil)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, change)
		targetChange = append(targetChange, secret)
	}

	targetSpec := &operations.TransitionSpec{TransitionType: rgb11SendTransition, Outputs: outputs}
	if inflation {
		targetSpec.TransitionType = 8000
		remaining := make([]byte, 8)
		issued := make([]byte, 8)
		binary.LittleEndian.PutUint64(remaining, targetTotal-totalAmount)
		binary.LittleEndian.PutUint64(issued, totalAmount)
		targetSpec.Metadata = map[uint16][]byte{1000: remaining}
		targetSpec.Globals = map[uint16][][]byte{2010: {issued}}
	}
	primary, err := buildRGB11SendBundle(contractID, base, spendGroups[contractID], targetSpec, changeVout, targetChange)
	if err != nil {
		return nil, err
	}
	bundles := []rgb11SendBundle{primary}
	for _, id := range contracts[1:] {
		history, _, err := p.preparedSpendHistory(reads, id, spendGroups[id])
		if err != nil {
			return nil, err
		}
		preserved, err := buildRGB11SendBundle(id, history, spendGroups[id], nil, changeVout, nil)
		if err != nil {
			return nil, err
		}
		bundles = append(bundles, preserved)
	}
	messages := make(map[[32]byte][32]byte, len(bundles))
	for _, bundle := range bundles {
		messages[bundle.contractID] = bundle.commitment.BundleID
	}
	tree, err := anchors.NewMPCTree(messages, anchors.MPCMinDepth, psbt.MaxPsbtValueLength)
	if err != nil {
		return nil, err
	}

	recipientScripts := make([][]byte, 0, len(recipients))
	for _, recipient := range recipients {
		if len(recipient.script) != 0 {
			recipientScripts = append(recipientScripts, recipient.script)
		}
	}
	changeScript, err := AddrToPkScript(p.wallet.GetAddress(), GetChainParam())
	if err != nil {
		return nil, err
	}
	if p.channelSend != nil {
		changeScript = p.channelSend.pkScript
	}
	tx, prevFetcher, inputOutpoints, _, _, err := p.buildRGB11WitnessTx(
		selected, recipientScripts, changeScript, anchors.OpretScript(tree.Commitment()), request.FeeRate, reads,
	)
	if err != nil {
		return nil, err
	}
	reservationID, err := newRGB11ReservationID(nil)
	if err != nil {
		return nil, err
	}
	claims, err := p.rgb11SpendInputClaims(selected, totalAmount, endpoints != nil)
	if err != nil {
		return nil, err
	}
	packet, signedTx, signedPSBT, err := buildRGB11PSBT(tx, prevFetcher, bundles, tree, selected, claims)
	if err != nil {
		return nil, err
	}
	if len(recipients) == 1 && recipients[0].transport == RGB11ProxyTransport &&
		recipients[0].invoice.Beneficiary.Kind == invoicing.BeneficiaryWitnessVout &&
		!direct && !inflation && p.channelSend == nil && p.preview == nil && p.launchInputClaim == nil &&
		len(p.rgb11DepositMemo) == 0 && !p.accountManagementOwner().IsServerMode() {
		if err := p.ensureRGB11ProxyAnchor(ctx); err != nil {
			return nil, fmt.Errorf("prepare RGB11 Proxy checkpoint: %w", err)
		}
	}
	reserved := append([]string(nil), inputOutpoints...)
	if p.preview == nil {
		if err := p.reserveRGB11SpendInputs(packet, reservationID); err != nil {
			return nil, err
		}
	}
	reservationCommitted := false
	defer func() {
		if p.preview == nil && !reservationCommitted {
			_ = p.utxoLockerL1.ReleaseReservation(reserved, reservationID)
		}
	}()
	// Prepare never signs a Bitcoin spend. The unsigned witness fixes the RGB
	// commitment and txid; the broadcast boundary signs the exact same body.
	if packet == nil || packet.UnsignedTx == nil || packet.UnsignedTx.TxID() != signedTx.TxID() {
		return nil, ErrRGB11Inconsistent
	}
	witnessBundle, err := primary.witness(packet.UnsignedTx, tree)
	if err != nil {
		return nil, err
	}
	recipientContainer, err := coreconsignment.BuildTransfer(base, witnessBundle, recipientSecrets)
	if err != nil {
		return nil, err
	}
	recipientArmor, err := coreconsignment.EncodeArmor(recipientContainer.Value)
	if err != nil {
		return nil, err
	}
	local, err := primary.localChange(witnessBundle)
	if err != nil {
		return nil, err
	}
	if len(bundles) > 1 && len(local.Seals) != 0 {
		if err := p.checkRGB11PreparedChange(ctx, tx.TxID(), local, reads); err != nil {
			return nil, fmt.Errorf("%w: validate RGB11 change for %s: %w", ErrRGB11AssetPreservation, contractID, err)
		}
	}
	var preservedChanges []rgb11wallet.LocalChange
	for _, bundle := range bundles[1:] {
		witness, err := bundle.witness(packet.UnsignedTx, tree)
		if err != nil {
			return nil, err
		}
		change, err := bundle.localChange(witness)
		if err != nil {
			return nil, err
		}
		if err := p.checkRGB11PreparedChange(ctx, tx.TxID(), change, reads); err != nil {
			return nil, fmt.Errorf("%w: validate returned RGB11 contract %s: %w", ErrRGB11AssetPreservation, bundle.contractID, err)
		}
		preservedChanges = append(preservedChanges, change)
	}
	recipientDecoded, err := coreconsignment.DecodeArmor(recipientArmor)
	if err != nil {
		return nil, err
	}

	var signedRaw bytes.Buffer
	if err := signedTx.Serialize(&signedRaw); err != nil {
		return nil, err
	}
	objectHash := sha256.Sum256([]byte(recipientArmor))
	targetPrecision := 0
	for _, allocation := range selected {
		if allocation.target {
			targetPrecision = allocation.asset.Amount.Precision
			break
		}
	}
	batchID := recipientDecoded.Armor.ID
	transferIDs := make([]string, len(recipients))
	for index := range recipients {
		if len(recipients) == 1 {
			transferIDs[index] = batchID
			continue
		}
		transferIDs[index] = rgb11BatchRecipientID(batchID, uint32(index))
	}
	pendingList := make([]*rgb11wallet.PendingTransfer, 0, len(recipients))
	states := make([]*rgb11wallet.TransferState, 0, len(recipients))
	for index, recipient := range recipients {
		outputOutPoints := make([]string, 0, 2)
		if len(recipient.script) != 0 {
			outputOutPoints = append(outputOutPoints, fmt.Sprintf("%s:%d", signedTx.TxID(), recipient.vout))
		}
		outputOutPoints = append(outputOutPoints, fmt.Sprintf("%s:%d", signedTx.TxID(), changeVout))
		var expiry int64
		if recipient.invoice.Expiry != nil {
			expiry = *recipient.invoice.Expiry
		}
		state := rgb11wallet.TransferState{
			TransferID: transferIDs[index], Direction: "send",
			Asset: indexer.AssetInfo{Name: targetAsset, Amount: indexer.Decimal{
				Precision: targetPrecision, Value: new(big.Int).SetUint64(recipient.amount),
			}, BindingSat: 0},
			RecipientID: recipient.recipientID, Invoice: recipient.raw, InputOutPoints: append([]string(nil), inputOutpoints...),
			OutputOutPoints:  outputOutPoints,
			MinConfirmations: request.MinConfirmations, Expiry: expiry,
			ConsignmentHash: hex.EncodeToString(objectHash[:]), WitnessTxID: signedTx.TxID(),
			AckStatus: "awaiting", Status: "prepared", RelayRecordKey: recipient.relayKey, AckRecordKey: recipient.ackKey,
			RelayDurability: "LOCAL_ONLY", RelayExpiry: expiry,
			ParentStateHash: parentStateHash, RecipientVout: recipient.vout, BatchSize: len(recipients),
			BatchTransferIDs: append([]string(nil), transferIDs...), TransportMode: recipient.transport,
		}
		if len(recipients) > 1 {
			state.BatchID = batchID
		}
		if endpoints != nil {
			if err := p.setRGB11AddressSendState(&state, endpoints[index]); err != nil {
				return nil, err
			}
		}
		pending := &rgb11wallet.PendingTransfer{
			State: state, RecipientConsignment: []byte(recipientArmor), LocalConsignment: local.Consignment,
			SignedTx: append([]byte(nil), signedRaw.Bytes()...), SignedPSBT: append([]byte(nil), signedPSBT...),
			ChangeSeals: local.Seals, PreservedChanges: preservedChanges,
			ReservationID: reservationID, CreatedAt: time.Now().Unix(),
		}
		if p.channelSend != nil {
			data := p.channelSend.data
			pending.ChannelSend = &data
		}
		pendingList = append(pendingList, pending)
		states = append(states, &pending.State)
	}
	if err := setRGBGroups(pendingList, groups); err != nil {
		return nil, err
	}
	changeOutpoints := rgb11PendingChangeOutpoints(pendingList[0])
	if p.preview == nil && len(changeOutpoints) != 0 {
		if err := p.utxoLockerL1.TryReserve(changeOutpoints, sdkcommon.UtxoLockRGBPending, reservationID); err != nil {
			return nil, err
		}
		reserved = append(reserved, changeOutpoints...)
	}
	transferFile, err := coreconsignment.EncodeFile(recipientDecoded)
	if err != nil {
		return nil, err
	}
	if p.preview != nil {
		p.preview.pending = pendingList
		p.preview.inputs = append([]string(nil), inputOutpoints...)
		p.preview.change = changeOutpoints
		return &RGB11PreparedTransfer{
			State: states[0], States: states, RecipientConsignment: recipientArmor,
			RecipientConsignmentBase64: base64.StdEncoding.EncodeToString(transferFile), TxID: signedTx.TxID(),
		}, nil
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return nil, err
	}
	current, err := p.readRGB11Local(walletID)
	if err != nil {
		return nil, err
	}
	// Recheck after reading the publication baseline. Its compare-and-save
	// rejects any later proof change before the prepared journal becomes live.
	if err := p.withBoundRGB11Spend(pendingList[0], nil); err != nil {
		return nil, err
	}
	candidate := *current
	for _, pending := range pendingList {
		candidate.ProjectionRecords, err = rgb11wallet.UpsertLocalPending(
			candidate.ProjectionRecords, pending,
		)
		if err != nil {
			return nil, err
		}
	}
	if p.channelSend != nil {
		if _, err := p.applyRGB11CandidateSnapshot(ctx, current, &candidate); err != nil {
			return nil, err
		}
	} else if err := p.commitRGB11Local(ctx, current, &candidate); err != nil {
		return nil, err
	}
	reservationCommitted = true
	// Persist only after the transaction, all consignments, pending state,
	// and the reservation have formed a complete resumable transfer closure in
	// one projection/lock publication.
	p.accountManagementOwner().NotifyAccountChanged()
	return &RGB11PreparedTransfer{
		State: states[0], States: states, RecipientConsignment: recipientArmor,
		RecipientConsignmentBase64: base64.StdEncoding.EncodeToString(transferFile),
		TxID:                       signedTx.TxID(),
	}, nil
}

func validateRGB11SendInvoice(invoice *invoicing.Invoice, fallbackContract *consensus.ContractID,
	fallbackAmount *uint64) (consensus.ContractID, uint64, string, string, string, string, error) {
	return validateRGB11InvoiceMode(invoice, fallbackContract, fallbackAmount, false)
}

func validateRGB11InvoiceMode(invoice *invoicing.Invoice, fallbackContract *consensus.ContractID,
	fallbackAmount *uint64, allowNoExpiry bool) (consensus.ContractID, uint64, string, string, string, string, error) {
	if invoice == nil ||
		(invoice.Expiry == nil && (!allowNoExpiry || invoice.Beneficiary.Kind != invoicing.BeneficiaryWitnessVout ||
			len(invoice.Transports) != 0)) ||
		(invoice.Beneficiary.Kind != invoicing.BeneficiaryBlindedSeal && invoice.Beneficiary.Kind != invoicing.BeneficiaryWitnessVout) ||
		(invoice.Assignment != nil && invoice.Assignment.Kind != invoicing.StateAmount) {
		return consensus.ContractID{}, 0, "", "", "", "", invoicing.ErrInvalidInvoice
	}
	var contract consensus.ContractID
	switch {
	case invoice.Contract != nil:
		contract = *invoice.Contract
		if fallbackContract != nil && *fallbackContract != contract {
			return consensus.ContractID{}, 0, "", "", "", "", invoicing.ErrInvalidInvoice
		}
	case fallbackContract != nil:
		contract = *fallbackContract
	default:
		return consensus.ContractID{}, 0, "", "", "", "", invoicing.ErrInvalidInvoice
	}
	var amount uint64
	switch {
	case invoice.Assignment != nil:
		amount = uint64(invoice.Assignment.Amount)
		if fallbackAmount != nil && *fallbackAmount != amount {
			return consensus.ContractID{}, 0, "", "", "", "", invoicing.ErrInvalidInvoice
		}
	case fallbackAmount != nil:
		amount = *fallbackAmount
	default:
		return consensus.ContractID{}, 0, "", "", "", "", invoicing.ErrInvalidInvoice
	}
	wantNetwork := rgb11InvoiceNetwork(GetChainParam())
	if invoice.Beneficiary.Network != wantNetwork || amount == 0 {
		return consensus.ContractID{}, 0, "", "", "", "", invoicing.ErrInvalidInvoice
	}
	if len(invoice.UnknownQuery) != 0 {
		return consensus.ContractID{}, 0, "", "", "", "", invoicing.ErrInvalidInvoice
	}
	recipientID, relayKey, ackKey, transport := "", "", "", ""
	if len(invoice.Transports) > 0 {
		if _, err := rgb11ProxyEndpoints(invoice); err != nil {
			return consensus.ContractID{}, 0, "", "", "", "", err
		}
		recipientID = invoice.Beneficiary.String()
		transport = RGB11ProxyTransport
	} else {
		recipientID = invoice.Beneficiary.String()
		transport = "out-of-band"
	}
	if invoice.Beneficiary.Kind == invoicing.BeneficiaryWitnessVout {
		if _, err := invoice.Beneficiary.WitnessScript(); err != nil {
			return consensus.ContractID{}, 0, "", "", "", "", err
		}
	}
	return contract, amount, recipientID, relayKey, ackKey, transport, nil
}

func rgb11InvoiceTransportMode(invoice *invoicing.Invoice) (string, error) {
	if invoice == nil {
		return "", invoicing.ErrInvalidInvoice
	}
	if len(invoice.UnknownQuery) != 0 {
		return "", invoicing.ErrInvalidInvoice
	}
	if len(invoice.Transports) != 0 {
		if _, err := rgb11ProxyEndpoints(invoice); err != nil {
			return "", err
		}
		return RGB11ProxyTransport, nil
	}
	if invoice.Beneficiary.Kind != invoicing.BeneficiaryBlindedSeal &&
		invoice.Beneficiary.Kind != invoicing.BeneficiaryWitnessVout {
		return "", invoicing.ErrInvalidInvoice
	}
	return "out-of-band", nil
}

func (p *rgb11Manager) selectRGB11Allocations(contractID string, amount uint64, minConfirmations uint8) (
	[]rgb11SpendAllocation, string, indexer.AssetName, string, uint32, uint64, error,
) {
	return p.selectRGB11AllocationsForAssignment(contractID, amount, minConfirmations, 4000, nil)
}

func (p *rgb11Manager) selectRGB11AllocationsForAssignment(contractID string, amount uint64,
	minConfirmations uint8, assignmentType uint32, reads *rgb11PrepareReads) (
	[]rgb11SpendAllocation, string, indexer.AssetName, string, uint32, uint64, error,
) {
	targetContract, err := consensus.ParseContractID(contractID)
	if err != nil {
		return nil, "", indexer.AssetName{}, "", 0, 0, err
	}
	excluded := make(map[string]struct{})
	for {
		selected, baseHash, targetAsset, targetClass, targetType, total, err :=
			p.selectRGB11AllocationsOnceForAssignment(contractID, amount, minConfirmations, excluded, assignmentType, reads)
		if err != nil {
			return nil, "", indexer.AssetName{}, "", 0, total, err
		}
		groups, contracts := groupRGB11Spends(selected, targetContract)
		if reads != nil {
			clear(reads.histories)
		}
		var rejected string
		for _, id := range contracts {
			var history rgb11SpendHistory
			rejected, history, err = p.rejectedRGB11Carrier(groups[id])
			if err != nil {
				return nil, "", indexer.AssetName{}, "", 0, 0, err
			}
			if rejected != "" {
				break
			}
			if reads != nil && reads.histories != nil {
				reads.histories[id] = history
			}
		}
		if rejected == "" {
			return selected, baseHash, targetAsset, targetClass, targetType, total, nil
		}
		excluded[rejected] = struct{}{}
	}
}

// Every allocation on a selected Bitcoin input is consumed, including those
// returned as change. Check each against its own contract's policy and DAG.
func (p *rgb11Manager) rejectedRGB11Carrier(group []rgb11SpendAllocation) (string, rgb11SpendHistory, error) {
	base, parentHash, err := p.mergeRGB11SpendHistories(group)
	if err != nil {
		return "", rgb11SpendHistory{}, err
	}
	checked := make([]operations.Opout, 0, len(group))
	byOpout := make(map[operations.Opout]*rgb11wallet.AllocationProof, len(group))
	for _, allocation := range group {
		opout, err := rgb11ProofOpout(allocation.proof)
		if err != nil {
			return "", rgb11SpendHistory{}, err
		}
		checked = append(checked, opout)
		byOpout[opout] = allocation.proof
	}
	err = p.checkRGB11RejectPolicy(base, checked)
	var violation *RGB11RejectListViolation
	if errors.As(err, &violation) {
		proof := byOpout[violation.Checked]
		if proof == nil {
			return "", rgb11SpendHistory{}, err
		}
		proof.PolicyStatus, proof.PolicyReason = "rejected", violation.Rejected.String()
		if p.preview == nil {
			_ = p.rgbManager.projectionStore.SaveProofState(proof)
		}
		return proof.OutPoint, rgb11SpendHistory{}, nil
	}
	status, reason := "allowed", ""
	if err != nil {
		status, reason = "unknown", err.Error()
	}
	for _, proof := range byOpout {
		proof.PolicyStatus, proof.PolicyReason = status, reason
		if p.preview == nil {
			_ = p.rgbManager.projectionStore.SaveProofState(proof)
		}
	}
	return "", rgb11SpendHistory{base: base, parentHash: parentHash}, err
}

func (p *rgb11Manager) selectRGB11AllocationsOnce(contractID string, amount uint64, minConfirmations uint8,
	excluded map[string]struct{}) (
	[]rgb11SpendAllocation, string, indexer.AssetName, string, uint32, uint64, error,
) {
	return p.selectRGB11AllocationsOnceForAssignment(contractID, amount, minConfirmations, excluded, 4000, nil)
}

func (p *rgb11Manager) selectRGB11AllocationsOnceForAssignment(contractID string, amount uint64, minConfirmations uint8,
	excluded map[string]struct{}, assignmentType uint32, reads *rgb11PrepareReads) (
	[]rgb11SpendAllocation, string, indexer.AssetName, string, uint32, uint64, error,
) {
	proofs, blocked, err := p.readRGB11ProofView()
	if err != nil {
		return nil, "", indexer.AssetName{}, "", 0, 0, err
	}
	byOutpoint := make(map[string][]*rgb11wallet.AllocationProof)
	var targets []*rgb11wallet.AllocationProof
	for _, proof := range proofs {
		// Every allocation sharing an input must be preserved, including an
		// allocation whose current proof status prevents selecting it to send.
		byOutpoint[proof.OutPoint] = append(byOutpoint[proof.OutPoint], proof)
		if (proof.Status != "valid" && proof.Status != "settled") || proof.Confirmations < 1 {
			continue
		}
		official, err := p.rgb11ProofContractID(proof)
		if err == nil && official == contractID && proof.AssignmentType == assignmentType &&
			((assignmentType == 4000 && proof.AssetName.Type != "control") ||
				(assignmentType == 4010 && proof.AssetName.Type == "control")) {
			targets = append(targets, proof)
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].OutPoint < targets[j].OutPoint })
	selectedOutpoints := make(map[string]bool)
	selected := make([]rgb11SpendAllocation, 0)
	var baseHash, targetClass string
	var targetAsset indexer.AssetName
	var targetType uint32
	var total uint64
	locked := p.utxoLockerL1.GetLockedUtxoList()
	var payoutContract string
	if p.channelSend != nil && p.channelSend.preserveChannelValue {
		payoutContract = rgb11PublicPayoutContract(&p.channelSend.data)
	}
	for _, target := range targets {
		if _, skip := excluded[target.OutPoint]; skip {
			continue
		}
		if blocked[target.OutPoint] || !rgb11CarrierLockAllowsSpend(locked[target.OutPoint]) {
			continue
		}
		if selectedOutpoints[target.OutPoint] {
			continue
		}
		inputClaimOwner, available, err := p.rgb11SpendInputClaim(target.OutPoint, payoutContract)
		if err != nil {
			return nil, "", indexer.AssetName{}, "", 0, 0, err
		}
		if !available {
			continue
		}
		utxo, err := p.prepareInputUTXO(target.OutPoint, reads)
		if err != nil || utxo == nil || utxo.Confirmations < int64(minConfirmations) {
			continue
		}
		if p.channelSend != nil {
			if p.channelSend.excluded[target.OutPoint] || !bytes.Equal(utxo.PkScript, p.channelSend.pkScript) || !p.rgb11ChannelInputWithinHeight(target.OutPoint) {
				continue
			}
		} else if p.ownsRGB11ChannelScript(utxo.PkScript) {
			continue
		}
		group := byOutpoint[target.OutPoint]
		for _, proof := range group {
			if proof.Status != "valid" && proof.Status != "settled" {
				return nil, "", indexer.AssetName{}, "", 0, 0, fmt.Errorf("%w: %s has %s proof status for %s",
					ErrRGB11AssetPreservation, target.OutPoint, proof.Status, proof.AssetName.String())
			}
			official, err := p.rgb11ProofContractID(proof)
			if err != nil || (official != contractID && (p.channelSend != nil || assignmentType != 4000)) {
				return nil, "", indexer.AssetName{}, "", 0, 0, ErrRGB11HistoryMerge
			}
			id, err := consensus.ParseContractID(official)
			if err != nil {
				return nil, "", indexer.AssetName{}, "", 0, 0, ErrRGB11HistoryMerge
			}
			if baseHash == "" {
				baseHash = proof.ConsignmentHash
			}
			output, err := p.rgbManager.projectionStore.LoadOutput(proof.OutPoint)
			if err != nil {
				return nil, "", indexer.AssetName{}, "", 0, 0, err
			}
			amount := output.GetAsset(&proof.AssetName)
			if amount == nil {
				return nil, "", indexer.AssetName{}, "", 0, 0, rgb11wallet.ErrInvalidProof
			}
			asset := &indexer.AssetInfo{Name: proof.AssetName, Amount: *amount.Clone(), BindingSat: 0}
			isTarget := official == contractID && proof.AssetName == target.AssetName && proof.AssignmentType == target.AssignmentType
			selected = append(selected, rgb11SpendAllocation{proof: proof, asset: asset, contractID: id,
				target: isTarget, inputClaimOwner: inputClaimOwner})
			if isTarget {
				value, err := decimalUint64(&asset.Amount)
				if err != nil || ^uint64(0)-total < value {
					return nil, "", indexer.AssetName{}, "", 0, 0, rgb11wallet.ErrInvalidProof
				}
				if targetClass == "" {
					targetClass, targetType, targetAsset = proof.StateClass, proof.AssignmentType, proof.AssetName
				}
				if proof.StateClass != targetClass || proof.AssignmentType != targetType || proof.AssetName != targetAsset {
					return nil, "", indexer.AssetName{}, "", 0, 0, ErrRGB11HistoryMerge
				}
				total += value
			}
		}
		selectedOutpoints[target.OutPoint] = true
		if total >= amount {
			break
		}
	}
	if total < amount || len(selected) == 0 {
		return nil, "", indexer.AssetName{}, "", 0, total, ErrRGB11InsufficientBalance
	}
	return selected, baseHash, targetAsset, targetClass, targetType, total, nil
}

func (p *rgb11Manager) mergeRGB11SpendHistories(selected []rgb11SpendAllocation) (*coreconsignment.Container, string, error) {
	if p.channelSend != nil && p.channelSend.preserveChannelValue {
		return p.mergeRGB11PublicSpendHistories(selected)
	}
	hashes := make(map[string]struct{})
	for _, allocation := range selected {
		if allocation.proof == nil || allocation.proof.ConsignmentHash == "" {
			return nil, "", rgb11wallet.ErrInvalidProof
		}
		hashes[allocation.proof.ConsignmentHash] = struct{}{}
	}
	ordered := make([]string, 0, len(hashes))
	for hash := range hashes {
		ordered = append(ordered, hash)
	}
	sort.Strings(ordered)
	containers := make([]*coreconsignment.Container, 0, len(ordered))
	stateHasher := sha256.New()
	for _, hash := range ordered {
		raw, err := p.rgbManager.projectionStore.LoadObject(hash)
		if err != nil {
			return nil, "", err
		}
		container, err := coreconsignment.Decode(raw)
		if err != nil {
			return nil, "", err
		}
		receipt, err := p.rgbManager.projectionStore.LoadValidationReceipt(hash)
		if err != nil {
			return nil, "", err
		}
		containers = append(containers, container)
		stateHasher.Write(receipt.StateHash[:])
	}
	merged, err := coreconsignment.MergeHistories(containers...)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrRGB11HistoryMerge, err)
	}
	return merged, hex.EncodeToString(stateHasher.Sum(nil)), nil
}

type rgb11ChangeSecret struct {
	seal   seals.GraphBlindSeal
	secret [32]byte
}

func newRGB11ChangeOutput(vout uint32, assignmentType uint16, class string, amount uint64, data []byte) (operations.TransitionOutput, rgb11ChangeSecret, error) {
	seal, err := seals.RandomWitnessBlindSeal(vout)
	if err != nil {
		return operations.TransitionOutput{}, rgb11ChangeSecret{}, err
	}
	secret, err := seal.Conceal()
	if err != nil {
		return operations.TransitionOutput{}, rgb11ChangeSecret{}, err
	}
	return operations.TransitionOutput{
		AssignmentType: assignmentType, Class: class, Amount: amount,
		Data: append([]byte(nil), data...), SecretSeal: [32]byte(secret),
	}, rgb11ChangeSecret{seal: seal, secret: [32]byte(secret)}, nil
}

func decimalUint64(value *indexer.Decimal) (uint64, error) {
	if value == nil || value.Value == nil || value.Value.Sign() < 0 || !value.Value.IsUint64() {
		return 0, rgb11wallet.ErrInvalidProof
	}
	return value.Value.Uint64(), nil
}

func (p *rgb11Manager) buildRGB11WitnessTx(selected []rgb11SpendAllocation, recipientScripts [][]byte, changeScript, opretScript []byte, feeRate int64, reads *rgb11PrepareReads) (
	*wire.MsgTx, *txscript.MultiPrevOutFetcher, []string, map[int]RGB11InputSigningKey, int64, error,
) {
	if len(recipientScripts) > 32 {
		return nil, nil, nil, nil, 0, invoicing.ErrInvalidInvoice
	}
	if feeRate <= 0 {
		feeRate = p.accountManagementOwner().GetFeeRate()
	}
	if feeRate <= 0 {
		feeRate = 1
	}
	unique := make(map[string]int)
	inputOutpoints := make([]string, 0)
	signingKeys := make(map[int]RGB11InputSigningKey)
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	tx := wire.NewMsgTx(2)
	var inputValue int64
	var channelValue int64
	addInput := func(outpoint string, value int64, pkScript []byte) (int, error) {
		if index, ok := unique[outpoint]; ok {
			return index, nil
		}
		wireOutpoint, err := wire.NewOutPointFromString(outpoint)
		if err != nil {
			return 0, err
		}
		index := len(tx.TxIn)
		txIn := wire.NewTxIn(wireOutpoint, nil, nil)
		txIn.Sequence = wire.MaxTxInSequenceNum - 2
		tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*wireOutpoint, &wire.TxOut{Value: value, PkScript: append([]byte(nil), pkScript...)})
		unique[outpoint] = index
		inputOutpoints = append(inputOutpoints, outpoint)
		inputValue += value
		if p.channelSend != nil && p.channelSend.preserveChannelValue && bytes.Equal(pkScript, p.channelSend.pkScript) {
			channelValue += value
		}
		return index, nil
	}
	walletScript, err := AddrToPkScript(p.wallet.GetAddress(), GetChainParam())
	if err != nil {
		return nil, nil, nil, nil, 0, err
	}
	selectedAssets := make(map[string]map[indexer.AssetName]bool)
	for _, allocation := range selected {
		outpoint := allocation.proof.OutPoint
		if selectedAssets[outpoint] == nil {
			selectedAssets[outpoint] = make(map[indexer.AssetName]bool)
		}
		selectedAssets[outpoint][allocation.proof.AssetName] = true
	}
	for _, allocation := range selected {
		view, err := p.prepareTxOutput(allocation.proof.OutPoint, reads)
		if err != nil {
			return nil, nil, nil, nil, 0, fmt.Errorf("resolve complete asset view for %s: %w", allocation.proof.OutPoint, err)
		}
		if view == nil {
			return nil, nil, nil, nil, 0, fmt.Errorf("resolve complete asset view for %s: %w", allocation.proof.OutPoint, ErrRGB11Inconsistent)
		}
		for index := range view.Assets {
			assetName := &view.Assets[index].Name
			if selectedAssets[allocation.proof.OutPoint][*assetName] || indexer.IsPlainAsset(assetName) {
				continue
			}
			return nil, nil, nil, nil, 0, fmt.Errorf("%w: %s carries %s", ErrRGB11AssetPreservation,
				allocation.proof.OutPoint, assetName.String())
		}
		utxo, err := p.prepareInputUTXO(allocation.proof.OutPoint, reads)
		if err != nil || utxo == nil {
			return nil, nil, nil, nil, 0, fmt.Errorf("resolve RGB11 carrier %s: %w", allocation.proof.OutPoint, err)
		}
		if utxo.OutPoint != view.OutPointStr || utxo.Value != view.Value() ||
			!bytes.Equal(utxo.PkScript, view.OutValue.PkScript) {
			return nil, nil, nil, nil, 0, fmt.Errorf("inconsistent RGB11 carrier %s: %w", allocation.proof.OutPoint, ErrRGB11Inconsistent)
		}
		signingKey := RGB11InputSigningKey{Change: 0, Index: p.wallet.GetSubAccount()}
		if p.channelSend != nil && bytes.Equal(utxo.PkScript, p.channelSend.pkScript) {
			// The peer signature is deliberately deferred until all RGB ACKs.
		} else if binding := allocation.proof.CarrierBinding; binding != nil && binding.CommitmentMethod == "tapret1st" {
			if len(binding.TapretRoot) != sha256.Size || !bytes.Equal(binding.ActualPkScript, utxo.PkScript) ||
				!p.ownsRGB11Carrier(binding, walletScript) {
				return nil, nil, nil, nil, 0, fmt.Errorf("RGB11 Tapret carrier %s is not controlled by active wallet", allocation.proof.OutPoint)
			}
			signingKey.Change, signingKey.Index = rgb11CarrierPath(binding.DerivationIndex)
			signingKey.TaprootMerkleRoot = append([]byte(nil), binding.TapretRoot...)
		} else if binding := allocation.proof.CarrierBinding; binding != nil {
			if !p.ownsRGB11Carrier(binding, walletScript) {
				return nil, nil, nil, nil, 0, fmt.Errorf("RGB11 carrier %s is not controlled by active wallet", allocation.proof.OutPoint)
			}
			signingKey.Change, signingKey.Index = rgb11CarrierPath(binding.DerivationIndex)
		} else if !bytes.Equal(utxo.PkScript, walletScript) {
			return nil, nil, nil, nil, 0, fmt.Errorf("RGB11 carrier %s is not controlled by active wallet", allocation.proof.OutPoint)
		}
		inputIndex, err := addInput(utxo.OutPoint, utxo.Value, utxo.PkScript)
		if err != nil {
			return nil, nil, nil, nil, 0, err
		}
		if existing, ok := signingKeys[inputIndex]; ok {
			if existing.Change != signingKey.Change || existing.Index != signingKey.Index ||
				!bytes.Equal(existing.TaprootMerkleRoot, signingKey.TaprootMerkleRoot) {
				return nil, nil, nil, nil, 0, rgb11wallet.ErrInvalidProof
			}
		} else {
			signingKeys[inputIndex] = signingKey
		}
	}
	tx.AddTxOut(wire.NewTxOut(0, opretScript))
	for _, recipientScript := range recipientScripts {
		if len(recipientScript) == 0 {
			return nil, nil, nil, nil, 0, invoicing.ErrInvalidInvoice
		}
		tx.AddTxOut(wire.NewTxOut(rgb11CarrierValue, recipientScript))
	}
	tx.AddTxOut(wire.NewTxOut(0, changeScript))
	changeIndex := len(tx.TxOut) - 1
	feeChangeIndex := -1
	if p.channelSend != nil && p.channelSend.preserveChannelValue {
		feeChangeIndex = len(tx.TxOut)
		tx.AddTxOut(wire.NewTxOut(0, walletScript))
	}
	if len(p.rgb11DepositMemo) != 0 {
		// The RGB commitment remains the first OP_RETURN. The additional
		// signed commitment binds the public contract and L2 beneficiary.
		tx.AddTxOut(wire.NewTxOut(0, append([]byte(nil), p.rgb11DepositMemo...)))
	}
	recipientValue := int64(len(recipientScripts)) * rgb11CarrierValue

	feeAddress := p.wallet.GetAddress()
	feeScript := walletScript
	if p.channelSend != nil && !p.channelSend.data.PayFeeByLocal {
		feeAddress, feeScript = p.channelSend.data.ChannelID, p.channelSend.pkScript
	}
	var plain []*indexerwire.TxOutputInfo
	var plainIndex int
	plainLoaded := false
	// Keep the lock view refreshed, even when the chosen RGB inputs cover the fee.
	p.utxoLockerL1.Reload(feeAddress)
	loadPlain := func() {
		plain = p.l1IndexerClient.GetUtxoListWithTicker(feeAddress, &indexer.ASSET_PLAIN_SAT)
		p.utxoLockerL1.Reload(feeAddress)
		plainIndex, plainLoaded = len(plain)-1, true
	}
	for {
		var estimate utils.TxWeightEstimator
		for _, input := range tx.TxIn {
			if txscript.IsPayToWitnessScriptHash(prevFetcher.FetchPrevOutput(input.PreviousOutPoint).PkScript) {
				estimate.AddWitnessInput(utils.MultiSigWitnessSize)
			} else {
				estimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
			}
		}
		for _, output := range tx.TxOut {
			estimate.AddTxOutput(output)
		}
		fee := estimate.Fee(feeRate)
		if feeChangeIndex >= 0 && inputValue >= recipientValue+channelValue+rgb11CarrierValue+fee {
			tx.TxOut[changeIndex].Value = channelValue
			tx.TxOut[feeChangeIndex].Value = inputValue - channelValue - recipientValue - fee
			return tx, prevFetcher, inputOutpoints, signingKeys, fee, nil
		}
		if feeChangeIndex < 0 && inputValue >= recipientValue+rgb11CarrierValue+fee {
			tx.TxOut[changeIndex].Value = inputValue - recipientValue - fee
			return tx, prevFetcher, inputOutpoints, signingKeys, fee, nil
		}
		if !plainLoaded {
			loadPlain()
		}
		var candidateFound bool
		for plainIndex >= 0 {
			candidate := plain[plainIndex]
			plainIndex--
			if _, used := unique[candidate.OutPoint]; used || p.isL1SendInputProtected(candidate.OutPoint) ||
				!bytes.Equal(candidate.PkScript, feeScript) {
				continue
			}
			if p.channelSend != nil && (p.channelSend.excluded[candidate.OutPoint] || !p.rgb11ChannelInputWithinHeight(candidate.OutPoint)) {
				continue
			}
			// Fee inputs must remain plain in the complete asset view, too.
			// In particular, a stale plain-UTXO response cannot burn an RGB
			// carrier or an asset newly visible in the detailed indexer view.
			view, err := p.prepareTxOutput(candidate.OutPoint, reads)
			if err != nil {
				return nil, nil, nil, nil, 0, err
			}
			if view == nil {
				return nil, nil, nil, nil, 0, ErrRGB11Inconsistent
			}
			plainOnly := true
			for _, asset := range view.Assets {
				if !indexer.IsPlainAsset(&asset.Name) {
					plainOnly = false
					break
				}
			}
			if !plainOnly {
				continue
			}
			if _, err := addInput(candidate.OutPoint, candidate.Value, candidate.PkScript); err != nil {
				return nil, nil, nil, nil, 0, err
			}
			candidateFound = true
			break
		}
		if !candidateFound {
			return nil, nil, nil, nil, 0, fmt.Errorf("insufficient plain sats for RGB11 fee")
		}
	}
}

func queryValue(invoice *invoicing.Invoice, key string) string {
	if invoice == nil {
		return ""
	}
	for _, param := range invoice.UnknownQuery {
		if param.Key == key {
			return param.Value
		}
	}
	return ""
}

func parseOutpointVout(outpoint string) (uint32, error) {
	separator := strings.LastIndexByte(outpoint, ':')
	if separator < 0 {
		return 0, fmt.Errorf("invalid outpoint")
	}
	value, err := strconv.ParseUint(outpoint[separator+1:], 10, 32)
	return uint32(value), err
}

func (p *rgb11Manager) expectedRGB11TransactionStatus(
	pending *rgb11wallet.PendingTransfer) (*rgb11wallet.BitcoinTxStatus, bool) {
	evidence := p.rgbManager.evidence
	txid := pending.State.WitnessTxID
	status, _ := evidence.GetTxStatus(txid)
	if status != nil && status.TxID == txid && status.Confirmations >= 0 && (status.InMempool || status.Confirmed) {
		return status, true
	}
	if status == nil || status.TxID != txid || status.Confirmations < 0 {
		status = &rgb11wallet.BitcoinTxStatus{TxID: txid}
	}

	outputs := pending.State.OutputOutPoints
	if len(outputs) == 0 {
		return status, false
	}
	tx, err := decodeRGB11BroadcastTx(pending.SignedTx)
	if err != nil || tx.TxID() != txid {
		return status, false
	}
	visibleOutput := func(outpoint string, utxo *rgb11wallet.BitcoinUTXO) bool {
		if utxo == nil || utxo.OutPoint != outpoint || utxo.Confirmations < 0 {
			return false
		}
		point, err := wire.NewOutPointFromString(outpoint)
		if err != nil || point.Hash.String() != txid || uint64(point.Index) >= uint64(len(tx.TxOut)) {
			return false
		}
		output := tx.TxOut[point.Index]
		return utxo.Value == output.Value && bytes.Equal(utxo.PkScript, output.PkScript)
	}
	if batch, ok := evidence.(interface {
		GetUTXOs([]string) (map[string]*rgb11wallet.BitcoinUTXO, error)
	}); ok && len(outputs) > 1 {
		found, err := batch.GetUTXOs(outputs)
		if !errors.Is(err, errRGB11BulkUnsupported) {
			// The transport refuses malformed batches; a per-item failure does
			// not hide independently observed outputs. Compare a positive row
			// with the same frozen transaction, never with another batch item.
			for _, outpoint := range outputs {
				if utxo := found[outpoint]; visibleOutput(outpoint, utxo) {
					return rgb11StatusFromVisibleOutput(txid, utxo), true
				}
			}
			return status, false
		}
	}
	for _, outpoint := range outputs {
		utxo, err := evidence.GetUTXO(outpoint)
		if err == nil && visibleOutput(outpoint, utxo) {
			return rgb11StatusFromVisibleOutput(txid, utxo), true
		}
	}
	return status, false
}

func rgb11StatusFromVisibleOutput(txid string, utxo *rgb11wallet.BitcoinUTXO) *rgb11wallet.BitcoinTxStatus {
	return &rgb11wallet.BitcoinTxStatus{
		TxID: txid, InMempool: utxo.Confirmations == 0, Confirmed: utxo.Confirmations > 0,
		Confirmations: utxo.Confirmations,
	}
}

func (p *rgb11Manager) rgb11RecoveryStateHash() ([32]byte, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil || p.rgbManager.engineStore == nil {
		return [32]byte{}, ErrRGB11Inconsistent
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return [32]byte{}, err
	}
	full, _, err := p.exportRGB11WalletSnapshot(walletID)
	if err != nil {
		return [32]byte{}, err
	}
	recovery, err := rgb11wallet.RecoveryPackageFromSnapshot(full, 0)
	if err != nil {
		return [32]byte{}, err
	}
	if len(recovery.ProjectionRecords) == 0 && len(recovery.EngineRecords) == 0 {
		return sha256.Sum256(nil), nil
	}
	encoded, err := rgb11wallet.EncodeRecoveryPackage(recovery)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

// RefreshRGB11State advances locally restored RGB11 state using the expected
// signed transaction and Bitcoin facts. It never requires the Indexer to name
// the spending transaction: unknown spends remain fail-closed and unresolved.
func (p *rgb11Manager) RefreshRGB11State(ctx context.Context) (result *RGB11RefreshResult, err error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil || p.rgbManager.evidence == nil {
		return nil, ErrRGB11Inconsistent
	}
	manager, err := p.fixedRGB11NetworkScope()
	if err != nil {
		return nil, err
	}
	defer manager.publishRGB11ConsistencyStatus()
	return manager.refreshRGB11State(ctx)
}

// refreshRGB11State uses a fixed scope. Bitcoin calls run without a shared
// lock; applyRGB11CandidateSnapshot checks the captured local baseline.
func (p *rgb11Manager) refreshRGB11State(ctx context.Context) (result *RGB11RefreshResult, err error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.projectionStore == nil ||
		p.rgbManager.engineStore == nil || p.rgbManager.evidence == nil {
		return nil, ErrRGB11Inconsistent
	}
	Log.Debugf("RGB snapshot operation: manager=%d source=refresh phase=begin", p.rgb11ReservationOwner().debugID)
	opResult, err := p.runRGB11Candidate(ctx, rgb11CandidateOp{kind: rgb11RefreshCandidate})
	if err != nil {
		var advance *rgb11TxAdvance
		if errors.As(err, &advance) || errors.Is(err, errRGB11StaleLocal) || errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errRGB11FirstAnchorPending) {
			return nil, err
		}
		if errors.Is(err, ErrRGB11Inconsistent) {
			p.rgbManager.consistencyStatus = "broken"
		} else {
			p.rgbManager.consistencyStatus = "warning"
		}
		if opResult != nil {
			return opResult.refresh, err
		}
		return nil, err
	}
	current, candidate, resolved := opResult.current, opResult.candidate, opResult.resolved
	result = opResult.refresh
	Log.Debugf("RGB snapshot operation: manager=%d source=refresh phase=committed", p.rgb11ReservationOwner().debugID)
	inconsistent, err := rgb11SnapshotInconsistentOutpoints(resolved)
	if err != nil {
		return result, err
	}
	for _, fault := range p.rgb11ScopeState().ProofFaults {
		if !containsString(inconsistent, fault.OutPoint) {
			inconsistent = append(inconsistent, fault.OutPoint)
		}
	}
	result.Inconsistent = inconsistent
	// Count only transitions actually committed by the unified resolver.
	oldTransfers, err := rgb11wallet.TransfersFromProjectionSnapshot(current.ProjectionRecords)
	if err != nil {
		return result, err
	}
	newTransfers, err := rgb11wallet.TransfersFromProjectionSnapshot(resolved.ProjectionRecords)
	if err != nil {
		return result, err
	}
	oldStates := make(map[string]string, len(oldTransfers))
	for _, state := range oldTransfers {
		oldStates[state.TransferID] = state.Status
	}
	builtTransfers, err := rgb11wallet.TransfersFromProjectionSnapshot(candidate.ProjectionRecords)
	if err != nil {
		return result, err
	}
	builtStates := make(map[string]string, len(builtTransfers))
	for _, state := range builtTransfers {
		builtStates[state.TransferID] = state.Status
	}
	result.Conflicted, result.Settled, result.Reorged = 0, 0, 0
	for _, state := range newTransfers {
		if state.Status == "settled" && oldStates[state.TransferID] != "settled" {
			result.Settled++
		}
		if oldStates[state.TransferID] == "settled" && (state.Status == "pending" || state.Status == "orphaned") {
			result.Reorged++
			if state.Status == "orphaned" && builtStates[state.TransferID] == "settled" && result.Unresolved > 0 {
				result.Unresolved--
			}
		}

		if state.Status == "conflicted" && oldStates[state.TransferID] != "conflicted" {
			result.Conflicted++
			if result.Unresolved > 0 {
				result.Unresolved--
			}
		}
	}
	first := rgb11FirstAnchorFrom(ctx)
	if (first == nil || first.pending) && (!sameRGB11SnapshotRecords(current.ProjectionRecords, resolved.ProjectionRecords) ||
		!sameRGB11SnapshotRecords(current.EngineRecords, resolved.EngineRecords)) {
		p.accountManagementOwner().NotifyAccountChanged()
	}
	if len(inconsistent) != 0 {
		p.rgbManager.consistencyStatus = "broken"
		faults := p.rgb11ScopeState().ProofFaults
		causes := []error{ErrRGB11Inconsistent}
		onlyDamage := len(faults) != 0
		for _, fault := range faults {
			onlyDamage = onlyDamage && errors.Is(fault.Cause, rgb11wallet.ErrInvalidProof)
			causes = append(causes, fault)
		}
		cause := errors.Join(causes...)
		if onlyDamage {
			view, err := rgb11wallet.SplitLocalProjection(resolved.ProjectionRecords, faults...)
			if err == nil {
				for _, point := range inconsistent {
					onlyDamage = onlyDamage && view.Points[point]
				}
				if onlyDamage {
					return result, &rgb11IsolatedProofDamage{error: cause, requests: view.Requests}
				}
			}
		}
		return result, cause
	}
	if result.Unresolved > 0 {
		p.rgbManager.consistencyStatus = "warning"
	} else {
		p.rgbManager.consistencyStatus = "ok"
	}
	return result, nil
}

func (p *rgb11Manager) applyRGB11LocalChange(ctx context.Context, pending *rgb11wallet.PendingTransfer,
	status *rgb11wallet.BitcoinTxStatus, historicalSpentOutput ...map[string]bool) error {
	var receipt *rgb11wallet.ValidationReceipt
	// A historical consignment's terminal allocation is no longer a current
	// unspent allocation after a successor consumes it. Retain its original
	// validation receipt, never falsify the current Bitcoin evidence.
	if pending.State.Status == "settled" && status != nil && status.Confirmed &&
		status.Confirmations >= max(int64(pending.State.MinConfirmations), 1) {
		for _, seal := range pending.ChangeSeals {
			outpoint := fmt.Sprintf("%s:%d", pending.State.WitnessTxID, seal.Vout)
			spent, err := p.rgbManager.evidence.GetOutspend(outpoint)
			if err != nil {
				return err
			}
			if spent != nil && spent.Spent {
				receipt, err = p.loadRGB11HistoricalReceipt(pending)
				if err != nil {
					return err
				}
				break
			}
		}
	}
	if receipt == nil {
		validator := rgb11wallet.NewRGB11ValidatorWithReveals(pending.ChangeSeals...)
		var err error
		receipt, err = p.rgbManager.projectionStore.ValidateAndStoreConsignment(ctx, validator, p.rgbManager.evidence, pending.LocalConsignment)
		if err != nil {
			return err
		}
	}
	receiptHash, err := receipt.Hash()
	if err != nil {
		return err
	}
	replacements := make([]rgb11wallet.ProjectionReplacement, 0)
	wantPrefix := pending.State.WitnessTxID + ":"
	for _, allocation := range receipt.Allocations {
		if !strings.HasPrefix(allocation.OutPoint, wantPrefix) || !allocation.WitnessTxPtr {
			continue
		}
		matched := false
		for _, changeSeal := range pending.ChangeSeals {
			if changeSeal.Vout == outpointVoutMust(allocation.OutPoint) && changeSeal.Blinding == allocation.SealBlinding {
				strict, strictErr := changeSeal.StrictBytes()
				matched = strictErr == nil && bytes.Equal(strict, allocation.SealDisclosure)
				if matched {
					break
				}
			}
		}
		if !matched {
			continue
		}
		// Only preserve an already-settled history. Existing erroneous pending
		// records require the explicit offline repair tool, never this path.
		if pending.State.Status == "settled" && status != nil && status.Confirmed &&
			status.Confirmations >= max(int64(pending.State.MinConfirmations), 1) {
			spent, err := p.rgbManager.evidence.GetOutspend(allocation.OutPoint)
			if err != nil {
				return err
			}
			if spent != nil && spent.Spent {
				if err := p.validateRGB11SpentChangeHistory(ctx, pending, receipt, allocation, spent.SpendingTx); err != nil {
					return err
				}
				// Only this fully validated skip may suppress old-owner finalization.
				for _, output := range historicalSpentOutput {
					if output != nil {
						output[allocation.OutPoint] = true
					}
				}
				continue
			}
		}
		utxo, err := p.rgbManager.evidence.GetUTXO(allocation.OutPoint)
		if err != nil || utxo == nil {
			return fmt.Errorf("resolve RGB11 change %s: %w", allocation.OutPoint, err)
		}
		output := indexer.NewTxOutput(utxo.Value)
		output.OutPointStr = allocation.OutPoint
		output.OutValue.PkScript = append([]byte(nil), utxo.PkScript...)
		binding, err := p.rgb11CarrierBinding(allocation, utxo)
		if err != nil {
			return err
		}
		asset := &indexer.AssetInfo{Name: allocation.AssetName, Amount: *allocation.Amount.Clone(), BindingSat: 0}
		commitment := consensus.TaggedHash(consensus.SecretSealCommitmentTag, allocation.SealDisclosure)
		proofStatus := "valid"
		confirmations := int64(0)
		if status != nil && status.Confirmed &&
			status.Confirmations >= max(int64(pending.State.MinConfirmations), 1) {
			proofStatus, confirmations = "settled", status.Confirmations
		} else if status != nil {
			confirmations = status.Confirmations
		}
		proof := &rgb11wallet.AllocationProof{
			OutPoint: allocation.OutPoint, AssetName: allocation.AssetName,
			OperationID: allocation.OperationID, AssignmentType: allocation.AssignmentType,
			AssignmentIndex: allocation.AssignmentIndex, StateClass: allocation.StateClass,
			StateData:       append([]byte(nil), allocation.StateData...),
			SealCommitment:  hex.EncodeToString(commitment[:]),
			SealDisclosure:  append([]byte(nil), allocation.SealDisclosure...),
			ConsignmentHash: receipt.ConsignmentHash, ValidationHash: receiptHash,
			WitnessTxID: pending.State.WitnessTxID, Status: proofStatus, Confirmations: confirmations,
			CarrierBinding: binding,
		}
		replacements = append(replacements, rgb11wallet.ProjectionReplacement{Output: output, Asset: asset, Proof: proof})
	}
	if len(replacements) > 0 {
		if err := p.rgbManager.projectionStore.StageProjections(replacements); err != nil {
			return err
		}
		for _, replacement := range replacements {
			reason := sdkcommon.UtxoLockRGBPending
			if replacement.Proof.Status == "settled" {
				reason = sdkcommon.UtxoLockRGB
			}
			if err := p.utxoLockerL1.SetLockReason(replacement.Proof.OutPoint, reason); err != nil {
				return err
			}
		}
	}
	inputs := make(map[string]bool, len(pending.State.InputOutPoints))
	for _, outpoint := range pending.State.InputOutPoints {
		inputs[outpoint] = true
	}
	proofs, err := p.rgbManager.projectionStore.ListProofs()
	if err != nil {
		return err
	}
	for _, proof := range proofs {
		if !inputs[proof.OutPoint] || proof.Status == "spending" {
			continue
		}
		proof.Status = "spending"
		if err := p.rgbManager.projectionStore.SaveProofState(proof); err != nil {
			return err
		}
		if err := p.utxoLockerL1.SetLockReason(proof.OutPoint, sdkcommon.UtxoLockRGBPending); err != nil {
			return err
		}
	}
	return nil
}

func outpointVoutMust(outpoint string) uint32 {
	vout, _ := outpointVout(outpoint)
	return vout
}
