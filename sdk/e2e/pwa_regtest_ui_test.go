//go:build pwa

package e2e

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	indexercommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	satschaincfg "github.com/sat20-labs/satoshinet/chaincfg"
	sindexercommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/stretchr/testify/require"
)

func TestSDKPWARealRegtestWalletBasicAndBiometricBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "basic")
}

func TestSDKPWARealRegtestAssetContextStabilityBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "asset-context")
}

func TestSDKPWARealRegtestFixedAccountManagementBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "account-usage")
}

func TestSDKPWARealRegtestRGBBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "rgb")
}

func TestSDKPWARealRegtestRGBOfflineBalanceBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "rgb-offline-balance")
}

func TestSDKPWARealRegtestRGBIFAInflationBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "rgb-ifa-inflation")
}

func TestSDKPWARealRegtestRGBAddressTransferBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "rgb-address")
}

const rgbOrdinarySendFeature = "rgb-ordinary-send"

var rgbOrdinarySendCases = []string{
	"RGB PWA: ordinary IFA Direct sends 10 and preserves inflation control",
	"RGB PWA: ordinary IFA manual Witness sends 10 and preserves inflation control",
	"RGB PWA: first ordinary UDA Direct sends its single allocation",
	"RGB PWA: first ordinary UDA manual Witness sends its single allocation",
}

func TestPWARegtestRGBOrdinarySendsBrowser(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" {
		t.Skip("use only the explicit pwa-rgb-ordinary-send workspace stage")
	}
	require.Equal(t, "linux", runtime.GOOS, "ordinary RGB sends require the Linux Regtest owner")
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.Empty(t, os.Getenv(pwaSharedRequestEnv))
	require.True(t, pwaPOSFromFirst(t), "ordinary RGB sends reuse the owned H1 Regtest")
	runSDKPWARealRegtestBrowser(t, rgbOrdinarySendFeature)
}

const rgbOfficialReturnFeature = "rgb-official-invoice-return"
const rgbOfficialReturnFixture = "rgb-official-invoice-return.json"
const rgbOfficialBlindFeature = "rgb-official-blind-prepare"

func TestPWARegtestRGBChildBrowser(t *testing.T) {
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "child Invoice uses the runner-owned Regtest")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	runSDKPWARealRegtestBrowser(t, "rgb-child-invoice")
}

const mainWalletFundsFeature = "l2-channel-main-wallet"

func TestPWARegtestMainWalletBrowser(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" ||
		os.Getenv("SAT20_REAL_PWA_MAIN_WALLET") != "1" {
		t.Skip("use only the explicit pwa-main-wallet-funds workspace stage")
	}
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.Empty(t, os.Getenv(pwaSharedRequestEnv))
	require.True(t, pwaPOSFromFirst(t), "the owned main-wallet stage starts PoS V2 at H1")
	runSDKPWARealRegtestBrowser(t, mainWalletFundsFeature)
}

const rgbColdProbeFeature = "cold-probe"
const rgbColdCheckpointMode = "checkpoint-only"
const rgbColdNoCheckpointMode = "no-checkpoint-only"
const rgbColdTwoRelayedMode = "two-relayed-only"
const rgbColdCheckpointCase = "RGB PWA: first Witness receive settles after a same-backup cold reopen with a canonical local checkpoint"

func TestPWARegtestRGBColdProbe(t *testing.T) {
	selected := flag.Lookup("test.run")
	mode := os.Getenv("SAT20_REAL_PWA_RGB_COLD_PROBE")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" ||
		(mode != "1" && mode != rgbColdCheckpointMode && mode != rgbColdNoCheckpointMode && mode != rgbColdTwoRelayedMode) {
		t.Skip("use only the explicit pwa-rgb-cold-probe workspace stage")
	}
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.Empty(t, os.Getenv(pwaSharedRequestEnv))
	require.True(t, pwaPOSFromFirst(t), "the owned cold-probe stage begins with V2 active at height 1")
	runSDKPWARealRegtestBrowser(t, rgbColdProbeFeature)
}

func TestPWARegtestRGBSharedBrowser(t *testing.T) {
	runRGBSharedBrowser(t, false)
}

func TestPWARegtestRGBSpliceBrowser(t *testing.T) {
	runRGBSharedBrowser(t, true)
}

func runRGBSharedBrowser(t *testing.T, spliceRecheck bool) {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_REAL_RGB_CROSS_LAYER"), "use the opt-in shared RGB workspace stage")
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "use the runner-owned Regtest")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.NotEqual(t, "1", os.Getenv("SAT20_REAL_RGB_REORG"), "shared RGB uses the normal Core and Bootstrap")
	configureSDKPWARegtestPOSV2(t)
	if spliceRecheck {
		runSDKPWARealRegtestBrowser(t, "rgb-acceptance-shared-splice")
		return
	}
	runSDKPWARealRegtestBrowser(t, "rgb-acceptance-shared")
}

func TestSDKPWARealRegtestRGBCrossLayerBrowser(t *testing.T) {
	configureSDKPWARegtestPOSV2(t)
	runSDKPWARealRegtestBrowser(t, "rgb-cross-layer")
}

func TestSDKPWARealRegtestRGBLimitOrderTradeBrowser(t *testing.T) {
	require.Equal(t, "1", os.Getenv("SAT20_REAL_RGB_CROSS_LAYER"), "use the opt-in Market Limit workspace stage")
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "use the runner-owned Regtest chains")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "Market Limit does not use attached chains")
	require.NotEqual(t, "1", os.Getenv("SAT20_REAL_RGB_REORG"), "Market Limit needs the normal Core and Bootstrap")
	configureSDKPWARegtestPOSV2(t)
	runSDKPWARealRegtestBrowser(t, "rgb-market-limit")
}

func TestPWARegtestRGBLaunchBrowser(t *testing.T) {
	require.Equal(t, "1", os.Getenv("SAT20_REAL_RGB_CROSS_LAYER"), "use the opt-in Market Launchpool workspace stage")
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "use the runner-owned Regtest chains")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "Market Launchpool does not use attached chains")
	require.NotEqual(t, "1", os.Getenv("SAT20_REAL_RGB_REORG"), "Market Launchpool needs the normal Core and Bootstrap")
	configureSDKPWARegtestPOSV2(t)
	runSDKPWARealRegtestBrowser(t, "rgb-market-launchpool")
}

func TestSDKPWARealRegtestAMMBrowser(t *testing.T) {
	require.Equal(t, "1", os.Getenv("SAT20_REAL_RGB_CROSS_LAYER"), "use the opt-in Market AMM workspace stage")
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "use the runner-owned Regtest chains")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "Market AMM does not use attached chains")
	require.NotEqual(t, "1", os.Getenv("SAT20_REAL_RGB_REORG"), "Market AMM needs the normal Core and Bootstrap")
	configureSDKPWARegtestPOSV2(t)
	runSDKPWARealRegtestBrowser(t, "rgb-market-amm")
}

func TestPWARegtestRGBMarketBrowser(t *testing.T) {
	require.Equal(t, "1", os.Getenv("SAT20_REAL_RGB_CROSS_LAYER"), "use the opt-in shared RGB Market workspace stage")
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "use the runner-owned Regtest chains")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "shared Market does not use attached chains")
	require.NotEqual(t, "1", os.Getenv("SAT20_REAL_RGB_REORG"), "shared Market needs the normal Core and Bootstrap")
	configureSDKPWARegtestPOSV2(t)
	if !t.Run("ArtifactFingerprintGuard", TestSDKPWARealRegtestArtifactFingerprintGuard) {
		return
	}
	runSDKPWARealRegtestBrowser(t, "rgb-market-shared")
}

func TestPWARegtestRGBPriorityBrowser(t *testing.T) {
	runRGBPriorityBrowser(t, "rgb-priority-new")
}

func TestPWARegtestRGBBackupBrowser(t *testing.T) {
	runRGBPriorityBrowser(t, "rgb-priority-backup")
}

func runRGBPriorityBrowser(t *testing.T, feature string) {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_REAL_RGB_CROSS_LAYER"), "use the opt-in RGB priority workspace stage")
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "use the runner-owned Regtest chains")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.NotEqual(t, "1", os.Getenv("SAT20_REAL_RGB_REORG"))
	configureSDKPWARegtestPOSV2(t)
	if !t.Run("ArtifactFingerprintGuard", TestSDKPWARealRegtestArtifactFingerprintGuard) {
		return
	}
	runSDKPWARealRegtestBrowser(t, feature)
}

func TestSDKPWARealRegtestBRC20ExistingTransferSendBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l1-brc-transfer")
}

func TestSDKPWARealRegtestRunesDecimalSendBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l1-runes")
}

func TestSDKPWARealRegtestRunesPremineReturnBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l1-runes-return")
}

func TestSDKPWARealRegtestRunesOpenMintSendBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l1-runes-mint")
}

func TestSDKPWARealRegtestBitcoinFundsSendBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l1-funds")
}

func TestSDKPWARealRegtestSPBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l1-silentpay")
}

func TestSDKPWARealRegtestSatoshiNetPlainSendBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l2-plain-send")
}

func TestSDKPWARealRegtestChannelOpeningBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l2-channel-open")
}

func TestSDKPWARealRegtestChannelOpeningOrReadyBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l2-channel-opening-or-ready")
}

func TestSDKPWARealRegtestChannelSplicingBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l2-channel-splice")
}

func TestSDKPWARealRegtestChannelSafetyBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l2-channel-safety")
}

func TestSDKPWARealRegtestForceCloseCSVBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l2-channel-force-close-csv")
}

func TestSDKPWARealRegtestPrivateBTCRoundTripBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l2-channel-private-btc")
}

func TestSDKPWARealRegtestPrivateBTCSplicingOutBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l2-channel-splice-out-btc")
}

func TestSDKPWARealRegtestChannelV2AssetSplicingBrowser(t *testing.T) {
	if !pwaPOSFromFirst(t) {
		configureSDKPWARegtestPOSV2(t)
	}
	runSDKPWARealRegtestBrowser(t, "l2-channel-v2-asset-splice")
}

func TestSDKPWARealRegtestBRC20BalanceSendBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "l1-brc-balance")
}

func TestSDKPWARealRegtestMintPartialReviewBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "mint-partial")
}

func TestSDKPWARealRegtestMintBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "mint")
}

func TestPWARegtestRuneOpenBrowser(t *testing.T) {
	if os.Getenv(pwaSharedRequestEnv) == "" {
		t.Skip("requires the exact private shared Rune open-mint request")
	}
	runSDKPWARealRegtestBrowser(t, pwaRuneOpenFeature)
}

func TestSDKPWARealRegtestMiningBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "mining")
}

func TestSDKPWARealRegtestDappPermissionsBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "dapp")
}

func TestPWARegtestDappSatsBrowser(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" ||
		os.Getenv("SAT20_REAL_PWA_DAPP_SATS") != "1" {
		t.Skip("use only the explicit pwa-dapp-l2-signing workspace stage")
	}
	require.True(t, pwaPOSFromFirst(t), "SatoshiNet DApp signing requires the original owned H1 Regtest")
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.Empty(t, os.Getenv(pwaSharedRequestEnv))
	runSDKPWARealRegtestBrowser(t, "dapp-sats")
}

func TestSDKPWARealRegtestPOSRotationContinuationBrowser(t *testing.T) {
	runSDKPWARealRegtestBrowser(t, "pos-resume")
}

const pwaSharedSmokeBrowserHooksV1 = true
const pwaSharedRuneBrowserHookV1 = true

