package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type localRGB11Account struct {
	WalletID     int64
	AccountIndex uint32
	Address      string
	Wallet       walletcommon.Wallet
}

type l1SummaryBase struct {
	summary  *indexerwire.AssetSummary
	carriers map[string]int64
}

func rgb11StorageScope(walletID int64, accountIndex uint32) string {
	return fmt.Sprintf("wallet-%d-account-%d-rgb11v2", walletID, accountIndex)
}

func (p *Manager) localRGB11Accounts() []localRGB11Account {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return rgb11AccountsForWallets(p.walletInfoMap, nil)
}

func rgb11AccountsForWallets(infos map[int64]*WalletInfo, prepared map[int64]walletcommon.Wallet) []localRGB11Account {
	ids := make([]int64, 0, len(infos))
	for id := range infos {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	result := make([]localRGB11Account, 0)
	seenAccounts := make(map[string]struct{})
	for _, id := range ids {
		info := infos[id]
		if info == nil {
			continue
		}
		source := info.Wallet
		if prepared != nil {
			source = prepared[id]
		}
		if source == nil {
			continue
		}
		accountCount := info.Accounts
		if accountCount < 1 {
			accountCount = 1
		}
		for index := 0; index < accountCount; index++ {
			wallet := source.Clone()
			wallet.SetSubAccount(uint32(index))
			pubkey := wallet.GetPubKey()
			address := wallet.GetAddress()
			if pubkey == nil || address == "" {
				continue
			}
			accountKey := string(pubkey.SerializeCompressed())
			if _, ok := seenAccounts[accountKey]; ok {
				continue
			}
			seenAccounts[accountKey] = struct{}{}
			result = append(result, localRGB11Account{
				WalletID:     id,
				AccountIndex: uint32(index),
				Address:      address,
				Wallet:       wallet,
			})
		}
	}
	return result
}

// Keep only IDs/addresses in the lookup index; no additional private keys
// survive catalog changes. A Manager's Bitcoin network is immutable.
type localRGB11AddressScope struct {
	address      string
	walletID     int64
	accountIndex uint32
	generation   uint64
}

func (p *Manager) localRGB11ScopeForAddress(address string) (localRGB11AddressScope, bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if address == "" {
		if p.wallet == nil {
			return localRGB11AddressScope{}, false
		}
		address = p.wallet.GetAddress()
	}
	p.l1AssetSummaryMu.Lock()
	defer p.l1AssetSummaryMu.Unlock()
	p.rebuildAssetAddressIndexLocked()
	scope, ok := p.l1AssetAddressIndex[address]
	return scope, ok
}

// Rebuild only on catalog changes. Caller owns p.mutex for reading and the
// summary mutex for writing, in that order.
func (p *Manager) rebuildAssetAddressIndexLocked() {
	if p.l1AssetAddressIndex != nil && p.l1AssetAddressGeneration == p.accountGeneration {
		return
	}
	accounts := rgb11AccountsForWallets(p.walletInfoMap, nil)
	p.l1AssetAddressIndex = make(map[string]localRGB11AddressScope, len(accounts))
	for _, account := range accounts {
		p.l1AssetAddressIndex[account.Address] = localRGB11AddressScope{
			address: account.Address, walletID: account.WalletID,
			accountIndex: account.AccountIndex, generation: p.accountGeneration,
		}
	}
	p.l1AssetAddressGeneration = p.accountGeneration
}

// The monitor needs addresses to probe cached work flags, not wallet clones.
func (p *Manager) localL1AssetAddresses() []string {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	p.l1AssetSummaryMu.Lock()
	defer p.l1AssetSummaryMu.Unlock()
	p.rebuildAssetAddressIndexLocked()
	addresses := make([]string, 0, len(p.l1AssetAddressIndex))
	for address := range p.l1AssetAddressIndex {
		addresses = append(addresses, address)
	}
	return addresses
}

func (p *Manager) materializeLocalRGB11Scope(scope localRGB11AddressScope) (localRGB11Account, bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if scope.generation != p.accountGeneration {
		return localRGB11Account{}, false
	}
	info := p.walletInfoMap[scope.walletID]
	if info == nil || info.Wallet == nil || max(1, info.Accounts) <= int(scope.accountIndex) {
		return localRGB11Account{}, false
	}
	wallet := info.Wallet.Clone()
	wallet.SetSubAccount(scope.accountIndex)
	if wallet.GetAddress() != scope.address {
		return localRGB11Account{}, false
	}
	return localRGB11Account{WalletID: scope.walletID, AccountIndex: scope.accountIndex, Address: scope.address, Wallet: wallet}, true
}

func (p *Manager) rootRGB11Account() (localRGB11Account, error) {
	root, err := p.accountManagementRootWallet()
	if err != nil {
		return localRGB11Account{}, err
	}
	for _, account := range p.localRGB11Accounts() {
		if account.AccountIndex == 0 && account.Address == root.GetAddress() {
			return account, nil
		}
	}
	return localRGB11Account{}, ErrRGB11WalletLocked
}

func (p *Manager) rootRGB11Manager() (*rgb11Manager, error) {
	account, err := p.rootRGB11Account()
	if err != nil {
		return nil, err
	}
	return p.newScopedRGB11Manager(account)
}

func (p *Manager) rgb11ManagerIsRoot(manager *rgb11Manager) bool {
	if p == nil || manager == nil || manager.wallet == nil {
		return false
	}
	root, err := p.accountManagementRootWallet()
	if err != nil || manager.wallet.GetSubAccount() != 0 {
		return false
	}
	rootID, err := dkvsAccountID(root)
	if err != nil {
		return false
	}
	managerID, err := dkvsAccountID(manager.wallet)
	return err == nil && rootID == managerID
}

func (p *Manager) scopedRGB11ProjectionStore(account localRGB11Account) (*rgb11wallet.ProjectionStore, error) {
	store := rgb11wallet.NewProjectionStore(p.db, nil)
	if err := store.SetScope(rgb11StorageScope(account.WalletID, account.AccountIndex)); err != nil {
		return nil, err
	}
	return store, nil
}

func cloneAssetSummary(summary *indexerwire.AssetSummary) *indexerwire.AssetSummary {
	if summary == nil {
		return nil
	}
	result := &indexerwire.AssetSummary{ListResp: summary.ListResp}
	result.Data = make([]*indexer.AssetInfo, 0, len(summary.Data))
	for _, asset := range summary.Data {
		if asset != nil {
			result.Data = append(result.Data, asset.Clone())
		}
	}
	return result
}

// GetAssetSummary returns the normal L1 Indexer summary plus validated RGB11
// allocations for local wallet addresses. RGB11 carrier sats remain part of
// the physical BTC total but are removed from spendable plain sats.
func (p *Manager) GetAssetSummary(address string) (*indexerwire.AssetSummary, error) {
	summary, _, err := p.GetAssetSummaryWithAvailability(address)
	return summary, err
}

// GetAssetSummaryWithAvailability derives the generic summary and its local
// available/locked split from the same projection and lock snapshot.
func (p *Manager) GetAssetSummaryWithAvailability(address string) (*indexerwire.AssetSummary, map[string]L1AssetLocalAvailability, error) {
	return p.getOnlineL1AssetSummary(address)
}

var errL1WhiteBalanceUnavailable = fmt.Errorf("%w: classified Bitcoin outputs", ErrL1AssetBalanceUnavailable)

func (p *Manager) getOnlineL1AssetSummary(address string) (*indexerwire.AssetSummary, map[string]L1AssetLocalAvailability, error) {
	return p.readOnlineL1AssetSummary(address, false)
}

func (p *Manager) readOnlineL1AssetSummary(address string, published bool) (*indexerwire.AssetSummary, map[string]L1AssetLocalAvailability, error) {
	if address == "" {
		if p.wallet == nil {
			return nil, nil, ErrRGB11WalletLocked
		}
		address = p.wallet.GetAddress()
	}
	key := p.l1AssetSummaryBaseKey(address)
	// Only the RGB-affected white row may need a second, fully classified
	// source. Reuse the selected endpoint, never a failover/independent delta.
	source := p.l1IndexerClient.getActiveIndexer()
	base := cloneAssetSummary(source.GetAssetSummaryWithAddress(address))
	if base == nil {
		return nil, nil, fmt.Errorf("get L1 asset summary for %s failed", address)
	}
	if published {
		// The local RGB index is authoritative for RGB rows, even if a
		// public provider happens to include a row with that protocol.
		base.Data = slices.DeleteFunc(base.Data, func(row *indexer.AssetInfo) bool {
			return row != nil && row.Name.Protocol == rgb11wallet.Protocol
		})
		base.Total = uint64(len(base.Data))
	}
	if key != p.l1AssetSummaryBaseKey(address) {
		return nil, nil, fmt.Errorf("L1 summary network changed during read")
	}
	view, script, localErr := p.l1AddressView(address, published)
	if published && errors.Is(localErr, ErrL1AssetBalanceUnavailable) {
		// Do not let a partial public summary turn an unavailable RGB
		// index into an apparently complete zero balance.
		return nil, nil, localErr
	}
	var carriers map[string]int64
	if localErr == nil {
		carriers, localErr = p.l1WhiteCarriers(address, view)
	}
	var whiteErr error
	var result *indexerwire.AssetSummary
	var availability map[string]L1AssetLocalAvailability
	if localErr == nil {
		classified := cloneAssetSummary(base)
		whiteErr, localErr = p.correctL1SummaryWhiteFromOutputs(address, source, classified, view, carriers, published)
		if localErr == nil {
			var scoped *l1AssetView
			scoped, localErr = view.forScript(script)
			if localErr == nil {
				result, availability, localErr = mergeL1AssetSummaryView(p, classified, scoped)
			}
		}
	}
	if key != p.l1AssetSummaryBaseKey(address) {
		return nil, nil, fmt.Errorf("L1 summary network changed during read")
	}
	if published && localErr != nil {
		// A scope change during the public output lookup must not leak
		// a partial response that looks like a complete zero RGB balance.
		return nil, nil, fmt.Errorf("%w: %w", ErrL1AssetBalanceUnavailable, localErr)
	}
	// Cache the public portion with the plain-sat correction that was valid
	// for this observation, not a raw value to be mixed with newer carriers.
	public := l1DisplayPublicBase(base, result)
	p.rememberL1AssetSummaryBase(key, public, carriers)
	if localErr != nil {
		return public, nil, fmt.Errorf("%w: %w", ErrL1AssetBalanceUnavailable, localErr)
	}
	return result, availability, whiteErr
}

type completeL1PlainOutputs interface {
	GetCompleteL1PlainOutputs(address string) ([]*indexerwire.TxOutputInfo, error)
}

func (p *Manager) l1WhiteCarriers(address string, view *l1AssetView) (map[string]int64, error) {
	var pending map[string]struct{}
	if p.utxoLockerL1 != nil {
		pending = p.utxoLockerL1.rgb11SpliceRecipientPoints()
	}
	if len(pending) == 0 && (view == nil || len(view.carriers) == 0) {
		return nil, nil
	}
	script, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		return nil, err
	}
	members := make(map[string]int64)
	if view != nil {
		for point, carrier := range view.carriers {
			if bytes.Equal(carrier.script, script) {
				members[point] = carrier.value
			}
		}
	}
	// A splice recipient is protected before its allocation is projected.
	// Use its exact script so unrelated addresses need no extra indexer read.
	for point := range pending {
		if _, projected := members[point]; projected {
			continue
		}
		key := rgb11SpliceRecipientKey(point)
		raw, err := p.db.Read(key)
		if errors.Is(err, indexer.ErrKeyNotFound) {
			continue // receipt completed while this summary was being read
		}
		if err != nil {
			return nil, err
		}
		receipt, err := p.readRGB11SpliceRecipient(key, raw)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(receipt.Script, script) {
			members[point] = receipt.Value
		}
	}
	return members, nil
}

