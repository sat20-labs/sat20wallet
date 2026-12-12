package wallet

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

const stpAcceptedFundingPrefix = "stp-accepted-funding:"

// An explicitly admitted source is not part of an active commitment until
// expansion succeeds. Its canonical material and exclusive ownership protect
// it from all other funding/fee selection in the meantime.
type stpAcceptedFunding struct {
	ChannelID   string
	FundingTime int64
	Entropy     [32]byte
	Point       string
	Script      []byte
	Asset       indexer.AssetName
	Allocation  indexer.AssetInfo
	Inventory   []byte
}

type stpExternalChannelFundingAdapter interface {
	acceptedFundingSource([]byte, string) ([]byte, indexer.AssetInfo, error)
}

type stpExternalFundingLockPolicy interface {
	allowsExternalCarrierLock(*LockedUtxo) bool
}

func stpAcceptedFundingKey(point string) string {
	return GetDBKeyPrefix() + stpAcceptedFundingPrefix + point
}
func stpAcceptedFundingClaim(protocol, point string) string {
	return GetDBKeyPrefix() + stpAcceptedFundingPrefix + protocol + ":" + point
}

func stpAcceptedFundingStartedKey(point string) []byte {
	return []byte(GetDBKeyPrefix() + "stp-accepted-funding-started:" + point)
}

func (p *Manager) acceptedFunding(point string) (*stpAcceptedFunding, error) {
	if p.db == nil {
		return nil, nil
	}
	raw, err := p.db.Read([]byte(stpAcceptedFundingKey(point)))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record stpAcceptedFunding
	if err := DecodeFromBytes(raw, &record); err != nil {
		return nil, err
	}
	if record.Point != point || record.ChannelID == "" || record.Asset.Protocol == "" ||
		record.Entropy == ([32]byte{}) || len(record.Script) == 0 || len(record.Inventory) == 0 ||
		record.Allocation.Name.Protocol != record.Asset.Protocol {
		return nil, fmt.Errorf("invalid accepted channel funding record")
	}
	return &record, nil
}

func (f *stpAcceptedFunding) matches(channel *Channel, asset *indexer.AssetName) bool {
	return f != nil && channel != nil && f.ChannelID == channel.ChannelId && f.FundingTime == channel.FundingTime &&
		bytes.Equal(f.Script, channel.GetChannelPkScript()) &&
		(channel.AssetEntropy == ([32]byte{}) || f.Entropy == channel.AssetEntropy) && (asset == nil || f.Asset == *asset)
}

// Caller holds the channel lock. Indexer work on an expansion list uses only
// this immutable custody context, never the active channel's funding maps.
func snapshotExternalFundingCustody(channel *Channel) *Channel {
	return &Channel{ChannelInDB: ChannelInDB{ChannelId: channel.ChannelId, FundingTime: channel.FundingTime,
		AssetEntropy: channel.AssetEntropy, RedeemScript: bytes.Clone(channel.RedeemScript)}}
}

// Caller holds the locker lock. An explicit same-channel carrier may use its
// exact accepted funding record; an unknown/manual/reserved/foreign lock may
// not be bypassed even by an otherwise valid proof.
func expansionCustodyLocked(locker *UtxoLocker, point, protocol string, accepted *stpAcceptedFunding) error {
	if locker.confirmedL1InputSpent(point) {
		return fmt.Errorf("%w: %s has a recorded L1 spend", ErrUtxoReserved, point)
	}
	var claim string
	if accepted != nil {
		claim = stpAcceptedFundingClaim(protocol, point)
	}
	if locker.protectedInputActive(point) && (claim == "" || !locker.hasExclusiveActiveInputClaim(point, claim)) {
		return fmt.Errorf("%w: %s belongs to a different L1 operation", ErrUtxoReserved, point)
	}
	lock := locker.lockmap[point]
	if lock == nil {
		return nil
	}
	policy, allowMarker := stpAssetProtocols.byName[protocol].(stpExternalFundingLockPolicy)
	if lock.Owner != nil || lock.ManualWalletID != 0 || lock.ReservationID != "" ||
		accepted == nil || lock.requiredProofProtocol() != protocol || !allowMarker ||
		!policy.allowsExternalCarrierLock(lock) {
		return fmt.Errorf("%w: %s is not claimable by this channel", ErrUtxoReserved, point)
	}
	return nil
}

