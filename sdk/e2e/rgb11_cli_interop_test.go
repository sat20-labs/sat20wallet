//go:build rgbcli

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/invoicing"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	rgbwallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

const (
	rgbCLISource      = "228058e8ecb60b708626837518211bb166715701"
	rgbCLIVersion     = "rgb-cmd 0.11.2-rc.3"
	rgbCLINIASHA      = "bd2c21d76ba225095b8f3e1ee8785a540a6d9cace77977439c7fbef00dee21e4"
	rgbCLINIASchema   = "rgb:sch:RWhwUfTMpuP2Zfx1~j4nswCANGeJrYOqDcKelaMV4zU#remote-digital-pegasus"
	rgbCLIAssetSupply = uint64(100)
)

var rgbCLIConfig = flag.String("sat20-rgb-cli-config", "", "private SDK RGB CLI interop tool manifest")

type rgbCLIManifest struct {
	CLI    string `json:"cli"`
	SHA    string `json:"sha256"`
	Source string `json:"source_commit"`
	Schema string `json:"nia_schema"`
}

type rgbCLIPeer struct {
	manifest rgbCLIManifest
	dir      string
	esplora  string
	signer   string
	address  string
}

type rgbCLILeg struct {
	TxID  string
	Point string
}

func TestSDKRealRegtestRGBOfficialCLI(t *testing.T) {
	manifest := loadRGBCLIManifest(t)
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "requires the owned real Regtest fixture")
	for _, key := range []string{"SAT20_REAL_SATOSHINET_ATTACH", "SAT20_REAL_SDK_WALLET_DIR", "SAT20_REAL_PWA_EXISTING_URL"} {
		require.Empty(t, os.Getenv(key), "an existing environment is ineligible (%s)", key)
	}
	require.NotEmpty(t, os.Getenv("SAT20_REAL_L1_INDEXER"))
	esplora, err := url.Parse(os.Getenv("SAT20_REAL_ESPLORA"))
	require.NoError(t, err)
	require.True(t, esplora.Scheme == "http" && esplora.Hostname() == "127.0.0.1" && esplora.Port() != "" &&
		esplora.User == nil && esplora.RawQuery == "" && esplora.Fragment == "" && strings.Trim(esplora.Path, "/") == "")
	esploraURL := strings.TrimRight(esplora.String(), "/")
	smokeRGBCLI(t, manifest, esploraURL)
	configureSDKPWARegtestPOSV2(t)
	network := prepareSDKPWARegtestNodes(t)
	sdk, funder, mine := prepareSDKPWARegtestAssets(t)
	attachRGB11RegtestWallet(t, sdk, network)
	ensureRGB11RegtestAccountManagement(t, sdk)
	if !sdk.GetAccountManagementStatus().RecoveryConfigured {
		auth, err := sdk.ConfirmAccountStorage(wallet.AccountStorageTemporary, 0)
		require.NoError(t, err)
		ensureRGB11RegtestRecoveryPackage(t, sdk, auth)
		requireE2EFirstBackup(t, sdk)
	}
	requireE2EAccountWrite(t, sdk)
	// Each request needs confirmed plain coins without depending on change from a previous case.
	prepareRegtestPlainCoins(t, sdk, funder, 3, 6, 200000, mine)

	for _, test := range []struct {
		name, ticker, forward, back string
		sdkIssuer                   bool
	}{
		{name: "sdk-blind", ticker: "SDKBLIND", forward: "blind", back: "witness", sdkIssuer: true},
		{name: "sdk-witness", ticker: "SDKWIT", forward: "witness", back: "blind", sdkIssuer: true},
		{name: "cli-blind", ticker: "CLIBLIND", forward: "blind", back: "witness"},
		{name: "cli-witness", ticker: "CLIWIT", forward: "witness", back: "blind"},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer := newRGBCLIPeer(t, manifest, esploraURL, test.name)
			miner := sdk.GetWallet().GetAddressByIndex(1)
			funded := fundRGBCLICoin(t, sdk, funder, peer.address, miner, mine)
			original := peer.onlyCoin(t)
			require.True(t, strings.HasPrefix(original, funded+":"), "CLI must use the exact owned funding coin")
			if test.sdkIssuer {
				rgbSDKStart(t, sdk, funder, peer, test.ticker, test.forward, test.back, miner, mine)
			} else {
				rgbCLIStart(t, sdk, funder, peer, test.ticker, test.forward, test.back, original, miner, mine)
			}
		})
	}
}

