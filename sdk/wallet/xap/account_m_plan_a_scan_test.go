//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a && xap_m_long_prefix && (darwin || linux)

package xap_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"reflect"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

type planReceipt struct {
	position uint64
	note     m.Recovered
}

type planBalance struct {
	receipts  []planReceipt
	debit     m.RunDebit
	covered   int // prefix of the receipts whose block ends satisfy H < E
	waitDebit bool
}

// Account for every accepted movement, even beyond the last reusable
// block. A proof additionally needs the eligible receipts and debit.
func (a *planBalance) available() *big.Int {
	q := new(big.Int)
	for _, r := range a.receipts {
		q.Add(q, r.note.Amount)
	}
	return q.Sub(q, a.debit.Total())
}

func (a *planBalance) forProof() ([]planReceipt, error) {
	if a.waitDebit || a.covered == 0 {
		return nil, indexapi.ErrNotReady
	}
	return a.receipts[:a.covered:a.covered], nil
}

type planScan struct {
	view         m.RunView // latest observed candidate strictly below E
	lastOwned    m.RunView // latest covered candidate with a local M event
	byDeployment map[string]*planBalance
}

func planLongPrefix(t *testing.T) planAPrefix {
	t.Helper()
	return planPrefixThrough(t, ^uint64(0))
}

func planPrefixThrough(t *testing.T, height uint64) planAPrefix {
	t.Helper()
	return planPrefixLimit(t, 9, height)
}

func planPrefixLimit(t *testing.T, count int, height uint64) planAPrefix {
	t.Helper()
	prefix := planAPrefix{hash: sha256.Sum256([]byte("activation parent"))}
	for j, tip := range []uint64{110, 111, 113, 112, 116, 115, 123, 130, 136}[:count] {
		next, err := prefix.advance(planABlock{height: uint64(j + 1), parent: prefix.hash,
			hash: sha256.Sum256([]byte{byte(j + 1)}), btc: tip, eth: 2000})
		if err != nil {
			t.Fatal(err)
		}
		prefix = next
		if height < prefix.btc.Boundary() {
			break
		}
	}
	return prefix
}

// The closed two-party fixture has no private events outside either address
// history. Its referenced blocks all have an event visible to both parties.
// This is not a completeness proof for an arbitrary chain.
func scanPlanPair(t *testing.T, c *xap.IndexClient, invoice xap.BTCMInvoice, keys *xap.PersonalKeys,
	sys *m.RunSystem, conversion *m.SnapshotSystem, prefix planAPrefix) planScan {
	t.Helper()
	return scanPlanPages(t, c, invoice, keys, sys, conversion, prefix, 1)
}

func scanPlanPages(t *testing.T, c *xap.IndexClient, invoice xap.BTCMInvoice, keys *xap.PersonalKeys,
	sys *m.RunSystem, conversion *m.SnapshotSystem, prefix planAPrefix, limit int) planScan {
	t.Helper()
	return scanPlanScope(t, c, invoice, keys, sys, conversion, prefix, limit, nil)
}

// A transfer between two locally owned addresses appears in both feeds.
// Keep the original order within each feed and require identical copies.
func mergePlanEvents(t *testing.T, a, b []indexapi.AccountEvent) []indexapi.AccountEvent {
	t.Helper()
	out := make([]indexapi.AccountEvent, 0, len(a)+len(b))
	for len(a) != 0 && len(b) != 0 {
		x, y := a[0], b[0]
		switch {
		case x.Block.Height < y.Block.Height || x.Block.Height == y.Block.Height && x.Position < y.Position:
			out, a = append(out, x), a[1:]
		case y.Block.Height < x.Block.Height || x.Block.Height == y.Block.Height && y.Position < x.Position:
			out, b = append(out, y), b[1:]
		default:
			if !reflect.DeepEqual(x, y) {
				t.Fatal("subaccount histories disagree at the same block position")
			}
			out, a, b = append(out, x), a[1:], b[1:]
		}
	}
	return append(append(out, a...), b...)
}

// The sibling supplies public events only. Open and account for exactly
// one address. Even the combined view needs an independent completeness
// check if there can be events outside these histories.
func scanPlanScope(t *testing.T, c *xap.IndexClient, invoice xap.BTCMInvoice, keys *xap.PersonalKeys,
	sys *m.RunSystem, conversion *m.SnapshotSystem, prefix planAPrefix, limit int, sibling *xap.BTCMInvoice) planScan {
	t.Helper()
	scan, err := readPlanScope(t, c, invoice, keys, sys, conversion, prefix, limit, sibling, nil)
	if err != nil {
		t.Fatal(err)
	}
	return scan
}

