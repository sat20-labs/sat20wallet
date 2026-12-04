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
	finish, err := owner.StageAccountChange(batch, rgb11AccountManagedProviderID, accountScope)
	if err != nil {
		return nil, err
	}
	// StageAccountChange retains owner.mutex until finish. Do not reacquire it.
	info := owner.walletInfoMap[p.status.CurrentWallet]
	if info == nil || info.Wallet == nil || walletFingerprint(info.Wallet) != walletFingerprint(p.wallet) ||
		max(info.Accounts, 1) <= int(p.status.CurrentAccount) {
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
	finish, err := s.manager.StageReservationMetadata(batch, scope)
	if err != nil || finish == nil || !s.depositHandoff {
		return finish, err
	}
	s.finishDepositMetadata = finish
	return func(committed bool) {
		if !committed {
			// This also covers errors before the deposit completion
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
