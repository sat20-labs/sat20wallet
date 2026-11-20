package xap_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

type walletGoBalance struct {
	AssetKey string `json:"asset_key"`
	Chain    uint32 `json:"spend_chain"`
	Amount   string `json:"amount"`
}

func sortGoBalances(items []walletGoBalance) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].AssetKey != items[j].AssetKey {
			return items[i].AssetKey < items[j].AssetKey
		}
		return items[i].Chain < items[j].Chain
	})
}

func goWalletBalances(view satwallet.XAPSummary) []walletGoBalance {
	items := make([]walletGoBalance, 0, len(view.Assets))
	for _, item := range view.Assets {
		items = append(items, walletGoBalance{item.AssetKey, item.SpendChain, item.Amount})
	}
	sortGoBalances(items)
	return items
}

type walletGoDevice struct {
	manager *satwallet.Manager
	db      indexer.KVDB
}

func (d *walletGoDevice) close(t *testing.T) {
	t.Helper()
	if d.manager != nil {
		d.manager.Close()
		d.manager = nil
	}
	if d.db != nil {
		compactOK(t, d.db.Close())
		d.db = nil
	}
}

// All wallet scenarios call public Go APIs against the original real regtest
// indexer. No browser, WASM, injected balance, copied cache or direct sync call
// supplies the wallet under test with its holdings.
func (c *compactLive) runWalletGoChecks() string {
	c.t.Helper()
	_, err := c.syncManagerXAPComplete()
	compactOK(c.t, err)
	snapshot, err := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(c.t, err)
	if len(snapshot.Balances) < 2 {
		c.t.Fatal("Go wallet fixture requires actual business and Gas income")
	}
	expected := make([]walletGoBalance, 0, len(snapshot.Balances))
	for _, balance := range snapshot.Balances {
		amount, err := indexer.NewDecimalFromString(balance.Total, 0)
		compactOK(c.t, err)
		amount.Precision = int(balance.Precision)
		expected = append(expected, walletGoBalance{balance.AssetKey, balance.SpendChain, amount.String()})
	}
	sortGoBalances(expected)
	gasKey := indexapi.Hex(c.network.Policy.AssetKey())
	gas, err := c.client.Assets(c.ctx, indexapi.IDsRequest{IDs: []string{gasKey}})
	compactOK(c.t, err)
	if len(gas.Items) != 1 || gas.Items[0].Asset == nil || gas.Items[0].Asset.Naming == nil {
		c.t.Fatal("Go wallet fixture requires the real indexed Gas name")
	}
	gasName, gasChain := gas.Items[0].Asset.Naming.AssetName, c.appGasCoin.SUTXO.SpendChain
	if gasName != "xap:f:gas" || gas.Items[0].Asset.Naming.Ticker != "gas" {
		c.t.Fatal("Gas registration must expose its canonical XAP name")
	}
	cap := c.cap(0)
	wantRecipient := satwallet.XAPRecipient{Universe: indexapi.Hex(compactUniverse), OwnerRoot: indexapi.Hex(cap.OwnerRoot), ViewPublicKey: indexapi.Hex(cap.View)}
	upstream, err := url.Parse(c.endpoint)
	compactOK(c.t, err)
	if upstream.Hostname() != "127.0.0.1" {
		c.t.Fatal("Go wallet fixture requires the owned loopback indexer")
	}
	var scanBlocked, offline, secretLeak atomic.Bool
	var scans, broadcasts atomic.Int64
	scanBlocked.Store(true)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/xap/") {
			http.NotFound(w, r)
			return
		}
		if r.Body != nil {
			raw, readErr := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			_ = r.Body.Close()
			if readErr != nil {
				http.Error(w, "fixture request read failed", http.StatusBadRequest)
				return
			}
			text := strings.ToLower(string(raw))
			for _, token := range []string{personalTestMnemonic, "spendsecret", "viewsecret", "senderrecovery", `"seed"`, `"rho"`} {
				if strings.Contains(text, token) {
					secretLeak.Store(true)
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		if strings.HasPrefix(r.URL.Path, "/v1/xap/broadcast") {
			broadcasts.Add(1)
		}
		isScan := strings.HasPrefix(r.URL.Path, "/v1/xap/compact/block")
		if isScan {
			scans.Add(1)
		}
		// Only transport availability is controlled; successful data is always
		// forwarded unchanged from the live original indexer.
		if offline.Load() || isScan && scanBlocked.Load() {
			http.Error(w, "owned fixture transport unavailable", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	c.t.Cleanup(server.Close)
	config := c.compactAppXAPConfig()
	config.Endpoint = server.URL
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Minute)
	defer cancel()
	open := func(t *testing.T, path string) *walletGoDevice {
		t.Helper()
		cfg := c.appManagerConfig(path)
		cfg.XAP = &config
		// Empty L1/L2 hosts deliberately keep account discovery unconfigured;
		// the explicit loopback bootstrap peer prevents external fallback.
		db := satwallet.NewKVDB(path)
		if db == nil {
			t.Fatal("open owned Go wallet database")
		}
		device := &walletGoDevice{db: db}
		c.t.Cleanup(func() { device.close(c.t) })
		device.manager = satwallet.NewManager(cfg, db)
		if device.manager == nil {
			t.Fatal("construct owned Go wallet Manager")
		}
		device.manager.Start()
		return device
	}
	ready := func(t *testing.T, m *satwallet.Manager) satwallet.XAPSummary {
		t.Helper()
		deadline := time.Now().Add(90 * time.Second)
		var result satwallet.XAPSummary
		var queryErr error
		for time.Now().Before(deadline) {
			result, queryErr = m.XAPSummary(ctx, "")
			if queryErr == nil {
				if result.Sync.State != "ready" {
					t.Fatalf("incomplete summary claimed success: %+v", result.Sync)
				}
				return result
			}
			if !errors.Is(queryErr, indexapi.ErrNotReady) && !errors.Is(queryErr, indexapi.ErrChanged) && !errors.Is(queryErr, satwallet.ErrXAPScopeChanged) {
				t.Fatalf("automatic scan failed: %v, state=%+v", queryErr, result.Sync)
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(200 * time.Millisecond):
			}
		}
		t.Fatalf("automatic scan did not complete: %v, state=%+v", queryErr, result.Sync)
		return result
	}
	assertBalances := func(t *testing.T, view satwallet.XAPSummary) {
		t.Helper()
		for _, item := range view.Assets {
			if item.Protocol != "xap" || item.Type != "f" || item.Ticker == "" || strings.Contains(item.Ticker, "@") {
				t.Fatalf("XAP holding mislabeled or missing canonical name: %+v", item.AssetName)
			}
			if item.AssetKey == gasKey && item.Ticker != "gas" {
				t.Fatal("Gas holding mislabeled as another asset")
			}
		}
		if got := goWalletBalances(view); !reflect.DeepEqual(got, expected) {
			t.Fatalf("real recovered holdings differ: got=%+v want=%+v", got, expected)
		}
	}
	var cases []string
	run := func(name string, fn func(*testing.T)) {
		if !c.t.Run("GoWallet/"+name, fn) {
			c.t.FailNow()
		}
		cases = append(cases, name)
	}
	const password = "xap-go-owned-fixture"
	path := filepath.Join(c.dir, "wallet-go-primary-db")
	device := open(c.t, path)
	var recipient satwallet.XAPRecipient
	run("receive_unlocked_runtime", func(t *testing.T) {
		if _, err := device.manager.XAPReceive(0); err == nil {
			t.Fatal("cold runtime returned an XAP recipient")
		}
		_, err := device.manager.ImportWallet(personalTestMnemonic, password)
		compactOK(t, err)
		got, err := device.manager.XAPReceive(0)
		compactOK(t, err)
		if got != wantRecipient {
			t.Fatal("public receive API differs from the actual HD recipient")
		}
		wrong, err := envelope.NetworkUniverse(envelope.Mainnet)
		compactOK(t, err)
		if _, err := device.manager.XAPRecipient(indexapi.Hex(wrong)); err == nil {
			t.Fatal("regtest Manager accepted another environment Universe")
		}
		if _, err := device.manager.XAPReceive(1); !errors.Is(err, satwallet.ErrXAPScopeChanged) {
			t.Fatal("receive API implicitly switched/created another account", err)
		}
	})
	run("automatic_private_scan", func(t *testing.T) {
		incomplete, err := device.manager.XAPSummary(ctx, "")
		if err == nil || incomplete.Sync.State != "syncing" {
			t.Fatal("blocked scan did not return explicit incomplete state", err, incomplete.Sync)
		}
		scanBlocked.Store(false)
		assertBalances(t, ready(t, device.manager))
		if scans.Load() == 0 {
			t.Fatal("runtime did not request original compact history")
		}
	})
	run("ticker_and_chain_amount", func(t *testing.T) {
		ticker, err := device.manager.XAPTicker(ctx, gasName, gasKey)
		compactOK(t, err)
		if ticker.ID != gasKey || ticker.Naming == nil || ticker.Naming.AssetName != gasName {
			t.Fatal("public ticker API changed indexed identity")
		}
		amount, err := device.manager.XAPAmount(ctx, "", gasName, satwallet.AssetQuery{Chain: &gasChain, AssetKey: gasKey})
		compactOK(t, err)
		found := false
		for _, item := range ready(t, device.manager).Assets {
			if item.AssetKey == gasKey && item.SpendChain == gasChain {
				found = amount.AvailableAmt == item.AvailableAmt
			}
		}
		if !found {
			t.Fatal("chain-qualified amount differs from recovered Gas holdings")
		}
		if _, err = device.manager.XAPAmount(ctx, "", gasName, satwallet.AssetQuery{}); err == nil {
			t.Fatal("amount query accepted a missing execution chain")
		}
	})
	run("subaccount_without_dkvs", func(t *testing.T) {
		compactOK(t, device.manager.SwitchAccount(1))
		var err error
		recipient, err = device.manager.XAPReceive(1)
		compactOK(t, err)
		if recipient.OwnerRoot == wantRecipient.OwnerRoot || len(ready(t, device.manager).Assets) != 0 {
			t.Fatal("new local subaccount inherited account zero holdings or identity")
		}
		compactOK(t, device.manager.SwitchAccount(0))
		assertBalances(t, ready(t, device.manager))
	})
	run("preview_has_no_side_effects", func(t *testing.T) {
		logs, err := device.manager.GetOperationLogs()
		compactOK(t, err)
		locks, err := device.manager.GetLockedUtxoList("")
		compactOK(t, err)
		xapLocks, err := device.manager.XAPLockSnapshot(ctx, config.XAPConfig)
		compactOK(t, err)
		spendChain := uint32(2)
		selected, err := device.manager.XAPSelect(ctx, "", "0.01", gasName, satwallet.XAPSelectOptions{AssetQuery: satwallet.AssetQuery{Chain: &gasChain, AssetKey: gasKey}, Recipient: recipient, SpendChain: &spendChain})
		compactOK(t, err)
		plan := selected.Preview
		if len(selected.UTXOs) == 0 || len(selected.UTXOs) != len(plan.Inputs) || plan.Chain != gasChain || len(plan.Outputs) != 2 || plan.Outputs[0].OwnerRoot != recipient.OwnerRoot || plan.Outputs[0].SpendChain != spendChain || !plan.Outputs[1].Change {
			t.Fatalf("whole-basket preview mismatch: %+v", selected)
		}
		for i, input := range plan.Inputs {
			if selected.UTXOs[i] != input.ID {
				t.Fatal("selection omitted or changed a complete input basket")
			}
		}
		raw, err := json.Marshal(selected)
		compactOK(t, err)
		for _, token := range []string{"spendsecret", "viewsecret", "senderrecovery", `"seed"`, `"rho"`} {
			if strings.Contains(strings.ToLower(string(raw)), token) {
				t.Fatal("preview exposed a private field", token)
			}
		}
		afterLogs, err := device.manager.GetOperationLogs()
		compactOK(t, err)
		afterLocks, err := device.manager.GetLockedUtxoList("")
		compactOK(t, err)
		afterXAP, err := device.manager.XAPLockSnapshot(ctx, config.XAPConfig)
		compactOK(t, err)
		if !reflect.DeepEqual(logs, afterLogs) || !reflect.DeepEqual(locks, afterLocks) || !reflect.DeepEqual(xapLocks, afterXAP) || broadcasts.Load() != 0 {
			t.Fatal("preview wrote a log/lock or broadcast")
		}
	})
	run("restart_requires_unlock", func(t *testing.T) {
		device.close(t)
		device = open(t, path)
		if _, err := device.manager.XAPReceive(0); err == nil {
			t.Fatal("reopened runtime retained unlocked XAP capability")
		}
		if _, err := device.manager.UnlockWallet("wrong-fixture-password"); err == nil {
			t.Fatal("ordinary wallet unlock accepted a wrong password")
		}
		_, err := device.manager.UnlockWallet(password)
		compactOK(t, err)
		got, err := device.manager.XAPReceive(0)
		compactOK(t, err)
		if got != wantRecipient {
			t.Fatal("reopened wallet changed its XAP identity")
		}
		assertBalances(t, ready(t, device.manager))
	})
	run("offline_not_zero_balance", func(t *testing.T) {
		offline.Store(true)
		view, err := device.manager.XAPSummary(ctx, "")
		offline.Store(false)
		if err == nil || view.Sync.State != "unavailable" {
			t.Fatal("offline indexer was presented as an authoritative balance", err, view.Sync)
		}
		assertBalances(t, ready(t, device.manager))
	})
	run("clean_database_recovery", func(t *testing.T) {
		device.close(t)
		device = open(t, filepath.Join(c.dir, "wallet-go-restored-db"))
		_, err := device.manager.ImportWallet(personalTestMnemonic, password)
		compactOK(t, err)
		assertBalances(t, ready(t, device.manager))
		if broadcasts.Load() != 0 || secretLeak.Load() {
			t.Fatal("read/recovery scenarios broadcast or exposed a private field")
		}
		device.close(t)
	})
	report, err := json.MarshalIndent(map[string]any{"result": "PASS", "cases": cases, "broadcasts": broadcasts.Load(), "scan_requests": scans.Load(), "api": "public Go Manager", "wasm": "NOT_RUN", "chromium": "NOT_RUN", "pwa": "NOT_RUN", "signing_submission": "NOT_RUN"}, "", "  ")
	compactOK(c.t, err)
	safetySave(c.t, filepath.Join(c.dir, "wallet-go-report.json"), report)
	c.t.Log("XAP_GO_WALLET_READS_PASS: 8 public Go wallet scenarios, original three-chain indexer, automatic private scan, preview without locks/logs/broadcast, runtime restart and clean database restore")
	return "PASS: 8 public Go wallet read/preview scenarios; signing/submission NOT_RUN"
}
