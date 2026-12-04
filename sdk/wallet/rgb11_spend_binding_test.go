package wallet

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	indexer "github.com/sat20-labs/indexer/common"
	coreissuance "github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/schemas"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

func newRGB11SpendBindingPreview(t *testing.T, sender, recipient *Manager, imported *RGB11ImportResult) (string, *rgb11DirectPreview, string) {
	t.Helper()
	preview, err := sender.PreviewAssetSend(context.Background(), recipient.wallet.GetAddress(), imported.AssetName.String(), "20000", 2)
	require.NoError(t, err)
	require.NotNil(t, preview)
	_, id, ok := strings.Cut(preview.ID, "/")
	require.True(t, ok)
	value, ok := sender.rgbDirectPreviews.Load(id)
	require.True(t, ok)
	data := value.(*rgb11DirectPreview)
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(data.pending[0].SignedPSBT), false)
	require.NoError(t, err)
	bindings, err := readRGB11SpendBindings(packet)
	require.NoError(t, err, "the preview must bind its real RGB witness and actual input set")
	for _, input := range bindings {
		if len(input.opouts) == 0 {
			return preview.ID, data, input.point
		}
	}
	t.Fatal("controlled preview unexpectedly omitted its plain fee input")
	return "", nil, ""
}

// Import real, validated local genesis data after preparing the transaction,
// rather than only adding a fake Locker marker or changing the preview bytes.
func importRGB11SpendBindingGenesis(t *testing.T, sender *Manager, point string) (*RGB11ImportResult, error) {
	t.Helper()
	allocations, err := rgb11IssueAllocations([]string{point}, []uint64{5})
	require.NoError(t, err)
	issued, err := coreissuance.Issue(coreissuance.Spec{
		Kind: schemas.NIA, Network: rgb11IssuanceNetwork(GetChainParam()),
		Ticker: "LATE", Name: "Independent local allocation", Allocations: allocations,
	})
	require.NoError(t, err)
	return sender.ImportRGB11Contract(context.Background(), []byte(issued.Armor))
}

func TestRGB11DirectPreviewRechecksLocallyAddedAssignments(t *testing.T) {
	for _, name := range []string{"fee-becomes-carrier", "second-asset-on-carrier", "unrelated-carrier"} {
		t.Run(name, func(t *testing.T) {
			sender, recipient, imported, evidence, rpc := newRGB11GenericSendFixtureWithCarrier(t, 330)
			source := rgb11GenericFixtureSource(t, sender, imported)
			token, preview, fee := newRGB11SpendBindingPreview(t, sender, recipient, imported)
			defer sender.DiscardAssetSendPreview(token)
			point := source
			switch name {
			case "fee-becomes-carrier":
				point = fee
			case "unrelated-carrier":
				script := rpc.outputs[source].OutValue.PkScript
				point = seedRGB11FlowEvidenceUTXO(t, evidence.rgb11FlowEvidence, script, 100_000, 201)
				output := indexer.NewTxOutput(100_000)
				output.OutPointStr, output.OutValue.PkScript = point, bytes.Clone(script)
				rpc.outputs[point] = output
			}
			late, err := importRGB11SpendBindingGenesis(t, sender, point)
			require.NoError(t, err)
			require.Equal(t, 1, late.Projected)
			_, err = sender.rgbManager.projectionStore.LoadProof(point, late.AssetName)
			require.NoError(t, err)

			// The unrelated import must not invalidate a genuine prepared witness.
			if name == "unrelated-carrier" {
				preview.mu.Lock()
				err := sender.adoptRGBDirectPreview(context.Background(), preview)
				preview.mu.Unlock()
				require.NoError(t, err)
				pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(preview.pending[0].State.TransferID)
				require.NoError(t, err)
				require.Equal(t, preview.pending[0].SignedPSBT, pending.SignedPSBT)
				require.Equal(t, preview.pending[0].SignedTx, pending.SignedTx)
				return
			}
			before, err := sender.rgbManager.projectionStore.ExportSnapshot()
			require.NoError(t, err)
			locks := sender.utxoLockerL1.GetLockedUtxoList()
			_, err = sender.ConfirmAssetSend(context.Background(), token, recipient.wallet.GetAddress(), imported.AssetName.String(), "20000", 2)
			require.ErrorIs(t, err, ErrRGB11AssetPreservation)
			after, err := sender.rgbManager.projectionStore.ExportSnapshot()
			require.NoError(t, err)
			require.Equal(t, before, after, "a stale preview must not create a durable journal")
			require.Equal(t, locks, sender.utxoLockerL1.GetLockedUtxoList(), "proof protection is unchanged and no send reservation remains")
			evidence.mu.Lock()
			broadcasts := evidence.broadcastCount
			evidence.mu.Unlock()
			require.Zero(t, broadcasts)
		})
	}
}

