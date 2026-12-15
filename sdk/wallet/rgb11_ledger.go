package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// The registry mutex protects the reverse edges. Payloads (signed transactions,
// consignments, invoices and private keys) stay in the wallet database.
type rgbLedger struct {
	rows                                      map[string]rgbEdge
	byPoint, byTx, byRequest, byHash          assetOwners
	byMessage, byOwner, byWithdrawal          assetOwners
	outbound                                  map[string]bool
	active, uncertain, proxy, sends, invoices map[string]bool
	blocks                                    map[int64]rgbBlock
	locations                                 map[string]int64
	unplaced                                  map[string]bool
	spentBy                                   map[string]string
	spending                                  map[string]string // scoped proof key -> retired carrier
	privateSplices                            map[string]string // committed private splice input -> exact consumer
}
type rgbBlock struct {
	hash         string
	transactions map[string][]string
}
type rgbEdge struct {
	inputs, outputs, hashes                        []string
	tx, request, script, message, direction, owner string
	withdrawal                                     string
	min, depth                                     int64
	status                                         string
}

func newRGBLedger(records []rgb11wallet.SnapshotRecord) (*rgbLedger, error) {
	l := &rgbLedger{
		rows: make(map[string]rgbEdge), outbound: make(map[string]bool),
		byOwner: make(assetOwners), byMessage: make(assetOwners), byWithdrawal: make(assetOwners),
		byPoint: make(assetOwners), byTx: make(assetOwners), byHash: make(assetOwners), byRequest: make(assetOwners),
		active: make(map[string]bool), uncertain: make(map[string]bool), proxy: make(map[string]bool),
		sends: make(map[string]bool), invoices: make(map[string]bool),
		locations: make(map[string]int64), unplaced: make(map[string]bool),
		blocks: make(map[int64]rgbBlock), spentBy: make(map[string]string),
	}
	points := make(map[string]bool)
	for _, row := range records {
		if err := l.replace(row.Key, row.Value, points); err != nil {
			return nil, err
		}
	}
	l.updateDepth(points)
	return l, nil
}

func (l *rgbLedger) link(key string, e rgbEdge, add bool, points map[string]bool) {
	for _, group := range [][]string{e.inputs, e.outputs} {
		for _, point := range group {
			l.byPoint.set(point, key, add)
			points[point] = true
		}
	}
	if e.owner != "" {
		l.byOwner.set(e.owner, key, add)
	}
	if e.withdrawal != "" {
		l.byWithdrawal.set(e.withdrawal, key, add)
	}
	if e.message != "" {
		l.byMessage.set(e.message, key, add)
	}
	if e.tx != "" {
		l.byTx.set(e.tx, key, add)
		if len(l.byTx[e.tx]) == 0 {
			delete(l.unplaced, e.tx)
		} else if l.locations[e.tx] == 0 {
			l.unplaced[e.tx] = true
		}
	}
	if e.request != "" {
		l.byRequest.set(e.request, key, add)
	}
	for _, hash := range e.hashes {
		if hash != "" {
			l.byHash.set(hash, key, add)
		}
	}
}

