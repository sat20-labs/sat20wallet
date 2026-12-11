//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/btcutil/psbt"
	btcwire "github.com/btcsuite/btcd/wire"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type ethSNMAnchor struct {
	host   ethSNHost
	source envelope.OutPoint
	native snwire.OutPoint
	base   []byte
	inputs []envelope.OutPoint
	fee    *big.Int
	block  ethSNBlock
	child  ethSNBlock
	depth  indexapi.Frontier
	output *snwire.TxOut
	script []byte
}

type ethSNMResult struct {
	ethSNMAnchor
	deploy      string
	trace       etSemiTrace
	spend       ethSNBlock
	gas         snwire.OutPoint
	btcBranch   snwire.OutPoint
	ethAmount   *big.Int
	exit        ethSNBlock
	final       ethSNBlock
	ethPay      etSemiAction
	reentry     ethSNMAnchor
	reentryGas  snwire.OutPoint
	reentryMove ethSNBlock
	btcExit     ethSNBlock
	btcTargets  [2]envelope.OutPoint
	btcMature   ethSNBlock
	btcReturn   ethSNMReturn
	splitExit   ethSNBlock
	splitMature ethSNBlock
	splitGas    snwire.OutPoint
	splitReturn ethSNMReturn
}

type ethSNMReturn struct {
	coins    []nativeTD3Coin
	previous [2]txcore.SemiPrevious
	opening  txcore.SemiOpening
}

type ethSNMReceipt struct {
	tx      *snwire.MsgTx
	block   ethSNBlock
	view    txcore.View
	keys    *xapsdk.PersonalKeys
	opening txcore.SemiOpening
	second  txcore.SemiOpening
	gas     snwire.OutPoint
}

type ethSNMExitInput struct {
	receipt  ethSNMReceipt
	parent   ethSNBlock
	business uint32
	gas      snwire.OutPoint
	gasOut   *snwire.TxOut
	owner    uint32
}

func ethSNRunM(c *compactLive, seed ethSNSeed, stock *ethSNStock, proofs etSemiProofs) ethSNMResult {
	c.t.Helper()
	payer := ethSNCheckSeed(c, seed)
	terms := asset.PublicDeployTerms{Ticker: "walletetsemi", Precision: 2, Supply: big.NewInt(125),
		MintAmount: big.NewInt(125), MintChain: c.chain(2), MintMode: txcore.TierAssetHidden}
	r := ethSNMResult{deploy: c.etDeployBusiness(seed.direct, terms, false)}
	q := c.etQuery()
	plain := ethSNDeploy(c, seed, q)
	mint, _, _ := ethSNMint(c, seed, q, payer, plain, etD3GasView(c, q, ethSNChain, seed.gas, 2))
	c.waitHeads()
	r.trace = c.runETSemi(proofs, r.deploy, mint.hash, seed.gas)
	_, moved := c.readETSemi(proofs, r.trace.move, seed.gas)
	c.t.Logf("XAP lifecycle M: BTC deployment %s, ETH mint %s and local transfer %s accepted", r.deploy, r.trace.mint.host, r.trace.move.host)
	a, b := c.etSemiActor(4), c.etSemiActor(5)
	before := moved.Outputs()
	gas := c.postETLocalT("route_m_gas_to_recipient", a, b.addr, []etLocalTNote{{id: r.trace.move.outs[1], owner: a.addr,
		basket: before[1].PublicAssets}}, seed.gas, 15)
	q = c.readETLocalT(gas, seed.gas)
	_, v := c.routeMSnapshot(proofs, q, seed.gas, r.deploy)
	owner := compactHDIn(c.t, 5, v.Context.Universe)
	open, err := txcore.OpenSemiGroup(v, moved.BodyBytes(), c.network.Budget.Bytes, 0, owner.ViewSecret)
	compactOK(c.t, err)
	if len(open) != 1 || len(open[0].Assets) != 1 || open[0].Assets[0].Name.Ticker != terms.Ticker ||
		open[0].Assets[0].Amount.Cmp(terms.MintAmount) != 0 {
		c.t.Fatal("ETH M export requires the original business asset received in the earlier local transfer")
	}
	defer clear(open[0].Seed[:])
	gasIn := c.etSemiSeed(seed.src, gas, v, b.addr, 680)
	previous := []txcore.EthereumSemiLocalInput{
		{SemiPrevious: txcore.SemiPrevious{ID: r.trace.move.outs[0], Context: v.Context, Num: 0, Output: before[0]}}, gasIn,
	}
	r.ethSNMAnchor = stock.anchorRouteM(seed, proofs, v, previous, open[0], 5, 12, seed.preseedChild)
	receipt := stock.spendRouteM(seed, proofs, terms.Ticker, terms.MintAmount, r.ethSNMAnchor, r.deploy, seed.route, 12, 13, 550, true)
	defer clear(receipt.opening.Seed[:])
	defer clear(receipt.second.Seed[:])
	r.spend, r.gas = receipt.block, receipt.gas
	r.btcBranch = snwire.OutPoint{Hash: receipt.block.txid, Index: 1}
	r.ethAmount = new(big.Int).Set(receipt.opening.Assets[0].Amount)
	stock.exitRouteM(seed, proofs, terms, &r, receipt.tx, receipt.view, receipt.keys, receipt.opening)
	stock.reenterRouteM(seed, proofs, terms, &r)
	stock.returnSplitBTC(seed, proofs, &r, receipt)
	return r
}

