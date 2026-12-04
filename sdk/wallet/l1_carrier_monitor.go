package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/wire"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	indexer "github.com/sat20-labs/indexer/common"
)

const (
	l1CarrierCursorKey       = "l1-carrier-consumption-v1"
	l1CarrierHistorySize     = 7
	l1CarrierBlocksPerWake   = 6
	l1CarrierMaxLocalRetries = 3
)

type l1CarrierPoint struct {
	Height int64  `json:"height"`
	Hash   string `json:"hash"`
}

func (p l1CarrierPoint) valid() bool {
	if p.Height < 0 || len(p.Hash) != 64 || strings.ToLower(p.Hash) != p.Hash {
		return false
	}
	_, err := hex.DecodeString(p.Hash)
	return err == nil
}

func (p l1CarrierPoint) String() string { return fmt.Sprintf("%d:%s", p.Height, p.Hash) }

type l1CarrierRewind struct {
	Ancestor *l1CarrierPoint `json:"ancestor,omitempty"`
	Observed l1CarrierPoint  `json:"observed"`
	// A nil ancestor denotes a fork outside the saved window. Restore
	// protections, then retain both branches for diagnosis without guessing
	// an anchor or fast-forwarding. The pause survives a process restart.
	Protected bool `json:"protected,omitempty"`
}

// Keep this short-fork notification until protocol-local verification has
// caught up. A partial effect may predate its own observed-tip checkpoint.
type l1CarrierFork struct {
	Ancestor l1CarrierPoint `json:"ancestor"`
	OldTip   l1CarrierPoint `json:"old_tip"`
}

// This is wallet-local chain consumption, not the per-account RGB
// reconciliation checkpoint. All fields share one atomic KV record. Blocks
// holds the recent first-use baseline and/or blocks whose local changes
// committed. Pending is written before any effect can occur.
type l1CarrierCursor struct {
	RGBPublished           bool            `json:"rgb_published,omitempty"`
	RGBPublication         *l1CarrierPoint `json:"rgb_publication,omitempty"`
	RGBPublicationConflict bool            `json:"rgb_publication_conflict,omitempty"`

	// Retain explicitly protected recipient outputs that this consumer actually
	// applied, including evidence for completed recipient proofs. A rewind
	// invalidates affected receipts. This is not a second checkpoint.
	SpliceRecipients map[string]l1CarrierPoint `json:"splice_recipients,omitempty"`
	// Set only when a displaced receipt reappears in a locally applied
	// block with a valid Bitcoin witness commitment. The compact witness
	// hash binds the complete signed transaction, not just its txid.
	SpliceRecipientWitnesses map[string]string `json:"splice_recipient_witnesses,omitempty"`
	// A displaced receipt remains an observation target, not an accepted
	// inclusion and not an input lock. B can have completed independently
	// before A's terminal write; include a new H' even after a long replay.
	SpliceRecipientRechecks map[string]bool `json:"splice_recipient_rechecks,omitempty"`

	AncestrySource string           `json:"ancestry_source,omitempty"`
	Ancestry       *l1CarrierPoint  `json:"ancestry,omitempty"` // conflicting hash; ancestor search is not complete
	Blocks         []l1CarrierPoint `json:"blocks"`
	Pending        *l1CarrierPoint  `json:"pending,omitempty"`
	Rewind         *l1CarrierRewind `json:"rewind,omitempty"`
	Fork           *l1CarrierFork   `json:"fork,omitempty"`
}

func (c *l1CarrierCursor) last() l1CarrierPoint { return c.Blocks[len(c.Blocks)-1] }

