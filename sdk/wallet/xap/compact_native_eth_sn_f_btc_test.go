//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// publishBTCFullMove puts the already proven private spend in a real Bitcoin
// host. The sole Bitcoin vin pays sats, independently of the virtual XAP input.
func (x *ethSNStock) publishBTCFullMove(data []byte, target uint32) (
	ethSNFullHostStage, txcore.FullNativePrevious, ethSNFullRegStage, ethSNBlock) {
	c := x.owner
	c.t.Helper()
	ctx, budget := c.network.Policy.Instance(), c.network.Budget.Bytes
	btc, eth := c.chain(0), c.chain(2)
	e, err := envelope.Decode(data, budget)
	compactOK(c.t, err)
	body, err := txcore.DecodeTieredTransfer(e.Data, budget)
	compactOK(c.t, err)
	if body.Context != ctx || ctx.Chain != btc || (target != btc && target != eth) ||
		len(body.Inputs) != 1 || len(body.Outputs) != 1 || body.Outputs[0].SpendChain != target || body.Fee == nil {
		c.t.Fatal("Bitcoin F payment requires one exact authorized input and one routed output")
	}
	wantFee := c.etFixtureGas(etFullMove.shape().fee)
	if target == eth {
		wantFee = c.etFixtureGas(350)
	}
	if body.Fee.Cmp(wantFee) != 0 {
		c.t.Fatal("Bitcoin F payment uses an unexpected actual fee", body.Fee, wantFee)
	}
	packed, err := txcore.PackBTCFullMove(data, budget)
	compactOK(c.t, err)
	input := body.Inputs[0].PreviousOutPoint
	genesis := btcparams.RegressionNetParams.GenesisHash.String()
	coin := nativeTD3Fund(c, genesis, false)[0]
	var source bytes.Buffer
	compactOK(c.t, coin.tx.Serialize(&source))
	base, prev, funding := c.etFundedBase(xapsdk.BitcoinFeeInput{PreviousTransaction: source.Bytes(), OutputIndex: coin.id.Index})
	if funding != coin.id || funding == input || base.TxOut[0].Value+compactETFeeSat != coin.out().Value {
		c.t.Fatal("Bitcoin F payment must use actual sats funding separately from its private XAP input")
	}
	carrier := uint32(len(base.TxOut))
	script, err := btcscript.NewScriptBuilder().AddOp(btcscript.OP_RETURN).AddFullData(packed).Script()
	compactOK(c.t, err)
	base.AddTxOut(btcwire.NewTxOut(0, script))
	btcWallet, err := xapsdk.NewHostWallet(c.root, nativeTD3Sub)
	compactOK(c.t, err)
	// The owned fee signer helper also executes the actual Taproot script.
	signed := (&compactLive{t: c.t, signer: btcWallet}).signETFunder(base, prev, funding)
	h, w := signed.TxHash(), signed.WitnessHash()
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	if !nativeTD3InputOnChain(c, c.etQuery(), btc, []string{input.String()}, []bool{false}) {
		c.t.Fatal("Bitcoin F predecessor changed before broadcast")
	}
	c.etBroadcast(btc, raw.Bytes(), h.String())
	blockHash := c.mineBTC(h.String())
	height := c.tip(0)
	_, txs := nativeMBTCBlock(c, genesis, height, blockHash)
	var mined *btcwire.MsgTx
	var slot uint32
	for i, tx := range txs {
		if tx.TxHash() == h {
			if i == 0 || mined != nil || tx.WitnessHash() != w {
				c.t.Fatal("Bitcoin F inclusion changed the original witnessed transaction or slot")
			}
			mined, slot = tx, uint32(i)
		}
	}
	if mined == nil {
		c.t.Fatal("Bitcoin F signed transaction is missing from the canonical block")
	}
	var included bytes.Buffer
	compactOK(c.t, mined.Serialize(&included))
	if !bytes.Equal(raw.Bytes(), included.Bytes()) {
		c.t.Fatal("Bitcoin F signed bytes differ from the original block transaction")
	}
	mixed, err := txcore.ReadBTCFullMove(mined, carrier, ctx, h, w, c.network.Slots, budget)
	compactOK(c.t, err)
	out, ok := mixed.FullMoveOutput()
	if !ok || out.Physical || out.ID != (envelope.OutPoint{Hash: mixed.TxID()}) || out.ID.Hash == h ||
		out.Descriptor.SpendChain != target || out.Descriptor.Commitment != body.Outputs[0].Commitment ||
		!bytes.Equal(mixed.Payload(), packed) || !bytes.Equal(mixed.ProofCarrier(), data) {
		c.t.Fatal("Bitcoin F carrier did not reconstruct the exact authorized virtual P:0 and proof bytes")
	}
	block := indexapi.TransactionBlock{Height: height, Hash: blockHash}
	stage := ethSNFullHostStage{chain: btc, host: h.String(), txid: mixed.TxID().String(), block: block,
		fee: body.Fee, input: input, inputChain: btc, output: out.ID, raw: raw.Bytes(), data: packed, base: mixed.Base(),
		target: target, carrier: carrier, slot: slot}
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		q := side.etQuery()
		page, ok := nativeTD3Page(side, q, btc, height, blockHash)
		if !ok || page.Fee != nil || page.TotalFee != body.Fee.String() || len(page.Actions) != 1 ||
			page.Actions[0].TxID != stage.txid || !bytes.Equal(page.Actions[0].Base, stage.base) ||
			!bytes.Equal(page.Actions[0].Envelope, packed) ||
			!nativeTD3InputOnChain(side, q, btc, []string{input.String()}, []bool{true}) {
			c.t.Fatal("Bitcoin F must consume the prior and collect its only protocol fee in H before a registration")
		}
	}
	var registration ethSNFullRegStage
	var child ethSNBlock
	if target == eth {
		registration, child = x.registerBTCFullMove(signed, carrier, stage, slot)
	}
	var accepted indexapi.PublicationResponse
	for _, side := range []*compactLive{c, x.coreIndex} {
		q := side.etQuery()
		accepted, err = checkBTCFullReceipts(side, q, stage, registration)
		compactOK(c.t, err)
		if !nativeTD3InputOnChain(side, q, target, []string{stage.output.String()}, []bool{false}) {
			c.t.Fatal("new Bitcoin F successor must remain unspent until its recipient pays")
		}
	}
	return stage, txcore.FullNativePrevious{ID: out.ID, Birth: ctx, HostTxID: h.String(), Carrier: accepted.Envelope,
		Base: accepted.Base, Slots: c.network.Slots}, registration, child
}

