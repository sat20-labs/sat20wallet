package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/invoicing"
	corewallet "github.com/sat20-labs/rgb11/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

const (
	RS_RGB11_PREPARED ResvStatus = 0x7000 + iota
	RS_RGB11_DELIVERED
	RS_RGB11_ACKNOWLEDGED
	RS_RGB11_BROADCAST
)

// Only an unchanged wallet/account/build with newer local records may be
// rebuilt. Other snapshot changes remain ordinary conflicts.
var errRGB11StaleLocal = errors.New("RGB11 local candidate is stale")

// RGB11TransferReservation uses the common wallet reservation namespace and
// recovery machinery. Private request/pending payloads remain in their scoped
// stores; this record owns the lifecycle and references those payloads.
type RGB11TransferReservation struct {
	ReservationBase
	Scope         string
	Identity      string
	RequestID     string
	Invoice       string
	ReceiveMode   string
	TransportMode string
	ContractID    string
	AmountRaw     string
	CreatedAt     int64
	Expiry        int64
	LockOwner     string
	LockOutpoint  string
	State         *rgb11wallet.TransferState
}

var _ Reservation = (*RGB11TransferReservation)(nil)

func (r *RGB11TransferReservation) hideReservationPayload() bool { return true }
func (r *RGB11TransferReservation) GetType() string              { return RESV_TYPE_RGB11 }
func (r *RGB11TransferReservation) GetStructInDB() any           { return r }

func rgb11TransferResvID(scope, identity string) int64 {
	hash := sha256.Sum256([]byte("rgb11-resv:" + scope + ":" + identity))
	return int64(binary.BigEndian.Uint64(hash[:8])&((1<<53)-1)) + 1
}

func rgb11ResvStatus(state *rgb11wallet.TransferState) ResvStatus {
	if state == nil {
		return RS_INIT
	}
	switch state.Status {
	case "settled":
		return RS_CONFIRMED
	case "rejected", "cancelled", "expired":
		return RS_CLOSED
	case "pending", "broadcast", "broadcasted", rgb11StatusBroadcastAttempted:
		return RS_RGB11_BROADCAST
	case "awaiting_broadcast":
		return RS_RGB11_ACKNOWLEDGED
	case "prepared":
		if state.AckStatus == "accepted" {
			return RS_RGB11_ACKNOWLEDGED
		}
		return RS_RGB11_PREPARED
	}
	if state.AckStatus == "accepted" {
		return RS_RGB11_ACKNOWLEDGED
	}
	return RS_RGB11_DELIVERED
}

type rgb11DiffCount struct{ add, del, mod int }

func rgb11DiffClass(engine bool, key string) string {
	if engine {
		if strings.HasPrefix(key, "wallet/receive/") {
			return "receive"
		}
		return "other"
	}
	for _, kind := range []string{
		"proof-", "transfer-", "output-", "pending-", "object-",
		"validation-", "receive-reservation-", "receive-key-",
		"prepared-receive-", "contract-object-", "local-name-",
	} {
		if strings.HasPrefix(key, kind) {
			return strings.TrimSuffix(kind, "-")
		}
	}
	return "other"
}

func rgb11RecordDiff(left, right []rgb11wallet.SnapshotRecord, engine bool) string {
	old := make(map[string][]byte, len(left))
	next := make(map[string][]byte, len(right))
	for _, record := range left {
		old[record.Key] = record.Value
	}
	for _, record := range right {
		next[record.Key] = record.Value
	}
	counts := make(map[string]*rgb11DiffCount)
	count := func(key string) *rgb11DiffCount {
		kind := rgb11DiffClass(engine, key)
		if counts[kind] == nil {
			counts[kind] = &rgb11DiffCount{}
		}
		return counts[kind]
	}
	for key, value := range old {
		other, found := next[key]
		if !found {
			count(key).del++
		} else if !bytes.Equal(value, other) {
			count(key).mod++
		}
	}
	for key := range next {
		if _, found := old[key]; !found {
			count(key).add++
		}
	}
	kinds := make([]string, 0, len(counts))
	for kind := range counts {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	parts := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		c := counts[kind]
		parts = append(parts, fmt.Sprintf("%s:+%d/-%d/~%d", kind, c.add, c.del, c.mod))
	}
	if len(parts) == 0 {
		if !sameRGB11SnapshotRecords(left, right) {
			return "order_only"
		}
		return "none"
	}
	return strings.Join(parts, ",")
}

func logRGB11SnapDiff(manager uint64, scopeTag string, raw bool, left, right *RGB11WalletSnapshot) {
	Log.Warnf("RGB snapshot rejected: source=reservation_commit_compare manager=%d scope_tag=%s baseline_raw=%t wallet_same=%t account_same=%t build_same=%t engine=%s projection=%s",
		manager, scopeTag, raw, left.WalletID == right.WalletID, left.AccountIndex == right.AccountIndex,
		left.EngineBuildID == right.EngineBuildID,
		rgb11RecordDiff(left.EngineRecords, right.EngineRecords, true),
		rgb11RecordDiff(left.ProjectionRecords, right.ProjectionRecords, false))
	logRGB11LifeDiff(manager, scopeTag, left.ProjectionRecords, right.ProjectionRecords)
}

func rgb11DiffEnum(value string) string {
	switch value {
	case "", "send", "receive", "prepared", "delivered", "relayed", "pending", "settled",
		"rejected", "orphaned", "cancelled", "expired", "awaiting_broadcast", "broadcast",
		"broadcasted", "broadcast-attempted", "awaiting", "accepted", "ack-sent", "persisted":
		return value
	default:
		return "other"
	}
}

