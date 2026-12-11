//go:build xapnative

package xap_test

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	assetcommon "github.com/sat20-labs/indexer/common"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type etSemiProfileJSON struct {
	Relation    string `json:"relation"`
	Bundle      string `json:"bundle_sha256"`
	Fingerprint string `json:"verifier_fingerprint"`
}

type etSemiDeclarationJSON struct {
	Version  uint32                                                `json:"version"`
	Profiles [txcore.EthereumSemiLocalProofCount]etSemiProfileJSON `json:"profiles"`
}

// This is the only E-M setup caller. It runs solely as an explicit offline
// preparation case in a fresh owned directory before any live endpoint.
// No generation occurs in the runtime test or indexer.
func TestCompactPrepareETSemi(t *testing.T) {
	if !checkETSemiSelection(t) {
		t.Skip("explicit owned local ETH M offline setup required")
	}
	if os.Getenv("XAP_SDK_ET_TOPOLOGY") != "" || os.Getenv("XAP_NETWORK_BTC_RPC") != "" ||
		os.Getenv("XAP_NETWORK_SN_RPC") != "" || os.Getenv("XAP_NETWORK_ETH_RPC") != "" {
		t.Fatal("local ETH M offline setup must precede every live fixture endpoint")
	}
	path := etFullParamsDir(t) // same exact owned E-T temp directory, never an E-F setup
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("local ETH M setup will not reuse or replace an existing proof workspace")
	}
	prepareCompactRegtest(t, nil) // stock E-T three-host baseline and actual native funding intent
	prepareETSemiParameters(t, path)
}

func prepareETSemiParameters(t *testing.T, path string) {
	t.Helper()
	m := etPrivateBaseManifest(t, path, os.Getenv(ethSNMode) == "1")
	decl := etSemiDeclarationJSON{Version: 1}
	for i, option := range txcore.EthereumSemiLocalProofOptions() {
		func() {
			name, bundle, pin, fp, err := txcore.PrepareEthereumLocalSemiDev(option.Name, m.Budget)
			defer clear(bundle)
			compactOK(t, err)
			if name != option.Relation || len(bundle) == 0 || pin == ([32]byte{}) || fp == ([32]byte{}) || sha256.Sum256(bundle) != pin {
				t.Fatal("local ETH M offline setup did not produce the exact named development relation", option.Name)
			}
			decl.Profiles[i] = etSemiProfileJSON{Relation: name, Bundle: indexapi.Hex(pin), Fingerprint: indexapi.Hex(fp)}
			safetySave(t, filepath.Join(path, name+".bin"), bundle)
		}()
	}
	raw, err := json.Marshal(decl)
	compactOK(t, err)
	_, err = config.DecodeEthereumSemiLocalDeclaration(raw, m.Budget)
	compactOK(t, err)
	// A valid canonical declaration exists only after all fixed bundles.
	safetySave(t, filepath.Join(path, config.EthereumSemiLocalManifestName), raw)
}

