package xap_test

import (
	"bytes"
	"errors"
	"flag"
	"math/big"
	"path/filepath"
	"reflect"
	"testing"

	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var btcWalletRestore = flag.Bool("xap.btc-wallet-restore", false, "Restore and spend native Bitcoin XAP assets with an empty wallet cache")

func TestCompactBTCWalletRestoreRegtest(t *testing.T) {
	if !*btcWalletRestore || !*btcBasketCase || !compactETPrivateBTCMints() {
		t.Skip("requires the owned Bitcoin wallet restore runner")
	}
	testCompactThreeChain(t, nil)
}

func (c *compactLive) fundDefaultBTCAccount() {
	c.t.Helper()
	w, err := xapsdk.NewHostWallet(c.root, 0)
	compactOK(c.t, err)
	c.signer = w
	script, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(0))
	compactOK(c.t, err)
	var h string
	regtestRPC(c.t, c.btc, "sendtoaddress", []any{w.Address(), 0.02}, true, &h)
	c.mineBTC(h)
	c.waitHeads()
	raw := c.etRawBitcoin(h)
	tx := btcwire.NewMsgTx(2)
	compactOK(c.t, tx.Deserialize(bytes.NewReader(raw)))
	for i, out := range tx.TxOut {
		if out.Value == 2_000_000 && bytes.Equal(out.PkScript, script) {
			c.funding[0], c.fundIndex[0] = raw, uint32(i)
			return
		}
	}
	c.t.Fatal("the confirmed funding has no output for account zero")
}

func (c *compactLive) restoreBitcoinWallet(label string) xapsdk.AssetSnapshot {
	c.t.Helper()
	if c.appManager != nil {
		c.appManager.Close()
		c.appManager = nil
		compactOK(c.t, c.appDB.Close())
		c.appDB = nil
		c.appDBPath = filepath.Join(c.dir, "btc-restored-"+label)
		c.appWalletConfig = c.appManagerConfig(c.appDBPath)
	}
	c.openAppManager(true)
	if c.appManager.GetCurrentAccountId() != 0 {
		c.t.Fatal("restore did not use the ordinary default account")
	}
	if _, err := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig); !errors.Is(err, indexapi.ErrChanged) {
		c.t.Fatalf("wallet cache must start empty: %v", err)
	}
	progress, err := c.syncManagerXAPComplete()
	compactOK(c.t, err)
	snapshot, err := c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(c.t, err)
	if !progress.Complete || !snapshot.View.Equal(progress.View) {
		c.t.Fatal("wallet must use the same complete Indexer view after import")
	}
	c.assertXAPJSONHasNoSecrets(snapshot)
	return snapshot
}

func (c *compactLive) restoredBasket(snapshot xapsdk.AssetSnapshot, id string, tier txcore.DisclosureTier) xapsdk.AssetBasket {
	c.t.Helper()
	for _, basket := range snapshot.Baskets {
		if basket.ID == id {
			if basket.Tier == nil || *basket.Tier != tier || !basket.Spendable || basket.Reserved {
				c.t.Fatalf("wallet recovered the wrong state for %s", id)
			}
			return basket
		}
	}
	c.t.Fatalf("wallet did not recover %s", id)
	return xapsdk.AssetBasket{}
}

func (c *compactLive) checkRestoredAssets(basket xapsdk.AssetBasket, expected []xapsdk.AssetAmount) {
	c.t.Helper()
	amounts := func(items []xapsdk.AssetAmount) map[[2]string]xapsdk.AssetAmount {
		result := make(map[[2]string]xapsdk.AssetAmount, len(items))
		for _, item := range items {
			key := [2]string{item.Name, item.AssetKey}
			if _, exists := result[key]; exists {
				c.t.Fatal("wallet recovered a duplicate asset")
			}
			result[key] = item
		}
		return result
	}
	if !reflect.DeepEqual(amounts(basket.Assets), amounts(expected)) {
		c.t.Fatalf("wallet restored the wrong assets or amounts at %s", basket.ID)
	}
}

