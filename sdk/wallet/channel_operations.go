package wallet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
)

const (
	SPLICING_REASON_LOCAL    string = "local"
	SPLICING_REASON_REMOTE   string = "remote"
	SPLICING_REASON_WITHDRAW string = "withdraw"
	SPLICING_REASON_STAKE    string = "stake"
	SPLICING_REASON_UNSTAKE  string = "unstake"
	SPLICING_REASON_CLOSE    string = "close"
	SPLICING_REASON_CONTRACT string = "contract"
)

// Ordinary L1 funding must not start during a restore that can change carrier
// ownership. Unlike an actual RGB operation, it is not blocked by an RGB
// backup conflict after the local protection state is available.
func (p *Manager) beginChannelAssetWrite(assetName string) (func(), error) {
	name := ParseAssetString(assetName)
	if name != nil {
		if policy, ok := stpAssetProtocols.byName[name.Protocol].(stpAssetWritePolicy); ok {
			return policy.beginChannelAssetWrite(p)
		}
	}
	release, err := p.beginL1Send(p.GetWallet())
	if err != nil {
		return nil, err
	}
	if err := p.CheckAccountWrite("wallets", AccountManagedDataGlobalScope); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (p *Manager) OpenChannel(feeRate int64, amt int64, utxos []string, memo string) (string, error) {
	release, gateErr := p.beginChannelAssetWrite("")
	if gateErr != nil {
		return "", gateErr
	}
	defer release()

	start := time.Now()
	Log.Infof("OpenChannel %d", amt)
	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}
	channelAddr, err := p.GetChannelAddress()
	if err != nil {
		return "", err
	}
	if err := p.rejectPublicChannel(p.wallet); err != nil {
		return "", err
	}
	if err := p.rejectUnfinishedChannelLifecycle(channelAddr); err != nil {
		return "", err
	}
	if !p.IsReady() {
		return "", fmt.Errorf("not ready")
	}
	if !p.CheckSuperNodeStatus() {
		return "", fmt.Errorf("peer is offline")
	}
	pubkey := p.wallet.GetPaymentPubKey()
	if pubkey == nil {
		return "", fmt.Errorf("channel payment key is unavailable")
	}
	if err := p.RejectStakedAddr(pubkey.SerializeCompressed(), channelAddr); err != nil {
		return "", err
	}
	if p.ServerIsBootstrapNode() && !p.HasStaked(pubkey.SerializeCompressed()) {
		addr, _ := indexer.GetCoreNodeChannelAddress(pubkey.SerializeCompressed(), GetChainParam())
		return "", fmt.Errorf("channel address %s has no stake assets", addr)
	}
	// Funds already at the channel address can be added after opening via expand.
	result, err := p.FunderInitFundingProcess(feeRate, amt, utxos, memo, "")
	Log.Infof("OpenChannel finished: %s, %v", result, time.Since(start))
	return result, err
}

func (p *Manager) CloseChannel(channelId string, feeRate int64, force bool) (string, string, error) {
	if gateErr := p.CheckAccountWrite("wallets", AccountManagedDataGlobalScope); gateErr != nil {
		return "", "", gateErr
	}

	start := time.Now()
	Log.Infof("CloseChannel %s", channelId)
	if p.wallet == nil {
		return "", "", fmt.Errorf("wallet is not created/unlocked")
	}
	if !p.IsReady() {
		return "", "", fmt.Errorf("not ready")
	}
	if force {
		return p.CloserForcelyClose(channelId, feeRate)
	}
	if err := p.rejectUnfinishedChannelLifecycle(channelId); err != nil {
		return "", "", err
	}

	tx1, tx2, err := p.CloserInitCoopCloseProcess(channelId, feeRate)
	Log.Infof("CloseChannel finished: %v, %v", err, time.Since(start))
	return tx1, tx2, err
}

func (p *Manager) UnlockFromChannel(channelId string, destAddr string, assetName string, amt string,
	feeUtxos []string, memo []byte) (string, int64, error) {
	if destAddr == "" {
		destAddr = p.wallet.GetAddress()
	}
	return p.UnlockFromChannelV2(channelId, destAddr, assetName, amt, feeUtxos, memo, "", nil)
}

func (p *Manager) UnlockFromChannelV2(channelId string, destAddr string, assetName string, amt string,
	feeUtxos []string, memo []byte, reason string, more []byte) (string, int64, error) {
	return p.BatchUnlockFromChannelV2(channelId, []string{destAddr}, assetName, []string{amt}, feeUtxos, memo, reason, more)
}

func (p *Manager) BatchUnlockFromChannel(channelId string, destAddr []string, assetName string, amt string,
	feeUtxos []string, memo []byte, reason string, more []byte) (string, int64, error) {
	var destAmt []string
	for range destAddr {
		destAmt = append(destAmt, amt)
	}
	return p.BatchUnlockFromChannelV2(channelId, destAddr, assetName, destAmt, feeUtxos, memo, reason, more)
}

func (p *Manager) BatchUnlockFromChannelV2(channelId string, destAddr []string, assetName string, amtVect []string,
	feeUtxos []string, memo []byte, reason string, moreData []byte) (string, int64, error) {
	if gateErr := p.CheckAccountWrite("wallets", AccountManagedDataGlobalScope); gateErr != nil {
		return "", 0, gateErr
	}

	start := time.Now()
	Log.Infof("BatchUnlockFromChannelV2 %s", assetName)
	if p.wallet == nil {
		return "", 0, fmt.Errorf("wallet is not created/unlocked")
	}
	if !p.IsReady() {
		return "", 0, fmt.Errorf("not ready")
	}
	if len(destAddr) != len(amtVect) {
		return "", 0, fmt.Errorf("the length of address and amount should be equal")
	}

	channel := p.GetChannel(channelId)
	if channel == nil {
		return "", 0, fmt.Errorf("can't find channel %s", channelId)
	}
	if err := checkAssetChannelExecutionReady(channel); err != nil {
		return "", 0, err
	}
	if !channel.IsInitiator {
		return "", 0, fmt.Errorf("can't perform this action from remote peer")
	}
	if !p.IsPeerOnline(channel.PeerNodeId) {
		return "", 0, fmt.Errorf("peer is offline")
	}

	// Own the request material before querying. The original synchronous
	// lock/RPC scope below retains one evidence window for the whole unlock.
	destAddr = append([]string(nil), destAddr...)
	amtVect = append([]string(nil), amtVect...)
	feeUtxos = append([]string(nil), feeUtxos...)
	memo = append([]byte(nil), memo...)
	moreData = append([]byte(nil), moreData...)
	channelRequest, err := json.Marshal(struct {
		Channel, Asset, Reason      string
		Destinations, Amounts, Fees []string
		Memo, MoreData              []byte
	}{channelId, assetName, reason, destAddr, amtVect, feeUtxos, memo, moreData})
	if err != nil {
		return "", 0, err
	}
	channelEvidence, err := p.PrepareChannelPaymentEvidence(channel, channelRequest, true)
	if err != nil {
		return "", 0, err
	}

	asset := ParseAssetString(assetName)
	if asset == nil {
		return "", 0, fmt.Errorf("invalid asset name %s", assetName)
	}
	if err := ValidateSTPAsset(asset, STPOpUnlock); err != nil {
		return "", 0, err
	}
	tickerInfo := p.getSendTickerInfo_SatsNet(asset)
	if tickerInfo == nil {
		return "", 0, fmt.Errorf("can't get ticker %s info", assetName)
	}

	channel.Mutex.Lock()
	defer channel.Mutex.Unlock()
	if err := channelEvidence.ValidateForChannel(channel, channelRequest); err != nil {
		return "", 0, err
	}
	if channel.Status != CS_READY {
		return "", 0, fmt.Errorf("channel %s is not ready", channelId)
	}

	var destAmt []*Decimal
	var totalAmt *Decimal
	for _, amt := range amtVect {
		dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
		if err != nil {
			return "", 0, err
		}
		if dAmt.Sign() <= 0 {
			return "", 0, fmt.Errorf("invalid amount %s", amt)
		}
		destAmt = append(destAmt, dAmt)
		totalAmt = totalAmt.Add(dAmt)
	}

	oldChannel, err := p.LoadChannel(channelId)
	if err != nil {
		return "", 0, err
	}

	if len(feeUtxos) == 0 {
		feeUtxos, err = p.GetUtxosForFee_SatsNet("", 0, nil)
		if err != nil {
			if !indexer.IsPlainAsset(asset) {
				return "", -1, err
			}
			localSats := channel.GetAvalaiblePlainSats()
			if localSats == totalAmt.Int64() {
				if len(destAmt) != 1 {
					return "", -1, err
				}
				destAmt[0] = destAmt[0].Sub(indexer.NewDefaultDecimal(DEFAULT_FEE_SATSNET))
				if destAmt[0].Sign() <= 0 {
					return "", -1, err
				}
			}
		}
	}

	resv := &PaymentReservation{
		PaymentDataInDB: PaymentDataInDB{
			ReservationBase: NewReservationBase(0, true, RS_INIT, channel.LocalWallet()),
			ChannelId:       channel.ChannelId,
			IsUnlock:        true,
			NeedSendLockTx:  true,
			AssetName:       GetAssetName(tickerInfo),
			Memo:            memo,
			DestAmt:         destAmt,
			DestAddr:        destAddr,
			Reason:          reason,
			MoreData:        moreData,
		},
		RevocationInfo: RevocationInfo{
			ChannelEvidence: channelEvidence,
			OldChannel:      oldChannel,
			Channel:         channel,
			FeeRate:         p.GetFeeRate(),
		},
		TickerInfo: tickerInfo,
	}
	resv.InitRuntime()

	txid, err := p.InitUnlockProcess(resv, feeUtxos)
	Log.Infof("BatchUnlockFromChannelV2 %s finished, %v", txid, time.Since(start))
	return txid, resv.Id, err
}

