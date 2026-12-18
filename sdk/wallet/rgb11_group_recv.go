package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	corestorage "github.com/sat20-labs/rgb11/storage"
	corewallet "github.com/sat20-labs/rgb11/wallet"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgbGroupEnvelope struct {
	vouts    []uint32
	raw      []byte
	tx       *wire.MsgTx
	nativeID string
	proof    string
}

// Check the signed message's exact group identity before considering its
// device-local processed marker. This is local parsing, not proof replay.
func decodeRGBGroupEnvelope(item *accountMessage) (*rgbGroupEnvelope, error) {
	if item == nil || item.Kind != rgbGroupKind {
		return nil, ErrRGB11AddressMailbox
	}
	vouts, raw, err := decodeRGBGroup(item.Body)
	if err != nil {
		return nil, err
	}
	container, tx, err := rgb11DecodeEmbeddedWitness(raw)
	if err != nil || container.Armor == nil || container.Armor.ID == "" {
		return nil, ErrRGB11AddressMailbox
	}
	proof := rgbGroupProofHash(raw)
	id, err := rgbGroupMessageID(item.Sender, item.Recipient, tx.TxID(), proof, vouts)
	if err != nil || id != item.ID {
		return nil, ErrRGB11AddressMailbox
	}
	return &rgbGroupEnvelope{vouts: vouts, raw: raw, tx: tx, nativeID: container.Armor.ID, proof: proof}, nil
}

