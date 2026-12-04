package wallet

import "fmt"

// AssetTickerCatalogEntry is the wallet-local ticker identity advertised to
// applications. DisplayName is the canonical SDK asset name, not a user alias.
type AssetTickerCatalogEntry struct {
	Ticker      string `json:"ticker"`
	DisplayName string `json:"displayName"`
	ContractID  string `json:"contractId"`
}

type assetTickerCatalogProtocol interface {
	listAssetTickerCatalog(*Manager) ([]AssetTickerCatalogEntry, error)
}

// ListAssetTickerCatalog enumerates the selected account's known fungible
// tickers for a single local asset protocol. It does not query a global catalog.
func (p *Manager) ListAssetTickerCatalog(protocol string) ([]AssetTickerCatalogEntry, error) {
	if p == nil {
		return nil, fmt.Errorf("wallet manager unavailable")
	}
	adapter, ok := stpAssetProtocols.byName[protocol].(assetTickerCatalogProtocol)
	if !ok {
		return nil, fmt.Errorf("asset ticker catalog is unavailable for protocol %q", protocol)
	}
	return adapter.listAssetTickerCatalog(p)
}
