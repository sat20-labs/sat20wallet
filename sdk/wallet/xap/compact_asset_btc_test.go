//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/btcutil/psbt"
	btcwire "github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type routeTBTCHop struct {
	tx         *btcwire.MsgTx
	block      indexapi.TransactionBlock
	at, slot   uint32
	p          envelope.TxID
	in, out    envelope.OutPoint
	base, data []byte
	fee        *big.Int
	basket     []txcore.TieredPublicAsset
}

type routeTBTCBranch struct {
	in          snwire.OutPoint
	exit, child ethSNBlock
	target      envelope.OutPoint
	firstPrefix indexapi.Frontier
	local       routeTBTCHop
}

func (x *ethSNStock) finishRouteBTC(seed ethSNSeed, r *assetRoute, independent *compactLive) {
	c := x.owner
	c.t.Helper()
	r.btcBranches[0] = x.routeBTCBranch(seed, r.deploy, r.spend, independent, 0, 9, routeTFirst)
	r.btcBranches[1] = x.routeBTCBranch(seed, r.deploy, r.ethRespend, independent, 0, 11, routeTSecond)
	x.routeBTCETH(seed, r)
	steps := make([]map[string]any, len(r.btcBranches))
	for i, b := range r.btcBranches {
		steps[i] = map[string]any{"business_amount": b.local.basket[1].Amount.String(), "satoshinet_input": b.in.String(),
			"d3": b.exit.txid.String(), "d3_block": b.exit.hash.String(), "d3_slot": b.exit.index, "d3_child": b.child.hash.String(),
			"bitcoin_target": b.target.String(), "first_binding_btc_prefix": b.firstPrefix, "bitcoin_local": b.local.report()}
	}
	r.report["btc_branches"] = steps
	r.report["btc_to_eth"] = map[string]any{"bitcoin_export": r.btcExport.report(), "registration": r.btcRegistration.txid.String(),
		"registration_block": r.btcRegistration.hash.String(), "registration_slot": r.btcRegistration.index,
		"registration_child": r.btcChild.hash.String(), "ethereum_host": r.finalETH.host,
		"ethereum_block": r.finalETH.block, "ethereum_output": r.finalETH.out.id.String(),
		"ethereum_fee": r.finalETH.fee.String(), "ethereum_fee_wei": r.finalETH.nativeFee.String(),
		"business_amount": r.finalETH.out.basket[1].Amount.String(), "gas": r.finalETH.out.basket[0].Amount.String()}
}

func (h routeTBTCHop) report() map[string]any {
	return map[string]any{"host": h.tx.TxHash().String(), "xap": h.p.String(), "block": h.block, "slot": h.slot,
		"carrier": h.at, "input": h.in.String(), "output": h.out.String(), "fee": h.fee.String(),
		"gas": h.basket[0].Amount.String(), "business": h.basket[1].Amount.String()}
}

