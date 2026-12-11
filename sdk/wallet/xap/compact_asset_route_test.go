//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"slices"

	assetcommon "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type assetRoute struct {
	report                              map[string]any
	deploy                              txcore.BTCPublicMintDeployment
	btcInput                            envelope.OutPoint
	reg, spend                          ethSNBlock
	ethOut, ethChild, ethIn, ethRespend ethSNBlock
	ethPayment                          etLocalTAction
	ethReturn                           ethSNHost
	btcBranches                         [2]routeTBTCBranch
	btcExport                           routeTBTCHop
	btcRegistration, btcChild           ethSNBlock
	finalETH                            etLocalTAction
}

const (
	routeTFirst  = 50
	routeTSecond = 75
	routeTBatch  = routeTFirst + routeTSecond
)

func (r assetRoute) check(c *compactLive, q indexapi.Query, terminal bool) bool {
	if !nativeTD3InputOnChain(c, q, c.chain(0), []string{r.btcInput.String()}, []bool{true}) {
		return false
	}
	snIDs := []string{r.reg.txid.String() + ":0", r.spend.txid.String() + ":0", r.spend.txid.String() + ":1"}
	status, err := c.client.TransactionStatus(c.ctx, c.chain(2), r.ethReturn.hash)
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if status.View == nil || !status.View.Equal(*q.ExpectedView) || status.XAPState == "awaiting_index" || status.XAPState == "pending" {
		return false
	}
	if status.XAPState != "accepted" {
		c.t.Fatalf("ETH return not accepted at the pinned view: %s", status.XAPState)
	}
	spent, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: r.ethRespend.txid.String()})
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
		return false // a cold ledger can still be installing the ETH-dependent spend
	}
	compactOK(c.t, err)
	if spent.System || spent.Chain != c.chain(1) || spent.HostTxID != r.ethRespend.txid.String() ||
		spent.Block.Height != r.ethRespend.height || spent.Block.Hash != r.ethRespend.hash.String() {
		c.t.Fatal("the final SatoshiNet transfer is not at its actual canonical host slot")
	}
	snIDs = append(snIDs, r.ethIn.txid.String()+":0", r.ethRespend.txid.String()+":0")
	return nativeTD3InputOnChain(c, q, c.chain(1), snIDs, []bool{true, terminal, true, true, terminal}) &&
		nativeTD3InputOnChain(c, q, c.chain(2), []string{r.ethPayment.inputs[0].String(), r.ethPayment.out.id.String()}, []bool{true, true}) &&
		(!terminal || r.checkBTCRoutes(c, q))
}

func (x *ethSNStock) startBusinessRoute(seed ethSNSeed, parent ethSNBlock) assetRoute {
	r, child, receipt := x.receiveBusinessT(seed, parent, seed.route)
	id := snwire.OutPoint{Hash: r.reg.txid}
	r.spend = x.spendRouteT(seed, r.deploy, child, id, receipt, routeTReceiver, []uint32{9, 10})
	r.report["satoshinet_transfer"], r.report["satoshinet_transfer_block"] = r.spend.txid.String(), r.spend.hash.String()
	r.report["satoshinet_branch_outputs"] = []string{r.spend.txid.String() + ":0", r.spend.txid.String() + ":1"}
	r.report["branch_business_amounts"] = []string{"50", "75"}
	x.runRouteETH(seed, r.deploy, &r)
	return r
}

const routeTReceiver = 8

func (x *ethSNStock) receiveBusinessT(seed ethSNSeed, parent ethSNBlock, fund xapsdk.BitcoinFeeInput) (assetRoute, ethSNBlock, *snwire.TxOut) {
	return x.receiveTickerT(seed, parent, fund, "routeasset")
}

