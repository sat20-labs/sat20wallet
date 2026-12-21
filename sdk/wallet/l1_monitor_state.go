package wallet

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
)

// ErrL1BlockApplyDeferred means this exact block has not finished local
// application because an input is in flight. Do not advance the checkpoint or
// count a storage failure; retry only local application, not business effects.
var ErrL1BlockApplyDeferred = errors.New("local L1 block application deferred")

var errL1BranchRecoveryInProgress = errors.New("RGB carrier verification must finish after the Bitcoin reorganization")

// RewindL1State rolls back local observations after the block monitor
// finds the common ancestor. The caller does not manage protocol internals.
func (p *Manager) RewindL1State(commonHeight int64) error {
	// Mark the epoch before touching Locker rows, but do not hold the
	// frontier while acquiring Locker (commits take these in reverse order).
	p.l1CarrierFrontierMu.Lock()
	p.l1CarrierReorgEpoch.Add(1)
	p.l1CarrierRewinds++
	if p.IsServerMode() {
		p.l1CarrierHighestApplied = commonHeight
		p.l1CarrierAppliedEffect = l1CarrierPoint{}
		p.coreSpliceApplied = nil
	}
	p.l1CarrierFrontierMu.Unlock()
	defer func() {
		p.l1CarrierFrontierMu.Lock()
		p.l1CarrierRewinds--
		p.l1CarrierFrontierMu.Unlock()
	}()
	if err := p.utxoLockerL1.rewindRGB11CarrierSpends(commonHeight); err != nil {
		return err
	}
	if err := p.utxoLockerL1.rewindConfirmedInputs(commonHeight); err != nil {
		return err
	}
	return p.rewindSTPChannelWitnesses(commonHeight)
}

// CheckL1Block routes confirmed spends through the local lock index first.
// Modules only receive matching outpoints; no protocol queries the block again.
// A height is supplied by real block monitors; callers without a checkpoint
// cannot durably retire a managed claim that might have to be rewound.
func (p *Manager) CheckL1Block(ctx context.Context, transactions []*btcutil.Tx, height ...int64) error {
	return p.checkL1Block(ctx, transactions, nil, l1CarrierPoint{}, height...)
}

// CheckL1BlockForCheckpoint lets the single Core consumer couple successful
// application of the exact block to an outstanding effects obligation.
func (p *Manager) CheckL1BlockForCheckpoint(ctx context.Context, block *btcutil.Block, height int64) error {
	txs := block.Transactions()
	err := p.checkL1Block(ctx, txs, block, l1CarrierPoint{Height: height, Hash: block.Hash().String()}, height)
	if err == nil && p.rgbManager != nil && p.rgbManager.scopeStates != nil {
		p.rgbManager.scopeStates.wakeRGB11Block(txs)
	}
	return err
}

// Locker already matched the inputs. A receive can have no wallet inputs.
// Wake only an existing observer; a block hit alone never credits an output.
func (r *rgb11ScopeStateRegistry) wakeRGB11Block(txs []*btcutil.Tx) {
	r.mu.RLock()
	defer r.mu.RUnlock()
scopes:
	for scope, worker := range r.reconciliations {
		l := r.ledgers[scope]
		if !worker.running || worker.stopped || l == nil || len(l.active) == 0 {
			continue
		}
		for _, tx := range txs {
			for key := range l.byTx[tx.Hash().String()] {
				if l.active[key] {
					select {
					case worker.wake <- struct{}{}:
					default:
					}
					continue scopes
				}
			}
		}
	}
}

