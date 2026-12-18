package rgb11wallet

import (
	"bytes"
	"crypto/sha256"
	"io"
	"strings"

	"github.com/andybalholm/brotli"
	strict "github.com/sat20-labs/rgb11/strict_encoding"
)

const (
	rgb11RecoveryMagic        = "R11K"
	rgb11RecoveryCodecVersion = uint8(2)
	rgb11RecoveryBrotli       = byte(2)
	rgb11RecoveryMaxRawSize   = 4 * 1024 * 1024
	rgb11RecoveryMaxRecords   = 16 * 1024
	rgb11RecoveryMaxFieldSize = 1024 * 1024
)

type pendingWitnessRef struct {
	target uint16
	source uint16
}

type recoveryWitness struct {
	index uint16
	tx    []byte
	psbt  []byte
}

type recoveryWitnessKey struct {
	tx   [sha256.Size]byte
	psbt [sha256.Size]byte
	txid string
}

// Only exact matches share the first pending record in key order. Each row
// retains its own transfer state, objects, seals, and reservation identity.
func compactRecoveryPending(records []SnapshotRecord) ([]SnapshotRecord, []pendingWitnessRef, error) {
	seen := make(map[recoveryWitnessKey]recoveryWitness)
	compact := append([]SnapshotRecord(nil), records...)
	var refs []pendingWitnessRef
	for i, record := range records {
		if !strings.HasPrefix(record.Key, "pending-") {
			continue
		}
		var pending PendingTransfer
		if err := decode(record.Value, &pending); err != nil {
			return nil, nil, err
		}
		// A reference and the optional count take at most six bytes.
		if len(pending.SignedTx) == 0 || len(pending.SignedPSBT) == 0 ||
			len(pending.SignedTx)+len(pending.SignedPSBT) <= 6 {
			continue
		}
		key := recoveryWitnessKey{
			tx: sha256.Sum256(pending.SignedTx), psbt: sha256.Sum256(pending.SignedPSBT),
			txid: pending.State.WitnessTxID,
		}
		first, exists := seen[key]
		if !exists {
			seen[key] = recoveryWitness{index: uint16(i), tx: pending.SignedTx, psbt: pending.SignedPSBT}
			continue
		}
		if !bytes.Equal(first.tx, pending.SignedTx) || !bytes.Equal(first.psbt, pending.SignedPSBT) {
			continue
		}
		pending.SignedTx, pending.SignedPSBT = nil, nil
		var err error
		compact[i].Value, err = encode(&pending)
		if err != nil {
			return nil, nil, err
		}
		refs = append(refs, pendingWitnessRef{target: uint16(i), source: first.index})
	}
	return compact, refs, nil
}

func encodeWitnessRefs(encoder *strict.Encoder, refs []pendingWitnessRef) error {
	if len(refs) == 0 {
		return nil
	}
	if err := encoder.Length(uint64(len(refs)), rgb11RecoveryMaxRecords); err != nil {
		return err
	}
	for _, ref := range refs {
		if err := encoder.U16(ref.target); err != nil {
			return err
		}
		if err := encoder.U16(ref.source); err != nil {
			return err
		}
	}
	return nil
}

func restoreRecoveryPending(decoder *strict.Decoder, records []SnapshotRecord, budget int) error {
	count, err := decoder.Length(rgb11RecoveryMaxRecords)
	if err != nil || count == 0 || count >= uint64(len(records)) {
		return ErrRGB11Inconsistent
	}
	var previous uint16
	shared := make(map[uint16]bool, count)
	for i := uint64(0); i < count; i++ {
		target, targetErr := decoder.U16()
		source, sourceErr := decoder.U16()
		if targetErr != nil || sourceErr != nil || int(target) >= len(records) || source >= target ||
			target <= previous || shared[source] || !strings.HasPrefix(records[target].Key, "pending-") ||
			!strings.HasPrefix(records[source].Key, "pending-") {
			return ErrRGB11Inconsistent
		}
		var from, pending PendingTransfer
		if decode(records[source].Value, &from) != nil || decode(records[target].Value, &pending) != nil ||
			from.State.WitnessTxID != pending.State.WitnessTxID ||
			len(from.SignedTx) == 0 || len(from.SignedPSBT) == 0 ||
			len(pending.SignedTx) != 0 || len(pending.SignedPSBT) != 0 {
			return ErrRGB11Inconsistent
		}
		added := len(from.SignedTx) + len(from.SignedPSBT)
		if added > budget || added+len(records[target].Value) > rgb11RecoveryMaxFieldSize {
			return ErrRGB11Inconsistent
		}
		budget -= added
		pending.SignedTx, pending.SignedPSBT = from.SignedTx, from.SignedPSBT
		records[target].Value, err = encode(&pending)
		if err != nil {
			return err
		}
		shared[target], previous = true, target
	}
	return nil
}

