//go:build xap_account_regtest && xap_m_account_research

package xap_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/indexer"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

var interruptWriter = flag.Bool("xap.interrupt-writer", false, "private test subprocess only")

const interruptedExit = 86

type interruptVerifier struct {
	account.MVerifier
	afterFirst account.MState
}

func (v interruptVerifier) VerifyM(st account.MStatement, assets []account.Asset) error {
	if err := v.MVerifier.VerifyM(st, assets); err != nil {
		return err
	}
	// The successor uses the first debit from this Badger write transaction.
	// This is reached before the block's undo record and head are committed.
	if st.Intent.Mode == account.SendM && st.Reference == v.afterFirst {
		os.Exit(interruptedExit)
	}
	return nil
}

type interruptInput struct {
	Parent indexapi.AccountStatus
	After  account.MState
	Key    []byte
	RPC    string
}

func (in interruptInput) host() chainreader.HostConfig {
	s := in.Parent
	return chainreader.HostConfig{Chain: s.Chain, Network: "regtest", Genesis: s.Genesis, ActivationHeight: s.StartHeight}
}

func (in interruptInput) open(t *testing.T, dir string, v account.MVerifier) *state.AccountLedger {
	t.Helper()
	l, err := state.OpenAccountLedger(filepath.Join(dir, "btc-account"), in.host(), in.Parent.Rules, in.Parent.MaxActionBytes, v)
	if err != nil {
		t.Fatal(err)
	}
	s, err := l.Status()
	if err != nil || s.Head != in.Parent.Head || s.Fees.Cmp(in.Parent.Fees) != 0 {
		l.Close()
		t.Fatalf("unexpected durable head or fees before catch-up: %v %v %v", s.Head, s.Fees, err)
	}
	return l
}

func runInterruptedWriter(t *testing.T) {
	var in interruptInput
	if err := json.NewDecoder(os.Stdin).Decode(&in); err != nil {
		t.Fatal(err)
	}
	v, err := m.ReadSnapshotKey(in.Key)
	if err != nil {
		t.Fatal(err)
	}
	source, err := indexer.NewBTCAccountSource(in.RPC, in.host())
	if err != nil {
		t.Fatal(err)
	}
	l := in.open(t, ".", interruptVerifier{v, in.After})
	defer l.Close()
	mgr := indexer.BTCAccountIndexer{Ledger: l, Source: source}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mgr.Run(ctx, 100*time.Millisecond, 10*time.Second, 1)
	t.Fatal("second verified debit was never reached")
}

func interruptAccountBlock(t *testing.T, f *btcRegFixture, dir string, parent indexapi.AccountStatus,
	previous []indexapi.AccountPage, first, second indexapi.AccountEvent) {
	t.Helper()
	if first.Block.Height != parent.Head.Height+1 || second.Block != first.Block || first.Result.Private.Debit == nil ||
		*first.Result.Private.Debit != second.Result.Private.Statement.Reference {
		t.Fatal("expected two dependent M debits immediately after the checkpoint")
	}
	in := interruptInput{parent, *first.Result.Private.Debit, f.mKey, f.node.rpcURI()}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAccountBTCRegtestPrivate$", "-xap.interrupt-writer")
	cmd.Dir, cmd.Stdin = dir, bytes.NewReader(raw)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != interruptedExit || ctx.Err() != nil {
		t.Fatalf("writer did not stop during the block transaction: %v %s", err, out)
	}
	// Inspect the stopped test instance before a normal Indexer can catch up.
	v, err := m.ReadSnapshotKey(in.Key)
	if err != nil {
		t.Fatal(err)
	}
	l := in.open(t, dir, v)
	defer func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	}()
	q := indexapi.AccountQuery{HostQuery: parent.HostQuery, Head: parent.Head}
	for _, id := range []string{first.TxID, second.TxID} {
		q.TxID = id
		if _, err := l.Query(ctx, indexapi.AccountTxPath, q); !errors.Is(err, state.ErrNotFound) {
			t.Fatalf("uncommitted result %s: %v", id, err)
		}
	}
	payment := first.Result.Private.Statement.Intent
	q.TxID, q.Limit = "", indexapi.MaxItems
	for i, owner := range []string{payment.From, payment.To} {
		q.Owner = owner
		got, err := l.Query(ctx, indexapi.AccountBalancePath, q)
		if err != nil || !reflect.DeepEqual(got, previous[i]) {
			t.Fatalf("uncommitted T or M balance for %s: %v", owner, err)
		}
	}
	t.Logf("stopped inside block %d after verifying its second debit, durable state still at %d", first.Block.Height, parent.Head.Height)
}