func (l *rgbLedger) replace(key string, value []byte, points map[string]bool) error {
	if old, ok := l.rows[key]; ok {
		l.link(key, old, false, points)
		delete(l.rows, key)
		if old.status == "spending" {
			delete(l.spending, key)
		}
		delete(l.outbound, key)
		delete(l.active, key)
		delete(l.uncertain, key)
		delete(l.proxy, key)
		delete(l.sends, key)
		delete(l.invoices, key)
	}
	if value == nil {
		return nil
	}
	var e rgbEdge
	rows := []rgb11wallet.SnapshotRecord{{Key: key, Value: value}}
	switch {
	case strings.HasPrefix(key, "proof-"):
		point, _, _ := strings.Cut(key[len("proof-"):], "-")
		e.outputs = []string{point}
		proofs, err := rgb11wallet.ProofsFromProjectionSnapshot(rows)
		if err == nil && len(proofs) == 1 {
			proof := proofs[0]
			e.tx, e.depth, e.status = proof.WitnessTxID, proof.Confirmations, proof.Status
			if e.tx == "" {
				e.tx, _, _ = strings.Cut(point, ":")
			}
			e.hashes = []string{proof.ConsignmentHash}
			if proof.Status == "spending" {
				if l.spending == nil {
					l.spending = make(map[string]string)
				}
				l.spending[key] = point
			}
		} // SplitLocalProjection independently authenticates or quarantines damage.
	case strings.HasPrefix(key, "output-"):
		point := key[len("output-"):]
		e.outputs = []string{point}
		e.tx, _, _ = strings.Cut(point, ":")
	case strings.HasPrefix(key, "pending-"), strings.HasPrefix(key, "transfer-"):
		var s *rgb11wallet.TransferState
		if strings.HasPrefix(key, "pending-") {
			journals, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(rows)
			if err != nil {
				return err
			}
			if len(journals) != 1 {
				return ErrRGB11Inconsistent
			}
			j := journals[0]
			s = &j.State
			e.owner = j.ReservationID
			if j.ChannelSend != nil && s.Direction == "send" {
				// Only paired contract requests carry a withdrawal identity.
				// Resume rechecks the durable pending record before proceeding.
				e.withdrawal, _ = rgb11WithdrawalRequestIdentity(j.ChannelSend.MoreData)
			}
			e.hashes = []string{j.RecipientObjectHash, j.LocalObjectHash}
			for _, c := range j.PreservedChanges {
				e.hashes = append(e.hashes, c.ObjectHash)
			}
		} else {
			states, err := rgb11wallet.TransfersFromProjectionSnapshot(rows)
			if err != nil {
				return err
			}
			if len(states) != 1 {
				return ErrRGB11Inconsistent
			}
			s = states[0]
		}
		e.inputs, e.outputs = s.InputOutPoints, s.OutputOutPoints
		e.direction = s.Direction
		if s.AddressMode && s.Direction == "send" {
			if !rgb11BroadcastCompleteStatus(s.Status) && s.Status != "rejected" && s.Status != "cancelled" && s.Status != "conflicted" {
				l.outbound[key] = true
			}
			if s.TransportMode != rgbGroupTransport {
				e.message, _ = rgb11AddressMessageID(s.TransferID)
			}
		}
		e.tx, e.request = s.WitnessTxID, s.ReceiveRequestID
		e.hashes = append(e.hashes, s.ConsignmentHash)
		if s.Status != "rejected" && s.Status != "conflicted" {
			e.min = int64(s.MinConfirmations)
		}
		if rgb11ChainPending(s) {
			l.active[key] = true
		}
		if rgb11TransferKeepsInputsLocked(s) && !rgb11ChainPendingSend(s) {
			l.sends[key] = true
		}
		if s.Direction == "send" && !s.AddressMode && s.TransportMode == RGB11ProxyTransport &&
			(s.Status == "prepared" || s.Status == "relayed" || s.Status == rgb11StatusBroadcastAttempted) {
			l.proxy[key] = true
		}
	case strings.HasPrefix(key, "receive-reservation-"):
		locks, err := rgb11wallet.ReceiveReservationsFromProjectionSnapshot(rows)
		if err != nil {
			return err
		}
		if len(locks) != 1 {
			return ErrRGB11Inconsistent
		}
		e.request = locks[0].RequestID
		if point := locks[0].OutPoint; point != "" {
			e.outputs = []string{point}
		}
		l.invoices[key] = true
	case strings.HasPrefix(key, "prepared-receive-"):
		e.request = string(value)
	case strings.HasPrefix(key, "receive-key-"):
		k, err := rgb11wallet.ReadReceiveKey(value)
		if err != nil {
			return err
		}
		e.request, e.script = k.RequestID, string(k.WitnessScript)
	case strings.HasPrefix(key, "contract-object-"):
		e.hashes = []string{string(value)}
	default:
		return nil
	}
	l.rows[key] = e
	l.link(key, e, true, points)
	return nil
}

