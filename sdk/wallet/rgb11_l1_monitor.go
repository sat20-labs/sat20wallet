package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

const (
	rgb11L1MonitorCheckpointVersion = uint32(1)
	rgb11L1VolatileBlockCount       = int64(6)
	rgb11L1MonitorMetadataKey       = "l1-monitor-v1"
)

type RGB11L1ChainPoint struct {
	Height int64  `json:"height"`
	Hash   string `json:"hash"`
}

// RGB11L1ReorgEvent describes the old and new L1 views observed by the
// wallet-local RGB monitor. A nil common ancestor means the fork is deeper
// than the six volatile blocks plus their stable anchor retained locally.
type RGB11L1ReorgEvent struct {
	CommonAncestor *RGB11L1ChainPoint `json:"common_ancestor,omitempty"`
	OldTip         RGB11L1ChainPoint  `json:"old_tip"`
	NewTip         RGB11L1ChainPoint  `json:"new_tip"`
	Deep           bool               `json:"deep"`
}

// A forced recovery is authorized by the block consumer's accepted hash,
// not just by the endpoint URL. An endpoint can switch tips while it is
// serving the revalidation and switch back before the monitor's final probe.
type rgb11RecoveryAnchorKey struct{}

type rgb11FirstAnchorKey struct{}

var errRGB11FirstAnchorPending = errors.New("RGB11 first checkpoint awaits complete carrier evidence")

type rgb11FirstAnchor struct {
	auth       *accountSyncNotice
	tip        *bitcoinMonitorTip
	checkpoint *rgb11L1MonitorCheckpoint
	scope      string
	epoch      uint64
	pending    bool // the ordinary monitor would already reconcile this scope
	complete   bool
	newCarrier bool
}

func rgb11FirstAnchorFrom(ctx context.Context) *rgb11FirstAnchor {
	if ctx == nil {
		return nil
	}
	first, _ := ctx.Value(rgb11FirstAnchorKey{}).(*rgb11FirstAnchor)
	return first
}

type rgb11L1MonitorCheckpoint struct {
	Version uint32              `json:"version"`
	Tip     RGB11L1ChainPoint   `json:"tip"`
	Blocks  []RGB11L1ChainPoint `json:"blocks"`
}

type rgb11ForkCommit struct {
	before, after *rgb11L1MonitorCheckpoint
	ancestor      int64
	sendOwners    map[string]string
	sendChanges   map[string]string
	spends        map[string]*rgb11wallet.BitcoinTxStatus
}

func validateRGB11L1MonitorCheckpoint(checkpoint *rgb11L1MonitorCheckpoint) error {
	if checkpoint == nil || checkpoint.Version != rgb11L1MonitorCheckpointVersion ||
		checkpoint.Tip.Height < 0 || checkpoint.Tip.Hash == "" || len(checkpoint.Blocks) == 0 ||
		len(checkpoint.Blocks) > int(rgb11L1VolatileBlockCount+1) {
		return fmt.Errorf("invalid RGB11 L1 monitor checkpoint")
	}
	for index, block := range checkpoint.Blocks {
		if block.Height < 0 || block.Hash == "" {
			return fmt.Errorf("invalid RGB11 L1 monitor block")
		}
		if index > 0 && block.Height != checkpoint.Blocks[index-1].Height+1 {
			return fmt.Errorf("non-contiguous RGB11 L1 monitor checkpoint")
		}
	}
	last := checkpoint.Blocks[len(checkpoint.Blocks)-1]
	if last != checkpoint.Tip {
		return fmt.Errorf("RGB11 L1 monitor tip does not match its block window")
	}
	return nil
}

func encodeRGB11L1MonitorCheckpoint(checkpoint *rgb11L1MonitorCheckpoint) ([]byte, error) {
	if err := validateRGB11L1MonitorCheckpoint(checkpoint); err != nil {
		return nil, err
	}
	return json.Marshal(checkpoint)
}

func decodeRGB11L1MonitorCheckpoint(encoded []byte) (*rgb11L1MonitorCheckpoint, error) {
	var checkpoint rgb11L1MonitorCheckpoint
	if len(encoded) == 0 || json.Unmarshal(encoded, &checkpoint) != nil {
		return nil, fmt.Errorf("decode RGB11 L1 monitor checkpoint")
	}
	if err := validateRGB11L1MonitorCheckpoint(&checkpoint); err != nil {
		return nil, err
	}
	return &checkpoint, nil
}

func buildRGB11L1MonitorCheckpoint(tip RGB11L1ChainPoint,
	hashAt func(int64) (string, error)) (*rgb11L1MonitorCheckpoint, error) {

	if tip.Height < 0 || tip.Hash == "" || hashAt == nil {
		return nil, fmt.Errorf("invalid RGB11 L1 tip")
	}
	start := tip.Height - rgb11L1VolatileBlockCount
	if start < 0 {
		start = 0
	}
	blocks := make([]RGB11L1ChainPoint, 0, tip.Height-start+1)
	for height := start; height <= tip.Height; height++ {
		hash := tip.Hash
		if height != tip.Height {
			var err error
			hash, err = hashAt(height)
			if err != nil {
				return nil, fmt.Errorf("get RGB11 L1 block hash %d: %w", height, err)
			}
		}
		if hash == "" {
			return nil, fmt.Errorf("empty RGB11 L1 block hash at %d", height)
		}
		blocks = append(blocks, RGB11L1ChainPoint{Height: height, Hash: hash})
	}
	latestHash, err := hashAt(tip.Height)
	if err != nil {
		return nil, fmt.Errorf("verify RGB11 L1 tip hash %d: %w", tip.Height, err)
	}
	if latestHash != tip.Hash {
		return nil, fmt.Errorf("RGB11 L1 tip changed while building checkpoint")
	}
	return &rgb11L1MonitorCheckpoint{
		Version: rgb11L1MonitorCheckpointVersion,
		Tip:     tip,
		Blocks:  blocks,
	}, nil
}

func detectRGB11L1Reorg(previous *rgb11L1MonitorCheckpoint, current RGB11L1ChainPoint,
	hashAt func(int64) (string, error), onConflict ...func()) (*RGB11L1ReorgEvent, error) {

	if err := validateRGB11L1MonitorCheckpoint(previous); err != nil {
		return nil, err
	}
	if current.Height < 0 || current.Hash == "" || hashAt == nil {
		return nil, fmt.Errorf("invalid current RGB11 L1 tip")
	}
	if previous.Tip == current {
		return nil, nil
	}

	var common *RGB11L1ChainPoint
	marked := false
	for index := len(previous.Blocks) - 1; index >= 0; index-- {
		block := previous.Blocks[index]
		if block.Height > current.Height {
			continue
		}
		hash, err := hashAt(block.Height)
		if err != nil {
			return nil, fmt.Errorf("compare RGB11 L1 block hash %d: %w", block.Height, err)
		}
		if hash == "" && len(onConflict) != 0 {
			return nil, fmt.Errorf("missing Bitcoin hash at %d", block.Height)
		}
		if hash == block.Hash {
			copy := block
			common = &copy
			break
		}
		if len(onConflict) != 0 && !marked {
			onConflict[0]()
			marked = true
		}
	}
	if common != nil && *common == previous.Tip {
		return nil, nil
	}
	return &RGB11L1ReorgEvent{
		CommonAncestor: common,
		OldTip:         previous.Tip,
		NewTip:         current,
		Deep:           common == nil,
	}, nil
}

// Keep the wallet/account scope and use the wallet DB's environment/network
// prefix for the checkpoint name. Never read the old, unscoped checkpoint:
// it has no chain identity and cannot establish a reorg on the current chain.
func (p *rgb11Manager) l1MonitorMetadataKey() string {
	if p.Manager != nil && p.Manager.cfg != nil && p.Manager.cfg.Chain != "" {
		return dbNetworkKeyPrefix(p.Manager.cfg.Env, p.Manager.cfg.Chain) + rgb11L1MonitorMetadataKey
	}
	return dbNetworkKeyPrefix(_env, _chain) + rgb11L1MonitorMetadataKey
}

func (p *rgb11Manager) loadRGB11L1MonitorCheckpoint() (*rgb11L1MonitorCheckpoint, error) {
	if p == nil || p.projectionStore == nil {
		return nil, ErrRGB11Inconsistent
	}
	encoded, err := p.projectionStore.LoadLocalMetadata(p.l1MonitorMetadataKey())
	if err != nil {
		return nil, err
	}
	return decodeRGB11L1MonitorCheckpoint(encoded)
}

func (p *rgb11Manager) saveRGB11L1MonitorCheckpoint(checkpoint *rgb11L1MonitorCheckpoint) error {
	if p == nil || p.projectionStore == nil {
		return ErrRGB11Inconsistent
	}
	encoded, err := encodeRGB11L1MonitorCheckpoint(checkpoint)
	if err != nil {
		return err
	}
	return p.projectionStore.SaveLocalMetadata(p.l1MonitorMetadataKey(), encoded)
}

// handleL1Reorg deliberately reuses the single RGB chain reconciliation path.
// The monitor checkpoint is committed only after this operation succeeds, so a
// crash or transient evidence failure causes the same event to be retried.
func (p *rgb11Manager) handleL1Reorg(ctx context.Context,
	event *RGB11L1ReorgEvent) (*RGB11RefreshResult, error) {

	if p == nil || event == nil || event.OldTip.Hash == "" || event.NewTip.Hash == "" {
		return nil, ErrRGB11Inconsistent
	}
	p.setRGB11ReconciliationState("reorging")
	ctx = context.WithValue(ctx, rgb11ReplayKey{}, event)
	result, err := p.RefreshRGB11State(ctx)
	var isolated *rgb11IsolatedProofDamage
	if err != nil && !errors.As(err, &isolated) {
		p.setRGB11ReconciliationState("error")
		p.notifyRGB11ChainUpdate()
		return result, err
	}
	p.setRGB11ReconciliationState("idle")
	p.notifyRGB11ChainUpdate()
	return result, nil
}

