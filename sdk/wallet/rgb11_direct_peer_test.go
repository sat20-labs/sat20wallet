package wallet

import (
	"context"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

// Both devices share the Bitcoin source and signed account store, but consume
// Direct messages independently. Only A initiates a payment.
func TestRGB11DirectPeerMerge(t *testing.T) {
	for _, scenario := range []string{"first-contract", "before-broadcast", "independent", "spent-as-fee", "self"} {
		t.Run(scenario, func(t *testing.T) { runRGB11DirectPeers(t, scenario) })
	}
}

func runRGB11DirectPeers(t *testing.T, scenario string) {
	spent := scenario == "spent-as-fee"
	ctx := context.Background()
	issuer, a, asset, evidence, rpc := newRGB11GenericSendFixture(t)
	issuer.rgbManager.scopeStates.stopReconciliations()
	a.rgbManager.scopeStates.stopReconciliations()
	incoming := func(sender *Manager, amount string, confirmed bool) (*accountMessage, string) {
		t.Helper()
		prepared, err := sender.rgbManager.prepareRGB11AddressBatch(ctx, []RGB11AddressSendRequest{{
			ReceiverAddress: a.wallet.GetAddress(), AssetName: asset.AssetName, AmountRaw: amount, FeeRate: 2,
		}}, dkvs.RecordVerificationOptions{})
		require.NoError(t, err)
		pending, err := sender.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
		require.NoError(t, err)
		if confirmed {
			confirmRGB11Pending(t, ctx, sender, pending, evidence, rpc)
		}
		state := pending.State
		key, err := dkvs.MailMsgKey(state.ReceiverAccountID, state.SenderAccountID, state.AddressMessageID)
		require.NoError(t, err)
		return &accountMessage{Sender: state.SenderAccountID, Recipient: state.ReceiverAccountID,
			ID: state.AddressMessageID, Kind: AccountMessageKindRGB11Consignment,
			Body: pending.RecipientConsignment, Receipt: accountMessageReceipt{Key: key, IssueHeight: 1}}, state.WitnessTxID + ":1"
	}
	accept := func(m *Manager, message *accountMessage) string {
		t.Helper()
		receipt, _, err := m.rgbManager.acceptRGBMessage(ctx, message,
			func(string, string, RGB11AddressACK) (*accountMessageReceipt, error) {
				return &accountMessageReceipt{}, nil
			})
		require.NoError(t, err)
		state, err := m.rgbManager.projectionStore.LoadTransferState(receipt.TransferID)
		require.NoError(t, err)
		return state.ReceiveRequestID
	}
	if scenario != "first-contract" {
		first, _ := incoming(issuer, "20000", true)
		accept(a, first)
	}
	b := r1ManagedPeer(t, a, evidence, rpc)
	assertBalance := func(m *Manager, want uint64, receives int) {
		t.Helper()
		// The fixture has paused the background view publisher.
		_, err := m.rgbManager.localL1AssetView()
		require.NoError(t, err)
		balance, err := m.GetRGB11AssetBalance(&asset.AssetName)
		require.NoError(t, err)
		require.Equal(t, want, balance.Value.Uint64())
		require.Len(t, r1Snapshot(t, m).EngineRecords, receives)
	}

	// Both devices receive the same Direct message.
	{
		message, _ := incoming(issuer, "10000", scenario != "before-broadcast")
		require.NoError(t, a.runAccountOperation(ctx, func() error {
			local := accept(a, message)
			remote := accept(b, message)
			require.NotEqual(t, local, remote)
			require.NoError(t, b.syncAccountManagementState(ctx, false))
			scope, err := b.rgbManager.rgb11AccountManagedScopeID()
			require.NoError(t, err)
			published, err := b.readAccountLocal(b.accountProfile.AccountID, rgb11AccountManagedProviderID, scope)
			require.NoError(t, err)
			require.NotNil(t, published.Baseline)
			require.NoError(t, a.syncAccountModules(ctx))
			adopted, err := a.readAccountLocal(a.accountProfile.AccountID, rgb11AccountManagedProviderID, scope)
			require.NoError(t, err)
			require.Equal(t, published.Baseline, adopted.Baseline)
			return nil
		}))
		require.Equal(t, r1Snapshot(t, b).EngineRecords, r1Snapshot(t, a).EngineRecords)
		if scenario == "first-contract" {
			for _, m := range []*Manager{a, b} {
				assertBalance(m, 10000, 1)
				require.NoError(t, m.rgbManager.checkRGB11Write())
			}
			return
		}
		if scenario == "before-broadcast" {
			assertBalance(a, 20000, 2)
			assertBalance(b, 20000, 2)
			return
		}
		assertBalance(a, 30000, 2)
		assertBalance(b, 30000, 2)
	}

	// A sends while B independently receives another Direct message.
	{
		var message *accountMessage
		var received string
		if scenario != "self" {
			message, received = incoming(issuer, "100", true)
		}
		script, err := AddrToPkScript(a.wallet.GetAddress(), GetChainParam())
		require.NoError(t, err)
		point := seedRGB11FlowEvidenceUTXO(t, evidence.rgb11FlowEvidence, script, 10000, 79)
		out := indexer.NewTxOutput(10000)
		out.OutPointStr, out.OutValue.PkScript = point, script
		rpc.outputs[point] = out
		rpc.plain = append(rpc.plain, &indexerwire.TxOutputInfo{OutPoint: point, Value: 10000, PkScript: script})
		if scenario == "self" {
			// Same witness, different outputs. A owns the send and change
			// material, B is the first device to open the Direct message.
			require.NoError(t, a.runAccountOperation(ctx, func() error {
				self, _ := incoming(a, "10", true)
				accept(b, self)
				require.NoError(t, b.syncAccountManagementState(ctx, false))
				return a.syncAccountModules(ctx)
			}))
			require.NoError(t, b.syncAccountManagementState(ctx, false))
			for _, m := range []*Manager{a, b, r1ManagedPeer(t, a, evidence, rpc)} {
				assertBalance(m, 30000, 3)
			}
			return
		}
		if spent {
			// The indexer sees the withdrawal before A gets the Direct mail.
			// Its small carrier is the first plain fee candidate.
			output := rpc.outputs[received].OutValue
			require.Equal(t, script, output.PkScript)
			rpc.plain = append(rpc.plain, &indexerwire.TxOutputInfo{OutPoint: received, Value: output.Value, PkScript: script})
		}
		invoice, err := issuer.CreateRGB11Invoice(RGB11InvoiceRequest{Mode: "witness", TransportMode: "out-of-band",
			ContractID: asset.ContractID, AmountRaw: "10", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix()})
		require.NoError(t, err)
		var sent *rgb.PendingTransfer
		err = a.runAccountOperation(ctx, func() error {
			prepared, err := a.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: invoice.Invoice, FeeRate: 2})
			require.NoError(t, err)
			sent, err = a.rgbManager.projectionStore.LoadPendingTransfer(prepared.State.TransferID)
			require.NoError(t, err)
			sent.State.Status, sent.State.AckStatus = rgb11StatusBroadcastAttempted, "accepted-out-of-band"
			require.NoError(t, a.rgbManager.projectionStore.SavePendingTransferState(sent))
			require.NoError(t, a.rgbManager.signRGB11OrdinaryBatch([]*rgb.PendingTransfer{sent}))
			if spent {
				require.Contains(t, sent.State.InputOutPoints, received)
			}
			accept(b, message)
			require.NoError(t, b.syncAccountManagementState(ctx, false))
			require.NoError(t, acceptRGB11FlowTx(evidence, rpc, sent.SignedTx, sent.State.WitnessTxID))
			_, err = a.rgbManager.RefreshRGB11State(ctx)
			require.NoError(t, err)
			return a.syncAccountModules(ctx)
		})
		if spent {
			require.ErrorIs(t, err, ErrRGB11ConflictNeedsReview)
			require.Len(t, r1Snapshot(t, a).EngineRecords, 2)
			require.Len(t, r1Snapshot(t, b).EngineRecords, 3)
			require.Equal(t, sent.ReservationID, a.utxoLockerL1.GetLockedUtxoList()[received].ReservationID)
			return
		}
		require.NoError(t, err)
		require.NoError(t, b.syncAccountManagementState(ctx, false))
		restored := r1ManagedPeer(t, a, evidence, rpc)
		for _, m := range []*Manager{a, b, restored} {
			got, err := m.rgbManager.projectionStore.LoadPendingTransfer(sent.State.TransferID)
			require.NoError(t, err)
			require.Equal(t, sent.SignedTx, got.SignedTx)
			lock := m.utxoLockerL1.GetLockedUtxoList()[point]
			require.NotNil(t, lock)
			require.Equal(t, sent.ReservationID, lock.ReservationID)
			require.Len(t, r1Snapshot(t, m).EngineRecords, 3)
		}
	}
}
