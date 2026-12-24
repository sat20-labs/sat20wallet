package wallet

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Reuse the fork's signed-splice lookup. A completed private input's proof
// names its producer, not the splice that consumed it. The existing spend
// height selects work only; the original chain and receipt checks still apply.
func (p *Manager) bindRGBSpends(scope *rgb11Manager, selected map[string]bool,
	retired map[string]int64, result *rgbWitnessSet) ([]string, error) {
	account := scope.scopeAccount()
	result.inputs = make(map[string][]rgbSignedInput)
	result.witnesses = make(map[string][]byte)
	if account.Wallet == nil {
		return nil, ErrRGB11WalletLocked
	}
	walletID := account.Wallet.GetWalletId()
	if walletID.Id != account.WalletID || walletID.SubAccountId != account.AccountIndex {
		return nil, ErrRGB11OperationScopeChanged
	}
	var points []string
	retiredPoints := rgbRetiredPoints(retired)
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_RESV + RESV_TYPE_SPLICING + "-")
	err := p.db.BatchRead(prefix, false, func(key, raw []byte) error {
		var saved SplicingDataInDB
		if DecodeFromBytes(raw, &saved) != nil || string(key) != GetResvKey(RESV_TYPE_SPLICING, saved.Id) ||
			!saved.IsInitiator || !saved.NeedSendSplicingTx || saved.WalletId != walletID ||
			saved.AssetName == nil || saved.AssetName.Protocol != rgb11wallet.Protocol ||
			saved.SplicingTx == nil || !saved.SplicingTx.HasWitness() {
			return nil
		}
		switch saved.Status {
		case RS_SPLICINGIN_STARTED, RS_SPLICINGIN_BROADCASTED, RS_SPLICINGIN_CONFIRMED,
			RS_SPLICINGIN_ANCHOR_BROADCASTED, RS_SPLICINGIN_ANCHOR_CONFIRMED, RS_CLOSED:
		default:
			return nil
		}
		id := saved.SplicingTx.TxID()
		if !slices.ContainsFunc(saved.SplicingTx.TxIn, func(in *wire.TxIn) bool {
			if in == nil {
				return false
			}
			point := in.PreviousOutPoint.String()
			_, included := selected[point]
			return included || retiredPoints[point]
		}) {
			return nil
		}
		var signed bytes.Buffer
		if err := saved.SplicingTx.Serialize(&signed); err != nil {
			return nil
		}
		var origin *stpRGBPaymentWitness
		var originErr error
		originRead := false
		readOrigin := func() {
			if !originRead {
				origin, originErr = p.archivedSpliceSource(account, &saved, signed.Bytes())
				originRead = true
			}
		}
		// A malformed package cannot hide an already identified private
		// deposit. Identify it from the exact old inclusion and its VIN,
		// never from a bare retired height or an unconfirmed attempt.
		unaccounted := make(map[string]int64)
		if len(retired) != 0 && saved.DestAddr == "" {
			for _, in := range saved.SplicingTx.TxIn {
				if in != nil {
					point := in.PreviousOutPoint.String()
					if height := retired["proof-"+point+"-"+saved.AssetName.AssetName.String()]; height > 0 {
						unaccounted[point] = height
					}
				}
			}
		}
		holdKnown := func() error {
			if len(unaccounted) != 0 {
				readOrigin()
				for _, height := range unaccounted {
					if result.provesOldSpliceSpend(origin, height) {
						return errL1BranchRecoveryInProgress
					}
				}
			}
			return nil
		}
		pkg, err := rgb11wallet.DecodeChannelPackage(saved.AssetProofs[rgb11wallet.Protocol])
		if err != nil || pkg == nil || len(pkg.Steps) != 1 {
			return holdKnown()
		}
		step := pkg.Steps[0]
		planned, err := decodeRGB11BroadcastTx(step.Tx)
		if err != nil || step.Context.Operation != string(STPOpSpliceIn) || step.Context.ChannelID != saved.ChannelId ||
			step.Context.Entropy != saved.AssetEntropy || step.Context.BitcoinNetwork != GetChainParam().Name ||
			!sameRGB11UnsignedTx(planned, saved.SplicingTx) {
			return holdKnown()
		}
		if previous, seen := result.witnesses[id]; !seen {
			result.witnesses[id] = signed.Bytes()
		} else if !bytes.Equal(previous, signed.Bytes()) {
			result.witnesses[id] = nil // conflicting local signing records cannot authorize a projection
		}
		for _, source := range step.Sources {
			if source.AssetName != saved.AssetName.AssetName {
				continue
			}
			current, included := selected[source.OutPoint]
			height := retired["proof-"+source.OutPoint+"-"+source.AssetName.String()]
			if !included && height == 0 {
				continue
			}
			matches := 0
			for _, vin := range saved.SplicingTx.TxIn {
				if vin != nil && vin.PreviousOutPoint.String() == source.OutPoint {
					matches++
				}
			}
			if matches != 1 {
				continue
			}
			if !current && height > 0 {
				readOrigin()
				if originErr != nil {
					return originErr
				}
				if origin == nil {
					continue // known public channel is outside this repair
				}
				if !result.provesOldSpliceSpend(origin, height) {
					return errL1BranchRecoveryInProgress
				}
				points = append(points, source.OutPoint)
			}
			delete(unaccounted, source.OutPoint)
			root, err := scope.ownSpliceRoot(source)
			if err != nil {
				return err
			}
			result.inputs[source.OutPoint] = append(result.inputs[source.OutPoint], rgbSignedInput{source.AssetName, root.receipt, id})
		}
		return holdKnown()
	})
	if err != nil {
		return nil, err
	}
	for point, tx := range result.committed {
		if len(result.witnesses[tx]) == 0 || !slices.ContainsFunc(result.inputs[point], func(input rgbSignedInput) bool {
			return input.txid == tx
		}) {
			return nil, errL1BranchRecoveryInProgress
		}
	}
	return points, nil
}

