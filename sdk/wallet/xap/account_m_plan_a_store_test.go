//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"io"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"

	"github.com/dgraph-io/badger/v4"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// The command uses gnark's console logger. Check every line after Wait,
// without printing raw contents, even on failure.
type planOutput struct{ bytes.Buffer }

func (o *planOutput) check(t *testing.T, verified int) {
	t.Helper()
	raw := o.Bytes()
	defer clear(raw)
	color := regexp.MustCompile(`\x1b\[[0-9;]+m`)
	timing := regexp.MustCompile(`^[0-9]{2}:[0-9]{2}:[0-9]{2} DBG verifier done backend=groth16 curve=bn254 took=[0-9]+(\.[0-9]+)?$`)
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	for j, line := range lines {
		plain := color.ReplaceAll(line, nil)
		ok := timing.Match(plain)
		clear(plain)
		if !ok {
			t.Fatalf("unexpected Indexer output at line %d of %d (%d bytes)", j+1, len(lines), len(line))
		}
	}
	if len(lines) != verified {
		t.Fatalf("got %d verifier timings, expected %d", len(lines), verified)
	}
	t.Logf("cold Indexer stdout and stderr: %d bytes, only %d verifier timings", len(raw), verified)
}

// Only for a closed disposable Indexer. Use its existing checksummed
// local records to compare the observed public data against the ledger.
const planRowPrefix = "xap-effective/account-"

