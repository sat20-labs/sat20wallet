//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type BasketHolding struct {
	Frozen      bool
	PendingTxID string
	Point       wire.OutPoint
	MatureAt    uint64
	Assets      []txcore.SemiEntry
}
type BasketWallet struct {
	Heads   accounteth.Heads
	Outputs []BasketHolding
	// Spendable is the confirmed mature total. Available excludes local holds.
	Spendable, Immature map[string]*big.Int
	Available, Frozen   map[string]*big.Int
	Pages               int
}

func (c *IndexClient) basketCoin(ctx context.Context, s indexapi.AccountStatus, id wire.OutPoint) (account.BasketCoin, error) {
	q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Limit: 1}
	q.Point = &id
	p, err := c.AccountRead(ctx, indexapi.AccountBalancePath, q)
	if err != nil {
		return account.BasketCoin{}, err
	}
	return p.Baskets[0], nil
}

// A real M outpoint must never be silently selected as ordinary fee funding.
func (c *IndexClient) checkPlainCoins(ctx context.Context, s indexapi.AccountStatus, points []wire.OutPoint) error {
	if s.Rules.BasketKey == "" {
		return nil
	}
	for _, id := range points {
		if c.usingBalance() && c.pages.plain[id] {
			continue
		}
		_, err := c.basketCoin(ctx, s, id)
		if errors.Is(err, indexapi.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		return ErrBTCAccountPreflight
	}
	return nil
}

type btcBasketSession struct {
	status indexapi.AccountStatus
	read   indexapi.PlanViewRequest
	heads  accounteth.Heads
	owner  string
	script []byte
	state  account.StateView
	view   txcore.View
}

func (c *IndexClient) basketSession(ctx context.Context, w *HostWallet) (btcBasketSession, error) {
	var z btcBasketSession
	if w == nil || nilWallet(w.backend) {
		return z, indexapi.ErrRequest
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return z, err
	}
	return c.btcBasketAt(ctx, script)
}

func (c *IndexClient) btcBasketAt(ctx context.Context, script []byte) (btcBasketSession, error) {
	var z btcBasketSession
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	if s.Rules.BasketKey == "" || s.Genesis != chaincfg.RegressionNetParams.GenesisHash.String() ||
		checkBTCAccountNetwork(&chaincfg.RegressionNetParams, s.Rules.Bitcoin) != nil {
		return z, indexapi.ErrUnsupported
	}
	q.Limit = 1
	page, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return z, err
	}
	v, view, err := c.basketRegistry(ctx, s, page.Heads, s.Rules.Bitcoin, uint64(s.Head.Height)+1)
	if err != nil {
		return z, err
	}
	return btcBasketSession{status: s, read: q, heads: page.Heads, owner: hex.EncodeToString(script),
		script: script, state: v, view: view}, nil
}

// Exports check every input. A local C replay needs only the inputs
// that funded this address, identified by their original payment index.
func readCPriors(r account.Result, owner string, read func(account.CInput) (account.BasketCoin, error)) (map[int]*account.BasketCoin, error) {
	var priors map[int]*account.BasketCoin
	for i := 0; r.Confidential != nil && i <= len(r.CExtras); i++ {
		row := r.CAt(i).Transfer
		if row.Input == nil || owner != "" && (row.Destination != 0 || row.To != owner) {
			continue
		}
		rec, err := read(*row.Input)
		if err != nil {
			return nil, err
		}
		if rec.Previous.ID != row.Input.Point || !rec.ValidTier(row.Input.Full) {
			return nil, indexapi.ErrChanged
		}
		if priors == nil {
			priors = make(map[int]*account.BasketCoin)
		}
		priors[i] = &rec
	}
	return priors, nil
}

func (c *IndexClient) btcCPriors(ctx context.Context, s indexapi.AccountStatus, r account.Result, owner string) (map[int]*account.BasketCoin, error) {
	return readCPriors(r, owner, func(in account.CInput) (account.BasketCoin, error) {
		return c.basketCoin(ctx, s, in.Point)
	})
}

