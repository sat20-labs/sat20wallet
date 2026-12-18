package wallet

import (
	"crypto/sha256"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	db "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

var errCloseSettlementPending = errRGB11SpliceInPending

type rgbForceCloseArchive struct {
	ChannelID   string
	FundingTime int64
	Reservation int64
	Wallet      common.WalletId
	WTx         string
	Package     [32]byte
	Proof       []byte
}

// A stored close has an exact local proof reference. All other obligations
// still pass through the ordinary channel settlement and verification path.
func hasCloseProof(record *ClosingDataInDB) bool {
	return record.RGBProofRef != ([32]byte{})
}

func (p *Manager) confirmedCloseHeight(record *ClosingDataInDB) (int64, bool) {
	ready, ok := p.forceCloseReady(record.RGBProofRef)
	return ready.Mined.Height, ok
}

func remainingCloseProofs(record *ClosingDataInDB, proofs map[string][]byte) map[string][]byte {
	if hasCloseProof(record) {
		return hideRGBProof(proofs)
	}
	return proofs
}

func (p *Manager) importOtherCloseFunding(channel *Channel) error {
	for name, raw := range channel.AssetFunding {
		if name != rgb11wallet.Protocol && len(raw) != 0 {
			return p.importPreparedFundingBy(channel, rgb11wallet.Protocol, true)
		}
	}
	return nil
}

func clearCloseProof(record *ClosingDataInDB) { record.RGBProofRef = [32]byte{} }

func (p *Manager) saveCloseBackup(frame *ChannelInDB) error {
	return savePayChannelBackup(p.db, frame, canStoreRGBChan(frame))
}

func protectCloseWitness(c *Channel, tx *wire.MsgTx) *wire.MsgTx {
	if ref := c.rgbOwnerRef.Load(); ref != nil && missingLiveRGBBranch(c, ref) {
		// Verification installs the peer witness. Keep the signed graph immutable.
		return tx.Copy()
	}
	return tx
}

func cloneCloseSnapshot(frame *ChannelInDB) (ChannelInDB, error) {
	var candidate ChannelInDB
	raw, err := EncodeToBytes(frame)
	if err != nil {
		return candidate, err
	}
	err = DecodeFromBytes(raw, &candidate)
	return candidate, err
}

func (p *Manager) sweepCommitmentFrame(channel *Channel) (*ChannelCommitment, error) {
	if channel == nil || channel.LocalCommitment == nil {
		return nil, fmt.Errorf("missing sweep commitment")
	}
	ref := channel.rgbOwnerRef.Load()
	if ref == nil || !missingLiveRGBBranch(channel, ref) {
		return channel.LocalCommitment, nil
	}
	if !ref.matches(&channel.ChannelInDB) {
		return nil, errSTPRGBEvidenceMissing
	}
	frame, err := p.detachedRGBChannel(ref)
	if err != nil {
		return nil, err
	}
	commitment := frame.LocalCommitment
	if !equalRGBSignedBranch(channel.LocalCommitment, commitment) {
		return nil, errSTPRGBEvidenceMissing
	}
	return commitment, nil
}

func capturePeerCloseSnapshot(channel *Channel) (func(*Manager) (*ChannelInDB, error), func() bool) {
	ref := channel.rgbOwnerRef.Load()
	if ref == nil || !ref.matches(&channel.ChannelInDB) {
		return nil, nil
	}
	return func(p *Manager) (*ChannelInDB, error) {
			return p.detachedRGBChannel(ref)
		}, func() bool {
			return channel.rgbOwnerRef.Load() == ref
		}
}

type stpStageCloseSnapshot func(db.WriteBatch, *ChannelInDB, *ClosingDataInDB) ([]byte, func(), error)

func (p *Manager) prepareCloseSnapshot(channel *Channel) (ChannelInDB, stpStageCloseSnapshot, error) {
	owner := channel.rgbOwnerRef.Load()
	frame := &channel.ChannelInDB
	if owner == nil && !canStoreRGBChan(frame) {
		candidate, err := cloneCloseSnapshot(frame)
		return candidate, nil, err
	}
	reuseOwner := owner != nil && missingLiveRGBBranch(channel, owner)
	candidate := *frame
	if reuseOwner {
		if _, err := p.checkRGBSignedPhase(channel, owner); err != nil {
			return ChannelInDB{}, nil, err
		}
	} else {
		var err error
		frame, err = p.channelFundingFrame(channel, nil)
		if err != nil {
			return ChannelInDB{}, nil, err
		}
		candidate, err = cloneCloseSnapshot(frame)
		if err != nil {
			return ChannelInDB{}, nil, err
		}
	}
	return candidate, func(batch db.WriteBatch, candidate *ChannelInDB, next *ClosingDataInDB) ([]byte, func(), error) {
		var raw []byte
		var ref [32]byte
		var err error
		if reuseOwner {
			ref = owner.proof
			raw, err = rgbSignedPhaseBytes(candidate, ref)
			if err == nil {
				err = p.stageRGBCloseProof(batch, candidate, next)
			}
		} else if canStoreRGBChan(candidate) {
			var stage func(db.WriteBatch) error
			raw, stage, err = stageRGBChanDisk(p.db, candidate, &ref)
			if err == nil {
				err = stage(batch)
			}
			if err == nil {
				err = p.stageRGBCloseProof(batch, candidate, next)
			}
		} else {
			raw, err = EncodeToBytes(candidate)
		}
		if err != nil {
			return nil, nil, err
		}
		return raw, func() {
			if frame != &channel.ChannelInDB {
				channel.AssetFunding = hideRGBProof(candidate.AssetFunding)
			}
			if reuseOwner {
				channel.advanceRGBPhaseRef(owner, ref)
			} else {
				channel.setRGBOwnerRef(ref, candidate)
			}
		}, nil
	}, nil
}

func (p *Manager) sameStoredCloseProofs(channel *ChannelInDB, previous, next *ClosingDataInDB) (bool, error) {
	if previous.RGBProofRef == next.RGBProofRef {
		return equalSTPAssetProofs(previous.AssetProofs, next.AssetProofs), nil
	}
	if previous.RGBProofRef != ([32]byte{}) && next.RGBProofRef != ([32]byte{}) {
		return false, nil
	}
	previousProof, err := p.forceCloseProofMap(channel, previous)
	if err != nil {
		return false, err
	}
	nextProof, err := p.forceCloseProofMap(channel, next)
	if err != nil {
		return false, err
	}
	return equalSTPAssetProofs(previousProof, nextProof), nil
}

func rgbForceCloseKey(ref [32]byte) []byte {
	return []byte(fmt.Sprintf("%srgb11-force-close-%x", GetDBKeyPrefix(), ref))
}

func rgbCloseSignedHash(data *ClosingDataInDB) ([32]byte, error) {
	txs, err := forceClosePackage(data)
	if err != nil {
		return [32]byte{}, err
	}
	h := sha256.New()
	if data.DeAnchorTx != nil {
		h.Write([]byte(data.DeAnchorTx.TxID()))
	}
	for _, tx := range txs {
		wtx := tx.WitnessHash()
		h.Write(wtx[:])
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

func (p *Manager) stageRGBCloseProof(batch db.WriteBatch, c *ChannelInDB, data *ClosingDataInDB) error {
	raw := data.AssetProofs[rgb11wallet.Protocol]
	if len(raw) == 0 {
		return nil
	}
	leaves := make(rgbSTPProofLeaves)
	proof, err := leaves.pack(raw)
	if err != nil {
		return err
	}
	signed, err := rgbCloseSignedHash(data)
	if err != nil {
		return err
	}
	archive := rgbForceCloseArchive{ChannelID: c.ChannelId, FundingTime: c.FundingTime, Reservation: data.Id,
		Wallet: data.WalletId, WTx: data.CloseTx.WitnessHash().String(), Package: signed, Proof: proof}
	encoded, err := EncodeToBytes(&archive)
	if err != nil {
		return err
	}
	if err := leaves.stage(p.db, batch); err != nil {
		return err
	}
	data.RGBProofRef = sha256.Sum256(encoded)
	if err := batch.Put(rgbForceCloseKey(data.RGBProofRef), encoded); err != nil {
		return err
	}
	data.AssetProofs = hideRGBProof(data.AssetProofs)
	return nil
}

func (p *Manager) readRGBCloseProof(c *ChannelInDB, data *ClosingDataInDB) ([]byte, error) {
	if data.RGBProofRef == ([32]byte{}) {
		return data.AssetProofs[rgb11wallet.Protocol], nil
	}
	if c == nil || data.CloseTx == nil || len(data.AssetProofs[rgb11wallet.Protocol]) != 0 {
		return nil, errSTPRGBEvidenceMissing
	}
	encoded, err := p.db.Read(rgbForceCloseKey(data.RGBProofRef))
	if err != nil || sha256.Sum256(encoded) != data.RGBProofRef {
		return nil, fmt.Errorf("RGB force-close owner archive is unavailable")
	}
	var archive rgbForceCloseArchive
	if err := DecodeFromBytes(encoded, &archive); err != nil {
		return nil, err
	}
	if archive.ChannelID != c.ChannelId || archive.ChannelID != data.ChannelId || archive.FundingTime != c.FundingTime ||
		archive.Reservation != data.Id || archive.Wallet != data.WalletId ||
		archive.WTx != data.CloseTx.WitnessHash().String() || len(archive.Proof) != sha256.Size {
		return nil, errSTPRGBEvidenceMissing
	}
	if archive.Package != ([32]byte{}) {
		signed, err := rgbCloseSignedHash(data)
		if err != nil || archive.Package != signed {
			return nil, errSTPRGBEvidenceMissing
		}
	}
	return loadRGBSTPLeaves(p.db)(archive.Proof)
}

func (p *Manager) forceCloseProofMap(c *ChannelInDB, data *ClosingDataInDB) (map[string][]byte, error) {
	if data.RGBProofRef == ([32]byte{}) {
		return data.AssetProofs, nil
	}
	raw, err := p.readRGBCloseProof(c, data)
	if err != nil {
		return nil, err
	}
	result := cloneSTPAssetProofs(data.AssetProofs)
	restoreRGBProof(&result, raw)
	return result, nil
}