func (l *rgbLedger) updateDepth(points map[string]bool) {
	for point := range points {
		required := int64(1)
		for key := range l.byPoint[point] {
			e := l.rows[key]
			if e.min > required {
				for _, out := range e.outputs {
					if out == point {
						required = e.min
						break
					}
				}
			}
		}
		for key := range l.byPoint[point] {
			if !strings.HasPrefix(key, "proof-") {
				continue
			}
			e := l.rows[key]
			delete(l.active, key)
			if e.status == "valid" && e.depth < required {
				l.active[key] = true
			}
			if e.status == "inconsistent" {
				l.uncertain[key] = true
			}
		}
	}
}

type rgbSelection struct {
	points, txs, requests, transfers, hashes, keys []string
	refresh                                        bool
	fork                                           *RGB11L1ReorgEvent
	clientForkSplices                              *rgb11ForkSplices
}

func (s *rgbSelection) addState(t *rgb11wallet.TransferState) {
	s.points = append(s.points, t.InputOutPoints...)
	s.points = append(s.points, t.OutputOutPoints...)
	s.transfers = append(s.transfers, t.TransferID)
	s.txs = append(s.txs, t.WitnessTxID)
	s.requests = append(s.requests, t.ReceiveRequestID)
	s.hashes = append(s.hashes, t.ConsignmentHash)
}

func (s *rgbSelection) addReceipt(r *rgb11wallet.ValidationReceipt) {
	if r == nil {
		return
	}
	s.hashes = append(s.hashes, r.ConsignmentHash)
	for _, a := range r.Allocations {
		s.points = append(s.points, a.OutPoint)
	}
	sum := sha256.Sum256([]byte(r.ContractID))
	s.keys = append(s.keys, "contract-object-"+hex.EncodeToString(sum[:]))
}

func (s *rgbSelection) addRaw(raw []byte) {
	if len(raw) == 0 {
		return
	}
	h := sha256.Sum256(raw)
	s.hashes = append(s.hashes, hex.EncodeToString(h[:]))
}

// Expand one transaction (including all recipients) and all allocations at
// each input/output. Adjacent journals supply evidence only. Never recursively
// pull the producer's ancestors or the spender's descendants into the edit.
func (l *rgbLedger) selectRows(s rgbSelection, patch bool) (map[string]bool, map[string]bool) {
	keys, requests := make(map[string]bool), make(map[string]bool)
	add := func(set map[string]struct{}) {
		for k := range set {
			keys[k] = true
		}
	}
	for _, key := range s.keys {
		keys[key] = true
	}
	for _, id := range s.requests {
		if id != "" {
			requests["wallet/receive/"+id] = true
			add(l.byRequest[id])
		}
	}
	for _, id := range s.transfers {
		if id != "" {
			for _, prefix := range []string{"transfer-", "pending-", "prepared-receive-"} {
				if _, ok := l.rows[prefix+id]; ok {
					keys[prefix+id] = true
				}
			}
		}
	}
	for _, hash := range s.hashes {
		if hash != "" {
			add(l.byHash[hash])
		}
	}
	for _, tx := range s.txs {
		add(l.byTx[tx])
	}
	if s.refresh {
		for _, m := range []map[string]bool{l.active, l.uncertain, l.sends, l.invoices, l.proxy} {
			maps.Copy(keys, m)
		}
	}
	for _, pt := range s.points {
		add(l.byPoint[pt])
	}
	if !patch {
		for key := range maps.Clone(keys) {
			add(l.byTx[l.rows[key].tx])
		}
		for key := range maps.Clone(keys) {
			e := l.rows[key]
			for _, pt := range e.inputs {
				add(l.byPoint[pt])
			}
			for _, pt := range e.outputs {
				add(l.byPoint[pt])
			}
		}
		// One receipt can authenticate several local outputs, notably a
		// self-send and its change. The validator needs every sibling seal
		// to reproduce that receipt, even when only one output is spent.
		// Load proof material only, without advancing the sibling's owner.
		siblings, checked := make(map[string]bool), make(map[string]bool)
		for key := range keys {
			if !strings.HasPrefix(key, "proof-") {
				continue
			}
			for _, hash := range l.rows[key].hashes {
				if checked[hash] {
					continue
				}
				checked[hash] = true
				for sibling := range l.byHash[hash] {
					if strings.HasPrefix(sibling, "proof-") && !keys[sibling] {
						for _, pt := range l.rows[sibling].outputs {
							siblings[pt] = true
						}
					}
				}
			}
		}
		for point := range siblings {
			keys["output-"+point] = true
			for key := range l.byPoint[point] {
				if strings.HasPrefix(key, "proof-") {
					keys[key] = true
				}
			}
		}
		for key := range maps.Clone(keys) {
			if id := l.rows[key].request; id != "" {
				add(l.byRequest[id])
			}
		}
	}
	object := func(h string) {
		if h != "" {
			keys["object-"+h] = true
			keys["validation-"+h] = true
		}
	}
	for _, h := range s.hashes {
		object(h)
	}
	for key := range maps.Clone(keys) {
		e := l.rows[key]
		if e.request != "" && !patch {
			requests["wallet/receive/"+e.request] = true
		}
		for _, hash := range e.hashes {
			object(hash)
		}
	}
	return keys, requests
}

