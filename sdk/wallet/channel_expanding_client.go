package wallet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

func isIndexerNotFoundErr(err error) bool {
	return errors.Is(err, indexer.ErrKeyNotFound)
}

func (p *Manager) markRecoverAscended(resv *SplicingReservation, ascendData *sindexer.AscendData, utxo string) error {
	if ascendData == nil {
		return nil
	}
	if ascendData.FundingUtxo != "" && ascendData.FundingUtxo != utxo {
		return fmt.Errorf("ascend funding utxo mismatch %s != %s", ascendData.FundingUtxo, utxo)
	}
	if ascendData.Address != "" && ascendData.Address != resv.Channel.ChannelId {
		return fmt.Errorf("ascend channel mismatch %s != %s", ascendData.Address, resv.Channel.ChannelId)
	}
	if ascendData.AnchorTxId == "" {
		return fmt.Errorf("ascend anchor tx is empty for %s", utxo)
	}

	resv.RecoverAscended = true
	resv.RecoveredAnchorTxId = ascendData.AnchorTxId
	resv.RecoveredAnchorOutpoint = fmt.Sprintf("%s:0", ascendData.AnchorTxId)
	if _, err := p.getRecoveredAscendedOutput(resv); err != nil {
		resv.RecoverAscended = false
		resv.RecoveredAnchorTxId = ""
		resv.RecoveredAnchorOutpoint = ""
		return err
	}
	Log.Infof("recover ascended funding utxo %s with anchor %s", utxo, resv.RecoveredAnchorOutpoint)
	return nil
}

// ChannelExpansionObservation is a request-owned read of the exact selected
// outpoint. Both the funding planner and admission use it; neither rereads the
// general Bitcoin indexer while holding the business channel lock.
type ChannelExpansionObservation struct {
	point  string
	output *TxOutput
	ascend *sindexer.AscendData
}

// CanExpandFresh is true only for an observed outpoint without an existing
// Anchor. It never refreshes the observation or changes admission state.
func (o *ChannelExpansionObservation) CanExpandFresh() bool {
	return o != nil && o.point != "" && o.output != nil && o.output.OutPointStr == o.point && o.ascend == nil
}

func (p *Manager) ObserveChannelExpansion(channel *Channel, asset *indexer.AssetName, point string) (*ChannelExpansionObservation, error) {
	if channel == nil || asset == nil {
		return nil, fmt.Errorf("missing channel expansion input context")
	}
	channel.Mutex.RLock()
	err := ValidateSTPAssetForChannel(channel, asset, STPOpExpand)
	if err == nil && (!channel.IsReady() || channel.IsBusy()) {
		err = errExpansionState
	}
	if err == nil && len(channel.InControl([]string{point})) != 0 {
		err = fmt.Errorf("utxo has been in channel")
	}
	if err == nil {
		err = p.expansionInputCustody(channel, asset, point)
	}
	channel.Mutex.RUnlock()
	if err != nil {
		return nil, err
	}
	return p.observeChannelExpansion(point)
}

func (p *Manager) observeChannelExpansion(point string) (*ChannelExpansionObservation, error) {
	ascend, err := p.GetIndexerRPCClient_SatsNet().GetAscendData(point)
	if err != nil && !isIndexerNotFoundErr(err) {
		return nil, err
	}
	output, err := p.l1IndexerClient.getIndexedTxOutput(point)
	if err != nil {
		return nil, err
	}
	if output == nil || output.OutPointStr != point {
		return nil, fmt.Errorf("missing or mismatched channel expansion output %s", point)
	}
	return &ChannelExpansionObservation{point: point, output: output.Clone(), ascend: ascend}, nil
}

type stpAdmittedExpansion struct {
	channel *Channel
	height  int
	point   string
	asset   AssetName
	input   *TxOutput
	funding map[string][]byte
	entropy [32]byte
	anchor  []byte
}

func (p *Manager) AllowExpand(resv *SplicingReservation, utxo string) error {
	return p.AllowObservedChannelExpansion(resv, utxo, nil)
}