// A replay uses the complete local receive closure and only repairs the
// caller's device cursor. No on-chain read or reply is needed in that case.
func (p *rgb11Manager) acceptRGBGroup(ctx context.Context, item *accountMessage, envelope *rgbGroupEnvelope) (bool, error) {
	if p.requireAccountManagementRoot() != nil {
		return false, ErrRGB11AddressMailbox
	}
	local, err := accountWalletID(p.scopeAccount().Wallet)
	if err != nil || item.Recipient != local {
		return false, ErrRGB11AddressMailbox
	}
	if err := p.checkRGB11OperationSource(); err != nil {
		return false, err
	}
	vouts, raw, tx := envelope.vouts, envelope.raw, envelope.tx
	id, txid, proof := item.ID, tx.TxID(), envelope.proof
	pubkey := p.scopeAccount().Wallet.GetPubKey()
	if pubkey == nil {
		return false, ErrRGB11WalletLocked
	}
	script, err := AddrToPkScript(p.scopeAccount().Wallet.GetAddress(), GetChainParam())
	if err != nil {
		return false, err
	}
	ids := make([]string, len(vouts))
	for i, vout := range vouts {
		if uint64(vout) >= uint64(len(tx.TxOut)) || tx.TxOut[vout].Value != rgb11CarrierValue ||
			!bytes.Equal(tx.TxOut[vout].PkScript, script) {
			return false, ErrRGB11AddressMailbox
		}
		ids[i] = rgb11BatchRecipientID(envelope.nativeID, vout-1)
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return false, err
	}
	seed := rgbSelection{txs: []string{txid}, transfers: ids}
	seed.addRaw(raw)
	current, err := p.readRGBWindow(walletID, seed)
	if err != nil {
		return false, err
	}
	replay, err := checkRGBGroupReplay(current, item, ids, vouts, txid, proof, script)
	if replay || err != nil {
		return replay, err
	}

	prepared, accepted, err := p.rgbGroupReceiveFacts(ctx, raw, tx, vouts)
	if err != nil {
		return false, err
	}
	if prepared == nil || prepared.Receipt == nil || prepared.Receipt.TransferID != envelope.nativeID ||
		prepared.Receipt.ConsignmentHash != proof || len(prepared.WitnessTxIDs) != 1 || prepared.WitnessTxIDs[0] != txid {
		return false, ErrRGB11AddressMailbox
	}
	engine, err := corewallet.NewEngine(corestorage.NewMemoryStore())
	if err != nil {
		return false, err
	}
	var key [32]byte
	copy(key[:], pubkey.SerializeCompressed()[1:])
	contract := prepared.Receipt.ContractID
	expiry := time.Now().Add(24 * time.Hour).Unix()
	candidate := *current
	var allocations []*rgb11wallet.ValidatedAllocation
	for i, vout := range vouts {
		allocation, witness, err := p.findPreparedRGB11AddressAllocation(prepared, ids[i])
		if err != nil || witness != txid || allocation.OutPoint != fmt.Sprintf("%s:%d", txid, vout) {
			return false, ErrRGB11AddressMailbox
		}
		output := prepared.Outputs[allocation.OutPoint]
		if output == nil || output.Value != rgb11CarrierValue || !bytes.Equal(output.PkScript, script) {
			return false, ErrRGB11AddressMailbox
		}
		amount, err := decimalUint64(&allocation.Amount)
		if err != nil || amount == 0 {
			return false, ErrRGB11AddressMailbox
		}
		request, err := engine.CreateReceive(corewallet.ReceiveParams{
			Mode: corewallet.ReceiveWitness, ContractID: contract, SchemaID: prepared.Receipt.SchemaID,
			Network: rgb11InvoiceNetwork(GetChainParam()), Amount: &amount, AssignmentName: "assetOwner",
			RecipientID: item.Recipient, WitnessVout: vout, WitnessScript: script, InternalXOnly: &key,
			Expiry: expiry, StandardOnly: true,
		})
		if err != nil {
			return false, err
		}
		candidate.EngineRecords, err = rgb11wallet.UpsertEngineSnapshotReceive(candidate.EngineRecords, request)
		if err != nil {
			return false, err
		}
		var next *RGB11WalletSnapshot
		if accepted != nil {
			next, _, _, err = p.buildRGB11AcceptedConsignmentCandidateWithID(
				ctx, &candidate, request.RequestID, raw, txid, &vout, ids[i], accepted)
		} else {
			next, _, err = p.buildRGB11PreparedReceiveCandidate(
				ctx, &candidate, request.RequestID, raw, txid, &vout, ids[i], prepared)
		}
		if err != nil {
			return false, err
		}
		state, err := rgbGroupReceiveState(next.ProjectionRecords, ids[i])
		if err != nil {
			return false, err
		}
		state.AddressMode, state.AddressMessageID, state.TransportMode = true, id, rgbGroupTransport
		state.BatchID, state.BatchTransferIDs, state.BatchSize, state.RecipientVout = id, ids, len(ids), vout
		state.SenderAccountID, state.ReceiverAccountID, state.ReceiverAddress = item.Sender, item.Recipient, p.scopeAccount().Wallet.GetAddress()
		state.Invoice, state.SyntheticInvoiceRemoved = "", true
		state.DeliveryMode, state.DeliveryRecordKey, state.DeliveryRecordHash = "direct", item.Receipt.Key, item.Receipt.Hash
		state.DeliveryTemporary, state.DeliveryIssueHeight, state.DeliveryTTL = item.Receipt.TTL > 0, item.Receipt.IssueHeight, item.Receipt.TTL
		state.AckStatus, state.AckRecordKey = "persisted", ""
		next.ProjectionRecords, err = rgb11wallet.RemoveLocalKeys(next.ProjectionRecords, "transfer-"+state.TransferID)
		if err == nil {
			next.ProjectionRecords, err = rgb11wallet.UpsertLocalTransfer(next.ProjectionRecords, state)
		}
		if err != nil {
			return false, err
		}
		candidate = *next
		allocations = append(allocations, allocation)
	}
	if err := p.checkRGB11Write(); err != nil {
		return false, err
	}
	if accepted != nil && !accepted.mempool {
		err = p.commitDirectReceipt(ctx, current, &candidate, contract, accepted, allocations...)
	} else {
		_, err = p.applyRGB11CandidateSnapshot(ctx, current, &candidate)
	}
	return false, err
}

// A self-send may also have a pending sender row with this ID. Only the
// receive key can establish that the group's receive state already exists.
func rgbGroupReceiveState(records []rgb11wallet.SnapshotRecord, id string) (*rgb11wallet.TransferState, error) {
	for i, record := range records {
		if record.Key != "transfer-"+id {
			continue
		}
		states, err := rgb11wallet.TransfersFromProjectionSnapshot(records[i : i+1])
		if err != nil || len(states) != 1 || states[0].Direction != "receive" {
			return nil, ErrRGB11Inconsistent
		}
		return states[0], nil
	}
	return nil, indexer.ErrKeyNotFound
}