func (x *ethSNStock) anchorRouteM(seed ethSNSeed, proofs etSemiProofs, v txcore.View, previous []txcore.EthereumSemiLocalInput,
	open txcore.SemiOpening, actor, target uint32, parent ethSNBlock) ethSNMAnchor {
	c := x.owner
	c.t.Helper()
	q := c.etQuery()
	tip, ok := q.ExpectedView.Tip(v.Context.Chain)
	if !ok || tip.Height < 0 || v.Height != uint64(tip.Height)+1 {
		c.t.Fatal("Ethereum M export requires the current accepted predecessor view")
	}
	b := c.etSemiActor(actor)
	gasIn := previous[1]
	var r ethSNMAnchor
	r.inputs = []envelope.OutPoint{previous[0].ID, previous[1].ID}
	m := txcore.TieredFeeRecord{Tier: txcore.TierAssetHidden, SpendChain: c.chain(1), Entries: 1}
	t := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: 1}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, r.inputs,
		etLocalTFeeInputs{r.inputs[0]: {Tier: m.Tier, SpendChain: v.Context.Chain, Entries: 1}, r.inputs[1]: t},
		[]txcore.TieredFeeRecord{m, t}, new(big.Int))
	compactOK(c.t, err)
	r.fee = fee
	change := c.etSemiGasAmount(gasIn.Output, b.addr)
	change.Sub(change, r.fee)
	if change.Sign() <= 0 {
		c.t.Fatal("the ordinary ETH M recipient does not have enough Gas to export its business note")
	}
	gasOut := gasIn.Output
	gasOut.PublicAssets = slices.Clone(gasOut.PublicAssets)
	gasOut.PublicAssets[0].Amount = change
	body := txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(r.inputs), Fee: r.fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: m.Tier, SpendChain: m.SpendChain, EntryCount: 1}, gasOut}}
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(target))
	compactOK(c.t, err)
	r.script = lock
	receiver := compactHDIn(c.t, target, v.Context.Universe)
	viewKey, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	next := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: open.Assets}
	defer clear(next.Seed[:])
	owner := compactHDIn(c.t, actor, v.Context.Universe)
	data, err := proofs.move.BuildEthereumSemiSNTransfer(v, body, previous, [20]byte(b.addr), lock,
		viewKey.View, open, next, owner.SenderRecovery)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, actor)
	compactOK(c.t, err)
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{b.addr.Hex(), "pending"}, false, &nonce)
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1337), Nonce: ethQuantity(c.t, nonce), Gas: 250000,
		GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &b.addr, Value: new(big.Int), Data: data})
	signed, err := wallet.SignEthereumIntent(c.ctx, unsigned, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	r.host = ethSNPublish(c, q, unsigned, b.addr, signed.Bytes())
	ethSNHostProof(c, seed.src, r.host)
	c.t.Logf("XAP lifecycle M: confirmed Ethereum export H=%s height=%d", r.host.hash, r.host.block.Height)
	f, err := txcore.ParseEthereumSemiLocal(data, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	base, source, _, err := f.CanonicalBase(r.host.hash, [20]byte(b.addr), c.network.Slots, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	r.base, r.source = base, envelope.OutPoint{Hash: source}
	frame, err := signed.SatoshiNetSemiAnchor(v.Context, lock, c.network)
	compactOK(c.t, err)
	r.native = snwire.OutPoint{Hash: frame.TxID()}
	btc := etD3Head(c, 0)
	var eth indexapi.Frontier
	nativeTD3Wait(c, btc, int(parent.height), parent.hash, func(held indexapi.Query) bool {
		tip, ok := held.ExpectedView.Tip(c.chain(2))
		if !ok || !ethSNFrontierIncludes(tip, r.host.block) || !r.check(c, held, false) {
			return false
		}
		q, eth = held, tip
		return true
	})
	got, err := c.client.ETHSemiAnchorOutput(c.ctx, q, c.chain(2), r.host.hash, r.native, lock)
	if got != nil || !errors.Is(err, indexapi.ErrNotFound) {
		c.t.Fatal("ETH M virtual output was selectable before a real SatoshiNet registration", err)
	}
	r.block = x.member(int(parent.height+1), parent.hash, frame.TxID(), frame.BaseBytes())
	r.child = x.plain(int(r.block.height+1), r.block.hash)
	tick := ethcommon.HexToAddress(c.ethAddress)
	behind := ethSNDepth(c, tick, r.host, eth, r.host.block.Height+127)
	q = etD3Wait(c, btc, behind, r.child.height, r.child.hash, func(q indexapi.Query) bool { return r.check(c, q, false) })
	if q.ExpectedView.MatureBlock(c.chain(2), r.host.block) ||
		!q.ExpectedView.MatureBlock(c.chain(1), indexapi.TransactionBlock{Height: r.block.height, Hash: r.block.hash.String()}) {
		c.t.Fatal("ETH M H+127 check requires the confirmed SatoshiNet registration and one missing ETH confirmation")
	}
	got, err = c.client.ETHSemiAnchorOutput(c.ctx, q, c.chain(2), r.host.hash, r.native, lock)
	if got != nil || !errors.Is(err, indexapi.ErrNotReady) {
		c.t.Fatal("ETH M registration was selectable at H+127", err)
	}
	recovered, err := f.SatoshiNetSemiPayment(lock, c.network.Budget.Bytes)
	compactOK(c.t, err)
	slot, err := xwire.ResolveChainSlot(c.network.Slots, c.chain(1))
	compactOK(c.t, err)
	r.output, err = xwire.NewNativeXAPSemiOutput(lock, uint32(slot), recovered, c.network.Budget.Bytes)
	compactOK(c.t, err)
	r.depth = ethSNDepth(c, tick, r.host, behind, r.host.block.Height+128)
	etD3Wait(c, btc, r.depth, r.child.height, r.child.hash, func(q indexapi.Query) bool { return r.check(c, q, true) })
	c.t.Logf("XAP lifecycle M: actual SatoshiNet %s selectable at Ethereum H+128", r.native)
	return r
}

func (x *ethSNStock) fundRouteMGas(fund xapsdk.BitcoinFeeInput, r ethSNMAnchor, whole int64) (snwire.OutPoint, *snwire.TxOut, ethSNBlock) {
	c := x.owner
	c.t.Helper()
	btc, sn := c.chain(0), c.chain(1)
	base, _, input := c.etFundedBase(fund)
	funding := []xapsdk.BitcoinFeeInput{fund}
	q := c.etQuery()
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, q, c.network, base, funding, []envelope.OutPoint{input}, c.signer)
	compactOK(c.t, err)
	previous := facts.Previous[0]
	btcFee := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}
	snFee := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 1}
	fee, err := facts.TermsView.Policy.QuoteTiered(envelope.Transfer, btc, facts.TermsView.Height, []envelope.OutPoint{input},
		nativeMFees{input: btcFee}, []txcore.TieredFeeRecord{btcFee, snFee}, new(big.Int))
	compactOK(c.t, err)
	gas := previous.Output.PublicAssets[0]
	receiver, change := gas, gas
	receiver.Amount = c.etFixtureGas(whole)
	change.Amount = new(big.Int).Sub(gas.Amount, new(big.Int).Add(fee, receiver.Amount))
	if change.Amount.Sign() <= 0 {
		c.t.Fatal("BTC prerequisite does not fund the M receiver's native GAS")
	}
	body := txcore.TieredTransfer{Context: facts.TermsView.Context, Fee: fee, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: input, Sequence: base.TxIn[0].Sequence}}, Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: base.TxOut[0].PkScript, PublicAssets: []txcore.TieredPublicAsset{change}},
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: r.script, PublicAssets: []txcore.TieredPublicAsset{receiver}},
		}}
	host, source, err := c.client.SignBitcoinGasExport(c.ctx, q, c.network, c.signer, base, body, []uint64{1, 0}, funding, compactETFeeSat)
	compactOK(c.t, err)
	c.mineNativeM2Tx(host, *q.ExpectedView)
	anchor, err := xapsdk.BitcoinSatoshiNetAnchor(source, c.network.Budget.Bytes)
	compactOK(c.t, err)
	registration := x.member(int(r.child.height+1), r.child.hash, anchor.TxID(), anchor.FullBytes())
	c.etBTCDepth()
	child := x.plain(int(registration.height+1), registration.hash)
	id := snwire.OutPoint{Hash: anchor.TxID()}
	gasOut := routeAnchorT(c, etD3Head(c, 0), r.depth, child, btc, source.HostTxID.String(), input, id)
	if len(gasOut.Assets) != 1 || gasOut.Assets[0].Name.Ticker != "gas" ||
		gasOut.Assets[0].Amount.Value.Cmp(receiver.Amount) != 0 || !bytes.Equal(gasOut.PkScript, r.script) {
		c.t.Fatal("actual transparent GAS receipt differs from the M holder's BTC funding")
	}
	return id, gasOut, child
}

