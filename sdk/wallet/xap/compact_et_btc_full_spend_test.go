package xap_test

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"path/filepath"
	"slices"

	btcwire "github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (c *compactLive) spendETBTCFullMint(trace etBTCPrivateMint, mint *btcwire.MsgTx, original []byte) *etBTCMintSpend {
	c.t.Helper()
	q := c.etQuery()
	mintID, err := indexapi.ParseTxID(trace.P)
	compactOK(c.t, err)
	gasID, err := indexapi.ParseOutPoint(trace.Outputs[1])
	compactOK(c.t, err)
	ids := [2]envelope.OutPoint{{Hash: mintID, Index: 0}, gasID}
	if ids[0].String() != trace.Outputs[0] || ids[0].Hash == mint.TxHash() || gasID.Hash != mint.TxHash() {
		c.t.Fatal("BTC F spend requires the virtual business output and a separate physical GAS input")
	}
	var blockHex string
	regtestRPC(c.t, c.btc, "getblock", []any{trace.Block, 0}, false, &blockHex)
	block, err := hex.DecodeString(blockHex)
	compactOK(c.t, err)
	keys := compactHDIn(c.t, 3, c.network.Policy.Instance().Universe)
	clear(keys.SenderRecovery[:])
	recovered, err := c.client.RecoverRegtestBitcoinPrivateMint(c.ctx, q, c.network, mintID, block, keys)
	compactOK(c.t, err)
	if recovered.Full == nil || recovered.Output.ID != ids[0] || recovered.Output.Physical || recovered.Deployment.HostTxID != trace.DeployHost {
		c.t.Fatal("BTC F spend did not recover the accepted business output as its recipient")
	}
	facts, err := c.client.ReadRegtestBitcoinMintGasChange(c.ctx, q, c.network, gasID, original, block, c.signer)
	compactOK(c.t, err)
	if !facts.Snapshot.Equal(*q.ExpectedView) || len(facts.Previous) != 1 || facts.Previous[0].ID != gasID || len(facts.HostFacts.Inputs) != 1 {
		c.t.Fatal("BTC F spend did not authenticate the exact physical GAS input in the same view")
	}
	view, budget := facts.TermsView, c.network.Budget
	prior, mintPayload, err := txcore.ReadBTCPrivateMint(mint, uint32(len(mint.TxOut)-1), view.Context, mint.TxHash(), mint.WitnessHash(),
		c.network.Slots, map[string]uint8{"gas": view.Policy.Gas.Precision}, budget.Bytes)
	compactOK(c.t, err)
	if prior.TxID() != mintID || prior.Tier() != txcore.TierFullyHidden {
		c.t.Fatal("BTC F spend original did not reconstruct the accepted mint")
	}
	btc := view.Context.Chain
	deploy := txcore.BTCPublicMintDeployment{Host: recovered.Deployment, Terms: recovered.Terms}
	view.NativeDeployments[trace.Ticker] = deploy.Host
	view.NativeAssets[trace.Ticker] = txcore.Asset{Precision: deploy.Terms.Precision}
	gas := txcore.BTCFullMintSpendGas{
		BTCMixedTransparentPrevious: txcore.BTCMixedTransparentPrevious{Record: facts.Previous[0],
			Physical: true, PkScript: facts.HostFacts.Inputs[0].PkScript},
		Deployment: view.NativeDeployments["gas"],
	}
	prev := mint.TxOut[gasID.Index]
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(4))
	compactOK(c.t, err)
	const payoutSat = 100_000
	extra := new(big.Int)
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, btc, view.Height, ids[:], nativeMFees{
		ids[0]: {Tier: txcore.TierFullyHidden, Entries: 1, SpendChain: btc},
		ids[1]: {Tier: txcore.TierTransparent, Entries: 1, SpendChain: btc},
	}, []txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, Entries: 1, SpendChain: btc},
		{Tier: txcore.TierTransparent, Entries: 1, SpendChain: btc}}, extra)
	compactOK(c.t, err)
	change := new(big.Int).Sub(gas.Record.Output.PublicAssets[0].Amount, fee)
	if change.Sign() <= 0 || prev.Value <= payoutSat+compactETFeeSat || bytes.Equal(lock, prev.PkScript) {
		c.t.Fatal("BTC F spend lacks the exact fees or independent business recipient")
	}
	t := txcore.TieredTransfer{Context: view.Context, Fee: fee, ExtraFee: extra,
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: lock,
				PublicAssets: []txcore.TieredPublicAsset{{Ticker: trace.Ticker, Amount: deploy.Terms.MintAmount, Precision: deploy.Terms.Precision}}},
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: prev.PkScript,
				PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: change, Precision: view.Policy.Gas.Precision}}},
		}}
	for _, id := range ids {
		t.Inputs = append(t.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: btcwire.MaxTxInSequenceNum})
	}
	proof, err := config.LoadBTCFullMintSpend(filepath.Join(c.dir, "compact-params"), c.manifest.BTCFullMintSpendPin, budget)
	compactOK(c.t, err)
	proven, err := proof.ProveBase(view, deploy, prior, gas, t, *recovered.Full, keys.SpendSecret)
	compactOK(c.t, err)
	base := btcwire.NewMsgTx(2)
	base.AddTxIn(btcwire.NewTxIn(&gasID, nil, nil))
	base.AddTxOut(btcwire.NewTxOut(payoutSat, lock))
	base.AddTxOut(btcwire.NewTxOut(prev.Value-payoutSat-compactETFeeSat, prev.PkScript))
	unsigned, err := xapsdk.BuildRegtestBitcoinFullMintSpend(base, view.Context, proven, []uint32{0, 1},
		xapsdk.BitcoinFeeInput{PreviousTransaction: original, OutputIndex: gasID.Index}, facts.HostFacts.Inputs[0], compactETFeeSat, budget.Bytes)
	compactOK(c.t, err)
	signed := c.signETFunder(unsigned, mint, gasID)
	h := signed.TxHash()
	source, err := txcore.ReadBTCFullMintSpend(signed, 2, h, signed.WitnessHash(), view,
		mintPayload, prior.Base(), mint.TxHash(), c.network.Slots, deploy, gas, map[envelope.OutPoint]bool{gasID: true}, budget.Bytes)
	compactOK(c.t, err)
	compactOK(c.t, proof.Verify(view, deploy, source))
	if source.Inputs() != ids || source.Fee().Cmp(fee) != 0 || !c.etQuery().ExpectedView.Equal(*q.ExpectedView) {
		c.t.Fatal("signed BTC F spend changed its exact inputs, fee or pinned view")
	}
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	c.etBroadcast(btc, raw.Bytes(), h.String())
	mined := c.mineBTC(h.String())
	c.etBTCDepth()
	return &etBTCMintSpend{Host: h.String(), Witness: signed.WitnessHash().String(), P: source.TxID().String(), Block: mined,
		Gas: change.String(), Fee: fee.String(), Outputs: []string{(envelope.OutPoint{Hash: h, Index: 0}).String(), (envelope.OutPoint{Hash: h, Index: 1}).String()}}
}

