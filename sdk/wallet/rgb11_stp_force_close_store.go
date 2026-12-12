package wallet

import (
	"crypto/sha256"
	"fmt"

	db "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgbForceCloseArchive struct {
	ChannelID   string
	FundingTime int64
	Reservation int64
	Wallet      common.WalletId
	WTx         string
	Package     [32]byte
	Proof       []byte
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
