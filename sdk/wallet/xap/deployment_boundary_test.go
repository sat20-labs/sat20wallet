package xap_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Only test-owned process arguments differ; original start() retains its defaults.
type boundaryService struct {
	data, btc, batch, ascendSocket string
	listen                         string
	partial, btcPublic             bool
}

func (c *compactLive) boundaryWait(check func() bool) {
	c.t.Helper()
	end := time.Now().Add(120 * time.Second)
	for time.Now().Before(end) {
		if check() {
			return
		}
		select {
		case <-c.ctx.Done():
			c.t.Fatal(c.ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	c.t.Fatal("boundary observation deadline")
}

func (c *compactLive) boundaryPage(slot byte, host, state, reason string) indexapi.CompactBlock {
	c.t.Helper()
	chain := c.chain(slot)
	var page indexapi.CompactBlock
	c.boundaryWait(func() bool {
		r, err := c.client.TransactionStatus(c.ctx, chain, host)
		if err != nil || r.Block == nil || r.XAPState != state {
			return false
		}
		if reason != "" && (len(r.Actions) != 1 || r.Actions[0].Reason != reason) {
			return false
		}
		page, err = c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: chain, Height: r.Block.Height, BlockHash: r.Block.Hash, Limit: 100})
		return err == nil && page.Done
	})
	return page
}

func (c *compactLive) boundaryOpenMint() {
	gc := c.gasCoins[0]
	fee := c.fee(0, envelope.Transfer, []int{1}, []int{1, 1}, 0, 0)
	funding := big.NewInt(1000000)
	_, coins := c.post(0, c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{
		c.one(c.gasRef, funding, 0, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), new(big.Int).Add(funding, fee)), 0, 3),
	}}))
	c.gasCoins[0] = coins[1]
	fund := coins[0]
	start := c.tip(0) + 9
	d := asset.Definition{Mode: asset.Shielded, MintAmount: big.NewInt(1000), Supply: new(big.Int), MintWindow: true, MintStart: uint32(start), MintEnd: uint32(start + 4)}
	ref, dp := c.deployDefinition("boundaryopen", d)
	c.advance(0, dp.Height+5)
	proof := c.proofs[shape(envelope.Mint, 0, []int{1}, []int{1, 1}).Relation()]
	mint := func() (*xapsdk.PreparedAction, error) {
		fee := c.fee(0, envelope.Mint, []int{1}, []int{1, 1}, 0, 0)
		r := xapsdk.MintRequest{Ref: ref, Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(fund, 4)}, Change: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(fund, c.gasRef), fee), 0, 4)}}
		return c.client.PrepareMint(c.ctx, c.keys[4], r, c.network, proof.p, proof.v)
	}
	if p, err := mint(); p != nil || err == nil || !strings.Contains(err.Error(), "outside mint height window") {
		c.t.Fatal("pre-window mint accepted", err)
	}
	c.advance(0, start-1)
	a, err := mint()
	compactOK(c.t, err)
	b, err := mint()
	compactOK(c.t, err)
	if a.TxID() == b.TxID() {
		c.t.Fatal("independent mint requests reused TxID")
	}
	hosts := []string{c.namingRawBTC(a.Bytes()), c.namingRawBTC(b.Bytes()), c.namingRawBTC(a.Bytes())}
	c.mineBTC(hosts...)
	var page indexapi.CompactBlock
	for i, host := range hosts {
		state := "rejected"
		if i == 0 {
			state = "accepted"
		}
		page = c.psxtReceipt(0, host, state)
		if page.Height != start || len(page.Actions) != 1 || page.Fee != nil || page.TotalFee != c.feeAt(0, page.Height, envelope.Mint, []int{1}, []int{1, 1}, 0, 0).String() {
			c.t.Fatal("shared input/replay charged twice or changed interval boundary", page)
		}
	}
	c.deploymentIssued(ref, big.NewInt(1000))
	c.psxtAbsent(b)
	c.assertSpent(2, a.InputIDs(), true)
	recovered, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, 2, page.Actions[0], c.network, c.keys[4])
	compactOK(c.t, err)
	if len(recovered) != 2 {
		c.t.Fatal("nonissuer mint recovery", len(recovered))
	}
	// A recovery caller cannot move an accepted action to a different fee epoch.
	wrongHeight := page.Actions[0]
	wrongHeight.Position = "0"
	if _, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, 2, wrongHeight, c.network, c.keys[4]); !errors.Is(err, indexapi.ErrChanged) {
		c.t.Fatal("recovery accepted an incorrect original inclusion height", err)
	}
	found := false
	for _, coin := range recovered {
		if coin.ID == a.SUTXOIDs()[1] {
			fund = coin
			found = true
		}
	}
	if !found {
		c.t.Fatal("nonissuer Gas change missing")
	}
	for _, height := range []uint64{start + 2, start + 4} {
		c.advance(0, height-1)
		p, err := mint()
		compactOK(c.t, err)
		pg, out := c.post(0, p)
		if pg.Height != height || out[0].SUTXO.OwnerRoot != c.cap(4).OwnerRoot || c.amount(out[0], ref).Cmp(big.NewInt(1000)) != 0 {
			c.t.Fatal("nonissuer amount-free interior/end mint mismatch")
		}
		fund = out[1]
	}
	c.deploymentIssued(ref, big.NewInt(3000))
	if p, err := mint(); p != nil || err == nil || !strings.Contains(err.Error(), "outside mint height window") {
		c.t.Fatal("post-window mint accepted", err)
	}
	c.t.Log("DEPLOYMENT_BOUNDARY_OPEN_PASS: nonissuer keys4, unlimited shared-input double spend and replay, closed nondegenerate start/interior/end")
}

