package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consensus"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/seals"
	corewallet "github.com/sat20-labs/rgb11/wallet"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgb11ResolvedRecoveryProjection struct {
	observedTx            map[string]*rgb11wallet.BitcoinTxStatus
	beforeView, afterView *rgb11wallet.LocalProjection
	reservationGuard      *rgb11SnapshotReservationGuard // local publication only
	work                  *rgb11LocalWork
	issueBaseTicker       string // optional final check under the ticker-write lock
	pinSpliceBranch       bool   // forced Core receipt disposition must stay on the consumed branch
	preserveFaults        bool   // additive publication does not reclassify existing proofs
	snapshot              *RGB11WalletSnapshot
	lockReasons           map[string]string
	carrierValues         map[string]int64 // verified current BTC output values, not recovery data
	confirmedSpends       map[string]int64
	forkCommit            *rgb11ForkCommit          // commit the scoped checkpoint with exact client spends
	spendBlocks           map[string]l1CarrierPoint // only network-derived retirements
	clientSpends          map[string]l1CarrierPoint // locally signed, observed consumers
	ownSpendCarriers      map[string]bool           // raw vout, receipt, and local script jointly checked
	spendObservation      l1CarrierPoint
	recoveryEpoch         uint64
	localObservation      bool
	publication           *rgb11CarrierPublication
	receiptUpdates        rgbReceiptUpdates
	directAllocations     map[string][32]byte // authenticated Direct receipt, indexed by exact outpoint
	directValues          map[string]int64    // verified BTC outputs for the first confirmed Direct locks
	tickerInfos           []*indexer.TickerInfo
	checkEvidence         func() error
	faults                []rgb11wallet.ProofFault
}

var errRGB11SpenderUnknown = errors.New("unidentified spender")

// Only errors tied to a decoded, key-bound proof may be localized.
type rgb11CarrierFault struct{ fault rgb11wallet.ProofFault }

func (e *rgb11CarrierFault) Error() string { return e.fault.Error() }
func (e *rgb11CarrierFault) Unwrap() error { return e.fault.Cause }

type rgb11RecoveryProofCandidate struct {
	proof           *rgb11wallet.AllocationProof
	producerTxID    string
	assignmentTxID  string
	producerStatus  *rgb11wallet.BitcoinTxStatus
	currentStatus   string
	confirmations   int64
	carrierValue    int64
	bitcoinSpentAt  l1CarrierPoint // exact BTC input; does not prove an RGB transition
	prepared        bool
	outspend        *rgb11wallet.BitcoinOutspend
	activeOperation bool
}

// rgb11CandidateEvidence remembers the Bitcoin facts used to build one RGB11
// projection. A stable block tip does not freeze mempool visibility, UTXOs, or
// outspends, so the candidate rechecks these exact dependencies before publish.
type rgb11CandidateEvidence struct {
	rgb11wallet.BitcoinEvidenceProvider
	utxos             map[string]*rgb11wallet.BitcoinUTXO
	statuses          map[string]*rgb11wallet.BitcoinTxStatus
	outspends         map[string]*rgb11wallet.BitcoinOutspend
	spliceAbsent      map[string]bool
	skipSpliceAbsence bool
	rawTxs            map[string][]byte
	observedTip       *rgb11wallet.BitcoinTip
	pairedTx          bool
	spliceIn          *rgb11SpliceInEvidence
}

type rgb11SpliceInEvidence struct {
	txid    string
	sources map[string]indexer.AssetName
}

func newRGB11CandidateEvidence(provider rgb11wallet.BitcoinEvidenceProvider) *rgb11CandidateEvidence {
	return &rgb11CandidateEvidence{
		BitcoinEvidenceProvider: rgb11wallet.ScopedBitcoinEvidence(provider),
		utxos:                   make(map[string]*rgb11wallet.BitcoinUTXO),
		statuses:                make(map[string]*rgb11wallet.BitcoinTxStatus),
		outspends:               make(map[string]*rgb11wallet.BitcoinOutspend),
		rawTxs:                  make(map[string][]byte),
	}
}

func (e *rgb11CandidateEvidence) GetTip() (*rgb11wallet.BitcoinTip, error) {
	if e.observedTip != nil {
		tip := *e.observedTip
		return &tip, nil
	}
	return e.BitcoinEvidenceProvider.GetTip()
}

func (e *rgb11CandidateEvidence) GetUTXO(outpoint string) (*rgb11wallet.BitcoinUTXO, error) {
	if value, ok := e.utxos[outpoint]; ok {
		return cloneRGB11UTXO(value), nil
	}
	value, err := e.BitcoinEvidenceProvider.GetUTXO(outpoint)
	if err != nil {
		return value, err
	}
	e.utxos[outpoint] = cloneRGB11UTXO(value)
	return value, nil
}

func (e *rgb11CandidateEvidence) GetTxStatus(txid string) (*rgb11wallet.BitcoinTxStatus, error) {
	if e.pairedTx {
		e.loadTxPair(txid)
	}
	if value, ok := e.statuses[txid]; ok {
		if value == nil {
			return nil, nil
		}
		copy := *value
		return &copy, nil
	}
	value, err := e.BitcoinEvidenceProvider.GetTxStatus(txid)
	if err != nil {
		return value, err
	}
	var copy *rgb11wallet.BitcoinTxStatus
	if value != nil {
		cloned := *value
		copy = &cloned
	}
	e.statuses[txid] = copy
	return value, nil
}

func (e *rgb11CandidateEvidence) GetOutspend(outpoint string) (*rgb11wallet.BitcoinOutspend, error) {
	if value, ok := e.outspends[outpoint]; ok {
		if value == nil {
			return nil, nil
		}
		copy := *value
		return &copy, nil
	}
	value, err := e.BitcoinEvidenceProvider.GetOutspend(outpoint)
	if err != nil {
		return value, err
	}
	var copy *rgb11wallet.BitcoinOutspend
	if value != nil {
		cloned := *value
		copy = &cloned
	}
	e.outspends[outpoint] = copy
	return value, nil
}

// Reuse transaction bytes only within this candidate. Core authenticates their
// txid-bound data; mutable status and unspentness are rechecked before publish.
func (e *rgb11CandidateEvidence) GetRawTx(txid string) ([]byte, error) {
	if e.pairedTx {
		e.loadTxPair(txid)
	}
	if raw, ok := e.rawTxs[txid]; ok {
		return append([]byte(nil), raw...), nil
	}
	if e.pairedTx {
		return nil, indexer.ErrKeyNotFound
	}
	raw, err := e.BitcoinEvidenceProvider.GetRawTx(txid)
	if err == nil {
		e.rawTxs[txid] = append([]byte(nil), raw...)
	}
	return raw, err
}

type rgb11TxPairSource interface {
	readRGB11TxPair(string) (*rgb11wallet.BitcoinTxStatus, []byte)
}

func (e *rgb11CandidateEvidence) loadTxPair(id string) {
	if _, seen := e.statuses[id]; seen {
		return
	}
	e.statuses[id] = nil // an unknown pair is still one observation
	source, ok := e.BitcoinEvidenceProvider.(rgb11TxPairSource)
	if !ok {
		return
	}
	status, raw := source.readRGB11TxPair(id)
	if !validRGB11ObservedTxStatus(status, id) || (!status.Confirmed && !status.InMempool) {
		if e.spliceTxAbsent(id) {
			e.statuses[id] = &rgb11wallet.BitcoinTxStatus{TxID: id}
		}
		return
	}
	var tx wire.MsgTx
	reader := bytes.NewReader(raw)
	if tx.Deserialize(reader) != nil || reader.Len() != 0 || tx.TxID() != id {
		return
	}
	copyStatus := *status
	e.statuses[id] = &copyStatus
	e.rawTxs[id] = bytes.Clone(raw)
}

// Read the old height from the same Bitcoin source used by the RGB wallet.
// Without positive ancestry evidence the original rejection still applies.
func (p *indexerBitcoinEvidenceProvider) canonicalRGB11Tip(tip rgb11wallet.BitcoinTip) bool {
	client := p.client
	if mgr, ok := client.(*IndexerRPCClientMgr); ok {
		client = mgr.getActiveIndexer()
	}
	header, err := (settlementBitcoinHeaders{client}).GetBitcoinBlockHeader(int(tip.Height))
	return err == nil && header != nil && header.Height == tip.Height && header.Hash == tip.BlockHash && header.Confirmations > 0
}

// Only a forced reconciliation holds this constraint. Allow an extension
// only when the already pinned evidence provider proves the accepted hash
// is still on its own branch at that height.
func checkRGB11RecoveryAnchor(ctx context.Context, provider rgb11wallet.BitcoinEvidenceProvider, tip rgb11wallet.BitcoinTip) error {
	anchor, required := ctx.Value(rgb11RecoveryAnchorKey{}).(RGB11L1ChainPoint)
	if !required {
		return nil
	}
	if anchor.Height < 0 || anchor.Hash == "" || tip.Height < anchor.Height || tip.BlockHash == "" {
		return fmt.Errorf("%w: Bitcoin evidence is behind its accepted RGB recovery anchor", ErrRGB11Inconsistent)
	}
	hash := tip.BlockHash
	if tip.Height > anchor.Height {
		source, ok := provider.(*indexerBitcoinEvidenceProvider)
		if !ok {
			return fmt.Errorf("%w: cannot verify extended RGB recovery chain on its pinned source", ErrRGB11Inconsistent)
		}
		var err error
		hash, err = source.blockHashAt(anchor.Height)
		if err != nil {
			return fmt.Errorf("verify RGB recovery anchor at %d: %w", anchor.Height, err)
		}
	}
	if hash != anchor.Hash {
		return fmt.Errorf("%w: Bitcoin evidence does not include accepted RGB recovery anchor %d:%s",
			ErrRGB11Inconsistent, anchor.Height, anchor.Hash)
	}
	return nil
}

// A dependency can change with the tip (for example its confirmation count).
// RPC failures remain distinct and must never be converted to a tip retry.
type rgb11EvidenceChange struct{ error }

// A forward observation can rebuild an ordinary client monitor candidate.
// It never authorizes publishing the candidate built from the old status.
type rgb11TxAdvance struct {
	status rgb11wallet.BitcoinTxStatus
	tip    rgb11wallet.BitcoinTip
}

func (e *rgb11TxAdvance) Error() string { return "Bitcoin transaction confirmed during RGB11 refresh" }

func rgb11TxMovedForward(txid string, old, next *rgb11wallet.BitcoinTxStatus) bool {
	if !validRGB11ObservedTxStatus(old, txid) || !validRGB11ObservedTxStatus(next, txid) ||
		!next.Confirmed || next.BlockHeight <= 0 || next.BlockHash == "" {
		return false
	}
	if old.InMempool {
		return true
	}
	return old.Confirmed && old.BlockHeight == next.BlockHeight && old.BlockHash == next.BlockHash &&
		next.Confirmations > old.Confirmations
}

var errSpliceAbsenceChanged = errors.New("Bitcoin splice absence changed before publication")

type deferSpliceAbsenceKey struct{}

func (e *rgb11CandidateEvidence) spliceTxAbsent(txid string) bool {
	if e.skipSpliceAbsence {
		return false
	}
	if e.spliceAbsent[txid] {
		return true
	}
	source, ok := e.BitcoinEvidenceProvider.(spliceStatusReader)
	if !ok {
		return false
	}
	absent, err := source.spliceTxAbsent(txid)
	if !absent || err != nil {
		return false
	}
	if e.spliceAbsent == nil {
		e.spliceAbsent = make(map[string]bool)
	}
	e.spliceAbsent[txid] = true
	return true
}

// Presence enables the fresh commit recheck. Only an empty local scope
// also needs the initial batch of historical evidence.
type rgb11BatchRecheckKey struct{}

// The validated snapshot has one output record per carrier, including spent
// history. Seed only positive observations. Missing rows and unavailable
// witnesses retain the resolver's per-proof handling of pending operations.
func (e *rgb11CandidateEvidence) loadRecoveryEvidence(records []rgb11wallet.SnapshotRecord) error {
	source, ok := e.BitcoinEvidenceProvider.(*indexerBitcoinEvidenceProvider)
	if !ok {
		return nil
	}
	batch, ok := source.client.(stpRGBCombinedBatchRPC)
	if !ok {
		return nil
	}
	var ids, points []string
	for _, record := range records {
		if point, ok := strings.CutPrefix(record.Key, "output-"); ok {
			id, _, _ := strings.Cut(point, ":")
			ids = append(ids, id)
			points = append(points, point)
		}
	}
	var rows stpRGBBatchRows
	if err := rows.fillCombined(batch, ids, points); err != nil {
		if errors.Is(err, errRGB11BulkUnsupported) {
			return nil
		}
		return err
	}
	for id, row := range rows.statuses {
		if !row.Exists || row.Error != "" {
			continue
		}
		status, err := decodeRGB11TxStatus(id, row)
		if err != nil {
			return err
		}
		raw, err := decodeSTPRGBBatchRaw(id, rows.raw[id])
		if err != nil {
			return err
		}
		e.statuses[id], e.rawTxs[id] = status, raw.raw
	}
	for point, row := range rows.utxos {
		spend, err := decodeSTPRGBBatchOutspend(point, row)
		if err != nil {
			return err
		}
		if spend.err != nil {
			continue
		}
		e.outspends[point] = spend.value
		if !spend.value.Spent {
			utxo, err := decodeRGB11BatchUTXO(point, rows.utxos[point])
			if err != nil {
				return err
			}
			e.utxos[point] = utxo.value
		}
	}
	return nil
}

