//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && (darwin || linux)

package xap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// A mature coinbase avoids even a funding transfer. The node has no
// transactions submitted to its mempool at any point in this test.
func planACoinbase(t *testing.T, n *btcRegNode, addr string, script []byte) (*wire.MsgTx, [32]byte) {
	t.Helper()
	ctx := context.Background()
	var first, head string
	for h := 0; h < 101; {
		count := min(10, 101-h)
		var blocks []string
		n.call(t, ctx, "", "generatetoaddress", []any{count, addr}, &blocks)
		if len(blocks) != count {
			t.Fatal("incomplete regtest chain")
		}
		if h == 0 {
			first = blocks[0]
		}
		head = blocks[count-1]
		h += count
	}
	n.waitTip(t, 101)
	var data string
	n.call(t, ctx, "", "getblock", []any{first, 0}, &data)
	raw, err := hex.DecodeString(data)
	if err != nil {
		t.Fatal(err)
	}
	var b wire.MsgBlock
	if err = b.Deserialize(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	if b.BlockHash().String() != first || len(b.Transactions) != 1 {
		t.Fatal("wrong funding block")
	}
	prev := b.Transactions[0]
	utxo := n.utxo(t, ctx, prev.TxHash().String(), 0, true)
	if utxo == nil || utxo.Confirmations != 101 || len(prev.TxOut) == 0 || prev.TxOut[0].Value <= 0 ||
		!bytes.Equal(prev.TxOut[0].PkScript, script) || utxo.ScriptPubKey.Hex != hex.EncodeToString(script) {
		t.Fatal("funding output is not confirmed for the intended owner")
	}
	block, err := indexapi.ParseID(head)
	if err != nil {
		t.Fatal(err)
	}
	return prev, block
}

// Recover real, confirmed conversions from the BTC Indexer. The final
// SendM only goes to Core's testmempoolaccept, never to broadcast.
func TestAccountMPlanABTCSignedIncome(t *testing.T) {
	runPlanABTCIncome(t, checkPlanASigned)
}

func TestAccountMPlanABTCPreflight(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	net := &chaincfg.RegressionNetParams
	u, a, b, importKeys := freshMAccounts(t)
	chain := envelope.Context{Universe: u, Chain: uint32(envelope.Regtest)}
	payer, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(a, "", net), 0)
	ck(err)
	payee, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(b, "", net), 1)
	ck(err)
	from, err := payer.BTCMInvoice(chain)
	ck(err)
	to, err := payee.BTCMInvoice(chain)
	ck(err)
	source, target := acctScript(t, from.Address, net), acctScript(t, to.Address, net)
	ck(accountbtc.CheckInvoice(chain, source, from.View, from.Signature))
	ck(accountbtc.CheckInvoice(chain, target, to.View, to.Signature))
	node := startBTCNode(t)
	prev, block := planACoinbase(t, node, from.Address, source)

	// The XAP history is a private fixture. Bitcoin only authenticates
	// the real vin, vout, signature, data carrier and host fee here.
	hash := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	alice, bob := sha256.Sum256(source), sha256.Sum256(target)
	ledger := m.RunLedger{Domain: hash("plan A regtest fixture"), Bindings: m.RunBindings{alice: from.View, bob: to.View}}
	reg := m.NewIncRegistry()
	parent := planAPrefix{hash: hash("activation parent")}
	covered, err := parent.advance(planABlock{1, parent.hash, hash("s1"), 100, 2000})
	ck(err)
	sys := localIncomeSystem(t)
	host := planABTCHost{node: node, chain: chain, payer: payer, from: from, to: to,
		funding: acctSpend{prev: boundaryBytes(t, prev)}, height: 101}
	type sample struct {
		count   int
		view    m.RunView
		req     m.Request
		payment m.RunPayment
	}
	var samples []sample
	var size int
	var vsize int64
	// Keep the same credential, funding outpoint, invoice and keys. Each
	// larger fixture has a distinct block end within the same H < E range.
	count := 0
	for _, n := range []int{1, 9, 10, 257, 1000} {
		if n > 1 {
			var blocks []string
			node.call(t, context.Background(), "", "generatetoaddress", []any{1, from.Address}, &blocks)
			if len(blocks) != 1 {
				t.Fatal("missing regtest block")
			}
			host.height++
			node.waitTip(t, host.height)
			block, err = indexapi.ParseID(blocks[0])
			ck(err)
		}
		var first m.Recovered
		for count < n {
			id := m.AssetID{Instance: u, Chain: uint16(chain.Chain), Deployment: hash(fmt.Sprintf("asset/%d", count))}
			ck(reg.Add(id, big.NewInt(100)))
			note, raw, err := reg.Snapshot().Grant(count, big.NewInt(100))
			ck(err)
			at, err := ledger.Credit(alice, raw)
			ck(err)
			if at != uint64(count) {
				t.Fatal("unexpected income position")
			}
			if count == 0 {
				first = note
			}
			count++
		}
		h := uint64(host.height)
		view, err := ledger.Certify(covered.btcCoverage(h, h, block, block), reg.Snapshot())
		ck(err)
		if n == 1 {
			start := time.Now()
			ck(sys.Accumulate(view, alice, 0, first))
			t.Logf("initial sync=%s", time.Since(start))
		}
		req := m.Request{Domain: view.Domain, StateRef: view.Ref, From: alice, To: bob, SenderView: from.View, RecipientView: to.View}
		k := importKeys(a, 0)
		start := time.Now()
		p, err := sys.Pay(view, req, m.RunDebit{}, k.ViewSecret, 0, big.NewInt(40))
		k.Clear()
		ck(err)
		t.Logf("holdings=%d height=%d prove=%s", n, host.height, time.Since(start))
		check, decoded, tx := planACoreCheck(t, host, view, p)
		if check != req {
			t.Fatal("signed another payment request")
		}
		if n == 1 {
			size, vsize = len(tx.Bytes()), tx.VBytes()
		} else {
			if len(tx.Bytes()) != size || tx.VBytes() != vsize {
				t.Fatalf("%d holdings changed the signed size", n)
			}
			for _, old := range samples {
				if decoded.NF != old.payment.NF || decoded.Seal == old.payment.Seal || view.Ref == old.view.Ref {
					t.Fatal("changed debit marker or repeated income seal or view")
				}
			}
		}
		samples = append(samples, sample{n, view, check, decoded})
	}
	ck(sys.ResetIncome())
	for _, x := range samples {
		start := time.Now()
		ck(sys.Verify(x.view, x.req, x.payment))
		t.Logf("holdings=%d verify=%s, preflight only", x.count, time.Since(start))
		other := importKeys(b, 1)
		received, err := x.view.Open(x.req, x.payment, other.ViewSecret, true)
		other.Clear()
		ck(err)
		if received.AssetIndex != 0 || received.Amount.Int64() != 40 {
			t.Fatal("recipient could not open the signed payment")
		}
	}
}

