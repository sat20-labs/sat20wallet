package xap_test

import (
	"bytes"
	"crypto/rand"
	"math/big"
	"os"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/btcutil"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	indexercommon "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	compactNativeMMode  = "XAP_SDK_BTC_NATIVE_M"
	compactNativeM2Mode = "XAP_SDK_BTC_NATIVE_M2"
	nativeMRecvSub      = 4
)

func compactM2Enabled() bool { return os.Getenv(compactNativeM2Mode) == "1" }

func compactNativeMSemiLayout(m2 bool) txcore.SemiLayout {
	l := txcore.SemiLayout{
		Inputs:      []txcore.SemiInputLayout{{Tier: txcore.TierTransparent, Entries: 1}},
		Transparent: []int{1},
		Groups:      [][]int{{1}},
	}
	if m2 {
		l.Inputs = append(l.Inputs, l.Inputs[0])
		l.Groups[0][0] = 2
	}
	return l
}

func compactNativeM2Layout() txcore.SemiLayout {
	return txcore.SemiLayout{
		Inputs:      []txcore.SemiInputLayout{{Tier: txcore.TierAssetHidden, Entries: 2}},
		Transparent: []int{2},
	}
}

// compactBTCNativeMOriginal contains signed fixture bytes, not canonical
// inclusion, an approved Anchor, or an opening of the exported output.
type compactBTCNativeMOriginal struct {
	instance       string
	snapshot       indexapi.View
	universe       [32]byte
	raw, payload, canonicalBase []byte
	host, witness  envelope.TxID
	carrier        uint32
	previous       []envelope.OutPoint
	change         envelope.OutPoint
	original       envelope.OutPoint
	target         []byte
	descriptor     txcore.TieredTransferOutput
	ephemeral      [32]byte
	recovery       txcore.TieredRecovery
	fee, changeGas *big.Int // public XAP amounts only; BTC fee is separate
	feeSat         int64
	terms          txcore.View // pinned public registry for recovery and the M2 proof
}

type nativeMFees map[envelope.OutPoint]txcore.TieredFeeRecord

func (f nativeMFees) ResolveTieredFeeInput(id envelope.OutPoint) (txcore.TieredFeeRecord, error) {
	r, ok := f[id]
	if !ok {
		return r, indexapi.ErrNotFound
	}
	return r, nil
}