func (x *ethSNStock) spendRouteM(seed ethSNSeed, proofs etSemiProofs, ticker string, expected *big.Int, r ethSNMAnchor,
	deployment string, fund xapsdk.BitcoinFeeInput, owner, next uint32, gasWhole int64, split bool) ethSNMReceipt {
	c := x.owner
	c.t.Helper()
	id, gasOut, parent := x.fundRouteMGas(fund, r, gasWhole)
	_, ethView := c.routeMSnapshot(proofs, c.etQuery(), seed.gas, deployment)
	frame, err := txcore.ParseEthereumSemiLocal(r.host.input, ethView.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	keys := compactHDIn(c.t, owner, ethView.Context.Universe)
	opened, err := txcore.OpenSemiGroup(ethView, frame.BodyBytes(), c.network.Budget.Bytes, 0, keys.ViewSecret)
	compactOK(c.t, err)
	if len(opened) != 1 || len(opened[0].Assets) != 1 || opened[0].Assets[0].Name.Ticker != ticker ||
		opened[0].Assets[0].Amount.Cmp(expected) != 0 {
		c.t.Fatal("SatoshiNet M holder cannot recover its actual Ethereum-origin business balance")
	}
	defer clear(opened[0].Seed[:])
	q := c.etQuery()
	v := etD3GasView(c, q, c.chain(1), seed.gas, 2)
	v.Height = parent.height + 1
	v.NativeAssets[ticker], v.NativeDeployments[ticker] = ethView.NativeAssets[ticker], ethView.NativeDeployments[ticker]
	private, err := txcore.NativeSemiPrevious(envelope.OutPoint{Hash: envelope.TxID(r.native.Hash), Index: r.native.Index},
		ethView.Context, r.source.Index, v.Context.Chain, c.network.Slots, r.output, c.network.Budget.Bytes)
	compactOK(c.t, err)
	gas := txcore.SemiPrevious{ID: envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}, Context: v.Context, Num: id.Index,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: gasOut.PkScript,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: v.Policy.Gas.Precision, Amount: gasOut.Assets[0].Amount.Value}}}}
	nextKeys := compactHDIn(c.t, next, v.Context.Universe)
	nextReceiver, err := xapsdk.CompactRecipient(nextKeys)
	compactOK(c.t, err)
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(next))
	compactOK(c.t, err)
	opening := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: opened[0].Assets}
	defer clear(opening.Seed[:])
	var draft *snwire.NativeXAPFrame
	var proof []byte
	var btcKeys *xapsdk.PersonalKeys
	btcAmount := big.NewInt(50)
	if split {
		btcKeys = compactHDIn(c.t, 16, v.Context.Universe)
		btcRecipient, err := xapsdk.CompactRecipient(btcKeys)
		compactOK(c.t, err)
		btcLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(16))
		compactOK(c.t, err)
		ethEntry, btcEntry := opened[0].Assets[0], opened[0].Assets[0]
		ethEntry.Amount = new(big.Int).Sub(expected, btcAmount)
		btcEntry.Amount = btcAmount
		opening.Assets = []txcore.SemiEntry{ethEntry}
		other := txcore.SemiOpening{Index: 1, Seed: c.etSemiSeedBytes(), Assets: []txcore.SemiEntry{btcEntry}}
		defer clear(other.Seed[:])
		draft, proof, err = xapsdk.PrepareNativeSemiSplit(v, c.network.Slots, proofs.split, private, gas, lock,
			[2]xapsdk.NativeSemiRecipient{{PkScript: lock, View: nextReceiver.View, Opening: opening},
				{PkScript: btcLock, View: btcRecipient.View, Opening: other}}, keys.SenderRecovery, opened[0])
		compactOK(c.t, err)
		expected = ethEntry.Amount
	} else {
		draft, proof, err = xapsdk.PrepareNativeSemiTransfer(v, c.network.Slots, proofs.move, private, gas, lock, lock,
			nextReceiver.View, keys.SenderRecovery, opened[0], opening)
	}
	compactOK(c.t, err)
	gasFact := snscript.NativeXAPRegisteredAsset{Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2},
		HostTxID: v.NativeDeployments["gas"].HostTxID}, Precision: v.Policy.Gas.Precision}
	previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{r.native: {Output: r.output}, id: {Output: gasOut,
		Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{gasOut.Assets[0].Name: gasFact}}}
	wallet, err := xapsdk.NewHostWallet(c.root, owner)
	compactOK(c.t, err)
	slot, err := xwire.ResolveChainSlot(c.network.Slots, v.Context.Chain)
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	full, err := wallet.SignNativeXAPSemi(draft, ctx, previous, snscript.SigHashDefault, proof,
		min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes), slot)
	compactOK(c.t, err)
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	if split {
		mint, mintCtx := nativeMintDraft(c, tx, ticker)
		// Sign the altered Base with the actual M and GAS input owner.
		// The previous transfer proof only supplies the witness framing.
		rejected, err := wallet.SignNativeXAPSemi(mint, mintCtx, previous, snscript.SigHashDefault, proof,
			min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes), slot)
		compactOK(c.t, err)
		x.rejectNativeMint(rejected.FullBytes(), ticker, snwire.PrivacyModeSemi)
	}
	c.t.Logf("XAP lifecycle M: broadcasting native local payment %s", full.TxID())
	c.etBroadcast(c.chain(1), full.FullBytes(), full.TxID().String())
	block := x.mine(tx, int(parent.height), parent.hash)
	statement, err := txcore.PrepareNativeSemiStatement(v, []*txcore.SemiPrevious{&private, &gas}, full.BaseBytes(), c.network.Slots, c.network.Budget)
	compactOK(c.t, err)
	received, err := statement.OpenNativeSemiGroup(v, 0, nextKeys.ViewSecret)
	compactOK(c.t, err)
	if len(received) != 1 || len(received[0].Assets) != 1 || received[0].Assets[0].Name.Ticker != ticker ||
		received[0].Assets[0].Amount.Cmp(expected) != 0 || received[0].Seed != opening.Seed {
		c.t.Fatal("SatoshiNet M next wallet cannot open the exact mined payment")
	}
	var second txcore.SemiOpening
	if split {
		other, err := statement.OpenNativeSemiGroup(v, 1, btcKeys.ViewSecret)
		compactOK(c.t, err)
		if len(other) != 1 || other[0].Index != 1 || len(other[0].Assets) != 1 || other[0].Assets[0].Name.Ticker != ticker ||
			other[0].Assets[0].Amount.Cmp(btcAmount) != 0 {
			c.t.Fatal("the second wallet could not recover its actual M split output")
		}
		second = other[0]
	}
	return ethSNMReceipt{tx: tx, block: block, view: v, keys: nextKeys, opening: received[0], second: second, gas: id}
}