// The conversion-only fixture verifies the signed payment locally.
func checkPlanASigned(t *testing.T, h planABTCHost, sys *m.RunSystem, view m.RunView, p m.RunPayment) (m.Request, m.RunPayment) {
	t.Helper()
	check, decoded, _ := planACoreCheck(t, h, view, p)
	if err := sys.ResetIncome(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := sys.Verify(view, check, decoded); err != nil {
		t.Fatal(err)
	}
	t.Logf("verify=%s, preflight only", time.Since(start))
	return check, decoded
}

// Never broadcasts. The separate settlement test submits these exact bytes
// to its private regtest after the Core verdict.
func planACoreCheck(t *testing.T, h planABTCHost, view m.RunView, p m.RunPayment) (m.Request, m.RunPayment, *xap.SignedBTCAccount) {
	t.Helper()
	return planACoreTimed(t, h, view, p, time.Time{})
}

func planMIntent(t *testing.T, h planABTCHost, view m.RunView, p m.RunPayment, point wire.OutPoint, source, target []byte) account.MIntent {
	t.Helper()
	if p.Steps != 0 || len(p.Fold) != 196 || len(p.Proof) != 128 || p.Size() != 484 {
		t.Fatal("unexpected proof shape")
	}
	parts := bytes.Join([][]byte{p.NF[:], p.Next[:], p.Seal[:], p.Fold, p.Proof}, nil)
	i := account.MIntent{Mode: account.SendM, Count: 1, From: hex.EncodeToString(source), To: hex.EncodeToString(target),
		Funding: envelope.OutPointBytes(point), Ref: hex.EncodeToString(view.Ref[:]), Sender: h.from.View, Recipient: h.to.View,
		Delta: p.Delta, Cipher: p.Cipher, Proof: parts}
	i.SetRootHeight(view.ReferenceHeight())
	return i
}

func planACoreTimed(t *testing.T, h planABTCHost, view m.RunView, p m.RunPayment, confirmed time.Time) (m.Request, m.RunPayment, *xap.SignedBTCAccount) {
	t.Helper()
	return planCoreOriginal(t, h, view, p, confirmed, nil, xap.BTCAccountRequest{})
}

// With an SDK-prepared request, verify the same original that the online
// signer releases. The independent host checks below apply to both paths.
func planCoreOriginal(t *testing.T, h planABTCHost, view m.RunView, p m.RunPayment, confirmed time.Time,
	client *xap.IndexClient, prepared xap.BTCAccountRequest) (m.Request, m.RunPayment, *xap.SignedBTCAccount) {
	t.Helper()
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	node, chain, from, to := h.node, h.chain, h.from, h.to
	source, target := acctScript(t, from.Address, net), acctScript(t, to.Address, net)
	prev := boundaryTx(t, h.funding.prev)
	point := wire.OutPoint{Hash: prev.TxHash(), Index: h.funding.vout}
	if node.tip(t, ctx) != h.height || int(point.Index) >= len(prev.TxOut) ||
		!bytes.Equal(prev.TxOut[point.Index].PkScript, source) || h.payer.Address() != from.Address {
		t.Fatal("unexpected preflight funding or head")
	}
	input := prev.TxOut[point.Index]
	height := uint64(h.height) + 1
	rates, err := amount.FeeRatesAt(chain.Chain, height)
	ck(err)
	fee := rates.NewFee()
	ck(fee.Add(amount.FeeAssetHidden, true))
	ck(fee.Add(amount.FeeAssetHidden, false))
	gas, err := fee.Quote(acctGasPrec, 0, new(big.Int))
	ck(err)
	if gas.Cmp(acctGas(30)) != 0 {
		t.Fatal("wrong M tariff")
	}
	intent := planMIntent(t, h, view, p, point, source, target)
	ins := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: gas, Private: &intent, Invoice: to.Signature}
	draft := acctReq(h.funding, ins, []string{to.Address})
	signStart := time.Now()
	var signed *xap.SignedBTCAccount
	if client == nil {
		signed, err = xap.SignBTCAccount(ctx, h.payer, net, chain, draft)
	} else {
		signed, err = client.SignBTCAccount(ctx, h.payer, net, chain, prepared)
	}
	ck(err)
	signedAt := time.Now()
	raw := signed.Bytes()
	tx := boundaryTx(t, raw)
	payload, found, err := accountbtc.Recognize(tx, draft.MaxCarrierBytes)
	ck(err)
	if !found || len(tx.TxIn) != 1 || len(tx.TxOut) != 3 || tx.TxIn[0].PreviousOutPoint != point ||
		!bytes.Equal(tx.TxOut[0].PkScript, target) || !bytes.Equal(tx.TxOut[1].PkScript, source) ||
		tx.TxOut[2].Value != 0 || input.Value-tx.TxOut[0].Value-tx.TxOut[1].Value != signed.FeeSat() {
		t.Fatal("wrong host funding, change, recipient or fee")
	}
	env, err := envelope.Decode(payload, draft.MaxCarrierBytes)
	ck(err)
	auth := to.Signature
	if client != nil && prepared.Instruction.Private.PriorView() {
		intent = *prepared.Instruction.Private
		auth = nil
	}
	if len(env.Proofs) != 420 || !bytes.Equal(env.Proofs, intent.Proof) || !bytes.Equal(env.Authorization, auth) {
		t.Fatal("incorrect compact proof or invoice in signed bytes")
	}

	// Resolve verifies the Taproot signature and binds the actual output.
	resolved, err := accountbtc.Resolve(tx, []*wire.TxOut{input}, chain, height, draft.MaxCarrierBytes)
	ck(err)
	if !resolved.MatchIntent(&intent) {
		t.Fatal("wire payment did not match its historical reference and parties")
	}
	wireIntent := resolved.Private
	if wireIntent == nil || resolved.TxID != signed.HostTxID() || resolved.GasFee.Cmp(gas) != 0 || resolved.FeePayer != intent.From ||
		wireIntent.InvalidRecipient || wireIntent.Mode != account.SendM || wireIntent.From != intent.From || wireIntent.To != intent.To ||
		wireIntent.Output != 0 || wireIntent.Funding != intent.Funding || wireIntent.Count != 1 || wireIntent.Amount != nil ||
		wireIntent.Sender != from.View || wireIntent.Recipient != to.View || wireIntent.Ref != intent.Ref ||
		wireIntent.Delta != p.Delta || wireIntent.Cipher != p.Cipher || !bytes.Equal(wireIntent.Proof, intent.Proof) {
		t.Fatal("signed intent differs from the approved local request")
	}
	ref, err := indexapi.ParseID(wireIntent.Ref)
	ck(err)
	check := m.Request{Domain: view.Domain, StateRef: ref, From: sha256.Sum256(input.PkScript),
		To: sha256.Sum256(tx.TxOut[wireIntent.Output].PkScript), SenderView: wireIntent.Sender, RecipientView: wireIntent.Recipient}
	z := wireIntent.Proof
	decoded := m.RunPayment{NF: [32]byte(z[:32]), Next: [32]byte(z[32:64]), Seal: [32]byte(z[64:96]),
		Fold: z[96:292], Proof: z[292:], Cipher: wireIntent.Cipher, Delta: wireIntent.Delta}
	changed := tx.Copy()
	carrier := changed.TxOut[2].PkScript
	offset := bytes.Index(carrier, z)
	if offset < 0 {
		t.Fatal("missing compact proof in OP_RETURN")
	}
	carrier[offset] ^= 1
	if _, err = accountbtc.Resolve(changed, []*wire.TxOut{input}, chain, height, draft.MaxCarrierBytes); err == nil {
		t.Fatal("host signature did not bind proof data")
	}
	var verdict []struct {
		ID      string `json:"txid"`
		Allowed bool   `json:"allowed"`
		VSize   int64  `json:"vsize"`
		Reason  string `json:"reject-reason"`
	}
	coreStart := time.Now()
	node.call(t, ctx, "", "testmempoolaccept", []any{[]string{hex.EncodeToString(raw)}}, &verdict)
	checkedAt := time.Now()
	if len(verdict) != 1 || !verdict[0].Allowed || verdict[0].ID != signed.HostTxID() || verdict[0].VSize != signed.VBytes() {
		t.Fatalf("Bitcoin Core preflight failed: %+v", verdict)
	}
	if node.inMempool(t, ctx, signed.HostTxID()) || node.utxo(t, ctx, point.Hash.String(), point.Index, true) == nil || node.tip(t, ctx) != h.height {
		t.Fatal("preflight changed the host state")
	}
	if !confirmed.IsZero() {
		t.Logf("sign call=%s confirmation to signed=%s Core RPC=%s confirmation to Core verdict=%s",
			signedAt.Sub(signStart), signedAt.Sub(confirmed), checkedAt.Sub(coreStart), checkedAt.Sub(confirmed))
	}
	t.Logf("material=%d Proofs=%d authorization=%d envelope=%d OP_RETURN=%d signed=%d vsize=%d fee=%d sat gas=30 Core preflight allowed",
		p.Size(), len(env.Proofs), len(env.Authorization), len(payload), len(tx.TxOut[2].PkScript), len(raw), signed.VBytes(), signed.FeeSat())
	return check, decoded, signed
}