// Decode only changed lifecycle rows from the snapshots already read by CAS.
// Log enum/boolean differences, never private payloads or raw identifiers.
func logRGB11LifeDiff(manager uint64, scopeTag string, left, right []rgb11wallet.SnapshotRecord) {
	old, next := make(map[string][]byte), make(map[string][]byte)
	keys := make(map[string]bool)
	for i, records := range [][]rgb11wallet.SnapshotRecord{left, right} {
		for _, record := range records {
			if !strings.HasPrefix(record.Key, "pending-") && !strings.HasPrefix(record.Key, "transfer-") {
				continue
			}
			keys[record.Key] = true
			if i == 0 {
				old[record.Key] = record.Value
			} else {
				next[record.Key] = record.Value
			}
		}
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)
	for _, key := range ordered {
		a, before := old[key]
		b, after := next[key]
		if before && after && bytes.Equal(a, b) {
			continue
		}
		kind, change := rgb11DiffClass(false, key), "mod"
		if !before {
			change = "add"
		} else if !after {
			change = "del"
		}
		decode := func(raw []byte, present bool) (*rgb11wallet.TransferState, *rgb11wallet.PendingTransfer) {
			if !present {
				return nil, nil
			}
			records := []rgb11wallet.SnapshotRecord{{Key: key, Value: raw}}
			if kind == "pending" {
				values, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(records)
				if err == nil && len(values) == 1 {
					return &values[0].State, values[0]
				}
			} else {
				values, err := rgb11wallet.TransfersFromProjectionSnapshot(records)
				if err == nil && len(values) == 1 {
					return values[0], nil
				}
			}
			return nil, nil
		}
		oldState, oldPending := decode(a, before)
		newState, newPending := decode(b, after)
		Log.Warnf("RGB lifecycle difference: manager=%d scope_tag=%s kind=%s change=%s id_tag=%s before_present=%t after_present=%t before_decoded=%t after_decoded=%t",
			manager, scopeTag, kind, change, accountTraceScope(strings.TrimPrefix(key, kind+"-")), before, after, oldState != nil, newState != nil)
		for i, state := range []*rgb11wallet.TransferState{oldState, newState} {
			if state == nil {
				continue
			}
			Log.Warnf("RGB lifecycle state: manager=%d scope_tag=%s kind=%s side=%d id_tag=%s direction=%q status=%q ack=%q address_mode=%t acknowledged=%t",
				manager, scopeTag, kind, i, accountTraceScope(state.TransferID), rgb11DiffEnum(state.Direction),
				rgb11DiffEnum(state.Status), rgb11DiffEnum(state.AckStatus), state.AddressMode, state.DeliveryAcknowledged)
		}
		if oldState != nil && newState != nil {
			fields := make([]string, 0)
			a, b := reflect.ValueOf(*oldState), reflect.ValueOf(*newState)
			for i := 0; i < a.NumField(); i++ {
				if !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
					fields = append(fields, a.Type().Field(i).Name)
				}
			}
			Log.Warnf("RGB lifecycle fields: manager=%d scope_tag=%s kind=%s id_tag=%s changed_fields=%s",
				manager, scopeTag, kind, accountTraceScope(oldState.TransferID), strings.Join(fields, ","))
		}
		for i, pending := range []*rgb11wallet.PendingTransfer{oldPending, newPending} {
			if pending == nil {
				continue
			}
			Log.Warnf("RGB pending material: manager=%d scope_tag=%s side=%d id_tag=%s has_tx=%t has_psbt=%t has_witness=%t channel_signed=%t recipient_payload=%t local_payload=%t",
				manager, scopeTag, i, accountTraceScope(pending.State.TransferID), len(pending.SignedTx) != 0,
				len(pending.SignedPSBT) != 0, rgb11PendingHasWitness(pending), pending.ChannelSend != nil && pending.ChannelSend.Signed,
				len(pending.RecipientConsignment) != 0, len(pending.LocalConsignment) != 0)
		}
		if oldPending != nil && newPending != nil {
			a, b := *oldPending, *newPending
			payloadChanged := !bytes.Equal(a.RecipientConsignment, b.RecipientConsignment) || !bytes.Equal(a.LocalConsignment, b.LocalConsignment)
			a.RecipientConsignment, a.LocalConsignment = nil, nil
			b.RecipientConsignment, b.LocalConsignment = nil, nil
			Log.Warnf("RGB pending difference: manager=%d scope_tag=%s id_tag=%s state_equal=%t owner_equal=%t tx_equal=%t psbt_equal=%t object_refs_equal=%t payload_only=%t",
				manager, scopeTag, accountTraceScope(a.State.TransferID), reflect.DeepEqual(a.State, b.State), a.ReservationID == b.ReservationID,
				bytes.Equal(a.SignedTx, b.SignedTx), bytes.Equal(a.SignedPSBT, b.SignedPSBT),
				a.RecipientObjectHash == b.RecipientObjectHash && a.LocalObjectHash == b.LocalObjectHash,
				payloadChanged && reflect.DeepEqual(a, b))
		}
	}
}

// StageReservation is called by RGB stores with their own underlying DB batch.
// No successful lifecycle write can become visible without its common resv.
func (p *rgb11Manager) StageReservation(batch indexer.WriteBatch, scope string, value any) (func(), error) {
	return p.stageRGB11Reservation(batch, scope, value, nil)
}

