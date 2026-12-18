//go:build xap_account_regtest && xap_plan_chain

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// The two issuers sign independently before either owns the ticker.
// Reverse just the original host order. The ETH projection must follow
// the winner and both verified fees must be charged once on each branch.
func TestAccountPlanDeployment(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	f, c, net := r.f, r.c, &chaincfg.RegressionNetParams
	other, err := xap.NewHostWallet(f.root, 1)
	planOK(t, err)
	script := acctScript(t, other.Address(), net)
	pay, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(r.spend,
		oneTransfer("gas", acctGas(11000).Int64(), acctGasPrec), []string{other.Address()}))
	planOK(t, err)
	sent := sendAcct(t, f, c, pay, 116)
	checkAcctFee(t, sent, acctGas(15), true)
	second := acctFundRecipient(t, f, other.Address(), script, 117, c)
	const ticker = "xapdual"
	one := acctTerms(ticker, 100)
	two := acctTerms(ticker, 50)
	two.SelfMint, two.MintChain = false, accounteth.Chain
	a, err := c.SignBTCAccount(ctx, f.host, net, r.x, acctReq(acctChange(t, f, pay),
		accountbtc.Instruction{Operation: envelope.Deploy, Terms: &one, GasFee: acctGas(10000)}))
	planOK(t, err)
	req := acctReq(second, accountbtc.Instruction{Operation: envelope.Deploy, Terms: &two, GasFee: acctGas(10007)})
	req.Funding = append([]xap.BitcoinFeeInput{{PreviousTransaction: pay.Bytes(), OutputIndex: 0}}, req.Funding...)
	b, err := c.SignBTCAccount(ctx, other, net, r.x, req)
	planOK(t, err)
	for _, tx := range []*xap.SignedBTCAccount{a, b} {
		resp, err := c.BroadcastBTCAccount(ctx, tx)
		planOK(t, err)
		if resp.Result != "submitted" || resp.HostTxID != tx.HostTxID() {
			t.Fatal("deployment submission changed the signed transaction")
		}
	}
	mine := func(first, second string) {
		t.Helper()
		f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{first, second}}, nil)
	}
	check := func(c *xap.IndexClient, btcFirst bool) indexapi.Frontier {
		t.Helper()
		s := acctReady(t, f, c, 118)
		left, err := c.BTCTransaction(ctx, a.HostTxID())
		planOK(t, err)
		right, err := c.BTCTransaction(ctx, b.HostTxID())
		planOK(t, err)
		if left.Heads != right.Heads || left.Host.Event == nil || right.Host.Event == nil ||
			!bytes.Equal(left.Host.Original, a.Bytes()) || !bytes.Equal(right.Host.Original, b.Bytes()) ||
			len(left.Host.Prevouts) != 1 || len(right.Host.Prevouts) != 2 || right.Host.Prevouts[0].Value != 330 ||
			right.Host.Prevouts[1].Value != 1000000 || !bytes.Equal(right.Host.Prevouts[1].Script, script) {
			t.Fatal("deployment lost its signed bytes or ordered historical inputs")
		}
		x, y := left.Host.Event, right.Host.Event
		if x.Block != s.Head || y.Block != s.Head || x.FeePayer != hex.EncodeToString(f.script) || y.FeePayer != hex.EncodeToString(script) ||
			x.Result.Fee.Cmp(acctGas(10000)) != 0 || y.Result.Fee.Cmp(acctGas(10007)) != 0 ||
			y.Result.Minimum.Cmp(acctGas(10000)) != 0 || s.Fees.Cmp(acctGas(20022)) != 0 ||
			acctBalance(t, c, s, script, "gas").Spendable.Cmp(acctGas(993)) != 0 {
			t.Fatal("wrong issuer, voluntary fee or aggregate debit")
		}
		winner, loser, batch := x, y, int64(100)
		if !btcFirst {
			winner, loser, batch = y, x, 50
		}
		if winner.Position != 1 || loser.Position != 2 || !winner.Result.Accepted() || loser.Result.Accepted() ||
			loser.Result.Registration != nil || len(loser.Result.Outcomes) != 1 ||
			loser.Result.Outcomes[0].Reason != "ticker already deployed" || len(loser.Result.Changes) != 1 {
			t.Fatal("first accepted deploy did not win the canonical ticker")
		}
		supply, heads, err := c.AccountSupply(ctx, ticker)
		planOK(t, err)
		row, err := c.ETHBalance(ctx, r.g.payer, ticker)
		planOK(t, err)
		if heads != left.Heads || supply.Asset.TxID != winner.TxID || supply.Asset.Issuer != winner.FeePayer ||
			supply.Asset.Terms.MintAmount.Cmp(big.NewInt(batch)) != 0 || supply.Asset.Issued.Sign() != 0 ||
			row.DeployID != winner.TxID || row.Spendable.Sign() != 0 || row.Immature.Sign() != 0 {
			t.Fatal("ETH registry followed the wrong Bitcoin deployment")
		}
		gas, err := c.AccountHolders(ctx, r.x.Chain, "gas", nil, indexapi.MaxItems)
		planOK(t, err)
		if gas.Total != 2 || len(gas.Rows) != 2 || gas.Next != nil || gas.Heads != heads ||
			gas.Supply.Bitcoin.PendingFees.Cmp(acctGas(20022)) != 0 {
			t.Fatal("charged fees were counted as an account holder or withdrawn")
		}
		_, err = c.BTCMintBatch(ctx, f.addr, ticker)
		if btcFirst && !errors.Is(err, indexapi.ErrNotReady) || !btcFirst && !errors.Is(err, indexapi.ErrUnsupported) {
			t.Fatalf("BTC quote did not follow the winning mint chain: %v", err)
		}
		return s.Head
	}
	mine(a.HostTxID(), b.HostTxID())
	old := check(c, true)
	if _, _, err := c.ETHMintStart(ctx, ticker); !errors.Is(err, indexapi.ErrUnsupported) {
		t.Fatalf("BTC-only winner admitted for ETH issuance: %v", err)
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{old.Hash}, nil)
	mine(b.HostTxID(), a.HostTxID())
	current := check(c, false)
	if current == old {
		t.Fatal("expected a real Bitcoin replacement")
	}
	if _, _, err := c.ETHMintStart(ctx, ticker); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("new winner opened before BTC maturity: %v", err)
	}
	cold := r.peer(t)
	if check(cold.c, false) != current {
		t.Fatal("fresh indexer lost the canonical winner")
	}
	// Two native observations on the same branch. At T=122 only the
	// transfer fee has matured. Re-read it after both deployments mature.
	acctBlocks(t, f, 4)
	r.native.confirm(t, r.replay(t))
	partial := r.native.tip()
	acctBlocks(t, f, 2)
	r.native.confirm(t, r.replay(t))
	cold.native.follow(t, r.native)
	for _, p := range []*planChainRun{r, cold} {
		acctReady(t, f, p.c, 124)
		open, heads, err := p.c.ETHMintStart(ctx, ticker)
		planOK(t, err)
		if heads.Native != r.native.tip() || heads.Bitcoin.Height != 124 || open != heads.Ethereum.Height+129 {
			t.Fatal("replacement issuer not bound to first mature native block")
		}
		first, err := p.c.FeePoolAt(ctx, r.x.Chain, partial)
		planOK(t, err)
		last, err := p.c.FeePoolAt(ctx, r.x.Chain, heads.Native)
		planOK(t, err)
		if first.Heads != heads || first.Native != partial || first.Tip != 122 || first.Start != 102 ||
			first.Through == nil || first.Through.Height != 116 || first.Through.Hash != sent.Block.Hash ||
			first.Collected.Cmp(acctGas(20022)) != 0 || first.Mature.Cmp(acctGas(15)) != 0 ||
			first.Pending.Cmp(acctGas(20007)) != 0 || last.Heads != heads || last.Tip != 124 ||
			last.Through == nil || last.Through.Height != 118 || last.Through.Hash != current.Hash ||
			last.Collected.Cmp(first.Collected) != 0 || last.Mature.Cmp(first.Collected) != 0 || last.Pending.Sign() != 0 {
			t.Fatal("fee pool ignored the selected native observation or lost the paid rejection")
		}
	}
	t.Log("T=122 and 124: mature BTC fees 15 and 20022, including the charged duplicate deployment")
	t.Log("BTC 118 reversed two issuers, one and two inputs, 10000 + 10007 deployment fees, only the 50-unit ETH batch remained at BTC 124")
}
