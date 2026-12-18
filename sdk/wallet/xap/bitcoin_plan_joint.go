//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"encoding/hex"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// BTCJointRequest is the public agreement reviewed by each funding wallet.
// Count is the number of distinct assets in a row. A funding-only row
// has count zero. The last funding wallet pays gas, host fee and dust.
type BTCJointRequest struct {
	Funding    []BTCJointFunding
	Recipients []BTCJointRecipient
	GasFee     *big.Int
	Budget     BitcoinFeeBudget
}

type BTCJointRecipient struct {
	BTCMInvoice
	Count uint32
	route string // set only by ETHJointRecipient
}

type BTCJointAmount struct {
	Ticker   string
	DeployID string
	Amount   *big.Int
}

// A local handoff to the selected assembler. Never attach this to a draft
// or send it to the Indexer. Positions cover only this payer's contribution.
type BTCJointOffer struct {
	row           account.JointRow
	parts         []m.JointPart
	positions     map[string]int
	ref, instance string
	height        uint64
	assembler     *m.JointAssembler
	verifier      *m.PlanVerifier
}

func jointAmounts(rows []BTCJointAmount, positions map[string]int) ([]m.JointItem, error) {
	byIndex := make(map[int]*big.Int)
	for _, r := range rows {
		pos, ok := positions[mSelection(r.Ticker, r.DeployID)]
		if !ok || r.Amount == nil || r.Amount.Sign() <= 0 || r.Amount.BitLen() > 128 {
			return nil, indexapi.ErrRequest
		}
		if byIndex[pos] == nil {
			byIndex[pos] = new(big.Int)
		}
		if byIndex[pos].Add(byIndex[pos], r.Amount).BitLen() > 128 {
			return nil, indexapi.ErrRequest
		}
	}
	result := make([]m.JointItem, 0, len(byIndex))
	for pos, q := range byIndex {
		result = append(result, m.JointItem{Index: pos, Amount: q})
	}
	slices.SortFunc(result, func(a, b m.JointItem) int { return a.Index - b.Index })
	return result, nil
}

func (a *BTCMAccount) jointAssets(rows []BTCJointAmount) (map[string]int, error) {
	positions := make(map[string]int)
	for _, r := range rows {
		key := mSelection(r.Ticker, r.DeployID)
		b := a.scan.holding(key)
		if b == nil || len(b.receipts) == 0 {
			return nil, indexapi.ErrNotFound
		}
		positions[key] = b.receipts[0].Note.AssetIndex
	}
	return positions, nil
}

