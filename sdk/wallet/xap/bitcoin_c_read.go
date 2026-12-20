//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"encoding/hex"
	"math/big"
	"reflect"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// The C denomination is public. Only look up the selected deployment
// and fee asset. Both use the same instance, replay epoch and tip.
func (c *IndexClient) btcCSession(ctx context.Context, w *HostWallet, v txcore.CVerifier, ticker string, more ...BTCCPayment) (btcBasketSession, error) {
	var s btcBasketSession
	if w == nil || nilWallet(w.backend) {
		return s, indexapi.ErrRequest
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return s, err
	}
	return c.btcCAt(ctx, script, v, ticker, more...)
}

func (c *IndexClient) btcCAt(ctx context.Context, script []byte, v txcore.CVerifier, ticker string, more ...BTCCPayment) (btcBasketSession, error) {
	var s btcBasketSession
	status, read, err := c.planRead(ctx)
	if err != nil {
		return s, err
	}
	rules := status.Rules
	if rules.CKey == "" || rules.UseC(v) != nil || status.Genesis != chaincfg.RegressionNetParams.GenesisHash.String() ||
		checkBTCAccountNetwork(&chaincfg.RegressionNetParams, rules.Bitcoin) != nil {
		return s, indexapi.ErrInstance
	}
	read.Limit = 1
	page, err := c.accountPlanView(ctx, status, read, nil)
	if err != nil {
		return s, err
	}
	domain, err := indexapi.ParseID(status.Instance)
	if err != nil {
		return s, err
	}
	s = btcBasketSession{status: status, read: read, heads: page.Heads, script: script, owner: hex.EncodeToString(script)}
	s.view.Context, s.view.Height = rules.Bitcoin, uint64(status.Head.Height)+1
	s.state.CDomain = domain
	s.state.Assets = make(map[string]account.Asset)
	s.state.Balances = make(map[account.Holding]*big.Int)
	s.state.Commitments = make(map[account.Holding][32]byte)
	names := []string{ticker, "gas"}
	for _, x := range more {
		names = append(names, x.Ticker)
	}
	for _, name := range names {
		if _, ok := s.state.Assets[name]; ok {
			continue
		}
		p, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{HostQuery: status.HostQuery, Head: status.Head, Ticker: name})
		if err != nil {
			return s, err
		}
		if p.Asset == nil || (name == "gas") != (p.Asset.TxID == rules.GasTxID) {
			return s, indexapi.ErrChanged
		}
		if err = c.checkBTCDeployment(ctx, status, s.heads, p.Asset); err != nil {
			return s, err
		}
		s.state.Assets[name] = *p.Asset
	}
	return s, nil
}

// RestoreBTCC returns mature and pending local amounts in smallest units. Neither
// private opening nor viewing or sender capabilities leave the wallet.
func (c *IndexClient) RestoreBTCC(ctx context.Context, w *HostWallet, v txcore.CVerifier, ticker string, limit int) (*CAccountBalance, error) {
	if limit < 1 || limit > indexapi.MaxItems {
		return nil, indexapi.ErrRequest
	}
	s, err := c.btcCSession(ctx, w, v, ticker)
	if err != nil {
		return nil, err
	}
	keys, err := btcMKeys(w, s.view.Context)
	if err != nil {
		return nil, err
	}
	defer keys.Clear()
	return c.readBTCBalanceC(ctx, s, v, keys, ticker, limit)
}

// ViewBTCC replays C movements for an address without a signing wallet.
// Hidden debits require local sender recovery as well as the incoming view.
func (c *IndexClient) ViewBTCC(ctx context.Context, address string, keys *PersonalKeys, v txcore.CVerifier, ticker string, limit int) (*CAccountBalance, error) {
	view, err := cViewer(keys, limit)
	if err != nil {
		return nil, err
	}
	defer view.Clear()
	to, err := btcAccountRecipient(address, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	s, err := c.btcCAt(ctx, to.PkScript, v, ticker)
	if err != nil {
		return nil, err
	}
	if view.Universe != s.view.Context.Universe {
		return nil, indexapi.ErrInstance
	}
	return c.readBTCBalanceC(ctx, s, v, view, ticker, limit)
}

func (c *IndexClient) readBTCBalanceC(ctx context.Context, s btcBasketSession, v txcore.CVerifier, keys *PersonalKeys, ticker string, limit int) (*CAccountBalance, error) {
	opening, err := c.btcCOpening(ctx, s, v, keys, ticker, limit)
	if err != nil {
		return nil, err
	}
	return opening.balance(), nil
}

func (c *IndexClient) btcCOpening(ctx context.Context, s btcBasketSession, v txcore.CVerifier, k *PersonalKeys, ticker string, limit int) (cReplay, error) {
	var zero cReplay
	q := indexapi.AccountQuery{HostQuery: s.status.HostQuery, Head: s.status.Head, Owner: s.owner, Ticker: ticker, Limit: limit}
	replay := newCReplay()
	a := s.state.Assets[ticker]
	view := nativeTView{status: s.status, heads: s.heads}
	if err := c.loadCCredits(ctx, &replay, view, s.view.Context.Chain, s.owner, a, v, k, limit); err != nil {
		return zero, err
	}
	var last indexapi.AccountEvent
	for {
		page, err := c.AccountRead(ctx, indexapi.AccountHistoryPath, q)
		if err != nil {
			return zero, err
		}
		if len(page.Events) == 0 && (page.Next != "" || q.After != "") {
			return zero, indexapi.ErrChanged
		}
		for _, e := range page.Events {
			if e.Block.Height < last.Block.Height || e.Block.Height == last.Block.Height && (e.Block != last.Block || e.Position <= last.Position) {
				return zero, indexapi.ErrChanged
			}
			last = e
			effect := e.Result.Confidential
			credit := e.Result.HasBasketC(s.owner, a.TxID)
			if !credit && (effect == nil || !e.Result.HasCAsset(a.TxID)) {
				continue
			}
			status, t, err := c.btcTransaction(ctx, s.status, s.read.ReplayEpoch, e.TxID, &s.heads)
			if err != nil {
				return zero, err
			}
			if !reflect.DeepEqual(status.Host.Event, &e) {
				return zero, indexapi.ErrChanged
			}
			if credit {
				if err = replay.applyBasket(t, e.Result, s.status.Rules, a, s.owner, s.state.CDomain, k); err != nil {
					return zero, err
				}
				continue
			}
			priors, err := c.btcCPriors(ctx, s.status, e.Result, s.owner)
			if err != nil {
				return zero, err
			}
			if err = replay.apply(t, e.Result, s.status.Rules, a, s.owner, s.state.CDomain, nil, v, k, priors); err != nil {
				return zero, err
			}
		}
		if page.Next == "" {
			break
		}
		q.After = page.Next
	}
	if err := replay.advance(s.view.Height-1, true); err != nil {
		return zero, err
	}
	want, err := c.btcCPoint(ctx, s, s.owner, ticker)
	if err != nil {
		return zero, err
	}
	if replay.point != want {
		return zero, indexapi.ErrChanged
	}
	if _, err = c.readPlanView(ctx, s.read, &s.heads); err != nil {
		return zero, err
	}
	return replay, nil
}
