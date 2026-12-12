package wallet

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/account"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	contractcommon "github.com/sat20-labs/satoshinet/contract"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

const (
	AccountStorageTemporary = "temporary"
	AccountStoragePaid      = "paid"

	accountPaidDefaultFundingBlocks = uint64(1000)
	accountRequiredRecords          = uint64(5)
	accountMinimumRecordCount       = uint64(100)
	accountDefaultRecordCount       = uint64(100)
	accountStorageAuthorizationTTL  = 20 * time.Minute
)

var (
	ErrAccountPaidStorageNotReusable      = errors.New("paid account storage is not ready for reuse")
	ErrStorageTTLChanged                  = errors.New("temporary storage retention changed")
	ErrAccountStorageAuthorizationMissing = errors.New("account storage authorization is unavailable")
)

type AccountIndexerLocation struct {
	Scheme string `json:"scheme"`
	Host   string `json:"host"`
	Proxy  string `json:"proxy,omitempty"`
}

type AccountStorageOption struct {
	ID                    string   `json:"id"`
	Mode                  string   `json:"mode"`
	Available             bool     `json:"available"`
	Title                 string   `json:"title"`
	Description           string   `json:"description"`
	Warnings              []string `json:"warnings,omitempty"`
	TTLBlocks             uint64   `json:"ttl_blocks,omitempty"`
	EstimatedExpiryHeight uint64   `json:"estimated_expiry_height,omitempty"`
	FeeAsset              string   `json:"fee_asset,omitempty"`
	EstimatedCost         string   `json:"estimated_cost,omitempty"`
	EstimatedAnnualCost   string   `json:"estimated_annual_cost,omitempty"`
	MinimumRetention      string   `json:"minimum_retention,omitempty"`
	RecommendedRetention  string   `json:"recommended_retention,omitempty"`
	RecordCount           uint64   `json:"record_count,omitempty"`
	RequiredBlobKeys      uint32   `json:"required_blob_keys"`
	BlobKeyLimit          uint32   `json:"blob_key_limit"`
	DefaultRecordCount    uint64   `json:"default_record_count,omitempty"`
	FullRecordFee         string   `json:"full_record_fee_per_block,omitempty"`
	MinimumAmountPerBlock string   `json:"minimum_amount_per_block,omitempty"`
	AmountPerBlock        string   `json:"amount_per_block,omitempty"`
	ContractAddress       string   `json:"contract_address,omitempty"`
}

type AccountStorageAuthorization struct {
	ID            string                    `json:"id"`
	Mode          string                    `json:"mode"`
	RecordOptions dkvsindexer.RecordOptions `json:"record_options"`
	Autopay       *DKVSAutopayOptions       `json:"-"`
	Summary       AccountStorageOption      `json:"summary"`
	TransactionID string                    `json:"transaction_id,omitempty"`
	Location      AccountIndexerLocation    `json:"location"`
	Policy        *AccountFreeLocalPolicy   `json:"-"`
}

type accountStorageAuthorizationSession struct {
	Authorization AccountStorageAuthorization
	AccountID     string
	Network       string
	ExpiresAt     time.Time
	Preparing     bool
	InUse         bool
	Purpose       AccountStoragePurpose
}

func cloneAccountStorageAuthorization(value AccountStorageAuthorization) AccountStorageAuthorization {
	result := value
	result.Summary.Warnings = append([]string(nil), value.Summary.Warnings...)
	if value.Autopay != nil {
		autopay := *value.Autopay
		result.Autopay = &autopay
	}
	if value.Policy != nil {
		policy := *value.Policy
		result.Policy = &policy
	}
	return result
}

func newAccountStorageAuthorizationID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func (p *Manager) rememberAccountStorageAuthorization(value *AccountStorageAuthorization) (*AccountStorageAuthorization, error) {
	if p == nil || value == nil {
		return nil, ErrAccountStorageAuthorizationMissing
	}
	session, err := p.beginAccountStoragePreparation()
	if err != nil {
		return nil, err
	}
	defer p.abandonAccountStoragePreparation(session)
	return p.finishAccountStoragePreparation(session, value)
}

// PendingAccountStorageAuthorization is an observation, not a claim. Setup
// work must use UseAccountStorageAuthorization so duplicate consumers cannot
// receive the same grant. No authorization identifier is supplied by the UI.
func (p *Manager) PendingAccountStorageAuthorization() (*AccountStorageAuthorization, error) {
	if p == nil {
		return nil, ErrAccountStorageAuthorizationMissing
	}
	// Observing an absent grant does not require a mnemonic recovery root.
	// Release this lock before entering the normal Manager -> storage order.
	p.accountStorageMu.Lock()
	stopped := p.accountStorageStopped
	missing := p.accountStorageAuthorization == nil
	p.accountStorageMu.Unlock()
	if stopped {
		return nil, ErrAccountStorageRuntimeStopped
	}
	if missing {
		return nil, ErrAccountStorageAuthorizationMissing
	}
	binding, release, err := p.lockAccountStorageState()
	if err != nil {
		return nil, err
	}
	defer release()
	session := p.accountStorageAuthorization
	if !session.matches(binding) {
		p.accountStorageAuthorization = nil
		return nil, ErrAccountStorageAuthorizationMissing
	}
	if session.Preparing {
		return nil, ErrAccountStorageAuthorizationMissing
	}
	value := cloneAccountStorageAuthorization(session.Authorization)
	return &value, nil
}

func (p *Manager) CancelPendingAccountStorageAuthorization() {
	if p == nil {
		return
	}
	p.accountStorageMu.Lock()
	p.accountStorageAuthorization = nil
	p.accountStorageMu.Unlock()
}

type AccountAutopayFundingResult struct {
	TransactionID   string `json:"transaction_id"`
	ContractAddress string `json:"contract_address"`
	FeeAsset        string `json:"fee_asset"`
	AmountPerBlock  string `json:"amount_per_block"`
	BlobKeyLimit    uint32 `json:"blob_key_limit"`
	FundingAmount   string `json:"funding_amount"`
	FundingBlocks   uint64 `json:"funding_blocks"`
	Reused          bool   `json:"reused"`
	Pending         bool   `json:"pending"`
}

type AccountWalletMetadataInput struct {
	ID          int64             `json:"id"`
	Name        string            `json:"name"`
	SubAccounts map[uint32]string `json:"sub_accounts"`
}

type AccountPreflightResult struct {
	AccountID string                  `json:"account_id"`
	Wallets   []account.WalletSummary `json:"wallets"`
	Location  AccountIndexerLocation  `json:"location"`
}

type RestoredSubAccountResult struct {
	Index     uint32 `json:"index"`
	DID       string `json:"did"`
	Address   string `json:"address"`
	PubKey    string `json:"pub_key"`
	AccountID string `json:"account_id"`
}

type RestoredWalletResult struct {
	Type        account.WalletType         `json:"type"`
	ID          int64                      `json:"id"`
	Name        string                     `json:"name"`
	Fingerprint string                     `json:"fingerprint"`
	Accounts    []RestoredSubAccountResult `json:"accounts"`
}

func (p *Manager) AccountIndexerLocation() (AccountIndexerLocation, error) {
	if p == nil || p.cfg == nil || p.cfg.IndexerL2 == nil {
		return AccountIndexerLocation{}, fmt.Errorf("SatoshiNet indexer is not configured")
	}
	return AccountIndexerLocation{
		Scheme: p.cfg.IndexerL2.Scheme,
		Host:   p.cfg.IndexerL2.Host,
		Proxy:  p.cfg.IndexerL2.Proxy,
	}, nil
}

func (p *Manager) accountDKVSStore() (*dkvsStore, error) {
	if p == nil {
		return nil, fmt.Errorf("DKVS manager is unavailable")
	}
	if p.IsServerMode() {
		return nil, errAccountManagementDisabled
	}
	return p.ensureDKVSManager().primaryStore()
}

