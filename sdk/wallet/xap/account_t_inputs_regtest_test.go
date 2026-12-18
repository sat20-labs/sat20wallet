//go:build xap_account_regtest

package xap_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

const btcTInputSat = 1_000

// Split real wallet change into distinct P2TR prevouts. Small parents fit
// sixteen times in one query. Larger parents exercise the byte budget first.
func btcTInputs(t *testing.T, f *btcRegFixture, source acctSpend, count int) ([]xap.BitcoinFeeInput, acctSpend) {
	t.Helper()
	return btcTOutputs(t, f, source, count, btcTInputSat)
}

func btcTOutputs(t *testing.T, f *btcRegFixture, source acctSpend, count int, sats int64) ([]xap.BitcoinFeeInput, acctSpend) {
	t.Helper()
	width := 32
	if count > 101 {
		width = 64
	}
	funds := make([]xap.BitcoinFeeInput, 0, count)
	for len(funds) < count {
		n := min(width, count-len(funds))
		prev := boundaryTx(t, source.prev)
		input := prev.TxOut[source.vout]
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: prev.TxHash(), Index: source.vout}, nil, nil))
		const fee = 10_000
		for range n {
			tx.AddTxOut(wire.NewTxOut(sats, f.script))
		}
		tx.AddTxOut(wire.NewTxOut(input.Value-int64(n)*sats-fee, f.script))
		p, err := psbt.NewFromUnsignedTx(tx)
		if err != nil {
			t.Fatal(err)
		}
		p.Inputs[0].NonWitnessUtxo, p.Inputs[0].WitnessUtxo = prev, input
		p, err = f.host.SignBitcoinPSBT(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := psbt.MaybeFinalizeAll(p); err != nil {
			t.Fatal(err)
		}
		final, err := psbt.Extract(p)
		if err != nil {
			t.Fatal(err)
		}
		raw := boundaryBytes(t, final)
		var id string
		f.node.call(t, context.Background(), "", "sendrawtransaction", []any{hex.EncodeToString(raw)}, &id)
		if id != final.TxHash().String() {
			t.Fatal("unexpected native funding transaction")
		}
		for i := range n {
			funds = append(funds, xap.BitcoinFeeInput{PreviousTransaction: raw, OutputIndex: uint32(i)})
		}
		source = acctSpend{prev: raw, vout: uint32(n)}
	}
	acctBlocks(t, f, 1)
	return funds, source
}

