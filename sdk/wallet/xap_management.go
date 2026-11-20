package wallet

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	indexer "github.com/sat20-labs/indexer/common"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/indexapi"
)

// XAPConfig pins the application-selected endpoint and protocol identity. It
// is not inferred from a response, saved as a wallet setting or used as an RPC
// fallback. Changing an open scope's endpoint requires reopening the manager.
type XAPConfig = walletcommon.XAPConfig

var ErrXAPScopeChanged = errors.New("XAP wallet scope changed")

// xapLocalStore keeps reconstructible caches and local locks in the existing
// wallet database. Every Save is one original KVDB transaction, not a batch
// whose backend might split the commit. Missing and failed reads are distinct.
type xapLocalStore struct {
	db     indexer.KVDB
	prefix string
}

func (s *xapLocalStore) Load(key string) ([]byte, error) {
	if s == nil || s.db == nil || !strings.HasPrefix(key, "xap-") {
		return nil, indexapi.ErrRequest
	}
	raw, err := s.db.Read([]byte(s.prefix + key))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	return raw, err
}

func (s *xapLocalStore) Save(key string, raw []byte) error {
	if s == nil || s.db == nil || !strings.HasPrefix(key, "xap-") || len(raw) == 0 {
		return indexapi.ErrRequest
	}
	return s.db.Write([]byte(s.prefix+key), raw)
}

var _ xapsdk.LocalStore = (*xapLocalStore)(nil)

type xapSession struct {
	config  XAPConfig
	scope   xapsdk.LockerScope
	client  *xapsdk.IndexClient
	locker  *xapsdk.SUTXOLocker
	assetMu sync.Mutex
	assets  *xapsdk.AssetManager
	gas     XAPGasConfig
}

func (p *Manager) xapScope(universe string) (xapsdk.LockerScope, *xapLocalStore, error) {
	if p == nil {
		return xapsdk.LockerScope{}, nil, indexapi.ErrNotReady
	}
	u, err := indexapi.ParseID(universe)
	if err != nil || u == ([32]byte{}) {
		return xapsdk.LockerScope{}, nil, indexapi.ErrRequest
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if !p.bInited || p.wallet == nil || p.status == nil || p.db == nil || _chain == "" {
		return xapsdk.LockerScope{}, nil, indexapi.ErrNotReady
	}
	if err := xapCheckUniverse(_chain, universe); err != nil {
		return xapsdk.LockerScope{}, nil, err
	}
	fingerprint := walletFingerprint(p.wallet)
	if fingerprint == "" || p.wallet.GetSubAccount() != p.status.CurrentAccount {
		return xapsdk.LockerScope{}, nil, ErrXAPScopeChanged
	}
	scope := xapsdk.LockerScope{Wallet: fingerprint, Account: p.status.CurrentAccount, Network: _chain, Universe: universe}
	return scope, &xapLocalStore{db: p.db, prefix: GetDBKeyPrefix()}, nil
}

func (p *Manager) xapSession(config XAPConfig) (*xapSession, error) {
	scope, store, err := p.xapScope(config.Universe)
	if err != nil {
		return nil, err
	}
	// Neither the caller's target spend chain nor a ticker partitions locks.
	key := scope.Wallet + "/" + strconv.FormatUint(uint64(scope.Account), 10) + "/" + scope.Network + "/" + scope.Universe
	p.xapSessionMu.Lock()
	defer p.xapSessionMu.Unlock()
	if prior := p.xapSessions[key]; prior != nil {
		if prior.config != config {
			return nil, fmt.Errorf("XAP scope already uses a different pinned endpoint or identity")
		}
		return prior, nil
	}
	client, err := xapsdk.NewIndexClient(config.Endpoint, config.Instance, nil)
	if err != nil {
		return nil, err
	}
	locker, err := xapsdk.NewSUTXOLocker(store, scope)
	if err != nil {
		return nil, err
	}
	session := &xapSession{config: config, scope: scope, client: client, locker: locker}
	if p.xapSessions == nil {
		p.xapSessions = make(map[string]*xapSession)
	}
	p.xapSessions[key] = session
	return session, nil
}

func (p *Manager) checkXAPScope(session *xapSession) error {
	scope, _, err := p.xapScope(session.scope.Universe)
	if err != nil {
		return err
	}
	if scope != session.scope {
		return ErrXAPScopeChanged
	}
	return nil
}

// XAPLockSnapshot rechecks the current indexer before returning local PSXT
// reservations. It never signs, broadcasts, changes wallet/account settings or
// depends on DKVS. Network/DB waits do not retain the wallet's global mutex.
func (p *Manager) XAPLockSnapshot(ctx context.Context, config XAPConfig) (xapsdk.LockSnapshot, error) {
	session, err := p.xapSession(config)
	if err != nil {
		return xapsdk.LockSnapshot{}, err
	}
	snapshot, err := session.locker.Reconcile(ctx, session.client)
	if err != nil {
		return xapsdk.LockSnapshot{}, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return xapsdk.LockSnapshot{}, err
	}
	return snapshot, nil
}
