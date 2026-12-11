//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"fmt"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Bitcoin accepts both signed host transactions. Only the original
// transaction conserves the authenticated XAP basket.
func (c *compactLive) badD3Spend(coin nativeTD3Coin, good routeTBTCHop) *btcwire.MsgTx {
	c.t.Helper()
	context := envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: c.chain(0)}
	budget := c.network.Budget.Bytes
	carrier, err := txcore.ReadBTCTransfer(good.tx, good.at, context, budget)
	compactOK(c.t, err)
	if len(carrier.Body.Outputs) != 1 || len(carrier.Body.Outputs[0].PublicAssets) != 2 || good.at != 1 || len(good.tx.TxIn) != 1 {
		c.t.Fatal("invalid-spend branch requires the same single mature BTC carrier and two-asset basket")
	}
	body := carrier.Body
	asset := &body.Outputs[0].PublicAssets[1]
	asset.Amount = new(big.Int).Add(asset.Amount, big.NewInt(1))
	data, err := txcore.EncodeTieredTransfer(body, budget)
	compactOK(c.t, err)
	tx := c.signD3Candidate(good.tx, context, data, []uint32{0}, nil, []nativeTD3Coin{coin}, nativeTD3Sub)
	if !tx.HasWitness() || tx.TxIn[0].PreviousOutPoint != coin.id || tx.TxOut[0].Value != good.tx.TxOut[0].Value ||
		!bytes.Equal(tx.TxOut[0].PkScript, good.tx.TxOut[0].PkScript) ||
		tx.TxHash() == good.tx.TxHash() || bytes.Equal(tx.TxOut[1].PkScript, good.tx.TxOut[1].PkScript) {
		c.t.Fatal("invalid XAP branch changed native payment facts or kept the original carrier")
	}
	return tx
}

func (c *compactLive) signD3Candidate(original *btcwire.MsgTx, ctx envelope.Context, body []byte,
	vouts []uint32, proof []byte, coins []nativeTD3Coin, owner uint32) *btcwire.MsgTx {
	c.t.Helper()
	base := original.Copy()
	if len(base.TxIn) != len(coins) || len(base.TxOut) != len(vouts)+1 {
		c.t.Fatal("D3 candidate requires the exact physical inputs and one original carrier")
	}
	base.TxOut = base.TxOut[:len(vouts)]
	for _, in := range base.TxIn {
		in.SignatureScript, in.Witness = nil, nil
	}
	draft, err := xapsdk.BuildRegtestBitcoinTransfer(base, ctx, body, vouts, proof, c.network.Budget.Bytes)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, owner)
	compactOK(c.t, err)
	packet, err := psbt.NewFromUnsignedTx(draft)
	compactOK(c.t, err)
	for i, coin := range coins {
		packet.Inputs[i].NonWitnessUtxo, packet.Inputs[i].WitnessUtxo = coin.tx, coin.out()
	}
	signed, err := wallet.SignBitcoinPSBT(packet)
	compactOK(c.t, err)
	compactOK(c.t, psbt.MaybeFinalizeAll(signed))
	tx, err := psbt.Extract(signed)
	compactOK(c.t, err)
	return tx
}

func (c *compactLive) assertD3Reject(tx *btcwire.MsgTx, point indexapi.TransactionBlock,
	inputs []string, stable bool) {
	c.t.Helper()
	c.waitHeads()
	btc, q := c.chain(0), c.etQuery()
	r, err := c.client.TransactionStatus(c.ctx, btc, tx.TxHash().String())
	compactOK(c.t, err)
	page, ok := nativeTD3Page(c, q, btc, point.Height, point.Hash)
	if r.HostState != "mined" || r.Block == nil || *r.Block != point || r.XAPState != "rejected" ||
		len(r.Actions) != 1 || r.Actions[0].Reason != "invalid_action" || len(r.Actions[0].SUTXOIDs) != 0 ||
		!ok || len(page.Actions) != 0 || page.TotalFee != "0" {
		c.t.Fatalf("BTC must confirm this host while XAP rejects its action, creates no successor and charges no fee: %+v", r)
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: inputs})
	compactOK(c.t, err)
	if len(spent.Items) != len(inputs) {
		c.t.Fatalf("unexpected set of spent inputs: %+v", spent.Items)
	}
	for i, item := range spent.Items {
		if item.ID != inputs[i] || !item.Spent || stable && !item.StableSpent {
			c.t.Fatalf("authenticated invalid BTC spend left its asset inputs unconsumed: %+v", spent.Items)
		}
	}
}

