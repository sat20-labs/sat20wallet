package wallet

import (
	"fmt"
	"strconv"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

func (p *Manager) ForcelyCloseChannel(channel *Channel, feeRate int64) (string, string, error) {
	if channel == nil {
		return "", "", fmt.Errorf("channel is nil")
	}
	channel.Mutex.Lock()
	defer channel.Mutex.Unlock()

	// A lost response may leave the installed channel at the previous height.
	// Recheck the durable local obligation under the channel lock before signing
	// or publishing anything, even when called directly with an old snapshot.
	stored, err := p.LoadChannelInDB(channel.ChannelId)
	if err != nil {
		return "", "", err
	}
	if stored.FundingTime != channel.FundingTime || stored.CommitHeight > channel.CommitHeight || preparedRecoveryTerminal(stored.Status) {
		return "", "", fmt.Errorf("stale or closed channel commitment")
	}
	recovered, err := p.loadSTPRevocationRecovery(stored)
	if err != nil {
		return "", "", err
	}
	if recovered == nil && (channel.CommitHeight != stored.CommitHeight || stored.LocalCommitment == nil || stored.LocalCommitment.CommitTx == nil || channel.LocalCommitment == nil || channel.LocalCommitment.CommitTx == nil || channel.LocalCommitment.CommitTx.TxHash() != stored.LocalCommitment.CommitTx.TxHash()) {
		return "", "", fmt.Errorf("local exit differs from durable channel commitment")
	}
	proofSource := stored
	if recovered != nil {
		proofSource = recovered
		previous, previousRef := channel.ChannelInDB, channel.rgbOwnerRef.Load()
		channel.ChannelInDB = *recovered
		channel.setRGBOwnerRef([32]byte{})
		defer func() {
			if channel.Status == CS_COMMIT_RECOVERY {
				channel.ChannelInDB = previous
				channel.rgbOwnerRef.Store(previousRef)
			}
		}()
	}
	// This local backup follows the exact candidate selected above. The
	// external peer/DKVS encoding is unchanged by the owner-local codec.
	if err := savePayChannelBackup(p.db, proofSource, canStoreRGBChan(proofSource)); err != nil {
		return "", "", err
	}
	commitTx := channel.LocalCommitment.CommitTx
	if commitTx == nil {
		return "", "", fmt.Errorf("can't find lastest commitment TX")
	}
	if ref := channel.rgbOwnerRef.Load(); ref != nil && missingLiveRGBBranch(channel, ref) {
		// VerifyTxWithChannel installs the peer witness. The force-close
		// package owns that witness; leave the committed owner graph intact.
		commitTx = commitTx.Copy()
	}
	if proofSource.LocalCommitment == nil || proofSource.LocalCommitment.CommitTx == nil ||
		proofSource.LocalCommitment.CommitTx.TxID() != commitTx.TxID() {
		return "", "", fmt.Errorf("local exit proof differs from exact durable commitment")
	}
	proofChannel := &Channel{ChannelInDB: *proofSource, manager: p, localWallet: channel.LocalWallet(), PeerRPC: channel.PeerRPC}
	closeProofs := proofSource.LocalCommitment.AssetProofs
	var ownerView stpAssetEvidenceView
	if recovered == nil {
		ownerView = p.rgbForceProofView(channel, commitTx, closeProofs)
	}
	err = p.verifySTPChannelProofsWithView(proofChannel, commitTx, closeProofs, STPOpForceClose, ownerView)
	if err != nil && ownerView != nil && ownerView.complete() != nil {
		// A concurrent RGB rewind must not add a readiness prerequisite to
		// emergency exit. Let the owner use its existing validation instead.
		err = p.verifySTPChannelProofs(proofChannel, commitTx, closeProofs, STPOpForceClose)
	}
	if err != nil {
		return "", "", err
	}

	prevFetcher := channel.GetCommitmentPrefetchor()
	var txs []*wire.MsgTx
	if err := verifySTPParents(channel); err != nil {
		return "", "", err
	}
	txs = append(txs, cloneSTPBitcoinChain(channel.FundingParents)...)
	if len(channel.LocalCommitment.PrevTxs) != 0 {
		for _, tx := range channel.LocalCommitment.PrevTxs {
			output := indexer.GenerateTxOutput(tx, 0)
			prevFetcher.AddPrevOut(*output.OutPoint(), output.TxOut())
			if len(tx.TxOut) == 2 {
				output := indexer.GenerateTxOutput(tx, 1)
				prevFetcher.AddPrevOut(*output.OutPoint(), output.TxOut())
			}

			if err := VerifySignedTx(tx, prevFetcher); err != nil {
				Log.Errorf("ForcelyCloseChannel VerifySignedTx previous tx failed, %v", err)
				return "", "", err
			}
			txs = append(txs, tx)
		}
	}
	if err := VerifyTxWithChannel(channel, commitTx, prevFetcher, channel.LocalCommitment.CommitSig); err != nil {
		return "", "", err
	}

	deAnchorTx := channel.LocalCommitment.DeAnchorTx
	if deAnchorTx == nil {
		return "", "", fmt.Errorf("can't find lastest commitment deAnchor TX")
	}

	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}

	resv := &ClosingReservation{
		ClosingDataInDB: ClosingDataInDB{
			ReservationBase: NewReservationBase(p.GenerateNewResvId(), true, 0, p.wallet),
			ChannelId:       channel.ChannelId,
			FeeRate:         feeRate,
			CloseTx:         commitTx,
			AssetProofs:     cloneSTPAssetProofs(closeProofs),
			DeAnchorTx:      deAnchorTx,
		},
		Channel: channel,
	}
	resv.InitRuntime()
	logID := p.beginOperationLogBestEffort(OperationLogCreate{
		Category: "channel",
		Action:   "force_close_channel",
		Title:    "Force close channel",
		Summary:  "Broadcasting the latest commitment transaction",
		Parameters: map[string]string{
			"channel_id": channel.ChannelId,
			"fee_rate":   strconv.FormatInt(feeRate, 10),
		},
	})
	p.bindOperationLogReservationBestEffort(logID, RESV_TYPE_CLOSE, resv.Id)
	if usesRecoveryClose(resv) {
		// A locally initiated close publishes only this main commitment and
		// its required Prev/Next chain. Others remain pre-signed client
		// recovery packages: the client uses them after observing the exact
		// remote server commitment confirmed, not in this parent broadcast.
		resv.PreTxs = append(txs, commitTx)
		resv.PreTxs = append(resv.PreTxs, channel.LocalCommitment.NextTxs...)
		// Both transactions and the proof are durable before either chain can
		// observe a spend. A lost broadcast response leaves this exact package
		// pending for the same monitor that restores it after a restart.
		err := p.startForceCloseLocked(resv)
		if channel.Status != CS_CLOSE_FORCELY_BROADCASTED {
			return "", "", err
		}
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{
			Status: OperationLogRunning, Message: "Force-close package saved; monitoring both chain confirmations", TxID: commitTx.TxID(),
			Details: map[string]string{"commit_txid": commitTx.TxID(), "deanchor_txid": deAnchorTx.TxID()},
		})
		return commitTx.TxID(), deAnchorTx.TxID(), err
	}

	PrintJsonTx_SatsNet(resv.DeAnchorTx, "forcely close deAnchorTx")
	deAnchorTxId, err := p.BroadcastTx_SatsNet(resv.DeAnchorTx)
	if err != nil {
		Log.Errorf("BroadCastTx_SatsNet %s failed. %v", resv.DeAnchorTx.TxID(), err)
	} else {
		Log.Infof("deanchor Tx broadcasted: %s", deAnchorTxId)
	}

	PrintJsonTx(commitTx, "forcely closeTx")
	txs = append(txs, commitTx)
	txs = append(txs, channel.LocalCommitment.NextTxs...)
	broadcasted, err := p.BroadcastTxsIrreversibleL1(txs, "force close")
	if err != nil {
		Log.Errorf("BroadcastTxs %s failed, %v, try with other btc node", commitTx.TxID(), err)
		for _, preTx := range channel.LocalCommitment.PrevTxs {
			if err = BroadcastTxByOtherProvider(preTx); err != nil {
				Log.Errorf("BroadcastTxByOtherProvider %s failed. %v", preTx.TxID(), err)
				p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
				return "", "", err
			}
			Log.Infof("pre Tx broadcasted: %s", preTx.TxID())
		}
		if err = BroadcastTxByOtherProvider(commitTx); err != nil {
			Log.Errorf("BroadCastTx commitTx %s failed. %v", commitTx.TxID(), err)
			p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
			return "", "", err
		}
		for _, nextTx := range channel.LocalCommitment.NextTxs {
			if err = BroadcastTxByOtherProvider(nextTx); err != nil {
				Log.Errorf("BroadcastTxByOtherProvider %s failed. %v", nextTx.TxID(), err)
				p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
				return "", "", err
			}
			Log.Infof("pre Tx broadcasted: %s", nextTx.TxID())
		}
		broadcasted = true
	}

	if !broadcasted {
		Log.Warnf("force close %s broadcast result is unknown, keep pending for retry", commitTx.TxID())
	}
	Log.Infof("commitTx Tx broadcasted or pending: %s", commitTx.TxID())
	message := "Commitment transaction broadcast; waiting for confirmation"
	if !broadcasted {
		message = "Commitment broadcast result is uncertain; monitoring for confirmation"
	}
	p.updateOperationLogBestEffort(logID, OperationLogUpdate{
		Status:  OperationLogRunning,
		Message: message,
		TxID:    commitTx.TxID(),
		Details: map[string]string{
			"commit_txid":   commitTx.TxID(),
			"deanchor_txid": deAnchorTxId,
		},
	})

	p.AddResv(resv)
	p.DisableChannel(channel)
	channel.Status = CS_CLOSE_FORCELY_BROADCASTED
	channel.UpdateTime = resv.Id
	channel.ClosingTx = commitTx
	resv.Status = ResvStatus(channel.Status)
	if err := p.SaveWalletReservation(resv); err != nil {
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
		return "", "", err
	}
	if err := p.SaveChannelToDB(channel); err != nil {
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
		return "", "", err
	}

	if channel.IsInitiator && channel.PeerRPC != nil {
		_ = channel.PeerRPC.SendActionResultNfty(resv.LocalWallet(), 0, RESV_TYPE_CLOSE, 1, channel.ChannelId)
	}

	return commitTx.TxID(), deAnchorTxId, err
}

