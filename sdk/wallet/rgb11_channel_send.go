package wallet

import (
	"bytes"
	stdcontext "context"
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	swire "github.com/sat20-labs/satoshinet/wire"
)

type rgb11ChannelSendContext struct {
	data                    rgb11wallet.ChannelSendData
	payout                  *rgb11PayoutCheck
	wallet                  common.Wallet
	pkScript                []byte
	excluded                map[string]bool
	maxConfirmedInputHeight int
	excludeRecentBlock      bool
	preserveChannelValue    bool
}

// SendRGB11FromChannel uses the existing authenticated STP signing request.
// RGB11 public withdrawals additionally require the contract's exact paired
// descend and independently validated public-pool inventory.
func (p *Manager) SendRGB11FromChannel(local common.Wallet, dest []*SendAssetInfo,
	asset string, feeRate int64, channelID, reason string, moreData []byte, payFeeByLocal, excludeRecentBlock bool) (string, int64, error) {
	return p.sendRGB11FromChannelAtHeight(local, dest, asset, feeRate, channelID, reason, moreData, payFeeByLocal, excludeRecentBlock, 0)
}

func (p *Manager) sendRGB11FromChannelAtHeight(local common.Wallet, dest []*SendAssetInfo,
	asset string, feeRate int64, channelID, reason string, moreData []byte, payFeeByLocal, excludeRecentBlock bool, maxConfirmedInputHeight int) (string, int64, error) {
	if local == nil {
		local = p.wallet
	}
	name := ParseAssetString(asset)
	if name == nil || name.Protocol != rgb11wallet.Protocol {
		return "", 0, rgb11wallet.ErrInvalidRGB11Asset
	}
	localAsset, err := p.RGB11LocalAsset(name)
	if err != nil {
		return "", 0, err
	}
	if *localAsset != *name {
		localDest := make([]*SendAssetInfo, len(dest))
		for i, recipient := range dest {
			if recipient == nil || recipient.AssetName == nil || *recipient.AssetName != *name {
				return "", 0, ErrRGB11PublicIdentityMismatch
			}
			mapped := *recipient
			mapped.AssetName = localAsset
			localDest[i] = &mapped
		}
		dest = localDest
	}
	ctx, err := p.newRGB11ChannelSendContext(local, channelID, reason, moreData, payFeeByLocal)
	if err != nil {
		return "", 0, err
	}
	ctx.maxConfirmedInputHeight = maxConfirmedInputHeight
	ctx.excludeRecentBlock = excludeRecentBlock
	tx, fee, err := p.sendRGB11AssetsWithChannel(local, dest, localAsset, feeRate, nil, ctx)
	if tx == nil {
		return "", fee, err
	}
	return tx.TxID(), fee, err
}

func (p *rgb11Manager) rgb11ChannelInputWithinHeight(outpoint string) bool {
	if p.channelSend == nil {
		return true
	}
	if p.channelSend.excludeRecentBlock {
		output, err := p.Manager.l1IndexerClient.getIndexedTxOutput(outpoint)
		if err != nil || output == nil {
			return false
		}
		owner := p.accountManagementOwner()
		owner.mutex.RLock()
		recent := owner.IsRecentBlockUtxo(output.UtxoId)
		owner.mutex.RUnlock()
		if recent {
			return false
		}
	}
	if p.channelSend.maxConfirmedInputHeight <= 0 {
		return true
	}
	point, err := wire.NewOutPointFromString(outpoint)
	if err != nil {
		return false
	}
	status, err := p.evidence.GetTxStatus(point.Hash.String())
	return err == nil && status != nil && status.Confirmed && status.BlockHeight > 0 &&
		status.BlockHeight <= int64(p.channelSend.maxConfirmedInputHeight)
}

func (p *Manager) newRGB11ChannelSendContext(local common.Wallet, channelID, reason string,
	moreData []byte, payFeeByLocal bool) (*rgb11ChannelSendContext, error) {
	if local == nil || p.wallet == nil || local.GetAddress() != p.wallet.GetAddress() {
		return nil, ErrRGB11DirectRootRequired
	}
	var fields map[string]json.RawMessage
	if reason == "" || json.Unmarshal(moreData, &fields) != nil || fields == nil {
		return nil, fmt.Errorf("invalid RGB11 channel signing context")
	}
	var envelope wwire.RemoteSignMoreData_Contract
	if err := json.Unmarshal(moreData, &envelope); err != nil {
		return nil, err
	}
	material, err := rgbSignFromWire(&envelope)
	if err != nil {
		return nil, err
	}

	witness, peer, err := p.channelWitness(local, channelID)
	if err != nil {
		return nil, err
	}
	script, err := AddrToPkScript(channelID, GetChainParam())
	if err != nil {
		return nil, err
	}
	excluded := make(map[string]bool)
	if channel := p.GetChannel(channelID); channel != nil {
		channel.Mutex.RLock()
		excluded = channel.UtxosInControl()
		channel.Mutex.RUnlock()
	}
	if IsBootstrapChannelWitness(witness) && !payFeeByLocal {
		if err := p.excludeBTCLuckyL1Outputs(channelID, excluded); err != nil {
			return nil, err
		}
	}
	return &rgb11ChannelSendContext{wallet: local, pkScript: script, excluded: excluded, preserveChannelValue: material.PairedDescend,
		data: rgb11wallet.ChannelSendData{ChannelID: channelID, WitnessScript: witness,
			PeerPubKey: peer, Reason: reason, MoreData: append([]byte(nil), moreData...), PayFeeByLocal: payFeeByLocal}}, nil
}

