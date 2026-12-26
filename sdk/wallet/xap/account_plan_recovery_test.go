//go:build xap_account_regtest && xap_plan_chain

package xap_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sn "github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcutil"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/xap-indexer/indexer"
	"github.com/sat20-labs/xap-indexer/state"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Only the two canonical host chains are shared. Each node checks the
// serialized native blocks independently and each index owns its databases.
func (r *planChainRun) peer(t *testing.T) *planChainRun {
	t.Helper()
	g := &planGethHost{url: r.g.url, network: r.g.network, payer: r.g.payer}
	g.endpoint = g.url
	g.open(t)
	t.Cleanup(func() { planOK(t, g.source.Close()) })
	var pos *planPOS
	if r.native.pos != nil {
		pos = &planPOS{pub: r.native.pos.pub}
		if r.native.pos.market != nil {
			pos.market = &planMarketNode{}
		}
	}
	p := &planChainRun{f: r.f, g: g, native: planNativeStart(t, pos, r.native.poolOwner, r.native.semi, r.native.configID), x: r.x, id: r.id, dir: t.TempDir(), verifier: r.verifier, baskets: r.baskets, cVerifier: r.cVerifier}
	p.start(t)
	return p
}

func (n *planNativeHost) follow(t *testing.T, other *planNativeHost) {
	t.Helper()
	n.followBlocks(t, other, nil)
}

func (n *planNativeHost) followBlocks(t *testing.T, other *planNativeHost, beforeLocator func(*btcutil.Block)) {
	t.Helper()
	for h := int32(n.tip().Height) + 1; h <= int32(other.tip().Height); h++ {
		b, err := other.node.BlockByHeight(h)
		planOK(t, err)
		raw, err := b.Bytes()
		planOK(t, err)
		copyBlock, err := btcutil.NewBlockFromBytes(raw)
		planOK(t, err)
		copyBlock.SetHeight(h)
		// Registrations and T spends need the follower's verified parent.
		// Commitment-only blocks can still sync during a host outage.
		for _, tx := range copyBlock.MsgBlock().Transactions {
			if _, ok := sncommon.PlanLocator(tx); !ok && !tx.IsNativeXAP() {
				continue
			}
			tip := n.tip()
			// The node checks the exact interval. Even BTC withdrawals
			// pin both branches for previously accepted settlements.
			needETH := false
			for _, member := range copyBlock.MsgBlock().Transactions {
				ref, anchor := sncommon.PlanLocator(member)
				_, withdraw := txscript.NativeXAPWithdrawSource(member)
				if withdraw || anchor && ref.Chain == accounteth.Chain {
					needETH = true
					break
				}
			}
			for until := time.Now().Add(max(40*time.Second, n.replayWait)); ; {
				parent, head, err := n.live.BTCOrigin()
				if err == nil && needETH {
					p, _, readyErr := n.live.ETHOrigin()
					if readyErr != nil || p != tip {
						err = chainview.ErrNotReady
					}
				}
				if err == nil && parent == tip {
					break
				}
				if time.Now().After(until) || err != nil && !errors.Is(err, chainview.ErrNotReady) {
					t.Fatalf("block %d expected source parent %+v, got %+v at BTC %+v: %v", h, tip, parent, head, err)
				}
				select {
				case <-t.Context().Done():
					t.Fatal(t.Context().Err())
				case <-time.After(25 * time.Millisecond):
				}
			}
			if beforeLocator != nil {
				beforeLocator(copyBlock)
			}
			break
		}
		main, orphan, err := n.node.ProcessBlock(copyBlock, sn.BFNone)
		planOK(t, err)
		if !main || orphan || *copyBlock.Hash() != *b.Hash() {
			t.Fatal("independent node rejected canonical history")
		}
		n.advanceSorter(t, h)
	}
	if n.tip() != other.tip() {
		t.Fatal("native tips differ")
	}
}

