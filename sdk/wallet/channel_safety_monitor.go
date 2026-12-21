package wallet

import (
	"context"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/wire"
)

// HandleChannelSafetyStatus is the SDK-owned client watchtower tick. It must
// work without a PWA/Agent call and without an upper transcend monitor.
func (p *Manager) HandleChannelSafetyStatus() {
	if p == nil || p.l1IndexerClient == nil {
		return
	}

	funding := make(map[string]*Channel)
	for _, channel := range p.GetAllChannels() {
		if channel == nil {
			continue
		}
		if handled, err := p.RetryPreparedRecovery(channel); handled {
			if err != nil {
				Log.Errorf("channel %s prepared recovery failed: %v", channel.ChannelId, err)
			}
			continue
		}
		channel.Mutex.RLock()
		if p.GetChannel(channel.ChannelId) != channel {
			channel.Mutex.RUnlock()
			continue
		}
		if channel.Status == CS_READY || channel.Status == CS_COMMIT_RECOVERY {
			if channel.ChanPoint != nil && channel.ChanPoint.OutPointStr != "" {
				funding[channel.ChanPoint.OutPointStr] = channel
			}
			for name, outputs := range channel.FundingUtxos {
				// BRC20 funding outputs may be consumed by transfer inscription
				// construction and are not reliable channel-close sentinels.
				if STPPolicyFor(&name).AccountBased {
					continue
				}
				for _, output := range outputs {
					if output != nil && output.OutPointStr != "" {
						funding[output.OutPointStr] = channel
					}
				}
			}
		}
		channel.Mutex.RUnlock()
	}
	if len(funding) == 0 {
		return
	}

	outpoints := make([]string, 0, len(funding))
	for outpoint := range funding {
		outpoints = append(outpoints, outpoint)
	}
	existing, err := p.l1IndexerClient.GetExistingUtxos(outpoints)
	if err != nil {
		Log.Warnf("channel safety monitor GetExistingUtxos failed. %v", err)
		return
	}
	for _, outpoint := range existing {
		delete(funding, outpoint)
	}
	for outpoint, channel := range funding {
		// GetTxOutput waits for the indexer's reorg barrier. Read the
		// index directly so a wallet-local copy cannot mask a spend.
		output, err := p.l1IndexerClient.getIndexedTxOutput(outpoint)
		if err == nil && output != nil && output.OutPointStr == outpoint {
			continue
		}
		// A missing row alone proves neither a spend nor a confirmed
		// funding transaction. Neither check needs the spender's ID.
		status, err := p.l1IndexerClient.GetBitcoinUTXOStatus(outpoint)
		if err != nil {
			if !isChannelFundingTxNotIndexedYetError(err) {
				Log.Warnf("channel safety monitor funding status unavailable for %s: %v", outpoint, err)
			}
			continue
		}
		if status == nil || status.Outpoint != outpoint || status.Error != "" ||
			!status.Exists || status.Unspent || status.Confirmations <= 0 {
			continue
		}
		if err := p.HandleUnexpectedChannelClose(channel, "", outpoint); err != nil {
			Log.Errorf("channel %s unexpected close handling failed for %s. %v",
				channel.ChannelId, outpoint, err)
		}
	}
}

func isChannelFundingTxNotIndexedYetError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not be indexed yet") ||
		strings.Contains(msg, "not indexed yet")
}

type channelSafetyGeneration struct {
	channelID  string
	status     ChannelStatus
	height     int
	localTxID  string
	remoteTxID string
}

func captureChannelSafetyGeneration(channel *Channel) (channelSafetyGeneration, error) {
	channel.Mutex.RLock()
	defer channel.Mutex.RUnlock()
	if channel.LocalCommitment == nil || channel.LocalCommitment.CommitTx == nil ||
		channel.RemoteCommitment == nil || channel.RemoteCommitment.CommitTx == nil {
		return channelSafetyGeneration{}, fmt.Errorf("channel %s commitment state is incomplete", channel.ChannelId)
	}
	return channelSafetyGeneration{
		channelID: channel.ChannelId, status: channel.Status, height: channel.CommitHeight,
		localTxID:  channel.LocalCommitment.CommitTx.TxID(),
		remoteTxID: channel.RemoteCommitment.CommitTx.TxID(),
	}, nil
}

