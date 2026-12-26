//go:build xap_plan_chain && xap_account_regtest

package wallet

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil"

	"github.com/btcsuite/btcd/txscript"
	eth "github.com/ethereum/go-ethereum/common"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// One public XAP payment. Destination is the actual receiving
// chain, never a request to create or splice an STP channel.
type XAPTRequest struct {
	Source      uint32 `json:"source"`
	Instance    string `json:"instance"`
	Genesis     string `json:"genesis"`
	Destination uint32 `json:"destination"`
	Ticker      string `json:"ticker"`
	DeployID    string `json:"deployID"`
	To          string `json:"to"`
	Amount      string `json:"amount"`
}

type xapETHReview struct {
	client      *xap.IndexClient
	request     XAPTRequest
	instruction accounteth.Instruction
	target      eth.Address
	budget      xap.EthereumFeeBudget
	view        accounteth.Preview
}

func (p *Manager) planSession(instance string) (*xapSession, error) {
	u, err := envelope.NetworkUniverse(envelope.PlanNetwork)
	if err != nil {
		return nil, err
	}
	s, err := p.xapSession(XAPConfig{Endpoint: devHostEndpoint, Instance: instance, Universe: indexapi.Hex(u)})
	if err != nil {
		return nil, err
	}
	if !planWalletNet(s.scope.Network) {
		return nil, indexapi.ErrInstance
	}
	return s, nil
}

func (p *Manager) PreviewXAPETH(ctx context.Context, q XAPTRequest) (DevPaymentView, *DevApproval, error) {
	var z DevPaymentView
	if q.Source != accounteth.Chain {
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
	return p.previewETH(ctx, s, c, q)
}

func (p *Manager) previewETH(ctx context.Context, s *xapSession, c *xap.IndexClient, q XAPTRequest) (DevPaymentView, *DevApproval, error) {
	var z DevPaymentView
	holdings, err := p.readTHoldings(ctx, accounteth.Chain, s, c)
	if err != nil {
		return z, nil, err
	}
	if !holdings.Ready || holdings.Heads.Genesis != q.Genesis {
		return z, nil, indexapi.ErrNotReady
	}
	var row *XAPTHolding
	for i := range holdings.Assets {
		a := &holdings.Assets[i]
		if a.Ticker == q.Ticker && a.DeployID == q.DeployID {
			row = a
			break
		}
	}
	if row == nil {
		return z, nil, indexapi.ErrChanged
	}
	units, err := parseUnits(q.Amount, int(row.Precision))
	if err != nil || units.BitLen() > 128 {
		return z, nil, indexapi.ErrRequest
	}
	status, err := c.AccountStatus(ctx)
	if err != nil {
		return z, nil, err
	}
	if !status.Ready || indexapi.Hex(status.Rules.Bitcoin.Universe) != s.scope.Universe {
		return z, nil, indexapi.ErrChanged
	}
	rates, err := amount.FeeRatesAt(accounteth.Chain, holdings.Heads.Ethereum.Height+1)
	if err != nil {
		return z, nil, err
	}
	fee := rates.NewFee()
	if err := fee.Add(amount.FeeTransparent, true); err != nil {
		return z, nil, err
	}
	if err := fee.Add(amount.FeeTransparent, false); err != nil {
		return z, nil, err
	}
	from := eth.HexToAddress(holdings.Address)
	target := from
	items := []txcore.TieredPublicAsset{{Ticker: q.Ticker, Amount: units, Precision: row.Precision}}
	op := accounteth.Instruction{Operation: envelope.Transfer}
	switch q.Destination {
	case accounteth.Chain:
		target, err = ethRecipient(q.To)
		if err != nil {
			return z, nil, err
		}
		op.Assets = items
	case envelope.PlanBTC, envelope.PlanNative:
		script, e := planPayScript(q.To)
		if e != nil {
			return z, nil, e
		}
		op.Exports = []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: q.Destination, PublicCondition: script, PublicAssets: items}}
		fee.AddSurcharge(rates.Cross)
	default:
		return z, nil, indexapi.ErrRequest
	}
	op.GasFee, err = fee.Quote(status.Rules.GasPrecision, 0, new(big.Int))
	if err != nil {
		return z, nil, err
	}
	quote, err := c.ETHAccountFees(ctx, op, from, target)
	if err != nil {
		return z, nil, err
	}
	view, err := c.PreviewETH(ctx, op, from, target)
	if err != nil {
		return z, nil, err
	}
	if view.Heads != holdings.Heads || view.Heads != quote.Heads || !view.Result.Accepted() || view.Result.Fee == nil || view.Result.Fee.Cmp(op.GasFee) != 0 {
		return z, nil, indexapi.ErrChanged
	}
	budget, err := devETHBudget(quote)
	if err != nil {
		return z, nil, err
	}
	v := DevPaymentView{Address: holdings.Address, To: q.To, Amount: q.Amount}
	v.MaxFee, err = xapDecimal(budget.MaxFeeWei.String(), 18)
	if err != nil {
		return z, nil, err
	}
	v.GasFee, err = xapDecimal(op.GasFee.String(), status.Rules.GasPrecision)
	if err != nil {
		return z, nil, err
	}
	if err := p.checkXAPScope(s); err != nil {
		return z, nil, err
	}
	d := &xapETHReview{c, q, op, target, budget, view}
	return v, &DevApproval{scope: s, from: holdings.Address, genesis: q.Genesis, expires: time.Now().Add(2 * time.Minute), payment: d}, nil
}

