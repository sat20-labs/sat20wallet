//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"math/big"
	"slices"
	"strconv"

	btcscript "github.com/btcsuite/btcd/txscript"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snbtcec "github.com/sat20-labs/satoshinet/btcec"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// This named three-host route authors its own BTC original. The older T
// signer has a deliberate two-host boundary, which this case does not bypass
// by hiding Geth from the manifest or projecting a false status response.
func etD3Original(c *compactLive, q indexapi.Query, issuer indexapi.Identity, mint xapsdk.BitcoinFeeInput) compactTOriginal {
	c.t.Helper()
	ctx := c.network.Policy.Instance()
	btc, sn := c.chain(0), c.chain(1)
	before, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	etD3SameIssuer(c, before, issuer)
	if q.Scope != indexapi.Live || q.ExpectedView == nil || !before.LiveView.Equal(*q.ExpectedView) ||
		btc != 2 || sn != 258 || ctx.Chain != btc || c.chain(2) != etD3Chain || mint.OutputIndex != 0 ||
		len(mint.PreviousTransaction) == 0 || len(mint.PreviousTransaction) > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("ETH D3 BTC source requires the exact owned three-host view and mature Gas input")
	}
	base, previous, id := c.etFundedBase(mint)
	prev := previous.TxOut[0]
	sender, receiver := c.root.GetPubKeyByIndex(3), c.root.GetPubKeyByIndex(4)
	if sender == nil || receiver == nil || !bytes.Equal(c.signer.PublicKey(), sender.SerializeCompressed()) ||
		!previous.HasWitness() || !bytes.Equal(c.etRawBitcoin(id.Hash.String()), mint.PreviousTransaction) ||
		prev.Value < 100_000+compactETFeeSat {
		c.t.Fatal("ETH D3 needs the actual signed BTC Gas MINT:0 and its distinct SatoshiNet wallet recipient")
	}
	sendLock, err := satwallet.GetP2TRpkScript(sender)
	compactOK(c.t, err)
	snLock, err := satwallet.GetP2TRpkScript(receiver)
	compactOK(c.t, err)
	if !bytes.Equal(prev.PkScript, sendLock) || !btcscript.IsPayToTaproot(snLock) || bytes.Equal(snLock, sendLock) {
		c.t.Fatal("ETH D3 BTC source was not funded by the exact P2TR owner, or changed the actual SN R:0 payment lock")
	}
	funds, ids := []xapsdk.BitcoinFeeInput{mint}, []envelope.OutPoint{id}
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, q, c.network, base, funds, ids, c.signer)
	compactOK(c.t, err)
	v := facts.TermsView
	if !facts.Snapshot.Equal(*q.ExpectedView) || v.Context != ctx || !v.GasReady || !v.Enabled[sn] || !v.Enabled[etD3Chain] ||
		len(facts.Previous) != 1 || len(facts.HostFacts.Inputs) != 1 {
		c.t.Fatal("ETH D3 source lost its authenticated mature Gas funding or one of its three hosts")
	}
	a, recorded := facts.Previous[0], facts.HostFacts.Inputs[0]
	knownGas, ok := v.NativeAssets["gas"]
	if !ok || knownGas.Key != c.network.Policy.AssetKey() || v.NativeDeployments["gas"].HostChain != btc ||
		a.ID != id || a.Context != ctx || a.Output.Tier != txcore.TierTransparent || a.Output.SpendChain != btc ||
		!bytes.Equal(a.Output.PublicCondition, sendLock) || len(a.Output.PublicAssets) != 1 ||
		a.Output.PublicAssets[0].Ticker != "gas" || a.Output.PublicAssets[0].Amount == nil ||
		!recorded.Unspent || !recorded.MempoolSpendsChecked || recorded.Coinbase || recorded.Confirmations < nativeMBTCDepth+1 ||
		recorded.HostTxID != id.Hash.String() || recorded.OutputIndex != id.Index || !bytes.Equal(recorded.PkScript, sendLock) ||
		recorded.ValueSat != strconv.FormatInt(prev.Value, 10) {
		c.t.Fatal("ETH D3 requires one actual mature, unspent physical Gas MINT and same-cut fixed Gas DEPLOY")
	}
	outputs := []txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1},
		{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 1}}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, btc, v.Height, ids, compactBTCETHFeeInput(a), outputs, new(big.Int))
	compactOK(c.t, err)
	export := d3GasUnits(1000, knownGas.Precision)
	change := new(big.Int).Sub(a.Output.PublicAssets[0].Amount, fee)
	change.Sub(change, export)
	if fee.Cmp(d3GasUnits(220, knownGas.Precision)) != 0 || change.Sign() <= 0 {
		c.t.Fatal("the actual BTC XAP spend must charge 220 GAS and preserve 1000 whole GAS for native SN, separately from miner sats")
	}
	body := txcore.TieredTransfer{Context: ctx, Fee: fee, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: id, Sequence: base.TxIn[0].Sequence}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: sendLock, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: change}}},
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: snLock, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: export}}},
		}}
	signed, walletTerms, err := c.client.SignBitcoinGasExport(c.ctx, q, c.network, c.signer, base, body, []uint64{1, 0}, funds, compactETFeeSat)
	compactOK(c.t, err)
	const carrier = 1
	h, w := signed.TxHash(), signed.WitnessHash()
	mixed, err := txcore.ReadBTCMixedTransfer(signed, carrier, ctx, h, c.network.Budget.Bytes)
	compactOK(c.t, err)
	terms, err := mixed.VerifyTransparentSource(v, []txcore.BTCMixedTransparentPrevious{{Record: a, PkScript: sendLock, Physical: true}},
		map[envelope.OutPoint]bool{id: true}, c.network.Budget)
	compactOK(c.t, err)
	local := envelope.OutPoint{Hash: h, Index: 0}
	original := envelope.OutPoint{Hash: terms.TxID, Index: 1}
	if walletTerms.TxID != terms.TxID || !bytes.Equal(walletTerms.Base, terms.Base) || h == (envelope.TxID{}) || w == (envelope.TxID{}) || w == h || terms.HostTxID != h || original.Hash == h || original.Hash == (envelope.TxID{}) ||
		len(signed.TxOut) != 2 || signed.TxOut[carrier].Value != 0 || prev.Value-signed.TxOut[0].Value != compactETFeeSat ||
		!slices.Equal(terms.Inputs, ids) || terms.Fee.Cmp(fee) != 0 || len(terms.Outputs) != 2 ||
		!terms.Outputs[0].Physical || terms.Outputs[0].ID != local || terms.Outputs[0].Descriptor.SpendChain != btc ||
		terms.Outputs[1].Physical || terms.Outputs[1].ID != original || terms.Outputs[1].Descriptor.SpendChain != sn ||
		!bytes.Equal(terms.Outputs[0].Descriptor.PublicCondition, sendLock) || !bytes.Equal(terms.Outputs[1].Descriptor.PublicCondition, snLock) {
		c.t.Fatal("ETH D3 source needs the exact signed physical H:0 change and virtual P:1 to SN, not direct BTC→ETH")
	}
	for i, amount := range []*big.Int{change, export} {
		basket := terms.Outputs[i].Descriptor.PublicAssets
		if len(basket) != 1 || basket[0].Ticker != "gas" || basket[0].Amount.Cmp(amount) != 0 {
			c.t.Fatal("ETH D3 BTC source has the wrong accepted Gas route", i)
		}
	}
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	after, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	etD3SameIssuer(c, after, issuer)
	if !after.LiveView.Equal(facts.Snapshot) || !after.StableView.Equal(before.StableView) {
		c.t.Fatal("ETH D3 BTC source left the exact held view while signing")
	}
	anchor, err := xapsdk.BitcoinSatoshiNetAnchor(terms, c.network.Budget.Bytes)
	compactOK(c.t, err)
	return compactTOriginal{anchor: anchor, instance: issuer.Instance, universe: ctx.Universe, raw: raw.Bytes(), payload: terms.Payload,
		lock: snLock, host: h, witness: w, carrier: carrier, bonded: id, change: local, original: original,
		fee: fee, exportGas: export, changeGas: change, precision: knownGas.Precision, feeSat: compactETFeeSat}
}

