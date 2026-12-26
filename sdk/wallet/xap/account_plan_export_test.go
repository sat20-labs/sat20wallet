//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	eth "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Preview first. Submit selected signed originals through the same Indexer
// and settle their individual outputs on the local native chain.
func TestAccountPlanExport(t *testing.T) {
	ctx := t.Context()
	poolAddress, restoreOwner := offlineBTCAccount(t)
	r := planFundedOwner(t, nil, 1, newPlanPOS(t), poolAddress)
	c, f, net := r.c, r.f, &chaincfg.RegressionNetParams
	terms := acctTerms("xaproute", 100)
	d, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend,
		accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: acctGas(10000)}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, d, 116), acctGas(10000), true)
	host := acctFundRecipient(t, f, f.addr, f.script, 117, c)
	parent := boundaryTx(t, host.prev)
	parentID := parent.TxHash().String()
	h, err := c.BTCTransaction(ctx, parentID)
	planOK(t, err)
	if h.Host.State != "mined" || h.Host.Event != nil {
		t.Fatal("the BTC fee input must be independent of the account issuance")
	}
	acctBlocks(t, f, 4)
	acctReady(t, f, c, 121)
	mint, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(acctChange(t, f, d),
		acctMint(terms.Ticker, 100, acctGas(105)), []string{f.addr}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, mint, 122), acctGas(105), true)
	r.native.confirm(t, r.replay(t))
	liveReady(t, f, c)
	dest, restore := offlineBTCAccount(t)
	script := acctScript(t, dest, net)
	inputs := []xap.BitcoinFeeInput{{PreviousTransaction: host.prev, OutputIndex: host.vout}}
	sn, err := envelope.ChainTag(envelope.SatoshiNet, envelope.Regtest)
	planOK(t, err)
	eth := accounteth.Chain
	eoa, err := txcore.EncodeEthereumEOACondition(eth, r.g.payer)
	planOK(t, err)
	gas := func(n int64) txcore.TieredPublicAsset {
		return txcore.TieredPublicAsset{Ticker: "gas", Amount: acctGas(n), Precision: acctGasPrec}
	}
	token := func(n int64) txcore.TieredPublicAsset {
		return txcore.TieredPublicAsset{Ticker: terms.Ticker, Amount: big.NewInt(n)}
	}
	row := func(chain uint32, items ...txcore.TieredPublicAsset) txcore.TieredTransferOutput {
		lock := f.script
		if chain == eth {
			lock = eoa
		}
		return txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: chain, PublicCondition: lock, PublicAssets: items}
	}
	create := func(funding []xap.BitcoinFeeInput, fee *big.Int, outputs ...txcore.TieredTransferOutput) (*wire.MsgTx, error) {
		t.Helper()
		tx := wire.NewMsgTx(2)
		change := -int64(acctHostFee)
		for _, in := range funding {
			prev := boundaryTx(t, in.PreviousTransaction)
			id := wire.OutPoint{Hash: prev.TxHash(), Index: in.OutputIndex}
			tx.AddTxIn(wire.NewTxIn(&id, nil, nil))
			change += prev.TxOut[id.Index].Value
		}
		routes := make([]uint64, len(outputs))
		for j, o := range outputs {
			if o.SpendChain == r.x.Chain {
				tx.AddTxOut(wire.NewTxOut(330, o.PublicCondition))
				routes[j] = uint64(len(tx.TxOut))
				change -= 330
			}
		}
		tx.AddTxOut(wire.NewTxOut(change, f.script))
		body := txcore.TieredTransfer{Context: r.x, Inputs: []envelope.TxIn{{PreviousOutPoint: tx.TxIn[0].PreviousOutPoint, Sequence: ^uint32(0)}},
			Outputs: outputs, Fee: fee, ExtraFee: new(big.Int)}
		return xap.BuildBTCAccountExport(tx, r.x, body, routes,
			map[uint32]bool{r.x.Chain: true, sn: true, eth: true}, f.host, funding, acctHostFee, acctMaxData)
	}
	draft := func(funding []xap.BitcoinFeeInput, fee *big.Int, outputs ...txcore.TieredTransferOutput) *wire.MsgTx {
		t.Helper()
		result, err := create(funding, fee, outputs...)
		planOK(t, err)
		return result
	}
	build := func(fee *big.Int, outputs ...txcore.TieredTransferOutput) *wire.MsgTx {
		t.Helper()
		return draft(inputs, fee, outputs...)
	}
	preview := func(c *xap.IndexClient, tx *wire.MsgTx) xap.BTCExportPreview {
		t.Helper()
		p, err := c.PreviewBTCExport(ctx, f.addr, tx, inputs)
		planOK(t, err)
		if p.HostTxID != tx.TxHash().String() || p.Payer != hex.EncodeToString(f.script) ||
			p.FeeSat != acctHostFee || p.Heads.Native != r.native.tip() {
			t.Fatal("different source, BTC fee or SatoshiNet observation")
		}
		return p
	}
	// The host signature is independent of whether an instruction will
	// qualify for settlement. Use the same temporary signer for both.
	signHost := func(tx *wire.MsgTx, funding []xap.BitcoinFeeInput) []byte {
		t.Helper()
		pkt, err := psbt.NewFromUnsignedTx(tx.Copy())
		planOK(t, err)
		for j, in := range funding {
			prev := boundaryTx(t, in.PreviousTransaction)
			pkt.Inputs[j].NonWitnessUtxo, pkt.Inputs[j].WitnessUtxo = prev, prev.TxOut[in.OutputIndex]
		}
		signed, err := f.host.SignBitcoinPSBT(pkt)
		planOK(t, err)
		planOK(t, psbt.MaybeFinalizeAll(signed))
		final, err := psbt.Extract(signed)
		planOK(t, err)
		return boundaryBytes(t, final)
	}
	sign := func(tx *wire.MsgTx, before xap.BTCExportPreview, funding []xap.BitcoinFeeInput) []byte {
		t.Helper()
		if before.Signed || before.FeeFailure != "" || before.PaymentFailure != "" {
			t.Fatal("unexpected refusal for the reviewed source")
		}
		raw := signHost(tx, funding)
		after, err := c.ReviewBTCExport(ctx, before.HostTxID, raw)
		planOK(t, err)
		before.Signed = true
		if len(raw) != before.SignedBytes || !reflect.DeepEqual(before, after) {
			t.Fatal("preview changed after signing or predicted the wrong size")
		}
		boundaryAllowed(t, f, raw, true)
		if f.node.inMempool(t, ctx, after.HostTxID) {
			t.Fatal("a review published the original")
		}
		t.Logf("vin=%d outputs=%d protocol minimum=%s actual=%s BTC fee=%d sat, BTC without carrier=%d B, added=%d B (payload=%d B), signed=%d B", len(tx.TxIn), len(after.Body.Outputs),
			after.Minimum, after.Body.Fee, after.FeeSat, len(raw)-after.AddedBytes, after.AddedBytes, after.PayloadBytes, len(raw))
		return raw
	}
	for _, target := range []uint32{eth, sn} {
		if bad, err := create(inputs, acctGas(15+wantCrossFee), row(target, gas(1000), token(70))); err == nil || bad != nil {
			t.Fatal("one registration cannot carry both GAS and the token")
		}
	}
	basket := build(acctGas(20+2*wantCrossFee), row(eth, gas(1000)), row(eth, token(70)))
	early := preview(c, basket)
	if early.FeeFailure != "" || early.PaymentFailure != "insufficient spendable balance" {
		t.Fatal("an immature issuance was offered for export")
	}
	acctBlocks(t, f, 6)
	s := acctReady(t, f, c, 128)
	r.native.confirm(t, r.replay(t))
	liveReady(t, f, c)
	one := build(acctGas(15+wantCrossFee), row(eth, gas(1000)))
	first := preview(c, one)
	if first.Minimum.Cmp(acctGas(15+wantCrossFee)) != 0 || len(first.Native) != 0 || len(first.Markers) != 1 ||
		first.Markers[0].Ordinal != 0 || first.Markers[0].Output.Value != 0 || len(first.Markers[0].Output.Assets) != 0 {
		t.Fatal("direct ETH transfer acquired an intermediate native balance or wrong price")
	}
	chain, lock, err := xwire.ParseXAPDescendD3Script(first.Markers[0].Output.PkScript)
	planOK(t, err)
	if chain != eth || !bytes.Equal(lock, eoa) {
		t.Fatal("wrong ETH recipient")
	}
	oneRaw := sign(one, first, inputs)
	ready := preview(c, basket)
	if ready.Minimum.Cmp(acctGas(20+2*wantCrossFee)) != 0 || len(ready.Markers) != 2 || len(ready.Debits) != 2 || ready.Debits[0].DeployID != r.id ||
		ready.Debits[1].DeployID != d.HostTxID() || ready.Debits[1].Spendable.Cmp(big.NewInt(100)) != 0 {
		t.Fatal("two independent ETH registrations lost a fee or identity")
	}
	sign(basket, ready, inputs)
	two := build(acctGas(25+2*wantCrossFee), row(r.x.Chain, gas(1), token(30)), row(eth, gas(1000)), row(sn, token(70)))
	both := preview(c, two)
	if both.Minimum.Cmp(acctGas(25+2*wantCrossFee)) != 0 || len(both.Body.Outputs[0].PublicAssets) != 2 ||
		len(both.Markers) != 1 || both.Markers[0].Ordinal != 1 || len(both.Native) != 1 || both.Native[0].Ordinal != 2 {
		t.Fatal("local basket or two independent foreign ordinals changed")
	}
	sign(two, both, inputs)
	// Repack the reviewed public frames to model the previous fixture:
	// one valid local item and a single foreign item containing two assets.
	// The canonical host is valid and has sufficient funds for both.
	invalid := two.Copy()
	payload, recognized, err := accountbtc.Recognize(invalid, acctMaxData)
	planOK(t, err)
	if !recognized {
		t.Fatal("lost the original mixed instruction")
	}
	frame, err := envelope.Decode(payload, acctMaxData)
	planOK(t, err)
	msg, tail, err := txcore.ReadAccountBody(r.x, frame.Data, acctMaxData)
	planOK(t, err)
	if len(tail) != 0 || len(msg.TxOut) != 3 {
		t.Fatal("unexpected mixed transfer frame")
	}
	var unitTable txcore.AccountUnits
	_, err = unitTable.Append(nil, both.Body.Outputs[0].PublicAssets, acctMaxData)
	planOK(t, err)
	msg.TxOut = msg.TxOut[:2]
	msg.TxOut[1].Data, err = unitTable.Append(append([]byte{0}, f.script[2:]...), []txcore.TieredPublicAsset{gas(75), token(70)}, acctMaxData)
	planOK(t, err)
	frame.Data, err = txcore.PackAccountBody(msg, acctMaxData)
	planOK(t, err)
	payload, err = envelope.Encode(frame, acctMaxData)
	planOK(t, err)
	invalid.TxOut[len(invalid.TxOut)-1].PkScript, err = txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(payload).Script()
	planOK(t, err)
	if got, err := c.PreviewBTCExport(ctx, f.addr, invalid, inputs); err == nil || got.HostTxID != "" {
		t.Fatal("prepared a registration for the combined GAS and token item")
	}
	invalidID, invalidRaw := invalid.TxHash().String(), signHost(invalid, inputs)
	boundaryAllowed(t, f, invalidRaw, true)
	mixed := build(acctGas(32+3*wantCrossFee), row(r.x.Chain, token(30)), row(eth, gas(1000)), row(sn, gas(75)), row(sn, token(70)))
	quote := preview(c, mixed)
	if quote.Minimum.Cmp(acctGas(30+3*wantCrossFee)) != 0 || quote.Body.Fee.Cmp(acctGas(32+3*wantCrossFee)) != 0 ||
		!reflect.DeepEqual(quote.Routes, []uint64{1, 0, 0, 0}) || len(quote.Markers) != 1 || quote.Markers[0].Ordinal != 1 ||
		len(quote.Native) != 2 || quote.Native[0].Ordinal != 2 || quote.Native[1].Ordinal != 3 || len(quote.Debits) != 2 ||
		quote.Debits[0].Outbound.Cmp(acctGas(1075)) != 0 || quote.Debits[1].Local.Cmp(big.NewInt(30)) != 0 ||
		quote.Debits[1].Outbound.Cmp(big.NewInt(70)) != 0 {
		t.Fatal("mixed original lost a charge, destination or gross debit")
	}
	for j, o := range quote.Native {
		n := o.Output
		want := []txcore.TieredPublicAsset{gas(75), token(70)}[j]
		if n.Value != 0 || !bytes.Equal(n.PkScript, f.script) || len(n.Assets) != 1 || n.Assets[0].BindingSat != 0 ||
			n.Assets[0].Name.Ticker != want.Ticker || n.Assets[0].Amount.Value.Cmp(want.Amount) != 0 {
			t.Fatalf("wrong single-asset native projection %d", j)
		}
	}
	mixedRaw := sign(mixed, quote, inputs)
	if reviewed := preview(c, boundaryTx(t, mixedRaw)); !reviewed.Signed || reviewed.HostTxID != quote.HostTxID {
		t.Fatal("payer could not recheck the same signed mixed original")
	}
	// Identical destinations and amounts still represent two separate items
	// in the original. A D3 script alone cannot distinguish them.
	pair := build(acctGas(20+2*wantCrossFee), row(eth, token(50)), row(eth, token(50)))
	twice := preview(c, pair)
	if twice.Minimum.Cmp(acctGas(20+2*wantCrossFee)) != 0 || len(twice.Markers) != 2 || len(twice.Debits) != 2 ||
		twice.Debits[1].Outbound.Cmp(big.NewInt(100)) != 0 || twice.Markers[0].Ordinal != 0 ||
		twice.Markers[1].Ordinal != 1 || !reflect.DeepEqual(twice.Markers[0].Output, twice.Markers[1].Output) {
		t.Fatal("same-recipient receipts were merged, reordered or priced incorrectly")
	}
	sign(pair, twice, inputs)
	// Two host inputs still authorize a single T payment item. The second
	// parent is a real MINT original. Only the first prevout is declared
	// in the instruction. The native destination is a different wallet.
	change := acctChange(t, f, mint)
	funding := []xap.BitcoinFeeInput{inputs[0], {PreviousTransaction: change.prev, OutputIndex: change.vout}}
	native := row(sn, token(100))
	native.PublicCondition = script
	only := draft(funding, acctGas(15+wantCrossFee), native)
	single, err := c.PreviewBTCExport(ctx, f.addr, only, funding)
	planOK(t, err)
	if single.Minimum.Cmp(acctGas(15+wantCrossFee)) != 0 || len(single.Body.Inputs) != 1 || len(single.Native) != 1 ||
		single.Native[0].Ordinal != 0 || len(single.Markers) != 0 || !reflect.DeepEqual(single.Routes, []uint64{0}) {
		t.Fatal("native-only review charged a second payer or created an extra destination")
	}
	nativeRaw := sign(only, single, funding)
	var buf bytes.Buffer
	planOK(t, xwire.WriteNativeXAPTransparentOutput(&buf, single.Native[0].Output, acctMaxData, make([]byte, 8)))
	output, used, err := snwire.DecodeNativeXAPBTCInboundTOutput(buf.Bytes(), acctMaxData)
	planOK(t, err)
	if used != buf.Len() || !bytes.Equal(output.PkScript, acctScript(t, restore().Address(), net)) ||
		output.Value != 0 || len(output.Assets) != 1 || output.Assets[0].Name.Ticker != terms.Ticker ||
		output.Assets[0].Amount.Precision != 0 || output.Assets[0].Amount.Value.Cmp(big.NewInt(100)) != 0 {
		t.Fatal("native output lost its recipient, denomination or amount")
	}
	roundTrip, err := snwire.EncodeNativeXAPBTCInboundTOutput(output, acctMaxData)
	planOK(t, err)
	if !bytes.Equal(roundTrip, buf.Bytes()) {
		t.Fatal("the native node and SDK encoded the same output differently")
	}
	t.Logf("native-only output=%d bytes, two checked prevouts, one T payer, offline recipient", used)
	for _, other := range [][]byte{boundaryBytes(t, only), oneRaw, append(bytes.Clone(nativeRaw), 0)} {
		if got, err := c.ReviewBTCExport(ctx, single.HostTxID, other); !errors.Is(err, indexapi.ErrRequest) ||
			!reflect.DeepEqual(got, xap.BTCExportPreview{}) {
			t.Fatalf("unsigned, unrelated or noncanonical bytes returned a receipt: %v", err)
		}
	}
	less := new(big.Int).Sub(acctGas(15+wantCrossFee), big.NewInt(1))
	small := preview(c, build(less, row(eth, gas(1))))
	tooMuch := new(big.Int).Add(first.Debits[0].Spendable, big.NewInt(1))
	unpaid := preview(c, build(tooMuch, row(eth, token(1))))
	over := gas(1)
	over.Amount.Sub(first.Debits[0].Spendable, less)
	short := preview(c, build(acctGas(15+wantCrossFee), row(eth, over)))
	repeated := preview(c, build(acctGas(20+2*wantCrossFee), row(eth, token(50)), row(eth, token(51))))
	if small.FeeFailure != "below minimum fee" || unpaid.FeeFailure != "insufficient spendable T GAS" ||
		unpaid.PaymentFailure != "" || short.FeeFailure != "" || short.PaymentFailure != "insufficient spendable balance" ||
		repeated.Minimum.Cmp(acctGas(20+2*wantCrossFee)) != 0 || len(repeated.Markers) != 2 || repeated.PaymentFailure == "" {
		t.Fatal("fee floor, post-fee GAS or repeated-recipient aggregation failed")
	}
	// Advance just the native head after a real balance read.
	moved := false
	client, err := xap.NewIndexClient(r.endpoint, s.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		res, err := http.DefaultTransport.RoundTrip(req)
		if err == nil && req.URL.Path == indexapi.AccountBalancePath && !moved {
			moved = true
			r.native.confirm(t, r.replay(t))
			liveReady(t, f, c)
		}
		return res, err
	}))
	planOK(t, err)
	if got, err := client.PreviewBTCExport(ctx, f.addr, one, inputs); !moved || !errors.Is(err, indexapi.ErrChanged) || len(got.Debits) != 0 {
		t.Fatalf("mixed account snapshots supplied an export preview: %v", err)
	}
	final := acctReady(t, f, c, 128)
	if final.Head != s.Head || final.Fees.Cmp(acctGas(10105)) != 0 ||
		acctBalance(t, c, final, f.script, "gas").Spendable.Cmp(first.Debits[0].Spendable) != 0 ||
		acctBalance(t, c, final, f.script, terms.Ticker).Spendable.Cmp(big.NewInt(100)) != 0 {
		t.Fatal("a review changed the confirmed account")
	}
	// The ordinary transfer spends only the second parent and leaves the
	// mixed draft's prevout untouched. Bitcoin still accepts the latter,
	// but the account can no longer cover the gross 30 + 70.
	pay, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(change,
		oneTransfer(terms.Ticker, 1, 0), []string{dest}))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, c, pay, 129), acctGas(15), true)
	spent := acctReady(t, f, c, 129)
	if got, err := c.ReviewBTCExport(ctx, single.HostTxID, nativeRaw); !errors.Is(err, indexapi.ErrNotReady) ||
		!reflect.DeepEqual(got, xap.BTCExportPreview{}) {
		t.Fatalf("signed export used a spent second parent: %v", err)
	}
	boundaryAllowed(t, f, mixedRaw, true)
	review := func(reader *xap.IndexClient, head indexapi.Frontier, available int64, failure string) xap.BTCExportPreview {
		t.Helper()
		p, err := reader.ReviewBTCExport(ctx, quote.HostTxID, mixedRaw)
		planOK(t, err)
		if indexapi.Hex(p.Heads.Bitcoin.Hash) != head.Hash || !p.Signed || p.FeeFailure != "" || p.PaymentFailure != failure ||
			len(p.Debits) != 2 || p.Debits[1].DeployID != d.HostTxID() || p.Debits[1].Spendable.Cmp(big.NewInt(available)) != 0 ||
			!reflect.DeepEqual(p.Native, quote.Native) || !reflect.DeepEqual(p.Markers, quote.Markers) {
			t.Fatal("signed original was reviewed against the wrong account or receipts")
		}
		return p
	}
	review(c, spent.Head, 99, "insufficient spendable balance")
	f.node.call(t, ctx, "", "invalidateblock", []any{spent.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	wait, cancel := context.WithTimeout(ctx, max(40*time.Second, 5*f.indexTimeout))
	defer cancel()
	replaced := acctReady(t, f, c, 129)
	if replaced.Head.Hash == spent.Head.Hash || replaced.Fees.Cmp(acctGas(10105)) != 0 {
		t.Fatal("ordinary transfer or its fee survived a same-height replacement")
	}
	// Verify the original fee input in the replacement view before reviewing once.
	rechecked, err := c.BTCTransaction(wait, parentID)
	t.Logf("BTC 117 parent at replacement 129: ErrNotReady=%t", errors.Is(err, indexapi.ErrNotReady))
	for errors.Is(err, indexapi.ErrNotReady) {
		select {
		case <-wait.Done():
			t.Fatalf("BTC 117 parent unavailable at replacement 129: %v", wait.Err())
		case <-time.After(100 * time.Millisecond):
		}
		rechecked, err = c.BTCTransaction(wait, parentID)
	}
	if err != nil {
		t.Fatalf("BTCTransaction for parent at replacement 129: %v", err)
	}
	if rechecked.Host.State != "mined" || rechecked.Host.Event != nil || rechecked.Host.Block == nil ||
		rechecked.Host.Block.Height != 117 || h.Host.Block == nil || *rechecked.Host.Block != *h.Host.Block ||
		!bytes.Equal(rechecked.Host.Original, h.Host.Original) || !bytes.Equal(rechecked.Host.Original, host.prev) ||
		rechecked.Heads.Bitcoin.Height != 129 || indexapi.Hex(rechecked.Heads.Bitcoin.Hash) != replaced.Head.Hash {
		t.Fatal("replacement view lost or changed the BTC 117 funding original")
	}
	current := review(c, replaced.Head, 100, "")
	if current.Heads != rechecked.Heads {
		t.Fatal("export review changed view after the BTC 117 parent lookup")
	}
	r.dir = t.TempDir()
	r.start(t)
	cold := review(r.c, replaced.Head, 100, "")
	if cold.Heads.ReplayEpoch == current.Heads.ReplayEpoch {
		t.Fatal("cold recovery retained the previous replay epoch")
	}
	current.Heads.ReplayEpoch = cold.Heads.ReplayEpoch
	if !reflect.DeepEqual(current, cold) || f.node.inMempool(t, ctx, quote.HostTxID) {
		t.Fatal("cold review changed or published the signed export")
	}
	t.Log("same signed BTC original, balance 100 -> 99 -> 100, second prevout spent, replacement at 129 and cold replay")
	c = r.c
	submit := func(raw []byte) {
		t.Helper()
		ack, err := c.BroadcastBTCExport(ctx, boundaryTx(t, raw).TxHash().String(), raw)
		planOK(t, err)
		if ack.Validate(s.HostQuery) != nil || ack.HostTxID != boundaryTx(t, raw).TxHash().String() || ack.Result != "submitted" {
			t.Fatalf("BTC export submission: %+v", ack)
		}
	}
	block := func(height int64, ids ...string) indexapi.AccountStatus {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, append([]string{}, ids...)}, nil)
		return acctReady(t, f, c, height)
	}
	supply := func(client *xap.IndexClient, ticker string, pending, onNative, onETH *big.Int) {
		t.Helper()
		b, _, err := client.AccountSupply(ctx, ticker)
		planOK(t, err)
		if b.Bitcoin.InTransit.Cmp(pending) != 0 || b.Native.Cmp(onNative) != 0 || b.Ethereum.Spendable.Cmp(onETH) != 0 {
			t.Fatalf("%s transit/native/ETH = %v/%v/%v", ticker, b.Bitcoin.InTransit, b.Native, b.Ethereum.Spendable)
		}
	}
	zero := new(big.Int)
	submit(mixedRaw)
	// The local transaction ahead of the export invalidates the entire
	// mixed business, but not its valid fee. Both originals were signed
	// before the block. The account must not fund its own gross debit.
	rejected := block(130, hex.EncodeToString(pay.Bytes()), quote.HostTxID)
	event := acctTx(t, c, rejected, quote.HostTxID)
	if event.Result.Accepted() || event.Result.Fee.Cmp(acctGas(32+3*wantCrossFee)) != 0 || event.Result.Minimum.Cmp(acctGas(30+3*wantCrossFee)) != 0 ||
		len(event.Result.Changes) != 1 || rejected.Fees.Cmp(acctGas(10105+15+32+3*wantCrossFee)) != 0 {
		t.Fatalf("expected fee-only mixed rejection: %+v", event)
	}
	if _, err := c.BTCExport(ctx, quote.HostTxID); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("rejected business gave a source: %v", err)
	}
	public, err := c.AccountTransfers(ctx, r.x.Chain, terms.Ticker, nil, 1)
	planOK(t, err)
	if public.Total != 1 || len(public.Rows) != 1 || public.Next != nil || public.Rows[0].TxID != pay.HostTxID() {
		t.Fatal("the charged but rejected mixed original appeared as a token transfer")
	}
	from, err := xap.NewHostWallet(f.root, 0)
	planOK(t, err)
	empty, oldSource := recoverPlanExports(t, c, from.Address())
	if len(empty) != 0 {
		t.Fatal("fee-only result was recovered as a cross-chain debit")
	}
	mixedDeposits(t, r, "", 0)
	if _, err := c.BTCExportHistory(ctx, restore().Address(), oldSource, 1); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("export continuation accepted for the wrong address: %v", err)
	}
	supply(c, terms.Ticker, zero, zero, zero)
	supply(c, "gas", zero, zero, zero)
	f.node.call(t, ctx, "", "invalidateblock", []any{rejected.Head.Hash}, nil)
	// Include the obsolete layout on a separate branch. A legitimate
	// signed fee survives, but neither local nor foreign principal does.
	combined := block(130, hex.EncodeToString(invalidRaw))
	failed := acctTx(t, c, combined, invalidID).Result
	if failed.Accepted() || failed.FeeFailure != "" || failed.Minimum.Cmp(acctGas(20+wantCrossFee)) != 0 ||
		failed.Fee.Cmp(both.Body.Fee) != 0 || len(failed.Changes) != 1 || len(failed.Outcomes) != 1 ||
		failed.Outcomes[0].Reason != "expected one asset per cross-chain receipt" ||
		combined.Fees.Cmp(new(big.Int).Add(acctGas(10105), both.Body.Fee)) != 0 ||
		acctBalance(t, c, combined, f.script, terms.Ticker).Spendable.Cmp(big.NewInt(100)) != 0 {
		t.Fatalf("combined registration committed principal or lost the signed fee: %+v", failed)
	}
	if _, err := c.BTCExport(ctx, invalidID); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("combined registration created a spendable source: %v", err)
	}
	mixedDeposits(t, r, "", 0)
	supply(c, terms.Ticker, zero, zero, zero)
	supply(c, "gas", zero, zero, zero)
	f.node.call(t, ctx, "", "invalidateblock", []any{combined.Head.Hash}, nil)
	reorg := block(130, hex.EncodeToString(mixedRaw))
	rejectExportCursor(t, c, from.Address(), oldSource)
	if reorg.Head == rejected.Head || reorg.Fees.Cmp(acctGas(10105+32+3*wantCrossFee)) != 0 {
		t.Fatal("source fees did not follow the replacement block")
	}
	checkMixed := func(client *xap.IndexClient, height int64) xap.BTCExportStatus {
		t.Helper()
		result, err := client.BTCExport(ctx, quote.HostTxID)
		planOK(t, err)
		if result.XAPTxID != quote.XAPTxID || result.XAPTxID.String() == quote.HostTxID ||
			result.Event.Block.Height != height || result.Event.Result.Fee.Cmp(acctGas(32+3*wantCrossFee)) != 0 || !result.Event.Result.Accepted() {
			t.Fatal("registration source lost the signed transaction or fee")
		}
		page, err := client.BTCTHistory(ctx, f.addr, terms.Ticker, nil, indexapi.MaxItems)
		planOK(t, err)
		if page.Balance == nil || page.Balance.Spendable.Cmp(big.NewInt(30)) != 0 || len(page.Rows) == 0 {
			t.Fatal("wrong BTC balance after self payment and foreign payment to the same script")
		}
		last := page.Rows[len(page.Rows)-1]
		if last.Sent.Cmp(big.NewInt(100)) != 0 || last.Received.Cmp(big.NewInt(30)) != 0 || last.TxID != quote.HostTxID {
			t.Fatal("local statement counted an outbound credit as local")
		}
		return result
	}
	checkMixed(c, 130)
	mixedDeposits(t, r, quote.HostTxID, 130)
	supply(c, terms.Ticker, big.NewInt(70), zero, zero)
	supply(c, "gas", acctGas(1075), zero, zero)
	for _, name := range []string{"gas", terms.Ticker} {
		empty, err := c.NativeTSupply(ctx, name)
		planOK(t, err)
		if empty.Heads.Native != r.native.tip() || empty.Supply.Bitcoin.InTransit.Sign() <= 0 ||
			empty.Supply.Native.Sign() != 0 || empty.Inventory.Registrations.Count != 0 ||
			empty.Inventory.Payments.Count != 0 || empty.Inventory.Rewards.Count != 0 {
			t.Fatalf("unregistered %s was counted as a native output", name)
		}
	}
	unregistered, err := c.ETHTHoldings(ctx, r.g.payer, nil, 1)
	planOK(t, err)
	if unregistered.Total != 0 || len(unregistered.Rows) != 0 || unregistered.Next != nil {
		t.Fatal("the target listed an unregistered source")
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{reorg.Head.Hash}, nil)
	cleared := block(130)
	if cleared.Fees.Cmp(acctGas(10105)) != 0 || acctBalance(t, c, cleared, f.script, terms.Ticker).Spendable.Cmp(big.NewInt(100)) != 0 {
		t.Fatal("removal did not undo the BTC fee and principal")
	}
	mixedDeposits(t, r, "", 0)
	supply(c, terms.Ticker, zero, zero, zero)
	supply(c, "gas", zero, zero, zero)
	block(131, hex.EncodeToString(mixedRaw))
	confirmed := checkMixed(c, 131)
	mixedDeposits(t, r, quote.HostTxID, 131)
	t.Log("recipient scans excluded the fee-only and detached source, recovered native items 2 and 3 and ETH item 1 at BTC 130 then 131")
	if !reflect.DeepEqual(confirmed.Unregistered(), []uint32{1, 2, 3}) {
		t.Fatal("expected three cross-chain items after the local BTC item")
	}
	for _, ordinal := range []uint32{0, 4} {
		if _, err := c.TrackBTCExport(ctx, quote.HostTxID, ordinal); !errors.Is(err, indexapi.ErrRequest) {
			t.Fatalf("local or missing recipient %d became a cross-chain output: %v", ordinal, err)
		}
	}
	// Re-importing the payment address discovers exactly the three
	// foreign ordinals after replacement, including the two SatoshiNet items.
	activity, err := c.ReadActivity(ctx, from, r.x.Chain)
	planOK(t, err)
	var indices []uint32
	for _, row := range activity {
		if row.TxID != quote.HostTxID {
			continue
		}
		if row.Height != 131 || row.Action != "transfer" || row.Index == nil ||
			row.Anchor != "" || row.State != "unregistered" ||
			(*row.Index == 1 && row.Destination != eth || *row.Index != 1 && row.Destination != sn) {
			t.Fatalf("incorrect recovered BTC task %+v", row)
		}
		indices = append(indices, *row.Index)
	}
	if !reflect.DeepEqual(indices, confirmed.Unregistered()) {
		t.Fatal("missing or duplicate BTC cross-chain tasks")
	}
	local, err := confirmed.Anchor(2)
	planOK(t, err)
	tokenAnchor, err := confirmed.Anchor(3)
	planOK(t, err)
	toETH, err := confirmed.Anchor(1)
	planOK(t, err)
	if _, err := confirmed.Anchor(0); err == nil {
		t.Fatal("BTC self payment gave an export")
	}
	checkLocator := func(tx *snwire.MsgTx, id string, n uint32) {
		t.Helper()
		raw := tx.TxIn[0].SignatureScript
		got, err := xwire.ReadBTCItem(raw)
		if err != nil || got.Hash.String() != id || got.Index != n || len(raw) != xwire.AnchorSourceScriptSize+1 ||
			!bytes.Equal(raw[len(raw)-4:], []byte{0, 0, 0, 0}) {
			t.Fatal("Anchor must carry only source chain, host hash and ordinal")
		}
		if !tx.IsNativeXAP() {
			tag, lock, err := xwire.ParseXAPDescendD3Script(tx.TxOut[0].PkScript)
			if err != nil || tag != eth || !bytes.Equal(lock, eoa) || len(tx.TxOut[0].PkScript) != 9+len(eoa) {
				t.Fatal("D3 must carry only the ETH recipient condition after its header")
			}
		}
	}
	checkLocator(local, quote.HostTxID, 2)
	checkLocator(tokenAnchor, quote.HostTxID, 3)
	checkLocator(toETH, quote.HostTxID, 1)
	// A second signed source contains two equal ETH receipts for the same
	// recipient. Spend the confirmed BTC change, not a virtual item.
	second := []xap.BitcoinFeeInput{{PreviousTransaction: mixedRaw, OutputIndex: 1}}
	twins := draft(second, acctGas(20+2*wantCrossFee), row(eth, gas(2)), row(eth, gas(2)))
	q2, err := c.PreviewBTCExport(ctx, f.addr, twins, second)
	planOK(t, err)
	twinsRaw := sign(twins, q2, second)
	submit(twinsRaw)
	block(132, q2.HostTxID)
	same, err := c.BTCExport(ctx, q2.HostTxID)
	planOK(t, err)
	firstItem, err := same.Anchor(0)
	planOK(t, err)
	lastItem, err := same.Anchor(1)
	planOK(t, err)
	checkLocator(firstItem, q2.HostTxID, 0)
	checkLocator(lastItem, q2.HostTxID, 1)
	if firstItem.TxHash() == lastItem.TxHash() || !bytes.Equal(firstItem.TxOut[0].PkScript, lastItem.TxOut[0].PkScript) {
		t.Fatal("same lock and amount must still have separate source outputs")
	}
	// Fund a public ETH deployment from the actual BTC change. Its
	// sixth successor has the same E as the initial ETH deposits.
	issue := acctTerms("xapethroute", 100)
	issue.MintChain, issue.SelfMint = eth, false
	reg, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(acctSpend{prev: twinsRaw, vout: 0},
		accountbtc.Instruction{Operation: envelope.Deploy, GasFee: acctGas(10000), Terms: &issue}))
	planOK(t, err)
	ack, err := c.BroadcastBTCAccount(ctx, reg)
	planOK(t, err)
	if ack.Result != "submitted" || ack.HostTxID != reg.HostTxID() {
		t.Fatalf("BTC deployment submission: %+v", ack)
	}
	issued := block(133, reg.HostTxID())
	checkAcctFee(t, acctTx(t, c, issued, reg.HostTxID()), acctGas(10000), true)
	// Select empty blocks explicitly so the detached local payment is
	// never treated as part of the replacement account history.
	for h := int64(134); h <= 136; h++ {
		block(h)
	}
	nativeHost := r.native
	node := nativeHost.node
	// Cross the existing regtest activation height without changing
	// consensus parameters or manufacturing an initialized chain.
	for node.BestSnapshot().Height+1 < node.ChainParams().POSV2Height {
		nativeHost.confirm(t, r.replay(t))
	}
	liveReady(t, f, c)
	pool := nativeHost.pool
	template := nativeHost.templates(t, pool)
	queue := func(tx *snwire.MsgTx, ready bool) *btcutil.Tx {
		t.Helper()
		member := btcutil.NewTx(tx)
		if _, err := pool.CheckMempoolAcceptance(member); err != nil {
			t.Fatalf("pool check: %v", err)
		}
		stored := sendPlanAnchor(t, r, tx, tx == local || tx == toETH)
		if *stored.Hash() != tx.TxHash() || !pool.HaveTransaction(member.Hash()) {
			t.Fatal("missing pending registration")
		}
		pre, err := node.PrepareDevXAPCombinedRelay(stored)
		planOK(t, err)
		if pre.PlanMature() != ready {
			t.Fatal("wrong maturity at pool admission")
		}
		return stored
	}
	reject := func(early bool, txs ...*snwire.MsgTx) {
		t.Helper()
		tip := nativeHost.tip()
		b := nativeHost.candidate(t, r.replay(t), txs...)
		expected := func(err error) bool {
			if early {
				return errors.Is(err, chainview.ErrNotReady)
			}
			var rule snchain.RuleError
			return errors.As(err, &rule) && rule.ErrorCode == snchain.ErrDevXAPCombinedInvalid
		}
		if err := nativeHost.node.CheckPlanCandidate(b); !expected(err) {
			t.Fatalf("unexpected registration preflight: %v", err)
		}
		nativeHost.refuseApproval(t, b, expected)
		actual := btcutil.NewBlock(b)
		actual.SetHeight(int32(tip.Height) + 1)
		if main, orphan, err := nativeHost.node.ProcessBlock(actual, snchain.BFNone); !expected(err) || main || orphan || nativeHost.tip() != tip {
			t.Fatalf("invalid registration accepted: main=%v orphan=%v error=%v", main, orphan, err)
		}
	}
	r.replay(t)
	pending := queue(local, false)
	_, err = pool.ProcessTransaction(btcutil.NewTx(local.Copy()), false, false, 0)
	if err == nil || pool.Count() != 1 {
		t.Fatal("duplicate pending source")
	}
	reject(true, local)
	template(nil)
	if !pool.HaveTransaction(pending.Hash()) {
		t.Fatal("miner discarded the immature registration")
	}
	block(137)
	reject(true, firstItem)
	wrong := local.Copy()
	wrong.TxOut[0].PkScript = script
	reject(false, wrong)
	badSource := toETH.Copy()
	ref := badSource.TxIn[0].SignatureScript
	withHeight := append(bytes.Clone(ref[:len(ref)-4]), 137, 1, 0, 0, 0, 0)
	withHeight[0] += 2
	badSource.TxIn[0].SignatureScript = withHeight
	if _, err := xwire.ReadBTCItem(withHeight); err == nil {
		t.Fatal("extra source height accepted")
	}
	reject(false, badSource)
	rejectPlanAnchorBody(t, r, badSource)
	badD3 := toETH.Copy()
	badD3.TxOut[0].PkScript, err = xwire.EncodeXAPDescendD3Script(eth, append(bytes.Clone(eoa), 137))
	planOK(t, err)
	reject(false, badD3)
	rejectPlanAnchorBody(t, r, badD3)
	pre, err := node.PrepareDevXAPCombinedRelay(pending)
	planOK(t, err)
	if !pre.PlanMature() || *pending.Hash() != local.TxHash() {
		t.Fatal("maturity must not replace the waiting registration")
	}
	pinned := r.replay(t)
	selected := template(local)
	nativeHost.accept(t, pinned, selected)
	pool.RemoveTransaction(pending, false)
	liveReady(t, f, c)
	nativeHost.checkStoredAck(t, selected)
	reject(false, local)
	if _, err := pool.CheckMempoolAcceptance(pending); err == nil || pool.Count() != 0 {
		t.Fatal("confirmed P:n returned to the pool")
	}
	registered := func(p xwire.TxID, n uint32, member *snwire.MsgTx) {
		t.Helper()
		out := xwire.OutPoint{Hash: p, Index: n}
		a, err := node.FetchAnchorTx("xap:btc:" + out.String())
		planOK(t, err)
		if member == nil {
			if a != nil {
				t.Fatal("wrong registration key")
			}
		} else if a == nil || a.AnchorTxid != member.TxHash().String() || !bytes.Equal(a.WitnessScript, member.TxIn[0].SignatureScript) {
			t.Fatal("missing P:n registration")
		}
	}
	registered(quote.XAPTxID, 2, local)
	registered(quote.XAPTxID, 3, nil)
	checkPlanAnchorState(t, c, local, "mined", 32)
	loc, err := xwire.ReadBTCItem(local.TxIn[0].SignatureScript)
	planOK(t, err)
	registered(loc.Hash, 2, nil)
	utxo := snwire.OutPoint{Hash: local.TxHash(), Index: 0}
	checkUTXO := func(n *planNativeHost) {
		t.Helper()
		u, err := n.node.FetchUtxoEntry(utxo)
		planOK(t, err)
		if u == nil || !u.IsNativeXAPTransparent() || u.IsSpent() || !bytes.Equal(u.PkScript(), f.script) ||
			u.Amount() != 0 || len(u.TxAssets()) != 1 || u.TxAssets()[0].Name.Ticker != "gas" || u.TxAssets()[0].Amount.Value.Cmp(acctGas(75)) != 0 {
			t.Fatal("missing or incorrect native R:0")
		}
	}
	checkUTXO(nativeHost)
	received, err := c.NativeTTransaction(ctx, utxo.Hash.String())
	planOK(t, err)
	if received.Registration == nil || received.Registration.Index != 2 || len(received.Outputs) != 1 ||
		len(received.Outputs[0].Assets) != 1 || received.Spendable(0) || received.Spent[0] {
		t.Fatal("SDK failed to recover the immature GAS R:0")
	}
	funds, err := c.NativeTOutputs(ctx, f.addr, nil, 1)
	planOK(t, err)
	if funds.Total != 1 || len(funds.Coins) != 1 || funds.Coins[0].OutPoint != utxo || funds.Coins[0].Spendable ||
		len(funds.Coins[0].Previous.Assets) != 1 || funds.Heads != received.Heads {
		t.Fatal("address recovery included an unregistered asset")
	}
	initial, err := c.NativeTHistory(ctx, f.addr, nil, 1)
	planOK(t, err)
	if initial.Heads != funds.Heads || initial.Total != 1 || len(initial.Rows) != 1 || initial.Next != nil ||
		!reflect.DeepEqual(initial.Rows[0].Registration, received.Registration) || initial.Rows[0].GasFee.Sign() != 0 {
		t.Fatal("wrong history for the immature registration")
	}
	if len(initial.Holdings) != 1 || initial.Holdings[0].DeployID != r.id || initial.Holdings[0].Spendable.Sign() != 0 ||
		initial.Holdings[0].Immature.Cmp(acctGas(75)) != 0 {
		t.Fatal("the GAS registration credited the unregistered token")
	}
	supply(c, terms.Ticker, big.NewInt(70), zero, zero)
	supply(c, "gas", acctGas(1004), acctGas(75), zero)
	block(138)
	reject(false, firstItem, firstItem)
	sibling := queue(firstItem, true)
	last := queue(lastItem, true)
	foreign := queue(toETH, true)
	assetItem := queue(tokenAnchor, true)
	if pool.Count() != 4 {
		t.Fatal("independent pending sources conflated")
	}
	nativeHost.confirm(t, r.replay(t), last.MsgTx(), foreign.MsgTx(), assetItem.MsgTx())
	pool.RemoveTransaction(last, false)
	pool.RemoveTransaction(foreign, false)
	pool.RemoveTransaction(assetItem, false)
	liveReady(t, f, c)
	reject(false, lastItem)
	reject(false, tokenAnchor)
	registered(quote.XAPTxID, 3, tokenAnchor)
	tokenReceipt, err := c.NativeTTransaction(ctx, tokenAnchor.TxHash().String())
	planOK(t, err)
	if tokenReceipt.Registration == nil || tokenReceipt.Registration.Index != 3 || tokenReceipt.Spendable(0) ||
		len(tokenReceipt.Outputs) != 1 || len(tokenReceipt.Outputs[0].Assets) != 1 || tokenReceipt.Outputs[0].Output == nil || len(tokenReceipt.Outputs[0].Output.Assets) != 1 ||
		tokenReceipt.Outputs[0].Output.Assets[0].Name.Ticker != terms.Ticker || tokenReceipt.Outputs[0].Output.Assets[0].Amount.Value.Cmp(big.NewInt(70)) != 0 {
		t.Fatal("the second registration lost its independent token or maturity")
	}
	supply(c, terms.Ticker, zero, big.NewInt(70), zero)
	registered(q2.XAPTxID, 1, lastItem)
	registered(q2.XAPTxID, 0, nil)
	checkPlanAnchorState(t, c, lastItem, "mined", 33)
	checkPlanAnchorState(t, c, toETH, "mined", 33)
	checkPlanAnchorState(t, c, firstItem, "pending", 0)
	if pool.Count() != 1 || !pool.HaveTransaction(sibling.Hash()) {
		t.Fatal("pending sibling was evicted")
	}
	partial, err := c.BTCExport(ctx, q2.HostTxID)
	planOK(t, err)
	if len(partial.Receipts) != 1 || partial.Receipts[0].Index != 1 {
		t.Fatal("one registration consumed its equal sibling")
	}
	// Eviction does not refund the debit or register a sibling. Recover
	// the source and recreate just the omitted ordinal from this endpoint.
	pool.RemoveTransaction(sibling, false)
	if pool.Count() != 0 || pool.HaveTransaction(sibling.Hash()) {
		t.Fatal("candidate still in the local pool after eviction")
	}
	checkPlanAnchorState(t, c, firstItem, "unknown", 0)
	dropped, err := c.TrackBTCExport(ctx, q2.HostTxID, 0)
	planOK(t, err)
	other, err := c.TrackBTCExport(ctx, q2.HostTxID, 1)
	planOK(t, err)
	if dropped.Heads != partial.Heads || other.Heads != partial.Heads || !dropped.Mature || dropped.Successors != 6 ||
		dropped.FirstSpend != 0 || dropped.Registration != nil || dropped.Delivered() || dropped.Event.Result.Fee.Cmp(acctGas(20+2*wantCrossFee)) != 0 ||
		other.Registration == nil || *other.Registration != partial.Receipts[0] || other.Delivered() || other.FirstSpend != 130 {
		t.Fatal("evicting a candidate changed its debit or confused equal receipts")
	}
	supply(c, "gas", acctGas(1004), acctGas(75), zero)
	found, pendingSource := recoverPlanExports(t, c, from.Address())
	if len(found) != 2 || found[0].Event.TxID != quote.HostTxID || len(found[0].Body.Outputs) != 4 ||
		len(found[0].Receipts) != 3 || found[0].Receipts[0].Index != 2 || found[0].Receipts[1].Index != 1 || found[0].Receipts[2].Index != 3 ||
		!reflect.DeepEqual(found[1], dropped.BTCExportStatus) {
		t.Fatal("address recovery changed output ordinals, split a basket or lost an equal receipt")
	}
	missing := found[1].Unregistered()
	if len(found[0].Unregistered()) != 0 || len(missing) != 1 || missing[0] != 0 {
		t.Fatal("an ETH item awaiting E should not be registered again")
	}
	inbound, pendingRecipient := ethDepositPair(t, c, r.g.payer, quote.HostTxID, dropped, other)
	alternate := [20]byte(r.g.payer)
	alternate[0] ^= 1
	rejectDepositCursor(t, c, alternate, pendingRecipient)
	if wrong, err := c.NativeTDeposits(ctx, f.addr, pendingRecipient, 1); !errors.Is(err, indexapi.ErrChanged) || len(wrong.Rows) != 0 || wrong.Next != nil {
		t.Fatalf("used an ETH deposit cursor for a native lock: %v", err)
	}
	retry, err := inbound.Anchor(inbound.Index)
	planOK(t, err)
	senderCopy, err := found[1].Anchor(missing[0])
	planOK(t, err)
	if retry.TxHash() != firstItem.TxHash() || senderCopy.TxHash() != retry.TxHash() {
		t.Fatal("same-source rebuild changed the height-free registration")
	}
	sibling = queue(retry, true)
	if _, _, err := c.ETHMintStart(ctx, issue.Ticker); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("BTC deployment opened before its sixth successor: %v", err)
	}
	r.replay(t)
	stale := template(retry)
	block(139)
	nativeHost.refuseApproval(t, stale, func(err error) bool { return errors.Is(err, chainview.ErrNotReady) })
	fresh := r.replay(t)
	proposal := template(retry)
	nativeHost.accept(t, fresh, proposal)
	pool.RemoveTransaction(sibling, false)
	liveReady(t, f, c)
	nativeHost.checkStoredAck(t, proposal)
	reject(false, firstItem)
	registered(q2.XAPTxID, 0, retry)
	checkPlanAnchorState(t, c, retry, "mined", 34)
	if pool.Count() != 0 {
		t.Fatal("leftover pending source")
	}
	all, err := c.BTCExport(ctx, q2.HostTxID)
	planOK(t, err)
	rejectExportCursor(t, c, from.Address(), pendingSource)
	rejectDepositCursor(t, c, r.g.payer, pendingRecipient)
	if len(all.Receipts) != 2 || all.Receipts[0].Index != 1 || all.Receipts[1].Index != 0 ||
		all.Receipts[0].ETHAt != all.Receipts[1].ETHAt || all.Receipts[0].ETHAt != all.Heads.Ethereum.Height+128 {
		t.Fatal("incorrect same-E registration order")
	}
	requeued, err := c.TrackBTCExport(ctx, q2.HostTxID, 0)
	planOK(t, err)
	if requeued.Registration == nil || *requeued.Registration != all.Receipts[1] || requeued.Delivered() ||
		requeued.XAPTxID != dropped.XAPTxID || requeued.Event.Result.Fee.Cmp(dropped.Event.Result.Fee) != 0 {
		t.Fatal("requeued candidate changed source, fee or target status")
	}
	t.Log("evicted item 0, recovered from ETH address across two pages, payer rebuilt the same original, item 1 stayed registered, one source fee")
	supply(c, "gas", acctGas(1004), acctGas(75), zero)
	t.Log("H:1, H:2 and H:3, first failure charged only the authorized fee, removed and re-mined at BTC 131, native R:0 at 137, identical ETH receipts registered 1 then 0")
	originals := checkPlanETHArrival(t, r, all.Receipts[0].ETHAt, issue.Ticker)
	oldFunds := checkETHFundPair(t, c, r.g.payer, issue.Ticker, 834, 40, 0)
	checkSupply := func(c *xap.IndexClient) {
		t.Helper()
		for _, want := range originals {
			got, err := c.ETHTransaction(ctx, want.Event.TxID)
			planOK(t, err)
			// The view and replay epoch may advance. The signed bytes,
			// inclusion, execution position, charges and deltas must not.
			if !reflect.DeepEqual(got.Host, want.Host) || !reflect.DeepEqual(got.Event, want.Event) {
				t.Fatalf("ETH original or settlement differs after replay at %d", want.Event.Height)
			}
		}
		supply(c, "gas", zero, acctGas(75), acctGas(859))
		checkETHFundPair(t, c, r.g.payer, issue.Ticker, 834, 40, 0)
		b, _, err := c.AccountSupply(ctx, issue.Ticker)
		planOK(t, err)
		if b.Asset.TxID != reg.HostTxID() || b.Asset.Issued.Cmp(big.NewInt(100)) != 0 ||
			b.Ethereum.Spendable.Cmp(big.NewInt(80)) != 0 || b.Ethereum.Immature.Sign() != 0 || b.Ethereum.Burned.Cmp(big.NewInt(20)) != 0 {
			t.Fatal("ETH issuance, destruction or maturity changed on replay")
		}
	}
	peer := r.peer(t)
	checkedPending := false
	peer.native.followBlocks(t, r.native, func(b *btcutil.Block) {
		if *b.Hash() != nativeHost.tip().Hash {
			return
		}
		// T_BTC=138 cannot establish the opening of the BTC 133
		// deployment yet. Only this historical block provides T_BTC=139.
		n := peer.native
		parent, head, err := n.live.BTCOrigin()
		planOK(t, err)
		if parent != n.tip() || head.Height != 139 || b.MsgBlock().Header.PrevBlock != parent.Hash {
			t.Fatal("unbound historical origin")
		}
		s, err := peer.c.AccountStatus(ctx)
		planOK(t, err)
		if s.Ready || s.Fees != nil || s.Reason != "indexing_or_reorganizing" {
			t.Fatalf("unresolved ETH mint exposed a wallet view: %+v", s)
		}
		if _, err := peer.c.ETHBalance(ctx, r.g.payer, issue.Ticker); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("unresolved ETH balance: %v", err)
		}
		if _, err := peer.c.ETHTHoldings(ctx, r.g.payer, nil, 1); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("unresolved ETH asset list: %v", err)
		}
		if err := n.node.CheckPlanCandidate(b.MsgBlock()); !errors.Is(err, chainview.ErrNotReady) {
			t.Fatalf("unresolved view approved a candidate: %v", err)
		}
		if _, err := n.node.PrepareDevXAPCombinedRelay(b.Transactions()[1]); !errors.Is(err, chainview.ErrNotReady) {
			t.Fatalf("unresolved view admitted a pool item: %v", err)
		}
		checkedPending = true
	})
	if !checkedPending {
		t.Fatal("missed the pending ETH mint boundary")
	}
	liveReady(t, f, peer.c)
	checkUTXO(peer.native)
	for _, client := range []*xap.IndexClient{peer.c, c} {
		checkPlanAnchorState(t, client, local, "mined", 32)
		checkPlanAnchorState(t, client, tokenAnchor, "mined", 33)
		checkPlanAnchorState(t, client, toETH, "mined", 33)
		got := checkMixed(client, 131)
		if len(got.Receipts) != 3 || got.Receipts[0].Index != 2 || got.Receipts[1].Index != 1 || got.Receipts[2].Index != 3 {
			t.Fatal("mixed confirmations not recovered in native order")
		}
		supply(client, terms.Ticker, zero, big.NewInt(70), zero)
		checkSupply(client)
	}
	beforeRestart, restartCursor := recoverPlanExports(t, c, from.Address())
	finalDeposits := func(client *xap.IndexClient) *xap.BTCDepositCursor {
		t.Helper()
		left, err := client.TrackBTCExport(ctx, q2.HostTxID, 0)
		planOK(t, err)
		right, err := client.TrackBTCExport(ctx, q2.HostTxID, 1)
		planOK(t, err)
		if left.Ethereum == nil || right.Ethereum == nil || *left.Ethereum != *right.Ethereum || left.Ethereum.Height != 129 ||
			left.Registration == nil || right.Registration == nil || left.Registration.Native.Height != 34 || right.Registration.Native.Height != 33 {
			t.Fatal("equal credits lost their different native blocks or common ETH arrival")
		}
		_, cursor := ethDepositPair(t, client, r.g.payer, quote.HostTxID, left, right)
		return cursor
	}
	finalDeposits(peer.c)
	restartRecipient := finalDeposits(c)
	r.dir = t.TempDir()
	r.start(t)
	rejectExportCursor(t, r.c, from.Address(), restartCursor)
	rejectDepositCursor(t, r.c, r.g.payer, restartRecipient)
	finalDeposits(r.c)
	checkPlanAnchorState(t, r.c, lastItem, "mined", 33)
	checkPlanAnchorState(t, r.c, retry, "mined", 34)
	afterRestart, _ := recoverPlanExports(t, r.c, from.Address())
	if len(beforeRestart) != 2 || len(afterRestart) != 2 {
		t.Fatal("cold address scan lost a cross-chain source")
	}
	for i, src := range afterRestart {
		prior := beforeRestart[i]
		if len(src.Unregistered()) != 0 || src.XAPTxID != prior.XAPTxID || !reflect.DeepEqual(src.Event, prior.Event) || len(src.Receipts) != len(prior.Receipts) ||
			!reflect.DeepEqual(src.Receipts, prior.Receipts) {
			t.Fatal("cold address scan changed the source or the receipt order")
		}
	}
	t.Log("address-only scan recovered two debits and five receipts, skipped the fee-only result, resumed an evicted registration")
	rejectETHFundCursor(t, r.c, r.g.payer, oldFunds)
	checkMixed(r.c, 131)
	checkSupply(r.c)
	checkUTXO(nativeHost)
	oldObservation := nativeHost.tip()
	checkNativeBasket(t, r, peer, *received.Registration, *tokenReceipt.Registration, terms.Ticker, d.HostTxID())
	for _, client := range []*xap.IndexClient{r.c, peer.c} {
		supply(client, terms.Ticker, zero, big.NewInt(70), zero)
		checkSupply(client)
		checkExportTransfers(t, client, r.x.Chain, terms.Ticker, quote, q2)
		transferAndBurn(t, client, eth, issue.Ticker, reg.HostTxID(), originals[3].Event.TxID, originals[4].Event.TxID, 260)
	}
	t.Log("signed BTC mixed transactions kept recipient ordinals 0/3, 1/2 and 0/1, ETH transferred 40 and burned 20 at 259/260")
	checkETHFeeDraft(t, r, peer, oldObservation, reg, restoreOwner())
	if xwire.NativeExitChangeEnabled {
		checkBasketExit(t, r, peer, terms.Ticker, d.HostTxID())
	}
	checkPlanProjection(t, r.native)
}

