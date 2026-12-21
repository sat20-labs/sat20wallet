package wallet

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"

	db "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	sbtcutil "github.com/sat20-labs/satoshinet/btcutil"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// 只需要在发起方对utxo做锁定，因为remote端不需要检查，所有的utxo由发起方选好

type LockedUtxo struct {
	ManualWalletID int64  `json:"-"`
	ManualL1Scope  string `json:"-"`
	ManualLabel    string `json:"manualLabel,omitempty"`
	ModuleScope    string `json:"-"`
	ModuleLockID   int64  `json:"-"`
	ModuleActionID string `json:"-"`

	LockedTime int64  `json:"lockedTime"`
	Reason     string `json:"reason"`
	// Opaque assignment identities received while this point had another
	// spend reservation. The exact RGB checker, not another protocol, uses them.
	RGB11AddedAssignments     [][32]byte     `json:"-"`
	RGB11ProtectionIDs        [][32]byte     `json:"-"` // immutable identities for explicit Settings releases
	RGB11CarrierReason        string         `json:"-"`
	ReservationID             string         `json:"reservation_id,omitempty"`
	ReservationPreviousReason string         `json:"reservation_previous_reason,omitempty"`
	Value                     int64          `json:"value"`
	Assets                    swire.TxAssets `json:"assets"`
	Owner                     *UtxoLockOwner `json:"-"`
}

// UtxoLockOwner scopes a DApp-created lock to the exact wallet identity that
// approved it. A nil owner denotes a wallet/system lock.
type UtxoLockOwner struct {
	Origin            string `json:"origin"`
	Network           string `json:"network"`
	WalletFingerprint string `json:"wallet_fingerprint"`
	AccountIndex      uint32 `json:"account_index"`
}

type rgb11ReservationLockTarget struct {
	ReservationID  string
	PreviousReason string
}

// rgb11LockPlan is derived from a complete RGB11 snapshot. Owners listed in
// ReplacedOwners are the only existing operation reservations that this
// candidate may move or retire; all other lock owners remain protected.
type rgb11LockPlan struct {
	window           bool
	importSwap       *rgb11ImportSwap
	retained         map[string]*LockedUtxo
	FrozenInputs     map[string]string
	DamagedCarriers  map[string]bool
	ReplacedOwners   map[string]struct{}
	DesiredOwners    map[string]rgb11ReservationLockTarget
	Consumed         map[string]struct{}
	consumedBy       map[string]string
	ConfirmedMarkers map[string]int64
	UnverifiedSpends map[string]bool
	UnlockedHistory  map[string]bool
	OwnSpendCarriers map[string]bool
	LocalObservation bool
	Reasons          map[string]string
	carrierValues    map[string]int64
	firstLockValues  map[string]int64 // actual BTC outputs for newly created ordinary markers
	NewCarriers      map[string]struct{}
	NewAssignments   map[string][][32]byte
	spliceUnspent    map[string]bool
	forkCommit       *rgb11ForkCommit
}

var (
	ErrUtxoReserved         = errors.New("UTXO is already reserved")
	ErrUtxoReservationOwner = errors.New("UTXO reservation owner mismatch")
	ErrUtxoLockOwner        = errors.New("UTXO lock owner mismatch")
)

func (p UtxoLockOwner) valid() bool {
	return strings.TrimSpace(p.Origin) != "" && strings.TrimSpace(p.Network) != "" &&
		strings.TrimSpace(p.WalletFingerprint) != ""
}

func sameUtxoLockOwner(left, right *UtxoLockOwner) bool {
	return left != nil && right != nil && *left == *right
}

// 前端钱包在background和worker两个不同线程存在两个不同的stp模块，需要考虑这种情况下的数据同步
type UtxoLocker struct {
	mutex                      sync.RWMutex
	network                    string
	address                    string                 // 暂时不区分地址，降低复杂性
	leased                     assetOwners            // reservation ID -> active outpoints, maintained with lockmap
	pendingRGB                 map[string]bool        // pending RGB markers without a reservation
	lockmap                    map[string]*LockedUtxo // utxo -> lock time
	refreshTime                int64
	loaded                     bool
	loadErr                    error
	protectedInputs            map[string]int
	protectedSources           protectedInputSources
	spliceRecipients           map[string]spliceCarrier
	channelCarriers            stpChannelCarrierIndex
	protectedSpent             map[string]int64
	protectedRevision          int64
	confirmedCarrierSpends     map[string]int64
	confirmedCarrierRevision   int64
	rgbSpendPins               map[string]string // in-flight exact signing/broadcast input -> reservation ID
	settingsOverrides          map[string]settingsUTXOOverride
	settingsOverrideReadFailed bool
	satsNetAccepted            satsNetAcceptedInputs
	satsNetAcceptedScopes      map[satsNetAcceptedAction]string

	db        db.KVDB
	rpcClient IndexerRPCClient
}

// The marker is a cache revision, not a timestamp. A millisecond clock
// permits two writers or rapid changes to publish the same revision (ABA).
// An opaque positive token works across processes and WASM runtimes.
func newUTXOLockRevision() int64 {
	for {
		if revision := rand.Int64(); revision != 0 {
			return revision
		}
	}
}

func NewUtxoLocker(db db.KVDB, rpc IndexerRPCClient, network string) *UtxoLocker {
	locker := &UtxoLocker{
		lockmap:   make(map[string]*LockedUtxo),
		db:        db,
		rpcClient: rpc,
		network:   network,
	}
	return locker
}

func (p *UtxoLocker) Init() error {
	return p.Reload("")
}

func (p *UtxoLocker) Reload(address string) error {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return p.reload()
}

func (p *UtxoLocker) reload() (err error) {
	if p.db == nil {
		return nil
	}
	defer func() { p.loadErr = err }()
	lastTime, err := loadLastLockTime(p.db, p.network)
	if err != nil && !errors.Is(err, db.ErrKeyNotFound) {
		return fmt.Errorf("load UTXO lock revision: %w", err)
	}
	locksChanged := !p.loaded || p.loadErr != nil || lastTime != p.refreshTime
	if locksChanged {
		locks, err := loadAllLockedUtxoFromDB(p.db, p.network)
		if err != nil {
			return fmt.Errorf("load UTXO locks: %w", err)
		}
		spends, carrierRevision := p.confirmedCarrierSpends, p.confirmedCarrierRevision
		if p.network == L1_NETWORK_BITCOIN {
			carrierRevision, err = p.readCarrierSpendRevision()
			if err != nil {
				return fmt.Errorf("load L1 carrier spend revision: %w", err)
			}
			if !p.loaded || p.loadErr != nil || carrierRevision != p.confirmedCarrierRevision {
				spends, err = p.loadCarrierSpendHistory()
				if err != nil {
					return fmt.Errorf("load L1 carrier spend history: %w", err)
				}
			}
		}
		accepted, scopes, err := p.loadSatsNetAcceptedInputs()
		if err != nil {
			return fmt.Errorf("load SatsNet accepted actions: %w", err)
		}
		after, err := loadLastLockTime(p.db, p.network)
		if err != nil && !errors.Is(err, db.ErrKeyNotFound) {
			return fmt.Errorf("verify UTXO lock revision: %w", err)
		}
		if after != lastTime {
			return fmt.Errorf("UTXO locks changed during reload; retry")
		}
		p.lockmap, p.satsNetAccepted, p.satsNetAcceptedScopes = locks, accepted, scopes
		p.leased = make(assetOwners)
		p.pendingRGB = nil
		for point, lock := range locks {
			p.indexPendingRGB(point, lock)
			if lock != nil && lock.ReservationID != "" {
				p.leased.set(lock.ReservationID, point, true)
			}
		}
		p.confirmedCarrierSpends, p.confirmedCarrierRevision = spends, carrierRevision
	}
	if locksChanged || p.settingsOverrideReadFailed {
		overrides, readErr := p.readSettingsOverrides()
		if readErr == nil {
			p.settingsOverrides = overrides
		} else {
			// Settings metadata is optional, never a source of an original
			// lock. Fail closed only to the original rows after this fault.
			if !p.settingsOverrideReadFailed {
				Log.Warningf("read local UTXO settings releases: %v", readErr)
			}
			p.settingsOverrides = nil
		}
		p.settingsOverrideReadFailed = readErr != nil
	}
	if p.network == L1_NETWORK_BITCOIN {
		revision, err := p.readProtectedInputRevision()
		if err != nil {
			return fmt.Errorf("load managed-input revision: %w", err)
		}
		managedChanged := !p.loaded || p.loadErr != nil || revision != p.protectedRevision
		if managedChanged {
			sources, points, carriers, err := p.loadProtectedInputSources()
			if err != nil {
				return fmt.Errorf("load managed-input locks: %w", err)
			}
			spent, err := p.loadProtectedSpends()
			if err != nil {
				return fmt.Errorf("load managed-input spends: %w", err)
			}
			recipients := p.loadSpliceCarriers(sources)
			after, err := p.readProtectedInputRevision()
			if err != nil {
				return err
			}
			if after != revision {
				return fmt.Errorf("managed-input locks changed during reload; retry")
			}
			p.protectedSources, p.protectedInputs, p.protectedSpent, p.protectedRevision = sources, points, spent, revision
			p.channelCarriers = carriers
			p.spliceRecipients = recipients
		}
	}
	p.refreshTime, p.loaded = lastTime, true
	return nil
}

func bitcoinTxInputPoints(tx *wire.MsgTx) []string {
	if tx == nil {
		return nil
	}
	points := make([]string, 0, len(tx.TxIn))
	for _, in := range tx.TxIn {
		points = append(points, in.PreviousOutPoint.String())
	}
	return points
}

func satsNetTxInputPoints(tx *swire.MsgTx) []string {
	if tx == nil {
		return nil
	}
	points := make([]string, 0, len(tx.TxIn))
	for _, in := range tx.TxIn {
		points = append(points, in.PreviousOutPoint.String())
	}
	return points
}

func (p *UtxoLocker) LockUtxosWithTx(tx *wire.MsgTx) error {
	if tx == nil {
		return nil
	}
	// Without a matching backend receipt this is only the historical
	// anonymous guard for a vacant point, not an accepted-action record.
	return p.LockUtxos(bitcoinTxInputPoints(tx), sdkcommon.UtxoLockBroadcasted)
}

// Only callers with an exact accepted Bitcoin transaction can add an
// independent, spend-aware hold to an existing Settings-capable input.
func (p *UtxoLocker) recordAcceptedBitcoinBroadcast(tx *wire.MsgTx) error {
	if tx == nil {
		return nil
	}
	return p.lockUtxosWithProvenance(bitcoinTxInputPoints(tx), sdkcommon.UtxoLockBroadcasted, "", nil, tx.TxID(), true)
}

func (p *UtxoLocker) UnlockUtxosWithTx(tx *wire.MsgTx) error {
	if tx == nil {
		return nil
	}
	return p.releaseBroadcastLocks(bitcoinTxInputPoints(tx), tx.TxID())
}

func (p *UtxoLocker) LockUtxosWithTx_SatsNet(tx *swire.MsgTx) error {
	if tx == nil {
		return nil
	}
	// The package broadcast caller has already verified both the package
	// result and every expected transaction ID. No wallet scope is implied.
	return p.recordAcceptedSatsNetBroadcast(tx, nil, tx.TxID())
}