// Fetch fresh evidence from the same pinned indexer before commit.
func (e *rgb11CandidateEvidence) batchRecheck(ctx context.Context) (rgb11wallet.BitcoinEvidenceProvider, error) {
	source, ok := e.BitcoinEvidenceProvider.(*indexerBitcoinEvidenceProvider)
	if !ok || e.spliceIn != nil || len(e.spliceAbsent) != 0 ||
		(ctx.Value(rgb11MonitorRefreshKey{}) == nil && ctx.Value(rgb11BatchRecheckKey{}) == nil) {
		return e.BitcoinEvidenceProvider, nil
	}
	batch, ok := source.bitcoinBatchRPC()
	if !ok {
		return source, nil
	}
	fresh := newRGB11CandidateEvidence(source)
	if len(e.outspends)+len(e.utxos) > 1 {
		points := sortedRGB11EvidenceKeys(e.outspends)
		for point := range e.utxos {
			if _, ok := e.outspends[point]; !ok {
				points = append(points, point)
			}
		}
		rows, err := source.utxoRows(ctx, points)
		if err != nil {
			return nil, err
		}
		for point := range e.outspends {
			row := rows[point]
			if row == nil || row.Outpoint != point || row.Error != "" || !row.Exists {
				return nil, fmt.Errorf("Bitcoin outspend unavailable for %s", point)
			}
			fresh.outspends[point] = &rgb11wallet.BitcoinOutspend{Spent: !row.Unspent}
		}
		for point := range e.utxos {
			utxo, err := decodeRGB11BatchUTXO(point, rows[point])
			if err != nil {
				return nil, err
			}
			if utxo.err != nil {
				return nil, utxo.err
			}
			fresh.utxos[point] = utxo.value
		}
	}
	if len(e.statuses) > 1 {
		rows, err := batch.GetBitcoinTxStatuses(sortedRGB11EvidenceKeys(e.statuses))
		if err != nil {
			return nil, err
		}
		for id := range e.statuses {
			fresh.statuses[id], err = decodeRGB11TxStatus(id, rows[id])
			if err != nil {
				return nil, err
			}
		}
	}
	return fresh, nil
}

func (e *rgb11CandidateEvidence) verifyStable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	check, err := e.batchRecheck(ctx)
	if errors.Is(err, errRGB11BulkUnsupported) {
		check = e.BitcoinEvidenceProvider
	} else if err != nil {
		return err
	}
	for _, outpoint := range sortedRGB11EvidenceKeys(e.outspends) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.spliceIn != nil {
			if _, exact := e.spliceIn.sources[outpoint]; exact {
				continue // the signed, mined transaction contains this exact input
			}
		}
		value, err := check.GetOutspend(outpoint)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(e.outspends[outpoint], value) {
			return rgb11EvidenceChange{fmt.Errorf("Bitcoin outspend %s changed while resolving RGB11 candidate", outpoint)}
		}
	}
	for _, outpoint := range sortedRGB11EvidenceKeys(e.utxos) {
		if err := ctx.Err(); err != nil {
			return err
		}
		value, err := check.GetUTXO(outpoint)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(e.utxos[outpoint], value) {
			return rgb11EvidenceChange{fmt.Errorf("Bitcoin UTXO %s changed while resolving RGB11 candidate", outpoint)}
		}
	}
	for _, txid := range sortedRGB11EvidenceKeys(e.spliceAbsent) {
		if err := ctx.Err(); err != nil {
			return err
		}
		source := e.BitcoinEvidenceProvider.(spliceStatusReader)
		absent, err := source.spliceTxAbsent(txid)
		if err != nil || !absent {
			return fmt.Errorf("%w: %s (%v)", errSpliceAbsenceChanged, txid, err)
		}
	}
	for _, txid := range sortedRGB11EvidenceKeys(e.statuses) {
		if e.pairedTx {
			// Confirmation is bound to the accepted block at the point of
			// use. Optional history reads cannot establish a current spend.
			continue
		}
		if e.spliceIn != nil && e.spliceIn.txid == txid {
			continue // raw and confirmation came from the same node observation
		}
		if e.spliceAbsent[txid] && e.statuses[txid] != nil && !e.statuses[txid].Confirmed && !e.statuses[txid].InMempool {
			continue // the same absence was rechecked with the strict wire decoder
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		value, err := check.GetTxStatus(txid)
		if err != nil {
			return err
		}
		if old := e.statuses[txid]; !reflect.DeepEqual(old, value) {
			if ctx.Value(rgb11MonitorRefreshKey{}) != nil && rgb11TxMovedForward(txid, old, value) {
				return &rgb11TxAdvance{status: *value}
			}
			return rgb11EvidenceChange{fmt.Errorf("Bitcoin transaction status %s changed while resolving RGB11 candidate", txid)}
		}
	}
	if e.spliceIn != nil {
		return e.checkSpliceInBranch()
	}
	return nil
}

func (e *rgb11CandidateEvidence) checkSpliceInBranch() error {
	source, ok := e.BitcoinEvidenceProvider.(*indexerBitcoinEvidenceProvider)
	status, tip := e.statuses[e.spliceIn.txid], e.observedTip
	if !ok || source.client == nil || status == nil || tip == nil || status.BlockHeight > tip.Height {
		return errRGB11SpliceInPending
	}
	hash, err := source.blockHashAt(status.BlockHeight)
	if err != nil || hash != status.BlockHash {
		return errRGB11SpliceInPending
	}
	if status.BlockHeight != tip.Height {
		hash, err = source.blockHashAt(tip.Height)
	}
	if err != nil || hash != tip.BlockHash {
		return errRGB11SpliceInPending
	}
	return nil
}

func sortedRGB11EvidenceKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func cloneRGB11UTXO(value *rgb11wallet.BitcoinUTXO) *rgb11wallet.BitcoinUTXO {
	if value == nil {
		return nil
	}
	copy := *value
	copy.PkScript = append([]byte(nil), value.PkScript...)
	return &copy
}

func (p *rgb11Manager) rgb11SnapshotLockPlan(current, candidate *RGB11WalletSnapshot,
	reasons map[string]string, faults ...rgb11wallet.ProofFault) (rgb11LockPlan, error) {
	previous, err := p.loadRGB11Reservations()
	if err != nil {
		return rgb11LockPlan{}, err
	}
	return rgb11LocksFromReservations(current, candidate, reasons, previous, faults...)
}

func rgb11LocksFromReservations(current, candidate *RGB11WalletSnapshot, reasons map[string]string,
	oldReservations []*RGB11TransferReservation, faults ...rgb11wallet.ProofFault) (rgb11LockPlan, error) {
	if current == nil || candidate == nil {
		return rgb11LockPlan{}, ErrRGB11Inconsistent
	}
	oldView, err := rgb11wallet.SplitLocalProjection(current.ProjectionRecords, faults...)
	if err != nil {
		return rgb11LockPlan{}, err
	}
	nextView, err := rgb11wallet.SplitLocalProjection(candidate.ProjectionRecords, faults...)
	if err != nil {
		return rgb11LockPlan{}, err
	}
	return rgbLocksFromViews(current, candidate, reasons, oldReservations, oldView, nextView)
}

func rgbLocksFromViews(current, candidate *RGB11WalletSnapshot, reasons map[string]string, oldReservations []*RGB11TransferReservation, oldView, nextView *rgb11wallet.LocalProjection) (rgb11LockPlan, error) {
	plan := rgb11LockPlan{
		ReplacedOwners: make(map[string]struct{}),
		DesiredOwners:  make(map[string]rgb11ReservationLockTarget),
		Consumed:       make(map[string]struct{}),
		Reasons:        make(map[string]string, len(reasons)),
	}
	for outpoint, reason := range reasons {
		plan.Reasons[outpoint] = reason
	}
	if len(nextView.DamagedCarriers) != 0 {
		plan.DamagedCarriers = make(map[string]bool, len(nextView.DamagedCarriers))
		for point := range nextView.DamagedCarriers {
			plan.DamagedCarriers[point] = true
		}
	}
	frozen, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(oldView.Frozen)
	if err != nil {
		return plan, err
	}
	for _, pending := range frozen {
		if pending.State.Status != "broadcast" || pending.ReservationID == "" ||
			pending.State.AckStatus != "accepted" || pending.State.Direction != "send" {
			continue
		}
		if err := validateRGB11PendingTransaction(pending); err != nil {
			return plan, err
		}
		if plan.FrozenInputs == nil {
			plan.FrozenInputs = make(map[string]string)
		}
		for _, point := range pending.State.InputOutPoints {
			if nextView.Points[point] {
				if owner := plan.FrozenInputs[point]; owner != "" && owner != pending.ReservationID {
					return plan, ErrUtxoReservationOwner
				}
				plan.FrozenInputs[point] = pending.ReservationID
			}
		}
	}
	oldWork, nextWork := *current, *candidate
	oldWork.ProjectionRecords = oldView.Records
	nextWork.ProjectionRecords = nextView.Records
	current, candidate = &oldWork, &nextWork
	before, after := oldView.Proofs, nextView.Proofs
	// Journal an actual newly verified assignment, not a change of proof
	// phase or receipt bookkeeping. A prior Settings release cannot follow
	// the old physical point into a genuinely new protection.
	known := make(map[string]bool, len(before))
	for _, proof := range before {
		known[rgb11LockerAssignmentKey(proof)] = true
	}
	for _, proof := range after {
		identity := rgb11LockerAssignmentKey(proof)
		if plan.Reasons[proof.OutPoint] != "" && !known[identity] {
			if plan.NewAssignments == nil {
				plan.NewAssignments = make(map[string][][32]byte)
			}
			plan.NewAssignments[proof.OutPoint] = append(plan.NewAssignments[proof.OutPoint], sha256.Sum256([]byte(identity)))
		}
	}
	oldPending, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(current.ProjectionRecords)
	if err != nil {
		return plan, err
	}
	oldReceives, err := rgb11wallet.ReceiveReservationsFromProjectionSnapshot(current.ProjectionRecords)
	if err != nil {
		return plan, err
	}
	for _, pending := range oldPending {
		if pending.ReservationID != "" {
			plan.ReplacedOwners[pending.ReservationID] = struct{}{}
		}
	}
	for _, reservation := range oldReceives {
		if reservation.ReservationID != "" {
			plan.ReplacedOwners[reservation.ReservationID] = struct{}{}
		}
	}
	// The existing common RGB11 reservation keeps the owner needed to retire a
	// stale lock even if a compacted projection no longer has its private pending
	// row. It is already part of this wallet's pre-import lifecycle state.
	for _, reservation := range oldReservations {
		if reservation != nil && reservation.LockOwner != "" {
			frozen := nextView.Requests[reservation.RequestID] || nextView.Points[reservation.LockOutpoint]
			if reservation.State != nil {
				for _, point := range append(append([]string(nil), reservation.State.InputOutPoints...), reservation.State.OutputOutPoints...) {
					frozen = frozen || nextView.Points[point]
				}
			}
			if !frozen {
				plan.ReplacedOwners[reservation.LockOwner] = struct{}{}
			}
		}
	}

	proofs := after
	proofOutpoints := make(map[string]struct{}, len(proofs))
	proofsByOutpoint := make(map[string][]*rgb11wallet.AllocationProof, len(proofs))
	for _, proof := range proofs {
		proofOutpoints[proof.OutPoint] = struct{}{}
		proofsByOutpoint[proof.OutPoint] = append(proofsByOutpoint[proof.OutPoint], proof)
	}
	markConsumedRGBInput := func(outpoint string) error {
		carrierProofs := proofsByOutpoint[outpoint]
		for _, proof := range carrierProofs {
			if proof.Status != "spending" {
				return fmt.Errorf("%w: settled RGB11 journal contradicts resolved input %s", ErrRGB11Inconsistent, outpoint)
			}
		}
		if len(carrierProofs) != 0 {
			plan.Consumed[outpoint] = struct{}{}
		}
		return nil
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(candidate.ProjectionRecords)
	if err != nil {
		return plan, err
	}
	pendings, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(candidate.ProjectionRecords)
	if err != nil {
		return plan, err
	}
	pendingByID := make(map[string]*rgb11wallet.PendingTransfer, len(pendings))
	for _, pending := range pendings {
		pendingByID[pending.State.TransferID] = pending
	}
	groups := make(map[string]*rgb11ActiveReservation)
	inputOwners := make(map[string]string)
	inputWitnesses := make(map[string]string)
	for _, state := range transfers {
		if !rgb11TransferHasExpectedSpend(state) {
			continue
		}
		pending := pendingByID[state.TransferID]
		if pending == nil {
			return plan, fmt.Errorf("active RGB11 transfer %s lacks its reservation closure", state.TransferID)
		}
		if err := validateRGB11PendingTransaction(pending); err != nil {
			return plan, err
		}
		if pending.ReservationID == "" {
			// Maintenance may retire a settled owner's private lock reference.
			// Its journal remains history, never a new active owner. The journal
			// may still say settled after reorg, so only freshly resolved spending
			// proofs can authorize retiring a carrier's lock.
			if state.Status == "settled" {
				for _, outpoint := range state.InputOutPoints {
					if err := markConsumedRGBInput(outpoint); err != nil {
						return plan, err
					}
				}
				continue
			}
			return plan, fmt.Errorf("active RGB11 transfer %s lacks its reservation owner", state.TransferID)
		}
		group := groups[pending.ReservationID]
		if group == nil {
			group = &rgb11ActiveReservation{
				outpoints: make(map[string]struct{}), previousReasons: make(map[string]string),
				changeOutpoints: make(map[string]struct{}), allSettled: true,
			}
			groups[pending.ReservationID] = group
		}
		if state.Status != "settled" {
			group.allSettled = false
		}
		for _, outpoint := range state.InputOutPoints {
			if owner := inputOwners[outpoint]; owner != "" &&
				(owner != pending.ReservationID || inputWitnesses[outpoint] != state.WitnessTxID) {
				return plan, fmt.Errorf("%w: RGB11 input has multiple reservation owners: %s", ErrRGB11Inconsistent, outpoint)
			}
			inputOwners[outpoint] = pending.ReservationID
			inputWitnesses[outpoint] = state.WitnessTxID
			group.outpoints[outpoint] = struct{}{}
			if _, hasProof := proofOutpoints[outpoint]; hasProof {
				group.previousReasons[outpoint] = sdkcommon.UtxoLockRGB
			}
		}
		for _, outpoint := range rgb11PendingChangeOutpoints(pending) {
			listed := false
			for _, output := range state.OutputOutPoints {
				if output == outpoint {
					listed = true
					break
				}
			}
			if !listed {
				return plan, fmt.Errorf("%w: RGB11 change is not a transaction output: %s", ErrRGB11Inconsistent, outpoint)
			}
			group.changeOutpoints[outpoint] = struct{}{}
			if state.Status != "settled" {
				group.outpoints[outpoint] = struct{}{}
				if _, hasProof := proofOutpoints[outpoint]; hasProof {
					// Confirmation loss can reopen change already protected by
					// its own RGB proof after recovery. Preserve that reason when
					// assigning the operation owner; unrelated locks still conflict.
					group.previousReasons[outpoint] = sdkcommon.UtxoLockRGB
				}
			}
		}
	}
	setDesired := func(outpoint, reservationID, previous string) error {
		if old, exists := plan.DesiredOwners[outpoint]; exists && old.ReservationID != reservationID {
			return fmt.Errorf("%w: RGB11 carrier has multiple reservation owners: %s", ErrRGB11Inconsistent, outpoint)
		}
		plan.DesiredOwners[outpoint] = rgb11ReservationLockTarget{
			ReservationID: reservationID, PreviousReason: previous,
		}
		return nil
	}
	for reservationID, group := range groups {
		if group.allSettled {
			for outpoint := range group.outpoints {
				if err := markConsumedRGBInput(outpoint); err != nil {
					return plan, err
				}
			}
			for outpoint := range group.changeOutpoints {
				// A later send already owns this change as an input.
				if successor := inputOwners[outpoint]; successor != "" && successor != reservationID {
					continue
				}
				if plan.Reasons[outpoint] == "" {
					plan.Reasons[outpoint] = sdkcommon.UtxoLockRGB
				}
			}
			continue
		}
		for outpoint := range group.outpoints {
			if err := setDesired(outpoint, reservationID, group.previousReasons[outpoint]); err != nil {
				return plan, err
			}
		}
	}

	// Bind only an already authenticated owner to each actual consumed input.
	// Selecting a parent must not take over the successor's other leases.
	if current.IsWindow() {
		for point, owner := range inputOwners {
			_, consumed := plan.Consumed[point]
			if _, known := plan.ReplacedOwners[owner]; !consumed || !known {
				delete(inputOwners, point)
			}
		}
		plan.consumedBy = inputOwners
	}
	receiveReservations, err := rgb11wallet.ReceiveReservationsFromProjectionSnapshot(candidate.ProjectionRecords)
	if err != nil {
		return plan, err
	}
	requests := make(map[string]*corewallet.ReceiveRequest)
	for _, record := range candidate.EngineRecords {
		if !strings.HasPrefix(record.Key, "wallet/receive/") {
			continue
		}
		request, decodeErr := corewallet.DecodeReceiveRequest(record.Value)
		if decodeErr != nil || request == nil || record.Key != "wallet/receive/"+request.RequestID {
			return plan, corewallet.ErrInvalidReceive
		}
		requests[request.RequestID] = request
	}
	now := time.Now().Unix()
	for _, reservation := range receiveReservations {
		if reservation == nil {
			continue
		}
		if reservation.Expiry != 0 && reservation.Expiry <= now {
			request := requests[reservation.RequestID]
			unusedExpired := request != nil && request.Status == corewallet.ReceivePrepared &&
				request.TransferID == "" && request.WitnessTxID == ""
			if unusedExpired {
				continue
			}
		}
		if err := setDesired(reservation.OutPoint, reservation.ReservationID, ""); err != nil {
			return plan, err
		}
	}
	return plan, nil
}

func rgb11LockerAssignmentKey(proof *rgb11wallet.AllocationProof) string {
	return fmt.Sprintf("%s/%s/%s/%d/%d/%s", proof.OutPoint, proof.AssetName.String(),
		proof.OperationID, proof.AssignmentType, proof.AssignmentIndex, proof.SealCommitment)
}

func rgb11ProofMatchesValidatedAllocation(proof *rgb11wallet.AllocationProof,
	receipt *rgb11wallet.ValidationReceipt, output *indexer.TxOutput) bool {
	return rgb11ValidatedAllocationForProof(proof, receipt, output) != nil
}

func rgb11ProofMatchesHistoricalReceipt(proof *rgb11wallet.AllocationProof,
	base *rgb11wallet.ValidationReceipt, output *indexer.TxOutput,
	history *rgb11wallet.HistoricalValidation) bool {
	if base == nil || history == nil {
		return false
	}
	matches := 0
	for _, allocation := range history.MaterialReceipt.Allocations {
		receipt := *base
		receipt.Allocations = []rgb11wallet.ValidatedAllocation{allocation}
		if rgb11ProofMatchesValidatedAllocation(proof, &receipt, output) {
			matches++
		}
	}
	return matches == 1
}

func sameRGB11CarrierBinding(left, right *rgb11wallet.CarrierBinding) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.DerivationIndex == right.DerivationIndex &&
		left.LogicalAddress == right.LogicalAddress && left.OutPoint == right.OutPoint &&
		left.CommitmentMethod == right.CommitmentMethod &&
		bytes.Equal(left.ActualPkScript, right.ActualPkScript) &&
		bytes.Equal(left.ActualOutputKey, right.ActualOutputKey) &&
		bytes.Equal(left.InternalPubKey, right.InternalPubKey) &&
		bytes.Equal(left.TapretRoot, right.TapretRoot) &&
		bytes.Equal(left.TapretProof, right.TapretProof)
}

