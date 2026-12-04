package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	db "github.com/sat20-labs/indexer/common"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
)

func GetChannelKey(channelId string) string {
	return GetDBKeyPrefix() + DB_KEY_CHANNEL + channelId
}

func ParseChannelKey(key string) (string, error) {
	prefix := GetDBKeyPrefix() + DB_KEY_CHANNEL
	if !strings.HasPrefix(key, prefix) {
		return "", fmt.Errorf("not a channel: %s", key)
	}
	return strings.TrimPrefix(key, prefix), nil
}

func SaveChannelInDB(kv db.KVDB, c *ChannelInDB) error {
	return saveChannelInDB(kv, nil, c)
}

func saveChannelInDB(kv db.KVDB, locker *UtxoLocker, c *ChannelInDB) error {
	if c == nil {
		return fmt.Errorf("nil channel")
	}
	claims := collectSTPChannelInputClaims(c)
	if locker == nil && claims.hasInputs() {
		return fmt.Errorf("cannot persist channel input ownership without the L1 locker")
	}
	err := c.PrepareForSave()
	if err != nil {
		Log.Errorf("PrepareForSave %s failed. %v", c.ChannelId, err)
		return err
	}
	buf, err := EncodeToBytes(c)
	if err != nil {
		Log.Errorf("SaveChannelInDB EncodeToBytes failed. %v", err)
		return err
	}
	key := []byte(GetChannelKey(c.ChannelId))
	err = putSTPChannelOwnedRecord(kv, locker, key, buf, claims)
	if err != nil {
		Log.Errorf("SaveChannelInDB %s failed. %v", c.ChannelId, err)
		return err
	}
	Log.Infof("SaveChannelInDB succ. %s  %x", c.ChannelId, c.Status)
	return nil
}

func LoadChannelInDB(kv db.KVDB, channelId string) (*ChannelInDB, error) {
	key := GetChannelKey(channelId)
	buf, err := kv.Read([]byte(key))
	if err != nil {
		if !errors.Is(err, db.ErrKeyNotFound) {
			Log.Errorf("Read %s failed. %v", key, err)
		}
		return nil, err
	}
	return decodeStoredChannel(channelId, buf)
}

func LoadAllChannelInDBFromDB(kv db.KVDB) (map[string]*ChannelInDB, error) {
	return loadStoredChannels(kv, nil)
}

// Startup can isolate a malformed entry, but a failed database scan is still
// an error. On-demand/bulk APIs remain strict. Neither path writes records or
// touches the separate Locker ledger.
func (p *Manager) loadStartupChannelSnapshots() (map[string]*ChannelInDB, error) {
	return loadStoredChannels(p.db, func(key []byte, err error) {
		Log.Warningf("quarantine channel record %s at startup: %v", key, err)
	})
}

func loadStoredChannels(kv db.KVDB, quarantine func([]byte, error)) (map[string]*ChannelInDB, error) {
	result := make(map[string]*ChannelInDB)
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_CHANNEL)
	err := kv.BatchRead(prefix, false, func(k, v []byte) error {
		id, err := ParseChannelKey(string(k))
		var channel *ChannelInDB
		if err == nil {
			channel, err = decodeStoredChannel(id, v)
		}
		if err != nil {
			if quarantine != nil {
				quarantine(k, err)
				return nil
			}
			return err
		}
		result[channel.ChannelId] = channel
		Log.Infof("channel %s loaded, status %x, commit height %d", channel.ChannelId, channel.Status, channel.CommitHeight)
		return nil
	})
	return result, err
}

func decodeStoredChannel(channelID string, raw []byte) (*ChannelInDB, error) {
	var channel ChannelInDB
	if err := DecodeFromBytes(raw, &channel); err != nil {
		return nil, fmt.Errorf("decode channel %s: %w", channelID, err)
	}
	if channelID == "" || channel.ChannelId != channelID {
		return nil, fmt.Errorf("channel snapshot identity does not match %s", channelID)
	}
	if err := checkStoredChannelData(&channel); err != nil {
		return nil, err
	}
	return &channel, nil
}

