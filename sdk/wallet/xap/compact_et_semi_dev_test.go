//go:build xapnative

package xap_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	assetcommon "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/chainreader"
	"github.com/sat20-labs/xap-indexer/config"
	ethraw "github.com/sat20-labs/xap-indexer/indexer/ethereum"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

const etSemiChain = uint32(envelope.Ethereum)<<8 | uint32(envelope.Regtest)

// The named fixture supplies actual offline-pinned handles and checks their
// exact effective identity. Neither this file nor admission generates keys.
type etSemiProofs struct {
	decl  *config.EthereumSemiLocalDeclaration
	mint  *txcore.EthereumSemiLocalMintProof
	exact *txcore.EthereumSemiLocalMintProof
	move  *txcore.SemiVerifier
	split *txcore.SemiVerifier
}

type etSemiAction struct {
	kind            txcore.EthereumSemiLocalProofKind
	host, parent    string
	block           indexapi.TransactionBlock
	slot            uint32
	p               envelope.TxID
	inputs, outs    []envelope.OutPoint
	from, to        ethcommon.Address
	raw, data, base []byte
	fee, nativeFee  *big.Int
}

type etSemiTrace struct {
	live, stable            indexapi.View
	seed                    etLocalTAction
	firstBusiness, firstGas envelope.OutPoint
	mint, move              etSemiAction
}

func (c *compactLive) etSemiPins(p etSemiProofs) indexapi.Status {
	c.t.Helper()
	if !checkETSemiLive(c.t) || c.ethSemi == nil ||
		c.dir != regtestRunDir(c.t) || c.ethID.ChainID != "0x539" || c.chain(2) != etSemiChain ||
		c.client == nil || c.root == nil || c.ethWallet == nil || c.network.Policy == nil || c.instance == "" || len(c.proofs) != 1 ||
		p.decl == nil || p.move == nil || p.decl.Budget() != c.network.Budget ||
		!p.mint.MatchesLayout(true, c.network.Budget) || !p.exact.MatchesLayout(false, c.network.Budget) || p.move.Budget() != c.network.Budget {
		c.t.Fatal("local ETH M requires its paired owned three-host state and actual pinned handles")
	}
	var s indexapi.Status
	c.boundaryWait(func() bool {
		var err error
		s, err = c.client.Status(c.ctx)
		compactOK(c.t, err)
		return s.Ready
	})
	want := len(c.proofs) + len(c.ethSemi.pins) + len(c.nativeMBasketPins()) + len(c.manifest.BasketProfiles)
	if c.ethFull != nil {
		want += len(c.ethFull.Pins())
	}
	if s.Identity.Instance != c.instance || len(s.Identity.Relations) != want {
		c.t.Fatalf("local ETH M verifier set mismatch: instance matches=%t, got %d verifier pins, want %d",
			s.Identity.Instance == c.instance, len(s.Identity.Relations), want)
	}
	if p.split != nil {
		fp, err := p.split.Fingerprint()
		compactOK(c.t, err)
		if p.split.Relation() != txcore.NativeSemiSplitLayout().Relation() ||
			!slices.Contains(s.Identity.Relations, indexapi.Relation{Name: p.split.Relation(), Fingerprint: indexapi.Hex(fp)}) {
			c.t.Fatal("the local M split verifier differs from the active instance")
		}
	}
	c.compactBTCETHSourceEnv(s.Identity, filepath.Join(c.dir, "ascend.sock"))
	proofs := [...]interface {
		Relation() string
		Fingerprint() ([32]byte, error)
	}{p.mint, p.move, p.exact}
	profs := p.decl.Profiles()
	for i, want := range txcore.EthereumSemiLocalProofOptions() {
		known := profs[i]
		name := proofs[i].Relation()
		fp, err := proofs[i].Fingerprint()
		compactOK(c.t, err)
		if known.Kind != want.Kind || known.Relation != want.Relation || name != want.Relation || known.Bundle == ([32]byte{}) ||
			fp == ([32]byte{}) || known.Fingerprint != fp || !slices.Contains(s.Identity.Relations, indexapi.Relation{Name: name, Fingerprint: indexapi.Hex(fp)}) {
			c.t.Fatal("ETH M handles, offline named declaration and actual sidecar pins differ")
		}
	}
	for name, proof := range c.proofs {
		if proof.v == nil || name == p.mint.Relation() || name == p.exact.Relation() || name == p.move.Relation() {
			c.t.Fatal("ETH M must not replace the baseline Compact relation")
		}
		fp, err := proof.v.Fingerprint()
		compactOK(c.t, err)
		if !slices.Contains(s.Identity.Relations, indexapi.Relation{Name: name, Fingerprint: indexapi.Hex(fp)}) {
			c.t.Fatal("baseline Compact fingerprint differs from the same active ETH M instance")
		}
	}
	return s
}

func (c *compactLive) etSemiActor(sub uint32) etLocalTActor {
	c.t.Helper()
	w := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if w == nil {
		c.t.Fatal("missing the owned local ETH fixture account")
	}
	w.SetSubAccount(sub)
	addr, err := w.GetEthereumAddress()
	compactOK(c.t, err)
	if !ethcommon.IsHexAddress(addr) || ethcommon.HexToAddress(addr) == (ethcommon.Address{}) {
		c.t.Fatal("the local ETH fixture account has no actual EOA")
	}
	return etLocalTActor{wallet: w, addr: ethcommon.HexToAddress(addr)}
}

// An independent raw reader only verifies the already owned, configured Geth
// chain. It is not a replay of the effective Badger ledger or a new service.
func (c *compactLive) etSemiRaw(s indexapi.Status) *ethraw.RawIndex {
	c.t.Helper()
	u, err := url.Parse(c.eth)
	compactOK(c.t, err)
	port, err := strconv.Atoi(u.Port())
	compactOK(c.t, err)
	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || u.Path != "" || u.RawPath != "" ||
		u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || port <= 0 || port > 65535 ||
		strconv.Itoa(port) != u.Port() || len(s.Identity.Hosts) != 3 || s.Identity.Hosts[2].Chain != etSemiChain ||
		c.ethID.Genesis != "0x"+s.Identity.Hosts[2].Genesis {
		c.t.Fatal("ETH M requires its real pinned loopback Geth dev source")
	}
	r, err := ethraw.NewReader(c.eth, c.ethID.ChainID, c.ethID.Genesis, s.Identity.Hosts[2].StartHeight)
	compactOK(c.t, err)
	idx, err := ethraw.OpenRawIndex(filepath.Join(c.t.TempDir(), "eth-semi-raw"), r, etSemiChain)
	compactOK(c.t, err)
	c.t.Cleanup(func() { compactOK(c.t, idx.Close()) })
	return idx
}

