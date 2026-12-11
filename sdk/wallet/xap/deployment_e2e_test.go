package xap_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"strings"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// This batch reuses the existing real three-chain fixture and actual Indexer
// process. It never injects balances, host blocks or accepted ledger effects.
func (c *compactLive) deploymentBootstrap() {
	t := c.t
	deploy := c.prepare(xapsdk.CompactRequest{Chain: 2, Deployment: &c.manifest.Gas.Registration, Authority: c.keys[3].SpendSecret})
	dp, _ := c.post(0, deploy)
	c.gasRef = c.deploymentRef(0, dp)
	c.register(c.gasRef, c.network.Policy.AssetKey(), c.manifest.Gas.Registration.Definition)
	mint := txcore.MintData{Ref: c.gasRef}
	var outs []txcore.OutputWitness
	for _, s := range []byte{0, 1, 2} {
		amount := new(big.Int).Quo(c.manifest.Gas.Registration.Definition.MintAmount, big.NewInt(3))
		if s == 0 {
			amount.Add(amount, new(big.Int).Mod(c.manifest.Gas.Registration.Definition.MintAmount, big.NewInt(3)))
		}
		outs = append(outs, c.one(c.gasRef, amount, s, 3))
	}
	proof := c.proofs[shape(envelope.Mint, 0, nil, []int{1, 1, 1}).Relation()]
	_, err := c.client.PrepareCompact(c.ctx, xapsdk.CompactRequest{Chain: 2, Mint: &mint, Authority: c.keys[3].SpendSecret, Outputs: outs, ExtraFee: new(big.Int), Sender: c.keys[3].SenderRecovery}, c.network, proof.p, proof.v)
	if !errors.Is(err, txcore.ErrInvalid) {
		t.Fatal("premature Gas mint not rejected by complete relation", err)
	}
	c.advance(0, dp.Height+5)
	p := c.prepare(xapsdk.CompactRequest{Chain: 2, Mint: &mint, Authority: c.keys[3].SpendSecret, Outputs: outs})
	_, created := c.post(0, p)
	for i, s := range []byte{0, 1, 2} {
		c.gasCoins[s] = created[i]
	}
}

func (c *compactLive) deployDefinition(name string, d asset.Definition) (asset.Ref, indexapi.CompactBlock) {
	c.t.Helper()
	gc := c.gasCoins[0]
	c.mature(gc)
	reg := asset.Registration{Ticker: name, Nonce: sha256.Sum256([]byte(name)), IssuerRoot: c.cap(3).OwnerRoot, Definition: d}
	fee := c.fee(0, envelope.Deploy, []int{1}, []int{1}, 0, 0)
	p := c.prepare(xapsdk.CompactRequest{Chain: 2, Deployment: &reg, Authority: c.keys[3].SpendSecret,
		Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), 0, 3)}})
	page, coins := c.post(0, p)
	c.gasCoins[0] = coins[0]
	ref := c.deploymentRef(0, page)
	c.register(ref, p.AssetKey(), d)
	return ref, page
}

func (c *compactLive) deploymentMint(ref asset.Ref, d asset.Definition, slot byte, gc xapsdk.CompactCoin) xapsdk.CompactRequest {
	c.t.Helper()
	fee := c.fee(slot, envelope.Mint, []int{1}, []int{1, 1, 1}, 0, 0)
	a := new(big.Int).Quo(d.MintAmount, big.NewInt(2))
	b := new(big.Int).Sub(d.MintAmount, a)
	r := xapsdk.CompactRequest{Chain: c.chain(slot), Mint: &txcore.MintData{Ref: ref},
		Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, ExtraFee: new(big.Int), Sender: c.keys[3].SenderRecovery,
		Outputs: []txcore.OutputWitness{c.one(ref, a, slot, 3), c.one(ref, b, slot, 4), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), slot, 3)}}
	if d.SelfMint {
		r.Authority = c.keys[3].SpendSecret
	}
	return r
}

func (c *compactLive) deploymentReject(r xapsdk.CompactRequest, reason string) {
	c.t.Helper()
	op := envelope.Transfer
	if r.Mint != nil {
		op = envelope.Mint
	}
	if r.Deployment != nil {
		op = envelope.Deploy
	}
	s := shape(op, 0, nil, nil)
	for _, in := range r.Inputs {
		s.Inputs = append(s.Inputs, len(in.Coin.SUTXO.Assets))
	}
	for _, out := range r.Outputs {
		s.Outputs = append(s.Outputs, len(out.Assets))
	}
	p := c.proofs[s.Relation()]
	if p.p == nil {
		c.t.Fatal("missing deployment negative-case profile", s)
	}
	if r.ExtraFee == nil {
		r.ExtraFee = new(big.Int)
	}
	if r.Sender == ([32]byte{}) {
		r.Sender = c.keys[3].SenderRecovery
	}
	prepared, err := c.client.PrepareCompact(c.ctx, r, c.network, p.p, p.v)
	if prepared != nil || err == nil || reason != "" && !strings.Contains(err.Error(), reason) {
		c.t.Fatalf("expected rejected deployment/mint (%s), got %v", reason, err)
	}
}

