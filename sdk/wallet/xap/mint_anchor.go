package xap

import (
	"context"
	"errors"

	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// sourceAnchor reads the source's fixed h+D block in the same pinned view.
// Mint deployment sources are not synthetic sUTXO inputs.
func (c *IndexClient) sourceAnchor(ctx context.Context, q indexapi.Query, source txcore.InputSource) ([32]byte, error) {
	if q.ExpectedView == nil {
		return [32]byte{}, indexapi.ErrRequest
	}
	height, err := source.AnchorHeight()
	if err != nil {
		return [32]byte{}, err
	}
	tip, ok := q.ExpectedView.Tip(source.Chain)
	if !ok || tip.Height < 0 || uint64(tip.Height) < height {
		return [32]byte{}, indexapi.ErrNotReady
	}
	block, err := c.CompactBlock(ctx, indexapi.ScanRequest{Query: q, Chain: source.Chain, Height: height, Limit: 1})
	if err != nil {
		if errors.Is(err, indexapi.ErrNotFound) {
			return [32]byte{}, indexapi.ErrNotReady
		}
		return [32]byte{}, err
	}
	hash, err := indexapi.ParseID(block.BlockHash)
	if err != nil || hash == ([32]byte{}) {
		return [32]byte{}, indexapi.ErrRequest
	}
	return hash, nil
}

func (c *IndexClient) bindMintAnchor(ctx context.Context, q indexapi.Query, v *txcore.View) error {
	s := v.Issuance
	if s == nil {
		return nil
	}
	if s.Chain == v.Context.Chain {
		if s.AnchorHash != ([32]byte{}) {
			return indexapi.ErrRequest
		}
		return nil
	}
	hash, err := c.sourceAnchor(ctx, q, s.Source())
	if err != nil {
		return err
	}
	if s.AnchorHash != ([32]byte{}) && s.AnchorHash != hash {
		return indexapi.ErrChanged
	}
	s.AnchorHash = hash
	return nil
}