func smokeRGBCLI(t *testing.T, manifest rgbCLIManifest, esplora string) {
	t.Helper()
	// Create an independent, actually funded CLI stock to exercise both long
	// option sets before opening the SDK's managed business wallet.
	peer := newRGBCLIPeer(t, manifest, esplora, "smoke")
	seed := readSDKPWARegtestMnemonics(t)["ordinary-1"]
	require.NotEmpty(t, seed)
	mining := wallet.NewInternalWalletWithMnemonic(seed, "", &chaincfg.RegressionNetParams)
	require.NotNil(t, mining)
	mineSDKPWARegtestL1WithoutWalletManager(t, peer.address, 1)
	mineSDKPWARegtestL1WithoutWalletManager(t, mining.GetAddressByIndex(1), 100)
	contract, _ := peer.issue(t, "CLISMK", peer.onlyCoin(t))
	peer.invoice(t, contract, "witness", 1)
	peer.invoice(t, contract, "blind", 1)
	t.Log("official RGB CLI long-argument smoke passed on funded Regtest")
}

func fundRGBCLICoin(t *testing.T, sdk, funder *wallet.Manager, address, miner string, mine func(string, int)) string {
	t.Helper()
	funding, err := funder.SendAssets(address, indexer.ASSET_PLAIN_SAT.String(), "100000", 2, nil)
	require.NoError(t, err)
	require.NotNil(t, funding)
	confirmRGB11RegtestL1Tx(t, sdk, funding.TxID(), miner, mine)
	return funding.TxID()
}

func rgbSDKStart(t *testing.T, sdk, funder *wallet.Manager, peer *rgbCLIPeer, ticker, forward, back, miner string,
	mine func(string, int)) {
	t.Helper()
	const sent = uint64(40)
	issued, err := sdk.IssueRGB11Asset(t.Context(), wallet.RGB11IssueRequest{
		Schema: "NIA", Ticker: ticker, Name: "SDK official CLI Regtest", Amounts: []uint64{rgbCLIAssetSupply},
	})
	require.NoError(t, err)
	require.Equal(t, rgbCLINIASchema, issued.SchemaID)
	require.Len(t, issued.OutPoints, 1)
	exported, err := sdk.ExportRGB11Contract(issued.ContractID)
	require.NoError(t, err)
	peer.call(t, "import", peer.write(t, "sdk-contract.rgb", rgbCLIBytes(t, exported.ContractConsignmentBase64)))
	require.Empty(t, peer.holdings(t, issued.ContractID))
	first := peer.receive(t, sdk, issued.ContractID, forward, issued.OutPoints[0], miner, mine, sent)
	require.Equal(t, map[string]uint64{first.Point: sent}, peer.holdings(t, issued.ContractID))
	waitRGBCLIBalance(t, sdk, issued.AssetName, rgbCLIAssetSupply-sent)
	var returned uint64 = 25
	fee := 400
	if back == "blind" {
		fundRGBCLICoin(t, sdk, funder, sdk.GetWallet().GetAddress(), miner, mine)
		// The original Witness carrier is 330 sats. Returning its entire RGB
		// allocation to an existing Blind seal needs no RGB or BTC change.
		returned, fee = sent, 330
	}
	second := peer.send(t, sdk, issued.ContractID, back, first.Point, first.TxID, miner, mine, returned, fee)
	remaining := peer.holdings(t, issued.ContractID)
	require.NotContains(t, remaining, first.Point)
	require.Equal(t, sent-returned, rgbCLITotal(remaining))
	waitRGBCLIBalance(t, sdk, issued.AssetName, rgbCLIAssetSupply-sent+returned)
	t.Logf("SDK/official CLI settled contract=%s SDK=%d CLI=%d first=%s accepted=%s second=%s accepted=%s",
		issued.ContractID, rgbCLIAssetSupply-sent+returned, sent-returned, first.TxID, first.Point, second.TxID, second.Point)
}

