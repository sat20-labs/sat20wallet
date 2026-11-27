package xap_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snchain "github.com/sat20-labs/satoshinet/blockchain"
	snutil "github.com/sat20-labs/satoshinet/btcutil"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

const compactETWarmTip, compactETFeeSat, compactETBTCDepth = 20, 1000, 6

func compactETMode() bool { return os.Getenv("XAP_SDK_ET") == "1" }

func (c *compactLive) etQuery() indexapi.Query {
	c.t.Helper()
	s, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	if !s.Ready || s.Identity.Instance != c.instance {
		c.t.Fatal("E-T indexer view not ready")
	}
	return indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
}

// These two existing service routes return hosted BTC mixed records that the
// SDK's legacy physical-only response validator does not implement. Keep
// the fixture's actual wire checks private here; do not weaken SDK validation
// or use legacy SUTXOs to infer anything about hosted transparent outputs.
func (c *compactLive) etHostedRead(path string, request, result any) error {
	u, err := url.Parse(c.endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Path != "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || (path != "/v1/xap/transaction" && path != "/v1/xap/publication") {
		return indexapi.ErrRequest
	}
	u.Path = path
	wire, err := json.Marshal(request)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(wire))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := etHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, indexapi.MaxBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > indexapi.MaxBytes {
		return indexapi.ErrTooLarge
	}
	if res.StatusCode != http.StatusOK {
		var failure indexapi.ErrorResponse
		if json.Unmarshal(raw, &failure) != nil || failure.Error == nil || !indexapi.KnownCode(failure.Error.Code) ||
			(failure.Error.Code == indexapi.ErrNotFound.Code) != (res.StatusCode == http.StatusNotFound) {
			return fmt.Errorf("invalid owned hosted XAP response (%d)", res.StatusCode)
		}
		return failure.Error
	}
	return json.Unmarshal(raw, result)
}

var etHTTPClient = http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Authenticate the mixed outcome against the fixture's exact H/W, real BTC
// locator and already signature-verified XAP payload. No legacy shape fallback.
func (c *compactLive) etBTCMixedStatus(o compactBTCETHOriginal) (indexapi.TransactionResponse, error) {
	var r indexapi.TransactionResponse
	before, err := c.client.Status(c.ctx)
	if err != nil {
		return r, err
	}
	if !before.Ready || before.Identity.Instance != o.instance || before.Identity.Universe != indexapi.Hex(o.universe) {
		return r, indexapi.ErrNotReady
	}
	q := indexapi.TransactionRequest{HostQuery: indexapi.HostQuery{Instance: o.instance, Chain: c.chain(0), Genesis: btcparams.RegressionNetParams.GenesisHash.String()}, HostTxID: o.hostID.String()}
	if err := c.etHostedRead("/v1/xap/transaction", q, &r); err != nil {
		return r, err
	}
	if err := r.Validate(q); err != nil {
		return r, err
	}
	after, err := c.client.Status(c.ctx)
	if err != nil {
		return r, err
	}
	if !after.Ready || !before.LiveView.Equal(after.LiveView) || r.View != nil && !r.View.Equal(after.LiveView) {
		return r, indexapi.ErrChanged
	}
	if r.XAPState != "pending" && r.XAPState != "accepted" {
		return r, nil // observed no positive mixed action yet
	}
	if r.HostState != "mined" || r.Block == nil || len(r.Actions) != 1 || !bytes.Equal(c.etRawBitcoin(o.hostID.String()), o.raw) {
		return r, indexapi.ErrRequest
	}
	var at string
	regtestRPC(c.t, c.btc, "getblockhash", []any{r.Block.Height}, false, &at)
	a := r.Actions[0]
	if at != r.Block.Hash || a.Index != o.carrier || !bytes.Equal(a.Envelope, o.payload) ||
		len(a.Inputs) != 0 && !slices.Equal(a.Inputs, []string{o.predecessor.String()}) {
		return r, indexapi.ErrChanged
	}
	if r.XAPState == "accepted" && (a.TxID != o.imported.Hash.String() || !slices.Equal(a.SUTXOIDs, []string{o.local.String(), o.imported.String()})) {
		return r, indexapi.ErrRequest
	}
	return r, nil
}