func (p *Manager) accountDKVSStoreForLocation(location AccountIndexerLocation) (*dkvsStore, error) {
	if p == nil {
		return nil, fmt.Errorf("DKVS manager is unavailable")
	}
	if p.IsServerMode() {
		return nil, errAccountManagementDisabled
	}
	return p.ensureDKVSManager().storeFor(
		location.Scheme, location.Host, location.Proxy, p.http,
	)
}

func (p *Manager) LoadAccountGuardianCapsule(location AccountIndexerLocation,
	mailboxID, packageID, shareID string) ([]byte, error) {

	store, err := p.accountDKVSStoreForLocation(location)
	if err != nil {
		return nil, err
	}
	key, err := dkvsindexer.MailShareKey(mailboxID, packageID, shareID)
	if err != nil {
		return nil, err
	}
	record, err := store.GetAuthoritative(key)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, fmt.Errorf("guardian capsule is unavailable")
	}
	capsule, err := account.DecodeGuardianCapsuleStorage(record.Value)
	if err != nil {
		return nil, err
	}
	return json.Marshal(capsule)
}

func (p *Manager) LoadAccountRecoveryPackage(location AccountIndexerLocation,
	locator account.Locator) (*account.RecoveryPackage, error) {

	store, err := p.accountDKVSStoreForLocation(location)
	if err != nil {
		return nil, err
	}
	repository, err := newReadOnlyAccountDKVSRepository(store, locator.AccountID)
	if err != nil {
		return nil, err
	}
	return account.NewManager(repository).Load(context.Background(), locator)
}

func decimalRat(value string) (*big.Rat, error) {
	result, ok := new(big.Rat).SetString(strings.TrimSpace(value))
	if !ok || result.Sign() < 0 {
		return nil, fmt.Errorf("invalid decimal amount %q", value)
	}
	return result, nil
}

func decimalString(value *big.Rat) string {
	if value == nil {
		return "0"
	}
	if value.IsInt() {
		return value.Num().String()
	}
	return strings.TrimRight(strings.TrimRight(value.FloatString(8), "0"), ".")
}

func multiplyDecimal(value string, multiplier uint64) (string, error) {
	amount, err := decimalRat(value)
	if err != nil {
		return "", err
	}
	amount.Mul(amount, new(big.Rat).SetInt(new(big.Int).SetUint64(multiplier)))
	return decimalString(amount), nil
}

func maximumDecimal(first, second string) (string, error) {
	left, err := decimalRat(first)
	if err != nil {
		return "", err
	}
	right, err := decimalRat(second)
	if err != nil {
		return "", err
	}
	if left.Cmp(right) >= 0 {
		return decimalString(left), nil
	}
	return decimalString(right), nil
}

func normalizeAccountRecordCount(recordCount uint64) (uint64, error) {
	if recordCount == 0 {
		recordCount = accountDefaultRecordCount
	}
	if recordCount < accountMinimumRecordCount {
		return 0, fmt.Errorf("account storage requires at least %d records", accountMinimumRecordCount)
	}
	return recordCount, nil
}

func accountAmountPerBlock(defaults dkvsindexer.NetworkDefaults, recordCount uint64) (string, error) {
	recordCount, err := normalizeAccountRecordCount(recordCount)
	if err != nil {
		return "", err
	}
	minimum, err := decimalRat(defaults.AutopayMinAmountPerBlock)
	if err != nil {
		return "", err
	}
	perRecord, err := decimalRat(defaults.FullRecordFeePerBlock)
	if err != nil {
		return "", err
	}
	required := new(big.Rat).Mul(perRecord, new(big.Rat).SetInt(new(big.Int).SetUint64(recordCount)))
	if required.Cmp(minimum) > 0 {
		minimum = required
	}
	return decimalString(minimum), nil
}

func estimatedDKVSExpiryHeight(issueHeight, ttl uint64) uint64 {
	if ttl == 0 || issueHeight > ^uint64(0)-ttl {
		return 0
	}
	return issueHeight + ttl
}

func (p *Manager) GetAccountStorageOptions() ([]AccountStorageOption, error) {
	store, err := p.accountDKVSStore()
	if err != nil {
		return nil, err
	}
	return p.buildStorageOptions(store.ConfigWithVerificationHeight, nil, "", accountDefaultRecordCount, true)
}

func (p *Manager) buildStorageOptions(read func() (*AccountFreeLocalPolicy, uint64, bool, error),
	check func() error, selected string, recordCount uint64, quotePaid bool) ([]AccountStorageOption, error) {
	options := make([]AccountStorageOption, 0, 2)
	p.mutex.RLock()
	activated := p.accountProfile != nil && p.accountProfile.RecoveryConfigured && p.accountProfile.Activation == nil
	paidActive := activated && p.accountProfile.StorageMode == AccountStoragePaid
	p.mutex.RUnlock()
	if selected != AccountStoragePaid && !paidActive {
		policy, currentHeight, _, configErr := read()
		if check != nil && configErr != nil {
			return nil, configErr
		}
		if configErr == nil && policy != nil && policy.Enabled && policy.MaxTTL != 0 {
			options = append(options, AccountStorageOption{
				ID: "temporary", Mode: AccountStorageTemporary, Available: true,
				Title: "临时缓存", Description: "由当前连接节点临时保存；到期后数据可能被删除。",
				Warnings:              []string{"这不是长期账户备份。", "恢复时需要能够访问保存数据的同一节点。"},
				TTLBlocks:             policy.MaxTTL,
				EstimatedExpiryHeight: estimatedDKVSExpiryHeight(currentHeight, policy.MaxTTL),
			})
		} else {
			warning := "当前连接节点不提供临时 DKVS 缓存。"
			if configErr != nil {
				warning = "无法读取当前节点的 DKVS 配置。"
			}
			options = append(options, AccountStorageOption{
				ID: "temporary", Mode: AccountStorageTemporary, Available: false,
				Title: "临时缓存", Description: warning, Warnings: []string{warning},
			})
		}
	}

	if selected == AccountStorageTemporary || !activated {
		return options, nil
	}
	defaults := dkvsindexer.NetworkDefaultsForParams(GetChainParam_SatsNet())
	if !defaults.Enabled || defaults.AutopayContract == "" {
		return options, nil
	}
	if !quotePaid {
		// A configured network can offer an upgrade entry point. Only the
		// explicit quote checks whether AUTOPAY is live and can accept funding.
		return append(options, AccountStorageOption{ID: AccountStoragePaid, Mode: AccountStoragePaid, Available: true}), nil
	}
	state, err := p.accountAutopayState(defaults)
	if err != nil || !accountAutopayOffer(state, defaults) {
		return options, nil
	}
	paid, err := p.buildPaidStorageQuote(defaults, state, recordCount)
	if err != nil {
		if len(options) != 0 {
			return options, nil
		}
		return nil, err
	}
	return append(options, paid), nil
}

