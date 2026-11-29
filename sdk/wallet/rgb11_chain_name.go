package wallet

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consensus"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// rgb11VerifiedChainAsset is a verified, activated name binding for the
// configured network, not a locally derived display name.
type rgb11VerifiedChainAsset struct {
	name       swire.AssetName
	contractID string
}

// RGB11ChainAsset verifies the registered name, or registers it using the
// independently validated local genesis. The name is never itself a ContractID.
func (p *Manager) RGB11ChainAsset(asset *swire.AssetName, register bool) (*swire.AssetName, error) {
	binding, err := p.resolveRGB11ChainAsset(asset, register)
	if err != nil {
		return nil, err
	}
	return &binding.name, nil
}

func (p *Manager) resolveRGB11ChainAsset(asset *swire.AssetName, register bool) (*rgb11VerifiedChainAsset, error) {
	if asset == nil || asset.Protocol != rgb11wallet.Protocol || asset.Type != indexer.ASSET_TYPE_FT {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	if _, err := dkvs.RGB11NameKey(asset.Ticker); err != nil {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	var expected string
	if info, err := p.localRGB11TickerInfo(asset); err == nil {
		expected = info.ContractID
	} else if !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, err
	}
	binding, err := p.verifyRGB11ChainAssetBinding(asset.Ticker, expected)
	if err == nil || !register || !errors.Is(err, dkvs.ErrRecordNotFound) {
		return binding, err
	}
	id, err := consensus.IDFromHex(expected)
	if err != nil {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	contract, err := p.ExportPublicRGB11Contract(consensus.ContractID(id).String())
	if err != nil {
		return nil, err
	}
	public, err := base64.StdEncoding.Strict().DecodeString(contract.ContractConsignmentBase64)
	if err != nil {
		return nil, err
	}
	_, registration, err := rgb11wallet.NewRGB11ContractValue(public)
	if err != nil || registration.ContractID != expected || registration.AssetType != asset.Type {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	ticker, err := dkvs.RGB11NameTicker(registration.BaseTicker, registration.ContractID)
	if err != nil || ticker != asset.Ticker {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	p.mutex.RLock()
	node := p.getAccountServiceNode()
	p.mutex.RUnlock()
	if node == nil {
		return nil, ErrRGB11PublicDataUnavailable
	}
	registrar, ok := node.RPCClient().(interface{ RegisterRGB11Name([]byte) error })
	if !ok {
		return nil, ErrRGB11PublicDataUnavailable
	}
	submitErr := registrar.RegisterRGB11Name(public)
	binding, err = p.verifyRGB11ChainAssetBinding(ticker, registration.ContractID)
	if err != nil {
		return nil, errors.Join(submitErr, err)
	}
	return binding, nil
}

func (p *Manager) checkRGB11ImportName(ctx context.Context, info *indexer.TickerInfo) error {
	binding, err := p.db.Read(rgb11TickerBindingKey(info.AssetName))
	if err == nil {
		if string(binding) != info.ContractID {
			return dkvs.ErrWriteConflict
		}
		return nil // A repeat import of the exact same locally known contract.
	}
	if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, dkvsUnmanagedReadTimeout)
	defer cancel()
	record, id, err := p.readRGB11RegistryName(ctx, info.AssetName.Ticker)
	if errors.Is(err, dkvs.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if id != info.ContractID {
		return dkvs.ErrWriteConflict
	}
	// Cache only the activated name for local wallet display.
	if record.Seq == dkvs.RGB11NameProofSeq {
		return p.saveRGB11Name(record)
	}
	return nil
}

// ErrRGB11TickerAlreadyExists is specific to issuing a new contract.
// Looking up or importing an existing asset still uses its full short name.
var ErrRGB11TickerAlreadyExists = errors.New("RGB11 ticker already exists")

func (p *Manager) checkRGB11LocalIssueTicker(base string) error {
	prefix := rgb11TickerBindingKey(indexer.AssetName{Protocol: rgb11wallet.Protocol, Ticker: base + "@"})
	return p.db.BatchRead(prefix, false, func(_, _ []byte) error {
		return fmt.Errorf("%w: %s is already in the local wallet", ErrRGB11TickerAlreadyExists, base)
	})
}

func (p *Manager) checkRGB11RegisteredIssueTicker(ctx context.Context, info *indexer.TickerInfo) error {
	key, err := dkvs.RGB11NameKey(info.AssetName.Ticker)
	if err != nil {
		return err
	}
	prefix := key[:strings.LastIndexByte(key, '/')]
	client, err := p.accountDKVSClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, dkvsUnmanagedReadTimeout)
	defer cancel()
	result, err := client.ReadPrefixContext(ctx, prefix)
	if err != nil {
		return err
	}
	for _, record := range result.Records {
		if record.Seq != dkvs.RGB11NameProofSeq {
			continue // A claim alone is not a registered chain asset.
		}
		name, ok := dkvs.RGB11NameFromKey(record.Key)
		if !ok {
			return dkvs.ErrInvalidRecord
		}
		if _, err := dkvs.VerifyRGB11Name(record, name); err != nil {
			return err
		}
		base, _, _ := strings.Cut(name, "@")
		return fmt.Errorf("%w: %s is already registered on SatoshiNet", ErrRGB11TickerAlreadyExists, base)
	}
	return nil
}

func (p *Manager) verifyRGB11ChainAsset(ticker, expectedID string) (*swire.AssetName, error) {
	binding, err := p.verifyRGB11ChainAssetBinding(ticker, expectedID)
	if err != nil {
		return nil, err
	}
	return &binding.name, nil
}

func (p *Manager) verifyRGB11ChainAssetBinding(ticker, expectedID string) (*rgb11VerifiedChainAsset, error) {
	_, id, err := p.readRGB11Name(ticker)
	if err != nil {
		return nil, err
	}
	if expectedID != "" && id != expectedID {
		return nil, dkvs.ErrWriteConflict
	}
	return &rgb11VerifiedChainAsset{
		name:       swire.AssetName{Protocol: rgb11wallet.Protocol, Type: indexer.ASSET_TYPE_FT, Ticker: ticker},
		contractID: id,
	}, nil
}

// The signed record is the single reverse lookup for wallet operations. Chain
// admission and Anchor construction still read the authoritative registry.
func rgb11NameDBPrefix() string {
	return dbNetworkKeyPrefix(_env, _chain) + "rgb11-name/"
}

func rgb11NameDBKey(key string) []byte {
	return []byte(rgb11NameDBPrefix() + strings.TrimPrefix(key, "/"))
}

func (p *Manager) saveRGB11Name(record *swire.DKVSRecord) error {
	key := rgb11NameDBKey(record.Key)
	raw, err := swire.SerializeDKVSRecord(record)
	if err != nil {
		return err
	}
	old, err := p.db.Read(key)
	if err == nil && bytes.Equal(old, raw) {
		return nil
	}
	if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	return p.db.Write(key, raw)
}

func (p *Manager) loadRGB11Name(ticker string) (string, error) {
	_, id, err := p.loadRGB11NameRecord(ticker)
	return id, err
}

func (p *Manager) loadRGB11NameRecord(ticker string) (*swire.DKVSRecord, string, error) {
	key, err := dkvs.RGB11NameKey(ticker)
	if err != nil {
		return nil, "", err
	}
	if p.db == nil {
		return nil, "", indexer.ErrKeyNotFound
	}
	raw, err := p.db.Read(rgb11NameDBKey(key))
	if err != nil {
		return nil, "", err
	}
	record, err := swire.DeserializeDKVSRecord(raw)
	if err != nil {
		return nil, "", err
	}
	id, err := dkvs.VerifyRGB11Name(record, ticker)
	return record, id, err
}

// Wallet-native use does not need a registered SatoshiNet name, but requires
// a structurally canonical name. The scoped RGB engine resolves local identity.
func (p *Manager) rgb11WalletAsset(asset *swire.AssetName) (*swire.AssetName, error) {
	if asset == nil || !rgb11wallet.IsCanonicalAssetName(*asset) {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	return asset, nil
}

// RGB11ContractID resolves the authoritative SatoshiNet name binding.
// Local-only operations use the validated RGB contract from their wallet scope.
func (p *Manager) RGB11ContractID(asset *swire.AssetName) (string, error) {
	if asset == nil || asset.Type != indexer.ASSET_TYPE_FT {
		return "", ErrRGB11PublicIdentityMismatch
	}
	if _, err := p.rgb11WalletAsset(asset); err != nil {
		return "", err
	}
	_, id, err := p.readRGB11Name(asset.Ticker)
	return id, err
}

func (p *Manager) RGB11LocalAsset(asset *swire.AssetName) (*swire.AssetName, error) {
	if asset == nil || asset.Protocol != rgb11wallet.Protocol || asset.Type != indexer.ASSET_TYPE_FT ||
		!rgb11wallet.IsCanonicalAssetName(*asset) {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	// Existing ticker info is rebuilt from validated contract material on
	// a local miss. This lookup does not claim SatoshiNet registration.
	if _, err := p.localRGB11TickerInfo(asset); err == nil {
		copy := *asset
		return &copy, nil
	} else if !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, err
	}
	id, err := p.RGB11ContractID(asset)
	if err != nil {
		return nil, err
	}
	return p.rgb11LocalAssetForContractID(asset, id)
}

func (p *Manager) rgb11LocalAssetForContractID(asset *swire.AssetName, id string) (*swire.AssetName, error) {
	if info, err := p.localRGB11TickerInfo(asset); err == nil {
		if info.ContractID != id {
			return nil, dkvs.ErrWriteConflict
		}
	} else if !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, err
	}
	copy := *asset
	return &copy, nil
}

func (v *stpRGBEvidenceView) localFundingAsset(p *Manager, asset *swire.AssetName) (*swire.AssetName, error) {
	if v == nil {
		return p.RGB11LocalAsset(asset)
	}
	if asset != nil && v.facts != nil && v.facts.fundingName != nil && v.facts.fundingName.chain == *asset {
		copy := v.facts.fundingName.chain
		return &copy, nil
	}
	return nil, v.unavailable("registered funding asset", "")
}

func (v *stpRGBEvidenceView) namedFundingProof(p *Manager, name indexer.AssetName, contractID string, proof []byte) ([]byte, error) {
	id, err := rgb11wallet.RGB11ContractIDHex(contractID)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return p.rgb11NamedProof(name, id, proof)
	}
	if v.facts == nil || v.facts.fundingName == nil || v.facts.fundingName.chain != name {
		return nil, v.unavailable("registered funding proof", name.String())
	}
	fact := v.facts.fundingName
	if fact.contractID != id {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	return nativeproof.WithRGB11Name(proof, fact.record)
}

func (p *Manager) rgb11NamedProof(name indexer.AssetName, id string, proof []byte) ([]byte, error) {
	record, registered, err := p.readRGB11Name(name.Ticker)
	if err != nil {
		return nil, err
	}
	if registered != id {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	return nativeproof.WithRGB11Name(proof, record)
}

// A Bitcoin-funded entry needs genesis precision before it has a SatoshiNet UTXO.
func (p *Manager) fundingTicker(name *swire.AssetName) *indexer.TickerInfo {
	if name.Protocol != rgb11wallet.Protocol {
		return p.getTickerInfo(name)
	}
	local, err := p.RGB11LocalAsset(name)
	if err != nil {
		return nil
	}
	info := p.GetTickerInfo(local)
	if info == nil {
		return nil
	}
	copy := *info
	copy.AssetName = *name
	return &copy
}