func readPlanRow(t *testing.T, tx *badger.Txn, key string, dst any) []byte {
	t.Helper()
	item, err := tx.Get([]byte(planRowPrefix + key))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := item.ValueCopy(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 34 || raw[0] != 1 || sha256.Sum256(raw[33:]) != [32]byte(raw[1:33]) {
		t.Fatal("invalid local record")
	}
	d := gob.NewDecoder(bytes.NewReader(raw[33:]))
	if err := d.Decode(dst); err != nil {
		t.Fatal(err)
	}
	if d.Decode(new(any)) != io.EOF {
		t.Fatal("trailing local record data")
	}
	return raw[33:]
}

// Inspect only the closed cold instance of the two-asset regtest. A separate
// live instance supplies public events at the same tip. The last four payment
// blocks contain no mints, conversions or other XAP business.
func checkPlanStore(t *testing.T, dir string, c *xap.IndexClient, s indexapi.AccountStatus, script []byte, ref [32]byte) {
	t.Helper()
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	page := func(path, owner string) indexapi.AccountPage {
		t.Helper()
		p, err := c.AccountRead(context.Background(), path, indexapi.AccountQuery{
			HostQuery: s.HostQuery, Head: s.Head, Owner: owner, Limit: indexapi.MaxItems})
		ck(err)
		if p.Next != "" {
			t.Fatal("expected the full two-asset fixture in one page")
		}
		return p
	}
	reg := page(indexapi.AccountRegistryPath, "").Registry
	events := page(indexapi.AccountHistoryPath, hex.EncodeToString(script)).Events
	if len(reg) != 2 || reg[0].TxID != s.Rules.GasTxID || reg[1].Terms.Ticker != "amber" {
		t.Fatal("wrong audit registry")
	}
	domain, err := indexapi.ParseID(s.Instance)
	ck(err)
	trees := m.NewPlanTrees()
	for _, asset := range reg {
		ck(trees.Register(s.Rules.Bitcoin, asset))
	}

	db, err := badger.Open(badger.DefaultOptions(filepath.Join(dir, "btc-account")).WithReadOnly(true).WithLogger(nil))
	ck(err)
	defer func() { ck(db.Close()) }()
	ck(db.View(func(tx *badger.Txn) error {
		read := func(key string, dst any) {
			t.Helper()
			raw := readPlanRow(t, tx, key, dst)
			if bytes.Contains(raw, []byte("amber")) || bytes.Contains(raw, []byte(reg[1].TxID)) {
				t.Fatal("private payment record contained the second ticker or deployment text")
			}
		}
		var tip indexapi.Frontier
		read("tip/", &tip)
		if tip != s.Head {
			t.Fatal("closed and live ledgers disagree on the active branch")
		}
		bindings := map[string]account.MState{}
		keys := map[string]bool{}
		var sends, blocks, edits int
		for j, e := range events {
			effect := e.Result.Private
			if e.Block.Height < 135 {
				if effect != nil {
					if effect.Statement.Intent.Mode != account.ToM {
						t.Fatal("unexpected earlier M payment")
					}
					ck(trees.Record(domain, effect))
				}
				continue
			}
			sends++
			var record struct {
				Event    indexapi.AccountEvent
				HasNonce bool
			}
			key := "result/" + e.TxID
			keys[key] = true
			read(key, &record)
			if record.HasNonce || !reflect.DeepEqual(record.Event, e) {
				t.Fatal("stored result differs from the other Indexer's response")
			}
			checkPlanEvent(t, record.Event, s.Rules.GasTxID)
			h := uint64(e.Block.Height)
			height := binary.BigEndian.AppendUint64(nil, h)
			pos := string(binary.BigEndian.AppendUint32(height, e.Position))
			keys["fund/"+e.FeePayer+"\x00"+s.Rules.GasTxID] = true
			owners := map[string]bool{e.FeePayer: true}
			if effect != nil {
				i := effect.Statement.Intent
				owners[i.From], owners[i.To] = true, true
				bindings[i.From], bindings[i.To] = *effect.Debit, *effect.Credit
				keys["m/"+i.From+"\x00"], keys["m/"+i.To+"\x00"] = true, true
				p, err := m.PlanPayment(i)
				ck(err)
				marker := "plan-nf/" + string(p.NF[:])
				keys[marker], keys["plan-trees/"] = true, true
				var debit uint64
				read(marker, &debit)
				if debit != trees.Debits.Next {
					t.Fatal("marker does not point to the accepted debit")
				}
				ck(trees.Record(domain, effect))
			}
			for owner := range owners {
				key := "history/" + owner + "\x00" + pos
				keys[key] = true
				var id string
				read(key, &id)
				if id != e.TxID {
					t.Fatal("address history does not point to the original")
				}
			}
			if j+1 < len(events) && events[j+1].Block == e.Block {
				continue
			}
			blocks++
			hash, err := indexapi.ParseID(e.Block.Hash)
			ck(err)
			prefix := planPrefixThrough(t, h)
			id, history, err := trees.Certify(domain, prefix.btcCoverage(h, h, hash, hash))
			ck(err)
			key = "plan-ref/" + string(id[:])
			keys[key] = true
			var cert m.PlanHistory
			read(key, &cert)
			if cert != history || tip == e.Block && id != ref {
				t.Fatal("stored history does not certify the recomputed block-end roots")
			}
			// The block undo names each changed key exactly once, including
			// deletions. No private deployment-keyed balance may be edited.
			var undo []struct{ Key []byte }
			read("undo/"+string(height), &undo)
			for _, entry := range undo {
				k, ok := bytes.CutPrefix(entry.Key, []byte(planRowPrefix))
				if !ok || !keys[string(k)] {
					t.Fatalf("unexpected or repeated payment edit at height %d", h)
				}
				delete(keys, string(k))
				edits++
			}
			if len(keys) != 0 {
				t.Fatalf("incomplete payment undo at height %d", h)
			}
		}
		var stored m.PlanTrees
		read("plan-trees/", &stored)
		if sends != 7 || blocks != 4 || len(bindings) != 2 || stored.Income.Next != 8 ||
			stored.Debits.Next != 6 || !reflect.DeepEqual(stored, trees) {
			t.Fatal("incomplete dual-asset history or unexpected tree state")
		}
		for owner, want := range bindings {
			var state account.MState
			read("m/"+owner+"\x00", &state)
			if state != want {
				t.Fatal("account binding differs from its last public effect")
			}
		}
		t.Logf("closed Badger matched %d SendM results, %d markers, %d block certificates and %d undo keys", sends, stored.Debits.Next, blocks, edits)
		return nil
	}))
}
