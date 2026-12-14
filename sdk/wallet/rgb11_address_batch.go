package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

func rgb11BatchRecipientID(batchID string, index uint32) string {
	child := sha256.Sum256([]byte(fmt.Sprintf("SAT20-RGB11-BATCH-RECIPIENT-V1:%s:%d", batchID, index)))
	return hex.EncodeToString(child[:])
}

// Complete address identity before the shared builder sizes or commits its
// candidate. Single and batch sends must measure exactly the state they save.
func (p *rgb11Manager) setRGB11AddressSendState(state *rgb11wallet.TransferState, endpoint *RGB11AddressEndpoint) error {
	if state == nil || endpoint == nil {
		return ErrRGB11Inconsistent
	}
	sender, err := accountWalletID(p.scopeAccount().Wallet)
	if err != nil {
		return err
	}
	messageID, err := rgb11AddressMessageID(state.TransferID)
	if err != nil {
		return err
	}
	relayKey, err := accountMessageKey(endpoint.AccountID, sender, messageID)
	if err != nil {
		return err
	}
	ackKey, err := accountMessageKey(sender, endpoint.AccountID, messageID)
	if err != nil {
		return err
	}
	state.AddressMode, state.AddressMessageID = true, messageID
	state.TransportMode = RGB11AddressTransport
	state.DeliveryTemporary = true
	state.SenderAccountID, state.ReceiverAccountID = sender, endpoint.AccountID
	state.ReceiverAddress = endpoint.Address
	state.ReceiveCapabilityKey, state.ReceiveCapabilityHash = endpoint.CapabilityRecordKey, endpoint.CapabilityRecordHash
	// These application-ID keys stay fixed for local operation correlation.
	// MessageManager assigns the actual transport MessageID during delivery.
	state.RelayRecordKey, state.AckRecordKey = relayKey, ackKey
	state.DeliveryRecordKey = ""
	state.RecipientID, state.Invoice = endpoint.AccountID, ""
	state.SyntheticInvoiceRemoved = true
	state.AckStatus = "awaiting-persistence"
	return nil
}

// prepareRGB11AddressBatch reuses the RGB11 one-transaction batch builder.
// Only ordinary Direct batches group repeated outputs to a verified root.
func (p *rgb11Manager) prepareRGB11AddressBatch(ctx context.Context, requests []RGB11AddressSendRequest,
	verify dkvsindexer.RecordVerificationOptions, groupDirect ...bool) (*RGB11PreparedTransfer, error) {
	if len(requests) == 0 || len(requests) > 32 {
		return nil, fmt.Errorf("RGB11 send requires 1 to 32 outputs")
	}
	endpoints := make([]*RGB11AddressEndpoint, len(requests))
	invoices := make([]string, len(requests))
	type bindingID struct{ account, mailbox, core string }
	member := make(map[bindingID][]uint32)
	capable := make(map[bindingID]bool)
	bindings := make(map[string]bindingID)
	mayGroup := len(groupDirect) != 0 && groupDirect[0] && p.channelSend == nil
	if err := p.accountManagementOwner().watchAccountMailbox(p.scopeAccount().Wallet); err != nil {
		return nil, err
	}
	for i, request := range requests {
		if request.AssetName != requests[0].AssetName || request.FeeRate != requests[0].FeeRate {
			return nil, fmt.Errorf("RGB11 batch must send one asset at one fee rate")
		}
		endpoint, binding, err := p.accountManagementOwner().resolveRGBGroupBinding(request.ReceiverAddress, verify)
		if err != nil {
			return nil, err
		}
		if endpoint.CapabilityFlags&RGB11ReceiveCapabilityAny == 0 {
			return nil, ErrRGB11TraditionalReceiveRequired
		}
		amount, err := parseRGB11SendAmount(request.AmountRaw)
		if err != nil {
			return nil, err
		}
		expiry := request.Expiry
		if expiry == 0 {
			expiry = time.Now().Add(24 * time.Hour).Unix()
		}
		invoice, err := p.synthesizeRGB11AddressInvoice(endpoint, request.AssetName, amount, expiry)
		if err != nil {
			return nil, err
		}
		endpoints[i], invoices[i] = endpoint, invoice
		if mayGroup {
			key := bindingID{endpoint.AccountID, endpoint.MailboxID, binding.CoreNodeID}
			if previous, exists := bindings[endpoint.AccountID]; exists && previous != key {
				return nil, fmt.Errorf("%w: recipient binding changed during RGB Direct preparation", ErrRGB11AddressMailbox)
			}
			bindings[endpoint.AccountID] = key
			if len(member[key]) == 0 {
				capable[key] = binding.Capabilities&rgbGroupService != 0 && binding.CoreNodeID != ""
			}
			member[key] = append(member[key], uint32(i+1))
			capable[key] = capable[key] && binding.Capabilities&rgbGroupService != 0
		}
	}
	var groups [][]uint32
	for key, vouts := range member {
		if len(vouts) < 2 {
			continue
		}
		if !capable[key] {
			return nil, fmt.Errorf("%w: recipient does not support grouped RGB Direct", ErrRGB11AddressMailbox)
		}
		first := endpoints[vouts[0]-1]
		pubkey, err := btcec.ParsePubKey(first.CompressedPubKey)
		if err != nil {
			return nil, ErrRGB11AddressMailbox
		}
		rootScript, err := txscript.PayToTaprootScript(txscript.ComputeTaprootKeyNoScript(pubkey))
		if err != nil || !bytes.Equal(rootScript, first.PkScript) {
			return nil, ErrRGB11AddressMailbox
		}
		for _, vout := range vouts[1:] {
			endpoint := endpoints[vout-1]
			if endpoint.Address != first.Address || endpoint.CapabilityRecordKey != first.CapabilityRecordKey ||
				endpoint.CapabilityRecordHash != first.CapabilityRecordHash || !bytes.Equal(endpoint.PkScript, rootScript) {
				return nil, ErrRGB11AddressMailbox
			}
		}
		groups = append(groups, vouts)
	}
	return p.prepareRGB11TransferForEndpointsMode(ctx, RGB11SendRequest{
		Invoices: invoices, FeeRate: requests[0].FeeRate, MinConfirmations: requests[0].MinConfirmations,
	}, true, endpoints, false, groups...)
}

