//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math/big"

	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

func validRuneRow(q indexapi.AccountQuery, ticker string, a *account.Asset) bool {
	id, ok := asset.RuneID(ticker)
	return ok && q.Chain == uint32(envelope.Regtest) && id.Block <= uint64(q.Head.Height) &&
		(a == nil || a.Terms.Ticker == ticker && a.ValidRune(q.Chain))
}

// Resolve metadata on the same BTC branch even if every source unit
// has already been burned. This read cannot authorize a new burn.
func (c *IndexClient) checkEtching(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, a *account.Asset) error {
	origin, ok := a.Origin()
	if !ok || !a.ValidRune(s.Chain) {
		return indexapi.ErrChanged
	}
	q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: heads.ReplayEpoch, Origin: &indexapi.BTCOriginQuery{Ticker: a.Terms.Ticker}}
	page, err := c.readPlanView(ctx, q, &heads)
	if err != nil {
		return err
	}
	r := page.Origin.Rune
	if r == nil || r.ID != origin.ID || r.Etching != a.TxID || r.Name == "" || r.Divisibility != a.Terms.Precision || r.Maximum == nil ||
		r.Maximum.Cmp(a.Terms.Supply) != 0 || r.Available == nil || r.Available.Sign() != 0 {
		return indexapi.ErrChanged
	}
	return ctx.Err()
}

func needsBTCOrigin(r BTCAccountRequest) bool { return r.Instruction.DID != "" || btcRuneMint(r) }
func btcRuneMint(r BTCAccountRequest) bool {
	_, ok := asset.RuneID(r.Instruction.Ticker)
	return ok && r.Instruction.Operation == envelope.Mint
}

func appendBTCSource(tx *wire.MsgTx, r BTCAccountRequest) error {
	if !btcRuneMint(r) {
		return nil
	}
	data, err := r.Instruction.RuneScript()
	if err != nil || len(tx.TxOut) != 1 || len(r.Recipients) != 0 {
		return indexapi.ErrRequest
	}
	tx.AddTxOut(wire.NewTxOut(0, data))
	return nil
}

// Batch only the evidence requests. Every outpoint in the signed host
// contributes to one total before the edict amount can be authorized.
func (c *IndexClient) runeInputs(ctx context.Context, s indexapi.AccountStatus, epoch string, heads *accounteth.Heads, q indexapi.BTCOriginQuery, points []wire.OutPoint) (*account.RuneSource, error) {
	id, ok := asset.RuneID(q.Ticker)
	if !ok || len(points) == 0 {
		return nil, indexapi.ErrRequest
	}
	var total *account.RuneSource
	for len(points) > 0 {
		n := min(indexapi.MaxItems, len(points))
		batch := q
		batch.Points = points[:n]
		request := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: epoch, Origin: &batch}
		p, err := c.accountPlanView(ctx, s, request, heads)
		if err != nil {
			return nil, err
		}
		heads = &p.Heads
		row := p.Origin.Rune
		if row == nil {
			if total != nil {
				return nil, indexapi.ErrChanged
			}
			return nil, nil
		}
		if row.ID != id.String() || row.Name == "" || !chainindex.ValidHash(row.Etching) || row.Divisibility > 38 ||
			row.Available == nil || row.Maximum == nil || row.Maximum.BitLen() > 128 || row.Available.Sign() < 0 || row.Available.Cmp(row.Maximum) > 0 {
			return nil, indexapi.ErrChanged
		}
		if total == nil {
			total = row
		} else {
			if total.Etching != row.Etching || total.Name != row.Name || total.Divisibility != row.Divisibility || total.Maximum.Cmp(row.Maximum) != 0 {
				return nil, indexapi.ErrChanged
			}
			total.Available.Add(total.Available, row.Available)
			if total.Available.Cmp(total.Maximum) > 0 {
				return nil, indexapi.ErrChanged
			}
		}
		points = points[n:]
	}
	return total, ctx.Err()
}

// Verify the source and XAP business together before invoking the host
// signer. A valid source burn is irreversible even if XAP later rejects it.
func (c *IndexClient) checkRuneMint(ctx context.Context, s indexapi.AccountStatus, r BTCAccountRequest, d btcAccountDraft) (func(*account.Transaction) error, error) {
	i := r.Instruction
	pin, err := c.pinBTCPlan(ctx, s)
	if err != nil {
		return nil, err
	}
	source, err := c.runeInputs(ctx, s, pin.ExpectedView.ReplayEpoch, nil, indexapi.BTCOriginQuery{Ticker: i.Ticker}, d.fund.points)
	if err != nil {
		return nil, err
	}
	wanted := i.Outputs[0].Assets[0]
	if source == nil || wanted.Precision != source.Divisibility || source.Available.Cmp(wanted.Amount) < 0 {
		return nil, ErrBTCAccountPreflight
	}
	beneficiary := hex.EncodeToString(d.fund.outs[0].PkScript)
	preview := account.Transaction{Operation: envelope.Mint, Height: uint64(s.Head.Height) + 1, TxID: d.tx.TxHash().String(),
		Context: s.Rules.Bitcoin, Ticker: i.Ticker, GasFee: i.GasFee, FeePayer: beneficiary, MintTo: beneficiary,
		Precision: wanted.Precision, MintAmount: new(big.Int).Set(wanted.Amount)}
	preview.RuneBurn, preview.Rune = true, source
	if err := c.preflightBTCAccount(ctx, s, preview, nil, nil); err != nil {
		return nil, err
	}
	if _, err := c.FeeRange(ctx, pin); err != nil {
		return nil, err
	}
	return func(t *account.Transaction) error {
		if !t.RuneBurn || t.TxID != preview.TxID || t.MintTo != beneficiary || t.Ticker != preview.Ticker ||
			t.MintAmount == nil || t.MintAmount.Cmp(preview.MintAmount) != 0 || t.GasFee.Cmp(preview.GasFee) != 0 {
			return indexapi.ErrChanged
		}
		t.Rune, t.Precision = source, source.Divisibility
		_, err := c.FeeRange(ctx, pin)
		return err
	}, nil
}

func (c *IndexClient) checkRuneEvent(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, h indexapi.BTCHostRecord, t *account.Transaction) error {
	tx, err := indexapi.ReadBTCOriginal(t.TxID, h.Original)
	if err != nil {
		return err
	}
	points := make([]wire.OutPoint, 0, len(tx.TxIn))
	for _, in := range tx.TxIn {
		points = append(points, in.PreviousOutPoint)
	}
	q := indexapi.BTCOriginQuery{Ticker: t.Ticker, Height: t.Height, Before: t.TxID, Position: h.Event.Position}
	src, err := c.runeInputs(ctx, s, heads.ReplayEpoch, &heads, q, points)
	if err != nil {
		return err
	}
	if src != nil {
		t.Rune, t.Precision = src, src.Divisibility
	}
	if h.Event.Result.Accepted() && !h.Event.Result.MatchesRune(*t, s.Rules) {
		return indexapi.ErrChanged
	}
	return nil
}