func (c *compactLive) runBTCWalletRestore() {
	c.etBegin()
	c.fundDefaultBTCAccount()
	funds, gasRef := c.fundETGas(3, false)
	public := c.issueBTCPaidT(funds[0], "walletbtct")
	hidden := c.issueETBTCMintBatches(funds[1], txcore.TierAssetHidden, false, []uint32{0}, false)[0]
	full := c.issueETBTCMintBatches(funds[2], txcore.TierFullyHidden, false, []uint32{0, 0, 4}, false)
	c.etBTCDepth()
	snapshot := c.restoreBitcoinWallet("mints")

	mID, err := indexapi.ParseOutPoint(hidden.Outputs[0])
	compactOK(c.t, err)
	f0ID, err := indexapi.ParseOutPoint(full[0].Outputs[0])
	compactOK(c.t, err)
	f1ID, err := indexapi.ParseOutPoint(full[1].Outputs[0])
	compactOK(c.t, err)
	for _, b := range snapshot.Baskets {
		if b.ID == full[2].Outputs[0] {
			c.t.Fatal("wallet recovered the other account's F mint")
		}
	}
	baskets := []xapsdk.AssetBasket{
		c.restoredBasket(snapshot, public.ids[0].String(), txcore.TierTransparent),
		c.restoredBasket(snapshot, public.ids[1].String(), txcore.TierTransparent),
		c.restoredBasket(snapshot, mID.String(), txcore.TierAssetHidden),
		c.restoredBasket(snapshot, f0ID.String(), txcore.TierFullyHidden),
		c.restoredBasket(snapshot, f1ID.String(), txcore.TierFullyHidden),
	}
	want := []string{public.deploy.Terms.Ticker, "gas", hidden.Ticker, full[0].Ticker, full[1].Ticker}
	hosts := []string{public.deploy.Host.HostTxID, "", hidden.DeployHost, full[0].DeployHost, full[1].DeployHost}
	amounts := make([]*big.Int, len(baskets))
	for i, basket := range baskets {
		if len(basket.Assets) != 1 {
			c.t.Fatalf("expected one published asset at mint output %d", i)
		}
		a := basket.Assets[0]
		n, ok := new(big.Int).SetString(a.Amount, 10)
		if !ok || n.Sign() <= 0 {
			c.t.Fatal("invalid restored mint amount")
		}
		amounts[i] = n
		if i == 1 {
			if a.AssetKey != indexapi.Hex(c.network.Policy.AssetKey()) {
				c.t.Fatal("wallet restored the wrong GAS deployment")
			}
			continue
		}
		expected := big.NewInt(125)
		if i == 0 {
			expected = public.deploy.Terms.MintAmount
		}
		name := common.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: want[i]}
		if a.Name != name.String() || a.Deployment == nil || a.Deployment.HostTxID != hosts[i] ||
			a.Deployment.HostChain != c.chain(0) || a.AssetKey != "" || a.Ref != "" || n.Cmp(expected) != 0 {
			c.t.Fatalf("wallet restored the wrong native asset at mint output %d", i)
		}
	}

	r, err := c.appManager.XAPRecipient(c.appXAPConfig.Universe)
	compactOK(c.t, err)
	root, err := indexapi.ParseID(r.OwnerRoot)
	compactOK(c.t, err)
	viewKey, err := indexapi.ParseID(r.ViewPublicKey)
	compactOK(c.t, err)
	owner := txcore.Recipient{OwnerRoot: root, View: viewKey}
	entry := func(ticker string, amount *big.Int) txcore.SemiEntry {
		return txcore.SemiEntry{Name: common.AssetName{Protocol: "xap", Type: common.ASSET_TYPE_FT, Ticker: ticker}, Amount: amount}
	}
	q, view := c.basketView(gasRef, nil)
	layout := btcBasketLayouts()
	mergeFee := c.basketQuote(view, layout[0])
	gasLeft := new(big.Int).Sub(amounts[1], mergeFee)
	fullAmount := new(big.Int).Add(amounts[3], amounts[4])
	entries := []txcore.SemiEntry{entry("gas", gasLeft), entry(full[0].Ticker, fullAmount),
		entry(hidden.Ticker, amounts[2]), entry(want[0], amounts[0])}
	expected := []xapsdk.AssetAmount{baskets[0].Assets[0], baskets[2].Assets[0], baskets[3].Assets[0], baskets[1].Assets[0]}
	expected[2].Amount, expected[3].Amount = fullAmount.String(), gasLeft.String()
	physical := []envelope.OutPoint{public.ids[0], public.ids[1], mID}
	base, prev, value, script := c.basketInputs(physical)
	base.AddTxOut(btcwire.NewTxOut(value, script))
	payment, err := txcore.BTCSemiPayment(script)
	compactOK(c.t, err)
	merge := xapsdk.BitcoinBasketRequest{Transfer: txcore.TieredTransfer{Context: view.Context, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierAssetHidden, SpendChain: c.chain(0), PaymentCommitment: payment}}},
		Routes: []uint64{1}, Receipts: []*txcore.BasketReceipt{{Seed: etFullSeed(c.t), Recipient: owner, Assets: entries}}, FeeSat: compactETFeeSat}
	for _, id := range append(physical, f0ID, f1ID) {
		merge.Transfer.Inputs = append(merge.Transfer.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: btcwire.MaxTxInSequenceNum})
	}
	profile := func(i int) *txcore.BasketProof {
		proof, err := config.LoadBasketProfile(filepath.Join(c.dir, "compact-params"), c.manifest.BasketProfiles[i], c.network.Budget)
		compactOK(c.t, err)
		return proof
	}
	signed, err := c.appManager.XAPSignBitcoinBasket(c.ctx, c.appXAPConfig, base, prev, profile(0), merge)
	compactOK(c.t, err)
	first, _ := c.publishBasket(signed, *q.ExpectedView, mergeFee, 1)
	if len(first.SUTXOIDs) != 1 || len(first.Inputs) != len(merge.Transfer.Inputs) {
		c.t.Fatal("the restored mint outputs did not merge into one real basket")
	}
	c.etBTCDepth()
	c.assertBasketSpent(first.Inputs, true)

	snapshot = c.restoreBitcoinWallet("merge")
	basket := c.restoredBasket(snapshot, first.SUTXOIDs[0], txcore.TierAssetHidden)
	c.checkRestoredAssets(basket, expected)
	for _, b := range snapshot.Baskets {
		for _, id := range first.Inputs {
			if b.ID == id {
				c.t.Fatal("wallet restored a spent mint output as available")
			}
		}
	}
	merged, err := indexapi.ParseOutPoint(basket.ID)
	compactOK(c.t, err)
	q, view = c.basketView(gasRef, nil)
	base, prev, value, script = c.basketInputs([]envelope.OutPoint{merged})
	base.AddTxOut(btcwire.NewTxOut(100_000, script))
	base.AddTxOut(btcwire.NewTxOut(100_000, script))
	base.AddTxOut(btcwire.NewTxOut(value-200_000, script))
	splitFee := c.basketQuote(view, layout[1])
	publicAsset := func(ticker string, value *big.Int, precision uint8) txcore.TieredTransferOutput {
		return txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: c.chain(0), PublicCondition: script,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: ticker, Amount: value, Precision: precision}}}
	}
	split := xapsdk.BitcoinBasketRequest{Transfer: txcore.TieredTransfer{Context: view.Context, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: merged, Sequence: btcwire.MaxTxInSequenceNum}},
		Outputs: []txcore.TieredTransferOutput{publicAsset(want[0], amounts[0], public.deploy.Terms.Precision),
			{Tier: txcore.TierAssetHidden, SpendChain: c.chain(0), PaymentCommitment: payment},
			{Tier: txcore.TierFullyHidden, SpendChain: c.chain(0)},
			publicAsset("gas", new(big.Int).Sub(gasLeft, splitFee), c.network.Policy.Precision())}},
		Routes: []uint64{1, 2, 0, 3}, Receipts: []*txcore.BasketReceipt{nil,
			{Seed: etFullSeed(c.t), Recipient: owner, Assets: []txcore.SemiEntry{entries[2]}},
			{Seed: etFullSeed(c.t), Recipient: owner, Assets: []txcore.SemiEntry{entries[1]}}, nil}, FeeSat: compactETFeeSat}
	signed, err = c.appManager.XAPSignBitcoinBasket(c.ctx, c.appXAPConfig, base, prev, profile(1), split)
	compactOK(c.t, err)
	last, _ := c.publishBasket(signed, *q.ExpectedView, splitFee, 0)
	if len(last.SUTXOIDs) != 4 {
		c.t.Fatal("restored basket did not split into four accepted outputs")
	}
	c.etBTCDepth()
	c.assertBasketSpent([]string{basket.ID}, true)
	c.assertBasketSpent(last.SUTXOIDs, false)
	progress, err := c.syncManagerXAPComplete()
	compactOK(c.t, err)
	snapshot, err = c.appManager.XAPAssetBalances(c.ctx, c.appXAPConfig)
	compactOK(c.t, err)
	if !progress.View.Equal(snapshot.View) {
		c.t.Fatal("wallet did not advance to the exact view of its split")
	}
	for i, tier := range []txcore.DisclosureTier{txcore.TierTransparent, txcore.TierAssetHidden, txcore.TierFullyHidden, txcore.TierTransparent} {
		basket := c.restoredBasket(snapshot, last.SUTXOIDs[i], tier)
		if i == 3 {
			expected[i].Amount = new(big.Int).Sub(gasLeft, splitFee).String()
		}
		c.checkRestoredAssets(basket, expected[i:i+1])
	}
	c.t.Logf("BTC_WALLET_RESTORE_PASS restored_mint_inputs=%d basket=%s successors=%v", len(first.Inputs), basket.ID, last.SUTXOIDs)
}