// Read both deployments from one view. Stable promotion can complete while the
// wallet is proving, but changing a host head or replay epoch invalidates it.
func (c *compactLive) routeMSnapshot(proofs etSemiProofs, at indexapi.Query, gas asset.Ref, host string) (indexapi.Status, txcore.View) {
	c.t.Helper()
	var status indexapi.Status
	var view txcore.View
	c.boundaryWait(func() bool {
		status = c.etSemiPins(proofs)
		checkWalletHeads(c, at.ExpectedView, &status.LiveView)
		d, err := c.etSemiDeployAt(status, host)
		if err == nil {
			view, err = c.etSemiViewAt(status, gas, d)
		}
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	return status, view
}

func (c *compactLive) routeMBTCView(proofs etSemiProofs, gas asset.Ref, deploy string) (indexapi.Query, txcore.View, xapsdk.BTCPublicDeploymentSnapshot) {
	c.t.Helper()
	var q indexapi.Query
	var view txcore.View
	var deployment xapsdk.BTCPublicDeploymentSnapshot
	btc := c.chain(0)
	c.boundaryWait(func() bool {
		status := c.etSemiPins(proofs)
		q = indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
		d, err := c.etReadDeployAt(status, deploy)
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		view, err = etD3GasViewAt(c, q, btc, gas, c.network.Policy.Precision())
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		tip, ok := q.ExpectedView.Tip(btc)
		if !ok || tip.Height < 0 {
			c.t.Fatal("the ready M snapshot has no canonical Bitcoin tip")
		}
		view.Height = uint64(tip.Height) + 1
		view.NativeDeployments[d.Terms.Ticker] = txcore.NativeDeployment{HostChain: d.Origin.Chain, HostTxID: d.Origin.HostTxID}
		view.NativeAssets[d.Terms.Ticker] = txcore.Asset{Precision: d.Terms.Precision}
		deployment = d
		return true
	})
	return q, view, deployment
}

func (x *ethSNStock) exitRouteM(seed ethSNSeed, proofs etSemiProofs, terms asset.PublicDeployTerms, r *ethSNMResult,
	previous *snwire.MsgTx, v txcore.View, owner *xapsdk.PersonalKeys, opening txcore.SemiOpening) {
	c := x.owner
	c.t.Helper()
	btc := etD3Head(c, 0)
	etD3Wait(c, btc, r.depth, r.spend.height, r.spend.hash, func(q indexapi.Query) bool {
		return r.ethSNMAnchor.check(c, q, false) && mNativeActionAccepted(c, q, r.spend) &&
			nativeTD3InputOnChain(c, q, c.chain(1), []string{r.native.String(), r.gas.String(), r.spend.txid.String() + ":0"},
				[]bool{true, true, false})
	})
	v.Height = r.spend.height + 1
	gasIndex := uint32(len(previous.TxOut) - 1)
	mID, gID := snwire.OutPoint{Hash: r.spend.txid}, snwire.OutPoint{Hash: r.spend.txid, Index: gasIndex}
	private, err := txcore.NativeSemiPrevious(envelope.OutPoint{Hash: envelope.TxID(mID.Hash)}, v.Context,
		0, v.Context.Chain, c.network.Slots, previous.TxOut[0], c.network.Budget.Bytes)
	compactOK(c.t, err)
	gasAsset := previous.TxOut[gasIndex].Assets[0]
	gas := txcore.SemiPrevious{ID: envelope.OutPoint{Hash: envelope.TxID(gID.Hash), Index: gID.Index}, Context: v.Context, Num: gID.Index,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: previous.TxOut[gasIndex].PkScript,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: v.Policy.Gas.Precision, Amount: gasAsset.Amount.Value}}}}
	a := c.etSemiActor(5)
	b := c.etSemiActor(4)
	aKeys := compactHDIn(c.t, 5, v.Context.Universe)
	bKeys := compactHDIn(c.t, 4, v.Context.Universe)
	aRecipient, err := xapsdk.CompactRecipient(aKeys)
	compactOK(c.t, err)
	bRecipient, err := xapsdk.CompactRecipient(bKeys)
	compactOK(c.t, err)
	toETH := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: opening.Assets}
	defer clear(toETH.Seed[:])
	frame, proof, err := xapsdk.PrepareNativeSemiETHExit(v, c.network.Slots, proofs.move, private, gas, [20]byte(a.addr),
		aRecipient.View, owner.SenderRecovery, opening, toETH)
	compactOK(c.t, err)
	gasFact := snscript.NativeXAPRegisteredAsset{Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2},
		HostTxID: v.NativeDeployments["gas"].HostTxID}, Precision: v.Policy.Gas.Precision}
	inputs := map[snwire.OutPoint]snscript.NativeXAPPrevout{mID: {Output: previous.TxOut[0]}, gID: {Output: previous.TxOut[gasIndex],
		Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{gasAsset.Name: gasFact}}}
	wallet, err := xapsdk.NewHostWallet(c.root, 13)
	compactOK(c.t, err)
	slot, err := xwire.ResolveChainSlot(c.network.Slots, v.Context.Chain)
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	full, err := wallet.SignNativeXAPSemi(frame, ctx, inputs, snscript.SigHashDefault, proof,
		min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes), slot)
	compactOK(c.t, err)
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	c.t.Logf("XAP lifecycle M: broadcasting native Ethereum exit %s", full.TxID())
	c.etBroadcast(c.chain(1), full.FullBytes(), full.TxID().String())
	r.exit = x.mine(tx, int(r.spend.height), r.spend.hash)
	r.final = x.plain(int(r.exit.height+1), r.exit.hash)
	q := etD3Wait(c, btc, r.depth, r.final.height, r.final.hash, func(q indexapi.Query) bool {
		return nativeTD3InputOnChain(c, q, c.chain(1), []string{private.ID.String(), gas.ID.String()}, []bool{true, true}) &&
			mNativeActionAccepted(c, q, r.exit)
	})
	status, ethV := c.routeMSnapshot(proofs, q, seed.gas, r.deploy)
	projection, err := txcore.PrepareNativeSemiStatement(v, []*txcore.SemiPrevious{&private, &gas}, full.BaseBytes(), c.network.Slots, c.network.Budget)
	compactOK(c.t, err)
	if !projection.IsExit() {
		c.t.Fatal("actual SatoshiNet export lost its M exit shape")
	}
	opened, err := projection.OpenNativeSemiGroup(v, 0, aKeys.ViewSecret)
	compactOK(c.t, err)
	if len(opened) != 1 || len(opened[0].Assets) != 1 || opened[0].Assets[0].Name.Ticker != terms.Ticker ||
		opened[0].Assets[0].Amount.Cmp(r.ethAmount) != 0 {
		c.t.Fatal("Ethereum receiver could not recover the business asset from the actual M exit")
	}
	defer clear(opened[0].Seed[:])
	hash := envelope.TxID(full.TxID())
	m, err := txcore.NativeSemiPrevious(envelope.OutPoint{Hash: hash}, v.Context, 0, ethV.Context.Chain, c.network.Slots, tx.TxOut[0], c.network.Budget.Bytes)
	compactOK(c.t, err)
	condition, err := txcore.EncodeEthereumEOACondition(ethV.Context.Chain, [20]byte(a.addr))
	compactOK(c.t, err)
	g := txcore.SemiPrevious{ID: envelope.OutPoint{Hash: hash, Index: 1}, Context: v.Context, Num: 1, Output: txcore.TieredTransferOutput{
		Tier: txcore.TierTransparent, SpendChain: ethV.Context.Chain, PublicCondition: condition, PublicAssets: gas.Output.PublicAssets,
	}}
	accepted := []txcore.EthereumSemiLocalInput{{SemiPrevious: m}, {SemiPrevious: g, Deployments: []txcore.NativeDeployment{ethV.NativeDeployments["gas"]}}}
	body := c.etSemiPlan(ethV, a.addr, accepted, envelope.Transfer)
	paid := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: opened[0].Assets}
	defer clear(paid.Seed[:])
	data, err := proofs.move.BuildEthereumSemiLocalTransfer(ethV, body, accepted, [20]byte(a.addr), [20]byte(b.addr),
		bRecipient.View, opened[0], paid, aKeys.SenderRecovery)
	compactOK(c.t, err)
	r.ethPay = c.postETSemi(proofs, status, ethV, a, b.addr, body, txcore.EthereumSemiLocalMove, data, bRecipient.View)
	_, moved := c.readETSemi(proofs, r.ethPay, seed.gas)
	got, err := txcore.OpenSemiGroup(ethV, moved.BodyBytes(), c.network.Budget.Bytes, 0, bKeys.ViewSecret)
	compactOK(c.t, err)
	if len(got) != 1 || len(got[0].Assets) != 1 || got[0].Assets[0].Name.Ticker != terms.Ticker || got[0].Assets[0].Amount.Cmp(r.ethAmount) != 0 {
		c.t.Fatal("the actual Ethereum local recipient did not recover the returned business asset")
	}
	clear(got[0].Seed[:])
	r.depth = etD3Head(c, 2)
}

