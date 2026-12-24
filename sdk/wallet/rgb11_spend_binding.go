package wallet

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/anchors"
	"github.com/sat20-labs/rgb11/consensus"
	"github.com/sat20-labs/rgb11/operations"
	corepsbt "github.com/sat20-labs/rgb11/psbt"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// This proprietary input field is private SAT20 signing state, not a peer
// protocol message or a new wallet record. Every input, including a plain fee
// input with zero assignments, owns a field in the already persisted PSBT.
var rgb11SpendInputKey = []byte{0xfc, 5, 'S', 'A', 'T', '2', '0', 1}

var errRGB11SpendInFlight = errors.New("RGB broadcast in progress")

func rgb11SpendInFlight(point string) error {
	return fmt.Errorf("%w: %w for %s", ErrUtxoReserved, errRGB11SpendInFlight, point)
}

const rgb11OpoutBytes = 36 // operation ID, assignment type, assignment index

type rgb11SpendOpout [32 + rgb11OpoutBytes]byte // full contract ID + Opout

type rgb11BoundSpendInput struct {
	point  string
	prev   *wire.TxOut
	source string // exact existing durable claim if a business adapter authorized it
	opouts []rgb11SpendOpout
}

func rgb11SpendOpoutKey(id consensus.ContractID, opout operations.Opout) rgb11SpendOpout {
	var key rgb11SpendOpout
	copy(key[:32], id[:])
	copy(key[32:64], opout.Operation[:])
	binary.LittleEndian.PutUint16(key[64:66], uint16(opout.Type))
	binary.LittleEndian.PutUint16(key[66:68], opout.Number)
	return key
}

func rgb11SpendAssignmentDigest(opout rgb11SpendOpout) [32]byte {
	return sha256.Sum256(opout[:])
}

func sortRGB11SpendOpouts(opouts []rgb11SpendOpout) {
	slices.SortFunc(opouts, func(a, b rgb11SpendOpout) int { return bytes.Compare(a[:], b[:]) })
}

func bindRGB11SpendInputs(packet *psbt.Packet, selected []rgb11SpendAllocation, claims map[string]string) error {
	byPoint := make(map[string][]rgb11SpendOpout)
	for _, allocation := range selected {
		opout, err := rgb11ProofOpout(allocation.proof)
		if err != nil {
			return err
		}
		point := allocation.proof.OutPoint
		byPoint[point] = append(byPoint[point], rgb11SpendOpoutKey(allocation.contractID, opout))
	}
	for i, input := range packet.UnsignedTx.TxIn {
		point := input.PreviousOutPoint.String()
		opouts, source := byPoint[point], claims[point]
		if len(source) > 0xffff || source != "" && len(opouts) == 0 {
			return ErrRGB11AssetPreservation
		}
		delete(byPoint, point)
		sortRGB11SpendOpouts(opouts)
		encoded := append(binary.LittleEndian.AppendUint16(nil, uint16(len(source))), source...)
		for _, opout := range opouts {
			encoded = append(encoded, opout[:]...)
		}
		packet.Inputs[i].Unknowns = append(packet.Inputs[i].Unknowns, &psbt.Unknown{Key: bytes.Clone(rgb11SpendInputKey), Value: encoded})
	}
	if len(byPoint) != 0 {
		return ErrRGB11AssetPreservation
	}
	return nil
}

func rgb11UniquePSBTField(fields []*psbt.Unknown, key []byte) ([]byte, bool) {
	var result []byte
	found := false
	for _, field := range fields {
		if field == nil || !bytes.Equal(field.Key, key) {
			continue
		}
		if found {
			return nil, false
		}
		result, found = field.Value, true
	}
	return result, found
}

