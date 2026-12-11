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
	"reflect"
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
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

const compactETWarmTip, compactETFeeSat, compactETBTCDepth = 20, 1000, 6
const compactETMaxBTCBatches = 11
const etFixtureFundingWhole = 1000
const etFixtureTransparentTicker = "walletetlive"

func etGasBatches() int {
	if *btcBasketCase {
		return 3
	}
	if compactETPrivateBTCMints() {
		return 6
	}
	if os.Getenv(etLocalTEnv) == "1" {
		return 3
	}
	return 2
}

// Test amounts are whole GAS at the active initial tariff, converted to
// the pinned asset precision. Never confuse coefficients with whole GAS.
func (c *compactLive) etFixtureGas(whole int64) *big.Int {
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(c.network.Policy.Precision())), nil)
	return scale.Mul(scale, big.NewInt(whole))
}

func compactETMode() bool { return os.Getenv("XAP_SDK_ET") == "1" }

// Direct BTC M/F minting uses the same ordinary public ledger and real
// three-host environment. The optional profiles are provisioned at setup.
func compactETPrivateBTCMints() bool {
	return compactETMode() && os.Getenv("XAP_SDK_ET_BTC_PRIVATE_MINTS") == "1"
}

func (c *compactLive) etQuery() indexapi.Query {
	c.t.Helper()
	var view indexapi.View
	c.boundaryWait(func() bool {
		s, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		if s.Identity.Instance != c.instance {
			c.t.Fatal("E-T indexer changed its instance")
		}
		view = s.LiveView
		return s.Ready
	})
	return indexapi.Query{Scope: indexapi.Live, ExpectedView: &view}
}

// Re-read at the same canonical heads when a stable or maturity frontier
// advances between two wallet reads. A reorg or a restart invalidates the case.
func currentWalletCut(c *compactLive, at indexapi.Query) indexapi.Query {
	c.t.Helper()
	q := c.etQuery()
	checkWalletHeads(c, at.ExpectedView, q.ExpectedView)
	return q
}

