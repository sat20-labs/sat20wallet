//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"slices"
	"testing"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func TestCompactNativeMultiD3Regtest(t *testing.T) {
	runETHSNFixture(t, "compact-native-multi-d3-report.json", func(x *ethSNStock, parent ethSNBlock, seed ethSNSeed,
		proofs etSemiProofs, conversion *txcore.SemiVerifier) map[string]any {
		c := x.owner
		ethSNFund(c)
		funds, gas := c.fundETGas(4, false)
		seed.gas = gas
		route, ready, prev := x.receiveTickerT(seed, parent, funds[0], "multid3t")
		tReport := x.runMultiD3T(seed, route, ready, prev)
		c.fundETLocalT(etFullActor(c.t, 4).addr)
		seed.convertGas = funds[1]
		mReport := x.runMultiD3M(seed, proofs, conversion, funds[2])
		height, hash := x.tip()
		route, ready, prev = x.receiveTickerT(seed, ethSNBlock{height: uint64(height), hash: hash}, funds[3], ethSNFullTicker)
		fReport := x.runMultiD3F(seed, route, ready, prev)
		return map[string]any{"T": tReport, "M": mReport, "F": fReport}
	})
}

func (x *ethSNStock) runMultiD3M(seed ethSNSeed, proofs etSemiProofs, conversion *txcore.SemiVerifier,
	funding xapsdk.BitcoinFeeInput) map[string]any {
	c := x.owner
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	in := x.fundNativeTToM(seed)
	r := x.createNativeM(in, seed.gas, conversion, routeTReceiver, false)
	defer clear(r.opening.Seed[:])
	coin := c.fundETHBTCTarget(seed.btc.Genesis, 3)
	feeBase, feeTx, feeID := c.etFundedBase(funding)
	c.waitHeads()
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, c.etQuery(), c.network, feeBase,
		[]xapsdk.BitcoinFeeInput{funding}, []envelope.OutPoint{feeID}, c.signer)
	compactOK(c.t, err)
	if len(facts.Previous) != 1 || facts.Previous[0].ID != feeID {
		c.t.Fatal("missing actual Bitcoin GAS input")
	}
	a, b := c.etSemiActor(4), c.etSemiActor(3)
	v := r.view
	v.Height = r.child.height + 1
	aKeys, bKeys := compactHDIn(c.t, 4, v.Context.Universe), compactHDIn(c.t, 3, v.Context.Universe)
	aRecipient, err := xapsdk.CompactRecipient(aKeys)
	compactOK(c.t, err)
	bRecipient, err := xapsdk.CompactRecipient(bKeys)
	compactOK(c.t, err)
	ethLock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(a.addr))
	compactOK(c.t, err)
	ethScript, err := xwire.EncodeXAPDescendD3Script(eth, ethLock)
	compactOK(c.t, err)
	btcScript, err := xwire.EncodeXAPDescendD3Script(btc, xwire.AppendOutPoint(nil, coin.id))
	compactOK(c.t, err)
	var payments []xapsdk.NativeSemiRecipient
	asset := r.opening.Assets[0]
	bAmount, eAmount := multiD3Split(asset.Amount)
	for i, p := range []struct {
		lock []byte
		key  [32]byte
		amt  *big.Int
	}{{ethScript, aRecipient.View, eAmount}, {btcScript, bRecipient.View, bAmount}} {
		asset.Amount = p.amt
		opening := txcore.SemiOpening{Index: uint32(i), Seed: c.etSemiSeedBytes(), Assets: slices.Clone(r.opening.Assets)}
		opening.Assets[0] = asset
		payments = append(payments, xapsdk.NativeSemiRecipient{PkScript: p.lock, View: p.key, Opening: opening})
	}
	defer func() {
		for i := range payments {
			clear(payments[i].Opening.Seed[:])
		}
	}()
	mID, gID := snwire.OutPoint{Hash: r.block.txid}, snwire.OutPoint{Hash: r.block.txid, Index: 1}
	m, err := txcore.NativeSemiPrevious(envelope.OutPoint{Hash: envelope.TxID(mID.Hash)}, v.Context, 0,
		sn, c.network.Slots, r.tx.TxOut[0], c.network.Budget.Bytes)
	compactOK(c.t, err)
	g := nativeSemiPublic(v, gID, r.tx.TxOut[1])
	base, proof, err := xapsdk.PrepareNativeSemiExit(v, c.network.Slots, proofs.split, m, *g, ethScript,
		payments, r.owner.SenderRecovery, r.opening)
	compactOK(c.t, err)
	previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{mID: {Output: r.tx.TxOut[0]}, gID: nativeSemiPrevout(v, r.tx.TxOut[1])}
	wallet, err := xapsdk.NewHostWallet(c.root, routeTReceiver)
	compactOK(c.t, err)
	slot, err := xwire.ResolveChainSlot(c.network.Slots, sn)
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, byte(sn)}}
	full, err := wallet.SignNativeXAPSemi(base, ctx, previous, snscript.SigHashDefault, proof,
		min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes), slot)
	compactOK(c.t, err)
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	c.t.Logf("broadcasting M multi-destination departure %s", full.TxID())
	c.etBroadcast(sn, full.FullBytes(), full.TxID().String())
	exit, child := x.mineMultiD3(tx, r.child)
	projection, err := txcore.PrepareNativeSemiStatement(v, []*txcore.SemiPrevious{&m, g}, full.BaseBytes(), c.network.Slots, c.network.Budget)
	compactOK(c.t, err)
	if !projection.IsExit() || len(tx.TxOut) != 3 {
		c.t.Fatal("actual M departure did not preserve both private destinations and GAS")
	}
	hash := envelope.TxID(full.TxID())
	ethID, ethGas := envelope.OutPoint{Hash: hash}, envelope.OutPoint{Hash: hash, Index: 2}
	for _, side := range []*compactLive{c, x.coreIndex} {
		etD3Wait(side, etD3Head(side, 0), etD3Head(side, 2), child.height, child.hash, func(q indexapi.Query) bool {
			return mNativeActionAccepted(side, q, exit) &&
				nativeTD3InputOnChain(side, q, sn, []string{m.ID.String(), g.ID.String()}, []bool{true, true}) &&
				nativeTD3InputOnChain(side, q, btc, []string{coin.id.String()}, []bool{false}) &&
				nativeTD3InputOnChain(side, q, eth, []string{ethID.String(), ethGas.String()}, []bool{false, false})
		})
	}
	checkOpening := func(group uint32, key [32]byte, want *big.Int) txcore.SemiOpening {
		opened, err := projection.OpenNativeSemiGroup(v, group, key)
		compactOK(c.t, err)
		if len(opened) != 1 || len(opened[0].Assets) != 1 || opened[0].Assets[0].Name.Ticker != in.deploy.Terms.Ticker ||
			opened[0].Assets[0].Amount.Cmp(want) != 0 {
			c.t.Fatalf("receiver at M output %d could not recover its actual allocation", group)
		}
		return opened[0]
	}
	btcOpening := checkOpening(1, bKeys.ViewSecret, bAmount)
	defer clear(btcOpening.Seed[:])
	btcPrev, err := txcore.NativeSemiPrevious(coin.id, v.Context, 1, btc, c.network.Slots, tx.TxOut[1], c.network.Budget.Bytes)
	compactOK(c.t, err)
	ticker := in.deploy.Terms.Ticker
	canonicalBTC := facts.TermsView
	canonicalBTC.NativeAssets[ticker], canonicalBTC.NativeDeployments[ticker] = v.NativeAssets[ticker], in.deploy.Host
	btcMove := c.spendBTCReturnAt(canonicalBTC, ethSNMReturn{coins: []nativeTD3Coin{coin, {id: feeID, tx: feeTx}},
		previous: [2]txcore.SemiPrevious{btcPrev, facts.Previous[0]}, opening: btcOpening}, proofs, 3)
	defer clear(btcMove.opening.Seed[:])
	ethOpening := checkOpening(0, aKeys.ViewSecret, eAmount)
	defer clear(ethOpening.Seed[:])
	var status indexapi.Status
	var ethView txcore.View
	c.boundaryWait(func() bool {
		status = c.etSemiPins(proofs)
		q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
		var err error
		ethView, err = etD3GasViewAt(c, q, eth, seed.gas, c.network.Policy.Precision())
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	ethView.NativeAssets[ticker], ethView.NativeDeployments[ticker] = v.NativeAssets[ticker], in.deploy.Host
	ethPrev, err := txcore.NativeSemiPrevious(ethID, v.Context, 0, eth, c.network.Slots, tx.TxOut[0], c.network.Budget.Bytes)
	compactOK(c.t, err)
	gasPrev := txcore.SemiPrevious{ID: ethGas, Context: v.Context, Num: 2, Output: txcore.TieredTransferOutput{
		Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: ethLock, PublicAssets: g.Output.PublicAssets}}
	accepted := []txcore.EthereumSemiLocalInput{{SemiPrevious: ethPrev},
		{SemiPrevious: gasPrev, Deployments: []txcore.NativeDeployment{ethView.NativeDeployments["gas"]}}}
	body := c.etSemiPlan(ethView, a.addr, accepted, envelope.Transfer)
	paid := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: ethOpening.Assets}
	defer clear(paid.Seed[:])
	data, err := proofs.move.BuildEthereumSemiLocalTransfer(ethView, body, accepted, [20]byte(a.addr), [20]byte(b.addr),
		bRecipient.View, ethOpening, paid, aKeys.SenderRecovery)
	compactOK(c.t, err)
	ethPay := c.postETSemi(proofs, status, ethView, a, b.addr, body, txcore.EthereumSemiLocalMove, data, bRecipient.View)
	if !slices.Equal(ethPay.inputs, []envelope.OutPoint{ethID, ethGas}) {
		c.t.Fatal("Ethereum M successor must consume its exact receipts")
	}
	_, moved := c.readETSemi(proofs, ethPay, seed.gas)
	got, err := txcore.OpenSemiGroup(ethView, moved.BodyBytes(), c.network.Budget.Bytes, 0, bKeys.ViewSecret)
	compactOK(c.t, err)
	if len(got) != 1 || len(got[0].Assets) != 1 || got[0].Assets[0].Name.Ticker != in.deploy.Terms.Ticker || got[0].Assets[0].Amount.Cmp(eAmount) != 0 {
		c.t.Fatal("the Ethereum M successor has the wrong allocation")
	}
	clear(got[0].Seed[:])
	btcNext := envelope.OutPoint{Hash: btcMove.tx.TxHash()}
	for _, side := range []*compactLive{c, x.coreIndex} {
		etD3Wait(side, etD3Head(side, 0), etD3Head(side, 2), child.height, child.hash, func(q indexapi.Query) bool {
			return nativeTD3InputOnChain(side, q, btc, []string{coin.id.String(), btcNext.String()}, []bool{true, false}) &&
				nativeTD3InputOnChain(side, q, eth, []string{ethID.String(), ethGas.String(), ethPay.outs[0].String()}, []bool{true, true, false})
		})
	}
	c.t.Logf("M departure %s confirmed, BTC successor %s, ETH successor %s", exit.txid, btcMove.tx.TxHash(), ethPay.host)
	return map[string]any{"source": exit.txid.String(), "source_block": exit.hash.String(), "satoshinet_fee": "0",
		"btc_target": coin.id.String(), "btc_successor": btcMove.tx.TxHash().String(), "btc_amount": bAmount.String(),
		"eth_source_output": ethID.String(), "eth_successor": ethPay.host, "eth_amount": eAmount.String()}
}

