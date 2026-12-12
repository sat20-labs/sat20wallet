package wallet

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

func IsTimeout(t1, t2 int64) bool {
	if ENABLE_TESTING {
		return t1-t2 > 300*int64(time.Second.Microseconds())
	}
	return t1-t2 > 120*int64(time.Second.Microseconds())
}

// Wall-clock timeouts only apply while peers are still negotiating and no
// transaction has entered the persistent monitor state.
func shouldTimeoutChannelNegotiation(now int64, resv Reservation, channel *Channel) bool {
	return resv != nil && channel != nil && resv.GetStatus() == RS_INIT &&
		channel.ResvId == resv.GetId() && IsTimeout(now, resv.GetId()) &&
		!shouldIgnoreFailedChannelActionResult(resv.GetType(), resv, channel)
}

func (p *Manager) FundingUtxoSpent(channel *Channel, tx *wire.MsgTx) {
	utxos := make([]string, 0, len(tx.TxIn))
	for _, txIn := range tx.TxIn {
		utxos = append(utxos, txIn.PreviousOutPoint.String())
	}
	p.GetWatchTower().UtxoSpent(channel, utxos)
}

func (p *Manager) ChanPointSpent(channel *Channel, chanPoint string) {
	p.GetWatchTower().UtxoSpent(channel, []string{chanPoint})
}

func (p *Manager) enableUtxosInChannel(channelId, txId string, needLock bool) {
	channel := p.GetChannel(channelId)
	if channel == nil {
		Log.Warnf("enableUtxosInChannel can't find channel %s", channelId)
		return
	}
	if needLock {
		channel.Mutex.Lock()
		defer channel.Mutex.Unlock()
	}
	channel.EnableUtxo_SatsNet(txId)
	_ = p.SaveChannelToDB(channel)
}

func (p *Manager) BroadcastTxsIrreversibleL1(txs []*wire.MsgTx, action string) (bool, error) {
	return p.BroadcastTxsIrreversibleL1Context(context.Background(), txs, action)
}

func (p *Manager) BroadcastTxsIrreversibleL1Context(ctx context.Context, txs []*wire.MsgTx, action string) (bool, error) {
	err := p.BroadcastTxsContext(ctx, txs)
	if err == nil {
		return true, nil
	}
	if !isBroadcastResultUnknown(err) {
		return false, err
	}
	if p.areL1TxsVisibleContext(ctx, txs) {
		Log.Warnf("%s L1 broadcast returned an unknown network error, but txs are visible. %v", action, err)
		p.lockL1Txs(txs)
		return true, nil
	}
	Log.Warnf("%s L1 broadcast result is unknown and txs are not visible yet. Keep pending for retry. %v", action, err)
	p.lockL1Txs(txs)
	return false, nil
}

func (p *Manager) lockL1Txs(txs []*wire.MsgTx) {
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		p.GetUtxoLocker().LockUtxosWithTx(tx)
	}
}

func (p *Manager) areL1TxsVisible(txs []*wire.MsgTx) bool {
	return p.areL1TxsVisibleContext(context.Background(), txs)
}

func (p *Manager) areL1TxsVisibleContext(ctx context.Context, txs []*wire.MsgTx) bool {
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if _, err := getRawTxWithContext(ctx, p.GetIndexerRPCClient(), tx.TxID()); err != nil {
			Log.Warnf("L1 tx %s is not visible after unknown broadcast result. %v", tx.TxID(), err)
			return false
		}
	}
	return true
}

