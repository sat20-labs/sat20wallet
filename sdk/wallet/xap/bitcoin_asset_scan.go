package xap

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"

	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const walletBTCChain = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)

// btcAssetScan uses the pinned accepted history for both public deployments
// and the outputs that refer to them. Hidden tickers never become queries.
type btcAssetScan struct {
	client    *IndexClient
	query     indexapi.Query
	network   CompactNetwork
	keys      *PersonalKeys
	recipient txcore.Recipient
	view      txcore.View
	deploys   map[string]txcore.BTCPublicMintDeployment
	gasRef    asset.Ref
}

type btcScanResult struct {
	handled bool
	deploy  bool
	coins   []btcWalletCoin
}

func (r *btcScanResult) clear() {
	for i := range r.coins {
		clear(r.coins[i].opening.Seed[:])
	}
}

type btcWalletCoin struct {
	id      envelope.OutPoint
	birth   indexapi.ActionOriginResponse
	action  indexapi.Action
	ordinal uint32
	ids     []string
	tier    txcore.DisclosureTier
	assets  []txcore.FullNativeAsset
	opening txcore.BasketSpend
}

func newBTCAssetScan(c *IndexClient, q indexapi.Query, n CompactNetwork, keys *PersonalKeys) (*btcAssetScan, error) {
	if keys.bitcoinPayment == ([34]byte{}) {
		return nil, nil
	}
	if _, ok := q.ExpectedView.Tip(walletBTCChain); !ok {
		return nil, nil
	}
	r, err := CompactRecipient(keys)
	if err != nil {
		return nil, err
	}
	s := &btcAssetScan{client: c, query: q, network: n, keys: keys, recipient: r,
		deploys: make(map[string]txcore.BTCPublicMintDeployment)}
	s.view = txcore.View{
		Context:           envelope.Context{Universe: keys.Universe, Chain: walletBTCChain},
		Enabled:           map[uint32]bool{walletBTCChain: true},
		NativeDeployments: make(map[string]txcore.NativeDeployment),
		NativeAssets:      make(map[string]txcore.Asset),
	}
	return s, nil
}

