package wallet

import (
	"context"
	"errors"
	"slices"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// cancelUnpublishedRGB11Transfer is used only by an explicit OOB cancel after
// the ordinary account merge reports a conflict. Inspect the precise local
// intent and verified remote copy so the caller can review the right input.
// A remote withdrawal/omission is not a proof that no delivery or Bitcoin
// broadcast occurred; do not discard the local delta here.
func (p *Manager) cancelUnpublishedRGB11Transfer(transferID string) error {
	ctx := context.Background()
	return p.runAccountOperation(ctx, func() error {
		if !p.accountManagedRecoveryConfigured() {
			return ErrDKVSPathNotSynced
		}
		manager, err := p.captureRGB11NetworkScope(false)
		if err != nil {
			return err
		}
		if err := manager.checkRGB11OperationSource(); err != nil {
			return err
		}
		p.mutex.Lock()
		snapshot, _, err := p.captureAccountManagementSyncSnapshotBaseLocked()
		p.mutex.Unlock()
		if err != nil {
			return err
		}
		if snapshot == nil {
			return ErrDKVSPathNotSynced
		}
		defer zeroBytes(snapshot.secret)
		scopeID, err := manager.rgb11AccountManagedScopeID()
		if err != nil {
			return err
		}
		if err := p.CheckAccountRestore(rgb11AccountManagedProviderID, scopeID); err != nil {
			return err
		}
		module, err := accountEntry(snapshot.secret, snapshot.profile.AccountID, rgb11AccountManagedProviderID, scopeID)
		if err != nil {
			return err
		}
		p.mutex.RLock()
		local, err := p.readAccountLocal(snapshot.profile.AccountID, module.Provider, module.Scope)
		p.mutex.RUnlock()
		if err != nil {
			return err
		}
		if local == nil || local.Deleted || local.Restoring || local.Baseline == nil {
			return ErrDKVSPathNotSynced
		}
		basePayload, err := openAccountPayload(snapshot.secret, snapshot.profile.AccountID, snapshot.network, module, local.Baseline.Value)
		if err != nil {
			return err
		}
		defer zeroBytes(basePayload)
		baseRecovery, err := rgb11wallet.DecodeRecoveryPackage(basePayload)
		if err != nil {
			return err
		}
		walletID, err := manager.RGB11WalletID()
		if err != nil {
			return err
		}
		_, backup, err := manager.readRGB11StrictViews(walletID, true)
		if err != nil {
			return err
		}
		// Match the confirmed backup's representation when proving the private
		// delta. Keep current's exact raw bytes for the final atomic comparison.
		localRecovery, err := rgb11wallet.RecoveryPackageFromSnapshot(backup, 0)
		if err != nil {
			return err
		}
		batch, err := unpublishedRGB11Batch(localRecovery, baseRecovery, transferID)
		if err != nil {
			return err
		}
		if err := manager.verifyExpiredRGB11Reservation(batch); err != nil {
			return err
		}
		store, err := p.accountDKVSStore()
		if err != nil {
			return err
		}
		// Only this independent module can contain the private batch. An
		// unrelated account/module publication cannot block cancellation.
		entries, err := newDKVSReplicaStore(p.db).LoadOutbox(store.client.replicaNamespace)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			mutations, err := entry.DecodeMutations()
			if err != nil {
				return err
			}
			for _, mutation := range mutations {
				if mutation.Record != nil && mutation.Record.Key == module.Key {
					return ErrDKVSPathNotSynced
				}
			}
		}
		indexKey, err := account.ManagedIndexKey(snapshot.profile.AccountID)
		if err != nil {
			return err
		}
		indexValue, err := store.GetAuthoritative(indexKey)
		if err != nil {
			return err
		}
		index, err := account.OpenManagedIndex(snapshot.secret, snapshot.profile.AccountID, snapshot.network, indexValue.Value)
		if err != nil {
			return err
		}
		if selected, ok := accountEntryMap(index)[module.Provider+"\x00"+module.Scope]; !ok || selected != module {
			return ErrRGB11OperationScopeChanged
		}
		dataValue, err := store.GetAuthoritative(module.Key)
		if err != nil {
			return err
		}
		if dataValue.record == nil || dataValue.record.Seq < local.Baseline.Seq {
			return ErrRGB11Inconsistent
		}
		payload, err := openAccountPayload(snapshot.secret, snapshot.profile.AccountID, snapshot.network, module, dataValue.Value)
		if err != nil {
			return err
		}
		defer zeroBytes(payload)
		selected, err := rgb11wallet.DecodeRecoveryPackage(payload)
		if err != nil {
			return err
		}
		selectedTransfers, err := rgb11wallet.TransfersFromProjectionSnapshot(selected.ProjectionRecords)
		if err != nil {
			return err
		}
		for _, published := range selectedTransfers {
			for _, private := range batch {
				if published.TransferID == private.State.TransferID || published.WitnessTxID == private.State.WitnessTxID ||
					published.ConsignmentHash == private.State.ConsignmentHash {
					point := ""
					if len(private.State.InputOutPoints) != 0 {
						point = private.State.InputOutPoints[0]
					}
					return errors.Join(ErrRGB11OutOfBandRequired, rgb11ManualConflict(private.State.WitnessTxID, "", point))
				}
				if rgb11TransferKeepsInputsLocked(published) {
					for _, point := range private.State.InputOutPoints {
						if slices.Contains(published.InputOutPoints, point) {
							return errors.Join(ErrRGB11ManagedOperationActive,
								rgb11ManualConflict(private.State.WitnessTxID, published.WitnessTxID, point))
						}
					}
				}
			}
		}
		// Where the other device only withdrew (or its delivery/broadcast
		// status is unknowable), neither copy is positive chain evidence.
		point := ""
		if len(batch[0].State.InputOutPoints) != 0 {
			point = batch[0].State.InputOutPoints[0]
		}
		return rgb11ManualConflict(batch[0].State.WitnessTxID, "", point)
	})
}
