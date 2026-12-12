package wallet

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sat20-labs/indexer/share/btclucky"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"golang.org/x/sync/singleflight"
)

const (
	btcLuckyHistoryPageSize = 100
	btcLuckyHistoryScopes   = 4
	btcLuckyHistoryRows     = 4096 // retention limit, never a response limit
	btcLuckyEmptyForkDelay  = 15 * time.Second
)

// Keep a few hot payout scopes in this wallet runtime only. Snapshots are
// immutable after publication; a cache lock never covers a network request.
type btcLuckyHistoryCache struct {
	sync.Mutex
	entries []btcLuckyHistoryView // most recently used first
	queries singleflight.Group
}

type btcLuckyHistoryView struct {
	scope           string
	tip             channelChainTip
	blocks          []sindexer.BTCLuckyBlock
	pending         btcLuckyPendingView
	emptyForkReadAt time.Time
}

type btcLuckyPendingView struct {
	scope      string
	configured bool
	address    string
	script     []byte
	maturity   uint64
	tip        channelChainTip
	rewards    []BTCLuckyReward
}

func (c *btcLuckyHistoryCache) load(scope string) btcLuckyHistoryView {
	c.Lock()
	defer c.Unlock()
	for i, view := range c.entries {
		if view.scope == scope {
			copy(c.entries[1:i+1], c.entries[:i])
			c.entries[0] = view
			return view
		}
	}
	return btcLuckyHistoryView{scope: scope}
}

func (c *btcLuckyHistoryCache) store(view btcLuckyHistoryView) {
	c.Lock()
	defer c.Unlock()
	c.entries = slices.DeleteFunc(c.entries, func(entry btcLuckyHistoryView) bool { return entry.scope == view.scope })
	if len(view.blocks)+len(view.pending.rewards) > btcLuckyHistoryRows {
		return
	}
	c.entries = append(c.entries, btcLuckyHistoryView{})
	copy(c.entries[1:], c.entries)
	c.entries[0] = view
	if len(c.entries) > btcLuckyHistoryScopes {
		c.entries[btcLuckyHistoryScopes] = btcLuckyHistoryView{}
		c.entries = c.entries[:btcLuckyHistoryScopes]
	}
}

func btcLuckyHistorySource(client IndexerRPCClient) string {
	if rest, ok := client.(*IndexerClient); ok && rest.RESTClient != nil {
		return fmt.Sprintf("%s@%p", rest.GetUrl("").String(), rest)
	}
	return fmt.Sprintf("%T@%p", client, client)
}

func btcLuckyHistoryScope(address string, client IndexerRPCClient) string {
	return GetChainParam_SatsNet().GenesisHash.String() + "|" + btcLuckyHistorySource(client) + "|" + address
}

func (p *Manager) btcLuckyWalletHistory(address string, payment []byte) (btcLuckyHistoryView, error) {
	if p == nil || p.l2IndexerClient == nil {
		return btcLuckyHistoryView{}, fmt.Errorf("SatoshiNet indexer is not configured")
	}
	l2 := p.l2IndexerClient.getActiveIndexer()
	scope := btcLuckyHistoryScope(address, l2)
	current := func() bool {
		return scope == btcLuckyHistoryScope(address, p.l2IndexerClient.getActiveIndexer())
	}
	result, err, _ := p.btcLuckyHistory.queries.Do(scope, func() (any, error) {
		view := p.btcLuckyHistory.load(scope)
		if err := view.refreshConfirmed(l2, address, time.Now()); err != nil {
			return nil, err
		}
		if !current() {
			return nil, fmt.Errorf("BTC lucky history source changed during refresh")
		}
		pending, pendingErr := p.refreshBTCLuckyPending(view.pending, view.blocks, payment)
		view.pending = pending
		if !current() {
			return nil, fmt.Errorf("BTC lucky history source changed during refresh")
		}
		p.btcLuckyHistory.store(view)
		if pendingErr != nil {
			if len(view.blocks) == 0 {
				return nil, pendingErr
			}
			// Never claim old pending results are current during a BTC outage.
			// Confirmed SatoshiNet credits do not depend on that provider.
			view.pending.rewards = nil
		}
		return view, nil
	})
	if err != nil {
		return btcLuckyHistoryView{}, err
	}
	if !current() {
		return btcLuckyHistoryView{}, fmt.Errorf("BTC lucky history source changed during refresh")
	}
	return result.(btcLuckyHistoryView), nil
}