var errPlanRefMissing = xap.ErrPlanRefForTest
var errPlanRows = xap.ErrPlanRowsForTest

// Local comparison only. An empty-block audit supplies just the points.
// The interleaved audit also checks the order of successful M actions.
// Neither supplies a wallet state or a tree. Recompute every reference.
type planRefPoints struct {
	host   indexapi.HostQuery
	head   indexapi.Frontier
	points map[string]indexapi.Frontier
	audit  *planActionAudit
}

func readPlanScope(t *testing.T, c *xap.IndexClient, invoice xap.BTCMInvoice, keys *xap.PersonalKeys,
	sys *m.RunSystem, conversion *m.SnapshotSystem, prefix planAPrefix, limit int, sibling *xap.BTCMInvoice,
	extra *planRefPoints) (planScan, error) {
	t.Helper()
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	s, err := c.AccountStatus(ctx)
	if err != nil {
		return planScan{}, err
	}
	if !s.Ready || prefix.height == 0 {
		return planScan{}, indexapi.ErrNotReady
	}
	if s.Rules.MProfile != conversion.Profile() || s.Head.Height < 0 {
		t.Fatal("missing profile or active head")
	}
	if extra != nil && (extra.host != s.HostQuery || extra.head != s.Head) {
		return planScan{}, indexapi.ErrChanged
	}
	script := acctScript(t, invoice.Address, &chaincfg.RegressionNetParams)
	ck(accountbtc.CheckInvoice(s.Rules.Bitcoin, script, invoice.View, invoice.Signature))
	self, err := keys.Recipient()
	ck(err)
	if self.ViewPublicKey != invoice.View {
		t.Fatal("wrong imported viewing key")
	}
	owner := hex.EncodeToString(script)
	// The BTC tip and account cursors can survive a ledger reopen with
	// different confirmed facts. Pin the endpoint's replay epoch around
	// the whole scan, before combining pages or opening any receipts.
	height := uint64(s.Head.Height)
	pin := indexapi.FeeRangeRequest{Query: indexapi.Query{Scope: indexapi.Live}, Chain: s.Chain, From: height, To: height}
	start, err := c.FeeRange(ctx, pin)
	if err != nil {
		return planScan{}, err
	}
	if tip, ok := start.View.Tip(s.Chain); !ok || tip != s.Head {
		return planScan{}, indexapi.ErrChanged
	}
	pin.ExpectedView = &start.View
	read := func(path, address string) (indexapi.AccountPage, error) {
		t.Helper()
		q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: address, Limit: limit}
		var result indexapi.AccountPage
		for {
			page, err := c.AccountRead(ctx, path, q)
			if err != nil {
				return indexapi.AccountPage{}, err
			}
			for _, e := range page.Events {
				p := e.Result.Private
				if p == nil || p.Statement.Intent.From == address || p.Statement.Intent.To == address {
					continue
				}
				// The fee payer also gets a history row. Require its actual
				// public GAS charge. Replay the private effect below for the
				// block roots, without opening it as a local receipt or debit.
				if e.FeePayer != address || p.Statement.FeePayer != address ||
					e.Result.Fee == nil || e.Result.Fee.Sign() <= 0 {
					t.Fatal("payment outside the requested address history")
				}
				charges := 0
				for _, change := range e.Result.Changes {
					if change.Owner == address {
						if change.DeployID != s.Rules.GasTxID || change.Delta == nil ||
							new(big.Int).Neg(change.Delta).Cmp(e.Result.Fee) != 0 {
							t.Fatal("wrong fee-only account change")
						}
						charges++
					}
				}
				if charges != 1 {
					t.Fatal("expected one public fee on the sponsor")
				}
			}
			result.Registry = append(result.Registry, page.Registry...)
			result.Events = append(result.Events, page.Events...)
			if page.Next == "" {
				return result, nil
			}
			q.After = page.Next
		}
	}
	registry, err := read(indexapi.AccountRegistryPath, "")
	if err != nil {
		return planScan{}, err
	}
	history, err := read(indexapi.AccountHistoryPath, owner)
	if err != nil {
		return planScan{}, err
	}
	var related indexapi.AccountPage
	if sibling != nil {
		other := acctScript(t, sibling.Address, &chaincfg.RegressionNetParams)
		ck(accountbtc.CheckInvoice(s.Rules.Bitcoin, other, sibling.View, sibling.Signature))
		address := hex.EncodeToString(other)
		if address == owner || sibling.View == invoice.View {
			t.Fatal("expected distinct HD subaccounts")
		}
		related, err = read(indexapi.AccountHistoryPath, address)
		if err != nil {
			return planScan{}, err
		}
	}
	binding, err := c.AccountRead(ctx, indexapi.AccountBalancePath, indexapi.AccountQuery{
		HostQuery: s.HostQuery, Head: s.Head, Owner: owner, Limit: 1})
	if err != nil {
		return planScan{}, err
	}
	if _, err := c.FeeRange(ctx, pin); err != nil {
		return planScan{}, err
	}
	assets, events := registry.Registry, history.Events
	if sibling != nil {
		events = mergePlanEvents(t, events, related.Events)
	}
	if extra != nil && extra.audit != nil {
		if sibling != nil {
			t.Fatal("independent replay must use only the importing address")
		}
		events, err = extra.audit.reconcile(owner, events)
		if err != nil {
			return planScan{}, err
		}
	}
	replay, err := xap.NewPlanReplayForTest(s, owner, keys, assets, sys, conversion)
	if err != nil {
		return planScan{}, err
	}
	// Collect all referenced block ends first. Later payments may refer
	// to earlier blocks. Check for disagreements even across page breaks.
	blocks := map[int64]indexapi.Frontier{s.Head.Height: s.Head}
	// FeeRange already returns a pinned BTC block identity at the
	// maturity boundary. It can locate an otherwise invisible empty
	// block. Recompute the roots and match the payment's full Ref below.
	// Maturity alone never certifies an M root.
	for _, chain := range start.View.Chains {
		if chain.Chain != s.Chain {
			continue
		}
		point := chain.Mature
		if point.Height >= int64(s.StartHeight) && point.Height < s.Head.Height && uint64(point.Height) < prefix.btc.Boundary() {
			blocks[point.Height] = point
		}
	}
	expected := make(map[int64]string)
	var prior indexapi.AccountEvent
	for _, e := range events {
		h := e.Block.Height
		if e.Block.Validate() != nil || h < int64(s.StartHeight) || h > s.Head.Height ||
			prior.TxID != "" && (h < prior.Block.Height || h == prior.Block.Height && e.Position <= prior.Position) {
			t.Fatal("noncanonical event order")
		}
		prior = e
		if block, ok := blocks[h]; ok && block != e.Block {
			return planScan{}, indexapi.ErrChanged
		}
		blocks[h] = e.Block
		p := e.Result.Private
		if extra == nil || p == nil || p.Debit == nil {
			continue
		}
		ref := p.Statement.Intent.Ref
		point, ok := extra.points[ref]
		if !ok {
			continue
		}
		pos := point.Height
		if point.Validate() != nil || pos < int64(s.StartHeight) || pos >= h || uint64(pos) >= prefix.btc.Boundary() ||
			expected[pos] != "" && expected[pos] != ref {
			return planScan{}, indexapi.ErrChanged
		}
		if block, ok := blocks[pos]; ok && block != point {
			return planScan{}, indexapi.ErrChanged
		}
		blocks[pos], expected[pos] = point, ref
	}
	heights := make([]int64, 0, len(blocks))
	for h := range blocks {
		heights = append(heights, h)
	}
	slices.Sort(heights)
	// The fixture controls which block identities are available. The SDK
	// performs the same ordered replay for partial and complete evidence.
	for _, h := range heights {
		point := blocks[h]
		var coverage *m.RunCoverage
		if uint64(h) < prefix.btc.Boundary() {
			hash, err := indexapi.ParseID(point.Hash)
			ck(err)
			cov := prefix.btcCoverage(uint64(h), uint64(h), hash, hash)
			coverage = &cov
		}
		n := 0
		for n < len(events) && events[n].Block == point {
			n++
		}
		ref, err := replay.BlockForTest(ctx, point, events[:n], coverage, keys)
		if err != nil {
			return planScan{}, err
		}
		if want := expected[h]; want != "" && ref != want {
			return planScan{}, indexapi.ErrChanged
		}
		events = events[n:]
	}
	if len(events) != 0 || binding.Private == nil {
		t.Fatal("incomplete pinned address history")
	}
	view, last, balances, err := replay.FinishForTest(*binding.Private)
	if err != nil {
		return planScan{}, err
	}
	if extra != nil && extra.audit != nil && view.Ref != extra.audit.tip {
		return planScan{}, errPlanRows
	}
	scan := planScan{view: view, lastOwned: last, byDeployment: make(map[string]*planBalance)}
	for id, balance := range balances {
		debit, covered, waiting, receipts := balance.RowsForTest()
		b := &planBalance{debit: debit, covered: covered, waitDebit: waiting}
		for _, receipt := range receipts {
			b.receipts = append(b.receipts, planReceipt{position: receipt.Position, note: receipt.Note})
		}
		scan.byDeployment[id] = b
	}
	return scan, nil
}
