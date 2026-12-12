package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/seals"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
)

// Verify the consignment and reconstruct the input and output allocations for signing.
// Mixed custody sweeps may carry other protocols on separate inputs. Their
// assignments must be reconstructed independently, never inferred from RGB.
// Ordinary single-asset sends retain their stricter preservation boundary.
func (p *Manager) rebuildRGB11TxOutput(tx *wire.MsgTx, proof *RGB11SigningProof, mixedSweep bool) ([]*TxOutput, []*TxOutput, error) {
	if p == nil || p.l1IndexerClient == nil || tx == nil || proof == nil || len(proof.Consignment) == 0 ||
		len(proof.Consignment) > 4*1024*1024 || len(proof.ChangeSeals) > 1024 {
		return nil, nil, ErrRGB11Inconsistent
	}
	reveals := make([]seals.GraphBlindSeal, len(proof.ChangeSeals))
	for i, raw := range proof.ChangeSeals {
		seal, err := seals.DecodeGraphBlindSeal(raw)
		if err != nil {
			return nil, nil, err
		}
		reveals[i] = seal
	}
	evidence := newIndexerBitcoinEvidenceProvider(p.l1IndexerClient)
	var provider rgb11wallet.BitcoinEvidenceProvider = evidence
	if p.rgbManager != nil && p.rgbManager.evidence != nil {
		provider = p.rgbManager.evidence
	}
	validator := rgb11wallet.NewRGB11ValidatorWithReveals(reveals...)
	prepared, err := validator.ValidatePreparedConsignment(context.Background(), proof.Consignment, provider)
	if err != nil {
		return nil, nil, err
	}
	if prepared == nil || prepared.Receipt == nil {
		return nil, nil, ErrRGB11Inconsistent
	}
	history, err := validator.ValidatePreparedHistoryConsignmentReport(context.Background(), proof.Consignment, provider)
	if err != nil {
		return nil, nil, err
	}
	// Only the core's validated Opout-to-transition edges identify what this
	// particular Bitcoin transaction consumes. The Bitcoin indexer has no RGB
	// input balances, and a terminal allocation alone does not prove its inputs.
	consumed := make(map[string]bool)
	for _, edge := range history.Consumers {
		if edge.WitnessTxID == tx.TxID() {
			consumed[rgb11AllocationID(edge.InputOperationID, edge.AssignmentType, edge.AssignmentIndex)] = true
		}
	}
	rgb11Inputs := make(map[string]indexer.TxAssets)
	assignments := make(map[string]map[string]bool)
	for _, historical := range history.HistoricalAllocations {
		allocation := historical.Allocation
		id := rgb11AllocationID(allocation.OperationID, allocation.AssignmentType, allocation.AssignmentIndex)
		if !consumed[id] {
			continue
		}
		if allocation.AssetName.Protocol != rgb11wallet.Protocol || allocation.AssetName.Type != indexer.ASSET_TYPE_FT || allocation.Amount.Sign() <= 0 {
			return nil, nil, ErrRGB11AssetPreservation
		}
		assets := rgb11Inputs[allocation.OutPoint]
		if err := assets.Add(&indexer.AssetInfo{Name: allocation.AssetName, Amount: *allocation.Amount.Clone(), BindingSat: 0}); err != nil {
			return nil, nil, err
		}
		rgb11Inputs[allocation.OutPoint] = assets
		if assignments[allocation.OutPoint] == nil {
			assignments[allocation.OutPoint] = make(map[string]bool)
		}
		assignments[allocation.OutPoint][id] = true
		delete(consumed, id)
	}
	if len(consumed) != 0 || len(rgb11Inputs) == 0 {
		return nil, nil, fmt.Errorf("RGB11 signing proof has incomplete consumed allocation evidence")
	}
	obligations, err := p.rgbSigningInputObligations(tx)
	if err != nil {
		return nil, nil, err
	}
	var otherScopes []*rgb11wallet.ProjectionStore
	if len(obligations) != 0 && p.rgbManager != nil {
		for _, account := range p.localRGB11Accounts() {
			if rgb11StorageScope(account.WalletID, account.AccountIndex) == p.rgbManager.rgb11ScopeKey() {
				continue
			}
			scoped, err := p.newScopedRGB11Manager(account)
			if err != nil {
				return nil, nil, err
			}
			otherScopes = append(otherScopes, scoped.projectionStore)
		}
	}
	inputs := make([]*TxOutput, 0, len(tx.TxIn))
	publicInputs := make(map[string]*TxOutput, len(tx.TxIn))
	inputTotals := make(map[indexer.AssetName]*indexer.Decimal)
	channelSnapshots := make(map[string]*ChannelInDB)
	for _, input := range tx.TxIn {
		if input == nil {
			return nil, nil, ErrRGB11AssetPreservation
		}
		point := input.PreviousOutPoint.String()
		output, err := p.l1IndexerClient.getIndexedTxOutput(point)
		if err != nil || output == nil {
			return nil, nil, fmt.Errorf("resolve RGB11 signing input: %w", err)
		}
		for _, asset := range output.Assets {
			if !indexer.IsPlainAsset(&asset.Name) &&
				(!mixedSweep || len(rgb11Inputs[input.PreviousOutPoint.String()]) != 0 || asset.Name.Protocol == rgb11wallet.Protocol) {
				return nil, nil, ErrRGB11AssetPreservation
			}
		}
		publicInputs[input.PreviousOutPoint.String()] = output.Clone()
		if err := p.verifyRGBSigningInputAllocations(point, rgb11Inputs[point], assignments[point], obligations[point], otherScopes, channelSnapshots); err != nil {
			return nil, nil, err
		}
		bitcoin, err := provider.GetUTXO(input.PreviousOutPoint.String())
		if err != nil || bitcoin == nil || bitcoin.Value != output.Value() || !bytes.Equal(bitcoin.PkScript, output.OutValue.PkScript) {
			return nil, nil, fmt.Errorf("RGB11 signing input carrier is not the current exact Bitcoin output: %w", err)
		}
		resolved := output.Clone()
		resolved.Assets = rgb11Inputs[input.PreviousOutPoint.String()]
		for _, asset := range resolved.Assets {
			inputTotals[asset.Name] = inputTotals[asset.Name].Add(&asset.Amount)
		}
		delete(rgb11Inputs, input.PreviousOutPoint.String())
		inputs = append(inputs, resolved)
	}
	if len(rgb11Inputs) != 0 {
		return nil, nil, fmt.Errorf("RGB11 consumer graph does not match Bitcoin inputs")
	}
	outputs := make([]*TxOutput, len(tx.TxOut))
	txid := tx.TxID()
	for i, output := range tx.TxOut {
		outputs[i] = indexer.NewTxOutput(output.Value)
		outputs[i].OutPointStr = fmt.Sprintf("%s:%d", txid, i)
		outputs[i].OutValue.PkScript = append([]byte(nil), output.PkScript...)
	}
	projected := 0
	outputTotals := make(map[indexer.AssetName]*indexer.Decimal)
	for _, allocation := range prepared.Receipt.Allocations {
		point, err := wire.NewOutPointFromString(allocation.OutPoint)
		if err != nil {
			return nil, nil, err
		}
		if point.Hash.String() != txid {
			continue
		}
		if uint64(point.Index) >= uint64(len(outputs)) {
			return nil, nil, ErrRGB11Inconsistent
		}
		bitcoin := prepared.Outputs[allocation.OutPoint]
		if bitcoin == nil {
			bitcoin, err = provider.GetUTXO(allocation.OutPoint)
		}
		if err != nil || bitcoin == nil || bitcoin.Value != tx.TxOut[point.Index].Value ||
			!bytes.Equal(bitcoin.PkScript, tx.TxOut[point.Index].PkScript) {
			return nil, nil, ErrRGB11Inconsistent
		}
		if err := outputs[point.Index].Assets.Add(&indexer.AssetInfo{Name: allocation.AssetName, Amount: *allocation.Amount.Clone(), BindingSat: 0}); err != nil {
			return nil, nil, err
		}
		projected++
		outputTotals[allocation.AssetName] = outputTotals[allocation.AssetName].Add(&allocation.Amount)
	}
	if projected == 0 {
		return nil, nil, fmt.Errorf("RGB11 proof does not authorize this transaction")
	}
	if len(inputTotals) != len(outputTotals) {
		return nil, nil, ErrRGB11AssetPreservation
	}
	for name, amount := range inputTotals {
		if amount.Cmp(outputTotals[name]) != 0 {
			return nil, nil, ErrRGB11AssetPreservation
		}
	}
	if mixedSweep {
		publicIn, publicOut, err := p.RebuildTxOutput(tx, publicInputs)
		if err != nil {
			return nil, nil, err
		}
		if len(publicIn) != len(inputs) || len(publicOut) != len(outputs) {
			return nil, nil, ErrRGB11AssetPreservation
		}
		for i, input := range inputs {
			if publicIn[i].OutPointStr != input.OutPointStr {
				return nil, nil, ErrRGB11AssetPreservation
			}
			for _, asset := range input.Assets {
				if err := publicIn[i].Assets.Add(&asset); err != nil {
					return nil, nil, err
				}
			}
		}
		for i, output := range outputs {
			for _, asset := range output.Assets {
				if err := publicOut[i].Assets.Add(&asset); err != nil {
					return nil, nil, err
				}
			}
		}
		return publicIn, publicOut, nil
	}
	return inputs, outputs, nil
}