func TestRGB11PinnedSpendDefersConflictingPublicationAcrossScopes(t *testing.T) {
	sender, recipient, imported, _, _ := newRGB11GenericSendFixtureWithCarrier(t, 330)
	_, preview, fee := newRGB11SpendBindingPreview(t, sender, recipient, imported)
	preview.mu.Lock()
	err := sender.adoptRGBDirectPreview(context.Background(), preview)
	preview.mu.Unlock()
	require.NoError(t, err)
	pending := preview.pending[0]
	release, err := preview.manager.pinBoundRGB11Spend(pending)
	require.NoError(t, err)
	defer release()
	_, err = preview.manager.pinBoundRGB11Spend(pending)
	require.ErrorIs(t, err, errRGB11SpendInFlight)
	require.ErrorIs(t, sender.utxoLockerL1.ReleaseReservation(preview.inputs, pending.ReservationID), errRGB11SpendInFlight)
	for _, point := range []string{fee, rgb11GenericFixtureSource(t, sender, imported)} {
		before, err := sender.rgbManager.projectionStore.ExportSnapshot()
		require.NoError(t, err)
		_, err = importRGB11SpendBindingGenesis(t, sender, point)
		require.True(t, errors.Is(err, errRGB11SpendInFlight), "mutating a pinned input should defer, got %v", err)
		after, err := sender.rgbManager.projectionStore.ExportSnapshot()
		require.NoError(t, err)
		require.Equal(t, before, after, "a deferred candidate must not partially commit")
	}
	// A scope with a distinct projection still shares the same Locker permit.
	// Changes at another exact outpoint in its local commit are not deferred.
	other := &RGB11WalletSnapshot{WalletID: recipient.wallet.GetAddress()}
	changed := *other
	changed.ProjectionRecords = []rgb11wallet.SnapshotRecord{{Key: "output-" + fee + "-unrelated", Value: []byte{1}}}
	require.NoError(t, sender.utxoLockerL1.checkPinnedRGB11Projection(other, &changed))
	release()
	require.NoError(t, sender.utxoLockerL1.ReleaseReservation(preview.inputs, pending.ReservationID))
	require.False(t, slices.ContainsFunc(preview.inputs, func(point string) bool {
		row := sender.utxoLockerL1.GetLockedUtxoList()[point]
		return row != nil && row.ReservationID == pending.ReservationID
	}))
}

func TestRGB11PublishedAssignmentInvalidatesOnlyItsExactSpend(t *testing.T) {
	f := newRGB11DeliveredBroadcastFixture(t)
	runtime := f.manager.rgbManager
	pending := assertRGB11UnsignedPending(t, runtime, f.transferIDs[0])
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(pending.SignedPSBT), false)
	require.NoError(t, err)
	bindings, err := readRGB11SpendBindings(packet)
	require.NoError(t, err)
	var carrier rgb11BoundSpendInput
	for _, input := range bindings {
		if len(input.opouts) != 0 {
			carrier = input
			break
		}
	}
	require.NotEmpty(t, carrier.opouts)
	publish := func(point string, assignment [32]byte) {
		t.Helper()
		batch, err := NewAtomicWriteBatch(f.manager.db)
		require.NoError(t, err)
		defer batch.Close()
		finish, err := f.manager.utxoLockerL1.stageRGB11LockReasons(batch,
			map[string]string{point: sdkcommon.UtxoLockRGB}, map[string][32]byte{point: assignment})
		require.NoError(t, err)
		if finish != nil {
			committed := false
			defer func() { finish(committed) }()
			require.NoError(t, batch.Flush())
			committed = true
		}
	}
	original := carrier.opouts[0]
	publish(carrier.point, rgb11SpendAssignmentDigest(original))
	publish(carrier.point, rgb11SpendAssignmentDigest(original))
	require.NoError(t, runtime.withBoundRGB11Spend(pending, nil), "an already included assignment is idempotent")
	additional := original
	additional[0] ^= 1 // a distinct contract assignment from the same carrier
	publish(carrier.point, rgb11SpendAssignmentDigest(additional))
	evidence := &controlledRGB11BroadcastEvidence{BitcoinEvidenceProvider: f.evidence}
	runtime.evidence = evidence
	_, err = runtime.BroadcastRGB11AddressTransfer(f.transferIDs[0])
	require.ErrorIs(t, err, ErrRGB11AssetPreservation)
	require.Zero(t, evidence.calls())
	require.True(t, f.manager.utxoLockerL1.IsLocked(carrier.point))
}
