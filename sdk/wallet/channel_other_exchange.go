package wallet

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

// The candidate is built locally: only a real dependent child (or a proof
// obligation) requires the recovery-only round before authorizing its parent.
func needsRecoveryExchange(_ *Channel, commitment *ChannelCommitment) bool {
	if commitment == nil {
		return false
	}
	// Historical inventory can still be needed for local recovery, but is
	// not a reason to ask the peer to sign a nonexistent current dependency.
	return len(commitment.AssetProofs) != 0 || len(commitment.RecoveryProofs) != 0 ||
		len(commitment.Others) != 0 || commitment.hasAuxiliaryAssetRecovery()
}

func stpOtherTransactions(other *CommitmentTx) ([]*wire.MsgTx, error) {
	if other == nil || other.CommitTx == nil {
		return nil, fmt.Errorf("missing channel other-sweep transaction")
	}
	txs := append(append([]*wire.MsgTx{}, other.PrevTxs...), other.CommitTx)
	return append(txs, other.NextTxs...), nil
}

// Persist the verified sweeps and the existing journal in the same batch.
func (p *Manager) publishSTPSweeps(channel *Channel, updated []*CommitmentTx,
	prepare func(*Channel) ([]byte, []byte, error), view stpAssetEvidenceView, extraStage ...func(indexer.WriteBatch) error) error {
	commitment := channel.RemoteCommitment
	candidate, _, err := p.stpFundingValidationContext(channel, nil, view)
	if err != nil {
		return err
	}
	remote := *commitment
	remote.Others = updated
	candidate.RemoteCommitment = &remote
	var remoteRecord, localRecord stpCommitmentRecord
	remoteKey, remoteValue, err := p.prepareCommitWrite(candidate, &remote, "remote", view, nil, stpCommitWriteOption{record: &remoteRecord})
	if err != nil {
		return err
	}
	var extraKey, extraValue []byte
	if prepare != nil {
		extraKey, extraValue, err = prepare(candidate)
		if err != nil {
			return err
		}
	}
	var localKey, localValue []byte
	// A local revocation can precede the peer's reply. Refresh its recovery
	// snapshot only if it already describes this exact local candidate; the
	// signed local obligation and the released-secret marker remain unchanged.
	if len(remoteKey) != 0 || len(extraKey) != 0 {
		raw, err := p.db.Read(stpCommitmentKey(candidate, "local"))
		if err == nil {
			var stored stpCommitmentRecord
			if err := decodeSTPJournal(p.db, raw, &stored); err != nil {
				return err
			}
			if equalSTPCommitmentPackage(stored.Commitment, candidate.LocalCommitment) {
				// Matching transaction bytes alone are insufficient: the role,
				// funding inventory, entropy and signed deanchor must also be
				// the exact obligation whose snapshot is being refreshed.
				if err := verifyCommitmentMeta(candidate, candidate.LocalCommitment, &stored); err != nil {
					return err
				}
				localKey, localValue, err = p.prepareCommitWrite(candidate, candidate.LocalCommitment, "local", view, &stored, stpCommitWriteOption{record: &localRecord})
				if err != nil {
					return err
				}
			}
		} else if !errors.Is(err, indexer.ErrKeyNotFound) {
			return err
		}
	}
	if err := completeSTPAssetView(view); err != nil {
		return err
	}
	if len(remoteKey) != 0 || len(extraKey) != 0 {
		// Recovery loads the local journal's channel snapshot. Publishing the
		// remote journal alone would strand its complete sweep signatures if
		// a crash occurred before that local snapshot was refreshed.
		batch, err := NewAtomicWriteBatch(p.db)
		if err != nil {
			return err
		}
		defer batch.Close()
		if len(remoteKey) != 0 {
			if err := batch.Put(remoteKey, remoteValue); err != nil {
				return err
			}
			if err := stageRGBSTPRecovery(p.db, batch, &remoteRecord); err != nil {
				return err
			}
		}
		if len(localKey) != 0 {
			if err := batch.Put(localKey, localValue); err != nil {
				return err
			}
			if err := stageRGBSTPRecovery(p.db, batch, &localRecord); err != nil {
				return err
			}
		}
		if len(extraKey) != 0 {
			if err := batch.Put(extraKey, extraValue); err != nil {
				return err
			}
		}
		if len(extraStage) != 0 {
			if err := extraStage[0](batch); err != nil {
				return err
			}
		}
		claims := make(protectedInputSources)
		inputs := collectSTPChannelInputClaims(&candidate.ChannelInDB)
		if len(remoteKey) != 0 {
			inputs.addOwner(claims, string(remoteKey))
		}
		if len(localKey) != 0 {
			inputs.addOwner(claims, string(localKey))
		}
		if len(extraKey) != 0 {
			inputs.addOwner(claims, string(extraKey))
		}
		if err := p.utxoLockerL1.persistProtectedInputs(batch, claims); err != nil {
			return err
		}
	}
	channel.RemoteCommitment.Others = updated
	return nil
}

