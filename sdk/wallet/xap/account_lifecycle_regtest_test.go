//go:build xap_account_regtest

package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	acctGasPrec = 2
	acctMaxData = 8192
	acctHostFee = 2000
)

type acctSpend struct {
	prev []byte
	vout uint32
}

// setupAccountGas starts two independent account services, deploys GAS and
// returns the fixture with mature funds and a confirmed BTC change output.
func setupAccountGas(t *testing.T, key []byte) (*btcRegFixture, envelope.Context, *xapsdk.IndexClient, *xapsdk.IndexClient, acctSpend) {
	t.Helper()
	return setupGasBatches(t, key, 1)
}

func setupGasBatches(t *testing.T, key []byte, batches int64) (*btcRegFixture, envelope.Context, *xapsdk.IndexClient, *xapsdk.IndexClient, acctSpend) {
	t.Helper()
	return setupGasOn(t, newBTCRegFixture(t), key, batches)
}

func setupGasOn(t *testing.T, f *btcRegFixture, key []byte, batches int64) (*btcRegFixture, envelope.Context, *xapsdk.IndexClient, *xapsdk.IndexClient, acctSpend) {
	t.Helper()
	f.mKey = key
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	universe, err := envelope.NetworkUniverse(envelope.Regtest)
	if err != nil {
		t.Fatal(err)
	}
	xctx := envelope.Context{Universe: universe, Chain: uint32(envelope.Regtest)}
	start := uint64(f.node.tip(t, ctx))
	if start != 102 {
		t.Fatalf("account lifecycle starts at Core height %d, want fixture height 102", start)
	}

	gasReg := liveGasReg(t, f, xctx)
	batch := new(big.Int).Quo(gasReg.Definition.Supply, big.NewInt(batches))
	gasReg.Definition.MintAmount = batch
	spend := acctSpend{prev: bytes.Clone(f.prev), vout: f.vout}
	gasDeploy, err := xapsdk.SignBTCAccount(ctx, f.host, net, xctx, acctReq(spend,
		accountbtc.Instruction{Operation: envelope.Deploy, Gas: &gasReg, GasFee: new(big.Int)}))
	if err != nil {
		t.Fatalf("sign fixed GAS deployment: %v", err)
	}
	gasID := gasDeploy.HostTxID()
	client1, _ := liveStart(t, f, xctx, gasID, t.TempDir())
	client2, _ := liveStart(t, f, xctx, gasID, t.TempDir())
	status := acctReady(t, f, client1, int64(start))
	acctReady(t, f, client2, int64(start))

	gasDeployEvent := sendAcct(t, f, client1, gasDeploy, 103)
	if !gasDeployEvent.Result.Accepted() || gasDeployEvent.Operation != envelope.Deploy ||
		gasDeployEvent.Result.Fee.Sign() != 0 || gasDeployEvent.Result.Minimum.Sign() != 0 ||
		gasDeployEvent.Result.Registration == nil || gasDeployEvent.Result.Registration.TxID != gasID {
		t.Fatalf("fixed GAS deployment result is not the zero-fee pinned registration: %+v", gasDeployEvent.Result)
	}
	spend = acctChange(t, f, gasDeploy)
	depth := acctDepth(t, xctx.Chain)
	acctBlocks(t, f, depth-1)
	acctReady(t, f, client1, 108)
	acctReady(t, f, client2, 108)

	nonce := liveMintNonce(t)
	gasMint := accountbtc.Instruction{Operation: envelope.Mint, Ticker: "gas", Nonce: &nonce,
		GasFee: new(big.Int), Outputs: []accountbtc.Output{{Vout: 0, Assets: []txcore.TieredPublicAsset{{
			Ticker: "gas", Precision: acctGasPrec, Amount: batch,
		}}}}}
	gasMintSigned, err := client1.SignBTCAccount(ctx, f.host, net, xctx, acctReq(spend, gasMint, []string{f.addr}))
	if err != nil {
		t.Fatalf("sign fixed GAS mint at deployment depth: %v", err)
	}
	gasMintEvent := sendAcct(t, f, client1, gasMintSigned, 109)
	if !gasMintEvent.Result.Accepted() || gasMintEvent.Result.Fee.Sign() != 0 ||
		gasMintEvent.Result.GasNonce == nil || *gasMintEvent.Result.GasNonce != nonce {
		t.Fatalf("fixed GAS mint result is not accepted and nonce-bound: %+v", gasMintEvent.Result)
	}
	spend = acctChange(t, f, gasMintSigned)
	acctBlocks(t, f, depth)
	status = acctReady(t, f, client1, 115)
	acctReady(t, f, client2, 115)
	gasBal := acctBalance(t, client1, status, f.script, "gas")
	if gasBal.Spendable.Cmp(batch) != 0 || gasBal.Immature.Sign() != 0 {
		t.Fatalf("fixed GAS balance after six confirmations: spendable=%s immature=%s", gasBal.Spendable, gasBal.Immature)
	}
	t.Log("fixed GAS deployed at h=103, minted at h=109, and became spendable at h=115")

	return f, xctx, client1, client2, spend
}

