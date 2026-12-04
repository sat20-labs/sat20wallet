package wallet

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
)

// Each independently accepted SatsNet action has a distinct immutable key.
// Different wallet runtimes can add/cancel actions without rewriting the
// original Settings lock or another accepted action for the same outpoint.
type satsNetAcceptedAction struct {
	point, txid string
}

type satsNetAcceptedWrite struct {
	scope     string
	presence  bool
	baseScope bool // only the short-lived base lock owns this proof
}

// The value is the optional independently recorded wallet scope. Empty
// scopes belong to raw accepts. The empty ID positively quarantines this
// point, but is never a valid action for dispatch, Settings or retirement.
type satsNetAcceptedInputs map[string]map[string]string

func (p *UtxoLocker) satsNetAcceptedPrefix() string {
	return GetDBKeyPrefix() + "utxo-satsnet-accepted/" + p.network + "/"
}

func (p *UtxoLocker) satsNetAcceptedKey(action satsNetAcceptedAction) []byte {
	return []byte(p.satsNetAcceptedPrefix() + action.point + "/" + action.txid)
}

func satsNetAcceptedScopeDigest(scope string) string {
	h := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(h[:])
}

func (p *UtxoLocker) satsNetAcceptedScopeKey(action satsNetAcceptedAction, scope string) []byte {
	return append(p.satsNetAcceptedKey(action), ("/scope/" + satsNetAcceptedScopeDigest(scope))...)
}

func (p *UtxoLocker) satsNetBaseScopeKey(action satsNetAcceptedAction, scope string) []byte {
	return append(p.satsNetAcceptedKey(action), ("/base-scope/" + satsNetAcceptedScopeDigest(scope))...)
}

