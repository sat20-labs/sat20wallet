//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"

	btcwire "github.com/btcsuite/btcd/wire"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (x *ethSNStock) runETHBTCF(seed ethSNSeed) (map[string]any, func(*compactLive)) {
	c := x.owner
	c.t.Helper()
	btc, eth := c.chain(0), c.chain(2)
	terms, trace := fundETHSNFull(c, seed)
	q := c.etFullPins(etFullProofPins(c.t, c.ethFull))
	previous := c.etFullPrevious(q, trace.f[1])
	v := c.etFullView(q, trace.deploy, seed.gas)
	route := ethSNFullResult{ticker: terms.Ticker, gasRef: seed.gas,
		deployment: v.NativeDeployments[terms.Ticker], asset: v.NativeAssets[terms.Ticker]}
	owner := trace.keys[2]
	btcreceiver := compactHDIn(c.t, 21, v.Context.Universe)
	btcnext := compactHDIn(c.t, 22, v.Context.Universe)
	opening := ethSNFullOpenHost(c, v, previous.Carrier, owner)
	defer clear(opening.Seed[:])
	move := x.buildETHFullMove(q, v, previous, opening, owner, btcreceiver, btc, seed)
	ethSNFullWaitHost(c, x, move.stage)
	from := move.previous.ID
	assertPending := func(side *compactLive, pending bool) {
		side.waitHeads()
		r, err := side.client.Spent(side.ctx, indexapi.SpentRequest{Query: side.etQuery(), Chain: btc, IDs: []string{from.String()}})
		compactOK(side.t, err)
		if len(r.Items) != 1 || r.Items[0].Spent || r.Items[0].RegistrationPending != pending {
			side.t.Fatalf("incorrect registered ETH→BTC F spendability: pending=%t, got %+v", pending, r.Items)
		}
	}
	assertPending(c, true)
	reg, err := move.signed.BitcoinRegistration(v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if !sncommon.IsDevETHBTCCombinedMetadata(reg) || len(reg.TxOut) != 1 || len(reg.TxOut[0].Assets) != 0 || reg.TxOut[0].SAssets != nil {
		c.t.Fatal("F registration duplicated the source output on SatoshiNet")
	}
	var raw bytes.Buffer
	compactOK(c.t, reg.Serialize(&raw))
	h, parent := x.tip()
	r := x.member(h+1, parent, reg.TxHash(), raw.Bytes())
	assertPending(c, true)
	child := x.plain(int(r.height)+1, r.hash)
	assertPending(c, true)
	depth, err := asset.MintDepth(eth)
	compactOK(c.t, err)
	actor := etFullActor(c.t, 4)
	c.advanceWithdrawETH(actor.addr, move.stage.block.Height+depth)
	assertPending(c, false)
	assertPending(x.coreIndex, false)
	p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: c.etQuery(), SUTXOID: from.String()})
	compactOK(c.t, err)
	if !p.Current || p.Chain != eth || p.Block != move.stage.block || p.HostTxID != move.stage.host ||
		!bytes.Equal(p.Envelope, move.stage.data) || !bytes.Equal(p.Base, move.stage.base) {
		c.t.Fatal("recipient Indexer lost the exact Ethereum carrier or replay identity")
	}
	fromETH := txcore.FullNativePrevious{ID: from, Birth: v.Context, HostTxID: p.HostTxID,
		Carrier: p.Envelope, Base: p.Base, Slots: c.network.Slots}
	got := ethSNFullOpenHost(c, v, fromETH.Carrier, btcreceiver)
	defer clear(got.Seed[:])
	if !ethSNFullBasket(v, got, route.ticker, move.stage.business, move.stage.gas) {
		c.t.Fatal("BTC recipient did not recover the exact committed basket from the ETH original")
	}
	vBTC := ethSNFullView(c, c.etQuery(), btc, route)
	data, fee, business, gas := ethSNFullMoveData(c, vBTC, fromETH, got, btcreceiver, btcnext, btc)
	paid, _, _, _ := x.publishBTCFullMove(data, btc)
	successor := ethSNFullOpenHost(c, vBTC, data, btcnext)
	defer clear(successor.Seed[:])
	if paid.input != from || fee.Cmp(paid.fee) != 0 || !ethSNFullBasket(vBTC, successor, route.ticker, business, gas) {
		c.t.Fatal("BTC wallet did not spend and recover the virtual ETH→BTC F asset")
	}
	var signed btcwire.MsgTx
	compactOK(c.t, signed.Deserialize(bytes.NewReader(paid.raw)))
	if len(signed.TxIn) != 1 || signed.TxIn[0].PreviousOutPoint == from {
		c.t.Fatal("Bitcoin must fund its fee with a separate real input")
	}
	first := paid.block
	if etD3Head(c, 0).Hash != first.Hash {
		c.t.Fatal("ETH→BTC F test must replace the actual first BTC spend block")
	}
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{first.Hash}, false, &ignored)
	c.reorgEmptyBTC(first.Height + 1)
	for _, side := range []*compactLive{c, x.coreIndex} {
		assertPending(side, false)
		_, err := side.client.ActionOrigin(side.ctx, indexapi.ActionOriginRequest{Query: side.etQuery(), TxID: paid.txid})
		if !errors.Is(err, indexapi.ErrNotFound) {
			side.t.Fatalf("orphaned BTC F successor still visible: %v", err)
		}
	}
	paid.block = c.remineBTCSource(seed.btc.Genesis, paid.host, signed.WitnessHash().String(), paid.raw, etD3Head(c, 0))
	paid.slot = 1
	btcDepth, err := asset.MintDepth(btc)
	compactOK(c.t, err)
	c.reorgEmptyBTC(paid.block.Height + btcDepth)
	c.waitHeads()
	c.requireStable(btc, paid.block.Height)
	check := func(side *compactLive) {
		side.waitHeads()
		checkETHBTCOrigin(side, from.Hash, move.stage.host, move.stage.block)
		checkETHBTCOrigin(side, envelope.TxID(r.txid), r.txid.String(), indexapi.TransactionBlock{Height: r.height, Hash: r.hash.String()})
		var lastState string
		defer func() {
			if side.t.Failed() {
				side.t.Logf("last BTC F effective state before receipt verification: %s", lastState)
			}
		}()
		side.boundaryWait(func() bool {
			status, err := side.client.TransactionStatus(side.ctx, btc, paid.host)
			if routeTRetry(err) {
				return false
			}
			compactOK(side.t, err)
			lastState = status.HostState + "/" + status.XAPState
			if len(status.Actions) == 1 && status.Actions[0].Reason != "" {
				lastState += "/" + status.Actions[0].Reason
			}
			if status.XAPState == "pending" || status.XAPState == "awaiting_index" {
				return false
			}
			if status.XAPState != "accepted" {
				side.t.Fatalf("unexpected BTC F outcome during replay: %s", lastState)
			}
			return true
		})
		q := side.etQuery()
		_, err := checkBTCFullReceipts(side, q, paid, ethSNFullRegStage{})
		compactOK(side.t, err)
		if !nativeTD3InputOnChain(side, q, btc, []string{from.String(), paid.output.String()}, []bool{true, false}) {
			side.t.Fatal("BTC reorg/reopen changed the original F input or its successor")
		}
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: eth,
			From: move.stage.block.Height, To: move.stage.block.Height})
		compactOK(side.t, err)
		if fees.Mature != move.stage.fee.String() || fees.Immature != "0" {
			side.t.Fatalf("ETH F protocol fee was not charged once to the source block: %+v", fees)
		}
	}
	c.t.Logf("ETH→BTC F: Ethereum source=%s output=%s registration=%s BTC spend=%s", move.stage.host, from, r.txid, paid.host)
	return map[string]any{"ethereum_mint": trace.f[0].host, "ethereum_previous": previous.ID.String(),
		"ethereum_host": move.stage.host, "ethereum_block": move.stage.block, "ethereum_output": from.String(),
		"ethereum_fee": move.stage.fee.String(), "satoshinet_registration": r.txid.String(), "satoshinet_child": child.hash.String(),
		"bitcoin_spend": paid.host, "bitcoin_output": paid.output.String(), "bitcoin_first": first,
		"bitcoin_replacement": paid.block, "business": business.String(), "gas": gas.String(), "bitcoin_fee": fee.String()}, check
}