// UseOrdinaryLock agrees on the existing request's scope on SDK and Core.
// Lock-with-expand and funding-only Lock keep their previous protocol path.
func UseOrdinaryLock(c *Channel, paid bool, memo []byte) bool {
	return c != nil && c.IsPrivateChannel() && paid && string(memo) != LOCAL_ACTION_LOCK_WITH_EXPAND
}

func (p *Manager) LockToChannel(channelId string, assetName string, amt string,
	utxos, fees []string, memo []byte) (string, int64, error) {
	if gateErr := p.CheckAccountWrite("wallets", AccountManagedDataGlobalScope); gateErr != nil {
		return "", 0, gateErr
	}

	start := time.Now()
	Log.Infof("LockToChannel %s %s", assetName, amt)
	if p.wallet == nil {
		return "", 0, fmt.Errorf("wallet is not created/unlocked")
	}
	if !p.IsReady() {
		return "", 0, fmt.Errorf("not ready")
	}

	channel := p.GetChannel(channelId)
	if channel == nil {
		return "", 0, fmt.Errorf("can't find channel %s", channelId)
	}
	if err := checkAssetChannelExecutionReady(channel); err != nil {
		return "", 0, err
	}
	if !channel.IsInitiator {
		return "", 0, fmt.Errorf("can't perform this action from remote peer")
	}
	if !p.IsPeerOnline(channel.PeerNodeId) {
		return "", 0, fmt.Errorf("peer is offline")
	}
	// Bind the synchronous lock operation to its request-owned asset facts.
	// Existing L2 input selection and peer exchange stay in the original lock.
	utxos = append([]string(nil), utxos...)
	fees = append([]string(nil), fees...)
	memo = append([]byte(nil), memo...)
	channelRequest, err := json.Marshal(struct {
		Channel, Asset, Amount string
		Inputs, Fees           []string
		Memo                   []byte
	}{channelId, assetName, amt, utxos, fees, memo})
	if err != nil {
		return "", 0, err
	}
	ordinary := UseOrdinaryLock(channel, true, memo)
	channelEvidence, err := p.PrepareChannelPaymentEvidence(channel, channelRequest, ordinary)
	if err != nil {
		return "", 0, err
	}

	asset := ParseAssetString(assetName)
	if asset == nil {
		return "", 0, fmt.Errorf("invalid asset name %s", assetName)
	}
	if err := ValidateSTPAsset(asset, STPOpLock); err != nil {
		return "", 0, err
	}
	tickerInfo := p.getSendTickerInfo_SatsNet(asset)
	if tickerInfo == nil {
		return "", 0, fmt.Errorf("can't get ticker %s info", assetName)
	}

	channel.Mutex.Lock()
	defer channel.Mutex.Unlock()
	if err := channelEvidence.ValidateForChannel(channel, channelRequest); err != nil {
		return "", 0, err
	}
	if channel.Status != CS_READY {
		return "", 0, fmt.Errorf("channel %s is not ready", channelId)
	}

	dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
	if err != nil {
		return "", 0, err
	}
	if dAmt.Sign() < 0 {
		return "", 0, fmt.Errorf("invalid amt")
	}

	oldChannel, err := p.LoadChannel(channelId)
	if err != nil {
		return "", 0, err
	}
	if len(utxos) == 0 && len(fees) == 0 {
		utxos, fees, err = p.GetUtxosWithAssetV2_SatsNet("", DEFAULT_FEE_SATSNET, dAmt, asset, nil)
		if err != nil {
			return "", -1, err
		}
	} else if len(utxos) == 0 {
		utxos, err = p.GetUtxosWithAsset_SatsNet("", dAmt, asset, nil)
		if err != nil {
			return "", -1, err
		}
	} else if len(fees) == 0 {
		fees, err = p.GetUtxosForFee_SatsNet("", DEFAULT_FEE_SATSNET, nil)
		if err != nil {
			return "", -1, err
		}
	}

	var revealPrivKey []byte
	if channel.NeedsSTPRevealKey() {
		priv, err := btcec.NewPrivateKey()
		if err != nil {
			return "", -1, err
		}
		revealPrivKey = priv.Serialize()
	}

	resv := &PaymentReservation{
		PaymentDataInDB: PaymentDataInDB{
			ReservationBase: NewReservationBase(0, true, RS_INIT, channel.LocalWallet()),
			ChannelId:       channel.ChannelId,
			IsUnlock:        false,
			NeedSendLockTx:  true,
			AssetName:       GetAssetName(tickerInfo),
			Memo:            memo,
			Amt:             dAmt,
		},
		RevocationInfo: RevocationInfo{
			ChannelEvidence: channelEvidence,
			OldChannel:      oldChannel,
			Channel:         channel,
			FeeRate:         p.GetFeeRate(),
			RevealPrivKey:   revealPrivKey,
		},
		TickerInfo: tickerInfo,
	}
	resv.InitRuntime()

	txId, err := p.InitLockProcess(resv, utxos, fees)
	Log.Infof("LockToChannel %s finished, %v", txId, time.Since(start))
	return txId, resv.Id, err
}

func (p *Manager) LockToChannelWithExpand(channelId string, assetName string, amt string, feeRate int64) (string, int64, error) {
	asset := ParseAssetString(assetName)
	if asset == nil {
		return "", 0, fmt.Errorf("invalid asset name %s", assetName)
	}
	if err := ValidateSTPAsset(asset, STPOpLock); err != nil {
		return "", 0, err
	}
	tickerInfo := p.getTickerInfo(asset)
	if tickerInfo == nil {
		return "", 0, fmt.Errorf("can't get ticker %s info", assetName)
	}
	name := GetAssetName(tickerInfo)
	dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
	if err != nil {
		return "", 0, err
	}
	if dAmt.Sign() < 0 {
		return "", 0, fmt.Errorf("invalid amt")
	}

	return p.PerformLocalAction(LOCAL_ACTION_LOCK_WITH_EXPAND, &LocalActionParam_Expand{
		ChannelId: channelId,
		AssetName: name,
		Amt:       dAmt,
	}, feeRate)
}

