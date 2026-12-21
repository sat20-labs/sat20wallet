//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"reflect"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type ETHCRequest struct {
	// Burn requires FromC and a single amount, without any recipient.
	Burn   bool
	More   []ETHCPayment // further T/C payments, including C-funded M/F outputs
	Ticker string
	GasFee *big.Int
	Amount *big.Int `json:"-"`
	Mint   bool
	FromC  bool
	// Input spends one single-asset M or F output. Any change stays on ETH.
	Input     *account.CInput
	ToT       [20]byte
	ToC       *ETHMInvoice
	ToM       *ETHMInvoice
	ToF       *PersonalRecipient
	ToBTCC    *BTCMInvoice
	ToBTCM    *BTCBasketDestination
	ToBTCF    *PersonalRecipient
	ToNativeC *NativeMInvoice
	ToNativeM *NativeMInvoice
	ToNativeF *PersonalRecipient
	// A public BTC or native transfer uses a P2TR payment condition.
	Target   uint32
	PkScript []byte
}

func (ETHCRequest) String() string   { return "<XAP C payment>" }
func (ETHCRequest) GoString() string { return "<XAP C payment>" }

func (q ETHCPayment) fullTarget() (*PersonalRecipient, uint32, error) {
	return cFullTarget(q.ToF, q.ToBTCF, q.ToNativeF, uint32(envelope.Regtest), !q.FromC || q.remote() || q.ToM != nil || q.ToC != nil || q.ToT != ([20]byte{}))
}

func (q ETHCPayment) remote() bool {
	return q.Target != 0 || len(q.PkScript) > 0 || q.ToBTCC != nil || q.ToBTCM != nil || q.ToNativeC != nil || q.ToNativeM != nil
}

func (q ETHCPayment) setTarget(ctx context.Context, c *IndexClient, s ethBasketSession, row *account.CTransfer) ([20]byte, error) {
	from := s.from
	if q.ToNativeM != nil {
		if !q.FromC || q.ToNativeC != nil {
			return from, indexapi.ErrRequest
		}
		q.ToNativeC, row.MOutput = q.ToNativeM, true
	}
	if m := q.ToBTCM; m != nil {
		if !q.FromC || q.ToC != nil || q.ToM != nil || q.ToT != ([20]byte{}) || q.ToBTCC != nil || q.ToNativeC != nil || q.Target != 0 || len(q.PkScript) != 0 {
			return from, indexapi.ErrRequest
		}
		if err := c.checkBTCInvoicePoint(ctx, s, *m); err != nil {
			return from, err
		}
		row.MOutput, row.Destination, row.Recipient = true, uint32(envelope.Regtest), m.Invoice.View
		row.To = hex.EncodeToString(envelope.AppendOutPoint(nil, m.Point))
		return from, nil
	}
	if q.ToM != nil {
		if !q.FromC || q.ToC != nil {
			return from, indexapi.ErrRequest
		}
		q.ToC, row.MOutput = q.ToM, true
	}
	foreign := q.remote()
	if foreign && (q.ToC != nil || q.ToT != ([20]byte{}) ||
		q.ToNativeC != nil && q.ToBTCC != nil ||
		(q.ToBTCC != nil || q.ToNativeC != nil) && (q.Target != 0 || len(q.PkScript) != 0) ||
		q.ToBTCC == nil && q.ToNativeC == nil && (q.Target != uint32(envelope.Regtest) && q.Target != account.PlanNativeChain || !txscript.IsPayToTaproot(q.PkScript))) {
		return from, indexapi.ErrRequest
	}

	if !foreign && (q.ToC == nil) == (q.ToT == ([20]byte{})) {
		return from, indexapi.ErrRequest
	}
	to := q.ToT
	if q.ToC != nil {
		to = q.ToC.Address
		row.ToC, row.Recipient, row.Invoice = !row.MOutput, q.ToC.View, bytes.Clone(q.ToC.Signature)
	}
	if q.ToNativeC != nil {
		to = from
		if err := q.ToNativeC.setCRecipient(row); err != nil {
			return from, err
		}
	} else if q.ToBTCC != nil {
		dest, err := btcAccountRecipient(q.ToBTCC.Address, &chaincfg.RegressionNetParams)
		if err != nil {
			return from, err
		}
		to = from
		row.To, row.Destination = hex.EncodeToString(dest.PkScript), uint32(envelope.Regtest)
		row.ToC, row.Recipient, row.Invoice = true, q.ToBTCC.View, bytes.Clone(q.ToBTCC.Signature)
	} else if foreign {
		to = from
		row.To, row.Destination = hex.EncodeToString(q.PkScript), q.Target
	} else {
		row.To = hex.EncodeToString(to[:])
	}
	return to, nil
}

