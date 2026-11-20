package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (c *compactLive) psxtHost(sub uint32, ethereum bool) {
	c.t.Helper()
	var err error
	c.signer, err = xapsdk.NewHostWallet(c.root, sub)
	compactOK(c.t, err)
	if ethereum {
		root := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
		if root == nil {
			c.t.Fatal("ETH host wallet unavailable")
		}
		root.SetSubAccount(sub)
		c.ethWallet = root
		c.ethAddress, err = root.GetEthereumAddress()
		compactOK(c.t, err)
	}
}
func (c *compactLive) psxtFundBTC(sub uint32) {
	c.t.Helper()
	c.psxtHost(sub, false)
	script, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(sub))
	compactOK(c.t, err)
	address, err := btcutil.NewAddressTaproot(script[2:], &btcparams.RegressionNetParams)
	compactOK(c.t, err)
	var id, encoded string
	regtestRPC(c.t, c.btc, "sendtoaddress", []any{address.EncodeAddress(), 0.02}, true, &id)
	regtestRPC(c.t, c.btc, "getrawtransaction", []any{id, false}, false, &encoded)
	raw, err := hex.DecodeString(encoded)
	compactOK(c.t, err)
	var tx btcwire.MsgTx
	compactOK(c.t, tx.Deserialize(bytes.NewReader(raw)))
	found := false
	for i, o := range tx.TxOut {
		if bytes.Equal(o.PkScript, script) && o.Value > 10000 {
			if found {
				c.t.Fatal("ambiguous host funding")
			}
			found = true
			c.fundIndex[0] = uint32(i)
		}
	}
	if !found {
		c.t.Fatal("actual host funding absent")
	}
	c.funding[0] = raw
	c.mineBTC(id)
	c.waitHeads() // exclude every old orphaned XAP carrier
}
func (c *compactLive) psxtSignBTC(p *xapsdk.PreparedAction) xapsdk.SignedCarrier {
	c.t.Helper()
	s, err := c.client.SignBitcoinCarrier(c.ctx, p, c.signer, &btcparams.RegressionNetParams, []xapsdk.BitcoinFeeInput{{PreviousTransaction: c.funding[0], OutputIndex: c.fundIndex[0]}}, xapsdk.BitcoinFeeBudget{FeeSat: 5000, MaxFeeSat: 6000, MinChangeSat: 330})
	compactOK(c.t, err)
	return s
}
func (c *compactLive) psxtReceipt(slot byte, id, want string) indexapi.CompactBlock {
	c.t.Helper()
	c.waitHeads()
	var receipt indexapi.TransactionResponse
	var err error
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		receipt, err = c.client.TransactionStatus(c.ctx, c.chain(slot), id)
		if err == nil && receipt.Block != nil && (receipt.XAPState == "accepted" || receipt.XAPState == "rejected" || receipt.XAPState == "mixed") {
			break
		}
		if err != nil && !errors.Is(err, indexapi.ErrNotReady) && !errors.Is(err, indexapi.ErrChanged) {
			c.t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	compactOK(c.t, err)
	if receipt.Block == nil || receipt.XAPState != want {
		c.t.Fatalf("hosted PSXT %s: want %s, got %+v", id, want, receipt)
	}
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: c.chain(slot), Height: receipt.Block.Height, BlockHash: receipt.Block.Hash, Limit: 100})
	compactOK(c.t, err)
	if !page.Done {
		c.t.Fatal("unexpected page continuation")
	}
	return page
}
func (c *compactLive) postPSXTHost(slot byte, p *xapsdk.PreparedAction) indexapi.CompactBlock {
	c.t.Helper()
	var signed xapsdk.SignedCarrier
	var err error
	switch slot {
	case 0:
		signed = c.psxtSignBTC(p)
	case 1:
		signed, err = c.client.SignSatoshiNetCarrier(c.ctx, p, c.signer, &snparams.RegressionNetParams, []xapsdk.SatoshiNetFeeInput{{PreviousTransaction: c.funding[1], OutputIndex: c.fundIndex[1]}}, xapsdk.SatoshiNetFeeBudget{FeeSat: 1000, MaxFeeSat: 2000, MinChangeSat: 330})
		compactOK(c.t, err)
	case 2:
		var nonce string
		regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{c.ethAddress, "pending"}, false, &nonce)
		signed, err = c.client.SignEthereumCarrier(c.ctx, p, c.signer, xapsdk.EthereumNetwork{ChainID: big.NewInt(1337), Genesis: strings.TrimPrefix(c.ethID.Genesis, "0x")}, xapsdk.EthereumFeeBudget{Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: big.NewInt(5000000000000000)})
		compactOK(c.t, err)
	default:
		c.t.Fatal("unsupported host slot")
	}
	submitted, err := c.client.BroadcastSigned(c.ctx, p, signed)
	compactOK(c.t, err)
	if submitted.Result != "submitted" {
		c.t.Fatal(submitted)
	}
	if slot == 0 {
		c.funding[0] = signed.Bytes()
		c.fundIndex[0] = 1
		c.mineBTC(submitted.HostTxID)
	} else if slot == 1 {
		c.funding[1] = signed.Bytes()
		c.fundIndex[1] = 1
		var blocks []string
		regtestRPC(c.t, c.sn, "generate", []any{1}, false, &blocks)
		if len(blocks) != 1 {
			c.t.Fatal("SN PSXT not mined")
		}
	} else {
		c.ethReceipt("0x" + submitted.HostTxID)
	}
	page := c.psxtReceipt(slot, submitted.HostTxID, "accepted")
	c.psxtAccepted(slot, p, page, submitted.HostTxID)
	return page
}
func (c *compactLive) psxtAccepted(slot byte, p *xapsdk.PreparedAction, page indexapi.CompactBlock, id string) {
	c.t.Helper()
	if len(page.Actions) != 1 || page.Actions[0].TxID != indexapi.Hex(p.TxID()) || !bytes.Equal(page.Actions[0].Envelope, p.Bytes()) {
		c.t.Fatal("accepted PSXT identity/body mismatch")
	}
	c.publications = append(c.publications, compactPublication{Chain: c.chain(slot), HostTxID: id, Height: page.Height, Hash: page.BlockHash, TxID: page.Actions[0].TxID, Bytes: len(p.Bytes()), Fee: c.feeForAction(p).String()})
}

