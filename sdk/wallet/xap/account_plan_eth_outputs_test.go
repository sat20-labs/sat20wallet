//go:build xap_plan_chain && xap_account_regtest

package xap_test

import (
	"encoding/hex"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// The later recipient is only present in the signed XAP outputs.
// Two independent authorizations compete for the same 25 birch.
func TestAccountPlanETHOutputs(t *testing.T) {
	ctx := t.Context()
	r := planFunded(t, nil, 1, newPlanPOS(t))
	g, n, f := r.g, r.native, r.f
	terms := acctTerms("xapbirch", 25)
	planLocalMint(t, r, terms)
	basket := func(gas, birch int64) []txcore.TieredPublicAsset {
		return []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(gas), Precision: acctGasPrec},
			{Ticker: terms.Ticker, Amount: big.NewInt(birch), Precision: terms.Precision}}
	}
	n.confirm(t, r.replay(t))
	deposit := payPlanItem(t, r, 128, true, "", basket(200, 25))
	claimPlanItem(t, r, deposit, "")
	r.ethThrough(t, 129)
	r.replay(t)
	recipient := func() common.Address {
		_, restore := offlineBTCAccount(t)
		addr, err := restore().EthereumAddress()
		planOK(t, err)
		return common.HexToAddress(addr)
	}
	a, b := recipient(), recipient()
	if a == b || a == g.payer || b == g.payer {
		t.Fatal("need three independent addresses")
	}
	op := accounteth.Instruction{Operation: envelope.Transfer, Assets: basket(30, 7), GasFee: acctGas(25),
		Additional: []accounteth.Recipient{{Address: b, Assets: basket(10, 13)}, {Address: b, Assets: basket(9, 5)}}}
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	q, err := r.c.ETHAccountFees(ctx, op, g.payer, a)
	planOK(t, err)
	nonce, err := indexapi.DecimalUint(q.Nonce)
	planOK(t, err)
	gas, err := indexapi.DecimalUint(q.EstimatedGas)
	planOK(t, err)
	sign := func(i accounteth.Instruction, seq uint64) (*xap.SignedEthereumCarrier, error) {
		budget := xap.EthereumFeeBudget{Nonce: seq, GasLimit: 120000, MaxPriorityFeePerGas: big.NewInt(1000000000), MaxFeePerGas: big.NewInt(5000000000), MaxFeeWei: big.NewInt(600000000000000)}
		return f.host.SignETHAccount(ctx, r.c, g.network, x, a, i, budget)
	}
	bad := op
	bad.GasFee = acctGas(24)
	if signed, err := sign(bad, nonce); err == nil || signed != nil {
		t.Fatal("unpriced last output")
	}
	bad = op
	bad.Additional = slices.Clone(op.Additional)
	bad.Additional[1].Address = [20]byte{19: 1}
	if signed, err := sign(bad, nonce); err == nil || signed != nil {
		t.Fatal("signed to a precompile in a later basket")
	}
	bad.Additional[1] = accounteth.Recipient{Address: b, Assets: basket(9, 6)}
	if signed, err := sign(bad, nonce); err == nil || signed != nil {
		t.Fatal("a late entry overdrew the asset")
	}
	first, err := sign(op, nonce)
	planOK(t, err)
	second, err := sign(op, nonce+1)
	planOK(t, err)
	ids := []string{}
	later := hex.EncodeToString(b[:])
	for j, signed := range []*xap.SignedEthereumCarrier{first, second} {
		h := uint64(130 + j)
		ack, err := r.c.BroadcastETHAccount(ctx, g.network, signed)
		planOK(t, err)
		if ack.Result != "submitted" || "0x"+ack.HostTxID != signed.HostTxID() || g.receipt(t, signed.HostTxID()) != h {
			t.Fatal("wrong multi-recipient inclusion")
		}
		ids = append(ids, ack.HostTxID)
		r.replay(t)
		got, err := r.c.ETHTransaction(ctx, ack.HostTxID)
		planOK(t, err)
		e := got.Event
		if e == nil || e.Invalid != "" || e.Height != h || e.GasUsed != gas || e.To != hex.EncodeToString(a[:]) ||
			!slices.Equal(e.Additional, []string{later, later}) || e.Result.Accepted() != (j == 0) ||
			e.Result.Minimum.Cmp(acctGas(25)) != 0 || e.Result.Fee.Cmp(acctGas(25)) != 0 || len(e.Result.Changes) != []int{13, 1}[j] {
			t.Fatalf("wrong host, fee or atomic result for ETH %d", h)
		}
		var original types.Transaction
		planOK(t, original.UnmarshalBinary(signed.Bytes()))
		t.Logf("ETH %d, three receipts and two assets, XAP calldata=%d B, signed host=%d B, fee=25 GAS, accepted=%t", h, len(original.Data()), len(signed.Bytes()), e.Result.Accepted())
	}
	check := func(run *planChainRun) {
		t.Helper()
		for _, item := range []struct {
			addr       common.Address
			gas, birch int64
		}{{a, 30, 7}, {b, 19, 18}, {g.payer, 101, 0}} {
			for _, v := range basket(item.gas, item.birch) {
				history, err := run.c.ETHTHistory(ctx, item.addr, v.Ticker, nil, 1)
				planOK(t, err)
				if history.Next == nil || len(history.Rows) != 1 || history.Rows[0].TxID != ids[0] || !history.Rows[0].Accepted ||
					!slices.Equal(history.Rows[0].Additional, []string{later, later}) {
					t.Fatal("lost an accepted output or repeated the event")
				}
				if item.addr != g.payer && (history.Rows[0].Received.Cmp(v.Amount) != 0 || history.Rows[0].Requested.Cmp(v.Amount) != 0) {
					t.Fatal("recipient statement included someone else's basket")
				}
				next, err := run.c.ETHTHistory(ctx, item.addr, v.Ticker, history.Next, 1)
				planOK(t, err)
				if next.Heads != history.Heads || next.Next != nil || len(next.Rows) != 1 || next.Rows[0].TxID != ids[1] || next.Rows[0].Accepted ||
					next.Rows[0].Sent.Sign() != 0 || next.Rows[0].Received.Sign() != 0 || next.Balance == nil || next.Balance.Spendable.Cmp(v.Amount) != 0 {
					t.Fatalf("wrong fee-only attempt or final %s balance", v.Ticker)
				}
			}
		}
		s, _, err := run.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if s.Ethereum.CollectedFees().Cmp(acctGas(50)) != 0 || s.Ethereum.Spendable.Cmp(acctGas(150)) != 0 {
			t.Fatal("late business failure must pay its fee but no principal")
		}
	}
	check(r)
	peer := r.peer(t)
	peer.native.follow(t, n)
	peer.replay(t)
	check(peer)
	r.dir = t.TempDir()
	r.reopenNative(t)
	check(r)
}
