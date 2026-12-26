//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"reflect"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

func checkPaymentGas(s indexapi.AccountStatus, g *indexapi.AccountPage) error {
	if g == nil || g.HostQuery != s.HostQuery || g.Head != s.Head || g.Next != "" || len(g.Balances) != 1 || g.Private != nil || g.Asset != nil ||
		g.CPoint != nil || len(g.Events)+len(g.Registry)+len(g.Baskets) != 0 {
		return ErrBTCAccountPreflight
	}
	b := g.Balances[0]
	if b.Ticker != "gas" || !validAccountAmount(b.Spendable) || !validAccountAmount(b.Immature) {
		return indexapi.ErrChanged
	}
	return nil
}

type BTCFundingCoin struct {
	TxID          string
	Input         BitcoinFeeInput
	ValueSat      int64
	Confirmations uint64
	Coinbase      bool
	SpentBy       string
	HostReady     bool
	reserved      bool // Confirmed XAP output in the same funding page.
}

type BTCFundingPage struct {
	sequence uint64
	Heads    accounteth.Heads
	Total    int
	Coins    []BTCFundingCoin
	Next     *indexapi.BTCFundCursor
}

// BTCFunding lists confirmed P2TR outputs, including immature and pending
// spends. HostReady checks the current Bitcoin signing prerequisites only.
// The caller decides which outputs are free of other assets and may be spent.
func (c *IndexClient) BTCFunding(ctx context.Context, address string, after *indexapi.BTCFundCursor, limit int) (BTCFundingPage, error) {
	return c.fundingFor(ctx, address, after, limit, nil)
}

func (c *IndexClient) fundingFor(ctx context.Context, address string, after *indexapi.BTCFundCursor, limit int, ids []string) (BTCFundingPage, error) {
	var z BTCFundingPage
	net := &chaincfg.RegressionNetParams
	recipient, err := btcAccountRecipient(address, net)
	if err != nil {
		return z, err
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	if s.Genesis != net.GenesisHash.String() {
		return z, indexapi.ErrInstance
	}
	f := &indexapi.BTCFundQuery{Script: hex.EncodeToString(recipient.PkScript), Limit: limit, Candidates: ids}
	q.Funding = f
	f.After = after
	if c.usingBalance() {
		page, e := c.paymentRead(ctx, indexapi.BTCPaymentQuery{Funding: f})
		if e != nil {
			return z, e
		}
		if page.Funding == nil || len(page.Reserved) != len(page.Funding.Coins) {
			return z, indexapi.ErrChanged
		}
		out, e := fundingPage(ctx, s, indexapi.PlanViewPage{Request: q, Heads: page.Heads, Funding: page.Funding}, recipient.PkScript)
		if e != nil {
			return z, e
		}
		if after == nil {
			if e := checkPaymentGas(s, page.Gas); e != nil {
				return z, e
			}
			gas := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: f.Script, Ticker: "gas", Limit: 2}
			c.pages.remember(pageKey(indexapi.AccountBalancePath, gas), page.Gas)
		}
		if c.pages.plain == nil {
			c.pages.plain = make(map[wire.OutPoint]bool)
		}
		for i, u := range out.Coins {
			out.Coins[i].reserved = page.Reserved[i]
			tx, e := indexapi.ReadBTCOriginal(u.TxID, u.Input.PreviousTransaction)
			if e != nil {
				return z, e
			}
			op := wire.OutPoint{Hash: tx.TxHash(), Index: u.Input.OutputIndex}
			c.pages.plain[op] = !page.Reserved[i]
		}
		return out, ctx.Err()
	}
	p, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return z, err
	}
	return fundingPage(ctx, s, p, recipient.PkScript)
}