func checkBTCFullReceipts(c *compactLive, q indexapi.Query, stage ethSNFullHostStage,
	registration ethSNFullRegStage) (indexapi.PublicationResponse, error) {
	c.t.Helper()
	var zero indexapi.PublicationResponse
	r, err := c.client.TransactionStatus(c.ctx, stage.chain, stage.host)
	if err != nil {
		return zero, err
	}
	if r.HostState != "mined" || r.XAPState != "accepted" || len(r.Actions) != 1 || r.Actions[0].State != "accepted" {
		return zero, fmt.Errorf("Bitcoin F host %s has ledger outcome %s/%s", stage.host, r.HostState, r.XAPState)
	}
	if q.ExpectedView == nil || r.View == nil || !r.View.Equal(*q.ExpectedView) {
		return zero, indexapi.ErrChanged
	}
	pos, err := sutxo.BirthPosition(stage.block.Height, uint64(stage.slot))
	if err != nil {
		return zero, err
	}
	ids := []string{stage.output.String()}
	a := r.Actions[0]
	if r.Block == nil || *r.Block != stage.block || a.Index != stage.carrier || a.TxID != stage.txid ||
		!bytes.Equal(a.Base, stage.base) || !bytes.Equal(a.Envelope, stage.data) || !slices.Equal(a.SUTXOIDs, ids) {
		return zero, fmt.Errorf("Bitcoin F status for %s changed the original position, carrier or P:0", stage.host)
	}
	foreign := stage.target == c.chain(2)
	accepted, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q,
		SUTXOID: ids[0], RequireBTCImport: foreign})
	if err != nil {
		return zero, err
	}
	if !accepted.Current || accepted.System || !accepted.View.Equal(*q.ExpectedView) || accepted.Chain != stage.chain ||
		accepted.HostTxID != stage.host || accepted.Block != stage.block || accepted.Position != strconv.FormatUint(pos, 10) ||
		accepted.Output != 0 || accepted.SUTXOID != ids[0] || accepted.TxID != stage.txid ||
		!bytes.Equal(accepted.Base, stage.base) || !bytes.Equal(accepted.Envelope, stage.data) ||
		!slices.Equal(accepted.Inputs, []string{stage.input.String()}) || !slices.Equal(accepted.SUTXOIDs, ids) {
		return zero, fmt.Errorf("wallet did not recover the same accepted Bitcoin F predecessor %s", ids[0])
	}
	if foreign {
		if accepted.Registration == nil || accepted.Registration.Height != registration.block.height ||
			accepted.Registration.Hash != registration.block.hash.String() {
			return zero, fmt.Errorf("wallet's mature Bitcoin F predecessor %s lacks its actual SatoshiNet registration", ids[0])
		}
	} else if accepted.Registration != nil {
		return zero, fmt.Errorf("ordinary local Bitcoin F payment %s unexpectedly reported a registration", ids[0])
	}
	return accepted, nil
}