func (p *rgb11Manager) stageRGB11Reservation(batch indexer.WriteBatch, scope string, value any, snapshot *rgb11SnapshotReservations) (func(), error) {
	var request *corewallet.ReceiveRequest
	var state *rgb11wallet.TransferState
	var lock *rgb11wallet.ReceiveReservation
	var owner string
	var createdAt int64
	switch v := value.(type) {
	case *corewallet.ReceiveRequest:
		request = v
	case *rgb11wallet.PendingTransfer:
		state, owner, createdAt = &v.State, v.ReservationID, v.CreatedAt
	case *rgb11wallet.TransferState:
		state = v
	case *rgb11wallet.ReceiveReservation:
		lock = v
	default:
		return nil, ErrRGB11Inconsistent
	}
	if request != nil && request.Status == corewallet.ReceivePrepared &&
		request.TransferID == "" && request.WitnessTxID == "" &&
		request.Expiry > 0 && request.Expiry <= time.Now().Unix() {
		// Keep the expired request as history, but do not recreate its spent
		// reservation when a candidate snapshot is atomically republished.
		return func() {}, nil
	}
	if state != nil && state.Direction == "receive" {
		if state.ReceiveRequestID != "" {
			var candidate *corewallet.ReceiveRequest
			if snapshot != nil {
				for _, incoming := range snapshot.requests {
					if incoming.RequestID == state.ReceiveRequestID {
						if candidate != nil {
							return nil, ErrRGB11Inconsistent
						}
						candidate = incoming
					}
				}
				if candidate == nil {
					return nil, ErrRGB11Inconsistent
				}
			} else {
				var err error
				candidate, err = p.engine.LoadReceive(state.ReceiveRequestID)
				if err != nil {
					return nil, err
				}
			}
			if state.Invoice != "" && candidate.Invoice != state.Invoice {
				return nil, ErrRGB11Inconsistent
			}
			request = candidate
		} else if state.Invoice != "" {
			return nil, ErrRGB11Inconsistent
		}
	}

	identity := ""
	// Reuse the established binding even after address-mode invoice compaction.
	// The transfer ID is proof-derived; clearing display invoice text must never
	// create another reservation for the same incoming transition.
	if state != nil && state.Direction == "receive" {
		match := func(r *RGB11TransferReservation) error {
			if r.Scope == scope && r.State != nil && r.State.Direction == "receive" && r.State.TransferID == state.TransferID {
				if identity != "" && identity != r.Identity {
					return ErrRGB11Inconsistent
				}
				identity = r.Identity
			}
			return nil
		}
		if snapshot != nil {
			for _, r := range snapshot.records {
				if err := match(r); err != nil {
					return nil, err
				}
			}
		} else if err := p.db.BatchRead([]byte(GetDBKeyPrefix()+DB_KEY_RESV+RESV_TYPE_RGB11+"-"), false, func(_, raw []byte) error {
			var r RGB11TransferReservation
			if err := DecodeFromBytes(raw, &r); err != nil {
				return err
			}
			return match(&r)
		}); err != nil {
			return nil, err
		}
	}
	if identity == "" {
		if request != nil {
			identity = "receive:" + request.RequestID
		} else if lock != nil {
			identity = "receive:" + lock.RequestID
		} else if state != nil {
			if state.Direction == "receive" && state.Invoice != "" && !state.AddressMode && snapshot == nil {
				return nil, fmt.Errorf("%w: receive transfer has no invoice request", ErrRGB11Inconsistent)
			}
			identity = state.Direction + ":" + state.TransferID
		}
	}
	if identity == "" {
		return nil, ErrRGB11Inconsistent
	}

	id := rgb11TransferResvID(scope, identity)
	if current := p.rgb11ReservationOwner().GetResv(id); current != nil && current.GetType() != RESV_TYPE_RGB11 {
		return nil, ErrRGB11Inconsistent
	}
	var resv *RGB11TransferReservation
	var existing Reservation
	var err error
	if snapshot != nil {
		if current := snapshot.records[id]; current != nil {
			existing = current
		} else {
			err = indexer.ErrKeyNotFound
		}
	} else {
		existing, err = LoadReservation(p.db, nil, RESV_TYPE_RGB11, id)
	}
	if err == nil {
		resv = existing.(*RGB11TransferReservation)
		if resv.Scope != scope || resv.Identity != identity {
			return nil, ErrRGB11Inconsistent
		}
	} else if errors.Is(err, indexer.ErrKeyNotFound) {
		var walletID int64
		var account uint32
		if n, err := fmt.Sscanf(scope, "wallet-%d-account-%d-rgb11v2", &walletID, &account); err != nil || n != 2 || scope != rgb11StorageScope(walletID, account) {
			return nil, ErrRGB11Inconsistent
		}
		resv = &RGB11TransferReservation{ReservationBase: NewReservationBase(id, state != nil && state.Direction == "send", RS_INIT, nil), Scope: scope, Identity: identity, CreatedAt: time.Now().Unix()}
		resv.WalletId = common.WalletId{Id: walletID, SubAccountId: account}
	} else {
		return nil, err
	}
	if request != nil {
		resv.RequestID, resv.Invoice, resv.ReceiveMode = request.RequestID, request.Invoice, string(request.Mode)
		resv.CreatedAt, resv.Expiry = request.CreatedAt, request.Expiry
		invoice, err := invoicing.Parse(request.Invoice)
		if err != nil {
			return nil, err
		}
		if invoice.Contract != nil {
			resv.ContractID = invoice.Contract.String()
		}
		if invoice.Assignment != nil {
			resv.AmountRaw = strconv.FormatUint(uint64(invoice.Assignment.Amount), 10)
		}
		resv.TransportMode, err = rgb11InvoiceTransportMode(invoice)
		if err != nil {
			return nil, err
		}
	}
	if createdAt > 0 {
		resv.CreatedAt = createdAt
	}
	if state != nil {
		if resv.State != nil && (resv.State.Direction != state.Direction || resv.State.TransferID != state.TransferID || (resv.State.WitnessTxID != "" && state.WitnessTxID != "" && resv.State.WitnessTxID != state.WitnessTxID)) {
			return nil, ErrRGB11InvoiceMismatch
		}
		copy := *state
		resv.State = &copy
		resv.Invoice, resv.Expiry, resv.TransportMode = state.Invoice, state.Expiry, state.TransportMode
		resv.Status = rgb11ResvStatus(state)
	}
	if lock != nil {
		resv.LockOwner, resv.LockOutpoint = lock.ReservationID, lock.OutPoint
	}
	if owner != "" {
		resv.LockOwner = owner
	}
	encoded, err := EncodeToBytes(resv)
	if err != nil {
		return nil, err
	}
	if err := batch.Put([]byte(GetResvKey(RESV_TYPE_RGB11, id)), encoded); err != nil {
		return nil, err
	}
	if snapshot != nil {
		snapshot.records[id] = resv
	}
	return func() {
		owner := p.rgb11ReservationOwner()
		owner.mutex.Lock()
		defer owner.mutex.Unlock()
		if owner.resvMap == nil {
			owner.resvMap = make(map[int64]Reservation)
		}
		owner.addResvLocked(resv)
	}, nil
}

func (p *rgb11Manager) loadRGB11Reservations() ([]*RGB11TransferReservation, error) {
	return p.readRGB11Reservations(nil)
}

