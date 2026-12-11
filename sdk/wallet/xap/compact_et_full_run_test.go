package xap_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	btcparams "github.com/btcsuite/btcd/chaincfg"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	ethcommon "github.com/ethereum/go-ethereum/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	etFullLiveData    = "compact-ef-live"
	etFullColdData    = "compact-ef-cold"
	etFullStartHeight = 0
)

// Accept only the typed holder returned by the separately pinned offline
// loader. A declaration, or the server's advertised pins, cannot supply it.
func etFullProofPins(t *testing.T, p *config.EthereumLocalFullProofs) [txcore.EthereumFullProfileCount]indexapi.Relation {
	t.Helper()
	var out [txcore.EthereumFullProfileCount]indexapi.Relation
	pins := p.Pins()
	if len(pins) != len(out) || !p.Mint().MatchesLayout(1, true, p.Budget()) || !p.FundedMove().MatchesBudget(p.Budget()) || p.Move() == nil {
		t.Fatal("local ETH F requires the complete loaded and pinned proof set")
	}
	for _, option := range txcore.EthereumLocalFullProofOptions() {
		if !slices.ContainsFunc(pins, func(pin indexapi.Relation) bool { return pin.Name == option.Relation }) {
			t.Fatal("local ETH F loaded the wrong proof relation", option.Name)
		}
	}
	copy(out[:], pins)
	return out
}

func readETFullStatus(ctx context.Context, endpoint string) (indexapi.Status, error) {
	var status indexapi.Status
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil ||
		u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return status, indexapi.ErrRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/v1/xap/status", nil)
	if err != nil {
		return status, err
	}
	res, err := etHTTPClient.Do(req) // existing direct loopback transport, no redirect
	if err != nil {
		return status, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/json" {
		return status, indexapi.ErrNotReady
	}
	r := &io.LimitedReader{R: res.Body, N: indexapi.MaxBytes + 1}
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(&status); err != nil {
		return status, err
	}
	if d.Decode(new(any)) != io.EOF || r.N <= 0 {
		return status, indexapi.ErrRequest
	}
	return status, status.Validate()
}

func (c *compactLive) etFullDeploy(q indexapi.Query, host string, terms asset.PublicDeployTerms) xapsdk.BTCPublicDeploymentSnapshot {
	c.t.Helper()
	btc := c.chain(0)
	r := c.etAccepted(btc, host)
	id, err := indexapi.ParseTxID(r.Actions[0].TxID)
	compactOK(c.t, err)
	d, err := c.client.ReadBTCPublicDeployment(c.ctx, q, id, c.network)
	compactOK(c.t, err)
	if q.ExpectedView == nil || r.View == nil || !r.View.Equal(*q.ExpectedView) || d.Origin.Chain != btc || d.Origin.HostTxID != host ||
		d.Origin.Block != *r.Block || d.Origin.TxID != id.String() || !reflect.DeepEqual(d.Terms, terms) ||
		terms.SelfMint || terms.MintChain != etFullChain || terms.MintMode != txcore.TierFullyHidden ||
		terms.MintAmount.Cmp(big.NewInt(125)) != 0 || terms.Supply.Cmp(terms.MintAmount) != 0 {
		c.t.Fatal("local ETH F did not read the original permissionless BTC deployment and its fixed issuance")
	}
	for _, branch := range q.ExpectedView.Chains {
		if branch.Chain != btc || branch.Mature.Height < int64(d.Origin.Block.Height) {
			continue
		}
		var origin, mature string
		regtestRPC(c.t, c.btc, "getblockhash", []any{d.Origin.Block.Height}, false, &origin)
		regtestRPC(c.t, c.btc, "getblockhash", []any{branch.Mature.Height}, false, &mature)
		if origin != d.Origin.Block.Hash || mature != branch.Mature.Hash {
			c.t.Fatal("local ETH F BTC DEPLOY or its maturity cut is not canonical")
		}
		return d
	}
	c.t.Fatal("local ETH F requires the actual mature Bitcoin DEPLOY")
	return xapsdk.BTCPublicDeploymentSnapshot{}
}