func rgbCLIStart(t *testing.T, sdk, funder *wallet.Manager, peer *rgbCLIPeer, ticker, forward, back, original, miner string,
	mine func(string, int)) {
	t.Helper()
	const sent, returned = uint64(40), uint64(25)
	contract, raw := peer.issue(t, ticker, original)
	imported, err := sdk.ImportRGB11Contract(t.Context(), raw)
	require.NoError(t, err)
	require.Equal(t, contract, imported.ContractID)
	require.Equal(t, rgbCLINIASchema, imported.SchemaID)
	if forward == "blind" {
		fundRGBCLICoin(t, sdk, funder, sdk.GetWallet().GetAddress(), miner, mine)
	}
	first := peer.send(t, sdk, contract, forward, original, "", miner, mine, sent, 400)
	waitRGBCLIBalance(t, sdk, imported.AssetName, sent)
	before := peer.holdings(t, contract)
	require.Equal(t, rgbCLIAssetSupply-sent, rgbCLITotal(before))
	second := peer.receive(t, sdk, contract, back, first.Point, miner, mine, returned)
	require.NotEqual(t, first.TxID, second.TxID)
	after := peer.holdings(t, contract)
	require.Equal(t, before[second.Point]+returned, after[second.Point])
	require.Equal(t, rgbCLIAssetSupply-sent+returned, rgbCLITotal(after))
	waitRGBCLIBalance(t, sdk, imported.AssetName, sent-returned)
	t.Logf("official CLI/SDK settled contract=%s CLI=%d SDK=%d first=%s accepted=%s second=%s accepted=%s",
		contract, rgbCLIAssetSupply-sent+returned, sent-returned, first.TxID, first.Point, second.TxID, second.Point)
}

func loadRGBCLIManifest(t *testing.T) rgbCLIManifest {
	t.Helper()
	require.True(t, filepath.IsAbs(*rgbCLIConfig), "supply the reviewed manifest with -sat20-rgb-cli-config")
	info, err := os.Lstat(*rgbCLIConfig)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular() && info.Mode().Perm() == 0o600)
	raw, err := os.ReadFile(*rgbCLIConfig)
	require.NoError(t, err)
	var manifest rgbCLIManifest
	require.NoError(t, json.Unmarshal(raw, &manifest))
	require.Equal(t, rgbCLISource, manifest.Source)
	for _, file := range []string{manifest.CLI, manifest.Schema} {
		require.True(t, filepath.IsAbs(file))
		info, err := os.Lstat(file)
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular())
	}
	tool, err := os.ReadFile(manifest.CLI)
	require.NoError(t, err)
	require.Equal(t, manifest.SHA, fmt.Sprintf("%x", sha256.Sum256(tool)))
	schema, err := os.ReadFile(manifest.Schema)
	require.NoError(t, err)
	require.Equal(t, rgbCLINIASHA, fmt.Sprintf("%x", sha256.Sum256(schema)))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	version, err := exec.CommandContext(ctx, manifest.CLI, "--version").Output()
	require.NoError(t, err)
	require.Equal(t, rgbCLIVersion, strings.TrimSpace(string(version)))
	t.Logf("official CLI %s source=%s SHA-256=%s NIA=%s", rgbCLIVersion, manifest.Source, manifest.SHA, rgbCLINIASHA)
	return manifest
}