func encodeRecoveryRecords(encoder *strict.Encoder, records []SnapshotRecord) error {
	if len(records) > rgb11RecoveryMaxRecords {
		return ErrRGB11Inconsistent
	}
	if err := encoder.Length(uint64(len(records)), rgb11RecoveryMaxRecords); err != nil {
		return err
	}
	for _, record := range records {
		if err := encoder.String(record.Key, 1, 64*1024); err != nil {
			return err
		}
		if err := encoder.Bytes(record.Value, 1, rgb11RecoveryMaxFieldSize); err != nil {
			return err
		}
	}
	return nil
}

func decodeRecoveryRecords(decoder *strict.Decoder) ([]SnapshotRecord, error) {
	count, err := decoder.Length(rgb11RecoveryMaxRecords)
	if err != nil {
		return nil, err
	}
	records := make([]SnapshotRecord, 0, count)
	for index := uint64(0); index < count; index++ {
		key, err := decoder.String(1, 64*1024)
		if err != nil {
			return nil, err
		}
		value, err := decoder.Bytes(1, rgb11RecoveryMaxFieldSize)
		if err != nil {
			return nil, err
		}
		records = append(records, SnapshotRecord{Key: key, Value: value})
	}
	return records, nil
}

func encodeRecoveryRaw(value *RecoveryPackage) ([]byte, error) {
	packageValue, err := normalizeRecoveryPackage(value)
	if err != nil {
		return nil, err
	}
	if err := ValidateRecoveryPackage(packageValue); err != nil {
		return nil, err
	}
	// Keep the original expanded byte limit. References save backup space
	// without letting a small input allocate an unbounded logical snapshot.
	size := 20 + len(packageValue.WalletID) + len(packageValue.EngineBuildID)
	for _, records := range [2][]SnapshotRecord{packageValue.ProjectionRecords, packageValue.EngineRecords} {
		if len(records) > rgb11RecoveryMaxRecords {
			return nil, ErrRGB11Inconsistent
		}
		for _, record := range records {
			if len(record.Key) > 64*1024 || len(record.Value) > rgb11RecoveryMaxFieldSize {
				return nil, ErrRGB11Inconsistent
			}
			size += 6 + len(record.Key) + len(record.Value)
			if size > rgb11RecoveryMaxRawSize {
				return nil, ErrRGB11Inconsistent
			}
		}
	}
	projection, refs, err := compactRecoveryPending(packageValue.ProjectionRecords)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	encoder := strict.NewEncoder(&buf)
	for _, write := range []func() error{
		func() error { return encoder.Raw([]byte(rgb11RecoveryMagic)) },
		func() error { return encoder.U8(rgb11RecoveryCodecVersion) },
		func() error { return encoder.U32(packageValue.Version) },
		func() error { return encoder.String(packageValue.WalletID, 1, 128) },
		func() error { return encoder.U32(packageValue.AccountIndex) },
		func() error { return encoder.String(packageValue.EngineBuildID, 1, 1024) },
		func() error { return encodeRecoveryRecords(encoder, projection) },
		func() error { return encodeRecoveryRecords(encoder, packageValue.EngineRecords) },
		func() error { return encodeWitnessRefs(encoder, refs) },
	} {
		if err := write(); err != nil {
			return nil, err
		}
	}
	if buf.Len() == 0 || buf.Len() > rgb11RecoveryMaxRawSize {
		return nil, ErrRGB11Inconsistent
	}
	return buf.Bytes(), nil
}