func (p *Manager) buildPaidStorageQuote(defaults dkvsindexer.NetworkDefaults, state *dkvsindexer.AutopayContractState,
	recordCount uint64) (AccountStorageOption, error) {
	root, err := p.accountManagementRootWallet()
	if err != nil {
		return AccountStorageOption{}, err
	}
	requiredBlobs, err := p.accountBlobRequirements()
	if err != nil {
		return AccountStorageOption{}, err
	}
	amountPerBlock, err := accountAmountPerBlock(defaults, recordCount)
	if err != nil {
		return AccountStorageOption{}, err
	}
	cost, err := multiplyDecimal(amountPerBlock, accountPaidDefaultFundingBlocks)
	if err != nil {
		return AccountStorageOption{}, err
	}
	annual, err := multiplyDecimal(amountPerBlock, 2_628_000)
	if err != nil {
		return AccountStorageOption{}, err
	}
	payer := PublicKeyToP2TRAddress_SatsNet(root.GetPubKey())
	return AccountStorageOption{
		ID: AccountStoragePaid, Mode: AccountStoragePaid, Available: true, Title: "付费保存",
		Description:      "通过 AUTOPAY 按区块持续支付后，全网保存加密账户数据。",
		Warnings:         []string{"余额不足、未继续支付时，付费同步会失败或停止；已付费记录不会自动降级为节点临时缓存。"},
		RequiredBlobKeys: requiredBlobs, BlobKeyLimit: accountBlobTarget(state, payer, requiredBlobs),
		FeeAsset: defaults.AutopayFeeAssetName, ContractAddress: defaults.AutopayContract,
		EstimatedCost: cost, EstimatedAnnualCost: annual, RecordCount: recordCount, DefaultRecordCount: accountDefaultRecordCount,
		FullRecordFee: defaults.FullRecordFeePerBlock, MinimumAmountPerBlock: defaults.AutopayMinAmountPerBlock,
		AmountPerBlock: amountPerBlock, MinimumRetention: fmt.Sprintf("initial funding for %d blocks", accountPaidDefaultFundingBlocks),
		RecommendedRetention: "持续支付期间全网保存",
	}, nil
}

func (p *Manager) GetAccountAutopayFundingStatus() (*AccountAutopayFundingStatus, error) {
	return p.accountAutopayFundingStatus(false, p.reconcileAccountAutopayReceipt)
}

