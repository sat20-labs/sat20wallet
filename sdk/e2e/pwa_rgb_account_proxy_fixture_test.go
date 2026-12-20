//go:build pwa

package e2e

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/stretchr/testify/require"
)

const rgbAccountProxyFeature = "rgb-account-proxy"

const rgbBlindModeEnv = "SAT20_REAL_PWA_ACCOUNT_PROXY_RECHECK"

var rgbBlindLeaves = []string{
	"RGB PWA: Blind Proxy Invoice cold-reopens before ACK and broadcasts the original once",
	"RGB PWA: prepared Blind Proxy Invoice can continue after reopening from the pending list",
	"RGB PWA: one Witness Proxy batch cold-reopens and broadcasts once after both original recipients acknowledge",
	"RGB PWA: another confirmed asset sends while original Proxy intents remain protected",
}

var rgbAccountProxyCases = []string{
	"RGB PWA: two devices converge root and child RGB data on reconnect and sync the original child spend",
	"RGB PWA: Witness Proxy Invoice cold-reopens before ACK and broadcasts the original once",
	"RGB PWA: Witness Proxy Invoice receiver rejection releases the original inputs without broadcast",
}

func TestPWARegtestRGBAccountProxyBrowser(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" {
		t.Skip("use the explicit pwa-rgb-account-proxy workspace stage")
	}
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	runSDKPWARealRegtestBrowser(t, rgbAccountProxyFeature)
}

