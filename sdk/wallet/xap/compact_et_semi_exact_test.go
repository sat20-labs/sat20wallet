//go:build xapnative

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	assetcommon "github.com/sat20-labs/indexer/common"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Fund the two fee boundaries from the actual Gas change in the preceding
// local M transfer. The third output pays for the onward spend.
func (c *compactLive) fundETExactMint(p etSemiProofs, move etSemiAction, ref asset.Ref, to ethcommon.Address) [3]txcore.FullNativePublicInput {
	c.t.Helper()
	a := c.etSemiActor(4)
	q, frame := c.readETSemi(p, move, ref)
	v, held, err := c.client.CompactPublicDeploymentView(c.ctx, q, etSemiChain, []asset.Ref{ref}, c.network)
	compactOK(c.t, err)
	gasHost := v.NativeDeployments["gas"]
	if !held.View.Equal(*q.ExpectedView) || !v.GasReady || v.Context.Chain != etSemiChain || v.Policy.GasRef != ref ||
		gasHost.HostChain != c.chain(0) || v.NativeAssets["gas"] != v.Policy.Gas {
		c.t.Fatal("exact mint funding requires the actual settled Bitcoin GAS definition")
	}
	id := move.outs[1]
	previous := frame.Outputs()[1]
	total := c.etSemiGasAmount(previous, a.addr)
	gas := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: etSemiChain, Entries: 1}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, etSemiChain, v.Height, []envelope.OutPoint{id},
		etLocalTFeeInputs{id: gas}, []txcore.TieredFeeRecord{gas, gas, gas}, new(big.Int))
	compactOK(c.t, err)
	exact := c.etFixtureGas(120)
	short := new(big.Int).Sub(exact, big.NewInt(1))
	remain := new(big.Int).Sub(total, fee)
	remain.Sub(remain, exact).Sub(remain, short)
	if remain.Sign() <= 0 || fee.Cmp(c.etFixtureGas(25)) != 0 {
		c.t.Fatal("the real M change cannot fund the exact, short and onward Gas outputs")
	}
	amounts := [3]*big.Int{exact, short, remain}
	lock, err := txcore.EncodeEthereumEOACondition(etSemiChain, [20]byte(to))
	compactOK(c.t, err)
	out := make([]txcore.TieredTransferOutput, len(amounts))
	for i, amount := range amounts {
		out[i] = txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: etSemiChain,
			PublicCondition: lock, PublicAssets: []txcore.TieredPublicAsset{
				{Ticker: "gas", Amount: amount, Precision: c.network.Policy.Precision()},
			}}
	}
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{a.addr.Hex(), "pending"}, false, &nonce)
	intent, err := xapsdk.BuildETHTransparent(txcore.TieredTransfer{Context: v.Context,
		Inputs: []envelope.TxIn{{PreviousOutPoint: id, Sequence: ^uint32(0)}}, Outputs: out, Fee: fee, ExtraFee: new(big.Int)},
		a.addr, big.NewInt(1337), xapsdk.EthereumFeeBudget{Nonce: ethQuantity(c.t, nonce), GasLimit: 250000,
			MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: big.NewInt(etLocalTMaxFee)}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, 4)
	compactOK(c.t, err)
	signed, err := wallet.SignEthereumIntent(c.ctx, intent, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	c.etLocalTSpent(currentWalletCut(c, q), []envelope.OutPoint{id}, []bool{false})
	c.etBroadcast(etSemiChain, signed.Bytes(), signed.HostTxID())
	point, _, _, _ := c.etLocalTNative(signed.HostTxID(), signed.Bytes())
	c.waitHeads()
	status := c.etAccepted(etSemiChain, signed.HostTxID())
	e, err := envelope.Decode(intent.Data(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	parsed, err := txcore.ParseEthereumTransparentTransfer(e, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if status.Block == nil || *status.Block != point || len(status.Actions) != 1 {
		c.t.Fatal("exact mint funding did not confirm the signed host at its actual slot")
	}
	row := status.Actions[0]
	pID, ids, err := parsed.CanonicalIDs(strings.TrimPrefix(signed.HostTxID(), "0x"), row.Base, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if pID.String() != row.TxID || !slices.Equal(row.Inputs, []string{id.String()}) || len(ids) != len(amounts) || !slices.Equal(row.SUTXOIDs, etLocalTIDs(ids)) {
		c.t.Fatal("exact mint funding did not preserve the source and three actual outputs")
	}
	var inputs [3]txcore.FullNativePublicInput
	for i, got := range parsed.Body().Outputs {
		if c.etSemiGasAmount(got, to).Cmp(amounts[i]) != 0 {
			c.t.Fatal("the signed funding output changed its amount")
		}
		inputs[i] = txcore.FullNativePublicInput{ID: ids[i], Context: v.Context, Output: got, Deployments: []txcore.NativeDeployment{gasHost}}
	}
	return inputs
}

func (c *compactLive) runETExactMint(p etSemiProofs, r etSemiTrace, previousDeploy string, ref asset.Ref) map[string]any {
	c.t.Helper()
	terms := asset.PublicDeployTerms{Ticker: "walletmexact", Precision: 2, Supply: big.NewInt(125), MintAmount: big.NewInt(125), MintChain: etSemiChain, MintMode: txcore.TierAssetHidden}
	host := c.etDeployBusiness(xapsdk.BitcoinFeeInput{PreviousTransaction: c.etRawBitcoin(previousDeploy), OutputIndex: 0}, terms, true)
	a := c.etSemiActor(6)
	inputs := c.fundETExactMint(p, r.move, ref, a.addr)
	// Detach the ordinary native funding while the protocol Gas stays
	// canonical, leaving the exact payer unable to pay for a Geth receipt.
	forkParent := c.etExactHead()
	c.fundETLocalT(a.addr)
	s := c.etSemiPins(p)
	d := c.etSemiDeploy(s, host)
	v := c.etSemiView(s, ref, d)
	dep := txcore.EthereumPublicMintDeployment{Host: v.NativeDeployments[terms.Ticker], Terms: d.Terms, Issued: new(big.Int)}
	keys, err := xapsdk.DerivePersonalKeys(c.root, 6, v.Context.Universe)
	compactOK(c.t, err)
	defer keys.Clear()
	recipient, err := xapsdk.CompactRecipient(keys)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, 6)
	compactOK(c.t, err)
	seed := c.etSemiSeedBytes()
	defer clear(seed[:])
	nonce := func() uint64 {
		var n string
		regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{a.addr.Hex(), "pending"}, false, &n)
		return ethQuantity(c.t, n)
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
	network := xapsdk.EthereumNetwork{ChainID: big.NewInt(1337), Genesis: strings.TrimPrefix(c.ethID.Genesis, "0x")}
	fee := xapsdk.EthereumFeeBudget{Nonce: nonce(), GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: big.NewInt(etLocalTMaxFee)}
	provers := &xapsdk.EthereumSemiMintProvers{Exact: p.exact, Change: p.mint}
	if _, bad, _, err := c.client.SignEthereumPublicMint(c.ctx, q, c.network, wallet, network, fee, v, dep,
		inputs[1:2], [20]byte(a.addr), recipient, seed, keys.SenderRecovery, false, new(big.Int), provers, nil); bad != nil || !errors.Is(err, txcore.ErrInvalid) {
		c.t.Fatalf("mint one minimum Gas unit short: %v", err)
	}
	c.t.Log("ETH M exact-mint boundary: real 119.99 GAS predecessor rejected; signing the independently funded 120 GAS predecessor")
	plan, signed, base, err := c.client.SignEthereumPublicMint(c.ctx, q, c.network, wallet, network, fee, v, dep,
		inputs[:1], [20]byte(a.addr), recipient, seed, keys.SenderRecovery, false, new(big.Int), provers, nil)
	if err != nil {
		c.t.Fatalf("sign real ETH M mint with exactly 120 GAS and no change: %v", err)
	}
	if len(plan.Outputs) != 1 || plan.Outputs[0].Tier != txcore.TierAssetHidden || plan.Fee.Cmp(c.etFixtureGas(120)) != 0 || plan.ExtraFee.Sign() != 0 {
		c.t.Fatal("exact ETH M mint must create a single private output and charge 120 GAS")
	}
	bad := c.rejectETExactProof(a, signed, r.mint, terms, inputs[0].ID)
	c.t.Logf("ETH M exact mint: actual Geth receipt %s rejected for the change-layout proof", bad.host)
	s = c.etSemiPins(p)
	d = c.etSemiDeploy(s, host)
	v = c.etSemiView(s, ref, d)
	q.ExpectedView = &s.LiveView
	fee.Nonce = nonce()
	plan, signed, base, err = c.client.SignEthereumPublicMint(c.ctx, q, c.network, wallet, network, fee, v, dep,
		inputs[:1], [20]byte(a.addr), recipient, seed, keys.SenderRecovery, false, new(big.Int), provers, nil)
	compactOK(c.t, err)
	var original ethtypes.Transaction
	compactOK(c.t, original.UnmarshalBinary(signed.Bytes()))
	mint := c.postETSemi(p, s, v, a, a.addr, plan.TieredTransfer, txcore.EthereumSemiLocalMint,
		original.Data(), recipient.View, &etSignedMint{carrier: signed, base: base})
	src := c.etSemiRaw(s)
	actual := c.etSemiHost(src, mint, v)
	previous := etExactPrevious(inputs[0])
	choice, err := txcore.SelectEthereumSemiLocalProof(v, actual.Frame(), []txcore.EthereumSemiLocalInput{previous}, &dep, c.network.Budget)
	compactOK(c.t, err)
	verified, err := actual.VerifyMint(v, dep, etSemiEOALocks([]txcore.EthereumSemiLocalInput{previous}, a.addr), p.exact, c.network.Budget)
	compactOK(c.t, err)
	if choice.Relation != p.exact.Relation() || choice.Relation == p.mint.Relation() || len(mint.outs) != 1 || mint.outs[0] != (envelope.OutPoint{Hash: signed.TxID()}) ||
		verified.Deployment != dep.Host || verified.Batch.Cmp(terms.MintAmount) != 0 || verified.Issued.Cmp(terms.Supply) != 0 || verified.Fee.Cmp(plan.Fee) != 0 {
		c.t.Fatal("exact ETH M mint must use its own proof identity and record only P:0")
	}
	q, frame := c.readETSemi(p, mint, ref)
	c.etLocalTSpent(q, []envelope.OutPoint{inputs[0].ID, inputs[1].ID}, []bool{true, false})
	c.checkETExactIssued(q, terms, terms.MintAmount)
	b := c.etSemiActor(5)
	bKeys, err := xapsdk.DerivePersonalKeys(c.root, 5, v.Context.Universe)
	compactOK(c.t, err)
	defer bKeys.Clear()
	bRecipient, err := xapsdk.CompactRecipient(bKeys)
	compactOK(c.t, err)
	if _, err := txcore.OpenEthereumSemiLocalMintOutput(v, dep, frame, c.network.Budget.Bytes, [20]byte(a.addr), bKeys.ViewSecret); err == nil {
		c.t.Fatal("another account opened the mint output")
	}
	opened, err := txcore.OpenEthereumSemiLocalMintOutput(v, dep, frame, c.network.Budget.Bytes, [20]byte(actual.Recipient()), keys.ViewSecret)
	compactOK(c.t, err)
	defer clear(opened.Seed[:])
	name := assetcommon.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: terms.Ticker}
	if opened.Index != 0 || len(opened.Assets) != 1 || opened.Assets[0].Name != name || opened.Assets[0].Amount.Cmp(terms.MintAmount) != 0 {
		c.t.Fatal("ordinary viewing key did not recover the complete original issuance")
	}
	s = c.etSemiPins(p)
	checkWalletHeads(c, q.ExpectedView, &s.LiveView)
	v = c.etSemiView(s, ref, c.etSemiDeploy(s, host))
	moveIn := []txcore.EthereumSemiLocalInput{
		{SemiPrevious: txcore.SemiPrevious{ID: mint.outs[0], Context: v.Context, Num: 0, Output: frame.Outputs()[0]}},
		etExactPrevious(inputs[2]),
	}
	transfer := c.etSemiPlan(v, a.addr, moveIn, envelope.Transfer)
	next := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: opened.Assets}
	defer clear(next.Seed[:])
	data, err := p.move.BuildEthereumSemiLocalTransfer(v, transfer, moveIn, [20]byte(a.addr), [20]byte(b.addr), bRecipient.View, opened, next, keys.SenderRecovery)
	compactOK(c.t, err)
	onward := c.postETSemi(p, s, v, a, b.addr, transfer, txcore.EthereumSemiLocalMove, data, bRecipient.View)
	actualMove := c.etSemiHost(src, onward, v)
	paid, err := actualMove.VerifyTransfer(v, etSemiEOALocks(moveIn, a.addr), p.move, c.network.Budget)
	compactOK(c.t, err)
	if paid.Cmp(c.etFixtureGas(45)) != 0 {
		c.t.Fatal("the actual onward spend did not pay the ordinary M+T transfer quote")
	}
	q = c.checkETExactSuccessor(p, mint, onward, ref, v, bKeys.ViewSecret, b.addr, name, terms.MintAmount)
	c.etLocalTSpent(q, []envelope.OutPoint{inputs[0].ID, inputs[1].ID, inputs[2].ID}, []bool{true, false, true})
	c.checkETExactIssued(q, terms, terms.MintAmount)
	c.t.Logf("ETH M exact mint: sole payout %s recovered and spent by %s", mint.outs[0], onward.host)
	oldMint, oldMove := mint.block, onward.block
	c.restoreETExactFork(a.addr, forkParent, &bad, &mint, &onward, inputs, terms)
	c.etSemiHost(src, mint, v)
	c.etSemiHost(src, onward, v)
	check := func() indexapi.Query {
		c.t.Helper()
		q := c.checkETExactSuccessor(p, mint, onward, ref, v, bKeys.ViewSecret, b.addr, name, terms.MintAmount)
		c.etLocalTSpent(q, []envelope.OutPoint{inputs[0].ID, inputs[1].ID, inputs[2].ID}, []bool{true, false, true})
		c.checkETExactIssued(q, terms, terms.MintAmount)
		c.checkETExactRejection(q, bad)
		for _, old := range []indexapi.TransactionBlock{oldMint, oldMove} {
			c.checkETExactFees(q, old.Height, "0")
		}
		return q
	}
	settled := check()
	c.t.Logf("ETH M exact mint: replacement blocks %s / %s applied the same signed originals", mint.block.Hash, onward.block.Hash)
	c.stop()
	c.startWith(boundaryService{data: etExactColdData, btcPublic: true})
	c.waitHeads()
	cold := check()
	if cold.ExpectedView.Instance != settled.ExpectedView.Instance || cold.ExpectedView.ReplayEpoch == settled.ExpectedView.ReplayEpoch ||
		!slices.Equal(cold.ExpectedView.Chains, settled.ExpectedView.Chains) {
		c.t.Fatal("independent empty replay did not reproduce the live network and actual canonical heads")
	}
	c.t.Log("ETH M exact mint: independent empty replay matched the confirmed successor")
	return map[string]any{"host": mint.host, "original_block": oldMint, "block": mint.block, "xap_txid": mint.p.String(), "fee": mint.fee.String(),
		"onward_host": onward.host, "original_onward_block": oldMove, "onward_block": onward.block, "onward_xap_txid": onward.p.String(),
		"onward_fee": paid.String(), "wrong_proof_host": bad.host, "wrong_proof_block": bad.block,
		"live_epoch": settled.ExpectedView.ReplayEpoch, "cold_epoch": cold.ExpectedView.ReplayEpoch}
}

func (c *compactLive) rejectETExactProof(who etLocalTActor, original *xapsdk.SignedEthereumCarrier, withChange etSemiAction,
	terms asset.PublicDeployTerms, input envelope.OutPoint) etSemiAction {
	c.t.Helper()
	var tx ethtypes.Transaction
	compactOK(c.t, tx.UnmarshalBinary(original.Bytes()))
	e, err := envelope.Decode(tx.Data(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	other, err := envelope.Decode(withChange.data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(e.Proofs) != len(other.Proofs) || bytes.Equal(e.Proofs, other.Proofs) {
		c.t.Fatal("wrong proof control needs distinct proof bytes from a previously accepted change mint")
	}
	e.Proofs = other.Proofs
	data, err := envelope.Encode(e, c.network.Budget.Bytes)
	compactOK(c.t, err)
	wrong := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: tx.ChainId(), Nonce: tx.Nonce(), Gas: tx.Gas(), GasFeeCap: tx.GasFeeCap(),
		GasTipCap: tx.GasTipCap(), To: tx.To(), Value: tx.Value(), Data: data})
	raw := c.signETIntent(who.wallet, who.addr, wrong, big.NewInt(etLocalTMaxFee))
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	host := signed.Hash().Hex()
	c.etBroadcast(etSemiChain, raw, host)
	point, parent, slot, paid := c.etLocalTNative(host, raw)
	c.waitHeads()
	q := c.etQuery()
	a := etSemiAction{host: host, raw: raw, data: data, block: point, parent: parent, slot: slot, nativeFee: paid}
	c.checkETExactRejection(q, a)
	c.etLocalTSpent(q, []envelope.OutPoint{input}, []bool{false})
	c.checkETExactIssued(q, terms, new(big.Int))
	return a
}

func (c *compactLive) checkETExactRejection(q indexapi.Query, a etSemiAction) {
	c.t.Helper()
	status, err := c.client.TransactionStatus(c.ctx, etSemiChain, a.host)
	compactOK(c.t, err)
	if status.Block == nil || *status.Block != a.block || status.View == nil || !status.View.Equal(*q.ExpectedView) ||
		status.HostState != "mined" || status.XAPState != "rejected" || len(status.Actions) != 1 ||
		len(status.Actions[0].SUTXOIDs) != 0 || !bytes.Equal(status.Actions[0].Envelope, a.data) {
		c.t.Fatal("wrong proof must have a successful real receipt and an explicit XAP rejection without successors")
	}
	c.checkETExactFees(q, a.block.Height, "0")
}

func (c *compactLive) checkETExactFees(q indexapi.Query, height uint64, want string) {
	c.t.Helper()
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: etSemiChain, Height: height, Limit: indexapi.MaxItems})
	compactOK(c.t, err)
	if !page.Done || !page.View.Equal(*q.ExpectedView) || page.TotalFee != want || page.Fee != nil {
		c.t.Fatalf("canonical Ethereum block %d fee got %s want %s", height, page.TotalFee, want)
	}
}