type rgbSigningInputObligation struct {
	required      bool
	accepted      bool
	settlement    bool
	channelOwners []string
}

func (p *Manager) rgbSigningInputObligations(tx *wire.MsgTx) (map[string]rgbSigningInputObligation, error) {
	result := make(map[string]rgbSigningInputObligation)
	locker := p.utxoLockerL1
	if locker == nil {
		return result, nil
	}
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return nil, err
	}
	for _, input := range tx.TxIn {
		if input == nil {
			return nil, ErrRGB11AssetPreservation
		}
		point := input.PreviousOutPoint.String()
		lock := locker.lockmap[point]
		// A pending send may also reserve white BTC inputs; only a carrier
		// marker or a durable pool claim denotes an allocation.
		carrier := lock != nil && (lock.RGB11CarrierReason != "" ||
			lock.Reason == sdkcommon.UtxoLockRGB || lock.Reason == sdkcommon.UtxoLockRGBWithdrawal ||
			lock.ReservationPreviousReason == sdkcommon.UtxoLockRGB)
		accepted := locker.acceptedCarrierProofProtocol(point) == rgb11wallet.Protocol
		settlement := locker.contractCarrierProofProtocol(point) == rgb11wallet.Protocol
		channelOwners := locker.activeChannelCarrierOwners(point, rgb11wallet.Protocol)
		if carrier || accepted || settlement || len(channelOwners) != 0 {
			result[point] = rgbSigningInputObligation{required: true, accepted: accepted, settlement: settlement, channelOwners: channelOwners}
		}
	}
	return result, nil
}

