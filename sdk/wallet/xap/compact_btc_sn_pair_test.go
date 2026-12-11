//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"slices"

	btcwire "github.com/btcsuite/btcd/wire"
	assetcommon "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type btcSNPair struct {
	source                       txcore.BTCMixedTransparentSource
	birth                        indexapi.TransactionBlock
	anchor                       *snwire.NativeXAPFrame
	reg, spend, departure, child ethSNBlock
	departureFull                []byte
	ethSpend                     etLocalTAction
}

// The receiver resolves both outpoints using the signed Bitcoin original and
// the actual SatoshiNet registration. Reuse this check on every replay.
func (p *btcSNPair) check(c *compactLive, q indexapi.Query) bool {
	c.t.Helper()
	s := p.source
	source, err := c.client.TransactionStatus(c.ctx, s.Context.Chain, s.HostTxID.String())
	if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
		return false
	}
	compactOK(c.t, err)
	if source.View == nil || !source.View.Equal(*q.ExpectedView) {
		return false
	}
	ids := []string{s.Outputs[0].ID.String(), s.Outputs[1].ID.String(), s.Outputs[2].ID.String()}
	if source.XAPState != "accepted" || source.Block == nil || *source.Block != p.birth || len(source.Actions) != 1 ||
		source.Actions[0].Index != 3 || !slices.Equal(source.Actions[0].SUTXOIDs, ids) || source.Actions[0].TxID != s.TxID.String() ||
		!bytes.Equal(source.Actions[0].Base, s.Base) || !bytes.Equal(source.Actions[0].Envelope, s.Payload) {
		c.t.Fatalf("two-payment Bitcoin source differs at H: %s %v", source.XAPState, source.Block)
	}
	page, ok := nativeTD3Page(c, q, s.Context.Chain, p.birth.Height, p.birth.Hash)
	if !ok || !nativeTD3Input(c, q, []string{s.Inputs[0].String(), ids[0]}, []bool{true, false}) {
		return false
	}
	if page.TotalFee != s.Fee.String() || page.Fee != nil || len(page.Actions) != 1 || page.Actions[0].TxID != s.TxID.String() {
		c.t.Fatal("Bitcoin source debit and fee do not match the approved payment")
	}
	for _, block := range []ethSNBlock{p.reg, p.spend, p.departure} {
		if block.height == 0 {
			continue
		}
		page, ok := nativeTD3Page(c, q, c.chain(1), block.height, block.hash.String())
		if !ok {
			return false
		}
		if page.Fee != nil || page.TotalFee != "0" || len(page.Actions) != 0 {
			c.t.Fatal("native BTC registration or spend charged a second protocol fee")
		}
		origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: block.txid.String()})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if origin.HostTxID != block.txid.String() || origin.Chain != c.chain(1) || origin.Block.Height != block.height || origin.Block.Hash != block.hash.String() {
			c.t.Fatal("recipient found the wrong registration or successor block")
		}
	}
	btcTip, btcOK := q.ExpectedView.Tip(s.Context.Chain)
	snTip, snOK := q.ExpectedView.Tip(c.chain(1))
	if !btcOK || !snOK {
		c.t.Fatal("wallet view is missing a payment chain")
	}
	mature := p.reg.height != 0 && btcTip.Height >= int64(p.birth.Height)+6 && snTip.Height >= int64(p.reg.height)+1
	for ordinal, recipient := range s.Outputs[1:] {
		id := snwire.OutPoint{Hash: p.anchor.TxID(), Index: uint32(ordinal)}
		out, err := c.client.AnchorOutput(c.ctx, q, s.Context.Chain, s.HostTxID.String(), id)
		if errors.Is(err, indexapi.ErrChanged) {
			return false
		}
		var expected error
		switch {
		case p.reg.height == 0:
			expected = indexapi.ErrNotFound
		case !mature:
			expected = indexapi.ErrNotReady
		case ordinal == 1 && p.spend.height != 0:
			expected = xapsdk.ErrPersonalSpent
		}
		if !errors.Is(err, expected) || expected != nil && out != nil {
			c.t.Fatalf("recipient %d: output=%v error=%v want=%v", ordinal, out, err, expected)
		}
		if expected == nil && (out == nil || out.Value != 0 || out.SAssets != nil || !bytes.Equal(out.PkScript, recipient.Descriptor.PublicCondition) ||
			len(out.Assets) != 1 || out.Assets[0].Name != (snwire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: "gas"}) ||
			out.Assets[0].Amount.Precision != int(c.network.Policy.Precision()) || out.Assets[0].Amount.Value.Cmp(recipient.Descriptor.PublicAssets[0].Amount) != 0) {
			c.t.Fatalf("Bitcoin recipient %d received different lock or GAS", ordinal)
		}
	}
	if p.ethSpend.host != "" {
		status, err := c.client.TransactionStatus(c.ctx, c.chain(2), p.ethSpend.host)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if status.View == nil || !status.View.Equal(*q.ExpectedView) {
			return false
		}
		if status.XAPState == "rejected" || status.XAPState == "mixed" {
			c.t.Fatalf("confirmed Ethereum spend of the native departure was rejected: %+v", status.Actions)
		}
		if status.XAPState != "accepted" {
			return false // cold replay has reached the host tip, but has not installed this action
		}
		if !nativeTD3InputOnChain(c, q, c.chain(1), []string{(envelope.OutPoint{Hash: envelope.TxID(p.spend.txid)}).String()}, []bool{true}) ||
			!nativeTD3InputOnChain(c, q, c.chain(2), []string{p.ethSpend.inputs[0].String(), p.ethSpend.out.id.String()}, []bool{true, false}) {
			return false
		}
	}
	if len(p.departureFull) != 0 {
		id := snwire.OutPoint{Hash: p.departure.txid}
		out, err := c.client.ETHDeAnchorOutput(c.ctx, q, c.chain(2), id, p.departureFull)
		if errors.Is(err, indexapi.ErrChanged) {
			return false
		}
		switch {
		case p.child.height == 0:
			if !errors.Is(err, indexapi.ErrNotReady) || out != nil {
				c.t.Fatal("ETH recipient selected the departure before its SatoshiNet child")
			}
		case p.ethSpend.host != "":
			if !errors.Is(err, xapsdk.ErrPersonalSpent) || out != nil {
				c.t.Fatal("ETH recipient selected the already spent SatoshiNet departure")
			}
		default:
			compactOK(c.t, err)
			if out == nil || len(out.Assets) != 1 {
				c.t.Fatal("mature native departure is missing its GAS basket")
			}
		}
	}
	return true
}

