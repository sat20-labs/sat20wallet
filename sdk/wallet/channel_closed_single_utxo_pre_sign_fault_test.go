package wallet

import (
	"bytes"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

var errSingleUTXOTransientSignature = errors.New("ordinary transient local SignPsbt failure")
var errSingleUTXOFirstRawWrite = errors.New("ordinary first signed-raw persistence failure")

type singleUTXOTransientSigningWallet struct {
	common.Wallet
	failures *int
}

func (w *singleUTXOTransientSigningWallet) Clone() common.Wallet {
	return &singleUTXOTransientSigningWallet{Wallet: w.Wallet.Clone(), failures: w.failures}
}
func (w *singleUTXOTransientSigningWallet) SignPsbt(packet *psbt.Packet) error {
	if *w.failures > 0 {
		*w.failures--
		return errSingleUTXOTransientSignature
	}
	return w.Wallet.SignPsbt(packet)
}

type singleUTXOFirstRawWriteFailure struct {
	indexer.KVDB
	failures                 int
	failedRaw, approvedQuote string
}

func (d *singleUTXOFirstRawWriteFailure) Write(key, value []byte) error {
	if d.failures > 0 && bytes.HasPrefix(key, []byte(GetDBKeyPrefix()+DB_KEY_RESV+RESV_TYPE_OPEN+"-")) {
		var saved FundingDataInDB
		if DecodeFromBytes(value, &saved) == nil && saved.Reopen != nil && saved.Reopen.Topup != nil {
			d.failures--
			d.failedRaw, d.approvedQuote = saved.Reopen.Topup.SignedRaw, saved.Reopen.Topup.Quote
			return errSingleUTXOFirstRawWrite
		}
	}
	return d.KVDB.Write(key, value)
}
func TestSTPSingleUTXOTopupTransientSignFailureCanResumeSameApproval(t *testing.T) {
	f := newSingleUTXOExecutionFixture(t)
	failures := 1
	f.manager.wallet = &singleUTXOTransientSigningWallet{Wallet: f.manager.wallet, failures: &failures}
	quote := f.quote(t)
	api := singleUTXOTopupAPIForTest(t, f.manager)
	if _, err := api.ConfirmClosedChannelSingleUTXOTopup(quote); !errors.Is(err, errSingleUTXOTransientSignature) {
		t.Fatalf("ordinary signing fault not reached: %v", err)
	}
	if failures != 0 || *f.signatures != 0 || len(f.rpc.broadcasts) != 0 || len(f.manager.GetFundingReservations()) != 0 || len(f.manager.utxoLockerL1.GetLockedUtxoList()) != 0 {
		t.Fatal("sign failure retained funds or an open reservation")
	}
	resumed, err := api.QuoteClosedChannelSingleUTXOTopup(5)
	if err != nil {
		t.Fatalf("approved pre-sign failure became permanently busy: %v", err)
	}
	if resumed != quote {
		t.Fatal("pre-sign retry selected another funding plan")
	}
	if _, err = api.ConfirmClosedChannelSingleUTXOTopup(quote); err != nil {
		t.Fatal(err)
	}
	if *f.signatures != 1 || len(f.rpc.broadcasts) != 1 || len(f.manager.GetFundingReservations()) != 1 || f.rpc.durableError != nil {
		t.Fatalf("same approval did not resume one durable payment: signs=%d sends=%d durable=%v", *f.signatures, len(f.rpc.broadcasts), f.rpc.durableError)
	}
}

func TestSTPSingleUTXOTopupFirstRawWriteFailureCanResumeSameApproval(t *testing.T) {
	f := newSingleUTXOExecutionFixture(t)
	quote := f.quote(t)
	api := singleUTXOTopupAPIForTest(t, f.manager)
	probe := &singleUTXOFirstRawWriteFailure{KVDB: f.manager.db, failures: 1}
	f.manager.db = probe
	if _, err := api.ConfirmClosedChannelSingleUTXOTopup(quote); !errors.Is(err, errSingleUTXOFirstRawWrite) {
		t.Fatalf("ordinary signed-raw persistence fault not reached: %v", err)
	}
	if probe.failures != 0 || probe.failedRaw == "" || probe.approvedQuote != quote || *f.signatures != 1 || len(f.rpc.broadcasts) != 1 || len(f.manager.GetFundingReservations()) != 1 {
		t.Fatal("dispatched payment was lost after a local write failure")
	}
	if _, err := api.ConfirmClosedChannelSingleUTXOTopup(quote); err != nil {
		t.Fatal(err)
	}
	exact, _ := EncodeMsgTx(f.rpc.broadcasts[0])
	if len(f.rpc.broadcasts) != 1 || *f.signatures != 1 || exact != probe.failedRaw || f.rpc.durableError != nil {
		t.Fatal("repeated confirmation replaced or duplicated the original payment")
	}
}