func TestAccountBTCRegtestTInputSize(t *testing.T) {
	f, xctx, base, peer, spend := setupAccountGas(t, nil)
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	to, restore := offlineBTCAccount(t)
	recipient := acctScript(t, to, net)
	signs := 0
	w, err := xap.NewHostWallet(&observingPersonalWallet{Wallet: f.root, calls: &signs}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Attach counters to this fixture's live endpoint only. All responses
	// come from the real Indexer, including the view change between batches.
	var addr string
	trace := &httptrace.ClientTrace{GetConn: func(host string) { addr = host }}
	start, err := base.AccountStatus(httptrace.WithClientTrace(ctx, trace))
	if err != nil || !start.Ready || addr == "" {
		t.Fatalf("fixture account status: %v", err)
	}
	var batches []int
	var beforeSecond func()
	var lostReceipt *indexapi.BroadcastResponse
	submits := 0
	client, err := xap.NewIndexClient("http://"+addr, start.Instance, xapRoundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/xap/host/fees":
			body, err := r.GetBody()
			if err != nil {
				return nil, err
			}
			defer body.Close()
			var q indexapi.FeeRequest
			if err := json.NewDecoder(body).Decode(&q); err != nil {
				return nil, err
			}
			if q.HostQuery != start.HostQuery || q.Validate() != nil {
				return nil, indexapi.ErrRequest
			}
			batches = append(batches, len(q.Inputs))
			if len(batches) == 2 && beforeSecond != nil {
				beforeSecond()
			}
		case "/v1/xap/broadcast":
			submits++
			if lostReceipt != nil {
				// Let the actual Indexer submit to Core, then lose only
				// the response on the way back to the SDK.
				resp, err := http.DefaultTransport.RoundTrip(r)
				if err != nil {
					return nil, err
				}
				defer resp.Body.Close()
				if err := json.NewDecoder(resp.Body).Decode(lostReceipt); err != nil {
					return nil, err
				}
				return nil, io.ErrUnexpectedEOF
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	}))
	if err != nil {
		t.Fatal(err)
	}
	initial := acctBalance(t, base, start, f.script, "gas").Spendable
	var txids []string
	check := func(t *testing.T, c *xap.IndexClient, height int64) {
		t.Helper()
		status := acctReady(t, f, c, height)
		paid := int64(len(txids))
		if new(big.Int).Sub(status.Fees, start.Fees).Cmp(acctGas(15*paid)) != 0 ||
			acctBalance(t, c, status, recipient, "gas").Spendable.Cmp(acctGas(10*paid)) != 0 ||
			acctBalance(t, c, status, f.script, "gas").Spendable.Cmp(new(big.Int).Sub(initial, acctGas(25*paid))) != 0 {
			t.Fatalf("payment or fee counted incorrectly after %d transfers", paid)
		}
		event := acctTx(t, c, status, txids[paid-1])
		if event.Block != status.Head || event.TxID != txids[paid-1] {
			t.Fatal("latest payment does not match its confirmed position")
		}
		checkAcctFee(t, event, acctGas(15), true)
	}

	var spent xap.BitcoinFeeInput
	for _, n := range []int{16, 17, 100, 101, 252, 253, 303, 304} {
		if !t.Run(strconv.Itoa(n), func(t *testing.T) {
			funds, next := btcTInputs(t, f, spend, n)
			spend = next
			liveReady(t, f, base)
			req := acctReq(spend, oneTransfer("gas", 1000, acctGasPrec), []string{to})
			req.Funding = funds
			req.Budget = xap.BitcoinFeeBudget{FeeSat: 200 * int64(n), MaxFeeSat: 200 * int64(n)}
			reject := func(bad xap.BTCAccountRequest, want error, reads ...int) {
				t.Helper()
				batches, signs = nil, 0
				signed, err := client.SignBTCAccount(ctx, w, net, xctx, bad)
				if signed != nil || err == nil || want != nil && !errors.Is(err, want) ||
					!slices.Equal(batches, reads) || signs != 0 || submits != len(txids) {
					t.Fatalf("unexpected preflight: err=%v reads=%v signs=%d submits=%d", err, batches, signs, submits)
				}
				t.Logf("rejected before signing: %v batches=%v", err, batches)
			}
			if n == 17 {
				bad := req
				bad.Funding = slices.Clone(req.Funding)
				bad.Funding[16] = funds[0]
				reject(bad, nil)
				bad.Funding[16] = spent
				reject(bad, indexapi.ErrNotReady, 16, 1)
				beforeSecond = func() {
					acctBlocks(t, f, 1)
					liveReady(t, f, base)
				}
				reject(req, indexapi.ErrChanged, 16, 1)
				beforeSecond = nil
			}
			if n == 304 {
				// The same inputs fit only when the native change output
				// is absent. Both variants use an explicit fee budget.
				reject(req, indexapi.ErrTooLarge)
				if signed, err := xap.SignBTCAccount(ctx, w, net, xctx, req); signed != nil || !errors.Is(err, indexapi.ErrTooLarge) || signs != 0 {
					t.Fatalf("local oversized transaction: err=%v signs=%d", err, signs)
				}
				fee := int64(n)*btcTInputSat - 330
				req.Budget = xap.BitcoinFeeBudget{FeeSat: fee, MaxFeeSat: fee}
			}

			head := liveReady(t, f, base).Head
			batches, signs = nil, 0
			online, err := client.SignBTCAccount(ctx, w, net, xctx, req)
			if err != nil || online == nil || signs != 1 || submits != len(txids) {
				t.Fatalf("online: inputs=%d signs=%d submits=%d err=%v", n, signs, submits, err)
			}
			seen := 0
			for _, size := range batches {
				seen += size
			}
			if seen != n || n <= 101 && len(batches) != (n+15)/16 || n > 101 && len(batches) <= (n+15)/16 {
				t.Fatalf("unexpected funding batches for %d inputs: %v", n, batches)
			}
			local, err := xap.SignBTCAccount(ctx, f.host, net, xctx, req)
			if err != nil || local == nil {
				t.Fatalf("local: inputs=%d err=%v", n, err)
			}
			if online.HostTxID() != local.HostTxID() || online.VBytes() != local.VBytes() {
				t.Fatal("online and local signers produced different transactions")
			}
			raw := online.Bytes()
			tx := boundaryTx(t, raw)
			stripped := tx.SerializeSizeStripped()
			weight := stripped*3 + len(raw)
			if len(tx.TxIn) != n || len(raw) != stripped+2+66*n || len(raw) > indexapi.MaxSignedTransactionBytes ||
				online.VBytes() != int64((weight+3)/4) || len(local.Bytes()) != len(raw) {
				t.Fatalf("wrong signed size: inputs=%d raw=%d stripped=%d vB=%d", n, len(raw), stripped, online.VBytes())
			}
			if n == 304 && (online.ChangeSat() != 0 || len(raw)+wire.NewTxOut(1, f.script).SerializeSize() <= indexapi.MaxSignedTransactionBytes) {
				t.Fatal("fixture did not straddle the signed transaction size budget")
			}
			boundaryAllowed(t, f, raw, true)
			if liveReady(t, f, peer).Head != head {
				t.Fatal("account views differ before broadcast")
			}
			if n == 101 {
				var actual indexapi.BroadcastResponse
				lostReceipt = &actual
				receipt, err := client.BroadcastBTCAccount(ctx, online)
				lostReceipt = nil
				if !errors.Is(err, xap.ErrBroadcastUnknown) || receipt.Result != "unknown" || receipt.HostTxID != online.HostTxID() ||
					actual.Validate(start.HostQuery) != nil || actual.Result != "submitted" || actual.HostTxID != receipt.HostTxID ||
					!f.node.inMempool(t, ctx, receipt.HostTxID) {
					t.Fatalf("lost receipt: SDK=%v Core=%v err=%v", receipt.Result, actual.Result, err)
				}
				q := indexapi.AccountQuery{HostQuery: start.HostQuery, Head: head, TxID: receipt.HostTxID}
				if _, err := client.AccountRead(ctx, indexapi.AccountTxPath, q); !errors.Is(err, indexapi.ErrNotFound) {
					t.Fatalf("unconfirmed payment appeared in confirmed history: %v", err)
				}
				acctBlocks(t, f, 1)
				t.Logf("lost receipt retained txid=%s, no automatic resubmission", receipt.HostTxID)
			} else {
				checkAcctFee(t, sendAcct(t, f, client, online, int(head.Height+1)), acctGas(15), true)
			}
			txids = append(txids, online.HostTxID())
			if submits != len(txids) || signs != 1 {
				t.Fatalf("unexpected submission count=%d signs=%d", submits, signs)
			}
			check(t, base, head.Height+1)
			check(t, peer, head.Height+1)
			spent = funds[0]
			t.Logf("inputs=%d batches=%v bytes=%d weight=%d vB=%d submits=1 fee=15 GAS height=%d",
				n, batches, len(raw), weight, online.VBytes(), head.Height+1)
		}) {
			return
		}
	}
	end := liveReady(t, f, base)
	receipts, stop := liveStart(t, f, xctx, start.Rules.GasTxID, t.TempDir())
	check(t, receipts, end.Head.Height)
	stop()
	recovered := restore()
	if recovered.Address() != to {
		t.Fatal("restored a different recipient")
	}
	returnReq := btcTRecoveredPayment(t, f, client, end, recovered, txids)
	batches = nil
	back, err := client.SignBTCAccount(ctx, recovered, net, xctx, returnReq)
	if err != nil || !slices.Equal(batches, []int{4, 1, 1, 1, 1}) {
		t.Fatalf("recovered payment: batches=%v err=%v", batches, err)
	}
	checkAcctFee(t, sendAcct(t, f, client, back, int(end.Head.Height+1)), acctGas(15), true)
	if submits != len(txids)+1 {
		t.Fatalf("unexpected total broadcasts: %d", submits)
	}
	cold, _ := liveStart(t, f, xctx, start.Rules.GasTxID, t.TempDir())
	final := liveReady(t, f, base)
	for _, c := range []*xap.IndexClient{base, peer, cold} {
		s := acctReady(t, f, c, end.Head.Height+1)
		collected := new(big.Int).Sub(s.Fees, start.Fees)
		if s.Head != final.Head || collected.Cmp(acctGas(135)) != 0 ||
			acctBalance(t, c, s, recipient, "gas").Spendable.Sign() != 0 ||
			new(big.Int).Add(acctBalance(t, c, s, f.script, "gas").Spendable, collected).Cmp(initial) != 0 {
			t.Fatal("balances or fee pool disagree after recipient spent the recovered GAS")
		}
		checkAcctFee(t, acctTx(t, c, s, back.HostTxID()), acctGas(15), true)
	}
	for _, id := range txids {
		checkAcctFee(t, acctTx(t, cold, final, id), acctGas(15), true)
	}
	t.Logf("two live Indexers and empty-store replay agree on %d receipts + 65 GAS returned, fees=135 GAS", len(txids))
}