func channelSafetyGenerationMatches(channel *Channel, expected channelSafetyGeneration) bool {
	return channel != nil && channel.ChannelId == expected.channelID &&
		channel.CommitHeight == expected.height &&
		channel.LocalCommitment != nil && channel.LocalCommitment.CommitTx != nil &&
		channel.RemoteCommitment != nil && channel.RemoteCommitment.CommitTx != nil &&
		channel.LocalCommitment.CommitTx.TxID() == expected.localTxID &&
		channel.RemoteCommitment.CommitTx.TxID() == expected.remoteTxID
}

func channelSafetyTransitionMatches(channel *Channel, expected channelSafetyGeneration) bool {
	return channelSafetyGenerationMatches(channel, expected) && channel.Status == expected.status
}

// HandleUnexpectedChannelClose identifies the commitment that spent channel
// funding and lets the SDK complete the corresponding recovery automatically.
func (p *Manager) HandleUnexpectedChannelClose(channel *Channel, txid string, spentOutpoints ...string) error {
	if channel == nil {
		return fmt.Errorf("channel is nil")
	}
	generation, err := captureChannelSafetyGeneration(channel)
	if err != nil {
		return err
	}
	if p.GetChannel(channel.ChannelId) != channel {
		return nil // The observation belongs to a replaced pre-operation instance.
	}
	if generation.status <= CS_CLOSED {
		return nil
	}
	if txid == "" {
		switch {
		case p.GetIndexerRPCClient().IsTxConfirmed(generation.remoteTxID):
			txid = generation.remoteTxID
		case p.GetIndexerRPCClient().IsTxConfirmed(generation.localTxID):
			return nil // The persisted force-close reservation handles our tx.
		default:
			tower := p.GetWatchTower()
			if tower == nil {
				return fmt.Errorf("watchtower is not initialized")
			}
			txid = tower.FindConfirmedCommitTxBySpentUtxos(generation.channelID, spentOutpoints)
			if txid == "" {
				return fmt.Errorf("funding outpoint spent but no confirmed commitment found: %v", spentOutpoints)
			}
		}
	}

	switch txid {
	case generation.localTxID:
		return nil
	case generation.remoteTxID:
		return p.finalizePeerForceClose(channel, generation, txid)
	default:
		return p.handleRevokedCommitment(channel, generation, txid)
	}
}

