package wallet

import (
	"context"
	"fmt"
	"slices"

	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// XAPPlanTransfer uses the unlocked runtime and returns a preview without signing
// secrets: exact whole-basket inputs, payments, change and XAP Gas. The amounts
// and holdings are still private wallet information. It neither reserves
// the inputs nor authorizes signing/submission, and does not depend on DKVS.
func (p *Manager) XAPPlanTransfer(ctx context.Context, config XAPAssetConfig, request xapsdk.TransferRequest) (xapsdk.TransferPlan, error) {
	session, manager, err := p.xapAssets(ctx, config)
	if err != nil {
		return xapsdk.TransferPlan{}, err
	}
	keys, err := p.xapKeys(session)
	if err != nil {
		return xapsdk.TransferPlan{}, err
	}
	defer keys.Clear()
	plan, err := manager.PlanTransfer(ctx, keys, request)
	if err != nil {
		return xapsdk.TransferPlan{}, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return xapsdk.TransferPlan{}, err
	}
	return plan, nil
}

// XAPSignBitcoinBasket signs a reviewed Bitcoin basket with the current account.
// The wallet supplies the openings from its verified scan. Submission is separate.
func (p *Manager) XAPSignBitcoinBasket(ctx context.Context, config XAPAssetConfig, base *btcwire.MsgTx,
	funds []xapsdk.BitcoinFeeInput, proof *txcore.BasketProof, request xapsdk.BitcoinBasketRequest) (*btcwire.MsgTx, error) {
	session, assets, err := p.xapAssets(ctx, config)
	if err != nil {
		return nil, err
	}
	wallet, err := p.xapWallet(session)
	if err != nil {
		return nil, err
	}
	keys, err := xapAccountKeys(wallet, session.scope.Account, session.scope.Universe)
	if err != nil {
		return nil, err
	}
	defer keys.Clear()
	host, err := xapsdk.NewHostWallet(wallet, session.scope.Account)
	if err != nil {
		return nil, err
	}
	signed, err := assets.SignRestoredBitcoinBasket(ctx, keys, host, base, funds, proof, request)
	if err != nil {
		return nil, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return nil, err
	}
	return signed, nil
}

// XAPPrepareBTCReturn reviews an ordinary T departure to a selected Bitcoin
// output owned by this account. The existing L1 wallet lock excludes that
// output from ordinary selection. Signing and broadcasting are separate.
func (p *Manager) XAPPrepareBTCReturn(ctx context.Context, config XAPConfig, input snwire.OutPoint,
	prev *snwire.TxOut, target btcwire.OutPoint) (*snwire.NativeXAPFrame, error) {
	plan, err := p.xapBTCReturn(ctx, config, []btcwire.OutPoint{target})
	if err != nil {
		return nil, err
	}
	draft, err := xapsdk.PrepareNativeDeAnchor(plan.context, input, prev, plan.routes[0], plan.maxBytes)
	if err != nil {
		return nil, err
	}
	if err := p.reserveXAPBTCReturn(ctx, plan); err != nil {
		return nil, err
	}
	return draft, nil
}

type xapBTCReturnPlan struct {
	session   *xapSession
	locker    *UtxoLocker
	l1        *IndexerRPCClientMgr
	address   string
	context   snwire.NativeXAPContext
	view      indexapi.View
	slots     map[byte]uint32
	relations []indexapi.Relation
	maxBytes  int
	targets   []btcwire.OutPoint
	routes    [][]byte
}

func (p *Manager) xapBTCReturn(ctx context.Context, config XAPConfig, targets []btcwire.OutPoint) (*xapBTCReturnPlan, error) {
	if ctx == nil || slices.ContainsFunc(targets, func(target btcwire.OutPoint) bool {
		return target.Hash == (xwire.TxID{})
	}) {
		return nil, indexapi.ErrRequest
	}
	session, err := p.xapSession(config)
	if err != nil {
		return nil, err
	}
	status, err := session.client.Status(ctx)
	if err != nil {
		return nil, err
	}
	if !status.Ready {
		return nil, indexapi.ErrNotReady
	}
	universe, err := indexapi.ParseID(config.Universe)
	if err != nil || status.Identity.Universe != config.Universe {
		return nil, indexapi.ErrInstance
	}
	btc := status.Identity.IssuanceChain
	chain, err := envelope.ChainTag(envelope.SatoshiNet, byte(btc))
	if err != nil || btc>>8 != uint32(envelope.Bitcoin) {
		return nil, indexapi.ErrUnsupported
	}
	if !slices.ContainsFunc(status.Identity.Hosts, func(h indexapi.Host) bool {
		return h.Chain == btc && h.Network == session.scope.Network
	}) {
		return nil, indexapi.ErrInstance
	}
	if _, ok := status.LiveView.Tip(chain); !ok {
		return nil, indexapi.ErrUnsupported
	}
	budget, slots, _, _, err := status.Identity.Binding()
	if err != nil {
		return nil, err
	}
	p.mutex.RLock()
	if p.wallet == nil || p.l1IndexerClient == nil || p.utxoLockerL1 == nil ||
		walletFingerprint(p.wallet) != session.scope.Wallet || p.wallet.GetSubAccount() != session.scope.Account || _chain != session.scope.Network {
		p.mutex.RUnlock()
		return nil, ErrXAPScopeChanged
	}
	address := p.wallet.GetAddress()
	l1, locker := p.l1IndexerClient, p.utxoLockerL1
	p.mutex.RUnlock()
	btcTip, ok := status.LiveView.Tip(btc)
	if !ok || btcTip.Height < 0 {
		return nil, indexapi.ErrNotReady
	}
	btcHash, err := l1.GetBlockHash(int(btcTip.Height))
	if err != nil {
		return nil, err
	}
	if btcHash != btcTip.Hash {
		return nil, indexapi.ErrChanged
	}
	tag, err := envelope.EncodeChainTag(chain)
	if err != nil {
		return nil, err
	}
	plan := &xapBTCReturnPlan{session: session, locker: locker, l1: l1, address: address,
		context: snwire.NativeXAPContext{Universe: universe, ExecChain: tag},
		view:    status.LiveView, slots: slots, relations: status.Identity.Relations,
		maxBytes: min(budget.Bytes, indexapi.MaxSignedTransactionBytes),
		targets:  slices.Clone(targets), routes: make([][]byte, len(targets))}
	for i, target := range targets {
		route, err := xwire.EncodeBTCXAPDescendD3TM(btc, target)
		if err != nil {
			return nil, err
		}
		plan.routes[i] = route
	}
	return plan, nil
}

func (p *Manager) reserveXAPBTCReturn(ctx context.Context, plan *xapBTCReturnPlan) error {
	p.l1SendMu.Lock()
	defer p.l1SendMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	coins, err := plan.l1.GetUtxosWithAddress(plan.address)
	if err != nil {
		return err
	}
	points := make([]string, len(plan.targets))
	targetCoins := make(map[string]*btcwire.TxOut, len(plan.targets))
	for i, target := range plan.targets {
		points[i] = target.String()
		coin := coins[points[i]]
		if err := plan.confirmedTarget(ctx, target, coin); err != nil {
			return err
		}
		targetCoins[points[i]] = coin
	}
	excluded, err := plan.targetExclusions(ctx, targetCoins)
	if err != nil {
		return err
	}
	for _, point := range points {
		if excluded[point] {
			return fmt.Errorf("%w: ineligible BTC target %s", indexapi.ErrRequest, point)
		}
	}
	return p.lockXAPBTCTargets(plan, points)
}

func (p *Manager) lockXAPBTCTargets(plan *xapBTCReturnPlan, points []string) error {
	if err := p.checkXAPScope(plan.session); err != nil {
		return err
	}
	scope := plan.session.scope
	owner := UtxoLockOwner{Origin: "xap-btc-return", Network: scope.Network,
		WalletFingerprint: scope.Wallet, AccountIndex: scope.Account}
	return plan.locker.lockUtxosForOwner(points, owner.Origin, owner)
}