func (p *Manager) handleRGB11L1MonitorTick(ctx context.Context) error {
	tip, err := p.readBitcoinMonitorTip()
	return errors.Join(err, p.reconcileRGB11AtTip(ctx, tip))
}

// The general Bitcoin evidence adapter can fail over for ordinary sends.
// Cold carrier observations must instead use precisely the endpoint that
// proved the wallet's frontier for this attempt.
func (p *Manager) prepareL1CarrierColdCheck(ctx context.Context, knownTips ...RGB11L1ChainPoint) (func([]string) (rgb11CarrierObservation, error), error) {
	tip, err := p.prepareL1CarrierColdFrontier(ctx)
	if err != nil {
		return nil, err
	}
	if tip != nil && len(knownTips) != 0 {
		known := knownTips[0]
		if known.Hash != "" && (tip.point.Height < known.Height ||
			(tip.point.Height == known.Height && tip.point.Hash != known.Hash)) {
			return nil, fmt.Errorf("Bitcoin source has not reached the locally observed RGB tip")
		}
	}
	return p.l1ColdObserver(ctx, tip)
}

func (p *Manager) l1ColdObserver(ctx context.Context, tip *bitcoinMonitorTip) (func([]string) (rgb11CarrierObservation, error), error) {
	if tip == nil {
		return p.rgbManager.observeRGB11Carriers, nil
	}
	evidence := p.rgbManager.evidence
	if current, indexerBased := evidence.(*indexerBitcoinEvidenceProvider); indexerBased && current != nil {
		evidence = &indexerBitcoinEvidenceProvider{client: tip.source, genesis: current.genesis}
	} else if p.cfg != nil {
		return nil, fmt.Errorf("cannot bind RGB11 cold evidence to its Bitcoin indexer")
	}
	batch, ok := evidence.(interface {
		GetUTXOs([]string) (map[string]*rgb11wallet.BitcoinUTXO, error)
	})
	if !ok {
		return nil, errRGB11BulkUnsupported
	}
	return func(points []string) (rgb11CarrierObservation, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var observed rgb11CarrierObservation
		var err error
		if source, ok := evidence.(*indexerBitcoinEvidenceProvider); ok {
			observed, err = source.getUTXOsCtx(ctx, points)
		} else {
			observed, err = batch.GetUTXOs(points)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var requestErr *rgb11BatchRequestFailure
		if errors.As(err, &requestErr) && shouldSwitchIndexer(requestErr.err) && p.l1IndexerClient.getActiveIndexer() == tip.source {
			// It is safe to prepare a different source only for the next
			// complete attempt, which rechecks its own height and branch.
			p.l1IndexerClient.selector()
		}
		if len(observed) != 0 {
			hash, checkErr := tip.hashAt(tip.point.Height)
			if checkErr != nil {
				return nil, checkErr
			}
			if hash != tip.point.Hash {
				return nil, fmt.Errorf("RGB11 cold carrier source changed branch during the batch")
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return observed, err
	}, nil
}

func (p *Manager) reconcileRGB11AtTip(ctx context.Context, tip *bitcoinMonitorTip, forkHint ...*l1CarrierFork) error {
	forcedRecovery := len(forkHint) != 0 && forkHint[0] != nil
	if p == nil || p.rgbManager == nil || p.l1IndexerClient == nil {
		if forcedRecovery {
			return ErrRGB11Inconsistent
		}
		return nil
	}
	// Probe only local work; a wallet with no projection or in-flight
	// transfers neither builds a scoped monitor nor requests past hashes.
	releaseRGB11Operation := p.beginRGB11Operation()
	if p.wallet == nil {
		releaseRGB11Operation()
		if forcedRecovery {
			return ErrRGB11WalletLocked
		}
		return nil
	}
	addresses := p.localL1AssetAddresses()
	evidence := p.rgbManager.evidence
	var standalone *localRGB11Account
	if len(addresses) == 0 {
		account, err := p.rgbManager.fixedRGB11ScopeAccount()
		if err != nil {
			releaseRGB11Operation()
			return err
		}
		standalone = &account
	}
	releaseRGB11Operation()

	if tip != nil {
		if forcedRecovery || !p.IsServerMode() {
			// Do not clear a known-fork marker with proofs read from a
			// different provider than the accepted replacement checkpoint.
			if current, ok := evidence.(*indexerBitcoinEvidenceProvider); ok && current != nil && tip.source != nil {
				evidence = &indexerBitcoinEvidenceProvider{client: tip.source, genesis: current.genesis}
			} else if p.IsServerMode() {
				return fmt.Errorf("cannot bind Core asset recovery to its Bitcoin indexer")
			}
		}
		copy := *tip
		copy.hashAt = shareRGB11HistoricalHashes(tip.point.Height, tip.hashAt)
		tip = &copy
		if !p.IsServerMode() && evidence != nil {
			ctx = context.WithValue(ctx, rgb11CandidateFactsKey{}, newRGB11CandidateEvidence(evidence))
		}
	}
	accounts := make([]localRGB11Account, 0, len(addresses))
	if standalone != nil {
		accounts = append(accounts, *standalone)
	}
	var workErr error
	for _, address := range addresses {
		view, err := p.localL1AssetView(address)
		if err != nil {
			workErr = errors.Join(workErr, fmt.Errorf("inspect local RGB11 monitor scope: %w", err))
			continue
		}
		if view == nil && forcedRecovery {
			workErr = errors.Join(workErr, ErrRGB11OperationScopeChanged)
			continue
		}
		if !rgb11MonitorHasLocalWork(view) || (forcedRecovery && len(view.points) == 0 && !view.pendingChain) {
			continue
		}
		if scope, ok := p.localRGB11ScopeForAddress(address); ok {
			if account, current := p.materializeLocalRGB11Scope(scope); current {
				accounts = append(accounts, account)
				continue
			}
		}
		if forcedRecovery {
			workErr = errors.Join(workErr, ErrRGB11OperationScopeChanged)
		}
	}
	monitorErr := workErr
	for _, account := range accounts {
		scoped, err := p.newScopedRGB11Manager(account)
		if err != nil {
			monitorErr = errors.Join(monitorErr, fmt.Errorf("open RGB11 monitor scope %d/%d: %w",
				account.WalletID, account.AccountIndex, err))
			continue
		}
		scoped.evidence = evidence
		selectScope := func() (*rgb11Manager, error) { return scoped, nil }
		var chainErr, proxyErr error
		if tip != nil {
			// Bitcoin confirmations of saved operations are local business
			// commits, even when the backup transport is offline.
			_, chainErr = runRGB11ManagedOperationWithManager(p, ctx, rgb11ManagedOperationReconcile, selectScope,
				func(manager *rgb11Manager) (struct{}, error) {
					view, err := manager.localL1AssetView()
					if err != nil || view == nil || (len(view.points) == 0 && !view.pendingChain) {
						return struct{}{}, err
					}
					var forced *RGB11L1ReorgEvent
					if forcedRecovery {
						hint := forkHint[0]
						forced = &RGB11L1ReorgEvent{OldTip: RGB11L1ChainPoint(hint.OldTip), NewTip: tip.point}
						if hint.Ancestor.valid() {
							ancestor := RGB11L1ChainPoint(hint.Ancestor)
							forced.CommonAncestor = &ancestor
						}
					}
					return struct{}{}, manager.handleL1MonitorTick(ctx, tip.point, tip.hashAt, forced, tip)
				})
		}
		// Proxy delivery can still sign, transmit or broadcast; it needs the
		// original write authorization and is never part of fork recovery.
		if !forcedRecovery {
			view, viewErr := scoped.localL1AssetView()
			proxyErr = viewErr
			if viewErr == nil && view != nil && view.pendingProxy &&
				scoped.rgb11ScopeState().coldStartup != rgb11ColdObservePending {
				_, proxyErr = runRGB11ManagedOperationWithManager(p, ctx, rgb11ManagedOperationRefresh, selectScope,
					func(manager *rgb11Manager) (struct{}, error) {
						return struct{}{}, manager.followRGB11Proxy(ctx)
					})
			}
		}
		err = errors.Join(chainErr, proxyErr)
		if err != nil {
			monitorErr = errors.Join(monitorErr, fmt.Errorf("monitor RGB11 scope %d/%d: %w",
				account.WalletID, account.AccountIndex, err))
		}
	}
	return monitorErr
}

func rgb11MonitorHasLocalWork(view *l1AssetView) bool {
	// Historical carriers have a reorg obligation even when the current
	// account balance is zero. Empty scopes do not have that obligation.
	return view != nil && (len(view.points) != 0 || view.pendingChain || view.pendingProxy)
}

func shareRGB11HistoricalHashes(tipHeight int64, lookup func(int64) (string, error)) func(int64) (string, error) {
	byHeight := make(map[int64]string)
	return func(height int64) (string, error) {
		if height >= tipHeight {
			// A final tip read belongs to each checkpoint's verification,
			// not to this pass's cached historical observations.
			return lookup(height)
		}
		if hash := byHeight[height]; hash != "" {
			return hash, nil
		}
		hash, err := lookup(height)
		if err == nil && hash != "" {
			byHeight[height] = hash
		}
		return hash, err
	}
}

func (p *rgb11Manager) handleL1MonitorTick(ctx context.Context, current RGB11L1ChainPoint,
	hashAt func(int64) (string, error), forced *RGB11L1ReorgEvent, accepted ...*bitcoinMonitorTip) error {
	if p == nil || p.Manager == nil || p.projectionStore == nil {
		return nil
	}
	client := !p.accountManagementOwner().IsServerMode()
	state := p.rgb11ScopeState()
	if forced != nil {
		if client && (state.coldStartup == rgb11ColdAwaitAccount || state.coldAligned != nil) {
			p.markRGB11ClientFork()
			return errL1BranchRecoveryInProgress
		}
		// Bind the actual candidate resolver (including publication-time
		// evidence checks) to the consumer's accepted branch. Building
		// the later local monitor checkpoint is not enough.
		ctx = context.WithValue(ctx, rgb11RecoveryAnchorKey{}, forced.NewTip)
		if _, err := p.handleL1Reorg(ctx, forced); err != nil {
			return err
		}
		checkpoint, err := buildRGB11L1MonitorCheckpoint(current, hashAt)
		if err != nil {
			return err
		}
		return p.saveRGB11L1MonitorCheckpoint(checkpoint)
	}

	healthy := ctx
	if ctx != nil && client && len(accepted) == 1 && accepted[0] != nil && accepted[0].point == current {
		healthy = context.WithValue(ctx, rgb11MonitorRefreshKey{}, true)
	}
	if client && (state.coldStartup == rgb11ColdAwaitAccount) {
		// Keep the same former Await scope/checkpoint protected until either
		// account import or its exact existing cold check has finished.
		return nil
	}
	if state.coldAligned != nil {
		woke := false
		if state.coldRetry != nil && len(accepted) == 1 && accepted[0] != nil && accepted[0].point == current {
			owner := p.accountManagementOwner()
			owner.mutex.RLock()
			owner.l1CarrierFrontierMu.Lock()
			now, err := owner.l1PublicationViewLocked()
			if ctx.Err() == nil && err == nil && !now.pending.valid() &&
				owner.l1CarrierRewinds == 0 && owner.l1CarrierApplyActive == 0 &&
				p.coldAlignedCurrent(state.coldAligned.notice) && owner.alignedNoticeCurrentLocked(state.coldAligned.notice) {
				woke = p.scopeStates.wakeColdAlignedTip(p.rgb11ScopeKey(), state.coldAligned, current, now)
			}
			owner.l1CarrierFrontierMu.Unlock()
			owner.mutex.RUnlock()
		}
		if woke {
			// Any queued retry starts after the original monitor has released its gates.
			defer p.accountManagementOwner().startReadyRGB11ColdCheck()
		}
	}
	previous, err := p.loadRGB11L1MonitorCheckpoint()
	if err != nil {
		state := p.rgb11ScopeState()
		if client && errors.Is(err, indexer.ErrKeyNotFound) && state.coldStartup == rgb11ColdObservePending &&
			state.firstAnchor != nil && len(accepted) == 1 {
			return p.verifyFirstRGB11Anchor(ctx, accepted[0], state.firstAnchor)
		}
		reconciled := false
		if !errors.Is(err, indexer.ErrKeyNotFound) {
			if client {
				p.setRGB11ReconciliationState("error")
				return err // corrupted metadata is not a fork or permission to replace it
			}
			// A corrupt device-local checkpoint cannot establish a common ancestor.
			// Reconcile fail-closed, then replace it with a fresh chain window.
			event := &RGB11L1ReorgEvent{OldTip: current, NewTip: current, Deep: true}
			if _, reconcileErr := p.handleL1Reorg(ctx, event); reconcileErr != nil {
				return errors.Join(err, reconcileErr)
			}
			reconciled = true
		}
		if state.coldAligned != nil {
			return nil
		}
		if !reconciled {
			if err := p.refreshRGB11OnHealthyTip(healthy); err != nil {
				return err
			}
		}
		if client && p.coldCarrierCheckPending() {
			return nil
		}
		checkpoint, buildErr := buildRGB11L1MonitorCheckpoint(current, hashAt)
		if buildErr != nil {
			return buildErr
		}
		return p.saveRGB11MonitorTick(checkpoint, false)
	}

	if previous.Tip == current {
		if state.coldAligned != nil {
			return nil
		}
		// The block hashes are unchanged. Mempool state can still change.
		if err := p.refreshRGB11OnHealthyTip(healthy); err != nil {
			return err
		}
		return p.finishRGB11PendingStartup(ctx, nil)
	}
	if current.Height < previous.Tip.Height {
		if client {
			return nil // a lower client source cannot authorize a rewind
		}
		first := previous.Blocks[0].Height
		if current.Height >= first && previous.Blocks[current.Height-first] == current {
			// The provider is behind on the same branch, not reporting a fork.
			return nil
		}
	}

	var onConflict []func()
	if client {
		onConflict = append(onConflict, p.markRGB11ClientFork)
	}
	event, err := detectRGB11L1Reorg(previous, current, hashAt, onConflict...)
	if err != nil {
		return err
	}
	if event != nil && client {
		if state.coldAligned != nil && (len(accepted) != 1 || accepted[0] == nil || accepted[0].point != current) {
			return errL1BranchRecoveryInProgress
		}
		return p.reconcileClientRGB11Fork(ctx, event, hashAt, previous, state.coldAligned)
	} else if event != nil {
		result, reconcileErr := p.handleL1Reorg(ctx, event)
		if reconcileErr != nil {
			return reconcileErr
		}
		Log.Warningf("RGB11 L1 reorg handled old=%d:%s new=%d:%s deep=%v reorged=%d conflicted=%d",
			event.OldTip.Height, event.OldTip.Hash, event.NewTip.Height, event.NewTip.Hash,
			event.Deep, result.Reorged, result.Conflicted)
	} else if state.coldAligned != nil {
		return nil
	} else if err := p.refreshRGB11OnHealthyTip(healthy); err != nil {
		return err
	}
	checkpointHashAt := hashAt
	if event == nil {
		// detectRGB11L1Reorg matched the previous tip on the current
		// chain; the hashes below it are already known. Keep the builder's
		// independent check of the new tip after reading new blocks.
		first := previous.Blocks[0].Height
		checkpointHashAt = func(height int64) (string, error) {
			if height >= first && height <= previous.Tip.Height {
				return previous.Blocks[height-first].Hash, nil
			}
			return hashAt(height)
		}
	}
	checkpoint, err := buildRGB11L1MonitorCheckpoint(current, checkpointHashAt)
	if err != nil {
		return err
	}
	if event == nil && p.rgb11ScopeState().coldStartup == rgb11ColdObservePending {
		return p.finishRGB11PendingStartup(ctx, checkpoint)
	}
	return p.saveRGB11MonitorTick(checkpoint, true)
}

func (p *rgb11Manager) verifyFirstRGB11Anchor(ctx context.Context, tip *bitcoinMonitorTip, auth *accountSyncNotice) error {
	if ctx == nil {
		ctx = context.Background()
	}
	source, ok := p.evidence.(*indexerBitcoinEvidenceProvider)
	if !ok || source == nil || tip == nil || tip.source == nil || source.client != tip.source {
		return ErrRGB11Inconsistent
	}
	pending, err := p.hasPendingRGB11ChainReconciliation()
	if err != nil {
		return err
	}
	owner := p.accountManagementOwner()
	first := &rgb11FirstAnchor{auth: auth, tip: tip, scope: p.rgb11ScopeKey(),
		epoch: owner.l1CarrierReorgEpoch.Load(), pending: pending}
	owner.mutex.RLock()
	authorized := p.firstRGB11AnchorCurrent(first)
	owner.mutex.RUnlock()
	if !authorized {
		if pending {
			return p.refreshRGB11OnHealthyTip(ctx)
		}
		return nil
	}
	ctx = context.WithValue(ctx, rgb11FirstAnchorKey{}, first)
	ctx = context.WithValue(ctx, rgb11ChainObservationKey{}, true)
	// Do not route through the ordinary pending-only helper: the transfer
	// may already have settled, and a nil no-op cannot prove a first anchor.
	if _, err := p.refreshRGB11State(ctx); err != nil {
		if errors.Is(err, errRGB11FirstAnchorPending) {
			return nil // the original next tick may obtain complete evidence
		}
		return err
	}
	p.setRGB11ReconciliationState("idle")
	// Leave the gate in Observe. The next normal tick must recognize the
	// saved checkpoint before the existing current-view release.
	return nil
}

// The caller holds the owner catalog mutex, before taking Locker/frontier.
func (p *rgb11Manager) firstRGB11AnchorCurrent(first *rgb11FirstAnchor) bool {
	owner := p.accountManagementOwner()
	state := p.rgb11ScopeState()
	return state.coldStartup == rgb11ColdObservePending && state.firstAnchor == first.auth &&
		first.auth != nil && first.scope == p.rgb11ScopeKey() && owner.rgbManager != nil &&
		owner.rgbManager.scopeStates == p.scopeStates && owner.accountNoticeCurrentLocked(*first.auth) &&
		owner.alignedNoticeCurrentLocked(*first.auth) &&
		p.checkRGB11CatalogIDLocked(owner) == nil &&
		owner.checkAccountRestore(first.auth.provider, first.auth.scope) == nil &&
		owner.checkAccountRestore("wallets", AccountManagedDataGlobalScope) == nil
}

// Only the regular monitor, after matching the saved checkpoint and running
// its existing pending reconciliation, can release this startup hold.
func (p *rgb11Manager) finishRGB11PendingStartup(ctx context.Context, checkpoint *rgb11L1MonitorCheckpoint) error {
	if p.rgb11ScopeState().coldStartup != rgb11ColdObservePending {
		return nil
	}
	view := p.rgb11AlignedColdView()
	if view == nil || view.pendingChain {
		return nil
	}
	owner := p.accountManagementOwner()
	auth := p.rgb11ScopeState().firstAnchor
	if auth != nil {
		owner.mutex.RLock()
		if !p.firstRGB11AnchorCurrent(&rgb11FirstAnchor{auth: auth, scope: p.rgb11ScopeKey()}) {
			owner.mutex.RUnlock()
			return nil
		}
	}
	owner.l1CarrierFrontierMu.Lock()
	state := p.rgb11ScopeState()
	ready := state.coldStartup == rgb11ColdObservePending && state.ReconciliationState == "idle" &&
		state.firstAnchor == auth && (ctx == nil || ctx.Err() == nil)
	var err error
	if ready && checkpoint != nil {
		err = p.saveRGB11L1MonitorCheckpoint(checkpoint)
	}
	if ready && err == nil {
		ready = p.scopeStates.finishAlignedColdStartup(p.rgb11ScopeKey(), view, rgb11ColdObservePending, nil)
	}
	owner.l1CarrierFrontierMu.Unlock()
	if auth != nil {
		owner.mutex.RUnlock()
	}
	if ready && err == nil {
		p.notifyRGB11ChainUpdate()
	}
	return err
}

func (p *rgb11Manager) saveRGB11MonitorTick(checkpoint *rgb11L1MonitorCheckpoint, ack bool) error {
	owner := p.accountManagementOwner()
	if owner.IsServerMode() {
		return p.saveRGB11L1MonitorCheckpoint(checkpoint)
	}
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	// A cold check can start while the monitor is awaiting hashes. The
	// provisional tip must never become that check's pre-existing anchor.
	if p.coldCarrierCheckPending() {
		return nil
	}
	if err := p.saveRGB11L1MonitorCheckpoint(checkpoint); err != nil {
		return err
	}
	if ack {
		p.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) { state.ReconciliationState = "idle" })
	}
	return nil
}

func (p *rgb11Manager) markRGB11ClientFork() {
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	p.setRGB11ReconciliationState("reorging")
}

// Called at the local projection CAS with Locker held. The frontier protects
// the checkpoint comparison through Flush and the resulting RAM publication.
func (p *rgb11Manager) stageRGB11ForkCommit(batch indexer.WriteBatch, fork *rgb11ForkCommit) (func(bool), error) {
	raw, err := encodeRGB11L1MonitorCheckpoint(fork.after)
	if err != nil {
		return nil, err
	}
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	release := owner.l1CarrierFrontierMu.Unlock
	// Startup masks spendability until the pending send settles. Check the
	// underlying carrier state here so the monitor can perform that settlement.
	scope := p.rgb11ScopeKey()
	p.scopeStates.mu.RLock()
	state := p.scopeStates.states[scope]
	p.scopeStates.mu.RUnlock()
	if state.ReconciliationState != "reorging" || rgb11ColdCarrierScopeUnverified(state.ColdCarrierCheck) ||
		state.coldStartup != 0 && (state.coldStartup != rgb11ColdObservePending || state.firstAnchor != nil) {
		release()
		return nil, errL1BranchRecoveryInProgress
	}
	current, err := p.loadRGB11L1MonitorCheckpoint()
	if err == nil && (current.Tip != fork.before.Tip || !slices.Equal(current.Blocks, fork.before.Blocks)) {
		err = errRGB11StaleLocal
	}
	if err == nil {
		err = p.projectionStore.StageLocalMetadata(batch, p.l1MonitorMetadataKey(), raw)
	}
	if err != nil {
		release()
		return nil, err
	}
	return func(committed bool) {
		if committed {
			p.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) { state.ReconciliationState = "idle" })
		}
		release()
	}, nil
}