func (x *ethSNStock) reenterRouteM(seed ethSNSeed, proofs etSemiProofs, terms asset.PublicDeployTerms, r *ethSNMResult) {
	c := x.owner
	c.t.Helper()
	_, moved := c.readETSemi(proofs, r.ethPay, seed.gas)
	_, v := c.routeMSnapshot(proofs, c.etQuery(), seed.gas, r.deploy)
	first, err := txcore.ParseEthereumSemiLocal(r.host.input, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	a, b := c.etSemiActor(5), c.etSemiActor(4)
	change := first.Outputs()[1]
	const gasFee = 15
	gas := c.postETLocalT("route_m_return_gas", a, b.addr, []etLocalTNote{{id: envelope.OutPoint{Hash: r.source.Hash, Index: 1},
		owner: a.addr, basket: change.PublicAssets}}, seed.gas, gasFee)
	c.readETLocalT(gas, seed.gas)
	_, v = c.routeMSnapshot(proofs, c.etQuery(), seed.gas, r.deploy)
	key := compactHDIn(c.t, 4, v.Context.Universe)
	open, err := txcore.OpenSemiGroup(v, moved.BodyBytes(), c.network.Budget.Bytes, 0, key.ViewSecret)
	compactOK(c.t, err)
	if len(open) != 1 || len(open[0].Assets) != 1 || open[0].Assets[0].Name.Ticker != terms.Ticker ||
		open[0].Assets[0].Amount.Cmp(r.ethAmount) != 0 {
		c.t.Fatal("Ethereum re-export must spend the earlier actual recipient's business note")
	}
	defer clear(open[0].Seed[:])
	got := c.etSemiGasAmount(change, a.addr)
	got.Sub(got, c.etFixtureGas(gasFee))
	whole, remainder := new(big.Int), new(big.Int)
	whole.QuoRem(got, c.etFixtureGas(1), remainder)
	if !whole.IsInt64() || remainder.Sign() != 0 {
		c.t.Fatal("the actual Ethereum Gas change is not an exact fixture quantity")
	}
	gasIn := c.etSemiSeed(seed.src, gas, v, b.addr, whole.Int64())
	previous := []txcore.EthereumSemiLocalInput{
		{SemiPrevious: txcore.SemiPrevious{ID: r.ethPay.outs[0], Context: v.Context, Num: 0, Output: moved.Outputs()[0]}}, gasIn,
	}
	r.reentry = x.anchorRouteM(seed, proofs, v, previous, open[0], 4, 14, r.final)
	// 45 GAS for each local spend, 445 for the two-output BTC export,
	// and 45 for the last ETH payment leave 20 GAS in the actual change.
	receipt := x.spendRouteM(seed, proofs, terms.Ticker, r.ethAmount, r.reentry, r.deploy, seed.returnGas, 14, 15, 600, false)
	defer clear(receipt.opening.Seed[:])
	r.reentryMove, r.reentryGas = receipt.block, receipt.gas
	r.btcExit, r.btcReturn = x.exitRouteMBTC(seed, proofs, ethSNMExitInput{receipt: receipt, parent: receipt.block,
		gas: snwire.OutPoint{Hash: receipt.block.txid, Index: 1}, gasOut: receipt.tx.TxOut[1], owner: 15})
	for i, coin := range r.btcReturn.coins {
		r.btcTargets[i] = coin.id
	}
	r.btcMature = x.plain(int(r.btcExit.height+1), r.btcExit.hash)
}

func (x *ethSNStock) returnSplitBTC(seed ethSNSeed, proofs etSemiProofs, r *ethSNMResult, receipt ethSNMReceipt) {
	c := x.owner
	c.t.Helper()
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(16))
	compactOK(c.t, err)
	id, gas, parent := x.fundRouteMGas(seed.splitGas, ethSNMAnchor{child: r.btcMature, depth: r.reentry.depth, script: lock}, 250)
	receipt.opening, receipt.keys = receipt.second, compactHDIn(c.t, 16, receipt.view.Context.Universe)
	r.splitGas = id
	r.splitExit, r.splitReturn = x.exitRouteMBTC(seed, proofs, ethSNMExitInput{receipt: receipt, parent: parent,
		business: 1, gas: id, gasOut: gas, owner: 16})
	r.splitMature = x.plain(int(r.splitExit.height+1), r.splitExit.hash)
}

func (x *ethSNStock) exitRouteMBTC(seed ethSNSeed, proofs etSemiProofs, in ethSNMExitInput) (ethSNBlock, ethSNMReturn) {
	coins := nativeTD3Fund(x.owner, seed.btc.Genesis, true)
	return x.exitRouteMBTCTo(proofs, in, coins, nativeTD3Sub, nil)
}