func TestAccountBTCRegtestLifecycle(t *testing.T) {
	f, xctx, client1, client2, spend := setupAccountGas(t, nil)
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	status := acctReady(t, f, client1, 115)
	gasID := status.Rules.GasTxID
	depth := acctDepth(t, xctx.Chain)
	recipient1, err := xapsdk.NewHostWallet(f.root, 1)
	if err != nil {
		t.Fatalf("derive first asset recipient: %v", err)
	}
	recipient2, err := xapsdk.NewHostWallet(f.root, 2)
	if err != nil {
		t.Fatalf("derive second asset recipient: %v", err)
	}
	script1 := acctScript(t, recipient1.Address(), net)
	script2 := acctScript(t, recipient2.Address(), net)
	if bytes.Equal(script1, f.script) || bytes.Equal(script2, f.script) || bytes.Equal(script1, script2) {
		t.Fatal("lifecycle recipients must use three distinct P2TR scripts")
	}

	termsA, termsB := acctTerms("xapalpha", 100), acctTerms("xapbeta", 100)
	deployA := accountbtc.Instruction{Operation: envelope.Deploy, Terms: &termsA, GasFee: acctGas(10_000)}
	signedA, err := client1.SignBTCAccount(ctx, f.host, net, xctx, acctReq(spend, deployA))
	if err != nil {
		t.Fatalf("sign ordinary asset A deployment: %v", err)
	}
	eventA := sendAcct(t, f, client1, signedA, 116)
	checkAcctFee(t, eventA, acctGas(10_000), true)
	spend = acctChange(t, f, signedA)

	signedB, err := client1.SignBTCAccount(ctx, f.host, net, xctx, acctReq(spend,
		accountbtc.Instruction{Operation: envelope.Deploy, Terms: &termsB, GasFee: acctGas(10_000)}))
	if err != nil {
		t.Fatalf("sign ordinary asset B deployment: %v", err)
	}
	eventB := sendAcct(t, f, client1, signedB, 117)
	checkAcctFee(t, eventB, acctGas(10_000), true)
	spend = acctChange(t, f, signedB)

	acctBlocks(t, f, depth-2)
	acctReady(t, f, client1, 121)
	acctReady(t, f, client2, 121)
	signedMintA, err := client1.SignBTCAccount(ctx, f.host, net, xctx,
		acctReq(spend, acctMint("xapalpha", 100, acctGas(105)), []string{f.addr}))
	if err != nil {
		t.Fatalf("sign ordinary asset A mint at deployment depth: %v", err)
	}
	eventMintA := sendAcct(t, f, client1, signedMintA, 122)
	checkAcctFee(t, eventMintA, acctGas(105), true)
	spend = acctChange(t, f, signedMintA)

	signedMintB, err := client1.SignBTCAccount(ctx, f.host, net, xctx,
		acctReq(spend, acctMint("xapbeta", 100, acctGas(105)), []string{f.addr}))
	if err != nil {
		t.Fatalf("sign ordinary asset B mint at deployment depth: %v", err)
	}
	eventMintB := sendAcct(t, f, client1, signedMintB, 123)
	checkAcctFee(t, eventMintB, acctGas(105), true)
	spend = acctChange(t, f, signedMintB)

	acctBlocks(t, f, depth)
	status = acctReady(t, f, client1, 123+int64(depth))
	acctReady(t, f, client2, status.Head.Height)
	for _, ticker := range []string{"xapalpha", "xapbeta"} {
		bal := acctBalance(t, client1, status, f.script, ticker)
		if bal.Spendable.Cmp(big.NewInt(100)) != 0 || bal.Immature.Sign() != 0 {
			t.Fatalf("%s balance did not mature at h=%d: spendable=%s immature=%s", ticker, status.Head.Height, bal.Spendable, bal.Immature)
		}
	}

	successTx := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: acctGas(20), Outputs: []accountbtc.Output{
		{Vout: 0, Assets: []txcore.TieredPublicAsset{
			{Ticker: "gas", Precision: acctGasPrec, Amount: big.NewInt(10_000)},
			{Ticker: "xapalpha", Precision: 0, Amount: big.NewInt(10)},
			{Ticker: "xapbeta", Precision: 0, Amount: big.NewInt(10)},
		}},
		{Vout: 1, Assets: []txcore.TieredPublicAsset{
			{Ticker: "xapalpha", Precision: 0, Amount: big.NewInt(15)},
			{Ticker: "xapbeta", Precision: 0, Amount: big.NewInt(10)},
		}},
	}}
	signedTransfer, err := client1.SignBTCAccount(ctx, f.host, net, xctx,
		acctReq(spend, successTx, []string{recipient1.Address(), recipient2.Address()}))
	if err != nil {
		t.Fatalf("sign multi-asset two-recipient transfer: %v", err)
	}
	transferEvent := sendAcct(t, f, client1, signedTransfer, 130)
	checkAcctFee(t, transferEvent, acctGas(20), true)
	spend = acctChange(t, f, signedTransfer)
	status = acctReady(t, f, client1, 130)
	for _, check := range []struct {
		owner  []byte
		ticker string
		want   int64
	}{
		{script1, "gas", 10_000},
		{script1, "xapalpha", 10},
		{script1, "xapbeta", 10},
		{script2, "xapalpha", 15},
		{script2, "xapbeta", 10},
		{f.script, "xapalpha", 75},
		{f.script, "xapbeta", 80},
	} {
		got := acctBalance(t, client1, status, check.owner, check.ticker)
		if got.Spendable.Cmp(big.NewInt(check.want)) != 0 || got.Immature.Sign() != 0 {
			t.Fatalf("after accepted transfer %s owner %s: spendable=%s want=%d",
				check.ticker, hex.EncodeToString(check.owner), got.Spendable, check.want)
		}
	}

	gasBeforeReject := acctBalance(t, client1, status, f.script, "gas").Spendable
	alphaBeforeReject := acctBalance(t, client1, status, f.script, "xapalpha").Spendable
	betaBeforeReject := acctBalance(t, client1, status, f.script, "xapbeta").Spendable
	feeFail := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: acctGas(14),
		Outputs: []accountbtc.Output{{Vout: 0, Assets: []txcore.TieredPublicAsset{{
			Ticker: "xapalpha", Precision: 0, Amount: big.NewInt(1),
		}}}}}
	if signed, err := client1.SignBTCAccount(ctx, f.host, net, xctx,
		acctReq(spend, feeFail, []string{recipient1.Address()})); !errors.Is(err, xapsdk.ErrBTCAccountPreflight) || signed != nil {
		t.Fatalf("under-minimum fee did not fail SDK preflight: signed=%v error=%v", signed != nil, err)
	}
	signedFeeFail, err := xapsdk.SignBTCAccount(ctx, f.host, net, xctx,
		acctReq(spend, feeFail, []string{recipient1.Address()}))
	if err != nil {
		t.Fatalf("sign under-minimum-fee transaction for on-chain result: %v", err)
	}
	feeFailEvent := sendAcct(t, f, client1, signedFeeFail, 131)
	if feeFailEvent.Result.Accepted() || feeFailEvent.Result.Minimum.Cmp(acctGas(15)) != 0 ||
		feeFailEvent.Result.Fee.Sign() != 0 || feeFailEvent.Result.FeeFailure == "" {
		t.Fatalf("under-minimum fee did not fail without collection: %+v", feeFailEvent.Result)
	}
	spend = acctChange(t, f, signedFeeFail)
	status = acctReady(t, f, client1, 131)
	if acctBalance(t, client1, status, f.script, "gas").Spendable.Cmp(gasBeforeReject) != 0 ||
		acctBalance(t, client1, status, f.script, "xapalpha").Spendable.Cmp(alphaBeforeReject) != 0 ||
		acctBalance(t, client1, status, f.script, "xapbeta").Spendable.Cmp(betaBeforeReject) != 0 {
		t.Fatal("fee failure changed protocol Gas or either asset balance")
	}

	gasBeforeAtomic := acctBalance(t, client1, status, f.script, "gas").Spendable
	alphaBeforeAtomic := acctBalance(t, client1, status, f.script, "xapalpha").Spendable
	betaBeforeAtomic := acctBalance(t, client1, status, f.script, "xapbeta").Spendable
	rec1Alpha := acctBalance(t, client1, status, script1, "xapalpha").Spendable
	rec1Beta := acctBalance(t, client1, status, script1, "xapbeta").Spendable
	rec2Alpha := acctBalance(t, client1, status, script2, "xapalpha").Spendable
	rec2Beta := acctBalance(t, client1, status, script2, "xapbeta").Spendable
	atomicFail := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: acctGas(20), Outputs: []accountbtc.Output{
		{Vout: 0, Assets: []txcore.TieredPublicAsset{
			{Ticker: "xapalpha", Precision: 0, Amount: big.NewInt(40)},
			{Ticker: "xapbeta", Precision: 0, Amount: big.NewInt(30)},
		}},
		{Vout: 1, Assets: []txcore.TieredPublicAsset{
			{Ticker: "xapalpha", Precision: 0, Amount: big.NewInt(40)},
			{Ticker: "xapbeta", Precision: 0, Amount: big.NewInt(30)},
		}},
	}}
	if signed, err := client1.SignBTCAccount(ctx, f.host, net, xctx,
		acctReq(spend, atomicFail, []string{recipient1.Address(), recipient2.Address()})); !errors.Is(err, xapsdk.ErrBTCAccountPreflight) || signed != nil {
		t.Fatalf("aggregate allocation failure did not fail SDK preflight: signed=%v error=%v", signed != nil, err)
	}
	signedAtomicFail, err := xapsdk.SignBTCAccount(ctx, f.host, net, xctx,
		acctReq(spend, atomicFail, []string{recipient1.Address(), recipient2.Address()}))
	if err != nil {
		t.Fatalf("sign deliberate multi-asset aggregate-failure transaction: %v", err)
	}
	atomicEvent := sendAcct(t, f, client1, signedAtomicFail, 132)
	if atomicEvent.Result.Accepted() || atomicEvent.Result.Minimum.Cmp(acctGas(20)) != 0 ||
		atomicEvent.Result.Fee.Cmp(acctGas(20)) != 0 || len(atomicEvent.Result.Outcomes) != 2 {
		t.Fatalf("aggregate allocation failure did not retain the legal two-output fee: %+v", atomicEvent.Result)
	}
	for _, outcome := range atomicEvent.Result.Outcomes {
		if outcome.Reason == "" {
			t.Fatalf("atomic business failure left %s outcome successful", outcome.Ticker)
		}
	}
	spend = acctChange(t, f, signedAtomicFail)
	status = acctReady(t, f, client1, 132)
	if acctBalance(t, client1, status, f.script, "gas").Spendable.Cmp(new(big.Int).Sub(gasBeforeAtomic, acctGas(20))) != 0 {
		t.Fatal("legal Gas fee was not collected for failed all-or-nothing allocation")
	}
	for _, check := range []struct {
		owner []byte
		tick  string
		want  *big.Int
	}{
		{f.script, "xapalpha", alphaBeforeAtomic},
		{f.script, "xapbeta", betaBeforeAtomic},
		{script1, "xapalpha", rec1Alpha},
		{script1, "xapbeta", rec1Beta},
		{script2, "xapalpha", rec2Alpha},
		{script2, "xapbeta", rec2Beta},
	} {
		if got := acctBalance(t, client1, status, check.owner, check.tick).Spendable; got.Cmp(check.want) != 0 {
			t.Fatalf("failed atomic transaction changed %s balance for %s: got %s want %s",
				check.tick, hex.EncodeToString(check.owner), got, check.want)
		}
	}

	burn := accountbtc.Instruction{Operation: envelope.Burn, GasFee: acctGas(10), Outputs: []accountbtc.Output{{Vout: 0,
		Assets: []txcore.TieredPublicAsset{
			{Ticker: "xapalpha", Precision: 0, Amount: big.NewInt(75)},
			{Ticker: "xapbeta", Precision: 0, Amount: big.NewInt(80)},
		}}}}
	signedBurn, err := client1.SignBTCAccount(ctx, f.host, net, xctx, acctReq(spend, burn))
	if err != nil {
		t.Fatalf("sign ordinary asset burn: %v", err)
	}
	lastEvent := sendAcct(t, f, client1, signedBurn, 133)
	checkAcctFee(t, lastEvent, acctGas(10), true)
	lastID := signedBurn.HostTxID()

	status = acctReady(t, f, client1, 133)
	status2 := acctReady(t, f, client2, 133)
	if status.Head != status2.Head || status.Fees.Cmp(status2.Fees) != 0 {
		t.Fatal("independent account Indexers disagree on the canonical head or collected fees")
	}
	for _, ticker := range []string{"xapalpha", "xapbeta"} {
		bal := acctBalance(t, client1, status, f.script, ticker)
		if bal.Spendable.Sign() != 0 || bal.Immature.Sign() != 0 {
			t.Fatalf("burn left %s in payer account: spendable=%s immature=%s", ticker, bal.Spendable, bal.Immature)
		}
	}
	assetA, assetB := acctAsset(t, client1, status, "xapalpha"), acctAsset(t, client1, status, "xapbeta")
	if assetA.TxID != signedA.HostTxID() || assetB.TxID != signedB.HostTxID() ||
		assetA.Issued.Cmp(big.NewInt(100)) != 0 || assetB.Issued.Cmp(big.NewInt(100)) != 0 {
		t.Fatalf("asset deployment or issuance query mismatch: A=%+v B=%+v", assetA, assetB)
	}
	if event := acctTx(t, client1, status, lastID); !event.Result.Accepted() || event.Operation != envelope.Burn {
		t.Fatalf("final transaction result query lost the burn: %+v", event)
	}

	replayDir := t.TempDir()
	client3, _, crash := liveLaunch(t, f, xctx, gasID, replayDir)
	replayStatus := acctReady(t, f, client3, 133)
	if replayStatus.Instance != status.Instance || replayStatus.Head != status.Head || replayStatus.Fees.Cmp(status.Fees) != 0 {
		t.Fatal("empty-directory account replay differs from the two live Indexers")
	}
	for _, ticker := range []string{"gas", "xapalpha", "xapbeta"} {
		live := acctBalance(t, client1, status, f.script, ticker)
		replay := acctBalance(t, client3, replayStatus, f.script, ticker)
		if live.Spendable.Cmp(replay.Spendable) != 0 || live.Immature.Cmp(replay.Immature) != 0 {
			t.Fatalf("cold replay balance differs for %s: live=%s/%s replay=%s/%s",
				ticker, live.Spendable, live.Immature, replay.Spendable, replay.Immature)
		}
	}
	for _, client := range []*xapsdk.IndexClient{client2, client3} {
		event := acctTx(t, client, replayStatus, lastID)
		if !event.Result.Accepted() || event.Operation != envelope.Burn || event.Block != status.Head {
			t.Fatalf("cold account result lookup did not recover the final burn: %+v", event)
		}
	}
	t.Log("two independent Indexers agree; an empty Badger directory replay recovered deployments, balances, fees and the final result")

	receiverSpend := acctFundRecipient(t, f, recipient1.Address(), script1, 134, client1, client2, client3)
	recoveredSend := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15),
		Outputs: []accountbtc.Output{{Vout: 0, Assets: []txcore.TieredPublicAsset{{
			Ticker: "xapalpha", Precision: 0, Amount: big.NewInt(5),
		}}}}}
	recoveredSigned, err := client3.SignBTCAccount(ctx, recipient1, net, xctx,
		acctReq(receiverSpend, recoveredSend, []string{recipient2.Address()}))
	if err != nil {
		t.Fatalf("recovered recipient could not sign its asset transfer: %v", err)
	}
	recoveredEvent := sendAcct(t, f, client3, recoveredSigned, 135)
	checkAcctFee(t, recoveredEvent, acctGas(15), true)
	recoveredStatus := acctReady(t, f, client3, 135)
	status = acctReady(t, f, client1, 135)
	acctReady(t, f, client2, 135)
	if got := acctBalance(t, client3, recoveredStatus, script1, "xapalpha").Spendable; got.Cmp(big.NewInt(5)) != 0 {
		t.Fatalf("recovered sender retained token amount %s, want 5", got)
	}
	if got := acctBalance(t, client3, recoveredStatus, script2, "xapalpha").Spendable; got.Cmp(big.NewInt(20)) != 0 {
		t.Fatalf("recovered recipient token amount %s, want 20", got)
	}
	if got := acctBalance(t, client3, recoveredStatus, script1, "gas").Spendable; got.Cmp(big.NewInt(8_500)) != 0 {
		t.Fatalf("recovered recipient Gas balance %s, want 8500", got)
	}
	if event := acctTx(t, client1, status, recoveredSigned.HostTxID()); !event.Result.Accepted() || event.Operation != envelope.Transfer {
		t.Fatalf("independent live Indexer did not recover recipient spend: %+v", event)
	}
	t.Log("cold replay restored the recipient's balance; that HD recipient paid Gas and signed a confirmed asset transfer")

	// The two signers use independent native inputs. Their XAP operations
	// depend on one another only through the order of the GAS credit.
	funding := acctFundRecipient(t, f, recipient2.Address(), script2, 136, client1, client2, client3)
	fundGas := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15),
		Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{
			{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(30)},
		}}}}
	change := acctSpend{prev: recoveredSigned.Bytes(), vout: 1}
	credit, err := client1.SignBTCAccount(ctx, recipient1, net, xctx,
		acctReq(change, fundGas, []string{recipient2.Address()}))
	if err != nil {
		t.Fatal(err)
	}
	recoveredSend.Outputs[0].Assets[0].Amount = big.NewInt(20)
	payReq := acctReq(funding, recoveredSend, []string{recipient1.Address()})
	if tx, err := client1.SignBTCAccount(ctx, recipient2, net, xctx, payReq); tx != nil ||
		!errors.Is(err, xapsdk.ErrBTCAccountPreflight) {
		t.Fatalf("wallet counted unconfirmed GAS: %v", err)
	}
	pay, err := xapsdk.SignBTCAccount(ctx, recipient2, net, xctx, payReq)
	if err != nil {
		t.Fatal(err)
	}
	// Submit in the opposite order to the first block.
	for _, tx := range []*xapsdk.SignedBTCAccount{pay, credit} {
		receipt, err := client1.BroadcastBTCAccount(ctx, tx)
		if err != nil || receipt.Result != "submitted" || receipt.HostTxID != tx.HostTxID() {
			t.Fatalf("submit ordered payment: %v %v", receipt, err)
		}
	}
	base := acctReady(t, f, client1, 136)
	check := func(c *xapsdk.IndexClient, paid bool) indexapi.AccountStatus {
		t.Helper()
		s := acctReady(t, f, c, 137)
		first := acctTx(t, c, s, credit.HostTxID())
		second := acctTx(t, c, s, pay.HostTxID())
		checkAcctFee(t, first, acctGas(15), true)
		if first.Block != s.Head || second.Block != s.Head || first.Position == second.Position ||
			(first.Position < second.Position) != paid {
			t.Fatal("ledger did not use canonical Bitcoin block positions")
		}
		wantFees, gas2, alpha1, alpha2 := int64(15), int64(30), int64(5), int64(20)
		if paid {
			checkAcctFee(t, second, acctGas(15), true)
			wantFees, gas2, alpha1, alpha2 = 30, 15, 25, 0
		} else if second.Result.Accepted() || second.Result.FeeFailure != "insufficient spendable T GAS" ||
			second.Result.Fee.Sign() != 0 || len(second.Result.Changes) != 0 {
			t.Fatalf("later credit retroactively paid an earlier fee: %+v", second.Result)
		}
		if new(big.Int).Sub(s.Fees, base.Fees).Cmp(acctGas(wantFees)) != 0 ||
			acctBalance(t, c, s, script1, "gas").Spendable.Cmp(acctGas(40)) != 0 ||
			acctBalance(t, c, s, script2, "gas").Spendable.Cmp(acctGas(gas2)) != 0 ||
			acctBalance(t, c, s, script1, "xapalpha").Spendable.Cmp(big.NewInt(alpha1)) != 0 ||
			acctBalance(t, c, s, script2, "xapalpha").Spendable.Cmp(big.NewInt(alpha2)) != 0 {
			t.Fatalf("wrong fee pool or balances for canonical order paid=%v", paid)
		}
		return s
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{credit.HostTxID(), pay.HostTxID()}}, nil)
	before := check(client1, true)
	check(client2, true)
	check(client3, true)
	crash()
	f.node.call(t, ctx, "", "invalidateblock", []any{before.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{pay.HostTxID(), credit.HostTxID()}}, nil)
	after := check(client1, false)
	if after.Head.Hash == before.Head.Hash {
		t.Fatal("ordered replacement did not change the block")
	}
	check(client2, false)
	restarted, _ := liveStart(t, f, xctx, gasID, replayDir)
	check(restarted, false)
	t.Log("same two transactions reversed on a competing branch: fees 30 -> 15 GAS, restarted and live ledgers agree")
}

