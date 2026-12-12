package wallet

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/wire"
	db "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// RGB owns this recovery material. The signed journal remains the authority
// for Bitcoin and SatoshiNet authorization, including revocation ordering.
type rgbSTPRecovery struct {
	LeafRefs   bool
	ChannelID  string
	Generation int64
	Height     uint64
	Role       string
	Owner      int64
	Wallet     uint32
	Peer       []byte
	LocalKey   []byte
	PeerKey    []byte
	Entropy    [32]byte
	Funding    []byte
	Snapshot   []byte
	Closing    []byte
	Commitment rgbSTPRecoveryBranch
	Local      rgbSTPRecoveryBranch
	Remote     rgbSTPRecoveryBranch
}

type rgbSTPRecoveryBranch struct {
	TxID     string
	Asset    []byte
	Recovery []byte
	Other    []rgbSTPRecoveryBranch
	Aux      []rgbSTPRecoveryBranch
}

func rgbSTPTxID(tx *wire.MsgTx) (string, error) {
	if tx == nil {
		return "", nil // A snapshot may not yet have its opposite branch.
	}
	for _, input := range tx.TxIn {
		if input == nil {
			return "", fmt.Errorf("RGB recovery transaction has nil input")
		}
	}
	for _, output := range tx.TxOut {
		if output == nil {
			return "", fmt.Errorf("RGB recovery transaction has nil output")
		}
	}
	return tx.TxID(), nil
}

func rgbSTPBranch(c *ChannelCommitment) (rgbSTPRecoveryBranch, error) {
	if c == nil {
		return rgbSTPRecoveryBranch{}, nil
	}
	id, err := rgbSTPTxID(c.CommitTx)
	if err != nil {
		return rgbSTPRecoveryBranch{}, err
	}
	result := rgbSTPRecoveryBranch{TxID: id, Asset: c.AssetProofs[rgb11wallet.Protocol],
		Recovery: c.RecoveryProofs[rgb11wallet.Protocol]}
	for _, tx := range c.Others {
		child, err := rgbSTPChild(tx)
		if err != nil {
			return rgbSTPRecoveryBranch{}, fmt.Errorf("RGB recovery sweep: %w", err)
		}
		result.Other = append(result.Other, child)
	}
	if tx := c.AuxiliaryRecovery[rgb11wallet.Protocol]; tx != nil {
		child, err := rgbSTPChild(tx)
		if err != nil {
			return rgbSTPRecoveryBranch{}, fmt.Errorf("RGB auxiliary recovery: %w", err)
		}
		result.Aux = []rgbSTPRecoveryBranch{child}
	}
	return result, nil
}

func rgbSTPChild(c *CommitmentTx) (rgbSTPRecoveryBranch, error) {
	if c == nil {
		return rgbSTPRecoveryBranch{}, nil
	}
	id, err := rgbSTPTxID(c.CommitTx)
	if err != nil {
		return rgbSTPRecoveryBranch{}, err
	}
	return rgbSTPRecoveryBranch{TxID: id, Asset: c.AssetProofs[rgb11wallet.Protocol],
		Recovery: c.RecoveryProofs[rgb11wallet.Protocol]}, nil
}

func rgbSTPMaterial(record *stpCommitmentRecord) (rgbSTPRecovery, error) {
	if record.Channel == nil || record.Commitment == nil || record.Commitment.CommitTx == nil ||
		record.Channel.ChannelId != record.ChannelID || record.Channel.CommitHeight < 0 ||
		uint64(record.Channel.CommitHeight)+1 != record.Height ||
		(record.Role != "local" && record.Role != "remote") {
		return rgbSTPRecovery{}, fmt.Errorf("invalid RGB commitment recovery context")
	}
	snapshot := record.Channel
	commitment, err := rgbSTPBranch(record.Commitment)
	if err != nil {
		return rgbSTPRecovery{}, err
	}
	local, err := rgbSTPBranch(snapshot.LocalCommitment)
	if err != nil {
		return rgbSTPRecovery{}, fmt.Errorf("RGB local recovery snapshot: %w", err)
	}
	remote, err := rgbSTPBranch(snapshot.RemoteCommitment)
	if err != nil {
		return rgbSTPRecovery{}, fmt.Errorf("RGB remote recovery snapshot: %w", err)
	}
	return rgbSTPRecovery{
		ChannelID: record.ChannelID, Generation: snapshot.FundingTime, Height: record.Height, Role: record.Role,
		Owner: snapshot.LocalWalletId, Wallet: snapshot.LocalChanCfg.WalletId, Peer: snapshot.PeerNodeId,
		LocalKey: GobEncodePubKey(snapshot.GetLocalPubKey()), PeerKey: GobEncodePubKey(snapshot.GetRemotePubKey()),
		Entropy: record.AssetEntropy,
		Funding: record.AssetFunding[rgb11wallet.Protocol], Snapshot: snapshot.AssetFunding[rgb11wallet.Protocol],
		Closing: snapshot.ClosingAssetProofs[rgb11wallet.Protocol], Commitment: commitment,
		Local: local, Remote: remote,
	}, nil
}

