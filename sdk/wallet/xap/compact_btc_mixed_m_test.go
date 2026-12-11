//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"flag"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	btcwire "github.com/btcsuite/btcd/wire"
	assetcommon "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

var btcMixedMCase = flag.Bool("xap.btc-mixed-m", false, "Run only the live BTC mixed M route")

func TestCompactBTCMixedMRegtest(t *testing.T) {
	if !*btcMixedMCase || !checkETSemiSelection(t) || checkETFullMode(t) {
		t.Skip("requires the owned BTC mixed M runner")
	}
	runETHSNFixture(t, "compact-btc-mixed-m-report.json",
		func(x *ethSNStock, _ ethSNBlock, seed ethSNSeed, proofs etSemiProofs, conversion *txcore.SemiVerifier) map[string]any {
			c := x.owner
			ethSNFund(c)
			c.fundETLocalT(c.etSemiActor(4).addr)
			c.fundETLocalT(c.etSemiActor(5).addr)
			funds, gas := c.fundETGas(4, false)
			seed.gas = gas
			seed.mixedMInput = funds[1]
			seed.mixedMFees = [2]xapsdk.BitcoinFeeInput{funds[2], funds[3]}
			terms := asset.PublicDeployTerms{Ticker: "walletetsemi", Precision: 2, Supply: big.NewInt(125),
				MintAmount: big.NewInt(125), MintChain: c.chain(2), MintMode: txcore.TierAssetHidden}
			deployment := c.etDeployBusiness(funds[0], terms, false)
			return x.runBTCMixedM(seed, proofs, conversion, deployment)
		})
}

