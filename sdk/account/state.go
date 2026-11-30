package account

import (
	"bytes"
	"compress/flate"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"strings"
)

const (
	ManagedStateVersion   = uint32(2)
	MaxManagedStateItems  = 1024
	MaxManagedStateString = 4096
)

var (
	managedStatePlainMagic    = []byte{'A', 'M', 'S', '2'}
	managedStateEnvelopeMagic = []byte{'A', 'M', 'E', '1'}
)

type ManagedWallet struct {
	Fingerprint  string
	Deleted      bool
	Name         string
	Type         WalletType
	Secret       []byte
	AccountCount uint32
	SubAccounts  []SubAccount
	SPEnabled    []uint32
}

type ManagedState struct {
	Version         uint32
	RootFingerprint string
	Wallets         []ManagedWallet
}

func writeStateUvarint(buf *bytes.Buffer, value uint64) {
	var encoded [binary.MaxVarintLen64]byte
	size := binary.PutUvarint(encoded[:], value)
	buf.Write(encoded[:size])
}

func writeStateString(buf *bytes.Buffer, value string) error {
	if len(value) > MaxManagedStateString {
		return ErrInvalidBackup
	}
	writeStateUvarint(buf, uint64(len(value)))
	buf.WriteString(value)
	return nil
}

func writeStateBytes(buf *bytes.Buffer, value []byte) error {
	if len(value) > MaxManagedStateString {
		return ErrInvalidBackup
	}
	writeStateUvarint(buf, uint64(len(value)))
	buf.Write(value)
	return nil
}

func readStateBytes(reader *bytes.Reader) ([]byte, error) {
	size, err := readStateUvarint(reader)
	if err != nil || size > MaxManagedStateString || size > uint64(reader.Len()) {
		return nil, ErrRecoveryFailed
	}
	value := make([]byte, int(size))
	if _, err := io.ReadFull(reader, value); err != nil {
		return nil, ErrRecoveryFailed
	}
	return value, nil
}

func readStateUvarint(reader *bytes.Reader) (uint64, error) {
	value, err := binary.ReadUvarint(reader)
	if err != nil {
		return 0, ErrRecoveryFailed
	}
	return value, nil
}

func readStateString(reader *bytes.Reader) (string, error) {
	size, err := readStateUvarint(reader)
	if err != nil || size > MaxManagedStateString || size > uint64(reader.Len()) {
		return "", ErrRecoveryFailed
	}
	value := make([]byte, int(size))
	if _, err := io.ReadFull(reader, value); err != nil {
		return "", ErrRecoveryFailed
	}
	return string(value), nil
}

func normalizedManagedState(value ManagedState) (ManagedState, error) {
	return normalizeManagedState(value, true)
}