func acctDepth(t *testing.T, chain uint32) int {
	t.Helper()
	depth, err := asset.MintDepth(chain)
	if err != nil {
		t.Fatal(err)
	}
	return int(depth)
}

func acctReady(t *testing.T, f *btcRegFixture, client *xapsdk.IndexClient, height int64) indexapi.AccountStatus {
	t.Helper()
	status := liveReady(t, f, client)
	if !status.Ready || status.Head.Height != height {
		t.Fatalf("account Indexer head %d/%s ready=%v; want height %d",
			status.Head.Height, status.Head.Hash, status.Ready, height)
	}
	return status
}

func acctReq(spend acctSpend, instruction accountbtc.Instruction, recipients ...[]string) xapsdk.BTCAccountRequest {
	var addrs []string
	if len(recipients) > 0 {
		addrs = recipients[0]
	}
	return xapsdk.BTCAccountRequest{Instruction: instruction,
		Funding:    []xapsdk.BitcoinFeeInput{{PreviousTransaction: bytes.Clone(spend.prev), OutputIndex: spend.vout}},
		Recipients: addrs, Budget: xapsdk.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee},
		MaxCarrierBytes: acctMaxData}
}

func acctGas(whole int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(whole), big.NewInt(100))
}

func acctTerms(ticker string, batch int64) asset.PublicDeployTerms {
	return asset.PublicDeployTerms{Ticker: ticker, Precision: 0, Supply: big.NewInt(batch),
		MintAmount: big.NewInt(batch), SelfMint: true, MintChain: uint32(envelope.Regtest)}
}