func loadETSemiFixture(t *testing.T) (etSemiProofs, []indexapi.Relation) {
	t.Helper()
	if !checkETSemiLive(t) {
		t.Fatal("local ETH M loading is exclusive to its named owned test")
	}
	path := etFullParamsDir(t)
	m := etPrivateBaseManifest(t, path, os.Getenv(ethSNMode) == "1")
	name := filepath.Join(path, config.EthereumSemiLocalManifestName)
	checkETFullOwned(t, name, 0, 0600)
	f, err := os.Open(name)
	compactOK(t, err)
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	ce := f.Close()
	compactOK(t, err)
	compactOK(t, ce)
	decl, err := config.DecodeEthereumSemiLocalDeclaration(raw, m.Budget)
	compactOK(t, err)
	for _, o := range txcore.EthereumSemiLocalProofOptions() {
		checkETFullOwned(t, filepath.Join(path, o.Relation+".bin"), 0, 0600)
	}
	loaded, err := config.LoadEthereumLocalSemiProofs(path, m.Budget)
	compactOK(t, err)
	p, pins := etSemiProofs{decl: decl, mint: loaded.Mint(true), exact: loaded.Mint(false), move: loaded.Move()}, loaded.Pins()
	if loaded.Budget() != m.Budget || loaded.DeclarationDigest() != decl.Digest() || !slices.Equal(pins, decl.DeclaredPins()) || len(pins) != txcore.EthereumSemiLocalProofCount ||
		!p.mint.MatchesLayout(true, m.Budget) || !p.exact.MatchesLayout(false, m.Budget) || p.move == nil || p.move.Budget() != m.Budget ||
		p.mint.Relation() != decl.Profiles()[0].Relation || p.move.Relation() != decl.Profiles()[1].Relation || p.exact.Relation() != decl.Profiles()[2].Relation {
		t.Fatal("actual E-M handles must match the exact owned named declaration and baseline budget")
	}
	return p, pins
}

func TestCompactETSemiRegtest(t *testing.T) {
	if !checkETSemiLive(t) {
		t.Skip("explicit owned local ETH M fixture required")
	}
	p, pins := loadETSemiFixture(t)
	caseM := &etSemiCase{pins: pins, run: func(c *compactLive, deploy, prior string, gas asset.Ref) func(*compactLive) map[string]any {
		trace := c.runETSemi(p, deploy, prior, gas)
		return func(c *compactLive) map[string]any {
			report := c.proveETSemiReplay(p, trace, deploy, prior, gas)
			report["exact_mint"] = c.runETExactMint(p, trace, deploy, gas)
			return report
		}
	}}
	testCompactNamedET(t, nil, caseM)
}

