package wallet

import (
	"context"

	dkvscore "github.com/sat20-labs/sat20wallet/sdk/wallet/dkvs"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// Only a successful, jointly checked receive can qualify this vector. The
// stored subscription state alone is not evidence: its per-scope generations
// are derived from the same local rows that a targeted receive can replace.
type dkvsJointReceive struct {
	run       chan struct{}
	source    *RESTClient // Shared by the originating client's request-scoped clones.
	scope     string
	namespace string
	parts     map[string]dkvsindexer.ActiveMeta
}

func sameDKVSActiveMeta(a, b dkvsindexer.ActiveMeta) bool {
	return a.EndpointID == b.EndpointID && a.Generation == b.Generation &&
		a.Root == b.Root && a.ViewHeight == b.ViewHeight && dkvsindexer.SameActiveScope(a.Scope, b.Scope)
}

// Publish replica changes and revoke superseded receive evidence at the
// same local commit boundary. Unchanged targeted receives keep the proof.
func (m *dkvsManager) installReceivedStates(ctx context.Context, store *dkvsReplicaStore, namespace string,
	installs []dkvscore.ActiveInstall) ([]string, error) {
	m.owner.mutex.Lock()
	defer m.owner.mutex.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	changed, err := store.InstallActiveStates(namespace, installs)
	if err != nil {
		return changed, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if proof := m.jointReceive; proof != nil && proof.namespace == namespace {
		for _, install := range installs {
			prior, ok := proof.parts[install.Meta.Scope.Prefix]
			if !ok || !sameDKVSActiveMeta(prior, install.Meta) {
				m.jointReceive = nil
				break
			}
		}
	}
	return changed, nil
}

func (m *dkvsManager) rememberJointReceive(run chan struct{}, client *SatsNetDKVSClient, installs []dkvscore.ActiveInstall) {
	if run == nil {
		return
	}
	scope := m.sessionKey(client, "write")
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done != run || m.stopping || m.ready[scope] == nil {
		return
	}
	proof := &dkvsJointReceive{run: run, source: client.RESTClient, scope: scope, namespace: client.replicaNamespace,
		parts: make(map[string]dkvsindexer.ActiveMeta, len(installs))}
	for _, install := range installs {
		proof.parts[install.Meta.Scope.Prefix] = install.Meta
	}
	m.jointReceive = proof
}

func (m *dkvsManager) invalidateJointReceiveForPrefixes(namespace string, prefixes []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	proof := m.jointReceive
	if proof == nil || proof.namespace != namespace {
		return
	}
	if len(prefixes) == len(proof.parts) {
		matches := true
		for _, prefix := range prefixes {
			if _, ok := proof.parts[prefix]; !ok {
				matches = false
				break
			}
		}
		if matches {
			return
		}
	}
	m.jointReceive = nil
}
