package wallet

import (
	"context"

	dkvscore "github.com/sat20-labs/sat20wallet/sdk/wallet/dkvs"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// AccountFreeLocalPolicy is the wallet-facing alias of the service-node policy.
type AccountFreeLocalPolicy = dkvscore.FreeLocalPolicy

// Configuration is a wallet-runtime observation, not a grant. Remote
// subscription and CAS requests still carry their expected endpoint, and
// height, signed binding and ACK verification are independent of this cache.
type dkvsSubscriptionConfigKey struct {
	namespace, route string
}

type dkvsSubscriptionConfig struct {
	done     chan struct{}
	config   *dkvsindexer.ClientConfig
	err      error // shared by callers waiting for a failed attempt
	rejected bool
}

func subscriptionConfigKey(client *SatsNetDKVSClient) dkvsSubscriptionConfigKey {
	return dkvsSubscriptionConfigKey{client.replicaNamespace, dkvsEndpointKey(client.Scheme, client.Host, client.Proxy)}
}

func (m *dkvsManager) cachedSubscriptionConfig(ctx context.Context, client *SatsNetDKVSClient) (*dkvsindexer.ClientConfig, error) {
	if client == nil {
		return nil, ErrDKVSPathNotSynced
	}
	if ctx == nil {
		ctx = m.requestContext()
	}
	key := subscriptionConfigKey(client)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.configMu.Lock()
		entry := m.subscriptionConfigs[key]
		if entry != nil {
			if entry.rejected {
				m.configMu.Unlock()
				return nil, dkvsindexer.ErrEndpointMismatch
			}
			if entry.config != nil {
				copy := *entry.config
				m.configMu.Unlock()
				client.rememberEndpointID(copy.EndpointID)
				return &copy, nil
			}
			m.configMu.Unlock()
			select {
			case <-entry.done:
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if entry.err != nil {
					return nil, entry.err
				}
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		entry = &dkvsSubscriptionConfig{done: make(chan struct{})}
		if m.subscriptionConfigs == nil {
			m.subscriptionConfigs = make(map[dkvsSubscriptionConfigKey]*dkvsSubscriptionConfig)
		}
		m.subscriptionConfigs[key] = entry
		m.configMu.Unlock()

		config, err := m.subscriptionEndpointConfig(ctx, client)
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		m.configMu.Lock()
		switch {
		case m.subscriptionConfigs[key] != entry:
			config, err = nil, dkvsindexer.ErrEndpointMismatch
		case err != nil:
			delete(m.subscriptionConfigs, key)
		default:
			copy := *config
			entry.config = &copy
		}
		entry.err = err
		close(entry.done)
		m.configMu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return config, err
	}
}

// A replacement server at the same route is not a new wallet startup.
func (m *dkvsManager) rejectSubscriptionConfig(client *SatsNetDKVSClient, expected string) bool {
	m.configMu.Lock()
	defer m.configMu.Unlock()
	key := subscriptionConfigKey(client)
	if entry := m.subscriptionConfigs[key]; entry != nil && entry.config != nil && entry.config.EndpointID == expected {
		entry.rejected = true
		return true
	}
	return false
}

// The wallet runtime warms the single in-memory config for the selected node.
func (p *Manager) refreshNodeConfig(ctx context.Context) error {
	store, err := p.accountDKVSStore()
	if err != nil {
		return err
	}
	config, err := store.manager.cachedSubscriptionConfig(ctx, store.client)
	if err != nil {
		return err
	}
	return store.manager.validateVerificationEndpoint(store.client, config.EndpointID)
}

func (s *dkvsStore) storageConfig(ctx context.Context) (*dkvsindexer.ClientConfig, error) {
	return s.manager.cachedSubscriptionConfig(ctx, s.client)
}

// GetConfig reads the FREE_LOCAL cache policy of the connected endpoint.
func (p *SatsNetDKVSClient) GetConfig() (*AccountFreeLocalPolicy, error) {
	config, err := p.GetDKVSClientConfig()
	if err != nil {
		return nil, err
	}
	policy := config.FreeLocal
	return &AccountFreeLocalPolicy{
		Enabled:             policy.Enabled,
		MaxTTL:              policy.MaxTTL,
		MaxRecordsPerSigner: policy.MaxRecordsPerSigner,
		MaxBytesPerSigner:   policy.MaxBytesPerSigner,
		MaxTotalRecords:     policy.MaxTotalRecords,
		MaxTotalBytes:       policy.MaxTotalBytes,
	}, nil
}

func (p *SatsNetDKVSClient) configureFreeLocalRetention(options *dkvsindexer.RecordOptions) (*AccountFreeLocalPolicy, error) {
	policy, err := p.GetConfig()
	if err != nil {
		return nil, err
	}
	if err := dkvscore.ApplyFreeLocalRetention(policy, options); err != nil {
		return nil, err
	}
	return policy, nil
}