func (p *Manager) correctL1SummaryWhiteFromOutputs(address string, source IndexerRPCClient, summary *indexerwire.AssetSummary,
	view *l1AssetView, carriers map[string]int64, published bool) (whiteErr, localErr error) {
	channel := p.rgbManager != nil && p.GetChannel(address) != nil
	if !channel && len(carriers) == 0 {
		return nil, nil
	}
	var white *indexer.AssetInfo
	for _, row := range summary.Data {
		if row.Name == indexer.ASSET_PLAIN_SAT && row.Amount.Sign() > 0 {
			white = row
			break
		}
	}
	if white == nil {
		return nil, nil
	}
	script, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		removeL1SummaryWhite(summary)
		return fmt.Errorf("%w: %w", errL1WhiteBalanceUnavailable, err), nil
	}
	var minimum *Decimal
	if channel {
		// Check the raw inventory before excluding locally managed carriers.
		minimum = &white.Amount
	}
	total, listErr, localErr := p.classifiedL1WhiteSats(address, script, source, view, minimum, published)
	// Public list failure carries the same external unavailable sentinel as
	// a local fault, but it never invalidates independently proven RGB rows.
	if localErr != nil || listErr != nil {
		removeL1SummaryWhite(summary)
		if localErr != nil {
			return nil, localErr
		}
		return fmt.Errorf("%w: %w", errL1WhiteBalanceUnavailable, listErr), nil
	}
	for _, row := range summary.Data {
		if row.Name == indexer.ASSET_ALL_SAT && indexer.NewDefaultDecimal(total).Cmp(&row.Amount) > 0 {
			removeL1SummaryWhite(summary)
			return fmt.Errorf("%w: output total exceeds the independently observed public total", errL1WhiteBalanceUnavailable), nil
		}
	}
	white.Amount = *indexer.NewDefaultDecimal(total)
	return nil, nil
}

