package wallet

import (
	"fmt"
	"maps"

	"github.com/btcsuite/btcd/wire"
)

// A closed withdrawal adapter validates and completes only the material for
// its own client recovery branch. The common caller retains choice, account
// ownership, journaling, broadcast order and retry responsibility.
type stpClosedWithdrawalAdapter interface {
	prepareClosedWithdrawalMaterial(*Manager, *Channel, *wire.MsgTx, bool) (*ClosingDataInDB, error)
	completeClosedWithdrawalMaterial(*Manager, *ClosingReservation) error
}

type stpClosedWithdrawalJournal interface {
	verifyRetiredWithdrawalJournal(*Manager, *Channel) error
}

type stpClosedWithdrawalHistory struct {
	protocol string
	verifier stpClosedWithdrawalJournal
}

type stpClosedWithdrawalPlan struct {
	adapter stpClosedWithdrawalAdapter
	history []stpClosedWithdrawalHistory
}

func currentClosedWithdrawalClaim(channel *ChannelInDB, protocol string) bool {
	if channel.HasProtocolAsset(protocol) || len(channel.ClosingAssetProofs[protocol]) != 0 {
		return true
	}
	for _, commit := range []*ChannelCommitment{channel.LocalCommitment, channel.RemoteCommitment} {
		if commit == nil {
			continue
		}
		_, hasAuxiliary := commit.AuxiliaryRecovery[protocol]
		if hasAuxiliary || len(commit.AssetProofs[protocol]) != 0 || len(commit.RecoveryProofs[protocol]) != 0 {
			return true
		}
		for _, other := range commit.Others {
			if other != nil && (len(other.AssetProofs[protocol]) != 0 || len(other.RecoveryProofs[protocol]) != 0) {
				return true
			}
		}
		for _, balances := range []map[AssetName]*Decimal{commit.LocalBalance, commit.RemoteBalance} {
			for name, amount := range balances {
				if name.Protocol == protocol && amount != nil && amount.Sign() != 0 {
					return true
				}
			}
		}
	}
	return false
}

func inspectClosedWithdrawal(channel *ChannelInDB) (stpClosedWithdrawalPlan, error) {
	var plan stpClosedWithdrawalPlan
	if channel == nil {
		return plan, nil
	}
	for _, commit := range []*ChannelCommitment{channel.LocalCommitment, channel.RemoteCommitment} {
		if commit == nil {
			continue
		}
		for key, child := range commit.AuxiliaryRecovery {
			if _, supported := stpAssetProtocols.byName[key].(stpClosedWithdrawalAdapter); !supported || child == nil {
				return plan, fmt.Errorf("unsupported %s auxiliary withdrawal state", key)
			}
		}
	}
	for _, protocol := range stpAssetProtocols.ordered {
		adapter, ok := protocol.(stpClosedWithdrawalAdapter)
		if !ok {
			continue
		}
		key := protocol.Protocol()
		inventory := len(channel.AssetFunding[key]) != 0
		if !currentClosedWithdrawalClaim(channel, key) {
			if !inventory {
				continue
			}
			if journal, supported := protocol.(stpClosedWithdrawalJournal); supported {
				plan.history = append(plan.history, stpClosedWithdrawalHistory{protocol: key, verifier: journal})
				continue
			}
		}
		if plan.adapter != nil {
			return plan, fmt.Errorf("mixed-protocol closed withdrawal is not supported")
		}
		plan.adapter = adapter
	}
	if plan.adapter != nil && len(plan.history) != 0 {
		return plan, fmt.Errorf("mixed-protocol closed withdrawal is not supported")
	}
	return plan, nil
}

// The persisted channel, its journal and all Locker claims remain unchanged.
// This temporary shape is only for validation of the current public package.
func (plan stpClosedWithdrawalPlan) publicChannel(p *Manager, channel *Channel) (*Channel, error) {
	if len(plan.history) == 0 {
		return channel, nil
	}
	view := &Channel{ChannelInDB: channel.ChannelInDB, PeerRPC: channel.PeerRPC, manager: channel.manager, localWallet: channel.localWallet}
	view.AssetFunding = maps.Clone(channel.AssetFunding)
	for _, history := range plan.history {
		if err := history.verifier.verifyRetiredWithdrawalJournal(p, channel); err != nil {
			return nil, fmt.Errorf("%s closed withdrawal recovery is incomplete or invalid; restore the verified channel history: %w", history.protocol, err)
		}
		delete(view.AssetFunding, history.protocol)
	}
	return view, nil
}

// Public-only recovery never opens a private wallet projection. The Locker
// is authoritative across accounts; a registered carrier requires its own
// admission proof, not the ordinary Bitcoin or public-indexer path.
func (p *Manager) needProoflessRecoveryOutpoints(points []string) error {
	// Some C2 recovery roots have already been spent by the exact
	// transaction being recovered. This is a protocol identity check, not
	// authorization to sign another spend; the recovery verifies the spender.
	return p.checkSTPBaseInputs(points, false)
}

func (p *Manager) indexedRecoveryOutpoint(point string) (*TxOutput, error) {
	if err := p.needProoflessRecoveryOutpoints([]string{point}); err != nil {
		return nil, err
	}
	if p.l1IndexerClient == nil {
		return nil, fmt.Errorf("public closed recovery indexer is unavailable")
	}
	return p.l1IndexerClient.GetTxOutput(point)
}