func (c *compactLive) etSemiEvidence(src *ethraw.RawIndex, block indexapi.TransactionBlock, parent string) chainindex.Evidence {
	c.t.Helper()
	compactOK(c.t, src.SyncTo(c.ctx, block.Height))
	e, err := src.XAPRawEvidence(c.ctx, chainindex.EvidenceRequest{Height: block.Height, BlockHash: block.Hash})
	compactOK(c.t, err)
	if e.Chain != etSemiChain || "0x"+e.Genesis != c.ethID.Genesis || e.Height != block.Height || e.Hash != block.Hash || e.ParentHash != parent {
		c.t.Fatal("ETH M verifier did not use the held exact Geth block and parent")
	}
	return e
}

// The business DEPLOY is the existing real canonical BTC registration from
// this same isolated E-T history. Keep the actual native H, precision and
// 250/125 terms, not a virtual action ID or a synthetic AssetKey.
func (c *compactLive) etSemiDeploy(s indexapi.Status, host string) xapsdk.BTCPublicDeploymentSnapshot {
	d, err := c.etSemiDeployAt(s, host)
	compactOK(c.t, err)
	return d
}

func (c *compactLive) etSemiDeployAt(s indexapi.Status, host string) (xapsdk.BTCPublicDeploymentSnapshot, error) {
	d, err := c.etReadDeployAt(s, host)
	if err == nil && (d.Terms.MintChain != etSemiChain || d.Terms.SelfMint ||
		d.Terms.MintWindow || d.Terms.Precision != 2 || d.Terms.MintMode != txcore.TierAssetHidden ||
		d.Terms.Supply.Cmp(d.Terms.MintAmount) != 0 || d.Terms.MintAmount.Cmp(big.NewInt(125)) != 0) {
		c.t.Fatal("ETH M did not reuse the genuine held BTC deployment of the 125-unit batch and 125 cap")
	}
	return d, err
}