func (p *Manager) accountAutopayFundingStatus(forView bool, reconcile func(*OperationLogRecord) (bool, error)) (*AccountAutopayFundingStatus, error) {
	if p == nil {
		return nil, fmt.Errorf("wallet manager is unavailable")
	}
	p.mutex.RLock()
	paidActive := p.accountProfile != nil && p.accountProfile.StorageMode == AccountStoragePaid
	var info *WalletInfo
	var err error
	if p.accountProfile == nil {
		info, err = p.accountManagementCandidateRootLocked()
	} else {
		info, err = p.accountManagementRootWalletLocked()
	}
	var root common.Wallet
	if err == nil && info != nil {
		root = cloneWalletAtAccountZero(info.Wallet)
	}
	p.mutex.RUnlock()
	notRequired := &AccountAutopayFundingStatus{Ready: true, Reason: AccountAutopayReasonNotRequired,
		Message: "当前账户未使用 AUTOPAY 付费存储。"}
	if root == nil {
		if !paidActive {
			return notRequired, nil
		}
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	defaults := dkvsindexer.NetworkDefaultsForParams(GetChainParam_SatsNet())
	payer := PublicKeyToP2TRAddress_SatsNet(root.GetPubKey())
	var record *OperationLogRecord
	if forView {
		record, err = p.findAutopayLogForView(defaults.AutopayContract, payer)
	} else {
		record, err = p.accountAutopayFundingRecord(defaults, payer)
	}
	if err != nil {
		return nil, err
	}
	pending := accountAutopayLogPending(record)
	usesAutopay := paidActive || pending || (record != nil && record.Status == OperationLogSucceeded)
	if !usesAutopay {
		return notRequired, nil
	}
	if !defaults.Enabled || defaults.AutopayContract == "" {
		return nil, fmt.Errorf("paid DKVS storage is not configured for the current network")
	}
	requiredAmount, err := accountAmountPerBlock(defaults, accountDefaultRecordCount)
	if err != nil {
		return nil, err
	}
	if pending {
		requiredAmount, err = maximumDecimal(requiredAmount, record.Parameters["amount_per_block"])
		if err != nil {
			return nil, err
		}
	}
	state, queryErr := p.accountAutopayState(defaults)
	if queryErr != nil && !pending {
		return nil, queryErr
	}
	requiredBlobs, err := p.accountBlobRequirements()
	if err != nil {
		return nil, err
	}
	status := accountAutopayStateFundingStatus(state, defaults, payer, requiredAmount, requiredBlobs)
	status.Required = usesAutopay
	if record != nil {
		status.FundingTransactionID = record.TxID
		if record.Status == OperationLogFailed {
			status.FundingError = record.Summary
		}
	}
	if pending {
		limit, limitErr := accountFundingBlobLimit(record)
		if limitErr != nil {
			return nil, limitErr
		}
		waiting, receiptErr := reconcile(record)
		if receiptErr != nil && waiting {
			return nil, receiptErr
		}
		if receiptErr != nil {
			status.FundingError = receiptErr.Error()
		}
		if waiting {
			status.EffectiveBlobKeyLimit = limit
			status.FundingPending = true
			_, validationErr := accountAutopaySignedTransaction(record, defaults, payer)
			status.FundingCanResume = validationErr == nil
			status.CanFund = false
			status.Reason = "funding_pending"
			status.Message = "原充值交易等待提交或合约确认；可查询或继续提交同一笔交易。"
			if queryErr != nil {
				status.Message += " 当前合约查询暂不可用。"
			}
		}
	}
	fundingRate := requiredAmount
	if status.AmountPerBlock != "" {
		if fundingRate, err = maximumDecimal(status.AmountPerBlock, requiredAmount); err != nil {
			return nil, err
		}
	}
	status.RecommendedFundingAmount, err = multiplyDecimal(fundingRate, accountPaidDefaultFundingBlocks)
	if err != nil {
		return nil, err
	}
	status.EffectiveAmountPerBlock = fundingRate
	if status.FundingPending {
		status.EstimatedExpiryHeight = 0
		status.RemainingPaymentBlocks = 0
	}
	// Forecast only against a running, current payment view. A paused or stale
	// contract must not imply that adding delegate principal restores service.
	if state != nil && strings.EqualFold(state.Status, "active") && !status.FundingPending &&
		(status.Ready || status.CanFund) && status.Reason != AccountAutopayReasonPaymentExpired {
		balanceText := status.Balance
		if balanceText == "" {
			balanceText = "0"
		}
		balance, balanceErr := decimalRat(balanceText)
		principal, principalErr := decimalRat(status.RecommendedFundingAmount)
		rate, rateErr := decimalRat(fundingRate)
		if balanceErr == nil && principalErr == nil && rateErr == nil {
			balance.Add(balance, principal)
			status.EstimatedFundedExpiryHeight, _ = accountAutopayExpiryHeight(status.CurrentBlock, balance, rate)
		}
	}
	return &status, nil
}

func (p *Manager) ConfirmAccountStorage(optionID string, recordCount uint64) (*AccountStorageAuthorization, error) {
	return p.confirmAccountStorage(optionID, recordCount, nil)
}

func (p *Manager) confirmAccountStorage(optionID string, recordCount uint64, selectedTTL *uint64) (*AccountStorageAuthorization, error) {
	if p == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	mode := strings.ToLower(strings.TrimSpace(optionID))
	if mode != AccountStorageTemporary && mode != AccountStoragePaid {
		return nil, fmt.Errorf("unsupported account storage option %q", optionID)
	}
	p.mutex.RLock()
	downgrade := p.accountProfile != nil && p.accountProfile.StorageMode == AccountStoragePaid &&
		mode == AccountStorageTemporary
	p.mutex.RUnlock()
	if downgrade {
		return nil, ErrAccountStorageModeDowngrade
	}
	if mode == AccountStoragePaid {
		finish, err := p.beginAccountAutopayFunding()
		if err != nil {
			return nil, err
		}
		defer finish()
	}
	session, err := p.beginAccountStoragePreparation()
	if err != nil {
		return nil, err
	}
	defer p.abandonAccountStoragePreparation(session)
	location := session.Authorization.Location
	store, err := p.accountDKVSStoreForLocation(location)
	if err != nil {
		return nil, err
	}
	var authorization *AccountStorageAuthorization
	switch mode {
	case AccountStorageTemporary:
		policy, currentHeight, _, err := store.configWithVerificationHeight(selectedTTL != nil)
		if err != nil {
			return nil, err
		}
		if policy == nil || !policy.Enabled || policy.MaxTTL == 0 {
			return nil, fmt.Errorf("current node does not provide temporary DKVS cache")
		}
		if selectedTTL != nil && *selectedTTL != policy.MaxTTL {
			return nil, ErrStorageTTLChanged
		}
		authorization = &AccountStorageAuthorization{
			Mode:          AccountStorageTemporary,
			RecordOptions: dkvsindexer.RecordOptions{Seq: 1, TTL: policy.MaxTTL},
			Summary: AccountStorageOption{ID: AccountStorageTemporary, Mode: AccountStorageTemporary, Available: true,
				Title: "临时缓存", Description: "由当前连接节点临时保存；到期后数据可能被删除。",
				TTLBlocks:             policy.MaxTTL,
				EstimatedExpiryHeight: estimatedDKVSExpiryHeight(currentHeight, policy.MaxTTL)},
			Location: location, Policy: policy,
		}
	case AccountStoragePaid:
		authorization, err = p.confirmPaidAccountStorage(location, recordCount)
		if err != nil {
			return nil, err
		}
	}
	return p.finishAccountStoragePreparation(session, authorization)
}

func (p *Manager) confirmPaidAccountStorage(location AccountIndexerLocation, recordCount uint64) (*AccountStorageAuthorization, error) {
	root, err := p.accountManagementRootWallet()
	if err != nil {
		return nil, err
	}
	return p.confirmPaidAccountStorageWithWallet(location, recordCount, root)
}

func (p *Manager) confirmPaidAccountStorageWithWallet(location AccountIndexerLocation,
	recordCount uint64, payerWallet common.Wallet) (*AccountStorageAuthorization, error) {
	defaults := dkvsindexer.NetworkDefaultsForParams(GetChainParam_SatsNet())
	if !defaults.Enabled || defaults.AutopayContract == "" {
		return nil, fmt.Errorf("paid DKVS storage is not configured for the current network")
	}
	recordCount, err := normalizeAccountRecordCount(recordCount)
	if err != nil {
		return nil, err
	}
	amountPerBlock, err := accountAmountPerBlock(defaults, recordCount)
	if err != nil {
		return nil, err
	}
	fundingAmount, err := multiplyDecimal(amountPerBlock, accountPaidDefaultFundingBlocks)
	if err != nil {
		return nil, err
	}
	if payerWallet == nil || payerWallet.GetPubKey() == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	payer := PublicKeyToP2TRAddress_SatsNet(payerWallet.GetPubKey())
	if strings.TrimSpace(payer) == "" {
		return nil, fmt.Errorf("unable to derive AUTOPAY payer")
	}
	previous, err := p.accountAutopayFundingRecord(defaults, payer)
	if err != nil {
		return nil, err
	}
	state, err := p.accountAutopayState(defaults)
	if err != nil {
		if accountAutopayLogPending(previous) {
			return nil, &AccountAutopayPendingError{TransactionID: previous.TxID, Cause: err}
		}
		return nil, fmt.Errorf("check existing AUTOPAY storage: %w", err)
	}
	if p.accountRecoveryConfigured() && !accountAutopayOffer(state, defaults) {
		return nil, fmt.Errorf("AUTOPAY contract is unavailable for paid storage")
	}
	if accountAutopayLogPending(previous) {
		waiting, receiptErr := p.reconcileAccountAutopayReceipt(previous)
		if receiptErr != nil {
			return nil, receiptErr
		}
		if waiting {
			_, err := p.resumeAccountAutopayTransaction(previous, defaults, payer)
			return nil, err
		}
	}
	requiredBlobs, err := p.accountBlobRequirements()
	if err != nil {
		return nil, err
	}
	blobLimit := accountBlobTarget(state, payer, requiredBlobs)
	ready := accountAutopayStateReady(state, defaults, payer, amountPerBlock, requiredBlobs)
	if ready {
		return accountPaidStorageAuthorization(location, defaults, recordCount,
			amountPerBlock, fundingAmount, "", true, requiredBlobs, blobLimit), nil
	}
	transactionID, err := p.fundAccountAutopayWithWallet(defaults, amountPerBlock, fundingAmount, blobLimit, payerWallet)
	if err != nil {
		return nil, err
	}
	return accountPaidStorageAuthorization(location, defaults, recordCount,
		amountPerBlock, fundingAmount, transactionID, false, requiredBlobs, blobLimit), nil
}

func (p *Manager) FundAccountAutopay(confirmed AccountAutopayFundingStatus) (*AccountAutopayFundingResult, error) {
	// Exclude paid setup/recharge before the first lookup, including preparation
	// without a transaction ID. Preserve any separately confirmed storage grant.
	finish, err := p.beginAccountAutopayFunding()
	if err != nil {
		return nil, err
	}
	defer finish()
	status, err := p.GetAccountAutopayFundingStatus()
	if err != nil {
		return nil, err
	}
	defaults := dkvsindexer.NetworkDefaultsForParams(GetChainParam_SatsNet())
	amountPerBlock := status.EffectiveAmountPerBlock
	fundingAmount := status.RecommendedFundingAmount
	if status.FundingPending {
		if confirmed.FundingTransactionID != status.FundingTransactionID ||
			confirmed.EffectiveBlobKeyLimit != status.EffectiveBlobKeyLimit {
			return nil, ErrAccountAutopayFundingQuoteChanged
		}
		root, err := p.accountManagementRootWallet()
		if err != nil {
			return nil, err
		}
		payer := PublicKeyToP2TRAddress_SatsNet(root.GetPubKey())
		record, err := p.accountAutopayFundingRecord(defaults, payer)
		if err != nil {
			return nil, err
		}
		if !accountAutopayLogPending(record) || record.TxID != confirmed.FundingTransactionID {
			return nil, ErrAccountAutopayFundingQuoteChanged
		}
		blobLimit, err := accountFundingBlobLimit(record)
		if err != nil {
			return nil, err
		}
		txid, resumeErr := p.resumeAccountAutopayTransaction(record, defaults, payer)
		var pending *AccountAutopayPendingError
		if !errors.As(resumeErr, &pending) {
			return nil, resumeErr
		}
		return &AccountAutopayFundingResult{TransactionID: txid,
			ContractAddress: defaults.AutopayContract, FeeAsset: defaults.AutopayFeeAssetName,
			BlobKeyLimit:   blobLimit,
			AmountPerBlock: record.Parameters["amount_per_block"], FundingAmount: record.Parameters["amount"],
			FundingBlocks: accountPaidDefaultFundingBlocks, Pending: true}, nil
	}
	if !status.Required {
		return nil, fmt.Errorf("current account does not use paid DKVS storage")
	}
	if !status.CanFund {
		return nil, fmt.Errorf("AUTOPAY cannot be funded: %s", status.Message)
	}
	// Re-read the contract, then use exactly the economic parameters the user
	// confirmed. Height/balance changes alone do not invalidate the quotation.
	if confirmed.Payer != status.Payer || confirmed.ContractAddress != status.ContractAddress ||
		confirmed.FeeAsset != status.FeeAsset || confirmed.EffectiveAmountPerBlock != amountPerBlock ||
		confirmed.EffectiveBlobKeyLimit != status.EffectiveBlobKeyLimit ||
		confirmed.RecommendedFundingAmount != fundingAmount || confirmed.RecommendedFundingBlocks != status.RecommendedFundingBlocks {
		return nil, ErrAccountAutopayFundingQuoteChanged
	}
	root, err := p.accountManagementRootWallet()
	if err != nil {
		return nil, err
	}
	transactionID, err := p.fundAccountAutopayWithWallet(defaults, amountPerBlock, fundingAmount, status.EffectiveBlobKeyLimit, root)
	var pending *AccountAutopayPendingError
	if err != nil && !errors.As(err, &pending) {
		return nil, err
	}
	if p.dkvs != nil {
		p.dkvs.wakeSync()
	}
	return &AccountAutopayFundingResult{
		TransactionID: transactionID, ContractAddress: defaults.AutopayContract,
		FeeAsset: defaults.AutopayFeeAssetName, AmountPerBlock: amountPerBlock,
		BlobKeyLimit:  status.EffectiveBlobKeyLimit,
		FundingAmount: fundingAmount, FundingBlocks: accountPaidDefaultFundingBlocks, Pending: pending != nil,
	}, nil
}

func (p *Manager) fundAccountAutopayWithWallet(defaults dkvsindexer.NetworkDefaults,
	amountPerBlock, fundingAmount string, blobLimit uint32, payerWallet common.Wallet) (string, error) {
	payer := PublicKeyToP2TRAddress_SatsNet(payerWallet.GetPubKey())
	existing, err := p.accountAutopayFundingRecord(defaults, payer)
	if err != nil {
		return "", err
	}
	if accountAutopayLogPending(existing) {
		state, err := p.accountAutopayState(defaults)
		if err != nil {
			return existing.TxID, &AccountAutopayPendingError{TransactionID: existing.TxID, Cause: err}
		}
		waiting, err := p.reconcileAccountAutopayReceipt(existing)
		if err != nil {
			return existing.TxID, err
		}
		if waiting {
			return existing.TxID, &AccountAutopayPendingError{TransactionID: existing.TxID}
		}
		if accountAutopayStateReady(state, defaults, payer, amountPerBlock, blobLimit) {
			return existing.TxID, nil
		}
	}
	state, err := p.accountAutopayState(defaults)
	if err != nil {
		return "", err
	}
	if blobLimit == 0 || accountBlobLimit(state, payer) > blobLimit {
		return "", ErrAccountAutopayFundingQuoteChanged
	}
	param := contractcommon.TemplateAutopayConfigInvokeParam{AmountPerBlock: amountPerBlock, BlobKeyLimit: blobLimit}
	encodedParam, err := param.Encode()
	if err != nil {
		return "", err
	}
	record, err := p.BeginOperationLog(OperationLogCreate{
		Category: "account", Action: "account_autopay_fund", Title: "充值 AUTOPAY",
		Summary: "准备充值账户存储 AUTOPAY",
		Parameters: map[string]string{"network": _chain, "payer": payer,
			"contract": defaults.AutopayContract, "asset": defaults.AutopayFeeAssetName,
			"amount_per_block": amountPerBlock, "amount": fundingAmount,
			"blob_key_limit": strconv.FormatUint(uint64(blobLimit), 10)},
	})
	if err != nil {
		return "", fmt.Errorf("record AUTOPAY funding before submission: %w", err)
	}
	result, err := p.invokeTemplateContractWithWallet(&ContractInvokeRequest{
		ContractType: ContractTypeTemplate, SubType: contractcommon.TemplateAutopay,
		ContractAddress: defaults.AutopayContract, Action: contractcommon.TemplateInvokeAPIConfig,
		Param: base64.StdEncoding.EncodeToString(encodedParam), ParamEncoding: "base64",
		Assets: []ContractFundingAsset{{AssetName: defaults.AutopayFeeAssetName, Amount: fundingAmount}},
	}, payerWallet, record.ID)
	if err != nil {
		if result != nil && result.TxID != "" {
			return result.TxID, &AccountAutopayPendingError{TransactionID: result.TxID, Cause: err}
		}
		_, logErr := p.UpdateOperationLog(record.ID, OperationLogUpdate{Status: OperationLogFailed,
			Message: "AUTOPAY 充值未提交", Details: map[string]string{"error": err.Error()}})
		return "", errors.Join(err, logErr)
	}
	// Existing service readiness cannot confirm a new renewal. Reconcile the
	// exact transaction persisted by the invoke path before reporting success.
	record, err = p.operationLogManager().Get(record.ID)
	if err != nil {
		return result.TxID, &AccountAutopayPendingError{TransactionID: result.TxID, Cause: err}
	}
	waiting, err := p.reconcileAccountAutopayReceipt(record)
	if err != nil {
		return result.TxID, err
	}
	if waiting {
		return result.TxID, &AccountAutopayPendingError{TransactionID: result.TxID}
	}
	if err := p.waitForAccountAutopayReady(defaults, amountPerBlock, payer, blobLimit); err != nil {
		return result.TxID, &AccountAutopayPendingError{TransactionID: result.TxID, Cause: err}
	}
	return result.TxID, nil
}

func accountPaidStorageAuthorization(location AccountIndexerLocation,
	defaults dkvsindexer.NetworkDefaults, recordCount uint64, amountPerBlock,
	fundingAmount, transactionID string, reused bool, requiredBlobs, blobLimit uint32) *AccountStorageAuthorization {

	description := "AUTOPAY 首次区块支付已确认。"
	if reused {
		description = "已复用当前钱包有效的 AUTOPAY 付费存储。"
	}
	return &AccountStorageAuthorization{
		ID: AccountStoragePaid, Mode: AccountStoragePaid,
		RecordOptions: dkvsindexer.RecordOptions{Seq: 1},
		Autopay:       &DKVSAutopayOptions{AddressParams: GetChainParam_SatsNet(), PoolContract: defaults.AutopayContract},
		Summary: AccountStorageOption{ID: AccountStoragePaid, Mode: AccountStoragePaid, Available: true,
			Title: "付费保存", Description: description,
			FeeAsset: defaults.AutopayFeeAssetName, EstimatedCost: fundingAmount,
			RecordCount: recordCount, DefaultRecordCount: accountDefaultRecordCount,
			RequiredBlobKeys: requiredBlobs, BlobKeyLimit: blobLimit,
			FullRecordFee:         defaults.FullRecordFeePerBlock,
			MinimumAmountPerBlock: defaults.AutopayMinAmountPerBlock, AmountPerBlock: amountPerBlock,
			RecommendedRetention: "持续支付期间全网保存", ContractAddress: defaults.AutopayContract},
		TransactionID: transactionID, Location: location,
	}
}

func accountPaidStorageAuthorizationFromState(location AccountIndexerLocation,
	defaults dkvsindexer.NetworkDefaults, recordCount uint64, payer string,
	state *dkvsindexer.AutopayContractState, requiredBlobs uint32) (*AccountStorageAuthorization, error) {

	recordCount, err := normalizeAccountRecordCount(recordCount)
	if err != nil {
		return nil, err
	}
	amountPerBlock, err := accountAmountPerBlock(defaults, recordCount)
	if err != nil {
		return nil, err
	}
	if !accountAutopayStateReady(state, defaults, payer, amountPerBlock, requiredBlobs) {
		return nil, ErrAccountPaidStorageNotReusable
	}
	fundingAmount, err := multiplyDecimal(amountPerBlock, accountPaidDefaultFundingBlocks)
	if err != nil {
		return nil, err
	}
	return accountPaidStorageAuthorization(location, defaults, recordCount,
		amountPerBlock, fundingAmount, "", true, requiredBlobs, accountBlobLimit(state, payer)), nil
}

// ReusePaidAccountStorage is intentionally non-funding. It may rebuild an
// in-memory authorization only when the existing AUTOPAY delegate already
// satisfies the requested record capacity. Callers that need funding must go
// through ConfirmAccountStorage after a fresh explicit user confirmation.
func (p *Manager) ReusePaidAccountStorage(recordCount uint64) (*AccountStorageAuthorization, error) {
	if p == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	session, err := p.beginAccountStoragePreparation()
	if err != nil {
		return nil, err
	}
	defer p.abandonAccountStoragePreparation(session)
	location := session.Authorization.Location
	defaults := dkvsindexer.NetworkDefaultsForParams(GetChainParam_SatsNet())
	if !defaults.Enabled || strings.TrimSpace(defaults.AutopayContract) == "" {
		return nil, ErrAccountPaidStorageNotReusable
	}
	root, err := p.accountManagementRootWallet()
	if err != nil {
		return nil, err
	}
	if root == nil || root.GetPubKey() == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	payer := PublicKeyToP2TRAddress_SatsNet(root.GetPubKey())
	if strings.TrimSpace(payer) == "" {
		return nil, fmt.Errorf("unable to derive AUTOPAY payer")
	}
	state, err := p.accountAutopayState(defaults)
	if err != nil {
		return nil, err
	}
	requiredBlobs, err := p.accountBlobRequirements()
	if err != nil {
		return nil, err
	}
	authorization, err := accountPaidStorageAuthorizationFromState(location, defaults, recordCount, payer, state, requiredBlobs)
	if err != nil {
		return nil, err
	}
	return p.finishAccountStoragePreparation(session, authorization)
}

// Capture the authorized root and endpoint under the existing local scope gate,
// then establish its binding without holding that gate across network work.
func (p *Manager) boundAccountStorageWriter(auth AccountStorageAuthorization) (*dkvsStore, common.Wallet, error) {
	var store *dkvsStore
	var root common.Wallet
	var accountID string
	var coreID string
	var resumeWrite bool
	err := p.withAccountLocalState(false, func() error {
		location, err := p.AccountIndexerLocation()
		if err != nil {
			return err
		}
		if location != auth.Location {
			return dkvsindexer.ErrEndpointMismatch
		}
		if err := p.CheckAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
			return err
		}
		root, err = p.accountManagementRootWallet()
		if err != nil {
			return err
		}
		accountID, err = dkvsAccountID(root)
		if err != nil {
			return err
		}
		coreID, err = p.currentCoreNodeID()
		if err != nil {
			return err
		}
		store, err = p.accountDKVSStoreForLocation(location)
		if err != nil {
			return err
		}
		resumeWrite = store.manager.scopeReady(store.manager.sessionKey(store.client, "read")) &&
			!store.manager.scopeReady(store.manager.sessionKey(store.client, "write"))
		if resumeWrite {
			return nil // The authorized read below will recheck write eligibility.
		}
		p.mutex.RLock()
		defer p.mutex.RUnlock()
		return p.requireAccountManagedWriteLocked()
	})
	if err != nil {
		return nil, nil, err
	}
	validate := func(requireWrite bool) error {
		return p.withAccountLocalState(false, func() error {
			location, err := p.AccountIndexerLocation()
			if err != nil {
				return err
			}
			if location != auth.Location {
				return dkvsindexer.ErrEndpointMismatch
			}
			current, err := p.accountManagementRootWallet()
			if err != nil {
				return err
			}
			currentID, err := dkvsAccountID(current)
			if err != nil {
				return err
			}
			if currentID != accountID {
				return errAccountSnapshotChanged
			}
			currentCore, err := p.currentCoreNodeID()
			if err != nil {
				return err
			}
			if currentCore != coreID {
				return dkvsindexer.ErrEndpointMismatch
			}
			if resumeWrite {
				pending, err := p.PendingAccountStorageAuthorization()
				if err != nil {
					return err
				}
				if auth.ID == "" || pending.ID != auth.ID {
					return ErrAccountStorageAuthorizationMissing
				}
			}
			if requireWrite {
				p.mutex.RLock()
				writeErr := p.requireAccountManagedWriteLocked()
				p.mutex.RUnlock()
				if writeErr != nil {
					return writeErr
				}
			}
			return p.CheckAccountRestore("wallets", AccountManagedDataGlobalScope)
		})
	}
	if resumeWrite {
		if err := validate(false); err != nil {
			return nil, nil, err
		}
	}
	// Preparation registers the binding prefix. Even that local side effect
	// must follow validation of the original grant when reopening a session.
	bind, err := p.prepareAccountCoreNodeBinding(root, store)
	if err != nil {
		return nil, nil, err
	}
	if resumeWrite {
		// An explicit, still-authorized retry may reopen this node's session.
		// Receiving verifies the registered prefixes without rediscovering the
		// root account, replaying the outbox or starting an inactive worker.
		if err := store.manager.ensureCurrentSubscription(store.client); err != nil {
			return nil, nil, err
		}
	}
	if err := validate(true); err != nil {
		return nil, nil, err
	}
	if err := bind(); err != nil {
		return nil, nil, err
	}
	if err := validate(resumeWrite); err != nil {
		return nil, nil, err
	}
	return store, root, nil
}

