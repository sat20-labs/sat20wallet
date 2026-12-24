package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

const (
	rgb11L1MonitorCheckpointVersion = uint32(1)
	rgb11L1MonitorMetadataKey       = "l1-monitor-v1"
)

type RGB11L1ChainPoint struct {
	Height int64  `json:"height"`
	Hash   string `json:"hash"`
}

// Only the L1 block consumer can supply a common ancestor. A client
// rechecks its saved transactions without reconstructing the branch.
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
	Version uint32            `json:"version"`
	Tip     RGB11L1ChainPoint `json:"tip"`
}

type rgb11ForkCommitKey struct{}

type rgb11ForkCommit struct {
	before, after *rgb11L1MonitorCheckpoint
	hashAt        func(int64) (string, error)
	cold          *rgb11ColdAuth
	frontier      *l1PublicationView
	bindings      rgbWitnessSet
	replayInputs  map[string]string // already indexed signed send inputs, only for a journal replay
	sendOwners    map[string]string
	sendChanges   map[string]string
	spends        map[string]*rgb11wallet.BitcoinTxStatus
}

func validateRGB11L1MonitorCheckpoint(checkpoint *rgb11L1MonitorCheckpoint) error {
	if checkpoint == nil || checkpoint.Version != rgb11L1MonitorCheckpointVersion ||
		checkpoint.Tip.Height < 0 || checkpoint.Tip.Hash == "" {
		return fmt.Errorf("invalid RGB11 L1 monitor checkpoint")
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
	ctx = context.WithValue(ctx, rgb11ChainObservationKey{}, true)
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
					return struct{}{}, p.observeRGBScope(ctx, manager, tip, forced)
				})
		}
		// Proxy delivery can still sign, transmit or broadcast; it needs the
		// original write authorization and is never part of fork recovery.
		if !forcedRecovery && chainErr == nil {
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

// Report a new client checkpoint only after publication succeeds.
func (p *rgb11Manager) applyL1MonitorTick(ctx context.Context, current RGB11L1ChainPoint,
	hashAt func(int64) (string, error), forced *RGB11L1ReorgEvent, accepted ...*bitcoinMonitorTip) (bool, error) {
	if p == nil || p.Manager == nil || p.projectionStore == nil {
		return false, nil
	}
	client := !p.accountManagementOwner().IsServerMode()
	state := p.rgb11ScopeState()
	if forced != nil {
		if client && (state.coldStartup == rgb11ColdAwaitAccount || state.coldAligned != nil) {
			p.markRGB11ClientFork()
			return false, errL1BranchRecoveryInProgress
		}
		// Bind the actual candidate resolver (including publication-time
		// evidence checks) to the consumer's accepted branch. Building
		// the later local monitor checkpoint is not enough.
		ctx = context.WithValue(ctx, rgb11RecoveryAnchorKey{}, forced.NewTip)
		if _, err := p.handleL1Reorg(ctx, forced); err != nil {
			return false, err
		}
		checkpoint, err := buildRGB11L1MonitorCheckpoint(current, hashAt)
		if err != nil {
			return false, err
		}
		return false, p.saveRGB11L1MonitorCheckpoint(checkpoint)
	}

	// Core's block consumer already supplies any required replay above.
	if !client {
		return false, p.refreshRGB11OnHealthyTip(ctx)
	}
	if state.coldStartup == rgb11ColdAwaitAccount {
		// Keep the same former Await scope/checkpoint protected until either
		// account import or its exact existing cold check has finished.
		return false, nil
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
	healthy := ctx
	if ctx != nil && len(accepted) == 1 && accepted[0] != nil && accepted[0].point == current {
		healthy = context.WithValue(ctx, rgb11MonitorRefreshKey{}, err == nil && previous.Tip == current)
	}
	if err != nil {
		state := p.rgb11ScopeState()
		if errors.Is(err, indexer.ErrKeyNotFound) && state.coldStartup == rgb11ColdObservePending &&
			state.firstAnchor != nil && len(accepted) == 1 {
			return false, p.verifyFirstRGB11Anchor(ctx, accepted[0], state.firstAnchor)
		}
		if !errors.Is(err, indexer.ErrKeyNotFound) {
			p.setRGB11ReconciliationState("error")
			return false, err // corrupted metadata cannot authorize a new baseline
		}
		if state.coldAligned != nil {
			return false, nil
		}
		if state.coldStartup == 0 && state.ColdCarrierCheck == "error" {
			defer p.accountManagementOwner().retryRGB11ColdCheck()
		}
		if err := p.refreshRGB11OnHealthyTip(healthy); err != nil {
			return false, err
		}
		if p.coldCarrierCheckPending() {
			return false, nil
		}
		checkpoint, buildErr := buildRGB11L1MonitorCheckpoint(current, hashAt)
		if buildErr != nil {
			return false, buildErr
		}
		return p.saveRGB11MonitorTick(checkpoint, false)
	}

	if current.Height < previous.Tip.Height {
		return false, nil // a lagging source cannot establish a change
	}
	_, err = compareRGB11ColdBranch(previous, current, hashAt)
	if err != nil && !errors.Is(err, errL1BranchRecoveryInProgress) {
		return false, err
	}
	if state.coldStartup == 0 && state.coldAligned == nil && state.ColdCarrierCheck == "error" {
		// Retry after this tick releases the checkpoint gate, even at the same tip.
		defer p.accountManagementOwner().retryRGB11ColdCheck()
	}
	if err != nil || state.ReconciliationState == "reorging" {
		p.markRGB11ClientFork()
		if state.coldAligned != nil && (len(accepted) != 1 || accepted[0] == nil || accepted[0].point != current) {
			return false, errL1BranchRecoveryInProgress
		}
		event := &RGB11L1ReorgEvent{OldTip: previous.Tip, NewTip: current}
		err := p.reconcileClientRGB11Fork(ctx, event, hashAt, previous, state.coldAligned)
		return err == nil && state.coldStartup == 0 && state.coldAligned == nil && previous.Tip != current, err
	}
	if state.coldAligned != nil {
		return false, nil
	}
	// The mempool can change without a new block.
	if err := p.refreshRGB11OnHealthyTip(healthy); err != nil {
		return false, err
	}
	if previous.Tip == current {
		return false, p.finishRGB11PendingStartup(ctx, nil)
	}
	checkpoint, err := buildRGB11L1MonitorCheckpoint(current, hashAt)
	if err != nil {
		return false, err
	}
	if p.rgb11ScopeState().coldStartup == rgb11ColdObservePending {
		return false, p.finishRGB11PendingStartup(ctx, checkpoint)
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
	if view == nil {
		return nil
	}
	owner := p.accountManagementOwner()
	auth := p.rgb11ScopeState().firstAnchor
	if auth != nil {
		if view.pendingChain {
			return nil
		}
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
	// The cold batch needs the original checkpoint to assess blind assignments.
	if ready && checkpoint != nil && !view.pendingChain {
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
		if view.pendingChain {
			owner.startReadyRGB11ColdCheck()
		} else {
			p.notifyRGB11ChainUpdate()
		}
	}
	return err
}

func (p *rgb11Manager) saveRGB11MonitorTick(checkpoint *rgb11L1MonitorCheckpoint, ack bool) (bool, error) {
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	// A cold check can start while the monitor is awaiting hashes. The
	// provisional tip must never become that check's pre-existing anchor.
	if p.coldCarrierCheckPending() {
		return false, nil
	}
	if err := p.saveRGB11L1MonitorCheckpoint(checkpoint); err != nil {
		return false, err
	}
	if ack {
		p.updateRGB11ScopeState(func(state *rgb11ScopeBackupState) { state.ReconciliationState = "idle" })
	}
	return true, nil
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
	if err == nil && *current != *fork.before {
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

// Branch changes only select the affected window. Use the same proof,
// journal, and lock publication as any other chain observation.
func (p *rgb11Manager) reconcileClientRGB11Fork(ctx context.Context, event *RGB11L1ReorgEvent,
	hashAt func(int64) (string, error), previous *rgb11L1MonitorCheckpoint, cold *rgb11ColdAuth) error {
	checkpoint, err := buildRGB11L1MonitorCheckpoint(event.NewTip, hashAt)
	if err != nil {
		return err
	}
	commit := &rgb11ForkCommit{before: previous, after: checkpoint, hashAt: hashAt, cold: cold}
	if cold != nil {
		commit.frontier, err = p.captureRGB11PublicationView(p.evidence)
		if err != nil || commit.frontier == nil || commit.frontier.core {
			return errL1BranchRecoveryInProgress
		}
	}
	ctx = context.WithValue(ctx, rgb11ForkCommitKey{}, commit)
	ctx = context.WithValue(ctx, rgb11ReplayKey{}, event)
	ctx = context.WithValue(ctx, rgb11ChainObservationKey{}, true)
	_, err = p.runRGB11Refresh(ctx, nil)
	if err != nil {
		var damage *rgb11IsolatedProofDamage
		if !errors.As(err, &damage) {
			return errors.Join(errL1BranchRecoveryInProgress, err)
		}
	}
	p.notifyRGB11ChainUpdate()
	return nil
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
	if err != nil || *checkpoint != *before {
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
		if state.firstAnchor == nil && (state.ReconciliationState == "idle" || state.ReconciliationState == "syncing") {
			sameTip, _ := ctx.Value(rgb11MonitorRefreshKey{}).(bool)
			if hits, ok := manager.rgb11MonitorHits(view, pending, sameTip); ok {
				if len(hits.txs)+len(hits.points) == 0 {
					if state.ReconciliationState == "syncing" {
						p.setRGB11ReconciliationState("idle")
					}
					return nil
				}
				pending = hits.points
				ctx = context.WithValue(ctx, rgb11MonitorRefreshKey{}, hits)
			}
		}
		// The builder uses only already saved transfer/consignment data in
		// this mode. In particular, don't expire unrelated unused requests.
		ctx = context.WithValue(ctx, rgb11ChainObservationKey{}, true)
		_, err := manager.runRGB11Refresh(ctx, pending)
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

func (b *rgb11ForkCommit) checkBlock(status *rgb11wallet.BitcoinTxStatus) error {
	if status.BlockHeight <= 0 || status.BlockHeight > b.after.Tip.Height || status.BlockHash == "" {
		return errL1BranchRecoveryInProgress
	}
	hash, err := b.hashAt(status.BlockHeight)
	if err != nil || hash != status.BlockHash {
		return errL1BranchRecoveryInProgress
	}
	return nil
}

func (b *rgb11ForkCommit) checkTip() error {
	hash, err := b.hashAt(b.after.Tip.Height)
	if err != nil || hash != b.after.Tip.Hash {
		return errL1BranchRecoveryInProgress
	}
	return nil
}