// Recover the actual committed Opouts rather than trusting our private field.
// The official global field omits only the strict input map's 2-byte count.
// Its hash is the bundle ID; rebuilding the same MPC tree checks the exact
// OP_RETURN of the persisted transaction, independently of PSBT metadata.
func rgb11CommittedSpendOpouts(packet *psbt.Packet) (map[rgb11SpendOpout]bool, error) {
	if packet == nil || packet.UnsignedTx == nil || len(packet.UnsignedTx.TxOut) == 0 || len(packet.Outputs) == 0 {
		return nil, ErrRGB11AssetPreservation
	}
	entropyKey, err := corepsbt.MPCEntropy().RawKey()
	if err != nil {
		return nil, err
	}
	entropy, ok := rgb11UniquePSBTField(packet.Outputs[0].Unknowns, entropyKey)
	if !ok || len(entropy) != 8 {
		return nil, ErrRGB11AssetPreservation
	}
	messages := make(map[[32]byte][32]byte)
	opouts := make(map[rgb11SpendOpout]bool)
	const pairBytes = rgb11OpoutBytes + 32 // Opout followed by consuming OpID
	for _, field := range packet.Unknowns {
		if field == nil || len(field.Key) == 0 || field.Key[0] != corepsbt.ProprietaryKeyType {
			continue
		}
		key, err := corepsbt.ParseKeyData(field.Key[1:])
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(key.Prefix, corepsbt.RGBPrefix) || key.Subtype != corepsbt.GlobalRGBConsumedBy {
			continue
		}
		count := len(field.Value) / pairBytes
		if len(key.Key) != 32 || count == 0 || count > 0xffff || len(field.Value)%pairBytes != 0 {
			return nil, ErrRGB11AssetPreservation
		}
		id := [32]byte(key.Key)
		if _, duplicate := messages[id]; duplicate {
			return nil, ErrRGB11AssetPreservation
		}
		committedMap := append(binary.LittleEndian.AppendUint16(nil, uint16(count)), field.Value...)
		messages[id] = consensus.TaggedHash(operations.BundleCommitmentTag, committedMap)
		for offset := 0; offset < len(field.Value); offset += pairBytes {
			var opout rgb11SpendOpout
			copy(opout[:32], id[:])
			copy(opout[32:], field.Value[offset:offset+rgb11OpoutBytes])
			if opouts[opout] {
				return nil, ErrRGB11AssetPreservation
			}
			opouts[opout] = true
		}
	}
	if len(opouts) == 0 || packet.UnsignedTx.TxOut[0] == nil || packet.UnsignedTx.TxOut[0].Value != 0 {
		return nil, ErrRGB11AssetPreservation
	}
	tree, err := anchors.NewMPCTreeWithEntropy(messages, anchors.MPCMinDepth, binary.LittleEndian.Uint64(entropy), psbt.MaxPsbtValueLength)
	if err != nil || anchors.VerifyOpretScript(packet.UnsignedTx.TxOut[0].PkScript, tree.Commitment()) != nil {
		return nil, ErrRGB11AssetPreservation
	}
	return opouts, nil
}

func readRGB11SpendBindings(packet *psbt.Packet) ([]rgb11BoundSpendInput, error) {
	committed, err := rgb11CommittedSpendOpouts(packet)
	if err != nil {
		return nil, err
	}
	if len(packet.Inputs) != len(packet.UnsignedTx.TxIn) {
		return nil, ErrRGB11AssetPreservation
	}
	seen := make(map[string]bool, len(packet.Inputs))
	bindings := make([]rgb11BoundSpendInput, 0, len(packet.Inputs))
	for i, input := range packet.UnsignedTx.TxIn {
		point := input.PreviousOutPoint.String()
		data, ok := rgb11UniquePSBTField(packet.Inputs[i].Unknowns, rgb11SpendInputKey)
		if seen[point] || packet.Inputs[i].WitnessUtxo == nil || !ok || len(data) < 2 {
			return nil, ErrRGB11AssetPreservation
		}
		seen[point] = true
		size := int(binary.LittleEndian.Uint16(data[:2]))
		if size > len(data)-2 || (len(data)-2-size)%len(rgb11SpendOpout{}) != 0 {
			return nil, ErrRGB11AssetPreservation
		}
		binding := rgb11BoundSpendInput{point: point, prev: packet.Inputs[i].WitnessUtxo, source: string(data[2 : size+2])}
		data = data[size+2:]
		for len(data) != 0 {
			opout := rgb11SpendOpout(data[:len(rgb11SpendOpout{})])
			if !committed[opout] {
				return nil, ErrRGB11AssetPreservation
			}
			delete(committed, opout)
			binding.opouts = append(binding.opouts, opout)
			data = data[len(opout):]
		}
		if binding.source != "" && len(binding.opouts) == 0 {
			return nil, ErrRGB11AssetPreservation
		}
		sortRGB11SpendOpouts(binding.opouts)
		bindings = append(bindings, binding)
	}
	if len(committed) != 0 {
		return nil, ErrRGB11AssetPreservation
	}
	return bindings, nil
}