func (c *compactLive) deploymentIssued(ref asset.Ref, want *big.Int) {
	c.t.Helper()
	v, err := c.client.AssetView(c.ctx, indexapi.Query{}, c.assets[ref].Key)
	compactOK(c.t, err)
	if v.Issued.Cmp(want) != 0 || v.Definition.MintAmount == nil {
		c.t.Fatal("wrong accepted cumulative issuance", v.Issued, want)
	}
}

func (c *compactLive) deploymentSpendable(coin xapsdk.CompactCoin, want bool) {
	c.t.Helper()
	r, err := c.client.SUTXOs(c.ctx, indexapi.IDsRequest{IDs: []string{indexapi.Hex(coin.ID)}})
	compactOK(c.t, err)
	if len(r.Items) != 1 || r.Items[0].Error != nil || r.Items[0].SUTXO == nil || r.Items[0].SUTXO.Spendable != want {
		c.t.Fatal("mint source maturity mismatch", want, r)
	}
}

func (c *compactLive) runDeploymentRules() {
	c.deploymentBootstrap()
	for _, slot := range []byte{0, 1, 2} {
		c.mature(c.gasCoins[slot])
	}
	c.deploymentActivation()
	c.deploymentInvalid()
	cases := 0
	var lastRef asset.Ref
	var lastSlot byte
	var lastPage indexapi.CompactBlock
	var lastCoin xapsdk.CompactCoin
	for _, mode := range []asset.Mode{asset.Transparent, asset.Shielded} {
		for _, self := range []bool{false, true} {
			for _, unlimited := range []bool{false, true} {
				for _, slot := range []byte{0, 2} {
					if self && slot != 0 {
						continue
					}
					for _, window := range []bool{false, true} {
						c.mature(c.gasCoins[0])
						c.mature(c.gasCoins[slot])
						d := asset.Definition{Mode: mode, Precision: 0, MintAmount: big.NewInt(1000), Supply: big.NewInt(2000), SelfMint: self, MintChain: c.chain(slot), MintWindow: window}
						if self {
							d.Authority = c.cap(3).OwnerRoot
						}
						if unlimited {
							d.Supply = new(big.Int)
						}
						if slot == 0 && cases%2 == 0 {
							d.MintChain = 0 // exercise default network-local Bitcoin
						}
						if window {
							start := c.tip(slot) + 2
							if slot == 0 {
								start = c.tip(0) + 8
							}
							d.MintStart, d.MintEnd = uint32(start), uint32(start)
						}
						ref, dp := c.deployDefinition(fmt.Sprintf("d%02d", cases), d)
						if slot == 0 {
							c.advance(0, dp.Height+5)
						} else {
							c.advance(0, dp.Height+6)
						}
						r := c.deploymentMint(ref, d, slot, c.gasCoins[slot])
						if slot == 2 && cases < 6 {
							for _, wrong := range []byte{0, 1} {
								c.deploymentReject(c.deploymentMint(ref, d, wrong, c.gasCoins[wrong]), "wrong mint chain")
							}
						}
						if window {
							c.deploymentReject(r, "outside mint height window")
							c.advance(slot, uint64(d.MintStart)-1)
						}
						if self {
							bad := r
							bad.Authority = c.keys[4].SpendSecret
							c.deploymentReject(bad, "issuance authority")
						}
						p := c.prepare(r)
						mp, coins := c.post(slot, p)
						c.gasCoins[slot] = coins[2]
						c.deploymentIssued(ref, d.MintAmount)
						if window && mp.Height != uint64(d.MintStart) {
							c.t.Fatal("mint missed closed singleton interval", mp.Height, d.MintStart)
						}
						env, err := p.Envelope()
						compactOK(c.t, err)
						body, err := txcore.Parse(env.Data, c.network.Budget)
						compactOK(c.t, err)
						if body.Mint == nil || body.Mint.Ref != ref || body.IssuerAuth != self {
							c.t.Fatal("amount-free mint identity/authorization changed")
						}
						for _, out := range body.Outputs[:2] {
							entry := out.Assets[0]
							if mode == asset.Shielded && (entry.Kind != txcore.PrivateEntry || entry.Ref != 0 || entry.Amount != nil) || mode == asset.Transparent && (entry.Kind != txcore.PublicEntry || entry.Ref != ref || entry.Amount.Cmp(big.NewInt(500)) != 0) {
								c.t.Fatal("transparent/private output disclosure mismatch")
							}
						}
						received, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, c.chain(slot), mp.Actions[0], c.network, c.keys[4])
						compactOK(c.t, err)
						if len(received) != 1 || c.amount(received[0], ref).Cmp(big.NewInt(500)) != 0 {
							c.t.Fatal("arbitrary recipient recovery failed")
						}
						if slot != 0 {
							c.deploymentSpendable(coins[0], false)
							c.advance(0, dp.Height+11)
							c.deploymentSpendable(coins[0], false)
							spendFee := c.fee(slot, envelope.Transfer, []int{1, 1}, []int{1, 1}, 0, 0)
							spend := xapsdk.CompactRequest{Chain: c.chain(slot), Inputs: []xapsdk.CompactSpend{c.spend(coins[0], 3), c.spend(coins[2], 3)},
								Outputs: []txcore.OutputWitness{c.one(ref, big.NewInt(500), slot, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(coins[2], c.gasRef), spendFee), slot, 3)}}
							if cases < 6 {
								c.deploymentReject(spend, "not mature")
							}
							c.advance(0, dp.Height+12)
							c.deploymentSpendable(coins[0], true)
							if cases < 6 {
								_, spent := c.post(slot, c.prepare(spend))
								c.gasCoins[slot] = spent[1]
							}
						}
						if window {
							c.deploymentReject(c.deploymentMint(ref, d, slot, c.gasCoins[slot]), "outside mint height window")
						}
						lastRef, lastSlot, lastPage, lastCoin = ref, slot, mp, coins[1]
						cases++
						c.t.Logf("DEPLOYMENT_MATRIX case=%d mode=%d self=%t unlimited=%t mint_chain=%d window=%t", cases, mode, self, unlimited, c.chain(slot), window)
					}
				}
			}
		}
	}
	c.deploymentSourceRules()
	c.deploymentConcurrency()
	c.deploymentUnlimited()
	c.deploymentConvenience()
	c.checkNameConsensus()
	c.stop()
	c.start()
	c.deploymentIssued(lastRef, big.NewInt(1000))
	received, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, c.chain(lastSlot), lastPage.Actions[0], c.network, c.keys[4])
	compactOK(c.t, err)
	if len(received) != 1 || received[0].ID != lastCoin.ID {
		c.t.Fatal("cold restart changed mint recipient recovery")
	}
	report := map[string]any{"result": "PASS", "matrix_cases": cases, "scope": "actual three host nodes + independent Indexer + SDK HTTP", "fixed_quantity": true, "arbitrary_recipient": true, "unlimited_above_u128": true, "canonical_concurrent_mint": true, "closed_window": true, "source_h_plus_2d": true, "cold_restart": true, "transactions": c.publications, "full_sdk_tests": false, "pwa_tests": false}
	raw, err := json.MarshalIndent(report, "", "  ")
	compactOK(c.t, err)
	safetySave(c.t, filepath.Join(c.dir, "compact-threechain-report.json"), raw)
	c.t.Logf("DEPLOYMENT_COMBINATIONS_PASS: fixed amount, %d allowed combinations, exact windows, source maturity, arbitrary recipients, concurrency, naming reorg and cold recovery", cases)
}