// When provided, sendRows captures the exact common send preimages from the
// same read, rather than reconstructing Gob bytes from the decoded value.
func (p *rgb11Manager) readRGB11Reservations(sendRows map[int64][]byte) ([]*RGB11TransferReservation, error) {
	scope := p.rgb11ScopeKey()
	result := make([]*RGB11TransferReservation, 0)
	err := p.db.BatchRead([]byte(GetDBKeyPrefix()+DB_KEY_RESV+RESV_TYPE_RGB11+"-"), false, func(key, raw []byte) error {
		var resv RGB11TransferReservation
		if err := DecodeFromBytes(raw, &resv); err != nil {
			return err
		}
		if resv.Scope != scope {
			return nil
		}
		if string(key) != GetResvKey(RESV_TYPE_RGB11, resv.Id) || resv.Id != rgb11TransferResvID(scope, resv.Identity) || rgb11StorageScope(resv.WalletId.Id, resv.WalletId.SubAccountId) != scope {
			return ErrRGB11Inconsistent
		}
		result = append(result, &resv)
		if sendRows != nil && strings.HasPrefix(resv.Identity, "send:") {
			sendRows[resv.Id] = bytes.Clone(raw)
		}
		return nil
	})
	sort.Slice(result, func(i, j int) bool {
		if result[i].CreatedAt != result[j].CreatedAt {
			return result[i].CreatedAt > result[j].CreatedAt
		}
		return result[i].Id > result[j].Id
	})
	return result, err
}

func (p *rgb11Manager) rgb11ReservationRecoverable(r *RGB11TransferReservation) (bool, error) {
	if p == nil || r == nil || r.RequestID == "" || r.Invoice == "" || p.engine == nil || p.projectionStore == nil {
		return false, nil
	}
	request, err := p.engine.LoadReceive(r.RequestID)
	if err != nil {
		return false, err
	}
	if request.Invoice != r.Invoice {
		return false, ErrRGB11Inconsistent
	}
	if request.Mode != corewallet.ReceiveWitness || len(request.WitnessScript) == 0 {
		return true, nil
	}
	if p.wallet == nil || p.wallet.GetAddress() == "" {
		return false, ErrRGB11WalletLocked
	}
	walletScript, err := AddrToPkScript(p.wallet.GetAddress(), GetChainParam())
	if err != nil {
		return false, err
	}
	// Fixed-address witness invoices intentionally use the account key directly.
	if bytes.Equal(request.WitnessScript, walletScript) {
		return true, nil
	}
	key, err := p.projectionStore.LoadReceiveKey(request.WitnessScript)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		// Crash boundary: Engine/CreateReceive and the common reservation were
		// committed, but the independently derived signing locator was not.
		// Such an invoice must never be advertised as recoverable.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if key.RequestID != request.RequestID || key.ScopeIndex != p.wallet.GetSubAccount() ||
		key.LogicalAddress != p.wallet.GetAddress() || len(key.InternalPubKey) != 32 {
		return false, ErrRGB11Inconsistent
	}
	return true, nil
}

func (p *rgb11Manager) rgb11ReservationViews() ([]*rgb11wallet.RGB11Reservation, error) {
	// Individual KVDB reads are atomic, but their combination is not a snapshot.
	// Keep the engine and common-reservation generations together while local
	// creation, rollback and snapshot-import commits take the write side.
	release := p.beginRGB11ReservationRead()
	defer release()
	reservations, err := p.loadRGB11Reservations()
	if err != nil {
		return nil, err
	}
	return p.rgb11ReservationViewsUnlocked(reservations)
}

// The caller holds the reservation gate and supplies the same local rows
// used for lock associations. Do not scan the reservation table twice.
func (p *rgb11Manager) rgb11ReservationViewsUnlocked(reservations []*RGB11TransferReservation) ([]*rgb11wallet.RGB11Reservation, error) {
	byRequest := make(map[string]*RGB11TransferReservation, len(reservations))
	for _, reservation := range reservations {
		if reservation.RequestID == "" {
			continue
		}
		if byRequest[reservation.RequestID] != nil {
			return nil, ErrRGB11Inconsistent
		}
		byRequest[reservation.RequestID] = reservation
	}
	engineRecords, err := p.engineStore.ExportSnapshot()
	if err != nil {
		return nil, err
	}
	var usedRequestIDs map[string]bool
	for _, record := range engineRecords {
		request, err := corewallet.DecodeReceiveRequest(record.Value)
		if err != nil {
			return nil, err
		}
		if byRequest[request.RequestID] == nil {
			if request.Status == corewallet.ReceivePrepared && request.TransferID == "" &&
				request.WitnessTxID == "" && request.Expiry > 0 && request.Expiry <= time.Now().Unix() {
				// Index existing receive references once; unused expired invoices
				// remain non-actionable history after snapshot restore.
				if usedRequestIDs == nil {
					states, err := p.projectionStore.ListTransfers()
					if err != nil {
						return nil, err
					}
					usedRequestIDs = make(map[string]bool)
					for _, state := range states {
						if state.Direction == "receive" {
							usedRequestIDs[state.ReceiveRequestID] = true
						}
					}
				}
				if !usedRequestIDs[request.RequestID] {
					continue
				}
			}
			return nil, ErrRGB11Inconsistent
		}
	}
	views := make([]*rgb11wallet.RGB11Reservation, 0, len(reservations))
	for _, r := range reservations {
		// Existing transfers already supply history. The additional view contains
		// only invoices the PWA can still resume, avoiding a second history payload.
		if r.RequestID == "" || r.Invoice == "" || r.Status == RS_CLOSED ||
			(r.State == nil && r.Expiry > 0 && r.Expiry <= time.Now().Unix()) ||
			(r.State != nil && (r.State.Direction != "receive" || r.State.AddressMode || r.State.Status == "settled" || r.State.Status == "rejected")) {
			continue
		}
		recoverable, err := p.rgb11ReservationRecoverable(r)
		if err != nil {
			return nil, err
		}
		if !recoverable {
			continue
		}

		status := "created"
		if r.Status == RS_CLOSED {
			status = "expired"
		}
		direction := "receive"
		if strings.HasPrefix(r.Identity, "send:") {
			direction = "send"
		}
		if r.State != nil {
			status = r.State.Status
		}
		views = append(views, &rgb11wallet.RGB11Reservation{ID: strconv.FormatInt(r.Id, 10), RequestID: r.RequestID, Direction: direction, Status: status, Invoice: r.Invoice, Mode: r.ReceiveMode, TransportMode: r.TransportMode, ContractID: r.ContractID, AmountRaw: r.AmountRaw, CreatedAt: r.CreatedAt, Expiry: r.Expiry, Transfer: publicRGB11ReservationTransfer(r.State)})
	}
	return views, nil
}