func etD3Inbound(c *compactLive, boot, core *nativeMNode, warm, snGenesis snhash.Hash,
	bootstrap snbtcec.SerializedKey, issuer indexapi.Identity, report map[string]any) etD3Arrival {
	c.t.Helper()
	_, _, a := nativeMSNBlock(c.t, boot, nativeMWarmHeight, warm.String())
	_, _, b := nativeMSNBlock(c.t, core, nativeMWarmHeight, warm.String())
	if !bytes.Equal(a, b) {
		c.t.Fatal("ETH D3 T inbound must start with the same actual stock h31 on Bootstrap and Core")
	}
	ctx := c.network.Policy.Instance()
	// For h32/33/34 and ordinary h36 the reader must be the plain T profile.
	// Its VerifyObservedHostEvidence deliberately refuses either D3 profile.
	p, err := chainreader.NewSatoshiNetNativeTProfile(chainreader.HostConfig{Chain: c.chain(1), Network: "regtest",
		Genesis: snGenesis.String(), ActivationHeight: nativeMBridge}, nativeMBridge, snwire.TxVersion, bootstrap, ctx.Universe)
	compactOK(c.t, err)
	bridge := nativeTPlain(c, boot, core, p, nativeMBridge, warm, snhash.Hash{})
	c.waitHeads()
	mint, ref := nativeMFixedGas(c)
	eth := etD3Head(c, 2)
	bridgeView := func(q indexapi.Query) bool {
		page, ok := nativeTD3Page(c, q, c.chain(1), nativeMBridge, bridge.String())
		if !ok {
			return false
		}
		if q.ExpectedView.Instance != issuer.Instance || len(page.Actions) != 0 || page.Fee != nil {
			c.t.Fatal("ETH D3 cannot start from a foreign or nonempty T bridge")
		}
		return true
	}
	held := etD3Wait(c, etD3Head(c, 0), eth, nativeMBridge, bridge, bridgeView)
	o := etD3Original(c, held, issuer, mint)
	c.etBroadcast(c.chain(0), o.raw, o.host.String())
	hash := c.mineBTC(o.host.String())
	birth, txs := nativeMBTCBlock(c, issuer.Hosts[0].Genesis, c.tip(0), hash)
	etD3Wait(c, indexapi.Frontier{Height: int64(birth.Height), Hash: birth.Hash}, eth, nativeMBridge, bridge, bridgeView)
	r, projected := nativeTAnchor(c, o, birth, txs)
	block, _ := nativeTControl(c, boot, 1, nativeMRegister, bridge, r, snhash.Hash{}, projected)
	rID, err := indexapi.ParseTxID(r.String())
	compactOK(c.t, err)
	rows := []chainreader.SatoshiNetBTCMObservation{{TxIndex: 1, Host: o.host, Registration: rID}}
	reg, raw := nativeTReadBlock(c, boot, p, nativeMRegister, bridge, block, rows)
	if len(reg.Transactions) != 2 || !snchain.IsCoinBaseTx(reg.Transactions[0]) {
		c.t.Fatal("ETH D3 actual native R did not occupy slot one below h34")
	}
	anchor := reg.Transactions[1]
	var literal bytes.Buffer
	compactOK(c.t, anchor.Serialize(&literal))
	if anchor.TxHash() != r || anchor.WitnessHash() != r || len(anchor.TxOut) != 1 || anchor.TxOut[0] == nil ||
		anchor.TxOut[0].Value != 0 || anchor.TxOut[0].SAssets != nil || len(anchor.TxOut[0].Assets) != 1 ||
		!bytes.Equal(anchor.TxOut[0].PkScript, o.lock) || !bytes.Equal(literal.Bytes(), projected) {
		c.t.Fatal("ETH D3 R:0 is not the exact native T output from the actual BTC original")
	}
	nativeTControl(c, core, 2, nativeMRegister, bridge, r, block, raw)
	_, paired := nativeTReadBlock(c, core, p, nativeMRegister, bridge, block, rows)
	if !bytes.Equal(raw, paired) {
		c.t.Fatal("Core did not independently commit actual ETH D3 inbound R bytes")
	}
	receipts := func(child snhash.Hash) {
		for _, n := range []*nativeMNode{boot, core} {
			nativeTReceipt(c, n, o, birth, r, block, bridge, child)
		}
	}
	check := func(btc indexapi.Frontier, child snhash.Hash) {
		n, h := block, uint64(nativeMRegister)
		if child != (snhash.Hash{}) {
			n, h = child, nativeMChild
		}
		etD3Wait(c, btc, eth, h, n, func(indexapi.Query) bool {
			return nativeTSettlement(c, o, birth, btc, r, block, indexapi.Frontier{Height: int64(h), Hash: n.String()})
		})
	}
	receipts(snhash.Hash{})
	check(indexapi.Frontier{Height: int64(birth.Height), Hash: birth.Hash}, snhash.Hash{})
	parent := birth.Hash
	for i, next := range c.etGenerateBTC(nativeMBTCDepth, c.mining) {
		e, txs := nativeMBTCBlock(c, birth.Genesis, birth.Height+uint64(i)+1, next)
		if e.ParentHash != parent || len(txs) != 1 {
			c.t.Fatal("ETH D3 inbound maturity is not the actual empty H+6 ancestry")
		}
		parent = next
	}
	mature := indexapi.Frontier{Height: int64(birth.Height) + nativeMBTCDepth, Hash: parent}
	receipts(snhash.Hash{})
	check(mature, snhash.Hash{}) // The target also needs an actual child of R.
	child := nativeTPlain(c, boot, core, p, nativeMChild, block, r)
	receipts(child)
	check(mature, child)
	report["eth_d3_inbound"] = map[string]any{"instance": issuer.Instance, "bitcoin_host": o.host.String(), "bitcoin_witness": o.witness.String(),
		"bitcoin_block": birth.Hash, "bitcoin_h_plus_6": mature.Hash, "bitcoin_bond": o.bonded.String(), "bitcoin_original": o.original.String(),
		"bitcoin_xap_fee": o.fee.String(), "bitcoin_native_fee_sat": o.feeSat, "bitcoin_change": o.change.String(),
		"satoshinet_bridge": bridge.String(), "satoshinet_r": r.String() + ":0", "satoshinet_r_block": block.String(), "satoshinet_h34": child.String()}
	return etD3Arrival{boot: boot, core: core, arrival: p, bootstrap: bootstrap, original: o, btc: birth,
		gasRef: ref, anchor: anchor, bridge: bridge, regBlock: block, parent: child}
}
