//go:build xap_account_regtest

package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"math"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Exercise real funded inputs and SDK signatures. Core's policy acceptance
// and XAP authorization are independent observations on the same bytes.
func TestAccountBTCRegtestBoundaries(t *testing.T) {
	f, xctx, client, peer, spend := setupAccountGas(t, nil)
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	req := acctReq(spend, accountbtc.Instruction{})
	original := boundaryTx(t, spend.prev)
	for _, p := range []uint8{0, 8, 18, 19} {
		cap := new(big.Int).Mul(big.NewInt(math.MaxInt64), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(p)), nil))
		for _, supply := range []*big.Int{new(big.Int), cap, new(big.Int).Add(cap, big.NewInt(1))} {
			terms := &asset.PublicDeployTerms{Ticker: "scale", Precision: p, Supply: supply, MintAmount: big.NewInt(1)}
			req.Instruction = accountbtc.Instruction{Operation: envelope.Deploy, Terms: terms, GasFee: big.NewInt(1000000)}
			signed, err := xap.SignBTCAccount(ctx, f.host, net, xctx, req)
			if p > 18 || supply.Cmp(cap) > 0 {
				if err == nil || signed != nil {
					t.Fatalf("SDK signed forbidden precision %d or supply %s", p, supply)
				}
				continue
			}
			if err != nil {
				t.Fatalf("precision %d supply %s: %v", p, supply, err)
			}
			tx := boundaryTx(t, signed.Bytes())
			got, err := accountbtc.Resolve(tx, []*wire.TxOut{original.TxOut[spend.vout]}, xctx, 116, acctMaxData)
			if err != nil || got.Terms == nil || got.Terms.Precision != p || got.Terms.Supply.Cmp(supply) != 0 || got.TxID != signed.HostTxID() {
				t.Fatalf("signed deployment failed round trip at precision %d: %v", p, err)
			}
			boundaryAllowed(t, f, signed.Bytes(), true)
		}
	}
	// An independent account pays the protocol fee on the last vin. Fund
	// it with a second real confirmed transaction, then have both HD
	// accounts authorize the exact same Bitcoin transaction via the SDK.
	sponsor, err := xap.NewHostWallet(f.root, 1)
	if err != nil {
		t.Fatal(err)
	}
	script := acctScript(t, sponsor.Address(), net)
	if bytes.Equal(script, f.script) {
		t.Fatal("distinct sponsor script required")
	}
	fund, err := client.SignBTCAccount(ctx, f.host, net, xctx,
		acctReq(spend, oneTransfer("gas", 1500, acctGasPrec), []string{sponsor.Address()}))
	if err != nil {
		t.Fatal(err)
	}
	checkAcctFee(t, sendAcct(t, f, client, fund, 116), acctGas(15), true)
	spend = acctChange(t, f, fund)
	second := acctFundRecipient(t, f, sponsor.Address(), script, 117, client, peer)
	before := acctReady(t, f, client, 117)
	senderGas := acctBalance(t, client, before, f.script, "gas").Spendable
	if acctBalance(t, client, before, script, "gas").Spendable.Cmp(acctGas(15)) != 0 {
		t.Fatal("sponsor must have exactly the fee before receiving payment")
	}
	for i, duplicate := range []bool{true, false} {
		height := int64(118 + i)
		final, prev := signWithSponsor(t, xctx, oneTransfer("gas", 1000, acctGasPrec), script,
			spend, second, f.host, sponsor, duplicate)
		raw := boundaryBytes(t, final)
		boundaryAllowed(t, f, raw, true)
		fact, err := accountbtc.Resolve(final, prev, xctx, uint64(height), acctMaxData)
		if duplicate {
			if _, found, e := accountbtc.Recognize(final, acctMaxData); !found || e == nil || err == nil {
				t.Fatal("multiple instructions reached fee authorization")
			}
		} else {
			if err != nil || len(fact.Payments) != 1 || fact.FeePayer != hex.EncodeToString(script) ||
				fact.Payments[0].From != hex.EncodeToString(f.script) || fact.Payments[0].To != fact.FeePayer || fact.Payments[0].Output != 0 {
				t.Fatalf("wrong vin/vout mapping or unverified sponsor: %v", err)
			}
			modified := final.Copy()
			modified.TxOut[1].Value--
			if _, err := accountbtc.Resolve(modified, prev, xctx, uint64(height), acctMaxData); err == nil {
				t.Fatal("modified host transaction authorized")
			}
			boundaryAllowed(t, f, boundaryBytes(t, modified), false)
		}
		// Use Core's block builder to include the exact two-party PSBT,
		// including the case a normal wallet would refuse to construct.
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(raw)}}, nil)
		for _, c := range []*xap.IndexClient{client, peer} {
			s := acctReady(t, f, c, height)
			e := acctTx(t, c, s, final.TxHash().String())
			amount, sponsorGas, fee := int64(0), int64(15), int64(0)
			if duplicate {
				if e.Result.Accepted() || e.Result.FeeFailure != "invalid_carrier" || e.Result.Fee.Sign() != 0 || len(e.Result.Changes) != 0 {
					t.Fatalf("unexpected multiple instruction result: %+v", e.Result)
				}
			} else {
				checkAcctFee(t, e, acctGas(15), true)
				if e.FeePayer != fact.FeePayer {
					t.Fatal("ledger did not use last vin as fee payer")
				}
				amount, sponsorGas, fee = 10, 10, 15
			}
			if new(big.Int).Sub(senderGas, acctGas(amount)).Cmp(acctBalance(t, c, s, f.script, "gas").Spendable) != 0 ||
				acctBalance(t, c, s, script, "gas").Spendable.Cmp(acctGas(sponsorGas)) != 0 ||
				new(big.Int).Sub(s.Fees, before.Fees).Cmp(acctGas(fee)) != 0 {
				t.Fatalf("incorrect payer, sponsor or fee pool at %d", height)
			}
			checkFeeRange(t, c, indexapi.FeeRangeRequest{Chain: xctx.Chain, From: 118, To: uint64(height)}, 0, fee*100)
		}
		spend, second = acctSpend{raw, 1}, acctSpend{raw, 2}
	}
	t.Log("precision and supply bounds passed, duplicated directives charged nothing, real first vin paid 10 GAS and last vin sponsored 15 GAS on both Indexers")
}