// Only this exact input's local output and proofs are read. Proof and output
// records are published together under the reservation -> Locker order.
func (p *rgb11Manager) currentRGB11SpendOpouts(input rgb11BoundSpendInput) ([]rgb11SpendOpout, error) {
	state := p.rgb11ScopeState()
	if state.ReservationConflicts[input.point] {
		return nil, fmt.Errorf("%w: conflicting RGB11 reservation evidence", ErrRGB11AssetPreservation)
	}
	for _, fault := range state.ProofFaults {
		if fault.OutPoint == input.point {
			return nil, ErrRGB11AssetPreservation
		}
	}
	output, err := p.projectionStore.LoadOutput(input.point)
	if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, err
	}
	proofs, err := p.projectionStore.ListProofsAtOutpoint(input.point)
	if err != nil {
		return nil, err
	}
	if output == nil && len(proofs) == 0 {
		return nil, nil
	}
	if output == nil || output.OutPointStr != input.point || output.Value() != input.prev.Value ||
		!bytes.Equal(output.OutValue.PkScript, input.prev.PkScript) {
		return nil, ErrRGB11AssetPreservation
	}
	if len(output.Assets) != len(input.opouts) || len(proofs) != len(output.Assets) {
		return nil, ErrRGB11AssetPreservation
	}
	opouts := make([]rgb11SpendOpout, 0, len(output.Assets))
	for _, asset := range output.Assets {
		proof := proofs[asset.Name]
		if proof == nil || proof.OutPoint != input.point || proof.AssetName != asset.Name ||
			(proof.Status != "valid" && proof.Status != "settled") || !rgb11wallet.IsCanonicalAssetName(asset.Name) {
			return nil, ErrRGB11AssetPreservation
		}
		if proof.Confirmations < 1 {
			// A delivered intent can predate a cold observation. A zero-depth
			// assignment is retained for recovery, not eligible for a new spend.
			return nil, fmt.Errorf("%w: assignment at %s needs Bitcoin verification", ErrRGB11AssetPreservation, input.point)
		}
		delete(proofs, asset.Name)
		receipt, err := p.projectionStore.LoadValidationReceipt(proof.ConsignmentHash)
		if err != nil {
			return nil, err
		}
		hash, err := receipt.Hash()
		if err != nil || hash != proof.ValidationHash {
			return nil, ErrRGB11AssetPreservation
		}
		matches := 0
		for _, allocation := range receipt.Allocations {
			if allocation.OutPoint != input.point || allocation.AssetName != asset.Name {
				continue
			}
			if allocation.OperationID != proof.OperationID || allocation.AssignmentType != proof.AssignmentType ||
				allocation.AssignmentIndex != proof.AssignmentIndex || allocation.StateClass != proof.StateClass ||
				!bytes.Equal(allocation.StateData, proof.StateData) || !bytes.Equal(allocation.SealDisclosure, proof.SealDisclosure) ||
				allocation.Amount.Cmp(&asset.Amount) != 0 {
				return nil, ErrRGB11AssetPreservation
			}
			matches++
		}
		id, err := consensus.ParseContractID(receipt.ContractID)
		if err != nil || matches != 1 {
			return nil, ErrRGB11AssetPreservation
		}
		opout, err := rgb11ProofOpout(proof)
		if err != nil {
			return nil, err
		}
		opouts = append(opouts, rgb11SpendOpoutKey(id, opout))
	}
	sortRGB11SpendOpouts(opouts)
	return opouts, nil
}

