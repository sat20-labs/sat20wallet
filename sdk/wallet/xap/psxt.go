package xap

import (
	"context"
	"crypto/sha256"
	"math/big"

	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

type PSXTOfferRequest struct {
	SellKey, WantKey       [32]byte
	Query                  indexapi.Query
	Chain                  uint32
	Sell, Want             asset.Ref
	SellAmount, WantAmount *big.Int
	Expiry                 uint64
	Inputs                 []CompactSpend
	Outputs                []txcore.OutputWitness
	Sender                 [32]byte
}
type PSXTCompleteRequest struct {
	ConfirmedOffer [32]byte
	Query          indexapi.Query
	Chain          uint32
	Inputs         []CompactSpend
	Outputs        []txcore.OutputWitness
	ExtraFee       *big.Int
	Sender         [32]byte
}

func psxtShape(role byte, inputs []txcore.InputWitness, outputs []txcore.OutputWitness) txcore.Shape {
	s := txcore.Shape{Operation: envelope.Transfer, Role: role}
	for _, in := range inputs {
		s.Inputs = append(s.Inputs, len(in.SUTXO.Assets))
	}
	for _, out := range outputs {
		s.Outputs = append(s.Outputs, len(out.Assets))
	}
	return s
}
func (c *IndexClient) CreatePSXT(ctx context.Context, r PSXTOfferRequest, n CompactNetwork, p *txcore.Prover, verifier *txcore.Verifier) ([]byte, error) {
	if p == nil || verifier == nil || r.SellAmount == nil || r.WantAmount == nil || r.SellKey == ([32]byte{}) || r.WantKey == ([32]byte{}) {
		return nil, indexapi.ErrRequest
	}
	q, status, _, err := c.beginPersonal(ctx, r.Query, r.Chain)
	if err != nil {
		return nil, err
	}
	if err = checkNetwork(status, n); err != nil {
		return nil, err
	}
	v, inputs, _, err := c.witnesses(ctx, q, r.Chain, r.Inputs, r.Outputs, []asset.Ref{r.Sell, r.Want}, "", n, nil)
	if err != nil {
		return nil, err
	}
	if v.Assets[r.Sell].Key != r.SellKey || v.Assets[r.Want].Key != r.WantKey {
		return nil, ErrPSXTConfirmation
	}
	if err = checkedProfile(status, verifier, psxtShape(txcore.PSXTMaker, inputs, r.Outputs), n); err != nil {
		return nil, err
	}
	blind, err := sutxo.NewSeed()
	if err != nil {
		return nil, err
	}
	terms := txcore.PSXTTerms{Sell: txcore.PSXTAsset{Ref: r.Sell, Record: v.Assets[r.Sell], Amount: new(big.Int).Set(r.SellAmount)}, Want: txcore.PSXTAsset{Ref: r.Want, Record: v.Assets[r.Want], Amount: new(big.Int).Set(r.WantAmount)}, Blind: blind}
	offer, err := p.CreateOffer(v, terms, r.Expiry, inputs, r.Outputs, r.Sender)
	if err != nil {
		return nil, err
	}
	if _, _, err = verifier.VerifyOffer(v, offer); err != nil {
		return nil, err
	}
	if err = c.current(ctx, *q.ExpectedView); err != nil {
		return nil, err
	}
	return txcore.EncodePSXTOffer(offer, n.Budget)
}
func (c *IndexClient) psxtMakerView(ctx context.Context, q indexapi.Query, o txcore.PSXTOffer, n CompactNetwork) (txcore.View, txcore.Body, error) {
	fail := func(e error) (txcore.View, txcore.Body, error) { return txcore.View{}, txcore.Body{}, e }
	b, err := txcore.OfferBody(o, n.Budget)
	if err != nil {
		return fail(err)
	}
	request := indexapi.CompactRequest{Query: q, Chain: o.Context.Chain}
	refs := map[asset.Ref]bool{o.Terms.Sell.Ref: true, o.Terms.Want.Ref: true}
	for _, in := range b.Inputs {
		request.Inputs = append(request.Inputs, in.ID.String())
	}
	for _, out := range b.Outputs {
		for _, a := range out.Assets {
			if a.Kind == txcore.PublicEntry {
				refs[a.Ref] = true
			}
		}
	}
	request.Refs = sortedRefs(refs)
	v, r, err := c.CompactSnapshot(ctx, request, n)
	if err != nil {
		return fail(err)
	}
	for _, m := range r.Members {
		if m.Spent {
			return fail(ErrPersonalSpent)
		}
		if !m.Spendable {
			return fail(ErrPersonalImmature)
		}
	}
	return v, b, nil
}
func (c *IndexClient) CompletePSXT(ctx context.Context, packet []byte, r PSXTCompleteRequest, n CompactNetwork, p *txcore.Prover, maker, taker *txcore.Verifier) (*PreparedAction, error) {
	if p == nil || maker == nil || taker == nil || r.ExtraFee == nil {
		return nil, indexapi.ErrRequest
	}
	if r.ConfirmedOffer == ([32]byte{}) || r.ConfirmedOffer != sha256.Sum256(packet) {
		return nil, ErrPSXTConfirmation
	}
	q, status, xctx, err := c.beginPersonal(ctx, r.Query, r.Chain)
	if err != nil {
		return nil, err
	}
	if err = checkNetwork(status, n); err != nil {
		return nil, err
	}
	offer, err := txcore.DecodePSXTOffer(packet, n.Budget)
	if err != nil {
		return nil, err
	}
	if offer.Context != xctx {
		return nil, indexapi.ErrInstance
	}
	av, body, err := c.psxtMakerView(ctx, q, offer, n)
	if err != nil {
		return nil, err
	}
	as, err := txcore.ShapeFor(av, body)
	if err != nil {
		return nil, err
	}
	if err = checkedProfile(status, maker, as, n); err != nil {
		return nil, err
	}
	if _, _, err = maker.VerifyOffer(av, offer); err != nil {
		return nil, err
	}
	bv, inputs, _, err := c.witnesses(ctx, q, r.Chain, r.Inputs, r.Outputs, []asset.Ref{offer.Terms.Sell.Ref, offer.Terms.Want.Ref}, "", n, nil)
	if err != nil {
		return nil, err
	}
	if err = checkedProfile(status, taker, psxtShape(txcore.PSXTTaker, inputs, r.Outputs), n); err != nil {
		return nil, err
	}
	// Both snapshots are pinned to exactly the same view. Merge their requested
	// authenticated facts, never balances or maker private witnesses.
	for id, record := range av.SUTXOs {
		if _, ok := bv.SUTXOs[id]; ok {
			return nil, indexapi.ErrRequest
		}
		source, ok := av.Sources[id]
		if !ok {
			return nil, indexapi.ErrNotReady
		}
		bv.SUTXOs[id] = record
		bv.Sources[id] = source
	}
	for id := range av.Spent {
		bv.Spent[id] = struct{}{}
	}
	for ref, a := range av.Assets {
		if old, ok := bv.Assets[ref]; ok && old != a {
			return nil, indexapi.ErrRequest
		}
		bv.Assets[ref] = a
	}
	action, err := p.CompleteOffer(bv, offer, maker, inputs, r.Outputs, r.ExtraFee, r.Sender)
	if err != nil {
		return nil, err
	}
	result, _, err := txcore.VerifyPSXT(bv, action, maker, taker, n.Budget)
	if err != nil {
		return nil, err
	}
	return c.sealPersonal(ctx, q, status, xctx, action, [32]byte{}, result, bv, nil)
}