func (x *ethSNStock) routeBTCBranch(seed ethSNSeed, deploy txcore.BTCPublicMintDeployment, birth ethSNBlock,
	independent *compactLive, vout, owner uint32, amount int64) routeTBTCBranch {
	c := x.owner
	c.t.Helper()
	btc, sn := c.chain(0), c.chain(1)
	coin := nativeTD3Fund(c, seed.btc.Genesis, false)[0]
	x.coreIndex.waitHeads()
	independent.waitHeads()
	btcCut := etD3Head(c, 0)
	if btcCut != coin.birth {
		c.t.Fatal("D3 first binding must start at the target's actual BTC funding block")
	}
	_, block, _ := nativeMSNBlock(c.t, x.boot, int(birth.height), birth.hash.String())
	prev := block.Transactions[birth.index].TxOut[vout]
	if len(prev.Assets) != 2 || prev.Assets[1].Name.Ticker != deploy.Terms.Ticker || prev.Assets[1].Amount.Value.Cmp(big.NewInt(amount)) != 0 {
		c.t.Fatal("BTC departure must carry its exact share of the original transparent asset", amount)
	}
	in := snwire.OutPoint{Hash: birth.txid, Index: vout}
	route, err := xwire.EncodeBTCXAPDescendD3TM(btc, coin.id)
	compactOK(c.t, err)
	q := c.etQuery()
	view := etD3GasView(c, q, sn, seed.gas, c.network.Policy.Precision())
	gas := view.NativeDeployments["gas"]
	previous := map[snwire.OutPoint]snscript.NativeXAPPrevout{in: {Output: prev, Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{
		prev.Assets[0].Name: {Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: gas.HostTxID}, Precision: view.Policy.Gas.Precision},
		prev.Assets[1].Name: {Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: deploy.Host.HostTxID}, Precision: deploy.Terms.Precision},
	}}}
	ctx := snwire.NativeXAPContext{Universe: view.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	base, err := xapsdk.PrepareNativeDeAnchor(ctx, in, prev, route, limit)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, owner)
	compactOK(c.t, err)
	full, err := wallet.SignNativeXAPTransparent(base, ctx, previous, snscript.SigHashDefault, limit)
	compactOK(c.t, err)
	tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	chain, target, err := xwire.ParseBTCXAPDescendD3Script(tx.TxOut[0].PkScript)
	if err != nil || chain != btc || target != coin.id || !tx.TxOut[0].Assets.Equal(prev.Assets) || len(tx.TxOut) != 1 {
		c.t.Fatal("signed transparent departure changed the exact BTC OutPoint or basket", err)
	}
	before, tip := x.tip()
	c.t.Logf("XAP lifecycle T: broadcasting Bitcoin departure %s for %d units", full.TxID(), amount)
	c.etBroadcast(sn, full.FullBytes(), full.TxID().String())
	exit := x.mine(tx, before, tip)
	child := x.plain(int(exit.height+1), exit.hash)
	ethCut := etD3Head(c, 2)
	for _, side := range []*compactLive{c, x.coreIndex, independent} {
		etD3Wait(side, btcCut, ethCut, child.height, child.hash, func(q indexapi.Query) bool {
			return routeTNativeCut(side, q, exit) && nativeTD3InputOnChain(side, q, sn, []string{in.String()}, []bool{true}) &&
				nativeTD3InputOnChain(side, q, btc, []string{coin.id.String()}, []bool{false})
		})
	}
	if etD3Head(c, 0) != btcCut {
		c.t.Fatal("the BTC prefix changed before all Indexers observed the first binding")
	}
	var targetOut any
	regtestRPC(c.t, c.btc, "gettxout", []any{coin.id.Hash.String(), coin.id.Index, false}, false, &targetOut)
	if targetOut == nil {
		c.t.Fatal("the bound Bitcoin OutPoint was already consumed before its signed local spend")
	}
	local := c.routeBTCSpend(seed, deploy, coin, tx.TxOut[0])
	regtestRPC(c.t, c.btc, "gettxout", []any{coin.id.Hash.String(), coin.id.Index, false}, false, &targetOut)
	if targetOut != nil {
		c.t.Fatal("the actual Bitcoin host did not consume the D3 target")
	}
	return routeTBTCBranch{in: in, exit: exit, child: child, target: coin.id, firstPrefix: btcCut, local: local}
}