func (x *ethSNStock) receiveTickerT(seed ethSNSeed, parent ethSNBlock, fund xapsdk.BitcoinFeeInput,
	ticker string) (assetRoute, ethSNBlock, *snwire.TxOut) {
	c := x.owner
	c.t.Helper()
	btc, sn := c.chain(0), c.chain(1)
	mint := c.issueBTCPaidBatch(fund, ticker, routeTBatch, 2)
	rawLocal, report := c.transferBTCPaidTo(mint, true)
	funding := xapsdk.BitcoinFeeInput{PreviousTransaction: rawLocal}
	base, local, input := c.etFundedBase(funding)
	q := c.etQuery()
	terms := etD3GasView(c, q, btc, seed.gas, c.network.Policy.Precision())
	projection, err := txcore.ReadBTCTransfer(local, 1, terms.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(projection.Body.Outputs) != 1 {
		c.t.Fatal("the receiving wallet must get one spendable local basket")
	}
	basket := projection.Body.Outputs[0].PublicAssets
	if len(basket) != 2 || basket[0].Ticker != "gas" || basket[1].Ticker != ticker ||
		basket[1].Amount.Cmp(mint.deploy.Terms.MintAmount) != 0 {
		c.t.Fatal("BTC transfer failed to carry the actual minted business batch")
	}
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(routeTReceiver))
	compactOK(c.t, err)
	prevFee := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: btc, Entries: len(basket)}
	outFees := []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1},
		{Tier: txcore.TierTransparent, SpendChain: sn, Entries: len(basket)},
	}
	fee, err := terms.Policy.QuoteTiered(envelope.Transfer, btc, terms.Height, []envelope.OutPoint{input},
		nativeMFees{input: prevFee}, outFees, new(big.Int))
	compactOK(c.t, err)
	// Keep enough authenticated GAS with the same business asset to fund
	// both later routes, returning all other GAS to the BTC sender.
	gas := basket[0]
	left := new(big.Int).Sub(gas.Amount, fee)
	gas.Amount = new(big.Int).Div(left, big.NewInt(2))
	change := basket[0]
	change.Amount = new(big.Int).Sub(left, gas.Amount)
	if gas.Amount.Sign() <= 0 || change.Amount.Sign() <= 0 {
		c.t.Fatal("the accepted local transfer leaves insufficient GAS for the cross-chain route")
	}
	body := txcore.TieredTransfer{
		Context: terms.Context, Inputs: []envelope.TxIn{{PreviousOutPoint: input, Sequence: base.TxIn[0].Sequence}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: base.TxOut[0].PkScript, PublicAssets: []txcore.TieredPublicAsset{change}},
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{gas, basket[1]}},
		}, Fee: fee, ExtraFee: new(big.Int),
	}
	wallet, err := xapsdk.NewHostWallet(c.root, nativeMRecvSub)
	compactOK(c.t, err)
	signed, source, err := c.client.SignBitcoinAssetExport(c.ctx, q, c.network, wallet, base, body,
		[]uint64{1, 0}, []xapsdk.BitcoinFeeInput{funding}, seed.gas, compactETFeeSat)
	compactOK(c.t, err)
	raw, block, accepted := c.mineNativeM2Tx(signed, *q.ExpectedView)
	if len(source.Inputs) != 1 || source.Inputs[0] != input || accepted.Actions[0].TxID != source.TxID.String() ||
		!bytes.Equal(accepted.Actions[0].Base, source.Base) || !bytes.Equal(c.etRawBitcoin(source.HostTxID.String()), raw) {
		c.t.Fatal("actual BTC export failed to consume the receiver's local transfer output")
	}
	anchor, err := xapsdk.BitcoinSatoshiNetAnchor(source, c.network.Budget.Bytes)
	compactOK(c.t, err)
	r := assetRoute{report: report, deploy: mint.deploy, btcInput: input}
	r.reg = x.member(int(parent.height+1), parent.hash, anchor.TxID(), anchor.FullBytes())
	c.etBTCDepth()
	child := x.plain(int(r.reg.height+1), r.reg.hash)
	btcHead, ethHead := etD3Head(c, 0), etD3Head(c, 2)
	id := snwire.OutPoint{Hash: anchor.TxID()}
	prev := routeAnchorT(c, btcHead, ethHead, child, btc, source.HostTxID.String(), input, id)
	if len(prev.Assets) != 2 || !bytes.Equal(prev.PkScript, lock) || prev.Assets[1].Name.Ticker != ticker ||
		prev.Assets[1].Amount.Value.Cmp(mint.deploy.Terms.MintAmount) != 0 {
		c.t.Fatal("the real SatoshiNet registration did not retain the issued business asset")
	}
	report["btc_export_host"], report["btc_export_block"] = source.HostTxID.String(), block
	report["registration"] = r.reg.txid.String()
	return r, child, prev
}