func (x *ethSNStock) exitRouteMBTCTo(proofs etSemiProofs, in ethSNMExitInput,
	coins []nativeTD3Coin, receiver uint32,
	prepare func(txcore.View, txcore.SemiPrevious, txcore.SemiPrevious, txcore.SemiOpening, txcore.SemiOpening) (*snwire.NativeXAPFrame, []byte, error)) (ethSNBlock, ethSNMReturn) {
	c := x.owner
	c.t.Helper()
	r := in.receipt
	btc := c.chain(0)
	var targets [2]envelope.OutPoint
	var routes [2][]byte
	for i, coin := range coins {
		targets[i] = coin.id
		var err error
		routes[i], err = xwire.EncodeBTCXAPDescendD3TM(btc, coin.id)
		compactOK(c.t, err)
	}
	v := r.view
	v.Height = in.parent.height + 1
	mID := snwire.OutPoint{Hash: r.block.txid, Index: in.business}
	gID := in.gas
	privateOut, gasOut := r.tx.TxOut[in.business], in.gasOut
	m, err := txcore.NativeSemiPrevious(envelope.OutPoint{Hash: envelope.TxID(mID.Hash), Index: mID.Index}, v.Context,
		mID.Index, v.Context.Chain, c.network.Slots, privateOut, c.network.Budget.Bytes)
	compactOK(c.t, err)
	a := gasOut.Assets[0]
	g := txcore.SemiPrevious{ID: envelope.OutPoint{Hash: envelope.TxID(gID.Hash), Index: gID.Index}, Context: v.Context, Num: gID.Index,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: gasOut.PkScript,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: a.Name.Ticker, Precision: v.Policy.Gas.Precision, Amount: a.Amount.Value}}}}
	keys := compactHDIn(c.t, receiver, v.Context.Universe)
	recipient, err := xapsdk.CompactRecipient(keys)
	compactOK(c.t, err)
	opening := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: r.opening.Assets}
	defer clear(opening.Seed[:])
	if prepare == nil {
		prepare = func(view txcore.View, private, gas txcore.SemiPrevious, spend, next txcore.SemiOpening) (*snwire.NativeXAPFrame, []byte, error) {
			return xapsdk.PrepareNativeSemiBTCExit(view, c.network.Slots, proofs.move, private, gas, routes[0], routes[1],
				recipient.View, r.keys.SenderRecovery, spend, next)
		}
	}
	draft, proof, err := prepare(v, m, g, r.opening, opening)
	compactOK(c.t, err)
	previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{mID: {Output: privateOut}, gID: {Output: gasOut,
		Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{a.Name: {
			Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: v.NativeDeployments["gas"].HostTxID},
			Precision:  v.Policy.Gas.Precision}}}}
	wallet, err := xapsdk.NewHostWallet(c.root, in.owner)
	compactOK(c.t, err)
	slot, err := xwire.ResolveChainSlot(c.network.Slots, v.Context.Chain)
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	full, err := wallet.SignNativeXAPSemi(draft, ctx, previous, snscript.SigHashDefault, proof,
		min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes), slot)
	compactOK(c.t, err)
	tx := new(snwire.MsgTx)
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	for i, out := range tx.TxOut {
		chain, id, err := xwire.ParseBTCXAPDescendD3Script(out.PkScript)
		if err != nil || chain != btc || id != targets[i] {
			c.t.Fatal("native M D3 changed its exact BTC target", err)
		}
	}
	c.t.Logf("XAP lifecycle M: broadcasting native Bitcoin exit %s", full.TxID())
	c.etBroadcast(c.chain(1), full.FullBytes(), full.TxID().String())
	b := x.mine(tx, int(in.parent.height), in.parent.hash)
	statement, err := txcore.PrepareNativeSemiStatement(v, []*txcore.SemiPrevious{&m, &g}, full.BaseBytes(), c.network.Slots, c.network.Budget)
	compactOK(c.t, err)
	received, err := statement.OpenNativeSemiGroup(v, 0, keys.ViewSecret)
	compactOK(c.t, err)
	if len(received) != 1 || len(received[0].Assets) != 1 || received[0].Assets[0].Name.Ticker != opening.Assets[0].Name.Ticker ||
		received[0].Assets[0].Amount.Cmp(opening.Assets[0].Amount) != 0 {
		c.t.Fatal("Bitcoin receiver cannot recover the exact business basket from the mined D3")
	}
	business, err := txcore.NativeSemiPrevious(targets[0], v.Context, 0, btc, c.network.Slots, tx.TxOut[0], c.network.Budget.Bytes)
	compactOK(c.t, err)
	business.ID = targets[0]
	gas := txcore.SemiPrevious{ID: targets[1], Context: envelope.Context{Universe: v.Context.Universe, Chain: btc}, Num: 1,
		Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: coins[1].out().PkScript,
			PublicAssets: g.Output.PublicAssets}}
	return b, ethSNMReturn{coins: coins, previous: [2]txcore.SemiPrevious{business, gas}, opening: received[0]}
}

type ethSNMBTCMove struct {
	tx      *btcwire.MsgTx
	checked txcore.BTCTransfer
	opening txcore.SemiOpening
}

func (c *compactLive) spendBTCReturn(r ethSNMReturn, gas asset.Ref, deploy string, proofs etSemiProofs, ownerIndex uint32) ethSNMBTCMove {
	_, v, _ := c.routeMBTCView(proofs, gas, deploy)
	return c.spendBTCReturnAt(v, r, proofs, ownerIndex)
}

func (c *compactLive) spendBTCReturnAt(v txcore.View, r ethSNMReturn, proofs etSemiProofs, ownerIndex uint32) ethSNMBTCMove {
	c.t.Helper()
	btc := c.chain(0)
	base := btcwire.NewMsgTx(2)
	t := txcore.TieredTransfer{Context: v.Context, ExtraFee: new(big.Int)}
	ids := make([]envelope.OutPoint, len(r.coins))
	fees := make(nativeMFees, len(ids))
	for i, coin := range r.coins {
		p := r.previous[i]
		ids[i] = coin.id
		base.AddTxIn(btcwire.NewTxIn(&coin.id, nil, nil))
		t.Inputs = append(t.Inputs, envelope.TxIn{PreviousOutPoint: coin.id, Sequence: base.TxIn[i].Sequence})
		fees[coin.id] = txcore.TieredFeeRecord{Tier: p.Output.Tier, SpendChain: btc, Entries: 1}
	}
	shape := []txcore.TieredFeeRecord{{Tier: txcore.TierAssetHidden, SpendChain: btc, Entries: 1}, {Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}}
	var err error
	t.Fee, err = v.Policy.QuoteTiered(envelope.Transfer, btc, v.Height, ids, fees, shape, t.ExtraFee)
	compactOK(c.t, err)
	recipient, owner := compactHDIn(c.t, 6, v.Context.Universe), compactHDIn(c.t, ownerIndex, v.Context.Universe)
	to, err := xapsdk.CompactRecipient(recipient)
	compactOK(c.t, err)
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(6))
	compactOK(c.t, err)
	payment, err := txcore.BTCSemiPayment(lock)
	compactOK(c.t, err)
	a := r.previous[1].Output.PublicAssets[0]
	a.Amount = new(big.Int).Sub(a.Amount, t.Fee)
	t.Outputs = []txcore.TieredTransferOutput{{Tier: txcore.TierAssetHidden, SpendChain: btc, PaymentCommitment: payment, EncryptionKey: to.View},
		{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{a}}}
	base.AddTxOut(btcwire.NewTxOut(r.coins[0].out().Value, lock))
	base.AddTxOut(btcwire.NewTxOut(r.coins[1].out().Value-compactETFeeSat, lock))
	next := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: r.opening.Assets}
	defer clear(next.Seed[:])
	budget := c.network.Budget
	body, err := txcore.EncodeSemiTransfer(v, t, txcore.Shape{Operation: envelope.Transfer, Inputs: []int{1, 1}, Outputs: []int{1, 1}},
		budget, owner.SenderRecovery, []txcore.SemiOpening{next})
	compactOK(c.t, err)
	vouts := []uint32{0, 1}
	raw, err := txcore.PackBTCTransfer(body, vouts, nil, budget.Bytes)
	compactOK(c.t, err)
	raw, err = proofs.move.AttachProof(v, r.previous[:], raw, map[envelope.OutPoint]txcore.SemiOpening{ids[0]: r.opening}, owner.SenderRecovery)
	compactOK(c.t, err)
	carrier, err := envelope.Decode(raw, budget.Bytes)
	compactOK(c.t, err)
	unsigned, err := xapsdk.BuildRegtestBitcoinTransfer(base, v.Context, body, vouts, carrier.Proofs, budget.Bytes)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, ownerIndex)
	compactOK(c.t, err)
	packet, err := psbt.NewFromUnsignedTx(unsigned)
	compactOK(c.t, err)
	for i, coin := range r.coins {
		packet.Inputs[i].NonWitnessUtxo, packet.Inputs[i].WitnessUtxo = coin.tx, coin.out()
	}
	signed, err := wallet.SignBitcoinPSBT(packet)
	compactOK(c.t, err)
	compactOK(c.t, psbt.MaybeFinalizeAll(signed))
	tx, err := psbt.Extract(signed)
	compactOK(c.t, err)
	checked, err := txcore.ReadBTCTransfer(tx, 2, v.Context, budget.Bytes)
	compactOK(c.t, err)
	if !bytes.Equal(checked.Payload, raw) {
		c.t.Fatal("signed BTC first spend did not retain the exact M carrier")
	}
	var witnessed bytes.Buffer
	compactOK(c.t, tx.Serialize(&witnessed))
	h := tx.TxHash().String()
	c.etBroadcast(btc, witnessed.Bytes(), h)
	c.mineBTC(h)
	c.waitHeads()
	status := c.etAccepted(btc, h)
	if len(status.Actions) != 1 || !slices.Equal(status.Actions[0].Inputs, etLocalTIDs(ids)) {
		c.t.Fatal("BTC title and actual carrier inputs did not match the D3 targets")
	}
	opened, err := txcore.OpenSemiGroup(v, checked.BodyBytes, budget.Bytes, 0, recipient.ViewSecret)
	compactOK(c.t, err)
	if len(opened) != 1 || len(opened[0].Assets) != 1 || opened[0].Assets[0].Amount.Cmp(next.Assets[0].Amount) != 0 {
		c.t.Fatal("independent BTC receiver could not open the actual first-spend successor")
	}
	return ethSNMBTCMove{tx: tx, checked: checked, opening: opened[0]}
}