func (c *compactLive) etReadDeployAt(s indexapi.Status, host string) (xapsdk.BTCPublicDeploymentSnapshot, error) {
	c.t.Helper()
	cx := c.network.Policy.Instance()
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
	accepted, err := c.client.TransactionStatus(c.ctx, cx.Chain, host)
	if err != nil {
		return xapsdk.BTCPublicDeploymentSnapshot{}, err
	}
	if accepted.View == nil || !accepted.View.Equal(s.LiveView) {
		return xapsdk.BTCPublicDeploymentSnapshot{}, indexapi.ErrChanged
	}
	if accepted.HostState != "mined" || accepted.Block == nil || accepted.XAPState != "accepted" ||
		len(accepted.Actions) != 1 || accepted.Actions[0].State != "accepted" {
		c.t.Fatal("BTC deployment must be mined and accepted on the held view")
	}
	a := accepted.Actions[0]
	p, err := indexapi.ParseTxID(a.TxID)
	compactOK(c.t, err)
	d, err := c.client.ReadBTCPublicDeployment(c.ctx, q, p, c.network)
	if err != nil {
		return xapsdk.BTCPublicDeploymentSnapshot{}, err
	}
	if d.Origin.HostTxID != host || d.Origin.Block != *accepted.Block ||
		d.Origin.Chain != cx.Chain || !d.Origin.View.Equal(s.LiveView) {
		c.t.Fatal("wallet did not recover the requested held BTC deployment")
	}
	depth, err := asset.MintDepth(cx.Chain)
	compactOK(c.t, err)
	bTip, ok := s.LiveView.Tip(cx.Chain)
	if !ok || bTip.Height < int64(d.Origin.Block.Height+depth) {
		c.t.Fatal("the BTC business deployment was not mature on the held prefix")
	}
	var canonical, blockHex string
	var header struct{ Hash, PreviousBlockHash string }
	regtestRPC(c.t, c.btc, "getblockhash", []any{d.Origin.Block.Height}, false, &canonical)
	if canonical != d.Origin.Block.Hash {
		c.t.Fatal("the held BTC business DEPLOY is not on the actual canonical branch")
	}
	regtestRPC(c.t, c.btc, "getblock", []any{canonical, 1}, false, &header)
	regtestRPC(c.t, c.btc, "getblock", []any{canonical, 0}, false, &blockHex)
	block, err := hex.DecodeString(blockHex)
	compactOK(c.t, err)
	e := chainindex.Evidence{Chain: cx.Chain, Genesis: s.Identity.Hosts[0].Genesis, Height: d.Origin.Block.Height,
		Hash: canonical, ParentHash: header.PreviousBlockHash, Encoding: "bitcoin-wire", Block: block}
	tx, err := chainreader.BitcoinTxAt(e, d.TxIndex, host)
	compactOK(c.t, err)
	raw, payload, err := txcore.ReadBTCPublicDeploy(tx, a.Index, cx, tx.TxHash(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	t := raw.Terms()
	if header.Hash != canonical || !bytes.Equal(payload, a.Envelope) || t.Ticker != d.Terms.Ticker || t.Precision != d.Terms.Precision ||
		t.MintChain != d.Terms.MintChain || t.MintMode != d.Terms.MintMode || t.Supply.Cmp(d.Terms.Supply) != 0 || t.MintAmount.Cmp(d.Terms.MintAmount) != 0 ||
		t.SelfMint != d.Terms.SelfMint || t.MintWindow != d.Terms.MintWindow {
		c.t.Fatal("the raw canonical BTC DEPLOY and the accepted Ethereum mint terms differ")
	}
	return d, nil
}

// Verify the actual first public MINT at its held canonical slot; its P:1
// is already ETH-born, unlike the original imported Gas which funded it.
func (c *compactLive) etSemiPrior(src *ethraw.RawIndex, s indexapi.Status, host, ticker string, payer ethcommon.Address) (indexapi.TransactionResponse, etLocalTNote) {
	c.t.Helper()
	r := c.etAccepted(etSemiChain, host)
	if r.View == nil || !r.View.Equal(s.LiveView) || len(r.Actions[0].SUTXOIDs) != 2 || len(r.Actions[0].Inputs) != 1 {
		c.t.Fatal("ETH M requires the actual first accepted E-T paid mint on its same held source")
	}
	var tx ethtypes.Transaction
	h := "0x" + r.HostTxID
	regtestRPC(c.t, c.eth, "eth_getTransactionByHash", []any{h}, false, &tx)
	signed, err := tx.MarshalBinary()
	compactOK(c.t, err)
	b, parent, slot, _ := c.etLocalTNative(h, signed)
	if b != *r.Block {
		c.t.Fatal("the real first public ETH mint is not at its accepted XAP locator")
	}
	e := c.etSemiEvidence(src, b, parent)
	m, err := src.VerifyRegtestMintRecipient(c.ctx, e, chainindex.CarrierQuery{Height: b.Height, BlockHash: b.Hash, TxIndex: slot, CarrierIndex: 0},
		r.HostTxID, c.network.Budget.Bytes)
	compactOK(c.t, err)
	cx := envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: etSemiChain}
	parsed, err := txcore.ParseEthereumPaidMint(m.Calldata(), cx.Chain, c.network.Budget.Bytes)
	compactOK(c.t, err)
	p, err := parsed.CanonicalID(cx, r.HostTxID, r.Actions[0].Base, c.network.Budget.Bytes)
	compactOK(c.t, err)
	gas := envelope.OutPoint{Hash: p, Index: 1}
	change := m.Change()
	if p.String() != r.Actions[0].TxID || gas.String() != r.Actions[0].SUTXOIDs[1] || m.Ticker() != ticker ||
		m.Sender() != payer || !bytes.Equal(m.Calldata(), r.Actions[0].Envelope) || change == nil ||
		!slices.Equal(etLocalTIDs(m.GasInputs()), r.Actions[0].Inputs) {
		c.t.Fatal("actual first paid mint failed source/signer binding or explicit ETH Gas change")
	}
	amount := c.etSemiGasAmount(*change, payer)
	if amount.Cmp(c.etFixtureGas(880)) != 0 {
		c.t.Fatal("first E-T paid mint did not leave its actual 880 whole GAS to the original payer")
	}
	return r, etLocalTNote{id: gas, owner: payer, basket: change.PublicAssets}
}

func (c *compactLive) etSemiGasAmount(out txcore.TieredTransferOutput, to ethcommon.Address) *big.Int {
	c.t.Helper()
	owner, err := txcore.DecodeEthereumEOACondition(etSemiChain, out)
	compactOK(c.t, err)
	if ethcommon.Address(owner) != to || len(out.PublicAssets) != 1 || out.PublicAssets[0].Ticker != "gas" ||
		out.PublicAssets[0].Amount == nil || out.PublicAssets[0].Amount.Sign() <= 0 {
		c.t.Fatal("the actual explicit T Gas belongs only to its authenticated direct payer")
	}
	return new(big.Int).Set(out.PublicAssets[0].Amount)
}

// Count only the previously authenticated occurrences in the complete
// same-cut effective prefix. No missing registry field means zero and no
// current balance stands in for cumulative issued.
func (c *compactLive) etSemiIssued(s indexapi.Status, prior indexapi.TransactionResponse, terms asset.PublicDeployTerms, private *etSemiAction) *big.Int {
	c.t.Helper()
	tip, ok := s.LiveView.Tip(etSemiChain)
	start := s.Identity.Hosts[2].StartHeight
	if !ok || tip.Height < int64(start) || uint64(tip.Height)-start > 256 || prior.Block == nil || len(prior.Actions) != 1 {
		c.t.Fatal("ETH M requires a bounded complete owned Ethereum issuance history")
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
	var oldCount, mCount int
	for h := start; h <= uint64(tip.Height); h++ {
		page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: etSemiChain, Height: h, Limit: indexapi.MaxItems})
		compactOK(c.t, err)
		if !page.Done || !page.View.Equal(s.LiveView) {
			c.t.Fatal("ETH M cannot derive issued from a truncated or different view")
		}
		for _, a := range page.Actions {
			e, err := envelope.Decode(a.Envelope, c.network.Budget.Bytes)
			compactOK(c.t, err)
			if e.Operation != envelope.Mint {
				continue
			}
			switch {
			case h == prior.Block.Height && page.BlockHash == prior.Block.Hash && a.TxID == prior.Actions[0].TxID &&
				bytes.Equal(a.Envelope, prior.Actions[0].Envelope):
				oldCount++
			case private != nil && h == private.block.Height && page.BlockHash == private.block.Hash && a.TxID == private.p.String() &&
				bytes.Equal(a.Envelope, private.data):
				mCount++
			default:
				c.t.Fatal("the actual held effective prefix contains another issuance")
			}
		}
	}
	if oldCount != 1 || private != nil && mCount != 1 || !c.etQuery().ExpectedView.Equal(s.LiveView) {
		c.t.Fatal("the actual one public and expected private issue are absent, duplicated, or moved while reading")
	}
	// Count the actual private issue only; the earlier T mint is the
	// authenticated source of funding, not issuance of this M definition.
	issued := new(big.Int).Mul(terms.MintAmount, big.NewInt(int64(mCount)))
	btc := c.chain(0)
	actual, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: q, Name: terms.Ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	if actual.Issued == nil || actual.Issued.Cmp(issued) != 0 {
		c.t.Fatal("accepted M issuance count differs from the independently scanned canonical history")
	}
	return issued
}

func (c *compactLive) etSemiView(s indexapi.Status, ref asset.Ref, d xapsdk.BTCPublicDeploymentSnapshot) txcore.View {
	v, err := c.etSemiViewAt(s, ref, d)
	compactOK(c.t, err)
	return v
}

func (c *compactLive) etSemiViewAt(s indexapi.Status, ref asset.Ref, d xapsdk.BTCPublicDeploymentSnapshot) (txcore.View, error) {
	c.t.Helper()
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
	v, held, err := c.client.CompactPublicDeploymentView(c.ctx, q, etSemiChain, []asset.Ref{ref}, c.network)
	if err != nil {
		return txcore.View{}, err
	}
	gas, gasOK := v.NativeDeployments["gas"]
	tip, ok := s.LiveView.Tip(etSemiChain)
	if !held.View.Equal(s.LiveView) || !gasOK || gas.HostChain != c.chain(0) || !v.GasReady || v.Policy.GasRef != ref ||
		v.NativeAssets["gas"] != v.Policy.Gas || v.Context.Chain != etSemiChain || !ok || tip.Height < 0 ||
		d.Origin.Chain != c.chain(0) || !d.Origin.View.Equal(s.LiveView) || gas.HostTxID == d.Origin.HostTxID {
		c.t.Fatal("local ETH M needs the actual fixed Gas and separate held BTC business deployment")
	}
	// Typed BTC paid DEPLOY has no legacy business AssetKey. The M registry
	// resolves the actual (BTC,H,precision) tuple, as does the verifier.
	v.NativeDeployments[d.Terms.Ticker] = txcore.NativeDeployment{HostChain: d.Origin.Chain, HostTxID: d.Origin.HostTxID}
	v.NativeAssets[d.Terms.Ticker] = txcore.Asset{Precision: d.Terms.Precision}
	v.Height = uint64(tip.Height) + 1 // the exact next expected host slot, not a later maturity assumption
	return v, nil
}