// Fees belong to the action's current host block. A rejected carrier must
// contribute no fee to that block.
func (c *compactLive) psxtVerifyFee(slot byte, p *xapsdk.PreparedAction, origin indexapi.CompactBlock) indexapi.CompactBlock {
	c.t.Helper()
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: c.chain(slot), Height: origin.Height, BlockHash: origin.BlockHash, Limit: 100})
	compactOK(c.t, err)
	want := c.feeForAction(p)
	if page.BlockHash != origin.BlockHash || page.Fee == nil || page.Fee.OriginHeight != origin.Height || page.Fee.OriginHash != origin.BlockHash || page.Fee.Amount != want.String() {
		c.t.Fatal("current-block PSXT fee not exact/unique", page.BlockHash, page.Fee, want)
	}
	coin, err := xapsdk.RecoverCompactFee(page, c.network)
	compactOK(c.t, err)
	if coin == nil || c.amount(*coin, c.gasRef).Cmp(want) != 0 {
		c.t.Fatal("current-block fee recovery")
	}
	// Preserve existing caller readiness: fee recovery is checked in the
	// current block, then advance until that exact Note reaches its normal
	// maturity/stable horizon.
	depth, err := asset.MintDepth(c.chain(slot))
	compactOK(c.t, err)
	c.advance(slot, origin.Height+depth)
	return page
}
func (c *compactLive) psxtNoFee(slot byte, origin indexapi.CompactBlock) {
	c.t.Helper()
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: c.chain(slot), Height: origin.Height, BlockHash: origin.BlockHash, Limit: 100})
	compactOK(c.t, err)
	if page.BlockHash != origin.BlockHash || page.Fee != nil {
		c.t.Fatal("rejected carrier created a current-block fee", page.BlockHash, page.Fee)
	}
}
func (c *compactLive) psxtAbsent(p *xapsdk.PreparedAction) {
	c.t.Helper()
	q := indexapi.IDsRequest{}
	for _, id := range p.SUTXOIDs() {
		q.IDs = append(q.IDs, indexapi.Hex(id))
	}
	r, err := c.client.SUTXOs(c.ctx, q)
	compactOK(c.t, err)
	if len(r.Items) != len(q.IDs) {
		c.t.Fatal("missing absent-output responses")
	}
	for _, n := range r.Items {
		if n.SUTXO != nil || n.Error == nil || n.Error.Code != indexapi.ErrNotFound.Code {
			c.t.Fatal("invalid exchange left an output", n)
		}
	}
}
func (c *compactLive) psxtFrozen(packet []byte, p *xapsdk.PreparedAction, slot byte) {
	c.t.Helper()
	o, err := txcore.DecodePSXTOffer(packet, c.network.Budget)
	compactOK(c.t, err)
	e, err := p.Envelope()
	compactOK(c.t, err)
	pair, _, err := txcore.DecodePSXT(e, c.network.Budget)
	compactOK(c.t, err)
	makerPart, err := pair.AuthorizationPart(txcore.PSXTMaker, c.network.Budget)
	compactOK(c.t, err)
	if len(pair.Inputs) != len(p.InputIDs()) || len(pair.Outputs) != len(p.SUTXOIDs()) {
		c.t.Fatal("final exchange is not one input/output list")
	}
	if p.Context().Chain != c.chain(slot) || !bytes.Equal(makerPart.Data, o.Maker.Data) || !bytes.Equal(makerPart.Authorization, o.Maker.Authorization) || !bytes.Equal(makerPart.Proof, o.Maker.Proof) {
		c.t.Fatal("A's frozen part was rewritten")
	}
}
func (c *compactLive) psxtRecover(slot byte, p *xapsdk.PreparedAction, page indexapi.CompactBlock, sub uint32, want []txcore.OutputWitness) []xapsdk.CompactCoin {
	c.t.Helper()
	if len(page.Actions) != 1 || page.Actions[0].TxID != indexapi.Hex(p.TxID()) {
		c.t.Fatal("recovery action mismatch")
	}
	got, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, c.chain(slot), page.Actions[0], c.network, c.keys[sub], false)
	compactOK(c.t, err)
	if len(got) != len(want) {
		c.t.Fatal("participant output count", len(got), len(want))
	}
	for i, n := range got {
		if n.SUTXO.SpendChain != want[i].SpendChain || len(n.SUTXO.Assets) != len(want[i].Assets) {
			c.t.Fatal("basket shape changed")
		}
		for j, a := range n.SUTXO.Assets {
			w := want[i].Assets[j]
			if a.Ref != w.Ref || a.Asset != w.Asset || a.Amount.Cmp(w.Amount) != 0 {
				c.t.Fatal("basket entry changed", sub, i, j)
			}
		}
		compactOK(c.t, n.SUTXO.CheckOwner(c.keys[sub].SpendSecret))
	}
	sent, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, c.chain(slot), page.Actions[0], c.network, c.keys[sub], true)
	compactOK(c.t, err)
	if len(sent) != len(got) {
		c.t.Fatal("outgoing recovery crossed participant groups")
	}
	for i, n := range sent {
		if n.ID != got[i].ID {
			c.t.Fatal("view/outgoing recovery mismatch")
		}
	}
	return got
}
func (c *compactLive) gasQuote(slot byte, a xapsdk.CompactCoin, gasRef asset.Ref, sell, price int64, expiry uint64) ([]byte, []txcore.OutputWitness) {
	c.t.Helper()
	c.waitHeads()
	xr := c.businessRef(a)
	outs := []txcore.OutputWitness{c.one(xr, new(big.Int).Sub(c.amount(a, xr), big.NewInt(sell)), slot, 3), c.one(gasRef, big.NewInt(price), slot, 3)}
	p := c.psxtProof(txcore.PSXTMaker, []int{1}, []int{1, 1})
	packet, err := c.xapLocker.CreatePSXT(c.ctx, c.client, xapsdk.PSXTOfferRequest{SellKey: c.assets[xr].Key, WantKey: c.network.Policy.AssetKey(), Chain: c.chain(slot), Sell: xr, Want: gasRef, SellAmount: big.NewInt(sell), WantAmount: big.NewInt(price), Expiry: expiry, Inputs: []xapsdk.CompactSpend{c.spend(a, 3)}, Outputs: outs, Sender: c.keys[3].SenderRecovery}, c.network, p.p, p.v)
	compactOK(c.t, err)
	c.assertXAPReservation(packet, true)
	return packet, outs
}
func (c *compactLive) gasComplete(slot byte, packet []byte, b []xapsdk.CompactCoin, sub uint32) (*xapsdk.PreparedAction, []txcore.OutputWitness) {
	c.t.Helper()
	if len(b) != 2 {
		c.t.Fatal("payment and fee Notes required")
	}
	maker := c.psxtProof(txcore.PSXTMaker, []int{1}, []int{1, 1})
	taker := c.psxtProof(txcore.PSXTTaker, []int{1, 1}, []int{1, 1, 1})
	review, err := c.client.ReviewPSXT(c.ctx, packet, indexapi.Query{}, c.network, maker.v)
	compactOK(c.t, err)
	o, err := txcore.DecodePSXTOffer(packet, c.network.Budget)
	compactOK(c.t, err)
	if review.Want.ID != indexapi.Hex(c.network.Policy.AssetKey()) || review.Sell.ID != indexapi.Hex(o.Terms.Sell.Record.Key) {
		c.t.Fatal("wrong Gas exchange identity")
	}
	fee := c.fee(envelope.Transfer, []int{1, 1, 1}, []int{1, 1, 1, 1, 1}, 0)
	outs := []txcore.OutputWitness{c.one(o.Terms.Sell.Ref, o.Terms.Sell.Amount, slot, sub), c.one(c.gasRef, new(big.Int).Sub(c.amount(b[0], c.gasRef), o.Terms.Want.Amount), slot, sub), c.one(c.gasRef, new(big.Int).Sub(c.amount(b[1], c.gasRef), fee), slot, sub)}
	request := xapsdk.PSXTCompleteRequest{ConfirmedOffer: review.Digest, Chain: c.chain(slot), Inputs: []xapsdk.CompactSpend{c.spend(b[0], sub), c.spend(b[1], sub)}, Outputs: outs, ExtraFee: new(big.Int), Sender: c.keys[sub].SenderRecovery}
	p, err := c.client.CompletePSXT(c.ctx, packet, request, c.network, taker.p, maker.v, taker.v)
	compactOK(c.t, err)
	c.psxtFrozen(packet, p, slot)
	return p, outs
}
func (c *compactLive) runPSXTAdditional() {
	t := c.t
	a, g := c.business[0], c.gasCoins[1]
	xr := c.businessRef(a)
	if a.SUTXO.SpendChain != 258 || g.SUTXO.SpendChain != 258 {
		t.Fatal("missing real SN outputs")
	}
	// g descends from the BTC h=186 cross-chain output consumed near the end
	// of runPSXT, so its inherited source lock lasts through BTC h+2D=198.
	c.mature(g)
	fee := c.fee(envelope.Transfer, []int{1, 1}, []int{1, 1, 1}, 0)
	move := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(a, 3), c.spend(g, 3)}, Outputs: []txcore.OutputWitness{
		c.one(xr, big.NewInt(300), 0, 3), c.one(xr, new(big.Int).Sub(c.amount(a, xr), big.NewInt(300)), 1, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(g, c.gasRef), fee), 1, 3),
	}})
	_, moved := c.post(1, move)
	a, g = moved[0], moved[2]
	sf := c.fee(envelope.Transfer, []int{1}, []int{1, 1}, 0)
	split := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(g, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(1000000), 0, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(g, c.gasRef), new(big.Int).Add(big.NewInt(1000000), sf)), 0, 4)}})
	_, bg := c.post(1, split)
	c.mature(a)
	for _, n := range bg {
		c.mature(n)
	}
	c.psxtFundBTC(4)
	packet, aouts := c.gasQuote(0, a, c.gasRef, 100, 200, c.tip(0)+100)
	c.keys[3].Clear()
	delete(c.keys, 3)
	complete, bouts := c.gasComplete(0, packet, bg, 4)
	if c.keys[3] != nil {
		t.Fatal("maker reappeared")
	}
	page := c.postPSXTHost(0, complete)
	c.keys[3] = compactHD(t, 3)
	aa := c.psxtRecover(0, complete, page, 3, aouts)
	bb := c.psxtRecover(0, complete, page, 4, bouts)
	c.assertSpent(2, complete.InputIDs(), true)
	c.assertXAPReservation(packet, false)
	c.psxtVerifyFee(0, complete, page)
	a, ag, bg := aa[0], aa[1], bb[1:]
	c.psxtReport["btc_gas_buy"] = map[string]any{"height": page.Height, "bytes": len(complete.Bytes()), "maker_gas_received": "200", "fee": c.feeForAction(complete).String()}
	t.Logf("PSXT_BTC_GAS_BUY_PASS height=%d A_receives_Gas=200 bytes=%d", page.Height, len(complete.Bytes()))
	c.psxtEthereumGasSell()
	c.psxtHost(4, false)
	c.psxtRejectedCases(a, ag, bg)
	t.Log("PSXT_EXTENDED_ACCEPTANCE_PASS: current NoteID protocol; BTC/ETH, Gas both sides, actual inclusion expiry/cancel/competition and restart")
}
func (c *compactLive) psxtEthereumGasSell() {
	t := c.t
	c.psxtHost(3, true)
	x, g := c.business[2], c.gasCoins[2]
	xr := c.businessRef(x)
	fee := c.fee(envelope.Transfer, []int{1, 1}, []int{1, 1, 1}, 0)
	send := c.prepare(xapsdk.CompactRequest{Chain: 514, Inputs: []xapsdk.CompactSpend{c.spend(x, 3), c.spend(g, 3)}, Outputs: []txcore.OutputWitness{c.one(xr, big.NewInt(1000), 2, 4), c.one(xr, new(big.Int).Sub(c.amount(x, xr), big.NewInt(1000)), 2, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(g, c.gasRef), fee), 2, 3)}})
	_, sent := c.post(2, send)
	bx, g := sent[0], sent[2]
	sf := c.fee(envelope.Transfer, []int{1}, []int{1, 1}, 0)
	split := c.prepare(xapsdk.CompactRequest{Chain: 514, Inputs: []xapsdk.CompactSpend{c.spend(g, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(1000), 2, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(g, c.gasRef), new(big.Int).Add(big.NewInt(1000), sf)), 2, 4)}})
	_, gasCoins := c.post(2, split)
	ag, bg := gasCoins[0], gasCoins[1]
	c.psxtHost(4, true)
	var faucets []string
	regtestRPC(t, c.eth, "eth_accounts", []any{}, false, &faucets)
	if len(faucets) != 1 {
		t.Fatal("faucet mismatch")
	}
	var funded string
	regtestRPC(t, c.eth, "eth_sendTransaction", []any{map[string]any{"from": faucets[0], "to": c.ethAddress, "value": "0xde0b6b3a7640000", "gas": "0x5208"}}, false, &funded)
	c.ethReceipt(funded)
	c.waitHeads()
	maker := c.psxtProof(txcore.PSXTMaker, []int{1}, []int{1, 1})
	taker := c.psxtProof(txcore.PSXTTaker, []int{1, 1}, []int{1, 1, 1})
	aouts := []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(800), 2, 3), c.one(xr, big.NewInt(100), 2, 3)}
	packet, err := c.client.CreatePSXT(c.ctx, xapsdk.PSXTOfferRequest{SellKey: c.network.Policy.AssetKey(), WantKey: c.assets[xr].Key, Chain: 514, Sell: c.gasRef, Want: xr, SellAmount: big.NewInt(200), WantAmount: big.NewInt(100), Expiry: c.tip(2) + 50, Inputs: []xapsdk.CompactSpend{c.spend(ag, 3)}, Outputs: aouts, Sender: c.keys[3].SenderRecovery}, c.network, maker.p, maker.v)
	compactOK(t, err)
	c.keys[3].Clear()
	delete(c.keys, 3)
	review, err := c.client.ReviewPSXT(c.ctx, packet, indexapi.Query{}, c.network, maker.v)
	compactOK(t, err)
	if review.Sell.ID != indexapi.Hex(c.network.Policy.AssetKey()) || review.SellAmount.Int64() != 200 || review.WantAmount.Int64() != 100 {
		t.Fatal("wrong Gas sell review")
	}
	wholeFee := c.fee(envelope.Transfer, []int{1, 1, 1}, []int{1, 1, 1, 1, 1}, 0)
	bouts := []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(200), 2, 4), c.one(xr, big.NewInt(900), 2, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(bg, c.gasRef), wholeFee), 2, 4)}
	request := xapsdk.PSXTCompleteRequest{ConfirmedOffer: review.Digest, Chain: 514, Inputs: []xapsdk.CompactSpend{c.spend(bx, 4), c.spend(bg, 4)}, Outputs: bouts, ExtraFee: new(big.Int), Sender: c.keys[4].SenderRecovery}
	bad := request
	bad.Outputs = append([]txcore.OutputWitness(nil), bouts...)
	bad.Outputs[2] = c.one(c.gasRef, new(big.Int).Add(bouts[2].Assets[0].Amount, big.NewInt(1)), 2, 4)
	if _, err = c.client.CompletePSXT(c.ctx, packet, bad, c.network, taker.p, maker.v, taker.v); err == nil {
		t.Fatal("Gas sell underpayment accepted")
	}
	p, err := c.client.CompletePSXT(c.ctx, packet, request, c.network, taker.p, maker.v, taker.v)
	compactOK(t, err)
	c.psxtFrozen(packet, p, 2)
	page := c.postPSXTHost(2, p)
	c.keys[3] = compactHD(t, 3)
	ac := c.psxtRecover(2, p, page, 3, aouts)
	bc := c.psxtRecover(2, p, page, 4, bouts)
	c.assertSpent(514, p.InputIDs(), true)
	selfFee := c.fee(envelope.Transfer, []int{1}, []int{1}, 0)
	use := c.prepare(xapsdk.CompactRequest{Chain: 514, Inputs: []xapsdk.CompactSpend{c.spend(bc[0], 4)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(big.NewInt(200), selfFee), 2, 4)}, Sender: c.keys[4].SenderRecovery})
	c.post(2, use)
	paid := c.prepare(xapsdk.CompactRequest{Chain: 514, Inputs: []xapsdk.CompactSpend{c.spend(ac[1], 3), c.spend(ac[0], 3)}, Outputs: []txcore.OutputWitness{c.one(xr, big.NewInt(50), 2, 4), c.one(xr, big.NewInt(50), 2, 3), c.one(c.gasRef, new(big.Int).Sub(big.NewInt(800), fee), 2, 3)}})
	c.post(2, paid)
	c.psxtVerifyFee(2, p, page)
	c.psxtReport["eth_gas_sell"] = map[string]any{"height": page.Height, "bytes": len(p.Bytes()), "maker_gas_sold": "200", "maker_payment": "100", "fee": wholeFee.String(), "both_respent": true}
	t.Logf("PSXT_ETH_GAS_SELL_PASS height=%d fee=%s bytes=%d both_recovered_and_respent", page.Height, wholeFee, len(p.Bytes()))
}

