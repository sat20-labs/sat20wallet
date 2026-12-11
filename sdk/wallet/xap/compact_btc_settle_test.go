//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"flag"
	"math/big"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var btcTSettle = flag.Bool("xap.btc-t-settle", false, "Run the real BTC transparent per-asset settlement case")

func TestCompactBTCSettleRegtest(t *testing.T) {
	if !*btcTSettle {
		t.Skip("requires --btc-t-settle")
	}
	runNativeTFixture(t, true)
}

type btcTOriginal struct {
	signed *btcwire.MsgTx
	base   []byte
	p      envelope.TxID
	inputs []string
	ids    []string
	fee    *big.Int
	block  indexapi.TransactionBlock
}

func (c *compactLive) signSettleT(v txcore.View, ids []envelope.OutPoint, outputs [][]txcore.TieredPublicAsset, fee *big.Int) btcTOriginal {
	c.t.Helper()
	base, parents, sats, lock := c.basketInputs(ids)
	if !txscript.IsPayToTaproot(lock) {
		c.t.Fatal("BTC settlement requires a physical P2TR input")
	}
	body := txcore.TieredTransfer{Context: v.Context, Fee: fee, ExtraFee: new(big.Int)}
	routes := make([]uint32, len(outputs))
	result := btcTOriginal{fee: fee}
	for _, in := range base.TxIn {
		body.Inputs = append(body.Inputs, envelope.TxIn{PreviousOutPoint: in.PreviousOutPoint, Sequence: in.Sequence})
		result.inputs = append(result.inputs, in.PreviousOutPoint.String())
	}
	for i, assets := range outputs {
		body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent,
			SpendChain: v.Context.Chain, PublicCondition: lock, PublicAssets: assets})
		value := sats
		if i+1 < len(outputs) {
			value = 100_000
		}
		if value <= 0 {
			c.t.Fatal("insufficient native sats for settlement fixture")
		}
		sats -= value
		routes[i] = uint32(i)
		base.AddTxOut(btcwire.NewTxOut(value, lock))
	}
	payload, err := txcore.EncodeTieredTransfer(body, c.network.Budget.Bytes)
	compactOK(c.t, err)
	tx, err := xapsdk.BuildRegtestBitcoinTransfer(base, v.Context, payload, routes, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	packet, err := psbt.NewFromUnsignedTx(tx)
	compactOK(c.t, err)
	for i, parent := range parents {
		var msg btcwire.MsgTx
		compactOK(c.t, msg.Deserialize(bytes.NewReader(parent.PreviousTransaction)))
		packet.Inputs[i].NonWitnessUtxo = &msg
		packet.Inputs[i].WitnessUtxo = msg.TxOut[parent.OutputIndex]
	}
	packet, err = c.signer.SignBitcoinPSBT(packet)
	compactOK(c.t, err)
	compactOK(c.t, psbt.MaybeFinalizeAll(packet))
	tx, err = psbt.Extract(packet)
	compactOK(c.t, err)
	// DEFAULT and ALL on single-key P2TR commit every output, including the
	// carrier. Bitcoin Core validates these exact witnesses during mining.
	for _, in := range tx.TxIn {
		w := in.Witness
		if len(w) != 1 ||
			!(len(w[0]) == 64 || len(w[0]) == 65 && w[0][64] == byte(txscript.SigHashAll)) {
			c.t.Fatal("BTC settlement requires a real key-path signature covering the carrier")
		}
	}
	precision := make(map[string]uint8, len(v.NativeAssets))
	for ticker, def := range v.NativeAssets {
		precision[ticker] = def.Precision
	}
	msg, err := txcore.ReconstructBTCTransparentTransaction(tx, uint32(len(outputs)), v.Context, precision, c.network.Budget.Bytes)
	compactOK(c.t, err)
	frame, err := msg.BuildFrame(nil, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	result.signed, result.base = tx, bytes.Clone(frame.BaseBytes())
	result.p, err = msg.HostedTxHash(v.Context, v.Context.Chain, tx.TxHash().String(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	for _, vout := range routes {
		result.ids = append(result.ids, (envelope.OutPoint{Hash: tx.TxHash(), Index: vout}).String())
	}
	return result
}

func (c *compactLive) mineSettleT(x *btcTOriginal, replacement bool) {
	c.t.Helper()
	var raw bytes.Buffer
	compactOK(c.t, x.signed.Serialize(&raw))
	host := x.signed.TxHash().String()
	selector := host
	if replacement {
		// The orphan X may be back in Core's mempool. Explicit raw Y selects
		// the signed double spend for the competing block without mining X.
		selector = hex.EncodeToString(raw.Bytes())
	} else {
		c.etBroadcast(c.chain(0), raw.Bytes(), host)
	}
	hash := c.mineBTC(selector)
	c.etBTCDepth()
	x.block = indexapi.TransactionBlock{Height: c.tip(0) - compactETBTCDepth, Hash: hash}
	if !bytes.Equal(c.etRawBitcoin(host), raw.Bytes()) {
		c.t.Fatal("BTC did not mine the signed original with its exact witness")
	}
}

func (c *compactLive) settleFeeRange(from, to uint64, want *big.Int) {
	c.t.Helper()
	r, err := c.client.FeeRange(c.ctx, indexapi.FeeRangeRequest{Query: c.etQuery(), Chain: c.chain(0), From: from, To: to})
	compactOK(c.t, err)
	if r.Total != want.String() || r.Mature != want.String() {
		c.t.Fatalf("BTC block fees %d..%d got total=%s mature=%s, want %s", from, to, r.Total, r.Mature, want)
	}
}

func (c *compactLive) checkSettleT(x btcTOriginal, want *indexapi.BTCSettlement, spent bool) {
	c.t.Helper()
	c.waitHeads()
	q := c.etQuery()
	host := x.signed.TxHash().String()
	s := c.etAccepted(c.chain(0), host)
	if s.Block == nil || *s.Block != x.block || len(s.Actions) != 1 {
		c.t.Fatalf("wrong canonical position for BTC settlement %s", host)
	}
	a := s.Actions[0]
	if a.TxID != x.p.String() || !bytes.Equal(a.Base, x.base) || !a.BTCSettlement.Equal(want) ||
		!slices.Equal(a.Inputs, x.inputs) || !slices.Equal(a.SUTXOIDs, x.ids) {
		c.t.Fatalf("BTC settlement changed the signed identity, outputs or burns for %s: %+v", host, a.BTCSettlement)
	}
	scan, err := c.client.ScanPage(c.ctx, indexapi.ScanRequest{Query: q, Chain: c.chain(0), Height: x.block.Height, BlockHash: x.block.Hash, Limit: indexapi.MaxItems})
	compactOK(c.t, err)
	if !scan.Done || len(scan.Actions) != 1 || scan.Actions[0].TxID != x.p.String() ||
		!bytes.Equal(scan.Actions[0].Base, x.base) || !scan.Actions[0].BTCSettlement.Equal(want) {
		c.t.Fatal("wallet action scan differs from the settled original")
	}
	for i, id := range x.ids {
		pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id})
		compactOK(c.t, err)
		if !pub.Current || pub.HostTxID != host || pub.TxID != x.p.String() || pub.Output != uint32(i) ||
			pub.Block != x.block || !bytes.Equal(pub.Base, x.base) || !pub.BTCSettlement.Equal(want) {
			c.t.Fatalf("publication %s disagrees with the accepted original", id)
		}
	}
	c.assertBasketSpent(x.inputs, true)
	c.assertBasketSpent(x.ids, spent)
	c.settleFeeRange(x.block.Height, x.block.Height, x.fee)
}

func (c *compactLive) checkDetachedT(x btcTOriginal) {
	c.t.Helper()
	q := c.etQuery()
	for _, id := range x.ids {
		pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id})
		if errors.Is(err, indexapi.ErrNotFound) {
			continue
		}
		compactOK(c.t, err)
		if pub.Current || pub.BTCSettlement != nil || pub.TxID != x.p.String() || !bytes.Equal(pub.Base, x.base) {
			c.t.Fatalf("detached BTC publication %s must retain only the immutable original", id)
		}
	}
	_, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: x.p.String()})
	if !errors.Is(err, indexapi.ErrNotFound) {
		c.t.Fatalf("detached BTC settlement still has a canonical action: %v", err)
	}
}