func (c *compactLive) etSemiSeed(src *ethraw.RawIndex, a etLocalTAction, v txcore.View, owner ethcommon.Address, amount int64) txcore.EthereumSemiLocalInput {
	c.t.Helper()
	e := c.etSemiEvidence(src, a.block, a.parent)
	h, err := src.VerifyRegtestTransparentTransferSender(c.ctx, e, chainindex.CarrierQuery{Height: a.block.Height, BlockHash: a.block.Hash,
		TxIndex: a.slot, CarrierIndex: 0}, v.Context, strings.TrimPrefix(a.host, "0x"), c.network.Budget.Bytes)
	compactOK(c.t, err)
	if !slices.Equal(h.Inputs(), a.inputs) || len(a.inputs) != 1 || a.out.owner != owner {
		c.t.Fatal("ordinary ETH T seed is not the actual one-input local transfer from the paid mint change")
	}
	env, err := envelope.Decode(a.data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	payload, err := txcore.ParseEthereumTransparentTransfer(env, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	p, ids, err := payload.CanonicalIDs(strings.TrimPrefix(a.host, "0x"), a.base, c.network.Budget.Bytes)
	compactOK(c.t, err)
	out := payload.Body().Outputs
	if p != a.p || len(out) != 1 || len(ids) != 1 || ids[0] != a.out.id || c.etSemiGasAmount(out[0], owner).Cmp(c.etFixtureGas(amount)) != 0 {
		c.t.Fatal("local ETH seed P:0 does not have the expected Gas after the independent transfer fee")
	}
	return txcore.EthereumSemiLocalInput{SemiPrevious: txcore.SemiPrevious{ID: ids[0], Context: v.Context, Num: ids[0].Index, Output: out[0]},
		Deployments: []txcore.NativeDeployment{v.NativeDeployments["gas"]}}
}

// Quote from the held predecessor rows plus the exact named M topology.
// These coefficients never serve as a Geth gas/wei budget.
func (c *compactLive) etSemiPlan(v txcore.View, from ethcommon.Address, in []txcore.EthereumSemiLocalInput, op envelope.Operation) txcore.TieredTransfer {
	c.t.Helper()
	t1 := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: etSemiChain, Entries: 1}
	m1 := txcore.TieredFeeRecord{Tier: txcore.TierAssetHidden, SpendChain: etSemiChain, Entries: 1}
	n, feeWant := 1, int64(125)
	if op == envelope.Transfer {
		n, feeWant = 2, 45
	}
	if (op != envelope.Mint && op != envelope.Transfer) || len(in) != n || in[n-1].Output.Tier != t1.Tier ||
		n == 2 && (in[0].Output.Tier != m1.Tier || in[0].Output.EntryCount != 1) {
		c.t.Fatal("local ETH M transfer must consume the M output followed by an actual T Gas output")
	}
	ids, refs := make([]envelope.OutPoint, n), make([]envelope.TxIn, n)
	f := make(etLocalTFeeInputs, n)
	for i, p := range in {
		compactOK(c.t, p.CheckPayment([20]byte(from)))
		ids[i], refs[i] = p.ID, envelope.TxIn{PreviousOutPoint: p.ID, Sequence: ^uint32(0)}
		f[p.ID] = t1
		if n == 2 && i == 0 {
			f[p.ID] = m1
		}
	}
	fee, err := v.Policy.QuoteTiered(op, etSemiChain, v.Height, ids, f, []txcore.TieredFeeRecord{m1, t1}, new(big.Int))
	compactOK(c.t, err)
	gas := c.etSemiGasAmount(in[n-1].Output, from)
	if fee.Cmp(c.etFixtureGas(feeWant)) != 0 || gas.Cmp(fee) <= 0 {
		c.t.Fatal("ETH M proof and Gas change must use the independently checked policy quote", op, fee)
	}
	lock, err := txcore.EncodeEthereumEOACondition(etSemiChain, [20]byte(from))
	compactOK(c.t, err)
	return txcore.TieredTransfer{Context: v.Context, Inputs: refs, Fee: fee, ExtraFee: new(big.Int), Outputs: []txcore.TieredTransferOutput{
		{Tier: txcore.TierAssetHidden, SpendChain: etSemiChain, EntryCount: 1},
		{Tier: txcore.TierTransparent, SpendChain: etSemiChain, PublicCondition: lock,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: gas.Sub(gas, fee)}}},
	}}
}

func (c *compactLive) etSemiSeedBytes() [32]byte {
	c.t.Helper()
	one := big.NewInt(1)
	x, err := rand.Int(rand.Reader, new(big.Int).Sub(fr.Modulus(), one))
	compactOK(c.t, err)
	var out [32]byte
	x.Add(x, one).FillBytes(out[:])
	return out
}

