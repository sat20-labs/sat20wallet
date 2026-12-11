//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"strings"

	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

const fundedBTicker = "walletfundedb"

type abFInputs struct {
	sn, eth txcore.FullNativePrevious
	snOut   *snwire.TxOut
}

type abFunding struct {
	sn, eth txcore.BTCMixedTransparentOutput
	host    string
	reg     ethSNBlock
}

func (x *ethSNStock) fundABAsset(seed ethSNSeed, conditions [][]byte) (abFunding, txcore.BTCPublicMintDeployment) {
	c := x.owner
	c.t.Helper()
	mint := c.issueBTCPaidBatch(seed.fundedFAsset, fundedBTicker, 100, 2)
	raw, _ := c.transferBTCPaidTo(mint, true)
	fund := xapsdk.BitcoinFeeInput{PreviousTransaction: raw}
	base, host, id := c.etFundedBase(fund)
	q := c.etQuery()
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	v := etD3GasView(c, q, btc, seed.gas, c.network.Policy.Precision())
	layout, err := txcore.ReadBTCTransfer(host, 1, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	asset := layout.Body.Outputs[0].PublicAssets[1]
	gas := layout.Body.Outputs[0].PublicAssets[0]
	if gas.Ticker != "gas" || asset.Ticker != fundedBTicker || asset.Amount.Cmp(big.NewInt(100)) != 0 {
		c.t.Fatal("the ordinary B funding must carry the actual minted B and GAS")
	}
	in := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 2}
	records := []txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 1},
		{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 1}, {Tier: txcore.TierTransparent, SpendChain: eth, Entries: 1}}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, btc, v.Height, []envelope.OutPoint{id}, etLocalTFeeInputs{id: in}, records, new(big.Int))
	compactOK(c.t, err)
	gas.Amount = new(big.Int).Sub(gas.Amount, fee)
	bSN, bETH := asset, asset
	bSN.Amount, bETH.Amount = big.NewInt(40), big.NewInt(60)
	plan := txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs([]envelope.OutPoint{id}), Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: base.TxOut[0].PkScript, PublicAssets: []txcore.TieredPublicAsset{gas}},
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: conditions[0], PublicAssets: []txcore.TieredPublicAsset{bSN}},
			{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: conditions[1], PublicAssets: []txcore.TieredPublicAsset{bETH}},
		}}
	w, err := xapsdk.NewHostWallet(c.root, nativeMRecvSub)
	compactOK(c.t, err)
	signed, source, err := c.client.SignBitcoinAssetExport(c.ctx, q, c.network, w, base, plan, []uint64{1, 0, 0},
		[]xapsdk.BitcoinFeeInput{fund}, seed.gas, compactETFeeSat)
	compactOK(c.t, err)
	c.mineNativeM2Tx(signed, *q.ExpectedView)
	anchor, err := xapsdk.BitcoinSatoshiNetAnchor(source, c.network.Budget.Bytes)
	compactOK(c.t, err)
	h, tip := x.tip()
	reg := x.member(h+1, tip, anchor.TxID(), anchor.BaseBytes())
	x.plain(int(reg.height)+1, reg.hash)
	c.etBTCDepth()
	c.waitHeads()
	return abFunding{sn: source.Outputs[1], eth: source.Outputs[2], reg: reg, host: source.HostTxID.String()}, mint.deploy
}