// The mixed source pays its own fee from the BTC GAS input. The four
// later spends use independently funded, mature GAS at their destinations.
func (x *ethSNStock) runBTCMixedM(seed ethSNSeed, proofs etSemiProofs, conversion *txcore.SemiVerifier,
	deployment string) map[string]any {
	c := x.owner
	c.t.Helper()
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	c.t.Log("BTC mixed M 2+2: prepare the actual BTC business and GAS inputs")
	chains := []uint32{eth, sn, eth, sn}
	owners := []uint32{4, 12, 5, 13}
	conditions := make([][]byte, len(owners))
	for i, owner := range owners {
		var err error
		if chains[i] == sn {
			conditions[i], err = satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(owner))
		} else {
			conditions[i], err = txcore.EncodeEthereumEOACondition(eth, [20]byte(c.etSemiActor(owner).addr))
		}
		compactOK(c.t, err)
	}
	move := c.convertBTCMixedMInput(seed, proofs, conversion, deployment)
	defer clear(move.opening.Seed[:])
	feeSource, feeR := x.fundBTCMixedTargets(seed.mixedMFees[1], chains, conditions)
	q, v, deploy := c.routeMBTCView(proofs, seed.gas, deployment)
	const owner = 6
	gasDesc := move.checked.Body.Outputs[1]
	h := move.tx.TxHash()
	ids := []envelope.OutPoint{{Hash: h, Index: move.checked.Vouts[0]}, {Hash: h, Index: move.checked.Vouts[1]}}
	previous := [2]txcore.SemiPrevious{
		{ID: ids[0], Context: v.Context, Output: move.checked.Body.Outputs[0]},
		{ID: ids[1], Context: v.Context, Num: 1, Output: gasDesc},
	}
	base := btcwire.NewMsgTx(2)
	var sats int64
	var funding [2]xapsdk.BitcoinFeeInput
	var parentRaw bytes.Buffer
	compactOK(c.t, move.tx.Serialize(&parentRaw))
	for i, id := range ids {
		funding[i] = xapsdk.BitcoinFeeInput{PreviousTransaction: parentRaw.Bytes(), OutputIndex: id.Index}
		sats += move.tx.TxOut[id.Index].Value
		base.AddTxIn(btcwire.NewTxIn(&id, nil, nil))
	}
	base.AddTxOut(btcwire.NewTxOut(sats-compactETFeeSat, gasDesc.PublicCondition))
	fees := nativeMFees{ids[0]: {Tier: txcore.TierAssetHidden, SpendChain: btc, Entries: 1},
		ids[1]: {Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}}
	kinds := []txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}}
	for _, chain := range chains {
		kinds = append(kinds, txcore.TieredFeeRecord{Tier: txcore.TierAssetHidden, SpendChain: chain, Entries: 1})
	}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, btc, v.Height, ids, fees, kinds, new(big.Int))
	compactOK(c.t, err)
	if fee.Cmp(c.etFixtureGas(875)) != 0 || len(move.opening.Assets) != 1 || move.opening.Assets[0].Amount.Cmp(c.etFixtureGas(50)) != 0 {
		c.t.Fatal("BTC mixed M requires the original private 50 GAS basket and its exact 875 GAS fee")
	}
	change := gasDesc.PublicAssets[0]
	change.Amount = new(big.Int).Sub(change.Amount, fee)
	gasDesc.PublicAssets = []txcore.TieredPublicAsset{change}
	body := txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids), Fee: fee,
		ExtraFee: new(big.Int), Outputs: []txcore.TieredTransferOutput{gasDesc}}
	openings := make([]txcore.SemiOpening, len(owners))
	for i, account := range owners {
		key := compactHDIn(c.t, account, v.Context.Universe)
		recipient, err := xapsdk.CompactRecipient(key)
		compactOK(c.t, err)
		payment := [32]byte{}
		if chains[i] == sn {
			payment, err = txcore.BTCSemiPayment(conditions[i])
			compactOK(c.t, err)
		} else {
			payment = txcore.EthereumSemiLocalPayment([20]byte(c.etSemiActor(account).addr))
		}
		body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: chains[i],
			PaymentCommitment: payment, EntryCount: 1, EncryptionKey: recipient.View, Group: uint32(i)})
		entry := move.opening.Assets[0]
		entry.Amount = c.etFixtureGas(int64(11 + i))
		openings[i] = txcore.SemiOpening{Index: uint32(i + 1), Seed: c.etSemiSeedBytes(), Assets: []txcore.SemiEntry{entry}}
		defer clear(openings[i].Seed[:])
	}
	key := compactHDIn(c.t, owner, v.Context.Universe)
	budget := c.network.Budget
	shape := txcore.Shape{Operation: envelope.Transfer, Inputs: []int{1, 1}, Outputs: []int{1, 1, 1, 1, 1}}
	encoded, err := txcore.EncodeSemiTransfer(v, body, shape, budget, key.SenderRecovery, openings)
	compactOK(c.t, err)
	verifier := c.btcMixedMVerifier()
	wallet, err := xapsdk.NewHostWallet(c.root, owner)
	compactOK(c.t, err)
	signed, err := c.client.SignBitcoinMixedSemiExport(c.ctx, q, c.network, wallet, base, v, verifier, encoded,
		[]uint64{1, 0, 0, 0, 0}, funding, previous, move.opening, key.SenderRecovery, compactETFeeSat)
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	host := signed.TxHash().String()
	c.etBroadcast(btc, raw.Bytes(), host)
	originHash := c.mineBTC(host)
	c.t.Logf("BTC mixed M 2+2: source %s confirmed in BTC block %d/%s", host, c.tip(0), originHash)
	c.etBTCDepth()
	c.waitHeads()
	accepted, err := c.client.TransactionStatus(c.ctx, btc, host)
	compactOK(c.t, err)
	if accepted.HostState != "mined" || accepted.Block == nil || accepted.XAPState != "accepted" {
		for _, action := range accepted.Actions {
			c.t.Logf("BTC mixed M source carrier %d is %s (%s)", action.Index, action.State, action.Reason)
		}
		c.t.Fatalf("BTC mixed M source state is %s/%s", accepted.HostState, accepted.XAPState)
	}
	if len(accepted.Actions) != 1 || len(accepted.Actions[0].SUTXOIDs) != len(body.Outputs) ||
		!slices.Equal(accepted.Actions[0].Inputs, etLocalTIDs(ids)) {
		c.t.Fatal("BTC mixed M did not accept the full proved source vector")
	}
	p, err := indexapi.ParseTxID(accepted.Actions[0].TxID)
	compactOK(c.t, err)
	frame, err := xapsdk.BitcoinMixedMRegistration(v.Context, signed, 1, conditions, c.network)
	compactOK(c.t, err)
	var receipt snwire.MsgTx
	compactOK(c.t, receipt.DeserializeBytes(frame.BaseBytes()))
	if len(receipt.TxOut) != 4 || snwire.BTCETHD3Start(receipt.TxOut) != 2 {
		c.t.Fatal("BTC mixed M must produce two actual receipts then two ETH D3 outputs")
	}
	for i, condition := range [][]byte{conditions[0], conditions[2]} {
		chain, payment, err := xwire.ParsePaymentD3Script(receipt.TxOut[i+2].PkScript)
		if err != nil || chain != eth || !bytes.Equal(payment, condition) {
			c.t.Fatalf("BTC mixed M changed the ETH payment at D3 output %d", i+2)
		}
	}
	x.checkMixedAdmission(&receipt, "")
	height, parent := x.tip()
	registration := x.member(height+1, parent, frame.TxID(), frame.BaseBytes())
	child := x.plain(int(registration.height)+1, registration.hash)
	c.t.Logf("BTC mixed M 2+2: R=%s confirmed in SatoshiNet block %d/%s", frame.TxID(), registration.height, registration.hash)
	c.waitHeads()
	for _, observer := range []*compactLive{c, x.coreIndex} {
		observer.waitHeads()
		q := observer.etQuery()
		rate, err := observer.client.FeeRange(observer.ctx, indexapi.FeeRangeRequest{
			Query: q, Chain: btc, From: accepted.Block.Height, To: accepted.Block.Height,
		})
		compactOK(c.t, err)
		r, ok := nativeTD3Page(observer, q, sn, registration.height, registration.hash.String())
		if !ok || r.TotalFee != "0" || rate.Mature != fee.String() || rate.Immature != "0" {
			c.t.Fatal("BTC mixed M must accrue the protocol fee once, in the original BTC block only")
		}
	}
	terms, err := txcore.DecodeTieredTransfer(encoded, budget.Bytes)
	compactOK(c.t, err)
	spends := make([]string, len(owners))
	snSpends := make(map[int]ethSNBlock, 2)
	for i, account := range owners {
		keys := compactHDIn(c.t, account, v.Context.Universe)
		opened, err := txcore.OpenSemiGroup(v, encoded, budget.Bytes, uint32(i), keys.ViewSecret)
		compactOK(c.t, err)
		if len(opened) != 1 || opened[0].Index != uint32(i+1) || len(opened[0].Assets) != 1 ||
			opened[0].Assets[0].Amount.Cmp(openings[i].Assets[0].Amount) != 0 {
			c.t.Fatal("recipient did not recover its own original BTC M output")
		}
		defer clear(opened[0].Seed[:])
		c.t.Logf("BTC mixed M 2+2: spending recovered original output %d on chain %d", i+1, chains[i])
		if chains[i] == sn {
			actual := snwire.OutPoint{Hash: registration.txid, Index: uint32(i / 2)}
			gas := snwire.OutPoint{Hash: feeR.txid, Index: actual.Index}
			parent = child.hash
			if h, tip := x.tip(); h > int(child.height) {
				parent = tip
			}
			block := x.spendBTCMixedMSN(seed, proofs, deploy, actual, gas, receipt.TxOut[actual.Index],
				uint32(i+1), account, opened[0], feeSource, parent)
			snSpends[i], spends[i] = block, block.txid.String()
		} else {
			spends[i] = x.spendBTCMixedMETH(seed, proofs, deployment, terms, p, i, account, opened[0], feeSource)
		}
		c.t.Logf("BTC mixed M 2+2: recipient %d spend confirmed %s", i+1, spends[i])
	}
	x.coreIndex.waitHeads()
	coreView := x.coreIndex.etQuery()
	for i, spend := range spends {
		if chains[i] == sn {
			input := snwire.OutPoint{Hash: registration.txid, Index: uint32(i / 2)}
			gas := snwire.OutPoint{Hash: feeR.txid, Index: input.Index}
			if !mNativeActionAccepted(x.coreIndex, coreView, snSpends[i]) ||
				!nativeTD3InputOnChain(x.coreIndex, coreView, sn, []string{input.String(), gas.String()}, []bool{true, true}) {
				c.t.Fatalf("Core Indexer did not accept native spend %s and debit the exact receipt %s and GAS %s", spend, input, gas)
			}
			continue
		}
		action := x.coreIndex.etAccepted(chains[i], spend)
		input := (envelope.OutPoint{Hash: p, Index: uint32(i + 1)}).String()
		if !slices.Contains(action.Actions[0].Inputs, input) {
			c.t.Fatalf("recipient %d spend did not consume the original output %s", i, input)
		}
	}
	c.t.Logf("BTC mixed M 2+2 PASS: H=%s R=%s actual spends=%v", host, frame.TxID(), spends)
	return map[string]any{"host": host, "registration": frame.TxID().String(), "spends": spends, "fee": fee.String()}
}