func (c *compactLive) etBegin() {
	c.t.Helper()
	dir, err := filepath.EvalSymlinks(c.dir)
	compactOK(c.t, err)
	socket := filepath.Join(dir, "ascend.sock")
	live := "compact-et-live"
	if c.ethFull != nil {
		live = etFullLiveData
	} else if c.ethSemi != nil {
		live = etSemiLiveData
	}
	c.startWith(boundaryService{data: live, btcPublic: true, ascendSocket: socket})
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	if c.ethFull != nil {
		c.etFullPins(etFullProofPins(c.t, c.ethFull)) // validate before writing the actual enrollment
	}
	_, nodeEnv := c.compactBTCETHSourceEnv(status.Identity, socket)
	nodeBinding, ok := strings.CutPrefix(nodeEnv, "SATOSHINET_RPCTEST_XAP_COMBINED=")
	if !ok || c.tip(1) != compactETWarmTip {
		c.t.Fatal("E-T source enrollment requires the frozen pre-activation SatoshiNet tip")
	}
	safetySave(c.t, filepath.Join(dir, "compact-et-sn-source.json"), []byte(nodeBinding))
	var ready struct {
		Height   uint64 `json:"height"`
		Hash     string `json:"hash"`
		Instance string `json:"instance"`
	}
	deadline := time.Now().Add(7 * time.Minute)
	for ready.Instance == "" && time.Now().Before(deadline) {
		if raw, err := os.ReadFile(filepath.Join(dir, "compact-et-sn-ready.json")); err == nil && json.Unmarshal(raw, &ready) == nil {
			break
		}
		select {
		case <-c.ctx.Done():
			c.t.Fatal(c.ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	var hash string
	regtestRPC(c.t, c.sn, "getblockhash", []any{compactETWarmTip}, false, &hash)
	if ready.Height != compactETWarmTip || hash != ready.Hash || ready.Instance != status.Identity.Instance {
		c.t.Fatal("E-T bound node did not keep the enrolled instance and warm-up block")
	}
	c.waitHeads()
}

func (c *compactLive) etRawBitcoin(h string) []byte {
	c.t.Helper()
	var raw string
	regtestRPC(c.t, c.btc, "getrawtransaction", []any{h, false}, false, &raw)
	b, err := hex.DecodeString(raw)
	compactOK(c.t, err)
	return b
}

func (c *compactLive) etFundedBase(f xapsdk.BitcoinFeeInput) (*btcwire.MsgTx, *btcwire.MsgTx, envelope.OutPoint) {
	c.t.Helper()
	p := btcwire.NewMsgTx(2)
	r := bytes.NewReader(f.PreviousTransaction)
	compactOK(c.t, p.Deserialize(r))
	if r.Len() != 0 || uint64(f.OutputIndex) >= uint64(len(p.TxOut)) || p.TxOut[f.OutputIndex].Value <= compactETFeeSat {
		c.t.Fatal("invalid owned BTC fee input")
	}
	id := envelope.OutPoint{Hash: p.TxHash(), Index: f.OutputIndex}
	base := btcwire.NewMsgTx(2)
	base.AddTxIn(btcwire.NewTxIn(&id, nil, nil))
	out := p.TxOut[f.OutputIndex]
	base.AddTxOut(btcwire.NewTxOut(out.Value-compactETFeeSat, bytes.Clone(out.PkScript)))
	return base, p, id
}

func (c *compactLive) etSendBTC(raw []byte, expected string) {
	c.t.Helper()
	var got string
	regtestRPC(c.t, c.btc, "sendrawtransaction", []any{hex.EncodeToString(raw)}, false, &got)
	if got != expected {
		c.t.Fatal("Bitcoin accepted a different signed transaction")
	}
}

func (c *compactLive) etBTCDepth() []string {
	c.t.Helper()
	d, err := asset.MintDepth(c.chain(0))
	compactOK(c.t, err)
	if d != compactETBTCDepth {
		c.t.Fatal("E-T fixture requires the whitepaper's literal BTC H+6 boundary")
	}
	return c.etGenerateBTC(compactETBTCDepth, c.mining)
}

func (c *compactLive) etGenerateBTC(n int, address string) []string {
	c.t.Helper()
	var hashes []string
	regtestRPC(c.t, c.btc, "generatetoaddress", []any{n, address}, false, &hashes)
	if len(hashes) != n {
		c.t.Fatal("Bitcoin did not reach the exact fixture maturity depth")
	}
	c.waitHeads()
	return hashes
}

// Detach only the just-produced, empty H+6 tip on this owned Bitcoin. H and
// H+1..H+5 stay canonical; this is not a SatoshiNet or original-H rollback.
func (c *compactLive) etDetachEmptyBTCTip(height uint64, tip, parent string) {
	c.t.Helper()
	var got struct {
		Hash, PreviousBlockHash string
		Height                  uint64
		Tx                      []string
	}
	var at string
	regtestRPC(c.t, c.btc, "getblockhash", []any{height}, false, &at)
	regtestRPC(c.t, c.btc, "getblock", []any{tip, 1}, false, &got)
	if c.tip(0) != height || at != tip || got.Hash != tip || got.Height != height || got.PreviousBlockHash != parent || len(got.Tx) != 1 {
		c.t.Fatal("refusing to detach anything other than the owned empty BTC maturity tip")
	}
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{tip}, false, &ignored)
	regtestRPC(c.t, c.btc, "getblockhash", []any{height - 1}, false, &at)
	if c.tip(0) != height-1 || at != parent {
		c.t.Fatal("owned Bitcoin did not move back exactly one maturity block")
	}
	c.waitHeads()
}

func (c *compactLive) etAccepted(chain uint32, h string) indexapi.TransactionResponse {
	c.t.Helper()
	r, err := c.client.TransactionStatus(c.ctx, chain, h)
	compactOK(c.t, err)
	if r.HostState != "mined" || r.Block == nil || r.XAPState != "accepted" || len(r.Actions) != 1 || r.Actions[0].State != "accepted" {
		c.t.Fatalf("expected one canonical accepted XAP action for chain %d host %s, got %s/%s", chain, h, r.HostState, r.XAPState)
	}
	return r
}

// Each short fixed Gas transaction uses a separate actual plain Bitcoin
// input; the SDK signer explicitly disallows recycling carrier change.
func (c *compactLive) etFixedGas() (forDeploy, forH xapsdk.BitcoinFeeInput, ref asset.Ref) {
	c.t.Helper()
	_, parent, _ := c.etFundedBase(xapsdk.BitcoinFeeInput{PreviousTransaction: c.funding[0], OutputIndex: c.fundIndex[0]})
	script := parent.TxOut[c.fundIndex[0]].PkScript
	addr, err := btcutil.NewAddressTaproot(script[2:], &btcparams.RegressionNetParams)
	compactOK(c.t, err)
	var fundIDs [2]string
	for i := range fundIDs {
		regtestRPC(c.t, c.btc, "sendtoaddress", []any{addr.EncodeAddress(), 0.02}, true, &fundIDs[i])
	}
	c.mineBTC(fundIDs[:]...)
	c.waitHeads()
	inputs := []xapsdk.BitcoinFeeInput{{PreviousTransaction: c.funding[0], OutputIndex: c.fundIndex[0]}}
	for _, h := range fundIDs {
		raw := c.etRawBitcoin(h)
		p := btcwire.NewMsgTx(2)
		compactOK(c.t, p.Deserialize(bytes.NewReader(raw)))
		index := -1
		for i, out := range p.TxOut {
			if out.Value == 2_000_000 && bytes.Equal(out.PkScript, script) {
				if index >= 0 {
					c.t.Fatal("ambiguous clean Bitcoin input")
				}
				index = i
			}
		}
		if index < 0 || p.TxHash().String() != h {
			c.t.Fatal("missing fresh clean Bitcoin funding")
		}
		inputs = append(inputs, xapsdk.BitcoinFeeInput{PreviousTransaction: raw, OutputIndex: uint32(index)})
	}
	var mints [2]xapsdk.BitcoinFeeInput
	for i, f := range inputs {
		base, _, _ := c.etFundedBase(f)
		q := c.etQuery()
		var draft *btcwire.MsgTx
		if i == 0 {
			draft, err = c.client.PrepareBitcoinGasDeploy(c.ctx, q, c.network, base)
		} else {
			draft, err = c.client.PrepareBitcoinGasMint(c.ctx, q, c.network, base, 0)
		}
		compactOK(c.t, err)
		signed, err := c.client.SignRegtestBitcoinGas(c.ctx, q, c.network, c.signer, draft, []xapsdk.BitcoinFeeInput{f},
			xapsdk.BitcoinFeeBudget{FeeSat: compactETFeeSat, MaxFeeSat: compactETFeeSat, MinChangeSat: 100_000})
		compactOK(c.t, err)
		h := signed.HostTxID()
		c.etSendBTC(signed.Bytes(), h)
		c.mineBTC(h)
		c.waitHeads()
		result := c.etAccepted(c.chain(0), h)
		if i == 0 {
			c.etBTCDepth() // deployment must mature before either MINT
			continue
		}
		if !slices.Equal(result.Actions[0].SUTXOIDs, []string{h + ":0"}) || !bytes.Equal(c.etRawBitcoin(h), signed.Bytes()) {
			c.t.Fatal("fixed Gas MINT did not create the exact signed physical BTC output")
		}
		mints[i-1] = xapsdk.BitcoinFeeInput{PreviousTransaction: signed.Bytes(), OutputIndex: 0}
	}
	c.etBTCDepth() // both actual MINT outputs become eligible
	btc := c.chain(0)
	name, err := c.client.ResolveName(c.ctx, indexapi.NameRequest{Query: c.etQuery(), Name: "xap:f:gas", Chain: &btc})
	compactOK(c.t, err)
	if name.ID != indexapi.Hex(c.network.Policy.AssetKey()) || name.Naming == nil {
		c.t.Fatal("fixed Gas deployment was not resolved in the bound instance")
	}
	r, err := indexapi.DecimalUint(name.Naming.Ref)
	compactOK(c.t, err)
	return mints[0], mints[1], asset.Ref(r)
}

func (c *compactLive) etDeployBusiness(f xapsdk.BitcoinFeeInput, terms asset.PublicDeployTerms) string {
	c.t.Helper()
	base, previous, id := c.etFundedBase(f)
	inputs := []xapsdk.BitcoinFeeInput{f}
	ids := []envelope.OutPoint{id}
	facts, err := c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, c.etQuery(), c.network, base, inputs, ids, c.signer)
	compactOK(c.t, err)
	p := facts.Previous[0]
	fee, err := facts.TermsView.Policy.QuoteTiered(envelope.Deploy, c.chain(0), facts.TermsView.Height, ids, compactBTCETHFeeInput(p),
		[]txcore.TieredFeeRecord{{Tier: p.Output.Tier, SpendChain: p.Output.SpendChain, Entries: 1}}, new(big.Int))
	compactOK(c.t, err)
	change := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: c.chain(0), PublicCondition: p.Output.PublicCondition,
		PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: new(big.Int).Sub(p.Output.PublicAssets[0].Amount, fee)}}}
	vout := uint32(0)
	draft, err := xapsdk.BuildRegtestBitcoinPublicDeploy(base, terms, facts.TermsView, c.network.Budget, facts.Previous,
		&change, &vout, c.signer, inputs, facts.Snapshot, facts.HostFacts, compactETFeeSat)
	compactOK(c.t, err)
	signed := c.signETFunder(draft, previous, id)
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	if !c.etQuery().ExpectedView.Equal(facts.Snapshot) {
		c.t.Fatal("paid DEPLOY's authenticated inputs changed during signing")
	}
	h := signed.TxHash().String()
	c.etSendBTC(raw.Bytes(), h)
	hash := c.mineBTC(h)
	c.waitHeads()
	r := c.etAccepted(c.chain(0), h)
	pID, err := indexapi.ParseTxID(r.Actions[0].TxID)
	compactOK(c.t, err)
	c.etBTCDepth() // normal non-Gas DEPLOY needed by the actual first ETH MINT
	typed, err := c.client.ReadBTCPublicDeployment(c.ctx, c.etQuery(), pID, c.network)
	compactOK(c.t, err)
	if typed.Origin.HostTxID != h || typed.Origin.Block.Hash != hash || typed.Terms.Ticker != terms.Ticker ||
		typed.Terms.SelfMint || typed.Terms.MintChain != c.chain(2) || typed.Terms.MintAmount.Cmp(terms.MintAmount) != 0 {
		c.t.Fatal("actual typed paid deployment does not authorize the planned first ETH mint")
	}
	return h
}