func runSDKPWARealRegtestBrowser(t *testing.T, feature string) {
	logSDKPWARegtestOverlay(t)
	runeOpen := feature == pwaRuneOpenFeature
	rgbPeerOffline := feature == rgbOfflineCloseFeature
	if rgbPeerOffline {
		rgbOfflineScope(t)
	}
	faucetPage := feature == pwaFaucetFeature
	if faucetPage {
		pwaFaucetScope(t)
	}
	nodeRolePage := feature == pwaNodeRoleFeature
	if nodeRolePage {
		pwaNodeRoleScope(t)
	}
	rgbExpandPage := feature == pwaRGBExpandFeature
	if rgbExpandPage {
		require.Equal(t, "1", os.Getenv(pwaRGBExpandEnv), "RGB Expand requires its exact runner marker")
	}
	rgbColdProbe := feature == rgbColdProbeFeature
	var shared *pwaSharedSmokeReq
	var sharedSeal *pwaSharedSeal
	if os.Getenv(pwaSharedRequestEnv) != "" {
		var journey string
		switch {
		case feature == "account-usage" && t.Name() == "TestSDKPWARealRegtestFixedAccountManagementBrowser":
			journey = "account"
			require.Empty(t, os.Getenv("SAT20_REAL_PWA_USAGE_CASE"), "the shared account journey requires both original browser leaves")
		case feature == "l1-funds" && t.Name() == "TestSDKPWARealRegtestBitcoinFundsSendBrowser":
			journey = "btc-send"
		case runeOpen && t.Name() == "TestPWARegtestRuneOpenBrowser":
			journey = "runes-etch-mint"
		default:
			t.Fatal("the private shared smoke request cannot select this PWA browser entry")
		}
		shared = loadPWASharedSmoke(t, "case")
		require.NotNil(t, shared)
		require.Equal(t, journey, shared.Journey)
		sharedSeal = registerPWASharedSeal(t, shared)
	}
	if runeOpen {
		require.NotNil(t, shared, "Rune open-mint must use the exact owned existing Regtest, never the default setup")
	}
	var cross *crossExpandRequest
	var crossBefore *crossExpandBaseline
	var crossAfter *crossExpandBaseline
	var crossAssertion error
	if feature == "rgb-cross-layer" {
		cross = readCrossExpandRequest(t)
		if cross != nil {
			// Register before any resource. An admitted assertion fails the test
			// here, after all original cleanups can veto the handoff.
			t.Cleanup(func() {
				if crossAssertion == nil {
					return
				}
				if !t.Failed() {
					if hash, err := cross.save(crossAfter); err == nil {
						t.Logf("cross_expand_ready: %s %s", cross.Token, hash)
					} else {
						t.Log("CrossLayer handoff evidence could not be persisted")
					}
				}
				t.Error(crossAssertion)
			})
		}
	}
	openingOrReady := feature == "l2-channel-opening-or-ready"
	if openingOrReady {
		feature = "l2-channel-open"
	}
	var channelPreparation sdkPWARegtestChannelPrepState
	posResume := feature == "pos-resume"
	sdkWASM := feature == "sdk-wasm"
	sdkUI := sdkWASM && os.Getenv("SAT20_SDK_UI_E2E") == "1"
	rgbMarketLimit := feature == "rgb-market-limit"
	rgbMarketLaunch := feature == "rgb-market-launchpool"
	rgbMarketAmm := feature == "rgb-market-amm"
	rgbMarketShared := feature == "rgb-market-shared"
	rgbBackupOnly := feature == "rgb-priority-backup"
	rgbPriority := feature == "rgb-priority-new" || rgbBackupOnly
	rgbSharedSplice := feature == "rgb-acceptance-shared-splice"
	rgbShared := feature == "rgb-acceptance-shared" || rgbSharedSplice
	rgbCrossLayer := feature == "rgb-cross-layer" || rgbMarketLimit || rgbMarketLaunch || rgbMarketAmm || rgbMarketShared || rgbShared || rgbPriority || rgbPeerOffline
	mainWalletFunds := feature == mainWalletFundsFeature
	var mainWalletFixture map[string]any
	v2AssetSplice := feature == "l2-channel-v2-asset-splice" || feature == "l2-channel-v2-asset-splice-diagnostic"
	firstPOS := pwaPOSFromFirst(t)
	activationHeight := sdkPWARegtestPOSV2ActivationHeight
	if firstPOS {
		activationHeight = pwaFirstPOSHeight
	}
	closeAfterSplice := feature == "l2-channel-v2-asset-splice" && os.Getenv("SAT20_PWA_CLOSE_AFTER_SPLICE") == "1"
	var rgbCrossLayerFunding map[string]string
	var rgbCoreStakeEvidence map[string]string

	var network *realSatoshiNet
	if shared != nil {
		network = preparePWASharedNodes(t, shared, sharedSeal)
	} else if rgbCrossLayer && os.Getenv("SAT20_REAL_RGB_REORG") == "1" {
		network = rgbForkNodes(t)
	} else {
		network = prepareSDKPWARegtestNodes(t)
	}
	_, currentHeight, err := network.Bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	require.GreaterOrEqual(t, currentHeight, int32(3), "reuse only the existing H1/H2/H3 regtest chain")
	if feature == "l2-channel-activation" {
		if os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" && currentHeight < sdkPWARegtestPOSV2ReviewedStartHeight {
			// Reproduce the reviewed pre-activation height with real signed
			// transactions in this group's new chain, not a retained H20 DB.
			a, b, _, closeWallet := prepareSDKPWARegtestAssetsWithClose(t, true)
			attachRGB11RegtestWallet(t, a, network)
			for currentHeight < sdkPWARegtestPOSV2ReviewedStartHeight {
				baselineHash, baselineHeight, readErr := network.Bootstrap.Client.GetBestBlock()
				require.NoError(t, readErr)
				baselineBlock := blockAtHeight(t, network.Bootstrap, baselineHeight)
				requireE2EAccountWrite(t, a)
				submitted := time.Now()
				tx, sendErr := a.SendAssets_SatsNet(a.GetWallet().GetAddress(), wallet.PLAIN_ASSET.String(), "10000", nil)
				require.NoError(t, sendErr)
				require.NotNil(t, tx)
				_, confirmed, _, _ := waitForScheduledSatsNetTx(t, network, tx.TxID(), submitted,
					baselineHeight, baselineHash, baselineBlock.Header.Timestamp)
				require.Equal(t, baselineHeight+1, confirmed)
				currentHeight = confirmed
			}
			closeWallet(a)
			closeWallet(b)
		}
		require.Equal(t, sdkPWARegtestPOSV2ReviewedStartHeight, currentHeight,
			"activation must reuse the reviewed nodes-anchor chain without advancing it first")
		require.Less(t, currentHeight, sdkPWARegtestPOSV2ActivationHeight,
			"the existing chain must still be below the reviewed POS v2 activation height")
		require.Equal(t, sdkPWARegtestPOSV2ActivationHeight, satschaincfg.RegressionNetParams.POSV2Height)
		require.Equal(t, sdkPWARegtestPOSV2ActivationHeight, satschaincfg.TestNetParams.POSV2Height)
		require.Equal(t, "32", os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT"))
	} else if v2AssetSplice || firstPOS {
		require.GreaterOrEqual(t, currentHeight, activationHeight,
			"v2 asset splicing must reuse the existing chain after POS v2 activation")
		require.Equal(t, activationHeight, satschaincfg.RegressionNetParams.POSV2Height)
		if !firstPOS {
			require.Equal(t, activationHeight, satschaincfg.TestNetParams.POSV2Height)
		}
		require.Equal(t, strconv.Itoa(int(activationHeight)), os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT"))
	} else if posResume {
		require.GreaterOrEqual(t, currentHeight, sdkPWARegtestPOSV2ActivationHeight,
			"selected POS continuation must reuse the existing chain after POS v2 activation")
		require.Equal(t, sdkPWARegtestPOSV2ActivationHeight, satschaincfg.RegressionNetParams.POSV2Height)
		require.Equal(t, sdkPWARegtestPOSV2ActivationHeight, satschaincfg.TestNetParams.POSV2Height)
		require.Equal(t, "32", os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT"))
	}
	for _, node := range network.Nodes {
		_, height, err := node.Client.GetBestBlock()
		require.NoError(t, err)
		require.Equal(t, currentHeight, height, "both existing regtest nodes must share the same height")
	}

	var ordinary1, ordinary2 *wallet.Manager
	var mine func(address string, blocks int)
	var closeWalletManager func(*wallet.Manager)
	if shared != nil || posResume || rgbShared || rgbMarketShared || rgbPriority || rgbColdProbe || mainWalletFunds || rgbExpandPage || rgbPeerOffline || faucetPage || nodeRolePage {
		ordinary1, ordinary2, mine, closeWalletManager = prepareSDKPWARegtestAssetsWithClose(t, true)
		if shared != nil || posResume || rgbColdProbe || mainWalletFunds {
			mine = func(address string, blocks int) { mineSDKPWARegtestL1WithoutWalletManager(t, address, blocks) }
		}
	} else {
		ordinary1, ordinary2, mine = prepareSDKPWARegtestAssets(t, true)
	}
	if rgbCrossLayer {
		if !rgbPeerOffline && os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" && os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") == "" && currentHeight < sdkPWARegtestPOSV2ActivationHeight-1 {
			attachRGB11RegtestWallet(t, ordinary1, network)
			_, err := activateSDKPWARegtestPOSV2(t, t.Context(), network, ordinary1, sdkPWARegtestPOSV2ActivationHeight)
			require.NoError(t, err)
		}
		tip, height, err := network.Bootstrap.Client.GetBestBlock()
		require.NoError(t, err)
		if rgbPeerOffline {
			require.Greater(t, height, activationHeight, "offline RGB recovery requires a post-H1 chain")
		} else {
			require.Greater(t, height, sdkPWARegtestPOSV2ActivationHeight, "RGB requires a post-activation chain")
		}
		peerTip, peerHeight, err := network.Core.Client.GetBestBlock()
		require.NoError(t, err)
		require.Equal(t, height, peerHeight)
		require.Equal(t, *tip, *peerTip)
		currentHeight = height
		t.Logf("RGB post-activation tip: bootstrap/core height=%d hash=%s", height, tip)
	}
	usageCase := os.Getenv("SAT20_REAL_PWA_USAGE_CASE")
	var sharedActors pwaSharedActors
	var runeActors pwaRuneOpenActors
	if runeOpen {
		sharedActors, runeActors = loadPWARuneOpen(t, shared, network, ordinary1)
	} else if shared != nil {
		sharedActors = loadPWASharedActors(t, shared, network, ordinary1, ordinary2)
	} else if feature == "account-usage" && (usageCase == "" || usageCase == sdkPWARegtestPaidAccountUsageCase) {
		prepareSDKPWARegtestAccountUsageFunding(t, ordinary1, network, mine)
	}
	baselineHash, baselineHeight, err := network.Bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	for _, node := range network.Nodes {
		hash, height, err := node.Client.GetBestBlock()
		require.NoError(t, err)
		require.Equal(t, baselineHeight, height)
		require.Equal(t, *baselineHash, *hash)
		if os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") == "" {
			require.NoError(t, node.Client.SetGenerate(true, 1), "restore the configured transaction-gated scheduled miner after startup")
		}
		mining, err := node.Client.GetGenerate()
		require.NoError(t, err)
		require.True(t, mining)
	}
	t.Cleanup(func() {
		for _, node := range network.Nodes {
			if node.Client == nil {
				continue
			}
			_, height, err := node.Client.GetBestBlock()
			if err != nil {
				t.Errorf("read final %s regtest tip: %v", node.role, err)
				continue
			}
			if height < baselineHeight {
				t.Errorf("final %s regtest height %d is below baseline %d", node.role, height, baselineHeight)
				continue
			}
			finalBaselineHash, err := node.Client.GetBlockHash(int64(baselineHeight))
			if err != nil {
				t.Errorf("read final %s regtest baseline hash: %v", node.role, err)
			} else if finalBaselineHash == nil || *finalBaselineHash != *baselineHash {
				t.Errorf("final %s regtest hash changed at baseline height %d", node.role, baselineHeight)
			}
			for blockHeight := baselineHeight + 1; blockHeight <= height; blockHeight++ {
				blockHash, err := node.Client.GetBlockHash(int64(blockHeight))
				if err != nil || blockHash == nil {
					t.Errorf("read %s regtest block hash at %d: %v", node.role, blockHeight, err)
					break
				}
				block, err := node.Client.GetBlock(blockHash)
				if err != nil {
					t.Errorf("read %s regtest block at %d: %v", node.role, blockHeight, err)
					break
				}
				if len(block.Transactions) <= 1 {
					t.Errorf("scheduled miner created an empty regtest block at height %d on %s", blockHeight, node.role)
				}
			}
		}
	})
	seeds := readSDKPWARegtestMnemonics(t)
	bootstrapKey := keyFromMnemonic(t, seeds["bootstrap"], 0)
	coreKey := keyFromMnemonic(t, seeds["core"], 0)
	witnessScript, anchorPkScript, err := wallet.GetP2WSHscript(
		bootstrapKey.PubKey().SerializeCompressed(), coreKey.PubKey().SerializeCompressed())
	require.NoError(t, err)

	anchorTx := findAnchorTx(t, blockAtHeight(t, network.Bootstrap, 1))
	require.Len(t, anchorTx.TxOut, 3, "existing H1 anchor has channel funding, ascending metadata, and channel ID outputs")
	plainTicker := ordinary1.GetTickerInfo(wallet.ParseAssetString(wallet.PLAIN_ASSET.String()))
	require.NotNil(t, plainTicker, "the SDK plain ticker defines the H1 ascending metadata")
	wantAscending := fmt.Sprintf("%s-%s-%d-%d", plainTicker.AssetName.String(),
		plainTicker.MaxSupply, plainTicker.Divisibility, plainTicker.N)
	for outputIndex := 1; outputIndex <= 2; outputIndex++ {
		require.Equal(t, int64(0), anchorTx.TxOut[outputIndex].Value,
			"H1 metadata output must not carry channel funds")
		require.Empty(t, anchorTx.TxOut[outputIndex].Assets,
			"H1 metadata output must not carry assets")
	}
	ascendingType, ascendingData, err := sindexercommon.ReadDataFromNullDataScript(anchorTx.TxOut[1].PkScript)
	require.NoError(t, err)
	require.Equal(t, uint8(sindexercommon.CONTENT_TYPE_ASCENDING), ascendingType)
	require.Equal(t, wantAscending, string(ascendingData))
	channelIDType, channelIDData, err := sindexercommon.ReadDataFromNullDataScript(anchorTx.TxOut[2].PkScript)
	require.NoError(t, err)
	require.Equal(t, uint8(sindexercommon.CONTENT_TYPE_CHANNELID), channelIDType)
	anchorData, err := wallet.ParseStandardAnchorScript(anchorTx.TxIn[0].SignatureScript)
	require.NoError(t, err)
	require.Equal(t, witnessScript, anchorData.WitnessScript)
	require.Equal(t, anchorPkScript, anchorTx.TxOut[0].PkScript)
	fundingPoint := anchorData.Utxo
	parts := strings.Split(fundingPoint, ":")
	require.Len(t, parts, 2)
	vout64, err := strconv.ParseUint(parts[1], 10, 32)
	require.NoError(t, err)
	// This is historical provenance. A confirmed withdrawal may legitimately
	// spend the original L1 carrier without invalidating the existing H1/H2.
	coreFundingHex := strings.TrimSpace(string(realRegtestBitcoinCLI(t, "getrawtransaction", parts[0], "false")))
	fundingTx, err := wallet.DecodeMsgTx(coreFundingHex)
	require.NoError(t, err)
	require.Equal(t, parts[0], fundingTx.TxHash().String())
	require.Less(t, vout64, uint64(len(fundingTx.TxOut)))
	indexedFundingHex, err := ordinary1.GetIndexerClient().GetRawTx(parts[0])
	require.NoError(t, err)
	require.Equal(t, strings.ToLower(coreFundingHex), strings.ToLower(indexedFundingHex),
		"indexer and Core must retain the same witness-bearing original funding bytes")
	fundingValue := fundingTx.TxOut[vout64].Value
	fundingScript := fundingTx.TxOut[vout64].PkScript
	require.Equal(t, anchorData.Value, fundingValue)
	require.Equal(t, anchorData.Value, anchorTx.TxOut[0].Value)
	require.Equal(t, anchorPkScript, fundingScript)
	fundingOutput := indexercommon.NewTxOutput(fundingValue)
	fundingOutput.OutPointStr = fundingPoint
	fundingOutput.OutValue.PkScript = fundingScript
	bitcoinTxInfo, err := ordinary1.GetIndexerClient().GetTxInfo(parts[0])
	require.NoError(t, err)
	require.NotNil(t, bitcoinTxInfo)
	require.Equal(t, parts[0], bitcoinTxInfo.TxID)
	require.Greater(t, bitcoinTxInfo.Confirmations, uint64(0))
	require.Greater(t, bitcoinTxInfo.BlockHeight, int64(0))
	coreBlockHash := strings.TrimSpace(string(realRegtestBitcoinCLI(t, "getblockhash", strconv.FormatInt(bitcoinTxInfo.BlockHeight, 10))))
	require.Len(t, coreBlockHash, 64)
	indexedBlockHash, err := ordinary1.GetIndexerClient().GetBlockHash(int(bitcoinTxInfo.BlockHeight))
	require.NoError(t, err)
	require.Equal(t, strings.ToLower(coreBlockHash), strings.ToLower(indexedBlockHash),
		"L1 indexer confirmation height must identify the same Core block")

	// The full SatoshiNet node is the historical source for H1/H2. Export the
	// actual witness-bearing H2 bytes so the browser independently checks the
	// SatoshiNet indexer's raw transaction and confirmation metadata.
	confirmedAnchor, h2, h1BlockHash, h2BlockHash := verifyAnchorHistory(t, network, ordinary1,
		witnessScript, fundingPoint, fundingOutput)
	require.Equal(t, anchorTx.TxHash(), confirmedAnchor.TxHash())
	require.Equal(t, anchorTx.TxHash(), h2.TxIn[0].PreviousOutPoint.Hash)
	require.Equal(t, uint32(0), h2.TxIn[0].PreviousOutPoint.Index)
	require.Len(t, h2.TxOut, 1)
	require.Equal(t, anchorData.Value-1000, h2.TxOut[0].Value,
		"H2 must preserve the existing 1000-sat channel-spend fee")
	require.Equal(t, int64(1000), anchorData.Value-h2.TxOut[0].Value)
	prevOutput := confirmedAnchor.TxOut[0]
	fetcher := txscript.NewCannedPrevOutputFetcher(prevOutput.PkScript, prevOutput.Value, prevOutput.Assets)
	hashes := txscript.NewTxSigHashes(h2, fetcher)
	engine, err := txscript.NewEngine(prevOutput.PkScript, h2, 0, txscript.StandardVerifyFlags, nil,
		hashes, prevOutput.Value, prevOutput.Assets, fetcher)
	require.NoError(t, err)
	require.NoError(t, engine.Execute(), "the persisted H2 witness must satisfy the real two-key script")
	h2RawHex, err := wallet.EncodeMsgTx_SatsNet(h2)
	require.NoError(t, err)
	require.NotEmpty(t, h2RawHex)

	ascend, err := ordinary1.GetIndexerRPCClient_SatsNet().GetAscendData(fundingPoint)
	require.NoError(t, err)
	require.NotNil(t, ascend)
	require.Equal(t, fundingPoint, ascend.FundingUtxo)
	require.Equal(t, confirmedAnchor.TxID(), ascend.AnchorTxId)
	require.Equal(t, 1, ascend.Height)
	require.Equal(t, anchorData.Value, ascend.Value)
	_, channelAddresses, _, err := txscript.ExtractPkScriptAddrs(anchorPkScript, wallet.GetChainParam_SatsNet())
	require.NoError(t, err)
	require.Len(t, channelAddresses, 1)
	channelAddress := channelAddresses[0].EncodeAddress()
	require.Equal(t, channelAddress, string(channelIDData),
		"H1 channel ID metadata must match the channel address from its funding script")
	require.Equal(t, channelAddress, ascend.Address,
		"ascending history must retain the actual H1 channel address separately from its H2 recipient")
	ledger, err := ordinary1.GetIndexerRPCClient_SatsNet().GetChannelLedger(ascend.Address)
	require.NoError(t, err)
	var anchorLedgerEntry *sindexercommon.ChannelLedgerEntry
	for _, entry := range ledger {
		if entry != nil && entry.Direction == "ascending" && entry.Operation == "ascending" &&
			entry.L2TxId == confirmedAnchor.TxID() && entry.L1TxId == parts[0] {
			for _, outpoint := range entry.L1Outpoints {
				if outpoint == fundingPoint {
					anchorLedgerEntry = entry
					break
				}
			}
		}
	}
	require.NotNil(t, anchorLedgerEntry, "the existing L2 ledger must link H1 to the exact L1 outpoint")
	require.Equal(t, anchorData.Value, anchorLedgerEntry.Value)

	address := ordinary1.GetWallet().GetAddress()
	if shared != nil {
		require.Equal(t, sharedActors.AnchorA0, address, "shared business actors must not replace the original H2 recipient")
	}

	portBase := sdkPWARegtestSatoshiNetPortBase(t)
	config := sdkPWARegtestConfig{
		Env: "dev", Chain: "regtest", Mode: "light", Log: "debug",
		Peers: []string{
			"b@" + network.Bootstrap.nodePubKey + "@http://" + network.Bootstrap.stpAddr + "/regtest",
			"s@" + network.Core.nodePubKey + "@http://" + network.Core.stpAddr + "/regtest",
		},
		IndexerL1: sdkPWARegtestEndpoint{Scheme: "http", Host: "127.0.0.1:30143", Proxy: "btc/regtest"},
		IndexerL2: sdkPWARegtestEndpoint{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", portBase+12), Proxy: "regtest"},
	}
	l1URL, err := url.Parse(os.Getenv("SAT20_REAL_L1_INDEXER"))
	require.NoError(t, err)
	l1IP := net.ParseIP(l1URL.Hostname())
	require.True(t, l1URL.Scheme == "http" && l1IP != nil && l1IP.IsLoopback() && l1URL.Port() != "" && l1URL.User == nil)
	require.Equal(t, "/btc/regtest", strings.TrimRight(l1URL.Path, "/"))
	config.IndexerL1 = sdkPWARegtestEndpoint{Scheme: l1URL.Scheme, Host: l1URL.Host, Proxy: "btc/regtest"}
	bootstrapURL, err := network.Bootstrap.IndexerURL("regtest")
	require.NoError(t, err)
	coreURL, err := network.Core.IndexerURL("regtest")
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("http://127.0.0.1:%d/regtest", portBase+2), bootstrapURL)
	require.Equal(t, fmt.Sprintf("http://127.0.0.1:%d/regtest", portBase+12), coreURL)
	requireBrowserSDKPWARegtestOrigin(t, network)

	_, source, _, ok := runtime.Caller(0)
	require.True(t, ok)
	sdk := filepath.Dir(filepath.Dir(source))
	pwa := filepath.Join(sdk, "..", "pwa")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if deadline, ok := t.Deadline(); ok {
		ctx, cancel = context.WithDeadline(context.Background(), deadline.Add(-20*time.Second))
		defer cancel()
	}
	var wasmActivation []int32
	if sdkUI || feature == "l2-channel-activation" || v2AssetSplice || firstPOS || rgbCrossLayer || os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") != "" {
		wasmActivation = []int32{activationHeight}
	}
	wasmPath, wasmRuntimePath := func() (string, string) {
		if feature == rgbAccountProxyFeature && rgbManualColdSelected() {
			defer bindRGBManualColdTrace(t)()
		}
		return buildPWAWalletRuntime(t, ctx, sdk, wasmActivation...)
	}()
	wasmBytes, err := os.ReadFile(wasmPath)
	require.NoError(t, err)
	runtimeBytes, err := os.ReadFile(wasmRuntimePath)
	require.NoError(t, err)
	wasmHash, runtimeHash := sha256.Sum256(wasmBytes), sha256.Sum256(runtimeBytes)
	t.Logf("private regtest WASM artifacts sha256 wallet=%x wasm_exec=%x", wasmHash, runtimeHash)

	// Stop SDK wallet writers before the browser opens its own ordinary-1
	// database. The browser only reads/reuses the existing on-chain state.
	actor := func(role string, manager *wallet.Manager) map[string]string {
		pkScript, err := wallet.GetPkScriptFromAddress(manager.GetWallet().GetAddress())
		require.NoError(t, err)
		return map[string]string{"mnemonic": seeds[role], "password": "regtest-acceptance-only",
			"address":   manager.GetWallet().GetAddress(),
			"pk_script": hex.EncodeToString(pkScript)}
	}
	var originalConsignment string
	if feature == "rgb-resume" || feature == "rgb-remaining" || feature == "rgb-cancel-diagnostic" {
		_, err := ordinary1.RecoverAccountManagementFromRootMnemonic(ctx, seeds["ordinary-1"], "regtest-acceptance-only")
		require.NoError(t, err)
		restored, err := ordinary1.GetRGB11State()
		require.NoError(t, err)
		var original *rgb11wallet.TransferState
		for _, transfer := range restored.Transfers {
			if transfer.Direction == "send" && transfer.WitnessTxID == "41a4379b9c9aad9b8ed2742e666a8321ee7739879fa65e1e5f66935b29bc2a0a" {
				require.Nil(t, original)
				original = transfer
			}
		}
		require.NotNil(t, original)
		store := rgb11wallet.NewProjectionStore(ordinary1.GetDB(), nil)
		require.NoError(t, store.SetScope(fmt.Sprintf("wallet-%d-account-%d-rgb11v2", ordinary1.GetCurrentWalletId(), ordinary1.GetCurrentAccountId())))
		material, err := store.LoadObject(original.ConsignmentHash)
		require.NoError(t, err)
		digest := sha256.Sum256(material)
		require.Equal(t, original.ConsignmentHash, hex.EncodeToString(digest[:]))
		originalConsignment = string(material)
	}
	actorA, actorB := actor("ordinary-1", ordinary1), actor("ordinary-2", ordinary2)
	if feature == "l2-plain-send" && os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" {
		prepareSDKPWARegtestL2PlainFunding(t, ordinary1, ordinary2, network, requireE2EFirstBackup)
	}
	var sdkWASMOwner, sdkWASMBuyer map[string]string
	var sdkWASMPSBT map[string]any
	var uiActors map[string]map[string]string
	if sdkUI {
		require.GreaterOrEqual(t, currentHeight, int32(32), "advance the real SatoshiNet network beyond POSv2 before RGB tests")
		uiActors = prepareSDKUIActors(t, ordinary1, network, mine)
		sdkWASMOwner, sdkWASMBuyer = uiActors["manual_owner"], uiActors["manual_receiver"]
	} else if sdkWASM {
		if os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" && os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") == "" {
			const wasmPayerMin = 11_010_000
			prepareRegtestPlainCoins(t, ordinary1, ordinary2, 1, 0, wasmPayerMin, mine)
			prepareRegtestPlainCoins(t, ordinary1, ordinary2, 0, 1, 3_010_000, mine)
		}
		sdkWASMOwner, sdkWASMBuyer, sdkWASMPSBT = prepareSDKPWARegtestSDKWASMFixture(t, network,
			ordinary1, ordinary2, mine, config)
	}
	confirmationAddress := ordinary1.GetWallet().GetAddressByIndex(1)
	var officialInvoicePath string
	rgbOfficialReturn := feature == rgbOfficialReturnFeature
	rgbOfficialBlind := feature == rgbOfficialBlindFeature
	if feature == "official-invoice-in" || rgbOfficialReturn || rgbOfficialBlind {
		runtime := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
		signerPath := filepath.Join(runtime, "rgb-official-invoice.json")
		count := 2
		if rgbOfficialReturn || rgbOfficialBlind {
			signerPath = filepath.Join(runtime, rgbOfficialReturnFixture)
			count = 1
		} else {
			officialInvoicePath = signerPath
		}
		var signer struct {
			FundAddress string `json:"fundAddress"`
		}
		info, err := os.Lstat(signerPath)
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular() && info.Mode().Perm() == 0o600, "official RGB signer fixture must be private")
		data, err := os.ReadFile(signerPath)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &signer))
		require.True(t, strings.HasPrefix(signer.FundAddress, "bcrt1q"), "fund only the verified Regtest bech32 signer")
		prepareRegtestPlainCoins(t, ordinary1, ordinary2, 1, 0, 300_000, mine)
		txid, _, err := ordinary1.BatchSendPlainSats(signer.FundAddress, 100_000, count, 2, nil)
		require.NoError(t, err, "fund the independent official CLI signer")
		confirmSDKPWARegtestL1SDKTransaction(t, ordinary1, txid, mine)
	}
	var spSecondSender map[string]string
	if feature == "l1-silentpay" {
		require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "fund the second sender only on the runner-owned chain")
		spSecondSender = sdkPWARegtestSyntheticIdentity(t, "silentpay-second-payer")
		txid, _, err := ordinary1.BatchSendPlainSats(spSecondSender["address"], 100_000, 1, 2, nil)
		require.NoError(t, err, "fund the second sender from an existing regtest wallet")
		confirmSDKPWARegtestL1SDKTransaction(t, ordinary1, txid, mine)
	}
	if posResume {
		confirmationAddress = ordinary2.GetWallet().GetAddressByIndex(1)
	}
	var rgbSender, rgbReceiver map[string]string
	var directSender, directReceiver map[string]string
	var invoiceSender, invoiceReceiver map[string]string
	rgbOfficialAccept := feature == "rgb-official-invoice-out-accept"
	rgbOfficialOut := feature == "rgb-official-invoice-out" || rgbOfficialAccept || rgbOfficialReturn || rgbOfficialBlind
	rgbOffline := feature == "rgb-offline-balance" || rgbOfficialOut
	rgbOrdinarySend := feature == rgbOrdinarySendFeature
	rgbManual := feature == "rgb" || feature == "rgb-ifa-inflation"
	rgbDirect := feature == "rgb" || feature == "rgb-address" || rgbOrdinarySend
	rgbChildInvoice := feature == "rgb-child-invoice"
	var accountProxy map[string]any
	if feature == rgbAccountProxyFeature {
		accountProxy = prepareRGBAccountProxy(t, ordinary1, ordinary2, seeds["ordinary-1"], mine)
	}
	var coldProbe map[string]any
	coldCheckpoint := rgbColdProbe && os.Getenv("SAT20_REAL_PWA_RGB_COLD_PROBE") == rgbColdCheckpointMode
	if rgbColdProbe {
		coldProbe = prepRGBColdProbe(t, network, ordinary1, ordinary2, mine, coldCheckpoint)
	}
	rgbAccountScope := feature == "rgb-address" && os.Getenv("SAT20_PWA_RGB_ACCOUNT_SCOPE") == "1"
	if rgbAccountScope {
		require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "account-scope Direct uses only the runner-owned chain")
		require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	}
	if rgbManual || rgbDirect || rgbChildInvoice || rgbShared {
		for i, manager := range []*wallet.Manager{ordinary1, ordinary2} {
			_, err := manager.RecoverAccountManagementFromRootMnemonic(ctx, seeds[[]string{"ordinary-1", "ordinary-2"}[i]], "regtest-acceptance-only")
			require.NoError(t, err, "synchronize existing RGB account scopes before selecting acceptance actors")
		}
	}
	if rgbOffline {
		// One genuinely fresh issuer and real Bitcoin funding. Offline
		// display acceptance does not need proxy, another wallet, or a send.
		require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "fund only the runner-owned regtest chain")
		_, err := ordinary1.RecoverAccountManagementFromRootMnemonic(ctx, seeds["ordinary-1"], "regtest-acceptance-only")
		require.NoError(t, err)
		rgbSender = sdkPWARegtestSyntheticIdentity(t, fmt.Sprintf("pwa-rgb-offline-%d", time.Now().UnixNano()))
		// Readiness split mature white sats for account 0. Account 1 was
		// used as a mining sink; its raw coinbases are not plain funding.
		require.NoError(t, ordinary1.SwitchAccount(0))
		const piece, count, rate = int64(1_000_000), 3, 2
		if os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" && os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") == "" {
			const offlinePayerMin = piece*count + 10_000
			prepareRegtestPlainCoins(t, ordinary1, ordinary2, 1, 0, offlinePayerMin, mine)
		}
		payer := ordinary1.GetWallet().GetAddress()
		rpc, ok := ordinary1.GetIndexerRPCClient().(*wallet.IndexerRPCClientMgr)
		require.True(t, ok)
		confirmedPlain := make(map[string]bool)
		var available int64
		for _, out := range rpc.GetUtxoListWithTicker(payer, &indexercommon.ASSET_PLAIN_SAT) {
			if out == nil || len(out.Assets) != 0 || ordinary1.IsLocked(payer, out.OutPoint) {
				continue
			}
			status, err := rpc.GetBitcoinUTXOStatus(out.OutPoint)
			require.NoError(t, err)
			if status != nil && status.Unspent && status.Confirmations > 0 && status.Value == out.Value &&
				status.PkScript == hex.EncodeToString(out.PkScript) {
				confirmedPlain[out.OutPoint] = true
				available += out.Value
			}
		}
		require.Greater(t, available, piece*count+int64(5000), "fund the new issuer from confirmed, unlocked white sats plus fees")
		payment, _, err := ordinary1.BatchSendAssets(rgbSender["address"], indexercommon.ASSET_PLAIN_SAT.String(),
			strconv.FormatInt(piece, 10), count, rate, nil)
		require.NoError(t, err)
		require.NotNil(t, payment)
		for _, input := range payment.TxIn {
			require.True(t, confirmedPlain[input.PreviousOutPoint.String()], "RGB offline fixture used an unchecked funding input")
		}
		txid := payment.TxID()
		confirmSDKPWARegtestL1SDKTransaction(t, ordinary1, txid, mine)
		outputs := rpc.GetUtxoListWithTicker(rgbSender["address"], &indexercommon.ASSET_PLAIN_SAT)
		require.Len(t, outputs, count)
		received := make(map[string]bool, count)
		for _, out := range outputs {
			require.NotNil(t, out)
			require.True(t, strings.HasPrefix(out.OutPoint, txid+":"))
			require.Equal(t, piece, out.Value)
			require.Empty(t, out.Assets)
			status, err := rpc.GetBitcoinUTXOStatus(out.OutPoint)
			require.NoError(t, err)
			require.NotNil(t, status)
			require.True(t, status.Unspent)
			require.Positive(t, status.Confirmations)
			received[out.OutPoint] = true
		}
		require.Len(t, received, count)
	}
	if rgbManual {
		// Keep old account-0 intents intact. Independent RGB journeys use
		// fixed authorized scopes; an unresolved scope fails instead of rotating.
		original := make([]*rgb11wallet.RGB11State, 2)
		for i, manager := range []*wallet.Manager{ordinary1, ordinary2} {
			original[i], err = manager.GetRGB11State()
			require.NoError(t, err)
		}
		for _, index := range []uint32{2} {
			for i, manager := range []*wallet.Manager{ordinary1, ordinary2} {
				require.NoError(t, manager.SwitchAccount(index))
				_, err := manager.RefreshRGB11State(ctx)
				require.NoError(t, err)
				state, err := manager.GetRGB11State()
				require.NoError(t, err)
				require.Equal(t, "ok", state.ConsistencyStatus, "RGB acceptance scope must be consistent; retain unresolved history on failure")
				for _, transfer := range state.Transfers {
					require.Contains(t, []string{"settled", "rejected", "failed", "conflicted"}, transfer.Status,
						"RGB acceptance scope has an unfinished transfer; do not cancel or replace it")
				}
				for _, reservation := range state.Reservations {
					require.Contains(t, []string{"settled", "rejected", "failed", "conflicted", "expired", "cancelled"}, reservation.Status,
						"RGB acceptance scope has an active reservation; preserve it")
				}
				t.Logf("isolated RGB browser actor ordinary-%d account=%d address=%s transfers=%d reservations=%d consistency=%s",
					i+1, index, manager.GetWallet().GetAddress(), len(state.Transfers), len(state.Reservations), state.ConsistencyStatus)
			}
			prepareSDKPWARegtestRGBBrowserCoins(t, ordinary1, ordinary2, mine)
			a, b := actor("ordinary-1", ordinary1), actor("ordinary-2", ordinary2)
			a["account_index"], b["account_index"] = strconv.Itoa(int(index)), strconv.Itoa(int(index))
			rgbSender, rgbReceiver = a, b
		}
		for i, manager := range []*wallet.Manager{ordinary1, ordinary2} {
			require.NoError(t, manager.SwitchAccount(0))
			preserved, err := manager.GetRGB11State()
			require.NoError(t, err)
			require.Equal(t, original[i].Transfers, preserved.Transfers, "account-0 transaction history must remain intact")
			require.Equal(t, original[i].Reservations, preserved.Reservations, "account-0 reservations must remain intact")
		}
	}
	if rgbDirect || rgbChildInvoice || rgbShared {
		// Start each browser journey with independent funded roots. Direct
		// stays root-only; the separate Invoice leaf creates its child in UI.
		runID := fmt.Sprintf("pwa-direct-%d", time.Now().UnixNano())
		directSender = sdkPWARegtestSyntheticIdentity(t, runID+"-sender")
		directReceiver = sdkPWARegtestSyntheticIdentity(t, runID+"-receiver")
		recipients := []map[string]string{directSender, directReceiver}
		if rgbShared {
			invoiceSender = sdkPWARegtestSyntheticIdentity(t, runID+"-invoice-sender")
			invoiceReceiver = sdkPWARegtestSyntheticIdentity(t, runID+"-invoice-receiver")
			recipients = append(recipients, invoiceSender, invoiceReceiver)
			used := map[string]bool{actorA["address"]: true, actorB["address"]: true}
			for _, recipient := range recipients {
				require.False(t, used[recipient["address"]], "each RGB lane must have separate funded roots")
				used[recipient["address"]] = true
			}
		}
		if rgbOrdinarySend {
			rgbSender = sdkPWARegtestSyntheticIdentity(t, runID+"-witness-sender")
			rgbReceiver = sdkPWARegtestSyntheticIdentity(t, runID+"-witness-receiver")
			recipients = append(recipients, rgbSender, rgbReceiver)
			used := map[string]bool{actorA["address"]: true, actorB["address"]: true}
			for _, recipient := range recipients {
				require.True(t, strings.HasPrefix(recipient["address"], "bcrt1p"))
				require.False(t, used[recipient["address"]], "ordinary RGB send pairs must use independent funded roots")
				used[recipient["address"]] = true
			}
		}
		require.NoError(t, ordinary1.SwitchAccount(1))
		if rgbOrdinarySend {
			prepareRegtestPlainCoins(t, ordinary1, ordinary2, 1, 0, 32_100_000, mine)
		}
		for _, recipient := range recipients {
			txid, _, err := ordinary1.BatchSendPlainSats(recipient["address"], 1_000_000, 8, 2, nil)
			require.NoError(t, err)
			confirmSDKPWARegtestL1SDKTransaction(t, ordinary1, txid, mine)
			if rgbOrdinarySend {
				checkRGBOrdinaryFunding(t, ordinary1, recipient, txid)
			}
		}
		require.NoError(t, ordinary1.SwitchAccount(0))
	}
	if feature == "mint-partial" {
		_, err := ordinary1.RecoverAccountManagementFromRootMnemonic(ctx, seeds["ordinary-1"], "regtest-acceptance-only")
		require.NoError(t, err, "synchronize existing RGB ownership before native inscription coin selection")
		_, err = ordinary1.RefreshRGB11State(ctx)
		require.NoError(t, err)
		prepareSDKPWARegtestMintReviewAssets(t, ordinary1, mine)
	}
	var brc20TransferPoint string
	brc20Sender, brc20Recipient := actorA, actorB
	var runeAsset string
	var runeBalances [2]string
	if feature == "l1-brc-transfer" || strings.HasPrefix(feature, "l1-runes") || (shared == nil && feature == "l1-funds") || feature == "l1-funds-resume" || feature == "asset-context" || strings.HasPrefix(feature, "l2-channel-") || rgbCrossLayer {
		_, err := ordinary1.RecoverAccountManagementFromRootMnemonic(ctx, seeds["ordinary-1"], "regtest-acceptance-only")
		require.NoError(t, err, "synchronize RGB carrier ownership before SDK inscription coin selection")
		_, err = ordinary1.RefreshRGB11State(ctx)
		require.NoError(t, err)
		if feature == "l1-brc-transfer" {
			source := ordinary1
			asset := &indexercommon.AssetName{Protocol: "brc20", Type: "f", Ticker: "pwbt"}
			if balance := ordinary1.GetAssetBalance("", asset); balance == nil || balance.Sign() == 0 {
				if peerBalance := ordinary2.GetAssetBalance("", asset); peerBalance != nil && peerBalance.String() == "250" {
					// A prior real send moves this fixed supply to the peer. Reuse
					// that holder rather than minting an already exhausted ticker.
					_, err := ordinary2.RecoverAccountManagementFromRootMnemonic(ctx, seeds["ordinary-2"], "regtest-acceptance-only")
					require.NoError(t, err, "synchronize the actual BRC20 holder's RGB carrier ownership")
					_, err = ordinary2.RefreshRGB11State(ctx)
					require.NoError(t, err)
					source, brc20Sender, brc20Recipient = ordinary2, actorB, actorA
				}
			}
			brc20TransferPoint = prepareSDKPWARegtestBRC20TransferAsset(t, source, mine)
		} else if strings.HasPrefix(feature, "l1-runes") {
			openMint := strings.Contains(feature, "-mint")
			runeAsset = prepareSDKPWARegtestRuneAsset(t, ordinary1, mine, openMint)
			name := indexercommon.NewAssetNameFromString(runeAsset)
			total := indexercommon.NewDecimal(0, 2)
			for i, actor := range []*wallet.Manager{ordinary1, ordinary2} {
				balance := actor.GetAssetBalance("", name)
				if balance == nil {
					balance = indexercommon.NewDecimal(0, 2)
				}
				runeBalances[i] = balance.String()
				total = total.AddAlignPrecision(balance)
			}
			require.Equal(t, "100", total.String(), "both fixed wallets must conserve the actual Rune supply")
		} else if strings.HasPrefix(feature, "l2-channel-") || rgbCrossLayer {
			active, err := ordinary1.AnchorOutputsActive()
			require.NoError(t, err)
			if feature == "l2-channel-activation" {
				require.Equal(t, "32", os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT"))
				require.Equal(t, sdkPWARegtestPOSV2ActivationHeight, wallet.GetChainParam_SatsNet().POSV2Height,
					"native SDK invoice selection must use the same activation height as the nodes")
				require.False(t, active, "the existing chain is below POS v2 activation before the controller advances it")
				balance := ordinary1.GetAssetBalance_SatsNet("", wallet.ParseAssetString(wallet.PLAIN_ASSET.String()))
				require.NotNil(t, balance, "ordinary-1 must read its real existing L2 plain balance before activation")
				require.Greater(t, balance.Int64(), int64(0), "activation blocks must use existing ordinary-1 L2 funds")
			} else if v2AssetSplice || firstPOS {
				require.Equal(t, strconv.Itoa(int(activationHeight)), os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT"))
				require.Equal(t, activationHeight, wallet.GetChainParam_SatsNet().POSV2Height,
					"native SDK invoice selection must use the activated POS v2 height")
				require.True(t, active, "the existing chain must already be past POS v2 activation")
			} else if rgbCrossLayer {
				require.Equal(t, sdkPWARegtestPOSV2ActivationHeight, wallet.GetChainParam_SatsNet().POSV2Height)
				require.True(t, active, "RGB requires active Anchor outputs")
			} else if os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") != "" {
				require.Equal(t, sdkPWARegtestPOSV2ActivationHeight, wallet.GetChainParam_SatsNet().POSV2Height)
				require.Equal(t, currentHeight >= sdkPWARegtestPOSV2ActivationHeight, active,
					"SDK activation must match the existing attached chain")
			} else {
				require.Empty(t, os.Getenv("SATOSHINET_RPCTEST_POS_V2_HEIGHT"), "preserve the existing unscheduled regtest upgrade configuration")
				require.False(t, active, "this case reuses the existing unactivated chain")
			}
			// Ordinary-1 already owns the persistent preparation channel. Keep
			// it intact and use the other fixed ordinary wallet for first opening.
			_, err = ordinary2.RecoverAccountManagementFromRootMnemonic(ctx, seeds["ordinary-2"], "regtest-acceptance-only")
			require.NoError(t, err)
			_, err = ordinary2.RefreshRGB11State(ctx)
			require.NoError(t, err)
			channelFeature := feature
			if rgbCrossLayer {
				channelFeature = "l2-channel-splice"
				prepareSDKPWARegtestRGBBrowserCoinsWithTargets(t, ordinary1, ordinary2, 1, 7, mine)
			}
			if mainWalletFunds {
				mainWalletFixture = prepareMainWalletFixtures(t, network, ordinary1, ordinary2, mine)
				channelPreparation = sdkPWARegtestChannelReadyReused
			} else {
				_, channelPreparation = prepareSDKPWARegtestChannelPrerequisites(t, channelFeature, ordinary1, ordinary2, mine)
			}
			if rgbCrossLayer && !rgbPriority {
				rgbCrossLayerFunding = prepareSDKPWARegtestRGBCrossLayerPlainFunding(t, ordinary1,
					ordinary2.GetWallet().GetAddress(), network)
				rgbCoreStakeEvidence = prepareSDKPWARegtestCoreDogcoinStake(t, ordinary2, network, mine)
				_, currentHeight, err = network.Bootstrap.Client.GetBestBlock()
				require.NoError(t, err, "read the synchronized L2 height after the real Core stake anchor")
				for _, node := range network.Nodes {
					_, nodeHeight, heightErr := node.Client.GetBestBlock()
					require.NoError(t, heightErr)
					require.Equal(t, currentHeight, nodeHeight, "both nodes must share the confirmed Core stake anchor height")
				}
			}
			if v2AssetSplice {
				assetBalance := ordinary2.GetAssetBalance("", wallet.ParseAssetString("ordx:f:pwapos"))
				require.NotNil(t, assetBalance, "B0 must read its existing real PWAPOS balance from Bitcoin")
				require.GreaterOrEqual(t, assetBalance.Int64(), int64(1200),
					"reuse at least 1200 existing PWAPOS units; do not inject or recreate the asset")
				if feature == "l2-channel-v2-asset-splice-diagnostic" {
					asset := indexercommon.NewAssetNameFromString("ordx:f:pwapos")
					carriers := ordinary2.GetIndexerClient().GetUtxoListWithTicker(ordinary2.GetWallet().GetAddress(), asset)
					require.NotEmpty(t, carriers, "diagnostic preflight requires the existing indexed PWAPOS carrier")
					unspentCarrier := false
					for _, carrier := range carriers {
						require.NotNil(t, carrier)
						parts := strings.Split(carrier.OutPoint, ":")
						require.Len(t, parts, 2, "indexed PWAPOS carrier must identify an exact Bitcoin outpoint")
						vout, parseErr := strconv.ParseUint(parts[1], 10, 32)
						require.NoError(t, parseErr)
						_, _, unspent := bitcoinUnspentAt(t, parts[0], uint32(vout))
						if unspent {
							unspentCarrier = true
						}
					}
					require.True(t, unspentCarrier, "diagnostic preflight requires the original PWAPOS carrier to remain unspent")
				}
			}
		} else {
			prepareSDKPWARegtestORDXSendAsset(t, ordinary1, mine)
		}
		if strings.HasPrefix(feature, "l1-runes") {
			original := prepareSDKPWARegtestMixedRuneCarrier(t, ordinary1, mine)
			require.NotNil(t, original)
			require.Equal(t, int64(660), original.OutValue.Value)
			require.Len(t, original.Assets, 2)
			for _, asset := range original.Assets {
				switch asset.Name.Protocol {
				case "runes":
					require.Equal(t, "100", asset.Amount.String())
				case "ordx":
					require.Equal(t, "o", asset.Name.Type)
					require.Equal(t, "1", asset.Amount.String())
				default:
					t.Fatalf("unexpected mixed protection asset protocol %s", asset.Name.Protocol)
				}
			}
			point := strings.Split(original.OutPointStr, ":")
			require.Len(t, point, 2)
			checkProtected := func() {
				var unspent map[string]any
				require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "gettxout", point[0], point[1], "true"), &unspent))
				require.NotNil(t, unspent, "the exact mixed Rune/NFT carrier must remain unspent")
			}
			checkProtected()
			t.Cleanup(checkProtected)
		}
	}
	var privateChannelID string
	if strings.HasPrefix(feature, "l2-channel-") || posResume || rgbCrossLayer {
		privateChannelID, err = ordinary2.GetChannelAddress()
		require.NoError(t, err)
		require.NotEmpty(t, privateChannelID)
	}
	if (feature == "l2-channel-private-btc" || closeAfterSplice) && os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" {
		prepareSDKPWARegtestL2PlainFunding(t, ordinary1, ordinary2, network, requireE2EFirstBackup)
		waitRGB11RegtestPeerChannelReady(t, ordinary2, network, privateChannelID)
	}
	if feature == "l1-brc-balance" && os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" {
		attachRGB11RegtestWallet(t, ordinary1, network)
		requireE2EAccountWrite(t, ordinary1)
		prepareSDKPWARegtestBRC20BalanceAsset(t, ordinary1, mine)
	}
	var marketLimit rgbLimitFixture
	if rgbMarketLimit {
		marketLimit = prepareRGBLimitFixture(t, network, ordinary2, ordinary1, privateChannelID, mine)
	}
	var marketLaunch rgbLaunchFixture
	if rgbMarketLaunch {
		marketLaunch = prepareRGBLaunchFixture(t, network, ordinary1, ordinary2, mine)
	}
	var marketAmm rgbAmmFixture
	if rgbMarketAmm {
		marketAmm = prepareRGBAmmFixture(t, network, ordinary2, ordinary1, privateChannelID, mine)
	}
	var marketBlocked map[string]string
	if rgbMarketShared {
		marketLimit, marketAmm, marketBlocked = prepRGBMarketShared(t, network, ordinary1, ordinary2, privateChannelID)
		require.True(t, marketLimit.Asset != "" || marketAmm.Asset != "", "neither native Market fixture is ready")
	}
	var prioritySeed string
	var priorityBackup map[string]map[string]string
	if rgbPriority {
		prioritySeed, priorityBackup = prepRGBPriority(t, network, ordinary1, ordinary2, actorA, actorB, rgbBackupOnly)
		require.True(t, prioritySeed != "" || priorityBackup != nil, "neither RGB priority fixture is ready")
	}
	var faucetSeed pwaFaucetFixture
	if faucetPage {
		faucetSeed = prepPWAFaucet(t, ordinary1, ordinary2, network, mine)
	}
	var roleSeed pwaNodeRoleFixture
	if nodeRolePage {
		roleSeed = pwaNodeRoleFunds(t, ordinary1, ordinary2, network, mine)
	}
	// Capture the browser baseline after this case has prepared its real funds.
	summary := ordinary1.GetIndexerRPCClient_SatsNet().GetAssetSummaryWithAddress(address)
	require.NotNil(t, summary, "read the actual current L2 address summary")
	var plainBalance string
	for _, asset := range summary.Data {
		if asset != nil && asset.Name == indexercommon.ASSET_PLAIN_SAT {
			plainBalance = asset.Amount.String()
			break
		}
	}
	require.NotEmpty(t, plainBalance)
	currentBalance := ordinary1.GetAssetBalance_SatsNet("", wallet.ParseAssetString(wallet.PLAIN_ASSET.String()))
	require.NotNil(t, currentBalance)
	require.Equal(t, plainBalance, currentBalance.String(), "SDK balance must match the live L2 summary")
	require.NotEqual(t, strconv.FormatInt(anchorData.Value, 10), plainBalance,
		"current wallet balance is a separate live summary, not the original H1 anchor principal")

	var dappSatsPSBT pwaDappSatsPSBT
	var checkDappSats func()
	if feature == "dapp-sats" {
		dappSatsPSBT, checkDappSats = prepPWADappSatsPSBT(t, network, ordinary1, ordinary2)
	}

	var rgbExpandSeed *pwaRGBExpandSeed
	var checkRGBExpand func(string)
	if rgbExpandPage {
		rgbExpandSeed, checkRGBExpand = prepPWAExpand(t, ordinary2, network, mine)
		ordinary2.Stop()
		snapshotPWAExpand(t, ordinary2, rgbExpandSeed)
	}

	var resumeDeposit map[string]string
	var posController *sdkPWARegtestPOSController
	ordinary1Closed := false
	if posResume {
		// Close ordinary-1's account-0 owner before A1 opens the exact Miner
		// plugin DB. The PWA actor and native transaction owner are B0 only.
		closeWalletManager(ordinary1)
		ordinary1Closed = true
		runtimeDir := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
		minerDir := filepath.Join(runtimeDir, "nodes-anchor", "miner")
		minerManager, minerPubkey, closeMinerManager := preseedSDKPWARegtestMinerWallet(t,
			network, minerDir, seeds["ordinary-1"])
		registerSDKPWARegtestMiner(t, minerManager, network)
		closeMinerManager()
		startSDKPWARegtestMinerNode(t, network, seeds["ordinary-1"], minerPubkey)
		b0Script, err := wallet.GetPkScriptFromAddress(actorB["address"])
		require.NoError(t, err)
		resumeDeposit = verifySDKPWARegtestResumeDeposit(t, network, ordinary2, b0Script)
		posController = newSDKPWARegtestPOSController(t, network, ordinary2, minerPubkey)
	}
	if shared != nil || rgbColdProbe || mainWalletFunds || rgbExpandPage || rgbPeerOffline || faucetPage || nodeRolePage {
		// The original two SDK stores have no writer while the browser acts.
		closeWalletManager(ordinary1)
		closeWalletManager(ordinary2)
	} else {
		if feature != "l2-channel-activation" && !ordinary1Closed {
			ordinary1.Stop()
		}
		ordinary2.Stop()
	}

	// Keep the exact browser inputs with a failed group; the outer runner
	// removes this runtime directory only after the whole journey passes.
	artifactDir, err := os.MkdirTemp(os.Getenv("SAT20_REAL_REGTEST_RUNTIME"), "pwa-case-")
	require.NoError(t, err)
	configPath := writeSDKPWARegtestPrivateJSON(t, artifactDir, "config.json", config)
	fixture := map[string]any{
		"remoteAttach": os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") != "",
		"anchorEvidence": map[string]any{
			"source": "bitcoin-l1", "txid": parts[0], "vout": uint32(vout64),
			"confirmationHeight": bitcoinTxInfo.BlockHeight, "blockHash": strings.ToLower(coreBlockHash),
			"valueSats": fundingValue, "scriptPubKey": hex.EncodeToString(fundingScript),
			"l2Credit": map[string]any{
				"fundingOutpoint": fundingPoint, "anchorTxid": confirmedAnchor.TxID(),
				"anchorHeight": ascend.Height, "anchorValueSats": ascend.Value,
				"channelAddress": channelAddress, "recipientAddress": address,
				"h2Txid": h2.TxID(), "h2Height": 2, "h2RawHex": h2RawHex,
				"h2InputOutpoint": fmt.Sprintf("%s:%d", h2.TxIn[0].PreviousOutPoint.Hash.String(), h2.TxIn[0].PreviousOutPoint.Index),
				"h2OutputSats":    h2.TxOut[0].Value, "h2FeeSats": anchorData.Value - h2.TxOut[0].Value,
				"h2BlockHash": h2BlockHash, "anchorBlockHash": h1BlockHash,
				"assetKey": wallet.PLAIN_ASSET.String(), "currentBalance": plainBalance,
			},
		},
		"walletFixture": map[string]any{
			"browserPort": sdkPWARegtestBrowserPort(t),
			"basicWallet": map[string]string{
				"mnemonic": seeds["ordinary-1"], "password": "regtest-acceptance-only", "address": address,
			},
			"wasmPath": wasmPath, "wasmRuntimePath": wasmRuntimePath,
		},
	}
	if shared != nil {
		// Preserve independent historical H2 provenance, without exporting
		// its credentials through the generic fixture to the BTC journey.
		fixture["walletFixture"].(map[string]any)["basicWallet"] = map[string]string{"address": sharedActors.AnchorA0}
	}
	if faucetPage {
		prepared := fixture["walletFixture"].(map[string]any)
		prepared["basicWallet"] = map[string]string{"address": address}
		prepared["faucetRegtest"], prepared["faucetBuyer"] = faucetSeed, actorB
		prepared["activation_height"], prepared["node_count"] = activationHeight, len(network.Nodes)
		prepared["pos_v2_active"], prepared["realBitcoinControl"] = true, true
		browserMine := func(address string, blocks int) { mineSDKPWARegtestL1WithoutWalletManager(t, address, blocks) }
		prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, browserMine, network)
	}
	if nodeRolePage {
		prepared := fixture["walletFixture"].(map[string]any)
		prepared["basicWallet"] = map[string]string{"address": address}
		prepared["nodeRoleRegtest"] = roleSeed
		prepared["nodeRoleActors"] = map[string]any{"core": actorA, "miner": actorB}
		prepared["activation_height"], prepared["node_count"] = activationHeight, len(network.Nodes)
		prepared["pos_v2_active"], prepared["realBitcoinControl"] = true, true
		browserMine := func(address string, blocks int) { mineSDKPWARegtestL1WithoutWalletManager(t, address, blocks) }
		prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, browserMine, network)
		prepared["nodeRoleProof"] = pwaNodeRoleProof(t, network)
	}
	if rgbExpandPage {
		prepared := fixture["walletFixture"].(map[string]any)
		prepared["basicWallet"] = map[string]string{"address": address}
		prepared["rgbExpandPage"], prepared["expandPassword"] = rgbExpandSeed, actorB["password"]
		prepared["activation_height"], prepared["node_count"] = activationHeight, len(network.Nodes)
		prepared["pos_v2_active"], prepared["realBitcoinControl"] = true, true
		browserMine := func(address string, blocks int) { mineSDKPWARegtestL1WithoutWalletManager(t, address, blocks) }
		prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, browserMine, network)
	}
	if rgbColdProbe {
		prepared := fixture["walletFixture"].(map[string]any)
		prepared["basicWallet"] = map[string]string{"address": address}
		for key, value := range coldProbe {
			prepared[key] = value
		}
		prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine, network)
		prepared["realBitcoinControl"] = true
	}
	if feature == "l1-silentpay" {
		prepared := fixture["walletFixture"].(map[string]any)
		receiver, ok := ordinary2.GetWallet().(*wallet.InternalWallet)
		require.True(t, ok, "Silent Pay receiver must be the existing ordinary-2 wallet")
		address, err := receiver.GetSilentPayAddress(ordinary2.GetCurrentAccountId())
		require.NoError(t, err)
		prepared["silentPay"] = map[string]any{
			"sender": actorA, "secondSender": spSecondSender, "receiver": actorB, "address": address, "amount": 2000,
		}
		prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		prepared["realBitcoinControl"] = true
	}
	if officialInvoicePath != "" {
		prepared := fixture["walletFixture"].(map[string]any)
		prepared["officialInvoicePath"], prepared["recipient"] = officialInvoicePath, actorB
	}
	if sdkWASM {
		prepared := fixture["walletFixture"].(map[string]any)
		prepared["sdkWasmOwner"], prepared["recipient"], prepared["sdkPSBT"] = sdkWASMOwner, sdkWASMBuyer, sdkWASMPSBT
		if sdkUI {
			prepared["uiBusinessOnly"], prepared["uiActors"] = true, uiActors
		}
		prepared["tools"] = map[string]string{"gasAsset": sdkPWARegtestWASMAsset}
		prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine, network)
		prepared["realBitcoinControl"] = true
	}
	if feature == "asset-context" {
		prepared := fixture["walletFixture"].(map[string]any)
		prepared["mnemonic"], prepared["password"], prepared["address"] = actorA["mnemonic"], actorA["password"], actorA["address"]
		prepared["asset"] = map[string]string{"key": "ordx:f:pwapos", "type": "ORDX", "ticker": "pwapos"}
		prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		prepared["realBitcoinControl"] = true
	}
	if existing := os.Getenv("SAT20_REAL_PWA_EXISTING_URL"); existing != "" {
		require.NotEmpty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
		require.Equal(t, sdkPWARegtestBrowserOrigin(t)+"/", existing)
		fixture["walletFixture"].(map[string]any)["existingPwaURL"] = existing
	}
	if feature == "account-usage" {
		prepared := fixture["walletFixture"].(map[string]any)
		if shared != nil {
			prepared["fixedAccountManagement"] = map[string]any{"owner": sharedActors.Owner, "guardian": sharedActors.Peer}
		} else {
			prepared["fixedAccountManagement"] = map[string]any{
				"owner":    map[string]string{"role": "ordinary-1", "mnemonic": actorA["mnemonic"], "password": "123456", "address": actorA["address"]},
				"guardian": map[string]string{"role": "ordinary-2", "mnemonic": actorB["mnemonic"], "password": "123456", "address": actorB["address"]},
			}
		}
	}
	if posResume {
		prepared := fixture["walletFixture"].(map[string]any)
		prepared["mnemonic"], prepared["password"], prepared["address"], prepared["pk_script"] =
			actorB["mnemonic"], actorB["password"], actorB["address"], actorB["pk_script"]
		prepared["recipient"] = actorA
		prepared["asset"] = map[string]string{"key": "ordx:f:pwapos", "type": "ORDX", "ticker": "pwapos"}
		prepared["amounts"] = map[string]string{"opening": "1000000", "splicing_btc": "100000",
			"splicing_asset": "700", "deposit_btc": "10000", "deposit_asset": "600"}
		prepared["realBitcoinControl"], prepared["realChannel"], prepared["resumePrivateChannel"] = true, true, true
		prepared["realSatoshiNetFunds"], prepared["pos_v2_active"], prepared["pos_activation_scheduled"] = true, true, false
		prepared["posProducerRotation"], prepared["node_count"] = true, 3
		prepared["activation_height"], prepared["privateChannelID"] = sdkPWARegtestPOSV2ActivationHeight, privateChannelID
		prepared["resumeDeposit"] = resumeDeposit
		prepared["control_url"] = startSDKPWARegtestPOSController(t, confirmationAddress, mine, posController, network)
	}
	rgbCrossCoreReady := feature == "rgb-cross-layer" && t.Name() == crossBrowserRoot &&
		cross != nil && cross.owned && !cross.Probe && *crossExpandArg == "observe:"+cross.Token
	if strings.HasPrefix(feature, "rgb") && !rgbExpandPage {
		var controller string
		rgbPeerReady := feature == "rgb-acceptance-shared" && t.Name() == "TestPWARegtestRGBSharedBrowser"
		if rgbCrossLayer {
			browserMine := mine
			if rgbShared || rgbMarketShared || rgbPriority {
				// No native wallet may be used by the controller after the UI handoff.
				browserMine = func(address string, blocks int) { mineSDKPWARegtestL1WithoutWalletManager(t, address, blocks) }
			}
			if rgbPeerOffline {
				controller = startRGBOfflineBitcoin(t, confirmationAddress, network, privateChannelID)
			} else if rgbPeerReady || rgbCrossCoreReady {
				require.Nil(t, shared, "private RGB peer readiness requires the original owned two-node Regtest")
				controller = startRGBPeerReadyController(t, confirmationAddress, browserMine, network, privateChannelID, rgbCrossCoreReady)
			} else {
				controller = startSDKPWARegtestBitcoinController(t, confirmationAddress, browserMine, network)
			}
		} else {
			controller = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		}
		fixture["walletFixture"].(map[string]any)["recipient"] = actorB
		if feature == "rgb" {
			fixture["walletFixture"].(map[string]any)["rgbProxy"] = startPwaRGBProxy(t)
		}
		if accountProxy != nil {
			for key, value := range accountProxy {
				fixture["walletFixture"].(map[string]any)[key] = value
			}
			if os.Getenv("SAT20_PWA_MANUAL_SHALLOW_FORK") == "1" {
				require.Equal(t, rgbManualColdBlindMode, os.Getenv(rgbBlindModeEnv))
				fixture["walletFixture"].(map[string]any)["rgbManualShallowFork"] = true
			}
		}
		if rgbManual || rgbOrdinarySend {
			fixture["walletFixture"].(map[string]any)["rgbWallets"] = map[string]any{"sender": rgbSender, "recipient": rgbReceiver}
		} else if rgbOffline {
			fixture["walletFixture"].(map[string]any)["rgbWallets"] = map[string]any{"sender": rgbSender}
		}
		if rgbOrdinarySend {
			esplora, err := url.Parse(os.Getenv("SAT20_REAL_ESPLORA"))
			require.NoError(t, err)
			require.True(t, esplora.Scheme == "http" && net.ParseIP(esplora.Hostname()).IsLoopback() &&
				esplora.Port() != "" && esplora.User == nil && esplora.RawQuery == "" && esplora.Fragment == "" &&
				(esplora.Path == "" || esplora.Path == "/"), "ordinary RGB sends require the original owned Electrs")
			prepared := fixture["walletFixture"].(map[string]any)
			prepared["rgbOrdinarySend"], prepared["rgbOrdinaryEsplora"] = true, esplora.String()
		}
		if rgbOfficialOut {
			fixture["walletFixture"].(map[string]any)["officialInvoiceOutPath"] = filepath.Join(os.Getenv("SAT20_REAL_REGTEST_RUNTIME"), "official-invoice-out.json")
		}
		if rgbDirect {
			fixture["walletFixture"].(map[string]any)["directWallets"] = map[string]any{"sender": directSender, "recipient": directReceiver}
		}
		if rgbChildInvoice {
			fixture["walletFixture"].(map[string]any)["childInvoiceWallets"] = map[string]any{"sender": directSender, "recipient": directReceiver}
		}
		if rgbAccountScope {
			fixture["walletFixture"].(map[string]any)["rgbAccountScope"] = true
		}
		if rgbShared {
			prepared := fixture["walletFixture"].(map[string]any)
			prepared["rgbSharedJourney"] = true
			if rgbPeerReady {
				prepared["rgbPrivateCoreReady"] = true
			}
			if rgbSharedSplice {
				prepared["rgbSharedSpliceRecheck"] = true
			}
			prepared["rgbAccountScope"] = true
			prepared["directWallets"] = map[string]any{"sender": directSender, "recipient": directReceiver}
			prepared["childInvoiceWallets"] = map[string]any{"sender": invoiceSender, "recipient": invoiceReceiver}
		}
		fixture["walletFixture"].(map[string]any)["control_url"] = controller
		fixture["walletFixture"].(map[string]any)["realBitcoinControl"] = true
		if rgbPriority {
			prepared := fixture["walletFixture"].(map[string]any)
			prepared["rgbPriority"] = true
			prepared["rgbPriorityBackup"] = priorityBackup
			prepared["node_count"] = len(network.Nodes)
			if rgbBackupOnly {
				prepared["rgbPriorityBackupOnly"] = true
			} else {
				prepared["realSatoshiNetFunds"] = true
				prepared["mnemonic"], prepared["password"], prepared["address"], prepared["pk_script"] =
					actorB["mnemonic"], actorB["password"], actorB["address"], actorB["pk_script"]
				prepared["recipient"] = actorA
				prepared["asset"] = map[string]string{"key": prioritySeed, "chainKey": prioritySeed, "type": "RGB",
					"ticker": strings.TrimPrefix(prioritySeed, "rgb11:f:")}
				prepared["amounts"] = map[string]string{}
				peers := make([]string, 0, 2)
				for _, node := range []*testHarness{network.Core, network.Bootstrap} {
					endpoint, err := node.IndexerURL("regtest")
					require.NoError(t, err)
					peers = append(peers, endpoint)
				}
				require.NotEqual(t, peers[0], peers[1])
				prepared["rgbPriorityL2Indexers"] = peers
			}
		}
		if rgbCrossLayer && !rgbPriority {
			prepared := fixture["walletFixture"].(map[string]any)
			prepared["rgbCrossLayer"] = true
			if rgbPeerOffline {
				prepared["rgbPrivateCoreReady"] = true
				prepared["rgbOfflineClose"] = startRGBOfflineClose(t, network, privateChannelID)
			} else {
				marketRoot := filepath.Join(filepath.Dir(filepath.Dir(pwa)), "market_satsnet")
				info, statErr := os.Stat(filepath.Join(marketRoot, "package.json"))
				require.NoError(t, statErr, "the sibling Market checkout is required for the real RGB Transcend registration and deployment UI")
				require.False(t, info.IsDir())
				prepared["marketRoot"], prepared["marketURL"], prepared["marketOrigin"], prepared["marketPort"] =
					marketRoot, "http://127.0.0.1:3006/swap/", "http://127.0.0.1:3006", 3006
			}
			activationHeight := wallet.GetChainParam_SatsNet().POSV2Height
			prepared["mnemonic"], prepared["password"], prepared["address"], prepared["pk_script"] =
				actorB["mnemonic"], actorB["password"], actorB["address"], actorB["pk_script"]
			prepared["recipient"] = actorA
			prepared["realChannel"], prepared["realSatoshiNetFunds"], prepared["resumePrivateChannel"] = true, true, true
			prepared["privateChannelID"], prepared["node_count"] = privateChannelID, len(network.Nodes)
			if rgbMarketLimit {
				prepared["rgbMarketLimit"] = marketLimit
			}
			if rgbMarketLaunch {
				// Only A0 enters the browser. B0 is the distinct native clock wallet.
				prepared["mnemonic"], prepared["password"], prepared["address"], prepared["pk_script"] =
					actorA["mnemonic"], actorA["password"], actorA["address"], actorA["pk_script"]
				prepared["recipient"] = actorB
				prepared["rgbMarketLaunchpool"] = marketLaunch
			}
			if rgbMarketAmm {
				prepared["rgbMarketAmm"] = marketAmm
			}
			if rgbMarketShared {
				prepared["rgbMarketShared"] = true
				prepared["rgbMarketBlocked"] = marketBlocked
				if marketLimit.Asset != "" {
					prepared["rgbMarketLimit"] = marketLimit
				}
				if marketAmm.Asset != "" {
					prepared["rgbMarketAmm"] = marketAmm
				}
			}
			prepared["rgbCrossLayerFunding"] = rgbCrossLayerFunding
			prepared["pacePublicRGB"] = os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" && os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") == ""
			prepared["rgbCoreStake"] = rgbCoreStakeEvidence
			prepared["realBitcoinFunds"] = true
			prepared["pos_v2_active"] = currentHeight >= activationHeight && activationHeight > 0
			prepared["activation_height"], prepared["pos_activation_scheduled"] = activationHeight, activationHeight > 0
			prepared["asset"] = map[string]string{"key": "", "type": "RGB", "ticker": ""}
			prepared["amounts"] = map[string]string{
				"opening": "1000000", "splicing_btc": "100000", "splicing_asset": "100",
				"deposit_btc": "10000", "deposit_asset": "100", "withdraw_asset": "100", "splicing_out_asset": "100",
			}
		}
		if feature == "rgb-readback" {
			fixture["walletFixture"].(map[string]any)["rgbReadbackWitness"] = "8fa96dbe7cb39373f99c19dfe00326cbb04b7997a02d731adc5c94989d9ea14f"
		}
		if feature == "rgb-resume" || feature == "rgb-remaining" || feature == "rgb-cancel-diagnostic" {
			fixture["walletFixture"].(map[string]any)["resumeRGBWitnessTxID"] = "41a4379b9c9aad9b8ed2742e666a8321ee7739879fa65e1e5f66935b29bc2a0a"
			fixture["walletFixture"].(map[string]any)["resumeRGBConsignment"] = originalConsignment
			if feature == "rgb-cancel-diagnostic" {
				fixture["walletFixture"].(map[string]any)["rgbCancellationDiagnostic"] = true
			}

		}
	}
	if runeOpen {
		prepared := fixture["walletFixture"].(map[string]any)
		require.True(t, runeActors.Owner["address"] != "" && runeActors.Owner["address"] != sharedActors.AnchorA0 &&
			runeActors.Owner["address"] == sharedActors.Owner["address"] && runeActors.Core == network.Core,
			"Rune mint must use the independent prepared PWA actor and the original Core")
		prepared["runeOpenWallet"] = runeActors.Owner
		prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		prepared["realBitcoinControl"] = true
	}
	if feature == "mint" || feature == "mint-partial" || feature == "mint-resume" || feature == "mint-did-resume" {
		fixture["walletFixture"].(map[string]any)["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		fixture["walletFixture"].(map[string]any)["realBitcoinControl"] = true
		if feature == "mint-resume" {
			fixture["walletFixture"].(map[string]any)["resumeMintOrdxDeploy"] = map[string]string{
				"commitTxId": "e72598ae118cec22067a6827d188b732c0de4b2f24b895c4931adc2219d4d590",
				"revealTxId": "980d3f018d70ab5a55e190e1221792cc8a51c488f581c4a569264585a97ec70a",
				"txId":       "980d3f018d70ab5a55e190e1221792cc8a51c488f581c4a569264585a97ec70a",
			}
		}

		if feature == "mint-did-resume" {
			fixture["walletFixture"].(map[string]any)["resumeMintDID"] = map[string]string{
				"commitTxId": "f0e9ab6601558e6820ef0a97e2e48e08128557a70eb0cfbea92d55af6c25555d",
				"revealTxId": "4a87a984dd90acc4689e519c124f944cc7f4e6a37ae37b83d6ea6171020e7006",
				"txId":       "4a87a984dd90acc4689e519c124f944cc7f4e6a37ae37b83d6ea6171020e7006",
			}
		}

	}
	if feature == "dapp" || feature == "dapp-resume" {
		fixture["walletFixture"].(map[string]any)["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		fixture["walletFixture"].(map[string]any)["realBitcoinControl"] = true
		fixture["walletFixture"].(map[string]any)["dappWallet"] = actorA
		fixture["walletFixture"].(map[string]any)["dappRecipient"] = actorB
		if feature == "dapp-resume" {
			fixture["walletFixture"].(map[string]any)["dappResumeTxID"] = "3c8bec789e7c36c82db7cc4b227dfcbdc089c4fc781893c5ffbf366afdaf1532"
		}
	}
	if feature == "dapp-sats" {
		prepared := fixture["walletFixture"].(map[string]any)
		prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine, network)
		prepared["realBitcoinControl"] = true
		prepared["dappWallet"] = actorA
		prepared["dappRecipient"] = map[string]string{"address": actorB["address"], "pk_script": actorB["pk_script"]}
		prepared["dappSatsPSBT"] = dappSatsPSBT
	}
	if feature == "l1-brc-balance" || feature == "l1-brc-readback" {
		balances := [2]string{"20", "0"}
		if feature == "l1-brc-balance" {
			asset := &indexercommon.AssetName{Protocol: "brc20", Type: "f", Ticker: "pwbx"}
			for i, manager := range []*wallet.Manager{ordinary1, ordinary2} {
				summary := manager.GetIndexerClient().GetAssetSummaryWithAddress(manager.GetWallet().GetAddress())
				require.NotNil(t, summary, "read the fixed BRC20 actor's actual ledger baseline")
				balance := indexercommon.NewDecimal(0, 0)
				for _, entry := range summary.Data {
					if entry != nil && entry.Name == *asset {
						balance = balance.Add(&entry.Amount)
					}
				}
				balances[i] = balance.String()
				if i == 0 {
					require.GreaterOrEqual(t, balance.Cmp(indexercommon.NewDecimal(5, 0)), 0)
				}
			}
		}
		fixture["walletFixture"].(map[string]any)["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		fixture["walletFixture"].(map[string]any)["realBitcoinControl"] = true
		fixture["walletFixture"].(map[string]any)["protocolWallets"] = map[string]any{
			"brc_balance": map[string]any{
				"sender": actorA, "recipient": actorB, "asset": "brc20:f:pwbx",
				"precision": 0, "label": "BRC20", "balance": balances[0], "recipient_balance": balances[1], "amount": "5",
			},
		}
		if feature == "l1-brc-readback" {
			fixture["walletFixture"].(map[string]any)["protocolWallets"].(map[string]any)["brc_balance"].(map[string]any)["resume"] = map[string]any{
				"txids":              []string{"ac448c4212bec73b28187046f32a23529555e6afd5b4547c5459358c0462c70a", "5e7229c1f739180cb8cff304f30d6548f5444c5c5e49301acc492f741e84a0e9", "ca144a45f414776932c92f85ecd2e4072fde7cb2169ff0fe7f010bd1afffbf36"},
				"payment_txid":       "ca144a45f414776932c92f85ecd2e4072fde7cb2169ff0fe7f010bd1afffbf36",
				"coinbase_txid":      "241c49db1097cf85eeb550cfd7378545f1f35dffb75ff1dfb32ab6f69116cc67",
				"sender_before_sats": "107055399", "receiver_before_sats": "19531740", "fee_rate": 1,
			}
		}

	}

	if feature == "l1-brc-transfer" {
		fixture["walletFixture"].(map[string]any)["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		fixture["walletFixture"].(map[string]any)["realBitcoinControl"] = true
		fixture["walletFixture"].(map[string]any)["protocolWallets"] = map[string]any{
			"brc_transfer": map[string]any{"sender": brc20Sender, "recipient": brc20Recipient, "asset": "brc20:f:pwbt", "precision": 0, "label": "BRC20", "balance": "250", "amount": "250", "seed_outpoint": brc20TransferPoint},
		}
	}
	if strings.HasPrefix(feature, "l1-runes") {
		fixture["walletFixture"].(map[string]any)["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		fixture["walletFixture"].(map[string]any)["realBitcoinControl"] = true
		fixture["walletFixture"].(map[string]any)["protocolWallets"] = map[string]any{
			"runes": map[string]any{"sender": actorA, "recipient": actorB, "asset": runeAsset, "precision": 2, "label": "Runes", "balance": runeBalances[0], "recipient_balance": runeBalances[1], "amount": "12.34", "require_syncing": feature == "l1-runes"},
		}
		if strings.HasSuffix(feature, "-return") {
			fixture["walletFixture"].(map[string]any)["protocolWallets"].(map[string]any)["runes"] = map[string]any{
				"sender": actorB, "recipient": actorA, "asset": runeAsset, "precision": 2, "label": "Runes", "balance": runeBalances[1], "recipient_balance": runeBalances[0], "amount": "2.34",
			}
		}
	}
	if feature == "l1-funds" || feature == "l1-funds-resume" || feature == "l2-plain-send" || strings.HasPrefix(feature, "l2-channel-") {
		prepared := fixture["walletFixture"].(map[string]any)
		if !mainWalletFunds {
			prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine)
		}
		prepared["realBitcoinControl"] = true
		prepared["realBitcoinFunds"] = true
		if feature == "l1-funds-resume" {
			prepared["bitcoinFundsResume"] = map[string]string{"txid": "01722aae1107170828a463e2d9f4ab7a0af8fa33a8afa5aa2679e8c4653ee76a"}
		}
		sender, recipient := actorA, actorB
		if shared != nil {
			sender, recipient = sharedActors.Owner, sharedActors.Peer
		}
		prepared["mnemonic"], prepared["password"], prepared["address"], prepared["pk_script"] =
			sender["mnemonic"], sender["password"], sender["address"], sender["pk_script"]
		prepared["recipient"] = recipient
		prepared["asset"] = map[string]string{"key": "ordx:f:pwapos", "type": "ORDX", "ticker": "pwapos"}
		prepared["amounts"] = map[string]string{"opening": "1000000", "splicing_btc": "100000", "splicing_asset": "700", "deposit_btc": "10000", "deposit_asset": "600"}
		if feature == "l2-plain-send" {
			prepared["realSatoshiNetFunds"] = true
			prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine, network)
		}
		if strings.HasPrefix(feature, "l2-channel-") {
			prepared["mnemonic"], prepared["password"], prepared["address"], prepared["pk_script"] = actorB["mnemonic"], actorB["password"], actorB["address"], actorB["pk_script"]
			prepared["recipient"] = actorA
			prepared["realChannel"] = true
			prepared["realSatoshiNetFunds"] = true
			prepared["privateChannelID"] = privateChannelID
			prepared["resumePrivateChannel"] = feature != "l2-channel-open" ||
				openingOrReady && channelPreparation == sdkPWARegtestChannelReadyReused
			prepared["node_count"] = len(network.Nodes)
			if feature == "l2-channel-activation" {
				prepared["activation_height"], prepared["pos_activation_scheduled"] = sdkPWARegtestPOSV2ActivationHeight, true
				activate := func(activationCtx context.Context) (map[string]any, error) {
					return activateSDKPWARegtestPOSV2(t, activationCtx, network, ordinary1, sdkPWARegtestPOSV2ActivationHeight)
				}
				prepared["control_url"] = startSDKPWARegtestBitcoinControllerWithActivation(t, confirmationAddress, mine, activate, network)
			} else if v2AssetSplice || firstPOS {
				prepared["activation_height"], prepared["pos_activation_scheduled"], prepared["pos_v2_active"] =
					activationHeight, false, true
				if feature == "l2-channel-v2-asset-splice-diagnostic" {
					prepared["splicingInDiagnostic"] = true
				}
				prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine, network)
			} else if os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") != "" {
				prepared["activation_height"], prepared["pos_activation_scheduled"], prepared["pos_v2_active"] =
					sdkPWARegtestPOSV2ActivationHeight, false, currentHeight >= sdkPWARegtestPOSV2ActivationHeight
				prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine, network)
			} else {
				prepared["activation_height"], prepared["pos_activation_scheduled"] = 0, false
				prepared["control_url"] = startSDKPWARegtestBitcoinController(t, confirmationAddress, mine, network)
			}
			if feature == "l2-channel-private-btc" && os.Getenv("SAT20_E2E_LOCAL_REAL") != "1" {
				prepared["privateBTCRoundTripResume"] = map[string]any{
					"unlock_txid":  "6c5bff0f44bcba2c64d6fe8b53df8f1d4f4b9d8de0c84287117e96e038359878",
					"lock_txid":    "a414b6e31b059b7e86e5e502799efb711c8157e4a9699212a7d2b1fb49c89b0b",
					"source_txid":  "a75833fe6e1af04ac14cf02407b466b448d26c10de759aed0af1adac3b05e8fa",
					"anchor_txids": []string{"1aac5d128433435c6bae3c13fae1d12af4462f3e08ad4a62178ca06ac33dfd9f", "e5eef045e89306a32c0985927740792ee6a7acb8f9a5a56c4b74bba3567b5aee"},
				}
			}
		}
	}

	if cross != nil {
		crossBefore, err = sampleCrossExpand(t.Context(), cross, network, ordinary1, ordinary2,
			crossExpandStakeFrom(rgbCoreStakeEvidence))
		if err != nil {
			t.Log("CrossLayer handoff starting evidence was not established")
			if cross.Probe {
				t.Fatal("cannot run the intentional browser failure without the protected baseline")
			}
		} else {
			prepared := fixture["walletFixture"].(map[string]any)
			prepared["crossExpand"] = map[string]any{"token": cross.Token, "probe": cross.Probe}
			if rgbCrossCoreReady {
				prepared["rgbCrossCoreReady"], prepared["rgbPrivateCoreReady"] = true, true
			}
		}
	}
	if mainWalletFunds {
		prepared := fixture["walletFixture"].(map[string]any)
		require.NotNil(t, mainWalletFixture)
		require.True(t, prepared["realChannel"] == true && prepared["resumePrivateChannel"] == true &&
			prepared["pos_v2_active"] == true && prepared["realBitcoinControl"] == true)
		for key, value := range mainWalletFixture {
			prepared[key] = value
		}
		prepared["mainWalletFunds"] = true
	}
	fixturePath := writeSDKPWARegtestPrivateJSON(t, artifactDir, "fixture.json", fixture)
	evidenceDir := filepath.Join(os.Getenv("SAT20_REAL_REGTEST_RUNTIME"), "pwa-browser-evidence")
	if shared == nil {
		require.NoError(t, os.MkdirAll(evidenceDir, 0o700))
		require.NoError(t, os.Chmod(evidenceDir, 0o700))
	}
	if rgbColdProbe {
		cases := []string{
			"RGB PWA: first Witness receive settles after a same-backup cold reopen without a prior checkpoint",
			"RGB PWA: two independently relayed Witness invoices survive one sender cold reopen and each broadcast once",
		}
		switch os.Getenv("SAT20_REAL_PWA_RGB_COLD_PROBE") {
		case rgbColdCheckpointMode:
			cases = []string{rgbColdCheckpointCase}
		case rgbColdNoCheckpointMode:
			cases = cases[:1]
		case rgbColdTwoRelayedMode:
			cases = cases[1:]
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "wallet-rgb", cases)
		return
	}
	if sdkWASM {
		var cases []string
		if selected := os.Getenv("SAT20_REAL_PWA_SDK_CASES"); selected != "" {
			require.NoError(t, json.Unmarshal([]byte(selected), &cases),
				"SAT20_REAL_PWA_SDK_CASES must be a JSON string array")
			require.NotEmpty(t, cases, "SAT20_REAL_PWA_SDK_CASES must select at least one case")
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "sdk-wasm",
			cases, "--sdk-wasm")
		return
	}
	if feature == "account-usage" {
		cases := []string{
			"usage: fixed regtest ordinary-1 adds selects renames subaccount and preserves root identity",
			sdkPWARegtestPaidAccountUsageCase,
		}
		if selected := os.Getenv("SAT20_REAL_PWA_USAGE_CASE"); selected != "" {
			available := append(append([]string(nil), cases...), sdkPWARegtestGuardianRecoveryCase)
			available = append(available, "usage: SDK creation page delivers mnemonic without redundant PWA persistence")
			require.Contains(t, available, selected, "incremental usage selection must name an exact existing UI case")
			cases = []string{selected}
			t.Logf("incremental account-management UI case: %s; other usage cases not executed", selected)
		}
		group := "fixed-account-management"
		if len(cases) == 1 && cases[0] == sdkPWARegtestGuardianRecoveryCase {
			group = "guardian-2of3"
		}
		if shared != nil {
			runPWASharedBrowser(t, shared, sharedSeal, network, pwa, configPath, fixturePath, group, cases, "--usage-cases")
			return
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, group, cases, "--usage-cases")
		return
	}

	if rgbPeerOffline {
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir,
			"rgb-offline-force-close", []string{rgbOfflineCloseCase})
		return
	}

	if faucetPage {
		log, err := execSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, pwaFaucetFeature, []string{pwaFaucetCase})
		require.NoError(t, err, "regtest pwa-faucet-regtest PWA runner failed; private JSON log: %s", log)
		checkPWAFaucet(t, network, faucetSeed, log)
		return
	}

	if nodeRolePage {
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, pwaNodeRoleFeature, pwaNodeRoleCases)
		return
	}

	if rgbExpandPage {
		log, err := execSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "rgb-expand-page", []string{pwaRGBExpandCase})
		require.NoError(t, err, "regtest rgb-expand-page PWA runner failed; private JSON log: %s", log)
		checkRGBExpand(log)
		return
	}

	basicCases := []string{
		"Wallet PWA: create through the page and unlock the same identity after reload",
		"Wallet PWA: import a funded test wallet through the page",
		"Wallet PWA: receive address and clipboard match the active wallet",
		"Wallet PWA: public key and peer channel address match the SDK",
		"Wallet PWA: recovery phrase requires authentication and clears on navigation",
		"Wallet PWA: balance visibility and auto-lock preference survive reload",
		"Wallet PWA: language changes persist without changing wallet identity",
		"Wallet PWA: manually locked Bitcoin UTXO survives reload and can be unlocked",
		"Wallet PWA: signature review signs the displayed payload with the active key",
		"Wallet PWA: cancelling a node stake leaves funds and local stake state unchanged",
		"Wallet PWA: operation logs retain real results and can be cleared without deleting the wallet",
		"Wallet PWA: configured inactivity locks signing until password authentication",
		"Wallet PWA: referrer registration without an owned name cannot broadcast",
		"Wallet PWA: referrer cancellation and unknown-name rejection preserve funds",
	}
	if feature == "asset-context" {
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "asset-context",
			[]string{"Wallet PWA: late asset response cannot overwrite the selected account"})
		return
	}
	biometricCases := []string{
		"WebAuthn PWA: real PRF credential creation persists an encrypted wallet binding",
		"WebAuthn PWA: an actual authenticator assertion unlocks the same SDK wallet after reload",
		"WebAuthn PWA: password change clears the old binding and permits enrollment with the new password",
		"WebAuthn PWA: deleting the biometric binding persists and restores password-only unlock",
	}
	if officialInvoicePath != "" {
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "rgb-official-invoice-in",
			[]string{"RGB PWA: official CLI witness invoice validates before broadcast and completes on chain"})
		return
	}
	if strings.HasPrefix(feature, "rgb") {
		cases := []string{
			"RGB PWA: issue a real NIA contract and protect its confirmed carrier",
			"RGB PWA: export and import a standard contract without crediting the recipient",
			"RGB PWA: an out-of-band witness invoice survives authenticated reload",
			"RGB PWA: prepare an unsigned transfer before receiver validation",
			"RGB PWA: receiver validation persists the same package and grants no spendable balance",
			"RGB PWA: restored sender matches the receiver summary before broadcasting the actual transaction",
			"RGB PWA: confirmed receive conserves RGB supply and persists the actual carrier proofs",
			"RGB PWA: cancelling an unbroadcast transfer releases its reservations and preserves carrier protection",
			"RGB PWA: issue a real IFA with separately committed inflation rights",
			"RGB PWA: issue a real indivisible UDA",
			"RGB PWA: transfer the unique UDA to another wallet and persist its carrier proof",
		}
		if feature == "rgb-issue" {
			cases = cases[:1]
		}
		if feature == "rgb-resume" {
			cases = cases[5:10]
		}
		if feature == "rgb-readback" {
			cases = cases[10:]
		}
		if feature == "rgb-remaining" {
			cases = cases[8:10]
		}
		if feature == "rgb-cancel-diagnostic" {
			cases = cases[7:8]
		}
		const ifa = "RGB PWA: IFA issue and inflation through actual forms"
		const direct = "RGB PWA: UDA direct transfer pending status and confirmed receipt"
		if feature == "rgb" {
			cases = []string{"RGB PWA: NIA manual batch review receipt cancellation and pending resume", ifa, direct}
		}
		if rgbOrdinarySend {
			cases = rgbOrdinarySendCases
		}
		if feature == "rgb-ifa-inflation" {
			cases = []string{ifa}
		}
		if rgbOfficialBlind {
			cases = []string{"RGB PWA: clean official CLI no-expiry Blind transfer survives a cold reopen"}
		} else if rgbOfficialReturn {
			cases = []string{"RGB PWA: official CLI returns the NIA it received from the issuing wallet"}
		} else if rgbOfficialAccept {
			cases = []string{"RGB PWA: official CLI accepts the confirmed no-expiry invoice transfer"}
		} else if rgbOfficialOut {
			cases = []string{"RGB PWA: original CLI no-expiry invoice is rejected before a transfer is saved"}
		} else if rgbOffline {
			cases = []string{"RGB PWA: local NIA balance survives an unavailable public Bitcoin summary"}
		}
		if feature == "rgb-cross-layer" {
			cases = []string{
				"RGB PWA: first Deposit registers and deploys Transcend after fee approval, then round trips",
				"RGB PWA: splice the fungible RGB asset into and out of the READY private channel",
			}
		}
		if rgbMarketLimit {
			cases = []string{"RGB PWA: Match two Limit orders through Market and verify confirmed settlement"}
		}
		if feature == "rgb-address" {
			cases = []string{direct}
			if rgbAccountScope {
				cases = []string{"RGB PWA: NIA Direct between roots keeps the created subaccount separate"}
			}
		}
		if rgbChildInvoice {
			cases = []string{"RGB PWA: a real child account receives NIA by witness invoice without crediting the root"}
		}
		if feature == rgbAccountProxyFeature {
			cases = rgbAccountProxyCases
			if recheck, set := os.LookupEnv(rgbBlindModeEnv); set {
				require.Equal(t, "TestPWARegtestRGBAccountProxyBrowser", t.Name())
				require.Len(t, cases, 3)
				switch recheck {
				case "1":
					cases = cases[:2]
					t.Log("pwa-rgb-account-proxy-recheck: account sync and positive Proxy only; NACK not selected")
				case rgbManualColdMode:
					cases = rgbManualColdCases
				case rgbManualFullColdMode:
					cases = []string{rgbManualFullColdCase}
				case rgbManualOfficialMode:
					cases = []string{rgbManualOfficialCase}
				case rgbManualColdBlindMode:
					cases = []string{rgbManualColdBlindCase}
				case "account-only":
					cases = cases[:1]
					t.Log("pwa-rgb-account-sync-recheck: account sync only; positive Proxy and NACK not selected")
				default:
					t.Fatal("unsupported account/Proxy recheck selection")
				}
			} else {
				cases = append(append([]string(nil), cases...), rgbBlindLeaves...)
			}
		}
		var waitLaunch func() error
		if rgbMarketLaunch {
			cases = []string{"RGB PWA: Join the Market Launchpool and verify automatic distribution and AMM"}
			waitLaunch = startRGBLaunchPacer(t, network, ordinary2, marketLaunch)
		}
		if rgbMarketAmm {
			cases = []string{"RGB PWA: Buy and sell the same RGB through Market AMM and verify both confirmed payouts"}
		}
		if rgbPriority {
			cases = []string{"RGB PWA: account backup restores exact RGB holdings and history in a clean browser"}
			if !rgbBackupOnly {
				cases = append([]string{"RGB PWA: ordinary SatoshiNet Send settles the exact RGB with no Bitcoin transfer"}, cases...)
			}
			closeWalletManager(ordinary2)
			closeWalletManager(ordinary1)
		}
		if rgbMarketShared {
			cases = []string{
				"RGB PWA: Match two Limit orders through Market and verify confirmed settlement",
				"RGB PWA: Partial Limit fill and seller cancellation release the confirmed remainder",
				"RGB PWA: Buy and sell the same RGB through Market AMM and verify both confirmed payouts",
				"RGB PWA: Add and remove Market AMM liquidity and verify the confirmed LP payout",
			}
			// Release both original SDK managers before the browser opens the same accounts.
			closeWalletManager(ordinary2)
			closeWalletManager(ordinary1)
		}
		if rgbShared {
			cases = []string{
				"RGB PWA: first Deposit registers and deploys Transcend after fee approval, then round trips",
				"RGB PWA: splice the fungible RGB asset into and out of the READY private channel",
			}
			if !rgbSharedSplice {
				cases = append(cases,
					"RGB PWA: NIA Direct between roots keeps the created subaccount separate",
					"RGB PWA: a real child account receives NIA by witness invoice without crediting the root")
			}
			// Fixtures and identity metadata are already complete. End both
			// native writers before the one browser can reopen B0 via WASM.
			closeWalletManager(ordinary2)
			closeWalletManager(ordinary1)
		}
		if crossBefore == nil {
			runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "wallet-rgb", cases)
		} else {
			log, err := execSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "wallet-rgb", cases)
			if browserChannel := crossBrowserAssertion(log, cross.Token, err); browserChannel != "" {
				after, sampleErr := sampleCrossExpand(t.Context(), cross, network, ordinary1, ordinary2, crossBefore.Stake)
				if sampleErr == nil && browserChannel == after.BrowserChannel && crossExpandCanFollow(t.Context(), network, crossBefore, after) {
					crossAfter = after
					crossAssertion = fmt.Errorf("CrossLayer browser business failed: %w; private JSON log: %s", err, log)
					return
				}
				t.Log("CrossLayer handoff ending evidence was unavailable or changed")
			}
			require.NoError(t, err, "regtest wallet-rgb PWA runner failed; private JSON log: %s", log)
			require.False(t, cross.Probe, "the intentional browser failure was not observed")
		}
		if waitLaunch != nil {
			require.NoError(t, waitLaunch(), "Launchpool must finish true automatic distribution and activation on both nodes")
		}
		return
	}
	if runeOpen {
		const group = "wallet-mint"
		require.Equal(t, group, shared.BrowserLogGroup)
		var ownedLog os.FileInfo
		log, runErr := execPWARegtestBrowserHook(t, pwa, configPath, fixturePath, shared.EvidenceDir, group,
			[]string{pwaRuneOpenCase}, func(file *os.File) {
				admitPWASharedBrowser(t, shared, group, file)
				var err error
				ownedLog, err = file.Stat()
				require.NoError(t, err)
			})
		if runErr != nil {
			t.Errorf("regtest %s PWA runner failed: %v; private JSON log: %s", group, runErr, log)
			return // A failed exit cannot authorize actor readback or a final seal.
		}
		require.True(t, ownedLog != nil && os.SameFile(ownedLog, pwaSharedPath(t, log, 0600, false)),
			"Rune readback must use the same owned browser output as prelaunch admission")
		verifyPWARuneOpen(t, shared.EvidenceDir, log, runeActors)
		// Resume only the original native SDK stores for a readback, after
		// the exact private Rune result independently matches the chain.
		a, b, _, closeWallet := prepareSDKPWARegtestAssetsWithClose(t, true)
		sharedSeal.actor = observePWARuneOpen(t, shared, network, a)
		require.True(t, len(sharedSeal.actor) > 0 && json.Valid(sharedSeal.actor), "native Rune actor readback is required")
		closeWallet(a)
		closeWallet(b)
		sharedSeal.observe(t, shared, network)
		return
	}
	if feature == "mint" || feature == "mint-partial" || feature == "mint-resume" || feature == "mint-did-resume" {
		cases := []string{
			"Mint PWA: ORDX deployment parameters reach review and cancellation preserves funds",
			"Mint PWA: BRC20 ticker length and self-mint parameters reach review without signing",
			"Mint PWA: Runes normalization and deployment terms survive review cancellation",
			"Mint PWA: absent ORDX BRC20 and Runes tickers cannot enter transaction review",
			"Mint PWA: DID validation and available-name review cancel without reserving or spending",
			"Mint PWA: ORDX deploy and mint are signed indexed confirmed and survive reload",
			"Mint PWA: BRC20 deploy and mint are signed indexed confirmed and survive reload",
			"Mint PWA: DID inscription confirms ownership and duplicate registration is rejected",
		}
		if feature == "mint-resume" {
			cases = cases[5:]
		}
		if feature == "mint-did-resume" {
			cases = cases[7:]
		}
		if feature == "mint-partial" {
			cases = []string{"Mint PWA: partial and remainder amounts survive rechecks and reach review"}
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "wallet-mint", cases)
		return
	}

	if feature == "l1-brc-transfer" {
		cases := []string{"Assets PWA: BRC20 sends an existing transfer inscription and persists exact balances"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "wallet-l1-protocols", cases)
		return
	}
	if strings.HasPrefix(feature, "l1-runes") {
		cases := []string{"Assets PWA: Runes decimal partial send preserves the reviewed amount and change"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "wallet-l1-protocols", cases)
		return
	}
	if feature == "l1-funds" || feature == "l1-funds-resume" {
		cases := []string{
			"Funds PWA: Bitcoin Send confirms the requested BTC at the recipient",
			"Funds PWA: Bitcoin Send confirms the requested ORDX at the recipient",
			"Funds PWA: Bitcoin advanced Send creates two reviewed BTC outputs",
			"Funds PWA: Bitcoin advanced ORDX Send creates two reviewed asset outputs",
		}
		if shared != nil {
			runPWASharedBrowser(t, shared, sharedSeal, network, pwa, configPath, fixturePath, "bitcoin-funds", cases)
			return
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "bitcoin-funds", cases)
		return
	}
	if feature == "l1-silentpay" {
		cases := []string{
			"SP PWA: home receive exposes the private receiving method",
			"SP PWA: reviewed BTC send confirms once and receiver refresh discovers exact funds",
			"SP PWA: two wallets pay the same shared address and both outputs are found",
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "silentpay", cases)
		return
	}
	if feature == "l2-plain-send" {
		cases := []string{"Funds PWA: SatoshiNet Send confirms the requested BTC at the recipient"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "satoshinet-funds", cases)
		return
	}
	if feature == "l2-channel-open" {
		cases := []string{"POS PWA: opening confirms the signed Anchor after pending reload"}
		if openingOrReady && channelPreparation == sdkPWARegtestChannelReadyReused {
			cases = []string{"POS PWA: existing READY channel survives page reload without a new funding"}
			t.Log("existing READY channel: UI readback and reload only; first opening is not executed")
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "channel-open", cases)
		return
	}
	if feature == "l2-channel-splice" {
		cases := []string{"POS PWA: BTC splicing-in survives closing and reopening the page"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "channel-splice", cases)
		return
	}
	if feature == "l2-channel-force-close-csv" {
		cases := []string{"Escape PWA: confirmed force close waits for CSV and returns exact wallet funds after reload"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "channel-force-close-csv", cases)
		return
	}
	if feature == "l2-channel-activation" {
		cases := []string{"POS PWA: a drained activation preserves the existing private channel"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "channel-activation", cases)
		return
	}
	if mainWalletFunds {
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "main-wallet-funds", []string{
			"POS PWA: v2 asset splicing-in preserves quantities and signed outpoints",
			"Funds PWA: private ORDX unlock and lock restore the channel balance",
			"Funds PWA: private ORDX splicing-out returns confirmed Bitcoin assets",
			"POS PWA: v2 BTC deposit reaches the wallet through the public channel",
			"Funds PWA: public BTC withdrawal returns confirmed Bitcoin funds",
			"POS PWA: v2 asset deposit reaches the wallet through the public channel",
			"Funds PWA: public ORDX withdrawal returns confirmed Bitcoin assets",
			"Funds PWA: ordinary SatoshiNet ORDX Send confirms the payout and survives reload",
		})
		return
	}
	if feature == "l2-channel-v2-asset-splice" {
		cases := []string{"POS PWA: v2 asset splicing-in preserves quantities and signed outpoints"}
		if closeAfterSplice {
			cases = append(cases, "Escape PWA: cooperative close returns confirmed BTC and ORDX to Bitcoin")
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "channel-v2-asset-splice", cases)
		return
	}
	if feature == "l2-channel-v2-asset-splice-diagnostic" {
		cases := []string{"POS PWA: v2 asset splicing-in preserves quantities and signed outpoints"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "channel-v2-asset-splice-diagnostic", cases)
		return
	}
	if feature == "l2-channel-safety" {
		cases := []string{
			"Escape PWA: cancelling cooperative close preserves the channel and funds",
			"Escape PWA: force-close safety confirmation displays evidence and cancels safely",
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "channel-safety", cases)
		return
	}
	if feature == "l2-channel-private-btc" {
		cases := []string{"Funds PWA: private BTC unlock and lock restore the channel balance"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "channel-private-btc", cases)
		return
	}
	if feature == "l2-channel-splice-out-btc" {
		cases := []string{"Funds PWA: private BTC splicing-out returns confirmed Bitcoin funds"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "channel-splice-out-btc", cases)
		return
	}
	if feature == "pos-resume" {
		cases := []string{
			"POS PWA: scheduled producer rotation preserves wallet state",
			"POS PWA: offline Miner substitution confirms a PWA deposit",
			"POS PWA: a restored Miner and normal Core restart preserve wallet state",
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "pos-resume", cases)
		return
	}

	if feature == "l1-brc-balance" || feature == "l1-brc-readback" {
		cases := []string{"Assets PWA: BRC20 creates a transfer inscription before sending an untransferable balance"}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "wallet-l1-protocols", cases)
		return
	}

	if feature == "mining" {
		cases := []string{
			"Mining PWA: real WASM worker submits independently verified L1 proof of work",
			"Mining PWA: stopping halts the worker and reload preserves its configuration",
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "wallet-mining", cases)
		return
	}

	if feature == "dapp-sats" {
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "dapp-sats", []string{
			"DApp PWA: authorized SatoshiNet PSBT signing preserves exact outputs without broadcasting",
		})
		checkDappSats()
		return
	}
	if feature == "dapp" || feature == "dapp-resume" {
		cases := []string{
			"DApp PWA: isolated client cannot read accounts before approval or after cancellation",
			"DApp PWA: explicit account permissions expose the actual wallet identity",
			"DApp PWA: signing requires its separately approved capability",
			"DApp PWA: cancelling message approval returns no signature",
			"DApp PWA: approved domain message verifies against the displayed wallet key",
			"DApp PWA: disconnect revokes the grant and notifies the client",
			"DApp PWA: authorized Bitcoin PSBT signing preserves exact outputs without broadcasting",
			"DApp PWA: separately authorized broadcast confirms the same signed transaction exactly once",
			"DApp PWA: switching subaccounts and locking invalidate pending signatures",
			"DApp PWA: private UTXO Settings never expose release, signature or broadcast",
		}
		if feature == "dapp-resume" {
			cases = cases[7:]
		}
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "dapp-permissions", cases)
		return
	}
	if !t.Run("wallet-basic", func(t *testing.T) {
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "wallet-basic", basicCases)
	}) {
		return
	}
	t.Run("biometric", func(t *testing.T) {
		runSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, "biometric", biometricCases)
	})
}

