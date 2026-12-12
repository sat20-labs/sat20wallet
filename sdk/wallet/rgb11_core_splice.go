package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
)

// Core never runs a client cursor. Index an archived receipt by its exact
// accepted location, and watch only those actually removed by a Core rewind.
type coreSpliceTrack struct {
	Original   l1CarrierPoint
	WTxID      string
	Receipt    [32]byte
	Allocation [32]byte
	Replaced   bool
	Mined      l1CarrierPoint
	MinedWTx   string
}

type coreSpliceState struct {
	points   map[string]coreSpliceTrack
	byHeight map[int64][]string
	byTx     map[chainhash.Hash][]wire.OutPoint
	ready    map[string]l1SpliceWitness
}

type coreSpliceApply struct {
	block        l1CarrierPoint
	parent       string
	epoch        uint64
	before, rows map[string]coreSpliceTrack
	pending      []spliceBlockOutput // only the already-read Check -> ACK block
	pendingCtx   context.Context
}

func spliceTrackFor(a *rgb11SpliceRecipientCompletion) coreSpliceTrack {
	return coreSpliceTrack{Original: a.Mined, WTxID: a.CoreWitness, Receipt: sha256.Sum256(a.Receipt), Allocation: a.Allocation}
}

func (row coreSpliceTrack) bindsArchive(a *rgb11SpliceRecipientCompletion) bool {
	return row.WTxID == a.CoreWitness && row.Receipt == sha256.Sum256(a.Receipt) && row.Allocation == a.Allocation
}

func newCoreSpliceState(rows map[string]coreSpliceTrack) *coreSpliceState {
	state := &coreSpliceState{points: rows, byHeight: make(map[int64][]string),
		byTx: make(map[chainhash.Hash][]wire.OutPoint), ready: make(map[string]l1SpliceWitness)}
	for point, row := range rows {
		if !row.Replaced {
			state.byHeight[row.Original.Height] = append(state.byHeight[row.Original.Height], point)
		}
		if out, err := wire.NewOutPointFromString(point); err == nil && out != nil && !row.Mined.valid() {
			state.byTx[out.Hash] = append(state.byTx[out.Hash], *out)
		}
		if row.Mined.valid() && row.MinedWTx == row.WTxID {
			state.ready[point] = l1SpliceWitness{mined: row.Mined, wtxid: row.MinedWTx}
		}
	}
	return state
}

// Published index snapshots are immutable while the block verifier uses
// them outside the wallet locks. Rebuild only when an exceptional row changes.
func (p *Manager) updateCoreSpliceTracks(changes map[string]coreSpliceTrack, deleted string) {
	if p.coreSpliceTracks == nil {
		return
	} // the next local load sees the committed keys
	rows := maps.Clone(p.coreSpliceTracks.points)
	for point, row := range changes {
		rows[point] = row
	}
	if deleted != "" {
		delete(rows, deleted)
	}
	p.coreSpliceTracks = newCoreSpliceState(rows)
}

func coreSpliceIndex() string                { return GetDBKeyPrefix() + "rgb11-core-splice-location/" }
func coreSpliceWatch() string                { return GetDBKeyPrefix() + "rgb11-core-splice-watch/" }
func coreSpliceWatchKey(point string) []byte { return []byte(coreSpliceWatch() + point) }
func coreSpliceHeight(height int64) string   { return fmt.Sprintf("%s%020d/", coreSpliceIndex(), height) }
func coreSpliceIndexKey(point string, mined l1CarrierPoint) []byte {
	return []byte(coreSpliceHeight(mined.Height) + mined.Hash + "/" + point)
}

