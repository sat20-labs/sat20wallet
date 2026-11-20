package xap_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// The first real BTC publication also exercises response loss. The configured
// Indexer and node actually receive the signed transaction; only the returned
// HTTP bytes are discarded. The only retry below is explicit and identical.
func (c *compactLive) broadcastChecked(p *xap.PreparedAction, signed xap.SignedCarrier) (indexapi.BroadcastResponse, error) {
	if c.firstSigned != nil {
		return c.client.BroadcastSigned(c.ctx, p, signed)
	}
	t := c.t
	c.firstSigned = signed
	calls := 0
	var submitted [][]byte
	transport := xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/xap/broadcast" {
			return http.DefaultTransport.RoundTrip(req)
		}
		raw, err := io.ReadAll(io.LimitReader(req.Body, indexapi.MaxRequestBytes+1))
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		var q indexapi.BroadcastRequest
		if err = json.Unmarshal(raw, &q); err != nil {
			return nil, err
		}
		calls++
		submitted = append(submitted, bytes.Clone(q.SignedTransaction))
		req.Body = io.NopCloser(bytes.NewReader(raw))
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		if calls == 1 {
			body, err := io.ReadAll(io.LimitReader(res.Body, indexapi.MaxBytes))
			res.Body.Close()
			if err != nil {
				return nil, err
			}
			var accepted indexapi.BroadcastResponse
			if json.Unmarshal(body, &accepted) != nil || accepted.Result != "submitted" {
				t.Fatal("actual source did not receive response-loss transaction", res.StatusCode)
			}
			return nil, errors.New("injected response loss after actual native submission")
		}
		return res, nil
	})
	client, err := xap.NewIndexClient(c.endpoint, c.instance, transport)
	compactOK(t, err)
	unknown, err := client.BroadcastSigned(c.ctx, p, signed)
	id := strings.TrimPrefix(signed.HostTxID(), "0x")
	if !errors.Is(err, xap.ErrBroadcastUnknown) || unknown.Result != "unknown" || unknown.HostTxID != id || calls != 1 {
		t.Fatal("response loss lost txid or retried implicitly", unknown, err, calls)
	}
	status, err := c.client.TransactionStatus(c.ctx, p.Context().Chain, id)
	compactOK(t, err)
	if status.HostState != "pending" || status.XAPState != "unobserved" || status.Stable || len(status.Actions) != 0 {
		t.Fatal("native mempool presence treated as XAP confirmation", status)
	}
	if len(p.InputIDs()) > 0 {
		c.assertSpent(p.Context().Chain, p.InputIDs(), false)
	}
	if len(p.SUTXOIDs()) > 0 {
		c.psxtAbsent(p)
	}
	result, err := client.RebroadcastSigned(c.ctx, p.Context().Chain, signed)
	compactOK(t, err)
	if calls != 2 || len(submitted) != 2 || !bytes.Equal(submitted[0], submitted[1]) || !bytes.Equal(submitted[0], signed.Bytes()) || result.HostTxID != id || result.Result != "submitted" {
		t.Fatal("explicit retry changed bytes or created another transaction")
	}
	t.Log("REAL_SUBMISSION_LOSS_PASS: one attempted submission, native mempool status, explicit identical-byte retry, no implicit rebuild/sign/retry")
	return result, nil
}

// Every ordinary successful publication checks both directions of the index.
// These checks read the original service API; they never call ledger methods.
func (c *compactLive) checkPublicationLinks(p *xap.PreparedAction, receipt indexapi.TransactionResponse) {
	c.t.Helper()
	env, err := p.Envelope()
	compactOK(c.t, err)
	body, err := txcore.ParseEnvelope(env, c.network.Budget)
	compactOK(c.t, err)
	if len(receipt.Actions) != 1 {
		c.t.Fatal("accepted carrier result missing")
	}
	a := receipt.Actions[0]
	if !bytes.Equal(a.Envelope, p.Bytes()) || a.TxID != indexapi.Hex(p.TxID()) || len(a.SUTXOIDs) != len(p.SUTXOIDs()) || len(a.Inputs) != len(p.InputIDs()) || len(a.Inputs) != len(body.Inputs) {
		c.t.Fatal("host transaction omitted exact action/NoteID relations")
	}
	for i, in := range body.Inputs {
		if a.Inputs[i] != in.ID.String() {
			c.t.Fatal("transaction input reference mismatch", a.Inputs[i], in.ID.String())
		}
	}
	for i, id := range p.SUTXOIDs() {
		if a.SUTXOIDs[i] != indexapi.Hex(id) {
			c.t.Fatal("transaction output identity mismatch")
		}
		pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{SUTXOID: indexapi.Hex(id)})
		compactOK(c.t, err)
		if !pub.Current || pub.HostTxID != receipt.HostTxID || pub.Chain != receipt.Chain || pub.TxID != a.TxID || pub.Output != uint32(i) || !bytes.Equal(pub.Envelope, p.Bytes()) {
			c.t.Fatal("NoteID publication lookup disagrees with native transaction", pub)
		}
	}
}
