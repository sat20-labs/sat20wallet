//go:build xap_account_regtest

package xap_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var liveAccountBin = flag.String("xap.liveindex", "", "account indexer executable")

// Cold catch-up can span several request intervals.
const indexWaitFactor = 5

func (f *btcRegFixture) indexWait() time.Duration {
	return max(40*time.Second, indexWaitFactor*f.indexTimeout)
}

func liveReady(t *testing.T, f *btcRegFixture, c *xap.IndexClient) indexapi.AccountStatus {
	t.Helper()
	return watchLiveReady(t, f, c, nil)
}

func watchLiveReady(t *testing.T, f *btcRegFixture, c *xap.IndexClient, report func(indexapi.AccountStatus)) indexapi.AccountStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), f.indexWait())
	defer cancel()
	var head string
	f.node.call(t, ctx, "", "getbestblockhash", nil, &head)
	var s indexapi.AccountStatus
	var err error
	for ctx.Err() == nil {
		s, err = c.AccountStatus(ctx)
		if err == nil && s.Ready && s.Head.Hash == head {
			return s
		}
		if s.Reason == "ledger_or_evidence_failure" || errors.Is(err, indexapi.ErrInstance) {
			break
		}
		if report != nil {
			report(s)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("index unavailable: %v %s %v", s.Head, s.Reason, err)
	return s
}

func liveStart(t *testing.T, f *btcRegFixture, xctx envelope.Context, gasID, dir string) (*xap.IndexClient, func()) {
	t.Helper()
	c, stop, _ := liveLaunch(t, f, xctx, gasID, dir)
	return c, stop
}

func liveLaunch(t *testing.T, f *btcRegFixture, xctx envelope.Context, gasID, dir string) (*xap.IndexClient, func(), func()) {
	t.Helper()
	cfg := filepath.Join(dir, "local.toml")
	data := fmt.Sprintf("bitcoin_rpc = %q\nactivation_height = 102\ngas_txid = %q\ngas_precision = 2\n", f.node.rpcURI(), gasID)
	if len(f.mKey) > 0 {
		data += fmt.Sprintf("m_verifier = %q\n", hex.EncodeToString(f.mKey))
	}
	if err := os.WriteFile(cfg, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	port, _ := btcPorts(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	args := []string{"btc-account", "-config", cfg, "-data", dir, "-listen", addr, "-poll", "100ms"}
	if f.indexTimeout > 0 {
		args = append(args, "-request-timeout", f.indexTimeout.String())
	}
	cmd := exec.Command(*liveAccountBin, args...)
	cmd.Stderr = os.Stderr
	if f.indexOutput != nil {
		cmd.Stdout, cmd.Stderr = f.indexOutput, f.indexOutput
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	closeNode := func() {
		if stopped {
			return
		}
		stopped = true
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Errorf("account index exited: %v", err)
		}
	}
	t.Cleanup(closeNode)
	crash := func() {
		t.Helper()
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		stopped = true
		err := cmd.Wait()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("expected abrupt stop of isolated Indexer, got %v", err)
		}
	}
	expected := indexapi.AccountStatus{HostQuery: indexapi.HostQuery{Chain: xctx.Chain, Genesis: chaincfg.RegressionNetParams.GenesisHash.String()},
		StartHeight: 102, MaxActionBytes: 10000, Rules: account.Rules{Bitcoin: xctx, Enabled: map[uint32]bool{xctx.Chain: true},
			TickerRule: asset.TickerRule{Version: 1, Height: 102}, GasTxID: gasID, GasPrecision: 2}}
	if len(f.mKey) > 0 {
		expected.Rules.MProfile = indexapi.Hex(sha256.Sum256(f.mKey))
	}
	manifest, err := expected.AccountManifest()
	if err != nil {
		t.Fatal(err)
	}
	c, err := xap.NewIndexClient("http://"+addr, indexapi.Hex(sha256.Sum256(manifest)), nil)
	if err != nil {
		t.Fatal(err)
	}
	liveReady(t, f, c)
	return c, closeNode, crash
}

func liveGasReg(t *testing.T, f *btcRegFixture, xctx envelope.Context) asset.Registration {
	t.Helper()
	source, ok := f.root.(common.XAPKeySource)
	if !ok {
		t.Fatal("HD wallet has no XAP key source")
	}
	keys, err := xap.DerivePersonalKeys(source, 0, xctx.Universe)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Clear()
	dest, err := xap.CompactRecipient(keys)
	if err != nil {
		t.Fatal(err)
	}
	gasAmount := big.NewInt(1000000000000)
	return asset.Registration{Ticker: "gas", IssuerRoot: dest.OwnerRoot, Nonce: sha256.Sum256([]byte("noteid-gas-genesis")),
		Definition: asset.Definition{Mode: asset.Transparent, Precision: 2, MintAmount: gasAmount, SelfMint: true, Supply: gasAmount, Authority: dest.OwnerRoot}}
}

func liveMintNonce(t *testing.T) uint64 {
	t.Helper()
	nonce, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		t.Fatal(err)
	}
	return nonce.Uint64()
}

func TestAccountBTCRegtestIssuance(t *testing.T) {
	f := newBTCRegFixture(t)
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	if err != nil {
		t.Fatal(err)
	}
	xctx := envelope.Context{Universe: u, Chain: 2}
	reg := liveGasReg(t, f, xctx)
	gasAmount := reg.Definition.MintAmount
	req := xap.BTCAccountRequest{Funding: []xap.BitcoinFeeInput{{PreviousTransaction: f.prev, OutputIndex: f.vout}},
		Instruction: accountbtc.Instruction{Operation: envelope.Deploy, Gas: &reg, GasFee: new(big.Int)},
		Budget:      xap.BitcoinFeeBudget{FeeSat: 2000, MaxFeeSat: 2000}, MaxCarrierBytes: 10000}
	gas, err := xap.SignBTCAccount(ctx, f.host, net, xctx, req)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	client, closeNode := liveStart(t, f, xctx, gas.HostTxID(), dir)
	var submitted []string
	submit := func(s *xap.SignedBTCAccount, fee int64, accepted bool) indexapi.AccountEvent {
		t.Helper()
		receipt, err := client.BroadcastBTCAccount(ctx, s)
		if err != nil || receipt.Result != "submitted" || receipt.HostTxID != s.HostTxID() {
			t.Fatalf("submit %s: %s %v", s.HostTxID(), receipt.Result, err)
		}
		f.node.call(t, ctx, "", "generatetoaddress", []any{1, f.addr}, nil)
		status := liveReady(t, f, client)
		page, err := client.AccountRead(ctx, indexapi.AccountTxPath, indexapi.AccountQuery{HostQuery: status.HostQuery, Head: status.Head, TxID: s.HostTxID()})
		if err != nil {
			t.Fatal(err)
		}
		event := page.Events[0]
		r := event.Result
		if r.Accepted() != accepted || r.Fee == nil || r.Fee.Cmp(big.NewInt(fee)) != 0 || event.Block != status.Head {
			t.Fatalf("unexpected result at %v %+v", status.Head, r)
		}
		t.Logf("height=%d txid=%s accepted=%v fee=%s", status.Head.Height, s.HostTxID(), r.Accepted(), r.Fee)
		submitted = append(submitted, s.HostTxID())
		req.Funding[0] = xap.BitcoinFeeInput{PreviousTransaction: s.Bytes(), OutputIndex: uint32(len(req.Recipients))}
		return event
	}
	send := func(ins accountbtc.Instruction, fee int64, accept bool, addresses ...string) indexapi.AccountEvent {
		t.Helper()
		req.Instruction, req.Recipients = ins, addresses
		signed, err := client.SignBTCAccount(ctx, f.host, net, xctx, req)
		if !accept {
			if !errors.Is(err, xap.ErrBTCAccountPreflight) || signed != nil {
				t.Fatalf("unexpected preflight response %v", err)
			}
			signed, err = xap.SignBTCAccount(ctx, f.host, net, xctx, req)
		}
		if err != nil {
			t.Fatalf("sign account operation %d: %v", ins.Operation, err)
		}
		return submit(signed, fee, accept)
	}
	advance := func(n int) {
		f.node.call(t, ctx, "", "generatetoaddress", []any{n, f.addr}, nil)
		liveReady(t, f, client)
	}
	submit(gas, 0, true)
	salt := liveMintNonce(t)
	mint := accountbtc.Instruction{Operation: envelope.Mint, GasFee: new(big.Int), Nonce: &salt, Ticker: "gas",
		Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: gasAmount, Precision: 2}}}}}
	advance(5)
	send(mint, 0, true, f.addr)
	repeated := send(mint, 0, false, f.addr)
	if repeated.Result.FeeFailure == "" || len(repeated.Result.Changes) != 0 {
		t.Fatal("repeated GAS batch obtained a second exemption or changed state")
	}
	advance(5)
	// The full pre-fee balance cannot be sent, even back to the sender.
	// The fee is deliberately one coefficient above the one-recipient rate.
	allGas := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: big.NewInt(1501),
		Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: 2, Amount: gasAmount}}}}}
	over := send(allGas, 1501, false, f.addr)
	if over.Result.Minimum.Cmp(big.NewInt(1500)) != 0 || len(over.Result.Changes) != 1 ||
		over.Result.Changes[0].Delta.Cmp(big.NewInt(-1501)) != 0 {
		t.Fatal("GAS self-payment spent its incoming amount or ignored the declared fee")
	}
	terms := asset.PublicDeployTerms{Ticker: "quota", Supply: new(big.Int), MintAmount: big.NewInt(1 << 62), SelfMint: true}
	issue := accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms, GasFee: big.NewInt(1000000)}
	deployed := send(issue, 1000000, true)
	send(issue, 1000000, false)
	mint = accountbtc.Instruction{Operation: envelope.Mint, GasFee: big.NewInt(10500), Ticker: "quota",
		Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{{Ticker: "quota", Amount: terms.MintAmount}}}}}
	advance(3)
	send(mint, 10500, false, f.addr) // H+5
	send(mint, 10500, true, f.addr)  // H+6
	advance(6)
	burn := accountbtc.Instruction{Operation: envelope.Burn, GasFee: big.NewInt(1000),
		Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{{Ticker: "quota", Amount: big.NewInt(1000)}}}}}
	send(burn, 1000, true)
	send(mint, 10500, false, f.addr) // no partial final batch and no quota restored by BURN
	last := send(burn, 1000, true)
	exerciseAccountFork(t, f, client, last.TxID)
	closeNode()
	verify := func(c *xap.IndexClient) {
		s := liveReady(t, f, c)
		if s.Fees.Cmp(big.NewInt(2035001)) != 0 {
			t.Fatalf("replayed fees %v", s.Fees)
		}
		q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Ticker: "quota"}
		page, err := c.AccountRead(ctx, indexapi.AccountAssetPath, q)
		if err != nil || page.Asset.TxID != deployed.TxID || page.Asset.Issued.Cmp(terms.MintAmount) != 0 {
			t.Fatalf("wrong issued total or deployment: %v", err)
		}
		q.Owner, q.Limit = hex.EncodeToString(f.script), 2
		page, err = c.AccountRead(ctx, indexapi.AccountBalancePath, q)
		if err != nil || len(page.Balances) != 1 || page.Balances[0].Spendable.Cmp(new(big.Int).Sub(terms.MintAmount, big.NewInt(2000))) != 0 {
			t.Fatalf("replayed burn balance %v %v", page.Balances, err)
		}
		q.Ticker = "gas"
		page, err = c.AccountRead(ctx, indexapi.AccountBalancePath, q)
		if err != nil || len(page.Balances) != 1 || page.Balances[0].Immature.Sign() != 0 ||
			new(big.Int).Add(page.Balances[0].Spendable, s.Fees).Cmp(gasAmount) != 0 {
			t.Fatalf("GAS supply does not equal the sum of balance and collected fees: %v", err)
		}
		// Rebuild this wallet from paged history alone. All credits are
		// mature at this point and the last transaction was re-included.
		q.Ticker = ""
		net := map[string]*big.Int{gas.HostTxID(): new(big.Int), deployed.TxID: new(big.Int)}
		count, fees := 0, new(big.Int)
		for {
			history, err := c.AccountRead(ctx, indexapi.AccountHistoryPath, q)
			if err != nil || len(history.Events) == 0 {
				t.Fatalf("missing history at offset %d: %v", count, err)
			}
			for _, e := range history.Events {
				if count >= len(submitted) || e.TxID != submitted[count] {
					t.Fatalf("out of order or duplicated history at offset %d: %s", count, e.TxID)
				}
				count++
				fees.Add(fees, e.Result.Fee)
				for _, change := range e.Result.Changes {
					total := net[change.DeployID]
					if change.Owner != q.Owner || total == nil {
						t.Fatalf("unexpected account or asset at %s", e.TxID)
					}
					total.Add(total, change.Delta)
				}
			}
			if history.Next == "" {
				break
			}
			q.After = history.Next
		}
		if count != len(submitted) || fees.Cmp(s.Fees) != 0 ||
			net[gas.HostTxID()].Cmp(page.Balances[0].Spendable) != 0 ||
			net[deployed.TxID].Cmp(new(big.Int).Sub(terms.MintAmount, big.NewInt(2000))) != 0 {
			t.Fatalf("history reconstruction mismatch: %d events, fees=%s balances=%v", count, fees, net)
		}
	}
	reopened, _ := liveStart(t, f, xctx, gas.HostTxID(), dir)
	verify(reopened)
	coldDir := t.TempDir()
	rebuilt, closeRebuilt := liveStart(t, f, xctx, gas.HostTxID(), coldDir)
	verify(rebuilt)
	exerciseDeepAccountFork(t, f, rebuilt)
	closeRebuilt()
	restored, _ := liveStart(t, f, xctx, gas.HostTxID(), coldDir)
	verify(restored)

	// Use the reopened ledger to mint exactly the 123-bit upper bound.
	// The deployment matures one block before the public mint window.
	client = restored
	h := uint32(liveReady(t, f, client).Head.Height + 1)
	limit := new(big.Int).Mul(big.NewInt(math.MaxInt64), big.NewInt(1_000_000_000_000_000_000))
	batch := new(big.Int).Rsh(new(big.Int).Set(limit), 1)
	window := asset.PublicDeployTerms{Ticker: "scale", Precision: 18, Supply: limit, MintAmount: batch,
		MintWindow: true, MintStart: h + 7, MintEnd: h + 8}
	send(accountbtc.Instruction{Operation: envelope.Deploy, Terms: &window, GasFee: big.NewInt(1000000)}, 1000000, true)
	advance(5)
	mint.Ticker = "scale"
	mint.Outputs[0].Assets[0] = txcore.TieredPublicAsset{Ticker: "scale", Amount: batch, Precision: 18}
	for _, ok := range []bool{false, true, true, false} {
		e := send(mint, 10500, ok, f.addr)
		if !ok && (len(e.Result.Outcomes) != 1 || e.Result.Outcomes[0].Reason != "outside mint height window") {
			t.Fatalf("unexpected mint rejection at height %d: %+v", e.Block.Height, e.Result)
		}
	}
	assertScale := func(spendable, immature *big.Int) {
		t.Helper()
		s := liveReady(t, f, client)
		b := acctBalance(t, client, s, f.script, "scale")
		if b.Spendable.Cmp(spendable) != 0 || b.Immature.Cmp(immature) != 0 ||
			acctAsset(t, client, s, "scale").Issued.Cmp(limit) != 0 {
			t.Fatalf("incorrect 18-decimal issuance at %d: %+v", s.Head.Height, b)
		}
	}
	assertScale(new(big.Int), limit)
	advance(4)
	assertScale(batch, batch)
	advance(1)
	assertScale(limit, new(big.Int))
	// A shortfall of just one unit on the second asset cancels the
	// entire burn, including the first asset. The fee remains payable.
	burn.Outputs[0].Assets = append(burn.Outputs[0].Assets, txcore.TieredPublicAsset{
		Ticker: "scale", Precision: 18, Amount: new(big.Int).Add(limit, big.NewInt(1))})
	failed := send(burn, 1000, false)
	if len(failed.Result.Changes) != 1 || failed.Result.Changes[0].DeployID != gas.HostTxID() {
		t.Fatal("rejected multi-asset burn changed more than the GAS fee")
	}
	assertScale(limit, new(big.Int))
	final := liveReady(t, f, client)
	quota := acctBalance(t, client, final, f.script, "quota")
	if quota.Spendable.Cmp(new(big.Int).Sub(terms.MintAmount, big.NewInt(2000))) != 0 ||
		final.Fees.Cmp(big.NewInt(3078001)) != 0 {
		t.Fatalf("unexpected post-burn account or fees: %v %v", quota, final.Fees)
	}
	reserved := acctTerms("btc", 1)
	send(accountbtc.Instruction{Operation: envelope.Deploy, Terms: &reserved, GasFee: acctGas(10000)}, 1000000, false)
	status := liveReady(t, f, client)
	if _, err := client.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{
		HostQuery: status.HostQuery, Head: status.Head, Ticker: "btc",
	}); !errors.Is(err, indexapi.ErrNotFound) {
		t.Fatalf("reserved deployment claimed a name: %v", err)
	}
	exerciseTickerFork(t, f, client, xctx, req.Funding[0])
}
