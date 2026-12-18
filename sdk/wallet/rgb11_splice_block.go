package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type spliceBlockOutput struct {
	point string
	tx    *wire.MsgTx
}

// Match only outpoints already protected by the recipient's existing claim.
// The same downloaded block supplies the full transaction and commitment.
func spliceOutputsInBlock(block *btcutil.Block, targets map[string]struct{}) ([]spliceBlockOutput, error) {
	if block == nil || len(targets) == 0 {
		return nil, nil
	}
	byTx := make(map[chainhash.Hash][]wire.OutPoint)
	for target := range targets {
		point, err := wire.NewOutPointFromString(target)
		if err == nil && point.String() == target {
			byTx[point.Hash] = append(byTx[point.Hash], *point)
		}
	}
	var observed []spliceBlockOutput
	txs := block.Transactions()
	for _, tx := range txs {
		for _, out := range byTx[*tx.Hash()] {
			if uint64(out.Index) >= uint64(len(tx.MsgTx().TxOut)) || !tx.MsgTx().HasWitness() {
				return nil, fmt.Errorf("missing full witness for exact L1 splice output %s", out)
			}
			observed = append(observed, spliceBlockOutput{point: out.String(), tx: tx.MsgTx()})
		}
	}
	if len(observed) == 0 {
		return nil, nil
	}
	if len(txs) == 0 || !blockchain.IsCoinBase(txs[0]) ||
		VerifyL1BlockTransactions(block) != nil || blockchain.ValidateWitnessCommitment(block) != nil {
		return nil, fmt.Errorf("invalid full witness commitment for exact L1 splice output in %s", block.Hash())
	}
	return observed, nil
}

// The normal route already persisted a fully signed transaction. A partial,
// unrelated, lost-ACK, or corrupt reservation cannot supply this authority.
func (p *Manager) signedSpliceOrigin(record *rgb11SpliceRecipient) (*wire.MsgTx, error) {
	origin, err := p.readSignedSpliceOrigin(record)
	if err != nil || origin == nil {
		return nil, err
	}
	return origin.SplicingTx, nil
}

func (p *Manager) readSignedSpliceOrigin(record *rgb11SpliceRecipient) (*SplicingDataInDB, error) {
	if record.OriginReservation <= 0 {
		return nil, nil
	}
	encoded, err := p.db.Read([]byte(GetResvKey(RESV_TYPE_SPLICING, record.OriginReservation)))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var origin SplicingDataInDB
	if DecodeFromBytes(encoded, &origin) != nil || origin.Id != record.OriginReservation ||
		origin.ChannelId != record.Channel || !origin.IsInitiator || !origin.AssetRecipientBound ||
		origin.DestAddr != record.Address || !bytes.Equal(origin.AssetProofs[rgb11wallet.Protocol], record.Package) ||
		origin.SplicingTx == nil || !origin.SplicingTx.HasWitness() {
		return nil, ErrRGB11AssetPreservation
	}
	switch origin.GetStatus() {
	case RS_SPLICINGOUT_STARTED, RS_SPLICINGOUT_ANCHOR_BROADCASTED, RS_SPLICINGOUT_ANCHOR_CONFIRMED, RS_SPLICINGOUT_BROADCASTED, RS_CLOSED:
	default:
		return nil, ErrRGB11AssetPreservation
	}
	if _, err := record.validate(origin.SplicingTx); err != nil {
		return nil, err
	}
	return &origin, nil
}

// A local proof-only view for the observed recipient. Nothing can fall
// through to a provider or treat a different output as currently known.
type spliceBlockEvidence struct {
	rgb11wallet.BitcoinEvidenceProvider
	output *rgb11wallet.BitcoinUTXO
	tx     *wire.MsgTx
}

func (e *spliceBlockEvidence) GetUTXO(point string) (*rgb11wallet.BitcoinUTXO, error) {
	if point == e.output.OutPoint {
		return cloneRGB11UTXO(e.output), nil
	}
	return e.BitcoinEvidenceProvider.GetUTXO(point)
}

func (e *spliceBlockEvidence) GetOutspend(point string) (*rgb11wallet.BitcoinOutspend, error) {
	if point == e.output.OutPoint {
		return &rgb11wallet.BitcoinOutspend{}, nil // exact local Locker checked after the accepted block
	}
	for i, input := range e.tx.TxIn {
		if input.PreviousOutPoint.String() == point {
			return &rgb11wallet.BitcoinOutspend{Spent: true, SpendingTx: e.tx.TxID(), Vin: uint32(i)}, nil
		}
	}
	return e.BitcoinEvidenceProvider.GetOutspend(point)
}