func TestAccountPlanRecovery(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	f, x := r.f, r.x
	peer := r.peer(t)
	agree := func(height int64) indexapi.AccountStatus {
		t.Helper()
		left := acctReady(t, f, r.c, height)
		right := acctReady(t, f, peer.c, height)
		a, err := r.native.ready()
		planOK(t, err)
		b, err := peer.native.ready()
		planOK(t, err)
		if left.Head != right.Head || left.Instance != right.Instance || left.Fees.Cmp(right.Fees) != 0 ||
			a.Parent != b.Parent || !slices.Equal(a.Hosts, b.Hosts) {
			t.Fatalf("independent account views disagree at %d", height)
		}
		return left
	}
	initial := agree(115)
	terms := acctTerms("xapethfork", 100)
	terms.SelfMint, terms.MintChain = false, accounteth.Chain
	dep, err := r.c.SignBTCAccount(ctx, f.host, &chaincfg.RegressionNetParams, x, acctReq(r.spend,
		accountbtc.Instruction{Operation: envelope.Deploy, GasFee: acctGas(10000), Terms: &terms}))
	planOK(t, err)
	event := sendAcct(t, f, r.c, dep, 116)
	checkAcctFee(t, event, acctGas(10000), true)
	acctBlocks(t, f, 5)
	before := agree(121)
	fees := indexapi.FeeRangeRequest{Chain: accounteth.Chain, From: 1, To: 1}
	old := checkFeeRange(t, r.c, fees, 0, 0)
	// This host cannot publish, but it must still accept a block built
	// by the ready peer from the correct parent and committed observations.
	r.g.offline.Store(true)
	paused, err := r.c.AccountStatus(ctx)
	planOK(t, err)
	if paused.Ready || paused.Fees != nil || paused.Head != before.Head {
		t.Fatal("unavailable reader published account state")
	}
	peer.native.confirm(t, peer.replay(t))
	r.native.follow(t, peer.native)
	if _, err := r.native.ready(); !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("history sync enabled production during host outage: %v", err)
	}
	origin := indexapi.ExternalCut{Chain: x.Chain, Native: r.native.tip(),
		Block: indexapi.TransactionBlock{Height: 116, Hash: event.Block.Hash}}
	if _, err := r.c.ExternalPosition(ctx, origin); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("partial external source during Geth outage: %v", err)
	}
	if partial, err := r.c.FeePoolAt(ctx, x.Chain, origin.Native); !errors.Is(err, indexapi.ErrNotReady) || partial.Collected != nil {
		t.Fatalf("partial BTC fee pool during Geth outage: %v", err)
	}
	if _, err := r.c.BTCTransaction(ctx, dep.HostTxID()); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("deployment history exposed during Geth outage: %v", err)
	}
	r.g.offline.Store(false)
	agree(121)
	original, err := r.c.BTCTransaction(ctx, dep.HostTxID())
	planOK(t, err)
	if original.Confirmations != 6 || !bytes.Equal(original.Host.Original, dep.Bytes()) || len(original.Host.Prevouts) != 1 ||
		original.Host.Event == nil || !reflect.DeepEqual(*original.Host.Event, event) {
		t.Fatal("original BTC deployment evidence missing")
	}
	beforeCut, err := r.c.ExternalPosition(ctx, origin)
	planOK(t, err)
	if beforeCut.Mature || beforeCut.Collected.Cmp(acctGas(10000)) != 0 || beforeCut.BlockFees.Cmp(beforeCut.Collected) != 0 {
		t.Fatal("unexpected original deployment or depth")
	}
	shared := indexapi.ExternalCut{Chain: x.Chain, Native: origin.Native, Block: indexapi.TransactionBlock{Height: 111}}
	pivot, err := r.c.ExternalPosition(ctx, shared)
	planOK(t, err)
	if !pivot.Mature || pivot.Bitcoin.Tip() != 121 || pivot.Collected.Sign() != 0 {
		t.Fatal("wrong common ancestor before BTC replacement")
	}
	shared.Block = pivot.Block
	fees.ExpectedView = &old
	if _, err := r.c.FeeRange(ctx, fees); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("old native fee view accepted: %v", err)
	}
	fees.ExpectedView = nil
	old = checkFeeRange(t, r.c, fees, 0, 0)
	t.Log("ready peer produced a block, paused node synchronized it and resumed on the same endpoint")

	// The follower first goes offline before the preflight. Keep its
	// original ledgers intact for the intermediate restart checks.
	peer.stop()
	// Replace exactly six old Bitcoin blocks. The replacement omits the
	// deployment, then includes the original signed bytes one block later.
	f.node.call(t, ctx, "", "invalidateblock", []any{event.Block.Hash}, nil)
	if !f.node.inMempool(t, ctx, dep.HostTxID()) {
		t.Fatal("detached deployment not returned to Bitcoin mempool")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	peer.interruptReplay(t, before, 116)
	removed := agree(116)
	if removed.Head.Hash == event.Block.Hash || removed.Fees.Cmp(initial.Fees) != 0 {
		t.Fatal("detached deployment fee survived six-block reorg")
	}
	for _, p := range []*planChainRun{r, peer} {
		if _, err := p.c.ExternalEvent(ctx, x.Chain, dep.HostTxID(), origin.Native); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("detached unconfirmed deployment returned a native position: %v", err)
		}
		pending, err := p.c.BTCTransaction(ctx, dep.HostTxID())
		planOK(t, err)
		if pending.Host.State != "pending" || pending.Host.Event != nil || len(pending.Host.Prevouts) != 0 ||
			!bytes.Equal(pending.Host.Original, dep.Bytes()) {
			t.Fatal("detached BTC transaction kept a canonical deployment")
		}
		if _, err := p.c.ETHMintBatch(ctx, terms.Ticker); !errors.Is(err, indexapi.ErrNotFound) {
			t.Fatalf("detached deployment still offered an ETH batch: %v", err)
		}
		if _, _, err := p.c.AccountSupply(ctx, terms.Ticker); !errors.Is(err, indexapi.ErrNotFound) {
			t.Fatalf("detached ETH supply remained available: %v", err)
		}
		if _, err := p.c.ETHBalance(ctx, p.g.payer, terms.Ticker); !errors.Is(err, indexapi.ErrNotFound) {
			t.Fatalf("detached BTC registration survived in ETH: %v", err)
		}
	}
	fees.ExpectedView = &old
	if _, err := r.c.FeeRange(ctx, fees); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("ETH query accepted view for old BTC branch: %v", err)
	}
	r.native.confirm(t, r.replay(t))
	peer.native.follow(t, r.native)
	agree(116)
	h := r.native.history(t)
	w, err := h.At(x.Chain, h.Head())
	planOK(t, err)
	if w.Tip() != 116 || w.Boundary() != 127 || w.Covers(127) || !w.Covers(126) {
		t.Fatal("falling T changed the inherited boundary or certified E")
	}
	for _, run := range []*planChainRun{r, peer} {
		if _, err := run.c.ExternalPosition(ctx, origin); !errors.Is(err, indexapi.ErrChanged) {
			t.Fatalf("detached BTC source hash was accepted at a historical observation: %v", err)
		}
		past, err := run.c.ExternalPosition(ctx, shared)
		planOK(t, err)
		now := shared
		now.Native = h.Head()
		fallen, err := run.c.ExternalPosition(ctx, now)
		planOK(t, err)
		if !past.Mature || fallen.Mature || !fallen.Covered || fallen.Bitcoin != w ||
			past.Bitcoin.Boundary() != fallen.Bitcoin.Boundary() || past.Block != fallen.Block {
			t.Fatal("BTC source depth must track T independently of the inherited E")
		}
		now.Block = indexapi.TransactionBlock{Height: 116, Hash: removed.Head.Hash}
		replaced, err := run.c.ExternalPosition(ctx, now)
		planOK(t, err)
		if replaced.Collected.Sign() != 0 || replaced.BlockFees.Sign() != 0 {
			t.Fatal("replaced source retained detached fees")
		}
		earlier, err := run.c.FeePoolAt(ctx, x.Chain, origin.Native)
		planOK(t, err)
		current, err := run.c.FeePoolAt(ctx, x.Chain, now.Native)
		planOK(t, err)
		if earlier.Heads != current.Heads || earlier.Through == nil || earlier.Through.Height != 115 ||
			current.Through == nil || current.Through.Height != 110 || earlier.Collected.Sign() != 0 || current.Collected.Sign() != 0 {
			t.Fatal("fee cutoff followed E after T fell or retained fees from a detached block")
		}
	}
	acctBlocks(t, f, 1)
	again := agree(117)
	if again.Fees.Cmp(before.Fees) != 0 {
		t.Fatal("re-included deployment charged the wrong fee")
	}
	for _, p := range []*planChainRun{r, peer} {
		repacked := indexapi.ExternalCut{Chain: x.Chain, Native: h.Head(),
			Block: indexapi.TransactionBlock{Height: 117, Hash: again.Head.Hash}}
		facts, err := p.c.ExternalPosition(ctx, repacked)
		planOK(t, err)
		if facts.Seen || facts.Mature || facts.Collected.Cmp(beforeCut.Collected) != 0 ||
			facts.BlockFees.Cmp(beforeCut.BlockFees) != 0 {
			t.Fatal("re-inclusion should collect the fee once without advancing T")
		}
		matched, err := p.c.ExternalEvent(ctx, x.Chain, dep.HostTxID(), h.Head())
		planOK(t, err)
		if matched.Block != repacked.Block || matched.Heads != facts.Heads || matched.Confirmations != 1 ||
			matched.Seen || matched.Successors != 0 || matched.Mature || !matched.Result.Accepted() {
			t.Fatal("re-included BTC original was assigned its detached depth or native observation")
		}
		pool, err := p.c.FeePoolAt(ctx, x.Chain, h.Head())
		planOK(t, err)
		if pool.Heads != matched.Heads || pool.Through == nil || pool.Through.Height != 110 ||
			pool.Mature.Sign() != 0 || pool.Pending.Cmp(acctGas(10000)) != 0 || pool.Collected.Cmp(pool.Pending) != 0 {
			t.Fatal("re-inclusion at 117 must restore the fee once, still pending at T=116")
		}
		reloaded, err := p.c.BTCTransaction(ctx, dep.HostTxID())
		planOK(t, err)
		if reloaded.Host.Event == nil || !reloaded.Host.Event.Result.Accepted() || reloaded.Confirmations != 1 ||
			reloaded.Host.Event.Block != again.Head || reloaded.Host.Event.Result.Registration.Height != 117 ||
			!bytes.Equal(reloaded.Host.Original, original.Host.Original) || !reflect.DeepEqual(reloaded.Host.Prevouts, original.Host.Prevouts) {
			t.Fatal("same BTC deployment must acquire the new inclusion height and retain original authorization")
		}
		totals, heads, err := p.c.AccountSupply(ctx, terms.Ticker)
		planOK(t, err)
		if totals.Asset.TxID != dep.HostTxID() || totals.Asset.Height != 117 || totals.Asset.Issued.Sign() != 0 ||
			heads.Bitcoin.Height != 117 || indexapi.Hex(heads.Bitcoin.Hash) != again.Head.Hash {
			t.Fatal("ETH issuance bound to wrong BTC deployment")
		}
		a, err := p.c.ETHBalance(ctx, p.g.payer, terms.Ticker)
		planOK(t, err)
		if a.DeployID != dep.HostTxID() || a.Spendable.Sign() != 0 || a.Immature.Sign() != 0 {
			t.Fatal("ETH registry missed canonical BTC re-inclusion")
		}
	}
	t.Log("six-block replacement withdrew the ETH registration and fee, T fell to 116, E stayed 127, re-included once at 117")
	// Only the remaining writer observes the destructive seven-block test.
	// The ordinary regression helper restores the authenticated branch.
	peer.stop()
	exerciseDeepAccountFork(t, f, r.c)
	if _, err := r.native.ready(); !errors.Is(err, chainview.ErrNotReady) {
		t.Fatalf("native candidate survived deep replacement: %v", err)
	}
	if _, err := r.c.ETHBalance(ctx, r.g.payer, terms.Ticker); !errors.Is(err, indexapi.ErrNotReady) {
		t.Fatalf("deep replacement left ETH available: %v", err)
	}
	halt := r.stoppedPlan(t, 7, 0)
	var first state.PlanRecovery
	r.offlinePlan(t, func(s *indexer.PlanAccounts) {
		first = reviewPlan(t, s, halt.Active)
		// Close the writer after checking both chains, before approval.
	})
	r.offlinePlan(t, func(s *indexer.PlanAccounts) {
		stopped, err := s.InspectRecovery()
		planOK(t, err)
		progress, err := s.Progress(ctx)
		planOK(t, err)
		if stopped.Phase != state.PlanStopped || stopped.Reason != "review_interrupted" ||
			progress.Ready || progress.Observed != nil || progress.Reason != stopped.Reason || s.Waiting().Reason != stopped.Reason ||
			stopped.Active != halt.Active || stopped.LastBTC != halt.LastBTC || !stopped.Manual {
			t.Fatal("unconfirmed review escaped restart")
		}
		if err := s.ConfirmRecovery(ctx, first); !errors.Is(err, state.ErrViewChanged) {
			t.Fatalf("accepted pre-restart review: %v", err)
		}
		next := reviewPlan(t, s, halt.Active)
		acctBlocks(t, f, 1)
		if err := s.ConfirmRecovery(ctx, next); !errors.Is(err, state.ErrViewChanged) {
			t.Fatalf("accepted review after BTC advanced: %v", err)
		}
		held, err := s.InspectRecovery()
		planOK(t, err)
		if held.Phase != state.PlanStopped || held.Reason != "review_invalidated" ||
			s.Waiting().Reason != held.Reason ||
			held.Active != halt.Active || held.LastBTC != halt.LastBTC || !held.Manual {
			t.Fatal("moved the serving branch after the review became stale")
		}
	})
	r.confirmPlan(t, halt)
	after := acctReady(t, f, r.c, 125)
	replayed, _, err := r.c.AccountSupply(ctx, terms.Ticker)
	planOK(t, err)
	if after.Fees.Cmp(again.Fees) != 0 || replayed.Asset.TxID != dep.HostTxID() ||
		replayed.Asset.Height != 117 || replayed.Asset.Issued.Sign() != 0 {
		t.Fatal("review replay changed fees or deployment")
	}
	t.Log("BTC 7-block stop retained through restart, stale reviews rejected, fresh confirmation persisted with one deployment fee")
}

