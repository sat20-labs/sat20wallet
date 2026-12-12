package wallet

import (
	"bytes"
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
)

// A protocol may require public registration and preselection before channel
// funding evidence can be archived. Ordinal/indexer-backed assets keep their
// existing selection order when they don't implement this capability.
type stpFundingAdmissionAdapter interface {
	resolveSpliceFundingAsset(*Manager, *indexer.AssetName) (*indexer.AssetName, error)
	checkFundingAdmission(*Manager, *indexer.AssetName) error
	preselectSpliceFunding(*Manager, STPAssetInputRequest) (*STPAssetInputs, error)
	localSpliceFunding(*Manager, *Channel, *indexer.AssetName, []string, *ChannelReservationEvidence) ([]*TxOutput, error)
}

func stpFundingAdmission(name *indexer.AssetName) stpFundingAdmissionAdapter {
	if name == nil {
		return nil
	}
	adapter, _ := stpAssetProtocols.byName[name.Protocol].(stpFundingAdmissionAdapter)
	return adapter
}

func (p *Manager) checkSTPFundingAdmission(name *indexer.AssetName) error {
	if adapter := stpFundingAdmission(name); adapter != nil {
		return adapter.checkFundingAdmission(p, name)
	}
	return nil
}

func (p *Manager) resolveSpliceFundingAsset(name *indexer.AssetName) (*indexer.AssetName, error) {
	if name == nil {
		return nil, fmt.Errorf("invalid asset name")
	}
	if adapter := stpFundingAdmission(name); adapter != nil {
		return adapter.resolveSpliceFundingAsset(p, name)
	}
	return name, nil
}

type stpAssetWritePolicy interface {
	beginChannelAssetWrite(*Manager) (func(), error)
}

// ValidateManagedChannelOutput verifies the controlled UTXO without asking the
// channel coordinator to identify its asset protocol.
func (p *Manager) ValidateManagedChannelOutput(channel *Channel, expected *TxOutput) error {
	if channel == nil || expected == nil || expected.OutPoint() == nil {
		return fmt.Errorf("invalid controlled channel output")
	}
	point := expected.OutPointStr
	var checkedAsset *indexer.AssetInfo
	if len(expected.Assets) != 0 {
		checkedAsset = &expected.Assets[0]
	}
	var adapter stpManagedCarrierValidator
	if checkedAsset != nil {
		adapter, _ = stpAssetProtocols.byName[checkedAsset.Name.Protocol].(stpManagedCarrierValidator)
	}
	lookup := p.l1IndexerClient.GetTxOutput
	if adapter != nil {
		// The channel adapter validates its own archived allocation below.
		lookup = p.l1IndexerClient.getIndexedTxOutput
	}
	actual, lookupErr := lookup(point)
	if errors.Is(lookupErr, ErrL1AssetBalanceUnavailable) {
		return lookupErr
	}
	if actual == nil || lookupErr != nil {
		if adapter == nil {
			info, err := p.GetIndexerClient().GetTxInfo(expected.OutPoint().Hash.String())
			if err == nil && info != nil && info.Confirmations <= 1 {
				return nil
			}
		}
		return fmt.Errorf("L1 UTXO %s in channel %s is unavailable", point, channel.ChannelId)
	}
	if actual.Value() != expected.Value() || !bytes.Equal(actual.OutValue.PkScript, expected.OutValue.PkScript) {
		return fmt.Errorf("L1 UTXO %s in channel %s differs from its recorded output", point, channel.ChannelId)
	}
	if checkedAsset == nil {
		return nil
	}
	if adapter != nil {
		return adapter.validateManagedCarrier(p, channel, expected, *checkedAsset)
	}
	indexed, err := actual.Assets.Find(&checkedAsset.Name)
	if err != nil || indexed == nil || indexed.Amount.Cmp(&checkedAsset.Amount) < 0 {
		return fmt.Errorf("L1 UTXO %s has an invalid %s allocation", point, checkedAsset.Name.String())
	}
	return nil
}

type stpManagedCarrierValidator interface {
	validateManagedCarrier(*Manager, *Channel, *TxOutput, indexer.AssetInfo) error
}

type stpPublicAssetAdmission interface {
	requirePublicAsset(*Manager, *indexer.AssetName) error
}

func (p *Manager) RequirePublicAsset(name *indexer.AssetName) error {
	if name != nil {
		if validator, ok := stpAssetProtocols.byName[name.Protocol].(stpPublicAssetAdmission); ok {
			return validator.requirePublicAsset(p, name)
		}
	}
	return nil
}

// CheckSTPBaseInputs is the local preflight for exact outpoints offered as
// ordinary funding, stubs or fees. It never decodes asset proofs or queries
// the chain. Callers still validate the actual Bitcoin output and script.
func (p *Manager) CheckSTPBaseInputs(points []string) error {
	return p.checkSTPBaseInputs(points, true)
}

func (p *Manager) checkSTPBaseInputs(points []string, fresh bool) error {
	if len(points) == 0 {
		return nil
	}
	locker := p.utxoLockerL1
	if locker == nil {
		return fmt.Errorf("L1 UTXO locker unavailable for STP inputs")
	}
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return err
	}
	for _, point := range points {
		if fresh && locker.confirmedL1InputSpent(point) {
			return fmt.Errorf("STP input %s has a recorded L1 spend", point)
		}
		if protocol := locker.recordedInputProofProtocol(point); protocol != "" {
			return fmt.Errorf("STP input %s requires %s proof", point, protocol)
		}
	}
	return nil
}

// Explicitly selected ordinary and fee inputs observe the same carrier rule
// as automatic selection. A protected input is rejected, not handed to its
// protocol for a second opinion.
func (p *Manager) readSTPBaseInput(point string) (*TxOutput, error) {
	protected, err := p.utxoLockerL1.inputRequiresProtocolProof(point)
	if err != nil {
		return nil, err
	}
	if protected {
		return nil, fmt.Errorf("STP input %s is a protected asset carrier", point)
	}
	output, err := p.l1IndexerClient.GetTxOutput(point)
	if err != nil {
		return nil, err
	}
	if output == nil {
		return nil, fmt.Errorf("STP input %s is unavailable", point)
	}
	// The existing operation planner decides which indexed candidates it
	// actually needs. Locker custody is the only early exclusion here.
	return output, nil
}