func (p *UtxoLocker) recordAcceptedSatsNetBroadcast(tx *swire.MsgTx, scopes map[string]string, acceptedID string) error {
	if tx == nil {
		return nil
	}
	id := tx.TxID()
	points := satsNetTxInputPoints(tx)
	if id == "" || acceptedID != id {
		// Preserve only the old anonymous lock on a vacant outpoint.
		// An absent or mismatched backend acknowledgement cannot change
		// an existing row, grant Settings scope, or add an exact guard.
		return p.LockUtxos(points, sdkcommon.UtxoLockBroadcasted)
	}
	return p.lockUtxosWithProvenance(points, sdkcommon.UtxoLockBroadcasted, "", scopes, id, true)
}

func (p *UtxoLocker) UnlockUtxosWithTx_SatsNet(tx *swire.MsgTx) error {
	if tx == nil {
		return nil
	}
	return p.releaseBroadcastLocks(satsNetTxInputPoints(tx), tx.TxID())
}

func (p *UtxoLocker) releaseBroadcastLocks(points []string, txid string) error {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	puts := make(map[string]*LockedUtxo)
	var deletes []string
	var remove []satsNetAcceptedAction
	var protected protectedInputSources
	for _, point := range normalizedReservationUtxos(points) {
		current := p.lockmap[point]
		if p.network == L1_NETWORK_BITCOIN {
			source := bitcoinSettingsAcceptedInputKey(point, txid)
			if _, found := p.protectedSources[source][point]; found {
				if protected == nil {
					protected = make(protectedInputSources)
				}
				protected[source] = nil // only this exact accepted action
				if current == nil || current.ModuleActionID != txid {
					continue // do not touch the prior layer
				}
			}
		}
		if p.satsNetAccepted.quarantined(point) {
			continue
		}
		if _, found := p.satsNetAccepted[point][txid]; found {
			remove = append(remove, satsNetAcceptedAction{point, txid})
			continue // action cancellation must not rewrite the original row
		}
		if current == nil || current.Reason != sdkcommon.UtxoLockBroadcasted ||
			current.Owner != nil || current.ReservationID != "" ||
			(current.ModuleActionID != "" && current.ModuleActionID != txid) {
			continue
		}
		if carrier := p.rgb11LockAfterOwnerReleaseLocked(point, current); carrier != nil {
			puts[point] = carrier
		} else {
			deletes = append(deletes, point)
		}
	}
	return p.persistLockChangesLocked(puts, deletes, nil, remove, protected)
}

func (p *UtxoLocker) LockUtxos(utxos []string, reason string) error {
	return p.lockUtxos(utxos, reason, "")
}

func (p *UtxoLocker) lockUtxos(utxos []string, reason, moduleScope string) error {
	return p.lockUtxosWithProvenance(utxos, reason, moduleScope, nil, "", false)
}