// A client compares only known assignments and signed wallet consumers. A
// height-only checkpoint cannot locate a missing transaction or certify a
// different confirmed witness. Keep custody and retry the existing scope.
func (p *rgb11Manager) reconcileClientRGB11Fork(ctx context.Context, event *RGB11L1ReorgEvent,
	hashAt func(int64) (string, error), previous *rgb11L1MonitorCheckpoint, cold *rgb11ColdAuth) error {
	if event.CommonAncestor == nil {
		return errL1BranchRecoveryInProgress
	}
	var frontier *l1PublicationView
	if cold != nil {
		var err error
		frontier, err = p.captureRGB11PublicationView(p.evidence)
		if err != nil || frontier == nil || frontier.core {
			return errL1BranchRecoveryInProgress
		}
	}
	id, err := p.RGB11WalletID()
	if err != nil {
		return err
	}
	splices := rgb11ForkSplices{before: previous}
	current, err := p.readRGBWindow(id, rgbSelection{fork: event, refresh: true, clientForkSplices: &splices})
	if err != nil {
		return err
	}
	view, err := rgb11wallet.SplitLocalProjection(current.ProjectionRecords, p.rgb11ScopeState().ProofFaults...)
	if err != nil {
		return err
	}
	historyOnly := p.rgb11HistoryOnlyReceives(current, view)
	proofs := view.Proofs
	// Healthy scopes may have tracker entries from separate status/raw
	// requests. A fork uses only pairs from its own fixed-source pass.
	facts := newRGB11CandidateEvidence(p.evidence)
	facts.pairedTx = true
	ctx = context.WithValue(ctx, rgb11CandidateFactsKey{}, facts)
	statuses := make(map[string]*rgb11wallet.BitcoinTxStatus)
	ancestor := event.CommonAncestor.Height
	stableSpends, err := p.rgb11ForkLocker(view.Faults, proofs, ancestor)
	if err != nil {
		return err
	}
	forkSpends := make(map[string]int64)
	unknown := false
	observe := func(id string) *rgb11wallet.BitcoinTxStatus {
		if status, seen := statuses[id]; seen {
			return status
		}
		status, err := facts.GetTxStatus(id)
		if err != nil || !validRGB11ObservedTxStatus(status, id) || (!status.InMempool && !status.Confirmed) {
			status = nil
		} else if status.Confirmed {
			if status.BlockHeight <= 0 || status.BlockHeight > event.NewTip.Height || status.BlockHash == "" {
				status = nil
			} else if hash, err := hashAt(status.BlockHeight); err != nil || hash != status.BlockHash {
				status = nil
			}
		}
		statuses[id] = status
		return status
	}
	journals, err := rgb11wallet.PendingTransfersFromProjectionSnapshot(view.Records)
	if err != nil {
		return err
	}
	work := view.Records
	recovered, err := p.resolveForkConflicts(ctx, event, current, view, journals, observe)
	if err != nil {
		return err
	}
	if recovered != nil {
		if cold != nil {
			return errL1BranchRecoveryInProgress
		}
		work = recovered.snapshot.ProjectionRecords
		journals, err = rgb11wallet.PendingTransfersFromProjectionSnapshot(work)
		if err != nil {
			return err
		}
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(work)
	if err != nil {
		return err
	}
	activeInputs := rgb11ReservedInputOutpoints(transfers)
	knownSends := make(map[string]string)
	for _, state := range transfers {
		if state.Direction == "send" && state.Status == "settled" {
			for _, point := range state.InputOutPoints {
				knownSends[point] = state.WitnessTxID
			}
		}
	}
	receives := rgb11ReceiveWitnesses(transfers)
	signed := make(map[string]*rgb11wallet.PendingTransfer, len(journals))
	for _, journal := range journals {
		if journal.State.Direction == "send" && len(journal.SignedTx) != 0 {
			signed[journal.State.WitnessTxID] = journal
		}
	}
	sendOwners := make(map[string]string)
	sendChanges := make(map[string]string)
	sendSpends := make(map[string]*rgb11wallet.BitcoinTxStatus)
	verifiedSpends := make(map[string]*rgb11wallet.BitcoinTxStatus)
	confirmedSends := make(map[string]*rgb11wallet.PendingTransfer)
	seenSends := make(map[string]bool)
	for _, journal := range journals {
		state := &journal.State
		restored := recovered != nil && recovered.work.transfers[state.TransferID]
		if (!restored && !rgb11ForkSendPending(journal)) || seenSends[state.WitnessTxID] {
			continue
		}
		if restored {
			// The resolver has already authenticated the batch and its change.
			// Only a mined original can retire the input leases below.
			if state.Status == "pending" {
				continue
			}
			if state.Status != "settled" {
				return errL1BranchRecoveryInProgress
			}
		}
		if err := checkRGB11PendingTxInputs(journal, true); err != nil {
			unknown = true
			continue
		}
		if !rgb11PendingHasWitness(journal) {
			// The attempt is persisted before signing. Leave that intent and
			// its leases in place without treating it as an on-chain send.
			unknown = unknown || state.Status != rgb11StatusBroadcastAttempted
			continue
		}
		seenSends[state.WitnessTxID] = true
		status := observe(state.WitnessTxID)
		if status == nil || !bytes.Equal(journal.SignedTx, facts.rawTxs[state.WitnessTxID]) {
			unknown = true
			continue
		}
		if !status.Confirmed || status.Confirmations < max(1, int64(state.MinConfirmations)) {
			continue
		}
		if !restored {
			next, err := p.buildRGB11ForkSend(ctx, work, journal, proofs, status)
			if err != nil {
				unknown = true
				continue
			}
			work = next
		}
		for _, point := range state.InputOutPoints {
			if sendOwners[point] != "" || view.Points[point] {
				return errL1BranchRecoveryInProgress
			}
			sendOwners[point] = journal.ReservationID
			sendSpends[point] = status
		}
		for _, point := range rgb11PendingChangeOutpoints(journal) {
			sendChanges[point] = journal.ReservationID
		}
		confirmedSends[status.TxID] = journal
	}
	var workReceipts map[string]*rgb11wallet.ValidationReceipt
	if len(confirmedSends) != 0 || recovered != nil {
		proofs, err = rgb11wallet.ProofsFromProjectionSnapshot(work)
		if err != nil {
			return err
		}
		workReceipts, err = rgb11wallet.ValidationReceiptsFromProjectionSnapshot(work)
		if err != nil {
			return err
		}
		view.Outputs, err = rgb11wallet.OutputsFromProjectionSnapshot(work)
		if err != nil {
			return err
		}
	}
	histories := make(map[string]*rgb11wallet.ValidationReceipt)
	rechecked := make(map[rgb11RecvRef]int64)
	requirements := rgb11ProofConfirmationRequirements(transfers)
	var updates []rgb11wallet.SnapshotProofUpdate
	for _, proof := range proofs {
		if proof.Status == "orphaned" {
			continue
		}
		ref := rgb11ProofRecvRef(proof)
		assignment, linked := receives[ref]
		stable, recorded := stableSpends[proof.OutPoint]
		stableSpend := proof.Status == "spending" && stable
		consumer := sendSpends[proof.OutPoint]
		if inputs := splices.inputs[proof.OutPoint]; consumer == nil && len(inputs) != 0 &&
			view.Outputs[proof.OutPoint] != nil && !stableSpend &&
			knownSends[proof.OutPoint] == "" {
			var mined *rgb11wallet.BitcoinTxStatus
			for _, input := range inputs {
				if activeInputs[proof.OutPoint] || input.source.AssetName != proof.AssetName {
					continue
				}
				status := observe(input.txid)
				if status == nil || !status.Confirmed || !bytes.Equal(splices.witnesses[input.txid], facts.rawTxs[input.txid]) {
					continue
				}
				root, err := p.ownSpliceRoot(input.source)
				if err != nil || root.receipt != proof.ValidationHash {
					continue
				}
				if mined != nil && mined.TxID != status.TxID {
					mined = nil
					break
				}
				mined = status
			}
			if mined == nil {
				unknown = true
				continue
			}
			consumer = mined
		} else if consumer == nil && len(inputs) == 0 && !recorded && proof.Status == "spending" &&
			!activeInputs[proof.OutPoint] && knownSends[proof.OutPoint] == "" && !view.Points[proof.OutPoint] {
			// A restored splice change can outlive the previous splice's local
			// spend marker. Its producer is only a hint: prove the exact VIN
			// on the common chain before including it in the same fork commit.
			for point, sources := range splices.inputs {
				if !slices.ContainsFunc(sources, func(input rgb11ForkSpliceInput) bool {
					return input.source.AssetName == proof.AssetName && len(splices.witnesses[input.txid]) != 0
				}) {
					continue
				}
				id := allocationOutpointTxID(point)
				status := observe(id)
				if status == nil || !status.Confirmed || status.BlockHeight > ancestor {
					continue
				}
				if _, ok := verifyRGB11ExpectedSpend(facts, proof.OutPoint, id); ok {
					consumer = status
					break
				}
			}
		}
		if consumer != nil {
			if proof.Status != "spending" {
				updates = append(updates, rgb11wallet.SnapshotProofUpdate{OutPoint: proof.OutPoint,
					AssetName: proof.AssetName, Status: "spending", Confirmations: proof.Confirmations})
				spent := *proof
				spent.Status = "spending"
				proof = &spent
			}
			forkSpends[proof.OutPoint] = consumer.BlockHeight
			verifiedSpends[proof.OutPoint] = consumer
			stableSpend = true
		}
		var archive *rgb11SpliceRecipientCompletion
		if raw, err := p.Manager.db.Read(rgb11SpliceRecipientCompleteKey(proof.OutPoint)); err == nil {
			archive, err = readRGB11SpliceCompletion(raw)
			if err != nil {
				unknown = true
				continue
			}
		} else if !errors.Is(err, indexer.ErrKeyNotFound) {
			return err
		}
		if archive != nil && archive.Mined.Height <= ancestor && proof.Status != "spending" {
			continue // the archived complete witness already has a common-chain anchor
		}
		if proof.Status != "spending" && proof.Confirmations <= 0 && !linked &&
			(archive == nil || archive.Mined.Height <= ancestor) && confirmedSends[proof.WitnessTxID] == nil {
			continue
		}
		id := proof.WitnessTxID
		if stableSpend && !linked {
			continue // the exact carrier spend was already applied on the common chain
		}
		if proof.Status == "spending" && !stableSpend {
			id = knownSends[proof.OutPoint]
		} else if linked {
			id = assignment
		} else if id == "" {
			id = allocationOutpointTxID(proof.OutPoint)
		}
		if id == "" {
			unknown = true
			continue
		}
		status := observe(id)
		if witness, splice := splices.witnesses[id]; splice &&
			(status == nil || !status.Confirmed || !bytes.Equal(witness, facts.rawTxs[id])) {
			unknown = true
			continue
		}
		if archive != nil && archive.Mined.Height > ancestor && status != nil && proof.Status != "spending" {
			if status.Confirmed {
				if proof.Confirmations > 0 && status.BlockHeight == archive.Mined.Height &&
					status.BlockHash == archive.Mined.Hash && bytes.Equal(facts.rawTxs[id], archive.Witness) {
					continue
				}
				if cold != nil {
					return errL1BranchRecoveryInProgress // This path can write a splice proof.
				}
				done, err := p.refreshClientSpliceAnchor(ctx, event.NewTip, hashAt, proof, archive)
				if done && err == nil {
					return errRGB11StaleLocal // this exact proof committed; reload the scope on the next tick
				}
				unknown = true
				if !errors.Is(err, ErrRGB11AssetPreservation) {
					continue // unavailable exact evidence cannot change projection bytes
				}
			} else {
				unknown = true // keep observing this archived target until confirmation
			}
			if proof.Confirmations > 0 && (proof.Status == "valid" || proof.Status == "settled") {
				updates = append(updates, rgb11wallet.SnapshotProofUpdate{OutPoint: proof.OutPoint,
					AssetName: proof.AssetName, Status: "valid", Confirmations: 0})
			}
			continue
		}
		if status == nil {
			unknown = true
			continue
		}
		if status.Confirmed {
			if proof.Status == "spending" && !stableSpend {
				// A retired input can stay retired only if our saved full
				// spending witness still exists on the replacement branch.
				if status.BlockHeight > ancestor {
					raw, rawErr := facts.GetRawTx(id)
					own := signed[id]
					if rawErr != nil || own == nil || checkRGB11PendingTxInputs(own, true) != nil ||
						!bytes.Equal(own.SignedTx, raw) || !containsString(own.State.InputOutPoints, proof.OutPoint) {
						unknown = true
						continue
					}
				}
				if !linked {
					continue
				}
				status = observe(assignment)
				if status == nil || !status.Confirmed {
					unknown = true
					continue
				}
			}
			if status.BlockHeight <= ancestor && proof.Confirmations > 0 {
				continue
			}
			own := signed[status.TxID]
			var changeReceipt *rgb11wallet.ValidationReceipt
			if pending := confirmedSends[status.TxID]; pending != nil &&
				pending.ReservationID == sendChanges[proof.OutPoint] && rgb11ForkChangeProof(pending, proof) {
				own = pending
				changeReceipt = workReceipts[proof.ConsignmentHash]
				if changeReceipt == nil {
					unknown = true
					continue
				}
			}
			if !p.checkRGB11ForkProof(ctx, facts, histories, own, proof,
				view.Outputs[proof.OutPoint], status.TxID, changeReceipt) {
				unknown = true
				continue
			}
			rechecked[ref] = status.Confirmations
			if proof.Status == "valid" || proof.Status == "settled" {
				state := "valid"
				if status.Confirmations >= max(1, requirements[proof.OutPoint]) {
					state = "settled"
				}
				if state != proof.Status || proof.Confirmations != status.Confirmations {
					updates = append(updates, rgb11wallet.SnapshotProofUpdate{OutPoint: proof.OutPoint,
						AssetName: proof.AssetName, Status: state, Confirmations: status.Confirmations})
				}
			}
			continue
		}
		if status.InMempool && (proof.Status == "valid" || proof.Status == "settled") {
			updates = append(updates, rgb11wallet.SnapshotProofUpdate{OutPoint: proof.OutPoint,
				AssetName: proof.AssetName, Status: "valid", Confirmations: 0})
		} else if status.InMempool {
			unknown = true // a retired input needs its specific consumer recovery
		}
	}
	if len(updates) != 0 {
		work, err = rgb11wallet.UpdateProjectionSnapshotProofs(work, updates)
		if err != nil {
			return err
		}
	}
	transferChanged := recovered != nil
	for _, state := range transfers {
		if state.Direction != "receive" || state.Status != "settled" && state.Status != "pending" {
			continue
		}
		if historyOnly[state.TransferID] {
			continue
		}
		status := statuses[state.WitnessTxID]
		if state.Status == "settled" && status == nil {
			status = observe(state.WitnessTxID)
		}
		if status == nil {
			unknown = unknown || state.Status == "settled"
			continue
		}
		nextState := state.Status
		if status.InMempool {
			nextState = "pending"
		} else if status.BlockHeight > ancestor || state.Status == "pending" {
			checked := len(state.OutputOutPoints) != 0
			for _, point := range state.OutputOutPoints {
				ref := rgb11RecvRef{point, state.ConsignmentHash, state.Asset.Name}
				checked = checked && rechecked[ref] == status.Confirmations && receives[ref] == state.WitnessTxID
			}
			if checked {
				nextState = "pending"
				if status.Confirmations >= max(1, int64(state.MinConfirmations)) {
					nextState = "settled"
				}
			} else if state.Status == "settled" {
				unknown = true
			}
		}
		if nextState != state.Status {
			state.Status = nextState
			work, err = rgb11wallet.UpsertLocalTransfer(work, state)
			if err != nil {
				return err
			}
			transferChanged = true
		}
	}
	checkTip := func() error {
		if recovered != nil {
			if err := recovered.checkEvidence(); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		hash, err := hashAt(event.NewTip.Height)
		if err != nil || hash != event.NewTip.Hash {
			return errL1BranchRecoveryInProgress
		}
		return nil
	}
	if len(view.Faults) != 0 {
		if _, err := p.rgb11ForkLocker(view.Faults, nil, ancestor); err != nil {
			return err
		}
	}
	if cold != nil {
		// The cold handoff can acknowledge only a proved, effect-free fork.
		// Never publish changes to proofs, transfers or input reservations here.
		if unknown || len(updates) != 0 || transferChanged || len(forkSpends) != 0 {
			return errL1BranchRecoveryInProgress
		}
		checkpoint, err := buildRGB11L1MonitorCheckpoint(event.NewTip, hashAt)
		if err != nil {
			return err
		}
		if err := p.saveRGB11ColdFork(ctx, cold, *frontier, current, previous, checkpoint); err != nil {
			return err
		}
		p.accountManagementOwner().startReadyRGB11ColdCheck()
		return nil
	}
	var forkCommit *rgb11ForkCommit
	if len(forkSpends) != 0 || recovered != nil {
		if unknown {
			return errL1BranchRecoveryInProgress
		}
		checkpoint, err := buildRGB11L1MonitorCheckpoint(event.NewTip, hashAt)
		if err != nil {
			return err
		}
		forkCommit = &rgb11ForkCommit{before: previous, after: checkpoint, ancestor: ancestor,
			sendOwners: sendOwners, sendChanges: sendChanges, spends: verifiedSpends}
	}
	if len(updates) != 0 || transferChanged || len(forkSpends) != 0 {
		next := *current
		next.ProjectionRecords, err = view.Merge(work)
		if err != nil {
			return err
		}
		if err := p.commitRGB11LocalChecked(ctx, current, &next, forkSpends, false, forkCommit, checkTip); err != nil {
			return err
		}
		p.notifyRGB11ChainUpdate()
	} else if err := checkTip(); err != nil {
		return err
	}
	if unknown {
		return errL1BranchRecoveryInProgress
	}
	if forkCommit != nil {
		return nil // the projection batch already acknowledged the replacement checkpoint
	}
	checkpoint, err := buildRGB11L1MonitorCheckpoint(event.NewTip, hashAt)
	if err != nil {
		return err
	}
	return p.saveRGB11MonitorTick(checkpoint, true)
}

func (p *rgb11Manager) saveRGB11ColdFork(ctx context.Context, auth *rgb11ColdAuth, frontier l1PublicationView,
	snapshot *RGB11WalletSnapshot, before, after *rgb11L1MonitorCheckpoint) error {
	owner := p.accountManagementOwner()
	release := p.beginRGB11ReservationRead()
	defer release()
	owner.mutex.RLock()
	defer owner.mutex.RUnlock()
	if !p.coldAlignedCurrent(auth.notice) || !owner.coldSignedAligned(auth.notice) ||
		owner.checkAccountRestore("wallets", AccountManagedDataGlobalScope) != nil ||
		owner.checkAccountWriteLocked(auth.notice.provider, auth.notice.scope) != nil {
		return errRGB11StaleLocal
	}
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	now, err := owner.l1PublicationViewLocked()
	if err != nil || now != frontier || now.pending.valid() ||
		owner.l1CarrierRewinds != 0 || owner.l1CarrierApplyActive != 0 {
		return errRGB11StaleLocal
	}
	checkpoint, err := p.loadRGB11L1MonitorCheckpoint()
	if err != nil || checkpoint.Version != before.Version || checkpoint.Tip != before.Tip ||
		!slices.Equal(checkpoint.Blocks, before.Blocks) {
		return errRGB11StaleLocal
	}
	r, key := p.scopeStates, p.rgb11ScopeKey()
	r.mu.RLock()
	rev := r.revisions[key]
	r.mu.RUnlock()
	if err := snapshot.CheckWindow(p.Manager.db, key, rev, snapshot); err != nil {
		return errRGB11StaleLocal
	}
	return p.scopeStates.finishColdFork(p.rgb11ScopeKey(), auth, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return p.saveRGB11L1MonitorCheckpoint(after)
	})
}

// An external spend quarantines the carrier and invalidates the ACK. A fork
// can displace that spend without leaving an active send for the normal
// monitor. Recheck only signed consumers of quarantined inputs in this window.
func (p *rgb11Manager) resolveForkConflicts(ctx context.Context, event *RGB11L1ReorgEvent,
	current *RGB11WalletSnapshot, view *rgb11wallet.LocalProjection, journals []*rgb11wallet.PendingTransfer,
	observe func(string) *rgb11wallet.BitcoinTxStatus) (*rgb11ResolvedRecoveryProjection, error) {
	depth := event.OldTip.Height - event.CommonAncestor.Height
	if event.Deep || depth < 1 || depth > rgb11L1VolatileBlockCount {
		return nil, errL1BranchRecoveryInProgress
	}
	quarantined := make(map[string]bool)
	for _, proof := range view.Proofs {
		if proof.Status == "inconsistent" {
			quarantined[proof.OutPoint] = true
		}
	}
	if len(quarantined) == 0 {
		return nil, nil
	}
	facts := rgb11TrackedCandidateFacts(ctx)
	selection := newRGB11LocalWork(ctx)
	byID := make(map[string]*rgb11wallet.PendingTransfer)
	for _, row := range journals {
		byID[row.State.TransferID] = row
	}
	for _, row := range journals {
		state := &row.State
		if row.ChannelSend != nil || state.Direction != "send" || state.Status != "conflicted" ||
			!slices.ContainsFunc(state.InputOutPoints, func(pt string) bool { return quarantined[pt] }) {
			continue
		}
		if selection == nil || facts == nil || row.ReservationID == "" || state.AckStatus != "invalidated" {
			return nil, errL1BranchRecoveryInProgress
		}
		if selection.transfers[state.TransferID] {
			continue
		}
		checked := *row
		checked.State.Status = "pending"
		carriers, err := rgb11SignedCarrierInputs(&checked)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(state.InputOutPoints, func(pt string) bool { return quarantined[pt] && carriers[pt] }) {
			return nil, errL1BranchRecoveryInProgress
		}
		id := state.WitnessTxID
		status := observe(id)
		if status == nil {
			// A failed paired lookup does not establish absence. Require
			// explicit absence and recheck it when committing this branch.
			if facts.statuses[id] != nil || !facts.spliceTxAbsent(id) {
				return nil, errL1BranchRecoveryInProgress
			}
			facts.statuses[id] = &rgb11wallet.BitcoinTxStatus{TxID: id}
		} else if !bytes.Equal(row.SignedTx, facts.rawTxs[id]) {
			return nil, errL1BranchRecoveryInProgress
		}
		stillConflicted := false
		for _, point := range state.InputOutPoints {
			spend, err := facts.GetOutspend(point)
			if err != nil || spend == nil || view.Points[point] {
				return nil, errL1BranchRecoveryInProgress
			}
			if status != nil {
				if !spend.Spent {
					return nil, errL1BranchRecoveryInProgress
				}
				if spend.SpendingTx == "" || spend.SpendingTx == "unknown" {
					if _, ok := verifyRGB11ExpectedSpend(facts, point, id); !ok {
						return nil, errL1BranchRecoveryInProgress
					}
				} else if spend.SpendingTx != id {
					return nil, errL1BranchRecoveryInProgress
				}
			} else if spend.Spent {
				if _, ok := verifyRGB11ExpectedSpend(facts, point, spend.SpendingTx); !ok || observe(spend.SpendingTx) == nil {
					return nil, errL1BranchRecoveryInProgress
				}
				stillConflicted = true
			}
		}
		if stillConflicted {
			continue
		}
		ids := state.BatchTransferIDs
		if len(ids) == 0 {
			ids = []string{state.TransferID}
		}
		for _, key := range ids {
			member := byID[key]
			if selection.transfers[key] || member == nil || member.ChannelSend != nil || member.State.Direction != "send" ||
				member.State.Status != "conflicted" || member.State.AckStatus != "invalidated" ||
				member.RecipientObjectHash == "" || member.RecipientObjectHash != member.State.ConsignmentHash ||
				member.State.WitnessTxID != id || member.ReservationID != row.ReservationID ||
				member.State.BatchID != state.BatchID || !slices.Equal(member.State.BatchTransferIDs, state.BatchTransferIDs) ||
				!equalRGB11StringSet(member.State.InputOutPoints, state.InputOutPoints) ||
				!bytes.Equal(member.SignedTx, row.SignedTx) || !bytes.Equal(member.SignedPSBT, row.SignedPSBT) ||
				!member.SamePreservedChanges(row) || member.LocalObjectHash != row.LocalObjectHash ||
				!slices.Equal(rgb11PendingChangeOutpoints(member), rgb11PendingChangeOutpoints(row)) ||
				(status != nil && (!status.Confirmed || status.Confirmations < max(1, int64(member.State.MinConfirmations)))) {
				return nil, errL1BranchRecoveryInProgress
			}
			selection.transfers[key] = true
		}
		if !selection.transfers[state.TransferID] {
			return nil, errL1BranchRecoveryInProgress
		}
	}
	if selection == nil || len(selection.transfers) == 0 {
		return nil, nil
	}
	count := len(selection.transfers)
	if err := selection.include(ctx, view, false); err != nil {
		return nil, err
	}
	if len(selection.transfers) != count {
		return nil, errL1BranchRecoveryInProgress // undeclared member of the same witness
	}
	window := *current
	window.ProjectionRecords = view.Records
	ctx = context.WithValue(ctx, rgb11RecoveryAnchorKey{}, event.NewTip)
	resolved, err := p.resolveRGB11Recovery(ctx, &window, nil, view.Faults, selection)
	if err != nil {
		return nil, err
	}
	resolved.work = selection
	return resolved, nil
}

func rgb11ForkSendPending(pending *rgb11wallet.PendingTransfer) bool {
	state := &pending.State
	if pending.ChannelSend != nil || !rgb11ChainPendingSend(state) {
		return false
	}
	return rgbDeliveryReady(pending) || !state.AddressMode && state.TransportMode == "out-of-band" &&
		state.AckStatus == "accepted-out-of-band" && state.BatchSize == 1 && len(state.BatchTransferIDs) == 1
}

func rgb11ForkChangeProof(pending *rgb11wallet.PendingTransfer, proof *rgb11wallet.AllocationProof) bool {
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

// The caller has already paired the signed bytes and branch status.
func (p *rgb11Manager) buildRGB11ForkSend(ctx context.Context, records []rgb11wallet.SnapshotRecord,
	first *rgb11wallet.PendingTransfer, proofs []*rgb11wallet.AllocationProof,
	status *rgb11wallet.BitcoinTxStatus) ([]rgb11wallet.SnapshotRecord, error) {
	if first.ReservationID == "" || !rgb11PendingHasWitness(first) || checkRGB11PendingTxInputs(first, true) != nil {
		return nil, ErrRGB11Inconsistent
	}
	release := p.beginRGB11ReservationRead()
	batch := []*rgb11wallet.PendingTransfer{first}
	var err error
	if first.State.AddressMode {
		batch, err = p.loadRGB11AddressBatch(first)
	}
	if err == nil {
		err = p.checkRGB11DurableDispatch(first)
	}
	release()
	if err != nil {
		return nil, err
	}
	objects := make(map[string][]byte)
	validator := rgb11wallet.NewRGB11ConsensusValidator()
	for _, pending := range batch {
		if !rgb11ForkSendPending(pending) || pending.ReservationID != first.ReservationID ||
			checkRGB11PendingTxInputs(pending, true) != nil ||
			!equalRGB11StringSet(pending.State.InputOutPoints, first.State.InputOutPoints) ||
			!slices.Equal(rgb11PendingChangeOutpoints(pending), rgb11PendingChangeOutpoints(first)) ||
			!pending.SamePreservedChanges(first) || pending.LocalObjectHash != first.LocalObjectHash ||
			status.Confirmations < max(1, int64(pending.State.MinConfirmations)) ||
			pending.RecipientObjectHash != pending.State.ConsignmentHash {
			return nil, ErrRGB11Inconsistent
		}
		objects[pending.RecipientObjectHash] = rgb11SnapshotObject(records, pending.RecipientObjectHash)
	}
	for _, change := range first.LocalChanges() {
		if change.ObjectHash != "" || len(change.Seals) != 0 {
			objects[change.ObjectHash] = rgb11SnapshotObject(records, change.ObjectHash)
			validator.Reveals = append(validator.Reveals, change.Seals...)
		}
	}
	evidence := p.rgb11CandidateFactSource(ctx)
	consumers, reports, err := rgb11SnapshotConsignmentConsumers(ctx, validator, evidence, objects)
	if err != nil || len(reports) != len(objects) {
		return nil, ErrRGB11Inconsistent
	}
	for _, pending := range batch {
		report := reports[pending.RecipientObjectHash]
		if !slices.ContainsFunc(report.Consumers, func(edge rgb11wallet.ValidatedConsumer) bool {
			return edge.WitnessTxID == status.TxID && edge.WitnessState == uint8(coreconsignment.WitnessMined)
		}) {
			return nil, rgb11wallet.ErrValidationReceipt
		}
	}
	edges := make(map[string]bool)
	for _, consumer := range consumers {
		if consumer.WitnessTxID == status.TxID && consumer.WitnessState == uint8(coreconsignment.WitnessMined) {
			key, err := rgb11ConsumerInputKey(consumer)
			if err != nil {
				return nil, err
			}
			edges[key] = true
		}
	}
	receipts, err := rgb11wallet.ValidationReceiptsFromProjectionSnapshot(records)
	if err != nil {
		return nil, err
	}
	carrier := false
	for _, proof := range proofs {
		if !containsString(first.State.InputOutPoints, proof.OutPoint) {
			continue
		}
		if proof.Status != "valid" && proof.Status != "settled" && proof.Status != "spending" {
			return nil, ErrRGB11Inconsistent
		}
		receipt := receipts[proof.ConsignmentHash]
		if receipt == nil {
			return nil, rgb11wallet.ErrValidationReceipt
		}
		contractID, err := rgb11wallet.RGB11ContractIDHex(receipt.ContractID)
		if err != nil || !edges[rgb11ProofIndexKey(contractID, proof.OperationID, proof.AssignmentType, proof.AssignmentIndex)] {
			return nil, rgb11wallet.ErrValidationReceipt
		}
		carrier = true
	}
	if !carrier {
		return nil, ErrRGB11Inconsistent
	}
	records, err = p.addRGB11LocalChangeCandidate(ctx, records, first)
	if err != nil {
		return nil, err
	}
	for _, pending := range batch {
		pending.State.Status = "settled"
		records, err = rgb11wallet.UpsertLocalPending(records, pending)
		if err != nil {
			return nil, err
		}
	}
	return records, nil
}

type rgb11ForkSpliceInput struct {
	source rgb11wallet.ChannelFunding
	txid   string
}

type rgb11ForkSplices struct {
	before    *rgb11L1MonitorCheckpoint
	committed map[string]string // already authenticated in the warm commit callback
	inputs    map[string][]rgb11ForkSpliceInput
	witnesses map[string][]byte
}

func rgb11RetiredSplicePoints(retired map[string]int64) map[string]bool {
	points := make(map[string]bool, len(retired))
	for key := range retired {
		point, _, _ := strings.Cut(strings.TrimPrefix(key, "proof-"), "-")
		points[point] = true
	}
	return points
}

// Reuse the fork's signed-splice lookup. A completed private input's proof
// names its producer, not the splice that consumed it. The existing spend
// height selects work only; the original chain and receipt checks still apply.
func (p *rgb11Manager) loadRGB11ForkSplices(account localRGB11Account, keys, lookup, txids map[string]bool,
	retired map[string]int64, result *rgb11ForkSplices) ([]string, error) {
	result.inputs = make(map[string][]rgb11ForkSpliceInput)
	result.witnesses = make(map[string][]byte)
	if account.Wallet == nil {
		return nil, ErrRGB11WalletLocked
	}
	walletID := account.Wallet.GetWalletId()
	if walletID.Id != account.WalletID || walletID.SubAccountId != account.AccountIndex {
		return nil, ErrRGB11OperationScopeChanged
	}
	var points []string
	retiredPoints := rgb11RetiredSplicePoints(retired)
	prefix := []byte(GetDBKeyPrefix() + DB_KEY_RESV + RESV_TYPE_SPLICING + "-")
	err := p.Manager.db.BatchRead(prefix, false, func(key, raw []byte) error {
		var saved SplicingDataInDB
		if DecodeFromBytes(raw, &saved) != nil || string(key) != GetResvKey(RESV_TYPE_SPLICING, saved.Id) ||
			!saved.IsInitiator || !saved.NeedSendSplicingTx || saved.WalletId != walletID ||
			saved.AssetName == nil || saved.AssetName.Protocol != rgb11wallet.Protocol ||
			saved.SplicingTx == nil || !saved.SplicingTx.HasWitness() {
			return nil
		}
		switch saved.Status {
		case RS_SPLICINGIN_STARTED, RS_SPLICINGIN_BROADCASTED, RS_SPLICINGIN_CONFIRMED,
			RS_SPLICINGIN_ANCHOR_BROADCASTED, RS_SPLICINGIN_ANCHOR_CONFIRMED, RS_CLOSED:
		default:
			return nil
		}
		id := saved.SplicingTx.TxID()
		if !txids[id] && !slices.ContainsFunc(saved.SplicingTx.TxIn, func(in *wire.TxIn) bool {
			if in == nil {
				return false
			}
			point := in.PreviousOutPoint.String()
			return lookup["output-"+point] || retiredPoints[point]
		}) {
			return nil
		}
		var signed bytes.Buffer
		if err := saved.SplicingTx.Serialize(&signed); err != nil {
			return nil
		}
		var origin *stpRGBPaymentWitness
		var originErr error
		originRead := false
		readOrigin := func() {
			if !originRead {
				origin, originErr = p.localRGB11ForkSpliceOrigin(account, &saved, signed.Bytes())
				originRead = true
			}
		}
		// A malformed package cannot hide an already identified private
		// deposit. Identify it from the exact old inclusion and its VIN,
		// never from a bare retired height or an unconfirmed attempt.
		unaccounted := make(map[string]int64)
		if len(retired) != 0 && saved.DestAddr == "" {
			for _, in := range saved.SplicingTx.TxIn {
				if in != nil {
					point := in.PreviousOutPoint.String()
					if height := retired["proof-"+point+"-"+saved.AssetName.AssetName.String()]; height > 0 {
						unaccounted[point] = height
					}
				}
			}
		}
		holdKnown := func() error {
			if len(unaccounted) != 0 {
				readOrigin()
				for _, height := range unaccounted {
					if result.provesOldSpliceSpend(origin, height) {
						return errL1BranchRecoveryInProgress
					}
				}
			}
			return nil
		}
		pkg, err := rgb11wallet.DecodeChannelPackage(saved.AssetProofs[rgb11wallet.Protocol])
		if err != nil || pkg == nil || len(pkg.Steps) != 1 {
			return holdKnown()
		}
		step := pkg.Steps[0]
		planned, err := decodeRGB11BroadcastTx(step.Tx)
		if err != nil || step.Context.Operation != string(STPOpSpliceIn) || step.Context.ChannelID != saved.ChannelId ||
			step.Context.Entropy != saved.AssetEntropy || step.Context.BitcoinNetwork != GetChainParam().Name ||
			!sameRGB11UnsignedTx(planned, saved.SplicingTx) {
			return holdKnown()
		}
		if previous, seen := result.witnesses[id]; !seen {
			result.witnesses[id] = signed.Bytes()
		} else if !bytes.Equal(previous, signed.Bytes()) {
			result.witnesses[id] = nil // conflicting local signing records cannot authorize a projection
		}
		for _, source := range step.Sources {
			if source.AssetName != saved.AssetName.AssetName {
				continue
			}
			selected := keys["output-"+source.OutPoint]
			height := retired["proof-"+source.OutPoint+"-"+source.AssetName.String()]
			if !lookup["output-"+source.OutPoint] && height == 0 {
				continue
			}
			matches := 0
			for _, vin := range saved.SplicingTx.TxIn {
				if vin != nil && vin.PreviousOutPoint.String() == source.OutPoint {
					matches++
				}
			}
			if matches != 1 {
				continue
			}
			if !selected && height > 0 {
				readOrigin()
				if originErr != nil {
					return originErr
				}
				if origin == nil {
					continue // known public channel is outside this repair
				}
				if !result.provesOldSpliceSpend(origin, height) {
					return errL1BranchRecoveryInProgress
				}
				points = append(points, source.OutPoint)
			}
			delete(unaccounted, source.OutPoint)
			result.inputs[source.OutPoint] = append(result.inputs[source.OutPoint], rgb11ForkSpliceInput{source, id})
		}
		return holdKnown()
	})
	if err != nil {
		return nil, err
	}
	for point, tx := range result.committed {
		if len(result.witnesses[tx]) == 0 || !slices.ContainsFunc(result.inputs[point], func(input rgb11ForkSpliceInput) bool {
			return input.txid == tx
		}) {
			return nil, errL1BranchRecoveryInProgress
		}
	}
	return points, nil
}

// The height is only a lookup hint. The exact signed deposit must have
// consumed that input in the same old, already checkpointed block.
func (s *rgb11ForkSplices) provesOldSpliceSpend(origin *stpRGBPaymentWitness, height int64) bool {
	if origin == nil || s.before == nil || len(s.before.Blocks) == 0 {
		return false
	}
	i := height - s.before.Blocks[0].Height
	return i >= 0 && i < int64(len(s.before.Blocks)) && s.before.Blocks[i] ==
		(RGB11L1ChainPoint{Height: origin.Mined.BlockHeight, Hash: origin.Mined.BlockHash})
}

// Only matching an owned private channel and its already archived exact
// witness adds a historical source. Neither lookup certifies current L1.
func (p *rgb11Manager) localRGB11ForkSpliceOrigin(account localRGB11Account, saved *SplicingDataInDB, signed []byte) (*stpRGBPaymentWitness, error) {
	owner := p.accountManagementOwner()
	// Exact primary or backup header only. Do not hydrate or repair the
	// channel, nor take a channel business lock in fork selection.
	raw, err := owner.db.Read([]byte(GetChannelKey(saved.ChannelId)))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		raw, err = owner.db.Read([]byte(GetChannelBackupKey(saved.ChannelId)))
	}
	if err != nil {
		return nil, errL1BranchRecoveryInProgress
	}
	var stored ChannelInDB
	if body, ok := bytes.CutPrefix(raw, []byte(rgbSTPChannelDiskMagic)); ok {
		disk, err := decodeRGBChanEnvelope(body)
		if err != nil {
			return nil, errL1BranchRecoveryInProgress
		}
		stored = *disk.Channel
	} else if DecodeFromBytes(raw, &stored) != nil {
		return nil, errL1BranchRecoveryInProgress
	}
	if stored.ChannelId != saved.ChannelId || stored.LocalWalletId != saved.WalletId.Id ||
		stored.LocalChanCfg.WalletId != saved.WalletId.SubAccountId || stored.LocalChanCfg.PaymentKey == nil ||
		!stored.LocalChanCfg.PaymentKey.IsEqual(account.Wallet.GetPaymentPubKey()) {
		return nil, errL1BranchRecoveryInProgress
	}
	if !stored.IsPrivateChannel() {
		return nil, nil
	}
	id := saved.SplicingTx.TxID()
	witness := owner.storedSTPRGBPaymentWitness(&stpRGBReservationEvidence{channelID: saved.ChannelId}, id)
	if !witness.valid(id) || !bytes.Equal(witness.Tx, signed) {
		return nil, errL1BranchRecoveryInProgress
	}
	return witness, nil
}

func (p *rgb11Manager) rgb11ForkLocker(faults []rgb11wallet.ProofFault, proofs []*rgb11wallet.AllocationProof,
	ancestor int64) (map[string]bool, error) {
	if len(faults) == 0 && !slices.ContainsFunc(proofs, func(proof *rgb11wallet.AllocationProof) bool {
		return proof.Status == "spending"
	}) {
		return nil, nil
	}
	locker := p.Manager.utxoLockerL1
	if locker == nil {
		return nil, ErrRGB11Inconsistent
	}
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return nil, err
	}
	for _, fault := range faults {
		if height := locker.confirmedCarrierSpends[fault.OutPoint]; height > 0 {
			if height > ancestor {
				return nil, errL1BranchRecoveryInProgress
			}
			continue // this exact confirmed historical spend needs no active lock
		}
		if !isRGB11ExactCarrierMarker(locker.lockmap[fault.OutPoint]) {
			return nil, errL1BranchRecoveryInProgress
		}
	}
	stable := make(map[string]bool)
	for _, proof := range proofs {
		if proof.Status != "spending" {
			continue
		}
		// The existing block-consumer marker records an already applied
		// spend, including STP inputs without an ordinary send journal.
		height := locker.confirmedCarrierSpends[proof.OutPoint]
		if height > 0 {
			stable[proof.OutPoint] = height <= ancestor
		}
	}
	return stable, nil
}

