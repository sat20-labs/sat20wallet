//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"math/big"
	"net"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// L1 only classifies plain sats. The XAP indexer independently supplies
// the original transactions, availability, maturity and XAP execution.
func (p *Manager) devPlain(from string) (map[string]int64, error) {
	lock, err := planPayScript(from)
	if err != nil {
		return nil, err
	}
	p.mutex.RLock()
	mgr := p.l1IndexerClient
	locker := p.utxoLockerL1
	p.mutex.RUnlock()
	if mgr == nil {
		return nil, indexapi.ErrNotReady
	}
	source := mgr.bitcoinMonitorSource()
	client, ok := source.(completeL1PlainOutputs)
	if !ok {
		return nil, indexapi.ErrNotReady
	}
	host, _, err := net.SplitHostPort(source.Host())
	local := err == nil && (host == "localhost" || net.ParseIP(host).IsLoopback())
	if !local {
		// Match the wallet's configured Testnet4 plain-sat service. Only a
		// second, independent BTC preflight can authorize these prevouts.
		l1, ok := source.(*IndexerClient)
		if envelope.PlanNetwork != envelope.Testnet || !ok || l1.RESTClient == nil ||
			l1.Scheme != "https" || l1.Proxy != "btc/testnet" || l1.Host() == "" || !planWalletNet(_chain) {
			return nil, indexapi.ErrInstance
		}
	}
	if locker == nil || locker.Reload(from) != nil {
		return nil, indexapi.ErrNotReady
	}
	rows, err := client.GetCompleteL1PlainOutputs(from)
	if err != nil {
		return nil, err
	}
	rows, err = p.plainOutputs(from, rows)
	if err != nil {
		return nil, err
	}
	free := make(map[string]int64)
	for _, o := range rows {
		if o == nil || !bytes.Equal(o.PkScript, lock) || o.Value <= 0 || free[o.OutPoint] != 0 {
			return nil, indexapi.ErrChanged
		}
		if !locker.IsLocked(o.OutPoint) {
			free[o.OutPoint] = o.Value
		}
	}
	return free, nil
}

func devPublicItem(h XAPTAccount, q XAPTRequest) (txcore.TieredPublicAsset, error) {
	var z txcore.TieredPublicAsset
	if !h.Ready || h.Chain != q.Source || q.Destination == accounteth.Chain && h.Heads.Genesis != q.Genesis {
		return z, indexapi.ErrNotReady
	}
	for _, r := range h.Assets {
		if r.Ticker == q.Ticker && r.DeployID == q.DeployID {
			n, e := parseUnits(q.Amount, int(r.Precision))
			if e != nil || n.Sign() <= 0 || n.BitLen() > 128 {
				return z, indexapi.ErrRequest
			}
			have, e := parseUnits(r.Spendable, int(r.Precision))
			if e != nil || have.Cmp(n) < 0 {
				return z, indexapi.ErrNotReady
			}
			return txcore.TieredPublicAsset{Ticker: r.Ticker, Precision: r.Precision, Amount: n}, nil
		}
	}
	return z, indexapi.ErrChanged
}
func (p *Manager) devHost(s *xapSession, from string) (*xap.HostWallet, error) {
	w, err := p.xapWallet(s)
	if err != nil {
		return nil, err
	}
	h, err := xap.NewHostWallet(w, s.scope.Account)
	if err != nil {
		return nil, err
	}
	if h.Address() != from {
		return nil, ErrXAPScopeChanged
	}
	return h, nil
}

func (p *Manager) PreviewDevBTC(ctx context.Context, q XAPTRequest) (DevPaymentView, *DevApproval, error) {
	var z DevPaymentView
	if q.Source != envelope.PlanBTC {
		return z, nil, indexapi.ErrRequest
	}
	s, err := p.planSession(q.Instance)
	if err != nil {
		return z, nil, err
	}
	c := s.client
	if q.Source == q.Destination {
		c = c.ForTPayment()
	}
	h, err := p.readTHoldings(ctx, q.Source, s, c)
	if err != nil {
		return z, nil, err
	}
	item, err := devPublicItem(h, q)
	if err != nil {
		return z, nil, err
	}
	var script []byte
	if q.Destination == accounteth.Chain {
		target, e := ethRecipient(q.To)
		if e != nil {
			return z, nil, e
		}
		script, err = txcore.EncodeEthereumEOACondition(accounteth.Chain, target)
	} else {
		script, err = planPayScript(q.To)
	}
	if err != nil {
		return z, nil, err
	}
	w, err := p.devHost(s, h.Address)
	if err != nil {
		return z, nil, err
	}
	plain, err := p.devPlain(h.Address)
	if err != nil {
		return z, nil, err
	}
	d, err := c.PlanBTCT(ctx, w, h.Heads, plain, item, q.Destination, q.To, script)
	if err != nil {
		return z, nil, err
	}
	var gas *XAPTHolding
	for i := range h.Assets {
		if h.Assets[i].Ticker == "gas" {
			gas = &h.Assets[i]
			break
		}
	}
	if gas == nil {
		return z, nil, indexapi.ErrNotReady
	}
	available, err := parseUnits(gas.Spendable, int(gas.Precision))
	need := d.GasFee()
	if item.Ticker == "gas" {
		need.Add(need, item.Amount)
	}
	if err != nil || available.Cmp(need) < 0 {
		return z, nil, errors.New("insufficient T GAS")
	}
	fee, err := xapDecimal(d.GasFee().String(), gas.Precision)
	if err != nil {
		return z, nil, err
	}
	if err = p.checkXAPScope(s); err != nil {
		return z, nil, err
	}
	view := DevPaymentView{Address: h.Address, Amount: q.Amount, To: q.To, GasFee: fee, SatFee: d.FeeSat()}
	if q.Source == q.Destination {
		view.RecipientSat = d.RecipientSat()
	}
	return view, p.approveBTC(s, c, h.Address, plain, d, q.Source == q.Destination), nil
}

