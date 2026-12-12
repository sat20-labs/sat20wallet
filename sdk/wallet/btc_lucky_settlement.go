package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

const btcLuckySettlementRetry = 30 * time.Second

// btcLuckySettlement is transient, single-worker state. Confirmed Anchors
// remain the source of truth; a restarted Core reconstructs this cache.
type btcLuckySettlement struct {
	scope              string
	configured         bool
	public             luckyPublicChannel
	maturity           uint64
	btcTip, satsNetTip channelChainTip
	nextTry, nextRead  time.Time
	forkRead           time.Time
	discovered         bool
	coreChecked, core  bool
	outputs            map[string]*luckySettlementOutput
}

type luckySettlementOutput struct {
	checked  bool
	reward   *BTCLuckyReward
	finished bool // the active SatoshiNet branch already binds this outpoint
	tx       *swire.MsgTx
}

// SettleBTCLuckyRewards runs an exclusive pass for the existing Core monitor.
// No wallet/manager lock covers network I/O.
func (p *Manager) SettleBTCLuckyRewards(owner common.Wallet) error {
	if p == nil || !p.btcLuckySettlementBusy.CompareAndSwap(false, true) {
		return nil
	}
	defer p.btcLuckySettlementBusy.Store(false)
	p.actionMonitorLock.Lock()
	run, ctx := p.actionMonitorStop, p.actionMonitorContext
	p.actionMonitorLock.Unlock()
	if run == nil || ctx == nil {
		return nil // the monitoring lifecycle has not started or is stopping
	}
	if p.btcLuckySettlementRun != run {
		p.btcLuckySettlement = btcLuckySettlement{}
		p.btcLuckySettlementRun = run
	}
	return p.settleBTCLuckyRewardsAt(ctx, owner, &p.btcLuckySettlement, time.Now())
}

func (p *Manager) settleBTCLuckyRewardsAt(ctx context.Context, owner common.Wallet, state *btcLuckySettlement, now time.Time) error {
	if !p.IsServerMode() || state == nil || owner == nil || owner.GetNodePubKey() == nil {
		return fmt.Errorf("BTC lucky settlement requires a Core wallet and runtime")
	}
	baseURL := p.l1IndexerBaseURL()
	if baseURL == "" || ctx.Err() != nil {
		return nil
	}
	core := owner.GetNodePubKey().SerializeCompressed()
	coreID := hex.EncodeToString(core)
	bootstrap := indexer.GetBootstrapPubKey()
	if coreID == bootstrap {
		return nil
	}
	scope := fmt.Sprintf("%s|%s|%s|%s", p.cfg.Chain, baseURL, coreID, bootstrap)
	if state.scope != scope {
		*state = btcLuckySettlement{scope: scope}
	}
	if now.Before(state.nextRead) {
		return nil
	}
	if !state.configured {
		info, err := readBTCLuckySettlementInfo(ctx, baseURL)
		if err != nil {
			state.nextRead = now.Add(btcLuckySettlementRetry)
			return err
		}
		if info.Service.PublicChannelAddress == "" {
			state.configured = true
			return nil
		}
		public, err := newLuckyPublicChannel(core)
		if err != nil {
			state.nextRead = now.Add(btcLuckySettlementRetry)
			return err
		}
		state.configured = true
		if public.address == info.Service.PublicChannelAddress {
			state.public, state.maturity = public, info.Service.CoinbaseMaturity
		}
	}
	if state.public.address == "" {
		return nil
	}
	if p.l1IndexerClient == nil || p.l2IndexerClient == nil {
		return fmt.Errorf("BTC lucky indexer is not configured")
	}
	l1, _ := btcLuckyIndexerWithContext(ctx, p.l1IndexerClient.getActiveIndexer())
	l2, l2HTTP := btcLuckyIndexerWithContext(ctx, p.l2IndexerClient.getActiveIndexer())
	if l1 == nil || l2 == nil {
		return fmt.Errorf("BTC lucky indexer is unavailable")
	}
	defer func() {
		if l2HTTP == nil || !l2HTTP.failover || ctx.Err() != nil {
			return
		}
		// Recover via the existing selector, but let only the NEXT full pass
		// see the new source and validate both tips before proceeding.
		if p.l2IndexerClient.selectIndexer(func(source IndexerRPCClient) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			client, _ := btcLuckyIndexerWithContext(ctx, source)
			return client.Ping()
		}) != nil {
			state.nextRead, state.nextTry = time.Time{}, now
		}
	}()
	changed, err := state.observeTips(l1, l2, now)
	if err != nil {
		state.nextRead = now.Add(btcLuckySettlementRetry)
		return err
	}
	forkRefresh := !state.forkRead.IsZero() && !now.Before(state.forkRead)
	if !changed && !forkRefresh && (state.nextTry.IsZero() || now.Before(state.nextTry)) {
		return nil
	}
	state.nextTry = time.Time{}
	if forkRefresh {
		state.discovered, state.forkRead = false, time.Time{}
	}
	if !state.discovered {
		points, err := coinbaseCandidates(l1, state.public.address)
		if err != nil {
			state.nextTry = now.Add(btcLuckySettlementRetry)
			return err
		}
		current := make(map[string]*luckySettlementOutput)
		for _, point := range points {
			if !strings.HasSuffix(point, ":0") {
				continue
			}
			previous := state.outputs[point]
			if previous == nil {
				previous = &luckySettlementOutput{}
			}
			current[point] = previous
		}
		state.outputs, state.discovered = current, true
	}
	var firstError error
	for point, output := range state.outputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		pending, err := p.advanceBTCLuckyOutput(ctx, state, owner, l1, l2, point, output)
		if pending {
			state.nextTry = now.Add(btcLuckySettlementRetry)
		}
		if firstError == nil && err != nil {
			firstError = fmt.Errorf("BTC lucky output %s: %w", point, err)
		}
		if l2HTTP != nil && l2HTTP.failover {
			break
		}
	}
	return firstError
}

