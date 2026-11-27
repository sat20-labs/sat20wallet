//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	indexercommon "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcec"
	snjson "github.com/sat20-labs/satoshinet/btcjson"
	snutil "github.com/sat20-labs/satoshinet/btcutil"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	"github.com/tyler-smith/go-bip39"
)

// Derive only the existing public-test wallet's BIP86 account-0 receive
// child. The SDK's personal view secret is separate and never signs.
func nativeM2PayKey(c *compactLive) *btcec.PrivateKey {
	c.t.Helper()
	seed := bip39.NewSeed(personalTestMnemonic, "")
	defer clear(seed)
	master := satwallet.SeedToMasterKey(seed, &btcparams.RegressionNetParams)
	if master == nil {
		c.t.Fatal("fixture BIP86 master unavailable")
	}
	defer master.Zero()
	account, err := satwallet.GenerateAccountKey(master, 86, 0)
	compactOK(c.t, err)
	defer account.Zero()
	external, err := account.Derive(0)
	compactOK(c.t, err)
	defer external.Zero()
	child, err := external.Derive(nativeMRecvSub)
	compactOK(c.t, err)
	defer child.Zero()
	key, err := child.ECPrivKey()
	compactOK(c.t, err)
	if !bytes.Equal(key.PubKey().SerializeCompressed(), c.root.GetPubKeyByIndex(nativeMRecvSub).SerializeCompressed()) {
		key.Zero()
		c.t.Fatal("native M2 signer is not the selected SDK receiver")
	}
	return key
}