// A return shares the proof of its corresponding funding item.
func cCoinPart(t *account.Transaction, r account.Result, coin account.BasketCoin, gas string) (account.Transaction, *account.CEffect, bool) {
	if !r.ValidCFlow(gas, t.FeePayer) || !r.MatchesC(*t) {
		return account.Transaction{}, nil, false
	}
	n := t.COutputPart(coin.Previous.Num)
	part, e := t.CPart(n), r.CAt(n)
	if e == nil || part.Confidential == nil {
		return account.Transaction{}, nil, false
	}
	for _, row := range r.Created {
		if row.Previous.ID == coin.Previous.ID {
			return part, e, reflect.DeepEqual(row, coin)
		}
	}
	return account.Transaction{}, nil, false
}

// The accepted C directive is the creator. Rebuild its M output from the
// signed host and current branch, then check the decrypted M commitment.
func openCMReceipt(v txcore.View, t *account.Transaction, r account.Result, coin account.BasketCoin, prior *account.BasketCoin,
	state account.StateView, status indexapi.AccountStatus, domain [32]byte, k *PersonalKeys) (txcore.SemiOpening, error) {
	src, err := cmOriginal(t, r, coin, prior, state, status, domain)
	if err != nil {
		return txcore.SemiOpening{}, err
	}
	return src.Statement.OpenBasketM(v, src.Receipt, k.ViewSecret)
}

func cmOriginal(t *account.Transaction, r account.Result, coin account.BasketCoin, prior *account.BasketCoin,
	state account.StateView, status indexapi.AccountStatus, domain [32]byte) (*txcore.NativeCSource, error) {
	original := t
	part, e, ok := cCoinPart(t, r, coin, status.Rules.GasTxID)
	if !ok || !part.Confidential.MOutput || prior != nil && prior.SpentBy != t.TxID {
		return nil, indexapi.ErrChanged
	}
	t = &part
	a, ok := state.Assets[t.Ticker]
	if !ok || a.TxID != e.DeployID {
		return nil, indexapi.ErrChanged
	}
	st, err := t.CStatement(domain, status.Rules.ETHGenesis, a, e.Before, prior)
	if err != nil {
		return nil, err
	}
	want, err := original.CPrivateAt(coin.Previous.Num, st)
	if err != nil || !reflect.DeepEqual(want, coin) {
		return nil, indexapi.ErrChanged
	}
	return &txcore.NativeCSource{Ordinal: coin.Previous.Num, Ticker: t.Ticker, Statement: st, Receipt: e.Transfer.Receipt}, nil
}