func newRGBCLIPeer(t *testing.T, manifest rgbCLIManifest, esplora, label string) *rgbCLIPeer {
	t.Helper()
	name := "sdkcli" + strings.ReplaceAll(label, "-", "")
	peer := &rgbCLIPeer{manifest: manifest, dir: t.TempDir(), esplora: esplora, signer: name}
	realRegtestBitcoinCLI(t, "createwallet", peer.signer)
	t.Cleanup(func() { realRegtestBitcoinCLI(t, "unloadwallet", peer.signer) })
	var descriptors struct {
		Items []struct {
			Desc     string `json:"desc"`
			Active   bool   `json:"active"`
			Internal bool   `json:"internal"`
		} `json:"descriptors"`
	}
	require.NoError(t, json.Unmarshal(peer.core(t, "listdescriptors", "false"), &descriptors))
	pattern := regexp.MustCompile(`^wpkh\((\[[0-9a-f]{8}/84[h']/1[h']/0[h']\]tpub[1-9A-HJ-NP-Za-km-z]+)/(0|1)/\*\)#[a-z0-9]{8}$`)
	var keys [2]string
	for _, item := range descriptors.Items {
		if match := pattern.FindStringSubmatch(item.Desc); item.Active && len(match) == 3 {
			branch, err := strconv.Atoi(match[2])
			require.NoError(t, err)
			require.Equal(t, branch == 1, item.Internal)
			require.Empty(t, keys[branch])
			keys[branch] = strings.ReplaceAll(match[1], "'", "h")
		}
	}
	require.NotEmpty(t, keys[0])
	require.True(t, keys[0] == keys[1], "receive and change must belong to the same public CLI signer")
	peer.run(t, false, "create", peer.signer, "--wpkh", keys[0]+"/<0;1>/*")
	peer.address = strings.TrimSpace(string(peer.core(t, "getnewaddress", "", "bech32")))
	address, _ := peer.call(t, "address", "--index", "0")
	require.Contains(t, address, "&0/0\t"+peer.address, "the CLI and independent Core signer must derive the same address")
	peer.call(t, "import", manifest.Schema)
	return peer
}

func (p *rgbCLIPeer) core(t *testing.T, args ...string) []byte {
	t.Helper()
	return realRegtestBitcoinCLI(t, append([]string{"-rpcwallet=" + p.signer}, args...)...)
}

func (p *rgbCLIPeer) call(t *testing.T, args ...string) (string, string) {
	t.Helper()
	return p.run(t, true, args...)
}

func (p *rgbCLIPeer) run(t *testing.T, useWallet bool, args ...string) (string, string) {
	t.Helper()
	argv := []string{"--network", "regtest", "--no-network-prefix", "--data-dir", p.dir, "--esplora=" + p.esplora}
	if useWallet {
		argv = append(argv, "--wallet", p.signer)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.manifest.CLI, append(argv, args...)...)
	cmd.Dir = p.dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("official CLI %s failed: %v\n%s", strings.Join(args[:min(len(args), 2)], " "), err, stderr.String())
	}
	return string(stdout), stderr.String()
}

func (p *rgbCLIPeer) write(t *testing.T, name string, raw []byte) string {
	t.Helper()
	path := filepath.Join(p.dir, name)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return path
}

func (p *rgbCLIPeer) onlyCoin(t *testing.T) string {
	t.Helper()
	var coins []struct {
		TxID          string `json:"txid"`
		Vout          uint32 `json:"vout"`
		Spendable     bool   `json:"spendable"`
		Confirmations int    `json:"confirmations"`
	}
	require.NoError(t, json.Unmarshal(p.core(t, "listunspent", "1"), &coins))
	require.Len(t, coins, 1, "CLI Blind invoice must have exactly one confirmed candidate")
	require.True(t, coins[0].Spendable && coins[0].Confirmations > 0)
	return fmt.Sprintf("%s:%d", coins[0].TxID, coins[0].Vout)
}

func (p *rgbCLIPeer) invoice(t *testing.T, contract, mode string, amount uint64) string {
	t.Helper()
	args := []string{"--sync", "invoice"}
	if mode == "witness" {
		args = append(args, "--address-based")
	}
	args = append(args, "--assignment-name", "assetOwner", "--amount", strconv.FormatUint(amount, 10), contract)
	text, _ := p.call(t, args...)
	text = strings.TrimRight(text, "\n")
	require.False(t, strings.ContainsAny(text, " \t\r\n"))
	inv, err := invoicing.Parse(text)
	require.NoError(t, err)
	require.NoError(t, inv.Validate(time.Now().Unix()))
	require.NotNil(t, inv.Contract)
	require.NotNil(t, inv.Assignment)
	require.Equal(t, contract, inv.Contract.String())
	require.Equal(t, amount, uint64(inv.Assignment.Amount))
	require.Equal(t, "assetOwner", inv.AssignmentName)
	require.Empty(t, inv.Transports)
	require.Nil(t, inv.Expiry)
	require.Equal(t, invoicing.BitcoinRegtest, inv.Beneficiary.Network)
	if mode == "blind" {
		require.Equal(t, invoicing.BeneficiaryBlindedSeal, inv.Beneficiary.Kind)
	} else {
		require.Equal(t, invoicing.BeneficiaryWitnessVout, inv.Beneficiary.Kind)
	}
	t.Logf("official CLI long-argument invoice smoke passed: mode=%s", mode)
	return text
}

