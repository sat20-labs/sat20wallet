//go:build xap_account_regtest && xap_plan_chain

package xap_test

import (
	"bytes"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Count the SDK's actual requests, excluding initial recovery and receipt
// polling. Preserve the fixture's pinned instance and verification profile.
func paymentClient(t *testing.T, r *planChainRun) (*xap.IndexClient, func(), func(string, int)) {
	t.Helper()
	st := liveReady(t, r.f, r.c)
	var paths []string
	running := false
	sent := 0
	client, err := xap.NewIndexClient(r.endpoint, st.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		if running && req.URL.Path == "/v1/xap/broadcast" {
			sent++
		}
		if running && sent == 0 {
			paths = append(paths, req.URL.Path)
		}
		return http.DefaultTransport.RoundTrip(req)
	}))
	planOK(t, err)
	if r.native.semi != nil {
		client, err = client.WithNativeM(r.native.semi)
		planOK(t, err)
	}
	begin := func() { running = true }
	check := func(label string, limit int) {
		t.Helper()
		t.Logf("%s queries=%d broadcasts=%d %v", label, len(paths), sent, paths)
		if sent != 1 || len(paths) == 0 || len(paths) > limit {
			t.Fatal("unexpected payment network calls")
		}
	}
	return client, begin, check
}

