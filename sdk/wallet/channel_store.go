package wallet

import (
	"bytes"
	"crypto/sha256"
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

// Both peer sync and backup restore have already checked replacement
// authority. Publish a durable frame and its claims before replacing any
// live fields. Preserve the pointer held by operations waiting on its mutex.
func (p *Manager) installStoredFrame(next, current *Channel) (*Channel, error) {
	if err := p.saveRuntimeChannel(next, canStoreRGBChan(&next.ChannelInDB)); err != nil {
		return nil, err
	}
	if next.Status == CS_READY {
		next.stripOwnedRGBLive()
	}
	if current == nil {
		return next, nil
	}
	current.ChannelInDB, current.PeerRPC, current.localWallet = next.ChannelInDB, next.PeerRPC, next.localWallet
	current.rgbOwnerRef.Store(next.rgbOwnerRef.Load())
	return current, nil
}

func saveChannelInDB(kv db.KVDB, locker *UtxoLocker, c *ChannelInDB, rgbOwned ...bool) error {
	return saveChannelSnapshot(kv, locker, c, len(rgbOwned) != 0 && rgbOwned[0], nil)
}

func saveChannelSnapshot(kv db.KVDB, locker *UtxoLocker, c *ChannelInDB, rgbOwned bool, ref *[32]byte) error {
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
	key := []byte(GetChannelKey(c.ChannelId))
	err = putLocalSTPChan(kv, locker, key, c, claims, rgbOwned, ref)
	if err != nil {
		Log.Errorf("SaveChannelInDB %s failed. %v", c.ChannelId, err)
		return err
	}
	Log.Infof("SaveChannelInDB succ. %s  %x", c.ChannelId, c.Status)
	return nil
}

func LoadChannelInDB(kv db.KVDB, channelId string) (*ChannelInDB, error) {
	return loadChannelWithRef(kv, channelId, nil)
}

func loadChannelWithRef(kv db.KVDB, channelId string, ref *[32]byte) (*ChannelInDB, error) {
	key := GetChannelKey(channelId)
	buf, err := kv.Read([]byte(key))
	if err != nil {
		if !errors.Is(err, db.ErrKeyNotFound) {
			Log.Errorf("Read %s failed. %v", key, err)
		}
		return nil, err
	}
	return decodeStoredChannelRef(channelId, buf, kv, ref)
}

func LoadAllChannelInDBFromDB(kv db.KVDB) (map[string]*ChannelInDB, error) {
	return loadStoredChannels(kv, nil, nil)
}

// Startup can isolate a malformed entry, but a failed database scan is still
// an error. On-demand/bulk APIs remain strict. Neither path writes records or
// touches the separate Locker ledger.
type channelDiskRef struct {
	owner  [32]byte
	legacy [32]byte
}

func (p *Manager) loadStartupChannelSnapshots() (map[string]*ChannelInDB, map[string]channelDiskRef, error) {
	refs := make(map[string]channelDiskRef)
	channels, err := loadStoredChannels(p.db, func(key []byte, err error) {
		Log.Warningf("quarantine channel record %s at startup: %v", key, err)
	}, refs)
	return channels, refs, err
}

func loadStoredChannels(kv db.KVDB, quarantine func([]byte, error), refs map[string]channelDiskRef) (map[string]*ChannelInDB, error) {
	result := make(map[string]*ChannelInDB)
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_CHANNEL)
	err := kv.BatchRead(prefix, false, func(k, v []byte) error {
		id, err := ParseChannelKey(string(k))
		var channel *ChannelInDB
		var ref [32]byte
		if err == nil {
			channel, err = decodeStoredChannelRef(id, v, kv, &ref)
		}
		if err != nil {
			if quarantine != nil {
				quarantine(k, err)
				return nil
			}
			return err
		}
		result[channel.ChannelId] = channel
		if refs != nil {
			if ref != ([32]byte{}) {
				refs[channel.ChannelId] = channelDiskRef{owner: ref}
			} else if channel.Status == CS_READY && canStoreRGBChan(channel) {
				refs[channel.ChannelId] = channelDiskRef{legacy: sha256.Sum256(v)}
			}
		}
		Log.Infof("channel %s loaded, status %x, commit height %d", channel.ChannelId, channel.Status, channel.CommitHeight)
		return nil
	})
	return result, err
}

func decodeStoredChannel(channelID string, raw []byte, database ...db.KVDB) (*ChannelInDB, error) {
	var kv db.KVDB
	if len(database) != 0 {
		kv = database[0]
	}
	return decodeStoredChannelRef(channelID, raw, kv, nil)
}

