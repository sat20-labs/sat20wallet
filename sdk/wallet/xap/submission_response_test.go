package xap_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/indexapi"
)

func (c *compactLive) checkSubmissionResponses(t *testing.T) {
	if c.firstSigned == nil {
		t.Fatal("missing actual first signed transaction")
	}
	signed := c.firstSigned
	id := strings.TrimPrefix(signed.HostTxID(), "0x")
	// Deliberately resend the SAME already mined native transaction, never a new
	// nonce, fee input or XAP transfer, while corrupting only its acknowledgement.
	for _, mode := range []string{"txid", "genesis", "instance", "chain", "claims-xap-success", "trailing"} {
		client := c.mutatedClient("/v1/xap/broadcast", func(raw []byte) ([]byte, error) {
			var out indexapi.BroadcastResponse
			if err := json.Unmarshal(raw, &out); err != nil {
				return nil, err
			}
			if out.HostTxID != id {
				t.Fatal("native rebroadcast response missing before fault injection")
			}
			switch mode {
			case "txid":
				out.HostTxID = strings.Repeat("f", 64)
			case "genesis":
				out.Genesis = strings.Repeat("f", 64)
			case "instance":
				out.Instance = strings.Repeat("f", 64)
			case "chain":
				out.Chain = 258
			case "claims-xap-success":
				out.Result = "accepted"
			}
			b, err := json.Marshal(out)
			if mode == "trailing" {
				b = append(b, []byte("{}")...)
			}
			return b, err
		})
		out, err := client.RebroadcastSigned(c.ctx, 2, signed)
		if !errors.Is(err, xap.ErrBroadcastUnknown) || out.Result != "unknown" || out.HostTxID != id {
			t.Fatal("forged acknowledgement became success or lost original txid", mode, out, err)
		}
	}
	var good indexapi.TransactionResponse
	for _, pub := range c.publications {
		r, err := c.client.TransactionStatus(c.ctx, pub.Chain, pub.HostTxID)
		compactOK(t, err)
		if r.XAPState == "accepted" && len(r.Actions) == 1 && len(r.Actions[0].SUTXOIDs) > 0 {
			good = r
			break
		}
	}
	if good.View == nil {
		t.Fatal("no real accepted publication for response validation")
	}
	for _, mode := range []string{"pending-accepted", "reverted-accepted", "wrong-id", "wrong-genesis", "wrong-instance", "wrong-chain", "bad-reason", "missing-view", "wrong-view", "false-stable", "wrong-block", "rejected-with-action", "unknown-with-view", "excess-actions", "duplicate-carrier", "changed-envelope", "changed-noteid", "changed-inputid"} {
		client := c.mutatedClient("/v1/xap/transaction", func(raw []byte) ([]byte, error) {
			var out indexapi.TransactionResponse
			if err := json.Unmarshal(raw, &out); err != nil {
				return nil, err
			}
			if out.XAPState != "accepted" || len(out.Actions) != 1 || out.View == nil {
				t.Fatal("actual receipt changed before injected fault")
			}
			switch mode {
			case "pending-accepted":
				out.HostState = "pending"
				out.Block = nil
			case "reverted-accepted":
				out.HostState = "reverted"
			case "wrong-id":
				out.HostTxID = strings.Repeat("f", 64)
			case "wrong-genesis":
				out.Genesis = strings.Repeat("f", 64)
			case "wrong-instance":
				out.Instance = strings.Repeat("f", 64)
			case "wrong-chain":
				out.Chain = 258
			case "bad-reason":
				out.XAPState = "rejected"
				out.Actions[0].State = "rejected"
				out.Actions[0].TxID = ""
				out.Actions[0].SUTXOIDs = nil
				out.Actions[0].Reason = "arbitrary"
			case "missing-view":
				out.View = nil
			case "wrong-view":
				out.View.Instance = strings.Repeat("f", 64)
			case "false-stable":
				out.Stable = !out.Stable
			case "wrong-block":
				out.Block.Height = 1 << 29
			case "rejected-with-action":
				out.XAPState = "rejected"
				out.Actions[0].State = "rejected"
				out.Actions[0].Reason = "invalid_action"
			case "unknown-with-view":
				out.HostState = "unknown"
				out.Block = nil
				out.XAPState = "unobserved"
				out.Actions = nil
			case "excess-actions":
				out.Actions = make([]indexapi.CarrierResult, indexapi.MaxItems+1)
			case "duplicate-carrier":
				out.Actions = append(out.Actions, out.Actions[0])
			case "changed-envelope":
				out.Actions[0].Envelope[0] ^= 1
			case "changed-noteid":
				out.Actions[0].SUTXOIDs[0] = strings.Repeat("f", 64)
			case "changed-inputid":
				out.Actions[0].Inputs = append(out.Actions[0].Inputs, strings.Repeat("f", 64))
			}
			return json.Marshal(out)
		})
		out, err := client.TransactionStatus(c.ctx, good.Chain, good.HostTxID)
		if err == nil || out.View != nil || len(out.Actions) != 0 {
			t.Fatal("forged transaction association/status exposed as usable", mode, out, err)
		}
	}
	for _, mode := range []string{"wrong-note", "wrong-id-list", "bad-txid", "changed-action", "changed-envelope"} {
		client := c.mutatedClient("/v1/xap/publication", func(raw []byte) ([]byte, error) {
			var out indexapi.PublicationResponse
			if err := json.Unmarshal(raw, &out); err != nil {
				return nil, err
			}
			switch mode {
			case "wrong-note":
				out.SUTXOID = strings.Repeat("f", 64)
			case "wrong-id-list":
				out.SUTXOIDs[0] = strings.Repeat("f", 64)
			case "bad-txid":
				out.HostTxID = "broken"
			case "changed-action":
				out.TxID = strings.Repeat("f", 64)
			case "changed-envelope":
				out.Envelope = []byte{0}
			}
			return json.Marshal(out)
		})
		if _, err := client.NotePublication(c.ctx, indexapi.PublicationRequest{SUTXOID: good.Actions[0].SUTXOIDs[0]}); err == nil {
			t.Fatal("forged reverse association accepted", mode)
		}
	}
	q := indexapi.BroadcastRequest{HostQuery: good.HostQuery, SignedTransaction: []byte{1}}
	raw, err := json.Marshal(q)
	compactOK(t, err)
	for _, tc := range []struct {
		name    string
		body    []byte
		content string
		code    int
	}{
		{"url", append(bytes.Clone(raw[:len(raw)-1]), []byte(`,"url":"http://unconfigured/"}`)...), "application/json", 400},
		{"method", append(bytes.Clone(raw[:len(raw)-1]), []byte(`,"method":"unsafe"}`)...), "application/json", 400},
		{"trailing", append(bytes.Clone(raw), []byte(` {}`)...), "application/json", 400},
		{"text", raw, "text/plain", 400},
		{"oversize", bytes.Repeat([]byte(" "), indexapi.MaxRequestBytes+1), "application/json", 413},
	} {
		req, e := http.NewRequestWithContext(c.ctx, http.MethodPost, c.endpoint+"/v1/xap/broadcast", bytes.NewReader(tc.body))
		compactOK(t, e)
		req.Header.Set("Content-Type", tc.content)
		res, e := http.DefaultClient.Do(req)
		compactOK(t, e)
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != tc.code {
			t.Fatal("proxy/unsigned request bypassed handler boundary", tc.name, res.StatusCode)
		}
	}
	t.Log("ACTUAL_SERVICE_RESPONSE_SAFETY_PASS: exact txid retention; malformed acknowledgements, statuses, NoteID mappings and proxy requests rejected")
}
