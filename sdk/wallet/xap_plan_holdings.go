//go:build xap_plan_chain && xap_account_regtest

package wallet

import (
	"context"
	"math/big"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// XAPTHolding reports public ledger amounts, before local reservations.
// A missing Incoming means this query does not count in-flight transfers.
type XAPTHolding struct {
	Ticker    string `json:"ticker"`
	DeployID  string `json:"deploy_id"`
	Precision uint8  `json:"precision"`
	Spendable string `json:"spendable"`
	Immature  string `json:"immature"`
	Incoming  string `json:"incoming,omitempty"`
}

type XAPTAccount struct {
	Chain   uint32           `json:"chain"`
	Address string           `json:"address"`
	Ready   bool             `json:"ready"`
	Reason  string           `json:"reason,omitempty"`
	Assets  []XAPTHolding    `json:"assets"`
	Heads   accounteth.Heads `json:"-"`
}

// XAPTHoldings reads only the selected chain. Do not require a host fee coin,
// an ETH signing key on Bitcoin, or a prior scan of encrypted baskets.
func (p *Manager) XAPTHoldings(ctx context.Context, chain uint32, instance string) (XAPTAccount, error) {
	var zero XAPTAccount
	const native = uint32(envelope.SatoshiNet)<<8 | uint32(envelope.Regtest)
	if ctx == nil || chain != uint32(envelope.Regtest) && chain != accounteth.Chain && chain != native {
		return zero, indexapi.ErrRequest
	}
	session, err := p.planSession(instance)
	if err != nil {
		return zero, err
	}
	return p.balanceView(ctx, chain, session, session.client)
}

func (p *Manager) balanceView(ctx context.Context, chain uint32, session *xapSession, c *xapsdk.IndexClient) (XAPTAccount, error) {
	scan := c.CaptureBalance()
	h, err := p.loadTHoldings(ctx, chain, session, scan, true)
	if err == nil && h.Ready {
		if err = scan.KeepBalance(ctx); err != nil {
			return XAPTAccount{}, err
		}
		if err = p.checkXAPScope(session); err != nil {
			return XAPTAccount{}, err
		}
	}
	return h, err
}

// A signing check reads settled balances only. Pending arrivals never fund a debit.
func (p *Manager) readTHoldings(ctx context.Context, chain uint32, session *xapSession, c *xapsdk.IndexClient) (XAPTAccount, error) {
	return p.loadTHoldings(ctx, chain, session, c, false)
}

func (p *Manager) loadTHoldings(ctx context.Context, chain uint32, session *xapSession, c *xapsdk.IndexClient, incoming bool) (XAPTAccount, error) {
	var zero XAPTAccount
	w, err := p.xapWallet(session)
	if err != nil {
		return zero, err
	}
	host, err := xapsdk.NewHostWallet(w, session.scope.Account)
	if err != nil {
		return zero, err
	}
	out := XAPTAccount{Chain: chain, Address: host.Address()}
	if chain == accounteth.Chain {
		out.Address, err = host.EthereumAddress()
		if err != nil {
			return zero, err
		}
	}
	status, err := c.AccountStatus(ctx)
	if err != nil {
		return zero, err
	}
	if indexapi.Hex(status.Rules.Bitcoin.Universe) != session.scope.Universe {
		return zero, indexapi.ErrInstance
	}
	if !status.Ready {
		out.Reason = status.Reason
	} else {
		out.Assets = make([]XAPTHolding, 0)
		switch chain {
		case accounteth.Chain:
			err = out.readETH(ctx, c)
		case uint32(envelope.SatoshiNet)<<8 | uint32(envelope.Regtest):
			err = out.readNative(ctx, c)
		default:
			err = out.readBTC(ctx, c)
			if err == nil && incoming {
				err = out.readBTCIncoming(ctx, c)
			}
		}
		if err != nil {
			return zero, err
		}
		sort.Slice(out.Assets, func(i, j int) bool {
			a, b := out.Assets[i], out.Assets[j]
			if a.Ticker == b.Ticker {
				return a.DeployID < b.DeployID
			}
			return a.Ticker < b.Ticker
		})
		out.Ready = true
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return zero, err
	}
	return out, nil
}

func (a *XAPTAccount) add(b indexapi.AccountBalance, precision uint8, incoming *big.Int) error {
	row := XAPTHolding{Ticker: b.Ticker, DeployID: b.DeployID, Precision: precision}
	for _, item := range []struct {
		amount *big.Int
		dst    *string
	}{{b.Spendable, &row.Spendable}, {b.Immature, &row.Immature}, {incoming, &row.Incoming}} {
		if item.amount == nil {
			continue
		}
		n, err := xapDecimal(item.amount.String(), precision)
		if err != nil {
			return err
		}
		*item.dst = n
	}
	a.Assets = append(a.Assets, row)
	return nil
}

func (a *XAPTAccount) readBTC(ctx context.Context, c *xapsdk.IndexClient) error {
	var after *xapsdk.BTCTHoldingsCursor
	for {
		page, err := c.BTCTHoldings(ctx, a.Address, after, indexapi.MaxItems)
		if err != nil {
			return err
		}
		a.Heads = page.Heads
		for _, b := range page.Rows {
			if err := a.add(b.AccountBalance, b.Precision, nil); err != nil {
				return err
			}
		}
		after = page.Next
		if after == nil {
			break
		}
	}
	return nil
}

// Discover pending tickers by destination, even before the first BTC
// balance exists. Only count registered items in the same three-chain view.
func (a *XAPTAccount) readBTCIncoming(ctx context.Context, c *xapsdk.IndexClient) error {
	pending := make(map[string]map[string]bool)
	track := func(ticker, id string) error {
		if pending[ticker] == nil {
			pending[ticker] = make(map[string]bool)
		}
		if pending[ticker][id] {
			return indexapi.ErrChanged
		}
		pending[ticker][id] = true
		return nil
	}
	var eth *xapsdk.ETHDepositCursor
	for {
		page, err := c.BTCFromETH(ctx, a.Address, eth, indexapi.MaxItems)
		if err != nil {
			return err
		}
		if page.Heads != a.Heads {
			return indexapi.ErrChanged
		}
		for _, row := range page.Rows {
			r := row.Registration
			if r == nil || r.BTCAt <= a.Heads.Bitcoin.Height {
				continue
			}
			assets := row.Body.Outputs[row.Index].PublicAssets
			if len(assets) != 1 {
				return indexapi.ErrChanged
			}
			if err := track(assets[0].Ticker, r.TxID); err != nil {
				return err
			}
		}
		eth = page.Next
		if eth == nil {
			break
		}
	}
	var native *xapsdk.BTCExitCursor
	for {
		page, err := c.BTCFromNative(ctx, a.Address, native, indexapi.MaxItems)
		if err != nil {
			return err
		}
		if page.Heads != a.Heads {
			return indexapi.ErrChanged
		}
		for _, row := range page.Rows {
			if row.BTCAt <= a.Heads.Bitcoin.Height {
				continue
			}
			assets := row.Outputs[0].Output.Assets
			if len(assets) != 1 {
				return indexapi.ErrChanged
			}
			if err := track(assets[0].Name.Ticker, row.TxID); err != nil {
				return err
			}
		}
		native = page.Next
		if native == nil {
			break
		}
	}
	for ticker, ids := range pending {
		var cur *xapsdk.BTCTCursor
		total := new(big.Int)
		for {
			page, err := c.BTCTHistory(ctx, a.Address, ticker, cur, indexapi.MaxItems)
			if err != nil {
				return err
			}
			if page.Heads != a.Heads {
				return indexapi.ErrChanged
			}
			cur = page.Next
			if cur != nil {
				continue
			}
			for _, d := range page.Incoming {
				if !ids[d.TxID] || d.Amount == nil || d.Amount.Sign() <= 0 {
					return indexapi.ErrChanged
				}
				delete(ids, d.TxID)
				total.Add(total, d.Amount)
			}
			if len(ids) != 0 || page.Balance == nil {
				return indexapi.ErrChanged
			}
			i := 0
			for i < len(a.Assets) && a.Assets[i].Ticker != ticker {
				i++
			}
			if i == len(a.Assets) {
				supply, heads, err := c.AccountSupply(ctx, ticker)
				if err != nil {
					return err
				}
				if heads != a.Heads || supply.Asset.TxID != page.DeployID || page.Balance.Spendable.Sign() != 0 || page.Balance.Immature.Sign() != 0 {
					return indexapi.ErrChanged
				}
				if err := a.add(*page.Balance, supply.Asset.Terms.Precision, total); err != nil {
					return err
				}
			} else {
				if a.Assets[i].DeployID != page.DeployID {
					return indexapi.ErrChanged
				}
				a.Assets[i].Incoming, err = xapDecimal(total.String(), a.Assets[i].Precision)
				if err != nil {
					return err
				}
			}
			break
		}
	}
	return ctx.Err()
}

func (a *XAPTAccount) readETH(ctx context.Context, c *xapsdk.IndexClient) error {
	var after *xapsdk.ETHTHoldingsCursor
	for {
		page, err := c.ETHTHoldings(ctx, common.HexToAddress(a.Address), after, indexapi.MaxItems)
		if err != nil {
			return err
		}
		a.Heads = page.Heads
		for _, b := range page.Rows {
			if err := a.add(b.AccountBalance, b.Precision, b.Incoming); err != nil {
				return err
			}
		}
		after = page.Next
		if after == nil {
			return nil
		}
	}
}

func (a *XAPTAccount) readNative(ctx context.Context, c *xapsdk.IndexClient) error {
	var after *xapsdk.NativeTCursor
	rows := make(map[string]xapsdk.BTCTHolding)
	for {
		page, err := c.NativeTOutputs(ctx, a.Address, after, indexapi.MaxItems)
		if err != nil {
			return err
		}
		a.Heads = page.Heads
		for _, coin := range page.Coins {
			for _, asset := range coin.Previous.Output.Assets {
				reg, ok := coin.Previous.Assets[asset.Name]
				id := reg.Deployment.HostTxID
				if !ok || id == "" || asset.Amount.Value == nil || asset.Amount.Value.Sign() <= 0 || int(reg.Precision) != asset.Amount.Precision {
					return indexapi.ErrChanged
				}
				row, exists := rows[id]
				if !exists {
					row.Precision = reg.Precision
					row.AccountBalance = indexapi.AccountBalance{Ticker: asset.Name.Ticker, DeployID: id, Spendable: new(big.Int), Immature: new(big.Int)}
					rows[id] = row
				} else if row.Precision != reg.Precision || row.Ticker != asset.Name.Ticker {
					return indexapi.ErrChanged
				}
				sum := row.Immature
				if coin.Spendable {
					sum = row.Spendable
				}
				sum.Add(sum, asset.Amount.Value)
			}
		}
		after = page.Next
		if after == nil {
			break
		}
	}
	for _, row := range rows {
		if err := a.add(row.AccountBalance, row.Precision, nil); err != nil {
			return err
		}
	}
	return nil
}