// Open the same stores without starting the writer or an HTTP service.
// No test can release a stop by assigning flags or editing the database.
func (r *planChainRun) offlinePlan(t *testing.T, check func(*indexer.PlanAccounts)) {
	t.Helper()
	s, ledger := r.openPlan(t)
	defer func() {
		planOK(t, errors.Join(s.CloseRecovery(), ledger.Close()))
	}()
	check(s)
}

// Use the normal writer's batch boundary to stop between commits. The
// next poll is disabled for this round. No timers decide when we cancel.
func (r *planChainRun) interruptReplay(t *testing.T, before indexapi.AccountStatus, height int64) {
	t.Helper()
	steps := int(height - int64(before.StartHeight) + 1)
	var previous state.PlanRecovery
	for _, stage := range []struct {
		batch    int
		phase    string
		progress int64
	}{
		{1, state.PlanCollected, -1},
		{2, state.PlanBuilding, int64(before.StartHeight)},
		{steps + 2, state.PlanChecking, height},
	} {
		r.offlinePlan(t, func(s *indexer.PlanAccounts) {
			start, err := s.InspectRecovery()
			planOK(t, err)
			if previous.Revision != 0 && start != previous || start.LastBTC != before.Head || start.Manual {
				t.Fatalf("wrong serving selector on restart at %s", stage.phase)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.Run(ctx, time.Hour, 40*time.Second, stage.batch)
			}()
			defer func() { cancel(); <-done }()
			for {
				got, err := s.InspectRecovery()
				planOK(t, err)
				if got.Active != start.Active || got.LastBTC != start.LastBTC || got.LastETH != start.LastETH || got.Manual {
					t.Fatalf("intermediate data escaped during %s: %+v", stage.phase, got)
				}
				if got.Candidate > start.Revision && got.Phase == stage.phase {
					previous = got
					break
				}
				select {
				case <-done:
					t.Fatalf("replay ended at %s before %s", got.Phase, stage.phase)
				case <-time.After(15 * time.Millisecond):
				}
			}
			if _, err := s.CurrentNative(); !errors.Is(err, chainview.ErrNotReady) {
				t.Fatalf("interrupted rebuild allowed a proposal: %v", err)
			}
			if _, err := s.Read(t.Context()); !errors.Is(err, state.ErrNotReady) {
				t.Fatalf("interrupted rebuild allowed a wallet read: %v", err)
			}
			cancel()
			<-done
		})
		// Inspect the private files after the writer has closed them. No
		// stage may infer progress just from a phase label.
		s, root := r.openPlan(t)
		func() {
			defer func() { planOK(t, errors.Join(s.CloseRecovery(), root.Close())) }()
			candidate, _, err := root.PlanGeneration(previous.Candidate, false)
			planOK(t, err)
			defer func() { planOK(t, candidate.Close()) }()
			b, err := candidate.BTCIndexed()
			planOK(t, err)
			e, err := candidate.ETHIndexed()
			planOK(t, err)
			if b.Height != stage.progress || e != previous.Ethereum.Target ||
				b.Height == height && b != previous.Bitcoin.Target || s.Waiting().Head != before.Head {
				t.Fatalf("unexpected disk positions at %s: BTC=%v ETH=%v", stage.phase, b, e)
			}
		}()
	}
	r.start(t)
	end, err := r.native.live.InspectRecovery()
	planOK(t, err)
	if end.Active <= previous.Candidate || end.Phase != state.PlanServing ||
		end.LastBTC != previous.Bitcoin.Target || end.LastETH != previous.Ethereum.Target {
		t.Fatal("reopened a partial generation instead of replaying the authenticated branch")
	}
	t.Log("follower restarted before preflight, after raw collection, during ledger replay and before the switch; only the complete pair was released")
}