func (c *compactLive) deploymentInvalid() {
	c.t.Helper()
	gc := c.gasCoins[0]
	fee := c.fee(0, envelope.Deploy, []int{1}, []int{1}, 0, 0)
	base := asset.Registration{Ticker: "validcandidate", Nonce: sha256.Sum256([]byte("invalid-deployment-cases")), IssuerRoot: c.cap(3).OwnerRoot,
		Definition: asset.Definition{Mode: asset.Transparent, MintAmount: big.NewInt(1000), Supply: big.NewInt(2000)}}
	request := func(reg asset.Registration) xapsdk.CompactRequest {
		return xapsdk.CompactRequest{Chain: 2, Deployment: &reg, Authority: c.keys[3].SpendSecret,
			Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)}, Outputs: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), 0, 3)}}
	}
	for _, name := range append(asset.ReservedTickers(), "gas", "ab", "abcdefghijklmnopq", "Bad", "bad_") {
		reg := base.Clone()
		reg.Ticker = name
		c.deploymentReject(request(reg), "")
	}
	for _, cap := range []int64{-1, 999, 1500} {
		reg := base.Clone()
		reg.Definition.Supply = big.NewInt(cap)
		c.deploymentReject(request(reg), "")
	}
	reg := base.Clone()
	reg.Definition.MintAmount = new(big.Int)
	c.deploymentReject(request(reg), "mint amount")
	reg = base.Clone()
	reg.Definition.SelfMint = true
	reg.Definition.Authority = c.cap(4).OwnerRoot
	c.deploymentReject(request(reg), "self mint requires")
	reg = base.Clone()
	reg.Definition.MintWindow = true
	reg.Definition.MintStart, reg.Definition.MintEnd = 10, 9
	c.deploymentReject(request(reg), "inverted mint window")
	for _, self := range []bool{false, true} {
		reg = base.Clone()
		reg.Definition.MintChain = c.chain(1)
		reg.Definition.SelfMint = self
		if self {
			reg.Definition.Authority = reg.IssuerRoot
		}
		c.deploymentReject(request(reg), "mint chain must be Bitcoin or Ethereum")
	}
	reg = base.Clone()
	reg.Definition.MintChain = c.chain(2)
	reg.Definition.SelfMint = true
	reg.Definition.Authority = reg.IssuerRoot
	c.deploymentReject(request(reg), "SelfMint requires Bitcoin mint chain")
	reg = base.Clone()
	reg.Definition.MintChain = uint32(envelope.Ethereum)<<8 | uint32(envelope.Mainnet)
	c.deploymentReject(request(reg), "unsupported mint chain")
	for _, chain := range []uint32{258, 514} {
		r := request(base.Clone())
		r.Chain = chain
		// The ordinary fixture output is still Bitcoin. The protocol must reject
		// the deployment host before interpreting this as a permitted mint chain.
		r.Inputs = []xapsdk.CompactSpend{c.spend(c.gasCoins[byte(chain>>8)], 3)}
		c.deploymentReject(r, "native deployment requires Bitcoin")
	}
	c.assertSpent(2, []envelope.OutPoint{gc.ID}, false)
	c.t.Logf("DEPLOYMENT_INVALID_PASS: %d reserved symbols plus gas, syntax, integral cap, positive batch, issuer and window validation", len(asset.ReservedTickers()))
}

