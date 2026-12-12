package wallet

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	swire "github.com/sat20-labs/satoshinet/wire"
)

func (p *Manager) IsCoreChannel(channel *Channel) bool {
	if p.IsBootstrapNode() {
		return true
	}
	if p.ServerIsBootstrapNode() {
		return channel != nil && channel.IsInitiator
	}
	return false
}

func (p *Manager) AllowClose(resv *ClosingReservation) error {
	if resv == nil || resv.Channel == nil {
		return fmt.Errorf("invalid closing reservation")
	}
	if err := p.rejectUnfinishedChannelLifecycle(resv.Channel.ChannelId); err != nil {
		return err
	}
	if p.IsCoreChannel(resv.Channel) {
		return fmt.Errorf("can't close core channel rightnow")
	}
	return nil
}

func (p *Manager) CreateCoopCloseTx(channel *Channel, toDAOPkScript, revealKey []byte,
	feeRate int64, owner ...*ChannelReservationEvidence) (*wire.MsgTx, []*InscribeResv, error) {
	var view stpAssetEvidenceView
	if len(owner) != 0 && owner[0] != nil {
		view = owner[0].useView()
	}

	remotePubKey := channel.RemoteChanCfg.PaymentKey
	localPubKey := channel.LocalChanCfg.PaymentKey

	toLocalScript, err := GetP2TRpkScript(localPubKey)
	if err != nil {
		return nil, nil, err
	}

	toRemoteScript, err := GetP2TRpkScript(remotePubKey)
	if err != nil {
		return nil, nil, err
	}

	var localBalance, remoteBalance map[AssetName]*Decimal
	if channel.IsInitiator {
		localBalance = channel.GetCommitLocalBalance()
		remoteBalance = channel.GetCommitRemoteBalance()
	} else {
		localBalance = channel.GetCommitRemoteBalance()
		remoteBalance = channel.GetCommitLocalBalance()
		toLocalScript = toRemoteScript
	}
	toRemoteScript = toDAOPkScript

	var weightEstimate utils.TxWeightEstimator
	closingTx := wire.NewMsgTx(2)

	assetReq := STPAssetCommitmentRequest{
		Operation: STPOpCoopClose, Channel: channel, Tx: closingTx,
		LocalBalance: localBalance, RemoteBalance: remoteBalance,
		LocalScript: toLocalScript, RemoteScript: toRemoteScript,
		RevealKey: revealKey, FeeRate: feeRate, Weight: &weightEstimate,
	}
	assetPlans, err := p.planSTPCommitAssetsWithView(assetReq, view)
	if err != nil {
		return nil, nil, err
	}
	var inscribes []*InscribeResv
	var extraStubs []*TxOutput
	var plainSats int64
	for _, item := range assetPlans {
		inscribes = append(inscribes, item.plan.PrevTxs...)
		extraStubs = append(extraStubs, item.plan.PlainInputs...)
		plainSats += item.plan.ExtraPlainSats + item.plan.InitiatorPlainSats
	}
	plainSats += AddCommitmentPlainAndStubInputs(closingTx, channel, extraStubs, &weightEstimate)

	localPlainValue := localBalance[PLAIN_ASSET].Int64() + plainSats
	remotePlainValue := remoteBalance[PLAIN_ASSET].Int64()

	if remotePlainValue >= 330 {
		txOutRemote := &wire.TxOut{PkScript: toRemoteScript, Value: remotePlainValue}
		closingTx.AddTxOut(txOutRemote)
		weightEstimate.AddTxOutput(txOutRemote)
	}

	txOutLocal := &wire.TxOut{PkScript: toLocalScript, Value: localPlainValue}
	weightEstimate.AddTxOutput(txOutLocal)
	requiredFee := weightEstimate.Fee(feeRate)
	localPlainValue -= requiredFee
	if localPlainValue >= 330 {
		txOutLocal.Value = localPlainValue
		closingTx.AddTxOut(txOutLocal)
	}

	for _, item := range assetPlans {
		if err := item.protocol.CompleteRecovery(p, assetReq, item.plan); err != nil {
			return nil, nil, err
		}
	}
	if err := verifySTPCommitmentAssets(assetReq, assetPlans); err != nil {
		return nil, nil, err
	}
	channel.ClosingAssetProofs, err = collectSTPAssetProofs(assetPlans)
	if err != nil {
		return nil, nil, err
	}

	if err := completeSTPAssetView(view); err != nil {
		return nil, nil, err
	}
	PrintJsonTx(closingTx, "co-closing")
	Log.Infof("closeTx(%d->%d): feeRate=%d, requiredFee=%d", len(closingTx.TxIn), len(closingTx.TxOut), feeRate, requiredFee)
	return closingTx, inscribes, nil
}