// Both preparations use the original fixtures on the same owned chain. A
// precheck failure leaves the other lane independent; an uncertain partially
// executed cross-layer fixture does not.
func prepRGBMarketShared(t *testing.T, network *realSatoshiNet, buyer, seller *wallet.Manager,
	privateChannelID string) (rgbLimitFixture, rgbAmmFixture, map[string]string) {
	t.Helper()
	blocked := make(map[string]string)
	var limit rgbLimitFixture
	var amm rgbAmmFixture
	buyerAddr, sellerAddr := buyer.GetWallet().GetAddress(), seller.GetWallet().GetAddress()
	plain := wallet.PLAIN_ASSET.String()
	var limitBuy, ammBuy int64
	limitStarted, ammStarted := false, false
	if !t.Run("PrepareLimit", func(t *testing.T) {
		requireRGBMarketQuiet(t, network)
		for _, actor := range []*wallet.Manager{buyer, seller} {
			requireE2EAccountWrite(t, actor)
		}
		mine := func(address string, blocks int) { mineRGBMarketShared(t, buyer, address, blocks) }
		limitStarted = true
		limit = prepareRGBLimitFixture(t, network, seller, buyer, privateChannelID, mine)
		amount, err := strconv.ParseInt(limit.Amount, 10, 32)
		require.NoError(t, err)
		price, err := strconv.ParseInt(limit.Price, 10, 32)
		require.NoError(t, err)
		require.Positive(t, amount)
		require.Positive(t, price)
		gross := amount * price
		limitBuy = gross + wallet.CalcSwapFee(gross) + wallet.DEFAULT_FEE_SATSNET
	}) {
		limit, limitBuy = rgbLimitFixture{}, 0
		blocked["limit"] = "native-fixture-failed"
	}
	switch {
	case blocked["limit"] != "" && limitStarted:
		blocked["amm"] = "unresolved-native-limit-preparation"
	case !t.Run("PrepareAMM", func(t *testing.T) {
		requireRGBMarketQuiet(t, network)
		for _, actor := range []*wallet.Manager{buyer, seller} {
			requireE2EAccountWrite(t, actor)
		}
		require.GreaterOrEqual(t, rgbAmmAvailable(t, buyer, buyerAddr, plain), limitBuy,
			"the shared account must still cover the prepared Limit buy")
		mine := func(address string, blocks int) { mineRGBMarketShared(t, buyer, address, blocks) }
		ammStarted = true
		prepareSDKPWARegtestRGBBrowserCoinsWithTargets(t, buyer, seller, 1, 7, mine)
		// The first Transcend spent part of the original reserve. Use its
		// confirmed exact-gap funding path before the second real quote.
		prepareSDKPWARegtestRGBCrossLayerPlainFunding(t, buyer, sellerAddr, network)
		amm = prepareRGBAmmFixture(t, network, seller, buyer, privateChannelID, mine)
		buy, err := strconv.ParseInt(amm.BuySats, 10, 32)
		require.NoError(t, err)
		require.Positive(t, buy)
		ammBuy = buy + wallet.CalcSwapFee(buy) + 3*wallet.DEFAULT_FEE_SATSNET
	}):
		amm, ammBuy = rgbAmmFixture{}, 0
		blocked["amm"] = "native-fixture-failed"
		if limit.Asset != "" && ammStarted {
			limit, limitBuy = rgbLimitFixture{}, 0
			blocked["limit"] = "unresolved-native-amm-preparation"
		}
	}
	if limit.Asset != "" || amm.Asset != "" {
		requireRGBMarketQuiet(t, network)
		balance := rgbAmmAvailable(t, buyer, buyerAddr, plain)
		if limit.Asset != "" && (balance < limitBuy+ammBuy ||
			rgbLimitAvailable(t, seller, sellerAddr, plain) < wallet.SWAP_INVOKE_FEE+wallet.DEFAULT_FEE_SATSNET) {
			limit = rgbLimitFixture{}
			blocked["limit"] = "insufficient-shared-limit-budget"
		}
		if amm.Asset != "" && balance < ammBuy {
			amm = rgbAmmFixture{}
			blocked["amm"] = "insufficient-shared-amm-budget"
		}
	}
	if limit.Asset != "" && amm.Asset != "" {
		require.NotEqual(t, limit.Asset, amm.Asset)
		require.NotEqual(t, limit.Contract, amm.Contract)
		require.Equal(t, limit.Buyer, amm.Address)
		require.Equal(t, limit.STP, amm.STP)
	}
	for _, lane := range []string{"limit", "amm"} {
		if reason := blocked[lane]; reason != "" {
			t.Logf("shared Market native %s not-run: %s", lane, reason)
		}
	}
	return limit, amm, blocked
}