func (p *Manager) CloserForcelyClose(channelID string, feeRate int64) (string, string, error) {
	channel := p.GetChannel(channelID)
	if channel == nil {
		return "", "", fmt.Errorf("can't find channel %s", channelID)
	}
	if channel.Status < CS_READY && channel.Status != CS_COMMIT_RECOVERY {
		return "", "", fmt.Errorf("channel %s invalid status %d", channelID, channel.Status)
	}

	return p.ForcelyCloseChannel(channel, feeRate)
}

func BroadcastTxByOtherProvider(tx *wire.MsgTx) error {
	txHex, err := EncodeMsgTx(tx)
	if err != nil {
		return err
	}

	var mempoolRPC *RESTClient
	var blockstreamRPC *RESTClient

	http := NewHTTPClient()
	if IsTestNet() {
		blockstreamRPC = NewRESTClient("https", "blockstream.info", "testnet4/api", http)
	} else {
		blockstreamRPC = NewRESTClient("https", "blockstream.info", "api", http)
	}

	if blockstreamRPC != nil {
		url := blockstreamRPC.GetUrl("/tx")
		txId, err := blockstreamRPC.Http.SendPostRequest(url, []byte(txHex))
		if err != nil {
			Log.Errorf("broadcast by blockstream failed, %v", err)
		} else {
			Log.Infof("broadcast by blockstream succed, %s", txId)
			return nil
		}
	}

	if mempoolRPC != nil {
		url := mempoolRPC.GetUrl("/tx")
		txId, err := mempoolRPC.Http.SendPostRequest(url, []byte(txHex))
		if err != nil {
			Log.Errorf("broadcast by mempool failed, %v", err)
		} else {
			Log.Infof("broadcast by mempool succed, %s", txId)
			return nil
		}
	}

	return fmt.Errorf("broadcast tx %s failed", tx.TxID())
}