func (p *Manager) finalizePeerForceClose(channel *Channel, generation channelSafetyGeneration, txid string) error {
	if usesRecoveryClose(&ClosingReservation{Channel: channel}) {
		// The latest peer commitment is valid, but the channel receipt must be
		// imported from the actual confirmed witness before terminal cleanup.
		// Keep a durable monitor task even if the second chain/indexer lags.
		for _, pending := range p.GetClosingReservations() {
			if pending != nil && pending.ChannelId == channel.ChannelId && usesRecoveryClose(pending) {
				_, err := p.RetryForceClose(pending)
				return err
			}
		}
		if p.GetIndexerRPCClient() == nil || !p.GetIndexerRPCClient().IsTxConfirmed(txid) {
			return fmt.Errorf("peer channel force-close is awaiting confirmation")
		}
		raw, err := p.GetIndexerRPCClient().GetRawTx(txid)
		if err != nil {
			return err
		}
		actual, err := DecodeMsgTx(raw)
		if err != nil || actual.TxID() != txid {
			return fmt.Errorf("peer channel force-close canonical transaction is unavailable")
		}
		channel.Mutex.RLock()
		loadSnapshot, snapshotCurrent := capturePeerCloseSnapshot(channel)
		channel.Mutex.RUnlock()
		var proofFrame *ChannelInDB
		if loadSnapshot != nil {
			proofFrame, err = loadSnapshot(p)
			if err != nil {
				return err
			}
		}
		channel.Mutex.Lock()
		if p.GetChannel(channel.ChannelId) != channel || !channelSafetyTransitionMatches(channel, generation) ||
			snapshotCurrent != nil && !snapshotCurrent() {
			channel.Mutex.Unlock()
			return fmt.Errorf("channel changed during peer channel force-close")
		}
		proofs := channel.RemoteCommitment.AssetProofs
		if proofFrame != nil {
			if proofFrame.RemoteCommitment == nil || proofFrame.RemoteCommitment.CommitTx == nil ||
				proofFrame.RemoteCommitment.CommitTx.TxID() != txid {
				channel.Mutex.Unlock()
				return fmt.Errorf("peer force-close changed its exact owner proof parent")
			}
			proofs = proofFrame.RemoteCommitment.AssetProofs
		}
		packageTxs := []*wire.MsgTx{actual}
		packageTxs = append(packageTxs, channel.RemoteCommitment.NextTxs...)
		// Observing the server's current main is not the client's choice to
		// withdraw. Protocol successors remain automatic; signed Others and
		// the auxiliary recovery branches stay intact on the commitment for an explicit choice.
		if !channel.IsInitiator {
			packageTxs = appendCommitmentOtherTxs(packageTxs, channel.RemoteCommitment)
		}
		fetcher := channel.GetCommitmentPrefetchor()
		AddTxOutputsToPrevFetcher(fetcher, actual)
		for _, successor := range packageTxs[1:] {
			if successor == nil {
				channel.Mutex.Unlock()
				return fmt.Errorf("missing signed peer force-close recovery transaction")
			}
			if err := VerifySignedTx(successor, fetcher); err != nil {
				channel.Mutex.Unlock()
				return fmt.Errorf("peer force-close recovery is not fully signed: %w", err)
			}
			AddTxOutputsToPrevFetcher(fetcher, successor)
		}
		resv := &ClosingReservation{ClosingDataInDB: ClosingDataInDB{
			ReservationBase: NewReservationBase(p.GenerateNewResvId(), false, 0, channel.LocalWallet()),
			ChannelId:       channel.ChannelId, CloseTx: actual, PreTxs: packageTxs,
			AssetProofs: cloneSTPAssetProofs(proofs),
			DeAnchorTx:  channel.RemoteCommitment.DeAnchorTx,
		}, Channel: channel}
		err = p.persistForceCloseLocked(resv, resv.ClosingDataInDB, CS_CLOSE_FORCELY_SWEEP_BROADCASTED)
		channel.Mutex.Unlock()
		if err != nil {
			return err
		}
		_, err = p.RetryForceClose(resv)
		return err
	}
	if err := p.persistTerminalTransition(channel, generation, CS_CLOSED_FORCELY); err != nil {
		return err
	}
	p.SendMessageToUpper(MSG_CHANNEL_FORCELY_CLOSED, txid)
	if tower := p.GetWatchTower(); tower != nil {
		return tower.CleanAllCommitTx(channel.ChannelId)
	}
	return nil
}

func (p *Manager) handleRevokedCommitment(channel *Channel, generation channelSafetyGeneration, commitTxID string) error {
	tower := p.GetWatchTower()
	if tower == nil {
		return fmt.Errorf("watchtower is not initialized")
	}
	storedChannelID, txs, err := tower.GetPunishTx(commitTxID)
	if err != nil {
		return err
	}
	if storedChannelID != generation.channelID {
		return fmt.Errorf("commit tx %s does not belong to channel %s", commitTxID, generation.channelID)
	}
	// Persist retry intent before changing terminal channel state. A restart in
	// any later failure window can therefore resume the idempotent broadcast.
	if err := tower.markPunishPending(commitTxID); err != nil {
		return err
	}
	if err := p.persistTerminalTransition(channel, generation, CS_CLOSED_UNEXPECTED); err != nil {
		_ = tower.SetBroadcastedFlag(commitTxID)
		return err
	}
	p.SendMessageToUpper(MSG_CHANNEL_UNEXPECTEDLY_CLOSED, commitTxID)

	broadcasted, err := p.broadcastPunishPackage(txs, "punish")
	if err != nil || !broadcasted {
		if flagErr := tower.SetBroadcastedFlag(commitTxID); flagErr != nil {
			return flagErr
		}
		return err
	}
	if err := p.completePunishBroadcast(generation.channelID, commitTxID, lastSafetyTxIdFromTxs(txs)); err != nil {
		if retryErr := tower.SetBroadcastedFlag(commitTxID); retryErr != nil {
			return retryErr
		}
		return err
	}
	return nil
}

func (p *Manager) completePunishBroadcast(channelID, commitTxID, punishTxID string) error {
	var notify bool
	if err := p.completePunishBroadcastState(channelID, commitTxID, &notify); err != nil {
		return err
	}
	if notify {
		p.SendMessageToUpper(MSG_CHANNEL_PUNISHED, punishTxID)
	}
	return nil
}