func (c *compactLive) etFullView(q indexapi.Query, d xapsdk.BTCPublicDeploymentSnapshot, ref asset.Ref) txcore.View {
	c.t.Helper()
	// Only the existing fixed Gas has a legacy Ref. The business identity
	// comes from its typed, authenticated BTC DEPLOY H rather than an alias.
	v, snapshot, err := c.client.CompactPublicDeploymentView(c.ctx, q, etFullChain, []asset.Ref{ref}, c.network)
	compactOK(c.t, err)
	gas := v.NativeDeployments["gas"]
	if q.ExpectedView == nil || !snapshot.View.Equal(*q.ExpectedView) || !v.GasReady || v.Context.Chain != etFullChain ||
		v.Policy.GasRef != ref || v.NativeAssets["gas"] != v.Policy.Gas || gas.HostChain != c.chain(0) || gas.HostTxID == "" ||
		d.Terms.Ticker == "gas" || gas.HostTxID == d.Origin.HostTxID || d.Origin.Chain != c.chain(0) {
		c.t.Fatal("local ETH F requires the original Gas and business deployment identities")
	}
	v.NativeDeployments[d.Terms.Ticker] = txcore.NativeDeployment{HostChain: d.Origin.Chain, HostTxID: d.Origin.HostTxID}
	v.NativeAssets[d.Terms.Ticker] = txcore.Asset{Precision: d.Terms.Precision}
	return v
}

// The native public registry has no legacy issued-amount endpoint. Count the
// exact accepted MINTs in the complete small owned Ethereum history; a status
// under another view or an unexpected issuance cannot supply the prover view.
func (c *compactLive) etFullIssued(q indexapi.Query, d xapsdk.BTCPublicDeploymentSnapshot, actions ...string) *big.Int {
	c.t.Helper()
	tip, ok := q.ExpectedView.Tip(etFullChain)
	if !ok || tip.Height < etFullStartHeight || tip.Height > 64 || len(actions) < 1 || len(actions) > 2 {
		c.t.Fatal("local ETH F mint history is not the bounded owned fixture")
	}
	ctx := envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: etFullChain}
	budget := c.network.Budget.Bytes
	count := 0
	for height := uint64(etFullStartHeight); height <= uint64(tip.Height); height++ {
		page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: etFullChain, Height: height, Limit: indexapi.MaxItems})
		compactOK(c.t, err)
		if !page.Done {
			c.t.Fatal("incomplete local ETH F mint history")
		}
		for _, row := range page.Actions {
			e, err := envelope.Decode(row.Envelope, budget)
			compactOK(c.t, err)
			if e.Operation != envelope.Mint {
				continue
			}
			if count >= len(actions) || row.TxID != actions[count] {
				c.t.Fatal("unexpected actual issuance in the local ETH F fixture")
			}
			ticker := ""
			if count == 0 {
				m, err := txcore.ParseEthereumPaidMint(row.Envelope, ctx.Chain, budget)
				compactOK(c.t, err)
				ticker = m.Ticker
			} else {
				m, err := txcore.ParseEthereumFullMint(row.Envelope, ctx, budget)
				compactOK(c.t, err)
				ticker = m.Ticker()
			}
			want := d.Terms.Ticker
			if count == 0 {
				want = etFixtureTransparentTicker
			}
			if ticker != want || d.Terms.Ticker == etFixtureTransparentTicker {
				c.t.Fatal("accepted local ETH mint used a different business deployment")
			}
			count++
		}
	}
	if count != len(actions) {
		c.t.Fatal("missing actual local ETH mint from canonical history")
	}
	// The first actual T MINT belongs to a distinct public deployment.
	issued := new(big.Int).Mul(d.Terms.MintAmount, big.NewInt(int64(count-1)))
	btc := c.chain(0)
	actual, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: q, Name: d.Terms.Ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	if actual.Origin.TxID != d.Origin.TxID || actual.Issued == nil || actual.Issued.Cmp(issued) != 0 {
		c.t.Fatal("accepted F issuance count differs from the independently scanned canonical history")
	}
	return issued
}

