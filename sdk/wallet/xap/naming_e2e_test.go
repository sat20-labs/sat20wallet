package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (c *compactLive) namingTamper(reg asset.Registration, slot byte) {
	c.t.Helper()
	ctx := envelope.Context{Universe: compactUniverse, Chain: c.chain(slot)}
	compactOK(c.t, reg.VerifyNaming(ctx))
	bad := reg.Clone()
	bad.Ticker = "impostor"
	if bad.VerifyNaming(ctx) == nil {
		c.t.Fatal("name signature did not bind ticker")
	}
	gc := c.gasCoins[slot]
	c.mature(gc)
	s := shape(envelope.Deploy, 0, []int{1}, []int{1})
	p := c.proofs[s.Relation()]
	fee := c.fee(slot, envelope.Deploy, s.Inputs, s.Outputs, 0, 0)
	_, err := c.client.PrepareCompact(c.ctx, xapsdk.CompactRequest{Chain: c.chain(slot), Deployment: &bad, Authority: c.keys[3].SpendSecret, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), slot, 3)}, ExtraFee: new(big.Int), Sender: c.keys[3].SenderRecovery}, c.network, p.p, p.v)
	if !errors.Is(err, txcore.ErrInvalid) {
		c.t.Fatal("SDK did not reject mutated complete naming authorization", err)
	}
}
func (c *compactLive) checkNames() {
	c.t.Helper()
	c.waitHeads()
	signer, err := xapsdk.NewHostWallet(c.root, 3)
	compactOK(c.t, err)
	for slot, ticker := range []string{"pearl", "coral", "amber"} {
		ref := c.businessRef(c.business[byte(slot)])
		key := c.assets[ref].Key
		name := "xap:f:" + ticker
		a, err := c.client.ResolveName(c.ctx, indexapi.NameRequest{Name: name})
		compactOK(c.t, err)
		n := a.Naming
		if a.ID != indexapi.Hex(key) || n == nil || n.Ticker != ticker || n.Status != "address_verified" || n.IssuanceChain != 2 || n.Ref != indexapi.RefText(ref) || n.Address != signer.Address() || n.AssetName != name {
			c.t.Fatal("canonical name/authentication/Bitcoin issuance binding", a)
		}
		wrong := *n
		wrong.AssetName = "xap:f:fake"
		if _, err = wrong.Validate(compactUniverse, key, a.Definition); err == nil {
			c.t.Fatal("server substituted display name")
		}
		matches, err := c.client.Names(c.ctx, indexapi.NameRequest{Name: ticker, TickerOnly: true})
		compactOK(c.t, err)
		if len(matches.Items) != 1 || matches.Ambiguous || matches.Items[0].ID != a.ID {
			c.t.Fatal("unique ticker did not resolve to its complete identity", matches)
		}
		chain := uint32(258)
		matches, err = c.client.Names(c.ctx, indexapi.NameRequest{Name: name, Chain: &chain})
		compactOK(c.t, err)
		if len(matches.Items) != 0 {
			c.t.Fatal("execution chain was confused with Bitcoin issuance chain")
		}
		if _, err = c.client.Names(c.ctx, indexapi.NameRequest{Name: name + "@abcdefghijkl"}); !errors.Is(err, indexapi.ErrRequest) {
			c.t.Fatal("removed address suffix still accepted", err)
		}
	}
	gas, err := c.client.ResolveName(c.ctx, indexapi.NameRequest{Name: "xap:f:gas"})
	compactOK(c.t, err)
	g := gas.Naming
	if gas.ID != indexapi.Hex(c.network.Policy.AssetKey()) || g == nil || g.Ticker != "gas" || g.Status != "publisher_unavailable" || g.AssetName != "xap:f:gas" || g.Address != "" || g.IssuanceChain != 2 {
		c.t.Fatal("fixed Gas identity or separate endorsement state changed", gas)
	}
	// This checks the public SDK preflight boundary only; it does not claim
	// to broadcast a valid non-Bitcoin deployment proof.
	profile := c.proofs[shape(envelope.Deploy, 0, []int{1}, []int{1}).Relation()]
	for _, slot := range []byte{1, 2} {
		gc := c.gasCoins[slot]
		c.mature(gc)
		reg := c.manifest.Gas.Registration.Clone()
		reg.Ticker = "otherhost"
		reg.Nonce = [32]byte{90 + slot}
		fee := c.fee(slot, envelope.Deploy, []int{1}, []int{1}, 0, 0)
		_, err := c.client.PrepareCompact(c.ctx, xapsdk.CompactRequest{Chain: c.chain(slot), Deployment: &reg, Authority: c.keys[3].SpendSecret, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), slot, 3)}, ExtraFee: new(big.Int), Sender: c.keys[3].SenderRecovery}, c.network, profile.p, profile.v)
		if !errors.Is(err, txcore.ErrInvalid) || !strings.Contains(err.Error(), "native deployment requires Bitcoin") {
			c.t.Fatal("SDK did not reject non-Bitcoin deployment", c.chain(slot), err)
		}
		c.assertSpent(c.chain(slot), []envelope.OutPoint{gc.ID}, false)
	}
	c.t.Log("NAMING_THREECHAIN_PASS: Bitcoin-only unique names, three execution chains, exact AssetKey and independent publisher authentication")
}