func (p *rgb11Manager) LoadReservationState(scope, direction, transferID string) (*rgb11wallet.TransferState, error) {
	var state *rgb11wallet.TransferState
	err := p.db.BatchRead([]byte(GetDBKeyPrefix()+DB_KEY_RESV+RESV_TYPE_RGB11+"-"), false, func(_, raw []byte) error {
		var r RGB11TransferReservation
		if err := DecodeFromBytes(raw, &r); err != nil {
			return err
		}
		if r.Scope == scope && r.State != nil && r.State.Direction == direction && r.State.TransferID == transferID {
			if state != nil {
				return ErrRGB11Inconsistent
			}
			state = r.State
		}
		return nil
	})
	return state, err
}

func (p *rgb11Manager) discardUnpublishedRGB11Receive(requestID string) error {
	scope := p.rgb11ScopeKey()
	batch, err := rgb11wallet.NewReservationWriteBatch(p.db, scope, p)
	if err != nil {
		return err
	}
	defer batch.Close()
	for _, key := range []string{
		"rgb11-engine-" + scope + "-wallet/receive/" + requestID,
		"rgb11-" + scope + "-receive-reservation-" + requestID,
		GetResvKey(RESV_TYPE_RGB11, rgb11TransferResvID(scope, "receive:"+requestID)),
	} {
		if err := batch.Delete([]byte(key)); err != nil {
			return err
		}
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	p.rgb11ReservationOwner().DelResvWithId(rgb11TransferResvID(scope, "receive:"+requestID))
	return nil
}

func (p *rgb11Manager) rgb11ReceiveReservationUsed(requestID string) (bool, error) {
	request, err := p.engine.LoadReceive(requestID)
	if err != nil {
		return false, err
	}
	if request.Status != corewallet.ReceivePrepared || request.TransferID != "" || request.WitnessTxID != "" {
		return true, nil
	}
	// A crash may occur after the validated transfer/resv commit but before
	// the engine acknowledgement. Never infer unused from engine status alone.
	states, err := p.projectionStore.ListTransfers()
	if err != nil {
		return false, err
	}
	for _, state := range states {
		if state.Direction == "receive" && state.ReceiveRequestID == requestID {
			return true, nil
		}
	}
	return false, nil
}

// Snapshot state is built only from the validated incoming records. This
// prevents stale pre-restore resv state from leaking into the new generation.
type rgb11SnapshotReservations struct {
	localMutation         bool
	depositHandoff        bool
	catalogHeld           bool
	firstAnchor           bool
	notifyFirst           bool
	finishDepositMetadata func(bool) // actual Manager write-lock ownership, when staged
	manager               *rgb11Manager
	requests              []*corewallet.ReceiveRequest
	records               map[int64]*RGB11TransferReservation
}

func (s *rgb11SnapshotReservations) StageReservation(batch indexer.WriteBatch, scope string, value any) (func(), error) {
	return s.manager.stageRGB11Reservation(batch, scope, value, s)
}
func (p *rgb11Manager) importRGB11ReservationSnapshot(snapshot *RGB11WalletSnapshot) error {
	return p.importRGB11ReservationSnapshotWith(snapshot, nil, nil)
}

// importRGB11ReservationSnapshotWith replaces the local RGB11 stores, ticker
// metadata, and carrier protections in one wallet-database commit. The stage
// callback publishes derived in-memory state only after the flush succeeds.
func (p *rgb11Manager) importRGB11ReservationSnapshotWith(snapshot *RGB11WalletSnapshot,
	tickerInfos []*indexer.TickerInfo, lockReasons map[string]string) error {
	return p.importRGB11ReservationSnapshotWithPlan(snapshot, tickerInfos, lockReasons, nil)
}

func (p *rgb11Manager) importRGB11ReservationSnapshotWithPlan(snapshot *RGB11WalletSnapshot,
	tickerInfos []*indexer.TickerInfo, lockReasons map[string]string, lockPlan *rgb11LockPlan) error {
	return p.importRGB11ReservationSnapshotWithPlanAndCheck(snapshot, tickerInfos, lockReasons, lockPlan, nil)
}

func (p *rgb11Manager) importRGB11ReservationSnapshotWithPlanAndCheck(snapshot *RGB11WalletSnapshot,
	tickerInfos []*indexer.TickerInfo, lockReasons map[string]string, lockPlan *rgb11LockPlan,
	checkEvidence func() error) error {
	return p.importRGB11ReservationSnapshotWithBaseline(context.Background(), snapshot, tickerInfos, lockReasons, lockPlan, checkEvidence, nil)
}

func (p *rgb11Manager) importRGB11ReservationSnapshotWithBaseline(ctx context.Context, snapshot *RGB11WalletSnapshot,
	tickerInfos []*indexer.TickerInfo, lockReasons map[string]string, lockPlan *rgb11LockPlan,
	checkEvidence func() error, expected *RGB11WalletSnapshot) error {
	return p.importRGB11ReservationSnapshotWithMutation(ctx, snapshot, tickerInfos, lockReasons, lockPlan, checkEvidence, expected, true, nil, nil)
}

// The caller identifies the source of the snapshot. A selected remote account
// import still commits every reservation atomically, but does not create a new
// local business generation merely by installing that authenticated material.
func (p *rgb11Manager) importRGB11ReservationSnapshotWithMutation(ctx context.Context, snapshot *RGB11WalletSnapshot,
	tickerInfos []*indexer.TickerInfo, lockReasons map[string]string, lockPlan *rgb11LockPlan,
	checkEvidence func() error, expected *RGB11WalletSnapshot, localMutation bool,
	local *rgb11ResolvedRecoveryProjection, swap *rgb11ImportSwap) error {
	if p == nil || snapshot == nil || p.db == nil || p.engineStore == nil || p.projectionStore == nil {
		return ErrRGB11Inconsistent
	}
	if swap != nil && (local != nil || swap.from == nil || swap.to == nil || expected == nil ||
		swap.from.snapshot != expected || lockPlan == nil) {
		return ErrRGB11Inconsistent
	}
	if local != nil {
		if expected == nil {
			return ErrRGB11Inconsistent
		}
		frozen, err := rgb11wallet.SplitLocalProjection(expected.ProjectionRecords, local.faults...)
		if err != nil {
			return err
		}
		next := make(map[string][]byte)
		for _, r := range snapshot.EngineRecords {
			next[r.Key] = r.Value
		}
		for _, r := range expected.EngineRecords {
			if frozen.Requests[strings.TrimPrefix(r.Key, "wallet/receive/")] && !bytes.Equal(next[r.Key], r.Value) {
				return ErrRGB11Inconsistent
			}
		}
	}
	stage := &rgb11SnapshotReservations{manager: p, records: make(map[int64]*RGB11TransferReservation),
		localMutation:  localMutation && expected != nil && rgb11SnapshotChanged(expected, snapshot),
		depositHandoff: rgb11DepositHandoffFrom(ctx) != nil,
		firstAnchor:    rgb11FirstAnchorFrom(ctx) != nil}
	for _, record := range snapshot.EngineRecords {
		request, err := corewallet.DecodeReceiveRequest(record.Value)
		if err != nil {
			return err
		}
		stage.requests = append(stage.requests, request)
	}
	old, guard, err := p.readRGB11SnapshotGuard(expected, snapshot)
	if err != nil {
		return err
	}
	var retainedProjection map[string][]byte
	var retainedLocks map[string]*LockedUtxo
	if guard != nil {
		retainedProjection, retainedLocks = guard.projection, guard.locks
	}
	batch, err := rgb11wallet.NewReservationWriteBatch(p.db, p.rgb11ScopeKey(), stage)
	if err != nil {
		return err
	}
	defer batch.Close()
	for _, r := range old {
		if guard != nil && guard.common[r.Id] != nil {
			stage.records[r.Id] = r // keep the existing durable and RAM reservation
			continue
		}
		if err := batch.Delete([]byte(GetResvKey(RESV_TYPE_RGB11, r.Id))); err != nil {
			return err
		}
	}
	if err := p.engineStore.StageSnapshotImport(batch, snapshot.EngineRecords); err != nil {
		return err
	}
	if local != nil {
		err = p.projectionStore.StageLocalProjection(batch, snapshot.ProjectionRecords, expected.ProjectionRecords, local.faults, retainedProjection)
	} else {
		err = p.projectionStore.StageSnapshotImport(batch, snapshot.ProjectionRecords, retainedProjection)
	}
	if errors.Is(err, rgb11wallet.ErrLocalSnapshotChanged) {
		return errRGB11StaleLocal
	}
	if err != nil {
		return err
	}
	committer, ok := batch.(rgb11wallet.ReservationCommitBatch)
	if !ok {
		return fmt.Errorf("RGB11 wallet batch does not support atomic publication")
	}
	if (lockPlan != nil || len(lockReasons) != 0 || len(retainedLocks) != 0) && p.utxoLockerL1 == nil {
		return fmt.Errorf("RGB11 carrier locker is unavailable")
	}
	// Recheck only the evidence this candidate used, after the full local batch
	// has been staged and immediately before the atomic commit. The check stays
	// outside the reservation commit gate so a slow Bitcoin RPC cannot block
	// consistent wallet readers.
	if checkEvidence != nil {
		if err := checkEvidence(); err != nil {
			return err
		}
	}
	// Only the local compare-and-publish phase shares the engine's short
	// read/modify/write gate. All remote evidence checks above are complete.
	unlockLocal, err := p.lockRGB11ChainRefresh(ctx)
	if err != nil {
		return err
	}
	defer func() {
		unlockLocal()
		if stage.notifyFirst {
			p.accountManagementOwner().NotifyAccountChanged()
		}
	}()
	// Serialize the final local identity check with other ticker writers.
	// Evidence reads have already completed; this lock covers no RPC.
	if len(tickerInfos) != 0 {
		rgb11TickerWriteMu.Lock()
		defer rgb11TickerWriteMu.Unlock()
		if local != nil && local.issueBaseTicker != "" {
			if err := p.accountManagementOwner().checkRGB11LocalIssueTicker(local.issueBaseTicker); err != nil {
				return err
			}
		}
		seen := make(map[string]bool, len(tickerInfos))
		for _, info := range tickerInfos {
			if info == nil || validateRGB11TickerInfoName(info) != nil {
				return ErrRGB11Inconsistent
			}
			key := string(rgb11TickerBindingKey(info.AssetName))
			if seen[key] {
				return ErrRGB11Inconsistent
			}
			seen[key] = true
			if err := stageRGB11TickerInfo(p.db, batch, info); err != nil {
				return err
			}
		}
	}
	var reanchored map[string]rgbSpliceReanchor
	if err := committer.FlushWith(func(batch indexer.WriteBatch) (func(bool), error) {
		// Remote evidence was checked without a local lock. Reject an old
		// candidate if another local commit completed while it was in flight.
		// FlushWith owns the reservation gate until this batch is published.
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if expected != nil {
			if swap != nil && !swap.from.matches(p.rgb11ScopeState().ProofFaults) {
				return nil, errAccountSnapshotChanged
			}
			var actual *RGB11WalletSnapshot
			var err error
			if local != nil {
				actual, err = p.readRGB11LocalLocked(expected.WalletID)
			} else {
				actual, _, err = p.exportRGB11WalletSnapshotLocked(expected.WalletID)
			}
			if err != nil {
				return nil, err
			}
			if rgb11SnapshotChanged(expected, actual) {
				logRGB11SnapDiff(p.rgb11ReservationOwner().debugID, accountTraceScope(p.rgb11ScopeKey()), local != nil, expected, actual)
				if expected.WalletID != actual.WalletID ||
					expected.AccountIndex != actual.AccountIndex ||
					expected.EngineBuildID != actual.EngineBuildID {
					return nil, errAccountSnapshotChanged
				}
				return nil, errRGB11StaleLocal
			}
		}
		if guard != nil {
			if err := guard.check(p); err != nil {
				return nil, err
			}
		}
		if p.utxoLockerL1 != nil {
			if err := p.utxoLockerL1.checkPinnedRGB11Projection(expected, snapshot); err != nil {
				return nil, err
			}
		}
		var finishLocks func(bool)
		publication := rgb11PublishFrontierFromCtx(ctx)
		handoff := rgb11DepositHandoffFrom(ctx)
		first := rgb11FirstAnchorFrom(ctx)
		owner := p.accountManagementOwner()
		var releaseFirstCatalog func()
		keepFirstCatalog := false
		if first != nil {
			if lockPlan == nil || publication == nil || handoff != nil || swap != nil || local == nil {
				return nil, ErrRGB11Inconsistent
			}
			if !stage.catalogHeld {
				owner.mutex.RLock()
				releaseFirstCatalog = owner.mutex.RUnlock
				defer func() {
					if !keepFirstCatalog {
						releaseFirstCatalog()
					}
				}()
			}
			if !p.firstRGB11AnchorCurrent(first) {
				if !first.pending {
					return nil, ErrRGB11OperationScopeChanged
				}
				first = nil // stale first-anchor qualification cannot stop an ordinary settlement
			}
		}
		keepInventory := false
		var releaseCatalog func()
		if handoff != nil {
			if lockPlan != nil || publication != nil || local == nil ||
				p.rgb11ScopeKey() != handoff.scope || retainedLocks[handoff.outpoint] != nil {
				return nil, ErrRGB11Inconsistent
			}
			// The receive path already uses inventory -> Locker. Do not
			// reverse that order, and never hold either lock over evidence.
			owner := p.accountManagementOwner()
			if stage.finishDepositMetadata == nil {
				// When ReservationMetadata was staged, it already holds the
				// same Manager write lock. The no-mutation path still needs
				// the read side through local status publication.
				owner.mutex.RLock()
				releaseCatalog = owner.mutex.RUnlock
			}
			rgb11ChannelInventoryMu.Lock()
			defer func() {
				if !keepInventory {
					rgb11ChannelInventoryMu.Unlock()
					if releaseCatalog != nil {
						releaseCatalog()
					}
				}
			}()
			key, raw, err := p.accountManagementOwner().prepareRGB11ChannelSourceLocked(handoff.sourceMaterial)
			if err != nil {
				return nil, err
			}
			if err := batch.Put(key, raw); err != nil {
				return nil, err
			}
		}
		var recovery *rgb11RecoveryFrontier
		if ctx != nil {
			recovery, _ = ctx.Value(rgb11RecoveryFrontierKey{}).(*rgb11RecoveryFrontier)
		}
		var lockPublication *rgb11LockPublication
		if publication != nil || local != nil && len(local.directValues) != 0 {
			lockPublication = &rgb11LockPublication{}
			if first != nil {
				lockPublication.firstCarriers = local.carrierValues
			}
			if local != nil {
				lockPublication.directValues = local.directValues
			}
		}
		if lockPlan != nil {
			var err error
			plan := *lockPlan
			plan.importSwap = swap
			plan.retained = retainedLocks
			if recovery != nil && len(recovery.spliceReanchors) != 0 {
				if len(plan.spliceUnspent) != 0 {
					plan.spliceUnspent = maps.Clone(plan.spliceUnspent)
				}
				for point, exact := range recovery.spliceReanchors {
					if exact.core != nil {
						if plan.spliceUnspent == nil {
							plan.spliceUnspent = make(map[string]bool)
						}
						plan.spliceUnspent[point] = true
					}
				}
			}
			if guard != nil {
				owners := make(map[string]struct{}, len(plan.ReplacedOwners))
				for owner := range plan.ReplacedOwners {
					if !guard.owners[owner] {
						owners[owner] = struct{}{}
					}
				}
				plan.ReplacedOwners = owners
			}
			finishLocks, err = p.utxoLockerL1.stageRGB11LockPlanForPublish(batch, plan, lockPublication)
			if err != nil {
				return nil, err
			}
		} else if len(lockReasons) != 0 || len(retainedLocks) != 0 {
			var err error
			var allocations map[string][32]byte
			if local != nil {
				allocations = local.directAllocations
			}
			finishLocks, err = p.utxoLockerL1.stageRGB11LockReasonsForDeposit(batch, lockReasons, allocations, lockPublication, handoff, retainedLocks)
			if err != nil {
				return nil, err
			}
		}
		var releaseFrontier func(bool)
		var coreRepairs map[string]coreSpliceTrack
		var forkCommit *rgb11ForkCommit
		if local != nil {
			forkCommit = local.forkCommit
		}
		repairCore := swap != nil && swap.undo && owner.IsServerMode() && len(swap.from.spliceReanchors) != 0
		newCarrier := lockPublication != nil && lockPublication.newCarrier
		if first != nil && !lockPublication.firstCarriersOK {
			if !first.pending {
				if finishLocks != nil {
					finishLocks(false)
				}
				return nil, errRGB11FirstAnchorPending
			}
			first = nil
		}
		if !newCarrier && first == nil {
			publication = nil
		}
		if first != nil {
			commit := *first
			commit.newCarrier = newCarrier
			first = &commit
		}
		if handoff != nil {
			var err error
			releaseFrontier, err = handoff.stageFrontier(p, batch, true)
			if err != nil {
				finishLocks(false) // the exact receive check keeps Locker held through Flush
				return nil, err
			}
			keepInventory = true
		} else if forkCommit != nil || publication != nil || recovery != nil || repairCore {
			var err error
			if forkCommit != nil {
				releaseFrontier, err = p.stageRGB11ForkCommit(batch, forkCommit)
			} else {
				releaseFrontier, err = p.stageRGB11CommitFrontier(batch, publication, recovery, first)
			}
			if err != nil {
				if finishLocks != nil {
					finishLocks(false)
				}
				return nil, err
			}
		}
		if swap != nil {
			if err := stageRGBSpliceScopeSwap(batch, p.rgb11ScopeKey()); err != nil {
				if releaseFrontier != nil {
					releaseFrontier(false)
				}
				if finishLocks != nil {
					finishLocks(false)
				}
				return nil, err
			}
		}
		if repairCore {
			var err error
			coreRepairs, err = owner.stageCoreSpliceRepairs(batch, swap.from.spliceReanchors)
			if err != nil {
				releaseFrontier(false)
				if finishLocks != nil {
					finishLocks(false)
				}
				return nil, err
			}
		}
		if recovery != nil && len(recovery.spliceReanchors) != 0 {
			if err := p.stageSpliceReanchors(batch, recovery.spliceReanchors); err != nil {
				if releaseFrontier != nil {
					releaseFrontier(false)
				}
				if finishLocks != nil {
					finishLocks(false)
				}
				return nil, err
			}
			reanchored = recovery.spliceReanchors
		}
		keepFirstCatalog = true
		return func(committed bool) {
			if committed && len(coreRepairs) != 0 {
				owner.updateCoreSpliceTracks(coreRepairs, "")
			}
			if (forkCommit != nil || stage.firstAnchor) && finishLocks != nil {
				finishLocks(committed) // expose the exact spend in RAM before lifting the scope gate
				finishLocks = nil
			}
			if releaseFrontier != nil {
				releaseFrontier(committed)
			}
			if finishLocks != nil {
				finishLocks(committed)
			}
			if releaseFirstCatalog != nil {
				releaseFirstCatalog()
			}
			if handoff != nil {
				rgb11ChannelInventoryMu.Unlock()
				if releaseCatalog != nil {
					releaseCatalog()
				}
				stage.completeDepositMetadata(committed)
			} else if stage.firstAnchor {
				stage.completeDepositMetadata(committed)
			}
			if !committed {
				return
			}
			if len(retainedLocks) != 0 {
				p.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) {
					points := make(map[string]bool, len(state.ReservationConflicts)+len(retainedLocks))
					for point, disputed := range state.ReservationConflicts {
						points[point] = disputed
					}
					for point := range retainedLocks {
						points[point] = true
					}
					state.ReservationConflicts = points
				})
			}
			if swap != nil {
				// The reservation write gate still covers the matched generation,
				// the successful flush, lock/owner RAM and this precise fault swap.
				p.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) {
					state.ProofFaults = append([]rgb11wallet.ProofFault(nil), swap.to.faults...)
				})
			} else if local != nil && !local.preserveFaults {
				p.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) {
					state.ProofFaults = append([]rgb11wallet.ProofFault(nil), local.faults...)
				})
			}
			owner := p.rgb11ReservationOwner()
			owner.mutex.Lock()
			if owner.tickerInfoMap == nil {
				owner.tickerInfoMap = make(map[string]*indexer.TickerInfo)
			}
			for _, info := range tickerInfos {
				copy := *info
				owner.tickerInfoMap[info.AssetName.String()] = &copy
			}
			owner.mutex.Unlock()
			for _, oldReservation := range old {
				if stage.records[oldReservation.Id] == nil {
					owner.DelResvWithId(oldReservation.Id)
				}
			}
			if forkCommit == nil {
				p.invalidateL1AssetView()
			}
		}, nil
	}); err != nil {
		return err
	}
	// The combined projection and archive write succeeded. A durable End
	// may have arrived after this worker's startup scan, while the older
	// inclusion could not retire it. Notify the existing local worker after
	// commit, without RPC or DB I/O in a completion callback.
	owner := p.accountManagementOwner()
	for point := range reanchored {
		owner.noteSpliceHoldEnd(point)
	}
	if swap != nil {
		if swap.undo && !owner.IsServerMode() {
			for point, exact := range swap.from.spliceReanchors {
				owner.rgbSpliceRepairs.Store(point, &l1SpliceWitness{mined: exact.mined, wtxid: exact.witness})
			}
		} else if !swap.undo {
			swap.to.spliceReanchors = reanchored
		}
	}
	return nil
}