func (p *Manager) checkL1Block(ctx context.Context, transactions []*btcutil.Tx, block *btcutil.Block,
	checkpoint l1CarrierPoint, height ...int64) (errRet error) {
	defer func() {
		if errors.Is(errRet, errRGB11SpendInFlight) {
			errRet = fmt.Errorf("%w: %w", ErrL1BlockApplyDeferred, errRet)
		}
	}()
	if p.utxoLockerL1 == nil {
		return nil
	}
	if len(height) != 0 && height[0] > 0 {
		p.l1CarrierFrontierMu.Lock()
		p.l1CarrierApplyGeneration++
		applyEpoch := p.l1CarrierReorgEpoch.Load()
		var spliceState *coreSpliceState
		if checkpoint.valid() && p.IsServerMode() {
			p.coreSpliceApplied = nil
			if err := p.loadCoreSpliceTracks(); err != nil {
				p.l1CarrierFrontierMu.Unlock()
				return err
			}
			spliceState = p.coreSpliceTracks
		}
		p.l1CarrierApplyActive++
		if p.IsServerMode() {
			p.l1CarrierHighestApplied = max(p.l1CarrierHighestApplied, height[0])
		}
		p.l1CarrierFrontierMu.Unlock()
		defer func() {
			var prepared *coreSpliceApply
			if errRet == nil && spliceState != nil && block != nil && ctx.Err() == nil {
				prepared = prepareCoreSpliceApply(spliceState, block, checkpoint, applyEpoch)
				if seen, _ := spliceOutputsInBlock(block, p.utxoLockerL1.rgb11SpliceRecipientPoints()); len(seen) != 0 {
					if prepared == nil {
						prepared = &coreSpliceApply{block: checkpoint, epoch: applyEpoch, parent: block.MsgBlock().Header.PrevBlock.String()}
					}
					prepared.pending, prepared.pendingCtx = seen, ctx
				}
			}
			p.l1CarrierFrontierMu.Lock()
			p.l1CarrierApplyActive--
			if prepared != nil && applyEpoch == p.l1CarrierReorgEpoch.Load() && p.l1CarrierRewinds == 0 {
				p.coreSpliceApplied = prepared
			}
			if errRet == nil && checkpoint.valid() && p.IsServerMode() {
				p.status.RLock()
				if pending := p.status.L1PendingEffects; pending != nil && pending.Block == checkpoint {
					p.l1CarrierAppliedEffect = checkpoint
				}
				p.status.RUnlock()
			}
			p.l1CarrierFrontierMu.Unlock()
		}()
	}
	points, err := p.utxoLockerL1.checkBitcoinBlock(transactions, height...)
	if err != nil || len(points) == 0 {
		return err
	}
	if p.rgbManager == nil {
		return fmt.Errorf("local asset runtime unavailable for %d confirmed carrier inputs", len(points))
	}
	var blockHeight int64
	if len(height) != 0 {
		blockHeight = height[0]
	}
	if blockHeight <= 0 {
		return fmt.Errorf("confirmed carrier inputs require the L1 block height")
	}
	return p.applyRGB11BlockCarriers(ctx, points, l1CarrierPoint{Height: blockHeight, Hash: checkpoint.Hash})
}

// Core stores this marker with its existing block checkpoint, not in a
// second consumer. Keep the earliest affected height across overlapping
// forks until the local asset worker acknowledges a fully replayed branch.
type l1BranchRecovery struct {
	ID               int64
	OldTip           l1CarrierPoint
	ConflictingHash  string
	EarliestAncestor l1CarrierPoint
	RolledBack       bool
}

// An application obligation is not a second checkpoint. It remembers a
// specific next block whose business effects may have started before ACK.
type l1ApplyObligation struct {
	Block      l1CarrierPoint
	ParentHash string
	Proofs     map[string][32]byte // exact authorized operation key -> Bitcoin witness digest
}

func cloneL1ApplyObligation(value *l1ApplyObligation) *l1ApplyObligation {
	if value == nil {
		return nil
	}
	copy := *value
	copy.Proofs = maps.Clone(value.Proofs)
	return &copy
}

// VerifyL1BlockTransactions checks the data already fetched by the consumer
// before resuming an interrupted application. It performs no evidence calls.
func VerifyL1BlockTransactions(block *btcutil.Block) error {
	if block == nil || len(block.MsgBlock().Transactions) == 0 {
		return fmt.Errorf("missing L1 block transactions")
	}
	for _, tx := range block.MsgBlock().Transactions {
		if tx == nil {
			return fmt.Errorf("missing L1 block transaction")
		}
	}
	tree := blockchain.BuildMerkleTreeStore(block.Transactions(), false)
	if root := tree[len(tree)-1]; root == nil || *root != block.MsgBlock().Header.MerkleRoot {
		return fmt.Errorf("invalid transaction root for L1 block %s", block.Hash())
	}
	return nil
}

