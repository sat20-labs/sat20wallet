//go:build darwin && xapnative

package xap_test

import (
	"math/big"

	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func (x *ethSNStock) runNativeMToF(seed ethSNSeed, receipt nativeLoopReceipt) (map[string]any, func(*compactLive)) {
	c := x.owner
	c.t.Helper()
	h, head := x.tip()
	_, block, _ := nativeMSNBlock(c.t, x.boot, int(receipt.block.height), receipt.block.hash.String())
	tx := block.Transactions[receipt.block.index]
	if envelope.TxID(tx.TxHash()) != receipt.id.Hash || receipt.id.Index != 0 {
		c.t.Fatal("M funding requires the actual T output from the first conversion loop")
	}
	route := assetRoute{reg: receipt.block, deploy: receipt.deploy}
	parent := ethSNBlock{height: uint64(h), hash: head}
	birth, child, m, opening := x.fundMBasket(seed, route, parent, tx.TxOut[0], nativeMToTReceiver)
	defer clear(opening.Seed[:])
	report, check, _ := x.runNativeFConversion(nativeFSource{reg: birth, parent: child, output: m, deploy: route.deploy,
		gasRef: seed.gas, owner: mToFOwner, semi: &opening}, false)
	report["t_funding_input"] = receipt.id.String()
	return report, check
}

const mToFOwner = 30

func (x *ethSNStock) fundMBasket(seed ethSNSeed, route assetRoute, parent ethSNBlock,
	prev *snwire.TxOut, account uint32) (ethSNBlock, ethSNBlock, *snwire.TxOut, txcore.SemiOpening) {
	c := x.owner
	c.t.Helper()
	chain := c.chain(1)
	v := etD3GasView(c, c.etQuery(), chain, seed.gas, c.network.Policy.Precision())
	v.Height = parent.height + 1
	ticker := route.deploy.Terms.Ticker
	v.NativeDeployments[ticker] = route.deploy.Host
	v.NativeAssets[ticker] = txcore.Asset{Precision: route.deploy.Terms.Precision}
	point := snwire.OutPoint{Hash: route.reg.txid}
	facts := nativeSemiPrevout(v, prev)
	source, err := snscript.NativeTToFPrevious(v.Context, point, facts)
	compactOK(c.t, err)
	x.waitConversionInputs(parent, source.ID.String())
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, chain, v.Height, []envelope.OutPoint{source.ID},
		nativeMFees{source.ID: {Tier: txcore.TierTransparent, SpendChain: chain, Entries: 2}},
		[]txcore.TieredFeeRecord{{Tier: txcore.TierAssetHidden, SpendChain: chain, Entries: 2}}, new(big.Int))
	compactOK(c.t, err)
	owner := compactHDIn(c.t, mToFOwner, v.Context.Universe)
	sender := compactHDIn(c.t, account, v.Context.Universe)
	to, err := xapsdk.CompactRecipient(owner)
	compactOK(c.t, err)
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(mToFOwner))
	compactOK(c.t, err)
	pay, err := txcore.BTCSemiPayment(lock)
	compactOK(c.t, err)
	open := txcore.SemiOpening{Seed: etFullSeed(c.t)}
	defer clear(open.Seed[:])
	for _, a := range prev.Assets {
		value := new(big.Int).Set(a.Amount.Value)
		if a.Name.Ticker == "gas" {
			value.Sub(value, fee)
		}
		open.Assets = append(open.Assets, txcore.SemiEntry{Name: a.Name, Amount: value})
	}
	input := snwire.NewTxIn(&point, nil, nil)
	body := txcore.TieredTransfer{Context: v.Context, Fee: fee, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: source.ID, Sequence: input.Sequence}},
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierAssetHidden, SpendChain: chain,
			PaymentCommitment: pay, EncryptionKey: to.View}},
	}
	budget := c.network.Budget
	shape := txcore.Shape{Inputs: []int{2}, Outputs: []int{2}}
	draft, err := txcore.EncodeSemiTransfer(v, body, shape, budget, sender.SenderRecovery, []txcore.SemiOpening{open})
	compactOK(c.t, err)
	sealed, err := txcore.DecodeTieredTransfer(draft, budget.Bytes)
	compactOK(c.t, err)
	slot, err := xwire.ResolveChainSlot(c.network.Slots, chain)
	compactOK(c.t, err)
	recovery := sealed.Recovery[0]
	desc := sealed.Outputs[0]
	out, err := xwire.NewNativeXAPSemiOutput(lock, uint32(slot), xwire.NativeXAPSemiOutputData{
		EntryCount: uint64(desc.EntryCount), EncryptionKey: desc.EncryptionKey, Commitment: desc.Commitment,
		Ephemeral: sealed.Ephemeral, Ciphertext: recovery.Ciphertext, Tag: recovery.Tag,
	}, budget.Bytes)
	compactOK(c.t, err)
	data, err := txcore.EncodeNativeMToTTxData(fee)
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: [2]byte{1, 2}}
	limit := min(budget.Bytes, indexapi.MaxSignedTransactionBytes)
	frame, err := snwire.NewNativeXAPSpendBase(ctx, snwire.TxVersion, []*snwire.TxIn{input}, []*snwire.TxOut{out}, data, 0, limit)
	compactOK(c.t, err)
	prior := []*txcore.SemiPrevious{{ID: source.ID, Context: v.Context, Num: source.ID.Index, Output: source.Output}}
	proof, err := c.nativeMBasket.ProveNativeSemi(v, prior, frame.BaseBytes(), c.network.Slots, nil, sender.SenderRecovery)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, account)
	compactOK(c.t, err)
	full, err := wallet.SignNativeXAPSemi(frame, ctx, map[snwire.OutPoint]snscript.NativeXAPPrevout{point: facts},
		snscript.SigHashDefault, proof, limit, slot)
	compactOK(c.t, err)
	var tx snwire.MsgTx
	compactOK(c.t, tx.DeserializeBytes(full.FullBytes()))
	c.etBroadcast(chain, full.FullBytes(), full.TxID().String())
	birth := x.mine(&tx, int(parent.height), parent.hash)
	x.checkConversionFee(birth, fee)
	child := x.plain(int(birth.height)+1, birth.hash)
	x.waitConversionInputs(child, envelope.OutPoint{Hash: envelope.TxID(birth.txid)}.String())
	_, mined, _ := nativeMSNBlock(c.t, x.boot, int(birth.height), birth.hash.String())
	actual := mined.Transactions[birth.index]
	statement, err := txcore.PrepareNativeSemiStatement(v, prior, full.BaseBytes(), c.network.Slots, budget)
	compactOK(c.t, err)
	got, err := statement.OpenNativeSemiGroup(v, 0, owner.ViewSecret)
	compactOK(c.t, err)
	if len(got) != 1 || len(got[0].Assets) != 2 || got[0].Assets[0].Amount.Cmp(open.Assets[0].Amount) != 0 ||
		got[0].Assets[1].Amount.Cmp(open.Assets[1].Amount) != 0 {
		c.t.Fatal("M basket funding did not recover the conserved assets")
	}
	c.t.Logf("XAP_NATIVE_M_BASKET input=%s output=%s:0 height=%d fee=%s", source.ID, birth.txid, birth.height, fee)
	return birth, child, actual.TxOut[0], got[0]
}
