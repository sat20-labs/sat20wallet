package xap

import (
	"bytes"
	"context"
	"encoding/gob"
	"io"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
)

// AssetManager caches only accepted ciphertext and public locators. Personal
// capabilities and recovered plaintext exist only within each method call.
type AssetManager struct {
	mu      sync.Mutex
	client  *IndexClient
	locker  *SUTXOLocker
	network CompactNetwork
	cache   assetCache
	key     string
}
type assetCache struct {
	Instance    string
	ReplayEpoch string
	Next        map[uint32]uint64
	Blocks      []assetCacheBlock
}
type assetCacheBlock struct {
	Chain   uint32
	Height  uint64
	Hash    string
	Actions []indexapi.Action
	Fee     *indexapi.CompactFee
}
type SyncProgress struct {
	Scope    LockerScope       `json:"scope"`
	View     indexapi.View     `json:"view"`
	Next     map[uint32]uint64 `json:"next"`
	Complete bool              `json:"complete"`
	Blocks   int               `json:"blocks"`
}
type AssetAmount struct {
	AssetKey   string `json:"asset_key"`
	SpendChain uint32 `json:"spend_chain"`
	Ref        string `json:"ref"`
	Mode       uint8  `json:"mode"`
	Precision  uint8  `json:"precision"`
	Amount     string `json:"amount"`
}
type AssetBalance struct {
	AssetKey   string `json:"asset_key"`
	SpendChain uint32 `json:"spend_chain"`
	Ref        string `json:"ref"`
	Mode       uint8  `json:"mode"`
	Precision  uint8  `json:"precision"`
	Total      string `json:"total"`
	Immature   string `json:"immature"`
	Reserved   string `json:"reserved"`
	Available  string `json:"available"`
}
type AssetBasket struct {
	ID         string        `json:"id"`
	SpendChain uint32        `json:"spend_chain"`
	Spendable  bool          `json:"spendable"`
	Reserved   bool          `json:"reserved"`
	Assets     []AssetAmount `json:"assets"`
}
type AssetSnapshot struct {
	Scope    LockerScope    `json:"scope"`
	View     indexapi.View  `json:"view"`
	Balances []AssetBalance `json:"balances"`
	Baskets  []AssetBasket  `json:"baskets"`
}

func NewAssetManager(c *IndexClient, l *SUTXOLocker, n CompactNetwork) (*AssetManager, error) {
	if c == nil || l == nil || n.Policy == nil || indexapi.Hex(n.Policy.Instance().Universe) != l.scope.Universe {
		return nil, indexapi.ErrRequest
	}
	slots := make(map[byte]uint32, len(n.Slots))
	for slot, chain := range n.Slots {
		slots[slot] = chain
	}
	n.Slots = slots
	m := &AssetManager{client: c, locker: l, network: n, key: "xap-cache:" + strings.TrimPrefix(l.key, "xap-lock:")}
	raw, err := l.store.Load(m.key)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		d := gob.NewDecoder(bytes.NewReader(raw))
		if err = d.Decode(&m.cache); err != nil {
			return nil, err
		}
		var extra any
		if d.Decode(&extra) != io.EOF {
			return nil, indexapi.ErrRequest
		}
		if m.cache.Instance != c.instance {
			return nil, indexapi.ErrInstance
		}
		epoch, e := indexapi.ParseID(m.cache.ReplayEpoch)
		if e != nil || epoch == ([32]byte{}) || m.cache.Next == nil {
			return nil, indexapi.ErrRequest
		}
		for _, b := range m.cache.Blocks {
			next, ok := m.cache.Next[b.Chain]
			if !ok || !indexapi.ValidChain(b.Chain) || b.Height >= next {
				return nil, indexapi.ErrRequest
			}
			if _, e = indexapi.ParseID(b.Hash); e != nil {
				return nil, e
			}
			for _, a := range b.Actions {
				if _, e = indexapi.ParseTxID(a.TxID); e != nil {
					return nil, e
				}
				pos, e := indexapi.DecimalUint(a.Position)
				if e != nil || len(a.Envelope) == 0 {
					return nil, indexapi.ErrRequest
				}
				height, tx, e := sutxo.SplitBirthPosition(pos)
				if e != nil || height != b.Height || tx == sutxo.SystemTxIndex {
					return nil, indexapi.ErrRequest
				}
			}
		}
	}
	return m, nil
}

