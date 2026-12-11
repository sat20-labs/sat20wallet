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
	"strings"
	"testing"

	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

var btcSharedCase = flag.Bool("xap.btc-shared-carrier", false, "Spend multiple independent arrivals at one BTC outpoint")
var btcReplayCase = flag.Bool("xap.btc-shared-replay", false, "Rebuild a Bitcoin spend of two cross-chain carriers from empty indexer storage")

func btcSharedLayouts() []txcore.BasketLayout {
	t := txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}
	m := txcore.BasketRow{Tier: txcore.TierAssetHidden, Entries: 1}
	// The canonical order depends on the transaction IDs. M can occupy any row.
	layouts := make([]txcore.BasketLayout, 3)
	for i := range layouts {
		layouts[i] = txcore.BasketLayout{Inputs: []txcore.BasketRow{t, t, t}, Outputs: []txcore.BasketRow{t, t, t}}
		layouts[i].Inputs[i] = m
	}
	return layouts
}

func TestCompactBTCSharedCarrierRegtest(t *testing.T) {
	if !*btcSharedCase || *btcReplayCase {
		t.Skip("requires the owned shared carrier runner")
	}
	runSharedCarrier(t, "compact-btc-shared-carrier-report.json", false)
}

func TestCompactBTCSharedReplayRegtest(t *testing.T) {
	if !*btcReplayCase || *btcSharedCase {
		t.Skip("requires the owned shared carrier replay runner")
	}
	runSharedCarrier(t, "compact-btc-shared-replay-report.json", true)
}

func runSharedCarrier(t *testing.T, report string, replay bool) {
	t.Helper()
	runETHSNFixture(t, report,
		func(x *ethSNStock, parent ethSNBlock, seed ethSNSeed, proofs etSemiProofs, conversion *txcore.SemiVerifier) map[string]any {
			if replay {
				return x.replayBTCCarriers(parent, seed, proofs, conversion)
			}
			return x.spendSharedBTCCarrier(parent, seed, proofs, conversion)
		})
}

