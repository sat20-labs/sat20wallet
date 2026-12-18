//go:build xap_plan_chain && xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"slices"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// ETHJointRecipient verifies the complete ETH route before a payer signs.
// No BTC dust or pre-existing recipient UTXO is required.
func ETHJointRecipient(s indexapi.AccountStatus, v ETHMInvoice, count uint32) (BTCJointRecipient, error) {
	var z BTCJointRecipient
	domain, err := accounteth.HistoryDomain(s.Instance, s.Rules.ETHGenesis)
	if err != nil || !s.Rules.Enabled[accounteth.Chain] {
		return z, indexapi.ErrInstance
	}
	x := s.Rules.Bitcoin
	x.Chain = accounteth.Chain
	if count == 0 || accounteth.CheckInvoice(x, domain, v.Address, v.View, v.Signature) != nil {
		return z, indexapi.ErrRequest
	}
	return BTCJointRecipient{BTCMInvoice: BTCMInvoice{View: v.View, Signature: bytes.Clone(v.Signature)}, Count: count, route: account.ETHRoute(domain, v.Address)}, nil
}

// PrepareBTCMExport consumes one prepared SendM proof. The signed invoice
// is the destination. There is no BTC recipient output or target UTXO.
func (c *IndexClient) PrepareBTCMExport(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem,
	r BTCMRequest, to ETHMInvoice) (BTCAccountRequest, error) {
	if r.Mode != account.SendM || r.Recipient.Address != "" || len(r.Recipient.Signature) != 0 || r.Recipient.View != ([32]byte{}) {
		return BTCAccountRequest{}, indexapi.ErrRequest
	}
	r.Recipient = BTCMInvoice{View: to.View, Signature: bytes.Clone(to.Signature)}
	return c.prepareBTCM(ctx, w, sys, r, func(s indexapi.AccountStatus) (string, error) {
		domain, err := accounteth.HistoryDomain(s.Instance, s.Rules.ETHGenesis)
		if err != nil || !s.Rules.Enabled[accounteth.Chain] {
			return "", indexapi.ErrInstance
		}
		x := s.Rules.Bitcoin
		x.Chain = accounteth.Chain
		if err := accounteth.CheckInvoice(x, domain, to.Address, to.View, r.Recipient.Signature); err != nil {
			return "", err
		}
		return account.ETHRoute(domain, to.Address), nil
	})
}

// The source proof and ciphertext use BTC's domain and the full route.
// The leaf used for the next spend uses ETH's domain and actual EOA.
// The same commitment is carried through both operations.
func (c *IndexClient) receiveBTCM(ctx context.Context, h *chainview.History, a *ETHMAccount, r *btcPlanReplay,
	k *PersonalKeys, receipt indexapi.PlanReceipt, eligible bool) (bool, error) {
	if receipt.Source == "" {
		item, err := c.incomeFromNative(ctx, nativeIncomeView(r.status, h, a.heads), r, receipt)
		if err != nil {
			return false, err
		}
		window, err := h.At(r.status.Chain, receipt.Native)
		if err != nil {
			return false, err
		}
		prefix := 0
		for prefix < len(r.assets) && r.assets[prefix].Height <= window.Tip() {
			prefix++
		}
		mine, err := r.receive(item, prefix, k, eligible)
		if err == nil {
			a.bindings[item.owner] = account.MState{Ref: receipt.TxID, View: item.event.Result.Private.Statement.Intent.Recipient}
		}
		return mine, err
	}
	src, err := c.confirmedExport(ctx, r.status, h, a.heads, receipt.Source)
	if err != nil {
		return false, err
	}
	e := src.Event
	if e.Result.Private == nil || !slices.Contains(src.Receipts, receipt) {
		return false, errPlanRows
	}
	i := e.Result.Private.Statement.Intent
	delivery, found := i.Delivery(receipt.Index)
	domain, id, ok := delivery.ETHRoute()
	if !found || !ok || domain != r.ledger.Domain || !r.status.ValidMExport(i) {
		return false, errPlanRows
	}
	owner := hex.EncodeToString(id[:])
	prefix := 0
	for prefix < len(r.assets) && r.assets[prefix].Height <= uint64(e.Block.Height) {
		prefix++
	}
	source, err := indexapi.ParseID(r.status.Instance)
	if err != nil {
		return false, err
	}
	mine, err := r.receive(planIncome{event: e, owner: owner, domain: source, ethAt: receipt.ETHAt, delivery: delivery}, prefix, k, eligible)
	if err == nil {
		a.bindings[owner] = account.MState{Ref: e.TxID, View: delivery.View}
	}
	return mine, err
}

