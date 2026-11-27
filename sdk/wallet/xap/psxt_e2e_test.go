package xap_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"sync"

	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snpsbt "github.com/sat20-labs/satoshinet/btcutil/psbt"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (c *compactLive) psxtProof(role byte, ins, outs []int) compactProof {
	c.t.Helper()
	s := shape(envelope.Transfer, role, ins, outs)
	p, ok := c.proofs[s.Relation()]
	if !ok || p.p == nil || p.v == nil {
		c.t.Fatal("missing offline PSXT relation", s)
	}
	return p
}

func (c *compactLive) createLockedPSXT(r xapsdk.PSXTOfferRequest, proof compactProof) []byte {
	c.t.Helper()
	if c.xapStore == nil || c.xapLocker == nil {
		c.t.Fatal("isolated SDK sUTXO locker was not initialized")
	}
	beforePublications := len(c.publications)
	beforeHeight := c.tip(1)
	client, probe := c.orderedPackageClient(false)
	saveErr := errors.New("injected isolated XAP save failure")
	failing, err := xapsdk.NewSUTXOLocker(compactFailSaveStore{LocalStore: c.xapStore, err: saveErr}, c.xapScope)
	compactOK(c.t, err)
	failedPacket, err := failing.CreatePSXT(c.ctx, client, r, c.network, proof.p, proof.v)
	if !errors.Is(err, saveErr) || failedPacket != nil {
		c.t.Fatalf("failed local reservation returned packet or wrong error: packet=%d err=%v", len(failedPacket), err)
	}
	if len(c.publications) != beforePublications || c.tip(1) != beforeHeight {
		c.t.Fatal("failed locker persistence changed publication history or host height")
	}
	items, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{IDs: []string{indexapi.Hex(r.Inputs[0].Coin.ID)}})
	compactOK(c.t, err)
	if len(items.Items) != 1 || items.Items[0].Error != nil || items.Items[0].SUTXO == nil || items.Items[0].SUTXO.Spent {
		c.t.Fatalf("failed local reservation caused an input spend: %+v", items.Items)
	}

	type result struct {
		packet []byte
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			packet, createErr := c.xapLocker.CreatePSXT(c.ctx, client, r, c.network, proof.p, proof.v)
			results <- result{packet: packet, err: createErr}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	successes, locked := 0, 0
	var packet []byte
	for result := range results {
		if result.err == nil {
			successes++
			packet = result.packet
			continue
		}
		if errors.Is(result.err, xapsdk.ErrSUTXOLocked) && result.packet == nil {
			locked++
			continue
		}
		c.t.Fatalf("concurrent same-scope PSXT quote failed unexpectedly: %v", result.err)
	}
	if successes != 1 || locked != 1 || len(packet) == 0 {
		c.t.Fatalf("concurrent locker requests did not serialize one full basket: success=%d locked=%d packet=%d", successes, locked, len(packet))
	}
	if len(c.publications) != beforePublications || c.tip(1) != beforeHeight {
		c.t.Fatal("offering a locked PSXT packet broadcast or mined a carrier")
	}
	reservationID := indexapi.Hex(sha256.Sum256(packet))
	c.xap3ReservationID = reservationID
	view, err := c.xapLocker.Reconcile(c.ctx, c.client)
	compactOK(c.t, err)
	if !view.Ready || !view.Active[reservationID] || len(view.LockedInputs) != 1 || view.LockedInputs[0] != indexapi.Hex(r.Inputs[0].Coin.ID) {
		c.t.Fatalf("successful maker quote did not reserve its full input basket: %+v", view)
	}
	other, err := c.xapLocker4.Reconcile(c.ctx, c.client)
	compactOK(c.t, err)
	if !other.Ready || !other.Active[c.xap4ReservationID] || len(other.LockedInputs) != 1 || other.LockedInputs[0] == view.LockedInputs[0] {
		c.t.Fatalf("account 3 quote changed account 4's independent lock scope: %+v", other)
	}
	c.assertLockedBasketBalance(r.Inputs[0].Coin)
	c.assertXAPStoreHasNoSecrets(c.keys[3], c.keys[4])
	c.reopenXAPLockers()
	preReconcile := c.xapLocker.Snapshot()
	if preReconcile.Ready || len(preReconcile.LockedInputs) != 1 || preReconcile.LockedInputs[0] != indexapi.Hex(r.Inputs[0].Coin.ID) {
		c.t.Fatalf("cold locker reopen did not conservatively retain input lock: %+v", preReconcile)
	}
	view, err = c.xapLocker.Reconcile(c.ctx, c.client)
	compactOK(c.t, err)
	if !view.Ready || !view.Active[reservationID] || len(view.LockedInputs) != 1 {
		c.t.Fatalf("reopened locker failed to reconcile the real reservation: %+v", view)
	}
	packetAgain, err := c.xapLocker.CreatePSXT(c.ctx, client, r, c.network, proof.p, proof.v)
	if !errors.Is(err, xapsdk.ErrSUTXOLocked) || packetAgain != nil {
		c.t.Fatalf("persisted active lock did not reject duplicate quote: packet=%d err=%v", len(packetAgain), err)
	}
	other, err = c.xapLocker4.Reconcile(c.ctx, c.client)
	compactOK(c.t, err)
	if !other.Ready || !other.Active[c.xap4ReservationID] {
		c.t.Fatalf("account 4 lock failed cold recovery: %+v", other)
	}
	c.assertXAPStoreHasNoSecrets(c.keys[3], c.keys[4])
	if probe.calls != 0 {
		c.t.Fatalf("PSXT reservation attempted %d actual broadcast requests", probe.calls)
	}
	c.t.Log("XAP_SUTXO_LOCKER_CREATE_PASS: failed-save/no-packet, concurrent single-winner, mixed-basket Reserved balances, cold recovery, duplicate rejection, zero broadcast requests")
	return packet
}