// rgb11ValidatedAllocationForProof returns the exact core-validated full
// Opout for a cached proof. Callers can use runtime-only core facts such as
// WitnessTxID without persisting a duplicate field in the receipt codec.
func rgb11ValidatedAllocationForProof(proof *rgb11wallet.AllocationProof,
	receipt *rgb11wallet.ValidationReceipt, output *indexer.TxOutput) *rgb11wallet.ValidatedAllocation {
	if proof == nil || receipt == nil || output == nil || output.OutPointStr != proof.OutPoint ||
		!rgb11wallet.IsCanonicalAssetName(proof.AssetName) || proof.CarrierBinding == nil ||
		proof.CarrierBinding.OutPoint != proof.OutPoint {
		return nil
	}
	asset := output.GetAsset(&proof.AssetName)
	if asset == nil {
		return nil
	}
	commitment := consensus.TaggedHash(consensus.SecretSealCommitmentTag, proof.SealDisclosure)
	if proof.SealCommitment != hex.EncodeToString(commitment[:]) {
		return nil
	}
	var matched *rgb11wallet.ValidatedAllocation
	for index := range receipt.Allocations {
		allocation := &receipt.Allocations[index]
		if allocation.OutPoint != proof.OutPoint || allocation.AssetName != proof.AssetName ||
			allocation.OperationID != proof.OperationID || allocation.AssignmentType != proof.AssignmentType ||
			allocation.AssignmentIndex != proof.AssignmentIndex || allocation.StateClass != proof.StateClass ||
			!bytes.Equal(allocation.StateData, proof.StateData) ||
			!bytes.Equal(allocation.SealDisclosure, proof.SealDisclosure) ||
			asset.Cmp(&allocation.Amount) != 0 || matched != nil {
			continue
		}
		method := allocation.CommitmentMethod
		if method == "" {
			method = "genesis"
		}
		if proof.CarrierBinding.CommitmentMethod != method ||
			!bytes.Equal(proof.CarrierBinding.TapretRoot, allocation.TapretRoot) ||
			!bytes.Equal(proof.CarrierBinding.TapretProof, allocation.TapretProof) ||
			(method == "tapret1st" &&
				!bytes.Equal(proof.CarrierBinding.InternalPubKey, allocation.CarrierInternalKey)) {
			continue
		}
		matched = allocation
	}
	return matched
}

func validRGB11ObservedTxStatus(status *rgb11wallet.BitcoinTxStatus, txid string) bool {
	return status != nil && status.TxID == txid && status.Confirmations >= 0 &&
		!(status.Confirmed && (status.Confirmations == 0 || status.InMempool)) &&
		(status.Confirmed || status.Confirmations == 0)
}

// verifyRGB11OrphanedJournalInputs applies the refresh settled-to-orphaned
// rule to all actual Bitcoin inputs, including fee inputs. The caller must first
// bind this journal to an owned, core-validated prepared successor. Reads use the
// candidate evidence tracker so owner retirement has the same precommit barrier.
func verifyRGB11OrphanedJournalInputs(ctx context.Context, evidence *rgb11CandidateEvidence,
	pending *rgb11wallet.PendingTransfer) error {
	if pending == nil || pending.State.Direction != "send" ||
		(pending.State.Status != "settled" && pending.State.Status != "orphaned") {
		return ErrRGB11Inconsistent
	}
	state := &pending.State
	witness := wire.NewMsgTx(wire.TxVersion)
	reader := bytes.NewReader(pending.SignedTx)
	if err := witness.Deserialize(reader); err != nil || reader.Len() != 0 ||
		witness.TxHash().String() != state.WitnessTxID || len(witness.TxIn) == 0 {
		return fmt.Errorf("%w: orphaned RGB11 journal has no matching signed witness", ErrRGB11Inconsistent)
	}
	listed := make(map[string]bool, len(state.InputOutPoints))
	for _, outpoint := range state.InputOutPoints {
		if listed[outpoint] {
			return fmt.Errorf("%w: duplicate RGB11 journal input", ErrRGB11Inconsistent)
		}
		listed[outpoint] = true
	}
	if len(listed) != len(witness.TxIn) {
		return fmt.Errorf("%w: RGB11 journal does not cover all Bitcoin inputs", ErrRGB11Inconsistent)
	}
	for _, outpoint := range state.OutputOutPoints {
		parsed, err := wire.NewOutPointFromString(outpoint)
		if err != nil || parsed.Hash.String() != state.WitnessTxID || int(parsed.Index) >= len(witness.TxOut) {
			return fmt.Errorf("%w: invalid orphaned RGB11 journal output", ErrRGB11Inconsistent)
		}
	}
	status, err := evidence.GetTxStatus(state.WitnessTxID)
	if err != nil || !validRGB11ObservedTxStatus(status, state.WitnessTxID) || status.Confirmed || status.InMempool {
		return fmt.Errorf("%w: orphaned RGB11 journal witness is not positively absent", ErrRGB11Inconsistent)
	}
	for _, input := range witness.TxIn {
		if err := ctx.Err(); err != nil {
			return err
		}
		outpoint := input.PreviousOutPoint.String()
		if !listed[outpoint] {
			return fmt.Errorf("%w: missing or repeated RGB11 journal input %s", ErrRGB11Inconsistent, outpoint)
		}
		delete(listed, outpoint)
		producerID := input.PreviousOutPoint.Hash.String()
		producerStatus, err := evidence.GetTxStatus(producerID)
		if err != nil || !validRGB11ObservedTxStatus(producerStatus, producerID) || !producerStatus.Confirmed {
			return fmt.Errorf("%w: orphaned RGB11 input %s producer is not confirmed", ErrRGB11Inconsistent, outpoint)
		}
		raw, err := evidence.GetRawTx(producerID)
		producer := wire.NewMsgTx(wire.TxVersion)
		reader := bytes.NewReader(raw)
		if err != nil || producer.Deserialize(reader) != nil || reader.Len() != 0 ||
			producer.TxHash().String() != producerID || int(input.PreviousOutPoint.Index) >= len(producer.TxOut) {
			return fmt.Errorf("%w: orphaned RGB11 input %s has no authentic producer", ErrRGB11Inconsistent, outpoint)
		}
		spend, err := evidence.GetOutspend(outpoint)
		if err != nil || spend == nil {
			return fmt.Errorf("%w: orphaned RGB11 input %s has unknown spend state", ErrRGB11Inconsistent, outpoint)
		}
		if spend.Spent {
			if spend.SpendingTx == "" || spend.SpendingTx == state.WitnessTxID {
				return fmt.Errorf("%w: orphaned RGB11 input %s still claims its absent witness", ErrRGB11Inconsistent, outpoint)
			}
			spenderStatus, verified := verifyRGB11ExpectedSpend(evidence, outpoint, spend.SpendingTx)
			if !verified || !validRGB11ObservedTxStatus(spenderStatus, spend.SpendingTx) {
				return fmt.Errorf("%w: orphaned RGB11 input %s replacement is not confirmed", ErrRGB11Inconsistent, outpoint)
			}
			continue
		}
		utxo, err := evidence.GetUTXO(outpoint)
		output := producer.TxOut[input.PreviousOutPoint.Index]
		if spend.SpendingTx != "" || err != nil || utxo == nil || utxo.OutPoint != outpoint ||
			utxo.Confirmations < 1 || utxo.Value != output.Value || !bytes.Equal(utxo.PkScript, output.PkScript) {
			return fmt.Errorf("%w: orphaned RGB11 input %s is not a confirmed unspent output", ErrRGB11Inconsistent, outpoint)
		}
	}
	return nil
}

