package rgb11wallet

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consensus"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	corewallet "github.com/sat20-labs/rgb11/wallet"
)

type SnapshotRecord struct {
	Key   string `json:"key"`
	Value []byte `json:"value"`
}

// SnapshotProofUpdate changes only the chain-derived projection fields for an
// existing allocation proof. It is used to prepare a recovery/refresh snapshot
// before any of its records are published to the wallet database.
type SnapshotProofUpdate struct {
	OutPoint      string
	AssetName     indexer.AssetName
	Status        string
	Confirmations int64
}

// ProofsFromProjectionSnapshot decodes the proof records without consulting a
// live ProjectionStore. The returned proof values are independent copies.
func ProofsFromProjectionSnapshot(records []SnapshotRecord) ([]*AllocationProof, error) {
	proofs := make([]*AllocationProof, 0)
	for _, record := range records {
		if !strings.HasPrefix(record.Key, "proof-") {
			continue
		}
		proof := new(AllocationProof)
		if err := decode(record.Value, proof); err != nil || proof.OutPoint == "" ||
			proof.AssetName.Protocol != Protocol ||
			record.Key != "proof-"+proof.OutPoint+"-"+proof.AssetName.String() {
			return nil, ErrInvalidProof
		}
		proofs = append(proofs, proof)
	}
	return proofs, nil
}

// OutputsFromProjectionSnapshot decodes independently owned output records so
// recovery can compare cached carrier value/script and asset amounts with
// fresh validation evidence before publishing a candidate.
func OutputsFromProjectionSnapshot(records []SnapshotRecord) (map[string]*indexer.TxOutput, error) {
	outputs := make(map[string]*indexer.TxOutput)
	for _, record := range records {
		if !strings.HasPrefix(record.Key, "output-") {
			continue
		}
		outpoint := strings.TrimPrefix(record.Key, "output-")
		output := new(indexer.TxOutput)
		if err := decode(record.Value, output); err != nil || output.OutPointStr != outpoint || outpoint == "" {
			return nil, ErrProjectionMismatch
		}
		if _, exists := outputs[outpoint]; exists {
			return nil, ErrProjectionMismatch
		}
		outputs[outpoint] = output.Clone()
	}
	return outputs, nil
}

// ValidationReceiptsFromProjectionSnapshot decodes the receipt records that
// accompany a projection snapshot. Each receipt remains bound to its storage
// key and committed consignment hash.
func ValidationReceiptsFromProjectionSnapshot(records []SnapshotRecord) (map[string]*ValidationReceipt, error) {
	receipts := make(map[string]*ValidationReceipt)
	for _, record := range records {
		if !strings.HasPrefix(record.Key, "validation-") {
			continue
		}
		hash := strings.TrimPrefix(record.Key, "validation-")
		receipt := new(ValidationReceipt)
		if err := decode(record.Value, receipt); err != nil || receipt.validate(hash) != nil {
			return nil, ErrValidationReceipt
		}
		receipts[hash] = receipt
	}
	return receipts, nil
}

// TransfersFromProjectionSnapshot decodes the operation states from the same
// candidate snapshot used for proofs and objects. It intentionally avoids
// reading live projection/reservation stores while a cold import is being
// resolved.
func TransfersFromProjectionSnapshot(records []SnapshotRecord) ([]*TransferState, error) {
	type transferKey struct {
		direction  string
		transferID string
	}
	byID := make(map[transferKey]*TransferState)
	for _, record := range records {
		switch {
		case strings.HasPrefix(record.Key, "pending-"):
			var pending PendingTransfer
			if err := decode(record.Value, &pending); err != nil || pending.State.TransferID == "" ||
				record.Key != "pending-"+pending.State.TransferID {
				return nil, ErrRGB11Inconsistent
			}
			state := pending.State
			byID[transferKey{direction: state.Direction, transferID: state.TransferID}] = &state
		case strings.HasPrefix(record.Key, "transfer-"):
			var state TransferState
			if err := decode(record.Value, &state); err != nil || state.TransferID == "" ||
				record.Key != "transfer-"+state.TransferID {
				return nil, ErrRGB11Inconsistent
			}
			key := transferKey{direction: state.Direction, transferID: state.TransferID}
			if _, exists := byID[key]; !exists {
				copy := state
				byID[key] = &copy
			}
		}
	}
	states := make([]*TransferState, 0, len(byID))
	for _, state := range byID {
		states = append(states, state)
	}
	sort.Slice(states, func(i, j int) bool {
		if states[i].TransferID != states[j].TransferID {
			return states[i].TransferID < states[j].TransferID
		}
		return states[i].Direction < states[j].Direction
	})
	return states, nil
}

// PendingTransfersFromProjectionSnapshot returns the private operation records
// from one recovery candidate. It is used only to derive their existing
// reservation locks before the candidate is published.
func PendingTransfersFromProjectionSnapshot(records []SnapshotRecord) ([]*PendingTransfer, error) {
	result := make([]*PendingTransfer, 0)
	seen := make(map[string]bool)
	for _, record := range records {
		if !strings.HasPrefix(record.Key, "pending-") {
			continue
		}
		pending := new(PendingTransfer)
		if err := decode(record.Value, pending); err != nil || pending.State.TransferID == "" ||
			record.Key != "pending-"+pending.State.TransferID || seen[pending.State.TransferID] {
			return nil, ErrRGB11Inconsistent
		}
		seen[pending.State.TransferID] = true
		copy := *pending
		result = append(result, &copy)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].State.TransferID < result[j].State.TransferID
	})
	return result, nil
}

// ReceiveReservationsFromProjectionSnapshot decodes the receive-side lock
// records in the same candidate used to build the projection and owner plan.
func ReceiveReservationsFromProjectionSnapshot(records []SnapshotRecord) ([]*ReceiveReservation, error) {
	result := make([]*ReceiveReservation, 0)
	seen := make(map[string]bool)
	for _, record := range records {
		if !strings.HasPrefix(record.Key, "receive-reservation-") {
			continue
		}
		reservation := new(ReceiveReservation)
		if err := decode(record.Value, reservation); err != nil || reservation.RequestID == "" ||
			record.Key != "receive-reservation-"+reservation.RequestID || seen[reservation.RequestID] {
			return nil, ErrRGB11Inconsistent
		}
		seen[reservation.RequestID] = true
		copy := *reservation
		result = append(result, &copy)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].RequestID < result[j].RequestID })
	return result, nil
}