func (p *Manager) NewAccountRepositoryForStorage(auth AccountStorageAuthorization) (account.Repository, error) {
	store, root, err := p.boundAccountStorageWriter(auth)
	if err != nil {
		return nil, err
	}
	switch auth.Mode {
	case AccountStorageTemporary:
		return NewFreeLocalAccountDKVSRepository(store, root, auth.RecordOptions)
	case AccountStoragePaid:
		if auth.Autopay == nil {
			return nil, fmt.Errorf("missing account AUTOPAY authorization")
		}
		return newAccountDKVSRepository(store, root, *auth.Autopay, auth.RecordOptions)
	default:
		return nil, fmt.Errorf("unsupported account storage mode %q", auth.Mode)
	}
}

func metadataMap(values []AccountWalletMetadataInput) map[int64]AccountWalletMetadata {
	result := make(map[int64]AccountWalletMetadata, len(values))
	for _, value := range values {
		result[value.ID] = AccountWalletMetadata{Name: strings.TrimSpace(value.Name), SubAccountDIDs: value.SubAccounts}
	}
	return result
}

func clearAccountBackup(value *account.Backup) {
	if value == nil {
		return
	}
	for index := range value.Wallets {
		zeroBytes(value.Wallets[index].Secret)
		value.Wallets[index].Secret = nil
	}
}