func fundingPage(ctx context.Context, s indexapi.AccountStatus, p indexapi.PlanViewPage, script []byte) (BTCFundingPage, error) {
	var z BTCFundingPage
	f := p.Request.Funding
	net := &chaincfg.RegressionNetParams
	limit := f.Limit
	start := 0
	var prevID string
	var prevVout uint32
	if a := f.After; a != nil {
		start, prevID, prevVout = a.Offset, a.TxID, a.Vout
	}
	r := p.Funding
	if a := f.After; a != nil && (a.Heads != p.Heads || a.Sequence != r.Sequence || a.Total != r.Total) {
		return z, indexapi.ErrChanged
	}
	if r.Total < start || len(r.Coins) > limit || len(r.Coins) > r.Total-start || len(r.Coins) == 0 && r.Total != 0 {
		return z, indexapi.ErrChanged
	}
	if len(f.Candidates) != 0 && len(f.Candidates) != r.Total {
		return z, indexapi.ErrChanged
	}
	out := BTCFundingPage{Heads: p.Heads, Total: r.Total, sequence: r.Sequence}
	for i, u := range r.Coins {
		if len(f.Candidates) > 0 {
			id, err := envelope.ParseOutPoint(f.Candidates[start+i])
			if err != nil || u.TxID != id.Hash.String() || u.Vout != id.Index {
				return z, indexapi.ErrChanged
			}
		}
		if u.Height == 0 || u.Height > p.Heads.Bitcoin.Height || u.ValueSat <= 0 || u.ValueSat > btcutil.MaxSatoshi ||
			u.TxID < prevID || u.TxID == prevID && u.Vout <= prevVout ||
			u.SpentBy != "" && (!chainindex.ValidHash(u.SpentBy) || u.SpentBy == u.TxID) {
			return z, indexapi.ErrChanged
		}
		tx, err := indexapi.ReadBTCOriginal(u.TxID, u.Original)
		if err != nil || uint64(u.Vout) >= uint64(len(tx.TxOut)) {
			return z, indexapi.ErrChanged
		}
		coin := tx.TxOut[u.Vout]
		if coin.Value != u.ValueSat || !bytes.Equal(coin.PkScript, script) {
			return z, indexapi.ErrChanged
		}
		confirmations := p.Heads.Bitcoin.Height - u.Height + 1
		reward := blockchain.IsCoinBaseTx(tx)
		ready := u.SpentBy == "" && (!reward || confirmations >= uint64(net.CoinbaseMaturity)) && len(u.Original) <= indexapi.MaxFeeTransactionBytes
		out.Coins = append(out.Coins, BTCFundingCoin{TxID: u.TxID, ValueSat: u.ValueSat,
			Input:         BitcoinFeeInput{PreviousTransaction: u.Original, OutputIndex: u.Vout},
			Confirmations: confirmations, Coinbase: reward, SpentBy: u.SpentBy, HostReady: ready})
		prevID, prevVout = u.TxID, u.Vout
	}
	if next := start + len(r.Coins); next < r.Total {
		out.Next = &indexapi.BTCFundCursor{Heads: p.Heads, Instance: s.Instance, Script: f.Script, Sequence: r.Sequence,
			Total: r.Total, Offset: next, TxID: prevID, Vout: prevVout}
	}
	return out, ctx.Err()
}

type BTCAccountStatus struct {
	HasExport     bool
	Heads         accounteth.Heads
	Host          indexapi.BTCHostRecord
	Confirmations uint64
}

