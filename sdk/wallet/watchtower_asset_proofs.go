package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

// Bitcoin witnesses alone cannot recover a client-validated asset. New
// ordinary private payments stage the authenticated RGB archive atomically
// with this signed chain; existing proof-bearing records remain readable.
type stpPunishRecord struct {
	Version      uint32
	ChannelID    string
	CommitTxID   string
	Transactions []*wire.MsgTx
	RGBProofHash [32]byte
	Proofs       map[string]map[string][]byte // confirmed transaction ID -> protocol proof
}

func (p *Manager) buildPunishAssetProofsWithView(channel *Channel, commit *wire.MsgTx, txs []*wire.MsgTx, view stpAssetEvidenceView) (map[string]map[string][]byte, error) {
	if channel == nil || commit == nil {
		return nil, fmt.Errorf("missing punishment context")
	}
	old := channel.RemoteCommitment
	if old == nil || len(old.AssetProofs) == 0 {
		if old != nil && old.hasAuxiliaryAssetRecovery() {
			return nil, fmt.Errorf("punishment is missing its old commitment proof")
		}
		for _, protocol := range stpAssetProtocols.ordered {
			if _, hasProofAdapter := protocol.(STPAssetChannelProtocol); hasProofAdapter && channel.HasProtocolAsset(protocol.Protocol()) {
				return nil, fmt.Errorf("asset punishment is missing its old commitment proof")
			}
		}
		return nil, nil
	}
	if old.CommitTx == nil || old.CommitTx.TxID() != commit.TxID() {
		return nil, fmt.Errorf("asset punishment requires the revoked channel snapshot")
	}
	proofs := make(map[string]map[string][]byte)
	candidates := append([]*wire.MsgTx{commit}, txs...)
	put := func(txID, name string, raw []byte) error {
		if proofs[txID] == nil {
			proofs[txID] = make(map[string][]byte)
		}
		if previous := proofs[txID][name]; previous != nil && !bytes.Equal(previous, raw) {
			return fmt.Errorf("conflicting asset punishment proof")
		}
		proofs[txID][name] = bytes.Clone(raw)
		return nil
	}
	add := func(bundle map[string][]byte, exact *wire.MsgTx) error {
		for name, raw := range bundle {
			protocol, ok := stpProtocolWithAssetView(stpAssetProtocols.byName[name], view).(STPAssetChannelProtocol)
			if !ok || len(raw) == 0 {
				return fmt.Errorf("unknown asset punishment proof %s", name)
			}
			targets := candidates
			if exact != nil {
				targets = []*wire.MsgTx{exact}
			}
			matched := ""
			for _, tx := range targets {
				if tx == nil {
					return fmt.Errorf("nil punishment transaction")
				}
				if _, err := protocol.VerifyChannelProof(p, nil, tx, raw, STPOpPunish); err != nil {
					continue
				}
				if matched != "" && matched != tx.TxID() {
					return fmt.Errorf("ambiguous asset punishment proof")
				}
				matched = tx.TxID()
			}
			if matched == "" {
				return fmt.Errorf("asset punishment proof has no matching signed transaction")
			}
			if err := put(matched, name, raw); err != nil {
				return err
			}
		}
		return nil
	}
	// AssetProofs is the parent commitment's own bundle, not a search
	// for whichever transaction happens to accept a similarly named proof.
	if err := add(old.AssetProofs, commit); err != nil {
		return nil, err
	}
	if err := add(old.RecoveryProofs, nil); err != nil {
		return nil, err
	}
	for _, other := range old.Others {
		if other == nil {
			continue
		}
		if err := add(other.AssetProofs, other.CommitTx); err != nil {
			return nil, err
		}
		if err := add(other.RecoveryProofs, nil); err != nil {
			return nil, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(old.AuxiliaryRecovery)) {
		verified, err := p.verifyRevokedAuxiliaryRecovery(channel, name, view, true)
		if err != nil {
			return nil, err
		}
		matches := 0
		for _, tx := range txs {
			if tx != nil && tx.TxHash() == verified.TxHash() {
				if !equalSTPBitcoinTx(tx, verified) {
					return nil, fmt.Errorf("%s punishment changed the exact auxiliary child witness", name)
				}
				matches++
			}
		}
		if matches != 1 {
			return nil, fmt.Errorf("%s punishment omitted or duplicated its exact auxiliary child", name)
		}
		if err := put(verified.TxID(), name, old.AuxiliaryRecovery[name].AssetProofs[name]); err != nil {
			return nil, err
		}
	}
	if err := completeSTPAssetView(view); err != nil {
		return nil, err
	}
	return proofs, nil
}

// Read the exact signed journal and its transaction IDs without following
// proof references. Only settlement and authorization need the proof bodies.
func readPunishJournal(database indexer.KVDB, channelID, commitID string) (*stpPunishRecord, map[string]bool, error) {
	raw, err := database.Read([]byte(GetPunishTxKey(channelID, commitID)))
	if err != nil {
		return nil, nil, err
	}
	var record stpPunishRecord
	if err := DecodeFromBytes(raw, &record); err != nil {
		// The pre-existing plain BTC encoding is canonical, lowercase
		// transaction hex. Never treat arbitrary undecodable data as proof-free.
		record = stpPunishRecord{Version: 1, ChannelID: channelID, CommitTxID: commitID}
		for _, encoded := range strings.Split(string(raw), "-") {
			tx, decodeErr := DecodeMsgTx(encoded)
			if decodeErr != nil {
				return nil, nil, fmt.Errorf("invalid punishment recovery record: %w", err)
			}
			canonical, encodeErr := EncodeMsgTx(tx)
			if encodeErr != nil || canonical != encoded {
				return nil, nil, fmt.Errorf("invalid plain punishment transaction encoding")
			}
			record.Transactions = append(record.Transactions, tx)
		}
	}
	if record.Version != 1 || record.ChannelID != channelID || record.CommitTxID != commitID || len(record.Transactions) == 0 {
		return nil, nil, fmt.Errorf("invalid punishment recovery record")
	}
	allowed := map[string]bool{commitID: true}
	for _, tx := range record.Transactions {
		id, err := rgbSTPTxID(tx)
		if err != nil || id == "" {
			return nil, nil, fmt.Errorf("invalid asset punishment transaction")
		}
		allowed[id] = true
	}
	return &record, allowed, nil
}

func loadSTPPunishRecord(database indexer.KVDB, channelID, commitID string) (*stpPunishRecord, error) {
	record, allowed, err := readPunishJournal(database, channelID, commitID)
	if err != nil {
		return nil, err
	}
	if err := readOwnRGBPunish(database, record, allowed); err != nil {
		return nil, err
	}
	for id, proofs := range record.Proofs {
		if !allowed[id] || len(proofs) == 0 {
			return nil, fmt.Errorf("asset punishment proof is detached from its transaction")
		}
		for protocol, proof := range proofs {
			if _, ok := stpAssetProtocols.byName[protocol].(STPAssetChannelProtocol); !ok || len(proof) == 0 {
				return nil, fmt.Errorf("invalid punishment proof for %s", protocol)
			}
		}
	}
	return record, nil
}

// A mempool acknowledgement is not an asset settlement receipt. On failure the
// watchtower's retry marker and full proof package remain durable.
func (p *Manager) importPunishmentAssets(channelID, commitID string) error {
	record, err := loadSTPPunishRecord(p.db, channelID, commitID)
	if err != nil {
		return err
	}
	if len(record.Proofs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(record.Proofs))
	if len(record.Proofs[commitID]) != 0 {
		ids = append(ids, commitID)
	}
	for _, tx := range record.Transactions {
		if len(record.Proofs[tx.TxID()]) != 0 && tx.TxID() != commitID {
			ids = append(ids, tx.TxID())
		}
	}
	seen := make(map[string]bool)
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if !p.GetIndexerRPCClient().IsTxConfirmed(id) {
			return fmt.Errorf("%w: %s", errRGBPunishWait, id)
		}
		raw, err := p.GetIndexerRPCClient().GetRawTx(id)
		if err != nil {
			return err
		}
		tx, err := DecodeMsgTx(raw)
		if err != nil || tx.TxID() != id {
			return fmt.Errorf("asset punishment canonical transaction is unavailable")
		}
		if err := p.ImportSTPChannelSettlement(tx, record.Proofs[id]); err != nil {
			return err
		}
	}
	return nil
}