// UpdateProjectionSnapshotProofs returns a validated copy of a projection
// snapshot with the requested proof statuses applied. Every update must match
// exactly one existing proof; callers cannot accidentally publish a partial
// candidate after a missing or duplicate proof identity.
func UpdateProjectionSnapshotProofs(records []SnapshotRecord, updates []SnapshotProofUpdate) ([]SnapshotRecord, error) {
	if len(updates) == 0 {
		result := make([]SnapshotRecord, len(records))
		for i, record := range records {
			result[i] = SnapshotRecord{Key: record.Key, Value: append([]byte(nil), record.Value...)}
		}
		return result, nil
	}
	byKey := make(map[string]SnapshotProofUpdate, len(updates))
	for _, update := range updates {
		if update.OutPoint == "" || update.AssetName.Protocol != Protocol ||
			(update.Status != "valid" && update.Status != "settled" && update.Status != "spending" &&
				update.Status != "inconsistent" && update.Status != "orphaned") {
			return nil, ErrInvalidProof
		}
		key := "proof-" + update.OutPoint + "-" + update.AssetName.String()
		if _, exists := byKey[key]; exists {
			return nil, ErrInvalidProof
		}
		byKey[key] = update
	}
	result := make([]SnapshotRecord, len(records))
	seen := make(map[string]bool, len(updates))
	for i, record := range records {
		result[i] = SnapshotRecord{Key: record.Key, Value: append([]byte(nil), record.Value...)}
		update, ok := byKey[record.Key]
		if !ok {
			continue
		}
		if seen[record.Key] {
			return nil, ErrInvalidProof
		}
		proof := new(AllocationProof)
		if err := decode(record.Value, proof); err != nil || proof.OutPoint != update.OutPoint ||
			proof.AssetName != update.AssetName {
			return nil, ErrInvalidProof
		}
		proof.Status = update.Status
		proof.Confirmations = update.Confirmations
		encoded, err := encode(proof)
		if err != nil {
			return nil, err
		}
		result[i].Value = encoded
		seen[record.Key] = true
	}
	if len(seen) != len(byKey) {
		return nil, ErrInvalidProof
	}
	if err := validateProjectionSnapshot(result); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *ProjectionStore) snapshotPrefix() ([]byte, error) {
	s.mu.RLock()
	scope := s.scope
	s.mu.RUnlock()
	if scope == "" {
		return nil, ErrWalletScope
	}
	return []byte("rgb11-" + scope + "-"), nil
}

func (s *ProjectionStore) ExportSnapshot() ([]SnapshotRecord, error) {
	records, err := s.ReadLocalRecords()
	if err != nil {
		return nil, err
	}
	records, err = normalizeSnapshotRows(records)
	if err != nil {
		return nil, err
	}
	if err := s.ValidateSnapshot(records); err != nil {
		return nil, err
	}
	return records, nil
}