// Let each individual preparation own FailNow, even on mining failures.
// Retain the original wait for both L1 indexers and the live wallet view.
func mineRGBMarketShared(t *testing.T, owner *wallet.Manager, address string, blocks int) {
	t.Helper()
	mineSDKPWARegtestL1WithoutWalletManager(t, address, blocks)
	var height int
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblockcount"), &height))
	require.Eventually(t, func() bool { return owner.GetSyncHeightL1() == height },
		rpcReadyTimeout, time.Second, "shared Market owner's L1 view must match confirmed Core")
}

func requireRGBMarketQuiet(t *testing.T, network *realSatoshiNet) {
	t.Helper()
	var pending []string
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pending))
	require.Empty(t, pending, "shared Market cannot inherit outstanding Bitcoin transactions")
	tip, height, err := network.Bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	snapshot, err := readSDKPWARegtestSatoshiNetSnapshot(network, height)
	require.NoError(t, err)
	require.Equal(t, tip.String(), snapshot.Hash)
	require.Equal(t, height, snapshot.Height)
	require.Len(t, snapshot.Nodes, 2)
	for _, node := range snapshot.Nodes {
		require.Equal(t, snapshot.Height, node.Height)
		require.Equal(t, snapshot.Height, node.APIHeight)
		require.Equal(t, snapshot.Hash, node.Hash)
	}
	counts, err := rgbMarketPendingCounts(network, snapshot)
	require.NoError(t, err)
	require.Equal(t, [2]int{}, counts, "neither node may have pending transactions before Market preparation")
}