// A channel is owned only when the current account's key and a configured
// peer derive exactly its P2WSH script. An arbitrary witness supplied with an
// imported consignment never establishes ownership.
func (p *rgb11Manager) ownsRGB11ChannelScript(script []byte) bool {
	if !txscript.IsPayToWitnessScriptHash(script) || p.scopeAccount().Wallet == nil {
		return false
	}
	if p.channelSend != nil && bytes.Equal(script, p.channelSend.pkScript) {
		return true
	}
	owner := p.accountManagementOwner()
	if owner == nil {
		return false
	}
	if channel, err := AddrFromPkScript(script); err == nil {
		if _, _, err := owner.channelOwnerWitness(p.scopeAccount().Wallet, channel); err == nil {
			return true
		}
	}
	localKey := p.scopeAccount().Wallet.GetPaymentPubKey().SerializeCompressed()
	if node := owner.GetServerNode(); node != nil && node.Pubkey != nil {
		_, expected, err := GetP2WSHscript(localKey, node.Pubkey.SerializeCompressed())
		if err == nil && bytes.Equal(expected, script) {
			return true
		}
	}
	for _, channel := range owner.GetAllChannels() {
		channel.Mutex.RLock()
		local, remote := channel.LocalWallet(), channel.GetRemotePubKey()
		matches := local != nil && remote != nil && bytes.Equal(local.GetPaymentPubKey().SerializeCompressed(), localKey)
		if matches {
			_, expected, err := GetP2WSHscript(localKey, remote.SerializeCompressed())
			matches = err == nil && bytes.Equal(expected, script)
		}
		channel.Mutex.RUnlock()
		if matches {
			return true
		}
	}
	return false
}