// Recheck only the local proof whose assignment is on the replacement branch.
// The RGB receipt binds the full Opout. A local send also binds the signed
// Bitcoin bytes; a remote consignment may commit only the RGB witness txid.
func (p *rgb11Manager) checkRGB11ForkProof(ctx context.Context, facts *rgb11CandidateEvidence,
	histories map[string]*rgb11wallet.ValidationReceipt, own *rgb11wallet.PendingTransfer,
	proof *rgb11wallet.AllocationProof, output *indexer.TxOutput, witness string,
	changeReceipt *rgb11wallet.ValidationReceipt) bool {
	raw, err := facts.GetRawTx(witness)
	if err != nil || own != nil && (checkRGB11PendingTxInputs(own, true) != nil || !bytes.Equal(own.SignedTx, raw)) {
		return false
	}
	if proof.Status != "spending" {
		utxo, err := facts.GetUTXO(proof.OutPoint)
		if err != nil || !rgb11SnapshotOutputMatchesUTXO(output, utxo) || utxo.Confirmations <= 0 {
			return false
		}
	}
	if changeReceipt != nil {
		// The send candidate already matched this disclosed change seal and
		// witness in core history. Its selected receipt is still in memory.
		hash, err := changeReceipt.Hash()
		allocation := rgb11ValidatedAllocationForProof(proof, changeReceipt, output)
		return err == nil && hash == proof.ValidationHash && changeReceipt.ConsignmentHash == proof.ConsignmentHash &&
			allocation != nil && allocation.WitnessTxPtr && p.ownsRGB11Carrier(proof.CarrierBinding, nil) &&
			bytes.Equal(proof.CarrierBinding.ActualPkScript, output.OutValue.PkScript)
	}
	material, checked := histories[proof.ConsignmentHash]
	if !checked {
		histories[proof.ConsignmentHash] = nil
		stored, err := p.projectionStore.LoadValidationReceipt(proof.ConsignmentHash)
		if err != nil || stored == nil {
			return false
		}
		raw, err := p.projectionStore.LoadObject(proof.ConsignmentHash)
		if err != nil {
			return false
		}
		history, err := p.validateRGB11ReceiptHistory(ctx, raw, rgb11wallet.NewRGB11ConsensusValidator(), stored)
		if err != nil {
			return false
		}
		receipt, err := rgb11wallet.SelectHistoricalValidationReceipt(history, stored, nil)
		if err != nil {
			return false
		}
		want, loadErr := stored.Hash()
		got, hashErr := receipt.Hash()
		if loadErr != nil || hashErr != nil || want != got {
			return false
		}
		material = history.MaterialReceipt
		histories[proof.ConsignmentHash] = material
	}
	allocation := rgb11ValidatedAllocationForProof(proof, material, output)
	return allocation != nil && (allocation.WitnessTxID == witness ||
		allocation.WitnessTxID == "" && proof.CarrierBinding.CommitmentMethod == "genesis" &&
			allocationOutpointTxID(proof.OutPoint) == witness)
}

