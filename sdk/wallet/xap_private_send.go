//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"math/big"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type DevPrivatePay struct {
	Merge                                       bool
	Chain, Destination                          uint32
	Target, DeployID                            string
	SatFee                                      int64
	Instance, Genesis, Mode, Ticker, Amount, To string
}

type privateTarget struct {
	script  []byte
	address [20]byte
	btcM    *xap.BTCBasketDestination
	native  *xap.NativeMInvoice
	tap     *xap.BTCMInvoice
	eth     *xap.ETHMInvoice
	full    *xap.PersonalRecipient
	to      string
}

func (q DevPrivatePay) recipient(btc envelope.Context) (privateTarget, error) {
	var z privateTarget
	if q.Target == "T" {
		if q.Destination == accounteth.Chain {
			addr, e := ethRecipient(q.To)
			if e != nil {
				return z, e
			}
			return privateTarget{address: addr, to: addr.Hex()}, nil
		}
		script, e := planPayScript(q.To)
		if e != nil {
			return z, e
		}
		return privateTarget{script: script, to: q.To}, nil
	}
	var code devRecipient
	if len(q.To) > 2048 || json.Unmarshal([]byte(q.To), &code) != nil || code.Instance != q.Instance || code.Chain != q.Destination || code.Mode != q.Target {
		return z, indexapi.ErrRequest
	}
	raw, err := json.Marshal(code)
	if err != nil || string(raw) != q.To {
		return z, indexapi.ErrRequest
	}
	view, err := indexapi.ParseID(code.View)
	if err != nil {
		return z, err
	}
	physical := q.cross() && q.Destination == btcDev && q.Target == "M"
	if physical != (code.Point != "") {
		return z, indexapi.ErrRequest
	}
	if q.Target == "F" {
		owner, err := indexapi.ParseID(code.Owner)
		if err != nil || code.Address != "" || code.Signature != "" {
			return z, indexapi.ErrRequest
		}
		return privateTarget{full: &xap.PersonalRecipient{Universe: btc.Universe, Owner: owner, ViewPublicKey: view}, to: q.To}, nil
	}
	if q.Destination != accounteth.Chain {
		btc.Chain = q.Destination
		lock, e := planPayScript(code.Address)
		sig, e2 := hex.DecodeString(code.Signature)
		if e != nil || e2 != nil || code.Owner != "" || accountbtc.CheckInvoice(btc, lock, view, sig) != nil {
			return z, indexapi.ErrRequest
		}
		out := privateTarget{to: code.Address}
		inv := xap.BTCMInvoice{Address: code.Address, View: view, Signature: sig}
		if q.Destination == account.PlanNativeChain {
			native := xap.NativeMInvoice(inv)
			out.native = &native
		} else if physical {
			point, e := envelope.ParseOutPoint(code.Point)
			if e != nil || point.String() != code.Point {
				return z, indexapi.ErrRequest
			}
			out.btcM = &xap.BTCBasketDestination{Point: point, Invoice: inv}
			out.to += " · " + code.Point
		} else {
			out.tap = &inv
		}
		return out, nil
	}
	addr, err := ethRecipient(code.Address)
	if err != nil || code.Owner != "" {
		return z, indexapi.ErrRequest
	}
	sig, err := hex.DecodeString(code.Signature)
	if err != nil {
		return z, err
	}
	domain, err := accounteth.HistoryDomain(q.Instance, q.Genesis)
	x := envelope.Context{Universe: btc.Universe, Chain: accounteth.Chain}
	if err != nil || accounteth.CheckInvoice(x, domain, addr, view, sig) != nil {
		return z, indexapi.ErrRequest
	}
	return privateTarget{eth: &xap.ETHMInvoice{Address: addr, View: view, Signature: sig}, to: addr.Hex()}, nil
}

func (q DevPrivatePay) basket(ctx context.Context, c *xap.IndexClient, w *xap.HostWallet) (xap.BasketWallet, error) {
	var wallet xap.BasketWallet

	var err error
	if q.Chain == account.PlanNativeChain {
		switch q.Mode {
		case "C":
			wallet, err = c.RestoreNativeCBaskets(ctx, w)
		case "M":
			wallet, err = c.RestoreNativeBaskets(ctx, w, indexapi.MaxItems)
		case "F":
			wallet, err = c.RestoreNativeF(ctx, w, indexapi.MaxItems)
		}
	} else if q.Mode == "F" {
		wallet, err = c.RestoreAccountF(ctx, w, q.Chain, indexapi.MaxItems)
	} else if q.Chain == uint32(envelope.Regtest) {
		wallet, err = c.RestoreBTCBaskets(ctx, w, indexapi.MaxItems)
	} else {
		wallet, err = c.RestoreETHBaskets(ctx, w, indexapi.MaxItems)
	}
	return wallet, err
}

