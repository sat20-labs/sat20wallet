//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xap-indexer/indexer/ethereum/rpcclient"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

var ethRegPriorityCase = flag.Bool("xap.eth-reg-priority", false, "Verify Ethereum registration priority on the live ledgers")

type ethPublicIndex struct {
	endpoint string
	parent   atomic.Pointer[ethParentProbe]
	checked  atomic.Pointer[ethParentProbe]
}

type ethParentProbe struct {
	indexapi.TransactionBlock
	ethHost string
}

type publicParentReply struct {
	http.ResponseWriter
	status int
}

func (r *publicParentReply) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func newETHPublicIndex(public, local *compactLive) *ethPublicIndex {
	gate := &ethPublicIndex{}
	proxy := func(endpoint string) *httputil.ReverseProxy {
		u, err := url.Parse(endpoint)
		compactOK(public.t, err)
		p := httputil.NewSingleHostReverseProxy(u)
		p.Transport = compactFHTTP()
		return p
	}
	behind, ahead := proxy(local.endpoint), proxy(public.endpoint)
	client, err := indexapi.NewClient(public.endpoint, public.instance, compactFHTTP())
	compactOK(public.t, err)
	localStatus, err := local.client.Status(local.ctx)
	compactOK(public.t, err)
	localEpoch := localStatus.LiveView.ReplayEpoch
	node, err := rpcclient.New(public.sn)
	compactOK(public.t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parent := gate.parent.Load()
		if parent == nil {
			behind.ServeHTTP(w, r)
			return
		}
		var tipHeight uint64
		if err := node.Call(r.Context(), "getblockcount", []any{}, &tipHeight); err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/v1/xap/status" {
			tick := time.NewTicker(75 * time.Millisecond)
			defer tick.Stop()
			for {
				status, err := client.Status(r.Context())
				tip, ok := status.LiveView.Tip(public.chain(1))
				if err == nil && status.Ready && ok && tip.Height >= int64(parent.Height) &&
					(tipHeight <= parent.Height || tip.Height > int64(parent.Height)) {
					if parent.ethHost != "" {
						// Pin a snapshot with the actual source and target evidence.
						_, err = client.NativeParent(r.Context(), indexapi.NativeParentRequest{
							Expected: status.LiveView, Chain: public.chain(1),
							Parent: parent.TransactionBlock, ETHHosts: []string{parent.ethHost},
						})
					}
					if err == nil {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(status)
						return
					}
				}
				select {
				case <-r.Context().Done():
					return
				case <-tick.C:
				}
			}
		}
		if r.URL.Path == indexapi.NativeParentPath {
			raw, err := io.ReadAll(io.LimitReader(r.Body, indexapi.MaxRequestBytes+1))
			if err != nil || len(raw) > indexapi.MaxRequestBytes {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var q indexapi.NativeParentRequest
			if json.Unmarshal(raw, &q) != nil || q.Parent != parent.TransactionBlock {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			tip, ok := q.Expected.Tip(q.Chain)
			if !ok || tip.Height < int64(parent.Height) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			if q.Expected.ReplayEpoch == localEpoch {
				behind.ServeHTTP(w, r)
				return
			}
			reply := &publicParentReply{ResponseWriter: w}
			ahead.ServeHTTP(reply, r)
			if reply.status == http.StatusOK && tip.Height > int64(parent.Height) &&
				(parent.ethHost == "" || slices.Equal(q.ETHHosts, []string{parent.ethHost})) {
				gate.checked.Store(parent)
			}
			return
		}
		ahead.ServeHTTP(w, r)
	}))
	public.t.Cleanup(server.Close)
	gate.endpoint = server.URL
	return gate
}

func (g *ethPublicIndex) arm(parent ethSNBlock, ethHost string) {
	g.checked.Store(nil)
	g.parent.Store(&ethParentProbe{TransactionBlock: indexapi.TransactionBlock{Height: parent.height, Hash: parent.hash.String()}, ethHost: ethHost})
}

