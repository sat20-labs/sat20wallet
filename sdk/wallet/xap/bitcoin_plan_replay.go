//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"math/big"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/wire"
)

var errPlanRefMissing = errors.New("missing authenticated block for a payment reference")
var errPlanRows = errors.New("address history differs from confirmed actions")

type planBalance struct {
	asset     account.Asset
	receipts  []m.PlanReceipt
	debit     m.RunDebit
	covered   int
	waitDebit bool
	immature  *big.Int
}

func (b *planBalance) balance() *big.Int {
	n := b.available()
	if b.immature != nil {
		n.Add(n, b.immature)
	}
	return n
}

func (b *planBalance) available() *big.Int {
	return b.remaining(b.receipts)
}

func (b *planBalance) remaining(rows []m.PlanReceipt) *big.Int {
	q := new(big.Int)
	for _, r := range rows {
		q.Add(q, r.Note.Amount)
	}
	return q.Sub(q, b.debit.Total())
}

func (b *planBalance) forProof() ([]m.PlanReceipt, error) {
	if b == nil || b.waitDebit || b.covered == 0 {
		return nil, indexapi.ErrNotReady
	}
	return b.receipts[:b.covered:b.covered], nil
}

type planScan struct {
	view, lastOwned m.RunView
	byTicker        map[string]*planBalance
	// A second index into the same rows for source lookups and disclosures.
	byDeployment map[string]*planBalance
}

// A replay is local to one pinned read. Discard it on any error. Keep the
// spending key and viewing secret out of both the replay and the result.
// Rebuild foreign leaves in target block order even for accounts that
// cannot decrypt them. The event and proof domain belong to the source.
type planIncome struct {
	delivery     account.MDelivery
	fromNative   *nativeIncome
	event        indexapi.AccountEvent
	owner        string
	domain       [32]byte
	btcAt, ethAt uint64
}

type btcPlanReplay struct {
	arrivals   map[uint64][]planIncome
	status     indexapi.AccountStatus
	execution  envelope.Context // BTC registry, chain-specific payment transcript
	owner      string
	viewKey    [32]byte
	sys        *m.RunSystem
	conversion *m.SnapshotSystem
	book       *m.SnapshotBook
	assets     []account.Asset
	next       int
	ledger     m.RunLedger
	last       account.MState
	through    int64
	result     planScan
	report     *BTCMStatement
	pick       *btcMSelection
	selected   m.RunView // nonzero only after the requested block end was verified
	issued     map[uint32]*big.Int
	due        map[uint64][]planMintCredit
}

// All successful batches contribute to the public tree in original order.
// Only the beneficiary has an opening. The mint is displayed at inclusion.
type planMintCredit struct {
	target, delta [32]byte
	local         *planBalance
	note          m.Recovered
}

func newBTCPlanReplay(s indexapi.AccountStatus, owner string, keys *PersonalKeys, assets []account.Asset,
	sys *m.RunSystem, conversion *m.SnapshotSystem) (*btcPlanReplay, error) {
	if !s.Ready || s.Head.Height < 0 || len(assets) == 0 {
		return nil, indexapi.ErrNotReady
	}
	net := &chaincfg.RegressionNetParams
	if sys == nil || conversion == nil || keys == nil || owner == "" || keys.Universe != s.Rules.Bitcoin.Universe ||
		s.Genesis != net.GenesisHash.String() || s.Chain != s.Rules.Bitcoin.Chain ||
		checkBTCAccountNetwork(net, s.Rules.Bitcoin) != nil || s.Rules.MProfile != conversion.Profile() {
		return nil, indexapi.ErrInstance
	}
	if conversion.PlanSystem() != sys {
		return nil, indexapi.ErrInstance
	}
	domain, err := indexapi.ParseID(s.Instance)
	if err != nil {
		return nil, err
	}
	view, err := encryption.PublicKey(encryption.EdwardsPoseidon2V0, keys.ViewSecret)
	if err != nil {
		return nil, err
	}
	book, err := m.NewSnapshotBook(s.Rules.Bitcoin, assets)
	if err != nil {
		return nil, err
	}
	return &btcPlanReplay{
		status: s, execution: s.Rules.Bitcoin, owner: owner, viewKey: view, sys: sys, conversion: conversion, book: book,
		assets: assets, through: -1,
		ledger: m.RunLedger{Domain: domain, Bindings: make(m.RunBindings)},
		result: planScan{byTicker: make(map[string]*planBalance), byDeployment: make(map[string]*planBalance)},
	}, nil
}

