//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptrace"
	"reflect"
	"testing"

	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Observe one address recovery or a series of signed submissions on this
// fixture's own endpoint. Read copies of request bodies, never log their
// contents or modify a request or response.
func planHTTP(t *testing.T, base *xap.IndexClient, script []byte, sends ...planASpend) (*xap.IndexClient, func()) {
	t.Helper()
	return observePlanHTTP(t, base, http.DefaultTransport, script, false, sends...)
}

func restorePlanAccount(t *testing.T, c *xap.IndexClient, w *xap.HostWallet, script []byte, sys *m.SnapshotSystem) *xap.BTCMAccount {
	t.Helper()
	reader, finish := observePlanHTTP(t, c, http.DefaultTransport, script, true)
	result, err := reader.RestoreBTCM(context.Background(), w, sys)
	if err != nil {
		t.Fatal(err)
	}
	finish()
	if id, err := indexapi.ParseID(result.ProofRef()); err != nil || id == ([32]byte{}) {
		t.Fatal("SDK did not restore a certified reference")
	}
	return result
}

func restorePlanAt(t *testing.T, c *xap.IndexClient, w *xap.HostWallet, script []byte, sys *m.SnapshotSystem, ref [32]byte) *xap.BTCMAccount {
	t.Helper()
	reader, finish := observePlanHTTP(t, c, http.DefaultTransport, script, true)
	result, err := reader.RestoreBTCMAt(context.Background(), w, sys, indexapi.Hex(ref))
	if err != nil {
		t.Fatal(err)
	}
	finish()
	if result.ProofRef() != indexapi.Hex(ref) {
		t.Fatal("SDK restored the wrong historical reference")
	}
	return result
}