func routeAnchorT(c *compactLive, btc, eth indexapi.Frontier, child ethSNBlock, chain uint32,
	host string, spent envelope.OutPoint, target snwire.OutPoint) *snwire.TxOut {
	c.t.Helper()
	var out *snwire.TxOut
	etD3Wait(c, btc, eth, child.height, child.hash, func(q indexapi.Query) bool {
		if !nativeTD3InputOnChain(c, q, chain, []string{spent.String()}, []bool{true}) {
			return false
		}
		var err error
		out, err = c.client.AnchorOutput(c.ctx, q, chain, host, target)
		if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotFound) {
			return false
		}
		if err != nil {
			c.t.Fatalf("read registered native T output %s: %v", target, err)
		}
		return true
	})
	return out
}

func (x *ethSNStock) spendRouteT(seed ethSNSeed, deploy txcore.BTCPublicMintDeployment, parent ethSNBlock, id snwire.OutPoint,
	prev *snwire.TxOut, owner uint32, recipients []uint32) ethSNBlock {
	c := x.owner
	c.t.Helper()
	sn := c.chain(1)
	var terms txcore.View
	etD3Wait(c, etD3Head(c, 0), etD3Head(c, 2), parent.height, parent.hash, func(q indexapi.Query) bool {
		if !nativeTD3InputOnChain(c, q, sn, []string{id.String()}, []bool{false}) {
			return false
		}
		var err error
		terms, err = etD3GasViewAt(c, q, sn, seed.gas, c.network.Policy.Precision())
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	gasOnly := len(prev.Assets) == 1 && len(recipients) == 1
	if len(recipients) == 0 || len(recipients) > 2 || !gasOnly && len(prev.Assets) != 2 ||
		prev.Assets[0].Name.Ticker != "gas" || !gasOnly && prev.Assets[1].Name.Ticker != deploy.Terms.Ticker {
		c.t.Fatal("expected a positive GAS balance and the original business asset")
	}
	if len(recipients) == 2 && prev.Assets[1].Amount.Value.Cmp(big.NewInt(routeTBatch)) != 0 {
		c.t.Fatal("the two SatoshiNet recipients must split exactly the minted 125 units")
	}
	fact := func(host string, precision uint8) snscript.NativeXAPRegisteredAsset {
		return snscript.NativeXAPRegisteredAsset{Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: host}, Precision: precision}
	}
	gasFact := fact(terms.NativeDeployments["gas"].HostTxID, c.network.Policy.Precision())
	assets := map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{
		{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: "gas"}: gasFact,
	}
	if !gasOnly {
		assets[prev.Assets[1].Name] = fact(deploy.Host.HostTxID, deploy.Terms.Precision)
	}
	prevouts := map[snwire.OutPoint]snscript.NativeXAPPrevout{id: {Output: prev, Assets: assets}}
	xid := envelope.OutPoint{Hash: envelope.TxID(id.Hash), Index: id.Index}
	inFee := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: sn, Entries: len(prev.Assets)}
	outFees := make([]txcore.TieredFeeRecord, len(recipients))
	for i := range outFees {
		outFees[i] = inFee
	}
	netFee, err := terms.Policy.QuoteTiered(envelope.Transfer, sn, parent.height+1, []envelope.OutPoint{xid},
		nativeMFees{xid: inFee}, outFees, new(big.Int))
	compactOK(c.t, err)
	payout := prev.Assets.Clone()
	payout[0].Amount.Value = new(big.Int).Sub(payout[0].Amount.Value, netFee)
	if payout[0].Amount.Value.Sign() <= 0 {
		c.t.Fatal("SatoshiNet receiver could not pay the actual network fee")
	}
	var outs []*snwire.TxOut
	for i, account := range recipients {
		remainder := payout.Clone()
		for j := range remainder {
			half := new(big.Int).Div(payout[j].Amount.Value, big.NewInt(int64(len(recipients))))
			if i > 0 {
				half.Sub(payout[j].Amount.Value, half)
			}
			remainder[j].Amount.Value = half
		}
		if len(recipients) == 2 {
			remainder[1].Amount.Value = big.NewInt([2]int64{routeTFirst, routeTSecond}[i])
		}
		lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(account))
		compactOK(c.t, err)
		outs = append(outs, snwire.NewTxOut(0, remainder, lock))
	}
	ctx := snwire.NativeXAPContext{Universe: terms.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	max := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	draft, err := xapsdk.PrepareNativeTransfer(ctx, parent.height+1, []*snwire.TxIn{snwire.NewTxIn(&id, nil, nil)},
		outs, prevouts, &gasFact, netFee, new(big.Int), 0, max)
	if err != nil {
		c.t.Fatalf("build native T transfer of %s at height %d: %v", id, parent.height+1, err)
	}
	receiver, err := xapsdk.NewHostWallet(c.root, owner)
	compactOK(c.t, err)
	full, err := receiver.SignNativeXAPTransparent(draft, ctx, prevouts, snscript.SigHashDefault, max)
	if err != nil {
		c.t.Fatalf("sign native T transfer of %s: %v", id, err)
	}
	tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, max)
	compactOK(c.t, err)
	before, tip := x.tip()
	c.etBroadcast(sn, full.FullBytes(), full.TxID().String())
	block := x.mine(tx, before, tip)
	for _, node := range []*nativeMNode{x.boot, x.core} {
		_, confirmed, _ := nativeMSNBlock(c.t, node, int(block.height), block.hash.String())
		c.checkNativeFeePayout(confirmed, int32(block.height), 0, netFee)
	}
	return block
}