func (p *Manager) expansionInputCustody(channel *Channel, asset *indexer.AssetName, point string) error {
	if p.utxoLockerL1 == nil {
		if p.db == nil {
			return nil
		} // ledger-free planner fixtures only
		return fmt.Errorf("L1 UTXO locker unavailable for channel expansion")
	}
	locker := p.utxoLockerL1
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return err
	}
	if !locker.inputLocked(point) {
		return nil
	}
	if asset == nil {
		return fmt.Errorf("%w: %s is a managed input", ErrUtxoReserved, point)
	}
	if _, supported := stpAssetProtocols.byName[asset.Protocol].(stpExternalChannelFundingAdapter); !supported {
		return fmt.Errorf("%w: %s is a managed input", ErrUtxoReserved, point)
	}
	accepted, err := p.acceptedFunding(point)
	if err != nil {
		return err
	}
	if !accepted.matches(channel, asset) {
		return fmt.Errorf("%w: %s has no matching authenticated channel funding", ErrUtxoReserved, point)
	}
	return expansionCustodyLocked(locker, point, asset.Protocol, accepted)
}

func (p *Manager) persistAcceptedFunding(channel *Channel, asset *AssetName, inputs []*TxOutput,
	adapter stpExternalChannelFundingAdapter, proof []byte, entropy [32]byte) error {
	locker := p.utxoLockerL1
	if locker == nil || p.db == nil {
		return fmt.Errorf("accepted channel funding requires durable input protection")
	}
	records := make(map[string]stpAcceptedFunding, len(inputs))
	for _, input := range inputs {
		if input == nil || channel.ChannelId == "" || !bytes.Equal(input.OutValue.PkScript, channel.GetChannelPkScript()) {
			return fmt.Errorf("accepted funding is not the channel's exact Bitcoin carrier")
		}
		point, err := wire.NewOutPointFromString(input.OutPointStr)
		if err != nil || point.String() != input.OutPointStr {
			return fmt.Errorf("invalid accepted channel funding outpoint")
		}
		raw, allocation, err := adapter.acceptedFundingSource(proof, input.OutPointStr)
		if err != nil {
			return err
		}
		records[input.OutPointStr] = stpAcceptedFunding{ChannelID: channel.ChannelId, FundingTime: channel.FundingTime,
			Entropy: entropy, Point: input.OutPointStr, Script: bytes.Clone(input.OutValue.PkScript),
			Asset: asset.AssetName, Allocation: allocation, Inventory: raw}
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return err
	}
	scope := []byte(fmt.Sprintf("%sstp-accepted-funding-context:%s:%d", GetDBKeyPrefix(), channel.ChannelId, channel.FundingTime))
	var savedEntropy [32]byte
	previous, err := p.db.Read(scope)
	switch {
	case errors.Is(err, indexer.ErrKeyNotFound):
		raw, err := EncodeToBytes(entropy)
		if err != nil {
			return err
		}
		if err := batch.Put(scope, raw); err != nil {
			return err
		}
	case err != nil:
		return err
	case DecodeFromBytes(previous, &savedEntropy) != nil || savedEntropy != entropy:
		return fmt.Errorf("accepted sources disagree on the same channel's funding entropy")
	}
	claims := make(protectedInputSources, len(records))
	for point, newRecord := range records {
		old, err := p.acceptedFunding(point)
		if err != nil {
			return err
		}
		// The exact Bitcoin carrier and authenticated proof have already been
		// checked above. Only this immutable source can own a preexisting claim.
		if err := expansionCustodyLocked(locker, point, asset.Protocol, &newRecord); err != nil {
			return err
		}
		key := stpAcceptedFundingKey(point)
		claim := stpAcceptedFundingClaim(asset.Protocol, point)
		if old == nil && locker.hasExclusiveActiveInputClaim(point, claim) {
			return fmt.Errorf("accepted channel funding owner has lost its immutable material")
		}
		rollover := old != nil && old.FundingTime != newRecord.FundingTime
		if old != nil && (old.ChannelID != newRecord.ChannelID || old.Asset != newRecord.Asset ||
			!bytes.Equal(old.Script, newRecord.Script) || !bytes.Equal(old.Inventory, newRecord.Inventory) ||
			(!rollover && old.Entropy != newRecord.Entropy)) {
			return fmt.Errorf("%w: accepted funding material already belongs to a different obligation", ErrUtxoReserved)
		}
		if rollover {
			// A newer channel at the same P2WSH can readmit an untouched source
			// only on this explicit, independently validated path. Cleanup never
			// frees it as white sats. An emitted authorization is never moved.
			if old.FundingTime >= newRecord.FundingTime || !locker.hasExclusiveActiveInputClaim(point, claim) {
				return fmt.Errorf("%w: accepted funding still belongs to its previous channel", ErrUtxoReserved)
			}
			if _, err := p.db.Read(stpAcceptedFundingStartedKey(point)); !errors.Is(err, indexer.ErrKeyNotFound) {
				if err != nil {
					return err
				}
				return fmt.Errorf("%w: accepted funding has a previous expansion authorization; recover that operation first", ErrUtxoReserved)
			}
		}
		if old == nil || rollover {
			raw, err := EncodeToBytes(&newRecord)
			if err != nil {
				return err
			}
			if err := batch.Put([]byte(key), raw); err != nil {
				return err
			}
		}
		claims[claim] = map[string]struct{}{point: {}}
	}
	return locker.persistProtectedInputsLocked(batch, claims)
}