// The signed, archived witness establishes the old spend. The current
// transaction and its exact VIN still have to match before publication.
func (s *rgbWitnessSet) provesOldSpliceSpend(origin *stpRGBPaymentWitness, height int64) bool {
	return origin != nil && s.before != nil && origin.Mined.BlockHeight == height &&
		origin.Mined.BlockHash != "" && (height < s.before.Tip.Height ||
		height == s.before.Tip.Height && origin.Mined.BlockHash == s.before.Tip.Hash)
}

// Only matching an owned private channel and its already archived exact
// witness adds a historical source. Neither lookup certifies current L1.
func (owner *Manager) archivedSpliceSource(account localRGB11Account, saved *SplicingDataInDB, signed []byte) (*stpRGBPaymentWitness, error) {
	// Exact primary or backup header only. Do not hydrate or repair the
	// channel, nor take a channel business lock in fork selection.
	raw, err := owner.db.Read([]byte(GetChannelKey(saved.ChannelId)))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		raw, err = owner.db.Read([]byte(GetChannelBackupKey(saved.ChannelId)))
	}
	if err != nil {
		return nil, errL1BranchRecoveryInProgress
	}
	var stored ChannelInDB
	if body, ok := bytes.CutPrefix(raw, []byte(rgbSTPChannelDiskMagic)); ok {
		disk, err := decodeRGBChanEnvelope(body)
		if err != nil {
			return nil, errL1BranchRecoveryInProgress
		}
		stored = *disk.Channel
	} else if DecodeFromBytes(raw, &stored) != nil {
		return nil, errL1BranchRecoveryInProgress
	}
	if stored.ChannelId != saved.ChannelId || stored.LocalWalletId != saved.WalletId.Id ||
		stored.LocalChanCfg.WalletId != saved.WalletId.SubAccountId || stored.LocalChanCfg.PaymentKey == nil ||
		!stored.LocalChanCfg.PaymentKey.IsEqual(account.Wallet.GetPaymentPubKey()) {
		return nil, errL1BranchRecoveryInProgress
	}
	if !stored.IsPrivateChannel() {
		return nil, nil
	}
	id := saved.SplicingTx.TxID()
	witness := owner.storedSTPRGBPaymentWitness(&stpRGBReservationEvidence{channelID: saved.ChannelId}, id)
	if !witness.valid(id) || !bytes.Equal(witness.Tx, signed) {
		return nil, errL1BranchRecoveryInProgress
	}
	return witness, nil
}

func (p *rgb11Manager) refreshClientSpliceAnchor(ctx context.Context, point RGB11L1ChainPoint,
	hashAt func(int64) (string, error), proof *rgb11wallet.AllocationProof, archive *rgb11SpliceRecipientCompletion) (bool, error) {
	source, ok := p.evidence.(*indexerBitcoinEvidenceProvider)
	if !ok || source.client == nil {
		return false, errSpliceRemineUnverified
	}
	owner := p.accountManagementOwner()
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(proof.OutPoint), archive.Receipt)
	if err != nil || record.Scope.ID() != p.Manager.localAccountScopeForWallet(p.scopeAccount().Wallet).ID() || record.Asset != proof.AssetName {
		return false, ErrRGB11AssetPreservation
	}
	witness, err := decodeRGB11BroadcastTx(archive.Witness)
	if err != nil || !witness.HasWitness() {
		return false, ErrRGB11AssetPreservation
	}
	tip := &bitcoinMonitorTip{point: point, hashAt: hashAt, source: source.client, blockAt: source.client.GetBlock}
	facts := &clientSpliceFacts{archive: archive}
	if paired := rgb11TrackedCandidateFacts(ctx); paired != nil && paired.pairedTx {
		id := witness.TxID()
		status, raw := paired.statuses[id], paired.rawTxs[id]
		if status == nil || !status.Confirmed || len(raw) == 0 {
			return false, errSpliceRemineUnverified
		}
		facts.observed = &rgb11AccountWitnessEvidence{raw: raw, confirmations: status.Confirmations,
			block: l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}}
	}
	return owner.observeRGB11SpliceRecipient(ctx, tip, record, archive.Receipt, witness, facts)
}