// The signed sender and nonce authenticate the host grant. An optional
// private source is consumed by the same accepted transfer.
func (c *IndexClient) PrepareETHC(ctx context.Context, w *HostWallet, p *txcore.CProver, q ETHCRequest) (*ETHBasketDraft, error) {
	return c.prepareETHC(ctx, w, p, q, nil)
}

// ETHCJoint names each local holder by wallet index, in input order.
// Only F sources can belong to another wallet than the final sender.
type ETHCJoint struct {
	Heads   accounteth.Heads
	Request ETHCRequest
	Owners  []int
}

func (ETHCJoint) String() string   { return "<XAP ETH C joint payment>" }
func (ETHCJoint) GoString() string { return "<XAP ETH C joint payment>" }

func (c *IndexClient) PrepareETHCJoint(ctx context.Context, wallets []*HostWallet, p *txcore.CProver, approvals []ETHCJoint) (*ETHBasketDraft, error) {
	if !sameApproval(wallets, approvals) {
		return nil, indexapi.ErrRequest
	}
	a := approvals[0]
	q := a.Request
	if q.Mint || len(q.More) >= envelope.MaxTxOutputs {
		return nil, indexapi.ErrRequest
	}
	inputs := []*account.CInput{q.Input}
	for _, item := range q.More {
		inputs = append(inputs, item.Input)
	}
	team, err := cPaymentTeam(wallets, a.Heads, inputs, a.Owners, nil, true)
	if err != nil {
		return nil, err
	}
	return c.prepareETHC(ctx, wallets[len(wallets)-1], p, q, team)
}

func (c *IndexClient) prepareETHC(ctx context.Context, w *HostWallet, p *txcore.CProver, q ETHCRequest, team *basketTeam) (*ETHBasketDraft, error) {
	if !q.supportedModes() {
		return nil, indexapi.ErrUnsupported
	}
	return c.buildETHC(ctx, w, p, q, team)
}

