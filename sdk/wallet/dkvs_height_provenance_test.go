package wallet

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

func TestDKVSHeightAtSameRouteMustBelongToPinnedEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name              string
		replacementHeight int64
	}{{"higher", 500}, {"lower", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			manager, remote := finalDKVSTestManager(t)
			remote.bestHeight = 100
			client, err := manager.accountDKVSClient()
			require.NoError(t, err)
			key := accountTestKey(t, manager, "pinned-height/value")
			prefix, err := dkvsindexer.CollectionPathForKey(key)
			require.NoError(t, err)
			require.NoError(t, manager.SubscribeDKVSPrefix(prefix))
			_, err = manager.syncDKVSOnce()
			require.NoError(t, err)
			height, known := manager.dkvs.endpointVerificationHeight()
			require.True(t, known)
			require.Equal(t, uint64(100), height)

			name := []byte(rgb11NameDBPrefix() + "pinned-height-fixture")
			require.NoError(t, manager.db.Write(name, []byte("keep")))
			remote.mu.Lock()
			endpoint := remote.endpointID
			remote.endpointID, remote.bestHeight = "different-behind-same-route", tc.replacementHeight
			calls := remote.configCalls
			remote.mu.Unlock()
			_, err = manager.dkvs.refreshVerificationBestHeight(client)
			require.ErrorIs(t, err, dkvsindexer.ErrEndpointMismatch)
			height, known = manager.dkvs.endpointVerificationHeight()
			require.True(t, known)
			require.Equal(t, uint64(100), height)
			stored, err := manager.db.Read(name)
			require.NoError(t, err)
			require.Equal(t, []byte("keep"), stored)
			remote.mu.Lock()
			after := remote.configCalls
			remote.mu.Unlock()
			require.Equal(t, calls, after)

			// A rollback from the pinned endpoint still invalidates stale names.
			remote.mu.Lock()
			remote.endpointID, remote.bestHeight = endpoint, 2
			remote.mu.Unlock()
			verified, err := manager.dkvs.refreshVerificationBestHeight(client)
			require.NoError(t, err)
			require.Equal(t, uint64(2), verified)
			_, err = manager.db.Read(name)
			require.Error(t, err)
		})
	}
}

func TestDKVSHeightWithoutScopeIsOnlyARequestHint(t *testing.T) {
	manager, remote := finalDKVSTestManager(t)
	client, err := manager.accountDKVSClient()
	require.NoError(t, err)
	manager.dkvs.setEndpointVerificationHeight(100, true)
	name := []byte(rgb11NameDBPrefix() + "unbound-height-fixture")
	require.NoError(t, manager.db.Write(name, []byte("keep")))

	for _, raw := range []int64{2, 500} {
		remote.mu.Lock()
		remote.bestHeight = raw
		remote.mu.Unlock()
		hint, err := manager.dkvs.refreshVerificationBestHeight(client)
		require.NoError(t, err)
		require.Equal(t, uint64(raw), hint)
		height, known := manager.dkvs.endpointVerificationHeight()
		require.True(t, known)
		require.Equal(t, uint64(100), height)
		stored, err := manager.db.Read(name)
		require.NoError(t, err)
		require.Equal(t, []byte("keep"), stored)
	}
}

type dkvsDelayedHeightResponse struct {
	*rgb11MemoryDKVSHTTP
	armed   atomic.Bool
	sampled chan struct{}
	resume  chan struct{}
}

func (h *dkvsDelayedHeightResponse) SendDKVSPostContext(ctx context.Context, path string, body []byte) ([]byte, error) {
	delayed := path == "/v3/dkvs/active/sync" && h.armed.Swap(false)
	data, err := h.rgb11MemoryDKVSHTTP.SendDKVSPostContext(ctx, path, body)
	if delayed {
		close(h.sampled)
		select {
		case <-h.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return data, err
}

func TestDKVSDelayedHeightDoesNotInvalidateNamesAfterNewObservation(t *testing.T) {
	manager, remote := finalDKVSTestManager(t)
	transport := &dkvsDelayedHeightResponse{rgb11MemoryDKVSHTTP: remote, sampled: make(chan struct{}), resume: make(chan struct{}, 1)}
	defer close(transport.resume)
	configureRGB11DKVSTestManager(manager, transport)
	remote.bestHeight = 100
	key := accountTestKey(t, manager, "late-height/value")
	prefix, err := dkvsindexer.CollectionPathForKey(key)
	require.NoError(t, err)
	require.NoError(t, manager.SubscribeDKVSPrefix(prefix))
	_, err = manager.syncDKVSOnce()
	require.NoError(t, err)
	client, err := manager.accountDKVSClient()
	require.NoError(t, err)

	name := []byte(rgb11NameDBPrefix() + "late-height-fixture")
	require.NoError(t, manager.db.Write(name, []byte("keep")))

	type result struct {
		height uint64
		err    error
	}
	done := make(chan result, 1)
	transport.armed.Store(true)
	go func() {
		height, err := manager.dkvs.refreshVerificationBestHeight(client)
		done <- result{height, err}
	}()
	select {
	case <-transport.sampled:
	case <-time.After(5 * time.Second):
		t.Fatal("height request did not reach the transport")
	}
	remote.mu.Lock()
	remote.bestHeight = 101
	remote.mu.Unlock()
	_, err = manager.syncDKVSOnce()
	require.NoError(t, err)
	height, known := manager.dkvs.endpointVerificationHeight()
	require.True(t, known)
	require.Equal(t, uint64(101), height)
	transport.resume <- struct{}{}
	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Equal(t, uint64(101), got.height)
	case <-time.After(5 * time.Second):
		t.Fatal("height request did not return")
	}
	height, known = manager.dkvs.endpointVerificationHeight()
	require.True(t, known)
	require.Equal(t, uint64(101), height)
	stored, err := manager.db.Read(name)
	require.NoError(t, err)
	require.Equal(t, []byte("keep"), stored)
}