func multiD3Split(amount *big.Int) (*big.Int, *big.Int) {
	first := new(big.Int).Div(amount, big.NewInt(2))
	return first, new(big.Int).Sub(amount, first)
}

func (x *ethSNStock) mineMultiD3(tx *snwire.MsgTx, parent ethSNBlock) (ethSNBlock, ethSNBlock) {
	c := x.owner
	exit := x.mine(tx, int(parent.height), parent.hash)
	for _, node := range []*nativeMNode{x.boot, x.core} {
		_, block, _ := nativeMSNBlock(c.t, node, int(exit.height), exit.hash.String())
		c.checkNativeFeePayout(block, int32(exit.height), 0, new(big.Int))
	}
	return exit, x.plain(int(exit.height+1), exit.hash)
}

func (x *ethSNStock) runMultiD3F(seed ethSNSeed, route assetRoute, ready ethSNBlock, prev *snwire.TxOut) map[string]any {
	c := x.owner
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	r := x.createNativeF(nativeFSource{reg: route.reg, parent: ready, output: prev, gasRef: seed.gas,
		deploy: route.deploy, owner: routeTReceiver}, ready, false)
	defer clear(r.opening.Seed[:])
	v := r.view
	v.Height = r.child.height + 1
	proof := c.ethFull.NativeMove(2, true)
	if proof == nil {
		c.t.Fatal("missing pinned native F split exit proof")
	}
	fp, err := proof.Fingerprint()
	compactOK(c.t, err)
	params, err := txcore.BindDevNativeFToFParameters(proof, fp)
	compactOK(c.t, err)
	keys := [2]*xapsdk.PersonalKeys{compactHDIn(c.t, 29, v.Context.Universe), compactHDIn(c.t, 30, v.Context.Universe)}
	bAmount, eAmount := multiD3Split(ethSNFullAmount(c.t, r.opening, ethSNFullTicker))
	bGas, eGas := multiD3Split(r.gas)
	var recipients [2]txcore.DevNativeFRecipient
	for i, target := range []uint32{eth, btc} {
		receiver, err := xapsdk.CompactRecipient(keys[i])
		compactOK(c.t, err)
		recipients[i] = txcore.DevNativeFRecipient{SpendChain: target, Recipient: receiver, Seed: etFullSeed(c.t)}
	}
	defer func() {
		for i := range recipients {
			clear(recipients[i].Seed[:])
		}
	}()
	recipients[0].Assets = ethSNFullFields(ethSNFullTicker, eAmount, eGas)
	recipients[1].Assets = ethSNFullFields(ethSNFullTicker, bAmount, bGas)
	full, fee, err := xapsdk.BuildNativeFPayment(params, v, r.prior, r.out, c.network.Slots, r.opening, r.owner, recipients[:])
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, byte(sn)}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	tx, _, err := snwire.ParseNativeXAPSpendFull(full.FullBytes(), ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	if fee.Sign() != 0 || len(tx.TxOut) != len(recipients) {
		c.t.Fatal("native F departure must have both outputs and zero fee")
	}
	for i, out := range tx.TxOut {
		target, _, err := xwire.ParseFullD3Script(out.PkScript)
		compactOK(c.t, err)
		if target != recipients[i].SpendChain {
			c.t.Fatalf("F output %d is bound to the wrong chain", i)
		}
	}
	c.t.Logf("broadcasting F multi-destination departure %s", full.TxID())
	c.etBroadcast(sn, full.FullBytes(), full.TxID().String())
	exit, child := x.mineMultiD3(tx, r.child)
	ethID := envelope.OutPoint{Hash: envelope.TxID(exit.txid)}
	btcID := envelope.OutPoint{Hash: ethID.Hash, Index: 1}
	q := ethSNFullWaitNative(c, x, ethSNFullNativeStage{block: exit, child: child, id: ethID, input: r.previous.ID})
	for _, side := range []*compactLive{c, x.coreIndex} {
		etD3Wait(side, etD3Head(side, 0), etD3Head(side, 2), child.height, child.hash, func(q indexapi.Query) bool {
			return nativeTD3InputOnChain(side, q, btc, []string{btcID.String()}, []bool{false}) &&
				nativeTD3InputOnChain(side, q, eth, []string{ethID.String()}, []bool{false})
		})
	}
	registry := ethSNFullResult{ticker: ethSNFullTicker, gasRef: seed.gas, deployment: route.deploy.Host,
		asset: v.NativeAssets[ethSNFullTicker]}
	ethPrev := txcore.FullNativePrevious{ID: ethID, Birth: v.Context, HostTxID: ethID.Hash.String(),
		Base: full.BaseBytes(), Carrier: full.FullBytes(), Slots: c.network.Slots}
	btcPrev := ethPrev
	btcPrev.ID = btcID
	btcOpen := ethSNFullOpenNative(c, v, btcPrev, keys[1])
	defer clear(btcOpen.Seed[:])
	ethOpen := ethSNFullOpenNative(c, v, ethPrev, keys[0])
	defer clear(ethOpen.Seed[:])
	if !ethSNFullBasket(v, btcOpen, ethSNFullTicker, bAmount, bGas) || !ethSNFullBasket(v, ethOpen, ethSNFullTicker, eAmount, eGas) {
		c.t.Fatal("destination wallets did not recover their exact F allocations")
	}
	btcView := ethSNFullView(c, q, btc, registry)
	btcReceiver := compactHDIn(c.t, 31, v.Context.Universe)
	btcData, _, btcBusiness, btcGas := ethSNFullMoveData(c, btcView, btcPrev, btcOpen, keys[1], btcReceiver, btc)
	btcStage, _, _, _ := x.publishBTCFullMove(btcData, btc)
	btcOpened := ethSNFullOpenHost(c, btcView, btcData, btcReceiver)
	defer clear(btcOpened.Seed[:])
	ethView := ethSNFullView(c, c.etQuery(), eth, registry)
	ethReceiver := compactHDIn(c.t, 32, v.Context.Universe)
	ethMove := x.buildETHFullMove(c.etQuery(), ethView, ethPrev, ethOpen, keys[0], ethReceiver, eth, seed)
	ethSNFullWaitHost(c, x, ethMove.stage)
	ethOpened := ethSNFullOpenHost(c, ethView, ethMove.previous.Carrier, ethReceiver)
	defer clear(ethOpened.Seed[:])
	if !ethSNFullBasket(btcView, btcOpened, ethSNFullTicker, btcBusiness, btcGas) ||
		!ethSNFullBasket(ethView, ethOpened, ethSNFullTicker, ethMove.stage.business, ethMove.stage.gas) {
		c.t.Fatal("BTC or ETH successor did not preserve the received F asset and debit its exact fee")
	}
	c.t.Logf("F departure %s confirmed, BTC successor %s, ETH successor %s", exit.txid, btcStage.host, ethMove.stage.host)
	return map[string]any{"source": exit.txid.String(), "source_block": exit.hash.String(), "satoshinet_fee": "0",
		"btc_source_output": btcID.String(), "btc_successor": btcStage.host, "btc_amount": bAmount.String(),
		"eth_source_output": ethID.String(), "eth_successor": ethMove.stage.host, "eth_amount": eAmount.String()}
}