func (x *ethSNStock) registerBTCFullMove(signed *btcwire.MsgTx, carrier uint32, stage ethSNFullHostStage,
	slot uint32) (ethSNFullRegStage, ethSNBlock) {
	c := x.owner
	c.t.Helper()
	checkImmature := func() {
		for _, side := range []*compactLive{c, x.coreIndex} {
			side.waitHeads()
			side.boundaryWait(func() bool {
				q := side.etQuery()
				_, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q,
					SUTXOID: stage.output.String(), RequireBTCImport: true})
				if errors.Is(err, indexapi.ErrChanged) {
					return false
				}
				if errors.Is(err, indexapi.ErrNotReady) {
					return true
				}
				compactOK(side.t, err)
				side.t.Fatal("Bitcoin F export became usable before both H+6 and R+1")
				return false
			})
		}
	}
	checkImmature()
	c.etBTCDepth()
	if c.tip(0) != stage.block.Height+compactETBTCDepth {
		c.t.Fatal("Bitcoin F export did not reach the actual H+6 boundary")
	}
	checkImmature() // mature Bitcoin source by itself gives no ETH custody
	instance := c.network.Policy.Instance()
	reg, err := xapsdk.BitcoinFullETHRegistration(instance, signed, carrier, c.network.Slots, c.network.Budget.Bytes)
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, reg.Serialize(&raw))
	before, parent := x.tip()
	r := x.member(before+1, parent, reg.TxHash(), raw.Bytes())
	checkImmature() // the registration has no direct confirming child yet
	child := x.plain(int(r.height+1), r.hash)
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		got := side.etRegistration(stage.host)
		row := got.Registration
		if got.TipHeight != int32(child.height) || got.TipHash != child.hash.String() || row == nil ||
			row.Universe != indexapi.Hex(instance.Universe) || uint32(row.OriginChain) != stage.chain ||
			row.OriginHostTxID != stage.host || row.OriginWTxID != signed.WitnessHash().String() ||
			row.OriginBlockHash != stage.block.Hash || uint64(row.OriginHeight) != stage.block.Height || row.OriginTxIndex != slot ||
			row.XAPTxID != stage.txid || row.XAPVout != 0 || uint32(row.DestinationChain) != c.chain(2) || row.PayScript != "" ||
			row.RegistrationTxID != r.txid.String() || row.RegistrationWTxID != reg.WitnessHash().String() || row.RegistrationTxIndex != r.index ||
			row.RegistrationHeight != int32(r.height) || row.RegistrationBlockHash != r.hash.String() ||
			row.ConfirmationBlockHash != child.hash.String() {
			c.t.Fatal("combined registration lost the real H/W, virtual P:0 or exact R/child positions")
		}
		var out *any
		regtestRPC(c.t, side.sn, "gettxout", []any{r.txid.String(), 0, false}, false, &out)
		page, ok := nativeTD3Page(side, side.etQuery(), c.chain(1), r.height, r.hash.String())
		if out != nil || !ok || page.Fee != nil || page.TotalFee != "0" || len(page.Actions) != 0 {
			c.t.Fatal("combined registration created an intermediate SatoshiNet balance or another protocol fee")
		}
	}
	return ethSNFullRegStage{id: r.txid.String(), block: r}, child
}