func (p *rgbCLIPeer) issue(t *testing.T, ticker, point string) (string, []byte) {
	t.Helper()
	genesis, err := json.Marshal(map[string]any{
		"schema": rgbCLINIASchema,
		"globals": map[string]any{
			"spec":         map[string]any{"ticker": ticker, "name": "Official CLI Regtest", "details": "SDK interoperability", "precision": 0},
			"terms":        map[string]any{"text": "Local Regtest interoperability", "media": nil},
			"issuedSupply": rgbCLIAssetSupply,
		},
		"assignments": map[string]any{"assetOwner": map[string]any{"seal": point, "amount": rgbCLIAssetSupply}},
	})
	require.NoError(t, err)
	_, result := p.call(t, "issue", "issuerName", p.write(t, "genesis.json", genesis))
	match := regexp.MustCompile(`A new contract (rgb:\S+) is issued and added to the store\.`).FindStringSubmatch(result)
	require.Len(t, match, 2, "official CLI must issue a new NIA contract")
	contract := match[1]
	path := filepath.Join(p.dir, "cli-contract.rgb")
	p.call(t, "export", contract, path)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, map[string]uint64{point: rgbCLIAssetSupply}, p.holdings(t, contract))
	return contract, raw
}

func (p *rgbCLIPeer) receive(t *testing.T, sdk *wallet.Manager, contract, mode, sourcePoint, miner string,
	mine func(string, int), amount uint64) rgbCLILeg {
	t.Helper()
	var point string
	if mode == "blind" {
		point = p.onlyCoin(t)
	}
	invoice := p.invoice(t, contract, mode, amount)
	draft, err := sdk.PrepareRGB11Transfer(t.Context(), wallet.RGB11SendRequest{
		Invoice: invoice, FeeRate: 2, MinConfirmations: 1,
	})
	require.NoError(t, err)
	require.Equal(t, invoice, draft.State.Invoice)
	require.Equal(t, amount, draft.State.Asset.Amount.Value.Uint64())
	require.Contains(t, draft.State.InputOutPoints, sourcePoint, "send must spend the actual source carrier")
	if mode == "blind" {
		require.Zero(t, draft.State.RecipientVout)
	} else {
		require.Positive(t, draft.State.RecipientVout)
		point = fmt.Sprintf("%s:%d", draft.TxID, draft.State.RecipientVout)
	}
	proof := rgbCLIBytes(t, draft.RecipientConsignmentBase64)
	saved, err := sdk.ResumeRGB11PreparedTransfer(draft.State.TransferID)
	require.NoError(t, err)
	require.Equal(t, invoice, saved.State.Invoice)
	require.True(t, bytes.Equal(proof, rgbCLIBytes(t, saved.RecipientConsignmentBase64)))
	path := p.write(t, "from-sdk.rgb", proof)
	checkRGBCLIProof(t, proof, invoice, draft.TxID, point)
	p.validate(t, path, proof, draft.TxID)
	if mode == "blind" {
		require.Equal(t, point, p.onlyCoin(t))
	}
	// This public SDK operation records the user's normal out-of-band
	// authorization. It runs only after independent CLI validation above.
	txid, err := sdk.BroadcastRGB11OutOfBand([]string{draft.State.TransferID})
	require.NoError(t, err)
	require.Equal(t, draft.TxID, txid)
	confirmRGB11RegtestL1Tx(t, sdk, txid, miner, mine)
	p.accept(t, path, proof)
	t.Logf("SDK to official CLI confirmed mode=%s amount=%d tx=%s recipient=%s", mode, amount, txid, point)
	return rgbCLILeg{TxID: txid, Point: point}
}