func (p *rgb11Manager) refreshClientSpliceAnchor(ctx context.Context, point RGB11L1ChainPoint,
	hashAt func(int64) (string, error), proof *rgb11wallet.AllocationProof, archive *rgb11SpliceRecipientCompletion) (bool, error) {
	source, ok := p.evidence.(*indexerBitcoinEvidenceProvider)
	if !ok || source.client == nil {
		return false, errSpliceRemineUnverified
	}
	owner := p.accountManagementOwner()
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(proof.OutPoint), archive.Receipt)
	if err != nil || record.Scope.ID() != p.Manager.localAccountScopeForWallet(p.scopeAccount().Wallet).ID() || record.Asset != proof.AssetName {
		return false, ErrRGB11AssetPreservation
	}
	witness, err := decodeRGB11BroadcastTx(archive.Witness)
	if err != nil || !witness.HasWitness() {
		return false, ErrRGB11AssetPreservation
	}
	tip := &bitcoinMonitorTip{point: point, hashAt: hashAt, source: source.client, blockAt: source.client.GetBlock}
	facts := &clientSpliceFacts{archive: archive}
	if paired := rgb11TrackedCandidateFacts(ctx); paired != nil && paired.pairedTx {
		id := witness.TxID()
		status, raw := paired.statuses[id], paired.rawTxs[id]
		if status == nil || !status.Confirmed || len(raw) == 0 {
			return false, errSpliceRemineUnverified
		}
		facts.observed = &rgb11AccountWitnessEvidence{raw: raw, confirmations: status.Confirmations,
			block: l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}}
	}
	return owner.observeRGB11SpliceRecipient(ctx, tip, record, archive.Receipt, witness, facts)
}