// Use the reservation read gate to bind the scoped identity, revision and
// selected raw bytes. No RPC or signature work runs under this gate.
func (p *rgb11Manager) readRGBWindow(id string, s rgbSelection) (*RGB11WalletSnapshot, error) {
	scope, r := p.rgb11ScopeKey(), p.scopeStates
	if r == nil {
		return nil, ErrRGB11WalletLocked
	}
	release := p.beginRGB11ReservationRead()
	defer func() {
		if release != nil {
			release()
		}
	}()
	r.mu.RLock()
	l, rev := r.ledgers[scope], r.revisions[scope]
	r.mu.RUnlock()
	if l == nil {
		rows, err := p.projectionStore.ReadLocalRecords()
		if err != nil {
			return nil, err
		}
		if _, err := rgb11wallet.SplitLocalProjection(rows); err != nil {
			return nil, err
		}
		l, err = newRGBLedger(rows)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		if r.revisions[scope] != rev {
			r.mu.Unlock()
			return nil, errRGB11StaleLocal
		}
		if r.ledgers[scope] == nil {
			r.ledgers[scope] = l
		}
		r.mu.Unlock()
	}
	r.mu.RLock()
	clientFork := s.clientForkSplices != nil && s.fork != nil && s.fork.CommonAncestor != nil
	if clientFork {
		l = r.ledgers[scope]
		if l == nil || r.revisions[scope] != rev {
			r.mu.RUnlock()
			return nil, errRGB11StaleLocal
		}
	}
	if s.fork != nil {
		l.selectFork(&s)
	}
	if clientFork {
		// The exact committed private spend is known even if its independent
		// reservation record can no longer be read. Keep that work explicit.
		for point, tx := range l.privateSplices {
			if l.spentBy[point] != tx || l.locations[tx] <= s.fork.CommonAncestor.Height {
				continue
			}
			for key := range l.byPoint[point] {
				if l.spending[key] == point {
					if s.clientForkSplices.committed == nil {
						s.clientForkSplices.committed = make(map[string]string)
					}
					s.clientForkSplices.committed[point] = tx
					s.points = append(s.points, point)
					break
				}
			}
		}
	}
	for _, fault := range r.states[scope].ProofFaults {
		s.points = append(s.points, fault.OutPoint)
	}
	keys, requests := l.selectRows(s, false)
	generation := r.assetGenerations[scope]
	hasOutput := false
	if clientFork {
		for key := range keys {
			if _, exists := l.rows[key]; exists && strings.HasPrefix(key, "output-") {
				hasOutput = true
				break
			}
		}
	}
	r.mu.RUnlock()
	if clientFork {
		retired, err := p.rgb11ForkRetiredProofs(l, keys, s.fork.CommonAncestor.Height)
		if err != nil {
			return nil, err
		}
		if hasOutput || len(retired) != 0 || len(s.clientForkSplices.committed) != 0 {
			// Locate signed witnesses for the eventual window, not just its
			// original keys. This RAM-only superset does not read or edit any
			// extra projection record. Only proved points enter the window.
			r.mu.RLock()
			lookup := keys
			if len(retired) != 0 {
				potential := s
				potential.points = append(slices.Clone(s.points), slices.Collect(maps.Keys(rgb11RetiredSplicePoints(retired)))...)
				lookup, _ = l.selectRows(potential, false)
			}
			txids := make(map[string]bool)
			for key := range lookup {
				if id := l.rows[key].tx; id != "" {
					txids[id] = true
				}
			}
			r.mu.RUnlock()
			// The existing signed-reservation scan stays off the read gate.
			// Pin the same scoped generation before reading any new points.
			account := p.scopeAccount()
			release()
			release = nil
			points, err := p.loadRGB11ForkSplices(account, keys, lookup, txids, retired, s.clientForkSplices)
			if err != nil {
				return nil, err
			}
			release = p.beginRGB11ReservationRead()
			if p.rgb11ScopeKey() != scope {
				return nil, ErrRGB11OperationScopeChanged
			}
			r.mu.RLock()
			if r.revisions[scope] != rev || r.ledgers[scope] != l || r.assetGenerations[scope] != generation {
				r.mu.RUnlock()
				return nil, errRGB11StaleLocal
			}
			if len(points) != 0 {
				s.points = append(s.points, points...)
				keys, requests = l.selectRows(s, false)
			}
			r.mu.RUnlock()
		}
	}
	current := &RGB11WalletSnapshot{Version: rgb11WalletSnapshotVersion, WalletID: id,
		AccountIndex: p.scopeAccount().Wallet.GetSubAccount(), EngineBuildID: rgb11wallet.RGB11EngineBuildID}
	if err := current.ReadWindow(p.Manager.db, scope, rev, keys, requests); err != nil {
		return nil, err
	}
	view, err := rgb11wallet.SplitLocalProjection(current.ProjectionRecords)
	if err != nil {
		return nil, err
	}
	if _, err = p.protectedRGB11DamagedOutputs(view); err != nil {
		return nil, err
	}
	p.noteRGB11ProofFaults(view)
	return current, nil
}