func checkRGBCLIProof(t *testing.T, raw []byte, invoice, txid, point string) {
	t.Helper()
	proof, err := consignment.DecodeFile(raw)
	require.NoError(t, err)
	inv, err := invoicing.Parse(invoice)
	require.NoError(t, err)
	require.Equal(t, inv.Contract.String(), proof.ContractID)
	require.Equal(t, rgbCLINIASchema, proof.SchemaID)
	blind := inv.Beneficiary.Kind == invoicing.BeneficiaryBlindedSeal
	var seals [][32]byte
	var outpoints []consignment.Outpoint
	if blind {
		seals = append(seals, inv.Beneficiary.BlindedSeal)
	} else {
		outpoint, err := wire.NewOutPointFromString(point)
		require.NoError(t, err)
		outpoints = append(outpoints, consignment.Outpoint{TxID: outpoint.Hash, Vout: outpoint.Index})
	}
	matches, err := proof.AssignmentsTo(seals, outpoints)
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.Equal(t, !blind, matches[0].Revealed)
	require.Equal(t, uint64(4000), matches[0].Reference.AssignmentType)
	require.Equal(t, txid, wire.OutPoint{Hash: matches[0].WitnessTxID}.Hash.String())
}

func (p *rgbCLIPeer) validate(t *testing.T, path string, proof []byte, txid string) {
	t.Helper()
	_, verdict := p.call(t, "validate", path)
	require.Contains(t, verdict, "The provided consignment is valid")
	require.NotContains(t, string(realRegtestBitcoinCLI(t, "getrawmempool")), txid,
		"the recipient must validate before publication")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, bytes.Equal(raw, proof), "CLI must validate the exact original proof")
}

func (p *rgbCLIPeer) accept(t *testing.T, path string, proof []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, bytes.Equal(raw, proof), "CLI must accept its original proof")
	_, verdict := p.call(t, "accept", path)
	require.Contains(t, verdict, "Transfer accepted into the store")
}

func (p *rgbCLIPeer) holdings(t *testing.T, contract string) map[string]uint64 {
	t.Helper()
	state, _ := p.call(t, "--sync", "state", contract)
	_, owned, _ := strings.Cut(state, "\nOwned:\n")
	pattern := regexp.MustCompile(`(?m)^\s*(\d+)\t([0-9a-f]{64}:\d+)\t`)
	result := make(map[string]uint64)
	for _, row := range pattern.FindAllStringSubmatch(owned, -1) {
		amount, err := strconv.ParseUint(row[1], 10, 64)
		require.NoError(t, err)
		result[row[2]] += amount
	}
	return result
}

func rgbCLIBytes(t *testing.T, value string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(value)
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	return raw
}