type preparedAccountRestore struct {
	copies            []*accountLocalKV
	wallets           map[int64]*WalletInfo
	status            *Status
	results           []RestoredWalletResult
	generation        uint64
	l1PublicationBase uint64
}

func cloneStatusForAccountRestore(value *Status) *Status {
	if value == nil {
		return newDefaultStatus()
	}
	value.RLock()
	defer value.RUnlock()
	return &Status{
		SoftwareVer: value.SoftwareVer, DBver: value.DBver,
		TotalWallet: value.TotalWallet, CurrentWallet: value.CurrentWallet,
		CurrentAccount: value.CurrentAccount, CurrentChain: value.CurrentChain,
		SyncHeight: value.SyncHeight, SyncHeightL1: value.SyncHeightL1,
		SyncHeightL2:     value.SyncHeightL2,
		BlockHashMapL1:   cloneIntStringMap(value.BlockHashMapL1),
		BlockHashMapL2:   cloneIntStringMap(value.BlockHashMapL2),
		L1BranchRecovery: cloneL1BranchRecovery(value.L1BranchRecovery),
		L1PendingEffects: cloneL1ApplyObligation(value.L1PendingEffects),
		MaxFeeRateL1:     value.MaxFeeRateL1, HasStaked: value.HasStaked,
		ContractSubAccountIndex: value.ContractSubAccountIndex,
	}
}

// Restore can prepare wallet metadata before the L1 consumer publishes or
// acknowledges an RGB effect. The prepared catalog is not permission to
// overwrite that consumer's local checkpoint. Caller owns Manager.mutex.
func (p *Manager) preserveCoreL1RestoreStatus(next *Status, publicationBase uint64) {
	if !p.IsServerMode() || p.status == nil || next == nil || p.status == next {
		return
	}
	p.status.RLock()
	defer p.status.RUnlock()
	if next.CurrentChain != p.status.CurrentChain {
		return
	}
	if p.status.L1PendingEffects == nil && next.L1PendingEffects == nil &&
		p.status.L1BranchRecovery == nil && next.L1BranchRecovery == nil &&
		publicationBase == p.l1CarrierPublicationGeneration.Load() {
		return
	}
	next.SyncHeightL1 = p.status.SyncHeightL1
	next.BlockHashMapL1 = cloneIntStringMap(p.status.BlockHashMapL1)
	next.L1PendingEffects = cloneL1ApplyObligation(p.status.L1PendingEffects)
	next.L1BranchRecovery = cloneL1BranchRecovery(p.status.L1BranchRecovery)
}