// Some consistency checks panic on impossible record data (e.g. nil
// commitments or a carrier with the wrong script). At this storage boundary
// they are corrupt-record errors, not permission to install a runtime.
func checkStoredChannelData(channel *ChannelInDB) (err error) {
	defer func() {
		if invalid := recover(); invalid != nil {
			err = fmt.Errorf("channel %s CheckData failed: %v", channel.ChannelId, invalid)
		}
	}()
	if ok, _ := channel.CheckDataWithCleanup(); !ok {
		return fmt.Errorf("channel %s CheckData failed", channel.ChannelId)
	}
	return nil
}

var errInvalidSTPReadyJournal = errors.New("invalid channel recovery journal")

// Inspect only the current generation's exact local obligations. Ordinary
// READY restoration cannot ignore corrupt evidence or an unresolved parent;
// fully authorized recovery validates the actual package separately.
func (p *Manager) inspectSTPReadyJournals(stored *ChannelInDB) (pending bool, err error) {
	if stored == nil || stored.CommitHeight < 0 {
		return false, errInvalidSTPReadyJournal
	}
	channel := &Channel{ChannelInDB: *stored}
	height := uint64(stored.CommitHeight) + 1
	for _, role := range []string{"local", "remote"} {
		raw, err := p.db.Read(stpCommitmentKey(channel, role))
		if errors.Is(err, db.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		var record stpCommitmentRecord
		if err := DecodeFromBytes(raw, &record); err != nil {
			return false, fmt.Errorf("%w: %s commitment: %v", errInvalidSTPReadyJournal, role, err)
		}
		if err := validateSTPReadyCommitment(stored, &record, role, height); err != nil {
			return false, fmt.Errorf("%w: %s commitment: %v", errInvalidSTPReadyJournal, role, err)
		}
		pending = pending || record.RevokedPrevious
	}
	raw, err := p.db.Read(stpPreparedRecoveryKey(channel))
	if errors.Is(err, db.ErrKeyNotFound) {
		return pending, nil
	}
	if err != nil {
		return false, err
	}
	var prepared stpPreparedRecoveryRecord
	if err := DecodeFromBytes(raw, &prepared); err != nil {
		return false, fmt.Errorf("%w: prepared recovery: %v", errInvalidSTPReadyJournal, err)
	}
	if prepared.Version != 1 || prepared.ChannelID != stored.ChannelId || prepared.Height != height ||
		prepared.OldChannel == nil || prepared.Candidate == nil {
		return false, fmt.Errorf("%w: prepared recovery context", errInvalidSTPReadyJournal)
	}
	return true, nil
}

// Validate the saved authorization's identity and signed body without
// requesting evidence, signing or interpreting a protocol's opaque proofs.
// The remote commitment legitimately has only our partial authorization.
func validateSTPReadyCommitment(stored *ChannelInDB, record *stpCommitmentRecord, role string, height uint64) (err error) {
	defer func() {
		if invalid := recover(); invalid != nil {
			err = fmt.Errorf("malformed signed commitment package: %v", invalid)
		}
	}()
	if record.Version != 1 || record.ChannelID != stored.ChannelId || record.Height != height || record.Role != role ||
		(role != "local" && record.RevokedPrevious) {
		return fmt.Errorf("inconsistent envelope")
	}
	candidate := record.Channel
	if candidate == nil || candidate.ChanPoint == nil || candidate.ChannelId != stored.ChannelId ||
		candidate.Address != stored.Address || candidate.FundingTime != stored.FundingTime ||
		candidate.CommitHeight != stored.CommitHeight || candidate.IsInitiator != stored.IsInitiator || candidate.ChannelType != stored.ChannelType ||
		candidate.GetLocalPubKey() == nil || stored.GetLocalPubKey() == nil || !candidate.GetLocalPubKey().IsEqual(stored.GetLocalPubKey()) ||
		candidate.GetRemotePubKey() == nil || stored.GetRemotePubKey() == nil || !candidate.GetRemotePubKey().IsEqual(stored.GetRemotePubKey()) ||
		!bytes.Equal(candidate.RedeemScript, stored.RedeemScript) || record.AssetEntropy != candidate.AssetEntropy ||
		(stored.AssetEntropy != ([32]byte{}) && stored.AssetEntropy != record.AssetEntropy) ||
		!equalSTPAssetProofs(record.AssetFunding, candidate.AssetFunding) {
		return fmt.Errorf("missing or changed channel snapshot")
	}
	commitment, mirror := record.Commitment, candidate.LocalCommitment
	if role == "remote" {
		mirror = candidate.RemoteCommitment
	}
	if commitment == nil || mirror == nil || commitment.CommitTx == nil || commitment.DeAnchorTx == nil || mirror.DeAnchorTx == nil ||
		len(commitment.CommitTx.TxIn) == 0 || len(commitment.CommitTx.TxOut) == 0 ||
		len(commitment.CommitSig) != len(commitment.CommitTx.TxIn) || len(commitment.DeAnchorSig) != len(commitment.DeAnchorTx.TxIn) {
		return fmt.Errorf("missing commitment transaction, deanchor or signature vector")
	}
	point, haveFundingSig := candidate.ChanPoint.OutPoint(), false
	for i, input := range commitment.CommitTx.TxIn {
		if input == nil {
			return fmt.Errorf("nil commitment input")
		}
		if point != nil && input.PreviousOutPoint == *point && len(commitment.CommitSig[i]) != 0 {
			haveFundingSig = true
		}
	}
	for _, output := range commitment.CommitTx.TxOut {
		if output == nil || output.Value < 0 {
			return fmt.Errorf("invalid commitment output")
		}
	}
	if !haveFundingSig || !equalSTPCommitmentPackage(commitment, mirror) {
		return fmt.Errorf("funding signature or exact stored commitment is missing")
	}
	for i, input := range commitment.DeAnchorTx.TxIn {
		if input == nil || len(commitment.DeAnchorSig[i]) == 0 {
			return fmt.Errorf("missing deanchor input authorization")
		}
	}
	parent := commitment.CommitTx.TxID()
	marker := fmt.Sprintf("%s-%d", candidate.ChannelId, candidate.CommitHeight)
	descends, markers := 0, 0
	for _, output := range commitment.DeAnchorTx.TxOut {
		if output == nil || output.Value < 0 {
			return fmt.Errorf("invalid deanchor output")
		}
		kind, data, err := sindexer.ReadDataFromNullDataScript(output.PkScript)
		if err != nil {
			return fmt.Errorf("invalid deanchor marker: %w", err)
		}
		switch kind {
		case sindexer.CONTENT_TYPE_DESCENDING:
			payload, err := sindexer.ParseDescendPayload(data)
			if err != nil || payload == nil || payload.Version != 2 || payload.L1TxId != parent || payload.Operation != sindexer.DESCEND_OP_CLOSE {
				return fmt.Errorf("deanchor does not name the signed commitment")
			}
			descends++
		case sindexer.CONTENT_TYPE_CHANNELID:
			if string(data) != marker {
				return fmt.Errorf("deanchor changed the channel generation")
			}
			markers++
		default:
			return fmt.Errorf("invalid deanchor output kind")
		}
	}
	left, le := EncodeMsgTx_SatsNet(commitment.DeAnchorTx)
	right, re := EncodeMsgTx_SatsNet(mirror.DeAnchorTx)
	if descends != 1 || markers != 1 || le != nil || re != nil || left != right {
		return fmt.Errorf("deanchor body differs from the authorized snapshot")
	}
	return nil
}

func (p *Manager) requireSTPReadyJournals(stored *ChannelInDB) error {
	pending, err := p.inspectSTPReadyJournals(stored)
	if err != nil {
		return err
	}
	if pending {
		return fmt.Errorf("channel has a pending signed recovery obligation")
	}
	return nil
}

func DeleteChannelInDB(kv db.KVDB, channelId string) error {
	return kv.Delete([]byte(GetChannelKey(channelId)))
}

func (p *Manager) SaveChannelInDB(c *ChannelInDB) error {
	return saveChannelInDB(p.db, p.utxoLockerL1, c)
}

func (p *Manager) LoadChannelInDB(channelId string) (*ChannelInDB, error) {
	return LoadChannelInDB(p.db, channelId)
}

func (p *Manager) LoadAllChannelInDBFromDB() (map[string]*ChannelInDB, error) {
	return LoadAllChannelInDBFromDB(p.db)
}

func (p *Manager) DeleteChannelInDB(channelId string) error {
	if p.utxoLockerL1 == nil {
		return DeleteChannelInDB(p.db, channelId)
	}
	key := GetChannelKey(channelId)
	sources := make(protectedInputSources)
	(stpChannelInputClaims{}).addOwner(sources, key)
	return p.utxoLockerL1.deleteWithProtectedInputSources([]byte(key), sources)
}