func checkRGBOrdinaryFunding(t *testing.T, payer *wallet.Manager, actor map[string]string, txID string) {
	t.Helper()
	client, ok := payer.GetIndexerRPCClient().(*wallet.IndexerRPCClientMgr)
	require.True(t, ok)
	require.Eventually(t, func() bool {
		rows := client.GetUtxoListWithTicker(actor["address"], &indexercommon.ASSET_PLAIN_SAT)
		if len(rows) != 8 {
			return false
		}
		points := make(map[string]bool, len(rows))
		for _, row := range rows {
			if row == nil || row.Value != 1_000_000 || len(row.Assets) != 0 ||
				hex.EncodeToString(row.PkScript) != actor["pk_script"] ||
				!strings.HasPrefix(row.OutPoint, txID+":") || points[row.OutPoint] {
				return false
			}
			status, err := client.GetBitcoinUTXOStatus(row.OutPoint)
			if err != nil || status == nil || status.Error != "" || !status.Exists || !status.Unspent ||
				status.Confirmations < 1 || status.Outpoint != row.OutPoint || status.Value != row.Value ||
				status.PkScript != actor["pk_script"] {
				return false
			}
			points[row.OutPoint] = true
		}
		return true
	}, rpcReadyTimeout, 250*time.Millisecond, "each ordinary RGB root needs eight original confirmed fee outputs")
}