func (p *Manager) SplicingOut(channelId string, destAddr string,
	assetName string, amt string,
	fees []string, preTxInputs []string, revealKey []byte,
	feeRate int64, reason string, moreData []byte) (string, int64, error) {
	release, gateErr := p.beginChannelAssetWrite(assetName)
	if gateErr != nil {
		return "", 0, gateErr
	}
	defer release()

	start := time.Now()
	Log.Infof("SplicingOut %s %s", assetName, amt)
	if p.wallet == nil {
		return "", 0, fmt.Errorf("wallet is not created/unlocked")
	}
	if !p.IsReady() {
		return "", 0, fmt.Errorf("not ready")
	}

	channel := p.GetChannel(channelId)
	if channel == nil {
		return "", 0, fmt.Errorf("can't find channel %s", channelId)
	}
	if err := checkAssetChannelExecutionReady(channel); err != nil {
		return "", 0, err
	}
	if !p.IsPeerOnline(channel.PeerNodeId) {
		return "", 0, fmt.Errorf("peer is offline")
	}

	// Observe actual asset dependencies before taking the business lock.
	channelRequest, err := json.Marshal(struct {
		Channel, Destination, Asset, Amount, Reason string
		Fees, Previous                              []string
		Reveal, More                                []byte
		FeeRate                                     int64
	}{channelId, destAddr, assetName, amt, reason, fees, preTxInputs, revealKey, moreData, feeRate})
	if err != nil {
		return "", 0, err
	}
	channelEvidence, err := p.prepareSTPSpliceOutEvidence(channel, ParseAssetString(assetName), nil, channelRequest)
	if err != nil {
		return "", 0, err
	}

	channel.Mutex.Lock()
	defer channel.Mutex.Unlock()
	if err := channelEvidence.ValidateForChannel(channel, channelRequest); err != nil {
		return "", 0, err
	}

	asset := ParseAssetString(assetName)
	if asset == nil {
		return "", 0, fmt.Errorf("invalid asset name %s", assetName)
	}
	if err := ValidateSTPAsset(asset, STPOpSpliceOut); err != nil {
		return "", 0, err
	}
	tickerInfo := p.getTickerInfo(asset)
	if tickerInfo == nil {
		return "", 0, fmt.Errorf("can't get ticker %s info", assetName)
	}
	name := GetAssetName(tickerInfo)
	dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
	if err != nil {
		return "", 0, err
	}
	if dAmt.Sign() < 0 {
		return "", 0, fmt.Errorf("invalid amt")
	}
	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}

	var address string
	if reason == SPLICING_REASON_REMOTE {
		address = channel.GetRemoteAddress()
	} else {
		address = channel.GetLocalAddress()
	}

	excludedUtxoMap := make(map[string]bool)
	fundingUtxoMgr := NewUtxoMgr(address, p.l1IndexerClient)
	prepared, err := p.PrepareSTPAssetInputs(STPAssetInputRequest{
		Asset: asset, Amount: dAmt, FundingAddress: address, AssetAddress: channel.Address,
		FundingUtxos: fundingUtxoMgr, ExcludedUtxos: excludedUtxoMap,
		PreviousInputs: preTxInputs, RevealKey: revealKey, FeeRate: feeRate,
		LockInputs: true, Operation: STPOpSpliceOut,
	})
	if err != nil {
		return "", 0, err
	}
	utxos, inscribe := prepared.Inputs, prepared.Inscribe
	if inscribe != nil {
		defer p.unlockOpenInscribes([]*InscribeResv{inscribe})
	}

	var feeInputs []*TxOutput
	if len(fees) == 0 {
		estimatedFee := CalcFee_SplicingOut(3, 4, name, dAmt, feeRate, channel.IsInitiator, channel.FeeCfg)
		feeInputs, err = p.GetUtxosForFeeV3WithMgr(fundingUtxoMgr, estimatedFee, excludedUtxoMap, false)
		if err != nil {
			Log.Errorf("GetUtxosForFeeV3WithMgr failed, %v", err)
			return "", -1, err
		}
	} else {
		for _, utxo := range fees {
			info, err := p.readSTPBaseInput(utxo)
			if err != nil {
				Log.Errorf("SplicingOut: GetTxOutput %s failed, %v", utxo, err)
				return "", 0, err
			}
			feeInputs = append(feeInputs, info)
		}
	}

	txid, id, err := p.funderInitSpliceOutWithEvidence(channel, destAddr, name, feeRate, dAmt,
		utxos, feeInputs, inscribe, revealKey, reason, moreData, channelEvidence)
	Log.Infof("SplicingOut finished, %v", time.Since(start))
	return txid, id, err
}

func (p *Manager) SplicingIn(channelId string, assetName string, amt string,
	utxos, fees, preTxInputs []string, revealKey []byte, feeRate int64, reason string) (string, int64, error) {
	start := time.Now()
	mark := spliceInTimer(stpFundingAdmission(ParseAssetString(assetName)) != nil)
	release, gateErr := p.beginChannelAssetWrite(assetName)
	mark("account_write_gate")
	if gateErr != nil {
		return "", 0, gateErr
	}
	defer release()

	Log.Infof("SplicingIn %s %s", assetName, amt)
	if p.wallet == nil {
		return "", 0, fmt.Errorf("wallet is not created/unlocked")
	}
	if !p.IsReady() {
		return "", 0, fmt.Errorf("not ready")
	}

	channel := p.GetChannel(channelId)
	if channel == nil {
		return "", 0, fmt.Errorf("can't find channel %s", channelId)
	}
	if err := checkAssetChannelExecutionReady(channel); err != nil {
		return "", 0, err
	}
	if !p.IsPeerOnline(channel.PeerNodeId) {
		return "", 0, fmt.Errorf("peer is offline")
	}
	mark("channel_checks")

	// Proof-backed asset validation observes the chain before the original
	// synchronous operation takes its channel lock. Existing lock/RPC order
	// below is unchanged, including both signature exchanges.
	var channelEvidence *ChannelReservationEvidence
	var channelRequest []byte
	preAsset, err := p.resolveSpliceFundingAsset(ParseAssetString(assetName))
	if err != nil {
		return "", 0, err
	}
	assetName = preAsset.String()
	mark("asset_admission")
	if err := ValidateSTPAsset(preAsset, STPOpSpliceIn); err != nil {
		return "", 0, err
	}
	tickerInfo := p.fundingTicker(preAsset)
	if tickerInfo == nil {
		return "", 0, fmt.Errorf("can't get ticker %s info", assetName)
	}
	if adapter := stpFundingAdmission(preAsset); adapter != nil && len(utxos) == 0 {
		amount, parseErr := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
		if parseErr != nil {
			return "", 0, parseErr
		}
		channel.Mutex.RLock()
		address := channel.GetLocalAddress()
		if reason == SPLICING_REASON_REMOTE {
			address = channel.GetRemoteAddress()
		}
		channel.Mutex.RUnlock()
		prepared, prepareErr := adapter.preselectSpliceFunding(p, STPAssetInputRequest{
			Asset: preAsset, Amount: amount, FundingAddress: address, AssetAddress: address,
			ExcludedUtxos: map[string]bool{}, PreviousInputs: append([]string(nil), preTxInputs...),
			RevealKey: append([]byte(nil), revealKey...), FeeRate: feeRate, LockInputs: true, Operation: STPOpSpliceIn,
		})
		if prepareErr != nil {
			return "", -1, prepareErr
		}
		for _, input := range prepared.Inputs {
			if input != nil {
				utxos = append(utxos, input.OutPointStr)
			}
		}
	}
	mark("select_asset_inputs")
	channelRequest, err = json.Marshal(struct {
		Channel, Asset, Amount, Reason string
		Inputs, Fees, Previous         []string
		Reveal                         []byte
		FeeRate                        int64
	}{channelId, assetName, amt, reason, utxos, fees, preTxInputs, revealKey, feeRate})
	if err != nil {
		return "", 0, err
	}
	channelEvidence, err = p.PrepareChannelSplicingEvidence(channel, preAsset, utxos, nil, channelRequest, nil)
	mark("prepare_asset_proofs")
	if err != nil {
		return "", 0, err
	}

	// Own saved carriers are constructed from the captured channel wallet's
	// local allocation and Locker, not from the selected UI account. The
	// Core independently verifies foreign inputs and their public co-assets.
	var privateInputs []*TxOutput
	if adapter := stpFundingAdmission(preAsset); adapter != nil && len(utxos) != 0 {
		privateInputs, err = adapter.localSpliceFunding(p, channel, preAsset, utxos, channelEvidence)
		if err != nil {
			return "", 0, err
		}
	}

	channel.Mutex.Lock()
	defer channel.Mutex.Unlock()
	mark("wait_channel_lock")
	if err := channelEvidence.ValidateForChannel(channel, channelRequest); err != nil {
		return "", 0, err
	}
	if channel.Status != CS_READY || p.GetChannel(channelId) != channel {
		return "", 0, fmt.Errorf("channel %s is not ready", channelId)
	}

	asset := preAsset
	dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
	if err != nil {
		return "", 0, err
	}
	if dAmt.Sign() <= 0 {
		return "", 0, fmt.Errorf("invalid amt")
	}
	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}

	var fundingAddress string
	if reason == SPLICING_REASON_REMOTE {
		fundingAddress = channel.GetRemoteAddress()
	} else {
		fundingAddress = channel.GetLocalAddress()
	}

	var assetInputs, feeInputs []*TxOutput
	var inscribe *InscribeResv
	n, v := channel.NeedStubUtxo(GetAssetName(tickerInfo))
	estimatedFee := CalcFee_SplicingIn(3, 3, asset, feeRate, n, v)
	Log.Infof("CalcFee_SplicingIn %d", estimatedFee)
	excludedUtxoMap := make(map[string]bool)
	fundingUtxoMgr := NewUtxoMgr(fundingAddress, p.l1IndexerClient)
	if indexer.IsPlainAsset(asset) {
		if len(utxos) == 0 {
			value := dAmt.Int64() + estimatedFee
			assetInputs, err = p.getUtxosWithAssetV3(fundingAddress, indexer.NewDefaultDecimal(value), asset, nil)
			if err != nil {
				return "", -1, err
			}
			fees = nil
		} else {
			all := append(utxos, fees...)
			for _, utxo := range all {
				info, err := p.readSTPBaseInput(utxo)
				if err != nil {
					Log.Errorf("SplicingIn: GetTxOutput %s failed, %v", utxo, err)
					return "", 0, err
				}
				assetInputs = append(assetInputs, info)
			}
		}
	} else {
		if len(utxos) == 0 {
			prepared, prepareErr := p.PrepareSTPAssetInputs(STPAssetInputRequest{
				Asset: asset, Amount: dAmt, FundingAddress: fundingAddress, AssetAddress: fundingAddress,
				FundingUtxos: fundingUtxoMgr, ExcludedUtxos: excludedUtxoMap,
				PreviousInputs: preTxInputs, RevealKey: revealKey, FeeRate: feeRate,
				LockInputs: true, Operation: STPOpSpliceIn,
			})
			err = prepareErr
			if err == nil {
				assetInputs, inscribe = prepared.Inputs, prepared.Inscribe
				if inscribe != nil {
					defer p.unlockOpenInscribes([]*InscribeResv{inscribe})
				}
			}

			if err != nil {
				return "", -1, err
			}
		} else if privateInputs != nil {
			assetInputs = privateInputs
		} else {
			for _, utxo := range utxos {
				info, err := p.readSTPBaseInput(utxo)
				if err != nil {
					Log.Errorf("SplicingIn: GetTxOutput %s failed, %v", utxo, err)
					return "", 0, err
				}
				assetInputs = append(assetInputs, info)
			}
		}

		if len(fees) == 0 {
			feeInputs, err = p.GetUtxosForFeeV3WithMgr(fundingUtxoMgr, estimatedFee, excludedUtxoMap, false)
			if err != nil {
				Log.Errorf("GetUtxosForFeeV3WithMgr failed, %v", err)
				return "", -1, err
			}
		} else {
			for _, utxo := range fees {
				info, err := p.readSTPBaseInput(utxo)
				if err != nil {
					Log.Errorf("SplicingIn: GetTxOutput %s failed, %v", utxo, err)
					return "", 0, err
				}
				feeInputs = append(feeInputs, info)
			}
		}
	}

	mark("load_inputs_and_fees")
	txid, id, err := p.funderInitSpliceInWithEvidence(channel, asset, dAmt, feeRate,
		assetInputs, feeInputs, inscribe, revealKey, reason, channelEvidence, tickerInfo)
	Log.Infof("SplicingIn finished, %v", time.Since(start))
	return txid, id, err
}