func (q DevPrivatePay) privateItem(holdings []xap.PlanHolding) (txcore.TieredPublicAsset, error) {
	var item txcore.TieredPublicAsset
	for _, a := range holdings {
		if a.Ticker != q.Ticker {
			continue
		}
		if q.Merge {
			item = txcore.TieredPublicAsset{Ticker: q.Ticker, Precision: a.Precision, Amount: new(big.Int)}
			break
		}
		n, e := parseUnits(q.Amount, int(a.Precision))
		if e != nil || n.Sign() <= 0 || n.BitLen() > 128 || a.Spendable.Cmp(n) < 0 {
			return item, indexapi.ErrRequest
		}
		item = txcore.TieredPublicAsset{Ticker: q.Ticker, Amount: n, Precision: a.Precision}
		break
	}
	if item.Amount == nil {
		return item, indexapi.ErrNotReady
	}
	return item, nil
}

// First request identifies the one local bundle. The second repeats the
// selection against live holdings before loading and verifying that bundle.
func (p *Manager) PreviewDevPrivate(ctx context.Context, q DevPrivatePay, files fs.FS, pin [32]byte, selected string) (DevPaymentView, *DevApproval, string, error) {
	var z DevPaymentView
	tier, ok := devTier(q.Mode)
	_, targetOK := devTier(q.Target)
	if !ok || !targetOK || !devChain(q.Chain) || !devChain(q.Destination) || q.Mode == "T" && q.Target == "T" ||
		q.Chain == btcDev && q.SatFee <= 0 || q.Chain != btcDev && q.SatFee != 0 {
		return z, nil, "", indexapi.ErrRequest
	}
	if q.Mode != q.Target && q.Mode != "T" && q.Target != "T" {
		return z, nil, "", indexapi.ErrUnsupported
	}
	scan := snapshotNone
	if !q.cross() && !q.Merge && q.Mode == q.Target {
		scan = snapshotLocal
		if selected != "" && q.Chain != btcDev {
			scan = snapshotLive
		}
	}
	s, c, k, w, err := p.privateSession(ctx, q.Instance, files, pin, scan)
	if err != nil {
		return z, nil, "", err
	}
	st, err := c.AccountStatus(ctx)
	if err != nil {
		return z, nil, "", err
	}
	if !st.Ready || !devPrivateChain(st, q.Chain) || !devPrivateChain(st, q.Destination) || st.Rules.ETHGenesis != q.Genesis || q.Genesis == "" {
		return z, nil, "", indexapi.ErrInstance
	}
	if q.Merge {
		if q.cross() || q.Mode != q.Target || q.Mode == "T" || q.Mode == "C" && q.Chain != account.PlanNativeChain || q.To != "" || q.Amount != "" {
			return z, nil, "", indexapi.ErrRequest
		}
		q.To, err = p.DevRecipient(ctx, q.Instance, files, pin, q.Chain, tier, false)
		if err != nil {
			return z, nil, "", err
		}
	}
	target, err := q.recipient(st.Rules.Bitcoin)
	if err != nil {
		return z, nil, "", err
	}
	var h XAPTAccount
	if heads, ok := c.PaymentHeads(); ok {
		if indexapi.Hex(st.Rules.Bitcoin.Universe) != s.scope.Universe {
			return z, nil, "", indexapi.ErrInstance
		}
		h = XAPTAccount{Chain: q.Chain, Ready: true, Address: w.Address(), Heads: heads}
		if q.Chain == accounteth.Chain {
			h.Address, err = w.EthereumAddress()
		}
	} else {
		h, err = p.readTHoldings(ctx, q.Chain, s, c)
	}
	if err != nil {
		return z, nil, "", err
	}
	if !h.Ready || h.Heads.Genesis != q.Genesis ||
		(q.Chain == account.PlanNativeChain || q.Destination == account.PlanNativeChain) && h.Heads.Native.Height+1 < st.Rules.NativeStart {
		return z, nil, "", indexapi.ErrNotReady
	}
	var item txcore.TieredPublicAsset
	if q.Mode == "T" {
		item, err = devPublicItem(h, XAPTRequest{Source: q.Chain, Destination: q.Destination, Genesis: q.Genesis, Ticker: q.Ticker, DeployID: q.DeployID, Amount: q.Amount})
		if err != nil {
			return z, nil, "", err
		}
	} else {
		name := ""
		if q.Mode == "C" && q.Chain != account.PlanNativeChain {
			name = q.Ticker
		}
		holdings, err := c.RecoverPlan(ctx, w, k, q.Chain, tier, name)
		if err != nil {
			return z, nil, "", err
		}
		item, err = q.privateItem(holdings)
		if err != nil {
			return z, nil, "", err
		}
	}
	funds, err := p.selectDevInputs(ctx, c, k, w, h, q, item)
	if err != nil {
		return z, nil, "", err
	}
	if q.Merge {
		item.Amount = funds.sum
		q.Amount, err = xapDecimal(item.Amount.String(), item.Precision)
		if err != nil {
			return z, nil, "", err
		}
	}
	gas, err := q.paymentFee(h.Heads, st.Rules.GasPrecision, funds)
	if err != nil {
		return z, nil, "", err
	}
	relation := funds.relation
	var fees nativeWalletFee
	if q.Chain == account.PlanNativeChain && !q.cross() {
		fees, err = p.nativePrivateFee(ctx, c, k, h, q, funds, st.Rules, gas)
		if err != nil {
			return z, nil, "", err
		}
		relation = fees.relation
	}
	if err = p.checkXAPScope(s); err != nil {
		return z, nil, "", err
	}
	if relation == "" {
		return z, nil, "", indexapi.ErrUnsupported
	}
	if selected == "" {
		return z, nil, relation, nil
	}
	if selected != relation {
		return z, nil, "", indexapi.ErrChanged
	}
	c, k, err = c.WithPlanKeys(ctx, files, pin, true, relation)
	if err != nil {
		return z, nil, "", err
	}
	if q.Chain == uint32(envelope.Regtest) {
		return p.privateBTC(ctx, s, c, k, q, h, item, funds, target, gas, st.Rules.GasPrecision)
	} else if q.Chain == account.PlanNativeChain {
		return p.privateNative(ctx, s, c, k, q, h, item, funds, target, fees, st.Rules.GasPrecision)
	}
	draft, err := q.prepareETH(ctx, c, k, w, item, funds, target, gas)
	if err != nil {
		return z, nil, "", err
	}
	keep := false
	defer func() {
		if !keep {
			draft.Cancel()
		}
	}()
	quote := draft.Quote()
	if quote.Heads != h.Heads {
		return z, nil, "", indexapi.ErrChanged
	}
	budget, err := devETHBudget(quote)
	if err != nil {
		return z, nil, "", err
	}
	view := funds.preview(h, q, target)
	view.MaxFee, err = xapDecimal(budget.MaxFeeWei.String(), 18)
	if err != nil {
		return z, nil, "", err
	}
	view.GasFee, err = xapDecimal(gas.String(), st.Rules.GasPrecision)
	if err != nil {
		return z, nil, "", err
	}
	if err = p.checkXAPScope(s); err != nil {
		return z, nil, "", err
	}
	a := &DevApproval{scope: s, from: h.Address, expires: time.Now().Add(2 * time.Minute), discard: func() { draft.Cancel() }}
	a.submit = func(ctx context.Context, m *Manager) (DevPaymentView, error) {
		wallet, err := m.xapWallet(s)
		if err != nil {
			return z, err
		}
		host, err := xap.NewHostWallet(wallet, s.scope.Account)
		if err != nil {
			return z, err
		}
		net := xap.EthereumNetwork{ChainID: big.NewInt(1337), Genesis: q.Genesis}
		signed, err := host.SignETHBasket(ctx, c, net, draft, budget)
		if err != nil {
			return z, err
		}
		if err = m.checkXAPScope(s); err != nil {
			return z, err
		}
		ack, err := c.BroadcastETHAccount(ctx, net, signed)
		return devSubmitted(h.Address, signed.HostTxID(), ack, err)
	}
	keep = true
	return view, a, "", nil
}

func (q DevPrivatePay) height(heads accounteth.Heads) uint64 {
	if q.Chain == accounteth.Chain {
		return heads.Ethereum.Height
	}
	if q.Chain == account.PlanNativeChain {
		return heads.Native.Height
	}
	return heads.Bitcoin.Height
}
