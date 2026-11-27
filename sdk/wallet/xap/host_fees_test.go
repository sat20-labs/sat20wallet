package xap_test

import (
	"bytes"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"testing"

	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Fault injection wraps the actual configured Indexer response. Successful
// queries, source history, proofs and host signatures are never mocked.
type xapRoundTrip func(*http.Request) (*http.Response, error)

func (f xapRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func (c *compactLive) mutatedClient(path string, change func([]byte) ([]byte, error)) *xap.IndexClient {
	transport := xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil || req.URL.Path != path {
			return res, err
		}
		raw, err := io.ReadAll(io.LimitReader(res.Body, indexapi.MaxBytes+1))
		res.Body.Close()
		if err != nil {
			return nil, err
		}
		raw, err = change(raw)
		if err != nil {
			return nil, err
		}
		res.Body = io.NopCloser(bytes.NewReader(raw))
		res.ContentLength = int64(len(raw))
		res.Header.Set("Content-Length", strconv.Itoa(len(raw)))
		return res, nil
	})
	client, err := xap.NewIndexClient(c.endpoint, c.instance, transport)
	compactOK(c.t, err)
	return client
}
func (c *compactLive) checkAction(slot byte) *xap.PreparedAction {
	g := c.gasCoins[slot]
	c.mature(g)
	fee := c.fee(slot, envelope.Transfer, []int{1}, []int{1, 1}, 0, 0)
	amount := c.amount(g, c.gasRef)
	amount.Sub(amount, new(big.Int).Add(fee, big.NewInt(10)))
	return c.prepare(xap.CompactRequest{Chain: c.chain(slot), Inputs: []xap.CompactSpend{c.spend(g, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(10), slot, 4), c.one(c.gasRef, amount, slot, 3)}})
}
func (c *compactLive) runCarrierChecks() {
	run := func(name string, fn func(*testing.T)) {
		if !c.t.Run(name, fn) {
			c.t.FailNow()
		}
	}
	run("BitcoinCarrier/signature", c.checkBitcoinCarrier)
	run("BitcoinCarrier/invalid-funding", c.checkBitcoinFunding)
	run("BitcoinCarrier/mutation-and-view", c.checkBitcoinMutation)
	run("SatoshiNetCarrier/signature", c.checkSNCarrier)
	run("SatoshiNetCarrier/invalid-funding", c.checkSNFunding)
	run("SatoshiNetCarrier/mutation-and-view", c.checkSNMutation)
	run("Canceled-and-nil-client", c.checkCanceledCarrier)
	p := c.checkAction(2)
	network := xap.EthereumNetwork{ChainID: big.NewInt(1337), Genesis: strings.TrimPrefix(c.ethID.Genesis, "0x")}
	budget := xap.EthereumFeeBudget{Nonce: 7, GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: big.NewInt(5000000000000000)}
	run("EthereumCarrier/signature", func(t *testing.T) { c.checkEthereumCarrier(t, p, network, budget) })
	run("EthereumCarrier/identity-drift", func(t *testing.T) { c.checkEthereumDrift(t, p, network, budget) })
	run("Host-fee-boundaries", func(t *testing.T) { c.checkHostFees(t, p) })
	run("Submission-response-boundaries", c.checkSubmissionResponses)
	run("EthereumCarrier/budget-mutation-view", func(t *testing.T) { c.checkEthereumInvalid(t, p, network, budget) })
	c.t.Log("CURRENT_PROTOCOL_CARRIER_SAFETY_PASS: real NoteID action, preserved BTC/SN/ETH signer, funding, identity, fee, transport and changed-view checks")
}
func (c *compactLive) checkHostFees(t *testing.T, p *xap.PreparedAction) {
	status, err := c.client.Status(c.ctx)
	compactOK(t, err)
	genesis := strings.TrimPrefix(c.ethID.Genesis, "0x")
	q := indexapi.FeeRequest{HostQuery: indexapi.HostQuery{Instance: c.instance, Chain: 514, Genesis: genesis}, From: c.ethAddress, Payload: p.Bytes()}
	facts, err := c.client.QueryFeeFacts(c.ctx, q)
	compactOK(t, err)
	if facts.Ethereum == nil || facts.Ethereum.ChainID != "1337" {
		t.Fatal("actual ETH fee facts missing")
	}
	for _, mode := range []string{"instance", "genesis", "chain", "decimal-float", "nonce-leading-zero", "missing-eth", "head", "gas", "from", "mixed"} {
		if !t.Run(mode, func(t *testing.T) {
			client := c.mutatedClient("/v1/xap/host/fees", func(raw []byte) ([]byte, error) {
				var out indexapi.FeeResponse
				if e := json.Unmarshal(raw, &out); e != nil {
					return nil, e
				}
				if out.Ethereum == nil {
					t.Fatal("actual provider not reached")
				}
				switch mode {
				case "instance":
					out.Instance = strings.Repeat("f", 64)
				case "genesis":
					out.Genesis = strings.Repeat("f", 64)
				case "chain":
					out.Chain = 2
				case "decimal-float":
					out.Ethereum.BalanceWei = "9.007e15"
				case "nonce-leading-zero":
					out.Ethereum.Nonce = "07"
				case "missing-eth":
					out.Ethereum = nil
				case "head":
					out.Head.Height = -1
				case "gas":
					out.Ethereum.EstimatedGas = "1"
				case "from":
					out.Ethereum.From = "0x2222222222222222222222222222222222222222"
				case "mixed":
					out.Inputs = []indexapi.FeeOutput{{}}
				}
				return json.Marshal(out)
			})
			out, e := client.QueryFeeFacts(c.ctx, q)
			if e == nil || out.Ethereum != nil {
				t.Fatal("forged fee response exposed as usable", mode, e)
			}
		}) {
			t.FailNow()
		}
	}
	raw, err := json.Marshal(q)
	compactOK(t, err)
	for _, tc := range []struct {
		name string
		body []byte
		code int
	}{
		{"url", append(bytes.Clone(raw[:len(raw)-1]), []byte(`,"url":"http://unconfigured/"}`)...), 400},
		{"method", append(bytes.Clone(raw[:len(raw)-1]), []byte(`,"method":"unsafe"}`)...), 400},
		{"trailing", append(bytes.Clone(raw), []byte(` {}`)...), 400},
		{"oversize", bytes.Repeat([]byte(" "), indexapi.MaxRequestBytes+1), 413},
	} {
		req, e := http.NewRequestWithContext(c.ctx, http.MethodPost, c.endpoint+"/v1/xap/host/fees", bytes.NewReader(tc.body))
		compactOK(t, e)
		req.Header.Set("Content-Type", "application/json")
		res, e := http.DefaultClient.Do(req)
		compactOK(t, e)
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != tc.code {
			t.Fatal("RPC proxy/request bounds accepted", tc.name, res.StatusCode)
		}
	}
	btcGenesis := ""
	for _, h := range status.Identity.Hosts {
		if h.Chain == 2 {
			btcGenesis = h.Genesis
		}
	}
	bq := indexapi.FeeRequest{HostQuery: indexapi.HostQuery{Instance: c.instance, Chain: 2, Genesis: btcGenesis}, Inputs: []indexapi.FeeInput{{PreviousTransaction: c.funding[0], OutputIndex: c.fundIndex[0]}}}
	for _, mode := range []string{"valid", "wrong-txid", "wrong-value", "wrong-script", "false-asset-guarantee"} {
		client := c.mutatedClient("/v1/xap/host/fees", func(raw []byte) ([]byte, error) {
			var out indexapi.FeeResponse
			if e := json.Unmarshal(raw, &out); e != nil {
				return nil, e
			}
			if len(out.Inputs) != 1 {
				t.Fatal("actual BTC provider response missing")
			}
			switch mode {
			case "wrong-txid":
				out.Inputs[0].HostTxID = strings.Repeat("f", 64)
			case "wrong-value":
				out.Inputs[0].ValueSat = "1"
			case "wrong-script":
				out.Inputs[0].PkScript[3] ^= 1
			case "false-asset-guarantee":
				out.Inputs[0].NativeAssetsChecked = true
			}
			return json.Marshal(out)
		})
		out, e := client.QueryFeeFacts(c.ctx, bq)
		if mode == "valid" {
			if e != nil || len(out.Inputs) != 1 {
				t.Fatal("BTC actual fee facts", e)
			}
		} else if e == nil || len(out.Inputs) != 0 {
			t.Fatal("forged BTC prevout accepted", mode, e)
		}
	}
}