func (x *ethSNStock) runFundedFBalance(seed ethSNSeed, r ethSNFullResult, previous abFInputs) (map[string]any, func(*compactLive)) {
	c := x.owner
	c.t.Helper()
	lockSN, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(26))
	compactOK(c.t, err)
	actor := etD3Actor(c, 25)
	lockETH, err := txcore.EncodeEthereumEOACondition(c.chain(2), [20]byte(actor.addr))
	compactOK(c.t, err)
	locks := [][]byte{lockSN, lockETH}
	gas, gasR := x.fundBTCMixedTargetsAmt(seed.fundedFGas, []uint32{c.chain(1), c.chain(2)}, locks, 500)
	b, deploy := x.fundABAsset(seed, locks)
	registry := func(v *txcore.View) {
		v.NativeAssets[fundedBTicker] = txcore.Asset{Precision: deploy.Terms.Precision}
		v.NativeDeployments[fundedBTicker] = deploy.Host
	}
	viewSN := ethSNFullView(c, c.etQuery(), c.chain(1), r)
	registry(&viewSN)
	viewETH := ethSNFullView(c, c.etQuery(), c.chain(2), r)
	registry(&viewETH)
	snOwner := compactHDIn(c.t, 26, viewSN.Context.Universe)
	ethOwner := compactHDIn(c.t, 25, viewETH.Context.Universe)
	openSN := ethSNFullOpenNative(c, viewSN, previous.sn, snOwner)
	openETH := ethSNFullOpenHost(c, viewETH, previous.eth.Carrier, ethOwner)
	defer clear(openSN.Seed[:])
	defer clear(openETH.Seed[:])
	tSN := func(reg ethSNBlock, host string) *snwire.TxOut {
		out, err := c.client.AnchorOutput(c.ctx, c.etQuery(), c.chain(0), host, snwire.OutPoint{Hash: reg.txid})
		compactOK(c.t, err)
		if out == nil {
			c.t.Fatal("independent transparent funding is missing its actual SatoshiNet output")
		}
		return out
	}
	sn := abNative{prior: previous.sn, out: previous.snOut, owner: snOwner, opening: openSN}
	walletSN, err := xapsdk.NewHostWallet(c.root, 26)
	compactOK(c.t, err)
	rawBackend, ok := actor.wallet.(walletcommon.Wallet)
	if !ok {
		c.t.Fatal("missing Ethereum ordinary wallet for A/B successor")
	}
	walletETH, err := xapsdk.NewHostWallet(rawBackend, 25)
	compactOK(c.t, err)
	eth := abHosted{prior: previous.eth, owner: ethOwner, opening: openETH}
	startSN := abPlan(c, viewSN, sn.prior.ID, snID(gasR), openSN.Assets, nil, 0)
	sn, _, _, _ = x.abSNTx(viewSN, walletSN, sn, snID(gasR), tSN(gasR, gas.HostTxID.String()), lockSN, startSN, false)
	startETH := abPlan(c, viewETH, eth.prior.ID, gas.Outputs[2].ID, openETH.Assets, nil, 0)
	eth, _, _, _ = x.abETHTx(seed, viewETH, walletETH, actor, eth, gas.Outputs[2].ID, gas.Outputs[2].Descriptor, lockETH, startETH, false)
	blendSN := abPlan(c, viewSN, sn.prior.ID, snID(b.reg), sn.opening.Assets, &b.sn.Descriptor.PublicAssets[0], 0)
	sn, _, snChangeID, snChange := x.abSNTx(viewSN, walletSN, sn, snID(b.reg), tSN(b.reg, b.host), lockSN, blendSN, false)
	blendETH := abPlan(c, viewETH, eth.prior.ID, b.eth.ID, eth.opening.Assets, &b.eth.Descriptor.PublicAssets[0], 0)
	eth, _, ethChangeID, ethChange := x.abETHTx(seed, viewETH, walletETH, actor, eth, b.eth.ID, b.eth.Descriptor, lockETH, blendETH, false)
	lastSN := abPlan(c, viewSN, sn.prior.ID, snChangeID, sn.opening.Assets, nil, snChange.Assets[0].Amount.Value.Int64())
	_, resultSN, _, _ := x.abSNTx(viewSN, walletSN, sn, snChangeID, snChange, lockSN, lastSN, true)
	lastETH := abPlan(c, viewETH, eth.prior.ID, ethChangeID, eth.opening.Assets, nil, ethChange.PublicAssets[0].Amount.Int64())
	_, resultETH, _, _ := x.abETHTx(seed, viewETH, walletETH, actor, eth, ethChangeID, ethChange, lockETH, lastETH, true)
	check := func(side *compactLive) {
		side.waitHeads()
		resultSN.check(side)
		resultETH.check(side)
		if resultETH.bad.hash != "" {
			checkABETHReject(side, resultETH.bad)
		}
	}
	check(c)
	check(x.coreIndex)
	c.t.Logf("funded F A/B individually conserved on SatoshiNet %s and Ethereum %s; both rejected equal-total imbalance", resultSN.host, resultETH.host)
	return map[string]any{"satoshinet": resultSN.host, "ethereum": resultETH.host, "ethereum_rejected": resultETH.bad.hash,
		"business_a": r.ticker, "business_b": fundedBTicker, "business_b_deployment": deploy.Host.HostTxID}, check
}

