package wallet

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil/psbt"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// A direct preview is an unsigned, memory-only candidate. Confirmation adopts
// these exact bytes; it never resolves the recipient or selects inputs again.
type rgb11DirectPreview struct {
	mu        sync.Mutex
	manager   *rgb11Manager
	pending   []*rgb.PendingTransfer
	inputs    []string
	change    []string
	saved     bool
	cancelled bool
	send      *assetSendPreviewBinding
	expires   time.Time
}

func (p *Manager) previewBoundRGBDirectTransfer(ctx context.Context, request RGB11AddressSendRequest, send *assetSendPreviewBinding) (*RGBTransferView, error) {
	if send == nil {
		return nil, ErrInvalidAssetSendPreview
	}
	return runRGB11ManagedOperation(p, ctx, rgb11ManagedOperationNew,
		func(manager *rgb11Manager) (*RGBTransferView, error) {
			if !p.rgb11ManagerIsRoot(manager) {
				return nil, ErrRGB11TraditionalReceiveRequired
			}
			preview := &rgb11DirectPreview{manager: manager, send: send, expires: time.Now().Add(10 * time.Minute)}
			manager.preview = preview
			prepared, _, err := manager.PrepareConfiguredRGB11AddressTransfer(ctx, request, dkvsindexer.RecordVerificationOptions{})
			if err != nil {
				return nil, err
			}
			packet, err := psbt.NewFromRawBytes(bytes.NewReader(preview.pending[0].SignedPSBT), false)
			if err != nil {
				return nil, err
			}
			fee, err := packet.GetTxFee()
			if err != nil {
				return nil, err
			}
			// A preview finishing after a wallet switch must not repopulate the
			// departed wallet's UI session. This is still the preview phase.
			p.rgbOperationMu.RLock()
			defer p.rgbOperationMu.RUnlock()
			p.mutex.RLock()
			selected := p.status != nil && p.wallet != nil &&
				p.status.CurrentWallet == manager.scopeAccount().WalletID &&
				p.status.CurrentAccount == manager.scopeAccount().AccountIndex &&
				send.generation == p.accountGeneration
			p.mutex.RUnlock()
			if !selected {
				return nil, ErrRGB11OperationScopeChanged
			}
			p.rgbDirectPreviews.Range(func(key, value any) bool {
				if time.Now().After(value.(*rgb11DirectPreview).expires) {
					p.rgbDirectPreviews.CompareAndDelete(key, value)
				}
				return true
			})
			p.rgbDirectPreviews.Store(prepared.State.TransferID, preview)
			return &RGBTransferView{ID: prepared.State.TransferID, Status: "preview", TxID: prepared.TxID,
				FeeSats: int64(fee), CanConfirm: true, CanCancel: true, NextAction: rgbActionConfirm,
				Recipients:   []RGBRecipientView{{Destination: request.ReceiverAddress, Amount: rgbDisplayAmount(prepared.State.Asset)}},
				WarningCodes: []string{"rgb_address_carrier"}}, nil
		})
}

// Caller holds preview.mu. Only this local step holds the scope guard.
func (p *Manager) adoptRGBDirectPreview(ctx context.Context, preview *rgb11DirectPreview) error {
	if preview.cancelled || time.Now().After(preview.expires) {
		return ErrRGB11OperationScopeChanged
	}
	manager := preview.manager
	if preview.saved {
		return nil
	}
	{
		// Preserve the existing local lifecycle/write gate, not another quote,
		// account lookup, recipient lookup, chain query or input selection.
		if !p.rgbManagedExecutionMu.TryRLock() {
			return ErrAccountManagedDataImportIncomplete
		}
		err := func() error {
			defer p.rgbManagedExecutionMu.RUnlock()
			p.rgbOperationMu.RLock()
			defer p.rgbOperationMu.RUnlock()
			p.mutex.RLock()
			selected := p.status != nil && p.wallet != nil &&
				p.status.CurrentWallet == manager.scopeAccount().WalletID &&
				p.status.CurrentAccount == manager.scopeAccount().AccountIndex &&
				(preview.send == nil || preview.send.generation == p.accountGeneration)
			p.mutex.RUnlock()
			if !selected {
				return ErrRGB11OperationScopeChanged
			}
			if err := manager.checkRGB11Write(); err != nil {
				return err
			}
			if len(preview.pending) == 0 || validateRGB11PendingTransaction(preview.pending[0]) != nil ||
				!slices.Equal(preview.inputs, preview.pending[0].State.InputOutPoints) {
				return ErrRGB11AssetPreservation
			}
			first := preview.pending[0]
			reservationID := first.ReservationID
			packet, err := psbt.NewFromRawBytes(bytes.NewReader(first.SignedPSBT), false)
			if err != nil {
				return err
			}
			if packet.UnsignedTx.TxID() != first.State.WitnessTxID {
				return ErrRGB11AssetPreservation
			}
			if err := manager.reserveRGB11SpendInputs(packet, reservationID); err != nil {
				return err
			}
			reserved := append([]string(nil), preview.inputs...)
			committed := false
			defer func() {
				if !committed {
					_ = manager.Manager.utxoLockerL1.ReleaseReservation(reserved, reservationID)
				}
			}()
			if len(preview.change) != 0 {
				if err := manager.Manager.utxoLockerL1.TryReserve(preview.change, sdkcommon.UtxoLockRGBPending, reservationID); err != nil {
					return err
				}
				reserved = append(reserved, preview.change...)
			}
			walletID, err := manager.RGB11WalletID()
			if err != nil {
				return err
			}
			// Append the already-built journal to current local storage. Do not
			// overwrite other operations with a snapshot captured at preview time.
			var seed rgbSelection
			for _, pending := range preview.pending {
				seed.addState(&pending.State)
			}
			current, err := manager.readRGBWindow(walletID, seed)
			if err != nil {
				return err
			}
			if err := manager.withBoundRGB11Spend(first, nil); err != nil {
				return err
			}
			candidate := *current
			for _, pending := range preview.pending {
				candidate.ProjectionRecords, err = rgb.UpsertLocalPending(candidate.ProjectionRecords, pending)
				if err != nil {
					return err
				}
			}
			if err := manager.commitRGB11Local(ctx, current, &candidate); err != nil {
				return err
			}
			committed, preview.saved = true, true
			return nil
		}()
		if err != nil {
			return err
		}
	}
	manager.accountManagementOwner().NotifyAccountChanged()
	return nil
}

func (p *Manager) clearRGBDirectPreviews() {
	p.rgbDirectPreviews.Range(func(key, value any) bool {
		p.rgbDirectPreviews.Delete(key)
		return true
	})
}
