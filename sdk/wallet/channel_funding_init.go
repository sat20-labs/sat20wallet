package wallet

import (
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/txscript"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

type FundingInitOptions struct {
	FeeRate             int64
	Amount              int64
	Outpoints           []string
	FundingUtxo         *TxOutput
	Memo                string
	NeedSendFundingTx   bool
	SkipOpeningAnchorTx bool
	L2DrainTxId         string
	InitialCapacity     int64
}

func (p *Manager) GetServerWalletAddress() string {
	if p.serverNode == nil || p.serverNode.Pubkey == nil {
		return ""
	}
	return PublicKeyToP2TRAddress(p.serverNode.Pubkey)
}

func (p *Manager) SelectWalletFundingOutpoints(feeRate, amt int64, feeCfg *ChannelFeeConfig) ([]string, error) {
	if p.wallet == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	return p.selectWalletFundingOutpointsForWallet(p.wallet.Clone(), feeRate, amt, feeCfg)
}

func (p *Manager) selectWalletFundingOutpointsForWallet(w common.Wallet, feeRate, amt int64, feeCfg *ChannelFeeConfig) ([]string, error) {
	if w == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	address := w.GetAddress()
	outputs := p.GetIndexerClient().GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	if len(outputs) == 0 {
		Log.Errorf("no plain sats")
		return nil, fmt.Errorf("no plain sats")
	}
	if feeCfg == nil {
		feeCfg = NewFeeConfig()
	}
	feeToDAO := feeCfg.FeeToDAO()
	if feeToDAO < 0 {
		return nil, fmt.Errorf("invalid fee config: fee to dao is %d", feeToDAO)
	}

	var weightEstimate utils.TxWeightEstimator
	weightEstimate.AddP2WSHOutput()
	if feeToDAO > 0 {
		weightEstimate.AddP2WSHOutput()
	}
	weightEstimate.AddP2TROutput()

	value := int64(0)
	utxos := make([]string, 0)
	p.GetUtxoLocker().Reload(address)
	for _, out := range outputs {
		if p.GetUtxoLocker().IsLocked(out.OutPoint) {
			continue
		}
		value += out.Value
		utxos = append(utxos, out.OutPoint)
		weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		requiredFee := weightEstimate.Fee(feeRate)
		if value >= amt+requiredFee {
			break
		}
	}
	required := amt + weightEstimate.Fee(feeRate)
	if value < required {
		return nil, fmt.Errorf("no enough plain sats to pay fee, required %d but only %d", required, value)
	}

	return utxos, nil
}

// Open preview and execution use the same fee and single-output selection.
func (p *Manager) openFunding(address string, amount int64) (*ChannelFeeConfig, *TxOutput, error) {
	info, err := p.GetChannelOpenFeeInServer()
	if err != nil {
		return nil, nil, err
	}
	if info == nil || info.OpenFee == nil {
		return nil, nil, fmt.Errorf("server returned empty channel fee config")
	}
	fee := NewFromOpenChannelFee(info.OpenFee)
	history, err := p.channelLedgerHasHistory(address)
	if err != nil {
		return nil, nil, err
	}
	if history {
		fee = reopenFeeConfigWithoutOpeningFee(fee)
	}
	if fee.FeeToDAO() != 0 || amount < fee.MinCapacity() {
		return fee, nil, nil
	}
	out, err := p.channelFundingOutput(address, amount)
	return fee, out, err
}

// PreviewOpenChannel calculates the amount that will be committed to the
// channel and the L1 input required for it.  It only reads the service
// configuration and local UTXO/indexer state; it does not reserve, sign, or
// broadcast anything.
func (p *Manager) PreviewOpenChannel(feeRate, amt int64) (*wwire.ChannelOpenFeeInfo, error) {
	if p.wallet == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	channelID, err := p.GetChannelAddress()
	if err != nil {
		return nil, err
	}
	if err := p.rejectPublicChannel(p.wallet); err != nil {
		return nil, err
	}
	if err := p.rejectUnfinishedChannelLifecycle(channelID); err != nil {
		return nil, err
	}
	if feeRate < 0 {
		return nil, fmt.Errorf("invalid fee rate %d", feeRate)
	}
	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}
	if amt <= 0 {
		return nil, fmt.Errorf("invalid channel amount %d", amt)
	}

	feeCfg, output, err := p.openFunding(channelID, amt)
	if err != nil {
		return nil, err
	}
	info := *feeCfg.ToOpenChannelFeeInfo()
	info.Amount = amt
	info.ChannelCapacity = amt - info.FeeToDAO
	if amt < info.MinCapacity {
		info.Valid = false
		info.ValidationError = fmt.Sprintf("channel capacity must be at least %d sats", info.MinCapacity)
		return &info, nil
	}
	if output != nil {
		info.ChannelCapacity = output.Value()
		return &info, nil
	}
	info.Valid = false
	outpoints, err := p.SelectWalletFundingOutpoints(feeRate, amt, feeCfg)
	if err != nil {
		info.ValidationError = err.Error()
		return &info, nil
	}

	var inputValue int64
	var weightEstimate utils.TxWeightEstimator
	weightEstimate.AddP2WSHOutput()
	if feeCfg.FeeToDAO() > 0 {
		weightEstimate.AddP2WSHOutput()
	}
	for _, outpoint := range outpoints {
		output, err := p.getL1TxOutput(outpoint)
		if err != nil {
			return nil, err
		}
		if output == nil {
			return nil, fmt.Errorf("empty funding output %s", outpoint)
		}
		inputValue += output.Value()
		weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
	}

	baseFee := weightEstimate.Fee(feeRate)
	weightWithChange := weightEstimate
	weightWithChange.AddP2TROutput()
	changeFee := weightWithChange.Fee(feeRate)
	info.EstimatedNetworkFee = baseFee
	info.RequiredInputSats = amt + baseFee
	if inputValue >= amt+changeFee && inputValue-(amt+changeFee) >= 330 {
		info.EstimatedNetworkFee = changeFee
		info.RequiredInputSats = amt + changeFee
		info.ChangeSats = inputValue - info.RequiredInputSats
	}
	info.SelectedInputSats = inputValue
	info.Valid = inputValue >= info.RequiredInputSats
	if !info.Valid {
		info.ValidationError = fmt.Sprintf("no enough plain sats to pay fee, required %d but only %d", info.RequiredInputSats, inputValue)
	}
	return &info, nil
}