func planPayScript(address string) ([]byte, error) {
	addr, err := btcutil.DecodeAddress(address, envelope.PlanBTCParams())
	if err != nil || !addr.IsForNet(envelope.PlanBTCParams()) {
		return nil, indexapi.ErrRequest
	}
	if _, ok := addr.(*btcutil.AddressTaproot); !ok {
		return nil, indexapi.ErrUnsupported
	}
	return txscript.PayToAddrScript(addr)
}

func (p *Manager) sendXAPETH(ctx context.Context, a *DevApproval) (DevPaymentView, error) {
	var z DevPaymentView
	d := a.payment
	s := a.scope
	w, err := p.xapWallet(s)
	if err != nil {
		return z, err
	}
	host, err := xap.NewHostWallet(w, s.scope.Account)
	if err != nil {
		return z, err
	}
	// Rebuild before signing, never replace the approved fee or recipient.
	_, next, err := p.previewETH(ctx, s, d.client, d.request)
	if err != nil {
		return z, err
	}
	n := next.payment
	if n.view.Heads != d.view.Heads || n.budget.Nonce != d.budget.Nonce || n.budget.GasLimit != d.budget.GasLimit ||
		n.budget.MaxFeePerGas.Cmp(d.budget.MaxFeePerGas) != 0 || n.budget.MaxPriorityFeePerGas.Cmp(d.budget.MaxPriorityFeePerGas) != 0 ||
		n.instruction.GasFee.Cmp(d.instruction.GasFee) != 0 ||
		next.from != a.from || time.Now().After(a.expires) {
		return z, indexapi.ErrChanged
	}
	if err := p.checkXAPScope(s); err != nil {
		return z, err
	}
	network := xap.EthereumNetwork{ChainID: big.NewInt(envelope.PlanETHID), Genesis: a.genesis}
	signed, err := host.SignETHAccount(ctx, d.client, network, d.view.Context, d.target, d.instruction, d.budget)
	if err != nil {
		return z, err
	}
	if err := p.checkXAPScope(s); err != nil {
		return z, err
	}
	out := DevPaymentView{Address: a.from, TxID: signed.HostTxID(), State: "unknown"}
	ack, err := d.client.BroadcastETHAccount(ctx, network, signed)
	if err == nil && "0x"+ack.HostTxID == out.TxID {
		out.State = ack.Result
	}
	if err != nil && !errors.Is(err, xap.ErrBroadcastUnknown) {
		return z, err
	}
	return out, nil
}

// Check the source XAP decision separately from the host receipt. A user
// may explicitly submit an unregistered item, never resend its source.
func (p *Manager) TrackXAPETH(ctx context.Context, instance, genesis, id string, register bool) (DevPaymentView, error) {
	var z DevPaymentView
	s, err := p.planSession(instance)
	if err != nil {
		return z, err
	}
	return p.trackXAPETH(ctx, s, s.client, genesis, id, register, nil)
}