func observePlanHTTP(t *testing.T, base *xap.IndexClient, next http.RoundTripper, script []byte, stream bool, sends ...planASpend) (*xap.IndexClient, func()) {
	t.Helper()
	var addr string
	trace := &httptrace.ClientTrace{GetConn: func(host string) { addr = host }}
	s, err := base.AccountStatus(httptrace.WithClientTrace(context.Background(), trace))
	if err != nil || !s.Ready || addr == "" || (len(script) == 0) == (len(sends) == 0) {
		t.Fatalf("invalid local account observation: %v", err)
	}
	owner := hex.EncodeToString(script)
	var registry, history, balance, pins, posted, pages int
	var epoch string
	var submitPinned bool
	c, err := xap.NewIndexClient("http://"+addr, s.Instance, xapRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != addr || r.URL.RawQuery != "" || r.URL.User != nil {
			return nil, indexapi.ErrRequest
		}
		if r.URL.Path == indexapi.AccountStatusPath && r.Method == http.MethodGet && r.Body == nil {
			return next.RoundTrip(r)
		}
		if r.Method != http.MethodPost || r.GetBody == nil {
			return nil, indexapi.ErrRequest
		}
		body, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		defer body.Close()
		d := json.NewDecoder(body)
		d.DisallowUnknownFields()
		switch r.URL.Path {
		case indexapi.FeeRangePath:
			var q indexapi.FeeRangeRequest
			if d.Decode(&q) != nil || q.Validate() != nil || q.Scope != indexapi.Live ||
				q.Chain != s.Chain || q.From != uint64(s.Head.Height) || q.To != q.From {
				return nil, indexapi.ErrRequest
			}
			if owner == "" {
				if posted >= len(sends) || !sends[posted].online || submitPinned || q.ExpectedView == nil || q.ExpectedView.Instance != s.Instance {
					return nil, indexapi.ErrRequest
				}
				if tip, ok := q.ExpectedView.Tip(s.Chain); !ok || tip != s.Head || epoch != "" && q.ExpectedView.ReplayEpoch != epoch {
					return nil, indexapi.ErrRequest
				}
				epoch, submitPinned = q.ExpectedView.ReplayEpoch, true
			} else if pins == 0 {
				if q.ExpectedView != nil {
					return nil, indexapi.ErrRequest
				}
			} else {
				if pins != 1 || balance != 1 || q.ExpectedView == nil || q.ExpectedView.Instance != s.Instance {
					return nil, indexapi.ErrRequest
				}
				if tip, ok := q.ExpectedView.Tip(s.Chain); !ok || tip != s.Head || stream && q.ExpectedView.ReplayEpoch != epoch {
					return nil, indexapi.ErrRequest
				}
			}
			pins++
		case indexapi.AccountRegistryPath, indexapi.AccountHistoryPath, indexapi.AccountBalancePath:
			var q indexapi.AccountQuery
			limit := 1
			if stream && r.URL.Path != indexapi.AccountBalancePath {
				limit = indexapi.MaxItems
			}
			if owner == "" || pins != 1 || d.Decode(&q) != nil || q.HostQuery != s.HostQuery || q.Head != s.Head ||
				q.Ticker != "" || q.TxID != "" || q.Limit != limit || q.Validate(r.URL.Path) != nil {
				return nil, indexapi.ErrRequest
			}
			if r.URL.Path == indexapi.AccountRegistryPath {
				registry++
			} else if q.Owner != owner {
				return nil, indexapi.ErrRequest
			} else if r.URL.Path == indexapi.AccountHistoryPath {
				history++
			} else {
				balance++
			}
		case indexapi.PlanHistoryPath:
			var q indexapi.PlanRead
			if !stream || pins != 1 || balance != 1 || d.Decode(&q) != nil || q.Validate() != nil || !q.WithOriginals ||
				q.HostQuery != s.HostQuery || q.Head != s.Head || pages == 0 && (q.Height != s.StartHeight || q.Offset != 0) ||
				pages != 0 && q.ReplayEpoch != epoch {
				return nil, indexapi.ErrRequest
			}
			pages++
			epoch = q.ReplayEpoch
		case "/v1/xap/broadcast":
			var q indexapi.BroadcastRequest
			if posted >= len(sends) || sends[posted].online != submitPinned || d.Decode(&q) != nil || q.HostQuery != s.HostQuery ||
				!bytes.Equal(q.SignedTransaction, sends[posted].tx.Bytes()) {
				return nil, indexapi.ErrRequest
			}
			submitPinned = false
			posted++
		case indexapi.AccountTxPath:
			// sendAcct looks up the just-mined original. Address recovery
			// never receives a transaction ID or takes this path.
			var q indexapi.AccountQuery
			if posted != 1 || len(sends) != 1 || d.Decode(&q) != nil || q.HostQuery != s.HostQuery ||
				q.TxID != sends[0].tx.HostTxID() || q.Ticker != "" || q.Head.Height != s.Head.Height+1 || q.Validate(r.URL.Path) != nil {
				return nil, indexapi.ErrRequest
			}
		default:
			return nil, indexapi.ErrRequest
		}
		if d.Decode(new(any)) != io.EOF {
			return nil, indexapi.ErrRequest
		}
		return next.RoundTrip(r)
	}))
	if err != nil {
		t.Fatal(err)
	}
	return c, func() {
		t.Helper()
		if posted != len(sends) || stream != (pages > 0) || owner != "" && (registry == 0 || history == 0 || balance != 1 || pins != 2) {
			t.Fatal("incomplete observation of address recovery or submission")
		}
		t.Logf("h%d SDK requests registry=%d address history=%d balance=%d M pages=%d fee views=%d signed originals=%d",
			s.Head.Height, registry, history, balance, pages, pins, posted)
	}
}

// Public T GAS pays the fee even for a rejected duplicate. A successful
// SendM records the two view bindings and proof, never a balance opening.
func checkPlanEvent(t *testing.T, e indexapi.AccountEvent, gasID string) {
	t.Helper()
	r := e.Result
	if len(r.Changes) != 1 || r.Changes[0].Owner != e.FeePayer || r.Changes[0].DeployID != gasID ||
		r.Changes[0].Delta == nil || r.Changes[0].Delta.Cmp(acctGas(-30)) != 0 || r.GasNonce != nil ||
		r.Registration != nil || len(r.Outcomes) != 1 || r.Outcomes[0].Ticker != "" {
		t.Fatal("expected only the public T GAS fee change on SendM")
	}
	if r.Private == nil {
		if r.Accepted() {
			t.Fatal("missing private effect")
		}
		return
	}
	st := r.Private.Statement
	i := st.Intent
	if !r.Accepted() || i.Mode != account.SendM || i.Index != 0 || i.Amount != nil || i.Count != 1 ||
		st.Reference != (account.MState{}) || !reflect.DeepEqual(r.Private.Debit, &account.MState{Ref: e.TxID, View: i.Sender}) ||
		!reflect.DeepEqual(r.Private.Credit, &account.MState{Ref: e.TxID, View: i.Recipient}) {
		t.Fatal("unexpected public fields on SendM")
	}
}
