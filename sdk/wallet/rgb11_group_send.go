package wallet

import (
	"bytes"
	"fmt"
	"slices"

	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func rgbGroupSenderID(states []*rgb11wallet.TransferState, first *rgb11wallet.TransferState) (string, []uint32, error) {
	var vouts []uint32
	for _, state := range states {
		if state != nil && state.Direction == "send" && state.TransportMode == rgbGroupTransport &&
			state.BatchID == first.BatchID && state.SenderAccountID == first.SenderAccountID &&
			state.ReceiverAccountID == first.ReceiverAccountID {
			if state.WitnessTxID != first.WitnessTxID || state.ConsignmentHash != first.ConsignmentHash ||
				state.ReceiverAddress != first.ReceiverAddress || !slices.Equal(state.BatchTransferIDs, first.BatchTransferIDs) {
				return "", nil, ErrRGB11Inconsistent
			}
			vouts = append(vouts, state.RecipientVout)
		}
	}
	slices.Sort(vouts)
	id, err := rgbGroupMessageID(first.SenderAccountID, first.ReceiverAccountID, first.WitnessTxID, first.ConsignmentHash, vouts)
	return id, vouts, err
}

func rgbGroupSendMembers(batch []*rgb11wallet.PendingTransfer, selected *rgb11wallet.PendingTransfer) (
	string, []uint32, []*rgb11wallet.PendingTransfer, error) {
	states := make([]*rgb11wallet.TransferState, len(batch))
	for i, item := range batch {
		states[i] = &item.State
	}
	id, vouts, err := rgbGroupSenderID(states, &selected.State)
	if err != nil {
		return "", nil, nil, err
	}
	items := make([]*rgb11wallet.PendingTransfer, 0, len(vouts))
	for _, vout := range vouts {
		if uint64(vout) > uint64(len(batch)) {
			return "", nil, nil, ErrRGB11Inconsistent
		}
		item := batch[vout-1]
		state := &item.State
		if item.ChannelSend != nil || state.TransportMode != rgbGroupTransport ||
			state.RecipientVout != vout || state.ReceiverAccountID != selected.State.ReceiverAccountID ||
			(!rgb11BroadcastCompleteStatus(state.Status) &&
				(state.AddressMessageID != id || state.ReceiveCapabilityHash == "" ||
					state.ReceiveCapabilityHash != selected.State.ReceiveCapabilityHash)) {
			return "", nil, nil, ErrRGB11Inconsistent
		}
		items = append(items, item)
	}
	return id, vouts, items, nil
}

type rgbGroupDelivery struct {
	children []*rgb11wallet.PendingTransfer
	receipt  accountMessageReceipt
}

func sameRGBGroupChild(before, after *rgb11wallet.PendingTransfer) bool {
	a, b := &before.State, &after.State
	return a.RecipientVout == b.RecipientVout && a.BatchSize == b.BatchSize &&
		a.ReceiveCapabilityKey == b.ReceiveCapabilityKey && a.ReceiveCapabilityHash == b.ReceiveCapabilityHash &&
		a.RelayRecordKey == b.RelayRecordKey && a.ReceiverAddress == b.ReceiverAddress &&
		a.Asset.Name == b.Asset.Name && a.Asset.BindingSat == b.Asset.BindingSat &&
		a.Asset.Amount.Precision == b.Asset.Amount.Precision && a.Asset.Amount.Value != nil &&
		b.Asset.Amount.Value != nil && a.Asset.Amount.Value.Cmp(b.Asset.Amount.Value) == 0 &&
		(sameRGB11BroadcastIntent(before, after) || validRGB11SigningTransition(before, after))
}

func (p *rgb11Manager) deliverRGBGroup(probe *rgb11wallet.PendingTransfer) (*RGB11AddressDeliveryResult, error) {
	scope, id := p.rgb11ScopeKey(), probe.State.AddressMessageID
	if p.scopeStates == nil || scope == "" || !validRGB11TxID(id) {
		return nil, ErrRGB11Inconsistent
	}
	transferID := probe.State.TransferID
	// This key shares the existing scoped registry, with a separate domain
	// from the Bitcoin broadcast flight. No reservation lock spans delivery.
	key := "\x00rgb11-group-delivery\x00" + scope + "\x00" + id
	value, err, _ := p.scopeStates.sendFlights.Do(key, func() (any, error) {
		if p.rgb11ScopeKey() != scope {
			return nil, ErrRGB11OperationScopeChanged
		}
		if err := p.checkRGB11Write(); err != nil {
			return nil, err
		}
		return p.deliverRGBGroupReceipt(probe, id)
	})
	if err != nil {
		return nil, err
	}
	group, ok := value.(*rgbGroupDelivery)
	if !ok || p.rgb11ScopeKey() != scope {
		return nil, ErrRGB11Inconsistent
	}
	for _, item := range group.children {
		if item.State.TransferID == transferID && sameRGBGroupChild(probe, item) {
			return &RGB11AddressDeliveryResult{TransferID: transferID, Mode: "direct",
				RecordKey: group.receipt.Key, RecordHash: group.receipt.Hash, Temporary: true}, nil
		}
	}
	return nil, ErrRGB11Inconsistent
}

func (p *rgb11Manager) deliverRGBGroupReceipt(probe *rgb11wallet.PendingTransfer, groupID string) (*rgbGroupDelivery, error) {
	selected, batch, err := p.readRGB11AddressBatch(probe.State.TransferID)
	if err != nil {
		return nil, err
	}
	id, vouts, items, err := rgbGroupSendMembers(batch, selected)
	if err != nil {
		return nil, err
	}
	if id != groupID || !sameRGBGroupChild(probe, selected) {
		return nil, ErrRGB11Inconsistent
	}
	state := &selected.State
	sender, err := accountWalletID(p.scopeAccount().Wallet)
	if err != nil || sender != state.SenderAccountID {
		return nil, ErrRGB11AddressMailbox
	}
	binding, err := dkvsindexer.AccountMappingKey(GetChainParam().Name, state.ReceiverAddress)
	if err != nil || state.ReceiveCapabilityKey != binding || state.ReceiveCapabilityHash == "" {
		return nil, ErrRGB11Inconsistent
	}
	relay, err := accountMessageKey(state.ReceiverAccountID, sender, id)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		member := &item.State
		point := fmt.Sprintf("%s:%d", state.WitnessTxID, member.RecipientVout)
		if member.Direction != "send" || member.AddressMessageID != id || member.RelayRecordKey != relay ||
			member.ReceiveCapabilityKey != binding || member.ReceiveCapabilityHash != state.ReceiveCapabilityHash ||
			member.Asset.Name != state.Asset.Name || item.ReservationID != selected.ReservationID ||
			!slices.Equal(member.InputOutPoints, state.InputOutPoints) || !slices.Contains(member.OutputOutPoints, point) ||
			!bytes.Equal(item.SignedPSBT, selected.SignedPSBT) {
			return nil, ErrRGB11Inconsistent
		}
	}

	result := &rgbGroupDelivery{children: items}
	if rgbDeliveryReady(selected) {
		for _, item := range items {
			if !rgbDeliveryReady(item) || item.State.DeliveryRecordKey != state.DeliveryRecordKey ||
				item.State.DeliveryRecordHash != state.DeliveryRecordHash {
				return nil, ErrRGB11Inconsistent
			}
		}
		result.receipt = accountMessageReceipt{Key: state.DeliveryRecordKey, Hash: state.DeliveryRecordHash}
		return result, nil
	}

	baseline := cloneRGB11PendingBatch(items)
	for _, item := range items {
		if (item.State.Status != "prepared" && !needsRGBRedelivery(item)) ||
			!bytes.Equal(item.RecipientConsignment, selected.RecipientConsignment) {
			return nil, ErrRGB11Inconsistent
		}
	}
	if rgbGroupProofHash(selected.RecipientConsignment) != state.ConsignmentHash {
		return nil, ErrRGB11Inconsistent
	}
	body, err := rgbGroupBody(id, vouts, selected.RecipientConsignment)
	if err != nil {
		return nil, err
	}
	owner := p.accountManagementOwner()
	committed, err := owner.sendAccountMessage(p.scopeAccount().Wallet, id, rgbGroupKind, state.ReceiverAccountID, body, true)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		state := &item.State
		state.DeliveryMode, state.DeliveryObjectID = "direct", ""
		state.DeliveryRecordKey, state.DeliveryRecordHash = committed.Key, committed.Hash
		state.DeliveryTemporary, state.DeliveryIssueHeight, state.DeliveryTTL = true, 0, 0
		state.RelayDurability, state.AckStatus, state.Status = rgbMailboxCommitted, "mailbox-committed", "delivered"
	}
	if err := p.projectionStore.CompareAndSavePendingTransferStates(baseline, items); err != nil {
		return nil, err
	}
	if err := owner.forgetAccountMessage(p.scopeAccount().Wallet, id); err != nil {
		Log.Warnf("delete committed grouped RGB Direct outbox: %v", err)
	}
	owner.NotifyAccountChanged()
	result.receipt = *committed
	return result, nil
}