// Fund only the selected cold probes' independent actors. Use the same
// amounts as their existing backup/positive Proxy fixtures, but do not
// prepare any P0 account-sync, NACK, or unrelated cross-layer business.
func prepRGBColdProbe(t *testing.T, network *realSatoshiNet, a, b *wallet.Manager,
	mine func(string, int), checkpointOnly bool) map[string]any {
	t.Helper()
	require.Len(t, network.Nodes, 2)
	requireRGBMarketQuiet(t, network)
	esplora, err := url.Parse(os.Getenv("SAT20_REAL_ESPLORA"))
	require.NoError(t, err)
	require.True(t, esplora.Scheme == "http" && net.ParseIP(esplora.Hostname()).IsLoopback() &&
		esplora.Port() != "" && esplora.User == nil && esplora.RawQuery == "" && esplora.Fragment == "",
		"cold probes require the original read-only Regtest Electrs")
	attachRGB11RegtestWallet(t, a, network)
	requireE2EAccountWrite(t, a)
	require.Zero(t, a.GetCurrentAccountId())

	run := "rgb-cold-probe-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	backup := map[string]map[string]string{
		"owner": sdkPWARegtestSyntheticIdentity(t, run+"-first-receiver"),
		"peer":  sdkPWARegtestSyntheticIdentity(t, run+"-first-sender"),
	}
	type fundingRole struct {
		wallet map[string]string
		count  int
	}
	roles := []fundingRole{{backup["owner"], 8}, {backup["peer"], 8}}
	var proxy map[string]map[string]string
	if !checkpointOnly {
		proxy = map[string]map[string]string{
			"sender":   sdkPWARegtestSyntheticIdentity(t, run+"-proxy-sender"),
			"receiver": sdkPWARegtestSyntheticIdentity(t, run+"-proxy-receiver"),
		}
		roles = append(roles, fundingRole{proxy["sender"], 3}, fundingRole{proxy["receiver"], 3})
	}
	const piece int64 = 1_000_000
	reserve := int64(100_000)
	for _, role := range roles {
		reserve += int64(role.count) * piece
	}
	prepareRegtestPlainCoins(t, a, b, 1, 0, reserve, mine)
	client, ok := a.GetIndexerRPCClient().(*wallet.IndexerRPCClientMgr)
	require.True(t, ok)
	seen := map[string]bool{a.GetWallet().GetAddress(): true, b.GetWallet().GetAddress(): true}
	for _, role := range roles {
		address, script := role.wallet["address"], role.wallet["pk_script"]
		require.True(t, strings.HasPrefix(address, "bcrt1") && !seen[address],
			"the two cold probes cannot share a wallet or a funding scope")
		seen[address] = true
		txid, _, err := a.BatchSendPlainSats(address, piece, role.count, 2, nil)
		require.NoError(t, err)
		confirmSDKPWARegtestL1SDKTransaction(t, a, txid, mine)
		require.Eventually(t, func() bool {
			rows := client.GetUtxoListWithTicker(address, &indexercommon.ASSET_PLAIN_SAT)
			if len(rows) != role.count {
				return false
			}
			points := make(map[string]bool, role.count)
			for _, row := range rows {
				if row == nil || row.Value != piece || len(row.Assets) != 0 || hex.EncodeToString(row.PkScript) != script ||
					!strings.HasPrefix(row.OutPoint, txid+":") || points[row.OutPoint] {
					return false
				}
				status, err := client.GetBitcoinUTXOStatus(row.OutPoint)
				if err != nil || status == nil || status.Error != "" || !status.Exists || !status.Unspent ||
					status.Confirmations <= 0 || status.Outpoint != row.OutPoint || status.Value != piece || status.PkScript != script {
					return false
				}
				points[row.OutPoint] = true
			}
			return true
		}, rpcReadyTimeout, 250*time.Millisecond, "each cold probe actor must have only its own confirmed plain funding")
	}
	requireRGBMarketQuiet(t, network)
	if checkpointOnly {
		return map[string]any{"rgbColdProbe": true, "rgbColdCheckpoint": true, "rgbPriorityBackup": backup}
	}
	return map[string]any{
		"rgbColdProbe": true, "rgbPriorityBackup": backup,
		"rgbProxyWallets": []map[string]map[string]string{proxy},
		"rgbProxy":        startPwaRGBProxy(t),
		"rgbProxyEsplora": esplora.String(),
	}
}