// Read the actual SDK's effective UTXO balances from its persisted scan.
// Reusing the same manager also checks cache invalidation when X is detached.
func (c *compactLive) settleWallet(m *xapsdk.AssetManager, keys *xapsdk.PersonalKeys, id string) []xapsdk.AssetAmount {
	c.t.Helper()
	c.boundaryWait(func() bool {
		progress, err := m.Sync(c.ctx, keys, 256)
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		return progress.Complete
	})
	snapshot, err := m.Balances(c.ctx, keys)
	compactOK(c.t, err)
	return c.restoredBasket(snapshot, id, txcore.TierTransparent).Assets
}

func (c *compactLive) runBTCSettle(peer *compactLive, cold func(string) *compactLive) map[string]any {
	c.t.Helper()
	c.waitHeads()
	mints, refText := nativeMFixedGasBatches(c, 2)
	ref, err := indexapi.DecimalUint(refText)
	compactOK(c.t, err)
	a := c.issueBTCPaidBatch(mints[0], "settlea", 10, 0)
	b := c.issueBTCPaidBatch(mints[1], "settleb", 5, 0)
	q, v := c.basketView(asset.Ref(ref), []txcore.BTCPublicMintDeployment{a.deploy, b.deploy})
	facts, err := c.client.ReadRegtestBitcoinPaidMintTransferInputs(c.ctx, q, c.network, a.ids[0], a.ids[1], a.mintRaw, a.deployRaw)
	compactOK(c.t, err)
	gas := facts.Previous[1].Record.Output.PublicAssets[0]
	mintA := facts.Previous[0].Record.Output.PublicAssets[0]
	bFacts, err := c.client.ReadRegtestBitcoinPaidMintTransferInputs(c.ctx, q, c.network, b.ids[0], b.ids[1], b.mintRaw, b.deployRaw)
	compactOK(c.t, err)
	mintB := bFacts.Previous[0].Record.Output.PublicAssets[0]
	if mintA.Ticker != a.deploy.Terms.Ticker || mintA.Amount.Cmp(big.NewInt(10)) != 0 ||
		mintB.Ticker != b.deploy.Terms.Ticker || mintB.Amount.Cmp(big.NewInt(5)) != 0 || gas.Ticker != "gas" {
		c.t.Fatal("the two real MINTs must supply A10, B5 and GAS")
	}
	// All amounts below are integer coefficients at the authenticated precision.
	mergeFee := d3GasUnits(35, gas.Precision) // three inputs, one output
	gas.Amount = new(big.Int).Sub(gas.Amount, mergeFee)
	u := c.signSettleT(v, []envelope.OutPoint{a.ids[0], b.ids[0], a.ids[1]},
		[][]txcore.TieredPublicAsset{{gas, mintA, mintB}}, mergeFee)
	c.mineSettleT(&u, false)
	c.checkSettleT(u, nil, false)
	id, err := indexapi.ParseOutPoint(u.ids[0])
	compactOK(c.t, err)
	fee := d3GasUnits(20, gas.Precision) // one real input, two outputs
	gas.Amount = new(big.Int).Sub(gas.Amount, fee)
	over := mintB
	over.Amount = big.NewInt(6)
	x := c.signSettleT(v, []envelope.OutPoint{id}, [][]txcore.TieredPublicAsset{{mintA, over}, {gas}}, fee)
	y := c.signSettleT(v, []envelope.OutPoint{id}, [][]txcore.TieredPublicAsset{{mintA, mintB}, {gas}}, fee)
	if x.signed.TxHash() == y.signed.TxHash() || x.p == y.p ||
		bytes.Equal(x.signed.TxIn[0].Witness[0], y.signed.TxIn[0].Witness[0]) {
		c.t.Fatal("X and Y must separately authorize B6 and B5 on the same native input")
	}
	burn := &indexapi.BTCSettlement{Excluded: []string{mintB.Ticker}, Burned: []indexapi.BTCAssetBurn{{
		Input: id.String(), DeployChain: b.deploy.Host.HostChain, DeployTxID: b.deploy.Host.HostTxID,
		Ticker: mintB.Ticker, Precision: mintB.Precision, Amount: "5",
	}}}
	c.mineSettleT(&x, false)
	c.checkSettleT(x, burn, false)
	var mined btcwire.MsgTx
	compactOK(c.t, mined.Deserialize(bytes.NewReader(c.etRawBitcoin(x.signed.TxHash().String()))))
	original, err := txcore.ReadBTCTransfer(&mined, 2, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	output := original.Body.Outputs[0].PublicAssets
	if len(mined.TxIn) != 1 || mined.TxIn[0].PreviousOutPoint != id ||
		len(output) != 2 || output[0].Ticker != mintA.Ticker || output[0].Amount.Cmp(mintA.Amount) != 0 ||
		output[1].Ticker != mintB.Ticker || output[1].Amount.Cmp(over.Amount) != 0 {
		c.t.Fatal("canonical signed Bitcoin transaction does not declare A10/B6 at the same physical output")
	}
	store := openCompactXAPStore(c.t, filepath.Join(c.dir, "settlement-wallet"), "")
	c.t.Cleanup(func() { compactOK(c.t, store.db.Close()) })
	scope := c.compactLockerScope(3)
	scope.Universe = indexapi.Hex(v.Context.Universe)
	locker, err := xapsdk.NewSUTXOLocker(store, scope)
	compactOK(c.t, err)
	manager, err := xapsdk.NewAssetManager(c.client, locker, c.network)
	compactOK(c.t, err)
	keys := compactHDIn(c.t, 3, v.Context.Universe)
	compactOK(c.t, keys.BindBitcoinAccount(c.root.GetPubKeyByIndex(3)))
	actual := c.settleWallet(manager, keys, x.ids[0])
	if len(actual) != 1 || actual[0].Deployment == nil || *actual[0].Deployment != a.deploy.Host || actual[0].Amount != "10" {
		c.t.Fatalf("wallet must recover only effective A10 from the signed A10/B6 output: %+v", actual)
	}
	feeCoin := c.settleWallet(manager, keys, x.ids[1])
	if len(feeCoin) != 1 || feeCoin[0].AssetKey != indexapi.Hex(c.network.Policy.AssetKey()) || feeCoin[0].Amount != gas.Amount.String() {
		c.t.Fatal("wallet did not recover the protocol GAS change")
	}
	childIDs := make([]envelope.OutPoint, len(x.ids))
	for i, s := range x.ids {
		childIDs[i], err = indexapi.ParseOutPoint(s)
		compactOK(c.t, err)
	}
	childFee := d3GasUnits(30, gas.Precision) // two inputs, two outputs
	validA := txcore.TieredPublicAsset{Ticker: mintA.Ticker, Precision: actual[0].Precision}
	var ok bool
	validA.Amount, ok = new(big.Int).SetString(actual[0].Amount, 10)
	if !ok {
		c.t.Fatal("SDK returned a nonnumeric A balance")
	}
	nextGas := gas
	nextGas.Amount, ok = new(big.Int).SetString(feeCoin[0].Amount, 10)
	if !ok {
		c.t.Fatal("SDK returned a nonnumeric GAS balance")
	}
	nextGas.Amount.Sub(nextGas.Amount, childFee)
	child := c.signSettleT(v, childIDs, [][]txcore.TieredPublicAsset{{validA}, {nextGas}}, childFee)
	c.mineSettleT(&child, false)
	replay := cold("original")
	for _, side := range []*compactLive{c, peer, replay} {
		side.checkSettleT(x, burn, true)
		side.checkSettleT(child, nil, false)
	}
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{x.block.Hash}, false, &ignored)
	c.reorgEmptyBTC(child.block.Height + compactETBTCDepth)
	// Move Y past the original fee interval so both old occurrences must be
	// zero on the winning branch, separately from Y's single valid fee.
	c.mineSettleT(&y, true)
	fork := cold("replacement")
	for _, side := range []*compactLive{c, peer, replay, fork} {
		side.checkSettleT(y, nil, false)
		side.checkDetachedT(x)
		side.checkDetachedT(child)
		side.settleFeeRange(x.block.Height, child.block.Height, new(big.Int))
	}
	kept := c.settleWallet(manager, keys, y.ids[0])
	if len(kept) != 2 || !slices.ContainsFunc(kept, func(item xapsdk.AssetAmount) bool {
		return item.Deployment != nil && *item.Deployment == a.deploy.Host && item.Amount == "10"
	}) || !slices.ContainsFunc(kept, func(item xapsdk.AssetAmount) bool {
		return item.Deployment != nil && *item.Deployment == b.deploy.Host && item.Amount == "5"
	}) {
		c.t.Fatalf("wallet must recover A10 and B5 on the replacement branch: %+v", kept)
	}
	c.t.Logf("BTC_T_SETTLE_PASS input=%s X=%s child=%s Y=%s excluded=%s burned=5 fee=%s", id, x.signed.TxHash(), child.p, y.signed.TxHash(), mintB.Ticker, fee)
	return map[string]any{"input": id.String(), "x": x.signed.TxHash().String(), "x_p": x.p.String(), "x_block": x.block,
		"respend": child.signed.TxHash().String(), "y": y.signed.TxHash().String(), "y_p": y.p.String(), "y_block": y.block,
		"original_burn": burn, "fee": fee.String()}
}