func (p *Manager) AllowObservedChannelExpansion(resv *SplicingReservation, utxo string, observation *ChannelExpansionObservation) error {
	if resv == nil || resv.AssetName == nil {
		return fmt.Errorf("missing channel expansion context")
	}
	resv.admittedExpansion = nil
	channel := resv.Channel
	assetName := resv.AssetName
	if err := ValidateSTPAssetForChannel(channel, &assetName.AssetName, STPOpExpand); err != nil {
		return err
	}
	protocol, err := STPAssetProtocolFor(&assetName.AssetName, STPOpExpand)
	if err != nil {
		return err
	}
	view, err := reservationAssetEvidenceView(&resv.RevocationInfo)
	if err != nil {
		return err
	}
	protocol = stpProtocolWithAssetView(protocol, view)
	if len(channel.InControl([]string{utxo})) > 0 {
		return fmt.Errorf("utxo has been in channel")
	}

	if err := p.expansionInputCustody(channel, &assetName.AssetName, utxo); err != nil {
		return err
	}
	if observation == nil {
		observation, err = p.observeChannelExpansion(utxo)
		if err != nil {
			return err
		}
	}
	if observation.point != utxo || observation.output == nil {
		return fmt.Errorf("expansion observation does not match the selected outpoint")
	}
	ascendData, info := observation.ascend, observation.output.Clone()
	resv.applyPeerSpliceFunding()
	var candidate *Channel
	var anchorProof []byte
	if _, supportsFunding := protocol.(STPAssetFundingProtocol); supportsFunding {
		candidate, _, err = p.stpFundingValidationContext(channel, nil, view)
		if err != nil {
			return err
		}
		if err := p.acceptSTPChannelFundsWithView(candidate, assetName, []*TxOutput{info}, resv.AssetFunding, resv.AssetEntropy, view); err != nil {
			return err
		}
		builder, ok := protocol.(STPAssetExpansionFunding)
		if !ok {
			return fmt.Errorf("%s does not support proof-backed expansion", protocol.Protocol())
		}
		anchorProof, err = builder.BuildExpansionAnchorProof(p, candidate, assetName, info)
		if err != nil {
			return err
		}
		if len(anchorProof) == 0 {
			return fmt.Errorf("missing %s expansion anchor proof", protocol.Protocol())
		}
		if err := p.verifyAcceptedExpansionSource(channel, assetName, utxo, candidate.AssetFunding[assetName.Protocol], candidate.AssetEntropy); err != nil {
			return err
		}
	}
	amt, _ := info.GetAssetV2(&assetName.AssetName)
	if amt.Sign() == 0 {
		return fmt.Errorf("utxo %s has not specific asset", utxo)
	}
	if !bytes.Equal(channel.ChanPoint.OutValue.PkScript, info.OutValue.PkScript) {
		return fmt.Errorf("utxo %s is not in channel address", utxo)
	}
	if err := protocol.VerifyInput(assetName, info); err != nil {
		return err
	}
	if err := AlignAsset(info, &assetName.AssetName); err != nil {
		return err
	}

	resv.SplicingValue = info.Value()
	resv.SplicingInputs = []*TxOutput{info}
	resv.Amt = amt.Clone()
	resv.SplicingAmt = amt.Clone()
	if ascendData != nil {
		if err := p.markRecoverAscended(resv, ascendData, utxo); err != nil {
			return err
		}
	}
	if err := p.expansionInputCustody(channel, &assetName.AssetName, utxo); err != nil {
		return err
	}
	if candidate != nil {
		resv.AssetFunding, resv.AssetEntropy = candidate.AssetFunding, candidate.AssetEntropy
		resv.AnchorAssetProof = anchorProof
	}
	resv.admittedExpansion = &stpAdmittedExpansion{channel: channel, height: channel.CommitHeight, point: utxo, asset: *assetName, input: info.Clone(),
		funding: cloneSTPAssetProofs(resv.AssetFunding), entropy: resv.AssetEntropy, anchor: bytes.Clone(resv.AnchorAssetProof)}
	return nil
}

// AdoptChannelExpansion applies only an already authenticated, exact expansion
// input. Preparation never placed its proofs or ownership into live funding.
func (p *Manager) AdoptChannelExpansion(resv *SplicingReservation) error {
	if resv == nil || resv.Channel == nil || resv.AssetName == nil || resv.NeedSendSplicingTx ||
		len(resv.SplicingInputs) != 1 || resv.SplicingInputs[0] == nil {
		return fmt.Errorf("missing exact admitted channel expansion")
	}
	channel, asset := resv.Channel, resv.AssetName
	admitted := resv.admittedExpansion
	if admitted == nil || admitted.channel != channel || admitted.height != channel.CommitHeight ||
		admitted.asset != *asset || admitted.point != resv.SplicingInputs[0].OutPointStr ||
		!equalSTPAssetProofs(admitted.funding, resv.AssetFunding) || admitted.entropy != resv.AssetEntropy ||
		!bytes.Equal(admitted.anchor, resv.AnchorAssetProof) {
		return fmt.Errorf("channel expansion changed after source authentication")
	}
	if err := p.expansionInputCustody(channel, &asset.AssetName, admitted.point); err != nil {
		return err
	}
	if err := p.markAcceptedExpansionStarted(channel, asset, admitted.point, admitted.entropy); err != nil {
		return err
	}
	if err := channel.AddFundingOutput(admitted.input, asset); err != nil {
		return err
	}
	if _, private := stpAssetProtocols.byName[asset.Protocol].(STPAssetExpansionFunding); private {
		channel.AssetFunding = cloneSTPAssetProofs(admitted.funding)
		channel.AssetEntropy = admitted.entropy
	}
	p.captureRGBExpand(resv)
	resv.SplicingOutput = admitted.input
	resv.admittedExpansion = nil
	return nil
}

func (p *Manager) AllowExpandSatsNet(payment *PaymentReservation, utxos []string) error {
	channel := payment.Channel
	utxos = channel.NotInControl_SatsNet(utxos)
	if len(utxos) == 0 {
		return fmt.Errorf("no new utxo")
	}

	var amt *indexer.Decimal
	result := make([]*TxOutput_SatsNet, 0, len(utxos))
	for _, utxo := range utxos {
		info, err := p.GetIndexerRPCClient_SatsNet().GetTxOutput(utxo)
		if err != nil {
			return err
		}
		v := info.GetAsset(&payment.AssetName.AssetName)
		if v.Sign() == 0 {
			return fmt.Errorf("utxo %s has not specific asset", utxo)
		}
		if !bytes.Equal(channel.ChanPoint.OutValue.PkScript, info.OutValue.PkScript) {
			return fmt.Errorf("utxo %s is not in channel address", utxo)
		}
		result = append(result, OutputToSatsNet(info))
		amt = indexer.DecimalAdd(amt, v)
	}

	if err := channel.HasEnoughCapacityForLock(payment.AssetName, amt, true, payment.Channel.IsInitiator == payment.IsInitiator); err != nil {
		return err
	}
	payment.Amt = amt
	payment.Utxos = result
	return nil
}

func isPeerChannelPendingError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "can't find channel") || strings.Contains(msg, "is not ready")
}

type expandReads struct {
	inputs   map[swire.AssetName][]string
	evidence map[string]stpPrepareExpansionEvidence
}