// Get only the creator of a live output. Its public data must match both
// the physical outpoint and the authenticated logical payment ordinal.
func (c *IndexClient) openBasket(ctx context.Context, s btcBasketSession, keys *PersonalKeys, coin account.BasketCoin) (txcore.SemiOpening, BitcoinFeeInput, error) {
	var empty txcore.SemiOpening
	var z BitcoinFeeInput
	p := coin.Previous
	if coin.Owner != s.owner || coin.SpentBy != "" || coin.Height > s.heads.Bitcoin.Height || coin.MatureAt < coin.Height ||
		p.Output.Tier != txcore.TierAssetHidden {
		return empty, z, indexapi.ErrChanged
	}
	if p.Context.Chain == account.PlanNativeChain {
		return c.openDeparture(ctx, s.heads, coin.Origin, coin, keys)
	}
	if p.Context.Chain == accounteth.Chain {
		return c.openETHToBTC(ctx, s, keys, coin)
	}
	if p.Context != s.view.Context || coin.Origin != "" {
		return empty, z, indexapi.ErrChanged
	}
	st, t, err := c.btcTransaction(ctx, s.status, s.heads.ReplayEpoch, p.ID.Hash.String(), &s.heads)
	if err != nil {
		return empty, z, err
	}
	if t == nil || t.Height != coin.Height || st.Host.Event == nil || !st.Host.Event.Result.Accepted() {
		return empty, z, indexapi.ErrChanged
	}
	if row := t.Confidential; row != nil {
		var prior *account.BasketCoin
		part := t.CPart(t.COutputPart(p.Num)).Confidential
		if part == nil {
			return empty, z, indexapi.ErrChanged
		}
		if part.Input != nil {
			rec, err := c.basketCoin(ctx, s.status, part.Input.Point)
			if err != nil {
				return empty, z, err
			}
			prior = &rec
		}
		domain, err := indexapi.ParseID(s.status.Instance)
		if err != nil {
			return empty, z, err
		}
		o, err := openCMReceipt(s.view, t, st.Host.Event.Result, coin, prior, s.state, s.status, domain, keys)
		if err != nil {
			return empty, z, err
		}
		return o, BitcoinFeeInput{PreviousTransaction: st.Host.Original, OutputIndex: p.ID.Index}, nil
	}
	if t.Basket == nil {
		return empty, z, indexapi.ErrChanged
	}
	if !validBasketDue(*t, coin.MatureAt) || t.Operation == envelope.Mint && !checkMintOriginal(s.status, *st.Host.Event, *t) {
		return empty, z, indexapi.ErrChanged
	}
	m := t.Basket.Move
	i := p.Num
	if uint64(i) >= uint64(len(m.Body.Outputs)) || m.Vouts[i] != p.ID.Index || !bytes.Equal(t.Basket.Scripts[i], s.script) || !reflect.DeepEqual(m.Body.Outputs[i], p.Output) {
		return empty, z, indexapi.ErrChanged
	}
	openings, err := txcore.OpenSemiGroup(s.view, m.BodyBytes, s.status.MaxActionBytes, p.Output.Group, keys.ViewSecret)
	if err != nil {
		return empty, z, err
	}
	if len(openings) != 1 || openings[0].Index != i || len(openings[0].Assets) != p.Output.EntryCount {
		return empty, z, indexapi.ErrChanged
	}
	return openings[0], BitcoinFeeInput{PreviousTransaction: st.Host.Original, OutputIndex: p.ID.Index}, nil
}

// The current funding view is only used to prepare a new export or
// registration. Historical recovery must work after this outpoint is spent.
func (c *IndexClient) checkBTCTarget(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, point envelope.OutPoint, address string) error {
	if err := c.checkPlainCoins(ctx, s, []wire.OutPoint{point}); err != nil {
		return err
	}
	var after *indexapi.BTCFundCursor
	for {
		p, err := c.BTCFunding(ctx, address, after, indexapi.MaxItems)
		if err != nil {
			return err
		}
		if p.Heads != heads {
			return indexapi.ErrChanged
		}
		for _, u := range p.Coins {
			if u.TxID == point.Hash.String() && u.Input.OutputIndex == point.Index && u.HostReady {
				return nil
			}
		}
		if after = p.Next; after == nil {
			return ErrBTCAccountPreflight
		}
	}
}

// Both arrival paths have already matched the coin to the source and
// registration. Check the deployment on this branch before opening it.
func checkRoutedCM(v txcore.View, p txcore.SemiPrevious, src *txcore.NativeCSource) error {
	st := src.Statement
	dep, ok := v.NativeDeployments[src.Ticker]
	if !ok || dep.HostChain != uint32(envelope.Regtest) || dep.HostTxID != hex.EncodeToString(st.Deployment[:]) ||
		v.NativeAssets[src.Ticker].Precision != st.Precision || src.Ordinal != p.Num || st.Context != p.Context ||
		st.Semi == nil || st.Semi.Destination != v.Context.Chain || st.Semi.Ticker != src.Ticker || src.Receipt.Semi == nil ||
		src.Receipt.Semi.Commitment != p.Output.Commitment {
		return indexapi.ErrChanged
	}
	return nil
}

