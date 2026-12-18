//go:build xap_m_account_research && (xap_m_nova || xap_m_compact) && (darwin || linux)

package xap_test

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"fmt"
	"math/big"
	"testing"
	"time"

	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// The same local prover and parameter set spans all imports and payments.
// All addresses and authorization fixtures are disposable.
func localIncomeSystem(t *testing.T) *m.RunSystem {
	t.Helper()
	in, out := incomePipes(t)
	start := time.Now()
	sys, err := m.NewRunSystem(in, out)
	if err != nil {
		t.Fatal(err)
	}
	ic, pc := sys.Constraints()
	t.Logf("fixed setup=%s income=%d spend=%d", time.Since(start), ic, pc)
	return sys
}

func TestAccountMPlanA(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reject := func(err error) {
		t.Helper()
		if err == nil {
			t.Fatal("unexpected acceptance")
		}
	}
	sys := localIncomeSystem(t)
	var err error
	u, a, b, importKeys := freshMAccounts(t)
	importKey := func(who int) *xap.PersonalKeys { return importKeys([2]string{a, b}[who], uint32(who)) }
	var owners [2]xap.PersonalRecipient
	auth := m.RunBindings{}
	for j := range owners {
		k := importKey(j)
		owners[j], err = k.Recipient()
		ck(err)
		k.Clear()
		auth[owners[j].Owner] = owners[j].ViewPublicKey
	}
	alice, bob := owners[0], owners[1]
	hash := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	domain := sha256.Sum256(append([]byte("regtest:"), u[:]...))
	ledger := &m.RunLedger{Domain: domain, Bindings: auth}
	reg := m.NewIncRegistry()
	register := func(pos int) {
		ck(reg.Add(m.AssetID{Instance: u, Chain: uint16(envelope.Regtest), Deployment: hash(fmt.Sprintf("deploy/decimals=18/%d", pos))}, big.NewInt(5000)))
	}
	snap := func(h uint64) m.RunView {
		v, err := ledger.Certify(m.RunCoverage{Height: h, E: h + 1, Block: hash(fmt.Sprint(h)), Continuous: true, Complete: true, Canonical: true}, reg.Snapshot())
		ck(err)
		return v
	}
	type receipt struct {
		index uint64
		item  m.Recovered
	}
	grant := func(pos int, q int64) receipt {
		d, x, e := reg.Snapshot().Grant(pos, big.NewInt(q))
		ck(e)
		i, e := ledger.Credit(alice.Owner, x)
		ck(e)
		return receipt{i, d}
	}
	register(0)
	var incomes []receipt
	incomes = append(incomes, grant(0, 50)) // intentionally skipped until cold replay
	for j := 0; j < 9; j++ {
		incomes = append(incomes, grant(0, 10))
	}
	early := snap(100)
	sync := func(r m.RunView, addr [32]byte, list []receipt) {
		t.Helper()
		start := time.Now()
		for _, x := range list {
			ck(sys.Accumulate(r, addr, x.index, x.item))
		}
		t.Logf("added %d receipts in %s", len(list), time.Since(start))
	}
	sync(early, alice.Owner, incomes[1:])
	reject(sys.Accumulate(early, alice.Owner, incomes[1].index, incomes[1].item))
	for j := 1; j < 1000; j++ {
		register(j)
		grant(j, 1)
	}
	incomes = append(incomes, grant(0, 10))
	ready := snap(101)
	sync(ready, alice.Owner, incomes[10:])
	var size int
	pay := func(r m.RunView, who int, prior m.RunDebit, q int64) (m.Request, m.RunPayment) {
		t.Helper()
		from, to := owners[who], owners[1-who]
		req := m.Request{Domain: domain, StateRef: r.Ref, From: from.Owner, To: to.Owner, SenderView: from.ViewPublicKey, RecipientView: to.ViewPublicKey}
		k := importKey(who)
		defer k.Clear()
		start := time.Now()
		p, e := sys.Pay(r, req, prior, k.ViewSecret, 0, big.NewInt(q))
		ck(e)
		t.Logf("paid=%d version=%d fold=%d spend=%d experiment=%d prove=%s", q, prior.Version(), len(p.Fold), len(p.Proof), p.Size(), time.Since(start))
		if size != 0 && p.Size() != size {
			t.Fatal("size changed")
		}
		size = p.Size()
		return req, p
	}
	accept := func(req m.Request, p m.RunPayment) (uint64, uint64) {
		t.Helper()
		start := time.Now()
		d, c, e := ledger.Apply(sys, req, p)
		ck(e)
		t.Logf("verification and commit=%s", time.Since(start))
		return d, c
	}
	fail := func(req m.Request, p m.RunPayment) { t.Helper(); _, _, e := ledger.Apply(sys, req, p); reject(e) }
	var zero m.RunDebit
	req, p := pay(ready, 0, zero, 100)
	grant(1, 1)
	later := snap(102)
	bad := p
	bad.Cipher[0] ^= 1
	fail(req, bad)
	bad = p
	bad.Next[0] ^= 1
	fail(req, bad)
	bad = p
	bad.Fold = append([]byte(nil), p.Fold...)
	bad.Fold[len(bad.Fold)-1] ^= 1
	fail(req, bad)
	bad = p
	bad.Steps++
	fail(req, bad)
	bad = p
	bad.Fold = append(append([]byte(nil), p.Fold...), 0)
	fail(req, bad)
	wrong := req
	wrong.StateRef = later.Ref
	fail(wrong, p)
	d1, c1 := accept(req, p)
	fail(req, p)
	first := snap(103)
	ck(ledger.Rewind(later.Ref))
	dAgain, cAgain := accept(req, p)
	if d1 != dAgain || c1 != cAgain || snap(103).Ref != first.Ref {
		t.Fatal("non-deterministic replay")
	}
	// Re-import from mnemonic, restoring debits from accepted ciphertext alone.
	restore := func(d m.RunDebit, v m.RunView, q m.Request, p m.RunPayment, i uint64) m.RunDebit {
		t.Helper()
		k := importKey(0)
		defer k.Clear()
		next, e := d.Restore(v, q, p, k.ViewSecret, i)
		ck(e)
		return next
	}
	ck(sys.ResetIncome())
	spent := restore(zero, ready, req, p, d1)
	if spent.Total().Int64() != 100 || spent.Version() != 1 {
		t.Fatal("wrong restored debit")
	}
	sync(first, alice.Owner, incomes)
	k := importKey(0)
	_, err = sys.Pay(first, m.Request{Domain: domain, StateRef: first.Ref, From: alice.Owner, To: bob.Owner, SenderView: alice.ViewPublicKey, RecipientView: bob.ViewPublicKey}, spent, k.ViewSecret, 0, big.NewInt(51))
	k.Clear()
	reject(err)
	req2, p2 := pay(first, 0, spent, 50)
	if p2.NF == p.NF || p2.Seal == p.Seal {
		t.Fatal("same tag")
	}
	// Both credentials are valid for this account and asset. A spend must
	// verify only with its own freshly randomized income seal.
	bad = p2
	bad.Fold, bad.Steps = p.Fold, p.Steps
	fail(req2, bad)
	d2, c2 := accept(req2, p2)
	fail(req, p)
	aliceFinal := restore(spent, first, req2, p2, d2)
	if aliceFinal.Total().Int64() != 150 || aliceFinal.Version() != 2 {
		t.Fatal("income rebuild reset debit")
	}
	final := snap(104)
	ck(sys.ResetIncome())
	receive := func(v m.RunView, q m.Request, p m.RunPayment, idx uint64, amount int64) receipt {
		t.Helper()
		k := importKey(1)
		defer k.Clear()
		got, e := v.Open(q, p, k.ViewSecret, true)
		ck(e)
		if got.AssetIndex != 0 || got.Amount.Int64() != amount {
			t.Fatal("wrong incoming recovery")
		}
		return receipt{idx, got}
	}
	sync(final, bob.Owner, []receipt{receive(ready, req, p, c1, 100), receive(first, req2, p2, c2, 50)})
	req3, p3 := pay(final, 1, zero, 150)
	accept(req3, p3)
	k = importKey(0)
	got, e := final.Open(req3, p3, k.ViewSecret, true)
	k.Clear()
	ck(e)
	if got.AssetIndex != 0 || got.Amount.Int64() != 150 {
		t.Fatal("wrong returned transfer")
	}
	ck(ledger.Rewind(ready.Ref))
	fail(req2, p2)
	fail(req3, p3)
	t.Log("1000 holdings, 9+1 income, cold rebuild with skipped income, two debits, receiver respending and rewind passed")
}