func rejectETHFundCursor(t *testing.T, c *xap.IndexClient, owner eth.Address, cursor *xap.ETHTHoldingsCursor) {
	t.Helper()
	page, err := c.ETHTHoldings(t.Context(), owner, cursor, 1)
	if !errors.Is(err, indexapi.ErrChanged) || len(page.Rows) != 0 || page.Next != nil {
		t.Fatalf("ETH holdings accepted a foreign or stale cursor: %v", err)
	}
}

func checkETHFundPair(t *testing.T, c *xap.IndexClient, owner eth.Address, ticker string, gas, spend, immature int64) *xap.ETHTHoldingsCursor {
	t.Helper()
	a, err := c.ETHTHoldings(t.Context(), owner, nil, 1)
	planOK(t, err)
	if a.Total != 2 || len(a.Rows) != 1 || a.Next == nil {
		t.Fatal("ETH address did not yield two public balances")
	}
	b, err := c.ETHTHoldings(t.Context(), owner, a.Next, 1)
	planOK(t, err)
	if a.Heads != b.Heads || b.Total != 2 || len(b.Rows) != 1 || b.Next != nil || a.Rows[0].DeployID >= b.Rows[0].DeployID {
		t.Fatal("ETH address lost its view, order or final holding")
	}
	fixed, issued := a.Rows[0], b.Rows[0]
	if issued.Ticker == "gas" {
		fixed, issued = issued, fixed
	}
	if fixed.Ticker != "gas" || fixed.Precision != acctGasPrec || fixed.Spendable.Cmp(acctGas(gas)) != 0 ||
		fixed.Immature.Sign() != 0 || fixed.Incoming.Sign() != 0 || issued.Ticker != ticker || issued.Precision != 0 ||
		issued.Spendable.Cmp(big.NewInt(spend)) != 0 || issued.Immature.Cmp(big.NewInt(immature)) != 0 || issued.Incoming.Sign() != 0 {
		t.Fatal("ETH discovery mixed owned, immature or in-transit amounts")
	}
	return a.Next
}