func (c *compactLive) etRegistration(h string) snchain.DevXAPCombinedRegistrationRead {
	c.t.Helper()
	var got snchain.DevXAPCombinedRegistrationRead
	regtestRPC(c.t, c.sn, "getxapcombinedregistration", []any{h}, false, &got)
	return got
}

func (c *compactLive) etRejectRegistration(o compactBTCETHOriginal, mismatch bool) {
	c.t.Helper()
	want := "development XAP registration evidence unavailable"
	if mismatch {
		o.ethLock = bytes.Clone(o.ethLock)
		o.ethLock[len(o.ethLock)-1] ^= 1 // valid shape and wrong original EOA
		want = "D3 does not match the original transparent BTC-to-ETH XAP route"
	}
	tx, err := o.registration()
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	var got string
	rejected := regtestRPCOutcome(c.t, c.sn, "sendrawtransaction", []any{hex.EncodeToString(raw.Bytes()), false}, false, &got)
	var pool []string
	regtestRPC(c.t, c.sn, "getrawmempool", []any{false}, false, &pool)
	if rejected == nil || !strings.Contains(rejected.Message, want) || slices.Contains(pool, tx.TxHash().String()) || c.etRegistration(o.hostID.String()).Registration != nil {
		c.t.Fatal("negative R was not rejected at the intended source/D3 boundary")
	}
}

