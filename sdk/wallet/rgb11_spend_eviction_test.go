package wallet

import (
	"fmt"
	"sync/atomic"
	"testing"

	rgb "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

type rgbPeerSpend struct {
	*rgb11AddressEvidence
	point   string
	pending atomic.Bool
	reads   atomic.Int32
}

func (p *rgbPeerSpend) GetOutspend(point string) (*rgb.BitcoinOutspend, error) {
	if p.point == point {
		p.reads.Add(1)
		if p.pending.Load() {
			return &rgb.BitcoinOutspend{Spent: true}, nil
		}
	}
	return p.rgb11AddressEvidence.GetOutspend(point)
}

func (p *rgbPeerSpend) GetUTXO(point string) (*rgb.BitcoinUTXO, error) {
	if point == p.point && p.pending.Load() {
		return nil, fmt.Errorf("output already spent")
	}
	return p.rgb11AddressEvidence.GetUTXO(point)
}

func TestRGB11PeerSpendEviction(t *testing.T) {
	sender, recipient, issued, chain, rpc := newRGB11GenericSendFixture(t)
	ctx := t.Context()
	_, err := sender.RefreshRGB11State(ctx)
	require.NoError(t, err)
	point := rgb11GenericFixtureSource(t, sender, issued)
	// A second device only has the backup taken before the signed spend.
	snapshot := exportRGB11RecoveryForTest(t, sender)
	probe := &rgbPeerSpend{rgb11AddressEvidence: chain, point: point}
	peer := newRGB11FlowManager(t, sender.wallet.Clone(), rpc, probe, 481)
	tx, err := sender.SendAssets(recipient.GetWallet().GetAddress(), issued.AssetName.String(), "20000", 2, nil)
	require.NoError(t, err)
	require.True(t, tx.HasWitness())
	require.Equal(t, point, tx.TxIn[0].PreviousOutPoint.String())
	probe.pending.Store(true)
	require.NoError(t, importRGB11ProjectionSnapshot(t, peer, snapshot))
	available := func() uint64 {
		t.Helper()
		state, err := peer.GetRGB11State()
		require.NoError(t, err)
		return rgb11AssetAmount(state.AvailableAssets, issued.AssetName)
	}
	require.Zero(t, available())
	require.True(t, peer.GetUtxoLocker().IsLocked(point))
	probe.reads.Store(0)
	_, err = peer.RefreshRGB11State(ctx)
	require.NoError(t, err)
	require.Positive(t, probe.reads.Load())
	require.Zero(t, available())

	// The spend leaves the mempool without a new block or a reorg.
	probe.pending.Store(false)
	require.NoError(t, peer.rgbManager.refreshRGB11OnHealthyTip(ctx))
	require.Equal(t, uint64(50_000), available())
	require.True(t, peer.GetUtxoLocker().IsLocked(point))

	probe.reads.Store(0)
	require.NoError(t, peer.rgbManager.refreshRGB11OnHealthyTip(ctx))
	require.Zero(t, probe.reads.Load())
}