// signRGB11ChannelBatch is called inside the persisted broadcast-intent
// boundary. The peer may broadcast as part of its existing signing handler,
// therefore all recipient Core mailbox receipts must already be durable.
func (p *rgb11Manager) signRGB11ChannelBatch(batch []*rgb11wallet.PendingTransfer) error {
	baseline := cloneRGB11PendingBatch(batch)
	first := batch[0]
	data := first.ChannelSend
	if data == nil {
		return nil
	}
	if data.Signed {
		return nil // signed BTC and any paired descend are already durable
	}
	for _, item := range batch {
		if item == nil || !sameRGB11ChannelSend(data, item.ChannelSend) || !item.State.AddressMode ||
			!rgbDeliveryReady(item) || item.State.DeliveryRecordHash == "" {
			return ErrRGB11AddressDeliveryRequired
		}
	}
	owner := p.accountManagementOwner()
	if owner == nil {
		return ErrRGB11Inconsistent
	}
	context, err := owner.newRGB11ChannelSendContext(p.scopeAccount().Wallet, data.ChannelID, data.Reason, data.MoreData, data.PayFeeByLocal)
	if err != nil {
		return err
	}
	if !bytes.Equal(context.data.WitnessScript, data.WitnessScript) || !bytes.Equal(context.data.PeerPubKey, data.PeerPubKey) {
		return fmt.Errorf("RGB11 channel signing peer changed")
	}
	if p.payout != nil && !context.preserveChannelValue {
		return ErrRGB11Inconsistent
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(first.SignedPSBT), false)
	if err != nil {
		return err
	}
	if packet.UnsignedTx.TxID() != first.State.WitnessTxID || len(packet.Inputs) != len(packet.UnsignedTx.TxIn) {
		return ErrRGB11Inconsistent
	}
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	for i, input := range packet.UnsignedTx.TxIn {
		if packet.Inputs[i].WitnessUtxo == nil || context.excluded[input.PreviousOutPoint.String()] {
			return ErrRGB11Inconsistent
		}
		prevFetcher.AddPrevOut(input.PreviousOutPoint, packet.Inputs[i].WitnessUtxo)
	}
	tx := packet.UnsignedTx.Copy()
	var sigs [][]byte
	if err := p.withBoundRGB11Spend(first, func() error {
		var err error
		sigs, err = PartialSignTxWithWallet(context.wallet, tx, prevFetcher, data.WitnessScript, false, data.PeerPubKey)
		return err
	}); err != nil {
		return err
	}
	txHex, err := EncodeMsgTx(tx)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data.MoreData, &fields); err != nil {
		return err
	}
	signInfos := []*wwire.TxSignInfo{{Tx: txHex, L1Tx: true, LocalSigs: sigs}}
	proof := &RGB11SigningProof{Consignment: first.LocalConsignment}
	material := rgb11SigningDependency{Proof: proof}
	descend, descendPrev, err := p.rgb11ContractDescendPlan(first, batch, proof)
	if err != nil {
		return err
	}
	if descend != nil {
		ctx := stdcontext.Background()
		if p.payout != nil {
			ctx = stdcontext.WithValue(ctx, rgb11PayoutKey{}, p.payout)
		}
		receipts, err := owner.rgb11ContractSigningReceipts(ctx, context.wallet, data.ChannelID, tx, prevFetcher)
		if err != nil {
			return err
		}
		material.PairedDescend, material.Receipts = true, receipts
		sigs2, err := PartialSignTxWithWallet_SatsNet(context.wallet, descend, descendPrev, data.WitnessScript, data.PeerPubKey)
		if err != nil {
			return err
		}
		encoded, err := EncodeMsgTx_SatsNet(descend)
		if err != nil {
			return err
		}
		signInfos = append(signInfos, &wwire.TxSignInfo{Tx: encoded, LocalSigs: sigs2, Reason: "descend"})
	}
	fields["tx1"], err = json.Marshal(signInfos)
	if err != nil {
		return err
	}
	fields["witness"], err = json.Marshal(data.WitnessScript)
	if err != nil {
		return err
	}
	for _, seal := range first.ChangeSeals {
		raw, err := seal.StrictBytes()
		if err != nil {
			return err
		}
		proof.ChangeSeals = append(proof.ChangeSeals, raw)
	}
	dependencies, err := rgbSignToWire(material)
	if err != nil {
		return err
	}
	fields["assetDependencies"], err = json.Marshal(dependencies)
	if err != nil {
		return err
	}
	more, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	req := wwire.SignRequest{MsgHeader: wwire.NewMsgHeader(), ChannelId: data.ChannelID,
		CommitHeight: -1, Reason: data.Reason, MoreData: more,
		PubKey: context.wallet.GetPaymentPubKey().SerializeCompressed(), NodeId: context.wallet.GetNodePubKey().SerializeCompressed()}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	sig, err := context.wallet.SignMessageWithIndex(raw, 0)
	if err != nil {
		return err
	}
	if err := p.checkRGB11OperationSource(); err != nil {
		return err
	}
	peer, err := owner.configuredSigningPeer(data.PeerPubKey)
	if err != nil {
		return err
	}
	if err := p.requireUnquarantinedRGB11Witness(tx); err != nil {
		return err
	}
	// Sending the partial signature can itself lead to a BTC broadcast by
	// the peer. Use the same exact-input protection as a local backend call.
	peerSigs, err := func() ([][][]byte, error) {
		release, err := p.pinDurableRGB11Spend(first)
		if err != nil {
			return nil, err
		}
		defer release()
		return peer.client.SendSigReq(&req, sig)
	}()
	if err != nil {
		return err
	}
	if len(peerSigs) != len(signInfos) {
		return fmt.Errorf("invalid RGB11 channel signature response")
	}
	if _, err := FinalSignTxWithWallet(context.wallet, tx, prevFetcher, data.WitnessScript, false, data.PeerPubKey, peerSigs[0]); err != nil {
		return err
	}
	if tx.TxID() != first.State.WitnessTxID {
		return ErrRGB11Inconsistent
	}
	if err := VerifySignedTx(tx, prevFetcher); err != nil {
		return err
	}
	if descend != nil {
		if _, err := FinalSignTxWithWallet_SatsNet(context.wallet, descend, descendPrev, data.WitnessScript, data.PeerPubKey, peerSigs[1]); err != nil {
			return err
		}
		if err := VerifySignedTx_SatsNet(descend, descendPrev); err != nil {
			return err
		}
		var more wwire.RemoteSignMoreData_Contract
		if err := json.Unmarshal(data.MoreData, &more); err != nil {
			return err
		}
		if err := owner.recordRGB11ContractBroadcast(context.wallet, more.ContractURL, []*wire.MsgTx{tx}, []*swire.MsgTx{descend}, proof, context.wallet.GetNodePubKey()); err != nil {
			return err
		}
	}
	var signed bytes.Buffer
	if err := tx.Serialize(&signed); err != nil {
		return err
	}
	for _, item := range batch {
		item.SignedTx = append([]byte(nil), signed.Bytes()...)
		item.ChannelSend.Signed = true
	}
	return p.projectionStore.CompareAndSavePendingTransferStates(baseline, batch)
}