func (c *l1CarrierCursor) validate() error {
	if len(c.Blocks) == 0 || len(c.Blocks) > l1CarrierHistorySize {
		return fmt.Errorf("invalid L1 carrier checkpoint window")
	}
	for i, point := range c.Blocks {
		if !point.valid() || (i > 0 && point.Height != c.Blocks[i-1].Height+1) {
			return fmt.Errorf("invalid L1 carrier checkpoint block %s", point)
		}
	}
	for outpoint, mined := range c.SpliceRecipients {
		point, err := wire.NewOutPointFromString(outpoint)
		if err != nil || point == nil || point.String() != outpoint || !mined.valid() || mined.Height > c.last().Height {
			return fmt.Errorf("invalid L1 carrier recipient receipt at %s", outpoint)
		}
		if accepted, known := l1RecoveryPointInWindow(c.Blocks, mined.Height); known && accepted != mined {
			return fmt.Errorf("L1 carrier recipient receipt at %s is outside the accepted branch", outpoint)
		}
	}
	for outpoint, witness := range c.SpliceRecipientWitnesses {
		if !c.SpliceRecipients[outpoint].valid() || !canonicalSettlementTxID(witness) {
			return fmt.Errorf("invalid L1 carrier recipient witness at %s", outpoint)
		}
	}
	for outpoint, track := range c.SpliceRecipientRechecks {
		point, err := wire.NewOutPointFromString(outpoint)
		if err != nil || point == nil || point.String() != outpoint || !track || c.SpliceRecipients[outpoint].valid() {
			return fmt.Errorf("invalid displaced L1 carrier receipt at %s", outpoint)
		}
	}
	if c.Pending != nil && (!c.Pending.valid() || c.Pending.Height != c.last().Height+1) {
		return fmt.Errorf("invalid pending L1 carrier block %s", *c.Pending)
	}
	if f := c.Fork; f != nil && (!f.OldTip.valid() || !f.Ancestor.valid() || f.Ancestor.Height >= f.OldTip.Height) {
		return fmt.Errorf("invalid L1 carrier fork re-observation hint")
	}
	if publication := c.RGBPublication; publication != nil {
		if !c.RGBPublished || !publication.valid() ||
			(!c.RGBPublicationConflict && c.last().Height >= publication.Height) {
			return fmt.Errorf("invalid outstanding first RGB carrier boundary")
		}
	} else if c.RGBPublicationConflict {
		return fmt.Errorf("RGB carrier branch conflict has no publication boundary")
	}
	if c.AncestrySource != "" && c.Ancestry == nil {
		return fmt.Errorf("L1 carrier fork source without a conflict")
	}
	if a := c.Ancestry; a != nil && (!a.valid() || a.Height != c.last().Height || *a == c.last() || c.Rewind != nil) {
		return fmt.Errorf("invalid pending L1 carrier fork ancestry")
	}
	if r := c.Rewind; r != nil {
		if !r.Observed.valid() || r.Observed.Height < c.Blocks[0].Height {
			return fmt.Errorf("invalid L1 carrier fork observation %s", r.Observed)
		}
		if r.Ancestor != nil {
			i := r.Ancestor.Height - c.Blocks[0].Height
			if r.Protected || i < 0 || i >= int64(len(c.Blocks)) || c.Blocks[i] != *r.Ancestor ||
				r.Observed.Height <= r.Ancestor.Height {
				return fmt.Errorf("invalid L1 carrier rewind anchor %s", *r.Ancestor)
			}
		}
	}
	return nil
}

type l1CarrierLocalFailure struct {
	point l1CarrierPoint
	step  string
	cause error
}

func (e *l1CarrierLocalFailure) Error() string {
	if !e.point.valid() {
		return fmt.Sprintf("%s: %v", e.step, e.cause)
	}
	return fmt.Sprintf("%s at %s: %v", e.step, e.point, e.cause)
}

func (e *l1CarrierLocalFailure) Unwrap() error { return e.cause }

type l1CarrierEffects struct {
	apply            func(context.Context, []*btcutil.Tx, ...int64) error
	rewind           func(int64) error
	spliceRecipients func() map[string]struct{}
	applySpliceBlock func(context.Context, l1CarrierPoint, uint64, []spliceBlockOutput)
}

type l1SpliceWitness struct {
	mined l1CarrierPoint
	wtxid string
}

// The dedicated L1 worker owns this consumer. Core's contract/block loop is
// a different producer; it must not run this wallet consumer as well.
type l1CarrierMonitor struct {
	db                        indexer.KVDB
	key                       []byte
	frontierMu                *sync.Mutex
	reorgEpoch                *atomic.Uint64
	forkWriteFailed           *atomic.Bool
	unrecordedSource          *atomic.Pointer[string]
	publicationGeneration     *atomic.Uint64
	seenPublicationGeneration uint64
	rgbPublicationWriteFailed *atomic.Bool
	loaded                    bool
	cursor                    *l1CarrierCursor
	spliceRefreshLoaded       bool
	spliceRefreshes           map[string]l1SpliceWitness

	failedAt l1CarrierPoint
	failures int
	halted   bool
}

func (p *Manager) newL1CarrierMonitor() *l1CarrierMonitor {
	if p.IsServerMode() || p.db == nil || p.utxoLockerL1 == nil {
		return nil
	}
	env, chain := _env, _chain
	if p.cfg != nil {
		env, chain = p.cfg.Env, p.cfg.Chain
	}
	return &l1CarrierMonitor{db: p.db, key: []byte(dbNetworkKeyPrefix(env, chain) + l1CarrierCursorKey),
		frontierMu: &p.l1CarrierFrontierMu, reorgEpoch: &p.l1CarrierReorgEpoch,
		forkWriteFailed: &p.l1CarrierForkWriteFailed, unrecordedSource: &p.l1CarrierUnrecordedSource,
		publicationGeneration: &p.l1CarrierPublicationGeneration, rgbPublicationWriteFailed: &p.l1RGBPublicationWriteFailed}
}

