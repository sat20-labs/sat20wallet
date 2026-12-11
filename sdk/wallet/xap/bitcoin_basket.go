package xap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type BitcoinBasketRequest struct {
	Transfer txcore.TieredTransfer
	Routes   []uint64
	Receipts []*txcore.BasketReceipt
	Openings map[envelope.OutPoint]txcore.BasketSpend
	Sender   [32]byte
	FeeSat   int64
}

// SignBitcoinBasket consumes complete accepted baskets at the requested
// outpoints. Fee funding and assets may share a Bitcoin input. Virtual F
// inputs are authorized in the proof without adding a Bitcoin input.
func (c *IndexClient) SignBitcoinBasket(ctx context.Context, q indexapi.Query, n CompactNetwork,
	w *HostWallet, base *wire.MsgTx, funds []BitcoinFeeInput, v txcore.View, p *txcore.BasketProof,
	req BitcoinBasketRequest) (*wire.MsgTx, error) {
	if c == nil || ctx == nil || n.Policy == nil || v.Context != n.Policy.Instance() || req.Transfer.Context != v.Context ||
		w == nil || nilWallet(w.backend) || p == nil || base == nil || len(base.TxIn) != len(funds) ||
		q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live || req.FeeSat <= 0 || req.FeeSat > btcutil.MaxSatoshi {
		return nil, indexapi.ErrRequest
	}
	q, status, err := c.pin(ctx, q)
	if err != nil {
		return nil, err
	}
	if err := checkNetwork(status, n); err != nil {
		return nil, err
	}
	fp, err := p.Fingerprint()
	if err != nil {
		return nil, err
	}
	profile := indexapi.Relation{Name: p.Relation(), Fingerprint: indexapi.Hex(fp)}
	if !slices.Contains(status.Identity.Relations, profile) {
		return nil, ErrPersonalProfile
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	fund, err := readBTCFees(funds, script)
	if err != nil {
		return nil, err
	}
	physical := make(map[envelope.OutPoint]*wire.TxOut, len(funds))
	for i, id := range fund.points {
		if base.TxIn[i] == nil || base.TxIn[i].PreviousOutPoint != id {
			return nil, indexapi.ErrRequest
		}
		physical[id] = fund.outs[i]
	}
	ids := make([]string, 0, len(req.Transfer.Inputs)+len(funds))
	named := make(map[envelope.OutPoint]bool, len(req.Transfer.Inputs))
	for _, in := range req.Transfer.Inputs {
		ids = append(ids, in.PreviousOutPoint.String())
		named[in.PreviousOutPoint] = true
	}
	for _, id := range fund.points {
		if !named[id] {
			ids = append(ids, id.String())
		}
	}
	var inputs []txcore.BasketInput
	for batch := range slices.Chunk(ids, indexapi.MaxItems) {
		spent, err := c.Spent(ctx, indexapi.SpentRequest{Query: q, Chain: v.Context.Chain, IDs: batch, ResolveBTCD3: true})
		if err != nil {
			return nil, err
		}
		for _, item := range spent.Items {
			if item.Spent {
				return nil, ErrPersonalSpent
			}
			if item.RegistrationPending {
				return nil, indexapi.ErrNotReady
			}
			id, err := indexapi.ParseOutPoint(item.ID)
			if err != nil {
				return nil, err
			}
			rows, err := c.bitcoinBasketRows(ctx, q, n, v, id, physical[id], item.BTCD3, named[id])
			if err != nil {
				return nil, fmt.Errorf("Bitcoin basket input %s: %w", id, err)
			}
			inputs = append(inputs, rows...)
		}
	}
	openings := make([]txcore.BasketSpend, len(inputs))
	for i, row := range inputs {
		if row.Output.Tier == txcore.TierTransparent {
			continue
		}
		w, ok := req.Openings[row.Source]
		if !ok {
			return nil, indexapi.ErrRequest
		}
		openings[i] = w
	}
	t, ephemeral, err := p.Draft(v, req.Transfer, inputs, req.Receipts, req.Sender)
	if err != nil {
		return nil, err
	}
	tags, proof, err := p.Prove(v, t, inputs, openings, req.Receipts, req.Routes, ephemeral)
	if err != nil {
		return nil, err
	}
	raw, err := txcore.PackBTCBasket(t, req.Routes, tags, proof, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	tx, carrier, env, err := appendBitcoinTransferCarrier(base, raw, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	total := fund.total
	for _, o := range tx.TxOut {
		if o.Value < 0 || o.Value > total {
			return nil, indexapi.ErrRequest
		}
		total -= o.Value
	}
	if total != req.FeeSat {
		return nil, indexapi.ErrRequest
	}
	b, err := txcore.ParseBTCBasket(env, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	ps := make(map[string]uint8, len(v.NativeAssets))
	for name, a := range v.NativeAssets {
		ps[name] = a.Precision
	}
	if _, _, _, err = b.HostBase(tx, carrier, n.Slots, ps, n.Budget.Bytes); err != nil {
		return nil, err
	}
	signed, err := signBTCExact(ctx, w, tx, fund)
	if err != nil {
		return nil, err
	}
	if err := c.current(ctx, *q.ExpectedView); err != nil {
		return nil, err
	}
	return signed, nil
}

func (c *IndexClient) bitcoinBasketRows(ctx context.Context, q indexapi.Query, n CompactNetwork, v txcore.View,
	id envelope.OutPoint, host *wire.TxOut, bindings []indexapi.BTCD3Input, named bool) ([]txcore.BasketInput, error) {
	if len(bindings) != 0 {
		if !named || host == nil {
			return nil, indexapi.ErrRequest
		}
		rows := make([]txcore.BasketInput, 0, len(bindings))
		for i, binding := range bindings {
			if !bytes.Equal(binding.PayScript, host.PkScript) || !q.ExpectedView.MatureBlock(binding.Chain, binding.Block) ||
				i > 0 && bindings[i-1].Source >= binding.Source {
				return nil, indexapi.ErrChanged
			}
			source, err := indexapi.ParseOutPoint(binding.Source)
			if err != nil {
				return nil, err
			}
			num := source.Index
			if source == id {
				pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: binding.Source})
				if err != nil {
					return nil, err
				}
				num = pub.Output
			}
			rows = append(rows, txcore.BasketInput{Anchor: id, Source: source,
				Birth: envelope.Context{Universe: v.Context.Universe, Chain: binding.Chain}, Ordinal: num, Output: binding.Output})
		}
		return rows, nil
	}
	pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id.String()})
	if !named && errors.Is(err, indexapi.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !named || !pub.Current || pub.System || !q.ExpectedView.MatureBlock(pub.Chain, pub.Block) {
		return nil, indexapi.ErrChanged
	}
	e, err := envelope.Decode(pub.Envelope, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	birth := envelope.Context{Universe: v.Context.Universe, Chain: pub.Chain}
	if host == nil {
		if b, err := txcore.ParseBTCBasket(e, n.Budget.Bytes); err == nil && birth == v.Context {
			row, err := b.FullInput(id, n.Budget.Bytes)
			return []txcore.BasketInput{row}, err
		}
		row, err := txcore.BasketFullInput(v, txcore.FullNativePrevious{ID: id, Birth: birth, HostTxID: pub.HostTxID,
			Base: pub.Base, Carrier: pub.Envelope, Slots: n.Slots}, n.Budget)
		return []txcore.BasketInput{row}, err
	}
	tx, err := xwire.ParseBase(pub.Base, n.Budget.Bytes, false)
	if err != nil || birth != v.Context || pub.HostTxID != id.Hash.String() || uint64(pub.Output) >= uint64(len(tx.TxOut)) {
		return nil, indexapi.ErrChanged
	}
	out := tx.TxOut[pub.Output]
	if !bytes.Equal(out.PkScript, host.PkScript) {
		return nil, indexapi.ErrChanged
	}
	var desc txcore.TieredTransferOutput
	if out.SAssets == nil {
		if out.Value != host.Value {
			return nil, indexapi.ErrChanged
		}
		desc = pub.BTCSettlement.EffectiveOutput(txcore.TransparentOutputDescriptor(tx, int(pub.Output)))
	} else {
		switch {
		case e.Operation == envelope.Mint:
			m, err := txcore.ParseBTCPrivateMint(pub.Envelope, birth, n.Budget.Bytes)
			if err != nil {
				return nil, err
			}
			body, err := txcore.DecodePrivateMintBody(m.BodyBytes(), birth, n.Budget.Bytes)
			if err != nil || uint64(pub.Output) >= uint64(len(body.Outputs)) {
				return nil, indexapi.ErrChanged
			}
			desc = body.Outputs[pub.Output]
		default:
			parsed, err := txcore.ParseBTCBasket(e, n.Budget.Bytes)
			if err != nil || uint64(pub.Output) >= uint64(len(parsed.Body.Outputs)) {
				return nil, indexapi.ErrChanged
			}
			desc = parsed.Body.Outputs[pub.Output]
		}
		if desc.Tier != txcore.TierAssetHidden || desc.Commitment != out.SAssets.Commitment {
			return nil, indexapi.ErrChanged
		}
	}
	return []txcore.BasketInput{{Anchor: id, Source: id, Birth: birth, Ordinal: pub.Output, Output: desc}}, nil
}