func (p *Manager) ExpandChannel(channelId string, assetName string, utxo string, reason string, memo []byte) (string, string, int64, error) {
	release, gateErr := p.beginChannelAssetWrite(assetName)
	if gateErr != nil {
		return "", "", 0, gateErr
	}
	release()

	start := time.Now()
	Log.Infof("ExpandChannel")
	if p.wallet == nil {
		return "", "", 0, fmt.Errorf("wallet is not created/unlocked")
	}
	if !p.IsReady() {
		return "", "", 0, fmt.Errorf("not ready")
	}
	if p.isControlByContract(channelId, assetName) {
		return "", "", 0, fmt.Errorf("asset %s is controlled by contract", assetName)
	}
	if indexer.GetStakeAssetName(p.GetSyncHeightL1()) == assetName {
		return "", "", 0, fmt.Errorf("asset %s is controlled by contract", assetName)
	}

	channel := p.GetChannel(channelId)
	if channel == nil {
		return "", "", 0, fmt.Errorf("can't find channel %s", channelId)
	}
	if !p.IsPeerOnline(channel.PeerNodeId) {
		return "", "", 0, fmt.Errorf("peer is offline")
	}
	asset := ParseAssetString(assetName)
	if asset == nil {
		return "", "", 0, fmt.Errorf("invalid asset name %s", assetName)
	}
	if err := ValidateSTPAsset(asset, STPOpExpand); err != nil {
		return "", "", 0, err
	}
	channel.Mutex.RLock()
	initiator := channel.IsInitiator
	channel.Mutex.RUnlock()
	if !initiator {
		return "", "", 0, fmt.Errorf("only initiator can perform this interface")
	}
	if err := p.checkSTPFundingAdmission(asset); err != nil {
		return "", "", 0, err
	}
	// Capture any protocol funding evidence before the business lock. Expansion
	// sources are private channel inventory, not ordinary wallet projections.
	channelRequest, err := json.Marshal(struct {
		Channel, Asset, Input, Reason string
		Memo                          []byte
	}{channelId, assetName, utxo, reason, memo})
	if err != nil {
		return "", "", 0, err
	}
	observation, err := p.ObserveChannelExpansion(channel, asset, utxo)
	if err != nil {
		return "", "", 0, err
	}

	channelEvidence, err := p.prepareChannelExpansionEvidence(channel, asset, utxo, channelRequest,
		observation.CanExpandFresh() && reason != SPLICING_REASON_REMOTE)
	if err != nil {
		return "", "", 0, err
	}

	tickerInfo := p.fundingTicker(asset)
	if tickerInfo == nil {
		return "", "", 0, fmt.Errorf("can't get ticker %s info", assetName)
	}

	channel.Mutex.Lock()
	defer channel.Mutex.Unlock()
	if err := channelEvidence.ValidateForChannel(channel, channelRequest); err != nil {
		return "", "", 0, err
	}

	if !channel.IsInitiator {
		return "", "", 0, fmt.Errorf("only initiator can perform this interface")
	}

	txid, amt, id, err := p.funderInitExpandWithEvidence(channel, asset, utxo, reason, memo, channelEvidence, tickerInfo, observation)
	if err != nil {
		Log.Errorf("funderInitExpandingProcess %s failed. %v", utxo, err)
		return "", "", 0, err
	}
	Log.Infof("ExpandChannel finished, %v", time.Since(start))
	return txid, amt.String(), id, err
}

func (p *Manager) ExpandChannel_SatsNet(channelId string, assetName string, utxos []string) (string, error) {
	amount, err := p.expandChannelSatsNet(channelId, assetName, utxos)
	if err != nil {
		return "", err
	}
	return amount.String(), nil
}

func (p *Manager) expandChannelSatsNet(channelId string, assetName string, utxos []string) (*Decimal, error) {
	if gateErr := p.CheckAccountWrite("wallets", AccountManagedDataGlobalScope); gateErr != nil {
		return nil, gateErr
	}

	start := time.Now()
	Log.Infof("ExpandChannel_SatsNet")
	if p.wallet == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	if !p.IsReady() {
		return nil, fmt.Errorf("not ready")
	}
	if p.isControlByContract(channelId, assetName) {
		return nil, fmt.Errorf("asset %s is controlled by contract", assetName)
	}

	channel := p.GetChannel(channelId)
	if channel == nil {
		return nil, fmt.Errorf("can't find channel %s", channelId)
	}
	if !p.IsPeerOnline(channel.PeerNodeId) {
		return nil, fmt.Errorf("peer is offline")
	}
	// This is the same SatsNet payment handshake as LockToChannel. No
	// Bitcoin funding or new RGB identity is being admitted.
	utxos = append([]string(nil), utxos...)
	channelRequest, err := json.Marshal(struct {
		Channel, Asset string
		Inputs         []string
	}{channelId, assetName, utxos})
	if err != nil {
		return nil, err
	}
	channelEvidence, err := p.PrepareChannelPaymentEvidence(channel, channelRequest)
	if err != nil {
		return nil, err
	}
	asset := ParseAssetString(assetName)
	if asset == nil {
		return nil, fmt.Errorf("invalid asset name %s", assetName)
	}

	tickerInfo := p.getSendTickerInfo_SatsNet(asset)
	if tickerInfo == nil {
		return nil, fmt.Errorf("can't get ticker %s info", assetName)
	}

	channel.Mutex.Lock()
	defer channel.Mutex.Unlock()
	if err := channelEvidence.ValidateForChannel(channel, channelRequest); err != nil {
		return nil, err
	}

	if !channel.IsInitiator {
		return nil, fmt.Errorf("only initiator can perform this interface")
	}

	amt, err := p.funderInitExpandL2WithEvidence(channel, asset, utxos, channelEvidence, tickerInfo)
	if err != nil {
		Log.Errorf("funderInitExpandingProcess_SatsNet failed. %v", err)
		return nil, err
	}
	Log.Infof("ExpandChannel_SatsNet finished, %v", time.Since(start))
	return amt, err
}