func prepareRGBAccountProxy(t *testing.T, payer, other *wallet.Manager, payerSeed string, mine func(string, int)) map[string]any {
	t.Helper()
	endpoint, err := url.Parse(os.Getenv("SAT20_REAL_ESPLORA"))
	require.NoError(t, err)
	ip := net.ParseIP(endpoint.Hostname())
	require.True(t, endpoint.Scheme == "http" && ip != nil && ip.IsLoopback() && endpoint.Port() != "" &&
		endpoint.User == nil && endpoint.RawQuery == "" && endpoint.Fragment == "", "use only the group's read-only Electrs")
	run := "rgb-account-proxy-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	owner := sdkPWARegtestSyntheticIdentity(t, run+"-owner")
	peer := sdkPWARegtestSyntheticIdentity(t, run+"-peer")
	positive := map[string]map[string]string{
		"sender": sdkPWARegtestSyntheticIdentity(t, run+"-positive-sender"), "receiver": sdkPWARegtestSyntheticIdentity(t, run+"-positive-receiver"),
	}
	negative := map[string]map[string]string{
		"sender": sdkPWARegtestSyntheticIdentity(t, run+"-negative-sender"), "receiver": sdkPWARegtestSyntheticIdentity(t, run+"-negative-receiver"),
	}
	derived := wallet.NewInternalWalletWithMnemonic(owner["mnemonic"], "", wallet.GetChainParam())
	require.NotNil(t, derived)
	require.Equal(t, owner["address"], derived.GetAddress())
	child := derived.GetAddressByIndex(1)
	derived.SetSubAccount(1)
	require.Equal(t, child, derived.GetAddress(), "prepare the same child scope that the browser will select")
	childScript, err := wallet.GetPkScriptFromAddress(child)
	require.NoError(t, err)
	owner["child_address"], owner["child_pk_script"] = child, hex.EncodeToString(childScript)
	beneficiaries := []map[string]string{owner, peer, {"address": child, "pk_script": owner["child_pk_script"]},
		positive["sender"], positive["receiver"], negative["sender"], negative["receiver"]}

	_, recheck := os.LookupEnv(rgbBlindModeEnv)
	extras := make(map[string]map[string]map[string]string)
	counts := make(map[string]int)
	newGroup := func(name string, second, alternate bool) {
		pair := map[string]map[string]string{
			"sender":   sdkPWARegtestSyntheticIdentity(t, run+"-"+name+"-sender"),
			"receiver": sdkPWARegtestSyntheticIdentity(t, run+"-"+name+"-receiver"),
		}
		if second {
			pair["secondReceiver"] = sdkPWARegtestSyntheticIdentity(t, run+"-"+name+"-second")
		}
		if alternate {
			pair["alternateReceiver"] = sdkPWARegtestSyntheticIdentity(t, run+"-"+name+"-alternate")
			counts[pair["sender"]["address"]] = 5
		}
		extras[name] = pair
		for _, role := range []string{"sender", "receiver", "secondReceiver", "alternateReceiver"} {
			if actor := pair[role]; actor != nil {
				beneficiaries = append(beneficiaries, actor)
			}
		}
	}
	var manualCold []map[string]map[string]string
	var manualBlindReceiver string
	if rgbManualColdSelected() {
		require.True(t, recheck)
		// The original leaves use this owned chain but distinct funded actors.
		beneficiaries = beneficiaries[:0]
		leaves := []string{"manual", "mixed"}
		switch os.Getenv(rgbBlindModeEnv) {
		case rgbManualFullColdMode:
			leaves = []string{"manual-full"}
		case rgbManualOfficialMode:
			leaves = []string{"manual-official"}
		case rgbManualColdBlindMode:
			leaves = []string{"manual-blind"}
		}
		for _, leaf := range leaves {
			pair := map[string]map[string]string{
				"sender":   sdkPWARegtestSyntheticIdentity(t, run+"-"+leaf+"-sender"),
				"receiver": sdkPWARegtestSyntheticIdentity(t, run+"-"+leaf+"-receiver"),
			}
			if leaf == "manual-blind" {
				manualBlindReceiver = pair["receiver"]["address"]
			}
			manualCold = append(manualCold, pair)
			beneficiaries = append(beneficiaries, pair["sender"], pair["receiver"])
			counts[pair["sender"]["address"]] = 8
		}
	}
	if !recheck {
		newGroup("blind-cold", false, false)
		newGroup("blind-prepared", false, false)
		newGroup("witness-batch", true, false)
		newGroup("isolation-prepared", false, true)
		newGroup("isolation-relayed", false, true)
		newGroup("isolation-batch", true, true)
	}

	_, err = payer.RecoverAccountManagementFromRootMnemonic(t.Context(), payerSeed, "regtest-acceptance-only")
	require.NoError(t, err)
	require.NoError(t, payer.SwitchAccount(0))
	const piece, count = int64(1_000_000), 3
	funding := int64(len(beneficiaries))*piece*count + 100_000
	for _, need := range counts {
		funding += int64(need-count) * piece
	}
	prepareRegtestPlainCoins(t, payer, other, 1, 0, funding, mine)
	client, ok := payer.GetIndexerRPCClient().(*wallet.IndexerRPCClientMgr)
	require.True(t, ok)
	seen := map[string]bool{payer.GetWallet().GetAddress(): true, other.GetWallet().GetAddress(): true}
	for _, beneficiary := range beneficiaries {
		address := beneficiary["address"]
		require.True(t, strings.HasPrefix(address, "bcrt1") && !seen[address], "every browser scope must use independent Regtest funding")
		seen[address] = true
		want := count
		if configured := counts[address]; configured != 0 {
			want = configured
		}
		txid, _, err := payer.BatchSendPlainSats(address, piece, want, 2, nil)
		require.NoError(t, err)
		confirmSDKPWARegtestL1SDKTransaction(t, payer, txid, mine)
		require.Eventually(t, func() bool {
			outputs := client.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
			if len(outputs) != want {
				return false
			}
			points := make(map[string]bool, want)
			for _, output := range outputs {
				if output == nil || !strings.HasPrefix(output.OutPoint, txid+":") || output.Value != piece || len(output.Assets) != 0 ||
					hex.EncodeToString(output.PkScript) != beneficiary["pk_script"] || points[output.OutPoint] {
					return false
				}
				status, err := client.GetBitcoinUTXOStatus(output.OutPoint)
				if err != nil || status == nil || status.Error != "" || status.Outpoint != output.OutPoint ||
					!status.Exists || !status.Unspent || status.Confirmations <= 0 ||
					status.Value != piece || status.PkScript != beneficiary["pk_script"] {
					return false
				}
				points[output.OutPoint] = true
			}
			return true
		}, rpcReadyTimeout, 250*time.Millisecond, "each browser scope needs distinct confirmed plain Bitcoin outputs")
		if address == manualBlindReceiver {
			beneficiary["plain_funding_txid"] = txid
		}
	}
	result := map[string]any{
		"rgbAccountSync":  map[string]any{"owner": owner, "peer": peer},
		"rgbProxyWallets": []map[string]map[string]string{positive, negative},
		"rgbProxy":        startPwaRGBProxy(t),
		"rgbProxyEsplora": endpoint.String(),
	}
	if len(extras) != 0 {
		result["rgbBlindWallets"] = extras
	}
	if rgbManualColdSelected() {
		expected := 2
		if mode := os.Getenv(rgbBlindModeEnv); mode == rgbManualFullColdMode || mode == rgbManualOfficialMode || mode == rgbManualColdBlindMode {
			expected = 1
		}
		require.Len(t, manualCold, expected)
		result["rgbManualCold"] = true
		result["rgbManualColdWallets"] = manualCold
		if os.Getenv(rgbBlindModeEnv) == rgbManualOfficialMode {
			runtime := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
			require.True(t, filepath.IsAbs(runtime))
			configPath := filepath.Join(runtime, "official-invoice-out.json")
			info, err := os.Lstat(configPath)
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular() && info.Mode().Perm() == 0o600)
			descriptor, script := newOfficialOutReceiver(t)
			writeSDKPWARegtestPrivateJSON(t, runtime, "official-invoice-out-wallet.json",
				map[string]string{"descriptor": descriptor, "script": hex.EncodeToString(script)})
			result["officialInvoiceOutPath"] = configPath
		}
	}
	return result
}

