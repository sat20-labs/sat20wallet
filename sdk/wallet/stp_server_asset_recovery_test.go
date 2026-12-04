package wallet

import (
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

func TestSTPInactiveClientAuxiliaryKeepsOrdinaryRecovery(t *testing.T) {
	// This exercises dispatch and Bitcoin topology without a private
	// evidence provider. Actual asset commitment proofs are tested separately.
	left, _ := btcec.PrivKeyFromBytes([]byte{1})
	right, _ := btcec.PrivKeyFromBytes([]byte{2})
	redeem, pkScript, err := GetP2WSHscript(left.PubKey().SerializeCompressed(), right.PubKey().SerializeCompressed())
	if err != nil {
		t.Fatal(err)
	}
	channel := &Channel{ChannelInDB: *NewChannelInDB()}
	channel.IsInitiator = true
	channel.RedeemScript = redeem
	channel.LocalChanCfg.PaymentKey, channel.RemoteChanCfg.PaymentKey = left.PubKey(), right.PubKey()
	channel.AssetFunding = map[string][]byte{"rgb11": []byte("separate historical obligation, not current recovery material")}
	p := &Manager{}
	for _, hasCurrentServerProof := range []bool{false, true} {
		name := "historic-only"
		if hasCurrentServerProof {
			name = "current-proof-without-client-allocation"
		}
		t.Run(name, func(t *testing.T) {
			parent := wire.NewMsgTx(2)
			parent.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 3}, nil, nil))
			parent.AddTxOut(wire.NewTxOut(40_000, pkScript))
			var plans []stpPlannedAsset
			var proofs map[string][]byte
			if hasCurrentServerProof {
				// The empty RemoteOutputs represents a server-only allocation.
				// Accessing this opaque proof through any RGB verifier is an error.
				proofs = map[string][]byte{"rgb11": []byte("opaque current server-owned proof")}
				plans = []stpPlannedAsset{{protocol: rgb11STPProtocol{}, plan: &STPAssetPlan{Tx: parent, AssetProofs: proofs}}}
			}
			sweeps, err := p.createServerCommitmentOtherSweeps(channel, parent, plans, []uint32{0}, nil, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(sweeps) != 1 || sweeps[0] == nil || sweeps[0].CommitTx == nil ||
				len(sweeps[0].AssetProofs) != 0 || len(sweeps[0].CommitTx.TxIn) != 1 ||
				sweeps[0].CommitTx.TxIn[0].PreviousOutPoint != (wire.OutPoint{Hash: parent.TxHash(), Index: 0}) {
				t.Fatal("a non-client protocol obligation suppressed or changed the ordinary reserve recovery")
			}
			protocol, adapter, err := selectServerAssetRecovery(proofs)
			if err != nil {
				t.Fatal(err)
			}
			if hasCurrentServerProof != (adapter != nil && protocol == "rgb11") ||
				(!hasCurrentServerProof && (adapter != nil || protocol != "")) {
				t.Fatal("a historical journal selected a current adapter or a real current journal lost its adapter")
			}
		})
	}
}

func TestSTPAuxiliaryRecoveryDoesNotShareFeeInput(t *testing.T) {
	auxiliary := wire.NewMsgTx(2)
	auxiliary.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 1}, nil, nil))
	ordinary := wire.NewMsgTx(2)
	ordinary.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 2}, nil, nil))
	child := &CommitmentTx{CommitTx: auxiliary}
	if err := verifyServerRecoverySeparation(child, nil, []*CommitmentTx{{CommitTx: ordinary}}); err != nil {
		t.Fatalf("unrelated recovery inputs conflict: %v", err)
	}
	ordinary.TxIn[0].PreviousOutPoint = auxiliary.TxIn[0].PreviousOutPoint
	if err := verifyServerRecoverySeparation(child, nil, []*CommitmentTx{{CommitTx: ordinary}}); err == nil {
		t.Fatal("an ordinary sweep was allowed to compete for the auxiliary fee input")
	}
}

func TestSTPPlainAnchorConstructorRejectsAssetsRequiringProof(t *testing.T) {
	asset := &AssetName{AssetName: indexer.AssetName{Protocol: "rgb11", Type: indexer.ASSET_TYPE_FT, Ticker: "gold@abcd"}}
	if tx, err := CreateAnchorTx(nil, asset, nil, nil, nil, nil, false); tx != nil || err == nil || !strings.Contains(err.Error(), "proof-backed Anchor") {
		t.Fatalf("proofless Anchor was not rejected before construction: %v", err)
	}
}
