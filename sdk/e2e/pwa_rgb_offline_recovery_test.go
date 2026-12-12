//go:build pwa

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/satoshinet/btcjson"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

const (
	rgbOfflineCloseFeature = "rgb-offline-close"
	rgbOfflineCloseEnv     = "SAT20_REAL_PWA_RGB_OFFLINE_CLOSE"
	rgbOfflineCloseCase    = "RGB PWA: recover the exact asset after an offline client misses Core force close"
)

func TestPWARegtestRGBOfflineCloseBrowser(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" || os.Getenv(rgbOfflineCloseEnv) != "1" {
		t.Skip("use only the exact owned pwa-rgb-offline-force-close workspace stage")
	}
	rgbOfflineScope(t)
	runSDKPWARealRegtestBrowser(t, rgbOfflineCloseFeature)
}

func rgbOfflineScope(t *testing.T) {
	t.Helper()
	require.Equal(t, "TestPWARegtestRGBOfflineCloseBrowser", t.Name())
	require.Equal(t, "1", os.Getenv(rgbOfflineCloseEnv))
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.Empty(t, os.Getenv(pwaSharedRequestEnv))
	require.True(t, pwaPOSFromFirst(t), "offline RGB recovery uses the owned H1 network")
}

// Keep the existing post-splice readiness proof. No SDK wallet manager is
// needed after the browser starts, including while the test account is offline.
func startRGBOfflineBitcoin(t *testing.T, address string, network *realSatoshiNet, channel string) string {
	t.Helper()
	rgbOfflineScope(t)
	require.Len(t, network.Nodes, 2)
	require.NotSame(t, network.Core, network.Bootstrap)
	require.Nil(t, network.rgbDepositFork)
	coreLog := filepath.Join(os.Getenv("SAT20_REAL_REGTEST_RUNTIME"), "nodes-anchor", "core", "btcd.stdout.log")
	require.True(t, filepath.IsAbs(coreLog))
	require.Equal(t, coreLog, network.Core.logFile)
	script, err := wallet.GetPkScriptFromAddress(channel)
	require.NoError(t, err)
	peer := &rgbPeerReadyLog{path: coreLog, channel: channel, script: hex.EncodeToString(script)}
	t.Cleanup(func() {
		if peer.file != nil {
			_ = peer.file.Close()
		}
	})
	return startSDKPWARegtestBitcoinControllerInternal(t, address,
		func(addr string, count int) { mineSDKPWARegtestL1WithoutWalletManager(t, addr, count) },
		nil, nil, peer, network)
}

type rgbOfflineRequest struct {
	Channel string `json:"channel"`
	Anchor  string `json:"anchor,omitempty"`
	Parent  string `json:"parent,omitempty"`
	Burn    string `json:"burn,omitempty"`
}

func startRGBOfflineClose(t *testing.T, network *realSatoshiNet, channel string) map[string]string {
	t.Helper()
	rgbOfflineScope(t)
	require.NotNil(t, network)
	require.Len(t, network.Nodes, 2)
	require.NotNil(t, network.Core)
	require.NotNil(t, network.Bootstrap)
	require.NotSame(t, network.Core, network.Bootstrap)
	require.Equal(t, "core", network.Core.role)
	require.NotEmpty(t, channel)
	require.NotEqual(t, network.Core.stpAddr, network.Core.managementAddr)
	for _, address := range []string{network.Core.stpAddr, network.Core.managementAddr} {
		host, port, err := net.SplitHostPort(address)
		require.NoError(t, err)
		require.True(t, net.ParseIP(host).IsLoopback() && port != "", "Core endpoint must be owned loopback")
	}
	script, err := wallet.GetPkScriptFromAddress(channel)
	require.NoError(t, err)
	require.NotEmpty(t, script)
	var key [32]byte
	_, err = rand.Read(key[:])
	require.NoError(t, err)
	token := hex.EncodeToString(key[:])
	var closeAttempted, closed bool
	var original rgbOfflineRequest
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Sat20-Offline-Token")), []byte(token)) != 1 {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/force-close":
			var req rgbOfflineRequest
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			dec.DisallowUnknownFields()
			if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Channel != channel ||
				!rgbPeerTxID.MatchString(req.Anchor) || !rgbPeerTxID.MatchString(req.Parent) ||
				!rgbPeerTxID.MatchString(req.Burn) || req.Anchor == req.Burn || req.Parent == req.Burn || req.Parent == req.Anchor {
				http.Error(w, "invalid private RGB recovery scope", http.StatusBadRequest)
				return
			}
			if closeAttempted {
				http.Error(w, "owned Core close was already attempted", http.StatusConflict)
				return
			}
			anchor := rgbOfflineL2Match(network, req.Anchor)
			if anchor == nil || len(anchor.Vout) == 0 || anchor.Vout[0].N != 0 ||
				anchor.Vout[0].ScriptPubKey.Hex != hex.EncodeToString(script) {
				http.Error(w, "both owned nodes must verify the exact original channel anchor", http.StatusPreconditionFailed)
				return
			}
			closeAttempted = true // No retry or alternative parent even if the result is uncertain.
			ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
			defer cancel()
			if !rgbOfflineCoreClose(ctx, network.Core.managementAddr, req) {
				http.Error(w, "real Core did not return the exact signed parent and burn", http.StatusBadGateway)
				return
			}
			original, closed = req, true
			_ = json.NewEncoder(w).Encode(map[string]bool{"exact": true})
		case "/release-evidence":
			if !closed {
				http.Error(w, "no owned Core close receipt", http.StatusConflict)
				return
			}
			burn := rgbOfflineL2Match(network, original.Burn)
			matches := 0
			if burn != nil {
				for _, input := range burn.Vin {
					if input.Txid == original.Anchor && input.Vout == 0 {
						matches++
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"confirmed": burn != nil, "exact_input": matches == 1})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return map[string]string{
		"url": server.URL, "token": token,
		"corePeer": "http://" + network.Core.stpAddr + "/regtest",
	}
}

func rgbOfflineL2Match(network *realSatoshiNet, id string) *btcjson.TxRawResult {
	hash, err := chainhash.NewHashFromStr(id)
	if err != nil || !rgbPeerTxID.MatchString(id) {
		return nil
	}
	a, errA := network.Core.Client.GetRawTransactionVerbose(hash)
	b, errB := network.Bootstrap.Client.GetRawTransactionVerbose(hash)
	if errA != nil || errB != nil || a == nil || b == nil || a.Txid != id || b.Txid != id ||
		a.Confirmations < 1 || b.Confirmations < 1 || a.Hex == "" || a.Hex != b.Hex ||
		a.BlockHash == "" || a.BlockHash != b.BlockHash {
		return nil
	}
	return a
}

func rgbOfflineCoreClose(ctx context.Context, host string, expected rgbOfflineRequest) bool {
	payload, err := json.Marshal(map[string]any{"channel": expected.Channel, "feeRate": 1, "force": true})
	if err != nil {
		return false
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+host+"/channel/close", bytes.NewReader(payload))
	if err != nil {
		return false
	}
	request.Header.Set("Content-Type", "application/json")
	c := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := c.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	var result struct {
		Code   *int   `json:"code"`
		Parent string `json:"closeTxId"`
		Burn   string `json:"deAnchorTxId"`
	}
	return response.StatusCode == http.StatusOK &&
		json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&result) == nil &&
		result.Code != nil && *result.Code == 0 && result.Parent == expected.Parent && result.Burn == expected.Burn
}