func checkSTPSweepGroups(channel *Channel, parent *wire.MsgTx,
	others []*CommitmentTx, msg *wwire.CommitSigInfo) error {
	if parent == nil || len(msg.CommitOtherPrevTxSig) != len(others) || len(msg.CommitOtherTxSig) != len(others) {
		return fmt.Errorf("channel other-sweep signature groups differ from the constructed package")
	}
	for i, other := range others {
		if other == nil || other.CommitTx == nil || len(other.NextTxs) != 0 ||
			len(msg.CommitOtherPrevTxSig[i]) != len(other.PrevTxs) {
			return fmt.Errorf("invalid channel other-sweep signature positions")
		}
		prevouts := txscript.NewMultiPrevOutFetcher(nil)
		AddTxOutputsToPrevFetcher(prevouts, parent)
		for j, tx := range other.PrevTxs {
			if err := checkSTPSweepSigs(channel, tx, prevouts, msg.CommitOtherPrevTxSig[i][j]); err != nil {
				return err
			}
			AddTxOutputsToPrevFetcher(prevouts, tx)
		}
		if err := checkSTPSweepSigs(channel, other.CommitTx, prevouts, msg.CommitOtherTxSig[i]); err != nil {
			return err
		}
		if len(msg.CommitOtherTxSig[i]) == 0 {
			return fmt.Errorf("missing final channel sweep signatures")
		}
	}
	return nil
}

func checkSTPSweepSigs(channel *Channel, tx *wire.MsgTx, prevouts txscript.PrevOutputFetcher, sigs [][]byte) error {
	if tx == nil || len(tx.TxIn) == 0 {
		return fmt.Errorf("missing channel sweep transaction")
	}
	for _, input := range tx.TxIn {
		if input == nil || prevouts.FetchPrevOutput(input.PreviousOutPoint) == nil {
			return fmt.Errorf("missing channel other-sweep prevout")
		}
	}
	channelScript := channel.GetChannelPkScript()
	// Inscription reveals already have their deterministic, locally rebuilt
	// witness. All transmitted signatures belong to the channel's 2-of-2.
	hasChannel := HasChannelInput(tx, prevouts, channelScript)
	if !hasChannel {
		if len(sigs) != 0 {
			return fmt.Errorf("unexpected signatures for a locally authorized predecessor")
		}
		return nil
	}
	if len(sigs) != len(tx.TxIn) {
		return fmt.Errorf("invalid channel other-sweep signature count")
	}
	for i, input := range tx.TxIn {
		previous := prevouts.FetchPrevOutput(input.PreviousOutPoint)
		sig := sigs[i]
		if bytes.Equal(previous.PkScript, channelScript) {
			if len(sig) == 0 || sig[len(sig)-1] != byte(txscript.SigHashAll) {
				return fmt.Errorf("channel other-sweep signature must authorize the complete transaction")
			}
		} else {
			return fmt.Errorf("independently signed sweep inputs must retain their own transaction")
		}
	}
	return nil
}

// Merge the peer's signatures into the wallet's already authorized candidate.
func acceptSTPSweepSigs(channel *Channel, msg *wwire.CommitSigInfo) error {
	remote := channel.RemoteCommitment
	if err := checkSTPSweepGroups(channel, remote.CommitTx, remote.Others, msg); err != nil {
		return err
	}
	for i, sweep := range remote.Others {
		prevouts := txscript.NewMultiPrevOutFetcher(nil)
		AddTxOutputsToPrevFetcher(prevouts, remote.CommitTx)
		for j, tx := range sweep.PrevTxs {
			if sigs := msg.CommitOtherPrevTxSig[i][j]; len(sigs) != 0 {
				if err := FinalTxWithChannelPeerSig(channel, tx, prevouts, sigs); err != nil {
					return err
				}
			}
			if err := VerifySignedTx(tx, prevouts); err != nil {
				return fmt.Errorf("channel other commitment predecessor signature: %w", err)
			}
			AddTxOutputsToPrevFetcher(prevouts, tx)
		}
		if err := FinalTxWithChannelPeerSig(channel, sweep.CommitTx, prevouts, msg.CommitOtherTxSig[i]); err != nil {
			return err
		}
		if err := VerifySignedTx(sweep.CommitTx, prevouts); err != nil {
			return fmt.Errorf("channel other commitment sweep signature: %w", err)
		}
	}
	return nil
}

// The input has already passed signAndVerifyCommitmentOthers.
func extractSTPSweepSigs(channel *Channel, commitment *ChannelCommitment) ([][][][]byte, [][][]byte, error) {
	local := channel.GetLocalPubKey().SerializeCompressed()
	peer := channel.GetRemotePubKey().SerializeCompressed()
	var previous [][][][]byte
	var sweeps [][][]byte
	for _, other := range commitment.Others {
		prevouts := txscript.NewMultiPrevOutFetcher(nil)
		AddTxOutputsToPrevFetcher(prevouts, commitment.CommitTx)
		prevSigs := make([][][]byte, len(other.PrevTxs))
		for i, tx := range other.PrevTxs {
			if HasChannelInput(tx, prevouts, channel.GetChannelPkScript()) {
				sigs, err := GetSignFromChannelSignedTx(tx, prevouts, local, peer)
				if err != nil {
					return nil, nil, err
				}
				prevSigs[i] = sigs
			}
			AddTxOutputsToPrevFetcher(prevouts, tx)
		}
		sigs, err := GetSignFromChannelSignedTx(other.CommitTx, prevouts, local, peer)
		if err != nil {
			return nil, nil, err
		}
		previous = append(previous, prevSigs)
		sweeps = append(sweeps, sigs)
	}
	return previous, sweeps, nil
}