func (c *compactLive) etSemiHost(src *ethraw.RawIndex, a etSemiAction, v txcore.View) ethraw.EthereumSemiLocalHost {
	c.t.Helper()
	e := c.etSemiEvidence(src, a.block, a.parent)
	at := chainindex.CarrierQuery{Height: a.block.Height, BlockHash: a.block.Hash, TxIndex: a.slot, CarrierIndex: 0}
	h, err := src.VerifyRegtestEthereumSemiLocal(c.ctx, e, at, v.Context, strings.TrimPrefix(a.host, "0x"), c.network.Budget.Bytes)
	compactOK(c.t, err)
	base, p, ids, err := h.Frame().CanonicalBase(h.HostTxID(), [20]byte(h.Recipient()), c.network.Slots,
		map[string]uint8{"gas": c.network.Policy.Precision()}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if h.Sender() != a.from || h.Recipient() != a.to || h.Position() != at || p != a.p || !slices.Equal(ids, a.outs) ||
		!slices.Equal(h.Inputs(), a.inputs) || !bytes.Equal(h.Calldata(), a.data) || !bytes.Equal(base, a.base) {
		c.t.Fatal("ETH M exact canonical source, same-slot EOA prestate and signed carrier no longer agree")
	}
	// Independently check native ETH paid from the authenticated original
	// cumulative receipt gas and actual block BaseFee, not from the XAP fee.
	var block ethtypes.Block
	compactOK(c.t, rlp.DecodeBytes(e.Block, &block))
	native := block.Transactions()[a.slot]
	gotRaw, err := native.MarshalBinary()
	compactOK(c.t, err)
	var receipt, previous ethtypes.Receipt
	compactOK(c.t, receipt.UnmarshalBinary(e.Receipts[a.slot]))
	if a.slot > 0 {
		compactOK(c.t, previous.UnmarshalBinary(e.Receipts[a.slot-1]))
	}
	price := new(big.Int).Add(block.BaseFee(), native.GasTipCap())
	if price.Cmp(native.GasFeeCap()) > 0 {
		price = native.GasFeeCap()
	}
	if receipt.CumulativeGasUsed <= previous.CumulativeGasUsed || receipt.Status != ethtypes.ReceiptStatusSuccessful || !bytes.Equal(gotRaw, a.raw) {
		c.t.Fatal("ETH M actual native fee requires the original successful receipt and raw signed bytes")
	}
	paid := new(big.Int).Mul(price, new(big.Int).SetUint64(receipt.CumulativeGasUsed-previous.CumulativeGasUsed))
	if paid.Sign() <= 0 || paid.Cmp(a.nativeFee) != 0 {
		c.t.Fatal("ordinary Geth wei fee disagrees with the actual receipt, separate from XAP Gas")
	}
	return h
}

// Sign with the actual native EOA, in addition to the asset arithmetic
// proof, but no second XAP payment signature. Read the real successful
// same-slot receipt and raw To for both MINT A→A and MOVE A→B.
func (c *compactLive) postETSemi(p etSemiProofs, held indexapi.Status, v txcore.View, who etLocalTActor, to ethcommon.Address,
	t txcore.TieredTransfer, kind txcore.EthereumSemiLocalProofKind, data []byte, viewKey [32]byte, mint ...*etSignedMint) etSemiAction {
	c.t.Helper()
	frame, err := txcore.ParseEthereumSemiLocal(data, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	k, ok := frame.NamedProofKind()
	outs := frame.Outputs()
	if !ok || k != kind || len(outs) == 0 || len(outs) != len(t.Outputs) || len(outs) > 2 ||
		outs[0].EncryptionKey != viewKey || outs[0].Commitment == ([32]byte{}) ||
		len(outs[0].PublicAssets) != 0 || len(outs[0].PublicCondition) != 0 || who.wallet == nil ||
		who.addr == (ethcommon.Address{}) || to == (ethcommon.Address{}) ||
		(kind == txcore.EthereumSemiLocalMint) != (who.addr == to) ||
		(len(outs) == 1 && kind != txcore.EthereumSemiLocalMint) ||
		(len(outs) == 2 && c.etSemiGasAmount(outs[1], who.addr).Cmp(t.Outputs[1].PublicAssets[0].Amount) != 0) {
		c.t.Fatal("local ETH M requires the exact hidden output and the planned change when present")
	}
	ids := frame.Inputs()
	for i, in := range t.Inputs {
		id := in.PreviousOutPoint
		if id.Hash == (envelope.TxID{}) || i >= len(ids) || ids[i] != id {
			c.t.Fatal("ETH M proof changed the intended original input vector")
		}
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &held.LiveView}

	var nonce, balance string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{who.addr.Hex(), "pending"}, false, &nonce)
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{who.addr.Hex(), "pending"}, false, &balance)
	actualAddress, err := who.wallet.GetEthereumAddress()
	compactOK(c.t, err)
	if !ethcommon.IsHexAddress(actualAddress) || ethcommon.HexToAddress(actualAddress) != who.addr ||
		ethQuantity(c.t, balance) <= uint64(etLocalTMaxFee) {
		c.t.Fatal("native EOA wallet or earlier held view changed; neither XAP Gas nor To funds the Geth fee")
	}
	chainID := big.NewInt(1337)
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: chainID, Nonce: ethQuantity(c.t, nonce), Gas: 250000,
		GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &to, Value: new(big.Int), Data: bytes.Clone(data)})
	var raw []byte
	if kind == txcore.EthereumSemiLocalMint {
		if len(mint) != 1 || mint[0] == nil || mint[0].carrier == nil {
			c.t.Fatal("M mint must use the shared SDK issuance signer")
		}
		raw = mint[0].carrier.Bytes()
	} else {
		if len(mint) != 0 {
			c.t.Fatal("mint signing result on transfer")
		}
		raw = c.signETIntent(who.wallet, who.addr, unsigned, big.NewInt(etLocalTMaxFee))
	}
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	signer := ethtypes.NewLondonSigner(chainID)
	from, err := ethtypes.Sender(signer, &signed)
	compactOK(c.t, err)
	canon, err := signed.MarshalBinary()
	compactOK(c.t, err)
	if !bytes.Equal(canon, raw) || signed.To() == nil || *signed.To() != to || from != who.addr ||
		signed.Type() != ethtypes.DynamicFeeTxType || signed.ChainId().Cmp(chainID) != 0 || signed.Value().Sign() != 0 ||
		signer.Hash(&signed) != signer.Hash(unsigned) || !bytes.Equal(signed.Data(), data) {
		c.t.Fatal("signed type-2 host changed the approved native To, From, calldata or exact fee budget")
	}
	actualTo := [20]byte(*signed.To())
	// §13 provisional only: SHA256 of raw signed To[20], not a string,
	// public-condition wrapper, ABI address word, RLP, or extra domain tag.
	if outs[0].PaymentCommitment != sha256.Sum256(actualTo[:]) {
		c.t.Fatal("ETH M output failed the provisional raw signed To20 commitment")
	}
	compactOK(c.t, frame.CheckPayment([20]byte(from), actualTo))
	host := signed.Hash().Hex()
	base, pID, outIDs, err := frame.CanonicalBase(strings.TrimPrefix(host, "0x"), actualTo, c.network.Slots,
		map[string]uint8{"gas": c.network.Policy.Precision()}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if kind == txcore.EthereumSemiLocalMint && (mint[0].carrier.TxID() != pID || !bytes.Equal(mint[0].base, base)) {
		c.t.Fatal("M mint SDK identity differs from independently reconstructed Base")
	}
	// The signed To, authenticated registry precision and actual slot are
	// all required for the full Base. No projected P or missing Base fallback.
	hostID := strings.TrimPrefix(host, "0x")
	other := actualTo
	other[0] ^= 1
	if _, _, _, err := frame.CanonicalBase(hostID, other, c.network.Slots,
		map[string]uint8{"gas": c.network.Policy.Precision()}, c.network.Budget.Bytes); err == nil {
		c.t.Fatal("canonical M Base accepted a different signed To")
	}
	if _, _, err := frame.CheckCarrierBase(hostID, nil, c.network.Budget.Bytes); err == nil {
		c.t.Fatal("accepted missing complete M Base")
	}
	if len(outIDs) != len(outs) {
		c.t.Fatal("ETH M changed the actual output count")
	}
	for i, id := range outIDs {
		if id != (envelope.OutPoint{Hash: pID, Index: uint32(i)}) {
			c.t.Fatal("ETH M did not bind dense actual H-derived outputs")
		}
	}
	// Recheck all inputs on one current view after building and signing the proof.
	// A different canonical head or replay epoch invalidates this candidate.
	c.boundaryWait(func() bool {
		current := c.etSemiPins(p)
		checkWalletHeads(c, &held.LiveView, &current.LiveView)
		q.ExpectedView = &current.LiveView
		return c.etLocalTSpentAt(q, ids, make([]bool, len(ids)))
	})
	c.etBroadcast(etSemiChain, raw, host)
	block, parent, slot, nativeFee := c.etLocalTNative(host, raw)
	tip, ok := held.LiveView.Tip(etSemiChain)
	if !ok || tip.Height < 0 || block.Height != uint64(tip.Height)+1 || block.Height != v.Height || parent != tip.Hash {
		c.t.Fatal("ETH M was not executed on the exact original held native parent")
	}
	c.waitHeads()
	return etSemiAction{kind: k, host: host, parent: parent, block: block, slot: slot, p: pID, inputs: ids, outs: outIDs,
		from: from, to: to, raw: raw, data: bytes.Clone(data), base: base, fee: t.Fee, nativeFee: nativeFee}
}

