//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"

	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (x *ethSNStock) runBTCMixedT(seed ethSNSeed, independent *compactLive,
	replay func(*compactLive, bool)) map[string]any {
	c := x.owner
	c.t.Helper()
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	// The existing fixture builds each basket in ticker order with GAS first.
	mint := c.issueBTCPaidBatch(seed.btcMixedGas, "mixedbtc", routeTBatch, 2)
	rawLocal, _ := c.transferBTCPaidTo(mint, true)
	fund := xapsdk.BitcoinFeeInput{PreviousTransaction: rawLocal}
	base, prior, in := c.etFundedBase(fund)
	q := c.etQuery()
	view := etD3GasView(c, q, btc, seed.gas, c.network.Policy.Precision())
	old, err := txcore.ReadBTCTransfer(prior, 1, view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(old.Body.Outputs) != 1 || len(old.Body.Outputs[0].PublicAssets) != 2 {
		c.t.Fatal("BTC three-domain source requires a mature local business and GAS basket")
	}
	basket := old.Body.Outputs[0].PublicAssets
	if basket[0].Ticker != "gas" || basket[1].Ticker != mint.deploy.Terms.Ticker ||
		basket[1].Amount.Cmp(big.NewInt(125)) != 0 {
		c.t.Fatal("BTC three-domain source did not receive the actual 125-unit mint")
	}
	btcLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(nativeTD3Sub))
	compactOK(c.t, err)
	const snOwner, snOwner2 = 8, 9
	snLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(snOwner))
	compactOK(c.t, err)
	snLock2, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(snOwner2))
	compactOK(c.t, err)
	actor, actor2 := etD3Actor(c, 3), etD3Actor(c, 4)
	if c.mixedETHBalance(actor2.addr, "latest") <= uint64(etLocalTMaxFee) {
		var faucets []string
		regtestRPC(c.t, c.eth, "eth_accounts", []any{}, false, &faucets)
		if len(faucets) != 1 {
			c.t.Fatal("expected the active ETH regtest faucet")
		}
		var funding string
		regtestRPC(c.t, c.eth, "eth_sendTransaction", []any{map[string]any{
			"from": faucets[0], "to": actor2.addr.Hex(), "value": "0x16345785d8a0000", "gas": "0x5208",
		}}, false, &funding)
		c.ethReceipt(funding)
		c.waitHeads()
		q = c.etQuery()
		view = etD3GasView(c, q, btc, seed.gas, c.network.Policy.Precision())
	}
	ethLock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(actor.addr))
	compactOK(c.t, err)
	ethLock2, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(actor2.addr))
	compactOK(c.t, err)
	base.TxOut[0].PkScript = btcLock

	feeInputs := etLocalTFeeInputs{in: {Tier: txcore.TierTransparent, SpendChain: btc, Entries: 2}}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, btc, view.Height, []envelope.OutPoint{in}, feeInputs,
		[]txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 2},
			{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 1}, {Tier: txcore.TierTransparent, SpendChain: eth, Entries: 1},
			{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 1}, {Tier: txcore.TierTransparent, SpendChain: eth, Entries: 1}}, new(big.Int))
	compactOK(c.t, err)
	if fee.Cmp(c.etFixtureGas(835)) != 0 {
		c.t.Fatalf("unexpected XAP fee for the Bitcoin three-domain source: %s", fee)
	}
	// GAS is the one transferred asset in this transparent case. The
	// unrelated issued asset stays on BTC alongside the fee change.
	btcBasket := slices.Clone(basket)
	gasLeg := func(n int64) []txcore.TieredPublicAsset {
		out := slices.Clone(basket[:1])
		out[0].Amount = c.etFixtureGas(n)
		return out
	}
	snBasket, ethBasket, snBasket2, ethBasket2 := gasLeg(300), gasLeg(400), gasLeg(500), gasLeg(600)
	btcBasket[0].Amount = new(big.Int).Sub(basket[0].Amount, fee)
	for _, leg := range [][]txcore.TieredPublicAsset{snBasket, ethBasket, snBasket2, ethBasket2} {
		btcBasket[0].Amount.Sub(btcBasket[0].Amount, leg[0].Amount)
	}
	body := txcore.TieredTransfer{
		Context: view.Context, Fee: fee, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: in, Sequence: base.TxIn[0].Sequence}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: btcLock, PublicAssets: btcBasket},
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: snLock, PublicAssets: snBasket},
			{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: ethLock, PublicAssets: ethBasket},
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: snLock2, PublicAssets: snBasket2},
			{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: ethLock2, PublicAssets: ethBasket2},
		},
	}
	wallet, err := xapsdk.NewHostWallet(c.root, nativeMRecvSub)
	compactOK(c.t, err)
	twoAssets := body
	twoAssets.Outputs = slices.Clone(body.Outputs)
	foreignAsset := basket[1]
	foreignAsset.Amount = big.NewInt(1)
	twoAssets.Outputs[3].PublicAssets = append(slices.Clone(snBasket2), foreignAsset)
	twoAssets.Outputs[0].PublicAssets = slices.Clone(btcBasket)
	twoAssets.Outputs[0].PublicAssets[1].Amount = new(big.Int).Sub(btcBasket[1].Amount, foreignAsset.Amount)
	if _, _, err := c.client.SignBitcoinAssetExport(c.ctx, q, c.network, wallet, base, twoAssets,
		[]uint64{1, 0, 0, 0, 0}, []xapsdk.BitcoinFeeInput{fund}, seed.gas, compactETFeeSat); !errors.Is(err, txcore.ErrInvalid) {
		c.t.Fatalf("a second exported asset must fail the single-asset rule after exact balance: %v", err)
	}
	signed, source, err := c.client.SignBitcoinAssetExport(c.ctx, q, c.network, wallet, base, body,
		[]uint64{1, 0, 0, 0, 0}, []xapsdk.BitcoinFeeInput{fund}, seed.gas, compactETFeeSat)
	if err != nil {
		c.t.Fatalf("sign Bitcoin three-domain source: %v", err)
	}
	if len(source.Outputs) != 5 || !slices.Equal(source.Inputs, []envelope.OutPoint{in}) ||
		source.Outputs[0].ID != (envelope.OutPoint{Hash: source.HostTxID}) ||
		source.Outputs[1].ID != (envelope.OutPoint{Hash: source.TxID, Index: 1}) ||
		source.Outputs[2].ID != (envelope.OutPoint{Hash: source.TxID, Index: 2}) ||
		source.Outputs[3].ID != (envelope.OutPoint{Hash: source.TxID, Index: 3}) ||
		source.Outputs[4].ID != (envelope.OutPoint{Hash: source.TxID, Index: 4}) || source.Fee.Cmp(fee) != 0 {
		c.t.Fatal("signed Bitcoin source must retain one H:vout and four ordered virtual outputs")
	}
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	c.etBroadcast(btc, raw.Bytes(), source.HostTxID.String())
	hash := c.mineBTC(source.HostTxID.String())
	point := indexapi.TransactionBlock{Height: c.tip(0), Hash: hash}
	_, txs := nativeMBTCBlock(c, seed.btc.Genesis, point.Height, point.Hash)
	if len(txs) != 2 || txs[1].TxHash() != source.HostTxID || txs[1].WitnessHash() != signed.WitnessHash() ||
		!bytes.Equal(c.etRawBitcoin(source.HostTxID.String()), raw.Bytes()) {
		c.t.Fatal("Bitcoin mined a different signed three-domain source")
	}
	c.t.Logf("BTC transparent three-domain source mined: H=%s P=%s block=%d/%s",
		source.HostTxID, source.TxID, point.Height, point.Hash)
	frame, err := xapsdk.BitcoinSatoshiNetAnchor(source, c.network.Budget.Bytes)
	if err != nil {
		c.t.Fatalf("ordinary wallet did not build one complete BTC three-domain registration: %v", err)
	}
	r := new(snwire.MsgTx)
	compactOK(c.t, r.Deserialize(bytes.NewReader(frame.FullBytes())))
	if r.TxHash() != frame.TxID() || r.TxHash() != r.WitnessHash() || len(r.TxIn) != 1 || len(r.TxOut) != 4 ||
		!bytes.Equal(r.TxOut[0].PkScript, snLock) || !r.TxOut[0].Assets.Equal(satBTCOutput(snBasket, snLock).Assets) ||
		!bytes.Equal(r.TxOut[1].PkScript, snLock2) || !r.TxOut[1].Assets.Equal(satBTCOutput(snBasket2, snLock2).Assets) {
		c.t.Fatal("one R must contain two exact SatoshiNet receipts and two Ethereum D3 outputs")
	}
	locator, err := sncommon.ParsePureXAPAscendScript(r.TxIn[0].SignatureScript)
	compactOK(c.t, err)
	displayHost, err := hex.DecodeString(source.HostTxID.String())
	compactOK(c.t, err)
	if len(locator) != 34 || locator[0] != byte(btc>>8) || locator[1] != byte(btc) ||
		!bytes.Equal(locator[2:], displayHost) {
		c.t.Fatal("BTC three-domain R must name the actual source H")
	}
	for i, lock := range [][]byte{ethLock, ethLock2} {
		out := r.TxOut[i+2]
		d3, err := sncommon.ParseDescendD3Script(out.PkScript)
		compactOK(c.t, err)
		if uint32(d3.Destination) != eth || d3.Kind != sncommon.DescendD3XAP || !bytes.Equal(d3.PayScript, lock) ||
			out.Value != 0 || len(out.Assets) != 0 {
			c.t.Fatal("BTC three-domain R changed a signed ETH payment condition")
		}
	}
	observers := []*compactLive{c, x.coreIndex, independent}
	p := source.TxID
	ethID, ethID2 := source.Outputs[2].ID, source.Outputs[4].ID
	host := source.HostTxID.String()
	for _, side := range observers {
		side.waitHeads()
		checkETHBTCOrigin(side, p, host, point)
		status := side.etAccepted(btc, host)
		if status.Block == nil || *status.Block != point || len(status.Actions) != 1 ||
			!slices.Equal(status.Actions[0].Inputs, []string{in.String()}) ||
			!slices.Equal(status.Actions[0].SUTXOIDs, []string{source.Outputs[0].ID.String(), source.Outputs[1].ID.String(), ethID.String(), source.Outputs[3].ID.String(), ethID2.String()}) {
			side.t.Fatalf("the Bitcoin block must record the full signed vector and a single source debit: %+v", status)
		}
		_, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: side.etQuery(), SUTXOID: ethID.String(), RequireBTCImport: true})
		if !errors.Is(err, indexapi.ErrNotReady) {
			side.t.Fatalf("ETH receipt must wait for the complete registration: %v", err)
		}
	}
	wrong := r.Copy()
	wrongLock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(actor.addr))
	compactOK(c.t, err)
	wrong.TxOut[3].PkScript, err = sncommon.DescendD3Script(sncommon.DescendD3Payload{
		Destination: uint16(eth), Kind: sncommon.DescendD3XAP, PayScript: wrongLock,
	})
	compactOK(c.t, err)
	omitted := snwire.NewMsgTx(snwire.TxVersion)
	omitted.AddTxIn(r.TxIn[0])
	omitted.AddTxOut(r.TxOut[2])
	omittedSN := r.Copy()
	omittedSN.TxOut = append(omittedSN.TxOut[:1], omittedSN.TxOut[2:]...)
	omittedETH := r.Copy()
	omittedETH.TxOut = omittedETH.TxOut[:3]
	wrongAsset := r.Copy()
	wrongAsset.TxOut[1].Assets = satBTCOutput(twoAssets.Outputs[3].PublicAssets, snLock2).Assets
	admission := map[string]map[string]mixedRegAdmission{
		"omitted_satoshinet_receipt": x.checkMixedAdmission(omitted, "D3 does not match the original BTC-to-ETH XAP route"),
		"omitted_second_satoshinet":  x.checkMixedAdmission(omittedSN, "Bitcoin source does not authorize the native Anchor outputs"),
		"omitted_second_ethereum":    x.checkMixedAdmission(omittedETH, "Bitcoin source does not authorize the native Anchor outputs"),
		"substituted_second_asset":   x.checkMixedAdmission(wrongAsset, "Bitcoin source does not authorize the native Anchor outputs"),
		"wrong_ethereum_lock":        x.checkMixedAdmission(wrong, "Bitcoin source does not authorize the native Anchor outputs"),
		"complete_registration":      x.checkMixedAdmission(r, ""),
	}
	c.t.Logf("BTC three-domain registration admission: partial receipt and wrong ETH condition rejected on both nodes")
	height, parent := x.tip()
	reg := x.member(height+1, parent, frame.TxID(), frame.FullBytes())
	child := x.plain(int(reg.height)+1, reg.hash)
	snID := snwire.OutPoint{Hash: reg.txid}
	snID2 := snwire.OutPoint{Hash: reg.txid, Index: 1}
	for _, side := range observers {
		side.waitHeads()
		q := side.etQuery()
		if q.ExpectedView.MatureBlock(btc, point) {
			side.t.Fatal("expected the real Bitcoin source before its maturity boundary")
		}
		for _, id := range []snwire.OutPoint{snID, snID2} {
			if _, err := side.client.AnchorOutput(side.ctx, q, btc, host, id); !errors.Is(err, indexapi.ErrNotReady) {
				side.t.Fatalf("the immature Bitcoin source made SatoshiNet receipt %s available: %v", id, err)
			}
		}
		for _, id := range []envelope.OutPoint{ethID, ethID2} {
			if _, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q,
				SUTXOID: id.String(), RequireBTCImport: true}); !errors.Is(err, indexapi.ErrNotReady) {
				side.t.Fatalf("the immature Bitcoin source made Ethereum receipt %s available: %v", id, err)
			}
		}
	}
	c.etBTCDepth()
	receipt := routeAnchorT(c, etD3Head(c, 0), etD3Head(c, 2), child, btc, host, in, snID)
	receipt2 := routeAnchorT(c, etD3Head(c, 0), etD3Head(c, 2), child, btc, host, in, snID2)
	regPoint := indexapi.TransactionBlock{Height: reg.height, Hash: reg.hash.String()}
	for _, side := range observers {
		side.waitHeads()
		checkETHBTCOrigin(side, envelope.TxID(reg.txid), reg.txid.String(), regPoint)
		q := side.etQuery()
		out, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: ethID.String(), RequireBTCImport: true})
		if err != nil {
			side.t.Fatalf("publish first mature BTC-to-ETH output %s: %v", ethID, err)
		}
		out2, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: ethID2.String(), RequireBTCImport: true})
		if err != nil {
			side.t.Fatalf("publish second mature BTC-to-ETH output %s: %v", ethID2, err)
		}
		if _, err := side.client.AnchorOutput(side.ctx, q, btc, host, snwire.OutPoint{Hash: reg.txid, Index: 2}); !errors.Is(err, indexapi.ErrRequest) {
			side.t.Fatalf("the Ethereum D3 appeared as a SatoshiNet wallet output: %v", err)
		}
		if !out.Current || out.Block != point || out.HostTxID != host ||
			out.Registration == nil || *out.Registration != regPoint || !out2.Current || out2.Block != point ||
			out2.HostTxID != host || out2.Registration == nil || *out2.Registration != regPoint {
			side.t.Fatal("the Ethereum output must mature at the same R and real BTC H")
		}
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: btc, From: point.Height, To: point.Height})
		compactOK(side.t, err)
		row, ok := nativeTD3Page(side, q, sn, reg.height, reg.hash.String())
		if !ok || row.TotalFee != "0" || fees.Mature != fee.String() || fees.Immature != "0" {
			side.t.Fatal("three-domain source and registration must settle exactly one protocol fee")
		}
	}
	// Only Bitcoin changes fork; the signed registration remains in its
	// actual SatoshiNet block. None of the three source rights can escape.
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{point.Hash}, false, &ignored)
	if c.tip(0) != point.Height-1 {
		c.t.Fatal("Bitcoin did not detach the exact three-domain source")
	}
	c.requireBTCPoolRaw(host, raw.Bytes())
	c.reorgEmptyBTC(point.Height + compactETBTCDepth + 1)
	orphan := etD3Head(c, 0)
	for _, side := range observers {
		side.waitHeads()
		q := side.etQuery()
		local, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: source.Outputs[0].ID.String()})
		if err != nil && !errors.Is(err, indexapi.ErrNotFound) && !errors.Is(err, indexapi.ErrNotReady) || err == nil && local.Current {
			side.t.Fatalf("Bitcoin change was published from the detached source: %+v %v", local, err)
		}
		if _, err := side.client.AnchorOutput(side.ctx, q, btc, host, snID); !errors.Is(err, indexapi.ErrNotReady) && !errors.Is(err, indexapi.ErrNotFound) {
			side.t.Fatalf("the detached SatoshiNet payment was available: %v", err)
		}
		if _, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: ethID.String(), RequireBTCImport: true}); !errors.Is(err, indexapi.ErrNotReady) && !errors.Is(err, indexapi.ErrNotFound) {
			side.t.Fatalf("the detached Ethereum payment was available: %v", err)
		}
		if _, err := side.client.AnchorOutput(side.ctx, q, btc, host, snID2); !errors.Is(err, indexapi.ErrNotReady) && !errors.Is(err, indexapi.ErrNotFound) {
			side.t.Fatalf("the second detached SatoshiNet payment was available: %v", err)
		}
		if _, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: ethID2.String(), RequireBTCImport: true}); !errors.Is(err, indexapi.ErrNotReady) && !errors.Is(err, indexapi.ErrNotFound) {
			side.t.Fatalf("the second detached Ethereum payment was available: %v", err)
		}
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: btc, From: point.Height, To: point.Height})
		compactOK(side.t, err)
		if fees.Mature != "0" || fees.Immature != "0" {
			side.t.Fatalf("the detached Bitcoin source retained its fee: %+v", fees)
		}
		if _, ok := nativeTD3Page(side, q, sn, reg.height, reg.hash.String()); !ok {
			side.t.Fatal("the Bitcoin reorg detached the canonical SatoshiNet registration block")
		}
	}
	recoveredHash := c.mineBTC(fmt.Sprintf("%x", raw.Bytes()))
	recovered := indexapi.TransactionBlock{Height: c.tip(0), Hash: recoveredHash}
	_, recoveredTxs := nativeMBTCBlock(c, seed.btc.Genesis, recovered.Height, recovered.Hash)
	if int64(recovered.Height) <= orphan.Height || recovered.Hash == point.Hash || len(recoveredTxs) != 2 ||
		recoveredTxs[1].TxHash() != source.HostTxID || recoveredTxs[1].WitnessHash() != signed.WitnessHash() {
		c.t.Fatal("the Bitcoin replacement did not include the same signed source")
	}
	c.etBTCDepth()
	checkRecovered := func(side *compactLive) {
		side.waitHeads()
		// The BTC source can catch up before the original R is replayed.
		actual := routeAnchorT(side, etD3Head(side, 0), etD3Head(side, 2), child, btc, host, in, snID)
		actual2 := routeAnchorT(side, etD3Head(side, 0), etD3Head(side, 2), child, btc, host, in, snID2)
		q := side.etQuery()
		checkETHBTCOrigin(side, p, host, recovered)
		local, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: source.Outputs[0].ID.String()})
		compactOK(side.t, err)
		ethNote, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: ethID.String(), RequireBTCImport: true})
		compactOK(side.t, err)
		ethNote2, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: ethID2.String(), RequireBTCImport: true})
		compactOK(side.t, err)
		if !local.Current || local.Block != recovered || !ethNote.Current || ethNote.Block != recovered ||
			ethNote.Registration == nil || *ethNote.Registration != regPoint || !ethNote2.Current || ethNote2.Block != recovered ||
			ethNote2.Registration == nil || *ethNote2.Registration != regPoint || !bytes.Equal(actual.PkScript, snLock) ||
			!actual.Assets.Equal(r.TxOut[0].Assets) || !bytes.Equal(actual2.PkScript, snLock2) ||
			!actual2.Assets.Equal(r.TxOut[1].Assets) {
			side.t.Fatal("Bitcoin reorg did not restore all five signed outputs and the original R")
		}
		feeAt, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: btc, From: recovered.Height, To: recovered.Height})
		compactOK(side.t, err)
		feeGone, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: btc, From: point.Height, To: point.Height})
		compactOK(side.t, err)
		if feeAt.Mature != fee.String() || feeAt.Immature != "0" || feeGone.Mature != "0" || feeGone.Immature != "0" {
			side.t.Fatalf("Bitcoin source replacement did not retain exactly one fee: %+v %+v", feeAt, feeGone)
		}
	}
	for _, side := range observers {
		checkRecovered(side)
	}
	c.t.Logf("BTC three-domain source restored in all three domains: H=%s R=%s", host, reg.txid)
	cold := *c
	replay(&cold, false)
	checkRecovered(&cold)
	cold.stop()
	replay(&cold, true)
	defer cold.stop()
	checkRecovered(&cold)
	observers = append(observers, &cold)
	btcCoin := nativeTD3Coin{id: source.Outputs[0].ID, birth: indexapi.Frontier{Height: int64(recovered.Height), Hash: recovered.Hash}, slot: 1, tx: recoveredTxs[1]}
	btcSpend := c.routeBTCSpend(seed, mint.deploy, btcCoin, satBTCOutput(btcBasket, btcLock))
	for _, side := range observers {
		side.waitHeads()
		if !btcSpend.check(side, side.etQuery()) {
			side.t.Fatal("independent Indexer did not verify the actual BTC change spend")
		}
	}
	snSpend := x.spendRouteT(seed, mint.deploy, child, snID, receipt, snOwner, []uint32{9})
	snSpend2 := x.spendRouteT(seed, mint.deploy, snSpend, snID2, receipt2, snOwner2, []uint32{8})
	var ethView txcore.View
	ethQuery := etD3Wait(c, etD3Head(c, 0), etD3Head(c, 2), snSpend2.height, snSpend2.hash, func(q indexapi.Query) bool {
		var err error
		ethView, err = etD3GasViewAt(c, q, eth, seed.gas, c.network.Policy.Precision())
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	ethSpend := etD3Pay(c, ethQuery, ethView, etD3Want{id: ethID, child: child.hash, gas: ethView.NativeDeployments["gas"],
		precision: ethView.Policy.Gas.Precision, amount: ethBasket[0].Amount, condition: ethLock}, actor, etD3Actor(c, 4), ethBasket)
	c.readETLocalT(ethSpend, seed.gas)
	ethQuery = c.etQuery()
	ethView = etD3GasView(c, ethQuery, eth, seed.gas, c.network.Policy.Precision())
	ethSpend2 := etD3Pay(c, ethQuery, ethView, etD3Want{id: ethID2, child: child.hash, gas: ethView.NativeDeployments["gas"],
		precision: ethView.Policy.Gas.Precision, amount: ethBasket2[0].Amount, condition: ethLock2}, actor2, actor, ethBasket2)
	for _, side := range observers {
		side.readETLocalT(ethSpend2, seed.gas)
		side.waitHeads()
		if !nativeTD3InputOnChain(side, side.etQuery(), sn, []string{snID.String(), snID2.String()}, []bool{true, true}) {
			side.t.Fatal("the SatoshiNet successor did not consume the actual registration output")
		}
	}
	c.t.Logf("BTC transparent three-domain PASS: source=%s registration=%s BTC spend=%s SatoshiNet spends=%s,%s ETH spends=%s,%s",
		host, reg.txid, btcSpend.tx.TxHash(), snSpend.txid, snSpend2.txid, ethSpend.host, ethSpend2.host)
	return map[string]any{"bitcoin_host": host, "bitcoin_source": point, "source_fee": fee.String(), "bitcoin_change": source.Outputs[0].ID.String(), "bitcoin_local": btcSpend.report(),
		"registration_admission": admission, "bitcoin_source_recovered": recovered,
		"fresh_replay": true, "reopened": true,
		"satoshinet_registration": reg.txid.String(), "satoshinet_receipt": snID.String(), "satoshinet_local": snSpend.txid.String(),
		"ethereum_receipt": ethID.String(), "ethereum_local": ethSpend.host,
		"satoshinet_receipt_2": snID2.String(), "satoshinet_local_2": snSpend2.txid.String(),
		"ethereum_receipt_2": ethID2.String(), "ethereum_local_2": ethSpend2.host}
}

func satBTCOutput(basket []txcore.TieredPublicAsset, lock []byte) *snwire.TxOut {
	assets := make(snwire.TxAssets, len(basket))
	for i, entry := range basket {
		assets[i].Name = snwire.AssetName{Protocol: "xap", Type: "f", Ticker: entry.Ticker}
		assets[i].Amount.Precision, assets[i].Amount.Value = int(entry.Precision), entry.Amount
	}
	return snwire.NewTxOut(0, assets, lock)
}
