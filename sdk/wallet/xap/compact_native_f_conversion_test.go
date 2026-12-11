//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"strings"

	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type nativeConversionStep struct {
	direction       string
	block           ethSNBlock
	id              envelope.OutPoint
	fee             *big.Int
	spent           bool
	aux, extraInput envelope.OutPoint
}

const nativeMToTReceiver = 32

func (x *ethSNStock) finishNativeConversion(v txcore.View, parent ethSNBlock, birth envelope.OutPoint, previous *snwire.TxOut,
	owner *xapsdk.PersonalKeys, opening txcore.FullNativeOpening, viaM, negatives bool, mixed *nativeMixedFuel) []nativeConversionStep {
	c := x.owner
	c.t.Helper()
	lock, err := snwire.ExtractNativeXAPFullLock(previous.PkScript)
	compactOK(c.t, err)
	source := txcore.NativeFSource{ID: birth, Commitment: lock, Rho: opening.Rho, Entries: len(opening.Assets)}
	if mixed != nil {
		return x.finishNativeMixed(v, parent, source, previous, opening, owner, *mixed)
	}
	v.Height = parent.height + 1
	const receiver = 31
	recipient := compactHDIn(c.t, receiver, v.Context.Universe)
	pay, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(receiver))
	compactOK(c.t, err)
	kind, direction, wantFee := txcore.SatoshiNetLocalFToT, "F→T", int64(105)
	var toView, seed [32]byte
	if viaM {
		kind, direction, wantFee = txcore.SatoshiNetLocalFToM, "F→M", 110
		to, err := xapsdk.CompactRecipient(recipient)
		compactOK(c.t, err)
		toView, seed = to.View, etFullSeed(c.t)
		defer clear(seed[:])
	}
	full, fee, err := xapsdk.BuildNativeFConversion(v, c.network.Slots, c.ethFull.NativeFConversion(kind),
		source, previous, opening, owner, pay, toView, seed)
	compactOK(c.t, err)
	if fee.Cmp(c.etFixtureGas(wantFee)) != 0 {
		c.t.Fatal("incorrect F conversion tariff", direction, fee)
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	if negatives {
		for i := 0; i < 2; i++ {
			stacks, proof := full.InputWitnesses(), full.ProofBytes()
			if i == 0 {
				stacks[0][0][31] ^= 1
			} else {
				clear(proof)
			}
			bad, err := snwire.EncodeNativeXAPSemiSpendFull(full.BaseBytes(), stacks, proof, ctx, snwire.TxVersion, c.network.Budget.Bytes)
			compactOK(c.t, err)
			if bad.TxID() != full.TxID() || bad.WitnessID() == full.WitnessID() {
				c.t.Fatal("F conversion mutation did not isolate the witness")
			}
			for _, node := range []*nativeMNode{x.boot, x.core} {
				var accepted string
				failure := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction", []any{hex.EncodeToString(bad.FullBytes())}, false, &accepted)
				if failure == nil || accepted != "" ||
					!strings.Contains(failure.Message, "native F conversion proof") && !strings.Contains(failure.Message, "invalid proof bytes") {
					c.t.Fatal("F conversion rejection did not reach proof validation", direction, i, failure)
				}
			}
		}
		c.t.Logf("XAP_NATIVE_F_CONVERT_REJECT direction=%s both nodes rejected the wrong tag and proof", direction)
	}
	first, mined, child := x.mineNativeConversion(v, parent, full, fee, direction, birth, 0)
	if !bytes.Equal(mined.PkScript, pay) {
		c.t.Fatal("conversion did not pay the intended P2TR script")
	}
	if !viaM {
		checkNativeVisibleBasket(c, mined, opening.Assets, fee)
		return []nativeConversionStep{first}
	}
	received, err := txcore.OpenNativeFToM(v, full.BaseBytes(), c.network.Slots, c.network.Budget, recipient.ViewSecret)
	compactOK(c.t, err)
	defer clear(received.Seed[:])
	if _, err := txcore.OpenNativeFToM(v, full.BaseBytes(), c.network.Slots, c.network.Budget, owner.ViewSecret); err == nil {
		c.t.Fatal("unrelated F account recovered the M receipt")
	}
	if len(received.Assets) != len(opening.Assets) {
		c.t.Fatal("F-to-M changed the basket width")
	}
	for i, a := range received.Assets {
		want := new(big.Int).Set(opening.Assets[i].Amount)
		if a.Name.Ticker == "gas" {
			want.Sub(want, fee)
		}
		if a.Name != opening.Assets[i].Name || a.Amount.Cmp(want) != 0 {
			c.t.Fatal("F-to-M recovery changed the basket")
		}
	}
	second := x.spendNativeMReceipt(v, child, first.id, mined, received, receiver)
	first.spent = true
	return []nativeConversionStep{first, second}
}