func stageCoreSpliceIndex(batch indexer.WriteBatch, point string, old, next *rgb11SpliceRecipientCompletion) error {
	if old != nil && old.Mined != next.Mined {
		if err := batch.Delete(coreSpliceIndexKey(point, old.Mined)); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(spliceTrackFor(next))
	if err != nil {
		return err
	}
	return batch.Put(coreSpliceIndexKey(point, next.Mined), encoded)
}

func decodeCoreSpliceTrack(point string, value []byte) (coreSpliceTrack, bool) {
	var row coreSpliceTrack
	out, err := wire.NewOutPointFromString(point)
	valid := err == nil && out != nil && out.String() == point && len(value) != 0 &&
		json.Unmarshal(value, &row) == nil && row.Original.valid() && canonicalSettlementTxID(row.WTxID) && row.Receipt != ([32]byte{}) && row.Allocation != ([32]byte{}) &&
		(row.Mined == (l1CarrierPoint{}) && row.MinedWTx == "" || row.Mined.valid() && canonicalSettlementTxID(row.MinedWTx))
	return row, valid
}

func (p *Manager) readCoreSpliceTrack(point string) (coreSpliceTrack, error) {
	value, err := p.db.Read(coreSpliceWatchKey(point))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return coreSpliceTrack{}, nil
	}
	if err != nil {
		return coreSpliceTrack{}, err
	}
	row, ok := decodeCoreSpliceTrack(point, value)
	if !ok {
		return coreSpliceTrack{}, ErrRGB11AssetPreservation
	}
	return row, nil
}

// Caller holds the frontier. This prefix contains only outstanding affected
// points, not every previous receipt or generic block. No RPC.
func (p *Manager) loadCoreSpliceTracks() error {
	if p.coreSpliceTracks != nil || p.db == nil {
		return nil
	}
	rows := make(map[string]coreSpliceTrack)
	err := p.db.BatchRead([]byte(coreSpliceWatch()), false, func(k, raw []byte) error {
		point := strings.TrimPrefix(string(k), coreSpliceWatch())
		if row, ok := decodeCoreSpliceTrack(point, raw); ok {
			rows[point] = row
		}
		return nil
	})
	if err == nil {
		p.coreSpliceTracks = newCoreSpliceState(rows)
	}
	return err
}

// Find receipts only in the discarded, retained Core window. Neither a
// missing hash nor the mere range above the ancestor proves replacement.
func (p *Manager) coreSpliceRewind(ancestor l1CarrierPoint, hashes map[int]string) (map[string]coreSpliceTrack, error) {
	if err := p.loadCoreSpliceTracks(); err != nil {
		return nil, err
	}
	var rows map[string]coreSpliceTrack
	save := func(point string, row coreSpliceTrack) {
		if rows == nil {
			rows = make(map[string]coreSpliceTrack)
		}
		rows[point] = row
	}
	for point, row := range p.coreSpliceTracks.points {
		if row.Mined.Height > ancestor.Height {
			row.Mined, row.MinedWTx = l1CarrierPoint{}, ""
			if row.Original.Height > ancestor.Height {
				row.Replaced = false
			}
			save(point, row)
		}
	}
	seek := []byte(coreSpliceHeight(ancestor.Height + 1))
	err := p.db.BatchReadV2([]byte(coreSpliceIndex()), seek, false, func(key, value []byte) error {
		heightKey, _, ok := strings.Cut(strings.TrimPrefix(string(key), coreSpliceIndex()), "/")
		height, err := strconv.ParseInt(heightKey, 10, 64)
		if !ok || err != nil {
			return nil
		}
		// Stop at the end of the actual discarded local history, not
		// after visiting arbitrary future archived rows.
		if height > int64(p.status.SyncHeightL1) {
			return errCoreSpliceRangeEnd
		}
		hash, point, ok := strings.Cut(strings.TrimPrefix(string(key), coreSpliceHeight(height)), "/")
		if !ok || height <= ancestor.Height || hashes[int(height)] != hash || !canonicalSettlementTxID(hash) {
			return nil
		}
		row, valid := decodeCoreSpliceTrack(point, value)
		if !valid || row.Original != (l1CarrierPoint{Height: height, Hash: hash}) ||
			row.Replaced || row.Mined.valid() {
			return nil
		}
		rest := point
		save(rest, row)
		return nil
	})
	if errors.Is(err, errCoreSpliceRangeEnd) {
		err = nil
	}
	return rows, err
}

var errCoreSpliceRangeEnd = errors.New("end of discarded splice height range")