// OfferBTCJoint merges repeated payments before preparing any one-use
// proof. Only the contributing wallet can access its history or keys.
func (c *IndexClient) OfferBTCJoint(ctx context.Context, w *HostWallet, s *m.SnapshotSystem, a *BTCMAccount,
	rows []BTCJointAmount) (*BTCJointOffer, error) {
	if s == nil || a == nil || a.sys == nil || a.sys != s.PlanSystem() || len(rows) == 0 {
		return nil, indexapi.ErrRequest
	}
	status, k, err := c.btcMReader(ctx, w)
	if err != nil {
		return nil, err
	}
	defer k.Clear()
	if !status.Ready || status.Instance != a.instance || status.Rules.MProfile != s.Profile() {
		return nil, indexapi.ErrInstance
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil || hex.EncodeToString(script) != a.owner {
		return nil, indexapi.ErrRequest
	}
	return a.jointOffer(ctx, s, k, rows)
}

// Both account chains authorize their own host transactions. The private
// offer depends only on this account's domain, reference and chosen assets.
func (a *BTCMAccount) jointOffer(ctx context.Context, s *m.SnapshotSystem, k *PersonalKeys, rows []BTCJointAmount) (*BTCJointOffer, error) {
	pos, err := a.jointAssets(rows)
	if err != nil {
		return nil, err
	}
	items, err := jointAmounts(rows, pos)
	if err != nil {
		return nil, err
	}
	ids := make(map[int]string)
	for id, i := range pos {
		ids[i] = id
	}
	for _, item := range items {
		left, err := a.Spendable(ids[item.Index])
		if err != nil {
			return nil, err
		}
		if left.Cmp(item.Amount) < 0 {
			return nil, ErrBTCAccountPreflight
		}
	}
	owner, err := planIdentity(a.owner)
	if err != nil {
		return nil, err
	}
	v := a.scan.view
	assembler, err := a.sys.Assembler(v)
	if err != nil {
		return nil, err
	}
	verifier, err := s.PlanSpendVerifier(v, [32]byte{})
	if err != nil {
		return nil, err
	}
	offer := &BTCJointOffer{row: account.JointRow{Owner: a.owner, View: a.state.View, Count: uint32(len(items))},
		positions: pos, ref: a.ProofRef(), instance: a.instance, height: a.refBlock.Height, assembler: assembler, verifier: verifier}
	req := m.Request{Domain: v.Domain, StateRef: v.Ref, From: owner, To: owner, SenderView: a.state.View, RecipientView: a.state.View}
	for _, item := range items {
		id := ids[item.Index]
		if a.prepared == nil || a.prepared.ticker != a.scan.holding(id).asset.Terms.Ticker || a.prepared.mode != account.SendM {
			if err := a.PrepareIncome(ctx, account.SendM, id); err != nil {
				return nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		once := a.prepared
		a.prepared = nil
		p, err := once.pay(v, req, a.scan.holding(id).debit, k.ViewSecret, item.Index, item.Amount)
		if err != nil {
			return nil, err
		}
		part, err := v.JointPart(req, p, k.ViewSecret)
		if err != nil {
			return nil, err
		}
		offer.parts = append(offer.parts, part)
	}
	return offer, nil
}

func (r BTCJointRequest) assemble(offers []*BTCJointOffer, outputs [][]BTCJointAmount) (account.MIntent, error) {
	var z account.MIntent
	var j account.JointTransfer
	var parts []m.JointPart
	var receipts []m.JointItem
	if len(offers) == 0 || offers[0] == nil || len(outputs) != len(r.Recipients) {
		return z, indexapi.ErrRequest
	}
	first := offers[0]
	positions := make(map[string]int)
	vin := 0
	for _, f := range r.Funding {
		if f.Count > 0 {
			if len(offers) == 0 || offers[0] == nil {
				return z, indexapi.ErrRequest
			}
			p := offers[0]
			offers = offers[1:]
			if p.instance != first.instance || p.ref != first.ref || p.height != first.height ||
				p.verifier == nil || p.verifier.Profile() != first.verifier.Profile() {
				return z, indexapi.ErrInstance
			}
			row := p.row
			out, err := btcAccountRecipient(f.Address, &chaincfg.RegressionNetParams)
			if err != nil || row.Count != f.Count || hex.EncodeToString(out.PkScript) != row.Owner {
				return z, indexapi.ErrRequest
			}
			row.Index = uint32(vin)
			j.Payers = append(j.Payers, row)
			parts = append(parts, p.parts...)
			for id, pos := range p.positions {
				if i, ok := positions[id]; ok && i != pos {
					return z, indexapi.ErrChanged
				}
				positions[id] = pos
			}
		}
		vin += len(f.Inputs)
	}
	if len(offers) != 0 {
		return z, indexapi.ErrRequest
	}
	for i, inv := range r.Recipients {
		owner, _, err := inv.destination()
		if err != nil {
			return z, err
		}
		items, err := jointAmounts(outputs[i], positions)
		if err != nil || inv.Count == 0 || len(items) != int(inv.Count) {
			return z, indexapi.ErrRequest
		}
		receipts = append(receipts, items...)
		j.Recipients = append(j.Recipients, account.JointRow{Owner: owner, Index: uint32(i),
			View: inv.View, Count: inv.Count})
	}
	return first.assembler.Assemble(j, parts, receipts)
}
