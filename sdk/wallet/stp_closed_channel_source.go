package wallet

import (
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// Optional private provenance from the old server-main retained across reopen.
type stpClosedChannelSourceAdapter interface {
	closedRestoreAssetOutput(*Manager, common.Wallet, string, AssetName, bool) (*TxOutput, AssetName, error)
	nextClosedCarrier(*Manager, common.Wallet, string, int, string, indexer.AssetName, map[string]*TxOutput) (string, error)
}

// This is part of the explicit reopen transaction, not a read-only evidence
// preparation. The existing backup retains the complete old signed obligation,
// including the dormant recovery branch, before c- can name a fresh channel.
func (p *Manager) preserveClosedChannelSource(channelID string) error {
	return p.preserveClosedSourceForWallet(channelID, p.GetWallet())
}

func (p *Manager) preserveClosedSourceForWallet(channelID string, owner common.Wallet) error {
	raw, err := p.GetDB().Read([]byte(GetChannelKey(channelID)))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var stored ChannelInDB
	if err := decodeLocalSTPChan(p.db, raw, &stored); err != nil {
		return err
	}
	remote := stored.RemoteCommitment
	if remote == nil || stored.Status != CS_CLOSED_FORCELY {
		return nil
	}
	retain := false
	for name, proof := range remote.AssetProofs {
		if _, ok := stpAssetProtocols.byName[name].(stpClosedChannelSourceAdapter); ok && len(proof) != 0 {
			retain = true
			break
		}
	}
	if !retain {
		return nil
	}
	if owner == nil || !stored.IsInitiator || stored.ChannelId != channelID ||
		stored.LocalWalletId != owner.GetId() || stored.LocalChanCfg.WalletId != owner.GetSubAccount() ||
		stored.LocalChanCfg.PaymentKey == nil || !stored.LocalChanCfg.PaymentKey.IsEqual(owner.GetPaymentPubKey()) ||
		remote.CommitTx == nil || stored.ClosingTx == nil || remote.CommitTx.TxID() != stored.ClosingTx.TxID() {
		return fmt.Errorf("closed asset source does not match the reopening account and peer commitment")
	}
	// No PrepareForSave or recovery loader: preserve the old DB bytes exactly.
	return p.GetDB().Write([]byte(GetChannelBackupKey(channelID)), append([]byte(nil), raw...))
}