func (p *Manager) loadExpansionOutputs(address string, controlled map[string]bool,
	authorized ...func(string) bool) (map[string]*TxOutput, error) {
	if p.l1IndexerClient == nil {
		return nil, fmt.Errorf("Bitcoin indexer is unavailable")
	}
	rpc := p.l1IndexerClient
	points, err := rpc.GetUtxosWithAddress(address)
	if err != nil {
		return nil, err
	}
	if p.utxoLockerL1 != nil {
		if err := p.utxoLockerL1.Reload(address); err != nil {
			return nil, err
		}
	}
	unmanaged := make([]string, 0, len(points))
	for point := range points {
		if controlled[point] {
			continue
		}
		if p.utxoLockerL1 == nil || !p.utxoLockerL1.IsLocked(point) ||
			len(authorized) != 0 && authorized[0](point) {
			unmanaged = append(unmanaged, point)
		}
	}
	sort.Strings(unmanaged)
	return rpc.getIndexedTxOutputs(unmanaged)
}

func (p *Manager) unmanagedChannelExpansionInputs(channel *Channel, assetName *swire.AssetName) ([]string, error) {
	return p.expansionInputs(channel, assetName, &expandReads{})
}

func (p *Manager) expansionInputs(channel *Channel, assetName *swire.AssetName, reads *expandReads) ([]string, error) {
	if reads.inputs == nil {
		if err := p.planExpansion(channel, reads, assetName); err != nil {
			return nil, err
		}
	}
	local, err := p.expansionAssetName(assetName)
	if err != nil {
		return nil, err
	}
	points := append([]string(nil), reads.inputs[*local]...)
	if *local != *assetName {
		points = append(points, reads.inputs[*assetName]...)
		points = normalizedReservationUtxos(points)
	}
	return points, nil
}

// Planning already loaded the Locker. Inspect its exact claim before reading
// protocol material, so unrelated locks incur no per-point journal lookup.
func (p *Manager) lookupStagedExpansionInput(custody *Channel, requested *indexer.AssetName, point string) (*stpAcceptedFunding, error) {
	locker := p.utxoLockerL1
	if locker == nil {
		return nil, nil
	}
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	if locker.loadErr != nil {
		return nil, locker.loadErr
	}
	protocol := locker.acceptedCarrierProofProtocol(point)
	if protocol == "" || (requested != nil && requested.Protocol != protocol) {
		return nil, nil
	}
	accepted, err := p.acceptedFunding(point)
	if err != nil {
		return nil, err
	}
	if accepted == nil || accepted.Asset.Protocol != protocol {
		return nil, fmt.Errorf("missing authenticated channel funding for registered input %s", point)
	}
	if !accepted.matches(custody, requested) {
		return nil, nil
	}
	if err := expansionCustodyLocked(locker, point, protocol, accepted); err != nil {
		return nil, err
	}
	return accepted, nil
}

func (p *Manager) loadChannelExpansionOutputs(address string, controlled map[string]bool, custody *Channel, requested *indexer.AssetName) (map[string]*TxOutput, map[string]*stpAcceptedFunding, error) {
	staged := make(map[string]*stpAcceptedFunding)
	var custodyErr error
	outputs, err := p.loadExpansionOutputs(address, controlled, func(point string) bool {
		if requested != nil {
			if _, private := stpAssetProtocols.byName[requested.Protocol].(stpExternalChannelFundingAdapter); !private {
				return false
			}
		}
		accepted, err := p.lookupStagedExpansionInput(custody, requested, point)
		if err != nil {
			if !errors.Is(err, ErrUtxoReserved) {
				custodyErr = err
			}
			return false
		}
		if accepted == nil {
			return false
		}
		staged[point] = accepted
		return true
	})
	if custodyErr != nil {
		return nil, nil, custodyErr
	}
	if err != nil {
		return nil, nil, err
	}
	return outputs, staged, nil
}

func (p *Manager) planExpansion(channel *Channel, reads *expandReads, requested *indexer.AssetName) error {
	channel.Mutex.RLock()
	address, controlled := channel.Address, channel.UtxosInControl()
	proofInventories, err := p.captureExpansionInventories(channel, requested)
	custody := snapshotExternalFundingCustody(channel)
	channel.Mutex.RUnlock()
	if err != nil {
		return err
	}

	outputs, staged, err := p.loadChannelExpansionOutputs(address, controlled, custody, requested)
	if err != nil {
		return err
	}
	authenticated, err := expansionInventoryAssets(proofInventories)
	if err != nil {
		return err
	}
	reads.inputs = make(map[swire.AssetName][]string)
	for point, output := range outputs {
		if admitted := staged[point]; admitted != nil {
			reads.inputs[admitted.Asset] = append(reads.inputs[admitted.Asset], point)
			continue // it is not a publicly indexed plain carrier
		}
		if allocations := authenticated[point]; len(allocations) != 0 {
			for _, allocation := range allocations {
				reads.inputs[allocation.Name] = append(reads.inputs[allocation.Name], point)
			}
		} else if len(output.Assets) == 0 && output.GetPlainSat() > 0 {
			name := indexer.ASSET_PLAIN_SAT
			reads.inputs[name] = append(reads.inputs[name], point)
		}
		for _, asset := range output.Assets {
			name := asset.Name
			// Private allocations come from authenticated inventory only.
			_, private := stpAssetProtocols.byName[name.Protocol].(stpExpansionInventoryAdapter)
			if private || requested != nil && name.Protocol != requested.Protocol ||
				name.Protocol == indexer.PROTOCOL_NAME_ORDX && name.Type == indexer.ASSET_TYPE_NFT ||
				asset.Amount.Sign() <= 0 ||
				output.Invalids[name] && !STPPolicyFor(&AssetName{AssetName: name}).AccountBased {
				continue
			}
			reads.inputs[name] = append(reads.inputs[name], point)
		}
	}
	for _, points := range reads.inputs {
		sort.Strings(points)
	}
	return nil
}