// Give each independent candidate its actual fee and a spendable change unit.
func (c *compactLive) fundBTCCandidates(count int, candidateFee *big.Int) []xapsdk.CompactCoin {
	c.t.Helper()
	funding := new(big.Int).Add(candidateFee, big.NewInt(1))
	funds := make([]xapsdk.CompactCoin, 0, count)
	for len(funds) < count {
		coin := c.gasCoins[0]
		c.mature(coin)
		splitFee := c.fee(0, envelope.Transfer, []int{1}, []int{1, 1}, 0, 0)
		rest := new(big.Int).Sub(c.amount(coin, c.gasRef), funding)
		rest.Sub(rest, splitFee)
		if rest.Sign() <= 0 {
			c.t.Fatal("insufficient BTC GAS for independent candidates")
		}
		_, next := c.post(0, c.prepare(xapsdk.CompactRequest{Chain: c.chain(0), Inputs: []xapsdk.CompactSpend{c.spend(coin, 3)},
			Outputs: []txcore.OutputWitness{c.one(c.gasRef, funding, 0, 3), c.one(c.gasRef, rest, 0, 3)}}))
		funds = append(funds, next[0])
		c.gasCoins[0] = next[1]
	}
	return funds
}

func (c *compactLive) deploymentConcurrency() {
	c.t.Helper()
	d := asset.Definition{Mode: asset.Shielded, MintAmount: big.NewInt(1000), Supply: big.NewInt(2000)}
	ref, dp := c.deployDefinition("mintorder", d)
	c.advance(0, dp.Height+5)
	mintFee := c.fee(0, envelope.Mint, []int{1}, []int{1, 1, 1}, 0, 0)
	funds := c.fundBTCCandidates(3, mintFee)
	var prepared []*xapsdk.PreparedAction
	for _, coin := range funds {
		prepared = append(prepared, c.prepare(c.deploymentMint(ref, d, 0, coin)))
	}
	ids := make([]string, 0, 4)
	for _, p := range prepared {
		ids = append(ids, c.namingRawBTC(p.Bytes()))
	}
	ids = append(ids, c.namingRawBTC(prepared[0].Bytes()))
	c.mineBTC(ids...)
	for i, id := range ids {
		want := "rejected"
		if i < 2 {
			want = "accepted"
		}
		page := c.psxtReceipt(0, id, want)
		if len(page.Actions) != 2 {
			c.t.Fatal("same-block mint count changed", len(page.Actions))
		}
	}
	c.deploymentIssued(ref, big.NewInt(2000))
	c.assertSpent(2, prepared[0].InputIDs(), true)
	c.assertSpent(2, prepared[1].InputIDs(), true)
	c.assertSpent(2, prepared[2].InputIDs(), false)
	c.psxtAbsent(prepared[2])
	c.t.Log("DEPLOYMENT_CONCURRENT_PASS: two independently prepared complete batches accepted in one block, third rejected at cap, identical action not reissued")
}

func (c *compactLive) deploymentUnlimited() {
	c.t.Helper()
	d := asset.Definition{Mode: asset.Shielded, MintAmount: new(big.Int).Lsh(big.NewInt(1), 127), Supply: new(big.Int)}
	ref, dp := c.deployDefinition("unbounded", d)
	c.advance(0, dp.Height+5)
	for i := 0; i < 2; i++ {
		p := c.prepare(c.deploymentMint(ref, d, 0, c.gasCoins[0]))
		_, coins := c.post(0, p)
		c.gasCoins[0] = coins[2]
	}
	c.deploymentIssued(ref, new(big.Int).Lsh(big.NewInt(1), 128))
	c.t.Log("DEPLOYMENT_UNLIMITED_PASS: two u128-sized fixed batches with cumulative issuance 2^128, above the old implicit cap")
}

func (c *compactLive) deploymentConvenience() {
	c.t.Helper()
	d := asset.Definition{Mode: asset.Transparent, MintAmount: big.NewInt(1000), Supply: big.NewInt(3000)}
	ref, dp := c.deployDefinition("mintaddress00001", d)
	c.advance(0, dp.Height+5)
	proof := c.proofs[shape(envelope.Mint, 0, []int{1}, []int{1, 1}).Relation()]
	for _, recipient := range []uint32{3, 4} {
		gc := c.gasCoins[0]
		fee := c.fee(0, envelope.Mint, []int{1}, []int{1, 1}, 0, 0)
		r := xapsdk.MintRequest{Ref: ref, Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)},
			Change: []txcore.OutputWitness{c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), fee), 0, 3)}}
		if recipient == 4 {
			address, err := c.keys[recipient].Address(envelope.Regtest)
			compactOK(c.t, err)
			r.Recipient = address
		}
		p, err := c.client.PrepareMint(c.ctx, c.keys[3], r, c.network, proof.p, proof.v)
		compactOK(c.t, err)
		_, coins := c.post(0, p)
		if len(coins) != 2 || coins[0].SUTXO.OwnerRoot != c.cap(recipient).OwnerRoot || c.amount(coins[0], ref).Cmp(big.NewInt(1000)) != 0 {
			c.t.Fatal("amount-free PrepareMint default/explicit recipient mismatch")
		}
		c.gasCoins[0] = coins[1]
	}
	c.deploymentIssued(ref, big.NewInt(2000))
	c.t.Log("DEPLOYMENT_PREPARE_MINT_PASS: no quantity parameter, default own XAP address and explicit third-party address")
}

