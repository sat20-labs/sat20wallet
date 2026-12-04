package wallet

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/btcsuite/btcd/wire"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	stxscript "github.com/sat20-labs/satoshinet/txscript"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// SettingsUTXORelease is a short-lived confirmation challenge, not a DApp
// permission. DiscardRGB requires explicit consent to remove this holding.
type SettingsUTXORelease struct {
	Token            string `json:"token"`
	Chain            string `json:"chain"`
	Outpoint         string `json:"outpoint"`
	Reason           string `json:"reason"`
	AccountIndex     uint32 `json:"account_index"`
	RGB              bool   `json:"rgb"`
	DiscardRGB       bool   `json:"discard_rgb,omitempty"`
	Damaged          bool   `json:"damaged"`
	IndependentGuard bool   `json:"independent_guard"`
}

type settingsUTXOReleaseIntent struct {
	view        SettingsUTXORelease
	scope       string
	actionID    string
	walletID    int64
	rowIdentity [32]byte
	incarnation [32]byte
	projection  [32]byte
	revision    int64
	expiry      time.Time
}

// Suppression is deliberately separate from the source's original record.
// An IndexedDB writer cannot delete or overwrite a concurrent new lock merely
// because it held a stale in-memory snapshot. Only an exact current match has
// any effect; the original lock/proof stays available to the chain consumer.
type settingsUTXOOverride struct {
	Scope       string
	Reason      string
	Incarnation [32]byte
	ReleasedAt  int64
	Prior       []byte
}

func (l *UtxoLocker) settingsOverridePrefix() string {
	return GetDBKeyPrefix() + "utxo-settings-release-" + l.network + "/"
}

func (l *UtxoLocker) readSettingsOverrides() (map[string]settingsUTXOOverride, error) {
	overrides := make(map[string]settingsUTXOOverride)
	prefix := l.settingsOverridePrefix()
	err := l.db.BatchRead([]byte(prefix), false, func(key, raw []byte) error {
		var row settingsUTXOOverride
		if err := DecodeFromBytes(raw, &row); err != nil ||
			row.Scope == "" || row.ReleasedAt <= 0 || row.Incarnation == ([32]byte{}) {
			// A broken optional record can never remove protection and must
			// not make unrelated existing locks unreadable.
			return nil
		}
		overrides[strings.TrimPrefix(string(key), prefix)] = row
		return nil
	})
	return overrides, err
}

func settingsUTXORowIdentity(row *LockedUtxo, normalizeRGB bool) [32]byte {
	if row == nil {
		return [32]byte{}
	}
	copy := cloneLockedUtxo(row)
	if normalizeRGB && isRGB11ExactCarrierMarker(copy) {
		// Chain confirmation/proof health may only change the phase.
		copy.Reason = sdkcommon.UtxoLockRGB
	}
	sort.Slice(copy.RGB11AddedAssignments, func(i, j int) bool {
		return bytes.Compare(copy.RGB11AddedAssignments[i][:], copy.RGB11AddedAssignments[j][:]) < 0
	})
	sort.Slice(copy.RGB11ProtectionIDs, func(i, j int) bool {
		return bytes.Compare(copy.RGB11ProtectionIDs[i][:], copy.RGB11ProtectionIDs[j][:]) < 0
	})
	encoded, err := EncodeToBytes(copy)
	if err != nil {
		return [32]byte{}
	}
	return sha256.Sum256(encoded)
}

func (l *UtxoLocker) isSettingsOverrideEffective(point string, row *LockedUtxo) bool {
	if l.matchesSettingsOverride(point, row, l.settingsOverrides) {
		return true
	}
	if l.network == L2_NETWORK_SATOSHI && !l.satsNetAccepted.quarantined(point) {
		if scope := l.satsNetBaseSettingsScope(point, row); scope != "" {
			// A late immutable raw acceptance may drop presentation
			// fields from the base without changing the released action.
			release, found := l.settingsOverrides[settingsUTXOReleaseKey(point, row.ModuleActionID)]
			return found && release.Scope == scope &&
				release.Incarnation == settingsUTXORowIdentity(satsNetAcceptedLockIdentity(row.ModuleActionID, scope), true)
		}
	}
	return false
}

func (l *UtxoLocker) matchesSettingsOverride(point string, row *LockedUtxo, records map[string]settingsUTXOOverride) bool {
	override, ok := records[point]
	if !ok || row == nil || row.ReservationID != "" || row.Owner != nil ||
		row.ManualWalletID != 0 || row.Reason == sdkcommon.UtxoLockManual || l.rgbSpendPins[point] != "" ||
		row.RGB11CarrierReason != "" || row.ReservationPreviousReason != "" {
		return false
	}
	return override.Incarnation == settingsUTXORowIdentity(row, true)
}

