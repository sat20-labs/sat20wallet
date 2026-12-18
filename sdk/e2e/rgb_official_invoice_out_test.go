//go:build pwa && rgbinterop

package e2e

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/invoicing"
	"github.com/stretchr/testify/require"
)

func TestSDKPWARealRegtestRGBOfficialInvoiceOutNoExpiry(t *testing.T) {
	runOfficialOutInvoiceTest(t, "rgb-official-invoice-out")
}

func TestSDKPWARealRegtestRGBOfficialInvoiceOutAccept(t *testing.T) {
	runOfficialOutInvoiceTest(t, "rgb-official-invoice-out-accept")
}

func TestSDKPWARealRegtestRGBOfficialRoundTrip(t *testing.T) {
	runOfficialOutInvoiceTest(t, rgbOfficialReturnFeature)
}

func TestSDKPWARealRegtestRGBOfficialBlindPrepare(t *testing.T) {
	runOfficialOutInvoiceTest(t, rgbOfficialBlindFeature)
}

func runOfficialOutInvoiceTest(t *testing.T, feature string) {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "requires workspace-owned Regtest")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	runtime := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
	require.True(t, filepath.IsAbs(runtime), "requires a private workspace runtime")
	info, err := os.Lstat(filepath.Join(runtime, "official-invoice-out.json"))
	require.NoError(t, err, "requires the exact official invoice-out stage")
	require.True(t, info.Mode().IsRegular() && info.Mode().Perm() == 0o600)

	roundTrip := feature == rgbOfficialReturnFeature
	blind := feature == rgbOfficialBlindFeature
	var script []byte
	if !roundTrip && !blind {
		var descriptor string
		descriptor, script = newOfficialOutReceiver(t)
		writeSDKPWARegtestPrivateJSON(t, runtime, "official-invoice-out-wallet.json", map[string]string{"descriptor": descriptor})
	}
	runSDKPWARealRegtestBrowser(t, feature)

	raw, err := os.ReadFile(filepath.Join(runtime, "official-invoice-out-evidence.json"))
	require.NoError(t, err, "read the invoice received directly from the official CLI")
	var evidence struct {
		ContractID string
		Invoice    string
		ProofPath  string
		ProofHash  string
	}
	require.NoError(t, json.Unmarshal(raw, &evidence))
	if feature == "rgb-official-invoice-out-accept" || roundTrip {
		assertOfficialOutUnsigned(t, runtime, evidence.ProofPath, evidence.ProofHash, roundTrip)
		return
	}
	invoice, err := invoicing.Parse(evidence.Invoice)
	require.True(t, err == nil && invoice != nil, "actual CLI invoice must parse unchanged")
	require.NoError(t, invoice.Validate(time.Now().Unix()))
	require.Nil(t, invoice.Expiry, "CLI must have emitted no expiry")
	require.NotNil(t, invoice.Contract)
	require.True(t, invoice.Contract.String() == evidence.ContractID, "invoice must refer to the issued contract")
	require.Equal(t, "assetOwner", invoice.AssignmentName)
	require.NotNil(t, invoice.Assignment)
	require.Equal(t, invoicing.StateAmount, invoice.Assignment.Kind)
	require.Equal(t, uint64(300), uint64(invoice.Assignment.Amount))
	require.Equal(t, invoicing.BitcoinRegtest, invoice.Beneficiary.Network)
	require.Empty(t, invoice.Transports)
	require.Empty(t, invoice.UnknownQuery)
	if blind {
		require.Equal(t, invoicing.BeneficiaryBlindedSeal, invoice.Beneficiary.Kind)
		assertOfficialOutUnsigned(t, runtime, evidence.ProofPath, evidence.ProofHash, true)
		t.Log("the clean official CLI emitted a Blind invoice with no expiry; PWA saved and reopened the same unsigned transfer without broadcast")
		return
	}
	require.Equal(t, invoicing.BeneficiaryWitnessVout, invoice.Beneficiary.Kind)
	actualScript, err := invoice.Beneficiary.WitnessScript()
	require.NoError(t, err)
	require.True(t, string(script) == string(actualScript), "invoice must pay the newly derived CLI receiver")
	t.Log("official no-expiry invoice rejected without a saved transfer or broadcast; interoperability is not yet verified")
}

// The public consignment contains the original terminal Bitcoin transaction.
// Observe its signature fields rather than inferring signing from a view fee.
func assertOfficialOutUnsigned(t *testing.T, runtime, path, hash string, ownedSigner bool) {
	t.Helper()
	root, err := filepath.EvalSymlinks(runtime)
	require.NoError(t, err)
	relative, err := filepath.Rel(root, path)
	require.NoError(t, err)
	parts := strings.Split(relative, string(os.PathSeparator))
	if ownedSigner {
		require.Len(t, parts, 3)
		require.True(t, strings.HasPrefix(parts[0], "official-invoice-") && parts[1] == "cli" && parts[2] == "recipient-transfer.rgb")
	} else {
		require.Len(t, parts, 2)
		require.True(t, strings.HasPrefix(parts[0], "official-out-cli-") && parts[1] == "recipient-transfer.rgb")
	}
	dir, err := os.Lstat(filepath.Dir(path))
	require.NoError(t, err)
	require.True(t, dir.IsDir() && dir.Mode().Perm() == 0o700)
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular() && info.Mode().Perm() == 0o600)
	require.True(t, info.Size() > 0 && info.Size() <= 4<<20)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, fmt.Sprintf("%x", sha256.Sum256(raw)) == hash, "must inspect the same pre-broadcast consignment")
	container, err := coreconsignment.Decode(raw)
	require.True(t, err == nil && container != nil, "requires the exported binary consignment")
	bundles, ok := container.Value.Field("bundles")
	bundles = bundles.Unwrap()
	require.True(t, ok && len(bundles.Items) > 0, "requires a terminal bundle")
	tx, ok := bundles.Items[len(bundles.Items)-1].Unwrap().Field("tx")
	require.True(t, ok, "requires the terminal Bitcoin transaction")
	inputs, ok := tx.Unwrap().Field("inputs")
	inputs = inputs.Unwrap()
	require.True(t, ok && len(inputs.Items) > 0, "requires terminal transaction inputs")
	for _, entry := range inputs.Items {
		input := entry.Unwrap()
		script, scriptOK := input.Field("sigScript")
		witness, witnessOK := input.Field("witness")
		scriptBytes, bytesOK := script.Bytes()
		require.True(t, scriptOK && witnessOK && bytesOK && len(scriptBytes) == 0 && len(witness.Unwrap().Items) == 0,
			"the exact pre-broadcast consignment must not contain signed terminal inputs")
	}
}