func (c *compactLive) btcMixedMVerifier() *txcore.SemiVerifier {
	c.t.Helper()
	relation := txcore.BTCMixedSemiExportLayout(true).Relation()
	for _, profile := range c.manifest.SemiProfiles {
		if profile.Layout.Relation() == relation {
			raw, err := os.ReadFile(filepath.Join(c.dir, "compact-params", relation+".bin"))
			compactOK(c.t, err)
			v, err := txcore.LoadSemiDevelopment(profile.Layout, c.network.Budget, raw, profile.Digest)
			compactOK(c.t, err)
			return v
		}
	}
	c.t.Fatal("missing configured BTC mixed M proof relation")
	return nil
}

func (c *compactLive) convertBTCMixedMInput(seed ethSNSeed, proofs etSemiProofs, conversion *txcore.SemiVerifier,
	deployment string) ethSNMBTCMove {
	c.t.Helper()
	const owner = 6
	btc := c.chain(0)
	funding := []xapsdk.BitcoinFeeInput{seed.mixedMInput, seed.mixedMFees[0]}
	base, first, firstID := c.etFundedBase(funding[0])
	_, second, secondID := c.etFundedBase(funding[1])
	ids := []envelope.OutPoint{firstID, secondID}
	base.AddTxIn(btcwire.NewTxIn(&secondID, nil, nil))
	q, v, _ := c.routeMBTCView(proofs, seed.gas, deployment)
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, q, c.network, base, funding, ids, c.signer)
	compactOK(c.t, err)
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(owner))
	compactOK(c.t, err)
	base.TxOut[0].PkScript = lock
	base.AddTxOut(btcwire.NewTxOut(second.TxOut[secondID.Index].Value, lock))
	fees := nativeMFees{firstID: {Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1},
		secondID: {Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}}
	kinds := []txcore.TieredFeeRecord{{Tier: txcore.TierAssetHidden, SpendChain: btc, Entries: 1},
		{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, btc, v.Height, ids, fees, kinds, new(big.Int))
	compactOK(c.t, err)
	amount := c.etFixtureGas(50)
	change := facts.Previous[0].Output.PublicAssets[0]
	change.Amount = new(big.Int).Add(change.Amount, facts.Previous[1].Output.PublicAssets[0].Amount)
	change.Amount.Sub(change.Amount, new(big.Int).Add(amount, fee))
	if change.Amount.Cmp(c.etFixtureGas(875)) <= 0 {
		c.t.Fatal("BTC local T to M must preserve enough transparent change for the export fee")
	}
	keys := compactHDIn(c.t, owner, v.Context.Universe)
	sender := compactHDIn(c.t, 3, v.Context.Universe)
	recipient, err := xapsdk.CompactRecipient(keys)
	compactOK(c.t, err)
	payment, err := txcore.BTCSemiPayment(lock)
	compactOK(c.t, err)
	body := txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids), Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierAssetHidden, SpendChain: btc, PaymentCommitment: payment, EncryptionKey: recipient.View},
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{change}},
		}}
	opening := txcore.SemiOpening{Seed: c.etSemiSeedBytes(), Assets: []txcore.SemiEntry{{
		Name: assetcommon.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: "gas"}, Amount: amount}}}
	defer clear(opening.Seed[:])
	budget := c.network.Budget
	shape := txcore.Shape{Operation: envelope.Transfer, Inputs: []int{1, 1}, Outputs: []int{1, 1}}
	data, err := txcore.EncodeSemiTransfer(v, body, shape, budget, sender.SenderRecovery, []txcore.SemiOpening{opening})
	compactOK(c.t, err)
	vouts := []uint32{0, 1}
	unsigned, err := txcore.PackBTCTransfer(data, vouts, nil, budget.Bytes)
	compactOK(c.t, err)
	proved, err := conversion.AttachProof(v, facts.Previous, unsigned, nil, sender.SenderRecovery)
	compactOK(c.t, err)
	carrier, err := envelope.Decode(proved, budget.Bytes)
	compactOK(c.t, err)
	draft, err := xapsdk.BuildRegtestBitcoinTransfer(base, v.Context, data, vouts, carrier.Proofs, budget.Bytes)
	compactOK(c.t, err)
	packet, err := psbt.NewFromUnsignedTx(draft)
	compactOK(c.t, err)
	packet.Inputs[0].NonWitnessUtxo, packet.Inputs[0].WitnessUtxo = first, first.TxOut[firstID.Index]
	packet.Inputs[1].NonWitnessUtxo, packet.Inputs[1].WitnessUtxo = second, second.TxOut[secondID.Index]
	signed, err := c.signer.SignBitcoinPSBT(packet)
	compactOK(c.t, err)
	compactOK(c.t, psbt.MaybeFinalizeAll(signed))
	tx, err := psbt.Extract(signed)
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	host := tx.TxHash().String()
	c.etBroadcast(btc, raw.Bytes(), host)
	c.mineBTC(host)
	c.etBTCDepth()
	c.waitHeads()
	result := c.etAccepted(btc, host)
	checked, err := txcore.ReadBTCTransfer(tx, 2, v.Context, budget.Bytes)
	compactOK(c.t, err)
	if !slices.Equal(result.Actions[0].Inputs, etLocalTIDs(ids)) || !bytes.Equal(checked.Payload, proved) {
		c.t.Fatal("BTC local T to M did not consume both exact fixed GAS predecessors")
	}
	opened, err := txcore.OpenSemiGroup(v, checked.BodyBytes, budget.Bytes, 0, keys.ViewSecret)
	compactOK(c.t, err)
	if len(opened) != 1 || len(opened[0].Assets) != 1 || opened[0].Assets[0].Amount.Cmp(amount) != 0 {
		c.t.Fatal("BTC local T to M recipient could not recover the exact private basket")
	}
	c.t.Logf("BTC mixed M 2+2: mature BTC-born M predecessor %s", host)
	return ethSNMBTCMove{tx: tx, checked: checked, opening: opened[0]}
}