func settingsUTXOReleaseKey(point, actionID string) string {
	if actionID == "" {
		return point
	}
	return point + "/" + actionID
}

// Settings currently selects an outpoint. Never guess between two actions
// owned by this account and never select a peer/raw action. The token binds
// the one authorized incarnation and discloses any independent blocker.
func (l *UtxoLocker) satsNetSettingsReleaseRow(point, scope string) (*LockedUtxo, string, bool, error) {
	if l.settingsOverrideReadFailed || l.satsNetAccepted.quarantined(point) {
		return nil, "", false, ErrUtxoLockOwner
	}
	base := l.lockmap[point]
	baseActive := base != nil && !l.isSettingsOverrideEffective(point, base)
	var row *LockedUtxo
	var selected string
	if baseActive && l.satsNetBaseSettingsScope(point, base) == scope {
		row = base
	}
	for id, owner := range l.satsNetAccepted[point] {
		if owner != scope || !l.satsNetAcceptedActionActive(point, id, owner) {
			continue
		}
		if row != nil {
			return nil, "", false, fmt.Errorf("multiple locks on this output; an exact action must be selected: %w", ErrUtxoLockOwner)
		}
		row, selected = l.satsNetAcceptedLock(point, id), id
	}
	independent := l.protectedInputActive(point) || l.satsNetAcceptedActive(point, selected) || (selected != "" && baseActive)
	return row, selected, independent, nil
}