func (x *ethSNStock) spendSharedBTCCarrier(parent ethSNBlock, start ethSNSeed, proofs etSemiProofs, conversion *txcore.SemiVerifier) map[string]any {
	c := x.owner
	seed := x.seed(parent, start.btc.Genesis, start.src)
	_, prev, id := c.etFundedBase(seed.direct)
	q := c.etQuery()
	pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id.String()})
	compactOK(c.t, err)
	if pub.Chain != c.chain(0) || pub.HostTxID != id.Hash.String() {
		c.t.Fatal("common target must resolve to its original Bitcoin block")
	}
	target := nativeTD3Coin{id: id, tx: prev, birth: indexapi.Frontier{Height: int64(pub.Block.Height), Hash: pub.Block.Hash}}
	local, err := xwire.ParseBase(pub.Base, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	gas := txcore.TransparentOutputDescriptor(local, int(pub.Output)).PublicAssets
	if len(gas) != 1 || gas[0].Ticker != "gas" {
		c.t.Fatal("common target must already hold a local GAS sUTXO")
	}
	actor := etD3Actor(c, 3)
	ethDeployment := ethSNDeploy(c, seed, q)
	ethView := etD3GasView(c, q, c.chain(2), seed.gas, 2)
	_, _, ethInputs := ethSNMint(c, seed, q, actor.addr, ethDeployment, ethView)

	in := x.fundNativeTToM(seed)
	m := x.createNativeM(in, seed.gas, conversion, routeTReceiver, false)
	defer clear(m.opening.Seed[:])
	other := nativeTD3Fund(c, seed.btc.Genesis, false)[0]
	departure, received := x.exitRouteMBTCTo(proofs, ethSNMExitInput{
		receipt: ethSNMReceipt{tx: m.tx, block: m.block, view: m.view, keys: m.owner, opening: m.opening},
		parent:  m.child, owner: routeTReceiver,
		gas: snwire.OutPoint{Hash: m.block.txid, Index: 1}, gasOut: m.tx.TxOut[1],
	}, []nativeTD3Coin{target, other}, 3, nil)
	defer clear(received.opening.Seed[:])
	x.checkSharedD3Refs(seed.btc.Genesis, departure, []nativeTD3Coin{target, other})
	mSource := envelope.OutPoint{Hash: envelope.TxID(departure.txid)}
	child := x.plain(int(departure.height+1), departure.hash)
	etD3Wait(c, etD3Head(c, 0), etD3Head(c, 2), child.height, child.hash, func(q indexapi.Query) bool {
		if !mNativeActionAccepted(c, q, departure) {
			return false
		}
		s := c.sharedCarrier(q, id)
		return !s.RegistrationPending && len(s.BTCD3) == 2
	})

	ethSource, reg, ethBlock := x.ethTToSharedCarrier(seed, id, ethInputs, nil)
	deploys := []txcore.BTCPublicMintDeployment{in.deploy, {Host: ethDeployment.Host, Terms: ethDeployment.Terms}}
	q, view := c.basketView(seed.gas, deploys)
	base, funds, value, script := c.basketInputs([]envelope.OutPoint{id})
	base.AddTxOut(btcwire.NewTxOut(100_000, script))
	base.AddTxOut(btcwire.NewTxOut(100_000, script))
	base.AddTxOut(btcwire.NewTxOut(value-200_000, script))
	fee := c.basketQuote(view, btcSharedLayouts()[0])
	assets := []txcore.TieredPublicAsset{
		{Ticker: in.deploy.Terms.Ticker, Amount: in.deploy.Terms.MintAmount, Precision: in.deploy.Terms.Precision},
		ethInputs[0].Output.PublicAssets[0],
		{Ticker: "gas", Amount: new(big.Int).Sub(gas[0].Amount, fee), Precision: gas[0].Precision},
	}
	request := xapsdk.BitcoinBasketRequest{
		Transfer: txcore.TieredTransfer{Context: view.Context, ExtraFee: new(big.Int),
			Inputs: []envelope.TxIn{{PreviousOutPoint: id, Sequence: btcwire.MaxTxInSequenceNum}}},
		Routes: []uint64{1, 2, 3}, Receipts: make([]*txcore.BasketReceipt, len(assets)),
		Openings: map[envelope.OutPoint]txcore.BasketSpend{mSource: {Seed: received.opening.Seed, Assets: received.opening.Assets}},
		Sender:   compactHDIn(c.t, 3, view.Context.Universe).SenderRecovery,
		FeeSat:   compactETFeeSat,
	}
	for _, a := range assets {
		request.Transfer.Outputs = append(request.Transfer.Outputs, txcore.TieredTransferOutput{
			Tier: txcore.TierTransparent, SpendChain: view.Context.Chain, PublicCondition: script,
			PublicAssets: []txcore.TieredPublicAsset{a},
		})
	}
	loadProof := func(i int) *txcore.BasketProof {
		p, err := config.LoadBasketProfile(filepath.Join(c.dir, "compact-params"), c.manifest.BasketProfiles[i], c.network.Budget)
		compactOK(c.t, err)
		return p
	}
	pending := c.sharedCarrier(q, id)
	if !pending.RegistrationPending || len(pending.BTCD3) != 0 {
		c.t.Fatal("the immature ETH contribution must withhold the complete BTC basket")
	}
	if _, err := c.client.SignBitcoinBasket(c.ctx, q, c.network, c.signer, base, funds, view, loadProof(0), request); !errors.Is(err, indexapi.ErrNotReady) {
		c.t.Fatalf("wallet must refuse to select a partial basket, got %v", err)
	}
	c.t.Logf("BTC_SHARED_IMMATURE carrier=%s pending_source=%s", id, ethSource)
	depth, err := asset.MintDepth(c.chain(2))
	compactOK(c.t, err)
	c.advanceWithdrawETH(actor.addr, ethBlock.Height+depth)

	want := []string{id.String(), mSource.String(), ethSource.String()}
	slices.Sort(want)
	mRow := slices.Index(want, mSource.String())
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		side.boundaryWait(func() bool {
			item := side.sharedCarrier(side.etQuery(), id)
			if item.RegistrationPending || len(item.BTCD3) != len(want) {
				return false
			}
			for i, source := range item.BTCD3 {
				if source.Source != want[i] || !bytes.Equal(source.PayScript, target.out().PkScript) ||
					(source.Output.Tier == txcore.TierAssetHidden) != (i == mRow) {
					side.t.Fatalf("source %d changed its origin, BTC lock or disclosure tier", i)
				}
			}
			return true
		})
	}
	q, view = c.basketView(seed.gas, deploys)
	var unspent any
	regtestRPC(c.t, c.btc, "gettxout", []any{id.Hash.String(), id.Index, false}, false, &unspent)
	if unspent == nil {
		c.t.Fatal("the shared target must still be unspent in canonical Bitcoin history")
	}
	tx, err := c.client.SignBitcoinBasket(c.ctx, q, c.network, c.signer, base, funds, view, loadProof(mRow), request)
	compactOK(c.t, err)
	if len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != id {
		c.t.Fatal("the basket must spend the one real Bitcoin input")
	}
	accepted, basket := c.publishBasket(tx, *q.ExpectedView, fee, 0)
	if !slices.Equal(accepted.Inputs, []string{id.String()}) || len(accepted.SUTXOIDs) != len(assets) {
		c.t.Fatal("accepted carrier did not publish the complete split")
	}
	for i, output := range basket.Body.Outputs {
		a := output.PublicAssets
		if len(a) != 1 || a[0].Ticker != assets[i].Ticker || a[0].Amount.Cmp(assets[i].Amount) != 0 ||
			accepted.SUTXOIDs[i] != (envelope.OutPoint{Hash: tx.TxHash(), Index: uint32(i)}).String() {
			c.t.Fatalf("successor %d did not receive exactly its own allocation", i)
		}
	}
	block := c.etAccepted(c.chain(0), tx.TxHash().String()).Block
	_, blockTxs := nativeMBTCBlock(c, seed.btc.Genesis, block.Height, block.Hash)
	spendSlot := slices.IndexFunc(blockTxs, func(mined *btcwire.MsgTx) bool { return mined.TxHash() == tx.TxHash() })
	if spendSlot <= 0 || len(blockTxs[spendSlot].TxIn) != 1 || blockTxs[spendSlot].TxIn[0].PreviousOutPoint != id {
		c.t.Fatal("the canonical BTC first spend must consume the common target in vin 0")
	}
	unspent = nil
	regtestRPC(c.t, c.btc, "gettxout", []any{other.id.Hash.String(), other.id.Index, false}, false, &unspent)
	if unspent == nil {
		c.t.Fatal("the separate D3 target must remain unspent after the shared carrier's first spend")
	}
	c.t.Logf("BTC_SHARED_SPEND_POSITION btc=%d:%d vin=0 sn_departure=%d:%d sn_registration=%d:%d",
		block.Height, spendSlot, departure.height, departure.index, reg.height, reg.index)
	c.etBTCDepth()
	checkSpend := func(side *compactLive, label string) {
		side.waitHeads()
		status, err := side.client.TransactionStatus(side.ctx, c.chain(0), tx.TxHash().String())
		compactOK(side.t, err)
		if status.HostState != "mined" || status.Block == nil || *status.Block != *block || len(status.Actions) != 1 ||
			status.XAPState != "accepted" || status.Actions[0].State != "accepted" {
			var reason string
			if len(status.Actions) == 1 {
				reason = status.Actions[0].Reason
			}
			side.t.Fatalf("%s BTC basket at %d: host=%s xap=%s reason=%s", label, block.Height, status.HostState, status.XAPState, reason)
		}
		result := status.Actions[0]
		if result.TxID != accepted.TxID || !bytes.Equal(result.Base, accepted.Base) ||
			!slices.Equal(result.Inputs, accepted.Inputs) || !slices.Equal(result.SUTXOIDs, accepted.SUTXOIDs) {
			side.t.Fatalf("%s changed the accepted basket", label)
		}
		side.assertBasketSpent([]string{id.String()}, true)
		side.assertBasketSpent(accepted.SUTXOIDs, false)
		paid, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{
			Query: side.etQuery(), Chain: side.chain(0), From: block.Height, To: block.Height,
		})
		compactOK(side.t, err)
		if paid.Total != fee.String() || paid.Mature != fee.String() {
			side.t.Fatalf("%s must settle the shared carrier fee exactly once in its actual BTC block: %+v", label, paid)
		}
	}
	checkSpend(c, "Bootstrap Indexer")
	checkSpend(x.coreIndex, "Core Indexer")
	c.t.Logf("BTC_SHARED_CARRIER_PASS carrier=%s source_count=%d spend=%s fee=%s", id, len(want), tx.TxHash(), fee)
	return map[string]any{"carrier": id.String(), "sources": want, "registration": reg.txid.String(),
		"spend": tx.TxHash().String(), "successors": accepted.SUTXOIDs, "fee": fee.String(),
		"btc_spend_height": block.Height, "btc_spend_slot": spendSlot, "btc_spend_vin": 0,
		"sn_departure_height": departure.height, "sn_departure_slot": departure.index,
		"sn_registration_height": reg.height, "sn_registration_slot": reg.index}
}