func (r *ethSNFullResult) reorgBTCSource(c *compactLive, genesis string, reopen func()) map[string]any {
	c.t.Helper()
	c.t.Log("XAP lifecycle F: replace the stable BTC source and reopen while its virtual input is held")
	btc, eth := c.chain(0), c.chain(2)
	index := slices.IndexFunc(r.hostStages, func(h ethSNFullHostStage) bool { return h.chain == btc && h.target == eth })
	if index < 0 {
		c.t.Fatal("the F reorg needs the actual BTC→ETH source")
	}
	h := r.hostStages[index]
	nextIndex := slices.IndexFunc(r.hostStages, func(e ethSNFullHostStage) bool { return e.chain == eth && e.input == h.output })
	if nextIndex < 0 || h.inputChain != btc {
		c.t.Fatal("the F reorg needs the exact virtual BTC input and its actual Ethereum successor")
	}
	next := r.hostStages[nextIndex]
	var signed btcwire.MsgTx
	buf := bytes.NewReader(h.raw)
	compactOK(c.t, signed.Deserialize(buf))
	if buf.Len() != 0 || signed.TxHash().String() != h.host || len(signed.TxIn) != 1 ||
		signed.TxIn[0].PreviousOutPoint == h.input || !bytes.Equal(c.etRawBitcoin(h.host), h.raw) {
		c.t.Fatal("the F source must bind a distinct virtual input and a real sats vin")
	}
	witness := signed.WitnessHash().String()
	c.requireStable(btc, h.block.Height)
	receipt := c.etRegistration(h.host)
	reg := receipt.Registration
	if reg == nil || reg.OriginBlockHash != h.block.Hash || reg.OriginWTxID != witness ||
		reg.XAPTxID != h.output.Hash.String() || reg.XAPVout != h.output.Index ||
		reg.ConfirmationBlockHash != r.spent.hash.String() {
		c.t.Fatal("the F reorg requires the same committed H/W/P and direct R+1")
	}
	checkReceipt := func() {
		got := c.etRegistration(h.host)
		if got.Registration == nil || *got.Registration != *reg || got.TipHash != receipt.TipHash {
			c.t.Fatal("changing the BTC source moved the original F registration or its confirming child")
		}
	}
	oldTip, replacement := c.replaceBTCSource(h.block, h.host, h.raw, func() {
		c.boundaryWait(func() bool {
			_, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{SUTXOID: h.output.String(), RequireBTCImport: true})
			_, inputErr := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{SUTXOID: h.input.String()})
			return errors.Is(err, indexapi.ErrNotReady) && errors.Is(inputErr, indexapi.ErrNotReady)
		})
	})
	checkReceipt()
	missing := c.checkBTCSourceHold(h.block, h.output, r.spent, next.host, next.block, replacement, false)
	checkPending := func() string {
		c.requireBTCPoolRaw(h.host, h.raw)
		q := etD3Wait(c, missing, r.depth, r.spent.height, r.spent.hash, func(q indexapi.Query) bool {
			spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: []string{h.input.String()}})
			if routeTRetry(err) {
				return false
			}
			compactOK(c.t, err)
			pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: h.input.String()})
			if routeTRetry(err) {
				return false
			}
			compactOK(c.t, err)
			if len(spent.Items) != 1 || !spent.View.Equal(*q.ExpectedView) || !pub.View.Equal(*q.ExpectedView) ||
				spent.Items[0].ID != h.input.String() || !spent.Items[0].RegistrationPending ||
				spent.Items[0].Spent || spent.Items[0].StableSpent || !pub.Current || pub.Chain != btc || pub.SUTXOID != h.input.String() {
				c.t.Errorf("F pending virtual predecessor was not held without a debit: input=%s spent=%+v", h.input, spent.Items)
			}
			return true
		})
		c.t.Logf("F pending virtual BTC input=%s epoch=%s", h.input, q.ExpectedView.ReplayEpoch)
		return q.ExpectedView.ReplayEpoch
	}
	heldEpoch := checkPending()
	c.requireStable(btc, h.block.Height)
	c.requireStable(c.chain(1), uint64(reg.RegistrationHeight))
	reopen()
	checkReceipt()
	reopenedEpoch := checkPending()
	if reopenedEpoch == heldEpoch {
		c.t.Fatal("F pending input verification did not reopen the same archive")
	}
	var oldBlock string
	oldBlockRetained := regtestRPCOutcome(c.t, c.btc, "getblock", []any{h.block.Hash, 0}, false, &oldBlock) == nil && oldBlock != ""
	newBlock := c.remineBTCSource(genesis, h.host, witness, h.raw, oldTip)
	for range compactETBTCDepth - 1 {
		c.mineBTC()
	}
	hold := c.checkBTCSourceHold(h.block, h.output, r.spent, next.host, next.block, replacement, true)
	if hold.Height != int64(newBlock.Height+compactETBTCDepth-1) {
		c.t.Fatal("F target maturity was not tested at replacement H+5")
	}
	c.mineBTC()
	mature := etD3Head(c, 0)
	if mature.Height != int64(newBlock.Height+compactETBTCDepth) {
		c.t.Fatal("F target recovery did not reach replacement H+6")
	}
	checkReceipt()
	r.hostStages[index].block, r.hostStages[index].slot = newBlock, 1
	var result error
	defer func() {
		if c.t.Failed() && result != nil {
			c.t.Logf("last F source-fork ledger observation: %v", result)
		}
	}()
	q := etD3Wait(c, mature, r.depth, r.spent.height, r.spent.hash, func(q indexapi.Query) bool {
		result = r.check(c, q, false)
		return result == nil
	})
	return map[string]any{"host": h.host, "witness": witness, "virtual_input": h.input.String(), "output": h.output.String(),
		"orphaned_block": h.block, "replacement_at_old_height": replacement, "pending_btc_tip": missing,
		"pending_epoch": heldEpoch, "pending_reopen_epoch": reopenedEpoch, "btc_old_block_retained": oldBlockRetained,
		"new_source": newBlock, "new_h_plus_5": hold, "new_h_plus_6": mature, "recovered_epoch": q.ExpectedView.ReplayEpoch,
		"same_registration": reg, "btc_fee": h.fee.String(), "ethereum_host": next.host, "ethereum_fee": next.fee.String()}
}
