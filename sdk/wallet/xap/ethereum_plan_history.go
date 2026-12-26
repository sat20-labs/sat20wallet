//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math/big"
	"reflect"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

type ETHHistoryPage struct {
	Heads  accounteth.Heads
	Events []indexapi.ETHEvent
	Next   *indexapi.ETHCursor
}

type ETHAccountStatus struct {
	HasExport bool
	Heads     accounteth.Heads
	Host      indexapi.ETHInclusion
	Event     *indexapi.ETHEvent
}

func validETHEvent(e indexapi.ETHEvent, h accounteth.Heads, rules account.Rules) bool {
	if !chainindex.ValidHash(e.TxID) || !chainindex.ValidHash(e.BlockHash) || e.Height < rules.ETHStart ||
		e.Height > h.Ethereum.Height || e.Height == h.Ethereum.Height && e.BlockHash != indexapi.Hex(h.Ethereum.Hash) ||
		e.Position > chainindex.MaxTxIndex || e.GasUsed == 0 {
		return false
	}
	if len(e.Additional) > 0 {
		if e.Invalid != "" || !e.Operation.IsTransfer() || len(e.Additional) >= envelope.MaxTxOutputs {
			return false
		}
		for _, owner := range e.Additional {
			if _, err := indexapi.ETHOwner(owner); err != nil {
				return false
			}
		}
	}
	r := e.Result
	if len(r.CExtras) > 0 && (r.Confidential == nil || e.Operation != envelope.Transfer) {
		return false
	}
	if r.Confidential != nil && (rules.CKey == "" || e.Invalid != "" || !r.ValidCOperation(e.Operation) || !r.ValidCFlow(rules.GasTxID, e.From)) {
		return false
	}
	if (r.HasBaskets() || len(r.Departed) > 0) && (rules.BasketKey == "" || e.Invalid != "" || r.FeeFailure != "" || !r.Accepted() || (r.Destroyed != nil) != (e.Operation == envelope.Burn) ||
		e.Operation != envelope.Transfer && e.Operation != envelope.Mint && e.Operation != envelope.Burn || r.Private != nil) {
		return false
	}
	if r.GasNonce != nil || r.Private != nil && (!account.ETHMEnabled || !r.Accepted() ||
		e.Operation != envelope.Transfer && e.Operation != envelope.Mint) {
		return false
	}
	if e.Invalid != "" {
		return r.Minimum == nil && r.Fee == nil && r.FeeFailure == "" && len(r.Changes) == 0 &&
			len(r.Outcomes) == 0 && r.Registration == nil
	}
	if e.Reverted || !validAccountAmount(r.Fee) || !validAccountAmount(r.Minimum) ||
		!e.Operation.IsTransfer() && e.Operation != envelope.Mint && e.Operation != envelope.Burn {
		return false
	}
	if _, err := indexapi.ETHOwner(e.From); err != nil {
		return false
	}
	if _, err := indexapi.ETHOwner(e.To); err != nil || e.Operation == envelope.Burn && e.From != e.To {
		return false
	}
	if r.FeeFailure != "" {
		return r.Fee.Sign() == 0 && len(r.Outcomes) == 0 && len(r.Changes) == 0 && r.Registration == nil
	}
	if r.Fee.Cmp(r.Minimum) < 0 || len(r.Outcomes) == 0 || (r.Registration != nil) != (r.Accepted() && e.Operation == envelope.Mint) {
		return false
	}
	changes := r.Changes
	if r.Fee.Sign() > 0 {
		if len(changes) == 0 || changes[0].Owner != e.From || changes[0].DeployID != rules.GasTxID ||
			changes[0].Delta == nil || changes[0].Delta.Cmp(new(big.Int).Neg(r.Fee)) != 0 {
			return false
		}
		changes = changes[1:]
	}
	if !r.Accepted() {
		return len(changes) == 0
	}
	for _, c := range changes {
		if c.Delta == nil || c.Delta.Sign() == 0 || c.Delta.BitLen() > 128 || !chainindex.ValidHash(c.DeployID) ||
			c.Delta.Sign() < 0 && c.Owner != e.From || c.Delta.Sign() > 0 && c.Owner != e.To && !slices.Contains(e.Additional, c.Owner) {
			return false
		}
	}
	if p := r.Private; p != nil {
		st := p.Statement
		i := st.Intent
		if rules.MProfile == "" || !i.ValidShape() || i.InvalidRecipient || (e.Operation == envelope.Mint) != i.Mode.IsMint() ||
			st.Context.Chain != accounteth.Chain || st.Context.Universe != rules.Bitcoin.Universe ||
			st.Reference != (account.MState{}) || st.FeePayer != e.From || st.Fee == nil || st.Fee.Cmp(r.Fee) != 0 || len(r.Outcomes) != 1 {
			return false
		}
		if from, owners := i.ETHJointOwners(); len(owners) > 0 {
			state := p.State(from)
			local := !i.ForeignM() && owners[0] == e.To && slices.Equal(owners[1:], e.Additional)
			foreign := i.ForeignM() && e.To == from && len(e.Additional) == 0
			return from == e.From && (local || foreign) &&
				state != nil && state.Ref == e.TxID && p.Debit == nil && p.Credit == nil && len(changes) == 0 && r.Outcomes[0].Ticker == ""
		}
		if len(e.Additional) != 0 || i.Mode > account.ToT && !i.Mode.IsMint() ||
			i.From != e.From || !i.ForeignM() && i.To != e.To || i.ForeignM() && e.To != e.From || i.Output != 0 || i.Count == 0 ||
			(p.Credit != nil) != i.LocalCredit() || (p.Debit != nil) != !i.Mode.CreditOnly() ||
			p.Credit != nil && *p.Credit != (account.MState{Ref: e.TxID, View: i.Recipient}) ||
			p.Debit != nil && *p.Debit != (account.MState{Ref: e.TxID, View: i.Sender}) {
			return false
		}
		if i.Mode.IsMint() {
			a := r.Registration
			return a != nil && len(changes) == 0 && a.Terms.Ticker == r.Outcomes[0].Ticker &&
				a.Terms.MintAmount != nil && i.Amount.Sign() > 0 && i.Amount.Cmp(a.Terms.MintAmount) == 0
		}
		if i.Mode == account.SendM {
			return len(changes) == 0 && r.Outcomes[0].Ticker == ""
		}
		return len(changes) == 1 && r.Outcomes[0].Ticker != "" && i.Amount.Sign() > 0 &&
			changes[0].Delta.CmpAbs(i.Amount) == 0 && (changes[0].Delta.Sign() < 0) == (i.Mode == account.ToM)
	}
	return r.Confidential != nil || len(changes) != 0 || r.HasBaskets()
}