func (c *compactLive) etFullPaidGas(r indexapi.TransactionResponse, ticker string, payer ethcommon.Address, wantGas *big.Int) (etLocalTNote, envelope.OutPoint) {
	c.t.Helper()
	if r.Chain != etFullChain || r.XAPState != "accepted" || r.Block == nil || len(r.Actions) != 1 {
		c.t.Fatal("local ETH F requires the actual first E-T paid mint")
	}
	a := r.Actions[0]
	m, err := txcore.ParseEthereumPaidMint(a.Envelope, etFullChain, c.network.Budget.Bytes)
	compactOK(c.t, err)
	ctx := envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: etFullChain}
	h, err := m.CanonicalID(ctx, r.HostTxID, a.Base, c.network.Budget.Bytes)
	compactOK(c.t, err)
	business, gas := envelope.OutPoint{Hash: h, Index: 0}, envelope.OutPoint{Hash: h, Index: 1}
	if m.Ticker != ticker || h.String() != a.TxID || !slices.Equal(a.SUTXOIDs, etLocalTIDs([]envelope.OutPoint{business, gas})) ||
		m.Change == nil || len(m.Change.PublicAssets) != 1 || m.Change.PublicAssets[0].Ticker != "gas" ||
		m.Change.PublicAssets[0].Amount.Cmp(wantGas) != 0 {
		c.t.Fatal("the first actual paid mint lost its original XAP Gas change")
	}
	owner, err := txcore.DecodeEthereumEOACondition(etFullChain, *m.Change)
	compactOK(c.t, err)
	if ethcommon.Address(owner) != payer {
		c.t.Fatal("the real first E-T paid mint change belongs to a different native payer")
	}
	return etLocalTNote{id: gas, owner: payer, basket: m.Change.PublicAssets}, business
}

func etFullActor(t *testing.T, sub uint32) etLocalTActor {
	t.Helper()
	w := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if w == nil {
		t.Fatal("missing independent Ethereum fixture account")
	}
	w.SetSubAccount(sub)
	addr, err := w.GetEthereumAddress()
	compactOK(t, err)
	if !ethcommon.IsHexAddress(addr) || ethcommon.HexToAddress(addr) == (ethcommon.Address{}) {
		t.Fatal("invalid independent Ethereum fixture account")
	}
	return etLocalTActor{wallet: w, addr: ethcommon.HexToAddress(addr)}
}

func etFullSeed(t *testing.T) [32]byte {
	t.Helper()
	var seed [32]byte
	one := big.NewInt(1)
	n, err := rand.Int(rand.Reader, new(big.Int).Sub(fr.Modulus(), one))
	compactOK(t, err)
	n.Add(n, one).FillBytes(seed[:])
	n.SetInt64(0)
	return seed
}

func etFullRefs(ids []envelope.OutPoint) []envelope.TxIn {
	ins := make([]envelope.TxIn, len(ids))
	for i, id := range ids {
		ins[i] = envelope.TxIn{PreviousOutPoint: id, Sequence: ^uint32(0)}
	}
	return ins
}

func (c *compactLive) etFullTInput(q indexapi.Query, v txcore.View, id envelope.OutPoint, actor etLocalTActor) txcore.FullNativePublicInput {
	c.t.Helper()
	c.etLocalTSpent(q, []envelope.OutPoint{id}, []bool{false})
	return txcore.FullNativePublicInput{ID: id, Context: v.Context, Output: c.etFullGas(q, id, actor.addr),
		Deployments: []txcore.NativeDeployment{v.NativeDeployments["gas"]}}
}