func nativeM2Spend(c *compactLive, boot, core *nativeMNode, o compactBTCNativeMOriginal, origin chainindex.Evidence,
	btcDepth string, registration *snwire.MsgTx, child snhash.Hash, fund nativeM2Fund, set *txcore.SemiVerifiers,
	report map[string]any) {

	c.t.Helper()
	const hostFee = int64(1000)
	u, sn := o.universe, c.chain(1)
	ctx := snwire.NativeXAPContext{Universe: u, ExecChain: [2]byte{1, 2}}
	const maxBytes = indexapi.MaxSignedTransactionBytes
	if !compactM2Enabled() || registration == nil || child == (snhash.Hash{}) || fund.out == nil ||
		fund.out.Value <= hostFee || !bytes.Equal(fund.out.PkScript, o.target) || len(registration.TxOut) != 1 ||
		o.descriptor.EntryCount != 2 || o.fee.Cmp(big.NewInt(10)) != 0 {
		c.t.Fatal("M2 spend lacks its actual, filled native receipt, ordinary funding or exact original Gas charge")
	}
	q := c.etQuery()
	btcTip, btcOK := q.ExpectedView.Tip(c.chain(0))
	snTip, snOK := q.ExpectedView.Tip(sn)
	if !btcOK || btcTip.Height != int64(origin.Height)+nativeMBTCDepth || btcTip.Hash != btcDepth ||
		!snOK || snTip.Height != nativeMChild || snTip.Hash != child.String() {
		c.t.Fatal("M2 requires both hold boundaries on the exact current cut before signing")
	}
	anchor := registration.TxOut[0]
	if anchor.Value != 0 || len(anchor.Assets) != 0 || anchor.SAssets == nil || !bytes.Equal(anchor.PkScript, o.target) ||
		anchor.SAssets.Commitment != o.descriptor.Commitment {
		c.t.Fatal("M2 must spend the actual zero-sats R:0 and its archived hidden commitment")
	}
	r := snwire.OutPoint{Hash: registration.TxHash(), Index: 0}
	for _, n := range []*nativeMNode{boot, core} {
		checkNativeM2Sats(c, n, fund.id, child, fund.out, 4)
	}

	// Recover from the actual canonical BTC carrier, not the local seed or
	// the R:0 ordinal. The receipt and exact P:n materials were matched in
	// nativeMAnchor, and now both origin blocks have been verified to mature.
	actual, txs := nativeMBTCBlock(c, origin.Genesis, origin.Height, origin.Hash)
	matched, _ := nativeMAnchor(c, o, actual, txs)
	if matched != r.Hash {
		c.t.Fatal("R is not the actual authorized registration for the original BTC recovery material")
	}
	at := chainindex.CarrierQuery{Height: actual.Height, BlockHash: actual.Hash, TxIndex: 1, CarrierIndex: o.carrier}
	m, err := txcore.ReadBTCMixedSemiInboundCarrier(txs, at, o.host, o.witness, o.terms.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	oldID, oldOut := m.Output()
	carrier, err := envelope.Decode(m.ProofCarrier(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	viewKey, err := xapsdk.DerivePersonalKeys(c.root, nativeMRecvSub, u)
	compactOK(c.t, err)
	defer viewKey.Clear()
	opened, err := txcore.OpenSemiGroup(o.terms, carrier.Data, c.network.Budget.Bytes, oldOut.Group, viewKey.ViewSecret)
	compactOK(c.t, err)
	defer func() {
		for i := range opened {
			clear(opened[i].Seed[:])
		}
	}()
	if oldID != o.original || len(opened) != 1 || opened[0].Index != oldID.Index || len(opened[0].Assets) != 2 ||
		opened[0].Assets[0].Name.Ticker != "gas" || opened[0].Assets[1].Name.Ticker == "gas" {
		c.t.Fatal("M2 spend did not resume the exact two-entry original selected BTC opening")
	}
	ro := envelope.OutPoint{Hash: envelope.TxID(r.Hash), Index: r.Index}
	prev := txcore.SemiPrevious{ID: ro, Context: o.terms.Context, Num: oldID.Index, Output: oldOut}
	view := o.terms
	view.Context.Chain, view.Height = sn, nativeMChild
	fees := nativeMFees{ro: {Tier: txcore.TierAssetHidden, SpendChain: sn, Entries: oldOut.EntryCount}}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, sn, view.Height, []envelope.OutPoint{ro}, fees,
		[]txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 2}}, new(big.Int))
	compactOK(c.t, err)
	if fee.Cmp(big.NewInt(7)) != 0 {
		c.t.Fatal("M2-to-T2 must separately charge the expected M input and T output Gas")
	}
	data, err := txcore.EncodeNativeMToTTxData(fee)
	compactOK(c.t, err)
	target, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(6))
	compactOK(c.t, err)
	if bytes.Equal(target, o.target) {
		c.t.Fatal("M2 spend target is not an independent fixture payment lock")
	}
	assets := make(snwire.TxAssets, 2)
	for i, row := range opened[0].Assets {
		meta, ok := view.NativeAssets[row.Name.Ticker]
		if !ok || row.Amount == nil || row.Amount.Sign() <= 0 {
			c.t.Fatal("M2 opening cannot be joined to the actual accepted deployment terms")
		}
		amt := new(big.Int).Set(row.Amount)
		if i == 0 {
			amt.Sub(amt, fee)
		}
		if amt.Sign() <= 0 {
			c.t.Fatal("M2 must leave the expected strictly positive transparent Gas change")
		}
		assets[i] = snwire.AssetInfo{Name: row.Name, Amount: indexercommon.Decimal{Value: amt, Precision: int(meta.Precision)}}
	}
	outs := []*snwire.TxOut{snwire.NewTxOut(0, assets, target), snwire.NewTxOut(fund.out.Value-hostFee, nil, fund.out.PkScript)}
	ins := []*snwire.TxIn{snwire.NewTxIn(&r, nil, nil), snwire.NewTxIn(&fund.id, nil, nil)}
	base, err := snwire.NewDevNativeXAPSpendBase(ctx, snwire.TxVersion, ins, outs, data, 0, maxBytes)
	compactOK(c.t, err)
	baseRaw := base.BaseBytes()
	tx, frame, err := snwire.ParseNativeXAPTransparentBase(baseRaw, ctx, snwire.TxVersion, maxBytes)
	compactOK(c.t, err)
	if len(tx.TxIn) != 2 || len(tx.TxOut) != 2 || len(tx.TxOut[0].Assets) != 2 || tx.TxIn[0].PreviousOutPoint != r ||
		tx.TxIn[1].PreviousOutPoint != fund.id || frame.TxID() != base.TxID() {
		c.t.Fatal("M2 proof/signer did not get the exact finalized two-input Base")
	}
	_, txData, _ := tx.NativeXAPFields()
	project := txcore.NativeMToTProjection{LockTime: tx.LockTime, TxData: txData,
		Input: envelope.TxIn{PreviousOutPoint: envelope.NewLongRef(ro), Sequence: tx.TxIn[0].Sequence}}
	copy(project.PaymentScript[:], tx.TxOut[0].PkScript)
	for i, a := range tx.TxOut[0].Assets {
		project.Assets[i] = txcore.NativeMToTAsset{Ticker: a.Name.Ticker, Coefficient: a.Amount.Value, Precision: uint8(a.Amount.Precision)}
	}
	relation := compactNativeM2Layout().Relation()
	prover := set.Lookup(relation)
	if prover == nil || prover.Relation() != relation || prover.Budget() != c.network.Budget {
		c.t.Fatal("M2 spend does not have its separately pinned M2-to-T2 relation")
	}
	proof, err := prover.ProveNativeMToT(view, prev, project, baseRaw, opened[0])
	compactOK(c.t, err)

	prevs := map[snwire.OutPoint]*snwire.TxOut{r: anchor, fund.id: fund.out}
	key := nativeM2PayKey(c)
	defer key.Zero()
	stacks := make([]snwire.TxWitness, len(tx.TxIn))
	for i, kind := range []snscript.SigHashType{snscript.SigHashDefault, snscript.SigHashAll} {
		sig, err := snscript.SignDevNativeMToTInput(baseRaw, ctx, snwire.TxVersion, r, prevs, i, kind, key, maxBytes)
		compactOK(c.t, err)
		if len(sig) != 64+i || i == 1 && sig[64] != byte(kind) {
			c.t.Fatal("M2 payment authorization is not the existing exact P2TR DEFAULT/ALL signature per input")
		}
		stacks[i] = snwire.TxWitness{sig}
	}
	full, err := snwire.EncodeNativeXAPSemiSpendFull(baseRaw, stacks, proof, ctx, snwire.TxVersion, maxBytes)
	compactOK(c.t, err)
	n, w, ff := full.TxID(), full.WitnessID(), full.FullBytes()
	if n == w || n != base.TxID() || !bytes.Equal(full.BaseBytes(), baseRaw) || !bytes.Equal(full.ProofBytes(), proof) {
		c.t.Fatal("M2 FF lost the canonical Base identity or its separate asset proof")
	}
	compactOK(c.t, snscript.CheckDevNativeXAPMToTKeyPathSignatures(ff, ctx, snwire.TxVersion, n, w, r, prevs, maxBytes))
	if !c.etQuery().ExpectedView.Equal(*q.ExpectedView) {
		c.t.Fatal("M2 proof and signatures do not belong to the same authenticated parent cut")
	}

	// One owner-bound explicit ordinary spend. Bootstrap approves/mines
	// the actual signed Full; Core receives and validates those same bytes.
	work := append(append(make([]byte, 0, len(o.host)+len(ff)), o.host[:]...), ff...)
	block, _ := nativeMControl(c.t, c.ctx, boot, 5, nativeMSpendBlock, child, r.Hash, snhash.Hash{}, work)
	_, mined, raw := nativeMSNBlock(c.t, boot, nativeMSpendBlock, block.String())
	if mined.Header.PrevBlock != child || len(mined.Transactions) != 2 || !snchain.IsCoinBaseTx(mined.Transactions[0]) {
		c.t.Fatal("M2 ordinary spend did not occupy its real canonical h35 slot")
	}
	tx = mined.Transactions[1]
	var got bytes.Buffer
	compactOK(c.t, tx.Serialize(&got))
	if tx.TxHash() != n || tx.WitnessHash() != w || !bytes.Equal(got.Bytes(), ff) || !tx.IsNativeXAPSemiSpend() ||
		tx.TxOut[0].SAssets != nil || tx.TxOut[0].Value != 0 || !bytes.Equal(tx.TxOut[0].PkScript, target) ||
		len(tx.TxOut[0].Assets) != len(assets) {
		c.t.Fatal("actual h35 block changed native M2-to-T2 Full, identifiers or transparent payout")
	}
	for i, a := range tx.TxOut[0].Assets {
		if a.Name != assets[i].Name || a.BindingSat != 0 || a.Amount.Precision != assets[i].Amount.Precision ||
			a.Amount.Value.Cmp(assets[i].Amount.Value) != 0 {
			c.t.Fatal("actual native transparent output changed either exact asset amount or precision")
		}
	}
	// Stabilize the actual indexer cut after its Bootstrap source moves.
	// Core is still at h34 and will independently prove and connect this
	// block against that retained parent; no in-flight cut changes under it.
	pool := readNativeM2Fee(c, boot, o, origin, btcDepth, r, child, block, n, fee)
	work = append(append(make([]byte, 0, len(o.host)+len(raw)), o.host[:]...), raw...)
	nativeMControl(c.t, c.ctx, core, 6, nativeMSpendBlock, child, r.Hash, block, work)
	_, _, coreRaw := nativeMSNBlock(c.t, core, nativeMSpendBlock, block.String())
	if !bytes.Equal(coreRaw, raw) {
		c.t.Fatal("Core retained a different ordinary native M2 block")
	}
	for _, node := range []*nativeMNode{boot, core} {
		for _, in := range []snwire.OutPoint{r, fund.id} {
			var left *snjson.GetTxOutResult
			regtestRPC(c.t, node.endpoint, "gettxout", []any{in.Hash.String(), in.Index, false}, false, &left)
			if left != nil {
				c.t.Fatal("ordinary native M2 spend did not consume the actual R and host fee input")
			}
		}
		// The live native T record is intentionally not exposed through
		// legacy gettxout. Its typed refusal distinguishes it from null
		// (missing or spent); the exact basket was read from the block above.
		var ignored *snjson.GetTxOutResult
		untyped := regtestRPCOutcome(c.t, node.endpoint, "gettxout", []any{n.String(), 0, false}, false, &ignored)
		if untyped == nil || untyped.Code != int(snjson.ErrRPCUnimplemented) ||
			untyped.Message != "native XAP output is not available through legacy gettxout" {
			c.t.Fatal("actual M2 outpoint is not installed as a live native T output")
		}
		checkNativeM2Sats(c, node, snwire.OutPoint{Hash: n, Index: 1}, block, outs[1], 1)
	}
	report["scenario"] = "btc-native-m2-to-t2"
	report["satoshinet_spend"] = n.String()
	report["satoshinet_spend_witness"] = w.String()
	report["satoshinet_spend_block"] = block.String()
	report["satoshinet_transparent"] = n.String() + ":0"
	report["satoshinet_xap_fee"] = fee.String()
	report["satoshinet_xap_fee_pool"] = pool.SUTXOID
	report["satoshinet_xap_fee_commitment"] = pool.Commitment
	report["btc_original_effect_unchanged_at_spend"] = true
	report["satoshinet_host_fee_sat"] = hostFee
	report["btc_host_fee_sat"] = o.feeSat
}

