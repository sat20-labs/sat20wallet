//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"slices"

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

type nativeTToMInputs struct {
	ids    [2]envelope.OutPoint
	cut    indexapi.TransactionBlock
	deploy txcore.BTCPublicMintDeployment
	slot   uint32
}

func (x *ethSNStock) fundNativeTToM(seed ethSNSeed) nativeTToMInputs {
	c := x.owner
	c.t.Helper()
	c.waitHeads()
	height, head := x.tip()
	route, parent, prev := x.receiveBusinessT(seed, ethSNBlock{height: uint64(height), hash: head}, seed.convertGas)
	before := snwire.OutPoint{Hash: route.reg.txid}
	chain := c.chain(1)
	v := etD3GasView(c, c.etQuery(), chain, seed.gas, c.network.Policy.Precision())
	basket := prev.Assets.Clone()
	if len(basket) != 2 || basket[0].Name.Ticker != "gas" || basket[1].Name.Ticker != route.deploy.Terms.Ticker {
		c.t.Fatal("native conversion needs the registered transparent business asset and GAS")
	}
	gasFact := snscript.NativeXAPRegisteredAsset{
		Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: v.NativeDeployments["gas"].HostTxID},
		Precision:  v.Policy.Gas.Precision,
	}
	businessFact := snscript.NativeXAPRegisteredAsset{
		Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: route.deploy.Host.HostTxID},
		Precision:  route.deploy.Terms.Precision,
	}
	previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{before: {Output: prev,
		Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{basket[0].Name: gasFact, basket[1].Name: businessFact}}}
	birth := envelope.OutPoint{Hash: envelope.TxID(before.Hash), Index: before.Index}
	in := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: chain, Entries: 2}
	out := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: chain, Entries: 1}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, chain, parent.height+1, []envelope.OutPoint{birth},
		nativeMFees{birth: in}, []txcore.TieredFeeRecord{out, out}, new(big.Int))
	compactOK(c.t, err)
	basket[0].Amount.Value = new(big.Int).Sub(basket[0].Amount.Value, fee)
	if basket[0].Amount.Value.Cmp(c.etFixtureGas(35)) <= 0 {
		c.t.Fatal("native conversion GAS input cannot cover the following T-to-M fee")
	}
	outputs := []*snwire.TxOut{
		snwire.NewTxOut(0, basket[1:], prev.PkScript),
		snwire.NewTxOut(0, basket[:1], prev.PkScript),
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	max := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	draft, err := xapsdk.PrepareNativeTransfer(ctx, parent.height+1, []*snwire.TxIn{snwire.NewTxIn(&before, nil, nil)},
		outputs, previous, &gasFact, fee, new(big.Int), 0, max)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, routeTReceiver)
	compactOK(c.t, err)
	full, err := wallet.SignNativeXAPTransparent(draft, ctx, previous, snscript.SigHashDefault, max)
	compactOK(c.t, err)
	tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, max)
	compactOK(c.t, err)
	c.etBroadcast(chain, full.FullBytes(), full.TxID().String())
	block := x.mine(tx, int(parent.height), parent.hash)
	for _, node := range []*nativeMNode{x.boot, x.core} {
		_, confirmed, _ := nativeMSNBlock(c.t, node, int(block.height), block.hash.String())
		c.checkNativeFeePayout(confirmed, int32(block.height), 0, fee)
	}
	x.plain(int(block.height+1), block.hash)
	return nativeTToMInputs{
		ids:    [2]envelope.OutPoint{{Hash: envelope.TxID(block.txid)}, {Hash: envelope.TxID(block.txid), Index: 1}},
		cut:    indexapi.TransactionBlock{Height: block.height, Hash: block.hash.String()},
		deploy: route.deploy,
		slot:   block.index,
	}
}

type nativeMCreation struct {
	view         txcore.View
	block, child ethSNBlock
	tx           *snwire.MsgTx
	owner        *xapsdk.PersonalKeys
	opening      txcore.SemiOpening
	fee          *big.Int
}