// Read the actual existing publication routes under the held test instance.
// The production SDK validator is not broadened to this §13 draft. Instead
// this tagged fixture matches every link and checks the dedicated E-M frame.
// Missing evidence may hold the *same* canonical source pending, never
// debit it or create its note/fee before acceptance.
func (c *compactLive) readETSemi(p etSemiProofs, a etSemiAction, ref asset.Ref) (indexapi.Query, txcore.EthereumSemiLocalFrame) {
	return c.readETSemiOuts(p, a, ref, make([]bool, len(a.outs)))
}

func (c *compactLive) readETSemiAt(p etSemiProofs, a etSemiAction, ref asset.Ref, outSpent [2]bool) (indexapi.Query, txcore.EthereumSemiLocalFrame) {
	return c.readETSemiOuts(p, a, ref, outSpent[:])
}

func (c *compactLive) readETSemiOuts(p etSemiProofs, a etSemiAction, ref asset.Ref, outSpent []bool) (indexapi.Query, txcore.EthereumSemiLocalFrame) {
	c.t.Helper()
	var q indexapi.Query
	var actual txcore.EthereumSemiLocalFrame
	h := strings.TrimPrefix(a.host, "0x")
	ins, outs := etLocalTIDs(a.inputs), etLocalTIDs(a.outs)
	pos, err := sutxo.BirthPosition(a.block.Height, uint64(a.slot))
	compactOK(c.t, err)
	ctx := envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: etSemiChain}
	c.boundaryWait(func() bool {
		s := c.etSemiPins(p)
		q = indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
		request := indexapi.TransactionRequest{HostQuery: indexapi.HostQuery{Instance: c.instance, Chain: etSemiChain,
			Genesis: s.Identity.Hosts[2].Genesis}, HostTxID: h}
		var got indexapi.TransactionResponse
		err := c.etHostedRead("/v1/xap/transaction", request, &got)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		compactOK(c.t, got.Validate(request))
		if got.HostState != "mined" || got.Block == nil || *got.Block != a.block {
			c.t.Fatal("ETH M effective result changed the already authenticated native host occurrence")
		}
		if got.XAPState == "awaiting_index" || got.View != nil && !got.View.Equal(s.LiveView) {
			return false
		}
		if got.View == nil || len(got.Actions) != 1 || got.Actions[0].Index != 0 || !bytes.Equal(got.Actions[0].Envelope, a.data) {
			c.t.Fatal("ETH M result must describe the actual exact signed carrier, not another payload or route")
		}
		row := got.Actions[0]
		page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: etSemiChain, Height: a.block.Height,
			BlockHash: a.block.Hash, Limit: indexapi.MaxItems})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if !page.Done || !page.View.Equal(s.LiveView) {
			c.t.Fatal("ETH M must read the whole actual outcome block on the current held view")
		}
		if got.XAPState == "pending" {
			if row.State != "pending" || row.TxID != "" || len(row.SUTXOIDs) != 0 || (len(row.Inputs) != 0 && !slices.Equal(row.Inputs, ins)) ||
				len(row.Base) != 0 || len(page.Actions) != 0 || page.Fee != nil {
				c.t.Fatal("pending E-M source created a credit, fee or different input selection")
			}
			c.etLocalTSpentAt(q, a.inputs, make([]bool, len(a.inputs)))
			return false
		}
		if got.XAPState != "accepted" || row.State != "accepted" || row.TxID != a.p.String() || !slices.Equal(row.Inputs, ins) ||
			!slices.Equal(row.SUTXOIDs, outs) || len(page.Actions) != 1 || page.Actions[0].Position != fmt.Sprint(pos) ||
			page.Actions[0].TxID != row.TxID || !bytes.Equal(page.Actions[0].Envelope, a.data) ||
			!bytes.Equal(row.Base, a.base) || !bytes.Equal(page.Actions[0].Base, a.base) {
			c.t.Fatal("ETH M did not accept exactly the originally signed private action and original P:n vector")
		}
		origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: a.p.String()})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if origin.System || origin.Chain != etSemiChain || origin.HostTxID != h || origin.Block != a.block {
			c.t.Fatal("effective ETH M origin no longer names the exact original ETH slot")
		}
		for i, id := range outs {
			var pub indexapi.PublicationResponse
			err := c.etHostedRead("/v1/xap/publication", indexapi.PublicationRequest{Query: q, SUTXOID: id}, &pub)
			if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
				return false
			}
			compactOK(c.t, err)
			if !pub.View.Equal(s.LiveView) || !pub.Current || pub.System || pub.SUTXOID != id || pub.TxID != a.p.String() ||
				pub.Chain != etSemiChain || pub.HostTxID != h || pub.Block != a.block || pub.Position != fmt.Sprint(pos) || pub.Output != uint32(i) ||
				!slices.Equal(pub.Inputs, ins) || !slices.Equal(pub.SUTXOIDs, outs) || !bytes.Equal(pub.Envelope, a.data) || !bytes.Equal(pub.Base, a.base) {
				c.t.Fatal("ETH M recovery must read the actual accepted original mixed-tier publication")
			}
			if i == 0 {
				actual, err = txcore.ParseEthereumSemiLocal(pub.Envelope, ctx, c.network.Budget.Bytes)
				compactOK(c.t, err)
				compactOK(c.t, actual.CheckPayment([20]byte(a.from), [20]byte(a.to)))
				p, ids, err := actual.CheckCarrierBase(h, pub.Base, c.network.Budget.Bytes)
				compactOK(c.t, err)
				if !bytes.Equal(pub.Base, a.base) || p != a.p || !slices.Equal(ids, a.outs) || !slices.Equal(actual.Inputs(), a.inputs) {
					c.t.Fatal("private recovery publication does not reproduce the canonical host-derived IDs")
				}
			}
		}
		spent := make([]bool, len(a.inputs))
		for i := range spent {
			spent[i] = true
		}
		if !c.etLocalTSpentAt(q, a.inputs, spent) || !c.etLocalTSpentAt(q, a.outs, outSpent) {
			return false
		}
		if page.Fee != nil || page.TotalFee != a.fee.String() {
			c.t.Fatal("ETH M original block protocol fee mismatch", page.TotalFee)
		}
		pool, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{Query: q, IDs: []string{a.block.Hash + ":0"}})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		compactOK(c.t, err)
		if len(pool.Items) != 1 || pool.Items[0].SUTXO != nil || pool.Items[0].Error == nil || pool.Items[0].Error.Code != indexapi.ErrNotFound.Code {
			c.t.Fatal("synthetic fee output must not exist")
		}
		return c.etSemiPins(p).LiveView.Equal(s.LiveView)
	})
	return q, actual
}

