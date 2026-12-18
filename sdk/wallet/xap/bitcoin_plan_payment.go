//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"errors"
	"math/big"
	"sort"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// BTCMAccount is a local recovery at one canonical branch. The public
// State is only a viewing-key binding. Each deployment owns its own debit.
type BTCMAccount struct {
	instance, owner string
	state           account.MState
	sys             *m.RunSystem
	scan            planScan
	registry        []account.Asset // public order verified during this import
	refBlock        indexapi.TransactionBlock
	refWindow       chainview.Window
	prepared        *btcPreparedIncome
}

type btcPreparedIncome struct {
	mode   account.MMode
	ticker string
	pay    func(m.RunView, m.Request, m.RunDebit, [32]byte, int, *big.Int) (m.RunPayment, error)
}

// ProofRef identifies the certified block selected for proving. State().Ref
// is the transaction that last updated this address's viewing-key binding.
func (a *BTCMAccount) ProofRef() string { return indexapi.Hex(a.scan.view.Ref) }

// ProofPosition returns the selected canonical BTC block and the first
// confirmed native window covering its end. Both come from local replay.
func (a *BTCMAccount) ProofPosition() (indexapi.TransactionBlock, chainview.Window) {
	return a.refBlock, a.refWindow
}

func (a *BTCMAccount) Balance(name string) *big.Int {
	if b := a.scan.holding(name); b != nil {
		return b.balance()
	}
	return new(big.Int)
}

// Spendable is the amount covered by the selected reference after all
// confirmed debits. A later, uncovered credit is visible in Balance only.
// An uncovered debit prevents any new payment of the affected asset.
func (a *BTCMAccount) Spendable(name string) (*big.Int, error) {
	if a == nil || a.sys == nil {
		return nil, indexapi.ErrNotReady
	}
	b := a.scan.holding(name)
	if b == nil {
		return nil, indexapi.ErrNotFound
	}
	rows, err := b.forProof()
	if err != nil {
		return nil, err
	}
	left := b.remaining(rows)
	if left.Sign() < 0 {
		return nil, errPlanRows
	}
	if left.Sign() == 0 && (len(rows) < len(b.receipts) || b.immature != nil) {
		return nil, indexapi.ErrNotReady
	}
	return left, nil
}

// BTCMHolding is a local display value. A nil Spendable means the
// selected root does not cover the necessary credits or latest debit.
type BTCMHolding struct {
	DeployID, Ticker   string
	Precision          uint8
	Balance, Spendable *big.Int
	Immature           *big.Int // included in Balance, nil when no mint is waiting
}

// Holdings enumerates nonzero recovered balances without asking the
// endpoint for any private asset, or changing the selected proof.
func (a *BTCMAccount) Holdings() ([]BTCMHolding, error) {
	if a == nil || a.sys == nil {
		return nil, indexapi.ErrNotReady
	}
	rows := make([]BTCMHolding, 0, len(a.scan.byTicker))
	for id, b := range a.scan.byTicker {
		n := b.balance()
		if b.asset.Terms.Ticker != id || !validAccountAmount(n) {
			return nil, errPlanRows
		}
		if n.Sign() == 0 {
			continue
		}
		spendable, err := a.Spendable(id)
		if err != nil && !errors.Is(err, indexapi.ErrNotReady) {
			return nil, err
		}
		row := BTCMHolding{DeployID: b.asset.TxID, Ticker: b.asset.Terms.Ticker,
			Precision: b.asset.Terms.Precision, Balance: n, Spendable: spendable}
		if b.immature != nil {
			row.Immature = new(big.Int).Set(b.immature)
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Ticker < rows[j].Ticker })
	return rows, nil
}

// PrepareIncome runs before selecting an amount, recipient or funding.
// This local regtest prover is used serially. It retains at most one final
// preparation per recovered account and no copy of the HD viewing secret.
func (a *BTCMAccount) PrepareIncome(ctx context.Context, mode account.MMode, name string) error {
	if a == nil || ctx == nil || a.sys == nil || (mode != account.SendM && mode != account.ToT) {
		return indexapi.ErrRequest
	}
	left, err := a.Spendable(name)
	if err != nil {
		return err
	}
	if left.Sign() == 0 {
		return ErrBTCAccountPreflight
	}
	owner, err := planIdentity(a.owner)
	if err != nil {
		return err
	}
	b := a.scan.holding(name)
	rows := b.receipts[:b.covered:b.covered]
	a.prepared = nil
	v := a.scan.view
	pay, err := a.sys.PreparePlan(ctx, v, owner, rows, mode == account.ToT)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.prepared = &btcPreparedIncome{mode: mode, ticker: b.asset.Terms.Ticker, pay: pay}
	return nil
}

// Only public data accompanies the draft. The current branch, bindings and
// unused marker are checked again by the online signer.
type btcPlanGuard struct {
	*m.PlanVerifier
	height uint64
	ref    string
	marker [32]byte
	asset  *account.Asset
}

