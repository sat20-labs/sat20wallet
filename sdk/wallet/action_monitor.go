package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
)

const (
	actionMonitorIntervalL1 = 10 * time.Second
	actionMonitorIntervalL2 = 3 * time.Second
)

type bitcoinMonitorTip struct {
	point    RGB11L1ChainPoint
	hashAt   func(int64) (string, error)
	blockAt  func(string) (string, error)
	source   IndexerRPCClient // each observation window has one endpoint
	sourceID string           // opaque stable endpoint identity, not URL/credentials
}

func (p *Manager) readBitcoinMonitorTip() (*bitcoinMonitorTip, error) {
	return p.readBitcoinTipCtx(context.Background())
}

func (p *Manager) readBitcoinTipCtx(ctx context.Context) (*bitcoinMonitorTip, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p == nil || p.l1IndexerClient == nil {
		return nil, nil
	}
	p.mutex.RLock()
	unlocked := p.wallet != nil
	p.mutex.RUnlock()
	if !unlocked {
		return nil, nil
	}

	indexers := p.l1IndexerClient
	source := indexers.bitcoinMonitorSource()
	if source == nil {
		return nil, nil
	}
	// Use the existing indexed height and same-source block-hash routes.
	// Only the cold lifecycle needs cancelable GETs; do not substitute the
	// backing Bitcoin node's possibly higher tip for the indexed frontier.
	var get func(string, any) error
	if client, ok := source.(*IndexerClient); ok && client.RESTClient != nil && ctx.Done() != nil {
		if transport, ok := client.Http.(ContextHttpClient); ok {
			get = func(path string, result any) error {
				raw, err := transport.SendGetRequestContext(ctx, client.GetUrl(path))
				if err != nil {
					return err
				}
				return json.Unmarshal(raw, result)
			}
		}
	}
	var height int64
	if get == nil {
		height = int64(source.GetSyncHeight())
	} else {
		var response indexerwire.BestHeightResp
		if err := get("/bestheight", &response); err != nil {
			return nil, err
		}
		indexed, known := response.Data["height"]
		if response.Code != 0 || !known {
			return nil, fmt.Errorf("Bitcoin indexed height is unavailable: %s", response.Msg)
		}
		height = int64(indexed)
	}
	if height < 0 {
		return nil, nil
	}
	genesis := GetChainParam().GenesisHash.String()
	hashAt := func(height int64) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if height == 0 {
			return genesis, nil
		}
		var hash string
		var err error
		if get == nil {
			hash, err = source.GetBlockHash(int(height))
		} else {
			var response indexerwire.BlockHashResp
			err = get("/btc/block/blockhash/"+strconv.FormatInt(height, 10), &response)
			if err == nil && response.Code != 0 {
				err = fmt.Errorf("%s", response.Msg)
			}
			hash = response.Data
		}
		if cancelled := ctx.Err(); cancelled != nil {
			return "", cancelled
		}
		if _, real := source.(*IndexerClient); err == nil && real && !p.IsServerMode() && !canonicalSettlementTxID(hash) {
			return "", fmt.Errorf("invalid Bitcoin block hash at %d", height)
		}
		if shouldSwitchIndexer(err) && indexers.getActiveIndexer() == source {
			// A single observation window must use the same indexer.
			indexers.selector()
		}
		return hash, err
	}
	hash, err := hashAt(height)
	if err != nil {
		return nil, fmt.Errorf("get Bitcoin tip hash at %d: %w", height, err)
	}
	if hash == "" {
		return nil, fmt.Errorf("empty Bitcoin tip hash at %d", height)
	}
	var sourceID string
	if real, ok := source.(*IndexerClient); ok && real.RESTClient != nil {
		client := real.RESTClient
		sourceID = fmt.Sprintf("%x", sha256.Sum256([]byte(client.Scheme+"\x00"+client.Host+"\x00"+client.Proxy)))
	}
	return &bitcoinMonitorTip{point: RGB11L1ChainPoint{Height: height, Hash: hash}, hashAt: hashAt,
		blockAt: source.GetBlock, source: source, sourceID: sourceID}, nil
}

func (p *IndexerRPCClientMgr) bitcoinMonitorSource() IndexerRPCClient {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.active != nil {
		return p.active
	}
	if len(p.indexers) != 0 {
		return p.indexers[0]
	}
	return nil
}

func (p *Manager) RegisterActionStatusCallback(callback ActionStatusCallback) {
	p.actionCallback = callback
}

func (p *Manager) RegisterChannelStatusCallback(callback ActionStatusCallback) {
	p.channelStatusCallback = callback
}

func (p *Manager) RegisterMonitorTickCallback(callback MonitorTickCallback) {
	if callback != nil {
		p.monitorTicks = append(p.monitorTicks, callback)
	}
}

func (p *Manager) notifyActionStatus(event *ActionStatusEvent) {
	p.handleOperationLogActionStatusEvent(event)
	if p.actionCallback != nil {
		p.actionCallback(event)
	}
}

func (p *Manager) notifyChannelStatus(event *ActionStatusEvent) {
	p.handleOperationLogActionStatusEvent(event)
	if p.channelStatusCallback != nil {
		p.channelStatusCallback(event)
	}
}