func acctMint(ticker string, amount int64, fee *big.Int) accountbtc.Instruction {
	return accountbtc.Instruction{Operation: envelope.Mint, Ticker: ticker, GasFee: new(big.Int).Set(fee),
		Outputs: []accountbtc.Output{{Vout: 0, Assets: []txcore.TieredPublicAsset{{
			Ticker: ticker, Precision: 0, Amount: big.NewInt(amount),
		}}}}}
}

func acctScript(t *testing.T, address string, network *chaincfg.Params) []byte {
	t.Helper()
	decoded, err := btcutil.DecodeAddress(address, network)
	if err != nil || !decoded.IsForNet(network) {
		t.Fatalf("decode lifecycle P2TR address: %v", err)
	}
	script, err := txscript.PayToAddrScript(decoded)
	if err != nil || !txscript.IsPayToTaproot(script) {
		t.Fatalf("derive lifecycle P2TR script: %v", err)
	}
	return script
}

func acctChange(t *testing.T, f *btcRegFixture, signed *xapsdk.SignedBTCAccount) acctSpend {
	t.Helper()
	return acctChangeFor(t, f.script, signed)
}

func acctChangeFor(t *testing.T, script []byte, signed *xapsdk.SignedBTCAccount) acctSpend {
	t.Helper()
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(signed.Bytes())); err != nil {
		t.Fatalf("decode signed account transaction: %v", err)
	}
	found := -1
	for i, out := range tx.TxOut {
		if bytes.Equal(out.PkScript, script) && out.Value == signed.ChangeSat() {
			if found >= 0 {
				t.Fatal("signed account transaction has duplicate payer change values")
			}
			found = i
		}
	}
	if found < 0 || tx.TxOut[found].Value <= 330 || tx.TxHash().String() != signed.HostTxID() {
		t.Fatal("signed account transaction has no valid payer change")
	}
	return acctSpend{prev: signed.Bytes(), vout: uint32(found)}
}

