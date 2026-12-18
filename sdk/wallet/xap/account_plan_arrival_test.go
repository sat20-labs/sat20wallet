//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"testing"

	eth "github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Deliver real, already approved native blocks to an independent node
// while both host tips remain fixed. The first ETH attempt is in E, the
// second in E+1. Only the latter may benefit from a late registration.
func checkLateETHReceipts(t *testing.T, r *planChainRun, originals []xap.ETHAccountStatus, to eth.Address) {
	t.Helper()
	if len(originals) != 2 || originals[0].Event == nil || originals[1].Event == nil || originals[0].Event.Height != 129 || originals[1].Event.Height != 130 {
		t.Fatal("expected exactly two ETH originals at E and E+1")
	}
	lag := r.peer(t)
	defer lag.stop()
	ctx, c, payer := t.Context(), lag.c, r.g.payer
	var cursor *xap.ETHTCursor
	next := uint64(32)
	check := func(height uint64, deposits int, left, received, fee, transit int64) {
		t.Helper()
		liveReady(t, lag.f, c)
		total, h, err := c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if height != next || h.Native != lag.native.tip() || h.Native.Height != height ||
			h.Bitcoin != originals[1].Heads.Bitcoin || h.Ethereum != originals[1].Heads.Ethereum ||
			total.Native.Cmp(acctGas(75)) != 0 || total.Bitcoin.InTransit.Cmp(acctGas(transit)) != 0 ||
			total.Ethereum.Spendable.Cmp(acctGas(left+received)) != 0 || total.Ethereum.PendingFees.Cmp(acctGas(fee)) != 0 ||
			total.Ethereum.MatureFees.Sign() != 0 {
			t.Fatalf("wrong historical hosts, principal or fee at S=%d", height)
		}
		next++
		if cursor != nil {
			stale, err := c.ETHTHistory(ctx, payer, "gas", cursor, 1)
			if !errors.Is(err, indexapi.ErrChanged) || len(stale.Rows) != 0 || stale.Balance != nil {
				t.Fatalf("ETH statement crossed a native registration at %d: %v", height, err)
			}
		}
		for i, original := range originals {
			got, err := c.ETHTransaction(ctx, original.Event.TxID)
			planOK(t, err)
			if got.Heads != h || !reflect.DeepEqual(got.Host, original.Host) || got.Event == nil {
				t.Fatal("native catch-up changed the host receipt")
			}
			if i == 1 && deposits == 0 {
				if got.Event.Result.Accepted() || got.Event.Result.FeeFailure != "insufficient spendable T GAS" ||
					got.Event.Result.Fee.Sign() != 0 || len(got.Event.Result.Changes) != 0 {
					t.Fatal("ETH payment changed balances before the native source was available")
				}
			} else if !reflect.DeepEqual(got.Event, original.Event) {
				t.Fatalf("native replay changed ETH execution at %d", original.Event.Height)
			}
		}
		a, err := c.ETHTHistory(ctx, payer, "gas", nil, 1)
		planOK(t, err)
		if a.Heads != h || a.Next == nil || a.Balance != nil || len(a.Rows) != 1 || a.Rows[0].Accepted || len(a.Deposits) != 0 {
			t.Fatal("E used a registration before its block end")
		}
		cursor = a.Next
		b, err := c.ETHTHistory(ctx, payer, "gas", cursor, 1)
		planOK(t, err)
		if b.Heads != h || b.Next != nil || len(b.Rows) != 1 || b.Rows[0].Accepted != (fee > 0) ||
			b.Balance == nil || b.Balance.Spendable.Cmp(acctGas(left)) != 0 || len(b.Deposits) != deposits {
			t.Fatalf("wrong replayed E+1 result at S=%d", height)
		}
		for i, deposit := range b.Deposits {
			if deposit.ETHAt != 129 || deposit.Amount.Cmp(acctGas([]int64{2, 1000, 2}[i])) != 0 {
				t.Fatal("wrong same-E registration order")
			}
		}
		dest, err := c.ETHBalance(ctx, to, "gas")
		planOK(t, err)
		if dest.Spendable.Cmp(acctGas(received)) != 0 {
			t.Fatal("wrong recipient amount during catch-up")
		}
		t.Logf("S=%d ETH=130: %d credits at E, payer %d, recipient %d, ETH fee %d, BTC in transit %d", height, deposits, left, received, fee, transit)
	}
	lag.native.followBlocks(t, r.native, func(b *btcutil.Block) {
		switch b.Height() {
		case 33:
			check(32, 0, 0, 0, 0, 1004)
		case 34:
			check(33, 2, 962, 25, 15, 2)
		}
	})
	check(34, 3, 964, 25, 15, 0)
}