func (r *btcPlanReplay) register(ctx context.Context, h uint64) error {
	for r.next < len(r.assets) && r.assets[r.next].Height <= h {
		if err := ctx.Err(); err != nil {
			return err
		}
		a := r.assets[r.next]
		if a.Height < r.status.StartHeight || r.next > 0 && a.Height < r.assets[r.next-1].Height {
			return indexapi.ErrRequest
		}
		// Start at the deployment, so even an entirely missing series of
		// MINT events is checked against the head's cumulative issuance.
		if a.Terms.MintOutputTier() == wire.TierAssetHidden {
			if !account.MintM.IsMint() || !validAccountAmount(a.Issued) {
				return errPlanRows
			}
			if r.issued == nil {
				r.issued = make(map[uint32]*big.Int)
				r.due = make(map[uint64][]planMintCredit)
			}
			r.issued[uint32(r.next)] = new(big.Int)
		}
		r.next++
	}
	return nil
}

// Apply a chain's due mint receipts before any action at that height.
// The shared queue is private to one replay and never crosses chains.
func (r *btcPlanReplay) matureIncome(ctx context.Context, h uint64, eligible bool) (bool, error) {
	owned := false
	for _, pending := range r.due[h] {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		pos, err := r.ledger.Credit(pending.target, pending.delta)
		if err != nil {
			return false, err
		}
		if b := pending.local; b != nil {
			if b.immature == nil || b.immature.Cmp(pending.note.Amount) < 0 {
				return false, errPlanRows
			}
			if b.immature.Sub(b.immature, pending.note.Amount).Sign() == 0 {
				b.immature = nil
			}
			b.addReceipt(m.PlanReceipt{Position: pos, Note: pending.note}, eligible)
			owned = true
		}
	}
	delete(r.due, h)
	return owned, nil
}

// Replay the entire block before deriving any reusable view. A live tail
// still advances local debit state even while certification is unavailable.
func (r *btcPlanReplay) block(ctx context.Context, point indexapi.Frontier, rows []indexapi.AccountEvent,
	coverage *m.RunCoverage, keys *PersonalKeys) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h := point.Height
	if h <= r.through || point.Validate() != nil || uint64(h) < r.status.StartHeight ||
		h > r.status.Head.Height || h == r.status.Head.Height && point != r.status.Head {
		return indexapi.ErrChanged
	}
	if err := r.register(ctx, uint64(h)); err != nil {
		return err
	}
	// Continue certifying later references and checking all later debits.
	// Only credits and debit witnesses through the selected block can be
	// used to make a proof against that block.
	eligible := coverage != nil && r.selected.Ref == ([32]byte{})
	owned, err := r.matureIncome(ctx, uint64(h), eligible)
	if err != nil {
		return err
	}
	for j, e := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.Block != point || j > 0 && e.Position <= rows[j-1].Position {
			return indexapi.ErrChanged
		}
		if e.Result.Private == nil {
			continue
		}
		if err := r.payment(e, eligible, keys); err != nil {
			return err
		}
		if state := e.Result.Private.State(r.owner); state != nil {
			if state.View != r.viewKey || state.Ref != e.TxID {
				return errPlanRows
			}
			r.last, owned = *state, true
		}
	}
	for _, a := range r.arrivals[uint64(h)] {
		if err := ctx.Err(); err != nil {
			return err
		}
		mine, err := r.receive(a, r.next, keys, eligible)
		if err != nil {
			return err
		}
		if mine {
			r.last, owned = account.MState{Ref: a.event.TxID, View: a.delivery.View}, true
		}
	}
	r.through = h
	if coverage == nil || r.next == 0 {
		return nil
	}
	if coverage.Height != uint64(h) || indexapi.Hex(coverage.Block) != point.Hash {
		return indexapi.ErrChanged
	}
	registry, err := r.book.PlanRegistry(uint64(r.next))
	if err != nil {
		return err
	}
	v, err := r.ledger.Certify(*coverage, registry)
	if err != nil {
		return err
	}
	r.result.view = v
	if owned {
		r.result.lastOwned = v
	}
	return nil
}