// Both signatures cover the same native inputs, change, carrier and fee.
// The actual last input owns the fee. Only the first one supplies assets.
func signWithSponsor(t *testing.T, xctx envelope.Context, instruction accountbtc.Instruction, target []byte,
	spend, second acctSpend, sender, sponsor *xap.HostWallet, duplicate bool) (*wire.MsgTx, []*wire.TxOut) {
	t.Helper()
	original, other := boundaryTx(t, spend.prev), boundaryTx(t, second.prev)
	prev := []*wire.TxOut{original.TxOut[spend.vout], other.TxOut[second.vout]}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: original.TxHash(), Index: spend.vout}, nil, nil))
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: other.TxHash(), Index: second.vout}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(330, target))
	tx.AddTxOut(wire.NewTxOut(prev[0].Value-330, prev[0].PkScript))
	tx.AddTxOut(wire.NewTxOut(prev[1].Value-acctHostFee, prev[1].PkScript))
	payload, err := accountbtc.Encode(xctx, tx, instruction, acctMaxData)
	if err != nil {
		t.Fatal(err)
	}
	carrier, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(payload).Script()
	if err != nil {
		t.Fatal(err)
	}
	tx.AddTxOut(wire.NewTxOut(0, carrier))
	if duplicate {
		tx.AddTxOut(wire.NewTxOut(0, bytes.Clone(carrier)))
	}
	packet, err := psbt.NewFromUnsignedTx(tx.Copy())
	if err != nil {
		t.Fatal(err)
	}
	for i, parent := range []*wire.MsgTx{original, other} {
		packet.Inputs[i].NonWitnessUtxo = parent
		packet.Inputs[i].WitnessUtxo = prev[i]
	}
	for _, wallet := range []*xap.HostWallet{sender, sponsor} {
		packet, err = wallet.SignBitcoinPSBT(packet)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := psbt.MaybeFinalizeAll(packet); err != nil {
		t.Fatal(err)
	}
	final, err := psbt.Extract(packet)
	if err != nil {
		t.Fatal(err)
	}
	return final, prev
}

func boundaryTx(t *testing.T, raw []byte) *wire.MsgTx {
	t.Helper()
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	return &tx
}

func boundaryBytes(t *testing.T, tx *wire.MsgTx) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := tx.Serialize(&b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func boundaryAllowed(t *testing.T, f *btcRegFixture, raw []byte, want bool) {
	t.Helper()
	var results []struct {
		Allowed bool   `json:"allowed"`
		Reason  string `json:"reject-reason"`
	}
	f.node.call(t, context.Background(), "", "testmempoolaccept", []any{[]string{hex.EncodeToString(raw)}}, &results)
	if len(results) != 1 || results[0].Allowed != want {
		t.Fatalf("Bitcoin Core acceptance want %v got %+v", want, results)
	}
}
