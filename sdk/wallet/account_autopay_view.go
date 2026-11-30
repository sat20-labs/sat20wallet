package wallet

import (
	"context"
	"time"

	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

type accountAutopayViewScope struct {
	operationAutopayLogKey
	accountID  string
	generation uint64
	paid       bool
}

type accountAutopayViewCache struct {
	scope   accountAutopayViewScope
	view    *PaymentView
	at      time.Time
	request uint64
}

func (p *Manager) accountAutopayViewScopeLocked() accountAutopayViewScope {
	if p.accountProfile == nil || !p.accountProfile.RecoveryConfigured || !p.accountDiscoveryUnlockedLocked() {
		return accountAutopayViewScope{}
	}
	info, err := p.accountManagementRootWalletLocked()
	if err != nil || info == nil {
		return accountAutopayViewScope{}
	}
	root := cloneWalletAtAccountZero(info.Wallet)
	if root == nil {
		return accountAutopayViewScope{}
	}
	defaults := dkvsindexer.NetworkDefaultsForParams(GetChainParam_SatsNet())
	return accountAutopayViewScope{
		operationAutopayLogKey: operationAutopayLogKey{_chain, PublicKeyToP2TRAddress_SatsNet(root.GetPubKey()), defaults.AutopayContract},
		accountID:              p.accountProfile.AccountID, generation: p.accountGeneration,
		paid: p.accountProfile.StorageMode == AccountStoragePaid,
	}
}

func cloneAccountPaymentView(v *PaymentView) *PaymentView {
	if v == nil {
		return nil
	}
	copy := *v
	if v.Quote != nil {
		q := *v.Quote
		copy.Quote = &q
	}
	return &copy
}

// Passive status reads neither query the contract nor reconcile a receipt.
func (p *Manager) localAccountAutopayView(status AccountManagementStatus) *PaymentView {
	p.mutex.RLock()
	scope := p.accountAutopayViewScopeLocked()
	cache := p.accountAutopayView
	p.mutex.RUnlock()
	if scope.accountID == "" || scope.accountID != status.AccountID {
		return nil
	}
	record, err := p.findAutopayLogForView(scope.contract, scope.payer)
	if err != nil {
		if scope.paid {
			return &PaymentView{Status: "error", ErrorCode: err.Error()}
		}
		return nil
	}
	pending := accountAutopayLogPending(record)
	if cache.scope == scope && cache.view != nil && time.Since(cache.at) < time.Minute &&
		(!pending || cache.view.Status == "pending" && cache.view.TxID == record.TxID) &&
		(cache.view.Status != "pending" || pending) {
		return cloneAccountPaymentView(cache.view)
	}
	if pending {
		return &PaymentView{Status: "pending", TxID: record.TxID}
	}
	if scope.paid || (record != nil && record.Status == OperationLogSucceeded) {
		return &PaymentView{Status: "unverified"}
	}
	return nil
}

// Explicit payment details and the pending-payment UI can refresh this view.
// Funding still revalidates against the original fresh quote path.
func (p *Manager) RefreshAccountAutopay(ctx context.Context) (*PaymentView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mutex.Lock()
	scope := p.accountAutopayViewScopeLocked()
	p.accountAutopayView.request++
	request := p.accountAutopayView.request
	p.mutex.Unlock()
	if scope.accountID == "" {
		return nil, errAccountSnapshotChanged
	}
	status, err := p.accountAutopayFundingStatus(true, func(record *OperationLogRecord) (bool, error) {
		return p.reconcileAccountAutopayReceiptWith(record, func(record *OperationLogRecord, update OperationLogUpdate) error {
			p.mutex.RLock()
			defer p.mutex.RUnlock()
			if ctx.Err() != nil || p.accountAutopayViewScopeLocked() != scope || p.accountAutopayView.request != request ||
				record.Parameters["network"] != scope.network || record.Parameters["payer"] != scope.payer ||
				record.Parameters["contract"] != scope.contract {
				return errAccountSnapshotChanged
			}
			return p.finishAccountAutopayReceipt(record, update)
		})
	})
	var view *PaymentView
	if err == nil && status.Required {
		view = p.paymentView(status)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.accountAutopayViewScopeLocked() != scope || p.accountAutopayView.request != request {
		return nil, errAccountSnapshotChanged
	}
	p.accountAutopayView = accountAutopayViewCache{scope: scope, view: cloneAccountPaymentView(view), at: time.Now(), request: request}
	return view, err
}
