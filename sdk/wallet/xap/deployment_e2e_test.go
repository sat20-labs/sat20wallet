package xap_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"strings"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snpsbt "github.com/sat20-labs/satoshinet/btcutil/psbt"
	sntxscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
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
	var lastPage indexapi.CompactBlock
	var lastCoin xapsdk.CompactCoin
	for _, mode := range []asset.Mode{asset.Transparent, asset.Shielded} {
		for _, self := range []bool{false, true} {
			for _, unlimited := range []bool{false, true} {
				for _, slot := range []byte{0, 1, 2} {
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
						if slot != 0 && cases < 6 {
							wrong := byte((int(slot) + 1) % 3)
							c.deploymentReject(c.deploymentMint(ref, d, wrong, c.gasCoins[wrong]), "wrong mint chain")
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
						received, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, c.chain(slot), mp.Actions[0], c.network, c.keys[4], false)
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
						lastRef, lastPage, lastCoin = ref, mp, coins[1]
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
	received, err := c.client.RecoverCompactAction(c.ctx, indexapi.Query{}, c.chain(2), lastPage.Actions[0], c.network, c.keys[4], false)
	compactOK(c.t, err)
	if len(received) != 1 || received[0].ID != lastCoin.ID {
		c.t.Fatal("cold restart changed mint recipient recovery")
	}
	report := map[string]any{"result": "PASS", "matrix_cases": cases, "scope": "actual three host nodes + independent Indexer + SDK HTTP", "fixed_quantity": true, "arbitrary_recipient": true, "unlimited_above_u128": true, "canonical_concurrent_mint": true, "closed_window": true, "source_h_plus_2d": true, "cold_restart": true, "transactions": c.publications, "full_sdk_tests": false, "pwa_tests": false}
	raw, err := json.MarshalIndent(report, "", "  ")
	compactOK(c.t, err)
	safetySave(c.t, filepath.Join(c.dir, "compact-threechain-report.json"), raw)
	c.t.Log("DEPLOYMENT_COMBINATIONS_PASS: fixed amount, 48 combinations, exact windows, source maturity, arbitrary recipients, concurrency, naming reorg and cold recovery")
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

func (c *compactLive) deploymentConcurrency() {
	c.t.Helper()
	d := asset.Definition{Mode: asset.Shielded, MintAmount: big.NewInt(1000), Supply: big.NewInt(2000)}
	ref, dp := c.deployDefinition("mintorder", d)
	c.advance(0, dp.Height+5)
	var funds []xapsdk.CompactCoin
	for i := 0; i < 3; i++ {
		gc := c.gasCoins[0]
		fee := c.fee(0, envelope.Transfer, []int{1}, []int{1, 1}, 0, 0)
		p := c.prepare(xapsdk.CompactRequest{Chain: 2, Inputs: []xapsdk.CompactSpend{c.spend(gc, 3)},
			Outputs: []txcore.OutputWitness{c.one(c.gasRef, big.NewInt(1000), 0, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(gc, c.gasRef), new(big.Int).Add(big.NewInt(1000), fee)), 0, 3)}})
		_, coins := c.post(0, p)
		funds = append(funds, coins[0])
		c.gasCoins[0] = coins[1]
	}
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

func (c *compactLive) deploymentRawSN(payload []byte) string {
	c.t.Helper()
	var prev snwire.MsgTx
	compactOK(c.t, prev.Deserialize(bytes.NewReader(c.funding[1])))
	out := prev.TxOut[c.fundIndex[1]]
	carrier, err := sntxscript.NewScriptBuilder().AddOp(sntxscript.OP_RETURN).AddFullData(payload).Script()
	compactOK(c.t, err)
	tx := snwire.NewMsgTx(snwire.TxVersion)
	point := snwire.OutPoint{Hash: prev.TxHash(), Index: c.fundIndex[1]}
	tx.AddTxIn(snwire.NewTxIn(&point, nil, nil))
	tx.AddTxOut(snwire.NewTxOut(0, nil, carrier))
	tx.AddTxOut(snwire.NewTxOut(out.Value-1000, nil, bytes.Clone(out.PkScript)))
	packet, err := snpsbt.NewFromUnsignedTx(tx)
	compactOK(c.t, err)
	packet.Inputs[0].WitnessUtxo, packet.Inputs[0].NonWitnessUtxo = out, &prev
	signed, err := c.signer.SignSatoshiNetPSBT(packet)
	compactOK(c.t, err)
	compactOK(c.t, snpsbt.MaybeFinalizeAll(signed))
	final, err := snpsbt.Extract(signed)
	compactOK(c.t, err)
	var raw bytes.Buffer
	compactOK(c.t, final.Serialize(&raw))
	var id string
	regtestRPC(c.t, c.sn, "sendrawtransaction", []any{hex.EncodeToString(raw.Bytes()), false}, false, &id)
	var blocks []string
	regtestRPC(c.t, c.sn, "generate", []any{1}, false, &blocks)
	if len(blocks) != 1 || id != final.TxHash().String() {
		c.t.Fatal("raw SN proof carrier was not mined")
	}
	c.funding[1], c.fundIndex[1] = raw.Bytes(), 1
	c.waitHeads()
	return id
}

func (c *compactLive) deploymentSourceRules() {
	c.t.Helper()
	d := asset.Definition{Mode: asset.Shielded, MintAmount: big.NewInt(1000), Supply: big.NewInt(2000), MintChain: c.chain(1)}
	ref, dp := c.deployDefinition("sourceanchor", d)
	c.advance(0, dp.Height+5)
	oldGas := c.gasCoins[1]
	r := c.deploymentMint(ref, d, 1, oldGas)
	proof := c.proofs[shape(envelope.Mint, 0, []int{1}, []int{1, 1, 1}).Relation()]
	if p, err := c.client.PrepareCompact(c.ctx, r, c.network, proof.p, proof.v); p != nil || !errors.Is(err, indexapi.ErrNotReady) {
		c.t.Fatal("cross-chain mint did not await source h+D", err)
	}
	c.advance(0, dp.Height+6)
	var anchor string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height + 6}, false, &anchor)
	mint := c.prepare(r)
	mintPage, coins := c.post(1, mint)
	if mintPage.Fee != nil || mintPage.TotalFee != "0" {
		c.t.Fatal("SatoshiNet mint must not create an XAP protocol pool fee")
	}
	mintHost := c.publications[len(c.publications)-1].HostTxID
	c.deploymentSpendable(coins[0], false)
	fee := c.fee(1, envelope.Transfer, []int{1, 1}, []int{1, 1}, 0, 0)
	outputs := []txcore.OutputWitness{c.one(ref, big.NewInt(500), 1, 3), c.one(c.gasRef, new(big.Int).Sub(c.amount(coins[2], c.gasRef), fee), 1, 3)}
	q := indexapi.CompactRequest{Chain: c.chain(1), Refs: []string{indexapi.RefText(c.gasRef), indexapi.RefText(ref)}, Inputs: []string{indexapi.Hex(coins[0].ID), indexapi.Hex(coins[2].ID)}}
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
	host := c.deploymentRawSN(raw)
	waiting := func() {
		page := c.psxtReceipt(1, host, "rejected")
		status, err := c.client.TransactionStatus(c.ctx, c.chain(1), host)
		compactOK(c.t, err)
		if len(status.Actions) != 1 || status.Actions[0].Reason != "awaiting_maturity" || len(page.Actions) != 0 || page.Fee != nil || page.TotalFee != "0" {
			c.t.Fatal("unmature full proof obtained effects/fees or wrong waiting cause", status, page)
		}
		c.assertSpent(c.chain(1), result.SpentSUTXOIDs, false)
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
	accepted := c.psxtReceipt(1, host, "accepted")
	if len(accepted.Actions) != 1 || accepted.Actions[0].TxID != indexapi.Hex(result.TxID) || accepted.Fee != nil || accepted.TotalFee != "0" {
		c.t.Fatal("source h+2D did not reconsider complete waiting proof", accepted)
	}
	c.assertSpent(c.chain(1), result.SpentSUTXOIDs, true)
	// Replacing blocks strictly after h+D must retain this authenticated mint
	// and its now-mature descendant. Then replace the anchor itself.
	var tail string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height + 12}, false, &tail)
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{tail}, false, &ignored)
	c.reorgEmptyBTC(dp.Height + 13)
	c.waitHeads()
	c.psxtReceipt(1, mintHost, "accepted")
	c.psxtReceipt(1, host, "accepted")
	c.deploymentIssued(ref, big.NewInt(1000))
	regtestRPC(c.t, c.btc, "invalidateblock", []any{anchor}, false, &ignored)
	c.reorgEmptyBTC(dp.Height + 14)
	c.waitHeads()
	var replacement string
	regtestRPC(c.t, c.btc, "getblockhash", []any{dp.Height + 6}, false, &replacement)
	if replacement == anchor {
		c.t.Fatal("deep source test did not replace h+D hash")
	}
	checkRollback := func() {
		c.absentFee(mintPage.BlockHash + ":0")
		c.absentFee(accepted.BlockHash + ":0")
		c.deploymentIssued(ref, new(big.Int))
		c.psxtReceipt(1, mintHost, "rejected")
		c.psxtReceipt(1, host, "rejected")
		c.psxtAbsent(mint)
		for _, out := range result.Outputs {
			c.absentFee(indexapi.Hex(out.ID))
		}
		c.assertSpent(c.chain(1), []envelope.OutPoint{oldGas.ID}, false)
	}
	checkRollback()
	c.stop()
	c.start()
	checkRollback()
	c.gasCoins[1] = oldGas
	c.t.Log("DEPLOYMENT_SOURCE_RULES_PASS: full premature consumer held without effects/fees, cold wait, h+2D reconsideration, shallow anchor survival and deep anchor rollback of mint plus descendants")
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