func (p *UtxoLocker) loadSatsNetAcceptedInputs() (satsNetAcceptedInputs, map[satsNetAcceptedAction]string, error) {
	if p.network != L2_NETWORK_SATOSHI {
		return nil, nil, nil
	}
	result := make(satsNetAcceptedInputs)
	scopes := make(map[satsNetAcceptedAction]string)
	prefix := p.satsNetAcceptedPrefix()
	err := p.db.BatchRead([]byte(prefix), false, func(key, payload []byte) error {
		value, ok := strings.CutPrefix(string(key), prefix)
		point, suffix, split := strings.Cut(value, "/")
		parsed, err := wire.NewOutPointFromString(point)
		if !ok || err != nil || parsed == nil || parsed.String() != point {
			return fmt.Errorf("SatsNet accepted-action record has no attributable outpoint")
		}
		id, lane, nested := strings.Cut(suffix, "/")
		if !split || !canonicalSettlementTxID(id) {
			result.add(satsNetAcceptedAction{point, ""}, "")
		} else if !nested && bytes.Equal(payload, []byte{1}) {
			result.add(satsNetAcceptedAction{point, id}, "")
		} else if scope := string(payload); nested && validSettingsActionScope(scope) &&
			(lane == "scope/"+satsNetAcceptedScopeDigest(scope) || lane == "base-scope/"+satsNetAcceptedScopeDigest(scope)) {
			action := satsNetAcceptedAction{point, id}
			if previous, exists := scopes[action]; exists && previous != scope {
				// Two concurrent writers cannot replace independent
				// ownership evidence. A disputed scope authorizes neither.
				result.add(satsNetAcceptedAction{point, ""}, "")
			} else {
				scopes[action] = scope
			}
		} else {
			result.add(satsNetAcceptedAction{point, ""}, "")
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	for action, scope := range scopes {
		if _, exists := result[action.point][action.txid]; exists {
			result.add(action, scope)
		}
	}
	return result, scopes, nil
}

func validSettingsActionScope(scope string) bool {
	parts := strings.Split(scope, "/")
	if len(parts) != 3 || parts[1] == "" {
		return false
	}
	for _, part := range parts {
		if strings.TrimSpace(part) != part || strings.IndexFunc(part, func(r rune) bool {
			return r < 33 || r > 126
		}) >= 0 {
			return false
		}
	}
	index, err := strconv.ParseUint(parts[2], 10, 32)
	return err == nil && strconv.FormatUint(index, 10) == parts[2]
}

func (accepted satsNetAcceptedInputs) add(action satsNetAcceptedAction, scope string) {
	if accepted[action.point] == nil {
		accepted[action.point] = make(map[string]string)
	}
	accepted[action.point][action.txid] = scope
}

func (accepted satsNetAcceptedInputs) remove(action satsNetAcceptedAction) {
	ids := accepted[action.point]
	delete(ids, action.txid)
	if len(ids) == 0 {
		delete(accepted, action.point)
	}
}

func (accepted satsNetAcceptedInputs) quarantined(point string) bool {
	_, damaged := accepted[point][""]
	return damaged
}

func (p *UtxoLocker) satsNetAcceptedLock(point, id string) *LockedUtxo {
	scope, exists := p.satsNetAccepted[point][id]
	if id == "" || !exists {
		return nil
	}
	return satsNetAcceptedLockIdentity(id, scope)
}

func satsNetAcceptedLockIdentity(id, scope string) *LockedUtxo {
	return &LockedUtxo{Reason: sdkcommon.UtxoLockBroadcasted, ModuleActionID: id, ModuleScope: scope}
}

func (p *UtxoLocker) satsNetBaseSettingsScope(point string, row *LockedUtxo) string {
	if row == nil || row.Reason != sdkcommon.UtxoLockBroadcasted || !canonicalSettlementTxID(row.ModuleActionID) ||
		row.Owner != nil || row.ReservationID != "" || row.ManualWalletID != 0 || row.ManualL1Scope != "" ||
		row.RGB11CarrierReason != "" || row.ReservationPreviousReason != "" {
		return ""
	}
	if validSettingsActionScope(row.ModuleScope) {
		return row.ModuleScope
	}
	return p.satsNetAcceptedScopes[satsNetAcceptedAction{point, row.ModuleActionID}]
}

func (p *UtxoLocker) satsNetAcceptedActionActive(point, id, scope string) bool {
	if id == "" || scope == "" || p.satsNetAccepted.quarantined(point) {
		return true
	}
	row := p.satsNetAcceptedLock(point, id)
	release, ok := p.settingsOverrides[settingsUTXOReleaseKey(point, id)]
	return row == nil || !ok || release.Scope != scope || release.Incarnation != settingsUTXORowIdentity(row, true)
}

func (p *UtxoLocker) satsNetAcceptedActive(point, exceptAction string) bool {
	for id, scope := range p.satsNetAccepted[point] {
		if (id == "" || id != exceptAction) && p.satsNetAcceptedActionActive(point, id, scope) {
			return true
		}
	}
	return false
}

// Caller holds the locker mutex. Presence writes are immutable and never
// overwrite a sibling action or a wallet scope recorded by the real signer.
func (p *UtxoLocker) stageSatsNetAcceptedInputs(batch indexer.WriteBatch, add map[satsNetAcceptedAction]satsNetAcceptedWrite,
	remove []satsNetAcceptedAction) error {
	if len(add) != 0 || len(remove) != 0 {
		if p.network != L2_NETWORK_SATOSHI {
			return fmt.Errorf("accepted-action guard requires SatsNet")
		}
	}
	for action, write := range add {
		if write.presence {
			if err := batch.Put(p.satsNetAcceptedKey(action), []byte{1}); err != nil {
				return err
			}
		}
		if write.scope != "" {
			key := p.satsNetAcceptedScopeKey(action, write.scope)
			if write.baseScope {
				key = p.satsNetBaseScopeKey(action, write.scope)
			}
			if err := batch.Put(key, []byte(write.scope)); err != nil {
				return err
			}
		}
	}
	for _, action := range remove {
		if err := batch.Delete(p.satsNetAcceptedKey(action)); err != nil {
			return err
		}
		// Keep immutable provenance and the Settings tombstone inert after
		// retirement, so a later raw replay of this exact action cannot
		// forget the existing release or grant scope to a distinct action.
	}
	return nil
}

func (p *UtxoLocker) existingLockSnapshot() (map[string]*LockedUtxo, satsNetAcceptedInputs, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return nil, nil, err
	}
	rows := make(map[string]*LockedUtxo, len(p.lockmap))
	for point, row := range p.lockmap {
		rows[point] = cloneLockedUtxo(row)
	}
	accepted := make(satsNetAcceptedInputs, len(p.satsNetAccepted))
	for point, ids := range p.satsNetAccepted {
		accepted[point] = maps.Clone(ids)
	}
	return rows, accepted, nil
}

// A sparse existing-UTXO batch can omit mempool spends and I/O failures.
// Only query exact actions attached to missing independent-guard points.
func (p *UtxoLocker) confirmedSatsNetAcceptedInputs(saved map[string]*LockedUtxo,
	accepted satsNetAcceptedInputs, present map[string]bool) map[string]bool {
	if len(accepted) == 0 {
		return nil
	}
	observed := make(map[string]bool)
	spent := make(map[string]bool)
	for point, ids := range accepted {
		if present[point] || accepted.quarantined(point) {
			continue
		}
		actions := make([]string, 0, len(ids)+1)
		for id := range ids {
			actions = append(actions, id)
		}
		if row := saved[point]; row != nil && canonicalSettlementTxID(row.ModuleActionID) {
			actions = append(actions, row.ModuleActionID)
		}
		for _, id := range actions {
			confirmed, queried := observed[id]
			if !queried {
				info, err := p.rpcClient.GetTxInfo(id)
				confirmed = err == nil && info != nil && info.TxID == id && info.Confirmations > 0 &&
					info.BlockHeight > 0 && (info.BlockHash == "" || canonicalSettlementTxID(info.BlockHash))
				// The SatsNet simpleinfo route sets positive confirmations
				// and height only for the node's best chain; it omits the hash.
				observed[id] = confirmed
			}
			if confirmed {
				spent[point] = true
				break
			}
		}
	}
	return spent
}
