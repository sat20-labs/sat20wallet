package xap_test

import (
	"bytes"
	"errors"
	"math/big"
	"reflect"
	"time"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Exact empty block contents prevent accidentally re-including an orphaned
// XAP carrier and falsely passing the rollback assertions.
func (c *compactLive) reorgEmptyBTC(target uint64) {
	c.t.Helper()
	for c.tip(0) < target {
		c.mineBTC()
	}
}
func (c *compactLive) requireStable(chain uint32, height uint64) {
	c.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		s, e := c.client.Status(c.ctx)
		compactOK(c.t, e)
		if s.Ready {
			for _, p := range s.StableView.Chains {
				if p.Chain == chain && p.Stable.Height >= int64(height) {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	c.t.Fatal("target never reached stable storage", chain, height)
}
func (c *compactLive) absentFee(id string) {
	c.t.Helper()
	if id == "" {
		c.t.Fatal("missing fee identity")
	}
	r, e := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{IDs: []string{id}})
	compactOK(c.t, e)
	if len(r.Items) != 1 || r.Items[0].SUTXO != nil || r.Items[0].Error == nil || r.Items[0].Error.Code != indexapi.ErrNotFound.Code {
		c.t.Fatal("orphan fee Note remains", r)
	}
}

// Only real host RPC induces the fork. No test calls ApplyBlock, Finalize,
// RewindStable, an HTTP repair endpoint, or an index database rewrite.
func (c *compactLive) runStableDeepReorg(winner *xapsdk.PreparedAction, won indexapi.CompactBlock, packet []byte, bInputs []xapsdk.CompactCoin, hostB []byte, hostIndex uint32) {
	t := c.t
	before, err := c.client.Names(c.ctx, indexapi.NameRequest{Name: "pearl", TickerOnly: true})
	compactOK(t, err)
	names := map[string]*indexapi.AssetNaming{}
	for _, a := range before.Items {
		names[a.ID] = a.Naming
	}
	checkNames := func() {
		after, e := c.client.Names(c.ctx, indexapi.NameRequest{Name: "pearl", TickerOnly: true})
		compactOK(t, e)
		if len(after.Items) != len(names) {
			t.Fatal("unaffected names lost")
		}
		for _, a := range after.Items {
			if !reflect.DeepEqual(names[a.ID], a.Naming) {
				t.Fatal("unaffected identity changed")
			}
		}
	}
	bought, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, 2, won.Actions[0], c.network, c.keys[4], false)
	compactOK(t, err)
	var x, g xapsdk.CompactCoin
	for _, n := range bought {
		if len(n.SUTXO.Assets) != 1 {
			t.Fatal("competition fixture output shape")
		}
		a := n.SUTXO.Assets[0]
		if a.Asset.Key == c.network.Policy.AssetKey() {
			if len(g.SUTXO.Assets) == 0 || a.Amount.Cmp(c.amount(g, c.gasRef)) > 0 {
				g = n
			}
		} else {
			x = n
		}
	}
	if len(x.SUTXO.Assets) != 1 || len(g.SUTXO.Assets) != 1 {
		t.Fatal("actual winning outputs missing")
	}
	xr := c.businessRef(x)
	if c.amount(x, xr).Int64() != 10 {
		t.Fatal("unexpected bought amount")
	}
	c.psxtFundBTC(4)
	fee := c.fee(0, envelope.Transfer, []int{1, 1}, []int{1, 1, 1}, 0, 2)
	cross := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(x, 4), c.spend(g, 4)}, Outputs: []txcore.OutputWitness{
		c.one(xr, big.NewInt(5), 1, 4), c.one(xr, big.NewInt(5), 0, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(g, c.gasRef), fee), 1, 4),
	}, Sender: c.keys[4].SenderRecovery})
	crossPage, moved := c.post(0, cross)
	c.mature(moved[0])
	c.mature(moved[2])
	follow := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(moved[0], 4), c.spend(moved[2], 4)}, Outputs: []txcore.OutputWitness{
		c.one(xr, big.NewInt(2), 1, 4), c.one(xr, big.NewInt(3), 1, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(moved[2], c.gasRef), fee), 1, 4),
	}, Sender: c.keys[4].SenderRecovery})
	followPage, _ := c.post(1, follow)
	followTx := c.publications[len(c.publications)-1].HostTxID
	winnerFee := c.psxtVerifyFee(0, winner, won)
	crossFee := c.psxtVerifyFee(0, cross, crossPage)
	followFee := c.psxtVerifyFee(1, follow, followPage)
	c.advance(0, c.tip(0)+6)
	c.advance(1, c.tip(1)+2)
	c.requireStable(2, crossFee.Height)
	c.requireStable(258, followPage.Height)
	c.assertSpent(2, winner.InputIDs(), true)
	c.assertSpent(258, follow.InputIDs(), true)
	oldTip, session := c.tip(0), c.session
	if oldTip-won.Height < 6 {
		t.Fatal("fork does not cross stable boundary")
	}
	var nullResult any
	regtestRPC(t, c.btc, "invalidateblock", []any{won.BlockHash}, false, &nullResult)
	c.reorgEmptyBTC(oldTip + 1)
	c.waitHeads()
	if c.session != session {
		t.Fatal("running recovery required a process restart")
	}
	verify := func() {
		c.assertSpent(2, winner.InputIDs(), false)
		c.assertXAPReservation(packet, true)
		c.assertSpent(2, cross.InputIDs(), false)
		c.assertSpent(258, follow.InputIDs(), false)
		c.psxtAbsent(winner)
		c.psxtAbsent(cross)
		c.psxtAbsent(follow)
		c.absentFee(winnerFee.Fee.SUTXOID)
		c.absentFee(crossFee.Fee.SUTXOID)
		c.absentFee(followFee.Fee.SUTXOID)
		_, e := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: 2, Height: won.Height, BlockHash: won.BlockHash, Limit: 100})
		if !errors.Is(e, indexapi.ErrChanged) {
			t.Fatal("old branch still visible", e)
		}
		// The SN host remains canonical. Its invalid dependent XAP action must not
		// survive merely because the SN block itself has not changed.
		r := c.psxtReceipt(1, followTx, "rejected")
		if r.BlockHash != followPage.BlockHash || len(r.Actions) != 0 {
			t.Fatal("canonical descendant retained invalid effects")
		}
	}
	verify()
	checkNames()
	t.Logf("AUTOMATIC_STABLE_REORG_PASS: BTC fork=%d old_tip=%d; explicit-input descendants/fees revoked without restart", won.Height, oldTip)
	c.reorgEmptyBTC(c.tip(0) + 6)
	c.waitHeads()
	c.requireStable(2, oldTip+1)
	c.stop()
	c.start()
	verify()
	checkNames()
	// Replay the same A quotation using the original, now-restored real inputs.
	c.psxtHost(4, false)
	c.funding[0] = bytes.Clone(hostB)
	c.fundIndex[0] = hostIndex
	c.keys[3].Clear()
	delete(c.keys, 3)
	again, _ := c.gasComplete(0, packet, bInputs, 4)
	signed := c.psxtSignBTC(again)
	submitted, err := c.client.BroadcastSigned(c.ctx, again, signed)
	compactOK(t, err)
	if submitted.Result != "submitted" {
		t.Fatal(submitted)
	}
	c.mineBTC(submitted.HostTxID)
	accepted := c.psxtReceipt(0, submitted.HostTxID, "accepted")
	c.psxtAccepted(0, again, accepted, submitted.HostTxID)
	c.keys[3] = compactHD(t, 3)
	c.assertSpent(2, again.InputIDs(), true)
	c.assertXAPReservation(packet, false)
	refillFee := c.psxtVerifyFee(0, again, accepted)
	c.requireStable(2, accepted.Height)
	t.Logf("STABLE_REORG_REFILL_PASS: same frozen maker part, new completion at %d", accepted.Height)
	offlineTip := c.tip(0)
	c.stop()
	regtestRPC(t, c.btc, "invalidateblock", []any{accepted.BlockHash}, false, &nullResult)
	c.reorgEmptyBTC(offlineTip + 1)
	c.start()
	c.assertSpent(2, again.InputIDs(), false)
	c.assertXAPReservation(packet, true)
	c.psxtAbsent(again)
	c.absentFee(refillFee.Fee.SUTXOID)
	checkNames()
	c.reorgEmptyBTC(c.tip(0) + 6)
	c.waitHeads()
	c.requireStable(2, offlineTip+1)
	c.stop()
	c.start()
	c.assertSpent(2, again.InputIDs(), false)
	c.assertXAPReservation(packet, true)
	c.psxtAbsent(again)
	c.absentFee(refillFee.Fee.SUTXOID)
	c.psxtReport["automatic_stable_reorg"] = map[string]any{"running_fork_height": won.Height, "running_old_tip": oldTip, "same_process": true, "canonical_descendant_rejected": true, "orphan_outputs_spends_fees_removed": true, "names_retained": true, "original_offer_refilled_height": accepted.Height, "offline_fork_height": accepted.Height, "same_databases": true, "manual_ledger_calls": false}
	t.Log("OFFLINE_STABLE_REORG_PASS: actual orphan raw/effective database recovered and reopened consistently")
	t.Log("XAP_LOCKER_REACTIVATION_PASS: actual spent quote reactivated after running rollback, deactivated on refill, reactivated after offline rollback and restart")
}