func etSemiEOALocks(in []txcore.EthereumSemiLocalInput, actual ethcommon.Address) []ethraw.EthereumSemiLocalPrevious {
	out := make([]ethraw.EthereumSemiLocalPrevious, len(in))
	for i, p := range in {
		out[i] = ethraw.EthereumSemiLocalPrevious{Record: p, Lock: ethraw.AcceptedEOALock{
			OutPoint: p.ID, SpendContext: p.Context, Tier: p.Output.Tier, Address: actual}}
	}
	return out
}

// The named E-M runner reaches this only after its own actual E-T import,
// BTC deployment and first 125 public batch on its isolated chains.
// No code here enables the profile, fabricates issuance, provisions keys,
// or claims an effective result from proof verification alone.
func (c *compactLive) runETSemi(p etSemiProofs, deployHost, firstPaidHost string, ref asset.Ref) etSemiTrace {
	c.t.Helper()
	s := c.etSemiPins(p)
	src := c.etSemiRaw(s)
	d := c.etSemiDeploy(s, deployHost)
	payer := etLocalTActor{wallet: c.ethWallet, addr: ethcommon.HexToAddress(c.ethAddress)}
	a, b := c.etSemiActor(4), c.etSemiActor(5)
	if payer.addr == (ethcommon.Address{}) || a.addr == payer.addr || b.addr == payer.addr || a.addr == b.addr {
		c.t.Fatal("ETH M payer, actual first owner A and actual onward receiver B must be distinct owned EOAs")
	}
	prior, firstGas := c.etSemiPrior(src, s, firstPaidHost, etFixtureTransparentTicker, payer.addr)
	c.fundETLocalT(a.addr)
	c.fundETLocalT(b.addr)
	seed := c.postETLocalT("ordinary_t_gas_to_eth_m_a", payer, a.addr, []etLocalTNote{firstGas}, ref, 15)
	seedView := c.readETLocalT(seed, ref)
	c.etLocalTSpent(seedView, []envelope.OutPoint{firstGas.id, seed.out.id}, []bool{true, false})
	s = c.etSemiPins(p)
	if !s.LiveView.Equal(*seedView.ExpectedView) {
		c.t.Fatal("ETH M lost the actual settled local Gas funding view")
	}
	d = c.etSemiDeploy(s, deployHost)
	v := c.etSemiView(s, ref, d)
	dep := txcore.EthereumPublicMintDeployment{Host: v.NativeDeployments[d.Terms.Ticker], Terms: d.Terms,
		Issued: c.etSemiIssued(s, prior, d.Terms, nil)}
	gas := c.etSemiSeed(src, seed, v, a.addr, 865)
	aKeys, err := xapsdk.DerivePersonalKeys(c.root, 4, v.Context.Universe)
	compactOK(c.t, err)
	defer aKeys.Clear()
	bKeys, err := xapsdk.DerivePersonalKeys(c.root, 5, v.Context.Universe)
	compactOK(c.t, err)
	defer bKeys.Clear()
	aView, err := xapsdk.CompactRecipient(aKeys)
	compactOK(c.t, err)
	bView, err := xapsdk.CompactRecipient(bKeys)
	compactOK(c.t, err)
	if aView.View == bView.View || aKeys.SenderRecovery == bKeys.SenderRecovery {
		c.t.Fatal("the two independent fixture accounts must not share viewing or sender capabilities")
	}
	mintIn := []txcore.EthereumSemiLocalInput{gas}
	independent := c.etSemiPlan(v, a.addr, mintIn, envelope.Mint)
	seedBytes := c.etSemiSeedBytes()
	defer clear(seedBytes[:])
	plan, data, signedMint := c.signETPublicMint(indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}, v, a, dep,
		[]txcore.FullNativePublicInput{{ID: gas.ID, Context: gas.Context, Output: gas.Output, Deployments: gas.Deployments}},
		aView, seedBytes, aKeys.SenderRecovery, &xapsdk.EthereumSemiMintProvers{Exact: p.exact, Change: p.mint}, nil)
	mint := plan.TieredTransfer
	if mint.Outputs[0].Tier != txcore.TierAssetHidden || mint.Fee.Cmp(independent.Fee) != 0 ||
		mint.Outputs[1].PublicAssets[0].Amount.Cmp(independent.Outputs[1].PublicAssets[0].Amount) != 0 {
		c.t.Fatal("shared issuance plan differs from the independently quoted M payout and Gas change")
	}
	ma := c.postETSemi(p, s, v, a, a.addr, mint, txcore.EthereumSemiLocalMint, data, aView.View, signedMint)
	actualMint := c.etSemiHost(src, ma, v)
	pinnedMint, err := txcore.SelectEthereumSemiLocalProof(v, actualMint.Frame(), mintIn, &dep, c.network.Budget)
	compactOK(c.t, err)
	result, err := actualMint.VerifyMint(v, dep, etSemiEOALocks(mintIn, seed.out.owner), p.mint, c.network.Budget)
	compactOK(c.t, err)
	if pinnedMint.Relation != p.mint.Relation() || result.Deployment != dep.Host || result.Batch.Cmp(big.NewInt(125)) != 0 ||
		result.Issued.Cmp(dep.Terms.Supply) != 0 || result.Fee.Cmp(ma.fee) != 0 {
		c.t.Fatal("actual MINT did not use the separately pinned issuance proof, fixed batch and remaining supply")
	}
	mintView, acceptedMint := c.readETSemi(p, ma, ref)
	if _, err := txcore.OpenEthereumSemiLocalMintOutput(v, dep, acceptedMint, c.network.Budget.Bytes, [20]byte(a.addr), bKeys.ViewSecret); err == nil {
		c.t.Fatal("ordinary B viewing key cannot open A's actual ETH MINT")
	}
	opened, err := txcore.OpenEthereumSemiLocalMintOutput(v, dep, acceptedMint, c.network.Budget.Bytes, [20]byte(actualMint.Recipient()), aKeys.ViewSecret)
	compactOK(c.t, err)
	defer clear(opened.Seed[:])
	name := assetcommon.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: d.Terms.Ticker}
	if opened.Index != 0 || len(opened.Assets) != 1 || opened.Assets[0].Name != name || opened.Assets[0].Amount.Cmp(result.Batch) != 0 {
		c.t.Fatal("ETH M first onward spend needs A's actual recovered 125-unit original MINT opening")
	}
	s = c.etSemiPins(p)
	if !s.LiveView.Equal(*mintView.ExpectedView) {
		c.t.Fatal("predecessor openings and actual accepted MINT view must not be changed before selection")
	}
	d = c.etSemiDeploy(s, deployHost)
	v = c.etSemiView(s, ref, d)
	if v.NativeDeployments[d.Terms.Ticker] != dep.Host || d.Terms.Precision != dep.Terms.Precision {
		c.t.Fatal("first M spend registry no longer matches the actual issuance deployment")
	}
	paidOut := acceptedMint.Outputs()
	moveIn := []txcore.EthereumSemiLocalInput{
		{SemiPrevious: txcore.SemiPrevious{ID: ma.outs[0], Context: v.Context, Num: 0, Output: paidOut[0]}},
		{SemiPrevious: txcore.SemiPrevious{ID: ma.outs[1], Context: v.Context, Num: 1, Output: paidOut[1]},
			Deployments: []txcore.NativeDeployment{v.NativeDeployments["gas"]}},
	}
	if moveIn[0].ID != (envelope.OutPoint{Hash: ma.p, Index: 0}) || moveIn[1].ID != (envelope.OutPoint{Hash: ma.p, Index: 1}) {
		c.t.Fatal("the mint with change must provide both actual P:0 and P:1 to the original transfer")
	}
	for _, in := range moveIn {
		if in.CheckPayment([20]byte(b.addr)) == nil {
			c.t.Fatal("signed To B is not authority for either of A's held predecessors")
		}
	}
	move := c.etSemiPlan(v, a.addr, moveIn, envelope.Transfer)
	next := txcore.SemiOpening{Index: 0, Seed: c.etSemiSeedBytes(), Assets: []txcore.SemiEntry{{Name: name, Amount: new(big.Int).Set(opened.Assets[0].Amount)}}}
	defer clear(next.Seed[:])
	data, err = p.move.BuildEthereumSemiLocalTransfer(v, move, moveIn, [20]byte(a.addr), [20]byte(b.addr), bView.View, opened, next, aKeys.SenderRecovery)
	compactOK(c.t, err)
	mb := c.postETSemi(p, s, v, a, b.addr, move, txcore.EthereumSemiLocalMove, data, bView.View)
	actualMove := c.etSemiHost(src, mb, v)
	selected, err := txcore.SelectEthereumSemiLocalProof(v, actualMove.Frame(), moveIn, nil, c.network.Budget)
	compactOK(c.t, err)
	fee, err := actualMove.VerifyTransfer(v, etSemiEOALocks(moveIn, actualMint.Sender()), p.move, c.network.Budget)
	compactOK(c.t, err)
	if selected.Relation != p.move.Relation() || fee.Cmp(mb.fee) != 0 || actualMove.Recipient() == actualMove.Sender() ||
		actualMove.Frame().CheckPayment([20]byte(a.addr), [20]byte(a.addr)) == nil {
		c.t.Fatal("first local M move failed independent host ownership, distinct To, or actual M conservation proof")
	}
	q, acceptedMove := c.readETSemi(p, mb, ref)
	if _, err := txcore.OpenSemiGroup(v, acceptedMove.BodyBytes(), c.network.Budget.Bytes, 0, aKeys.ViewSecret); err == nil {
		c.t.Fatal("old owner's view key unexpectedly opened the actual new B publication")
	}
	out, err := txcore.OpenSemiGroup(v, acceptedMove.BodyBytes(), c.network.Budget.Bytes, 0, bKeys.ViewSecret)
	compactOK(c.t, err)
	defer func() {
		for i := range out {
			clear(out[i].Seed[:])
		}
	}()
	if len(out) != 1 || out[0].Index != 0 || len(out[0].Assets) != 1 || out[0].Assets[0].Name != name ||
		out[0].Assets[0].Amount.Cmp(opened.Assets[0].Amount) != 0 ||
		c.etSemiGasAmount(acceptedMove.Outputs()[1], a.addr).Cmp(c.etFixtureGas(695)) != 0 {
		c.t.Fatal("B did not recover the conserved original 125-unit business amount or A lost exact T Gas change")
	}
	firstBusiness, err := indexapi.ParseOutPoint(prior.Actions[0].SUTXOIDs[0])
	compactOK(c.t, err)
	c.etLocalTSpent(q, []envelope.OutPoint{firstBusiness, firstGas.id, seed.out.id, ma.outs[0], ma.outs[1], mb.outs[0], mb.outs[1]},
		[]bool{false, true, true, true, true, false, false})
	s = c.etSemiPins(p)
	if !s.LiveView.Equal(*q.ExpectedView) || c.etSemiIssued(s, prior, d.Terms, &ma).Cmp(dep.Terms.Supply) != 0 {
		c.t.Fatal("the actual held history did not retain the independent private 125 at its own deployment cap")
	}
	return etSemiTrace{live: s.LiveView, stable: s.StableView, seed: seed, firstBusiness: firstBusiness, firstGas: firstGas.id, mint: ma, move: mb}
}
