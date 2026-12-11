//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"slices"
	"strings"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type nativeTToFRun struct {
	source, created envelope.OutPoint
	creation        ethSNBlock
	createFee       *big.Int
	finalGas        *big.Int
	deploy          txcore.BTCPublicMintDeployment
	conversions     []nativeConversionStep
}

type nativeFSource struct {
	reg, parent ethSNBlock
	output      *snwire.TxOut
	gasRef      asset.Ref
	deploy      txcore.BTCPublicMintDeployment
	owner       uint32
	semi        *txcore.SemiOpening
	mixed       *nativeMixedFuel
}

type nativeLoopReceipt struct {
	nativeConversionStep
	deploy txcore.BTCPublicMintDeployment
}

func (x *ethSNStock) runNativeTToF(seed ethSNSeed) (map[string]any, func(*compactLive), nativeLoopReceipt) {
	c := x.owner
	c.t.Helper()
	h, hash := x.tip()
	route, parent, previous := x.receiveBusinessT(seed, ethSNBlock{height: uint64(h), hash: hash}, seed.route)
	reg, child, basket, fuel := x.splitNativeMixedFuel(seed, route, parent, previous)
	return x.runNativeFConversion(nativeFSource{reg: reg, parent: child, output: basket,
		gasRef: seed.gas, deploy: route.deploy, owner: routeTReceiver, mixed: &fuel}, true)
}

func (x *ethSNStock) runNativeFConversion(in nativeFSource, reuse bool) (map[string]any, func(*compactLive), nativeLoopReceipt) {
	c := x.owner
	c.t.Helper()
	source := envelope.OutPoint{Hash: envelope.TxID(in.reg.txid)}
	parent := in.parent
	fund, ticks := x.fund, len(x.ticks)
	initial := x.createAndSpendF(in, parent, true)
	initial.check(c)
	initial.check(x.coreIndex)

	height, tip := x.tip()
	mature := x.plain(height+1, tip)
	c.waitHeads()
	c.requireStable(c.chain(1), initial.conversions[len(initial.conversions)-1].block.height)
	target := int(parent.height)
	invalidateOwnedNativeF(c.t, c.ctx, x.core, initial.creation.hash, target)
	invalidateOwnedNativeF(c.t, c.ctx, x.boot, initial.creation.hash, target)
	var bootStart, coreStart int64
	x.boot, bootStart = restartWithdrawNode(c, x.boot)
	x.core, coreStart = restartWithdrawNode(c, x.core)
	ethSNWaitPOS(c.t, c.ctx, x.boot, bootStart, x.snGenesis, target, parent.hash.String(), 1, true)
	ethSNWaitPOS(c.t, c.ctx, x.core, coreStart, x.snGenesis, target, parent.hash.String(), 1, false)
	x.fund, x.ticks = fund, x.ticks[:ticks]
	alternate := x.plain(target+1, parent.hash)
	if alternate.hash == initial.creation.hash {
		c.t.Fatal("F creation rollback did not produce a different branch")
	}
	for alternate.height <= mature.height {
		alternate = x.plain(int(alternate.height)+1, alternate.hash)
	}
	x.waitConversionInputs(alternate, source.String())
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.checkWithdrawAction(initial.creation.txid, false)
		for _, step := range initial.conversions {
			side.checkWithdrawAction(step.block.txid, false)
		}
		side.boundaryWait(func() bool {
			q := side.etQuery()
			if in.mixed != nil {
				fuel := envelope.OutPoint{Hash: envelope.TxID(in.mixed.id.Hash), Index: in.mixed.id.Index}
				if !nativeTD3InputOnChain(side, q, side.chain(1), []string{fuel.String()}, []bool{false}) {
					return false
				}
			}
			return nativeFChangePresence(side, q, source, true) &&
				nativeFChangePresence(side, q, initial.created, false)
		})
	}
	for _, node := range []*nativeMNode{x.boot, x.core} {
		ethSNCheckRAt(c, node, in.reg.txid, 0, true)
		ethSNCheckRAt(c, node, initial.creation.txid, 0, false)
		for _, step := range initial.conversions {
			ethSNCheckRAt(c, node, step.block.txid, step.id.Index, false)
			if step.aux != (envelope.OutPoint{}) {
				ethSNCheckRAt(c, node, step.block.txid, step.aux.Index, false)
			}
		}
		if in.mixed != nil {
			ethSNCheckRAt(c, node, in.mixed.id.Hash, in.mixed.id.Index, true)
		}
	}
	replacement := x.createAndSpendF(in, alternate, false)
	replacement.check(c)
	replacement.check(x.coreIndex)
	last := len(replacement.conversions) - 1
	receipt := nativeLoopReceipt{nativeConversionStep: replacement.conversions[last], deploy: in.deploy}
	if reuse {
		replacement.conversions[last].spent = true
	}
	check := func(side *compactLive) {
		replacement.check(side)
		side.checkWithdrawAction(initial.creation.txid, false)
		for _, step := range initial.conversions {
			side.checkWithdrawAction(step.block.txid, false)
		}
	}
	return map[string]any{
		"input": source.String(), "input_block": in.reg.hash.String(), "input_height": in.reg.height,
		"original": initial.report(), "replacement": replacement.report(), "replacement_parent": alternate.hash.String(),
	}, check, receipt
}