// ReadLocalRecords retains every record, including damaged proof bytes. It is
// a local candidate input, never a validated backup or an import authorization.
func (s *ProjectionStore) ReadLocalRecords() ([]SnapshotRecord, error) {
	prefix, err := s.snapshotPrefix()
	if err != nil {
		return nil, err
	}
	records := make([]SnapshotRecord, 0)
	err = s.db.BatchRead(prefix, false, func(key, value []byte) error {
		if !bytes.HasPrefix(key, prefix) {
			return ErrValidationReceipt
		}
		records = append(records, SnapshotRecord{
			Key: string(append([]byte(nil), key[len(prefix):]...)), Value: append([]byte(nil), value...),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(records, func(i, j int) bool { return records[i].Key < records[j].Key })
	return records, nil
}

// ReadLocalPendingRecords reads only this scope's private transfer journals.
func (s *ProjectionStore) ReadLocalPendingRecords() ([]SnapshotRecord, error) {
	prefix, err := s.snapshotPrefix()
	if err != nil {
		return nil, err
	}
	pendingPrefix := append(bytes.Clone(prefix), []byte("pending-")...)
	var records []SnapshotRecord
	err = s.db.BatchRead(pendingPrefix, false, func(key, value []byte) error {
		if !bytes.HasPrefix(key, pendingPrefix) {
			return ErrValidationReceipt
		}
		records = append(records, SnapshotRecord{Key: string(key[len(prefix):]), Value: bytes.Clone(value)})
		return nil
	})
	sort.Slice(records, func(i, j int) bool { return records[i].Key < records[j].Key })
	return records, err
}

func normalizeSnapshotRows(records []SnapshotRecord) ([]SnapshotRecord, error) {
	records = cloneRecoveryRecords(records)

	// Consignments are represented once by immutable object-<hash> records in
	// snapshots. Runtime pending records are rehydrated on import. Keep the
	// recipient object even after delivery: it may be the only exact copy of the
	// consumer history or the body needed to retry after an uncertain ACK.
	for index := range records {
		if !strings.HasPrefix(records[index].Key, "pending-") {
			continue
		}
		var pending PendingTransfer
		if decode(records[index].Value, &pending) != nil {
			continue
		}
		if len(pending.RecipientConsignment) > 0 {
			hash := sha256.Sum256(pending.RecipientConsignment)
			pending.RecipientObjectHash = hex.EncodeToString(hash[:])
		}
		if len(pending.LocalConsignment) > 0 {
			hash := sha256.Sum256(pending.LocalConsignment)
			pending.LocalObjectHash = hex.EncodeToString(hash[:])
		}
		pending.RecipientConsignment = nil
		pending.LocalConsignment = nil
		encoded, encodeErr := encode(&pending)
		if encodeErr != nil {
			return nil, encodeErr
		}
		records[index].Value = encoded
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Key < records[j].Key })
	return records, nil
}

// SamePendingSnapshotRecord ignores only the snapshot's redundant inline
// consignment copies, which rehydration restores from content-addressed data.
func SamePendingSnapshotRecord(left, right SnapshotRecord) (bool, error) {
	if left.Key != right.Key || !strings.HasPrefix(left.Key, "pending-") || len(right.Value) == 0 {
		return false, nil
	}
	a, err := normalizeSnapshotRows([]SnapshotRecord{left})
	if err != nil {
		return false, err
	}
	b, err := normalizeSnapshotRows([]SnapshotRecord{right})
	if err != nil {
		return false, err
	}
	return bytes.Equal(a[0].Value, b[0].Value), nil
}

func (s *ProjectionStore) ImportSnapshot(records []SnapshotRecord) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if s == nil || s.reservations != nil {
		return ErrRGB11Inconsistent
	}
	batch := s.db.NewWriteBatch()
	if batch == nil {
		return ErrValidationReceipt
	}
	defer batch.Close()
	if err := s.StageSnapshotImport(batch, records); err != nil {
		return err
	}
	return batch.Flush()
}

// StageSnapshotImport validates and stages a scope replacement in the caller's
// shared wallet transaction. The caller owns Flush and Close.
func (s *ProjectionStore) StageSnapshotImport(batch indexer.WriteBatch, records []SnapshotRecord, retained ...map[string][]byte) error {
	if err := s.ValidateSnapshot(records); err != nil {
		return err
	}
	records, err := rehydratePendingSnapshotRecords(records)
	if err != nil {
		return err
	}
	prefix, err := s.snapshotPrefix()
	if err != nil {
		return err
	}
	return stageSnapshotRecords(s.db, batch, prefix, records, retained...)
}

func (s *ProjectionStore) ValidateSnapshot(records []SnapshotRecord) error {
	return validateProjectionSnapshot(records)
}

func validateProjectionSnapshot(records []SnapshotRecord) error {
	return validateProjectionRecords(records, false)
}

func validateProjectionRecords(records []SnapshotRecord, local bool) error {
	objects := make(map[string][]byte)
	receipts := make(map[string]*ValidationReceipt)
	outputs := make(map[string]*indexer.TxOutput)
	proofs := make([]*AllocationProof, 0)
	pendings := make([]*PendingTransfer, 0)
	contractObjects := make(map[string]string)
	assetOwners := make(map[indexer.AssetName]string)
	seen := make(map[string]bool)
	namingContracts := make(map[string]bool)
	for _, record := range records {
		if record.Key == "" || len(record.Value) == 0 || seen[record.Key] {
			return ErrValidationReceipt
		}
		seen[record.Key] = true
		switch {
		case strings.HasPrefix(record.Key, "local-name-"):
			id := strings.TrimPrefix(record.Key, "local-name-")
			if raw, err := hex.DecodeString(id); err != nil || len(raw) != 32 || id != strings.ToLower(id) {
				return ErrValidationReceipt
			}
			if _, err := (LocalNameMetadata{}).Rename(string(record.Value)); err != nil {
				return ErrValidationReceipt
			}
			namingContracts[id] = true
		case strings.HasPrefix(record.Key, "contract-object-"):
			contractHash := strings.TrimPrefix(record.Key, "contract-object-")
			objectHash := string(record.Value)
			if decoded, err := hex.DecodeString(contractHash); err != nil || len(decoded) != sha256.Size ||
				!validSnapshotObjectHash(objectHash) {
				return ErrValidationReceipt
			}
			contractObjects[contractHash] = objectHash
		case strings.HasPrefix(record.Key, "object-"):
			hash := strings.TrimPrefix(record.Key, "object-")
			actual := sha256.Sum256(record.Value)
			if decoded, err := hex.DecodeString(hash); err != nil || len(decoded) != sha256.Size || hash != hex.EncodeToString(actual[:]) {
				return ErrValidationReceipt
			}
			objects[hash] = record.Value
		case strings.HasPrefix(record.Key, "validation-"):
			hash := strings.TrimPrefix(record.Key, "validation-")
			var receipt ValidationReceipt
			if decode(record.Value, &receipt) != nil || receipt.validate(hash) != nil {
				return ErrValidationReceipt
			}
			receipts[hash] = &receipt
		case strings.HasPrefix(record.Key, "output-"):
			outpoint := strings.TrimPrefix(record.Key, "output-")
			var output indexer.TxOutput
			if decode(record.Value, &output) != nil || output.OutPointStr != outpoint {
				return ErrProjectionMismatch
			}
			outputs[outpoint] = &output
		case strings.HasPrefix(record.Key, "proof-"):
			var proof AllocationProof
			if decode(record.Value, &proof) != nil || proof.OutPoint == "" || proof.AssetName.Protocol != Protocol ||
				strings.TrimPrefix(record.Key, "proof-") != proof.OutPoint+"-"+proof.AssetName.String() {
				return ErrInvalidProof
			}
			proofs = append(proofs, &proof)
		case strings.HasPrefix(record.Key, "pending-"):
			var pending PendingTransfer
			if decode(record.Value, &pending) != nil || pending.State.TransferID == "" ||
				pending.State.TransferID != strings.TrimPrefix(record.Key, "pending-") ||
				(pending.State.Asset.Name.Protocol == Protocol && !IsCanonicalAssetName(pending.State.Asset.Name)) {
				return ErrValidationReceipt
			}
			if !validSnapshotObjectHash(pending.RecipientObjectHash) ||
				!validSnapshotObjectHash(pending.LocalObjectHash) {
				return ErrValidationReceipt
			}
			pendings = append(pendings, &pending)
		case strings.HasPrefix(record.Key, "transfer-"):
			var state TransferState
			if decode(record.Value, &state) != nil || state.TransferID == "" || state.Direction == "" || state.Status == "" ||
				state.TransferID != strings.TrimPrefix(record.Key, "transfer-") ||
				(state.Asset.Name.Protocol == Protocol && !IsCanonicalAssetName(state.Asset.Name)) {
				return ErrValidationReceipt
			}
		case strings.HasPrefix(record.Key, "prepared-receive-"):
			transferID := strings.TrimPrefix(record.Key, "prepared-receive-")
			requestID, err := hex.DecodeString(string(record.Value))
			if transferID == "" || err != nil || len(requestID) != sha256.Size {
				return ErrValidationReceipt
			}
		case strings.HasPrefix(record.Key, "receive-key-"):
			var key ReceiveKey
			hash := strings.TrimPrefix(record.Key, "receive-key-")
			if decode(record.Value, &key) != nil || key.RequestID == "" {
				return ErrValidationReceipt
			}
			actual := sha256.Sum256(key.WitnessScript)
			if hash != hex.EncodeToString(actual[:]) {
				return ErrValidationReceipt
			}
		case strings.HasPrefix(record.Key, "receive-reservation-"):
			var reservation ReceiveReservation
			requestID := strings.TrimPrefix(record.Key, "receive-reservation-")
			if decode(record.Value, &reservation) != nil || requestID == "" ||
				reservation.RequestID != requestID {
				return ErrValidationReceipt
			}
		default:
			return ErrValidationReceipt
		}
	}
	// Alias referential checks apply only to snapshots that contain aliases.
	// Ordinary ownership snapshots retain the existing receipt validation below.
	if len(namingContracts) != 0 {
		for _, receipt := range receipts {
			id, err := RGB11ContractIDHex(receipt.ContractID)
			if err != nil {
				return ErrValidationReceipt
			}
			delete(namingContracts, id)
		}
		if len(namingContracts) != 0 {
			return ErrValidationReceipt
		}
	}
	checkOwner := func(name indexer.AssetName, contractID string) error {
		if name.Type == "control" {
			name.Type = indexer.ASSET_TYPE_FT
		}
		if previous := assetOwners[name]; previous != "" && previous != contractID {
			return fmt.Errorf("%w: RGB11 short asset name %s has multiple contracts", ErrValidationReceipt, name.String())
		}
		assetOwners[name] = contractID
		return nil
	}
	for hash, receipt := range receipts {
		if objects[hash] == nil {
			return ErrValidationReceipt
		}
		contractID, err := RGB11ContractIDHex(receipt.ContractID)
		if err != nil {
			return ErrValidationReceipt
		}
		for _, allocation := range receipt.Allocations {
			if err := checkOwner(allocation.AssetName, contractID); err != nil {
				return err
			}
		}
		if len(receipt.Allocations) == 0 {
			name, err := snapshotPrimaryAssetFromGenesis(objects[hash], receipt)
			if err != nil {
				return err
			}
			if err := checkOwner(name, contractID); err != nil {
				return err
			}
		}
	}
	for contractHash, objectHash := range contractObjects {
		raw := objects[objectHash]
		if raw == nil {
			return ErrValidationReceipt
		}
		container, err := coreconsignment.Decode(raw)
		if err != nil || container.Armor == nil || container.Armor.Type != "contract" {
			return ErrValidationReceipt
		}
		actual := sha256.Sum256([]byte(container.ContractID))
		if contractHash != hex.EncodeToString(actual[:]) {
			return ErrValidationReceipt
		}
		name, err := ContractAssetKeyFromContainer(container, "")
		if err != nil {
			return ErrValidationReceipt
		}
		contractID, err := RGB11ContractIDHex(container.ContractID)
		if err != nil {
			return ErrValidationReceipt
		}
		if err := checkOwner(name, contractID); err != nil {
			return err
		}
	}
	for _, proof := range proofs {
		output := outputs[proof.OutPoint]
		receipt := receipts[proof.ConsignmentHash]
		if output == nil || receipt == nil || output.GetAsset(&proof.AssetName) == nil {
			return ErrProjectionMismatch
		}
		receiptHash, err := receipt.Hash()
		if err != nil || receiptHash != proof.ValidationHash {
			return ErrInvalidProof
		}
		projected := output.GetAsset(&proof.AssetName)
		matched := false
		for _, allocation := range receipt.Allocations {
			if allocation.OutPoint == proof.OutPoint && allocation.AssetName == proof.AssetName &&
				allocation.OperationID == proof.OperationID && allocation.AssignmentType == proof.AssignmentType &&
				allocation.AssignmentIndex == proof.AssignmentIndex && allocation.StateClass == proof.StateClass &&
				bytes.Equal(allocation.StateData, proof.StateData) && bytes.Equal(allocation.SealDisclosure, proof.SealDisclosure) &&
				allocation.Amount.Cmp(projected) == 0 {
				matched = true
				break
			}
		}
		if !matched || local && !localStoredProofBindingValid(proof, output, receipt) {
			return ErrInvalidProof
		}
	}
	for _, pending := range pendings {
		seen := make(map[string]bool)
		for _, change := range pending.LocalChanges() {
			if change.ObjectHash == "" {
				continue
			}
			if seen[change.ObjectHash] || objects[change.ObjectHash] == nil {
				return ErrValidationReceipt
			}
			seen[change.ObjectHash] = true
		}
		if pending.RecipientObjectHash != "" && objects[pending.RecipientObjectHash] == nil {
			return ErrValidationReceipt
		}
	}
	proofIndex := make(map[string]struct{}, len(proofs))
	for _, proof := range proofs {
		proofIndex[proof.OutPoint+"|"+proof.AssetName.String()] = struct{}{}
	}
	for outpoint, output := range outputs {
		for _, asset := range output.Assets {
			if asset.Name.Protocol != Protocol {
				continue
			}
			if _, ok := proofIndex[outpoint+"|"+asset.Name.String()]; !ok {
				return ErrProjectionMismatch
			}
		}
	}
	return nil
}

func validSnapshotObjectHash(value string) bool {
	if value == "" {
		return true
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func rehydratePendingSnapshotRecords(records []SnapshotRecord) ([]SnapshotRecord, error) {
	objects := make(map[string][]byte)
	for _, record := range records {
		if strings.HasPrefix(record.Key, "object-") {
			objects[strings.TrimPrefix(record.Key, "object-")] = record.Value
		}
	}
	result := make([]SnapshotRecord, len(records))
	for index, record := range records {
		result[index] = SnapshotRecord{Key: record.Key, Value: append([]byte(nil), record.Value...)}
		if !strings.HasPrefix(record.Key, "pending-") {
			continue
		}
		var pending PendingTransfer
		if decode(record.Value, &pending) != nil {
			return nil, ErrValidationReceipt
		}
		if pending.RecipientObjectHash != "" {
			pending.RecipientConsignment = append([]byte(nil), objects[pending.RecipientObjectHash]...)
		}
		if pending.LocalObjectHash != "" {
			pending.LocalConsignment = append([]byte(nil), objects[pending.LocalObjectHash]...)
		}
		encoded, err := encode(&pending)
		if err != nil {
			return nil, err
		}
		result[index].Value = encoded
	}
	return result, nil
}

type SnapshotTickerRef struct {
	ContractID string
	AssetName  string
}

// TickerRefsFromProjectionSnapshot derives one contract presentation identity
// from each receipt's committed genesis. Control allocations retain their own
// asset type in the proof ledger and are not merged into transferable amounts.
func TickerRefsFromProjectionSnapshot(records []SnapshotRecord) ([]SnapshotTickerRef, error) {
	objects := make(map[string][]byte)
	for _, record := range records {
		if strings.HasPrefix(record.Key, "object-") {
			objects[strings.TrimPrefix(record.Key, "object-")] = record.Value
		}
	}
	refs := make(map[string]SnapshotTickerRef)
	for _, record := range records {
		if !strings.HasPrefix(record.Key, "validation-") {
			continue
		}
		hash := strings.TrimPrefix(record.Key, "validation-")
		var receipt ValidationReceipt
		if decode(record.Value, &receipt) != nil || receipt.validate(hash) != nil {
			return nil, ErrValidationReceipt
		}
		ref, err := snapshotTickerRef(objects, &receipt)
		if err != nil {
			return nil, err
		}
		if existing, ok := refs[receipt.ContractID]; ok && existing != ref {
			return nil, ErrValidationReceipt
		}
		refs[receipt.ContractID] = ref
	}
	result := make([]SnapshotTickerRef, 0, len(refs))
	for _, ref := range refs {
		result = append(result, ref)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ContractID < result[j].ContractID })
	return result, nil
}

func ContractObjectForTickerRef(records []SnapshotRecord, ref SnapshotTickerRef) ([]byte, *ValidationReceipt, error) {
	objects := make(map[string][]byte)
	for _, record := range records {
		if strings.HasPrefix(record.Key, "object-") {
			objects[strings.TrimPrefix(record.Key, "object-")] = record.Value
		}
	}
	for _, record := range records {
		if !strings.HasPrefix(record.Key, "validation-") {
			continue
		}
		hash := strings.TrimPrefix(record.Key, "validation-")
		var receipt ValidationReceipt
		if decode(record.Value, &receipt) != nil || receipt.validate(hash) != nil {
			return nil, nil, ErrValidationReceipt
		}
		if receipt.ContractID != ref.ContractID {
			continue
		}
		derived, err := snapshotTickerRef(objects, &receipt)
		if err != nil {
			return nil, nil, err
		}
		if derived != ref {
			continue
		}
		return append([]byte(nil), objects[receipt.ConsignmentHash]...), &receipt, nil
	}
	return nil, nil, ErrValidationReceipt
}

func (s *EngineStore) snapshotPrefix() ([]byte, error) {
	s.mu.RLock()
	scope := s.scope
	s.mu.RUnlock()
	if scope == "" {
		return nil, ErrWalletScope
	}
	return []byte("rgb11-engine-" + scope + "-"), nil
}

func (s *EngineStore) ExportSnapshot() ([]SnapshotRecord, error) {
	prefix, err := s.snapshotPrefix()
	if err != nil {
		return nil, err
	}
	records := make([]SnapshotRecord, 0)
	err = s.db.BatchRead(prefix, false, func(key, value []byte) error {
		if !bytes.HasPrefix(key, prefix) {
			return ErrWalletScope
		}
		records = append(records, SnapshotRecord{
			Key: string(append([]byte(nil), key[len(prefix):]...)), Value: append([]byte(nil), value...),
		})
		return nil
	})
	sort.Slice(records, func(i, j int) bool { return records[i].Key < records[j].Key })
	if err != nil {
		return nil, err
	}
	if err := s.ValidateSnapshot(records); err != nil {
		return nil, err
	}
	return records, nil
}

func (s *EngineStore) ImportSnapshot(records []SnapshotRecord) error {
	if s == nil || s.reservations != nil {
		return ErrRGB11Inconsistent
	}
	batch := s.db.NewWriteBatch()
	if batch == nil {
		return ErrWalletScope
	}
	defer batch.Close()
	if err := s.StageSnapshotImport(batch, records); err != nil {
		return err
	}
	return batch.Flush()
}

// StageSnapshotImport joins the engine records to a caller-owned transaction.
func (s *EngineStore) StageSnapshotImport(batch indexer.WriteBatch, records []SnapshotRecord) error {
	if err := s.ValidateSnapshot(records); err != nil {
		return err
	}
	prefix, err := s.snapshotPrefix()
	if err != nil {
		return err
	}
	return stageSnapshotRecords(s.db, batch, prefix, records)
}

// Stage only the byte differences. Keep reservation rebuilding in the original
// atomic batch even when the engine/projection record itself is unchanged.
func stageSnapshotRecords(database indexer.KVDB, batch indexer.WriteBatch, prefix []byte, records []SnapshotRecord, retained ...map[string][]byte) error {
	existing := make(map[string][]byte)
	var preserved map[string][]byte
	if len(retained) != 0 {
		preserved = retained[0]
	}
	if err := database.BatchRead(prefix, false, func(key, value []byte) error {
		existing[string(key)] = append([]byte(nil), value...)
		return nil
	}); err != nil {
		return err
	}
	for _, record := range records {
		key := append(append([]byte(nil), prefix...), []byte(record.Key)...)
		previous, found := existing[string(key)]
		delete(existing, string(key))
		if want, protected := preserved[record.Key]; protected {
			if !found || !bytes.Equal(previous, want) {
				return ErrLocalSnapshotChanged
			}
			continue // leave the raw journal and its coupled common row untouched
		}
		if found && bytes.Equal(previous, record.Value) {
			if reservations, ok := batch.(*reservationBatch); ok {
				if err := reservations.stageReservation(key, record.Value); err != nil {
					return err
				}
			}
			continue
		}
		if err := batch.Put(key, append([]byte(nil), record.Value...)); err != nil {
			return err
		}
	}
	for key := range existing {
		if _, protected := preserved[strings.TrimPrefix(key, string(prefix))]; protected {
			return ErrLocalSnapshotChanged
		}
		if err := batch.Delete([]byte(key)); err != nil {
			return err
		}
	}
	return nil
}

func (s *EngineStore) ValidateSnapshot(records []SnapshotRecord) error {
	return validateEngineSnapshot(records)
}

func validateEngineSnapshot(records []SnapshotRecord) error {
	seen := make(map[string]bool)
	for _, record := range records {
		if !strings.HasPrefix(record.Key, "wallet/receive/") || len(record.Value) == 0 || seen[record.Key] {
			return corewallet.ErrInvalidReceive
		}
		seen[record.Key] = true
		request, err := corewallet.DecodeReceiveRequest(record.Value)
		if err != nil || request.Version != corewallet.ReceiveVersion ||
			request.RequestID == "" || record.Key != "wallet/receive/"+request.RequestID ||
			request.RelayKey != "" || request.AckKey != "" {
			return corewallet.ErrInvalidReceive
		}
	}
	return nil
}

// ValidateWalletSnapshot checks both stores and their cross-store references
// before any imported records replace the active wallet state.
func ValidateWalletSnapshot(snapshot *RGB11WalletSnapshot) error {
	if snapshot == nil || snapshot.Version != WalletSnapshotVersion || snapshot.WalletID == "" {
		return ErrRGB11Inconsistent
	}
	if err := validateProjectionSnapshot(snapshot.ProjectionRecords); err != nil {
		return err
	}
	if err := validateEngineSnapshot(snapshot.EngineRecords); err != nil {
		return err
	}
	receiveRequests := make(map[string]*corewallet.ReceiveRequest, len(snapshot.EngineRecords))
	for _, record := range snapshot.EngineRecords {
		request, err := corewallet.DecodeReceiveRequest(record.Value)
		if err != nil {
			return err
		}
		receiveRequests[request.RequestID] = request
	}
	for _, record := range snapshot.ProjectionRecords {
		switch {
		case strings.HasPrefix(record.Key, "prepared-receive-"):
			if receiveRequests[string(record.Value)] == nil {
				return ErrValidationReceipt
			}
		case strings.HasPrefix(record.Key, "receive-key-"):
			var key ReceiveKey
			if decode(record.Value, &key) != nil {
				return ErrValidationReceipt
			}
			request := receiveRequests[key.RequestID]
			if request == nil || !bytes.Equal(request.WitnessScript, key.WitnessScript) {
				return ErrValidationReceipt
			}
		case strings.HasPrefix(record.Key, "receive-reservation-"):
			var reservation ReceiveReservation
			if decode(record.Value, &reservation) != nil ||
				receiveRequests[reservation.RequestID] == nil {
				return ErrValidationReceipt
			}
		}
	}
	return nil
}

// ProofFault identifies unavailable local material, not an allocation proof.
// The raw record remains in the complete local snapshot and strict backups fail.
type ProofFault struct {
	OutPoint  string
	AssetName indexer.AssetName
	Cause     error
}

func (f ProofFault) Error() string {
	return fmt.Sprintf("RGB11 proof unavailable for %s %s: %v", f.OutPoint, f.AssetName.String(), f.Cause)
}
func (f ProofFault) Unwrap() error { return f.Cause }

type LocalProjection struct {
	Records []SnapshotRecord
	Frozen  []SnapshotRecord
	// Decoded outputs come from the same classified snapshot, never a second
	// strict read over bad rows. A damaged body supplies no amount or script.
	Outputs         map[string]*indexer.TxOutput
	DamagedOutputs  map[string]bool
	DamagedCarriers map[string]*CarrierBinding
	// Retain read-only facts about frozen rows without treating the frozen
	// output body alone as a current balance or an active carrier.
	SpendingOutputs map[string]bool
	FrozenAmounts   map[string]map[indexer.AssetName]*CarrierBinding
	Points          map[string]bool
	Requests        map[string]bool
	Faults          []ProofFault
}

func localProofFault(point string, name indexer.AssetName, cause error) (ProofFault, error) {
	out, err := wire.NewOutPointFromString(point)
	if err != nil || out == nil || out.String() != point || !IsCanonicalAssetName(name) {
		return ProofFault{}, ErrInvalidProof
	}
	return ProofFault{OutPoint: point, AssetName: name, Cause: cause}, nil
}

// Local rows contain a resolved carrier binding and execution state. Portable
// recovery packages are independently validated before they are made local.
func localStoredProofBindingValid(p *AllocationProof, output *indexer.TxOutput, receipt *ValidationReceipt) bool {
	point, err := wire.NewOutPointFromString(p.OutPoint)
	if err != nil || point == nil || point.String() != p.OutPoint ||
		(p.WitnessTxID != "" && p.WitnessTxID != point.Hash.String()) ||
		!IsCanonicalAssetName(p.AssetName) || p.Confirmations < 0 {
		return false
	}
	switch p.Status {
	case "valid", "settled", "spending", "inconsistent", "orphaned":
	default:
		return false
	}
	commitment := consensus.TaggedHash(consensus.SecretSealCommitmentTag, p.SealDisclosure)
	binding := p.CarrierBinding
	if p.SealCommitment != hex.EncodeToString(commitment[:]) || binding == nil ||
		binding.OutPoint != p.OutPoint || binding.LogicalAddress == "" || len(binding.ActualPkScript) == 0 ||
		!bytes.Equal(binding.ActualPkScript, output.OutValue.PkScript) {
		return false
	}
	if txscript.IsPayToTaproot(binding.ActualPkScript) {
		if !bytes.Equal(binding.ActualOutputKey, binding.ActualPkScript[2:]) {
			return false
		}
	} else if len(binding.ActualOutputKey) != 0 {
		return false
	}
	matches := 0
	for _, allocation := range receipt.Allocations {
		if allocation.OutPoint != p.OutPoint || allocation.AssetName != p.AssetName ||
			allocation.OperationID != p.OperationID || allocation.AssignmentType != p.AssignmentType ||
			allocation.AssignmentIndex != p.AssignmentIndex || allocation.StateClass != p.StateClass ||
			!bytes.Equal(allocation.StateData, p.StateData) || !bytes.Equal(allocation.SealDisclosure, p.SealDisclosure) {
			continue
		}
		method := allocation.CommitmentMethod
		if method == "" {
			method = "genesis"
		}
		if method != binding.CommitmentMethod || !bytes.Equal(allocation.TapretRoot, binding.TapretRoot) ||
			!bytes.Equal(allocation.TapretProof, binding.TapretProof) {
			return false
		}
		if method == "tapret1st" {
			if !bytes.Equal(allocation.CarrierInternalKey, binding.InternalPubKey) ||
				len(binding.InternalPubKey) != 32 || len(binding.TapretRoot) != 32 || len(binding.ActualOutputKey) != 32 {
				return false
			}
			internal, err := btcec.ParsePubKey(append([]byte{0x02}, binding.InternalPubKey...))
			if err != nil {
				return false
			}
			script, err := txscript.PayToTaprootScript(txscript.ComputeTaprootOutputKey(internal, binding.TapretRoot))
			if err != nil || !bytes.Equal(script, binding.ActualPkScript) {
				return false
			}
		}
		matches++
	}
	return matches == 1
}

func localProofValid(p *AllocationProof, output *indexer.TxOutput, receipts map[string]*ValidationReceipt) bool {
	r := receipts[p.ConsignmentHash]
	if output == nil || r == nil {
		return false
	}
	amount := output.GetAsset(&p.AssetName)
	hash, err := r.Hash()
	if amount == nil || err != nil || hash != p.ValidationHash || !localStoredProofBindingValid(p, output, r) {
		return false
	}
	for _, a := range r.Allocations {
		if a.OutPoint == p.OutPoint && a.AssetName == p.AssetName && a.OperationID == p.OperationID &&
			a.AssignmentType == p.AssignmentType && a.AssignmentIndex == p.AssignmentIndex &&
			a.StateClass == p.StateClass && bytes.Equal(a.StateData, p.StateData) &&
			bytes.Equal(a.SealDisclosure, p.SealDisclosure) && a.Amount.Cmp(amount) == 0 {
			return true
		}
	}
	return false
}

// SplitLocalProjection is deliberately separate from strict snapshot validation.
// Bad output/receipt rows are preserved only when independently located by
// matching proof and immutable material in this same scope.
func SplitLocalProjection(records []SnapshotRecord, extra ...ProofFault) (*LocalProjection, error) {
	v := &LocalProjection{
		Points: make(map[string]bool), Requests: make(map[string]bool),
		Outputs: make(map[string]*indexer.TxOutput), DamagedOutputs: make(map[string]bool),
		DamagedCarriers: make(map[string]*CarrierBinding),
	}
	strictErr := validateProjectionRecords(records, true)
	if strictErr == nil && len(extra) == 0 {
		var err error
		v.Outputs, err = OutputsFromProjectionSnapshot(records)
		v.Records = cloneRecoveryRecords(records)
		return v, err
	}
	receipts := make(map[string]*ValidationReceipt)
	objects := make(map[string][]byte)
	damagedReceipts := make(map[string]bool)
	proofs := make(map[string]*AllocationProof)
	seen := make(map[string]bool)
	for _, record := range records {
		if seen[record.Key] {
			return nil, ErrValidationReceipt
		}
		seen[record.Key] = true
		switch {
		case strings.HasPrefix(record.Key, "output-"):
			point := strings.TrimPrefix(record.Key, "output-")
			key, err := wire.NewOutPointFromString(point)
			if err != nil || key.String() != point {
				return nil, ErrProjectionMismatch
			}
			var output indexer.TxOutput
			if decode(record.Value, &output) != nil || output.OutPointStr != point {
				v.DamagedOutputs[point] = true
			} else {
				v.Outputs[point] = output.Clone()
			}
		case strings.HasPrefix(record.Key, "object-"):
			hash := strings.TrimPrefix(record.Key, "object-")
			if got := sha256.Sum256(record.Value); hex.EncodeToString(got[:]) != hash {
				return nil, ErrValidationReceipt
			}
			objects[hash] = record.Value
		case strings.HasPrefix(record.Key, "validation-"):
			hash := strings.TrimPrefix(record.Key, "validation-")
			var receipt ValidationReceipt
			if decode(record.Value, &receipt) != nil || receipt.validate(hash) != nil {
				damagedReceipts[hash] = true
			} else {
				receipts[hash] = &receipt
			}
		case strings.HasPrefix(record.Key, "proof-"):
			var proof AllocationProof
			if decode(record.Value, &proof) == nil && IsCanonicalAssetName(proof.AssetName) &&
				record.Key == "proof-"+proof.OutPoint+"-"+proof.AssetName.String() {
				proofs[record.Key] = &proof
			}
		}
	}
	keys := make(map[string]ProofFault)
	for point, output := range v.Outputs {
		for _, asset := range output.Assets {
			if asset.Name.Protocol == Protocol {
				keys["proof-"+point+"-"+asset.Name.String()] = ProofFault{OutPoint: point, AssetName: asset.Name}
			}
		}
	}
	// Output bytes cannot tell us which allocations were on the carrier.
	// A separate key-bound proof with an exact validated receipt can. The
	// expected script below is used only to authenticate proof identity;
	// no synthetic TxOutput is ever added to the spend or display view.
	attributedOutputs := make(map[string]bool)
	for key, proof := range proofs {
		if !v.DamagedOutputs[proof.OutPoint] {
			continue
		}
		receipt := receipts[proof.ConsignmentHash]
		if receipt == nil || proof.CarrierBinding == nil {
			continue
		}
		hash, err := receipt.Hash()
		bindingOutput := &indexer.TxOutput{}
		bindingOutput.OutValue.PkScript = proof.CarrierBinding.ActualPkScript
		if err == nil && hash == proof.ValidationHash && localStoredProofBindingValid(proof, bindingOutput, receipt) {
			keys[key] = ProofFault{OutPoint: proof.OutPoint, AssetName: proof.AssetName}
			attributedOutputs[proof.OutPoint] = true
			v.DamagedCarriers[proof.OutPoint] = proof.CarrierBinding
		}
	}
	for point := range v.DamagedOutputs {
		if !attributedOutputs[point] {
			return nil, ErrProjectionMismatch
		}
	}
	// Receipt faults may be scoped only by an independent local proof and
	// its original content-addressed consignment. Collect *every* matching
	// proof and journal reference, not all carriers of the same asset.
	damagedNames := make(map[string]bool)
	healthyNames := make(map[string]bool)
	for _, receipt := range receipts {
		id, err := RGB11ContractIDHex(receipt.ContractID)
		if err != nil {
			return nil, ErrValidationReceipt
		}
		healthyNames[id] = true
	}
	for hash := range damagedReceipts {
		raw := objects[hash]
		if len(raw) == 0 {
			return nil, ErrValidationReceipt
		}
		container, err := coreconsignment.Decode(raw)
		if err != nil || container == nil {
			return nil, ErrValidationReceipt
		}
		name, err := ContractAssetKeyFromContainer(container, "")
		if err != nil {
			return nil, ErrValidationReceipt
		}
		id, err := RGB11ContractIDHex(container.ContractID)
		if err != nil {
			return nil, ErrValidationReceipt
		}
		attributed := false
		for key, proof := range proofs {
			if proof.ConsignmentHash != hash {
				continue
			}
			output := v.Outputs[proof.OutPoint]
			expectedName := name
			if proof.AssignmentType != 4000 {
				expectedName.Type = "control"
			}
			binding := proof.CarrierBinding
			if _, ok := keys[key]; !ok || output == nil || proof.AssetName != expectedName ||
				binding == nil || binding.OutPoint != proof.OutPoint ||
				!bytes.Equal(binding.ActualPkScript, output.OutValue.PkScript) {
				return nil, ErrValidationReceipt
			}
			seal := consensus.TaggedHash(consensus.SecretSealCommitmentTag, proof.SealDisclosure)
			if hex.EncodeToString(seal[:]) != proof.SealCommitment ||
				!isHashHex(proof.ValidationHash) || !isHashHex(proof.OperationID) {
				return nil, ErrValidationReceipt
			}
			v.DamagedCarriers[proof.OutPoint] = proof.CarrierBinding
			attributed = true
		}
		if !attributed {
			return nil, ErrValidationReceipt
		}
		damagedNames[id] = true
	}
	add := func(f ProofFault) error {
		f, err := localProofFault(f.OutPoint, f.AssetName, f.Cause)
		if err != nil {
			return err
		}
		key := "proof-" + f.OutPoint + "-" + f.AssetName.String()
		if _, ok := keys[key]; !ok {
			return ErrInvalidProof
		}
		if !v.Points[f.OutPoint] {
			v.Faults = append(v.Faults, f)
		}
		v.Points[f.OutPoint] = true
		return nil
	}
	for _, f := range extra {
		if err := add(f); err != nil {
			return nil, err
		}
	}
	verifiedProofs := make(map[string]*AllocationProof)
	for _, record := range records {
		if !strings.HasPrefix(record.Key, "proof-") {
			continue
		}
		identity, ok := keys[record.Key]
		if !ok {
			if strictErr != nil {
				return nil, strictErr
			}
			return nil, ErrInvalidProof
		}
		proof := proofs[record.Key]
		switch {
		case v.DamagedOutputs[identity.OutPoint]:
			identity.Cause = fmt.Errorf("%w: %v", ErrInvalidProof, ErrProjectionMismatch)
		case proof != nil && damagedReceipts[proof.ConsignmentHash]:
			identity.Cause = fmt.Errorf("%w: %v", ErrInvalidProof, ErrValidationReceipt)
		case proof == nil || !localProofValid(proof, v.Outputs[identity.OutPoint], receipts):
			identity.Cause = ErrInvalidProof
		default:
			verifiedProofs[record.Key] = proof
			continue
		}
		if err := add(identity); err != nil {
			return nil, err
		}
	}
	for key, identity := range keys {
		if !seen[key] {
			identity.Cause = ErrInvalidProof
			if err := add(identity); err != nil {
				return nil, err
			}
		}
	}
	// Classify against the original snapshot, before quarantined rows are
	// stripped. A balance can use a frozen amount only when all the local
	// proof, receipt and amount bytes for that allocation still agree.
	v.SpendingOutputs = make(map[string]bool)
	v.FrozenAmounts = make(map[string]map[indexer.AssetName]*CarrierBinding)
	notSpending := make(map[string]bool)
	for key, identity := range keys {
		proof := verifiedProofs[key]
		point := identity.OutPoint
		if proof == nil {
			notSpending[point] = true
			continue
		}
		switch proof.Status {
		case "spending":
			v.SpendingOutputs[point] = true
		case "valid", "settled":
			notSpending[point] = true
			if v.FrozenAmounts[point] == nil {
				v.FrozenAmounts[point] = make(map[indexer.AssetName]*CarrierBinding)
			}
			v.FrozenAmounts[point][proof.AssetName] = proof.CarrierBinding
		default:
			notSpending[point] = true
		}
	}
	for point := range notSpending {
		delete(v.SpendingOutputs, point)
	}
	states, err := TransfersFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	frozenIDs := make(map[string]bool)
	if len(damagedReceipts) != 0 {
		pendings, err := PendingTransfersFromProjectionSnapshot(records)
		if err != nil {
			return nil, err
		}
		for _, pending := range pendings {
			for hash := range damagedReceipts {
				if pending.RecipientObjectHash == hash || pending.HasLocalObject(hash) {
					frozenIDs[pending.State.TransferID] = true
				}
			}
		}
		for _, state := range states {
			if damagedReceipts[state.ConsignmentHash] {
				frozenIDs[state.TransferID] = true
			}
		}
	}
	// An unfinished operation has to retain all of its inputs and outputs,
	// including sibling records in a shared-witness batch. A terminal record
	// is preserved verbatim but must not spread quarantine to other UTXOs.
	for changed := true; changed; {
		changed = false
		for _, state := range states {
			points := append(append([]string(nil), state.InputOutPoints...), state.OutputOutPoints...)
			affected := frozenIDs[state.TransferID]
			for _, point := range points {
				affected = affected || v.Points[point]
			}
			if !affected {
				continue
			}
			if !frozenIDs[state.TransferID] {
				frozenIDs[state.TransferID] = true
				changed = true
			}
			if state.ReceiveRequestID != "" {
				v.Requests[state.ReceiveRequestID] = true
			}
			switch state.Status {
			case "prepared", "delivered", "relayed", "broadcast-attempted", "broadcast", "pending", "awaiting_broadcast":
				// The witness still has a live operation or unconfirmed outputs.
			default:
				continue
			}
			for _, point := range points {
				if !v.Points[point] {
					v.Points[point] = true
					changed = true
				}
			}
		}
	}
	for _, record := range records {
		if strings.HasPrefix(record.Key, "prepared-receive-") && frozenIDs[strings.TrimPrefix(record.Key, "prepared-receive-")] {
			v.Requests[string(record.Value)] = true
		}
	}
	for _, record := range records {
		frozen := false
		switch {
		case strings.HasPrefix(record.Key, "validation-"):
			frozen = damagedReceipts[strings.TrimPrefix(record.Key, "validation-")]
		case strings.HasPrefix(record.Key, "local-name-"):
			id := strings.TrimPrefix(record.Key, "local-name-")
			frozen = damagedNames[id] && !healthyNames[id]
			if frozen {
				if _, err := (LocalNameMetadata{}).Rename(string(record.Value)); err != nil {
					return nil, ErrValidationReceipt
				}
			}
		case strings.HasPrefix(record.Key, "proof-"):
			frozen = v.Points[keys[record.Key].OutPoint]
		case strings.HasPrefix(record.Key, "output-"):
			frozen = v.Points[strings.TrimPrefix(record.Key, "output-")]
		case strings.HasPrefix(record.Key, "pending-"):
			frozen = frozenIDs[strings.TrimPrefix(record.Key, "pending-")]
		case strings.HasPrefix(record.Key, "transfer-"):
			frozen = frozenIDs[strings.TrimPrefix(record.Key, "transfer-")]
		case strings.HasPrefix(record.Key, "prepared-receive-"):
			frozen = frozenIDs[strings.TrimPrefix(record.Key, "prepared-receive-")]
			if frozen {
				v.Requests[string(record.Value)] = true
			}
		case strings.HasPrefix(record.Key, "receive-key-"):
			var key ReceiveKey
			if decode(record.Value, &key) != nil {
				return nil, ErrValidationReceipt
			}
			frozen = v.Requests[key.RequestID]
		case strings.HasPrefix(record.Key, "receive-reservation-"):
			frozen = v.Requests[strings.TrimPrefix(record.Key, "receive-reservation-")]
		}
		if frozen {
			v.Frozen = append(v.Frozen, record)
		} else {
			v.Records = append(v.Records, record)
		}
	}
	if err := validateProjectionRecords(v.Records, true); err != nil {
		return nil, err
	}
	sort.Slice(v.Faults, func(i, j int) bool { return v.Faults[i].OutPoint < v.Faults[j].OutPoint })
	return v, nil
}

func (v *LocalProjection) Merge(records []SnapshotRecord) ([]SnapshotRecord, error) {
	if err := validateProjectionSnapshot(records); err != nil {
		return nil, err
	}
	byKey := snapshotRecordMap(records)
	for _, record := range v.Frozen {
		if _, exists := byKey[record.Key]; exists {
			return nil, ErrInvalidProof
		}
		byKey[record.Key] = record
	}
	return snapshotRecordValues(byKey), nil
}

// StageLocalProjection may preserve invalid local bytes only when the exact
// same frozen rows exist in the original baseline. It is never used for imports.
func (s *ProjectionStore) StageLocalProjection(batch indexer.WriteBatch, records, expected []SnapshotRecord, faults []ProofFault, retained ...map[string][]byte) error {
	records, err := HydrateLocalProjection(records, expected, faults)
	if err != nil {
		return err
	}
	prefix, err := s.snapshotPrefix()
	if err != nil {
		return err
	}
	return stageSnapshotRecords(s.db, batch, prefix, records, retained...)
}

// Compare frozen rows at the persisted layer, after runtime rehydration. The
// baseline is the complete raw DB read, not the normalized backup snapshot.
func HydrateLocalProjection(records, expected []SnapshotRecord, faults []ProofFault) ([]SnapshotRecord, error) {
	old, err := SplitLocalProjection(expected, faults...)
	if err != nil {
		return nil, err
	}
	next, err := SplitLocalProjection(records, faults...)
	if err != nil {
		return nil, err
	}
	if !sameLocalRecords(old.Frozen, next.Frozen) {
		return nil, ErrInvalidProof
	}
	hydrated, err := rehydratePendingSnapshotRecords(records)
	if err != nil {
		return nil, err
	}
	byKey := snapshotRecordMap(hydrated)
	for _, r := range old.Frozen {
		byKey[r.Key] = r
	}
	hydrated = snapshotRecordValues(byKey)
	final, err := SplitLocalProjection(hydrated, faults...)
	if err != nil || !sameLocalRecords(old.Frozen, final.Frozen) {
		return nil, ErrInvalidProof
	}
	return hydrated, nil
}

func sameLocalRecords(a, b []SnapshotRecord) bool {
	if len(a) != len(b) {
		return false
	}
	byKey := snapshotRecordMap(a)
	for _, r := range b {
		other, ok := byKey[r.Key]
		if !ok || !bytes.Equal(other.Value, r.Value) {
			return false
		}
	}
	return true
}

// LocalEdit uses a private validated work set, then restores every frozen byte.
// The merged result is a complete local candidate, never a valid recovery pack.
func LocalEdit(records []SnapshotRecord, edit func([]SnapshotRecord) ([]SnapshotRecord, error)) ([]SnapshotRecord, error) {
	view, err := SplitLocalProjection(records)
	if err != nil {
		return nil, err
	}
	updated, err := edit(view.Records)
	if err != nil {
		return nil, err
	}
	return view.Merge(updated)
}

func UpsertLocalPending(r []SnapshotRecord, p *PendingTransfer) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) { return UpsertProjectionSnapshotPending(w, p) })
}
func UpsertLocalTransfer(r []SnapshotRecord, p *TransferState) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) { return UpsertProjectionSnapshotTransfer(w, p) })
}
func AddLocalConsignment(r []SnapshotRecord, raw []byte, p *ValidationReceipt, repl []ProjectionReplacement) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) {
		return AddValidatedConsignmentProjectionSnapshot(w, raw, p, repl)
	})
}
func RebindLocalReceipt(r []SnapshotRecord, a, b *ValidationReceipt) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) {
		return RebindValidatedConsignmentReceiptSnapshot(w, a, b)
	})
}
func AddLocalContract(r []SnapshotRecord, id string, raw []byte) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) {
		return AddContractObjectSnapshotReference(w, id, raw)
	})
}
func AddLocalPrepared(r []SnapshotRecord, raw []byte) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) {
		return AddPreparedConsignmentObjectSnapshot(w, raw)
	})
}
func RemoveLocalKeys(r []SnapshotRecord, keys ...string) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) { return RemoveProjectionSnapshotKeys(w, keys...) })
}
func UpsertLocalReceiveKey(r []SnapshotRecord, p *ReceiveKey) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) { return UpsertProjectionSnapshotReceiveKey(w, p) })
}
func UpsertLocalReservation(r []SnapshotRecord, p *ReceiveReservation) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) {
		return UpsertProjectionSnapshotReceiveReservation(w, p)
	})
}
func UpsertLocalPrepared(r []SnapshotRecord, id, req string) ([]SnapshotRecord, error) {
	return LocalEdit(r, func(w []SnapshotRecord) ([]SnapshotRecord, error) {
		return UpsertProjectionSnapshotPreparedReceive(w, id, req)
	})
}