func rgb11SnapshotOutputMatchesUTXO(output *indexer.TxOutput, utxo *rgb11wallet.BitcoinUTXO) bool {
	return output != nil && utxo != nil && output.OutPointStr == utxo.OutPoint &&
		output.OutValue.Value == utxo.Value && bytes.Equal(output.OutValue.PkScript, utxo.PkScript)
}

func rgb11RecoveryProofOutpoint(proof *rgb11wallet.AllocationProof) (string, error) {
	if proof == nil || proof.OutPoint == "" {
		return "", rgb11wallet.ErrInvalidProof
	}
	parsed, err := wire.NewOutPointFromString(proof.OutPoint)
	if err != nil || parsed == nil {
		return "", fmt.Errorf("parse RGB11 allocation outpoint %q: %w", proof.OutPoint, errRGB11ProjectionEvidence(err))
	}
	txid := parsed.Hash.String()
	if proof.WitnessTxID != "" && proof.WitnessTxID != txid {
		return "", fmt.Errorf("RGB11 allocation %s has a mismatched producer witness", proof.OutPoint)
	}
	return txid, nil
}

func rgb11ProofIndexKey(contractID, operationID string, assignmentType, assignmentIndex uint32) string {
	return fmt.Sprintf("%s|%s|%d|%d", contractID, operationID, assignmentType, assignmentIndex)
}

func rgb11ProofOutpointKey(contractID, operationID string, assignmentType, assignmentIndex uint32) string {
	return rgb11ProofIndexKey(contractID, operationID, assignmentType, assignmentIndex)
}

func rgb11ConsumerInputKey(consumer rgb11SnapshotConsumerInput) (string, error) {
	contractID, err := rgb11wallet.RGB11ContractIDHex(consumer.ContractID)
	if err != nil {
		return "", err
	}
	return rgb11ProofIndexKey(contractID, consumer.InputOperationID,
		consumer.AssignmentType, consumer.AssignmentIndex), nil
}

func (p *rgb11Manager) resolveRGB11RecoveryProjection(ctx context.Context,
	snapshot *RGB11WalletSnapshot, expandedReceipts ...string) (*rgb11ResolvedRecoveryProjection, error) {
	return p.resolveRGB11Recovery(ctx, snapshot, expandedReceipts, nil, nil)
}