func (p *Manager) approveBTC(s *xapSession, c *xap.IndexClient, address string, plain map[string]int64, d *xap.BTCTPlan, local bool) *DevApproval {
	var z DevPaymentView
	expires := time.Now().Add(2 * time.Minute)
	approval := &DevApproval{scope: s, from: address, expires: expires}
	approval.submit = func(ctx context.Context, m *Manager) (DevPaymentView, error) {
		host, e := m.devHost(s, address)
		if e != nil {
			return z, e
		}
		check := func() error {
			free, e := m.devPlain(address)
			if e != nil {
				return e
			}
			for _, id := range d.Points() {
				if free[id.String()] == 0 || free[id.String()] != plain[id.String()] {
					return indexapi.ErrChanged
				}
			}
			if time.Now().After(expires) {
				return indexapi.ErrChanged
			}
			return m.checkXAPScope(s)
		}
		if e = check(); e != nil {
			return z, e
		}
		signed, e := c.SignBTCTPlan(ctx, host, d)
		if e != nil {
			return z, e
		}
		if e = check(); e != nil {
			return z, e
		}
		var ack indexapi.BroadcastResponse
		if local {
			ack, e = c.BroadcastBTCAccount(ctx, signed)
		} else {
			ack, e = s.client.BroadcastBTCExport(ctx, d.ID(), signed.Bytes())
		}
		return devSubmitted(address, d.ID(), ack, e)
	}
	return approval
}

func devSubmitted(address, id string, ack indexapi.BroadcastResponse, err error) (DevPaymentView, error) {
	if err != nil && !errors.Is(err, xap.ErrBroadcastUnknown) {
		return DevPaymentView{}, err
	}
	out := DevPaymentView{Address: address, TxID: id, State: "unknown"}
	if err == nil && ack.HostTxID == id {
		out.State = ack.Result
	}
	return out, nil
}

func (p *Manager) TrackDevBTC(ctx context.Context, instance, id string, register bool, files fs.FS, proofs string) (DevPaymentView, error) {
	return p.trackBTCItem(ctx, instance, id, nil, register, files, proofs)
}

func (p *Manager) trackBTCItem(ctx context.Context, instance, id string, index *uint32, register bool, files fs.FS, proofs string) (DevPaymentView, error) {
	var z DevPaymentView
	s, err := p.planSession(instance)
	if err != nil {
		return z, err
	}
	w, err := p.xapWallet(s)
	if err != nil {
		return z, err
	}
	host, err := xap.NewHostWallet(w, s.scope.Account)
	if err != nil {
		return z, err
	}
	lock, err := planPayScript(host.Address())
	if err != nil {
		return z, err
	}
	c, err := devPlanClient(ctx, s, files, proofs)
	if err != nil {
		return z, err
	}
	st, err := c.BTCTransaction(ctx, id)
	if err != nil {
		return z, err
	}
	out := DevPaymentView{Address: host.Address(), TxID: id, State: st.Host.State}
	e := st.Host.Event
	switch {
	case e == nil:
		if out.State == "mined" {
			out.State = "failed"
		}
	case e.FeePayer != hex.EncodeToString(lock) || !e.Operation.IsTransfer() && (register || st.HasExport || e.Operation != envelope.Deploy && e.Operation != envelope.Mint && e.Operation != envelope.Burn):
		return z, indexapi.ErrChanged
	case !e.Result.Accepted():
		out.State = "failed"
	case !st.HasExport:
		out.State = "settled"
	default:
		var progress xap.BTCExportProgress
		var e1 error
		if index != nil {
			progress, e1 = c.TrackBTCExport(ctx, id, *index)
		} else {
			progress, e1 = c.TrackSingleBTCExport(ctx, id)
		}
		if e1 != nil {
			return z, e1
		}
		if progress.Heads != st.Heads {
			return z, indexapi.ErrChanged
		}
		if progress.Registration != nil {
			out.Anchor = progress.Registration.TxID
		}
		switch {
		case progress.Delivered():
			out.State = "delivered"
		case progress.Registration != nil:
			out.State = "registered"
		case !progress.RegistrationOpen:
			out.State = "waitingActivation"
		default:
			tx, err := progress.Anchor(progress.Index)
			if err != nil {
				return z, err
			}
			return p.devRegistration(ctx, s, c, out, tx, progress.Heads, envelope.Bitcoin, progress.Confirmations, register)
		}
	}
	return out, p.checkXAPScope(s)
}

