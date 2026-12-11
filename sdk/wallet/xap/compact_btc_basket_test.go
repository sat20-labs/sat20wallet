package xap_test

import (
	"bytes"
	"encoding/hex"
	"flag"
	"math/big"
	"path/filepath"
	"slices"
	"testing"

	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

var btcBasketCase = flag.Bool("xap.btc-basket", false, "Run the owned BTC basket merge and split")

func TestCompactBTCBasketRegtest(t *testing.T) {
	if !*btcBasketCase || *btcWalletRestore || !compactETPrivateBTCMints() {
		t.Skip("requires the owned Bitcoin basket runner")
	}
	testCompactThreeChain(t, nil)
}

func btcBasketLayouts() []txcore.BasketLayout {
	t := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}
	m := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 1}
	f := txcore.BasketRow{Tier: txcore.TierFullyHidden, Entries: 1}
	basket := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 4}
	return []txcore.BasketLayout{
		{Inputs: []txcore.BasketRow{t, t, m, f, f}, Outputs: []txcore.BasketRow{basket}},
		{Inputs: []txcore.BasketRow{basket}, Outputs: []txcore.BasketRow{t, m, f, t}},
	}
}

func (c *compactLive) basketMintOpening(trace etBTCPrivateMint) xapsdk.BitcoinPrivateMintRecovery {
	c.t.Helper()
	var rawHex string
	regtestRPC(c.t, c.btc, "getblock", []any{trace.Block, 0}, false, &rawHex)
	raw, err := hex.DecodeString(rawHex)
	compactOK(c.t, err)
	id, err := indexapi.ParseTxID(trace.P)
	compactOK(c.t, err)
	keys := compactHDIn(c.t, trace.account, c.network.Policy.Instance().Universe)
	r, err := c.client.RecoverRegtestBitcoinPrivateMint(c.ctx, c.etQuery(), c.network, id, raw, keys)
	compactOK(c.t, err)
	return r
}

func (c *compactLive) basketView(ref asset.Ref, deploys []txcore.BTCPublicMintDeployment) (indexapi.Query, txcore.View) {
	c.t.Helper()
	q := c.etQuery()
	v, snapshot, err := c.client.CompactPublicDeploymentView(c.ctx, q, c.chain(0), []asset.Ref{ref}, c.network)
	compactOK(c.t, err)
	if !snapshot.View.Equal(*q.ExpectedView) {
		c.t.Fatal("basket view changed while resolving GAS")
	}
	for _, d := range deploys {
		v.NativeDeployments[d.Terms.Ticker] = d.Host
		v.NativeAssets[d.Terms.Ticker] = txcore.Asset{Precision: d.Terms.Precision}
	}
	return q, v
}

func (c *compactLive) basketQuote(v txcore.View, layout txcore.BasketLayout) *big.Int {
	c.t.Helper()
	rates, err := amount.FeeRatesAt(v.Context.Chain, v.Height)
	compactOK(c.t, err)
	q := rates.NewFee()
	for _, in := range layout.Inputs {
		compactOK(c.t, q.Add(amount.FeeTier(in.Tier), true))
	}
	for _, out := range layout.Outputs {
		compactOK(c.t, q.Add(amount.FeeTier(out.Tier), false))
	}
	fee, err := q.Quote(v.Policy.Gas.Precision, 0, new(big.Int))
	compactOK(c.t, err)
	return fee
}

func (c *compactLive) basketInputs(ids []envelope.OutPoint) (*btcwire.MsgTx, []xapsdk.BitcoinFeeInput, int64, []byte) {
	c.t.Helper()
	tx := btcwire.NewMsgTx(2)
	var funds []xapsdk.BitcoinFeeInput
	var value int64
	var script []byte
	for _, id := range ids {
		raw := c.etRawBitcoin(id.Hash.String())
		f := xapsdk.BitcoinFeeInput{PreviousTransaction: raw, OutputIndex: id.Index}
		_, prev, actual := c.etFundedBase(f)
		if actual != id || script != nil && !bytes.Equal(script, prev.TxOut[id.Index].PkScript) {
			c.t.Fatal("basket fixture lost its original physical lock")
		}
		script = prev.TxOut[id.Index].PkScript
		value += prev.TxOut[id.Index].Value
		tx.AddTxIn(btcwire.NewTxIn(&id, nil, nil))
		funds = append(funds, f)
	}
	return tx, funds, value - compactETFeeSat, script
}