func (p *Manager) verifyRGBSigningInputAllocations(point string, consumed indexer.TxAssets, assignments map[string]bool, obligation rgbSigningInputObligation, otherScopes []*rgb11wallet.ProjectionStore, channelSnapshots map[string]*ChannelInDB) error {
	if obligation.required && len(consumed) == 0 {
		return fmt.Errorf("known RGB carrier %s is absent from validated input allocations: %w", point, ErrRGB11AssetPreservation)
	}
	if obligation.accepted {
		record, err := p.acceptedFunding(point)
		if err != nil || record == nil {
			return fmt.Errorf("cannot read exact admitted RGB carrier %s: %w", point, ErrRGB11AssetPreservation)
		}
		if err := verifyAdmittedRGBSigningSource(record, consumed, assignments); err != nil {
			return err
		}
	}
	if obligation.settlement {
		if err := p.verifyPublicRGBSigningSource(point, consumed, assignments); err != nil {
			return err
		}
	}
	if err := p.verifyChannelRGBSigningSources(point, obligation.channelOwners, consumed, assignments, channelSnapshots); err != nil {
		return err
	}
	check := func(store *rgb11wallet.ProjectionStore) error {
		if store == nil {
			return nil
		}
		projected, err := store.LoadOutput(point)
		if errors.Is(err, indexer.ErrKeyNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if projected == nil {
			return nil
		}
		for _, asset := range projected.Assets {
			if asset.Name.Protocol != rgb11wallet.Protocol {
				continue
			}
			actual, err := consumed.Find(&asset.Name)
			if err != nil || actual == nil || actual.Amount.Cmp(&asset.Amount) != 0 {
				return fmt.Errorf("validated RGB input amount differs from local carrier %s: %w", point, ErrRGB11AssetPreservation)
			}
			proof, err := store.LoadProof(point, asset.Name)
			if err != nil || proof == nil || proof.OutPoint != point || proof.AssetName != asset.Name ||
				!assignments[rgb11AllocationID(proof.OperationID, proof.AssignmentType, proof.AssignmentIndex)] {
				return fmt.Errorf("validated RGB input assignment differs from local carrier %s: %w", point, ErrRGB11AssetPreservation)
			}
		}
		return nil
	}
	if p.rgbManager != nil {
		if err := check(p.rgbManager.projectionStore); err != nil {
			return err
		}
	}
	if obligation.required {
		for _, store := range otherScopes {
			if err := check(store); err != nil {
				return err
			}
		}
	}
	return nil
}

// The quarantined channel carrier is deliberately absent from wallet
// projections. Check the immutable admission inventory's local assignments
// against the consumer edges already validated by this signing request.
func verifyAdmittedRGBSigningSource(record *stpAcceptedFunding, consumed indexer.TxAssets, assignments map[string]bool) error {
	wrong := fmt.Errorf("validated RGB input differs from admitted carrier %s: %w", record.Point, ErrRGB11AssetPreservation)
	actual, err := consumed.Find(&record.Allocation.Name)
	if err != nil || actual == nil || actual.Amount.Cmp(&record.Allocation.Amount) != 0 {
		return wrong
	}
	inventory, err := rgb11wallet.DecodeChannelInventory(record.Inventory)
	if err != nil || len(inventory.Sources) != 1 {
		return wrong
	}
	source := inventory.Sources[0]
	if source.OutPoint != record.Point || source.AssetName != record.Allocation.Name ||
		source.Amount.Cmp(&record.Allocation.Amount) != 0 {
		return wrong
	}
	if err := compareKnownRGBSignAssignments(record.Point, source.Consignment, source.Reveals, assignments); err != nil {
		return wrong
	}
	return nil
}

func (p *Manager) verifyPublicRGBSigningSource(point string, consumed indexer.TxAssets, assignments map[string]bool) error {
	wrong := fmt.Errorf("validated RGB input differs from settlement carrier %s: %w", point, ErrRGB11AssetPreservation)
	if p.db == nil {
		return wrong
	}
	validateAmount := func(assets indexer.TxAssets) bool {
		if len(assets) != 1 {
			return false
		}
		asset := assets[0]
		actual, err := consumed.Find(&asset.Name)
		return err == nil && actual != nil && actual.Amount.Cmp(&asset.Amount) == 0
	}
	found := false
	raw, err := p.db.Read(rgb11DepositKey("receive", point))
	if err == nil {
		var record RGB11ContractDeposit
		if json.Unmarshal(raw, &record) != nil || record.Source == nil || record.Source.Output == nil ||
			record.Source.Output.OutPointStr != point || !validateAmount(record.Source.Output.Assets) {
			return wrong
		}
		proof, err := nativeproof.Decode(record.Source.PublicProof)
		if err != nil || compareKnownRGBSignAssignments(point, proof.Consignment, proof.Reveals, assignments) != nil {
			return wrong
		}
		found = true
	} else if !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	raw, err = p.db.Read(rgb11LaunchPoolKey("source", point))
	if err == nil {
		var record rgb11LaunchPoolGenesis
		if json.Unmarshal(raw, &record) != nil || record.Source == nil || record.Source.Outpoint != point ||
			!validateAmount(record.Source.Assets) || compareKnownRGBSignAssignments(point, record.Genesis, nil, assignments) != nil {
			return wrong
		}
		found = true
	} else if !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	if !found {
		return wrong
	}
	return nil
}

// A private channel carrier need not (and normally does not) appear in an
// account projection. Each active Locker owner points to exact authenticated
// channel material, so use that source, not a wallet-wide scan or a balance
// inferred from an untrusted indexer.
func (p *Manager) verifyChannelRGBSigningSources(point string, owners []string, consumed indexer.TxAssets, assignments map[string]bool, snapshots map[string]*ChannelInDB) error {
	for _, owner := range owners {
		wrong := fmt.Errorf("invalid RGB signing allocation for channel carrier %s: %w", point, ErrRGB11AssetPreservation)
		snapshot := snapshots[owner]
		if snapshot == nil {
			var err error
			snapshot, err = p.loadChannelRGBSigningSource(owner)
			if err != nil {
				return wrong
			}
			snapshots[owner] = snapshot
		}
		inventory, err := rgb11wallet.DecodeChannelInventory(snapshot.AssetFunding[rgb11wallet.Protocol])
		if err != nil {
			return wrong
		}
		matched := false
		for _, source := range inventory.Sources {
			if source.OutPoint != point {
				continue
			}
			declared := false
			for name, outputs := range snapshot.FundingUtxos {
				if name.AssetName != source.AssetName {
					continue
				}
				for _, output := range outputs {
					if output == nil || output.OutPointStr != point {
						continue
					}
					amount := output.GetAsset(&name.AssetName)
					if amount != nil && amount.Cmp(&source.Amount) == 0 && output.Value() == source.Value &&
						bytes.Equal(output.OutValue.PkScript, source.PkScript) {
						declared = true
					}
				}
			}
			actual, err := consumed.Find(&source.AssetName)
			if !declared || err != nil || actual == nil || actual.Amount.Cmp(&source.Amount) != 0 ||
				compareKnownRGBSignAssignments(point, source.Consignment, source.Reveals, assignments) != nil {
				return wrong
			}
			matched = true
		}
		if !matched {
			return wrong
		}
	}
	return nil
}

func (p *Manager) loadChannelRGBSigningSource(owner string) (*ChannelInDB, error) {
	wrong := ErrRGB11AssetPreservation
	if p.db == nil {
		return nil, wrong
	}
	raw, err := p.db.Read([]byte(owner))
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(owner, GetDBKeyPrefix()+DB_KEY_CHANNEL):
		id, err := ParseChannelKey(owner)
		if err != nil {
			return nil, err
		}
		return decodeStoredChannel(id, raw, p.db)
	case strings.HasPrefix(owner, GetDBKeyPrefix()+"stp-commitment-"):
		var entry stpCommitmentRecord
		if decodeSTPJournal(p.db, raw, &entry) != nil || entry.Version != 1 || entry.Channel == nil || entry.Channel.ChannelId != entry.ChannelID ||
			entry.Channel.CommitHeight < 0 || entry.Height != uint64(entry.Channel.CommitHeight)+1 ||
			(entry.Role != "local" && entry.Role != "remote") || entry.Commitment == nil ||
			entry.Channel.AssetEntropy != entry.AssetEntropy || !equalSTPAssetProofs(entry.Channel.AssetFunding, entry.AssetFunding) ||
			owner != string(stpCommitmentKey(&Channel{ChannelInDB: *entry.Channel}, entry.Role)) {
			return nil, wrong
		}
		return entry.Channel, nil
	case strings.HasPrefix(owner, GetDBKeyPrefix()+"stp-prepared-recovery-"):
		var entry stpPreparedRecoveryRecord
		if decodeSTPPrepared(p.db, raw, &entry, true) != nil || entry.Version != 1 || entry.Candidate == nil || entry.Candidate.ChannelId != entry.ChannelID ||
			entry.Candidate.CommitHeight < 0 || entry.Height != uint64(entry.Candidate.CommitHeight)+1 ||
			owner != string(stpPreparedRecoveryKey(&Channel{ChannelInDB: *entry.Candidate})) {
			return nil, wrong
		}
		return entry.Candidate, nil
	default:
		return nil, wrong
	}
}

