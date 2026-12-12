package wallet

import (
	"crypto/sha256"
	"fmt"

	db "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// PrepareRGBCoopClose pins owner-published exact funding before the STP
// channel lock. The close constructs a new candidate, not a new L1 input.
func (p *Manager) PrepareRGBCoopClose(channel *Channel) (*ChannelReservationEvidence, error) {
	if channel == nil || !channel.IsPrivateChannel() {
		return nil, nil
	}
	root, err := p.needRGBSTPPayIndex(channel, rgb11wallet.Protocol, true)
	if err != nil || root == nil {
		return nil, err
	}
	facts, err := p.prepPublishedRGBPay(channel, nil, nil, root)
	if err != nil {
		return nil, err
	}
	facts.coopClose = true
	return wrapChannelReservationEvidence(rgb11wallet.Protocol, facts, facts.useView().complete())
}

func (p *Manager) CheckRGBCoopClose(e *ChannelReservationEvidence) error {
	if e == nil {
		return nil
	}
	return completeSTPAssetView(e.useView())
}

// SaveRGBCoopClose commits the already signed local private close and its
// owner reference before either chain can observe the transaction. It does
// not change the cooperative protocol, external backup or ordinary fallback.
func (p *Manager) SaveRGBCoopClose(resv *ClosingReservation) (bool, error) {
	if resv == nil || resv.Channel == nil {
		return false, nil
	}
	c := resv.Channel
	if len(c.ClosingAssetProofs[rgb11wallet.Protocol]) == 0 {
		return false, nil
	}
	owner := c.rgbOwnerRef.Load()
	reuseOwner := owner != nil && missingLiveRGBBranch(c, owner)
	frame := &c.ChannelInDB
	if !reuseOwner {
		var err error
		frame, err = p.rgbFundingFrame(c, resv.CloseEvidence.useView())
		if err != nil {
			return true, err
		}
		if !canStoreRGBChan(frame) {
			return false, nil
		}
	}
	if resv.CloseTx == nil || !resv.CloseTx.HasWitness() || resv.DeAnchorTx == nil ||
		c.Status != CS_CLOSING_STARTED || resv.Id == 0 || c.UpdateTime != resv.Id || resv.ChannelId != c.ChannelId {
		return true, fmt.Errorf("invalid signed cooperative close")
	}
	next := resv.ClosingDataInDB
	next.Status = ResvStatus(CS_CLOSING_STARTED)
	next.AssetProofs = cloneSTPAssetProofs(c.ClosingAssetProofs)
	if err := frame.PrepareForSave(); err != nil {
		return true, err
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return true, err
	}
	defer batch.Close()
	if err := p.stageRGBCloseProof(batch, frame, &next); err != nil {
		return true, err
	}
	row, err := EncodeToBytes(&next)
	if err != nil {
		return true, err
	}
	key := GetChannelKey(c.ChannelId)
	var ref [32]byte
	var channelRaw []byte
	if reuseOwner {
		closingLeaf := sha256.Sum256(c.ClosingAssetProofs[rgb11wallet.Protocol])
		channelRaw, ref, err = p.stageRGBCoopGraph(batch, c, owner, closingLeaf)
	} else {
		var stage func(db.WriteBatch) error
		channelRaw, stage, err = stageRGBChanDisk(p.db, frame, &ref)
		if err == nil {
			err = stage(batch)
		}
	}
	if err != nil {
		return true, err
	}
	if err := batch.Put([]byte(key), channelRaw); err != nil {
		return true, err
	}
	if err := batch.Put([]byte(GetResvKey(RESV_TYPE_CLOSE, next.Id)), row); err != nil {
		return true, err
	}
	if err := p.flushChannelInputClaims(batch, key, frame); err != nil {
		return true, err
	}
	resv.ClosingDataInDB = next
	if frame != &c.ChannelInDB {
		c.LocalAssetsMerkleRoot, c.RemoteAssetsMerkleRoot, c.ChannelHash =
			frame.LocalAssetsMerkleRoot, frame.RemoteAssetsMerkleRoot, frame.ChannelHash
	}
	if reuseOwner {
		c.advanceRGBPhaseRef(owner, ref)
	} else {
		c.setRGBOwnerRef(ref, frame)
	}
	if err := dropRGBCoopMirror(resv, c); err != nil {
		return true, err
	}
	p.backupChannel(c)
	return true, nil
}

// Cooperative close only adds its own proof leaf to an unchanged exact
// signed inventory/commitment graph. The previous owner's leaves stay opaque.
func (p *Manager) stageRGBCoopGraph(batch db.WriteBatch, c *Channel, ref *rgbChanOwnerRef, closingLeaf [32]byte) ([]byte, [32]byte, error) {
	prior, archive, err := p.readRGBGraph(c, ref)
	if err != nil {
		return nil, [32]byte{}, err
	}
	var material rgbSTPChannelArchive
	if err := DecodeFromBytes(archive, &material); err != nil {
		return nil, [32]byte{}, err
	}
	if prior.Status != CS_READY || material.ChannelID != c.ChannelId || material.Generation != c.FundingTime ||
		material.Height != c.CommitHeight || len(material.Snapshot.Closing) != 0 {
		return nil, [32]byte{}, errSTPRGBEvidenceMissing
	}
	// The signed closing reservation already staged this exact leaf in
	// the same atomic batch. The channel archive only attaches its ref.
	material.Snapshot.Closing = closingLeaf[:]
	raw, err := EncodeToBytes(&material)
	if err != nil {
		return nil, [32]byte{}, err
	}
	proof := sha256.Sum256(raw)
	if err := batch.Put(rgbChanArchiveKey(proof), raw); err != nil {
		return nil, [32]byte{}, err
	}
	signed, err := rgbSignedPhaseBytes(&c.ChannelInDB, proof)
	return signed, proof, err
}

func isRGBCoopCloseStatus(status ChannelStatus) bool {
	switch status {
	case CS_CLOSING_STARTED, CS_CLOSING_DEANCHOR_BROADCASTED, CS_ANCHOR_CONFIRMED,
		CS_CLOSING_BROADCASTED, CS_CLOSING_CONFIRMED, CS_CLOSED:
		return true
	default:
		return false
	}
}

// The signed row, owner proof and closing reservation already committed
// together. Both the live and recovered pending close retain only the link.
func dropRGBCoopMirror(resv *ClosingReservation, c *Channel) error {
	if resv.RGBProofRef == ([32]byte{}) || len(c.ClosingAssetProofs[rgb11wallet.Protocol]) == 0 {
		return nil
	}
	ref := c.rgbOwnerRef.Load()
	if !ref.matches(&c.ChannelInDB) || !isRGBCoopCloseStatus(c.Status) ||
		resv.CloseTx == nil || c.ClosingTx == nil || !equalSTPBitcoinTx(resv.CloseTx, c.ClosingTx) ||
		resv.Id != c.UpdateTime {
		return fmt.Errorf("cooperative RGB proof does not match the saved signed channel")
	}
	next := *ref
	next.coopWTx = c.ClosingTx.WitnessHash()
	c.ClosingAssetProofs = hideRGBProof(c.ClosingAssetProofs)
	c.rgbOwnerRef.Store(&next)
	return nil
}

// An already admitted close only changes local status. Do not fetch, decode,
// revalidate or write an existing proof for each broadcast/confirmation step.
// A different signed package must go through its owning operation, not here.
func (p *Manager) saveRGBCoopPhase(c *Channel, ref *rgbChanOwnerRef) error {
	if !isRGBCoopCloseStatus(c.Status) || c.ClosingTx == nil || c.ClosingTx.WitnessHash() != ref.coopWTx ||
		!ref.matchesSigned(&c.ChannelInDB) || len(c.ClosingAssetProofs[rgb11wallet.Protocol]) != 0 {
		return fmt.Errorf("cooperative RGB channel changed outside its saved signed package")
	}
	if err := c.PrepareForSave(); err != nil {
		return err
	}
	if !ref.matchesSigned(&c.ChannelInDB) {
		return fmt.Errorf("cooperative RGB signed channel changed during status save")
	}
	if err := p.putRGBSignedPhase(c, ref.proof); err != nil {
		return err
	}
	next := *ref
	next.status = c.Status
	c.rgbOwnerRef.Store(&next)
	return nil
}