type rgb11ChainObservationKey struct{}

// Ordinary monitoring handles pending transactions only. Cold unlock checks
// saved carriers once; reorgs retain handleL1Reorg.
func (p *rgb11Manager) refreshRGB11OnHealthyTip(ctx context.Context) error {
	if p == nil || p.Manager == nil || p.projectionStore == nil {
		return nil
	}
	state := p.rgb11ScopeState()
	if state.coldStartup == rgb11ColdAwaitAccount || state.coldAligned != nil {
		// Do not reconcile a scope until the account manager has aligned it.
		return nil
	}
	if err := p.checkRGB11Account(rgb11ManagedOperationReconcile); err != nil {
		return err
	}
	manager, err := p.fixedRGB11NetworkScope()
	if err != nil {
		return err
	}
	view, err := manager.localL1AssetView()
	if err != nil {
		return err
	}
	pending := manager.rgb11PendingSpends(view)
	if view.pendingChain || len(pending) != 0 {
		if ctx == nil {
			ctx = context.Background()
		}
		// The builder uses only already saved transfer/consignment data in
		// this mode. In particular, don't expire unrelated unused requests.
		ctx = context.WithValue(ctx, rgb11ChainObservationKey{}, true)
		_, err := manager.runRGB11Refresh(ctx, pending, nil)
		manager.publishRGB11ConsistencyStatus()
		if err != nil {
			var advance *rgb11TxAdvance
			if errors.As(err, &advance) {
				return nil // bounded refresh was overtaken; next ordinary tick continues
			}
			var isolated *rgb11IsolatedProofDamage
			if !errors.As(err, &isolated) {
				p.setRGB11ReconciliationState("error")
				p.notifyRGB11ChainUpdate()
				return err
			}

		}
	} else if p.rgb11ScopeState().ReconciliationState == "idle" {
		// Nothing changed; a global wallet update would rebuild the PWA view.
		return nil
	}
	p.setRGB11ReconciliationState("idle")
	p.notifyRGB11ChainUpdate()
	return nil
}