// Caller holds both the reservation read and the Locker write gate. A fee
// reservation's own pending reason is not evidence of a carrier. Its original
// reason, a new overlay from another scope, or a live proof is such evidence.
func (p *rgb11Manager) checkRGB11SpendInputsLocked(bindings []rgb11BoundSpendInput, owner string, mustOwn bool) error {
	locker := p.Manager.utxoLockerL1
	for _, input := range bindings {
		lock := locker.lockmap[input.point]
		if locker.confirmedL1InputSpent(input.point) {
			return fmt.Errorf("%w: %s", ErrUtxoReserved, input.point)
		}
		owns := lock != nil && lock.ReservationID == owner && lock.Reason == sdkcommon.UtxoLockRGBPending
		if mustOwn && (!owns || lock.Owner != nil || lock.ManualWalletID != 0) {
			return fmt.Errorf("%w: %s", ErrUtxoReservationOwner, input.point)
		}
		if (input.source != "" || locker.protectedInputActive(input.point)) && !locker.hasExclusiveActiveInputClaim(input.point, input.source) {
			return fmt.Errorf("%w: %s", ErrUtxoReserved, input.point)
		}
		if len(input.opouts) == 0 && lock != nil && (!owns && isRGB11CarrierLock(lock) ||
			owns && (lock.RGB11CarrierReason != "" || lock.ReservationPreviousReason != "")) {
			return fmt.Errorf("%w: fee input %s is an RGB carrier", ErrRGB11AssetPreservation, input.point)
		}
		if lock != nil {
			for _, extra := range lock.RGB11AddedAssignments {
				if !slices.ContainsFunc(input.opouts, func(opout rgb11SpendOpout) bool {
					return rgb11SpendAssignmentDigest(opout) == extra
				}) {
					return fmt.Errorf("%w: an additional assignment at %s is absent from this witness", ErrRGB11AssetPreservation, input.point)
				}
			}
		}
		current, err := p.currentRGB11SpendOpouts(input)
		if err != nil {
			return fmt.Errorf("%w: cannot verify input %s: %w", ErrRGB11AssetPreservation, input.point, err)
		}
		if !slices.Equal(current, input.opouts) {
			return fmt.Errorf("%w: exact assignments changed at %s", ErrRGB11AssetPreservation, input.point)
		}
	}
	return nil
}

func (p *rgb11Manager) reserveRGB11SpendInputs(packet *psbt.Packet, owner string) error {
	if p.Manager.utxoLockerL1 == nil || p.projectionStore == nil {
		return ErrRGB11Inconsistent
	}
	bindings, err := readRGB11SpendBindings(packet)
	if err != nil {
		return err
	}
	points, claims := make([]string, 0, len(bindings)), make(map[string]string)
	for _, input := range bindings {
		points = append(points, input.point)
		if input.source != "" {
			claims[input.point] = input.source
		}
	}
	release := p.beginRGB11ReservationRead()
	defer release()
	return p.Manager.utxoLockerL1.tryReserveChecked(points, sdkcommon.UtxoLockRGBPending, owner, claims,
		func() error { return p.checkRGB11SpendInputsLocked(bindings, owner, false) }, sdkcommon.UtxoLockRGB)
}

func (p *rgb11Manager) withBoundRGB11Spend(pending *rgb11wallet.PendingTransfer, sign func() error) error {
	return p.withRGB11SpendInputGate(pending, sign != nil, nil, sign)
}

