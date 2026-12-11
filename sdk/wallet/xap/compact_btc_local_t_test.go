package xap_test

import (
	"bytes"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// The ordinary BTC T lifecycle uses the same paid deployment and mint
// helpers as the mixed BTC -> SatoshiNet case. No separate node mode or
// synthetic index entry is needed for this real local transfer.
func (c *compactLive) transferBTCPaidT(mint nativeM2Mint) map[string]any {
	_, report := c.transferBTCPaidTo(mint, false)
	return report
}

func (c *compactLive) transferBTCPaidTo(mint nativeM2Mint, combine bool) ([]byte, map[string]any) {
	c.t.Helper()
	btc := c.chain(0)
	q := c.etQuery()
	c.checkM2MintMature(q, mint.mintBlock)
	facts, err := c.client.ReadRegtestBitcoinPaidMintTransferInputs(c.ctx, q, c.network,
		mint.ids[0], mint.ids[1], mint.mintRaw, mint.deployRaw)
	compactOK(c.t, err)
	if len(facts.Previous) != 2 || !facts.Snapshot.Equal(*q.ExpectedView) {
		c.t.Fatal("ordinary BTC transfer must use the two actual accepted MINT outputs")
	}
	recipientScript, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(nativeMRecvSub))
	compactOK(c.t, err)
	recipient, err := btcutil.NewAddressTaproot(recipientScript[2:], &btcparams.RegressionNetParams)
	compactOK(c.t, err)
	var parent btcwire.MsgTx
	compactOK(c.t, parent.Deserialize(bytes.NewReader(mint.mintRaw)))
	base := btcwire.NewMsgTx(2)
	fees := make(nativeMFees, 2)
	ins := make([]envelope.TxIn, 2)
	var total int64
	for i, id := range mint.ids {
		prior := facts.Previous[i]
		if prior.Record.ID != id || !prior.Physical || id.Hash != parent.TxHash() ||
			uint64(id.Index) >= uint64(len(parent.TxOut)) ||
			len(prior.Record.Output.PublicAssets) != 1 {
			c.t.Fatal("BTC T transfer selected a different funding output")
		}
		total += parent.TxOut[id.Index].Value
		base.AddTxIn(btcwire.NewTxIn(&id, nil, nil))
		ins[i] = envelope.TxIn{PreviousOutPoint: id, Sequence: base.TxIn[i].Sequence}
		fees[id] = txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}
	}
	business := facts.Previous[0].Record.Output.PublicAssets[0]
	gas := facts.Previous[1].Record.Output.PublicAssets[0]
	if business.Ticker != mint.deploy.Terms.Ticker || business.Amount.Cmp(mint.deploy.Terms.MintAmount) != 0 || gas.Ticker != "gas" {
		c.t.Fatal("BTC local transfer does not conserve the actual issued business batch")
	}
	view := facts.TermsView
	gasScript := facts.Previous[1].PkScript
	records := []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1},
		{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1},
	}
	if combine {
		records = []txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 2}}
	}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, btc, view.Height, mint.ids[:], fees, records, new(big.Int))
	compactOK(c.t, err)
	gas.Amount = new(big.Int).Sub(gas.Amount, fee)
	if gas.Amount.Sign() <= 0 || total < 200_000+compactETFeeSat {
		c.t.Fatal("BTC transfer funding does not cover the actual fees")
	}
	outputs := []txcore.TieredTransferOutput{
		{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: recipientScript, PublicAssets: []txcore.TieredPublicAsset{business}},
		{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: gasScript, PublicAssets: []txcore.TieredPublicAsset{gas}},
	}
	vouts := []uint32{0, 1}
	if combine {
		outputs[0].PublicAssets = []txcore.TieredPublicAsset{gas, business}
		outputs = outputs[:1]
		vouts = vouts[:1]
		base.AddTxOut(btcwire.NewTxOut(total-compactETFeeSat, recipientScript))
	} else {
		const paySats = 100_000
		base.AddTxOut(btcwire.NewTxOut(paySats, recipientScript))
		base.AddTxOut(btcwire.NewTxOut(total-paySats-compactETFeeSat, gasScript))
	}
	body, err := txcore.EncodeTieredTransfer(txcore.TieredTransfer{
		Context: view.Context, Inputs: ins, Outputs: outputs, Fee: fee, ExtraFee: new(big.Int),
	}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	draft, err := xapsdk.BuildRegtestBitcoinTransfer(base, view.Context, body, vouts, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	var raw []byte
	hostID := draft.TxHash()
	if combine {
		carrier, err := txcore.ReadBTCTransfer(draft, uint32(len(vouts)), view.Context, c.network.Budget.Bytes)
		compactOK(c.t, err)
		_, err = txcore.VerifyBTCLocalTransparentTransfer(view, facts.Previous, carrier.Payload, c.network.Budget)
		compactOK(c.t, err)
		packet, err := psbt.NewFromUnsignedTx(draft)
		compactOK(c.t, err)
		for i, id := range mint.ids {
			packet.Inputs[i].WitnessUtxo = parent.TxOut[id.Index]
			packet.Inputs[i].NonWitnessUtxo = &parent
		}
		sig, err := c.signer.SignBitcoinPSBT(packet)
		compactOK(c.t, err)
		compactOK(c.t, psbt.MaybeFinalizeAll(sig))
		included, err := psbt.Extract(sig)
		compactOK(c.t, err)
		var signed bytes.Buffer
		compactOK(c.t, included.Serialize(&signed))
		raw = signed.Bytes()
	} else {
		var approved bytes.Buffer
		compactOK(c.t, draft.SerializeNoWitness(&approved))
		raw, hostID, err = c.client.SignRegtestBitcoinPaidMintTransfer(c.ctx, q, c.network,
			c.signer, recipient.EncodeAddress(), base, approved.Bytes(), body, [2]uint32{0, 1}, mint.ids[0], mint.ids[1],
			mint.mintRaw, mint.deployRaw, compactETFeeSat)
		compactOK(c.t, err)
	}
	var signed btcwire.MsgTx
	compactOK(c.t, signed.Deserialize(bytes.NewReader(raw)))
	if signed.TxHash() != hostID || !signed.HasWitness() {
		c.t.Fatal("BTC local signer returned different native identity")
	}
	actual, err := txcore.ReconstructBTCTransparentTransaction(&signed, uint32(len(vouts)), view.Context, facts.Precisions, c.network.Budget.Bytes)
	compactOK(c.t, err)
	frame, err := actual.BuildFrame(nil, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	p, err := actual.HostedTxHash(view.Context, btc, hostID.String(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	_, block, accepted := c.mineNativeM2Tx(&signed, facts.Snapshot)
	ids := make([]string, len(vouts))
	for i, vout := range vouts {
		ids[i] = (envelope.OutPoint{Hash: hostID, Index: vout}).String()
	}
	if accepted.Actions[0].TxID != p.String() || !bytes.Equal(accepted.Actions[0].Base, frame.BaseBytes()) ||
		!slices.Equal(accepted.Actions[0].SUTXOIDs, ids) {
		c.t.Fatal("accepted BTC T transfer does not bind the exact canonical Base and physical outputs")
	}
	c.etBTCDepth()
	q = c.etQuery()
	old, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc,
		IDs: []string{mint.ids[0].String(), mint.ids[1].String()}})
	compactOK(c.t, err)
	if len(old.Items) != 2 || !old.Items[0].Spent || !old.Items[1].Spent {
		c.t.Fatal("BTC T transfer did not consume both original outputs")
	}
	current, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: ids})
	compactOK(c.t, err)
	if len(current.Items) != len(vouts) || slices.ContainsFunc(current.Items, func(out indexapi.SpentResult) bool { return out.Spent }) {
		c.t.Fatal("BTC T transfer did not leave its new outputs unspent")
	}
	for i, id := range ids {
		pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id})
		compactOK(c.t, err)
		if !pub.Current || pub.System || pub.TxID != p.String() || pub.HostTxID != hostID.String() ||
			pub.Output != uint32(i) || pub.Block.Hash != block || !bytes.Equal(pub.Base, frame.BaseBytes()) {
			c.t.Fatal("BTC local T output was not published at its actual confirmed physical vout")
		}
	}
	c.t.Logf("BTC_LOCAL_T_PASS: deploy=%s mint=%s transfer=%s", mint.deployP.String(), mint.ids[0].Hash.String(), hostID.String())
	return raw, map[string]any{
		"ticker": business.Ticker, "deployment": mint.deployP.String(), "mint_host": mint.ids[0].Hash.String(),
		"transfer_host": hostID.String(), "transfer": p.String(), "block": block,
		"outputs": ids, "business_amount": business.Amount.String(), "gas_fee": fee.String(),
	}
}