func (p *rgbCLIPeer) send(t *testing.T, sdk *wallet.Manager, contract, mode, sourcePoint, previousTx, miner string,
	mine func(string, int), amount uint64, fee int) rgbCLILeg {
	t.Helper()
	request, err := sdk.CreateRGB11Invoice(wallet.RGB11InvoiceRequest{
		Mode: mode, TransportMode: "out-of-band", ContractID: contract,
		AssignmentName: "assetOwner", AmountRaw: strconv.FormatUint(amount, 10), WitnessVout: 1,
	})
	require.NoError(t, err)
	invoice := request.Invoice
	proofPath, psbtPath := filepath.Join(p.dir, "from-cli.rgb"), filepath.Join(p.dir, "unsigned.psbt")
	p.call(t, "--sync", "transfer", "--sats", "2000", "--fee", strconv.Itoa(fee), invoice, proofPath, psbtPath)
	proof, err := os.ReadFile(proofPath)
	require.NoError(t, err)
	inv, err := invoicing.Parse(invoice)
	require.NoError(t, err)
	container, err := consignment.DecodeFile(proof)
	require.NoError(t, err)
	require.Equal(t, inv.Contract.String(), container.ContractID)
	require.Equal(t, rgbCLINIASchema, container.SchemaID)
	rawPSBT, err := os.ReadFile(psbtPath)
	require.NoError(t, err)
	unsigned, err := psbt.NewFromRawBytes(bytes.NewReader(rawPSBT), false)
	require.NoError(t, err)
	tx := unsigned.UnsignedTx
	txid := tx.TxID()
	require.NotEqual(t, previousTx, txid)
	leg := rgbCLILeg{TxID: txid}
	var points []string
	for _, in := range tx.TxIn {
		points = append(points, in.PreviousOutPoint.String())
	}
	require.Contains(t, points, sourcePoint, "the original received RGB carrier must fund the return")
	if mode == "blind" {
		require.NotNil(t, request.Seal.TxID)
		point := wire.OutPoint{Hash: *request.Seal.TxID, Index: request.Seal.Vout}
		leg.Point = point.String()
		require.NotContains(t, points, leg.Point)
	} else {
		script, err := inv.Beneficiary.WitnessScript()
		require.NoError(t, err)
		for vout, output := range tx.TxOut {
			if bytes.Equal(output.PkScript, script) {
				require.Empty(t, leg.Point, "the invoice script must match exactly one output")
				require.Equal(t, int64(2000), output.Value)
				leg.Point = fmt.Sprintf("%s:%d", txid, vout)
			}
		}
		require.NotEmpty(t, leg.Point, "the invoice script must match an output")
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(proof))
	receipt, err := sdk.PrepareRGB11Consignment(t.Context(), request.RequestID, proof)
	require.NoError(t, err)
	requireRGBCLIReceipt(t, receipt, leg, digest, contract, amount)
	require.NotContains(t, string(realRegtestBitcoinCLI(t, "getrawmempool")), txid)

	var processed struct {
		PSBT string `json:"psbt"`
	}
	require.NoError(t, json.Unmarshal(p.core(t, "walletprocesspsbt", base64.StdEncoding.EncodeToString(rawPSBT),
		"true", "ALL", "true", "false"), &processed))
	signed := rgbCLIBytes(t, processed.PSBT)
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(signed), false)
	require.NoError(t, err)
	require.Equal(t, txid, packet.UnsignedTx.TxID())
	for _, input := range packet.Inputs {
		require.NotEmpty(t, input.PartialSigs, "the independent CLI Bitcoin wallet must sign each input")
	}
	publishedPath := filepath.Join(p.dir, "published.tx")
	p.call(t, "finalize", "--publish", p.write(t, "signed.psbt", signed), publishedPath)
	published, err := os.ReadFile(publishedPath)
	require.NoError(t, err)
	confirmRGB11RegtestL1Tx(t, sdk, txid, miner, mine)
	require.Equal(t, hex.EncodeToString(published), strings.TrimSpace(string(realRegtestBitcoinCLI(t, "getrawtransaction", txid, "false"))))
	accepted, err := sdk.AcceptRGB11Consignment(t.Context(), request.RequestID, proof)
	require.NoError(t, err)
	requireRGBCLIReceipt(t, accepted, leg, digest, contract, amount)
	t.Logf("official CLI to SDK confirmed mode=%s amount=%d tx=%s recipient=%s", mode, amount, leg.TxID, leg.Point)
	return leg
}

func requireRGBCLIReceipt(t *testing.T, receipt *rgbwallet.ValidationReceipt, leg rgbCLILeg,
	digest, contract string, amount uint64) {
	t.Helper()
	require.NotNil(t, receipt)
	require.Equal(t, digest, receipt.ConsignmentHash)
	require.Equal(t, contract, receipt.ContractID)
	require.Equal(t, rgbCLINIASchema, receipt.SchemaID)
	// A complete consignment may also disclose the sender's RGB change.
	matches := 0
	for _, allocation := range receipt.Allocations {
		if allocation.OutPoint == leg.Point {
			matches++
			require.Equal(t, leg.TxID, allocation.WitnessTxID)
			require.Equal(t, uint32(4000), allocation.AssignmentType)
			require.NotNil(t, allocation.Amount.Value)
			require.True(t, allocation.Amount.Value.IsUint64())
			require.Equal(t, amount, allocation.Amount.Value.Uint64())
		}
	}
	require.Equal(t, 1, matches, "SDK must validate exactly one allocation to the invoice outpoint")
}

func rgbCLITotal(holdings map[string]uint64) uint64 {
	var total uint64
	for _, amount := range holdings {
		total += amount
	}
	return total
}

func waitRGBCLIBalance(t *testing.T, sdk *wallet.Manager, asset indexer.AssetName, amount uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		balance, err := sdk.GetRGB11AssetBalance(&asset)
		return err == nil && balance != nil && balance.Value != nil && balance.Value.Uint64() == amount
	}, rpcReadyTimeout, 200*time.Millisecond, "SDK must settle the exact expected RGB amount")
}