func TestAccountMPlanAIndependent(t *testing.T) {
	sys := localIncomeSystem(t)
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	checkReject := func(err error) {
		t.Helper()
		if err == nil {
			t.Fatal("unexpected acceptance")
		}
	}
	u, a, b, importKeys := freshMAccounts(t)
	ka, kb := importKeys(a, 0), importKeys(b, 1)
	defer ka.Clear()
	defer kb.Clear()
	alice, err := ka.Recipient()
	ck(err)
	bob, err := kb.Recipient()
	ck(err)
	hash := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	domain := sha256.Sum256(append([]byte("regtest/independent:"), u[:]...))
	var ledger *m.RunLedger
	var reg *m.IncRegistry
	register := func(name string) {
		t.Helper()
		ck(reg.Add(m.AssetID{Instance: u, Chain: uint16(envelope.Regtest), Deployment: hash(name)}, big.NewInt(500)))
	}
	grant := func(asset int, q int64) (m.Recovered, uint64) {
		t.Helper()
		note, delta, e := reg.Snapshot().Grant(asset, big.NewInt(q))
		ck(e)
		idx, e := ledger.Credit(alice.Owner, delta)
		ck(e)
		return note, idx
	}
	snap := func(height uint64, block string) m.RunView {
		t.Helper()
		v, e := ledger.Certify(m.RunCoverage{Height: height, E: height + 1, Block: hash(block), Continuous: true, Complete: true, Canonical: true}, reg.Snapshot())
		ck(e)
		return v
	}
	seed := func() m.RunView {
		ledger = &m.RunLedger{Domain: domain, Bindings: m.RunBindings{alice.Owner: alice.ViewPublicKey, bob.Owner: bob.ViewPublicKey}}
		reg = m.NewIncRegistry()
		register("A")
		register("B")
		noteA, idxA := grant(0, 100)
		noteB, idxB := grant(1, 200)
		r := snap(100, "base")
		ck(sys.Accumulate(r, alice.Owner, idxA, noteA))
		ck(sys.Accumulate(r, alice.Owner, idxB, noteB))
		checkReject(sys.Accumulate(r, alice.Owner, idxA, noteA))
		return r
	}
	later := func() m.RunView {
		register("C")
		note, idx := grant(1, 1)
		grant(2, 1)
		r := snap(101, "unrelated")
		ck(sys.Accumulate(r, alice.Owner, idx, note))
		// A wrong opening at a later root must leave the original A
		// credential usable even though B has already advanced.
		note.AssetIndex = 0
		checkReject(sys.Accumulate(r, alice.Owner, idx, note))
		return r
	}
	ready := seed()
	req := m.Request{Domain: domain, StateRef: ready.Ref, From: alice.Owner, To: bob.Owner, SenderView: alice.ViewPublicKey, RecipientView: bob.ViewPublicKey}
	var zero m.RunDebit
	_, err = sys.Pay(ready, req, zero, ka.ViewSecret, 0, big.NewInt(101))
	checkReject(err)
	pay := func(request m.Request, asset int, q int64) m.RunPayment {
		t.Helper()
		p, e := sys.Pay(ready, request, zero, ka.ViewSecret, asset, big.NewInt(q))
		ck(e)
		return p
	}
	paymentA := pay(req, 0, 60)
	paymentB := pay(req, 1, 150)
	before := later()
	// Prove another intent from the same live income credential and debit
	// version. It must still collide even with a different amount and recipient.
	self := req
	self.To, self.RecipientView = alice.Owner, alice.ViewPublicKey
	conflict := pay(self, 0, 30)
	if conflict.NF != paymentA.NF || conflict.Seal == paymentA.Seal || conflict.Steps != paymentA.Steps {
		t.Fatal("wrong debit marker or credential reuse")
	}
	if paymentB.NF == paymentA.NF || paymentB.Size() != paymentA.Size() || conflict.Size() != paymentA.Size() {
		t.Fatal("assets share debit state or size changed")
	}
	ck(sys.Verify(ready, self, conflict))
	verify := func(asset int, p m.RunPayment, q int64, wantDebit, wantCredit uint64) m.RunDebit {
		t.Helper()
		d, c, e := ledger.Apply(sys, req, p)
		ck(e)
		if d != wantDebit || c != wantCredit {
			t.Fatalf("unexpected accepted positions debit=%d credit=%d", d, c)
		}
		spent, e := zero.Restore(ready, req, p, ka.ViewSecret, d)
		ck(e)
		got, e := ready.Open(req, p, kb.ViewSecret, true)
		ck(e)
		if spent.Version() != 1 || spent.Total().Int64() != q || got.AssetIndex != asset || got.Amount.Int64() != q {
			t.Fatal("wrong asset, amount or version after recovery")
		}
		return spent
	}
	verify(0, paymentA, 60, 0, 4)
	_, _, err = ledger.Apply(sys, self, conflict)
	checkReject(err)
	verify(1, paymentB, 150, 1, 5)
	first := snap(102, "A-then-B")
	ck(ledger.Rewind(before.Ref))
	verify(1, paymentB, 150, 0, 4)
	verify(0, paymentA, 60, 1, 5)
	second := snap(102, "B-then-A")
	if first.Ref == second.Ref {
		t.Fatal("branches share a reference")
	}
	_, _, err = ledger.Apply(sys, self, conflict)
	checkReject(err)
	_, _, err = ledger.Apply(sys, req, paymentB)
	checkReject(err)
	if snap(102, "B-then-A").Ref != second.Ref {
		t.Fatal("rejected payment modified accepted history")
	}
	// Recreate both the public ledger and the private streams. Replay B,A
	// from the original accepted payments with re-imported HD keys.
	ck(sys.ResetIncome())
	ka.Clear()
	kb.Clear()
	ka, kb = importKeys(a, 0), importKeys(b, 1)
	defer ka.Clear()
	defer kb.Clear()
	ready = seed()
	if ready.Ref != req.StateRef || later().Ref != before.Ref {
		t.Fatal("cold replay changed the pre-payment history")
	}
	spentB := verify(1, paymentB, 150, 0, 4)
	spentA := verify(0, paymentA, 60, 1, 5)
	replayed := snap(102, "B-then-A")
	if replayed.Ref != second.Ref {
		t.Fatal("cold replay changed the debit or income root")
	}
	_, _, err = ledger.Apply(sys, self, conflict)
	checkReject(err)
	nextReq := req
	nextReq.StateRef = replayed.Ref
	_, err = sys.Pay(replayed, nextReq, spentA, ka.ViewSecret, 1, big.NewInt(1))
	checkReject(err)
	for asset, spent := range []m.RunDebit{spentA, spentB} {
		balance := []int64{40, 51}[asset]
		_, err = sys.Pay(replayed, nextReq, spent, ka.ViewSecret, asset, big.NewInt(balance+1))
		checkReject(err)
		p, e := sys.Pay(replayed, nextReq, spent, ka.ViewSecret, asset, big.NewInt(balance))
		ck(e)
		if p.Size() != paymentA.Size() || p.NF == paymentA.NF || p.NF == paymentB.NF {
			t.Fatal("unexpected second debit marker or payment size")
		}
		d, c, e := ledger.Apply(sys, nextReq, p)
		ck(e)
		after, e := spent.Restore(replayed, nextReq, p, ka.ViewSecret, d)
		ck(e)
		received, e := replayed.Open(nextReq, p, kb.ViewSecret, true)
		ck(e)
		if d != uint64(2+asset) || c != uint64(6+asset) || after.Version() != 2 ||
			after.Total().Int64() != spent.Total().Int64()+balance ||
			received.AssetIndex != asset || received.Amount.Int64() != balance {
			t.Fatal("incorrect independent debit after cold replay")
		}
	}
	t.Logf("A/B accepted both orders, cold replay and independent second debits of 40 and 51, size=%d", paymentA.Size())
}