func (m *AssetManager) pinKeys(ctx context.Context, keys *PersonalKeys) (indexapi.Query, indexapi.Status, error) {
	if keys == nil || indexapi.Hex(keys.Universe) != m.locker.scope.Universe || keys.Universe != m.network.Policy.Instance().Universe {
		return indexapi.Query{}, indexapi.Status{}, indexapi.ErrInstance
	}
	if _, err := CompactRecipient(keys); err != nil {
		return indexapi.Query{}, indexapi.Status{}, err
	}
	q, s, err := m.client.pin(ctx, indexapi.Query{Scope: indexapi.Live})
	if err != nil {
		return q, s, err
	}
	if s.Identity.Universe != m.locker.scope.Universe {
		return q, s, indexapi.ErrInstance
	}
	return q, s, checkNetwork(s, m.network)
}
func copyNext(in map[uint32]uint64) map[uint32]uint64 {
	out := make(map[uint32]uint64, len(in))
	for c, h := range in {
		out[c] = h
	}
	return out
}
func cacheComplete(cache assetCache, s indexapi.Status) bool {
	if cache.Instance != s.Identity.Instance || cache.ReplayEpoch != s.LiveView.ReplayEpoch || len(cache.Next) != len(s.Identity.Hosts) {
		return false
	}
	for _, host := range s.Identity.Hosts {
		next, ok := cache.Next[host.Chain]
		if !ok || next < host.StartHeight {
			return false
		}
		tip, ok := s.LiveView.Tip(host.Chain)
		if !ok {
			return false
		}
		end := host.StartHeight
		if tip.Height >= 0 && uint64(tip.Height)+1 > end {
			end = uint64(tip.Height) + 1
		}
		if next != end {
			return false
		}
	}
	return true
}

// Sync commits only complete blocks from one pinned view. A changed view or
// failed write leaves the previous cache untouched; callers explicitly retry.
func (m *AssetManager) Sync(ctx context.Context, keys *PersonalKeys, maxBlocks int) (SyncProgress, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if maxBlocks < 1 || maxBlocks > 1000 {
		return SyncProgress{}, indexapi.ErrRequest
	}
	q, s, err := m.pinKeys(ctx, keys)
	if err != nil {
		return SyncProgress{}, err
	}
	next := m.cache
	next.Next = copyNext(m.cache.Next)
	next.Blocks = append([]assetCacheBlock(nil), m.cache.Blocks...)
	if next.ReplayEpoch != s.LiveView.ReplayEpoch {
		next = assetCache{Instance: s.Identity.Instance, ReplayEpoch: s.LiveView.ReplayEpoch, Next: make(map[uint32]uint64)}
		for _, h := range s.Identity.Hosts {
			next.Next[h.Chain] = h.StartHeight
		}
	}
	if next.Instance != s.Identity.Instance || len(next.Next) != len(s.Identity.Hosts) {
		return SyncProgress{}, indexapi.ErrInstance
	}
	recipient, err := CompactRecipient(keys)
	if err != nil {
		return SyncProgress{}, err
	}
	count := 0
	for _, host := range s.Identity.Hosts {
		height, ok := next.Next[host.Chain]
		if !ok || height < host.StartHeight {
			return SyncProgress{}, indexapi.ErrRequest
		}
		tip, ok := s.LiveView.Tip(host.Chain)
		if !ok {
			return SyncProgress{}, indexapi.ErrRequest
		}
		end := host.StartHeight
		if tip.Height >= 0 && uint64(tip.Height)+1 > end {
			end = uint64(tip.Height) + 1
		}
		if height > end {
			return SyncProgress{}, indexapi.ErrRequest
		}
		for tip.Height >= 0 && height <= uint64(tip.Height) && count < maxBlocks {
			saved := assetCacheBlock{Chain: host.Chain, Height: height}
			request := indexapi.ScanRequest{Query: q, Chain: host.Chain, Height: height, Limit: indexapi.MaxItems}
			for {
				page, e := m.client.CompactBlock(ctx, request)
				if e != nil {
					return SyncProgress{}, e
				}
				saved.Hash = page.BlockHash
				for _, a := range page.Actions {
					coins, e := m.client.RecoverCompactAction(ctx, q, host.Chain, a, m.network, keys, false)
					if e != nil {
						return SyncProgress{}, e
					}
					if len(coins) > 0 {
						saved.Actions = append(saved.Actions, a)
					}
				}
				if request.Offset == 0 && page.Fee != nil {
					coin, e := RecoverCompactFee(page, m.network)
					if e != nil {
						return SyncProgress{}, e
					}
					if coin != nil && coin.SUTXO.OwnerRoot == recipient.OwnerRoot {
						fee := *page.Fee
						saved.Fee = &fee
					}
				}
				if page.Done {
					break
				}
				request.Offset = page.NextOffset
				request.BlockHash = page.BlockHash
			}
			if len(saved.Actions) > 0 || saved.Fee != nil {
				next.Blocks = append(next.Blocks, saved)
			}
			height++
			next.Next[host.Chain] = height
			count++
		}
	}
	if err = m.client.current(ctx, *q.ExpectedView); err != nil {
		return SyncProgress{}, err
	}
	var raw bytes.Buffer
	if err = gob.NewEncoder(&raw).Encode(next); err != nil {
		return SyncProgress{}, err
	}
	if err = m.locker.store.Save(m.key, raw.Bytes()); err != nil {
		return SyncProgress{}, err
	}
	m.cache = next
	return SyncProgress{Scope: m.locker.scope, View: *q.ExpectedView, Next: copyNext(next.Next), Complete: cacheComplete(next, s), Blocks: count}, nil
}