func (x *ethSNStock) createNativeM(in nativeTToMInputs, gasRef asset.Ref, prover *txcore.SemiVerifier,
	receiverSub uint32, negatives bool) nativeMCreation {
	c := x.owner
	chain := c.chain(1)
	var v txcore.View
	c.boundaryWait(func() bool {
		var err error
		v, err = etD3GasViewAt(c, c.etQuery(), chain, gasRef, c.network.Policy.Precision())
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	ticker := in.deploy.Terms.Ticker
	v.NativeDeployments[ticker] = in.deploy.Host
	v.NativeAssets[ticker] = txcore.Asset{Precision: in.deploy.Terms.Precision}
	_, mined, _ := nativeMSNBlock(c.t, x.boot, int(in.cut.Height), in.cut.Hash)
	if in.slot == 0 || int(in.slot) >= len(mined.Transactions) {
		c.t.Fatal("missing actual conversion funding transaction in its verified block")
	}
	source := mined.Transactions[in.slot]
	if envelope.TxID(source.TxHash()) != in.ids[0].Hash || len(source.TxOut) != len(in.ids) {
		c.t.Fatal("conversion needs the two confirmed native funding outputs")
	}
	facts := make(map[snwire.OutPoint]snscript.NativeXAPPrevout, len(in.ids))
	previous := make([]*txcore.SemiPrevious, len(in.ids))
	for i, id := range in.ids {
		out := source.TxOut[i]
		point := snwire.OutPoint{Hash: source.TxHash(), Index: id.Index}
		if out.SAssets != nil || len(out.Assets) != 1 || out.Value != 0 || out.Assets[0].BindingSat != 0 || id.Index != uint32(i) {
			c.t.Fatal("conversion funding is not a transparent one-asset output", id)
		}
		previous[i] = nativeSemiPublic(v, point, out)
		facts[point] = nativeSemiPrevout(v, out)
	}
	gas, business := source.TxOut[1].Assets[0], source.TxOut[0].Assets[0]
	if gas.Name.Ticker != "gas" || business.Name.Ticker != ticker || business.Amount.Value.Cmp(in.deploy.Terms.MintAmount) != 0 {
		c.t.Fatal("conversion inputs differ from the actual funding and issuance")
	}
	height, parent := x.tip()
	v.Height = uint64(height) + 1
	fee := c.etFixtureGas(35)
	sender, receiver := compactHDIn(c.t, routeTReceiver, v.Context.Universe), compactHDIn(c.t, receiverSub, v.Context.Universe)
	recipient, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(receiverSub))
	compactOK(c.t, err)
	opening := txcore.SemiOpening{Seed: c.etSemiSeedBytes(), Assets: []txcore.SemiEntry{{Name: business.Name, Amount: business.Amount.Value}}}
	defer clear(opening.Seed[:])
	draft, proof, err := xapsdk.PrepareNativeTToM(v, c.network.Slots, prover, *previous[0], *previous[1],
		xapsdk.NativeSemiRecipient{PkScript: lock, View: recipient.View, Opening: opening}, sender.SenderRecovery)
	compactOK(c.t, err)
	statement, err := txcore.PrepareNativeSemiStatement(v, previous, draft.BaseBytes(), c.network.Slots, c.network.Budget)
	compactOK(c.t, err)
	compactOK(c.t, prover.CheckNativeSemiProof(statement, proof))
	if statement.Relation() != txcore.NativeTToMLayout().Relation() {
		c.t.Fatal("T-to-M used a different proof relation")
	}
	opened, err := statement.OpenNativeSemiGroup(v, 0, receiver.ViewSecret)
	compactOK(c.t, err)
	if len(opened) != 1 || opened[0].Index != 0 || len(opened[0].Assets) != 1 ||
		opened[0].Assets[0].Name != business.Name || opened[0].Assets[0].Amount.Cmp(business.Amount.Value) != 0 {
		c.t.Fatal("recipient did not recover the actual minted business asset")
	}
	if negatives {
		if _, err := statement.OpenNativeSemiGroup(v, 0, sender.ViewSecret); err == nil {
			c.t.Fatal("unrelated viewing key opened the M output")
		}
	}
	slot, err := xwire.ResolveChainSlot(c.network.Slots, chain)
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	wallet, err := xapsdk.NewHostWallet(c.root, routeTReceiver)
	compactOK(c.t, err)
	full, err := wallet.SignNativeXAPSemi(draft, ctx, facts, snscript.SigHashDefault, proof, limit, slot)
	compactOK(c.t, err)
	if negatives {
		x.rejectNativeTToM(ctx, full, limit)
	}
	c.t.Logf("XAP_NATIVE_T_TO_M_SIGNED txid=%s relation=%s", full.TxID(), statement.Relation())
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	_, data, _ := tx.NativeXAPFields()
	debit, err := txcore.DecodeNativeMToTTxData(data)
	compactOK(c.t, err)
	if debit.Cmp(fee) != 0 || len(tx.TxOut) != 2 || tx.TxOut[0].SAssets == nil ||
		len(tx.TxOut[0].Assets) != 0 || len(tx.TxOut[1].Assets) != 1 || tx.TxOut[1].Assets[0].Name != gas.Name ||
		!bytes.Equal(tx.TxOut[1].PkScript, source.TxOut[1].PkScript) ||
		new(big.Int).Add(tx.TxOut[1].Assets[0].Amount.Value, debit).Cmp(gas.Amount.Value) != 0 {
		c.t.Fatal("native conversion did not charge the exact 35 GAS and return its transparent change")
	}
	c.etBroadcast(chain, full.FullBytes(), full.TxID().String())
	block := x.mine(tx, height, parent)
	x.checkConversionFee(block, fee)
	child := x.plain(int(block.height)+1, block.hash)
	return nativeMCreation{view: v, block: block, child: child, tx: tx, owner: receiver, opening: opened[0], fee: fee}
}

func (x *ethSNStock) runNativeTToM(in nativeTToMInputs, gasRef asset.Ref, prover, respend *txcore.SemiVerifier) nativeTToMResult {
	c := x.owner
	const receiverSub = 27
	r := x.createNativeM(in, gasRef, prover, receiverSub, true)
	defer clear(r.opening.Seed[:])
	wallet, err := xapsdk.NewHostWallet(c.root, routeTReceiver)
	compactOK(c.t, err)
	lock := r.tx.TxOut[0].PkScript
	gasBlock, gasOut, parentBlock := x.fundConversionRecipient(r.view, wallet, r.block, r.child, r.tx.TxOut[1], lock)
	spent := x.spendConvertedM(r.view, r.owner, respend, receiverSub, r.block, parentBlock, r.tx.TxOut[0], gasBlock, gasOut, lock, r.opening)
	return nativeTToMResult{in: in, block: r.block, funding: gasBlock, spent: spent, fee: r.fee.String()}
}

func nativeSemiPublic(v txcore.View, id snwire.OutPoint, out *snwire.TxOut) *txcore.SemiPrevious {
	a := out.Assets[0]
	return &txcore.SemiPrevious{ID: envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}, Context: v.Context, Num: id.Index,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: out.PkScript,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: a.Name.Ticker, Precision: uint8(a.Amount.Precision), Amount: a.Amount.Value}}}}
}