func acctBlocks(t *testing.T, f *btcRegFixture, count int) {
	t.Helper()
	if count <= 0 {
		return
	}
	ctx := context.Background()
	base := f.node.tip(t, ctx)
	for left := count; left > 0; {
		n := min(left, 10)
		var hashes []string
		f.node.call(t, ctx, "", "generatetoaddress", []any{n, f.addr}, &hashes)
		if len(hashes) != n {
			t.Fatalf("Bitcoin Core mined %d account maturity blocks, want %d", len(hashes), n)
		}
		left -= n
	}
	f.node.waitTip(t, base+count)
}

func sendAcct(t *testing.T, f *btcRegFixture, client *xapsdk.IndexClient,
	signed *xapsdk.SignedBTCAccount, height int) indexapi.AccountEvent {
	t.Helper()
	ctx := context.Background()
	response, err := client.BroadcastBTCAccount(ctx, signed)
	if err != nil || response.Result != "submitted" || response.HostTxID != signed.HostTxID() {
		t.Fatalf("submit signed account transaction %s: response=%+v error=%v",
			signed.HostTxID(), response, err)
	}
	acctBlocks(t, f, 1)
	status := acctReady(t, f, client, int64(height))
	event := acctTx(t, client, status, signed.HostTxID())
	if event.TxID != signed.HostTxID() || event.Block.Height != int64(height) || event.Block.Hash != status.Head.Hash {
		t.Fatalf("account result is not bound to the mined host transaction: %+v", event)
	}
	return event
}