func openRoutedCM(v txcore.View, p txcore.SemiPrevious, src *txcore.NativeCSource, k *PersonalKeys) (txcore.SemiOpening, error) {
	var z txcore.SemiOpening
	if err := checkRoutedCM(v, p, src); err != nil {
		return z, err
	}
	o, err := src.Statement.OpenM(src.Receipt, k.ViewSecret)
	if err != nil {
		return z, err
	}
	if o.Index != p.Num || len(o.Assets) != 1 {
		return z, indexapi.ErrChanged
	}
	return o, nil
}

func (c *IndexClient) openETHToBTC(ctx context.Context, s btcBasketSession, keys *PersonalKeys, coin account.BasketCoin) (txcore.SemiOpening, BitcoinFeeInput, error) {
	var z txcore.SemiOpening
	var input BitcoinFeeInput
	p := coin.Previous
	src, err := c.TrackETHExport(ctx, coin.Origin, p.Num)
	if err != nil {
		return z, input, err
	}
	if src.Heads != s.heads || src.Bitcoin == nil || src.Basket == nil || !reflect.DeepEqual(coin, *src.Basket) {
		return z, input, indexapi.ErrChanged
	}
	if fromC := src.MOutputs[p.Num]; fromC != nil {
		o, err := openRoutedCM(s.view, p, fromC, keys)
		if err != nil {
			return z, input, err
		}
		return o, src.physical, nil
	}
	raw, err := txcore.EncodeTieredTransfer(src.Body, s.status.MaxActionBytes)
	if err != nil {
		return z, input, err
	}
	v := s.view
	v.Context, v.Height = p.Context, src.Event.Height
	rows, err := txcore.OpenSemiGroup(v, raw, s.status.MaxActionBytes, p.Output.Group, keys.ViewSecret)
	if err != nil {
		return z, input, err
	}
	if len(rows) != 1 || rows[0].Index != p.Num || len(rows[0].Assets) != 1 {
		return z, input, indexapi.ErrChanged
	}
	return rows[0], src.physical, nil
}

// RestoreBTCBaskets returns no partial balance on a missing page or stale
// view. History is not used for balance reconstruction.
func (c *IndexClient) RestoreBTCBaskets(ctx context.Context, w *HostWallet, limit int) (BasketWallet, error) {
	var z BasketWallet
	if limit < 1 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	s, err := c.basketSession(ctx, w)
	if err != nil {
		return z, err
	}
	keys, err := btcMKeys(w, s.view.Context)
	if err != nil {
		return z, err
	}
	defer keys.Clear()
	return c.liveBTCBaskets(ctx, s, keys, limit)
}

// Copy only the incoming capability. Neither a signing key nor the
// sender's recovery key belongs in the unspent-output reader.
func basketViewer(keys *PersonalKeys, limit int) (*PersonalKeys, error) {
	if keys == nil || keys.Universe == ([32]byte{}) || limit < 1 || limit > indexapi.MaxItems {
		return nil, indexapi.ErrRequest
	}
	if _, err := encryption.PublicKey(encryption.EdwardsPoseidon2V0, keys.ViewSecret); err != nil {
		return nil, indexapi.ErrRequest
	}
	return &PersonalKeys{Universe: keys.Universe, ViewSecret: keys.ViewSecret}, nil
}

// ViewBTCBaskets reads an address's live M outputs without a host wallet.
func (c *IndexClient) ViewBTCBaskets(ctx context.Context, address string, keys *PersonalKeys, limit int) (BasketWallet, error) {
	var z BasketWallet
	view, err := basketViewer(keys, limit)
	if err != nil {
		return z, err
	}
	defer view.Clear()
	to, err := btcAccountRecipient(address, &chaincfg.RegressionNetParams)
	if err != nil {
		return z, err
	}
	s, err := c.btcBasketAt(ctx, to.PkScript)
	if err != nil {
		return z, err
	}
	if view.Universe != s.view.Context.Universe {
		return z, indexapi.ErrInstance
	}
	return c.liveBTCBaskets(ctx, s, view, limit)
}