func (r rgbSTPRecovery) key() []byte {
	return []byte(fmt.Sprintf("%srgb11-stp-recovery-%s-%d-%d-%s", GetDBKeyPrefix(), r.ChannelID,
		r.Generation, r.Height, r.Role))
}

func stageRGBSTPRecovery(kv db.KVDB, batch db.WriteBatch, record *stpCommitmentRecord) error {
	if !record.RGBRecovery {
		return nil
	}
	if len(record.rgbRecoveryKey) == 0 || len(record.rgbRecoveryRaw) == 0 ||
		record.RGBRecoveryHash == ([32]byte{}) {
		return fmt.Errorf("RGB commitment recovery is not staged")
	}
	if err := record.rgbRecoveryLeaves.stage(kv, batch); err != nil {
		return err
	}
	return batch.Put(record.rgbRecoveryKey, record.rgbRecoveryRaw)
}

func readRGBSTPRecovery(kv db.KVDB, record *stpCommitmentRecord) error {
	if !record.RGBRecovery {
		if record.RGBRecoveryHash != ([32]byte{}) {
			return fmt.Errorf("RGB commitment recovery reference has no owner")
		}
		return nil // Older records have no independent RGB authority.
	}
	want, err := rgbSTPMaterial(record)
	if err != nil {
		return err
	}
	raw, err := kv.Read(want.key())
	if err != nil {
		return fmt.Errorf("RGB commitment recovery material is unavailable: %v", err)
	}
	if record.RGBRecoveryHash != ([32]byte{}) && sha256.Sum256(raw) != record.RGBRecoveryHash {
		return fmt.Errorf("RGB commitment recovery material hash differs")
	}
	var got rgbSTPRecovery
	if err := DecodeFromBytes(raw, &got); err != nil {
		return fmt.Errorf("decode RGB commitment recovery material: %w", err)
	}
	if got.LeafRefs {
		if err := got.mapProofs(loadRGBSTPLeaves(kv)); err != nil {
			return err
		}
		got.LeafRefs = false
	}
	if record.RGBRecoveryHash != ([32]byte{}) {
		if err := hydrateRGBSTPRecovery(record, got); err != nil {
			return err
		}
		want, err = rgbSTPMaterial(record)
		if err != nil {
			return err
		}
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Errorf("RGB recovery material differs from the signed commitment")
	}
	return nil
}

func decodeSTPJournal(kv db.KVDB, raw []byte, record *stpCommitmentRecord) error {
	if err := DecodeFromBytes(raw, record); err != nil {
		return err
	}
	return readRGBSTPRecovery(kv, record)
}

func hideRGBProof(proofs map[string][]byte) map[string][]byte {
	if _, ok := proofs[rgb11wallet.Protocol]; !ok {
		return proofs
	}
	out := maps.Clone(proofs)
	delete(out, rgb11wallet.Protocol)
	return out
}

func restoreRGBProof(proofs *map[string][]byte, raw []byte) {
	if len(raw) == 0 {
		return
	}
	if *proofs == nil {
		*proofs = make(map[string][]byte)
	}
	(*proofs)[rgb11wallet.Protocol] = raw
}

func hideRGBSTPChild(c *CommitmentTx) *CommitmentTx {
	if c == nil {
		return nil
	}
	out := *c
	out.AssetProofs = hideRGBProof(c.AssetProofs)
	out.RecoveryProofs = hideRGBProof(c.RecoveryProofs)
	return &out
}