type btcLuckyBlocksReader interface {
	getBTCLuckyBlocks(string, int, int) (*sindexer.BTCLuckyBlocks, error)
}

func (v *btcLuckyHistoryView) refreshConfirmed(l2 IndexerRPCClient, address string, now time.Time) error {
	reader, ok := l2.(btcLuckyBlocksReader)
	if !ok {
		return fmt.Errorf("SatoshiNet indexer does not expose BTC lucky history")
	}
	tip, err := readBTCLuckyTip(l2, false)
	if err != nil {
		return err
	}
	sameTip := v.tip == tip
	if sameTip && (v.emptyForkReadAt.IsZero() || now.Before(v.emptyForkReadAt)) {
		return nil
	}
	from := -1
	if !sameTip && v.tip.hash != "" {
		extends, err := isBTCLuckyTipExtension(l2, v.tip, tip)
		if err != nil {
			return err
		}
		if extends {
			from = v.tip.height
		}
	}
	fork := !sameTip && v.tip.hash != "" && from < 0
	resetPending := fork
	latest, total, err := readBTCLuckyHistoryPages(reader, address, tip.height, from)
	if err != nil {
		return err
	}
	if from >= 0 && len(latest)+len(v.blocks) != total {
		// Equal indexed height can briefly have omitted a past payout. A
		// mismatched checkpoint needs one full repair, not a stuck refresh.
		from, resetPending = -1, true
		latest, _, err = readBTCLuckyHistoryPages(reader, address, tip.height, from)
		if err != nil {
			return err
		}
	}
	// At equal indexed height the index may still see a replaced branch,
	// even above a common checkpoint. Validate fresh rows, never the cached
	// rows already proven on an ancestor of this tip.
	for _, item := range latest {
		info, err := l2.GetTxInfo(item.AnchorTxID)
		if err != nil {
			return fmt.Errorf("verify BTC lucky history Anchor: %w", err)
		}
		// Forward progress does not invalidate the read if the pinned block
		// is still canonical after all the rows have been checked.
		if info == nil || info.TxID != item.AnchorTxID || info.BlockHeight != int64(item.L2Height) ||
			info.Confirmations < uint64(tip.height-item.L2Height+1) {
			return fmt.Errorf("BTC lucky history Anchor does not match the active SatoshiNet tip")
		}
	}
	if hash, err := l2.GetBlockHash(tip.height); err != nil || hash != tip.hash {
		return fmt.Errorf("SatoshiNet tip changed during BTC lucky history refresh")
	}
	if from >= 0 {
		latest = append(latest, v.blocks...)
	} else if resetPending {
		v.pending.tip = channelChainTip{}
		v.pending.rewards = nil
	}
	v.tip, v.blocks = tip, latest
	v.emptyForkReadAt = time.Time{}
	if fork && len(latest) == 0 {
		// An empty projection cannot prove its branch. Let the indexer catch
		// up before one extra read on the next regular refresh, not a new poll.
		v.emptyForkReadAt = now.Add(btcLuckyEmptyForkDelay)
	}
	return nil
}

func readBTCLuckyHistoryPages(reader btcLuckyBlocksReader, address string, indexedHeight, from int) ([]sindexer.BTCLuckyBlock, int, error) {
	var latest []sindexer.BTCLuckyBlock
	total := -1
	lastHeight := indexedHeight
	for start := 0; ; {
		page, err := reader.getBTCLuckyBlocks(address, start, btcLuckyHistoryPageSize)
		if err != nil {
			return nil, 0, err
		}
		if page == nil || page.IndexedHeight != indexedHeight || page.Total < start ||
			len(page.Items) != min(btcLuckyHistoryPageSize, page.Total-start) || total >= 0 && page.Total != total {
			return nil, 0, fmt.Errorf("BTC lucky history is not aligned with the active SatoshiNet tip")
		}
		total = page.Total
		for _, item := range page.Items {
			if item.RewardAddress != address || item.FundingUtxo == "" || item.AnchorTxID == "" ||
				item.L2Height <= 0 || item.L2Height > lastHeight {
				return nil, 0, fmt.Errorf("invalid BTC lucky history item")
			}
			lastHeight = item.L2Height
			if item.L2Height <= from {
				return latest, total, nil
			}
			latest = append(latest, item)
		}
		start += len(page.Items)
		if start == total {
			return latest, total, nil
		}
	}
}

