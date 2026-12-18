package xap

import (
	"context"
	"net/http"

	"github.com/sat20-labs/xaplib/indexapi"
)

// IndexClient shares the bounded indexer transport and read validators with
// the node; wallet-specific state and signing remain in the SDK.
type IndexClient struct {
	nativePlanProfile
	client   *indexapi.Client
	instance string
}

func NewIndexClient(endpoint, instance string, transport http.RoundTripper) (*IndexClient, error) {
	client, err := indexapi.NewClient(endpoint, instance, transport)
	if err != nil {
		return nil, err
	}
	return &IndexClient{nativePlanProfile: newPlanProfile(), client: client, instance: instance}, nil
}
func (c *IndexClient) call(ctx context.Context, path string, request, response any) error {
	if c == nil {
		return indexapi.ErrNotReady
	}
	return c.client.Call(ctx, path, request, response)
}
func (c *IndexClient) Status(ctx context.Context) (indexapi.Status, error) {
	if c == nil {
		return indexapi.Status{}, indexapi.ErrNotReady
	}
	return c.client.Status(ctx)
}
func (c *IndexClient) checkView(q indexapi.Query, v indexapi.View) error {
	if c == nil {
		return indexapi.ErrNotReady
	}
	return c.client.CheckView(q, v)
}
func (c *IndexClient) Assets(ctx context.Context, q indexapi.IDsRequest) (indexapi.AssetsResponse, error) {
	if e := q.Validate(); e != nil {
		return indexapi.AssetsResponse{}, e
	}
	var r indexapi.AssetsResponse
	if e := c.call(ctx, "/v1/xap/assets/query", q, &r); e != nil {
		return indexapi.AssetsResponse{}, e
	}
	if e := c.checkView(q.Query, r.View); e != nil {
		return indexapi.AssetsResponse{}, e
	}
	if len(r.Items) != len(q.IDs) {
		return indexapi.AssetsResponse{}, indexapi.ErrRequest
	}
	var namingUniverse [32]byte
	namingReady := false
	for i, item := range r.Items {
		if item.ID != q.IDs[i] {
			return indexapi.AssetsResponse{}, indexapi.ErrRequest
		}
		if item.Error != nil {
			if item.Error.Code != indexapi.ErrNotFound.Code || item.Asset != nil {
				return indexapi.AssetsResponse{}, indexapi.ErrRequest
			}
		} else if item.Asset == nil || item.Asset.ID != item.ID {
			return indexapi.AssetsResponse{}, indexapi.ErrRequest
		} else if _, err := definition(*item.Asset); err != nil {
			return indexapi.AssetsResponse{}, err
		}
		if item.Asset != nil && item.Asset.Naming != nil {
			if !namingReady {
				status, err := c.Status(ctx)
				if err != nil {
					return indexapi.AssetsResponse{}, err
				}
				namingUniverse, err = indexapi.ParseID(status.Identity.Universe)
				if err != nil {
					return indexapi.AssetsResponse{}, err
				}
				namingReady = true
			}
			key, err := indexapi.ParseID(item.ID)
			if err != nil {
				return indexapi.AssetsResponse{}, err
			}
			if _, err = item.Asset.Naming.Validate(namingUniverse, key, item.Asset.Definition); err != nil {
				return indexapi.AssetsResponse{}, err
			}
		}
	}
	return r, nil
}
func (c *IndexClient) SUTXOs(ctx context.Context, q indexapi.IDsRequest) (indexapi.SUTXOsResponse, error) {
	if e := q.ValidateOutPoints(); e != nil {
		return indexapi.SUTXOsResponse{}, e
	}
	var r indexapi.SUTXOsResponse
	if e := c.call(ctx, "/v1/xap/sutxos/query", q, &r); e != nil {
		return r, e
	}
	if e := c.checkView(q.Query, r.View); e != nil {
		return r, e
	}
	if len(r.Items) != len(q.IDs) {
		return r, indexapi.ErrRequest
	}
	for i, item := range r.Items {
		if item.ID != q.IDs[i] {
			return r, indexapi.ErrRequest
		}
		if item.Error != nil {
			if (item.Error.Code != indexapi.ErrNotFound.Code && item.Error.Code != indexapi.ErrUnsupported.Code) || item.SUTXO != nil {
				return r, indexapi.ErrRequest
			}
			continue
		}
		if item.SUTXO == nil || item.SUTXO.ID != item.ID {
			return r, indexapi.ErrRequest
		}
		if e := validateSUTXO(*item.SUTXO, r.View); e != nil {
			return r, e
		}
	}
	return r, nil
}
func validateSUTXO(n indexapi.SUTXO, v indexapi.View) error {
	if _, err := n.Record(); err != nil {
		return err
	}
	tip, ok := v.Tip(n.BirthChain)
	if !ok || tip.Height < 0 || n.BirthHeight > uint64(tip.Height) || n.BirthHeight == uint64(tip.Height) && n.BlockHash != tip.Hash {
		return indexapi.ErrRequest
	}
	if n.Spent && n.Spendable {
		return indexapi.ErrRequest
	}
	for _, c := range v.Chains {
		if c.Chain == n.BirthChain {
			stable := c.Stable.Height >= 0 && n.BirthHeight <= uint64(c.Stable.Height)
			if stable != n.BirthStable {
				return indexapi.ErrRequest
			}
			if n.BirthChain != n.SpendChain && n.Spendable && (c.Mature.Height < 0 || n.BirthHeight > uint64(c.Mature.Height)) {
				return indexapi.ErrRequest
			}
		}
	}
	return nil
}
func (c *IndexClient) Spent(ctx context.Context, q indexapi.SpentRequest) (indexapi.SpentResponse, error) {
	if e := q.Validate(); e != nil {
		return indexapi.SpentResponse{}, e
	}
	var r indexapi.SpentResponse
	if e := c.call(ctx, "/v1/xap/spent/query", q, &r); e != nil {
		return r, e
	}
	if e := c.checkView(q.Query, r.View); e != nil {
		return r, e
	}
	tip, ok := r.View.Tip(q.Chain)
	if !ok || tip.Height < 0 {
		return r, indexapi.ErrNotReady
	}
	if r.Chain != q.Chain || len(r.Items) != len(q.IDs) {
		return r, indexapi.ErrRequest
	}
	for i, n := range r.Items {
		if n.ID != q.IDs[i] || n.StableSpent && !n.Spent || r.View.Scope == indexapi.Stable && n.Spent != n.StableSpent {
			return r, indexapi.ErrRequest
		}
	}
	return r, nil
}