func (p *Manager) applySpliceBlockOutputs(ctx context.Context, point l1CarrierPoint, epoch uint64, seen []spliceBlockOutput) {
	for _, output := range seen {
		if ctx.Err() != nil {
			return
		}
		if err := p.applySpliceBlockOutput(ctx, point, epoch, output); err != nil && ctx.Err() == nil {
			// The block still ACKs: missing or damaged evidence belongs to
			// this receipt, not to all other assets in the accepted block.
			Log.Warningf("local splice receipt %s: %v", output.point, err)
		}
	}
}

func (p *Manager) applySpliceBlockOutput(ctx context.Context, point l1CarrierPoint, epoch uint64, observed spliceBlockOutput) error {
	key := rgb11SpliceRecipientKey(observed.point)
	raw, err := p.db.Read(key)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	record, err := readRGB11SpliceRecipient(key, raw)
	if err != nil {
		return err
	}
	signed, err := p.signedSpliceOrigin(record)
	if err != nil || signed == nil {
		return err // no original signed record: never infer authorization here
	}
	if !equalSTPBitcoinTx(signed, observed.tx) {
		return ErrRGB11AssetPreservation
	}
	pkg, err := record.validate(signed)
	if err != nil {
		return err
	}
	scope, err := p.rgb11SpliceRecipientManager(record)
	if err != nil {
		return err
	}
	if err := p.requireSpliceBlockCustody(key, observed.point); err != nil {
		return err
	}
	mined := rgb11wallet.BitcoinTxStatus{
		TxID: signed.TxID(), Confirmed: true, Confirmations: 1, BlockHeight: point.Height, BlockHash: point.Hash,
	}
	evidence, err := p.acceptedSpliceEvidence(record, signed, mined, point)
	if err != nil {
		return err
	}
	scope.evidence = &spliceBlockEvidence{BitcoinEvidenceProvider: evidence, tx: signed,
		output: &rgb11wallet.BitcoinUTXO{OutPoint: record.Point, Value: record.Value, PkScript: bytes.Clone(record.Script), Confirmations: 1}}
	local := newRGB11CandidateEvidence(scope.evidence)
	local.statuses[mined.TxID] = &mined
	guard := &rgb11RecoveryFrontier{epoch: epoch, observation: point, requireExactTip: true,
		requireMined: &point, minedRecipientPoint: record.Point, minedWitness: signed.WitnessHash().String(),
		spliceEvidence: local}
	ctx = context.WithValue(ctx, rgb11SpliceRecipientFrontierKey{}, guard)
	_, err = runRGB11ManagedOperationWithManager(p, ctx, rgb11ManagedOperationReconcile,
		func() (*rgb11Manager, error) { return scope, nil },
		func(manager *rgb11Manager) (bool, error) {
			if _, err := manager.importObservedRGB11ChannelTransferAttempt(ctx, signed, pkg, record.Point); err != nil {
				return false, err
			}
			return true, p.completeRGB11SpliceRecipient(manager, record, raw, signed, guard)
		})
	return err
}

func (p *Manager) acceptedSpliceEvidence(record *rgb11SpliceRecipient, tx *wire.MsgTx,
	status rgb11wallet.BitcoinTxStatus, tip l1CarrierPoint) (*stpRGBEvidenceView, error) {
	facts := newSTPRGBReservationEvidence()
	facts.channelID, facts.channel, facts.manager = record.Channel, p.GetChannel(record.Channel), p
	facts.archiveGeneration, facts.archiveBound = p.stpArchive.generation.Load(), true
	var encoded bytes.Buffer
	if err := tx.Serialize(&encoded); err != nil {
		return nil, err
	}
	witness := &stpRGBPaymentWitness{Tx: encoded.Bytes(), Mined: status}
	if !witness.install(facts, tx.TxID()) {
		return nil, ErrRGB11AssetPreservation
	}
	facts.tip = &rgb11wallet.BitcoinTip{Height: tip.Height, BlockHash: tip.Hash}
	if err := p.prepareAcceptedSTPMaterial(facts, nil, [][]byte{record.Package}, nil); err != nil {
		return nil, err
	}
	view := facts.useView()
	if !p.IsServerMode() {
		// Prepared history can use embedded transactions. Load the channel's
		// archived mined witnesses so strict settlement can check them. The
		// strict validator decides which missing witnesses block settlement.
		missing := p.loadSTPChannelWitnesses(facts, facts.localHistory)
		if err := p.loadSettledSpliceHistory(facts, missing); err != nil {
			return nil, err
		}
		if err := view.complete(); err != nil {
			return nil, err
		}
	}
	return view, nil
}