func nativeSemiPrevout(v txcore.View, out *snwire.TxOut) snscript.NativeXAPPrevout {
	assets := make(map[snwire.AssetName]snscript.NativeXAPRegisteredAsset)
	for _, a := range out.Assets {
		d := v.NativeDeployments[a.Name.Ticker]
		assets[a.Name] = snscript.NativeXAPRegisteredAsset{
			Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: d.HostTxID},
			Precision:  uint8(a.Amount.Precision),
		}
	}
	return snscript.NativeXAPPrevout{Output: out, Assets: assets}
}

func (x *ethSNStock) rejectNativeTToM(ctx snwire.NativeXAPContext, full *snwire.NativeXAPSemiSpendFull, limit int) {
	c := x.owner
	c.t.Helper()
	sigs, proof := full.InputWitnesses(), full.ProofBytes()
	sigs[1][0][0] ^= 1
	badSig, err := snwire.EncodeNativeXAPSemiSpendFull(full.BaseBytes(), sigs, proof, ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	proof[0] ^= 1
	badProof, err := snwire.EncodeNativeXAPSemiSpendFull(full.BaseBytes(), full.InputWitnesses(), proof, ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	x.owner.waitNativeFPeer(x.coreIndex)
	for _, node := range []*nativeMNode{x.boot, x.core} {
		for _, bad := range []*snwire.NativeXAPSemiSpendFull{badSig, badProof} {
			var accepted string
			failure := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction", []any{hex.EncodeToString(bad.FullBytes())}, false, &accepted)
			if failure == nil || accepted != "" || bad.TxID() != full.TxID() || bad.WitnessID() == full.WitnessID() {
				c.t.Fatal("T-to-M admitted the wrong authorization or conservation proof")
			}
		}
		var pool []string
		regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pool)
		if slices.Contains(pool, full.TxID().String()) {
			c.t.Fatal("an invalid witness occupied the T-to-M Base identity")
		}
	}
}

func (x *ethSNStock) checkConversionFee(block ethSNBlock, fee *big.Int) {
	c := x.owner
	c.t.Helper()
	for _, node := range []*nativeMNode{x.boot, x.core} {
		_, actual, _ := nativeMSNBlock(c.t, node, int(block.height), block.hash.String())
		c.checkNativeFeePayout(actual, int32(block.height), 0, fee)
	}
}

func (x *ethSNStock) waitConversionInputs(parent ethSNBlock, ids ...string) {
	x.owner.t.Helper()
	for _, side := range []*compactLive{x.owner, x.coreIndex} {
		etD3Wait(side, etD3Head(side, 0), etD3Head(side, 2), parent.height, parent.hash, func(q indexapi.Query) bool {
			return nativeTD3InputOnChain(side, q, side.chain(1), ids, make([]bool, len(ids)))
		})
	}
}

func (x *ethSNStock) fundConversionRecipient(v txcore.View, wallet *xapsdk.HostWallet, conversion, parent ethSNBlock,
	previous *snwire.TxOut, lock []byte) (ethSNBlock, *snwire.TxOut, ethSNBlock) {
	c := x.owner
	c.t.Helper()
	fee := c.withdrawFee(parent.height+1, 1, v.Policy.Gas.Precision)
	value := new(big.Int).Sub(previous.Assets[0].Amount.Value, fee)
	gasOut := withdrawGasOut(previous, value)
	gasOut.PkScript = lock
	id := snwire.OutPoint{Hash: conversion.txid, Index: 1}
	prior := nativeSemiPrevout(v, previous)
	reg := prior.Assets[previous.Assets[0].Name]
	facts := map[snwire.OutPoint]snscript.NativeXAPPrevout{id: prior}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	base, err := xapsdk.PrepareNativeTransfer(ctx, parent.height+1, []*snwire.TxIn{snwire.NewTxIn(&id, nil, nil)},
		[]*snwire.TxOut{gasOut}, facts, &reg, fee, new(big.Int), 0, limit)
	compactOK(c.t, err)
	full, err := wallet.SignNativeXAPTransparent(base, ctx, facts, snscript.SigHashDefault, limit)
	compactOK(c.t, err)
	tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	x.waitConversionInputs(parent, id.String())
	c.etBroadcast(v.Context.Chain, full.FullBytes(), full.TxID().String())
	block := x.mine(tx, int(parent.height), parent.hash)
	x.checkConversionFee(block, fee)
	return block, tx.TxOut[0], x.plain(int(block.height)+1, block.hash)
}

func (x *ethSNStock) spendConvertedM(v txcore.View, owner *xapsdk.PersonalKeys, prover *txcore.SemiVerifier, ownerSub uint32,
	conversion, parent ethSNBlock, previous *snwire.TxOut, funding ethSNBlock, gasOut *snwire.TxOut, ownerLock []byte,
	opening txcore.SemiOpening) ethSNBlock {
	c := x.owner
	c.t.Helper()
	v.Height = parent.height + 1
	birth := envelope.OutPoint{Hash: envelope.TxID(conversion.txid)}
	m, err := txcore.NativeSemiPrevious(birth, v.Context, 0, v.Context.Chain, c.network.Slots, previous, c.network.Budget.Bytes)
	compactOK(c.t, err)
	mID, gasID := snwire.OutPoint{Hash: conversion.txid}, snwire.OutPoint{Hash: funding.txid}
	g := nativeSemiPublic(v, gasID, gasOut)
	nextKeys := compactHDIn(c.t, ownerSub+1, v.Context.Universe)
	next, err := xapsdk.CompactRecipient(nextKeys)
	compactOK(c.t, err)
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(ownerSub + 1))
	compactOK(c.t, err)
	nextOpening := txcore.SemiOpening{Seed: c.etSemiSeedBytes(), Assets: opening.Assets}
	defer clear(nextOpening.Seed[:])
	base, proof, err := xapsdk.PrepareNativeSemiTransfer(v, c.network.Slots, prover, m, *g, lock, ownerLock,
		next.View, owner.SenderRecovery, opening, nextOpening)
	compactOK(c.t, err)
	statement, err := txcore.PrepareNativeSemiStatement(v, []*txcore.SemiPrevious{&m, g}, base.BaseBytes(), c.network.Slots, c.network.Budget)
	compactOK(c.t, err)
	got, err := statement.OpenNativeSemiGroup(v, 0, nextKeys.ViewSecret)
	compactOK(c.t, err)
	if len(got) != 1 || len(got[0].Assets) != 1 || got[0].Assets[0].Name != opening.Assets[0].Name ||
		got[0].Assets[0].Amount.Cmp(opening.Assets[0].Amount) != 0 {
		c.t.Fatal("the next recipient could not recover the converted business asset")
	}
	defer clear(got[0].Seed[:])
	slot, err := xwire.ResolveChainSlot(c.network.Slots, v.Context.Chain)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, ownerSub)
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	full, err := wallet.SignNativeXAPSemi(base, ctx, map[snwire.OutPoint]snscript.NativeXAPPrevout{
		mID: {Output: previous}, gasID: nativeSemiPrevout(v, gasOut)}, snscript.SigHashDefault, proof, limit, slot)
	compactOK(c.t, err)
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	x.waitConversionInputs(parent, mID.String(), gasID.String())
	c.etBroadcast(v.Context.Chain, full.FullBytes(), full.TxID().String())
	return x.mine(tx, int(parent.height), parent.hash)
}

