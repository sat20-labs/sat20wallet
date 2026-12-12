package wallet

import (
	"bytes"
	"context"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

func TestRGBDetachFeeHistory(t *testing.T) {
	ctx := context.Background()
	oldChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = oldChain })
	chain := newCoreE2EChain()
	rpc := &coreE2EL1Indexer{chain: chain}
	remote := newRGB11MemoryDKVSHTTP()
	client := newRGB11MessageNodeClient(remote)
	donor := newRGB11ActivatedFlowAccount(t, coreE2ESenderMnemonic, remote, client, chain, rpc)
	owner := newRGB11ActivatedFlowAccount(t, coreE2EReceiverMnemonic, remote, client, chain, rpc)
	donor.rgbManager.scopeStates.stopReconciliations()
	owner.rgbManager.scopeStates.stopReconciliations()
	chain.fund(t, donor.wallet.GetAddress(), 1)
	chain.fund(t, owner.wallet.GetAddress(), 1)

	issued, err := donor.IssueRGB11Asset(ctx, RGB11IssueRequest{
		Schema: "NIA", Ticker: "DETFEE", Name: "Detach fee history", Amounts: []uint64{100},
	})
	require.NoError(t, err)
	installRGB11PublicContractFixture(t, donor, remote, issued.ContractID)

	send := func(from, to *Manager, mode, amount string, vout uint32) *rgb11wallet.PendingTransfer {
		t.Helper()
		invoice, err := to.CreateRGB11Invoice(RGB11InvoiceRequest{
			Mode: mode, TransportMode: "out-of-band", ContractID: issued.ContractID,
			AmountRaw: amount, WitnessVout: vout,
		})
		require.NoError(t, err)
		prepared, err := from.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1})
		require.NoError(t, err)
		_, err = to.PrepareRGB11Consignment(ctx, invoice.RequestID, []byte(prepared.RecipientConsignment))
		require.NoError(t, err)
		id := prepared.State.TransferID
		txid, err := from.BroadcastRGB11OutOfBand([]string{id})
		require.NoError(t, err)
		require.Equal(t, prepared.TxID, txid)
		chain.confirm(txid)
		_, err = to.AcceptRGB11Consignment(ctx, invoice.RequestID, []byte(prepared.RecipientConsignment))
		require.NoError(t, err)
		_, err = from.RefreshRGB11State(ctx)
		require.NoError(t, err)
		_, err = to.RefreshRGB11State(ctx)
		require.NoError(t, err)
		pending, err := from.rgbManager.projectionStore.LoadPendingTransfer(id)
		require.NoError(t, err)
		require.Equal(t, "settled", pending.State.Status)
		return pending
	}

	// The blind receipt uses the owner's only primary-address Bitcoin output.
	// A separate witness receive gives the same owner a 330-sat RGB carrier.
	first := send(donor, owner, "blind", "20", 0)
	second := send(donor, owner, "witness", "20", 1)
	m := owner.rgbManager
	store := m.projectionStore
	old, err := store.LoadTransferState(first.State.TransferID)
	require.NoError(t, err)
	require.Equal(t, "settled", old.Status)
	require.Len(t, old.OutputOutPoints, 1)
	feePoint := old.OutputOutPoints[0]
	live, err := store.LoadTransferState(second.State.TransferID)
	require.NoError(t, err)
	require.Equal(t, "settled", live.Status)
	require.Len(t, live.OutputOutPoints, 1)
	assetPoint := live.OutputOutPoints[0]
	require.NotEqual(t, feePoint, assetPoint)
	coin, err := chain.GetUTXO(assetPoint)
	require.NoError(t, err)
	require.Equal(t, rgb11CarrierValue, coin.Value)
	plain := rpc.GetUtxoListWithTicker(owner.wallet.GetAddress(), &indexer.ASSET_PLAIN_SAT)
	require.Len(t, plain, 1)
	require.Equal(t, feePoint, plain[0].OutPoint)

	review, err := owner.PrepareSettingsUTXORelease("btc", feePoint)
	require.NoError(t, err)
	require.True(t, review.DiscardRGB)
	require.NoError(t, owner.ConfirmSettingsUTXORelease(review.Token, true))
	historyOnly := func() bool {
		t.Helper()
		id, err := m.RGB11WalletID()
		require.NoError(t, err)
		snapshot, err := m.readRGB11Local(id)
		require.NoError(t, err)
		view, err := rgb11wallet.SplitLocalProjection(snapshot.ProjectionRecords, m.rgb11ScopeState().ProofFaults...)
		require.NoError(t, err)
		return m.rgb11HistoryOnlyReceives(snapshot, view)[old.TransferID]
	}
	require.True(t, historyOnly(), "the receive has no custody immediately after Settings detach")

	outgoing := send(owner, donor, "witness", "10", 1)
	raw, err := chain.GetRawTx(outgoing.State.WitnessTxID)
	require.NoError(t, err)
	require.Equal(t, outgoing.SignedTx, raw)
	tx, err := decodeRGB11BroadcastTx(raw)
	require.NoError(t, err)
	require.True(t, tx.HasWitness())
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(outgoing.SignedPSBT), false)
	require.NoError(t, err)
	require.Equal(t, tx.TxHash(), packet.UnsignedTx.TxHash())
	bindings, err := readRGB11SpendBindings(packet)
	require.NoError(t, err)
	require.Len(t, bindings, 2)
	require.Len(t, tx.TxIn, 2)
	for i, input := range bindings {
		require.Equal(t, input.point, tx.TxIn[i].PreviousOutPoint.String())
		switch input.point {
		case feePoint:
			require.Empty(t, input.opouts)
			require.Empty(t, input.source)
		case assetPoint:
			require.NotEmpty(t, input.opouts)
		default:
			t.Fatalf("unexpected input in the signed RGB send at VIN %d", i)
		}
	}
	status, err := chain.GetTxStatus(tx.TxID())
	require.NoError(t, err)
	require.True(t, status.Confirmed)
	_, err = store.LoadProof(feePoint, issued.AssetName)
	require.ErrorIs(t, err, indexer.ErrKeyNotFound)
	require.True(t, historyOnly(), "using the detached output solely for fees revived the old RGB receive in the monitor")
}
