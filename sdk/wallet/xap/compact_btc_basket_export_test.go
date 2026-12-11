//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"math/big"
	"path/filepath"
	"slices"
	"testing"

	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func btcBasketExportLayouts() []txcore.BasketLayout {
	t := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}
	t2 := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 2}
	m := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 1}
	m3 := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 3}
	f := txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 1}
	return []txcore.BasketLayout{
		{Inputs: []txcore.BasketRow{t, t, t, t}, Outputs: []txcore.BasketRow{t2, m, f}},
		{Inputs: []txcore.BasketRow{t2, m, f}, Outputs: []txcore.BasketRow{m3}},
		{Inputs: []txcore.BasketRow{m3}, Outputs: []txcore.BasketRow{t, t, f, t, m}, CrossDomain: true, MultiAsset: true},
	}
}

func TestCompactBTCBasketExportRegtest(t *testing.T) {
	if !*btcBasketExportCase || !checkETSemiSelection(t) || !checkETFullMode(t) {
		t.Skip("requires the owned BTC basket export runner")
	}
	runETHSNFixture(t, "compact-btc-basket-export-report.json",
		func(x *ethSNStock, _ ethSNBlock, seed ethSNSeed, proofs etSemiProofs, _ *txcore.SemiVerifier) map[string]any {
			return x.runBTCBasketExport(seed, proofs)
		})
}

func (c *compactLive) gasAt(id envelope.OutPoint, q indexapi.Query) *big.Int {
	c.t.Helper()
	p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id.String()})
	compactOK(c.t, err)
	base, err := xwire.ParseBase(p.Base, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	o := txcore.TransparentOutputDescriptor(base, int(p.Output))
	if len(o.PublicAssets) != 1 || o.PublicAssets[0].Ticker != "gas" {
		c.t.Fatal("expected a real GAS funding output")
	}
	return o.PublicAssets[0].Amount
}

func (c *compactLive) signRouteBasket(q indexapi.Query, v txcore.View, profile int, base *btcwire.MsgTx,
	funds []xapsdk.BitcoinFeeInput, req xapsdk.BitcoinBasketRequest) *btcwire.MsgTx {
	c.t.Helper()
	proof, err := config.LoadBasketProfile(filepath.Join(c.dir, "compact-params"), c.manifest.BasketProfiles[profile], c.network.Budget)
	compactOK(c.t, err)
	tx, err := c.client.SignBitcoinBasket(c.ctx, q, c.network, c.signer, base, funds, v, proof, req)
	compactOK(c.t, err)
	return tx
}

