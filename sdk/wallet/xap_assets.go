package wallet

import (
	"context"
	"encoding/base64"
	"errors"
	"math/big"

	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
)

// XAPGasConfig supplies the existing public Gas policy, not new wallet policy.
// Registration is the original canonical base64 encoding; amounts and uint64
// units are decimal strings so a JS bridge cannot round them. The pinned
// indexer identity must commit to exactly this policy before it is used.
type XAPGasConfig = walletcommon.XAPGasConfig
type XAPAssetConfig = walletcommon.XAPAssetConfig

// XAPRecipient is the existing public receiving capability, not a new address
// codec or an authenticated contact descriptor.
type XAPRecipient struct {
	Universe      string `json:"universe"`
	OwnerRoot     string `json:"owner_root"`
	ViewPublicKey string `json:"view_public_key"`
}

func (p *Manager) XAPRecipient(universe string) (XAPRecipient, error) {
	scope, _, err := p.xapScope(universe)
	if err != nil {
		return XAPRecipient{}, err
	}
	session := &xapSession{scope: scope}
	keys, err := p.xapKeys(session)
	if err != nil {
		return XAPRecipient{}, err
	}
	defer keys.Clear()
	recipient, err := keys.Recipient()
	if err != nil {
		return XAPRecipient{}, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return XAPRecipient{}, err
	}
	return XAPRecipient{Universe: indexapi.Hex(recipient.Universe), OwnerRoot: indexapi.Hex(recipient.Owner), ViewPublicKey: indexapi.Hex(recipient.ViewPublicKey)}, nil
}

func xapPolicyAmount(text string) (*big.Int, error) {
	if len(text) == 0 || len(text) > 39 {
		return nil, indexapi.ErrRequest
	}
	n, ok := new(big.Int).SetString(text, 10)
	if !ok || n.Sign() < 0 || n.BitLen() > 128 || n.String() != text {
		return nil, indexapi.ErrRequest
	}
	return n, nil
}

func xapNetwork(status indexapi.Status, config XAPAssetConfig) (xapsdk.CompactNetwork, error) {
	var zero xapsdk.CompactNetwork
	if status.Identity.Instance != config.Instance || status.Identity.Universe != config.Universe || len(config.Gas.Registration) > base64.StdEncoding.EncodedLen(65536) {
		return zero, indexapi.ErrInstance
	}
	budget, slots, fingerprint, _, err := status.Identity.Binding()
	if err != nil {
		return zero, err
	}
	raw, err := base64.StdEncoding.DecodeString(config.Gas.Registration)
	if err != nil || len(raw) == 0 || base64.StdEncoding.EncodeToString(raw) != config.Gas.Registration {
		return zero, indexapi.ErrRequest
	}
	registration, err := asset.DecodeRegistration(raw, 65536)
	if err != nil {
		return zero, err
	}
	universe, err := indexapi.ParseID(config.Universe)
	if err != nil {
		return zero, err
	}
	owner, err := indexapi.ParseID(config.Gas.PoolOwner)
	if err != nil {
		return zero, err
	}
	sutxoPrice, err := xapPolicyAmount(config.Gas.SUTXOPrice)
	if err != nil {
		return zero, err
	}
	entryPrice, err := xapPolicyAmount(config.Gas.EntryPrice)
	if err != nil {
		return zero, err
	}
	deploy, err := indexapi.DecimalUint(config.Gas.DeployUnits)
	if err != nil {
		return zero, err
	}
	mint, err := indexapi.DecimalUint(config.Gas.MintUnits)
	if err != nil {
		return zero, err
	}
	policy, err := gas.NewPolicy(gas.Params{Context: envelope.Context{Universe: universe, Chain: status.Identity.IssuanceChain}, Registration: registration, Pool: gas.Pool{Owner: owner}, SUTXOPrice: sutxoPrice, EntryPrice: entryPrice, DeployUnits: deploy, MintUnits: mint})
	if err != nil {
		return zero, err
	}
	fp, err := policy.Fingerprint()
	if err != nil {
		return zero, err
	}
	if fp != fingerprint {
		return zero, indexapi.ErrInstance
	}
	return xapsdk.CompactNetwork{Policy: policy, Slots: slots, Budget: budget}, nil
}