func (p *Manager) refreshBTCLuckyPending(view btcLuckyPendingView, confirmed []sindexer.BTCLuckyBlock, payment []byte) (btcLuckyPendingView, error) {
	if p.l1IndexerClient == nil || p.l1IndexerBaseURL() == "" {
		return view, fmt.Errorf("Bitcoin indexer is not configured")
	}
	baseURL := p.l1IndexerBaseURL()
	source := p.l1IndexerClient.getActiveIndexer()
	if source == nil {
		return view, fmt.Errorf("Bitcoin indexer is unavailable")
	}
	scope := baseURL + "|" + btcLuckyHistorySource(source)
	current := func() bool {
		return scope == p.l1IndexerBaseURL()+"|"+btcLuckyHistorySource(p.l1IndexerClient.getActiveIndexer())
	}
	if view.scope != scope {
		view = btcLuckyPendingView{scope: scope}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !view.configured {
		info, err := readBTCLuckySettlementInfo(ctx, baseURL)
		if err != nil {
			return view, err
		}
		if address := info.Service.PublicChannelAddress; address != "" {
			view.script, err = btclucky.CoinbasePkScript(address, GetChainParam())
			if err != nil {
				return view, err
			}
			view.address = address
			view.maturity = info.Service.CoinbaseMaturity
		}
		view.configured = true
	}
	if view.address == "" {
		return view, nil
	}
	l1, _ := btcLuckyIndexerWithContext(ctx, source)
	tip, err := readBTCLuckyTip(l1, true)
	if err != nil {
		return view, err
	}
	if !current() {
		return view, fmt.Errorf("Bitcoin indexer changed during BTC lucky reward refresh")
	}
	if view.tip == tip {
		return view, nil
	}
	if l1.GetSyncHeight() != tip.height {
		return view, fmt.Errorf("Bitcoin indexer has not reached its active tip")
	}
	skip := make(map[string]bool, len(confirmed))
	for _, item := range confirmed {
		skip[item.FundingUtxo] = true
	}
	rewards, err := scanBTCLuckyPending(l1, tip, view.address, view.script, view.maturity, payment, skip)
	if err != nil {
		return view, err
	}
	if hash, err := l1.GetBlockHash(tip.height); err != nil || hash != tip.hash || !current() {
		return view, fmt.Errorf("Bitcoin tip or source changed during BTC lucky reward refresh")
	}
	view.tip, view.rewards = tip, rewards
	return view, nil
}

func (v btcLuckyHistoryView) rewards() []*BTCLuckyReward {
	rewards := make([]*BTCLuckyReward, 0, len(v.blocks)+len(v.pending.rewards))
	settled := make(map[string]bool, len(v.blocks))
	for _, block := range v.blocks {
		if settled[block.FundingUtxo] {
			continue
		}
		settled[block.FundingUtxo] = true
		rewards = append(rewards, &BTCLuckyReward{
			FundingUtxo: block.FundingUtxo, Amount: block.RewardSats, ReceivedAmount: block.MinerRewardSats,
			ReceivingAddress: block.RewardAddress, BTCHeight: block.BTCHeight, BTCBlockHash: block.BTCBlockHash,
			AnchorTxID: block.AnchorTxID, Status: "settled",
		})
	}
	for _, reward := range v.pending.rewards {
		if !settled[reward.FundingUtxo] {
			reward.payment = nil // the cache's internal payment script is not returned
			rewards = append(rewards, &reward)
		}
	}
	slices.SortStableFunc(rewards, func(a, b *BTCLuckyReward) int {
		if a.BTCHeight < b.BTCHeight {
			return 1
		}
		if a.BTCHeight > b.BTCHeight {
			return -1
		}
		return strings.Compare(a.FundingUtxo, b.FundingUtxo)
	})
	return rewards
}