// Only a successful application prepares observations. They become
// authority in the same durable write as the corresponding Core progress.
func prepareCoreSpliceApply(state *coreSpliceState, block *btcutil.Block, mined l1CarrierPoint, epoch uint64) *coreSpliceApply {
	if state == nil || len(state.points) == 0 {
		return nil
	}
	result := &coreSpliceApply{block: mined, parent: block.MsgBlock().Header.PrevBlock.String(), epoch: epoch}
	put := func(point string, row coreSpliceTrack) {
		if result.rows == nil {
			result.rows = make(map[string]coreSpliceTrack)
			result.before = make(map[string]coreSpliceTrack)
		}
		result.rows[point], result.before[point] = row, state.points[point]
	}
	for _, point := range state.byHeight[mined.Height] {
		track := state.points[point]
		if track.Original.Hash != mined.Hash {
			track.Replaced = true
			put(point, track)
		}
	}
	if len(state.byTx) != 0 {
		var witnesses map[string]string
		for _, tx := range block.Transactions() {
			targets := state.byTx[*tx.Hash()]
			if len(targets) == 0 || !tx.MsgTx().HasWitness() {
				continue
			}
			fullHash := tx.MsgTx().WitnessHash().String()
			for _, out := range targets {
				if uint64(out.Index) >= uint64(len(tx.MsgTx().TxOut)) {
					continue
				}
				if witnesses == nil {
					witnesses = make(map[string]string)
				}
				witnesses[out.String()] = fullHash
			}
		}
		if len(witnesses) != 0 && blockchain.IsCoinBase(block.Transactions()[0]) &&
			VerifyL1BlockTransactions(block) == nil && blockchain.ValidateWitnessCommitment(block) == nil {
			for point, wtxid := range witnesses {
				row, ok := result.rows[point]
				if !ok {
					row = state.points[point]
				}
				row.Mined, row.MinedWTx = mined, wtxid
				put(point, row)
			}
		}
	}
	if len(result.rows) == 0 {
		return nil
	}
	return result
}

// The candidate was prepared outside the locks. Compare its exact watch
// rows against durable bytes at the real Core ACK, never revive a removed
// or independently reanchored interest from a stale in-memory snapshot.
func (p *Manager) checkCoreSpliceApply(seen *coreSpliceApply) (map[string]coreSpliceTrack, error) {
	rows := make(map[string]coreSpliceTrack, len(seen.rows))
	for point, row := range seen.rows {
		current, err := p.readCoreSpliceTrack(point)
		if errors.Is(err, ErrRGB11AssetPreservation) {
			continue
		} // this exact watch is quarantined
		if err != nil {
			return nil, err
		}
		if current == seen.before[point] {
			rows[point] = row
		}
	}
	return rows, nil
}

func putCoreSpliceTrack(batch indexer.WriteBatch, point string, row coreSpliceTrack) error {
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return batch.Put(coreSpliceWatchKey(point), raw)
}