func (p *Manager) ExpandAll_SatsNet(channelId string, assetName string) (string, error) {
	if gateErr := p.CheckAccountWrite("wallets", AccountManagedDataGlobalScope); gateErr != nil {
		return "", gateErr
	}

	start := time.Now()
	Log.Infof("ExpandAll_SatsNet")
	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}
	if !p.IsReady() {
		return "", fmt.Errorf("not ready")
	}
	if p.isControlByContract(channelId, assetName) {
		return "", fmt.Errorf("asset %s is controlled by contract", assetName)
	}

	channel := p.GetChannel(channelId)
	if channel == nil {
		return "", fmt.Errorf("can't find channel %s", channelId)
	}
	if !p.IsPeerOnline(channel.PeerNodeId) {
		return "", fmt.Errorf("peer is offline")
	}
	channel.Mutex.RLock()
	initiator, address := channel.IsInitiator, channel.Address
	channel.Mutex.RUnlock()

	if !initiator {
		return "", fmt.Errorf("only initiator can perform this interface")
	}

	var value *Decimal
	var itemErrors []error
	if assetName == "" {
		assets := p.l2IndexerClient.GetAssetSummaryWithAddress(address)
		if assets != nil {
			for _, u := range assets.Data {
				assetName := &u.Name
				amt, err := p.ExpandAssetInChannelSatsNet(channel, assetName)
				value = value.Add(amt)
				if err != nil {
					itemErrors = append(itemErrors, fmt.Errorf("expand asset %s: %w", assetName.String(), err))
					continue
				}
				Log.Infof("expandAsset %s %s", assetName.String(), amt.String())
			}
		}
	} else {
		asset := ParseAssetString(assetName)
		var err error
		value, err = p.ExpandAssetInChannelSatsNet(channel, asset)
		if err != nil {
			itemErrors = append(itemErrors, fmt.Errorf("expand asset %s: %w", asset.String(), err))
		}
	}

	Log.Infof("ExpandAll_SatsNet finished, %v", time.Since(start))
	return value.String(), errors.Join(itemErrors...)
}

func (p *Manager) ExpandAsset(channelId string, assetName string) ([]string, string, error) {
	return p.ExpandAssetWithProgress(channelId, assetName, nil)
}

func (p *Manager) ExpandAssetWithProgress(channelId, assetName string, progress func(asset string, index, total int)) ([]string, string, error) {
	// An unqualified request may expand every asset in the channel.
	if assetName == "" {
		release, err := p.beginChannelAssetWrite("")
		if err != nil {
			return nil, "", err
		}
		w := p.GetWallet()
		release()
		if w == nil {
			return nil, "", fmt.Errorf("wallet is not created/unlocked")
		}
		return p.expandAssetForWallet(w.Clone(), channelId, assetName, progress)
	}
	release, gateErr := p.beginChannelAssetWrite(assetName)
	if gateErr != nil {
		return nil, "", gateErr
	}
	release()

	if p.wallet == nil {
		return nil, "", fmt.Errorf("wallet is not created/unlocked")
	}
	return p.expandAssetForWallet(p.wallet.Clone(), channelId, assetName, progress)
}

func (p *Manager) expandAssetForWallet(w common.Wallet, channelId, assetName string, progress func(asset string, index, total int)) ([]string, string, error) {
	start := time.Now()
	Log.Infof("ExpandAsset")
	if w == nil {
		return nil, "", fmt.Errorf("wallet is not created/unlocked")
	}
	if !p.IsReady() {
		return nil, "", fmt.Errorf("not ready")
	}
	stakeAsset := indexer.GetStakeAssetName(p.GetSyncHeightL1())
	if stakeAsset == assetName {
		return nil, "", fmt.Errorf("asset %s is controlled by contract", assetName)
	}

	channel := p.GetChannel(channelId)
	if channel == nil {
		return nil, "", fmt.Errorf("can't find channel %s", channelId)
	}
	channel.Mutex.RLock()
	matchesWallet := channel.LocalWallet() != nil && channel.LocalWallet().GetWalletId() == w.GetWalletId() && channel.LocalWallet().GetPaymentPubKey().IsEqual(w.GetPaymentPubKey())
	initiator := channel.IsInitiator
	channel.Mutex.RUnlock()
	if !matchesWallet {
		return nil, "", fmt.Errorf("channel signer does not match captured recovery account")
	}
	if !p.IsPeerOnline(channel.PeerNodeId) {
		return nil, "", fmt.Errorf("peer is offline")
	}
	if !initiator {
		return nil, "", fmt.Errorf("only initiator can perform this interface")
	}

	var value *Decimal
	anchorIds := make([]string, 0)
	var itemErrors []error
	reads := &expandReads{}
	asset := ParseAssetString(assetName)
	if assetName == "" {
		if err := p.planExpansion(channel, reads, nil); err != nil {
			return nil, "", err
		}
		assets := make([]indexer.AssetName, 0, len(reads.inputs))
		for name := range reads.inputs {
			if name.String() != stakeAsset {
				assets = append(assets, name)
			}
		}
		sort.Slice(assets, func(i, j int) bool {
			left := STPPolicyFor(&AssetName{AssetName: assets[i]}).AccountBased
			right := STPPolicyFor(&AssetName{AssetName: assets[j]}).AccountBased
			if left != right {
				return left
			}
			return assets[i].String() < assets[j].String()
		})
		for i, name := range assets {
			if progress != nil {
				progress(name.String(), i+1, len(assets))
			}
			ids, amt, err := p.expandAssetInChannelForWallet(channel, &name, w, reads)
			anchorIds = append(anchorIds, ids...)
			value = value.Add(amt)
			if err != nil && !errors.Is(err, errNoExpansionInput) {
				itemErrors = append(itemErrors, fmt.Errorf("expand asset %s: %w", name.String(), err))
			}
			if errors.Is(err, errExpansionState) || errors.Is(err, errExpansionBroadcast) {
				break
			}
		}
	} else {
		if asset == nil {
			return nil, "", fmt.Errorf("invalid asset name %s", assetName)
		}
		if err := ValidateSTPAsset(asset, STPOpExpand); err != nil {
			return nil, "", err
		}
		if progress != nil {
			progress(assetName, 1, 1)
		}
		var err error
		anchorIds, value, err = p.expandAssetInChannelForWallet(channel, asset, w, reads)
		if err != nil {
			itemErrors = append(itemErrors, fmt.Errorf("expand asset %s: %w", asset.String(), err))
		}
		if value != nil {
			Log.Infof("expandAsset %s %s", asset.String(), value.String())
		}
	}

	Log.Infof("ExpandAsset finished, %v", time.Since(start))
	return anchorIds, value.String(), errors.Join(itemErrors...)
}

func (p *Manager) ReopenChannel(expandAll bool) (string, error) {
	return p.startReopen(expandAll, nil, nil)
}

func (p *Manager) startReopen(expandAll bool, explicit *FundingInitOptions, fee *ChannelFeeConfig) (string, error) {
	release, err := p.beginChannelAssetWrite("")
	if err != nil {
		return "", err
	}
	defer release()
	c, err := p.captureClosedSingleUTXOTopup()
	if err != nil {
		return "", err
	}
	id, err := p.reopenFunding(c.wallet, c.client, "", "", explicit, fee, nil)
	if err != nil || !expandAll {
		return id, err
	}
	for i := 0; i < 20; i++ {
		if ch := p.GetChannel(id); ch != nil {
			ch.Mutex.RLock()
			ready := ch.Status == CS_READY && ch.LocalWallet() != nil && ch.LocalWallet().GetWalletId() == c.wallet.GetWalletId() && ch.LocalWallet().GetPaymentPubKey().IsEqual(c.wallet.GetPaymentPubKey())
			ch.Mutex.RUnlock()
			if ready {
				_, _, err = p.expandAssetForWallet(c.wallet, id, "", nil)
				return id, err
			}
		}
		time.Sleep(3 * time.Second)
	}
	return id, fmt.Errorf("waiting for channel ready before expansion")
}

func (p *Manager) ReopenChannelWithFunds(channelID, parentID string) (string, error) {
	if channelID == "" || parentID == "" {
		return "", fmt.Errorf("reviewed channel and closing parent are required")
	}
	release, err := p.beginChannelAssetWrite("")
	if err != nil {
		return "", err
	}
	defer release()
	c, err := p.captureClosedSingleUTXOTopup()
	if err != nil {
		return "", err
	}
	return p.reopenFunding(c.wallet, c.client, channelID, parentID, nil, nil, nil)
}