var errNoExpansionInput = errors.New("no new utxo")
var errExpansionState = errors.New("channel is no longer ready; expansion stopped")
var errExpansionBroadcast = errors.New("expansion stopped before confirming broadcast")

func (p *Manager) getAllUnmanagedUtxos(channel *Channel, assetName *swire.AssetName, reads *expandReads) ([]string, error) {
	utxos, err := p.expansionInputs(channel, assetName, reads)
	if err != nil {
		return nil, err
	}
	if len(utxos) == 0 {
		return nil, errNoExpansionInput
	}
	return utxos, nil
}

func (p *Manager) getAllUnmanagedUtxosSatsNet(channel *Channel, assetName *swire.AssetName) ([]string, error) {
	channel.Mutex.RLock()
	address := channel.Address
	controlled := channel.UtxosInControl_SatsNet()
	channel.Mutex.RUnlock()
	rpc := p.GetIndexerRPCClient_SatsNet()
	utxomap, err := rpc.GetUtxosWithAddress(address)
	if err != nil {
		Log.Errorf("GetUtxosWithAddress %s failed. %v", address, err)
		return nil, err
	}
	utxos := make([]string, 0, len(utxomap))
	for k := range utxomap {
		if controlled[k] {
			continue
		}
		output, err := rpc.GetTxOutput(k)
		if err != nil {
			return nil, err
		}
		if output == nil {
			return nil, fmt.Errorf("missing L2 expansion output %s", k)
		}
		amount := output.GetAsset(assetName)
		if amount == nil || amount.Sign() <= 0 {
			continue
		}
		utxos = append(utxos, k)
	}
	sort.Strings(utxos)
	if len(utxos) == 0 {
		return nil, fmt.Errorf("no new utxo")
	}
	return utxos, nil
}

// channel mutex must already be held by caller.
func (p *Manager) getUtxosWithChannelAddress(channel *Channel, value int64, num int) ([]string, error) {
	address := channel.Address
	utxos := p.GetIndexerClient().GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)

	utxosInControl := channel.UtxosInControl()
	if err := p.GetUtxoLocker().Reload(address); err != nil {
		return nil, err
	}

	result := make([]string, 0, num)
	for _, u := range utxos {
		utxo := u.OutPoint
		if u.Value != value || utxosInControl[utxo] {
			continue
		}
		if p.GetUtxoLocker().IsLocked(utxo) {
			continue
		}
		result = append(result, utxo)
		if len(result) == num {
			break
		}
	}

	if len(result) != num {
		return nil, fmt.Errorf("can't find %d utxos with value %d in channel address", num, value)
	}
	return result, nil
}

// ExpandAssetInChannel owns its lock. Each accepted expansion advances the
// commitment, so the next source must collect new request-bound evidence.
func (p *Manager) ExpandAssetInChannel(channel *Channel, assetName *swire.AssetName) ([]string, *Decimal, error) {
	if channel == nil {
		return nil, nil, fmt.Errorf("missing expansion channel")
	}
	channel.Mutex.RLock()
	w := channel.LocalWallet()
	if w != nil {
		w = w.Clone()
	}
	channel.Mutex.RUnlock()
	return p.expandAssetInChannelForWallet(channel, assetName, w, &expandReads{})
}

func (p *Manager) expandAssetInChannelForWallet(channel *Channel, assetName *swire.AssetName, w common.Wallet,
	reads *expandReads) ([]string, *Decimal, error) {
	if channel == nil || w == nil {
		return nil, nil, fmt.Errorf("missing expansion channel or captured wallet")
	}
	if err := ValidateSTPAsset(assetName, STPOpExpand); err != nil {
		return nil, nil, err
	}
	release, err := p.beginChannelAssetWrite(assetName.String())
	if err != nil {
		return nil, nil, err
	}
	defer release()
	if err := p.checkSTPFundingAdmission(assetName); err != nil {
		return nil, nil, err
	}
	tickerInfo := p.fundingTicker(assetName)
	if tickerInfo == nil {
		return nil, nil, fmt.Errorf("can't get ticker %s info", assetName.String())
	}
	utxos, err := p.getAllUnmanagedUtxos(channel, assetName, reads)
	if err != nil {
		return nil, nil, err
	}
	var value *Decimal
	var itemErrors []error
	anchorIDs := make([]string, 0)
	for _, output := range utxos {
		channel.Mutex.RLock()
		ready := p.GetChannel(channel.ChannelId) == channel && channel.Status == CS_READY && !channel.IsBusy()
		managed := len(channel.InControl([]string{output})) != 0
		channel.Mutex.RUnlock()
		if !ready {
			itemErrors = append(itemErrors, errExpansionState)
			break
		}
		if managed {
			continue
		}
		request, err := json.Marshal(struct{ Channel, Asset, Input string }{channel.ChannelId, assetName.String(), output})
		if err != nil {
			itemErrors = append(itemErrors, err)
			continue
		}
		observation, err := p.ObserveChannelExpansion(channel, assetName, output)
		if err != nil {
			itemErrors = append(itemErrors, fmt.Errorf("read expansion input %s: %w", output, err))
			continue
		}
		evidence, err := p.prepareExpandEvidence(channel, assetName, output, request, reads, observation.CanExpandFresh())
		if err != nil {
			itemErrors = append(itemErrors, fmt.Errorf("input %s: %w", output, err))
			continue
		}
		channel.Mutex.Lock()
		err = evidence.ValidateForChannel(channel, request)
		if err == nil && (channel.Status != CS_READY || channel.IsBusy()) {
			err = errExpansionState
		}
		if err == nil && (p.GetChannel(channel.ChannelId) != channel || channel.LocalWallet() == nil ||
			channel.LocalWallet().GetWalletId() != w.GetWalletId() || !channel.LocalWallet().GetPaymentPubKey().IsEqual(w.GetPaymentPubKey())) {
			err = fmt.Errorf("channel signer does not match captured recovery account")
		}
		var txid string
		var amt *Decimal
		var id int64
		if err == nil && len(channel.InControl([]string{output})) == 0 {
			txid, amt, id, err = p.funderInitExpandWithPolicy(
				channel, assetName, output, "", nil, evidence, nil, tickerInfo, true, observation)
		}
		ready = p.GetChannel(channel.ChannelId) == channel && channel.Status == CS_READY
		channel.Mutex.Unlock()
		if err != nil {
			itemErrors = append(itemErrors, fmt.Errorf("input %s: %w", output, err))
			if errors.Is(err, errExpansionState) || errors.Is(err, errExpansionBroadcast) {
				break
			}
			if !ready {
				itemErrors = append(itemErrors, errExpansionState)
				break
			}
			continue
		}
		if txid == "" {
			continue
		}
		value = value.Add(amt)
		anchorIDs = append(anchorIDs, txid)
		for {
			time.Sleep(100 * time.Millisecond)
			resv, ok := p.GetSplicingReservation(id)
			if !ok || resv.Status == RS_CLOSED || resv.Status == RS_SPLICINGIN_ANCHOR_CONFIRMED {
				break
			}
		}
	}
	return anchorIDs, value, errors.Join(itemErrors...)
}

