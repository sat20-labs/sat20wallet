package wallet

import (
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

// Some assets need a locally recoverable destination before a splice-out
// signature can escape, independently of the channel's own settlement.
type stpSpliceRecipient interface {
	checkSpliceRecipient(*Manager, *Channel, string) error
	protectSpliceRecipient(*Manager, *SplicingReservation, *wire.MsgTx) error
	settleSpliceRecipient(*Manager, *SplicingReservation, func() error, func(indexer.WriteBatch) error) error
}

func splicingRecipientProtocol(asset *AssetName) stpSpliceRecipient {
	if asset == nil {
		return nil
	}
	recipient, _ := stpAssetProtocols.byName[asset.Protocol].(stpSpliceRecipient)
	return recipient
}
