package wallet

import (
	"bytes"
	"fmt"
	"math"
	"strings"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

// Only a registered protocol can recognize a proofless data carrier. An RGB
// DBC or an unknown commitment must not be treated as evidence of plain Bitcoin.
type stpSweepDataCarrierRecognizer interface {
	RecognizesSTPSweepDataCarrier([]byte) bool
}

// This is an explicit protocol-owned interpretation of an invalid marker, not
// a permission granted to every account-based or future asset protocol.
type stpHistoricalDisplayAsset interface {
	IsSTPHistoricalDisplayOnly(*indexer.AssetInfo) bool
}

func recognizesSTPSweepDataCarrier(script []byte) bool {
	for _, protocol := range stpAssetProtocols.ordered {
		if recognizer, ok := protocol.(stpSweepDataCarrierRecognizer); ok && recognizer.RecognizesSTPSweepDataCarrier(script) {
			return true
		}
	}
	return false
}

// VerifySTPChannelInputsWithoutProof rejects locally known client-validated
// carriers when no channel material accompanies their spend. Success does not
// establish that an otherwise undisclosed asset is absent from the transaction.
func (p *Manager) VerifySTPChannelInputsWithoutProof(tx *wire.MsgTx) error {
	if p == nil || tx == nil {
		return fmt.Errorf("missing STP input verification context")
	}
	return p.verifyRegisteredCarrierProofs(tx, nil)
}

// An undisclosed carrier is a lock-index decision, not a query of any
// protocol's store. Checking the input set once keeps ordinary sweeps and
// commitments out of RGB code while retaining the fail-closed safety check.
func (p *Manager) verifyRegisteredCarrierProofs(tx *wire.MsgTx, proofs map[string][]byte, freshSpend ...bool) error {
	locker := p.utxoLockerL1
	if locker != nil {
		locker.mutex.Lock()
		defer locker.mutex.Unlock()
		if err := locker.reload(); err != nil {
			return err
		}
	}
	for _, input := range tx.TxIn {
		if input == nil {
			return fmt.Errorf("nil STP input for channel proof verification")
		}
		point := input.PreviousOutPoint.String()
		if locker != nil {
			if len(freshSpend) != 0 && freshSpend[0] && locker.confirmedL1InputSpent(point) {
				return fmt.Errorf("STP input %s has a recorded L1 spend", point)
			}
			protocol := locker.recordedInputProofProtocol(point)
			if protocol != "" && len(proofs[protocol]) == 0 {
				name := strings.ToUpper(protocol)
				return fmt.Errorf("known %s carrier %s has no %s channel proof", name, point, name)
			}
		}
	}
	return nil
}

type stpSweepProofAdapter interface {
	sweepSigningProof(*wire.MsgTx, []byte) ([]byte, error)
	rebuildSweepOutputs(*Manager, *wire.MsgTx, []byte) ([]*TxOutput, []*TxOutput, error)
	validateSweepAsset(*indexer.AssetName) error
}

// STPSweepSigningProofs exports only protocol data safe to send to the signer.
func STPSweepSigningProofs(tx *wire.MsgTx, proofs map[string][]byte) (map[string][]byte, error) {
	if len(proofs) == 0 {
		return nil, nil
	}
	result := make(map[string][]byte, len(proofs))
	for name, raw := range proofs {
		adapter, ok := stpAssetProtocols.byName[name].(stpSweepProofAdapter)
		if !ok || len(raw) == 0 {
			return nil, fmt.Errorf("invalid sweep signing proof for %s", name)
		}
		proof, err := adapter.sweepSigningProof(tx, raw)
		if err != nil {
			return nil, err
		}
		if len(proof) == 0 {
			return nil, fmt.Errorf("empty sweep signing proof for %s", name)
		}
		result[name] = proof
	}
	return result, nil
}

// ValidateSTPServerSweep independently reconstructs every asset before the
// server releases a sweep signature. Previous contains only authenticated
// predecessor outputs, not amounts or prevouts claimed by a remote caller.
// No manager/channel mutex may be held: reconstruction can access chain data.
func (p *Manager) ValidateSTPServerSweep(tx *wire.MsgTx, destination []byte,
	previous map[string]*TxOutput, proofs map[string][]byte) ([]*TxOutput, error) {
	if p == nil || tx == nil || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 || len(destination) == 0 {
		return nil, fmt.Errorf("incomplete STP sweep request")
	}
	seen := make(map[wire.OutPoint]bool, len(tx.TxIn))
	for _, input := range tx.TxIn {
		if input == nil || seen[input.PreviousOutPoint] {
			return nil, fmt.Errorf("nil or duplicate STP sweep input")
		}
		seen[input.PreviousOutPoint] = true
	}
	for _, output := range tx.TxOut {
		if output == nil || output.Value < 0 ||
			(txscript.IsUnspendable(output.PkScript) && output.Value != 0) ||
			(!txscript.IsUnspendable(output.PkScript) && !bytes.Equal(output.PkScript, destination)) {
			return nil, fmt.Errorf("STP sweep changed its recipient or valued commitment")
		}
		if len(proofs) == 0 && txscript.IsUnspendable(output.PkScript) && !recognizesSTPSweepDataCarrier(output.PkScript) {
			return nil, fmt.Errorf("STP sweep has an unrecognized commitment without a channel proof")
		}
	}
	var inputs, outputs []*TxOutput
	var err error
	if err := p.verifyRegisteredCarrierProofs(tx, proofs, true); err != nil {
		return nil, err
	}
	switch len(proofs) {
	case 0:
		inputs, outputs, err = p.RebuildTxOutput(tx, previous)
	case 1:
		for name, proof := range proofs {
			adapter, ok := stpAssetProtocols.byName[name].(stpSweepProofAdapter)
			if !ok || len(proof) == 0 {
				return nil, fmt.Errorf("invalid sweep signing proof for %s", name)
			}
			inputs, outputs, err = adapter.rebuildSweepOutputs(p, tx, proof)
		}
	default:
		// Do not allow one proof to overwrite another independently
		// verified view. A combined reconstruction needs its own plan.
		return nil, fmt.Errorf("multiple sweep proof protocols are unsupported")
	}
	if err != nil {
		return nil, err
	}
	if len(inputs) != len(tx.TxIn) || len(outputs) != len(tx.TxOut) {
		return nil, fmt.Errorf("incomplete STP sweep asset view")
	}
	inTotals, outTotals := make(map[indexer.AssetName]*Decimal), make(map[indexer.AssetName]*Decimal)
	add := func(totals map[indexer.AssetName]*Decimal, output *TxOutput) error {
		if output == nil {
			return fmt.Errorf("invalid STP sweep asset state")
		}
		for name, invalid := range output.Invalids {
			if !invalid {
				continue
			}
			asset, assetErr := output.Assets.Find(&name)
			protocol, protocolErr := STPAssetProtocolFor(&name, STPOpForceClose)
			history, ok := protocol.(stpHistoricalDisplayAsset)
			if assetErr != nil || protocolErr != nil || !ok || !history.IsSTPHistoricalDisplayOnly(asset) {
				return fmt.Errorf("invalid STP sweep asset state: %s at %s", name.String(), output.OutPointStr)
			}
		}
		for _, asset := range output.Assets {
			if output.Invalids[asset.Name] {
				// The adapter authenticated this as an already-consumed display
				// record. A new valid transfer of the same ticker still counts.
				continue
			}
			if asset.Amount.Validate() != nil || asset.Amount.Sign() < 0 {
				return fmt.Errorf("invalid STP sweep asset quantity")
			}
			if indexer.IsPlainAsset(&asset.Name) || asset.Amount.Sign() == 0 {
				continue
			}
			if adapter, ok := stpAssetProtocols.byName[asset.Name.Protocol].(stpSweepProofAdapter); ok {
				if len(proofs[asset.Name.Protocol]) == 0 {
					return fmt.Errorf("known %s sweep input requires a channel proof", asset.Name.Protocol)
				}
				if err := adapter.validateSweepAsset(&asset.Name); err != nil {
					return err
				}
			} else if err := ValidateSTPAsset(&asset.Name, STPOpForceClose); err != nil {
				return err
			}
			totals[asset.Name] = totals[asset.Name].Add(&asset.Amount)
		}
		return nil
	}
	var value int64
	for i, input := range inputs {
		if input == nil || input.OutPoint() == nil || *input.OutPoint() != tx.TxIn[i].PreviousOutPoint ||
			input.Value() < 0 || value > math.MaxInt64-input.Value() {
			return nil, fmt.Errorf("invalid STP sweep previous output")
		}
		value += input.Value()
		if err := add(inTotals, input); err != nil {
			return nil, err
		}
	}
	for i, output := range outputs {
		if output == nil || output.Value() != tx.TxOut[i].Value || !bytes.Equal(output.OutValue.PkScript, tx.TxOut[i].PkScript) || output.Value() > value {
			return nil, fmt.Errorf("STP sweep output view or Bitcoin conservation mismatch")
		}
		value -= output.Value()
		if txscript.IsUnspendable(output.OutValue.PkScript) && output.HasAsset() {
			return nil, fmt.Errorf("STP sweep must not burn assets in a commitment output")
		}
		if err := add(outTotals, output); err != nil {
			return nil, err
		}
	}
	if len(inTotals) != len(outTotals) {
		return nil, fmt.Errorf("STP sweep discarded an asset")
	}
	for name, amount := range inTotals {
		if amount.Cmp(outTotals[name]) != 0 {
			return nil, fmt.Errorf("STP sweep does not conserve %s", name.String())
		}
	}
	return inputs, nil
}