// Only actual queued work may trigger scheduled RegNet PoS v2. No discrete
// generate, artificial confirmation, candidate submission or fake Bootstrap.
func (c *compactLive) etMineSN(parent uint64, txID string, txRaw []byte) string {
	c.t.Helper()
	var ignored any
	regtestRPC(c.t, c.sn, "setgenerate", []any{true, 1}, false, &ignored)
	c.boundaryWait(func() bool { return c.tip(1) > parent })
	regtestRPC(c.t, c.sn, "setgenerate", []any{false, 0}, false, &ignored)
	if c.tip(1) != parent+1 {
		c.t.Fatal("expected one scheduled PoS block after the exact parent")
	}
	var hash, raw string
	regtestRPC(c.t, c.sn, "getblockhash", []any{parent + 1}, false, &hash)
	regtestRPC(c.t, c.sn, "getblock", []any{hash, 0}, false, &raw)
	rawBytes, err := hex.DecodeString(raw)
	compactOK(c.t, err)
	var block snwire.MsgBlock
	r := bytes.NewReader(rawBytes)
	compactOK(c.t, block.Deserialize(r))
	if r.Len() != 0 || block.BlockHash().String() != hash || len(block.Transactions) != 2 ||
		block.Transactions[1].TxHash().String() != txID || len(block.Transactions[0].TxIn[0].Witness) != 2 {
		c.t.Fatal("SatoshiNet PoS v2 did not include exact named work")
	}
	compactOK(c.t, snchain.ValidatePOSWitnessCommitment(snutil.NewBlock(&block), false))
	var rawTx bytes.Buffer
	compactOK(c.t, block.Transactions[1].Serialize(&rawTx))
	if !bytes.Equal(rawTx.Bytes(), txRaw) {
		c.t.Fatal("PoS v2 modified the exact witnessed native transaction")
	}
	return hash
}

