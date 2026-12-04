package wallet

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/sat20-labs/sat20wallet/sdk/common"
)

func (p *Manager) GetChannelFromDKVS(channelId string) (*Channel, error) {
	owner, err := p.captureWalletIdentity()
	if err != nil {
		return nil, err
	}
	return p.getChannelFromDKVSForWallet(channelId, owner)
}

func (p *Manager) getChannelFromDKVSForWallet(channelId string, owner common.Wallet) (*Channel, error) {
	if owner == nil || owner.GetPaymentPubKey() == nil || p.l1IndexerClient == nil {
		return nil, fmt.Errorf("wallet or channel backup indexer unavailable")
	}
	pubkey := owner.GetPaymentPubKey().SerializeCompressed()
	key := GetChannelKey(channelId)
	value, err := p.GetIndexerRPCClient().GetKV(pubkey, key)
	if err != nil {
		if slave := p.GetSlaveIndexerClient(); slave != nil {
			value, err = slave.GetKV(pubkey, key)
		}
		if err != nil {
			return nil, err
		}
	}

	if value == nil || !bytes.Equal(value.PubKey, pubkey) {
		return nil, fmt.Errorf("invalid pubkey")
	}
	if value.Key != key {
		return nil, fmt.Errorf("invalid key %s", value.Key)
	}

	unsigned := *value
	unsigned.Signature = nil
	msg, err := json.Marshal(&unsigned)
	if err != nil {
		Log.Errorf("json.Marshal failed. %v", err)
		return nil, err
	}
	if err := VerifySignOfMessage(msg, value.Signature, value.PubKey); err != nil {
		Log.Errorf("verify signature of key %s failed, %v", value.Key, err)
		return nil, err
	}

	raw, err := DecodeChannelDKVSValue(value.Value)
	if err != nil {
		Log.Errorf("DecodeChannelDKVSValue failed. %v", err)
		return nil, err
	}
	var newChannel ChannelInDB
	if err := DecodeFromBytes(raw, &newChannel); err != nil {
		Log.Errorf("DecodeFromBytes failed. %v", err)
		return nil, err
	}
	if newChannel.ChannelId != channelId || newChannel.LocalCommitment == nil || newChannel.RemoteCommitment == nil ||
		newChannel.LocalChanCfg.PaymentKey == nil || !newChannel.LocalChanCfg.PaymentKey.IsEqual(owner.GetPaymentPubKey()) ||
		newChannel.RemoteChanCfg.PaymentKey == nil {
		return nil, fmt.Errorf("channel backup does not belong to the captured account")
	}
	expected, err := GetP2WSHaddress(pubkey, newChannel.RemoteChanCfg.PaymentKey.SerializeCompressed())
	if err != nil || expected != channelId {
		return nil, fmt.Errorf("channel backup does not match its payment-key pair")
	}
	if err := checkStoredChannelData(&newChannel); err != nil {
		return nil, err
	}

	// NewChannel may persist a recovered wallet binding. Backup preparation
	// must remain detached until all validation and the compare-and-swap pass.
	return newPeerSnapshotChannel(&newChannel, p, owner.Clone()), nil
}

func (p *Manager) CleanChannelData(channelId string) error {
	if err := p.DeleteChannelInDB(channelId); err != nil {
		return err
	}
	if c := p.GetChannel(channelId); c != nil {
		p.DisableChannel(c)
	}

	for k, v := range p.GetPaymentReservations() {
		if v.ChannelId == channelId {
			p.DelResvWithId(k)
			_ = DeleteReservation(p.db, RESV_TYPE_PAYMENT, v.Id)
		}
	}
	for k, v := range p.GetFundingReservations() {
		if v.ChannelId == channelId {
			p.DelResvWithId(k)
			_ = DeleteReservation(p.db, RESV_TYPE_OPEN, v.Id)
		}
	}
	for k, v := range p.GetClosingReservations() {
		if v.ChannelId == channelId {
			p.DelResvWithId(k)
			_ = DeleteReservation(p.db, RESV_TYPE_CLOSE, v.Id)
		}
	}
	for k, v := range p.GetSplicingReservations() {
		if v.ChannelId == channelId {
			p.DelResvWithId(k)
			_ = DeleteReservation(p.db, RESV_TYPE_SPLICING, v.Id)
		}
	}

	Log.Infof("channel %s deleted.", channelId)
	return nil
}