func (p *Manager) notifyMonitorTick(sendTxInL1 bool) {
	for _, callback := range p.monitorTicks {
		callback(sendTxInL1)
	}
}

func (p *Manager) startActionMonitor() {
	p.actionMonitorLock.Lock()
	defer p.actionMonitorLock.Unlock()

	if p.actionMonitorRunning || p.actionMonitorDrain != nil {
		// A concurrent Stop wins until its old writer has fully exited.
		return
	}

	stop := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	p.actionMonitorStop = stop
	p.actionMonitorContext = ctx
	p.actionMonitorCancel = cancel
	p.actionMonitorRunning = true

	if !p.IsServerMode() {
		p.actionMonitorWG.Add(1)
		go func() {
			defer p.actionMonitorWG.Done()
			if err := p.refreshNodeConfig(ctx); err != nil && ctx.Err() == nil {
				Log.Warningf("refresh DKVS node configuration at startup: %v", err)
			}
		}()
	}
	p.actionMonitorWG.Add(2)
	go p.actionMonitorThread(ctx, stop, true)
	go p.actionMonitorThread(ctx, stop, false)
}

func (p *Manager) stopActionMonitor() {
	p.actionMonitorLock.Lock()
	if !p.actionMonitorRunning {
		drain := p.actionMonitorDrain
		p.actionMonitorLock.Unlock()
		if drain != nil {
			<-drain
		}
		return
	}

	stop := p.actionMonitorStop
	cancel := p.actionMonitorCancel
	p.actionMonitorRunning = false
	p.actionMonitorStop = nil
	p.actionMonitorContext = nil
	p.actionMonitorCancel = nil
	drain := make(chan struct{})
	p.actionMonitorDrain = drain
	if cancel != nil {
		cancel()
	}
	close(stop)
	p.actionMonitorLock.Unlock()

	p.actionMonitorWG.Wait()
	p.actionMonitorLock.Lock()
	close(drain)
	p.actionMonitorDrain = nil
	p.actionMonitorLock.Unlock()
}

func (p *Manager) actionMonitorThread(ctx context.Context, stop <-chan struct{}, sendTxInL1 bool) {
	defer p.actionMonitorWG.Done()

	ticker := time.NewTicker(actionMonitorInterval(sendTxInL1))
	defer ticker.Stop()

	// Local asset reconciliation can wait for a chain provider. It must not
	// delay the ordinary action/shared channel tick or run under its lock.
	var requestLocalL1 func()
	if sendTxInL1 {
		localCtx, cancelLocal := context.WithCancel(ctx)
		wake := make(chan struct{}, 1)
		if !p.IsServerMode() && p.rgbManager != nil && p.rgbManager.scopeStates != nil {
			r := p.rgbManager.scopeStates
			r.mu.Lock()
			p.stpAssets.stpWake = wake
			r.mu.Unlock()
			defer func() {
				r.mu.Lock()
				p.stpAssets.stpWake = nil
				r.mu.Unlock()
			}()
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			spliceEndLoaded := false
			for {
				select {
				case <-localCtx.Done():
					return
				case <-wake:
					if localCtx.Err() == nil {
						spliceEndLoaded = p.runRGB11LocalActionWake(localCtx, spliceEndLoaded)
					}
				}
			}
		}()
		defer func() {
			cancelLocal()
			<-done
		}()
		requestLocalL1 = func() {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
		requestLocalL1()
	}
	tick := func() {
		if ctx.Err() != nil {
			return
		}
		unlock, ok := p.tryLockActionMonitorTick(sendTxInL1)
		if !ok {
			return
		}
		defer unlock()

		if sendTxInL1 {
			p.HandleChannelSafetyStatus()
		}

		if ctx.Err() != nil {
			return
		}
		p.HandleChannelReservationStatus(sendTxInL1)
		if ctx.Err() != nil {
			return
		}
		p.HandleRemoteActionStatus(sendTxInL1)
		if ctx.Err() != nil {
			return
		}
		p.HandleLocalActionStatus(sendTxInL1)
		if sendTxInL1 {
			p.retrySpliceOriginEnds() // local exact updates only; empty in ordinary flows
		}
		p.notifyMonitorTick(sendTxInL1)
		if requestLocalL1 != nil && ctx.Err() == nil {
			requestLocalL1()
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
			tick()
		}
	}
}

func (p *Manager) tryLockActionMonitorTick(sendTxInL1 bool) (func(), bool) {
	if sendTxInL1 {
		if !p.actionMonitorL1Lock.TryLock() {
			return nil, false
		}
		return p.actionMonitorL1Lock.Unlock, true
	}
	if !p.actionMonitorL2Lock.TryLock() {
		return nil, false
	}
	return p.actionMonitorL2Lock.Unlock, true
}

func actionMonitorInterval(sendTxInL1 bool) time.Duration {
	if ENABLE_TESTING {
		return time.Second
	}
	if sendTxInL1 {
		return actionMonitorIntervalL1
	}
	return actionMonitorIntervalL2
}