// Client startup samples current UTXOs on one source. Core also compares
// that source with its established block consumer before making the query.
func (p *Manager) prepareL1CarrierColdFrontier(ctx context.Context) (*bitcoinMonitorTip, error) {
	if p.IsServerMode() {
		// Transcend already owns consumption and its durable checkpoint.
		// Read that frontier; never create a second cursor for the Core.
		return p.coreL1CarrierColdFrontier(ctx)
	}
	if p.l1IndexerClient == nil {
		return nil, nil // local evidence provider
	}
	tip, err := p.readBitcoinTipCtx(ctx)
	if err != nil {
		return nil, err
	}
	if tip == nil {
		return nil, fmt.Errorf("L1 tip is unavailable for the carrier check")
	}
	return tip, nil
}

func (p *Manager) coreL1CarrierColdFrontier(ctx context.Context) (*bitcoinMonitorTip, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.status == nil {
		return nil, fmt.Errorf("Core has no Bitcoin progress status")
	}
	p.status.RLock()
	height := p.status.SyncHeightL1
	anchor := l1CarrierPoint{Height: int64(height), Hash: p.status.BlockHashMapL1[height]}
	p.status.RUnlock()
	if !anchor.valid() {
		// The existing consumer will anchor its blocks once it sees the
		// restored locks. In the interim, retain the original protections.
		return nil, fmt.Errorf("Core Bitcoin checkpoint is not anchored yet")
	}
	tip, err := p.readBitcoinMonitorTip()
	if err != nil {
		return nil, err
	}
	if tip == nil || tip.point.Height < anchor.Height {
		return nil, fmt.Errorf("Bitcoin source is behind the Core checkpoint %s", anchor)
	}
	seen, err := readL1CarrierPoint(tip, anchor.Height)
	if err != nil {
		return nil, err
	}
	if seen != anchor {
		return nil, fmt.Errorf("Bitcoin source does not match the Core checkpoint %s", anchor)
	}
	return tip, nil
}

func (m *l1CarrierMonitor) load() error {
	if m.loaded {
		return nil
	}
	raw, err := m.db.Read(m.key)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		m.loaded = true // only a missing key can establish a new baseline
		return nil
	}
	if err == nil {
		var candidate l1CarrierCursor
		if err = json.Unmarshal(raw, &candidate); err == nil {
			if err = candidate.validate(); err == nil {
				m.cursor, m.loaded = &candidate, true
				return nil
			}
		}
	}
	return &l1CarrierLocalFailure{step: "read local L1 carrier cursor", cause: err}
}

