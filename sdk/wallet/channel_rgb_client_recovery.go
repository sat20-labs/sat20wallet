package wallet

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

const rgbClientRecoveryBranch = "rgb-client-recovery"

func hasSTPRGBClientRecoveryContext(channel *Channel, commitment *ChannelCommitment) bool {
	return channel != nil && (len(channel.AssetFunding["rgb11"]) != 0 || hasRGBOwnerMaterial(channel)) ||
		commitment != nil && len(commitment.AssetProofs["rgb11"]) != 0
}

// This A1 package is deliberately one RGB transition. Reject an expanded
// chain rather than silently signing successors for which no signature slot
// or independently constructed proof is defined yet.
func rgbClientRecoveryFetcher(channel *Channel, parent *wire.MsgTx, recovery *CommitmentTx) (*txscript.MultiPrevOutFetcher, error) {
	if channel == nil || parent == nil || recovery == nil || recovery.CommitTx == nil ||
		len(recovery.PrevTxs) != 0 || len(recovery.NextTxs) != 0 || len(recovery.AssetProofs) != 1 || len(recovery.AssetProofs["rgb11"]) == 0 {
		return nil, fmt.Errorf("invalid RGB client recovery package")
	}
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	AddTxOutputsToPrevFetcher(fetcher, parent)
	seen := make(map[wire.OutPoint]bool)
	if len(recovery.CommitTx.TxIn) == 0 {
		return nil, fmt.Errorf("empty RGB client recovery")
	}
	for _, input := range recovery.CommitTx.TxIn {
		if input == nil || input.PreviousOutPoint.Hash != parent.TxHash() || seen[input.PreviousOutPoint] {
			return nil, fmt.Errorf("RGB client recovery is detached from its parent")
		}
		seen[input.PreviousOutPoint] = true
		previous := fetcher.FetchPrevOutput(input.PreviousOutPoint)
		if previous == nil || !bytes.Equal(previous.PkScript, channel.GetChannelPkScript()) {
			return nil, fmt.Errorf("RGB client recovery changed its channel spending branch")
		}
	}
	return fetcher, nil
}

// This validates existing bytes only. ReceiveRevocation is the activation gate:
// it has proved the old secret and signed punishment before calling this helper.
// The watchtower repeats the same binding before persisting the immutable record.
func (p *Manager) verifiedPunishRGBClientRecovery(channel *Channel, view *stpRGBEvidenceView) (*wire.MsgTx, error) {
	if channel == nil || channel.RemoteCommitment == nil {
		return nil, fmt.Errorf("missing revoked RGB commitment snapshot")
	}
	old := channel.RemoteCommitment
	if old.AuxiliaryRecovery["rgb11"] == nil {
		return nil, nil
	}
	if !channel.IsInitiator || old.CommitTx == nil || len(old.AssetProofs["rgb11"]) == 0 {
		return nil, fmt.Errorf("RGB punishment recovery is not bound to its old server commitment")
	}
	recovery := old.AuxiliaryRecovery["rgb11"]
	fetcher, err := rgbClientRecoveryFetcher(channel, old.CommitTx, recovery)
	if err != nil {
		return nil, err
	}
	if err := VerifySignedTx(recovery.CommitTx, fetcher); err != nil {
		return nil, fmt.Errorf("revoked RGB client recovery is not fully signed: %w", err)
	}
	protocol := rgb11STPProtocol{view: view}
	if _, err := protocol.VerifyChannelProof(p, channel, recovery.CommitTx, recovery.AssetProofs["rgb11"], STPOpPunish); err != nil {
		return nil, fmt.Errorf("revoked RGB client recovery proof: %w", err)
	}
	if view != nil {
		if err := view.complete(); err != nil {
			return nil, err
		}
	}
	return recovery.CommitTx, nil
}

func (protocol rgb11STPProtocol) initialServerAssetJournal(channel *Channel, proof []byte) ([]byte, error) {
	return initialSTPRGBChannelJournal(channel, proof, protocol.publishedPayRoot())
}

func (rgb11STPProtocol) finalizesCommitmentParent() {}

func (rgb11STPProtocol) auxiliaryRecoveryPrevouts(channel *Channel, parent *wire.MsgTx, child *CommitmentTx) (txscript.PrevOutputFetcher, error) {
	return rgbClientRecoveryFetcher(channel, parent, child)
}

func (rgb11STPProtocol) verifiedRevokedAssetRecovery(p *Manager, channel *Channel, view stpAssetEvidenceView) (*wire.MsgTx, error) {
	rgb, err := auxiliaryRGBView(view)
	if err != nil {
		return nil, err
	}
	return p.verifiedPunishRGBClientRecovery(channel, rgb)
}

func auxiliaryRGBView(view stpAssetEvidenceView) (*stpRGBEvidenceView, error) {
	if view == nil {
		return nil, nil
	}
	rgb, ok := view.(*stpRGBEvidenceView)
	if !ok || rgb == nil {
		return nil, fmt.Errorf("unexpected RGB auxiliary recovery evidence")
	}
	return rgb, nil
}