func rgb11PendingSpendBindings(pending *rgb11wallet.PendingTransfer) (*wire.MsgTx, []rgb11BoundSpendInput, error) {
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(pending.SignedPSBT), false)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: missing or invalid prepared input bindings", ErrRGB11AssetPreservation)
	}
	tx, err := decodeRGB11BroadcastTx(pending.SignedTx)
	if err != nil || !sameRGB11UnsignedTx(tx, packet.UnsignedTx) || tx.TxID() != pending.State.WitnessTxID {
		return nil, nil, ErrRGB11AssetPreservation
	}
	bindings, err := readRGB11SpendBindings(packet)
	if err != nil {
		return nil, nil, err
	}
	if len(bindings) != len(pending.State.InputOutPoints) {
		return nil, nil, ErrRGB11AssetPreservation
	}
	for i, input := range bindings {
		if input.point != pending.State.InputOutPoints[i] {
			return nil, nil, ErrRGB11AssetPreservation
		}
	}
	return tx, bindings, nil
}

// The callback performs either purely local signing or in-memory publication
// of a permit. Do not hold either lock across an irreversible backend request.
func (p *rgb11Manager) withRGB11SpendInputGate(pending *rgb11wallet.PendingTransfer,
	durable bool, direct *rgb11DirectDispatch, accept func() error) error {
	if pending == nil || pending.ReservationID == "" || p.Manager.utxoLockerL1 == nil || p.projectionStore == nil {
		return ErrRGB11AssetPreservation
	}
	tx, bindings, err := rgb11PendingSpendBindings(pending)
	if err != nil {
		return err
	}
	release := p.beginRGB11ReservationRead()
	defer release()
	if durable {
		if err := p.checkRGB11Dispatch(pending, direct); err != nil {
			return err
		}
		if direct != nil {
			if direct.complete {
				return nil
			}
			if err := p.checkRGB11WitnessQuarantine(tx, true); err != nil {
				return err
			}
		}
	}
	return p.withRGB11InputLocks(func() error {
		if err := p.checkRGB11SpendInputsLocked(bindings, pending.ReservationID, true); err != nil {
			return err
		}
		if accept != nil {
			return accept()
		}
		return nil
	})
}

// Caller holds the reservation read gate. Release all locks before broadcasting.
func (p *rgb11Manager) withRGB11InputLocks(check func() error) error {
	locker := p.Manager.utxoLockerL1
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return err
	}
	frontier := &p.accountManagementOwner().l1CarrierFrontierMu
	frontier.Lock()
	defer frontier.Unlock()
	if err := p.requireRGB11CurrentL1Branch(); err != nil {
		return err
	}
	return check()
}

// Pin the exact checked inputs until this invocation of the backend finishes.
// All scope managers on the active wallet share this Locker. A concurrent local
// proof commit can complete for unrelated points, but not change a pinned input.
func (p *rgb11Manager) pinBoundRGB11Spend(pending *rgb11wallet.PendingTransfer) (func(), error) {
	return p.pinRGB11Spend(pending, false, nil)
}

func (p *rgb11Manager) pinDurableRGB11Spend(pending *rgb11wallet.PendingTransfer) (func(), error) {
	return p.pinRGB11Spend(pending, true, nil)
}

func (p *rgb11Manager) pinRGB11Spend(pending *rgb11wallet.PendingTransfer, durable bool, direct *rgb11DirectDispatch) (func(), error) {
	var release func()
	err := p.withRGB11SpendInputGate(pending, durable, direct, func() error {
		var err error
		release, err = p.Manager.utxoLockerL1.pinRGB11PointsLocked(pending)
		return err
	})
	return release, err
}