func (g *ethPublicIndex) require(t *testing.T, child ethSNBlock) {
	t.Helper()
	parent := g.parent.Swap(nil)
	if parent == nil || parent.Height+1 != child.height || parent.Hash != child.parent.String() || g.checked.Load() != parent {
		t.Fatalf("the core did not validate real block %d from the public Indexer at its exact prior parent", child.height)
	}
	t.Logf("ETH_PUBLIC_PARENT_ACCEPTED child=%d parent=%s", child.height, child.parent)
}

func TestCompactETHRegPriorityRegtest(t *testing.T) {
	if !*ethRegPriorityCase || checkETSemiSelection(t) || checkETFullMode(t) {
		t.Skip("requires the owned Ethereum registration priority runner")
	}
	runETHSNFixture(t, "compact-eth-reg-priority-report.json",
		func(x *ethSNStock, parent ethSNBlock, seed ethSNSeed, _ etSemiProofs, _ *txcore.SemiVerifier) map[string]any {
			return x.runETHRegPriority(seed, parent)
		})
}

func (x *ethSNStock) runETHRegPriority(seed ethSNSeed, parent ethSNBlock) map[string]any {
	c := x.owner
	ethSNFund(c)
	funds, gas := c.fundETGas(1, false)
	seed.gas = gas
	issued, child, received := x.receiveTickerT(seed, parent, funds[0], "regpriority")
	var ignored any
	regtestRPC(c.t, x.core.endpoint, "setgenerate", []any{false, 0}, false, &ignored)
	x.publicIndex.arm(child, "")
	local := x.spendRouteT(seed, issued.deploy, child, snwire.OutPoint{Hash: issued.reg.txid}, received, routeTReceiver, []uint32{routeTReceiver})
	x.publicIndex.require(c.t, local)
	regtestRPC(c.t, x.core.endpoint, "setgenerate", []any{true, 1}, false, &ignored)
	_, localBlock, _ := nativeMSNBlock(c.t, x.boot, int(local.height), local.hash.String())
	child = x.plain(int(local.height)+1, local.hash)
	_, _, incoming := x.sendRouteETH(seed, issued.deploy, child, snwire.OutPoint{Hash: local.txid},
		localBlock.Transactions[local.index].TxOut[0], routeTReceiver)
	coin := c.fundETHBTCTarget(seed.btc.Genesis, nativeTD3Sub)
	c.etBTCDepth()
	c.waitHeads()
	c.requireStable(c.chain(0), uint64(coin.birth.Height))
	const account = 17
	payer := etD3Actor(c, account)
	handoff := c.postETLocalT("eth_reg_priority_input", etD3Actor(c, 4), payer.addr,
		[]etLocalTNote{incoming.out}, gas, 15)
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.readETLocalT(handoff, gas)
	}
	prev := handoff.out
	fork := c.fundMixedETHPayer(payer.addr)
	// Make the original branch's ordinary nonce transactions unaffordable
	// after the fork. Their reinsertion must not close the replacement gap.
	baseFunds := c.regPriorityTopUp(payer)
	// On the replacement branch the competing transfer can confirm at nonce 0
	// while the original at nonce 2 is still executable on that history.
	const nonce = 2
	oldCap := int64(baseFunds/21000) + 1
	for n := uint64(0); n < nonce; n++ {
		c.regPriorityTick(payer, n, oldCap)
	}
	c.waitHeads()
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	var unspent any
	regtestRPC(c.t, c.btc, "gettxout", []any{coin.id.Hash.String(), coin.id.Index, false}, false, &unspent)
	if unspent == nil {
		c.t.Fatal("the new BTC target must still be unspent on Bitcoin")
	}
	target := []string{coin.id.String()}
	query := c.etQuery()
	holdings, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{Query: query, IDs: target})
	compactOK(c.t, err)
	if len(holdings.Items) != 1 || holdings.Items[0].Error == nil || holdings.Items[0].Error.Code != indexapi.ErrNotFound.Code {
		c.t.Fatal("the new BTC target must hold no local XAP assets before signing")
	}
	claims, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: query, Chain: btc, IDs: target, ResolveBTCD3: true})
	compactOK(c.t, err)
	if len(claims.Items) != 1 || claims.Items[0].Spent || claims.Items[0].RegistrationPending || len(claims.Items[0].BTCD3) != 0 {
		c.t.Fatal("the new BTC target must have no accepted or pending XAP binding before signing")
	}
	c.t.Logf("ETH_BTC_BLANK_TARGET outpoint=%s", coin.id)
	view := etD3GasView(c, query, eth, gas, c.network.Policy.Precision())
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(8))
	compactOK(c.t, err)
	const secondAccount = 22
	secondPayer := etD3Actor(c, secondAccount)
	change, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(secondPayer.addr))
	compactOK(c.t, err)
	body := c.regPriorityBody(view, prev, []txcore.TieredTransferOutput{
		{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: xwire.AppendOutPoint(nil, coin.id)},
		{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: lock},
		{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: change},
	})
	signed := c.signRegPriority(body, payer, account, nonce)
	host := strings.TrimPrefix(signed.HostTxID(), "0x")
	c.etBroadcast(eth, signed.Bytes(), signed.HostTxID())
	block, _, _, _ := c.etLocalTNative(signed.HostTxID(), signed.Bytes())
	c.waitHeads()
	reg, err := signed.BitcoinRegistration(view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, reg.Serialize(&raw))
	height, tip := x.tip()
	regtestRPC(c.t, x.core.endpoint, "setgenerate", []any{false, 0}, false, &ignored)
	x.publicIndex.arm(ethSNBlock{height: uint64(height), hash: tip}, host)
	r := x.member(height+1, tip, reg.TxHash(), raw.Bytes())
	x.publicIndex.require(c.t, r)
	regtestRPC(c.t, x.core.endpoint, "setgenerate", []any{true, 1}, false, &ignored)
	x.plain(int(r.height)+1, r.hash)
	regID := snwire.OutPoint{Hash: r.txid}
	depth, err := asset.MintDepth(eth)
	compactOK(c.t, err)
	mature := c.advanceWithdrawETH(etD3Actor(c, 7).addr, block.Height+depth)
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		q := side.etQuery()
		side.etLocalTSpent(q, []envelope.OutPoint{prev.id}, []bool{true})
		_, err := side.client.AnchorOutput(side.ctx, q, eth, host, regID)
		compactOK(side.t, err)
		bindings, err := side.client.Spent(side.ctx, indexapi.SpentRequest{Query: q, Chain: btc,
			IDs: []string{coin.id.String()}, ResolveBTCD3: true})
		compactOK(side.t, err)
		if len(bindings.Items) != 1 || bindings.Items[0].Spent || bindings.Items[0].RegistrationPending || len(bindings.Items[0].BTCD3) != 1 {
			side.t.Fatal("the BTC target must initially contain the mature registered credit")
		}
	}
	c.t.Logf("ETH_REG_PRIORITY_REGISTERED original=%s eth_height=%d registration=%s sn_height=%d", host, block.Height, r.txid, r.height)
	first := c.etAccepted(eth, host)
	firstIDs := first.Actions[0].SUTXOIDs
	if len(firstIDs) != 3 {
		c.t.Fatal("the first ETH transfer must have two cross-chain outputs and local change")
	}
	changeID, err := indexapi.ParseOutPoint(firstIDs[2])
	compactOK(c.t, err)
	x.checkOccupiedETHBTC(gas, coin.id, lock, firstIDs[0], etLocalTNote{
		id: changeID, owner: secondPayer.addr, basket: body.Outputs[2].PublicAssets,
	}, secondAccount)

	regtestRPC(c.t, c.eth, "debug_setHead", []any{fmt.Sprintf("0x%x", fork.Height)}, false, &ignored)
	if etD3Head(c, 2) != fork || c.mixedETHBalance(payer.addr, "latest") != 0 {
		c.t.Fatal("Ethereum must detach the original and its native funding")
	}
	other := etD3Actor(c, 7).addr
	// Restore enough of the replacement branch for the real Geth finalized
	// prefix to cover the fork before either Indexer is asked to catch up.
	c.advanceWithdrawETH(other, uint64(mature.Height))
	var original *struct{ Hash string }
	regtestRPC(c.t, c.eth, "eth_getTransactionByHash", []any{signed.HostTxID()}, false, &original)
	if original != nil {
		c.t.Fatal("the original must initially be absent from the replacement history and pool")
	}
	c.fundMixedETHPayer(payer.addr)
	c.waitHeads()
	competitor := c.postETLocalT("eth_reg_priority_competitor", payer, other, []etLocalTNote{prev}, gas, 15)
	var competingTx ethtypes.Transaction
	compactOK(c.t, competingTx.UnmarshalBinary(competitor.raw))
	if competingTx.Nonce() != 0 || competingTx.Nonce() >= nonce {
		c.t.Fatal("competing transaction must confirm at the lower nonce")
	}
	assertHeld := func(side *compactLive) {
		side.waitHeads()
		q := side.etQuery()
		state, err := side.client.TransactionStatus(side.ctx, eth, strings.TrimPrefix(competitor.host, "0x"))
		compactOK(side.t, err)
		if state.Block == nil || *state.Block != competitor.block || state.XAPState != "pending" ||
			len(state.Actions) != 1 || state.Actions[0].Reason != "awaiting_source" {
			side.t.Fatalf("canonical ETH competitor must wait at its original slot while registered H can execute: %+v", state)
		}
		spent, err := side.client.Spent(side.ctx, indexapi.SpentRequest{Query: q, Chain: eth, IDs: []string{prev.id.String()}})
		compactOK(side.t, err)
		if len(spent.Items) != 1 || spent.Items[0].Spent || !spent.Items[0].RegistrationPending {
			side.t.Fatalf("the canonical registration must still protect its input: %+v", spent.Items)
		}
		if _, err := side.client.AnchorOutput(side.ctx, q, eth, host, regID); !errors.Is(err, indexapi.ErrNotFound) && !errors.Is(err, indexapi.ErrNotReady) {
			side.t.Fatalf("the original SatoshiNet receipt is not frozen: %v", err)
		}
		bindings, err := side.client.Spent(side.ctx, indexapi.SpentRequest{Query: q, Chain: btc,
			IDs: []string{coin.id.String()}, ResolveBTCD3: true})
		compactOK(side.t, err)
		if len(bindings.Items) != 1 || bindings.Items[0].Spent || len(bindings.Items[0].BTCD3) != 0 {
			side.t.Fatal("the BTC target must stop offering the orphaned source credit")
		}
		for _, height := range []uint64{block.Height, competitor.block.Height} {
			blockFee, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: eth, From: height, To: height})
			compactOK(side.t, err)
			if blockFee.Total != "0" {
				side.t.Fatalf("ETH block %d must have zero settled fee while the original is absent and the competitor waits: %+v", height, blockFee)
			}
		}
	}
	for _, side := range []*compactLive{c, x.coreIndex} {
		assertHeld(side)
	}

	// Nonce 1 is missing. The archived H can enter the actual Geth pool,
	// but neither its dependent outputs nor the earlier competitor may settle.
	readArchive := func(side *compactLive) []byte {
		client, err := indexapi.NewClient(side.endpoint, side.instance, compactFHTTP())
		compactOK(side.t, err)
		q := indexapi.TransactionRequest{
			HostQuery: indexapi.HostQuery{Instance: side.instance, Chain: eth, Genesis: strings.TrimPrefix(side.ethID.Genesis, "0x")},
			HostTxID:  host,
		}
		raw, err := client.RegistrationOriginal(side.ctx, q)
		compactOK(side.t, err)
		if !bytes.Equal(raw, signed.Bytes()) {
			side.t.Fatal("the public archive did not return the original signed transaction")
		}
		return raw
	}
	c.etBroadcast(eth, readArchive(x.coreIndex), signed.HostTxID())
	c.regPriorityInPool(signed.HostTxID())
	for _, side := range []*compactLive{c, x.coreIndex} {
		assertHeld(side)
	}
	// Replace H in the pool with a plain native transaction of the same nonce.
	// Until it confirms, even replacement is not evidence of impossibility.
	conflictRaw, conflictID := c.regPriorityNonceTx(payer, nonce, 30e9, 2e9)
	c.etBroadcast(eth, conflictRaw, conflictID)
	c.regPriorityInPool(conflictID)
	assertHeld(c)
	// Fund the gap filler after the competing transaction. Rewinding to the
	// competitor removes this funding, so reinsertion cannot confirm nonce 2.
	competitorFunds := c.regPriorityTopUp(payer)
	c.regPriorityTick(payer, nonce-1, int64(competitorFunds/21000)+1)
	conflict, _, _, _ := c.etLocalTNative(conflictID, conflictRaw)
	if conflict.Height <= competitor.block.Height {
		c.t.Fatal("the proven nonce conflict must be after the held transfer")
	}
	assertReleased := func(side *compactLive) {
		q := side.readETLocalT(competitor, gas)
		for _, height := range []uint64{block.Height, conflict.Height} {
			fee, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: eth, From: height, To: height})
			compactOK(side.t, err)
			if fee.Total != "0" {
				side.t.Fatalf("ETH height %d has an unexpected protocol fee %s after release", height, fee.Total)
			}
		}
		if _, err := side.client.AnchorOutput(side.ctx, q, eth, host, regID); !errors.Is(err, indexapi.ErrNotFound) && !errors.Is(err, indexapi.ErrNotReady) {
			side.t.Fatalf("the superseded original still exposes a SatoshiNet receipt: %v", err)
		}
		binding, err := side.client.Spent(side.ctx, indexapi.SpentRequest{Query: q, Chain: btc,
			IDs: []string{coin.id.String()}, ResolveBTCD3: true})
		compactOK(side.t, err)
		if len(binding.Items) != 1 || binding.Items[0].Spent || len(binding.Items[0].BTCD3) != 0 {
			side.t.Fatal("the superseded original still exposes a Bitcoin credit")
		}
	}
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		assertReleased(side)
	}

	stable := c.advanceWithdrawETH(other, conflict.Height+depth)
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		side.requireStable(eth, conflict.Height)
	}
	previous, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	reopened := x.reopenLive()
	etD3SameIssuer(c, reopened, previous.Identity)
	if reopened.LiveView.ReplayEpoch == previous.LiveView.ReplayEpoch {
		c.t.Fatal("same-database reopen must issue a new view epoch")
	}
	c.waitHeads()
	assertReleased(c)
	readArchive(c)

	// Keep the actual competing transaction, remove the future nonce proof,
	// then grow the new branch far enough for the ordinary host scan to recover.
	regtestRPC(c.t, c.eth, "debug_setHead", []any{fmt.Sprintf("0x%x", competitor.block.Height)}, false, &ignored)
	if tip := etD3Head(c, 2); uint64(tip.Height) != competitor.block.Height || tip.Hash != competitor.block.Hash {
		c.t.Fatal("the second fork must retain the competitor's original canonical slot")
	}
	if c.mixedETHBalance(payer.addr, "latest") != competitorFunds {
		c.t.Fatal("the second fork must remove the native funding for the nonce gap filler")
	}
	c.advanceWithdrawETH(other, uint64(stable.Height))
	var nextNonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{payer.addr, "latest"}, false, &nextNonce)
	if ethQuantity(c.t, nextNonce) > nonce {
		c.t.Fatal("the original nonce must remain available on the replacement branch")
	}
	for _, side := range []*compactLive{c, x.coreIndex} {
		assertHeld(side)
	}
	c.t.Logf("ETH_REG_PRIORITY_PASS original=%s registration=%s held_competitor=%s nonce_conflict=%s", host, r.txid, competitor.host, conflictID)
	return map[string]any{"original": host, "registration": r.txid.String(), "held_competitor": competitor.host,
		"nonce_conflict": conflictID, "conflict_height": conflict.Height, "competitor_fee": competitor.fee.String()}
}