func (x *ethSNStock) spendNativeMReceipt(v txcore.View, parent ethSNBlock, id envelope.OutPoint,
	mined *snwire.TxOut, received txcore.SemiOpening, receiver uint32) nativeConversionStep {
	c := x.owner
	c.t.Helper()
	v.Height = parent.height + 1
	m, err := txcore.NativeSemiPrevious(id, v.Context, id.Index, v.Context.Chain, c.network.Slots, mined, c.network.Budget.Bytes)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, receiver)
	compactOK(c.t, err)
	tLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(nativeMToTReceiver))
	compactOK(c.t, err)
	toT, mFee, err := wallet.BuildNativeMToT(v, c.network.Slots, c.nativeMToT, m, mined, received, tLock)
	compactOK(c.t, err)
	if mFee.Cmp(c.etFixtureGas(25)) != 0 {
		c.t.Fatal("incorrect M-to-T tariff", mFee)
	}
	second, out, _ := x.mineNativeConversion(v, parent, toT, mFee, "M→T", id, 0)
	basket := make([]txcore.FullNativeAsset, len(received.Assets))
	for i, a := range received.Assets {
		basket[i] = txcore.FullNativeAsset{Name: a.Name, Amount: a.Amount, Precision: v.NativeAssets[a.Name.Ticker].Precision}
	}
	checkNativeVisibleBasket(c, out, basket, mFee)
	if !bytes.Equal(out.PkScript, tLock) {
		c.t.Fatal("M-to-T did not pay the intended T recipient")
	}
	return second
}

func checkNativeVisibleBasket(c *compactLive, out *snwire.TxOut, source []txcore.FullNativeAsset, fee *big.Int) {
	c.t.Helper()
	if out.SAssets != nil || len(out.Assets) != len(source) {
		c.t.Fatal("missing transparent conversion basket")
	}
	for i, a := range out.Assets {
		want := new(big.Int).Set(source[i].Amount)
		if a.Name.Ticker == "gas" {
			want.Sub(want, fee)
		}
		if a.Name != source[i].Name || a.Amount.Precision != int(source[i].Precision) || a.Amount.Value.Cmp(want) != 0 {
			c.t.Fatal("transparent conversion changed asset identity, precision or balance")
		}
	}
}

func (x *ethSNStock) mineNativeConversion(v txcore.View, parent ethSNBlock, full *snwire.NativeXAPSemiSpendFull,
	fee *big.Int, direction string, source envelope.OutPoint, n uint32) (nativeConversionStep, *snwire.TxOut, ethSNBlock) {
	c := x.owner
	c.t.Helper()
	var tx snwire.MsgTx
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	found := false
	for i, in := range tx.TxIn {
		if !bytes.Equal(full.InputWitnesses()[i][0], in.Witness[0]) {
			c.t.Fatal("conversion did not preserve its actual witness")
		}
		found = found || (envelope.OutPoint{Hash: envelope.TxID(in.PreviousOutPoint.Hash), Index: in.PreviousOutPoint.Index}) == source
	}
	if !found {
		c.t.Fatal("conversion did not spend the accepted predecessor")
	}
	c.etBroadcast(v.Context.Chain, full.FullBytes(), full.TxID().String())
	b := x.mine(&tx, int(parent.height), parent.hash)
	x.checkConversionFee(b, fee)
	child := x.plain(int(b.height+1), b.hash)
	id := envelope.OutPoint{Hash: envelope.TxID(b.txid), Index: n}
	x.waitConversionInputs(child, id.String())
	_, block, _ := nativeMSNBlock(c.t, x.boot, int(b.height), b.hash.String())
	c.t.Logf("XAP_NATIVE_CONVERSION direction=%s input=%s output=%s height=%d fee=%s", direction, source, id, b.height, fee)
	return nativeConversionStep{direction: direction, block: b, id: id, fee: fee}, block.Transactions[b.index].TxOut[n], child
}

type nativeMixedFuel struct {
	id  snwire.OutPoint
	out *snwire.TxOut
}