// prepareAccountRestoreLocked captures the live precondition under a short
// lock, then performs mnemonic validation and encryption without manager locks.
func (p *Manager) prepareAccountRestoreLocked(value account.Backup, password string) (*preparedAccountRestore, error) {
	return p.prepareAccountRestoreWithRootLocked(value, password, "")
}

func (p *Manager) prepareAccountRestoreWithRootLocked(value account.Backup, password,
	allowedRootFingerprint string) (*preparedAccountRestore, error) {

	backup, err := account.NormalizeBackup(value)
	if err != nil {
		return nil, err
	}
	var importedRootID int64
	importedRootFound := false
	p.mutex.Lock()
	if allowedRootFingerprint != "" && len(p.walletInfoMap) == 1 &&
		(p.accountProfile == nil || p.replaceableImportedRootProfileLocked(allowedRootFingerprint)) {
		for _, info := range p.walletInfoMap {
			if info != nil && info.Wallet != nil && info.Type == WALLET_TYPE_MNEMONIC && info.Accounts == 1 &&
				walletFingerprint(info.Wallet) == allowedRootFingerprint {
				importedRootID = info.Id
				importedRootFound = true
			}
		}
	}
	if (len(p.walletInfoMap) != 0 || p.wallet != nil) && !importedRootFound {
		p.mutex.Unlock()
		return nil, fmt.Errorf("account restore requires an empty wallet database")
	}
	status := cloneStatusForAccountRestore(p.status)
	generation := p.accountGeneration
	publication := p.l1CarrierPublicationGeneration.Load()
	p.mutex.Unlock()
	prepared := &preparedAccountRestore{
		wallets: make(map[int64]*WalletInfo, len(backup.Wallets)),
		results: make([]RestoredWalletResult, 0, len(backup.Wallets)),
		status:  status, generation: generation, l1PublicationBase: publication,
	}
	fingerprints := make(map[string]struct{}, len(backup.Wallets))
	for _, item := range backup.Wallets {
		walletValue, typ, localSecret, err := accountWalletMaterial(item.Type, item.Secret)
		if err != nil {
			return nil, fmt.Errorf("restore wallet %q: invalid material", item.Name)
		}
		defer zeroBytes(localSecret)
		fingerprint := walletFingerprint(walletValue)
		if _, exists := fingerprints[fingerprint]; exists {
			return nil, fmt.Errorf("restore wallet %q: duplicate wallet identity", item.Name)
		}
		fingerprints[fingerprint] = struct{}{}
		if importedRootFound && fingerprint == allowedRootFingerprint {
			walletValue.id = importedRootID
		}
		id := walletValue.GetId()
		if _, exists := prepared.wallets[id]; exists {
			return nil, fmt.Errorf("restore wallet %q: duplicate wallet id", item.Name)
		}
		info := &WalletInfo{WalletInDB: WalletInDB{
			Id: id, Accounts: int(item.AccountCount), Type: typ, Name: item.Name,
			AccountNames: make(map[uint32]string, len(item.SubAccounts)),
			AccountDIDs:  make(map[uint32]string, len(item.SubAccounts)),
		}, Wallet: walletValue}
		for _, sub := range item.SubAccounts {
			info.AccountNames[sub.Index] = sub.Name
			info.AccountDIDs[sub.Index] = sub.DID
		}
		info.SPEnabled = make(map[uint32]bool, len(item.SPEnabled))
		for _, index := range item.SPEnabled {
			info.SPEnabled[index] = true
		}
		key, err := p.newSnaclKey(password)
		if err != nil {
			return nil, fmt.Errorf("derive restored wallet key %q: %w", item.Name, err)
		}
		ciphertext, err := key.Encrypt(localSecret)
		if err != nil {
			return nil, fmt.Errorf("encrypt restored wallet %q: %w", item.Name, err)
		}
		info.Mnemonic = ciphertext
		info.Salt = key.Marshal()
		accounts := make([]RestoredSubAccountResult, 0, len(item.SubAccounts))
		for _, sub := range item.SubAccounts {
			pubKey := walletValue.GetPubKeyByIndex(sub.Index)
			pubKeyHex := ""
			accountID := ""
			if pubKey != nil {
				compressed := pubKey.SerializeCompressed()
				pubKeyHex = fmt.Sprintf("%x", compressed)
				accountID, _ = dkvsindexer.CanonicalAccountID(compressed)
			}
			accounts = append(accounts, RestoredSubAccountResult{
				Index: sub.Index, DID: sub.DID,
				Address: walletValue.GetAddressByIndex(sub.Index), PubKey: pubKeyHex,
				AccountID: accountID,
			})
		}
		prepared.wallets[id] = info
		prepared.results = append(prepared.results, RestoredWalletResult{
			ID: id, Type: item.Type, Name: item.Name, Fingerprint: walletFingerprint(walletValue), Accounts: accounts,
		})
	}
	sort.Slice(prepared.results, func(i, j int) bool { return prepared.results[i].ID < prepared.results[j].ID })
	if len(prepared.results) == 0 {
		return nil, fmt.Errorf("account restore produced no wallets")
	}
	prepared.status.TotalWallet = len(prepared.wallets)
	prepared.status.CurrentWallet = prepared.results[0].ID
	prepared.status.CurrentAccount = 0
	if prepared.status.SoftwareVer == "" {
		prepared.status.SoftwareVer = SOFTWARE_VERSION
	}
	if prepared.status.DBver == "" {
		prepared.status.DBver = DB_VERSION
	}
	if prepared.status.CurrentChain == "" {
		prepared.status.CurrentChain = _chain
	}
	normalizeStatus(prepared.status)
	return prepared, nil
}

func (p *Manager) replaceableImportedRootProfileLocked(rootFingerprint string) bool {
	profile := p.accountProfile
	if profile == nil {
		return true
	}
	// Only an untouched root import can be replaced. The module rows below
	// distinguish local edits and confirmed remote data.
	if profile.RecoveryConfigured || profile.ManagedEntered || profile.Activation != nil ||
		profile.InitialBackupPending || profile.RootFingerprint != rootFingerprint ||
		profile.StorageMode != AccountStorageTemporary ||
		len(profile.Pending) != 0 || len(p.walletInfoMap) != 1 {
		return false
	}
	root, err := p.accountManagementRootWalletLocked()
	if err != nil || root.Type != WALLET_TYPE_MNEMONIC || root.Accounts != 1 {
		return false
	}
	accountID, err := dkvsAccountID(cloneWalletAtAccountZero(root.Wallet))
	if err != nil || accountID != profile.AccountID {
		return false
	}
	for _, enabled := range root.SPEnabled {
		if enabled {
			return false
		}
	}
	values, err := p.listAccountLocal(accountID)
	if err != nil {
		return false
	}
	for _, value := range values {
		// A staged module or a confirmed account KV is more than an untouched
		// root import. Keep its data rather than replacing this local catalog.
		if value.Provider != "account" || value.Baseline != nil || value.Confirmed != 0 {
			return false
		}
	}
	return true
}