func (c *compactLive) routeBTCSpend(seed ethSNSeed, deploy txcore.BTCPublicMintDeployment, coin nativeTD3Coin, source *snwire.TxOut) routeTBTCHop {
	c.t.Helper()
	btc := c.chain(0)
	q := c.etQuery()
	view := etD3GasView(c, q, btc, seed.gas, c.network.Policy.Precision())
	view.NativeAssets[deploy.Terms.Ticker] = txcore.Asset{Precision: deploy.Terms.Precision}
	view.NativeDeployments[deploy.Terms.Ticker] = deploy.Host
	input := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: coin.out().PkScript}
	for _, a := range source.Assets {
		input.PublicAssets = append(input.PublicAssets, txcore.TieredPublicAsset{Ticker: a.Name.Ticker, Precision: uint8(a.Amount.Precision), Amount: a.Amount.Value})
	}
	const owner = 6
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(owner))
	compactOK(c.t, err)
	base := btcwire.NewMsgTx(2)
	base.AddTxIn(btcwire.NewTxIn(&coin.id, nil, nil))
	base.AddTxOut(btcwire.NewTxOut(coin.out().Value-compactETFeeSat, lock))
	body := routeTBTCBody(c, view, coin.id, base.TxIn[0].Sequence, btc, lock, input.PublicAssets)
	data, err := txcore.EncodeTieredTransfer(body, c.network.Budget.Bytes)
	compactOK(c.t, err)
	draft, err := xapsdk.BuildRegtestBitcoinTransfer(base, view.Context, data, []uint32{0}, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, nativeTD3Sub)
	compactOK(c.t, err)
	packet, err := psbt.NewFromUnsignedTx(draft)
	compactOK(c.t, err)
	packet.Inputs[0].NonWitnessUtxo, packet.Inputs[0].WitnessUtxo = coin.tx, coin.out()
	signed, err := wallet.SignBitcoinPSBT(packet)
	compactOK(c.t, err)
	compactOK(c.t, psbt.MaybeFinalizeAll(signed))
	tx, err := psbt.Extract(signed)
	compactOK(c.t, err)
	checked, err := txcore.ReadBTCTransfer(tx, 1, view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	prior := txcore.BTCMixedTransparentPrevious{Record: txcore.SemiPrevious{ID: coin.id, Context: view.Context, Output: input},
		PkScript: coin.out().PkScript, Physical: true}
	fee, err := txcore.VerifyBTCLocalTransparentTransfer(view, []txcore.BTCMixedTransparentPrevious{prior}, checked.Payload, c.network.Budget)
	compactOK(c.t, err)
	common, err := txcore.ReconstructBTCTransparentTransaction(tx, 1, view.Context, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	frame, err := common.BuildFrame(nil, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	p, ids, err := checked.CanonicalTransparentIDs(view.Context, tx.TxHash(), frame.BaseBytes(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(ids) != 1 || ids[0] != (envelope.OutPoint{Hash: tx.TxHash()}) || p == tx.TxHash() || fee.Cmp(body.Fee) != 0 ||
		!bytes.Equal(checked.BodyBytes, data) || tx.TxIn[0].PreviousOutPoint != coin.id || !tx.HasWitness() ||
		coin.out().Value-tx.TxOut[0].Value != compactETFeeSat {
		c.t.Fatal("local BTC spend altered the signed target, physical successor or fee")
	}
	h := routeTBTCHop{tx: tx, at: 1, p: p, in: coin.id, out: ids[0], base: frame.BaseBytes(), data: checked.Payload,
		fee: fee, basket: body.Outputs[0].PublicAssets}
	h.mine(c, seed, q)
	return h
}

func routeTBTCBody(c *compactLive, v txcore.View, in envelope.OutPoint, seq, target uint32, lock []byte,
	basket []txcore.TieredPublicAsset) txcore.TieredTransfer {
	c.t.Helper()
	record := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: len(basket)}
	out := record
	out.SpendChain = target
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, []envelope.OutPoint{in},
		nativeMFees{in: record}, []txcore.TieredFeeRecord{out}, new(big.Int))
	compactOK(c.t, err)
	remain := slices.Clone(basket)
	remain[0].Amount = new(big.Int).Sub(remain[0].Amount, fee)
	if remain[0].Ticker != "gas" || fee.Sign() <= 0 || remain[0].Amount.Sign() <= 0 {
		c.t.Fatal("the real transparent BTC basket cannot fund its transfer")
	}
	return txcore.TieredTransfer{Context: v.Context, Fee: fee, ExtraFee: new(big.Int),
		Inputs:  []envelope.TxIn{{PreviousOutPoint: in, Sequence: seq}},
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: target, PublicCondition: lock, PublicAssets: remain}}}
}

func (h *routeTBTCHop) mine(c *compactLive, seed ethSNSeed, q indexapi.Query) {
	c.t.Helper()
	_, hash, accepted := c.mineNativeM2Tx(h.tx, *q.ExpectedView)
	h.block = *accepted.Block
	_, txs := nativeMBTCBlock(c, seed.btc.Genesis, h.block.Height, hash)
	for i, tx := range txs {
		if tx.TxHash() == h.tx.TxHash() && tx.WitnessHash() == h.tx.WitnessHash() {
			h.slot = uint32(i)
			break
		}
	}
	if h.slot == 0 || !h.matches(accepted) {
		c.t.Fatal("Bitcoin accepted different H/W, carrier, input or output")
	}
}