func sameRGB11ChannelSend(a, b *rgb11wallet.ChannelSendData) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ChannelID == b.ChannelID && a.Reason == b.Reason && a.PayFeeByLocal == b.PayFeeByLocal && a.Signed == b.Signed &&
		bytes.Equal(a.WitnessScript, b.WitnessScript) && bytes.Equal(a.PeerPubKey, b.PeerPubKey) && bytes.Equal(a.MoreData, b.MoreData)
}

// A peer or another device may have broadcast and lost its response. Recover the
// complete witness from Bitcoin using the already committed txid; never ask
// for a different transaction or release the shared RGB carrier.
func (p *rgb11Manager) recoverRGB11BroadcastWitness(batch []*rgb11wallet.PendingTransfer, raw []byte) error {
	baseline := cloneRGB11PendingBatch(batch)
	first := batch[0]
	stored, err := decodeRGB11BroadcastTx(first.SignedTx)
	if err != nil {
		return err
	}
	if stored.HasWitness() && (first.ChannelSend == nil || first.ChannelSend.Signed) {
		return nil
	}
	if len(raw) == 0 {
		raw, err = p.evidence.GetRawTx(first.State.WitnessTxID)
		if err != nil {
			return err
		}
	}
	tx := wire.NewMsgTx(2)
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return err
	}
	if tx.TxID() != first.State.WitnessTxID {
		return ErrRGB11Inconsistent
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(first.SignedPSBT), false)
	if err != nil {
		return err
	}
	if !sameRGB11UnsignedTx(packet.UnsignedTx, tx) || !sameRGB11UnsignedTx(stored, tx) || len(packet.Inputs) != len(tx.TxIn) {
		return ErrRGB11Inconsistent
	}
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	for i, input := range tx.TxIn {
		if packet.Inputs[i].WitnessUtxo == nil {
			return ErrRGB11Inconsistent
		}
		prevFetcher.AddPrevOut(input.PreviousOutPoint, packet.Inputs[i].WitnessUtxo)
	}
	if err := VerifySignedTx(tx, prevFetcher); err != nil {
		return err
	}
	if err := p.recoverRGB11ContractBroadcast(first, tx); err != nil {
		return err
	}
	for _, item := range batch {
		if !sameRGB11ChannelSend(first.ChannelSend, item.ChannelSend) {
			return ErrRGB11Inconsistent
		}
	}
	for _, item := range batch {
		item.SignedTx = append([]byte(nil), raw...)
		if item.ChannelSend != nil {
			item.ChannelSend.Signed = true
		}
	}
	return p.projectionStore.CompareAndSavePendingTransferStates(baseline, batch)
}

func (rgb11STPProtocol) maxAssetContractMemo() int {
	return 4096
}

func (rgb11STPProtocol) sendChannelAsset(p *Manager, request stpAssetCoSendRequest) (string, int64, error) {
	if request.reason != "contract" && (request.reason != "unstake" || request.action != "unstake") {
		return "", 0, fmt.Errorf("channel asset sign reason %q is not supported for %s", request.reason, request.name)
	}

	var more []byte
	var err error
	if request.contract == "" {
		if request.descend {
			return "", 0, fmt.Errorf("paired channel withdrawal requires a supported contract or authorized splice-out for %s", request.name)
		}
		more, err = json.Marshal(wwire.RemoteSignMoreData{Action: request.action, MoreData: request.memo})
	} else {
		var dependencies map[string][]byte
		if request.descend {
			dependencies, err = rgbSignToWire(rgb11SigningDependency{PairedDescend: true})
			if err != nil {
				return "", 0, err
			}
		}
		more, err = json.Marshal(wwire.RemoteSignMoreData_Contract{
			ContractURL: request.contract, InvokeCount: request.invokeCount,
			StaticMerkleRoot: request.staticRoot, RuntimeMerkleRoot: request.runtimeRoot,
			MoreData: request.memo, AssetDependencies: dependencies,
		})
	}
	if err != nil {
		return "", 0, err
	}
	if request.descend {
		return p.SendRGB11ContractWithdrawal(request.wallet, request.destinations, request.name, request.feeRate,
			request.channel, request.reason, more, request.excludeRecent, request.maxConfirmedInputHeight)
	}
	return p.sendRGB11FromChannelAtHeight(request.wallet, request.destinations, request.name, request.feeRate,
		request.channel, request.reason, more, request.payFeeLocally, request.excludeRecent, request.maxConfirmedInputHeight)
}