func checkWalletHeads(c *compactLive, prev, now *indexapi.View) {
	c.t.Helper()
	advanced := func(old, next indexapi.Frontier) bool {
		return next.Height > old.Height || next == old
	}
	if prev == nil || now == nil || now.Instance != prev.Instance || now.ReplayEpoch != prev.ReplayEpoch ||
		!slices.EqualFunc(now.Chains, prev.Chains, func(a, b indexapi.ChainView) bool {
			return a.Chain == b.Chain && a.Live == b.Live &&
				advanced(b.Mature, a.Mature) && advanced(b.Stable, a.Stable)
		}) {
		c.t.Fatal("wallet canonical heads or replay epoch changed during preparation")
	}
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

func (c *compactLive) etBroadcast(chain uint32, raw []byte, host string) {
	c.t.Helper()
	reply, err := c.client.BroadcastRaw(c.ctx, chain, raw, host)
	compactOK(c.t, err)
	if reply.Result != "submitted" || reply.HostTxID != strings.TrimPrefix(host, "0x") {
		c.t.Fatalf("XAP Indexer submission on chain %d for %s: %s %s", chain, host, reply.Result, reply.HostTxID)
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
	// A temporary retreat below the previously observed stable frontier
	// withdraws the effective view. It cannot authorize deleting that
	// frontier without positive replacement evidence. Do not demand a
	// ready H+5 view until the competing tip restores the required depth.
	c.boundaryWait(func() bool {
		status, err := c.client.Status(c.ctx)
		return err == nil && !status.Ready
	})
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

// Check the actual fixed deployment carrier and hosted identity before minting.
func (c *compactLive) checkFixedGasDeployBase(raw []byte, a indexapi.CarrierResult) {
	c.t.Helper()
	host := btcwire.NewMsgTx(2)
	r := bytes.NewReader(raw)
	compactOK(c.t, host.Deserialize(r))
	if r.Len() != 0 || uint64(a.Index) >= uint64(len(host.TxOut)) || len(a.SUTXOIDs) != 0 {
		c.t.Fatal("invalid fixed Gas DEPLOY host or output links")
	}
	h := host.TxHash()
	ctx := c.network.Policy.Instance()
	payload, found, err := chainindex.OPReturn(host.TxOut[a.Index].PkScript, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if !found || !bytes.Equal(payload, a.Envelope) {
		c.t.Fatal("fixed Gas DEPLOY must retain its actual host carrier")
	}
	env, err := envelope.Decode(payload, c.network.Budget.Bytes)
	compactOK(c.t, err)
	p, err := txcore.CheckBTCGasDeployBase(env, ctx, h, a.Base, c.network.Budget)
	compactOK(c.t, err)
	if p == h || a.TxID != p.String() {
		c.t.Fatal("fixed Gas DEPLOY identity must be the canonical hosted Base")
	}
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: c.etQuery(), TxID: p.String()})
	compactOK(c.t, err)
	if origin.HostTxID != h.String() || origin.Chain != ctx.Chain {
		c.t.Fatal("fixed Gas DEPLOY origin must retain the actual native H")
	}
}

// Assert the canonical identity against the final Bitcoin original and the
// fixture's pinned fixed deployment, not the amounts returned by Indexer.
func (c *compactLive) checkFixedGasMintBase(raw []byte, a indexapi.CarrierResult) {
	c.t.Helper()
	host := btcwire.NewMsgTx(2)
	r := bytes.NewReader(raw)
	compactOK(c.t, host.Deserialize(r))
	if r.Len() != 0 {
		c.t.Fatal("trailing fixed Gas MINT host bytes")
	}
	h := host.TxHash()
	ctx := c.network.Policy.Instance()
	d := c.manifest.Gas.Registration.Definition
	tx, err := txcore.ReconstructBTCGasMintTransaction(ctx, host.TxOut, a.Index, c.network.Budget.Bytes)
	compactOK(c.t, err)
	frame, err := tx.BuildFrame(nil, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	p, err := tx.HostedTxHash(ctx, ctx.Chain, h.String(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	if p == h || a.TxID != p.String() || !bytes.Equal(a.Base, frame.BaseBytes()) ||
		len(tx.TxIn) != 0 || len(tx.TxData) != 14 || !bytes.Equal(tx.TxData[:6], []byte{0x85, 0x48, 3, 'g', 'a', 's'}) ||
		len(tx.TxOut) != 1 || len(tx.TxOut[0].Assets) != 1 || tx.TxOut[0].Assets[0].Amount.Precision != int(d.Precision) ||
		tx.TxOut[0].Assets[0].Amount.Value.Cmp(d.MintAmount) != 0 {
		c.t.Fatal("fixed Gas MINT identity must be the canonical hosted Base")
	}
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: c.etQuery(), TxID: p.String()})
	compactOK(c.t, err)
	if origin.HostTxID != h.String() || origin.Chain != ctx.Chain {
		c.t.Fatal("fixed Gas MINT origin must retain the actual native H")
	}
}

// Each short fixed Gas transaction uses a separate actual plain Bitcoin
// input; the SDK signer explicitly disallows recycling carrier change.
func (c *compactLive) etFixedGas() (forDeploy, forH xapsdk.BitcoinFeeInput, ref asset.Ref) {
	c.t.Helper()
	mints, ref := c.etFixedGasBatches(2)
	return mints[0], mints[1], ref
}

func (c *compactLive) etFixedGasBatches(count int) ([]xapsdk.BitcoinFeeInput, asset.Ref) {
	return c.fundETGas(count, true)
}

func (c *compactLive) fundETGas(count int, checkDuplicate bool) ([]xapsdk.BitcoinFeeInput, asset.Ref) {
	c.t.Helper()
	if count < 1 || count > compactETMaxBTCBatches {
		c.t.Fatal("unexpected fixed Gas issuance count")
	}
	_, parent, _ := c.etFundedBase(xapsdk.BitcoinFeeInput{PreviousTransaction: c.funding[0], OutputIndex: c.fundIndex[0]})
	script := parent.TxOut[c.fundIndex[0]].PkScript
	addr, err := btcutil.NewAddressTaproot(script[2:], &btcparams.RegressionNetParams)
	compactOK(c.t, err)
	// One extra clean funding output is used solely for a duplicate P.
	extra := 0
	if checkDuplicate {
		extra = 1
	}
	fundIDs := make([]string, count+extra)
	for i := range fundIDs {
		regtestRPC(c.t, c.btc, "sendtoaddress", []any{addr.EncodeAddress(), 0.02}, true, &fundIDs[i])
	}
	c.mineBTC(fundIDs...)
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
	mints := make([]xapsdk.BitcoinFeeInput, count)
	mintIDs := make(map[string]bool, count)
	for i, f := range inputs[:count+1] {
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
		c.etBroadcast(c.chain(0), signed.Bytes(), h)
		c.mineBTC(h)
		c.waitHeads()
		result := c.etAccepted(c.chain(0), h)
		if i == 0 {
			c.checkFixedGasDeployBase(signed.Bytes(), result.Actions[0])
			c.etBTCDepth() // deployment must mature before either MINT
			continue
		}
		if !slices.Equal(result.Actions[0].SUTXOIDs, []string{h + ":0"}) || !bytes.Equal(c.etRawBitcoin(h), signed.Bytes()) {
			c.t.Fatal("fixed Gas MINT did not create the exact signed physical BTC output")
		}
		c.checkFixedGasMintBase(signed.Bytes(), result.Actions[0])
		p := result.Actions[0].TxID
		if mintIDs[p] {
			c.t.Fatal("independent valid GAS mint batches reused their virtual identity")
		}
		mintIDs[p] = true
		if i == 1 && checkDuplicate {
			// Quota still permits another legal batch. Use an independent
			// physical input but identical XAP body and nonce. The second H
			// must be rejected without consuming quota or replacing P's origin.
			original, err := txcore.ReadBTCMint(draft.TxOut, result.Actions[0].Index, c.network.Budget.Bytes)
			compactOK(c.t, err)
			dupFund := inputs[len(inputs)-1]
			dupBase, _, _ := c.etFundedBase(dupFund)
			duplicate, err := xapsdk.BuildBitcoinGasMint(dupBase, 0, original.Amount.Value,
				uint8(original.Amount.Precision), original.Nonce, c.network.Budget.Bytes)
			compactOK(c.t, err)
			commonTx, err := txcore.ReconstructBTCGasMintTransaction(c.network.Policy.Instance(), duplicate.TxOut,
				uint32(len(duplicate.TxOut)-1), c.network.Budget.Bytes)
			compactOK(c.t, err)
			dupID, err := commonTx.TxHash(c.network.Budget.Bytes)
			compactOK(c.t, err)
			if dupID.String() != p {
				c.t.Fatal("duplicate GAS SelfMint fixture does not have the same virtual TxID")
			}
			dup, err := c.client.SignRegtestBitcoinGas(c.ctx, c.etQuery(), c.network, c.signer, duplicate,
				[]xapsdk.BitcoinFeeInput{dupFund}, xapsdk.BitcoinFeeBudget{FeeSat: compactETFeeSat, MaxFeeSat: compactETFeeSat, MinChangeSat: 100_000})
			compactOK(c.t, err)
			if dup.HostTxID() == h {
				c.t.Fatal("collision test must use different actual host transactions")
			}
			c.etBroadcast(c.chain(0), dup.Bytes(), dup.HostTxID())
			c.mineBTC(dup.HostTxID())
			c.waitHeads()
			rejected, err := c.client.TransactionStatus(c.ctx, c.chain(0), dup.HostTxID())
			compactOK(c.t, err)
			if rejected.HostState != "mined" || rejected.XAPState != "rejected" || len(rejected.Actions) != 1 ||
				rejected.Actions[0].State != "rejected" || len(rejected.Actions[0].SUTXOIDs) != 0 {
				c.t.Fatalf("duplicate virtual GAS mint changed the ledger: %s/%s", rejected.HostState, rejected.XAPState)
			}
			origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: c.etQuery(), TxID: p})
			compactOK(c.t, err)
			if origin.HostTxID != h {
				c.t.Fatal("duplicate GAS mint replaced the accepted origin")
			}
			c.t.Logf("GAS SelfMint duplicate rejected: P=%s original H=%s duplicate H=%s", p, h, dup.HostTxID())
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
	return mints, asset.Ref(r)
}

func (c *compactLive) etDeployBusiness(f xapsdk.BitcoinFeeInput, terms asset.PublicDeployTerms, fromDeploy bool) string {
	c.t.Helper()
	base, previous, id := c.etFundedBase(f)
	inputs := []xapsdk.BitcoinFeeInput{f}
	ids := []envelope.OutPoint{id}
	var facts xapsdk.BitcoinPublicDeployInputFacts
	var err error
	if fromDeploy {
		// Use the existing authenticated DEPLOY-change reader, not a
		// simulated second issuance or an unbound native BTC change.
		facts, err = c.client.ReadRegtestBitcoinPaidMintDeployGas(c.ctx, c.etQuery(), c.network, id, f.PreviousTransaction, c.signer)
	} else {
		facts, err = c.client.ReadRegtestBitcoinPublicDeployInputs(c.ctx, c.etQuery(), c.network, base, inputs, ids, c.signer)
	}
	compactOK(c.t, err)
	p := facts.Previous[0]
	fee, err := facts.TermsView.Policy.QuoteTiered(envelope.Deploy, c.chain(0), facts.TermsView.Height, ids, compactBTCETHFeeInput(p),
		[]txcore.TieredFeeRecord{{Tier: p.Output.Tier, SpendChain: p.Output.SpendChain, Entries: 1}}, new(big.Int))
	compactOK(c.t, err)
	change := txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: c.chain(0), PublicCondition: p.Output.PublicCondition,
		PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: new(big.Int).Sub(p.Output.PublicAssets[0].Amount, fee)}}}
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
	c.etBroadcast(c.chain(0), raw.Bytes(), h)
	hash := c.mineBTC(h)
	c.waitHeads()
	r := c.etAccepted(c.chain(0), h)
	pID, err := indexapi.ParseTxID(r.Actions[0].TxID)
	compactOK(c.t, err)
	c.etBTCDepth() // normal non-Gas DEPLOY needed by the actual first ETH MINT
	btc := c.chain(0)
	typed, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: c.etQuery(), Name: terms.Ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	wantMintChain, err := terms.MintChainFor(btc)
	compactOK(c.t, err)
	if typed.Origin.HostTxID != h || typed.Origin.Block.Hash != hash || typed.Origin.TxID != pID.String() || typed.Terms.Ticker != terms.Ticker ||
		typed.Terms.SelfMint != terms.SelfMint || typed.Terms.MintChain != wantMintChain || typed.Terms.MintAmount.Cmp(terms.MintAmount) != 0 ||
		typed.Terms.Precision != terms.Precision || typed.Terms.Supply.Cmp(terms.Supply) != 0 || typed.Terms.MintMode != terms.MintOutputTier() {
		c.t.Fatal("actual typed paid deployment does not authorize the planned first mint")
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
	tx := o.registration.Copy()
	if mismatch {
		o.ethLock = bytes.Clone(o.ethLock)
		o.ethLock[len(o.ethLock)-1] ^= 1 // valid shape and wrong original EOA
		script, err := sncommon.DescendD3Script(sncommon.DescendD3Payload{Destination: sncommon.DevXAPETHChain, Kind: sncommon.DescendD3XAP, PayScript: o.ethLock})
		compactOK(c.t, err)
		tx.TxOut[0].PkScript = script
		want = "D3 does not match the original BTC-to-ETH XAP route"
	}
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	var got string
	rejected := regtestRPCOutcome(c.t, c.sn, "sendrawtransaction", []any{hex.EncodeToString(raw.Bytes()), false}, false, &got)
	var pool []string
	regtestRPC(c.t, c.sn, "getrawmempool", []any{false}, false, &pool)
	if rejected == nil || !strings.Contains(rejected.Message, want) {
		c.t.Fatalf("negative R rejection = %+v, want %q", rejected, want)
	}
	if slices.Contains(pool, tx.TxHash().String()) || c.etRegistration(o.hostID.String()).Registration != nil {
		c.t.Fatal("rejected R entered the mempool or was registered")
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

func (c *compactLive) etCheckSource(o compactBTCETHOriginal, h uint64, hash string, btcTip, snTip uint64) {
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
	// All observations must refer to one complete effective
	// view. Stable promotion can change the view without advancing either
	// real host head; retry the entire read-only bundle on that race.
	retry := func(err error) bool {
		return errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady)
	}
	c.boundaryWait(func() bool {
		status, err := c.client.Status(c.ctx)
		if err != nil || !status.Ready || !atCut(status.LiveView) {
			return false
		}
		cut, err := c.etBTCMixedStatus(o)
		if retry(err) {
			return false
		}
		compactOK(c.t, err)
		if cut.View != nil && !status.LiveView.Equal(*cut.View) {
			return false
		}
		p := o.imported.Hash.String()
		outputs := []string{o.local.String(), o.imported.String()}
		if cut.HostState != "mined" || cut.XAPState != "accepted" || cut.View == nil || !atCut(*cut.View) || cut.Block == nil || cut.Block.Height != h || cut.Block.Hash != hash ||
			len(cut.Actions) != 1 || cut.Actions[0].State != "accepted" || !slices.Equal(cut.Actions[0].SUTXOIDs, outputs) || cut.Actions[0].TxID != p {
			c.t.Fatalf("BTC source %s at %d must take effect before registration: state=%s actions=%+v", o.hostID, h, cut.XAPState, cut.Actions)
		}
		for _, chain := range cut.View.Chains {
			if chain.Chain == btc && (chain.Live.Height != int64(btcTip) || chain.Mature.Height != int64(btcTip)-compactETBTCDepth) {
				c.t.Fatal("effective BTC view does not show the literal mature frontier")
			}
		}
		q := indexapi.Query{Scope: indexapi.Live, ExpectedView: cut.View}
		for i, id := range outputs {
			var publication indexapi.PublicationResponse
			err := c.etHostedRead("/v1/xap/publication", indexapi.PublicationRequest{Query: q, SUTXOID: id}, &publication)
			if retry(err) {
				return false
			}
			compactOK(c.t, err)
			if !publication.Current || !publication.View.Equal(*q.ExpectedView) || publication.Block != *cut.Block ||
				publication.HostTxID != o.hostID.String() || publication.TxID != p || publication.Output != uint32(i) ||
				publication.SUTXOID != id || !slices.Equal(publication.SUTXOIDs, outputs) || !bytes.Equal(publication.Envelope, o.payload) {
				c.t.Fatalf("output %s does not match its signed source at H", id)
			}
		}
		_, importErr := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: o.imported.String(), RequireBTCImport: true})
		spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: []string{o.predecessor.String()}})
		if retry(err) {
			return false
		}
		compactOK(c.t, err)
		page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: btc, Height: h, BlockHash: hash, Limit: indexapi.MaxItems})
		if retry(err) {
			return false
		}
		compactOK(c.t, err)
		after, err := c.client.Status(c.ctx)
		if err != nil || !after.Ready || !cut.View.Equal(after.LiveView) {
			return false
		}
		if errors.Is(importErr, indexapi.ErrChanged) {
			return false
		}
		if !errors.Is(importErr, indexapi.ErrNotReady) {
			c.t.Fatalf("ETH funding %s must wait for mature BTC and SatoshiNet registration: %v", o.imported, importErr)
		}
		// One T input, two T outputs, one nonlocal output: 10+5+5+200 GAS.
		if !spent.Items[0].Spent || !page.Done || page.Fee != nil || page.TotalFee != c.etFixtureGas(220).String() ||
			len(page.Actions) != 1 || page.Actions[0].TxID != p || !bytes.Equal(page.Actions[0].Envelope, o.payload) {
			c.t.Fatalf("BTC source did not consume its real input and charge its original block once: spent=%t fee=%s", spent.Items[0].Spent, page.TotalFee)
		}
		return true
	})
}