func (x *ethSNStock) splitNativeMixedFuel(seed ethSNSeed, route assetRoute, parent ethSNBlock,
	previous *snwire.TxOut) (ethSNBlock, ethSNBlock, *snwire.TxOut, nativeMixedFuel) {
	c := x.owner
	c.t.Helper()
	v := etD3GasView(c, c.etQuery(), c.chain(1), seed.gas, c.network.Policy.Precision())
	ticker := route.deploy.Terms.Ticker
	v.NativeDeployments[ticker] = route.deploy.Host
	v.NativeAssets[ticker] = txcore.Asset{Precision: route.deploy.Terms.Precision}
	id := snwire.OutPoint{Hash: route.reg.txid}
	basket := previous.Assets.Clone()
	fuelAssets := previous.Assets.Clone()[:1]
	fuelAssets[0].Amount.Value = c.etFixtureGas(300)
	fuel := snwire.NewTxOut(0, fuelAssets, previous.PkScript)
	fee := c.etFixtureGas(20)
	basket[0].Amount.Value.Sub(basket[0].Amount.Value, new(big.Int).Add(fuel.Assets[0].Amount.Value, fee))
	out := snwire.NewTxOut(0, basket, previous.PkScript)
	birth, child := x.mineNativePublic(v, parent, id, previous, []*snwire.TxOut{out, fuel}, routeTReceiver, fee)
	return birth, child, out, nativeMixedFuel{id: snwire.OutPoint{Hash: birth.txid, Index: 1}, out: fuel}
}

func (x *ethSNStock) mineNativePublic(v txcore.View, parent ethSNBlock, id snwire.OutPoint, previous *snwire.TxOut,
	outputs []*snwire.TxOut, owner uint32, fee *big.Int) (ethSNBlock, ethSNBlock) {
	c := x.owner
	c.t.Helper()
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	facts := nativeSemiPrevout(v, previous)
	gas := facts.Assets[snwire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}]
	prev := map[snwire.OutPoint]snscript.NativeXAPPrevout{id: facts}
	x.waitConversionInputs(parent, (envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}).String())
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	base, err := xapsdk.PrepareNativeTransfer(ctx, parent.height+1, []*snwire.TxIn{snwire.NewTxIn(&id, nil, nil)},
		outputs, prev, &gas, fee, new(big.Int), 0, limit)
	compactOK(c.t, err)
	w, err := xapsdk.NewHostWallet(c.root, owner)
	compactOK(c.t, err)
	full, err := w.SignNativeXAPTransparent(base, ctx, prev, snscript.SigHashDefault, limit)
	compactOK(c.t, err)
	var tx snwire.MsgTx
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	c.etBroadcast(v.Context.Chain, full.FullBytes(), full.TxID().String())
	birth := x.mine(&tx, int(parent.height), parent.hash)
	x.checkConversionFee(birth, fee)
	return birth, x.plain(int(birth.height)+1, birth.hash)
}