// Cross-check all arrived items by destination, independently of the
// global history cursor. Unregistered and future entries confer no funds.
func (c *IndexClient) checkETHMDeposits(ctx context.Context, a *ETHMAccount, seen map[indexapi.BTCDepositRef]indexapi.PlanReceipt) error {
	owner, err := indexapi.ETHOwner(a.local.owner)
	if err != nil {
		return err
	}
	var after *BTCDepositCursor
	for {
		p, err := c.ETHMDeposits(ctx, owner, after, indexapi.MaxItems)
		if err != nil {
			return err
		}
		if p.Heads != a.heads {
			return indexapi.ErrChanged
		}
		for _, row := range p.Rows {
			if row.Ethereum == nil {
				continue
			}
			ref := indexapi.BTCDepositRef{Source: row.Event.TxID, Index: row.Index}
			if row.Registration == nil || seen[ref] != *row.Registration {
				return errPlanRows
			}
			delete(seen, ref)
		}
		if p.Next == nil {
			break
		}
		after = p.Next
	}
	if len(seen) != 0 {
		return errPlanRows
	}
	return ctx.Err()
}

func (c *IndexClient) verifyETHMDeposit(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest, d *ETHMDisclosure) error {
	h, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return err
	}
	item := d.Item
	if item.FromNative {
		if d.Genesis != heads.Genesis {
			return indexapi.ErrChanged
		}
		return c.verifyNativeIncome(ctx, nativeIncomeView(s, h, heads), hex.EncodeToString(d.Owner[:]), item, d.Blind)
	}
	src, err := c.confirmedExport(ctx, s, h, heads, item.TxID)
	if err != nil {
		return err
	}
	if heads.Genesis != d.Genesis || !item.Incoming || item.MatureAt != 0 || item.ETHAt > heads.Ethereum.Height ||
		src.Event.Block != item.Block || src.Event.Position != item.Position || src.Event.Result.Private == nil {
		return indexapi.ErrChanged
	}
	i := src.Event.Result.Private.Statement.Intent
	delivery, receipt, ok := disclosedRow(i, src.Receipts, hex.EncodeToString(d.Owner[:]), item.Ordinal)
	if !ok || item.Mode != i.Mode {
		return indexapi.ErrRequest
	}
	if receipt.ETHAt != item.ETHAt {
		return indexapi.ErrChanged
	}
	if err := c.checkMReceipt(ctx, q, heads, receipt, true); err != nil {
		return err
	}
	assets, err := c.publicMRegistry(ctx, s, heads)
	if err != nil {
		return err
	}
	pos := btcMDeployment(assets, item.DeployID)
	if pos < 0 || assets[pos].Height > uint64(item.Block.Height) || assets[pos].Terms.Ticker != item.Ticker || assets[pos].Terms.Precision != item.Precision {
		return indexapi.ErrRequest
	}
	book, err := m.NewSnapshotBook(s.Rules.Bitcoin, assets)
	if err != nil {
		return err
	}
	note := m.Recovered{AssetIndex: pos, Amount: item.Amount, Blind: new(big.Int).SetBytes(d.Blind[:])}
	return book.CheckPlanItem(i, item.selector(delivery.Owner), note)
}

// Resolve an owner's signed ordinal before consulting the registrations.
// An unregistered earlier row cannot borrow the arrival of a later one.
func disclosedRow(i account.MIntent, receipts []indexapi.PlanReceipt, owner string, ordinal uint32) (account.MDelivery, indexapi.PlanReceipt, bool) {
	_, rows := i.MExports()
	for n, d := range rows {
		if ordinal < d.First || ordinal-d.First >= uint32(len(d.Data)/64) {
			continue
		}
		if script, ok := d.BTCRoute(); ok {
			if hex.EncodeToString(script) != owner {
				continue
			}
		} else if _, id, ok := d.ETHRoute(); !ok || hex.EncodeToString(id[:]) != owner {
			continue
		}
		for _, receipt := range receipts {
			if receipt.Index == uint32(n) {
				return d, receipt, true
			}
		}
		break
	}
	return account.MDelivery{}, indexapi.PlanReceipt{}, false
}