// observeTips does not reuse the STP contract checkpoint: an idle monitor
// does not store its hash, and equal height alone cannot detect replacement.
func (s *btcLuckySettlement) observeTips(l1, l2 IndexerRPCClient, now time.Time) (bool, error) {
	btc, err := readBTCLuckyTip(l1, true)
	if err != nil {
		return false, fmt.Errorf("read BTC lucky Bitcoin tip: %w", err)
	}
	if s.btcTip == btc && s.discovered && len(s.outputs) == 0 && s.forkRead.IsZero() {
		return false, nil // nothing on the current Bitcoin chain to settle or rewind
	}
	satsNet, err := readBTCLuckyTip(l2, false)
	if err != nil {
		return false, fmt.Errorf("read BTC lucky SatoshiNet tip: %w", err)
	}
	btcChanged, satsNetChanged := s.btcTip != btc, s.satsNetTip != satsNet
	if !btcChanged && !satsNetChanged {
		return false, nil
	}
	// The sources of the UTXO/Ascend projections must have reached the actual
	// tips. In particular, a reorg cannot turn a stale lookup into dedup evidence.
	if btcChanged && l1.GetSyncHeight() != btc.height || satsNetChanged && l2.GetSyncHeight() != satsNet.height {
		return false, fmt.Errorf("BTC lucky indexer has not reached its active tip")
	}
	btcExtends, err := isBTCLuckyTipExtension(l1, s.btcTip, btc)
	if err != nil {
		return false, err
	}
	if len(s.outputs) != 0 && btcExtends {
		satsNetExtends, err := isBTCLuckyTipExtension(l2, s.satsNetTip, satsNet)
		if err != nil {
			return false, err
		}
		if !satsNetExtends {
			for _, output := range s.outputs {
				output.finished = false // an Anchor can disappear on a new L2 branch
			}
		}
	}
	if btcChanged {
		s.discovered = false
		s.forkRead = time.Time{}
		if !btcExtends {
			s.outputs = nil // source confirmations and block binding must be proved again
			// At equal height the index can still be serving the old UTXO list.
			// Give it one same-tip refresh after this fork; later tips discover as usual.
			s.forkRead = now.Add(btcLuckySettlementRetry)
		}
	}
	if satsNetChanged {
		s.coreChecked = false
	}
	s.btcTip, s.satsNetTip = btc, satsNet
	return true, nil
}