func (p *Manager) completePunishBroadcastState(channelID, commitTxID string, notice ...*bool) error {
	tower := p.GetWatchTower()
	if tower == nil {
		return fmt.Errorf("watchtower is not initialized")
	}
	channel := p.FindChannel(channelID)
	if channel == nil {
		return fmt.Errorf("channel %s not found while completing punish", channelID)
	}
	generation, err := captureChannelSafetyGeneration(channel)
	if err != nil {
		return err
	}
	if err := p.persistTerminalTransition(channel, generation, CS_CLOSED_UNEXPECTED); err != nil {
		return err
	}
	deferred, err := punishNeedsSettlement(p.db, channelID, commitTxID)
	if err != nil {
		return err
	}
	if err := tower.completePunishCleanup(channelID, commitTxID, !deferred); err != nil {
		return err
	}
	if len(notice) != 0 {
		*notice[0] = !deferred
	}
	return nil
}

func (p *Manager) persistTerminalTransition(channel *Channel, expected channelSafetyGeneration, status ChannelStatus) error {
	var buf []byte
	var backupHandler ChannelBackupHandler
	if err := func() error {
		channel.Mutex.Lock()
		defer channel.Mutex.Unlock()
		if !channelSafetyTransitionMatches(channel, expected) {
			return fmt.Errorf("channel %s changed during safety handling", expected.channelID)
		}
		// Prepare detached bytes. A failed local write never publishes a new RAM state.
		candidate := channel.ChannelInDB
		candidate.Status = status
		encoded, err := EncodeToBytes(&candidate)
		if err != nil {
			return err
		}
		var snapshot ChannelInDB
		if err := DecodeFromBytes(encoded, &snapshot); err != nil {
			return err
		}
		p.mutex.Lock()
		defer p.mutex.Unlock()
		current := p.channelMap[expected.channelID]
		if current != nil && current != channel {
			return fmt.Errorf("channel %s runtime generation changed during safety handling", expected.channelID)
		}
		// Only a local DB write is inside this publication boundary. Readers of
		// the active index cannot observe the durable terminal with the old map.
		if err := p.SaveChannelInDB(&snapshot); err != nil {
			stored, loadErr := p.LoadChannelInDB(expected.channelID)
			if loadErr != nil || stored.Status != status || !channelSafetyGenerationMatches(&Channel{ChannelInDB: *stored}, expected) {
				return fmt.Errorf("persist terminal channel %s failed: %w", expected.channelID, err)
			}
		}
		channel.Status = status
		if current == channel {
			p.removeChannelLocked(channel)
		}
		buf, backupHandler = encoded, p.channelBackupHandler
		return nil
	}(); err != nil {
		return err
	}
	// Optional backup and all caller notifications are outside local locks.
	if backupHandler != nil {
		if err := backupHandler.BackupChannel(channel, buf); err != nil {
			Log.Warningf("backup terminal channel %s failed. %v", expected.channelID, err)
		}
	}
	return nil
}

func (p *Manager) broadcastPunishPackage(txs []*wire.MsgTx, action string) (bool, error) {
	return p.broadcastPunishPackageContext(context.Background(), txs, action)
}

func (p *Manager) broadcastPunishPackageContext(ctx context.Context, txs []*wire.MsgTx, action string) (bool, error) {
	for _, tx := range txs {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if tx == nil {
			continue
		}
		if p.isL1TxVisibleContext(ctx, tx.TxID()) {
			continue
		}
		broadcasted, err := p.BroadcastTxsIrreversibleL1Context(ctx, []*wire.MsgTx{tx}, action)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if p.isL1TxVisibleContext(ctx, tx.TxID()) {
				continue
			}
			return false, err
		}
		if !broadcasted && !p.isL1TxVisibleContext(ctx, tx.TxID()) {
			return false, nil
		}
	}
	return true, nil
}

func (p *Manager) isL1TxVisible(txID string) bool {
	return p.isL1TxVisibleContext(context.Background(), txID)
}

func (p *Manager) isL1TxVisibleContext(ctx context.Context, txID string) bool {
	if txID == "" || p.GetIndexerRPCClient() == nil {
		return false
	}
	_, err := getRawTxWithContext(ctx, p.GetIndexerRPCClient(), txID)
	return err == nil
}

func lastSafetyTxIdFromTxs(txs []*wire.MsgTx) string {
	for i := len(txs) - 1; i >= 0; i-- {
		if txs[i] != nil {
			return txs[i].TxID()
		}
	}
	return ""
}