func normalizeManagedState(value ManagedState, verifyMaterial bool) (ManagedState, error) {
	if value.Version != ManagedStateVersion {
		return ManagedState{}, ErrInvalidBackup
	}
	root, err := hex.DecodeString(strings.TrimSpace(value.RootFingerprint))
	if err != nil || len(root) != 32 {
		return ManagedState{}, ErrInvalidBackup
	}
	out := ManagedState{
		Version: ManagedStateVersion, RootFingerprint: hex.EncodeToString(root),

		Wallets: append([]ManagedWallet(nil), value.Wallets...),
	}
	if len(out.Wallets) == 0 || len(out.Wallets) > MaxManagedStateItems {
		return ManagedState{}, ErrInvalidBackup
	}
	sort.Slice(out.Wallets, func(i, j int) bool {
		if out.Wallets[i].Fingerprint == out.RootFingerprint {
			return true
		}
		if out.Wallets[j].Fingerprint == out.RootFingerprint {
			return false
		}
		return out.Wallets[i].Fingerprint < out.Wallets[j].Fingerprint
	})
	seen := make(map[string]struct{}, len(out.Wallets))
	names := make(map[string]struct{}, len(out.Wallets))
	rootPresent := false
	for index := range out.Wallets {
		item := &out.Wallets[index]
		item.Secret = append([]byte(nil), item.Secret...)
		fingerprint, err := hex.DecodeString(strings.TrimSpace(item.Fingerprint))
		if err != nil || len(fingerprint) != 32 {
			return ManagedState{}, ErrInvalidBackup
		}
		item.Fingerprint = hex.EncodeToString(fingerprint)
		if _, ok := seen[item.Fingerprint]; ok {
			return ManagedState{}, ErrInvalidBackup
		}
		seen[item.Fingerprint] = struct{}{}
		if item.Fingerprint == out.RootFingerprint && !item.Deleted && item.Type == WalletMnemonic {
			rootPresent = true
		}
		if item.Deleted {
			item.Name = ""
			zero(item.Secret)
			item.Secret = nil
			item.Type = WalletMnemonic
			item.AccountCount = 0
			item.SubAccounts = nil
			item.SPEnabled = nil
			continue
		}
		if item.AccountCount > MaxManagedStateItems {
			return ManagedState{}, ErrInvalidBackup
		}
		backup, err := normalizeBackup(Backup{Version: BackupVersion, Wallets: []WalletBackup{{
			Name: item.Name, Type: item.Type, Secret: item.Secret, AccountCount: item.AccountCount,
			SubAccounts: item.SubAccounts, SPEnabled: item.SPEnabled,
		}}}, verifyMaterial)
		if err != nil {
			return ManagedState{}, err
		}
		item.Name = backup.Wallets[0].Name
		if _, duplicate := names[item.Name]; duplicate {
			return ManagedState{}, fmt.Errorf("%w: duplicate wallet name", ErrInvalidBackup)
		}
		names[item.Name] = struct{}{}
		zero(item.Secret)
		item.Type = backup.Wallets[0].Type
		item.Secret = backup.Wallets[0].Secret
		item.AccountCount = backup.Wallets[0].AccountCount
		item.SubAccounts = backup.Wallets[0].SubAccounts
		item.SPEnabled = backup.Wallets[0].SPEnabled
		sort.Slice(item.SubAccounts, func(i, j int) bool {
			return item.SubAccounts[i].Index < item.SubAccounts[j].Index
		})
	}
	if !rootPresent {
		return ManagedState{}, ErrInvalidBackup
	}
	return out, nil
}

func BackupFromManagedState(value ManagedState) (Backup, error) {
	state, err := normalizedManagedState(value)
	if err != nil {
		return Backup{}, err
	}
	result := Backup{Version: BackupVersion, Wallets: make([]WalletBackup, 0, len(state.Wallets))}
	for _, item := range state.Wallets {
		if item.Deleted {
			continue
		}
		result.Wallets = append(result.Wallets, WalletBackup{
			Name: item.Name, Type: item.Type, Secret: item.Secret, AccountCount: item.AccountCount,
			SubAccounts: item.SubAccounts, SPEnabled: item.SPEnabled,
		})
	}
	return NormalizeBackup(result)
}

// marshalManagedState writes the ordinary plaintext. An already verified
// metadata-only caller supplies exact material sizes rather than secret bytes.
func marshalManagedState(state ManagedState, materialSizes map[string]int) ([]byte, int, error) {
	var raw bytes.Buffer
	var omitted int
	raw.Write(managedStatePlainMagic)
	writeStateUvarint(&raw, uint64(state.Version))
	root, _ := hex.DecodeString(state.RootFingerprint)
	raw.Write(root)
	writeStateUvarint(&raw, uint64(len(state.Wallets)))
	for _, wallet := range state.Wallets {
		fingerprint, _ := hex.DecodeString(wallet.Fingerprint)
		raw.Write(fingerprint)
		if wallet.Deleted {
			raw.WriteByte(1)
			continue
		}
		raw.WriteByte(0)
		if err := writeStateString(&raw, wallet.Name); err != nil {
			return nil, 0, err
		}
		raw.WriteByte(byte(wallet.Type))
		if materialSizes != nil {
			size := materialSizes[wallet.Fingerprint]
			if size < 1 || size > MaxManagedStateString {
				return nil, 0, ErrInvalidBackup
			}
			writeStateUvarint(&raw, uint64(size))
			omitted += size
		} else if err := writeStateBytes(&raw, wallet.Secret); err != nil {
			return nil, 0, err
		}
		writeStateUvarint(&raw, uint64(wallet.AccountCount))
		for _, sub := range wallet.SubAccounts {
			writeStateUvarint(&raw, uint64(sub.Index))
			if err := writeStateString(&raw, sub.Name); err != nil {
				return nil, 0, err
			}
			if err := writeStateString(&raw, sub.DID); err != nil {
				return nil, 0, err
			}
		}
		writeStateUvarint(&raw, uint64(len(wallet.SPEnabled)))
		for _, index := range wallet.SPEnabled {
			writeStateUvarint(&raw, uint64(index))
		}
	}
	size := raw.Len() + omitted
	if size > MaxRecoveryObjectSize {
		return nil, 0, fmt.Errorf("managed account state exceeds recovery plaintext limit")
	}
	return raw.Bytes(), size, nil
}