func (c *compactLive) etFullPrevious(q indexapi.Query, a etFullReceipt) txcore.FullNativePrevious {
	c.t.Helper()
	if q.ExpectedView == nil || len(a.outs) < 1 || a.outs[0] != (envelope.OutPoint{Hash: a.p, Index: 0}) {
		c.t.Fatal("local ETH F predecessor needs its original hosted position")
	}
	p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: a.outs[0].String()})
	compactOK(c.t, err)
	if !p.Current || p.System || p.Chain != etFullChain || p.Output != 0 || p.TxID != a.p.String() || p.HostTxID != strings.TrimPrefix(a.host, "0x") ||
		p.Block != a.block || !bytes.Equal(p.Envelope, a.data) || !bytes.Equal(p.Base, a.base) || !slices.Equal(p.SUTXOIDs, etLocalTIDs(a.outs)) || !slices.Equal(p.Inputs, etLocalTIDs(a.inputs)) {
		c.t.Fatal("local ETH F proof and recovery need the exact originally accepted host and calldata")
	}
	return txcore.FullNativePrevious{ID: a.outs[0], Birth: envelope.Context{Universe: c.network.Policy.Instance().Universe, Chain: etFullChain},
		HostTxID: p.HostTxID, Carrier: bytes.Clone(p.Envelope), Base: bytes.Clone(p.Base), Slots: maps.Clone(c.network.Slots)}
}