func (c *compactLive) deploymentActivation() {
	c.t.Helper()
	d := asset.Definition{Mode: asset.Transparent, MintAmount: big.NewInt(1000), Supply: big.NewInt(2000)}
	ref, page := c.deployDefinition("btc", d)
	if page.Height >= c.manifest.TickerRule.Height {
		c.t.Fatal("legacy-name fixture did not precede fixed activation")
	}
	c.advance(0, c.manifest.TickerRule.Height)
	p := c.prepare(c.deploymentMint(ref, d, 0, c.gasCoins[0]))
	_, coins := c.post(0, p)
	c.gasCoins[0] = coins[2]
	c.deploymentIssued(ref, big.NewInt(1000))
	resolved, err := c.client.ResolveName(c.ctx, indexapi.NameRequest{Name: "xap:f:btc"})
	compactOK(c.t, err)
	if resolved.ID != indexapi.Hex(c.assets[ref].Key) {
		c.t.Fatal("activated reserved list revoked existing legal asset")
	}
	c.t.Log("DEPLOYMENT_ACTIVATION_PASS: pre-activation reserved-name asset remains queryable and mintable after fixed height 200")
}

func (c *compactLive) deploymentRawETH(payload []byte) string {
	c.t.Helper()
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{c.ethAddress, "pending"}, false, &nonce)
	to := ethcommon.HexToAddress(c.ethAddress)
	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1337), Nonce: ethQuantity(c.t, nonce),
		Gas: 250000, GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &to, Value: new(big.Int), Data: payload})
	raw := c.signETIntent(c.ethWallet, to, tx, big.NewInt(etLocalTMaxFee))
	var signed ethtypes.Transaction
	compactOK(c.t, signed.UnmarshalBinary(raw))
	host := signed.Hash().Hex()
	c.etBroadcast(c.chain(2), raw, host)
	c.etLocalTNative(host, raw)
	return strings.TrimPrefix(host, "0x")
}

func (c *compactLive) deploymentSignedETH(host string, payload []byte) []byte {
	c.t.Helper()
	hash := "0x" + host
	var original json.RawMessage
	regtestRPC(c.t, c.eth, "eth_getTransactionByHash", []any{hash}, false, &original)
	var tx ethtypes.Transaction
	compactOK(c.t, tx.UnmarshalJSON(original))
	chain := big.NewInt(1337)
	sender, err := ethtypes.Sender(ethtypes.NewLondonSigner(chain), &tx)
	compactOK(c.t, err)
	if tx.Type() != ethtypes.DynamicFeeTxType || tx.ChainId().Cmp(chain) != 0 || tx.Hash().Hex() != hash ||
		sender != ethcommon.HexToAddress(c.ethAddress) || tx.To() == nil || *tx.To() != sender || !bytes.Equal(tx.Data(), payload) {
		c.t.Fatal("canonical ETH carrier changed its signature, chain or exact XAP payload")
	}
	raw, err := tx.MarshalBinary()
	compactOK(c.t, err)
	c.etLocalTNative(hash, raw)
	return raw
}