const rgbManualColdMode = "manual-cold"
const rgbManualFullColdMode = "manual-cold-full"
const rgbManualOfficialMode = "manual-cold-official"
const rgbManualColdBlindMode = "manual-cold-blind"
const rgbManualColdBlindCase = "RGB PWA: manual Blinded Invoice on an existing seal survives a same-revision cold reopen"
const rgbManualOfficialCase = "RGB PWA: official no-expiry manual Witness Invoice survives a same-revision cold reopen"
const rgbManualFullColdCase = "RGB PWA: full manual Witness Invoice without RGB change survives a same-revision cold reopen"

var rgbManualColdCases = []string{
	"RGB PWA: manual Invoice survives a same-revision cold reopen",
	"RGB PWA: relayed Proxy and manual Invoice survive one same-account cold reopen",
}

func rgbManualColdSelected() bool {
	mode := os.Getenv(rgbBlindModeEnv)
	return mode == rgbManualColdMode || mode == rgbManualFullColdMode || mode == rgbManualOfficialMode || mode == rgbManualColdBlindMode
}

// Add an observation overlay only to the chosen stage's private WASM. Each
// source addition copies data already read by an original business operation.
func bindRGBManualColdTrace(t *testing.T) func() {
	t.Helper()
	require.Equal(t, "linux", runtime.GOOS)
	require.Equal(t, "TestPWARegtestRGBAccountProxyBrowser", t.Name())
	require.NotEmpty(t, os.Getenv("SAT20_REAL_REGTEST_RUNTIME"))
	flags := strings.TrimSpace(os.Getenv("GOFLAGS"))
	require.True(t, flags == "" || flags == "-mod=readonly", "refuse another source override")
	_, source, _, ok := runtime.Caller(0)
	require.True(t, ok)
	wallet := filepath.Join(filepath.Dir(filepath.Dir(source)), "wallet")
	dir := t.TempDir()
	files := make(map[string]string)
	write := func(name string, edit func(string, func(string, string) string) string) {
		original := filepath.Join(wallet, name)
		input, err := os.ReadFile(original)
		require.NoError(t, err)
		text := string(input)
		replace := func(from, to string) string {
			require.Equal(t, 1, strings.Count(text, from), "observation boundary must match the reviewed SDK")
			text = strings.Replace(text, from, to, 1)
			return text
		}
		text = edit(text, replace)
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(text), 0600))
		files[original] = path
	}
	write("rgb11_account_provider.go", func(s string, r func(string, string) string) string {
		r("\t\"strings\"\n", "\t\"strings\"\n\t\"strconv\"\n\t\"sync/atomic\"\n\t\"syscall/js\"\n")
		r("\tvar warm []localRGB11Account\n", "\tvar warm []localRGB11Account\n\tvar observed []rgbColdObs\n")
		r("\t\tswitch notice.outcome {\n",
			"\t\tif rgbColdTest.match(notice, account) { observed = append(observed, rgbColdObs{notice.outcome, r.load(key).coldStartup == rgb11ColdAwaitAccount, rgbColdRev{seq: notice.aligned.seq, hash: notice.aligned.recordHash}}) }\n\t\tswitch notice.outcome {\n")
		s = r("\tfor _, account := range warm {\n",
			"\tfor _, proof := range observed { rgbColdTest.emit(proof) }\n\tfor _, account := range warm {\n")
		return s + rgbColdWasmTrace
	})
	write("account_module_sync.go", func(s string, r func(string, string) string) string {
		return r("\tchanged, err = p.importAccountPayload(entry, catalog, payload, deferToNotice, settlement...)\n",
			"\trgbColdTest.importing(catalog, entry.Provider, entry.Scope)\n\tchanged, err = p.importAccountPayload(entry, catalog, payload, deferToNotice, settlement...)\n")
	})
	write("rgb_lock_view.go", func(s string, r func(string, string) string) string {
		r("\tvar scope RGBLockScope\n\treleaseObservation := p.beginRGB11ReadObservation()\n",
			"\tvar scope RGBLockScope\n\tvar report func()\n\tdefer func() { if report != nil { report() } }()\n\treleaseObservation := p.beginRGB11ReadObservation()\n")
		return r("\treturn state, scope, rows, complete, nil\n",
			"\tif rgbColdTest != nil && scope.Network == \"regtest\" && scope.WalletID == rgbColdTest.wallet && scope.AccountIndex == 0 {\n"+
				"\t\tawait := scopeState.coldStartup == rgb11ColdAwaitAccount\n"+
				"\t\theld := scopeState.coldAligned != nil && scopeState.ReconciliationState == \"reorging\"\n"+
				"\t\treport = func() { fmtTraceRGBView(await, held) }\n\t}\n\treturn state, scope, rows, complete, nil\n")
	})
	data, err := json.Marshal(map[string]any{"Replace": files})
	require.NoError(t, err)
	overlay := filepath.Join(dir, "observe.json")
	require.NoError(t, os.WriteFile(overlay, data, 0600))
	originalFlags, hadFlags := os.LookupEnv("GOFLAGS")
	t.Setenv("GOFLAGS", strings.TrimSpace(flags+" -overlay="+overlay))
	return func() {
		if hadFlags {
			require.NoError(t, os.Setenv("GOFLAGS", originalFlags))
		} else {
			require.NoError(t, os.Unsetenv("GOFLAGS"))
		}
	}
}

