//go:build darwin && xapnative

package xap_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
)

const compactFMarker = "XAP-SDK-BTC-NATIVE-F-1\n"

func requireCompactF(t *testing.T) string {
	t.Helper()
	if os.Getenv(compactNativeFMode) != "1" || os.Getenv("XAP_SDK_COMPACT") != "1" {
		t.Skip("explicit owned native F fixture required")
	}
	if runtime.GOOS != "darwin" || compactETMode() || os.Getenv(compactNativeMMode) == "1" || compactM2Enabled() ||
		os.Getenv("XAP_DEPLOYMENT") == "1" || os.Getenv("XAP_GAS_MULTIBATCH") == "1" || os.Getenv("XAP_PSXT") == "1" {
		t.Fatal("native F requires its isolated Darwin Compact fixture")
	}
	dir := regtestRunDir(t)
	phys, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	if filepath.Dir(phys) != "/private/tmp" || !strings.HasPrefix(filepath.Base(phys), "xap-sdk-btc-sn.") {
		t.Fatal("native F requires the fresh owned physical /private/tmp scenario")
	}
	checkCompactFOwned(t, phys, os.ModeDir, 0700)
	return dir
}

func checkCompactFOwned(t *testing.T, path string, kind, perms os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	compactOK(t, err)
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() || info.Mode().Type() != kind || info.Mode().Perm() != perms {
		t.Fatal("native F fixture artifact is not private and owned:", filepath.Base(path))
	}
}

// Separate offline fixture setup. No launcher or source service can generate a
// missing relation, and this entrypoint never writes outside its fresh scenario.
func TestCompactPrepareNativeF(t *testing.T) {
	dir := requireCompactF(t)
	prepareCompactRegtest(t, func(m *config.CompactParameters, path string) {
		f := compactNativeFShape()
		relation, bundle, digest, err := txcore.PrepareFullNativeCreationDevelopment(f, 1, m.Budget)
		compactOK(t, err)
		safetySave(t, filepath.Join(path, relation+".bin"), bundle)
		move := shape(envelope.Transfer, 0, []int{1}, []int{1})
		mr, mb, md, err := txcore.PrepareFullNativeMoveDevelopment(move, m.Budget)
		compactOK(t, err)
		safetySave(t, filepath.Join(path, mr+".bin"), mb)
		m.FullNativeProfiles = []config.FullNativeProfile{
			{Relation: relation, Shape: f, FullIndex: 1, Digest: digest},
			{Relation: mr, Shape: move, Digest: md},
		}
	})
	safetySave(t, filepath.Join(dir, "compact-native-f-session"), []byte(compactFMarker))
}

// Only exact explicit role and RPC bindings may be forwarded by an F caller.
// Existing M/warm helpers already omit the whole SATOSHINET_ namespace.
func compactFOmitEnv(entry string) bool {
	return strings.HasPrefix(entry, "SATOSHINET_") || strings.HasPrefix(entry, "XAP_NATIVE_") ||
		strings.HasPrefix(entry, "XAP_NETWORK_") || strings.HasPrefix(entry, "XAP_DEV_")
}

func compactFHTTP() *http.Transport {
	return &http.Transport{DisableKeepAlives: true, DisableCompression: true}
}

func compactFReadStatus(ctx context.Context, endpoint string) (indexapi.Status, error) {
	var status indexapi.Status
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil ||
		u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return status, indexapi.ErrRequest
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/v1/xap/status", nil)
	if err != nil {
		return status, err
	}
	client := &http.Client{Transport: compactFHTTP(), Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return status, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/json" {
		return status, indexapi.ErrNotReady
	}
	r := io.LimitedReader{R: res.Body, N: indexapi.MaxBytes + 1}
	d := json.NewDecoder(&r)
	d.DisallowUnknownFields()
	if err := d.Decode(&status); err != nil {
		return status, err
	}
	if d.Decode(new(any)) != io.EOF || r.N <= 0 {
		return status, indexapi.ErrRequest
	}
	return status, status.Validate()
}