func removeL1SummaryWhite(summary *indexerwire.AssetSummary) {
	rows := summary.Data[:0]
	for _, row := range summary.Data {
		if row.Name != indexer.ASSET_PLAIN_SAT {
			rows = append(rows, row)
		}
	}
	summary.Data = rows
	summary.Total = uint64(len(rows))
}

func (p *Manager) classifiedL1WhiteSats(address string, script []byte, source IndexerRPCClient, view *l1AssetView, minimum *Decimal, published bool) (total int64, listErr, localErr error) {
	exact, ok := source.(completeL1PlainOutputs)
	if !ok {
		return 0, fmt.Errorf("indexer does not provide a complete output list"), nil
	}
	outputs, fetchErr := exact.GetCompleteL1PlainOutputs(address)
	current, _, err := p.l1AddressView(address, published)
	if err != nil {
		return 0, nil, err
	}
	if current != view {
		return 0, nil, ErrRGB11OperationScopeChanged
	}
	if fetchErr != nil {
		return 0, fetchErr, nil
	}
	if outputs == nil {
		return 0, fmt.Errorf("indexer output list unavailable"), nil
	}
	seen := make(map[string]struct{}, len(outputs))
	var indexedTotal int64
	for _, row := range outputs {
		if row == nil || !bytes.Equal(script, row.PkScript) || row.Value < 0 || row.Value > btcutil.MaxSatoshi-indexedTotal {
			return 0, fmt.Errorf("invalid classified Bitcoin output"), nil
		}
		point, err := wire.NewOutPointFromString(row.OutPoint)
		if err != nil || point == nil || point.String() != row.OutPoint {
			return 0, fmt.Errorf("invalid classified Bitcoin outpoint"), nil
		}
		if _, duplicate := seen[row.OutPoint]; duplicate {
			return 0, fmt.Errorf("duplicate classified Bitcoin outpoint"), nil
		}
		seen[row.OutPoint] = struct{}{}
		if view != nil {
			if carrier, exists := view.carriers[row.OutPoint]; exists &&
				(!bytes.Equal(carrier.script, row.PkScript) || carrier.value != row.Value) {
				return 0, fmt.Errorf("classified Bitcoin output disagrees with its local carrier"), nil
			}
		}
		indexedTotal += row.Value
	}
	if minimum != nil && indexer.NewDefaultDecimal(indexedTotal).Cmp(minimum) < 0 {
		return 0, fmt.Errorf("Bitcoin output list does not cover the indexed plain balance"), nil
	}
	plain, err := p.classifyL1PlainRows(outputs, view)
	if err != nil {
		return 0, nil, err
	}
	for _, row := range plain {
		total += row.Value
	}
	return total, nil, nil
}