func (c *compactLive) etPendingOriginal(o compactBTCETHOriginal, h uint64, hash string, btcTip, snTip uint64) {
	c.t.Helper()
	btc, sn := c.chain(0), c.chain(1)
	if c.tip(0) != btcTip || c.tip(1) != snTip {
		c.t.Fatal("owned chains are not at the exact independent maturity cut")
	}
	var btcHash, snHash string
	regtestRPC(c.t, c.btc, "getblockhash", []any{btcTip}, false, &btcHash)
	regtestRPC(c.t, c.sn, "getblockhash", []any{snTip}, false, &snHash)
	atCut := func(v indexapi.View) bool {
		b, bok := v.Tip(btc)
		s, sok := v.Tip(sn)
		return bok && sok && b == (indexapi.Frontier{Height: int64(btcTip), Hash: btcHash}) && s == (indexapi.Frontier{Height: int64(snTip), Hash: snHash})
	}
	c.boundaryWait(func() bool {
		status, err := c.client.Status(c.ctx)
		return err == nil && status.Ready && atCut(status.LiveView)
	})
	cut, err := c.etBTCMixedStatus(o)
	compactOK(c.t, err)
	if cut.HostState != "mined" || cut.XAPState != "pending" || cut.View == nil || !atCut(*cut.View) || cut.Block == nil || cut.Block.Height != h || cut.Block.Hash != hash ||
		len(cut.Actions) != 1 || cut.Actions[0].Reason != "awaiting_source" || len(cut.Actions[0].SUTXOIDs) != 0 || cut.Actions[0].TxID != "" {
		c.t.Fatal("original H must remain canonically included but economically pending at this cut")
	}
	for _, chain := range cut.View.Chains {
		if chain.Chain == btc && (chain.Live.Height != int64(btcTip) || chain.Mature.Height != int64(btcTip)-compactETBTCDepth) {
			c.t.Fatal("effective BTC view does not show the literal mature frontier")
		}
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: cut.View}
	for _, id := range []envelope.OutPoint{o.local, o.imported} {
		var publication indexapi.PublicationResponse
		err := c.etHostedRead("/v1/xap/publication", indexapi.PublicationRequest{Query: q, SUTXOID: id.String()}, &publication)
		if !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("pending original must be authoritatively absent, not unsupported: %s (%v)", id.String(), err)
		}
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: []string{o.predecessor.String()}})
	compactOK(c.t, err)
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: btc, Height: h, BlockHash: hash, Limit: indexapi.MaxItems})
	compactOK(c.t, err)
	if spent.Items[0].Spent || page.Fee != nil || len(page.Actions) != 0 {
		c.t.Fatal("premature combined registration credited a leg, debited the XAP input or accrued a fee")
	}
}

func (c *compactLive) etETHOriginal(o compactBTCETHOriginal, accepted indexapi.TransactionResponse, btcSlot uint32) {
	c.t.Helper()
	if accepted.XAPState != "accepted" || accepted.View == nil || accepted.Block == nil {
		c.t.Fatal("confirmed import has no current canonical outcome")
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: accepted.View}
	pos, err := sutxo.BirthPosition(accepted.Block.Height, uint64(btcSlot))
	compactOK(c.t, err)
	outputs := []string{o.local.String(), o.imported.String()}
	for i, id := range outputs {
		var n indexapi.PublicationResponse
		compactOK(c.t, c.etHostedRead("/v1/xap/publication", indexapi.PublicationRequest{Query: q, SUTXOID: id}, &n))
		if !n.Current || n.System || !n.View.Equal(*q.ExpectedView) || n.Chain != c.chain(0) || n.HostTxID != o.hostID.String() ||
			n.SUTXOID != id || n.TxID != o.imported.Hash.String() || n.Position != strconv.FormatUint(pos, 10) || n.Block != *accepted.Block ||
			n.Output != uint32(i) || !slices.Equal(n.SUTXOIDs, outputs) || !bytes.Equal(n.Envelope, o.payload) ||
			len(n.Inputs) != 0 && !slices.Equal(n.Inputs, []string{o.predecessor.String()}) {
			c.t.Fatal("confirmed import did not publish the exact original BTC output position and route")
		}
	}
	prior, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(0), IDs: []string{o.predecessor.String()}})
	compactOK(c.t, err)
	foreign, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(2), IDs: []string{o.imported.String()}})
	compactOK(c.t, err)
	if !prior.Items[0].Spent || foreign.Items[0].Spent {
		c.t.Fatal("confirmed import did not debit BTC Gas once and leave the original ETH output unspent")
	}
}