func (p *Manager) reopenFunding(w common.Wallet, client NodeRPCClient, expectedChannelID, expectedParentID string, explicit *FundingInitOptions, fee *ChannelFeeConfig, resume *FundingReservation) (string, error) {
	if !p.closedSpendMu.TryLock() {
		return "", fmt.Errorf("closed channel operation in progress")
	}
	defer p.closedSpendMu.Unlock()
	if !p.IsReady() {
		return "", fmt.Errorf("not ready")
	}
	address, err := p.channelIDForWallet(w)
	if err != nil {
		return "", err
	}
	if expectedChannelID != "" && address != expectedChannelID {
		return "", fmt.Errorf("captured recovery channel payment keys changed")
	}
	if err := p.rejectPublicChannel(w); err != nil {
		return "", err
	}
	if !p.CheckSuperNodeStatus() {
		return "", fmt.Errorf("peer is offline")
	}
	if err := p.RejectStakedAddr(w.GetPaymentPubKey().SerializeCompressed(), address); err != nil {
		return "", err
	}
	if p.HasContractInChannel(address) {
		return "", fmt.Errorf("contract exists, not allow to reopen channel")
	}
	saved := p.pendingReopen(w, address)
	if resume != nil && saved != resume {
		return "", fmt.Errorf("reopen funding already changed")
	}
	if err = p.checkReopen(w, address, saved); err != nil {
		return "", err
	}
	if saved != nil {
		if expectedParentID != "" && expectedParentID != saved.Reopen.ParentID {
			return "", fmt.Errorf("pending reopen belongs to a different closing parent")
		}
		expectedParentID = saved.Reopen.ParentID
	}
	// L2 balances never gate reopening or trigger a wallet sweep.
	stored, err := p.LoadChannelInDB(address)
	var previousFee *ChannelFeeConfig
	if errors.Is(err, indexer.ErrKeyNotFound) {
		info, err := p.peerReopen(w, address, expectedParentID)
		if err != nil {
			return "", err
		}
		previousFee = NewFromOpenChannelFee(info.Fee)
	} else if err != nil {
		return "", err
	} else {
		if stored.Status == CS_CLOSED {
			return "", fmt.Errorf("use normal open after a cooperative close")
		}
		if stored.Status != CS_CLOSED_FORCELY || stored.LocalChanCfg.PaymentKey == nil || !stored.LocalChanCfg.PaymentKey.IsEqual(w.GetPaymentPubKey()) || stored.RemoteCommitment == nil || stored.RemoteCommitment.CommitTx == nil {
			return "", fmt.Errorf("invalid force-closed channel")
		}
		parent := stored.RemoteCommitment.CommitTx.TxID()
		if expectedParentID != "" && expectedParentID != parent {
			return "", fmt.Errorf("reviewed closing parent changed")
		}
		if withdrawal, err := p.storedWithdrawal(stored); err != nil {
			return "", err
		} else if withdrawal != nil && withdrawal.Status != RS_CLOSED {
			return "", fmt.Errorf("closed channel withdrawal is pending")
		}
		if err := p.checkClosedCommitments(stored); err != nil {
			return "", err
		}
		previousFee = reopenFeeConfig(&Channel{ChannelInDB: *stored})
	}
	var opts FundingInitOptions
	switch {
	case saved != nil:
		out, err := p.checkClosedTopup(w, saved)
		if err != nil {
			return "", err
		}
		quote, err := parseClosedSingleUTXOQuote(saved.Reopen.Topup.Quote)
		if err != nil {
			return "", err
		}
		opts = FundingInitOptions{Memo: "reopen", FundingUtxo: out, Amount: out.Value(), InitialCapacity: out.Value(), FeeRate: quote.FeeRate}
	case explicit != nil:
		opts = *explicit
	default:
		policy := closedReopenExplicitFunding
		if expectedChannelID != "" {
			policy = closedReopenExistingFundingOnly
		}
		opts, fee, err = p.prepareClosedReopenFunding(address, previousFee, policy)
		if err != nil {
			return "", err
		}
	}
	if err := p.preserveClosedSourceForWallet(address, w); err != nil {
		return "", err
	}
	if opts.NeedSendFundingTx && len(opts.Outpoints) == 0 {
		opts.Outpoints, err = p.selectWalletFundingOutpointsForWallet(w, opts.FeeRate, opts.Amount, fee)
		if err != nil {
			return "", err
		}
	}
	r, err := p.initInitiatorFundingReservationForWallet(w, opts)
	if err != nil {
		return "", err
	}
	if saved != nil {
		// The confirmed output can be selected from L1 on any subsequent attempt.
		if err := DeleteReservation(p.db, RESV_TYPE_OPEN, saved.Id); err != nil {
			return "", err
		}
		p.DelResvWithId(saved.Id)
	}
	return p.runOpen(client, r, "")
}

func (p *Manager) prepareClosedReopenFunding(address string, feeCfg *ChannelFeeConfig, policy closedReopenFundingPolicy) (FundingInitOptions, *ChannelFeeConfig, error) {
	// Only a complete, successfully classified list can establish that a
	// second transfer is needed. GetUtxoListWithTicker drops lookup errors.
	if p.l1IndexerClient == nil {
		return FundingInitOptions{}, nil, fmt.Errorf("Bitcoin indexer unavailable")
	}
	source, ok := p.l1IndexerClient.getActiveIndexer().(completeL1PlainOutputs)
	if !ok {
		return FundingInitOptions{}, nil, fmt.Errorf("indexer does not provide a complete Bitcoin output list")
	}
	utxos, err := source.GetCompleteL1PlainOutputs(address)
	if err != nil {
		return FundingInitOptions{}, nil, err
	}
	if utxos == nil {
		return FundingInitOptions{}, nil, fmt.Errorf("Bitcoin output list unavailable")
	}
	if local := p.l1IndexerClient.localAssets; local != nil {
		utxos, err = local.plainOutputs(address, utxos)
		if err != nil {
			return FundingInitOptions{}, nil, err
		}
	}
	for _, out := range utxos {
		if out == nil || out.OutPoint == "" {
			return FundingInitOptions{}, nil, fmt.Errorf("incomplete Bitcoin funding output")
		}
	}
	if policy == closedReopenExistingFundingOnly && len(utxos) == 0 {
		return FundingInitOptions{}, nil, closedChannelFundingApprovalRequired(address)
	}
	ledger, err := p.l2IndexerClient.GetChannelLedger(address)
	if err != nil {
		return FundingInitOptions{}, nil, fmt.Errorf("GetChannelLedger %s failed: %v", address, err)
	}
	hasHistory := channelLedgerHasHistory(address, ledger)
	if hasHistory {
		feeCfg = reopenFeeConfigWithoutOpeningFee(feeCfg)
	}
	fundingFeeCfg := feeCfg
	if !hasHistory {
		fundingFeeCfg = NewFeeConfig()
	}
	sort.Slice(utxos, func(i, j int) bool { return utxos[i].Value > utxos[j].Value })
	var readErr error
	output := selectReopenFundingOutput(utxos, feeCfg.MinCapacity(), func(outpoint string) bool {
		protected, err := p.utxoLockerL1.inputRequiresProtocolProof(outpoint)
		if err != nil {
			readErr = err
			return true
		}
		if protected {
			return true
		}
		_, err = p.l2IndexerClient.GetAscendData(outpoint)
		if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
			readErr = err
			return true
		}
		return err == nil
	})
	if readErr != nil {
		return FundingInitOptions{}, nil, fmt.Errorf("cannot verify existing channel funding: %w", readErr)
	}
	if policy == closedReopenExistingFundingOnly && output == nil {
		return FundingInitOptions{}, nil, closedChannelFundingApprovalRequired(address)
	}
	opts := FundingInitOptions{FeeRate: p.GetFeeRate(), Memo: "reopen", NeedSendFundingTx: output == nil}
	if output == nil {
		opts.Amount = fundingFeeCfg.MinCapacity()
	} else {
		opts.Amount, opts.FundingUtxo = output.Value, OutputInfoToOutput(output)
	}
	opts.InitialCapacity = opts.Amount
	if output != nil {
		actual, err := p.validateClosedReopenExistingFunding(address, opts.FundingUtxo, opts.Amount)
		if err != nil {
			return FundingInitOptions{}, nil, err
		}
		opts.FundingUtxo = actual
	}
	return opts, fundingFeeCfg, nil
}