func (c *compactLive) regPriorityBody(view txcore.View, prev etLocalTNote, outs []txcore.TieredTransferOutput) txcore.TieredTransfer {
	c.t.Helper()
	inputs := []envelope.OutPoint{prev.id}
	records := make([]txcore.TieredFeeRecord, len(outs))
	for i := range outs {
		records[i] = txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: outs[i].SpendChain, Entries: len(prev.basket)}
		outs[i].PublicAssets = slices.Clone(prev.basket)
	}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, view.Context.Chain, view.Height, inputs,
		etLocalTFeeInputs{prev.id: {Tier: txcore.TierTransparent, SpendChain: view.Context.Chain, Entries: len(prev.basket)}},
		records, new(big.Int))
	compactOK(c.t, err)
	for i, asset := range prev.basket {
		left := new(big.Int).Set(asset.Amount)
		if asset.Ticker == "gas" {
			left.Sub(left, fee)
		}
		part := new(big.Int).Quo(left, big.NewInt(int64(len(outs))))
		if part.Sign() <= 0 {
			c.t.Fatal("each recipient must receive a positive amount of every fixture asset")
		}
		for j := 0; j < len(outs)-1; j++ {
			outs[j].PublicAssets[i].Amount = new(big.Int).Set(part)
			left.Sub(left, part)
		}
		outs[len(outs)-1].PublicAssets[i].Amount = left
	}
	return txcore.TieredTransfer{Context: view.Context, Fee: fee, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: prev.id, Sequence: ^uint32(0)}}, Outputs: outs}
}

