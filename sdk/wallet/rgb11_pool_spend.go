package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// One public carrier admits one allocation. Key by carrier so a different
// assignment or spender cannot silently supersede a signed withdrawal.
func rgbPoolSpendKey(scope, channel, point string) []byte {
	return rgb11ContractWithdrawKey("input", rgb11ContractDealID([]byte(scope+"/"+channel+"/"+point)))
}

func poolAssignmentDigest(contract string, proof *rgb11wallet.AllocationProof) ([32]byte, error) {
	id, err := rgb11TickerContractID(contract)
	if err != nil {
		return [32]byte{}, err
	}
	opout, err := rgb11ProofOpout(proof)
	if err != nil {
		return [32]byte{}, err
	}
	return rgb11SpendAssignmentDigest(rgb11SpendOpoutKey(id, opout)), nil
}

// Derive the reference from core's validated transition, excluding fee inputs.
// The immutable pair already contains the full proof and both signed transactions.
func (p *Manager) rgbPoolSpendRefs(local common.Wallet, pair *rgb11ContractBroadcastPair, tx *wire.MsgTx) (map[string][]byte, error) {
	channel, _, _, err := ParseContractURL(pair.ContractURL)
	if err != nil || channel == "" || local == nil {
		return nil, ErrRGB11Inconsistent
	}
	if _, _, err := p.channelOwnerWitness(local, channel); err != nil {
		return nil, err
	}
	scope, err := p.stpRGB11Scope(local)
	if err != nil {
		return nil, err
	}
	return scope.poolInputRefs(channel, pair.Proof, tx)
}

func (p *rgb11Manager) poolInputRefs(channel string, proof *RGB11SigningProof, tx *wire.MsgTx) (map[string][]byte, error) {
	raw, err := rgb11wallet.PublicChannelConsignment(proof.Consignment, proof.ChangeSeals)
	if err != nil {
		return nil, err
	}
	validator := rgb11wallet.NewRGB11ConsensusValidator()
	report, err := validator.ValidatePreparedHistoryConsignmentReport(context.Background(), raw, p.evidence)
	if err != nil {
		return nil, err
	}
	contractID, err := rgb11wallet.RGB11ContractIDHex(report.ContractID)
	if err != nil {
		return nil, err
	}
	txid := tx.TxID()
	id, err := hex.DecodeString(txid)
	if err != nil {
		return nil, err
	}
	inputs := make(map[string]bool)
	for _, in := range tx.TxIn {
		inputs[in.PreviousOutPoint.String()] = true
	}
	consumed := make(map[string]bool)
	for _, edge := range report.Consumers {
		if edge.WitnessTxID == txid {
			consumed[rgb11ProofIndexKey(contractID, edge.InputOperationID, edge.AssignmentType, edge.AssignmentIndex)] = true
		}
	}
	script, err := GetPkScriptFromAddress(channel)
	if err != nil {
		return nil, err
	}
	refs := make(map[string][]byte)
	defer p.beginRGB11ReservationRead()()
	for _, row := range report.HistoricalAllocations {
		a := row.Allocation
		identity := rgb11ProofIndexKey(contractID, a.OperationID, a.AssignmentType, a.AssignmentIndex)
		if !consumed[identity] {
			continue
		}
		key := string(rgbPoolSpendKey(p.rgb11ScopeKey(), channel, a.OutPoint))
		if !inputs[a.OutPoint] || refs[key] != nil {
			return nil, fmt.Errorf("RGB11 withdrawal has unmatched or ambiguous carrier %s", a.OutPoint)
		}
		local, err := p.projectionStore.LoadProof(a.OutPoint, a.AssetName)
		if err != nil {
			return nil, fmt.Errorf("load RGB11 withdrawal input %s: %w", a.OutPoint, err)
		}
		receipt, err := p.projectionStore.LoadValidationReceipt(local.ConsignmentHash)
		if err != nil {
			return nil, err
		}
		output, err := p.projectionStore.LoadOutput(a.OutPoint)
		if err != nil {
			return nil, err
		}
		bound := rgb11ValidatedAllocationForProof(local, receipt, output)
		if bound == nil || !bytes.Equal(output.OutValue.PkScript, script) || receipt.ContractID != report.ContractID ||
			bound.AssetName != a.AssetName || bound.Amount.Cmp(&a.Amount) != 0 || bound.OperationID != a.OperationID ||
			bound.AssignmentType != a.AssignmentType || bound.AssignmentIndex != a.AssignmentIndex {
			return nil, fmt.Errorf("RGB11 withdrawal input differs from local allocation %s", a.OutPoint)
		}
		digest, err := poolAssignmentDigest(contractID, local)
		if err != nil {
			return nil, err
		}
		refs[key] = append(bytes.Clone(id), digest[:]...)
		delete(consumed, identity)
	}
	if len(consumed) != 0 || len(refs) == 0 {
		return nil, fmt.Errorf("RGB11 withdrawal has incomplete input allocations")
	}
	return refs, nil
}

type rgbSignedHistory struct {
	txid             string
	bitcoin, history []byte
}

// Rehydrate only this owner's selected input. Never enumerate the archive or
// treat a signed transaction as chain evidence or a sender-side transfer.
func (p *rgb11Manager) rgbPoolSpend(channel, contract string, proof *rgb11wallet.AllocationProof) (*rgbSignedHistory, error) {
	point := proof.OutPoint
	db := p.accountManagementOwner().GetDB()
	ref, err := db.Read(rgbPoolSpendKey(p.rgb11ScopeKey(), channel, point))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	digest, err := poolAssignmentDigest(contract, proof)
	if err != nil {
		return nil, err
	}
	if len(ref) != 64 || !bytes.Equal(ref[32:], digest[:]) {
		return nil, fmt.Errorf("RGB11 signed input assignment mismatch for %s", point)
	}
	txid := hex.EncodeToString(ref[:32])
	raw, err := db.Read(rgb11ContractWithdrawKey("signed", txid))
	if err != nil {
		return nil, err
	}
	var pair rgb11ContractBroadcastPair
	if json.Unmarshal(raw, &pair) != nil || pair.Version != 1 || pair.Proof == nil {
		return nil, ErrRGB11Inconsistent
	}
	bound, _, _, err := ParseContractURL(pair.ContractURL)
	if err != nil || bound != channel {
		return nil, ErrRGB11Inconsistent
	}
	tx, err := decodeRGB11BroadcastTx(pair.Bitcoin)
	if err != nil || tx.TxID() != txid {
		return nil, ErrRGB11Inconsistent
	}
	for _, in := range tx.TxIn {
		if in.PreviousOutPoint.String() == point {
			history, err := rgb11wallet.PublicChannelConsignment(pair.Proof.Consignment, pair.Proof.ChangeSeals)
			if err != nil {
				return nil, err
			}
			return &rgbSignedHistory{txid: txid, bitcoin: pair.Bitcoin, history: history}, nil
		}
	}
	return nil, ErrRGB11Inconsistent
}
