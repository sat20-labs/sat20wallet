package wallet

import (
	"context"
	"errors"
	"fmt"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	contractcommon "github.com/sat20-labs/satoshinet/contract"
)

// The existing account backup covers the wallet catalog. The UI submits IDs,
// not a second copy of names, account metadata or secret material.
func (p *Manager) checkRecoveryWallets(ids []int64) error {
	catalog := p.GetWalletCatalog()
	if len(ids) != len(catalog) {
		return fmt.Errorf("account recovery must include the complete wallet catalog")
	}
	selected := make(map[int64]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	for _, w := range catalog {
		if !selected[w.ID] {
			return fmt.Errorf("account recovery wallet selection changed")
		}
	}
	return nil
}
func (p *Manager) PreflightRecovery(password string, ids []int64) (*RecoverySummary, error) {
	if err := p.checkRecoveryWallets(ids); err != nil {
		return nil, err
	}
	result, err := p.AccountPreflight(password, nil)
	if err != nil {
		return nil, err
	}
	view := &RecoverySummary{AccountID: result.AccountID}
	for _, w := range result.Wallets {
		kind := "mnemonic"
		if w.Type != 0 {
			kind = "private_key"
		}
		view.Wallets = append(view.Wallets, WalletSummary{Name: w.Name, Kind: kind, AccountCount: w.AccountCount, DIDs: w.DIDs})
	}
	return view, nil
}
func (p *Manager) GetGuardianContact(password string) (*ExportFile, error) {
	return nil, ErrGuardianDisabled
}

func (p *Manager) GetAccountView(ctx context.Context) (*AccountView, error) {
	s, rgb := p.readAccountStatus(true)
	view := &AccountView{Active: s.Active, AccountID: s.AccountID, State: s.AccountState, RecoveryMode: s.RecoveryMode,
		DiscoveryStatus: s.DiscoveryStatus, Locator: s.PublicLocator, BackupState: s.BackupState,
		LastRehearsalAt: s.LastRehearsalAt, ErrorCode: s.LastDKVSSyncErrorCode}
	if !s.Active || !s.RecoveryConfigured {
		view.BackupRisk = "notConfigured"
	} else if s.ManagedDataDirty || s.PendingChanges > 0 || s.BackupState == "pending" {
		view.BackupRisk = "unconfirmed"
	}
	view.Modules = []ModuleView{rgb}
	if s.ActivationPending {
		view.State = "activating"
	}
	if s.StorageMode != "" {
		view.Storage = &StorageView{Option: StorageOption{ID: s.StorageMode}, Status: "ready"}
	}

	auth, err := p.PendingAccountStorageAuthorization()
	if err == nil {
		view.Storage = p.storageView(auth)
	} else if !errors.Is(err, ErrAccountStorageAuthorizationMissing) {
		return nil, err
	}
	if !s.RecoveryConfigured {
		return view, nil
	}
	view.Autopay = p.localAccountAutopayView(s)
	return view, nil
}
func (p *Manager) RefreshAccount(ctx context.Context) (*AccountView, error) {
	if p.IsServerMode() {
		return p.GetAccountView(ctx)
	}
	if !p.accountRecoveryConfigured() {
		if err := p.startAccountDiscovery(); err != nil {
			return nil, err
		}
		return p.GetAccountView(ctx)
	}
	if err := p.RetryDKVSSync(); err != nil {
		return nil, err
	}
	return p.GetAccountView(ctx)
}
func (p *Manager) paymentSource(q *PaymentQuote) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	q.Network = p.GetChain()
	var root *WalletInfo
	if p.accountProfile == nil {
		root, _ = p.accountManagementCandidateRootLocked()
	} else {
		root, _ = p.accountManagementRootWalletLocked()
	}
	q.SourceWallet = p.storageQuoteWalletLabelLocked(0)
	if root != nil {
		q.SourceWallet = p.storageQuoteWalletLabelLocked(root.Id)
		if wallet := cloneWalletAtAccountZero(root.Wallet); wallet != nil {
			q.SourceAddress = PublicKeyToP2TRAddress_SatsNet(wallet.GetPubKey())
		}
	}
}
func storageOption(raw AccountStorageOption, source func(*PaymentQuote)) StorageOption {
	result := StorageOption{ID: raw.ID, Available: raw.Available, RecordCount: raw.RecordCount, TTLBlocks: raw.TTLBlocks, AnnualCost: raw.EstimatedAnnualCost}
	if raw.Mode == AccountStorageTemporary {
		result.WarningCodes = []string{"temporary_storage", "same_node_required"}
	}
	if !raw.Available {
		result.UnavailableCode = "storage_unavailable"
	}
	if raw.Mode == AccountStoragePaid && raw.ContractAddress != "" {
		result.WarningCodes = []string{"continuous_payment_required"}
		result.Payment = &PaymentQuote{Contract: raw.ContractAddress, Amount: AssetAmount{Asset: raw.FeeAsset, Amount: raw.EstimatedCost, Precision: uint8(contractcommon.GasFeePrecision)}, RatePerBlock: raw.AmountPerBlock, FundingBlocks: accountPaidDefaultFundingBlocks, ModuleLimit: raw.BlobKeyLimit}
		source(result.Payment)
	}
	return result
}
func (p *Manager) storageView(auth *AccountStorageAuthorization) *StorageView {
	return &StorageView{Option: storageOption(auth.Summary, p.paymentSource), Status: "ready", TxID: auth.TransactionID, CanCancel: true}
}