func (c *compactLive) signRegPriority(body txcore.TieredTransfer, payer etLocalTActor, account uint32, nonce uint64) *xapsdk.SignedEthereumCarrier {
	c.t.Helper()
	intent, err := xapsdk.BuildETHTransparent(body, payer.addr, big.NewInt(1337), xapsdk.EthereumFeeBudget{
		Nonce: nonce, GasLimit: 250000, MaxFeePerGas: big.NewInt(20e9), MaxPriorityFeePerGas: big.NewInt(1e9),
		MaxFeeWei: big.NewInt(etLocalTMaxFee),
	}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, account)
	compactOK(c.t, err)
	signed, err := wallet.SignEthereumIntent(c.ctx, intent, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	return signed
}

func (x *ethSNStock) checkOccupiedETHBTC(gas asset.Ref, target envelope.OutPoint, snLock []byte, first string,
	prev etLocalTNote, account uint32) {
	c := x.owner
	c.t.Helper()
	payer := etD3Actor(c, account)
	if c.regPriorityTopUp(payer) != 0 {
		c.t.Fatal("the conflicting source requires independent native ETH funding on this branch")
	}
	c.waitHeads()
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	view := etD3GasView(c, c.etQuery(), eth, gas, c.network.Policy.Precision())
	lock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(payer.addr))
	compactOK(c.t, err)
	body := c.regPriorityBody(view, prev, []txcore.TieredTransferOutput{
		{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: xwire.AppendOutPoint(nil, target)},
		{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: snLock},
		{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: lock},
	})
	signed := c.signRegPriority(body, payer, account, 0)
	host := strings.TrimPrefix(signed.HostTxID(), "0x")
	c.etBroadcast(eth, signed.Bytes(), signed.HostTxID())
	block, _, _, _ := c.etLocalTNative(signed.HostTxID(), signed.Bytes())
	c.waitHeads()
	accepted := c.etAccepted(eth, host)
	ids := accepted.Actions[0].SUTXOIDs
	if len(ids) != 3 {
		c.t.Fatal("the conflicting transfer must publish all three original output positions")
	}
	reg, err := signed.BitcoinRegistration(view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, reg.Serialize(&raw))
	height, tip := x.tip()
	r := x.member(height+1, tip, reg.TxHash(), raw.Bytes())
	x.plain(int(r.height)+1, r.hash)
	regID := snwire.OutPoint{Hash: r.txid}
	want := indexapi.TransactionBlock{Height: r.height, Hash: r.hash.String()}
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		q := side.etQuery()
		status, err := side.client.Spent(side.ctx, indexapi.SpentRequest{Query: q, Chain: btc,
			IDs: []string{target.String(), ids[0]}, ResolveBTCD3: true})
		compactOK(side.t, err)
		carrier, burned := status.Items[0], status.Items[1]
		if carrier.Spent || carrier.BurnedAt != nil || len(carrier.BTCD3) != 1 || carrier.BTCD3[0].Source != first ||
			burned.Spent || burned.BurnedAt == nil || *burned.BurnedAt != want || len(burned.BTCD3) != 0 {
			side.t.Fatalf("only the new BTC-bound ETH source should burn at its actual registration: %+v", status.Items)
		}
		registered, err := side.client.ActionOrigin(side.ctx, indexapi.ActionOriginRequest{Query: q, TxID: regID.Hash.String()})
		compactOK(side.t, err)
		if registered.Block != want || registered.HostTxID != regID.Hash.String() || registered.Chain != sn || registered.System {
			side.t.Fatalf("the accepted registration must publish its real SatoshiNet receipt: %+v", registered)
		}
		outputs, err := side.client.SUTXOs(side.ctx, indexapi.IDsRequest{Query: q, IDs: []string{regID.String()}})
		compactOK(side.t, err)
		if len(outputs.Items) != 1 || outputs.Items[0].Error == nil || outputs.Items[0].Error.Code != indexapi.ErrUnsupported.Code {
			side.t.Fatal("the native hosted registration output must exist at its actual R:0")
		}
		if _, err := side.client.AnchorOutput(side.ctx, q, eth, host, regID); !errors.Is(err, indexapi.ErrNotReady) {
			side.t.Fatalf("the valid SatoshiNet receipt must still wait for ETH maturity: %v", err)
		}
		change, err := indexapi.ParseOutPoint(ids[2])
		compactOK(side.t, err)
		side.etLocalTSpent(q, []envelope.OutPoint{prev.id, change}, []bool{true, false})
		fee, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: eth, From: block.Height, To: block.Height})
		compactOK(side.t, err)
		if fee.Total != body.Fee.String() {
			side.t.Fatal("burn settlement must leave the single original source fee intact")
		}
	}
	c.t.Logf("ETH_BTC_OCCUPIED_BURN source=%s target=%s registration=%s", ids[0], target, r.txid)
}