func (x *ethSNStock) fundBTCMixedTargets(fund xapsdk.BitcoinFeeInput, chains []uint32,
	conditions [][]byte) (txcore.BTCMixedTransparentSource, ethSNBlock) {
	return x.fundBTCMixedTargetsAmt(fund, chains, conditions, 200)
}

func (x *ethSNStock) fundBTCMixedTargetsAmt(fund xapsdk.BitcoinFeeInput, chains []uint32,
	conditions [][]byte, units int64) (txcore.BTCMixedTransparentSource, ethSNBlock) {
	c := x.owner
	c.t.Helper()
	base, _, id := c.etFundedBase(fund)
	q := c.etQuery()
	funding := []xapsdk.BitcoinFeeInput{fund}
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, q, c.network, base, funding, []envelope.OutPoint{id}, c.signer)
	compactOK(c.t, err)
	v := facts.TermsView
	in := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: c.chain(0), Entries: 1}
	outs := []txcore.TieredFeeRecord{in}
	for _, chain := range chains {
		outs = append(outs, txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: chain, Entries: 1})
	}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, c.chain(0), v.Height, []envelope.OutPoint{id}, etLocalTFeeInputs{id: in}, outs, new(big.Int))
	compactOK(c.t, err)
	change := facts.Previous[0].Output.PublicAssets[0]
	value := c.etFixtureGas(units)
	change.Amount = new(big.Int).Sub(change.Amount, fee)
	change.Amount.Sub(change.Amount, new(big.Int).Mul(value, big.NewInt(int64(len(chains)))))
	body := txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs([]envelope.OutPoint{id}), Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: c.chain(0),
			PublicCondition: base.TxOut[0].PkScript, PublicAssets: []txcore.TieredPublicAsset{change}}}}
	for i, chain := range chains {
		gas := change
		gas.Amount = value
		body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: chain,
			PublicCondition: conditions[i], PublicAssets: []txcore.TieredPublicAsset{gas}})
	}
	routes := make([]uint64, len(body.Outputs))
	routes[0] = 1
	host, source, err := c.client.SignBitcoinGasExport(c.ctx, q, c.network, c.signer, base, body, routes, funding, compactETFeeSat)
	compactOK(c.t, err)
	c.mineNativeM2Tx(host, *q.ExpectedView)
	anchor, err := xapsdk.BitcoinSatoshiNetAnchor(source, c.network.Budget.Bytes)
	compactOK(c.t, err)
	h, tip := x.tip()
	r := x.member(h+1, tip, anchor.TxID(), anchor.BaseBytes())
	x.plain(int(r.height)+1, r.hash)
	c.etBTCDepth()
	c.waitHeads()
	return source, r
}

