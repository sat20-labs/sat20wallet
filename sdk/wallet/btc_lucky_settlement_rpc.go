package wallet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/sat20-labs/indexer/share/btclucky"
)

// The template binding is always fetched from the configured provider, even
// if the wallet is using a fallback to verify ordinary Bitcoin facts.
func readBTCLuckySettlementInfo(ctx context.Context, baseURL string) (*btclucky.InfoResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/btc/lucky/info", nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("BTC lucky info HTTP status %d", resp.StatusCode)
	}
	var result btclucky.APIResponse[*btclucky.InfoResponse]
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if result.Code != 0 || result.Data == nil {
		return nil, fmt.Errorf("BTC lucky info unavailable: %s", result.Msg)
	}
	if result.Data.Service.CoinbaseMaturity == 0 {
		result.Data.Service.CoinbaseMaturity = 100 // same default as the template backend
	}
	return result.Data, nil
}

// Bind only this Lucky pass to the monitor's cancellation. Ordinary callers
// continue using the existing client and failover behavior unchanged.
type btcLuckyHTTP struct {
	ctx      context.Context
	client   ContextHttpClient
	failover bool
}

func (h *btcLuckyHTTP) SendGetRequest(url *URL) ([]byte, error) {
	data, err := h.client.SendGetRequestContext(h.ctx, url)
	h.failover = h.failover || shouldSwitchIndexer(err)
	return data, err
}

func (h *btcLuckyHTTP) SendPostRequest(url *URL, body []byte) ([]byte, error) {
	data, err := h.client.SendPostRequestContext(h.ctx, url, body)
	h.failover = h.failover || shouldSwitchIndexer(err)
	return data, err
}

func btcLuckyIndexerWithContext(ctx context.Context, source IndexerRPCClient) (IndexerRPCClient, *btcLuckyHTTP) {
	client, ok := source.(*IndexerClient)
	if !ok || client.RESTClient == nil {
		return source, nil
	}
	transport, ok := client.Http.(ContextHttpClient)
	if !ok {
		return source, nil
	}
	bound := &btcLuckyHTTP{ctx: ctx, client: transport}
	local := *client.RESTClient
	local.Http = bound
	return &IndexerClient{&local}, bound
}
