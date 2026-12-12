package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

func (rgb11STPProtocol) assetNoticeStages() map[string]string {
	return map[string]string{
		RGB11DepositPrepareAction:     wwire.ContractDepositPrepare,
		RGB11DepositPeerPrepareAction: wwire.ContractDepositPeerPrepare,
	}
}

func (protocol rgb11STPProtocol) handleAssetNotice(ctx context.Context, p *Manager, req *wwire.ActionResultNotify, raw []byte, services STPAssetNoticeServices) error {
	if services.FindContract == nil {
		return fmt.Errorf("invalid RGB11 contract deposit notification")
	}
	var deposit RGB11ContractDeposit
	if err := json.Unmarshal(raw, &deposit); err != nil {
		return err
	}
	contract := services.FindContract(deposit.Intent.ContractURL)
	if contract == nil || contract.GetAssetName() == nil || contract.GetAssetName().Protocol != protocol.Protocol() ||
		contract.URL() != deposit.Intent.ContractURL || contract.GetAssetName().String() != deposit.Intent.AssetName {
		return fmt.Errorf("RGB11 deposit contract identity mismatch")
	}
	base := contract.GetRuntimeBase()
	peerStage := req.Action == wwire.ContractDepositPeerPrepare
	if peerStage && !bytes.Equal(req.PubKey, base.RemotePubKey) {
		return fmt.Errorf("RGB11 deposit acknowledgement is not from the other channel owner")
	}
	if !base.IsActive() {
		pool, ok := contract.(*LaunchPoolContractRunTime)
		if !ok || pool.HasRun != 0 {
			return fmt.Errorf("not an installing RGB launchpool")
		}
	}
	if err := p.ReceiveRGB11ContractDeposit(ctx, contract, &deposit); err != nil {
		return err
	}
	if peerStage {
		return nil
	}
	if services.PeerKey == nil || services.Relay == nil {
		return fmt.Errorf("invalid RGB11 deposit action")
	}
	peer := services.PeerKey()
	if len(peer) == 0 || !bytes.Equal(peer, base.RemotePubKey) {
		return fmt.Errorf("RGB11 deposit's fixed peer is unavailable")
	}
	return services.Relay(base.GetLocalWallet(), RGB11DepositPeerPrepareAction, string(raw))
}