type ChannelFundingView struct {
	Address         string               `json:"address"`
	State           string               `json:"state"`
	Reason          string               `json:"reason,omitempty"`
	OutsideAssets   indexer.TxAssets     `json:"outsideAssets"`
	AddressAssets   []DisplayAsset       `json:"addressAssets"`
	FundingAction   ChannelFundingAction `json:"fundingAction,omitempty"`
	CanReviewExpand bool                 `json:"canReviewExpand"`
	DisplayError    string               `json:"displayError,omitempty"`
	StakeAsset      string               `json:"stakeAsset,omitempty"`
	StakeAmount     string               `json:"stakeAmount,omitempty"`
	ClosingTxID     string               `json:"closingTxId,omitempty"`
}

// GetChannelOverview reads the current account's channel state and, for an
// active private channel, the unmanaged assets Expand uses as its starting point.
func (p *Manager) GetChannelOverview() (*ChannelFundingView, error) {
	w, err := p.captureWalletIdentity()
	if err != nil {
		return nil, err
	}
	view, err := p.channelOverview(w, true)
	if err != nil {
		return view, err
	}
	p.populateChannelFundingDisplay(w, view)
	return view, nil
}

func (p *Manager) channelOverview(w common.Wallet, includeOutside bool) (*ChannelFundingView, error) {
	address, err := p.channelIDForWallet(w)
	if err != nil {
		return nil, err
	}
	view := &ChannelFundingView{Address: address, State: "unchecked"}
	public, err := p.isPublicChannel(w)
	if err != nil {
		return view, err
	}
	if public {
		view.State = "public"
		return view, nil
	}
	if channel := p.GetActiveChannelWithId(address); channel != nil {
		channel.Mutex.RLock()
		hasContract := len(channel.Contract) != 0
		channel.Mutex.RUnlock()
		if hasContract {
			view.State = "public"
			return view, nil
		}
		view.State = "active"
		if includeOutside {
			p.mutex.RLock()
			status := p.status
			p.mutex.RUnlock()
			height := -1
			if status != nil {
				status.RLock()
				height = status.SyncHeightL1
				status.RUnlock()
			}
			view.OutsideAssets, err = p.channelOutsideAssets(channel, indexer.GetStakeAssetName(height))
			if view.OutsideAssets == nil {
				view.OutsideAssets = indexer.TxAssets{}
			}
		}
		return view, err
	}
	if stored, err := p.LoadChannelInDB(address); err == nil {
		if len(stored.Contract) != 0 {
			view.State = "public"
			return view, nil
		}
		if stored.Status == CS_CLOSED_FORCELY {
			withdrawal, err := p.storedWithdrawal(stored)
			if err != nil {
				return view, err
			}
			view.State = "closed"
			if stored.ClosingTx != nil &&
				stored.RemoteCommitment != nil && stored.RemoteCommitment.CommitTx != nil &&
				stored.ClosingTx.TxID() == stored.RemoteCommitment.CommitTx.TxID() &&
				withdrawal == nil {
				view.ClosingTxID = stored.ClosingTx.TxID()
			}
			return view, nil
		}
		if stored.Status != CS_CLOSED {
			view.State, view.Reason = "pending", "Channel state requires synchronization."
			return view, nil
		}
	} else if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return view, err
	}
	saved := p.pendingReopen(w, address)
	if err := p.checkReopen(w, address, saved); err != nil {
		view.State, view.Reason = "pending", err.Error()
	}
	return view, nil
}

// PreviewChannelFunding verifies funding eligibility on request before opening
// or reopening. Rendering the channel overview uses GetChannelOverview.
func (p *Manager) PreviewChannelFunding() (*ChannelFundingView, error) {
	w, err := p.captureWalletIdentity()
	if err != nil {
		return nil, err
	}
	view, err := p.channelOverview(w, false)
	if err != nil || view.State != "unchecked" {
		return view, err
	}
	address := view.Address
	stake, err := p.stakeAtAddress(w.GetPaymentPubKey().SerializeCompressed(), address)
	if err != nil {
		return view, err
	}
	if stake != nil {
		view.State, view.StakeAsset, view.StakeAmount = "staked", stake.AssetName, stake.AssetAmt
		return view, nil
	}
	peer, err := p.reviewPeerChannel(w, address)
	if err != nil {
		return view, err
	}
	if peer != nil {
		view.State = "closed"
		p.notifyPeerReopen(w, address)
		return view, nil
	}
	utxos, err := p.l1IndexerClient.GetUtxosWithAddress(address)
	if err != nil {
		return view, err
	}
	view.State = "open"
	if len(utxos) > 0 {
		view.State = "unanchored"
	}
	view.FundingAction = channelFundingOpen
	return view, nil
}

func (p *Manager) channelOutsideAssets(channel *Channel, stakeAsset string) (indexer.TxAssets, error) {
	channel.Mutex.RLock()
	address, controlled := channel.Address, channel.UtxosInControl()
	proofInventories, err := p.captureExpansionInventories(channel, nil)
	custody := snapshotExternalFundingCustody(channel)
	channel.Mutex.RUnlock()
	if err != nil {
		return nil, err
	}
	outputs, staged, err := p.loadChannelExpansionOutputs(address, controlled, custody, nil)
	if err != nil {
		return nil, err
	}
	ownedProofAssets, err := expansionInventoryAssets(proofInventories)
	if err != nil {
		return nil, err
	}
	var outside indexer.TxAssets
	for point, output := range outputs {
		if admitted := staged[point]; admitted != nil {
			asset := admitted.Allocation
			asset.Name = admitted.Asset
			if err := outside.Add(&asset); err != nil {
				return nil, err
			}
			continue
		}
		if allocations := ownedProofAssets[point]; len(allocations) != 0 {
			for _, asset := range allocations {
				if err := outside.Add(&asset); err != nil {
					return nil, err
				}
			}
		} else if output.Value() > 0 && len(output.Assets) == 0 {
			// Plain expansion only takes entire uncolored outputs. Do not
			// advertise leftover carrier sats as an independent BTC input.
			sats := output.Value()
			if err := outside.Add(&indexer.AssetInfo{Name: indexer.ASSET_PLAIN_SAT, Amount: *indexer.NewDefaultDecimal(sats)}); err != nil {
				return nil, err
			}
		}
		for _, asset := range output.Assets {
			if _, private := stpAssetProtocols.byName[asset.Name.Protocol].(STPAssetExpansionFunding); private {
				continue
			}
			if err := outside.Add(&asset); err != nil {
				return nil, err
			}
		}
	}
	return slices.DeleteFunc(outside, func(asset indexer.AssetInfo) bool {
		// Filter asset entries, not whole outputs. A BRC-20 carrier may
		// also contain its transfer inscription.
		return asset.Name.String() == stakeAsset ||
			asset.Name.Protocol == indexer.PROTOCOL_NAME_ORDX && asset.Name.Type == indexer.ASSET_TYPE_NFT
	}), nil
}

func (p *Manager) selectRebuildOutput(address string, ledger []*sindexer.ChannelLedgerEntry) (*TxOutput, error) {
	utxos := p.l1IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	sort.Slice(utxos, func(i, j int) bool {
		return utxos[i].Value > utxos[j].Value
	})

	for _, utxo := range utxos {
		protected, err := p.utxoLockerL1.inputRequiresProtocolProof(utxo.OutPoint)
		if err != nil {
			return nil, err
		}
		if protected {
			continue
		}
		if !hasExactRebuildAnchor(address, utxo.OutPoint, ledger) {
			continue
		}
		Log.Infof("rebuild funding utxo %s accepted: exact confirmed ascending outpoint", utxo.OutPoint)
		return OutputInfoToOutput(utxo), nil
	}
	return nil, nil
}

// RebuildChannel is reserved for phase two: neither peer has usable channel
// data, but the indexer proves prior Anchors. Reconstruct entitlements and
// commitment safety from evidence before reusing or replacing an Anchor.
// A closed server record, even without local data, belongs to ReopenChannel.
func (p *Manager) RebuildChannel() (string, error) {
	return p.RebuildChannelWithUtxo("")
}

