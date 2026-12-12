package wallet

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/stretchr/testify/require"
)

type crossLayerPreviewNode struct {
	NodeRPCClient
	deployed []string
	listErr  error
	probed   []string
}

func (n *crossLayerPreviewNode) GetDeployedContractsReq() ([]string, error) {
	return n.deployed, n.listErr
}

func (n *crossLayerPreviewNode) GetContractStatusReq(url string) (string, error) {
	n.probed = append(n.probed, url)
	if !slices.Contains(n.deployed, url) {
		return "", fmt.Errorf("contract %s not found", url)
	}
	return "{}", nil
}

func TestCrossLayerPreviewAndSubmissionSelectCurrentCoreChannel(t *testing.T) {
	peer, _ := btcec.PrivKeyFromBytes([]byte{1})
	node := &crossLayerPreviewNode{}
	m := &Manager{
		wallet:     &channelAssetPreviewWallet{pub: peer.PubKey()},
		serverNode: &Node{Pubkey: peer.PubKey(), client: node},
	}
	asset := "rgb11:f:sample@fa12"
	core := m.GetCoreChannelAddr()
	require.NotEmpty(t, core)
	wantAMM := GenerateContractURl(core, asset, TEMPLATE_CONTRACT_AMM)
	wantTranscend := GenerateContractURl(core, asset, TEMPLATE_CONTRACT_TRANSCEND)
	otherAMM := GenerateContractURl("other-core-subaccount-channel", asset, TEMPLATE_CONTRACT_AMM)
	otherTranscend := GenerateContractURl("other-core-subaccount-channel", asset, TEMPLATE_CONTRACT_TRANSCEND)

	for _, tc := range []struct {
		name   string
		urls   []string
		want   string
		probes []string
	}{
		{"wrong channel AMM never masks current Transcend", []string{otherAMM, wantTranscend}, wantTranscend, []string{wantAMM, wantTranscend}},
		{"current AMM retains priority", []string{otherAMM, wantTranscend, wantAMM}, wantAMM, []string{wantAMM}},
		{"same asset on other channels is not deployed here", []string{otherAMM, otherTranscend}, "", []string{wantAMM, wantTranscend}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node.deployed = tc.urls
			node.probed = nil
			preview, err := m.GetCrossLayerContractURL(asset)
			require.NoError(t, err)
			require.Equal(t, tc.want, preview)
			require.Empty(t, node.probed, "read-only lookup needs only the deployed list")
			submission, runtime := m.getCrossLayerContractRuntime(core, asset)
			require.Equal(t, preview, submission)
			require.Equal(t, tc.probes, node.probed)
			if preview == "" {
				require.Nil(t, runtime)
			} else {
				require.NotNil(t, runtime)
			}
		})
	}
	node.listErr = errors.New("unreachable core")
	_, err := m.GetCrossLayerContractURL(asset)
	require.ErrorIs(t, err, node.listErr, "an unavailable list must not be turned into a deployment offer")
}