func (c *compactLive) mineD3Host(genesis string, tx *btcwire.MsgTx) indexapi.TransactionBlock {
	c.t.Helper()
	// Generate a block from the exact signed bytes so Bitcoin Core ignores a
	// competing transaction that it may have reinserted after the reorg.
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	hash := c.mineBTC(fmt.Sprintf("%x", raw.Bytes()))
	point := indexapi.TransactionBlock{Height: c.tip(0), Hash: hash}
	_, actual := nativeMBTCBlock(c, genesis, point.Height, point.Hash)
	if len(actual) != 2 || actual[1].TxHash() != tx.TxHash() || actual[1].WitnessHash() != tx.WitnessHash() {
		c.t.Fatal("the canonical Bitcoin block did not retain the selected signed host")
	}
	return point
}

func (c *compactLive) checkD3Reject(seed ethSNSeed, coin nativeTD3Coin, good routeTBTCHop,
	observers []*compactLive, reopen func(), replay func(*compactLive)) map[string]any {
	c.t.Helper()
	btc := c.chain(0)
	bad := c.badD3Spend(coin, good)
	if etD3Head(c, 0).Hash != good.block.Hash {
		c.t.Fatal("the valid spend must be at the actual fork tip")
	}
	goodPoint := good.block
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{goodPoint.Hash}, false, &ignored)
	c.reorgEmptyBTC(goodPoint.Height + 1)
	for _, side := range observers {
		side.waitHeads()
		checkMixedBTCReady(side, side.etQuery(), btc, coin.id, true)
	}
	point := c.mineD3Host(seed.btc.Genesis, bad)
	c.t.Logf("D3 invalid XAP host confirmed: BTC H=%s W=%s block=%d/%s input=%s", bad.TxHash(), bad.WitnessHash(), point.Height, point.Hash, coin.id)
	inputs := []string{coin.id.String()}
	for _, side := range observers {
		side.assertD3Reject(bad, point, inputs, false)
	}
	var untouched any
	regtestRPC(c.t, c.btc, "gettxout", []any{coin.id.Hash.String(), 0, false}, false, &untouched)
	if untouched == nil {
		c.t.Fatal("the invalid spend also consumed the unrelated physical vout")
	}
	c.etBTCDepth()
	c.requireStable(btc, point.Height)
	c.t.Logf("D3 invalid spend was recorded without successor or fee at BTC block %d/%s", point.Height, point.Hash)
	bound := observers[len(observers)-1]
	bound.requireStable(btc, point.Height)
	reopen()
	bound.assertD3Reject(bad, point, inputs, true)
	c.t.Logf("D3 invalid spend survived reopening the recorded ledger: %s", bad.TxHash())
	late := c.t.Run("D3_late_empty_replay", func(t *testing.T) {
		cold := *c
		cold.t = t
		replay(&cold)
		defer cold.stop()
		cold.assertD3Reject(bad, point, inputs, true)
		t.Logf("D3 invalid spend reproduced from a late empty Indexer: %s", bad.TxHash())
	})
	regtestRPC(c.t, c.btc, "invalidateblock", []any{point.Hash}, false, &ignored)
	c.reorgEmptyBTC(point.Height + compactETBTCDepth + 1)
	for _, side := range observers {
		side.waitHeads()
		checkMixedBTCReady(side, side.etQuery(), btc, coin.id, true)
	}
	good.block = c.mineD3Host(seed.btc.Genesis, good.tx)
	good.slot = 1
	for _, side := range observers {
		side.waitHeads()
		if !good.check(side, side.etQuery()) {
			side.t.Fatal("valid successor failed to recover after rollback of the invalid BTC spend")
		}
	}
	c.t.Logf("D3 explicit invalid T spend PASS: host=%s target=%s valid_recovered=%s", bad.TxHash(), coin.id, good.tx.TxHash())
	return map[string]any{"invalid_host": bad.TxHash().String(), "invalid_witness": bad.WitnessHash().String(),
		"invalid_block": point, "valid_before": goodPoint, "valid_recovered": good.block, "target": coin.id.String(),
		"late_empty_replay": late, "reopened": true}
}