// checkInputAvailability checks the pinned ledger view before preparing a spend.
func (c *IndexClient) checkInputAvailability(ctx context.Context, q indexapi.SpentRequest) error {
	spent, err := c.Spent(ctx, q)
	if err != nil {
		return err
	}
	for _, input := range spent.Items {
		if input.Spent || input.BurnedAt != nil {
			return ErrPersonalSpent
		}
		if input.RegistrationPending {
			return indexapi.ErrNotReady
		}
	}
	return nil
}

// FeeRange returns gross historical collections, not a withdrawal balance.
func (c *IndexClient) FeeRange(ctx context.Context, q indexapi.FeeRangeRequest) (indexapi.FeeRange, error) {
	if err := q.Validate(); err != nil {
		return indexapi.FeeRange{}, err
	}
	var r indexapi.FeeRange
	if err := c.call(ctx, indexapi.FeeRangePath, q, &r); err != nil {
		return indexapi.FeeRange{}, err
	}
	if err := c.checkView(q.Query, r.View); err != nil {
		return indexapi.FeeRange{}, err
	}
	if err := r.Validate(q); err != nil {
		return indexapi.FeeRange{}, err
	}
	return r, nil
}

func (c *IndexClient) ScanPage(ctx context.Context, q indexapi.ScanRequest) (indexapi.ScanResponse, error) {
	if c == nil {
		return indexapi.ScanResponse{}, indexapi.ErrNotReady
	}
	return c.client.ScanPage(ctx, q)
}

// ScanBlock returns no partial list on any pagination/view error. Large callers
// can use ScanPage with the same view; this convenience method is byte-bounded.
func (c *IndexClient) ScanBlock(ctx context.Context, q indexapi.ScanRequest) (indexapi.ScanResponse, error) {
	if q.Offset != 0 {
		return indexapi.ScanResponse{}, indexapi.ErrRequest
	}
	var all indexapi.ScanResponse
	var previous uint64
	size := 0
	for {
		page, e := c.ScanPage(ctx, q)
		if e != nil {
			return indexapi.ScanResponse{}, e
		}
		if q.ExpectedView == nil {
			view := page.View
			q.ExpectedView = &view
		}
		if len(all.Actions) == 0 && all.BlockHash == "" {
			all = page
			all.Actions = []indexapi.Action{}
		} else if all.TotalFee != page.TotalFee {
			return indexapi.ScanResponse{}, indexapi.ErrChanged
		}
		for _, a := range page.Actions {
			p, _ := indexapi.DecimalUint(a.Position)
			if len(all.Actions) > 0 && p <= previous {
				return indexapi.ScanResponse{}, indexapi.ErrRequest
			}
			previous = p
			size += len(a.Envelope) + len(a.Base) + a.BTCSettlement.SizeBound() + 256
			if size > indexapi.MaxBytes {
				return indexapi.ScanResponse{}, indexapi.ErrTooLarge
			}
			all.Actions = append(all.Actions, a)
		}
		all.NextOffset = page.NextOffset
		all.Done = page.Done
		if page.Done {
			break
		}
		q.BlockHash = page.BlockHash
		q.Offset = page.NextOffset
	}
	status, e := c.Status(ctx)
	if e != nil {
		return indexapi.ScanResponse{}, e
	}
	if !status.Ready {
		return indexapi.ScanResponse{}, indexapi.ErrNotReady
	}
	current := status.LiveView
	if all.View.Scope == indexapi.Stable {
		current = status.StableView
	}
	if !all.View.Equal(current) {
		return indexapi.ScanResponse{}, indexapi.ErrChanged
	}
	return all, nil
}