func (s *btcAssetScan) loadDeployments(ctx context.Context, blocks []assetCacheBlock) error {
	for _, b := range blocks {
		if b.Chain != walletBTCChain {
			continue
		}
		for _, a := range b.Actions {
			env, err := envelope.Decode(a.Envelope, s.network.Budget.Bytes)
			if err != nil {
				return err
			}
			if txcore.BTCGasDeployFrame(env) || txcore.BTCPublicDeployFrame(env) {
				r, err := s.recover(ctx, a)
				r.clear()
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *btcAssetScan) addDeployment(ticker string, host txcore.NativeDeployment, definition txcore.Asset) error {
	if _, ok := s.view.NativeDeployments[ticker]; ok {
		return indexapi.ErrChanged
	}
	s.view.NativeDeployments[ticker] = host
	s.view.NativeAssets[ticker] = definition
	return nil
}

func (s *btcAssetScan) origin(ctx context.Context, a indexapi.Action) (indexapi.ActionOriginResponse, envelope.TxID, error) {
	origin, err := s.client.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: s.query, TxID: a.TxID})
	if err != nil {
		return origin, envelope.TxID{}, err
	}
	row, _, err := indexapi.ReadAcceptedAction(ctx, s.client, s.query, origin)
	if err != nil {
		return origin, envelope.TxID{}, err
	}
	if origin.System || origin.Chain != walletBTCChain || row.Position != a.Position ||
		!bytes.Equal(row.Base, a.Base) || !bytes.Equal(row.Envelope, a.Envelope) {
		return origin, envelope.TxID{}, indexapi.ErrChanged
	}
	h, err := indexapi.ParseTxID(origin.HostTxID)
	return origin, h, err
}

func (s *btcAssetScan) recover(ctx context.Context, a indexapi.Action) (btcScanResult, error) {
	var result btcScanResult
	if err := a.BTCSettlement.Validate(s.view.Context.Chain, a.Envelope, s.network.Budget.Bytes); err != nil {
		return result, err
	}
	env, err := envelope.Decode(a.Envelope, s.network.Budget.Bytes)
	if err != nil {
		return result, err
	}
	fixed := txcore.BTCGasDeployFrame(env)
	deploy := txcore.BTCPublicDeployFrame(env)
	paid := txcore.BTCPaidMintFrame(env)
	gas := txcore.BTCMintFrame(env)
	localT := txcore.BTCTransferFrame(env) && len(env.Proofs) == 0 && len(env.Authorization) == 0
	basket, basketErr := txcore.ParseBTCBasket(env, s.network.Budget.Bytes)
	if !fixed && !deploy && !paid && !gas && !localT && basketErr != nil {
		return result, nil
	}
	result.handled, result.deploy = true, fixed || deploy
	origin, h, err := s.origin(ctx, a)
	if err != nil {
		return result, err
	}
	limit := s.network.Budget.Bytes
	var p envelope.TxID
	var ids []envelope.OutPoint
	var private *txcore.BTCPrivateMint
	host := txcore.NativeDeployment{HostChain: origin.Chain, HostTxID: origin.HostTxID}
	switch {
	case fixed:
		p, err = txcore.CheckBTCGasDeployBase(env, s.view.Context, h, a.Base, s.network.Budget)
		if err != nil || p.String() != a.TxID {
			return result, indexapi.ErrChanged
		}
		reg, ref, gasOrigin, err := s.client.client.ResolveGasDeploymentWithRef(ctx, s.query, s.view.Context, s.network.Budget, s.network.Slots)
		if err != nil {
			return result, err
		}
		key, err := reg.Key(s.view.Context, limit)
		if err != nil || key != s.network.Policy.AssetKey() || gasOrigin.HostTxID != host.HostTxID {
			return result, indexapi.ErrChanged
		}
		s.gasRef = ref
		view, _, err := s.client.CompactPublicDeploymentView(ctx, s.query, walletBTCChain, []asset.Ref{ref}, s.network)
		if err != nil {
			return result, err
		}
		if view.NativeDeployments["gas"] != host {
			return result, indexapi.ErrChanged
		}
		maps.Copy(view.NativeDeployments, s.view.NativeDeployments)
		maps.Copy(view.NativeAssets, s.view.NativeAssets)
		s.view = view
		return result, nil
	case deploy:
		d, err := txcore.ParseBTCPublicDeploy(env, limit)
		if err != nil {
			return result, err
		}
		p, change, err := d.CanonicalIDs(s.view.Context, h, a.Base, limit)
		if err != nil || p.String() != a.TxID {
			return result, indexapi.ErrChanged
		}
		terms := d.Terms()
		if err := s.addDeployment(terms.Ticker, host, txcore.Asset{Precision: terms.Precision}); err != nil {
			return result, err
		}
		s.deploys[terms.Ticker] = txcore.BTCPublicMintDeployment{Host: host, Terms: terms, Height: origin.Block.Height}
		if change != nil {
			ids = []envelope.OutPoint{*change}
		}
		result.coins, err = s.openOutputs(a, origin, ids, nil, nil)
		return result, err
	case paid:
		sealed, err := txcore.BTCPrivateMintFrame(env, limit)
		if err != nil {
			return result, err
		}
		if sealed {
			m, err := txcore.ParseBTCPrivateMint(a.Envelope, s.view.Context, limit)
			if err != nil {
				return result, err
			}
			var outs []txcore.BTCMixedOutput
			p, outs, err = m.CanonicalIDs(s.view.Context, h, a.Base, s.network.Slots, map[string]uint8{"gas": s.network.Policy.Precision()}, limit)
			if err != nil {
				return result, err
			}
			ids = btcRecoveryIDs(outs)
			private = &m
		} else {
			m, err := txcore.ParseBTCPaidMint(env, limit)
			if err != nil {
				return result, err
			}
			p, ids, err = m.CanonicalIDs(s.view.Context, h, a.Base, limit)
			if err != nil {
				return result, err
			}
		}
	case gas:
		_, id, output, err := txcore.CheckBTCGasMintBase(env, s.view.Context, h, a.Base, limit)
		if err != nil {
			return result, err
		}
		p, ids = id, []envelope.OutPoint{output}
	case localT:
		transfer, err := txcore.ParseBTCTransfer(env, limit)
		if err != nil {
			return result, err
		}
		p, ids, err = transfer.CanonicalTransparentIDs(s.view.Context, h, a.Base, limit)
		if err != nil {
			return result, err
		}
	default:
		var outs []txcore.BTCMixedOutput
		p, outs, err = basket.CheckBase(h, a.Base, s.network.Slots, limit)
		if err != nil {
			return result, err
		}
		ids = btcRecoveryIDs(outs)
	}
	if p.String() != a.TxID {
		return result, indexapi.ErrChanged
	}
	var transfer *txcore.BTCBasket
	if basketErr == nil {
		transfer = &basket
	}
	result.coins, err = s.openOutputs(a, origin, ids, private, transfer)
	return result, err
}

func btcRecoveryIDs(outs []txcore.BTCMixedOutput) []envelope.OutPoint {
	ids := make([]envelope.OutPoint, len(outs))
	for i, out := range outs {
		ids[i] = out.ID
	}
	return ids
}

func (s *btcAssetScan) openOutputs(a indexapi.Action, origin indexapi.ActionOriginResponse, ids []envelope.OutPoint,
	mint *txcore.BTCPrivateMint, basket *txcore.BTCBasket) ([]btcWalletCoin, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	limit := s.network.Budget.Bytes
	tx, err := xwire.ParseBase(a.Base, limit, false)
	if err != nil || len(tx.TxOut) != len(ids) || tx.Context != s.view.Context {
		return nil, indexapi.ErrChanged
	}
	all := make([]string, len(ids))
	for i, id := range ids {
		all[i] = id.String()
	}
	var mintBody txcore.PrivateMintBody
	if mint != nil {
		mintBody, err = txcore.DecodePrivateMintBody(mint.BodyBytes(), s.view.Context, limit)
		if err != nil {
			return nil, err
		}
	}
	var coins []btcWalletCoin
	for i, out := range tx.TxOut {
		if basket != nil && basket.Body.Outputs[i].SpendChain != walletBTCChain {
			continue
		}
		coin := btcWalletCoin{id: ids[i], birth: origin, action: a, ordinal: uint32(i), ids: all}
		switch {
		case out.SAssets == nil:
			if !bytes.Equal(out.PkScript, s.keys.bitcoinPayment[:]) {
				continue
			}
			coin.tier = txcore.TierTransparent
			for _, item := range out.Assets {
				if a.BTCSettlement.Excludes(item.Name.Ticker) {
					continue
				}
				value, err := s.asset(item.Name.Ticker, txcore.SemiEntry{Name: item.Name, Amount: item.Amount.Value})
				if err != nil {
					return nil, err
				}
				if int(value.Precision) != item.Amount.Precision {
					return nil, indexapi.ErrChanged
				}
				coin.assets = append(coin.assets, value)
			}
		case mint != nil:
			desc := mintBody.Outputs[i]
			if err := s.openMint(&coin, mint, desc, out.PkScript); err != nil {
				if desc.Tier == txcore.TierFullyHidden && errors.Is(err, txcore.ErrNotRecipient) {
					continue
				}
				return nil, err
			}
		case basket != nil:
			if err := s.openBasket(&coin, *basket, out.PkScript); err != nil {
				if basket.Body.Outputs[i].Tier == txcore.TierFullyHidden && errors.Is(err, txcore.ErrNotRecipient) {
					continue
				}
				return nil, err
			}
		default:
			return nil, indexapi.ErrChanged
		}
		if len(coin.assets) != 0 {
			coins = append(coins, coin)
		}
	}
	return coins, nil
}

func (s *btcAssetScan) asset(ticker string, item txcore.SemiEntry) (txcore.FullNativeAsset, error) {
	d, ok := s.view.NativeDeployments[ticker]
	if !ok {
		return txcore.FullNativeAsset{}, &txcore.MissingTicker{Ticker: ticker}
	}
	return txcore.FullNativeAsset{Name: item.Name, Deploy: d, Precision: s.view.NativeAssets[ticker].Precision, Amount: item.Amount}, nil
}

func (s *btcAssetScan) openMint(coin *btcWalletCoin, mint *txcore.BTCPrivateMint, desc txcore.TieredTransferOutput, script []byte) error {
	d, ok := s.deploys[mint.Ticker()]
	if !ok {
		return &txcore.MissingTicker{Ticker: mint.Ticker()}
	}
	if mature, err := asset.MintMature(d.Host.HostChain, d.Height, coin.birth.Block.Height); err != nil || !mature {
		return indexapi.ErrChanged
	}
	switch desc.Tier {
	case txcore.TierAssetHidden:
		if !bytes.Equal(script, s.keys.bitcoinPayment[:]) || desc.EncryptionKey != s.recipient.View {
			return nil
		}
		open, err := txcore.OpenBTCSemiMintOutput(s.view, d, mint.BodyBytes(), s.network.Budget.Bytes, script, s.keys.ViewSecret)
		if err != nil {
			return err
		}
		return s.setSemi(coin, open)
	case txcore.TierFullyHidden:
		open, err := txcore.OpenFullNativeMintOutput(s.view, d, mint.BodyBytes(), s.network.Budget.Bytes, s.keys.ViewSecret, s.recipient.OwnerRoot)
		if err != nil {
			return err
		}
		setFull(coin, open)
		return nil
	default:
		return indexapi.ErrChanged
	}
}

func (s *btcAssetScan) openBasket(coin *btcWalletCoin, b txcore.BTCBasket, script []byte) error {
	desc := b.Body.Outputs[coin.ordinal]
	limit := s.network.Budget.Bytes
	switch desc.Tier {
	case txcore.TierAssetHidden:
		if !bytes.Equal(script, s.keys.bitcoinPayment[:]) || desc.EncryptionKey != s.recipient.View {
			return nil
		}
		body, err := txcore.EncodeTieredTransfer(b.Body, limit)
		if err != nil {
			return err
		}
		rows, err := txcore.OpenSemiGroup(s.view, body, limit, desc.Group, s.keys.ViewSecret)
		if err != nil {
			return err
		}
		for _, open := range rows {
			if open.Index == coin.ordinal {
				return s.setSemi(coin, open)
			}
		}
		return indexapi.ErrChanged
	case txcore.TierFullyHidden:
		open, err := b.OpenFull(s.view, coin.ordinal, s.keys.ViewSecret, s.recipient.OwnerRoot, limit)
		if err != nil {
			return err
		}
		setFull(coin, open)
		return nil
	default:
		return indexapi.ErrChanged
	}
}

func (s *btcAssetScan) setSemi(coin *btcWalletCoin, open txcore.SemiOpening) error {
	coin.tier = txcore.TierAssetHidden
	coin.opening = txcore.BasketSpend{Seed: open.Seed, Assets: open.Assets}
	for _, item := range open.Assets {
		value, err := s.asset(item.Name.Ticker, item)
		if err != nil {
			return err
		}
		coin.assets = append(coin.assets, value)
	}
	return nil
}

func setFull(coin *btcWalletCoin, open txcore.FullNativeOpening) {
	coin.tier = txcore.TierFullyHidden
	coin.opening.Seed = open.Seed
	coin.assets = open.Assets
	for _, item := range open.Assets {
		coin.opening.Assets = append(coin.opening.Assets, txcore.SemiEntry{Name: item.Name, Amount: item.Amount})
	}
}

func (s *btcAssetScan) checkMember(ctx context.Context, coin btcWalletCoin) error {
	pub, err := s.client.NotePublication(ctx, indexapi.PublicationRequest{Query: s.query, SUTXOID: coin.id.String()})
	if err != nil {
		return err
	}
	if !pub.Current || pub.System || pub.Chain != coin.birth.Chain || pub.Block != coin.birth.Block ||
		pub.HostTxID != coin.birth.HostTxID || pub.TxID != coin.action.TxID || pub.Position != coin.action.Position ||
		pub.Output != coin.ordinal || !slices.Equal(pub.SUTXOIDs, coin.ids) || !pub.BTCSettlement.Equal(coin.action.BTCSettlement) ||
		!bytes.Equal(pub.Envelope, coin.action.Envelope) || !bytes.Equal(pub.Base, coin.action.Base) {
		return indexapi.ErrChanged
	}
	return nil
}

func clearBTCWalletCoins(coins map[string]btcWalletCoin) {
	for id := range coins {
		coins[id] = btcWalletCoin{}
		delete(coins, id)
	}
}

func (s *btcAssetScan) addBalances(ctx context.Context, out *AssetSnapshot, totals map[string]*AssetBalance,
	coins map[string]btcWalletCoin, reserved map[string]bool) error {
	if len(coins) == 0 {
		return nil
	}
	ids := slices.Sorted(maps.Keys(coins))
	for batch := range slices.Chunk(ids, indexapi.MaxItems) {
		spent, err := s.client.Spent(ctx, indexapi.SpentRequest{Query: s.query, Chain: walletBTCChain, IDs: batch, ResolveBTCD3: true})
		if err != nil {
			return err
		}
		for _, item := range spent.Items {
			coin := coins[item.ID]
			if item.Spent {
				continue
			}
			if err := s.checkMember(ctx, coin); err != nil {
				return err
			}
			tier := coin.tier
			basket := AssetBasket{ID: item.ID, SpendChain: walletBTCChain, Tier: &tier, Reserved: reserved[item.ID],
				Spendable: !item.RegistrationPending && s.query.ExpectedView.MatureBlock(walletBTCChain, coin.birth.Block)}
			for _, a := range coin.assets {
				host := a.Deploy
				amount := AssetAmount{Name: a.Name.String(), Deployment: &host, SpendChain: walletBTCChain,
					Precision: a.Precision, Amount: a.Amount.String()}
				if a.Name.Ticker == "gas" {
					amount.Name, amount.Deployment = "", nil
					amount.AssetKey = indexapi.Hex(s.network.Policy.AssetKey())
					amount.Ref = strconv.FormatUint(uint64(s.gasRef), 10)
					amount.Mode = uint8(asset.Transparent)
				}
				if err := addAssetBalance(totals, basket, amount, a.Amount); err != nil {
					return err
				}
				basket.Assets = append(basket.Assets, amount)
			}
			out.Baskets = append(out.Baskets, basket)
		}
	}
	return nil
}

// SignRestoredBitcoinBasket derives openings from the selected account's
// complete scan. The basket signer checks the public funding and outputs.
func (m *AssetManager) SignRestoredBitcoinBasket(ctx context.Context, keys *PersonalKeys, wallet *HostWallet,
	base *wire.MsgTx, funds []BitcoinFeeInput, proof *txcore.BasketProof, request BitcoinBasketRequest) (*wire.MsgTx, error) {
	if len(request.Openings) != 0 {
		return nil, indexapi.ErrRequest
	}
	q, v, openings, err := m.openBitcoinInputs(ctx, keys, request.Transfer.Inputs)
	if err != nil {
		return nil, err
	}
	defer func() {
		for id := range openings {
			openings[id] = txcore.BasketSpend{}
			delete(openings, id)
		}
	}()
	request.Openings = openings
	request.Sender = keys.SenderRecovery
	return m.client.SignBitcoinBasket(ctx, q, m.network, wallet, base, funds, v, proof, request)
}

func (m *AssetManager) openBitcoinInputs(ctx context.Context, keys *PersonalKeys, input []envelope.TxIn) (
	indexapi.Query, txcore.View, map[envelope.OutPoint]txcore.BasketSpend, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q, status, err := m.pinKeys(ctx, keys)
	fail := func(err error) (indexapi.Query, txcore.View, map[envelope.OutPoint]txcore.BasketSpend, error) {
		return q, txcore.View{}, nil, err
	}
	if err != nil {
		return fail(err)
	}
	if m.cache.ReplayEpoch != status.LiveView.ReplayEpoch || !cacheComplete(m.cache, status) {
		return fail(indexapi.ErrNotReady)
	}
	_, coins, scan, err := m.recoverWalletCoins(ctx, q, keys)
	if err != nil {
		return fail(err)
	}
	defer clearBTCWalletCoins(coins)
	if scan == nil || len(input) == 0 {
		return fail(indexapi.ErrRequest)
	}
	locks, err := m.locker.Reconcile(ctx, m.client)
	if err != nil {
		return fail(err)
	}
	if !locks.Ready || !locks.View.Equal(*q.ExpectedView) {
		return fail(indexapi.ErrNotReady)
	}
	v, _, err := m.client.CompactPublicDeploymentView(ctx, q, walletBTCChain, []asset.Ref{scan.gasRef}, m.network)
	if err != nil {
		return fail(err)
	}
	openings := make(map[envelope.OutPoint]txcore.BasketSpend)
	for _, in := range input {
		id := in.PreviousOutPoint.String()
		coin, ok := coins[id]
		if !ok {
			return fail(indexapi.ErrNotFound)
		}
		if slices.Contains(locks.LockedInputs, id) {
			return fail(ErrSUTXOLocked)
		}
		if !q.ExpectedView.MatureBlock(walletBTCChain, coin.birth.Block) {
			return fail(ErrPersonalImmature)
		}
		if err := scan.checkMember(ctx, coin); err != nil {
			return fail(err)
		}
		if coin.tier != txcore.TierTransparent {
			opening := coin.opening
			if coin.tier == txcore.TierFullyHidden {
				opening.Secret = keys.SpendSecret
			}
			openings[coin.id] = opening
		}
	}
	maps.Copy(v.NativeDeployments, scan.view.NativeDeployments)
	maps.Copy(v.NativeAssets, scan.view.NativeAssets)
	return q, v, openings, nil
}
