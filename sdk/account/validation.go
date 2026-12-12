package account

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	bip39 "github.com/tyler-smith/go-bip39"
)

func validHex(value string, size int) bool {
	if len(value) != size {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && value == strings.ToLower(value)
}

func ValidateLocator(locator Locator) error {
	if locator.Version != Version || !validHex(locator.AccountID, 64) {
		return ErrInvalidAccountID
	}
	if !validHex(locator.PackageID, 32) {
		return ErrInvalidPackageID
	}
	if locator.RecoveryMode != RecoveryMode2Of2 && locator.RecoveryMode != RecoveryMode2Of3 {
		return ErrInvalidRecoveryPackage
	}
	return nil
}

func normalizeSpace(value string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
}

func NormalizeBackup(value Backup) (Backup, error) {
	return normalizeBackup(value, true)
}

// normalizeWalletMaterial implements precisely the canonical backup encoding
// of a credential. Callers of the size-only path must have authenticated it.
func normalizeWalletMaterial(typ WalletType, secret []byte) ([]byte, error) {
	switch typ {
	case WalletMnemonic:
		mnemonic := normalizeSpace(string(secret))
		if !bip39.IsMnemonicValid(mnemonic) {
			return nil, ErrInvalidBackup
		}
		return []byte(mnemonic), nil
	case WalletPrivateKey:
		if ValidatePrivateKey(secret) != nil {
			return nil, ErrInvalidBackup
		}
		return append([]byte(nil), secret...), nil
	default:
		return nil, ErrInvalidBackup
	}
}

// ManagedMaterialSize returns the exact canonical encoded material size
// without retaining credential bytes. Authentication belongs to the caller.
func ManagedMaterialSize(typ WalletType, secret []byte) (int, error) {
	normalized, err := normalizeWalletMaterial(typ, secret)
	defer zero(normalized)
	return len(normalized), err
}

func normalizeBackup(value Backup, verifyMaterial bool) (Backup, error) {
	if value.Version != BackupVersion || len(value.Wallets) == 0 {
		return Backup{}, ErrInvalidBackup
	}
	out := Backup{Version: BackupVersion, Wallets: make([]WalletBackup, len(value.Wallets))}
	walletNames := map[string]struct{}{}
	for walletIndex, wallet := range value.Wallets {
		name := normalizeSpace(wallet.Name)
		var secret []byte
		if verifyMaterial {
			var err error
			secret, err = normalizeWalletMaterial(wallet.Type, wallet.Secret)
			if err != nil {
				return Backup{}, err
			}
		}
		switch wallet.Type {
		case WalletMnemonic:
		case WalletPrivateKey:
			if wallet.AccountCount != 1 || len(wallet.SubAccounts) != 1 || wallet.SubAccounts[0].Index != 0 || len(wallet.SPEnabled) != 0 {
				zero(secret)
				return Backup{}, ErrInvalidBackup
			}
		default:
			return Backup{}, ErrInvalidBackup
		}
		if name == "" || wallet.AccountCount == 0 || int(wallet.AccountCount) != len(wallet.SubAccounts) {
			return Backup{}, ErrInvalidBackup
		}
		if _, ok := walletNames[name]; ok {
			return Backup{}, fmt.Errorf("%w: duplicate wallet name", ErrInvalidBackup)
		}
		walletNames[name] = struct{}{}
		subAccounts := append([]SubAccount(nil), wallet.SubAccounts...)
		seenIndex := map[uint32]struct{}{}
		seenDID := map[string]struct{}{}
		for i := range subAccounts {
			subAccounts[i].Name = normalizeSpace(subAccounts[i].Name)
			if subAccounts[i].Name == "" {
				subAccounts[i].Name = fmt.Sprintf("Account %d", subAccounts[i].Index+1)
			}
			subAccounts[i].DID = normalizeSpace(subAccounts[i].DID)
			if subAccounts[i].Index >= wallet.AccountCount {
				return Backup{}, ErrInvalidBackup
			}
			if _, ok := seenIndex[subAccounts[i].Index]; ok {
				return Backup{}, ErrInvalidBackup
			}
			if subAccounts[i].DID != "" {
				if _, ok := seenDID[subAccounts[i].DID]; ok {
					return Backup{}, ErrInvalidBackup
				}
				seenDID[subAccounts[i].DID] = struct{}{}
			}
			seenIndex[subAccounts[i].Index] = struct{}{}
		}
		for i := uint32(0); i < wallet.AccountCount; i++ {
			if _, ok := seenIndex[i]; !ok {
				return Backup{}, ErrInvalidBackup
			}
		}
		spEnabled := append([]uint32(nil), wallet.SPEnabled...)
		sort.Slice(spEnabled, func(i, j int) bool { return spEnabled[i] < spEnabled[j] })
		for i, index := range spEnabled {
			if index >= wallet.AccountCount || (i > 0 && spEnabled[i-1] == index) {
				return Backup{}, fmt.Errorf("%w: invalid SP subaccount", ErrInvalidBackup)
			}
		}
		out.Wallets[walletIndex] = WalletBackup{Name: name, Type: wallet.Type, Secret: secret, AccountCount: wallet.AccountCount, SubAccounts: subAccounts, SPEnabled: spEnabled}
	}
	return out, nil
}

// RootBootstrapBackup keeps only the first wallet material needed to decrypt
// and locate account/state on a new device. The managed state is authoritative
// for the complete wallet and subaccount inventory.
func RootBootstrapBackup(value Backup) (Backup, error) {
	normalized, err := NormalizeBackup(value)
	if err != nil {
		return Backup{}, err
	}
	root := normalized.Wallets[0]
	if root.Type != WalletMnemonic {
		return Backup{}, ErrInvalidBackup
	}
	for index := 1; index < len(normalized.Wallets); index++ {
		zero(normalized.Wallets[index].Secret)
	}
	var rootAccount SubAccount
	for _, subAccount := range root.SubAccounts {
		if subAccount.Index == 0 {
			rootAccount = subAccount
			break
		}
	}
	root.AccountCount = 1
	root.SubAccounts = []SubAccount{rootAccount}
	root.SPEnabled = nil
	for _, index := range normalized.Wallets[0].SPEnabled {
		if index == 0 {
			root.SPEnabled = []uint32{0}
			break
		}
	}
	return Backup{Version: BackupVersion, Wallets: []WalletBackup{root}}, nil
}

func validateEncryptedBlob(value EncryptedBlob) error {
	if value.Algorithm != "aes-256-gcm" || value.Nonce == "" || value.Ciphertext == "" {
		return ErrInvalidRecoveryPackage
	}
	return nil
}

func validateEnvelope(value Envelope) error {
	if value.Version != Version {
		return ErrInvalidRecoveryPackage
	}
	if err := ValidateLocator(value.Locator); err != nil {
		return err
	}
	return validateEncryptedBlob(value.EncryptedBackup)
}

func validateManifest(value Manifest, locator Locator) error {
	if value.Version != Version || value.Locator != locator || value.Threshold != 2 || !validHex(value.EnvelopeHash, 64) {
		return ErrInvalidRecoveryPackage
	}
	expected := uint8(2)
	if locator.RecoveryMode == RecoveryMode2Of3 {
		expected = 3
	}
	if value.Total != expected {
		return ErrInvalidRecoveryPackage
	}
	return nil
}

func canonicalHash(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func HashEnvelope(value Envelope) (string, error) {
	if err := validateEnvelope(value); err != nil {
		return "", err
	}
	return canonicalHash(value)
}

func HashGuardianCapsule(value GuardianShareCapsule) (string, error) {
	if err := validateGuardianCapsule(value); err != nil {
		return "", err
	}
	return canonicalHash(value)
}

func SummarizeBackup(locator Locator, backup Backup) RecoverySummary {
	summary := RecoverySummary{AccountID: locator.AccountID, PackageID: locator.PackageID, RecoveryMode: locator.RecoveryMode, Wallets: make([]WalletSummary, len(backup.Wallets))}
	for i, wallet := range backup.Wallets {
		dids := make([]string, len(wallet.SubAccounts))
		for j, subAccount := range wallet.SubAccounts {
			dids[j] = subAccount.DID
		}
		summary.Wallets[i] = WalletSummary{Type: wallet.Type, Name: wallet.Name, AccountCount: wallet.AccountCount, DIDs: dids}
	}
	return summary
}