const rgbColdWasmTrace = `
type rgbColdRev struct { seq uint64; hash string }
type rgbColdObs struct { kind accountSyncOutcome; pre bool; rev rgbColdRev }
type rgbColdProbe struct {
	root string
	wallet int64
	rev rgbColdRev
	importSeen atomic.Bool
}

// The pin is installed before WASM starts in the one controlled sender page.
// No js.Global arbitration, DB access or clock scheduling under business locks.
var rgbColdTest = newRGBColdProbe()
func newRGBColdProbe() *rgbColdProbe {
	p := js.Global().Get("__SAT20_E2E_MANUAL_COLD_PIN__")
	if p.Type() != js.TypeObject || p.IsNull() { return nil }
	get := func(k string) string {
		v := p.Get(k)
		if v.Type() != js.TypeString { return "" }
		return v.String()
	}
	wallet, a := strconv.ParseInt(get("wallet"), 10, 64)
	seq, b := strconv.ParseUint(get("seq"), 10, 64)
	root, hash := get("account"), get("etag")
	if a != nil || b != nil || wallet <= 0 || seq == 0 || root == "" || len(hash) != 64 { return nil }
	return &rgbColdProbe{root: root, wallet: wallet, rev: rgbColdRev{seq: seq, hash: hash}}
}
func (p *rgbColdProbe) match(n accountSyncNotice, a localRGB11Account) bool {
	return p != nil && n.accountID == p.root && n.walletID == p.wallet && n.accountIndex == 0 &&
		a.WalletID == p.wallet && a.AccountIndex == 0
}
func (p *rgbColdProbe) importing(c AccountManagedDataCatalog, provider, key string) {
	if p == nil || c.AccountID != p.root || c.Network != "regtest" { return }
	if provider == "wallets" {
		p.importSeen.Store(true)
		return
	}
	if provider == rgb11AccountManagedProviderID {
		for _, scope := range c.Scopes {
			if scope.WalletID == p.wallet && scope.AccountIndex == 0 && scope.ID() == key {
				p.importSeen.Store(true)
				return
			}
		}
	}
}
func (p *rgbColdProbe) emit(o rgbColdObs) {
	kind := "other"
	switch o.kind {
	case accountSyncAligned: kind = "aligned"
	case accountSyncApplied: kind = "applied"
	case accountSyncNoBackup: kind = "no-backup"
	}
	fmt.Printf("SAT20_PWA_MANUAL_COLD %s %t %t %t\n", kind, o.pre, o.rev == p.rev, p.importSeen.Load())
}
func fmtTraceRGBView(await, forkHeld bool) {
	fmt.Printf("SAT20_PWA_MANUAL_COLD view %t %t %t\n", await, rgbColdTest.importSeen.Load(), forkHeld)
}
`

func newOfficialOutReceiver(t *testing.T) (string, []byte) {
	t.Helper()
	var seed [32]byte
	_, err := rand.Read(seed[:])
	require.NoError(t, err)
	root, err := hdkeychain.NewMaster(seed[:], &chaincfg.RegressionNetParams)
	clear(seed[:])
	require.NoError(t, err)
	rootPub, err := root.ECPubKey()
	require.NoError(t, err)
	fingerprint := btcutil.Hash160(rootPub.SerializeCompressed())[:4]
	account := root
	for _, index := range []uint32{84, 1, 0} {
		account, err = account.Derive(hdkeychain.HardenedKeyStart + index)
		require.NoError(t, err)
	}
	public, err := account.Neuter()
	require.NoError(t, err)
	external, err := public.Derive(0)
	require.NoError(t, err)
	first, err := external.Derive(0)
	require.NoError(t, err)
	addr, err := first.Address(&chaincfg.RegressionNetParams)
	require.NoError(t, err)
	witness, err := btcutil.NewAddressWitnessPubKeyHash(addr.ScriptAddress(), &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(witness)
	require.NoError(t, err)
	return fmt.Sprintf("[%x/84h/1h/0h]%s/<0;1>/*", fingerprint, public.String()), script
}