func (c *IndexClient) liveBTCBaskets(ctx context.Context, s btcBasketSession, keys *PersonalKeys, limit int) (BasketWallet, error) {
	var z BasketWallet
	q := indexapi.AccountQuery{HostQuery: s.status.HostQuery, Head: s.status.Head, Owner: s.owner, Limit: limit}
	q.Unspent = true
	result := BasketWallet{Heads: s.heads, Spendable: make(map[string]*big.Int), Immature: make(map[string]*big.Int)}
	var last []byte
	for {
		page, err := c.AccountRead(ctx, indexapi.AccountBalancePath, q)
		if err != nil {
			return z, err
		}
		if q.After != "" && len(page.Baskets) == 0 {
			return z, indexapi.ErrChanged
		}
		result.Pages++
		for _, coin := range page.Baskets {
			id := coin.Previous.ID
			key := xwire.AppendOutPoint(nil, id)
			if bytes.Compare(key, last) <= 0 {
				return z, indexapi.ErrChanged
			}
			last = key
			opening, _, err := c.openBasket(ctx, s, keys, coin)
			if err != nil {
				return z, err
			}
			result.add(coin, opening, s.heads.Bitcoin.Height)
			clear(opening.Seed[:])
		}
		if page.Next == "" {
			break
		}
		q.After = page.Next
	}
	if _, err := c.readPlanView(ctx, s.read, &s.heads); err != nil {
		return z, err
	}
	if err := c.basketAvailability(ctx, s.status, s.view.Context.Chain, &result); err != nil {
		return z, err
	}
	return result, ctx.Err()
}

// Fetch public facts independently of local openings. No request discloses
// which hidden assets the address holds or which ones are being sent.
func (c *IndexClient) basketRegistry(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, host envelope.Context, height uint64) (account.StateView, txcore.View, error) {
	var v account.StateView
	registry, err := c.publicMRegistry(ctx, s, heads)
	if err != nil {
		return v, txcore.View{}, err
	}
	return basketState(s, host, height, registry)
}
func basketState(s indexapi.AccountStatus, host envelope.Context, height uint64, registry []account.Asset) (account.StateView, txcore.View, error) {
	var v account.StateView
	v.Assets = make(map[string]account.Asset)
	v.Balances = make(map[account.Holding]*big.Int)
	v.Coins = make(map[wire.OutPoint]account.BasketCoin)
	for _, a := range registry {
		v.Assets[a.Terms.Ticker] = a
	}
	view, err := s.Rules.BasketRegistry(height, v.Assets)
	if err != nil {
		return v, txcore.View{}, err
	}
	view.Context = host
	return v, view, nil
}

func (result *BasketWallet) add(coin account.BasketCoin, opening txcore.SemiOpening, height uint64) {
	result.addOutput(coin.Previous.ID, coin.MatureAt, opening, height)
}

func (result *BasketWallet) addOutput(id envelope.OutPoint, due uint64, opening txcore.SemiOpening, height uint64) {
	result.Outputs = append(result.Outputs, BasketHolding{Point: id, MatureAt: due, Assets: opening.Assets})
	totals := result.Spendable
	if due > height {
		totals = result.Immature
	}
	for _, a := range opening.Assets {
		if totals[a.Name.Ticker] == nil {
			totals[a.Name.Ticker] = new(big.Int)
		}
		totals[a.Name.Ticker].Add(totals[a.Name.Ticker], a.Amount)
	}
}

func validBasketDue(t account.Transaction, due uint64) bool {
	if t.Operation == envelope.Transfer || t.Operation == envelope.Burn && t.Basket != nil && t.Basket.Move.ValidBurn() {
		return due == t.Height
	}
	d, err := asset.MintDepth(t.Context.Chain)
	return err == nil && t.Operation == envelope.Mint && due >= t.Height && due-t.Height == d
}