// prepareBTCNativeMOriginal spends the actual mature fixed Gas MINT in M1,
// or the actual paid MINT's two mature outputs in M2. In both cases H:0 is
// physical T Gas change and P:1 is the original virtual M output. It does not
// submit H or synthesize the authenticated Bitcoin block used for admission.
func (c *compactLive) prepareBTCNativeMOriginal(mint xapsdk.BitcoinFeeInput, verifier *txcore.SemiVerifier,
	feeSat int64, exportGas *big.Int, paid *nativeM2Mint) compactBTCNativeMOriginal {
	c.t.Helper()
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	const sn = uint32(envelope.SatoshiNet)<<8 | uint32(envelope.Regtest)
	const eth = uint32(envelope.Ethereum)<<8 | uint32(envelope.Regtest)
	const fundSub, carrier, minChangeSat = 3, 1, 100_000
	m2 := paid != nil
	if os.Getenv(compactNativeMMode) != "1" || compactETMode() || c.dir != regtestRunDir(c.t) ||
		c.client == nil || c.root == nil || c.signer == nil || c.signer.ID().SubAccountId != fundSub ||
		c.instance == "" || c.network.Policy == nil || c.ethID.ChainID != "0x539" ||
		verifier == nil || verifier.Budget() != c.network.Budget || feeSat <= 0 ||
		exportGas == nil || exportGas.Sign() <= 0 || m2 != compactM2Enabled() {
		c.t.Fatal("native M original requires the owned isolated fixture, actual signer, approved amounts and loaded verifier")
	}
	universe, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(c.t, err)
	xctx := envelope.Context{Chain: btc, Universe: universe}
	if c.network.Policy.Instance() != xctx || c.manifest.Gas.Context != xctx ||
		c.manifest.Budget != c.network.Budget || c.chain(0) != btc || c.chain(1) != sn || c.chain(2) != eth {
		c.t.Fatal("native M original network and manifest differ")
	}
	relation := compactNativeMSemiLayout(m2).Relation()
	count := 1
	if m2 {
		count = 2
	}
	if len(c.manifest.SemiProfiles) != count || c.manifest.SemiProfiles[0].Layout.Relation() != relation ||
		len(c.manifest.FullNativeProfiles) != 0 || verifier.Relation() != relation {
		c.t.Fatal("native M original requires the exact fixed T-to-T/M proof layout")
	}
	fingerprint, err := verifier.Fingerprint()
	compactOK(c.t, err)
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	identity := status.Identity
	if !status.Ready || identity.Instance != c.instance || identity.Universe != indexapi.Hex(universe) ||
		identity.IssuanceChain != btc || len(identity.Hosts) != 3 || len(identity.Relations) != len(c.manifest.Profiles)+count {
		c.t.Fatal("native M original indexer view is not the pinned isolated fixture")
	}
	genesis := []string{btcparams.RegressionNetParams.GenesisHash.String(), snparams.RegressionNetParams.GenesisHash.String(), strings.TrimPrefix(c.ethID.Genesis, "0x")}
	for i, host := range identity.Hosts {
		if host.Network != "regtest" || host.Chain != c.chain(byte(i)) || host.Genesis != genesis[i] {
			c.t.Fatal("native M original fixture genesis differs")
		}
	}
	found := false
	for _, r := range identity.Relations {
		found = found || r.Name == relation && r.Fingerprint == indexapi.Hex(fingerprint)
	}
	if !found {
		c.t.Fatal("native M original proof verifier is not pinned by the live instance")
	}

	rawParent := mint.PreviousTransaction
	vouts := []uint32{mint.OutputIndex}
	tickers := []string{"gas"}
	if m2 {
		rawParent = paid.mintRaw
		vouts = []uint32{paid.ids[0].Index, paid.ids[1].Index}
		tickers = []string{paid.deploy.Terms.Ticker, "gas"}
	}
	if len(rawParent) == 0 || len(rawParent) > indexapi.MaxSignedTransactionBytes || vouts[0] != 0 || m2 && vouts[1] != 1 {
		c.t.Fatal("native M requires the actual approved MINT and physical routes")
	}
	parent := btcwire.NewMsgTx(2)
	rd := bytes.NewReader(rawParent)
	compactOK(c.t, parent.Deserialize(rd))
	if rd.Len() != 0 || len(parent.TxOut) < count || !parent.HasWitness() {
		c.t.Fatal("native M requires its exact witnessed BTC MINT")
	}
	if !bytes.Equal(c.etRawBitcoin(parent.TxHash().String()), rawParent) {
		c.t.Fatal("MINT bytes differ from the fixture Bitcoin node")
	}
	fundingKey, receiverKey := c.root.GetPubKeyByIndex(fundSub), c.root.GetPubKeyByIndex(nativeMRecvSub)
	if fundingKey == nil || receiverKey == nil || !bytes.Equal(fundingKey.SerializeCompressed(), c.signer.PublicKey()) {
		c.t.Fatal("native M original lacks the approved fixture wallets")
	}
	fundingScript, err := satwallet.GetP2TRpkScript(fundingKey)
	compactOK(c.t, err)
	targetScript, err := satwallet.GetP2TRpkScript(receiverKey)
	compactOK(c.t, err)
	if !btcscript.IsPayToTaproot(fundingScript) || !btcscript.IsPayToTaproot(targetScript) || bytes.Equal(fundingScript, targetScript) {
		c.t.Fatal("native M original scripts differ from the selected wallet subaccounts")
	}
	ids := make([]envelope.OutPoint, count)
	base := btcwire.NewMsgTx(2)
	var total int64
	for i, vout := range vouts {
		out := parent.TxOut[vout]
		if out == nil || !bytes.Equal(out.PkScript, fundingScript) || out.Value <= 0 || out.Value > btcutil.MaxSatoshi-total {
			c.t.Fatal("native M input is not a positive physical payout to the approved signer")
		}
		ids[i] = envelope.OutPoint{Hash: parent.TxHash(), Index: vout}
		base.AddTxIn(btcwire.NewTxIn(&ids[i], nil, nil))
		total += out.Value
	}
	if feeSat > total-minChangeSat {
		c.t.Fatal("native M original has insufficient sats for the approved fee and change")
	}
	base.AddTxOut(btcwire.NewTxOut(total-feeSat, fundingScript))
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	var view txcore.View
	var snapshot indexapi.View
	var previous []txcore.BTCMixedTransparentPrevious
	var hostFacts indexapi.FeeResponse
	if !m2 {
		facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, q, c.network, base, []xapsdk.BitcoinFeeInput{mint}, ids, c.signer)
		compactOK(c.t, err)
		if len(facts.Previous) != 1 {
			c.t.Fatal("native M requires its actual fixed Gas MINT")
		}
		snapshot, view, hostFacts = facts.Snapshot, facts.TermsView, facts.HostFacts
		previous = []txcore.BTCMixedTransparentPrevious{{Record: facts.Previous[0], PkScript: fundingScript, Physical: true}}
	} else {
		if ids[0] != paid.ids[0] || ids[1] != paid.ids[1] {
			c.t.Fatal("M2 source is not its approved pair of MINT outputs")
		}
		c.checkM2MintMature(q, paid.mintBlock)
		facts, err := c.client.ReadRegtestBitcoinPaidMintTransferInputs(c.ctx, q, c.network, ids[0], ids[1], rawParent, paid.deployRaw)
		compactOK(c.t, err)
		accepted, err := c.client.ReadBTCPublicDeployment(c.ctx, q, paid.deployP, c.network)
		compactOK(c.t, err)
		snapshot, view, hostFacts, previous = facts.Snapshot, facts.TermsView, facts.HostFacts, facts.Previous
		ticker := tickers[0]
		if !accepted.Origin.View.Equal(snapshot) || accepted.Origin.Chain != paid.deploy.Host.HostChain ||
			accepted.Origin.HostTxID != paid.deploy.Host.HostTxID || accepted.Origin.Block.Height != paid.deploy.Height ||
			accepted.Terms.Ticker != ticker || accepted.Terms.Precision != paid.deploy.Terms.Precision ||
			view.NativeDeployments[ticker] != paid.deploy.Host {
			c.t.Fatal("M2 proof registry differs from the real business DEPLOY at the same source cut")
		}
		// The split MINT reader authenticates the deployment ID, but its
		// registry precision map selects only Gas. Add the actually read terms.
		view.NativeAssets[ticker] = txcore.Asset{Precision: accepted.Terms.Precision}
	}
	if !snapshot.Equal(status.LiveView) || view.Context != xctx || !view.Enabled[sn] || len(previous) != count || len(hostFacts.Inputs) != count {
		c.t.Fatal("native M original needs the same authenticated current funding view")
	}
	fees := make(nativeMFees, count)
	ins := make([]envelope.TxIn, count)
	shapeIns := make([]int, count)
	mixedIns := make([]txcore.BTCMixedPrevious, count)
	bound := make(map[envelope.OutPoint]bool, count)
	for i, id := range ids {
		prior, native := previous[i], hostFacts.Inputs[i]
		prev, out := prior.Record, parent.TxOut[id.Index]
		if prev.ID != id || !prior.Physical || prev.Context != xctx || prev.Output.Tier != txcore.TierTransparent || prev.Output.SpendChain != btc ||
			!bytes.Equal(prev.Output.PublicCondition, fundingScript) || !bytes.Equal(prior.PkScript, fundingScript) || len(prev.Output.PublicAssets) != 1 ||
			prev.Output.PublicAssets[0].Ticker != tickers[i] || prev.Output.PublicAssets[0].Amount == nil ||
			prev.Output.PublicAssets[0].Amount.Sign() <= 0 || !native.Unspent || !native.MempoolSpendsChecked || native.Coinbase ||
			native.HostTxID != id.Hash.String() || native.OutputIndex != id.Index || !bytes.Equal(native.PkScript, fundingScript) ||
			native.ValueSat != strconv.FormatInt(out.Value, 10) {
			c.t.Fatal("native M original must spend only its verified current physical T MINT outputs")
		}
		fees[id] = txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}
		ins[i] = envelope.TxIn{PreviousOutPoint: id, Sequence: base.TxIn[i].Sequence}
		shapeIns[i] = 1
		mixedIns[i] = txcore.BTCMixedPrevious{ID: id, SpendChain: btc, Tier: txcore.TierTransparent, Physical: true}
		bound[id] = true
	}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, btc, view.Height, ids, fees, []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1},
		{Tier: txcore.TierAssetHidden, SpendChain: sn, Entries: count},
	}, new(big.Int))
	compactOK(c.t, err)
	changeGas := new(big.Int).Sub(previous[count-1].Record.Output.PublicAssets[0].Amount, fee)
	changeGas.Sub(changeGas, exportGas)
	if changeGas.Sign() <= 0 {
		c.t.Fatal("fixed Gas MINT cannot cover the quoted tiered fee and both actual output baskets")
	}

	sender, err := xapsdk.DerivePersonalKeys(c.root, fundSub, universe)
	compactOK(c.t, err)
	defer sender.Clear()
	receiver, err := xapsdk.DerivePersonalKeys(c.root, nativeMRecvSub, universe)
	compactOK(c.t, err)
	defer receiver.Clear()
	recipient, err := receiver.Recipient()
	compactOK(c.t, err)
	payment, err := txcore.BTCSemiPayment(targetScript)
	compactOK(c.t, err)
	one := big.NewInt(1)
	seedNumber, err := rand.Int(rand.Reader, new(big.Int).Sub(fr.Modulus(), one))
	compactOK(c.t, err)
	var seed [32]byte
	defer clear(seed[:])
	seedNumber.Add(seedNumber, one).FillBytes(seed[:]) // independent nonzero canonical field seed
	seedNumber.SetInt64(0)
	gasName := indexercommon.AssetName{Protocol: "xap", Type: indexercommon.ASSET_TYPE_FT, Ticker: "gas"}
	exported := []txcore.SemiEntry{{Name: gasName, Amount: new(big.Int).Set(exportGas)}}
	if m2 {
		business := previous[0].Record.Output.PublicAssets[0]
		if business.Ticker <= gasName.Ticker || business.Amount.Cmp(paid.deploy.Terms.MintAmount) != 0 {
			c.t.Fatal("M2 must export the exact real business batch in canonical basket order")
		}
		name := indexercommon.AssetName{Protocol: "xap", Type: indexercommon.ASSET_TYPE_FT, Ticker: business.Ticker}
		exported = append(exported, txcore.SemiEntry{Name: name, Amount: new(big.Int).Set(business.Amount)})
	}
	body, err := txcore.EncodeSemiTransfer(view, txcore.TieredTransfer{
		Context: xctx,
		Inputs:  ins,
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: fundingScript,
				PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: changeGas}}},
			{Tier: txcore.TierAssetHidden, SpendChain: sn, PaymentCommitment: payment, EncryptionKey: recipient.ViewPublicKey, Group: 0},
		}, Fee: fee, ExtraFee: new(big.Int),
	}, shape(envelope.Transfer, 0, shapeIns, []int{1, count}), c.network.Budget, sender.SenderRecovery,
		[]txcore.SemiOpening{{Index: 1, Seed: seed, Assets: exported}})
	compactOK(c.t, err)
	payload, err := verifier.AttachBTCMixedSemiInboundProof(view, previous, body, []uint64{1, 0}, sender.SenderRecovery)
	compactOK(c.t, err)
	nullData, err := btcscript.NewScriptBuilder().AddOp(btcscript.OP_RETURN).AddFullData(payload).Script()
	compactOK(c.t, err)
	push, recognized, err := chainindex.OPReturn(nullData, c.network.Budget.Bytes)
	if err != nil || !recognized || !bytes.Equal(push, payload) {
		c.t.Fatal("native M original carrier is not the exact proved payload")
	}
	unsigned := base.Copy()
	unsigned.AddTxOut(btcwire.NewTxOut(0, nullData))
	if unsigned.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("native M original exceeds the native transaction budget")
	}
	checkHeldView := func() {
		current, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		if !current.Ready || current.Identity.Instance != c.instance || !current.LiveView.Equal(snapshot) {
			c.t.Fatal("native M original lost the authenticated view around signing")
		}
	}
	checkHeldView()
	var host *btcwire.MsgTx
	if m2 {
		host = c.signNativeM2BTC(unsigned, parent, ids)
	} else {
		host = c.signETFunder(unsigned, parent, ids[0])
	}
	h, w := host.TxHash(), host.WitnessHash()
	mixed, err := txcore.ReadBTCMixedTransfer(host, carrier, xctx, h, c.network.Budget.Bytes)
	compactOK(c.t, err)
	compactOK(c.t, mixed.MatchInputs(mixedIns, bound))
	local := envelope.OutPoint{Hash: h, Index: 0}
	_, slots, _, _, err := identity.Binding()
	compactOK(c.t, err)
	gas, ok := view.NativeAssets["gas"]
	if !ok {
		c.t.Fatal("native M original lacks authenticated Gas definition")
	}
	precisions := map[string]uint8{"gas": gas.Precision}
	canonicalBase, p, err := mixed.ReconstructSemiBase(nil, slots, precisions, c.network.Budget.Bytes)
	compactOK(c.t, err)
	offlineBase, offlineP, err := mixed.ReconstructSemiBase(nil, slots, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if p != offlineP || !bytes.Equal(canonicalBase, offlineBase) {
		c.t.Fatal("native M source identity depends on registry precision")
	}
	if _, _, err := mixed.ReconstructSemiBase(nil, slots, map[string]uint8{"gas": gas.Precision ^ 1}, c.network.Budget.Bytes); err == nil {
		c.t.Fatal("native M source accepted a conflicting Gas precision")
	}
	revealedBase, revealedP, err := mixed.ReconstructSemiBase(targetScript, slots, precisions, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if p != revealedP || !bytes.Equal(canonicalBase, revealedBase) {
		c.t.Fatal("native M source identity depends on the later Anchor payment script")
	}
	original := envelope.OutPoint{Hash: p, Index: 1}
	outs := mixed.Outputs()
	if !host.HasWitness() || h == w || !bytes.Equal(mixed.Payload(), payload) || len(outs) != 2 || !outs[0].Physical ||
		outs[0].ID != local || !bytes.Equal(outs[0].PkScript, fundingScript) || outs[1].Physical || outs[1].ID != (envelope.OutPoint{}) || mixed.TxID() != (envelope.TxID{}) || len(outs[1].PkScript) != 0 {
		c.t.Fatal("native M original must have real H:0 change and distinct original P:1")
	}
	inner, err := envelope.Decode(mixed.ProofCarrier(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	frame, err := envelope.Decode(payload, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if inner.Operation != envelope.Transfer || len(inner.Authorization) != 0 || len(inner.Proofs) == 0 ||
		!bytes.Equal(inner.Proofs, frame.Proofs) || !bytes.Equal(inner.Data, body) {
		c.t.Fatal("native M original did not retain the exact proof-bearing common body")
	}
	terms, err := txcore.DecodeTieredTransfer(inner.Data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(terms.Outputs) != 2 || len(terms.Recovery) != 1 {
		c.t.Fatal("native M original does not preserve its output and recovery vector")
	}
	desc := terms.Outputs[1]
	if desc.Tier != txcore.TierAssetHidden || desc.SpendChain != sn || desc.EntryCount != count || desc.Group != 0 ||
		desc.PaymentCommitment != payment || desc.EncryptionKey != recipient.ViewPublicKey {
		c.t.Fatal("native M original does not preserve its exact receiver commitment")
	}
	opened, err := txcore.OpenSemiGroup(view, inner.Data, c.network.Budget.Bytes, desc.Group, receiver.ViewSecret)
	defer func() {
		for i := range opened {
			clear(opened[i].Seed[:])
		}
	}()
	if err != nil || len(opened) != 1 || opened[0].Index != original.Index || opened[0].Seed != seed || len(opened[0].Assets) != count {
		c.t.Fatal("fixture receiver cannot open the exact signed native M output")
	}
	for i, want := range exported {
		if got := opened[0].Assets[i]; got.Name != want.Name || got.Amount == nil || got.Amount.Cmp(want.Amount) != 0 {
			c.t.Fatal("fixture receiver recovered a different business or Gas amount")
		}
	}
	var raw bytes.Buffer
	compactOK(c.t, host.Serialize(&raw))
	if raw.Len() > indexapi.MaxSignedTransactionBytes {
		c.t.Fatal("signed native M original exceeds the native transaction budget")
	}
	checkHeldView()
	return compactBTCNativeMOriginal{instance: c.instance, snapshot: snapshot, universe: universe,
		raw: raw.Bytes(), payload: payload, canonicalBase: canonicalBase, host: h, witness: w, carrier: carrier, previous: ids, change: local, original: original,
		target: targetScript, descriptor: desc, ephemeral: terms.Ephemeral, recovery: terms.Recovery[0], fee: fee, changeGas: changeGas,
		feeSat: feeSat, terms: view}
}