// Join this scope's retired proof index to already loaded Locker heights.
// An empty scope does not read the database or walk other wallets' history.
func (p *rgb11Manager) rgb11ForkRetiredProofs(l *rgbLedger, keys map[string]bool, ancestor int64) (map[string]int64, error) {
	locker := p.Manager.utxoLockerL1
	if locker == nil {
		return nil, nil
	}
	r := p.scopeStates
	r.mu.RLock()
	points := make(map[string]string)
	for key, point := range l.spending {
		if !keys["output-"+point] {
			points[key] = point
		}
	}
	r.mu.RUnlock()
	if len(points) == 0 {
		return nil, nil
	}
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	retired := make(map[string]int64)
	for key, point := range points {
		if height := locker.confirmedCarrierSpends[point]; height > 0 && height > ancestor {
			retired[key] = height
		}
	}
	if len(retired) != 0 && (!locker.loaded || locker.loadErr != nil) {
		return nil, errL1BranchRecoveryInProgress
	}
	return retired, nil
}

// A direct store read can precede cold publication. In that case read the
// exact private transfer key, never enumerate the common reservation family.
func (p *rgb11Manager) rgbStoredRequest(scope, id string) (string, error) {
	key := "transfer-" + id
	if r := p.scopeStates; r != nil {
		r.mu.RLock()
		l := r.ledgers[scope]
		if l != nil {
			e, ok := l.rows[key]
			r.mu.RUnlock()
			if ok {
				return e.request, nil
			}
		} else {
			r.mu.RUnlock()
		}
	}
	raw, err := p.Manager.db.Read([]byte("rgb11-" + scope + "-" + key))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	states, err := rgb11wallet.TransfersFromProjectionSnapshot([]rgb11wallet.SnapshotRecord{{Key: key, Value: raw}})
	if err != nil {
		return "", err
	}
	if len(states) != 1 {
		return "", ErrRGB11Inconsistent
	}
	return states[0].ReceiveRequestID, nil
}