func (p *Manager) InitInitiatorFundingReservation(opts FundingInitOptions) (*FundingReservation, error) {
	if p.wallet == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	return p.initInitiatorFundingReservationForWallet(p.wallet.Clone(), opts)
}

func (p *Manager) initInitiatorFundingReservationForWallet(w common.Wallet, opts FundingInitOptions) (*FundingReservation, error) {
	if w == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	if p.serverNode == nil || p.serverNode.NodeId == nil || p.serverNode.Pubkey == nil {
		return nil, fmt.Errorf("server node is not configured")
	}

	resv := &FundingReservation{}
	resv.InitRuntime()
	resv.Status = RS_INIT
	resv.IsInitiator = true
	resv.SetLocalWallet(w.Clone())
	resv.WalletId = resv.LocalWallet().GetWalletId()
	resv.NeedSendFundingTx = opts.NeedSendFundingTx
	resv.SkipOpeningAnchorTx = opts.SkipOpeningAnchorTx

	outpoints := append([]string(nil), opts.Outpoints...)
	if !opts.NeedSendFundingTx {
		if opts.FundingUtxo == nil {
			return nil, fmt.Errorf("funding utxo is nil")
		}
		resv.FundingUtxos = []*TxOutput{opts.FundingUtxo}
		outpoints = []string{opts.FundingUtxo.OutPointStr}
	}

	req := &wwire.OpenChannelRequest{
		MsgHeader:           wwire.NewMsgHeader(),
		NodeId:              resv.LocalWallet().GetNodePubKey().SerializeCompressed(),
		ChannelWalletId:     int(resv.LocalWallet().GetSubAccount()),
		FundingKey:          resv.LocalWallet().GetPaymentPubKey().SerializeCompressed(),
		FeeRate:             opts.FeeRate,
		LocalFundingAmount:  opts.Amount,
		Outpoints:           outpoints,
		NeedSendFundingTx:   opts.NeedSendFundingTx,
		SkipOpeningAnchorTx: opts.SkipOpeningAnchorTx,
		L2DrainTxId:         opts.L2DrainTxId,
		Memo:                []byte(opts.Memo),
	}
	msg, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	reqSig, err := resv.LocalWallet().SignMessageWithIndex(msg, 0)
	if err != nil {
		return nil, err
	}
	resv.Req = req
	resv.ReqSig = reqSig

	revBaseKey := resv.LocalWallet().GetRevocationBaseKey()
	paymentKey := resv.LocalWallet().GetPaymentPubKey()

	resv.Channel = &Channel{ChannelInDB: *NewChannelInDB(), manager: p, localWallet: w.Clone(), PeerRPC: p.serverNode.client}
	resv.Channel.LocalWalletId = w.GetId()
	resv.Channel.PeerNodeId = p.serverNode.NodeId.SerializeCompressed()
	resv.Channel.IsInitiator = true
	resv.Channel.LocalChanCfg.PaymentKey = paymentKey
	resv.Channel.LocalChanCfg.RevocationBasePoint = revBaseKey
	resv.Channel.LocalChanCfg.WalletId = resv.LocalWallet().GetSubAccount()
	resv.Channel.Memo = opts.Memo
	if opts.InitialCapacity > 0 {
		resv.Channel.Capacity = opts.InitialCapacity
	}

	return resv, nil
}
