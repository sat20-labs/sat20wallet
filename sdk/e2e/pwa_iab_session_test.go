package e2e

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Called only by the existing FreshAccount preparation. Keep its original
// TestMain lock and both live peers for the entire interactive acceptance.
func holdPWARegtestIAB(t *testing.T, network *realSatoshiNet, miningAddr string) {
	t.Helper()
	require.Equal(t, "darwin", runtime.GOOS)
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	_, preload := os.LookupEnv("NODE_OPTIONS")
	require.False(t, preload, "cannot start the PWA preview with NODE_OPTIONS set")
	run := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
	require.True(t, filepath.IsAbs(run))
	work := filepath.Join(filepath.Dir(run), "iab-session")
	require.NoError(t, os.Mkdir(work, 0700))

	l1, err := url.Parse(os.Getenv("SAT20_REAL_L1_INDEXER"))
	require.NoError(t, err)
	require.Equal(t, "http", l1.Scheme)
	require.Equal(t, "127.0.0.1", l1.Hostname())
	require.Equal(t, "/btc/regtest", l1.Path)
	require.Nil(t, l1.User)
	core, err := network.Core.IndexerURL("regtest")
	require.NoError(t, err)
	requireBrowserSDKPWARegtestOrigin(t, network)
	_, source, _, ok := runtime.Caller(0)
	require.True(t, ok)
	sdk := filepath.Dir(filepath.Dir(source))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	wasm, runtimeJS := buildPWAWalletRuntime(t, ctx, sdk)
	cancel()

	// This existing local controller verifies/matures real test transactions.
	// The browser preview does not expose it or any mnemonic in its config.
	control := startSDKPWARegtestBitcoinController(t, miningAddr, func(address string, blocks int) {
		mineSDKPWARegtestL1WithoutWalletManager(t, address, blocks)
	})
	writeSDKPWARegtestPrivateJSON(t, work, "chain-control.json", map[string]string{"url": control})
	cfg := writeSDKPWARegtestPrivateJSON(t, work, "preview-input.json", map[string]any{
		"port": sdkPWARegtestBrowserPort(t), "indexerL1": l1.String(), "indexerL2": core,
		"peers": []string{
			"b@" + network.Bootstrap.nodePubKey + "@http://" + network.Bootstrap.stpAddr + "/regtest",
			"s@" + network.Core.nodePubKey + "@http://" + network.Core.stpAddr + "/regtest",
		},
		"wasm": wasm, "runtime": runtimeJS,
	})
	node, err := exec.LookPath("node")
	require.NoError(t, err)
	deadline, ok := t.Deadline()
	require.True(t, ok, "interactive acceptance requires a bounded Go test")
	session, stop := context.WithDeadline(context.Background(), deadline.Add(-90*time.Second))
	defer stop()
	cmd := exec.CommandContext(session, node, "scripts/verify/iab-regtest-preview.mjs", cfg)
	cmd.Dir = filepath.Join(sdk, "..", "pwa")
	log, err := os.OpenFile(filepath.Join(work, "preview.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Cancel = func() error {
		return os.WriteFile(filepath.Join(work, "stop"), nil, 0600)
	}
	cmd.WaitDelay = 30 * time.Second
	t.Logf("iab_regtest_live_receipt_dir: %s", work)
	require.NoError(t, cmd.Run(), "IAB preview did not close normally; kept the private session")
	require.NoError(t, session.Err(), "the session expired before a normal end-of-run request")
	var closed struct {
		Event  string
		Status string
	}
	raw, err := os.ReadFile(filepath.Join(work, "closed.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &closed))
	require.Equal(t, "iab-regtest-closed", closed.Event)
	require.Equal(t, "confirmed", closed.Status)
	t.Log("iab_regtest_session_closed")
}