func (x *ethSNStock) runBTCBasketExport(seed ethSNSeed, proofs etSemiProofs) map[string]any {
	c := x.owner
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	ethSNFund(c)
	mints, gas := c.fundETGas(4, false)
	seed.gas = gas
	business := c.issueBTCPaidT(mints[0], "walletbasket")
	second := c.issueBTCPaidBatch(mints[1], "walletbasketb", 6_789, 2)
	if business.deploy.Host == second.deploy.Host || business.deploy.Terms.Ticker == second.deploy.Terms.Ticker {
		c.t.Fatal("basket export requires two distinct mined business deployments")
	}
	deploys := []txcore.BTCPublicMintDeployment{business.deploy, second.deploy}
	_, _, mintGas := c.etFundedBase(mints[2])
	snPay, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(12))
	compactOK(c.t, err)
	tPay, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(13))
	compactOK(c.t, err)
	fActor := etD3Actor(c, 25)
	c.fundETLocalNative(fActor.addr)
	fGasPay, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(fActor.addr))
	compactOK(c.t, err)
	funding, gasReg := x.fundBTCMixedTargets(mints[3], []uint32{eth, sn}, [][]byte{fGasPay, snPay})

	q, v := c.basketView(gas, deploys)
	keys := compactHDIn(c.t, 3, v.Context.Universe)
	owner, err := xapsdk.CompactRecipient(keys)
	compactOK(c.t, err)
	gasAsset := func(amount *big.Int) txcore.TieredPublicAsset {
		return txcore.TieredPublicAsset{Ticker: "gas", Precision: v.Policy.Gas.Precision, Amount: amount}
	}
	entry := func(ticker string, amount *big.Int) txcore.SemiEntry {
		return txcore.SemiEntry{Name: common.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: ticker}, Amount: amount}
	}
	receipt := func(asset txcore.SemiEntry, recipient txcore.Recipient) *txcore.BasketReceipt {
		return &txcore.BasketReceipt{Seed: etFullSeed(c.t), Recipient: recipient, Assets: []txcore.SemiEntry{asset}}
	}
	businessEntry := entry(business.deploy.Terms.Ticker, business.deploy.Terms.MintAmount)
	secondEntry := entry(second.deploy.Terms.Ticker, second.deploy.Terms.MintAmount)
	ids := []envelope.OutPoint{business.ids[0], business.ids[1], mintGas, second.ids[0]}
	base, funds, value, lock := c.basketInputs(ids)
	base.AddTxOut(btcwire.NewTxOut(value-100_000, lock))
	base.AddTxOut(btcwire.NewTxOut(100_000, lock))
	localM, err := txcore.BTCSemiPayment(lock)
	compactOK(c.t, err)
	total := new(big.Int).Add(c.gasAt(business.ids[1], q), c.gasAt(mintGas, q))
	seedFee := c.basketQuote(v, btcBasketExportLayouts()[0])
	localQty := c.etFixtureGas(250)
	localChange := new(big.Int).Sub(total, new(big.Int).Add(seedFee, localQty))
	localAssets := []txcore.TieredPublicAsset{gasAsset(localChange), {Ticker: business.deploy.Terms.Ticker,
		Precision: business.deploy.Terms.Precision, Amount: business.deploy.Terms.MintAmount}}
	setup := xapsdk.BitcoinBasketRequest{Transfer: txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids), ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: lock, PublicAssets: localAssets},
			{Tier: txcore.TierAssetHidden, SpendChain: btc, PaymentCommitment: localM},
			{Tier: txcore.TierFullyHidden, SpendChain: btc},
		}}, Routes: []uint64{1, 2, 0}, Receipts: []*txcore.BasketReceipt{nil, receipt(entry("gas", localQty), owner), receipt(secondEntry, owner)},
		Sender: keys.SenderRecovery, FeeSat: compactETFeeSat}
	seedTx := c.signRouteBasket(q, v, 0, base, funds, setup)
	seedAction, local := c.publishBasket(seedTx, *q.ExpectedView, seedFee, 0)
	c.etBTCDepth()
	q, v = c.basketView(gas, deploys)
	localBody, err := txcore.EncodeTieredTransfer(local.Body, c.network.Budget.Bytes)
	compactOK(c.t, err)
	openedM, err := txcore.OpenSemiGroup(v, localBody, c.network.Budget.Bytes, 0, keys.ViewSecret)
	compactOK(c.t, err)
	openedF, err := local.OpenFull(v, 2, keys.ViewSecret, owner.OwnerRoot, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(openedM) != 1 || !equalBasket(openedM[0].Assets, []txcore.SemiEntry{entry("gas", localQty)}) {
		c.t.Fatal("local M receipt did not recover its GAS")
	}
	fullAssets := []txcore.FullNativeAsset{{Name: secondEntry.Name, Deploy: second.deploy.Host,
		Precision: second.deploy.Terms.Precision, Amount: secondEntry.Amount}}
	checkMixedFBalance(c, openedF, fullAssets)
	defer clear(openedM[0].Seed[:])
	defer clear(openedF.Seed[:])
	ids = make([]envelope.OutPoint, len(seedAction.SUTXOIDs))
	for i, text := range seedAction.SUTXOIDs {
		ids[i], err = indexapi.ParseOutPoint(text)
		compactOK(c.t, err)
	}
	base, funds, value, lock = c.basketInputs(ids[:2])
	base.AddTxOut(btcwire.NewTxOut(value, lock))
	mergeFee := c.basketQuote(v, btcBasketExportLayouts()[1])
	gasAfterMerge := new(big.Int).Sub(total, new(big.Int).Add(seedFee, mergeFee))
	mergedAssets := []txcore.SemiEntry{entry("gas", gasAfterMerge), businessEntry, secondEntry}
	merge := xapsdk.BitcoinBasketRequest{Transfer: txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids), ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierAssetHidden, SpendChain: btc, PaymentCommitment: localM}}},
		Routes: []uint64{1}, Receipts: []*txcore.BasketReceipt{{Seed: etFullSeed(c.t), Recipient: owner, Assets: mergedAssets}},
		Openings: map[envelope.OutPoint]txcore.BasketSpend{
			ids[1]: {Seed: openedM[0].Seed, Assets: openedM[0].Assets},
			ids[2]: {Seed: openedF.Seed, Secret: keys.SpendSecret, Assets: []txcore.SemiEntry{secondEntry}},
		}, Sender: keys.SenderRecovery, FeeSat: compactETFeeSat}
	mergeTx := c.signRouteBasket(q, v, 1, base, funds, merge)
	mergeAction, mergedBasket := c.publishBasket(mergeTx, *q.ExpectedView, mergeFee, 1)
	if !slices.Equal(mergeAction.Inputs, etLocalTIDs(ids)) || len(mergeAction.SUTXOIDs) != 1 {
		c.t.Fatal("merge must spend the BTC T/M/F inputs into one sUTXO")
	}
	merged, err := indexapi.ParseOutPoint(mergeAction.SUTXOIDs[0])
	compactOK(c.t, err)
	mergedBody, err := txcore.EncodeTieredTransfer(mergedBasket.Body, c.network.Budget.Bytes)
	compactOK(c.t, err)
	mergedOpening, err := txcore.OpenSemiGroup(v, mergedBody, c.network.Budget.Bytes, 0, keys.ViewSecret)
	compactOK(c.t, err)
	if len(mergedOpening) != 1 || !equalBasket(mergedOpening[0].Assets, mergedAssets) {
		c.t.Fatal("recipient must recover both business assets and GAS from the merged M basket")
	}
	defer clear(mergedOpening[0].Seed[:])
	c.t.Logf("BTC_BASKET_EXPORT_MERGE basket=%s inputs=%d fee=%s", merged, len(ids), mergeFee)
	c.etBTCDepth()
	q, v = c.basketView(gas, deploys)
	ids = []envelope.OutPoint{merged}
	base, funds, value, lock = c.basketInputs(ids)
	base.AddTxOut(btcwire.NewTxOut(value-100_000, lock))
	base.AddTxOut(btcwire.NewTxOut(100_000, lock))
	layout := btcBasketExportLayouts()[2]
	feeInputs := make(nativeMFees, len(ids))
	for i, row := range layout.Inputs {
		feeInputs[ids[i]] = txcore.TieredFeeRecord{Tier: row.Tier, SpendChain: btc, Entries: row.Entries}
	}
	foreign := []uint32{btc, btc, eth, sn, sn}
	var feeOuts []txcore.TieredFeeRecord
	for i, row := range layout.Outputs {
		feeOuts = append(feeOuts, txcore.TieredFeeRecord{Tier: row.Tier, SpendChain: foreign[i], Entries: row.Entries})
	}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, btc, v.Height, ids, feeInputs, feeOuts, new(big.Int))
	compactOK(c.t, err)
	tQty := c.etFixtureGas(150)
	snAsset := entry(businessEntry.Name.Ticker, big.NewInt(2_345))
	businessChange := localAssets[1]
	businessChange.Amount = new(big.Int).Sub(businessEntry.Amount, snAsset.Amount)
	change := new(big.Int).Sub(gasAfterMerge, fee)
	change.Sub(change, tQty)
	mKeys := compactHDIn(c.t, 12, v.Context.Universe)
	fKeys := compactHDIn(c.t, 25, v.Context.Universe)
	mOwner, err := xapsdk.CompactRecipient(mKeys)
	compactOK(c.t, err)
	fOwner, err := xapsdk.CompactRecipient(fKeys)
	compactOK(c.t, err)
	mPay, err := txcore.BTCSemiPayment(snPay)
	compactOK(c.t, err)
	export := xapsdk.BitcoinBasketRequest{Transfer: txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids), ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{businessChange}},
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{gasAsset(change)}},
			{Tier: txcore.TierFullyHidden, SpendChain: eth},
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: tPay, PublicAssets: []txcore.TieredPublicAsset{gasAsset(tQty)}},
			{Tier: txcore.TierAssetHidden, SpendChain: sn, PaymentCommitment: mPay},
		}}, Routes: []uint64{1, 2, 0, 0, 0}, Receipts: []*txcore.BasketReceipt{nil, nil, receipt(secondEntry, fOwner), nil, receipt(snAsset, mOwner)},
		Openings: map[envelope.OutPoint]txcore.BasketSpend{
			merged: {Seed: mergedOpening[0].Seed, Assets: mergedOpening[0].Assets},
		}, Sender: keys.SenderRecovery, FeeSat: compactETFeeSat}
	tx := c.signRouteBasket(q, v, 2, base, funds, export)
	a, basket := c.publishBasket(tx, *q.ExpectedView, fee, 0)
	if len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != merged || !slices.Equal(a.Inputs, []string{merged.String()}) {
		c.t.Fatal("multi-chain split must spend the exact merged sUTXO with one Bitcoin input")
	}
	if len(a.SUTXOIDs) != len(foreign) || !bytes.Equal(a.Envelope, c.etAccepted(btc, tx.TxHash().String()).Actions[0].Envelope) {
		c.t.Fatal("multi-chain split did not retain every output of the signed transaction")
	}
	for i, want := range []txcore.TieredPublicAsset{businessChange, gasAsset(change)} {
		got := basket.Body.Outputs[i].PublicAssets
		physical := envelope.OutPoint{Hash: tx.TxHash(), Index: uint32(i)}
		if a.SUTXOIDs[i] != physical.String() || tx.TxOut[i].Value != base.TxOut[i].Value || !bytes.Equal(tx.TxOut[i].PkScript, lock) ||
			len(got) != 1 || got[0].Ticker != want.Ticker || got[0].Precision != want.Precision || got[0].Amount.Cmp(want.Amount) != 0 {
			c.t.Fatal("the two BTC outputs must keep separate, exact business and GAS balances")
		}
	}
	host := tx.TxHash().String()
	c.t.Logf("BTC basket export accepted H=%s P=%s", host, a.TxID)
	c.waitHeads()
	x.coreIndex.waitHeads()
	if uint64(a.Index) >= uint64(len(tx.TxOut)) {
		c.t.Fatal("the accepted carrier index must identify an actual Bitcoin output")
	}
	payload, present, err := chainindex.OPReturn(tx.TxOut[a.Index].PkScript, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if !present || !bytes.Equal(payload, a.Envelope) {
		c.t.Fatal("the accepted carrier index must identify the signed basket payload")
	}
	frame, err := xapsdk.BitcoinBasketRegistration(v.Context, tx, a.Index, [][]byte{snPay}, c.network)
	compactOK(c.t, err)
	var r snwire.MsgTx
	compactOK(c.t, r.DeserializeBytes(frame.BaseBytes()))
	if len(r.TxOut) != 3 || snwire.BTCAnchorReceiptCount(r.TxOut) != 2 || r.TxOut[0].SAssets != nil || r.TxOut[1].SAssets == nil {
		c.t.Fatal("registration did not preserve two actual T/M receipts followed by the F marker")
	}
	wrong := r.Copy()
	wrong.TxOut[0], wrong.TxOut[1] = wrong.TxOut[1], wrong.TxOut[0]
	x.checkMixedAdmission(wrong, "registration differs from the signed Bitcoin basket")
	x.checkMixedAdmission(&r, "")
	h, parent := x.tip()
	reg := x.member(h+1, parent, frame.TxID(), frame.BaseBytes())
	var regBlock snwire.MsgBlock
	compactOK(c.t, regBlock.Deserialize(bytes.NewReader(reg.raw)))
	registrations := 0
	for _, candidate := range regBlock.Transactions {
		if len(candidate.TxIn) == 1 && bytes.Equal(candidate.TxIn[0].SignatureScript, r.TxIn[0].SignatureScript) {
			registrations++
			if candidate.TxHash() != reg.txid {
				c.t.Fatal("another registration claimed the same Bitcoin basket")
			}
		}
	}
	if registrations != 1 {
		c.t.Fatalf("expected one registration for the Bitcoin basket, found %d", registrations)
	}
	child := x.plain(int(reg.height)+1, reg.hash)
	c.etBTCDepth()
	c.waitHeads()
	p, err := indexapi.ParseTxID(a.TxID)
	compactOK(c.t, err)
	fID := envelope.OutPoint{Hash: p, Index: 2}
	tID, mID := snwire.OutPoint{Hash: reg.txid}, snwire.OutPoint{Hash: reg.txid, Index: 1}
	pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: c.etQuery(), SUTXOID: fID.String(), RequireBTCImport: true})
	compactOK(c.t, err)
	if pub.Registration == nil || pub.Registration.Hash != reg.hash.String() || pub.HostTxID != host {
		c.t.Fatal("Ethereum F receipt did not match the actual registration and original BTC host")
	}
	c.t.Logf("BTC basket registered R=%s, proving T/M/F recipient spends", reg.txid)
	tSpend := x.spendRouteT(seed, business.deploy, child, tID, r.TxOut[0], 13, []uint32{14})
	body, err := txcore.EncodeTieredTransfer(basket.Body, c.network.Budget.Bytes)
	compactOK(c.t, err)
	semi, err := txcore.OpenSemiGroup(v, body, c.network.Budget.Bytes, 1, mKeys.ViewSecret)
	compactOK(c.t, err)
	if len(semi) != 1 || semi[0].Index != 4 || !equalBasket(semi[0].Assets, []txcore.SemiEntry{snAsset}) {
		c.t.Fatal("SatoshiNet M recipient failed to recover the exact original payment")
	}
	defer clear(semi[0].Seed[:])
	deploy := xapsdk.BTCPublicDeploymentSnapshot{Terms: business.deploy.Terms,
		Origin: indexapi.ActionOriginResponse{Chain: btc, HostTxID: business.deploy.Host.HostTxID}}
	mSpend := x.spendBTCMixedMSN(seed, proofs, deploy, mID, snwire.OutPoint{Hash: gasReg.txid}, r.TxOut[1], 4, 12, semi[0], funding, tSpend.hash)
	fOpen, err := basket.OpenFull(v, fID.Index, fKeys.ViewSecret, fOwner.OwnerRoot, c.network.Budget.Bytes)
	compactOK(c.t, err)
	checkMixedFBalance(c, fOpen, fullAssets)
	defer clear(fOpen.Seed[:])
	full := ethSNFullResult{gasRef: gas, ticker: second.deploy.Terms.Ticker,
		deployment: second.deploy.Host, asset: txcore.Asset{Precision: second.deploy.Terms.Precision}}
	fSpend := x.spendMixedFETH(seed, full, btcFRecipient{account: 25, host: host, raw: a.Envelope, base: a.Base,
		source: fID, opening: fOpen, owner: fKeys}, funding.Outputs[1].ID, funding.Outputs[1].Descriptor)
	cold := x.startCold("")
	c.waitHeads()
	wantChains := c.etQuery().ExpectedView.Chains
	epochs := make(map[string]bool)
	for _, side := range []*compactLive{c, x.coreIndex, cold} {
		side.waitHeads()
		fSpend.check(side)
		q := side.etQuery()
		if !slices.Equal(q.ExpectedView.Chains, wantChains) || epochs[q.ExpectedView.ReplayEpoch] {
			side.t.Fatal("the three independent Indexers must agree on all chain frontiers")
		}
		epochs[q.ExpectedView.ReplayEpoch] = true
		if !mNativeActionAccepted(side, q, reg) || !mNativeActionAccepted(side, q, tSpend) || !mNativeActionAccepted(side, q, mSpend) ||
			!nativeTD3InputOnChain(side, q, sn, []string{tID.String(), mID.String()}, []bool{true, true}) ||
			!nativeTD3InputOnChain(side, q, sn, []string{(snwire.OutPoint{Hash: tSpend.txid}).String(),
				(snwire.OutPoint{Hash: mSpend.txid}).String()}, []bool{false, false}) {
			side.t.Fatal("Indexer did not apply the registration and both SatoshiNet recipient spends")
		}
		imported, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: fID.String(), RequireBTCImport: true})
		compactOK(side.t, err)
		if imported.Registration == nil || *imported.Registration != *pub.Registration ||
			imported.HostTxID != host || imported.TxID != a.TxID || imported.Output != fID.Index {
			side.t.Fatal("Ethereum F receipt must originate from the same Bitcoin transaction and SatoshiNet registration")
		}
		side.assertBasketSpent(mergeAction.Inputs, true)
		side.assertBasketSpent([]string{merged.String()}, true)
		side.assertBasketSpent(a.SUTXOIDs[:2], false)
		accepted := side.etAccepted(btc, host)
		if len(accepted.Actions) != 1 || !slices.Equal(accepted.Actions[0].Inputs, []string{merged.String()}) ||
			accepted.Actions[0].TxID != a.TxID || !slices.Equal(accepted.Actions[0].SUTXOIDs, a.SUTXOIDs) ||
			!bytes.Equal(accepted.Actions[0].Base, a.Base) || !bytes.Equal(accepted.Actions[0].Envelope, a.Envelope) {
			side.t.Fatal("Indexer disagreed on the exact merged input or multi-chain split")
		}
		origin := accepted.Block
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: btc, From: origin.Height, To: origin.Height})
		compactOK(side.t, err)
		regPage, ok := nativeTD3Page(side, q, sn, reg.height, reg.hash.String())
		if !ok || regPage.TotalFee != "0" || fees.Total != fee.String() || fees.Mature != fee.String() {
			c.t.Fatal("only the original Bitcoin block should charge the full basket fee")
		}
	}
	c.t.Logf("BTC_BASKET_EXPORT_PASS H=%s R=%s T=%s M=%s F=%s fee=%s", host, reg.txid, tSpend.txid, mSpend.txid, fSpend.host, fee)
	return map[string]any{"merged": merged.String(), "merge_fee": mergeFee.String(), "host": host, "registration": reg.txid.String(), "fee": fee.String(),
		"sn_asset": businessEntry.Name.Ticker, "sn_deployment": business.deploy.Host.HostTxID, "sn_atoms": snAsset.Amount.String(),
		"eth_asset": secondEntry.Name.Ticker, "eth_deployment": second.deploy.Host.HostTxID, "eth_atoms": secondEntry.Amount.String(), "indexers": len(epochs),
		"spends": []string{tSpend.txid.String(), mSpend.txid.String(), fSpend.host}}
}