func (c *IndexClient) buildETHC(ctx context.Context, w *HostWallet, p *txcore.CProver, q ETHCRequest, team *basketTeam) (*ETHBasketDraft, error) {
	first := ETHCPayment{FromC: q.FromC, ToF: q.ToF, ToBTCF: q.ToBTCF, ToNativeF: q.ToNativeF, ToT: q.ToT, ToC: q.ToC, ToBTCC: q.ToBTCC, ToBTCM: q.ToBTCM, ToNativeM: q.ToNativeM, ToNativeC: q.ToNativeC, Target: q.Target, PkScript: q.PkScript}
	foreign := first.remote()
	if foreign && q.Mint || len(q.More) >= envelope.MaxTxOutputs || len(q.More) > 0 && q.Mint {
		return nil, indexapi.ErrRequest
	}
	full, destination, err := first.fullTarget()
	if err != nil || full != nil && (q.Input != nil || q.Mint || q.ToM != nil) {
		return nil, indexapi.ErrRequest
	}
	q.ToF = full
	if q.Burn && (team != nil || q.Mint || !q.FromC || q.Input != nil || len(q.More) != 0 || foreign || q.ToF != nil || q.ToM != nil || q.ToC != nil || q.ToT != ([20]byte{})) {
		return nil, indexapi.ErrRequest
	}
	if q.ToM != nil {
		if foreign || q.Mint || !q.FromC || q.ToC != nil || q.Input != nil {
			return nil, indexapi.ErrRequest
		}
		q.ToC, first.ToC = q.ToM, q.ToM // both local destinations authenticate the same invoice
	}
	if q.Input != nil && (q.Mint || q.FromC) {
		return nil, indexapi.ErrRequest
	}
	if p == nil || q.Mint && (q.FromC || q.ToC == nil || q.Ticker == "gas") || !q.Burn && !foreign && q.ToF == nil && (q.ToC != nil) == (q.ToT != ([20]byte{})) || !q.FromC && q.ToC == nil && q.ToBTCC == nil && q.ToNativeC == nil && (len(q.More) == 0 || q.Input != nil) ||
		q.GasFee == nil || q.GasFee.Sign() <= 0 || q.GasFee.BitLen() > 128 || q.Amount == nil || q.Amount.Sign() <= 0 || q.Amount.BitLen() > 128 {
		return nil, indexapi.ErrRequest
	}
	s, err := c.ethCSession(ctx, w, p.CVerifier, q.Ticker)
	if err != nil {
		return nil, err
	}
	rules := s.status.Rules
	if (q.ToNativeF != nil || q.ToNativeM != nil) && !rules.NativeM {
		return nil, indexapi.ErrUnsupported
	}
	if err = rules.UseC(p.CVerifier); err != nil {
		return nil, err
	}
	keys, err := btcMKeys(w, rules.Bitcoin)
	if err != nil {
		return nil, err
	}
	defer keys.Clear()
	if team != nil {
		defer team.clear()
		if err = team.prepareKeys(s.heads, rules.Bitcoin, w, keys); err != nil {
			return nil, err
		}
	}
	row := &account.CTransfer{From: s.owner, FromC: q.FromC, MOutput: q.ToM != nil, ToF: q.ToF != nil}
	to := s.from
	if q.ToF != nil {
		row.To, row.Destination = s.owner, destination
	} else if !q.Burn {
		to, err = first.setTarget(ctx, c, s, row)
		if err != nil {
			return nil, err
		}
	}
	if !q.Burn && !q.Mint && q.Input == nil && !row.MOutput && !row.ToF && (!row.FromC || !row.ToC) {
		row.Public = new(big.Int).Set(q.Amount)
	}
	t := account.Transaction{Context: s.view.Context, Height: s.view.Height, FeePayer: s.owner, Operation: envelope.Transfer, Ticker: q.Ticker, GasFee: new(big.Int).Set(q.GasFee)}
	row.Input = q.Input
	t.Confidential = row
	if q.Burn {
		t.Operation = envelope.Burn
	}
	items := []cProofItem{{q.Amount, q.ToF}}
	for _, item := range q.More {
		full, chain, err := item.fullTarget()
		if err != nil {
			return nil, err
		}
		if (chain == account.PlanNativeChain || item.ToNativeM != nil) && !rules.NativeM {
			return nil, indexapi.ErrUnsupported
		}
		payment := account.CTransfer{FromC: item.FromC, Input: item.Input}
		if full != nil {
			payment.ToF, payment.Destination, payment.To = true, chain, s.owner
		} else {
			if _, err = item.setTarget(ctx, c, s, &payment); err != nil {
				return nil, err
			}
		}
		if err = addCItem(&t, payment, item.Ticker, item.Amount); err != nil {
			return nil, err
		}
		items = append(items, cProofItem{item.Amount, full})
	}
	spends := make([]cSpend, len(items))
	var points []envelope.OutPoint
	for i := range items {
		part := t.CPart(i)
		if _, known := s.state.Assets[part.Ticker]; !known {
			if _, err = c.ethCRow(ctx, s, s.owner, part.Ticker); err != nil {
				return nil, err
			}
		}
	}
	for i := range items {
		target := t.CPart(i).Confidential
		if target.Input == nil {
			continue
		}
		in := *target.Input
		rec, err := c.ethCSource(ctx, s, in.Point)
		if err != nil {
			return nil, err
		}
		spend := &spends[i]
		defer spend.clear()
		if err = spend.selectCoin(ctx, c, s.status, s.heads, &s.state, &s.view, target, rec.Coin); err != nil {
			return nil, err
		}
		if in.Full {
			if rec.Origin != rec.Coin.Origin {
				return nil, indexapi.ErrChanged
			}
			if team != nil {
				n, ok := team.byPoint[in.Point]
				if !ok {
					return nil, indexapi.ErrRequest
				}
				spend.holder = team.keys[n]
			}
			if err = spend.openFull(ctx, c, s.status, s.heads, s.view, spend.signer(keys)); err != nil {
				return nil, err
			}
		} else {
			o, err := c.openETHBasket(ctx, s, keys, rec)
			if err != nil {
				return nil, err
			}
			spend.input = txcore.BasketSpend{Seed: o.Seed, Assets: o.Assets}
		}
		if err = spend.allocate(target, t.CPart(i).Ticker, items[i].amount); err != nil {
			return nil, err
		}
		points = append(points, in.Point)
	}
	if err = c.reconcileBaskets(ctx, s.status, s.heads, accounteth.Chain, points); err != nil {
		return nil, err
	}
	if q.Mint {
		quote, err := c.ETHMintBatch(ctx, q.Ticker)
		if err != nil {
			return nil, err
		}
		if quote.Heads != s.heads || quote.Height != t.Height || quote.Asset.TxID != s.state.Assets[q.Ticker].TxID {
			return nil, indexapi.ErrChanged
		}
		if quote.Asset.Terms.MintOutputTier() != xwire.TierAmountHidden || quote.Amount.Cmp(q.Amount) != 0 || q.GasFee.Cmp(quote.Minimum) < 0 {
			return nil, indexapi.ErrRequest
		}
		t.Operation, t.MintTo = envelope.Mint, row.To
	}
	minFee, err := t.CMinimum(rules.GasPrecision)
	if err != nil || t.GasFee.Cmp(minFee) < 0 {
		return nil, indexapi.ErrRequest
	}
	fees := s.read
	fees.Owner, fees.To, fees.FeeFacts = s.owner, hex.EncodeToString(to[:]), true
	if err = c.checkETHRecipients(ctx, fees, s.heads, t); err != nil {
		return nil, err
	}
	host, err := c.readPlanView(ctx, fees, &s.heads)
	if err != nil {
		return nil, err
	}
	nonce, err := indexapi.DecimalUint(host.HostFees.Nonce)
	if err != nil {
		return nil, err
	}
	row.Funding = accounteth.Binding(t.Context, s.domain, s.from, nonce)
	a := s.state.Assets[q.Ticker]
	source := account.Holding{Owner: s.owner, DeployID: a.TxID}
	if q.Ticker != "gas" {
		if _, err = c.ethCRow(ctx, s, s.owner, "gas"); err != nil {
			return nil, err
		}
	}
	gas := new(big.Int).Set(t.GasFee)
	if !row.FromC && q.Input == nil && q.Ticker == "gas" {
		gas.Add(gas, q.Amount)
	}
	if s.state.Balances[account.Holding{Owner: s.owner, DeployID: rules.GasTxID}].Cmp(gas) < 0 ||
		!q.Mint && !row.FromC && q.Input == nil && s.state.Balances[source].Cmp(q.Amount) < 0 {
		return nil, indexapi.ErrRequest
	}

	if len(t.CMore) > 0 {
		for i := range t.CMore {
			t.CMore[i].Transfer.Funding = row.Funding
		}
		for i := 0; i <= len(t.CMore); i++ {
			part := t.CPart(i)
			if target := part.Confidential; target.Destination == 0 && target.ToC && target.To != s.owner {
				if _, err = c.ethCRow(ctx, s, target.To, part.Ticker); err != nil {
					return nil, err
				}
			}
		}
		err = proveCList(ctx, t, s.state, rules.ETHGenesis, p, keys, items, spends, func(_ string, name string) (cReplay, error) {
			return c.ethCOpening(ctx, s, p.CVerifier, keys, name, indexapi.MaxItems)
		})
		if err != nil {
			return nil, err
		}
	} else {
		opening, before := txcore.EmptyC(), encryption.EmptyCommitment()
		if q.FromC {
			replay, err := c.ethCOpening(ctx, s, p.CVerifier, keys, q.Ticker, indexapi.MaxItems)
			if err != nil {
				return nil, err
			}
			if err := replay.mature(t.Height); err != nil {
				return nil, err
			}
			opening, before = replay.opening, replay.point
			s.state.Commitments[source] = before
			if opening.Amount.Cmp(q.Amount) < 0 {
				return nil, indexapi.ErrRequest
			}
		}
		if !foreign && !q.Mint && row.ToC && row.To != row.From {
			if _, err = c.ethCRow(ctx, s, row.To, q.Ticker); err != nil {
				return nil, err
			}
		}
		spend := &spends[0]
		st, err := t.CStatement(s.domain, rules.ETHGenesis, a, before, spend.coin)
		if err != nil {
			return nil, err
		}
		row.Receipt, err = spend.prove(p, st, opening, q.Amount, keys, q.ToF)
		if err != nil {
			return nil, err
		}
	}
	limit := min(s.status.MaxActionBytes, indexapi.MaxSignedTransactionBytes)
	if q.Mint {
		signer, ok := w.backend.(ethMintSigner)
		if !ok {
			return nil, indexapi.ErrUnsupported
		}
		g := accounteth.MintGrant{Context: t.Context, Domain: s.domain, From: s.from, To: to, Nonce: nonce, C: &t}
		row.Grant, err = signer.SignETHMintGrant(g, limit)
		if err != nil {
			return nil, err
		}
	}
	data, err := t.PackC(limit)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	t.TxID = hex.EncodeToString(digest[:])
	decoded, err := accounteth.ResolveHost(t.Context, s.domain, data, s.from, to, nonce, digest, t.Height, limit)
	if err != nil || !reflect.DeepEqual(t, decoded) {
		return nil, indexapi.ErrChanged
	}
	result, err := account.EvaluateETH(decoded, s.state, rules, s.history)
	if err != nil {
		return nil, err
	}
	if !result.Accepted() {
		return nil, fmt.Errorf("%w: %s %v", indexapi.ErrRequest, result.FeeFailure, result.Outcomes)
	}
	quote, err := quoteETHBytes(s.status, host, s.from, to, data)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	hold, err := c.holds.claim(accounteth.Chain, points)
	if err != nil {
		return nil, err
	}
	return &ETHBasketDraft{hold: hold, quote: quote, query: fees, from: s.from, to: to, data: data}, nil
}
