package wallet

import (
	"runtime"
	"sync"
	"weak"
)

// RGB owns accepted local evidence. Key by the exact runtime instance so
// different owners, restored snapshots and uncommitted clones cannot share
// a negotiation cache even when their public channel ID is identical.
type rgbSTPRuntimeCache struct {
	mu    sync.Mutex
	slots map[weak.Pointer[Channel]]*rgbSTPCacheSlot
}

type rgbSTPCacheSlot struct {
	mu    sync.Mutex
	state stpRGBChannelEvidenceRuntime
}

type rgbSTPCacheRetire struct {
	cache *rgbSTPRuntimeCache
	key   weak.Pointer[Channel]
}

func retireRGBSTPCache(r rgbSTPCacheRetire) {
	r.cache.mu.Lock()
	delete(r.cache.slots, r.key)
	r.cache.mu.Unlock()
}

func (p *Manager) lockRGBSTPRuntime(c *Channel) (*stpRGBChannelEvidenceRuntime, func()) {
	cache := p.stpArchive.runtime.Load()
	if cache == nil {
		fresh := &rgbSTPRuntimeCache{slots: make(map[weak.Pointer[Channel]]*rgbSTPCacheSlot)}
		if p.stpArchive.runtime.CompareAndSwap(nil, fresh) {
			cache = fresh
		} else {
			cache = p.stpArchive.runtime.Load()
		}
	}
	key := weak.Make(c)
	cache.mu.Lock()
	slot := cache.slots[key]
	if slot == nil {
		slot = &rgbSTPCacheSlot{}
		cache.slots[key] = slot
		// The separately allocated cache has no path back to Manager or any
		// Channel. Cleanup neither scans live slots nor touches the DB.
		runtime.AddCleanup(c, retireRGBSTPCache, rgbSTPCacheRetire{cache: cache, key: key})
	}
	cache.mu.Unlock()
	slot.mu.Lock()
	return &slot.state, func() {
		slot.mu.Unlock()
		runtime.KeepAlive(c)
	}
}