// ETHHistory reads XAP attempts in canonical order. Check each event
// against its host lookup on the same replay before returning the page.
// A rejected attempt does not establish any income.
func (c *IndexClient) ETHHistory(ctx context.Context, owner [20]byte, after *indexapi.ETHCursor, limit int) (ETHHistoryPage, error) {
	var z ETHHistoryPage
	if owner == ([20]byte{}) || limit <= 0 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	q.Owner, q.Limit = hex.EncodeToString(owner[:]), limit
	q.After = after
	return c.readETHHistory(ctx, s, q, "", nil)
}

// Feed a statement from the same verified originals as the address page.
func (c *IndexClient) readETHHistory(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest,
	block string, visit func(ETHAccountStatus, *account.Transaction) error) (ETHHistoryPage, error) {
	var z ETHHistoryPage
	var height uint64
	var position uint32
	seen := make(map[string]bool)
	if q.After != nil {
		a := *q.After
		q.After = &a
		height, position = a.Height, a.Position
		seen[a.TxID] = true
	}
	p, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return z, err
	}
	if visit != nil && len(p.History) == 0 && q.After != nil {
		return z, indexapi.ErrChanged
	}
	for _, e := range p.History {
		if seen[e.TxID] || !e.Involves(q.Owner) || !chainindex.ValidHash(e.TxID) ||
			e.Height < height || e.Height == height && (e.Position <= position || block != "" && e.BlockHash != block) {
			return z, indexapi.ErrChanged
		}
		// ethTransaction also verifies the signed original for every
		// decoded instruction, even when the T GAS payment was refused.
		status, fact, err := c.ethTransaction(ctx, s, q.ReplayEpoch, e.TxID, &p.Heads)
		if err != nil {
			return z, err
		}
		if status.Event == nil || !reflect.DeepEqual(*status.Event, e) {
			return z, indexapi.ErrChanged
		}
		if visit != nil {
			if err := visit(status, fact); err != nil {
				return z, err
			}
		}
		seen[e.TxID] = true
		height, position, block = e.Height, e.Position, e.BlockHash
	}
	if err := ctx.Err(); err != nil {
		return z, err
	}
	out := ETHHistoryPage{Heads: p.Heads, Events: p.History}
	if p.More {
		last := p.History[len(p.History)-1]
		out.Next = &indexapi.ETHCursor{Heads: p.Heads, Instance: s.Instance, Owner: q.Owner, TxID: last.TxID,
			Height: last.Height, Position: last.Position}
	}
	return out, nil
}

// ETHTransaction keeps host execution separate from the replay result. A
// signed original can be observed before mining or for a non-XAP transfer.
func (c *IndexClient) ETHTransaction(ctx context.Context, txid string) (ETHAccountStatus, error) {
	var z ETHAccountStatus
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	out, _, err := c.ethTransaction(ctx, s, q.ReplayEpoch, strings.TrimPrefix(txid, "0x"), nil)
	return out, err
}

