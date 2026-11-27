package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
)

const personalTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

type ethereumIdentity struct {
	ChainID string `json:"chain_id"`
	Genesis string `json:"genesis"`
	Version string `json:"client_version"`
	Mode    string `json:"mode"`
}
type ethereumReceipt struct {
	TransactionHash   string `json:"transactionHash"`
	TransactionIndex  string `json:"transactionIndex"`
	BlockHash         string `json:"blockHash"`
	BlockNumber       string `json:"blockNumber"`
	Status            string `json:"status"`
	GasUsed           string `json:"gasUsed"`
	EffectiveGasPrice string `json:"effectiveGasPrice"`
}

func ethQuantity(t *testing.T, s string) uint64 {
	t.Helper()
	if !strings.HasPrefix(s, "0x") || len(s) < 3 {
		t.Fatal("invalid hexadecimal quantity")
	}
	n, e := strconv.ParseUint(s[2:], 16, 64)
	if e != nil {
		t.Fatal(e)
	}
	return n
}
func regtestRunDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("XAP_QUERY_RUN_DIR")
	if dir == "" {
		t.Skip("requires the explicit SDK XAP node runner")
	}
	raw, e := os.ReadFile(filepath.Join(dir, "query-session"))
	if e != nil || string(raw) != "XAP-SDK-QUERY-REGTEST-1\n" {
		t.Fatal("not an owned XAP test directory")
	}
	return dir
}
func regtestRPC(t *testing.T, endpoint, method string, params []any, wallet bool, result any) {
	t.Helper()
	if e := regtestRPCOutcome(t, endpoint, method, params, wallet, result); e != nil {
		t.Fatal("owned node rejected control", method, e.Code, e.Message)
	}
}

type regtestRPCFailure struct {
	Code    int
	Message string
}

// Negative tests may capture a typed node rejection. A transport or JSON
// failure is never counted as a protocol rejection.
func regtestRPCOutcome(t *testing.T, endpoint, method string, params []any, wallet bool, result any) *regtestRPCFailure {
	t.Helper()
	u, e := url.Parse(endpoint)
	if e != nil || u.Hostname() != "127.0.0.1" {
		t.Fatal("not the owned loopback node")
	}
	if wallet {
		u.Path = "/wallet/carrier"
	}
	raw, e := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(raw))
	if e != nil {
		t.Fatal(e)
	}
	req.Header.Set("Content-Type", "application/json")
	res, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal("test control request failed", method)
	}
	defer res.Body.Close()
	var answer struct {
		Result json.RawMessage
		Error  *regtestRPCFailure
	}
	if e = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&answer); e != nil {
		t.Fatal("control JSON", method, e)
	}
	if answer.Error != nil {
		return answer.Error
	}
	if result == nil {
		t.Fatal("control response needs a concrete target", method)
	}
	if e = json.Unmarshal(answer.Result, result); e != nil {
		t.Fatal("control result", method, e)
	}
	return nil
}
func safetySave(t *testing.T, path string, raw []byte) {
	t.Helper()
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	_, we := f.Write(raw)
	ce := f.Close()
	if we != nil || ce != nil {
		t.Fatal(we, ce)
	}
}
func serviceLog(path string) string {
	f, e := os.Open(path)
	if e != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 512<<10))
	return string(b)
}
func prepareSatoshiNetFunding(t *testing.T) {
	dir := regtestRunDir(t)
	if os.Getenv("XAP_SDK_BTC_SN") != "1" {
		t.Fatal("explicit BTC/SN runner required")
	}
	root := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if root == nil {
		t.Fatal("wallet unavailable")
	}
	script, e := satwallet.GetP2TRpkScript(root.GetPubKeyByIndex(3))
	compactOK(t, e)
	safetySave(t, filepath.Join(dir, "sn-personal-script.hex"), []byte(fmt.Sprintf("%s\n", hex.EncodeToString(script))))
}