func (p *Manager) saveCoreSpliceProgress(status []byte, changes map[string]coreSpliceTrack) error {
	if len(changes) == 0 {
		return p.db.Write([]byte(DB_KEY_STATUS), status)
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put([]byte(DB_KEY_STATUS), status); err != nil {
		return err
	}
	for point, row := range changes {
		if err := putCoreSpliceTrack(batch, point, row); err != nil {
			return err
		}
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	p.updateCoreSpliceTracks(changes, "")
	return nil
}

// Read only the sparse outstanding index. No indexer call is needed to
// see whether an already-accepted receipt is ready to materialize.
func (p *Manager) coreSpliceReady() bool {
	if !p.IsServerMode() {
		return false
	}
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	return p.loadCoreSpliceTracks() == nil && p.coreSpliceTracks != nil && len(p.coreSpliceTracks.ready) != 0
}

func (p *Manager) cachedCoreSpliceState() *coreSpliceState {
	if !p.IsServerMode() {
		return nil
	}
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	return p.coreSpliceTracks
}

// An already archived exact B can recover without an active A. Work comes
// only from a positive witness ACK, never periodically from absent receipts.
func (p *Manager) refreshCoreSpliceTracks(ctx context.Context, tip *bitcoinMonitorTip) error {
	if !p.IsServerMode() || tip == nil {
		return nil
	}
	p.l1CarrierFrontierMu.Lock()
	fork, local := p.coreL1BranchState()
	if fork != nil || local != l1CarrierPoint(tip.point) {
		p.l1CarrierFrontierMu.Unlock()
		return nil
	}
	if err := p.loadCoreSpliceTracks(); err != nil {
		p.l1CarrierFrontierMu.Unlock()
		return err
	}
	if p.coreSpliceTracks == nil || len(p.coreSpliceTracks.ready) == 0 {
		p.l1CarrierFrontierMu.Unlock()
		return nil
	}
	events := p.coreSpliceTracks.ready
	epoch := p.l1CarrierReorgEpoch.Load()
	p.l1CarrierFrontierMu.Unlock()
	var result error
	for point, event := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := p.refreshCoreSplicePoint(ctx, tip, point, event, epoch)
		result = errors.Join(result, err)
	}
	return result
}

// The block consumer already authenticated the original exact witness via
// the locally applied commitment. The standard native verifier now checks
// only B, with no raw block fetch or dependent A reservation.
func (p *Manager) refreshCoreSplicePoint(ctx context.Context, tip *bitcoinMonitorTip, point string, event l1SpliceWitness, epoch uint64) error {
	saved, err := p.db.Read(rgb11SpliceRecipientCompleteKey(point))
	if err != nil {
		return err
	}
	archive, err := readRGB11SpliceCompletion(saved)
	if err != nil {
		return err
	}
	track, err := p.readCoreSpliceTrack(point)
	if err != nil {
		return err
	}
	if !track.bindsArchive(archive) || track.Mined != event.mined || track.MinedWTx != event.wtxid ||
		event.wtxid != archive.CoreWitness {
		return nil
	}
	signed, err := decodeRGB11BroadcastTx(archive.Witness)
	if err != nil || !signed.HasWitness() || signed.WitnessHash().String() != event.wtxid {
		return ErrRGB11AssetPreservation
	}
	record, err := p.readRGB11SpliceRecipient(rgb11SpliceRecipientKey(point), archive.Receipt)
	if err != nil {
		return err
	}
	pkg, err := record.validate(signed)
	if err != nil {
		return err
	}
	if archive.Mined == event.mined {
		if err := p.verifyRGB11SpliceCompletion(record, archive, nil, event); err == nil {
			p.noteSpliceHoldEnd(point)
			return nil
		} else if !errors.Is(err, errRGB11SpliceRecipientProof) {
			return err
		}
	}
	scope, err := p.rgb11SpliceRecipientManager(record)
	if err != nil {
		return err
	}
	source := scope.evidence
	if provider, ok := source.(*indexerBitcoinEvidenceProvider); ok {
		if tip.source == nil {
			return ErrRGB11Inconsistent
		}
		source = &indexerBitcoinEvidenceProvider{client: tip.source, genesis: provider.genesis}
	}
	evidence := newRGB11CandidateEvidence(source)
	scope.evidence = evidence
	status, err := evidence.GetTxStatus(signed.TxID())
	if err != nil || !validRGB11ObservedTxStatus(status, signed.TxID()) || !status.Confirmed || status.InMempool ||
		(l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}) != event.mined {
		return err
	}
	frontier := &rgb11RecoveryFrontier{epoch: epoch, observation: l1CarrierPoint(tip.point), requireExactTip: true,
		requireMined: &event.mined, minedRecipientPoint: point, minedWitness: event.wtxid, spliceEvidence: evidence}
	ctx = context.WithValue(ctx, rgb11SpliceRecipientFrontierKey{}, frontier)
	_, err = runRGB11ManagedOperationWithManager(p, ctx, rgb11ManagedOperationReconcile,
		func() (*rgb11Manager, error) { return scope, nil }, func(manager *rgb11Manager) (struct{}, error) {
			_, err := retryRGB11Projection(ctx, func() (*RGB11ImportResult, error) {
				return manager.importObservedRGB11ChannelTransferAttempt(ctx, signed, pkg, point)
			})
			return struct{}{}, err
		})
	if err != nil {
		return err
	}
	current, err := p.db.Read(rgb11SpliceRecipientCompleteKey(point))
	if err != nil {
		return err
	}
	after, err := readRGB11SpliceCompletion(current)
	if err != nil {
		return err
	}
	if after.Mined == event.mined {
		if err := p.verifyRGB11SpliceCompletion(record, after, nil, event); err != nil {
			return err
		}
		p.noteSpliceHoldEnd(point)
	}
	return nil
}

// Catalog completion is a different obligation. This retires only the
// transient Core wakeup, under the same proof/Locker/frontier gate.
func (p *Manager) retireCoreSpliceTrack(point string, archive *rgb11SpliceRecipientCompletion, event l1SpliceWitness) error {
	row, err := p.readCoreSpliceTrack(point)
	if err != nil || !row.Original.valid() {
		return err
	}
	if !row.bindsArchive(archive) || row.Mined != event.mined || row.MinedWTx != event.wtxid ||
		archive.Mined != event.mined || archive.CoreWitness != event.wtxid {
		return errRGB11StaleLocal
	}
	if err := p.db.Delete(coreSpliceWatchKey(point)); err != nil {
		return err
	}
	p.updateCoreSpliceTracks(nil, point)
	return nil
}