func (p *Manager) requireSpliceBlockCustody(key []byte, point string) error {
	locker := p.utxoLockerL1
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return err
	}
	if _, own := locker.protectedSources[string(key)][point]; !own || locker.confirmedL1InputSpent(point) {
		return fmt.Errorf("%w: splice recipient is missing custody or already spent", ErrRGB11AssetPreservation)
	}
	return nil
}

// Only the output authenticated by the original accepted block was observed
// in this operation. Don't send it through the generic scope-wide refresh.
func (p *rgb11Manager) publishSpliceBlockReceipt(ctx context.Context, before, candidate *RGB11WalletSnapshot,
	receipt *rgb11wallet.ValidationReceipt, contract []byte, allocation *rgb11wallet.ValidatedAllocation,
	confirmations int64, faults []rgb11wallet.ProofFault) error {
	badge, _ := ctx.Value(rgb11SpliceRecipientFrontierKey{}).(*rgb11RecoveryFrontier)
	if badge == nil || badge.requireMined == nil || allocation == nil ||
		badge.minedRecipientPoint != allocation.OutPoint || confirmations <= 0 {
		return ErrRGB11Inconsistent
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(candidate.ProjectionRecords)
	if err != nil {
		return err
	}
	point := allocation.OutPoint
	reason := sdkcommon.UtxoLockRGBPending
	proof := &rgb11wallet.AllocationProof{OutPoint: point, AssetName: allocation.AssetName, Status: "valid", Confirmations: confirmations}
	if !rgb11ReservedInputOutpoints(transfers)[point] &&
		rgb11ProofIsAvailable(proof, rgb11ProofConfirmationRequirements(transfers)) {
		reason = sdkcommon.UtxoLockRGB
	}
	reasons := map[string]string{point: reason}
	plan := rgb11LockPlan{Reasons: reasons, LocalObservation: true, spliceUnspent: map[string]bool{point: true}}
	if evidence, ok := p.evidence.(*spliceBlockEvidence); ok && evidence.output != nil && evidence.output.OutPoint == point &&
		reason == sdkcommon.UtxoLockRGB && evidence.output.Value > 0 {
		plan.firstLockValues = map[string]int64{point: evidence.output.Value}
	}
	resolved := &rgb11ResolvedRecoveryProjection{snapshot: candidate, recoveryEpoch: badge.epoch,
		spendObservation: badge.observation, lockReasons: reasons, preserveFaults: true, faults: faults}
	ctx, err = p.pinRGB11RecoverySpends(ctx, before, resolved, &plan, nil)
	if err != nil {
		return err
	}

	// Preserve the normal publication of verified local metadata for this
	// contract, without reopening unrelated asset or ticker evidence.
	var infos []*indexer.TickerInfo
	if p.Manager.getTickerInfo(&allocation.AssetName) == nil {
		metadata, err := coreconsignment.Decode(contract)
		if err != nil {
			return err
		}
		info, err := rgb11TickerInfoFromValidatedContract(metadata, receipt)
		if err != nil || info == nil || info.AssetName != allocation.AssetName {
			return ErrRGB11Inconsistent
		}
		info, err = p.withRGB11NamingOriginFromRaw(info, contract)
		if err != nil {
			return err
		}
		infos = []*indexer.TickerInfo{info}
	}
	check := ctx.Err
	if !p.accountManagementOwner().IsServerMode() && badge.spliceEvidence != nil {
		check = func() error { return badge.checkClientSpliceTip(ctx) }
	}
	return p.importRGB11ReservationSnapshotWithMutation(ctx, candidate, infos, reasons, &plan,
		check, before, true, resolved, nil)
}

func (guard *rgb11RecoveryFrontier) checkClientSpliceTip(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source, ok := guard.spliceEvidence.BitcoinEvidenceProvider.(*indexerBitcoinEvidenceProvider)
	if !ok || !guard.observation.valid() {
		return recoverySpendBranchError(guard)
	}
	hash, err := source.blockHashAt(guard.observation.Height)
	if err != nil || hash != guard.observation.Hash {
		return recoverySpendBranchError(guard)
	}
	return nil
}