func (c *compactLive) etETHOriginal(o compactBTCETHOriginal, accepted indexapi.TransactionResponse, btcSlot uint32) {
	c.t.Helper()
	if accepted.XAPState != "accepted" || accepted.View == nil || accepted.Block == nil {
		c.t.Fatal("confirmed import has no current canonical outcome")
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: accepted.View}
	imported, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: o.imported.String(), RequireBTCImport: true})
	compactOK(c.t, err)
	receipt := c.etRegistration(o.hostID.String()).Registration
	if receipt == nil || imported.Registration == nil || imported.Registration.Height != uint64(receipt.RegistrationHeight) ||
		imported.Registration.Hash != receipt.RegistrationBlockHash || imported.Block != *accepted.Block {
		c.t.Fatal("wallet and SatoshiNet disagree on the mature BTC funding registration")
	}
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
		PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: o.ethGas}}}
	prev := compactBTCETHFeeInput(txcore.SemiPrevious{ID: o.imported, Context: c.network.Policy.Instance(), Num: o.imported.Index, Output: gasOut})
	public := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: eth, Entries: 1}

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
	// The ordinary faucet transaction changed the candidate parent.
	// Re-pin all issuance and Gas terms before quoting the actual mint.
	c.waitHeads()
	q := c.etQuery()
	btc := c.chain(0)
	d, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: q, Name: terms.Ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	if !reflect.DeepEqual(d.Terms, terms) {
		c.t.Fatal("public issuance definition changed before Ethereum mint")
	}
	v := c.etFullView(q, d, ref)
	c.etLocalTSpent(q, ids, []bool{false})
	// This is the first T mint of this fixture's freshly accepted DEPLOY.
	chainID, maxFee := big.NewInt(1337), big.NewInt(5_000_000_000_000_000)
	hostFee := xapsdk.EthereumFeeBudget{Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeePerGas: big.NewInt(20e9), MaxFeeWei: maxFee}
	backend, ok := c.ethWallet.(walletcommon.Wallet)
	if !ok {
		c.t.Fatal("missing SAT20 Ethereum signer")
	}
	w, err := xapsdk.NewHostWallet(backend, backend.GetSubAccount())
	compactOK(c.t, err)
	plan, carrier, sdkBase, err := c.client.SignEthereumPublicMint(c.ctx, q, c.network, w,
		xapsdk.EthereumNetwork{ChainID: chainID, Genesis: strings.TrimPrefix(c.ethID.Genesis, "0x")}, hostFee, v,
		txcore.EthereumPublicMintDeployment{Host: v.NativeDeployments[d.Terms.Ticker], Terms: d.Terms, Issued: new(big.Int)},
		[]txcore.FullNativePublicInput{{ID: o.imported, Context: c.network.Policy.Instance(), Output: gasOut,
			Deployments: []txcore.NativeDeployment{v.NativeDeployments["gas"]}}},
		[20]byte(ethcommon.HexToAddress(to)), txcore.Recipient{}, [32]byte{}, [32]byte{},
		true, new(big.Int), nil, nil)
	compactOK(c.t, err)
	fee, err = c.network.Policy.Fees(ref).QuoteTiered(envelope.Mint, eth, v.Height, ids, prev, []txcore.TieredFeeRecord{public, public}, new(big.Int))
	compactOK(c.t, err)
	change := plan.Outputs[1]
	if plan.Outputs[0].Tier != txcore.TierTransparent || plan.Fee.Cmp(fee) != 0 ||
		change.PublicAssets[0].Amount.Cmp(new(big.Int).Sub(o.ethGas, fee)) != 0 {
		c.t.Fatal("shared issuance plan differs from the independently quoted T payout and Gas change")
	}
	unsigned, err := xapsdk.BuildEthereumPaidMint(xctx, chainID, to, terms.Ticker, ids, terms.MintAmount, terms.Precision, &change, v.Policy.Gas.Precision, hostFee, c.network.Budget.Bytes)
	compactOK(c.t, err)
	raw := carrier.Bytes()
	if !c.etQuery().ExpectedView.Equal(*q.ExpectedView) {
		c.t.Fatal("Ethereum mint source view changed during signing")
	}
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
	home = signed.Hash().Hex()
	c.etBroadcast(eth, raw, home)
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
	baseTx, err := parsed.ReconstructTransaction(xctx, [20]byte(*signed.To()), c.network.Budget.Bytes)
	compactOK(c.t, err)
	frame, err := baseTx.BuildFrame(nil, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	p, err := parsed.CanonicalID(xctx, strings.TrimPrefix(home, "0x"), frame.BaseBytes(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	accepted := c.etMintOutcome(o, terms, home, p.String(), strings.TrimPrefix(receipt.BlockHash, "0x"), fee)
	if carrier.TxID() != p || !bytes.Equal(sdkBase, frame.BaseBytes()) || !bytes.Equal(accepted.Actions[0].Base, frame.BaseBytes()) {
		c.t.Fatal("accepted ETH MINT Base differs from independently reconstructed signed host")
	}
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
			n.TxID != p || n.Output != uint32(i) || !bytes.Equal(n.Envelope, a.Envelope) || !bytes.Equal(n.Base, a.Base) {
			c.t.Fatal("paid MINT did not create the current batch and change publications")
		}
	}
	// The MINT body carries the actual minted amount and precision; the
	// accepted DEPLOY terms are used only to verify that output.
	mint, err := txcore.ParseEthereumPaidMint(a.Envelope, eth, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if mint.Ticker != terms.Ticker || mint.MintAmount.Precision != int(terms.Precision) ||
		mint.MintAmount.Value.Cmp(terms.MintAmount) != 0 || mint.ChangePrecision != c.network.Policy.Precision() || mint.Change == nil || !bytes.Equal(mint.Change.PublicCondition, o.ethLock) || len(mint.Change.PublicAssets) != 1 ||
		mint.Change.PublicAssets[0].Ticker != "gas" || mint.Change.PublicAssets[0].Amount.Cmp(new(big.Int).Sub(o.ethGas, fee)) != 0 {
		c.t.Fatal("accepted hosted MINT changed the authorized issuer or exact transparent Gas change")
	}
	page, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: eth, Height: r.Block.Height, BlockHash: r.Block.Hash, Limit: indexapi.MaxItems})
	compactOK(c.t, err)
	if !page.Done || len(page.Actions) != 1 || page.Actions[0].TxID != p || !bytes.Equal(page.Actions[0].Envelope, a.Envelope) ||
		page.Fee != nil || page.TotalFee != fee.String() || !bytes.Equal(page.Actions[0].Base, a.Base) {
		c.t.Fatal("XAP Gas was not charged exactly once at the paid MINT's original Ethereum block")
	}
	btc := c.chain(0)
	d, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: q, Name: terms.Ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	if d.Issued == nil || d.Issued.Cmp(terms.MintAmount) != 0 {
		c.t.Fatal("accepted issuance count differs from the actual T mint batch")
	}
	return r
}