// sweepFingerprint identifies only the scripts already checked in
// ReceiveNewCommitment: the parent prevouts and the complete signed sweep
// groups. Packages with unverified next transactions cannot reuse the check.
func sweepFingerprint(c *ChannelCommitment) (sum [32]byte, ok bool) {
	if c == nil || len(c.Others) == 0 {
		return sum, false
	}
	h := sha256.New()
	if !sweepTxShape(c.CommitTx) || c.CommitTx.SerializeNoWitness(h) != nil {
		return sum, false
	}
	_ = wire.WriteVarInt(h, 0, uint64(len(c.Others)))
	for _, group := range c.Others {
		if group == nil || len(group.NextTxs) != 0 {
			return sum, false
		}
		_ = wire.WriteVarInt(h, 0, uint64(len(group.PrevTxs)))
		for _, tx := range group.PrevTxs {
			if !writeSweepTx(h, tx) {
				return sum, false
			}
		}
		if !writeSweepTx(h, group.CommitTx) {
			return sum, false
		}
	}
	copy(sum[:], h.Sum(nil))
	return sum, true
}

func writeSweepTx(w io.Writer, tx *wire.MsgTx) bool {
	return sweepTxShape(tx) && tx.Serialize(w) == nil
}

func sweepTxShape(tx *wire.MsgTx) bool {
	if tx == nil {
		return false
	}
	for _, in := range tx.TxIn {
		if in == nil {
			return false
		}
	}
	for _, out := range tx.TxOut {
		if out == nil {
			return false
		}
	}
	return true
}

func verifySTPSweeps(commitment *ChannelCommitment) error {
	if commitment == nil || commitment.CommitTx == nil {
		return fmt.Errorf("missing parent for channel other-sweep")
	}
	for _, other := range commitment.Others {
		txs, err := stpOtherTransactions(other)
		if err != nil {
			return err
		}
		prevouts := txscript.NewMultiPrevOutFetcher(nil)
		AddTxOutputsToPrevFetcher(prevouts, commitment.CommitTx)
		for _, tx := range txs {
			if tx == nil {
				return fmt.Errorf("missing channel other-sweep transaction")
			}
			if err := VerifySignedTx(tx, prevouts); err != nil {
				return fmt.Errorf("channel other-sweep is not fully authorized: %w", err)
			}
			AddTxOutputsToPrevFetcher(prevouts, tx)
		}
	}
	return nil
}

func (p *Manager) acceptPreparedSweep(channel *Channel, view stpAssetEvidenceView) error {
	remote := channel.RemoteCommitment
	if !needsRecoveryExchange(channel, remote) && !needsProofJournal(channel, remote) {
		return nil
	}
	if remote == nil || remote.CommitTx == nil {
		return fmt.Errorf("missing remote commitment")
	}
	if len(remote.Others) != 0 || remote.hasAuxiliaryAssetRecovery() {
		prepared, err := p.readSTPPreparedRecovery(channel)
		if err != nil {
			return err
		}
		if prepared == nil || !equalSTPCommitmentPackage(remote, prepared.Candidate.RemoteCommitment) {
			return fmt.Errorf("channel other-sweep was not prepared for the exact commitment")
		}
	}
	return p.publishSTPSweeps(channel, remote.Others, nil, view)
}

// Validate the old proof-bearing sweep before publishing any newer journal.
// The signed sweep spends the client's branch, disjoint from old punishment.
func (p *Manager) verifyRevokedSweeps(channel *Channel, punish *wire.MsgTx, view stpAssetEvidenceView) error {
	old := channel.RemoteCommitment
	if old == nil || len(old.AssetProofs) == 0 {
		return nil
	}
	verified := false
	for i, sweep := range old.Others {
		if sweep == nil || len(sweep.AssetProofs) == 0 {
			continue
		}
		deps := []*CommitmentTx{{CommitTx: punish, PrevTxs: old.NextTxs}}
		deps = append(deps, old.Others[:i]...)
		deps = append(deps, old.Others[i+1:]...)
		if err := verifyServerRecoverySeparation(sweep, nil, deps); err != nil {
			return err
		}
		if !verified {
			if err := verifySTPSweeps(old); err != nil {
				return err
			}
			verified = true
		}
		if err := p.verifySTPChannelProofsWithView(channel, sweep.CommitTx, sweep.AssetProofs, STPOpPunish, view); err != nil {
			return err
		}
	}
	return nil
}