// Read lifecycle state from the authoritative reservation, using the private
// journal only for lookup. Filtering cannot replace ownership checks.
func (p *rgb11Manager) rgbIndexedTransfers(kind, id string) ([]*rgb11wallet.TransferState, error) {
	if _, err := p.localL1AssetView(); err != nil {
		return nil, err
	}
	unlock := p.beginRGB11ReservationRead()
	defer unlock()
	r, scope := p.scopeStates, p.rgb11ScopeKey()
	r.mu.RLock()
	l := r.ledgers[scope]
	if l == nil {
		r.mu.RUnlock()
		return nil, errRGB11StaleLocal
	}
	keys := make(map[string]bool)
	add := func(rows map[string]struct{}) {
		for key := range rows {
			keys[key] = true
		}
	}
	switch kind {
	case "active":
		maps.Copy(keys, l.sends)
		maps.Copy(keys, l.active)
	case "proxy":
		maps.Copy(keys, l.proxy)
	case "outbound":
		maps.Copy(keys, l.outbound)
	case "withdrawal":
		add(l.byWithdrawal[id])
	case "message":
		add(l.byMessage[id])
	case "point":
		add(l.byPoint[id])
	case "request":
		add(l.byRequest[id])
	default:
		r.mu.RUnlock()
		return nil, ErrRGB11Inconsistent
	}
	refs := make(map[string]string)
	for key := range keys {
		if dir := l.rows[key].direction; dir != "" {
			_, transfer, _ := strings.Cut(key, "-")
			refs[transfer+":"+dir] = transfer
		}
	}
	r.mu.RUnlock()
	states := make([]*rgb11wallet.TransferState, 0, len(refs))
	for _, key := range slices.Sorted(maps.Keys(refs)) {
		id := refs[key]
		state, err := p.LoadReservationState(scope, key[len(id)+1:], id)
		if err != nil {
			return nil, err
		}
		states = append(states, state)
	}
	return states, nil
}

type rgbSpendBlockKey struct{}
type rgbSpendBlock struct {
	block     l1CarrierPoint
	consumers map[string]string
}

type rgb11PrivateSpliceSpendKey struct{}

// Reuse the normal scoped fork index after the exact original wallet splice
// and its carrier marker actually committed. This callback does no I/O.
func (p *rgb11Manager) committedRGB11PrivateSplice(ctx context.Context, local *rgb11ResolvedRecoveryProjection,
	plan *rgb11LockPlan) *rgbSpendBlock {
	splice, _ := ctx.Value(rgb11PrivateSpliceSpendKey{}).(*rgb11SpliceInEvidence)
	if splice == nil || len(local.clientSpends) == 0 || len(plan.ConfirmedMarkers) == 0 {
		return nil
	}
	locker := p.Manager.utxoLockerL1
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	var spend *rgbSpendBlock
	for point := range splice.sources {
		at := local.clientSpends[point]
		if !at.valid() || plan.ConfirmedMarkers[point] != at.Height || locker.confirmedCarrierSpends[point] != at.Height {
			continue
		}
		if spend == nil {
			spend = &rgbSpendBlock{block: at, consumers: make(map[string]string)}
		}
		if spend.block == at {
			spend.consumers[point] = splice.txid
		}
	}
	return spend
}