func (c *compactLive) runImportedETHTransfer(gasMint xapsdk.BitcoinFeeInput, snFunding []byte, ref asset.Ref) []etLocalTAction {
	c.t.Helper()
	o := c.prepareBTCETHCombinedOriginal(gasMint, compactETFeeSat, c.etFixtureGas(etFixtureFundingWhole))
	h := o.hostID.String()
	c.etBroadcast(c.chain(0), o.raw, h)
	block := c.mineBTC(h)
	height := c.tip(0)
	c.waitHeads()
	c.etCheckSource(o, height, block, height, c.tip(1))
	r, slot := c.submitBTCETHCombinedRegistration(o, height, block)
	var raw bytes.Buffer
	compactOK(c.t, r.Serialize(&raw))
	rHeight := c.tip(1) + 1
	c.etMineSN(rHeight-1, r.TxHash().String(), raw.Bytes())
	c.etBTCDepth()
	c.etCheckSource(o, height, block, height+6, rHeight)
	tick, tickID := c.submitSNFundingChild(snFunding, 0)
	c.etMineSN(rHeight, tickID, tick)
	c.waitHeads()
	c.etETHOriginal(o, c.etAccepted(c.chain(0), h), slot)

	sender := etLocalTActor{wallet: c.ethWallet, addr: ethcommon.HexToAddress(c.ethAddress)}
	recipient := etFullActor(c.t, 4)
	note := etLocalTNote{id: o.imported, owner: sender.addr, basket: []txcore.TieredPublicAsset{
		{Ticker: "gas", Precision: c.network.Policy.Precision(), Amount: o.ethGas}}}
	first := c.postETLocalT("registered_btc_gas", sender, recipient.addr, []etLocalTNote{note}, ref, 15)
	c.etLocalTSpent(c.readETLocalT(first, ref), []envelope.OutPoint{o.imported, first.out.id}, []bool{true, false})
	again := c.postETLocalT("recipient_spends_import", recipient, sender.addr, []etLocalTNote{first.out}, ref, 15)
	c.etLocalTSpent(c.readETLocalT(again, ref), []envelope.OutPoint{o.imported, first.out.id, again.out.id}, []bool{true, true, false})
	if len(again.out.basket) != 1 || again.out.basket[0].Ticker != "gas" ||
		again.out.basket[0].Amount.Cmp(c.etFixtureGas(etFixtureFundingWhole-30)) != 0 {
		c.t.Fatal("registered BTC GAS must pay the two real ETH transfer fees exactly once")
	}
	return []etLocalTAction{first, again}
}

