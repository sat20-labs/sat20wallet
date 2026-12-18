//go:build xap_plan_chain && xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// ETHMReceipt pairs an invoice with a private basket. Choose either a
// local Recipient on each row or a Bitcoin invoice on each row.
// Amounts use the same native tickers on BTC and ETH.
type ETHMReceipt struct {
	Recipient ETHMInvoice
	Bitcoin   *BTCMInvoice
	Assets    []BTCJointAmount `json:"-"`
}

func (r *ETHMRequest) copyJoint() error {
	if len(r.Receipts) == 0 || len(r.Receipts) > envelope.MaxTxOutputs || r.Amount != nil || r.Ticker != "" || r.DeployID != "" ||
		r.Recipient.Address != ([20]byte{}) || r.Recipient.View != ([32]byte{}) || len(r.Recipient.Signature) != 0 {
		return indexapi.ErrRequest
	}
	r.Receipts = slices.Clone(r.Receipts)
	for j := range r.Receipts {
		row := &r.Receipts[j]
		if len(row.Assets) == 0 || (row.Bitcoin != nil) != (r.Receipts[0].Bitcoin != nil) {
			return indexapi.ErrRequest
		}
		if row.Bitcoin != nil {
			v := row.Recipient
			if v.Address != ([20]byte{}) || v.View != ([32]byte{}) || len(v.Signature) != 0 {
				return indexapi.ErrRequest
			}
			invoice := *row.Bitcoin
			invoice.Signature = bytes.Clone(invoice.Signature)
			row.Bitcoin = &invoice
		} else {
			row.Recipient.Signature = bytes.Clone(row.Recipient.Signature)
		}
		row.Assets = slices.Clone(row.Assets)
		for n, a := range row.Assets {
			if !validAccountAmount(a.Amount) || a.Amount.Sign() == 0 {
				return indexapi.ErrRequest
			}
			row.Assets[n].Amount = new(big.Int).Set(a.Amount)
		}
	}
	return nil
}

func (c *IndexClient) checkBTCLock(ctx context.Context, s indexapi.AccountStatus, script []byte, view [32]byte) error {
	old, err := c.accountMState(ctx, s, hex.EncodeToString(script))
	if err != nil {
		return err
	}
	if old.Ref != "" && old.View != view {
		return ErrETHMPreflight
	}
	return nil
}

func (c *IndexClient) checkETHJoint(ctx context.Context, a *ETHMAccount, r ETHMRequest, q indexapi.PlanViewRequest,
	x envelope.Context, domain, sender [32]byte, s indexapi.AccountStatus) error {
	if a.local.state.Ref == "" || a.local.state.View != sender {
		return ErrETHMPreflight
	}
	rates, err := amount.FeeRatesAt(x.Chain, a.heads.Ethereum.Height+1)
	if err != nil {
		return err
	}
	fee := rates.NewFee()
	if err := fee.Add(amount.FeeAssetHidden, true); err != nil {
		return err
	}
	var later []string
	for n, row := range r.Receipts {
		if b := row.Bitcoin; b != nil {
			out, err := btcAccountRecipient(b.Address, &chaincfg.RegressionNetParams)
			if err != nil {
				return err
			}
			if err := accountbtc.CheckInvoice(s.Rules.Bitcoin, out.PkScript, b.View, b.Signature); err != nil {
				return err
			}
			if err := c.checkBTCLock(ctx, s, out.PkScript, b.View); err != nil {
				return err
			}
			fee.AddSurcharge(rates.Cross)
		} else {
			v := row.Recipient
			if err := accounteth.CheckInvoice(x, domain, v.Address, v.View, v.Signature); err != nil {
				return err
			}
			owner := hex.EncodeToString(v.Address[:])
			if old := a.bindings[owner]; old.Ref != "" && old.View != v.View {
				return ErrETHMPreflight
			}
			if n > 0 {
				later = append(later, owner)
			}
		}
		if err := fee.Add(amount.FeeAssetHidden, false); err != nil {
			return err
		}
	}
	minimum, err := fee.Quote(s.Rules.GasPrecision, 0, new(big.Int))
	if err != nil {
		return err
	}
	if r.GasFee.Cmp(minimum) < 0 {
		return ErrETHMPreflight
	}
	return c.checkETHAdditional(ctx, q, a.heads, later)
}

// Missing bindings are deliberately present as zero states. A first-time
// recipient does not need to create an account before a payment.
func (a *ETHMAccount) jointBindings(i account.MIntent) map[string]account.MState {
	out := map[string]account.MState{a.local.owner: a.local.state}
	for _, r := range i.LocalRows()[1] {
		out[r.Owner] = a.bindings[r.Owner]
	}
	return out
}

func (a *ETHMAccount) proveETHJoint(ctx context.Context, sys *m.SnapshotSystem, k *PersonalKeys, r ETHMRequest) (account.MIntent, account.MVerifier, error) {
	var z account.MIntent
	var all []BTCJointAmount
	for _, row := range r.Receipts {
		all = append(all, row.Assets...)
	}
	pos, err := a.local.jointAssets(all)
	if err != nil {
		return z, nil, err
	}
	debits, err := jointAmounts(all, pos)
	if err != nil {
		return z, nil, err
	}
	if len(debits) == 1 && len(r.Receipts) == 1 {
		return z, nil, indexapi.ErrRequest
	}
	prior := make(map[int]m.RunDebit, len(pos))
	for id, index := range pos {
		b := a.local.scan.holding(id)
		prior[index] = b.debit
	}
	// Only this wallet assembles the proof. No individual amounts or
	// proof openings are submitted to the reader or retained in the draft.
	offer, err := a.local.jointOffer(ctx, sys, k, all)
	if errors.Is(err, ErrBTCAccountPreflight) {
		return z, nil, ErrETHMPreflight
	}
	if err != nil {
		return z, nil, err
	}
	j := account.JointTransfer{Payers: []account.JointRow{offer.row}}
	var outputs, self []m.JointItem
	for n, row := range r.Receipts {
		items, err := jointAmounts(row.Assets, offer.positions)
		if err != nil {
			return z, nil, err
		}
		owner, view := hex.EncodeToString(row.Recipient.Address[:]), row.Recipient.View
		if b := row.Bitcoin; b != nil {
			out, err := btcAccountRecipient(b.Address, &chaincfg.RegressionNetParams)
			if err != nil {
				return z, nil, err
			}
			owner, view = account.BTCRoute(out.PkScript), b.View
		}
		j.Recipients = append(j.Recipients, account.JointRow{Owner: owner, View: view, Index: uint32(n), Count: uint32(len(items))})
		outputs = append(outputs, items...)
		if owner == a.local.owner {
			self = append(self, items...)
		}
	}
	if err := ctx.Err(); err != nil {
		return z, nil, err
	}
	i, err := offer.assembler.Assemble(j, offer.parts, outputs)
	if err != nil {
		return z, nil, err
	}
	who, err := planIdentity(a.local.owner)
	if err != nil {
		return z, nil, err
	}
	if err := a.local.scan.view.ReviewJoint(i, who, k.ViewSecret, prior, debits, self); err != nil {
		return z, nil, err
	}
	ids, err := m.JointMarkers(i)
	if err != nil {
		return z, nil, err
	}
	return i, offer.verifier.PinJoint(ids), nil
}
