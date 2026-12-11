package wallet

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	indexer "github.com/sat20-labs/indexer/common"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/indexapi"
)

// The canonical native asset name is xap:f:<ticker>. It is resolved and
// validated by the indexer, never treated as a locally invented AssetKey.
func IsXAPAsset(name string) bool { return strings.HasPrefix(name, "xap:") }

type AssetQuery struct {
	Protocol string  `json:"protocol,omitempty"`
	Chain    *uint32 `json:"chain,omitempty"`
	AssetKey string  `json:"asset_key,omitempty"`
}

type AssetSyncState struct {
	Protocol string         `json:"protocol"`
	State    string         `json:"state"`
	View     *indexapi.View `json:"view,omitempty"`
	Error    string         `json:"error,omitempty"`
}

type XAPDisplayAsset struct {
	indexer.DisplayAsset
	AssetKey     string `json:"asset_key"`
	SpendChain   uint32 `json:"spend_chain"`
	AvailableAmt string `json:"availableAmt"`
	LockedAmt    string `json:"lockedAmt"`
	ImmatureAmt  string `json:"immatureAmt"`
}

type XAPSummary struct {
	Assets []XAPDisplayAsset `json:"assets"`
	Sync   AssetSyncState    `json:"sync"`
}

type XAPAmount struct {
	AvailableAmt string         `json:"availableAmt"`
	LockedAmt    string         `json:"lockedAmt"`
	ImmatureAmt  string         `json:"immatureAmt"`
	AssetKey     string         `json:"asset_key"`
	SpendChain   uint32         `json:"spend_chain"`
	Sync         AssetSyncState `json:"sync"`
}

// Asset quantities in the existing wallet API are human-readable decimals.
// The lower XAP protocol continues to use exact integer base-unit strings.
func xapDecimal(raw string, precision uint8) (string, error) {
	if err := indexer.ValidateDecimalPrecision(int(precision)); err != nil {
		return "", err
	}
	n, ok := new(big.Int).SetString(raw, 10)
	if !ok || n.Sign() < 0 || n.String() != raw {
		return "", indexapi.ErrRequest
	}
	return (&indexer.Decimal{Precision: int(precision), Value: n}).String(), nil
}

func xapSyncState(view *indexapi.View, err error) AssetSyncState {
	state := AssetSyncState{Protocol: "xap", State: "ready", View: view}
	if err != nil {
		state.State, state.Error = "unavailable", err.Error()
		if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrChanged) {
			state.State = "syncing"
		}
	}
	return state
}