func l1DisplayPublicBase(base, adjusted *indexerwire.AssetSummary) *indexerwire.AssetSummary {
	if base == nil {
		return nil
	}
	out := *base
	out.Data = make([]*indexer.AssetInfo, 0, len(base.Data))
	for _, row := range base.Data {
		if row == nil || row.Name.Protocol == rgb11wallet.Protocol {
			continue
		}
		if row.Name == indexer.ASSET_PLAIN_SAT {
			if adjusted != nil {
				for _, safe := range adjusted.Data {
					if safe != nil && safe.Name == indexer.ASSET_PLAIN_SAT {
						out.Data = append(out.Data, safe.Clone())
						break
					}
				}
			}
			continue
		}
		out.Data = append(out.Data, row.Clone())
	}
	out.Total = uint64(len(out.Data))
	return &out
}

// GetCachedAssetsWithAvailability is for local asset notifications.
// The public indexer snapshot is deliberately not refreshed, and this view
// must not be used as input-selection or signing authority.
func (p *Manager) GetCachedAssetsWithAvailability(address string) (*indexerwire.AssetSummary, map[string]L1AssetLocalAvailability, error) {
	p.l1AssetSummaryMu.RLock()
	base := p.l1AssetSummaryBases[p.l1AssetSummaryBaseKey(address)]
	p.l1AssetSummaryMu.RUnlock()
	if base.summary == nil {
		return nil, nil, fmt.Errorf("no cached public L1 summary")
	}
	summary, availability, _, err := p.mergeCachedL1Summary(address, base)
	return summary, availability, err
}