func decodeStoredChannelRef(channelID string, raw []byte, kv db.KVDB, ref *[32]byte) (*ChannelInDB, error) {
	var channel ChannelInDB
	if err := decodeLocalSTPChan(kv, raw, &channel, ref); err != nil {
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
		if err := decodeSTPJournal(p.db, raw, &record); err != nil {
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
	if err := decodeSTPPrepared(p.db, raw, &prepared, false); err != nil {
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

// SaveCoopCloseSnapshot is the common signed-state boundary. Private proofs
// must commit with their reservation, signed channel and input claims.
func (p *Manager) SaveCoopCloseSnapshot(resv *ClosingReservation) error {
	if err := resv.matchClosePlan(); err != nil {
		return err
	}
	c := resv.Channel
	if len(c.ClosingAssetProofs) != 0 {
		stored, err := p.storeCloseProofs(resv)
		if err != nil {
			return err
		}
		if stored {
			c.closePlan = nil
			return nil
		}
	}
	if err := SaveReservation(p.db, &resv.ClosingDataInDB); err != nil {
		return err
	}
	if err := p.saveChannelToDB(c); err != nil {
		return err
	}
	c.closePlan = nil
	return nil
}

func (p *Manager) SavePaymentChannel(resv *PaymentReservation) error {
	if resv == nil || resv.Channel == nil {
		return fmt.Errorf("payment channel is missing")
	}
	if err := p.saveAcceptedPayment(resv); err != nil {
		return err
	}
	p.backupChannel(resv.Channel)
	return nil
}

func (p *Manager) SavePaymentBackup(resv *PaymentReservation) error {
	if resv == nil || resv.OldChannel == nil {
		return fmt.Errorf("previous payment channel is missing")
	}
	return savePayChannelBackup(p.db, &resv.OldChannel.ChannelInDB, resv.hasPaymentMaterial())
}

// SaveSpliceInSnapshot persists the final channel with its proof owner when
// needed. Backups still use the ordinary channel snapshot.
func (p *Manager) SaveSpliceInSnapshot(resv *SplicingReservation) error {
	if resv == nil || resv.Channel == nil {
		return fmt.Errorf("splicing channel is missing")
	}
	c := resv.Channel
	if resv.InReq == nil || resv.InReq.Reason == SPLICING_REASON_REMOTE ||
		len(resv.InReq.PreTxInputs) != 0 || resv.AssetName == nil {
		return p.SaveChannelToDB(c)
	}
	if err := p.saveSpliceInSnapshot(resv); err != nil {
		return err
	}
	p.backupChannel(c)
	return nil
}

// A reservation's legacy DataInDB does not contain its complete transient
// RevocationInfo. channel assets therefore retain the complete signed candidate
// and private funding context in one independent durable value before a
// signature leaves this node or an older commitment secret is disclosed.
type stpCommitmentRecord struct {
	Version           uint32
	ChannelID         string
	Height            uint64
	Role              string
	AssetFunding      map[string][]byte
	AssetEntropy      [32]byte
	Commitment        *ChannelCommitment
	Channel           *ChannelInDB
	RevokedPrevious   bool
	RGBRecovery       bool
	RGBRecoveryHash   [32]byte
	rgbRecoveryRaw    []byte
	rgbRecoveryKey    []byte
	rgbRecoveryLeaves rgbSTPProofLeaves
}

func (record *stpCommitmentRecord) reuseCommitProof(stored *stpCommitmentRecord) {
	record.RGBRecovery = stored.RGBRecovery && stored.Commitment != nil && stored.Commitment.CommitTx != nil &&
		stored.Commitment.CommitTx.TxID() == record.Commitment.CommitTx.TxID()
}

func (record *stpCommitmentRecord) prepareStorage(options []stpCommitWriteOption) error {
	if len(options) != 0 && options[0].payment {
		record.RGBRecovery = record.RGBRecovery || canStoreRGBChan(record.Channel)
	}
	if record.RGBRecovery {
		if len(options) == 0 || options[0].record == nil {
			return fmt.Errorf("RGB commitment requires atomic proof storage")
		}
		if err := freezeRGBSTPRecovery(record); err != nil {
			return err
		}
	}
	return nil
}

func (p *Manager) storeCommitRecord(channel *Channel, record *stpCommitmentRecord, key, value []byte) error {
	if !record.RGBRecovery {
		return putSTPChannelOwnedRecord(p.db, p.utxoLockerL1, key, value, collectSTPChannelInputClaims(&channel.ChannelInDB))
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put(key, value); err != nil {
		return err
	}
	if err := stageRGBSTPRecovery(p.db, batch, record); err != nil {
		return err
	}
	return p.flushChannelInputClaims(batch, string(key), &channel.ChannelInDB)
}