// The quote fixes the asset inputs, recipient and fee before displaying
// them. Select the host fee inputs from live facts at confirmation.
type DevBTCReview struct {
	Reuse   bool
	Prepare func(context.Context, *Manager, fs.FS) (*DevApproval, error)
}

func (p *Manager) QuoteDevBTC(ctx context.Context, b *DevBTCBalance, q DevPrivatePay) (DevPaymentView, string, *DevBTCReview, error) {
	var z DevPaymentView
	tier, ok := devTier(q.Mode)
	if b == nil || !ok || tier != b.mode || q.Chain != btcDev || q.Merge ||
		!devChain(q.Destination) || q.Target != q.Mode && q.Target != "T" ||
		q.SatFee <= 0 || q.SatFee > btcutil.MaxSatoshi {
		return z, "", nil, indexapi.ErrRequest
	}
	s, err := p.planSession(q.Instance)
	if err != nil || s != b.session {
		return z, "", nil, ErrXAPScopeChanged
	}
	st := b.view.Status
	h := XAPTAccount{Chain: btcDev, Address: b.address, Heads: b.view.Coins.Heads}
	if !st.Ready || indexapi.Hex(st.Rules.Bitcoin.Universe) != s.scope.Universe ||
		!devPrivateChain(st, btcDev) || !devPrivateChain(st, q.Destination) ||
		q.Genesis == "" || st.Rules.ETHGenesis != q.Genesis || h.Heads.Genesis != q.Genesis ||
		q.Destination == account.PlanNativeChain && h.Heads.Native.Height+1 < st.Rules.NativeStart {
		return z, "", nil, indexapi.ErrInstance
	}
	target, err := q.recipient(st.Rules.Bitcoin)
	if err != nil {
		return z, "", nil, err
	}
	item, err := q.privateItem(b.view.Totals)
	if err != nil {
		return z, "", nil, err
	}
	funds, err := p.selectBasket(ctx, b.client, b.keys, h, q, item, b.view.Coins)
	if err != nil {
		return z, "", nil, err
	}
	precision := st.Rules.GasPrecision
	gas, err := q.paymentFee(h.Heads, precision, funds)
	if err != nil {
		return z, "", nil, err
	}
	view := funds.preview(h, q, target)
	view.SatFee, view.RecipientSat = q.SatFee, xap.BTCRecipientSat(q.btcRecipient())
	view.GasFee, err = xapDecimal(gas.String(), precision)
	if err != nil {
		return z, "", nil, err
	}
	if err = p.checkXAPScope(s); err != nil {
		return z, "", nil, err
	}
	pin, expires := b.pin, time.Now().Add(2*time.Minute)
	reuse := txcore.WebPlanReady(pin, funds.relation)
	prepare := func(ctx context.Context, m *Manager, files fs.FS) (*DevApproval, error) {
		if err := m.checkXAPScope(s); err != nil {
			return nil, err
		}
		if reuse != (files == nil) {
			return nil, indexapi.ErrRequest
		}
		plan, err := b.client.PrepareBTCReview(ctx, b.view, pin, files, funds.relation)
		if err != nil {
			return nil, err
		}
		if time.Now().After(expires) {
			return nil, indexapi.ErrChanged
		}
		if err := m.checkXAPScope(s); err != nil {
			return nil, err
		}
		a := &DevApproval{scope: s, from: h.Address, expires: expires}
		a.submit = func(ctx context.Context, m *Manager) (DevPaymentView, error) {
			var z DevPaymentView
			host, e := m.devHost(s, h.Address)
			if e != nil {
				return z, e
			}
			plain, e := m.devPlain(h.Address)
			if e != nil {
				return z, e
			}
			r := q.btcBasket(item, funds, target, gas)
			r.Budget = xap.BitcoinFeeBudget{FeeSat: view.SatFee, MaxFeeSat: view.SatFee}
			check := func(points []envelope.OutPoint, refresh bool) error {
				if refresh {
					free, err := m.devPlain(h.Address)
					if err != nil {
						return err
					}
					for _, id := range points {
						if free[id.String()] != plain[id.String()] {
							return indexapi.ErrChanged
						}
					}
				}
				m.mutex.RLock()
				locker := m.utxoLockerL1
				m.mutex.RUnlock()
				if locker == nil || time.Now().After(expires) {
					return indexapi.ErrChanged
				}
				for _, list := range [][]envelope.OutPoint{points, r.Points} {
					for _, id := range list {
						if locker.IsLocked(id.String()) {
							return indexapi.ErrChanged
						}
					}
				}
				if refresh {
					if _, err := m.devHost(s, h.Address); err != nil {
						return err
					}
				}
				return m.checkXAPScope(s)
			}
			id, ack, e := plan.Send(ctx, host, r, plain, q.btcOutputs(funds), check)
			return devSubmitted(h.Address, id, ack, e)
		}
		return a, nil
	}
	return view, funds.relation, &DevBTCReview{Reuse: reuse, Prepare: prepare}, nil
}

