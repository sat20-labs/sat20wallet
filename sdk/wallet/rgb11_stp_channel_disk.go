package wallet

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"

	db "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Only local DB channel and local backup keys use this envelope. Protocol
// snapshots and DKVS continue to serialize the original ChannelInDB type.
const rgbSTPChannelDiskMagic = "\x00RGB-STP-CHANNEL\x00"

type rgbSTPChannelDisk struct {
	Channel *ChannelInDB
	Proof   [32]byte
}

type rgbSTPChannelArchive struct {
	ChannelID  string
	Generation int64
	Height     int
	Snapshot   rgbSTPPreparedSnap
}

func rgbChanArchiveKey(sum [32]byte) []byte {
	return []byte(fmt.Sprintf("%srgb11-stp-channel-%x", GetDBKeyPrefix(), sum))
}

func rgbSTPChanData(c *ChannelInDB) (rgbSTPChannelArchive, error) {
	if c == nil || c.ChannelId == "" || c.CommitHeight < 0 {
		return rgbSTPChannelArchive{}, fmt.Errorf("invalid RGB local channel identity")
	}
	snapshot, err := rgbSTPPreparedFrom(c)
	return rgbSTPChannelArchive{ChannelID: c.ChannelId, Generation: c.FundingTime,
		Height: c.CommitHeight, Snapshot: snapshot}, err
}

func canStoreRGBChan(c *ChannelInDB) bool {
	return c != nil && len(c.AssetFunding[rgb11wallet.Protocol]) != 0 && c.IsPrivateChannel()
}