// The writer and a cold-check worker can both see an absent row before RPC.
// Re-read under the same process gate: only the first can publish a baseline,
// and a cached absent read is never enough to replace persisted progress.
func (m *l1CarrierMonitor) establishFirstBaseline(ctx context.Context, point l1CarrierPoint) (bool, error) {
	if m.frontierMu != nil {
		m.frontierMu.Lock()
		defer m.frontierMu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.loaded = false
	if err := m.load(); err != nil || m.cursor != nil {
		return false, err
	}
	return true, m.save(l1CarrierCursor{Blocks: []l1CarrierPoint{point}}, point, "establish L1 carrier baseline")
}

func (m *l1CarrierMonitor) save(next l1CarrierCursor, point l1CarrierPoint, step string) error {
	err := next.validate()
	if err == nil {
		var raw []byte
		raw, err = json.Marshal(&next)
		if err == nil {
			err = m.db.Write(m.key, raw)
		}
	}
	if err != nil {
		return &l1CarrierLocalFailure{point: point, step: step, cause: err}
	}
	m.cursor = &next // publish only after native/IndexedDB commit succeeds
	return nil
}

func (m *l1CarrierMonitor) saveGuarded(next l1CarrierCursor, point l1CarrierPoint, step string) error {
	if m.frontierMu != nil {
		m.frontierMu.Lock()
		defer m.frontierMu.Unlock()
	}
	return m.saveWithPublicationFlag(next, point, step)
}

// A publisher can add a new durable branch obligation during a worker
// tick. Reload only on that local generation, under the same short frontier
// gate used by Pending/ACK. This also protects subsequent publications.
func (m *l1CarrierMonitor) adoptRGB11Publication() error {
	if m.publicationGeneration == nil {
		return nil
	}
	generation := m.publicationGeneration.Load()
	if generation == m.seenPublicationGeneration {
		return nil
	}
	latest := *m
	latest.loaded = false
	if err := latest.load(); err != nil {
		return err
	}
	m.cursor = latest.cursor
	m.seenPublicationGeneration = generation
	return nil
}

func (m *l1CarrierMonitor) saveWithPublicationFlag(next l1CarrierCursor, point l1CarrierPoint, step string) error {
	previous := m.cursor
	if err := m.adoptRGB11Publication(); err != nil {
		return err
	}
	if previous != m.cursor && m.cursor != nil {
		next.RGBPublished = m.cursor.RGBPublished
		next.RGBPublication = m.cursor.RGBPublication
		next.RGBPublicationConflict = m.cursor.RGBPublicationConflict
		if anchor := next.RGBPublication; anchor != nil && next.last() == *anchor && !next.RGBPublicationConflict {
			next.RGBPublication = nil // this very ACK independently observed the anchor
		}
	}
	// A publication may commit after the block hash was read and before the
	// ordinary Pending write. Recheck under the same local gate; after an
	// error the original durable anchor and this separate latch both block.
	if next.Pending != nil {
		m.markRGBPublicationConflict(&next, *next.Pending)
	}
	if err := m.save(next, point, step); err != nil {
		return err
	}
	if next.RGBPublicationConflict && m.rgbPublicationWriteFailed != nil {
		m.rgbPublicationWriteFailed.Store(false)
	}
	return nil
}

func (m *l1CarrierMonitor) hasRGBPublication() bool {
	return m.cursor != nil && m.cursor.RGBPublication != nil
}

func (m *l1CarrierMonitor) pendingRGBPublicationConflict() bool {
	return m.rgbPublicationWriteFailed != nil && m.rgbPublicationWriteFailed.Load()
}

// Caller holds the frontier gate. A reliable conflict at H remains known in
// this process even if the next endpoint reports the original H again.
func (m *l1CarrierMonitor) markRGBPublicationConflict(next *l1CarrierCursor, point l1CarrierPoint) bool {
	anchor := next.RGBPublication
	if anchor == nil || anchor.Height != point.Height || next.RGBPublicationConflict ||
		(*anchor == point && !m.pendingRGBPublicationConflict()) {
		return false
	}
	if m.rgbPublicationWriteFailed != nil {
		m.rgbPublicationWriteFailed.Store(true)
	}
	if m.reorgEpoch != nil {
		m.reorgEpoch.Add(1)
	}
	next.RGBPublicationConflict = true
	return true
}

func (m *l1CarrierMonitor) noteRGBPublicationConflict(point l1CarrierPoint) error {
	if m.frontierMu != nil {
		m.frontierMu.Lock()
		defer m.frontierMu.Unlock()
	}
	if err := m.adoptRGB11Publication(); err != nil {
		return err
	}
	next := *m.cursor
	if !m.markRGBPublicationConflict(&next, point) {
		return nil
	}
	return m.saveWithPublicationFlag(next, point, "record first RGB carrier branch conflict")
}

func (m *l1CarrierMonitor) hasPending() bool { return m.cursor != nil && m.cursor.Pending != nil }

func (m *l1CarrierMonitor) report(ctx context.Context, err error) {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	var local *l1CarrierLocalFailure
	if !errors.As(err, &local) {
		Log.Warningf("L1 monitor carrier spend check: %v", err)
		return
	}
	if m.failedAt != local.point {
		m.failedAt, m.failures = local.point, 0
	}
	m.failures++
	if m.failures < l1CarrierMaxLocalRetries {
		Log.Warningf("local L1 carrier attempt %d: %v", m.failures, err)
		return
	}
	m.halted = true
	last := "unavailable"
	if m.cursor != nil {
		last = m.cursor.last().String()
	}
	Log.Errorf("L1 carrier monitor paused after %d attempts; last checkpoint %s; repair local state and restart this wallet monitor: %v",
		m.failures, last, err)
}

func (m *l1CarrierMonitor) awaitingAncestry() bool {
	return (m.cursor != nil && m.cursor.Ancestry != nil) || (m.forkWriteFailed != nil && m.forkWriteFailed.Load())
}

// A reliable conflicting hash closes the gate before the first ancestor RPC.
// An unavailable ancestor is not a verified deep fork.
func (m *l1CarrierMonitor) knownUnrecordedSourceDiffers(source string) bool {
	if m.unrecordedSource != nil {
		if prior := m.unrecordedSource.Load(); prior != nil {
			return *prior != source
		}
	}
	return false
}

func (m *l1CarrierMonitor) stageAncestry(observed *l1CarrierPoint, source string) error {
	if m.frontierMu != nil {
		m.frontierMu.Lock()
		defer m.frontierMu.Unlock()
	}
	if observed != nil && m.reorgEpoch != nil {
		m.reorgEpoch.Add(1)
	}
	if m.forkWriteFailed != nil {
		if observed != nil && m.unrecordedSource != nil {
			m.unrecordedSource.Store(&source)
		}
		m.forkWriteFailed.Store(true)
	}
	next, point := *m.cursor, m.cursor.last()
	next.Ancestry, next.AncestrySource = observed, source
	if observed != nil {
		point = *observed
	}
	if err := m.saveWithPublicationFlag(next, point, "record L1 carrier fork ancestry"); err != nil {
		return err
	}
	if m.forkWriteFailed != nil {
		m.forkWriteFailed.Store(false)
		if m.unrecordedSource != nil {
			m.unrecordedSource.Store(nil)
		}
	}
	return nil
}

func (m *l1CarrierMonitor) stageRewind(ancestor *l1CarrierPoint, observed l1CarrierPoint, source string) error {
	// Serialize publishing a known fork with the local exact-spend decision.
	// Release before applying the rewind, which uses the Locker.
	if m.frontierMu != nil {
		m.frontierMu.Lock()
		defer m.frontierMu.Unlock()
	}
	if m.reorgEpoch != nil {
		m.reorgEpoch.Add(1)
	}
	next := *m.cursor
	next.Ancestry, next.AncestrySource = nil, ""
	next.Rewind = &l1CarrierRewind{Ancestor: ancestor, Observed: observed}
	if m.forkWriteFailed != nil {
		if m.unrecordedSource != nil {
			m.unrecordedSource.Store(&source)
		}
		m.forkWriteFailed.Store(true)
	}
	if err := m.saveWithPublicationFlag(next, observed, "record L1 carrier rewind"); err != nil {
		return err
	}
	if m.forkWriteFailed != nil {
		m.forkWriteFailed.Store(false)
		if m.unrecordedSource != nil {
			m.unrecordedSource.Store(nil)
		}
	}
	return nil
}

func (m *l1CarrierMonitor) finishRewind(ctx context.Context, effects l1CarrierEffects) error {
	if m.cursor == nil || m.cursor.Rewind == nil {
		return nil
	}
	r := m.cursor.Rewind
	if !r.Protected {
		if err := ctx.Err(); err != nil {
			return err
		}
		var height int64
		if r.Ancestor != nil {
			height = r.Ancestor.Height
		}
		// Mark the rewind before making any idempotent protection changes.
		// Even if the provider changes branch again during a crash, replay
		// must finish revoking the old effects before trusting its cursor.
		if err := effects.rewind(height); err != nil {
			return &l1CarrierLocalFailure{point: r.Observed, step: "restore L1 carrier protections", cause: err}
		}
		if r.Ancestor != nil {
			keep := height - m.cursor.Blocks[0].Height + 1
			old := m.cursor.last()
			if m.cursor.Pending != nil {
				old = *m.cursor.Pending
			}
			next := l1CarrierCursor{Blocks: m.cursor.Blocks[:keep], Fork: &l1CarrierFork{Ancestor: *r.Ancestor, OldTip: old},
				RGBPublished: m.cursor.RGBPublished, RGBPublication: m.cursor.RGBPublication,
				RGBPublicationConflict: m.cursor.RGBPublicationConflict}
			next.rewindSpliceRecipientInclusions(m.cursor, height)
			if err := m.saveGuarded(next, r.Observed, "complete L1 carrier rewind"); err != nil {
				return err
			}
			m.failures = 0
			return nil
		}
		next, protected := *m.cursor, *r
		protected.Protected = true
		next.rewindSpliceRecipientInclusions(m.cursor, -1)
		next.Rewind = &protected
		if err := m.saveGuarded(next, r.Observed, "record restored L1 carrier protections"); err != nil {
			return err
		}
	}
	m.halted = true
	return fmt.Errorf("L1 carrier monitor paused: fork outside saved window (old checkpoint %s, observed %s); protections restored, manual replay anchor required",
		m.cursor.last(), r.Observed)
}

func (m *l1CarrierMonitor) forkHint() *l1CarrierFork {
	if m.cursor == nil {
		return nil
	}
	if m.cursor.Fork != nil {
		return m.cursor.Fork
	}
	if m.cursor.RGBPublicationConflict {
		// We know the published and consumed hashes differ at H, but do
		// not invent a common ancestor for a branch the worker never used.
		return &l1CarrierFork{OldTip: *m.cursor.RGBPublication}
	}
	return nil
}

func (m *l1CarrierMonitor) acknowledgeFork() error {
	next := *m.cursor
	next.Fork = nil
	if next.RGBPublicationConflict && next.last().Height >= next.RGBPublication.Height {
		next.RGBPublication, next.RGBPublicationConflict = nil, false
	}
	return m.saveGuarded(next, m.cursor.last(), "record L1 fork observation")
}

func readL1CarrierPoint(tip *bitcoinMonitorTip, height int64) (l1CarrierPoint, error) {
	point := l1CarrierPoint{Height: height, Hash: tip.point.Hash}
	if height != tip.point.Height {
		var err error
		point.Hash, err = tip.hashAt(height)
		if err != nil {
			return point, fmt.Errorf("get L1 carrier block hash at %d: %w", height, err)
		}
	}
	if !point.valid() {
		return point, fmt.Errorf("invalid L1 carrier block hash at %d", height)
	}
	return point, nil
}

// consume advances only this client monitor. apply is local Locker dispatch,
// never a contract settlement or an RGB network refresh. If apply committed
// only part of its work (or the final cursor write failed), the same block
// is safe to replay: its retired inputs are skipped and still-locked inputs
// are retried. No provider error ever overrides an existing pending hash.
func (m *l1CarrierMonitor) consume(ctx context.Context, tip *bitcoinMonitorTip, needsBlocks bool, effects l1CarrierEffects) (bool, error) {
	if m.halted {
		return false, nil
	}
	if tip == nil {
		return !m.hasPending() && !m.awaitingAncestry() && !m.hasRGBPublication(), nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	newBaseline := m.cursor == nil
	if newBaseline {
		if !needsBlocks {
			return true, nil
		}
		// First use consumes only the current tip. Do not skip a spend
		// between the separate cold check and the first observation, and
		// do not start scanning arbitrarily far back on a new wallet.
		first, err := readL1CarrierPoint(tip, max(0, tip.point.Height-1))
		if err != nil {
			return false, err
		}
		newBaseline, err = m.establishFirstBaseline(ctx, first)
		if err != nil {
			return false, err
		}
		m.failures = 0
	}
	if m.frontierMu != nil {
		m.frontierMu.Lock()
		err := m.adoptRGB11Publication()
		m.frontierMu.Unlock()
		if err != nil {
			return false, err
		}
	}
	blocks := m.cursor.Blocks
	last := m.cursor.last()
	if tip.point.Height < last.Height {
		return false, nil // a lower indexer tip is not authority to discard accepted observations
	}
	observed := last
	if !newBaseline {
		var err error
		observed, err = readL1CarrierPoint(tip, last.Height)
		if err != nil {
			return false, err
		}
	}
	if observed != last {
		if m.cursor.Ancestry == nil || *m.cursor.Ancestry != observed {
			if err := m.stageAncestry(&observed, tip.sourceID); err != nil {
				return false, err
			}
		}
		var ancestor *l1CarrierPoint
		for j := len(blocks) - 2; j >= 0; j-- {
			seen, err := readL1CarrierPoint(tip, blocks[j].Height)
			if err != nil {
				return false, err
			}
			if seen == blocks[j] {
				ancestor = &seen
				break
			}
		}
		if err := m.stageRewind(ancestor, observed, tip.sourceID); err != nil {
			return false, err
		}
		if err := m.finishRewind(ctx, effects); err != nil {
			return false, err
		}
		needsBlocks = true // the verified fork may have restored locks
	} else if m.knownUnrecordedSourceDiffers(tip.sourceID) {
		return false, nil
	} else if m.cursor.Ancestry != nil && m.cursor.AncestrySource != tip.sourceID {
		// A failover source agreeing with the old checkpoint is not proof
		// that the source which saw the conflict has returned to it.
		return false, nil
	} else if m.cursor.Ancestry != nil && !m.hasPending() {
		// The original tip can be current again. An interrupted ancestry
		// search applied no local effects, so there is nothing to unwind.
		if err := m.stageAncestry(nil, ""); err != nil {
			return false, err
		}
	}
	if !needsBlocks && !m.hasPending() && !m.awaitingAncestry() && !m.hasRGBPublication() {
		return true, nil // compare the branch for spent history, without fetching raw blocks
	}
	for i := 0; i < l1CarrierBlocksPerWake && m.cursor.last().Height < tip.point.Height; i++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		parent := m.cursor.last()
		point, err := readL1CarrierPoint(tip, parent.Height+1)
		if err != nil {
			return false, err
		}
		if m.hasRGBPublication() {
			if err := m.noteRGBPublicationConflict(point); err != nil {
				return false, err
			}
		}
		if m.hasPending() && *m.cursor.Pending != point {
			// The same parent still exists but the unacknowledged block changed.
			// Its partial effects must be undone even though last never advanced.
			if err := m.stageRewind(&parent, point, tip.sourceID); err != nil {
				return false, err
			}
			if err := m.finishRewind(ctx, effects); err != nil {
				return false, err
			}
		}
		if !m.hasPending() {
			next := *m.cursor
			next.Pending = &point
			if err := m.saveGuarded(next, point, "record pending L1 carrier block"); err != nil {
				return false, err
			}
		}
		block, err := readVerifiedL1Block(tip, point, parent)
		if err != nil {
			return false, err
		}
		transactions := block.Transactions()
		replaced, err := displacedSplicesInBlock(block, m.cursor.SpliceRecipientRechecks)
		if err != nil {
			// This downloaded block cannot prove its exact tracked splice.
			// Keep Pending and retry this height without applying effects.
			return false, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := effects.apply(ctx, transactions, point.Height); err != nil {
			if errors.Is(err, ErrL1BlockApplyDeferred) {
				// The sender already owns a short, exact-input permit. Keep
				// this block pending; it is a defer, not a storage/apply fault.
				return false, nil
			}
			return false, &l1CarrierLocalFailure{point: point, step: "apply local L1 carrier block", cause: err}
		}
		window := m.cursor.Blocks
		if len(window) == l1CarrierHistorySize {
			window = window[1:]
		}
		window = append(append([]l1CarrierPoint(nil), window...), point)
		next := *m.cursor
		next.Blocks, next.Pending, next.Ancestry, next.AncestrySource = window, nil, nil, ""
		var spliceWitnesses map[string]string
		var blockReceipts []spliceBlockOutput
		var blockEpoch uint64
		if effects.spliceRecipients != nil {
			pendingSplices := effects.spliceRecipients()
			if effects.applySpliceBlock != nil {
				if m.reorgEpoch != nil {
					blockEpoch = m.reorgEpoch.Load()
				}
				blockReceipts, _ = spliceOutputsInBlock(block, pendingSplices)
			}
			next.applySpliceRecipientInclusions(pendingSplices, transactions, point)
			spliceWitnesses = next.recordSpliceWitnesses(replaced, point)
		}
		if next.RGBPublication != nil && *next.RGBPublication == point && !next.RGBPublicationConflict {
			next.RGBPublication = nil
		}
		if err := m.saveGuarded(next, point, "commit L1 carrier cursor"); err != nil {
			return false, err
		}
		if len(blockReceipts) != 0 {
			effects.applySpliceBlock(ctx, point, blockEpoch, blockReceipts)
		}
		for recipient, witness := range spliceWitnesses {
			m.noteSpliceRefresh(recipient, l1SpliceWitness{mined: point, wtxid: witness})
		}
		m.failures = 0
	}
	ready := m.cursor.last().Height == tip.point.Height && !m.hasPending()
	if ready && m.awaitingAncestry() {
		if err := m.stageAncestry(nil, ""); err != nil {
			return false, err
		}
	}
	return ready && (!m.hasRGBPublication() || m.cursor.last().Height >= m.cursor.RGBPublication.Height), nil
}

// Record a strictly local observation obligation when a previously
// accepted branch disappears. No admission or availability follows from it.
func (c *l1CarrierCursor) rewindSpliceRecipientInclusions(old *l1CarrierCursor, height int64) {
	c.SpliceRecipients, c.SpliceRecipientRechecks, c.SpliceRecipientWitnesses = nil, nil, nil
	remember := func(point string) {
		if c.SpliceRecipientRechecks == nil {
			c.SpliceRecipientRechecks = make(map[string]bool)
		}
		c.SpliceRecipientRechecks[point] = true
	}
	for point := range old.SpliceRecipientRechecks {
		remember(point)
	}
	for point, mined := range old.SpliceRecipients {
		if mined.Height > height {
			remember(point)
		} else {
			if c.SpliceRecipients == nil {
				c.SpliceRecipients = make(map[string]l1CarrierPoint)
			}
			c.SpliceRecipients[point] = mined
			if witness := old.SpliceRecipientWitnesses[point]; witness != "" {
				if c.SpliceRecipientWitnesses == nil {
					c.SpliceRecipientWitnesses = make(map[string]string)
				}
				c.SpliceRecipientWitnesses[point] = witness
			}
		}
	}
}

func (c *l1CarrierCursor) applySpliceRecipientInclusions(claimed map[string]struct{}, transactions []*btcutil.Tx, point l1CarrierPoint) {
	if len(c.SpliceRecipientRechecks) != 0 {
		if claimed == nil {
			claimed = make(map[string]struct{}, len(c.SpliceRecipientRechecks))
		}
		for outpoint := range c.SpliceRecipientRechecks {
			claimed[outpoint] = struct{}{}
		}
	}
	c.SpliceRecipients = appliedL1CarrierSpliceRecipients(c.SpliceRecipients, claimed, transactions, point)
	for outpoint := range c.SpliceRecipientRechecks {
		if c.SpliceRecipients[outpoint] == point {
			// Copy before deletion: the previous cursor is still authoritative
			// if the atomic ACK fails.
			next := make(map[string]bool, len(c.SpliceRecipientRechecks))
			for candidate := range c.SpliceRecipientRechecks {
				if c.SpliceRecipients[candidate] != point {
					next[candidate] = true
				}
			}
			c.SpliceRecipientRechecks = next
			break
		}
	}
}

// Only matching displaced RGB recipients require a witness check. An intact
// block with a different full witness still applies; the exact receipt
// comparison later will not give its credit to the original business tx.
func displacedSplicesInBlock(block *btcutil.Block, displaced map[string]bool) ([]spliceBlockOutput, error) {
	if len(displaced) == 0 {
		return nil, nil
	}
	targets := make(map[string]struct{}, len(displaced))
	for point, yes := range displaced {
		if yes {
			targets[point] = struct{}{}
		}
	}
	return spliceOutputsInBlock(block, targets)
}

func (c *l1CarrierCursor) recordSpliceWitnesses(outputs []spliceBlockOutput, mined l1CarrierPoint) map[string]string {
	if len(outputs) == 0 {
		return nil
	}
	observed := make(map[string]string, len(outputs))
	combined := make(map[string]string, len(c.SpliceRecipientWitnesses)+len(outputs))
	for point, witness := range c.SpliceRecipientWitnesses {
		combined[point] = witness
	}
	for _, output := range outputs {
		if c.SpliceRecipients[output.point] == mined {
			witness := output.tx.WitnessHash().String()
			observed[output.point], combined[output.point] = witness, witness
		}
	}
	c.SpliceRecipientWitnesses = combined
	return observed
}

// Reuse the durable, exceptional witness index once per L1 worker restart.
// Subsequent wakes use only new ACK notifications and outstanding points.
func (m *l1CarrierMonitor) loadSpliceRefreshes() {
	if m.spliceRefreshLoaded {
		return
	}
	m.spliceRefreshLoaded = true
	if m.cursor == nil {
		return
	}
	for point, witness := range m.cursor.SpliceRecipientWitnesses {
		m.noteSpliceRefresh(point, l1SpliceWitness{mined: m.cursor.SpliceRecipients[point], wtxid: witness})
	}
}

func (m *l1CarrierMonitor) noteSpliceRefresh(point string, witness l1SpliceWitness) {
	if m.spliceRefreshes == nil {
		m.spliceRefreshes = make(map[string]l1SpliceWitness)
	}
	m.spliceRefreshes[point] = witness
}

// The exact block has already passed the usual hash, parent, merkle and
// local apply checks. Learn inclusion only for live exact receipt claims.
func appliedL1CarrierSpliceRecipients(previous map[string]l1CarrierPoint, claimed map[string]struct{},
	transactions []*btcutil.Tx, block l1CarrierPoint) map[string]l1CarrierPoint {
	next := previous
	if len(claimed) == 0 {
		return next
	}
	// Copy only if a new inclusion is actually observed.
	var changed bool
	keep := func(point string, mined l1CarrierPoint) {
		if next[point] == mined {
			return
		}
		if !changed {
			next = make(map[string]l1CarrierPoint, len(previous)+1)
			for key, point := range previous {
				next[key] = point
			}
			changed = true
		}
		next[point] = mined
	}
	for _, tx := range transactions {
		for vout := range tx.MsgTx().TxOut {
			point := wire.NewOutPoint(tx.Hash(), uint32(vout)).String()
			if _, ok := claimed[point]; ok {
				keep(point, block)
			}
		}
	}
	return next
}

func readVerifiedL1Block(tip *bitcoinMonitorTip, point, parent l1CarrierPoint) (*btcutil.Block, error) {
	raw, err := tip.blockAt(point.Hash)
	if err != nil {
		return nil, fmt.Errorf("fetch L1 carrier block %s: %w", point, err)
	}
	encoded, err := hex.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("decode L1 carrier block %s: %w", point, err)
	}
	block, err := btcutil.NewBlockFromBytes(encoded)
	if err != nil {
		return nil, fmt.Errorf("parse L1 carrier block %s: %w", point, err)
	}
	if block.Hash().String() != point.Hash || block.MsgBlock().Header.PrevBlock.String() != parent.Hash ||
		len(block.Transactions()) == 0 {
		return nil, fmt.Errorf("inconsistent L1 carrier block %s (expected parent %s)", point, parent)
	}
	txs := block.Transactions()
	tree := blockchain.BuildMerkleTreeStore(txs, false)
	if root := tree[len(tree)-1]; root == nil || *root != block.MsgBlock().Header.MerkleRoot {
		return nil, fmt.Errorf("invalid L1 carrier block merkle root at %s", point)
	}
	return block, nil
}