func checkRGBGroupReplay(current *RGB11WalletSnapshot, item *accountMessage,
	ids []string, vouts []uint32, txid, proof string, script []byte) (bool, error) {
	found := 0
	for i, id := range ids {
		state, err := rgbGroupReceiveState(current.ProjectionRecords, id)
		if errors.Is(err, indexer.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if state.TransportMode != rgbGroupTransport || state.Direction != "receive" || !state.AddressMode ||
			state.BatchID != item.ID || state.BatchSize != len(ids) || !slices.Equal(state.BatchTransferIDs, ids) ||
			state.RecipientVout != vouts[i] || state.ConsignmentHash != proof || state.WitnessTxID != txid ||
			state.SenderAccountID != item.Sender || state.ReceiverAccountID != item.Recipient ||
			!slices.Equal(state.OutputOutPoints, []string{fmt.Sprintf("%s:%d", txid, vouts[i])}) ||
			(state.AddressMessageID != "" && state.AddressMessageID != item.ID) {
			return false, ErrRGB11AddressMailbox
		}
		request, err := rgb11ReceiveRequestFromSnapshot(current.EngineRecords, state.ReceiveRequestID)
		if err != nil || !rgb11AddressACKRequestMatchesState(request, state, item.Recipient, proof, txid, script) {
			return false, ErrRGB11AddressMailbox
		}
		found++
	}
	if found == 0 {
		return false, nil
	}
	if found != len(ids) {
		return false, ErrRGB11AddressMailbox
	}
	// Prepared groups have no final allocation receipt yet. Their exact
	// projection and engine bindings above establish the original commit.
	return true, nil
}

func (p *rgb11Manager) rgbGroupReceiveFacts(ctx context.Context, raw []byte, tx *wire.MsgTx, vouts []uint32) (
	*rgb11wallet.PreparedValidation, *rgb11DirectReceipt, error) {
	facts := newRGB11CandidateEvidence(p.evidence)
	id := tx.TxID()
	_, paired := facts.BitcoinEvidenceProvider.(rgb11TxPairSource)
	if paired {
		facts.loadTxPair(id)
	}
	status, err := facts.GetTxStatus(id)
	if err != nil {
		return nil, nil, err
	}
	if status == nil || (!status.Confirmed && !status.InMempool) {
		prepared, err := rgb11wallet.ValidatePreparedWith(ctx, rgb11wallet.NewRGB11ConsensusValidator(), raw, facts)
		return prepared, nil, err
	}
	witness, err := facts.GetRawTx(id)
	if err != nil {
		return nil, nil, err
	}
	actual, err := decodeRGB11BroadcastTx(witness)
	if err != nil || !actual.HasWitness() || actual.TxID() != id ||
		!sameRGB11UnsignedTx(tx, actual) || !validRGB11ObservedTxStatus(status, id) {
		return nil, nil, ErrRGB11AddressMailbox
	}
	if status.Confirmed {
		block := l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}
		if !paired || block.Height <= 0 || !block.valid() {
			return nil, nil, coreconsignment.ErrWitnessUnresolved
		}
		provider, _ := facts.BitcoinEvidenceProvider.(*indexerBitcoinEvidenceProvider)
		mined, err := p.buildMinedDirectReceipt(ctx, raw, tx, status, facts, provider, "", vouts)
		if err != nil {
			return nil, nil, err
		}
		return mined.prepared, mined, nil
	}

	// A visible mempool witness uses the original strict receive continuation.
	// Its raw bytes and status above remain the same for every group output.
	prepared, err := p.confirmedRGB11AddressState(ctx, raw, facts)
	if err != nil {
		return nil, nil, err
	}
	history, err := rgb11wallet.NewRGB11ConsensusValidator().ValidateHistoricalConsignmentReport(ctx, raw, facts)
	if err != nil {
		return nil, nil, err
	}
	return prepared, &rgb11DirectReceipt{group: true, mempool: true, prepared: prepared, history: history}, nil
}