func (c *compactLive) openETFullMint(q indexapi.Query, a etFullReceipt, v txcore.View, d txcore.EthereumPublicMintDeployment,
	sender, receiver *xapsdk.PersonalKeys, payer ethcommon.Address, wantGas *big.Int) (txcore.FullNativeOpening, etLocalTNote) {
	c.t.Helper()
	p := c.etFullPrevious(q, a)
	m, err := txcore.ParseEthereumFullMint(p.Carrier, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	sp, err := xapsdk.CompactRecipient(sender)
	compactOK(c.t, err)
	rp, err := xapsdk.CompactRecipient(receiver)
	compactOK(c.t, err)
	if p.Birth != v.Context || sender.Universe != v.Context.Universe || receiver.Universe != v.Context.Universe ||
		sp.OwnerRoot == rp.OwnerRoot || sp.View == rp.View || m.Ticker() != d.Terms.Ticker {
		c.t.Fatal("full-private MINT needs a real receiver independent from its native payer")
	}
	base, budget := m.BodyBytes(), c.network.Budget.Bytes
	if _, err := txcore.OpenEthereumFullNativeMintOutput(v, d, base, budget, sender.ViewSecret, sp.OwnerRoot); err == nil {
		c.t.Fatal("the native payer's viewing key must not open the other wallet's F MINT")
	}
	o, err := txcore.OpenEthereumFullNativeMintOutput(v, d, base, budget, receiver.ViewSecret, rp.OwnerRoot)
	compactOK(c.t, err)
	if o.Index != 0 || o.Recipient != rp || len(o.Assets) != 1 || o.Assets[0].Name.Ticker != d.Terms.Ticker || o.Assets[0].Deploy != d.Host ||
		o.Assets[0].Precision != d.Terms.Precision || o.Assets[0].Amount.Cmp(d.Terms.MintAmount) != 0 {
		c.t.Fatal("receiver recovered an issuance different from the actual immutable BTC DEPLOY terms")
	}
	outs := m.Outputs()
	if len(outs) != 2 || len(a.outs) != 2 || len(outs[1].PublicAssets) != 1 || outs[1].PublicAssets[0].Ticker != "gas" ||
		outs[1].PublicAssets[0].Amount.Cmp(wantGas) != 0 {
		c.t.Fatal("full-private MINT lacks its separate exact ordinary Gas return")
	}
	owner, err := txcore.DecodeEthereumEOACondition(etFullChain, outs[1])
	compactOK(c.t, err)
	if ethcommon.Address(owner) != payer {
		c.t.Fatal("the actual F MINT Gas return is not spendable by its native payer")
	}
	return o, etLocalTNote{id: a.outs[1], owner: payer, basket: outs[1].PublicAssets}
}

type etFullTrace struct {
	live             indexapi.View
	deploy           xapsdk.BTCPublicDeploymentSnapshot
	firstMint        string
	ordinaryBusiness envelope.OutPoint
	t                [2]etLocalTAction
	f                [3]etFullReceipt
	keys             [4]*xapsdk.PersonalKeys // fixture-local capabilities only, never in the report
	payer            ethcommon.Address
}

const (
	etFullLocalGas = 525
	etFullPayFee   = 15
)

func (c *compactLive) fundETFull(first indexapi.TransactionResponse, terms asset.PublicDeployTerms, deployment string, ref asset.Ref,
	fundedGas *big.Int) *etFullTrace {
	c.t.Helper()
	pins := etFullProofPins(c.t, c.ethFull)
	q := c.etFullPins(pins)
	source := c.etFullDeploy(q, deployment, terms)
	trace := &etFullTrace{deploy: source, firstMint: first.Actions[0].TxID, payer: ethcommon.HexToAddress(c.ethAddress)}
	a, b, next := etLocalTActor{wallet: c.ethWallet, addr: trace.payer}, etFullActor(c.t, 4), etFullActor(c.t, 5)
	if a.wallet == nil || a.addr == (ethcommon.Address{}) || a.addr == b.addr || b.addr == next.addr || a.addr == next.addr {
		c.t.Fatal("local ETH F needs distinct actual Geth signers")
	}
	u := c.network.Policy.Instance().Universe
	var recipients [4]txcore.Recipient
	for i := range trace.keys {
		trace.keys[i] = compactHDIn(c.t, uint32(i)+3, u)
		var err error
		recipients[i], err = xapsdk.CompactRecipient(trace.keys[i])
		compactOK(c.t, err)
		for j := 0; j < i; j++ {
			if recipients[i].OwnerRoot == recipients[j].OwnerRoot || recipients[i].View == recipients[j].View {
				c.t.Fatal("local ETH F needs distinct receiving capabilities")
			}
		}
	}
	wantChange := new(big.Int).Add(fundedGas, c.etFixtureGas(etFullPayFee+etFullMix.shape().fee))
	wantPaidGas := new(big.Int).Add(wantChange, c.etFixtureGas(etFullPayFee+etFullMint.shape().fee))
	paidGas, business := c.etFullPaidGas(first, etFixtureTransparentTicker, a.addr, wantPaidGas)
	trace.ordinaryBusiness = business
	// Native account fee funding is independent of the existing XAP Gas.
	c.fundETLocalT(b.addr)
	c.fundETLocalT(next.addr)
	trace.t[0] = c.postETLocalT("eth_f_payer_gas", a, a.addr, []etLocalTNote{paidGas}, ref, etFullPayFee)
	q = c.readETLocalT(trace.t[0], ref)
	v := c.etFullView(q, source, ref)
	d := txcore.EthereumPublicMintDeployment{Host: v.NativeDeployments[terms.Ticker], Terms: source.Terms,
		Issued: c.etFullIssued(q, source, trace.firstMint)}
	gas := c.etFullTInput(q, v, trace.t[0].out.id, a)
	ids := []envelope.OutPoint{gas.ID}
	fee := c.etFullQuote(etFullMint, ids, ref)
	change := new(big.Int).Sub(gas.Output.PublicAssets[0].Amount, fee)
	if change.Cmp(wantChange) != 0 {
		c.t.Fatal("F MINT change differs from the funded move budget", change, wantChange)
	}
	seed := etFullSeed(c.t)
	defer clear(seed[:])
	plan, data, signedMint := c.signETPublicMint(q, v, a, d, []txcore.FullNativePublicInput{gas},
		recipients[1], seed, trace.keys[0].SenderRecovery, nil, c.ethFull.Mint())
	if plan.Outputs[0].Tier != txcore.TierFullyHidden || plan.Fee.Cmp(fee) != 0 ||
		plan.Outputs[1].PublicAssets[0].Amount.Cmp(change) != 0 {
		c.t.Fatal("shared issuance plan differs from the independently quoted F payout and Gas change")
	}
	fout := plan.Outputs[0]
	trace.f[0] = c.postETFull(pins, *q.ExpectedView, etFullMint, a, data, ids, terms.Ticker, ref, signedMint)
	q = c.readETFull(pins, trace.f[0], ref)
	v = c.etFullView(q, source, ref)
	c.etLocalTSpent(q, trace.f[0].outs, []bool{false, false})
	f1, changeNote := c.openETFullMint(q, trace.f[0], v, d, trace.keys[0], trace.keys[1], a.addr, wantChange)
	trace.t[1] = c.postETLocalT("eth_f_receiver_gas", a, b.addr, []etLocalTNote{changeNote}, ref, etFullPayFee)
	q = c.readETLocalT(trace.t[1], ref)
	v = c.etFullView(q, source, ref)
	d.Issued = c.etFullIssued(q, source, trace.firstMint, trace.f[0].p.String())
	p := c.etFullPrevious(q, trace.f[0])
	gas = c.etFullTInput(q, v, trace.t[1].out.id, b)
	ids = []envelope.OutPoint{p.ID, gas.ID}
	c.etLocalTSpent(q, ids, []bool{false, false})
	fee = c.etFullQuote(etFullMix, ids, ref)
	if got := new(big.Int).Sub(gas.Output.PublicAssets[0].Amount, fee); got.Cmp(fundedGas) != 0 {
		c.t.Fatal("independent receiver's paid F move misses its Gas budget", got, fundedGas)
	}
	nextSeed := etFullSeed(c.t)
	defer clear(nextSeed[:])
	data, err := c.ethFull.FundedMove().Build(v, d, p, gas, txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids),
		Outputs: []txcore.TieredTransferOutput{fout}, Fee: fee, ExtraFee: new(big.Int)}, f1, trace.keys[1].SpendSecret,
		recipients[2], nextSeed, trace.keys[1].SenderRecovery)
	compactOK(c.t, err)
	trace.f[1] = c.postETFull(pins, *q.ExpectedView, etFullMix, b, data, ids, terms.Ticker, ref)
	c.readETFull(pins, trace.f[1], ref)
	return trace
}