type nativeTToMResult struct {
	in                    nativeTToMInputs
	block, funding, spent ethSNBlock
	fee                   string
}

func (r nativeTToMResult) report() map[string]string {
	return map[string]string{"txid": r.block.txid.String(), "block": r.block.hash.String(), "fee": r.fee,
		"recipient_gas": r.funding.txid.String(), "recipient_spend": r.spent.txid.String(),
		"recipient_spend_block": r.spent.hash.String()}
}

func (r nativeTToMResult) check(c *compactLive) {
	c.t.Helper()
	c.waitHeads()
	c.boundaryWait(func() bool {
		q := c.etQuery()
		chain, btc := c.chain(1), c.chain(0)
		for _, block := range []ethSNBlock{r.block, r.funding, r.spent} {
			origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: block.txid.String()})
			if routeTRetry(err) || errors.Is(err, indexapi.ErrNotFound) {
				return false
			}
			compactOK(c.t, err)
			if origin.System || origin.Chain != chain || origin.HostTxID != block.txid.String() ||
				origin.Block != (indexapi.TransactionBlock{Height: block.height, Hash: block.hash.String()}) {
				c.t.Fatal("T-to-M did not settle at its actual block")
			}
			page, ok := nativeTD3Page(c, q, chain, block.height, block.hash.String())
			if !ok {
				return false
			}
			if page.TotalFee != "0" {
				c.t.Fatal("native conversion or its descendants charged a protocol fee")
			}
		}
		ids := []envelope.OutPoint{r.in.ids[0], r.in.ids[1], {Hash: envelope.TxID(r.block.txid)},
			{Hash: envelope.TxID(r.block.txid), Index: 1}, {Hash: envelope.TxID(r.funding.txid)}, {Hash: envelope.TxID(r.spent.txid)}}
		if !nativeTD3InputOnChain(c, q, chain, etLocalTIDs(ids), []bool{true, true, true, true, true, false}) {
			return false
		}
		dep, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{
			Query: q, Name: r.in.deploy.Terms.Ticker, TickerOnly: true, Chain: &btc,
		}, c.network)
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		if dep.Issued == nil || dep.Issued.Cmp(r.in.deploy.Terms.MintAmount) != 0 || dep.Origin.HostTxID != r.in.deploy.Host.HostTxID {
			c.t.Fatal("native conversion or respend changed cumulative issuance")
		}
		return true
	})
}