func (r *btcPlanReplay) finish(binding account.MState) (planScan, error) {
	if r.through != r.status.Head.Height || r.next != len(r.assets) || r.last != binding {
		return planScan{}, errPlanRows
	}
	if r.result.view.Ref == ([32]byte{}) {
		return planScan{}, indexapi.ErrNotReady
	}
	for pos, issued := range r.issued {
		if issued.Cmp(r.assets[pos].Issued) != 0 {
			return planScan{}, errPlanRows
		}
	}
	return r.result, nil
}

func (s *planScan) holding(id string) *planBalance {
	if len(id) == 64 {
		return s.byDeployment[id]
	}
	return s.byTicker[id]
}

func (r *btcPlanReplay) balance(pos int) (*planBalance, error) {
	if pos < 0 || pos >= r.next {
		return nil, indexapi.ErrRequest
	}
	a := r.assets[pos]
	name := a.Terms.Ticker
	b := r.result.byTicker[name]
	if b == nil {
		b = &planBalance{asset: a}
		r.result.byTicker[name] = b
		r.result.byDeployment[a.TxID] = b
	} else if b.asset.TxID != a.TxID {
		// A single verified registry cannot contain two active terms.
		return nil, errPlanRows
	}
	return b, nil
}

func planIdentity(raw string) ([32]byte, error) {
	script, err := hex.DecodeString(raw)
	if err != nil || len(script) == 0 || hex.EncodeToString(script) != raw {
		return [32]byte{}, indexapi.ErrRequest
	}
	return sha256.Sum256(script), nil
}

// Verify the exact public side as well as the private effect. A fee-only
// sponsor has a public charge, never a local M credit or debit by default.
func (r *btcPlanReplay) checkEvent(e indexapi.AccountEvent, pos int) error {
	p := e.Result.Private
	st := p.Statement
	i := st.Intent
	if _, err := indexapi.ParseID(e.TxID); err != nil || !e.Result.Accepted() ||
		e.Operation != envelope.Transfer && e.Operation != envelope.Mint || (e.Operation == envelope.Mint) != i.Mode.IsMint() ||
		st.Context != r.execution || st.Reference != (account.MState{}) || !validAccountAmount(st.Fee) ||
		!validAccountAmount(e.Result.Minimum) || e.Result.Minimum.Sign() == 0 || st.Fee.Cmp(e.Result.Minimum) < 0 ||
		e.Result.Fee == nil || st.Fee.Cmp(e.Result.Fee) != 0 || e.FeePayer == "" || len(e.Result.Outcomes) != 1 ||
		(e.Result.Registration != nil) != i.Mode.IsMint() || e.Result.GasNonce != nil ||
		e.FeePayer != st.FeePayer || i.InvalidRecipient || !i.ValidShape() || (p.Credit != nil) != i.LocalCredit() ||
		(p.Debit != nil) != (!i.Mode.CreditOnly() && i.Joint == nil) || i.Joint == nil && p.JointRef != "" || i.Joint != nil && p.JointRef != e.TxID || p.Credit != nil && *p.Credit != (account.MState{Ref: e.TxID, View: i.Recipient}) ||
		p.Debit != nil && *p.Debit != (account.MState{Ref: e.TxID, View: i.Sender}) {
		return errPlanRows
	}
	changes := e.Result.Changes
	if len(changes) == 0 || changes[0].Owner != e.FeePayer || changes[0].DeployID != r.status.Rules.GasTxID ||
		changes[0].Delta == nil || new(big.Int).Neg(changes[0].Delta).Cmp(st.Fee) != 0 {
		return errPlanRows
	}
	if i.Mode == account.SendM || i.Joint != nil {
		if i.ForeignM() && !r.status.ValidMExport(i) || len(changes) != 1 || e.Result.Outcomes[0].Ticker != "" {
			return errPlanRows
		}
		return nil
	}
	if pos < 0 || pos >= r.next || i.Amount.Sign() <= 0 ||
		e.Result.Outcomes[0].Ticker != r.assets[pos].Terms.Ticker {
		return errPlanRows
	}
	if i.Mode.IsMint() {
		a := r.assets[pos]
		if len(changes) != 1 || i.From != e.FeePayer || a.Terms.MintAmount == nil || a.Terms.MintAmount.Cmp(i.Amount) != 0 {
			return errPlanRows
		}
		prior := r.issued[uint32(pos)]
		if prior == nil {
			return errPlanRows
		}
		a.Issued = new(big.Int).Add(prior, i.Amount)
		if !reflect.DeepEqual(a, *e.Result.Registration) {
			return errPlanRows
		}
		r.issued[uint32(pos)] = a.Issued
		return nil
	}
	if len(changes) != 2 {
		return errPlanRows
	}
	who, q := i.To, i.Amount
	if i.Mode == account.ToM {
		who, q = i.From, new(big.Int).Neg(i.Amount)
	}
	if changes[1].Owner != who || changes[1].DeployID != r.assets[i.Index].TxID ||
		changes[1].Delta == nil || changes[1].Delta.Cmp(q) != 0 {
		return errPlanRows
	}
	return nil
}

