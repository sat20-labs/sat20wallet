//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"math/bits"
	"slices"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
)

// This account client is for the local three-chain instance. The native
// commitment does not carry chain IDs. Pin the configured order separately
// from the heights supplied by the service.
func checkNativeBase(s indexapi.AccountStatus, p indexapi.PlanViewPage) error {
	genesis := chaincfg.RegressionNetParams.GenesisHash
	if genesis == nil || p.Base.Height != 0 || p.Base.Hash != *genesis || len(s.Rules.Enabled) != 2 ||
		!s.Rules.Enabled[s.Chain] || !s.Rules.Enabled[accounteth.Chain] ||
		!slices.Equal(p.Chains, []chainview.Activation{{Chain: s.Chain, Start: s.Rules.NativeStart}, {Chain: accounteth.Chain, Start: s.Rules.NativeStart}}) {
		return indexapi.ErrInstance
	}
	return nil
}

// The node verifies the canonical branch, witness commitment and consensus.
// The wallet independently binds the exact height table to transaction zero
// and the corresponding native header before deriving any E.
func readNativeFrame(chains []chainview.Activation, f chainview.Frame, p indexapi.NativeProof) (*wire.MsgTx, error) {
	var header wire.BlockHeader
	if len(p.Header) != wire.MaxBlockHeaderPayload || header.Deserialize(bytes.NewReader(p.Header)) != nil ||
		header.BlockHash() != f.Hash || header.PrevBlock != f.Parent ||
		len(p.Coinbase) > wire.MaxBlockPayload ||
		len(p.Siblings) > chainhash.HashSize*bits.Len(uint(wire.MaxBlockPayload)) {
		return nil, indexapi.ErrChanged
	}
	root, err := p.Root()
	if err != nil || root != header.MerkleRoot {
		return nil, indexapi.ErrChanged
	}
	var tx wire.MsgTx
	raw := bytes.NewReader(p.Coinbase)
	if tx.DeserializeNoWitness(raw) != nil || raw.Len() != 0 || tx.IsNativeXAP() ||
		len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint.Hash != (chainhash.Hash{}) ||
		tx.TxIn[0].PreviousOutPoint.Index != wire.MaxPrevOutIndex {
		return nil, indexapi.ErrChanged
	}
	var canonical bytes.Buffer
	if tx.SerializeNoWitness(&canonical) != nil || !bytes.Equal(canonical.Bytes(), p.Coinbase) {
		return nil, indexapi.ErrChanged
	}
	tips, err := chainview.ReadCommitment(chains, f.Height, tx.TxOut)
	if err != nil || !slices.Equal(tips, f.Tips) {
		return nil, indexapi.ErrChanged
	}
	return &tx, nil
}
