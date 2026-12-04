package wallet

import (
	"bytes"
	"math"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// A proof-free revoked commitment may be retried with the caller's chosen
// fee. Only its verified punishment spend may change. No asset proof, other
// child, recipient or spend branch is inferred from the new transaction.
func plainPunishRetry(channel *Channel, commit *wire.MsgTx, before, after *stpPunishRecord) bool {
	if channel == nil || commit == nil || !prooflessPunishParent(channel.RemoteCommitment) ||
		!equalSTPBitcoinTx(channel.RemoteCommitment.CommitTx, commit) ||
		channel.LocalChanCfg.PaymentKey == nil || channel.LocalWallet() == nil ||
		channel.LocalWallet().GetPaymentPubKey() == nil ||
		!channel.LocalWallet().GetPaymentPubKey().IsEqual(channel.LocalChanCfg.PaymentKey) ||
		before == nil || after == nil || before.ChannelID != channel.ChannelId || after.ChannelID != channel.ChannelId ||
		before.CommitTxID != commit.TxID() || after.CommitTxID != commit.TxID() ||
		len(before.Proofs) != 0 || len(after.Proofs) != 0 ||
		len(before.Transactions) != len(after.Transactions) {
		return false
	}
	var old, replacement *wire.MsgTx
	for i, tx := range before.Transactions {
		if equalSTPBitcoinTx(tx, after.Transactions[i]) {
			continue
		}
		if old != nil || tx == nil || after.Transactions[i] == nil {
			return false
		}
		old, replacement = tx, after.Transactions[i]
	}
	if old == nil || replacement == nil || old.Version != replacement.Version || old.LockTime != replacement.LockTime ||
		len(old.TxIn) == 0 || len(old.TxIn) != len(replacement.TxIn) {
		return false
	}
	script, err := GetP2TRpkScript(channel.LocalChanCfg.PaymentKey)
	if err != nil || !plainPunishFeeOutputs(old, replacement, script) {
		return false
	}
	oldID := old.TxHash()
	for _, tx := range after.Transactions {
		if tx == replacement {
			continue
		}
		for _, input := range tx.TxIn {
			if input == nil || input.PreviousOutPoint.Hash == oldID {
				return false // another immutable child depends on the original fee bytes
			}
		}
	}

	previous := txscript.NewMultiPrevOutFetcher(nil)
	commitHash := commit.TxHash()
	var total int64
	for i, in := range old.TxIn {
		next := replacement.TxIn[i]
		if in == nil || next == nil || in.PreviousOutPoint != next.PreviousOutPoint ||
			in.PreviousOutPoint.Hash != commitHash || uint64(in.PreviousOutPoint.Index) >= uint64(len(commit.TxOut)) ||
			in.Sequence != next.Sequence || len(in.SignatureScript) != 0 || len(next.SignatureScript) != 0 ||
			len(in.Witness) != 3 || len(next.Witness) != 3 || !bytes.Equal(in.Witness[1], []byte{1}) ||
			!bytes.Equal(next.Witness[1], in.Witness[1]) || !bytes.Equal(next.Witness[2], in.Witness[2]) ||
			previous.FetchPrevOutput(in.PreviousOutPoint) != nil {
			return false
		}
		out := commit.TxOut[in.PreviousOutPoint.Index]
		if out == nil || !txscript.IsPayToWitnessScriptHash(out.PkScript) || out.Value <= 0 || total > math.MaxInt64-out.Value {
			return false
		}
		total += out.Value
		previous.AddPrevOut(in.PreviousOutPoint, out)
	}
	oldFee, validOld := plainPunishFee(old, total)
	newFee, validNew := plainPunishFee(replacement, total)
	return validOld && validNew && oldFee != newFee &&
		VerifySignedTx(old, previous) == nil && VerifySignedTx(replacement, previous) == nil
}

func prooflessPunishParent(parent *ChannelCommitment) bool {
	if parent == nil || parent.CommitTx == nil || len(parent.AssetProofs) != 0 ||
		len(parent.RecoveryProofs) != 0 || parent.hasAuxiliaryAssetRecovery() {
		return false
	}
	for _, child := range parent.Others {
		if child == nil || len(child.AssetProofs) != 0 || len(child.RecoveryProofs) != 0 {
			return false
		}
	}
	return true
}

func plainPunishFeeOutputs(old, replacement *wire.MsgTx, script []byte) bool {
	a, b := old.TxOut, replacement.TxOut
	if len(a) == 0 || len(b) == 0 || len(a) > len(b)+1 || len(b) > len(a)+1 {
		return false
	}
	for _, outputs := range [][]*wire.TxOut{a, b} {
		for _, out := range outputs {
			if out == nil || out.Value <= 0 || !bytes.Equal(out.PkScript, script) {
				return false
			}
		}
	}
	fixed := min(len(a), len(b))
	if len(a) == len(b) {
		fixed-- // only the terminal fee/change output can vary
	}
	for i := 0; i < fixed; i++ {
		if a[i].Value != b[i].Value {
			return false
		}
	}
	return true
}

func plainPunishFee(tx *wire.MsgTx, remaining int64) (int64, bool) {
	for _, out := range tx.TxOut {
		if out.Value > remaining {
			return 0, false
		}
		remaining -= out.Value
	}
	return remaining, remaining > 0
}