func (c *compactLive) assertLockedBasketBalance(coin xapsdk.CompactCoin) {
	c.t.Helper()
	manager, err := xapsdk.NewAssetManager(c.client, c.xapLocker, c.network)
	compactOK(c.t, err)
	var progress xapsdk.SyncProgress
	for attempts := 0; !progress.Complete && attempts < 4; attempts++ {
		progress, err = manager.Sync(c.ctx, c.keys[3], 1000)
		compactOK(c.t, err)
	}
	if !progress.Complete {
		c.t.Fatal("reserved-balance scan did not complete")
	}
	snapshot, err := manager.Balances(c.ctx, c.keys[3])
	compactOK(c.t, err)
	found := false
	for _, basket := range snapshot.Baskets {
		if basket.ID == indexapi.Hex(coin.ID) {
			found = true
			if !basket.Reserved || !basket.Spendable || len(basket.Assets) != len(coin.SUTXO.Assets) {
				c.t.Fatalf("mixed basket was not wholly reserved: %+v", basket)
			}
		}
	}
	if !found {
		c.t.Fatal("reserved mixed basket absent from wallet assets")
	}
	for _, entry := range coin.SUTXO.Assets {
		found := false
		for _, balance := range snapshot.Balances {
			if balance.AssetKey != indexapi.Hex(entry.Asset.Key) || balance.SpendChain != coin.SUTXO.SpendChain {
				continue
			}
			found = true
			if balance.Reserved != entry.Amount.String() {
				c.t.Fatalf("whole-basket reservation omitted or overreserved an asset: %+v want reserved %s", balance, entry.Amount)
			}
			amounts := make([]*big.Int, 0, 4)
			for _, raw := range []string{balance.Total, balance.Immature, balance.Reserved, balance.Available} {
				amount, ok := new(big.Int).SetString(raw, 10)
				if !ok || amount.Sign() < 0 {
					c.t.Fatalf("invalid asset balance quantity %q", raw)
				}
				amounts = append(amounts, amount)
			}
			sum := new(big.Int).Add(amounts[1], amounts[2])
			sum.Add(sum, amounts[3])
			if sum.Cmp(amounts[0]) != 0 {
				c.t.Fatalf("asset buckets double-counted the reserved basket: %+v", balance)
			}
		}
		if !found {
			c.t.Fatal("mixed basket asset omitted from Reserved balances")
		}
	}
	c.assertXAPJSONHasNoSecrets(snapshot)
}

func (c *compactLive) assertXAPReservation(packet []byte, active bool) {
	c.t.Helper()
	id := indexapi.Hex(sha256.Sum256(packet))
	snapshot, err := c.xapLocker.Reconcile(c.ctx, c.client)
	compactOK(c.t, err)
	if !snapshot.Ready || snapshot.Active[id] != active || len(snapshot.Unresolved) != 0 {
		c.t.Fatalf("PSXT reservation state did not follow real chain: id=%s active=%v snapshot=%+v", id, active, snapshot)
	}
	for _, reservation := range snapshot.Reservations {
		if reservation.ReservationID != id {
			continue
		}
		if !reservation.Exported || reservation.Reason != "psxt_offer" {
			c.t.Fatalf("PSXT reservation lost export/reason metadata: %+v", reservation)
		}
		for _, input := range reservation.Inputs {
			locked := false
			for _, actual := range snapshot.LockedInputs {
				locked = locked || actual == input
			}
			if locked != active {
				c.t.Fatalf("PSXT input selection lock mismatch: %s locked=%v active=%v", input, locked, active)
			}
		}
		return
	}
	c.t.Fatal("exported PSXT reservation disappeared instead of retaining reorg metadata")
}

