package wallet

import (
	"context"
	"testing"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

func TestAssetTickerCatalogKeepsPublicShapeOnColdCache(t *testing.T) {
	fixture := newRGB11NamingIssueFixture(t)
	owner := fixture.manager
	issued, err := owner.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "CATALOG", Name: "Catalog fixture", Amounts: []uint64{1000}, MinConfirmations: 1,
	})
	require.NoError(t, err)
	owner.rgbManager.scopeStates.stopReconciliations()
	owner.stopAccountBackgroundTasks()
	owner.RemoveAllTickerInfo()

	// Retain the real validated receipts. Deliberately omit the Locker,
	// ticker cache, evidence provider, and transaction view dependencies.
	reader := &Manager{wallet: owner.wallet.Clone(), status: &Status{
		CurrentWallet: owner.status.CurrentWallet, CurrentAccount: owner.status.CurrentAccount,
	}}
	reader.rgbManager = &rgb11Manager{Manager: reader, projectionStore: owner.rgbManager.projectionStore}
	_, err = reader.GetRGBView()
	require.Error(t, err)
	entries, err := reader.ListAssetTickerCatalog(rgb11wallet.Protocol)
	require.NoError(t, err)
	require.Equal(t, []AssetTickerCatalogEntry{{
		Ticker: issued.AssetName.Ticker, DisplayName: issued.AssetName.String(), ContractID: issued.ContractID,
	}}, entries)

	// A different local scope sees no entries even though it shares the DB.
	other := rgb11wallet.NewProjectionStore(owner.db, nil)
	reader.status.CurrentAccount++
	require.NoError(t, other.SetScope(rgb11StorageScope(reader.status.CurrentWallet, reader.status.CurrentAccount)))
	reader.rgbManager.projectionStore = other
	entries, err = reader.ListAssetTickerCatalog(rgb11wallet.Protocol)
	require.NoError(t, err)
	require.NotNil(t, entries) // serialize the empty public list as [], not null
	require.Empty(t, entries)

	reader.wallet = nil
	_, err = reader.ListAssetTickerCatalog(rgb11wallet.Protocol)
	require.ErrorIs(t, err, ErrRGB11WalletLocked)
}

func TestAssetTickerCatalogUnsupportedProtocolDoesNotOpenRGB(t *testing.T) {
	_, err := (&Manager{}).ListAssetTickerCatalog("runes")
	require.ErrorContains(t, err, "catalog is unavailable for protocol")
}