// The payer and the offline recipient recover BTC funding from the same
// endpoint as the account ledger. Core is used by the fixture for funding,
// mining and replacing blocks, never to hand either wallet a prevout.
func TestAccountPlanFunding(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	f, net := r.f, &chaincfg.RegressionNetParams
	address, restore := offlineBTCAccount(t)
	script := acctScript(t, address, net)
	page := func(c *xap.IndexClient, address string, after *indexapi.BTCFundCursor, limit int) xap.BTCFundingPage {
		t.Helper()
		p, err := c.BTCFunding(ctx, address, after, limit)
		planOK(t, err)
		return p
	}
	stale := func(address string, after *indexapi.BTCFundCursor) {
		t.Helper()
		if after == nil {
			t.Fatal("missing funding continuation")
		}
		p, err := r.c.BTCFunding(ctx, address, after, 1)
		if !errors.Is(err, indexapi.ErrChanged) || len(p.Coins) != 0 || p.Next != nil {
			t.Fatalf("funding continuation survived a view change: %v", err)
		}
	}
	if p := page(r.c, address, nil, 1); p.Total != 0 || len(p.Coins) != 0 || p.Next != nil {
		t.Fatal("fresh wallet inherited unrelated funding")
	}
	first := page(r.c, f.addr, nil, indexapi.MaxItems)
	if first.Total <= indexapi.MaxItems || len(first.Coins) != indexapi.MaxItems || first.Next == nil {
		t.Fatalf("expected multiple pages of actual regtest coins, total=%d", first.Total)
	}
	last := page(r.c, f.addr, first.Next, indexapi.MaxItems)
	if last.Heads != first.Heads || last.Next != nil || len(first.Coins)+len(last.Coins) != first.Total {
		t.Fatal("incomplete funding pages")
	}
	var mature, young xap.BTCFundingCoin
	for _, u := range append(first.Coins, last.Coins...) {
		if !u.Coinbase {
			continue
		}
		switch u.Confirmations {
		case 99:
			young = u
		case 100:
			mature = u
		}
	}
	if young.TxID == "" || young.HostReady || !mature.HostReady || mature.Input.OutputIndex != 0 {
		t.Fatal("wrong Bitcoin coinbase maturity boundary")
	}
	request := func(c xap.BTCFundingCoin, n int64, dest string) xap.BTCAccountRequest {
		return xap.BTCAccountRequest{Instruction: oneTransfer("gas", acctGas(n).Int64(), acctGasPrec),
			Funding: []xap.BitcoinFeeInput{c.Input}, Recipients: []string{dest}, MaxCarrierBytes: acctMaxData,
			Budget: xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}}
	}
	if _, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, request(young, 100, address)); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("immature coinbase funding: %v", err)
	}
	give, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, request(mature, 100, address))
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, give, 116), acctGas(15), true)
	stale(f.addr, first.Next)
	coins := page(r.c, address, nil, 1)
	if coins.Total != 1 || len(coins.Coins) != 1 || coins.Coins[0].TxID != give.HostTxID() || coins.Coins[0].ValueSat != 330 {
		t.Fatal("expected only the carrier's recipient output")
	}
	balance := func(c *xap.IndexClient, height, gas, fee int64) indexapi.AccountStatus {
		t.Helper()
		s := acctReady(t, f, c, height)
		if acctBalance(t, c, s, script, "gas").Spendable.Cmp(acctGas(gas)) != 0 || s.Fees.Cmp(acctGas(fee)) != 0 {
			t.Fatalf("unexpected XAP balance or fee pool at %d", height)
		}
		return s
	}
	balance(r.c, 116, 100, 15)
	if _, err := r.c.SignBTCAccount(ctx, restore(), net, r.x, request(coins.Coins[0], 42, f.addr)); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("recipient dust alone funded the host transaction: %v", err)
	}
	var fundingID string
	f.node.call(t, ctx, "/wallet/xap-funder", "sendtoaddress", []any{address, 0.01}, &fundingID)
	acctBlocks(t, f, 1)
	balance(r.c, 117, 100, 15)
	pre := page(r.c, address, nil, 1)
	r.start(t)
	stale(address, pre.Next)
	peer := r.peer(t)
	r.native.confirm(t, r.replay(t))
	peer.native.follow(t, r.native)
	balance(r.c, 117, 100, 15)
	balance(peer.c, 117, 100, 15)
	observed := r.native.tip()
	readBoth := func(c *xap.IndexClient) (xap.BTCFundingCoin, *indexapi.BTCFundCursor) {
		t.Helper()
		p := page(c, address, nil, 1)
		if p.Total != 2 || len(p.Coins) != 1 || p.Next == nil {
			t.Fatal("missing first funding page")
		}
		q := page(c, address, p.Next, 1)
		if q.Total != 2 || len(q.Coins) != 1 || q.Next != nil || q.Heads != p.Heads {
			t.Fatal("missing second funding page")
		}
		for _, coin := range []xap.BTCFundingCoin{p.Coins[0], q.Coins[0]} {
			if coin.ValueSat == 1_000_000 {
				return coin, p.Next
			}
		}
		t.Fatal("missing native payment")
		return xap.BTCFundingCoin{}, nil
	}
	coin, cursor := readBoth(r.c)
	ordinary, err := r.c.BTCTransaction(ctx, coin.TxID)
	planOK(t, err)
	if !coin.HostReady || coin.TxID != fundingID || ordinary.Host.State != "mined" || ordinary.Confirmations != 1 ||
		ordinary.Host.Event != nil || !bytes.Equal(ordinary.Host.Original, coin.Input.PreviousTransaction) {
		t.Fatal("ordinary host transaction was misreported")
	}
	if _, err := r.c.ExternalEvent(ctx, r.x.Chain, coin.TxID, observed); !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("a funding-only transaction acquired an XAP event: %v", err)
	}
	originals, cuts := 0, 0
	observer := func(p *indexapi.PlanViewPage) error {
		if p.Request.BTCID != "" {
			originals++
		}
		if p.Request.Cut != nil {
			cuts++
		}
		return nil
	}
	reuse := planViewClient(t, r, observer)
	recoverGas := func(want int64, wantOriginals int) {
		t.Helper()
		originals, cuts = 0, 0
		reader := reuse.CaptureBalance()
		h, err := reader.BTCTHoldings(ctx, address, nil, indexapi.MaxItems)
		planOK(t, err)
		planOK(t, reader.KeepBalance(ctx))
		if len(h.Rows) != 1 || h.Rows[0].Spendable.Cmp(acctGas(want)) != 0 || originals != wantOriginals {
			t.Fatalf("BTC recovery at %d expected %d GAS and %d original reads, got %d rows, %d reads, %d cuts", h.Heads.Bitcoin.Height, want, wantOriginals, len(h.Rows), originals, cuts)
		}
		t.Logf("BTC recovery height=%d balance=%d originals=%d cuts=%d", h.Heads.Bitcoin.Height, want, originals, cuts)
	}
	recoverGas(100, 1)
	recoverGas(100, 0)
	req := request(coin, 42, f.addr)
	base, begin, checkCalls := paymentClient(t, r)
	scan := base.CaptureBalance()
	holdings, err := scan.BTCTHoldings(ctx, address, nil, indexapi.MaxItems)
	planOK(t, err)
	if len(holdings.Rows) != 1 || holdings.Rows[0].Spendable.Cmp(acctGas(100)) != 0 {
		t.Fatal("missing BTC balance")
	}
	planOK(t, scan.KeepBalance(ctx))
	begin()
	pay := base.ForTPayment()
	coinsNow := page(pay, address, nil, indexapi.MaxItems)
	if coinsNow.Heads != holdings.Heads || len(coinsNow.Coins) != 2 {
		t.Fatal("missing fee input")
	}
	signed, err := pay.SignBTCAccount(ctx, restore(), net, r.x, req)
	planOK(t, err)
	id := signed.HostTxID()
	unmined := func(c *xap.IndexClient, state string) {
		t.Helper()
		h, err := c.BTCTransaction(ctx, id)
		planOK(t, err)
		want := indexapi.ErrNotFound
		if state == "pending" {
			want = indexapi.ErrNotReady
		}
		if _, err := c.ExternalEvent(ctx, r.x.Chain, id, observed); !errors.Is(err, want) {
			t.Fatalf("wrong external observation for %s: %v", state, err)
		}
		if h.Host.State != state || h.Host.Block != nil || h.Confirmations != 0 || h.Host.Event != nil ||
			len(h.Host.Original) > 0 && !bytes.Equal(h.Host.Original, signed.Bytes()) {
			t.Fatalf("incorrect unconfirmed status, want %s", state)
		}
	}
	unmined(r.c, "unknown")
	result, err := pay.BroadcastBTCAccount(ctx, signed)
	planOK(t, err)
	if result.HostTxID != id || result.Result != "submitted" {
		t.Fatal("broadcast changed original")
	}
	checkCalls("BTC T", 3)
	stale(address, cursor)
	pending := func(height int64) {
		t.Helper()
		for _, c := range []*xap.IndexClient{r.c, peer.c} {
			balance(c, height, 100, 15)
			unmined(c, "pending")
			used, _ := readBoth(c)
			if used.HostReady || used.SpentBy != id || used.TxID != coin.TxID {
				t.Fatal("pending input was offered again")
			}
		}
		if _, err := r.c.SignBTCAccount(ctx, restore(), net, r.x, req); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("pending input could be signed again: %v", err)
		}
	}
	pending(117)
	inFlight := reuse.CaptureBalance()
	_, err = inFlight.BTCTHoldings(ctx, address, nil, indexapi.MaxItems)
	planOK(t, err)
	acctBlocks(t, f, 1)
	acctReady(t, f, r.c, 118)
	if err := inFlight.KeepBalance(ctx); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("recovery crossed a block boundary: %v", err)
	}
	if _, err := base.ForPayment(ctx); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("old payment snapshot survived new block %v", err)
	}
	mined := func(c *xap.IndexClient, height int64) indexapi.AccountEvent {
		t.Helper()
		s := balance(c, height, 43, 30)
		h, err := c.BTCTransaction(ctx, id)
		planOK(t, err)
		e := acctTx(t, c, s, id)
		checkAcctFee(t, e, acctGas(15), true)
		ext, err := c.ExternalEvent(ctx, r.x.Chain, id, observed)
		planOK(t, err)
		if ext.Seen || ext.Mature || ext.Successors != 0 || ext.Confirmations != 1 || ext.HostState != "mined" ||
			ext.Heads != h.Heads || ext.Block.Hash != e.Block.Hash || !reflect.DeepEqual(ext.Result, e.Result) {
			t.Fatal("host inclusion was confused with an earlier native observation")
		}
		if h.Host.State != "mined" || h.Confirmations != 1 || !bytes.Equal(h.Host.Original, signed.Bytes()) ||
			h.Host.Event == nil || !reflect.DeepEqual(*h.Host.Event, e) || h.Host.Block.Hash != s.Head.Hash {
			t.Fatal("signed original and canonical execution disagree")
		}
		p := page(c, address, nil, 10)
		if p.Total != 2 || len(p.Coins) != 2 {
			t.Fatal("wrong change after spending host funds")
		}
		var change bool
		for _, u := range p.Coins {
			if u.TxID == coin.TxID || !u.HostReady {
				t.Fatal("bad surviving host funds")
			}
			if u.TxID == id && u.ValueSat == signed.ChangeSat() {
				change = true
			}
		}
		if !change {
			t.Fatal("no re-spendable change")
		}
		return e
	}
	old := mined(r.c, 118)
	recoverGas(43, 0)
	mined(peer.c, 118)
	f.node.call(t, ctx, "", "invalidateblock", []any{old.Block.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	pending(118)
	recoverGas(100, 1)
	acctBlocks(t, f, 1)
	current := mined(peer.c, 119)
	r.dir = t.TempDir()
	r.start(t)
	reuse = planViewClient(t, r, observer)
	recoverGas(43, 1)
	if !reflect.DeepEqual(mined(r.c, 119), current) || current.Block.Hash == old.Block.Hash {
		t.Fatal("cold replay lost the replacement")
	}
	t.Logf("recovered %d confirmed P2TR outputs at 115, 99/100 maturity, unknown -> pending -> mined -> pending -> mined, cold sender 43 GAS, two fees total 30", first.Total)
}