// Account multi-scope compensation may restore an older B projection even
// after a native worker retired its ready row. Reinstate that exact locally
// accepted event with the compensating publication, not after it.
func (p *Manager) stageCoreSpliceRepairs(batch indexer.WriteBatch, changes map[string]rgbSpliceReanchor) (map[string]coreSpliceTrack, error) {
	fork, _ := p.coreL1BranchState()
	if fork != nil {
		return nil, nil
	} // the active rewind owns newer evidence
	var rows map[string]coreSpliceTrack
	for point, exact := range changes {
		matches, err := p.coreSpliceArchiveMatches(point, exact.mined, exact.witness)
		if err != nil {
			return nil, err
		}
		if !matches {
			continue
		}
		saved, err := p.db.Read(rgb11SpliceRecipientCompleteKey(point))
		if err != nil {
			return nil, err
		}
		archive, err := readRGB11SpliceCompletion(saved)
		if err != nil {
			return nil, err
		}
		row := spliceTrackFor(archive)
		if row.Receipt != sha256.Sum256(exact.archive.Receipt) || row.Allocation != exact.archive.Allocation {
			continue
		}
		row.Mined, row.MinedWTx = exact.mined, exact.witness
		if err := putCoreSpliceTrack(batch, point, row); err != nil {
			return nil, err
		}
		if rows == nil {
			rows = make(map[string]coreSpliceTrack)
		}
		rows[point] = row
	}
	return rows, nil
}

func (p *Manager) coreSpliceMatches(point string, want l1CarrierPoint, wtxid string, archive *rgb11SpliceRecipientCompletion) (bool, error) {
	row, err := p.readCoreSpliceTrack(point)
	if err != nil {
		return false, err
	}
	if !row.Original.valid() {
		return false, nil
	}
	if archive == nil {
		var raw []byte
		raw, err = p.db.Read(rgb11SpliceRecipientCompleteKey(point))
		if err != nil {
			return false, err
		}
		archive, err = readRGB11SpliceCompletion(raw)
		if err != nil {
			return false, err
		}
	}
	if !row.bindsArchive(archive) {
		return false, errSpliceRemineUnverified
	}
	if row.Mined == want && row.MinedWTx == wtxid && row.WTxID == wtxid {
		return true, nil
	}
	if row.Original.valid() && (row.Replaced || row.Mined.valid() && row.Mined != want || row.MinedWTx != "" && row.MinedWTx != wtxid) {
		return false, errSpliceRemineUnverified
	}
	return false, nil
}

// A Core consumer-issued basis is stored with the archive itself. This
// preserves exact confirmation beyond its volatile hash window. A newer
// contradictory watch or still-active branch recovery always wins.
func (p *Manager) coreSpliceArchiveMatches(point string, mined l1CarrierPoint, witness string) (bool, error) {
	if !canonicalSettlementTxID(witness) {
		return false, nil
	}
	raw, err := p.db.Read(rgb11SpliceRecipientCompleteKey(point))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	archive, err := readRGB11SpliceCompletion(raw)
	if err != nil {
		return false, err
	}
	if archive.Mined != mined || archive.CoreWitness != witness {
		return false, nil
	}
	evidence, err := p.db.Read(coreSpliceIndexKey(point, mined))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	row, ok := decodeCoreSpliceTrack(point, evidence)
	if !ok || row.Original != mined || !row.bindsArchive(archive) || row.Replaced || row.Mined.valid() {
		return false, nil
	}
	watch, err := p.readCoreSpliceTrack(point)
	if err != nil {
		return false, err
	}
	if watch.Original.valid() && (!watch.bindsArchive(archive) ||
		(watch.Mined != mined || watch.MinedWTx != witness) && (watch.Replaced || watch.Mined.valid())) {
		return false, nil
	}
	tx, err := decodeRGB11BroadcastTx(archive.Witness)
	out, parse := wire.NewOutPointFromString(point)
	return err == nil && parse == nil && out != nil && out.Hash == tx.TxHash() &&
		uint64(out.Index) < uint64(len(tx.TxOut)) && tx.WitnessHash().String() == witness, nil
}
