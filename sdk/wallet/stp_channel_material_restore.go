package wallet

import "fmt"

func (p *Manager) channelMaterialRestoreView(channel *Channel) (stpAssetEvidenceView, error) {
	needed, err := needsChannelEvidence(channel, nil, nil)
	if err != nil {
		return nil, err
	}
	if !needed {
		if channelRequiresPrivateMaterial(channel, channel.LocalCommitment) ||
			channelRequiresPrivateMaterial(channel, channel.RemoteCommitment) {
			return nil, fmt.Errorf("channel restore is missing private asset material")
		}
		return nil, nil
	}
	return p.prepareChannelMaterialRestore(channel)
}

func (p *Manager) recoverSTPChannelMaterial(channel *Channel) error {
	_, err := p.channelMaterialRestoreView(channel)
	return err
}
