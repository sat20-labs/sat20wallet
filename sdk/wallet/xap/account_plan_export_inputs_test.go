//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"math/big"
	"net/http"
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Independent confirmed sets of host inputs pay for one public source
// each. One payer and one foreign item mean a single source charge.
func TestAccountPlanExportInputs(t *testing.T) {
	r := planFunded(t, nil, 1, newPlanPOS(t))
	f := r.f
	r.native.confirm(t, r.replay(t))
	funds, _ := btcTInputs(t, f, r.spend, 202)
	s := acctReady(t, f, r.c, 116)
	target, err := envelope.ChainTag(envelope.SatoshiNet, envelope.Regtest)
	planOK(t, err)
	enabled := map[uint32]bool{r.x.Chain: true, target: true}
	for _, batch := range [][]xap.BitcoinFeeInput{funds[:1], funds[1:101], funds[101:]} {
		t.Run(strconv.Itoa(len(batch)), func(t *testing.T) {
			ctx := t.Context()
			base := wire.NewMsgTx(2)
			fee := max(int64(500), 200*int64(len(batch)))
			value := -fee
			for _, u := range batch {
				prev := boundaryTx(t, u.PreviousTransaction)
				id := wire.OutPoint{Hash: prev.TxHash(), Index: u.OutputIndex}
				base.AddTxIn(wire.NewTxIn(&id, nil, nil))
				value += prev.TxOut[id.Index].Value
			}
			base.AddTxOut(wire.NewTxOut(value, f.script))
			body := txcore.TieredTransfer{Context: r.x, Inputs: []envelope.TxIn{{PreviousOutPoint: base.TxIn[0].PreviousOutPoint, Sequence: ^uint32(0)}},
				Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: target, PublicCondition: f.script,
					PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(25)}}}},
				Fee: acctGas(15 + wantCrossFee), ExtraFee: new(big.Int)}
			routes := []uint64{0}
			// Calculate the signed size independently of the construction gate.
			expanded, err := txcore.PackBTCMixedTransparentTransfer(r.x, body, routes, enabled, acctMaxData)
			planOK(t, err)
			frame, err := envelope.Decode(expanded, acctMaxData)
			planOK(t, err)
			layout, err := txcore.ParseBTCMixedTransfer(frame, acctMaxData)
			planOK(t, err)
			payload, err := accountbtc.PackTExport(base, layout, acctMaxData)
			planOK(t, err)
			script, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(payload).Script()
			planOK(t, err)
			expect := base.Copy()
			expect.AddTxOut(wire.NewTxOut(0, script))
			size := expect.SerializeSizeStripped() + 2 + 66*len(batch)
			p, err := r.c.PreviewBTCExport(ctx, f.addr, expect, batch)
			planOK(t, err)
			if size > indexapi.MaxSignedTransactionBytes || p.SignedBytes != size || p.FeeSat != fee ||
				p.Minimum.Cmp(acctGas(15+wantCrossFee)) != 0 || p.FeeFailure != "" || p.PaymentFailure != "" || p.Signed {
				t.Fatal("invalid source payment or fee estimate")
			}
			hostSize := base.SerializeSizeStripped() + 2 + 66*len(batch)
			if p.AddedBytes != size-hostSize || p.PayloadBytes != len(payload) || p.AddedBytes != 65 || p.PayloadBytes != 54 || len(p.Body.Inputs) != 1 || len(p.Body.Outputs) != 1 {
				t.Fatal("funding changed XAP instruction size or the number of payers")
			}
			tx, err := xap.BuildBTCAccountExport(base, r.x, body, routes, enabled, f.host, batch, fee, acctMaxData)
			if err != nil {
				t.Fatalf("build reviewed BTC export: %v", err)
			}
			if tx.TxHash() != expect.TxHash() {
				t.Fatal("builder changed the reviewed item")
			}
			packet, err := psbt.NewFromUnsignedTx(tx)
			planOK(t, err)
			for j, u := range batch {
				prev := boundaryTx(t, u.PreviousTransaction)
				packet.Inputs[j].NonWitnessUtxo, packet.Inputs[j].WitnessUtxo = prev, prev.TxOut[u.OutputIndex]
			}
			packet, err = f.host.SignBitcoinPSBT(packet)
			planOK(t, err)
			planOK(t, psbt.MaybeFinalizeAll(packet))
			final, err := psbt.Extract(packet)
			planOK(t, err)
			raw := boundaryBytes(t, final)
			review, err := r.c.ReviewBTCExport(ctx, p.HostTxID, raw)
			planOK(t, err)
			if !review.Signed || review.XAPTxID != p.XAPTxID || review.Heads != p.Heads ||
				review.PaymentFailure != "" || review.FeeFailure != "" || len(raw) != size || review.AddedBytes != p.AddedBytes || review.PayloadBytes != p.PayloadBytes {
				t.Fatal("signed export changed")
			}
			boundaryAllowed(t, f, raw, true)
			var paths []string
			client, err := xap.NewIndexClient(r.endpoint, s.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
				paths = append(paths, req.URL.Path)
				return http.DefaultTransport.RoundTrip(req)
			}))
			planOK(t, err)
			before := r.native.submits.Load()
			ack, err := client.BroadcastBTCExport(ctx, p.HostTxID, raw)
			submits := r.native.submits.Load() - before
			if err != nil || ack.Result != "submitted" || ack.HostTxID != p.HostTxID || submits != 1 {
				t.Fatalf("Core accepted %d bytes in preflight, wallet submission: %v, paths=%v, submissions=%d", len(raw), err, paths, submits)
			}
			seen, err := client.BTCTransaction(ctx, p.HostTxID)
			planOK(t, err)
			if seen.Host.State != "pending" || !bytes.Equal(seen.Host.Original, raw) {
				t.Fatal("missing signed source in Core")
			}
			t.Logf("one XAP payer, one recipient, 25 GAS plus %d GAS fee, BTC vin=%d host=%d B, XAP added=%d B including payload=%d B, signed=%d B, submissions=%d", 15+wantCrossFee, len(batch), hostSize, p.AddedBytes, p.PayloadBytes, len(raw), submits)
			acctBlocks(t, f, 1)
			s = acctReady(t, f, client, s.Head.Height+1)
			src, err := client.BTCExport(ctx, p.HostTxID)
			planOK(t, err)
			if !src.Event.Result.Accepted() || src.Event.Result.Fee.Cmp(acctGas(15+wantCrossFee)) != 0 || src.XAPTxID != p.XAPTxID || s.Fees.Cmp(acctGas((15+wantCrossFee)*(s.Head.Height-116))) != 0 {
				t.Fatal("unexpected fee or payment at source")
			}
		})
	}
}