func encodeManagedState(value ManagedState) ([]byte, error) {
	state, err := normalizedManagedState(value)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, wallet := range state.Wallets {
			zero(wallet.Secret)
		}
	}()
	raw, _, err := marshalManagedState(state, nil)
	if err != nil {
		return nil, err
	}
	defer zero(raw)
	var compressed bytes.Buffer
	writer, err := flate.NewWriter(&compressed, flate.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := writer.Write(raw); err != nil {
		writer.Close()
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return compressed.Bytes(), nil
}

// ManagedStateMetadataFits validates the same catalog shape and plaintext
// limit as ValidateManagedState. materialSizes are the exact canonical sizes
// of credentials the caller has already decrypted and validated, not guesses
// from ciphertext length. If the envelope bound is inconclusive, the caller
// must use ValidateManagedState with actual credentials.
func ManagedStateMetadataFits(value ManagedState, materialSizes map[string]int) (bool, error) {
	if materialSizes == nil {
		return false, ErrInvalidBackup
	}
	state, err := normalizeManagedState(value, false)
	if err != nil {
		return false, err
	}
	_, size, err := marshalManagedState(state, materialSizes)
	if err != nil {
		return false, err
	}
	// Go's BestCompression uses one data block for this small one-shot input
	// (fewer than 2^14 tokens) and can fall back to a stored block. Two stored
	// block headers (data and final empty block) add at most 10 bytes.
	const flateOverhead = 10
	return size < 1<<14 && size+flateOverhead+len(managedStateEnvelopeMagic)+12+16 <= MaxRecoveryObjectSize, nil
}

// ValidateManagedState checks a candidate catalog with the recovery codec.
// The envelope adds its magic, a 12-byte GCM nonce and a 16-byte tag.
func ValidateManagedState(value ManagedState) error {
	encoded, err := encodeManagedState(value)
	if err != nil {
		return err
	}
	if len(encoded)+len(managedStateEnvelopeMagic)+12+16 > MaxRecoveryObjectSize {
		return fmt.Errorf("managed account state exceeds DKVS value limit")
	}
	return nil
}

// EncodeManagedState exposes the canonical wallet payload for SDK three-way
// comparison. The same codec remains inside the authenticated state envelope.
func EncodeManagedState(value ManagedState) ([]byte, error) {
	return encodeManagedState(value)
}

func DecodeManagedState(value []byte) (ManagedState, error) {
	return decodeManagedState(value)
}

func decodeManagedState(value []byte) (ManagedState, error) {
	reader := flate.NewReader(bytes.NewReader(value))
	raw, err := io.ReadAll(io.LimitReader(reader, MaxRecoveryObjectSize+1))
	closeErr := reader.Close()
	if err != nil || closeErr != nil || len(raw) > MaxRecoveryObjectSize {
		return ManagedState{}, ErrRecoveryFailed
	}
	stream := bytes.NewReader(raw)
	magic := make([]byte, len(managedStatePlainMagic))
	if _, err := io.ReadFull(stream, magic); err != nil || !bytes.Equal(magic, managedStatePlainMagic) {
		return ManagedState{}, ErrRecoveryFailed
	}
	version, err := readStateUvarint(stream)
	if err != nil || version != uint64(ManagedStateVersion) {
		return ManagedState{}, ErrRecoveryFailed
	}
	root := make([]byte, 32)
	if _, err := io.ReadFull(stream, root); err != nil {
		return ManagedState{}, ErrRecoveryFailed
	}
	count, err := readStateUvarint(stream)
	if err != nil || count == 0 || count > MaxManagedStateItems {
		return ManagedState{}, ErrRecoveryFailed
	}
	state := ManagedState{
		Version: ManagedStateVersion, RootFingerprint: hex.EncodeToString(root),
		Wallets: make([]ManagedWallet, 0, count),
	}
	for index := uint64(0); index < count; index++ {
		fingerprint := make([]byte, 32)
		if _, err := io.ReadFull(stream, fingerprint); err != nil {
			return ManagedState{}, ErrRecoveryFailed
		}
		flag, err := stream.ReadByte()
		if err != nil || flag > 1 {
			return ManagedState{}, ErrRecoveryFailed
		}
		item := ManagedWallet{
			Fingerprint: hex.EncodeToString(fingerprint), Deleted: flag == 1,
		}
		if !item.Deleted {
			item.Name, err = readStateString(stream)
			if err != nil {
				return ManagedState{}, err
			}
			kind, kindErr := stream.ReadByte()
			if kindErr != nil || kind > byte(WalletPrivateKey) {
				return ManagedState{}, ErrRecoveryFailed
			}
			item.Type = WalletType(kind)
			item.Secret, err = readStateBytes(stream)
			if err != nil {
				return ManagedState{}, err
			}
			accountCount, err := readStateUvarint(stream)
			if err != nil || accountCount == 0 || accountCount > MaxManagedStateItems {
				return ManagedState{}, ErrRecoveryFailed
			}
			item.AccountCount = uint32(accountCount)
			item.SubAccounts = make([]SubAccount, 0, accountCount)
			for accountIndex := uint64(0); accountIndex < accountCount; accountIndex++ {
				subIndex, err := readStateUvarint(stream)
				if err != nil || subIndex > uint64(^uint32(0)) {
					return ManagedState{}, ErrRecoveryFailed
				}
				name, err := readStateString(stream)
				if err != nil {
					return ManagedState{}, err
				}
				did, err := readStateString(stream)
				if err != nil {
					return ManagedState{}, err
				}
				item.SubAccounts = append(item.SubAccounts, SubAccount{Index: uint32(subIndex), Name: name, DID: did})
			}
			spCount, err := readStateUvarint(stream)
			if err != nil || spCount > accountCount {
				return ManagedState{}, ErrRecoveryFailed
			}
			for i := uint64(0); i < spCount; i++ {
				index, err := readStateUvarint(stream)
				if err != nil || index >= accountCount {
					return ManagedState{}, ErrRecoveryFailed
				}
				item.SPEnabled = append(item.SPEnabled, uint32(index))
			}
		}
		state.Wallets = append(state.Wallets, item)
	}
	if stream.Len() != 0 {
		return ManagedState{}, ErrRecoveryFailed
	}
	return normalizedManagedState(state)
}

func managedStateKey(secret []byte, accountID string) ([]byte, error) {
	accountIDBytes, err := hex.DecodeString(accountID)
	if err != nil || len(accountIDBytes) != 32 || len(secret) != accountSecretSize {
		return nil, ErrInvalidAccountID
	}
	return hkdfSHA256(secret, accountIDBytes, []byte("sat20-account-managed-state-v1"), 32), nil
}

func managedStateAAD(accountID string) []byte {
	return []byte("sat20-account-managed-state-aad-v1|" + accountID)
}

func SealManagedState(secret []byte, accountID string, state ManagedState, randomSource io.Reader) ([]byte, error) {
	plaintext, err := encodeManagedState(state)
	if err != nil {
		return nil, err
	}
	defer zero(plaintext)
	key, err := managedStateKey(secret, accountID)
	if err != nil {
		return nil, err
	}
	defer zero(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if randomSource == nil {
		randomSource = rand.Reader
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(randomSource, nonce); err != nil {
		return nil, err
	}
	ciphertext := gcm.Seal(nil, nonce, plaintext, managedStateAAD(accountID))
	result := make([]byte, 0, len(managedStateEnvelopeMagic)+len(nonce)+len(ciphertext))
	result = append(result, managedStateEnvelopeMagic...)
	result = append(result, nonce...)
	result = append(result, ciphertext...)
	if len(result) > MaxRecoveryObjectSize {
		return nil, fmt.Errorf("managed account state exceeds DKVS value limit")
	}
	return result, nil
}

func OpenManagedState(secret []byte, accountID string, value []byte) (ManagedState, error) {
	key, err := managedStateKey(secret, accountID)
	if err != nil {
		return ManagedState{}, err
	}
	defer zero(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return ManagedState{}, ErrRecoveryFailed
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(value) < len(managedStateEnvelopeMagic)+gcm.NonceSize()+gcm.Overhead() ||
		!bytes.Equal(value[:len(managedStateEnvelopeMagic)], managedStateEnvelopeMagic) {
		return ManagedState{}, ErrRecoveryFailed
	}
	offset := len(managedStateEnvelopeMagic)
	nonce := value[offset : offset+gcm.NonceSize()]
	ciphertext := value[offset+gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, managedStateAAD(accountID))
	if err != nil {
		return ManagedState{}, ErrRecoveryFailed
	}
	defer zero(plaintext)
	return decodeManagedState(plaintext)
}
