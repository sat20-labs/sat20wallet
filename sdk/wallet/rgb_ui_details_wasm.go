//go:build js && wasm

package wallet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"strconv"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/schemas"
	rgb "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// RGBTickerDetails projects the validated RGB ticker from the existing lookup.
// It does not resolve proof objects or look up the asset again.
func RGBTickerDetails(name *indexer.AssetName, info *indexer.TickerInfo) map[string]any {
	if name == nil || name.Protocol != rgb.Protocol || info == nil || info.AssetName != *name ||
		indexer.ValidateDecimalPrecision(info.Divisibility) != nil {
		return nil
	}
	var ext rgb.TickerExt
	if json.Unmarshal(info.Content, &ext) != nil || ext.ValidationStatus != "valid" ||
		ext.AssetName != *name || ext.CanonicalName != "" || ext.OriginalAssetID != ext.ContractID {
		return nil
	}
	id, err := rgb11TickerContractID(ext.ContractID)
	if err != nil || info.ContractID != hex.EncodeToString(id[:]) ||
		!rgb.ContractAssetKeyMatches(*name, ext.ContractID, ext.Ticker) {
		return nil
	}
	material, err := hex.DecodeString(ext.ContractHash)
	if err != nil || len(material) != sha256.Size {
		return nil
	}
	descriptor, err := schemas.ByID(ext.SchemaID)
	if err != nil {
		return nil
	}
	kind := indexer.ASSET_TYPE_FT
	if !descriptor.Fungible {
		kind = indexer.ASSET_TYPE_NFT
	}
	if name.Type != kind {
		return nil
	}

	details := map[string]any{
		"asset_name": name.String(), "contract_id": id.String(),
		"ticker": ext.Ticker, "schema": string(descriptor.Kind), "precision": info.Divisibility,
	}
	if descriptor.Kind == schemas.UDA {
		// The verified UDA genesis assigns one unique item without scalar supply globals.
		details["issued_supply"], details["max_supply"] = "1", "1"
	} else {
		if supply := rgbSupplyDecimal(info.TotalMinted, info.Divisibility); supply != "" {
			details["issued_supply"] = supply
		}
		if supply := rgbSupplyDecimal(info.MaxSupply, info.Divisibility); supply != "" {
			details["max_supply"] = supply
		}
	}
	if info.Description != "" {
		details["description"] = info.Description
	}
	if ext.NamingStatus == "local-address" && ext.GenesisAddress != "" {
		if outpoint, err := wire.NewOutPointFromString(ext.GenesisOutpoint); err == nil && outpoint.String() == ext.GenesisOutpoint {
			details["genesis_outpoint"], details["genesis_txid"] = outpoint.String(), outpoint.Hash.String()
		}
	}
	return details
}

func rgbSupplyDecimal(raw string, precision int) string {
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return ""
	}
	amount := indexer.Decimal{Precision: precision, Value: new(big.Int).SetUint64(value)}
	return amount.String()
}
