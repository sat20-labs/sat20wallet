package wallet

import (
	"bytes"
	"errors"
	"fmt"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// WithdrawClosedChannel is an explicit client choice, not the default reaction
// to a missing peer or an uncertain reopen. It needs the client's own complete
// signed package and the exact confirmed server commitment. No peer signing or
// server-side closed snapshot is requested.
func (p *Manager) WithdrawClosedChannel(channelID string) (int64, error) {
	return p.withdrawClosedChannelExactParent(channelID, "")
}

// The PWA confirms the exact parent it previewed, never a newer close under
// the same channel address. All ordinary C2 checks remain in the shared body.
func (p *Manager) WithdrawClosedChannelExact(channelID, expectedParentID string) (int64, error) {
	if expectedParentID == "" {
		return 0, fmt.Errorf("the reviewed server closing parent is required")
	}
	return p.withdrawClosedChannelExactParent(channelID, expectedParentID)
}

func (p *Manager) withdrawClosedChannelExactParent(channelID, expectedParentID string) (int64, error) {
	if gateErr := p.CheckAccountWrite("wallets", AccountManagedDataGlobalScope); gateErr != nil {
		return 0, gateErr
	}

	if !p.closedSpendMu.TryLock() {
		return 0, fmt.Errorf("closed channel operation in progress")
	}
	defer p.closedSpendMu.Unlock()
	p.channelIdentityMu.RLock()
	p.mutex.RLock()
	if p.wallet == nil {
		p.mutex.RUnlock()
		p.channelIdentityMu.RUnlock()
		return 0, fmt.Errorf("wallet is not created/unlocked")
	}
	w := p.wallet.Clone()
	p.mutex.RUnlock()
	p.channelIdentityMu.RUnlock()
	if channelID == "" {
		return 0, fmt.Errorf("closed channel id is required")
	}
	raw, err := p.db.Read([]byte(GetChannelKey(channelID)))
	if err != nil {
		return 0, err
	}
	var stored ChannelInDB
	if err := decodeLocalSTPChan(p.db, raw, &stored); err != nil {
		return 0, err
	}
	remote := stored.RemoteCommitment
	plan, err := inspectClosedWithdrawal(&stored)
	if err != nil {
		return 0, err
	}
	if !stored.IsInitiator || stored.ChannelId != channelID || stored.LocalWalletId != w.GetId() || stored.LocalChanCfg.WalletId != w.GetSubAccount() || stored.LocalChanCfg.PaymentKey == nil || !stored.LocalChanCfg.PaymentKey.IsEqual(w.GetPaymentPubKey()) || remote == nil || remote.CommitTx == nil || len(remote.Others) == 0 && plan.adapter == nil {
		return 0, fmt.Errorf("this account has no stored server Other recovery package")
	}
	parentID := remote.CommitTx.TxID()
	if expectedParentID != "" && parentID != expectedParentID {
		return 0, fmt.Errorf("the reviewed closing parent or closed-channel state changed; review again")
	}
	previous, err := p.storedWithdrawal(&stored)
	if err != nil {
		return 0, err
	}
	if previous != nil {
		if previous.Status == RS_CLOSED {
			return previous.Id, nil
		}
		return previous.Id, p.retryClosedChannelWithdrawal(previous.Id, w)
	}
	if err := p.rejectUnfinishedChannelLifecycleForWallet(channelID, w); err != nil {
		return 0, err
	}
	if p.GetIndexerRPCClient() == nil || !p.GetIndexerRPCClient().IsTxConfirmed(parentID) {
		return 0, fmt.Errorf("stored server main commitment is awaiting confirmation")
	}
	canonicalRaw, err := p.GetIndexerRPCClient().GetRawTx(parentID)
	if err != nil {
		return 0, err
	}
	actual, err := DecodeMsgTx(canonicalRaw)
	if err != nil || actual.TxID() != parentID {
		return 0, fmt.Errorf("confirmed server main transaction is unavailable")
	}
	channel := &Channel{ChannelInDB: stored, manager: p, localWallet: w.Clone()}
	preparation := &ClosingDataInDB{}
	material, err := p.prepareClosedWithdrawal(channel, actual, preparation)
	if err != nil {
		return 0, err
	}
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	AddTxOutputsToPrevFetcher(fetcher, actual)
	if preparation.InputFacts != nil {
		for _, fact := range preparation.InputFacts.Inputs {
			output := closedWithdrawalFactOutput(fact)
			fetcher.AddPrevOut(*output.OutPoint(), output.TxOut())
		}
	}
	ordered := make([]*wire.MsgTx, 0, len(material.PreTxs))
	for i, tx := range material.PreTxs {
		if i != 0 {
			for _, input := range tx.TxIn {
				if input == nil || fetcher.FetchPrevOutput(input.PreviousOutPoint) == nil {
					return 0, fmt.Errorf("closed withdrawal is missing an input dependency")
				}
			}
			if err := VerifySignedTx(tx, fetcher); err != nil {
				return 0, fmt.Errorf("stored Other recovery is not completely authorized: %w", err)
			}
		}
		ordered = append(ordered, tx.Copy())
		AddTxOutputsToPrevFetcher(fetcher, tx)
	}
	height, err := p.GetIndexerRPCClient().GetTxHeight(parentID)
	if err != nil || height <= 0 {
		return 0, fmt.Errorf("confirmed server main height is unavailable: %v", err)
	}
	if firstPlainPeerSweep(channel) {
		if remote.DeAnchorTx == nil {
			return 0, fmt.Errorf("first server commitment has no paired descending transaction")
		}
		burn, err := p.readConfirmedPeerBurn(remote.DeAnchorTx.TxID())
		if err != nil {
			return 0, err
		}
		if err := verifyFirstPlainBurn(channel, parentID, burn); err != nil {
			return 0, err
		}
		material.DeAnchorTx = burn
	}
	if len(ordered) < 2 {
		return 0, fmt.Errorf("missing signed withdrawal child")
	}
	alreadyConfirmed := p.GetIndexerRPCClient().IsTxConfirmed(ordered[1].TxID())
	material.Withdrawal = true
	material.InputFacts = preparation.InputFacts
	id := p.GenerateNewResvId()
	material.ReservationBase = NewReservationBase(id, false, ResvStatus(CS_CLOSE_FORCELY_SWEEP_BROADCASTED), w)
	material.ChannelId, material.CloseHeight, material.PreTxs = channelID, height, ordered
	closing := &ClosingReservation{ClosingDataInDB: *material, Channel: channel}
	if err := p.applyClosedWithdrawal(closing, raw, false); err != nil {
		return 0, err
	}
	if alreadyConfirmed {
		return id, p.retryClosedChannelWithdrawal(id, w)
	}
	// A newly dispatched child is now owned by the close monitor.
	return id, nil
}

// A reserved slot is not an empty recovery. Reuse the existing strict Other
// package decoder for every slot, including on restart, before any completion.
func closedWithdrawalPackage(parent *wire.MsgTx, commitment *ChannelCommitment) ([]*wire.MsgTx, error) {
	if parent == nil || commitment == nil || commitment.CommitTx == nil || parent.TxID() != commitment.CommitTx.TxID() || len(commitment.Others) == 0 {
		return nil, fmt.Errorf("missing complete closed withdrawal package")
	}
	txs := []*wire.MsgTx{parent}
	txs = append(txs, commitment.NextTxs...)
	for _, other := range commitment.Others {
		chain, err := stpOtherTransactions(other)
		if err != nil {
			return nil, err
		}
		txs = append(txs, chain...)
	}
	seen := map[string]string{}
	result := make([]*wire.MsgTx, 0, len(txs))
	for _, tx := range txs {
		if tx == nil {
			return nil, fmt.Errorf("nil closed withdrawal dependency")
		}
		raw, err := EncodeMsgTx(tx)
		if err != nil {
			return nil, err
		}
		if previous, ok := seen[tx.TxID()]; ok {
			if previous != raw {
				return nil, fmt.Errorf("conflicting closed withdrawal signed dependency")
			}
			continue
		}
		seen[tx.TxID()] = raw
		result = append(result, tx)
	}
	if len(result) < 2 {
		return nil, fmt.Errorf("closed withdrawal has no signed Other successor")
	}
	return result, nil
}

// A completed withdrawal is identified by the channel's last close reservation.
// A later funding generation cannot inherit that choice.
func (p *Manager) storedWithdrawal(channel *ChannelInDB) (*ClosingDataInDB, error) {
	if channel.UpdateTime == 0 || channel.RemoteCommitment == nil || channel.RemoteCommitment.CommitTx == nil {
		return nil, nil
	}
	raw, err := p.db.Read([]byte(GetResvKey(RESV_TYPE_CLOSE, channel.UpdateTime)))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var data ClosingDataInDB
	if err = DecodeFromBytes(raw, &data); err != nil {
		return nil, err
	}
	if !data.Withdrawal {
		return nil, nil
	}
	if data.Id != channel.UpdateTime || data.ChannelId != channel.ChannelId || data.WalletId.Id != channel.LocalWalletId ||
		data.WalletId.SubAccountId != channel.LocalChanCfg.WalletId || data.CloseTx == nil || data.CloseTx.TxID() != channel.RemoteCommitment.CommitTx.TxID() {
		return nil, fmt.Errorf("withdrawal does not match the closed channel")
	}
	return &data, nil
}

// Stage the exact package and channel together. Only a visible or dispatched
// child commits the withdrawal choice. The parent was already confirmed.
func (p *Manager) applyClosedWithdrawal(resv *ClosingReservation, expectedChannel []byte, complete bool) error {
	current := p.GetChannel(resv.ChannelId)
	if current != nil {
		current.Mutex.Lock()
		defer current.Mutex.Unlock()
		if p.GetChannel(resv.ChannelId) != current {
			return fmt.Errorf("closed channel changed during withdrawal preparation")
		}
	}
	latest, err := p.db.Read([]byte(GetChannelKey(resv.ChannelId)))
	if err != nil {
		return err
	}
	if !bytes.Equal(latest, expectedChannel) {
		return fmt.Errorf("closed channel changed before withdrawal persistence")
	}
	nextChannel := resv.Channel.ChannelInDB
	nextChannel.Status, nextChannel.UpdateTime = CS_CLOSE_FORCELY_SWEEP_BROADCASTED, resv.Id
	nextChannel.ClosingTx = resv.CloseTx.Copy()
	nextClosing := resv.ClosingDataInDB
	nextClosing.Status = ResvStatus(CS_CLOSE_FORCELY_SWEEP_BROADCASTED)
	if complete {
		nextChannel.Status = CS_CLOSED_FORCELY
		nextClosing.Status = RS_CLOSED
	}
	if err := nextChannel.PrepareForSave(); err != nil {
		return err
	}
	closingRaw, err := EncodeToBytes(&nextClosing)
	if err != nil {
		return err
	}
	channelRaw, err := EncodeToBytes(&nextChannel)
	if err != nil {
		return err
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	err = batch.Put([]byte(GetResvKey(RESV_TYPE_CLOSE, resv.Id)), closingRaw)
	if err == nil {
		err = batch.Put([]byte(GetChannelKey(resv.ChannelId)), channelRaw)
	}
	if err != nil {
		return err
	}
	if !complete {
		// Once the first child is sent, even a later failure needs the
		// regular close monitor. A rejected first send leaves no reservation.
		if _, err := p.broadcastPunishPackage(nextClosing.PreTxs[1:2], "closed-channel withdrawal"); err != nil {
			return err
		}
	}
	if err = p.flushChannelInputClaims(batch, GetChannelKey(resv.ChannelId), &nextChannel); err != nil {
		return err
	}
	resv.ClosingDataInDB = nextClosing
	resv.Channel.ChannelInDB = nextChannel
	if current != nil {
		current.ChannelInDB = nextChannel
	}
	disableTarget := resv.Channel
	if current != nil {
		disableTarget = current
	}
	p.DisableChannel(disableTarget)
	if complete {
		p.DelResvWithId(resv.Id)
	} else {
		p.AddResv(resv)
	}
	return nil
}

// Retries reuse the exact durable bytes. Visibility is only a broadcast retry
// aid; completion requires every dependency to be confirmed on Bitcoin.
func (p *Manager) retryClosedChannelWithdrawal(id int64, w common.Wallet) error {
	if w == nil {
		return fmt.Errorf("withdrawal wallet is unavailable")
	}
	raw, err := p.db.Read([]byte(GetResvKey(RESV_TYPE_CLOSE, id)))
	if err != nil {
		return err
	}
	var stored ClosingDataInDB
	if err := DecodeFromBytes(raw, &stored); err != nil {
		return err
	}
	if !stored.Withdrawal || stored.Id != id || stored.WalletId != w.GetWalletId() || stored.CloseTx == nil || len(stored.PreTxs) == 0 {
		return fmt.Errorf("invalid closed withdrawal reservation")
	}
	if stored.Status == RS_CLOSED {
		return nil
	}
	parentID := stored.CloseTx.TxID()
	channelRaw, err := p.db.Read([]byte(GetChannelKey(stored.ChannelId)))
	if err != nil {
		return err
	}
	var channel ChannelInDB
	if err := decodeLocalSTPChan(p.db, channelRaw, &channel); err != nil {
		return err
	}
	if channel.ChannelId != stored.ChannelId || channel.LocalChanCfg.PaymentKey == nil || !channel.LocalChanCfg.PaymentKey.IsEqual(w.GetPaymentPubKey()) || channel.UpdateTime != id || channel.LocalWalletId != w.GetId() || channel.LocalChanCfg.WalletId != w.GetSubAccount() {
		return fmt.Errorf("closed withdrawal no longer owns this channel")
	}
	if p.GetIndexerRPCClient() == nil || !p.GetIndexerRPCClient().IsTxConfirmed(parentID) {
		return fmt.Errorf("withdrawal server parent is awaiting confirmation")
	}
	canonicalRaw, err := p.GetIndexerRPCClient().GetRawTx(parentID)
	if err != nil {
		return err
	}
	canonical, err := DecodeMsgTx(canonicalRaw)
	if err != nil || canonical.TxID() != parentID {
		return fmt.Errorf("closed withdrawal canonical server parent is unavailable")
	}
	if channel.RemoteCommitment == nil || channel.RemoteCommitment.CommitTx == nil || channel.RemoteCommitment.CommitTx.TxID() != parentID {
		return fmt.Errorf("closed withdrawal stored parent changed")
	}
	resv := &ClosingReservation{ClosingDataInDB: stored, Channel: &Channel{ChannelInDB: channel, manager: p, localWallet: w.Clone()}}
	if stored.InputFacts != nil {
		approved, err := closedWithdrawalPackage(canonical, channel.RemoteCommitment)
		if err != nil || !equalSTPBitcoinChain(approved, stored.PreTxs) || !equalSTPBitcoinTx(canonical, stored.CloseTx) || len(stored.AssetProofs) != 0 {
			return fmt.Errorf("indexed withdrawal no longer matches its owner's exact approved package: %v", err)
		}
	}
	// An already-confirmed indexed package needs only its local done commit.
	// Completion revalidates the exact canonical package and its historical
	// allocations; it must not rebroadcast or recreate current wallet holdings.
	confirmedPackage := stored.InputFacts != nil && len(stored.PreTxs) >= 2
	if confirmedPackage {
		for _, tx := range stored.PreTxs {
			if tx == nil || !p.GetIndexerRPCClient().IsTxConfirmed(tx.TxID()) {
				confirmedPackage = false
				break
			}
		}
	}
	var expected *ClosingDataInDB
	if confirmedPackage {
		expected, err = p.prepareClosedWithdrawalCandidate(resv.Channel, canonical, &stored, true)
	} else {
		expected, err = p.prepareClosedWithdrawal(resv.Channel, canonical, &stored)
		if err == errCloseSettlementPending {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if !equalSTPBitcoinChain(expected.PreTxs, stored.PreTxs) || !equalSTPBitcoinTx(expected.CloseTx, stored.CloseTx) || !equalSTPAssetProofs(expected.AssetProofs, stored.AssetProofs) {
		return fmt.Errorf("closed withdrawal durable bytes differ from the stored authorized package")
	}
	if firstPlainPeerSweep(resv.Channel) {
		// The explicit withdrawal saved the confirmed burn with its child.
		if err := verifyFirstPlainBurn(resv.Channel, canonical.TxID(), stored.DeAnchorTx); err != nil {
			return err
		}
	} else if expected.DeAnchorTx == nil || stored.DeAnchorTx == nil {
		if expected.DeAnchorTx != nil || stored.DeAnchorTx != nil {
			return fmt.Errorf("closed withdrawal durable paired burn changed")
		}
	} else {
		actualL2, encodeErr := EncodeMsgTx_SatsNet(expected.DeAnchorTx)
		durableL2, durableErr := EncodeMsgTx_SatsNet(stored.DeAnchorTx)
		if encodeErr != nil || durableErr != nil || actualL2 != durableL2 {
			return fmt.Errorf("closed withdrawal durable paired burn changed")
		}
	}
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	AddTxOutputsToPrevFetcher(fetcher, canonical)
	if stored.InputFacts != nil {
		for _, fact := range stored.InputFacts.Inputs {
			output := closedWithdrawalFactOutput(fact)
			fetcher.AddPrevOut(*output.OutPoint(), output.TxOut())
		}
	}
	for _, tx := range stored.PreTxs[1:] {
		for _, input := range tx.TxIn {
			if input == nil || fetcher.FetchPrevOutput(input.PreviousOutPoint) == nil {
				return fmt.Errorf("closed withdrawal durable package is missing an input dependency")
			}
		}
		if err := VerifySignedTx(tx, fetcher); err != nil {
			return fmt.Errorf("closed withdrawal durable signature: %w", err)
		}
		AddTxOutputsToPrevFetcher(fetcher, tx)
	}
	if confirmedPackage {
		return p.applyClosedWithdrawal(resv, channelRaw, true)
	}
	if _, err := p.broadcastPunishPackage(stored.PreTxs, "client-selected closed-channel Other recovery"); err != nil {
		return err
	}
	for _, tx := range stored.PreTxs {
		if tx == nil || !p.GetIndexerRPCClient().IsTxConfirmed(tx.TxID()) {
			return nil
		}
	}
	if err := p.completeClosedWithdrawal(resv, &stored); err != nil {
		return err
	}
	return p.applyClosedWithdrawal(resv, channelRaw, true)
}

func (p *Manager) retryClosedWithdrawalChild(resv *ClosingReservation) (bool, error) {
	if resv == nil || !resv.Withdrawal {
		return false, nil
	}
	if !p.closedSpendMu.TryLock() {
		return true, nil
	}
	defer p.closedSpendMu.Unlock()
	return true, p.retryClosedChannelWithdrawal(resv.Id, resv.LocalWallet())
}

// Protocol-specific material never owns the withdrawal lifecycle. The caller
// alone chooses, broadcasts, persists, retries and completes the common C2.
func (p *Manager) prepareClosedWithdrawal(channel *Channel, parent *wire.MsgTx, contexts ...*ClosingDataInDB) (*ClosingDataInDB, error) {
	if len(contexts) > 1 {
		return nil, fmt.Errorf("invalid closed withdrawal material context")
	}
	context := &ClosingDataInDB{}
	if len(contexts) == 1 && contexts[0] != nil {
		context = contexts[0]
	}
	return p.prepareClosedWithdrawalCandidate(channel, parent, context, false)
}

func (p *Manager) prepareClosedWithdrawalCandidate(channel *Channel, parent *wire.MsgTx, context *ClosingDataInDB, indexedComplete bool) (*ClosingDataInDB, error) {
	if channel == nil || parent == nil || context == nil {
		return nil, fmt.Errorf("missing closed withdrawal context")
	}
	plan, err := inspectClosedWithdrawal(&channel.ChannelInDB)
	if err != nil {
		return nil, err
	}
	if plan.adapter != nil {
		if indexedComplete {
			return nil, fmt.Errorf("indexed completion cannot consume a private recovery branch")
		}
		pending := context.Withdrawal &&
			context.ChannelId == channel.ChannelId && context.CloseTx != nil && context.CloseTx.TxID() == parent.TxID()
		return plan.adapter.prepareClosedWithdrawalMaterial(p, channel, parent, pending)
	}
	channel, err = plan.publicChannel(p, channel)
	if err != nil {
		return nil, err
	}
	if closedWithdrawalUsesInputFacts(&channel.ChannelInDB) || context.InputFacts != nil {
		return p.prepareIndexedClosedWithdrawal(channel, parent, context, indexedComplete)
	}
	if indexedComplete {
		return nil, fmt.Errorf("indexed completion has no authorized input facts")
	}
	// A channel adapter needs its actual validation/completion path. An empty
	// sidecar or a fully signed Bitcoin transaction cannot bypass this guard.
	if needsWithdrawalFacts(channel) {
		return nil, fmt.Errorf("channel Other recovery requires its existing channel receipt completion path")
	}
	txs, err := closedWithdrawalPackage(parent, channel.RemoteCommitment)
	if err != nil {
		return nil, err
	}
	if len(plan.history) != 0 {
		for _, other := range channel.RemoteCommitment.Others {
			if other == nil || len(other.AssetProofs) != 0 || len(other.RecoveryProofs) != 0 || other.DeAnchorTx != nil {
				return nil, fmt.Errorf("ordinary withdrawal cannot consume another protocol's recovery package")
			}
		}
		var points []string
		for _, tx := range txs[1:] {
			for _, input := range tx.TxIn {
				if input == nil {
					return nil, fmt.Errorf("missing ordinary withdrawal input")
				}
				points = append(points, input.PreviousOutPoint.String())
			}
		}
		if err := p.needProoflessRecoveryOutpoints(points); err != nil {
			return nil, err
		}
	}
	return &ClosingDataInDB{CloseTx: parent.Copy(), PreTxs: txs}, nil
}

func verifyFirstPlainBurn(channel *Channel, parentID string, burn *swire.MsgTx) error {
	stored := channel.RemoteCommitment.DeAnchorTx
	if burn == nil || stored == nil || burn.TxID() != stored.TxID() {
		return fmt.Errorf("first server commitment has no exact confirmed descending transaction")
	}
	expected, previous, err := CreateClosingDeAnchorTx(channel, parentID, nil)
	if err != nil || burn.TxID() != expected.TxID() {
		return fmt.Errorf("descending transaction differs from the first server close")
	}
	if err := VerifySignedTx_SatsNet(burn, previous); err != nil {
		return fmt.Errorf("first server close descending transaction is not fully signed: %w", err)
	}
	return nil
}

// All dependencies are already confirmed before this hook. Legacy C2 has no
// additional import; protocols with channel receipts must finish those first.
func (p *Manager) completeClosedWithdrawal(resv *ClosingReservation, contexts ...*ClosingDataInDB) error {
	if len(contexts) > 1 {
		return fmt.Errorf("invalid closed withdrawal completion context")
	}
	var context *ClosingDataInDB
	if len(contexts) == 1 {
		context = contexts[0]
	}
	if resv == nil || resv.Channel == nil {
		return fmt.Errorf("missing closed withdrawal completion context")
	}
	plan, err := inspectClosedWithdrawal(&resv.Channel.ChannelInDB)
	if err != nil {
		return err
	}
	if plan.adapter != nil {
		return plan.adapter.completeClosedWithdrawalMaterial(p, resv)
	}
	channel, err := plan.publicChannel(p, resv.Channel)
	if err != nil {
		return err
	}
	if closedWithdrawalUsesInputFacts(&channel.ChannelInDB) || context != nil && context.InputFacts != nil {
		if context == nil || context.InputFacts == nil {
			return fmt.Errorf("closed withdrawal has no validated input facts")
		}
		_, err := p.prepareIndexedClosedWithdrawal(channel, resv.CloseTx, context, true)
		return err
	}
	if len(resv.AssetProofs) != 0 {
		return fmt.Errorf("closed withdrawal has unsupported channel completion material")
	}
	if firstPlainPeerSweep(channel) {
		if resv.DeAnchorTx == nil {
			return fmt.Errorf("first server close withdrawal has no confirmed descending transaction")
		}
	} else if resv.DeAnchorTx != nil {
		return fmt.Errorf("closed withdrawal has unsupported channel completion material")
	}
	return nil
}