func isBroadcastResultUnknown(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	unknownMarkers := []string{
		"eof",
		"timeout",
		"tls handshake timeout",
		"connection reset",
		"connection refused",
		"broken pipe",
		"server closed idle connection",
		"unexpected eof",
		"client.timeout exceeded",
		"bad gateway",
		"gateway timeout",
		"service unavailable",
		"no such host",
	}
	for _, marker := range unknownMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (p *Manager) handleChannelActionTimeout(id int64, action string) {
	switch action {
	case RESV_TYPE_OPEN:
		resv, ok := p.GetFundingReservation(id)
		if !ok {
			return
		}
		if shouldIgnoreFailedChannelActionResult(action, resv, resv.Channel) {
			return
		}
		p.DelResvWithId(resv.Id)
		_ = DeleteReservation(p.db, resv.GetType(), resv.Id)
	case RESV_TYPE_CLOSE:
		resv, ok := p.GetClosingReservation(id)
		if !ok {
			return
		}
		if shouldIgnoreFailedChannelActionResult(action, resv, resv.Channel) {
			return
		}
		if channel, err := p.LoadBackupChannel(resv.ChannelId); err == nil {
			if err := p.SaveChannelToDB(channel); err != nil {
				Log.Errorf("can't persist backup channel %s, %v", resv.ChannelId, err)
				return
			}
			if err := p.EnableChannel(channel); err != nil {
				return
			}
		} else {
			Log.Errorf("can't restore backup channel %s, %v", resv.ChannelId, err)
			return
		}
		p.DelResvWithId(resv.Id)
		_ = DeleteReservation(p.db, resv.GetType(), resv.Id)
	case RESV_TYPE_PAYMENT:
		resv, ok := p.GetPaymentReservation(id)
		if !ok {
			return
		}
		if shouldIgnoreFailedChannelActionResult(action, resv, resv.Channel) {
			return
		}
		if channel, err := p.LoadBackupChannel(resv.ChannelId); err == nil {
			if err := p.SaveChannelToDB(channel); err != nil {
				Log.Errorf("can't persist backup channel %s, %v", resv.ChannelId, err)
				return
			}
			if err := p.EnableChannel(channel); err != nil {
				return
			}
		} else {
			Log.Errorf("can't restore backup channel %s, %v", resv.ChannelId, err)
			return
		}
		p.DelResvWithId(resv.Id)
		_ = DeleteReservation(p.db, resv.GetType(), resv.Id)
	case RESV_TYPE_SPLICING:
		resv, ok := p.GetSplicingReservation(id)
		if !ok {
			return
		}
		if shouldIgnoreFailedChannelActionResult(action, resv, resv.Channel) {
			return
		}
		if channel, err := p.LoadBackupChannel(resv.ChannelId); err == nil {
			if err := p.SaveChannelToDB(channel); err != nil {
				Log.Errorf("can't persist backup channel %s, %v", resv.ChannelId, err)
				return
			}
			if err := p.EnableChannel(channel); err != nil {
				return
			}
		} else {
			Log.Errorf("can't restore backup channel %s, %v", resv.ChannelId, err)
			return
		}
		p.DelResvWithId(resv.Id)
		_ = DeleteReservation(p.db, resv.GetType(), resv.Id)
	}
}

func shouldIgnoreFailedChannelActionResult(action string, resv Reservation, channel *Channel) bool {
	if resv == nil {
		return false
	}
	status := resv.GetStatus()
	if status <= RS_CLOSED || status == RS_CONFIRMED {
		return true
	}
	switch action {
	case RESV_TYPE_OPEN:
		return channel != nil && channel.Status >= CS_FUNDING_BROADCASTED
	case RESV_TYPE_CLOSE:
		return channel != nil && channel.Status >= CS_CLOSING_STARTED && channel.Status <= CS_CLOSE_FORCELY_SWEEP_CONFIRMED
	case RESV_TYPE_PAYMENT:
		return status >= RS_PAYMENT_STARTED
	case RESV_TYPE_SPLICING:
		return (status >= RS_SPLICINGIN_STARTED && status <= RS_SPLICINGIN_ANCHOR_BROADCASTED) ||
			(status >= RS_SPLICINGOUT_STARTED && status <= RS_SPLICINGOUT_BROADCASTED)
	default:
		return false
	}
}

func (p *Manager) HandleChannelReservationStatus(sendTxInL1 bool) {
	now := time.Now().UnixMicro()

	if sendTxInL1 {
		for _, resv := range p.GetFundingReservations() {
			if resv == nil || resv.Channel == nil {
				continue
			}
			if shouldTimeoutChannelNegotiation(now, resv, resv.Channel) {
				Log.Warnf("funding timeout %d", resv.Id)
				p.handleChannelActionTimeout(resv.Id, RESV_TYPE_OPEN)
				continue
			}
			switch resv.Channel.Status {
			case CS_FUNDING_BROADCASTED, CS_FUNDING_CONFIRMED:
				txId := resv.Channel.GetChanPoint().TxID()
				if p.GetIndexerRPCClient().IsTxConfirmed(txId) {
					Log.Infof("L1 Tx confirmed: %s", txId)
					_ = p.HandleChannelConfirmed(resv)
				} else if resv.Channel.Status == CS_FUNDING_BROADCASTED && resv.NeedSendFundingTx && resv.FundingTx != nil {
					_, _ = p.BroadcastTxsIrreversibleL1([]*wire.MsgTx{resv.FundingTx}, "open funding retry")
				}
			}
		}

		for _, resv := range p.GetSplicingReservations() {
			if resv == nil || resv.Channel == nil {
				continue
			}
			if shouldTimeoutChannelNegotiation(now, resv, resv.Channel) {
				Log.Warnf("splicing timeout %d", resv.Id)
				p.handleChannelActionTimeout(resv.Id, RESV_TYPE_SPLICING)
				continue
			}
			switch resv.Status {
			case RS_SPLICINGIN_STARTED:
				_ = p.HandleSplicingInStarted(resv)
			case RS_SPLICINGIN_BROADCASTED, RS_SPLICINGIN_CONFIRMED:
				if !resv.NeedSendSplicingTx {
					_ = p.HandleSplicingInStarted(resv)
					continue
				}
				switch monitoredSpliceState(p, resv) {
				case stpSpliceReady:
					_ = p.HandleSplicingInConfirmed(resv)
				case stpSpliceUnmanaged:
					if spliceInChecksJointConfirmation(p, resv) {
						_ = p.HandleSplicingInConfirmed(resv)
					} else {
						txId := resv.SplicingTx.TxID()
						if p.GetIndexerRPCClient().IsTxConfirmed(txId) {
							Log.Infof("L1 Tx confirmed: %s", txId)
							_ = p.HandleSplicingInConfirmed(resv)
						}
					}
				}
			case RS_SPLICINGOUT_BROADCASTED:
				switch monitoredSpliceState(p, resv) {
				case stpSpliceReady:
					_ = p.HandleSplicingOutChannelReady(resv)
					continue
				case stpSpliceWaiting:
					continue
				}
				if !p.IsServerMode() && resv.AssetRecipientBound && splicingRecipientProtocol(resv.AssetName) != nil {
					_ = p.HandleSplicingOutChannelReady(resv)
					continue // the recipient path checks this exact signed transaction
				}
				txId := resv.SplicingTx.TxID()
				if p.GetIndexerRPCClient().IsTxConfirmed(txId) {
					Log.Infof("L1 Tx confirmed: %s", txId)
					_ = p.HandleSplicingOutChannelReady(resv)
				}
			}
		}

		for _, resv := range p.GetClosingReservations() {
			if resv == nil || resv.Channel == nil {
				continue
			}
			if shouldTimeoutChannelNegotiation(now, resv, resv.Channel) {
				Log.Warnf("closing timeout %d", resv.Id)
				p.handleChannelActionTimeout(resv.Id, RESV_TYPE_CLOSE)
				continue
			}
			if handled, err := p.retryClosedWithdrawalChild(resv); handled {
				if err != nil {
					Log.Warnf("client-selected Other recovery %s: %v", resv.ChannelId, err)
				}
				continue
			}
			if handled, err := p.RetryForceClose(resv); handled {
				if err != nil {
					Log.Warnf("channel force close retry %s: %v", resv.Channel.ChannelId, err)
				}
				continue
			}
			switch resv.Channel.Status {
			case CS_CLOSING_STARTED:
				_ = p.HandleClosingStarted(resv)
			case CS_CLOSING_BROADCASTED, CS_CLOSING_CONFIRMED:
				if resv.RGBProofRef != ([32]byte{}) {
					_ = p.HandleChannelClosed(resv)
					continue
				}
				txId := resv.Channel.ClosingTx.TxID()
				if p.GetIndexerRPCClient().IsTxConfirmed(txId) {
					Log.Infof("L1 Tx confirmed: %s", txId)
					_ = p.HandleChannelClosed(resv)
				}
			case CS_CLOSE_FORCELY_BROADCASTED:
				if resv.DeAnchorTx != nil && !p.GetIndexerRPCClient_SatsNet().IsTxConfirmed(resv.DeAnchorTx.TxID()) {
					_, _ = p.BroadcastTx_SatsNet(resv.DeAnchorTx)
				}
				txId := resv.Channel.ClosingTx.TxID()
				if p.GetIndexerRPCClient().IsTxConfirmed(txId) {
					Log.Infof("L1 Tx confirmed: %s", txId)
					_ = p.HandleChannelForceCloseConfirmed(resv)
				} else if resv.Channel.LocalCommitment.CommitTx != nil {
					txs := append([]*wire.MsgTx{}, resv.Channel.LocalCommitment.PrevTxs...)
					txs = append(txs, resv.Channel.LocalCommitment.CommitTx)
					txs = append(txs, resv.Channel.LocalCommitment.NextTxs...)
					_, _ = p.BroadcastTxsIrreversibleL1(txs, "force close retry")
				}
			case CS_CLOSE_FORCELY_CONFIRMED:
				height := p.GetIndexerRPCClient().GetSyncHeight()
				if height > 0 {
					_ = p.HandleChannelForceCloseWaitToSweep(resv, height)
				}
			case CS_CLOSE_FORCELY_SWEEP_BROADCASTED:
				txId := resv.Channel.ClosingTx.TxID()
				if p.GetIndexerRPCClient().IsTxConfirmed(txId) {
					Log.Infof("L1 Tx confirmed: %s", txId)
					_ = p.HandleChannelForceCloseSweepConfirmed(resv)
				}
			}
		}
		return
	}
	// Testnet rollbacks require separate operator handling. Normal monitoring
	// must not downgrade READY channels based on failed transaction queries.
	for _, resv := range p.GetFundingReservations() {
		if resv == nil || resv.Channel == nil {
			continue
		}
		if shouldTimeoutChannelNegotiation(now, resv, resv.Channel) {
			Log.Warnf("open timeout %d", resv.Id)
			p.handleChannelActionTimeout(resv.Id, RESV_TYPE_OPEN)
			continue
		}
		switch resv.Channel.Status {
		case CS_ANCHOR_BROADCASTED:
			if resv.AnchorTx == nil {
				continue
			}
			txId := resv.AnchorTx.TxID()
			if p.GetIndexerRPCClient_SatsNet().IsTxConfirmed(txId) {
				Log.Infof("L2 Tx confirmed: %s", txId)
				_ = p.HandleChannelReady(resv)
			} else {
				_, _ = p.BroadcastTx_SatsNet(resv.AnchorTx)
			}
		case CS_READY:
			if err := p.finalizeOpenChannelReady(resv); err != nil {
				Log.Warnf("finalize ready channel %s failed. %v", resv.ChannelId, err)
			}
		}
	}

	for _, resv := range p.GetPaymentReservations() {
		if resv == nil || resv.Channel == nil {
			continue
		}
		if shouldTimeoutChannelNegotiation(now, resv, resv.Channel) {
			Log.Warnf("unlock/lock timeout %d", resv.Id)
			p.handleChannelActionTimeout(resv.Id, RESV_TYPE_PAYMENT)
			continue
		}
		switch resv.Status {
		case RS_PAYMENT_STARTED:
			_ = p.HandlePaymentStarted(resv)
		case RS_PAYMENT_BROADCASTED:
			if resv.PaymentTx == nil {
				Log.Warnf("payment reservation %d has no persisted transaction", resv.Id)
				continue
			}
			txId := resv.PaymentTx.TxID()
			if p.GetIndexerRPCClient_SatsNet().IsTxConfirmed(txId) {
				Log.Infof("L2 Tx confirmed: %s", txId)
				_ = p.HandlePaymentFinished(resv)
			} else {
				_, _ = p.BroadcastTx_SatsNet(resv.PaymentTx)
			}
		}
	}

	for _, resv := range p.GetSplicingReservations() {
		if resv == nil || resv.Channel == nil {
			continue
		}
		if shouldTimeoutChannelNegotiation(now, resv, resv.Channel) {
			Log.Warnf("splicing timeout %d", resv.Id)
			p.handleChannelActionTimeout(resv.Id, RESV_TYPE_SPLICING)
			continue
		}
		switch resv.Status {
		case RS_SPLICINGIN_ANCHOR_BROADCASTED:
			txId := resv.AnchorTxId()
			if txId == "" {
				continue
			}
			if p.GetIndexerRPCClient_SatsNet().IsTxConfirmed(txId) {
				Log.Infof("L2 Tx confirmed: %s", txId)
				_ = p.HandleSplicingInChannelReady(resv)
			} else if resv.AnchorTx != nil {
				_, _ = p.BroadcastTx_SatsNet(resv.AnchorTx)
			}
		case RS_SPLICINGOUT_STARTED:
			_ = p.HandleSplicingOutStarted(resv)
		case RS_SPLICINGOUT_ANCHOR_BROADCASTED, RS_SPLICINGOUT_ANCHOR_CONFIRMED:
			txId := resv.AnchorTx.TxID()
			if p.GetIndexerRPCClient_SatsNet().IsTxConfirmed(txId) {
				Log.Infof("L2 Tx confirmed: %s", txId)
				_ = p.HandleSplicingOutDeAnchorConfirmed(resv)
			} else {
				_, _ = p.BroadcastTx_SatsNet(resv.AnchorTx)
			}
		}
	}

	for _, resv := range p.GetClosingReservations() {
		if resv == nil || resv.Channel == nil {
			continue
		}
		if shouldTimeoutChannelNegotiation(now, resv, resv.Channel) {
			Log.Warnf("closing timeout %d", resv.Id)
			p.handleChannelActionTimeout(resv.Id, RESV_TYPE_CLOSE)
			continue
		}
		switch resv.Channel.Status {
		case CS_CLOSING_DEANCHOR_BROADCASTED, CS_ANCHOR_CONFIRMED:
			txId := resv.Channel.DeAnchorTx.TxID()
			if p.GetIndexerRPCClient_SatsNet().IsTxConfirmed(txId) {
				Log.Infof("L2 Tx confirmed: %s", txId)
				_ = p.HandleClosingConfirmed(resv)
			} else if resv.DeAnchorTx != nil {
				_, _ = p.BroadcastTx_SatsNet(resv.DeAnchorTx)
			}
		}
	}
}

func (p *Manager) HandleChannelConfirmed(resv *FundingReservation) error {
	shortChannelID, err := p.GetIndexerRPCClient().GetUtxoId(resv.Channel.ChanPoint.OutPointStr)
	if err != nil {
		Log.Warnf("GetUtxoId %s failed. %v", resv.Channel.ChanPoint.OutPointStr, err)
		return err
	}
	resv.Channel.ShortChannelID = shortChannelID
	resv.Channel.Status = CS_FUNDING_CONFIRMED
	resv.Status = ResvStatus(resv.Channel.Status)
	if err := p.SaveWalletReservation(resv); err != nil {
		return err
	}
	if err := p.SaveChannelToDB(resv.Channel); err != nil {
		return err
	}
	if resv.SkipOpeningAnchorTx {
		return p.HandleChannelReady(resv)
	}
	if _, err := p.BroadcastTx_SatsNet(resv.AnchorTx); err != nil {
		Log.Errorf("BroadCastTx anchorTx failed. %v", err)
		return err
	}
	resv.Channel.Status = CS_ANCHOR_BROADCASTED
	resv.Status = ResvStatus(resv.Channel.Status)
	if err := p.SaveWalletReservation(resv); err != nil {
		return err
	}
	return p.SaveChannelToDB(resv.Channel)
}

func (p *Manager) HandleChannelReady(resv *FundingReservation) error {
	if resv == nil || resv.Channel == nil {
		return fmt.Errorf("invalid funding reservation")
	}
	Log.Infof("handleChannelReady channel ready: %s", resv.Channel.ChannelId)
	if !resv.SkipOpeningAnchorTx && resv.AnchorTx != nil {
		resv.Channel.EnableUtxo_SatsNet(resv.AnchorTx.TxID())
	}
	resv.Channel.Status = CS_READY
	return p.finalizeOpenChannelReady(resv)
}

// finalizeOpenChannelReady is the single terminal path for an open-channel
// reservation. It is intentionally idempotent so a restarted monitor can
// finish persistence and the user-visible operation log without rebuilding or
// rebroadcasting the channel transaction.
func (p *Manager) finalizeOpenChannelReady(resv *FundingReservation) error {
	if resv == nil || resv.Channel == nil {
		return fmt.Errorf("invalid funding reservation")
	}
	channel := resv.Channel
	if channel.Status != CS_READY {
		return fmt.Errorf("channel %s is not ready", channel.ChannelId)
	}
	if channel.FundingTime != resv.Id {
		return fmt.Errorf("channel %s funding generation %d does not match reservation %d",
			channel.ChannelId, channel.FundingTime, resv.Id)
	}
	if err := p.SaveChannelToDB(channel); err != nil {
		return err
	}
	if err := p.completeClosedReopenIntent(resv); err != nil {
		return err
	}
	if err := p.EnableChannel(channel); err != nil {
		return err
	}
	p.SendMessageToUpper(MSG_CHANNEL_OPENED, channel.ChannelId)
	if resv.IsInitiator && p.serverNode != nil && p.serverNode.RPCClient() != nil {
		_ = p.serverNode.RPCClient().SendActionResultNfty(resv.LocalWallet(), resv.Id, RESV_TYPE_OPEN, 0, "")
	}
	resv.Status = RS_CLOSED
	if err := p.saveReadyFunding(resv); err != nil {
		return err
	}
	p.notifyChannelStatus(&ActionStatusEvent{
		Event:    ACTION_STATUS_EVENT_COMPLETED,
		Resv:     resv,
		ResvType: RESV_TYPE_OPEN,
		Status:   resv.Status,
	})
	p.DelResvWithId(resv.Id)
	return nil
}

func (p *Manager) saveReadyFunding(resv *FundingReservation) error {
	if !savedFirstFunding(resv) {
		return p.SaveWalletReservation(resv)
	}
	raw, err := EncodeToBytes(&resv.FundingDataInDB)
	if err != nil {
		return err
	}
	key := []byte(GetResvKey(RESV_TYPE_OPEN, resv.Id))
	return p.utxoLockerL1.putWithProtectedInputs(key, raw, nil)
}

func (p *Manager) HandlePaymentStarted(resv *PaymentReservation) error {
	Log.Infof("resv started: %s", resv.ChannelId)
	if resv.NeedSendLockTx {
		if _, err := p.BroadcastTx_SatsNet(resv.PaymentTx); err != nil {
			Log.Infof("BroadCastTx_SatsNet %s failed. %v", resv.ChannelId, err)
			return err
		}
		p.enableUtxosInChannel(resv.ChannelId, resv.PaymentTx.TxID(), true)
		resv.Status = RS_PAYMENT_BROADCASTED
		return p.SaveWalletReservation(resv)
	}
	return p.HandlePaymentFinished(resv)
}

func (p *Manager) HandlePaymentFinished(resv *PaymentReservation) error {
	Log.Infof("resv finished: %s", resv.ChannelId)
	resv.Status = RS_CLOSED
	if err := p.SaveWalletReservation(resv); err != nil {
		return err
	}
	p.SendMessageToUpper(MSG_UTXO_UNLOCKED_LOCKED, resv.ChannelId)
	if resv.IsInitiator && resv.Channel != nil && resv.Channel.PeerRPC != nil {
		_ = resv.Channel.PeerRPC.SendActionResultNfty(resv.LocalWallet(), resv.Id, RESV_TYPE_PAYMENT, 0, "")
	}
	p.DelResvWithId(resv.Id)
	p.notifyChannelStatus(&ActionStatusEvent{
		Event:    ACTION_STATUS_EVENT_COMPLETED,
		Resv:     resv,
		ResvType: RESV_TYPE_PAYMENT,
		Status:   resv.Status,
	})
	return nil
}

func (p *Manager) HandleSplicingInStarted(resv *SplicingReservation) error {
	if resv.NeedSendSplicingTx {
		broadcasted, err := p.BroadcastTxsIrreversibleL1(append(resv.PreTxs, resv.SplicingTx), "splicing-in")
		if err != nil {
			Log.Errorf("BroadCastTx fundingTX failed. %v", err)
			return err
		}
		if !broadcasted {
			return nil
		}
		resv.Status = RS_SPLICINGIN_BROADCASTED
		return p.SaveWalletReservation(resv)
	}
	if resv.RecoverAscended {
		resv.Status = RS_SPLICINGIN_ANCHOR_CONFIRMED
		if err := p.SaveWalletReservation(resv); err != nil {
			return err
		}
		return p.HandleSplicingInChannelReady(resv)
	}
	resv.Status = RS_SPLICINGIN_CONFIRMED
	if err := p.SaveWalletReservation(resv); err != nil {
		return err
	}
	if _, err := p.BroadcastTx_SatsNet(resv.AnchorTx); err != nil {
		Log.Errorf("BroadCastTx anchorTx failed. %v", err)
		return err
	}
	resv.Status = RS_SPLICINGIN_ANCHOR_BROADCASTED
	return p.SaveWalletReservation(resv)
}

func (p *Manager) HandleSplicingInConfirmed(resv *SplicingReservation) error {
	importSettlement := func(proofs map[string][]byte) error {
		return p.importSTPSettlement(resv.SplicingTx, proofs, resv)
	}
	handled, err := finishMonitoredSplice(p, resv, importSettlement)
	if err != nil {
		return err
	}
	if !handled && len(resv.AssetProofs) != 0 {
		if err := importSettlement(resv.AssetProofs); err != nil {
			return err
		}
	}
	resv.Status = RS_SPLICINGIN_CONFIRMED
	if err := p.SaveWalletReservation(resv); err != nil {
		return err
	}
	if resv.RecoverAscended {
		resv.Status = RS_SPLICINGIN_ANCHOR_CONFIRMED
		if err := p.SaveWalletReservation(resv); err != nil {
			return err
		}
		return p.HandleSplicingInChannelReady(resv)
	}
	if _, err := p.BroadcastTx_SatsNet(resv.AnchorTx); err != nil {
		Log.Errorf("BroadCastTx anchorTx failed. %v", err)
		return err
	}
	p.enableUtxosInChannel(resv.ChannelId, resv.AnchorTx.TxID(), true)
	p.ChanPointSpent(resv.Channel, resv.OldChanPoint)
	resv.Status = RS_SPLICINGIN_ANCHOR_BROADCASTED
	return p.SaveWalletReservation(resv)
}

// Credit/confirmation already ran before this terminal operation. For a
// local BRC20 deposit, the former no-prerequisite predicate would ignore the
// signed inscription pair that the normal wallet and Core already accepted.
func ownedSpliceInReady(resv *SplicingReservation) bool {
	if resv == nil || resv.Channel == nil || !resv.Channel.IsPrivateChannel() ||
		resv.RecoverAscended || resv.InReq == nil || resv.InReq.Reason == SPLICING_REASON_REMOTE {
		return false
	}
	req := resv.InReq
	if len(req.PreTxInputs) == 0 {
		return true
	}
	if resv.AssetName == nil || resv.AssetName.Protocol != "brc20" || !resv.NeedSendSplicingTx ||
		resv.Status != RS_SPLICINGIN_ANCHOR_BROADCASTED || resv.AnchorTx == nil ||
		resv.SplicingTx == nil || !resv.SplicingTx.HasWitness() || len(resv.PreTxs) != 2 || len(req.Utxos) != 1 {
		return false
	}
	commit, reveal := resv.PreTxs[0], resv.PreTxs[1]
	if commit == nil || reveal == nil || !commit.HasWitness() || !reveal.HasWitness() ||
		len(commit.TxIn) != len(req.PreTxInputs) || len(reveal.TxIn) != 1 || reveal.TxIn[0] == nil ||
		reveal.TxIn[0].PreviousOutPoint.Hash != commit.TxHash() {
		return false
	}
	for i, in := range commit.TxIn {
		if in == nil || in.PreviousOutPoint.String() != req.PreTxInputs[i] {
			return false
		}
	}
	revealID := reveal.TxHash()
	for _, in := range resv.SplicingTx.TxIn {
		if in != nil && in.PreviousOutPoint.Hash == revealID && in.PreviousOutPoint.String() == req.Utxos[0] {
			return true
		}
	}
	return false
}

func (p *Manager) HandleSplicingInChannelReady(resv *SplicingReservation) error {
	if p.needsRGBExpandIndex(resv) {
		p.publishRGBExpand(resv)
	}
	Log.Infof("handleSplicingInChannelReady channel ready: %s", resv.ChannelId)
	detachOwner := ownedSpliceInReady(resv)
	resv.Status = RS_CLOSED
	if err := p.SaveWalletReservation(resv); err != nil {
		return err
	}
	if detachOwner {
		p.stripSettledRGBSplice(resv)
	}
	if resv.NeedSendSplicingTx {
		p.SendMessageToUpper(MSG_SPLICING_IN, resv.ChannelId)
	} else {
		p.SendMessageToUpper(MSG_EXPANDED, resv.ChannelId)
	}
	if resv.IsInitiator && resv.Channel != nil && resv.Channel.PeerRPC != nil {
		_ = resv.Channel.PeerRPC.SendActionResultNfty(resv.LocalWallet(), resv.Id, RESV_TYPE_SPLICING, 0, "")
	}
	p.DelResvWithId(resv.Id)
	p.notifyChannelStatus(&ActionStatusEvent{
		Event:    ACTION_STATUS_EVENT_COMPLETED,
		Resv:     resv,
		ResvType: RESV_TYPE_SPLICING,
		Status:   resv.Status,
	})
	return nil
}

// The terminal owner snapshot is durable by this stage. A newer operation
// or a detached old reservation must not mutate the current shared Channel.
func (p *Manager) stripSettledRGBSplice(resv *SplicingReservation) {
	c := resv.Channel
	if c == nil || c.rgbOwnerRef.Load() == nil {
		return
	}
	c.Mutex.Lock()
	defer c.Mutex.Unlock()
	if c.Status != CS_READY || p.GetChannel(c.ChannelId) != c || c.ResvId != 0 && c.ResvId != resv.Id {
		return
	}
	c.stripOwnedRGBLive()
}

func (p *Manager) HandleSplicingOutStarted(resv *SplicingReservation) error {
	if _, err := p.BroadcastTx_SatsNet(resv.AnchorTx); err != nil {
		Log.Errorf("BroadCastTx_SatsNet splicingout deanchor tx failed. %v", err)
		return err
	}
	p.enableUtxosInChannel(resv.ChannelId, resv.AnchorTx.TxID(), true)
	resv.Status = RS_SPLICINGOUT_ANCHOR_BROADCASTED
	return p.SaveWalletReservation(resv)
}

func (p *Manager) HandleSplicingOutDeAnchorConfirmed(resv *SplicingReservation) error {
	resv.Status = RS_SPLICINGOUT_ANCHOR_CONFIRMED
	if err := p.SaveWalletReservation(resv); err != nil {
		return err
	}
	broadcasted, err := p.BroadcastTxsIrreversibleL1(append(resv.PreTxs, resv.SplicingTx), "splicing-out")
	if err != nil {
		Log.Errorf("BroadCastTx splicing failed. %v", err)
		return err
	}
	if !broadcasted {
		return nil
	}
	p.FundingUtxoSpent(resv.Channel, resv.SplicingTx)
	p.ChanPointSpent(resv.Channel, resv.OldChanPoint)
	resv.Status = RS_SPLICINGOUT_BROADCASTED
	return p.SaveWalletReservation(resv)
}

func (p *Manager) HandleSplicingOutChannelReady(resv *SplicingReservation) error {
	importSettlement := func() error { return p.ImportSTPChannelSettlement(resv.SplicingTx, resv.AssetProofs) }
	handled, err := finishMonitoredSplice(p, resv, func(proofs map[string][]byte) error {
		return p.ImportSTPChannelSettlement(resv.SplicingTx, proofs)
	})
	if err != nil {
		return err
	}
	if handled {
		resv.Status = RS_CLOSED
		if !resv.AssetRecipientBound {
			if err := p.SaveWalletReservation(resv); err != nil {
				return err
			}
		}
		Log.Infof("handleSplicingOutChannelReady channel ready: %s", resv.ChannelId)
	} else if recipient := splicingRecipientProtocol(resv.AssetName); recipient != nil && resv.AssetRecipientBound {
		// Wait for the accepted recipient before importing the original
		// channel settlement. Both that work and notifications run outside
		// the adapter's final local branch gate.
		if err := recipient.settleSpliceRecipient(p, resv, importSettlement, func(batch indexer.WriteBatch) error {
			previous := resv.Status
			resv.Status = RS_CLOSED
			raw, err := EncodeToBytes(resv.GetStructInDB())
			resv.Status = previous
			if err != nil {
				return err
			}
			return batch.Put([]byte(GetResvKey(resv.GetType(), resv.GetId())), raw)
		}); err != nil {
			return err
		}
		resv.Status = RS_CLOSED
		Log.Infof("handleSplicingOutChannelReady channel ready: %s", resv.ChannelId)
	} else {
		if err := importSettlement(); err != nil {
			return err
		}
		Log.Infof("handleSplicingOutChannelReady channel ready: %s", resv.ChannelId)
		resv.Status = RS_CLOSED
		if err := p.SaveWalletReservation(resv); err != nil {
			return err
		}
	}
	if ordinaryPrivateSpliceOut(resv) {
		p.stripSettledRGBSplice(resv)
	}
	p.SendMessageToUpper(MSG_SPLICING_OUT, resv.ChannelId)
	if resv.IsInitiator && resv.Channel != nil && resv.Channel.PeerRPC != nil {
		_ = resv.Channel.PeerRPC.SendActionResultNfty(resv.LocalWallet(), resv.Id, RESV_TYPE_SPLICING, 0, "")
	}
	p.DelResvWithId(resv.Id)
	p.notifyChannelStatus(&ActionStatusEvent{
		Event:    ACTION_STATUS_EVENT_COMPLETED,
		Resv:     resv,
		ResvType: RESV_TYPE_SPLICING,
		Status:   resv.Status,
	})
	return nil
}

func (p *Manager) HandleClosingStarted(resv *ClosingReservation) error {
	txID, err := p.BroadcastTx_SatsNet(resv.DeAnchorTx)
	if err != nil {
		return err
	}
	Log.Infof("deanchor Tx broadcasted: %s", txID)
	resv.Channel.Status = CS_CLOSING_DEANCHOR_BROADCASTED
	return p.SaveChannelToDB(resv.Channel)
}

func (p *Manager) HandleClosingConfirmed(resv *ClosingReservation) error {
	resv.Channel.Status = CS_ANCHOR_CONFIRMED
	if err := p.SaveChannelToDB(resv.Channel); err != nil {
		return err
	}
	broadcasted, err := p.BroadcastTxsIrreversibleL1(append(resv.PreTxs, resv.Channel.ClosingTx), "cooperative close")
	if err != nil {
		Log.Errorf("BroadCastTx closingTx failed. %v", err)
		return err
	}
	if !broadcasted {
		return nil
	}
	resv.Channel.Status = CS_CLOSING_BROADCASTED
	return p.SaveChannelToDB(resv.Channel)
}

func (p *Manager) HandleChannelClosed(resv *ClosingReservation) error {
	if resv == nil || resv.Channel == nil {
		return fmt.Errorf("invalid closing reservation")
	}
	proofs := resv.Channel.ClosingAssetProofs
	if resv.RGBProofRef != ([32]byte{}) {
		if _, ok := p.forceCloseReady(resv.RGBProofRef); !ok {
			return errRGB11SpliceInPending
		}
		proofs = hideRGBProof(proofs)
	}
	if err := p.ImportSTPChannelSettlement(resv.Channel.ClosingTx, proofs); err != nil {
		return err
	}
	Log.Infof("channel closed: %s", resv.ChannelId)
	if resv.Channel.UpdateTime != 0 && resv.Channel.UpdateTime != resv.Id {
		return fmt.Errorf("stale closing reservation %d for channel generation %d", resv.Id, resv.Channel.UpdateTime)
	}
	resv.Channel.Status = CS_CLOSED
	resv.Channel.ResvId = 0
	if err := p.SaveChannelToDB(resv.Channel); err != nil {
		return err
	}
	resv.Status = RS_CLOSED
	if err := p.SaveWalletReservation(resv); err != nil {
		return err
	}
	p.SendMessageToUpper(MSG_CHANNEL_CLOSED, resv.ChannelId)
	if resv.IsInitiator && resv.Channel != nil && resv.Channel.PeerRPC != nil {
		_ = resv.Channel.PeerRPC.SendActionResultNfty(resv.LocalWallet(), resv.Id, RESV_TYPE_CLOSE, 0, "")
	}
	p.notifyChannelStatus(&ActionStatusEvent{
		Event:    ACTION_STATUS_EVENT_COMPLETED,
		Resv:     resv,
		ResvType: RESV_TYPE_CLOSE,
		Status:   resv.Status,
	})
	p.DelResvWithId(resv.Id)
	return nil
}