func compareKnownRGBSignAssignments(outpoint string, consignment []byte, reveals [][]byte, assignments map[string]bool) error {
	wrong := ErrRGB11AssetPreservation
	point, err := wire.NewOutPointFromString(outpoint)
	if err != nil {
		return wrong
	}
	container, err := coreconsignment.Decode(consignment)
	if err != nil {
		return wrong
	}
	for _, bytes := range reveals {
		seal, err := seals.DecodeGraphBlindSeal(bytes)
		if err != nil {
			return wrong
		}
		if _, err := container.RevealGraphSeals([]seals.GraphBlindSeal{seal}); err != nil {
			return wrong
		}
	}
	matches, err := container.AssignmentsTo(nil, []coreconsignment.Outpoint{{TxID: [32]byte(point.Hash), Vout: point.Index}})
	if err != nil {
		return wrong
	}
	spent, err := container.SpentOpouts()
	if err != nil {
		return wrong
	}
	count := 0
	for _, match := range matches {
		ref := match.Reference
		if _, wasSpent := spent[ref]; wasSpent || ref.AssignmentType != 4000 {
			continue
		}
		id := rgb11AllocationID(hex.EncodeToString(ref.OperationID[:]), uint32(ref.AssignmentType), uint32(ref.Index))
		if !assignments[id] {
			return wrong
		}
		count++
	}
	if count == 0 {
		return wrong
	}
	return nil
}
