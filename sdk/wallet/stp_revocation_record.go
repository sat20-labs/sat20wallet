package wallet

import (
	"errors"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/wire"
	db "github.com/sat20-labs/indexer/common"
)

// Watchtower decodes only this signed chain. Gob ignores old proof fields on
// legacy rows; no asset adapter or RGB archive is consulted by broadcasting.
type stpPunishChain struct {
	Version           uint32
	ChannelID         string
	CommitTxID        string
	Transactions      []*wire.MsgTx
	NoticeOnBroadcast bool
}

var errSTPPunishChainChanged = errors.New("signed punishment chain is immutable")

func saveSTPPunishChain(kv db.KVDB, c *Channel, parent *wire.MsgTx, txs []*wire.MsgTx) error {
	changed, raw, err := prepareSTPPunishChain(kv, c, parent, txs, true)
	if err != nil || !changed {
		return err
	}
	return kv.Write([]byte(GetPunishTxKey(c.ChannelId, parent.TxID())), raw)
}

func prepareSTPPunishChain(kv db.KVDB, c *Channel, parent *wire.MsgTx, txs []*wire.MsgTx, notice bool) (bool, []byte, error) {
	if c == nil || parent == nil || len(txs) == 0 {
		return false, nil, fmt.Errorf("missing punishment chain")
	}
	id := parent.TxID()
	signed := &stpPunishChain{Version: 1, ChannelID: c.ChannelId, CommitTxID: id, Transactions: cloneSTPBitcoinChain(txs), NoticeOnBroadcast: notice}
	prior, err := loadSTPPunishChain(kv, c.ChannelId, id)
	if err == nil {
		if equalSTPBitcoinChain(prior.Transactions, signed.Transactions) {
			return false, nil, nil
		}
		// Legacy Bitcoin-only retry can replace its final plain child. The
		// exact prefix and permitted tx shape are still checked by the
		// existing coordinator; Watchtower only accepts immutable chains.
		return false, nil, errSTPPunishChainChanged
	}
	if !errors.Is(err, db.ErrKeyNotFound) {
		return false, nil, err
	}
	raw, err := EncodeToBytes(signed)
	return true, raw, err
}

func (p *Manager) RecordSTPRevocation(c *Channel, parent *wire.MsgTx, signed []*wire.MsgTx) error {
	return p.recordSTPRevocation(c, parent, signed, nil)
}

// The coordinator commits prepared asset retention before handing the signed
// transactions to Watchtower. Watchtower neither interprets nor stages it.
func (p *Manager) recordSTPRevocation(c *Channel, parent *wire.MsgTx, signed []*wire.MsgTx, view stpAssetEvidenceView) error {
	tower := p.GetWatchTower()
	if tower == nil {
		return fmt.Errorf("watchtower is not initialized")
	}
	proofs, err := p.buildPunishAssetProofsWithView(c, parent, signed, view)
	if err != nil {
		return err
	}
	if err := completeSTPAssetView(view); err != nil {
		return err
	}
	tower.mutex.Lock()
	defer tower.mutex.Unlock()
	changed, raw, err := prepareSTPPunishChain(p.db, c, parent, signed, len(proofs) == 0)
	if err != nil {
		if !errors.Is(err, errSTPPunishChainChanged) {
			return err
		}
		// Preserve the previous Bitcoin retry contract in this business
		// coordinator; the broadcaster never reads proofs to decide it.
		before, readErr := loadSTPPunishRecord(p.db, c.ChannelId, parent.TxID())
		after := &stpPunishRecord{Version: 1, ChannelID: c.ChannelId, CommitTxID: parent.TxID(),
			Transactions: signed, Proofs: proofs}
		if readErr != nil || !plainPunishRetry(c, parent, before, after) || len(before.Proofs) != 0 || len(proofs) != 0 {
			return err
		}
		retry := &stpPunishChain{Version: 1, ChannelID: after.ChannelID, CommitTxID: after.CommitTxID,
			Transactions: cloneSTPBitcoinChain(after.Transactions), NoticeOnBroadcast: true}
		raw, err := EncodeToBytes(retry)
		if err != nil {
			return err
		}
		if err := p.db.Write([]byte(GetPunishTxKey(after.ChannelID, after.CommitTxID)), raw); err != nil {
			return err
		}
		tower.installPunishChain(c, parent)
		return nil
	}
	if !changed {
		// A repeated authorization cannot replace any persisted proof.
		old, err := loadSTPPunishRecord(p.db, c.ChannelId, parent.TxID())
		if err != nil || len(old.Proofs) != len(proofs) {
			return fmt.Errorf("punishment recovery record does not match retry")
		}
		for id, oldProofs := range old.Proofs {
			if !equalSTPAssetProofs(oldProofs, proofs[id]) {
				return fmt.Errorf("punishment recovery proofs are immutable")
			}
		}
		tower.installPunishChain(c, parent)
		return nil
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := stageOwnRGBPunish(p.db, batch, c.ChannelId, parent.TxID(), proofs); err != nil {
		return err
	}
	if err := batch.Put([]byte(GetPunishTxKey(c.ChannelId, parent.TxID())), raw); err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	tower.installPunishChain(c, parent)
	return nil
}

func loadSTPPunishChain(kv db.KVDB, channelID, commitID string) (*stpPunishChain, error) {
	raw, err := kv.Read([]byte(GetPunishTxKey(channelID, commitID)))
	if err != nil {
		return nil, err
	}
	var record stpPunishChain
	if err := DecodeFromBytes(raw, &record); err != nil {
		record = stpPunishChain{Version: 1, ChannelID: channelID, CommitTxID: commitID, NoticeOnBroadcast: true}
		for _, encoded := range strings.Split(string(raw), "-") {
			tx, decodeErr := DecodeMsgTx(encoded)
			if decodeErr != nil {
				return nil, fmt.Errorf("invalid punishment chain: %w", err)
			}
			canonical, encodeErr := EncodeMsgTx(tx)
			if encodeErr != nil || canonical != encoded {
				return nil, fmt.Errorf("invalid legacy punishment transaction encoding")
			}
			record.Transactions = append(record.Transactions, tx)
		}
	}
	if record.Version != 1 || record.ChannelID != channelID || record.CommitTxID != commitID || len(record.Transactions) == 0 {
		return nil, fmt.Errorf("invalid signed punishment record")
	}
	for _, tx := range record.Transactions {
		id, err := rgbSTPTxID(tx)
		if err != nil || id == "" {
			return nil, fmt.Errorf("invalid signed punishment transaction")
		}
	}
	return &record, nil
}