// Malformed-proof and orphan replay cases cannot pass the SDK's legitimate
// PreparedAction gate. Use the existing personal Go signer and real node RPC
// to place exact adversarial bytes on chain; no indexer state is injected.
func (c *compactLive) namingRawBTC(raw []byte) string {
	c.t.Helper()
	var prev btcwire.MsgTx
	compactOK(c.t, prev.Deserialize(bytes.NewReader(c.funding[0])))
	out := prev.TxOut[c.fundIndex[0]]
	carrier, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(raw).Script()
	compactOK(c.t, err)
	tx := btcwire.NewMsgTx(2)
	point := btcwire.OutPoint{Hash: prev.TxHash(), Index: c.fundIndex[0]}
	tx.AddTxIn(btcwire.NewTxIn(&point, nil, nil))
	tx.AddTxOut(btcwire.NewTxOut(0, carrier))
	tx.AddTxOut(btcwire.NewTxOut(out.Value-5000, bytes.Clone(out.PkScript)))
	packet, err := psbt.NewFromUnsignedTx(tx)
	compactOK(c.t, err)
	packet.Inputs[0].WitnessUtxo, packet.Inputs[0].NonWitnessUtxo = out, &prev
	signed, err := c.signer.SignBitcoinPSBT(packet)
	compactOK(c.t, err)
	compactOK(c.t, psbt.MaybeFinalizeAll(signed))
	final, err := psbt.Extract(signed)
	compactOK(c.t, err)
	var encoded bytes.Buffer
	compactOK(c.t, final.Serialize(&encoded))
	var id string
	regtestRPC(c.t, c.btc, "sendrawtransaction", []any{hex.EncodeToString(encoded.Bytes())}, false, &id)
	if id != final.TxHash().String() {
		c.t.Fatal("native carrier hash changed")
	}
	c.funding[0], c.fundIndex[0] = encoded.Bytes(), 1
	return id
}

