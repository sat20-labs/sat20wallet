//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"

	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func btcReplayLayout() txcore.BasketLayout {
	t := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}
	return txcore.BasketLayout{
		Inputs: []txcore.BasketRow{
			{Tier: txcore.TierAssetHidden, Entries: 1},
			{Tier: txcore.TierTransparent, Entries: 2},
		},
		Outputs: []txcore.BasketRow{t, t, t},
	}
}

func (x *ethSNStock) replayBTCCarriers(parent ethSNBlock, start ethSNSeed, proofs etSemiProofs,
	conversion *txcore.SemiVerifier) map[string]any {
	c := x.owner
	seed := x.seed(parent, start.btc.Genesis, start.src)
	btc, eth := c.chain(0), c.chain(2)
	actor := etD3Actor(c, 3)
	ethDeploy := ethSNDeploy(c, seed, c.etQuery())
	q := c.etQuery()
	ethView := etD3GasView(c, q, eth, seed.gas, c.network.Policy.Precision())
	_, _, ethInputs := ethSNMint(c, seed, q, actor.addr, ethDeploy, ethView)

	in := x.fundNativeTToM(seed)
	m := x.createNativeM(in, seed.gas, conversion, routeTReceiver, false)
	defer clear(m.opening.Seed[:])
	coins := nativeTD3Fund(c, seed.btc.Genesis, true)
	targets := []nativeTD3Coin{coins[0], c.fundETHBTCTarget(seed.btc.Genesis, nativeTD3Sub)}
	ids := []envelope.OutPoint{targets[0].id, targets[1].id}
	idText := []string{ids[0].String(), ids[1].String()}
	for _, target := range targets {
		q := c.etQuery()
		if item := c.sharedCarrier(q, target.id); item.RegistrationPending || len(item.BTCD3) != 0 {
			c.t.Fatal("BTC carrier must be empty before its first XAP binding")
		}
		_, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: target.id.String()})
		if !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("plain BTC carrier already has a publication: %v", err)
		}
	}

	d, received := x.exitRouteMBTCTo(proofs, ethSNMExitInput{
		receipt: ethSNMReceipt{tx: m.tx, block: m.block, view: m.view, keys: m.owner, opening: m.opening},
		parent:  m.child, owner: routeTReceiver,
		gas: snwire.OutPoint{Hash: m.block.txid, Index: 1}, gasOut: m.tx.TxOut[1],
	}, coins, nativeTD3Sub, nil)
	defer clear(received.opening.Seed[:])
	x.checkSharedD3Refs(seed.btc.Genesis, d, coins)
	x.plain(int(d.height+1), d.hash)
	mSource := envelope.OutPoint{Hash: envelope.TxID(d.txid)}
	exportGas := new(big.Int).Quo(ethInputs[1].Output.PublicAssets[0].Amount, big.NewInt(2))
	tSource, reg, ethBlock := x.ethTToSharedCarrier(seed, ids[1], ethInputs, exportGas)
	depth, err := asset.MintDepth(eth)
	compactOK(c.t, err)
	c.advanceWithdrawETH(actor.addr, ethBlock.Height+depth)

	sources := []envelope.OutPoint{mSource, tSource}
	rows := btcReplayLayout().Inputs
	checkBindings := func(side *compactLive) {
		side.waitHeads()
		for i, id := range ids {
			item := side.sharedCarrier(side.etQuery(), id)
			if item.RegistrationPending || len(item.BTCD3) != 1 || item.BTCD3[0].Source != sources[i].String() ||
				item.BTCD3[0].Output.Tier != rows[i].Tier || !bytes.Equal(item.BTCD3[0].PayScript, targets[i].out().PkScript) {
				side.t.Fatalf("BTC carrier %s changed its source, tier or authenticated lock: %+v", id, item)
			}
		}
	}
	checkBindings(c)
	checkBindings(x.coreIndex)
	c.t.Logf("BTC_REPLAY_BINDINGS_BEFORE_SPEND sn=%d:%d eth_reg=%d:%d m=%s t=%s", d.height, d.index, reg.height, reg.index, ids[0], ids[1])

	q, view := c.basketView(seed.gas, []txcore.BTCPublicMintDeployment{in.deploy, {Host: ethDeploy.Host, Terms: ethDeploy.Terms}})
	base, funds, value, script := c.basketInputs(ids)
	for _, sats := range []int64{100_000, 100_000, value - 200_000} {
		base.AddTxOut(btcwire.NewTxOut(sats, script))
	}
	fee := c.basketQuote(view, btcReplayLayout())
	gas := txcore.TieredPublicAsset{Ticker: "gas", Precision: view.Policy.Gas.Precision, Amount: new(big.Int).Sub(exportGas, fee)}
	assets := []txcore.TieredPublicAsset{
		{Ticker: in.deploy.Terms.Ticker, Amount: in.deploy.Terms.MintAmount, Precision: in.deploy.Terms.Precision},
		ethInputs[0].Output.PublicAssets[0], gas,
	}
	request := xapsdk.BitcoinBasketRequest{
		Transfer: txcore.TieredTransfer{Context: view.Context, ExtraFee: new(big.Int)},
		Routes:   []uint64{1, 2, 3}, Receipts: make([]*txcore.BasketReceipt, len(assets)),
		Openings: map[envelope.OutPoint]txcore.BasketSpend{mSource: {Seed: received.opening.Seed, Assets: received.opening.Assets}},
		Sender:   compactHDIn(c.t, nativeTD3Sub, view.Context.Universe).SenderRecovery, FeeSat: compactETFeeSat,
	}
	for _, id := range ids {
		request.Transfer.Inputs = append(request.Transfer.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: btcwire.MaxTxInSequenceNum})
	}
	for _, a := range assets {
		request.Transfer.Outputs = append(request.Transfer.Outputs, txcore.TieredTransferOutput{
			Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: script, PublicAssets: []txcore.TieredPublicAsset{a},
		})
	}
	proof, err := config.LoadBasketProfile(filepath.Join(c.dir, "compact-params"), c.manifest.BasketProfiles[0], c.network.Budget)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, nativeTD3Sub)
	compactOK(c.t, err)
	tx, err := c.client.SignBitcoinBasket(c.ctx, q, c.network, wallet, base, funds, view, proof, request)
	compactOK(c.t, err)
	accepted, basket := c.publishBasket(tx, *q.ExpectedView, fee, 0)
	if !slices.Equal(accepted.Inputs, idText) || len(accepted.SUTXOIDs) != len(assets) {
		c.t.Fatal("the basket must consume both real carriers and publish all split outputs")
	}
	for i, output := range basket.Body.Outputs {
		a := output.PublicAssets
		want := envelope.OutPoint{Hash: tx.TxHash(), Index: uint32(i)}
		if len(a) != 1 || a[0].Ticker != assets[i].Ticker || a[0].Amount.Cmp(assets[i].Amount) != 0 || accepted.SUTXOIDs[i] != want.String() {
			c.t.Fatalf("BTC successor %d changed its asset, amount or actual outpoint", i)
		}
	}

	host := tx.TxHash().String()
	baseline := *c.etAccepted(btc, host).Block
	funding := append(slices.Clone(coins), targets[1])
	packageTxs := make([]string, 0, len(funding)+1)
	for _, coin := range funding {
		packageTxs = append(packageTxs, fmt.Sprintf("%x", c.etRawBitcoin(coin.id.Hash.String())))
	}
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	packageTxs = append(packageTxs, fmt.Sprintf("%x", raw.Bytes()))
	minePackage := func() (indexapi.TransactionBlock, uint32) {
		hash := c.mineBTC(packageTxs...)
		block := indexapi.TransactionBlock{Height: c.tip(0), Hash: hash}
		_, txs := nativeMBTCBlock(c, seed.btc.Genesis, block.Height, block.Hash)
		if len(txs) != len(packageTxs)+1 {
			c.t.Fatal("expected only the package and the coinbase in the actual block")
		}
		slot := uint32(len(txs) - 1)
		spend := txs[slot]
		if spend.TxHash() != tx.TxHash() || spend.WitnessHash() != tx.WitnessHash() || len(spend.TxIn) != len(ids) {
			c.t.Fatal("BTC block omitted the original signed spend at its actual slot")
		}
		for vin, input := range spend.TxIn {
			id := ids[vin]
			birthSlot := slices.IndexFunc(txs[:slot], func(birth *btcwire.MsgTx) bool {
				return birth.TxHash() == id.Hash && int(id.Index) < len(birth.TxOut)
			})
			if input.PreviousOutPoint != id || birthSlot <= 0 {
				c.t.Fatalf("vin %d must spend a carrier created at an earlier slot of the same BTC block", vin)
			}
			c.t.Logf("BTC_REPLAY_SAME_BLOCK height=%d birth_slot=%d spend_slot=%d vin=%d", block.Height, birthSlot, slot, vin)
		}
		return block, slot
	}
	checkSpend := func(side *compactLive, block indexapi.TransactionBlock) {
		side.waitHeads()
		side.boundaryWait(func() bool {
			status, err := side.client.TransactionStatus(side.ctx, btc, host)
			if routeTRetry(err) {
				return false
			}
			compactOK(side.t, err)
			if status.XAPState == "rejected" {
				side.t.Fatalf("canonical BTC basket rejected at %d: %+v", block.Height, status.Actions)
			}
			return status.XAPState == "accepted" && status.Block != nil && *status.Block == block
		})
		s := side.etAccepted(btc, host)
		if s.Block == nil || *s.Block != block || len(s.Actions) != 1 {
			side.t.Fatalf("accepted basket at wrong canonical position: %+v", s.Block)
		}
		a := s.Actions[0]
		if a.TxID != accepted.TxID || !bytes.Equal(a.Base, accepted.Base) || !slices.Equal(a.Inputs, idText) ||
			!slices.Equal(a.SUTXOIDs, accepted.SUTXOIDs) {
			side.t.Fatal("replay changed the accepted basket or its split")
		}
		side.assertBasketSpent(idText, true)
		side.assertBasketSpent(accepted.SUTXOIDs, false)
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: side.etQuery(), Chain: btc, From: block.Height, To: block.Height})
		compactOK(side.t, err)
		if fees.Total != fee.String() || fees.Mature != fee.String() {
			side.t.Fatalf("real spend block must settle its single fee: %+v", fees)
		}
	}
	checkCold := func(side *compactLive, block indexapi.TransactionBlock, slot uint32) {
		checkSpend(side, block)
		if !slices.Equal(side.etQuery().ExpectedView.Chains, c.etQuery().ExpectedView.Chains) {
			side.t.Fatal("cold and warm Indexers must reach the same three canonical frontiers")
		}
		trace, err := os.ReadFile(filepath.Join(side.dir, fmt.Sprintf("compact-service-%d.log", side.session)))
		compactOK(side.t, err)
		for vin, id := range ids {
			mark := fmt.Sprintf("XAP BTC first spend waiting for binding: target=%s spend=%s block=%s height=%d slot=%d vin=%d",
				id, host, block.Hash, block.Height, slot, vin)
			if !strings.Contains(string(trace), mark) {
				side.t.Fatalf("independent replay must have found the first spend before the binding of %s", id)
			}
		}
	}

	// The online prefix provided both certified inputs to the ordinary wallet
	// signer. Move their unchanged funding and spending bytes together.
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{targets[0].birth.Hash}, false, &ignored)
	c.reorgEmptyBTC(baseline.Height + compactETBTCDepth)
	first, slot := minePackage()
	c.etBTCDepth()
	checkSpend(c, first)
	checkSpend(x.coreIndex, first)
	cold := x.startCold("")
	checkCold(cold, first, slot)
	c.t.Logf("BTC_REPLAY_COLD_MATCH spend=%s block=%s", host, first.Hash)
	sn := c.chain(1)
	snHead, _ := c.etQuery().ExpectedView.Tip(sn)

	regtestRPC(c.t, c.btc, "invalidateblock", []any{first.Hash}, false, &ignored)
	c.reorgEmptyBTC(first.Height + compactETBTCDepth)
	replacement, newSlot := minePackage()
	c.etBTCDepth()
	for _, side := range []*compactLive{c, x.coreIndex, cold} {
		checkSpend(side, replacement)
		q := side.etQuery()
		if tip, _ := q.ExpectedView.Tip(sn); tip != snHead {
			side.t.Fatal("BTC-only reorg changed the SatoshiNet branch")
		}
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: btc, From: baseline.Height, To: first.Height})
		compactOK(side.t, err)
		if fees.Total != "0" {
			side.t.Fatal("detached BTC spends still contribute fees")
		}
	}
	forkCold := x.startCold("-fork")
	checkCold(forkCold, replacement, newSlot)
	c.t.Logf("BTC_SHARED_REPLAY_PASS spend=%s old=%d/%s new=%d/%s fee=%s", host, first.Height, first.Hash, replacement.Height, replacement.Hash, fee)
	return map[string]any{"targets": idText, "sources": sources, "registration": reg.txid.String(),
		"spend": host, "first_block": first, "first_spend_slot": slot, "replacement_block": replacement,
		"replacement_spend_slot": newSlot, "successors": accepted.SUTXOIDs, "fee": fee.String()}
}