func saveSTPPunishRecord(database indexer.KVDB, record *stpPunishRecord,
	plainRetry ...func(*stpPunishRecord, *stpPunishRecord) bool) error {
	return saveSTPPunishOwned(database, record, false, plainRetry...)
}

func saveSTPPunishOwned(database indexer.KVDB, record *stpPunishRecord, rgbOwned bool,
	plainRetry ...func(*stpPunishRecord, *stpPunishRecord) bool) error {
	key := []byte(GetPunishTxKey(record.ChannelID, record.CommitTxID))
	if previous, err := loadSTPPunishRecord(database, record.ChannelID, record.CommitTxID); err == nil && previous != nil {
		sameChain := equalSTPBitcoinChain(previous.Transactions, record.Transactions)
		if !sameChain || len(previous.Proofs) != len(record.Proofs) {
			if len(previous.Proofs) != 0 || len(record.Proofs) != 0 || len(plainRetry) != 1 || plainRetry[0] == nil ||
				!plainRetry[0](previous, record) {
				return fmt.Errorf("asset punishment package is immutable")
			}
		} else {
			keys := make([]string, 0, len(record.Proofs))
			for id := range record.Proofs {
				keys = append(keys, id)
			}
			sort.Strings(keys)
			for _, id := range keys {
				if !equalSTPAssetProofs(previous.Proofs[id], record.Proofs[id]) {
					return fmt.Errorf("asset punishment proofs are immutable")
				}
			}
			return nil
		}
	} else if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	if rgbOwned {
		return saveRGBSTPPunish(database, key, record)
	}
	raw, err := EncodeToBytes(record)
	if err != nil {
		return err
	}
	return database.Write(key, raw)
}