// Seal a staged source before sending an expansion authorization or adopting
// an incoming one. An unknown RPC result can leave the peer with the signed
// request; a missing local journal therefore cannot prove it safe to move.
// The append-only marker never changes ownership or publishes a new claim.
func (p *Manager) markAcceptedExpansionStarted(channel *Channel, asset *AssetName, point string, entropy [32]byte) error {
	if _, private := stpAssetProtocols.byName[asset.Protocol].(stpExternalChannelFundingAdapter); !private || p.db == nil {
		return nil
	}
	locker := p.utxoLockerL1
	if locker == nil {
		return fmt.Errorf("L1 UTXO locker unavailable for channel expansion")
	}
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return err
	}
	record, err := p.acceptedFunding(point)
	if err != nil || record == nil {
		return err
	}
	if !record.matches(channel, &asset.AssetName) || record.Entropy != entropy ||
		!locker.hasExclusiveActiveInputClaim(point, stpAcceptedFundingClaim(asset.Protocol, point)) {
		return fmt.Errorf("%w: accepted expansion source changed before authorization", ErrUtxoReserved)
	}
	if err := expansionCustodyLocked(locker, point, asset.Protocol, record); err != nil {
		return err
	}
	key := stpAcceptedFundingStartedKey(point)
	if _, err := p.db.Read(key); !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	return p.db.Write(key, []byte{1})
}

// Called only after actual adapter validation. Matching a custody claim is
// never itself proof: the independently validated request must carry the
// same immutable source and channel entropy.
func (p *Manager) verifyAcceptedExpansionSource(channel *Channel, asset *AssetName, point string, proof []byte, entropy [32]byte) error {
	adapter, supported := stpAssetProtocols.byName[asset.Protocol].(stpExternalChannelFundingAdapter)
	if !supported {
		return nil
	}
	accepted, err := p.acceptedFunding(point)
	if err != nil || accepted == nil {
		return err
	}
	if !accepted.matches(channel, &asset.AssetName) || entropy != accepted.Entropy {
		return fmt.Errorf("expansion proof is from a different accepted channel generation")
	}
	raw, _, err := adapter.acceptedFundingSource(proof, point)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, accepted.Inventory) {
		return fmt.Errorf("expansion changed its immutable accepted source proof")
	}
	return nil
}