func (p *rgb11Manager) resolveRGB11Recovery(ctx context.Context, snapshot *RGB11WalletSnapshot,
	expandedReceipts []string, faults []rgb11wallet.ProofFault,
	work *rgb11LocalWork) (_ *rgb11ResolvedRecoveryProjection, retErr error) {
	if p == nil ||
		p.projectionStore == nil || snapshot == nil {
		return nil, ErrRGB11Inconsistent
	}
	if err := rgb11wallet.ValidateWalletSnapshot(snapshot); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	branch, _ := ctx.Value(rgb11ForkCommitKey{}).(*rgb11ForkCommit)
	epoch, captured := ctx.Value(rgb11RecoveryEpochKey{}).(uint64)
	if !captured {
		epoch = p.accountManagementOwner().l1CarrierReorgEpoch.Load()
	}
	// A genuinely empty RGB scope has no Bitcoin facts to resolve. Check the
	// live scope too: an empty candidate must not bypass validation of local
	// obligations that a replacing snapshot import could otherwise remove.
	if !snapshot.IsWindow() && !rgb11SnapshotHasState(snapshot) {
		walletID, err := p.RGB11WalletID()
		if err != nil {
			return nil, err
		}
		current, err := p.readRGB11Local(walletID)
		if err != nil {
			return nil, err
		}
		reservations, err := p.loadRGB11Reservations()
		if err != nil {
			return nil, err
		}
		if len(faults) == 0 && !rgb11SnapshotHasState(current) && len(reservations) == 0 &&
			snapshot.WalletID == current.WalletID && snapshot.AccountIndex == current.AccountIndex &&
			snapshot.EngineBuildID == current.EngineBuildID {
			resolved := *snapshot
			return &rgb11ResolvedRecoveryProjection{snapshot: &resolved,
				lockReasons: make(map[string]string), checkEvidence: ctx.Err}, nil
		}
	}
	if work.idle() {
		result := *snapshot
		check := ctx.Err
		if branch != nil {
			check = branch.checkTip
		}
		return &rgb11ResolvedRecoveryProjection{snapshot: &result, lockReasons: make(map[string]string), checkEvidence: check}, nil
	}
	if p.evidence == nil {
		return nil, ErrRGB11Inconsistent
	}
	projectionRecords := snapshot.ProjectionRecords
	evidence := rgb11TrackedCandidateFacts(ctx)
	if evidence == nil {
		evidence = newRGB11CandidateEvidence(p.evidence)
	}
	evidence.skipSpliceAbsence, _ = ctx.Value(deferSpliceAbsenceKey{}).(bool)
	settlement, _ := ctx.Value(rgb11AccountSettlementKey{}).(*rgb11AccountSettlement)
	publicationView, err := p.captureRGB11PublicationView(evidence.BitcoinEvidenceProvider)
	if err != nil {
		return nil, err // local durable cursor I/O, not a conflict verdict
	}
	// From here until returning the candidate, errors are from proof or
	// chain resolution, not reservation/account DB commit. For an already
	// known two-device disagreement, any precommit verification failure
	// leaves both versions and their protections for manual review.
	defer func() { retErr = rgb11SettlementUncertainty(ctx, settlement, retErr) }()
	before, err := evidence.GetTip()
	if err != nil || before == nil || before.Height < 0 || before.BlockHash == "" {
		return nil, rgb11SettlementUncertainty(ctx, settlement, fmt.Errorf("read RGB11 projection starting tip: %w", errRGB11ProjectionEvidence(err)))
	}
	expectedTip := *before
	if advance, _ := ctx.Value(rgb11TxAdvanceKey{}).(*rgb11TxAdvance); advance != nil && advance.tip != expectedTip {
		// This retry was seeded only for the branch and tip which proved the
		// advance. The next attempt must read everything from the new window.
		return nil, errRGB11TipAdvanced
	}
	if settlement != nil && (p.requireRGB11CurrentL1Branch() != nil || !settlement.check(evidence.BitcoinEvidenceProvider, expectedTip)) {
		return nil, rgb11ManualConflict("", "", "")
	}
	if err := checkRGB11RecoveryAnchor(ctx, evidence.BitcoinEvidenceProvider, expectedTip); err != nil {
		return nil, err
	}
	firstImport, _ := ctx.Value(rgb11BatchRecheckKey{}).(bool)
	if firstImport {
		if err := evidence.loadRecoveryEvidence(projectionRecords); err != nil {
			return nil, err
		}
	}

	// Derive confirmed conflicts for both local refresh and cold imports.
	// The same tracker covers every actual Bitcoin input, including fee inputs.
	journals, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(projectionRecords)
	if err != nil {
		return nil, err
	}
	for _, pending := range journals {
		if work != nil && !work.transfers[pending.State.TransferID] {
			continue
		}
		wasConflicted := pending.State.Status == "conflicted"
		if pending.State.Direction != "send" || (!wasConflicted && !rgb11TransferHasExpectedSpend(&pending.State)) {
			continue
		}
		checked := *pending
		checked.State.Status = "pending"
		if err := checkRGB11PendingTxInputs(&checked, true); err != nil {
			return nil, err
		}
		if pending.State.Status == rgb11StatusBroadcastAttempted && !rgb11PendingHasWitness(pending) {
			continue
		}
		status, err := evidence.GetTxStatus(pending.State.WitnessTxID)
		if err != nil || !validRGB11ObservedTxStatus(status, pending.State.WitnessTxID) {
			if evidence.pairedTx {
				return nil, errL1BranchRecoveryInProgress
			}
			// Preserve normal prepared/unknown obligations on lookup failure.
			// A previously terminal journal needs positive evidence to change.
			if !wasConflicted {
				continue
			}
			return nil, fmt.Errorf("read RGB11 journal witness: %w", errRGB11ProjectionEvidence(err))
		}
		if status.Confirmed || status.InMempool {
			if evidence.pairedTx && rgb11PendingHasWitness(pending) {
				if !bytes.Equal(pending.SignedTx, evidence.rawTxs[status.TxID]) {
					return nil, errL1BranchRecoveryInProgress
				}
				// The exact signed send is back in the mempool. Resolve its
				// inputs as reserved before checking the spent seals below.
				if status.InMempool && pending.State.Status == "settled" {
					projectionRecords, err = rgb11wallet.UpsertLocalPending(projectionRecords, &checked)
					if err != nil {
						return nil, err
					}
				}
			}
			if !wasConflicted {
				continue
			}
			raw, err := evidence.GetRawTx(pending.State.WitnessTxID)
			var witness wire.MsgTx
			reader := bytes.NewReader(raw)
			if err != nil || witness.Deserialize(reader) != nil || reader.Len() != 0 || witness.TxHash().String() != pending.State.WitnessTxID {
				return nil, fmt.Errorf("conflicted RGB11 witness raw identity is invalid")
			}
			projectionRecords, err = p.addRGB11LocalChangeCandidate(ctx, projectionRecords, pending)
			if err != nil {
				return nil, err
			}
			pending.State.Status = "pending"
			if status.Confirmed && status.Confirmations >= max(int64(pending.State.MinConfirmations), 1) {
				pending.State.Status = "settled"
			}
		} else {
			confirmedRival := false
			for _, outpoint := range pending.State.InputOutPoints {
				spend, err := evidence.GetOutspend(outpoint)
				if err != nil || spend == nil {
					return nil, errRGB11ProjectionEvidence(err)
				}
				if !spend.Spent || spend.SpendingTx == "" || spend.SpendingTx == "unknown" || spend.SpendingTx == pending.State.WitnessTxID {
					continue
				}
				rival, err := evidence.GetTxStatus(spend.SpendingTx)
				if err != nil || !validRGB11ObservedTxStatus(rival, spend.SpendingTx) {
					return nil, errRGB11ProjectionEvidence(err)
				}
				confirmedRival = confirmedRival || rival.Confirmed
			}
			if !wasConflicted && !confirmedRival {
				continue
			}
			checked.State.Status = "orphaned"
			if err := verifyRGB11OrphanedJournalInputs(ctx, evidence, &checked); err != nil {
				return nil, err
			}
			if confirmedRival {
				if pending.State.Status == "settled" {
					pending.State.Status = "orphaned"
				} else {
					pending.State.Status, pending.State.AckStatus = "conflicted", "invalidated"
				}
			} else {
				pending.State.Status = "pending"
			}
		}
		// A reorg never fabricates a fresh positive ACK.
		projectionRecords, err = rgb11wallet.UpsertProjectionSnapshotPending(projectionRecords, pending)
		if err != nil {
			return nil, err
		}
	}

	view := *snapshot
	view.ProjectionRecords = projectionRecords
	snapshot = &view

	proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(snapshot.ProjectionRecords)
	if err != nil {
		return nil, err
	}
	outputs, err := rgb11wallet.OutputsFromProjectionSnapshot(snapshot.ProjectionRecords)
	if err != nil {
		return nil, err
	}
	receipts, err := rgb11wallet.ValidationReceiptsFromProjectionSnapshot(snapshot.ProjectionRecords)
	if err != nil {
		return nil, err
	}
	objects := make(map[string][]byte)
	for _, record := range snapshot.ProjectionRecords {
		if hash, ok := strings.CutPrefix(record.Key, "object-"); ok {
			objects[hash] = record.Value
		}
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(snapshot.ProjectionRecords)
	if err != nil {
		return nil, err
	}
	activeInputs := rgb11ReservedInputOutpoints(transfers)
	requirements := rgb11ProofConfirmationRequirements(transfers)
	proofsByIdentity := make(map[string]*rgb11wallet.AllocationProof, len(proofs))
	proofsByOutpoint := make(map[string]*rgb11wallet.AllocationProof, len(proofs))
	proofContractIDs := make(map[*rgb11wallet.AllocationProof]string, len(proofs))
	for _, proof := range proofs {
		if proof == nil || proof.AssetName.Ticker == "" || proof.OperationID == "" {
			return nil, rgb11wallet.ErrInvalidProof
		}
		receipt := receipts[proof.ConsignmentHash]
		if receipt == nil || rgb11ValidatedAllocationForProof(proof, receipt, outputs[proof.OutPoint]) == nil {
			return nil, rgb11wallet.ErrInvalidProof
		}
		contractID, contractErr := rgb11wallet.RGB11ContractIDHex(receipt.ContractID)
		if contractErr != nil {
			return nil, contractErr
		}
		proofContractIDs[proof] = contractID
		identity := rgb11ProofIndexKey(contractID, proof.OperationID, proof.AssignmentType, proof.AssignmentIndex)
		if proofsByIdentity[identity] != nil || proofsByOutpoint[proof.OutPoint+"|"+proof.AssetName.String()] != nil {
			return nil, rgb11wallet.ErrInvalidProof
		}
		proofsByIdentity[identity] = proof
		proofsByOutpoint[proof.OutPoint+"|"+proof.AssetName.String()] = proof
	}

	reveals := make([]seals.GraphBlindSeal, 0, len(proofs))
	for _, proof := range proofs {
		seal, sealErr := seals.DecodeGraphBlindSeal(proof.SealDisclosure)
		if sealErr != nil {
			return nil, &rgb11CarrierFault{fault: rgb11wallet.ProofFault{OutPoint: proof.OutPoint, AssetName: proof.AssetName, Cause: fmt.Errorf("decode RGB11 recovery seal: %w", sealErr)}}
		}
		reveals = append(reveals, seal)
	}
	validator := rgb11wallet.NewRGB11ValidatorWithReveals(reveals...)
	histories := objects
	if work != nil {
		histories = make(map[string][]byte, len(work.objects))
		for hash := range work.objects {
			if raw, ok := objects[hash]; ok {
				histories[hash] = raw
			}
		}
		selected := proofs[:0]
		for _, proof := range proofs {
			if work.points[proof.OutPoint] {
				selected = append(selected, proof)
				histories[proof.ConsignmentHash] = objects[proof.ConsignmentHash]
			}
		}
		proofs = selected
	}
	signedInputs := make(map[string]*rgbSignedHistory)
	if adapter := p.scopeStates.evidence; adapter != nil {
		for _, proof := range proofs {
			point := proof.OutPoint
			spend, err := adapter.signedHistory(p, proofContractIDs[proof], proof, outputs[point])
			if err != nil {
				return nil, &rgb11CarrierFault{fault: rgb11wallet.ProofFault{OutPoint: point, AssetName: proof.AssetName, Cause: err}}
			}
			if spend != nil {
				signedInputs[point] = spend
				hash := rgb11ObjectHash(spend.history)
				objects[hash], histories[hash] = spend.history, spend.history
			}
		}
	}
	consumers, validatedHistories, err := rgb11SnapshotConsignmentConsumers(ctx, validator, evidence, histories)
	if err != nil {
		return nil, err
	}
	consumersByInput := make(map[string][]rgb11SnapshotConsumerInput)
	for _, consumer := range consumers {
		inputKey, err := rgb11ConsumerInputKey(consumer)
		if err != nil {
			return nil, err
		}
		consumersByInput[inputKey] = append(consumersByInput[inputKey], consumer)
	}
	preparedHistories := make(map[string]*rgb11wallet.PreparedHistoryValidation)
	historicalReports := validatedHistories
	validateHistoricalConsignment := func(hash string) (*rgb11wallet.HistoricalValidation, error) {
		if report := historicalReports[hash]; report != nil {
			return report, nil
		}
		raw := objects[hash]
		if len(raw) == 0 {
			return nil, fmt.Errorf("RGB11 historical consignment %s is missing", hash)
		}
		report, err := validator.ValidateHistoricalConsignmentReport(ctx, raw, evidence)
		if err != nil {
			return nil, err
		}
		historicalReports[hash] = report
		return report, nil
	}
	// A selected peer may extend a receipt even when no current proof uses the
	// new allocation. Authenticate every added fact under this candidate's same
	// Bitcoin evidence/commit barrier, rather than trusting the peer's cache.
	for _, hash := range expandedReceipts {
		history, err := validateHistoricalConsignment(hash)
		if err != nil {
			return nil, fmt.Errorf("validate expanded RGB11 receipt history: %w", err)
		}
		stored := receipts[hash]
		authenticated, err := rgb11wallet.SelectHistoricalValidationReceipt(history, stored, nil)
		if err != nil || stored == nil {
			return nil, rgb11wallet.ErrValidationReceipt
		}
		storedHash, storedErr := stored.Hash()
		verifiedHash, verifiedErr := authenticated.Hash()
		if storedErr != nil || verifiedErr != nil || storedHash != verifiedHash {
			return nil, rgb11wallet.ErrValidationReceipt
		}
	}
	validateStoredProof := func(proof *rgb11wallet.AllocationProof) error {
		raw := objects[proof.ConsignmentHash]
		stored := receipts[proof.ConsignmentHash]
		if len(raw) == 0 || stored == nil || stored.ConsignmentHash != proof.ConsignmentHash ||
			!rgb11wallet.IsCanonicalAssetName(proof.AssetName) {
			return fmt.Errorf("RGB11 proof %s is missing its immutable validated object", proof.OutPoint)
		}
		objectHash := sha256.Sum256(raw)
		if hex.EncodeToString(objectHash[:]) != proof.ConsignmentHash {
			return fmt.Errorf("RGB11 proof %s object hash mismatch", proof.OutPoint)
		}
		storedHash, hashErr := stored.Hash()
		if hashErr != nil || storedHash != proof.ValidationHash {
			return fmt.Errorf("RGB11 proof %s stored receipt mismatch", proof.OutPoint)
		}
		return nil
	}
	validatePreparedHistory := func(hash string) (*rgb11wallet.PreparedHistoryValidation, error) {
		if prepared := preparedHistories[hash]; prepared != nil {
			return prepared, nil
		}
		raw := objects[hash]
		if len(raw) == 0 {
			return nil, fmt.Errorf("RGB11 prepared consignment %s is missing", hash)
		}
		prepared, validateErr := validator.ValidatePreparedHistoryConsignmentReport(ctx, raw, evidence)
		if validateErr != nil || prepared == nil {
			return nil, fmt.Errorf("validate prepared RGB11 history %s: %w", hash,
				errRGB11ProjectionEvidence(validateErr))
		}
		preparedHistories[hash] = prepared
		return prepared, nil
	}
	validateCarrier := func(proof *rgb11wallet.AllocationProof, output *indexer.TxOutput,
		utxo *rgb11wallet.BitcoinUTXO) error {
		if !rgb11SnapshotOutputMatchesUTXO(output, utxo) || proof.CarrierBinding == nil ||
			proof.CarrierBinding.OutPoint != proof.OutPoint ||
			!bytes.Equal(proof.CarrierBinding.ActualPkScript, utxo.PkScript) {
			return fmt.Errorf("RGB11 allocation %s carrier value or script mismatch", proof.OutPoint)
		}
		if txscript.IsPayToTaproot(utxo.PkScript) && len(utxo.PkScript) == 34 {
			if len(proof.CarrierBinding.ActualOutputKey) != 0 &&
				!bytes.Equal(proof.CarrierBinding.ActualOutputKey, utxo.PkScript[2:]) {
				return fmt.Errorf("RGB11 allocation %s carrier output key mismatch", proof.OutPoint)
			}
		} else if len(proof.CarrierBinding.ActualOutputKey) != 0 {
			return fmt.Errorf("RGB11 allocation %s has an unexpected carrier output key", proof.OutPoint)
		}
		return nil
	}
	var receiptUpdates rgbReceiptUpdates
	_, forced := ctx.Value(rgb11RecoveryAnchorKey{}).(RGB11L1ChainPoint)
	var pinSpliceBranch bool
	validateRawCarrier := func(proof *rgb11wallet.AllocationProof, output *indexer.TxOutput,
		txid string, preparedOutput *rgb11wallet.BitcoinUTXO, status *rgb11wallet.BitcoinTxStatus) error {
		if preparedOutput != nil {
			if preparedOutput.OutPoint != proof.OutPoint || output == nil ||
				output.OutValue.Value != preparedOutput.Value ||
				!bytes.Equal(output.OutValue.PkScript, preparedOutput.PkScript) {
				return fmt.Errorf("RGB11 allocation %s prepared carrier mismatch", proof.OutPoint)
			}
			return validateCarrier(proof, output, preparedOutput)
		}
		rawTx, rawErr := evidence.GetRawTx(txid)
		if rawErr != nil {
			return fmt.Errorf("read RGB11 allocation transaction %s: %w", txid, rawErr)
		}
		var tx wire.MsgTx
		reader := bytes.NewReader(rawTx)
		if err := tx.Deserialize(reader); err != nil || reader.Len() != 0 || tx.TxHash().String() != txid {
			return fmt.Errorf("decode RGB11 allocation transaction %s: %w", txid, errRGB11ProjectionEvidence(err))
		}
		parsed, err := wire.NewOutPointFromString(proof.OutPoint)
		if err != nil || parsed == nil || uint64(parsed.Index) >= uint64(len(tx.TxOut)) || output == nil {
			return fmt.Errorf("RGB11 allocation %s transaction output is invalid", proof.OutPoint)
		}
		if status != nil && (status.Confirmed || status.InMempool) && proof.WitnessTxID == txid {
			if adapter := p.scopeStates.evidence; adapter != nil {
				if err := adapter.checkRGBWitness(ctx, p, proof, rawTx, status, tx.WitnessHash().String(), &receiptUpdates); err != nil {
					return err
				}
			}
		}
		actual := tx.TxOut[parsed.Index]
		utxo := &rgb11wallet.BitcoinUTXO{
			OutPoint: proof.OutPoint, Value: actual.Value,
			PkScript: append([]byte(nil), actual.PkScript...),
		}
		return validateCarrier(proof, output, utxo)
	}
	validateForeignPreparedParent := func(row rgb11wallet.ValidatedConsumer,
		prepared *rgb11wallet.PreparedHistoryValidation) error {
		if row.ContractID != prepared.ContractID {
			return rgb11wallet.ErrValidationReceipt
		}
		allocations := prepared.HistoricalAllocations
		// These allocations come from core's complete HistoricalStates report:
		// registerOutputs derived the full outpoint and canonical seal disclosure
		// only after validating the operation's DBC witness. Match the exact
		// Opout and authenticated contract without reconstructing its asset type.
		var matched *rgb11wallet.HistoricalAllocation
		for i := range allocations {
			allocation := &allocations[i]
			if allocation.Allocation.OperationID != row.InputOperationID ||
				allocation.Allocation.AssignmentType != row.AssignmentType ||
				allocation.Allocation.AssignmentIndex != row.AssignmentIndex {
				continue
			}
			if matched != nil {
				return fmt.Errorf("prepared RGB11 parent Opout has multiple historical allocations")
			}
			matched = allocation
		}
		if matched == nil || matched.WitnessState != uint8(coreconsignment.WitnessMined) ||
			matched.Allocation.OutPoint == "" || matched.Allocation.WitnessTxID == "" {
			return fmt.Errorf("prepared RGB11 parent Opout lacks a unique confirmed core allocation")
		}

		outpoint := matched.Allocation.OutPoint
		parsed, parseErr := wire.NewOutPointFromString(outpoint)
		if parseErr != nil || parsed == nil {
			return fmt.Errorf("parse prepared RGB11 parent outpoint: %w", errRGB11ProjectionEvidence(parseErr))
		}
		producerTxID := parsed.Hash.String()
		rawTx, rawErr := evidence.GetRawTx(producerTxID)
		if rawErr != nil {
			return fmt.Errorf("read prepared RGB11 parent carrier transaction: %w", errRGB11ProjectionEvidence(rawErr))
		}
		var producer wire.MsgTx
		reader := bytes.NewReader(rawTx)
		if err := producer.Deserialize(reader); err != nil || reader.Len() != 0 || producer.TxHash().String() != producerTxID ||
			uint64(parsed.Index) >= uint64(len(producer.TxOut)) {
			return fmt.Errorf("prepared RGB11 parent carrier transaction is invalid: %w", errRGB11ProjectionEvidence(err))
		}
		producerStatus, producerErr := evidence.GetTxStatus(producerTxID)
		if producerErr != nil || !validRGB11ObservedTxStatus(producerStatus, producerTxID) ||
			!producerStatus.Confirmed || producerStatus.Confirmations <= 0 || producerStatus.InMempool {
			return fmt.Errorf("prepared RGB11 parent carrier is not confirmed: %w", errRGB11ProjectionEvidence(producerErr))
		}
		witnessStatus, witnessErr := evidence.GetTxStatus(matched.Allocation.WitnessTxID)
		if witnessErr != nil || !validRGB11ObservedTxStatus(witnessStatus, matched.Allocation.WitnessTxID) ||
			!witnessStatus.Confirmed || witnessStatus.Confirmations <= 0 || witnessStatus.InMempool {
			return fmt.Errorf("prepared RGB11 parent assignment witness is not confirmed: %w", errRGB11ProjectionEvidence(witnessErr))
		}

		spend, spendErr := evidence.GetOutspend(outpoint)
		if spendErr != nil || spend == nil {
			return fmt.Errorf("read prepared RGB11 parent spend: %w", errRGB11ProjectionEvidence(spendErr))
		}
		carrierOutput := producer.TxOut[parsed.Index]
		if !spend.Spent {
			if spend.SpendingTx != "" {
				return fmt.Errorf("prepared RGB11 parent has contradictory unspent evidence")
			}
			utxo, utxoErr := evidence.GetUTXO(outpoint)
			if utxoErr != nil || utxo == nil || utxo.OutPoint != outpoint || utxo.Confirmations <= 0 ||
				utxo.Value != carrierOutput.Value || !bytes.Equal(utxo.PkScript, carrierOutput.PkScript) {
				return fmt.Errorf("prepared RGB11 parent is not a positively verified UTXO: %w", errRGB11ProjectionEvidence(utxoErr))
			}
			return nil
		}

		contractID, idErr := rgb11wallet.RGB11ContractIDHex(row.ContractID)
		if idErr != nil {
			return idErr
		}
		parentInput := rgb11ProofIndexKey(contractID, row.InputOperationID,
			row.AssignmentType, row.AssignmentIndex)
		consumerRows := consumersByInput[parentInput]
		spenderID, consumerOperation := "", ""
		var spenderState uint8
		spenderHashes := make(map[string]struct{})
		spenderKnown := spend.SpendingTx != "" && spend.SpendingTx != "unknown"
		for _, consumer := range consumerRows {
			// Only a mined edge may identify a spender the outspend lookup
			// did not name. A mempool edge must match its exact reported txid.
			if spenderKnown && consumer.WitnessTxID != spend.SpendingTx {
				continue
			}
			if consumer.WitnessState != uint8(coreconsignment.WitnessMined) &&
				(!spenderKnown || consumer.WitnessState != uint8(coreconsignment.WitnessTentative)) {
				continue
			}
			if consumer.WitnessTxID == "" || consumer.ConsumerOperationID == "" ||
				row.ContractID != consumer.ContractID {
				return fmt.Errorf("prepared RGB11 parent has an incomplete consumer edge")
			}
			if spenderID != "" && (spenderID != consumer.WitnessTxID || consumerOperation != consumer.ConsumerOperationID ||
				spenderState != consumer.WitnessState) {
				return fmt.Errorf("prepared RGB11 parent has ambiguous consumers")
			}
			spenderID, consumerOperation, spenderState = consumer.WitnessTxID, consumer.ConsumerOperationID, consumer.WitnessState
			spenderHashes[consumer.ConsignmentHash] = struct{}{}
		}
		if spenderID == "" {
			return fmt.Errorf("prepared RGB11 parent spend has no verified core consumer")
		}
		confirmed := spenderState == uint8(coreconsignment.WitnessMined)
		if _, verified := verifyRGB11ObservedSpend(evidence, outpoint, spenderID, confirmed); !verified {
			return fmt.Errorf("prepared RGB11 parent consumer has no matching raw witness")
		}
		for hash := range spenderHashes {
			history, historyErr := validateHistoricalConsignment(hash)
			if historyErr != nil {
				return fmt.Errorf("validate prepared RGB11 parent consumer history: %w", historyErr)
			}
			if history.MaterialReceipt == nil || row.ContractID != history.MaterialReceipt.ContractID {
				return fmt.Errorf("prepared RGB11 parent consumer contract mismatch: %w", ErrRGB11Inconsistent)
			}
		}
		return nil
	}

	proofStates := make(map[string]*rgb11RecoveryProofCandidate, len(proofs))
	orderedProofs := append([]*rgb11wallet.AllocationProof(nil), proofs...)
	checkProof := func(proof *rgb11wallet.AllocationProof) (*rgb11RecoveryProofCandidate, error) {
		if err := validateStoredProof(proof); err != nil {
			return nil, err
		}
		output := outputs[proof.OutPoint]
		if output == nil || !rgb11ProofMatchesValidatedAllocation(proof, receipts[proof.ConsignmentHash], output) {
			return nil, fmt.Errorf("RGB11 proof %s does not match its stored allocation", proof.OutPoint)
		}
		producerTxID, txidErr := rgb11RecoveryProofOutpoint(proof)
		if txidErr != nil {
			return nil, txidErr
		}
		_, sharedOutspend := evidence.outspends[proof.OutPoint]
		_, sharedStatus := evidence.statuses[producerTxID]
		deferDisplaced := func(spendErr error) (*rgb11RecoveryProofCandidate, error) {
			adapter := p.scopeStates.evidence
			if adapter == nil {
				return nil, nil
			}
			displaced, reappeared, err := adapter.displacedRGB(p, proof)
			if err != nil || !displaced {
				return nil, err
			}
			if branch != nil {
				return nil, errL1BranchRecoveryInProgress
			}
			pinSpliceBranch = forced && p.accountManagementOwner().IsServerMode()
			state := "valid" // immutable proof, currently unverified/pending
			if proof.Status == "orphaned" && proof.Confirmations == 0 {
				state = "orphaned" // unavailable already; this error proves nothing new
			} else if !reappeared && bitcoinOutputIsAbsent(spendErr) && evidence.spliceTxAbsent(producerTxID) {
				state = "orphaned"
			}
			if !sharedOutspend {
				delete(evidence.outspends, proof.OutPoint)
			}
			if !sharedStatus {
				delete(evidence.statuses, producerTxID)
			}
			// Revocation of the old anchor withholds this exact receipt; it
			// does not prove a spend, release custody, or stop another scope.
			return &rgb11RecoveryProofCandidate{proof: proof, producerTxID: producerTxID,
				currentStatus: state, activeOperation: activeInputs[proof.OutPoint]}, nil
		}
		outspend, spendErr := evidence.GetOutspend(proof.OutPoint)
		if spendErr != nil || outspend == nil {
			// A dropped send takes its unconfirmed change with it. Keep the
			// signed journal and its leases; the change cannot be credited.
			if bitcoinOutputIsAbsent(spendErr) && slices.ContainsFunc(journals, func(row *rgb11wallet.PendingTransfer) bool {
				return row.State.WitnessTxID == producerTxID && rgb11ChainPendingSend(&row.State) &&
					proof.Confirmations < max(1, int64(row.State.MinConfirmations)) &&
					rgb11PendingHasWitness(row) && rgb11ChangeProof(row, proof)
			}) && evidence.spliceTxAbsent(producerTxID) {
				return &rgb11RecoveryProofCandidate{proof: proof, producerTxID: producerTxID, currentStatus: "orphaned"}, nil
			}
			if held, err := deferDisplaced(spendErr); held != nil || err != nil {
				return held, err
			}
			return nil, fmt.Errorf("read RGB11 allocation spend %s: %w", proof.OutPoint, errRGB11ProjectionEvidence(spendErr))
		}
		status, statusErr := evidence.GetTxStatus(producerTxID)
		if statusErr != nil || !validRGB11ObservedTxStatus(status, producerTxID) {
			if held, err := deferDisplaced(nil); held != nil || err != nil {
				return held, err
			}
			return nil, fmt.Errorf("read RGB11 allocation producer %s status: %w", producerTxID, errRGB11ProjectionEvidence(statusErr))
		}
		if !status.Confirmed && !status.InMempool {
			if held, err := deferDisplaced(nil); held != nil || err != nil {
				return held, err
			}
		}
		state := &rgb11RecoveryProofCandidate{
			proof: proof, producerTxID: producerTxID, producerStatus: status,
			activeOperation: activeInputs[proof.OutPoint], outspend: outspend,
		}
		if status.Confirmed || status.InMempool {
			// Authenticate the immutable full Opout against core-validated history.
			// A sibling terminal in this old object may since have been spent;
			// current ownership is determined below from this exact carrier.
			history, historyErr := validateHistoricalConsignment(proof.ConsignmentHash)
			if historyErr != nil {
				return nil, fmt.Errorf("validate RGB11 allocation history %s: %w",
					proof.OutPoint, historyErr)
			}
			stored := receipts[proof.ConsignmentHash]
			if history == nil || history.MaterialReceipt == nil || stored == nil ||
				!rgb11ProofMatchesHistoricalReceipt(proof, stored, output, history) ||
				!sameRGB11ValidationReceiptIdentity(stored, history.MaterialReceipt) {
				return nil, fmt.Errorf("RGB11 proof %s does not match core-validated full Opout history: %w",
					proof.OutPoint, rgb11wallet.ErrInvalidProof)
			}
			authenticated, authErr := rgb11wallet.SelectHistoricalValidationReceipt(history, stored, nil)
			if authErr != nil || authenticated == nil {
				return nil, fmt.Errorf("authenticate RGB11 receipt against core history: %w",
					rgb11wallet.ErrValidationReceipt)
			}
			storedHash, storedHashErr := stored.Hash()
			authenticatedHash, authenticatedHashErr := authenticated.Hash()
			if storedHashErr != nil || authenticatedHashErr != nil ||
				storedHash != authenticatedHash || proof.ValidationHash != storedHash {
				return nil, rgb11wallet.ErrValidationReceipt
			}
			if err := validateRawCarrier(proof, output, producerTxID, nil, status); err != nil {
				if errors.Is(err, errSpliceRemineUnverified) {
					// We know the original receipt, but an indexer may
					// see another block before the wallet accepts it.
					// Retain custody and pending display, never credit it.
					state.currentStatus = "valid"
					if proof.Status == "orphaned" {
						state.currentStatus = "orphaned"
					}
					pinSpliceBranch = forced && p.accountManagementOwner().IsServerMode() || branch != nil
					state.producerStatus, state.outspend = nil, nil
					return state, nil
				}
				return nil, err
			}
			signed := signedInputs[proof.OutPoint]
			if outspend.Spent {
				if branch != nil && !activeInputs[proof.OutPoint] {
					// A local signed transaction is an independent binding. The
					// outspend API only says whether the seal is still live.
					consumer, err := branch.bindings.consumer(evidence, proof)
					if err != nil {
						return nil, err
					}
					if consumer != nil {
						if err := branch.checkBlock(consumer); err != nil {
							return nil, err
						}
						state.currentStatus, state.confirmations = "spending", proof.Confirmations
						state.bitcoinSpentAt = l1CarrierPoint{Height: consumer.BlockHeight, Hash: consumer.BlockHash}
						branch.spends[proof.OutPoint] = consumer
						return state, nil
					}
				}
				spenderID := outspend.SpendingTx
				rows := consumersByInput[rgb11ProofIndexKey(
					proofContractIDs[proof], proof.OperationID, proof.AssignmentType, proof.AssignmentIndex)]
				if spenderID == "" || spenderID == "unknown" {
					candidateWitness, candidateOperation := "", ""
					for _, row := range rows {
						if row.WitnessState != uint8(coreconsignment.WitnessMined) {
							continue
						}
						if row.WitnessTxID == "" || row.ConsumerOperationID == "" ||
							stored.ContractID != row.ContractID {
							return nil, fmt.Errorf("RGB11 allocation %s has an incomplete core consumer edge", proof.OutPoint)
						}
						if candidateWitness != "" && (candidateWitness != row.WitnessTxID ||
							candidateOperation != row.ConsumerOperationID) {
							return nil, fmt.Errorf("RGB11 allocation %s has ambiguous confirmed core consumers", proof.OutPoint)
						}
						candidateWitness, candidateOperation = row.WitnessTxID, row.ConsumerOperationID
					}
					if candidateWitness == "" {
						// A settled send still requires its confirmed consumer.
						for _, transfer := range transfers {
							if transfer.Direction == "send" && transfer.Status == "settled" &&
								containsString(transfer.InputOutPoints, proof.OutPoint) {
								return nil, fmt.Errorf("RGB11 allocation %s has an %w", proof.OutPoint, errRGB11SpenderUnknown)
							}
						}
						// Spent excludes the carrier from selection, even when the
						// indexer cannot name the spender. It may be a mempool spend.
						// Keep the proof and pending lock without confirming a spend.
						state.currentStatus = "spending"
						if proof.Status == "spending" {
							// A partial replay can exclude the successor. Its absence
							// says nothing about the saved producer depth.
							state.confirmations = proof.Confirmations
						}
						return state, nil
					}
					if _, verified := verifyRGB11ExpectedSpend(evidence, proof.OutPoint, candidateWitness); !verified {
						return nil, fmt.Errorf("RGB11 allocation %s has no confirmed raw consumer for its exact Opout", proof.OutPoint)
					}
					spenderID = candidateWitness
				}
				if signed != nil {
					if spenderID != signed.txid {
						return nil, fmt.Errorf("RGB11 carrier %s spent by a different transaction", proof.OutPoint)
					}
					raw, err := evidence.GetRawTx(spenderID)
					if err != nil || !bytes.Equal(raw, signed.bitcoin) {
						return nil, fmt.Errorf("RGB11 carrier %s signed transaction mismatch: %w", proof.OutPoint, errRGB11ProjectionEvidence(err))
					}
				}
				spenderStatus, spenderErr := evidence.GetTxStatus(spenderID)
				if spenderErr != nil || spenderStatus == nil || spenderStatus.TxID != spenderID ||
					(!spenderStatus.Confirmed && !spenderStatus.InMempool) ||
					(spenderStatus.Confirmed && (spenderStatus.Confirmations <= 0 || spenderStatus.InMempool)) ||
					(!spenderStatus.Confirmed && spenderStatus.Confirmations != 0) {
					return nil, fmt.Errorf("RGB11 allocation %s spender is not current: %w", proof.OutPoint,
						errRGB11ProjectionEvidence(spenderErr))
				}
				if branch != nil && spenderStatus.Confirmed {
					if err := branch.checkBlock(spenderStatus); err != nil {
						return nil, err
					}
				}
				if spenderStatus.Confirmed && !status.Confirmed {
					return nil, fmt.Errorf("%w: RGB11 producer %s (%s) is unconfirmed but its spender %s is confirmed",
						ErrRGB11Inconsistent, producerTxID, proof.OutPoint, spenderID)
				}
				if (outspend.SpendingTx == "" || outspend.SpendingTx == "unknown") &&
					(!spenderStatus.Confirmed || spenderStatus.Confirmations <= 0 || spenderStatus.InMempool) {
					return nil, fmt.Errorf("RGB11 allocation %s inferred spender is not confirmed", proof.OutPoint)
				}
				consumerOperation := ""
				hashes := make(map[string]bool)
				for _, row := range rows {
					if row.WitnessTxID != spenderID {
						continue
					}
					if row.ConsumerOperationID == "" || stored.ContractID != row.ContractID {
						return nil, fmt.Errorf("RGB11 allocation %s consumer contract or operation mismatch", proof.OutPoint)
					}
					if consumerOperation != "" && consumerOperation != row.ConsumerOperationID {
						return nil, fmt.Errorf("RGB11 allocation %s has competing consumers in one spender", proof.OutPoint)
					}
					consumerOperation = row.ConsumerOperationID
					hashes[row.ConsignmentHash] = true
				}
				if signed != nil && !hashes[rgb11ObjectHash(signed.history)] {
					return nil, fmt.Errorf("RGB11 carrier %s has no validated signed consumer", proof.OutPoint)
				}
				if consumerOperation == "" || len(hashes) == 0 {
					if !spenderStatus.Confirmed {
						return nil, &rgb11MempoolSpend{point: proof.OutPoint, spender: spenderID}
					}
					if _, verified := verifyRGB11ExpectedSpend(evidence, proof.OutPoint, spenderID); !verified {
						return nil, fmt.Errorf("RGB11 allocation %s has no exact confirmed raw spender", proof.OutPoint)
					}
					// This is unavailable ownership, not proof of irreversible burn.
					if spenderStatus.BlockHeight <= expectedTip.Height {
						state.bitcoinSpentAt = l1CarrierPoint{Height: spenderStatus.BlockHeight, Hash: spenderStatus.BlockHash}
					}
					state.currentStatus, state.confirmations = "inconsistent", status.Confirmations
					return state, nil
				}
				for hash := range hashes {
					history, err := validateHistoricalConsignment(hash)
					if err != nil {
						return nil, fmt.Errorf("validate RGB11 allocation consumer %s: %w", hash,
							err)
					}
					if history.MaterialReceipt == nil || stored.ContractID != history.MaterialReceipt.ContractID {
						return nil, fmt.Errorf("RGB11 allocation consumer %s contract mismatch: %w", hash,
							ErrRGB11Inconsistent)
					}
				}
				state.currentStatus = "spending"
				state.confirmations = status.Confirmations
				state.outspend = outspend
				if outspend.SpendingTx != spenderID {
					resolvedSpend := *outspend
					resolvedSpend.SpendingTx = spenderID
					state.outspend = &resolvedSpend
				}
			} else {
				if outspend.SpendingTx != "" {
					return nil, fmt.Errorf("RGB11 allocation %s has contradictory unspent evidence", proof.OutPoint)
				}
				allocation := rgb11ValidatedAllocationForProof(proof, history.MaterialReceipt, output)
				if allocation == nil {
					return nil, rgb11wallet.ErrInvalidProof
				}
				// Require a positive current UTXO even for an observed mempool
				// producer, as the previous current-validation path did.
				utxo, utxoErr := evidence.GetUTXO(proof.OutPoint)
				if utxoErr != nil || utxo == nil || utxo.OutPoint != proof.OutPoint ||
					(status.Confirmed && utxo.Confirmations <= 0) {
					return nil, fmt.Errorf("verify unspent RGB11 allocation %s: %w", proof.OutPoint,
						errRGB11ProjectionEvidence(utxoErr))
				}
				if err := validateCarrier(proof, output, utxo); err != nil {
					return nil, err
				}
				if status.Confirmed && utxo.Confirmations > 0 {
					// The same outpoint already matched the raw vout, the
					// authenticated allocation and the current unspent output.
					state.carrierValue = utxo.Value
				}
				// The carrier producer and RGB assignment witness differ for
				// graph blind seals. Carrier evidence above proves the Bitcoin
				// outpoint; only the core-validated witness for this exact Opout
				// controls confirmation depth and spendability.
				assignmentTxID := allocation.WitnessTxID
				assignmentStatus := status
				if assignmentTxID == "" {
					assignmentTxID = producerTxID
				}
				state.assignmentTxID = assignmentTxID
				if assignmentTxID != producerTxID {
					assignmentStatus, statusErr = evidence.GetTxStatus(assignmentTxID)
					if statusErr != nil || !validRGB11ObservedTxStatus(assignmentStatus, assignmentTxID) ||
						(!assignmentStatus.Confirmed && !assignmentStatus.InMempool) {
						return nil, fmt.Errorf("read RGB11 assignment witness %s status: %w", assignmentTxID,
							errRGB11ProjectionEvidence(statusErr))
					}
				}
				state.currentStatus = "valid"
				state.confirmations = 0
				if assignmentStatus.Confirmed {
					if branch != nil {
						if err := branch.checkBlock(assignmentStatus); err != nil {
							return nil, err
						}
					}
					state.confirmations = assignmentStatus.Confirmations
					required := requirements[proof.OutPoint]
					if required < 1 {
						required = 1
					}
					if assignmentStatus.Confirmations >= required {
						state.currentStatus = "settled"
					}
				}
				// A valid signature can be broadcast again after mempool eviction.
				if signed != nil {
					state.currentStatus = "spending"
				}
			}
		} else {
			if outspend.Spent || outspend.SpendingTx != "" {
				return nil, fmt.Errorf("RGB11 allocation %s has a spender but its producer is absent", proof.OutPoint)
			}
			prepared, validationErr := validatePreparedHistory(proof.ConsignmentHash)
			var preparedReceipt *rgb11wallet.ValidationReceipt
			if prepared != nil {
				stored := receipts[proof.ConsignmentHash]
				if stored == nil || stored.ContractID != prepared.ContractID {
					return nil, fmt.Errorf("RGB11 prepared proof %s has no canonical stored contract identity: %w",
						proof.OutPoint, rgb11wallet.ErrValidationReceipt)
				}
				preparedReceipt = &rgb11wallet.ValidationReceipt{
					ContractID: stored.ContractID, Allocations: prepared.Allocations,
				}
			}
			preparedAllocations := 0
			preparedWitnessMatches := false
			preparedProofMatches := false
			if prepared != nil {
				preparedAllocations = len(prepared.Allocations)
				preparedWitnessMatches = containsString(prepared.WitnessTxIDs, producerTxID)
				preparedProofMatches = rgb11ProofMatchesValidatedAllocation(proof, preparedReceipt, output)
			}
			if validationErr != nil || prepared == nil ||
				!preparedWitnessMatches || !preparedProofMatches {
				return nil, fmt.Errorf("RGB11 allocation %s is absent without a matching prepared proof (historyErr=%v, witness=%v, allocations=%d): %w",
					proof.OutPoint, validationErr, preparedWitnessMatches, preparedAllocations,
					rgb11wallet.ErrInvalidProof)
			}
			preparedOutput := prepared.Outputs[proof.OutPoint]
			if preparedOutput == nil {
				return nil, fmt.Errorf("RGB11 allocation %s prepared output is missing", proof.OutPoint)
			}
			if err := validateRawCarrier(proof, output, producerTxID, preparedOutput, nil); err != nil {
				return nil, err
			}
			state.currentStatus = "orphaned"
			state.prepared = true
		}
		return state, nil
	}
	for _, proof := range orderedProofs {
		state, err := checkProof(proof)
		if err != nil {
			return nil, rgb11SettlementUncertainty(ctx, settlement, &rgb11CarrierFault{fault: rgb11wallet.ProofFault{OutPoint: proof.OutPoint, AssetName: proof.AssetName, Cause: err}})
		}
		proofStates[proof.OutPoint+"|"+proof.AssetName.String()] = state
	}

	// An absent transition output is orphaned only when core validates its
	// embedded prepared branch and every exact parent Opout has positive current
	// unspent or verified replacement-consumer evidence above. An absent issuance has no
	// such parent evidence and remains unknown.
	checkParents := func(state *rgb11RecoveryProofCandidate) error {
		if !state.prepared {
			return nil
		}
		proof := state.proof
		prepared := preparedHistories[proof.ConsignmentHash]
		if prepared == nil {
			return fmt.Errorf("absent RGB11 producer %s has no prepared history report", proof.OperationID)
		}
		var parentRows []rgb11wallet.ValidatedConsumer
		for _, row := range prepared.Consumers {
			if row.ConsumerOperationID == proof.OperationID && row.WitnessTxID == state.producerTxID &&
				row.WitnessState == uint8(coreconsignment.WitnessPrepared) {
				parentRows = append(parentRows, row)
			}
		}
		if len(parentRows) == 0 {
			return fmt.Errorf("absent RGB11 transition %s has no bound parent inputs", proof.OperationID)
		}
		for _, row := range parentRows {
			contractID, keyErr := rgb11wallet.RGB11ContractIDHex(row.ContractID)
			if keyErr != nil {
				return keyErr
			}
			parentKey := rgb11ProofIndexKey(contractID, row.InputOperationID,
				row.AssignmentType, row.AssignmentIndex)
			parent := proofsByIdentity[parentKey]
			if parent == nil {
				if err := validateForeignPreparedParent(row, prepared); err != nil {
					return fmt.Errorf("absent RGB11 transition %s foreign parent %s is not positively verified: %w",
						proof.OperationID, parentKey, err)
				}
				continue
			}
			parentState := proofStates[parent.OutPoint+"|"+parent.AssetName.String()]
			if parentState == nil {
				return fmt.Errorf("absent RGB11 transition %s has an unverified parent %s", proof.OperationID, parent.OutPoint)
			}
			confirmedUnspent := (parentState.currentStatus == "valid" || parentState.currentStatus == "settled") &&
				parentState.producerStatus != nil && parentState.producerStatus.Confirmed &&
				parentState.outspend != nil && !parentState.outspend.Spent && parentState.outspend.SpendingTx == ""
			validatedReplacement := parentState.currentStatus == "spending" &&
				parentState.outspend != nil && parentState.outspend.Spent && parentState.outspend.SpendingTx != ""
			quarantinedParent := parentState.currentStatus == "inconsistent" &&
				parentState.outspend != nil && parentState.outspend.Spent && parentState.outspend.SpendingTx != ""
			// Every prepared parent's own bound parents are checked in this loop;
			// core full-Opout validation above authenticates the dependency edges.
			if !confirmedUnspent && !validatedReplacement && !quarantinedParent && !parentState.prepared {
				return fmt.Errorf("absent RGB11 transition %s lacks positive parent chain evidence for %s",
					proof.OperationID, parent.OutPoint)
			}
		}
		return nil
	}
	for _, state := range proofStates {
		if err := checkParents(state); err != nil {
			return nil, &rgb11CarrierFault{fault: rgb11wallet.ProofFault{OutPoint: state.proof.OutPoint, AssetName: state.proof.AssetName, Cause: err}}
		}
	}

	// Only authenticated selected import supplies faults. A cached "spending"
	// projection, an unconfirmed edge, or a different confirmed spender cannot
	// release a previous quarantine. Use this pass's validated full Opout,
	// mined consumer graph and exact Bitcoin input, under the same evidence
	// tracker that rechecks live outspends/statuses and tip before commit.
	for _, f := range faults {
		cause, ok := f.Cause.(*rgb11MempoolSpend)
		state := proofStates[f.OutPoint+"|"+f.AssetName.String()]
		if !ok || cause == nil || cause.point != f.OutPoint || state == nil || state.currentStatus != "spending" ||
			state.outspend == nil || !state.outspend.Spent || state.outspend.SpendingTx != cause.spender {
			return nil, rgb11BackupFaults(faults)
		}
		proof := state.proof
		key := rgb11ProofIndexKey(proofContractIDs[proof], proof.OperationID,
			proof.AssignmentType, proof.AssignmentIndex)
		mined := false
		for _, edge := range consumersByInput[key] {
			if edge.WitnessTxID == cause.spender && edge.WitnessState == uint8(coreconsignment.WitnessMined) {
				mined = true
				break
			}
		}
		if !mined {
			return nil, rgb11BackupFaults(faults)
		}
		if _, verified := verifyRGB11ExpectedSpend(evidence, f.OutPoint, cause.spender); !verified {
			return nil, rgb11BackupFaults(faults)
		}
	}

	// Reconcile only journals bound to the prepared owned successors just
	// verified above. Missing-successor/full-send recovery retains the settled
	// guards below; Bitcoin input absence alone cannot authorize RGB rollback.
	pendings, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(projectionRecords)
	if err != nil {
		return nil, err
	}
	for _, pending := range pendings {
		if work != nil && !work.transfers[pending.State.TransferID] {
			continue
		}
		if pending.State.Direction != "send" ||
			(pending.State.Status != "settled" && pending.State.Status != "orphaned") {
			continue
		}
		bound := false
		for _, proofState := range proofStates {
			if proofState.prepared && proofState.producerTxID == pending.State.WitnessTxID &&
				pending.HasLocalObject(proofState.proof.ConsignmentHash) &&
				containsString(pending.State.OutputOutPoints, proofState.proof.OutPoint) &&
				containsString(rgb11PendingChangeOutpoints(pending), proofState.proof.OutPoint) {
				bound = true
				break
			}
		}
		if !bound {
			continue
		}
		if err := verifyRGB11OrphanedJournalInputs(ctx, evidence, pending); err != nil {
			return nil, err
		}
		if pending.State.Status == "orphaned" {
			continue
		}
		// Match refresh's terminal orphaned state, not pending: restored inputs
		// must no longer be reserved for an absent previously-settled witness.
		pending.State.Status = "orphaned"
		projectionRecords, err = rgb11wallet.UpsertProjectionSnapshotPending(projectionRecords, pending)
		if err != nil {
			return nil, err
		}
	}
	// The precommit own-witness check must observe these same journal updates.
	// Both settled and orphaned exclude activeInputs and have identical output
	// confirmation requirements, so those earlier derived maps remain valid.
	transfers, err = rgb11wallet.TransfersFromProjectionSnapshot(projectionRecords)
	if err != nil {
		return nil, err
	}

	updates := make([]rgb11wallet.SnapshotProofUpdate, 0, len(proofs))
	lockReasons := make(map[string]string, len(proofs))
	var carrierValues map[string]int64
	confirmedSpends := make(map[string]int64)
	spendBlocks := make(map[string]l1CarrierPoint)
	clientSpends := make(map[string]l1CarrierPoint)
	settledWitnesses := make(map[string]*rgb11wallet.PendingTransfer)
	if !p.accountManagementOwner().IsServerMode() {
		for _, journal := range journals {
			settledWitnesses[journal.State.TransferID] = journal
		}
		for _, state := range transfers {
			journal := settledWitnesses[state.TransferID]
			status := evidence.statuses[state.WitnessTxID]
			if journal == nil || state.Direction != "send" || state.Status != "settled" ||
				status == nil || !status.Confirmed || status.InMempool || status.Confirmations <= 0 ||
				status.BlockHeight <= 0 || status.BlockHeight > expectedTip.Height ||
				len(journal.SignedTx) == 0 || !bytes.Equal(evidence.rawTxs[state.WitnessTxID], journal.SignedTx) {
				continue
			}
			block := l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}
			if block.valid() {
				for _, point := range state.InputOutPoints {
					clientSpends[point] = block
				}
			}
		}
	}
	ownSpendCarriers := make(map[string]bool)
	for _, proof := range proofs {
		state := proofStates[proof.OutPoint+"|"+proof.AssetName.String()]
		if state == nil {
			return nil, rgb11wallet.ErrInvalidProof
		}
		// More depth alone on the common chain does not change a settled
		// allocation or retire it again. Still apply any loss of depth.
		if branch == nil || state.currentStatus != proof.Status || state.confirmations < proof.Confirmations ||
			proof.Status != "spending" && !rgb11ProofIsAvailable(proof, requirements) {
			updates = append(updates, rgb11wallet.SnapshotProofUpdate{
				OutPoint: proof.OutPoint, AssetName: proof.AssetName,
				Status: state.currentStatus, Confirmations: state.confirmations,
			})
		}
		if state.bitcoinSpentAt.Height > 0 && !state.activeOperation {
			if branch != nil && branch.spends[proof.OutPoint] != nil {
				clientSpends[proof.OutPoint] = state.bitcoinSpentAt
			}
			confirmedSpends[proof.OutPoint] = state.bitcoinSpentAt.Height
			spendBlocks[proof.OutPoint] = state.bitcoinSpentAt
			ownSpendCarriers[proof.OutPoint] = p.ownsRGB11DamagedCarrier(proof.CarrierBinding)
			continue
		}
		if state.currentStatus == "spending" && !state.activeOperation && state.outspend != nil {
			if spentBy := evidence.statuses[state.outspend.SpendingTx]; spentBy != nil && spentBy.Confirmed && spentBy.BlockHeight > 0 {
				confirmedSpends[proof.OutPoint] = spentBy.BlockHeight
				spendBlocks[proof.OutPoint] = l1CarrierPoint{Height: spentBy.BlockHeight, Hash: spentBy.BlockHash}
				ownSpendCarriers[proof.OutPoint] = p.ownsRGB11DamagedCarrier(proof.CarrierBinding)
				if splice := evidence.spliceIn; splice != nil && state.outspend.SpendingTx == splice.txid &&
					splice.sources[proof.OutPoint] == proof.AssetName && ownSpendCarriers[proof.OutPoint] &&
					txscript.IsPayToTaproot(proof.CarrierBinding.ActualPkScript) {
					clientSpends[proof.OutPoint] = spendBlocks[proof.OutPoint]
				}
				continue
			}
		}
		reason := sdkcommon.UtxoLockRGBPending
		current := *proof
		current.Status = state.currentStatus
		current.Confirmations = state.confirmations
		if !state.activeOperation && rgb11ProofIsAvailable(&current, requirements) {
			reason = sdkcommon.UtxoLockRGB
			if state.carrierValue > 0 {
				if carrierValues == nil {
					carrierValues = make(map[string]int64)
				}
				carrierValues[proof.OutPoint] = state.carrierValue
			}
		}
		if previous := lockReasons[proof.OutPoint]; previous == sdkcommon.UtxoLockRGBPending {
			continue
		}
		lockReasons[proof.OutPoint] = reason
	}
	for outpoint := range activeInputs {
		if work != nil && !work.points[outpoint] {
			continue
		}
		lockReasons[outpoint] = sdkcommon.UtxoLockRGBPending
	}
	updatedRecords, err := rgb11wallet.UpdateProjectionSnapshotProofs(projectionRecords, updates)
	if err != nil {
		return nil, err
	}
	// A witness receive can already be confirmed on acceptance. Publish
	// its lifecycle with the verified assignment, before this output can
	// become an input of a separate transaction (including a splice).
	if work != nil {
		for _, transfer := range transfers {
			if transfer.Direction != "receive" || transfer.Status != "pending" ||
				!work.transfers[transfer.TransferID] || len(transfer.OutputOutPoints) != 1 {
				continue
			}
			key := transfer.OutputOutPoints[0] + "|" + transfer.Asset.Name.String()
			state := proofStates[key]
			if state == nil || state.currentStatus != "settled" || state.proof.ConsignmentHash != transfer.ConsignmentHash ||
				state.assignmentTxID != transfer.WitnessTxID || state.confirmations < max(1, int64(transfer.MinConfirmations)) {
				continue
			}
			transfer.Status = "settled"
			updatedRecords, err = rgb11wallet.UpsertLocalTransfer(updatedRecords, transfer)
			if err != nil {
				return nil, err
			}
		}
	}
	resolved := *snapshot
	resolved.ProjectionRecords = updatedRecords
	tickerInfos, err := p.tickerInfosFromRGB11Snapshot(&resolved)
	if err != nil {
		return nil, err
	}
	namingEvidence := p.evidence
	if firstImport || evidence.pairedTx {
		namingEvidence = evidence
	}
	for index, info := range tickerInfos {
		var ext rgb11wallet.TickerExt
		if err := json.Unmarshal(info.Content, &ext); err != nil {
			return nil, err
		}
		info, err = p.withRGB11NamingOriginWithEvidence(info, objects[ext.ContractHash], namingEvidence)
		if err != nil {
			return nil, err
		}
		tickerInfos[index] = info
	}
	checkTip := func() error {
		tip, err := evidence.GetTip()
		if err != nil || tip == nil {
			return errRGB11ProjectionEvidence(err)
		}
		if err := checkRGB11RecoveryAnchor(ctx, evidence.BitcoinEvidenceProvider, *tip); err != nil {
			return err
		}
		if *tip == expectedTip {
			return nil
		}
		if _, refresh := ctx.(rgb11RefreshContext); refresh && tip.Height > expectedTip.Height && tip.BlockHash != "" {
			if provider, ok := evidence.BitcoinEvidenceProvider.(*indexerBitcoinEvidenceProvider); ok && provider.canonicalRGB11Tip(expectedTip) {
				Log.Debugf("RGB11 refresh rebuilding after canonical Bitcoin extension %d -> %d", expectedTip.Height, tip.Height)
				return errRGB11TipAdvanced
			}
		}
		return ErrRGB11Inconsistent
	}
	if err := checkTip(); err != nil {
		return nil, rgb11SettlementUncertainty(ctx, settlement, fmt.Errorf("RGB11 chain tip changed while building projection: %w", err))
	}
	if settlement != nil {
		journals, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(resolved.ProjectionRecords)
		if err != nil {
			return nil, err
		}
		found := false
		for _, pending := range journals {
			if pending.State.TransferID == settlement.transferID && pending.State.WitnessTxID == settlement.txid &&
				pending.State.Status == "settled" && bytes.Equal(pending.SignedTx, settlement.raw) {
				found = true
				break
			}
		}
		if !found {
			return nil, rgb11ManualConflict("", "", "")
		}
	}
	var publication *rgb11CarrierPublication
	if publicationView != nil && len(lockReasons) != 0 && len(proofs) != 0 {
		// Only a real projected RGB carrier needs this shared consumption
		// baseline. Invoice-only reservations and empty imports are not it.
		publication, err = newRGB11CarrierPublication(publicationView, before)
		if err != nil {
			return nil, err
		}
	}

	return &rgb11ResolvedRecoveryProjection{
		observedTx: evidence.statuses, snapshot: &resolved, lockReasons: lockReasons, carrierValues: carrierValues,
		confirmedSpends: confirmedSpends, tickerInfos: tickerInfos, publication: publication,
		spendBlocks: spendBlocks, clientSpends: clientSpends, spendObservation: l1CarrierPoint{Height: expectedTip.Height, Hash: expectedTip.BlockHash}, recoveryEpoch: epoch,
		ownSpendCarriers: ownSpendCarriers, receiptUpdates: receiptUpdates, pinSpliceBranch: pinSpliceBranch,
		checkEvidence: func() error {
			// A different RGB consumer can prove a carrier spent without proving
			// this journal's fee inputs spent. Retire its owner only while its own
			// signed witness still meets the settlement confirmation requirement.
			for _, state := range transfers {
				if work != nil && !work.transfers[state.TransferID] {
					continue
				}
				if !rgb11TransferHasExpectedSpend(state) || state.Status != "settled" {
					continue
				}
				status, err := evidence.GetTxStatus(state.WitnessTxID)
				required := int64(state.MinConfirmations)
				if required < 1 {
					required = 1
				}
				if err != nil || !validRGB11ObservedTxStatus(status, state.WitnessTxID) ||
					!status.Confirmed || status.Confirmations < required {
					return rgb11SettlementUncertainty(ctx, settlement, fmt.Errorf("%w: settled RGB11 journal witness is not confirmed", ErrRGB11Inconsistent))
				}
			}
			if err := evidence.verifyStable(ctx); err != nil {
				if _, refresh := ctx.(rgb11RefreshContext); refresh {
					var changed rgb11EvidenceChange
					var advance *rgb11TxAdvance
					if errors.As(err, &advance) {
						switch tipErr := checkTip(); {
						case errors.Is(tipErr, errRGB11TipAdvanced):
							return errRGB11TipAdvanced
						case tipErr == nil && settlement == nil:
							advance.tip = expectedTip
							status := advance.status
							if status.BlockHeight <= expectedTip.Height &&
								status.Confirmations == expectedTip.Height-status.BlockHeight+1 {
								if status.BlockHeight == expectedTip.Height && status.BlockHash == expectedTip.BlockHash {
									return advance
								}
								if source, ok := evidence.BitcoinEvidenceProvider.(*indexerBitcoinEvidenceProvider); ok &&
									status.BlockHeight < expectedTip.Height && source.canonicalRGB11Tip(
									rgb11wallet.BitcoinTip{Height: status.BlockHeight, BlockHash: status.BlockHash}) {
									return advance
								}
							}
						}
						// Unverified status changes remain real errors, not retry events.
						err = rgb11EvidenceChange{fmt.Errorf("Bitcoin transaction status %s changed without confirmed ancestry", advance.status.TxID)}
					} else if errors.As(err, &changed) && errors.Is(checkTip(), errRGB11TipAdvanced) {
						return errRGB11TipAdvanced
					}
				}
				return rgb11SettlementUncertainty(ctx, settlement, fmt.Errorf("Bitcoin evidence changed while building RGB11 projection: %w", err))
			}
			if settlement != nil && (p.requireRGB11CurrentL1Branch() != nil ||
				!settlement.check(evidence.BitcoinEvidenceProvider, expectedTip)) {
				return rgb11ManualConflict("", "", "")
			}
			// The resolver's after-tip read precedes local lock-plan calculation
			// and batch staging. Recheck at the publication boundary so a block
			// transition during that interval cannot publish a mixed-generation
			// projection even when the exact UTXO/outspend/status dependencies
			// happen to remain unchanged.
			if branch != nil {
				return branch.checkTip()
			}
			if err := checkTip(); err != nil {
				return rgb11SettlementUncertainty(ctx, settlement, fmt.Errorf("RGB11 chain tip changed before projection commit: %w", err))
			}
			return nil
		},
	}, nil
}