func (p *Manager) RebuildChannelWithUtxo(fundingUtxo string) (string, error) {
	release, gateErr := p.beginChannelAssetWrite("")
	if gateErr != nil {
		return "", gateErr
	}
	defer release()

	start := time.Now()
	Log.Infof("RebuildChannel")
	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}
	if err := p.rejectPublicChannel(p.wallet); err != nil {
		return "", err
	}
	if !p.IsReady() {
		return "", fmt.Errorf("not ready")
	}
	if !p.CheckSuperNodeStatus() {
		return "", fmt.Errorf("peer is offline")
	}
	if channel := p.GetActiveChannel(); channel != nil && channel.Status > CS_CLOSED {
		return "", fmt.Errorf("channel %s exists", channel.ChannelId)
	}

	address, err := p.GetChannelAddress()
	if err != nil {
		Log.Errorf("GetChannelAddress failed. %v", err)
		return "", err
	}
	if err := p.rejectUnfinishedChannelLifecycle(address); err != nil {
		return "", err
	}
	if err := p.RejectStakedAddr(p.wallet.GetPaymentPubKey().SerializeCompressed(), address); err != nil {
		return "", err
	}
	if p.HasContractInChannel(address) {
		return "", fmt.Errorf("contract exists, not allow to rebuild channel")
	}

	ledger, err := p.l2IndexerClient.GetChannelLedger(address)
	if err != nil {
		return "", fmt.Errorf("GetChannelLedger %s failed: %v", address, err)
	}

	var output *TxOutput
	if fundingUtxo != "" {
		protected, err := p.utxoLockerL1.inputRequiresProtocolProof(fundingUtxo)
		if err != nil {
			return "", err
		}
		if protected {
			return "", fmt.Errorf("funding utxo %s is a protected asset carrier", fundingUtxo)
		}
		output, err = p.l1IndexerClient.GetTxOutput(fundingUtxo)
		if err != nil {
			return "", err
		}
		if output == nil || output.HasAsset() {
			return "", fmt.Errorf("funding utxo %s has assets", fundingUtxo)
		}
		pkScript, err := GetPkScriptFromAddress(address)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(output.OutValue.PkScript, pkScript) {
			return "", fmt.Errorf("funding utxo %s is not locked to channel address %s", fundingUtxo, address)
		}
		if !hasExactRebuildAnchor(address, fundingUtxo, ledger) {
			return "", fmt.Errorf("funding utxo %s has no exact confirmed ascending Anchor for this channel", fundingUtxo)
		}
		Log.Infof("rebuild funding utxo %s accepted: exact confirmed ascending outpoint", fundingUtxo)
	} else {
		output, err = p.selectRebuildOutput(address, ledger)
		if err != nil {
			return "", err
		}
		if output == nil {
			return "", fmt.Errorf("no L1 channel utxo can rebuild without opening anchor; use reopen/open for unanchored assets")
		}
	}
	channelId, err := p.FunderInitReOpenProcess(output.Value(), output, "rebuild", false, true, nil, "")
	Log.Infof("RebuildChannel finished, %v", time.Since(start))
	return channelId, err
}

func (p *Manager) RestoreChannel(channelId string) (*Channel, error) {
	if gateErr := p.CheckAccountWrite("wallets", AccountManagedDataGlobalScope); gateErr != nil {
		return nil, gateErr
	}
	owner, err := p.captureWalletIdentity()
	if err != nil {
		return nil, err
	}
	if err := p.rejectUnfinishedChannelLifecycleForWallet(channelId, owner); err != nil {
		return nil, err
	}
	if p.db == nil {
		return nil, fmt.Errorf("channel backup storage unavailable")
	}

	// Snapshot before any remote reads. The old runtime and its durable input
	// claims remain usable until a wholly validated replacement can be written.
	current := p.GetChannel(channelId)
	before, err := p.db.Read([]byte(GetChannelKey(channelId)))
	if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, err
	}
	candidate, err := p.getChannelFromDKVSForWallet(channelId, owner)
	if err != nil {
		return nil, err
	}
	if candidate.Status == CS_READY {
		if _, err := p.inspectSTPReadyJournals(&candidate.ChannelInDB); err != nil {
			return nil, err
		}
		if recovered, err := p.LoadSTPRevocationRecovery(&candidate.ChannelInDB); err != nil {
			return nil, err
		} else if recovered != nil {
			candidate = newPeerSnapshotChannel(recovered, p, owner)
		}
	}
	view, err := p.channelMaterialRestoreView(candidate)
	if err != nil {
		return nil, err
	}
	for _, commit := range []*ChannelCommitment{candidate.LocalCommitment, candidate.RemoteCommitment} {
		if commit == nil {
			return nil, fmt.Errorf("missing channel backup commitment")
		}
		if _, err := encodeAuxiliaryRecovery(candidate, commit); err != nil {
			return nil, err
		}
		if view != nil {
			if err := p.verifySTPChannelProofsWithView(candidate, commit.CommitTx, commit.AssetProofs, STPOpCommit, view); err != nil {
				return nil, err
			}
			for _, child := range commit.AuxiliaryRecovery {
				if err := p.verifySTPChannelProofsWithView(candidate, child.CommitTx, child.AssetProofs, STPOpForceClose, view); err != nil {
					return nil, err
				}
			}
		}
	}
	result, err := p.installDKVSChannel(candidate, current, owner, before)
	if err != nil {
		return nil, err
	}
	if tower := p.GetWatchTower(); tower != nil && result.Status == CS_READY {
		tower.CleanCurrentRemoteCommitTx(result)
	}
	Log.Infof("channel %s %d is restored from dkvs", channelId, result.CommitHeight)
	return result, nil
}

// Called only after detached backup validation. No indexer, backup or proof
// provider runs under the live channel/manager locks.
func (p *Manager) installDKVSChannel(candidate, current *Channel, owner common.Wallet, before []byte) (*Channel, error) {
	channelID := candidate.ChannelId
	if current != nil {
		if !current.Mutex.TryLock() {
			return nil, fmt.Errorf("channel %s is busy; restore not applied", channelID)
		}
		defer current.Mutex.Unlock()
		if current.IsBusy() {
			return nil, fmt.Errorf("channel %s is busy; restore not applied", channelID)
		}
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.wallet == nil || p.wallet.GetWalletId() != owner.GetWalletId() || p.wallet.GetPaymentPubKey() == nil ||
		!p.wallet.GetPaymentPubKey().IsEqual(owner.GetPaymentPubKey()) || p.channelMap[channelID] != current {
		return nil, fmt.Errorf("account or channel changed during backup restore")
	}
	if err := p.rejectUnfinishedChannelLifecycleLocked(channelID, owner.GetWalletId(), owner.GetPaymentPubKey().SerializeCompressed()); err != nil {
		return nil, err
	}
	raw, err := p.db.Read([]byte(GetChannelKey(channelID)))
	if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, err
	}
	if !bytes.Equal(raw, before) {
		return nil, fmt.Errorf("durable channel changed during backup restore")
	}
	if len(raw) != 0 {
		var local ChannelInDB
		if err := decodeLocalSTPChan(p.db, raw, &local); err != nil {
			return nil, err
		}
		if err := validateDKVSReplacement(&local, &candidate.ChannelInDB); err != nil {
			return nil, err
		}
		if candidate.Status == CS_READY && local.Status == CS_READY &&
			(local.FundingTime != candidate.FundingTime || local.CommitHeight != candidate.CommitHeight) {
			if err := p.requireSTPReadyJournals(&local); err != nil {
				return nil, fmt.Errorf("existing channel recovery remains unresolved: %w", err)
			}
		}
	}
	if current != nil {
		if err := validateDKVSReplacement(&current.ChannelInDB, &candidate.ChannelInDB); err != nil {
			return nil, err
		}
	}
	if candidate.Status == CS_READY {
		if err := p.requireSTPReadyJournals(&candidate.ChannelInDB); err != nil {
			return nil, err
		}
	}
	// This replaces the c- value and its Locker claims in the same atomic
	// write. Do not delete the old key, reservation or journal as a pre-step.
	if p.utxoLockerL1 == nil && len(stpProtectedInputs(&candidate.ChannelInDB)) != 0 {
		return nil, fmt.Errorf("channel backup cannot restore protected inputs without the L1 locker")
	}
	candidate, err = p.installStoredFrame(candidate, current)
	if err != nil {
		return nil, err
	}
	if candidate.Status > CS_CLOSED {
		p.installChannelLocked(candidate)
	} else if current != nil {
		p.removeChannelLocked(current)
	}
	return candidate, nil
}

func validateDKVSReplacement(local, candidate *ChannelInDB) error {
	if local.ChannelId != candidate.ChannelId || candidate.FundingTime < local.FundingTime ||
		(candidate.FundingTime == local.FundingTime && candidate.CommitHeight < local.CommitHeight) {
		return fmt.Errorf("channel backup would restore an earlier obligation")
	}
	if candidate.FundingTime == local.FundingTime && candidate.CommitHeight == local.CommitHeight &&
		(local.Status != candidate.Status || !bytes.Equal(local.ChannelHash, candidate.ChannelHash) ||
			!equalSTPAssetProofs(local.AssetFunding, candidate.AssetFunding) ||
			!equalSTPCommitmentPackage(local.LocalCommitment, candidate.LocalCommitment) ||
			!equalSTPCommitmentPackage(local.RemoteCommitment, candidate.RemoteCommitment)) {
		return fmt.Errorf("channel backup conflicts with the current commitment")
	}
	return nil
}
