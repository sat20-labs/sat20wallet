package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

func TestSatsNetDKVSClientGetConfig(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.True(t, strings.HasSuffix(r.URL.Path, "/v3/dkvs/config"), r.URL.Path)
		require.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("content-type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "ok",
			"data": map[string]any{
				"endpoint_id": "endpoint-config-test",
				"free_local": map[string]any{
					"enabled": true, "max_ttl_blocks": 144,
					"max_records_per_signer": 10, "max_bytes_per_signer": 4096,
					"max_total_records": 100, "max_total_bytes": 65536,
				},
				"blob": map[string]any{
					"max_value_size": 1048576, "max_free_local_keys_per_signer": 1,
				},
			},
		}))
	}))
	defer server.Close()

	client := NewSatsNetDKVSClient("http", server.Listener.Addr().String(), "", nil)
	config, err := client.GetDKVSClientConfig()
	require.NoError(t, err)
	require.Equal(t, "endpoint-config-test", config.EndpointID)
	policy, err := client.GetConfig()
	require.NoError(t, err)
	require.True(t, policy.Enabled)
	require.Equal(t, uint64(144), policy.MaxTTL)
	require.Equal(t, uint64(10), policy.MaxRecordsPerSigner)
}

func TestConnectedFreeLocalRetentionTracksNodeConfig(t *testing.T) {
	remote := newRGB11MemoryDKVSHTTP()
	remote.mu.Lock()
	remote.freeLocal.MaxTTL = 321
	remote.mu.Unlock()
	client := NewSatsNetDKVSClient("http", "dkvs.test", "testnet", remote)

	options := dkvsindexer.RecordOptions{TTL: 1}
	policy, err := client.configureFreeLocalRetention(&options)
	if err != nil {
		t.Fatal(err)
	}
	if policy.MaxTTL != 321 || options.TTL != 321 {
		t.Fatalf("first node policy=%+v options=%+v", policy, options)
	}

	remote.mu.Lock()
	remote.freeLocal.MaxTTL = 654
	remote.mu.Unlock()
	options.TTL = 9999
	policy, err = client.configureFreeLocalRetention(&options)
	if err != nil {
		t.Fatal(err)
	}
	if policy.MaxTTL != 654 || options.TTL != 654 {
		t.Fatalf("updated node policy=%+v options=%+v", policy, options)
	}

	remote.mu.Lock()
	remote.freeLocal.Enabled = false
	remote.mu.Unlock()
	if _, err := client.configureFreeLocalRetention(&options); err == nil {
		t.Fatal("disabled node FREE_LOCAL policy was accepted")
	}
}

type subscriptionConfigProbe struct {
	*rgb11MemoryDKVSHTTP
	configs, watches, writes int
}

func (p *subscriptionConfigProbe) DKVSClientConfig() (*dkvsindexer.ClientConfig, error) {
	p.configs++
	return p.rgb11MemoryDKVSHTTP.DKVSClientConfig()
}

func (p *subscriptionConfigProbe) SendDKVSPostContext(ctx context.Context, path string, body []byte) ([]byte, error) {
	switch path {
	case "/v3/dkvs/active/watch":
		p.watches++
		var req dkvsindexer.ActiveWatchRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
		p.mu.Lock()
		endpoint := p.endpointID
		p.mu.Unlock()
		if req.EndpointID != endpoint {
			return testActiveResponse(nil, dkvsindexer.ErrEndpointMismatch)
		}
		return testActiveResponse(&dkvsindexer.ActiveWatchResult{}, nil)
	case "/v3/dkvs/records/batch-cas":
		p.writes++
	}
	return p.rgb11MemoryDKVSHTTP.SendDKVSPostContext(ctx, path, body)
}