func (x *ethSNStock) finishRouteMBTC(c *compactLive, seed ethSNSeed, proofs etSemiProofs, r ethSNMResult, move ethSNMBTCMove) (string, ethSNBlock, etSemiAction) {
	c.t.Helper()
	ctx := envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: c.chain(0)}
	source := ethSNMReturn{opening: move.opening}
	for i, vout := range move.checked.Vouts {
		id := envelope.OutPoint{Hash: move.tx.TxHash(), Index: vout}
		source.previous[i] = txcore.SemiPrevious{ID: id, Context: ctx, Num: uint32(i), Output: move.checked.Body.Outputs[i]}
		source.coins = append(source.coins, nativeTD3Coin{id: id, tx: move.tx})
	}
	if gas := source.previous[1].Output.PublicAssets[0].Amount; gas.Cmp(c.etFixtureGas(510)) != 0 {
		c.t.Fatalf("BTC M export requires 510 GAS on its confirmed local predecessor, got %s", gas)
	}
	return x.exportRouteMBTC(seed, proofs, r, source, 6, r.splitMature)
}

func (x *ethSNStock) exportRouteMBTC(seed ethSNSeed, proofs etSemiProofs, r ethSNMResult,
	source ethSNMReturn, ownerIndex uint32, parent ethSNBlock) (string, ethSNBlock, etSemiAction) {
	c := x.owner
	c.t.Helper()
	c.etBTCDepth()
	c.waitHeads()
	x.coreIndex.waitHeads()
	q, v, d := c.routeMBTCView(proofs, seed.gas, r.deploy)
	btc, eth := c.chain(0), c.chain(2)
	base := btcwire.NewMsgTx(2)
	var funding [2]xapsdk.BitcoinFeeInput
	previous := source.previous
	fees := make(nativeMFees, len(previous))
	var ids []envelope.OutPoint
	var inputTerms []envelope.TxIn
	var sats int64
	for i, coin := range source.coins {
		id, out := coin.id, previous[i].Output
		var rawPrev bytes.Buffer
		compactOK(c.t, coin.tx.Serialize(&rawPrev))
		funding[i] = xapsdk.BitcoinFeeInput{PreviousTransaction: rawPrev.Bytes(), OutputIndex: id.Index}
		base.AddTxIn(btcwire.NewTxIn(&id, nil, nil))
		inputTerms = append(inputTerms, envelope.TxIn{PreviousOutPoint: id, Sequence: base.TxIn[i].Sequence})
		ids = append(ids, id)
		fees[id] = txcore.TieredFeeRecord{Tier: out.Tier, SpendChain: btc, Entries: 1}
		sats += coin.out().Value
	}
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(ownerIndex))
	compactOK(c.t, err)
	base.AddTxOut(btcwire.NewTxOut(sats-compactETFeeSat, lock))
	owner := compactHDIn(c.t, ownerIndex, v.Context.Universe)
	a, b := c.etSemiActor(5), c.etSemiActor(4)
	aKeys, bKeys := compactHDIn(c.t, 5, v.Context.Universe), compactHDIn(c.t, 4, v.Context.Universe)
	to, err := xapsdk.CompactRecipient(aKeys)
	compactOK(c.t, err)
	condition, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(a.addr))
	compactOK(c.t, err)
	feeKinds := []txcore.TieredFeeRecord{{Tier: txcore.TierAssetHidden, SpendChain: eth, Entries: 1}, {Tier: txcore.TierTransparent, SpendChain: eth, Entries: 1}}
	extra := new(big.Int)
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, btc, v.Height, ids, fees, feeKinds, extra)
	compactOK(c.t, err)
	gas := previous[1].Output.PublicAssets[0]
	if fee.Cmp(c.etFixtureGas(445)) != 0 || gas.Amount == nil || gas.Amount.Cmp(new(big.Int).Add(fee, c.etFixtureGas(45))) <= 0 {
		c.t.Fatalf("BTC M export requires 445 GAS and enough change for the ETH spend, got %v and %s", gas.Amount, fee)
	}
	gas.Amount = new(big.Int).Sub(gas.Amount, fee)
	t := txcore.TieredTransfer{Context: v.Context, Inputs: inputTerms, Fee: fee, ExtraFee: extra,
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierAssetHidden, SpendChain: eth,
			PaymentCommitment: txcore.EthereumSemiLocalPayment([20]byte(a.addr)), EncryptionKey: to.View},
			{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: condition, PublicAssets: []txcore.TieredPublicAsset{gas}}}}
	opening := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: source.opening.Assets}
	defer clear(opening.Seed[:])
	budget := c.network.Budget
	body, err := txcore.EncodeSemiTransfer(v, t, txcore.Shape{Operation: envelope.Transfer, Inputs: []int{1, 1}, Outputs: []int{1, 1}},
		budget, owner.SenderRecovery, []txcore.SemiOpening{opening})
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, ownerIndex)
	compactOK(c.t, err)
	signed, err := c.client.SignBitcoinSemiETHExport(c.ctx, q, c.network, wallet, base, v, proofs.move, body,
		funding, previous, source.opening, owner.SenderRecovery, compactETFeeSat)
	compactOK(c.t, err)
	for i, id := range ids {
		if signed.TxIn[i].PreviousOutPoint != id {
			c.t.Fatal("signed BTC export changed the physical input", id)
		}
	}
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	h := signed.TxHash().String()
	c.t.Logf("Signed BTC M export %s", h)
	c.etBroadcast(btc, raw.Bytes(), h)
	c.mineBTC(h)
	c.etBTCDepth()
	c.waitHeads()
	x.coreIndex.waitHeads()
	reg, err := xapsdk.BitcoinSemiETHRegistration(v.Context, signed, 1, budget.Bytes)
	compactOK(c.t, err)
	var regRaw bytes.Buffer
	compactOK(c.t, reg.Serialize(&regRaw))
	rb := x.member(int(parent.height+1), parent.hash, reg.TxHash(), regRaw.Bytes())
	x.plain(int(rb.height+1), rb.hash)
	c.waitHeads()
	accepted := c.etAccepted(btc, h)
	if len(accepted.Actions) != 1 || !slices.Equal(accepted.Actions[0].Inputs, etLocalTIDs(ids)) {
		c.t.Fatal("BTC export did not debit the selected real BTC inputs")
	}
	p, err := indexapi.ParseTxID(accepted.Actions[0].TxID)
	compactOK(c.t, err)
	var s indexapi.Status
	var ethView txcore.View
	c.boundaryWait(func() bool {
		s = c.etSemiPins(proofs)
		d, err := c.etReadDeployAt(s, r.deploy)
		if err == nil {
			ethView, err = c.etSemiViewAt(s, seed.gas, d)
		}
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	wireBody, err := txcore.DecodeTieredTransfer(body, budget.Bytes)
	compactOK(c.t, err)
	opened, err := txcore.OpenSemiGroup(v, body, budget.Bytes, 0, aKeys.ViewSecret)
	compactOK(c.t, err)
	if len(opened) != 1 || len(opened[0].Assets) != 1 || opened[0].Assets[0].Amount.Cmp(r.ethAmount) != 0 {
		c.t.Fatal("ETH wallet did not recover the BTC-to-ETH payment")
	}
	defer clear(opened[0].Seed[:])
	inputs := []txcore.EthereumSemiLocalInput{
		{SemiPrevious: txcore.SemiPrevious{ID: envelope.OutPoint{Hash: p}, Context: v.Context, Output: wireBody.Outputs[0]}},
		{SemiPrevious: txcore.SemiPrevious{ID: envelope.OutPoint{Hash: p, Index: 1}, Context: v.Context, Num: 1, Output: wireBody.Outputs[1]},
			Deployments: []txcore.NativeDeployment{ethView.NativeDeployments["gas"]}},
	}
	pay := c.etSemiPlan(ethView, a.addr, inputs, envelope.Transfer)
	receiver, err := xapsdk.CompactRecipient(bKeys)
	compactOK(c.t, err)
	next := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: opened[0].Assets}
	defer clear(next.Seed[:])
	data, err := proofs.move.BuildEthereumSemiLocalTransfer(ethView, pay, inputs, [20]byte(a.addr), [20]byte(b.addr), receiver.View,
		opened[0], next, aKeys.SenderRecovery)
	compactOK(c.t, err)
	result := c.postETSemi(proofs, s, ethView, a, b.addr, pay, txcore.EthereumSemiLocalMove, data, receiver.View)
	_, paid := c.readETSemi(proofs, result, seed.gas)
	wantChange := new(big.Int).Sub(gas.Amount, c.etFixtureGas(45))
	if change := c.etSemiGasAmount(paid.Outputs()[1], a.addr); change.Cmp(wantChange) != 0 {
		c.t.Fatalf("final ETH M payment must leave %s GAS from the accepted Bitcoin export, got %s", wantChange, change)
	}
	final, err := txcore.OpenSemiGroup(ethView, paid.BodyBytes(), budget.Bytes, 0, bKeys.ViewSecret)
	compactOK(c.t, err)
	if len(final) != 1 || len(final[0].Assets) != 1 || final[0].Assets[0].Name.Ticker != d.Terms.Ticker || final[0].Assets[0].Amount.Cmp(r.ethAmount) != 0 {
		c.t.Fatal("the final ETH wallet did not recover the same half-private asset")
	}
	clear(final[0].Seed[:])
	return h, rb, result
}