// L1AssetDisplay is for presentation only. An unavailable public index
// supplies no total, even when the wallet still knows local asset amounts.
type L1AssetDisplay struct {
	Assets       []L1AssetDisplayRow `json:"assets"`
	PublicStatus string              `json:"public_status"`
	LocalStatus  string              `json:"local_status"`
	TotalSats    *string             `json:"total_sats"`
	WhitePending bool                `json:"white_pending,omitempty"`
}

func (p *Manager) GetL1AssetDisplay(address string, cachedOnly bool) (*L1AssetDisplay, error) {
	if address == "" {
		if p.wallet == nil {
			return nil, ErrRGB11WalletLocked
		}
		address = p.wallet.GetAddress()
	}
	key := p.l1AssetSummaryBaseKey(address)
	var summary *indexerwire.AssetSummary
	var availability map[string]L1AssetLocalAvailability
	var whitePending bool
	var err error
	source, localStatus := "fresh", "known"
	if !cachedOnly {
		summary, availability, err = p.getOnlineL1AssetSummary(address)
	}
	if key != p.l1AssetSummaryBaseKey(address) {
		return nil, fmt.Errorf("L1 summary network changed during read")
	}
	if summary == nil {
		p.l1AssetSummaryMu.RLock()
		base := p.l1AssetSummaryBases[key]
		p.l1AssetSummaryMu.RUnlock()
		source = "cached"
		if base.summary == nil {
			source, base.summary = "unavailable", &indexerwire.AssetSummary{}
		}
		summary, availability, whitePending, err = p.mergeCachedL1Summary(address, base)
		if err != nil {
			if source == "unavailable" {
				return nil, err
			}
			summary = l1DisplayPublicBase(base.summary, nil)
		}
	}
	if err != nil && !errors.Is(err, errL1WhiteBalanceUnavailable) {
		localStatus = "unavailable"
	}
	if key != p.l1AssetSummaryBaseKey(address) {
		return nil, fmt.Errorf("L1 summary network changed during read")
	}
	// The gross total is not a white-sat asset row. Showing it as the only
	// BTC asset when local custody is unknown would invent a spendable tile.
	rows := L1AssetDisplayRows(summary, availability)
	assets := make([]L1AssetDisplayRow, 0, len(rows))
	for _, row := range rows {
		if row.AssetName != indexer.ASSET_ALL_SAT {
			assets = append(assets, row)
		}
	}
	result := &L1AssetDisplay{Assets: assets, PublicStatus: source, LocalStatus: localStatus, WhitePending: whitePending}
	if source != "unavailable" {
		total := "0" // a successful, complete public list can report no BTC
		for _, row := range summary.Data {
			if row != nil && row.Name == indexer.ASSET_ALL_SAT {
				total = row.Amount.String()
				break
			}
		}
		result.TotalSats = &total
	}
	return result, nil
}