func (c *compactLive) regPriorityTopUp(payer etLocalTActor) uint64 {
	c.t.Helper()
	balance := c.mixedETHBalance(payer.addr, "latest")
	w := ethtypes.Withdrawal{Index: uint64(etD3Head(c, 2).Height) + 1, Address: payer.addr, Amount: 100_000_000}
	var ignored any
	regtestRPC(c.t, c.eth, "dev_addWithdrawal", []any{w}, false, &ignored)
	c.boundaryWait(func() bool {
		return c.mixedETHBalance(payer.addr, "latest") == balance+w.Amount*1_000_000_000
	})
	return balance
}

func (c *compactLive) regPriorityTick(payer etLocalTActor, nonce uint64, cap int64) {
	c.t.Helper()
	c.waitHeads()
	raw, host := c.regPriorityNonceTx(payer, nonce, cap, 1e9)
	c.etBroadcast(c.chain(2), raw, host)
	c.etLocalTNative(host, raw)
}

func (c *compactLive) regPriorityNonceTx(payer etLocalTActor, nonce uint64, cap, tip int64) ([]byte, string) {
	c.t.Helper()
	chainID := big.NewInt(1337)
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: chainID, Nonce: nonce, Gas: 21000,
		GasFeeCap: big.NewInt(cap), GasTipCap: big.NewInt(tip), To: &payer.addr, Value: new(big.Int)})
	approved := new(big.Int).Mul(new(big.Int).SetUint64(unsigned.Gas()), unsigned.GasFeeCap())
	raw := c.signETIntent(payer.wallet, payer.addr, unsigned, approved)
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	return raw, signed.Hash().Hex()
}

func (c *compactLive) regPriorityInPool(host string) {
	c.t.Helper()
	c.boundaryWait(func() bool {
		var tx *struct {
			Hash      string
			BlockHash *string
		}
		regtestRPC(c.t, c.eth, "eth_getTransactionByHash", []any{host}, false, &tx)
		if tx == nil {
			return false
		}
		if tx.Hash != host || tx.BlockHash != nil {
			c.t.Fatalf("ETH host %s must be in the pool with its nonce gap", host)
		}
		return true
	})
}
