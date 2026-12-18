//go:build xap_account_regtest && xap_plan_chain

package xap_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/indexapi"
)

func planViewClient(t *testing.T, r *planChainRun, visit func(*indexapi.PlanViewPage) error) *xap.IndexClient {
	t.Helper()
	s := liveReady(t, r.f, r.c)
	client, err := xap.NewIndexClient(r.endpoint, s.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil || req.URL.Path != indexapi.PlanViewPath || res.StatusCode != http.StatusOK {
			return res, err
		}
		defer res.Body.Close()
		var p indexapi.PlanViewPage
		if err := json.NewDecoder(res.Body).Decode(&p); err != nil {
			return nil, err
		}
		if err := visit(&p); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		res.Body = io.NopCloser(bytes.NewReader(raw))
		res.ContentLength = int64(len(raw))
		res.Header.Set("Content-Length", strconv.Itoa(len(raw)))
		return res, nil
	}))
	planOK(t, err)
	return client
}

// Start from two real confirmed blocks, both without XAP events. Exercise
// continuation, lost evidence and inconsistent observations at the HTTP
// boundary. Every host fact and both coinbases come from the live service.
func checkNativePages(t *testing.T, r *planChainRun, cut indexapi.ExternalCut) {
	t.Helper()
	ctx := t.Context()
	for _, step := range []string{"split", "missing", "table", "coinbase", "header", "order"} {
		pages := 0
		client := planViewClient(t, r, func(p *indexapi.PlanViewPage) error {
			if len(p.Frames) == 0 {
				return nil
			}
			if len(p.Proofs) != len(p.Frames) || p.Request.Offset != uint64(pages) ||
				len(p.Frames) != 2-pages || len(p.Chains) != 2 || len(p.Frames[0].Tips) != 2 {
				return errors.New("unexpected native commitment page")
			}
			pages++
			switch step {
			case "split":
				p.Frames, p.Proofs = p.Frames[:1], p.Proofs[:1]
			case "missing":
				p.Proofs = p.Proofs[:1]
			case "table":
				p.Frames[0].Tips[0].Height = p.Frames[1].Tips[0].Height
			case "coinbase":
				p.Proofs[0].Coinbase = p.Proofs[1].Coinbase
			case "header":
				p.Proofs[0].Header = p.Proofs[1].Header
			case "order":
				p.Chains[0], p.Chains[1] = p.Chains[1], p.Chains[0]
				for _, f := range p.Frames {
					f.Tips[0], f.Tips[1] = f.Tips[1], f.Tips[0]
				}
			}
			return nil
		})
		got, err := client.ExternalPosition(ctx, cut)
		if step == "split" {
			planOK(t, err)
			if pages != 2 || got.Native != cut.Native || got.Block != cut.Block || !got.Mature || got.Bitcoin.Tip() != 122 {
				t.Fatal("short native pages lost the selected commitment")
			}
			continue
		}
		want := indexapi.ErrChanged
		if step == "order" {
			want = indexapi.ErrInstance
		}
		if pages != 1 || !errors.Is(err, want) || got.Collected != nil || got.Mature {
			t.Fatalf("%s: returned a position without matching native commitments: pages=%d err=%v", step, pages, err)
		}
	}
	t.Log("verified both native coinbases across a page boundary, withheld missing, inconsistent and reordered observations")
}