// Reconstruct the recipient's T balance from its own history. The caller
// selects native funding separately from the fixture's confirmed outputs.
func btcTRecoveredPayment(t *testing.T, f *btcRegFixture, client *xap.IndexClient, s indexapi.AccountStatus,
	w *xap.HostWallet, expected []string) xap.BTCAccountRequest {
	t.Helper()
	ctx := context.Background()
	script := acctScript(t, w.Address(), &chaincfg.RegressionNetParams)
	q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: hex.EncodeToString(script), Ticker: "gas", Limit: 3}
	total := new(big.Int)
	var funds []xap.BitcoinFeeInput
	for {
		page, err := client.AccountRead(ctx, indexapi.AccountHistoryPath, q)
		if err != nil || len(page.Events) == 0 {
			t.Fatalf("recipient history after %d payments: %v", len(funds), err)
		}
		for _, event := range page.Events {
			if len(funds) >= len(expected) || event.TxID != expected[len(funds)] || event.Operation != envelope.Transfer {
				t.Fatalf("missing or out-of-order receipt: %s", event.TxID)
			}
			checkAcctFee(t, event, acctGas(15), true)
			for _, change := range event.Result.Changes {
				if change.Owner == q.Owner && change.DeployID == s.Rules.GasTxID {
					total.Add(total, change.Delta)
				}
			}
			var encoded string
			f.node.call(t, ctx, "", "getrawtransaction", []any{event.TxID, false}, &encoded)
			raw, err := hex.DecodeString(encoded)
			if err != nil || boundaryTx(t, raw).TxHash().String() != event.TxID {
				t.Fatalf("missing original receipt transaction %s", event.TxID)
			}
			funds = append(funds, xap.BitcoinFeeInput{PreviousTransaction: raw, OutputIndex: 0})
		}
		if page.Next == "" {
			break
		}
		q.After = page.Next
	}
	if len(funds) != len(expected) || total.Cmp(acctGas(80)) != 0 || total.Cmp(acctBalance(t, client, s, script, "gas").Spendable) != 0 {
		t.Fatalf("recipient recovered %d receipts, %s minimum units", len(funds), total)
	}
	return xap.BTCAccountRequest{
		Instruction: oneTransfer("gas", new(big.Int).Sub(total, acctGas(15)).Int64(), acctGasPrec),
		Funding:     funds, Recipients: []string{f.addr}, MaxCarrierBytes: acctMaxData,
		Budget: xap.BitcoinFeeBudget{FeeSat: 1600, MaxFeeSat: 1600},
	}
}