// persistPreparedAccountRestoreLocked is the only commit point for account
// recovery. Wallet records, status and optional management profile become
// visible together; manager memory is updated only after a successful Flush.
func (p *Manager) persistPreparedAccountRestoreLocked(prepared *preparedAccountRestore,
	profile *accountManagementProfile, beforeCommit func() error) error {
	if err := p.accountDBFailure(); err != nil {
		return err
	}
	if prepared == nil || len(prepared.wallets) == 0 || prepared.status == nil {
		return fmt.Errorf("invalid prepared account restore")
	}
	if p.accountGeneration != prepared.generation {
		return errAccountSnapshotChanged
	}
	batch, err := p.newImportBatch(beforeCommit != nil)
	if err != nil {
		return err
	}
	if batch == nil {
		return fmt.Errorf("create account restore batch")
	}
	defer batch.Close()
	for id, info := range prepared.wallets {
		encoded, err := EncodeToBytes(&info.WalletInDB)
		if err != nil {
			return err
		}
		if err := batch.Put([]byte(getWalletDBKey(id)), encoded); err != nil {
			return p.stopAccountDB(accountDBWriteError(err))
		}
	}
	p.preserveCoreL1RestoreStatus(prepared.status, prepared.l1PublicationBase)
	statusBytes, err := encodeStatusToBytes(prepared.status)
	if err != nil {
		return err
	}
	if err := batch.Put([]byte(DB_KEY_STATUS), statusBytes); err != nil {
		return p.stopAccountDB(accountDBWriteError(err))
	}
	if profile != nil {
		profileBytes, err := EncodeToBytes(profile)
		if err != nil {
			return err
		}
		if err := batch.Put(accountManagementProfileKey(), profileBytes); err != nil {
			return p.stopAccountDB(accountDBWriteError(err))
		}
	}
	for _, copy := range prepared.copies {
		if err := p.writeAccountLocal(batch, copy); err != nil {
			return p.stopAccountDB(err)
		}
	}
	if beforeCommit != nil {
		if err := beforeCommit(); err != nil {
			return err
		}
	}
	if err := batch.Flush(); err != nil {
		return p.stopAccountDB(accountDBWriteError(err))
	}
	p.clearRGBDirectPreviews()
	p.walletInfoMap = prepared.wallets
	if p.status == nil {
		p.status = prepared.status
	} else {
		applyStatusSnapshot(p.status, prepared.status)
	}
	p.clearLuckyMiner()
	p.wallet = prepared.wallets[p.status.CurrentWallet].Wallet
	p.wallet.SetSubAccount(0)
	p.accountProfile = profile
	p.bumpAccountGenerationLocked()
	return nil
}

func (p *Manager) AccountPreflight(password string, metadata []AccountWalletMetadataInput) (*AccountPreflightResult, error) {
	backup, err := p.ExportAccountBackup(password, metadataMap(metadata))
	if err != nil {
		return nil, err
	}
	defer clearAccountBackup(&backup)
	root, err := p.accountManagementRootWallet()
	if err != nil {
		return nil, err
	}
	accountID, err := dkvsAccountID(root)
	if err != nil {
		return nil, err
	}
	location, err := p.AccountIndexerLocation()
	if err != nil {
		return nil, err
	}
	locator := account.Locator{Version: account.Version, AccountID: accountID,
		PackageID: "00000000000000000000000000000000", RecoveryMode: account.RecoveryMode2Of3}
	return &AccountPreflightResult{AccountID: accountID, Wallets: account.SummarizeBackup(locator, backup).Wallets, Location: location}, nil
}

func (p *Manager) ExportAccountBackupForPWA(password string, metadata []AccountWalletMetadataInput) (account.Backup, error) {
	return p.ExportAccountBackup(password, metadataMap(metadata))
}

// CreateAccountRecoveryPackage builds recovery material from the one
// AccountSecret owned by the active account-management profile. It does not
// create, replace or expose that secret to callers.
func (p *Manager) CreateAccountRecoveryPackage(options account.CreateOptions) (*account.RecoveryPackage, error) {
	if p == nil {
		return nil, fmt.Errorf("wallet manager is unavailable")
	}
	var secret []byte
	err := p.withAccountLocalState(false, func() error {
		if err := p.CheckAccountRestore("wallets", AccountManagedDataGlobalScope); err != nil {
			return err
		}
		p.mutex.RLock()
		defer p.mutex.RUnlock()
		if p.accountProfile == nil || len(p.accountSecret) != 32 {
			return fmt.Errorf("account management is not initialized or unlocked")
		}
		if options.AccountID != p.accountProfile.AccountID {
			return fmt.Errorf("recovery package account does not match the active account")
		}
		if options.RecoveryMode == account.RecoveryMode2Of3 && strings.EqualFold(options.GuardianMailboxID, p.accountProfile.AccountID) {
			return fmt.Errorf("guardian must belong to an independent account")
		}
		secret = append([]byte(nil), p.accountSecret...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	defer zeroBytes(secret)
	pkg, err := account.NewManager(nil).CreateRecoveryPackage(options, secret)
	if err != nil {
		return nil, err
	}
	encoded, err := account.EncodeRecoveryPackageStorage(*pkg)
	if err != nil {
		return nil, err
	}
	key, err := dkvsindexer.AccountPersonalKey(options.AccountID, accountPackagePath(pkg.Envelope.Locator.PackageID))
	if err != nil {
		return nil, err
	}
	if err := p.saveAccountKV(options.AccountID, key, encoded); err != nil {
		return nil, err
	}
	return pkg, nil
}

func (p *Manager) PutGuardianCapsuleForStorage(auth AccountStorageAuthorization, mailboxID string,
	capsule account.GuardianShareCapsule) error {
	encoded, err := account.EncodeGuardianCapsuleStorage(capsule)
	if err != nil {
		return err
	}
	if len(encoded) > account.MaxRecoveryObjectSize {
		return fmt.Errorf("guardian capsule exceeds DKVS value limit")
	}
	key, err := dkvsindexer.MailShareKey(mailboxID, capsule.PackageID, capsule.ShareID)
	if err != nil {
		return err
	}
	store, root, err := p.boundAccountStorageWriter(auth)
	if err != nil {
		return err
	}
	mutation := dkvsValueMutation{
		Key: key, Value: encoded, Owner: root, Signature: dkvsSignatureAccount,
		Policy: dkvsStoragePolicy{
			TTL: auth.RecordOptions.TTL,
		},
	}
	switch auth.Mode {
	case AccountStorageTemporary:
		mutation.Policy.FreeLocal = true
	case AccountStoragePaid:
		if auth.Autopay == nil {
			return fmt.Errorf("missing account AUTOPAY authorization")
		}
		mutation.Policy.Autopay = auth.Autopay
	default:
		return fmt.Errorf("unsupported account storage mode %q", auth.Mode)
	}
	_, err = store.Put(mutation)
	return err
}

func (p *Manager) RestoreAccountBackupWithResult(value account.Backup, password string) ([]RestoredWalletResult, error) {
	var results []RestoredWalletResult
	for attempt := 0; attempt < 3; attempt++ {
		prepared, err := p.prepareAccountRestoreLocked(value, password)
		if err != nil {
			return nil, err
		}
		p.channelIdentityMu.Lock()
		releaseRGB11Scope := p.beginRGB11ScopeChange()
		p.mutex.Lock()
		err = p.persistPreparedAccountRestoreLocked(prepared, nil, nil)
		if err == nil {
			results = append([]RestoredWalletResult(nil), prepared.results...)
		}
		p.mutex.Unlock()
		releaseRGB11Scope()
		p.channelIdentityMu.Unlock()
		if errors.Is(err, errAccountSnapshotChanged) {
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}
	if len(results) == 0 {
		return nil, errAccountSnapshotChanged
	}
	// Scope selection and lock reconstruction may touch providers and disk. They
	// run after the short identity commit and without manager/account locks.
	_ = p.rgbManager.selectRGB11Scope()
	_ = p.rgbManager.rebuildRGB11Locks()
	if err := p.refreshDKVSRegistrations(); err != nil {
		Log.Warningf("refresh DKVS registrations after account restore failed: %v", err)
	}
	p.wakeChannelHeartbeat()
	return results, nil
}
