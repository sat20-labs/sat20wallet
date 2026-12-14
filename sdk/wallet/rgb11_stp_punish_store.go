package wallet

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"

	db "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgbSTPPunishLeaf struct {
	TxID     string
	Protocol string
	Ref      [32]byte
}

type rgbSTPPunishArchive struct {
	ChannelID string
	CommitID  string
	Entries   []rgbSTPPunishLeaf
}

func rgbSTPPunishKey(hash [32]byte) []byte {
	return []byte(fmt.Sprintf("%srgb11-stp-punish-%x", GetDBKeyPrefix(), hash))
}

func saveRGBSTPPunish(kv db.KVDB, key []byte, record *stpPunishRecord) error {
	material := rgbSTPPunishArchive{ChannelID: record.ChannelID, CommitID: record.CommitTxID}
	leaves := make(rgbSTPProofLeaves)
	signed := *record
	signed.Proofs = make(map[string]map[string][]byte, len(record.Proofs))
	for id, proofs := range record.Proofs {
		without := hideRGBProof(proofs)
		if len(without) != 0 {
			signed.Proofs[id] = without
		}
		proof := proofs[rgb11wallet.Protocol]
		if len(proof) == 0 {
			continue
		}
		ref, err := leaves.pack(proof)
		if err != nil {
			return err
		}
		material.Entries = append(material.Entries, rgbSTPPunishLeaf{TxID: id, Ref: [32]byte(ref), Protocol: rgb11wallet.Protocol})
	}
	if len(material.Entries) == 0 {
		raw, err := EncodeToBytes(record)
		if err != nil {
			return err
		}
		return kv.Write(key, raw)
	}
	slices.SortFunc(material.Entries, func(a, b rgbSTPPunishLeaf) int {
		if a.TxID < b.TxID {
			return -1
		}
		if a.TxID > b.TxID {
			return 1
		}
		return 0
	})
	raw, err := EncodeToBytes(&material)
	if err != nil {
		return err
	}
	signed.RGBProofHash = sha256.Sum256(raw)
	encoded, err := EncodeToBytes(&signed)
	if err != nil {
		return err
	}
	batch, err := NewAtomicWriteBatch(kv)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := leaves.stage(kv, batch); err != nil {
		return err
	}
	if err := batch.Put(rgbSTPPunishKey(signed.RGBProofHash), raw); err != nil {
		return err
	}
	if err := batch.Put(key, encoded); err != nil {
		return err
	}
	return batch.Flush()
}

func readRGBSTPPunish(kv db.KVDB, record *stpPunishRecord, allowed map[string]bool) error {
	if record.RGBProofHash == ([32]byte{}) {
		return nil
	}
	raw, err := kv.Read(rgbSTPPunishKey(record.RGBProofHash))
	if err != nil || sha256.Sum256(raw) != record.RGBProofHash {
		return fmt.Errorf("RGB punishment recovery archive is missing or invalid")
	}
	var material rgbSTPPunishArchive
	if err := DecodeFromBytes(raw, &material); err != nil {
		return err
	}
	if material.ChannelID != record.ChannelID || material.CommitID != record.CommitTxID || len(material.Entries) == 0 {
		return fmt.Errorf("RGB punishment recovery archive does not match its authorized parent")
	}
	load := loadRGBSTPLeaves(kv)
	if record.Proofs == nil {
		record.Proofs = make(map[string]map[string][]byte)
	}
	for _, leaf := range material.Entries {
		name := leaf.Protocol
		if name == "" {
			name = rgb11wallet.Protocol // original RGB-only archive
		}
		proofs := record.Proofs[leaf.TxID]
		_, registered := stpAssetProtocols.byName[name].(STPAssetChannelProtocol)
		if !registered || !allowed[leaf.TxID] || len(proofs[name]) != 0 || leaf.Ref == ([32]byte{}) {
			return fmt.Errorf("asset punishment recovery is detached or duplicated")
		}
		proof, err := load(leaf.Ref[:])
		if err != nil {
			return err
		}
		if proofs == nil {
			proofs = make(map[string][]byte)
		}
		proofs[name] = proof
		record.Proofs[leaf.TxID] = proofs
	}
	return nil
}

func rgbOwnPunishKey(channelID, commitID string) []byte {
	return []byte(fmt.Sprintf("%srgb11-stp-punish-owner-%s-%s", GetDBKeyPrefix(), channelID, commitID))
}

// The coordinator checks ownership only after broadcast. An existing owner
// must keep the journal even if its proof archive cannot be opened yet.
func punishNeedsSettlement(kv db.KVDB, channelID, commitID string) (bool, error) {
	record, _, err := readPunishJournal(kv, channelID, commitID)
	if err != nil {
		return false, err
	}
	if len(record.Proofs) != 0 || record.RGBProofHash != ([32]byte{}) {
		return true, nil
	}
	_, err = kv.Read(rgbOwnPunishKey(channelID, commitID))
	if errors.Is(err, db.ErrKeyNotFound) {
		return false, nil
	}
	return err == nil, err
}

func stageOwnRGBPunish(kv db.KVDB, batch db.WriteBatch, channelID, commitID string, proofs map[string]map[string][]byte) error {
	if len(proofs) == 0 {
		return nil
	}
	leaves := make(rgbSTPProofLeaves)
	material := rgbSTPPunishArchive{ChannelID: channelID, CommitID: commitID}
	for id, byProto := range proofs {
		for name, proof := range byProto {
			if _, known := stpAssetProtocols.byName[name].(STPAssetChannelProtocol); !known || len(proof) == 0 {
				return fmt.Errorf("unsupported punishment proof owner")
			}
			ref, err := leaves.pack(proof)
			if err != nil {
				return err
			}
			material.Entries = append(material.Entries, rgbSTPPunishLeaf{TxID: id, Ref: [32]byte(ref), Protocol: name})
		}
	}
	if err := leaves.stage(kv, batch); err != nil {
		return err
	}
	slices.SortFunc(material.Entries, func(a, b rgbSTPPunishLeaf) int {
		if a.TxID < b.TxID {
			return -1
		}
		if a.TxID > b.TxID {
			return 1
		}
		if a.Protocol < b.Protocol {
			return -1
		}
		if a.Protocol > b.Protocol {
			return 1
		}
		return 0
	})
	raw, err := EncodeToBytes(&material)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(raw)
	if err := batch.Put(rgbSTPPunishKey(hash), raw); err != nil {
		return err
	}
	return batch.Put(rgbOwnPunishKey(channelID, commitID), hash[:])
}

func readOwnRGBPunish(kv db.KVDB, record *stpPunishRecord, allowed map[string]bool) error {
	ref, err := kv.Read(rgbOwnPunishKey(record.ChannelID, record.CommitTxID))
	if errors.Is(err, db.ErrKeyNotFound) {
		return readRGBSTPPunish(kv, record, allowed)
	}
	if err != nil {
		return err
	}
	if len(ref) != sha256.Size || record.RGBProofHash != ([32]byte{}) {
		return fmt.Errorf("invalid RGB punishment owner reference")
	}
	record.RGBProofHash = [32]byte(ref)
	return readRGBSTPPunish(kv, record, allowed)
}