// Read only local records under the existing commit gate; release it before
// any delivery, signing or evidence request.
func (p *rgb11Manager) readRGB11AddressBatch(transferID string) (*rgb11wallet.PendingTransfer, []*rgb11wallet.PendingTransfer, error) {
	release := p.beginRGB11ReservationRead()
	defer release()
	first, err := p.projectionStore.LoadPendingTransfer(transferID)
	if err != nil {
		return nil, nil, err
	}
	batch, err := p.loadRGB11AddressBatch(first)
	return first, batch, err
}

// loadRGB11AddressBatch requires the full persisted group. One ACK cannot
// authorize broadcasting inputs shared with another, unacknowledged output.
func (p *rgb11Manager) loadRGB11AddressBatch(first *rgb11wallet.PendingTransfer) ([]*rgb11wallet.PendingTransfer, error) {
	if first == nil || !first.State.AddressMode {
		return nil, ErrRGB11AddressDeliveryRequired
	}
	ids := first.State.BatchTransferIDs
	if len(ids) == 0 {
		ids = []string{first.State.TransferID}
	}
	if len(ids) > 32 || (len(ids) > 1 && (first.State.BatchSize != len(ids) || first.State.BatchID == "")) {
		return nil, ErrRGB11Inconsistent
	}
	list := make([]*rgb11wallet.PendingTransfer, 0, len(ids))
	seen := make(map[string]bool)
	for i, id := range ids {
		if seen[id] {
			return nil, ErrRGB11Inconsistent
		}
		seen[id] = true
		pending, err := p.projectionStore.LoadPendingTransfer(id)
		if err != nil {
			return nil, err
		}
		if !pending.State.AddressMode || pending.State.BatchID != first.State.BatchID || pending.State.WitnessTxID != first.State.WitnessTxID || !bytes.Equal(pending.SignedTx, first.SignedTx) || !sameRGB11ChannelSend(pending.ChannelSend, first.ChannelSend) {
			p.logRGB11PendingCompare("address-batch-reload", first, pending, false)
			return nil, ErrRGB11Inconsistent
		}
		if len(ids) > 1 && (id != rgb11BatchRecipientID(first.State.BatchID, uint32(i)) ||
			pending.State.BatchSize != len(ids) || pending.State.RecipientVout != uint32(i+1) ||
			!slices.Equal(pending.State.BatchTransferIDs, ids)) {
			return nil, ErrRGB11Inconsistent
		}
		messageID, err := rgb11AddressMessageID(id)
		if len(ids) > 1 && pending.State.TransportMode != rgbGroupTransport && (err != nil || messageID != pending.State.AddressMessageID) {
			return nil, ErrRGB11Inconsistent
		}
		list = append(list, pending)
	}
	if !seen[first.State.TransferID] {
		return nil, ErrRGB11Inconsistent
	}
	checked := make(map[string]bool)
	for _, item := range list {
		state := &item.State
		if state.TransportMode != rgbGroupTransport || checked[state.ReceiverAccountID] {
			continue
		}
		checked[state.ReceiverAccountID] = true
		_, _, group, err := rgbGroupSendMembers(list, item)
		if err != nil {
			return nil, err
		}
		for _, member := range group {
			if rgb11BroadcastCompleteStatus(member.State.Status) || rgb11BroadcastCompleteStatus(state.Status) {
				continue
			}
			if rgbDeliveryReady(member) != rgbDeliveryReady(item) || member.State.DeliveryRecordKey != state.DeliveryRecordKey ||
				member.State.DeliveryRecordHash != state.DeliveryRecordHash {
				return nil, ErrRGB11Inconsistent
			}
		}
	}
	return list, nil
}