func preserveRGBChanCodec(kv db.KVDB, key []byte, c *ChannelInDB) (bool, error) {
	raw, err := kv.Read(key)
	if errors.Is(err, db.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	body, ok := bytes.CutPrefix(raw, []byte(rgbSTPChannelDiskMagic))
	if !ok {
		return false, nil
	}
	var prior rgbSTPChannelDisk
	if err := DecodeFromBytes(body, &prior); err != nil {
		return false, err
	}
	if prior.Channel == nil || prior.Channel.ChannelId != c.ChannelId || prior.Proof == ([32]byte{}) {
		return false, fmt.Errorf("invalid previous local RGB channel envelope")
	}
	return prior.Channel.FundingTime == c.FundingTime && prior.Channel.CommitHeight == c.CommitHeight, nil
}

func stageRGBChanDisk(kv db.KVDB, c *ChannelInDB, ref ...*[32]byte) ([]byte, func(db.WriteBatch) error, error) {
	material, err := rgbSTPChanData(c)
	if err != nil {
		return nil, nil, err
	}
	leaves := make(rgbSTPProofLeaves)
	if err := material.Snapshot.mapProofs(leaves.pack); err != nil {
		return nil, nil, err
	}
	proof, err := EncodeToBytes(&material)
	if err != nil {
		return nil, nil, err
	}
	disk := rgbSTPChannelDisk{Channel: stripRGBSTPSnapshot(c), Proof: sha256.Sum256(proof)}
	signed, err := EncodeToBytes(&disk)
	if err != nil {
		return nil, nil, err
	}
	if len(ref) != 0 && ref[0] != nil {
		*ref[0] = disk.Proof
	}
	return append([]byte(rgbSTPChannelDiskMagic), signed...), func(batch db.WriteBatch) error {
		if err := leaves.stage(kv, batch); err != nil {
			return err
		}
		key := rgbChanArchiveKey(disk.Proof)
		stored, err := kv.Read(key)
		if errors.Is(err, db.ErrKeyNotFound) {
			return batch.Put(key, proof)
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(stored, proof) {
			return fmt.Errorf("RGB local channel proof archive differs")
		}
		return nil
	}, nil
}

func decodeRGBChanEnvelope(body []byte) (*rgbSTPChannelDisk, error) {
	var disk rgbSTPChannelDisk
	if err := DecodeFromBytes(body, &disk); err != nil {
		return nil, err
	}
	if disk.Channel == nil || disk.Proof == ([32]byte{}) {
		return nil, fmt.Errorf("invalid local RGB channel envelope")
	}
	return &disk, nil
}

// Reopen uses this only for status and fee policy; actual old source custody
// is validated and preserved separately before any new funding is authorized.
func (p *Manager) loadReopenChannelHeader(id string) (*ChannelInDB, error) {
	raw, err := p.db.Read([]byte(GetChannelKey(id)))
	if err != nil {
		return nil, err
	}
	body, ok := bytes.CutPrefix(raw, []byte(rgbSTPChannelDiskMagic))
	if !ok {
		return decodeStoredChannel(id, raw, p.db)
	}
	disk, err := decodeRGBChanEnvelope(body)
	if err != nil {
		return nil, err
	}
	if disk.Channel.ChannelId != id || !disk.Channel.IsPrivateChannel() {
		return nil, fmt.Errorf("local RGB reopen snapshot identity does not match %s", id)
	}
	if err := checkStoredChannelData(disk.Channel); err != nil {
		return nil, err
	}
	return disk.Channel, nil
}

func decodeLocalSTPChan(kv db.KVDB, raw []byte, c *ChannelInDB, ref ...*[32]byte) error {
	body, ok := bytes.CutPrefix(raw, []byte(rgbSTPChannelDiskMagic))
	if !ok {
		return DecodeFromBytes(raw, c)
	}
	if kv == nil {
		return fmt.Errorf("RGB local channel needs its owner-local proof store")
	}
	disk, err := decodeRGBChanEnvelope(body)
	if err != nil {
		return err
	}
	if err := hydrateRGBChanDisk(kv, disk); err != nil {
		return err
	}
	if len(ref) != 0 && ref[0] != nil {
		*ref[0] = disk.Proof
	}
	*c = *disk.Channel
	return nil
}

func hydrateRGBChanDisk(kv db.KVDB, disk *rgbSTPChannelDisk) error {
	data, err := kv.Read(rgbChanArchiveKey(disk.Proof))
	if err != nil || sha256.Sum256(data) != disk.Proof {
		return fmt.Errorf("RGB local channel proof material is missing or invalid")
	}
	var material rgbSTPChannelArchive
	if err := DecodeFromBytes(data, &material); err != nil {
		return err
	}
	if err := material.Snapshot.mapProofs(loadRGBSTPLeaves(kv)); err != nil {
		return err
	}
	if err := hydrateRGBSTPPrepared(disk.Channel, material.Snapshot); err != nil {
		return err
	}
	want, err := rgbSTPChanData(disk.Channel)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(want, material) {
		return fmt.Errorf("RGB local channel proof material does not match the signed snapshot")
	}
	return nil
}

// Called only before publishing an already validated READY runtime, while
// Manager holds the same channel-install lock and no live actor is present.
func (p *Manager) compactLegacyRGBReady(c *Channel, seen [32]byte) error {
	if c == nil || c.Status != CS_READY || !canStoreRGBChan(&c.ChannelInDB) || seen == ([32]byte{}) {
		return errSTPRGBEvidenceMissing
	}
	raw, err := p.db.Read([]byte(GetChannelKey(c.ChannelId)))
	if err != nil {
		return err
	}
	if sha256.Sum256(raw) != seen {
		return fmt.Errorf("legacy READY channel changed before RGB custody handoff")
	}
	return p.saveRuntimeChannel(c, true)
}

func putLocalSTPChan(kv db.KVDB, locker *UtxoLocker, key []byte, c *ChannelInDB,
	claims stpChannelInputClaims, rgbOwned bool, ref ...*[32]byte) error {
	if locker == nil && claims.hasInputs() {
		return fmt.Errorf("cannot persist channel input ownership without the L1 locker")
	}
	compact := false
	var err error
	if canStoreRGBChan(c) {
		compact = rgbOwned
		if !compact {
			compact, err = preserveRGBChanCodec(kv, key, c)
			if err != nil {
				return err
			}
		}
	}
	if !compact {
		raw, err := EncodeToBytes(c)
		if err != nil {
			return err
		}
		return putSTPChannelOwnedRecord(kv, locker, key, raw, claims)
	}
	raw, stage, err := stageRGBChanDisk(kv, c, ref...)
	if err != nil {
		return err
	}
	batch, err := NewAtomicWriteBatch(kv)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put(key, raw); err != nil {
		return err
	}
	if err := stage(batch); err != nil {
		return err
	}
	if locker == nil {
		return batch.Flush()
	}
	sources := make(protectedInputSources)
	claims.addOwner(sources, string(key))
	return locker.persistProtectedInputs(batch, sources)
}

// Local RGB storage is not an external interchange format. Export the exact
// saved owner snapshot as the original ChannelInDB value without installing the
// proof back into the live Channel. Older channel rows retain their old path.
func (p *Manager) encodeChannelBackup(c *Channel) ([]byte, error) {
	if ref := c.rgbOwnerRef.Load(); ref != nil && ref.matches(&c.ChannelInDB) {
		stored, err := p.detachedRGBChannel(ref)
		if err != nil {
			return nil, err
		}
		return EncodeToBytes(stored)
	}
	if !hasSTPRGBPayMaterial(c) {
		return EncodeToBytes(&c.ChannelInDB)
	}
	raw, err := p.db.Read([]byte(GetChannelKey(c.ChannelId)))
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(raw, []byte(rgbSTPChannelDiskMagic)) {
		return EncodeToBytes(&c.ChannelInDB)
	}
	var stored ChannelInDB
	if err := decodeLocalSTPChan(p.db, raw, &stored); err != nil {
		return nil, err
	}
	if stored.ChannelId != c.ChannelId || stored.IsInitiator != c.IsInitiator ||
		stored.FundingTime != c.FundingTime || stored.CommitHeight != c.CommitHeight ||
		stored.Status != c.Status || stored.UpdateTime != c.UpdateTime ||
		!bytes.Equal(stored.ChannelHash, c.ChannelHash) || stored.LocalCommitment == nil || stored.RemoteCommitment == nil ||
		c.LocalCommitment == nil || c.RemoteCommitment == nil ||
		!equalSTPBitcoinTx(stored.LocalCommitment.CommitTx, c.LocalCommitment.CommitTx) ||
		!equalSTPBitcoinTx(stored.RemoteCommitment.CommitTx, c.RemoteCommitment.CommitTx) {
		return nil, fmt.Errorf("RGB channel backup does not match the exact saved state")
	}
	return EncodeToBytes(&stored)
}
