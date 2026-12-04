package wallet

import (
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

type AssetToOutput struct {
	AssetName *AssetName
	Outputs   []*TxOutput
}

type ChannelCommitmentV1 struct {

	// FundingUtxos 按总量切分为两部分
	LocalBalance  map[AssetName]*indexer.Decimal
	RemoteBalance map[AssetName]*indexer.Decimal
	// LocalBalance  int64
	// RemoteBalance int64

	// CommitTx is the latest version of the commitment state, broadcast
	// able by us.
	CommitTx       *wire.MsgTx
	AssetProofs    map[string][]byte
	RecoveryProofs map[string][]byte
	// AuxiliaryRecovery contains pre-authorized, protocol-owned recovery
	// children of this exact server commitment. These are not Others and
	// are never part of its default PrevTxs/NextTxs broadcast.
	AuxiliaryRecovery map[string]*CommitmentTx
	// RecoveryFeeIndexes identifies the plain reserve outputs created by STP.
	// Asset carriers and protocol-specific follow-up reserves are never fees.
	RecoveryFeeIndexes []uint32

	Revocation []byte // previous commitment tx revocation

	// CommitSig is one half of the signature required to fully complete
	// the script for the commitment transaction above. This is the
	// signature signed by the remote party for our version of the
	// commitment transactions.
	CommitSig [][]byte

	DeAnchorTx  *swire.MsgTx
	DeAnchorSig [][]byte

	PrevTxs []*wire.MsgTx // 在CommitTx之前需要广播的tx，已经签名
	NextTxs []*wire.MsgTx // 在CommitTx之后需要广播的tx，已经签名
}

type CommitmentTx struct {
	// CommitTx is the latest version of the commitment state, broadcast
	// able by us.
	CommitTx       *wire.MsgTx
	AssetProofs    map[string][]byte
	RecoveryProofs map[string][]byte

	// CommitSig is one half of the signature required to fully complete
	// the script for the commitment transaction above. This is the
	// signature signed by the remote party for our version of the
	// commitment transactions.
	CommitSig [][]byte

	DeAnchorTx  *swire.MsgTx
	DeAnchorSig [][]byte

	// PrevTxs are already signed and precede this package's CommitTx. In
	// Others, they can consume the main commitment's outputs and therefore
	// follow that main parent.
	PrevTxs []*wire.MsgTx
	NextTxs []*wire.MsgTx // 在本包CommitTx之后需要广播的tx，已经签名
}

type ChannelCommitment struct {
	ChannelCommitmentV1

	// Additional pre-signed commitment packages for other channel uses.
	// The current server-commit producer builds client recovery children of
	// this exact CommitTx, not competing spends of its funding inputs. Keep
	// them stored for recovery after the server parent is observed confirmed;
	// do not append them to a locally initiated main force-close broadcast.
	Others []*CommitmentTx
}

func NewChannelCommitment() *ChannelCommitment {
	return &ChannelCommitment{
		ChannelCommitmentV1: ChannelCommitmentV1{
			LocalBalance:  make(map[AssetName]*indexer.Decimal),
			RemoteBalance: make(map[AssetName]*indexer.Decimal),
		},
	}
}

// hasAuxiliaryAssetRecovery covers persisted recovery branches, even when
// their normal commitment proof has been lost and must not be bypassed.
func (p *ChannelCommitment) hasAuxiliaryAssetRecovery() bool {
	return p != nil && len(p.AuxiliaryRecovery) != 0
}

func (p *ChannelCommitment) setAuxiliaryAssetRecovery(protocol string, child *CommitmentTx) {
	p.AuxiliaryRecovery = nil
	if child != nil {
		p.AuxiliaryRecovery = map[string]*CommitmentTx{protocol: child}
	}
}