func (x *ethSNStock) finishNativeMixed(v txcore.View, parent ethSNBlock, source txcore.NativeFSource,
	previous *snwire.TxOut, opening txcore.FullNativeOpening, owner *xapsdk.PersonalKeys,
	fuel nativeMixedFuel) []nativeConversionStep {
	c := x.owner
	c.t.Helper()
	v.Height = parent.height + 1
	const recipientIndex = 31
	const changeIndex = 32
	recipient := compactHDIn(c.t, recipientIndex, v.Context.Universe)
	to, err := xapsdk.CompactRecipient(recipient)
	compactOK(c.t, err)
	payLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(recipientIndex))
	compactOK(c.t, err)
	changeLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(changeIndex))
	compactOK(c.t, err)
	receiver := txcore.SemiOpening{Index: 1, Seed: etFullSeed(c.t)}
	defer clear(receiver.Seed[:])
	wantFee := c.etFixtureGas(125)
	change := make(snwire.TxAssets, len(opening.Assets))
	for i, a := range opening.Assets {
		left := new(big.Int).Set(a.Amount)
		paid := big.NewInt(100)
		if a.Name.Ticker == "gas" {
			paid = c.etFixtureGas(100)
			left.Add(left, fuel.out.Assets[0].Amount.Value)
			left.Sub(left, wantFee)
		}
		left.Sub(left, paid)
		receiver.Assets = append(receiver.Assets, txcore.SemiEntry{Name: a.Name, Amount: paid})
		change[i].Name = a.Name
		change[i].Amount.Value, change[i].Amount.Precision = left, int(a.Precision)
	}
	tChange := snwire.NewTxOut(0, change, changeLock)
	wallet, err := xapsdk.NewHostWallet(c.root, routeTReceiver)
	compactOK(c.t, err)
	id := snwire.OutPoint{Index: source.ID.Index}
	copy(id.Hash[:], source.ID.Hash[:])
	prev := map[snwire.OutPoint]snscript.NativeXAPPrevout{id: {Output: previous}, fuel.id: nativeSemiPrevout(v, fuel.out)}
	fuelID := envelope.OutPoint{Hash: envelope.TxID(fuel.id.Hash), Index: fuel.id.Index}
	x.waitConversionInputs(parent, source.ID.String(), fuelID.String())
	prover := c.ethFull.NativeFConversion(txcore.SatoshiNetLocalFTToMT)
	payment := xapsdk.NativeSemiRecipient{PkScript: payLock, View: to.View, Opening: receiver}
	reverse, _, err := wallet.BuildNativeFMixed(v, c.network.Slots, prover, source, prev,
		[2]snwire.OutPoint{id, fuel.id}, opening, owner, payment, tChange)
	compactOK(c.t, err)
	if len(reverse.InputWitnesses()[0][0]) != 32 || len(reverse.InputWitnesses()[1][0]) != 64 {
		c.t.Fatal("mixed conversion moved an authorization to the wrong vin")
	}
	full, fee, err := wallet.BuildNativeFMixed(v, c.network.Slots, prover, source, prev,
		[2]snwire.OutPoint{fuel.id, id}, opening, owner, payment, tChange)
	compactOK(c.t, err)
	if fee.Cmp(wantFee) != 0 || reverse.TxID() == full.TxID() ||
		len(full.InputWitnesses()[0][0]) != 64 || len(full.InputWitnesses()[1][0]) != 32 {
		c.t.Fatal("mixed conversion lost its actual order or quoted the wrong tariff")
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	stacks := full.InputWitnesses()
	stacks[0][0][63] ^= 1
	bad, err := snwire.EncodeNativeXAPSemiSpendFull(full.BaseBytes(), stacks, full.ProofBytes(), ctx, snwire.TxVersion, c.network.Budget.Bytes)
	compactOK(c.t, err)
	for _, node := range []*nativeMNode{x.boot, x.core} {
		var accepted string
		failure := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction", []any{hex.EncodeToString(bad.FullBytes())}, false, &accepted)
		if failure == nil || accepted != "" || !strings.Contains(failure.Message, "native F conversion input 0") {
			c.t.Fatal("mixed conversion rejection did not reach the T signature", failure)
		}
	}
	c.t.Log("XAP_NATIVE_F_MIXED_REJECT both nodes rejected the wrong T signature")
	first, mined, child := x.mineNativeConversion(v, parent, full, fee, "T+F→T+M", source.ID, 1)
	first.spent, first.aux, first.extraInput = true, envelope.OutPoint{Hash: first.id.Hash}, fuelID
	received, err := txcore.OpenNativeFToM(v, full.BaseBytes(), c.network.Slots, c.network.Budget, recipient.ViewSecret)
	compactOK(c.t, err)
	defer clear(received.Seed[:])
	if received.Index != 1 || len(received.Assets) != len(receiver.Assets) || !bytes.Equal(mined.PkScript, payLock) {
		c.t.Fatal("mixed conversion lost the actual M payment output")
	}
	for i, a := range received.Assets {
		if a.Name != receiver.Assets[i].Name || a.Amount.Cmp(receiver.Assets[i].Amount) != 0 {
			c.t.Fatal("mixed conversion changed the recovered M allocation")
		}
	}
	_, block, _ := nativeMSNBlock(c.t, x.boot, int(first.block.height), first.block.hash.String())
	actualChange := block.Transactions[first.block.index].TxOut[0]
	if actualChange.SAssets != nil || !bytes.Equal(actualChange.PkScript, tChange.PkScript) || len(actualChange.Assets) != len(change) {
		c.t.Fatal("mixed conversion lost the actual T change output")
	}
	for i, a := range actualChange.Assets {
		if a.Name != change[i].Name || a.Amount.Precision != change[i].Amount.Precision || a.Amount.Value.Cmp(change[i].Amount.Value) != 0 {
			c.t.Fatal("mixed conversion changed the public allocation")
		}
	}
	second := x.spendNativeMReceipt(v, child, first.id, mined, received, recipientIndex)
	tip, hash := x.tip()
	changeFee := c.etFixtureGas(15)
	respend := actualChange.Assets.Clone()
	respend[0].Amount.Value.Sub(respend[0].Amount.Value, changeFee)
	tID := snwire.OutPoint{Hash: first.block.txid}
	last, mature := x.mineNativePublic(v, ethSNBlock{height: uint64(tip), hash: hash}, tID, actualChange,
		[]*snwire.TxOut{snwire.NewTxOut(0, respend, payLock)}, changeIndex, changeFee)
	lastID := envelope.OutPoint{Hash: envelope.TxID(last.txid)}
	x.waitConversionInputs(mature, lastID.String())
	c.t.Logf("XAP_NATIVE_F_MIXED_CHANGE input=%s output=%s height=%d fee=%s", first.aux, lastID, last.height, changeFee)
	return []nativeConversionStep{first, second, {direction: "T→T change spend", block: last, id: lastID, fee: changeFee}}
}