// The caller has stopped the live sidecar and opened a second empty data
// directory on the unchanged actual chains. No commands are replayed and
// no earlier data is reused. Keep the actual heads and stable cuts equal,
// but require the independent ledger's distinct epoch and re-open from it.
func (c *compactLive) proveETSemiReplay(p etSemiProofs, r etSemiTrace, deployHost, paidHost string, ref asset.Ref) map[string]any {
	c.t.Helper()
	var s indexapi.Status
	c.boundaryWait(func() bool {
		s = c.etSemiPins(p)
		if s.LiveView.Instance != r.live.Instance || s.LiveView.ReplayEpoch == r.live.ReplayEpoch || len(s.LiveView.Chains) != len(r.live.Chains) {
			c.t.Fatal("local ETH M needs the independent empty replay of the same pinned instance")
		}
		for i, now := range s.LiveView.Chains {
			if now.Chain != r.live.Chains[i].Chain || now.Live != r.live.Chains[i].Live {
				c.t.Fatal("empty local ETH M replay moved the actual canonical host history")
			}
		}
		if !slices.Equal(s.StableView.Chains, r.stable.Chains) {
			return false
		}
		// Equal chain tips can still have a pending MOVE while the sidecar
		// resolves its sources. Pin the cut only once that exact action is accepted.
		move, err := c.client.TransactionStatus(c.ctx, etSemiChain, r.move.host)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if move.HostState != "mined" || move.Block == nil || *move.Block != r.move.block {
			c.t.Fatal("empty E-M replay changed the actual MOVE host occurrence")
		}
		if move.XAPState == "awaiting_index" || move.XAPState == "pending" {
			return false
		}
		if move.XAPState != "accepted" || len(move.Actions) != 1 || move.Actions[0].TxID != r.move.p.String() {
			reason := ""
			if len(move.Actions) == 1 {
				reason = move.Actions[0].Reason
			}
			c.t.Fatalf("empty E-M replay did not accept actual MOVE %s: %s %s", r.move.host, move.XAPState, reason)
		}
		return move.View != nil && move.View.Equal(s.LiveView)
	})
	cut := s.LiveView
	d := c.etSemiDeploy(s, deployHost)
	v := c.etSemiView(s, ref, d)
	src := c.etSemiRaw(s)
	seed := c.readETLocalT(r.seed, ref)
	block, parent, slot, wei := c.etLocalTNative(r.seed.host, r.seed.raw)
	if !seed.ExpectedView.Equal(cut) || block != r.seed.block || parent != r.seed.parent || slot != r.seed.slot || wei.Cmp(r.seed.nativeFee) != 0 {
		c.t.Fatal("empty E-M replay lost the actual local T Gas funding")
	}
	for _, a := range []etSemiAction{r.mint, r.move} {
		c.etSemiHost(src, a, v) // authentic original raw transactions, EOA prestate and independent wei
	}
	qm, _ := c.readETSemiAt(p, r.mint, ref, [2]bool{true, true})
	q, publication := c.readETSemi(p, r.move, ref)
	if !qm.ExpectedView.Equal(cut) || !q.ExpectedView.Equal(cut) {
		c.t.Fatal("empty E-M replay did not reproduce both accepted actions at a single matching frontier")
	}
	prior := c.etAccepted(etSemiChain, paidHost)
	if prior.View == nil || !prior.View.Equal(cut) || c.etSemiIssued(s, prior, d.Terms, &r.mint).Cmp(d.Terms.Supply) != 0 {
		c.t.Fatal("empty E-M replay changed the actual public and private issuance history")
	}
	b := c.etSemiActor(5)
	bKeys, err := xapsdk.DerivePersonalKeys(c.root, 5, v.Context.Universe)
	compactOK(c.t, err)
	defer bKeys.Clear()
	opened, err := txcore.OpenSemiGroup(v, publication.BodyBytes(), c.network.Budget.Bytes, 0, bKeys.ViewSecret)
	compactOK(c.t, err)
	defer func() {
		for i := range opened {
			clear(opened[i].Seed[:])
		}
	}()
	name := assetcommon.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: d.Terms.Ticker}
	if b.addr != r.move.to || len(opened) != 1 || opened[0].Index != 0 || len(opened[0].Assets) != 1 ||
		opened[0].Assets[0].Name != name || opened[0].Assets[0].Amount.Cmp(d.Terms.MintAmount) != 0 ||
		c.etSemiGasAmount(publication.Outputs()[1], r.move.from).Cmp(c.etFixtureGas(695)) != 0 {
		c.t.Fatal("empty E-M replay did not recover the conserved B output and the exact A Gas remainder")
	}
	c.etLocalTSpent(q, []envelope.OutPoint{r.firstBusiness, r.firstGas, r.seed.out.id, r.mint.outs[0], r.mint.outs[1], r.move.outs[0], r.move.outs[1]},
		[]bool{false, true, true, true, true, false, false})
	if !c.etSemiPins(p).LiveView.Equal(cut) {
		c.t.Fatal("empty E-M replay results did not hold their exact frontier")
	}
	rows := make([]map[string]any, 0, 2)
	for _, a := range []etSemiAction{r.mint, r.move} {
		option, ok := a.kind.Option()
		if !ok {
			c.t.Fatal("unexpected local ETH M replay relation")
		}
		rows = append(rows, map[string]any{"operation": option.Name, "ethereum_host": a.host, "block": a.block.Hash,
			"height": a.block.Height, "slot": a.slot, "action": a.p.String(), "inputs": etLocalTIDs(a.inputs), "outputs": etLocalTIDs(a.outs),
			"from": a.from.Hex(), "to": a.to.Hex(), "xap_fee": a.fee.String(), "native_fee_wei": a.nativeFee.String()})
	}
	return map[string]any{"replay": "independent empty effective sidecar on the same canonical history", "local_gas_seed": r.seed.out.id.String(),
		"actions": rows, "recipient_recovered_batch": d.Terms.MintAmount.String(), "payer_remaining_gas": c.etFixtureGas(695).String()}
}