func mNativeActionAccepted(c *compactLive, q indexapi.Query, b ethSNBlock) bool {
	c.t.Helper()
	page, ok := nativeTD3Page(c, q, c.chain(1), b.height, b.hash.String())
	if !ok || page.TotalFee != "0" {
		return false
	}
	x, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: b.txid.String()})
	if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) || errors.Is(err, indexapi.ErrChanged) {
		return false
	}
	compactOK(c.t, err)
	return !x.System && x.Chain == c.chain(1) && x.HostTxID == b.txid.String() && x.Block.Height == b.height && x.Block.Hash == b.hash.String()
}

func (r ethSNMAnchor) check(c *compactLive, q indexapi.Query, registered bool) bool {
	c.t.Helper()
	host, err := c.client.TransactionStatus(c.ctx, c.chain(2), r.host.hash)
	if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrChanged) {
		return false
	}
	compactOK(c.t, err)
	if host.XAPState == "pending" || host.XAPState == "awaiting_index" {
		return false
	}
	ids := etLocalTIDs(r.inputs)
	if host.HostState != "mined" || host.XAPState != "accepted" || host.Block == nil || *host.Block != r.host.block || len(host.Actions) != 1 ||
		host.Actions[0].TxID != r.source.Hash.String() || !slices.Equal(host.Actions[0].Inputs, ids) ||
		!bytes.Equal(host.Actions[0].Base, r.base) || !bytes.Equal(host.Actions[0].Envelope, r.host.input) {
		c.t.Fatalf("ETH M export differs from the actual accepted host or earlier local transfer: state=%s actions=%+v", host.XAPState, host.Actions)
	}
	if host.View == nil || !host.View.Equal(*q.ExpectedView) {
		return false
	}
	page, ok := nativeTD3Page(c, q, c.chain(2), r.host.block.Height, r.host.block.Hash)
	if !ok || page.TotalFee != r.fee.String() || !nativeTD3InputOnChain(c, q, c.chain(2), ids, []bool{true, true}) {
		return false
	}
	if !registered {
		return true
	}
	if !q.ExpectedView.MatureBlock(c.chain(2), r.host.block) {
		return false
	}
	o, err := c.client.ETHSemiAnchorOutput(c.ctx, q, c.chain(2), r.host.hash, r.native, r.script)
	if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) || errors.Is(err, indexapi.ErrChanged) {
		return false
	}
	compactOK(c.t, err)
	if !reflect.DeepEqual(o, r.output) {
		c.t.Fatal("the mature SatoshiNet M output differs from the actual ETH commitment, recovery or payment lock")
	}
	return true
}

func (r ethSNMResult) check(c *compactLive, q indexapi.Query) bool {
	c.t.Helper()
	if !r.ethSNMAnchor.check(c, q, false) || !r.reentry.check(c, q, false) {
		return false
	}
	ids := []string{r.native.String(), r.gas.String(), r.spend.txid.String() + ":0", r.btcBranch.String()}
	if !mNativeActionAccepted(c, q, r.spend) || !mNativeActionAccepted(c, q, r.exit) ||
		!nativeTD3InputOnChain(c, q, c.chain(1), ids, []bool{true, true, true, true}) {
		return false
	}
	if !mNativeActionAccepted(c, q, r.reentryMove) ||
		!nativeTD3InputOnChain(c, q, c.chain(1), []string{r.reentry.native.String(), r.reentryGas.String(), r.reentryMove.txid.String() + ":0"},
			[]bool{true, true, true}) || !mNativeActionAccepted(c, q, r.btcExit) ||
		!mNativeActionAccepted(c, q, r.splitExit) ||
		!nativeTD3InputOnChain(c, q, c.chain(1), []string{r.reentryMove.txid.String() + ":1", r.splitGas.String()}, []bool{true, true}) {
		return false
	}
	ethBlock, ok := nativeTD3Page(c, q, c.chain(2), r.ethPay.block.Height, r.ethPay.block.Hash)
	return ok && len(ethBlock.Actions) == 1 && ethBlock.TotalFee == r.ethPay.fee.String() &&
		ethBlock.Actions[0].TxID == r.ethPay.p.String() &&
		nativeTD3InputOnChain(c, q, c.chain(2), etLocalTIDs(r.ethPay.inputs), []bool{true, true})
}