// Only the payment address is available after reopening the wallet. A
// one-event page can contain no exports, or a single multi-item debit.
func recoverPlanExports(t *testing.T, c *xap.IndexClient, address string) ([]xap.BTCExportStatus, *xap.BTCExportCursor) {
	t.Helper()
	ctx := t.Context()
	first, err := c.BTCExportHistory(ctx, address, nil, 1)
	planOK(t, err)
	if first.Next == nil || len(first.Rows) != 0 {
		t.Fatal("expected the initial deployment before any cross-chain transfer")
	}
	var rows []xap.BTCExportStatus
	for next := first.Next; next != nil; {
		page, err := c.BTCExportHistory(ctx, address, next, 1)
		planOK(t, err)
		if first.Heads != page.Heads || len(page.Rows) > 1 {
			t.Fatal("export discovery crossed a view or duplicated a source")
		}
		rows = append(rows, page.Rows...)
		next = page.Next
	}
	return rows, first.Next
}

func rejectExportCursor(t *testing.T, c *xap.IndexClient, address string, after *xap.BTCExportCursor) {
	t.Helper()
	page, err := c.BTCExportHistory(t.Context(), address, after, 1)
	if !errors.Is(err, indexapi.ErrChanged) || len(page.Rows) != 0 || page.Next != nil {
		t.Fatalf("export history crossed a view: %v", err)
	}
}