func (x *ethSNStock) rewindNativeTToM(r nativeTToMResult, fund nativeM2Fund, ticks int,
	independent *compactLive) ethSNBlock {
	c := x.owner
	c.t.Helper()
	mature := x.plain(int(r.spent.height)+1, r.spent.hash)
	c.waitHeads()
	c.requireStable(c.chain(1), r.spent.height)
	parent, target := r.block.parent, int(r.block.height)-1
	invalidateOwnedNativeF(c.t, c.ctx, x.core, r.block.hash, target)
	invalidateOwnedNativeF(c.t, c.ctx, x.boot, r.block.hash, target)
	var bootStart, coreStart int64
	x.boot, bootStart = restartWithdrawNode(c, x.boot)
	x.core, coreStart = restartWithdrawNode(c, x.core)
	ethSNWaitPOS(c.t, c.ctx, x.boot, bootStart, x.snGenesis, target, parent.String(), 1, true)
	ethSNWaitPOS(c.t, c.ctx, x.core, coreStart, x.snGenesis, target, parent.String(), 1, false)
	if h, hash := x.tip(); h != target || hash != parent {
		c.t.Fatal("T-to-M rollback did not return to its actual parent")
	}
	x.fund, x.ticks = fund, x.ticks[:ticks]
	replacement := x.plain(target+1, parent)
	if replacement.hash == r.block.hash {
		c.t.Fatal("T-to-M rollback did not change the branch")
	}
	for replacement.height <= mature.height {
		replacement = x.plain(int(replacement.height)+1, replacement.hash)
	}
	old := []snhash.Hash{r.block.txid, r.funding.txid, r.spent.txid}
	for _, side := range []*compactLive{c, x.coreIndex, independent} {
		r.in.check(side)
		for _, id := range old {
			side.checkWithdrawAction(id, false)
		}
	}
	for _, node := range []*nativeMNode{x.boot, x.core} {
		for _, id := range r.in.ids {
			ethSNCheckRAt(c, node, snhash.Hash(id.Hash), id.Index, true)
		}
		ethSNCheckRAt(c, node, r.block.txid, 0, false)
	}
	return replacement
}