func (p *Manager) FunderProcessClosingSigned(resv *ClosingReservation) (*wwire.ClosingSigned, error) {
	remoteSig := resv.RemoteSigned

	closingTx, inscribes, err := p.CreateCoopCloseTx(resv.Channel, p.GetDAOPkScript(resv.Channel), resv.RevealPrivKey, resv.Req.FeeRate, resv.CloseEvidence)
	if err != nil {
		return nil, err
	}
	resv.Inscribes = inscribes

	sig, preTxs, preLocalTxSigs, err := p.SignAndVerifyClosingTx(resv.Channel, closingTx, remoteSig.ClosgingSig,
		inscribes, remoteSig.PrevTxSig, true)
	if err != nil {
		Log.Errorf("VerifyClosingTx failed. %v", err)
		return nil, err
	}
	resv.CloseTx = closingTx
	resv.PreTxs = preTxs

	deAnchorTx, prefetcher, err := CreateClosingDeAnchorTx(resv.Channel, closingTx.TxID(), p.GetDAOPkScript(resv.Channel))
	if err != nil {
		return nil, err
	}
	deAnchorSig, err := SignAndVerifyTxWithChannel_SatsNet(resv.Channel, deAnchorTx, prefetcher, remoteSig.DeAnchorSig)
	if err != nil {
		return nil, err
	}
	resv.DeAnchorTx = deAnchorTx
	resv.DeAnchorPrefetcher = prefetcher

	if err := p.TestAcceptance_SatsNet([]*swire.MsgTx{deAnchorTx}); err != nil {
		Log.Errorf("TestAcceptance_SatsNet failed. %v", err)
		return nil, err
	}

	if err := p.CheckRGBCoopClose(resv.CloseEvidence); err != nil {
		return nil, err
	}
	resv.LocalSigned = &wwire.ClosingSigned{
		Id:          resv.Id,
		DeAnchorSig: deAnchorSig,
		ClosgingSig: sig,
		PrevTxSig:   preLocalTxSigs,
	}
	return resv.LocalSigned, nil
}