func (c *compactLive) psxtFundBobHost() {
	t := c.t
	var prev snwire.MsgTx
	compactOK(t, prev.Deserialize(bytes.NewReader(c.funding[1])))
	out := prev.TxOut[c.fundIndex[1]]
	script, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(4))
	compactOK(t, err)
	tx := snwire.NewMsgTx(snwire.TxVersion)
	point := snwire.OutPoint{Hash: prev.TxHash(), Index: c.fundIndex[1]}
	tx.AddTxIn(snwire.NewTxIn(&point, nil, nil))
	tx.AddTxOut(snwire.NewTxOut(out.Value-1000, nil, script))
	packet, err := snpsbt.NewFromUnsignedTx(tx)
	compactOK(t, err)
	packet.Inputs[0].WitnessUtxo = out
	packet.Inputs[0].NonWitnessUtxo = &prev
	signed, err := c.signer.SignSatoshiNetPSBT(packet)
	compactOK(t, err)
	compactOK(t, snpsbt.MaybeFinalizeAll(signed))
	final, err := snpsbt.Extract(signed)
	compactOK(t, err)
	var raw bytes.Buffer
	compactOK(t, final.Serialize(&raw))
	var id string
	regtestRPC(t, c.sn, "sendrawtransaction", []any{hex.EncodeToString(raw.Bytes()), false}, false, &id)
	var blocks []string
	regtestRPC(t, c.sn, "generate", []any{1}, false, &blocks)
	if len(blocks) != 1 {
		t.Fatal("Bob host funding not included")
	}
	c.funding[1] = bytes.Clone(raw.Bytes())
	c.fundIndex[1] = 0
	c.psxtHost(4, false)
	c.waitHeads()
}
func (c *compactLive) postPSXT(p *xapsdk.PreparedAction) indexapi.CompactBlock {
	return c.postPSXTHost(1, p)
}