func (c *compactLive) etPaidMint(o compactBTCETHOriginal, terms asset.PublicDeployTerms, ref asset.Ref) (home string, fee, nativeFee *big.Int) {
	c.t.Helper()
	eth := c.chain(2)
	xctx := envelope.Context{Universe: o.universe, Chain: eth}
	ids := []envelope.OutPoint{o.imported}
	gasOut := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: o.ethLock,
		PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: o.ethGas}}}
	prev := compactBTCETHFeeInput(txcore.SemiPrevious{ID: o.imported, Context: c.network.Policy.Instance(), Num: o.imported.Index, Output: gasOut})
	public := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: eth, Entries: 1}
	fee, err := c.network.Policy.Fees(ref).QuoteTiered(envelope.Mint, eth, c.feeHeight(eth), ids, prev, []txcore.TieredFeeRecord{public, public}, new(big.Int))
	compactOK(c.t, err)
	change := gasOut
	change.PublicAssets = []txcore.TieredPublicAsset{{Ticker: "gas", Amount: new(big.Int).Sub(o.ethGas, fee)}}
	if change.PublicAssets[0].Amount.Sign() <= 0 {
		c.t.Fatal("insufficient Gas for the exact paid mint with change")
	}
	payer := ethcommon.HexToAddress(c.ethAddress)
	recipientWallet := satwallet.NewInternalWalletWithMnemonic(personalTestMnemonic, "", &btcparams.RegressionNetParams)
	if recipientWallet == nil {
		c.t.Fatal("missing owned ETH recipient")
	}
	recipientWallet.SetSubAccount(4)
	to, err := recipientWallet.GetEthereumAddress()
	compactOK(c.t, err)
	if !ethcommon.IsHexAddress(to) || ethcommon.HexToAddress(to) == payer {
		c.t.Fatal("E-T requires the independent fixture EOA as mint recipient")
	}
	// The slot tracer requires an actual account object with a balance.
	// A trivial, ordinary dev faucet transfer creates the independent EOA
	// before the mint without any XAP output or proxy contract.
	var faucets []string
	regtestRPC(c.t, c.eth, "eth_accounts", []any{}, false, &faucets)
	if len(faucets) != 1 {
		c.t.Fatal("expected the one owned Geth development faucet")
	}
	var funded string
	regtestRPC(c.t, c.eth, "eth_sendTransaction", []any{map[string]any{"from": faucets[0], "to": to, "value": "0x1", "gas": "0x5208"}}, false, &funded)
	funding := c.ethReceipt(funded)
	var nonce, code, balance string
	regtestRPC(c.t, c.eth, "eth_getCode", []any{to, funding.BlockNumber}, false, &code)
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{to, funding.BlockNumber}, false, &balance)
	if code != "0x" || ethQuantity(c.t, balance) != 1 {
		c.t.Fatal("owned test recipient lacks the expected ordinary EOA prestate")
	}
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{c.ethAddress, "pending"}, false, &nonce)
	chainID, maxFee := big.NewInt(1337), big.NewInt(5_000_000_000_000_000)
	unsigned, err := xapsdk.BuildEthereumPaidMint(xctx, chainID, to, terms.Ticker, ids, &change,
		xapsdk.EthereumFeeBudget{Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: maxFee}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	intent, err := unsigned.MarshalBinary()
	compactOK(c.t, err)
	raw, err := c.ethWallet.SignEthereumTransaction(walletcommon.EthereumSignRequest{UnsignedTransaction: intent, ChainID: chainID,
		From: c.ethAddress, MaxFeeWei: maxFee})
	compactOK(c.t, err)
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	signer := ethtypes.NewLondonSigner(chainID)
	from, err := ethtypes.Sender(signer, &signed)
	compactOK(c.t, err)
	parsed, err := txcore.ParseEthereumPaidMint(signed.Data(), eth, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if from != payer || signed.Type() != ethtypes.DynamicFeeTxType || signer.Hash(&signed) != signer.Hash(unsigned) || signed.Value().Sign() != 0 ||
		signed.To() == nil || *signed.To() != ethcommon.HexToAddress(to) || parsed.Ticker != terms.Ticker || !slices.Equal(parsed.GasInputs, ids) {
		c.t.Fatal("signed EIP-1559 mint did not preserve the exact original P:n, payer or recipient")
	}
	regtestRPC(c.t, c.eth, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(raw)}, false, &home)
	if home != signed.Hash().Hex() {
		c.t.Fatal("Geth did not accept the exact signed paid MINT")
	}
	receipt := c.ethReceipt(home)
	used, price := ethQuantity(c.t, receipt.GasUsed), ethQuantity(c.t, receipt.EffectiveGasPrice)
	var included struct {
		Hash, BlockHash, BlockNumber, From, To, Input string
		TransactionIndex                              string `json:"transactionIndex"`
	}
	regtestRPC(c.t, c.eth, "eth_getTransactionByHash", []any{home}, false, &included)
	if included.Hash != home || receipt.TransactionHash != home || included.BlockHash != receipt.BlockHash ||
		included.BlockNumber != receipt.BlockNumber || included.TransactionIndex != receipt.TransactionIndex ||
		ethcommon.HexToAddress(included.From) != payer || ethcommon.HexToAddress(included.To) != *signed.To() || included.Input != "0x"+hex.EncodeToString(signed.Data()) ||
		used == 0 || price == 0 {
		c.t.Fatal("actual successful Ethereum receipt does not match the signed payer, calldata and inclusion slot")
	}
	nativeFee = new(big.Int).Mul(new(big.Int).SetUint64(used), new(big.Int).SetUint64(price))
	if nativeFee.Cmp(maxFee) > 0 {
		c.t.Fatal("actual Ethereum native fee exceeded the independently signed cap")
	}
	c.waitHeads()
	p, err := parsed.HostedTxHash(xctx, strings.TrimPrefix(home, "0x"))
	compactOK(c.t, err)
	c.etMintOutcome(o, terms, home, p.String(), strings.TrimPrefix(receipt.BlockHash, "0x"), fee)
	return home, fee, nativeFee
}

