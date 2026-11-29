package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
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

type rgb11L1MonitorCheckpoint struct {
	Version uint32              `json:"version"`
	Tip     RGB11L1ChainPoint   `json:"tip"`
	Blocks  []RGB11L1ChainPoint `json:"blocks"`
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
	hashAt func(int64) (string, error)) (*RGB11L1ReorgEvent, error) {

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
	for index := len(previous.Blocks) - 1; index >= 0; index-- {
		block := previous.Blocks[index]
		if block.Height > current.Height {
			continue
		}
		hash, err := hashAt(block.Height)
		if err != nil {
			return nil, fmt.Errorf("compare RGB11 L1 block hash %d: %w", block.Height, err)
		}
		if hash == block.Hash {
			copy := block
			common = &copy
			break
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
	if p.Manager != nil && p.cfg != nil && p.cfg.Chain != "" {
		return dbNetworkKeyPrefix(p.cfg.Env, p.cfg.Chain) + rgb11L1MonitorMetadataKey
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
	result, err := p.RefreshRGB11State(ctx)
	if err != nil {
		p.setRGB11ReconciliationState("error")
		p.notifyRGB11ChainUpdate()
		return result, err
	}
	p.setRGB11ReconciliationState("idle")
	p.notifyRGB11ChainUpdate()
	return result, nil
}

func (p *Manager) handleRGB11L1MonitorTick(ctx context.Context) error {
	if p == nil || p.rgbManager == nil || p.l1IndexerClient == nil {
		return nil
	}
	// Capture the complete local RGB account catalog while account switching is
	// excluded, then release the scope lock before any remote chain query. DKVS
	// exposes only the root account, but every child RGB scope still owns its own
	// projection/checkpoint state and must be reconciled independently.
	releaseRGB11Operation := p.beginRGB11Operation()
	if p.wallet == nil {
		releaseRGB11Operation()
		return nil
	}
	accounts := p.localRGB11Accounts()
	if len(accounts) == 0 {
		account, err := p.rgbManager.fixedRGB11ScopeAccount()
		if err != nil {
			releaseRGB11Operation()
			return err
		}
		accounts = append(accounts, account)
	}
	evidence := p.rgbManager.evidence
	releaseRGB11Operation()
	var monitorErr error
	for _, account := range accounts {
		scoped, err := p.newScopedRGB11Manager(account)
		if err != nil {
			monitorErr = errors.Join(monitorErr, fmt.Errorf("open RGB11 monitor scope %d/%d: %w",
				account.WalletID, account.AccountIndex, err))
			continue
		}
		scoped.evidence = evidence
		_, err = runRGB11ManagedOperationWithManager(p, ctx, rgb11ManagedOperationRefresh,
			func() (*rgb11Manager, error) { return scoped, nil },
			func(manager *rgb11Manager) (struct{}, error) {
				chainErr := manager.handleL1MonitorTick(ctx)
				proxyErr := manager.followRGB11Proxy(ctx)
				return struct{}{}, errors.Join(chainErr, proxyErr)
			})
		if err != nil {
			monitorErr = errors.Join(monitorErr, fmt.Errorf("monitor RGB11 scope %d/%d: %w",
				account.WalletID, account.AccountIndex, err))
		}
	}
	return monitorErr
}

func (p *rgb11Manager) handleL1MonitorTick(ctx context.Context) error {
	if p == nil || p.Manager == nil || p.projectionStore == nil || p.l1IndexerClient == nil {
		return nil
	}
	// Wallet services may start before L1 endpoints have been configured.
	// The client manager otherwise assumes a default indexer already exists.
	p.l1IndexerClient.mutex.RLock()
	configured := p.l1IndexerClient.active != nil ||
		(len(p.l1IndexerClient.indexers) > 0 && p.l1IndexerClient.indexers[0] != nil)
	p.l1IndexerClient.mutex.RUnlock()
	if !configured {
		return nil
	}
	source := p.l1IndexerClient.getActiveIndexer()
	if source == nil {
		return nil
	}
	height := int64(source.GetSyncHeight())
	if height < 0 {
		return nil
	}
	genesis := GetChainParam().GenesisHash.String()
	hashAt := func(height int64) (string, error) {
		if height == 0 {
			return genesis, nil
		}
		hash, err := source.GetBlockHash(int(height))
		if shouldSwitchIndexer(err) && p.l1IndexerClient.getActiveIndexer() == source {
			// Select a new source for the next round, not for this window.
			p.l1IndexerClient.selector()
		}
		return hash, err
	}
	tipHash, err := hashAt(height)
	if err != nil {
		return fmt.Errorf("get RGB11 L1 tip hash at %d: %w", height, err)
	}
	current := RGB11L1ChainPoint{Height: height, Hash: tipHash}

	previous, err := p.loadRGB11L1MonitorCheckpoint()
	if err != nil {
		reconciled := false
		if !errors.Is(err, indexer.ErrKeyNotFound) {
			// A corrupt device-local checkpoint cannot establish a common ancestor.
			// Reconcile fail-closed, then replace it with a fresh chain window.
			event := &RGB11L1ReorgEvent{OldTip: current, NewTip: current, Deep: true}
			if _, reconcileErr := p.handleL1Reorg(ctx, event); reconcileErr != nil {
				return errors.Join(err, reconcileErr)
			}
			reconciled = true
		}
		if !reconciled {
			if err := p.refreshRGB11OnHealthyTip(ctx); err != nil {
				return err
			}
		}
		checkpoint, buildErr := buildRGB11L1MonitorCheckpoint(current, hashAt)
		if buildErr != nil {
			return buildErr
		}
		return p.saveRGB11L1MonitorCheckpoint(checkpoint)
	}

	if previous.Tip == current {
		// The block hashes are unchanged. Mempool state can still change.
		return p.refreshRGB11OnHealthyTip(ctx)
	}

	event, err := detectRGB11L1Reorg(previous, current, hashAt)
	if err != nil {
		return err
	}
	if event != nil {
		result, reconcileErr := p.handleL1Reorg(ctx, event)
		if reconcileErr != nil {
			return reconcileErr
		}
		Log.Warningf("RGB11 L1 reorg handled old=%d:%s new=%d:%s deep=%v reorged=%d conflicted=%d",
			event.OldTip.Height, event.OldTip.Hash, event.NewTip.Height, event.NewTip.Hash,
			event.Deep, result.Reorged, result.Conflicted)
	} else if err := p.refreshRGB11OnHealthyTip(ctx); err != nil {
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
	return p.saveRGB11L1MonitorCheckpoint(checkpoint)
}

// Ordinary monitoring handles pending transactions only. Cold unlock checks
// saved carriers once; reorgs retain handleL1Reorg.
func (p *rgb11Manager) refreshRGB11OnHealthyTip(ctx context.Context) error {
	if p == nil || p.Manager == nil || p.projectionStore == nil {
		return nil
	}
	if err := p.checkRGB11Account(rgb11ManagedOperationRefresh); err != nil {
		return err
	}
	pending, err := p.hasPendingRGB11ChainReconciliation()
	if err != nil {
		return err
	}
	if pending {
		if _, err := p.RefreshRGB11State(ctx); err != nil {
			p.setRGB11ReconciliationState("error")
			p.notifyRGB11ChainUpdate()
			return err
		}
	} else if p.rgb11ScopeState().ReconciliationState == "idle" {
		// Nothing changed; a global wallet update would rebuild the PWA view.
		return nil
	}
	p.setRGB11ReconciliationState("idle")
	p.notifyRGB11ChainUpdate()
	return nil
}
