package wallet

import (
	"context"
	"fmt"
	"time"
)

const (
	actionMonitorIntervalL1 = 10 * time.Second
	actionMonitorIntervalL2 = 3 * time.Second
)

type bitcoinMonitorTip struct {
	point  RGB11L1ChainPoint
	hashAt func(int64) (string, error)
}

func (p *Manager) readBitcoinMonitorTip() (*bitcoinMonitorTip, error) {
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
	indexers.mutex.RLock()
	source := indexers.active
	if source == nil && len(indexers.indexers) > 0 {
		source = indexers.indexers[0]
	}
	indexers.mutex.RUnlock()
	if source == nil {
		return nil, nil
	}
	height := int64(source.GetSyncHeight())
	if height < 0 {
		return nil, nil
	}
	genesis := GetChainParam().GenesisHash.String()
	hashAt := func(height int64) (string, error) {
		if height == 0 {
			return genesis, nil
		}
		hash, err := source.GetBlockHash(int(height))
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
	return &bitcoinMonitorTip{point: RGB11L1ChainPoint{Height: height, Hash: hash}, hashAt: hashAt}, nil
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

	if p.actionMonitorRunning {
		return
	}

	stop := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	p.actionMonitorStop = stop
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
		p.actionMonitorLock.Unlock()
		return
	}

	stop := p.actionMonitorStop
	cancel := p.actionMonitorCancel
	p.actionMonitorRunning = false
	p.actionMonitorStop = nil
	p.actionMonitorCancel = nil
	cancel()
	close(stop)
	p.actionMonitorLock.Unlock()

	p.actionMonitorWG.Wait()
}

func (p *Manager) actionMonitorThread(ctx context.Context, stop <-chan struct{}, sendTxInL1 bool) {
	defer p.actionMonitorWG.Done()

	ticker := time.NewTicker(actionMonitorInterval(sendTxInL1))
	defer ticker.Stop()

	tick := func() {
		if ctx.Err() != nil {
			return
		}
		unlock, ok := p.tryLockActionMonitorTick(sendTxInL1)
		if !ok {
			return
		}
		defer unlock()

		var tip *bitcoinMonitorTip
		if sendTxInL1 {
			var err error
			tip, err = p.readBitcoinMonitorTip()
			if err != nil && ctx.Err() == nil {
				Log.Warningf("Bitcoin monitor tip unavailable: %v", err)
			}
			if err := p.reconcileRGB11AtTip(ctx, tip); err != nil && ctx.Err() == nil {
				Log.Warningf("RGB11 L1 monitor tick failed: %v", err)
			}
			if ctx.Err() != nil {
				return
			}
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
		p.handleBTCLuckyMonitorTick(tip)
		p.notifyMonitorTick(sendTxInL1)
	}
	if sendTxInL1 {
		// Reconcile durable RGB11 material as soon as the wallet runtime starts;
		// waiting for the first 10-second ticker leaves a stale projection
		// visible during startup. Keep the existing channel/action handlers on
		// their regular monitor schedule.
		if ctx.Err() == nil {
			if err := p.handleRGB11L1MonitorTick(ctx); err != nil && ctx.Err() == nil {
				Log.Warningf("RGB11 L1 startup reconciliation failed: %v", err)
			}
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