func readBTCLuckyTip(client IndexerRPCClient, bitcoin bool) (channelChainTip, error) {
	if bitcoin {
		if reader, ok := client.(interface {
			GetBitcoinTip() (*indexerwire.BitcoinTip, error)
		}); ok {
			tip, err := reader.GetBitcoinTip()
			if err != nil {
				return channelChainTip{}, err
			}
			if tip == nil {
				return channelChainTip{}, fmt.Errorf("missing Bitcoin tip")
			}
			return checkedBTCLuckyTip(tip.Height, tip.BlockHash)
		}
	}
	height := client.GetBestHeight()
	if height < 0 || height >= math.MaxInt32 {
		return channelChainTip{}, fmt.Errorf("invalid tip height %d", height)
	}
	hash, err := client.GetBlockHash(int(height))
	if err != nil {
		return channelChainTip{}, err
	}
	return checkedBTCLuckyTip(height, hash)
}

func checkedBTCLuckyTip(height int64, hash string) (channelChainTip, error) {
	parsed, err := chainhash.NewHashFromStr(hash)
	if height < 0 || height >= math.MaxInt32 || err != nil || *parsed == (chainhash.Hash{}) || parsed.String() != hash {
		return channelChainTip{}, fmt.Errorf("invalid chain tip at height %d", height)
	}
	return channelChainTip{height: int(height), hash: hash}, nil
}

func isBTCLuckyTipExtension(client IndexerRPCClient, previous, current channelChainTip) (bool, error) {
	if previous.hash == "" || previous == current {
		return true, nil
	}
	if current.height <= previous.height {
		return false, nil
	}
	hash, err := client.GetBlockHash(previous.height)
	if err != nil {
		return false, fmt.Errorf("check BTC lucky chain ancestry at %d: %w", previous.height, err)
	}
	if _, err := checkedBTCLuckyTip(int64(previous.height), hash); err != nil {
		return false, err
	}
	return hash == previous.hash, nil
}

