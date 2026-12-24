package wallet

import (
	"bytes"

	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func verifyRGB11ExpectedSpend(evidence rgb11wallet.BitcoinEvidenceProvider,
	outpoint, expectedTxID string) (*rgb11wallet.BitcoinTxStatus, bool) {
	return verifyRGB11ObservedSpend(evidence, outpoint, expectedTxID, true)
}

// verifyRGB11ObservedSpend binds the raw transaction to the exact carrier and
// requires the same confirmation state as the RGB consensus report.
func verifyRGB11ObservedSpend(evidence rgb11wallet.BitcoinEvidenceProvider,
	outpoint, expectedTxID string, confirmed bool) (*rgb11wallet.BitcoinTxStatus, bool) {
	if evidence == nil || outpoint == "" || expectedTxID == "" {
		return nil, false
	}
	status, err := evidence.GetTxStatus(expectedTxID)
	if err != nil || !validRGB11ObservedTxStatus(status, expectedTxID) || status.Confirmed != confirmed ||
		(!confirmed && !status.InMempool) {
		return nil, false
	}
	raw, err := evidence.GetRawTx(expectedTxID)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil || tx.TxHash().String() != expectedTxID {
		return nil, false
	}
	matches := 0
	for _, input := range tx.TxIn {
		if input.PreviousOutPoint.String() == outpoint {
			matches++
		}
	}
	if matches != 1 {
		return nil, false
	}
	copyStatus := *status
	return &copyStatus, true
}

// Only an exact signed consumer or a verified immediate parent may move
// an existing spend marker. An opaque "spent" result cannot do so.
func (s *rgbWitnessSet) consumer(e *rgb11CandidateEvidence, proof *rgb11wallet.AllocationProof) (*rgb11wallet.BitcoinTxStatus, error) {
	var found *rgb11wallet.BitcoinTxStatus
	inputs := s.inputs[proof.OutPoint]
	for _, input := range inputs {
		if input.asset != proof.AssetName || input.receipt != proof.ValidationHash {
			continue
		}
		status, ok := verifyRGB11ExpectedSpend(e, proof.OutPoint, input.txid)
		if !ok || !bytes.Equal(s.witnesses[input.txid], e.rawTxs[input.txid]) {
			continue
		}
		if found != nil && found.TxID != status.TxID {
			return nil, errL1BranchRecoveryInProgress
		}
		found = status
	}
	if len(inputs) != 0 && found == nil {
		return nil, errL1BranchRecoveryInProgress
	}
	if found == nil && proof.Status == "spending" {
		for point, parents := range s.inputs {
			for _, parent := range parents {
				if parent.asset != proof.AssetName || len(s.witnesses[parent.txid]) == 0 {
					continue
				}
				if status, ok := verifyRGB11ExpectedSpend(e, proof.OutPoint, allocationOutpointTxID(point)); ok {
					return status, nil
				}
			}
		}
	}
	return found, nil
}