func (c *compactLive) runCompactET() {
	c.t.Helper()
	c.etBegin()
	if compactETPrivateBTCMints() {
		if c.ethFull != nil || c.ethSemi != nil || checkETLocalTMode(c.t) {
			c.t.Fatal("BTC private MINT profiles require the ordinary public regtest ledger")
		}
	}
	mints, ref := c.etFixedGasBatches(etGasBatches())
	deployMint, hostMint := mints[0], mints[1]
	terms := asset.PublicDeployTerms{Ticker: etFixtureTransparentTicker, Precision: 2, Supply: big.NewInt(250), MintAmount: big.NewInt(125), MintChain: c.chain(2), MintMode: txcore.TierTransparent}
	deployment := c.etDeployBusiness(deployMint, terms, false)
	var privateTerms asset.PublicDeployTerms
	var privateDeployment string
	if c.ethFull != nil || c.ethSemi != nil {
		if c.ethFull != nil && c.ethSemi != nil {
			c.t.Fatal("the owned ETH issuance profiles must remain isolated")
		}
		privateTerms = terms
		// The earlier T MINT only supplies real Gas for this independent
		// issuance. Its asset is not counted toward the M/F asset's quota.
		privateTerms.Supply = new(big.Int).Set(terms.MintAmount)
		if c.ethFull != nil {
			privateTerms.Ticker, privateTerms.MintMode = "walletetfull", txcore.TierFullyHidden
		} else {
			privateTerms.Ticker, privateTerms.MintMode = "walletetsemi", txcore.TierAssetHidden
		}
		privateDeployment = c.etDeployBusiness(xapsdk.BitcoinFeeInput{PreviousTransaction: c.etRawBitcoin(deployment), OutputIndex: 0}, privateTerms, true)
	}
	o := c.prepareBTCETHCombinedOriginal(hostMint, compactETFeeSat, c.etFixtureGas(etFixtureFundingWhole))
	h := o.hostID.String()
	c.etRejectRegistration(o, false) // same R; no BTC confirmation/proof exists yet
	c.etBroadcast(c.chain(0), o.raw, h)
	hash := c.mineBTC(h)
	height := c.tip(0)
	c.waitHeads()
	c.etCheckSource(o, height, hash, height, compactETWarmTip)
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
	c.etCheckSource(o, height, hash, height+6, rHeight)
	c.etDetachEmptyBTCTip(height+6, maturity[5], maturity[4])
	tickRaw, tickID := c.submitSNFundingTick()
	confirm := c.etMineSN(rHeight, tickID, tickRaw)
	read = c.etRegistration(h)
	if read.Registration == nil || read.TipHeight != int32(rHeight+1) || read.TipHash != confirm || read.Registration.RegistrationTxID != rID ||
		read.Registration.ConfirmationBlockHash != confirm {
		c.t.Fatal("E-T D was not bound to the actual R+1 block")
	}
	if c.tip(0) != height+5 || c.tip(1) != rHeight+1 {
		c.t.Fatal("owned nodes did not reach R+1 with BTC maturity still missing")
	}
	// At this cut the indexer must not advertise the previous economic
	// view as ready. The original H and canonical R remain unchanged.
	c.boundaryWait(func() bool {
		status, err := c.client.Status(c.ctx)
		return err == nil && !status.Ready
	})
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
	var imported []etLocalTAction
	var full *etFullTrace
	if checkETLocalTMode(c.t) {
		local = c.runETLocalT(first, terms, deployment, ref)
		imported = c.runImportedETHTransfer(mints[2], tickRaw, ref)
	}
	cold := "compact-et-cold"
	if c.ethFull != nil {
		full = c.runETFull(first, privateTerms, privateDeployment, ref)
		cold = etFullColdData
	}
	var semiReplay func(*compactLive) map[string]any
	if c.ethSemi != nil {
		semiReplay = c.ethSemi.run(c, privateDeployment, eth, ref)
		if semiReplay == nil {
			c.t.Fatal("local ETH M did not retain the actual named replay trace")
		}
		cold = etSemiColdData
	}
	var btcPrivateMints []etBTCPrivateMint
	if compactETPrivateBTCMints() {
		btcPrivateMints = append(btcPrivateMints, c.issueETBTCPrivateMint(mints[2], txcore.TierAssetHidden, false)...)
		btcPrivateMints = append(btcPrivateMints, c.issueETBTCPrivateMint(mints[3], txcore.TierFullyHidden, false)...)
		btcPrivateMints = append(btcPrivateMints, c.issueETBTCPrivateMint(mints[4], txcore.TierAssetHidden, true)...)
		btcPrivateMints = append(btcPrivateMints, c.issueETBTCPrivateMint(mints[5], txcore.TierFullyHidden, true)...)
	}
	c.stop() // A fresh reader rebuilds these accepted actions from native history.
	c.startWith(boundaryService{data: cold, btcPublic: true})
	c.boundaryWait(func() bool {
		status, err := c.client.TransactionStatus(c.ctx, c.chain(2), eth)
		return err == nil && status.XAPState == "accepted"
	})
	c.etMintOutcome(o, terms, eth, first.Actions[0].TxID, first.Block.Hash, fee)
	for _, mint := range btcPrivateMints {
		c.checkETBTCPrivateMint(mint)
	}
	report := map[string]any{"scope": "BTC -> SatoshiNet registration -> ETH first paid mint; independent empty replay",
		"instance": c.instance, "deployment_btc": deployment, "btc_host": h, "btc_wtxid": o.witness.String(), "btc_block": hash,
		"btc_height": height, "btc_slot": btcSlot, "original": o.imported.String(), "registration": rID, "registration_block": rHash,
		"registration_height": rHeight, "confirmation_block": confirm, "btc_detached_maturity_tip": maturity[5], "btc_final_maturity_tip": newMaturity,
		"ethereum_host": eth, "ethereum_block": first.Block.Hash,
		"ethereum_action": first.Actions[0].TxID, "native_eth_fee_wei": nativeFee.String(), "xap_mint_fee": fee.String(),
		"mint_batch_from_deploy_terms": terms.MintAmount.String()}
	if len(btcPrivateMints) != 0 {
		report["btc_private_mints"] = btcPrivateMints
	}
	if len(local) != 0 {
		c.proveETLocalTReplay(local, ref, 3)
		report["eth_local_t"] = etLocalTReport(local)
		c.proveETLocalTReplay(imported, ref, 2)
		report["registered_btc_gas_eth_transfer"] = etLocalTReport(imported)
	}
	if full != nil {
		c.proveETFullReplay(full, ref)
		report["eth_local_f"] = full.report(c)
	}
	if semiReplay != nil {
		report["eth_local_m"] = semiReplay(c)
	}
	data, err := json.MarshalIndent(report, "", "  ")
	compactOK(c.t, err)
	safetySave(c.t, filepath.Join(c.dir, "compact-et-report.json"), data)
	c.stop()
}

// Only public history coordinates are retained across the indexer restart.
// The recipient opening is recovered again from actual BTC bytes, not a
// locally retained mint draft or sender recovery record.
type etBTCPrivateMint struct {
	Ticker                              string
	Mode                                txcore.DisclosureTier
	DeployHost, Host, Witness, P, Block string
	Outputs                             []string
	GasSpent                            bool
	SelfMint                            bool
	Spend                               *etBTCMintSpend `json:",omitempty"`
	account                             uint32
}

type etBTCMintSpend struct {
	Host, Witness, P, Block, Gas, Fee string
	Outputs                           []string `json:",omitempty"`
}

func etBTCSemiSpendLayout() txcore.SemiLayout {
	return txcore.SemiLayout{
		Inputs: []txcore.SemiInputLayout{
			{Tier: txcore.TierAssetHidden, Entries: 1},
			{Tier: txcore.TierTransparent, Entries: 1},
		},
		Transparent: []int{2},
	}
}

func (c *compactLive) issueETBTCPrivateMint(fund xapsdk.BitcoinFeeInput, tier txcore.DisclosureTier, selfMint bool) []etBTCPrivateMint {
	return c.issueETBTCMintBatches(fund, tier, selfMint, []uint32{3, 3}, !selfMint)
}