func (c *compactLive) deploymentSourceRules() {
	c.t.Helper()
	const slot byte = 2
	eth := c.chain(slot)
	// Reserve the second recipient's fee input before DEPLOY. It must stay
	// spendable even when this particular BTC deployment loses maturity.
	gc := c.gasCoins[slot]
	c.mature(gc)
	fee := c.fee(slot, envelope.Transfer, []int{1, 1}, []int{1, 1}, 0, 0)
	reserve := new(big.Int).Mul(fee, big.NewInt(2))
	splitFee := c.fee(slot, envelope.Transfer, []int{1}, []int{1, 1}, 0, 0)
	change := new(big.Int).Sub(c.amount(gc, c.gasRef), new(big.Int).Add(reserve, splitFee))
	_, split := c.post(slot, c.prepare(xapsdk.CompactRequest{Chain: eth, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)},
		Outputs: []txcore.OutputWitness{c.one(c.gasRef, reserve, slot, 4), c.one(c.gasRef, change, slot, 3)}}))
	c.gasCoins[slot] = split[1]
	d := asset.Definition{Mode: asset.Shielded, MintAmount: big.NewInt(1000), Supply: big.NewInt(2000), MintChain: eth}
	ref, dp := c.deployDefinition("sourceanchor", d)
	deployHost := c.publications[len(c.publications)-1].HostTxID
	checkDeployHost := func(hash string) {
		var original struct{ Tx []string }
		regtestRPC(c.t, c.btc, "getblock", []any{hash, 1}, false, &original)
		if hash != dp.BlockHash || int(ref.TxIndex()) >= len(original.Tx) || original.Tx[ref.TxIndex()] != deployHost {
			c.t.Fatal("BTC deployment moved from its original canonical block and transaction slot", hash, deployHost)
		}
	}
	checkDeployHost(dp.BlockHash)
	c.advance(0, dp.Height+5)
	oldGas := c.gasCoins[slot]
	r := c.deploymentMint(ref, d, slot, oldGas)
	proof := c.proofs[shape(envelope.Mint, 0, []int{1}, []int{1, 1, 1}).Relation()]
	if p, err := c.client.PrepareCompact(c.ctx, r, c.network, proof.p, proof.v); p != nil || !errors.Is(err, indexapi.ErrNotReady) {
		c.t.Fatal("cross-chain mint did not await source h+D", err)
	}
	c.advance(0, dp.Height+6)
	var anchor string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height + 6}, false, &anchor)
	mint := c.prepare(r)
	mintPage, coins := c.post(slot, mint)
	mintFee := c.feeForActionAt(mint, mintPage.Height)
	if mintPage.Fee != nil || mintPage.TotalFee != mintFee.String() {
		c.t.Fatal("ETH mint did not credit its exact protocol fee")
	}
	mintHost := c.publications[len(c.publications)-1].HostTxID
	mintEnv, err := mint.Envelope()
	compactOK(c.t, err)
	mintPayload, err := envelope.Encode(mintEnv, c.network.Budget.Bytes)
	compactOK(c.t, err)
	mintBody, err := txcore.Parse(mintEnv.Data, c.network.Budget)
	compactOK(c.t, err)
	if mintBody.Mint == nil || mintBody.Mint.Ref != ref {
		c.t.Fatal("signed ETH MINT does not refer to the actual BTC deployment slot")
	}
	mintRaw := c.deploymentSignedETH(mintHost, mintPayload)
	c.deploymentSpendable(coins[0], false)
	outputs := []txcore.OutputWitness{c.one(ref, big.NewInt(500), slot, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(coins[2], c.gasRef), fee), slot, 3)}
	q := indexapi.CompactRequest{Chain: eth, Refs: []string{indexapi.RefText(c.gasRef), indexapi.RefText(ref)}, Inputs: []string{indexapi.Hex(coins[0].ID), indexapi.Hex(coins[2].ID)}}
	v, _, err := c.client.CompactSnapshot(c.ctx, q, c.network)
	compactOK(c.t, err)
	sp := c.proofs[shape(envelope.Transfer, 0, []int{1, 1}, []int{1, 1}).Relation()]
	inputs := []txcore.InputWitness{{ID: coins[0].ID, SUTXO: coins[0].SUTXO, SpendSecret: c.keys[3].SpendSecret}, {ID: coins[2].ID, SUTXO: coins[2].SUTXO, SpendSecret: c.keys[3].SpendSecret}}
	// Bypass only the SDK's Spendable convenience gate. The public proof is
	// complete and independently verified before its real host carrier is sent.
	env, err := sp.p.Build(v, inputs, outputs, new(big.Int), c.keys[3].SenderRecovery)
	compactOK(c.t, err)
	result, err := sp.v.Verify(v, env)
	compactOK(c.t, err)
	raw, err := envelope.Encode(env, c.network.Budget.Bytes)
	compactOK(c.t, err)
	host := c.deploymentRawETH(raw)
	spendRaw := c.deploymentSignedETH(host, raw)
	waiting := func() {
		page := c.boundaryPage(slot, host, "pending", "awaiting_maturity")
		if len(page.Actions) != 0 || page.Fee != nil || page.TotalFee != "0" {
			c.t.Fatal("unmature full proof obtained effects or fees", page)
		}
		c.assertSpent(eth, result.SpentSUTXOIDs, false)
		for _, out := range result.Outputs {
			c.absentFee(indexapi.Hex(out.ID))
		}
	}
	waiting()
	c.advance(0, dp.Height+11)
	waiting()
	c.stop()
	c.start()
	waiting()
	c.advance(0, dp.Height+12)
	accepted := c.psxtReceipt(slot, host, "accepted")
	if len(accepted.Actions) != 1 || accepted.Actions[0].TxID != indexapi.Hex(result.TxID) || accepted.Fee != nil || accepted.TotalFee != fee.String() {
		c.t.Fatal("source h+2D did not reconsider complete waiting proof", accepted)
	}
	c.assertSpent(eth, result.SpentSUTXOIDs, true)
	checkReplay := func() {
		for _, want := range []struct {
			host, block, p, fee string
		}{
			{mintHost, mintPage.BlockHash, indexapi.Hex(mint.TxID()), mintFee.String()},
			{host, accepted.BlockHash, indexapi.Hex(result.TxID), fee.String()},
		} {
			page := c.psxtReceipt(slot, want.host, "accepted")
			if page.BlockHash != want.block || len(page.Actions) != 1 || page.Actions[0].TxID != want.p ||
				page.Fee != nil || page.TotalFee != want.fee {
				c.t.Fatal("source replay changed the original ETH inclusion, action or fee", want, page)
			}
		}
		if !bytes.Equal(mintRaw, c.deploymentSignedETH(mintHost, mintPayload)) ||
			!bytes.Equal(spendRaw, c.deploymentSignedETH(host, raw)) {
			c.t.Fatal("BTC reorg changed the original signed ETH bytes")
		}
		c.deploymentIssued(ref, big.NewInt(1000))
		c.assertSpent(eth, mint.InputIDs(), true)
		c.assertSpent(eth, result.SpentSUTXOIDs, true)
	}
	// Replacing blocks after h+D preserves both accepted actions.
	var tail string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height + 12}, false, &tail)
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{tail}, false, &ignored)
	c.reorgEmptyBTC(dp.Height + 13)
	checkReplay()
	c.requireStable(c.chain(0), dp.Height+6)
	c.deploymentSpendable(coins[1], true)
	probe := xapsdk.CompactRequest{Chain: eth, Inputs: []xapsdk.CompactSpend{c.spend(coins[1], 4), c.spend(split[0], 4)},
		Outputs:  []txcore.OutputWitness{c.one(ref, c.amount(coins[1], ref), slot, 4), c.one(c.gasRef, new(big.Int).Sub(reserve, fee), slot, 4)},
		ExtraFee: new(big.Int), Sender: c.keys[4].SenderRecovery}
	_ = c.prepare(probe)
	// A short canonical tip cannot authenticate the old stable maturity cut.
	regtestRPC(c.t, c.btc, "invalidateblock", []any{anchor}, false, &ignored)
	var deployBlock string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height}, false, &deployBlock)
	if c.tip(0) != dp.Height+5 {
		c.t.Fatal("replacing h+D did not retreat below maturity")
	}
	checkDeployHost(deployBlock)
	var shortHash string
	regtestRPC(c.t, c.btc, "getbestblockhash", nil, false, &shortHash)
	coinQuery := indexapi.IDsRequest{IDs: []string{indexapi.Hex(coins[1].ID)}}
	checkWallet := func() (bool, bool) {
		status, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		query := indexapi.Query{}
		if status.Ready {
			query.ExpectedView = &status.LiveView
		}
		coinQuery.Query, probe.Query = query, query
		rows, readErr := c.client.SUTXOs(c.ctx, coinQuery)
		prepared, prepareErr := c.client.PrepareCompact(c.ctx, probe, c.network, sp.p, sp.v)
		spendable := len(rows.Items) == 1 && rows.Items[0].SUTXO != nil && rows.Items[0].SUTXO.Spendable
		tip, _ := status.LiveView.Tip(c.chain(0))
		c.t.Logf("BTC retreat node=%d/%s indexer=%d/%s ready=%t output=%s spendable=%t read_err=%v prepared=%t prepare_err=%v",
			dp.Height+5, shortHash, tip.Height, tip.Hash, status.Ready, coinQuery.IDs[0], spendable, readErr, prepared != nil, prepareErr)
		if !status.Ready {
			return true, errors.Is(readErr, indexapi.ErrNotReady) && prepared == nil && errors.Is(prepareErr, indexapi.ErrNotReady)
		}
		blocked := readErr == nil && len(rows.Items) == 1 && rows.Items[0].SUTXO != nil && !spendable &&
			prepared == nil && (errors.Is(prepareErr, xapsdk.ErrPersonalImmature) || errors.Is(prepareErr, indexapi.ErrNotReady))
		return tip.Height == int64(dp.Height+5) && tip.Hash == shortHash, blocked
	}
	observed := false
	defer func() {
		if !observed && c.t.Failed() {
			checkWallet()
		}
	}()
	c.boundaryWait(func() bool {
		status, err := c.client.Status(c.ctx)
		tip, _ := status.LiveView.Tip(c.chain(0))
		return err == nil && (!status.Ready || tip.Height == int64(dp.Height+5) && tip.Hash == shortHash)
	})
	observed = true
	if current, blocked := checkWallet(); !current || !blocked {
		c.t.Fatal("wallet could not confirm that the second recipient's mint output was frozen on the shorter canonical BTC prefix")
	}
	var finalHash string
	regtestRPC(c.t, c.btc, "getbestblockhash", nil, false, &finalHash)
	if finalHash != shortHash {
		c.t.Fatal("canonical BTC head changed during the wallet maturity check")
	}
	c.reorgEmptyBTC(dp.Height + 14)
	c.waitHeads()
	var replacement string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height + 6}, false, &replacement)
	if replacement == anchor || c.tip(0) != dp.Height+14 {
		c.t.Fatal("source test did not reconfirm h+D on a replacement branch")
	}
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height}, false, &deployBlock)
	checkDeployHost(deployBlock)
	checkReplay()

	// A separate fork removes the actual BTC DEPLOY carrier from its slot.
	var parent string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height - 1}, false, &parent)
	regtestRPC(c.t, c.btc, "invalidateblock", []any{dp.BlockHash}, false, &ignored)
	if c.tip(0) != dp.Height-1 {
		c.t.Fatal("deployment rollback did not detach the actual deployment block")
	}
	c.reorgEmptyBTC(dp.Height + 15)
	c.waitHeads()
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height}, false, &deployBlock)
	var newBlock struct {
		PreviousBlockHash string
		Tx                []string
	}
	regtestRPC(c.t, c.btc, "getblock", []any{deployBlock, 1}, false, &newBlock)
	if deployBlock == dp.BlockHash || newBlock.PreviousBlockHash != parent || len(newBlock.Tx) != 1 {
		c.t.Fatal("replacement deployment block did not exclude the original host slot")
	}
	checkRollback := func() {
		if _, err := c.client.AssetView(c.ctx, indexapi.Query{}, c.assets[ref].Key); !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatal("orphaned BTC deployment remains registered", err)
		}
		btcPage, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: c.chain(0), Height: dp.Height, BlockHash: deployBlock, Limit: 100})
		compactOK(c.t, err)
		if !btcPage.Done || len(btcPage.Actions) != 0 || btcPage.Fee != nil || btcPage.TotalFee != "0" {
			c.t.Fatal("replacement BTC block retained the detached deployment fee", btcPage)
		}
		mintAfter := c.boundaryPage(slot, mintHost, "rejected", "invalid_source")
		spendAfter := c.boundaryPage(slot, host, "pending", "awaiting_source")
		if mintAfter.BlockHash != mintPage.BlockHash || spendAfter.BlockHash != accepted.BlockHash {
			c.t.Fatal("BTC rollback moved the original ETH carrier positions")
		}
		for _, page := range []indexapi.CompactBlock{mintAfter, spendAfter} {
			if len(page.Actions) != 0 || page.Fee != nil || page.TotalFee != "0" {
				c.t.Fatal("detached BTC deployment retained ETH effects or fees", page)
			}
		}
		c.psxtAbsent(mint)
		for _, out := range result.Outputs {
			c.absentFee(indexapi.Hex(out.ID))
		}
		c.assertSpent(eth, []envelope.OutPoint{oldGas.ID}, false)
	}
	checkRollback()
	c.stop()
	c.start()
	checkRollback()
	// Restore the original deployment branch before the following cases use
	// the wallet's real native change and accepted GAS outputs.
	regtestRPC(c.t, c.btc, "invalidateblock", []any{deployBlock}, false, &ignored)
	regtestRPC(c.t, c.btc, "reconsiderblock", []any{dp.BlockHash}, false, &ignored)
	c.waitHeads()
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height}, false, &deployBlock)
	checkDeployHost(deployBlock)
	checkReplay()
	recovered, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, eth, accepted.Actions[0], c.network, c.keys[3])
	compactOK(c.t, err)
	if len(recovered) != 2 || len(result.Outputs) != 2 || recovered[1].ID != result.Outputs[1].ID {
		c.t.Fatal("restored source did not recover the exact ETH GAS successor", recovered)
	}
	c.gasCoins[slot] = recovered[1]
	c.t.Log("DEPLOYMENT_SOURCE_RULES_PASS: cold maturity wait, same ETH original and fees under replacement h+D, detached BTC deployment removes mint and descendant effects")
}

