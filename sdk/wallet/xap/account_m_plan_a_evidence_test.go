//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/api"
	"github.com/sat20-labs/xap-indexer/indexer"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Model a temporary gap in a local transaction archive, with the block,
// canonical tip and first payer's prevout still available. Only the public
// replies for this block are held in memory. No requests are forwarded.
func checkPlanEvidence(t *testing.T, ctx context.Context, f *btcRegFixture, in interruptInput,
	l *state.AccountLedger, block state.AccountBlock, unchanged func(), live *xap.IndexClient) {
	t.Helper()
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	replies := map[string]json.RawMessage{}
	capture := func(method string, args ...any) string {
		t.Helper()
		if args == nil {
			args = []any{}
		}
		params, err := json.Marshal(args)
		ck(err)
		key := method + string(params)
		var raw json.RawMessage
		f.node.call(t, ctx, "", method, args, &raw)
		replies[key] = raw
		return key
	}
	capture("getblockchaininfo")
	capture("getindexinfo", "txindex")
	for _, h := range []uint64{0, block.Point.Height - 1, block.Point.Height} {
		capture("getblockhash", h)
	}
	capture("getblock", block.Point.Hash, 0)
	var parents [2]string
	for i, action := range block.Actions {
		prev, err := envelope.ParseOutPointBytes(action.Tx.Private.Funding[:])
		ck(err)
		parents[i] = capture("getrawtransaction", prev.Hash.String(), false)
	}
	if parents[0] == parents[1] {
		t.Fatal("expected independent funding")
	}

	var restored, missingOriginal atomic.Bool
	var unavailable atomic.Int32
	var misses atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			ID     int
			Method string
			Params json.RawMessage
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&q) != nil {
			t.Error("invalid block fixture request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		key := q.Method + string(q.Params)
		result, found := replies[key]
		if !found {
			t.Error("unexpected read outside the fixture")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if key == parents[1] && !restored.Load() {
			misses.Add(1)
			result = nil
		}
		if key == parents[0] && missingOriginal.Load() {
			unavailable.Add(1)
			result = nil
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": result})
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL)
	ck(err)
	endpoint.User = url.UserPassword(rand.Text(), rand.Text())
	source, err := indexer.NewBTCAccountSource(endpoint.String(), in.host())
	ck(err)
	p := in.Parent
	read := func() (state.AccountBlock, error) {
		return source.ReadBlock(ctx, block.Point.Height, p.Rules.Bitcoin, p.MaxActionBytes)
	}
	if partial, err := read(); !errors.Is(err, chainindex.ErrEvidenceUnavailable) ||
		len(partial.Actions) != 0 || misses.Load() != 1 {
		t.Fatal("missing second parent yielded a partial or permanently rejected block")
	}
	manager := indexer.BTCAccountIndexer{Source: source, Ledger: l}
	service := httptest.NewServer(api.NewBTCAccountHandler(&manager))
	defer service.Close()
	client, err := xap.NewIndexClient(service.URL, p.Instance, nil)
	ck(err)
	child, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.Run(child, 25*time.Millisecond, 5*time.Second, 1)
	}()
	defer func() { cancel(); <-done }()
	wait := time.NewTicker(10 * time.Millisecond)
	defer wait.Stop()
	// In addition to the direct read, observe two attempts by the actual
	// indexer. It must keep the last committed head and withhold readiness.
	for misses.Load() < 3 {
		select {
		case <-done:
			t.Fatal("indexer stopped instead of waiting for evidence")
		case <-ctx.Done():
			t.Fatal("indexer did not revisit the incomplete block")
		case <-wait.C:
		}
	}
	s, err := client.AccountStatus(ctx)
	ck(err)
	if s.Ready || s.Head != p.Head || s.Fees != nil || s.Reason != "indexing_or_reorganizing" {
		t.Fatal("published an incomplete block or stopped permanently")
	}
	unchanged()
	// Compare both endpoints using identical requests. While the archive
	// is incomplete even the last durable view is not served as current.
	type lookup struct {
		path string
		q    indexapi.AccountQuery
	}
	var lookups []lookup
	payment := block.Actions[0].Tx.Private
	for _, owner := range []string{payment.From, payment.To} {
		q := indexapi.AccountQuery{HostQuery: p.HostQuery, Head: p.Head, Owner: owner, Limit: indexapi.MaxItems}
		for _, path := range []string{indexapi.AccountBalancePath, indexapi.AccountHistoryPath} {
			lookups = append(lookups, lookup{path, q})
		}
	}
	for _, a := range block.Actions {
		q := indexapi.AccountQuery{HostQuery: p.HostQuery, Head: p.Head, TxID: a.TxID}
		lookups = append(lookups, lookup{indexapi.AccountTxPath, q})
	}
	for _, r := range lookups {
		if _, err := client.AccountRead(ctx, r.path, r.q); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("incomplete block, %s: %v", r.path, err)
		}
	}
	fees := indexapi.FeeRangeRequest{Query: indexapi.Query{Scope: indexapi.Live}, Chain: p.Chain, From: block.Point.Height, To: block.Point.Height}
	if _, err := client.FeeRange(ctx, fees); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("fee query before recovery: %v", err)
	}

	// Only the missing RPC result changes. Let the original Run loop do
	// the entire catch-up before any direct read or restart.
	restored.Store(true)
	for !s.Ready {
		select {
		case <-done:
			t.Fatal("indexer stopped before catching up")
		case <-ctx.Done():
			t.Fatal("indexer never recovered after evidence returned")
		case <-wait.C:
		}
		s, err = client.AccountStatus(ctx)
		ck(err)
		if !s.Ready && (s.Head != p.Head || s.Fees != nil || s.Reason != "indexing_or_reorganizing") {
			t.Fatalf("unexpected status during recovery: %s", s.Reason)
		}
	}
	want, err := live.AccountStatus(ctx)
	ck(err)
	if !reflect.DeepEqual(s, want) || s.Head.Hash != block.Point.Hash || s.Head.Height != int64(block.Point.Height) {
		t.Fatal("recovered account status differs from uninterrupted Indexer")
	}
	for _, r := range lookups {
		if _, err := client.AccountRead(ctx, r.path, r.q); !errors.Is(err, indexapi.ErrChanged) {
			t.Fatalf("old view after catch-up, %s: %v", r.path, err)
		}
		r.q.Head = s.Head
		page, err := client.AccountRead(ctx, r.path, r.q)
		ck(err)
		ref, err := live.AccountRead(ctx, r.path, r.q)
		ck(err)
		if page.Next != "" || !reflect.DeepEqual(page, ref) {
			t.Fatalf("incomplete or inconsistent %s after catch-up", r.path)
		}
	}
	pin := checkFeeRange(t, client, fees, 0, acctGas(60).Int64())
	got, err := read()
	ck(err)
	if !reflect.DeepEqual(got, block) {
		t.Fatal("recovered block differs from the Bitcoin Core original")
	}

	// The ledger is already caught up. An unavailable historical parent
	// must fail the requested original without returning half an event or
	// invalidating the confirmations already processed in this epoch.
	q := indexapi.PlanRead{ReplayEpoch: pin.ReplayEpoch, Height: block.Point.Height, Limit: 1}
	walk := func(originals bool) (int, error) {
		visited := 0
		read := q
		read.WithOriginals = originals
		err := xap.WalkPlanForTest(client, ctx, s, read, func(b indexapi.PlanBlock) error {
			visited++
			// The second action was charged but rejected as a stale spend.
			if b.Point != s.Head || b.Total != 1 || len(b.Events) != 1 ||
				b.Events[0].TxID != block.Actions[0].TxID || b.Events[0].Position != block.Actions[0].Position ||
				originals && len(b.Originals) != 1 || !originals && len(b.Originals) != 0 {
				t.Fatal("recovered history does not match the accepted action")
			}
			return nil
		})
		return visited, err
	}
	debit, err := m.PlanPayment(*payment)
	ck(err)
	missingOriginal.Store(true)
	markers := q
	markers.MarkersOnly = true
	seen := 0
	ck(xap.WalkPlanForTest(client, ctx, s, markers, func(b indexapi.PlanBlock) error {
		seen++
		if b.Point != s.Head || b.Total != 1 || len(b.Markers) != 1 || b.Markers[0] != indexapi.Hex(debit.NF) ||
			len(b.Events) != 0 || len(b.Originals) != 0 {
			t.Fatal("signing preflight did not isolate the accepted debit")
		}
		return nil
	}))
	if seen != 1 || unavailable.Load() != 0 {
		t.Fatal("signing preflight needed historical originals")
	}
	if n, err := walk(false); err != nil || n != 1 || unavailable.Load() != 0 {
		t.Fatalf("event-only history fetched a historical input: blocks=%d err=%v", n, err)
	}
	if n, err := walk(true); !errors.Is(err, indexapi.ErrNotReady) || n != 0 || unavailable.Load() == 0 {
		t.Fatalf("partial original recovery: blocks=%d err=%v", n, err)
	}
	missingOriginal.Store(false)
	if n, err := walk(true); err != nil || n != 1 {
		t.Fatalf("historical authorization not recovered in the same view: blocks=%d err=%v", n, err)
	}
	fees.ExpectedView = &pin
	checkFeeRange(t, client, fees, 0, acctGas(60).Int64())
	t.Logf("h%d missing second parent: %d reads unavailable at h%d, automatic catch-up without restart, %d SDK reads match live, fees 60 GAS",
		block.Point.Height, misses.Load(), p.Head.Height, len(lookups))
}