func (c *compactLive) publishBasket(tx *btcwire.MsgTx, pin indexapi.View, fee *big.Int, tags int) (indexapi.CarrierResult, txcore.BTCBasket) {
	c.t.Helper()
	_, _, result := c.mineNativeM2Tx(tx, pin)
	a := result.Actions[0]
	e, err := envelope.Decode(a.Envelope, c.network.Budget.Bytes)
	compactOK(c.t, err)
	b, err := txcore.ParseBTCBasket(e, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(b.Tags) != tags*32 || b.Body.Fee.Cmp(fee) != 0 || len(b.Routes) != len(a.SUTXOIDs) {
		c.t.Fatal("accepted transfer changed the fee, tag vector or complete output set")
	}
	return a, b
}

func (c *compactLive) assertBasketSpent(ids []string, spent bool) {
	c.t.Helper()
	long := make([]envelope.OutPoint, len(ids))
	for i, id := range ids {
		p, err := indexapi.ParseOutPoint(id)
		compactOK(c.t, err)
		long[i] = p
	}
	c.assertSpent(c.chain(0), long, spent)
}

func (c *compactLive) runBTCBasket() {
	c.etBegin()
	mints, ref := c.fundETGas(3, false)
	public := c.issueBTCPaidT(mints[0], "walletbtct")
	mintM := c.issueETBTCMintBatches(mints[1], txcore.TierAssetHidden, false, []uint32{3}, false)[0]
	mintsF := c.issueETBTCMintBatches(mints[2], txcore.TierFullyHidden, false, []uint32{3, 4}, false)
	m := c.basketMintOpening(mintM)
	f0, f1 := c.basketMintOpening(mintsF[0]), c.basketMintOpening(mintsF[1])
	deploys := []txcore.BTCPublicMintDeployment{public.deploy, {Host: m.Deployment, Terms: m.Terms}, {Host: f0.Deployment, Terms: f0.Terms}}
	q, v := c.basketView(ref, deploys)
	gasPub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: public.ids[1].String()})
	compactOK(c.t, err)
	gasMint, err := xwire.ParseBase(gasPub.Base, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	gas := txcore.TransparentOutputDescriptor(gasMint, int(gasPub.Output))
	if len(gas.PublicAssets) != 1 || gas.PublicAssets[0].Ticker != "gas" {
		c.t.Fatal("missing the actual transparent GAS predecessor")
	}
	gasAmount := gas.PublicAssets[0].Amount
	layout := btcBasketLayouts()
	mergeFee := c.basketQuote(v, layout[0])
	keys := compactHDIn(c.t, 3, v.Context.Universe)
	fKey := compactHDIn(c.t, 4, v.Context.Universe)
	own, err := xapsdk.CompactRecipient(keys)
	compactOK(c.t, err)
	physical := []envelope.OutPoint{public.ids[0], public.ids[1], m.Output.ID}
	base, funds, value, script := c.basketInputs(physical)
	base.AddTxOut(btcwire.NewTxOut(value, script))
	payment, err := txcore.BTCSemiPayment(script)
	compactOK(c.t, err)
	entry := func(ticker string, qty *big.Int) txcore.SemiEntry {
		return txcore.SemiEntry{Name: common.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: ticker}, Amount: qty}
	}
	gasLeft := new(big.Int).Sub(gasAmount, mergeFee)
	fullAmount := new(big.Int).Add(f0.Full.Assets[0].Amount, f1.Full.Assets[0].Amount)
	all := []txcore.SemiEntry{entry("gas", gasLeft), entry(f0.Terms.Ticker, fullAmount),
		m.Semi.Assets[0], entry(public.deploy.Terms.Ticker, public.deploy.Terms.MintAmount)}
	merge := xapsdk.BitcoinBasketRequest{Transfer: txcore.TieredTransfer{Context: v.Context, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierAssetHidden, SpendChain: v.Context.Chain, PaymentCommitment: payment}}},
		Routes: []uint64{1}, Receipts: []*txcore.BasketReceipt{{Seed: etFullSeed(c.t), Recipient: own, Assets: all}},
		Openings: map[envelope.OutPoint]txcore.BasketSpend{
			m.Output.ID:  {Seed: m.Semi.Seed, Assets: m.Semi.Assets},
			f0.Output.ID: {Seed: f0.Full.Seed, Secret: keys.SpendSecret, Assets: []txcore.SemiEntry{entry(f0.Terms.Ticker, f0.Full.Assets[0].Amount)}},
			f1.Output.ID: {Seed: f1.Full.Seed, Secret: fKey.SpendSecret, Assets: []txcore.SemiEntry{entry(f1.Terms.Ticker, f1.Full.Assets[0].Amount)}},
		}, Sender: keys.SenderRecovery, FeeSat: compactETFeeSat}
	for _, id := range append(physical, f0.Output.ID, f1.Output.ID) {
		merge.Transfer.Inputs = append(merge.Transfer.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: btcwire.MaxTxInSequenceNum})
	}
	proof, err := config.LoadBasketProfile(filepath.Join(c.dir, "compact-params"), c.manifest.BasketProfiles[0], c.network.Budget)
	compactOK(c.t, err)
	tx, err := c.client.SignBitcoinBasket(c.ctx, q, c.network, c.signer, base, funds, v, proof, merge)
	compactOK(c.t, err)
	a, b := c.publishBasket(tx, *q.ExpectedView, mergeFee, 2)
	if len(a.SUTXOIDs) != 1 || len(a.Inputs) != len(merge.Transfer.Inputs) {
		c.t.Fatal("merge did not create one basket from the whole input vector")
	}
	merged, err := indexapi.ParseOutPoint(a.SUTXOIDs[0])
	compactOK(c.t, err)
	body, err := txcore.EncodeTieredTransfer(b.Body, c.network.Budget.Bytes)
	compactOK(c.t, err)
	rows, err := txcore.OpenSemiGroup(v, body, c.network.Budget.Bytes, 0, keys.ViewSecret)
	compactOK(c.t, err)
	if len(rows) != 1 || !equalBasket(rows[0].Assets, all) {
		c.t.Fatal("merged sUTXO did not recover all assets and GAS")
	}
	c.etBTCDepth()
	q, v = c.basketView(ref, deploys)
	c.assertBasketSpent(a.Inputs, true)
	c.assertBasketSpent([]string{merged.String()}, false)
	c.t.Logf("BTC_BASKET_MERGE_PASS basket=%s inputs=%d authorization_tags=2 fee=%s", merged, len(a.Inputs), mergeFee)
	splitFee := c.basketQuote(v, layout[1])
	base, funds, value, script = c.basketInputs([]envelope.OutPoint{merged})
	tLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(5))
	compactOK(c.t, err)
	mLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(4))
	compactOK(c.t, err)
	mPay, err := txcore.BTCSemiPayment(mLock)
	compactOK(c.t, err)
	recipient, err := xapsdk.CompactRecipient(fKey)
	compactOK(c.t, err)
	base.AddTxOut(btcwire.NewTxOut(100_000, tLock))
	base.AddTxOut(btcwire.NewTxOut(100_000, mLock))
	base.AddTxOut(btcwire.NewTxOut(value-200_000, script))
	gasFinal := new(big.Int).Sub(gasLeft, splitFee)
	transparent := func(a txcore.SemiEntry, lock []byte) txcore.TieredTransferOutput {
		return txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: lock,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: a.Name.Ticker, Amount: a.Amount, Precision: v.NativeAssets[a.Name.Ticker].Precision}}}
	}
	split := xapsdk.BitcoinBasketRequest{Transfer: txcore.TieredTransfer{Context: v.Context, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: merged, Sequence: btcwire.MaxTxInSequenceNum}},
		Outputs: []txcore.TieredTransferOutput{transparent(all[3], tLock),
			{Tier: txcore.TierAssetHidden, SpendChain: v.Context.Chain, PaymentCommitment: mPay},
			{Tier: txcore.TierFullyHidden, SpendChain: v.Context.Chain}, transparent(entry("gas", gasFinal), script)}},
		Routes: []uint64{1, 2, 0, 3},
		Receipts: []*txcore.BasketReceipt{nil, {Seed: etFullSeed(c.t), Recipient: recipient, Assets: []txcore.SemiEntry{all[2]}},
			{Seed: etFullSeed(c.t), Recipient: recipient, Assets: []txcore.SemiEntry{all[1]}}, nil},
		Openings: map[envelope.OutPoint]txcore.BasketSpend{merged: {Seed: rows[0].Seed, Assets: rows[0].Assets}},
		Sender:   keys.SenderRecovery, FeeSat: compactETFeeSat}
	proof, err = config.LoadBasketProfile(filepath.Join(c.dir, "compact-params"), c.manifest.BasketProfiles[1], c.network.Budget)
	compactOK(c.t, err)
	tx, err = c.client.SignBitcoinBasket(c.ctx, q, c.network, c.signer, base, funds, v, proof, split)
	compactOK(c.t, err)
	result, final := c.publishBasket(tx, *q.ExpectedView, splitFee, 0)
	if !slices.Equal(result.Inputs, []string{merged.String()}) || len(result.SUTXOIDs) != 4 {
		c.t.Fatal("split must consume the merged sUTXO and publish four separate successors")
	}
	body, err = txcore.EncodeTieredTransfer(final.Body, c.network.Budget.Bytes)
	compactOK(c.t, err)
	semi, err := txcore.OpenSemiGroup(v, body, c.network.Budget.Bytes, final.Body.Outputs[1].Group, fKey.ViewSecret)
	compactOK(c.t, err)
	full, err := final.OpenFull(v, 2, fKey.ViewSecret, recipient.OwnerRoot, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(semi) != 1 || !equalBasket(semi[0].Assets, []txcore.SemiEntry{all[2]}) || len(full.Assets) != 1 ||
		full.Assets[0].Name != all[1].Name || full.Assets[0].Amount.Cmp(all[1].Amount) != 0 {
		c.t.Fatal("private successors did not recover their separate, exact allocations")
	}
	for i, want := range map[int]txcore.SemiEntry{0: all[3], 3: entry("gas", gasFinal)} {
		got := final.Body.Outputs[i].PublicAssets
		if len(got) != 1 || got[0].Ticker != want.Name.Ticker || got[0].Amount.Cmp(want.Amount) != 0 {
			c.t.Fatal("transparent successor did not carry its exact allocation")
		}
	}
	c.etBTCDepth()
	c.assertBasketSpent([]string{merged.String()}, true)
	c.assertBasketSpent(result.SUTXOIDs, false)
	c.t.Logf("BTC_BASKET_SPLIT_PASS outputs=%v fee=%s", result.SUTXOIDs, splitFee)
	c.stop()
	c.startWith(boundaryService{data: "compact-btc-basket-cold", btcPublic: true})
	c.waitHeads()
	for _, accepted := range []indexapi.CarrierResult{a, result} {
		var id string
		if len(accepted.SUTXOIDs) == 1 {
			id = merged.Hash.String()
		} else {
			id = tx.TxHash().String()
		}
		replayed := c.etAccepted(c.chain(0), id).Actions[0]
		if replayed.TxID != accepted.TxID || !bytes.Equal(replayed.Base, accepted.Base) ||
			!slices.Equal(replayed.Inputs, accepted.Inputs) || !slices.Equal(replayed.SUTXOIDs, accepted.SUTXOIDs) {
			c.t.Fatal("rebuilding Bitcoin baskets from the chain changed an accepted action")
		}
	}
	c.assertBasketSpent([]string{merged.String()}, true)
	c.assertBasketSpent(result.SUTXOIDs, false)
	c.t.Logf("BTC_BASKET_MERGE_SPLIT_PASS merged=%s successors=%v fees=%s,%s", merged, result.SUTXOIDs, mergeFee, splitFee)
}

func equalBasket(a, b []txcore.SemiEntry) bool {
	return slices.EqualFunc(a, b, func(x, y txcore.SemiEntry) bool {
		return x.Name == y.Name && x.Amount.Cmp(y.Amount) == 0
	})
}