func (p *Manager) advanceBTCLuckyOutput(ctx context.Context, state *btcLuckySettlement, owner common.Wallet,
	l1, l2 IndexerRPCClient, point string, output *luckySettlementOutput) (bool, error) {
	if output.finished {
		return false, nil
	}
	fresh := !output.checked
	if fresh {
		reward, err := inspectBTCLuckyReward(l1, point, state.public.script, nil)
		var invalid invalidBTCLuckyCoinbase
		if errors.Is(err, errNotBTCLuckyReward) || errors.As(err, &invalid) {
			output.checked = true
			return false, nil
		}
		if err != nil {
			return true, err
		}
		confirmations := state.btcTip.height - int(reward.BTCHeight) + 1
		if confirmations <= 0 || reward.Confirmations != uint64(confirmations) {
			return true, fmt.Errorf("Bitcoin tip changed while checking the source")
		}
		output.checked, output.reward = true, reward
	}
	reward := output.reward
	if reward == nil || uint64(state.btcTip.height-int(reward.BTCHeight)+1) < state.maturity {
		return false, nil
	}
	anchor, err := btcLuckyAscendData(l2, point)
	if err != nil {
		return true, err
	}
	if anchor != nil {
		// The indexed height can equal the actual height during a same-height
		// reorg. Before memoizing its Ascend, verify the transaction with the
		// live node, which serves confirmed POSv2 transactions only on its chain.
		if err := verifyBTCLuckyConfirmation(l2, state.satsNetTip, anchor); err != nil {
			return true, err
		}
		output.finished = true
		if anchor.Address != state.public.address || !matchesBTCLuckyAnchor(anchor, reward) {
			return false, fmt.Errorf("existing Anchor does not match the current BTC lucky source")
		}
		return false, nil
	}
	if !GetChainParam_SatsNet().POSV2Active(int32(state.satsNetTip.height + 1)) {
		return false, nil // activation is a chain change, not a same-tip retry
	}
	if !state.coreChecked {
		ok, err := l2.IsCoreNode(state.public.core)
		if err != nil {
			return true, err
		}
		state.coreChecked, state.core = true, ok
	}
	if !state.core {
		return false, nil
	}
	if output.tx == nil {
		tx, err := p.buildBTCLuckyAnchor(reward, state.public, owner)
		if err != nil {
			return true, err
		}
		output.tx = tx
	}
	tx := output.tx
	if raw, err := l2.GetRawTx(tx.TxID()); err == nil && raw != "" {
		known, err := DecodeMsgTx_SatsNet(raw)
		if err != nil || known.TxID() != tx.TxID() {
			return true, fmt.Errorf("BTC lucky pending Anchor lookup disagrees with candidate")
		}
		return true, nil // pending, retry later in case it is evicted
	} else if shouldSwitchIndexer(err) {
		return true, err // do not broadcast while the pinned L2 source is unavailable
	}
	if !fresh {
		// In particular a same-tip retry has not refreshed the address list.
		// Never use the cached source proof as evidence that the UTXO is unspent.
		if err := checkBTCLuckyUnspent(l1, point, state.public.script, reward.Amount); err != nil {
			return true, err
		}
	}
	p.mutex.RLock()
	live := p.wallet
	valid := live != nil && live.GetId() == owner.GetId() && live.GetNodePubKey() != nil &&
		bytes.Equal(live.GetNodePubKey().SerializeCompressed(), state.public.core)
	p.mutex.RUnlock()
	if !valid {
		return true, fmt.Errorf("BTC lucky Core wallet changed before settlement")
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if ENABLE_TESTING && NOT_SEND_TX {
		return false, nil
	}
	txid, err := l2.BroadCastTx_SatsNet(tx)
	if err == nil && txid != tx.TxID() {
		err = fmt.Errorf("BTC lucky broadcast returned a different transaction")
	}
	return true, err
}

func verifyBTCLuckyConfirmation(l2 IndexerRPCClient, tip channelChainTip, anchor *sindexer.AscendData) error {
	want := tip.height - anchor.Height + 1
	if anchor.AnchorTxId == "" || anchor.Height <= 0 || want <= 0 {
		return fmt.Errorf("BTC lucky Ascend does not match the active SatoshiNet height")
	}
	info, err := l2.GetTxInfo(anchor.AnchorTxId)
	if err != nil {
		return fmt.Errorf("verify BTC lucky Anchor on SatoshiNet: %w", err)
	}
	if info == nil || info.TxID != anchor.AnchorTxId || info.BlockHeight != int64(anchor.Height) || info.Confirmations != uint64(want) {
		return fmt.Errorf("BTC lucky Anchor confirmation does not match the active SatoshiNet tip")
	}
	return nil
}

func checkBTCLuckyUnspent(l1 IndexerRPCClient, point string, script []byte, value int64) error {
	if reader, ok := l1.(interface {
		GetBitcoinOutspend(string) (*indexerwire.BitcoinOutspend, error)
	}); ok {
		spend, err := reader.GetBitcoinOutspend(point)
		if err != nil {
			return err
		}
		if spend == nil || spend.Outpoint != point || !spend.Exists || spend.Spent || spend.SpendingTx != "" {
			return fmt.Errorf("BTC lucky funding output is not unspent")
		}
		return nil
	}
	output, err := l1.GetTxOutput(point)
	if err != nil {
		return err
	}
	if output == nil || output.Value() != value || !bytes.Equal(output.OutValue.PkScript, script) {
		return fmt.Errorf("BTC lucky unspent output mismatch")
	}
	return nil
}
