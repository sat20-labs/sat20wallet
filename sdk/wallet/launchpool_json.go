package wallet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Original external JSON only. The internal opaque material and its existing
// binary contract, Gob and issuance-record writers remain unchanged.
type launchPoolJSONAsset struct {
	RGBPrecision   int    `json:"rgbPrecision,omitempty"`
	RGBGenesisHash string `json:"rgbGenesisHash,omitempty"`
	RGBSourcePoint string `json:"rgbSourcePoint,omitempty"`
}

func (p *LaunchPoolContract) launchPoolWireAsset() (launchPoolJSONAsset, error) {
	if len(p.AssetDependencies) == 0 {
		return launchPoolJSONAsset{}, nil
	}
	if p.AssetName.Protocol != rgb11wallet.Protocol {
		return launchPoolJSONAsset{}, fmt.Errorf("launchpool asset has no original JSON fields")
	}
	identity, err := p.rgb11LaunchPoolIdentity()
	if err != nil {
		return launchPoolJSONAsset{}, err
	}
	return launchPoolJSONAsset{
		RGBPrecision: identity.precision, RGBGenesisHash: hex.EncodeToString(identity.genesisHash[:]),
		RGBSourcePoint: identity.source.String(),
	}, nil
}

func readLaunchPoolJSON(raw []byte, target any, pool *LaunchPoolContract) error {
	var outer struct {
		launchPoolJSONAsset
		Draft json.RawMessage `json:"assetDependencies"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return err
	}
	if len(outer.Draft) != 0 {
		return fmt.Errorf("opaque asset dependencies are not a LaunchPool JSON field")
	}
	pool.AssetDependencies = nil // absent input never inherits a previous identity
	if err := json.Unmarshal(raw, target); err != nil {
		return err
	}
	old := outer.launchPoolJSONAsset
	if old == (launchPoolJSONAsset{}) {
		return nil
	}
	hash, err := hex.DecodeString(old.RGBGenesisHash)
	if err != nil || len(hash) != sha256.Size || hex.EncodeToString(hash) != old.RGBGenesisHash ||
		old.RGBPrecision < 0 || old.RGBPrecision > MAX_ASSET_DIVISIBILITY {
		return fmt.Errorf("invalid fixed RGB launchpool identity")
	}
	point, err := wire.NewOutPointFromString(old.RGBSourcePoint)
	if err != nil || point.String() != old.RGBSourcePoint {
		return fmt.Errorf("invalid fixed RGB launchpool issuance source")
	}
	identity := rgb11LaunchPoolIdentity{precision: old.RGBPrecision, genesisHash: [32]byte(hash), source: *point}
	pool.AssetDependencies = map[string][]byte{rgb11wallet.Protocol: identity.encode()}
	return nil
}

func (p *LaunchPoolContractRunTime) MarshalJSON() ([]byte, error) {
	type plainRuntime LaunchPoolContractRunTime // not the durable Gob encoder
	if len(p.AssetDependencies) == 0 {
		return json.Marshal((*plainRuntime)(p))
	}
	asset, err := p.launchPoolWireAsset()
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		*plainRuntime
		Draft json.RawMessage `json:"assetDependencies,omitempty"`
		launchPoolJSONAsset
	}{plainRuntime: (*plainRuntime)(p), launchPoolJSONAsset: asset})
}

func (p *LaunchPoolContractRunTime) UnmarshalJSON(raw []byte) error {
	type plainRuntime LaunchPoolContractRunTime
	return readLaunchPoolJSON(raw, (*plainRuntime)(p), &p.LaunchPoolContract)
}