// Repeat the same A payment at each registry size. The tenth asset stays
// nonzero after its first debit, including across the HD wallet import.
func TestAccountMPlanAHoldings(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sys := localIncomeSystem(t)
	u, a, b, importKeys := freshMAccounts(t)
	recipient := func(words string, sub uint32) xap.PersonalRecipient {
		k := importKeys(words, sub)
		defer k.Clear()
		r, err := k.Recipient()
		ck(err)
		return r
	}
	alice, bob := recipient(a, 0), recipient(b, 1)
	domain := sha256.Sum256(append([]byte("holdings:"), u[:]...))
	ledger := m.RunLedger{Domain: domain, Bindings: m.RunBindings{alice.Owner: alice.ViewPublicKey, bob.Owner: bob.ViewPublicKey}}
	reg := m.NewIncRegistry()
	var height uint64 = 100
	certify := func() m.RunView {
		t.Helper()
		height++
		view, e := ledger.Certify(m.RunCoverage{Height: height, E: height + 1, Block: sha256.Sum256([]byte(fmt.Sprint(height))),
			Continuous: true, Complete: true, Canonical: true}, reg.Snapshot())
		ck(e)
		return view
	}
	type intent struct {
		view m.RunView
		req  m.Request
		pay  m.RunPayment
	}
	var first, latest intent
	prove := func(view m.RunView, pos int, prior m.RunDebit, amount int64) intent {
		t.Helper()
		k := importKeys(a, 0)
		defer k.Clear()
		req := m.Request{Domain: domain, StateRef: view.Ref, From: alice.Owner, To: bob.Owner, SenderView: alice.ViewPublicKey, RecipientView: bob.ViewPublicKey}
		p, err := sys.Pay(view, req, prior, k.ViewSecret, pos, big.NewInt(amount))
		ck(err)
		if first.pay.Fold != nil && p.Size() != first.pay.Size() {
			t.Fatal("holding count changed the payment size")
		}
		return intent{view, req, p}
	}
	accept := func(i intent, pos int, amount int64) uint64 {
		t.Helper()
		d, _, err := ledger.Apply(sys, i.req, i.pay)
		ck(err)
		k := importKeys(b, 1)
		defer k.Clear()
		note, err := i.view.Open(i.req, i.pay, k.ViewSecret, true)
		ck(err)
		if note.AssetIndex != pos || note.Amount.Int64() != amount {
			t.Fatal("wrong asset or amount recovered")
		}
		return d
	}
	restore := func(prior m.RunDebit, i intent, at uint64) m.RunDebit {
		t.Helper()
		k := importKeys(a, 0)
		defer k.Clear()
		d, err := prior.Restore(i.view, i.req, i.pay, k.ViewSecret, at)
		ck(err)
		return d
	}
	syncOne := func(v m.RunView, pos int) {
		t.Helper()
		note, _, err := v.Assets.Grant(pos, big.NewInt(100))
		ck(err)
		ck(sys.Accumulate(v, alice.Owner, uint64(pos), note))
	}
	var spent m.RunDebit
	var count int
	for _, target := range []int{1, 9, 10, 257, 1000} {
		for count < target {
			deploy := sha256.Sum256([]byte(fmt.Sprintf("asset/%d", count)))
			ck(reg.Add(m.AssetID{Instance: u, Chain: uint16(envelope.Regtest), Deployment: deploy}, big.NewInt(100)))
			_, delta, err := reg.Snapshot().Grant(count, big.NewInt(100))
			ck(err)
			at, err := ledger.Credit(alice.Owner, delta)
			ck(err)
			// The partial transfer also appends one credit for Bob.
			if at != uint64(count)+spent.Version() {
				t.Fatal("unexpected initial credit position")
			}
			count++
		}
		view := certify()
		if target == 1 {
			syncOne(view, 0)
		}
		latest = prove(view, 0, m.RunDebit{}, 7)
		if target == 1 {
			first = latest
		}
		if latest.pay.NF != first.pay.NF || latest.pay.Steps != first.pay.Steps {
			t.Fatal("other holdings changed A debit version or folding work")
		}
		start := time.Now()
		ck(sys.Verify(view, latest.req, latest.pay))
		verified := time.Since(start)
		var compressed bytes.Buffer
		zw := zlib.NewWriter(&compressed)
		_, err := zw.Write(latest.pay.Fold)
		ck(err)
		ck(zw.Close())
		t.Logf("holdings=%d steps=%d size=%d fold=%d zlib=%d verify=%s", target, latest.pay.Steps, latest.pay.Size(), len(latest.pay.Fold), compressed.Len(), verified)
		if target == 10 {
			syncOne(view, 9)
			partial := prove(view, 9, m.RunDebit{}, 40)
			at := accept(partial, 9, 40)
			after := certify()
			ck(sys.ResetIncome())
			spent = restore(m.RunDebit{}, partial, at)
			if spent.Total().Int64() != 40 || spent.Version() != 1 {
				t.Fatal("tenth holding lost its debit on import")
			}
			syncOne(after, 0)
			syncOne(after, 9)
		}
	}
	tenth := prove(latest.view, 9, spent, 60)
	if accept(first, 0, 7) != 1 {
		t.Fatal("original payment did not survive unrelated debits")
	}
	if _, _, err := ledger.Apply(sys, latest.req, latest.pay); err == nil {
		t.Fatal("same A version was debited twice")
	}
	ck(ledger.Rewind(latest.view.Ref))
	paid := restore(m.RunDebit{}, latest, accept(latest, 0, 7))
	paidTenth := restore(spent, tenth, accept(tenth, 9, 60))
	if paid.Total().Int64() != 7 || paid.Version() != 1 ||
		paidTenth.Total().Int64() != 100 || paidTenth.Version() != 2 {
		t.Fatal("independent payments after cold import failed")
	}
}