// FunderInitExpandingProcess is the lock-held indexer-backed wrapper. Proof-backed callers
// must pass evidence captured outside the business lock.
func (p *Manager) FunderInitExpandingProcess(channel *Channel, assetName *swire.AssetName, utxo string,
	reason string, memo []byte) (string, *Decimal, int64, error) {
	return p.funderInitExpandWithEvidence(channel, assetName, utxo, reason, memo, nil, nil)
}

func (p *Manager) funderInitExpandWithEvidence(channel *Channel, assetName *swire.AssetName, utxo string,
	reason string, memo []byte, evidence *ChannelReservationEvidence, tickerInfo *indexer.TickerInfo,
	observation ...*ChannelExpansionObservation) (string, *Decimal, int64, error) {
	return p.funderInitExpandWithPolicy(channel, assetName, utxo, reason, memo, evidence, nil, tickerInfo, false, observation...)
}

// A non-nil policy is private to closed-channel restoration. Explicit expansion
// keeps its former funding, locking, RPC order and cleanup behavior.
func (p *Manager) funderInitExpandWithPolicy(channel *Channel, assetName *swire.AssetName, utxo string,
	reason string, memo []byte, evidence *ChannelReservationEvidence, policy *closedChannelAssetRestorePolicy,
	tickerInfo *indexer.TickerInfo, batch bool, observations ...*ChannelExpansionObservation) (string, *Decimal, int64, error) {
	if err := ValidateSTPAssetForChannel(channel, assetName, STPOpExpand); err != nil {
		return "", nil, 0, err
	}
	if err := p.rejectClosedChannelAssetRestoreOverlap(channel, assetName.String(), utxo, policy); err != nil {
		return "", nil, 0, err
	}

	oldChannel, err := p.loadChannel(channel.ChannelId)
	if err != nil {
		return "", nil, 0, err
	}
	if tickerInfo == nil && stpFundingAdmission(assetName) == nil {
		tickerInfo = p.fundingTicker(assetName)
	}
	if tickerInfo == nil {
		return "", nil, 0, fmt.Errorf("can't get ticker %s info", assetName.String())
	}
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		return "", nil, 0, err
	}

	resv := SplicingReservation{}
	resv.ChannelEvidence = evidence
	resv.InitRuntime()
	resv.Status = RS_INIT
	resv.IsInitiator = reason != SPLICING_REASON_REMOTE
	resv.SetLocalWallet(channel.LocalWallet().Clone())
	resv.WalletId = resv.LocalWallet().GetWalletId()
	resv.ChannelId = channel.ChannelId
	resv.OldChanPoint = channel.ChanPoint.OutPointStr
	resv.OldChannel = oldChannel
	resv.Channel = channel
	resv.AssetName = GetAssetName(tickerInfo)
	resv.TickerInfo = tickerInfo
	resv.NeedSendSplicingTx = false
	resv.FeeRate = p.GetFeeRate()
	resv.RevealPrivKey = priv.Serialize()
	resv.Memo = memo
	protocol, err := STPAssetProtocolFor(assetName, STPOpExpand)
	if err != nil {
		return "", nil, 0, err
	}
	view, viewErr := reservationAssetEvidenceView(&resv.RevocationInfo)
	if viewErr != nil {
		return "", nil, 0, viewErr
	}
	var observation *ChannelExpansionObservation
	if len(observations) != 0 {
		observation = observations[0]
	}
	if err := p.expansionInputCustody(channel, assetName, utxo); err != nil {
		return "", nil, 0, err
	}
	if observation == nil {
		observation, err = p.observeChannelExpansion(utxo)
		if err != nil {
			return "", nil, 0, err
		}
	}
	if observation.point != utxo || observation.output == nil {
		return "", nil, 0, fmt.Errorf("expansion observation changed selected outpoint")
	}
	if _, supportsFunding := protocol.(STPAssetFundingProtocol); supportsFunding {
		input := observation.output.Clone()
		// A client-validated carrier needs its previously supplied consignment.
		// Preparing it does not insert a P2WSH balance into the ordinary wallet.
		candidate, _, err := p.stpFundingValidationContext(channel, nil, view)
		if err != nil {
			return "", nil, 0, err
		}
		resv.AssetFunding, err = p.prepareSTPChannelFundsWithView(candidate, resv.AssetName, []*TxOutput{input}, view)
		if err != nil {
			return "", nil, 0, err
		}
		resv.AssetEntropy = candidate.AssetEntropy
	}

	if err := p.AllowObservedChannelExpansion(&resv, utxo, observation); err != nil {
		Log.Errorf("AllowExpand failed. %v", err)
		return "", nil, 0, err
	}
	if policy != nil {
		if err := policy.validateSource(p, &resv, utxo); err != nil {
			return "", nil, 0, err
		}
	}
	// This handoff's existing bc- snapshot is the sole exact old signed
	// obligation. The fresh pre-expansion channel must not overwrite it.
	if view == nil || !view.retainsClosedFunding() {
		if err := p.SaveBackupChannelToDB(&resv.OldChannel.ChannelInDB); err != nil {
			Log.Errorf("SaveBackupChannelToDB failed. %v", err)
			return "", nil, 0, err
		}
	}

	var stubUtxos []string
	if c, v := resv.Channel.NeedStubUtxo(resv.AssetName); c > 0 {
		stubUtxos, err = p.getUtxosWithChannelAddress(resv.Channel, v, c)
		if err != nil {
			if policy != nil {
				return "", nil, 0, fmt.Errorf("%w: channel READY; asset restoration paused; existing channel stubs are insufficient; additional stub funding requires approval: %v", errClosedChannelFundingApprovalRequired, err)
			}
			txid, _, err := p.BatchSendPlainSats(resv.Channel.Address, v, c, resv.FeeRate, nil)
			if err != nil {
				return "", nil, 0, err
			}
			for i := range c {
				stubUtxos = append(stubUtxos, fmt.Sprintf("%s:%d", txid, i))
			}
		}
		stubs := make([]*TxOutput, 0, c)
		for _, outpoint := range stubUtxos {
			info, err := p.GetIndexerClient().GetTxOutput(outpoint)
			if err != nil {
				if policy != nil {
					return "", nil, 0, fmt.Errorf("cannot revalidate existing channel stub %s: %w", outpoint, err)
				}
				info = indexer.NewTxOutput(v)
				info.OutPointStr = outpoint
				info.OutValue.PkScript = resv.Channel.GetChannelPkScript()
			}
			stubs = append(stubs, info)
		}
		resv.Fees = stubs
	}
	if policy != nil {
		if err := policy.validateExistingStubs(p, &resv); err != nil {
			return "", nil, 0, err
		}
	}

	fundingWire, err := encodeSTPSpliceFunding(resv.AssetName, resv.AssetFunding, resv.AssetEntropy)
	if err != nil {
		return "", nil, 0, err
	}
	resv.InReq = &wwire.SplicingInRequest{
		AssetFunding:       fundingWire,
		MsgHeader:          wwire.NewMsgHeader(),
		ChannelId:          channel.ChannelId,
		CommitHeight:       channel.CommitHeight,
		AssetName:          resv.AssetName.String(),
		Amt:                resv.Amt.String(),
		Utxos:              []string{utxo},
		Fees:               stubUtxos,
		FeeRate:            resv.FeeRate,
		RevealKey:          resv.RevealPrivKey,
		NeedSendSplicingTx: resv.NeedSendSplicingTx,
		Reason:             reason,
		Memo:               memo,
	}
	msg, err := json.Marshal(resv.InReq)
	if err != nil {
		return "", nil, 0, err
	}
	resv.ReqSig, err = resv.LocalWallet().SignMessage(msg)
	if err != nil {
		return "", nil, 0, err
	}

	logID := ""
	if !resv.IsInitiator {
		logID = p.beginOperationLogBestEffort(remoteExpandOperationLogCreate(&resv, utxo))
	}

	for {
		channelID := resv.Channel.ChannelId
		if policy != nil {
			if err = policy.beforeRequest(p, &resv); err != nil {
				break
			}
		}
		if channel.PeerRPC == nil {
			err = fmt.Errorf("peer rpc is not initialized")
			break
		}
		if err = p.markAcceptedExpansionStarted(channel, resv.AssetName, utxo, resv.AssetEntropy); err != nil {
			break
		}
		err = channel.PeerRPC.SendSplicingInReq(&resv)
		if err != nil {
			Log.Errorf("SendSplicingInReq failed. %v", err)
			break
		}
		if policy != nil {
			if err = policy.accepted(p, &resv); err != nil {
				break
			}
		}
		channel.ResvId = resv.Id
		p.bindOperationLogReservationBestEffort(logID, RESV_TYPE_SPLICING, resv.Id)
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{
			Status:  OperationLogRunning,
			Message: peerAcceptedSplicingMessage(&resv, "channel expansion"),
			Details: map[string]string{"reservation_id": fmt.Sprintf("%d", resv.Id)},
		})

		err = p.FunderProcessAcceptSplicingIn(&resv)
		if err != nil {
			Log.Errorf("funderProcessAcceptSplicingIn failed. %v", err)
			break
		}

		if policy != nil && policy.ctx.Err() != nil {
			err = policy.ctx.Err()
			break
		}
		err = channel.PeerRPC.SendSplicingInCommitSigReq(&resv)
		if err != nil {
			Log.Errorf("SendSplicingInCommitSigReq failed. %v", err)
			break
		}

		if policy != nil && policy.ctx.Err() != nil {
			err = policy.ctx.Err()
			break
		}
		err = p.ReceiveRevocation(&resv.RevocationInfo, resv.RemoteRev)
		if err != nil {
			Log.Errorf("ReceiveRevocation %s failed. %v", channelID, err)
			break
		}

		if policy == nil {
			err = p.ReceiveNewCommitment(&resv.RevocationInfo, &resv.LocalCommitInfo.CommitSigInfo, nil)
		} else {
			err = p.receiveNewCommitmentForWallet(&resv.RevocationInfo, &resv.LocalCommitInfo.CommitSigInfo, nil, policy.wallet)
		}
		if err != nil {
			Log.Errorf("ReceiveNewCommitment %s failed. %v", channelID, err)
			break
		}

		if policy == nil {
			resv.LocalRev, err = p.RevokeCurrentCommitment(&resv.RevocationInfo)
		} else {
			resv.LocalRev, err = p.revokeCurrentCommitmentForWallet(&resv.RevocationInfo, policy.wallet)
		}
		if err != nil {
			Log.Errorf("RevokeCurrentCommitment %s failed. %v", channelID, err)
			break
		}

		if policy != nil && policy.ctx.Err() != nil {
			err = policy.ctx.Err()
			break
		}
		err = channel.PeerRPC.SendSplicingInRevokeAndAckReq(&resv)
		if err != nil {
			if !isBroadcastResultUnknown(err) {
				Log.Errorf("SendSplicingInRevokeAndAckReq %s failed. %v", channelID, err)
			} else {
				Log.Warnf("SendSplicingInRevokeAndAckReq %s result is unknown. Abort local expand state advance and wait for peer sync. %v", channelID, err)
			}
			break
		}

		resv.Status = RS_SPLICINGIN_STARTED
		resv.Channel.CommitHeight += 1
		resv.Channel.UpdateTime = resv.Id
		if err = SaveReservation(p.db, &resv.SplicingDataInDB); err != nil {
			Log.Errorf("SaveReservation failed. %v", err)
			break
		}
		if err = p.SaveSpliceInSnapshot(&resv); err != nil {
			Log.Errorf("save expansion snapshot failed. %v", err)
			break
		}
		if !batch || resv.RecoverAscended {
			p.addResv(&resv)
			_ = p.HandleSplicingInStarted(&resv)
			break
		}
		// The new commitment is already durable on both peers. Keep the
		// reservation for monitoring even if the broadcast result is unknown.
		broadcastErr := p.HandleSplicingInStarted(&resv)
		p.addResv(&resv)
		if broadcastErr != nil {
			channel.ResvId = 0
			return "", nil, resv.Id, fmt.Errorf("%w for %s: %v", errExpansionBroadcast, resv.AnchorTxId(), broadcastErr)
		}
		break
	}

	// A private error can still own an accepted durable child. Preserve that
	// busy marker; explicit callers retain their original unconditional cleanup.
	if policy == nil || err == nil {
		channel.ResvId = 0
	}
	anchorTxID := ""
	if err == nil {
		anchorTxID = resv.AnchorTxId()
		Log.Infof("expand anchor TxId: %s", anchorTxID)
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{
			Status:  OperationLogRunning,
			Message: "Channel expansion submitted; waiting for confirmation",
			TxID:    anchorTxID,
			Details: map[string]string{"txid": anchorTxID},
		})
	} else if policy != nil {
		// An automatic caller cannot erase a possibly accepted peer obligation
		// or roll a revoked commitment back. The durable owner retains the exact
		// request/child for reconciliation, including an unknown RPC result.
		return "", resv.Amt.Clone(), resv.Id, err
	} else {
		p.updateOperationLogBestEffort(logID, OperationLogUpdate{
			Status: OperationLogFailed, Message: err.Error(), Details: map[string]string{"error": err.Error()},
		})
		_ = p.saveChannelToDB(resv.OldChannel)
		p.enableChannel(resv.OldChannel)
		p.DelResvWithId(resv.Id)
		if resv.Id != 0 && channel.PeerRPC != nil {
			_ = channel.PeerRPC.SendActionResultNfty(resv.LocalWallet(), resv.Id, RESV_TYPE_SPLICING, -1, err.Error())
		}
	}
	return anchorTxID, resv.Amt.Clone(), resv.Id, err
}