func (p *Manager) l1AssetSummaryBaseKey(address string) string {
	if p.cfg == nil {
		return address
	}
	return p.cfg.Chain + "/" + address
}

func (p *Manager) rememberL1AssetSummaryBase(key string, base *indexerwire.AssetSummary, carriers map[string]int64) {
	p.l1AssetSummaryMu.Lock()
	defer p.l1AssetSummaryMu.Unlock()
	if p.l1AssetSummaryBases == nil {
		p.l1AssetSummaryBases = make(map[string]l1SummaryBase)
	}
	if _, exists := p.l1AssetSummaryBases[key]; !exists && len(p.l1AssetSummaryBases) >= 16 {
		for other := range p.l1AssetSummaryBases {
			delete(p.l1AssetSummaryBases, other)
			break
		}
	}
	p.l1AssetSummaryBases[key] = l1SummaryBase{summary: cloneAssetSummary(base), carriers: carriers}
}

func (p *Manager) SetLocalL1AssetUpdateCallback(callback func()) {
	p.l1AssetSummaryMu.Lock()
	defer p.l1AssetSummaryMu.Unlock()
	p.localL1AssetUpdateCallback = callback
}

func (p *Manager) mergeCachedL1Summary(address string, base l1SummaryBase) (*indexerwire.AssetSummary, map[string]L1AssetLocalAvailability, bool, error) {
	view, script, err := p.l1AddressQuery(address)
	if err != nil {
		return nil, nil, false, err
	}
	result := cloneAssetSummary(base.summary)
	carriers, err := p.l1WhiteCarriers(address, view)
	if err != nil {
		return nil, nil, false, err
	}
	// The public summary does not identify its members. A change in local
	// carrier ownership requires a fresh classified public read.
	pending := !maps.Equal(base.carriers, carriers)
	if pending {
		removeL1SummaryWhite(result)
	}
	scoped, err := view.forScript(script)
	if err != nil {
		return nil, nil, pending, err
	}
	summary, availability, err := mergeL1AssetSummaryView(p, result, scoped)
	return summary, availability, pending, err
}

func mergeL1AssetSummaryView(p *Manager, result *indexerwire.AssetSummary, view *l1AssetView) (*indexerwire.AssetSummary, map[string]L1AssetLocalAvailability, error) {
	if view == nil {
		return result, nil, nil
	}
	var locks map[string]*LockedUtxo
	if len(view.outputsByAsset) != 0 && p.utxoLockerL1 != nil {
		var err error
		locks, err = p.utxoLockerL1.lockedUtxoSnapshot(true)
		if err != nil {
			return nil, nil, err
		}
	}
	// A frozen-only balance still appears in the wallet. Its carrier does
	// not need an entry in the spend-selection index to be displayed.
	names := make(map[indexer.AssetName]struct{}, len(view.available)+len(view.locked))
	for _, asset := range view.available {
		names[asset.Name] = struct{}{}
	}
	for _, asset := range view.locked {
		names[asset.Name] = struct{}{}
	}
	availability := make(map[string]L1AssetLocalAvailability, len(names))
	for name := range names {
		available, locked := view.amount(&name, nil, locks)
		item := L1AssetLocalAvailability{Name: name, Available: "0", Locked: "0"}
		if available != nil {
			item.Precision, item.Available = available.Precision, available.String()
		}
		if locked != nil {
			item.Precision, item.Locked = locked.Precision, locked.String()
		}
		availability[name.String()] = item
		amount, assets := available, view.available
		if view.channelInventory {
			amount, assets = locked, view.locked
		}
		if amount == nil || amount.Sign() <= 0 {
			continue
		}
		template, _ := assets.Find(&name)
		asset := template.Clone()
		asset.Amount = *amount
		merged := false
		for _, current := range result.Data {
			if current != nil && current.Name == name {
				if err := current.Add(asset); err != nil {
					return nil, nil, err
				}
				merged = true
				break
			}
		}
		if !merged {
			result.Data = append(result.Data, asset)
		}
	}
	sort.Slice(result.Data, func(i, j int) bool {
		return result.Data[i].Name.String() < result.Data[j].Name.String()
	})
	result.Total = uint64(len(result.Data))
	return result, availability, nil
}

