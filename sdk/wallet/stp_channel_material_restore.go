package wallet

import "fmt"

// Restoration is an explicit lifecycle capability, not a fallback from an
// ordinary wallet or channel operation.
type stpChannelMaterialRestorer interface {
	prepareChannelMaterialRestore(*Manager, *Channel) (stpAssetEvidenceView, error)
}

func (p *Manager) channelMaterialRestoreView(channel *Channel) (stpAssetEvidenceView, error) {
	adapter, err := channelEvidenceAdapter(channel, nil, nil)
	if err != nil {
		return nil, err
	}
	if adapter == nil {
		if channelRequiresPrivateMaterial(channel, channel.LocalCommitment) ||
			channelRequiresPrivateMaterial(channel, channel.RemoteCommitment) {
			return nil, fmt.Errorf("channel restore is missing private asset material")
		}
		return nil, nil
	}
	restorer, ok := adapter.(stpChannelMaterialRestorer)
	if !ok {
		return nil, fmt.Errorf("channel asset has no proof restoration adapter")
	}
	return restorer.prepareChannelMaterialRestore(p, channel)
}

func (p *Manager) recoverSTPChannelMaterial(channel *Channel) error {
	_, err := p.channelMaterialRestoreView(channel)
	return err
}