func (p *Manager) CloserInitCoopCloseProcess(channelID string, feeRate int64) (string, string, error) {
	channel := p.getChannel(channelID)
	if channel == nil {
		return "", "", fmt.Errorf("can't find channel %s", channelID)
	}
	if !p.IsPeerOnline(channel.PeerNodeId) {
		return "", "", fmt.Errorf("peer is offline")
	}
	evidence, err := p.PrepareRGBCoopClose(channel)
	if err != nil {
		return "", "", err
	}
	channel.Mutex.Lock()
	defer channel.Mutex.Unlock()
	if err := evidence.ValidateForChannel(channel, nil); err != nil {
		return "", "", err
	}

	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}
	logID := p.beginOperationLogBestEffort(OperationLogCreate{
		Category: "channel",
		Action:   "close_channel",
		Title:    "Close channel",
		Summary:  "Preparing cooperative channel close",
		Parameters: map[string]string{
			"channel_id": channelID,
			"fee_rate":   strconv.FormatInt(feeRate, 10),
		},
	})

	if err := p.SaveBackupChannelToDB(&channel.ChannelInDB); err != nil {
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
		return "", "", err
	}
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
		return "", "", err
	}

	resv := ClosingReservation{Channel: channel, CloseEvidence: evidence}
	resv.ChannelId = channel.ChannelId
	resv.InitRuntime()
	resv.Status = RS_INIT
	resv.IsInitiator = true
	resv.SetLocalWallet(p.wallet.Clone())
	resv.WalletId = resv.LocalWallet().GetWalletId()
	resv.FeeRate = feeRate
	resv.RevealPrivKey = priv.Serialize()

	if err := p.AllowClose(&resv); err != nil {
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
		return "", "", err
	}

	resv.Req = &wwire.CloseChannelRequest{
		MsgHeader:    wwire.NewMsgHeader(),
		ChannelId:    resv.Channel.ChannelId,
		CommitHeight: resv.Channel.CommitHeight,
		FeeRate:      resv.FeeRate,
		RevealKey:    resv.RevealPrivKey,
	}
	msg, err := json.Marshal(resv.Req)
	if err != nil {
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
		return "", "", err
	}
	resv.ReqSig, err = resv.LocalWallet().SignMessage(msg)
	if err != nil {
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
		return "", "", err
	}

	for {
		if channel.PeerRPC == nil {
			err = fmt.Errorf("peer rpc is not initialized")
			break
		}
		err = channel.PeerRPC.SendCloseChannelReq(&resv)
		if err != nil {
			Log.Errorf("SendCloseChannelReq failed. %v", err)
			break
		}
		channel.ResvId = resv.Id
		p.bindOperationLogReservationBestEffort(logID, RESV_TYPE_CLOSE, resv.Id)
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogRunning, Message: "Peer accepted cooperative close request"})

		if _, err = p.FunderProcessClosingSigned(&resv); err != nil {
			Log.Errorf("funderProcessClosingSigned failed. %v", err)
			break
		}

		err = channel.PeerRPC.SendClosingSignedReq(&resv)
		if err != nil {
			Log.Errorf("SendClosingSignedReq failed. %v", err)
			break
		}
		Log.Infof("splicing-out tx: %s", resv.SplicingOutTxId)

		resv.ClosingBroadcasted = &wwire.ClosingBroadcasted{
			Id:           resv.Id,
			DeAnchorTxId: resv.DeAnchorTx.TxID(),
		}
		resv.Channel.Status = CS_CLOSING_STARTED
		resv.Status = ResvStatus(CS_CLOSING_STARTED)
		resv.Channel.ResvId = 0
		resv.Channel.UpdateTime = resv.Id
		resv.Channel.DeAnchorTx = resv.DeAnchorTx
		resv.Channel.ClosingTx = resv.CloseTx
		var owned bool
		owned, err = p.SaveRGBCoopClose(&resv)
		if err != nil {
			break
		}
		if !owned {
			if err = SaveReservation(p.db, &resv.ClosingDataInDB); err != nil {
				break
			}
			if err = p.saveChannelToDB(resv.Channel); err != nil {
				break
			}
		}

		p.addResv(&resv)
		p.disableChannel(resv.Channel)

		_, err = p.BroadcastTx_SatsNet(resv.DeAnchorTx)
		if err != nil {
			Log.Errorf("BroadCastTx fundingTX failed. %v", err)
			err = nil
		}
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{
			Status:  OperationLogRunning,
			Message: "De-anchor transaction broadcast; waiting for confirmation",
			TxID:    resv.DeAnchorTx.TxID(),
			Details: map[string]string{
				"deanchor_txid": resv.DeAnchorTx.TxID(),
				"close_txid":    resv.CloseTx.TxID(),
			},
		})

		p.SendClosingBroadcastedReq(&resv)
		resv.Channel.Status = CS_CLOSING_DEANCHOR_BROADCASTED
		_ = p.saveChannelToDB(resv.Channel)
		break
	}

	channel.ResvId = 0
	if err != nil {
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()}})
		p.DelResvWithId(resv.Id)
		if resv.Id != 0 && channel.PeerRPC != nil {
			_ = channel.PeerRPC.SendActionResultNfty(resv.LocalWallet(), resv.Id, RESV_TYPE_CLOSE, -1, err.Error())
		}
		return "", "", err
	}

	closeTxID := ""
	if resv.CloseTx != nil {
		closeTxID = resv.CloseTx.TxID()
	}
	Log.Infof("closechannel: closeTx %s, deAnchorTx %s", closeTxID, resv.Channel.DeAnchorTx.TxID())
	return closeTxID, resv.Channel.DeAnchorTx.TxID(), nil
}