// recoverCoinsLocked reconstructs witnesses from authenticated cached ciphertext.
// The caller holds m.mu and has checked cache completeness at q's live view.
func (m *AssetManager) recoverCoinsLocked(ctx context.Context, q indexapi.Query, keys *PersonalKeys) (map[string]CompactCoin, error) {
	coins := make(map[string]CompactCoin)
	recipient, err := CompactRecipient(keys)
	if err != nil {
		return nil, err
	}
	for _, b := range m.cache.Blocks {
		for _, a := range b.Actions {
			recovered, e := m.client.RecoverCompactAction(ctx, q, b.Chain, a, m.network, keys, false)
			if e != nil {
				return nil, e
			}
			for _, coin := range recovered {
				id := coin.ID.String()
				if _, exists := coins[id]; exists {
					return nil, indexapi.ErrRequest
				}
				coins[id] = coin
			}
		}
		if b.Fee != nil {
			coin, e := RecoverCompactFee(indexapi.CompactBlock{Chain: b.Chain, Height: b.Height, BlockHash: b.Hash, Fee: b.Fee}, m.network)
			if e != nil {
				return nil, e
			}
			if coin == nil || coin.SUTXO.OwnerRoot != recipient.OwnerRoot {
				return nil, indexapi.ErrRequest
			}
			id := coin.ID.String()
			if _, exists := coins[id]; exists {
				return nil, indexapi.ErrRequest
			}
			coins[id] = *coin
		}
	}
	return coins, nil
}