// Availability is a read-only preview. Paid capacity and prices are computed
// only when the caller requests an actual quote.
func (p *Manager) GetStorageAvailability(ctx context.Context) ([]StorageOption, error) {
	return p.getStorageOptions(ctx, 0, "", false)
}

func (p *Manager) GetStorageOptions(ctx context.Context, count uint64) ([]StorageOption, error) {
	return p.getStorageOptions(ctx, count, "", true)
}

func (p *Manager) getStorageOptions(ctx context.Context, count uint64, selected string, quotePaid bool) (result []StorageOption, err error) {
	q, cancel, err := p.beginStorageQuote(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer func() {
		// The legacy paid-capacity RPC may finish after cancellation or a
		// source change. Never deliver even a partially built quote then.
		if check := q.current(); check != nil {
			result, err = nil, check
		}
	}()
	if count == 0 {
		count = accountDefaultRecordCount
	}
	readPolicy := q.readPolicy
	if !quotePaid || selected == AccountStorageTemporary {
		// The free confirmation gets the authoritative height when it grants storage.
		readPolicy = func() (*AccountFreeLocalPolicy, uint64, bool, error) { return q.readPolicyWithHeight(false) }
	}
	options, err := p.buildStorageOptions(readPolicy, q.current, selected, count, quotePaid)
	if err != nil {
		return nil, err
	}
	result = make([]StorageOption, 0, len(options))
	for _, o := range options {
		result = append(result, storageOption(o, q.paymentSource))
	}
	return result, nil
}
func (p *Manager) ConfirmStorage(ctx context.Context, confirmed StorageOption) (opValue0 *StorageView, opErr error) {
	opLogID := p.beginWalletLog("account", "account_storage_confirm", "Configure account storage")
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	if confirmed.ID == AccountStoragePaid && !p.accountRecoveryConfigured() {
		return nil, fmt.Errorf("activate account management before upgrading storage")
	}
	if auth, err := p.PendingAccountStorageAuthorization(); err == nil {
		if auth.Summary.ID != confirmed.ID || (confirmed.ID == AccountStoragePaid && auth.Summary.RecordCount != confirmed.RecordCount) {
			return nil, fmt.Errorf("cancel existing storage setup before changing the plan")
		}
		if confirmed.ID == AccountStorageTemporary && auth.Summary.TTLBlocks != confirmed.TTLBlocks {
			return nil, ErrStorageTTLChanged
		}
		return p.storageView(auth), nil
	} else if !errors.Is(err, ErrAccountStorageAuthorizationMissing) {
		return nil, err
	}
	options, err := p.getStorageOptions(ctx, confirmed.RecordCount, confirmed.ID, true)
	if err != nil {
		return nil, err
	}
	var current *StorageOption
	for i := range options {
		if options[i].ID == confirmed.ID {
			current = &options[i]
			break
		}
	}
	if current == nil || !current.Available {
		return nil, fmt.Errorf("storage option is unavailable")
	}
	if (current.Payment == nil) != (confirmed.Payment == nil) || (current.Payment != nil && *current.Payment != *confirmed.Payment) {
		return nil, ErrAccountAutopayFundingQuoteChanged
	}
	if confirmed.ID == AccountStoragePaid {
		auth, err := p.ReusePaidAccountStorage(confirmed.RecordCount)
		if err == nil {
			return p.storageView(auth), nil
		}
		if !errors.Is(err, ErrAccountPaidStorageNotReusable) {
			return nil, err
		}
	}
	auth, err := p.confirmAccountStorage(confirmed.ID, confirmed.RecordCount, &confirmed.TTLBlocks)
	if err != nil {
		var pending *AccountAutopayPendingError
		if errors.As(err, &pending) {
			return &StorageView{Option: *current, Status: "pending", TxID: pending.TransactionID}, nil
		}
		return nil, err
	}
	return p.storageView(auth), nil
}
func (p *Manager) CancelStorageSetup() error {
	p.CancelPendingAccountStorageAuthorization()
	return nil
}
func (p *Manager) paymentQuote(s *AccountAutopayFundingStatus) PaymentQuote {
	q := PaymentQuote{Contract: s.ContractAddress, SourceAddress: s.Payer, Amount: AssetAmount{Asset: s.FeeAsset, Amount: s.RecommendedFundingAmount, Precision: uint8(contractcommon.GasFeePrecision)}, RatePerBlock: s.EffectiveAmountPerBlock, FundingBlocks: s.RecommendedFundingBlocks, ModuleLimit: s.EffectiveBlobKeyLimit, TxID: s.FundingTransactionID}
	p.paymentSource(&q)
	return q
}
func (p *Manager) paymentView(s *AccountAutopayFundingStatus) *PaymentView {
	state := "unverified"
	switch {
	case s.FundingPending:
		state = "pending"
	case s.FundingError != "":
		state = "failed"
	case s.NeedsFunding:
		state = "needs_funding"
	case s.Ready:
		state = "ready"
	}
	canFund := s.CanFund || s.FundingCanResume
	var quote *PaymentQuote
	if canFund {
		value := p.paymentQuote(s)
		quote = &value
	}
	reason := s.FundingError
	if state == "unverified" && reason == "" {
		reason = s.Message
	}
	return &PaymentView{Status: state, Balance: s.Balance, ExpiryHeight: s.EstimatedExpiryHeight, Quote: quote, TxID: s.FundingTransactionID, CanFund: canFund, ErrorCode: reason}
}
func (p *Manager) FundAutopay(ctx context.Context, confirmed PaymentQuote) (*PaymentView, error) {
	status, err := p.GetAccountAutopayFundingStatus()
	if err != nil {
		return nil, err
	}
	if p.paymentQuote(status) != confirmed {
		return nil, ErrAccountAutopayFundingQuoteChanged
	}
	result, err := p.FundAccountAutopay(*status)
	if err != nil {
		return nil, err
	}
	view := p.paymentView(status)
	view.TxID = result.TransactionID
	if result.Pending {
		view.Status = "pending"
	} else {
		view.Status = "ready"
	}
	return view, nil
}

func (p *Manager) rgbModuleViewLocked(status AccountManagementStatus, info *WalletInfo, root common.Wallet, rootErr error) ModuleView {
	view := ModuleView{Name: "rgb11", CanWrite: status.WriteAllowed && (status.AccountState == "local" || status.AccountState == "ready")}
	scope, err := p.selectedAccountRGBScopeLocked(info, root, rootErr)
	if err != nil {
		view.CanWrite = false
		view.ErrorCode = "WALLET_UNAVAILABLE"
		return view
	}
	if scope == "" {
		view.CanWrite = false
		return view
	}
	for _, m := range status.Modules {
		if m.Provider == "rgb11" && m.Scope == scope {
			view.CanWrite = view.CanWrite && m.WriteAllowed
			view.ErrorCode = m.LastErrorCode
			break
		}
	}
	return view
}

// Keep the root/selection checks from the catalog snapshot, without deriving
// every wallet's child addresses and keys merely to render this badge.
func (p *Manager) selectedAccountRGBScopeLocked(info *WalletInfo, root common.Wallet, rootErr error) (string, error) {
	if p.status == nil {
		return "", ErrAccountManagementWalletUnavailable
	}
	if rootErr != nil && p.wallet != nil {
		return "", rootErr
	}
	if p.accountProfile == nil && info != nil && info.Type != WALLET_TYPE_MNEMONIC && info.Type != WALLET_TYPE_PRIVKEY && p.wallet != nil {
		return "", ErrAccountRootRequired
	}
	if rootErr == nil && (p.accountProfile != nil || info.Type != WALLET_TYPE_PRIVKEY) {
		if _, err := dkvsAccountID(root); err != nil {
			return "", err
		}
	}
	if info := p.walletInfoMap[p.status.CurrentWallet]; info != nil {
		return fmt.Sprintf("%s/%s/%d", p.GetChain(), walletFingerprint(info.Wallet), p.status.CurrentAccount), nil
	}
	return "", nil
}