// The signed transaction is fixed. Only the original order and its local
// protections matter for replay. Bitcoin decides whether the inputs can spend.
func (p *rgb11Manager) pinRGB11Replay(row *rgb11wallet.PendingTransfer, tx *wire.MsgTx) (func(), error) {
	locker := p.Manager.utxoLockerL1
	if locker == nil || row.ReservationID == "" || len(tx.TxIn) != len(row.State.InputOutPoints) {
		return nil, ErrRGB11AssetPreservation
	}
	unlock := p.beginRGB11ReservationRead()
	defer unlock()
	if err := p.checkRGB11DurableDispatch(row); err != nil {
		return nil, err
	}
	if err := p.checkRGB11WitnessQuarantine(tx, true); err != nil {
		return nil, err
	}
	var release func()
	err := p.withRGB11InputLocks(func() error {
		conflicts := p.rgb11ScopeState().ReservationConflicts
		for i, point := range row.State.InputOutPoints {
			lock := locker.lockmap[point]
			if tx.TxIn[i].PreviousOutPoint.String() != point || lock == nil ||
				lock.ReservationID != row.ReservationID || lock.Reason != sdkcommon.UtxoLockRGBPending ||
				lock.Owner != nil || lock.ManualWalletID != 0 {
				return ErrUtxoReservationOwner
			}
			if conflicts[point] || locker.protectedInputActive(point) || len(lock.RGB11AddedAssignments) != 0 {
				return ErrRGB11AssetPreservation
			}
		}
		var err error
		release, err = locker.pinRGB11PointsLocked(row)
		return err
	})
	return release, err
}

func (locker *UtxoLocker) pinRGB11PointsLocked(pending *rgb11wallet.PendingTransfer) (func(), error) {
	points := pending.State.InputOutPoints
	for _, point := range points {
		if locker.rgbSpendPins[point] != "" {
			return nil, rgb11SpendInFlight(point)
		}
	}
	if locker.rgbSpendPins == nil {
		locker.rgbSpendPins = make(map[string]string, len(points))
	}
	for _, point := range points {
		locker.rgbSpendPins[point] = pending.ReservationID
	}
	return sync.OnceFunc(func() {
		locker.mutex.Lock()
		defer locker.mutex.Unlock()
		for _, point := range points {
			delete(locker.rgbSpendPins, point)
		}
	}), nil
}

// Commit callers hold the reservation write gate from this check through
// durable publication, so no new permit can appear after this comparison.
// A permit's owner is not exempt: the backend uses the earlier exact witness.
func (p *UtxoLocker) checkPinnedRGB11Projection(before, after *RGB11WalletSnapshot) error {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if len(p.rgbSpendPins) == 0 {
		return nil
	}
	if before == nil || after == nil {
		for point := range p.rgbSpendPins {
			return rgb11SpendInFlight(point)
		}
	}
	pointForRecord := func(key string) string {
		if point, ok := strings.CutPrefix(key, "output-"); ok {
			return point
		}
		if proof, ok := strings.CutPrefix(key, "proof-"); ok {
			point, _, _ := strings.Cut(proof, "-")
			return point
		}
		return ""
	}
	previous := make(map[string][]byte)
	for _, record := range before.ProjectionRecords {
		if p.rgbSpendPins[pointForRecord(record.Key)] != "" {
			previous[record.Key] = record.Value
		}
	}
	for _, record := range after.ProjectionRecords {
		point := pointForRecord(record.Key)
		if p.rgbSpendPins[point] == "" {
			continue
		}
		if value, exists := previous[record.Key]; !exists || !bytes.Equal(value, record.Value) {
			return rgb11SpendInFlight(point)
		}
		delete(previous, record.Key)
	}
	for key := range previous {
		return rgb11SpendInFlight(pointForRecord(key))
	}
	return nil
}

// Caller owns the Locker mutex. Rewriting an identical row in an unrelated
// snapshot is harmless, but a pinned reservation cannot be released, changed
// or handed to a different owner while its witness is in flight.
func (p *UtxoLocker) checkPinnedRGB11LockRows(puts map[string]*LockedUtxo, deletes []string) error {
	if len(p.rgbSpendPins) == 0 {
		return nil
	}
	for point, row := range puts {
		if p.rgbSpendPins[point] != "" && !reflect.DeepEqual(p.lockmap[point], row) {
			return rgb11SpendInFlight(point)
		}
	}
	for _, point := range deletes {
		if p.rgbSpendPins[point] != "" {
			return rgb11SpendInFlight(point)
		}
	}
	return nil
}
