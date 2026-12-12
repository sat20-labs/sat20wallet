package wallet

import (
	"crypto/sha256"
	"fmt"
	"reflect"

	db "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgbSTPPrepared struct {
	ChannelID  string
	Generation int64
	Height     uint64
	TxID       string
	Old        rgbSTPPreparedSnap
	Next       rgbSTPPreparedSnap
}

type rgbSTPPreparedSnap struct {
	Funding []byte
	Closing []byte
	Local   rgbSTPRecoveryBranch
	Remote  rgbSTPRecoveryBranch
	Owner   int64
	Wallet  uint32
	Peer    []byte
	Keys    [2][]byte
	Entropy [32]byte
}

func rgbSTPPreparedFrom(c *ChannelInDB) (rgbSTPPreparedSnap, error) {
	local, err := rgbSTPBranch(c.LocalCommitment)
	if err != nil {
		return rgbSTPPreparedSnap{}, err
	}
	remote, err := rgbSTPBranch(c.RemoteCommitment)
	if err != nil {
		return rgbSTPPreparedSnap{}, err
	}
	return rgbSTPPreparedSnap{
		Funding: c.AssetFunding[rgb11wallet.Protocol], Closing: c.ClosingAssetProofs[rgb11wallet.Protocol],
		Local: local, Remote: remote, Owner: c.LocalWalletId, Wallet: c.LocalChanCfg.WalletId, Peer: c.PeerNodeId,
		Keys: [2][]byte{GobEncodePubKey(c.GetLocalPubKey()), GobEncodePubKey(c.GetRemotePubKey())}, Entropy: c.AssetEntropy,
	}, nil
}

func (s *rgbSTPPreparedSnap) mapProofs(f rgbSTPProofTransform) error {
	if err := mapRGBSTPProofs(f, &s.Funding, &s.Closing); err != nil {
		return err
	}
	if err := s.Local.mapProofs(f); err != nil {
		return err
	}
	return s.Remote.mapProofs(f)
}

func rgbSTPPreparedData(record *stpPreparedRecoveryRecord) (rgbSTPPrepared, error) {
	old, candidate := record.OldChannel, record.Candidate
	if old == nil || candidate == nil || old.ChannelId != record.ChannelID || candidate.ChannelId != record.ChannelID ||
		old.CommitHeight < 0 || candidate.CommitHeight != old.CommitHeight ||
		uint64(old.CommitHeight)+1 != record.Height || candidate.FundingTime != old.FundingTime {
		return rgbSTPPrepared{}, fmt.Errorf("invalid RGB prepared recovery binding")
	}
	left, err := rgbSTPPreparedFrom(old)
	if err != nil {
		return rgbSTPPrepared{}, err
	}
	right, err := rgbSTPPreparedFrom(candidate)
	if err != nil {
		return rgbSTPPrepared{}, err
	}
	if right.Remote.TxID != record.CommitTxID {
		return rgbSTPPrepared{}, fmt.Errorf("RGB prepared recovery is not the authorized parent")
	}
	return rgbSTPPrepared{ChannelID: record.ChannelID, Generation: candidate.FundingTime, Height: record.Height,
		TxID: record.CommitTxID, Old: left, Next: right}, nil
}

func (r rgbSTPPrepared) key() []byte {
	return []byte(fmt.Sprintf("%srgb11-stp-prepared-%s-%d-%d", GetDBKeyPrefix(), r.ChannelID, r.Generation, r.Height))
}

func stripRGBSTPSnapshot(c *ChannelInDB) *ChannelInDB {
	copy := *c
	copy.AssetFunding = hideRGBProof(c.AssetFunding)
	copy.ClosingAssetProofs = hideRGBProof(c.ClosingAssetProofs)
	copy.LocalCommitment = hideRGBSTPBranch(c.LocalCommitment)
	copy.RemoteCommitment = hideRGBSTPBranch(c.RemoteCommitment)
	return &copy
}

func writeRGBSTPPrepared(kv db.KVDB, record *stpPreparedRecoveryRecord) ([]byte, func(db.WriteBatch) error, error) {
	material, err := rgbSTPPreparedData(record)
	if err != nil {
		return nil, nil, err
	}
	leaves := make(rgbSTPProofLeaves)
	if err := material.Old.mapProofs(leaves.pack); err != nil {
		return nil, nil, err
	}
	if err := material.Next.mapProofs(leaves.pack); err != nil {
		return nil, nil, err
	}
	raw, err := EncodeToBytes(&material)
	if err != nil {
		return nil, nil, err
	}
	detached := *record
	detached.RGBRecoveryHash = sha256.Sum256(raw)
	detached.OldChannel = stripRGBSTPSnapshot(record.OldChannel)
	detached.Candidate = stripRGBSTPSnapshot(record.Candidate)
	data, err := EncodeToBytes(&detached)
	if err != nil {
		return nil, nil, err
	}
	return data, func(batch db.WriteBatch) error {
		if err := leaves.stage(kv, batch); err != nil {
			return err
		}
		return batch.Put(material.key(), raw)
	}, nil
}

func hydrateRGBSTPPrepared(c *ChannelInDB, snap rgbSTPPreparedSnap) error {
	if err := restoreRGBSTPBranch(c.LocalCommitment, snap.Local); err != nil {
		return err
	}
	if err := restoreRGBSTPBranch(c.RemoteCommitment, snap.Remote); err != nil {
		return err
	}
	restoreRGBProof(&c.AssetFunding, snap.Funding)
	restoreRGBProof(&c.ClosingAssetProofs, snap.Closing)
	return nil
}

// A READY inspection authenticates the reference but does not hydrate proofs.
func decodeSTPPrepared(kv db.KVDB, raw []byte, record *stpPreparedRecoveryRecord, hydrate bool) error {
	if err := DecodeFromBytes(raw, record); err != nil || record.RGBRecoveryHash == ([32]byte{}) {
		return err
	}
	want, err := rgbSTPPreparedData(record)
	if err != nil {
		return err
	}
	data, err := kv.Read(want.key())
	if err != nil || sha256.Sum256(data) != record.RGBRecoveryHash {
		return fmt.Errorf("RGB prepared recovery material is missing or invalid")
	}
	if !hydrate {
		return nil
	}
	var got rgbSTPPrepared
	if err := DecodeFromBytes(data, &got); err != nil {
		return err
	}
	loader := loadRGBSTPLeaves(kv)
	if err := got.Old.mapProofs(loader); err != nil {
		return err
	}
	if err := got.Next.mapProofs(loader); err != nil {
		return err
	}
	if err := hydrateRGBSTPPrepared(record.OldChannel, got.Old); err != nil {
		return err
	}
	if err := hydrateRGBSTPPrepared(record.Candidate, got.Next); err != nil {
		return err
	}
	want, err = rgbSTPPreparedData(record)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Errorf("RGB prepared recovery does not match the authorized record")
	}
	return nil
}