// Only fault injection bypasses the SDK, using a previously valid signed host
// transaction. Its native fee remains paid even when XAP rejects the action.
func (c *compactLive) psxtDelayedBTC(signed xapsdk.SignedCarrier) indexapi.CompactBlock {
	c.t.Helper()
	var id string
	regtestRPC(c.t, c.btc, "sendrawtransaction", []any{hex.EncodeToString(signed.Bytes())}, false, &id)
	if id != signed.HostTxID() {
		c.t.Fatal("signed carrier changed")
	}
	c.funding[0] = signed.Bytes()
	c.fundIndex[0] = 1
	c.mineBTC(id)
	return c.psxtReceipt(0, id, "rejected")
}
func (c *compactLive) psxtRejectedCases(a, ag xapsdk.CompactCoin, bg []xapsdk.CompactCoin) {
	t := c.t
	// These BTC outputs were created by the prior PSXT from SN-born Notes and
	// retain the source h+2D lock. Mature the actual outputs before deriving an
	// expiry height so these cases exercise expiry/cancel/competition, not a
	// missing maturity precondition.
	c.mature(a)
	c.mature(ag)
	for _, n := range bg {
		c.mature(n)
	}
	expiry := c.tip(0) + 1
	packet, _ := c.gasQuote(0, a, c.gasRef, 10, 20, expiry)
	p, _ := c.gasComplete(0, packet, bg, 4)
	signed := c.psxtSignBTC(p)
	c.advance(0, expiry)
	// Inclusion is allowed through Expiry; only a strictly later chain tip
	// makes the exported quote safe to stop reserving.
	c.assertXAPReservation(packet, true)
	maker := c.psxtProof(txcore.PSXTMaker, []int{1}, []int{1, 1})
	if _, err := c.client.ReviewPSXT(c.ctx, packet, indexapi.Query{}, c.network, maker.v); !errors.Is(err, txcore.ErrInvalid) {
		t.Fatal("expired offer not specifically rejected", err)
	}
	page := c.psxtDelayedBTC(signed)
	if len(page.Actions) != 0 {
		t.Fatal("expired action accepted")
	}
	c.assertSpent(2, p.InputIDs(), false)
	c.psxtAbsent(p)
	c.psxtNoFee(0, page)
	c.assertXAPReservation(packet, false)
	t.Logf("PSXT_EXPIRY_ONCHAIN_PASS expiry=%d included=%d", expiry, page.Height)
	packet, _ = c.gasQuote(0, a, c.gasRef, 10, 20, c.tip(0)+100)
	cancelled, _ := c.gasComplete(0, packet, bg, 4)
	oldSigned := c.psxtSignBTC(cancelled)
	c.psxtFundBTC(4)
	xr := c.businessRef(a)
	fee := c.fee(envelope.Transfer, []int{1, 1}, []int{1, 1, 1}, 0)
	cancel := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(a, 3), c.spend(ag, 3)}, Outputs: []txcore.OutputWitness{c.one(xr, big.NewInt(100), 0, 3), c.one(xr, new(big.Int).Sub(c.amount(a, xr), big.NewInt(100)), 0, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(ag, c.gasRef), fee), 0, 3)}})
	_, changed := c.post(0, cancel)
	a = changed[0]
	if _, err := c.client.ReviewPSXT(c.ctx, packet, indexapi.Query{}, c.network, maker.v); !errors.Is(err, xapsdk.ErrPersonalSpent) {
		t.Fatal("consumed maker input not specifically rejected", err)
	}
	page = c.psxtDelayedBTC(oldSigned)
	if len(page.Actions) != 0 {
		t.Fatal("cancelled exchange accepted")
	}
	c.assertSpent(2, cancelled.InputIDs()[:1], true)
	c.assertSpent(2, cancelled.InputIDs()[1:], false)
	c.psxtAbsent(cancelled)
	c.psxtNoFee(0, page)
	c.assertXAPReservation(packet, false)
	t.Logf("PSXT_CANCEL_ONCHAIN_PASS included=%d", page.Height)
	c.keys[6] = compactHD(t, 6)
	total := new(big.Int).Add(c.amount(bg[0], c.gasRef), c.amount(bg[1], c.gasRef))
	split := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(bg[0], 4), c.spend(bg[1], 4)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(total, new(big.Int).Add(big.NewInt(300), fee)), 0, 4), c.one(c.gasRef, big.NewInt(100), 0, 6), c.one(c.gasRef, big.NewInt(200), 0, 6)}, Sender: c.keys[4].SenderRecovery})
	_, funded := c.post(0, split)
	other := funded[1:]
	sf := c.fee(envelope.Transfer, []int{1}, []int{1, 1}, 0)
	divide := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(funded[0], 4)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(1000), 0, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(funded[0], c.gasRef), new(big.Int).Add(big.NewInt(1000), sf)), 0, 4)}, Sender: c.keys[4].SenderRecovery})
	_, bg = c.post(0, divide)
	c.psxtFundBTC(4)
	hostB, indexB := bytes.Clone(c.funding[0]), c.fundIndex[0]
	c.psxtFundBTC(6)
	hostC, indexC := bytes.Clone(c.funding[0]), c.fundIndex[0]
	packet, aouts := c.gasQuote(0, a, c.gasRef, 10, 20, c.tip(0)+100)
	c.keys[3].Clear()
	delete(c.keys, 3)
	winner, wouts := c.gasComplete(0, packet, bg, 4)
	loser, _ := c.gasComplete(0, packet, other, 6)
	c.psxtHost(4, false)
	c.funding[0], c.fundIndex[0] = hostB, indexB
	winSigned := c.psxtSignBTC(winner)
	c.psxtHost(6, false)
	c.funding[0], c.fundIndex[0] = hostC, indexC
	loseSigned := c.psxtSignBTC(loser)
	for _, r := range []struct {
		p *xapsdk.PreparedAction
		s xapsdk.SignedCarrier
	}{{winner, winSigned}, {loser, loseSigned}} {
		result, err := c.client.BroadcastSigned(c.ctx, r.p, r.s)
		compactOK(t, err)
		if result.Result != "submitted" {
			t.Fatal("competing carrier not submitted", result)
		}
	}
	hash := c.mineBTC(winSigned.HostTxID(), loseSigned.HostTxID())
	won := c.psxtReceipt(0, winSigned.HostTxID(), "accepted")
	lost := c.psxtReceipt(0, loseSigned.HostTxID(), "rejected")
	if won.BlockHash != lost.BlockHash || won.BlockHash != hash {
		t.Fatal("competition not in same real block")
	}
	c.psxtAccepted(0, winner, won, winSigned.HostTxID())
	c.assertSpent(2, winner.InputIDs(), true)
	c.assertXAPReservation(packet, false)
	c.assertSpent(2, loser.InputIDs()[1:], false)
	c.psxtAbsent(loser)
	c.keys[3] = compactHD(t, 3)
	c.psxtRecover(0, winner, won, 3, aouts)
	c.psxtRecover(0, winner, won, 4, wouts)
	c.funding[0] = winSigned.Bytes()
	c.fundIndex[0] = 1
	c.psxtVerifyFee(0, winner, won)
	c.psxtHost(4, false)
	c.advance(1, c.tip(1)+2)
	c.psxtHost(4, true)
	c.advance(2, c.tip(2)+128)
	c.stop()
	c.start()
	c.assertSpent(2, winner.InputIDs(), true)
	c.assertSpent(2, loser.InputIDs()[1:], false)
	c.psxtAbsent(loser)
	c.psxtFundBTC(6)
	rf := c.fee(envelope.Transfer, []int{1}, []int{1}, 0)
	reuse := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(other[0], 6)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(big.NewInt(100), rf), 0, 6)}, Sender: c.keys[6].SenderRecovery})
	c.post(0, reuse)
	c.psxtReport["expiry_cancel_competition"] = map[string]any{"expiry_rejected_after_inclusion": true, "cancel_rejected_after_inclusion": true, "competition_height": won.Height, "winner": winSigned.HostTxID(), "loser": loseSigned.HostTxID(), "same_block": true, "only_one_fee": c.feeForAction(winner).String(), "restart_verified": true, "loser_input_respent": true}
	t.Logf("PSXT_COMPETITION_ONCHAIN_PASS height=%d only winner consumed; loser re-spent after restart", won.Height)
	c.runStableDeepReorg(winner, won, packet, bg, hostB, indexB)
}
