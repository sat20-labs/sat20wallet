//go:build pwa

package e2e

import (
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	rgb11 "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const rgbDepositProbeEnv = "SAT20_SDK_RGB_DEPOSIT_PROBE"

type nativeRGBDepositProbe struct {
	*nativeIfaceChain
	scope wallet.RGBLockScope
}

// Uses native Go clients only. Core, both SatoshiNet peers and the L1 indexer
// are owned by the existing native E2E harness; no PWA/market is launched.
func TestSDKRGBPublicDepositChange(t *testing.T) {
	if os.Getenv(rgbDepositProbeEnv) == "" {
		t.Skip("opt-in native public RGB Deposit change diagnostic")
	}
	require.Equal(t, "1", os.Getenv(rgbDepositProbeEnv))
	for _, key := range []string{"SAT20_REAL_SATOSHINET_ATTACH", "SAT20_REAL_SDK_WALLET_DIR",
		"SAT20_REAL_L1_INDEXER", "SAT20_PWA_DARWIN_OFFLINE_GROUP", "SAT20_PWA_POS_V2_FROM_FIRST"} {
		require.Empty(t, os.Getenv(key), "the diagnostic owns its Regtest: %s", key)
	}
	t.Setenv("SAT20_E2E_LOCAL_REAL", "1")
	configureSDKPWARegtestPOSV2(t)
	f := newNativeIfaceChain(t)
	var btc struct{ Version int }
	require.NoError(t, f.core.call("getnetworkinfo", nil, &btc))
	require.Equal(t, 310300, btc.Version)

	source := f.device(t, f.seeds["ordinary-1"]).mgr
	sender := f.device(t, "").mgr
	_, err := sender.ImportWallet(f.seeds["ordinary-2"], rgb11RegtestWalletPassword)
	require.NoError(t, err)
	requireE2EInactive(t, sender, rgb11RegtestWalletPassword)
	require.Zero(t, sender.GetCurrentAccountId())

	addr := sender.GetWallet().GetAddress()
	f.fund(t, source.GetWallet().GetAddress(), 25_000_000)
	f.fundOutputs(t, addr, 1_000_000, 7)
	core := wallet.NewInternalWalletWithMnemonic(f.seeds["core"], "", wallet.GetChainParam())
	require.NotNil(t, core)
	f.fundOutputs(t, core.GetAddress(), 1_000_000, 8)
	nativeIfaceBootstrap(t, f, source)
	attachNativeIfaceWallet(t, source, f.network)
	_, err = activateNativeIfacePOS(t, t.Context(), f.network, source, sdkPWARegtestPOSV2ActivationHeight, func() ([]string, error) {
		var pool []string
		err := f.core.call("getrawmempool", nil, &pool)
		return pool, err
	})
	require.NoError(t, err)
	attachNativeIfaceWallet(t, sender, f.network)
	nativeIfaceOpenChannel(t, f, sender)
	prepareSDKPWARegtestRGBCrossLayerPlainFunding(t, source, addr, f.network)

	ensureRGB11RegtestAccountManagement(t, sender)
	auth, err := sender.ConfirmAccountStorage(wallet.AccountStorageTemporary, 100)
	require.NoError(t, err)
	ensureRGB11RegtestRecoveryPackage(t, sender, auth)
	requireE2EFirstBackup(t, sender)
	requireE2EAccountWrite(t, sender)

	// Real Transcend shipping gates require the original Core to have staked.
	// Run exactly the ordinary PWA preparation against this native-owned Core.
	mine := func(_ string, blocks int) { f.mine(t, blocks) }
	prepareCoreDogcoinStake(t, sender, f.network, mine, f.core.call)
	require.Eventually(t, sender.CheckSuperNodeStatus, rpcReadyTimeout, 200*time.Millisecond,
		"the same sender must reconnect to the Core that confirmed its stake")
	requireE2EAccountWrite(t, sender)

	state, err := sender.GetRGBView()
	require.NoError(t, err)
	require.Empty(t, state.ErrorCode)
	require.Empty(t, state.Transfers)
	require.Empty(t, state.Receives)

	feeRate := sender.GetFeeRate()
	require.Positive(t, feeRate)
	probe := &nativeRGBDepositProbe{nativeIfaceChain: f, scope: wallet.RGBLockScope{
		Network: "regtest", WalletID: sender.GetCurrentWalletId(), AccountIndex: sender.GetCurrentAccountId(),
	}}
	runRGBPublicDeposit(t, f.network, sender, "XPUBDEP", "Regtest RGB public Deposit change", 100, feeRate, mine, probe)
}

func (p *nativeRGBDepositProbe) checkIssue(t *testing.T, sender *wallet.Manager, issued *rgb11.RGB11IssueResult) {
	t.Helper()
	view, err := sender.GetRGBView()
	require.NoError(t, err)
	require.Equal(t, p.scope, view.LockScope)
	require.Empty(t, view.ErrorCode)
	sample := sampleRGBDepositChange(t, view, issued.AssetName.String(), "", issued.OutPoints[0])
	require.Equal(t, uint64(1000), sample.Available)
	require.Equal(t, "1000", sample.CarrierAmount)
	require.True(t, sample.Carrier)
	require.Equal(t, "current", sample.Scope)
	require.Equal(t, "rgb", sample.Reason)

	pub, err := sender.ExportPublicRGB11Contract(issued.ContractID)
	require.NoError(t, err)
	reg, err := sender.VerifyRGB11PublicContract(issued.ContractID, pub.ContractConsignmentBase64)
	if err != nil {
		require.ErrorIs(t, err, wallet.ErrRGB11PublicRegistrationRequired)
	} else {
		require.NotNil(t, reg)
		require.Empty(t, reg.AssetName, "the issued contract must have no registered SatoshiNet name before deployment")
	}
}

func (p *nativeRGBDepositProbe) checkReg(t *testing.T, sender *wallet.Manager, issued *rgb11.RGB11IssueResult) {
	t.Helper()
	pub, err := sender.ExportPublicRGB11Contract(issued.ContractID)
	require.NoError(t, err)
	reg, err := sender.VerifyRGB11PublicContract(issued.ContractID, pub.ContractConsignmentBase64)
	require.NoError(t, err)
	require.NotNil(t, reg)
	require.Equal(t, pub.ContractID, reg.ContractID)
	require.Equal(t, issued.AssetName.String(), reg.AssetName)
}

type rgbDepositSample struct {
	Available, Pending                      uint64
	HasAsset, CanWrite, Syncing, SameScope  bool
	Carrier, VerifyPending, Damaged, Linked bool
	Code, Scope, Reason, Status             string
	CarrierAmount                           string
}

func sampleRGBDepositChange(t *testing.T, view *wallet.RGBView, key, funding, point string) rgbDepositSample {
	t.Helper()
	s := rgbDepositSample{CanWrite: view.CanWrite, Syncing: view.Syncing, Code: depositLabel(view.ErrorCode, "", "RGB11_INCONSISTENT")}
	for _, row := range view.Assets {
		if row.Asset != key {
			continue
		}
		require.False(t, s.HasAsset, "one balance for the issued asset in the selected scope")
		require.Zero(t, row.Precision)
		av, err := strconv.ParseUint(row.Available, 10, 64)
		require.NoError(t, err)
		pn, err := strconv.ParseUint(row.Pending, 10, 64)
		require.NoError(t, err)
		s.Available, s.Pending, s.HasAsset = av, pn, true
	}
	var transfer string
	for _, row := range view.Transfers {
		if funding != "" && row.TxID == funding {
			transfer = row.ID
			s.Status = depositLabel(row.Status, "prepared", "relayed", "pending_chain", "completed", "awaiting_receipts",
				"awaiting_ack", "awaiting_persistence", "cancelled", "rejected", "failed", "conflicted")
			break
		}
	}
	for _, row := range view.Locks {
		if row.Chain != "btc" || row.Outpoint != point {
			continue
		}
		s.Carrier, s.VerifyPending, s.Damaged = true, row.VerificationPending, row.Damaged
		s.Scope = depositLabel(row.Scope, "current", "unknown")
		s.Reason = depositLabel(row.Reason, "rgb", "pending-rgb", "contract deposit", "broadcasted")
		for _, id := range row.TransferIDs {
			s.Linked = s.Linked || (transfer != "" && id == transfer)
		}
		for _, asset := range row.Assets {
			if asset.Asset == key {
				require.Zero(t, asset.Precision)
				n, err := strconv.ParseUint(asset.Amount, 10, 64)
				require.NoError(t, err)
				s.CarrierAmount = strconv.FormatUint(n, 10)
			}
		}
	}
	return s
}

func depositLabel(actual string, labels ...string) string {
	for _, known := range labels {
		if actual == known {
			return known
		}
	}
	return "other"
}

func (p *nativeRGBDepositProbe) observeChange(t *testing.T, sender *wallet.Manager, name *indexer.AssetName,
	quantity string, btc *btcwire.MsgTx, script []byte) {
	t.Helper()
	addr := sender.GetWallet().GetAddress()
	require.Eventually(t, func() bool {
		// This is the same wallet query as the browser's getAssetAmount_SatsNet.
		available, locked, err := sender.GetAssetAmountForJS_SatsNet(addr, name.String())
		if err != nil || (available != nil && available.Precision != 0) || (locked != nil && locked.Precision != 0) {
			return false
		}
		total := available.AddAlignPrecision(locked)
		return total != nil && total.Precision == 0 && total.String() == quantity
	}, rpcReadyTimeout, 200*time.Millisecond, "the native SDK must actually read the exact available and locked L2 credit")
	view, err := sender.GetRGBView() // First exact sender-scope L1 read; never gated on the result.
	require.NoError(t, err)
	firstTime := time.Now()
	// This exact one-Witness transaction assigns vout 1 to the Anchor and
	// the next vout to RGB change, before any plain change or intent memo.
	const vout = 2
	funding := btc.TxID()
	point := fmt.Sprintf("%s:%d", funding, vout)
	first := sampleRGBDepositChange(t, view, name.String(), funding, point)
	first.SameScope = view.LockScope == p.scope
	t.Logf("sdk-rgb-public-deposit-change sample=0 l2=%s vout=%d %+v", quantity, vout, first)

	require.Greater(t, len(btc.TxOut), vout)
	require.Equal(t, script, btc.TxOut[vout].PkScript, "the actual decoded funding transaction must pay change to the same sender")
	var live *struct {
		Confirmations int
		ScriptPubKey  struct{ Hex string }
	}
	require.NoError(t, p.core.call("gettxout", []any{funding, vout, true}, &live))
	require.NotNil(t, live, "the exact BTC change output must still be unspent")
	require.Positive(t, live.Confirmations)
	require.Equal(t, fmt.Sprintf("%x", script), live.ScriptPubKey.Hex)

	const expected = uint64(900)
	if first.Available != expected {
		// Only observe a failure, never repair it: no additional chain blocks,
		// Refresh, reads that update state, or retry of the original verdict.
		for i := 1; i <= 2; i++ {
			time.Sleep(11 * time.Second)
			snapshot, err := sender.GetRGBView()
			if err != nil {
				t.Logf("sdk-rgb-public-deposit-change sample=%d read=error", i)
				break
			}
			next := sampleRGBDepositChange(t, snapshot, name.String(), funding, point)
			next.SameScope = snapshot.LockScope == p.scope
			t.Logf("sdk-rgb-public-deposit-change sample=%d elapsed_ms=%d l2=%s vout=%d %+v",
				i, time.Since(firstTime).Milliseconds(), quantity, vout, next)
		}
	}
	assert.True(t, first.SameScope, "first BTC view must be the original sender scope")
	if assert.Equal(t, expected, first.Available, "first BTC RGB available immediately after the exact L2 credit") {
		assert.True(t, first.Carrier && first.Scope == "current", "first view must track the exact live BTC change")
		assert.Equal(t, "900", first.CarrierAmount, "the exact change carrier must hold the remaining RGB")
	}
}