func (x *ethSNStock) runMultiD3T(seed ethSNSeed, route assetRoute, ready ethSNBlock, prev *snwire.TxOut) map[string]any {
	c := x.owner
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	recv, next := etD3Actor(c, 3), etD3Actor(c, 4)
	coin := nativeTD3Fund(c, seed.btc.Genesis, false)[0]
	ethLock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(recv.addr))
	compactOK(c.t, err)
	ethScript, err := xwire.EncodeXAPDescendD3Script(eth, ethLock)
	compactOK(c.t, err)
	btcScript, err := xwire.EncodeXAPDescendD3Script(btc, xwire.AppendOutPoint(nil, coin.id))
	compactOK(c.t, err)
	btcAssets, ethAssets := prev.Assets.Clone(), prev.Assets.Clone()
	for i, a := range prev.Assets {
		btcAssets[i].Amount.Value = new(big.Int).Div(a.Amount.Value, big.NewInt(2))
		ethAssets[i].Amount.Value = new(big.Int).Sub(a.Amount.Value, btcAssets[i].Amount.Value)
	}

	// Put the BTC target after the ETH receipt to exercise the real source vout.
	outputs := []*snwire.TxOut{snwire.NewTxOut(0, ethAssets, ethScript), snwire.NewTxOut(0, btcAssets, btcScript)}
	in := snwire.OutPoint{Hash: route.reg.txid}
	q := etD3Wait(c, coin.birth, etD3Head(c, 2), ready.height, ready.hash, func(q indexapi.Query) bool {
		return nativeTD3InputOnChain(c, q, sn, []string{in.String()}, []bool{false})
	})
	view := etD3GasView(c, q, sn, seed.gas, c.network.Policy.Precision())
	gas := snscript.NativeXAPRegisteredAsset{
		Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, byte(sn)}, HostTxID: view.NativeDeployments["gas"].HostTxID},
		Precision:  view.Policy.Gas.Precision,
	}
	business := snscript.NativeXAPRegisteredAsset{
		Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, byte(sn)}, HostTxID: route.deploy.Host.HostTxID},
		Precision:  route.deploy.Terms.Precision,
	}
	previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{
		in: {Output: prev, Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{
			prev.Assets[0].Name: gas, prev.Assets[1].Name: business,
		}},
	}
	ctx := snwire.NativeXAPContext{Universe: view.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, byte(sn)}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	base, err := xapsdk.PrepareNativeTransfer(ctx, ready.height+1, []*snwire.TxIn{snwire.NewTxIn(&in, nil, nil)},
		outputs, previous, &gas, new(big.Int), new(big.Int), 0, limit)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, routeTReceiver)
	compactOK(c.t, err)
	full, err := wallet.SignNativeXAPTransparent(base, ctx, previous, snscript.SigHashDefault, limit)
	compactOK(c.t, err)
	tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	if len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != in || len(tx.TxOut) != len(outputs) {
		c.t.Fatal("signed departure changed the source input or output count")
	}
	for i, out := range tx.TxOut {
		if out.Value != 0 || !out.Assets.Equal(outputs[i].Assets) || !bytes.Equal(out.PkScript, outputs[i].PkScript) {
			c.t.Fatalf("signed departure changed output %d", i)
		}
	}
	c.t.Logf("broadcasting transparent multi-destination departure %s", full.TxID())
	c.etBroadcast(sn, full.FullBytes(), full.TxID().String())
	exit, child := x.mineMultiD3(tx, ready)
	ethID := snwire.OutPoint{Hash: full.TxID()}
	ethCut := etD3Head(c, 2)
	for _, side := range []*compactLive{c, x.coreIndex} {
		etD3Wait(side, coin.birth, ethCut, child.height, child.hash, func(q indexapi.Query) bool {
			return routeTNativeCut(side, q, exit) &&
				nativeTD3InputOnChain(side, q, sn, []string{in.String()}, []bool{true}) &&
				nativeTD3InputOnChain(side, q, btc, []string{coin.id.String()}, []bool{false}) &&
				nativeTD3InputOnChain(side, q, eth, []string{ethID.String()}, []bool{false})
		})
	}

	local := c.routeBTCSpend(seed, route.deploy, coin, outputs[1])
	var ethView txcore.View
	q = etD3Wait(c, etD3Head(c, 0), ethCut, child.height, child.hash, func(q indexapi.Query) bool {
		got, err := c.client.ETHDeAnchorOutput(c.ctx, q, eth, ethID, full.FullBytes())
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		if !ethAssets.Equal(got.Assets) || !bytes.Equal(got.PkScript, ethScript) {
			c.t.Fatal("Ethereum wallet read the wrong source output")
		}
		wrongID := snwire.OutPoint{Hash: ethID.Hash, Index: 1}
		_, err = c.client.ETHDeAnchorOutput(c.ctx, q, eth, wrongID, full.FullBytes())
		if !errors.Is(err, indexapi.ErrRequest) {
			c.t.Fatal("Ethereum wallet accepted the BTC output as an ETH receipt", err)
		}
		ethView, err = etD3GasViewAt(c, q, eth, seed.gas, view.Policy.Gas.Precision)
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	view.NativeAssets[route.deploy.Terms.Ticker] = txcore.Asset{Precision: route.deploy.Terms.Precision}
	view.NativeDeployments[route.deploy.Terms.Ticker] = route.deploy.Host
	desc, _, err := txcore.ProjectSatoshiD3TransparentTarget(view, eth, ethLock, ethAssets)
	compactOK(c.t, err)
	claim := etD3Want{id: envelope.OutPoint{Hash: envelope.TxID(ethID.Hash), Index: ethID.Index},
		child: child.hash, gas: view.NativeDeployments["gas"], precision: view.Policy.Gas.Precision,
		amount: ethAssets[0].Amount.Value, condition: ethLock}
	payment := etD3Pay(c, q, ethView, claim, recv, next, desc.PublicAssets)
	if !slices.Equal(payment.inputs, []envelope.OutPoint{claim.id}) || local.in != coin.id {
		c.t.Fatal("successors must consume their respective actual receipt")
	}
	btcTip, ethTip := etD3Head(c, 0), etD3Head(c, 2)
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.readETLocalT(payment, seed.gas)
		etD3Wait(side, btcTip, ethTip, child.height, child.hash, func(q indexapi.Query) bool {
			return local.check(side, q) &&
				nativeTD3InputOnChain(side, q, btc, []string{coin.id.String()}, []bool{true}) &&
				nativeTD3InputOnChain(side, q, eth, []string{ethID.String()}, []bool{true})
		})
	}
	c.t.Logf("transparent departure %s confirmed, BTC successor %s, ETH successor %s", exit.txid, local.tx.TxHash(), payment.host)
	return map[string]any{
		"source": exit.txid.String(), "source_block": exit.hash.String(),
		"input": in.String(), "satoshinet_fee": "0",
		"btc_source_output": snwire.OutPoint{Hash: exit.txid, Index: 1}.String(), "btc_target": coin.id.String(),
		"btc_successor": local.report(), "eth_source_output": ethID.String(),
		"eth_successor": payment.host, "eth_successor_output": payment.out.id.String(),
	}
}