func (r *btcPlanReplay) payment(e indexapi.AccountEvent, covered bool, keys *PersonalKeys) error {
	i := e.Result.Private.Statement.Intent
	pos, book := int(i.Index), r.book
	if i.Mode.IsMint() {
		pos = e.Result.MintPosition(r.assets[:r.next])
		if pos < 0 {
			return errPlanRows
		}
		var err error
		book, err = m.NewSnapshotBook(r.status.Rules.Bitcoin, r.assets[pos:pos+1])
		if err != nil {
			return err
		}
	}
	if err := r.applyPayment(e, covered, keys, book, pos); err != nil {
		return err
	}
	if r.pick != nil && r.pick.item.TxID == e.TxID {
		return r.capture(e, keys, book, pos)
	}
	return nil
}

func (r *btcPlanReplay) applyPayment(e indexapi.AccountEvent, covered bool, keys *PersonalKeys, book *m.SnapshotBook, pos int) error {
	if err := r.checkEvent(e, pos); err != nil {
		return err
	}
	st := e.Result.Private.Statement
	i := st.Intent
	if i.Joint != nil {
		return r.jointPayment(e, covered, keys)
	}
	target, err := planIdentity(i.To)
	if err != nil {
		return err
	}
	if previous, ok := r.ledger.Bindings[target]; i.LocalCredit() && (i.Prior && !ok || ok && previous != i.Recipient) {
		return errPlanRows
	}
	incoming := i.LocalCredit() && i.To == r.owner
	var credit uint64
	var opened m.Recovered
	if i.Mode.CreditOnly() {
		if i.Count > uint64(r.next) {
			return errPlanRows
		}
		if incoming {
			opened, err = r.conversion.RecoverM(st, book, keys.ViewSecret, true)
		} else {
			err = book.VerifyPlanCredit(r.conversion, st)
		}
		if err != nil {
			return err
		}
		r.ledger.Bindings[target] = i.Recipient
		if i.Mode.IsMint() {
			depth, err := asset.MintDepth(st.Context.Chain)
			if err != nil {
				return err
			}
			at := uint64(e.Block.Height) + depth
			pending := planMintCredit{target: target, delta: i.Delta}
			if incoming {
				if opened.AssetIndex != int(i.Index) || opened.Amount.Cmp(i.Amount) != 0 {
					return errPlanRows
				}
				// The mint proof has one row. Only the local ledger needs
				// its position in the currently authenticated registry.
				opened.AssetIndex = pos
				b, err := r.balance(opened.AssetIndex)
				if err != nil {
					return err
				}
				if b.immature == nil {
					b.immature = new(big.Int)
				}
				b.immature.Add(b.immature, opened.Amount)
				pending.local, pending.note = b, opened
				if r.report != nil {
					r.movement(e, b, true, opened.Amount)
					r.report.Movements[len(r.report.Movements)-1].MatureAt = at
				}
			}
			r.due[at] = append(r.due[at], pending)
			return nil
		}
		credit, err = r.ledger.Credit(target, i.Delta)
		if err != nil {
			return err
		}
	} else {
		ref, err := indexapi.ParseID(i.Ref)
		if err != nil {
			return err
		}
		v, ok := r.ledger.PlanView(ref)
		if !ok || i.RootAt != v.ReferenceHeight() {
			return errPlanRefMissing
		}
		from, err := planIdentity(i.From)
		if err != nil {
			return err
		}
		// A self-transfer must use the existing sender binding.
		if previous, ok := r.ledger.Bindings[from]; !ok || previous != i.Sender {
			return errPlanRows
		}
		if i.LocalCredit() {
			r.ledger.Bindings[target] = i.Recipient
		}
		req := m.Request{Domain: v.Domain, StateRef: v.Ref, From: from, To: target, SenderView: i.Sender, RecipientView: i.Recipient}
		p, err := m.PlanPayment(i)
		if err != nil {
			return err
		}
		var debit uint64
		if i.ForeignM() {
			debit, err = r.ledger.ApplyExport(r.sys, req, p)
		} else {
			debit, credit, err = r.ledger.Apply(r.sys, req, p)
		}
		if err != nil {
			return err
		}
		if incoming || i.From == r.owner {
			opened, err = v.Open(req, p, keys.ViewSecret, incoming)
			if err != nil {
				return err
			}
			if i.Mode == account.ToT && (opened.AssetIndex != int(i.Index) || opened.Amount.Cmp(i.Amount) != 0) {
				return errPlanRows
			}
		}
		if i.From == r.owner {
			b, err := r.balance(opened.AssetIndex)
			if err != nil {
				return err
			}
			next, err := b.debit.Restore(v, req, p, keys.ViewSecret, debit)
			if err != nil {
				return err
			}
			if err := r.postDebit(e, b, next, covered); err != nil {
				return err
			}
		}
	}
	if incoming {
		return r.postCredit(e, m.PlanReceipt{Position: credit, Note: opened}, covered)
	}
	return nil
}