func hideRGBSTPBranch(c *ChannelCommitment) *ChannelCommitment {
	if c == nil {
		return nil
	}
	out := *c
	out.AssetProofs = hideRGBProof(c.AssetProofs)
	out.RecoveryProofs = hideRGBProof(c.RecoveryProofs)
	out.Others = slices.Clone(c.Others)
	for i, child := range out.Others {
		out.Others[i] = hideRGBSTPChild(child)
	}
	if child, ok := c.AuxiliaryRecovery[rgb11wallet.Protocol]; ok {
		out.AuxiliaryRecovery = maps.Clone(c.AuxiliaryRecovery)
		out.AuxiliaryRecovery[rgb11wallet.Protocol] = hideRGBSTPChild(child)
	}
	return &out
}

func restoreRGBSTPChild(c *CommitmentTx, branch rgbSTPRecoveryBranch) error {
	if c == nil {
		if branch.TxID != "" || len(branch.Asset) != 0 || len(branch.Recovery) != 0 {
			return fmt.Errorf("RGB recovery child is missing")
		}
		return nil
	}
	restoreRGBProof(&c.AssetProofs, branch.Asset)
	restoreRGBProof(&c.RecoveryProofs, branch.Recovery)
	return nil
}

func restoreRGBSTPBranch(c *ChannelCommitment, branch rgbSTPRecoveryBranch) error {
	if c == nil {
		if !reflect.DeepEqual(branch, rgbSTPRecoveryBranch{}) {
			return fmt.Errorf("RGB recovery commitment branch is missing")
		}
		return nil
	}
	if len(c.Others) != len(branch.Other) || len(branch.Aux) > 1 {
		return fmt.Errorf("RGB recovery child layout changed")
	}
	for i, child := range c.Others {
		if err := restoreRGBSTPChild(child, branch.Other[i]); err != nil {
			return err
		}
	}
	if len(branch.Aux) == 1 {
		if err := restoreRGBSTPChild(c.AuxiliaryRecovery[rgb11wallet.Protocol], branch.Aux[0]); err != nil {
			return err
		}
	}
	restoreRGBProof(&c.AssetProofs, branch.Asset)
	restoreRGBProof(&c.RecoveryProofs, branch.Recovery)
	return nil
}

func freezeRGBSTPRecovery(record *stpCommitmentRecord) error {
	if !record.RGBRecovery {
		return nil
	}
	material, err := rgbSTPMaterial(record)
	if err != nil {
		return err
	}
	record.rgbRecoveryLeaves = make(rgbSTPProofLeaves)
	if err := material.mapProofs(record.rgbRecoveryLeaves.pack); err != nil {
		return err
	}
	material.LeafRefs = true
	raw, err := EncodeToBytes(&material)
	if err != nil {
		return err
	}
	record.RGBRecoveryHash = sha256.Sum256(raw)
	record.rgbRecoveryRaw = raw
	record.rgbRecoveryKey = material.key()
	return nil
}

// The runtime snapshot is never changed while writing its signed-only clone.
// The exact RGB record hash stays unchanged when only the revocation bit changes.
func encodeSTPJournal(record *stpCommitmentRecord) ([]byte, error) {
	if record.RGBRecoveryHash == ([32]byte{}) {
		return EncodeToBytes(record)
	}
	clear := *record
	snapshot := *record.Channel
	clear.Channel = &snapshot
	clear.AssetFunding = hideRGBProof(record.AssetFunding)
	clear.Commitment = hideRGBSTPBranch(record.Commitment)
	snapshot.AssetFunding = hideRGBProof(snapshot.AssetFunding)
	snapshot.ClosingAssetProofs = hideRGBProof(snapshot.ClosingAssetProofs)
	snapshot.LocalCommitment = hideRGBSTPBranch(snapshot.LocalCommitment)
	snapshot.RemoteCommitment = hideRGBSTPBranch(snapshot.RemoteCommitment)
	return EncodeToBytes(&clear)
}

func hydrateRGBSTPRecovery(record *stpCommitmentRecord, material rgbSTPRecovery) error {
	if err := restoreRGBSTPBranch(record.Commitment, material.Commitment); err != nil {
		return err
	}
	if err := restoreRGBSTPBranch(record.Channel.LocalCommitment, material.Local); err != nil {
		return err
	}
	if err := restoreRGBSTPBranch(record.Channel.RemoteCommitment, material.Remote); err != nil {
		return err
	}
	restoreRGBProof(&record.AssetFunding, material.Funding)
	restoreRGBProof(&record.Channel.AssetFunding, material.Snapshot)
	restoreRGBProof(&record.Channel.ClosingAssetProofs, material.Closing)
	return nil
}
