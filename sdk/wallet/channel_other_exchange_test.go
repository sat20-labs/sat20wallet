package wallet

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

func otherExchangeFixture(t *testing.T) (*Channel, *Channel, [][]string) {
	t.Helper()
	left, _ := btcec.PrivKeyFromBytes([]byte{1})
	right, _ := btcec.PrivKeyFromBytes([]byte{2})
	lpk, rpk := left.PubKey().SerializeCompressed(), right.PubKey().SerializeCompressed()
	redeem, script, err := GetP2WSHscript(lpk, rpk)
	if err != nil {
		t.Fatal(err)
	}
	parent := wire.NewMsgTx(2)
	parent.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{3}}, nil, nil))
	parent.AddTxOut(wire.NewTxOut(10000, script))
	sweep := wire.NewMsgTx(2)
	point := wire.OutPoint{Hash: parent.TxHash()}
	sweep.AddTxIn(wire.NewTxIn(&point, nil, nil))
	sweep.AddTxOut(wire.NewTxOut(9000, []byte{txscript.OP_TRUE}))
	fetcher := txscript.NewMultiPrevOutFetcher(map[wire.OutPoint]*wire.TxOut{point: parent.TxOut[0]})
	hashes := txscript.NewTxSigHashes(sweep, fetcher)
	sweep.TxIn[0].Witness = wire.TxWitness{nil, nil, nil, redeem}
	for _, key := range []*btcec.PrivateKey{left, right} {
		sig, err := txscript.RawTxInWitnessSignature(sweep, hashes, 0, 10000, redeem, txscript.SigHashAll, key)
		if err != nil {
			t.Fatal(err)
		}
		peer := rpk
		if key == right {
			peer = lpk
		}
		pos := GetCurrSignPosition2(key.PubKey().SerializeCompressed(), peer)
		sweep.TxIn[0].Witness[pos+1] = sig
	}
	newChannel := func() *Channel {
		channel := &Channel{ChannelInDB: *NewChannelInDB()}
		channel.LocalCommitment = NewChannelCommitment()
		channel.RemoteCommitment = NewChannelCommitment()
		name := AssetName{AssetName: indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_ATOM, Type: indexer.ASSET_TYPE_FT, Ticker: "atom"}, N: 1}
		channel.FundingUtxos[name] = []*TxOutput{indexer.NewTxOutput(1000)}
		return channel
	}
	sender, receiver := newChannel(), newChannel()
	sender.LocalCommitment.CommitTx = parent.Copy()
	sender.LocalCommitment.Others = []*CommitmentTx{{CommitTx: sweep.Copy()}}
	receiver.RemoteCommitment.CommitTx = parent.Copy()
	receiver.RemoteCommitment.Others = []*CommitmentTx{{CommitTx: sweep.Copy()}}
	receiver.RemoteCommitment.Others[0].CommitTx.TxIn[0].Witness[1] = nil
	packages, err := encodeSTPOtherTransactions(sender)
	if err != nil {
		t.Fatal(err)
	}
	return sender, receiver, packages
}

func TestOtherAuthorization(t *testing.T) {
	for _, scenario := range []string{"missing", "changed-output", "missing-signature", "extra-transaction"} {
		t.Run(scenario, func(t *testing.T) {
			_, receiver, packages := otherExchangeFixture(t)
			original, _ := EncodeMsgTx(receiver.RemoteCommitment.Others[0].CommitTx)
			switch scenario {
			case "missing":
				packages = nil
			case "changed-output", "missing-signature":
				tx, err := DecodeMsgTx(packages[0][0])
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "changed-output" {
					tx.TxOut[0].Value--
				} else {
					tx.TxIn[0].Witness[2] = nil
				}
				packages[0][0], err = EncodeMsgTx(tx)
				if err != nil {
					t.Fatal(err)
				}
			case "extra-transaction":
				packages[0] = append(packages[0], packages[0][0])
			}
			if err := (&Manager{}).acceptOtherTxs(receiver, packages); err == nil {
				t.Fatal("invalid recovery package accepted")
			}
			after, _ := EncodeMsgTx(receiver.RemoteCommitment.Others[0].CommitTx)
			if after != original {
				t.Fatal("failed validation changed the stored recovery package")
			}
		})
	}
	_, receiver, packages := otherExchangeFixture(t)
	if err := (&Manager{}).acceptOtherTxs(receiver, packages); err != nil {
		t.Fatal(err)
	}
	actual, _ := EncodeMsgTx(receiver.RemoteCommitment.Others[0].CommitTx)
	if actual != packages[0][0] {
		t.Fatal("complete recovery authorization was not retained")
	}
}