func (c *compactLive) issueETBTCMintBatches(fund xapsdk.BitcoinFeeInput, tier txcore.DisclosureTier, selfMint bool,
	accounts []uint32, spend bool) []etBTCPrivateMint {
	c.t.Helper()
	var ticker string
	switch tier {
	case txcore.TierAssetHidden:
		ticker = "walletbtcm"
	case txcore.TierFullyHidden:
		ticker = "walletbtcf"
	default:
		c.t.Fatal("expected private mint mode")
	}
	if selfMint {
		ticker += "self"
	}
	btc := c.chain(0)
	terms := asset.PublicDeployTerms{Ticker: ticker, Precision: 2,
		Supply: big.NewInt(125 * int64(len(accounts))), MintAmount: big.NewInt(125), MintChain: btc, MintMode: tier, SelfMint: selfMint}
	deployH := c.etDeployBusiness(fund, terms, false)
	deployRaw := c.etRawBitcoin(deployH)
	accepted, err := c.client.ResolvePublicDeployment(c.ctx, indexapi.NameRequest{Query: c.etQuery(), Name: ticker, TickerOnly: true, Chain: &btc}, c.network)
	compactOK(c.t, err)
	deployP, err := indexapi.ParseTxID(accepted.Origin.TxID)
	compactOK(c.t, err)
	var semi *txcore.BTCSemiMintProof
	var full *txcore.FullNativeMintProof
	for _, profile := range c.manifest.MintProfiles {
		if profile.Tier != tier {
			continue
		}
		if profile.GasInputs != 1 || !profile.HasChange || semi != nil || full != nil {
			c.t.Fatal("unexpected private mint parameter layout")
		}
		bundle, err := os.ReadFile(filepath.Join(c.dir, "compact-params", profile.File()))
		compactOK(c.t, err)
		if tier == txcore.TierAssetHidden {
			semi, err = txcore.LoadBTCSemiMintProof(1, true, c.network.Budget, bundle, profile.Digest)
		} else {
			full, err = txcore.LoadFullNativeMintProof(1, true, c.network.Budget, bundle, profile.Digest)
		}
		compactOK(c.t, err)
	}
	if semi == nil && full == nil {
		c.t.Fatal("missing pinned private mint proof parameters")
	}
	funding := xapsdk.BitcoinFeeInput{PreviousTransaction: deployRaw, OutputIndex: 0}
	var gasBlock []byte
	var traces []etBTCPrivateMint
	for batch, account := range accounts {
		keys := compactHDIn(c.t, account, c.network.Policy.Instance().Universe)
		recipient, err := xapsdk.CompactRecipient(keys)
		compactOK(c.t, err)
		base, _, gasID := c.etFundedBase(funding)
		q := c.etQuery()
		var facts xapsdk.BitcoinPublicDeployInputFacts
		if batch == 0 {
			facts, err = c.client.ReadRegtestBitcoinPaidMintDeployGas(c.ctx, q, c.network, gasID, funding.PreviousTransaction, c.signer)
		} else {
			facts, err = c.client.ReadRegtestBitcoinMintGasChange(c.ctx, q, c.network, gasID, funding.PreviousTransaction, gasBlock, c.signer)
		}
		compactOK(c.t, err)
		if len(facts.Previous) != 1 || facts.Previous[0].ID != gasID || !facts.Snapshot.Equal(*q.ExpectedView) {
			c.t.Fatal("private mint fixture must consume the selected real accepted Gas change")
		}
		view := facts.TermsView
		definition := txcore.BTCPublicMintDeployment{
			Host:  txcore.NativeDeployment{HostChain: btc, HostTxID: deployH},
			Terms: accepted.Terms, Issued: new(big.Int).Mul(terms.MintAmount, big.NewInt(int64(batch))), Height: accepted.Origin.Block.Height,
		}
		view.NativeDeployments[ticker] = definition.Host
		previous := []txcore.FullNativePublicInput{{ID: gasID, Context: view.Context,
			Output: facts.Previous[0].Output, Deployments: []txcore.NativeDeployment{view.NativeDeployments["gas"]}}}
		routes := []uint64{0, 1}
		if tier == txcore.TierAssetHidden {
			recipient.OwnerRoot = [32]byte{} // M pays to the actual wallet's P2TR lock.
			const payoutSat = 100_000
			if base.TxOut[0].Value <= payoutSat {
				c.t.Fatal("private mint lacks physical payout funding")
			}
			base.TxOut[0].Value -= payoutSat
			base.TxOut = append([]*btcwire.TxOut{btcwire.NewTxOut(payoutSat, bytes.Clone(base.TxOut[0].PkScript))}, base.TxOut...)
			routes = []uint64{1, 2}
		}
		draft, err := c.client.PrepareRegtestBitcoinMint(c.ctx, q, c.network, c.signer, base,
			deployP, gasID, funding.PreviousTransaction, gasBlock, routes, recipient, etFullSeed(c.t), keys.SenderRecovery,
			semi, full, new(big.Int), compactETFeeSat)
		compactOK(c.t, err)
		signedRaw, h, err := c.client.SignRegtestBitcoinMint(c.ctx, q, c.network, c.signer, draft, draft.UnsignedBytes(), keys.SenderRecovery)
		compactOK(c.t, err)
		signed := btcwire.NewMsgTx(2)
		reader := bytes.NewReader(signedRaw)
		compactOK(c.t, signed.Deserialize(reader))
		if reader.Len() != 0 || signed.TxHash() != h {
			c.t.Fatal("private mint signer changed the exact native host")
		}
		mint, _, err := txcore.ReadBTCPrivateMint(signed, uint32(len(signed.TxOut)-1), view.Context, h, signed.WitnessHash(),
			c.network.Slots, map[string]uint8{"gas": view.Policy.Gas.Precision}, c.network.Budget.Bytes)
		compactOK(c.t, err)
		// Verify the same private proof cannot authorize a SelfMint by itself.
		if selfMint {
			if semi != nil {
				_, err = semi.VerifyBTCMint(view, definition, previous, mint)
			} else {
				_, err = full.VerifyBTCMint(view, definition, previous, mint)
			}
			if err == nil {
				c.t.Fatal("private SelfMint accepted without issuer evidence")
			}
			if !bytes.Equal(accepted.IssuerPkScript, previous[0].Output.PublicCondition) ||
				len(signed.TxIn) != 1 || len(signed.TxIn[0].Witness) != 1 {
				c.t.Fatal("fixture must use the authenticated issuer funding and actual signed host")
			}
			definition.SelfMintAuthorized = true
		}
		var checked txcore.BTCPrivateMintTerms
		if semi != nil {
			checked, err = semi.VerifyBTCMint(view, definition, previous, mint)
		} else {
			checked, err = full.VerifyBTCMint(view, definition, previous, mint)
		}
		compactOK(c.t, err)
		if mint.Tier() != tier || checked.Deployment != definition.Host ||
			checked.Batch.Cmp(terms.MintAmount) != 0 || checked.Issued.Cmp(new(big.Int).Mul(terms.MintAmount, big.NewInt(int64(batch+1)))) != 0 || checked.Fee.Sign() <= 0 {
			c.t.Fatal("signed private mint failed the independent issuance and proof check")
		}
		c.etBroadcast(c.chain(0), signedRaw, h.String())
		block := c.mineBTC(h.String())
		c.waitHeads()
		result := c.etAccepted(btc, h.String())
		if len(result.Actions) != 1 || result.Block == nil || result.Block.Hash != block || result.Block.Height != view.Height ||
			result.Actions[0].TxID != mint.TxID().String() || !bytes.Equal(result.Actions[0].Base, mint.Base()) || len(result.Actions[0].SUTXOIDs) != 2 {
			c.t.Fatal("private mint did not atomically create its own asset and transparent change")
		}
		trace := etBTCPrivateMint{Ticker: ticker, Mode: tier, SelfMint: selfMint, DeployHost: deployH, Host: h.String(),
			Witness: signed.WitnessHash().String(), P: result.Actions[0].TxID, Block: block,
			Outputs: slices.Clone(result.Actions[0].SUTXOIDs), account: account}
		c.etBTCDepth()
		c.checkETBTCPrivateMint(trace)
		traces = append(traces, trace)
		if batch > 0 {
			traces[batch-1].GasSpent = true
			c.checkETBTCPrivateMint(traces[batch-1])
		}
		if batch == len(accounts)-1 {
			if spend {
				if tier == txcore.TierAssetHidden {
					traces[1].Spend = c.spendETBTCPrivateMint(trace, signed, signedRaw, deployP)
				} else {
					traces[1].Spend = c.spendETBTCFullMint(trace, signed, signedRaw)
				}
				traces[1].GasSpent = true
				c.checkETBTCPrivateMint(traces[1])
			}
			break
		}
		changeID, err := indexapi.ParseOutPoint(trace.Outputs[1])
		compactOK(c.t, err)
		funding = xapsdk.BitcoinFeeInput{PreviousTransaction: signedRaw, OutputIndex: changeID.Index}
		var rawHex string
		regtestRPC(c.t, c.btc, "getblock", []any{trace.Block, 0}, false, &rawHex)
		gasBlock, err = hex.DecodeString(rawHex)
		compactOK(c.t, err)
	}
	return traces
}