func (r *planChainRun) stoppedPlan(t *testing.T, btc, eth int64) state.PlanRecovery {
	t.Helper()
	before := r.checkHalt(t, btc, eth)
	if before.Active == 0 {
		t.Fatal("prior shallow replacement did not select an isolated generation")
	}
	return before
}

func (r *planChainRun) checkHalt(t *testing.T, btc, eth int64) state.PlanRecovery {
	t.Helper()
	before, err := r.native.live.InspectRecovery()
	planOK(t, err)
	if !before.Manual || before.Phase != state.PlanStopped || before.Reason == "" ||
		!before.Bitcoin.Fork && btc > 0 || !before.Ethereum.Fork && eth > 0 ||
		before.Bitcoin.Indexed.Height-before.Bitcoin.Ancestor.Height != btc ||
		before.Ethereum.Indexed.Height-before.Ethereum.Ancestor.Height != eth ||
		before.Bitcoin.Depth != 6 || before.Ethereum.Depth != 128 ||
		before.Native != r.native.tip() {
		t.Fatalf("unexpected durable recovery record: %+v", before)
	}
	reason := r.native.live.Waiting().Reason
	if reason != before.Reason {
		t.Fatalf("reported stop reason %q differs from journal %q", reason, before.Reason)
	}
	r.offlinePlan(t, func(s *indexer.PlanAccounts) {
		after, err := s.InspectRecovery()
		planOK(t, err)
		status := s.Waiting()
		if before != after || status.Ready || status.Fees != nil || status.Head != before.LastBTC || status.Reason != reason {
			t.Fatalf("reopen changed stopped branch: %+v", after)
		}
		if _, err := s.Read(t.Context()); !errors.Is(err, state.ErrNotReady) {
			t.Fatalf("reopened public ledger while stopped: %v", err)
		}
		if _, err := s.CurrentNative(); !errors.Is(err, chainview.ErrNotReady) {
			t.Fatalf("reopened native block production while stopped: %v", err)
		}
	})
	return before
}