func checkPlanETHArrival(t *testing.T, r *planChainRun, at uint64, ticker string) []xap.ETHAccountStatus {
	t.Helper()
	ctx, c, g := t.Context(), r.c, r.g
	_, restore := offlineBTCAccount(t)
	addr, err := restore().EthereumAddress()
	planOK(t, err)
	to := eth.HexToAddress(addr)
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	op := accounteth.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15),
		Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(25), Precision: acctGasPrec}}}
	budget := xap.EthereumFeeBudget{GasLimit: 120000, MaxPriorityFeePerGas: big.NewInt(1000000000),
		MaxFeePerGas: big.NewInt(5000000000), MaxFeeWei: big.NewInt(600000000000000)}
	nonce := func(op accounteth.Instruction, to eth.Address) uint64 {
		t.Helper()
		q, err := c.ETHAccountFees(ctx, op, g.payer, to)
		planOK(t, err)
		n, err := indexapi.DecimalUint(q.Nonce)
		planOK(t, err)
		return n
	}
	var originals []xap.ETHAccountStatus
	send := func(raw *xap.SignedEthereumCarrier, height uint64, fee *big.Int) {
		t.Helper()
		ok := fee != nil
		ack, err := c.BroadcastETHAccount(ctx, g.network, raw)
		planOK(t, err)
		if ack.Result != "submitted" || "0x"+ack.HostTxID != raw.HostTxID() {
			t.Fatalf("wrong EIP-1559 submission at %d: %+v", height, ack)
		}
		if got := g.receipt(t, raw.HostTxID()); got != height {
			t.Fatalf("EIP-1559 receipt height %d, want %d", got, height)
		}
		liveReady(t, r.f, c)
		st, err := c.ETHTransaction(ctx, ack.HostTxID)
		planOK(t, err)
		if st.Host.State != "mined" || st.Host.Block == nil || !bytes.Equal(st.Host.Original, raw.Bytes()) ||
			st.Event == nil || st.Event.Height != height || st.Event.Result.Accepted() != ok {
			t.Fatalf("wrong ETH execution at %d: %+v", height, st.Event)
		}
		result := st.Event.Result
		if !ok && (result.FeeFailure != "insufficient spendable T GAS" || result.Fee.Sign() != 0) ||
			ok && (result.Fee.Cmp(fee) != 0 || result.Minimum.Cmp(fee) != 0) {
			t.Fatalf("unexpected ETH fees at %d: %+v", height, result)
		}
		originals = append(originals, st)
	}
	r.ethThrough(t, at-1)
	// Find the three registrations without a known ticker or any prior
	// ETH action from this owner. Only E closes the incoming balance.
	discover := func(height uint64, spend, incoming int64) {
		t.Helper()
		page, err := c.ETHTHoldings(ctx, g.payer, nil, 1)
		planOK(t, err)
		if page.Heads.Ethereum.Height != height || len(page.Rows) != 1 || page.Total != 1 || page.Next != nil ||
			page.Rows[0].Ticker != "gas" || page.Rows[0].Spendable.Cmp(acctGas(spend)) != 0 || page.Rows[0].Immature.Sign() != 0 ||
			page.Rows[0].Incoming.Cmp(acctGas(incoming)) != 0 {
			t.Fatalf("ETH receipt discovery at %d: %+v", height, page.Rows)
		}
	}
	discover(at-1, 0, 1004)
	budget.Nonce = nonce(op, to)
	if signed, err := r.f.host.SignETHAccount(ctx, c, g.network, x, to, op, budget); err == nil || signed != nil {
		t.Fatal("pending ETH deposit funded an early signature")
	}
	// The host transaction succeeds in E, but the account operation must
	// still fail until all instructions in that block have executed.
	data, err := accounteth.Encode(x, op, acctMaxData)
	planOK(t, err)
	early, err := r.f.host.SignEthereumIntent(ctx, types.NewTx(&types.DynamicFeeTx{
		ChainID: g.network.ChainID, Nonce: budget.Nonce, To: &to, Value: new(big.Int), Data: data,
		Gas: budget.GasLimit, GasTipCap: budget.MaxPriorityFeePerGas, GasFeeCap: budget.MaxFeePerGas,
	}), budget.MaxFeeWei)
	planOK(t, err)
	send(early, at, nil)
	discover(at, 1004, 0)
	b, err := c.ETHTHistory(ctx, g.payer, "gas", nil, 1)
	planOK(t, err)
	if len(b.Rows) != 1 || len(b.Deposits) != 3 || b.Balance == nil || b.Balance.Spendable.Cmp(acctGas(1004)) != 0 ||
		b.Deposits[0].Amount.Cmp(acctGas(2)) != 0 || b.Deposits[1].Amount.Cmp(acctGas(1000)) != 0 ||
		b.Deposits[2].Amount.Cmp(acctGas(2)) != 0 {
		t.Fatal("same-E receipt order or post-block ETH funds differ")
	}
	signer, err := xap.NewHostWallet(r.f.root, 0)
	planOK(t, err)
	apply := func(height uint64, to eth.Address, op accounteth.Instruction) {
		t.Helper()
		budget.Nonce = nonce(op, to)
		signed, err := signer.SignETHAccount(ctx, c, g.network, x, to, op, budget)
		planOK(t, err)
		send(signed, height, op.GasFee)
	}
	q, err := c.ETHMintBatch(ctx, ticker)
	planOK(t, err)
	if q.Opening != at+1 || q.Height != at+1 || q.Minimum.Cmp(acctGas(105)) != 0 || q.Amount.Cmp(big.NewInt(100)) != 0 {
		t.Fatal("incorrect first eligible funded ETH batch")
	}
	apply(at+1, to, op)
	left, err := c.ETHTHistory(ctx, g.payer, "gas", nil, 1)
	planOK(t, err)
	if left.Next == nil || len(left.Deposits) != 0 || left.Balance != nil {
		t.Fatal("first history page advanced past E")
	}
	right, err := c.ETHTHistory(ctx, g.payer, "gas", left.Next, 1)
	planOK(t, err)
	if len(right.Deposits) != 3 || right.Balance == nil || right.Balance.Spendable.Cmp(acctGas(964)) != 0 {
		t.Fatal("receipt missing or counted twice across the E boundary")
	}
	recovered, err := restore().EthereumAddress()
	planOK(t, err)
	dest, err := c.ETHTHistory(ctx, eth.HexToAddress(recovered), "gas", nil, 2)
	planOK(t, err)
	if dest.Balance == nil || dest.Balance.Spendable.Cmp(acctGas(25)) != 0 || len(dest.Deposits) != 0 {
		t.Fatal("HD recipient did not recover the real ETH receipt")
	}
	checkLateETHReceipts(t, r, originals, to)
	t.Logf("ETH %d: refused early spend, +1004 GAS at block end; %d: sent 25, charged 15, sender 964, recovered recipient 25", at, at+1)
	issue := func(operation envelope.Operation, n, fee int64) accounteth.Instruction {
		return accounteth.Instruction{Operation: operation, GasFee: acctGas(fee), Assets: []txcore.TieredPublicAsset{{Ticker: ticker, Amount: big.NewInt(n)}}}
	}
	apply(at+2, g.payer, issue(envelope.Mint, 100, 105))
	cur := checkETHFundPair(t, c, g.payer, ticker, 859, 0, 100)
	rejectETHFundCursor(t, c, to, cur)
	due := at + 2 + 128
	checkBalance := func(owner eth.Address, ticker string, spend, wait *big.Int) xap.ETHTPage {
		t.Helper()
		b, err := c.ETHTHistory(ctx, owner, ticker, nil, indexapi.MaxItems)
		planOK(t, err)
		if b.Balance == nil || b.Balance.Spendable.Cmp(spend) != 0 || b.Balance.Immature.Cmp(wait) != 0 {
			t.Fatalf("%s expected spendable=%s immature=%s, got %+v", ticker, spend, wait, b.Balance)
		}
		return b
	}
	page := checkBalance(g.payer, ticker, new(big.Int), big.NewInt(100))
	if len(page.Rows) != 1 || page.Rows[0].MatureAt != due || !page.Rows[0].Accepted {
		t.Fatal("wrong ETH mint maturity")
	}
	if _, err := c.ETHMintBatch(ctx, ticker); err == nil {
		t.Fatal("issuance cap ignored")
	}
	pay := issue(envelope.Transfer, 40, 15)
	budget.Nonce = nonce(pay, to)
	if raw, err := signer.SignETHAccount(ctx, c, g.network, x, to, pay, budget); err == nil || raw != nil {
		t.Fatal("premature ETH spend signed")
	}
	r.ethThrough(t, due-1)
	rejectETHFundCursor(t, c, g.payer, cur)
	checkBalance(g.payer, ticker, new(big.Int), big.NewInt(100))
	apply(due, to, pay)
	apply(due+1, g.payer, issue(envelope.Burn, 20, 10))
	checkBalance(g.payer, ticker, big.NewInt(40), new(big.Int))
	checkBalance(to, ticker, big.NewInt(40), new(big.Int))
	checkBalance(g.payer, "gas", acctGas(834), new(big.Int))
	checkETHFundPair(t, c, eth.HexToAddress(recovered), ticker, 25, 40, 0)
	t.Log("ETH address-only discovery: registered 1004 GAS crossed E, 100 immature tokens, restored receiver found 25 GAS and 40 tokens on two pages")
	t.Logf("ETH mint at %d paid 105, transferred 40 at %d, burned 20 at %d, 40 each, payer 834 GAS", at+2, due, due+1)
	return originals
}