func (c *compactLive) runETFull(first indexapi.TransactionResponse, terms asset.PublicDeployTerms, deployment string, ref asset.Ref) *etFullTrace {
	c.t.Helper()
	trace := c.fundETFull(first, terms, deployment, ref, c.etFixtureGas(etFullLocalGas))
	pins := etFullProofPins(c.t, c.ethFull)
	q := c.etFullPins(pins)
	v := c.etFullView(q, trace.deploy, ref)
	f2 := c.openETFullTransfer(q, trace.f[1], v, trace.keys[2], trace.keys[1], terms.Ticker, terms.MintAmount, c.etFixtureGas(etFullLocalGas))
	p := c.etFullPrevious(q, trace.f[1])
	ids := []envelope.OutPoint{p.ID}
	c.etLocalTSpent(q, ids, []bool{false})
	fee := c.etFullQuote(etFullMove, ids, ref)
	lastSeed := etFullSeed(c.t)
	defer clear(lastSeed[:])
	recipient, err := xapsdk.CompactRecipient(trace.keys[3])
	compactOK(c.t, err)
	data, err := c.ethFull.Move().Build(v, p, txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids),
		Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierFullyHidden, SpendChain: etFullChain}}, Fee: fee, ExtraFee: new(big.Int)},
		f2, trace.keys[2].SpendSecret, recipient, lastSeed, trace.keys[2].SenderRecovery)
	compactOK(c.t, err)
	trace.f[2] = c.postETFull(pins, *q.ExpectedView, etFullMove, etFullActor(c.t, 5), data, ids, terms.Ticker, ref)
	q = c.readETFull(pins, trace.f[2], ref)
	trace.live = *q.ExpectedView
	c.checkETFullEnd(q, trace, trace.deploy, ref)
	return trace
}