func readNativeM2Fee(c *compactLive, boot *nativeMNode, o compactBTCNativeMOriginal, origin chainindex.Evidence,
	btcDepth string, r snwire.OutPoint, child, block, n snhash.Hash, fee *big.Int) indexapi.CompactFee {

	c.t.Helper()
	reg, prior, _ := nativeMSNBlock(c.t, boot, nativeMRegister, "")
	if len(prior.Transactions) != 2 || prior.Transactions[1].TxHash() != r.Hash {
		c.t.Fatal("actual h35 observation does not follow the exact registered R on this branch")
	}
	sn := c.chain(1)
	gasRef := indexapi.RefText(o.terms.Policy.GasRef)
	var pool indexapi.CompactFee
	c.boundaryWait(func() bool {
		status, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		snTip, snOK := status.LiveView.Tip(sn)
		if !status.Ready || !snOK || snTip.Height != nativeMSpendBlock || snTip.Hash != block.String() {
			return false
		}
		// Reassert the one exact BTC source action, both source debits and
		// the single original fee. Neither h33 nor h34 produced a charge.
		if !nativeMSettlement(c, o, origin, gasRef, btcDepth, nativeMSpendBlock, block.String(), reg.String(), child.String(), true) {
			return false
		}
		q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
		page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: sn, Height: nativeMSpendBlock,
			BlockHash: block.String(), Limit: indexapi.MaxItems})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if !page.Done || len(page.Actions) != 0 || page.Fee == nil || page.Fee.Ref != gasRef || page.Fee.Amount != fee.String() {
			c.t.Fatal("actual h35 native send must settle one independent protocol fee and no virtual asset action")
		}
		coin, err := xapsdk.RecoverCompactFee(page, c.network)
		compactOK(c.t, err)
		if coin == nil || coin.ID.String() != block.String()+":0" || len(coin.SUTXO.Assets) != 1 ||
			coin.SUTXO.Assets[0].Amount.Cmp(fee) != 0 {
			c.t.Fatal("actual h35 fund-pool commitment does not reconstruct from the exact native protocol Gas")
		}
		// The SatoshiNet UTXO set, not an external replacement asset note,
		// owns R and N. Only the fee pool system note exists in the indexer.
		ids := []string{r.String(), n.String() + ":0"}
		notes, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{Query: q, IDs: ids})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if len(notes.Items) != len(ids) || !errors.Is(notes.Items[0].Error, indexapi.ErrNotFound) ||
			!errors.Is(notes.Items[1].Error, indexapi.ErrNotFound) {
			c.t.Fatal("the indexer invented an asset alias for native R:0 or N:0")
		}
		after, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		if !after.Ready || !after.LiveView.Equal(status.LiveView) {
			return false
		}
		pool = *page.Fee
		return true
	})
	return pool
}

func checkNativeM2Sats(c *compactLive, node *nativeMNode, id snwire.OutPoint, tip snhash.Hash, want *snwire.TxOut, depth int64) {
	c.t.Helper()
	var got *snjson.GetTxOutResult
	regtestRPC(c.t, node.endpoint, "gettxout", []any{id.Hash.String(), id.Index, false}, false, &got)
	if got == nil || got.BestBlock != tip.String() || got.Coinbase || len(got.Assets) != 0 ||
		got.Confirmations != depth || got.ScriptPubKey.Hex != hex.EncodeToString(want.PkScript) {
		c.t.Fatal("M2 plain sats output is not the exact ordinary output on the owned branch")
	}
	amt, err := snutil.NewAmount(got.Value)
	compactOK(c.t, err)
	if int64(amt) != want.Value {
		c.t.Fatal("M2 plain sats amount is not the exact separately funded native fee/change")
	}
}