func (r *btcPlanReplay) postDebit(e indexapi.AccountEvent, b *planBalance, next m.RunDebit, covered bool) error {
	if r.report != nil {
		total := next.Total()
		r.movement(e, b, false, total.Sub(total, b.debit.Total()))
	}
	b.debit, b.waitDebit = next, !covered
	if b.available().Sign() < 0 {
		return errPlanRows
	}
	return nil
}

func (r *btcPlanReplay) receive(a planIncome, prefix int, k *PersonalKeys, eligible bool) (bool, error) {
	e, owner := a.event, a.owner
	i := e.Result.Private.Statement.Intent
	target, err := planIdentity(owner)
	if err != nil {
		return false, err
	}
	d := a.delivery
	if len(d.Data) == 0 || len(d.Data)%64 != 0 || prefix == 0 || owner == r.owner && r.viewKey != d.View {
		return false, errPlanRows
	}
	if v, ok := r.ledger.Bindings[target]; ok && v != d.View {
		return false, errPlanRows
	}
	r.next = max(r.next, prefix)
	r.ledger.Bindings[target] = d.View
	// Registration order determines leaf positions. Signed order within
	// this owner determines disclosure ordinals, even for a late sibling.
	for j := 0; j < len(d.Data); j += 64 {
		var pos uint64
		if a.fromNative != nil {
			pos, err = a.fromNative.credit(&r.ledger, target, i)
		} else {
			pos, err = r.ledger.Credit(target, [32]byte(d.Data[j:j+32]))
		}
		if err != nil {
			return false, err
		}
		if owner != r.owner {
			continue
		}
		ordinal := d.First + uint32(j/64)
		note, err := r.openIncome(a, prefix, k, ordinal)
		if err != nil {
			return false, err
		}
		if err := r.postCredit(e, m.PlanReceipt{Position: pos, Note: note}, eligible); err != nil {
			return false, err
		}
		if r.report == nil {
			continue
		}
		row := &r.report.Movements[len(r.report.Movements)-1]
		row.ETHAt, row.BTCAt, row.FromNative, row.Ordinal = a.ethAt, a.btcAt, a.fromNative != nil, ordinal
		if r.pick != nil && r.pick.item.TxID == e.TxID && r.pick.item.Ordinal == ordinal {
			if r.pick.result != nil || !reflect.DeepEqual(*row, r.pick.item) {
				return false, indexapi.ErrChanged
			}
			disclosure := &BTCMDisclosure{Instance: r.status.Instance, Owner: owner, Item: *row}
			note.Blind.FillBytes(disclosure.Blind[:])
			r.pick.result = disclosure
		}
	}
	return owner == r.owner, nil
}