func decodeRecoveryRaw(raw []byte) (*RecoveryPackage, error) {
	if len(raw) == 0 || len(raw) > rgb11RecoveryMaxRawSize {
		return nil, ErrRGB11Inconsistent
	}
	reader := bytes.NewReader(raw)
	decoder := strict.NewDecoder(reader)
	magic, err := decoder.Raw(uint64(len(rgb11RecoveryMagic)))
	if err != nil || string(magic) != rgb11RecoveryMagic {
		return nil, ErrRGB11Inconsistent
	}
	codecVersion, err := decoder.U8()
	if err != nil || codecVersion != rgb11RecoveryCodecVersion {
		return nil, ErrRGB11Inconsistent
	}
	version, err := decoder.U32()
	if err != nil || version != RecoveryPackageVersion {
		return nil, ErrRGB11Inconsistent
	}
	walletID, err := decoder.String(1, 128)
	if err != nil {
		return nil, err
	}
	accountIndex, err := decoder.U32()
	if err != nil {
		return nil, err
	}
	buildID, err := decoder.String(1, 1024)
	if err != nil {
		return nil, err
	}
	projection, err := decodeRecoveryRecords(decoder)
	if err != nil {
		return nil, err
	}
	engine, err := decodeRecoveryRecords(decoder)
	if err != nil {
		return nil, err
	}
	if tail := reader.Len(); tail != 0 {
		budget := rgb11RecoveryMaxRawSize - (len(raw) - tail)
		if err := restoreRecoveryPending(decoder, projection, budget); err != nil || reader.Len() != 0 {
			return nil, ErrRGB11Inconsistent
		}
	}
	packageValue := &RecoveryPackage{
		Version: version, WalletID: walletID, AccountIndex: accountIndex,
		EngineBuildID: buildID, ProjectionRecords: projection, EngineRecords: engine,
	}
	if err := ValidateRecoveryPackage(packageValue); err != nil {
		return nil, err
	}
	return normalizeRecoveryPackage(packageValue)
}

func compressRecovery(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(rgb11RecoveryMagic)
	buf.WriteByte(rgb11RecoveryBrotli)
	writer := brotli.NewWriterLevel(&buf, 6)
	if _, err := writer.Write(raw); err != nil {
		_ = writer.Close()
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decompressRecovery(value []byte) ([]byte, error) {
	if len(value) <= len(rgb11RecoveryMagic)+1 ||
		string(value[:len(rgb11RecoveryMagic)]) != rgb11RecoveryMagic {
		return nil, ErrRGB11Inconsistent
	}
	if value[len(rgb11RecoveryMagic)] != rgb11RecoveryBrotli {
		return nil, ErrRGB11Inconsistent
	}
	reader := brotli.NewReader(bytes.NewReader(value[len(rgb11RecoveryMagic)+1:]))
	raw, err := io.ReadAll(io.LimitReader(reader, rgb11RecoveryMaxRawSize+1))
	if err != nil || len(raw) == 0 || len(raw) > rgb11RecoveryMaxRawSize {
		return nil, ErrRGB11Inconsistent
	}
	return raw, nil
}

func EncodeRecoveryPackage(value *RecoveryPackage) ([]byte, error) {
	encoded, _, err := EncodeRecoveryPackageWithSize(value)
	return encoded, err
}

// EncodeRecoveryPackageWithSize returns the canonical compressed package and
// the size of its validated uncompressed representation. The raw size is useful
// for account-capacity preflight because this codec has an independent raw-size
// limit before the outer managed-data compression is applied.
func EncodeRecoveryPackageWithSize(value *RecoveryPackage) ([]byte, int, error) {
	raw, err := encodeRecoveryRaw(value)
	if err != nil {
		return nil, 0, err
	}
	encoded, err := compressRecovery(raw)
	if err != nil {
		return nil, 0, err
	}
	return encoded, len(raw), nil
}

func DecodeRecoveryPackage(value []byte) (*RecoveryPackage, error) {
	raw, err := decompressRecovery(value)
	if err != nil {
		return nil, err
	}
	packageValue, err := decodeRecoveryRaw(raw)
	if err != nil {
		return nil, err
	}
	canonicalRaw, err := encodeRecoveryRaw(packageValue)
	if err != nil || !bytes.Equal(canonicalRaw, raw) {
		return nil, ErrRGB11Inconsistent
	}
	canonical, err := compressRecovery(canonicalRaw)
	if err != nil || !bytes.Equal(canonical, value) {
		return nil, ErrRGB11Inconsistent
	}
	return packageValue, nil
}