func (x *ethSNStock) spendBTCMixedMSN(seed ethSNSeed, proofs etSemiProofs, deploy xapsdk.BTCPublicDeploymentSnapshot,
	id, gasID snwire.OutPoint, prev *snwire.TxOut, num, account uint32, opened txcore.SemiOpening,
	fees txcore.BTCMixedTransparentSource, parent snhash.Hash) ethSNBlock {
	c := x.owner
	c.t.Helper()
	q := c.etQuery()
	gasOut, err := c.client.AnchorOutput(c.ctx, q, c.chain(0), fees.HostTxID.String(), gasID)
	compactOK(c.t, err)
	v := etD3GasView(c, q, c.chain(1), seed.gas, c.network.Policy.Precision())
	before, tip := x.tip()
	if tip != parent {
		c.t.Fatal("SatoshiNet mixed M spend lost its candidate parent")
	}
	v.Height = uint64(before) + 1
	v.NativeAssets[deploy.Terms.Ticker] = txcore.Asset{Precision: deploy.Terms.Precision}
	v.NativeDeployments[deploy.Terms.Ticker] = txcore.NativeDeployment{HostChain: deploy.Origin.Chain, HostTxID: deploy.Origin.HostTxID}
	birth := envelope.Context{Universe: v.Context.Universe, Chain: c.chain(0)}
	private, err := txcore.NativeSemiPrevious(envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}, birth, num,
		v.Context.Chain, c.network.Slots, prev, c.network.Budget.Bytes)
	compactOK(c.t, err)
	gas := txcore.SemiPrevious{ID: envelope.OutPoint{Hash: envelope.TxID(gasID.Hash), Index: gasID.Index}, Context: v.Context, Num: gasID.Index,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: gasOut.PkScript,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: v.Policy.Gas.Precision, Amount: gasOut.Assets[0].Amount.Value}}}}
	keys := compactHDIn(c.t, account, v.Context.Universe)
	receiver, err := xapsdk.CompactRecipient(keys)
	compactOK(c.t, err)
	next := txcore.SemiOpening{Seed: c.etSemiSeedBytes(), Assets: opened.Assets}
	defer clear(next.Seed[:])
	draft, proof, err := xapsdk.PrepareNativeSemiTransfer(v, c.network.Slots, proofs.move, private, gas,
		prev.PkScript, prev.PkScript, receiver.View, keys.SenderRecovery, opened, next)
	compactOK(c.t, err)
	gasFact := snscript.NativeXAPRegisteredAsset{Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2},
		HostTxID: v.NativeDeployments["gas"].HostTxID}, Precision: v.Policy.Gas.Precision}
	prevs := map[snwire.OutPoint]snscript.NativeXAPPrevout{id: {Output: prev}, gasID: {Output: gasOut,
		Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{gasOut.Assets[0].Name: gasFact}}}
	wallet, err := xapsdk.NewHostWallet(c.root, account)
	compactOK(c.t, err)
	slot, err := xwire.ResolveChainSlot(c.network.Slots, v.Context.Chain)
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	full, err := wallet.SignNativeXAPSemi(draft, ctx, prevs, snscript.SigHashDefault, proof,
		min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes), slot)
	compactOK(c.t, err)
	var tx snwire.MsgTx
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	if len(tx.TxIn) != 2 || tx.TxIn[0].PreviousOutPoint != id || tx.TxIn[1].PreviousOutPoint != gasID {
		c.t.Fatal("the signed SatoshiNet M spend changed its actual receipt or GAS input")
	}
	c.etBroadcast(c.chain(1), full.FullBytes(), full.TxID().String())
	mined := x.mine(&tx, before, tip)
	statement, err := txcore.PrepareNativeSemiStatement(v, []*txcore.SemiPrevious{&private, &gas}, full.BaseBytes(), c.network.Slots, c.network.Budget)
	compactOK(c.t, err)
	received, err := statement.OpenNativeSemiGroup(v, 0, keys.ViewSecret)
	compactOK(c.t, err)
	if len(received) != 1 || received[0].Index != 0 || !equalBasket(received[0].Assets, opened.Assets) {
		c.t.Fatal("the SatoshiNet M recipient did not recover the original business asset and quantity after respend")
	}
	clear(received[0].Seed[:])
	return mined
}

