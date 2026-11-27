package xap_test

import (
	"bytes"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/btcutil/psbt"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// The only two M2 funding inputs are the actual first paid MINT's business
// and Gas outputs. Keep the original DEPLOY bytes and its accepted terms for
// the existing authenticated input reader; no synthetic ledger rows.
type nativeM2Mint struct {
	deployRaw, mintRaw []byte
	deploy             txcore.BTCPublicMintDeployment
	deployP            envelope.TxID
	mintBlock          indexapi.Frontier
	ids                [2]envelope.OutPoint
}

func (c *compactLive) issueNativeM2(gasMint xapsdk.BitcoinFeeInput) nativeM2Mint {
	c.t.Helper()
	if !compactM2Enabled() {
		c.t.Fatal("M2 issuance requires the explicit isolated fixture")
	}
	btc := c.chain(0)
	const batch = 12_345
	terms := asset.PublicDeployTerms{Ticker: "proofm2asset", Precision: 3,
		Supply: big.NewInt(batch), MintAmount: big.NewInt(batch), MintChain: btc}
	base, parent, gasID := c.etFundedBase(gasMint)
	fund := []xapsdk.BitcoinFeeInput{gasMint}
	gasIDs := []envelope.OutPoint{gasID}
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, c.etQuery(), c.network, base, fund, gasIDs, c.signer)
	compactOK(c.t, err)
	if len(facts.Previous) != 1 {
		c.t.Fatal("M2 DEPLOY has no exact fixed Gas funding")
	}
	gas := facts.Previous[0]
	fee, err := facts.TermsView.Policy.QuoteTiered(envelope.Deploy, btc, facts.TermsView.Height, gasIDs, compactBTCETHFeeInput(gas),
		[]txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1}}, new(big.Int))
	compactOK(c.t, err)
	left := new(big.Int).Sub(gas.Output.PublicAssets[0].Amount, fee)
	if left.Sign() <= 0 {
		c.t.Fatal("M2 DEPLOY must return positive Gas change")
	}
	change := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: gas.Output.PublicCondition,
		PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: left}}}
	changeVout := uint32(0)
	unsigned, err := xapsdk.BuildRegtestBitcoinPublicDeploy(base, terms, facts.TermsView, c.network.Budget,
		facts.Previous, &change, &changeVout, c.signer, fund, facts.Snapshot, facts.HostFacts, compactETFeeSat)
	compactOK(c.t, err)
	signed := c.signETFunder(unsigned, parent, gasID)
	deployRaw, deployHash, accepted := c.mineNativeM2Tx(signed, facts.Snapshot)
	deployP, err := indexapi.ParseTxID(accepted.Actions[0].TxID)
	compactOK(c.t, err)
	changeID := envelope.OutPoint{Hash: signed.TxHash(), Index: changeVout}
	if !slices.Equal(accepted.Actions[0].SUTXOIDs, []string{changeID.String()}) || accepted.Block.Hash != deployHash {
		c.t.Fatal("actual M2 DEPLOY failed to return exactly its physical Gas change")
	}
	c.etBTCDepth()

	// First permissionless plain T MINT, paid only by that DEPLOY's real
	// change; native vouts 0 and 1 are separate and owned by the BTC signer.
	q := c.etQuery()
	deploy, before, err := c.client.ReadRegtestBitcoinPaidMintInitialIssuance(c.ctx, q, c.network,
		deployP, changeID, deployRaw, c.signer)
	compactOK(c.t, err)
	mintChain, err := deploy.Terms.MintChainFor(btc)
	compactOK(c.t, err)
	if deploy.Host != (txcore.NativeDeployment{HostChain: btc, HostTxID: changeID.Hash.String()}) ||
		mintChain != btc || deploy.Terms.SelfMint || deploy.Terms.Ticker != terms.Ticker || deploy.Terms.Precision != terms.Precision ||
		deploy.Issued.Sign() != 0 || deploy.Terms.Supply.Cmp(terms.Supply) != 0 || deploy.Terms.MintAmount.Cmp(terms.MintAmount) != 0 ||
		len(before.Previous) != 1 || before.Previous[0].ID != changeID {
		c.t.Fatal("M2 MINT needs its real accepted, matured and still unissued deployment")
	}
	base, parent, _ = c.etFundedBase(xapsdk.BitcoinFeeInput{PreviousTransaction: deployRaw, OutputIndex: changeVout})
	const mintSats = 100_000
	base.TxOut[0].Value -= mintSats
	base.TxOut = append([]*btcwire.TxOut{btcwire.NewTxOut(mintSats, bytes.Clone(base.TxOut[0].PkScript))}, base.TxOut...)
	mintChange := uint32(1)
	route := txcore.BTCPaidMintRouting{MintVout: 0, ChangeVout: &mintChange}
	gasIDs = []envelope.OutPoint{changeID}
	draft, err := xapsdk.BuildRegtestBitcoinPaidMint(base, before.TermsView.Context, terms.Ticker, gasIDs, route, c.network.Budget.Bytes)
	compactOK(c.t, err)
	payout, err := txcore.CheckBTCPublicPaidMintTerms(before.TermsView, deploy, terms.Ticker, gasIDs, before.Previous,
		draft, uint32(len(draft.TxOut)-1), route, c.network.Budget)
	compactOK(c.t, err)
	if payout.Fee.Sign() <= 0 || payout.Batch.Cmp(terms.MintAmount) != 0 || len(payout.Baskets) != 2 ||
		payout.Baskets[0].Vout != 0 || payout.Baskets[1].Vout != 1 {
		c.t.Fatal("M2 MINT must pay ordinary protocol Gas and split the exact fixed batch from Gas change")
	}
	signed = c.signETFunder(draft, parent, changeID)
	mintRaw, mintHash, accepted := c.mineNativeM2Tx(signed, before.Snapshot)
	ids := [2]envelope.OutPoint{{Hash: signed.TxHash(), Index: 0}, {Hash: signed.TxHash(), Index: 1}}
	if !slices.Equal(accepted.Actions[0].SUTXOIDs, []string{ids[0].String(), ids[1].String()}) || accepted.Block.Hash != mintHash {
		c.t.Fatal("actual M2 MINT did not create the two exact confirmed physical outputs")
	}
	c.etBTCDepth()
	return nativeM2Mint{deployRaw: deployRaw, mintRaw: mintRaw, deploy: deploy, deployP: deployP,
		mintBlock: indexapi.Frontier{Height: int64(accepted.Block.Height), Hash: mintHash}, ids: ids}
}

