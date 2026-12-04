package wallet

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/wire"
)

// This is a typed owner in the existing protected-input ledger, not another
// asset store. The original business key stays recoverable for actual proof
// validation, but ordinary selection does not read that record.
const stpChannelCarrierClaimPrefix = "stp-channel-carrier:"

func stpChannelCarrierClaim(protocol, owner string) string {
	return stpChannelCarrierClaimPrefix + protocol + ":" + owner
}

func parseSTPChannelCarrierClaim(source string) (protocol, owner string, err error) {
	value, typed := strings.CutPrefix(source, stpChannelCarrierClaimPrefix)
	if !typed {
		return "", "", nil
	}
	protocol, owner, ok := strings.Cut(value, ":")
	_, registered := stpAssetProtocols.byName[protocol].(STPAssetChannelProtocol)
	if !ok || !registered {
		return "", "", errInvalidBusinessInputLock
	}
	for _, prefix := range []string{DB_KEY_CHANNEL, "stp-commitment-", "stp-prepared-recovery-"} {
		if suffix, match := strings.CutPrefix(owner, GetDBKeyPrefix()+prefix); match && suffix != "" {
			return protocol, owner, nil
		}
	}
	return "", "", errInvalidBusinessInputLock
}

type stpChannelCarrierOwners struct {
	protocol string
	owners   map[string]struct{}
}

type stpChannelCarrierIndex map[string]stpChannelCarrierOwners

func (index stpChannelCarrierIndex) add(point, protocol, owner string) error {
	outpoint, err := wire.NewOutPointFromString(point)
	if err != nil || outpoint.String() != point {
		return fmt.Errorf("%w: invalid channel carrier outpoint", errInvalidBusinessInputLock)
	}
	entry := index[point]
	if len(entry.owners) != 0 && entry.protocol != protocol {
		return fmt.Errorf("%w: conflicting channel carrier protocols at %s", errInvalidBusinessInputLock, point)
	}
	if len(entry.owners) == 0 {
		entry = stpChannelCarrierOwners{protocol: protocol, owners: make(map[string]struct{})}
	}
	entry.owners[owner] = struct{}{}
	index[point] = entry
	return nil
}

// Simulate only touched points before the batch commits. When changing
// owners, removals precede additions; a failed write publishes neither index
// nor custody facts. Call only under the locker mutex after a reload.
func (p *UtxoLocker) channelCarrierChanges(changed protectedInputSources) (stpChannelCarrierIndex, error) {
	var next stpChannelCarrierIndex
	type typedSource struct{ protocol, owner, key string }
	var typed []typedSource
	for source, newPoints := range changed {
		protocol, owner, err := parseSTPChannelCarrierClaim(source)
		if err != nil {
			return nil, err
		}
		if protocol == "" {
			continue
		}
		if next == nil {
			next = make(stpChannelCarrierIndex)
		}
		typed = append(typed, typedSource{protocol, owner, source})
		capture := func(point string) {
			if _, copied := next[point]; !copied {
				entry := p.channelCarriers[point]
				next[point] = stpChannelCarrierOwners{entry.protocol, maps.Clone(entry.owners)}
			}
		}
		for point := range p.protectedSources[source] {
			capture(point)
			entry := next[point]
			if _, exists := entry.owners[owner]; !exists || entry.protocol != protocol {
				return nil, errInvalidBusinessInputLock
			}
			delete(entry.owners, owner)
		}
		for point := range newPoints {
			capture(point)
		}
	}
	for _, source := range typed {
		for point := range changed[source.key] {
			if err := next.add(point, source.protocol, source.owner); err != nil {
				return nil, err
			}
		}
	}
	return next, nil
}

// Caller holds the locker mutex and has refreshed the ledger. A confirmed
// spend hides the carrier, and rewind reactivates it without decoding history.
func (p *UtxoLocker) activeChannelCarrierProtocol(point string) string {
	if !p.protectedInputActive(point) {
		return ""
	}
	return p.channelCarriers[point].protocol
}

// This is only used by a protocol that must compare the actual signed source.
// The caller owns the returned list and does not need to hold the locker
// while reading the corresponding business records or verifying proof.
func (p *UtxoLocker) activeChannelCarrierOwners(point, protocol string) []string {
	if protocol == "" || p.activeChannelCarrierProtocol(point) != protocol {
		return nil
	}
	return slices.Sorted(maps.Keys(p.channelCarriers[point].owners))
}