func (c *compactLive) checkETBTCPrivateMint(trace etBTCPrivateMint) {
	c.t.Helper()
	btc := c.chain(0)
	if trace.Spend != nil {
		c.boundaryWait(func() bool {
			r, err := c.client.TransactionStatus(c.ctx, btc, trace.Spend.Host)
			if err != nil {
				return false
			}
			switch r.XAPState {
			case "accepted":
				return true
			case "rejected", "mixed", "not_xap":
				c.t.Fatalf("BTC private MINT spend did not replay: %s %s %+v", trace.Spend.Host, r.XAPState, r.Actions)
			}
			return false
		})
	}
	q := c.etQuery()
	result := c.etAccepted(btc, trace.Host)
	if result.Block == nil || result.Block.Hash != trace.Block || len(result.Actions) != 1 ||
		result.Actions[0].TxID != trace.P || !slices.Equal(result.Actions[0].SUTXOIDs, trace.Outputs) {
		c.t.Fatal("private mint canonical P and outputs changed after acceptance or replay")
	}
	raw := c.etRawBitcoin(trace.Host)
	host := btcwire.NewMsgTx(2)
	reader := bytes.NewReader(raw)
	compactOK(c.t, host.Deserialize(reader))
	if reader.Len() != 0 || host.TxHash().String() != trace.Host || host.WitnessHash().String() != trace.Witness {
		c.t.Fatal("private mint history does not reproduce its actual BTC host")
	}
	// This is a new local recovery capability, not a retained private
	// draft. The SDK verifies the original block's H and W commitments
	// and the accepted P and Base before opening the receipt.
	var rawHex string
	regtestRPC(c.t, c.btc, "getblock", []any{trace.Block, 0}, false, &rawHex)
	rawBlock, err := hex.DecodeString(rawHex)
	compactOK(c.t, err)
	p, err := indexapi.ParseTxID(trace.P)
	compactOK(c.t, err)
	keys := compactHDIn(c.t, trace.account, c.network.Policy.Instance().Universe)
	clear(keys.SenderRecovery[:])
	recovered, err := c.client.RecoverRegtestBitcoinPrivateMint(c.ctx, q, c.network, p, rawBlock, keys)
	compactOK(c.t, err)
	if recovered.Deployment.HostTxID != trace.DeployHost || recovered.Deployment.HostChain != btc ||
		recovered.Terms.Ticker != trace.Ticker || recovered.Tier != trace.Mode || recovered.Terms.SelfMint != trace.SelfMint ||
		recovered.Terms.MintOutputTier() != trace.Mode || recovered.Terms.MintChain != btc ||
		recovered.Terms.MintAmount.Cmp(big.NewInt(125)) != 0 || recovered.Output.ID.String() != trace.Outputs[0] ||
		(trace.Mode == txcore.TierAssetHidden) != recovered.Output.Physical {
		c.t.Fatal("private mint recovery changed the authenticated deployment or output identity")
	}
	if trace.Mode == txcore.TierAssetHidden {
		opened := recovered.Semi
		if recovered.Full != nil || opened == nil || len(opened.Assets) != 1 || opened.Assets[0].Name.Ticker != trace.Ticker ||
			opened.Assets[0].Amount.Cmp(recovered.Terms.MintAmount) != 0 {
			c.t.Fatal("cold M recipient did not recover the exact issued basket")
		}
	} else {
		opened := recovered.Full
		if recovered.Semi != nil || opened == nil || len(opened.Assets) != 1 || opened.Assets[0].Name.Ticker != trace.Ticker ||
			opened.Assets[0].Deploy != recovered.Deployment || opened.Assets[0].Amount.Cmp(recovered.Terms.MintAmount) != 0 {
			c.t.Fatal("cold F recipient did not recover the exact issued basket")
		}
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: trace.Outputs})
	compactOK(c.t, err)
	if len(spent.Items) != 2 || spent.Items[0].ID != trace.Outputs[0] || spent.Items[1].ID != trace.Outputs[1] ||
		spent.Items[0].Spent != (trace.Spend != nil) || spent.Items[1].Spent != trace.GasSpent {
		c.t.Fatal("private mint output or reused Gas change differs after replay")
	}
	if trace.Spend != nil {
		if trace.Mode == txcore.TierFullyHidden {
			if !spent.Items[0].StableSpent || !spent.Items[1].StableSpent {
				c.t.Fatal("BTC F MINT virtual business and physical GAS inputs are not both stably spent")
			}
			c.checkETBTCFullSpend(q, trace, host, recovered.Terms)
		} else {
			c.checkETBTCSemiSpend(q, trace, host, recovered.Terms)
		}
	}
}