// Continue the one owned three-node environment. The maker's original basket
// contains X plus unrelated Gas: all unsold assets must be returned exactly.
func (c *compactLive) runPSXT() {
	t := c.t
	// Core's shallow fork deliberately orphaned a host change. Obtain independent
	// real funding rather than re-including that old XAP transfer accidentally.
	c.psxtFundBTC(3)
	current, gc := c.business[0], c.gasCoins[0]
	xr := c.businessRef(current)
	c.mature(current)
	c.mature(gc)
	fee := c.fee(0, envelope.Transfer, []int{1, 1}, []int{1, 1, 1}, 0, 2)
	move := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(current, 3), c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{
		c.one(xr, new(big.Int).Sub(c.amount(current, xr), big.NewInt(1)), 1, 3), c.one(xr, big.NewInt(1), 1, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), 0, 3),
	}})
	_, moved := c.post(0, move)
	current = moved[0]
	c.gasCoins[0] = moved[2]
	c.mature(current)
	gc = c.gasCoins[1]
	c.mature(gc)
	local := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(current, 3), c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{
		c.one(xr, new(big.Int).Sub(c.amount(current, xr), big.NewInt(1)), 1, 3), c.one(xr, big.NewInt(1), 1, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), 1, 3),
	}})
	c.checkLockedParentPackageChild(local, xr)
	_, localCoins := c.post(1, local)
	current, gc = localCoins[0], localCoins[2]
	// The local SN outputs still carry the BTC h+2D obligation inherited
	// from the first cross-chain transfer. Wait on the actual Notes before
	// spending either one in the following split/combine transactions.
	c.mature(current)
	c.mature(gc)
	splitFee := c.fee(1, envelope.Transfer, []int{1}, []int{1, 1}, 0, 0)
	split := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{
		c.one(c.gasRef, big.NewInt(1000), 1, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), new(big.Int).Add(big.NewInt(1000), splitFee)), 1, 4),
	}})
	_, splitGas := c.post(1, split)
	y := c.business[1]
	yr := c.businessRef(y)
	fundFee := c.fee(1, envelope.Transfer, []int{1, 1}, []int{1, 1, 1}, 0, 0)
	fund := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(y, 3), c.spend(splitGas[1], 4)}, Outputs: []txcore.OutputWitness{
		c.one(yr, big.NewInt(1000), 1, 4), c.one(yr, new(big.Int).Sub(c.amount(y, yr), big.NewInt(1000)), 1, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(splitGas[1], c.gasRef), fundFee), 1, 4),
	}})
	_, funded := c.post(1, fund)
	bCoin, bGas := funded[0], funded[2]
	combineFee := c.fee(1, envelope.Transfer, []int{1, 1}, []int{2}, 0, 0)
	combine := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(current, 3), c.spend(splitGas[0], 3)}, Outputs: []txcore.OutputWitness{
		c.out(1, 3, c.entry(xr, c.amount(current, xr)), c.entry(c.gasRef, new(big.Int).Sub(big.NewInt(1000), combineFee))),
	}})
	_, combined := c.post(1, combine)
	aCoin := combined[0]
	aGas := c.amount(aCoin, c.gasRef)
	c.psxtFundBobHost()
	maker := c.psxtProof(txcore.PSXTMaker, []int{2}, []int{2, 1})
	taker := c.psxtProof(txcore.PSXTTaker, []int{1, 1}, []int{1, 1, 1})
	aouts := []txcore.OutputWitness{c.out(1, 3, c.entry(xr, new(big.Int).Sub(c.amount(aCoin, xr), big.NewInt(1000))), c.entry(c.gasRef, aGas)), c.one(yr, big.NewInt(200), 1, 3)}
	packet := c.createLockedPSXT(xapsdk.PSXTOfferRequest{SellKey: c.assets[xr].Key, WantKey: c.assets[yr].Key, Chain: 258, Sell: xr, Want: yr, SellAmount: big.NewInt(1000), WantAmount: big.NewInt(200), Expiry: c.tip(1) + 40, Inputs: []xapsdk.CompactSpend{c.spend(aCoin, 3)}, Outputs: aouts, Sender: c.keys[3].SenderRecovery}, maker)
	frozen := bytes.Clone(packet)
	offer, err := txcore.DecodePSXTOffer(packet, c.network.Budget)
	compactOK(t, err)
	c.keys[3].Clear()
	delete(c.keys, 3)
	bobClient, err := xapsdk.NewIndexClient(c.endpoint, c.instance, nil)
	compactOK(t, err)
	// An unrelated accepted transaction changes the audit tree, not A's proof.
	selfFee := c.fee(1, envelope.Transfer, []int{1}, []int{1}, 0, 0)
	self := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(bGas, 4)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(bGas, c.gasRef), selfFee), 1, 4)}, Sender: c.keys[4].SenderRecovery})
	_, selfCoins := c.post(1, self)
	bGas = selfCoins[0]
	review, err := bobClient.ReviewPSXT(c.ctx, packet, indexapi.Query{}, c.network, maker.v)
	compactOK(t, err)
	if review.Sell.ID != indexapi.Hex(c.assets[xr].Key) || review.Want.ID != indexapi.Hex(c.assets[yr].Key) || review.Sell.Naming == nil || review.Want.Naming == nil || review.Sell.Naming.Ticker != "pearl" || review.Want.Naming.Ticker != "coral" || review.Sell.Naming.IssuanceChain != 2 || review.Want.Naming.IssuanceChain != 2 || review.SellAmount.Int64() != 1000 || review.WantAmount.Int64() != 200 {
		t.Fatal("review confused full identities or amounts")
	}
	wholeFee := c.fee(1, envelope.Transfer, []int{2, 1, 1}, []int{2, 1, 1, 1, 1}, 0, 0)
	bouts := []txcore.OutputWitness{c.one(xr, big.NewInt(1000), 1, 4), c.one(yr, big.NewInt(800), 1, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(bGas, c.gasRef), wholeFee), 1, 4)}
	request := xapsdk.PSXTCompleteRequest{ConfirmedOffer: review.Digest, Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(bCoin, 4), c.spend(bGas, 4)}, Outputs: bouts, ExtraFee: new(big.Int), Sender: c.keys[4].SenderRecovery}
	unconfirmed := request
	unconfirmed.ConfirmedOffer = [32]byte{}
	if _, err = bobClient.CompletePSXT(c.ctx, packet, unconfirmed, c.network, taker.p, maker.v, taker.v); !errors.Is(err, xapsdk.ErrPSXTConfirmation) {
		t.Fatal("unconfirmed offer accepted", err)
	}
	bad := request
	bad.Outputs = append([]txcore.OutputWitness(nil), bouts...)
	bad.Outputs[2] = c.one(c.gasRef, new(big.Int).Add(bouts[2].Assets[0].Amount, big.NewInt(1)), 1, 4)
	if _, err = bobClient.CompletePSXT(c.ctx, packet, bad, c.network, taker.p, maker.v, taker.v); err == nil {
		t.Fatal("underpaid basket exchange fee")
	}
	offer.Terms.Want.Amount = big.NewInt(1)
	repriced, err := txcore.EncodePSXTOffer(offer, c.network.Budget)
	compactOK(t, err)
	if _, err = bobClient.CompletePSXT(c.ctx, repriced, request, c.network, taker.p, maker.v, taker.v); err == nil {
		t.Fatal("changed maker price accepted")
	}
	completed, err := bobClient.CompletePSXT(c.ctx, packet, request, c.network, taker.p, maker.v, taker.v)
	compactOK(t, err)
	if c.keys[3] != nil || !bytes.Equal(packet, frozen) {
		t.Fatal("maker returned or packet mutated")
	}
	c.psxtFrozen(packet, completed, 1)
	page := c.postPSXT(completed)
	c.assertSpent(258, completed.InputIDs(), true)
	lockAfterSpend, err := c.xapLocker.Reconcile(c.ctx, c.client)
	compactOK(t, err)
	if !lockAfterSpend.Ready || lockAfterSpend.Active[c.xap3ReservationID] || len(lockAfterSpend.LockedInputs) != 0 {
		t.Fatalf("accepted on-chain PSXT did not release its now-spent maker input from selection: %+v", lockAfterSpend)
	}
	account4Lock, err := c.xapLocker4.Reconcile(c.ctx, c.client)
	compactOK(t, err)
	if !account4Lock.Ready || !account4Lock.Active[c.xap4ReservationID] {
		t.Fatalf("account 3 PSXT consumption altered account 4's active lock: %+v", account4Lock)
	}
	c.keys[3] = compactHD(t, 3)
	c.psxtVerifyFee(1, completed, page)
	c.stop()
	c.start()
	c.keys[4].Clear()
	c.keys[4] = compactHD(t, 4)
	restored, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: 258, Height: page.Height, BlockHash: page.BlockHash, Limit: 100})
	compactOK(t, err)
	alice := c.psxtRecover(1, completed, restored, 3, aouts)
	bob := c.psxtRecover(1, completed, restored, 4, bouts)
	if c.amount(alice[0], c.gasRef).Cmp(aGas) != 0 {
		t.Fatal("A's unrelated Gas was stolen or charged")
	}
	if _, err = c.client.ReviewPSXT(c.ctx, packet, indexapi.Query{}, c.network, maker.v); !errors.Is(err, xapsdk.ErrPersonalSpent) {
		t.Fatal("spent maker offer not specifically rejected", err)
	}
	spendB := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(bob[0], 4), c.spend(bob[2], 4)}, Outputs: []txcore.OutputWitness{
		c.one(xr, big.NewInt(400), 1, 3), c.one(xr, big.NewInt(600), 1, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(bob[2], c.gasRef), fee), 1, 4),
	}, Sender: c.keys[4].SenderRecovery})
	_, bAfter := c.post(1, spendB)
	c.psxtHost(3, false)
	ag := c.gasCoins[0]
	gasMove := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(ag, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(ag, c.gasRef), selfFee), 1, 3)}})
	_, aMoved := c.post(0, gasMove)
	c.mature(aMoved[0])
	c.psxtHost(4, false)
	spendA := c.prepare(xapsdk.CompactRequest{Chain: 258, Inputs: []xapsdk.CompactSpend{c.spend(alice[1], 3), c.spend(aMoved[0], 3)}, Outputs: []txcore.OutputWitness{
		c.one(yr, big.NewInt(50), 1, 4), c.one(yr, big.NewInt(150), 1, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(aMoved[0], c.gasRef), fee), 1, 3),
	}})
	_, aAfter := c.post(1, spendA)
	c.business[0] = bAfter[0]
	c.business[1] = aAfter[1]
	c.gasCoins[1] = aAfter[2]
	delete(c.gasCoins, 0)
	c.psxtReport = map[string]any{"result": "PASS", "maker_offline": true, "maker_packet_unchanged": true, "chain": 258, "height": page.Height, "xap_bytes": len(completed.Bytes()), "offer_bytes": len(packet), "fee": wholeFee.String(), "unsold_basket_gas_returned": aGas.String(), "unrelated_root_change_safe": true, "both_recovered_and_respent": true, "native_satoshinet": false}
	t.Logf("REAL_PSXT_PASS: NoteID baskets; A offline; B pays fee=%s; unsold Gas=%s returned; restart/recovery/both re-spent; bytes=%d", wholeFee, aGas, len(completed.Bytes()))
}
