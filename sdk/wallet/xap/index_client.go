package xap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
)

// IndexClient has exactly one business endpoint and a pinned effective-ledger
// instance. There is no host RPC, redirect, indexer-discovery or fallback route.
// The caller owns retry, persisted scan position and account lifecycle.
type IndexClient struct {
	base     url.URL
	instance string
	http     http.Client
}

func NewIndexClient(endpoint, instance string, transport http.RoundTripper) (*IndexClient, error) {
	u, e := url.Parse(endpoint)
	if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return nil, indexapi.ErrRequest
	}
	if _, e := indexapi.ParseID(instance); e != nil {
		return nil, e
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	u.Path = strings.TrimRight(u.Path, "/")
	c := &IndexClient{base: *u, instance: instance}
	c.http = http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("XAP index redirects are forbidden") }}
	return c, nil
}
func (c *IndexClient) call(ctx context.Context, path string, request, response any) error {
	if c == nil {
		return indexapi.ErrNotReady
	}
	var body io.Reader
	method := http.MethodGet
	if request != nil {
		raw, e := json.Marshal(request)
		if e != nil {
			return e
		}
		if len(raw) > indexapi.MaxRequestBytes {
			return indexapi.ErrTooLarge
		}
		body = bytes.NewReader(raw)
		method = http.MethodPost
	}
	target := c.base
	target.Path += path
	req, e := http.NewRequestWithContext(ctx, method, target.String(), body)
	if e != nil {
		return e
	}
	req.Header.Set("Accept", "application/json")
	if request != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, e := c.http.Do(req)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if res.ContentLength > indexapi.MaxBytes {
		return indexapi.ErrTooLarge
	}
	raw, e := io.ReadAll(io.LimitReader(res.Body, indexapi.MaxBytes+1))
	if e != nil {
		return e
	}
	if len(raw) > indexapi.MaxBytes {
		return indexapi.ErrTooLarge
	}
	decode := func(dst any) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if e := d.Decode(dst); e != nil {
			return e
		}
		var extra any
		if d.Decode(&extra) != io.EOF {
			return errors.New("trailing XAP index response")
		}
		return nil
	}
	if res.StatusCode != http.StatusOK {
		var failure indexapi.ErrorResponse
		if e := decode(&failure); e != nil || failure.Error == nil || !indexapi.KnownCode(failure.Error.Code) {
			return fmt.Errorf("invalid XAP index error response (HTTP %d)", res.StatusCode)
		}
		return failure.Error
	}
	if e = decode(response); e != nil {
		return fmt.Errorf("invalid XAP index response: %w", e)
	}
	return nil
}
func (c *IndexClient) Status(ctx context.Context) (indexapi.Status, error) {
	var out indexapi.Status
	if e := c.call(ctx, "/v1/xap/status", nil, &out); e != nil {
		return indexapi.Status{}, e
	}
	if e := out.Validate(); e != nil {
		return indexapi.Status{}, e
	}
	if out.Identity.Instance != c.instance {
		return indexapi.Status{}, indexapi.ErrInstance
	}
	return out, nil
}
func (c *IndexClient) checkView(q indexapi.Query, v indexapi.View) error {
	if e := v.Validate(); e != nil {
		return e
	}
	if v.Instance != c.instance {
		return indexapi.ErrInstance
	}
	if v.Scope != q.Scope.Normalized() {
		return indexapi.ErrRequest
	}
	if q.ExpectedView != nil && !q.ExpectedView.Equal(v) {
		return indexapi.ErrChanged
	}
	return nil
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
			if item.Error.Code != indexapi.ErrNotFound.Code || item.SUTXO != nil {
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
	if e := q.Validate(); e != nil {
		return indexapi.ScanResponse{}, e
	}
	var r indexapi.ScanResponse
	if e := c.call(ctx, "/v1/xap/actions/scan", q, &r); e != nil {
		return indexapi.ScanResponse{}, e
	}
	if e := c.checkView(q.Query, r.View); e != nil {
		return indexapi.ScanResponse{}, e
	}
	if _, e := indexapi.ParseBlockFee(r.Chain, r.TotalFee); e != nil {
		return indexapi.ScanResponse{}, e
	}
	if r.Chain != q.Chain || r.Height != q.Height || len(r.Actions) > q.Limit || uint64(r.NextOffset) != uint64(q.Offset)+uint64(len(r.Actions)) || !r.Done && len(r.Actions) == 0 {
		return indexapi.ScanResponse{}, indexapi.ErrRequest
	}
	if _, e := indexapi.ParseID(r.BlockHash); e != nil {
		return indexapi.ScanResponse{}, e
	}
	if q.BlockHash != "" && q.BlockHash != r.BlockHash {
		return indexapi.ScanResponse{}, indexapi.ErrChanged
	}
	tip, ok := r.View.Tip(q.Chain)
	if !ok || tip.Height < 0 || r.Height > uint64(tip.Height) || r.Height == uint64(tip.Height) && r.BlockHash != tip.Hash {
		return indexapi.ScanResponse{}, indexapi.ErrRequest
	}
	var previous uint64
	for i, a := range r.Actions {
		p, e := indexapi.DecimalUint(a.Position)
		if e != nil {
			return indexapi.ScanResponse{}, indexapi.ErrRequest
		}
		height, tx, e := sutxo.SplitBirthPosition(p)
		if e != nil || height != r.Height || tx == sutxo.SystemTxIndex || i > 0 && p <= previous || len(a.Envelope) == 0 {
			return indexapi.ScanResponse{}, indexapi.ErrRequest
		}
		previous = p
		if _, e = indexapi.ParseTxID(a.TxID); e != nil {
			return indexapi.ScanResponse{}, e
		}
	}
	return r, nil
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
			size += len(a.Envelope) + 256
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