type nativeFCreation struct {
	view         txcore.View
	block, child ethSNBlock
	source       envelope.OutPoint
	previous     txcore.FullNativePrevious
	prior        txcore.DevNativeFToFPrior
	out          *snwire.TxOut
	opening      txcore.FullNativeOpening
	owner        *xapsdk.PersonalKeys
	fee, gas     *big.Int
	tier         string
}

func (x *ethSNStock) createNativeF(in nativeFSource, parent ethSNBlock, negatives bool) nativeFCreation {
	c := x.owner
	c.t.Helper()
	chain := c.chain(1)
	point := snwire.OutPoint{Hash: in.reg.txid}
	previous, deploy := in.output, in.deploy
	id := envelope.OutPoint{Hash: envelope.TxID(point.Hash), Index: point.Index}
	x.waitConversionInputs(parent, id.String())
	v := etD3GasView(c, c.etQuery(), chain, in.gasRef, c.network.Policy.Precision())
	v.Height = parent.height + 1
	ticker := deploy.Terms.Ticker
	v.NativeDeployments[ticker] = deploy.Host
	v.NativeAssets[ticker] = txcore.Asset{Precision: deploy.Terms.Precision}
	prover := c.ethFull.NativeCreation()
	owner := compactHDIn(c.t, 28, v.Context.Universe)
	sender := compactHDIn(c.t, in.owner, v.Context.Universe)
	receiver, err := xapsdk.CompactRecipient(owner)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, in.owner)
	compactOK(c.t, err)
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	var gasBefore, business *big.Int
	var full *snwire.NativeXAPFrame
	tier, feeWhole := "T", int64(60)
	facts := nativeSemiPrevout(v, previous)
	if in.semi == nil {
		if len(previous.Assets) != 2 || previous.Assets[0].Name.Ticker != "gas" || previous.Assets[1].Name.Ticker != ticker {
			c.t.Fatal("T-to-F fixture requires the actual business and GAS basket")
		}
		gasBefore, business = previous.Assets[0].Amount.Value, previous.Assets[1].Amount.Value
		full, err = wallet.BuildNativeTToF(v, c.network.Slots, prover, point, facts, receiver, etFullSeed(c.t), sender.SenderRecovery, limit)
	} else {
		if len(in.semi.Assets) != 2 || in.semi.Assets[0].Name.Ticker != "gas" || in.semi.Assets[1].Name.Ticker != ticker {
			c.t.Fatal("M-to-F fixture requires the recovered business and GAS basket")
		}
		tier, feeWhole = "M", 70
		gasBefore, business = in.semi.Assets[0].Amount, in.semi.Assets[1].Amount
		prover = c.ethFull.NativeMCreation()
		full, err = wallet.BuildNativeMToF(v, c.network.Slots, prover, point, previous, v.Context, 0,
			*in.semi, receiver, etFullSeed(c.t), sender.SenderRecovery, limit)
	}
	compactOK(c.t, err)
	if business.Cmp(deploy.Terms.MintAmount) != 0 {
		c.t.Fatal("F creation source did not contain its actual issued amount")
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	tx, _, err := snwire.ParseNativeXAPSpendFull(full.FullBytes(), ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	if negatives {
		x.rejectNativeFCreate(ctx, full, tier, limit)
	}
	c.etBroadcast(chain, full.FullBytes(), full.TxID().String())
	creation := x.mine(tx, int(parent.height), parent.hash)
	after := x.plain(int(creation.height+1), creation.hash)
	native := envelope.OutPoint{Hash: envelope.TxID(creation.txid)}
	x.waitConversionInputs(after, native.String())
	_, mined, _ := nativeMSNBlock(c.t, x.boot, int(creation.height), creation.hash.String())
	actual := mined.Transactions[creation.index]
	var raw bytes.Buffer
	compactOK(c.t, actual.Serialize(&raw))
	_, confirmed, err := snwire.ParseNativeXAPSpendFull(raw.Bytes(), ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	if !bytes.Equal(raw.Bytes(), full.FullBytes()) {
		c.t.Fatal("F creation was not mined as the signed Full")
	}
	var fee *big.Int
	var result *txcore.DevVerifiedNativeFOutput
	if in.semi == nil {
		fee, result, err = snscript.VerifyNativeTToF(raw.Bytes(), ctx, confirmed.TxID(), confirmed.WitnessID(), v, facts, c.network.Slots, prover, limit)
	} else {
		fee, result, err = snscript.VerifyNativeMToF(raw.Bytes(), ctx, confirmed.TxID(), confirmed.WitnessID(), v, facts,
			v.Context, 0, c.network.Slots, prover, limit)
	}
	compactOK(c.t, err)
	if fee.Cmp(c.etFixtureGas(feeWhole)) != 0 {
		c.t.Fatal("F creation has an incorrect GAS network debit", tier)
	}
	x.checkConversionFee(creation, fee)
	prior, err := result.DetachedSuccessorAt(native)
	compactOK(c.t, err)
	birthProof := txcore.FullNativePrevious{ID: native, Birth: v.Context, HostTxID: native.Hash.String(),
		Base: confirmed.BaseBytes(), Carrier: raw.Bytes(), Slots: c.network.Slots}
	opened := ethSNFullOpenNative(c, v, birthProof, owner)
	gas := new(big.Int).Sub(gasBefore, fee)
	if !ethSNFullBasket(v, opened, ticker, business, gas) {
		c.t.Fatal("F recipient did not recover the exact business and GAS balances")
	}

	return nativeFCreation{view: v, block: creation, child: after, source: id, previous: birthProof,
		prior: prior, out: actual.TxOut[0], opening: opened, owner: owner, fee: fee, gas: gas, tier: tier}
}

func (x *ethSNStock) createAndSpendF(in nativeFSource, parent ethSNBlock, negatives bool) nativeTToFRun {
	r := x.createNativeF(in, parent, negatives)
	defer clear(r.opening.Seed[:])
	var mixed *nativeMixedFuel
	if negatives {
		mixed = in.mixed
	}
	native := r.previous.ID
	conversions := x.finishNativeConversion(r.view, r.child, native, r.out, r.owner, r.opening, in.semi == nil, negatives, mixed)
	x.owner.t.Logf("XAP_NATIVE_%s_TO_F input=%s creation=%s height=%d fee=%s first_spend=%s height=%d fee=%s",
		r.tier, r.source, native, r.block.height, r.fee, conversions[0].id, conversions[0].block.height, conversions[0].fee)
	return nativeTToFRun{source: r.source, created: native, creation: r.block, createFee: r.fee,
		finalGas: r.gas, deploy: in.deploy, conversions: conversions}
}

func (x *ethSNStock) rejectNativeFCreate(ctx snwire.NativeXAPContext, full *snwire.NativeXAPFrame, tier string, limit int) {
	c := x.owner
	c.t.Helper()
	x.owner.waitNativeFPeer(x.coreIndex)
	for _, node := range []*nativeMNode{x.boot, x.core} {
		for i := 0; i < 2; i++ {
			tx, _, err := snwire.ParseNativeXAPSpendFull(full.FullBytes(), ctx, snwire.TxVersion, limit)
			compactOK(c.t, err)
			item := tx.TxIn[0].Witness[i]
			item[len(item)-1] ^= 1
			bad, err := snwire.EncodeNativeXAPSpendFull(tx, ctx, snwire.TxVersion, limit)
			compactOK(c.t, err)
			var accepted string
			failure := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction", []any{hex.EncodeToString(bad.FullBytes())}, false, &accepted)
			if failure == nil || accepted != "" || bad.TxID() != full.TxID() || bad.WitnessID() == full.WitnessID() {
				c.t.Fatal("node admitted an F creation with a wrong signature or proof")
			}
			if i == 0 && !strings.Contains(failure.Message, "native "+tier+"-to-F signature:") ||
				i == 1 && !strings.Contains(failure.Message, "native full-private creation proof") &&
					!strings.Contains(failure.Message, "invalid proof bytes") {
				c.t.Fatal("node rejected F creation before the intended verification", i, failure.Message)
			}
		}
		var pool []string
		regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pool)
		if slices.Contains(pool, full.TxID().String()) {
			c.t.Fatal("invalid F creation witness occupied the native Base identity")
		}
	}
	c.t.Logf("XAP_NATIVE_%s_TO_F both nodes rejected wrong signature and wrong creation proof", tier)
}

func (r nativeTToFRun) report() map[string]any {
	var steps []map[string]any
	for _, step := range r.conversions {
		steps = append(steps, map[string]any{"direction": step.direction, "height": step.block.height,
			"block": step.block.hash.String(), "output": step.id.String(), "miner_gas_units": step.fee.String()})
		if step.aux != (envelope.OutPoint{}) {
			last := steps[len(steps)-1]
			last["change"], last["transparent_input"] = step.aux.String(), step.extraInput.String()
		}
	}
	return map[string]any{"creation": r.created.String(), "creation_height": r.creation.height, "creation_block": r.creation.hash.String(),
		"creation_miner_gas_units": r.createFee.String(), "created_gas_units": r.finalGas.String(),
		"issued_units": r.deploy.Terms.MintAmount.String(), "conversions": steps}
}

func (r nativeTToFRun) check(c *compactLive) {
	c.t.Helper()
	c.waitHeads()
	c.boundaryWait(func() bool {
		q := c.etQuery()
		btc, sn := c.chain(0), c.chain(1)
		ids, spent := []string{r.source.String(), r.created.String()}, []bool{true, len(r.conversions) != 0}
		blocks := []ethSNBlock{r.creation}
		for _, step := range r.conversions {
			ids = append(ids, step.id.String())
			spent = append(spent, step.spent)
			if step.aux != (envelope.OutPoint{}) {
				ids = append(ids, step.extraInput.String(), step.aux.String())
				spent = append(spent, true, true)
			}
			blocks = append(blocks, step.block)
		}
		if !nativeTD3InputOnChain(c, q, sn, ids, spent) {
			return false
		}
		for _, block := range blocks {
			if !ethSNFullActionAt(c, q, sn, block.txid.String(), block) {
				return false
			}
			page, ok := nativeTD3Page(c, q, sn, block.height, block.hash.String())
			if !ok {
				return false
			}
			// This endpoint exposes hosted envelopes and fees. Check the
			// native Full above by its accepted origin on the same view.
			if page.TotalFee != "0" || page.Fee != nil || len(page.Actions) != 0 {
				c.t.Fatal("native conversion block exposed an external carrier or XAP protocol fee")
			}
		}
		if !nativeFChangePresence(c, q, r.created, true) {
			return false
		}
		d, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{
			Query: q, Name: r.deploy.Terms.Ticker, TickerOnly: true, Chain: &btc,
		}, c.network)
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		if d.Origin.HostTxID != r.deploy.Host.HostTxID || d.Issued == nil || d.Issued.Cmp(r.deploy.Terms.MintAmount) != 0 {
			c.t.Fatal("T-to-F or F respend changed the BTC issuance")
		}
		return true
	})
}
