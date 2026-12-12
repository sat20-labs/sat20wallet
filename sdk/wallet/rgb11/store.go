package rgb11wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consensus"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/schemas"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

var (
	ErrProjectionMismatch   = errors.New("RGB11 allocation proof does not match output projection")
	ErrInvalidProof         = errors.New("RGB11 allocation proof is not valid")
	ErrWalletScope          = errors.New("RGB11 wallet storage scope is not selected")
	ErrLocalSnapshotChanged = errors.New("RGB11 local snapshot changed")
)

type Locker interface {
	LockUtxo(utxo, reason string) error
}

type ProjectionStore struct {
	reservations ReservationPersistence
	db           indexer.KVDB
	locker       Locker
	mu           sync.RWMutex
	scope        string
	assetChange  func(string)
}

type ProjectionReplacement struct {
	Output *indexer.TxOutput
	Asset  *indexer.AssetInfo
	Proof  *AllocationProof
}

// SetAssetChangeHook is installed before the store is exposed to other users.
// Snapshot imports staged in an external batch notify at that batch's commit.
func (s *ProjectionStore) SetAssetChangeHook(notify func(string)) { s.assetChange = notify }

func (s *ProjectionStore) notifyAssetChange(err *error) {
	if *err != nil || s.assetChange == nil {
		return
	}
	s.mu.RLock()
	scope := s.scope
	s.mu.RUnlock()
	s.assetChange(scope)
}

func (s *ProjectionStore) SetScope(scope string) error {
	if scope == "" || strings.ContainsAny(scope, "/:") {
		return ErrWalletScope
	}
	s.mu.Lock()
	s.scope = scope
	s.mu.Unlock()
	return nil
}

// ClearScope makes every scoped operation fail until a valid unlocked wallet
// identity is selected again.
func (s *ProjectionStore) ClearScope() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.scope = ""
	s.mu.Unlock()
}

func (s *ProjectionStore) scopedPrefix(prefix string) ([]byte, error) {
	s.mu.RLock()
	scope := s.scope
	s.mu.RUnlock()
	if scope == "" {
		return nil, ErrWalletScope
	}
	return []byte("rgb11-" + scope + "-" + prefix), nil
}

func NewProjectionStore(db indexer.KVDB, locker Locker) *ProjectionStore {
	return &ProjectionStore{db: db, locker: locker}
}

func (s *ProjectionStore) outputKey(outpoint string) ([]byte, error) {
	prefix, err := s.scopedPrefix("output-")
	return append(prefix, []byte(outpoint)...), err
}
func (s *ProjectionStore) proofKey(outpoint string, name indexer.AssetName) ([]byte, error) {
	prefix, err := s.scopedPrefix("proof-")
	return append(prefix, []byte(outpoint+"-"+name.String())...), err
}

func (s *ProjectionStore) validationKey(consignmentHash string) ([]byte, error) {
	prefix, err := s.scopedPrefix("validation-")
	return append(prefix, []byte(consignmentHash)...), err
}

func (s *ProjectionStore) objectKey(consignmentHash string) ([]byte, error) {
	prefix, err := s.scopedPrefix("object-")
	return append(prefix, []byte(consignmentHash)...), err
}

func (s *ProjectionStore) contractObjectKey(contractID string) ([]byte, error) {
	contractID = strings.TrimSpace(contractID)
	if contractID == "" {
		return nil, ErrValidationReceipt
	}
	prefix, err := s.scopedPrefix("contract-object-")
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256([]byte(contractID))
	return append(prefix, []byte(hex.EncodeToString(hash[:]))...), nil
}

func (s *ProjectionStore) pendingKey(transferID string) ([]byte, error) {
	prefix, err := s.scopedPrefix("pending-")
	return append(prefix, []byte(transferID)...), err
}

func (s *ProjectionStore) transferKey(transferID string) ([]byte, error) {
	prefix, err := s.scopedPrefix("transfer-")
	return append(prefix, []byte(transferID)...), err
}

func (s *ProjectionStore) preparedReceiveKey(transferID string) ([]byte, error) {
	prefix, err := s.scopedPrefix("prepared-receive-")
	return append(prefix, []byte(transferID)...), err
}

func (s *ProjectionStore) receiveKeyKey(witnessScript []byte) ([]byte, error) {
	if len(witnessScript) == 0 {
		return nil, ErrWalletScope
	}
	prefix, err := s.scopedPrefix("receive-key-")
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(witnessScript)
	return append(prefix, []byte(hex.EncodeToString(hash[:]))...), nil
}

func (s *ProjectionStore) receiveReservationKey(requestID string) ([]byte, error) {
	if requestID == "" {
		return nil, ErrWalletScope
	}
	prefix, err := s.scopedPrefix("receive-reservation-")
	return append(prefix, []byte(requestID)...), err
}

func (s *ProjectionStore) SaveReceiveKey(key *ReceiveKey) error {
	if s == nil || s.db == nil || key == nil {
		return ErrWalletScope
	}
	storageKey, err := s.receiveKeyKey(key.WitnessScript)
	if err != nil {
		return err
	}
	encoded, err := encode(key)
	if err != nil {
		return err
	}
	return s.writeReservationRecord(storageKey, encoded)
}

func (s *ProjectionStore) LoadReceiveKey(witnessScript []byte) (*ReceiveKey, error) {
	if s == nil || s.db == nil {
		return nil, ErrWalletScope
	}
	storageKey, err := s.receiveKeyKey(witnessScript)
	if err != nil {
		return nil, err
	}
	encoded, err := s.db.Read(storageKey)
	if err != nil {
		return nil, err
	}
	var key ReceiveKey
	if err := decode(encoded, &key); err != nil ||
		!bytes.Equal(key.WitnessScript, witnessScript) {
		return nil, ErrRGB11Inconsistent
	}
	return &key, nil
}

func (s *ProjectionStore) SaveReceiveReservation(reservation *ReceiveReservation) error {
	if s == nil || s.db == nil || reservation == nil {
		return ErrWalletScope
	}
	encoded, err := encode(reservation)
	if err != nil {
		return err
	}
	key, err := s.receiveReservationKey(reservation.RequestID)
	if err != nil {
		return err
	}
	return s.writeReservationRecord(key, encoded)
}

func (s *ProjectionStore) LoadReceiveReservation(requestID string) (*ReceiveReservation, error) {
	if s == nil || s.db == nil {
		return nil, ErrWalletScope
	}
	key, err := s.receiveReservationKey(requestID)
	if err != nil {
		return nil, err
	}
	encoded, err := s.db.Read(key)
	if err != nil {
		return nil, err
	}
	var reservation ReceiveReservation
	if err := decode(encoded, &reservation); err != nil ||
		reservation.RequestID != requestID {
		return nil, ErrRGB11Inconsistent
	}
	return &reservation, nil
}

func (s *ProjectionStore) DeleteReceiveReservation(requestID string) error {
	key, err := s.receiveReservationKey(requestID)
	if err != nil {
		return err
	}
	return s.deleteReservationRecord(key)
}

