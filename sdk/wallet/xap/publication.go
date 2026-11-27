package xap

import (
	"context"

	"github.com/sat20-labs/xaplib/indexapi"
)

// ActionOrigin resolves an accepted XAP TxID without guessing its host chain
// or requiring a note output. Use TransactionStatus with the returned host
// pair for a separate current native observation. System actions have no H.
func (c *IndexClient) ActionOrigin(ctx context.Context, q indexapi.ActionOriginRequest) (indexapi.ActionOriginResponse, error) {
	var r indexapi.ActionOriginResponse
	if c == nil || ctx == nil {
		return r, indexapi.ErrRequest
	}
	if err := q.Validate(); err != nil {
		return r, err
	}
	pinned, _, err := c.pin(ctx, q.Query)
	if err != nil {
		return r, err
	}
	q.Query = pinned
	if err := c.call(ctx, indexapi.ActionOriginPath, q, &r); err != nil {
		return r, err
	}
	if err := c.checkView(q.Query, r.View); err != nil {
		return r, err
	}
	return r, r.Validate(q)
}

// NotePublication resolves an immutable NoteID to its XAP action and native
// carrier. Current=false means provenance was retained across rollback, not
// that an asset exists. TransactionStatus reports pending/mined/unknown using
// that Chain/TxID; neither method silently retries or broadcasts anything.
func (c *IndexClient) NotePublication(ctx context.Context, q indexapi.PublicationRequest) (indexapi.PublicationResponse, error) {
	if c == nil || ctx == nil {
		return indexapi.PublicationResponse{}, indexapi.ErrRequest
	}
	pinned, status, err := c.pin(ctx, q.Query)
	if err != nil {
		return indexapi.PublicationResponse{}, err
	}
	q.Query = pinned
	if err = q.Validate(); err != nil {
		return indexapi.PublicationResponse{}, err
	}
	universe, err := indexapi.ParseID(status.Identity.Universe)
	if err != nil {
		return indexapi.PublicationResponse{}, err
	}
	budget, _, _, _, err := status.Identity.Binding()
	if err != nil {
		return indexapi.PublicationResponse{}, err
	}
	var r indexapi.PublicationResponse
	if err = c.call(ctx, "/v1/xap/publication", q, &r); err != nil {
		return r, err
	}
	if err = c.checkView(q.Query, r.View); err != nil {
		return r, err
	}
	if err = r.Validate(q, universe, budget); err != nil {
		return r, err
	}
	return r, nil
}