func (c *IndexClient) ethTransaction(ctx context.Context, s indexapi.AccountStatus, epoch, id string, heads *accounteth.Heads) (ETHAccountStatus, *account.Transaction, error) {
	var z ETHAccountStatus
	q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: epoch, TxID: id, Track: true}
	p, err := c.accountPlanView(ctx, s, q, heads)
	if err != nil {
		return z, nil, err
	}
	host, e := *p.Inclusion, p.Event
	switch host.State {
	case "unknown", "pending":
		if host.Block != nil || e != nil || host.State == "unknown" && len(host.Original) != 0 {
			return z, nil, indexapi.ErrChanged
		}
	case "mined", "reverted":
		b := host.Block
		if b == nil || !chainindex.ValidHash(b.Hash) || b.Height > p.Heads.Ethereum.Height ||
			b.Height == p.Heads.Ethereum.Height && b.Hash != indexapi.Hex(p.Heads.Ethereum.Hash) {
			return z, nil, indexapi.ErrChanged
		}
		if e != nil && (e.TxID != q.TxID || !validETHEvent(*e, p.Heads, s.Rules) || e.BlockHash != b.Hash ||
			e.Height != b.Height || e.Reverted != (host.State == "reverted")) {
			return z, nil, indexapi.ErrChanged
		}
	default:
		return z, nil, indexapi.ErrChanged
	}
	var fact *account.Transaction
	if len(host.Original) > 0 || e != nil && e.Invalid == "" {
		fact, err = checkETHOriginal(s, p.Heads.Genesis, q.TxID, host.Original, e)
		if err != nil {
			return z, nil, err
		}
	}
	return ETHAccountStatus{Heads: p.Heads, Host: host, Event: e, HasExport: fact != nil && fact.HasExport()}, fact, ctx.Err()
}

func readETHOriginal(id string, raw []byte) (*types.Transaction, common.Address, error) {
	if err := indexapi.CheckRegOriginal(id, raw); err != nil {
		return nil, common.Address{}, err
	}
	var signed types.Transaction
	chain := big.NewInt(envelope.PlanETHID)
	if signed.UnmarshalBinary(raw) != nil || signed.Type() != types.DynamicFeeTxType || signed.ChainId().Cmp(chain) != 0 {
		return nil, common.Address{}, indexapi.ErrChanged
	}
	from, err := types.Sender(types.NewLondonSigner(chain), &signed)
	if err != nil {
		return nil, common.Address{}, indexapi.ErrChanged
	}
	return &signed, from, nil
}

// A later receipt only belongs to the caller if the signed vector and
// both sides of each accepted posting agree in the same output order.
func matchETHRecipients(tx account.Transaction, r account.Result) bool {
	if r.Accepted() && (tx.Confidential != nil || r.Confidential != nil) {
		return r.MatchesC(tx)
	}
	if tx.Basket != nil && r.Accepted() {
		_, err := accounteth.BasketResultID(tx, r, indexapi.MaxBytes)
		return err == nil
	}
	if !r.Accepted() || len(tx.Payments) == 0 || !tx.Operation.IsTransfer() {
		return true
	}
	changes := r.Changes
	if r.Fee != nil && r.Fee.Sign() > 0 && len(changes) > 0 {
		changes = changes[1:]
	}
	for _, p := range tx.Payments {
		if len(changes) == 0 {
			return false
		}
		debit := changes[0]
		changes = changes[1:]
		if debit.Owner != p.From || debit.Delta == nil || debit.Delta.Sign() >= 0 || debit.Delta.CmpAbs(p.Amount) != 0 {
			return false
		}
		if p.Destination != 0 {
			continue
		}
		if len(changes) == 0 {
			return false
		}
		credit := changes[0]
		changes = changes[1:]
		if credit.Owner != p.To || debit.DeployID != credit.DeployID || credit.Delta == nil || credit.Delta.Cmp(p.Amount) != 0 {
			return false
		}
	}
	return len(changes) == 0
}

func checkETHOriginal(s indexapi.AccountStatus, genesis, id string, raw []byte, e *indexapi.ETHEvent) (*account.Transaction, error) {
	signed, from, err := readETHOriginal(id, raw)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, nil
	}
	to := signed.To()
	if to == nil || e.From != hex.EncodeToString(from[:]) || e.To != hex.EncodeToString(to[:]) || e.GasUsed > signed.Gas() {
		return nil, indexapi.ErrChanged
	}
	if e.Invalid != "" {
		return nil, nil
	}
	x := envelope.Context{Universe: s.Rules.Bitcoin.Universe, Chain: accounteth.Chain}
	domain, err := accounteth.HistoryDomain(s.Instance, genesis)
	if err != nil {
		return nil, indexapi.ErrInstance
	}
	tx, err := accounteth.ResolveHost(x, domain, signed.Data(), from, *to, signed.Nonce(), signed.Hash(), e.Height, s.MaxActionBytes)
	if err != nil || signed.Value().Sign() != 0 || tx.Operation != e.Operation ||
		e.Result.Private != nil && !tx.MatchIntent(&e.Result.Private.Statement.Intent) ||
		!slices.Equal(e.Additional, accounteth.AdditionalOwners(tx)) || !matchETHRecipients(tx, e.Result) ||
		e.Result.FeeFailure == "" && e.Result.Fee.Cmp(tx.GasFee) != 0 ||
		e.Result.Accepted() && (tx.Private != nil) != (e.Result.Private != nil) ||
		e.Result.Private != nil && tx.Private != nil && tx.Private.ForeignM() && !s.MatchMExport(tx, e.Result) {
		return nil, indexapi.ErrChanged
	}
	return &tx, nil
}
