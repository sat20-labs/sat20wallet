package rgb11wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consensus"
	strict "github.com/sat20-labs/rgb11/strict_encoding"
)

var (
	ErrConsensusValidatorUnavailable = errors.New("RGB11 consensus validator is unavailable")
	ErrValidationReceipt             = errors.New("invalid RGB11 validation receipt")
)

// ValidatedAllocation is an allocation produced by the consensus validator,
// not by the Indexer or UI.
type ValidatedAllocation struct {
	OutPoint           string            `json:"outpoint"`
	AssetName          indexer.AssetName `json:"asset_name"`
	Amount             indexer.Decimal   `json:"amount"`
	OperationID        string            `json:"operation_id"`
	AssignmentType     uint32            `json:"assignment_type"`
	AssignmentIndex    uint32            `json:"assignment_index"`
	StateClass         string            `json:"state_class"`
	StateData          []byte            `json:"state_data,omitempty"`
	SealDisclosure     []byte            `json:"seal_disclosure"`
	SealBlinding       uint64            `json:"seal_blinding"`
	WitnessTxPtr       bool              `json:"witness_tx_ptr"`
	CommitmentMethod   string            `json:"commitment_method,omitempty"`
	CarrierInternalKey []byte            `json:"carrier_internal_key,omitempty"`
	TapretRoot         []byte            `json:"tapret_root,omitempty"`
	TapretProof        []byte            `json:"tapret_proof,omitempty"`
	WitnessTxID        string            `json:"-"`
}

// ValidationReceipt binds an accepted consignment to the exact allocations
// the Go consensus engine validated. ProjectionStore requires this receipt,
// so a caller cannot turn an armored transport blob into wallet balance by
// setting proof.Status = "valid".
type ValidationReceipt struct {
	Version         uint32                `json:"version"`
	EngineBuildID   string                `json:"engine_build_id"`
	ConsignmentHash string                `json:"consignment_hash"`
	ContractID      string                `json:"contract_id"`
	SchemaID        string                `json:"schema_id"`
	TransferID      string                `json:"transfer_id,omitempty"`
	StateHash       [32]byte              `json:"state_hash"`
	ValidatedAt     int64                 `json:"validated_at"`
	Allocations     []ValidatedAllocation `json:"allocations"`
	Status          string                `json:"status"`
}

type ConsensusValidator interface {
	ValidateConsignment(ctx context.Context, raw []byte, evidence BitcoinEvidenceProvider) (*ValidationReceipt, error)
}

type PreparedValidation struct {
	Receipt      *ValidationReceipt
	Outputs      map[string]*BitcoinUTXO
	WitnessTxIDs []string
}

// PreparedHistoryValidation contains core-validated outputs and consumer
// edges from an embedded prepared branch. Its allocations describe the RGB
// graph only; they do not assert current Bitcoin ownership or spendability.
type PreparedHistoryValidation struct {
	ContractID            string
	Allocations           []ValidatedAllocation
	HistoricalAllocations []HistoricalAllocation
	Outputs               map[string]*BitcoinUTXO
	WitnessTxIDs          []string
	Consumers             []ValidatedConsumer
}

// HistoricalAllocation is an RGB allocation proven by core's complete
// historical graph. WitnessState records the creating witness evidence, but
// this transient report does not assert current Bitcoin ownership.
type HistoricalAllocation struct {
	Allocation   ValidatedAllocation
	WitnessState uint8
}

// HistoricalValidation contains typed graph facts from a successful core
// history validation. MaterialReceipt binds the same raw consignment to the
// complete selected graph; it is never current ownership or spendability.
type HistoricalValidation struct {
	MaterialReceipt *ValidationReceipt
	Allocations     []HistoricalAllocation
	Consumers       []ValidatedConsumer
}

