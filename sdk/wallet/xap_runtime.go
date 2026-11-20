package wallet

import (
	"context"
	"sync"
	"time"

	"github.com/sat20-labs/xaplib/indexapi"
)

// One coalesced worker follows the selected, already-unlocked wallet scope.
// Only the existing reconstructible ciphertext cache is persisted. Nothing is
// registered with account management, DKVS, backup or subaccount discovery.
type xapRuntime struct {
	cancel context.CancelFunc
	done   chan struct{}
	wake   chan struct{}
}

type xapRuntimeState struct {
	mu     sync.Mutex
	worker *xapRuntime
}

func (p *Manager) xapConfig() (XAPAssetConfig, error) {
	if p == nil || p.cfg == nil || p.cfg.XAP == nil {
		return XAPAssetConfig{}, indexapi.ErrUnsupported
	}
	if err := xapCheckUniverse(p.cfg.Chain, p.cfg.XAP.Universe); err != nil {
		return XAPAssetConfig{}, err
	}
	return *p.cfg.XAP, nil
}

func (p *Manager) startXAPSync() {
	if _, err := p.xapConfig(); err != nil {
		return
	}
	p.xapRuntime.mu.Lock()
	defer p.xapRuntime.mu.Unlock()
	if p.xapRuntime.worker != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &xapRuntime{cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1)}
	p.xapRuntime.worker = w
	w.wake <- struct{}{}
	go func() {
		defer close(w.done)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-w.wake:
			}
			if ctx.Err() != nil {
				return
			}
			config, err := p.xapConfig()
			if err != nil {
				continue
			}
			// A batch cannot monopolize the runtime or delay release indefinitely.
			batch, cancel := context.WithTimeout(ctx, 30*time.Second)
			progress, err := p.XAPSyncAssets(batch, config, 64)
			cancel()
			if err == nil && !progress.Complete {
				select {
				case w.wake <- struct{}{}:
				default:
				}
			}
		}
	}()
}

func (p *Manager) wakeXAPSync() {
	p.xapRuntime.mu.Lock()
	defer p.xapRuntime.mu.Unlock()
	if w := p.xapRuntime.worker; w != nil {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

func (p *Manager) stopXAPSync() {
	p.xapRuntime.mu.Lock()
	w := p.xapRuntime.worker
	p.xapRuntime.worker = nil
	p.xapRuntime.mu.Unlock()
	if w != nil {
		w.cancel()
		<-w.done
	}
}
