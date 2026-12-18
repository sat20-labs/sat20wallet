//go:build xap_account_regtest && xap_m_account_research && (xap_m_nova || xap_m_compact) && (darwin || linux)

package xap_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

type planABTCHost struct {
	node     *btcRegNode
	chain    envelope.Context
	payer    *xap.HostWallet
	from, to xap.BTCMInvoice
	funding  acctSpend
	height   int
}

// Only the compact build supplies the local, non-broadcasting preflight.
type planASignCheck func(*testing.T, planABTCHost, *m.RunSystem, m.RunView, m.RunPayment) (m.Request, m.RunPayment)

// Bitcoin carries only the existing T-to-M conversions. The new proof is
// exercised locally, using the actual accepted deltas and recovery data.
func TestAccountMPlanABTCIncome(t *testing.T) {
	runPlanABTCIncome(t, nil)
}

func runPlanABTCIncome(t *testing.T, sign planASignCheck) {
	t.Helper()
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	net := &chaincfg.RegressionNetParams
	snapshot, err := m.NewSnapshotSystem(1)
	ck(err)
	f, chain, client, peer, spend := setupAccountGas(t, snapshot.VerifierBytes())
	initial := acctReady(t, f, client, 115)
	gasID := initial.Rules.GasTxID
	universe, _, words, importKeys := freshMAccounts(t)
	if chain.Universe != universe {
		t.Fatal("unexpected Bitcoin test instance")
	}
	wallet, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
	ck(err)
	invoice, err := wallet.BTCMInvoice(chain)
	ck(err)
	script := acctScript(t, invoice.Address, net)
	ck(accountbtc.CheckInvoice(chain, script, invoice.View, invoice.Signature))
	returnTo, err := f.host.BTCMInvoice(chain)
	ck(err)
	ck(accountbtc.CheckInvoice(chain, f.script, returnTo.View, returnTo.Signature))
	owner, dest := sha256.Sum256(script), sha256.Sum256(f.script)
	domain, err := indexapi.ParseID(initial.Instance)
	ck(err)
	deposit := func(amount int64, height int) string {
		t.Helper()
		base := acctReq(spend, accountbtc.Instruction{})
		req, err := client.PrepareBTCM(ctx, f.host, snapshot, xap.BTCMRequest{
			Mode: account.ToM, DeployID: gasID, Amount: acctGas(amount), Recipient: invoice,
			Funding: base.Funding, Budget: base.Budget, GasFee: acctGas(20),
		})
		ck(err)
		tx, err := client.SignBTCAccount(ctx, f.host, net, chain, req)
		ck(err)
		event := sendAcct(t, f, client, tx, height)
		checkAcctFee(t, event, acctGas(20), true)
		spend = acctChange(t, f, tx)
		return event.TxID
	}
	firstID := deposit(30, 116)
	secondID := deposit(70, 117)
	sys := localIncomeSystem(t)
	// The fixture has no other M credits. Only the registration boundary E
	// and SatoshiNet coverage are simulated. Each account page is pinned to
	// one actual Bitcoin head and checked against the original inclusion.
	load := func(c *xap.IndexClient, height int64) (*m.RunLedger, m.RunView, m.RunView) {
		t.Helper()
		start := time.Now()
		ck(sys.ResetIncome())
		keys := importKeys(words, 1)
		defer keys.Clear()
		s := acctReady(t, f, c, height)
		if s.Instance != initial.Instance || new(big.Int).Sub(s.Fees, initial.Fees).Cmp(acctGas(40)) != 0 {
			t.Fatal("wrong instance or conversion fees")
		}
		q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Limit: 1}
		page, err := c.AccountRead(ctx, indexapi.AccountRegistryPath, q)
		ck(err)
		if len(page.Registry) != 1 || page.Registry[0].TxID != gasID || page.Next != "" {
			t.Fatal("unexpected effective deployments")
		}
		book, err := m.NewSnapshotBook(chain, page.Registry)
		ck(err)
		id, err := indexapi.ParseID(page.Registry[0].TxID)
		ck(err)
		capacity, err := page.Registry[0].Terms.EffectiveSupply()
		ck(err)
		reg := m.NewIncRegistry()
		ck(reg.Add(m.AssetID{Instance: universe, Chain: uint16(chain.Chain), Deployment: id}, capacity))
		ledger := &m.RunLedger{Domain: domain, Bindings: m.RunBindings{owner: invoice.View, dest: returnTo.View}}
		// Synthetic confirmed blocks advance independently of the BTC head.
		// All three conversions/inclusions fall at a boundary of this trace.
		prefix := planAPrefix{hash: sha256.Sum256([]byte("activation parent"))}
		advance := func() {
			t.Helper()
			tips := [...]uint64{110, 111, 112, 113}
			next, err := prefix.advance(planABlock{
				height: prefix.height + 1, parent: prefix.hash,
				hash: sha256.Sum256([]byte{byte(prefix.height + 1)}),
				btc:  tips[prefix.height], eth: 2000,
			})
			ck(err)
			prefix = next
		}
		advance()
		q.Owner = hex.EncodeToString(script)
		var first, last m.RunView
		for j, txid := range []string{firstID, secondID} {
			page, err := c.AccountRead(ctx, indexapi.AccountHistoryPath, q)
			ck(err)
			if len(page.Events) != 1 || (page.Next == "") != (j == 1) {
				t.Fatal("incomplete or duplicated address history")
			}
			q.After = page.Next
			event := page.Events[0]
			checkAcctFee(t, event, acctGas(20), true)
			effect := event.Result.Private
			if event.TxID != txid || effect == nil || effect.Credit == nil || effect.Debit != nil ||
				effect.Credit.Ref != txid || effect.Statement.Context != chain || effect.Statement.Intent.Mode != account.ToM ||
				effect.Statement.Intent.To != q.Owner || effect.Statement.Intent.Recipient != invoice.View {
				t.Fatal("wrong conversion identity or effect")
			}
			if j == 0 && event.Block.Height != 116 || j == 1 && event.Block != s.Head {
				t.Fatal("wrong conversion position")
			}
			var hash string
			f.node.call(t, ctx, "", "getblockhash", []any{event.Block.Height}, &hash)
			current, err := indexapi.ParseID(hash)
			ck(err)
			block, err := indexapi.ParseID(event.Block.Hash)
			ck(err)
			if block != current {
				t.Fatal("history disagrees with the active Bitcoin branch")
			}
			note, err := snapshot.RecoverM(effect.Statement, book, keys.ViewSecret, true)
			ck(err)
			if note.AssetIndex != 0 || note.Amount.Cmp(acctGas([]int64{30, 70}[j])) != 0 {
				t.Fatal("incorrect cold recovery of conversion")
			}
			pos, err := ledger.Credit(owner, effect.Statement.Intent.Delta)
			ck(err)
			if pos != uint64(j) {
				t.Fatal("incorrect credit order")
			}
			h := uint64(event.Block.Height)
			if h == 118 {
				advance() // Re-inclusion, with an empty replacement BTC block at 117.
			}
			if prefix.btc.Boundary() != h {
				t.Fatal("unexpected simulated coverage at inclusion")
			}
			if _, err := ledger.Certify(prefix.btcCoverage(h, h, block, current), reg.Snapshot()); err == nil {
				t.Fatal("published a root at E")
			}
			advance()
			if _, err := ledger.Certify(prefix.btcCoverage(h, h-1, block, current), reg.Snapshot()); err == nil {
				t.Fatal("published a root before completing the inclusion interval")
			}
			last, err = ledger.Certify(prefix.btcCoverage(h, h, block, current), reg.Snapshot())
			ck(err)
			if j == 0 {
				first = last
			}
			ck(sys.Accumulate(last, owner, pos, note))
		}
		t.Logf("recovered two BTC credits through %d in %s", height, time.Since(start))
		return ledger, first, last
	}
	prove := func(view m.RunView) (m.Request, m.RunPayment) {
		t.Helper()
		k := importKeys(words, 1)
		defer k.Clear()
		req := m.Request{Domain: domain, StateRef: view.Ref, From: owner, To: dest, SenderView: invoice.View, RecipientView: returnTo.View}
		start := time.Now()
		p, err := sys.Pay(view, req, m.RunDebit{}, k.ViewSecret, 0, acctGas(100))
		ck(err)
		t.Logf("proved 100 GAS in %s, material=%d B", time.Since(start), p.Size())
		return req, p
	}
	ledger, first, old := load(client, 117)
	req, p := prove(old)
	_, _, err = ledger.Apply(sys, req, p)
	ck(err)
	original := acctReady(t, f, peer, 117)
	f.node.call(t, ctx, "", "invalidateblock", []any{original.Head.Hash}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	replaced := acctReady(t, f, peer, 117)
	if replaced.Head == original.Head || new(big.Int).Sub(original.Fees, replaced.Fees).Cmp(acctGas(20)) != 0 {
		t.Fatal("replacement block retained the conversion or its fee")
	}
	recovered, err := peer.RestoreBTCM(ctx, wallet, snapshot)
	ck(err)
	if recovered.Balance(gasID).Cmp(acctGas(30)) != 0 {
		t.Fatal("orphaned conversion still spendable")
	}
	ck(ledger.Rewind(first.Ref))
	if _, _, err := ledger.Apply(sys, req, p); err == nil {
		t.Fatal("orphaned reference retained")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{secondID}}, nil)
	live, prefix, restored := load(peer, 118)
	if prefix.Ref != first.Ref || restored.Ref == old.Ref {
		t.Fatal("re-inclusion changed the prefix or reused the orphaned reference")
	}
	newReq, next := prove(restored)
	if p.NF != next.NF || p.Size() != next.Size() {
		t.Fatal("re-inclusion changed the initial debit marker or size")
	}
	dir := t.TempDir()
	cold, stop := liveStart(t, f, chain, gasID, dir)
	emptyDB, _, coldView := load(cold, 118)
	stop()
	reopened, _ := liveStart(t, f, chain, gasID, dir)
	restart, _, reopenedView := load(reopened, 118)
	if coldView.Ref != restored.Ref || reopenedView.Ref != restored.Ref {
		t.Fatal("cold replay or restart changed the income root")
	}
	if sign != nil {
		// Fund the payer after proving, without touching either M credit.
		// The same certified reference must survive the two extra blocks.
		acctReady(t, f, client, 118)
		feeTx, err := client.SignBTCAccount(ctx, f.host, net, chain,
			acctReq(spend, oneTransfer("gas", acctGas(30).Int64(), acctGasPrec), []string{invoice.Address}))
		ck(err)
		checkAcctFee(t, sendAcct(t, f, client, feeTx, 119), acctGas(15), true)
		fund := acctFundRecipient(t, f, invoice.Address, script, 120, client, peer, reopened)
		payer, err := xap.NewHostWallet(satwallet.NewInternalWalletWithMnemonic(words, "", net), 1)
		ck(err)
		checkFunds := func() {
			t.Helper()
			for _, c := range []*xap.IndexClient{client, peer, reopened} {
				s := acctReady(t, f, c, 120)
				bal := acctBalance(t, c, s, script, "gas")
				if s.Instance != initial.Instance || new(big.Int).Sub(s.Fees, initial.Fees).Cmp(acctGas(55)) != 0 ||
					bal.Spendable.Cmp(acctGas(30)) != 0 || bal.Immature.Sign() != 0 {
					t.Fatal("incorrect T fee balance or fee pool")
				}
				restored, err := c.RestoreBTCM(ctx, payer, snapshot)
				ck(err)
				if restored.Balance(gasID).Cmp(acctGas(100)) != 0 || restored.State().Version != 0 {
					t.Fatal("incorrect confirmed M balance before submission")
				}
			}
		}
		checkFunds()
		host := planABTCHost{node: f.node, chain: chain, payer: payer, from: invoice, to: returnTo, funding: fund, height: 120}
		signedReq, decoded := sign(t, host, sys, reopenedView, next)
		if signedReq != newReq {
			t.Fatal("signed transaction changed the pre-funding request")
		}
		checkFunds()
		t.Log("height 120, three Indexers agree on 30 T GAS, 100 M GAS and 55 GAS in confirmed fees")
		// Feed the three independent replays only the payment decoded
		// from the signed transaction, after the prover has been reset.
		newReq, next = signedReq, decoded
	}
	for _, b := range []*m.RunLedger{live, emptyDB, restart} {
		if _, _, err := b.Apply(sys, req, p); err == nil {
			t.Fatal("accepted the revoked reference after re-inclusion")
		}
		d, c, err := b.Apply(sys, newReq, next)
		ck(err)
		if d != 0 || c != 2 {
			t.Fatal("replay counted a conversion more than once")
		}
		if _, _, err := b.Apply(sys, newReq, next); err == nil {
			t.Fatal("replay accepted the same debit twice")
		}
	}
	payerKeys := importKeys(words, 1)
	debit, err := (m.RunDebit{}).Restore(reopenedView, newReq, next, payerKeys.ViewSecret, 0)
	payerKeys.Clear()
	ck(err)
	if debit.Version() != 1 || debit.Total().Cmp(acctGas(100)) != 0 {
		t.Fatal("payer recovery differs after replay")
	}
	k, err := xap.DerivePersonalKeys(f.root.(common.XAPKeySource), 0, universe)
	ck(err)
	defer k.Clear()
	got, err := reopenedView.Open(newReq, next, k.ViewSecret, true)
	ck(err)
	if got.AssetIndex != 0 || got.Amount.Cmp(acctGas(100)) != 0 {
		t.Fatal("recipient recovery differs after replay")
	}
	t.Logf("BTC conversions at 116 and 117, re-included at 118, peer/cold/restart agree, local payment=%d B, current action limit=%d B", next.Size(), initial.MaxActionBytes)
}