func (c *compactLive) sharedCarrier(q indexapi.Query, id envelope.OutPoint) indexapi.SpentResult {
	c.t.Helper()
	result, err := c.client.Spent(c.ctx, indexapi.SpentRequest{
		Query: q, Chain: c.chain(0), IDs: []string{id.String()}, ResolveBTCD3: true,
	})
	compactOK(c.t, err)
	item := result.Items[0]
	if item.Spent {
		c.t.Fatal("shared carrier already spent before signing")
	}
	return item
}

// Resolve the references carried by the mined D3, then confirm each target
// against its own canonical Bitcoin block. Reading BTC ahead cannot change
// either target's birth position.
func (x *ethSNStock) checkSharedD3Refs(genesis string, departure ethSNBlock, targets []nativeTD3Coin) {
	c := x.owner
	c.t.Helper()
	_, block, _ := nativeMSNBlock(c.t, x.boot, int(departure.height), departure.hash.String())
	if uint64(departure.index) >= uint64(len(block.Transactions)) {
		c.t.Fatal("missing native departure at its confirmed SatoshiNet position")
	}
	tx := block.Transactions[departure.index]
	if tx.TxHash() != departure.txid || len(tx.TxOut) != len(targets) {
		c.t.Fatal("confirmed departure does not carry the intended BTC target vector")
	}
	for i, out := range tx.TxOut {
		chain, id, err := xwire.ParseBTCXAPDescendD3Script(out.PkScript)
		compactOK(c.t, err)
		target := targets[i]
		if chain != c.chain(0) || id != target.id {
			c.t.Fatalf("confirmed D3 output %d changed the actual Bitcoin reference", i)
		}
		_, txs := nativeMBTCBlock(c, genesis, uint64(target.birth.Height), target.birth.Hash)
		at := slices.IndexFunc(txs, func(tx *btcwire.MsgTx) bool { return tx.TxHash() == id.Hash })
		if at < 0 || uint64(id.Index) >= uint64(len(txs[at].TxOut)) ||
			txs[at].TxOut[id.Index].Value != target.out().Value ||
			!bytes.Equal(txs[at].TxOut[id.Index].PkScript, target.out().PkScript) {
			c.t.Fatalf("D3 output %d did not resolve at its canonical Bitcoin birth", i)
		}
	}
}