func (c *compactLive) spendETBTCPrivateMint(trace etBTCPrivateMint, mint *btcwire.MsgTx, original []byte, deployID envelope.TxID) *etBTCMintSpend {
	c.t.Helper()
	q := c.etQuery()
	mintID, err := indexapi.ParseTxID(trace.P)
	compactOK(c.t, err)
	ids := make([]envelope.OutPoint, len(trace.Outputs))
	for i, text := range trace.Outputs {
		ids[i], err = indexapi.ParseOutPoint(text)
		compactOK(c.t, err)
	}
	m, opening, deploy, err := c.client.PrepareRegtestBitcoinSemiMintInput(c.ctx, q, mintID, deployID, ids[0], original, c.network, c.signer)
	compactOK(c.t, err)
	if opening == nil || len(opening.Assets) != 1 || opening.Assets[0].Name.Ticker != trace.Ticker ||
		opening.Assets[0].Amount.Cmp(deploy.Terms.MintAmount) != 0 || deploy.Host.HostTxID != trace.DeployHost {
		c.t.Fatal("BTC public M spend did not recover the exact accepted MINT basket")
	}
	var blockHex string
	regtestRPC(c.t, c.btc, "getblock", []any{trace.Block, 0}, false, &blockHex)
	block, err := hex.DecodeString(blockHex)
	compactOK(c.t, err)
	facts, err := c.client.ReadRegtestBitcoinMintGasChange(c.ctx, q, c.network, ids[1], original, block, c.signer)
	compactOK(c.t, err)
	if !facts.Snapshot.Equal(*q.ExpectedView) || len(facts.Previous) != 1 || facts.Previous[0].ID != ids[1] {
		c.t.Fatal("BTC public M spend did not select the exact separately funded Gas output")
	}
	previous := []txcore.SemiPrevious{m, facts.Previous[0]}
	view := facts.TermsView
	view.NativeDeployments[trace.Ticker] = deploy.Host
	view.NativeAssets[trace.Ticker] = txcore.Asset{Precision: deploy.Terms.Precision}
	btc := c.chain(0)
	fees := nativeMFees{
		ids[0]: {Tier: txcore.TierAssetHidden, Entries: 1, SpendChain: btc},
		ids[1]: {Tier: txcore.TierTransparent, Entries: 1, SpendChain: btc},
	}
	extra := new(big.Int)
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, btc, view.Height, ids, fees,
		[]txcore.TieredFeeRecord{{Tier: txcore.TierTransparent, Entries: 2, SpendChain: btc}}, extra)
	compactOK(c.t, err)
	gas := new(big.Int).Sub(previous[1].Output.PublicAssets[0].Amount, fee)
	receiver, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(4))
	compactOK(c.t, err)
	sats := mint.TxOut[ids[0].Index].Value + mint.TxOut[ids[1].Index].Value - compactETFeeSat
	if gas.Sign() <= 0 || sats <= 0 || bytes.Equal(receiver, previous[1].Output.PublicCondition) {
		c.t.Fatal("BTC public M spend must fund the exact fees and pay an independent local lock")
	}
	base := btcwire.NewMsgTx(2)
	tx := txcore.TieredTransfer{Context: view.Context, Fee: fee, ExtraFee: extra}
	for _, id := range ids {
		base.AddTxIn(btcwire.NewTxIn(&id, nil, nil))
		tx.Inputs = append(tx.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: btcwire.MaxTxInSequenceNum})
	}
	base.AddTxOut(btcwire.NewTxOut(sats, receiver))
	tx.Outputs = []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: receiver,
		PublicAssets: []txcore.TieredPublicAsset{
			{Ticker: "gas", Amount: gas, Precision: c.network.Policy.Precision()},
			{Ticker: trace.Ticker, Amount: opening.Assets[0].Amount, Precision: deploy.Terms.Precision},
		}}}
	budget := c.network.Budget
	body, err := txcore.EncodeTieredTransfer(tx, budget.Bytes)
	compactOK(c.t, err)
	vouts := []uint32{0}
	draft, err := txcore.PackBTCTransfer(body, vouts, nil, budget.Bytes)
	compactOK(c.t, err)
	profile := c.manifest.SemiProfiles[0]
	bundle, err := os.ReadFile(filepath.Join(c.dir, "compact-params", profile.Layout.Relation()+".bin"))
	compactOK(c.t, err)
	verifier, err := txcore.LoadSemiDevelopment(profile.Layout, budget, bundle, profile.Digest)
	compactOK(c.t, err)
	proven, err := verifier.AttachProof(view, previous, draft, map[envelope.OutPoint]txcore.SemiOpening{ids[0]: *opening}, [32]byte{})
	compactOK(c.t, err)
	carrier, err := envelope.Decode(proven, budget.Bytes)
	compactOK(c.t, err)
	unsigned, err := xapsdk.BuildRegtestBitcoinTransfer(base, view.Context, body, vouts, carrier.Proofs, budget.Bytes)
	compactOK(c.t, err)
	signed := c.signNativeM2BTC(unsigned, mint, ids)
	read, err := txcore.ReadBTCTransfer(signed, 1, view.Context, budget.Bytes)
	compactOK(c.t, err)
	checkedFee, err := txcore.VerifyBTCTransfer(view, previous, read.Payload, budget, verifier)
	compactOK(c.t, err)
	if !bytes.Equal(read.Payload, proven) || checkedFee.Cmp(fee) != 0 || !c.etQuery().ExpectedView.Equal(*q.ExpectedView) {
		c.t.Fatal("signed BTC public M spend changed the proof, fee or authenticated input view")
	}

	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	h := signed.TxHash().String()
	precisions := map[string]uint8{"gas": c.network.Policy.Precision(), trace.Ticker: deploy.Terms.Precision}
	canonical, err := txcore.ReconstructBTCPhysicalTransaction(signed, 1, view.Context, c.network.Slots, precisions, budget.Bytes)
	compactOK(c.t, err)
	p, err := canonical.HostedTxHash(view.Context, btc, h, budget.Bytes)
	compactOK(c.t, err)
	c.etBroadcast(btc, raw.Bytes(), h)
	mined := c.mineBTC(h)
	c.etBTCDepth()
	return &etBTCMintSpend{Host: h, Witness: signed.WitnessHash().String(), P: p.String(), Block: mined, Gas: gas.String(), Fee: fee.String()}
}

func (c *compactLive) checkETBTCSemiSpend(q indexapi.Query, trace etBTCPrivateMint, mint *btcwire.MsgTx, terms asset.PublicDeployTerms) {
	c.t.Helper()
	spend := trace.Spend
	btc := c.chain(0)
	status := c.etAccepted(btc, spend.Host)
	if status.Block.Hash != spend.Block || status.View == nil || !status.View.Equal(*q.ExpectedView) {
		c.t.Fatal("BTC public M spend is not accepted in the pinned canonical block")
	}
	a := status.Actions[0]
	host := btcwire.NewMsgTx(2)
	r := bytes.NewReader(c.etRawBitcoin(spend.Host))
	compactOK(c.t, host.Deserialize(r))
	if r.Len() != 0 || host.TxHash().String() != spend.Host || host.WitnessHash().String() != spend.Witness ||
		len(host.TxIn) != 2 || len(host.TxOut) != 2 || a.Index != 1 || host.TxOut[1].Value != 0 {
		c.t.Fatal("BTC public M spend did not reproduce the signed native host")
	}
	sats := int64(0)
	for i, vin := range host.TxIn {
		id := vin.PreviousOutPoint
		if id.String() != trace.Outputs[i] || id.Hash != mint.TxHash() || uint64(id.Index) >= uint64(len(mint.TxOut)) {
			c.t.Fatal("BTC public M spend used a different mint outpoint")
		}
		sats += mint.TxOut[id.Index].Value
	}
	lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(4))
	compactOK(c.t, err)
	if !bytes.Equal(host.TxOut[0].PkScript, lock) || sats-host.TxOut[0].Value != compactETFeeSat {
		c.t.Fatal("BTC public M successor lock or native fee differs from the reviewed payment")
	}
	ctx := c.network.Policy.Instance()
	maxBytes := c.network.Budget.Bytes
	precisions := map[string]uint8{"gas": c.network.Policy.Precision(), trace.Ticker: terms.Precision}
	canonical, err := txcore.ReconstructBTCPhysicalTransaction(host, a.Index, ctx, c.network.Slots, precisions, maxBytes)
	compactOK(c.t, err)
	frame, err := canonical.BuildFrame(nil, maxBytes, false)
	compactOK(c.t, err)
	p, err := canonical.HostedTxHash(ctx, btc, spend.Host, maxBytes)
	compactOK(c.t, err)
	id := (envelope.OutPoint{Hash: host.TxHash(), Index: 0}).String()
	basket := canonical.TxOut[0].Assets
	if p.String() != spend.P || a.TxID != spend.P || !bytes.Equal(a.Base, frame.BaseBytes()) ||
		!slices.Equal(a.Inputs, trace.Outputs) || !slices.Equal(a.SUTXOIDs, []string{id}) ||
		len(basket) != 2 || basket[0].Name.Ticker != "gas" || basket[0].Amount.Value.String() != spend.Gas ||
		basket[1].Name.Ticker != trace.Ticker || basket[1].Amount.Value.Cmp(terms.MintAmount) != 0 {
		c.t.Fatal("BTC public M spend did not create the exact transparent successor P, Base and basket")
	}
	page, err := c.client.ScanBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: btc,
		Height: status.Block.Height, BlockHash: spend.Block, Limit: indexapi.MaxItems})
	compactOK(c.t, err)
	if !page.Done || len(page.Actions) != 1 || page.Actions[0].TxID != p.String() || page.TotalFee != spend.Fee {
		c.t.Fatal("BTC public M spend block credited a different fee or action")
	}
	pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id})
	compactOK(c.t, err)
	if !pub.Current || pub.TxID != p.String() || pub.HostTxID != spend.Host || pub.Block != *status.Block ||
		pub.Output != 0 || !bytes.Equal(pub.Base, frame.BaseBytes()) {
		c.t.Fatal("BTC public M spend successor publication changed")
	}
	spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: []string{id}})
	compactOK(c.t, err)
	if len(spent.Items) != 1 || spent.Items[0].ID != id || spent.Items[0].Spent || spent.Items[0].StableSpent {
		c.t.Fatal("BTC public M spend successor is not unspent")
	}
}