func (p *Manager) newScopedRGB11Manager(account localRGB11Account) (*rgb11Manager, error) {
	if account.Wallet == nil || account.Wallet.GetAddress() == "" {
		return nil, ErrRGB11WalletLocked
	}
	owner := &Manager{
		cfg:    p.cfg,
		status: &Status{CurrentWallet: account.WalletID, CurrentAccount: account.AccountIndex},
		wallet: account.Wallet,
		walletInfoMap: map[int64]*WalletInfo{account.WalletID: {
			WalletInDB: WalletInDB{Id: account.WalletID, Accounts: int(account.AccountIndex) + 1},
			Wallet:     account.Wallet,
		}},
		tickerInfoMap:   make(map[string]*indexer.TickerInfo),
		db:              p.db,
		http:            p.http,
		l1IndexerClient: p.l1IndexerClient,
		l2IndexerClient: p.l2IndexerClient,
		utxoLockerL1:    p.utxoLockerL1,
		utxoLockerL2:    p.utxoLockerL2,
		dkvs:            p.dkvs,
	}
	scoped, err := newRGB11Manager(owner, p.db, p.utxoLockerL1, newIndexerBitcoinEvidenceProvider(p.l1IndexerClient))
	if err != nil {
		return nil, err
	}
	scoped.accountOwner = p
	if p.rgbManager != nil {
		scoped.scopeStates = p.rgbManager.scopeStates
		scoped.evidence = p.rgbManager.evidence
	}
	owner.rgbManager = scoped
	if err := scoped.selectRGB11Scope(); err != nil {
		return nil, err
	}

	return scoped, nil
}

// L1AssetDisplayRow gives all clients one authoritative balance row. A locked
// holding is not necessarily a pending transaction or an unconfirmed output.
type L1AssetDisplayRow struct {
	indexer.DisplayAsset
	AvailableAmount string `json:"available_amount,omitempty"`
	LockedAmount    string `json:"locked_amount,omitempty"`
}

func L1AssetDisplayRows(summary *indexerwire.AssetSummary, availability map[string]L1AssetLocalAvailability) []L1AssetDisplayRow {
	rows := make([]L1AssetDisplayRow, 0)
	seen := make(map[string]bool, len(availability))
	withLocal := func(row *L1AssetDisplayRow, local L1AssetLocalAvailability) {
		row.Amount, row.Precision = local.Available, local.Precision
		row.AvailableAmount, row.LockedAmount = local.Available, local.Locked
	}
	if summary != nil {
		for _, asset := range summary.Data {
			if asset == nil {
				continue
			}
			key := asset.Name.String()
			if seen[key] {
				continue
			}
			seen[key] = true
			row := L1AssetDisplayRow{DisplayAsset: indexer.DisplayAsset{
				AssetName: asset.Name, Amount: asset.Amount.String(), Precision: asset.Amount.Precision,
				BindingSat: int(asset.BindingSat),
			}}
			if local, ok := availability[key]; ok {
				withLocal(&row, local)
			}
			rows = append(rows, row)
		}
	}
	for key, local := range availability {
		if !seen[key] {
			row := L1AssetDisplayRow{DisplayAsset: indexer.DisplayAsset{AssetName: local.Name}}
			withLocal(&row, local)
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].AssetName.String() < rows[j].AssetName.String() })
	return rows
}