func (x *ethSNStock) payBTCPair(seed ethSNSeed, parent ethSNBlock) btcSNPair {
	c := x.owner
	c.t.Helper()
	base, _, input := c.etFundedBase(seed.direct)
	// Two ordinary BTC payments put the carrier at H:3. The second foreign
	// logical payout is P:2 and must be received and spent as R:1.
	base.TxOut[0].Value -= 2000
	for _, account := range []uint32{9, 10} {
		lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(account))
		compactOK(c.t, err)
		base.AddTxOut(btcwire.NewTxOut(1000, lock))
	}
	funding := []xapsdk.BitcoinFeeInput{seed.direct}
	q := c.etQuery()
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, q, c.network, base, funding, []envelope.OutPoint{input}, c.signer)
	compactOK(c.t, err)
	btc, sn := c.chain(0), c.chain(1)
	locks := [][]byte{base.TxOut[0].PkScript}
	for _, account := range []uint32{7, 8} {
		lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(account))
		compactOK(c.t, err)
		locks = append(locks, lock)
	}
	fee := c.etFixtureGas(425) // 1 T input, 3 T outputs and two foreign outputs
	units := []*big.Int{new(big.Int).Sub(facts.Previous[0].Output.PublicAssets[0].Amount, fee), c.etFixtureGas(125), c.etFixtureGas(250)}
	units[0].Sub(units[0], units[1]).Sub(units[0], units[2])
	body := txcore.TieredTransfer{Context: c.network.Policy.Instance(), Inputs: []envelope.TxIn{{PreviousOutPoint: input, Sequence: base.TxIn[0].Sequence}}, Fee: fee, ExtraFee: new(big.Int)}
	for i, chain := range []uint32{btc, sn, sn} {
		body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: chain, PublicCondition: locks[i],
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: units[i]}}})
	}
	host, s, err := c.client.SignBitcoinGasExport(c.ctx, q, c.network, c.signer, base, body, []uint64{1, 0, 0}, funding, compactETFeeSat)
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, host.Serialize(&raw))
	c.etBroadcast(btc, raw.Bytes(), host.TxHash().String())
	b := c.mineBTC(host.TxHash().String())
	e, actual := nativeMBTCBlock(c, seed.btc.Genesis, c.tip(0), b)
	if len(actual) != 2 || len(actual[1].TxOut) != 4 || actual[1].WitnessHash() != host.WitnessHash() || !bytes.Equal(c.etRawBitcoin(s.HostTxID.String()), raw.Bytes()) ||
		len(s.Outputs) != 3 || len(s.Inputs) != 1 || s.Inputs[0] != input || s.Fee.Cmp(fee) != 0 {
		c.t.Fatal("Bitcoin export differs from signed H/W")
	}
	for i, out := range s.Outputs {
		id := envelope.OutPoint{Hash: s.TxID, Index: uint32(i)}
		if i == 0 {
			id.Hash = s.HostTxID
		}
		if out.ID != id || out.Physical != (i == 0) || !bytes.Equal(out.Descriptor.PublicCondition, locks[i]) ||
			len(out.Descriptor.PublicAssets) != 1 || out.Descriptor.PublicAssets[0].Amount.Cmp(units[i]) != 0 {
			c.t.Fatalf("wrong BTC source output at ordinal %d", i)
		}
	}
	frame, err := xapsdk.BitcoinSatoshiNetAnchor(s, c.network.Budget.Bytes)
	compactOK(c.t, err)
	p := btcSNPair{source: s, birth: indexapi.TransactionBlock{Hash: e.Hash, Height: e.Height}, anchor: frame}
	wait := func(block ethSNBlock) indexapi.Query {
		btcTip, ethTip := etD3Head(c, 0), etD3Head(c, 2)
		for _, side := range []*compactLive{x.coreIndex, c} {
			q = etD3Wait(side, btcTip, ethTip, block.height, block.hash, func(q indexapi.Query) bool { return p.check(side, q) })
		}
		return q
	}
	wait(parent)
	p.reg = x.member(int(parent.height+1), parent.hash, frame.TxID(), frame.FullBytes())
	wait(p.reg)
	c.etBTCDepth()
	wait(p.reg) // H+6 without a child of R
	child := x.plain(int(p.reg.height+1), p.reg.hash)
	q = wait(child)
	id := snwire.OutPoint{Hash: frame.TxID(), Index: 1}
	prev, err := c.client.AnchorOutput(c.ctx, q, btc, s.HostTxID.String(), id)
	compactOK(c.t, err)
	basket := prev.Assets.Clone()
	gasFee := c.etFixtureGas(15) // one T input and one T output, all paid in GAS
	basket[0].Amount.Value = new(big.Int).Sub(basket[0].Amount.Value, gasFee)
	dep := facts.TermsView.NativeDeployments["gas"]
	gas := snscript.NativeXAPRegisteredAsset{Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: dep.HostTxID}, Precision: c.network.Policy.Precision()}
	prevouts := map[snwire.OutPoint]snscript.NativeXAPPrevout{id: {Output: prev, Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{prev.Assets[0].Name: gas}}}
	ctx := snwire.NativeXAPContext{Universe: s.Context.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	approved, err := xapsdk.PrepareNativeTransfer(ctx, child.height+1, []*snwire.TxIn{snwire.NewTxIn(&id, nil, nil)}, []*snwire.TxOut{snwire.NewTxOut(0, basket, locks[1])}, prevouts, &gas, gasFee, new(big.Int), 0, limit)
	compactOK(c.t, err)
	recipient, err := xapsdk.NewHostWallet(c.root, 8)
	compactOK(c.t, err)
	full, err := recipient.SignNativeXAPTransparent(approved, ctx, prevouts, snscript.SigHashDefault, limit)
	compactOK(c.t, err)
	tx, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	height, tip := x.tip()
	c.etBroadcast(sn, full.FullBytes(), full.TxID().String())
	p.spend = x.mine(tx, height, tip)
	for _, n := range []*nativeMNode{x.boot, x.core} {
		_, msg, _ := nativeMSNBlock(c.t, n, int(p.spend.height), p.spend.hash.String())
		c.checkNativeFeePayout(msg, int32(p.spend.height), 0, gasFee)
		paid := msg.Transactions[p.spend.index].TxOut[0]
		if !paid.Assets.Equal(basket) || !bytes.Equal(paid.PkScript, locks[1]) {
			c.t.Fatal("wrong final Bitcoin-origin recipient payment")
		}
		ethSNCheckRAt(c, n, id.Hash, 0, true)
		ethSNCheckRAt(c, n, id.Hash, 1, false)
		ethSNCheckRAt(c, n, full.TxID(), 0, true)
	}
	q = wait(p.spend)
	// Use the successor of R:1. R:0 remains independently spendable
	// throughout this round trip and both cold replays.
	snOwner := snwire.OutPoint{Hash: full.TxID(), Index: 0}
	payment := tx.TxOut[0]
	target, next := etD3Actor(c, 3), etD3Actor(c, 4)
	condition, err := txcore.EncodeEthereumEOACondition(c.chain(2), [20]byte(target.addr))
	compactOK(c.t, err)
	route, err := xwire.EncodeXAPDescendD3(c.chain(2), condition)
	compactOK(c.t, err)
	baseD3, err := xapsdk.PrepareNativeDeAnchor(ctx, snOwner, payment, route, limit)
	compactOK(c.t, err)
	snWallet, err := xapsdk.NewHostWallet(c.root, 7)
	compactOK(c.t, err)
	prior := snscript.NativeXAPPrevout{Output: payment, Assets: prevouts[id].Assets}
	outbound, err := snWallet.SignNativeXAPTransparent(baseD3, ctx, map[snwire.OutPoint]snscript.NativeXAPPrevout{snOwner: prior}, snscript.SigHashDefault, limit)
	compactOK(c.t, err)
	origin := envelope.OutPoint{Hash: envelope.TxID(outbound.TxID()), Index: 0}
	exportTx, _, err := snwire.ParseNativeXAPTransparentFull(outbound.FullBytes(), ctx, snwire.TxVersion, limit)
	compactOK(c.t, err)
	if exportTx.TxHash() == exportTx.WitnessHash() || exportTx.TxHash() != outbound.TxID() {
		c.t.Fatal("SatoshiNet departure must carry the receiver's signature")
	}
	height, tip = x.tip()
	c.etBroadcast(sn, outbound.FullBytes(), outbound.TxID().String())
	p.departure = x.mine(exportTx, height, tip)
	for _, n := range []*nativeMNode{x.boot, x.core} {
		_, blk, _ := nativeMSNBlock(c.t, n, int(p.departure.height), p.departure.hash.String())
		var original bytes.Buffer
		compactOK(c.t, blk.Transactions[p.departure.index].Serialize(&original))
		if !bytes.Equal(original.Bytes(), outbound.FullBytes()) {
			c.t.Fatal("confirmed native departure differs from the signed transaction")
		}
		p.departureFull = original.Bytes()
		c.checkNativeFeePayout(blk, int32(p.departure.height), 0, new(big.Int))
		ethSNCheckRAt(c, n, snOwner.Hash, snOwner.Index, false)
		ethSNCheckRAt(c, n, outbound.TxID(), 0, false)
		ethSNCheckRAt(c, n, frame.TxID(), 0, true)
	}
	wait(p.departure)
	p.child = x.plain(int(p.departure.height+1), p.departure.hash)
	q = wait(p.child)
	terms := etD3GasView(c, q, c.chain(2), seed.gas, c.network.Policy.Precision())
	received, err := c.client.ETHDeAnchorOutput(c.ctx, q, c.chain(2), snwire.OutPoint{Hash: p.departure.txid}, p.departureFull)
	compactOK(c.t, err)
	ethLock, ok := snscript.NativeETHExportLock(ctx.ExecChain[1], received)
	if !ok || !bytes.Equal(ethLock, condition) || !received.Assets.Equal(payment.Assets) {
		c.t.Fatal("ETH recipient recovered different assets or a different EOA from the confirmed departure")
	}
	claim := etD3Want{id: origin, child: p.child.hash, gas: dep, precision: gas.Precision,
		amount: new(big.Int).Set(received.Assets[0].Amount.Value), condition: ethLock}
	p.ethSpend = etD3First(c, q, terms, claim, target, next)
	wait(p.child)
	c.readETLocalT(p.ethSpend, seed.gas)
	return p
}