func (c *compactLive) mineNativeM2Tx(tx *btcwire.MsgTx, pin indexapi.View) ([]byte, string, indexapi.TransactionResponse) {
	c.t.Helper()
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	if !c.etQuery().ExpectedView.Equal(pin) {
		c.t.Fatal("the authenticated BTC issuance view changed during signing")
	}
	host := tx.TxHash().String()
	c.etSendBTC(raw.Bytes(), host)
	block := c.mineBTC(host)
	c.waitHeads()
	accepted := c.etAccepted(c.chain(0), host)
	if !bytes.Equal(c.etRawBitcoin(host), raw.Bytes()) {
		c.t.Fatal("the actual canonical BTC issuance bytes differ from those signed")
	}
	return raw.Bytes(), block, accepted
}

func (c *compactLive) checkM2MintMature(q indexapi.Query, mint indexapi.Frontier) {
	c.t.Helper()
	btc := c.chain(0)
	if q.ExpectedView == nil {
		c.t.Fatal("M2 requires a pinned BTC MINT view")
	}
	head, ok := q.ExpectedView.Tip(btc)
	if !ok || mint.Height < 0 || head.Height != mint.Height+compactETBTCDepth {
		c.t.Fatal("M2 inputs were not selected at the real BTC MINT H+6 boundary")
	}
	var hash, tip string
	regtestRPC(c.t, c.btc, "getblockhash", []any{mint.Height}, false, &hash)
	regtestRPC(c.t, c.btc, "getblockhash", []any{head.Height}, false, &tip)
	if hash != mint.Hash || tip != head.Hash {
		c.t.Fatal("M2 MINT and its maturity tip differ from actual canonical Bitcoin")
	}
	for _, frontier := range q.ExpectedView.Chains {
		if frontier.Chain == btc && frontier.Mature == mint {
			return
		}
	}
	c.t.Fatal("Indexer did not authenticate the M2 MINT maturity frontier")
}

// Sign both independent physical inputs from the same witnessed MINT using
// the existing SDK wallet/PSBT path. Neither a proof nor one native input's
// signature can authorize the other vin.
func (c *compactLive) signNativeM2BTC(tx, parent *btcwire.MsgTx, ids []envelope.OutPoint) *btcwire.MsgTx {
	c.t.Helper()
	if len(ids) != 2 || len(tx.TxIn) != len(ids) || ids[0] == ids[1] {
		c.t.Fatal("M2 BTC original requires two distinct selected MINT outpoints")
	}
	var unsigned bytes.Buffer
	compactOK(c.t, tx.SerializeNoWitness(&unsigned))
	p, err := psbt.NewFromUnsignedTx(tx)
	compactOK(c.t, err)
	prevs := make(map[btcwire.OutPoint]*btcwire.TxOut, len(ids))
	for i, id := range ids {
		if id != tx.TxIn[i].PreviousOutPoint || id.Hash != parent.TxHash() || uint64(id.Index) >= uint64(len(parent.TxOut)) {
			c.t.Fatal("M2 BTC signer input differs from the authenticated MINT")
		}
		prev := parent.TxOut[id.Index]
		prevs[id] = prev
		p.Inputs[i].NonWitnessUtxo, p.Inputs[i].WitnessUtxo = parent, prev
	}
	signed, err := c.signer.SignBitcoinPSBT(p)
	compactOK(c.t, err)
	compactOK(c.t, psbt.MaybeFinalizeAll(signed))
	final, err := psbt.Extract(signed)
	compactOK(c.t, err)
	var stripped bytes.Buffer
	compactOK(c.t, final.SerializeNoWitness(&stripped))
	if !bytes.Equal(stripped.Bytes(), unsigned.Bytes()) {
		c.t.Fatal("BTC M2 signatures changed the exact approved host intent")
	}
	prevsOf := btcscript.NewMultiPrevOutFetcher(prevs)
	hashes := btcscript.NewTxSigHashes(final, prevsOf)
	for i, id := range ids {
		w := final.TxIn[i].Witness
		if len(w) != 1 || len(w[0]) != 64 {
			c.t.Fatal("BTC M2 requires exactly one P2TR DEFAULT authorization per real input")
		}
		prev := prevs[id]
		vm, err := btcscript.NewEngine(prev.PkScript, final, i, btcscript.StandardVerifyFlags, nil, hashes, prev.Value, prevsOf)
		compactOK(c.t, err)
		compactOK(c.t, vm.Execute())
	}
	return final
}