func (c *compactLive) etExactHead() indexapi.Frontier {
	c.t.Helper()
	var b *struct{ Hash, Number string }
	regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{"latest", false}, false, &b)
	if b == nil || !strings.HasPrefix(b.Hash, "0x") || len(b.Hash) != 66 {
		c.t.Fatal("Geth did not return its actual canonical head")
	}
	return indexapi.Frontier{Height: int64(ethQuantity(c.t, b.Number)), Hash: strings.TrimPrefix(b.Hash, "0x")}
}

func (c *compactLive) restoreETExactFork(who ethcommon.Address, parent indexapi.Frontier, bad, mint, move *etSemiAction,
	inputs [3]txcore.FullNativePublicInput, terms asset.PublicDeployTerms) {
	c.t.Helper()
	var ignored any
	regtestRPC(c.t, c.eth, "debug_setHead", []any{fmt.Sprintf("0x%x", parent.Height)}, false, &ignored)
	if got := c.etExactHead(); got != parent {
		c.t.Fatal("Geth did not restore the parent of the exact payer's native funding")
	}
	marker := c.etSemiActor(7).addr
	for height := uint64(parent.Height); height <= move.block.Height; height++ {
		c.fundETLocalNative(marker)
	}
	if uint64(c.etExactHead().Height) <= move.block.Height {
		c.t.Fatal("Geth did not produce the replacement history beyond the old successor")
	}
	var balance string
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{who.Hex(), "latest"}, false, &balance)
	if ethQuantity(c.t, balance) != 0 {
		c.t.Fatal("exact payer's native fee was unexpectedly present during the replacement branch")
	}
	c.waitHeads()
	q := c.etQuery()
	for _, a := range []*etSemiAction{mint, move} {
		status, err := c.client.TransactionStatus(c.ctx, etSemiChain, a.host)
		compactOK(c.t, err)
		if status.Block != nil || len(status.Actions) != 0 {
			c.t.Fatal("an orphaned exact mint or successor still had a canonical host occurrence")
		}
		_, err = c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: a.p.String()})
		if !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("an orphaned exact mint or successor remained locally spendable: %v", err)
		}
		c.checkETExactFees(q, a.block.Height, "0")
	}
	c.etLocalTSpent(q, []envelope.OutPoint{inputs[0].ID, inputs[1].ID, inputs[2].ID}, []bool{false, false, false})
	c.checkETExactIssued(q, terms, new(big.Int))
	c.fundETLocalT(who)
	for _, a := range []*etSemiAction{bad, mint, move} {
		c.etBroadcast(etSemiChain, a.raw, a.host)
		replaced, parent, slot, wei := c.etLocalTNative(a.host, a.raw)
		if replaced.Height <= a.block.Height || replaced.Hash == a.block.Hash {
			c.t.Fatal("the original signed receipt was not recovered at a replacement occurrence")
		}
		a.block, a.parent, a.slot, a.nativeFee = replaced, parent, slot, wei
		c.waitHeads()
	}
}