// Balances reconstructs owned baskets, then checks actual current membership.
// It never exposes a partial scan as a complete or available balance.
func (m *AssetManager) Balances(ctx context.Context, keys *PersonalKeys) (AssetSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q, s, err := m.pinKeys(ctx, keys)
	if err != nil {
		return AssetSnapshot{}, err
	}
	if m.cache.ReplayEpoch != s.LiveView.ReplayEpoch {
		return AssetSnapshot{}, indexapi.ErrChanged
	}
	if !cacheComplete(m.cache, s) {
		return AssetSnapshot{}, indexapi.ErrNotReady
	}
	coins, err := m.recoverCoinsLocked(ctx, q, keys)
	if err != nil {
		return AssetSnapshot{}, err
	}
	ids := make([]string, 0, len(coins))
	for id := range coins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	members := make(map[string]indexapi.SUTXO, len(ids))
	for start := 0; start < len(ids); start += indexapi.MaxItems {
		end := start + indexapi.MaxItems
		if end > len(ids) {
			end = len(ids)
		}
		response, e := m.client.SUTXOs(ctx, indexapi.IDsRequest{Query: q, IDs: ids[start:end]})
		if e != nil {
			return AssetSnapshot{}, e
		}
		for _, item := range response.Items {
			if item.Error != nil || item.SUTXO == nil {
				return AssetSnapshot{}, indexapi.ErrNotReady
			}
			coin := coins[item.ID]
			cm, e := coin.SUTXO.Commitment(keys.Universe)
			if e != nil {
				return AssetSnapshot{}, e
			}
			if indexapi.Hex(cm) != item.SUTXO.Commitment || coin.SUTXO.SpendChain != item.SUTXO.SpendChain {
				return AssetSnapshot{}, indexapi.ErrRequest
			}
			members[item.ID] = *item.SUTXO
		}
	}
	locks, err := m.locker.Reconcile(ctx, m.client)
	if err != nil {
		return AssetSnapshot{}, err
	}
	if !locks.Ready {
		return AssetSnapshot{}, indexapi.ErrNotReady
	}
	if !locks.View.Equal(*q.ExpectedView) {
		return AssetSnapshot{}, indexapi.ErrChanged
	}
	reserved := make(map[string]bool, len(locks.LockedInputs))
	for _, id := range locks.LockedInputs {
		reserved[id] = true
	}
	out := AssetSnapshot{Scope: m.locker.scope, View: *q.ExpectedView}
	totals := make(map[string]*AssetBalance)
	for _, id := range ids {
		member := members[id]
		if member.Spent {
			continue
		}
		coin := coins[id]
		basket := AssetBasket{ID: id, SpendChain: member.SpendChain, Spendable: member.Spendable, Reserved: reserved[id]}
		for _, entry := range coin.SUTXO.Assets {
			key := indexapi.Hex(entry.Asset.Key)
			ref := strconv.FormatUint(uint64(entry.Ref), 10)
			amount := AssetAmount{AssetKey: key, SpendChain: member.SpendChain, Ref: ref, Mode: uint8(entry.Asset.Mode), Precision: entry.Asset.Precision, Amount: entry.Amount.String()}
			basket.Assets = append(basket.Assets, amount)
			group := key + ":" + strconv.FormatUint(uint64(member.SpendChain), 10)
			total := totals[group]
			if total == nil {
				total = &AssetBalance{AssetKey: key, SpendChain: member.SpendChain, Ref: ref, Mode: amount.Mode, Precision: amount.Precision, Total: "0", Immature: "0", Reserved: "0", Available: "0"}
				totals[group] = total
			}
			if total.Ref != ref || total.Mode != amount.Mode || total.Precision != amount.Precision {
				return AssetSnapshot{}, indexapi.ErrRequest
			}
			addAmount(&total.Total, entry.Amount)
			if !member.Spendable {
				addAmount(&total.Immature, entry.Amount)
			} else if reserved[id] {
				addAmount(&total.Reserved, entry.Amount)
			} else {
				addAmount(&total.Available, entry.Amount)
			}
		}
		out.Baskets = append(out.Baskets, basket)
	}
	groups := make([]string, 0, len(totals))
	for key := range totals {
		groups = append(groups, key)
	}
	sort.Strings(groups)
	for _, key := range groups {
		out.Balances = append(out.Balances, *totals[key])
	}
	if err = m.client.current(ctx, *q.ExpectedView); err != nil {
		return AssetSnapshot{}, err
	}
	return out, nil
}
func addAmount(dst *string, amount *big.Int) {
	n, _ := new(big.Int).SetString(*dst, 10)
	*dst = n.Add(n, amount).String()
}
