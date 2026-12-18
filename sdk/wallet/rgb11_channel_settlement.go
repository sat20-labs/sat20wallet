package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consensus"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/seals"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
)

func (protocol rgb11STPProtocol) ImportPreparedChannelFunding(p *Manager, req STPPreparedFundingSettlement) error {
	if req.Channel == nil || req.Candidate == nil {
		return fmt.Errorf("prepared funding settlement is missing its channel candidate")
	}
	protocol.prepared = req.Candidate
	inventory, err := stpRGB11Inventory(req.Channel)
	if err != nil {
		return err
	}
	if len(inventory.LastPackage) == 0 {
		return nil
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(inventory.LastPackage)
	if err != nil {
		return err
	}
	last := pkg.Steps[len(pkg.Steps)-1]
	expected := new(wire.MsgTx)
	if err := expected.Deserialize(bytes.NewReader(last.Tx)); err != nil {
		return err
	}
	for _, parent := range req.Parents {
		if parent != nil && parent.TxHash() == expected.TxHash() {
			return protocol.ImportChannelSettlement(p, parent, inventory.LastPackage)
		}
	}
	// Expansion may refer to a previously imported funding output without a
	// newly published funding transaction or new ordinary-wallet change.
	return nil
}

// The prepared record may precede the peer's signatures. Bind its exact
// unsigned body and package to the fully signed bytes observed on the active chain.
func (protocol rgb11STPProtocol) confirmedFundingInputs(p *Manager, evidence rgb11wallet.BitcoinEvidenceProvider,
	tx *wire.MsgTx, raw []byte, pkg *rgb11wallet.ChannelPackage) (map[string]indexer.AssetName, error) {
	stored := &Channel{ChannelInDB: *protocol.prepared}
	inventory, err := stpRGB11Inventory(stored)
	if err != nil {
		return nil, err
	}
	last := pkg.Steps[len(pkg.Steps)-1]
	if stored.ChannelId != last.Context.ChannelID || !bytes.Equal(inventory.LastPackage, raw) ||
		!slices.ContainsFunc(stored.FundingParents, func(parent *wire.MsgTx) bool { return sameRGB11UnsignedTx(parent, tx) }) {
		return nil, ErrRGB11AssetPreservation
	}
	chains, err := p.newSettlementChainsWithEvidence(context.Background(), evidence)
	if err != nil {
		return nil, err
	}
	actual, err := chains.bitcoinTx(tx.TxID(), true)
	if err != nil {
		return nil, err
	}
	if !equalSTPBitcoinTx(actual, tx) {
		return nil, ErrRGB11AssetPreservation
	}
	if err := chains.verifyBitcoinSpend(actual); err != nil {
		return nil, err
	}
	observed := make(map[string]indexer.AssetName, len(last.Sources))
	for _, source := range last.Sources {
		spend, err := evidence.GetOutspend(source.OutPoint)
		if err != nil {
			return nil, err
		}
		if spend == nil || !spend.Spent || (spend.SpendingTx != "" && spend.SpendingTx != actual.TxID()) ||
			!slices.ContainsFunc(actual.TxIn, func(in *wire.TxIn) bool { return in.PreviousOutPoint.String() == source.OutPoint }) {
			return nil, ErrRGB11AssetPreservation
		}
		observed[source.OutPoint] = source.AssetName
	}
	return observed, chains.stable()
}

func (protocol rgb11STPProtocol) ImportChannelSettlement(p *Manager, tx *wire.MsgTx, raw []byte) (err error) {
	return protocol.importChannelSettlement(p, tx, raw, nil)
}

func (protocol rgb11STPProtocol) importSpliceSettlement(p *Manager, own *SplicingReservation, raw []byte) error {
	return protocol.importChannelSettlement(p, own.SplicingTx, raw, own)
}

func (p *Manager) clientRGB11SpliceIn(own *SplicingReservation) bool {
	return !p.IsServerMode() && own != nil && own.IsInitiator && own.NeedSendSplicingTx &&
		own.AssetName != nil && own.AssetName.Protocol == rgb11wallet.Protocol &&
		len(own.AssetProofs[rgb11wallet.Protocol]) != 0
}

// The host already owns these two indexes. A manual refresh must include
// an in-flight splice even though it has no ordinary RGB send journal.
// These inputs select work only. The resolver still needs independent
// Bitcoin evidence and the exact RGB consumer before retiring a proof.
func (p *rgb11Manager) rgbSpliceInputs() ([]string, error) {
	owner := p.accountManagementOwner()
	if owner.IsServerMode() {
		return nil, nil
	}
	scope := p.rgb11ScopeKey()
	var points []string
	add := func(tx *wire.MsgTx) {
		if tx == nil {
			return
		}
		for _, input := range tx.TxIn {
			if input != nil {
				points = append(points, input.PreviousOutPoint.String())
			}
		}
	}
	// The monitor advances reservation status independently. Inspect the
	// same detached row as processRGBSplices, never its mutable fields.
	for id, resv := range owner.assetSpliceWork() {
		if resv == nil || !resv.IsInitiator || resv.AssetName == nil || resv.AssetName.Protocol != rgb11wallet.Protocol ||
			rgb11StorageScope(resv.WalletId.Id, resv.WalletId.SubAccountId) != scope {
			continue
		}
		raw, err := owner.db.Read([]byte(GetResvKey(RESV_TYPE_SPLICING, id)))
		if errors.Is(err, indexer.ErrKeyNotFound) {
			continue // already closed or negotiation not yet persisted
		}
		if err != nil {
			return nil, err
		}
		var data SplicingReservation
		if err := DecodeFromBytes(raw, &data.SplicingDataInDB); err != nil {
			return nil, err
		}
		if data.Id != id || data.WalletId != resv.WalletId {
			return nil, ErrRGB11Inconsistent
		}
		if (data.Status == RS_SPLICINGIN_STARTED || data.Status == RS_SPLICINGIN_BROADCASTED) &&
			owner.clientRGB11SpliceIn(&data) {
			add(data.SplicingTx)
		}
	}
	parents, err := p.rgbPreparedParents(scope)
	if err != nil {
		return nil, err
	}
	for _, tx := range parents {
		add(tx)
	}
	if len(points) == 0 {
		return nil, nil
	}
	view, err := p.localL1AssetView()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(points, func(point string) bool {
		_, owned := view.carriers[point]
		return !owned
	}), nil
}

// After a lost peer response the durable recovery candidate may be
// the only remaining reference to the parent's inputs. Resolve the
// channel of the captured account even if the user has since switched.
func (p *rgb11Manager) rgbPreparedParents(scope string) ([]*wire.MsgTx, error) {
	owner := p.accountManagementOwner()
	owner.mutex.RLock()
	if len(owner.channelMap) == 0 || owner.serverNode == nil || owner.serverNode.Pubkey == nil {
		owner.mutex.RUnlock()
		return nil, nil
	}
	peer := owner.serverNode.Pubkey.SerializeCompressed()
	owner.mutex.RUnlock()
	id, err := GetP2WSHaddress(peer, p.scopeAccount().Wallet.GetPaymentPubKey().SerializeCompressed())
	if err != nil {
		return nil, err
	}
	channel := owner.GetChannel(id)
	if channel == nil {
		return nil, nil
	}
	channel.Mutex.RLock()
	snapshot := &Channel{ChannelInDB: channel.ChannelInDB}
	channel.Mutex.RUnlock()
	if snapshot.Status != CS_COMMIT_RECOVERY || rgb11StorageScope(snapshot.LocalWalletId, snapshot.LocalChanCfg.WalletId) != scope {
		return nil, nil
	}
	record, err := owner.readSTPPreparedRecovery(snapshot)
	if err != nil || record == nil || len(record.Candidate.AssetFunding[rgb11wallet.Protocol]) == 0 {
		return nil, err
	}
	return record.Candidate.FundingParents, nil
}

var errRGB11SpliceInPending = errors.New("RGB11 splice-in confirmation unavailable")

func (p *Manager) confirmedSpliceInFacts(tx *wire.MsgTx, pkg *rgb11wallet.ChannelPackage, observed ...*bitcoinMonitorTip) (*rgb11CandidateEvidence, error) {
	var tip *bitcoinMonitorTip
	if len(observed) != 0 {
		tip = observed[0]
	}
	return p.confirmRGBSpliceTx(tx, pkg, STPOpSpliceIn, tip)
}

func (p *Manager) confirmRGBSpliceTx(tx *wire.MsgTx, pkg *rgb11wallet.ChannelPackage, op STPAssetOperation,
	monitor *bitcoinMonitorTip) (*rgb11CandidateEvidence, error) {
	if tx == nil || !tx.HasWitness() || len(pkg.Steps) != 1 || pkg.Steps[0].Context.Operation != string(op) {
		return nil, ErrRGB11AssetPreservation
	}
	step := pkg.Steps[0]
	planned, err := decodeRGB11BroadcastTx(step.Tx)
	if err != nil || !sameRGB11UnsignedTx(planned, tx) {
		return nil, ErrRGB11AssetPreservation
	}
	evidence, err := stpRGB11Evidence(p)
	if err != nil {
		return nil, err
	}
	if monitor != nil {
		evidence = &indexerBitcoinEvidenceProvider{client: monitor.source, genesis: GetChainParam().GenesisHash.String()}
	}
	facts := newRGB11CandidateEvidence(evidence)
	source, ok := facts.BitcoinEvidenceProvider.(*indexerBitcoinEvidenceProvider)
	if !ok || source.client == nil {
		return nil, errRGB11SpliceInPending
	}
	id := tx.TxID()
	facts.loadTxPair(id)
	status := facts.statuses[id]
	if status == nil || !status.Confirmed || status.BlockHeight <= 0 || !canonicalSettlementTxID(status.BlockHash) {
		return nil, errRGB11SpliceInPending
	}
	var signed bytes.Buffer
	if err := tx.Serialize(&signed); err != nil || !bytes.Equal(signed.Bytes(), facts.rawTxs[id]) {
		return nil, ErrRGB11AssetPreservation
	}
	var tip *rgb11wallet.BitcoinTip
	if monitor == nil {
		tip, err = source.GetTip()
	} else {
		if status.BlockHeight > monitor.point.Height {
			return nil, errRGB11SpliceInPending
		}
		point, readErr := readL1CarrierPoint(monitor, status.BlockHeight)
		if readErr != nil || point.Hash != status.BlockHash {
			return nil, errRGB11SpliceInPending
		}
		tip = &rgb11wallet.BitcoinTip{Height: monitor.point.Height, BlockHash: monitor.point.Hash}
	}
	if err != nil || tip == nil || tip.Height < status.BlockHeight || !canonicalSettlementTxID(tip.BlockHash) ||
		tip.Height == status.BlockHeight && tip.BlockHash != status.BlockHash {
		return nil, errRGB11SpliceInPending
	}
	facts.observedTip = tip
	if op != STPOpSpliceIn {
		return facts, nil
	}
	facts.spliceIn = &rgb11SpliceInEvidence{txid: id, sources: make(map[string]indexer.AssetName, len(step.Sources))}
	for _, input := range step.Sources {
		vin := slices.IndexFunc(tx.TxIn, func(in *wire.TxIn) bool {
			return in != nil && in.PreviousOutPoint.String() == input.OutPoint
		})
		if vin < 0 {
			return nil, ErrRGB11AssetPreservation
		}
		facts.spliceIn.sources[input.OutPoint] = input.AssetName
		facts.outspends[input.OutPoint] = &rgb11wallet.BitcoinOutspend{Spent: true, SpendingTx: id, Vin: uint32(vin)}
	}
	return facts, nil
}

func (protocol rgb11STPProtocol) importChannelSettlement(p *Manager, tx *wire.MsgTx, raw []byte, own *SplicingReservation,
	shared ...*rgb11CandidateEvidence) (err error) {
	defer func() {
		if err != nil && tx != nil && !errors.Is(err, errRGB11SpliceInPending) {
			Log.Warningf("RGB11 channel settlement %s import failed: %v", tx.TxID(), err)
		}
	}()
	pkg, err := rgb11wallet.DecodeChannelPackage(raw)
	if err != nil {
		return err
	}
	channel, owner, err := p.stpRGB11SettlementOwner(pkg.Steps[len(pkg.Steps)-1].Context.ChannelID)
	if err != nil {
		return err
	}
	if err := verifySTPRGB11PackageContext(channel, pkg); err != nil {
		return err
	}
	// A late confirmation or restart may revisit a mined splice after a newer
	// channel inventory has already consumed its outputs. Current inventory
	// authorizes candidate signing, while this import separately requires the
	// complete observed history and exact current ownership of each terminal.
	// For a mined splice the local funding parent identifies the spender even
	// when L1 has no historical spend index. confirmedFundingInputs binds the
	// exact package and parent to the signed transaction on the active chain.
	if protocol.prepared == nil {
		protocol.prepared = &channel.ChannelInDB
	}
	var history *ownedSpliceHistory
	var checked rgb11wallet.BitcoinEvidenceProvider
	if len(shared) == 1 && shared[0] != nil {
		checked = shared[0]
	}
	var spliceIn *rgb11CandidateEvidence
	var spliceArchive *stpRGBReservationEvidence
	var spliceWitnesses map[string]bool
	if p.clientRGB11SpliceIn(own) && pkg.Steps[len(pkg.Steps)-1].Context.Operation == string(STPOpSpliceIn) {
		spliceArchive = &stpRGBReservationEvidence{
			channel: channel, channelID: channel.ChannelId, archiveGeneration: p.stpArchive.generation.Load(),
		}
		if len(shared) == 1 && shared[0] != nil && shared[0].spliceIn != nil {
			spliceIn = shared[0]
		} else {
			spliceIn, err = p.confirmedSpliceInFacts(tx, pkg)
			if err != nil {
				return err
			}
		}
		checked = spliceIn
		spliceWitnesses = map[string]bool{spliceIn.spliceIn.txid: true}
	}
	if own != nil {
		history = p.spliceHistoryCapture(own, channel, owner, pkg)
		if history != nil && spliceIn == nil {
			checked, err = protocol.evidence(p)
			if err != nil {
				return err
			}
			history.BitcoinEvidenceProvider = checked
			checked = history
		}
	}
	if _, err := protocol.verifyChannelProof(p, nil, tx, raw, checked); err != nil {
		return err
	}
	evidence := checked
	if spliceIn == nil && (len(shared) == 0 || shared[0] == nil) {
		evidence, err = stpRGB11Evidence(p)
		if err != nil {
			return err
		}
	}
	// Prepared graph validity is insufficient here. Every terminal is checked
	// against an actually mined witness, even if this account owns none of it.
	last := pkg.Steps[len(pkg.Steps)-1]
	for _, assignment := range last.Assignments {
		funding, err := rgb11wallet.ChannelFundingFromStep(last, assignment.OutputIndex, assignment.Amount)
		if err != nil {
			return err
		}
		result, err := rgb11wallet.ValidateChannelFunding(context.Background(), funding, evidence, nativeproof.Historical, GetChainParam().Name)
		if err != nil {
			return err
		}
		if spliceIn != nil {
			for _, id := range result.History.Validation.WitnessTxIDs {
				spliceWitnesses[chainhash.Hash(id).String()] = true
			}
		}
	}
	// This only imports an already mined, independently verified settlement.
	// It cannot authorize a new signature or broadcast while backup is pending.
	_, err = runRGB11ManagedOperationWithManager(p, context.Background(), rgb11ManagedOperationReconcile,
		func() (*rgb11Manager, error) { return p.stpRGB11Scope(owner) },
		func(manager *rgb11Manager) (*RGB11ImportResult, error) {
			ctx := context.Background()
			if spliceIn != nil {
				manager.evidence = spliceIn
				ctx = context.WithValue(ctx, rgb11CandidateFactsKey{}, spliceIn)
				if channel.IsPrivateChannel() {
					ctx = context.WithValue(ctx, rgb11PrivateSpliceSpendKey{}, spliceIn.spliceIn)
				}
			} else if len(shared) == 1 && shared[0] != nil {
				manager.evidence = shared[0]
			}
			return manager.importObservedRGB11ChannelTransfer(ctx, tx, pkg)
		})
	if err != nil {
		return err
	}
	if err := p.registerObservedRGB11ChannelPoolSources(context.Background(), owner, channel.RedeemScript, tx, pkg, evidence); err != nil {
		return err
	}
	if spliceIn != nil {
		// The next strict settlement needs this splice and the witnesses
		// already mined and validated in its exact history.
		for _, id := range sortedRGB11EvidenceKeys(spliceWitnesses) {
			status := spliceIn.statuses[id]
			tip := spliceIn.observedTip
			if status == nil || status.BlockHeight > tip.Height ||
				(status.BlockHeight == tip.Height && status.BlockHash != tip.BlockHash) {
				return errRGB11SpliceInPending
			}
			record := &stpRGBPaymentWitness{Tx: spliceIn.rawTxs[id], Mined: *status}
			if !record.valid(id) {
				return errRGB11SpliceInPending
			}
			if err := p.rememberSTPRGBPaymentWitness(spliceArchive, id, record); err != nil {
				return err
			}
		}
	}
	if history != nil {
		if spliceIn != nil {
			for id := range history.ids {
				if spliceWitnesses[id] {
					delete(history.ids, id) // already archived by strict history above
					continue
				}
				history.facts.rawTxs[id] = stpRGBRawFact{raw: spliceIn.rawTxs[id]}
				history.facts.statuses[id] = stpRGBStatusFact{value: spliceIn.statuses[id]}
			}
		}
		history.archive(p) // the original independent checks have all succeeded
	}
	return nil
}

func (p *Manager) stpRGB11SettlementOwner(channelID string) (*Channel, common.Wallet, error) {
	channel := p.GetChannel(channelID)
	if channel != nil && channel.LocalWallet() != nil {
		return channel, channel.LocalWallet(), nil
	}
	stored, err := p.loadRGB11SettlementChannel(channelID)
	if err != nil {
		return nil, nil, err
	}
	if stored == nil || stored.ChannelId != channelID || stored.LocalChanCfg.PaymentKey == nil {
		return nil, nil, ErrRGB11Inconsistent
	}
	for _, account := range p.localRGB11Accounts() {
		if account.WalletID == stored.LocalWalletId && account.AccountIndex == stored.LocalChanCfg.WalletId &&
			account.Wallet.GetPaymentPubKey().IsEqual(stored.LocalChanCfg.PaymentKey) {
			channel = &Channel{ChannelInDB: *stored, manager: p, localWallet: account.Wallet}
			return channel, account.Wallet, nil
		}
	}
	return nil, nil, fmt.Errorf("RGB11 settlement has no matching local wallet")
}

func (p *Manager) loadRGB11SettlementChannel(channelID string) (*ChannelInDB, error) {
	stored, err := p.LoadChannelInDB(channelID)
	if err != nil {
		return LoadBackupChannelInDB(p.db, channelID)
	}
	return stored, nil
}

func (p *Manager) confirmedRGB11ParentSpend(evidence rgb11wallet.BitcoinEvidenceProvider,
	channelID string, point wire.OutPoint) (bool, error) {
	stored, err := p.loadRGB11SettlementChannel(channelID)
	if err != nil {
		return false, err
	}
	for _, parent := range stored.FundingParents {
		if parent == nil || !slices.ContainsFunc(parent.TxIn, func(input *wire.TxIn) bool {
			return input != nil && input.PreviousOutPoint == point
		}) {
			continue
		}
		if _, verified := verifyRGB11ExpectedSpend(evidence, point.String(), parent.TxID()); verified {
			return true, nil
		}
	}
	return false, nil
}

// Historical validation supplies exact graph facts. Current ownership is
// established independently for each final output, so an already spent sibling
// neither breaks import nor resurrects an ancestor as a spendable balance.
func (p *rgb11Manager) importObservedRGB11ChannelTransfer(ctx context.Context, tx *wire.MsgTx, pkg *rgb11wallet.ChannelPackage) (*RGB11ImportResult, error) {
	return retryRGB11Projection(ctx, func() (*RGB11ImportResult, error) {
		return p.importObservedRGB11ChannelTransferAttempt(ctx, tx, pkg, "")
	})
}

func (p *rgb11Manager) importObservedRGB11ChannelTransferAttempt(ctx context.Context, tx *wire.MsgTx,
	pkg *rgb11wallet.ChannelPackage, onlyRecipient string) (*RGB11ImportResult, error) {
	if p == nil || p.projectionStore == nil || p.evidence == nil || p.scopeAccount().Wallet == nil || tx == nil || pkg == nil || len(pkg.Steps) == 0 {
		return nil, ErrRGB11Inconsistent
	}
	last := pkg.Steps[len(pkg.Steps)-1]
	material, err := rgb11wallet.PublicChannelConsignment(last.Consignment, last.Reveals)
	if err != nil {
		return nil, err
	}
	var reveals []seals.GraphBlindSeal
	for _, raw := range last.Reveals {
		seal, err := seals.DecodeGraphBlindSeal(raw)
		if err != nil {
			return nil, err
		}
		reveals = append(reveals, seal)
	}
	validator := rgb11wallet.NewRGB11ValidatorWithReveals(reveals...)
	history, err := validator.ValidateHistoricalConsignmentReport(ctx, material, p.evidence)
	if err != nil || history == nil || history.MaterialReceipt == nil {
		return nil, fmt.Errorf("validate RGB11 settlement history: %w", errRGB11ProjectionEvidence(err))
	}
	container, err := coreconsignment.Decode(material)
	if err != nil {
		return nil, err
	}
	walletScript, err := AddrToPkScript(p.scopeAccount().Wallet.GetAddress(), GetChainParam())
	if err != nil {
		return nil, err
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return nil, err
	}
	seed := rgbSelection{txs: []string{tx.TxID()}}
	for _, input := range tx.TxIn {
		seed.points = append(seed.points, input.PreviousOutPoint.String())
	}
	seed.addReceipt(history.MaterialReceipt)
	current, err := p.readRGBWindow(walletID, seed)
	if err != nil {
		return nil, err
	}
	var knownFaults []rgb11wallet.ProofFault
	if _, fromBlock := p.evidence.(*spliceBlockEvidence); fromBlock {
		knownFaults = p.rgb11ScopeState().ProofFaults
	}
	local, err := rgb11wallet.SplitLocalProjection(current.ProjectionRecords, knownFaults...)
	if err != nil {
		return nil, err
	}
	if _, err := p.protectedRGB11DamagedOutputs(local); err != nil {
		return nil, err
	}
	receipts, err := rgb11wallet.ValidationReceiptsFromProjectionSnapshot(local.Records)
	if err != nil {
		return nil, err
	}
	previousProofs := local.Proofs
	previousOutputs := local.Outputs
	for _, input := range tx.TxIn {
		if local.Points[input.PreviousOutPoint.String()] {
			return nil, ErrRGB11Inconsistent
		}
	}
	observedTxID := tx.TxHash()
	for vout := range tx.TxOut {
		out := wire.OutPoint{Hash: observedTxID, Index: uint32(vout)}
		if local.Points[out.String()] {
			return nil, ErrRGB11Inconsistent
		}
	}
	byPoint := make(map[string]*rgb11wallet.AllocationProof)
	for _, proof := range previousProofs {
		if proof.AssetName == last.Sources[0].AssetName {
			if byPoint[proof.OutPoint] != nil {
				return nil, rgb11wallet.ErrInvalidProof
			}
			byPoint[proof.OutPoint] = proof
		}
	}
	existing := receipts[history.MaterialReceipt.ConsignmentHash]
	if existing != nil && !sameRGB11ValidationReceiptIdentity(existing, history.MaterialReceipt) {
		return nil, rgb11wallet.ErrValidationReceipt
	}
	type ownedAllocation struct {
		allocation rgb11wallet.ValidatedAllocation
		utxo       *rgb11wallet.BitcoinUTXO
		binding    *rgb11wallet.CarrierBinding
	}
	var owned []ownedAllocation
	var needed []rgb11wallet.ValidatedAllocation
	seen := make(map[string]bool)
	for _, item := range history.Allocations {
		allocation := item.Allocation
		point, err := wire.NewOutPointFromString(allocation.OutPoint)
		if err != nil || point.Hash.String() != tx.TxID() {
			continue
		}
		if onlyRecipient != "" && onlyRecipient != allocation.OutPoint {
			continue
		}
		if uint64(point.Index) >= uint64(len(tx.TxOut)) {
			return nil, rgb11wallet.ErrValidationReceipt
		}
		if !txscript.IsPayToTaproot(tx.TxOut[point.Index].PkScript) || !bytes.Equal(tx.TxOut[point.Index].PkScript, walletScript) {
			// Private P2WSH funding, delayed outputs and the public pool
			// have separate authorization and are never ordinary balances.
			continue
		}
		if seen[allocation.OutPoint] {
			return nil, fmt.Errorf("multiple RGB11 allocations share a wallet projection carrier")
		}
		seen[allocation.OutPoint] = true
		spend, err := p.evidence.GetOutspend(allocation.OutPoint)
		if err != nil || spend == nil {
			return nil, fmt.Errorf("RGB11 settlement outspend unavailable: %w", errRGB11ProjectionEvidence(err))
		}
		if spend.Spent {
			observed := rgb11KnownObservedChannelSpend(p.evidence, allocation.OutPoint, spend.SpendingTx)
			if spend.SpendingTx == "" {
				// A later splice may consume this old wallet change. Use only this
				// channel's retained transaction as a candidate for a confirmed spend.
				observed, err = p.Manager.confirmedRGB11ParentSpend(p.evidence, last.Context.ChannelID, *point)
				if err != nil {
					return nil, err
				}
			}
			if !observed {
				return nil, fmt.Errorf("RGB11 settlement has no exact observed spender")
			}
			continue
		}
		if spend.SpendingTx != "" {
			return nil, fmt.Errorf("contradictory RGB11 settlement outspend")
		}
		funding, err := rgb11wallet.ChannelFundingFromStep(last, point.Index, allocation.Amount)
		if err != nil {
			return nil, err
		}
		if _, err := rgb11wallet.ValidateChannelFunding(ctx, funding, p.evidence, nativeproof.Current, GetChainParam().Name); err != nil {
			return nil, err
		}
		utxo, err := p.evidence.GetUTXO(allocation.OutPoint)
		if err != nil || utxo == nil || utxo.Value != funding.Value || !bytes.Equal(utxo.PkScript, walletScript) {
			return nil, fmt.Errorf("RGB11 settlement current carrier changed")
		}
		binding, err := p.rgb11CarrierBinding(allocation, utxo)
		if err != nil {
			return nil, err
		}
		// Exact P2TR matching above deliberately avoids the wider generic
		// ownsRGB11Carrier path, which also recognizes private channels.
		owned = append(owned, ownedAllocation{allocation, utxo, binding})
		needed = append(needed, allocation)
	}
	if onlyRecipient != "" && len(owned) != 1 {
		return nil, fmt.Errorf("expected exactly one verified RGB11 splice recipient allocation")
	}
	projectionReceipt, err := rgb11wallet.SelectHistoricalValidationReceipt(history, existing, needed)
	if err != nil {
		return nil, err
	}
	projectionRecords := local.Records
	if existing != nil {
		oldHash, err := existing.Hash()
		if err != nil {
			return nil, err
		}
		newHash, err := projectionReceipt.Hash()
		if err != nil {
			return nil, err
		}
		if oldHash != newHash {
			projectionRecords, err = rgb11wallet.RebindValidatedConsignmentReceiptSnapshot(projectionRecords, existing, projectionReceipt)
			if err != nil {
				return nil, err
			}
		}
	}
	receiptHash, err := projectionReceipt.Hash()
	if err != nil {
		return nil, err
	}
	var replacements []rgb11wallet.ProjectionReplacement
	for _, item := range owned {
		allocation := item.allocation
		if previous := byPoint[allocation.OutPoint]; previous != nil {
			// Managed sends can already own this exact Opout under their
			// original object hash. Keep that recovery identity immutable;
			// the complete public object is added separately below.
			retained := receipts[previous.ConsignmentHash]
			if retained == nil || retained.ContractID != history.MaterialReceipt.ContractID || retained.SchemaID != history.MaterialReceipt.SchemaID {
				return nil, rgb11wallet.ErrValidationReceipt
			}
			hash, err := retained.Hash()
			output := previousOutputs[allocation.OutPoint]
			if err != nil || hash != previous.ValidationHash || previous.WitnessTxID != tx.TxID() ||
				!sameRGB11CarrierBinding(previous.CarrierBinding, item.binding) || output == nil ||
				output.Value() != item.utxo.Value || !bytes.Equal(output.OutValue.PkScript, item.utxo.PkScript) ||
				!rgb11ProofMatchesHistoricalReceipt(previous, retained, output, history) {
				return nil, fmt.Errorf("existing private settlement projection differs from independently validated history")
			}
			continue
		}
		commitment := consensus.TaggedHash(consensus.SecretSealCommitmentTag, allocation.SealDisclosure)
		proof := &rgb11wallet.AllocationProof{OutPoint: allocation.OutPoint, AssetName: allocation.AssetName,
			OperationID: allocation.OperationID, AssignmentType: allocation.AssignmentType, AssignmentIndex: allocation.AssignmentIndex,
			StateClass: allocation.StateClass, StateData: append([]byte(nil), allocation.StateData...),
			SealCommitment: hex.EncodeToString(commitment[:]), SealDisclosure: append([]byte(nil), allocation.SealDisclosure...),
			ConsignmentHash: projectionReceipt.ConsignmentHash, ValidationHash: receiptHash,
			WitnessTxID: tx.TxID(), Status: "valid", CarrierBinding: item.binding, Confirmations: item.utxo.Confirmations}
		output := indexer.NewTxOutput(item.utxo.Value)
		output.OutPointStr, output.OutValue.PkScript = allocation.OutPoint, append([]byte(nil), item.utxo.PkScript...)
		replacements = append(replacements, rgb11wallet.ProjectionReplacement{Output: output,
			Asset: &indexer.AssetInfo{Name: allocation.AssetName, Amount: *allocation.Amount.Clone(), BindingSat: 0}, Proof: proof})
	}
	projectionRecords, err = rgb11wallet.AddValidatedConsignmentProjectionSnapshot(projectionRecords, material, projectionReceipt, replacements)
	if err != nil {
		return nil, err
	}
	contractFile, _, err := rgb11ContractFromValidatedHistory(material, projectionReceipt.ContractID)
	if err != nil {
		return nil, err
	}
	projectionRecords, err = rgb11wallet.AddContractObjectSnapshotReference(projectionRecords, projectionReceipt.ContractID, contractFile)
	if err != nil {
		return nil, err
	}
	// Reconcile only locally projected ancestors whose exact Bitcoin spend
	// is observed. Keep their immutable objects and receipts for recovery.
	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(projectionRecords)
	if err != nil {
		return nil, err
	}
	consumers := make(map[string]string)
	for _, step := range pkg.Steps {
		witness, err := decodeRGB11BroadcastTx(step.Tx)
		if err != nil {
			return nil, err
		}
		witnessID := witness.TxID()
		for _, source := range step.Sources {
			consumers[source.OutPoint] = witnessID
		}
	}
	var updates []rgb11wallet.SnapshotProofUpdate
	for _, proof := range proofs {
		expected := consumers[proof.OutPoint]
		if expected == "" {
			continue
		}
		outspend, err := p.evidence.GetOutspend(proof.OutPoint)
		if err != nil || outspend == nil || !outspend.Spent || outspend.SpendingTx != "" && outspend.SpendingTx != expected {
			return nil, fmt.Errorf("RGB11 consumed source is not independently observed")
		}
		var observed bool
		if outspend.SpendingTx == "" {
			// Core omits confirmed spender IDs. Verify the package's exact consumer.
			_, observed = verifyRGB11ExpectedSpend(p.evidence, proof.OutPoint, expected)
		} else {
			observed = rgb11KnownObservedChannelSpend(p.evidence, proof.OutPoint, expected)
		}
		if !observed {
			return nil, fmt.Errorf("RGB11 consumed source is not independently observed")
		}
		updates = append(updates, rgb11wallet.SnapshotProofUpdate{OutPoint: proof.OutPoint, AssetName: proof.AssetName,
			Status: "spending", Confirmations: proof.Confirmations})
	}
	if len(updates) != 0 {
		projectionRecords, err = rgb11wallet.UpdateProjectionSnapshotProofs(projectionRecords, updates)
		if err != nil {
			return nil, err
		}
	}
	projectionRecords, err = local.Merge(projectionRecords)
	if err != nil {
		return nil, err
	}
	candidate := *current
	candidate.ProjectionRecords = projectionRecords
	changed := !sameRGB11ProjectionRecords(current.ProjectionRecords, projectionRecords)
	if !changed && onlyRecipient != "" && len(owned) == 1 {
		if _, err := p.publishObservedSpliceReceipt(ctx, current, byPoint[onlyRecipient], tx, owned[0].utxo.Confirmations); err != nil {
			return nil, rgb11ProjectionPublicationError(err)
		}
	}
	if changed {
		if _, fromBlock := p.evidence.(*spliceBlockEvidence); fromBlock {
			if len(owned) != 1 || onlyRecipient == "" || owned[0].allocation.OutPoint != onlyRecipient {
				return nil, ErrRGB11Inconsistent
			}
			if err := p.publishSpliceBlockReceipt(ctx, current, &candidate, projectionReceipt, contractFile,
				&owned[0].allocation, owned[0].utxo.Confirmations, local.Faults); err != nil {
				return nil, rgb11ProjectionPublicationError(err)
			}
		} else if _, err := p.applyRGB11CandidateSnapshot(ctx, current, &candidate); err != nil {
			return nil, rgb11ProjectionPublicationError(err)
		}
		p.accountManagementOwner().NotifyAccountChanged()
	} else if facts, ok := p.evidence.(*rgb11CandidateEvidence); ok && facts.spliceIn != nil {
		// A retry can leave the projection unchanged while STP still advances.
		if err := facts.checkSpliceInBranch(); err != nil {
			return nil, err
		}
	}
	return &RGB11ImportResult{ContractID: container.ContractID, SchemaID: container.SchemaID,
		AssetName: last.Sources[0].AssetName, Receipt: projectionReceipt, Projected: len(replacements)}, nil
}

func rgb11KnownObservedChannelSpend(evidence rgb11wallet.BitcoinEvidenceProvider, point, txid string) bool {
	if evidence == nil || txid == "" {
		return false
	}
	status, err := evidence.GetTxStatus(txid)
	if err != nil || status == nil || status.TxID != txid || (!status.Confirmed && !status.InMempool) {
		return false
	}
	raw, err := evidence.GetRawTx(txid)
	if err != nil {
		return false
	}
	tx := new(wire.MsgTx)
	reader := bytes.NewReader(raw)
	if tx.Deserialize(reader) != nil || reader.Len() != 0 || tx.TxID() != txid {
		return false
	}
	matches := 0
	for _, input := range tx.TxIn {
		if input.PreviousOutPoint.String() == point {
			matches++
		}
	}
	return matches == 1
}
