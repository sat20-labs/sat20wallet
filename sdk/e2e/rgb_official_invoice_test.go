//go:build pwa && rgbinterop

package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSDKPWARealRegtestRGBOfficialInvoiceIn(t *testing.T) {
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "requires workspace-owned Regtest")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "external chains are excluded")
	runtime := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
	require.True(t, filepath.IsAbs(runtime), "requires a private workspace runtime")
	info, err := os.Lstat(filepath.Join(runtime, "rgb-official-invoice.json"))
	require.NoError(t, err, "requires the explicit official invoice stage")
	require.True(t, info.Mode().IsRegular() && info.Mode().Perm() == 0o600, "signer fixture must be private")
	runSDKPWARealRegtestBrowser(t, "official-invoice-in")
}