func checkAcctFee(t *testing.T, event indexapi.AccountEvent, want *big.Int, accepted bool) {
	t.Helper()
	if event.Result.Accepted() != accepted || event.Result.Fee == nil || event.Result.Minimum == nil ||
		event.Result.Fee.Cmp(want) != 0 || event.Result.Minimum.Cmp(want) != 0 {
		t.Fatalf("unexpected account fee result accepted=%v fee=%v minimum=%v want=%s",
			event.Result.Accepted(), event.Result.Fee, event.Result.Minimum, want)
	}
}

func acctTx(t *testing.T, client *xapsdk.IndexClient, status indexapi.AccountStatus, txID string) indexapi.AccountEvent {
	t.Helper()
	page, err := client.AccountRead(context.Background(), indexapi.AccountTxPath,
		indexapi.AccountQuery{HostQuery: status.HostQuery, Head: status.Head, TxID: txID})
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("read account transaction %s: events=%d error=%v", txID, len(page.Events), err)
	}
	return page.Events[0]
}

func acctBalance(t *testing.T, client *xapsdk.IndexClient, status indexapi.AccountStatus,
	owner []byte, ticker string) indexapi.AccountBalance {
	t.Helper()
	page, err := client.AccountRead(context.Background(), indexapi.AccountBalancePath,
		indexapi.AccountQuery{HostQuery: status.HostQuery, Head: status.Head,
			Owner: hex.EncodeToString(owner), Ticker: ticker, Limit: indexapi.MaxItems})
	if err != nil {
		t.Fatalf("read %s account balance: %v", ticker, err)
	}
	for _, balance := range page.Balances {
		if balance.Ticker == ticker {
			return balance
		}
	}
	return indexapi.AccountBalance{Ticker: ticker, Spendable: new(big.Int), Immature: new(big.Int)}
}

