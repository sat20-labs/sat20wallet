package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
)

type AssetView struct {
	Key                [32]byte
	Definition         asset.Definition
	Issued             *big.Int
	IssuanceChain      uint32
	AllowedSpendChains []uint32
}

func decimal(text string) (*big.Int, error) {
	if text == "" || len(text) > 39 {
		return nil, indexapi.ErrRequest
	}
	q, ok := new(big.Int).SetString(text, 10)
	if !ok || q.Sign() < 0 || q.BitLen() > 128 || q.String() != text {
		return nil, indexapi.ErrRequest
	}
	return q, nil
}
func definition(a indexapi.Asset) (AssetView, error) {
	bad := func(e error) (AssetView, error) { return AssetView{}, e }
	key, e := indexapi.ParseID(a.ID)
	if e != nil {
		return bad(e)
	}
	d, e := a.Definition.Core()
	if e != nil {
		return bad(e)
	}
	issued, ok := new(big.Int).SetString(a.Issued, 10)
	if !ok || issued.Sign() < 0 || issued.String() != a.Issued || new(big.Int).Mod(issued, d.MintAmount).Sign() != 0 || (d.Supply.Sign() > 0 && issued.Cmp(d.Supply) > 0) {
		return bad(indexapi.ErrRequest)
	}
	return AssetView{Key: key, Definition: d, Issued: issued}, nil
}
func (c *IndexClient) AssetView(ctx context.Context, q indexapi.Query, id [32]byte) (AssetView, error) {
	q, s, e := c.pin(ctx, q)
	if e != nil {
		return AssetView{}, e
	}
	r, e := c.Assets(ctx, indexapi.IDsRequest{Query: q, IDs: []string{indexapi.Hex(id)}})
	if e != nil {
		return AssetView{}, e
	}
	if r.Items[0].Error != nil {
		return AssetView{}, r.Items[0].Error
	}
	v, e := definition(*r.Items[0].Asset)
	if e != nil {
		return v, e
	}
	if r.Items[0].Asset.Naming == nil {
		return v, indexapi.ErrRequest
	}
	v.IssuanceChain = r.Items[0].Asset.Naming.IssuanceChain
	for _, h := range s.Identity.Hosts {
		v.AllowedSpendChains = append(v.AllowedSpendChains, h.Chain)
	}
	return v, nil
}
func (c *IndexClient) pin(ctx context.Context, q indexapi.Query) (indexapi.Query, indexapi.Status, error) {
	if e := q.Validate(); e != nil {
		return q, indexapi.Status{}, e
	}
	s, e := c.Status(ctx)
	if e != nil {
		return q, s, e
	}
	if !s.Ready {
		return q, s, indexapi.ErrNotReady
	}
	v := s.LiveView
	if q.Scope.Normalized() == indexapi.Stable {
		v = s.StableView
	}
	if q.ExpectedView != nil && !q.ExpectedView.Equal(v) {
		return q, s, indexapi.ErrChanged
	}
	q.Scope = q.Scope.Normalized()
	q.ExpectedView = &v
	return q, s, nil
}
func (c *IndexClient) current(ctx context.Context, v indexapi.View) error {
	s, e := c.Status(ctx)
	if e != nil {
		return e
	}
	if !s.Ready {
		return indexapi.ErrNotReady
	}
	now := s.LiveView
	if v.Scope == indexapi.Stable {
		now = s.StableView
	}
	if !now.Equal(v) {
		return indexapi.ErrChanged
	}
	return nil
}