func cloneL1BranchRecovery(value *l1BranchRecovery) *l1BranchRecovery {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

// BeginL1BranchRecovery is only called after the Core consumer proves a
// conflict at its persisted height. Even on write failure retain a local
// block and leave the old checkpoint for rediscovery after process restart.
func (p *Manager) BeginL1BranchRecovery(height int, oldHash, conflictingHash string) error {
	oldTip := l1CarrierPoint{Height: int64(height), Hash: oldHash}
	conflict := l1CarrierPoint{Height: int64(height), Hash: conflictingHash}
	if !oldTip.valid() || !conflict.valid() || oldTip == conflict {
		return fmt.Errorf("invalid L1 branch conflict")
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	p.status.Lock()
	defer p.status.Unlock()
	pending := p.status.L1PendingEffects
	expected := p.status.SyncHeightL1 == height && p.status.BlockHashMapL1[height] == oldHash
	if !expected && (pending == nil || pending.Block != oldTip ||
		p.status.SyncHeightL1+1 != height || p.status.BlockHashMapL1[height-1] != pending.ParentHash) {
		return fmt.Errorf("L1 progress changed while observing branch conflict")
	}
	p.l1CarrierReorgEpoch.Add(1)
	p.l1CarrierAppliedEffect = l1CarrierPoint{}
	previous := p.status.L1BranchRecovery
	if previous == nil || previous.RolledBack || previous.OldTip != oldTip || previous.ConflictingHash != conflictingHash {
		next := &l1BranchRecovery{ID: newUTXOLockRevision(), OldTip: oldTip, ConflictingHash: conflictingHash}
		if previous != nil {
			next.EarliestAncestor = previous.EarliestAncestor
		}
		p.status.L1BranchRecovery = next
	}
	record, err := EncodeToBytes(snapshotStatusLocked(p.status))
	if err != nil {
		return err
	}
	return p.db.Write([]byte(DB_KEY_STATUS), record)
}

func (p *Manager) coreL1BranchState() (*l1BranchRecovery, l1CarrierPoint) {
	if p == nil || !p.IsServerMode() || p.status == nil {
		return nil, l1CarrierPoint{}
	}
	p.status.RLock()
	defer p.status.RUnlock()
	height := p.status.SyncHeightL1
	return cloneL1BranchRecovery(p.status.L1BranchRecovery),
		l1CarrierPoint{Height: int64(height), Hash: p.status.BlockHashMapL1[height]}
}

func (p *Manager) requireCoreL1Branch() error {
	if p == nil || !p.IsServerMode() {
		return nil
	}
	if p.status == nil {
		return fmt.Errorf("Core Bitcoin progress is unavailable")
	}
	p.status.RLock()
	defer p.status.RUnlock()
	if p.status.L1BranchRecovery != nil || p.status.L1PendingEffects != nil {
		return errL1BranchRecoveryInProgress
	}
	return nil
}

func (fork *l1BranchRecovery) readyAt(point l1CarrierPoint) bool {
	return fork != nil && fork.RolledBack && fork.EarliestAncestor.valid() && point.valid() &&
		point.Height >= fork.OldTip.Height && point.Height > fork.EarliestAncestor.Height
}

// The local asset worker calls this only after all affected projections
// accepted the same already-consumed branch. Neither an ancestor write nor a
// successful ordinary block application alone can clear the marker.
func (p *Manager) acknowledgeCoreL1Branch(fork *l1BranchRecovery, point l1CarrierPoint) error {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	p.status.Lock()
	defer p.status.Unlock()
	current := p.status.L1BranchRecovery
	if current == nil || fork == nil || *current != *fork || !current.readyAt(point) ||
		p.status.SyncHeightL1 != int(point.Height) || p.status.BlockHashMapL1[int(point.Height)] != point.Hash {
		return nil // newer local work, or not yet consumed to the same tip
	}
	status := snapshotStatusLocked(p.status)
	status.L1BranchRecovery = nil
	encoded, err := EncodeToBytes(&status)
	if err != nil {
		return err
	}
	if err := p.db.Write([]byte(DB_KEY_STATUS), encoded); err != nil {
		return err
	}
	p.status.L1BranchRecovery = nil
	return nil
}