func (p *Manager) xapAssets(ctx context.Context, config XAPAssetConfig) (*xapSession, *xapsdk.AssetManager, error) {
	session, err := p.xapSession(config.XAPConfig)
	if err != nil {
		return nil, nil, err
	}
	session.assetMu.Lock()
	defer session.assetMu.Unlock()
	if session.assets != nil {
		if session.gas != config.Gas {
			return nil, nil, indexapi.ErrInstance
		}
		return session, session.assets, nil
	}
	status, err := session.client.Status(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !status.Ready {
		return nil, nil, indexapi.ErrNotReady
	}
	network, err := xapNetwork(status, config)
	if err != nil {
		return nil, nil, err
	}
	manager, err := xapsdk.NewAssetManager(session.client, session.locker, network)
	if err != nil {
		return nil, nil, err
	}
	if err = p.checkXAPScope(session); err != nil {
		return nil, nil, err
	}
	session.assets, session.gas = manager, config.Gas
	return session, manager, nil
}

// xapKeys uses the already-unlocked wallet runtime, like other asset protocols.
// It never requests or retains another password. An immutable scope clone
// survives the short wallet lock; no network request retains that lock.
func (p *Manager) xapKeys(session *xapSession) (*xapsdk.PersonalKeys, error) {
	if err := p.checkXAPScope(session); err != nil {
		return nil, err
	}
	p.mutex.RLock()
	if !p.bInited || p.status == nil || p.wallet == nil {
		p.mutex.RUnlock()
		return nil, indexapi.ErrNotReady
	}
	info := p.walletInfoMap[p.status.CurrentWallet]
	if info == nil || walletFingerprint(p.wallet) != session.scope.Wallet || p.status.CurrentAccount != session.scope.Account {
		p.mutex.RUnlock()
		return nil, ErrXAPScopeChanged
	}
	cloned := p.wallet.Clone()
	p.mutex.RUnlock()
	if err := p.checkXAPScope(session); err != nil {
		return nil, err
	}
	source, ok := cloned.(walletcommon.XAPKeySource)
	if !ok {
		return nil, errors.New("XAP requires the HD wallet key capability")
	}
	universe, err := indexapi.ParseID(session.scope.Universe)
	if err != nil {
		return nil, err
	}
	return xapsdk.DerivePersonalKeys(source, session.scope.Account, universe)
}

// XAPSyncAssets advances a bounded, reconstructible scan. It does not discover
// unknown subaccounts, sign, or broadcast anything. The runtime worker owns
// scheduling; this bounded primitive is not exported to JavaScript.
func (p *Manager) XAPSyncAssets(ctx context.Context, config XAPAssetConfig, maxBlocks int) (xapsdk.SyncProgress, error) {
	session, manager, err := p.xapAssets(ctx, config)
	if err != nil {
		return xapsdk.SyncProgress{}, err
	}
	keys, err := p.xapKeys(session)
	if err != nil {
		return xapsdk.SyncProgress{}, err
	}
	defer keys.Clear()
	progress, err := manager.Sync(ctx, keys, maxBlocks)
	if err != nil {
		return xapsdk.SyncProgress{}, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return xapsdk.SyncProgress{}, err
	}
	return progress, nil
}

// XAPAssetBalances opens the cached original ciphertext only for this call.
// The returned projection contains no viewing/spending keys, Seed, or Rho.
func (p *Manager) XAPAssetBalances(ctx context.Context, config XAPAssetConfig) (xapsdk.AssetSnapshot, error) {
	session, manager, err := p.xapAssets(ctx, config)
	if err != nil {
		return xapsdk.AssetSnapshot{}, err
	}
	keys, err := p.xapKeys(session)
	if err != nil {
		return xapsdk.AssetSnapshot{}, err
	}
	defer keys.Clear()
	snapshot, err := manager.Balances(ctx, keys)
	if err != nil {
		return xapsdk.AssetSnapshot{}, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return xapsdk.AssetSnapshot{}, err
	}
	return snapshot, nil
}
