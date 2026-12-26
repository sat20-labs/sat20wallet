//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	btc "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	l1 "github.com/sat20-labs/indexer/common"
	l1wire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/anchortx"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/txcore"
)

// Reuse the original two-signature regtest funding helper. The temporary
// L1 adapter serves one confirmed Core UTXO and its original transaction.
func planSatFunding(t *testing.T, r *planChainRun) wire.OutPoint {
	t.Helper()
	return planSatFundingAt(t, r, r.f.script, 116)
}

func planSatFundingAt(t *testing.T, r *planChainRun, dest []byte, height int) wire.OutPoint {
	t.Helper()
	ctx, n, f := t.Context(), r.native, r.f
	dir := t.TempDir()
	helper := filepath.Join(dir, "tx-helper")
	build := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", helper, "../xap-indexer/scripts/satoshinet-regtest-tx.go")
	build.Dir = "../../../../satoshinet_dev"
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build existing regtest funding helper: %v %s", err, data)
	}
	run := func(args ...string) []byte {
		t.Helper()
		data, err := exec.CommandContext(ctx, helper, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("regtest sat funding: %v %s", err, data)
		}
		return data
	}
	var info map[string]string
	planOK(t, json.Unmarshal(run("-mode", "identity"), &info))
	script, err := hex.DecodeString(info["locked_script"])
	planOK(t, err)
	if info["genesis"] != chaincfg.RegressionNetParams.GenesisHash.String() || info["bootstrap_pubkey"] != l1.GetBootstrapPubKey() || len(script) == 0 {
		t.Fatal("wrong local funding identity")
	}
	locked := acctFundRecipient(t, f, info["locked_address"], script, height, r.c)
	var parent btcwire.MsgTx
	planOK(t, parent.Deserialize(bytes.NewReader(locked.prev)))
	host := parent.TxHash().String()
	point := fmt.Sprintf("%s:%d", host, locked.vout)
	utxo := f.node.utxo(t, ctx, host, locked.vout, true)
	if utxo == nil || utxo.Confirmations < 1 || utxo.ScriptPubKey.Hex != info["locked_script"] || utxo.Value != 0.01 || parent.TxOut[locked.vout].Value != 1000000 {
		t.Fatal("unconfirmed or mismatched BTC sat funding")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method == http.MethodPost && q.URL.Path == "/regtest/v3/bitcoin/rawtx/batch" {
			var req l1wire.BitcoinTxIDsReq
			if err := json.NewDecoder(q.Body).Decode(&req); err != nil || len(req.TxIDs) != 1 || req.TxIDs[0] != host {
				http.Error(w, "invalid funding transaction request", http.StatusBadRequest)
				return
			}
			if err := json.NewEncoder(w).Encode(l1wire.BitcoinRawTxResp{
				Data: []*l1wire.BitcoinRawTx{{TxID: host, RawTx: hex.EncodeToString(locked.prev)}},
			}); err != nil {
				t.Errorf("return funding transaction: %v", err)
			}
			return
		}
		if q.Method != http.MethodGet || q.URL.Path != "/regtest/v3/utxo/info/"+point {
			http.NotFound(w, q)
			return
		}
		var live btcUTXO
		if err := f.node.rpc(q.Context(), "", "gettxout", []any{host, locked.vout, true}, &live); err != nil ||
			live.Confirmations < 1 || live.Value != utxo.Value || live.ScriptPubKey.Hex != utxo.ScriptPubKey.Hex {
			http.Error(w, "funding unavailable", 503)
			return
		}
		if err := json.NewEncoder(w).Encode(l1wire.TxOutputRespV3{
			BaseResp: l1wire.BaseResp{Msg: "ok"},
			Data:     &l1.AssetsInUtxo{OutPoint: point, Value: parent.TxOut[locked.vout].Value, PkScript: script},
		}); err != nil {
			t.Errorf("return locked outpoint: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	if !anchortx.StartAnchorManager(&anchortx.AnchorConfig{IndexerScheme: "http", IndexerHost: strings.TrimPrefix(server.URL, "http://"), IndexerProxy: "regtest", ChainParams: n.node.ChainParams()}) {
		t.Fatal("start local anchor manager")
	}
	t.Cleanup(anchortx.Stop)
	t.Cleanup(func() { r.stop() })
	makeTx := func(name string, args ...string) *wire.MsgTx {
		t.Helper()
		path := filepath.Join(dir, name)
		run(append(args, "-output", path)...)
		raw, err := os.ReadFile(path)
		planOK(t, err)
		var tx wire.MsgTx
		rd := bytes.NewReader(raw)
		planOK(t, tx.Deserialize(rd))
		if rd.Len() != 0 {
			t.Fatal("trailing funding bytes")
		}
		return &tx
	}
	anchor := makeTx("anchor.bin", "-mode", "anchor", "-outpoint", point, "-value", "1000000")
	_, err = anchortx.CheckAnchorTxValid(anchor, true, false)
	planOK(t, err)
	n.confirm(t, r.replay(t), anchor)
	pay := makeTx("pay.bin", "-mode", "spend", "-input", filepath.Join(dir, "anchor.bin"), "-destination-script", hex.EncodeToString(dest))
	if len(pay.TxIn) != 1 || pay.TxIn[0].PreviousOutPoint.Hash != anchor.TxHash() || len(pay.TxOut) != 2 || pay.TxOut[1].Value != 999000 ||
		!bytes.Equal(pay.TxOut[1].PkScript, dest) || !txscript.PlanSat(pay.TxOut[1]) {
		t.Fatal("unexpected warm-up payment")
	}
	p := r.replay(t)
	n.accept(t, p, n.candidateFee(t, p, 1000, pay))
	r.replay(t)
	return wire.OutPoint{Hash: pay.TxHash(), Index: 1}
}

func TestAccountPlanMixedFee(t *testing.T) {
	// The legacy anchor manager uses the in-process chain selection.
	old := l1.CHAIN
	l1.CHAIN = l1.ChainRegtest
	t.Cleanup(func() { l1.CHAIN = old })
	r := planFunded(t, nil, 1, newPlanPOS(t))
	ctx, n, c, f := t.Context(), r.native, r.c, r.f
	funding := planSatFunding(t, r)
	preview := payPlanItem(t, r, 116, false, "", []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(25), Precision: acctGasPrec}})
	arrival := claimPlanItem(t, r, preview, "")
	n.confirm(t, r.replay(t))
	r.replay(t)
	asset := wire.OutPoint{Hash: arrival.TxHash()}
	sats, err := c.NativeSatOutputs(ctx, f.addr, nil, 2)
	planOK(t, err)
	tokens, err := c.NativeTOutputs(ctx, f.addr, nil, 2)
	planOK(t, err)
	if tokens.Heads != sats.Heads || len(tokens.Coins) != 1 || tokens.Coins[0].OutPoint != asset || !tokens.Coins[0].Spendable ||
		len(sats.Coins) != 1 || sats.Coins[0].OutPoint != funding || !sats.Coins[0].Spendable || sats.Coins[0].Previous.Output.Value != 999000 {
		t.Fatal("sat and T scans did not recover both inputs independently")
	}
	previous := map[wire.OutPoint]txscript.NativeXAPPrevout{asset: tokens.Coins[0].Previous, funding: sats.Coins[0].Previous}
	payout := previous[asset].Output.Assets.Clone()
	fixed := previous[asset].Assets[payout[0].Name]
	payout[0].Amount.Value = acctGas(10)
	target, _ := offlineBTCAccount(t)
	lock := acctScript(t, target, &btc.RegressionNetParams)
	prepare := func(fee int64) (*wire.NativeXAPFrame, error) {
		return xap.PrepareNativeTransfer(tokens.Context, n.tip().Height+1,
			[]*wire.TxIn{wire.NewTxIn(&asset, nil, nil), wire.NewTxIn(&funding, nil, nil)},
			[]*wire.TxOut{wire.NewTxOut(0, payout, lock), wire.NewTxOut(999000-fee, nil, f.script)},
			previous, &fixed, acctGas(15), new(big.Int), 0, acctMaxData)
	}
	if _, err := prepare(14); err == nil {
		t.Fatal("two inputs and two outputs accepted 29 instead of 30")
	}
	base, err := prepare(15)
	planOK(t, err)
	full, err := f.host.SignNativeXAPTransparent(base, tokens.Context, previous, txscript.SigHashDefault, acctMaxData)
	planOK(t, err)
	before := n.submits.Load()
	ack, err := c.BroadcastNativeT(ctx, full)
	planOK(t, err)
	id := full.TxID().String()
	desc := n.pool.TxDescs()
	if ack.Result != "submitted" || ack.HostTxID != id || n.submits.Load() != before+1 || len(desc) != 1 || desc[0].Fee != 15 ||
		len(desc[0].FeeAssets) != 1 || desc[0].FeeAssets[0].Amount.Value.Cmp(acctGas(15)) != 0 {
		t.Fatal("mempool did not retain both exact fee components")
	}
	pending, err := c.TrackNativeT(ctx, id)
	planOK(t, err)
	if pending.State != "pending" || pending.ProposedSats != 15 || pending.ProposedFee.Cmp(acctGas(15)) != 0 {
		t.Fatal("pending fee mismatch")
	}
	p := r.replay(t)
	block := n.templateFee(t, n.pool, 15)(desc[0].Tx.MsgTx())
	bad := block.Copy()
	bad.Transactions[0].TxOut[0].Value--
	bad.Header.MerkleRoot = sn.CalcMerkleRoot(btcutil.NewBlock(bad).Transactions(), false)
	n.refuseApproval(t, bad, func(err error) bool {
		var rule sn.RuleError
		return errors.As(err, &rule) && rule.ErrorCode == sn.ErrBadCoinbaseValue
	})
	n.accept(t, p, block)
	n.pool.RemoveTransaction(desc[0].Tx, false)
	check := func() {
		t.Helper()
		r.replay(t)
		c := r.c
		st, err := c.NativeTTransaction(ctx, id)
		planOK(t, err)
		if !bytes.Equal(st.Original, full.FullBytes()) || st.SatFee != 15 || st.GasFee.Cmp(acctGas(15)) != 0 ||
			len(st.Inputs) != 2 || len(st.Outputs) != 2 || !st.Spendable(1) || st.Inputs[funding].Output.Value != 999000 {
			t.Fatal("payment lost a fee, signature, or input on replay")
		}
		coins, err := c.NativeSatOutputs(ctx, f.addr, nil, 2)
		planOK(t, err)
		if coins.Heads != st.Heads || len(coins.Coins) != 1 || coins.Coins[0].OutPoint != (wire.OutPoint{Hash: full.TxID(), Index: 1}) ||
			coins.Coins[0].Previous.Output.Value != 998985 {
			t.Fatal("incorrect sat change")
		}
		a, err := c.NativeTHistory(ctx, f.addr, nil, 4)
		planOK(t, err)
		if len(a.Holdings) != 0 || len(a.Rows) != 2 || a.Rows[1].SatFee != 15 || a.Rows[1].GasFee.Cmp(acctGas(15)) != 0 {
			t.Fatal("plain change became an asset")
		}
		got, err := c.NativeTOutputs(ctx, target, nil, 2)
		planOK(t, err)
		if len(got.Coins) != 1 || got.Coins[0].Previous.Output.Assets[0].Amount.Value.Cmp(acctGas(10)) != 0 {
			t.Fatal("recipient did not get 10 GAS")
		}
		miner, err := c.NativeMinerFees(ctx, n.pos.reward.EncodeAddress(), nil, 4)
		planOK(t, err)
		if len(miner.Rows) != 1 || miner.Rows[0].Sats != 15 || miner.Earned.Cmp(acctGas(15)) != 0 {
			t.Fatal("miner payout differs from both actual deltas")
		}
		utxo, err := n.node.FetchUtxoEntry(coins.Coins[0].OutPoint)
		planOK(t, err)
		if utxo == nil || utxo.IsSpent() || utxo.IsNativeXAPTransparent() || utxo.Amount() != 998985 || len(utxo.TxAssets()) != 0 {
			t.Fatal("wrong local sat UTXO")
		}
	}
	check()
	r.dir = t.TempDir()
	r.reopenNative(t)
	check()
}