func (x *ethSNStock) ethTToSharedCarrier(seed ethSNSeed, target envelope.OutPoint,
	previous []txcore.SemiPrevious, exportGas *big.Int) (envelope.OutPoint, ethSNBlock, indexapi.TransactionBlock) {
	c := x.owner
	eth, btc := c.chain(2), c.chain(0)
	view := etD3GasView(c, c.etQuery(), eth, seed.gas, c.network.Policy.Precision())
	record := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: eth, Entries: 1}
	payout := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}
	if exportGas != nil {
		payout.Entries++
	}
	ids := []envelope.OutPoint{previous[0].ID, previous[1].ID}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, eth, view.Height, ids, etLocalTFeeInputs{
		ids[0]: record, ids[1]: record,
	}, []txcore.TieredFeeRecord{payout, record}, new(big.Int))
	compactOK(c.t, err)
	change := previous[1].Output
	gas := change.PublicAssets[0]
	gas.Amount = new(big.Int).Sub(gas.Amount, fee)
	assets := slices.Clone(previous[0].Output.PublicAssets)
	if exportGas != nil {
		payout := gas
		payout.Amount = new(big.Int).Set(exportGas)
		assets = append(assets, payout)
		slices.SortFunc(assets, func(a, b txcore.TieredPublicAsset) int { return strings.Compare(a.Ticker, b.Ticker) })
		gas.Amount.Sub(gas.Amount, exportGas)
	}
	change.PublicAssets = []txcore.TieredPublicAsset{gas}
	transfer := txcore.TieredTransfer{Context: view.Context, Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: xwire.AppendOutPoint(nil, target), PublicAssets: assets},
			change,
		},
	}
	for _, id := range ids {
		transfer.Inputs = append(transfer.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: ^uint32(0)})
	}
	sender := etD3Actor(c, 3)
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{sender.addr.Hex(), "pending"}, false, &nonce)
	intent, err := xapsdk.BuildETHTransparent(transfer, sender.addr, big.NewInt(1337), xapsdk.EthereumFeeBudget{
		Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxFeePerGas: big.NewInt(20e9),
		MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeeWei: big.NewInt(etLocalTMaxFee),
	}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	signed, err := c.signer.SignEthereumIntent(c.ctx, intent, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	e, err := envelope.Decode(intent.Data(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	_, p, err := txcore.ReconstructEthereumBTCTransparentBase(e, view.Context,
		strings.TrimPrefix(signed.HostTxID(), "0x"), nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	c.etBroadcast(eth, signed.Bytes(), signed.HostTxID())
	ethBlock, _, _, _ := c.etLocalTNative(signed.HostTxID(), signed.Bytes())
	host := strings.TrimPrefix(signed.HostTxID(), "0x")
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		accepted := side.etAccepted(eth, host)
		if accepted.Block == nil || *accepted.Block != ethBlock || accepted.Actions[0].TxID != p.String() {
			side.t.Fatal("registration requires the same accepted ETH original on both nodes")
		}
		source, err := txcore.CheckEthereumBTCTransfer(accepted.Actions[0].Envelope, accepted.Actions[0].Base,
			view.Context, host, c.network.Slots, c.network.Budget.Bytes)
		compactOK(side.t, err)
		if source.Target != target || source.Source != (envelope.OutPoint{Hash: p}) {
			side.t.Fatal("authenticated ETH original did not lead to the shared BTC target")
		}
	}
	reg, err := signed.BitcoinRegistration(view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, reg.Serialize(&raw))
	height, tip := x.tip()
	registered := x.member(height+1, tip, reg.TxHash(), raw.Bytes())
	_, snBlock, _ := nativeMSNBlock(c.t, x.boot, int(registered.height), registered.hash.String())
	if uint64(registered.index) >= uint64(len(snBlock.Transactions)) {
		c.t.Fatal("missing registration at its confirmed SatoshiNet position")
	}
	anchor := snBlock.Transactions[registered.index]
	if anchor.TxHash() != registered.txid || len(anchor.TxIn) != 1 {
		c.t.Fatal("confirmed registration did not carry its original ASCEND input")
	}
	locator, err := sncommon.ParsePureXAPAscendScript(anchor.TxIn[0].SignatureScript)
	compactOK(c.t, err)
	if len(locator) != 34 || uint32(locator[0])<<8|uint32(locator[1]) != eth || hex.EncodeToString(locator[2:]) != host {
		c.t.Fatal("confirmed ASCEND did not name the actual ETH host transaction")
	}
	x.plain(int(registered.height)+1, registered.hash)
	c.waitHeads()
	return envelope.OutPoint{Hash: p}, registered, ethBlock
}