// PrepareSettingsUTXORelease is used only by the wallet's Settings surface.
// Unknown or peer-owned legacy rows cannot be attributed to the active user.
func (p *Manager) PrepareSettingsUTXORelease(chain, point string) (*SettingsUTXORelease, error) {
	release := p.beginRGB11Operation()
	defer release()
	view, intent, _, err := p.currentSettingsUTXORelease(chain, point)
	if err != nil {
		return nil, err
	}
	if view.DiscardRGB {
		p.rgbReservationMu.RLock()
		detach, err := p.settingsRGBProjection(intent)
		p.rgbReservationMu.RUnlock()
		if err != nil {
			return nil, err
		}
		intent.projection = detach.identity
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	view.Token = hex.EncodeToString(nonce[:])
	intent.view, intent.expiry = *view, time.Now().Add(time.Minute)
	p.settingsUTXOMu.Lock()
	p.settingsUTXOIntent = intent
	p.settingsUTXOMu.Unlock()
	return view, nil
}

func (p *Manager) ClearSettingsUTXORelease() {
	p.settingsUTXOMu.Lock()
	p.settingsUTXOIntent = nil
	p.settingsUTXOMu.Unlock()
}

func (p *Manager) ConfirmSettingsUTXORelease(token string, discardRGB ...bool) error {
	release := p.beginRGB11Operation()
	changedRGB := false
	defer func() {
		release()
		if changedRGB {
			p.NotifyAccountChanged()
		}
	}()
	p.settingsUTXOMu.Lock()
	intent := p.settingsUTXOIntent
	if intent == nil || token == "" || intent.view.Token != token {
		p.settingsUTXOMu.Unlock()
		return ErrUtxoLockOwner
	}
	p.settingsUTXOIntent = nil // confirmation is single-use, including errors
	p.settingsUTXOMu.Unlock()
	if time.Now().After(intent.expiry) {
		return fmt.Errorf("UTXO lock review expired")
	}
	if len(discardRGB) > 1 || intent.view.DiscardRGB != (len(discardRGB) == 1 && discardRGB[0]) {
		return ErrUtxoLockOwner
	}
	_, now, locker, err := p.currentSettingsUTXORelease(intent.view.Chain, intent.view.Outpoint)
	if err != nil {
		return err
	}
	if now.scope != intent.scope || now.walletID != intent.walletID || now.rowIdentity != intent.rowIdentity ||
		now.actionID != intent.actionID || now.revision != intent.revision ||
		now.view.DiscardRGB != intent.view.DiscardRGB {
		return fmt.Errorf("UTXO lock changed since review: %w", ErrUtxoLockOwner)
	}
	if intent.view.DiscardRGB {
		if err := p.commitSettingsRGBRelease(intent, locker); err != nil {
			return err
		}
		changedRGB = true
		return nil
	}
	point := intent.view.Outpoint
	locker.mutex.Lock()
	if err := locker.reload(); err != nil {
		locker.mutex.Unlock()
		return err
	}
	row, independent := locker.lockmap[point], locker.protectedInputActive(point)
	if intent.view.Chain == "satsnet" {
		var selected string
		row, selected, independent, err = locker.satsNetSettingsReleaseRow(point, intent.scope)
		if err != nil || selected != intent.actionID {
			locker.mutex.Unlock()
			return ErrUtxoLockOwner
		}
	}
	if locker.refreshTime != intent.revision || settingsUTXORowIdentity(row, false) != intent.rowIdentity ||
		locker.rgbSpendPins[point] != "" || independent != intent.view.IndependentGuard {
		locker.mutex.Unlock()
		return ErrUtxoLockOwner
	}
	prior, err := EncodeToBytes(row)
	if err == nil {
		err = locker.writeSettingsUTXOOverride(point, intent.actionID, row, settingsUTXOOverride{Scope: intent.scope,
			Reason: intent.view.Reason, Incarnation: intent.incarnation, ReleasedAt: time.Now().Unix(), Prior: prior})
	}
	locker.mutex.Unlock()
	if err != nil {
		return err
	}
	p.queueLocalL1AssetUpdate()
	return nil
}

func (p *Manager) currentSettingsUTXORelease(chain, point string) (*SettingsUTXORelease, *settingsUTXOReleaseIntent, *UtxoLocker, error) {
	outpoint, err := wire.NewOutPointFromString(point)
	if err != nil || outpoint == nil || outpoint.String() != point {
		return nil, nil, nil, ErrUtxoLockOwner
	}
	var locker *UtxoLocker
	switch chain {
	case "btc":
		locker = p.utxoLockerL1
	case "satsnet":
		locker = p.utxoLockerL2
	}
	if locker == nil {
		return nil, nil, nil, ErrUtxoLockOwner
	}
	p.mutex.RLock()
	w := p.wallet
	if w == nil || walletFingerprint(w) == "" || p.checkAccountRestore("wallets", AccountManagedDataGlobalScope) != nil {
		p.mutex.RUnlock()
		return nil, nil, nil, ErrUtxoLockOwner
	}
	walletID, account := w.GetId(), w.GetSubAccount()
	scope := p.localAccountScopeForWallet(w).ID()
	p.mutex.RUnlock()
	locker.mutex.Lock()
	if err := locker.reload(); err != nil {
		locker.mutex.Unlock()
		return nil, nil, nil, err
	}
	row, independent := locker.lockmap[point], locker.protectedInputActive(point)
	revision := locker.refreshTime
	var actionID string
	if chain == "satsnet" {
		row, actionID, independent, err = locker.satsNetSettingsReleaseRow(point, scope)
		if err != nil {
			locker.mutex.Unlock()
			return nil, nil, nil, err
		}
	}
	if row == nil || row.Owner != nil || row.ReservationID != "" || row.ManualWalletID != 0 ||
		row.Reason == sdkcommon.UtxoLockManual || locker.rgbSpendPins[point] != "" ||
		locker.confirmedL1InputSpent(point) || (actionID == "" && locker.isSettingsOverrideEffective(point, row)) ||
		row.RGB11CarrierReason != "" || row.ReservationPreviousReason != "" {
		locker.mutex.Unlock()
		return nil, nil, nil, ErrUtxoLockOwner
	}
	scopeMatches := row.ModuleScope != "" && row.ModuleScope == scope
	if chain == "satsnet" && actionID == "" {
		scopeMatches = locker.satsNetBaseSettingsScope(point, row) == scope
	}
	row = cloneLockedUtxo(row)
	locker.mutex.Unlock()
	rgb := chain == "btc" && rgb11CarrierLockReason(row.Reason)
	if rgb {
		if independent || row.ManualL1Scope != "" || row.ModuleActionID != "" ||
			(row.ModuleScope != "" && !scopeMatches) || len(row.RGB11AddedAssignments) != 0 {
			return nil, nil, nil, ErrUtxoLockOwner
		}
	} else if !scopeMatches {
		return nil, nil, nil, fmt.Errorf("this module lock has no verified owner for the current account: %w", ErrUtxoLockOwner)
	}
	identity, current := settingsUTXORowIdentity(row, false), settingsUTXORowIdentity(row, true)
	if identity == ([32]byte{}) || current == ([32]byte{}) {
		return nil, nil, nil, ErrUtxoLockOwner
	}
	result := &SettingsUTXORelease{Chain: chain, Outpoint: point, Reason: row.Reason,
		AccountIndex: account, RGB: rgb, DiscardRGB: rgb, IndependentGuard: independent}
	return result, &settingsUTXOReleaseIntent{view: *result, scope: scope, actionID: actionID, walletID: walletID, rowIdentity: identity,
		incarnation: current, revision: revision}, locker, nil
}

// Caller holds the Locker and has rechecked the exact prepared scope and row.
func (l *UtxoLocker) writeSettingsUTXOOverride(point, actionID string, row *LockedUtxo, override settingsUTXOOverride) error {
	batch, err := NewAtomicWriteBatch(l.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	overrides := map[string]settingsUTXOOverride{settingsUTXOReleaseKey(point, actionID): override}
	var archive satsNetAcceptedAction
	if l.network == L2_NETWORK_SATOSHI && actionID == "" && l.satsNetBaseSettingsScope(point, row) == override.Scope {
		// Preserve the release of this original accepted action even
		// after its temporary base row is normally retired. The proof
		// is inactive: it neither locks nor causes a monitor request.
		archive = satsNetAcceptedAction{point, row.ModuleActionID}
		if scope := l.satsNetAcceptedScopes[archive]; scope != "" && scope != override.Scope {
			return ErrUtxoLockOwner
		}
		identity := satsNetAcceptedLockIdentity(archive.txid, override.Scope)
		exact := override
		exact.Incarnation = settingsUTXORowIdentity(identity, true)
		if exact.Incarnation == ([32]byte{}) {
			return ErrUtxoLockOwner
		}
		exact.Prior, err = EncodeToBytes(identity)
		if err != nil {
			return err
		}
		overrides[settingsUTXOReleaseKey(point, archive.txid)] = exact
		if err := l.stageSatsNetAcceptedInputs(batch,
			map[satsNetAcceptedAction]satsNetAcceptedWrite{archive: {scope: override.Scope}}, nil); err != nil {
			return err
		}
	}
	for key, release := range overrides {
		raw, err := EncodeToBytes(release)
		if err != nil {
			return err
		}
		if err := batch.Put([]byte(l.settingsOverridePrefix()+key), raw); err != nil {
			return err
		}
	}
	revision, err := EncodeToBytes(newUTXOLockRevision())
	if err != nil {
		return err
	}
	if err := batch.Put([]byte(GeLastLockTimeKey(l.network)), revision); err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	if archive.txid != "" {
		if l.satsNetAcceptedScopes == nil {
			l.satsNetAcceptedScopes = make(map[satsNetAcceptedAction]string)
		}
		l.satsNetAcceptedScopes[archive] = override.Scope
	}
	if l.settingsOverrides == nil {
		l.settingsOverrides = make(map[string]settingsUTXOOverride)
	}
	for key, release := range overrides {
		l.settingsOverrides[key] = release
	}
	return nil
}

const btcSettingsInputPrefix = "bitcoin-settings-accepted/"

func bitcoinSettingsAcceptedInputKey(point, txid string) string {
	return btcSettingsInputPrefix + txid + "/" + point
}

// A positive Bitcoin acknowledgement may add custody to an exact already
// attributable Settings candidate. The physical RGB marker suffices for this
// add-only purpose even after restore/rewind (which doesn't add allocation IDs).
// It grants no Settings authority and never overwrites the prior lock or proof.
func (l *UtxoLocker) mayProtectBTCSettingsInput(point string, row *LockedUtxo) bool {
	if row == nil || row.Owner != nil || row.ReservationID != "" || row.ManualWalletID != 0 ||
		row.ManualL1Scope != "" || row.Reason == sdkcommon.UtxoLockManual || l.rgbSpendPins[point] != "" ||
		row.RGB11CarrierReason != "" || row.ReservationPreviousReason != "" {
		return false
	}
	return validSettingsActionScope(row.ModuleScope) || isRGB11ExactCarrierMarker(row)
}

// Only a module which already has the actual output may attach provenance.
// A public address argument, a contract script and a broadcast input without
// its prevout do not establish exclusive ownership of a wallet output.
func (p *Manager) lockLocalModuleL1Output(point, reason string, pkScript []byte) error {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	var scope string
	if owner := p.wallet; owner != nil && walletFingerprint(owner) != "" {
		own, err := AddrToPkScript(owner.GetAddress(), GetChainParam())
		if err == nil && bytes.Equal(own, pkScript) {
			scope = p.localAccountScopeForWallet(owner).ID()
		}
	}
	return p.utxoLockerL1.lockUtxos([]string{point}, reason, scope)
}

// Prepared only after the actual wallet signer verified this complete
// transaction against the input outputs it selected. Attach provenance only
// to that wallet's exact single-key prevouts, never contract/peer/script
// custody, externally submitted transactions or operation reservations.
func (p *Manager) satsNetWalletBroadcastScopes(owner sdkcommon.Wallet, tx *swire.MsgTx,
	prev stxscript.PrevOutputFetcher) map[string]string {
	if owner == nil || prev == nil || tx == nil {
		return nil
	}
	scope := p.localAccountScopeForWallet(owner)
	if scope.WalletFingerprint == "" {
		return nil
	}
	script, err := GetP2TRpkScript(owner.GetPaymentPubKey())
	if err != nil {
		return nil
	}
	points := make(map[string]string)
	for _, input := range tx.TxIn {
		if output := prev.FetchPrevOutput(input.PreviousOutPoint); output != nil &&
			bytes.Equal(output.PkScript, script) && len(input.Witness) == 1 {
			points[input.PreviousOutPoint.String()] = scope.ID()
		}
	}
	return points
}