// ValidatedConsumer is an exact full Opout-to-transition edge produced by the
// RGB core after complete history validation. Wallet projection code must not
// infer consumers by decoding transition wire fields itself.
type ValidatedConsumer struct {
	ConsignmentHash     string
	ContractID          string
	InputOperationID    string
	AssignmentType      uint32
	AssignmentIndex     uint32
	ConsumerOperationID string
	BundleID            string
	WitnessTxID         string
	WitnessState        uint8
}

type PreparedConsensusValidator interface {
	ValidatePreparedConsignment(ctx context.Context, raw []byte,
		evidence BitcoinEvidenceProvider) (*PreparedValidation, error)
}

func ValidateWith(ctx context.Context, validator ConsensusValidator, raw []byte, evidence BitcoinEvidenceProvider) (*ValidationReceipt, error) {
	if validator == nil || evidence == nil {
		return nil, ErrConsensusValidatorUnavailable
	}
	if len(raw) == 0 {
		return nil, ErrValidationReceipt
	}
	receipt, err := validator.ValidateConsignment(ctx, raw, evidence)
	if err != nil {
		return nil, err
	}
	want := sha256.Sum256(raw)
	if err := receipt.validate(hex.EncodeToString(want[:])); err != nil {
		return nil, err
	}
	return receipt, nil
}

func ValidatePreparedWith(ctx context.Context, validator PreparedConsensusValidator, raw []byte,
	evidence BitcoinEvidenceProvider) (*PreparedValidation, error) {
	if validator == nil || evidence == nil || len(raw) == 0 {
		return nil, ErrConsensusValidatorUnavailable
	}
	prepared, err := validator.ValidatePreparedConsignment(ctx, raw, evidence)
	if err != nil {
		return nil, err
	}
	want := sha256.Sum256(raw)
	if prepared == nil || prepared.Receipt == nil || prepared.Receipt.Status != "prepared" ||
		len(prepared.WitnessTxIDs) != 1 {
		return nil, ErrValidationReceipt
	}
	if err := prepared.Receipt.validateStatus(hex.EncodeToString(want[:]), "prepared"); err != nil {
		return nil, err
	}
	return prepared, nil
}

func (r *ValidationReceipt) validate(expectedHash string) error {
	return r.validateStatus(expectedHash, "valid")
}

func (r *ValidationReceipt) validateStatus(expectedHash, expectedStatus string) error {
	if r == nil || r.Version != 1 || r.Status != expectedStatus || r.EngineBuildID != RGB11EngineBuildID ||
		r.ConsignmentHash != expectedHash || r.ContractID == "" || r.SchemaID == "" {
		return ErrValidationReceipt
	}
	if _, err := RGB11ContractIDHex(r.ContractID); err != nil {
		return ErrValidationReceipt
	}
	if r.ValidatedAt == 0 {
		r.ValidatedAt = time.Now().Unix()
	}
	var ticker string
	for _, allocation := range r.Allocations {
		base, _, _ := strings.Cut(allocation.AssetName.Ticker, "@")
		if allocation.OutPoint == "" || !IsCanonicalAssetName(allocation.AssetName) ||
			!ContractAssetKeyMatches(allocation.AssetName, r.ContractID, base) || allocation.Amount.Sign() < 0 ||
			(ticker != "" && allocation.AssetName.Ticker != ticker) ||
			allocation.OperationID == "" || allocation.AssignmentType > 0xffff ||
			len(allocation.SealDisclosure) == 0 ||
			(allocation.StateClass != "declarative" && allocation.StateClass != "fungible" && allocation.StateClass != "structured") {
			return fmt.Errorf("%w: invalid allocation", ErrValidationReceipt)
		}
		ticker = allocation.AssetName.Ticker
	}
	return nil
}

func (r *ValidationReceipt) Hash() (string, error) {
	if r == nil {
		return "", ErrValidationReceipt
	}
	canonical := *r
	canonical.ValidatedAt = 1
	var buf bytes.Buffer
	if err := encodeValidationReceipt(strict.NewEncoder(&buf), &canonical); err != nil {
		return "", err
	}
	hash := consensus.StrictValueHash(buf.Bytes())
	return hex.EncodeToString(hash[:]), nil
}
