package wallet

import (
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
)

// A captured handle is not authority to fall back to a different protocol if
// that protocol appears later in the live or previous commitment. Call only
// under the operation's existing exclusion (the old channel is detached).
func (e *ChannelReservationEvidence) validateProtocolContext(channel *Channel, commitments ...*ChannelCommitment) error {
	for _, registered := range stpAssetProtocols.ordered {
		if _, private := registered.(STPAssetFundingProtocol); !private || registered.Protocol() == e.protocol {
			continue
		}
		for _, commit := range commitments {
			if channelHasPrivateMaterial(channel, commit, registered.Protocol()) {
				return fmt.Errorf("channel evidence does not cover the %s commitment obligation", registered.Protocol())
			}
		}
	}
	return nil
}

// The STP coordinator only binds an opaque proof view to a registered asset
// implementation and checks its completion before persistence or signing.
type stpAssetEvidenceView interface {
	hasEvidence() bool
	bindProtocol(STPAssetProtocol) STPAssetProtocol
	complete() error
	bindConstructedChannel(*Channel) error
	retainsClosedFunding() bool
	verifiedFundingTicker(*Manager, *indexer.AssetName) (*indexer.TickerInfo, error)
	archiveAdmission(*Manager) error
}

func stpProtocolWithAssetView(protocol STPAssetProtocol, view stpAssetEvidenceView) STPAssetProtocol {
	if view != nil && view.hasEvidence() {
		return view.bindProtocol(protocol)
	}
	return protocol
}

func completeSTPAssetView(view stpAssetEvidenceView) error {
	if view != nil && view.hasEvidence() {
		return view.complete()
	}
	return nil
}

// Callers hold their existing per-operation exclusion. Do not acquire the
// channel mutex again from signing or reservation paths.
func reservationAssetEvidenceView(info *RevocationInfo) (stpAssetEvidenceView, error) {
	if info == nil || info.Channel == nil {
		return nil, fmt.Errorf("missing reservation asset evidence context")
	}
	if info.ChannelEvidence != nil {
		if err := info.ChannelEvidence.validateProtocolContext(info.Channel, info.Channel.LocalCommitment, info.Channel.RemoteCommitment); err != nil {
			return nil, err
		}
		view := info.ChannelEvidence.useView()
		if view == nil || !view.hasEvidence() {
			return nil, fmt.Errorf("private asset evidence has no captured view")
		}
		return view, view.complete()
	}
	if channelRequiresPrivateMaterial(info.Channel, info.Channel.LocalCommitment) ||
		channelRequiresPrivateMaterial(info.Channel, info.Channel.RemoteCommitment) {
		return nil, fmt.Errorf("private asset evidence is missing")
	}
	return nil, nil
}

func channelRequiresPrivateMaterial(channel *Channel, commitment *ChannelCommitment) bool {
	for _, protocol := range stpAssetProtocols.ordered {
		if _, ok := protocol.(STPAssetFundingProtocol); !ok {
			continue
		}
		if channelHasPrivateMaterial(channel, commitment, protocol.Protocol()) {
			return true
		}
	}
	return false
}

func channelHasPrivateMaterial(channel *Channel, commitment *ChannelCommitment, protocol string) bool {
	return ownsChannelMaterial(channel, protocol) ||
		channel.HasProtocolAsset(protocol) || len(channel.AssetFunding[protocol]) != 0 ||
		commitment != nil && (len(commitment.AssetProofs[protocol]) != 0 || commitment.AuxiliaryRecovery[protocol] != nil)
}

func (p *Manager) archiveSTPAdmission(view stpAssetEvidenceView) error {
	if view == nil || !view.hasEvidence() {
		return nil
	}
	return view.archiveAdmission(p)
}