func (c *compactLive) checkNameConsensus() {
	c.t.Helper()
	// Separate real inputs make ticker admission, not double-spend detection,
	// the only reason the second fully valid issuer cannot deploy.
	gc := c.gasCoins[0]
	c.mature(gc)
	splitFee := c.fee(0, envelope.Transfer, []int{1}, []int{1, 1}, 0, 0)
	split := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(200000), 0, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), new(big.Int).Add(big.NewInt(200000), splitFee)), 0, 3)}})
	_, coins := c.post(0, split)
	c.gasCoins[0] = coins[1]
	splitFee = c.fee(0, envelope.Transfer, []int{1}, []int{1, 1}, 0, 0)
	split = c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(coins[0], 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(100000), 0, 3), c.one(c.gasRef, new(big.Int).Sub(big.NewInt(100000), splitFee), 0, 3)}})
	_, funds := c.post(0, split)
	c.mature(funds[0])
	c.mature(funds[1])
	fee := c.fee(0, envelope.Deploy, []int{1}, []int{1}, 0, 0)
	addresses := make(map[uint32]string)
	prepare := func(sub uint32, nonce byte, coin xapsdk.CompactCoin) *xapsdk.PreparedAction {
		reg := c.manifest.Gas.Registration.Clone()
		reg.Ticker, reg.Nonce, reg.IssuerRoot = "ordered", [32]byte{nonce}, c.cap(sub).OwnerRoot
		reg.Definition.Authority = c.cap(sub).OwnerRoot
		namingSigner, err := xapsdk.NewHostWallet(c.root, sub)
		compactOK(c.t, err)
		ctx := envelope.Context{Universe: compactUniverse, Chain: 2}
		reg, err = namingSigner.AuthorizeNaming(ctx, reg)
		compactOK(c.t, err)
		name, err := reg.DescribeNaming(ctx)
		compactOK(c.t, err)
		if name.Status != "address_verified" || name.Address != namingSigner.Address() {
			c.t.Fatal("candidate naming identity was not independently authenticated")
		}
		addresses[sub] = name.Address
		return c.prepare(xapsdk.CompactRequest{Chain: 2, Deployment: &reg, Authority: c.keys[sub].SpendSecret, Inputs: []xapsdk.CompactSpend{c.spend(coin, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(coin, c.gasRef), fee), 0, 3)}})
	}
	a, b := prepare(3, 101, funds[0]), prepare(4, 102, funds[1])
	same := prepare(3, 103, funds[1])
	if addresses[3] == "" || addresses[4] == "" || addresses[3] == addresses[4] || c.cap(3).OwnerRoot == c.cap(4).OwnerRoot {
		c.t.Fatal("global ticker competition requires distinct issuer roots and authenticated addresses")
	}
	bad, err := a.Envelope()
	compactOK(c.t, err)
	if len(bad.Proofs) == 0 {
		c.t.Fatal("missing full deployment proof")
	}
	bad.Proofs[len(bad.Proofs)-1] ^= 1
	raw, err := envelope.Encode(bad, c.network.Budget.Bytes)
	compactOK(c.t, err)
	badID := c.namingRawBTC(raw)
	// Valid candidates still use normal public SDK preparation, signing and
	// submission. They share the same immutable view before the block is mined.
	submit := func(p *xapsdk.PreparedAction) string {
		signed := c.psxtSignBTC(p)
		result, err := c.client.BroadcastSigned(c.ctx, p, signed)
		compactOK(c.t, err)
		if result.Result != "submitted" {
			c.t.Fatal(result)
		}
		c.funding[0], c.fundIndex[0] = signed.Bytes(), 1
		return result.HostTxID
	}
	aID, bID, sameID := submit(a), submit(b), submit(same)
	c.mineBTC(badID, aID, bID, sameID)
	c.psxtReceipt(0, badID, "rejected")
	page := c.psxtReceipt(0, aID, "accepted")
	c.psxtReceipt(0, bID, "rejected")
	c.psxtReceipt(0, sameID, "rejected")
	if len(page.Actions) != 1 || page.Actions[0].TxID != indexapi.Hex(a.TxID()) || page.Fee != nil || page.TotalFee != c.feeAt(0, page.Height, envelope.Deploy, []int{1}, []int{1}, 0, 0).String() {
		c.t.Fatal("invalid/duplicate deployment acquired effects or fees", page)
	}
	oldRef := c.deploymentRef(0, page)
	check := func(want *xapsdk.PreparedAction, ref asset.Ref) {
		item, err := c.client.ResolveName(c.ctx, indexapi.NameRequest{Name: "xap:f:ordered"})
		compactOK(c.t, err)
		if item.ID != indexapi.Hex(want.AssetKey()) || item.Naming == nil || item.Naming.Ref != indexapi.RefText(ref) {
			c.t.Fatal("wrong canonical ticker winner", item)
		}
	}
	check(a, oldRef)
	c.assertSpent(2, a.InputIDs(), true)
	c.assertSpent(2, b.InputIDs(), false)
	c.psxtAbsent(b)
	c.psxtAbsent(same)
	c.advance(0, page.Height+6)
	c.requireStable(2, page.Height)
	oldTip := c.tip(0)
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{page.BlockHash}, false, &ignored)
	c.reorgEmptyBTC(oldTip + 1)
	c.waitHeads()
	c.assertSpent(2, a.InputIDs(), false)
	c.assertSpent(2, b.InputIDs(), false)
	c.psxtAbsent(a)
	names, err := c.client.Names(c.ctx, indexapi.NameRequest{Name: "ordered", TickerOnly: true})
	compactOK(c.t, err)
	if len(names.Items) != 0 {
		c.t.Fatal("orphaned ticker remained reserved")
	}
	// Explicitly re-sign on the new canonical branch, reversing candidate order.
	// The original immutable registration/AssetKey is not rewritten.
	// Use fresh native fee funding: orphaned carriers can legitimately remain
	// in the node mempool. Do not clear it or rely on replacement policy.
	c.psxtFundBTC(3)
	newB, newA := c.namingRawBTC(b.Bytes()), c.namingRawBTC(a.Bytes())
	c.mineBTC(newB, newA)
	newer := c.psxtReceipt(0, newB, "accepted")
	c.psxtReceipt(0, newA, "rejected")
	newRef := c.deploymentRef(0, newer)
	if newRef == oldRef || len(newer.Actions) != 1 || newer.Actions[0].TxID != indexapi.Hex(b.TxID()) || newer.Fee != nil || newer.TotalFee != c.feeAt(0, newer.Height, envelope.Deploy, []int{1}, []int{1}, 0, 0).String() {
		c.t.Fatal("canonical redeployment position/fees incorrect")
	}
	check(b, newRef)
	old, err := c.client.Assets(c.ctx, indexapi.IDsRequest{IDs: []string{indexapi.Hex(a.AssetKey()), indexapi.Hex(same.AssetKey())}})
	compactOK(c.t, err)
	for _, item := range old.Items {
		if item.Asset != nil || item.Error == nil || item.Error.Code != indexapi.ErrNotFound.Code {
			c.t.Fatal("rejected/orphaned asset retained", item)
		}
	}
	c.assertSpent(2, a.InputIDs(), false)
	c.assertSpent(2, b.InputIDs(), true)
	c.stop()
	c.start()
	check(b, newRef)
	c.assertSpent(2, a.InputIDs(), false)
	c.assertSpent(2, b.InputIDs(), true)
	c.psxtAbsent(a)
	c.t.Log("NAMING_CANONICAL_ORDER_PASS: invalid predecessor does not claim; first complete valid transaction wins; same/different issuer duplicates have no effects; real deep reorg releases ticker and restart preserves new winner")
}