func (c *compactLive) etMintOutcome(o compactBTCETHOriginal, terms asset.PublicDeployTerms, h, p, blockHash string, fee *big.Int) indexapi.TransactionResponse {
	c.t.Helper()
	eth := c.chain(2)
	r := c.etAccepted(eth, h)
	a := r.Actions[0]
	if r.Block.Hash != blockHash || a.TxID != p || !slices.Equal(a.Inputs, []string{o.imported.String()}) ||
		!slices.Equal(a.SUTXOIDs, []string{p + ":0", p + ":1"}) {
		c.t.Fatal("canonical ETH XAP result differs from the exact paid MINT and its original P:n")
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: r.View}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: eth, IDs: []string{o.imported.String()}})
	compactOK(c.t, err)
	if !spent.Items[0].Spent {
		c.t.Fatal("paid MINT did not consume the original ETH Gas")
	}
	for i, id := range a.SUTXOIDs {
		n, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id})
		compactOK(c.t, err)
		if !n.Current || n.Chain != eth || n.HostTxID != strings.TrimPrefix(h, "0x") || n.Block != *r.Block ||
			n.TxID != p || n.Output != uint32(i) || !bytes.Equal(n.Envelope, a.Envelope) {
			c.t.Fatal("paid MINT did not create the current batch and change publications")
		}
	}
	// The MINT body uses an empty minted slot; its batch comes from the
	// separately verified accepted DEPLOY terms, not a legacy SUTXO amount.
	mint, err := txcore.ParseEthereumPaidMint(a.Envelope, eth, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if mint.Ticker != terms.Ticker || mint.Change == nil || !bytes.Equal(mint.Change.PublicCondition, o.ethLock) || len(mint.Change.PublicAssets) != 1 ||
		mint.Change.PublicAssets[0].Ticker != "gas" || mint.Change.PublicAssets[0].Amount.Cmp(new(big.Int).Sub(o.ethGas, fee)) != 0 {
		c.t.Fatal("accepted hosted MINT changed the authorized issuer or exact transparent Gas change")
	}
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: eth, Height: r.Block.Height, BlockHash: r.Block.Hash, Limit: indexapi.MaxItems})
	compactOK(c.t, err)
	if !page.Done || len(page.Actions) != 1 || page.Actions[0].TxID != p || !bytes.Equal(page.Actions[0].Envelope, a.Envelope) ||
		page.Fee == nil || page.Fee.Amount != fee.String() || page.Fee.OriginHash != r.Block.Hash || page.Fee.OriginHeight != r.Block.Height {
		c.t.Fatal("XAP Gas was not charged exactly once at the paid MINT's original Ethereum block")
	}
	return r
}

