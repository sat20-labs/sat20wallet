package wallet

import (
	"bytes"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// One expansion batch owns its selected inputs. Only an explicit RGB
// source can populate the scoped Bitcoin observations used for admission.
type expandReads struct {
	inputs   map[indexer.AssetName][]string
	provider rgb11wallet.BitcoinEvidenceProvider
}

func (p *Manager) expansionAssetName(name *indexer.AssetName) (*indexer.AssetName, error) {
	if name.Protocol == rgb11wallet.Protocol {
		return p.RGB11LocalAsset(name)
	}
	return name, nil
}

// channel.Mutex is held only to copy selected protocol records. Non-private
// asset selection never decodes another protocol's channel inventory.
func (p *Manager) captureExpansionInventories(channel *Channel, requested *indexer.AssetName) (map[string][]byte, error) {
	if requested != nil && requested.Protocol != rgb11wallet.Protocol {
		return nil, nil
	}
	raw, err := p.runtimeRGBFunding(channel, nil)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	return map[string][]byte{rgb11wallet.Protocol: bytes.Clone(raw)}, nil
}

func expansionInventoryAssets(records map[string][]byte) (map[string][]indexer.AssetInfo, error) {
	result := make(map[string][]indexer.AssetInfo)
	if raw := records[rgb11wallet.Protocol]; len(raw) != 0 {
		assets, err := expansionRGBSources(raw)
		if err != nil {
			return nil, err
		}
		for point, asset := range assets {
			result[point] = append(result[point], asset)
		}
	}
	return result, nil
}