func (c *compactLive) checkETFullEnd(q indexapi.Query, r *etFullTrace, d xapsdk.BTCPublicDeploymentSnapshot, ref asset.Ref) {
	c.t.Helper()
	if got := c.etFullIssued(q, d, r.firstMint, r.f[0].p.String()); got.Cmp(d.Terms.Supply) != 0 {
		c.t.Fatal("private transfer changed the original fixed issuance")
	}
	v := c.etFullView(q, d, ref)
	c.openETFullTransfer(q, r.f[2], v, r.keys[3], r.keys[2], d.Terms.Ticker, d.Terms.MintAmount, c.etFixtureGas(375))
	c.etLocalTSpent(q, []envelope.OutPoint{r.t[0].out.id, r.f[0].outs[0], r.f[0].outs[1], r.t[1].out.id, r.f[1].outs[0],
		r.f[2].outs[0], r.ordinaryBusiness}, []bool{true, true, true, true, true, false, false})
}

func (c *compactLive) proveETFullReplay(r *etFullTrace, ref asset.Ref) {
	c.t.Helper()
	pins := etFullProofPins(c.t, c.ethFull)
	q := c.etFullPins(pins)
	if q.ExpectedView.Instance != r.live.Instance || q.ExpectedView.ReplayEpoch == r.live.ReplayEpoch || len(q.ExpectedView.Chains) != len(r.live.Chains) {
		c.t.Fatal("local ETH F replay must be a separate fresh index of the same instance")
	}
	for i, now := range q.ExpectedView.Chains {
		if now.Chain != r.live.Chains[i].Chain || now.Live != r.live.Chains[i].Live {
			c.t.Fatal("fresh local ETH F replay does not see the same native history")
		}
	}
	d := c.etFullDeploy(q, r.deploy.Origin.HostTxID, r.deploy.Terms)
	if d.Origin.TxID != r.deploy.Origin.TxID || d.Origin.Block != r.deploy.Origin.Block || d.TxIndex != r.deploy.TxIndex {
		c.t.Fatal("fresh replay moved the actual Bitcoin deployment")
	}
	for _, a := range r.t {
		block, parent, slot, wei := c.etLocalTNative(a.host, a.raw)
		if block != a.block || parent != a.parent || slot != a.slot || wei.Cmp(a.nativeFee) != 0 || !c.readETLocalT(a, ref).ExpectedView.Equal(*q.ExpectedView) {
			c.t.Fatal("fresh replay changed a real ordinary Gas payment")
		}
	}
	for _, a := range r.f {
		if !c.readETFull(pins, a, ref).ExpectedView.Equal(*q.ExpectedView) {
			c.t.Fatal("fresh replay changed the full-private acceptance cut")
		}
	}
	v := c.etFullView(q, d, ref)
	dep := txcore.EthereumPublicMintDeployment{Host: v.NativeDeployments[d.Terms.Ticker], Terms: d.Terms,
		Issued: c.etFullIssued(q, d, r.firstMint, r.f[0].p.String())}
	c.openETFullMint(q, r.f[0], v, dep, r.keys[0], r.keys[1], r.payer, c.etFixtureGas(etFullLocalGas+etFullPayFee+etFullMix.shape().fee))
	c.openETFullTransfer(q, r.f[1], v, r.keys[2], r.keys[1], d.Terms.Ticker, d.Terms.MintAmount, c.etFixtureGas(etFullLocalGas))
	c.checkETFullEnd(q, r, d, ref)
}

func (r *etFullTrace) report(c *compactLive) map[string]any {
	labels := [...]string{"ethereum_full_mint", "ethereum_first_funded_move", "ethereum_next_owner_move"}
	rows := make([]map[string]any, 0, len(r.f))
	for i, a := range r.f {
		rows = append(rows, map[string]any{"step": labels[i], "ethereum_host": a.host, "block": a.block.Hash,
			"height": a.block.Height, "tx_index": a.slot, "xap_action": a.p.String(), "inputs": etLocalTIDs(a.inputs),
			"outputs": etLocalTIDs(a.outs), "xap_fee": a.fee.String(), "native_eth_fee_wei": a.nativeFee.String()})
	}
	return map[string]any{"replay": "independent fresh sidecar on the same canonical history", "actions": rows,
		"ordinary_gas_payments": etLocalTReport(r.t[:]), "terminal_fixture_basket": map[string]string{r.deploy.Terms.Ticker: r.deploy.Terms.MintAmount.String(), "gas": c.etFixtureGas(375).String()}}
}