// ExpandAssetInChannelSatsNet, like the public SDK entry, owns its lock.
func (p *Manager) ExpandAssetInChannelSatsNet(channel *Channel, assetName *swire.AssetName) (*Decimal, error) {
	if err := ValidateSTPAsset(assetName, STPOpExpand); err != nil {
		return nil, err
	}
	utxos, err := p.getAllUnmanagedUtxosSatsNet(channel, assetName)
	if err != nil {
		Log.Errorf("getAllUnmanagedUtxosSatsNet failed. %v", err)
		return nil, err
	}
	return p.expandChannelSatsNet(channel.ChannelId, assetName.String(), utxos)
}

// The low-level wrapper is lock-held and indexer-backed only. Proof-backed callers must
// prepare outside that lock and pass the reservation-local evidence explicitly.
func (p *Manager) FunderInitExpandingProcessSatsNet(channel *Channel, assetName *swire.AssetName, utxos []string) (*Decimal, error) {
	return p.funderInitExpandL2WithEvidence(channel, assetName, utxos, nil, nil)
}

func (p *Manager) funderInitExpandL2WithEvidence(channel *Channel, assetName *swire.AssetName, utxos []string, evidence *ChannelReservationEvidence, tickerInfo *indexer.TickerInfo) (*Decimal, error) {
	if _, err := reservationAssetEvidenceView(&RevocationInfo{Channel: channel, ChannelEvidence: evidence}); err != nil {
		return nil, err
	}
	if err := ValidateSTPAsset(assetName, STPOpExpand); err != nil {
		return nil, err
	}

	oldChannel, err := p.loadChannel(channel.ChannelId)
	if err != nil {
		return nil, err
	}
	if tickerInfo == nil && stpFundingAdmission(assetName) == nil {
		tickerInfo = p.getTickerInfo(assetName)
	}
	if tickerInfo == nil {
		return nil, fmt.Errorf("can't get ticker %s info", assetName)
	}

	var revealPrivKey []byte
	if channel.NeedsSTPRevealKey() {
		priv, err := btcec.NewPrivateKey()
		if err != nil {
			return nil, err
		}
		revealPrivKey = priv.Serialize()
	}

	resv := &PaymentReservation{
		PaymentDataInDB: PaymentDataInDB{
			ReservationBase: NewReservationBase(0, true, RS_INIT, channel.LocalWallet()),
			ChannelId:       channel.ChannelId,
			IsUnlock:        false,
			NeedSendLockTx:  false,
			AssetName:       GetAssetName(tickerInfo),
		},
		RevocationInfo: RevocationInfo{
			ChannelEvidence: evidence,
			OldChannel:      oldChannel,
			Channel:         channel,
			FeeRate:         p.GetFeeRate(),
			RevealPrivKey:   revealPrivKey,
		},
	}

	if err := p.AllowExpandSatsNet(resv, utxos); err != nil {
		return nil, fmt.Errorf("not allow lock, %v", err)
	}
	_ = p.SaveBackupChannelToDB(&resv.OldChannel.ChannelInDB)
	channelID := resv.ChannelId

	for {
		err = CreatePaymentTx(resv)
		if err != nil {
			Log.Errorf("UpdateUtxoL2 failed. %v", err)
			break
		}
		err = UpdateCommitWithPaymentResv(resv)
		if err != nil {
			Log.Errorf("UpdateCommitValue failed. %v", err)
			break
		}
		resv.LocalRevKey, err = p.GetCurrRevocationKey(channel)
		if err != nil {
			break
		}
		resv.LocalNextRevKey, err = p.GetNextRevocationKey(channel)
		if err != nil {
			break
		}

		resv.LockReq = &wwire.LockRequest{
			MsgHeader:      wwire.NewMsgHeader(),
			ChannelId:      channelID,
			CommitHeight:   channel.CommitHeight,
			AssetName:      resv.AssetName.String(),
			Amt:            resv.Amt.String(),
			FeeRate:        resv.FeeRate,
			LockUtxos:      utxos,
			FeeUtxos:       nil,
			RevealKey:      resv.RevealPrivKey,
			RevKey:         resv.LocalRevKey,
			NextRevKey:     resv.LocalNextRevKey,
			NeedSendLockTx: resv.NeedSendLockTx,
			Memo:           resv.Memo,
		}
		msg, err := json.Marshal(resv.LockReq)
		if err != nil {
			break
		}
		resv.ReqSig, err = resv.LocalWallet().SignMessage(msg)
		if err != nil {
			break
		}

		if channel.PeerRPC == nil {
			err = fmt.Errorf("peer rpc is not initialized")
			break
		}
		err = channel.PeerRPC.SendLockReq(resv)
		if err != nil {
			Log.Errorf("SendLockReq %s failed. %v", channelID, err)
			break
		}
		channel.ResvId = resv.Id

		err = p.ReceiveNewCommitment(&resv.RevocationInfo, &resv.LocalCommitInfo.CommitSigInfo, nil)
		if err != nil {
			Log.Errorf("ReceiveNewCommitment %s failed. %v", channelID, err)
			break
		}
		err = p.SignNextCommitment(&resv.RevocationInfo)
		if err != nil {
			Log.Errorf("SignNextCommitment %s failed. %v", channelID, err)
			break
		}

		err = channel.PeerRPC.SendLockCommitSigAndRevokeReq(resv)
		if err != nil {
			Log.Errorf("SendLockCommitSigAndRevokeReq %s failed. %v", channelID, err)
			break
		}

		err = p.ReceiveRevocation(&resv.RevocationInfo, resv.RemoteRev)
		if err != nil {
			Log.Errorf("ReceiveRevocation %s failed. %v", channelID, err)
			break
		}

		err = p.TestAcceptance_SatsNet([]*swire.MsgTx{resv.Channel.LocalCommitment.DeAnchorTx})
		if err != nil {
			Log.Errorf("TestAcceptance_SatsNet failed. %v", err)
			break
		}

		err = channel.PeerRPC.SendLockAckReq(resv)
		if err != nil {
			if !isBroadcastResultUnknown(err) {
				Log.Errorf("SendRevokeAndAckReq %s failed. %v", channelID, err)
			} else {
				Log.Warnf("SendRevokeAndAckReq %s result is unknown. Abort local lock-with-expand state advance and wait for peer sync. %v", channelID, err)
			}
			break
		}

		channel.CommitHeight += 1
		channel.UpdateTime = resv.Id
		_ = p.saveChannelToDB(channel)
		_ = p.HandlePaymentFinished(resv)
		break
	}

	channel.ResvId = 0
	if err != nil {
		p.enableChannel(resv.OldChannel)
		if resv.Id != 0 && channel.PeerRPC != nil {
			_ = channel.PeerRPC.SendActionResultNfty(resv.LocalWallet(), resv.Id, RESV_TYPE_PAYMENT, -1, err.Error())
		}
		return nil, err
	}
	return resv.Amt, nil
}
