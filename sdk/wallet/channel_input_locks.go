package wallet

import (
	"fmt"

	db "github.com/sat20-labs/indexer/common"
)

type stpChannelInputClaims struct {
	parents  map[string]struct{}
	carriers map[string]map[string]struct{} // actual funding bucket by protocol
}

// Durable channel funding is not personal-wallet inventory. Retain the
// protocol's funding inputs and the inputs of signed parents, not their change
// or withdrawal outputs. A signed parent can protect plain fees as well; its
// inputs alone say nothing about which protocol proof is required.
func collectSTPChannelInputClaims(channel *ChannelInDB) stpChannelInputClaims {
	var claims stpChannelInputClaims
	if channel == nil {
		return claims
	}
	var carrierPoints map[string]struct{}
	for asset, outputs := range channel.FundingUtxos {
		if _, proofAdapter := stpAssetProtocols.byName[asset.Protocol].(STPAssetChannelProtocol); !proofAdapter {
			continue
		}
		for _, output := range outputs {
			if output != nil {
				if claims.carriers == nil {
					claims.carriers = make(map[string]map[string]struct{})
					carrierPoints = make(map[string]struct{})
				}
				bucket := claims.carriers[asset.Protocol]
				if bucket == nil {
					bucket = make(map[string]struct{})
					claims.carriers[asset.Protocol] = bucket
				}
				bucket[output.OutPointStr] = struct{}{}
				carrierPoints[output.OutPointStr] = struct{}{}
			}
		}
	}
	// Never let a missing/unreadable sidecar reclassify a known protocol
	// carrier as ordinary. Conversely, a plain channel's funding parents
	// do not acquire an independent protocol claim.
	if len(channel.AssetFunding) == 0 && len(carrierPoints) == 0 {
		return claims
	}
	for _, tx := range channel.FundingParents {
		if tx != nil {
			for _, input := range tx.TxIn {
				point := input.PreviousOutPoint.String()
				if _, typed := carrierPoints[point]; typed {
					continue // One owner must not count the same carrier twice.
				}
				if claims.parents == nil {
					claims.parents = make(map[string]struct{})
				}
				claims.parents[point] = struct{}{}
			}
		}
	}
	return claims
}

func (claims stpChannelInputClaims) hasInputs() bool {
	return len(claims.parents) != 0 || len(claims.carriers) != 0
}

// Applying empty per-protocol entries retires the prior typed source when a
// channel exits a protocol, or when the exact owner record is deleted.
func (claims stpChannelInputClaims) addOwner(sources protectedInputSources, owner string) {
	sources[owner] = claims.parents
	for _, protocol := range stpAssetProtocols.ordered {
		if _, typed := protocol.(STPAssetChannelProtocol); typed {
			sources[stpChannelCarrierClaim(protocol.Protocol(), owner)] = claims.carriers[protocol.Protocol()]
		}
	}
}

func stpProtectedInputs(channel *ChannelInDB) map[string]struct{} {
	claims := collectSTPChannelInputClaims(channel)
	if !claims.hasInputs() {
		return nil
	}
	points := claims.parents
	if points == nil {
		points = make(map[string]struct{})
	}
	for _, bucket := range claims.carriers {
		for point := range bucket {
			points[point] = struct{}{}
		}
	}
	return points
}

func putSTPChannelOwnedRecord(kv db.KVDB, locker *UtxoLocker, key, raw []byte, claims stpChannelInputClaims) error {
	if locker == nil {
		if claims.hasInputs() {
			return fmt.Errorf("cannot persist channel input ownership without the L1 locker")
		}
		return kv.Write(key, raw)
	}
	sources := make(protectedInputSources)
	claims.addOwner(sources, string(key))
	return locker.putWithProtectedInputSources(key, raw, sources)
}

// The batch already contains the channel snapshot and any associated recovery
// journals. Its ownership facts must commit with that same snapshot.
func (p *Manager) flushChannelInputClaims(batch db.WriteBatch, key string, channel *ChannelInDB, retired ...string) error {
	claims := collectSTPChannelInputClaims(channel)
	if p.utxoLockerL1 == nil && !claims.hasInputs() && len(retired) == 0 {
		return batch.Flush()
	}
	sources := make(protectedInputSources)
	claims.addOwner(sources, key)
	for _, owner := range retired {
		if owner != key {
			(stpChannelInputClaims{}).addOwner(sources, owner)
		}
	}
	return p.utxoLockerL1.persistProtectedInputs(batch, sources)
}
