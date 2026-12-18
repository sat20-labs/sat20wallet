package wallet

import (
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

var _ rgb11wallet.ReservationCommitMetadata = (*rgb11Manager)(nil)

// StageReservationMetadata records this scope's change in the same transaction
// as its RGB data. Business qualification belongs to the operation boundary;
// already authorized reconciliation must still be able to commit local facts.
func (p *rgb11Manager) StageReservationMetadata(batch indexer.WriteBatch, scope string) (func(bool), error) {
	return p.stageRGB11Metadata(batch, scope, nil)
}

func (p *rgb11Manager) stageRGB11Metadata(batch indexer.WriteBatch, scope string, notifyLater func()) (func(bool), error) {
	owner := p.accountManagementOwner()
	if owner == nil {
		return nil, nil
	}
	if scope != p.rgb11ScopeKey() {
		return nil, ErrRGB11OperationScopeChanged
	}
	accountScope, err := p.rgb11AccountManagedScopeID()
	if err != nil {
		return nil, err
	}
	if err := owner.CheckAccountRestore(rgb11AccountManagedProviderID, accountScope); err != nil {
		return nil, err
	}
	var finish func(bool)
	if notifyLater == nil {
		finish, err = owner.StageAccountChange(batch, rgb11AccountManagedProviderID, accountScope)
	} else {
		// The combined first checkpoint publishes RAM/Locker before the
		// account notification. Retain the usual catalog mutex until Flush.
		owner.mutex.Lock()
		err = owner.stageAccountChange(batch, rgb11AccountManagedProviderID, accountScope)
		if err != nil {
			owner.mutex.Unlock()
		} else {
			finish = func(committed bool) {
				owner.mutex.Unlock()
				if committed {
					notifyLater()
				}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	// StageAccountChange retains owner.mutex until finish. Do not reacquire it.
	info := owner.walletInfoMap[p.scopeAccount().WalletID]
	if info == nil || info.Wallet == nil || walletFingerprint(info.Wallet) != walletFingerprint(p.scopeAccount().Wallet) ||
		max(info.Accounts, 1) <= int(p.scopeAccount().AccountIndex) {
		finish(false)
		return nil, ErrRGB11OperationScopeChanged
	}
	if err := owner.checkAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
		finish(false)
		return nil, err
	}
	return finish, nil
}

func (s *rgb11SnapshotReservations) StageReservationMetadata(batch indexer.WriteBatch, scope string) (func(bool), error) {
	if !s.localMutation {
		return nil, nil
	}
	var notifyLater func()
	if s.firstAnchor {
		notifyLater = func() { s.notifyFirst = true }
	}
	finish, err := s.manager.stageRGB11Metadata(batch, scope, notifyLater)
	s.catalogHeld = err == nil && finish != nil
	if err != nil || finish == nil || (!s.depositHandoff && !s.firstAnchor) {
		return finish, err
	}
	s.finishDepositMetadata = finish
	return func(committed bool) {
		if !committed {
			// This also covers errors before the local completion
			// callback has acquired its local protection locks.
			s.completeDepositMetadata(false)
		}
		// On success the deposit completion releases Status/Locker before
		// notifying account observers or allowing another catalog commit.
	}, nil
}

func (s *rgb11SnapshotReservations) completeDepositMetadata(committed bool) {
	if s.finishDepositMetadata != nil {
		finish := s.finishDepositMetadata
		s.finishDepositMetadata = nil
		finish(committed)
	}
}