func TestPartialOtherRejected(t *testing.T) {
	sender, _, _ := otherExchangeFixture(t)
	sender.LocalCommitment.Others[0].CommitTx.TxIn[0].Witness[1] = nil
	if _, err := encodeSTPOtherTransactions(sender); err == nil {
		t.Fatal("partial recovery package was ready for revocation")
	}
}

// The counterparty must receive the already authorized sweep before accepting
// a revocation. Otherwise a server could publish its commitment while leaving
// client assets locked behind a second signature that it can withhold.
func encodeSTPOtherTransactions(channel *Channel) ([][]string, error) {
	commitment := channel.LocalCommitment
	// Every constructed Other needs its complete peer signatures. The signing
	// journal is independent of whether the commitment carries asset proofs.
	if !needsRecoveryExchange(channel, commitment) && !needsProofJournal(channel, commitment) {
		return nil, nil
	}
	if commitment == nil || commitment.CommitTx == nil {
		return nil, fmt.Errorf("missing channel local commitment")
	}
	result := make([][]string, len(commitment.Others))
	for i, other := range commitment.Others {
		txs, err := stpOtherTransactions(other)
		if err != nil {
			return nil, err
		}
		fetcher := txscript.NewMultiPrevOutFetcher(nil)
		AddTxOutputsToPrevFetcher(fetcher, commitment.CommitTx)
		for _, tx := range txs {
			if tx == nil {
				return nil, fmt.Errorf("nil channel other-sweep package transaction")
			}
			if err := VerifySignedTx(tx, fetcher); err != nil {
				return nil, fmt.Errorf("channel other-sweep is not fully authorized: %w", err)
			}
			raw, err := EncodeMsgTx(tx)
			if err != nil {
				return nil, err
			}
			result[i] = append(result[i], raw)
			AddTxOutputsToPrevFetcher(fetcher, tx)
		}
	}
	return result, nil
}

func (p *Manager) acceptOtherTxs(channel *Channel, packages [][]string) error {
	return p.acceptOtherTxsWithJournal(channel, packages, nil)
}

func (p *Manager) acceptOtherTxsWithJournal(channel *Channel, packages [][]string,
	prepare func(*Channel) ([]byte, []byte, error)) error {
	return p.acceptOtherTxsWithJournalView(channel, packages, prepare, nil)
}

func (p *Manager) acceptOtherTxsWithJournalView(channel *Channel, packages [][]string,
	prepare func(*Channel) ([]byte, []byte, error), view stpAssetEvidenceView) error {
	commitment := channel.RemoteCommitment
	// Require the exact signed children independently constructed for this commitment.
	if !needsRecoveryExchange(channel, commitment) && !needsProofJournal(channel, commitment) {
		if len(packages) != 0 {
			return fmt.Errorf("unexpected channel other-sweep package")
		}
		return nil
	}
	if commitment == nil || commitment.CommitTx == nil || len(packages) != len(commitment.Others) {
		return fmt.Errorf("channel other-sweep package count differs from the verified commitment")
	}
	updated := make([]*CommitmentTx, len(packages))
	for i, encoded := range packages {
		other := commitment.Others[i]
		expected, err := stpOtherTransactions(other)
		if err != nil {
			return err
		}
		if len(encoded) != len(expected) {
			return fmt.Errorf("channel other-sweep chain length mismatch")
		}
		fetcher := txscript.NewMultiPrevOutFetcher(nil)
		AddTxOutputsToPrevFetcher(fetcher, commitment.CommitTx)
		verified := make([]*wire.MsgTx, len(encoded))
		for j, raw := range encoded {
			tx, err := DecodeMsgTx(raw)
			if err != nil || expected[j] == nil || tx.TxHash() != expected[j].TxHash() {
				return fmt.Errorf("channel other-sweep changed its independently built transaction")
			}
			if err := VerifySignedTx(tx, fetcher); err != nil {
				return fmt.Errorf("channel other-sweep signature validation: %w", err)
			}
			verified[j] = tx
			AddTxOutputsToPrevFetcher(fetcher, tx)
		}
		copy := *other
		copy.PrevTxs = verified[:len(other.PrevTxs)]
		copy.CommitTx = verified[len(other.PrevTxs)]
		copy.NextTxs = verified[len(other.PrevTxs)+1:]
		updated[i] = &copy
	}
	return p.publishSTPSweeps(channel, updated, prepare, view)
}