func (in nativeTToMInputs) check(c *compactLive) {
	c.t.Helper()
	c.waitHeads()
	c.boundaryWait(func() bool {
		q := c.etQuery()
		chain, btc := c.chain(1), c.chain(0)
		ids := etLocalTIDs(in.ids[:])
		txid := in.ids[0].Hash.String()
		if !q.ExpectedView.MatureBlock(chain, in.cut) || !nativeTD3InputOnChain(c, q, chain, ids, []bool{false, false}) {
			return false
		}
		page, ok := nativeTD3Page(c, q, chain, in.cut.Height, in.cut.Hash)
		if !ok {
			return false
		}
		if page.TotalFee != "0" {
			c.t.Fatal("the native conversion funding transfer must charge no XAP protocol fee")
		}
		origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: txid})
		if routeTRetry(err) || errors.Is(err, indexapi.ErrNotFound) {
			return false
		}
		compactOK(c.t, err)
		if origin.System || origin.Chain != chain || origin.HostTxID != txid || origin.Block != in.cut {
			c.t.Fatal("the transparent conversion inputs were not created in the verified native block")
		}
		outputs, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{Query: q, IDs: ids})
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		for _, out := range outputs.Items {
			// The legacy projection reports Unsupported for an existing native output.
			if out.SUTXO == nil && !errors.Is(out.Error, indexapi.ErrUnsupported) {
				c.t.Fatal("native transfer did not book the transparent conversion input", out.ID, out.Error)
			}
		}
		dep, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{
			Query: q, Name: in.deploy.Terms.Ticker, TickerOnly: true, Chain: &btc,
		}, c.network)
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		if dep.Issued == nil || dep.Issued.Cmp(in.deploy.Terms.MintAmount) != 0 || dep.Origin.HostTxID != in.deploy.Host.HostTxID {
			c.t.Fatal("preparing the conversion inputs changed the business asset's issuance")
		}
		return true
	})
}