// BTCTransaction looks up an already signed transaction. It never resends
// on an unknown result. Core acceptance alone is not account settlement.
func (c *IndexClient) BTCTransaction(ctx context.Context, id string) (BTCAccountStatus, error) {
	var z BTCAccountStatus
	if !chainindex.ValidHash(id) {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	out, _, err := c.btcTransaction(ctx, s, q.ReplayEpoch, id, nil)
	return out, err
}

func (c *IndexClient) btcTransaction(ctx context.Context, s indexapi.AccountStatus, epoch, id string, heads *accounteth.Heads) (BTCAccountStatus, *account.Transaction, error) {
	var z BTCAccountStatus
	q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: epoch, BTCID: id}
	var p indexapi.PlanViewPage
	if heads != nil && c.originals != nil && c.originals.heads == *heads && c.originals.rows[id] != nil && epoch == heads.ReplayEpoch && s.Instance == c.instance {
		p = indexapi.PlanViewPage{Request: q, Heads: *heads, BTC: c.originals.rows[id]}
	} else {
		var err error
		p, err = c.accountPlanView(ctx, s, q, heads)
		if err != nil {
			return z, nil, err
		}
	}
	h := p.BTC
	b, e := h.Block, h.Event
	out := BTCAccountStatus{Heads: p.Heads, Host: *h}
	switch h.State {
	case "pending", "unknown":
		if b != nil || e != nil || h.State == "unknown" && len(h.Original) != 0 {
			return z, nil, indexapi.ErrChanged
		}
	case "mined":
		if b == nil || !chainindex.ValidHash(b.Hash) || b.Height > p.Heads.Bitcoin.Height ||
			b.Height == p.Heads.Bitcoin.Height && b.Hash != s.Head.Hash {
			return z, nil, indexapi.ErrChanged
		}
		out.Confirmations = p.Heads.Bitcoin.Height - b.Height + 1
		if e != nil && (b.Height < s.StartHeight || e.TxID != id || e.Block.Height != int64(b.Height) || e.Block.Hash != b.Hash ||
			e.Position > chainindex.MaxTxIndex || !validAccountAmount(e.Result.Fee) || !validAccountAmount(e.Result.Minimum) ||
			e.Result.FeeFailure != "" && (e.Result.Fee.Sign() != 0 || len(e.Result.Changes) != 0 || e.Result.Private != nil || e.Result.Confidential != nil) ||
			e.Result.FeeFailure == "" && (len(h.Original) == 0 || e.Result.Fee.Cmp(e.Result.Minimum) < 0)) {
			return z, nil, indexapi.ErrChanged
		}
	default:
		return z, nil, indexapi.ErrChanged
	}
	if e != nil && e.Result.FeeFailure == "" {
		original := indexapi.PlanOriginal{Signed: h.Original, Prevouts: h.Prevouts}
		fact, err := original.ResolveBTC(s, *e)
		if err != nil {
			return z, nil, err
		}
		if !e.Result.MatchesBasketBurn(fact) {
			return z, nil, indexapi.ErrChanged
		}
		if e.Result.Accepted() && (fact.Confidential != nil || e.Result.Confidential != nil) {
			if s.Rules.CKey == "" || !e.Result.MatchesC(fact) ||
				!e.Result.ValidCFlow(s.Rules.GasTxID, e.FeePayer) {
				return z, nil, indexapi.ErrChanged
			}
		} else if e.Result.Confidential != nil || len(e.Result.CExtras) != 0 {
			return z, nil, indexapi.ErrChanged
		}
		if fact.RuneBurn && fact.Ticker != "" {
			if err := c.checkRuneEvent(ctx, s, p.Heads, *h, &fact); err != nil {
				return z, nil, err
			}
		} else if fact.RuneBurn && e.Result.Accepted() {
			return z, nil, indexapi.ErrChanged
		}
		if fact.DID != "" && !fact.InvalidNaming {
			oq := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: epoch, Origin: &indexapi.BTCOriginQuery{
				DID: fact.DID, Height: fact.Height, Position: e.Position, Before: id}}
			evidence, err := c.readPlanView(ctx, oq, &p.Heads)
			if err != nil {
				return z, nil, err
			}
			fact.DIDOwner = evidence.Origin.DIDOwner
		}
		if fact.Operation == envelope.Deploy && e.Result.Accepted() && !e.Result.MatchesDeploy(fact, s.Rules) {
			return z, nil, indexapi.ErrChanged
		}
		out.HasExport = fact.HasExport()
		return out, &fact, ctx.Err()
	}
	if len(h.Prevouts) != 0 {
		return z, nil, indexapi.ErrChanged
	}
	if len(h.Original) > 0 {
		tx, err := indexapi.ReadBTCOriginal(id, h.Original)
		if err != nil {
			return z, nil, err
		}
		if b != nil && b.Height >= s.StartHeight {
			_, found, decodeErr := accountbtc.Recognize(tx, s.MaxActionBytes)
			if (found || decodeErr != nil) != (e != nil) {
				return z, nil, indexapi.ErrChanged
			}
		}
	}
	return out, nil, ctx.Err()
}

// Read every public deployment in the same pinned view. Never select a
// registry query from a locally recovered asset or a disclosed opening.
func (c *IndexClient) publicMRegistry(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads) ([]account.Asset, error) {
	// Restore and summarization share one verified deployment list.
	// Never carry it forward into a different ledger view.
	var scan *balanceScan
	if c.usingBalance() && c.pages.scan != nil && c.pages.heads == heads && c.pages.status.HostQuery == s.HostQuery && c.pages.status.Head == s.Head {
		scan = c.pages.scan
		if scan.registry != nil {
			return scan.registry, ctx.Err()
		}
	}
	assets, err := c.accountRegistry(ctx, s)
	if err != nil {
		return nil, err
	}
	for j := range assets {
		if err := c.checkBTCDeployment(ctx, s, heads, &assets[j]); err != nil {
			return nil, err
		}
	}
	if scan != nil {
		scan.registry = assets
	}
	return assets, ctx.Err()
}

// Link a current row to its accepted BTC original under the exact same
// replay. Issued belongs to later mint events, not to immutable terms.
func (c *IndexClient) checkBTCDeployment(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, a *account.Asset) error {
	if a == nil || !chainindex.ValidHash(a.TxID) || a.Height > heads.Bitcoin.Height {
		return indexapi.ErrChanged
	}
	if _, ok := a.Origin(); ok {
		return c.checkEtching(ctx, s, heads, a)
	}
	if a.Height < s.StartHeight {
		return indexapi.ErrChanged
	}
	status, _, err := c.btcTransaction(ctx, s, heads.ReplayEpoch, a.TxID, &heads)
	if err != nil {
		return err
	}
	e := status.Host.Event
	if e == nil || e.Operation != envelope.Deploy || !e.Result.Accepted() || e.Result.Registration == nil {
		return indexapi.ErrChanged
	}
	d := e.Result.Registration
	if d.TxID != a.TxID || d.Height != a.Height || d.Issuer != a.Issuer || !reflect.DeepEqual(d.Terms, a.Terms) {
		return indexapi.ErrChanged
	}
	return ctx.Err()
}