func (c *compactLive) checkETBTCFullSpend(q indexapi.Query, trace etBTCPrivateMint, mint *btcwire.MsgTx, terms asset.PublicDeployTerms) {
	c.t.Helper()
	btc, spend := c.chain(0), trace.Spend
	status := c.etAccepted(btc, spend.Host)
	if status.Block.Hash != spend.Block || status.View == nil || !status.View.Equal(*q.ExpectedView) || len(status.Actions) != 1 {
		c.t.Fatal("BTC F spend is not accepted in the exact canonical block and view")
	}
	a := status.Actions[0]
	host := btcwire.NewMsgTx(2)
	r := bytes.NewReader(c.etRawBitcoin(spend.Host))
	compactOK(c.t, host.Deserialize(r))
	gasID, err := indexapi.ParseOutPoint(trace.Outputs[1])
	compactOK(c.t, err)
	if r.Len() != 0 || host.TxHash().String() != spend.Host || host.WitnessHash().String() != spend.Witness ||
		len(host.TxIn) != 1 || host.TxIn[0].PreviousOutPoint != gasID || gasID.Hash != mint.TxHash() ||
		len(host.TxOut) != 3 || a.Index != 2 || host.TxOut[2].Value != 0 {
		c.t.Fatal("BTC F spend did not reproduce the signed host with the sole physical GAS vin")
	}
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(4))
	compactOK(c.t, err)
	prev := mint.TxOut[gasID.Index]
	if !bytes.Equal(host.TxOut[0].PkScript, lock) || !bytes.Equal(host.TxOut[1].PkScript, prev.PkScript) ||
		prev.Value-host.TxOut[0].Value-host.TxOut[1].Value != compactETFeeSat {
		c.t.Fatal("BTC F spend native payout, GAS change or miner fee changed")
	}
	ctx, limit := c.network.Policy.Instance(), c.network.Budget.Bytes
	payload, found, err := chainindex.OPReturn(host.TxOut[a.Index].PkScript, limit)
	compactOK(c.t, err)
	if !found || !bytes.Equal(payload, a.Envelope) {
		c.t.Fatal("BTC F spend did not retain the actual signed carrier")
	}
	canonical, err := txcore.ReconstructBTCFullMintSpendTransaction(host, a.Index, ctx, host.TxHash(),
		map[string]uint8{"gas": c.network.Policy.Precision(), trace.Ticker: terms.Precision}, limit)
	compactOK(c.t, err)
	frame, err := canonical.BuildFrame(nil, limit, false)
	compactOK(c.t, err)
	p, err := canonical.HostedTxHash(ctx, btc, spend.Host, limit)
	compactOK(c.t, err)
	if p.String() != spend.P || a.TxID != spend.P || !bytes.Equal(a.Base, frame.BaseBytes()) ||
		!slices.Equal(a.Inputs, trace.Outputs) || len(canonical.TxOut) != 2 || !slices.Equal(a.SUTXOIDs, spend.Outputs) {
		c.t.Fatal("BTC F spend indexed a different P, Base, virtual input or native successor")
	}
	for i, ticker := range []string{trace.Ticker, "gas"} {
		amount, precision := terms.MintAmount.String(), terms.Precision
		if i == 1 {
			amount, precision = spend.Gas, c.network.Policy.Precision()
		}
		basket := canonical.TxOut[i].Assets
		if len(basket) != 1 || basket[0].Name.Ticker != ticker || basket[0].Amount.Value.String() != amount || basket[0].Amount.Precision != int(precision) {
			c.t.Fatal("BTC F spend changed the whole business amount or exact GAS remainder")
		}
		pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: spend.Outputs[i]})
		compactOK(c.t, err)
		if !pub.Current || pub.TxID != spend.P || pub.HostTxID != spend.Host || pub.Block != *status.Block ||
			pub.Output != uint32(i) || !bytes.Equal(pub.Base, frame.BaseBytes()) || !bytes.Equal(pub.Envelope, payload) {
			c.t.Fatal("BTC F spend successor publication changed")
		}
	}
	page, err := c.client.ScanBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: btc,
		Height: status.Block.Height, BlockHash: spend.Block, Limit: indexapi.MaxItems})
	compactOK(c.t, err)
	if !page.Done || len(page.Actions) != 1 || page.Actions[0].TxID != spend.P || page.TotalFee != spend.Fee {
		c.t.Fatal("BTC F spend did not charge the verified protocol fee exactly once")
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: spend.Outputs})
	compactOK(c.t, err)
	if len(spent.Items) != 2 || spent.Items[0].ID != spend.Outputs[0] || spent.Items[1].ID != spend.Outputs[1] ||
		spent.Items[0].Spent || spent.Items[0].StableSpent || spent.Items[1].Spent || spent.Items[1].StableSpent {
		c.t.Fatal("BTC F spend successors are not both unspent")
	}
	deployment, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: q, Name: trace.Ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	if deployment.Origin.HostTxID != trace.DeployHost || deployment.Issued == nil || deployment.Issued.Cmp(terms.Supply) != 0 {
		c.t.Fatal("BTC F spend changed the original deployment's cumulative issuance")
	}
}