func (s *ProjectionStore) ListReceiveReservations() ([]*ReceiveReservation, error) {
	prefix, err := s.scopedPrefix("receive-reservation-")
	if err != nil {
		return nil, err
	}
	result := make([]*ReceiveReservation, 0)
	err = s.db.BatchRead(prefix, false, func(_, value []byte) error {
		var reservation ReceiveReservation
		if err := decode(value, &reservation); err != nil {
			return err
		}
		copy := reservation
		result = append(result, &copy)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(result, func(i, j int) bool { return result[i].RequestID < result[j].RequestID })
	return result, nil
}

// LocalMetadata is deliberately outside the portable snapshot prefix. It is
// used for device-local ordering cursors such as the last wallet head and is
// never treated as RGB contract state.
func (s *ProjectionStore) localMetadataKey(name string) ([]byte, error) {
	if name == "" || strings.ContainsAny(name, "/:") {
		return nil, ErrWalletScope
	}
	s.mu.RLock()
	scope := s.scope
	s.mu.RUnlock()
	if scope == "" {
		return nil, ErrWalletScope
	}
	return append(localMetadataPrefix(scope), name...), nil
}

func localMetadataPrefix(scope string) []byte { return []byte("rgb11-local-" + scope + "-") }

func (s *ProjectionStore) StageDeleteLocalMetadata(batch indexer.WriteBatch) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.scope == "" {
		return ErrWalletScope
	}
	return s.db.BatchRead(localMetadataPrefix(s.scope), false, func(key, _ []byte) error { return batch.Delete(key) })
}

func (s *ProjectionStore) SaveLocalMetadata(name string, value []byte) error {
	key, err := s.localMetadataWriteKey(name, value)
	if err != nil {
		return err
	}
	// Local cursors never enter the portable RGB recovery snapshot. A single
	// KVDB.Write is atomic and must not advance its backup generation.
	return s.db.Write(key, append([]byte(nil), value...))
}

// StageLocalMetadata stores a device-local cursor in the caller's atomic batch.
func (s *ProjectionStore) StageLocalMetadata(batch indexer.WriteBatch, name string, value []byte) error {
	key, err := s.localMetadataWriteKey(name, value)
	if err != nil {
		return err
	}
	return batch.Put(key, append([]byte(nil), value...))
}

func (s *ProjectionStore) localMetadataWriteKey(name string, value []byte) ([]byte, error) {
	if s == nil || s.db == nil || len(value) == 0 {
		return nil, ErrWalletScope
	}
	return s.localMetadataKey(name)
}

func (s *ProjectionStore) LoadLocalMetadata(name string) ([]byte, error) {
	if s == nil || s.db == nil {
		return nil, ErrWalletScope
	}
	key, err := s.localMetadataKey(name)
	if err != nil {
		return nil, err
	}
	value, err := s.db.Read(key)
	return append([]byte(nil), value...), err
}

// ValidateAndStoreConsignment runs the configured consensus validator before
// atomically storing the raw object and its immutable receipt.
func (s *ProjectionStore) ValidateAndStoreConsignment(ctx context.Context, validator ConsensusValidator, evidence BitcoinEvidenceProvider, raw []byte) (*ValidationReceipt, error) {
	if s == nil || s.db == nil {
		return nil, ErrValidationReceipt
	}
	receipt, err := ValidateWith(ctx, validator, raw, evidence)
	if err != nil {
		return nil, err
	}
	previous, loadErr := s.LoadValidationReceipt(receipt.ConsignmentHash)
	if loadErr == nil {
		// Proofs bind the complete receipt hash, including its first validation
		// time. Revalidation must still run above, but cannot rewrite that
		// evidence while other outputs reference it.
		receipt.ValidatedAt = previous.ValidatedAt
		previousBytes, err := encode(previous)
		if err != nil {
			return nil, err
		}
		revalidatedBytes, err := encode(receipt)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(previousBytes, revalidatedBytes) {
			return nil, fmt.Errorf("%w: immutable consignment receipt changed", ErrValidationReceipt)
		}
	} else if !errors.Is(loadErr, indexer.ErrKeyNotFound) {
		return nil, loadErr
	}
	encodedReceipt, err := encode(receipt)
	if err != nil {
		return nil, err
	}
	validationKey, err := s.validationKey(receipt.ConsignmentHash)
	if err != nil {
		return nil, err
	}
	objectKey, err := s.objectKey(receipt.ConsignmentHash)
	if err != nil {
		return nil, err
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return nil, err
	}
	defer batch.Close()
	if err := batch.Put(objectKey, append([]byte(nil), raw...)); err != nil {
		return nil, err
	}
	if err := batch.Put(validationKey, encodedReceipt); err != nil {
		return nil, err
	}
	if err := batch.Flush(); err != nil {
		return nil, err
	}
	return receipt, nil
}

func (s *ProjectionStore) LoadValidationReceipt(consignmentHash string) (*ValidationReceipt, error) {
	if decoded, err := hex.DecodeString(consignmentHash); err != nil || len(decoded) != sha256.Size {
		return nil, ErrValidationReceipt
	}
	key, err := s.validationKey(consignmentHash)
	if err != nil {
		return nil, err
	}
	data, err := s.db.Read(key)
	if err != nil {
		return nil, err
	}
	var receipt ValidationReceipt
	if err := decode(data, &receipt); err != nil {
		return nil, err
	}
	if err := receipt.validate(consignmentHash); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// withKnownContracts enumerates immutable contract references and validated
// consignment receipts from the current scope. It never reads the ticker cache
// or a network service. Resolving an immutable object verifies its content hash.
func (s *ProjectionStore) withKnownContracts(match func(indexer.AssetName, string, []byte) error) error {
	if s == nil || s.db == nil {
		return ErrWalletScope
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.scope == "" {
		return ErrWalletScope
	}
	prefix := "rgb11-" + s.scope + "-"
	seen := make(map[string]bool)
	var ids = make(map[indexer.AssetName]string)
	visit := func(raw []byte, container *coreconsignment.Container) error {
		id, err := RGB11ContractIDHex(container.ContractID)
		if err != nil {
			return err
		}
		name, err := ContractAssetKeyFromContainer(container, "")
		if err != nil {
			return err
		}
		if previous := ids[name]; previous != "" && previous != id {
			return dkvsindexer.ErrWriteConflict
		}
		ids[name] = id
		if already := seen[id]; already {
			return nil
		}
		seen[id] = true
		return match(name, container.ContractID, raw)
	}
	load := func(hash string) ([]byte, *coreconsignment.Container, error) {
		if !isHashHex(hash) {
			return nil, nil, ErrValidationReceipt
		}
		raw, err := s.db.Read([]byte(prefix + "object-" + hash))
		if err != nil {
			return nil, nil, err
		}
		digest := sha256.Sum256(raw)
		if hex.EncodeToString(digest[:]) != hash {
			return nil, nil, ErrValidationReceipt
		}
		container, err := coreconsignment.Decode(raw)
		if err != nil || !container.GenesisValid {
			return nil, nil, ErrValidationReceipt
		}
		return raw, container, nil
	}
	// Prefer an existing full contract over reconstructing from a transfer.
	contractPrefix := []byte(prefix + "contract-object-")
	if err := s.db.BatchRead(contractPrefix, false, func(key, value []byte) error {
		raw, container, err := load(string(value))
		if err != nil {
			return err
		}
		digest := sha256.Sum256([]byte(container.ContractID))
		if container.Armor == nil || container.Armor.Type != "contract" ||
			string(key[len(contractPrefix):]) != hex.EncodeToString(digest[:]) {
			return ErrValidationReceipt
		}
		return visit(raw, container)
	}); err != nil {
		return err
	}
	validationPrefix := []byte(prefix + "validation-")
	return s.db.BatchRead(validationPrefix, false, func(key, value []byte) error {
		hash := string(key[len(validationPrefix):])
		var receipt ValidationReceipt
		if err := decode(value, &receipt); err != nil {
			return err
		}
		if err := receipt.validate(hash); err != nil {
			return err
		}
		id, err := RGB11ContractIDHex(receipt.ContractID)
		if err != nil {
			return err
		}
		if seen[id] {
			return nil
		}
		raw, container, err := load(hash)
		if err != nil {
			return err
		}
		if receipt.ContractID != container.ContractID || receipt.SchemaID != container.SchemaID {
			return ErrValidationReceipt
		}
		for _, allocation := range receipt.Allocations {
			expected, err := ContractAssetKeyFromContainer(container, allocation.AssetName.Type)
			if err != nil || expected != allocation.AssetName {
				return ErrValidationReceipt
			}
		}
		return visit(raw, container)
	})
}

func isHashHex(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == s
}

// FindValidatedContractByAssetName resolves a canonical name to the standalone
// contract ID and local consignment. It fails rather than choosing between
// distinct full IDs that share the same short name.
func (s *ProjectionStore) FindValidatedContractByAssetName(name indexer.AssetName) (string, []byte, error) {
	if !IsCanonicalAssetName(name) {
		return "", nil, ErrInvalidRGB11Asset
	}
	var contractID string
	var raw []byte
	err := s.withKnownContracts(func(candidate indexer.AssetName, id string, material []byte) error {
		if name.Type == "control" && candidate.Type == indexer.ASSET_TYPE_FT {
			candidate.Type = name.Type
		}
		if candidate == name {
			contractID, raw = id, material
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	if raw == nil {
		return "", nil, indexer.ErrKeyNotFound
	}
	return contractID, raw, nil
}

// ListKnownAssetNames lists the short names recorded in validated receipts,
// including contracts without owned outputs. Unlike a cold ticker rebuild it
// does not decode each nonempty receipt’s full consignment on a wallet refresh.
func (s *ProjectionStore) ListKnownAssetNames() ([]indexer.AssetName, error) {
	identities, err := s.ListKnownAssetIdentities()
	if err != nil {
		return nil, err
	}
	result := make([]indexer.AssetName, 0, len(identities))
	for _, identity := range identities {
		result = append(result, identity.Name)
	}
	return result, nil
}

type KnownAssetIdentity struct {
	Name       indexer.AssetName
	ContractID consensus.ContractID
}

// ListKnownAssetIdentities returns only identity metadata from this scope's
// validated receipt index. It never loads balance, lock or transfer state.
func (s *ProjectionStore) ListKnownAssetIdentities() ([]KnownAssetIdentity, error) {
	prefix, err := s.scopedPrefix("validation-")
	if err != nil {
		return nil, err
	}
	names := make(map[indexer.AssetName]consensus.ContractID)
	err = s.db.BatchRead(prefix, false, func(key, raw []byte) error {
		hash := string(key[len(prefix):])
		var receipt ValidationReceipt
		if err := decode(raw, &receipt); err != nil {
			return err
		}
		if err := receipt.validate(hash); err != nil {
			return err
		}
		descriptor, err := schemas.ByID(receipt.SchemaID)
		if err != nil {
			return err
		}
		assetType := indexer.ASSET_TYPE_FT
		if !descriptor.Fungible {
			assetType = indexer.ASSET_TYPE_NFT
		}
		var name indexer.AssetName
		if len(receipt.Allocations) != 0 {
			name = receipt.Allocations[0].AssetName
			name.Type = assetType
		} else {
			// Derive the name from the validated genesis even if no seal is ours.
			object, err := s.db.Read([]byte(strings.TrimSuffix(string(prefix), "validation-") + "object-" + hash))
			if err != nil {
				return err
			}
			digest := sha256.Sum256(object)
			if hex.EncodeToString(digest[:]) != hash {
				return ErrValidationReceipt
			}
			name, err = snapshotPrimaryAssetFromGenesis(object, &receipt)
			if err != nil {
				return err
			}
		}
		id, err := consensus.ParseContractID(receipt.ContractID)
		if err != nil {
			hexID, err := consensus.IDFromHex(receipt.ContractID)
			if err != nil {
				return err
			}
			id = consensus.ContractID(hexID)
		}
		if previous, exists := names[name]; exists && previous != id {
			return dkvsindexer.ErrWriteConflict
		}
		names[name] = id
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := make([]KnownAssetIdentity, 0, len(names))
	for name, id := range names {
		result = append(result, KnownAssetIdentity{Name: name, ContractID: id})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name.String() < result[j].Name.String() })
	return result, nil
}

func (s *ProjectionStore) LoadObject(consignmentHash string) ([]byte, error) {
	if decoded, err := hex.DecodeString(consignmentHash); err != nil || len(decoded) != sha256.Size {
		return nil, ErrValidationReceipt
	}
	key, err := s.objectKey(consignmentHash)
	if err != nil {
		return nil, err
	}
	value, err := s.db.Read(key)
	return append([]byte(nil), value...), err
}

// SaveContractObjectReference records which validated object contains the full
// contract consignment. The value only indexes immutable object-* data.
func (s *ProjectionStore) SaveContractObjectReference(contractID, consignmentHash string) error {
	if decoded, err := hex.DecodeString(consignmentHash); err != nil || len(decoded) != sha256.Size {
		return ErrValidationReceipt
	}
	key, err := s.contractObjectKey(contractID)
	if err != nil {
		return err
	}
	return s.writeReservationRecord(key, []byte(consignmentHash))
}

func (s *ProjectionStore) LoadContractObjectReference(contractID string) (string, error) {
	key, err := s.contractObjectKey(contractID)
	if err != nil {
		return "", err
	}
	value, err := s.db.Read(key)
	if err != nil {
		return "", err
	}
	consignmentHash := string(value)
	if decoded, err := hex.DecodeString(consignmentHash); err != nil || len(decoded) != sha256.Size {
		return "", ErrValidationReceipt
	}
	return consignmentHash, nil
}

// SavePreparedObject retains a pre-broadcast consignment without creating a
// valid receipt. Projection remains impossible until normal validation stores
// the receipt.
func (s *ProjectionStore) SavePreparedObject(consignmentHash string, raw []byte) error {
	decoded, err := hex.DecodeString(consignmentHash)
	if err != nil || len(decoded) != sha256.Size || len(raw) == 0 {
		return ErrValidationReceipt
	}
	actual := sha256.Sum256(raw)
	if !bytes.Equal(decoded, actual[:]) {
		return ErrValidationReceipt
	}
	key, err := s.objectKey(consignmentHash)
	if err != nil {
		return err
	}
	return s.writeReservationRecord(key, append([]byte(nil), raw...))
}

func (s *ProjectionStore) SavePreparedReceive(transferID, requestID string) error {
	if transferID == "" {
		return ErrValidationReceipt
	}
	decoded, err := hex.DecodeString(requestID)
	if err != nil || len(decoded) != sha256.Size {
		return ErrValidationReceipt
	}
	key, err := s.preparedReceiveKey(transferID)
	if err != nil {
		return err
	}
	return s.writeReservationRecord(key, []byte(requestID))
}

func (s *ProjectionStore) LoadPreparedReceive(transferID string) (string, error) {
	key, err := s.preparedReceiveKey(transferID)
	if err != nil {
		return "", err
	}
	raw, err := s.db.Read(key)
	if err != nil {
		return "", err
	}
	requestID := string(raw)
	decoded, err := hex.DecodeString(requestID)
	if err != nil || len(decoded) != sha256.Size {
		return "", ErrValidationReceipt
	}
	return requestID, nil
}

func (s *ProjectionStore) DeletePreparedReceive(transferID string) error {
	key, err := s.preparedReceiveKey(transferID)
	if err != nil {
		return err
	}
	return s.deleteReservationRecord(key)
}

// DiscardValidatedObject removes a consignment and its immutable validation
// receipt when receiver policy refuses it before projection. No spendable
// wallet history may refer to such an object.
func (s *ProjectionStore) DiscardValidatedObject(consignmentHash string) error {
	if decoded, err := hex.DecodeString(consignmentHash); err != nil || len(decoded) != sha256.Size {
		return ErrValidationReceipt
	}
	validationKey, err := s.validationKey(consignmentHash)
	if err != nil {
		return err
	}
	objectKey, err := s.objectKey(consignmentHash)
	if err != nil {
		return err
	}
	batch := s.db.NewWriteBatch()
	if batch == nil {
		return errors.New("RGB11 KVDB returned nil write batch")
	}
	defer batch.Close()
	if err := batch.Delete(validationKey); err != nil {
		return err
	}
	if err := batch.Delete(objectKey); err != nil {
		return err
	}
	return batch.Flush()
}

// SavePendingTransfer atomically persists private seal data, the unsigned
// witness transaction/PSBT and both recipient/local consignments before relay or
// broadcast is allowed.
func (s *ProjectionStore) SavePendingTransfer(pending *PendingTransfer) error {
	return s.SavePendingTransfers([]*PendingTransfer{pending})
}

// SavePendingTransfers atomically persists every recipient state belonging to
// one Bitcoin batch before any relay record can be published.
func (s *ProjectionStore) SavePendingTransfers(pendingList []*PendingTransfer) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if len(pendingList) == 0 {
		return ErrValidationReceipt
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	seen := make(map[string]struct{}, len(pendingList))
	for _, pending := range pendingList {
		if pending == nil || pending.State.TransferID == "" || len(pending.RecipientConsignment) == 0 ||
			len(pending.LocalConsignment) == 0 || len(pending.SignedTx) == 0 || len(pending.SignedPSBT) == 0 {
			return ErrValidationReceipt
		}
		if _, ok := seen[pending.State.TransferID]; ok {
			return ErrValidationReceipt
		}
		seen[pending.State.TransferID] = struct{}{}
		recipientHash := sha256.Sum256(pending.RecipientConsignment)
		if pending.State.ConsignmentHash != hex.EncodeToString(recipientHash[:]) {
			return ErrValidationReceipt
		}
		localHash := sha256.Sum256(pending.LocalConsignment)
		pending.RecipientObjectHash = hex.EncodeToString(recipientHash[:])
		pending.LocalObjectHash = hex.EncodeToString(localHash[:])
		for i := range pending.PreservedChanges {
			change := &pending.PreservedChanges[i]
			if err := change.bindObject(); err != nil {
				return err
			}
			key, err := s.objectKey(change.ObjectHash)
			if err != nil {
				return err
			}
			if err := batch.Put(key, append([]byte(nil), change.Consignment...)); err != nil {
				return err
			}
		}
		encodedPending, err := encode(pending)
		if err != nil {
			return err
		}
		pendingKey, err := s.pendingKey(pending.State.TransferID)
		if err != nil {
			return err
		}
		recipientKey, err := s.objectKey(hex.EncodeToString(recipientHash[:]))
		if err != nil {
			return err
		}
		localKey, err := s.objectKey(hex.EncodeToString(localHash[:]))
		if err != nil {
			return err
		}
		if err := batch.Put(recipientKey, append([]byte(nil), pending.RecipientConsignment...)); err != nil {
			return err
		}
		if err := batch.Put(localKey, append([]byte(nil), pending.LocalConsignment...)); err != nil {
			return err
		}
		if err := batch.Put(pendingKey, encodedPending); err != nil {
			return err
		}
	}
	return batch.Flush()
}

// ReadPendingTransferRecord is the private journal, without a common
// reservation overlay or object reads. Use it under the outer reservation
// read gate to compare the two stores before an irreversible action.
func (s *ProjectionStore) ReadPendingTransferRecord(transferID string) (*PendingTransfer, error) {
	key, err := s.pendingKey(transferID)
	if err != nil {
		return nil, err
	}
	raw, err := s.db.Read(key)
	if err != nil {
		return nil, err
	}
	var pending PendingTransfer
	if err := decode(raw, &pending); err != nil {
		return nil, err
	}
	if pending.State.TransferID != transferID {
		return nil, ErrInvalidProof
	}
	return &pending, nil
}

func (s *ProjectionStore) LoadPendingTransfer(transferID string) (*PendingTransfer, error) {
	pending, err := s.ReadPendingTransferRecord(transferID)
	if err != nil {
		return nil, err
	}
	if err := pending.LoadPreservedChanges(s.LoadObject); err != nil {
		return nil, err
	}
	state, err := s.reservationState(&pending.State)
	if err != nil {
		return nil, err
	}
	pending.State = *state
	return pending, nil
}

// CompareReservationState compares the private and common DB encodings by
// normalizing both with the RGB codec. Phase-only disagreements do not change
// the immutable witness identity; neither phase can then authorize a spend.
func CompareReservationState(observed, common *TransferState) (identical, phaseOnly bool, err error) {
	if observed == nil || common == nil {
		return false, false, ErrRGB11Inconsistent
	}
	want, err := encode(observed)
	if err != nil {
		return false, false, err
	}
	got, err := encode(common)
	if err != nil {
		return false, false, err
	}
	if bytes.Equal(want, got) {
		return true, false, nil
	}
	phase := *common
	phase.Status, phase.AckStatus = observed.Status, observed.AckStatus
	phase.RejectReason, phase.RejectedOpouts = observed.RejectReason, observed.RejectedOpouts
	got, err = encode(&phase)
	return false, err == nil && bytes.Equal(want, got), err
}

func (s *ProjectionStore) SavePendingTransferState(pending *PendingTransfer) error {
	return s.SavePendingTransferStates([]*PendingTransfer{pending})
}

// SavePendingTransferStates atomically advances all recipient lifecycle
// states belonging to one already-persisted Bitcoin batch.
func (s *ProjectionStore) SavePendingTransferStates(pendingList []*PendingTransfer) error {
	return s.savePendingTransferStates(pendingList, nil)
}

// CompareAndSavePendingTransferStates compares the exact local records. Signed
// Direct batch signing and broadcast completion also permit a concurrent
// forward delivery ACK.
func (s *ProjectionStore) CompareAndSavePendingTransferStates(expected, pendingList []*PendingTransfer) error {
	if len(expected) != len(pendingList) || len(expected) == 0 {
		return ErrValidationReceipt
	}
	if _, hasCommitGate := s.reservations.(ReservationCommitLocker); hasCommitGate {
		if completion := directBroadcastRows(expected, pendingList); completion != nil {
			return s.saveDirectBroadcast(completion)
		}
	}
	return s.savePendingTransferStates(pendingList, expected)
}

type directBroadcastRow struct {
	before, after *PendingTransfer
	mergeACK      bool
}

func directBroadcastRows(expected, desired []*PendingTransfer) []directBroadcastRow {
	first := expected[0]
	if first == nil || len(first.SignedPSBT) == 0 {
		return nil
	}

	signing := len(expected) > 1 && first.State.BatchID != "" && desired[0] != nil &&
		desired[0].State.Status == "broadcast-attempted"
	rows := make([]directBroadcastRow, len(expected))
	hasMerge := false
	for i, before := range expected {
		after := desired[i]
		if before == nil || after == nil || before.State.WitnessTxID != first.State.WitnessTxID ||
			before.State.BatchID != first.State.BatchID || before.State.SenderAccountID != first.State.SenderAccountID ||
			before.ReservationID != first.ReservationID || !slices.Equal(before.State.BatchTransferIDs, first.State.BatchTransferIDs) ||
			!slices.Equal(before.State.InputOutPoints, first.State.InputOutPoints) ||
			!bytes.Equal(before.SignedTx, first.SignedTx) || !bytes.Equal(before.SignedPSBT, first.SignedPSBT) {
			return nil
		}
		merge := mayMergeDirectBroadcastACK(before, after, signing)
		if signing && !bytes.Equal(after.SignedTx, desired[0].SignedTx) {
			return nil
		}
		rows[i] = directBroadcastRow{before: before, after: after, mergeACK: merge}
		hasMerge = hasMerge || merge
	}
	if !hasMerge {
		return nil
	}

	signedBytes := first.SignedTx
	if signing {
		signedBytes = desired[0].SignedTx
	}
	tx, ok := recoveryWitnessTx(signedBytes, first.State.WitnessTxID)
	if !ok || !tx.HasWitness() {
		return nil
	}
	for _, input := range tx.TxIn {
		if len(input.Witness) == 0 {
			return nil
		}
	}
	if signing {
		// Only witness bytes may have been added; the signer has already
		// verified them before saving the batch.
		var unsigned bytes.Buffer
		if tx.SerializeNoWitness(&unsigned) != nil || !bytes.Equal(unsigned.Bytes(), first.SignedTx) {
			return nil
		}
	}
	return rows
}

func mayMergeDirectBroadcastACK(before, after *PendingTransfer, signing bool) bool {
	state := &before.State
	if state.Status != "broadcast-attempted" ||
		!state.AddressMode || state.Direction != "send" || state.TransportMode != "address-dkvs" ||
		before.ChannelSend != nil || state.DeliveryMode != "direct" || state.RelayDurability != "MAILBOX_COMMITTED" ||
		state.DeliveryRecordKey == "" || state.DeliveryRecordHash == "" ||
		state.AckStatus != "mailbox-committed" || state.DeliveryAcknowledged {
		return false
	}
	unchanged := *after
	if signing {
		if after.State.Status != state.Status {
			return false
		}
		unchanged.SignedTx = before.SignedTx
	} else {
		if after.State.Status != "broadcast" {
			return false
		}
		unchanged.State.Status = state.Status
	}
	baseline, err := encode(before)
	proposed, encodeErr := encode(&unchanged)
	return err == nil && encodeErr == nil && bytes.Equal(baseline, proposed)
}

func (s *ProjectionStore) saveDirectBroadcast(rows []directBroadcastRow) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	wb, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer wb.Close()
	batch, ok := wb.(*reservationBatch)
	if !ok {
		return ErrAtomicPersistenceUnavailable
	}
	prefix := "rgb11-" + batch.scope + "-pending-"
	keys := make([][]byte, len(rows))
	baselines := make([][]byte, len(rows))
	seen := make(map[string]bool, len(rows))
	for i, row := range rows {
		id := row.before.State.TransferID
		if id == "" || id != row.after.State.TransferID || seen[id] {
			return ErrValidationReceipt
		}
		seen[id] = true
		key, err := s.pendingKey(id)
		if err != nil {
			return err
		}
		if string(key) != prefix+id {
			return ErrWalletScope
		}
		keys[i] = key
		baselines[i], err = encode(row.before)
		if err != nil {
			return err
		}
	}

	return batch.flushWith(func() error {
		next := make([]*PendingTransfer, len(rows))
		for i, row := range rows {
			raw, err := s.db.Read(keys[i])
			if err != nil {
				return err
			}
			if bytes.Equal(raw, baselines[i]) {
				next[i] = row.after
				continue
			}
			if !row.mergeACK {
				return ErrLocalSnapshotChanged
			}
			acknowledged := *row.before
			acknowledged.State.AckStatus = "accepted"
			acknowledged.State.DeliveryAcknowledged = true
			accepted, err := encode(&acknowledged)
			if err != nil {
				return err
			}
			if !bytes.Equal(raw, accepted) {
				return ErrLocalSnapshotChanged
			}
			updated := *row.after
			updated.State.AckStatus = acknowledged.State.AckStatus
			updated.State.DeliveryAcknowledged = acknowledged.State.DeliveryAcknowledged
			next[i] = &updated
		}
		for i, pending := range next {
			encoded, err := encode(pending)
			if err != nil {
				return err
			}
			if err := batch.Put(keys[i], encoded); err != nil {
				return err
			}
		}
		return nil
	}, nil)
}

func (s *ProjectionStore) savePendingTransferStates(pendingList, expected []*PendingTransfer) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if len(pendingList) == 0 {
		return ErrValidationReceipt
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	seen := make(map[string]struct{}, len(pendingList))
	for _, pending := range pendingList {
		if pending == nil || pending.State.TransferID == "" {
			return ErrValidationReceipt
		}
		if _, ok := seen[pending.State.TransferID]; ok {
			return ErrValidationReceipt
		}
		seen[pending.State.TransferID] = struct{}{}
		encoded, err := encode(pending)
		if err != nil {
			return err
		}
		key, err := s.pendingKey(pending.State.TransferID)
		if err != nil {
			return err
		}
		if err := batch.Put(key, encoded); err != nil {
			return err
		}
	}
	if expected == nil {
		return batch.Flush()
	}
	checks := make(map[string][]byte, len(expected))
	for i, previous := range expected {
		if previous == nil || previous.State.TransferID != pendingList[i].State.TransferID {
			return ErrValidationReceipt
		}
		key, err := s.pendingKey(previous.State.TransferID)
		if err != nil {
			return err
		}
		baseline, err := encode(previous)
		if err != nil {
			return err
		}
		checks[string(key)] = baseline
	}
	return s.flushCompared(batch, checks)
}

// flushCompared checks observed local bytes inside the existing commit gate.
// A nil expected value means the key was absent when the operation started.
func (s *ProjectionStore) flushCompared(batch indexer.WriteBatch, expected map[string][]byte) error {
	check := func(indexer.WriteBatch) (func(bool), error) {
		for key, baseline := range expected {
			current, err := s.db.Read([]byte(key))
			if errors.Is(err, indexer.ErrKeyNotFound) && baseline == nil {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(current, baseline) {
				return nil, ErrLocalSnapshotChanged
			}
		}
		return nil, nil
	}
	if committer, ok := batch.(ReservationCommitBatch); ok {
		return committer.FlushWith(check)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := check(batch); err != nil {
		return err
	}
	return batch.Flush()
}

// CompactSettledRecipientConsignments removes duplicate runtime delivery
// bytes after every recipient sharing the Bitcoin transaction has settled.
// The content-addressed object remains immutable history and may be the only
// validated consumer or exact retry body available after recovery.
func (s *ProjectionStore) CompactSettledRecipientConsignments(transferIDs []string) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if len(transferIDs) == 0 {
		return ErrValidationReceipt
	}
	pendingList := make([]*PendingTransfer, 0, len(transferIDs))
	var recipientHash string
	for _, transferID := range transferIDs {
		pending, err := s.LoadPendingTransfer(transferID)
		if err != nil {
			return err
		}
		if pending.State.Status != "settled" {
			return nil
		}
		if recipientHash == "" {
			recipientHash = pending.State.ConsignmentHash
		} else if pending.State.ConsignmentHash != recipientHash {
			return ErrValidationReceipt
		}
		pending.RecipientConsignment = nil
		pendingList = append(pendingList, pending)
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	for _, pending := range pendingList {
		encoded, err := encode(pending)
		if err != nil {
			return err
		}
		key, err := s.pendingKey(pending.State.TransferID)
		if err != nil {
			return err
		}
		if err := batch.Put(key, encoded); err != nil {
			return err
		}
	}
	return batch.Flush()
}

// CompactRejectedTransfers drops unbroadcast transaction and consignment
// payloads after a terminal batch refusal while retaining the small lifecycle
// record for UI/history. RGB carrier history is never deleted by this method.
func (s *ProjectionStore) CompactRejectedTransfers(transferIDs []string) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if len(transferIDs) == 0 {
		return ErrValidationReceipt
	}
	pendingList := make([]*PendingTransfer, 0, len(transferIDs))
	objectHashes := make(map[string]struct{})
	for _, transferID := range transferIDs {
		pending, err := s.LoadPendingTransfer(transferID)
		if err != nil {
			return err
		}
		if pending.State.Status != "rejected" {
			return ErrValidationReceipt
		}
		for _, raw := range [][]byte{pending.RecipientConsignment, pending.LocalConsignment} {
			if len(raw) > 0 {
				hash := sha256.Sum256(raw)
				objectHashes[hex.EncodeToString(hash[:])] = struct{}{}
			}
		}
		for _, change := range pending.PreservedChanges {
			objectHashes[change.ObjectHash] = struct{}{}
		}
		pending.RecipientConsignment = nil
		pending.LocalConsignment = nil
		pending.RecipientObjectHash = ""
		pending.LocalObjectHash = ""
		pending.SignedTx = nil
		pending.SignedPSBT = nil
		pending.ChangeSeals = nil
		pending.PreservedChanges = nil
		pendingList = append(pendingList, pending)
	}
	references, err := s.objectReferences()
	if err != nil {
		return err
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	for _, pending := range pendingList {
		encoded, err := encode(pending)
		if err != nil {
			return err
		}
		key, err := s.pendingKey(pending.State.TransferID)
		if err != nil {
			return err
		}
		if err := batch.Put(key, encoded); err != nil {
			return err
		}
	}
	for hash := range objectHashes {
		if _, referenced := references[hash]; referenced {
			continue
		}
		key, err := s.objectKey(hash)
		if err != nil {
			return err
		}
		if err := batch.Delete(key); err != nil {
			return err
		}
	}
	return batch.Flush()
}

// objectReferences returns consignment objects which are still part of an
// active lifecycle or wallet recovery history. Sender compaction must not
// delete one of these objects: a self-transfer stores its sender state under
// pending-* and its independent receiver state under transfer-*.
func (s *ProjectionStore) objectReferences() (map[string]struct{}, error) {
	references := make(map[string]struct{})
	transfers, err := s.ListTransfers()
	if err != nil {
		return nil, err
	}
	receives := make(map[string]*TransferState)
	for _, state := range transfers {
		if state == nil {
			continue
		}
		if state.Direction == "receive" {
			receives[state.TransferID] = state
		}
		if state.ConsignmentHash == "" {
			continue
		}
		switch state.Status {
		case "rejected", "conflicted", "failed", "cancelled", "settled":
		default:
			references[state.ConsignmentHash] = struct{}{}
		}
	}
	proofs, err := s.ListProofs()
	if err != nil {
		return nil, err
	}
	for _, proof := range proofs {
		if proof != nil && proof.ConsignmentHash != "" {
			references[proof.ConsignmentHash] = struct{}{}
		}
	}
	pendingPrefix, err := s.scopedPrefix("pending-")
	if err != nil {
		return nil, err
	}
	if err := s.db.BatchRead(pendingPrefix, false, func(_, value []byte) error {
		var pending PendingTransfer
		if err := decode(value, &pending); err != nil {
			return err
		}
		if pending.State.Status != "rejected" {
			for _, change := range pending.PreservedChanges {
				references[change.ObjectHash] = struct{}{}
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	contractPrefix, err := s.scopedPrefix("contract-object-")
	if err != nil {
		return nil, err
	}
	if err := s.db.BatchRead(contractPrefix, false, func(_, value []byte) error {
		hash := string(value)
		if decoded, err := hex.DecodeString(hash); err != nil || len(decoded) != sha256.Size {
			return ErrValidationReceipt
		}
		references[hash] = struct{}{}
		return nil
	}); err != nil {
		return nil, err
	}
	prefix, err := s.scopedPrefix("prepared-receive-")
	if err != nil {
		return nil, err
	}
	if err := s.db.BatchRead(prefix, false, func(key, value []byte) error {
		transferID := strings.TrimPrefix(string(key), string(prefix))
		requestID := string(value)
		decodedRequestID, decodeErr := hex.DecodeString(requestID)
		if transferID == "" || decodeErr != nil || len(decodedRequestID) != sha256.Size {
			return ErrValidationReceipt
		}
		state := receives[transferID]
		if state == nil || state.ConsignmentHash == "" {
			return fmt.Errorf("%w: prepared RGB11 receive %s has no lifecycle state", ErrValidationReceipt, transferID)
		}
		references[state.ConsignmentHash] = struct{}{}
		return nil
	}); err != nil {
		return nil, err
	}
	return references, nil
}

// SaveTransferState persists lifecycle history which has no sender-side
// private PSBT payload, such as an incoming transfer accepted by this wallet.
func (s *ProjectionStore) SaveTransferState(state *TransferState) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if state == nil || state.TransferID == "" || state.Direction == "" || state.Status == "" {
		return ErrValidationReceipt
	}
	encoded, err := encode(state)
	if err != nil {
		return err
	}
	key, err := s.transferKey(state.TransferID)
	if err != nil {
		return err
	}
	return s.writeReservationRecord(key, encoded)
}

// CompareAndSaveTransferState applies a network result only to the receive
// record observed before the request. It does not change the record encoding.
func (s *ProjectionStore) CompareAndSaveTransferState(expected, state *TransferState) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if expected == nil || state == nil || expected.TransferID != state.TransferID {
		return ErrValidationReceipt
	}
	key, err := s.transferKey(state.TransferID)
	if err != nil {
		return err
	}
	baseline, err := encode(expected)
	if err != nil {
		return err
	}
	encoded, err := encode(state)
	if err != nil {
		return err
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put(key, encoded); err != nil {
		return err
	}
	return s.flushCompared(batch, map[string][]byte{string(key): baseline})
}

func (s *ProjectionStore) LoadTransferState(transferID string) (*TransferState, error) {
	key, err := s.transferKey(transferID)
	if err != nil {
		return nil, err
	}
	raw, err := s.db.Read(key)
	if err != nil {
		return nil, err
	}
	var state TransferState
	if err := decode(raw, &state); err != nil {
		return nil, err
	}
	return s.reservationState(&state)
}

func (s *ProjectionStore) ListTransfers() ([]*TransferState, error) {
	type transferKey struct {
		direction  string
		transferID string
	}
	byID := make(map[transferKey]*TransferState)
	prefix, err := s.scopedPrefix("pending-")
	if err != nil {
		return nil, err
	}
	err = s.db.BatchRead(prefix, false, func(_, value []byte) error {
		var pending PendingTransfer
		if err := decode(value, &pending); err != nil {
			return err
		}
		state := pending.State
		byID[transferKey{direction: state.Direction, transferID: state.TransferID}] = &state
		return nil
	})
	if err != nil {
		return nil, err
	}
	prefix, err = s.scopedPrefix("transfer-")
	if err != nil {
		return nil, err
	}
	if err := s.db.BatchRead(prefix, false, func(_, value []byte) error {
		var state TransferState
		if err := decode(value, &state); err != nil {
			return err
		}
		key := transferKey{direction: state.Direction, transferID: state.TransferID}
		if _, exists := byID[key]; !exists {
			copy := state
			byID[key] = &copy
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var authoritative map[string]*TransferState
	_, reservationAuthoritative := s.reservations.(ReservationStateReader)
	if reservationAuthoritative {
		reader := s.reservations.(ReservationStateReader)
		s.mu.RLock()
		scope := s.scope
		s.mu.RUnlock()
		authoritative, err = reader.LoadReservationStates(scope)
		if err != nil {
			return nil, err
		}
	}
	states := make([]*TransferState, 0, len(byID))
	for _, state := range byID {
		if reservationAuthoritative {
			current := authoritative[state.Direction+":"+state.TransferID]
			if current == nil {
				return nil, ErrRGB11Inconsistent
			}
			state = current
		}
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

// CommitProjection writes the generic TxOutput and its RGB proof sidecar in
// one KVDB batch. The outpoint is locked first, so any storage failure is
// fail-safe: it may leave an extra lock but can never expose an unlocked RGB
// carrier without its proof.
func (s *ProjectionStore) CommitProjection(output *indexer.TxOutput, asset *indexer.AssetInfo, proof *AllocationProof) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if s == nil || s.db == nil || s.locker == nil || output == nil || asset == nil || proof == nil {
		return ErrProjectionMismatch
	}
	if output.OutPointStr == "" || proof.OutPoint != output.OutPointStr || proof.AssetName != asset.Name ||
		asset.Name.Protocol != Protocol || asset.BindingSat != 0 {
		return ErrProjectionMismatch
	}
	if proof.Status != "valid" && proof.Status != "settled" {
		return ErrInvalidProof
	}
	receipt, err := s.LoadValidationReceipt(proof.ConsignmentHash)
	if err != nil {
		return ErrInvalidProof
	}
	receiptHash, err := receipt.Hash()
	if err != nil {
		return err
	}
	if proof.ValidationHash != receiptHash {
		return ErrInvalidProof
	}
	matched := false
	for _, allocation := range receipt.Allocations {
		if allocation.OutPoint == proof.OutPoint && allocation.AssetName == proof.AssetName &&
			allocation.OperationID == proof.OperationID && allocation.AssignmentType == proof.AssignmentType &&
			allocation.AssignmentIndex == proof.AssignmentIndex && allocation.StateClass == proof.StateClass &&
			bytes.Equal(allocation.StateData, proof.StateData) && bytes.Equal(allocation.SealDisclosure, proof.SealDisclosure) &&
			allocation.Amount.Cmp(&asset.Amount) == 0 {
			matched = true
			break
		}
	}
	if !matched {
		return ErrInvalidProof
	}
	if err := s.locker.LockUtxo(output.OutPointStr, sdkcommon.UtxoLockRGB); err != nil {
		return err
	}
	projected := output.Clone()
	if current, err := s.LoadOutput(output.OutPointStr); err == nil {
		for _, currentAsset := range current.Assets {
			projected.RemoveAsset(&currentAsset.Name)
			if err := projected.Assets.Add(&currentAsset); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	projected.RemoveAsset(&asset.Name)
	if err := projected.Assets.Add(asset); err != nil {
		return err
	}
	encodedOutput, err := encode(projected)
	if err != nil {
		return err
	}
	encodedProof, err := encode(proof)
	if err != nil {
		return err
	}
	outputDBKey, err := s.outputKey(output.OutPointStr)
	if err != nil {
		return err
	}
	proofDBKey, err := s.proofKey(output.OutPointStr, asset.Name)
	if err != nil {
		return err
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put(outputDBKey, encodedOutput); err != nil {
		return err
	}
	if err := batch.Put(proofDBKey, encodedProof); err != nil {
		return err
	}
	return batch.Flush()
}

func (s *ProjectionStore) LoadOutput(outpoint string) (*indexer.TxOutput, error) {
	key, err := s.outputKey(outpoint)
	if err != nil {
		return nil, err
	}
	data, err := s.db.Read(key)
	if err != nil {
		return nil, err
	}
	var output indexer.TxOutput
	if err := decode(data, &output); err != nil {
		return nil, err
	}
	return &output, nil
}

func (s *ProjectionStore) LoadProof(outpoint string, name indexer.AssetName) (*AllocationProof, error) {
	key, err := s.proofKey(outpoint, name)
	if err != nil {
		return nil, err
	}
	data, err := s.db.Read(key)
	if err != nil {
		return nil, err
	}
	var proof AllocationProof
	if err := decode(data, &proof); err != nil {
		return nil, err
	}
	return &proof, nil
}

// ListProofsAtOutpoint observes only this carrier's sidecars. Callers that
// also inspect its output/receipts must hold their reservation read gate.
func (s *ProjectionStore) ListProofsAtOutpoint(outpoint string) (map[indexer.AssetName]*AllocationProof, error) {
	if outpoint == "" {
		return nil, ErrInvalidProof
	}
	prefix, err := s.scopedPrefix("proof-" + outpoint + "-")
	if err != nil {
		return nil, err
	}
	proofs := make(map[indexer.AssetName]*AllocationProof)
	err = s.db.BatchRead(prefix, false, func(key, raw []byte) error {
		proof := new(AllocationProof)
		if err := decode(raw, proof); err != nil {
			return err
		}
		if proof.OutPoint != outpoint || !IsCanonicalAssetName(proof.AssetName) ||
			string(key) != string(prefix)+proof.AssetName.String() || proofs[proof.AssetName] != nil {
			return ErrInvalidProof
		}
		proofs[proof.AssetName] = proof
		return nil
	})
	return proofs, err
}

// SaveProofState updates chain-derived lifecycle fields only. Consensus-bound
// proof identity is checked against the currently stored sidecar.
func (s *ProjectionStore) SaveProofState(proof *AllocationProof) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if proof == nil {
		return ErrInvalidProof
	}
	encoded, err := encode(proof)
	if err != nil {
		return err
	}
	key, err := s.proofKey(proof.OutPoint, proof.AssetName)
	if err != nil {
		return err
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put(key, encoded); err != nil {
		return err
	}
	check := func(indexer.WriteBatch) (func(bool), error) {
		current, err := s.LoadProof(proof.OutPoint, proof.AssetName)
		if err != nil {
			return nil, err
		}
		if current.OutPoint != proof.OutPoint || current.AssetName != proof.AssetName ||
			current.OperationID != proof.OperationID || current.AssignmentType != proof.AssignmentType ||
			current.AssignmentIndex != proof.AssignmentIndex || current.ConsignmentHash != proof.ConsignmentHash ||
			current.ValidationHash != proof.ValidationHash || current.StateClass != proof.StateClass ||
			!bytes.Equal(current.StateData, proof.StateData) || current.SealCommitment != proof.SealCommitment ||
			!bytes.Equal(current.SealDisclosure, proof.SealDisclosure) || current.WitnessTxID != proof.WitnessTxID ||
			!reflect.DeepEqual(current.CarrierBinding, proof.CarrierBinding) {
			return nil, ErrInvalidProof
		}
		return nil, nil
	}
	if committer, ok := batch.(ReservationCommitBatch); ok {
		return committer.FlushWith(check)
	}
	if _, err := check(batch); err != nil {
		return err
	}
	return batch.Flush()
}

func (s *ProjectionStore) prepareProjectionReplacements(replacements []ProjectionReplacement) (
	map[string]*indexer.TxOutput, []*AllocationProof, error,
) {
	if s == nil || s.db == nil || s.locker == nil || len(replacements) == 0 {
		return nil, nil, ErrProjectionMismatch
	}
	outputs := make(map[string]*indexer.TxOutput)
	proofs := make([]*AllocationProof, 0, len(replacements))
	seen := make(map[string]bool, len(replacements))
	for _, replacement := range replacements {
		if replacement.Output == nil || replacement.Asset == nil || replacement.Proof == nil ||
			replacement.Output.OutPointStr == "" || replacement.Output.OutPointStr != replacement.Proof.OutPoint ||
			replacement.Asset.Name != replacement.Proof.AssetName || replacement.Asset.Name.Protocol != Protocol ||
			(replacement.Proof.Status != "valid" && replacement.Proof.Status != "settled") {
			return nil, nil, ErrProjectionMismatch
		}
		receipt, err := s.LoadValidationReceipt(replacement.Proof.ConsignmentHash)
		if err != nil {
			return nil, nil, ErrInvalidProof
		}
		receiptHash, err := receipt.Hash()
		if err != nil || receiptHash != replacement.Proof.ValidationHash {
			return nil, nil, ErrInvalidProof
		}
		matched := false
		for _, allocation := range receipt.Allocations {
			if allocation.OutPoint == replacement.Proof.OutPoint && allocation.AssetName == replacement.Proof.AssetName &&
				allocation.OperationID == replacement.Proof.OperationID && allocation.AssignmentType == replacement.Proof.AssignmentType &&
				allocation.AssignmentIndex == replacement.Proof.AssignmentIndex && allocation.StateClass == replacement.Proof.StateClass &&
				bytes.Equal(allocation.StateData, replacement.Proof.StateData) &&
				bytes.Equal(allocation.SealDisclosure, replacement.Proof.SealDisclosure) &&
				allocation.Amount.Cmp(&replacement.Asset.Amount) == 0 {
				matched = true
				break
			}
		}
		if !matched {
			return nil, nil, ErrInvalidProof
		}
		if err := s.locker.LockUtxo(replacement.Output.OutPointStr, sdkcommon.UtxoLockRGB); err != nil {
			return nil, nil, err
		}
		projected := outputs[replacement.Output.OutPointStr]
		if projected == nil {
			projected = replacement.Output.Clone()
			if current, err := s.LoadOutput(replacement.Output.OutPointStr); err == nil {
				projected.Assets = current.Assets.Clone()
			} else if !errors.Is(err, indexer.ErrKeyNotFound) {
				return nil, nil, err
			} else {
				projected.Assets = nil
			}
			outputs[replacement.Output.OutPointStr] = projected
		}
		projectionID := replacement.Output.OutPointStr + "|" + replacement.Asset.Name.String()
		if seen[projectionID] {
			return nil, nil, fmt.Errorf("%w: duplicate replacement asset", ErrProjectionMismatch)
		}
		seen[projectionID] = true
		projected.RemoveAsset(&replacement.Asset.Name)
		if err := projected.Assets.Add(replacement.Asset); err != nil {
			return nil, nil, err
		}
		proofs = append(proofs, replacement.Proof)
	}
	return outputs, proofs, nil
}

// StageProjections stores locally validated transaction outputs without
// deleting the consumed carriers. The consumed proofs remain as rollback data
// until Bitcoin evidence confirms which transaction state is active.
func (s *ProjectionStore) StageProjections(replacements []ProjectionReplacement) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	outputs, proofs, err := s.prepareProjectionReplacements(replacements)
	if err != nil {
		return err
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	for outpoint, output := range outputs {
		encoded, err := encode(output)
		if err != nil {
			return err
		}
		key, err := s.outputKey(outpoint)
		if err != nil {
			return err
		}
		if err := batch.Put(key, encoded); err != nil {
			return err
		}
	}
	for _, proof := range proofs {
		encoded, err := encode(proof)
		if err != nil {
			return err
		}
		key, err := s.proofKey(proof.OutPoint, proof.AssetName)
		if err != nil {
			return err
		}
		if err := batch.Put(key, encoded); err != nil {
			return err
		}
	}
	return batch.Flush()
}

// StageDeleteCarrierProjection removes a fully validated carrier's output and
// its exact sidecars. Settled change records arrive with the carrier's private
// disclosures removed. The caller validates and commits them with the lock.
func (s *ProjectionStore) StageDeleteCarrierProjection(batch indexer.WriteBatch, output *indexer.TxOutput,
	changes []*PendingTransfer) error {
	key, err := s.outputKey(output.OutPointStr)
	if err != nil {
		return err
	}
	for _, asset := range output.Assets {
		key, err := s.proofKey(output.OutPointStr, asset.Name)
		if err != nil {
			return err
		}
		if err := batch.Delete(key); err != nil {
			return err
		}
	}
	for _, pending := range changes {
		pendingKey, err := s.pendingKey(pending.State.TransferID)
		if err != nil {
			return err
		}
		raw, err := encode(pending)
		if err != nil {
			return err
		}
		if err := batch.Put(pendingKey, raw); err != nil {
			return err
		}
	}
	return batch.Delete(key)
}

// DeleteProjections removes derived outputs while retaining validation
// history. It is used to roll a staged mempool transition back after eviction
// or a chain reorganization.
func (s *ProjectionStore) DeleteProjections(outpoints []string) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if s == nil || s.db == nil {
		return ErrProjectionMismatch
	}
	remove := make(map[string]bool, len(outpoints))
	for _, outpoint := range outpoints {
		if outpoint != "" {
			remove[outpoint] = true
		}
	}
	if len(remove) == 0 {
		return nil
	}
	proofs, err := s.ListProofs()
	if err != nil {
		return err
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	for outpoint := range remove {
		key, err := s.outputKey(outpoint)
		if err != nil {
			return err
		}
		if err := batch.Delete(key); err != nil {
			return err
		}
	}
	for _, proof := range proofs {
		if !remove[proof.OutPoint] {
			continue
		}
		key, err := s.proofKey(proof.OutPoint, proof.AssetName)
		if err != nil {
			return err
		}
		if err := batch.Delete(key); err != nil {
			return err
		}
	}
	return batch.Flush()
}

// ReplaceProjections atomically switches consumed carriers to locally
// validated change allocations. Every replacement is locked and receipt-
// checked before the write batch can delete any old projection.
func (s *ProjectionStore) ReplaceProjections(consumedOutpoints []string, replacements []ProjectionReplacement) (errRet error) {
	defer s.notifyAssetChange(&errRet)
	if s == nil || s.db == nil || s.locker == nil || len(consumedOutpoints) == 0 {
		return ErrProjectionMismatch
	}
	outputs, proofs, err := s.prepareProjectionReplacements(replacements)
	if err != nil {
		return err
	}
	oldProofs, err := s.ListProofs()
	if err != nil {
		return err
	}
	consumed := make(map[string]bool, len(consumedOutpoints))
	for _, outpoint := range consumedOutpoints {
		consumed[outpoint] = true
	}
	batch, err := s.newWriteBatch()
	if err != nil {
		return err
	}
	defer batch.Close()
	for outpoint := range consumed {
		key, err := s.outputKey(outpoint)
		if err != nil {
			return err
		}
		if err := batch.Delete(key); err != nil {
			return err
		}
	}
	for _, proof := range oldProofs {
		if !consumed[proof.OutPoint] {
			continue
		}
		key, err := s.proofKey(proof.OutPoint, proof.AssetName)
		if err != nil {
			return err
		}
		if err := batch.Delete(key); err != nil {
			return err
		}
	}
	for outpoint, output := range outputs {
		encoded, err := encode(output)
		if err != nil {
			return err
		}
		key, err := s.outputKey(outpoint)
		if err != nil {
			return err
		}
		if err := batch.Put(key, encoded); err != nil {
			return err
		}
	}
	for _, proof := range proofs {
		encoded, err := encode(proof)
		if err != nil {
			return err
		}
		key, err := s.proofKey(proof.OutPoint, proof.AssetName)
		if err != nil {
			return err
		}
		if err := batch.Put(key, encoded); err != nil {
			return err
		}
	}
	return batch.Flush()
}

func (s *ProjectionStore) ListOutputs() ([]*indexer.TxOutput, error) {
	outputs := make([]*indexer.TxOutput, 0)
	prefix, err := s.scopedPrefix("output-")
	if err != nil {
		return nil, err
	}
	err = s.db.BatchRead(prefix, false, func(_, value []byte) error {
		var output indexer.TxOutput
		if err := decode(value, &output); err != nil {
			return err
		}
		outputs = append(outputs, &output)
		return nil
	})
	return outputs, err
}

func (s *ProjectionStore) ListProofs() ([]*AllocationProof, error) {
	proofs := make([]*AllocationProof, 0)
	prefix, err := s.scopedPrefix("proof-")
	if err != nil {
		return nil, err
	}
	err = s.db.BatchRead(prefix, false, func(_, value []byte) error {
		var proof AllocationProof
		if err := decode(value, &proof); err != nil {
			return err
		}
		proofs = append(proofs, &proof)
		return nil
	})
	return proofs, err
}

func (s *ProjectionStore) Balance(name indexer.AssetName) (*indexer.Decimal, error) {
	if name.Protocol != Protocol {
		return nil, ErrInvalidRGB11Asset
	}
	if reader, ok := s.reservations.(ReservationCommitReader); ok {
		release := reader.LockReservationRead()
		defer release()
	}
	outputs, err := s.ListOutputs()
	if err != nil {
		return nil, err
	}
	proofs, err := s.ListProofs()
	if err != nil {
		return nil, err
	}
	current := make(map[string]bool, len(proofs))
	for _, proof := range proofs {
		if proof.Status != "spending" && proof.Status != "inconsistent" && proof.Status != "orphaned" {
			current[proof.OutPoint+"|"+proof.AssetName.String()] = true
		}
	}
	var total *indexer.Decimal
	for _, output := range outputs {
		amount := output.GetAsset(&name)
		if amount == nil || !current[output.OutPointStr+"|"+name.String()] {
			continue
		}
		if total == nil {
			total = amount.Clone()
		} else {
			total = total.AddAlignPrecision(amount)
		}
	}
	return total, nil
}

func (s *ProjectionStore) AssertConsistent(outpoint string, name indexer.AssetName) error {
	output, err := s.LoadOutput(outpoint)
	if err != nil {
		return err
	}
	proof, err := s.LoadProof(outpoint, name)
	if err != nil {
		return err
	}
	if proof.OutPoint != outpoint || proof.AssetName != name || output.GetAsset(&name) == nil {
		return fmt.Errorf("%w: %s", ErrProjectionMismatch, outpoint)
	}
	return nil
}