// The proxy forwards real RPC verbatim. Mode 0 blocks only fetching the known
// deployment block; mode 1 fails all RPC; mode 2 forwards everything. No block,
// height, health flag, ledger record or successful RPC response is invented.
func (c *compactLive) boundaryProxy(block string) (*httptest.Server, *atomic.Int32, *atomic.Int64) {
	target, err := url.Parse(c.btc)
	compactOK(c.t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		if target.User != nil {
			pass, _ := target.User.Password()
			r.SetBasicAuth(target.User.Username(), pass)
		}
	}
	mode := new(atomic.Int32)
	hits := new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "RPC unavailable", 503)
			return
		}
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var call struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(raw, &call)
		state := mode.Load()
		blocked := state == 1
		if state == 0 && call.Method == "getblock" && len(call.Params) > 0 {
			var hash string
			_ = json.Unmarshal(call.Params[0], &hash)
			blocked = hash == block
		}
		if blocked {
			if state == 1 {
				hits.Add(1)
			}
			http.Error(w, "test-owned RPC unavailable", 503)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	c.t.Cleanup(server.Close)
	return server, mode, hits
}

func (c *compactLive) boundarySources() {
	const slot byte = 2
	eth := c.chain(slot)
	// Place an empty host block before deployment and keep the previous GAS
	// issuance/input far below the gate. B replays this exact real history.
	c.advance(0, c.tip(0)+12)
	emptyHeight := c.tip(0)
	var emptyHash string
	regtestRPC(c.t, c.btc, "getblockhash", []any{emptyHeight}, false, &emptyHash)
	var empty struct {
		Tx []string `json:"tx"`
	}
	regtestRPC(c.t, c.btc, "getblock", []any{emptyHash, 1}, false, &empty)
	if len(empty.Tx) != 1 {
		c.t.Fatal("unknown-ref fixture block not empty")
	}
	d := asset.Definition{Mode: asset.Shielded, MintAmount: big.NewInt(1000), Supply: new(big.Int), MintChain: eth}
	ref, dp := c.deployDefinition("boundarysource", d)
	c.advance(0, dp.Height+6)
	var anchor string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height + 6}, false, &anchor)
	oldGas := c.gasCoins[slot]
	mint := c.prepare(c.deploymentMint(ref, d, slot, oldGas))
	mintPage, minted := c.post(slot, mint)
	mintFee := c.feeForActionAt(mint, mintPage.Height)
	host := c.publications[len(c.publications)-1].HostTxID
	c.stop()
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{anchor}, false, &ignored)
	if c.tip(0) != dp.Height+5 {
		c.t.Fatal("healthy source tip did not fall to h+D-1")
	}
	server, mode, hits := c.boundaryProxy(dp.BlockHash)
	options := boundaryService{data: "compact-boundary-data", btc: server.URL, batch: "1", partial: true}
	c.startWith(options)
	snHead, ethHead := c.tip(1), c.tip(2)
	// batch=1 is intentional here: BTC advances deterministically to the gate,
	// then its failed read lets ETH advance. No sleep/race chooses the prefix.
	c.boundaryWait(func() bool {
		status, err := c.client.Status(c.ctx)
		if err != nil {
			return false
		}
		tip, ok := status.LiveView.Tip(2)
		sn, snOK := status.LiveView.Tip(c.chain(1))
		eth, ethOK := status.LiveView.Tip(c.chain(2))
		return ok && tip.Height == int64(dp.Height)-1 && snOK && sn.Height == int64(snHead) && ethOK && eth.Height == int64(ethHead)
	})
	wait := func() {
		page := c.boundaryPage(slot, host, "pending", "awaiting_source")
		if len(page.Actions) != 0 || page.Fee != nil || page.TotalFee != "0" {
			c.t.Fatal("missing source got effects or fees")
		}
		c.psxtAbsent(mint)
		c.assertSpent(eth, mint.InputIDs(), false)
		items, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{IDs: []string{indexapi.Hex(oldGas.ID)}})
		compactOK(c.t, err)
		if len(items.Items) != 1 || items.Items[0].SUTXO == nil || !items.Items[0].SUTXO.Spendable {
			c.t.Fatal("source wait was actually missing/immature Gas input", items)
		}
	}
	wait()
	if _, err := c.client.AssetView(c.ctx, indexapi.Query{}, c.assets[ref].Key); !errors.Is(err, indexapi.ErrNotFound) {
		c.t.Fatal("gate did not isolate missing business deployment", err)
	}
	if _, err := c.client.AssetView(c.ctx, indexapi.Query{}, c.assets[c.gasRef].Key); err != nil {
		c.t.Fatal("Gas deployment missing", err)
	}
	count := hits.Load()
	mode.Store(1)
	c.boundaryWait(func() bool { return hits.Load() > count })
	// Public ETH outcome remains queryable while only B's BTC transport is down.
	wait()
	mode.Store(2)
	c.boundaryWait(func() bool {
		v, err := c.client.AssetView(c.ctx, indexapi.Query{}, c.assets[ref].Key)
		return err == nil && v.Issued.Sign() == 0
	})
	c.boundaryWait(func() bool {
		status, err := c.client.Status(c.ctx)
		if err != nil {
			return false
		}
		tip, ok := status.LiveView.Tip(2)
		return ok && tip.Height == int64(dp.Height+5)
	})
	if c.tip(0) != dp.Height+5 {
		c.t.Fatal("healthy insufficient source was advanced")
	}
	wait()
	regtestRPC(c.t, c.btc, "reconsiderblock", []any{anchor}, false, &ignored)
	var restored string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height + 6}, false, &restored)
	if restored != anchor {
		c.t.Fatal("source proof anchor was replaced rather than restored")
	}
	page := c.boundaryPage(slot, host, "accepted", "")
	if len(page.Actions) != 1 || page.Actions[0].TxID != indexapi.Hex(mint.TxID()) ||
		page.BlockHash != mintPage.BlockHash || page.Fee != nil || page.TotalFee != mintFee.String() {
		c.t.Fatal("restored source did not accept the original ETH mint and fee")
	}
	c.deploymentIssued(ref, big.NewInt(1000))
	c.assertSpent(eth, mint.InputIDs(), true)
	c.advance(0, dp.Height+12)
	c.deploymentSpendable(minted[2], true)
	// Source-priority rejection of hostile bytes, not a claim of valid proof
	// for a nonexistent asset. The chosen block is genuinely empty and complete.
	unknown, err := asset.NewRef(0, emptyHeight, 1)
	compactOK(c.t, err)
	env, err := mint.Envelope()
	compactOK(c.t, err)
	body, err := txcore.Parse(env.Data, c.network.Budget)
	compactOK(c.t, err)
	body.Mint.Ref = unknown
	body.Inputs[0].ID = minted[2].ID
	env.Data, err = body.Encode(shape(envelope.Mint, 0, []int{1}, []int{1, 1, 1}), c.network.Budget)
	compactOK(c.t, err)
	raw, err := envelope.Encode(env, c.network.Budget.Bytes)
	compactOK(c.t, err)
	badHost := c.deploymentRawETH(raw)
	checkAbsent := func() {
		bad := c.boundaryPage(slot, badHost, "rejected", "invalid_source")
		if len(bad.Actions) != 0 || bad.Fee != nil || bad.TotalFee != "0" {
			c.t.Fatal("complete absent source obtained effects")
		}
		c.assertSpent(eth, []envelope.OutPoint{minted[2].ID}, false)
		for i := range body.Outputs {
			c.absentFee(indexapi.Hex(envelope.OutPoint{Hash: env.TxHash(), Index: uint32(i)}))
		}
	}
	checkAbsent()
	c.deploymentIssued(ref, big.NewInt(1000))
	c.stop()
	c.startWith(options)
	page = c.boundaryPage(slot, host, "accepted", "")
	if len(page.Actions) != 1 || page.Actions[0].TxID != indexapi.Hex(mint.TxID()) ||
		page.BlockHash != mintPage.BlockHash || page.Fee != nil || page.TotalFee != mintFee.String() {
		c.t.Fatal("cold replay changed accepted ETH mint or fee")
	}
	checkAbsent()
	c.deploymentIssued(ref, big.NewInt(1000))
	c.t.Log("DEPLOYMENT_BOUNDARY_SOURCE_PASS: isolated missing AssetRef, BTC RPC unavailable, healthy h+D-1, same-hash restoration, complete absent source and cold recovery")
}

func (c *compactLive) runDeploymentBoundary() {
	c.deploymentBootstrap()
	for _, slot := range []byte{0, 1, 2} {
		c.mature(c.gasCoins[slot])
	}
	c.boundaryOpenMint()
	c.deploymentSourceRules()
	c.boundarySources()
	raw, err := json.MarshalIndent(map[string]any{"result": "PASS", "scope": "deployment boundaries only; real three-chain nodes and independent replay Indexer", "matrix_cases": 0, "full_sdk_tests": false, "pwa_tests": false, "real_syncing_tested": false}, "", "  ")
	compactOK(c.t, err)
	safetySave(c.t, filepath.Join(c.dir, "compact-threechain-report.json"), raw)
	c.t.Log("DEPLOYMENT_BOUNDARIES_PASS")
}