func reviewPlan(t *testing.T, s *indexer.PlanAccounts, active uint64) state.PlanRecovery {
	t.Helper()
	review, err := s.ReviewRecovery(t.Context())
	planOK(t, err)
	if review.Phase != state.PlanChecking || !review.Manual || review.Active != active || review.Candidate <= active {
		t.Fatalf("review moved the active branch: %+v", review)
	}
	if _, err := s.Read(t.Context()); !errors.Is(err, state.ErrNotReady) {
		t.Fatalf("serving an unconfirmed branch: %v", err)
	}
	return review
}

func (r *planChainRun) confirmPlan(t *testing.T, halt state.PlanRecovery) {
	t.Helper()
	var release state.PlanRecovery
	r.offlinePlan(t, func(s *indexer.PlanAccounts) {
		review := reviewPlan(t, s, halt.Active)
		stale := review
		stale.Revision--
		if err := s.ConfirmRecovery(t.Context(), stale); !errors.Is(err, state.ErrViewChanged) {
			t.Fatalf("accepted a different review version: %v", err)
		}
		planOK(t, s.ConfirmRecovery(t.Context(), review))
		var err error
		release, err = s.InspectRecovery()
		planOK(t, err)
		if release.Phase != state.PlanServing || release.Manual || release.Active != review.Candidate ||
			release.LastBTC != review.Bitcoin.Target || release.LastETH != review.Ethereum.Target || release.Candidate != 0 {
			t.Fatal("confirmation did not select the checked pair")
		}
	})
	r.start(t)
	now, err := r.native.live.InspectRecovery()
	planOK(t, err)
	if now != release {
		t.Fatal("reopening a confirmed branch changed the selection")
	}
}

