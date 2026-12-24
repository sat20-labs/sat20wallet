package wallet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/txscript"
	indexer "github.com/sat20-labs/indexer/common"
)

// A transient UI preview only. Nothing here creates a recovery choice,
// reserves coins, signs a transaction, or broadcasts. C2 revalidates again on explicit action.
type closedChannelRecoveryOptions struct {
	WalletID            int64    `json:"walletId"`
	AccountIndex        uint32   `json:"accountIndex"`
	ChannelID           string   `json:"channelId"`
	OldParentID         string   `json:"oldParentId"`
	HasLocalClosedState bool     `json:"hasLocalClosedState"`
	CanReopenExisting   bool     `json:"canReopenExisting"`
	CanWithdraw         bool     `json:"canWithdraw"`
	WithdrawReason      string   `json:"withdrawReason"`
	WithdrawFeeSats     int64    `json:"withdrawFeeSats"`
	WithdrawTxCount     int      `json:"withdrawTxCount"`
	WithdrawTxIDs       []string `json:"withdrawTxIds"`
	WithdrawPending     bool     `json:"withdrawPending"`
	WithdrawComplete    bool     `json:"withdrawComplete"`
}

func (p *Manager) PreviewClosedChannelRecovery(channelID string) (string, error) {
	review := channelID != ""
	w, err := p.captureWalletIdentity()
	if err != nil {
		return "", err
	}
	id := w.GetWalletId()
	if channelID == "" {
		channelID, err = p.channelIDForWallet(w)
		if err != nil {
			return "", err
		}
	}
	options := closedChannelRecoveryOptions{WalletID: id.Id, AccountIndex: id.SubAccountId, ChannelID: channelID,
		WithdrawReason: "No complete verified local withdrawal package is available; online rebuilding or the required local recovery material is needed."}
	result := func() (string, error) { raw, err := json.Marshal(options); return string(raw), err }
	if channelID == "" || p.db == nil {
		return result()
	}
	active := p.GetActiveChannelWithId(channelID)
	stored, err := p.LoadChannelInDB(channelID)
	missing := errors.Is(err, indexer.ErrKeyNotFound)
	if review && active == nil && (missing || err == nil && stored.Status == CS_CLOSED_FORCELY) {
		if saved := p.pendingReopen(w, channelID); saved != nil {
			if !missing && (stored.RemoteCommitment == nil || stored.RemoteCommitment.CommitTx == nil || stored.RemoteCommitment.CommitTx.TxID() != saved.Reopen.ParentID) {
				return "", fmt.Errorf("pending reopen belongs to a different closing parent")
			}
			if err := p.checkReopen(w, channelID, saved); err != nil {
				return "", err
			}
			if _, err := p.checkClosedTopup(w, saved); err != nil {
				return "", err
			}
			options.HasLocalClosedState = !missing
			options.OldParentID, options.CanReopenExisting = saved.Reopen.ParentID, true
			return result()
		}
	}
	if review && active == nil && missing {
		if err := p.rejectUnfinishedChannelLifecycleForWallet(channelID, w); err != nil {
			return "", err
		}
		info, err := p.peerReopen(w, channelID, "")
		if err != nil {
			return "", err
		}
		options.OldParentID = info.ParentID
		_, _, err = p.prepareClosedReopenFunding(channelID, NewFromOpenChannelFee(info.Fee), closedReopenExistingFundingOnly)
		if err != nil && !errors.Is(err, errClosedChannelFundingApprovalRequired) {
			return "", err
		}
		options.CanReopenExisting = err == nil
		return result()
	}
	if err != nil {
		options.WithdrawReason = "The local closed-channel state is unavailable; connect online to rebuild or restore the required local recovery material."
		return result()
	}
	if stored.Status == CS_CLOSED {
		options.WithdrawReason = "Channel closed cooperatively. Use normal open."
		return result()
	}
	remote := stored.RemoteCommitment
	if !stored.IsInitiator || stored.ChannelId != channelID || stored.LocalWalletId != w.GetId() ||
		stored.LocalChanCfg.WalletId != w.GetSubAccount() || stored.LocalChanCfg.PaymentKey == nil || !stored.LocalChanCfg.PaymentKey.IsEqual(w.GetPaymentPubKey()) || remote == nil || remote.CommitTx == nil {
		options.WithdrawReason = "This account has no matching local closed-channel recovery state."
		return result()
	}
	options.OldParentID = remote.CommitTx.TxID()
	options.HasLocalClosedState = stored.Status <= CS_CLOSED && active == nil
	recoveryContext, err := p.storedWithdrawal(stored)
	if err != nil {
		return "", err
	}
	options.WithdrawComplete = recoveryContext != nil && recoveryContext.Status == RS_CLOSED
	options.WithdrawPending = recoveryContext != nil && !options.WithdrawComplete
	if (stored.Status > CS_CLOSED || active != nil) && !options.WithdrawPending {
		options.WithdrawReason = "The channel is still active; an offline peer alone does not permit withdrawal."
		return result()
	}
	// The terminal DB write precedes publication to the live reservation map.
	// Offer a new choice only when the same lifecycle gate used at execution permits it.
	if !options.WithdrawPending {
		if err := p.rejectUnfinishedChannelLifecycleForWallet(channelID, w); err != nil {
			options.WithdrawReason = err.Error()
			return result()
		}
	}
	options.HasLocalClosedState = true
	if review && !options.WithdrawPending {
		_, _, err := p.prepareClosedReopenFunding(channelID, reopenFeeConfig(&Channel{ChannelInDB: *stored}), closedReopenExistingFundingOnly)
		if err != nil && !errors.Is(err, errClosedChannelFundingApprovalRequired) {
			return "", err
		}
		options.CanReopenExisting = err == nil
	}
	if options.WithdrawComplete {
		options.WithdrawReason = "The original withdrawal is already complete."
		return result()
	}
	plan, err := inspectClosedWithdrawal(stored)
	if err != nil {
		options.WithdrawReason = err.Error()
		return result()
	}
	if plan.adapter == nil && len(plan.history) == 0 && !closedWithdrawalUsesInputFacts(stored) && needsWithdrawalFacts(&Channel{ChannelInDB: *stored}) {
		options.WithdrawReason = "This unsupported or mixed-protocol withdrawal package is not supported by this action."
		return result()
	}
	p.mutex.RLock()
	manager := p.l1IndexerClient
	p.mutex.RUnlock()
	if manager == nil {
		options.WithdrawReason = "Bitcoin evidence is unavailable."
		return result()
	}
	manager.mutex.RLock()
	rpc := manager.active
	if rpc == nil && len(manager.indexers) > 0 {
		rpc = manager.indexers[0]
	}
	manager.mutex.RUnlock()
	if rpc == nil || !rpc.IsTxConfirmed(options.OldParentID) {
		options.WithdrawReason = "The exact server closing parent is not confirmed."
		return result()
	}
	height, err := rpc.GetTxHeight(options.OldParentID)
	if err != nil || height <= 0 {
		options.WithdrawReason = "The confirmed server closing height is unavailable."
		return result()
	}
	canonicalRaw, err := rpc.GetRawTx(options.OldParentID)
	if err != nil {
		options.WithdrawReason = "The canonical server closing parent is unavailable."
		return result()
	}
	parent, err := DecodeMsgTx(canonicalRaw)
	if err != nil || parent.TxID() != options.OldParentID {
		options.WithdrawReason = "The canonical closing parent does not match local state."
		return result()
	}
	material, err := p.prepareClosedWithdrawal(&Channel{ChannelInDB: *stored, manager: p, localWallet: w.Clone()}, parent, recoveryContext)
	if options.WithdrawPending && err == errCloseSettlementPending {
		options.WithdrawReason = ""
		return result()
	}
	if err != nil {
		if plan.adapter != nil || len(plan.history) != 0 {
			options.WithdrawReason = err.Error()
		}
		return result()
	}
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	AddTxOutputsToPrevFetcher(fetcher, parent)
	for i, tx := range material.PreTxs {
		if i != 0 {
			for _, input := range tx.TxIn {
				if input == nil || fetcher.FetchPrevOutput(input.PreviousOutPoint) == nil {
					options.WithdrawReason = "The local withdrawal package is missing an input dependency."
					return result()
				}
			}
			fee, err := VerifySignedTxV2(tx, fetcher)
			if err != nil {
				options.WithdrawReason = "The local withdrawal package is not completely signed or has invalid Bitcoin values."
				return result()
			}
			options.WithdrawFeeSats += fee
			options.WithdrawTxIDs = append(options.WithdrawTxIDs, tx.TxID())
		}
		AddTxOutputsToPrevFetcher(fetcher, tx)
	}
	p.channelIdentityMu.RLock()
	p.mutex.RLock()
	same := p.wallet != nil && p.wallet.GetWalletId() == id && p.wallet.GetPaymentPubKey() != nil && bytes.Equal(p.wallet.GetPaymentPubKey().SerializeCompressed(), w.GetPaymentPubKey().SerializeCompressed())
	p.mutex.RUnlock()
	p.channelIdentityMu.RUnlock()
	if !same {
		return "", fmt.Errorf("wallet account changed; discard this recovery preview")
	}
	options.WithdrawTxCount = len(options.WithdrawTxIDs)
	options.CanWithdraw = true
	options.WithdrawReason = ""
	return result()
}