func (x *ethSNStock) spendBTCMixedMETH(seed ethSNSeed, proofs etSemiProofs, deployment string, terms txcore.TieredTransfer,
	p envelope.TxID, i int, account uint32, opened txcore.SemiOpening, fees txcore.BTCMixedTransparentSource) string {
	c := x.owner
	c.t.Helper()
	a := c.etSemiActor(account)
	nextAccount := uint32(4)
	if account == nextAccount {
		nextAccount = 5
	}
	b := c.etSemiActor(nextAccount)
	status, v := c.routeMSnapshot(proofs, c.etQuery(), seed.gas, deployment)
	id := envelope.OutPoint{Hash: p, Index: uint32(i + 1)}
	gas := fees.Outputs[i+1]
	inputs := []txcore.EthereumSemiLocalInput{
		{SemiPrevious: txcore.SemiPrevious{ID: id, Context: terms.Context, Num: id.Index, Output: terms.Outputs[i+1]}},
		{SemiPrevious: txcore.SemiPrevious{ID: gas.ID, Context: terms.Context, Num: gas.ID.Index, Output: gas.Descriptor},
			Deployments: []txcore.NativeDeployment{v.NativeDeployments["gas"]}},
	}
	pay := c.etSemiPlan(v, a.addr, inputs, envelope.Transfer)
	keys := compactHDIn(c.t, account, v.Context.Universe)
	receiver, err := xapsdk.CompactRecipient(compactHDIn(c.t, nextAccount, v.Context.Universe))
	compactOK(c.t, err)
	next := txcore.SemiOpening{Seed: c.etSemiSeedBytes(), Assets: opened.Assets}
	defer clear(next.Seed[:])
	data, err := proofs.move.BuildEthereumSemiLocalTransfer(v, pay, inputs, [20]byte(a.addr), [20]byte(b.addr), receiver.View,
		opened, next, keys.SenderRecovery)
	compactOK(c.t, err)
	result := c.postETSemi(proofs, status, v, a, b.addr, pay, txcore.EthereumSemiLocalMove, data, receiver.View)
	c.readETSemi(proofs, result, seed.gas)
	return result.host
}