func (h routeTBTCHop) matches(r indexapi.TransactionResponse) bool {
	if r.Block == nil || *r.Block != h.block || r.HostState != "mined" || r.XAPState != "accepted" || len(r.Actions) != 1 {
		return false
	}
	a := r.Actions[0]
	return r.HostTxID == h.tx.TxHash().String() && a.Index == h.at && a.TxID == h.p.String() &&
		bytes.Equal(a.Base, h.base) && bytes.Equal(a.Envelope, h.data) &&
		slices.Equal(a.Inputs, []string{h.in.String()}) && slices.Equal(a.SUTXOIDs, []string{h.out.String()})
}

func (x *ethSNStock) routeBTCETH(seed ethSNSeed, r *assetRoute) {
	c := x.owner
	c.t.Helper()
	btc, eth := c.chain(0), c.chain(2)
	local := r.btcBranches[1].local
	c.etBTCDepth()
	x.coreIndex.waitHeads()
	q := c.etQuery()
	view := etD3GasView(c, q, btc, seed.gas, c.network.Policy.Precision())
	const sender = 6
	from, to := etD3Actor(c, 3), etD3Actor(c, 4)
	lock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(from.addr))
	compactOK(c.t, err)
	base := btcwire.NewMsgTx(2)
	base.AddTxIn(btcwire.NewTxIn(&local.out, nil, nil))
	native := local.tx.TxOut[local.out.Index]
	base.AddTxOut(btcwire.NewTxOut(native.Value-compactETFeeSat, native.PkScript))
	body := routeTBTCBody(c, view, local.out, base.TxIn[0].Sequence, eth, lock, local.basket)
	wallet, err := xapsdk.NewHostWallet(c.root, sender)
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, local.tx.Serialize(&raw))
	tx, source, err := c.client.SignBitcoinAssetExport(c.ctx, q, c.network, wallet, base, body, []uint64{0},
		[]xapsdk.BitcoinFeeInput{{PreviousTransaction: raw.Bytes(), OutputIndex: local.out.Index}}, seed.gas, compactETFeeSat)
	compactOK(c.t, err)
	if len(source.Outputs) != 1 || source.Outputs[0].Physical || source.Outputs[0].ID != (envelope.OutPoint{Hash: source.TxID}) ||
		!slices.Equal(source.Inputs, []envelope.OutPoint{local.out}) || source.Fee.Cmp(body.Fee) != 0 {
		c.t.Fatal("combined route must export the freshly consumed real BTC-local successor as one P:0")
	}
	r.btcExport = routeTBTCHop{tx: tx, at: 1, p: source.TxID, in: local.out, out: source.Outputs[0].ID,
		base: source.Base, data: source.Payload, fee: source.Fee, basket: source.Outputs[0].Descriptor.PublicAssets}
	r.btcExport.mine(c, seed, q)
	parent := r.btcBranches[1].child
	r.btcExport.waitImport(x, parent, false)
	c.etBTCDepth()
	r.btcExport.waitImport(x, parent, false)
	registration, err := xapsdk.BitcoinETHRegistration(source)
	compactOK(c.t, err)
	raw.Reset()
	compactOK(c.t, registration.Serialize(&raw))
	r.btcRegistration = x.member(int(parent.height+1), parent.hash, registration.TxHash(), raw.Bytes())
	r.btcExport.waitImport(x, r.btcRegistration, false)
	r.btcChild = x.plain(int(r.btcRegistration.height+1), r.btcRegistration.hash)
	q = r.btcExport.waitImport(x, r.btcChild, true)
	ethView := etD3GasView(c, q, eth, seed.gas, c.network.Policy.Precision())
	claim := etD3Want{id: r.btcExport.out, child: r.btcChild.hash, gas: ethView.NativeDeployments["gas"],
		precision: ethView.Policy.Gas.Precision, amount: r.btcExport.basket[0].Amount, condition: lock}
	r.finalETH = etD3Pay(c, q, ethView, claim, from, to, r.btcExport.basket)
	c.readETLocalT(r.finalETH, seed.gas)
	if r.finalETH.out.basket[1].Amount.Cmp(big.NewInt(routeTSecond)) != 0 {
		c.t.Fatal("final ETH wallet did not retain its original 75 units")
	}
}

