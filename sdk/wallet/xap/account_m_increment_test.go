//go:build xap_m_account_research

package xap_test

import (
	"crypto/sha256"
	"fmt"
	"math/big"
	"testing"
	"time"

	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Two independent SDK mnemonics. Replay accepts public issuance fixtures
// and published payments only, without retaining private openings or nonces.
func TestAccountMResearchIncremental(t *testing.T) {
	for _, batch := range []int{1, 8} {
		t.Run(fmt.Sprintf("batch%d", batch), func(t *testing.T) { runIncremental(t, batch) })
	}
}

func runIncremental(t *testing.T, batch int) {
	u, alice, bob, importKeys := freshMAccounts(t)
	keys := func(who int) *xap.PersonalKeys {
		return importKeys([2]string{alice, bob}[who], uint32(who))
	}
	var desc [2]xap.PersonalRecipient
	for j := range desc {
		k := keys(j)
		d, err := k.Recipient()
		k.Clear()
		if err != nil {
			t.Fatal(err)
		}
		desc[j] = d
	}
	start := time.Now()
	sys, err := m.NewIncSystem(batch)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("one setup %s, constraints=%d", time.Since(start), sys.Constraints())
	reg := m.NewIncRegistry()
	maximum := new(big.Int).Mul(big.NewInt(1<<63-1), big.NewInt(1_000_000_000_000_000_000))
	digest := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	add := func(j int, cap *big.Int) {
		t.Helper()
		id := m.AssetID{Instance: u, Chain: uint16(envelope.Regtest), Deployment: digest(fmt.Sprintf("issue %d", j))}
		if err := reg.Add(id, cap); err != nil {
			t.Fatal(err)
		}
	}
	type event struct {
		view       m.IncView
		who, asset int
		grant      *big.Int
		payment    m.IncPayment
	}
	var history []event
	grant := func(who, pos int, q *big.Int) {
		history = append(history, event{view: reg.Snapshot(), who: who, asset: pos, grant: q})
	}
	type replay struct {
		a [2]m.IncState
		w m.IncWallet
	}
	intent := func(view m.IncView, who, n int, state m.IncState) m.IncIntent {
		from, to := desc[who], desc[1-who]
		return m.IncIntent{Request: m.Request{
			Domain: u, StateRef: digest(fmt.Sprintf("accepted event %d", n)), SpendVersion: state.Version,
			From: from.Owner, To: to.Owner, SenderView: from.ViewPublicKey, RecipientView: to.ViewPublicKey,
		}, IncView: view, Account: state}
	}
	restore := func(owner int) replay {
		t.Helper()
		k := keys(owner)
		defer k.Clear()
		r := replay{a: [2]m.IncState{m.NewIncState(), m.NewIncState()}}
		for j, e := range history {
			from := e.who
			if e.grant != nil {
				d, p, err := e.view.Grant(e.asset, e.grant)
				if err != nil {
					t.Fatal(err)
				}
				r.a[from], err = r.a[from].Receive(p)
				if err != nil {
					t.Fatal(err)
				}
				if owner == from {
					r.w.Credit(d)
				}
				continue
			}
			i := intent(e.view, from, j, r.a[from])
			paid, err := sys.Verify(i, e.payment)
			if err != nil {
				t.Fatalf("replay %d: %v", j, err)
			}
			d, err := sys.Recover(i, e.payment, k.ViewSecret, from != owner)
			if err != nil {
				t.Fatalf("open %d: %v", j, err)
			}
			r.a[from] = paid
			r.a[1-from], err = r.a[1-from].Receive(e.payment.Delta)
			if err != nil {
				t.Fatal(err)
			}
			if owner == from {
				if err := r.w.Debit(e.view, paid, k.ViewSecret, d); err != nil {
					t.Fatal(err)
				}
			} else {
				r.w.Credit(d)
			}
		}
		if err := r.w.Check(reg.Snapshot(), r.a[owner]); err != nil {
			t.Fatal(err)
		}
		return r
	}
	pay := func(who, pos int, q *big.Int) (m.IncIntent, m.IncPayment) {
		t.Helper()
		r := restore(who)
		k := keys(who)
		defer k.Clear()
		view := reg.Snapshot()
		i := intent(view, who, len(history), r.a[who])
		start := time.Now()
		p, err := sys.Pay(i, &r.w, k.ViewSecret, pos, q)
		if err != nil {
			t.Fatal(err)
		}
		prove := time.Since(start)
		start = time.Now()
		if _, err = sys.Verify(i, p); err != nil {
			t.Fatal(err)
		}
		verify := time.Since(start)
		if p.PayloadSize() != 64+160*max(1, (len(i.Account.Receipts)+batch-1)/batch) {
			t.Fatal("unexpected payload")
		}
		history = append(history, event{view: view, who: who, payment: p})
		t.Logf("asset=%d receipts=%d proof+seal+delta+cipher=%d B prove=%s verify=%s", pos, len(i.Account.Receipts), p.PayloadSize(), prove, verify)
		return i, p
	}
	reject := func(label string, i m.IncIntent, p m.IncPayment) {
		t.Helper()
		if _, err := sys.Verify(i, p); err == nil {
			t.Fatalf("accepted %s", label)
		}
	}
	add(0, big.NewInt(100))
	grant(0, 0, big.NewInt(100))
	first, p := pay(0, 0, big.NewInt(30))
	wrong := importKeys(bob, 0)
	_, err = sys.Recover(first, p, wrong.ViewSecret, true)
	wrong.Clear()
	if err == nil {
		t.Fatal("wrong subaccount opened income")
	}
	bad := p
	bad.Cipher[31] ^= 1
	reject("changed recovery", first, bad)
	forged := first
	forged.StateRef[0] ^= 1
	reject("changed history", forged, p)
	// A dishonest wallet can locally supply a valid amount on a valid path.
	// Its private credit must still open the exact receipt in accepted history.
	var fake m.IncWallet
	wrongCredit, _, err := first.Grant(0, big.NewInt(99))
	if err != nil {
		t.Fatal(err)
	}
	fake.Credit(wrongCredit)
	ak := keys(0)
	_, err = sys.Pay(first, &fake, ak.ViewSecret, 0, big.NewInt(30))
	ak.Clear()
	if err == nil {
		t.Fatal("proved an incorrect private opening of public income")
	}
	pay(1, 0, big.NewInt(7))
	for j := 1; j < 8; j++ {
		add(j, big.NewInt(20))
		grant(1, j, big.NewInt(int64(j)))
	}
	add(8, maximum)
	grant(0, 8, maximum)
	if _, _, err := reg.Snapshot().Grant(8, new(big.Int).Add(maximum, big.NewInt(1))); err == nil {
		t.Fatal("over cap")
	}
	forged = first
	forged.IncView = reg.Snapshot()
	reject("wrong historical registry", forged, p)
	// A separate ordering fixture uses an already prepared payment. The
	// new asset and its grant came after the payment's historical reference.
	laterView := reg.Snapshot()
	late, lateDelta, err := laterView.Grant(1, big.NewInt(7))
	if err != nil {
		t.Fatal(err)
	}
	live, err := first.Account.Receive(lateDelta)
	if err != nil {
		t.Fatal(err)
	}
	settled, err := sys.Settle(first, p, live)
	if err != nil || len(settled.Receipts) != 1 || settled.Receipts[0] != lateDelta {
		t.Fatal("lost intervening income", err)
	}
	if _, err = sys.Settle(first, p, settled); err == nil {
		t.Fatal("stale proof consumed twice")
	}
	inconsistent := live
	inconsistent.Sum = first.Account.Sum
	if _, err = sys.Settle(first, p, inconsistent); err == nil {
		t.Fatal("accepted missing intervening commitment")
	}
	var restored m.IncWallet
	original, _, err := first.Grant(0, big.NewInt(100))
	if err != nil {
		t.Fatal(err)
	}
	restored.Credit(original)
	restored.Credit(late)
	key := keys(0)
	defer key.Clear()
	out, err := sys.Recover(first, p, key.ViewSecret, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = restored.Debit(first.IncView, settled, key.ViewSecret, out); err != nil {
		t.Fatal(err)
	}
	if err = restored.Check(laterView, settled); err != nil {
		t.Fatal(err)
	}
	if restored.Balance(0).Cmp(big.NewInt(70)) != 0 || restored.Balance(1).Cmp(big.NewInt(7)) != 0 {
		t.Fatal("incorrect settlement")
	}
	useLate := intent(laterView, 0, len(history), settled)
	spendLate, err := sys.Pay(useLate, &restored, key.ViewSecret, 1, big.NewInt(7))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sys.Verify(useLate, spendLate); err != nil {
		t.Fatal(err)
	}
	pay(0, 8, maximum)
	// Bob was offline with eight holdings. No prior wallet instance is reused.
	nine := restore(1)
	for j := 0; j <= 8; j++ {
		if nine.w.Balance(j).Sign() <= 0 {
			t.Fatal("missing holding", j)
		}
	}
	before, old := pay(1, 0, big.NewInt(3))
	skipped := old
	skipped.Steps = old.Steps[1:]
	reject("missing step", before, skipped)
	altered := old
	altered.Steps = append([]m.IncStep(nil), old.Steps...)
	altered.Steps[0].Seal[31] ^= 1
	reject("forged intermediate seal", before, altered)
	forged = before
	forged.Account.Receipts = append([][32]byte(nil), before.Account.Receipts...)
	forged.Account.Receipts[1] = forged.Account.Receipts[0]
	reject("substituted receipt", forged, old)
	forged = before
	forged.Account.Seal[31] ^= 1
	reject("forged anchor", forged, old)
	latest, newPay := pay(1, 8, maximum)
	reject("old proof after debit", latest, old)
	forged = latest
	forged.SpendVersion++
	forged.Account.Version++
	reject("changed version", forged, newPay)
	r0, r1 := restore(0), restore(1)
	for j := 0; j < 9; j++ {
		a, b := new(big.Int), big.NewInt(int64(j))
		if j == 0 {
			a, b = big.NewInt(80), big.NewInt(20)
		}
		if j == 8 {
			a, b = maximum, new(big.Int)
		}
		if r0.w.Balance(j).Cmp(a) != 0 || r1.w.Balance(j).Cmp(b) != 0 {
			t.Fatal("wrong recovered balances", j)
		}
	}
	k := keys(1)
	defer k.Clear()
	next := intent(reg.Snapshot(), 1, len(history), r1.a[1])
	if _, err := sys.Pay(next, &r1.w, k.ViewSecret, 0, big.NewInt(21)); err == nil {
		t.Fatal("overspend")
	}
	t.Log("recovered both accounts, all nine balances and aggregate commitments match")
	if batch == 8 {
		// Cross both the former 256-deployment research ceiling and the new
		// batch boundary. The same verifier must accept a partial final batch.
		for j := 9; j <= 256; j++ {
			add(j, big.NewInt(1))
		}
		for j := 248; j <= 256; j++ {
			grant(1, j, big.NewInt(1))
		}
		more, over := pay(1, 256, big.NewInt(1))
		if len(over.Steps) != 2 {
			t.Fatal("did not cross the credit batch boundary")
		}
		// Isolate the invalid candidate from the accepted replay history.
		over.Steps = append([]m.IncStep(nil), over.Steps...)
		over.Steps[0].Seal[31] ^= 1
		reject("tampered batch boundary", more, over)
		sender, receiver := restore(1), restore(0)
		if sender.w.Balance(256).Sign() != 0 || receiver.w.Balance(256).Cmp(big.NewInt(1)) != 0 ||
			sender.w.Balance(248).Cmp(big.NewInt(1)) != 0 || sender.w.Balance(0).Cmp(big.NewInt(20)) != 0 {
			t.Fatal("wrong balances after crossing credit and registry boundaries")
		}
	}
}