// Continue the Ethereum branch from the actual second SatoshiNet output.
func (x *ethSNStock) runRouteETH(seed ethSNSeed, deploy txcore.BTCPublicMintDeployment, r *assetRoute) {
	c := x.owner
	c.t.Helper()
	_, block, _ := nativeMSNBlock(c.t, x.boot, int(r.spend.height), r.spend.hash.String())
	id := snwire.OutPoint{Hash: r.spend.txid, Index: 1}
	prev := block.Transactions[r.spend.index].TxOut[id.Index]
	r.ethOut, r.ethChild, r.ethPayment = x.sendRouteETH(seed, deploy, r.spend, id, prev, 10)
	c.t.Logf("XAP lifecycle T: confirmed Ethereum local transfer H=%s", r.ethPayment.host)
	var returnView txcore.View
	q := c.readETLocalTWith(r.ethPayment, func(held indexapi.Query) error {
		origin := envelope.OutPoint{Hash: envelope.TxID(r.ethOut.txid)}
		if err := c.checkETLocalTSpent(held, []envelope.OutPoint{origin, r.ethPayment.out.id}, []bool{true, false}); err != nil {
			return fmt.Errorf("Spent: %w", err)
		}
		var err error
		returnView, err = etD3GasViewAt(c, held, c.chain(2), seed.gas, c.network.Policy.Precision())
		if err != nil {
			return fmt.Errorf("CompactPublicDeploymentView: %w", err)
		}
		return nil
	})
	r.returnRouteSN(seed, deploy, x, q, returnView, etD3Actor(c, 4), r.ethPayment.out)
}

