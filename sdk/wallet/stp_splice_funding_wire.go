package wallet

import (
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
)

type stpSpliceFundingCodec interface {
	encodeSpliceFunding(proof []byte, entropy [32]byte) ([]byte, error)
	decodeSpliceFunding(payload []byte) ([]byte, [32]byte, error)
}

func encodeSTPSpliceFunding(asset *AssetName, funding map[string][]byte, entropy [32]byte) (map[string][]byte, error) {
	codec, ok := stpAssetProtocols.byName[asset.Protocol].(stpSpliceFundingCodec)
	if !ok {
		return nil, nil
	}
	payload, err := codec.encodeSpliceFunding(funding[asset.Protocol], entropy)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{asset.Protocol: payload}, nil
}

// This decoded view is immutable and bound to the signed peer request.
type stpPeerSpliceFunding struct {
	inventory map[string][]byte
	entropy   [32]byte
}

func decodeSTPSpliceFunding(asset *indexer.AssetName, funding map[string][]byte) (*stpPeerSpliceFunding, error) {
	if asset == nil {
		return nil, fmt.Errorf("missing splice funding asset")
	}
	codec, ok := stpAssetProtocols.byName[asset.Protocol].(stpSpliceFundingCodec)
	if !ok {
		if len(funding) != 0 {
			return nil, fmt.Errorf("unexpected %s splice funding", asset.Protocol)
		}
		return nil, nil
	}
	if len(funding) != 1 {
		return nil, fmt.Errorf("expected one %s splice funding payload", asset.Protocol)
	}
	proof, entropy, err := codec.decodeSpliceFunding(funding[asset.Protocol])
	if err != nil {
		return nil, err
	}
	return &stpPeerSpliceFunding{inventory: map[string][]byte{asset.Protocol: proof}, entropy: entropy}, nil
}

func (p *SplicingReservation) applyPeerSpliceFunding() {
	if evidence := p.ChannelEvidence; evidence != nil && evidence.peerFunding != nil {
		p.AssetFunding = cloneSTPAssetProofs(evidence.peerFunding.inventory)
		p.AssetEntropy = evidence.peerFunding.entropy
		return
	}
	if p.InReq != nil && p.NeedSendSplicingTx {
		// An ordinary splice on a mixed channel uses its local entropy.
		p.AssetEntropy = p.Channel.AssetEntropy
	}
}