func (c *compactLive) runGasBatches() {
	c.deploymentBootstrap()
	q := c.manifest.Gas.Registration.Definition.MintAmount
	cap := c.manifest.Gas.Registration.Definition.Supply
	if cap.Cmp(new(big.Int).Mul(q, big.NewInt(2))) != 0 {
		c.t.Fatal("controlled multi-batch GAS fixture must use exactly two batches")
	}
	c.deploymentIssued(c.gasRef, q)
	view, _, err := c.client.CompactSnapshot(c.ctx, indexapi.CompactRequest{Chain: 2, Refs: []string{indexapi.RefText(c.gasRef)}, MintRef: indexapi.RefText(c.gasRef)}, c.network)
	compactOK(c.t, err)
	if !view.GasReady {
		c.t.Fatal("first successful GAS batch did not set ready before cap")
	}
	fee := new(big.Int)
	net := new(big.Int).Set(q)
	a := new(big.Int).Quo(net, big.NewInt(3))
	b := new(big.Int).Sub(net, new(big.Int).Mul(a, big.NewInt(2)))
	outs := []txcore.OutputWitness{c.one(c.gasRef, a, 0, 3), c.one(c.gasRef, a, 0, 4), c.one(c.gasRef, b, 0, 3)}
	r := xapsdk.CompactRequest{Chain: 2, Mint: &txcore.MintData{Ref: c.gasRef}, Authority: c.keys[3].SpendSecret, Outputs: outs}
	p := c.prepare(r)
	page, coins := c.post(0, p)
	c.deploymentIssued(c.gasRef, cap)
	if len(p.InputIDs()) != 0 || page.Fee != nil || page.TotalFee != "0" {
		c.t.Fatal("authorized subsequent GAS SelfMint must have zero inputs and zero protocol fee", page.Fee)
	}
	total := new(big.Int)
	for _, coin := range coins {
		total.Add(total, c.amount(coin, c.gasRef))
	}
	if total.Cmp(q) != 0 {
		c.t.Fatal("GAS SelfMint must distribute the complete fixed issuance amount")
	}
	c.deploymentReject(r, "supply exhausted")
	c.stop()
	c.start()
	c.deploymentIssued(c.gasRef, cap)
	coldPage, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Chain: 2, Height: page.Height, BlockHash: page.BlockHash, Limit: 100})
	compactOK(c.t, err)
	if coldPage.BlockHash != page.BlockHash || coldPage.Fee != nil || coldPage.TotalFee != "0" {
		c.t.Fatal("cold replay changed the second mint block or invented a fee")
	}
	c.absentFee(coldPage.BlockHash + ":0")
	report := map[string]any{"result": "PASS", "scope": "controlled two-batch GAS instance only; main cap remains 10,000,000,000 GAS", "mint_amount_base_units": q.String(), "cap_base_units": cap.String(), "first_batch_ready": true, "second_batch_no_old_inputs": true, "second_batch_fee": fee.String(), "second_batch_net": net.String(), "third_batch_rejected": true, "cold_restart": true, "transactions": c.publications}
	raw, err := json.MarshalIndent(report, "", "  ")
	compactOK(c.t, err)
	safetySave(c.t, filepath.Join(c.dir, "compact-threechain-report.json"), raw)
	c.t.Log("GAS_MULTIBATCH_PASS: controlled cap=2q, both authorized fixed batches free, no fee issuance, cap enforcement and cold restore")
}
