package xap_test

import (
	"bytes"
	"math/big"
	"os"
	"slices"
	"strconv"
	"strings"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const compactNativeFMode = "XAP_SDK_BTC_NATIVE_F"

func compactNativeFShape() txcore.Shape {
	return shape(envelope.Transfer, 0, []int{1}, []int{1, 1})
}

// The signed original is not canonical inclusion, a native R output, or an
// authorization to spend on SN. No wallet capability or opening is returned.
type compactBTCNativeFOriginal struct {
	instance              string
	snapshot              indexapi.View
	universe              [32]byte
	raw, payload, canonicalBase []byte
	host, witness         envelope.TxID
	carrier               uint32
	previous, change      envelope.OutPoint
	original              envelope.OutPoint
	commitment, ephemeral [32]byte
	recovery              txcore.TieredRecovery
	fee, changeGas        *big.Int
	feeSat                int64
	gasPrecision          uint8
}

// The fixed first F fixture has BTC change at real vout 0 and the selected
// foreign F row at logical ordinal 1. The route uvarints are not proof bytes.
func packCompactBTCFOrigin(ctx envelope.Context, proven []byte, budget int) ([]byte, error) {
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	const sn = uint32(envelope.SatoshiNet)<<8 | uint32(envelope.Regtest)
	if ctx.Chain != btc || ctx.Universe == ([32]byte{}) || budget < 8 || len(proven) > budget-2 {
		return nil, indexapi.ErrRequest
	}
	e, err := envelope.Decode(proven, budget)
	if err != nil {
		return nil, err
	}
	if e.Operation != envelope.Transfer || len(e.Authorization) != 0 || len(e.Proofs) == 0 {
		return nil, indexapi.ErrRequest
	}
	raw, err := txcore.PackBTCMixedFullCreation(ctx, sn, proven, []uint64{1, 0}, budget)
	if err != nil {
		return nil, err
	}
	frame, err := envelope.Decode(raw, budget)
	if err != nil {
		return nil, err
	}
	layout, err := txcore.ParseBTCMixedTransfer(frame, budget)
	if err != nil {
		return nil, err
	}
	body := layout.Body
	if body.Context != ctx || len(body.Inputs) != 1 || len(body.Outputs) != 2 ||
		!slices.Equal(layout.Routes(), []uint64{1, 0}) || !bytes.Equal(frame.Proofs, e.Proofs) ||
		body.Outputs[0].Tier != txcore.TierTransparent || body.Outputs[0].SpendChain != btc ||
		!btcscript.IsPayToTaproot(body.Outputs[0].PublicCondition) || len(body.Outputs[0].PublicAssets) != 1 ||
		body.Outputs[1].Tier != txcore.TierFullyHidden || body.Outputs[1].SpendChain != sn || body.Outputs[1].Group != 0 {
		return nil, indexapi.ErrRequest
	}
	if err := layout.CheckFullCreationRecovery(budget); err != nil {
		return nil, err
	}
	return raw, nil
}

// This fixture authors H only when called by its owned F runner. The caller
// supplies its already separately provisioned Creation handle and local
// wallet capabilities. This helper neither provisions keys nor submits H.
func (c *compactLive) prepareBTCNativeFOriginal(mint xapsdk.BitcoinFeeInput, pins *config.BTCFullSourcePins,
	sender, receiver *xapsdk.PersonalKeys, seed [32]byte, feeSat int64, exportGas *big.Int) compactBTCNativeFOriginal {
	// Keep this stage's source location in the owned regtest log.
	defer clear(seed[:])
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	const sn = uint32(envelope.SatoshiNet)<<8 | uint32(envelope.Regtest)
	const eth = uint32(envelope.Ethereum)<<8 | uint32(envelope.Regtest)
	const fundSub, carrier, minChangeSat = 3, 1, 100_000
	if os.Getenv("XAP_SDK_COMPACT") != "1" || os.Getenv(compactNativeFMode) != "1" || os.Getenv(compactNativeMMode) == "1" ||
		compactETMode() || c.dir != regtestRunDir(c.t) ||
		c.client == nil || c.root == nil || c.signer == nil || c.signer.ID().SubAccountId != fundSub || c.instance == "" ||
		c.network.Policy == nil || c.ethID.ChainID != "0x539" || pins == nil || pins.Budget() != c.network.Budget ||
		sender == nil || receiver == nil || sender == receiver || seed == ([32]byte{}) || feeSat <= 0 ||
		exportGas == nil || exportGas.Sign() <= 0 || exportGas.BitLen() > 128 ||
		len(mint.PreviousTransaction) == 0 || len(mint.PreviousTransaction) > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("native F original requires the owned isolated fixture, loaded Creation proof, and local wallet")
	}
	universe, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(c.t, err)
	btcCtx := envelope.Context{Chain: btc, Universe: universe}
	if c.network.Policy.Instance() != btcCtx || c.manifest.Gas.Context != btcCtx || c.manifest.Budget != c.network.Budget ||
		c.chain(0) != btc || c.chain(1) != sn || c.chain(2) != eth || sender.Universe != universe || receiver.Universe != universe ||
		len(c.manifest.Profiles) != 1 || len(c.manifest.SemiProfiles) != 0 || len(c.manifest.FullNativeProfiles) != 2 {
		c.t.Fatal("native F original network or Creation-only manifest differs")
	}
	shape, pin := compactNativeFShape(), pins.Pin()
	profile := c.manifest.FullNativeProfiles[0]
	proof := pins.Creation(shape, 1)
	if proof == nil || pin.Name == "" || profile.Relation != pin.Name || profile.Shape.Relation() != shape.Relation() || profile.FullIndex != 1 ||
		profile.Digest == ([32]byte{}) || proof.Relation() != pin.Name {
		c.t.Fatal("native F original requires the exact fixed T-to-T/F Creation relation")
	}
	fingerprint, err := proof.Fingerprint()
	compactOK(c.t, err)
	if pin.Fingerprint != indexapi.Hex(fingerprint) {
		c.t.Fatal("native F loaded proof differs from its pin")
	}
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	identity := status.Identity
	if !status.Ready || identity.Instance != c.instance || identity.Universe != indexapi.Hex(universe) || identity.IssuanceChain != btc ||
		len(identity.Hosts) != 3 || len(identity.Relations) != len(c.manifest.Profiles)+2 || !slices.Contains(identity.Relations, pin) {
		c.t.Fatal("native F proof is not pinned by the actual live source")
	}
	genesis := [...]string{btcparams.RegressionNetParams.GenesisHash.String(), snparams.RegressionNetParams.GenesisHash.String(), strings.TrimPrefix(c.ethID.Genesis, "0x")}
	for i, h := range identity.Hosts {
		if h.Network != "regtest" || h.Chain != c.chain(byte(i)) || h.Genesis != genesis[i] {
			c.t.Fatal("native F original fixture genesis differs")
		}
	}

	var parent btcwire.MsgTx
	rd := bytes.NewReader(mint.PreviousTransaction)
	compactOK(c.t, parent.Deserialize(rd))
	if rd.Len() != 0 || !parent.HasWitness() || mint.OutputIndex != 0 || len(parent.TxOut) == 0 || parent.TxOut[0] == nil {
		c.t.Fatal("native F requires the exact witnessed short Gas MINT:0")
	}
	id := envelope.OutPoint{Hash: parent.TxHash(), Index: mint.OutputIndex}
	if !bytes.Equal(c.etRawBitcoin(id.Hash.String()), mint.PreviousTransaction) {
		c.t.Fatal("native F minimum bonded parent differs from the actual Bitcoin node")
	}
	prevout := parent.TxOut[0]
	fundingKey := c.root.GetPubKeyByIndex(fundSub)
	if fundingKey == nil || !bytes.Equal(fundingKey.SerializeCompressed(), c.signer.PublicKey()) ||
		prevout.Value < minChangeSat || feeSat > prevout.Value-minChangeSat {
		c.t.Fatal("native F has no actual wallet funding and positive native change")
	}
	lock, err := satwallet.GetP2TRpkScript(fundingKey)
	compactOK(c.t, err)
	if !btcscript.IsPayToTaproot(lock) || !bytes.Equal(prevout.PkScript, lock) {
		c.t.Fatal("native F actual parent lock differs from the signing wallet")
	}
	base := btcwire.NewMsgTx(2)
	base.AddTxIn(btcwire.NewTxIn(&id, nil, nil))
	base.AddTxOut(btcwire.NewTxOut(prevout.Value-feeSat, lock))
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx,
		indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}, c.network, base, []xapsdk.BitcoinFeeInput{mint}, []envelope.OutPoint{id}, c.signer)
	compactOK(c.t, err)
	view := facts.TermsView
	if !facts.Snapshot.Equal(status.LiveView) || view.Context != btcCtx || !view.Enabled[sn] || !view.GasReady ||
		len(facts.Previous) != 1 || len(facts.HostFacts.Inputs) != 1 {
		c.t.Fatal("native F original requires the same authenticated funding and deployment cut")
	}
	prev, native := facts.Previous[0], facts.HostFacts.Inputs[0]
	deploy, known := view.NativeDeployments["gas"]
	if !known || deploy.HostChain != btc || prev.ID != id || prev.Context != btcCtx || prev.Output.Tier != txcore.TierTransparent ||
		prev.Output.SpendChain != btc || !bytes.Equal(prev.Output.PublicCondition, lock) || len(prev.Output.PublicAssets) != 1 ||
		prev.Output.PublicAssets[0].Ticker != "gas" || prev.Output.PublicAssets[0].Amount == nil || prev.Output.PublicAssets[0].Amount.Sign() <= 0 ||
		!native.Unspent || !native.MempoolSpendsChecked || native.Coinbase || native.HostTxID != id.Hash.String() || native.OutputIndex != id.Index ||
		!bytes.Equal(native.PkScript, lock) || native.ValueSat != strconv.FormatInt(prevout.Value, 10) {
		c.t.Fatal("native F original must spend its real mature physical T Gas")
	}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, btc, view.Height, []envelope.OutPoint{id}, compactBTCETHFeeInput(prev), []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}, {Tier: txcore.TierFullyHidden, SpendChain: sn, Entries: 1},
	}, new(big.Int))
	compactOK(c.t, err)
	changeGas := new(big.Int).Sub(prev.Output.PublicAssets[0].Amount, fee)
	changeGas.Sub(changeGas, exportGas)
	if fee.Sign() <= 0 || changeGas.Sign() <= 0 {
		c.t.Fatal("native F original requires one actual XAP fee and positive local Gas change")
	}
	checkCut := func() {
		current, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		if !current.Ready || current.Identity.Instance != c.instance || !current.LiveView.Equal(facts.Snapshot) ||
			!current.StableView.Equal(status.StableView) || !slices.Contains(current.Identity.Relations, pin) {
			c.t.Fatal("native F original lost its authenticated source cut")
		}
	}
	checkCut()
	to, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	var field txcore.FullNativeFields
	defer clear(field.Amount[:])
	copy(field.Ticker[:], "gas")
	exportGas.FillBytes(field.Amount[:])
	proven, err := proof.Build(view, []txcore.FullNativePublicInput{{ID: id, Context: prev.Context, Output: prev.Output,
		Deployments: []txcore.NativeDeployment{deploy}}}, txcore.TieredTransfer{Context: btcCtx,
		Inputs: []envelope.TxIn{{PreviousOutPoint: id, Sequence: base.TxIn[0].Sequence}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: changeGas}}},
			{Tier: txcore.TierFullyHidden, SpendChain: sn, Group: 0},
		}, Fee: fee, ExtraFee: new(big.Int)}, to, seed, sender.SenderRecovery, []txcore.FullNativeFields{field})
	compactOK(c.t, err)
	budget := c.network.Budget.Bytes
	payload, err := packCompactBTCFOrigin(btcCtx, proven, budget)
	compactOK(c.t, err)
	script, err := btcscript.NewScriptBuilder().AddOp(btcscript.OP_RETURN).AddFullData(payload).Script()
	compactOK(c.t, err)
	push, ok, err := chainindex.OPReturn(script, budget)
	if err != nil || !ok || !bytes.Equal(push, payload) {
		c.t.Fatal("native F original does not contain the exact routed carrier")
	}
	base.AddTxOut(btcwire.NewTxOut(0, script))
	if base.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("native F unsigned host exceeds its fixture bound")
	}
	checkCut()
	host := c.signETFunder(base, &parent, id) // full witness covers every actual output; the helper executes the BTC script
	h, w := host.TxHash(), host.WitnessHash()
	mixed, err := txcore.ReadBTCFullCreation(host, carrier, btcCtx, h, c.network.Slots, map[string]uint8{"gas": view.Policy.Gas.Precision}, budget)
	compactOK(c.t, err)
	compactOK(c.t, mixed.MatchInputs([]txcore.BTCMixedPrevious{{ID: id, SpendChain: btc, Tier: txcore.TierTransparent, Physical: true}},
		map[envelope.OutPoint]bool{id: true}))
	change, original := envelope.OutPoint{Hash: h, Index: 0}, envelope.OutPoint{Hash: mixed.TxID(), Index: 1}
	outs := mixed.Outputs()
	if h == (envelope.TxID{}) || w == (envelope.TxID{}) || h == w || original.Hash == h || original.Hash == (envelope.TxID{}) || !host.HasWitness() ||
		len(host.TxOut) != 2 || host.TxOut[0].Value != prevout.Value-feeSat || host.TxOut[1].Value != 0 ||
		!bytes.Equal(mixed.Payload(), payload) || !bytes.Equal(mixed.ProofCarrier(), proven) || len(outs) != 2 ||
		!outs[0].Physical || outs[0].ID != change || !bytes.Equal(outs[0].PkScript, lock) || outs[1].Physical || outs[1].ID != original || len(outs[1].PkScript) != 0 {
		c.t.Fatal("native F signed origin did not preserve its exact proof and H:0/P:1 routes")
	}
	inner, err := envelope.Decode(proven, budget)
	compactOK(c.t, err)
	terms, err := txcore.DecodeTieredTransfer(inner.Data, budget)
	compactOK(c.t, err)
	if len(terms.Outputs) != 2 || len(terms.Recovery) != 1 || terms.Fee.Cmp(fee) != 0 || terms.ExtraFee.Sign() != 0 ||
		terms.Outputs[1].Tier != txcore.TierFullyHidden || terms.Outputs[1].SpendChain != sn || terms.Outputs[1].Group != 0 ||
		terms.Outputs[1].Commitment == ([32]byte{}) || terms.Ephemeral == ([32]byte{}) {
		c.t.Fatal("native F signed Base lost its selected full-private terms")
	}
	opened, err := txcore.OpenFullNativeOutput(view, inner.Data, budget, receiver.ViewSecret, to.OwnerRoot)
	defer clear(opened.Seed[:])
	if err != nil || opened.Index != original.Index || opened.Seed != seed || len(opened.Assets) != 1 ||
		opened.Assets[0].Deploy != deploy || opened.Assets[0].Name.Ticker != "gas" || opened.Assets[0].Amount == nil || opened.Assets[0].Amount.Cmp(exportGas) != 0 {
		c.t.Fatal("native F original receiver cannot open the exact signed body")
	}
	var raw, roundtrip bytes.Buffer
	compactOK(c.t, host.Serialize(&raw))
	if raw.Len() > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("native F signed host exceeds its fixture bound")
	}
	var decoded btcwire.MsgTx
	rd = bytes.NewReader(raw.Bytes())
	compactOK(c.t, decoded.Deserialize(rd))
	compactOK(c.t, decoded.Serialize(&roundtrip))
	if rd.Len() != 0 || decoded.TxHash() != h || decoded.WitnessHash() != w || !bytes.Equal(raw.Bytes(), roundtrip.Bytes()) {
		c.t.Fatal("native F signed witness bytes changed")
	}
	checkCut()
	return compactBTCNativeFOriginal{instance: c.instance, snapshot: facts.Snapshot, universe: universe,
		raw: raw.Bytes(), payload: payload, canonicalBase: mixed.Base(), host: h, witness: w, carrier: carrier, previous: id, change: change, original: original,
		commitment: terms.Outputs[1].Commitment, ephemeral: terms.Ephemeral,
		recovery: txcore.TieredRecovery{Ciphertext: bytes.Clone(terms.Recovery[0].Ciphertext), Tag: terms.Recovery[0].Tag},
		fee:      fee, changeGas: changeGas, feeSat: feeSat, gasPrecision: view.Policy.Gas.Precision}
}