func (p *Manager) HandleChannelForceCloseConfirmed(resv *ClosingReservation) error {
	if resv == nil || resv.Channel == nil || resv.Channel.ClosingTx == nil {
		return fmt.Errorf("invalid force close reservation")
	}
	if usesRecoveryClose(resv) {
		resv.Lock()
		defer resv.Unlock()
		resv.Channel.Mutex.Lock()
		defer resv.Channel.Mutex.Unlock()
		height, confirmed := p.forceCloseConfirmationHeight(resv)
		if !confirmed {
			return fmt.Errorf("channel force-close transaction is awaiting confirmation")
		}
		return p.forceCloseConfirmedLocked(resv, height)
	}
	if err := p.ImportSTPChannelSettlement(resv.Channel.ClosingTx, resv.AssetProofs); err != nil {
		return err
	}

	Log.Warnf("channel %s forcely close confirmed", resv.Channel.ChannelId)
	p.SendMessageToUpper(MSG_CHANNEL_FORCELY_CLOSED, resv.Channel.ClosingTx.TxID())

	resv.Channel.Status = CS_CLOSE_FORCELY_CONFIRMED
	if err := p.SaveChannelToDB(resv.Channel); err != nil {
		return err
	}
	resv.Status = ResvStatus(resv.Channel.Status)

	height, err := p.GetIndexerRPCClient().GetTxHeight(resv.Channel.ClosingTx.TxID())
	if err != nil {
		return err
	}
	resv.CloseHeight = height
	p.updateOperationLogByReservationBestEffort(RESV_TYPE_CLOSE, resv.Id, OperationLogUpdate{
		Status:  OperationLogRunning,
		Message: "Commitment confirmed; waiting for CSV delay before sweep",
		Details: map[string]string{
			"commit_txid":  resv.Channel.ClosingTx.TxID(),
			"close_height": strconv.Itoa(height),
			"csv_delay":    strconv.Itoa(int(resv.Channel.CsvDelay)),
		},
	})
	return p.SaveWalletReservation(resv)
}

