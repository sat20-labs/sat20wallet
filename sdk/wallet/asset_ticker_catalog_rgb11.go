package wallet

import indexer "github.com/sat20-labs/indexer/common"

func (rgb11STPProtocol) listAssetTickerCatalog(p *Manager) ([]AssetTickerCatalogEntry, error) {
	releaseObservation := p.beginRGB11ReadObservation()
	defer releaseObservation()
	manager, err := p.synchronizedRGB11Manager()
	if err != nil || manager.projectionStore == nil {
		return nil, ErrRGB11Inconsistent
	}
	p.mutex.RLock()
	_, err = manager.fixedRGB11ScopeAccount()
	p.mutex.RUnlock()
	if err != nil {
		return nil, err
	}
	releaseReservations := manager.beginRGB11ReservationRead()
	defer releaseReservations()
	identities, err := manager.projectionStore.ListKnownAssetIdentities()
	if err != nil {
		return nil, err
	}
	result := make([]AssetTickerCatalogEntry, 0, len(identities))
	for _, entry := range identities {
		if entry.Name.Type == indexer.ASSET_TYPE_FT {
			result = append(result, AssetTickerCatalogEntry{
				Ticker: entry.Name.Ticker, DisplayName: entry.Name.String(), ContractID: entry.ContractID.String(),
			})
		}
	}
	return result, nil
}