// LocalRecoveryBound returns numbers only. It reserves every original byte and
// every known RGB11-validated preview record, with no invalid recovery pack.
// Valid recovery canonicalization only removes fields or changes fixed-width
// hashes/timestamps; it cannot exceed this union of the original and preview.
func LocalRecoveryBound(full, preview *RGB11WalletSnapshot) (int, int, error) {
	if full == nil || preview == nil || full.Version != WalletSnapshotVersion || full.WalletID == "" ||
		full.WalletID != preview.WalletID || full.AccountIndex != preview.AccountIndex ||
		full.EngineBuildID != RGB11EngineBuildID || preview.EngineBuildID != full.EngineBuildID ||
		len(full.WalletID) > 128 || len(full.EngineBuildID) > 1024 {
		return 0, 0, ErrRGB11Inconsistent
	}
	// R11K(4), codec(1), version(4), wallet(1+len), account(4),
	// build(2+len), and two U16 record counts. Each record uses two U24 lengths.
	n := 20 + len(full.WalletID) + len(full.EngineBuildID)
	for _, pair := range [][2][]SnapshotRecord{{full.ProjectionRecords, preview.ProjectionRecords}, {full.EngineRecords, preview.EngineRecords}} {
		lengths := make(map[string]int)
		for _, records := range pair {
			seen := make(map[string]bool)
			for _, r := range records {
				if r.Key == "" || len(r.Key) > 64*1024 || len(r.Value) > rgb11RecoveryMaxFieldSize || seen[r.Key] {
					return 0, 0, ErrRGB11Inconsistent
				}
				seen[r.Key] = true
				size := len(r.Value)
				if size == 0 {
					size = 1
				} // numeric minimum only; raw bytes stay empty
				if size > lengths[r.Key] {
					lengths[r.Key] = size
				}
			}
		}
		if len(lengths) > rgb11RecoveryMaxRecords {
			return 0, 0, ErrRGB11Inconsistent
		}
		for key, size := range lengths {
			term := 6 + len(key) + size
			if n > rgb11RecoveryMaxRawSize-term {
				return 0, 0, ErrRGB11Inconsistent
			}
			n += term
		}
	}
	// Current deflateRecovery writes once at BestCompression, without Flush.
	// Go's fixed-Huffman alternative costs <=9 bits/input byte (matches consume
	// >=4 bytes), plus <=10 bits per 16384-token block and final stored header.
	// The writer selects no larger fixed/dynamic/stored alternative. 2*n+64
	// safely covers this and both R11K headers; no compression monotonicity is
	// assumed. Boundary tests compare it with the actual unchanged codec.
	return n, 2*n + 64, nil
}