func (p *Manager) trackXAPETH(ctx context.Context, s *xapSession, c *xap.IndexClient, genesis, id string, register bool, index *uint32) (DevPaymentView, error) {
	var z DevPaymentView
	_, _, from, err := p.ethAccount()
	if err != nil {
		return z, err
	}
	st, err := c.ETHTransaction(ctx, id)
	if err != nil {
		return z, err
	}
	if st.Heads.Genesis != genesis {
		return z, indexapi.ErrInstance
	}
	out := DevPaymentView{TxID: id, Address: from, State: st.Host.State}
	e := st.Event
	if e == nil {
		if st.Host.State == "mined" || st.Host.State == "reverted" {
			out.State = "failed"
		}
		return out, p.checkXAPScope(s)
	}
	if e.From != strings.ToLower(from[2:]) || !e.Operation.IsTransfer() {
		return z, indexapi.ErrChanged
	}
	if e.Invalid != "" || e.Reverted || !e.Result.Accepted() {
		out.State = "failed"
		return out, p.checkXAPScope(s)
	}
	if !st.HasExport {
		out.State = "settled"
		return out, p.checkXAPScope(s)
	}
	var progress xap.ETHExportProgress
	if index != nil {
		progress, err = c.TrackETHExport(ctx, id, *index)
	} else {
		progress, err = c.TrackSingleETHExport(ctx, id)
	}
	if err != nil {
		return z, err
	}
	if progress.Heads != st.Heads {
		return z, indexapi.ErrChanged
	}
	if progress.Registration != nil {
		out.Anchor = progress.Registration.TxID
	}
	switch {
	case progress.InvalidTarget:
		out.State = "invalidTarget"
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
		return p.devRegistration(ctx, s, c, out, tx, progress.Heads, envelope.Ethereum, progress.Confirmations, register)
	}
	return out, p.checkXAPScope(s)
}

// A confirmed debit is enough to submit a candidate. Only the native
// block's committed observation determines whether it can be included.
func (p *Manager) devRegistration(ctx context.Context, s *xapSession, c *xap.IndexClient, out DevPaymentView,
	tx *wire.MsgTx, heads accounteth.Heads, family byte, confirmations uint64, register bool) (DevPaymentView, error) {
	var z DevPaymentView
	depth, err := chainview.Depth(family)
	if err != nil || confirmations == 0 {
		return z, indexapi.ErrChanged
	}
	track, send := c.TrackBTCAnchor, c.BroadcastBTCAnchor
	if family == envelope.Ethereum {
		track, send = c.TrackETHAnchor, c.BroadcastETHAnchor
	}
	out.Anchor = tx.TxHash().String()
	current, err := track(ctx, out.Anchor)
	if err != nil {
		return z, err
	}
	if current.Heads != heads || current.State != "unknown" && current.State != "pending" {
		// A mined candidate requires a matching source receipt in this view.
		return z, indexapi.ErrChanged
	}
	if err := p.checkXAPScope(s); err != nil {
		return z, err
	}
	out.State = "canRegister"
	submitted := "registering"
	if confirmations <= depth {
		out.State, submitted = "maturing", "registrationQueued"
	}
	if current.State == "pending" {
		out.State = submitted
	} else if register {
		ack, err := send(ctx, tx)
		if err != nil && !errors.Is(err, xap.ErrBroadcastUnknown) {
			return z, err
		}
		out.State = "registrationUnknown"
		if err == nil && ack.Result == "submitted" {
			out.State = submitted
		} else if err == nil && ack.Result == "rejected" {
			out.State = "registrationRejected"
		}
	}
	return out, p.checkXAPScope(s)
}

func devETHBudget(quote xap.ETHAccountQuote) (xap.EthereumFeeBudget, error) {
	var z xap.EthereumFeeBudget
	nonce, e1 := indexapi.DecimalUint(quote.Nonce)
	limit, e2 := indexapi.DecimalUint(quote.EstimatedGas)
	base, e3 := readWei(quote.BaseFeePerGas)
	tip, e4 := readWei(quote.PriorityFeePerGas)
	funds, e5 := readWei(quote.BalanceWei)
	if errors.Join(e1, e2, e3, e4, e5) != nil {
		return z, indexapi.ErrChanged
	}
	cap := new(big.Int).Lsh(base, 1)
	cap.Add(cap, tip)
	maxFee := new(big.Int).Mul(new(big.Int).SetUint64(limit), cap)
	if funds.Cmp(maxFee) < 0 {
		return z, errors.New("insufficient ETH for network fee")
	}
	budget := xap.EthereumFeeBudget{Nonce: nonce, GasLimit: limit, MaxPriorityFeePerGas: tip, MaxFeePerGas: cap, MaxFeeWei: maxFee}

	return budget, nil
}