func TestDKVSWalletRuntimeConfigPinnedOnEndpointChange(t *testing.T) {
	mgr, remote := finalDKVSTestManager(t)
	probe := &subscriptionConfigProbe{rgb11MemoryDKVSHTTP: remote}
	configureRGB11DKVSTestManager(mgr, probe)
	key := accountTestKey(t, mgr, "wallet/config-watch")
	prefix, _, err := dkvsManagedPathForKey(key)
	require.NoError(t, err)
	seed := finalDKVSSeedClient(mgr, remote)
	_, err = seed.PutRecord(freeLocalRecord(t, mgr, key, 1, "must remain installed"))
	require.NoError(t, err)
	require.NoError(t, mgr.SubscribeDKVSPrefix(prefix))
	_, err = mgr.syncDKVSOnce()
	require.NoError(t, err)
	m := mgr.ensureDKVSManager()
	client, err := m.primaryClient()
	require.NoError(t, err)
	store := newDKVSReplicaStore(mgr.db)
	before, err := store.LoadSubscriptionRecord(client.replicaNamespace, key)
	require.NoError(t, err)
	initialConfigs := probe.configs
	require.Equal(t, 1, initialConfigs)
	require.NoError(t, mgr.refreshNodeConfig(context.Background()))
	_, err = m.refreshVerificationBestHeight(client)
	require.NoError(t, err)
	_, err = client.WithWriteSigner(mgr.wallet).GetDKVSClientConfig()
	require.NoError(t, err)
	require.Equal(t, initialConfigs, probe.configs, "startup, height and signed clients share the runtime config")
	for i := 0; i < 3; i++ {
		require.NoError(t, m.watchManagedActive(make(chan struct{}), make(chan struct{}), time.Time{}))
	}
	require.Equal(t, 3, probe.watches)
	require.Equal(t, initialConfigs, probe.configs, "an empty watch needs no new config")
	require.Zero(t, probe.writes)
	remote.mu.Lock()
	remote.endpointID = "replaced-behind-same-route"
	remote.mu.Unlock()
	require.ErrorIs(t, m.watchManagedActive(make(chan struct{}), make(chan struct{}), time.Time{}), dkvsindexer.ErrEndpointMismatch)
	_, err = mgr.syncDKVSOnce()
	require.ErrorIs(t, err, dkvsindexer.ErrEndpointMismatch)
	require.Equal(t, initialConfigs, probe.configs, "a changed endpoint must not reconfigure a running wallet")
	after, err := store.LoadSubscriptionRecord(client.replicaNamespace, key)
	require.NoError(t, err)
	require.Equal(t, before, after, "a foreign endpoint must not replace a saved free record")
	require.Zero(t, probe.writes)
}

type configAttemptProbe struct {
	*rgb11MemoryDKVSHTTP
	started chan struct{}
	release chan struct{}
	failure error
	count   atomic.Int32
}

func (p *configAttemptProbe) DKVSClientConfig() (*dkvsindexer.ClientConfig, error) {
	if p.count.Add(1) == 1 {
		close(p.started)
		<-p.release
		return nil, p.failure
	}
	return p.rgb11MemoryDKVSHTTP.DKVSClientConfig()
}

// The cached-config waiter enters a select on Done. Observe that point to
// put every caller on the first in-flight attempt without sleeps or timing.
type configAttemptWaiter struct {
	context.Context
	waiting chan struct{}
}

func (c configAttemptWaiter) Done() <-chan struct{} {
	close(c.waiting)
	return c.Context.Done()
}

func TestDKVSConfigStartupFailureSharedByWaiters(t *testing.T) {
	manager, remote := finalDKVSTestManager(t)
	probe := &configAttemptProbe{
		rgb11MemoryDKVSHTTP: remote,
		started:             make(chan struct{}),
		release:             make(chan struct{}),
		failure:             errors.New("initial config unavailable"),
	}
	configureRGB11DKVSTestManager(manager, probe)
	m := manager.ensureDKVSManager()
	client, err := m.primaryClient()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() {
		select {
		case <-probe.release:
		default:
			close(probe.release)
		}
	}()
	const callers = 8
	results := make(chan error, callers)
	request := func(ctx context.Context) {
		_, err := m.cachedSubscriptionConfig(ctx, client)
		results <- err
	}
	go request(ctx)
	select {
	case <-probe.started:
	case <-ctx.Done():
		t.Fatal("initial request not started")
	}
	for n := 1; n < callers; n++ {
		waiting := make(chan struct{})
		go request(configAttemptWaiter{ctx, waiting})
		select {
		case <-waiting:
		case <-ctx.Done():
			t.Fatal("caller did not join the in-flight config request")
		}
	}
	close(probe.release)
	for n := 0; n < callers; n++ {
		require.ErrorIs(t, <-results, probe.failure)
	}
	require.Equal(t, int32(1), probe.count.Load())
	_, err = m.cachedSubscriptionConfig(ctx, client)
	require.NoError(t, err, "a later retry may recover after the initial failure")
	require.Equal(t, int32(2), probe.count.Load())
}