func (a *BTCMAccount) proveBTCM(ctx context.Context, sys *m.SnapshotSystem, k *PersonalKeys,
	st account.MStatement, r BTCMRequest) (account.MIntent, account.MVerifier, error) {
	var z account.MIntent
	if sys.PlanSystem() != a.sys || a.sys == nil || a.state.Ref == "" {
		return z, nil, indexapi.ErrInstance
	}
	b := a.scan.holding(mSelection(r.Ticker, r.DeployID))
	ready := a.prepared
	if ready == nil || b == nil || ready.mode != r.Mode || ready.ticker != b.asset.Terms.Ticker {
		return z, nil, indexapi.ErrNotReady
	}
	rows, err := b.forProof()
	if err != nil {
		return z, nil, err
	}
	if b.remaining(rows).Cmp(r.Amount) < 0 {
		// Don't consume a one-use proof if only the live tail would
		// cover this amount. A smaller covered payment remains valid.
		if (len(rows) < len(b.receipts) || b.immature != nil) && b.balance().Cmp(r.Amount) >= 0 {
			return z, nil, indexapi.ErrNotReady
		}
		return z, nil, ErrBTCAccountPreflight
	}
	i := st.Intent
	from, err := planIdentity(i.From)
	if err != nil {
		return z, nil, err
	}
	to, err := planIdentity(i.To)
	if err != nil {
		return z, nil, err
	}
	if err := ctx.Err(); err != nil {
		return z, nil, err
	}
	v := a.scan.view
	req := m.Request{Domain: v.Domain, StateRef: v.Ref, From: from, To: to, SenderView: i.Sender, RecipientView: i.Recipient}
	i.Count = 1
	v.BindNative(i)
	pos := rows[0].Note.AssetIndex
	a.prepared = nil
	p, err := ready.pay(v, req, b.debit, k.ViewSecret, pos, r.Amount)
	if err != nil {
		return z, nil, err
	}
	if err := ctx.Err(); err != nil {
		return z, nil, err
	}
	verifier, err := sys.PlanSpendVerifier(v, p.NF)
	if err != nil {
		return z, nil, err
	}
	i.RootAt, i.Ref = v.ReferenceHeight(), indexapi.Hex(v.Ref)
	i.Delta, i.Cipher = p.Delta, p.Cipher
	i.Proof = p.PaymentProof()
	guard := &btcPlanGuard{PlanVerifier: verifier, height: a.refBlock.Height, ref: i.Ref, marker: p.NF}
	if i.Mode == account.ToT {
		i.Index, i.Amount = uint32(pos), new(big.Int).Set(r.Amount)
		asset := b.asset
		guard.asset = &asset
	}
	st.Intent = i
	if err := verifier.VerifyM(st, nil); err != nil {
		return z, nil, err
	}
	return i, guard, nil
}

// An older reference stays usable when an unrelated event was appended.
// Do not disclose a proposed marker to the service. Inspect confirmed
// effects since this locally reconstructed block instead.
func (g *btcPlanGuard) checkBTCPlan(ctx context.Context, c *IndexClient, s indexapi.AccountStatus,
	i account.MIntent, prior *indexapi.View) (*account.MView, indexapi.FeeRangeRequest, error) {
	var zero indexapi.FeeRangeRequest
	if i.RootAt != g.height || i.Ref != g.ref || i.InvalidRecipient || !i.ValidShape() || i.Joint == nil && i.Count != 1 ||
		(i.Mode == account.ToT) != (g.asset != nil) || s.Rules.MProfile != g.Profile() ||
		s.Head.Height < 0 || g.height > uint64(s.Head.Height) {
		return nil, zero, ErrBTCAccountPreflight
	}
	pin, err := c.pinBTCPlan(ctx, s)
	if err != nil {
		return nil, zero, err
	}
	var signedAt indexapi.Frontier
	if prior != nil {
		var ok bool
		signedAt, ok = prior.Tip(s.Chain)
		if !ok || prior.Instance != s.Instance || prior.ReplayEpoch != pin.ExpectedView.ReplayEpoch ||
			signedAt.Height < int64(g.height) || signedAt.Height >= s.Head.Height {
			return nil, zero, indexapi.ErrChanged
		}
	}
	q := indexapi.PlanRead{ReplayEpoch: pin.ExpectedView.ReplayEpoch, Height: g.height, Limit: indexapi.MaxItems, MarkersOnly: true}
	markers := map[string]bool{indexapi.Hex(g.marker): true}
	if i.Joint != nil {
		ids, err := m.JointMarkers(i)
		if err != nil {
			return nil, zero, err
		}
		clear(markers)
		for _, id := range ids {
			markers[indexapi.Hex(id)] = true
		}
	}
	err = c.walkBTCPlan(ctx, s, q, func(block indexapi.PlanBlock) error {
		if prior != nil && block.Point.Height == signedAt.Height && block.Point != signedAt {
			return indexapi.ErrChanged
		}
		if uint64(block.Point.Height) == g.height {
			if block.Ref != g.ref {
				return indexapi.ErrChanged
			}
			return nil
		}
		for _, used := range block.Markers {
			if markers[used] {
				return ErrBTCAccountPreflight
			}
		}
		return nil
	})
	if err != nil {
		return nil, zero, err
	}
	mv := &account.MView{Verifier: g, Reference: account.MState{Ref: g.ref}}
	if j := i.Joint; j != nil {
		mv.Bindings = make(map[string]account.MState)
		mv.ExportOK = s.ValidMExport(i)
		for _, rows := range i.LocalRows() {
			for _, row := range rows {
				if _, ok := mv.Bindings[row.Owner]; ok {
					continue
				}
				st, err := c.accountMState(ctx, s, row.Owner)
				if err != nil {
					return nil, zero, err
				}
				mv.Bindings[row.Owner] = st
			}
		}
		return mv, pin, nil
	}
	mv.Source, err = c.accountMState(ctx, s, i.From)
	if err != nil {
		return nil, zero, err
	}
	if g.asset != nil {
		mv.Registry = []account.Asset{*g.asset}
	} else if i.ForeignM() {
		mv.ExportOK = s.ValidMExport(i)
	} else {
		mv.Target, err = c.accountMState(ctx, s, i.To)
		if err != nil {
			return nil, zero, err
		}
	}
	return mv, pin, nil
}