// Create only the inputs of the two new UI cases on the existing chain.
// C/D own different L1 funds from both A/B and the L2 fixture's RGB.
func prepRGBPriority(t *testing.T, network *realSatoshiNet, a, b *wallet.Manager,
	actorA, actorB map[string]string, backupOnly bool) (string, map[string]map[string]string) {
	t.Helper()
	var asset string
	var backup map[string]map[string]string
	if !t.Run("PrepareBackupActors", func(t *testing.T) {
		requireRGBMarketQuiet(t, network)
		runID := strconv.FormatInt(time.Now().UnixNano(), 36)
		c := sdkPWARegtestSyntheticIdentity(t, "priority-c-"+runID)
		d := sdkPWARegtestSyntheticIdentity(t, "priority-d-"+runID)
		seen := map[string]bool{actorA["address"]: true, actorB["address"]: true}
		for _, actor := range []map[string]string{c, d} {
			require.False(t, seen[actor["address"]], "every browser role must own a separate Regtest address")
			seen[actor["address"]] = true
		}
		mine := func(address string, blocks int) { mineRGBMarketShared(t, a, address, blocks) }
		require.NoError(t, a.SwitchAccount(1))
		defer func() { require.NoError(t, a.SwitchAccount(0)) }()
		for _, actor := range []map[string]string{c, d} {
			txid, _, err := a.BatchSendPlainSats(actor["address"], 1_000_000, 8, 2, nil)
			require.NoError(t, err)
			confirmSDKPWARegtestL1SDKTransaction(t, a, txid, mine)
		}
		backup = map[string]map[string]string{"owner": c, "peer": d}
	}) {
		backup = nil
		t.Log("RGB priority account backup not-run: funding of independent C/D actors failed")
	}
	if backupOnly {
		t.Log("RGB priority SatoshiNet Send not selected for the backup recheck")
		return "", backup
	}
	if !t.Run("PrepareSatoshiNetRGB", func(t *testing.T) {
		requireRGBMarketQuiet(t, network)
		require.Zero(t, a.GetCurrentAccountId())
		require.Zero(t, b.GetCurrentAccountId())
		mine := func(address string, blocks int) { mineRGBMarketShared(t, a, address, blocks) }
		prepareSDKPWARegtestRGBCrossLayerPlainFunding(t, a, actorB["address"], network)
		prepareSDKPWARegtestCoreDogcoinStake(t, b, network, mine)
		name := fundRGBMarketViaDeposit(t, network, b, "PWAPRIL2", "PWA priority SatoshiNet fixture", 40, 2, mine)
		key := name.String()
		plain := wallet.PLAIN_ASSET.String()
		require.EqualValues(t, 40, rgbAmmAvailable(t, b, actorB["address"], key))
		require.GreaterOrEqual(t, rgbAmmAvailable(t, b, actorB["address"], plain), 2*wallet.DEFAULT_FEE_SATSNET)
		for _, node := range []*testHarness{network.Core, network.Bootstrap} {
			rgbAmmEmptyIndex(t, node, actorA["address"], key)
		}
		asset = key
	}) {
		asset = ""
		t.Log("RGB priority SatoshiNet Send not-run: independent RGB funding did not complete")
	}
	return asset, backup
}

