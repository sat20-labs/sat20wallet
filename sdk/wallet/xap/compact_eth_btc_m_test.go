//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"slices"
	"strings"

	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (x *ethSNStock) runETHMixedM(seed ethSNSeed, proofs etSemiProofs, route ethSNMResult, business etSemiAction,
	btcGas ethSNMBTCMove, cold *compactLive) (map[string]any, func(*compactLive)) {
	c := x.owner
	c.t.Helper()
	b, a := c.etSemiActor(4), c.etSemiActor(5)
	_, prior := c.readETSemi(proofs, business, seed.gas)
	_, firstChange := c.readETSemiAt(proofs, route.ethPay, seed.gas, [2]bool{true, false})
	secondChange, err := txcore.ParseEthereumSemiLocal(route.reentry.host.input, prior.Context(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	resend := c.postETLocalT("eth_btc_m_gas", a, b.addr, []etLocalTNote{
		{id: route.ethPay.outs[1], owner: a.addr, basket: firstChange.Outputs()[1].PublicAssets},
	}, seed.gas, 15)
	c.readETLocalT(resend, seed.gas)
	gas := c.postETLocalT("eth_btc_m_combined_gas", b, b.addr, []etLocalTNote{
		resend.out, {id: envelope.OutPoint{Hash: route.reentry.source.Hash, Index: 1}, owner: b.addr,
			basket: secondChange.Outputs()[1].PublicAssets},
	}, seed.gas, 25)
	c.readETLocalT(gas, seed.gas)
	const btcOwner, snOwner = uint32(6), uint32(14)
	coin := c.fundETHBTCTarget(seed.btc.Genesis, btcOwner)
	_, v := c.routeMSnapshot(proofs, c.etQuery(), seed.gas, route.deploy)
	bKeys, receiver := compactHDIn(c.t, 4, v.Context.Universe), compactHDIn(c.t, btcOwner, v.Context.Universe)
	viewKey, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	snKeys := compactHDIn(c.t, snOwner, v.Context.Universe)
	snView, err := xapsdk.CompactRecipient(snKeys)
	compactOK(c.t, err)
	snLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(snOwner))
	compactOK(c.t, err)
	budget := c.network.Budget.Bytes
	open, err := txcore.OpenSemiGroup(v, prior.BodyBytes(), budget, 0, bKeys.ViewSecret)
	compactOK(c.t, err)
	if len(open) != 1 || len(open[0].Assets) != 1 || open[0].Assets[0].Amount.Cmp(route.ethAmount) != 0 {
		c.t.Fatal("ETH→BTC M requires the real prior payment and its recipient opening")
	}
	defer clear(open[0].Seed[:])
	lock, err := txcore.EncodeEthereumEOACondition(v.Context.Chain, [20]byte(b.addr))
	compactOK(c.t, err)
	gasDesc := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain,
		PublicCondition: lock, PublicAssets: slices.Clone(gas.out.basket)}
	inputs := []txcore.EthereumSemiLocalInput{
		{SemiPrevious: txcore.SemiPrevious{ID: business.outs[0], Context: v.Context, Output: prior.Outputs()[0]}},
		{SemiPrevious: txcore.SemiPrevious{ID: gas.out.id, Context: v.Context, Output: gasDesc},
			Deployments: []txcore.NativeDeployment{v.NativeDeployments["gas"]}},
	}
	ids := []envelope.OutPoint{inputs[0].ID, inputs[1].ID}
	m, t := txcore.TieredFeeRecord{Tier: txcore.TierAssetHidden, SpendChain: v.Context.Chain, Entries: 1},
		txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: 1}
	dest, snDest := m, m
	dest.SpendChain, snDest.SpendChain = c.chain(0), c.chain(1)
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, ids,
		etLocalTFeeInputs{ids[0]: m, ids[1]: t}, []txcore.TieredFeeRecord{snDest, dest, t}, new(big.Int))
	compactOK(c.t, err)
	change := gasDesc
	change.PublicAssets = slices.Clone(gasDesc.PublicAssets)
	change.PublicAssets[0].Amount = new(big.Int).Sub(gasDesc.PublicAssets[0].Amount, fee)
	if change.PublicAssets[0].Amount.Sign() <= 0 {
		c.t.Fatalf("mature ETH GAS cannot pay the two departures: balance=%s fee=%s", gasDesc.PublicAssets[0].Amount, fee)
	}
	tx := txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids), Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{
			{Tier: snDest.Tier, SpendChain: snDest.SpendChain, EntryCount: 1},
			{Tier: dest.Tier, SpendChain: dest.SpendChain, EntryCount: 1}, change,
		}}
	snEntry, btcEntry := open[0].Assets[0], open[0].Assets[0]
	snEntry.Amount = big.NewInt(40)
	btcEntry.Amount = new(big.Int).Sub(route.ethAmount, snEntry.Amount)
	next := [2]txcore.SemiOpening{
		{Index: 0, Seed: c.etSemiSeedBytes(), Assets: []txcore.SemiEntry{snEntry}},
		{Index: 1, Seed: c.etSemiSeedBytes(), Assets: []txcore.SemiEntry{btcEntry}},
	}
	defer clear(next[0].Seed[:])
	defer clear(next[1].Seed[:])
	data, err := proofs.split.BuildEthereumSemiMixed(v, tx, inputs, [20]byte(b.addr), snLock, coin.id,
		[2][32]byte{snView.View, viewKey.View}, open[0], next, bKeys.SenderRecovery)
	compactOK(c.t, err)
	f, err := txcore.ParseEthereumSemiLocal(data, v.Context, budget)
	compactOK(c.t, err)
	if d, ok := f.BitcoinTarget(); !ok || d != coin.id || d.Index != 2 ||
		f.Outputs()[1].PaymentCommitment != txcore.BTCSemiTargetPayment(coin.id) {
		c.t.Fatal("signed M carrier did not bind the real BTC vout 2")
	}
	opened, err := txcore.OpenSemiGroup(v, f.BodyBytes(), budget, 1, receiver.ViewSecret)
	compactOK(c.t, err)
	if len(opened) != 1 || len(opened[0].Assets) != 1 || opened[0].Assets[0].Name != open[0].Assets[0].Name ||
		opened[0].Assets[0].Amount.Cmp(btcEntry.Amount) != 0 {
		c.t.Fatal("Bitcoin wallet did not recover the asset in the actual Ethereum carrier")
	}
	defer clear(opened[0].Seed[:])
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{b.addr.Hex(), "pending"}, false, &nonce)
	intent, err := xapsdk.BuildETHSemiBTC(v.Context, data, b.addr, big.NewInt(1337), xapsdk.EthereumFeeBudget{
		Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxFeePerGas: big.NewInt(20e9),
		MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeeWei: big.NewInt(etLocalTMaxFee)}, budget)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, 4)
	compactOK(c.t, err)
	signed, err := wallet.SignEthereumIntent(c.ctx, intent, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	host := strings.TrimPrefix(signed.HostTxID(), "0x")
	base, p, outputs, err := f.CanonicalBase(host, [20]byte(b.addr), c.network.Slots, nil, budget)
	compactOK(c.t, err)
	c.etBroadcast(v.Context.Chain, signed.Bytes(), signed.HostTxID())
	block, _, _, _ := c.etLocalTNative(signed.HostTxID(), signed.Bytes())
	c.waitHeads()
	checkETHBTCOrigin(c, p, host, block)
	c.t.Logf("ETH mixed M source accepted at %d: %s, checking change %s", block.Height, host, outputs[2])
	ethSpend := c.postETLocalT("eth_mixed_m_change", b, a.addr,
		[]etLocalTNote{{id: outputs[2], owner: b.addr, basket: change.PublicAssets}}, seed.gas, 15)
	observers := []*compactLive{c, x.coreIndex, cold}
	for _, side := range observers {
		side.readETLocalT(ethSpend, seed.gas)
	}
	frame, err := signed.SatoshiNetSemiAnchor(v.Context, snLock, c.network)
	if err != nil {
		c.t.Fatalf("build mixed M registration for %s: %v", host, err)
	}
	var reg snwire.MsgTx
	compactOK(c.t, reg.DeserializeBytes(frame.BaseBytes()))
	if !sncommon.IsDevETHBTCCombined(&reg) || len(reg.TxOut) != 2 || reg.TxOut[0].SAssets == nil ||
		!bytes.Equal(snLock, reg.TxOut[0].PkScript) || !snwire.IsEmptyBTCXAPD3(reg.TxOut[1]) {
		c.t.Fatal("expected a single registration with the original M receipt and an empty D3")
	}
	var raw bytes.Buffer
	compactOK(c.t, reg.Serialize(&raw))
	c.t.Logf("ETH mixed M change accepted at %d, broadcasting registration %s", ethSpend.block.Height, reg.TxHash())
	h, tip := x.tip()
	r := x.member(h+1, tip, reg.TxHash(), raw.Bytes())
	child := x.plain(int(r.height)+1, r.hash)
	regPoint := indexapi.TransactionBlock{Height: r.height, Hash: r.hash.String()}
	snID := snwire.OutPoint{Hash: r.txid}
	for _, side := range observers {
		side.waitHeads()
		q := side.etQuery()
		if q.ExpectedView.MatureBlock(v.Context.Chain, block) || !q.ExpectedView.MatureBlock(c.chain(1), regPoint) {
			side.t.Fatal("expected a mature registration while the ETH source is immature")
		}
		if _, err := side.client.ETHSemiAnchorOutput(side.ctx, q, v.Context.Chain, host, snID, snLock); !errors.Is(err, indexapi.ErrNotReady) {
			side.t.Fatalf("wallet offered an immature M receipt: %v", err)
		}
		checkMixedBTCReady(side, q, c.chain(0), coin.id, false)
	}
	depth, err := asset.MintDepth(v.Context.Chain)
	compactOK(c.t, err)
	matureETH := c.advanceWithdrawETH(b.addr, block.Height+depth)
	c.etBTCDepth()
	for _, side := range observers {
		side.waitHeads()
		checkETHBTCOrigin(side, envelope.TxID(r.txid), r.txid.String(), regPoint)
		q := side.etQuery()
		actual, err := side.client.ETHSemiAnchorOutput(side.ctx, q, v.Context.Chain, host, snID, snLock)
		compactOK(side.t, err)
		if actual.SAssets == nil || actual.SAssets.Commitment != reg.TxOut[0].SAssets.Commitment {
			side.t.Fatal("M arrival commitment differs from the actual SatoshiNet receipt")
		}
		checkMixedBTCReady(side, q, c.chain(0), coin.id, true)
		page, ok := nativeTD3Page(side, q, c.chain(1), regPoint.Height, regPoint.Hash)
		if !ok || page.TotalFee != "0" {
			side.t.Fatal("M registration charged a second XAP fee")
		}
	}
	snReceipt := ethSNMAnchor{host: ethSNHost{hash: host, block: block, input: data}, source: outputs[0],
		native: snID, base: base, inputs: ids, fee: fee, block: r, child: child,
		depth: matureETH, output: reg.TxOut[0], script: snLock}
	snPaid := x.spendRouteM(seed, proofs, snEntry.Name.Ticker, snEntry.Amount, snReceipt, route.deploy, seed.mixedGas, snOwner, 15, 150, false)
	defer clear(snPaid.opening.Seed[:])
	x.plain(int(snPaid.block.height)+1, snPaid.block.hash)
	gasOut := nativeTD3Coin{id: envelope.OutPoint{Hash: btcGas.tx.TxHash(), Index: btcGas.checked.Vouts[1]}, tx: btcGas.tx}
	birth := envelope.Context{Universe: v.Context.Universe, Chain: c.chain(0)}
	returned := ethSNMReturn{coins: []nativeTD3Coin{coin, gasOut}, opening: opened[0], previous: [2]txcore.SemiPrevious{
		{ID: coin.id, Context: v.Context, Num: outputs[1].Index, Output: f.Outputs()[1]},
		{ID: gasOut.id, Context: birth, Num: 1, Output: btcGas.checked.Body.Outputs[1]},
	}}
	paid := c.spendBTCReturn(returned, seed.gas, route.deploy, proofs, btcOwner)
	defer clear(paid.opening.Seed[:])
	paidHost := paid.tx.TxHash().String()
	if paid.opening.Assets[0].Amount.Cmp(btcEntry.Amount) != 0 || paid.tx.TxIn[0].PreviousOutPoint != coin.id {
		c.t.Fatal("Bitcoin local proof did not preserve the exported basket or physical source")
	}
	var untouched any
	regtestRPC(c.t, c.btc, "gettxout", []any{coin.id.Hash.String(), 0, false}, false, &untouched)
	if untouched == nil {
		c.t.Fatal("Bitcoin vout 0 was spent instead of the selected vout 2")
	}
	first := etD3Head(c, 0)
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{first.Hash}, false, &ignored)
	c.reorgEmptyBTC(uint64(first.Height) + 1)
	for _, side := range []*compactLive{c, x.coreIndex, cold} {
		side.waitHeads()
		orphan, err := side.client.TransactionStatus(side.ctx, side.chain(0), paidHost)
		if (err != nil && !errors.Is(err, indexapi.ErrNotFound)) || orphan.XAPState == "accepted" ||
			!nativeTD3InputOnChain(side, side.etQuery(), side.chain(0), []string{coin.id.String()}, []bool{false}) {
			side.t.Fatalf("BTC reorg retained an orphaned M spend: %s %v", orphan.XAPState, err)
		}
	}
	original, err := envelope.Decode(paid.checked.Payload, budget)
	compactOK(c.t, err)
	proof := bytes.Clone(original.Proofs)
	if len(proof) == 0 {
		c.t.Fatal("the actual Bitcoin M successor lacks its proof")
	}
	proof[len(proof)-1] ^= 1
	bad := c.signD3Candidate(paid.tx, paid.checked.Body.Context, paid.checked.BodyBytes,
		paid.checked.Vouts, proof, returned.coins, btcOwner)
	altered, err := txcore.ReadBTCTransfer(bad, uint32(len(paid.checked.Vouts)), paid.checked.Body.Context, budget)
	compactOK(c.t, err)
	if !bytes.Equal(altered.BodyBytes, paid.checked.BodyBytes) ||
		bad.TxHash() == paid.tx.TxHash() || bad.WitnessHash() == paid.tx.WitnessHash() {
		c.t.Fatal("the alternate Bitcoin M transaction must change only the proof before signing")
	}
	badPoint := c.mineD3Host(seed.btc.Genesis, bad)
	idsBTC := []string{coin.id.String(), gasOut.id.String()}
	for _, side := range []*compactLive{c, x.coreIndex, cold} {
		side.assertD3Reject(bad, badPoint, idsBTC, false)
	}
	regtestRPC(c.t, c.btc, "invalidateblock", []any{badPoint.Hash}, false, &ignored)
	c.reorgEmptyBTC(badPoint.Height + 1)
	for _, side := range []*compactLive{c, x.coreIndex, cold} {
		side.waitHeads()
		if !nativeTD3InputOnChain(side, side.etQuery(), c.chain(0), idsBTC, []bool{false, false}) {
			side.t.Fatal("Bitcoin rollback must restore both consumed inputs of the invalid M spend")
		}
	}
	replacement := c.mineD3Host(seed.btc.Genesis, paid.tx)
	check := func(side *compactLive) {
		side.waitHeads()
		side.readETLocalT(ethSpend, seed.gas)
		if !nativeTD3InputOnChain(side, side.etQuery(), side.chain(1), []string{snID.String()}, []bool{true}) {
			side.t.Fatal("M SatoshiNet receipt was not consumed")
		}
		source, err := side.client.TransactionStatus(side.ctx, v.Context.Chain, host)
		compactOK(side.t, err)
		if len(source.Actions) != 1 || !slices.Equal(source.Actions[0].Inputs, etLocalTIDs(ids)) ||
			!slices.Equal(source.Actions[0].SUTXOIDs, etLocalTIDs(outputs)) {
			side.t.Fatal("M origin did not book one complete source action")
		}
		s := side.etAccepted(side.chain(0), paidHost)
		if s.Block == nil || *s.Block != replacement || len(s.Actions) != 1 ||
			!slices.Equal(s.Actions[0].Inputs, []string{coin.id.String(), gasOut.id.String()}) {
			side.t.Fatal("replay did not consume the actual linked BTC outputs")
		}
		side.etLocalTSpent(side.etQuery(), ids, []bool{true, true})
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: side.etQuery(), Chain: v.Context.Chain,
			From: block.Height, To: block.Height})
		compactOK(side.t, err)
		if fees.Mature != fee.String() || fees.Immature != "0" {
			side.t.Fatalf("M source fee did not settle once at its ETH origin: %+v", fees)
		}
	}
	c.t.Logf("ETH mixed destination M PASS: source=%s registration=%s ETH spend=%s SatoshiNet spend=%s BTC spend=%s",
		host, r.txid, ethSpend.host, snPaid.block.txid, paidHost)
	return map[string]any{"ethereum_host": host, "ethereum_output": p.String(), "ethereum_block": block,
		"ethereum_local": ethSpend.host, "satoshinet_receipt": snID.String(), "satoshinet_local": snPaid.block.txid.String(),
		"ethereum_fee": fee.String(), "satoshinet_registration": r.txid.String(), "bitcoin_target": coin.id.String(),
		"bitcoin_first": first, "bitcoin_replacement": replacement, "bitcoin_spend": paidHost,
		"bitcoin_invalid_spend": map[string]any{"host": bad.TxHash().String(), "witness": bad.WitnessHash().String(),
			"block": badPoint, "consumed_inputs": idsBTC}}, check
}