// These are lookup hints only. A block proves the exact Bitcoin spend. It
// cannot authorize any RGB output without its own validated assignment.
func (l *rgbLedger) locate(tx string, at l1CarrierPoint, points []string) {
	if tx == "" || at.Height <= 0 {
		return
	}
	if prev := l.locations[tx]; prev != 0 && prev != at.Height {
		old := l.blocks[prev]
		delete(old.transactions, tx)
		if len(old.transactions) == 0 {
			delete(l.blocks, prev)
		}
	}
	b := l.blocks[at.Height]
	if b.transactions == nil {
		b.transactions = make(map[string][]string)
	}
	if at.Hash != "" {
		b.hash = at.Hash
	}
	if points == nil {
		points = b.transactions[tx]
	}
	b.transactions[tx] = points
	l.locations[tx] = at.Height
	l.blocks[at.Height] = b
	delete(l.unplaced, tx)
}

func (l *rgbLedger) recordBlock(stage *rgb11SnapshotReservations) {
	for id, status := range stage.observedTx {
		if status == nil || !status.Confirmed || status.TxID != id || len(l.byTx[id]) == 0 {
			continue
		}
		l.locate(id, l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}, nil)
	}
	if stage.spent == nil && len(stage.forkSpends) == 0 {
		return
	}
	groups := make(map[string][]string)
	for point := range stage.spendPoints {
		var tx string
		if mined := stage.forkSpends[point]; mined != nil {
			tx = mined.TxID
		} else if stage.spent != nil {
			tx = stage.spent.consumers[point]
		}
		if tx != "" {
			l.spentBy[point] = tx
			if stage.privateSplice {
				if l.privateSplices == nil {
					l.privateSplices = make(map[string]string)
				}
				l.privateSplices[point] = tx
			} else if l.privateSplices[point] != tx {
				delete(l.privateSplices, point)
			}
			groups[tx] = append(groups[tx], point)
		}
	}
	for tx, points := range groups {
		if mined := stage.forkSpends[points[0]]; mined != nil {
			l.locate(tx, l1CarrierPoint{Height: mined.BlockHeight, Hash: mined.BlockHash}, points)
		} else {
			l.locate(tx, stage.spent.block, points)
		}
	}
}

// Only local transactions above the common ancestor need fresh facts.
// Restored records without a known inclusion remain eligible until observed.
func (l *rgbLedger) selectFork(s *rgbSelection) {
	event := s.fork
	ancestor := int64(-1)
	if event.CommonAncestor != nil {
		ancestor = event.CommonAncestor.Height
	}
	for id := range l.unplaced {
		s.txs = append(s.txs, id)
	}
	add := func(b rgbBlock) {
		for tx, points := range b.transactions {
			s.txs = append(s.txs, tx)
			for _, pt := range points {
				if l.spentBy[pt] == tx {
					s.points = append(s.points, pt)
				}
			}
		}
	}
	// A client checkpoint also promises a paired observation for live
	// assignments in its volatile tail, even when only the next block forked.
	if ancestor >= 0 {
		for h := ancestor; h >= 0 && h > event.OldTip.Height-rgb11L1VolatileBlockCount; h-- {
			for tx := range l.blocks[h].transactions {
				for key := range l.byTx[tx] {
					if status := l.rows[key].status; status == "valid" || status == "settled" {
						s.txs = append(s.txs, tx)
						break
					}
				}
			}
		}
	}
	if ancestor >= 0 && event.OldTip.Height-ancestor <= rgb11L1VolatileBlockCount+1 {
		for h := event.OldTip.Height; h > ancestor; h-- {
			add(l.blocks[h])
		}
	} else {
		for h, b := range l.blocks {
			if h > ancestor {
				add(b)
			}
		}
	}
}