func (h routeTBTCHop) waitImport(x *ethSNStock, sn ethSNBlock, mature bool) indexapi.Query {
	var cut indexapi.Query
	c := x.owner
	c.t.Helper()
	for _, side := range []*compactLive{x.coreIndex, c} {
		cut = etD3Wait(side, etD3Head(c, 0), etD3Head(c, 2), sn.height, sn.hash, func(q indexapi.Query) bool {
			p, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: h.out.String(), RequireBTCImport: true})
			if errors.Is(err, indexapi.ErrChanged) || mature && errors.Is(err, indexapi.ErrNotReady) {
				return false
			}
			if !mature {
				if !errors.Is(err, indexapi.ErrNotReady) {
					side.t.Fatalf("BTC export %s must wait for H+6 and actual R+1: %v", h.out, err)
				}
			} else {
				compactOK(side.t, err)
				if !p.Current || p.SUTXOID != h.out.String() || p.TxID != h.p.String() || p.HostTxID != h.tx.TxHash().String() ||
					p.Block != h.block || !bytes.Equal(p.Base, h.base) || !p.View.Equal(*q.ExpectedView) {
					side.t.Fatal("mature combined registration changed the source output or host")
				}
			}
			return h.check(side, q) && nativeTD3InputOnChain(side, q, side.chain(0), []string{h.in.String()}, []bool{true})
		})
	}
	return cut
}

func (h routeTBTCHop) check(c *compactLive, q indexapi.Query) bool {
	c.t.Helper()
	r, err := c.client.TransactionStatus(c.ctx, c.chain(0), h.tx.TxHash().String())
	if routeTRetry(err) {
		return false
	}
	compactOK(c.t, err)
	if r.View == nil || !r.View.Equal(*q.ExpectedView) || r.XAPState == "pending" || r.XAPState == "awaiting_index" {
		return false
	}
	if !h.matches(r) {
		c.t.Fatal("BTC hop did not preserve the canonical action", h.tx.TxHash(), r.XAPState)
	}
	page, ok := nativeTD3Page(c, q, c.chain(0), h.block.Height, h.block.Hash)
	if !ok {
		return false
	}
	pos, err := sutxo.BirthPosition(h.block.Height, uint64(h.slot))
	compactOK(c.t, err)
	if len(page.Actions) != 1 || page.Actions[0].TxID != h.p.String() || page.Actions[0].Position != fmt.Sprint(pos) ||
		page.TotalFee != h.fee.String() || page.Fee != nil {
		c.t.Fatal("BTC hop changed its actual slot or original-block protocol fee", h.tx.TxHash())
	}
	return true
}

func routeTRetry(err error) bool {
	return errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady)
}

func routeTNativeCut(c *compactLive, q indexapi.Query, b ethSNBlock) bool {
	c.t.Helper()
	r, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: b.txid.String()})
	if routeTRetry(err) || errors.Is(err, indexapi.ErrNotFound) {
		return false
	}
	compactOK(c.t, err)
	page, ok := nativeTD3Page(c, q, c.chain(1), b.height, b.hash.String())
	if !ok {
		return false
	}
	if r.System || r.Chain != c.chain(1) || r.HostTxID != b.txid.String() || r.Block.Height != b.height || r.Block.Hash != b.hash.String() ||
		page.TotalFee != "0" || page.Fee != nil || len(page.Actions) != 0 {
		c.t.Fatal("SatoshiNet D3 must leave the original native position and no external fee", b.txid)
	}
	return true
}

func (r assetRoute) checkBTCRoutes(c *compactLive, q indexapi.Query) bool {
	for _, b := range r.btcBranches {
		if !routeTNativeCut(c, q, b.exit) || !b.local.check(c, q) {
			return false
		}
	}
	reg, ok := nativeTD3Page(c, q, c.chain(1), r.btcRegistration.height, r.btcRegistration.hash.String())
	if !ok {
		return false
	}
	if len(reg.Actions) != 0 || reg.TotalFee != "0" || reg.Fee != nil {
		c.t.Fatal("BTC to ETH registration created a second transfer or fee")
	}
	return r.btcExport.check(c, q) && nativeTD3InputOnChain(c, q, c.chain(0), []string{
		r.btcBranches[0].target.String(), r.btcBranches[0].local.out.String(),
		r.btcBranches[1].target.String(), r.btcBranches[1].local.out.String(),
	}, []bool{true, false, true, true}) && nativeTD3InputOnChain(c, q, c.chain(2),
		[]string{r.btcExport.out.String(), r.finalETH.out.id.String()}, []bool{true, false})
}
