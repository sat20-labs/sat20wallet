//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func checkPlanAnchorState(t *testing.T, c *xap.IndexClient, tx *wire.MsgTx, state string, height uint64) {
	t.Helper()
	id := tx.TxHash().String()
	v, err := c.TrackBTCAnchor(t.Context(), id)
	planOK(t, err)
	if v.State != state || v.TxID != id {
		t.Fatalf("registration %s: got %s, want %s", id, v.State, state)
	}
	if state == "unknown" {
		if v.Source != "" || len(v.Original) != 0 || v.Registration != nil || v.Confirmations != 0 {
			t.Fatal("missing registration produced a receipt")
		}
		return
	}
	ref, err := xwire.ReadBTCItem(tx.TxIn[0].SignatureScript)
	planOK(t, err)
	var packet bytes.Buffer
	planOK(t, tx.Serialize(&packet))
	if v.Source != ref.Hash.String() || v.Index != ref.Index || !bytes.Equal(v.Original, packet.Bytes()) {
		t.Fatal("tracking by registration ID returned another original or source")
	}
	if state == "pending" {
		if v.Registration != nil || v.Confirmations != 0 {
			t.Fatal("a pool member produced a confirmed registration")
		}
		return
	}
	a := v.Registration
	if a == nil || a.Native.Height != height || a.TxID != id || a.Source != v.Source || a.Index != v.Index ||
		v.Confirmations != v.Heads.Native.Height-height+1 || (a.ETHAt == 0) != tx.IsNativeXAP() {
		t.Fatal("registration original, inclusion, confirmation count or target differs")
	}
	progress, err := c.TrackBTCExport(t.Context(), v.Source, v.Index)
	planOK(t, err)
	if progress.Heads != v.Heads || progress.Registration == nil || *progress.Registration != *a {
		t.Fatal("H:n and R identified different registrations")
	}
}

// Drop only the client's reply, after capturing the real HTTP outcome.
func losePlanReply(t *testing.T, r *planChainRun, ack *indexapi.BroadcastResponse) *xap.IndexClient {
	t.Helper()
	status := liveReady(t, r.f, r.c)
	client, err := xap.NewIndexClient(r.endpoint, status.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil || req.URL.Path != "/v1/xap/broadcast" {
			return resp, err
		}
		defer resp.Body.Close()
		if err := json.NewDecoder(resp.Body).Decode(ack); err != nil {
			return nil, err
		}
		return nil, io.ErrUnexpectedEOF
	}))
	planOK(t, err)
	return client
}

// Both ordinary and lost-response cases use the actual HTTP endpoint.
// FetchTransaction is only the test's independent pool observation.
func sendPlanAnchor(t *testing.T, r *planChainRun, tx *wire.MsgTx, lose bool) *btcutil.Tx {
	t.Helper()
	ctx, c, n := t.Context(), r.c, r.native
	before, count := n.submits.Load(), n.pool.Count()
	checkPlanAnchorState(t, c, tx, "unknown", 0)
	var ack indexapi.BroadcastResponse
	var err error
	if lose {
		c = losePlanReply(t, r, &ack)
		unknown, err := c.BroadcastBTCAnchor(ctx, tx)
		if !errors.Is(err, xap.ErrBroadcastUnknown) || unknown.HostTxID != tx.TxHash().String() ||
			unknown.Result != "unknown" || ack.Validate(unknown.HostQuery) != nil {
			t.Fatalf("lost registration response: wallet=%s node=%s err=%v", unknown.Result, ack.Result, err)
		}
	} else {
		ack, err = c.BroadcastBTCAnchor(ctx, tx)
		planOK(t, err)
	}
	id := tx.TxHash()
	member, err := n.pool.FetchTransaction(&id)
	planOK(t, err)
	if ack.Result != "submitted" || ack.HostTxID != id.String() || n.pool.Count() != count+1 ||
		*member.Hash() != id || *member.WitnessHash() != tx.WitnessHash() {
		t.Fatal("registration not in the instance's pool")
	}
	checkPlanAnchorState(t, c, tx, "pending", 0)
	if _, err := c.BroadcastBTCAnchor(ctx, tx); !errors.Is(err, indexapi.ErrChanged) || n.submits.Load() != before+1 {
		t.Fatalf("pending registration was resubmitted: %v", err)
	}
	if lose {
		t.Logf("lost registration reply, native output=%t, recovered exact pool bytes by R with one HTTP submission", tx.IsNativeXAP())
	}
	return member
}

func rejectPlanAnchorBody(t *testing.T, r *planChainRun, tx *wire.MsgTx) {
	t.Helper()
	ctx := t.Context()
	before, count := r.native.submits.Load(), r.native.pool.Count()
	if _, err := r.c.BroadcastBTCAnchor(ctx, tx); !errors.Is(err, indexapi.ErrChanged) && !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("SDK accepted a changed registration: %v", err)
	}
	if r.native.submits.Load() != before {
		t.Fatal("local preflight submitted a changed registration")
	}
	s := liveReady(t, r.f, r.c)
	client, err := indexapi.NewClient(r.endpoint, s.Instance, nil)
	planOK(t, err)
	chain, err := envelope.ChainTag(envelope.SatoshiNet, envelope.Regtest)
	planOK(t, err)
	var packet bytes.Buffer
	planOK(t, tx.Serialize(&packet))
	q := indexapi.BroadcastRequest{HostQuery: indexapi.HostQuery{Instance: s.Instance, Chain: chain,
		Genesis: chaincfg.RegressionNetParams.GenesisHash.String()}, SignedTransaction: packet.Bytes()}
	var ack indexapi.BroadcastResponse
	err = client.Call(ctx, "/v1/xap/broadcast", q, &ack)
	if !errors.Is(err, indexapi.ErrRequest) || r.native.pool.Count() != count || r.native.submits.Load() != before+1 {
		t.Fatalf("registration endpoint did not reject the changed original: %v", err)
	}
}
