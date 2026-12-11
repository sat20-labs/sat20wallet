//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"math/big"
	"slices"

	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (x *ethSNStock) runETHMixedF(seed ethSNSeed, route ethSNFullResult) (map[string]any, func(*compactLive), abFInputs) {
	c := x.owner
	c.t.Helper()
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	q := c.etQuery()
	stage := route.hostStages[len(route.hostStages)-1]
	if stage.chain != eth || stage.target != eth || stage.output != route.finalOutputs[1].id {
		c.t.Fatal("ETH mixed F needs the actual final Ethereum recipient output")
	}
	read := func(id envelope.OutPoint, prior ethSNFullHostStage) txcore.FullNativePrevious {
		p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: c.etQuery(), SUTXOID: id.String()})
		compactOK(c.t, err)
		if !p.Current || p.Chain != eth || p.Block != prior.block || p.HostTxID != prior.host ||
			!bytes.Equal(p.Envelope, prior.data) || !bytes.Equal(p.Base, prior.base) {
			c.t.Fatal("recipient Indexer lost the exact Ethereum carrier or replay identity")
		}
		return txcore.FullNativePrevious{ID: id, Birth: envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: eth},
			HostTxID: p.HostTxID, Carrier: p.Envelope, Base: p.Base, Slots: c.network.Slots}
	}
	previous := read(stage.output, stage)
	v := ethSNFullView(c, q, eth, route)
	owner := compactHDIn(c.t, 20, v.Context.Universe)
	opening := ethSNFullOpenHost(c, v, previous.Carrier, owner)
	defer clear(opening.Seed[:])
	keys := [3]*xapsdk.PersonalKeys{
		compactHDIn(c.t, 23, v.Context.Universe),
		compactHDIn(c.t, 21, v.Context.Universe),
		compactHDIn(c.t, 24, v.Context.Universe),
	}
	chains := [3]uint32{sn, btc, eth}
	businesses := [3]*big.Int{big.NewInt(25), big.NewInt(35), big.NewInt(15)}
	outs := make([]txcore.TieredTransferOutput, len(chains))
	feeOuts := make([]txcore.TieredFeeRecord, len(chains))
	in := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: eth, Entries: 2}
	for i, chain := range chains {
		outs[i] = txcore.TieredTransferOutput{Tier: in.Tier, SpendChain: chain, Group: uint32(i)}
		feeOuts[i] = txcore.TieredFeeRecord{Tier: in.Tier, SpendChain: chain, Entries: 2}
	}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, eth, v.Height, []envelope.OutPoint{previous.ID},
		etLocalTFeeInputs{previous.ID: in}, feeOuts, new(big.Int))
	compactOK(c.t, err)
	if fee.Cmp(c.etFixtureGas(650)) != 0 {
		c.t.Fatalf("three-output F source fee = %s, want 650 GAS", fee)
	}
	gasLeft := ethSNFullAmount(c.t, opening, "gas")
	gasLeft.Sub(gasLeft, fee).Sub(gasLeft, c.etFixtureGas(400))
	balances := [3]*big.Int{c.etFixtureGas(200), c.etFixtureGas(200), gasLeft}
	if gasLeft.Cmp(c.etFixtureGas(150)) <= 0 {
		c.t.Fatal("the ETH F change cannot cover its later local transfer")
	}
	var recipients [3]txcore.DevNativeFRecipient
	for i, chain := range chains {
		to, err := xapsdk.CompactRecipient(keys[i])
		compactOK(c.t, err)
		recipients[i] = txcore.DevNativeFRecipient{SpendChain: chain, Recipient: to, Seed: etFullSeed(c.t),
			Assets: ethSNFullFields(route.ticker, businesses[i], balances[i])}
		defer clear(recipients[i].Seed[:])
	}
	body := txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs([]envelope.OutPoint{previous.ID}),
		Outputs: outs, Fee: fee, ExtraFee: new(big.Int)}
	proof := c.ethFull.Mixed()
	if proof == nil {
		c.t.Fatal("missing pinned F mixed relation")
	}
	rawSource, err := proof.BuildEthereumFullMixed(v, previous, body, opening, owner.SpendSecret, owner.SenderRecovery, recipients)
	if err != nil {
		c.t.Fatalf("prove three-output ETH F source: %v", err)
	}
	h, signedSource := x.publishETHFull(q, rawSource, previous.ID, seed)
	f, err := envelope.Decode(rawSource, c.network.Budget.Bytes)
	compactOK(c.t, err)
	p, err := txcore.ParseEthereumLocalFull(f, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	base, id, ids, err := p.CanonicalBase(h.hash, c.network.Slots, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(ids) != 3 || p.Kind() != txcore.EthereumLocalFullMixed {
		c.t.Fatal("mixed F source did not reconstruct the three signed outpoints")
	}
	mixed := ethSNFullHostStage{chain: eth, target: sn, host: h.hash, txid: id.String(), block: h.block,
		input: previous.ID, inputChain: eth, output: ids[0], fee: fee, data: rawSource, base: base}
	ethSNFullWaitHost(c, x, mixed)
	c.t.Logf("ETH mixed F source accepted at %d: %s P=%s", h.block.Height, h.hash, id)
	from := ids[1]
	open := func(carrier []byte, index int) txcore.FullNativeOpening {
		e, err := envelope.Decode(carrier, c.network.Budget.Bytes)
		compactOK(c.t, err)
		got, err := txcore.OpenFullNativeOutputAt(v, e.Data, c.network.Budget.Bytes, uint32(index),
			keys[index].ViewSecret, recipients[index].Recipient.OwnerRoot)
		compactOK(c.t, err)
		if got.Index != uint32(index) || !ethSNFullBasket(v, got, route.ticker, businesses[index], balances[index]) {
			c.t.Fatal("wallet did not recover its exact mixed F basket at signed output", index)
		}
		wrong := (index + 1) % len(keys)
		if _, err := txcore.OpenFullNativeOutputAt(v, e.Data, c.network.Budget.Bytes, uint32(index),
			keys[wrong].ViewSecret, recipients[index].Recipient.OwnerRoot); err == nil {
			c.t.Fatal("an unrelated receiving wallet opened a mixed F recovery group", index)
		}
		return got
	}
	assertPending := func(side *compactLive, pending bool) {
		side.waitHeads()
		side.boundaryWait(func() bool { return checkFullBTCPending(side, side.etQuery(), from, pending) })
	}
	assertPending(c, true)
	ethPrior := read(ids[2], mixed)
	ethOpening := open(ethPrior.Carrier, 2)
	defer clear(ethOpening.Seed[:])
	q = c.etQuery()
	vETH := ethSNFullView(c, q, eth, route)
	ethNext := compactHDIn(c.t, 25, v.Context.Universe)
	ethSpend := x.buildETHFullMove(q, vETH, ethPrior, ethOpening, keys[2], ethNext, eth, seed)
	ethSNFullWaitHost(c, x, ethSpend.stage)
	c.t.Logf("ETH mixed F change accepted at %d, registering both foreign outputs", ethSpend.stage.block.Height)
	anchor := x.anchorETHFull(&route, seed, ethSNFullETHMove{stage: mixed, signed: signedSource})
	r := anchor.reg.block
	regPoint := indexapi.TransactionBlock{Height: r.height, Hash: r.hash.String()}
	for _, side := range []*compactLive{c, x.coreIndex} {
		assertPending(side, false)
		q := side.etQuery()
		page, ok := nativeTD3Page(side, q, sn, regPoint.Height, regPoint.Hash)
		if !ok || page.TotalFee != "0" {
			side.t.Fatal("mixed F registration charged a second protocol fee")
		}
	}
	snOpening := open(read(ids[0], mixed).Carrier, 0)
	defer clear(snOpening.Seed[:])
	vSN := ethSNFullView(c, c.etQuery(), sn, route)
	snNext := compactHDIn(c.t, 26, v.Context.Universe)
	snSpend, snPrior, _, snOut := x.payNativeFull(vSN, anchor.output, anchor.previous, anchor.prior, snOpening, keys[0], snNext, sn, false)
	ethSNFullWaitNative(c, x, snSpend)
	fromETH := read(from, mixed)
	got := open(fromETH.Carrier, 1)
	defer clear(got.Seed[:])
	btcnext := compactHDIn(c.t, 22, v.Context.Universe)
	vBTC := ethSNFullView(c, c.etQuery(), btc, route)
	data, btcFee, business, gas := ethSNFullMoveData(c, vBTC, fromETH, got, keys[1], btcnext, btc)
	paid, _, _, _ := x.publishBTCFullMove(data, btc)
	successor := ethSNFullOpenHost(c, vBTC, data, btcnext)
	defer clear(successor.Seed[:])
	if paid.input != from || btcFee.Cmp(paid.fee) != 0 || !ethSNFullBasket(vBTC, successor, route.ticker, business, gas) {
		c.t.Fatal("BTC wallet did not spend and recover the virtual ETH→BTC F asset")
	}
	var signed btcwire.MsgTx
	compactOK(c.t, signed.Deserialize(bytes.NewReader(paid.raw)))
	if len(signed.TxIn) != 1 || signed.TxIn[0].PreviousOutPoint == from {
		c.t.Fatal("Bitcoin must fund its fee with a separate real input")
	}
	check := func(side *compactLive) {
		side.waitHeads()
		checkETHBTCOrigin(side, from.Hash, mixed.host, mixed.block)
		checkETHBTCOrigin(side, envelope.TxID(r.txid), r.txid.String(), regPoint)
		checkETHBTCOrigin(side, ethSpend.stage.output.Hash, ethSpend.stage.host, ethSpend.stage.block)
		checkETHBTCOrigin(side, snSpend.id.Hash, snSpend.id.Hash.String(),
			indexapi.TransactionBlock{Height: snSpend.block.height, Hash: snSpend.block.hash.String()})
		src, err := side.client.TransactionStatus(side.ctx, eth, mixed.host)
		compactOK(side.t, err)
		if src.XAPState != "accepted" || len(src.Actions) != 1 ||
			!slices.Equal(src.Actions[0].Inputs, []string{previous.ID.String()}) ||
			!slices.Equal(src.Actions[0].SUTXOIDs, etLocalTIDs(ids)) {
			side.t.Fatal("ETH F source did not book one debit and three signed outputs")
		}
		var lastState string
		defer func() {
			if side.t.Failed() {
				side.t.Logf("last BTC F effective state before receipt verification: %s", lastState)
			}
		}()
		side.boundaryWait(func() bool {
			status, err := side.client.TransactionStatus(side.ctx, btc, paid.host)
			if routeTRetry(err) {
				return false
			}
			compactOK(side.t, err)
			lastState = status.HostState + "/" + status.XAPState
			if status.XAPState == "pending" || status.XAPState == "awaiting_index" {
				return false
			}
			if status.XAPState != "accepted" {
				side.t.Fatalf("unexpected BTC F outcome during replay: %s", lastState)
			}
			return true
		})
		q := side.etQuery()
		_, err = checkBTCFullReceipts(side, q, paid, ethSNFullRegStage{})
		compactOK(side.t, err)
		if !nativeTD3InputOnChain(side, q, btc, []string{from.String(), paid.output.String()}, []bool{true, false}) {
			side.t.Fatal("BTC mixed F did not spend the original input or retain its successor")
		}
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: eth,
			From: mixed.block.Height, To: mixed.block.Height})
		compactOK(side.t, err)
		if fees.Mature != fee.String() || fees.Immature != "0" {
			side.t.Fatalf("ETH F protocol fee was not charged once to the source block: %+v", fees)
		}
	}
	c.t.Logf("ETH mixed destination F PASS: source=%s registration=%s ETH spend=%s SatoshiNet spend=%s BTC spend=%s",
		mixed.host, r.txid, ethSpend.stage.host, snSpend.id.Hash, paid.host)
	return map[string]any{"ethereum_host": mixed.host, "ethereum_block": mixed.block, "ethereum_fee": fee.String(),
			"ethereum_change": ids[2].String(), "ethereum_local": ethSpend.stage.host, "ethereum_local_block": ethSpend.stage.block,
			"satoshinet_registration": r.txid.String(), "satoshinet_registration_block": regPoint,
			"satoshinet_receipt": snSpend.input.String(), "satoshinet_local": snSpend.id.String(), "satoshinet_child": anchor.child.hash.String(),
			"bitcoin_input": from.String(),
			"bitcoin_spend": paid.host, "bitcoin_output": paid.output.String(), "bitcoin_first": paid.block,
			"business": business.String(), "gas": gas.String(), "bitcoin_fee": btcFee.String()}, check,
		abFInputs{sn: snPrior, snOut: snOut, eth: ethSpend.previous}
}

func checkFullBTCPending(c *compactLive, q indexapi.Query, id envelope.OutPoint, pending bool) bool {
	c.t.Helper()
	r, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(0), IDs: []string{id.String()}})
	if routeTRetry(err) {
		return false
	}
	compactOK(c.t, err)
	if len(r.Items) != 1 || r.Items[0].ID != id.String() || r.Items[0].Spent || r.Items[0].RegistrationPending != pending {
		c.t.Fatalf("incorrect registered ETH→BTC F spendability: pending=%t, got %+v", pending, r.Items)
	}
	return true
}