func (p *UtxoLocker) lockUtxosWithProvenance(utxos []string, reason, scope string, scopes map[string]string, actionID string, acceptedExact bool) error {
	utxos = normalizedReservationUtxos(utxos)
	if len(utxos) == 0 {
		return nil
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	puts := make(map[string]*LockedUtxo)
	guards := make(map[satsNetAcceptedAction]satsNetAcceptedWrite)
	var protected protectedInputSources
	now := time.Now().Unix()
	for _, point := range utxos {
		if rgb11CarrierLockReason(reason) && p.retiredRGB11CarrierLocked(point) {
			continue
		}
		existing := p.lockmap[point]
		if acceptedExact && p.network == L1_NETWORK_BITCOIN {
			if _, found := p.protectedSources[bitcoinSettingsAcceptedInputKey(point, actionID)][point]; found {
				continue // this exact independent claim already protects the accepted action
			}
		}
		accepted := p.satsNetAccepted[point]
		exact := acceptedExact && p.network == L2_NETWORK_SATOSHI
		moduleScope := scope
		if moduleScope == "" {
			moduleScope = scopes[point]
		}
		if exact && !validSettingsActionScope(moduleScope) {
			moduleScope = ""
		}
		action := satsNetAcceptedAction{point, actionID}
		knownScope := p.satsNetAcceptedScopes[action]
		if exact && moduleScope != "" && existing != nil && existing.ModuleScope == "" &&
			existing.ModuleActionID == actionID && knownScope == "" && !p.satsNetAccepted.quarantined(point) &&
			existing.Reason == sdkcommon.UtxoLockBroadcasted && existing.Owner == nil &&
			existing.ReservationID == "" && existing.ManualWalletID == 0 && existing.ManualL1Scope == "" &&
			existing.ReservationPreviousReason == "" && existing.RGB11CarrierReason == "" {
			// The raw-first base already guards this transaction. Only
			// attach the authentic signer's scope; don't add a second
			// hold or rewrite the base row another runtime observed.
			guards[action] = satsNetAcceptedWrite{scope: moduleScope, baseScope: true}
			continue
		}
		if len(accepted) != 0 || (exact && knownScope != "") {
			// Raw duplicates cannot write owner metadata. The verified
			// wallet signer can fill an anonymous action's missing scope,
			// while an established immutable scope never changes.
			if exact && !p.satsNetAccepted.quarantined(point) &&
				(existing == nil || existing.ModuleActionID != actionID) {
				_, alreadyActive := accepted[actionID]
				if !alreadyActive || (knownScope == "" && moduleScope != "") {
					if knownScope != "" {
						moduleScope = "" // use proven history, don't rewrite it
					}
					guards[action] = satsNetAcceptedWrite{scope: moduleScope, presence: true}
				}
			}
			continue
		}
		if existing != nil {
			if reason != sdkcommon.UtxoLockBroadcasted || actionID == "" ||
				existing.ModuleActionID == actionID || p.confirmedL1InputSpent(point) {
				continue
			}
			if p.network == L2_NETWORK_SATOSHI {
				// A matching acceptance at a Settings-capable base has
				// its own identity even if Settings hasn't yet released
				// the base (or cannot read its optional metadata).
				if exact && p.satsNetBaseSettingsScope(point, existing) != "" {
					guards[action] = satsNetAcceptedWrite{scope: moduleScope, presence: true}
				}
				continue
			}
			if acceptedExact && p.network == L1_NETWORK_BITCOIN {
				// A real accepted action on a Settings-capable input is
				// a separate hold. Never rewrite the original lock,
				// even for a previously verified release.
				if p.mayProtectBTCSettingsInput(point, existing) {
					if protected == nil {
						protected = make(protectedInputSources)
					}
					source := bitcoinSettingsAcceptedInputKey(point, actionID)
					protected[source] = map[string]struct{}{point: {}}
				}
			}
			continue
		}
		next := &LockedUtxo{Reason: reason, LockedTime: now, ModuleScope: moduleScope}
		if moduleScope != "" || exact {
			next.ModuleActionID = actionID
		}
		if moduleScope != "" {
			next.ModuleLockID = newUTXOLockRevision()
		}
		if exact && moduleScope != "" {
			// Another runtime may already have staged a raw anonymous
			// base from the same vacant snapshot. An immutable scope
			// credential is independent of which base row wins.
			guards[action] = satsNetAcceptedWrite{scope: moduleScope, baseScope: true}
		}
		puts[point] = next
	}
	return p.persistLockChangesLocked(puts, nil, guards, nil, protected)
}

func (p *UtxoLocker) LockUtxo(utxo, reason string) error {
	return p.LockUtxos([]string{utxo}, reason)
}

// LockUtxoForOwner creates a persistent DApp-owned lock. It cannot claim an
// existing wallet/system lock or a lock belonging to another DApp identity.
func (p *UtxoLocker) LockUtxoForOwner(utxo, reason string, owner UtxoLockOwner) error {
	if strings.TrimSpace(utxo) == "" || strings.TrimSpace(reason) == "" || !owner.valid() {
		return fmt.Errorf("invalid owned UTXO lock")
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	if rgb11CarrierLockReason(reason) && p.retiredRGB11CarrierLocked(utxo) {
		return fmt.Errorf("%w: RGB11 carrier %s was confirmed spent", ErrUtxoReserved, utxo)
	}
	if len(p.satsNetAccepted[utxo]) != 0 {
		return fmt.Errorf("%w: %s", ErrUtxoLockOwner, utxo)
	}
	if current := p.lockmap[utxo]; current != nil {
		if sameUtxoLockOwner(current.Owner, &owner) {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrUtxoLockOwner, utxo)
	}
	lock := &LockedUtxo{LockedTime: time.Now().Unix(), Reason: reason, Owner: &owner}
	return p.persistReservationChangesLocked(map[string]*LockedUtxo{utxo: lock}, nil)
}

// UnlockUtxoForOwner refuses ownerless legacy/system locks and locks owned by
// another DApp. The unrestricted UnlockUtxo remains the explicit local-wallet
// management path.
func (p *UtxoLocker) UnlockUtxoForOwner(utxo string, owner UtxoLockOwner) error {
	if strings.TrimSpace(utxo) == "" || !owner.valid() {
		return fmt.Errorf("invalid owned UTXO unlock")
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	current := p.lockmap[utxo]
	if current == nil {
		return nil
	}
	if !sameUtxoLockOwner(current.Owner, &owner) {
		return fmt.Errorf("%w: %s", ErrUtxoLockOwner, utxo)
	}
	if carrier := p.rgb11LockAfterOwnerReleaseLocked(utxo, current); carrier != nil {
		return p.persistReservationChangesLocked(map[string]*LockedUtxo{utxo: carrier}, nil)
	}
	return p.persistReservationChangesLocked(nil, []string{utxo})
}

func normalizedReservationUtxos(utxos []string) []string {
	unique := make(map[string]struct{}, len(utxos))
	for _, utxo := range utxos {
		utxo = strings.TrimSpace(utxo)
		if utxo != "" {
			unique[utxo] = struct{}{}
		}
	}
	result := make([]string, 0, len(unique))
	for utxo := range unique {
		result = append(result, utxo)
	}
	sort.Strings(result)
	return result
}

func cloneLockedUtxo(value *LockedUtxo) *LockedUtxo {
	if value == nil {
		return nil
	}
	clone := *value
	clone.RGB11AddedAssignments = slices.Clone(value.RGB11AddedAssignments)
	clone.RGB11ProtectionIDs = slices.Clone(value.RGB11ProtectionIDs)
	clone.Assets = append(swire.TxAssets(nil), value.Assets...)
	if value.Owner != nil {
		owner := *value.Owner
		clone.Owner = &owner
	}
	return &clone
}

// persistReservationChangesLocked commits lock records and the cross-context
// refresh marker in one database batch, then updates memory only after Flush.
// The caller must hold p.mutex for writing.
func (p *UtxoLocker) persistReservationChangesLocked(puts map[string]*LockedUtxo, deletes []string) error {
	return p.persistLockChangesLocked(puts, deletes, nil, nil)
}

func (p *UtxoLocker) persistLockChangesLocked(puts map[string]*LockedUtxo, deletes []string,
	add map[satsNetAcceptedAction]satsNetAcceptedWrite, remove []satsNetAcceptedAction, claims ...protectedInputSources) error {
	var protected protectedInputSources
	if len(claims) != 0 {
		protected = claims[0]
	}
	if len(puts) == 0 && len(deletes) == 0 && len(add) == 0 && len(remove) == 0 && len(protected) == 0 {
		return nil
	}
	if err := p.checkPinnedRGB11LockRows(puts, deletes); err != nil {
		return err
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	for utxo, lock := range puts {
		encoded, err := EncodeToBytes(lock)
		if err != nil {
			return err
		}
		if err := batch.Put([]byte(GetLockedUtxoKey(p.network, utxo)), encoded); err != nil {
			return err
		}
	}
	for _, utxo := range deletes {
		if err := batch.Delete([]byte(GetLockedUtxoKey(p.network, utxo))); err != nil {
			return err
		}
		if p.network == L2_NETWORK_SATOSHI {
			row := p.lockmap[utxo]
			if scope := p.satsNetBaseSettingsScope(utxo, row); scope != "" {
				action := satsNetAcceptedAction{utxo, row.ModuleActionID}
				if err := batch.Delete(p.satsNetBaseScopeKey(action, scope)); err != nil {
					return err
				}
			}
		}
	}
	if err := p.stageSatsNetAcceptedInputs(batch, add, remove); err != nil {
		return err
	}
	refreshTime := newUTXOLockRevision()
	encodedTime, err := EncodeToBytes(refreshTime)
	if err != nil {
		return err
	}
	if err := batch.Put([]byte(GeLastLockTimeKey(p.network)), encodedTime); err != nil {
		return err
	}
	if len(protected) != 0 {
		if err := p.persistProtectedInputsLocked(batch, protected); err != nil {
			return err
		}
	} else if err := batch.Flush(); err != nil {
		return err
	}
	for utxo, lock := range puts {
		p.publishLockedPoint(utxo, lock)
	}
	for _, utxo := range deletes {
		p.publishLockedPoint(utxo, nil)
	}
	if len(add) != 0 && p.satsNetAccepted == nil {
		p.satsNetAccepted = make(satsNetAcceptedInputs)
	}
	for action, write := range add {
		if write.scope != "" {
			if p.satsNetAcceptedScopes == nil {
				p.satsNetAcceptedScopes = make(map[satsNetAcceptedAction]string)
			}
			p.satsNetAcceptedScopes[action] = write.scope
		}
		if _, active := p.satsNetAccepted[action.point][action.txid]; active || write.presence {
			p.satsNetAccepted.add(action, p.satsNetAcceptedScopes[action])
		}
	}
	for _, action := range remove {
		p.satsNetAccepted.remove(action)
	}
	// Do not certify a whole cross-context map using our own write token:
	// another context may have changed a different row before this flush.
	// Our rows are immediately visible here; the next Reload reads the DB.
	return nil
}

// An RGB commit must know whether its *actual* Locker delta introduces any
// physical carrier. It must not discover this by reading Locker maps after a
// no-op stage, which can release the lock immediately.
type rgb11LockPublication struct {
	newCarrier      bool
	changed         bool
	firstCarriers   map[string]int64
	firstCarriersOK bool
	directValues    map[string]int64
}

func (p *UtxoLocker) recordRGB11LockPublication(publication *rgb11LockPublication, point string, before, after *LockedUtxo) {
	if publication != nil && p.confirmedCarrierSpends[point] == 0 &&
		!isRGB11ExactCarrierMarker(before) && isRGB11ExactCarrierMarker(after) {
		publication.newCarrier = true
	}
}

// stageRGB11LockReasons adds carrier-lock updates to an existing wallet DB
// batch. The caller runs this from the RGB reservation commit gate; the locker
// mutex remains held until the batch completion callback publishes memory.
func (p *UtxoLocker) stageRGB11LockReasons(batch db.WriteBatch, reasons map[string]string, allocations ...map[string][32]byte) (func(bool), error) {
	var exact map[string][32]byte
	if len(allocations) != 0 {
		exact = allocations[0]
	}
	return p.stageRGB11LockReasonsForPublish(batch, reasons, exact, nil)
}

func (p *UtxoLocker) stageRGB11LockReasonsForPublish(batch db.WriteBatch, reasons map[string]string,
	allocations map[string][32]byte, publication *rgb11LockPublication, retained ...map[string]*LockedUtxo) (func(bool), error) {
	return p.stageRGB11LockReasonsForDeposit(batch, reasons, allocations, publication, nil, retained...)
}

func (p *UtxoLocker) stageRGB11LockReasonsForDeposit(batch db.WriteBatch, reasons map[string]string,
	allocations map[string][32]byte, publication *rgb11LockPublication, handoff *rgb11DepositHandoff,
	retained ...map[string]*LockedUtxo) (func(bool), error) {
	if p == nil || batch == nil || p.db == nil {
		return nil, fmt.Errorf("stage RGB11 carrier locks")
	}
	p.mutex.Lock()
	unlockOnError := true
	defer func() {
		if unlockOnError {
			p.mutex.Unlock()
		}
	}()
	if handoff != nil {
		if len(reasons) != 1 || reasons[handoff.outpoint] != sdkcommon.UtxoLockRGB || len(allocations) != 0 {
			return nil, ErrRGB11Inconsistent
		}
		if err := handoff.checkProtectionLocked(p); err != nil {
			return nil, err
		}
	}
	var preserved map[string]*LockedUtxo
	if len(retained) != 0 {
		preserved = retained[0]
	}
	for point, want := range preserved {
		row, err := p.readRGB11LockRow(point)
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(row, want) || !reflect.DeepEqual(p.lockmap[point], want) {
			return nil, errRGB11StaleLocal
		}
	}
	puts := make(map[string]*LockedUtxo, len(reasons))
	// Read only the target lock records, propagating failures. The legacy
	// reload path replaces the whole cache from a prefix scan whose error is
	// ignored; it must not be used while preparing an atomic RGB11 commit.
	for _, utxo := range normalizedReservationUtxos(mapKeys(reasons)) {
		if preserved[utxo] != nil {
			if _, added := allocations[utxo]; added {
				return nil, ErrUtxoReservationOwner
			}
			continue
		}
		if p.retiredRGB11CarrierLocked(utxo) {
			if _, addsAllocation := allocations[utxo]; addsAllocation {
				return nil, fmt.Errorf("%w: new allocation claims confirmed-spent RGB11 carrier %s", ErrRGB11Inconsistent, utxo)
			}
			// A local reason update cannot undo Bitcoin block consumption.
			// Only the L1 rewind may remove its durable spent marker.
			continue
		}
		raw, err := p.db.Read([]byte(GetLockedUtxoKey(p.network, utxo)))
		var lock *LockedUtxo
		if err != nil {
			if errors.Is(err, db.ErrKeyNotFound) {
				if memory := p.lockmap[utxo]; memory != nil && memory.ReservationID != "" {
					return nil, fmt.Errorf("read active RGB11 carrier lock %s: %w", utxo, err)
				}
			} else {
				return nil, err
			}
		} else {
			lock = new(LockedUtxo)
			if err := DecodeFromBytes(raw, lock); err != nil {
				return nil, err
			}
			if memory := p.lockmap[utxo]; memory != nil {
				lock.Owner = memory.Owner
			}
		}
		reason := reasons[utxo]
		if reason == "" {
			return nil, fmt.Errorf("empty RGB11 carrier lock reason")
		}
		if handoff != nil && lock != nil && (lock.ReservationID != "" || lock.Owner != nil ||
			(lock.Reason != sdkcommon.UtxoLockRGB && lock.Reason != sdkcommon.UtxoLockRGBPending)) {
			// The receive claim grants no authority to rewrite an
			// independent manual, channel or reservation owner.
			return nil, ErrUtxoReservationOwner
		}
		before := lock
		lock = cloneLockedUtxo(before)
		if lock != nil && lock.ReservationID != "" {
			// Keep the new carrier protected even if a spend that was
			// prepared earlier later releases its now-stale reservation.
			changed := lock.RGB11CarrierReason != reason
			lock.RGB11CarrierReason = reason
			if allocation, ok := allocations[utxo]; ok && !slices.Contains(lock.RGB11AddedAssignments, allocation) {
				lock.RGB11AddedAssignments = append(lock.RGB11AddedAssignments, allocation)
				changed = true
			}
			if !changed {
				continue
			}
		} else {
			if lock == nil {
				lock = &LockedUtxo{LockedTime: time.Now().Unix()}
				if reason == sdkcommon.UtxoLockRGB && p.lockmap[utxo] == nil {
					// First publication only. Existing rows and all
					// receipt, Settings and spending gates stay unchanged.
					if handoff != nil {
						if source := handoff.sourceMaterial; source != nil && source.Output != nil && source.Output.Value() > 0 {
							lock.Value = source.Output.Value()
						}
					} else if _, direct := allocations[utxo]; direct && publication != nil &&
						!p.protectedInputActive(utxo) && !p.confirmedL1InputSpent(utxo) {
						lock.Value = publication.directValues[utxo]
					}
				}
			}
			lock.Reason = reason
		}
		if allocation, ok := allocations[utxo]; ok && !slices.Contains(lock.RGB11ProtectionIDs, allocation) {
			lock.RGB11ProtectionIDs = append(lock.RGB11ProtectionIDs, allocation)
		}
		if err := p.checkPinnedRGB11LockRows(map[string]*LockedUtxo{utxo: lock}, nil); err != nil {
			return nil, err
		}
		encoded, err := EncodeToBytes(lock)
		if err != nil {
			return nil, err
		}
		if err := batch.Put([]byte(GetLockedUtxoKey(p.network, utxo)), encoded); err != nil {
			return nil, err
		}
		puts[utxo] = lock
		p.recordRGB11LockPublication(publication, utxo, before, lock)
	}
	if len(puts) == 0 {
		unlockOnError = false
		if len(preserved) != 0 || handoff != nil {
			return func(bool) { p.mutex.Unlock() }, nil
		}
		p.mutex.Unlock()
		return nil, nil
	}
	// Keep this context's refreshTime behind the marker written by the shared
	// batch. The next reload will then refresh unrelated lock entries changed
	// by another context without letting a failed stage alter the live cache.
	refreshTime := newUTXOLockRevision()
	encodedTime, err := EncodeToBytes(refreshTime)
	if err != nil {
		return nil, err
	}
	if err := batch.Put([]byte(GeLastLockTimeKey(p.network)), encodedTime); err != nil {
		return nil, err
	}
	unlockOnError = false
	return func(committed bool) {
		if committed {
			for utxo, lock := range puts {
				p.publishLockedPoint(utxo, lock)
			}
		}
		p.mutex.Unlock()
	}, nil
}

// readRGB11LockRow never substitutes a cached owner for a persisted owner.
func (p *UtxoLocker) readRGB11LockRow(point string) (*LockedUtxo, error) {
	raw, err := p.db.Read([]byte(GetLockedUtxoKey(p.network, point)))
	if errors.Is(err, db.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lock LockedUtxo
	if err := DecodeFromBytes(raw, &lock); err != nil {
		return nil, err
	}
	return &lock, nil
}

// Read only the fault carriers, without reloading or modifying the live cache.
func (p *UtxoLocker) readRGB11FaultLocks(locks map[string]*LockedUtxo) error {
	if p == nil || p.db == nil {
		return ErrRGB11Inconsistent
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	for point := range locks {
		row, err := p.readRGB11LockRow(point)
		if err != nil {
			return err
		}
		if row == nil || row.Reason != sdkcommon.UtxoLockRGBPending || row.Owner != nil ||
			!reflect.DeepEqual(row, p.lockmap[point]) {
			return ErrUtxoReservationOwner
		}
		locks[point] = row
	}
	return nil
}

// stageRGB11LockPlan applies carrier reasons and the complete lifecycle of
// candidate-owned RGB11 reservations in one surrounding wallet DB batch.
// It never releases an owner absent from the old RGB11 snapshot/common
// reservation records, and it only publishes lockmap changes after Flush.
func (p *UtxoLocker) stageRGB11LockPlan(batch db.WriteBatch, plan rgb11LockPlan) (func(bool), error) {
	return p.stageRGB11LockPlanForPublish(batch, plan, nil)
}

func (p *UtxoLocker) stageRGB11LockPlanForPublish(batch db.WriteBatch, plan rgb11LockPlan,
	publication *rgb11LockPublication) (func(bool), error) {
	if p == nil || batch == nil || p.db == nil {
		return nil, fmt.Errorf("stage RGB11 lock plan")
	}
	p.mutex.Lock()
	unlockOnError := true
	defer func() {
		if unlockOnError {
			p.mutex.Unlock()
		}
	}()

	// The Core observation is an exact current (unspent) proof. Read
	// these two durable exclusion keys while holding Locker, even if
	// the requested marker reason will not change. The same mutex must
	// survive through the projection/archive's Flush.
	for point := range plan.spliceUnspent {
		if p.confirmedL1InputSpent(point) {
			return nil, ErrRGB11AssetPreservation
		}
		for _, prefix := range []string{p.rgb11CarrierSpendPrefix(), p.protectedSpentPrefix()} {
			if _, err := p.db.Read([]byte(prefix + point)); err == nil {
				return nil, ErrRGB11AssetPreservation
			} else if !errors.Is(err, db.ErrKeyNotFound) {
				return nil, err
			}
		}
	}
	var spent map[string]int64
	stageSpend := func(outpoint string, height int64) error {
		if p.rgbSpendPins[outpoint] != "" {
			return rgb11SpendInFlight(outpoint)
		}
		if height == 0 {
			if err := batch.Delete([]byte(p.rgb11CarrierSpendPrefix() + outpoint)); err != nil {
				return err
			}
		} else if err := p.stageRGB11CarrierSpend(batch, outpoint, height); err != nil {
			return err
		}
		if spent == nil {
			spent = make(map[string]int64)
		}
		spent[outpoint] = height
		return nil
	}
	// Stage both directions through the same atomic persistence/RAM callback.
	stage := func(puts map[string]*LockedUtxo, deletes []string) (func(bool), error) {
		if publication != nil {
			publication.changed = len(puts)+len(deletes)+len(spent) != 0
		}
		finish, err := p.stageRGB11LockRows(batch, puts, deletes, len(spent) != 0)
		if finish == nil {
			if err == nil && len(plan.spliceUnspent) != 0 {
				unlockOnError = false
				return func(bool) { p.mutex.Unlock() }, nil
			}
			return nil, err
		}
		unlockOnError = false // finish releases the locker on either flush outcome
		return func(committed bool) {
			if committed && len(spent) != 0 {
				if p.confirmedCarrierSpends == nil {
					p.confirmedCarrierSpends = make(map[string]int64)
				}
				for point, height := range spent {
					if height == 0 {
						delete(p.confirmedCarrierSpends, point)
					} else {
						p.confirmedCarrierSpends[point] = height
					}
				}
			}
			finish(committed)
		}, err
	}
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_LOCKEDUTXO + p.network + "-")
	current := make(map[string]*LockedUtxo)
	var carrierValueOwners map[string]bool
	readRow := func(key, raw []byte) error {
		if !strings.HasPrefix(string(key), string(prefix)) {
			return fmt.Errorf("invalid UTXO lock key")
		}
		outpoint := strings.TrimPrefix(string(key), string(prefix))
		if outpoint == "" || GetLockedUtxoKey(p.network, outpoint) != string(key) {
			return fmt.Errorf("invalid UTXO lock outpoint")
		}
		lock := new(LockedUtxo)
		if err := DecodeFromBytes(raw, lock); err != nil {
			return err
		}
		// Keep a durable owner out of value updates even when the existing
		// publication code takes an owner from its in-memory row below.
		if plan.carrierValues[outpoint] > 0 && lock.Owner != nil {
			if carrierValueOwners == nil {
				carrierValueOwners = make(map[string]bool)
			}
			carrierValueOwners[outpoint] = true
		}
		if plan.importSwap == nil {
			if memory := p.lockmap[outpoint]; memory != nil {
				lock.Owner = memory.Owner
			}
		}
		current[outpoint] = lock
		return nil
	}
	var err error
	if plan.window {
		err = p.readRGBLockRows(plan, readRow)
	} else {
		err = p.db.BatchRead(prefix, false, readRow)
	}
	if err != nil {
		return nil, err
	}
	for point, want := range plan.retained {
		if !reflect.DeepEqual(current[point], want) || !reflect.DeepEqual(p.lockmap[point], want) {
			return nil, errRGB11StaleLocal
		}
	}
	for point := range plan.DamagedCarriers {
		if p.confirmedCarrierSpends[point] == 0 && !isRGB11ExactCarrierMarker(current[point]) {
			return nil, fmt.Errorf("%w: damaged RGB11 output %s lost its durable carrier lock", ErrRGB11Inconsistent, point)
		}
		if _, spending := plan.ConfirmedMarkers[point]; spending {
			return nil, ErrRGB11Inconsistent
		}
	}
	if fork := plan.forkCommit; fork != nil {
		sends := make(map[string]bool)
		for point, owner := range fork.sendOwners {
			lock := current[point]
			_, retiring := plan.ReplacedOwners[owner]
			if lock == nil || lock.Owner != nil || lock.ReservationID != owner || lock.Reason != sdkcommon.UtxoLockRGBPending ||
				!retiring ||
				plan.retained[point] != nil || plan.DamagedCarriers[point] || plan.FrozenInputs[point] != "" ||
				plan.UnverifiedSpends[point] || plan.DesiredOwners[point].ReservationID != "" || plan.Reasons[point] != "" {
				return nil, ErrUtxoReservationOwner
			}
			sends[owner] = true
		}
		for point, row := range current {
			if sends[row.ReservationID] && fork.sendOwners[point] != row.ReservationID &&
				fork.sendChanges[point] != row.ReservationID {
				return nil, ErrUtxoReservationOwner
			}
		}
		for point, height := range plan.ConfirmedMarkers {
			if height <= 0 || plan.retained[point] != nil || plan.UnverifiedSpends[point] || plan.FrozenInputs[point] != "" ||
				plan.DesiredOwners[point].ReservationID != "" || plan.Reasons[point] != "" {
				return nil, errRGB11StaleLocal
			}
			// The old confirmed marker may outlive its active RGB lock.
			// Move only the exact VIN verified on the replacement branch.
			if p.confirmedCarrierSpends[point] != height {
				if err := stageSpend(point, height); err != nil {
					return nil, err
				}
			}
		}
	}

	// A cached RGB owner with no backing DB record is a broken lock invariant;
	// do not silently publish a candidate that would make its input selectable.
	if !plan.window {
		for outpoint, memory := range p.lockmap {
			if memory == nil || memory.ReservationID == "" {
				continue
			}
			if _, replaced := plan.ReplacedOwners[memory.ReservationID]; !replaced && plan.consumedBy[outpoint] != memory.ReservationID {
				if _, desired := plan.DesiredOwners[outpoint]; !desired {
					continue
				}
			}
			if current[outpoint] == nil {
				return nil, fmt.Errorf("read active RGB11 lock %s: %w", outpoint, db.ErrKeyNotFound)
			}
		}

	}
	for point := range plan.NewCarriers {
		if p.retiredRGB11CarrierLocked(point) {
			return nil, fmt.Errorf("%w: new RGB11 carrier %s was confirmed spent", ErrUtxoReserved, point)
		}
		if current[point] != nil || p.lockmap[point] != nil {
			return nil, fmt.Errorf("%w: new RGB11 carrier %s", ErrUtxoReserved, point)
		}
	}
	allowedOwners := make(map[string]struct{}, len(plan.ReplacedOwners)+len(plan.DesiredOwners))
	for owner := range plan.ReplacedOwners {
		if owner != "" {
			allowedOwners[owner] = struct{}{}
		}
	}
	for _, target := range plan.DesiredOwners {
		if target.ReservationID == "" {
			return nil, fmt.Errorf("RGB11 lock plan has an empty reservation owner")
		}
		allowedOwners[target.ReservationID] = struct{}{}
	}

	touched := make(map[string]struct{})
	if swap := plan.importSwap; swap != nil {
		// Before any staging, compare the original DB row (including
		// Owner) AND the separate RAM row while their write gate is held.
		for point, want := range swap.from.locks {
			if !reflect.DeepEqual(current[point], want) || !reflect.DeepEqual(p.lockmap[point], want) {
				return nil, errAccountSnapshotChanged
			}
		}
	}
	for outpoint := range plan.DesiredOwners {
		touched[outpoint] = struct{}{}
	}
	for outpoint := range plan.ConfirmedMarkers {
		touched[outpoint] = struct{}{}
	}
	for outpoint := range plan.Consumed {
		touched[outpoint] = struct{}{}
	}
	for outpoint := range plan.Reasons {
		touched[outpoint] = struct{}{}
	}
	for outpoint, lock := range current {
		if lock != nil {
			if _, replaced := plan.ReplacedOwners[lock.ReservationID]; replaced && lock.ReservationID != "" {
				touched[outpoint] = struct{}{}
			}
		}
	}

	puts := make(map[string]*LockedUtxo)
	deleted := make(map[string]bool)
	fillCarrierValue := func(point string, lock *LockedUtxo) {
		if !carrierValueOwners[point] && (plan.importSwap == nil || !plan.importSwap.undo) {
			p.fillRGB11CarrierValue(point, lock, plan.carrierValues[point])
		}
	}
	setPut := func(point string, lock *LockedUtxo) {
		for _, assignment := range plan.NewAssignments[point] {
			if !slices.Contains(lock.RGB11ProtectionIDs, assignment) {
				lock.RGB11ProtectionIDs = append(lock.RGB11ProtectionIDs, assignment)
			}
		}
		puts[point] = lock
		delete(deleted, point)
	}
	setDelete := func(point string) {
		deleted[point] = true
		delete(puts, point)
	}
	heldOwners := make(map[string]bool)
	for point := range plan.UnverifiedSpends {
		if plan.retained[point] != nil {
			continue
		}
		row := current[point]
		if !isRGB11ExactCarrierMarker(row) && !plan.UnlockedHistory[point] && p.confirmedCarrierSpends[point] == 0 {
			if !plan.OwnSpendCarriers[point] {
				return nil, fmt.Errorf("%w: RGB carrier %s needs a trusted Bitcoin spend observation", ErrRGB11Inconsistent, point)
			}
			// A cold device may never have scanned this old containing block.
			// Protect the exact authenticated historical carrier from a stale
			// indexer, but do not create an owner, balance or confirmed spend.
			if row == nil {
				setPut(point, &LockedUtxo{Reason: sdkcommon.UtxoLockRGBPending, LockedTime: time.Now().Unix()})
			} else {
				// Preserve an unrelated local lease, including its owner and
				// reason; removal of that lease must not expose this outpoint.
				next := *row
				next.RGB11CarrierReason = sdkcommon.UtxoLockRGBPending
				setPut(point, &next)
			}
		}
		if row != nil && isRGB11CarrierLock(row) && row.ReservationID != "" {
			heldOwners[row.ReservationID] = true // keep this exact witness's existing lease
		}
	}

	for outpoint := range touched {
		if row := plan.retained[outpoint]; row != nil {
			if target, exists := plan.DesiredOwners[outpoint]; exists && target.ReservationID != row.ReservationID {
				return nil, ErrUtxoReservationOwner
			}
			if height := plan.ConfirmedMarkers[outpoint]; plan.LocalObservation && height > 0 && p.confirmedCarrierSpends[outpoint] == 0 {
				if err := stageSpend(outpoint, height); err != nil {
					return nil, err
				}
			}
			continue
		}
		if plan.DamagedCarriers[outpoint] || plan.UnverifiedSpends[outpoint] ||
			(current[outpoint] != nil && heldOwners[current[outpoint].ReservationID]) {
			continue
		}
		// Only a verified replay can replace a confirmed-spend marker
		// with the original RGB protection or its pending signed owner.
		_, active := plan.DesiredOwners[outpoint]
		if fork := plan.forkCommit; fork != nil && fork.replayInputs[outpoint] != "" && p.retiredRGB11CarrierLocked(outpoint) &&
			(active || plan.Reasons[outpoint] == sdkcommon.UtxoLockRGB) && plan.ConfirmedMarkers[outpoint] == 0 {
			if p.protectedSpent[outpoint] != 0 || current[outpoint] != nil {
				return nil, errRGB11StaleLocal
			}
			if err := stageSpend(outpoint, 0); err != nil {
				return nil, err
			}
		} else if p.retiredRGB11CarrierLocked(outpoint) {
			if swap := plan.importSwap; swap != nil {
				if swap.undo {
					continue // a wallet snapshot rollback is not a Bitcoin reorg
				}
				if active || plan.Reasons[outpoint] != "" {
					return nil, fmt.Errorf("%w: restored RGB state claims a confirmed-spent Bitcoin carrier %s", ErrRGB11Inconsistent, outpoint)
				}
			}
			if active {
				return nil, fmt.Errorf("%w: reservation claims confirmed-spent RGB11 carrier %s", ErrUtxoReserved, outpoint)
			}
			if _, consuming := plan.Consumed[outpoint]; !consuming && plan.ConfirmedMarkers[outpoint] == 0 &&
				plan.Reasons[outpoint] != "" {
				// A stale height/mempool report may still produce a pending
				// reason for history. Do not create/upgrade an active lock,
				// nor replace an unrelated lock, until L1 actually rewinds.
				continue
			}
		}
		if plan.importSwap != nil && (!reflect.DeepEqual(current[outpoint], p.lockmap[outpoint]) ||
			(current[outpoint] != nil && current[outpoint].Owner != nil)) {
			return nil, errAccountSnapshotChanged
		}
		lock := cloneLockedUtxo(current[outpoint])
		if owner := plan.FrozenInputs[outpoint]; owner != "" {
			if lock == nil || lock.Reason != sdkcommon.UtxoLockRGBPending || lock.ReservationID != owner {
				return nil, fmt.Errorf("%w: frozen RGB11 input %s", ErrUtxoReservationOwner, outpoint)
			}
			continue
		}
		target, hasOwner := plan.DesiredOwners[outpoint]
		if hasOwner {
			if lock != nil && lock.ReservationID != "" && lock.ReservationID != target.ReservationID {
				if _, replaceable := plan.ReplacedOwners[lock.ReservationID]; !replaceable {
					return nil, fmt.Errorf("%w: %s", ErrUtxoReservationOwner, outpoint)
				}
			}
			if lock != nil && lock.ReservationID == "" && lock.Reason != sdkcommon.UtxoLockRGBPending &&
				(target.PreviousReason == "" || lock.Reason != target.PreviousReason) {
				return nil, fmt.Errorf("%w: %s", ErrUtxoReserved, outpoint)
			}
			if lock == nil {
				lock = &LockedUtxo{LockedTime: time.Now().Unix()}
			}
			lock.Reason = sdkcommon.UtxoLockRGBPending
			lock.ReservationID = target.ReservationID
			lock.ReservationPreviousReason = target.PreviousReason
			setPut(outpoint, lock)
			continue
		}

		if _, consumed := plan.Consumed[outpoint]; consumed {
			if height := plan.ConfirmedMarkers[outpoint]; plan.forkCommit == nil && height > 0 && p.confirmedCarrierSpends[outpoint] == 0 {
				if err := stageSpend(outpoint, height); err != nil {
					return nil, err
				}
			}
			if lock != nil {
				if lock.ReservationID != "" {
					if _, replaceable := allowedOwners[lock.ReservationID]; !replaceable && plan.consumedBy[outpoint] != lock.ReservationID {
						return nil, fmt.Errorf("%w: %s", ErrUtxoReservationOwner, outpoint)
					}
				} else if lock.Reason != sdkcommon.UtxoLockRGB && lock.Reason != sdkcommon.UtxoLockRGBPending {
					return nil, fmt.Errorf("%w: %s", ErrUtxoReserved, outpoint)
				}
				setDelete(outpoint)
			}
			continue
		}

		if height := plan.ConfirmedMarkers[outpoint]; height > 0 {
			// Confirmed events may retire an unreserved carrier marker only.
			// Operation-owned locks still belong to the RGB journal above.
			if lock != nil && isRGB11CarrierLock(lock) {
				if plan.forkCommit == nil {
					if err := stageSpend(outpoint, height); err != nil {
						return nil, err
					}
				}
				if lock.Owner == nil && lock.ReservationID == "" &&
					(lock.Reason == sdkcommon.UtxoLockRGB || lock.Reason == sdkcommon.UtxoLockRGBPending) {
					setDelete(outpoint)
				} else if lock.RGB11CarrierReason != "" {
					lock.RGB11CarrierReason = ""
					setPut(outpoint, lock)
				}
			}
			continue
		}

		if lock != nil && lock.ReservationID != "" {
			if _, replaceable := plan.ReplacedOwners[lock.ReservationID]; !replaceable {
				// A non-RGB reservation owns the whole lock, including its reason.
				// If this is also a candidate RGB carrier, the wallet cannot publish
				// it as available while leaving an unrelated owner in place. Fail the
				// candidate closed; do not silently keep the lock and claim readiness.
				if reason := plan.Reasons[outpoint]; reason != "" {
					if !plan.LocalObservation {
						return nil, fmt.Errorf("%w: RGB11 carrier %s", ErrUtxoReservationOwner, outpoint)
					}
					lock.RGB11CarrierReason = reason
					setPut(outpoint, lock)
				}
				continue
			}
			if reason := plan.Reasons[outpoint]; reason != "" {
				rgbPending := lock.Reason == sdkcommon.UtxoLockRGBPending &&
					(lock.ReservationPreviousReason == "" || rgb11CarrierLockReason(lock.ReservationPreviousReason))
				lock.Reason = reason
				lock.ReservationID = ""
				lock.ReservationPreviousReason = ""
				if rgbPending {
					fillCarrierValue(outpoint, lock)
				}
				setPut(outpoint, lock)
			} else if lock.ReservationPreviousReason != "" {
				if rgb11CarrierLockReason(lock.ReservationPreviousReason) && p.retiredRGB11CarrierLocked(outpoint) {
					setDelete(outpoint)
					continue
				}
				lock.Reason = lock.ReservationPreviousReason
				lock.ReservationID = ""
				lock.ReservationPreviousReason = ""
				if lock.RGB11CarrierReason != "" && p.retiredRGB11CarrierLocked(outpoint) {
					lock.RGB11CarrierReason = ""
				}
				setPut(outpoint, lock)
			} else {
				setDelete(outpoint)
			}
			continue
		}

		if reason := plan.Reasons[outpoint]; reason != "" {
			if lock != nil && lock.ReservationID == "" &&
				lock.Reason != sdkcommon.UtxoLockRGB && lock.Reason != sdkcommon.UtxoLockRGBPending {
				// Preserve manual/system locks. Replacing their reason with the RGB
				// carrier marker would make them claimable by TryReserve and could
				// turn an explicitly protected carrier into a spend input.
				if !plan.LocalObservation {
					return nil, fmt.Errorf("%w: RGB11 carrier %s", ErrUtxoReserved, outpoint)
				}
				lock.RGB11CarrierReason = reason
				setPut(outpoint, lock)
				continue
			}
			if lock == nil {
				lock = &LockedUtxo{LockedTime: time.Now().Unix()}
				if face := plan.firstLockValues[outpoint]; face > 0 && reason == sdkcommon.UtxoLockRGB && p.lockmap[outpoint] == nil {
					// Splice uses its original exact custody and spend
					// gates above; issuance gets no new protection.
					if plan.spliceUnspent[outpoint] || !p.protectedInputActive(outpoint) && !p.confirmedL1InputSpent(outpoint) {
						lock.Value = face
					}
				}
			}
			lock.Reason = reason
			fillCarrierValue(outpoint, lock)
			setPut(outpoint, lock)
		}
	}

	if swap := plan.importSwap; swap != nil {
		if swap.undo {
			// Preserve the ordinary rollback's pending protection for old
			// proof carriers. A formerly available, now known spent P must
			// not become available from its old cached settled status.
			for point, previous := range swap.to.locks {
				if plan.retained[point] != nil {
					continue
				}
				if _, watched := swap.from.locks[point]; !watched {
					return nil, errAccountSnapshotChanged
				}
				if p.retiredRGB11CarrierLocked(point) {
					continue // never resurrect an active owner from an old snapshot
				}
				if plan.Reasons[point] == sdkcommon.UtxoLockRGBPending &&
					(previous == nil || previous.Reason == sdkcommon.UtxoLockRGB) {
					continue
				}
				// New Q/fee locks may not exist anywhere in that old plan.
				// Restore the matched preimage, including exact pending owners.
				if previous == nil {
					setDelete(point)
				} else {
					setPut(point, previous)
				}
			}
		} else {
			// Keep only the actual delta and the unchanged fault preconditions.
			if swap.from.locks == nil {
				swap.from.locks = make(map[string]*LockedUtxo)
			}
			swap.to.locks = make(map[string]*LockedUtxo)
			for point, lock := range swap.from.locks {
				swap.to.locks[point] = lock
			}
			for point, next := range puts {
				if !reflect.DeepEqual(current[point], next) {
					swap.from.locks[point], swap.to.locks[point] = current[point], next
				}
			}
			for point := range deleted {
				swap.from.locks[point], swap.to.locks[point] = current[point], nil
			}
		}
		for point, next := range puts {
			if reflect.DeepEqual(current[point], next) {
				delete(puts, point)
			}
		}
	}
	deletes := make([]string, 0, len(deleted))
	for point := range deleted {
		if current[point] != nil {
			deletes = append(deletes, point)
		}
	}
	if swap := plan.importSwap; swap != nil && (len(touched) != 0 || len(swap.from.locks) != 0) &&
		len(puts) == 0 && len(deletes) == 0 && len(spent) == 0 {
		// A selected import still depends on the matched owners when no row
		// needs writing. Keep that comparison valid through the local flush.
		unlockOnError = false
		return func(bool) { p.mutex.Unlock() }, nil
	}
	if len(plan.retained) != 0 && len(puts) == 0 && len(deletes) == 0 && len(spent) == 0 {
		unlockOnError = false
		return func(bool) { p.mutex.Unlock() }, nil
	}
	if publication != nil && len(publication.firstCarriers) != 0 {
		publication.firstCarriersOK = true
		for point := range publication.firstCarriers {
			next := puts[point]
			if next == nil || deleted[point] || next.Owner != nil ||
				next.Reason != sdkcommon.UtxoLockRGB || next.ReservationID != "" || p.protectedInputActive(point) {
				publication.firstCarriersOK = false
				break
			}
		}
	}
	for point, next := range puts {
		p.recordRGB11LockPublication(publication, point, current[point], next)
		if plan.window && reflect.DeepEqual(current[point], next) {
			delete(puts, point)
		}
	}
	if plan.window && len(touched) > 0 && len(puts)+len(deletes)+len(spent) == 0 {
		unlockOnError = false
		return func(bool) { p.mutex.Unlock() }, nil
	}
	return stage(puts, deletes)
}

// This fills only a value slot on an ordinary, otherwise unchanged Bitcoin
// RGB marker. The caller holds Locker and already checked the plan's exclusions.
func (p *UtxoLocker) fillRGB11CarrierValue(point string, lock *LockedUtxo, value int64) {
	if value <= 0 || p.network != L1_NETWORK_BITCOIN || lock.Value != 0 || lock.Reason != sdkcommon.UtxoLockRGB ||
		lock.Owner != nil || lock.ReservationID != "" || lock.ReservationPreviousReason != "" || lock.RGB11CarrierReason != "" ||
		lock.ManualWalletID != 0 || lock.ManualL1Scope != "" || lock.ManualLabel != "" ||
		lock.ModuleScope != "" || lock.ModuleLockID != 0 || lock.ModuleActionID != "" ||
		p.rgbSpendPins[point] != "" || p.confirmedL1InputSpent(point) || p.protectedInputActive(point) {
		return
	}
	// Settings hashes the whole durable row, including Value. A possibly
	// stale RAM snapshot must not invalidate an existing release incarnation.
	if _, err := p.db.Read([]byte(p.settingsOverridePrefix() + point)); errors.Is(err, db.ErrKeyNotFound) {
		lock.Value = value
	}
}

// The caller owns the locker; only a non-nil callback takes over its release.
func (p *UtxoLocker) stageRGB11LockRows(batch db.WriteBatch, puts map[string]*LockedUtxo,
	deletes []string, carrierSpendChanged ...bool) (func(bool), error) {
	changedHistory := len(carrierSpendChanged) != 0 && carrierSpendChanged[0]
	if len(puts) == 0 && len(deletes) == 0 && !changedHistory {
		return nil, nil
	}
	if err := p.checkPinnedRGB11LockRows(puts, deletes); err != nil {
		return nil, err
	}
	for outpoint, lock := range puts {
		encoded, err := EncodeToBytes(lock)
		if err != nil {
			return nil, err
		}
		if err := batch.Put([]byte(GetLockedUtxoKey(p.network, outpoint)), encoded); err != nil {
			return nil, err
		}
	}
	for _, outpoint := range deletes {
		if err := batch.Delete([]byte(GetLockedUtxoKey(p.network, outpoint))); err != nil {
			return nil, err
		}
	}
	refreshTime := newUTXOLockRevision()
	encodedTime, err := EncodeToBytes(refreshTime)
	if err != nil {
		return nil, err
	}
	if err := batch.Put([]byte(GeLastLockTimeKey(p.network)), encodedTime); err != nil {
		return nil, err
	}
	if changedHistory {
		if err := batch.Put(p.carrierSpendRevisionKey(), encodedTime); err != nil {
			return nil, err
		}
	}
	return func(committed bool) {
		if committed {
			for outpoint, lock := range puts {
				p.publishLockedPoint(outpoint, lock)
			}
			for _, outpoint := range deletes {
				p.publishLockedPoint(outpoint, nil)
			}
		}
		p.mutex.Unlock()
	}, nil
}

func mapKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

// TryReserve atomically reserves every requested UTXO for one operation. It is
// all-or-nothing and may claim an existing ownerless lock only when its reason
// is listed as claimable. A durable input claim is separate and is never
// overridden by a claimable lock reason.
func (p *UtxoLocker) TryReserve(utxos []string, reason, reservationID string, claimableReasons ...string) error {
	return p.tryReserveWithInputClaims(utxos, reason, reservationID, nil, claimableReasons...)
}

// inputClaimAvailability is an advisory selection check after reload. The
// reservation rechecks the same ownership facts after its own refresh.
func (p *UtxoLocker) inputClaimAvailability(utxo, source string) (protected bool, available bool, err error) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.loadErr != nil {
		return false, false, p.loadErr
	}
	if p.confirmedL1InputSpent(utxo) {
		return true, false, nil
	}
	active := p.protectedInputActive(utxo)
	return active, !active || p.hasExclusiveActiveInputClaim(utxo, source), nil
}

// Caller holds the locker mutex.
func (p *UtxoLocker) hasExclusiveActiveInputClaim(utxo, source string) bool {
	_, owns := p.protectedSources[source][utxo]
	return owns && p.protectedInputActive(utxo) && p.protectedInputs[utxo] == 1
}

// authorizedSources binds an exact outpoint to the one durable source already
// authorized by the business adapter. A second source still blocks the spend.
// The caller never transfers or releases durable claims by reserving an input.
func (p *UtxoLocker) tryReserveWithInputClaims(utxos []string, reason, reservationID string,
	authorizedSources map[string]string, claimableReasons ...string) error {
	return p.tryReserveChecked(utxos, reason, reservationID, authorizedSources, nil, claimableReasons...)
}

// check, when provided by a protocol adapter, verifies only local facts with
// the freshly loaded Locker held, immediately before any reservation write.
func (p *UtxoLocker) tryReserveChecked(utxos []string, reason, reservationID string, authorizedSources map[string]string,
	check func() error, claimableReasons ...string) error {
	if p == nil || strings.TrimSpace(reason) == "" || strings.TrimSpace(reservationID) == "" {
		return fmt.Errorf("invalid UTXO reservation")
	}
	utxos = normalizedReservationUtxos(utxos)
	if len(utxos) == 0 {
		return fmt.Errorf("UTXO reservation is empty")
	}
	claimable := make(map[string]struct{}, len(claimableReasons))
	for _, value := range claimableReasons {
		claimable[value] = struct{}{}
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	puts := make(map[string]*LockedUtxo, len(utxos))
	for _, utxo := range utxos {
		if p.satsNetAcceptedActive(utxo, "") {
			return fmt.Errorf("%w: %s has an independently accepted SatsNet action", ErrUtxoReserved, utxo)
		}
		if p.confirmedL1InputSpent(utxo) {
			return fmt.Errorf("%w: %s has a recorded L1 spend", ErrUtxoReserved, utxo)
		}
		source, authorized := authorizedSources[utxo]
		if (authorized || p.protectedInputActive(utxo)) && !p.hasExclusiveActiveInputClaim(utxo, source) {
			return fmt.Errorf("%w: %s has no matching exclusive input claim", ErrUtxoReserved, utxo)
		}
		current := p.lockmap[utxo]
		if current != nil {
			switch {
			case current.Owner != nil || current.Reason == sdkcommon.UtxoLockManual || current.ManualWalletID != 0:
				return fmt.Errorf("%w: %s", ErrUtxoReserved, utxo)
			case current.ReservationID == reservationID:
				if current.Reason != reason {
					updated := cloneLockedUtxo(current)
					updated.Reason = reason
					puts[utxo] = updated
				}
				continue
			case current.ReservationID != "":
				return fmt.Errorf("%w: %s", ErrUtxoReserved, utxo)
			default:
				if _, ok := claimable[current.Reason]; !ok {
					return fmt.Errorf("%w: %s", ErrUtxoReserved, utxo)
				}
			}
		}
		updated := &LockedUtxo{LockedTime: time.Now().Unix(), Reason: reason, ReservationID: reservationID}
		if current != nil {
			updated = cloneLockedUtxo(current)
			updated.ReservationPreviousReason = current.Reason
			updated.Reason = reason
			updated.ReservationID = reservationID
		}
		puts[utxo] = updated
	}
	return p.persistReservationChangesLocked(puts, nil)
}

// EnsureReservation restores or adopts an active persisted reservation after a
// restart. previousReasons describes the lock that must be restored if the
// operation is later cancelled; it must be supplied by the operation journal
// or RGB proof index rather than inferred from a transient pending reason.
func (p *UtxoLocker) EnsureReservation(utxos []string, reason, reservationID string,
	previousReasons map[string]string) error {
	if p == nil || strings.TrimSpace(reason) == "" || strings.TrimSpace(reservationID) == "" {
		return fmt.Errorf("invalid UTXO reservation")
	}
	utxos = normalizedReservationUtxos(utxos)
	if len(utxos) == 0 {
		return nil
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	puts := make(map[string]*LockedUtxo, len(utxos))
	for _, utxo := range utxos {
		if p.satsNetAcceptedActive(utxo, "") {
			return fmt.Errorf("%w: %s has an independently accepted SatsNet action", ErrUtxoReserved, utxo)
		}
		current := p.lockmap[utxo]
		if (rgb11CarrierLockReason(reason) || isRGB11CarrierLock(current)) && p.retiredRGB11CarrierLocked(utxo) {
			return fmt.Errorf("%w: RGB11 carrier %s was confirmed spent", ErrUtxoReserved, utxo)
		}
		previous := previousReasons[utxo]
		if current != nil && current.ReservationID != "" && current.ReservationID != reservationID {
			return fmt.Errorf("%w: %s", ErrUtxoReserved, utxo)
		}
		if current != nil && current.ReservationID == "" && current.Reason != reason &&
			(previous == "" || current.Reason != previous) {
			return fmt.Errorf("%w: %s", ErrUtxoReserved, utxo)
		}
		updated := cloneLockedUtxo(current)
		if updated == nil {
			updated = &LockedUtxo{LockedTime: time.Now().Unix()}
		}
		updated.Reason = reason
		updated.ReservationID = reservationID
		updated.ReservationPreviousReason = previous
		puts[utxo] = updated
	}
	return p.persistReservationChangesLocked(puts, nil)
}

// FinalizeReservation turns operation-owned outputs into ordinary persistent
// locks after they become independently spendable. It is idempotent for an
// already-finalized lock but rejects another live owner.
func (p *UtxoLocker) FinalizeReservation(utxos []string, reservationID, reason string) error {
	if p == nil || strings.TrimSpace(reservationID) == "" || strings.TrimSpace(reason) == "" {
		return fmt.Errorf("invalid UTXO reservation finalization")
	}
	utxos = normalizedReservationUtxos(utxos)
	if len(utxos) == 0 {
		return nil
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	puts := make(map[string]*LockedUtxo, len(utxos))
	for _, utxo := range utxos {
		current := p.lockmap[utxo]
		if (rgb11CarrierLockReason(reason) || isRGB11CarrierLock(current)) && p.retiredRGB11CarrierLocked(utxo) {
			continue
		}
		if current != nil && current.ReservationID != "" && current.ReservationID != reservationID {
			return fmt.Errorf("%w: %s", ErrUtxoReservationOwner, utxo)
		}
		updated := cloneLockedUtxo(current)
		if updated == nil {
			updated = &LockedUtxo{LockedTime: time.Now().Unix()}
		}
		updated.Reason = reason
		updated.ReservationID = ""
		updated.ReservationPreviousReason = ""
		puts[utxo] = updated
	}
	return p.persistReservationChangesLocked(puts, nil)
}

// ConsumeReservation removes inputs that were spent by the reservation. It is
// idempotent for missing locks and rejects the whole batch before writing when
// any existing lock belongs to another owner.
func (p *UtxoLocker) ConsumeReservation(utxos []string, reservationID string) error {
	if p == nil || strings.TrimSpace(reservationID) == "" {
		return fmt.Errorf("invalid UTXO reservation owner")
	}
	utxos = normalizedReservationUtxos(utxos)
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	deletes := make([]string, 0, len(utxos))
	for _, utxo := range utxos {
		current := p.lockmap[utxo]
		if current == nil {
			continue
		}
		if current.ReservationID != reservationID {
			return fmt.Errorf("%w: %s", ErrUtxoReservationOwner, utxo)
		}
		deletes = append(deletes, utxo)
	}
	if len(deletes) == 0 {
		return nil
	}
	return p.persistReservationChangesLocked(nil, deletes)
}

// ReleaseReservation releases only locks owned by reservationID. Claimed RGB
// locks are restored to their previous reason instead of being deleted.
func (p *UtxoLocker) ReleaseReservation(utxos []string, reservationID string) error {
	if p == nil || strings.TrimSpace(reservationID) == "" {
		return fmt.Errorf("invalid UTXO reservation owner")
	}
	utxos = normalizedReservationUtxos(utxos)
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	puts := make(map[string]*LockedUtxo)
	deletes := make([]string, 0, len(utxos))
	for _, utxo := range utxos {
		current := p.lockmap[utxo]
		if current == nil {
			continue
		}
		if current.ReservationID != reservationID {
			return fmt.Errorf("%w: %s", ErrUtxoReservationOwner, utxo)
		}
		if current.ReservationPreviousReason == "" {
			if carrier := p.rgb11LockAfterOwnerReleaseLocked(utxo, current); carrier != nil {
				puts[utxo] = carrier
				continue
			}
			deletes = append(deletes, utxo)
			continue
		}
		if rgb11CarrierLockReason(current.ReservationPreviousReason) && p.retiredRGB11CarrierLocked(utxo) {
			deletes = append(deletes, utxo)
			continue
		}
		restored := cloneLockedUtxo(current)
		restored.Reason = current.ReservationPreviousReason
		restored.ReservationID = ""
		restored.ReservationPreviousReason = ""
		if restored.RGB11CarrierReason != "" && p.retiredRGB11CarrierLocked(utxo) {
			restored.RGB11CarrierReason = ""
		}
		puts[utxo] = restored
	}
	if len(puts) == 0 && len(deletes) == 0 {
		return nil
	}
	return p.persistReservationChangesLocked(puts, deletes)
}

func (p *UtxoLocker) FillAsset(utxo string, lock *LockedUtxo) error {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.network == L1_NETWORK_BITCOIN && isRGB11CarrierLock(lock) {
		if err := p.reload(); err != nil {
			return err
		}
		if p.retiredRGB11CarrierLocked(utxo) {
			return nil
		}
	}
	return p.fillAsset(utxo, lock)
}

func (p *UtxoLocker) fillAsset(utxo string, lock *LockedUtxo) error {
	txOutput, err := p.rpcClient.GetTxOutput(utxo)
	if err != nil {
		Log.Errorf("fillAsset->GetTxOutput %s failed, %v", utxo, err)
		return err
	}
	lock.Value = txOutput.Value()
	lock.Assets = txOutput.Assets
	err = saveLockedUtxo(p.db, p.network, utxo, lock)
	if err != nil {
		Log.Errorf("fillAsset->saveLockedUtxo %s failed, %v", utxo, err)
		return err
	}
	return nil
}

func (p *UtxoLocker) UnlockUtxo(utxo string) error {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	if len(p.satsNetAccepted[utxo]) != 0 {
		return ErrUtxoReserved // an outpoint-only unlock cannot cancel an accepted action
	}
	row := p.lockmap[utxo]
	if row == nil {
		return nil
	}
	if carrier := p.rgb11LockAfterOwnerReleaseLocked(utxo, row); carrier != nil {
		return p.persistReservationChangesLocked(map[string]*LockedUtxo{utxo: carrier}, nil)
	}
	return p.persistReservationChangesLocked(nil, []string{utxo})
}

// 调用之前，先reload确保数据最新
func (p *UtxoLocker) IsLocked(utxo string) bool {
	if p == nil {
		return true
	}
	_, unavailable := p.l1InputState(utxo)
	return unavailable
}

func (p *UtxoLocker) l1InputState(utxo string) (spent, unavailable bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.confirmedL1InputSpent(utxo), p.inputLocked(utxo)
}

// Caller holds the locker mutex.
func (p *UtxoLocker) inputLocked(utxo string) bool {
	row, locked := p.lockmap[utxo]
	locked = locked && !p.isSettingsOverrideEffective(utxo, row)
	return p.loadErr != nil || locked || p.satsNetAcceptedActive(utxo, "") || p.protectedInputActive(utxo) || p.confirmedL1InputSpent(utxo)
}

func (p *UtxoLocker) GetLockedUtxoList() map[string]*LockedUtxo {
	result, _ := p.lockedUtxoSnapshot(false)
	return result
}

// Copy only the requested carriers and all leases belonging to the given
// owner. Writes still reload the lock revision and check the exact rows
// under the commit gate. Never expose a mutable lock beyond this section.
func (p *UtxoLocker) rgbLockRows(points []string, owner string) (map[string]*LockedUtxo, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return nil, err
	}
	result := make(map[string]*LockedUtxo)
	add := func(point string) {
		if row := p.lockmap[point]; row != nil {
			result[point] = cloneLockedUtxo(row)
		} else if _, ok := p.satsNetAccepted[point]; ok {
			result[point] = &LockedUtxo{Reason: sdkcommon.UtxoLockBroadcasted}
		}
	}
	for _, point := range points {
		add(point)
	}
	if owner != "" {
		for point := range p.leased[owner] {
			add(point)
		}
	}
	return result, nil
}

func (p *UtxoLocker) lockedUtxoSnapshot(checked bool) (map[string]*LockedUtxo, error) {
	return p.lockedUtxoView(checked, false)
}

func (p *UtxoLocker) lockedUtxoView(checked, effective bool) (map[string]*LockedUtxo, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	if err := p.reload(); err != nil && checked {
		return nil, err
	}
	result := make(map[string]*LockedUtxo)
	for k, v := range p.lockmap {
		if effective && p.isSettingsOverrideEffective(k, v) {
			continue
		}
		result[k] = cloneLockedUtxo(v)
	}

	// Presentation only: an accepted action never inherits a module owner
	// or Settings scope if its original base row has independently closed.
	for point := range p.satsNetAccepted {
		if result[point] == nil && (!effective || p.satsNetAcceptedActive(point, "")) {
			result[point] = &LockedUtxo{Reason: sdkcommon.UtxoLockBroadcasted}
		}
	}
	return result, nil
}

// func (p *UtxoLocker) GetLockedAssetAmount(asset *swire.AssetName) *Decimal {
// 	p.mutex.RLock()
// 	defer p.mutex.RUnlock()

// 	p.reload()

// 	var assetAmt *Decimal
// 	var totalValue int64
// 	for k, v := range p.lockmap {

// 		if v.Value == 0 && len(v.Assets) == 0 {
// 			err := p.fillAsset(k, v)
// 			if err != nil {
// 				continue
// 			}
// 		}

// 		totalValue += v.Value
// 		if len(v.Assets) > 0 {
// 			info, err := v.Assets.Find(asset)
// 			if err == nil {
// 				if assetAmt == nil {
// 					assetAmt = &info.Amount
// 				} else {
// 					assetAmt = assetAmt.Add(&info.Amount)
// 				}
// 			}
// 		}
// 	}

// 	if indexer.IsPlainAsset(asset) {
// 		return indexer.NewDefaultDecimal(totalValue)
// 	}

// 	return assetAmt
// }

// GetLockedUtxoListV2 returns all presently locked inputs, including active
// durable claims. A failed refresh cannot safely be used as an empty snapshot.
func (p *UtxoLocker) GetLockedUtxoListV2() (map[string]bool, error) {
	if p == nil {
		return nil, fmt.Errorf("UTXO locker unavailable")
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return nil, err
	}
	result := make(map[string]bool, len(p.lockmap)+len(p.protectedInputs))
	for point := range p.lockmap {
		result[point] = true
	}
	for point := range p.protectedInputs {
		if p.protectedInputActive(point) {
			result[point] = true
		}
	}
	return result, nil
}

// The locker is the authoritative local index for inputs excluded from
// ordinary selection and for a known carrier's required proof protocol.
// Caller holds the locker mutex. Only recognized active custody claims
// indicate an asset carrier; generic channel claims can also reserve fees.
func (p *UtxoLocker) inputRequiresProtocolProof(point string) (bool, error) {
	if p == nil {
		return false, nil
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return false, err
	}
	return p.confirmedL1InputSpent(point) || p.requiredInputProofProtocol(point) != "", nil
}

func (p *UtxoLocker) requiredInputProofProtocol(point string) string {
	if protocol := p.lockmap[point].requiredProofProtocol(); protocol != "" {
		return protocol
	}
	if !p.protectedInputActive(point) {
		return ""
	}
	if protocol := p.activeChannelCarrierProtocol(point); protocol != "" {
		return protocol
	}
	if protocol := p.acceptedCarrierProofProtocol(point); protocol != "" {
		return protocol
	}
	return p.contractCarrierProofProtocol(point)
}

func (p *UtxoLocker) acceptedCarrierProofProtocol(point string) string {
	if !p.protectedInputActive(point) {
		return ""
	}
	return p.recordedAcceptedCarrierProtocol(point)
}

func (p *UtxoLocker) recordedAcceptedCarrierProtocol(point string) string {
	for _, adapter := range stpAssetProtocols.ordered {
		if _, enrollable := adapter.(stpExternalChannelFundingAdapter); !enrollable {
			continue
		}
		protocol := adapter.Protocol()
		if _, ok := p.protectedSources[stpAcceptedFundingClaim(protocol, point)][point]; ok {
			return protocol
		}
	}
	return ""
}

func (p *UtxoLocker) contractCarrierProofProtocol(point string) string {
	if !p.protectedInputActive(point) {
		return ""
	}
	return p.recordedContractCarrierProtocol(point)
}

func (p *UtxoLocker) recordedContractCarrierProtocol(point string) string {
	_, deposit := p.protectedSources[string(rgb11DepositKey("receive", point))][point]
	_, pool := p.protectedSources[string(rgb11LaunchPoolKey("source", point))][point]
	if deposit || pool {
		return "rgb11"
	}
	return ""
}

func (lock *LockedUtxo) requiredProofProtocol() string {
	if isRGB11CarrierLock(lock) {
		return "rgb11"
	}
	return ""
}

func isRGB11CarrierLock(lock *LockedUtxo) bool {
	if lock == nil {
		return false
	}
	if lock.RGB11CarrierReason != "" {
		return true
	}
	switch lock.Reason {
	case sdkcommon.UtxoLockRGB, sdkcommon.UtxoLockRGBPending, sdkcommon.UtxoLockRGBWithdrawal:
		return true
	}
	return lock.ReservationPreviousReason == sdkcommon.UtxoLockRGB ||
		lock.ReservationPreviousReason == sdkcommon.UtxoLockRGBPending
}

// A pending RGB lease with no carrier overlay or previous carrier reason
// can be an ordinary fee input. It is not independent custody evidence.
func rgb11CarrierLockReason(reason string) bool {
	return reason == sdkcommon.UtxoLockRGB || reason == sdkcommon.UtxoLockRGBPending
}

func isRGB11ExactCarrierMarker(lock *LockedUtxo) bool {
	if lock == nil {
		return false
	}
	return rgb11CarrierLockReason(lock.RGB11CarrierReason) || rgb11CarrierLockReason(lock.ReservationPreviousReason) ||
		lock.Reason == sdkcommon.UtxoLockRGB || (lock.Reason == sdkcommon.UtxoLockRGBPending && lock.ReservationID == "")
}

// A generic asset inspection dispatches RGB only for a locally known
// carrier. A failed lock reload must not silently classify it as white sats.
func (p *UtxoLocker) mayHaveRGB11Carrier(point string) (bool, error) {
	if p == nil {
		return false, nil
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.knownRGB11Carrier(point), p.loadErr
}

// Caller holds the Locker read lock. An ordinary fee lease alone is not asset evidence.
func (p *UtxoLocker) knownRGB11Carrier(point string) bool {
	_, splice := p.protectedSources[string(rgb11SpliceRecipientKey(point))][point]
	return isRGB11ExactCarrierMarker(p.lockmap[point]) ||
		p.activeChannelCarrierProtocol(point) == rgb11wallet.Protocol ||
		p.acceptedCarrierProofProtocol(point) == rgb11wallet.Protocol ||
		p.contractCarrierProofProtocol(point) == rgb11wallet.Protocol ||
		(splice && p.protectedInputActive(point))
}

func (p *UtxoLocker) l1MonitorWork() (rgbCarriers, managedInputs, settingsHistory bool, err error) {
	if p == nil {
		return false, false, false, nil
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return false, false, false, err
	}
	for source, inputs := range p.protectedSources {
		if !strings.HasPrefix(source, btcSettingsInputPrefix) {
			managedInputs = true // original scopes retain their exact work rules
			continue
		}
		for point := range inputs {
			if p.protectedSpent[point] != 0 {
				settingsHistory = true
			} else {
				managedInputs = true
			}
		}
	}
	for _, lock := range p.lockmap {
		if isRGB11ExactCarrierMarker(lock) {
			return true, managedInputs, settingsHistory, nil
		}
	}
	return false, managedInputs, settingsHistory, nil
}

// checkBitcoinBlock filters the input set before any RGB scope is consulted.
func (p *UtxoLocker) checkBitcoinBlock(transactions []*btcutil.Tx, height ...int64) (map[string]string, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return nil, err
	}
	var deleted []string
	var rgb map[string]string
	var confirmed map[string]int64
	for _, tx := range transactions {
		for _, input := range tx.MsgTx().TxIn {
			point := input.PreviousOutPoint.String()
			if len(height) != 0 && height[0] > 0 && p.protectedInputActive(point) {
				if confirmed == nil {
					confirmed = make(map[string]int64)
				}
				confirmed[point] = height[0]
			}
			lock := p.lockmap[point]
			if lock == nil {
				continue
			}
			if isRGB11ExactCarrierMarker(lock) {
				if rgb == nil {
					rgb = make(map[string]string)
				}
				rgb[point] = tx.Hash().String()
			} else if !isRGB11CarrierLock(lock) {
				// Keep operation-owned fee leases on their original lifecycle.
				// Their reason alone is not an RGB allocation on this outpoint.
				deleted = append(deleted, point)
			}
		}
	}
	if len(deleted) != 0 {
		if err := p.persistReservationChangesLocked(nil, deleted); err != nil {
			return nil, err
		}
	}
	if err := p.persistProtectedSpendsLocked(confirmed); err != nil {
		return nil, err
	}
	return rgb, nil
}

func (p *UtxoLocker) CheckBlock(transactions []*btcutil.Tx) {
	if _, err := p.checkBitcoinBlock(transactions); err != nil {
		Log.Warningf("clean L1 block UTXO locks: %v", err)
	}
}

func (p *UtxoLocker) CheckBlock_SatsNet(transactions []*sbtcutil.Tx) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	if err := p.reload(); err != nil {
		Log.Warningf("clean SatsNet UTXO locks: %v", err)
		return
	}
	var deleted []string
	var remove []satsNetAcceptedAction
	for _, tx := range transactions {
		for _, point := range satsNetTxInputPoints(tx.MsgTx()) {
			if p.satsNetAccepted.quarantined(point) {
				continue
			}
			if p.lockmap[point] != nil {
				deleted = append(deleted, point)
			}
			for id := range p.satsNetAccepted[point] {
				remove = append(remove, satsNetAcceptedAction{point, id})
			}
		}
	}
	if err := p.persistLockChangesLocked(nil, deleted, nil, remove); err != nil {
		Log.Warningf("clean SatsNet UTXO locks: %v", err)
	}
}

func (p *UtxoLocker) CheckExisting() {
	saved, accepted, err := p.existingLockSnapshot()
	if err != nil {
		Log.Warningf("read existing UTXO locks: %v", err)
		return
	}
	points := make([]string, 0, len(saved)+len(accepted))
	for point, lock := range saved {
		if !isRGB11CarrierLock(lock) {
			points = append(points, point)
		}
	}
	for point := range accepted {
		if saved[point] == nil || isRGB11CarrierLock(saved[point]) {
			points = append(points, point)
		}
	}
	if len(points) == 0 {
		return
	}
	existing, err := p.rpcClient.GetExistingUtxos(points)
	if err != nil {
		Log.Warningf("GetExistingUtxos failed: %v", err)
		return
	}
	present := make(map[string]bool, len(existing))
	for _, point := range existing {
		present[point] = true
	}
	confirmed := p.confirmedSatsNetAcceptedInputs(saved, accepted, present)
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		Log.Warningf("read existing UTXO locks: %v", err)
		return
	}
	var deleted []string
	var remove []satsNetAcceptedAction
	for _, point := range points {
		if present[point] || p.satsNetAccepted.quarantined(point) {
			continue
		}
		if confirmed[point] {
			// Don't delete a sibling action inserted by another runtime
			// after this observation. Its exact independent key survives.
			for id := range accepted[point] {
				remove = append(remove, satsNetAcceptedAction{point, id})
			}
		} else if len(accepted[point]) != 0 || len(p.satsNetAccepted[point]) != 0 {
			continue
		}
		if saved[point] != nil && !isRGB11CarrierLock(saved[point]) &&
			reflect.DeepEqual(saved[point], p.lockmap[point]) {
			deleted = append(deleted, point)
		}
	}
	if err := p.persistLockChangesLocked(nil, deleted, nil, remove); err != nil {
		Log.Warningf("clean absent UTXO locks: %v", err)
	}
}

func (p *UtxoLocker) unlockManualL1Utxo(point string) error {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	lock := p.lockmap[point]
	if lock == nil {
		return nil
	}
	if lock.Reason != sdkcommon.UtxoLockManual || lock.ReservationID != "" || lock.Owner != nil {
		return ErrUtxoLockOwner
	}
	if carrier := p.rgb11LockAfterOwnerReleaseLocked(point, lock); carrier != nil {
		return p.persistReservationChangesLocked(map[string]*LockedUtxo{point: carrier}, nil)
	}
	return p.persistReservationChangesLocked(nil, []string{point})
}

func (p *UtxoLocker) rgb11LockAfterOwnerReleaseLocked(point string, lock *LockedUtxo) *LockedUtxo {
	if lock.RGB11CarrierReason == "" || p.retiredRGB11CarrierLocked(point) {
		return nil
	}
	return &LockedUtxo{Reason: lock.RGB11CarrierReason, LockedTime: lock.LockedTime, Value: lock.Value,
		Assets: lock.Assets.Clone(), RGB11AddedAssignments: slices.Clone(lock.RGB11AddedAssignments),
		RGB11ProtectionIDs: slices.Clone(lock.RGB11ProtectionIDs)}
}

func (p *UtxoLocker) CheckUtxos(utxos []string) string {
	if len(utxos) == 0 {
		return ""
	}
	if p == nil {
		return "unknown (UTXO locker unavailable)"
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	_ = p.reload() // inputLocked rejects all inputs if refresh failed.
	for _, utxo := range utxos {
		point := strings.TrimSpace(utxo)
		if point == "" {
			return "(empty outpoint)"
		}
		if p.inputLocked(point) {
			return point
		}
	}
	return ""
}

// The cold check repairs only missing derived carrier markers. Never
// overwrite a manual, contract or reservation owner.
func (p *UtxoLocker) restoreRGB11CarrierMarkers(view *l1AssetView) error {
	if p == nil || view == nil || len(view.index.Outputs()) == 0 {
		return nil
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if err := p.reload(); err != nil {
		return err
	}
	puts := make(map[string]*LockedUtxo)
	for point, output := range view.index.Outputs() {
		if p.retiredRGB11CarrierLocked(point) {
			continue // a cached view may predate the block monitor's retirement
		}
		reason := sdkcommon.UtxoLockRGBPending
		if view.index.IsAvailable(point) && view.faults[point] == nil {
			reason = sdkcommon.UtxoLockRGB
		}
		if existing := p.lockmap[point]; existing != nil {
			if !isRGB11CarrierLock(existing) {
				row := cloneLockedUtxo(existing)
				row.RGB11CarrierReason = reason
				row.Value, row.Assets = output.Value(), output.Assets.Clone()
				puts[point] = row
			}
			continue
		}
		puts[point] = &LockedUtxo{Reason: reason, LockedTime: time.Now().Unix(), Value: output.Value(), Assets: output.Assets.Clone()}
	}
	if len(puts) == 0 {
		return nil
	}
	return p.persistReservationChangesLocked(puts, nil)
}

// Under the Locker mutex, use the existing lock revision to locate every
// lease belonging to a replaced owner (including plain fee inputs). Re-read
// each affected durable row so RAM never substitutes for ownership evidence.
func (p *UtxoLocker) readRGBLockRows(plan rgb11LockPlan, read func([]byte, []byte) error) error {
	if err := p.reload(); err != nil {
		return err
	}
	points := make(map[string]bool)
	for k := range plan.Reasons {
		points[k] = true
	}
	for k := range plan.Consumed {
		points[k] = true
	}
	for k := range plan.ConfirmedMarkers {
		points[k] = true
	}
	for k := range plan.DesiredOwners {
		points[k] = true
	}
	for k := range plan.FrozenInputs {
		points[k] = true
	}
	for k := range plan.UnverifiedSpends {
		points[k] = true
	}
	for k := range plan.retained {
		points[k] = true
	}
	for k := range plan.DamagedCarriers {
		points[k] = true
	}
	for k := range plan.NewCarriers {
		points[k] = true
	}
	for owner := range plan.ReplacedOwners {
		for point := range p.leased[owner] {
			points[point] = true
		}
	}
	for point := range points {
		key := []byte(GetLockedUtxoKey(p.network, point))
		raw, err := p.db.Read(key)
		if errors.Is(err, db.ErrKeyNotFound) {
			if lock := p.lockmap[point]; lock != nil && lock.ReservationID != "" {
				return fmt.Errorf("read active RGB11 lock %s: %w", point, err)
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := read(key, raw); err != nil {
			return err
		}
	}
	rev, err := loadLastLockTime(p.db, p.network)
	if err != nil && !errors.Is(err, db.ErrKeyNotFound) {
		return err
	}
	if rev != p.refreshTime {
		return errRGB11StaleLocal
	}
	return nil
}

func (p *UtxoLocker) indexPendingRGB(point string, lock *LockedUtxo) {
	if lock == nil || lock.Reason != sdkcommon.UtxoLockRGBPending || lock.ReservationID != "" {
		delete(p.pendingRGB, point)
		return
	}
	if p.pendingRGB == nil {
		p.pendingRGB = make(map[string]bool)
	}
	p.pendingRGB[point] = true
}

// Called with the Locker mutex, after the durable batch succeeds.
func (p *UtxoLocker) publishLockedPoint(point string, next *LockedUtxo) {
	p.indexPendingRGB(point, next)
	if old := p.lockmap[point]; old != nil && old.ReservationID != "" {
		p.leased.set(old.ReservationID, point, false)
	}
	if next == nil {
		delete(p.lockmap, point)
		return
	}
	if next.ReservationID != "" {
		if p.leased == nil {
			p.leased = make(assetOwners)
		}
		p.leased.set(next.ReservationID, point, true)
	}
	p.lockmap[point] = cloneLockedUtxo(next)
}