func acctAsset(t *testing.T, client *xapsdk.IndexClient, status indexapi.AccountStatus,
	ticker string) account.Asset {
	t.Helper()
	page, err := client.AccountRead(context.Background(), indexapi.AccountAssetPath,
		indexapi.AccountQuery{HostQuery: status.HostQuery, Head: status.Head, Ticker: ticker})
	if err != nil || page.Asset == nil {
		t.Fatalf("read %s deployment: asset=%v error=%v", ticker, page.Asset, err)
	}
	return *page.Asset
}

func acctFundRecipient(t *testing.T, f *btcRegFixture, address string, script []byte, height int,
	clients ...*xapsdk.IndexClient) acctSpend {
	t.Helper()
	ctx := context.Background()
	var txID string
	f.node.call(t, ctx, "/wallet/xap-funder", "sendtoaddress", []any{address, 0.01}, &txID)
	acctBlocks(t, f, 1)
	for _, client := range clients {
		acctReady(t, f, client, int64(height))
	}
	var rawHex string
	f.node.call(t, ctx, "", "getrawtransaction", []any{txID, false}, &rawHex)
	raw, err := hex.DecodeString(rawHex)
	if err != nil {
		t.Fatalf("decode confirmed recipient fee funding: %v", err)
	}
	var prev wire.MsgTx
	if err := prev.Deserialize(bytes.NewReader(raw)); err != nil || prev.TxHash().String() != txID {
		t.Fatalf("parse confirmed recipient fee funding: %v", err)
	}
	out := -1
	for i, txout := range prev.TxOut {
		if bytes.Equal(txout.PkScript, script) {
			if out >= 0 {
				t.Fatal("Core funding transaction has duplicate recipient outputs")
			}
			out = i
		}
	}
	if out < 0 || prev.TxOut[out].Value < 10_000 {
		t.Fatal("confirmed recipient host-fee output is missing or too small")
	}
	return acctSpend{prev: raw, vout: uint32(out)}
}