type abNative struct {
	prior   txcore.FullNativePrevious
	out     *snwire.TxOut
	owner   *xapsdk.PersonalKeys
	opening txcore.FullNativeOpening
}

type abHosted struct {
	prior   txcore.FullNativePrevious
	owner   *xapsdk.PersonalKeys
	opening txcore.FullNativeOpening
}

type abFResult struct {
	mixedFSpend
	bad ethSNHost
}

type abAmounts struct {
	assets []txcore.FullNativeAsset
	change *big.Int
	fee    *big.Int
}

func snID(block ethSNBlock) envelope.OutPoint {
	return envelope.OutPoint{Hash: envelope.TxID(block.txid)}
}

func abPlan(c *compactLive, v txcore.View, id, fuel envelope.OutPoint, incoming []txcore.FullNativeAsset,
	b *txcore.TieredPublicAsset, finalGas int64) abAmounts {
	c.t.Helper()
	f := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: v.Context.Chain, Entries: 2}
	t := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: 1}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, []envelope.OutPoint{id, fuel},
		etLocalTFeeInputs{id: f, fuel: t}, []txcore.TieredFeeRecord{f, t}, new(big.Int))
	compactOK(c.t, err)
	if len(incoming) != 2 || fee.Cmp(c.etFixtureGas(165)) != 0 {
		c.t.Fatal("A/B test requires the declared two-asset F profile and actual tariff")
	}
	next := append([]txcore.FullNativeAsset(nil), incoming...)
	var change *big.Int
	switch {
	case b != nil:
		d := v.NativeDeployments[b.Ticker]
		for i, a := range next {
			if a.Name.Ticker == "gas" {
				change = new(big.Int).Sub(a.Amount, fee)
				name := a.Name
				name.Ticker = b.Ticker
				next[i] = txcore.FullNativeAsset{Name: name, Deploy: d, Precision: b.Precision, Amount: new(big.Int).Set(b.Amount)}
			}
		}
	case finalGas > 0:
		change = new(big.Int).Sub(big.NewInt(finalGas), fee)
	default:
		change = c.etFixtureGas(35)
		for i, a := range next {
			if a.Name.Ticker == "gas" {
				bump := new(big.Int).Sub(c.etFixtureGas(500), fee)
				next[i].Amount = new(big.Int).Add(a.Amount, bump.Sub(bump, change))
			}
		}
	}
	if change == nil || change.Sign() <= 0 {
		c.t.Fatal("A/B setup failed to preserve positive exact GAS change")
	}
	if next[0].Name.Ticker > next[1].Name.Ticker {
		next[0], next[1] = next[1], next[0]
	}
	return abAmounts{assets: next, change: change, fee: fee}
}

func abTransfer(v txcore.View, id, fuel envelope.OutPoint, change []byte, a abAmounts) txcore.TieredTransfer {
	return txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs([]envelope.OutPoint{id, fuel}), Fee: a.fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierFullyHidden, SpendChain: v.Context.Chain},
			{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: change,
				PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: v.Policy.Gas.Precision, Amount: a.change}}}}}
}