func (x *ethSNStock) sendRouteETH(seed ethSNSeed, deploy txcore.BTCPublicMintDeployment, parent ethSNBlock,
	id snwire.OutPoint, prev *snwire.TxOut, owner uint32) (ethSNBlock, ethSNBlock, etLocalTAction) {
	c := x.owner
	c.t.Helper()
	eth, sn := c.chain(2), c.chain(1)
	recv, next := etD3Actor(c, 3), etD3Actor(c, 4)
	c.fundETLocalT(next.addr)
	lock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(recv.addr))
	compactOK(c.t, err)
	route, err := xwire.EncodeXAPDescendD3(eth, lock)
	compactOK(c.t, err)
	q := etD3Wait(c, etD3Head(c, 0), etD3Head(c, 2), parent.height, parent.hash, func(q indexapi.Query) bool {
		return nativeTD3InputOnChain(c, q, sn, []string{id.String()}, []bool{false})
	})
	v := etD3GasView(c, q, sn, seed.gas, c.network.Policy.Precision())
	gasDep := v.NativeDeployments["gas"]
	v.NativeDeployments[deploy.Terms.Ticker] = deploy.Host
	v.NativeAssets[deploy.Terms.Ticker] = txcore.Asset{Precision: deploy.Terms.Precision}
	prevFact := snscript.NativeXAPPrevout{Output: prev, Assets: make(map[snwire.AssetName]snscript.NativeXAPRegisteredAsset, len(prev.Assets))}
	for _, a := range prev.Assets {
		d := v.NativeDeployments[a.Name.Ticker]
		prevFact.Assets[a.Name] = snscript.NativeXAPRegisteredAsset{
			Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: d.HostTxID}, Precision: uint8(a.Amount.Precision)}
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	base, err := xapsdk.PrepareNativeDeAnchor(ctx, id, prev, route, limit)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, owner)
	compactOK(c.t, err)
	full, err := wallet.SignNativeXAPTransparent(base, ctx, map[snwire.OutPoint]snscript.NativeXAPPrevout{id: prevFact}, snscript.SigHashDefault, limit)
	compactOK(c.t, err)
	tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	before, tip := x.tip()
	c.etBroadcast(sn, full.FullBytes(), full.TxID().String())
	exit := x.mine(tx, before, tip)
	child := x.plain(int(exit.height+1), exit.hash)
	ethID := snwire.OutPoint{Hash: full.TxID()}
	var out *snwire.TxOut
	var ethView txcore.View
	q = etD3Wait(c, etD3Head(c, 0), etD3Head(c, 2), child.height, child.hash, func(q indexapi.Query) bool {
		if !nativeTD3InputOnChain(c, q, sn, []string{id.String()}, []bool{true}) {
			return false
		}
		var err error
		out, err = c.client.ETHDeAnchorOutput(c.ctx, q, eth, ethID, full.FullBytes())
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		if err != nil {
			c.t.Fatal("read the confirmed SatoshiNet departure on Ethereum", err)
		}
		ethView, err = etD3GasViewAt(c, q, eth, seed.gas, c.network.Policy.Precision())
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	if !prev.Assets.Equal(out.Assets) {
		c.t.Fatal("ETH wallet did not recover the complete business basket from the SatoshiNet departure")
	}
	desc, _, err := txcore.ProjectSatoshiD3TransparentTarget(v, eth, lock, out.Assets)
	compactOK(c.t, err)
	claim := etD3Want{id: envelope.OutPoint{Hash: envelope.TxID(ethID.Hash)}, child: child.hash,
		gas: gasDep, precision: c.network.Policy.Precision(), amount: desc.PublicAssets[0].Amount, condition: lock}
	return exit, child, etD3Pay(c, q, ethView, claim, recv, next, desc.PublicAssets)
}

func (r *assetRoute) returnRouteSN(seed ethSNSeed, deploy txcore.BTCPublicMintDeployment, x *ethSNStock, q indexapi.Query,
	view txcore.View, sender etLocalTActor, note etLocalTNote) {
	c := x.owner
	c.t.Helper()
	eth, sn := c.chain(2), c.chain(1)
	const recipient = 8
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(recipient))
	compactOK(c.t, err)
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, eth, view.Height, []envelope.OutPoint{note.id},
		etLocalTFeeInputs{note.id: {Tier: txcore.TierTransparent, SpendChain: eth, Entries: len(note.basket)}},
		[]txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: sn, Entries: len(note.basket)}}, new(big.Int))
	compactOK(c.t, err)
	basket := slices.Clone(note.basket)
	basket[0].Amount = new(big.Int).Sub(basket[0].Amount, fee)
	if basket[0].Amount.Sign() <= 0 {
		c.t.Fatal("ETH local output cannot fund the return from its own GAS")
	}
	body := txcore.TieredTransfer{Context: view.Context, Fee: fee, ExtraFee: new(big.Int),
		Inputs:  []envelope.TxIn{{PreviousOutPoint: note.id, Sequence: ^uint32(0)}},
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: lock, PublicAssets: basket}}}
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{sender.addr.Hex(), "pending"}, false, &nonce)
	intent, err := xapsdk.BuildETHTransparent(body, sender.addr, big.NewInt(1337), xapsdk.EthereumFeeBudget{
		Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxFeePerGas: big.NewInt(20e9),
		MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeeWei: big.NewInt(etLocalTMaxFee)}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, 4)
	compactOK(c.t, err)
	signed, err := wallet.SignEthereumIntent(c.ctx, intent, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	r.ethReturn = ethSNPublish(c, q, intent, sender.addr, signed.Bytes())
	c.t.Logf("XAP lifecycle T: confirmed Ethereum return H=%s", r.ethReturn.hash)
	etD3Wait(c, etD3Head(c, 0), indexapi.Frontier{Height: int64(r.ethReturn.block.Height), Hash: r.ethReturn.block.Hash},
		r.ethChild.height, r.ethChild.hash, func(q indexapi.Query) bool {
			host, err := c.client.TransactionStatus(c.ctx, eth, r.ethReturn.hash)
			if errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrChanged) {
				return false
			}
			compactOK(c.t, err)
			switch host.XAPState {
			case "pending", "awaiting_index":
				return false
			case "accepted":
				if host.View == nil || !host.View.Equal(*q.ExpectedView) {
					return false
				}
			}
			if host.XAPState != "accepted" || host.Block == nil || *host.Block != r.ethReturn.block || len(host.Actions) != 1 ||
				!slices.Equal(host.Actions[0].Inputs, []string{note.id.String()}) {
				c.t.Fatalf("the ETH export did not consume the prior Ethereum transfer: state=%s actions=%+v", host.XAPState, host.Actions)
			}
			return true
		})
	anchor, err := signed.SatoshiNetAnchor(view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	r.ethIn = x.member(int(r.ethChild.height+1), r.ethChild.hash, anchor.TxID(), anchor.FullBytes())
	child := x.plain(int(r.ethIn.height+1), r.ethIn.hash)
	frontier := etD3Head(c, 2)
	depth := ethSNDepth(c, etD3Actor(c, 3).addr, r.ethReturn, frontier, r.ethReturn.block.Height+128)
	id := snwire.OutPoint{Hash: anchor.TxID()}
	prev := routeAnchorT(c, etD3Head(c, 0), depth, child, eth, r.ethReturn.hash, note.id, id)
	if len(prev.Assets) != len(basket) || prev.Assets[1].Name.Ticker != deploy.Terms.Ticker || prev.Assets[1].Amount.Value.Cmp(basket[1].Amount) != 0 {
		c.t.Fatal("the ETH return did not carry the original business asset into SatoshiNet")
	}
	r.ethRespend = x.spendRouteT(seed, deploy, child, id, prev, recipient, []uint32{11})
	r.report["eth_branch"] = map[string]any{
		"satoshinet_export": r.ethOut.txid.String(), "satoshinet_export_block": r.ethOut.hash.String(),
		"ethereum_transfer": r.ethPayment.host, "ethereum_export": r.ethReturn.hash,
		"satoshinet_registration": r.ethIn.txid.String(), "satoshinet_transfer": r.ethRespend.txid.String(),
		"satoshinet_transfer_block": r.ethRespend.hash.String(),
	}
}