// Long test. Each scenario uses the same proving keys and identical total,
// payer, recipient and quantity. A new credential starts from empty each time.
func TestAccountMPlanAVolume(t *testing.T) {
	sys := localIncomeSystem(t)
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	u, a, b, importKeys := freshMAccounts(t)
	ka, kb := importKeys(a, 0), importKeys(b, 1)
	defer ka.Clear()
	defer kb.Clear()
	sender, e := ka.Recipient()
	ck(e)
	recipient, e := kb.Recipient()
	ck(e)
	reg := m.NewIncRegistry()
	ck(reg.Add(m.AssetID{Instance: u, Chain: uint16(envelope.Regtest), Deployment: sha256.Sum256([]byte("volume/18"))}, big.NewInt(1000)))
	v := reg.Snapshot()
	domain := sha256.Sum256(append([]byte("volume-regtest"), u[:]...))
	var size int
	for _, n := range []int{1, 10, 1000} {
		ck(sys.ResetIncome())
		b := m.RunLedger{Domain: domain, Bindings: m.RunBindings{sender.Owner: sender.ViewPublicKey, recipient.Owner: recipient.ViewPublicKey}}
		note, delta, e := v.Grant(0, big.NewInt(int64(1000/n)))
		ck(e)
		for j := 0; j < n; j++ {
			idx, e := b.Credit(sender.Owner, delta)
			ck(e)
			if idx != uint64(j) {
				t.Fatal("wrong index")
			}
		}
		r, e := b.Certify(m.RunCoverage{Height: 105, E: 106, Block: sha256.Sum256([]byte(fmt.Sprintf("block-of-%d", n))), Continuous: true, Complete: true, Canonical: true}, v)
		ck(e)
		start := time.Now()
		for j := 0; j < n; j++ {
			ck(sys.Accumulate(r, sender.Owner, uint64(j), note))
			if (j+1)%100 == 0 {
				t.Logf("income %d/%d time=%s", j+1, n, time.Since(start))
			}
		}
		elapsed := time.Since(start)
		req := m.Request{Domain: domain, StateRef: r.Ref, From: sender.Owner, To: recipient.Owner, SenderView: sender.ViewPublicKey, RecipientView: recipient.ViewPublicKey}
		start = time.Now()
		p, e := sys.Pay(r, req, m.RunDebit{}, ka.ViewSecret, 0, big.NewInt(1000))
		ck(e)
		proved := time.Since(start)
		if size != 0 && size != p.Size() {
			t.Fatal("proof grew with receipts")
		}
		size = p.Size()
		start = time.Now()
		idx, _, e := b.Apply(sys, req, p)
		ck(e)
		verified := time.Since(start)
		spent, e := (m.RunDebit{}).Restore(r, req, p, ka.ViewSecret, idx)
		ck(e)
		received, e := r.Open(req, p, kb.ViewSecret, true)
		ck(e)
		if spent.Total().Int64() != 1000 || received.Amount.Int64() != 1000 || received.AssetIndex != 0 {
			t.Fatal("recovery")
		}
		t.Logf("receipts=%d sync=%s prove=%s verify=%s bytes=%d", n, elapsed, proved, verified, size)
	}
}