func abWrong(c *compactLive, good txcore.DevNativeFRecipient, assets []txcore.FullNativeAsset) txcore.DevNativeFRecipient {
	c.t.Helper()
	if len(assets) != 2 || assets[0].Name.Ticker == "gas" || assets[1].Name.Ticker != fundedBTicker ||
		assets[1].Amount.Cmp(big.NewInt(1)) <= 0 {
		c.t.Fatal("the equal-total negative requires two independent non-GAS deployments")
	}
	bad := good
	bad.Assets = append([]txcore.FullNativeFields(nil), good.Assets...)
	plus := new(big.Int).Add(assets[0].Amount, big.NewInt(1))
	minus := new(big.Int).Sub(assets[1].Amount, big.NewInt(1))
	if new(big.Int).Add(plus, minus).Cmp(new(big.Int).Add(assets[0].Amount, assets[1].Amount)) != 0 {
		c.t.Fatal("the A/B imbalance changed the combined total")
	}
	plus.FillBytes(bad.Assets[0].Amount[:])
	minus.FillBytes(bad.Assets[1].Amount[:])
	return bad
}

func (x *ethSNStock) abSNTx(v txcore.View, wallet *xapsdk.HostWallet, prior abNative, fuel envelope.OutPoint,
	gas *snwire.TxOut, lock []byte, amount abAmounts, reject bool) (abNative, abFResult, envelope.OutPoint, *snwire.TxOut) {
	c := x.owner
	c.t.Helper()
	height, hash := x.tip()
	v.Height = uint64(height + 1)
	parent := ethSNBlock{height: uint64(height), hash: hash}
	x.waitConversionInputs(parent, prior.prior.ID.String(), fuel.String())
	point := func(id envelope.OutPoint) snwire.OutPoint {
		return snwire.OutPoint{Hash: snhash.Hash(id.Hash), Index: id.Index}
	}
	prevs := map[snwire.OutPoint]snscript.NativeXAPPrevout{point(prior.prior.ID): {Output: prior.out}, point(fuel): nativeSemiPrevout(v, gas)}
	commitment, err := snwire.ExtractNativeXAPFullLock(prior.out.PkScript)
	compactOK(c.t, err)
	source := txcore.NativeFSource{ID: prior.prior.ID, Commitment: commitment, Rho: prior.opening.Rho, Entries: 2}
	plan := abTransfer(v, source.ID, fuel, lock, amount)
	_, pay := mixedFPay(c, v, 26, amount.assets)
	proof := c.ethFull.NativeFConversion(txcore.LocalFundedF2)
	full, err := wallet.BuildNativeFundedF(v, c.network.Slots, proof, source, prevs, plan, prior.opening, prior.owner, pay)
	compactOK(c.t, err)
	if reject {
		bad := abWrong(c, pay, amount.assets)
		if _, err := wallet.BuildNativeFundedF(v, c.network.Slots, proof, source, prevs, plan, prior.opening, prior.owner, bad); err == nil {
			c.t.Fatal("SatoshiNet prover accepted an equal-total per-asset imbalance")
		}
		x.rejectABSNTx(v, wallet, prevs, plan, prior.owner, bad, full)
		x.waitConversionInputs(parent, source.ID.String(), fuel.String())
	}
	step, out, _ := x.mineNativeConversion(v, parent, full, amount.fee, "F+T A/B", source.ID, 0)
	_, block, _ := nativeMSNBlock(c.t, x.boot, int(step.block.height), step.block.hash.String())
	change := block.Transactions[step.block.index].TxOut[1]
	if len(change.Assets) != 1 || change.Assets[0].Name.Ticker != "gas" || change.Assets[0].Amount.Value.Cmp(amount.change) != 0 {
		c.t.Fatal("SatoshiNet A/B changed its independent GAS amount")
	}
	opening, err := txcore.OpenNativeFundedF(v, full.BaseBytes(), c.network.Slots, c.network.Budget, prior.owner.ViewSecret, pay.Recipient.OwnerRoot)
	compactOK(c.t, err)
	checkMixedFBalance(c, opening, amount.assets)
	changeID := envelope.OutPoint{Hash: step.id.Hash, Index: 1}
	result := abFResult{mixedFSpend: mixedFSpend{chain: v.Context.Chain, host: step.block.txid.String(), sn: step.block,
		inputs: []string{source.ID.String(), fuel.String()}, outs: []string{step.id.String(), changeID.String()}, fee: amount.fee}}
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		result.check(side)
	}
	next := txcore.FullNativePrevious{ID: step.id, Birth: v.Context, HostTxID: step.block.txid.String(), Base: full.BaseBytes(), Slots: c.network.Slots}
	return abNative{prior: next, out: out, owner: prior.owner, opening: opening}, result, changeID, change
}