// Detach the temporary sender's ETH funding and action together. The
// replacement has the same height but cannot include an unfunded sender.
func TestAccountPlanETHFork(t *testing.T) {
	ctx := t.Context()
	r := planChainGas(t, nil)
	peer := r.peer(t)
	g := r.g
	host, err := xap.NewHostWallet(r.f.root, 1)
	planOK(t, err)
	from, err := host.EthereumAddress()
	planOK(t, err)
	if strings.EqualFold(from, g.payer.Hex()) {
		t.Fatal("ETH sender must be independent of the funded parent")
	}
	var dev []string
	regtestRPC(t, g.url, "eth_accounts", []any{}, false, &dev)
	if len(dev) == 0 {
		t.Fatal("missing Geth faucet")
	}
	fund := func(want uint64) {
		t.Helper()
		var id string
		regtestRPC(t, g.url, "eth_sendTransaction", []any{map[string]string{
			"from": dev[0], "to": from, "value": "0xde0b6b3a7640000", "gas": "0x5208"}}, false, &id)
		if h := g.receipt(t, id); h != want {
			t.Fatalf("funding at %d, want %d", h, want)
		}
	}
	ex := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	op := accounteth.Instruction{Operation: envelope.Transfer, GasFee: acctGas(15),
		Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: acctGas(1), Precision: acctGasPrec}}}
	data, err := accounteth.Encode(ex, op, acctMaxData)
	planOK(t, err)
	// Leave one self-transfer on the common prefix. The old cursor must
	// become stale even though its last transaction is still canonical.
	self, err := r.f.host.SignEthereumIntent(ctx, types.NewTx(&types.DynamicFeeTx{
		ChainID: g.network.ChainID, To: &g.payer, Value: new(big.Int), Data: data,
		Gas: 120000, GasTipCap: big.NewInt(1000000000), GasFeeCap: big.NewInt(5000000000),
	}), big.NewInt(600000000000000))
	planOK(t, err)
	start := liveReady(t, r.f, r.c)
	query := indexapi.HostQuery{Instance: start.Instance, Chain: accounteth.Chain, Genesis: g.network.Genesis}
	var lost *indexapi.BroadcastResponse
	submits := 0
	client, err := xap.NewIndexClient(r.endpoint, start.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/xap/broadcast" {
			return http.DefaultTransport.RoundTrip(req)
		}
		submits++
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil || lost == nil {
			return resp, err
		}
		// Only the return trip is interrupted. Record the actual response
		// from the loopback Indexer independently of the wallet.
		defer resp.Body.Close()
		if err := json.NewDecoder(resp.Body).Decode(lost); err != nil {
			return nil, err
		}
		return nil, io.ErrUnexpectedEOF
	}))
	planOK(t, err)
	wrong := g.network
	wrong.Genesis = start.Genesis
	if _, err := client.BroadcastETHAccount(ctx, wrong, self); !errors.Is(err, indexapi.ErrInstance) || submits != 0 {
		t.Fatalf("wrong network reached ETH relay: %v attempts=%d", err, submits)
	}
	sent, err := client.BroadcastETHAccount(ctx, g.network, self)
	planOK(t, err)
	if sent.Validate(query) != nil || sent.Result != "submitted" || "0x"+sent.HostTxID != self.HostTxID() || submits != 1 ||
		g.receipt(t, self.HostTxID()) != 2 {
		t.Fatal("ETH common prefix submission or inclusion changed")
	}
	selfID := strings.TrimPrefix(self.HostTxID(), "0x")
	fund(3)
	liveReady(t, r.f, r.c)
	sender := common.HexToAddress(from)
	quote, err := r.c.ETHAccountFees(ctx, op, sender, g.payer)
	planOK(t, err)
	if quote.From != sender.Hex() || quote.To != g.payer.Hex() || quote.Nonce != "0" ||
		quote.BalanceWei != "1000000000000000000" || quote.Genesis != g.network.Genesis || quote.Ethereum.Height != 3 {
		t.Fatalf("wrong ETH account or host cost snapshot: %+v", quote)
	}
	gas, err := indexapi.DecimalUint(quote.EstimatedGas)
	planOK(t, err)
	raw, err := host.SignEthereumIntent(ctx, types.NewTx(&types.DynamicFeeTx{
		ChainID: g.network.ChainID, To: &g.payer, Value: new(big.Int), Data: data,
		Gas: gas, GasTipCap: big.NewInt(1000000000), GasFeeCap: big.NewInt(5000000000),
	}), big.NewInt(600000000000000))
	planOK(t, err)
	id := strings.TrimPrefix(raw.HostTxID(), "0x")
	unseen, err := r.c.ETHTransaction(ctx, raw.HostTxID())
	planOK(t, err)
	if unseen.Host.State != "unknown" || unseen.Host.Block != nil || unseen.Event != nil {
		t.Fatal("signed but unsubmitted ETH intent was treated as an observed transaction")
	}
	q := indexapi.FeeRangeRequest{Chain: ex.Chain, From: 2, To: 4}
	observers := []*planChainRun{r, peer}
	views := make([]indexapi.View, len(observers))
	cursors := make([]*indexapi.ETHCursor, len(observers))
	statements := make([]*xap.ETHTCursor, len(observers))
	stale := func(c *xap.IndexClient, prev *xap.ETHTCursor) {
		t.Helper()
		got, err := c.ETHTHistory(ctx, g.payer, "gas", prev, 1)
		if !errors.Is(err, indexapi.ErrChanged) || !reflect.DeepEqual(got, xap.ETHTPage{}) {
			t.Fatalf("detached ETH statement continuation returned data: %v", err)
		}
	}
	check := func(want uint64) {
		t.Helper()
		for i, p := range observers {
			liveReady(t, p.f, p.c)
			ev, err := p.c.ETHEvent(ctx, id)
			planOK(t, err)
			if ev.Height != want || ev.Invalid != "" || ev.Result.FeeFailure != "insufficient spendable T GAS" || ev.Result.Fee.Sign() != 0 {
				t.Fatalf("ETH inclusion at %d: %+v", want, ev)
			}
			status, err := p.c.ETHTransaction(ctx, raw.HostTxID())
			planOK(t, err)
			if status.Host.State != "mined" || status.Host.Block.Height != want || status.Host.Block.Hash != ev.BlockHash ||
				!bytes.Equal(status.Host.Original, raw.Bytes()) || !reflect.DeepEqual(status.Event, &ev) ||
				ev.TxID != id || ev.GasUsed != gas || ev.Operation != envelope.Transfer || ev.Reverted ||
				ev.From != strings.ToLower(sender.Hex()[2:]) || ev.To != strings.ToLower(g.payer.Hex()[2:]) {
				t.Fatalf("ETH host and XAP status disagree at %d", want)
			}
			first, err := p.c.ETHHistory(ctx, g.payer, nil, 1)
			planOK(t, err)
			if first.Heads != status.Heads || len(first.Events) != 1 || first.Events[0].TxID != selfID ||
				first.Events[0].From != first.Events[0].To || first.Events[0].Height != 2 || first.Next == nil {
				t.Fatal("missing ETH self-transfer or continuation")
			}
			if _, err := p.c.ETHHistory(ctx, sender, first.Next, 1); !errors.Is(err, indexapi.ErrRequest) {
				t.Fatalf("ETH continuation reused for another address: %v", err)
			}
			last, err := p.c.ETHHistory(ctx, g.payer, first.Next, 1)
			planOK(t, err)
			outgoing, err := p.c.ETHHistory(ctx, sender, nil, 2)
			planOK(t, err)
			if last.Heads != first.Heads || outgoing.Heads != first.Heads || last.Next != nil || outgoing.Next != nil ||
				!reflect.DeepEqual(last.Events, []indexapi.ETHEvent{ev}) || !reflect.DeepEqual(outgoing.Events, last.Events) {
				t.Fatal("ETH sender and recipient did not recover identical events")
			}
			cursors[i] = first.Next
			startPage, err := p.c.ETHTHistory(ctx, g.payer, "gas", nil, 1)
			planOK(t, err)
			if startPage.Heads != first.Heads || startPage.Next == nil || startPage.Balance != nil || len(startPage.Rows) != 1 ||
				startPage.Rows[0].TxID != selfID || startPage.Rows[0].Requested.Cmp(acctGas(1)) != 0 {
				t.Fatal("partial ETH statement duplicated the self-payment or published a balance")
			}
			statements[i] = startPage.Next
			for _, other := range []struct {
				who    [20]byte
				ticker string
			}{{sender, "gas"}, {g.payer, "other"}} {
				if _, err := p.c.ETHTHistory(ctx, other.who, other.ticker, startPage.Next, 1); !errors.Is(err, indexapi.ErrRequest) {
					t.Fatalf("ETH statement continuation reused across accounts or assets: %v", err)
				}
			}
			startPage.Rows[0].Requested.SetInt64(0)
			startPage.Rows[0].Fee.SetInt64(1)
			in, err := p.c.ETHTHistory(ctx, g.payer, "gas", startPage.Next, 1)
			planOK(t, err)
			out, err := p.c.ETHTHistory(ctx, sender, "gas", nil, 1)
			planOK(t, err)
			if in.Heads != status.Heads || in.DeployID != r.id || in.Balance == nil || in.Balance.Spendable.Sign() != 0 ||
				in.Balance.Immature.Sign() != 0 || len(in.Rows) != 1 || in.Next != nil || !reflect.DeepEqual(in, out) {
				t.Fatal("unfunded ETH transfer changed balances or differed between the two statements")
			}
			row := in.Rows[0]
			if row.Accepted || row.TxID != id || row.From != ev.From || row.To != ev.To || row.Block.Height != want ||
				row.Block.Hash != ev.BlockHash || row.Requested.Cmp(acctGas(1)) != 0 || row.Precision != acctGasPrec ||
				row.FeeFailure != "insufficient spendable T GAS" || row.Sent.Sign() != 0 || row.Received.Sign() != 0 ||
				row.Fee.Sign() != 0 || row.GasFee.Cmp(acctGas(15)) != 0 || row.Minimum.Cmp(acctGas(15)) != 0 {
				t.Fatal("ETH account statement lost a signed amount or reported a nonexistent payment")
			}
			v := checkFeeRange(t, p.c, indexapi.FeeRangeRequest{Chain: ex.Chain, From: 2, To: want}, 0, 0)
			if want == 4 {
				views[i] = v
			}
		}
	}
	var actual indexapi.BroadcastResponse
	lost = &actual
	unknown, err := client.BroadcastETHAccount(ctx, g.network, raw)
	lost = nil
	if !errors.Is(err, xap.ErrBroadcastUnknown) || unknown.Result != "unknown" || unknown.HostTxID != id ||
		actual.Validate(query) != nil || actual.Result != "submitted" || actual.HostTxID != id || submits != 2 {
		t.Fatalf("lost ETH reply: SDK=%s node=%s submits=%d err=%v", unknown.Result, actual.Result, submits, err)
	}
	if g.receipt(t, raw.HostTxID()) != 4 {
		t.Fatal("unexpected initial ETH inclusion")
	}
	liveReady(t, r.f, client)
	found, err := client.ETHTransaction(ctx, unknown.HostTxID)
	planOK(t, err)
	if submits != 2 || found.Host.State != "mined" || !bytes.Equal(found.Host.Original, raw.Bytes()) ||
		found.Event == nil || found.Event.Height != 4 || found.Event.Result.Accepted() {
		t.Fatal("lost receipt was resubmitted or treated as XAP acceptance")
	}
	t.Log("recovered lost ETH reply by local txid, one submission for each original, no automatic retry")
	check(4)
	var receipt struct{ GasUsed hexutil.Uint64 }
	regtestRPC(t, g.url, "eth_getTransactionReceipt", []any{raw.HostTxID()}, false, &receipt)
	if uint64(receipt.GasUsed) != gas {
		t.Fatalf("actual ETH gas %d differs from SDK quote %d", receipt.GasUsed, gas)
	}
	used, err := r.c.ETHAccountFees(ctx, op, sender, g.payer)
	planOK(t, err)
	if used.Nonce != "1" || used.Ethereum.Height != 4 || used.BalanceWei == quote.BalanceWei {
		t.Fatal("host nonce and native ETH balance did not reflect inclusion")
	}
	t.Logf("ETH distinct from/to quote matched Geth gasUsed=%d and pending nonce", gas)
	var reply any
	regtestRPC(t, g.url, "debug_setHead", []any{"0x2"}, false, &reply)
	for _, p := range observers {
		s, err := p.c.AccountStatus(ctx)
		planOK(t, err)
		if s.Ready || s.Reason != "indexing_or_reorganizing" || s.Fees != nil {
			t.Fatalf("shorter prefix treated as authoritative: %+v", s)
		}
		if _, err := p.c.ETHHistory(ctx, g.payer, nil, 2); !errors.Is(err, indexapi.ErrNotReady) {
			t.Fatalf("ETH history remained available on an incomplete branch: %v", err)
		}
		if _, err := p.native.ready(); !errors.Is(err, chainview.ErrNotReady) {
			t.Fatalf("native candidate remained usable during ETH rollback: %v", err)
		}
	}
	r.ethSelfThrough(t, 4)
	for i, p := range observers {
		liveReady(t, p.f, p.c)
		if _, err := p.c.ETHEvent(ctx, id); !errors.Is(err, indexapi.ErrNotFound) {
			t.Fatalf("detached ETH action survived: %v", err)
		}
		if _, err := p.c.ETHHistory(ctx, g.payer, cursors[i], 1); !errors.Is(err, indexapi.ErrChanged) {
			t.Fatalf("ETH continuation survived same-height replacement: %v", err)
		}
		stale(p.c, statements[i])
		kept, err := p.c.ETHHistory(ctx, g.payer, nil, 2)
		planOK(t, err)
		gone, err := p.c.ETHHistory(ctx, sender, nil, 2)
		planOK(t, err)
		if len(kept.Events) != 1 || kept.Events[0].TxID != selfID || kept.Next != nil || len(gone.Events) != 0 || gone.Next != nil {
			t.Fatal("ETH address replay lost common history or retained a detached transaction")
		}
		detached, err := p.c.ETHTransaction(ctx, id)
		planOK(t, err)
		if detached.Event != nil || detached.Host.Block != nil || detached.Host.State != "unknown" && detached.Host.State != "pending" {
			t.Fatal("detached ETH action retained its inclusion")
		}
		pin := q
		pin.ExpectedView = &views[i]
		if _, err := p.c.FeeRange(ctx, pin); !errors.Is(err, indexapi.ErrChanged) {
			t.Fatalf("old ETH hash accepted: %v", err)
		}
		v := checkFeeRange(t, p.c, q, 0, 0)
		if v.Chains[1].Live.Height != 4 || views[i].Chains[1].Live.Hash == v.Chains[1].Live.Hash {
			t.Fatal("missing same-height Geth replacement")
		}
	}
	fund(5)
	liveReady(t, r.f, client)
	// The original was detached and the new branch funded its host
	// sender again. Only this explicit call requests another submission.
	resent, err := client.BroadcastETHAccount(ctx, g.network, raw)
	planOK(t, err)
	if submits != 3 || resent.Validate(query) != nil || resent.Result != "submitted" ||
		resent.HostTxID != id || g.receipt(t, raw.HostTxID()) != 6 {
		t.Fatal("explicit ETH submission changed the original or inclusion")
	}
	check(6)
	before := cursors[0]
	r.dir = t.TempDir()
	r.start(t)
	stale(r.c, statements[0])
	if _, err := r.c.ETHHistory(ctx, g.payer, before, 1); !errors.Is(err, indexapi.ErrChanged) {
		t.Fatalf("ETH history continuation survived a cold replay: %v", err)
	}
	check(6)
	t.Log("both address histories and original matched after replacing ETH 3-4, re-inclusion at 6 and cold replay")

	// Keep Geth and BTC unchanged. Advance SatoshiNet between the two
	// original lookups for this real address after the cold replay.
	var tracked []string
	moving, err := xap.NewIndexClient(r.endpoint, start.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == indexapi.PlanViewPath {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			defer body.Close()
			var q indexapi.PlanViewRequest
			if err := json.NewDecoder(body).Decode(&q); err != nil {
				return nil, err
			}
			if q.Track {
				tracked = append(tracked, q.TxID)
				if len(tracked) == 2 {
					r.native.confirm(t, r.replay(t))
					liveReady(t, r.f, r.c)
				}
			}
		}
		return http.DefaultTransport.RoundTrip(req)
	}))
	planOK(t, err)
	mixed, err := moving.ETHHistory(ctx, g.payer, nil, 2)
	if !errors.Is(err, indexapi.ErrChanged) || !slices.Equal(tracked, []string{selfID, id}) ||
		!reflect.DeepEqual(mixed, xap.ETHHistoryPage{}) {
		t.Fatalf("address history crossed a replay: lookups=%d events=%d err=%v", len(tracked), len(mixed.Events), err)
	}
	fresh, err := r.c.ETHHistory(ctx, g.payer, nil, 2)
	planOK(t, err)
	if fresh.Heads.Native != r.native.tip() || fresh.Heads.Ethereum.Height != 6 || fresh.Next != nil ||
		len(fresh.Events) != 2 || fresh.Events[0].TxID != selfID || fresh.Events[1].TxID != id {
		t.Fatal("restarting the address read lost one of the host originals")
	}
	t.Log("withheld the complete ETH page after a native tip change, then verified both signed originals in the new view")
	stale(r.c, statements[0])
	tracked = nil
	if page, err := moving.ETHTHistory(ctx, g.payer, "gas", nil, 2); !errors.Is(err, indexapi.ErrChanged) ||
		!slices.Equal(tracked, []string{selfID, id}) || !reflect.DeepEqual(page, xap.ETHTPage{}) {
		t.Fatalf("ETH statement crossed a native block: lookups=%d err=%v", len(tracked), err)
	}

	// Exercise the other fee rejection through a real host receipt. The
	// wallet preview and historical replay must agree on the fee floor.
	burn := accounteth.Instruction{Operation: envelope.Burn, Assets: op.Assets,
		GasFee: new(big.Int).Sub(acctGas(10), big.NewInt(1))}
	pre, err := r.c.PreviewETH(ctx, burn, g.payer, g.payer)
	planOK(t, err)
	if pre.Result.FeeFailure != "below minimum fee" || pre.Result.Minimum.Cmp(acctGas(10)) != 0 {
		t.Fatal("burn quoted an incorrect ETH minimum")
	}
	payload, err := accounteth.Encode(ex, burn, acctMaxData)
	planOK(t, err)
	burnQuote, err := r.c.ETHAccountFees(ctx, burn, g.payer, g.payer)
	planOK(t, err)
	if burnQuote.Heads != pre.Heads || burnQuote.Ethereum.Height != 6 {
		t.Fatalf("ETH burn quote must match preview at height 6, quote=%+v preview=%+v", burnQuote.Heads, pre.Heads)
	}
	nonce, err := indexapi.DecimalUint(burnQuote.Nonce)
	planOK(t, err)
	// The common self-transfer and two replacement blocks used nonces 0–2.
	if nonce != 3 {
		t.Fatalf("ETH burn payer nonce %d after fork, want 3", nonce)
	}
	attempt, err := r.f.host.SignEthereumIntent(ctx, types.NewTx(&types.DynamicFeeTx{
		ChainID: g.network.ChainID, Nonce: nonce, To: &g.payer, Value: new(big.Int), Data: payload,
		Gas: 120000, GasTipCap: big.NewInt(1000000000), GasFeeCap: big.NewInt(5000000000),
	}), big.NewInt(600000000000000))
	planOK(t, err)
	ack, err := r.c.BroadcastETHAccount(ctx, g.network, attempt)
	planOK(t, err)
	if ack.Result != "submitted" {
		t.Fatalf("ETH burn submission result %q, want submitted", ack.Result)
	}
	if got := "0x" + ack.HostTxID; got != attempt.HostTxID() {
		t.Fatalf("ETH burn host txid %s, want %s", got, attempt.HostTxID())
	}
	if h := g.receipt(t, attempt.HostTxID()); h != 7 {
		t.Fatalf("ETH burn receipt at height %d, want 7", h)
	}
	for _, p := range observers {
		liveReady(t, p.f, p.c)
		page, err := p.c.ETHTHistory(ctx, g.payer, "gas", nil, indexapi.MaxItems)
		planOK(t, err)
		if page.Next != nil || page.Balance == nil || page.Balance.Spendable.Sign() != 0 ||
			page.Balance.Immature.Sign() != 0 || len(page.Rows) != 3 || page.Rows[0].TxID != selfID || page.Rows[1].TxID != id {
			t.Fatal("ETH statement did not reconcile all three attempts")
		}
		last := page.Rows[2]
		if last.TxID != ack.HostTxID || last.Operation != envelope.Burn || last.Block.Height != 7 || last.Accepted ||
			last.Minimum.Cmp(pre.Result.Minimum) != 0 || last.GasFee.Cmp(burn.GasFee) != 0 || last.FeeFailure != pre.Result.FeeFailure ||
			last.Requested.Cmp(acctGas(1)) != 0 || last.Sent.Sign() != 0 || last.Received.Sign() != 0 || last.Fee.Sign() != 0 {
			t.Fatal("underpriced ETH burn changed the account or its recorded authorization")
		}
	}
	t.Log("ETH statements recovered self-payment, re-included transfer and underpriced burn, authorized 15 + 15 + 9.99 GAS, charged 0")
}