func (p *Manager) xapQuery(address string) (XAPAssetConfig, xapsdk.LockerScope, error) {
	config, err := p.xapConfig()
	if err != nil {
		return config, xapsdk.LockerScope{}, err
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.wallet == nil || !p.bInited || p.status == nil {
		return config, xapsdk.LockerScope{}, indexapi.ErrNotReady
	}
	// An empty address means the selected wallet. A foreign address cannot
	// ask the local private scanner to pretend its holdings belong to it.
	if address != "" && address != p.wallet.GetAddress() {
		return config, xapsdk.LockerScope{}, ErrXAPScopeChanged
	}
	scope := xapsdk.LockerScope{Wallet: walletFingerprint(p.wallet), Account: p.status.CurrentAccount, Network: _chain, Universe: config.Universe}
	return config, scope, nil
}

func (p *Manager) HasXAP() bool {
	_, err := p.xapConfig()
	return err == nil
}

func (p *Manager) XAPReceive(account uint32) (XAPRecipient, error) {
	config, scope, err := p.xapQuery("")
	if err != nil {
		return XAPRecipient{}, err
	}
	// Receiving follows the selected account, just like scanning and sends.
	// This does not discover, create or select another account behind the UI.
	if account != scope.Account {
		return XAPRecipient{}, ErrXAPScopeChanged
	}
	recipient, err := p.XAPRecipient(config.Universe)
	if err != nil {
		return XAPRecipient{}, err
	}
	if err = p.checkXAPScope(&xapSession{scope: scope}); err != nil {
		return XAPRecipient{}, err
	}
	return recipient, nil
}

func (p *Manager) xapResolve(ctx context.Context, session *xapSession, name, key string, view *indexapi.View) (indexapi.Asset, error) {
	query := indexapi.Query{ExpectedView: view}
	if !IsXAPAsset(name) {
		return indexapi.Asset{}, indexapi.ErrRequest
	}
	if key == "" {
		return session.client.ResolveName(ctx, indexapi.NameRequest{Query: query, Name: name})
	}
	response, err := session.client.Assets(ctx, indexapi.IDsRequest{Query: query, IDs: []string{key}})
	if err != nil {
		return indexapi.Asset{}, err
	}
	item := response.Items[0]
	if item.Error != nil {
		return indexapi.Asset{}, item.Error
	}
	if item.Asset == nil || item.Asset.Naming == nil || item.Asset.Naming.AssetName != name {
		return indexapi.Asset{}, indexapi.ErrRequest
	}
	return *item.Asset, nil
}

func (p *Manager) XAPTicker(ctx context.Context, name, key string) (indexapi.Asset, error) {
	config, err := p.xapConfig()
	if err != nil {
		return indexapi.Asset{}, err
	}
	session, err := p.xapSession(config.XAPConfig)
	if err != nil {
		return indexapi.Asset{}, err
	}
	item, err := p.xapResolve(ctx, session, name, key, nil)
	if err != nil {
		return indexapi.Asset{}, err
	}
	return item, p.checkXAPScope(session)
}

func (p *Manager) XAPSummary(ctx context.Context, address string) (XAPSummary, error) {
	result := XAPSummary{Assets: make([]XAPDisplayAsset, 0)}
	config, scope, err := p.xapQuery(address)
	if err != nil {
		result.Sync = xapSyncState(nil, err)
		return result, err
	}
	snapshot, err := p.XAPAssetBalances(ctx, config)
	if err == nil && snapshot.Scope != scope {
		err = ErrXAPScopeChanged
	}
	if err != nil {
		p.wakeXAPSync()
		result.Sync = xapSyncState(nil, err)
		return result, err
	}
	result.Sync = xapSyncState(&snapshot.View, nil)
	session, err := p.xapSession(config.XAPConfig)
	if err == nil && session.scope != scope {
		err = ErrXAPScopeChanged
	}
	if err != nil {
		result.Sync = xapSyncState(nil, err)
		return result, err
	}
	for _, balance := range snapshot.Balances {
		nameText := balance.Name
		if balance.Deployment == nil {
			items, e := session.client.Assets(ctx, indexapi.IDsRequest{Query: indexapi.Query{ExpectedView: &snapshot.View}, IDs: []string{balance.AssetKey}})
			if e != nil {
				return XAPSummary{Assets: []XAPDisplayAsset{}, Sync: xapSyncState(nil, e)}, e
			}
			item := items.Items[0]
			if item.Error != nil || item.Asset == nil || item.Asset.Naming == nil {
				return XAPSummary{Assets: []XAPDisplayAsset{}, Sync: xapSyncState(nil, indexapi.ErrNotReady)}, indexapi.ErrNotReady
			}
			if item.Asset.Definition.Precision != balance.Precision {
				return XAPSummary{}, indexapi.ErrRequest
			}
			nameText = item.Asset.Naming.AssetName
		}
		name := ParseAssetString(nameText)
		if name == nil {
			return XAPSummary{}, indexapi.ErrRequest
		}
		values := make([]string, 4)
		for i, raw := range []string{balance.Total, balance.Available, balance.Reserved, balance.Immature} {
			values[i], err = xapDecimal(raw, balance.Precision)
			if err != nil {
				return XAPSummary{}, err
			}
		}
		result.Assets = append(result.Assets, XAPDisplayAsset{DisplayAsset: indexer.DisplayAsset{AssetName: *name, Amount: values[0], Precision: int(balance.Precision)}, AssetKey: balance.AssetKey, SpendChain: balance.SpendChain, AvailableAmt: values[1], LockedAmt: values[2], ImmatureAmt: values[3]})
	}
	if err = p.checkXAPScope(session); err != nil {
		return XAPSummary{}, err
	}
	return result, nil
}

func (p *Manager) XAPAmount(ctx context.Context, address, name string, query AssetQuery) (XAPAmount, error) {
	if query.Chain == nil || !indexapi.ValidChain(*query.Chain) {
		return XAPAmount{}, fmt.Errorf("XAP amount requires an explicit execution chain")
	}
	config, scope, err := p.xapQuery(address)
	if err != nil {
		return XAPAmount{Sync: xapSyncState(nil, err)}, err
	}
	session, err := p.xapSession(config.XAPConfig)
	if err != nil {
		return XAPAmount{Sync: xapSyncState(nil, err)}, err
	}
	snapshot, err := p.XAPAssetBalances(ctx, config)
	if err == nil && (snapshot.Scope != scope || session.scope != scope) {
		err = ErrXAPScopeChanged
	}
	if err != nil {
		p.wakeXAPSync()
		return XAPAmount{Sync: xapSyncState(nil, err)}, err
	}
	item, err := p.xapResolve(ctx, session, name, query.AssetKey, &snapshot.View)
	if err != nil {
		return XAPAmount{Sync: xapSyncState(nil, err)}, err
	}
	result := XAPAmount{AvailableAmt: "0", LockedAmt: "0", ImmatureAmt: "0", AssetKey: item.ID, SpendChain: *query.Chain, Sync: xapSyncState(&snapshot.View, nil)}
	for _, balance := range snapshot.Balances {
		if balance.AssetKey != item.ID || balance.SpendChain != *query.Chain {
			continue
		}
		values := []*string{&result.AvailableAmt, &result.LockedAmt, &result.ImmatureAmt}
		for i, raw := range []string{balance.Available, balance.Reserved, balance.Immature} {
			*values[i], err = xapDecimal(raw, balance.Precision)
			if err != nil {
				return XAPAmount{}, err
			}
		}
	}
	return result, p.checkXAPScope(session)
}

type XAPSelectOptions struct {
	AssetQuery
	Recipient  XAPRecipient `json:"recipient"`
	SpendChain *uint32      `json:"spend_chain,omitempty"`
	Inputs     []string     `json:"inputs,omitempty"`
	ExtraFee   string       `json:"extra_fee,omitempty"`
}

type XAPSelection struct {
	UTXOs   []string            `json:"utxos"`
	Preview xapsdk.TransferPlan `json:"preview"`
	Sync    AssetSyncState      `json:"sync"`
}

// XAPSelect extends the existing selection call with an exact, read-only
// whole-basket preview. It creates no draft, reservation or broadcast record.
func (p *Manager) XAPSelect(ctx context.Context, address, amount, name string, options XAPSelectOptions) (XAPSelection, error) {
	if options.Protocol != "" && options.Protocol != "xap" || options.Chain == nil || !indexapi.ValidChain(*options.Chain) || len(amount) == 0 || len(amount) > 100 {
		return XAPSelection{}, indexapi.ErrRequest
	}
	config, scope, err := p.xapQuery(address)
	if err != nil {
		return XAPSelection{}, err
	}
	session, err := p.xapSession(config.XAPConfig)
	if err != nil || session.scope != scope {
		if err == nil {
			err = ErrXAPScopeChanged
		}
		return XAPSelection{}, err
	}
	item, err := p.xapResolve(ctx, session, name, options.AssetKey, nil)
	if err != nil {
		return XAPSelection{}, err
	}
	quantity, err := indexer.NewDecimalFromString(amount, int(item.Definition.Precision))
	if err != nil || quantity.Sign() <= 0 {
		return XAPSelection{}, indexapi.ErrRequest
	}
	chain := *options.Chain
	if options.SpendChain != nil {
		chain = *options.SpendChain
	}
	extra := options.ExtraFee
	if extra == "" {
		extra = "0"
	}
	request := xapsdk.TransferRequest{Chain: *options.Chain, Inputs: options.Inputs, ExtraFee: extra, Payments: []xapsdk.TransferPayment{{Universe: options.Recipient.Universe, SpendChain: chain, OwnerRoot: options.Recipient.OwnerRoot, ViewPublicKey: options.Recipient.ViewPublicKey, Assets: []xapsdk.TransferAmount{{AssetKey: item.ID, Amount: quantity.Value.String()}}}}}
	plan, err := p.XAPPlanTransfer(ctx, config, request)
	if err != nil {
		return XAPSelection{Sync: xapSyncState(nil, err)}, err
	}
	if plan.Scope != scope {
		return XAPSelection{}, ErrXAPScopeChanged
	}
	if err = p.checkXAPScope(session); err != nil {
		return XAPSelection{}, err
	}
	result := XAPSelection{UTXOs: make([]string, 0, len(plan.Inputs)), Preview: plan, Sync: xapSyncState(&plan.View, nil)}
	for _, input := range plan.Inputs {
		result.UTXOs = append(result.UTXOs, input.ID)
	}
	return result, nil
}