func (r *btcPlanReplay) openIncome(a planIncome, prefix int, k *PersonalKeys, ordinal uint32) (m.Recovered, error) {
	if a.fromNative != nil {
		return a.fromNative.open(k, prefix)
	}
	i := a.event.Result.Private.Statement.Intent
	var err error
	var v m.RunView
	v.Domain = a.domain
	v.Ref, err = indexapi.ParseID(i.Ref)
	if err != nil {
		return m.Recovered{}, err
	}
	v.Assets, err = r.book.PlanRegistry(uint64(prefix))
	if err != nil {
		return m.Recovered{}, err
	}
	item := m.PlanItem{Owner: a.delivery.Owner, Incoming: true, Ordinal: ordinal}
	note, err := v.OpenPlanItem(i, item, k.ViewSecret)
	if err != nil {
		return m.Recovered{}, err
	}
	if note.AssetIndex < 0 || note.AssetIndex >= prefix || r.book.CheckPlanItem(i, item, note) != nil {
		return m.Recovered{}, errPlanRows
	}
	return note, nil
}

func (r *btcPlanReplay) postCredit(e indexapi.AccountEvent, note m.PlanReceipt, covered bool) error {
	b, err := r.balance(note.Note.AssetIndex)
	if err != nil {
		return err
	}
	b.addReceipt(note, covered)
	r.movement(e, b, true, note.Note.Amount)
	return nil
}

func (b *planBalance) addReceipt(note m.PlanReceipt, covered bool) {
	b.receipts = append(b.receipts, note)
	if covered {
		b.covered = len(b.receipts)
	}
}

func (r *btcPlanReplay) jointPayment(e indexapi.AccountEvent, covered bool, keys *PersonalKeys) error {
	i := e.Result.Private.Statement.Intent
	owner, err := planIdentity(r.owner)
	if err != nil {
		return err
	}
	prior := make(map[int]m.RunDebit)
	for _, row := range i.Joint.Payers {
		if row.Owner != r.owner {
			continue
		}
		for _, b := range r.result.byTicker {
			if len(b.receipts) > 0 {
				prior[b.receipts[0].Note.AssetIndex] = b.debit
			}
		}
	}
	debits, credits, err := r.ledger.ReplayJoint(r.sys, i, owner, keys.ViewSecret, prior)
	if err != nil {
		return err
	}
	// Even a self-receipt must not cover a debit in the same action.
	// ReplayJoint aggregates by deployment. Restore the signed order
	// before assigning per-owner ordinals to the local statement.
	order := slices.SortedFunc(maps.Keys(debits), func(a, b int) int {
		return cmp.Compare(debits[a].Position(), debits[b].Position())
	})
	for _, pos := range order {
		b, err := r.balance(pos)
		if err != nil {
			return err
		}
		if err := r.postDebit(e, b, debits[pos], covered); err != nil {
			return err
		}
	}
	for _, receipt := range credits {
		if err := r.postCredit(e, receipt, covered); err != nil {
			return err
		}
	}
	return nil
}