// Only the STP owner reads the business archives. These lookups neither
// authorize a transaction nor advance a channel or contract.
func (owner *Manager) signedHistory(p *rgb11Manager, contract string, proof *rgb11wallet.AllocationProof, out *indexer.TxOutput) (*rgbSignedHistory, error) {
	if !owner.IsServerMode() || !txscript.IsPayToWitnessScriptHash(out.OutValue.PkScript) {
		return nil, nil
	}
	channel, err := GetP2WSHaddressFromScript(out.OutValue.PkScript)
	if err != nil {
		return nil, err
	}
	return p.rgbPoolSpend(channel, contract, proof)
}

// The wallet owns receipt verification and the changes staged with the
// existing atomic publication. The RGB resolver only carries the result.
type rgbReceiptUpdates map[string]rgbSpliceReanchor

func (owner *Manager) checkRGBWitness(ctx context.Context, p *rgb11Manager, proof *rgb11wallet.AllocationProof,
	rawTx []byte, status *rgb11wallet.BitcoinTxStatus, wtx string, updates *rgbReceiptUpdates) error {
	archive, err := p.matchArchivedSpliceWitness(proof, rawTx, status)
	if err != nil || archive == nil {
		return err
	}
	branch, _ := ctx.Value(rgb11ForkCommitKey{}).(*rgb11ForkCommit)
	if !status.Confirmed {
		if branch != nil {
			return errSpliceRemineUnverified
		}
		return nil
	}
	mined := l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}
	if !mined.valid() || mined.Height <= 0 {
		return errSpliceRemineUnverified
	}
	change := rgbSpliceReanchor{archive: archive, mined: mined, witness: wtx}
	change.core, _ = ctx.Value(rgb11SpliceRecipientFrontierKey{}).(*rgb11RecoveryFrontier)
	if branch != nil && branch.cold == nil && mined != archive.Mined {
		return &rgbMovedReceipt{proof: proof, archive: archive, facts: rgb11TrackedCandidateFacts(ctx)}
	}
	matched, err := p.matchSpliceRemine(proof.OutPoint, change)
	if !matched || err != nil {
		return err
	}
	if *updates == nil {
		*updates = make(rgbReceiptUpdates)
	}
	(*updates)[proof.OutPoint] = change
	return nil
}

func (owner *Manager) transferKey(row *rgb11wallet.PendingTransfer) string {
	if row.ChannelSend == nil || row.State.Direction != "send" {
		return ""
	}
	key, _ := rgb11WithdrawalRequestIdentity(row.ChannelSend.MoreData)
	return key
}

type rgb11PrivateSpliceSpendKey struct{}

// Reuse the normal scoped fork index after the exact original wallet splice
// and its carrier marker actually committed. This callback does no I/O.
func (p *rgb11Manager) committedRGB11PrivateSplice(ctx context.Context, local *rgb11ResolvedRecoveryProjection,
	plan *rgb11LockPlan) *rgbSpendBlock {
	splice, _ := ctx.Value(rgb11PrivateSpliceSpendKey{}).(*rgb11SpliceInEvidence)
	if splice == nil || len(local.clientSpends) == 0 || len(plan.ConfirmedMarkers) == 0 {
		return nil
	}
	locker := p.Manager.utxoLockerL1
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	var spend *rgbSpendBlock
	for point := range splice.sources {
		at := local.clientSpends[point]
		if !at.valid() || plan.ConfirmedMarkers[point] != at.Height || locker.confirmedCarrierSpends[point] != at.Height {
			continue
		}
		if spend == nil {
			spend = &rgbSpendBlock{block: at, consumers: make(map[string]string)}
		}
		if spend.block == at {
			spend.consumers[point] = splice.txid
		}
	}
	return spend
}

// A changed inclusion requires the receipt owner to verify the full witness.
// Return the existing observations, without updating storage inside validation.
type rgbMovedReceipt struct {
	proof   *rgb11wallet.AllocationProof
	archive *rgb11SpliceRecipientCompletion
	facts   *rgb11CandidateEvidence
}

func (*rgbMovedReceipt) Error() string { return "RGB receipt moved to another block" }
