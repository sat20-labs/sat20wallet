package wallet

import (
	"bytes"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type stpExpansionInventoryAdapter interface {
	expansionAssetName(*Manager, *indexer.AssetName) (*indexer.AssetName, error)
	expansionInventory([]byte) (map[string]indexer.AssetInfo, error)
}

func (p *Manager) expansionAssetName(name *indexer.AssetName) (*indexer.AssetName, error) {
	if adapter, ok := stpAssetProtocols.byName[name.Protocol].(stpExpansionInventoryAdapter); ok {
		return adapter.expansionAssetName(p, name)
	}
	return name, nil
}

// channel.Mutex is held only to copy selected protocol records. Non-private
// asset selection never decodes another protocol's channel inventory.
func (p *Manager) captureExpansionInventories(channel *Channel, requested *indexer.AssetName) (map[string][]byte, error) {
	captured := make(map[string][]byte)
	for protocol, raw := range channel.AssetFunding {
		if requested != nil && requested.Protocol != protocol {
			continue
		}
		if _, ok := stpAssetProtocols.byName[protocol].(stpExpansionInventoryAdapter); ok && len(raw) != 0 {
			captured[protocol] = bytes.Clone(raw)
		}
	}
	if (requested == nil || requested.Protocol == rgb11wallet.Protocol) && len(captured[rgb11wallet.Protocol]) == 0 &&
		channel.rgbOwnerRef.Load() != nil {
		raw, err := p.runtimeRGBFunding(channel, nil)
		if err != nil {
			return nil, err
		}
		captured[rgb11wallet.Protocol] = bytes.Clone(raw)
	}
	return captured, nil
}

func expansionInventoryAssets(records map[string][]byte) (map[string][]indexer.AssetInfo, error) {
	result := make(map[string][]indexer.AssetInfo)
	for protocol, raw := range records {
		adapter := stpAssetProtocols.byName[protocol].(stpExpansionInventoryAdapter)
		assets, err := adapter.expansionInventory(raw)
		if err != nil {
			return nil, err
		}
		for point, asset := range assets {
			result[point] = append(result[point], asset)
		}
	}
	return result, nil
}