func (c *compactLive) runCompactET() {
	c.t.Helper()
	c.etBegin()
	deployMint, hostMint, ref := c.etFixedGas()
	terms := asset.PublicDeployTerms{Ticker: "walletetlive", Precision: 2, Supply: big.NewInt(250), MintAmount: big.NewInt(125), MintChain: c.chain(2)}
	deployment := c.etDeployBusiness(deployMint, terms)
	o := c.prepareBTCETHCombinedOriginal(hostMint, compactETFeeSat, big.NewInt(100))
	h := o.hostID.String()
	c.etRejectRegistration(o, false) // same R; no BTC confirmation/proof exists yet
	c.etSendBTC(o.raw, h)
	hash := c.mineBTC(h)
	height := c.tip(0)
	c.waitHeads()
	c.etPendingOriginal(o, height, hash, height, compactETWarmTip)
	c.etRejectRegistration(o, true) // genuine source, incorrect D3 EOA
	r, btcSlot := c.submitBTCETHCombinedRegistration(o, height, hash)
	var regRaw bytes.Buffer
	compactOK(c.t, r.Serialize(&regRaw))
	rID := r.TxHash().String()
	var pool map[string]struct{ Fee float64 }
	regtestRPC(c.t, c.sn, "getrawmempool", []any{true}, false, &pool)
	desc, found := pool[rID]
	var utxo *json.RawMessage
	regtestRPC(c.t, c.sn, "gettxout", []any{rID, 0, true}, false, &utxo)
	if !found || len(pool) != 1 || desc.Fee != 0 || utxo != nil || c.etRegistration(h).Registration != nil {
		c.t.Fatal("R was not fee-free, exposed an intermediate UTXO, or an unconfirmed receipt")
	}
	rHeight := c.tip(1) + 1
	rHash := c.etMineSN(rHeight-1, rID, regRaw.Bytes())
	read := c.etRegistration(h)
	e := read.Registration
	if e == nil || read.TipHeight != int32(rHeight) || read.TipHash != rHash || e.Universe != indexapi.Hex(o.universe) ||
		uint32(e.OriginChain) != c.chain(0) || uint32(e.DestinationChain) != c.chain(2) || e.OriginHostTxID != h || e.OriginWTxID != o.witness.String() ||
		e.OriginBlockHash != hash || uint64(e.OriginHeight) != height || e.OriginTxIndex != btcSlot || e.XAPTxID != o.imported.Hash.String() ||
		e.XAPVout != o.imported.Index || e.PayScript != hex.EncodeToString(o.ethLock) || e.RegistrationTxID != rID || e.RegistrationWTxID != r.WitnessHash().String() ||
		e.RegistrationHeight != int32(rHeight) || e.RegistrationBlockHash != rHash || e.RegistrationTxIndex != 1 || e.ConfirmationBlockHash != "" {
		c.t.Fatal("canonical R differs from the signed BTC original and its exact registration slot")
	}
	regtestRPC(c.t, c.sn, "gettxout", []any{rID, 0, false}, false, &utxo)
	if utxo != nil {
		c.t.Fatal("canonical R created an intermediate UTXO")
	}
	maturity := c.etBTCDepth() // BTC ready without the separate R+1 condition
	if c.tip(1) != rHeight {
		c.t.Fatal("E-T D-1 not observed at the exact SatoshiNet boundary")
	}
	c.etPendingOriginal(o, height, hash, height+6, rHeight)
	c.etDetachEmptyBTCTip(height+6, maturity[5], maturity[4])
	tickRaw, tickID := c.submitSNFundingTick()
	confirm := c.etMineSN(rHeight, tickID, tickRaw)
	c.waitHeads()
	read = c.etRegistration(h)
	if read.Registration == nil || read.TipHeight != int32(rHeight+1) || read.TipHash != confirm || read.Registration.RegistrationTxID != rID ||
		read.Registration.ConfirmationBlockHash != confirm {
		c.t.Fatal("E-T D was not bound to the actual R+1 block")
	}
	c.etPendingOriginal(o, height, hash, height+5, rHeight+1) // R+1 ready without BTC H+6
	var newAddress string
	regtestRPC(c.t, c.btc, "getnewaddress", []any{}, true, &newAddress)
	newMaturity := c.etGenerateBTC(1, newAddress)[0]
	if newMaturity == maturity[5] || c.tip(0) != height+6 {
		c.t.Fatal("both conditions were not first satisfied at the replacement BTC H+6")
	}
	c.boundaryWait(func() bool {
		status, err := c.etBTCMixedStatus(o)
		return err == nil && status.XAPState == "accepted"
	})
	c.waitHeads()
	accepted, err := c.etBTCMixedStatus(o)
	compactOK(c.t, err)
	if accepted.XAPState != "accepted" || accepted.Block == nil || accepted.Block.Height != height || accepted.Block.Hash != hash || len(accepted.Actions) != 1 ||
		!slices.Equal(accepted.Actions[0].SUTXOIDs, []string{o.local.String(), o.imported.String()}) || accepted.Actions[0].TxID != o.imported.Hash.String() {
		c.t.Fatal("registration replaced original H:0 or P:n with a new entitlement")
	}
	c.etETHOriginal(o, accepted, btcSlot)
	eth, fee, nativeFee := c.etPaidMint(o, terms, ref)
	first := c.etAccepted(c.chain(2), eth)
	var local []etLocalTAction
	var full *etFullTrace
	if checkETLocalTMode(c.t) {
		local = c.runETLocalT(first, terms, deployment, ref)
	}
	cold := "compact-et-cold"
	if c.ethFull != nil {
		full = c.runETFull(first, terms, deployment, ref)
		cold = etFullColdData
	}
	var semiReplay func(*compactLive) map[string]any
	if c.ethSemi != nil {
		semiReplay = c.ethSemi.run(c, deployment, eth, ref)
		if semiReplay == nil {
			c.t.Fatal("local ETH M did not retain the actual named replay trace")
		}
		cold = etSemiColdData
	}
	c.stop() // A fresh reader rebuilds these accepted actions from native history.
	c.startWith(boundaryService{data: cold, btcPublic: true})
	c.boundaryWait(func() bool {
		status, err := c.client.TransactionStatus(c.ctx, c.chain(2), eth)
		return err == nil && status.XAPState == "accepted"
	})
	c.etMintOutcome(o, terms, eth, first.Actions[0].TxID, first.Block.Hash, fee)
	report := map[string]any{"scope": "BTC -> SatoshiNet registration -> ETH first paid mint; independent empty replay",
		"instance": c.instance, "deployment_btc": deployment, "btc_host": h, "btc_wtxid": o.witness.String(), "btc_block": hash,
		"btc_height": height, "btc_slot": btcSlot, "original": o.imported.String(), "registration": rID, "registration_block": rHash,
		"registration_height": rHeight, "confirmation_block": confirm, "btc_detached_maturity_tip": maturity[5], "btc_final_maturity_tip": newMaturity,
		"ethereum_host": eth, "ethereum_block": first.Block.Hash,
		"ethereum_action": first.Actions[0].TxID, "native_eth_fee_wei": nativeFee.String(), "xap_mint_fee": fee.String(),
		"mint_batch_from_deploy_terms": terms.MintAmount.String()}
	if len(local) != 0 {
		c.proveETLocalTReplay(local, ref)
		report["eth_local_t"] = etLocalTReport(local)
	}
	if full != nil {
		c.proveETFullReplay(full, ref)
		report["eth_local_f"] = full.report()
	}
	if semiReplay != nil {
		report["eth_local_m"] = semiReplay(c)
	}
	data, err := json.MarshalIndent(report, "", "  ")
	compactOK(c.t, err)
	safetySave(c.t, filepath.Join(c.dir, "compact-et-report.json"), data)
	c.stop()
}