func containsString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func errRGB11ProjectionEvidence(err error) error {
	if err != nil {
		return err
	}
	return ErrRGB11Inconsistent
}

func rgb11SnapshotInconsistentOutpoints(snapshot *RGB11WalletSnapshot) ([]string, error) {
	view, err := rgb11wallet.SplitLocalProjection(snapshot.ProjectionRecords)
	if err != nil {
		return nil, err
	}
	proofs := view.Proofs
	points := make(map[string]bool)
	for point := range view.Points {
		points[point] = true
	}
	for _, proof := range proofs {
		if proof.Status == "inconsistent" {
			points[proof.OutPoint] = true
		}
	}
	return sortedRGB11EvidenceKeys(points), nil
}
func rgb11ChangeProof(pending *rgb11wallet.PendingTransfer, proof *rgb11wallet.AllocationProof) bool {
	witness := pending.State.WitnessTxID
	if proof.Status == "spending" || proof.WitnessTxID != witness {
		return false
	}
	for _, change := range pending.LocalChanges() {
		if change.ObjectHash != proof.ConsignmentHash {
			continue
		}
		for _, seal := range change.Seals {
			if proof.OutPoint != fmt.Sprintf("%s:%d", witness, seal.Vout) {
				continue
			}
			raw, err := seal.StrictBytes()
			if err == nil && bytes.Equal(raw, proof.SealDisclosure) {
				return true
			}
		}
	}
	return false
}

// Optional bindings supplied by the wallet. A missing external record never
// identifies a Bitcoin consumer or authorizes a transfer.
type rgbAssetEvidence interface {
	transferKey(*rgb11wallet.PendingTransfer) string
	bindRGBSpends(*rgb11Manager, map[string]bool, map[string]int64, *rgbWitnessSet) ([]string, error)
	signedHistory(*rgb11Manager, string, *rgb11wallet.AllocationProof, *indexer.TxOutput) (*rgbSignedHistory, error)
	displacedRGB(*rgb11Manager, *rgb11wallet.AllocationProof) (bool, bool, error)
	checkRGBWitness(context.Context, *rgb11Manager, *rgb11wallet.AllocationProof, []byte, *rgb11wallet.BitcoinTxStatus, string, *rgbReceiptUpdates) error
}