func (p *rgb11Manager) LoadReservationStates(scope string) (map[string]*rgb11wallet.TransferState, error) {
	result := make(map[string]*rgb11wallet.TransferState)
	err := p.db.BatchRead([]byte(GetDBKeyPrefix()+DB_KEY_RESV+RESV_TYPE_RGB11+"-"), false, func(key, raw []byte) error {
		var r RGB11TransferReservation
		if err := DecodeFromBytes(raw, &r); err != nil {
			return err
		}
		if r.Scope != scope {
			return nil
		}
		if string(key) != GetResvKey(RESV_TYPE_RGB11, r.Id) || r.Id != rgb11TransferResvID(scope, r.Identity) || rgb11StorageScope(r.WalletId.Id, r.WalletId.SubAccountId) != scope {
			return ErrRGB11Inconsistent
		}
		if r.State == nil {
			return nil
		}
		keyID := r.State.Direction + ":" + r.State.TransferID
		if result[keyID] != nil {
			return ErrRGB11Inconsistent
		}
		result[keyID] = r.State
		return nil
	})
	return result, err
}

func publicRGB11ReservationTransfer(state *rgb11wallet.TransferState) *rgb11wallet.RGB11ReservationTransfer {
	if state == nil {
		return nil
	}
	return &rgb11wallet.RGB11ReservationTransfer{
		TransferID: state.TransferID, BatchID: state.BatchID, BatchTransferIDs: append([]string(nil), state.BatchTransferIDs...),
		Status: state.Status, AckStatus: state.AckStatus, WitnessTxID: state.WitnessTxID, ConsignmentHash: state.ConsignmentHash,
		Asset: state.Asset, OutputOutPoints: append([]string(nil), state.OutputOutPoints...),
	}
}