func runSDKPWARegtestBrowserGroup(t *testing.T, pwa, configPath, fixturePath, evidenceDir, group string, cases []string, selector ...string) {
	t.Helper()
	log, err := execSDKPWARegtestBrowserGroup(t, pwa, configPath, fixturePath, evidenceDir, group, cases, selector...)
	require.NoError(t, err, "regtest %s PWA runner failed; private JSON log: %s", group, log)
}

func execSDKPWARegtestBrowserGroup(t *testing.T, pwa, configPath, fixturePath, evidenceDir, group string, cases []string, selector ...string) (string, error) {
	t.Helper()
	return execPWARegtestBrowserHook(t, pwa, configPath, fixturePath, evidenceDir, group, cases, nil, selector...)
}

func execPWARegtestBrowserHook(t *testing.T, pwa, configPath, fixturePath, evidenceDir, group string, cases []string,
	beforeStart func(*os.File), selector ...string) (string, error) {
	t.Helper()
	owned := os.Getenv("SAT20_PWA_DARWIN_RGB_OWNER") == "1"
	if owned {
		require.Equal(t, "darwin", runtime.GOOS)
		require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
		require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
		if macOfflineGroupStage(t) {
			require.Len(t, cases, 1)
			switch t.Name() {
			case macOfflineOpeningRoot:
				require.Equal(t, "channel-open", group)
				require.Contains(t, []string{"POS PWA: opening confirms the signed Anchor after pending reload",
					"POS PWA: existing READY channel survives page reload without a new funding"}, cases[0])
			case macOfflineForceCloseRoot:
				require.Equal(t, "rgb-offline-force-close", group)
				require.Equal(t, rgbOfflineCloseCase, cases[0])
			default:
				t.Fatal("Mac browser owner cannot select this Go stage")
			}
		} else {
			require.Equal(t, sdkPWAOfflineRGBRoot, t.Name())
			require.Equal(t, "wallet-rgb", group)
			require.Equal(t, []string{"RGB PWA: local NIA balance survives an unavailable public Bitcoin summary"}, cases)
		}
		require.Empty(t, selector)
		_, preload := os.LookupEnv("NODE_OPTIONS")
		require.False(t, preload, "cannot start the owned PWA Node with NODE_OPTIONS set")
	}

	node, err := exec.LookPath("node")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	if deadline, ok := t.Deadline(); ok {
		ctx, cancel = context.WithDeadline(context.Background(), deadline.Add(-15*time.Second))
		defer cancel()
	}
	logFile, err := os.CreateTemp(evidenceDir, "pwa-"+group+"-*.jsonl")
	require.NoError(t, err)
	logPath := logFile.Name()
	require.NoError(t, logFile.Chmod(0o600))
	caseSelector := "--wallet-cases"
	if len(selector) > 0 {
		require.Len(t, selector, 1)
		require.Contains(t, []string{"--wallet-cases", "--usage-cases", "--sdk-wasm"}, selector[0])
		caseSelector = selector[0]
	}
	args := []string{"scripts/verify/account-management-e2e.mjs", "--regtest",
		"--regtest-config", configPath, "--regtest-fixture", fixturePath}
	if caseSelector == "--sdk-wasm" {
		args = append(args, caseSelector)
		if len(cases) > 0 {
			args = append(args, "--wallet-cases")
		}
	} else {
		args = append(args, caseSelector)
	}
	args = append(args, cases...)
	command := exec.CommandContext(ctx, node, args...)
	command.Dir = pwa
	command.Stdout = logFile
	command.Stderr = logFile
	if beforeStart != nil {
		defer logFile.Close()
		beforeStart(logFile)
	}
	browserDone := e2ePhase(t, "pwa_browser")
	err = command.Run()
	browserDone()
	require.NoError(t, logFile.Close())
	if t.Name() == crossBrowserRoot && *crossExpandArg != "" && ctx.Err() != nil {
		return logPath, ctx.Err()
	}
	if err != nil {
		return logPath, err
	}
	if owned {
		require.NoError(t, checkOfflineRGBOwner(logPath), "private JSON log: %s", logPath)
		t.Log("pwa_offline_rgb_owner_confirmed")
	}
	t.Logf("regtest %s PWA runner exit=0; private JSON log: %s", group, logPath)
	return logPath, nil
}

func checkOfflineRGBOwner(logPath string) error {
	file, err := os.Open(logPath)
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	const prefix = `{"event":"darwin-owned-rgb-close",`
	const pass = prefix + `"business":"pass","resources":"confirmed"}`
	count := 0
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		if line != pass {
			return fmt.Errorf("offline RGB browser business or direct resource close was not confirmed")
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("expected one offline RGB browser ownership receipt; found %d", count)
	}
	return nil
}