func (p *Manager) HandleChannelForceCloseWaitToSweep(resv *ClosingReservation, height int) error {
	if resv == nil || resv.Channel == nil {
		return fmt.Errorf("invalid force close reservation")
	}
	if usesRecoveryClose(resv) {
		_, err := p.RetryForceClose(resv)
		return err
	}
	if height-resv.CloseHeight <= int(resv.Channel.CsvDelay) {
		return nil
	}

	Log.Warnf("channel %s forcely close start to sweep output", resv.Channel.ChannelId)
	if !resv.Channel.IsInitiator {
		return nil
	}

	sweepTxPackage, err := p.BuildSignedSweepTxForClient(resv.Channel, height, p.GetFeeRate())
	if err != nil {
		Log.Errorf("BuildSignedSweepTxForClient failed. %v", err)
		return err
	}
	if sweepTxPackage == nil || sweepTxPackage.SweepTx == nil {
		Log.Warningf("output too small to sweep")
		p.updateOperationLogByReservationBestEffort(RESV_TYPE_CLOSE, resv.Id, OperationLogUpdate{
			Status:  OperationLogRunning,
			Message: "CSV delay passed; no separate sweep transaction is required",
		})
		return p.HandleChannelForceCloseSweepConfirmed(resv)
	}

	broadcasted, err := p.BroadcastTxsIrreversibleL1(sweepTxPackage.Txs, "force close sweep")
	if err != nil {
		Log.Errorf("BroadCastTx sweep Tx failed. %v", err)
		return err
	}
	if !broadcasted {
		return nil
	}

	resv.Channel.ClosingTx = sweepTxPackage.SweepTx
	resv.AssetProofs = cloneSTPAssetProofs(sweepTxPackage.AssetProofs)
	resv.Channel.Status = CS_CLOSE_FORCELY_SWEEP_BROADCASTED
	resv.Status = ResvStatus(resv.Channel.Status)
	p.updateOperationLogByReservationBestEffort(RESV_TYPE_CLOSE, resv.Id, OperationLogUpdate{
		Status:  OperationLogRunning,
		Message: "CSV delay passed; sweep transaction broadcast",
		TxID:    sweepTxPackage.SweepTx.TxID(),
		Details: map[string]string{"sweep_txid": sweepTxPackage.SweepTx.TxID()},
	})
	if err := p.SaveChannelToDB(resv.Channel); err != nil {
		return err
	}
	return p.SaveWalletReservation(resv)
}

func (p *Manager) HandleChannelForceCloseSweepConfirmed(resv *ClosingReservation) error {
	if resv == nil || resv.Channel == nil || resv.Channel.ClosingTx == nil {
		return fmt.Errorf("invalid force close reservation")
	}
	if usesRecoveryClose(resv) {
		resv.Lock()
		defer resv.Unlock()
		resv.Channel.Mutex.Lock()
		defer resv.Channel.Mutex.Unlock()
		return p.forceCloseCompletedLocked(resv)
	}
	if err := p.ImportSTPChannelSettlement(resv.Channel.ClosingTx, resv.AssetProofs); err != nil {
		return err
	}

	Log.Warnf("channel %s forcely close sweep confirmed", resv.Channel.ChannelId)
	channel := resv.Channel
	if channel.UpdateTime != 0 && channel.UpdateTime != resv.Id {
		return fmt.Errorf("stale force-close reservation %d for channel generation %d", resv.Id, channel.UpdateTime)
	}
	channel.Status = CS_CLOSED_FORCELY
	channel.ResvId = 0
	if err := p.SaveChannelToDB(channel); err != nil {
		return err
	}
	resv.Status = RS_CLOSED
	if err := p.SaveWalletReservation(resv); err != nil {
		return err
	}
	p.SendMessageToUpper(MSG_CHANNEL_SWEPT, channel.ClosingTx.TxID())
	p.updateOperationLogByReservationBestEffort(RESV_TYPE_CLOSE, resv.Id, OperationLogUpdate{
		Status:  OperationLogSucceeded,
		Message: "Force close completed; funds are spendable",
		TxID:    channel.ClosingTx.TxID(),
		Result: map[string]string{
			"channel_id": channel.ChannelId,
			"txid":       channel.ClosingTx.TxID(),
		},
	})
	p.DelResvWithId(resv.Id)
	return nil
}