// Keep the BTC source and the approved native block fixed. Replace the
// target's credit and payment blocks, then explicitly submit the same
// signed payment on the new branch.
func TestAccountPlanTargetReplay(t *testing.T) {
	r, source, member := registerPlanGas(t, 40, true, "")
	ctx, n, g := t.Context(), r.native, r.g
	host := source.HostTxID
	p, err := r.c.TrackBTCExport(ctx, host, 0)
	planOK(t, err)
	if !p.Mature || p.Successors != 6 || p.Delivered() || p.Registration == nil ||
		p.Registration.Native != n.tip() || p.Registration.TxID != member.TxHash().String() ||
		p.Registration.ETHAt != 129 || p.FirstSpend != 130 || p.Heads.Ethereum.Height != 1 {
		t.Fatal("target settlement was not scheduled from the approved native block")
	}
	reg := *p.Registration
	at := reg.ETHAt
	r.ethThrough(t, at)
	peer := r.peer(t)
	peer.native.follow(t, n)
	observers := []*planChainRun{r, peer}

	_, restore := offlineBTCAccount(t)
	addr, err := restore().EthereumAddress()
	planOK(t, err)
	to := eth.HexToAddress(addr)
	op := accounteth.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15),
		Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(25), Precision: acctGasPrec}}}
	q, err := r.c.ETHAccountFees(ctx, op, g.payer, to)
	planOK(t, err)
	nonce, err := indexapi.DecimalUint(q.Nonce)
	planOK(t, err)
	budget := xap.EthereumFeeBudget{Nonce: nonce, GasLimit: 120000, MaxPriorityFeePerGas: big.NewInt(1000000000),
		MaxFeePerGas: big.NewInt(5000000000), MaxFeeWei: big.NewInt(600000000000000)}
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	raw, err := r.f.host.SignETHAccount(ctx, r.c, g.network, x, to, op, budget)
	planOK(t, err)
	before := n.submits.Load()
	send := func(height uint64) {
		t.Helper()
		ack, err := r.c.BroadcastETHAccount(ctx, g.network, raw)
		planOK(t, err)
		if ack.Result != "submitted" || "0x"+ack.HostTxID != raw.HostTxID() || g.receipt(t, raw.HostTxID()) != height {
			t.Fatalf("changed original or unexpected ETH inclusion at %d", height)
		}
	}
	check := func(run *planChainRun, height uint64, paid bool) indexapi.TransactionBlock {
		t.Helper()
		c := run.c
		liveReady(t, run.f, c)
		now, err := c.TrackBTCExport(ctx, host, 0)
		planOK(t, err)
		incoming, err := c.ETHTDeposits(ctx, g.payer, nil, 1)
		planOK(t, err)
		if incoming.Total != 1 || incoming.Next != nil || len(incoming.Rows) != 1 || incoming.Heads != now.Heads ||
			!reflect.DeepEqual(incoming.Rows[0], now) {
			t.Fatal("address lookup and source lookup disagree on ETH delivery")
		}
		if now.Heads.Ethereum.Height != height || now.Heads.Native != reg.Native || now.Heads.Bitcoin != p.Heads.Bitcoin ||
			!now.Delivered() || now.Ethereum == nil || now.Ethereum.Height != at || now.Native != nil ||
			now.FirstSpend != at+1 || now.Registration == nil || *now.Registration != reg || now.XAPTxID != source.XAPTxID {
			t.Fatalf("different source, registration or ETH arrival at %d", height)
		}
		left, amount, fee := int64(40), int64(0), int64(0)
		st, err := c.ETHTransaction(ctx, raw.HostTxID())
		planOK(t, err)
		if st.Heads != now.Heads {
			t.Fatal("source and payment use different views")
		}
		if paid {
			left, amount, fee = 0, 25, 15
			if st.Host.State != "mined" || st.Event == nil || st.Event.Height != height || !st.Event.Result.Accepted() ||
				!bytes.Equal(st.Host.Original, raw.Bytes()) || st.Event.Result.Fee.Cmp(acctGas(fee)) != 0 {
				t.Fatal("wrong confirmed payment or fee")
			}
		} else if st.Event != nil || st.Host.Block != nil || st.Host.State != "unknown" && st.Host.State != "pending" {
			t.Fatal("payment survived without its block")
		}
		history, err := c.ETHTHistory(ctx, g.payer, "gas", nil, 2)
		planOK(t, err)
		if history.Heads != now.Heads || history.Next != nil || history.Balance == nil || history.Balance.Spendable.Cmp(acctGas(left)) != 0 ||
			len(history.Deposits) != 1 || history.Deposits[0].PlanReceipt != reg || history.Deposits[0].Amount.Cmp(acctGas(40)) != 0 ||
			paid && (len(history.Rows) != 1 || history.Rows[0].TxID != st.Event.TxID) || !paid && len(history.Rows) != 0 {
			t.Fatal("a branch change lost or duplicated the 40 GAS deposit or its payment")
		}
		flows, err := c.AccountTransfers(ctx, accounteth.Chain, "gas", nil, 1)
		planOK(t, err)
		if flows.Heads != now.Heads || flows.Next != nil || flows.Total != len(flows.Rows) ||
			!paid && flows.Total != 0 || paid && (flows.Total != 1 || flows.Rows[0].TxID != st.Event.TxID ||
			flows.Rows[0].Block != *st.Host.Block || flows.Rows[0].Fee.Cmp(acctGas(15)) != 0 ||
			len(flows.Rows[0].Payments) != 1 || flows.Rows[0].Payments[0].Amount.Cmp(acctGas(25)) != 0) {
			t.Fatal("ETH transfer history counted a deposit, detached payment or duplicate")
		}
		dest, err := c.ETHBalance(ctx, to, "gas")
		planOK(t, err)
		totals, h, err := c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if h != now.Heads || dest.Spendable.Cmp(acctGas(amount)) != 0 || totals.Native.Sign() != 0 ||
			totals.Bitcoin.InTransit.Sign() != 0 || totals.Ethereum.Spendable.Cmp(acctGas(left+amount)) != 0 ||
			totals.Ethereum.PendingFees.Cmp(acctGas(fee)) != 0 || totals.Ethereum.MatureFees.Sign() != 0 {
			t.Fatal("branch change altered supply or left an extra fee")
		}
		s, err := c.AccountStatus(ctx)
		planOK(t, err)
		if !s.Ready || s.Fees == nil || s.Fees.Cmp(acctGas(15+wantCrossFee)) != 0 {
			t.Fatal("ETH replay changed the BTC source fee")
		}
		return *now.Ethereum
	}
	old := check(r, at, false)
	if check(peer, at, false) != old {
		t.Fatal("independent nodes disagree on E")
	}
	send(at + 1)
	for _, run := range observers {
		if check(run, at+1, true) != old {
			t.Fatal("depleting the account erased or changed its original credit")
		}
	}
	t.Log("ETH E=129 credited 40 GAS, E+1 sent 25 and charged 15, both nodes recovered the spent deposit")
	sources, cursor := recoverPlanExports(t, r.c, r.f.addr)
	if len(sources) != 1 || sources[0].Event.TxID != host || len(sources[0].Receipts) != 1 || sources[0].Receipts[0] != reg {
		t.Fatal("address recovery lost the original debit after ETH payment")
	}

	var ignored any
	regtestRPC(t, g.url, "debug_setHead", []any{fmt.Sprintf("0x%x", at-1)}, false, &ignored)
	for _, run := range observers {
		s, err := run.c.AccountStatus(ctx)
		planOK(t, err)
		if s.Ready || s.Reason != "indexing_or_reorganizing" || s.Fees != nil {
			t.Fatal("short ETH prefix published an account view")
		}
		if v, err := run.c.TrackBTCExport(ctx, host, 0); !errors.Is(err, indexapi.ErrNotReady) || v.Delivered() {
			t.Fatalf("old arrival exposed during ETH rollback: %v", err)
		}
		if _, err := run.native.ready(); !errors.Is(err, chainview.ErrNotReady) {
			t.Fatalf("native approval available during ETH rollback: %v", err)
		}
	}
	// The dev funder replaces the marker at E without advancing the
	// payment account nonce. E+1 is now an empty marker.
	var dev []string
	regtestRPC(t, g.url, "eth_accounts", []any{}, false, &dev)
	if len(dev) == 0 {
		t.Fatal("missing Geth funder")
	}
	var txid string
	regtestRPC(t, g.url, "eth_sendTransaction", []any{map[string]string{
		"from": dev[0], "to": g.payer.Hex(), "value": "0x0", "gas": "0x5208"}}, false, &txid)
	if g.receipt(t, txid) != at {
		t.Fatal("unexpected replacement position")
	}
	r.ethThrough(t, at+1)
	rejectExportCursor(t, r.c, r.f.addr, cursor)
	replaced := check(r, at+1, false)
	if replaced == old || check(peer, at+1, false) != replaced || n.submits.Load() != before+1 {
		t.Fatal("expected a new E block, restored balance and no automatic submission")
	}
	cut := indexapi.ExternalCut{Chain: accounteth.Chain, Native: reg.Native, Block: old}
	for _, run := range observers {
		if _, err := run.c.ExternalPosition(ctx, cut); !errors.Is(err, indexapi.ErrChanged) {
			t.Fatalf("detached arrival hash accepted: %v", err)
		}
	}
	send(at + 2)
	for _, run := range observers {
		if check(run, at+2, true) != replaced {
			t.Fatal("payment resubmission changed the credit block")
		}
	}
	r.dir = t.TempDir()
	r.start(t)
	if check(r, at+2, true) != replaced || n.submits.Load() != before+2 {
		t.Fatal("empty index replay changed the deposit or submitted an original")
	}
	t.Log("replacement E restored 40 with no stale charge, explicit same original at 131 settled once, empty index replay matched")
}
