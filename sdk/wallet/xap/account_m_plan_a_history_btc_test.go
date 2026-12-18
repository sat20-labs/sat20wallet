//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"context"
	"encoding/binary"
	"math/big"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dgraph-io/badger/v4"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/indexer"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// A full public replay for comparison with the address feed. This test
// fixture has no wire representation, wallet keys or private openings.
type planActionAudit struct {
	tip   [32]byte
	order []indexapi.AccountEvent
}

// Only unrelated actions can fill gaps. Every action involving this
// address (including a sponsored payment) must come from its own pages.
func (a *planActionAudit) reconcile(owner string, local []indexapi.AccountEvent) ([]indexapi.AccountEvent, error) {
	var private []indexapi.AccountEvent
	for _, e := range local {
		if e.Result.Private != nil {
			private = append(private, e)
		}
	}
	rest, err := xap.MatchPlanRowsForTest(owner, private, a.order)
	if err != nil || len(rest) != 0 {
		return nil, errPlanRows
	}
	return a.order, nil
}

// Indexer-side test control. Walk actual BTC blocks in their original
// order and read the results from a separate, closed, disposable ledger.
// Never consult the address index, the test payment list or wallet state.
func auditPlanActions(t *testing.T, f *btcRegFixture, dir string, s indexapi.AccountStatus) planRefPoints {
	t.Helper()
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	source, err := indexer.NewBTCAccountSource(f.node.rpcURI(), interruptInput{Parent: s}.host())
	ck(err)
	db, err := badger.Open(badger.DefaultOptions(filepath.Join(dir, "btc-account")).WithReadOnly(true).WithLogger(nil))
	ck(err)
	defer func() { ck(db.Close()) }()
	domain, err := indexapi.ParseID(s.Instance)
	ck(err)
	points := planRefPoints{host: s.HostQuery, head: s.Head, points: make(map[string]indexapi.Frontier), audit: new(planActionAudit)}
	trees := m.NewPlanTrees()
	fees := new(big.Int)
	ck(db.View(func(tx *badger.Txn) error {
		var tip indexapi.Frontier
		readPlanRow(t, tx, "tip/", &tip)
		if !s.Ready || tip != s.Head || tip.Height < int64(s.StartHeight) {
			t.Fatal("replay tip disagrees with online account status")
		}
		var previous string
		for h := s.StartHeight; h <= uint64(tip.Height); h++ {
			block, err := source.ReadBlock(context.Background(), h, s.Rules.Bitcoin, s.MaxActionBytes)
			ck(err)
			var stored struct {
				Point  indexapi.Frontier
				Parent string
				Fees   *big.Int
			}
			readPlanRow(t, tx, "block/"+string(binary.BigEndian.AppendUint64(nil, h)), &stored)
			if stored.Point.Height != int64(h) || stored.Point.Hash != block.Point.Hash ||
				stored.Parent != block.Parent || h > s.StartHeight && block.Parent != previous {
				t.Fatalf("discontinuous replay at h%d", h)
			}
			previous = block.Point.Hash
			for _, action := range block.Actions {
				var result struct{ Event indexapi.AccountEvent }
				readPlanRow(t, tx, "result/"+action.TxID, &result)
				e := result.Event
				if e.Block != stored.Point || e.Position != action.Position || e.TxID != action.TxID || e.Result.Fee == nil {
					t.Fatalf("wrong archived result at h%d position %d", h, action.Position)
				}
				fees.Add(fees, e.Result.Fee)
				if e.Operation == envelope.Deploy && e.Result.Registration != nil {
					if action.Tx.Operation != envelope.Deploy || e.Result.Registration.TxID != action.TxID || !e.Result.Accepted() {
						t.Fatal("deployment does not match the original")
					}
					ck(trees.Register(s.Rules.Bitcoin, *e.Result.Registration))
				}
				effect := e.Result.Private
				if effect == nil {
					continue
				}
				i := effect.Statement.Intent
				if action.Invalid != "" || !e.Result.Accepted() || action.Tx.FeePayer != e.FeePayer ||
					!reflect.DeepEqual(action.Tx.Private, &i) {
					t.Fatalf("accepted M effect does not match BTC at h%d", h)
				}
				if i.Mode == account.SendM || i.Mode == account.ToT {
					if _, ok := points.points[i.Ref]; !ok {
						t.Fatalf("h%d references an unverified block", h)
					}
					p, err := m.PlanPayment(i)
					ck(err)
					var pos uint64
					readPlanRow(t, tx, "plan-nf/"+string(p.NF[:]), &pos)
					if pos != trees.Debits.Next {
						t.Fatal("debit marker disagrees with original order")
					}
				}
				ck(trees.Record(domain, effect))
				points.audit.order = append(points.audit.order, e)
			}
			if stored.Fees == nil || stored.Fees.Cmp(fees) != 0 {
				t.Fatalf("replayed fees disagree at h%d", h)
			}
			if trees.Registry.Next == 0 {
				continue
			}
			hash, err := indexapi.ParseID(block.Point.Hash)
			ck(err)
			prefix := planPrefixThrough(t, h)
			ref, expected, err := trees.Certify(domain, prefix.btcCoverage(h, h, hash, hash))
			ck(err)
			var history m.PlanHistory
			readPlanRow(t, tx, "plan-ref/"+string(ref[:]), &history)
			if history != expected {
				t.Fatalf("certificate does not match replay at h%d", h)
			}
			points.points[indexapi.Hex(ref)] = stored.Point
			points.audit.tip = ref
		}
		var final m.PlanTrees
		readPlanRow(t, tx, "plan-trees/", &final)
		if previous != tip.Hash || fees.Cmp(s.Fees) != 0 || !reflect.DeepEqual(trees, final) {
			t.Fatal("cold replay disagrees with final branch, fees or frontiers")
		}
		return nil
	}))
	t.Logf("h%d independently checked %d block ends, %d credits, %d debits", s.Head.Height, len(points.points),
		trees.Income.Next, trees.Debits.Next)
	return points
}