func (x *ethSNStock) rejectABSNTx(v txcore.View, wallet *xapsdk.HostWallet, prevs map[snwire.OutPoint]snscript.NativeXAPPrevout,
	plan txcore.TieredTransfer, owner *xapsdk.PersonalKeys, bad txcore.DevNativeFRecipient, good *snwire.NativeXAPSemiSpendFull) {
	c := x.owner
	c.t.Helper()
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	slot, err := xwire.ResolveChainSlot(c.network.Slots, v.Context.Chain)
	compactOK(c.t, err)
	body, err := txcore.EncodeFullNativeOutput(v, plan, c.network.Budget.Bytes, bad.Recipient, bad.Seed, owner.SenderRecovery, bad.Assets)
	compactOK(c.t, err)
	base, err := txcore.NativeFundedFBase(v, body, c.network.Slots, c.network.Budget)
	compactOK(c.t, err)
	_, frame, err := snwire.ParseNativeXAPSpendBase(base, ctx, snwire.TxVersion, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if frame.TxID() == good.TxID() {
		c.t.Fatal("the negative candidate must commit to its different A/B amounts")
	}
	backend := c.root.Clone()
	backend.SetSubAccount(26)
	signer, ok := backend.(walletcommon.NativeFConvertWallet)
	if !ok {
		c.t.Fatal("missing ordinary signer for the negative SatoshiNet candidate")
	}
	raw, err := signer.SignNativeFConvert(walletcommon.NativeFConvertSignRequest{
		NativeXAPSemiSignRequest: walletcommon.NativeXAPSemiSignRequest{NativeXAPTransparentSignRequest: walletcommon.NativeXAPTransparentSignRequest{
			Wallet: wallet.ID(), PublicKey: wallet.PublicKey(), Context: ctx, Base: base, TxID: frame.TxID(),
			Previous: prevs, HashType: snscript.SigHashDefault, MaxBytes: c.network.Budget.Bytes},
			Proof: good.ProofBytes(), SpendSlot: slot}, AuthTag: [32]byte(good.InputWitnesses()[0][0]),
	})
	compactOK(c.t, err)
	for _, node := range []*nativeMNode{x.boot, x.core} {
		var id string
		failure := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction", []any{hex.EncodeToString(raw)}, false, &id)
		if failure == nil || id != "" || !strings.Contains(strings.ToLower(failure.Message), "proof") {
			c.t.Fatal("SatoshiNet did not reject the imbalanced signed candidate at its proof", failure)
		}
	}
}

func (x *ethSNStock) abETHTx(seed ethSNSeed, v txcore.View, wallet *xapsdk.HostWallet, actor etLocalTActor, prior abHosted,
	fuel envelope.OutPoint, public txcore.TieredTransferOutput, lock []byte, amount abAmounts, reject bool) (
	abHosted, abFResult, envelope.OutPoint, txcore.TieredTransferOutput) {
	c := x.owner
	c.t.Helper()
	q := c.etQuery()
	tip, ok := q.ExpectedView.Tip(v.Context.Chain)
	if !ok || tip.Height < 0 {
		c.t.Fatal("missing Ethereum ledger cut for the A/B transfer")
	}
	v.Height = uint64(tip.Height) + 1
	plan := abTransfer(v, prior.prior.ID, fuel, lock, amount)
	_, pay := mixedFPay(c, v, 25, amount.assets)
	proof := c.ethFull.NativeFConversion(txcore.LocalFundedF2)
	gas := txcore.FullNativePublicInput{ID: fuel, Context: v.Context, Output: public,
		Deployments: []txcore.NativeDeployment{v.NativeDeployments[public.PublicAssets[0].Ticker]}}
	data, err := wallet.BuildETHFundedF(v, proof, prior.prior, gas, plan, prior.opening, prior.owner, pay)
	compactOK(c.t, err)
	e, err := envelope.Decode(data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	var rejected ethSNHost
	if reject {
		bad := abWrong(c, pay, amount.assets)
		if _, err := wallet.BuildETHFundedF(v, proof, prior.prior, gas, plan, prior.opening, prior.owner, bad); err == nil {
			c.t.Fatal("Ethereum prover accepted an equal-total per-asset imbalance")
		}
		imbalance, err := txcore.EncodeFullNativeOutput(v, plan, c.network.Budget.Bytes, bad.Recipient, bad.Seed, prior.owner.SenderRecovery, bad.Assets)
		compactOK(c.t, err)
		if bytes.Equal(imbalance, e.Data) {
			c.t.Fatal("the negative carrier must commit to its different A/B amounts")
		}
		badRaw, err := envelope.Encode(envelope.Envelope{Operation: envelope.Transfer, Data: imbalance, Authorization: e.Authorization, Proofs: e.Proofs}, c.network.Budget.Bytes)
		compactOK(c.t, err)
		rejected = postFundedF(c, seed, q, wallet, actor, badRaw)
		c.waitHeads()
		q = c.etQuery()
		checkABETHReject(c, rejected)
		if !nativeTD3InputOnChain(c, q, v.Context.Chain, []string{prior.prior.ID.String(), fuel.String()}, []bool{false, false}) {
			c.t.Fatal("Ethereum accepted an input debit from the rejected A/B candidate")
		}
	}
	h := postFundedF(c, seed, q, wallet, actor, data)
	p, err := txcore.ParseEthereumLocalFull(e, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	base, _, ids, err := p.CanonicalBase(h.hash, c.network.Slots, map[string]uint8{"gas": v.Policy.Gas.Precision}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	change := p.Outputs()[1]
	if len(change.PublicAssets) != 1 || change.PublicAssets[0].Ticker != "gas" || change.PublicAssets[0].Amount.Cmp(amount.change) != 0 {
		c.t.Fatal("Ethereum A/B changed its independent GAS amount")
	}
	opening, err := txcore.OpenFullNativeOutput(v, e.Data, c.network.Budget.Bytes, prior.owner.ViewSecret, pay.Recipient.OwnerRoot)
	compactOK(c.t, err)
	checkMixedFBalance(c, opening, amount.assets)
	result := abFResult{mixedFSpend: mixedFSpend{chain: v.Context.Chain, host: h.hash, block: h.block,
		inputs: []string{prior.prior.ID.String(), fuel.String()}, outs: etLocalTIDs(ids), fee: amount.fee}, bad: rejected}
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		result.check(side)
	}
	next := txcore.FullNativePrevious{ID: ids[0], Birth: v.Context, HostTxID: h.hash, Carrier: data, Base: base, Slots: c.network.Slots}
	return abHosted{prior: next, owner: prior.owner, opening: opening}, result, ids[1], change
}

func checkABETHReject(c *compactLive, h ethSNHost) {
	c.t.Helper()
	c.checkETExactRejection(c.etQuery(), etSemiAction{host: h.hash, block: h.block, data: h.input})
}