func etExactPrevious(p txcore.FullNativePublicInput) txcore.EthereumSemiLocalInput {
	return txcore.EthereumSemiLocalInput{SemiPrevious: txcore.SemiPrevious{ID: p.ID, Context: p.Context,
		Num: p.ID.Index, Output: p.Output}, Deployments: p.Deployments}
}

func (c *compactLive) checkETExactIssued(q indexapi.Query, terms asset.PublicDeployTerms, want *big.Int) {
	c.t.Helper()
	btc := c.chain(0)
	d, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: q, Name: terms.Ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	if d.Issued == nil || d.Issued.Cmp(want) != 0 {
		c.t.Fatalf("canonical exact M issuance got %v want %v", d.Issued, want)
	}
}

func (c *compactLive) checkETExactSuccessor(p etSemiProofs, mint, move etSemiAction, ref asset.Ref, v txcore.View,
	viewSecret [32]byte, owner ethcommon.Address, name assetcommon.AssetName, amount *big.Int) indexapi.Query {
	c.t.Helper()
	qm, _ := c.readETSemiOuts(p, mint, ref, []bool{true})
	q, frame := c.readETSemi(p, move, ref)
	checkWalletHeads(c, qm.ExpectedView, q.ExpectedView)
	if move.to != owner {
		c.t.Fatal("the onward spend changed its actual receiver")
	}
	opened, err := txcore.OpenSemiGroup(v, frame.BodyBytes(), c.network.Budget.Bytes, 0, viewSecret)
	compactOK(c.t, err)
	defer func() {
		for i := range opened {
			clear(opened[i].Seed[:])
		}
	}()
	if len(opened) != 1 || opened[0].Index != 0 || len(opened[0].Assets) != 1 || opened[0].Assets[0].Name != name ||
		opened[0].Assets[0].Amount.Cmp(amount) != 0 {
		c.t.Fatal("the actual successor receiver did not recover the issued basket")
	}
	return q
}