func (q DevPrivatePay) btcRecipient() bool { return !q.cross() && q.Target != "F" }

func (q DevPrivatePay) btcOutputs(funds devFunds) int {
	outputs := 0
	if q.btcRecipient() {
		outputs++
	}
	if len(funds.back) > 0 && q.Mode == "M" {
		outputs++
	}
	return outputs
}

func (p *Manager) privateBTC(ctx context.Context, s *xapSession, c *xap.IndexClient, k *txcore.PlanKeys, q DevPrivatePay, h XAPTAccount, item txcore.TieredPublicAsset, funds devFunds, target privateTarget, gas *big.Int, precision uint8) (DevPaymentView, *DevApproval, string, error) {
	var z DevPaymentView

	outputs := q.btcOutputs(funds)
	recipient := q.btcRecipient()
	host, err := p.devHost(s, h.Address)
	if err != nil {
		return z, nil, "", err
	}
	plain, err := p.devPlain(h.Address)
	if err != nil {
		return z, nil, "", err
	}
	var physical []envelope.OutPoint
	if q.Mode == "M" {
		physical = funds.points
	}
	funding, points, dust, err := c.PlanBTCFees(ctx, host, h.Heads, plain, q.SatFee, outputs, physical...)
	if err != nil {
		return z, nil, "", err
	}
	if !recipient {
		dust = 0
	}
	fee, err := xapDecimal(gas.String(), precision)
	if err != nil {
		return z, nil, "", err
	}
	budget := xap.BitcoinFeeBudget{FeeSat: q.SatFee, MaxFeeSat: q.SatFee}
	view := funds.preview(h, q, target)
	view.SatFee, view.RecipientSat, view.GasFee = q.SatFee, dust, fee
	expires := time.Now().Add(2 * time.Minute)
	a := &DevApproval{scope: s, from: h.Address, expires: expires}
	a.submit = func(ctx context.Context, m *Manager) (DevPaymentView, error) {
		host, e := m.devHost(s, h.Address)
		if e != nil {
			return z, e
		}
		check := func() error {
			free, e := m.devPlain(h.Address)
			if e != nil {
				return e
			}
			for _, id := range points {
				if free[id.String()] != plain[id.String()] {
					return indexapi.ErrChanged
				}
			}
			m.mutex.RLock()
			locker := m.utxoLockerL1
			m.mutex.RUnlock()
			if q.Mode == "M" {
				for _, op := range funds.points {
					if locker == nil || locker.IsLocked(op.String()) {
						return indexapi.ErrChanged
					}
				}
			}
			if heads, ok := c.PaymentHeads(); ok {
				if heads != h.Heads || host.Address() != h.Address || time.Now().After(expires) {
					return indexapi.ErrChanged
				}
				return m.checkXAPScope(s)
			}
			now, e := m.readTHoldings(ctx, q.Chain, s, c)
			if e != nil {
				return e
			}
			if !now.Ready || now.Heads != h.Heads || now.Address != h.Address || time.Now().After(expires) {
				return indexapi.ErrChanged
			}
			return m.checkXAPScope(s)
		}
		if e = check(); e != nil {
			return z, e
		}
		signed, e := q.signPrivateBTC(ctx, c, k, host, item, funds, target, gas, funding, budget)
		if e != nil {
			return z, e
		}
		if signed.FeeSat() != budget.FeeSat {
			return z, indexapi.ErrChanged
		}
		if e = check(); e != nil {
			return z, e
		}
		ack, e := c.BroadcastBTCAccount(ctx, signed)
		return devSubmitted(h.Address, signed.HostTxID(), ack, e)
	}
	if err = p.checkXAPScope(s); err != nil {
		return z, nil, "", err
	}
	return view, a, "", nil
}
