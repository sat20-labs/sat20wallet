package wallet

import (
	"context"
	"testing"
	"time"

	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

func TestDKVSWatchPreservesLocalWakeWhenResponseSucceeds(t *testing.T) {
	for _, withPage := range []bool{false, true} {
		name := "empty"
		if withPage {
			name = "changed"
		}
		t.Run(name, func(t *testing.T) {
			manager, remote, http, store, keys := reviewContractFixture(t)
			value := "old"
			if withPage {
				value = "new"
				_, err := finalDKVSSeedClient(manager, remote).PutRecord(freeLocalRecord(t, manager, keys[0], 2, value))
				require.NoError(t, err)
			}
			entered := make(chan struct{})
			stop := make(chan struct{})
			defer close(stop)
			wake := make(chan struct{}, 1)
			http.post = func(ctx context.Context, path string, body []byte) ([]byte, error) {
				if path != "/v3/dkvs/active/watch" {
					return remote.SendDKVSPostContext(ctx, path, body)
				}
				payload, err := testActiveResponse(&dkvsindexer.ActiveWatchResult{}, nil)
				if withPage {
					payload, err = remote.SendDKVSPostContext(ctx, path, body)
				}
				close(entered)
				// Emulate a successful response already available at the moment
				// the real worker's sole buffered wake cancels its long poll.
				<-ctx.Done()
				return payload, err
			}
			done := make(chan error, 1)
			go func() { done <- manager.dkvs.watchManagedActive(stop, wake, time.Time{}) }()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("Watch did not enter the controlled request")
			}
			wake <- struct{}{}
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled, "the worker must return to its local work loop")
			case <-time.After(2 * time.Second):
				t.Fatal("Watch did not finish")
			}
			require.NoError(t, manager.dkvs.requireWritePaths(store.client, keys))
			record, err := newDKVSReplicaStore(manager.db).LoadSubscriptionRecord(store.client.replicaNamespace, keys[0])
			require.NoError(t, err)
			require.Equal(t, value, string(record.Value), "the useful remote page must not be discarded")
		})
	}
}

func TestDKVSWatchIgnoresEndpointMismatchFromSupersededGrant(t *testing.T) {
	manager, remote, http, store, keys := reviewContractFixture(t)
	entered, release, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(stop)
	watches := 0
	http.post = func(ctx context.Context, path string, body []byte) ([]byte, error) {
		if path != "/v3/dkvs/active/watch" {
			return remote.SendDKVSPostContext(ctx, path, body)
		}
		watches++
		if watches != 1 {
			return testActiveResponse(&dkvsindexer.ActiveWatchResult{}, nil)
		}
		close(entered)
		select {
		case <-release:
			return testActiveResponse(nil, dkvsindexer.ErrEndpointMismatch)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	wake := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- manager.dkvs.watchManagedActive(stop, wake, time.Time{}) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not enter the controlled request")
	}
	_, err := manager.syncDKVSOnce()
	require.NoError(t, err)
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err, "an old endpoint error must not park the current subscriber")
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not finish")
	}
	require.NoError(t, manager.dkvs.requireWritePaths(store.client, keys))
	require.NoError(t, manager.dkvs.watchManagedActive(stop, wake, time.Time{}))
	require.Equal(t, 2, watches, "Watch must be eligible to start again without another local wake")
}
