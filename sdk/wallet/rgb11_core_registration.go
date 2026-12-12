package wallet

import (
	"bytes"
	"encoding/hex"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

func rgb11CoreRegistrationAuthority(owner common.Wallet) bool {
	return owner != nil && owner.GetPubKey() != nil &&
		hex.EncodeToString(owner.GetPubKey().SerializeCompressed()) == indexer.GetCoreNodePubKey()
}

// RegisterRGB11CoreContract retains the normal technical registry authority
// checks and authenticated readback, using the caller's captured identity.
func (p *Manager) RegisterRGB11CoreContract(owner common.Wallet, content []byte) (*rgb11wallet.RGB11Registration, error) {
	if p == nil || p.cfg == nil || p.cfg.IndexerL2 == nil {
		return nil, fmt.Errorf("RGB11 public registration service is unavailable")
	}
	public, err := rgb11wallet.PublicRGB11Contract(content)
	if err != nil || !bytes.Equal(public, content) {
		return nil, dkvsindexer.ErrInvalidRecord
	}
	value, registration, err := rgb11wallet.NewRGB11ContractValue(public)
	if err != nil {
		return nil, err
	}
	if !rgb11CoreRegistrationAuthority(owner) || !p.stpDeploymentOwnerCurrent(owner) {
		return nil, dkvsindexer.ErrPermissionDenied
	}
	encoded, err := rgb11wallet.EncodeRGB11RegistryValue(value)
	if err != nil {
		return nil, err
	}
	key, err := rgb11wallet.RGB11RegistryKey(registration.ContractID)
	if err != nil {
		return nil, err
	}
	indexerClient := p.GetIndexerClient_SatsNet()
	if indexerClient == nil {
		return nil, fmt.Errorf("SatoshiNet indexer is unavailable")
	}
	height := indexerClient.GetSyncHeight()
	if height < 0 {
		return nil, fmt.Errorf("SatoshiNet indexer height is unavailable")
	}
	record, err := NewDKVSSignedRecord(owner, key, encoded,
		dkvsindexer.RecordOptions{Seq: 1, IssueHeight: uint64(height)})
	if err != nil {
		return nil, err
	}
	registered, err := p.RegisterRGB11SignedContract(record)
	if err != nil {
		return nil, err
	}
	if !p.stpDeploymentOwnerCurrent(owner) {
		return nil, fmt.Errorf("CoreNode wallet identity changed during RGB11 registration")
	}
	return registered, nil
}

func (p *Manager) RegisterRGB11CoreName(owner common.Wallet, public []byte) (*rgb11wallet.RGB11Registration, string, error) {
	if p == nil || !rgb11CoreRegistrationAuthority(owner) || !p.stpDeploymentOwnerCurrent(owner) {
		return nil, "", dkvsindexer.ErrPermissionDenied
	}
	contract, err := consignment.DecodeFile(public)
	if err != nil || !contract.GenesisValid {
		return nil, "", dkvsindexer.ErrInvalidRecord
	}
	genesis, _ := contract.Value.Field("genesis")
	network, ok := genesis.Field("chainNet")
	if !ok || nativeproof.CheckBitcoinChainNet(network, GetChainParam().GenesisHash.String()) != nil {
		return nil, "", fmt.Errorf("RGB11 genesis is on a different Bitcoin network")
	}
	registration, err := p.RegisterRGB11CoreContract(owner, public)
	if err != nil {
		return nil, "", err
	}
	if registration.AssetType != indexer.ASSET_TYPE_FT {
		return nil, "", ErrRGB11PublicIdentityMismatch
	}
	ticker, err := dkvsindexer.RGB11NameTicker(registration.BaseTicker, registration.ContractID)
	if err != nil {
		return nil, "", err
	}
	height := p.GetIndexerClient_SatsNet().GetSyncHeight()
	if height < 0 || !p.stpDeploymentOwnerCurrent(owner) {
		return nil, "", ErrRGB11PublicDataUnavailable
	}
	if err := p.CommitRGB11Name(owner, ticker, registration.ContractID, uint64(height)); err != nil {
		return nil, "", err
	}
	name := indexer.AssetName{Protocol: rgb11wallet.Protocol, Type: indexer.ASSET_TYPE_FT, Ticker: ticker}
	return registration, name.String(), nil
}
