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

func TestAccountMTickerDirect(t *testing.T) {
	for _, batch := range []int{1, 8} {
		t.Run(fmt.Sprintf("batch%d", batch), func(t *testing.T) {
			start := time.Now()
			sys, err := m.NewTickerSystem(batch)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("direct setup %s, constraints %d", time.Since(start), sys.Constraints())
			runTickerPayments(t, sys, false, batch)
		})
	}
}

func runTickerPayments(t *testing.T, s *m.TickerSystem, folded bool, batch int) {
	u, a, b, importKeys := freshMAccounts(t)
	keys := func(who int) *xap.PersonalKeys { return importKeys([2]string{a, b}[who], uint32(who)) }
	var owner [2]xap.PersonalRecipient
	for j := range owner {
		k := keys(j)
		d, err := k.Recipient()
		k.Clear()
		if err != nil {
			t.Fatal(err)
		}
		owner[j] = d
	}
	reg := m.NewIncRegistry()
	add := func(j int, limit int64) {
		t.Helper()
		id := m.AssetID{Instance: u, Chain: uint16(envelope.Regtest), Deployment: sha256.Sum256([]byte(fmt.Sprintf("deploy %d", j)))}
		if err := reg.Add(id, big.NewInt(limit)); err != nil {
			t.Fatal(err)
		}
	}
	// Replay uses only public fixtures, authenticated snapshots and payments.
	type event struct {
		payer   int
		intent  m.TickerIntent
		payment m.TickerPayment
		asset   int
		grant   int64
	}
	var history []event
	states := [2]m.TickerState{m.NewTickerState(), m.NewTickerState()}
	grant := func(pos int, n int64) {
		t.Helper()
		view := reg.Snapshot()
		_, raw, err := view.Grant(pos, big.NewInt(n))
		if err != nil {
			t.Fatal(err)
		}
		states[0], err = states[0].Receive(raw)
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, event{intent: m.TickerIntent{IncView: view}, asset: pos, grant: n})
	}
	restore := func(who int) m.TickerWallet {
		t.Helper()
		k := keys(who)
		defer k.Clear()
		var w m.TickerWallet
		for _, e := range history {
			i := e.intent
			if e.grant > 0 {
				if who == 0 {
					d, _, err := i.Grant(e.asset, big.NewInt(e.grant))
					if err != nil {
						t.Fatal(err)
					}
					if err = w.Credit(i.IncView, d); err != nil {
						t.Fatal(err)
					}
				}
				continue
			}
			income := who != e.payer
			d, err := s.Recover(i, e.payment, k.ViewSecret, income)
			if err != nil {
				t.Fatalf("failed cold recovery: %v", err)
			}
			if income {
				if err = w.Credit(i.IncView, d); err != nil {
					t.Fatal(err)
				}
			} else {
				paid, err := s.Verify(i, e.payment)
				if err != nil {
					t.Fatal(err)
				}
				if err = w.Debit(i.IncView, paid, k.ViewSecret, d); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := w.Check(states[who]); err != nil {
			t.Fatal(err)
		}
		return w
	}
	intent := func(who int) m.TickerIntent {
		from, to := owner[who], owner[1-who]
		return m.TickerIntent{Request: m.Request{Domain: u, From: from.Owner, To: to.Owner,
			SenderView: from.ViewPublicKey, RecipientView: to.ViewPublicKey, SpendVersion: states[who].Version,
			StateRef: sha256.Sum256([]byte(fmt.Sprintf("accepted reference %d", len(history))))},
			Account: states[who], IncView: reg.Snapshot()}
	}
	pay := func(who, pos int, n int64, steps int) (m.TickerIntent, m.TickerPayment) {
		t.Helper()
		start := time.Now()
		w := restore(who)
		cold := time.Since(start)
		k := keys(who)
		defer k.Clear()
		i := intent(who)
		start = time.Now()
		p, err := s.Pay(i, &w, k.ViewSecret, pos, big.NewInt(n))
		if err != nil {
			t.Fatal(err)
		}
		prove := time.Since(start)
		groups := (steps + batch - 1) / batch
		if p.Count != groups || folded && len(p.Steps) != 1 || !folded && p.Size() != 65+160*groups {
			t.Fatal("wrong evidence size or count", p.Count, p.Size())
		}
		start = time.Now()
		paid, err := s.Verify(i, p)
		if err != nil {
			t.Fatal(err)
		}
		took := time.Since(start)
		dst, err := states[1-who].Receive(p.Delta)
		if err != nil {
			t.Fatal(err)
		}
		states[who], states[1-who] = paid, dst
		history = append(history, event{payer: who, intent: i, payment: p})
		t.Logf("payer=%d asset=%d amount=%d selected=%d proofs=%d bytes=%d cold=%s prove=%s verify=%s", who, pos, n, steps, len(p.Steps), p.Size(), cold, prove, took)
		return i, p
	}
	reject := func(i m.TickerIntent, p m.TickerPayment) {
		t.Helper()
		if _, err := s.Verify(i, p); err == nil {
			t.Fatal("accepted substituted statement")
		}
	}
	add(0, 100)
	grant(0, 100)
	start, first := pay(0, 0, 80, 1)
	wrong := first
	wrong.Cipher[31] ^= 1
	reject(start, wrong)
	pay(1, 0, 20, 1)
	// The payer now has 0..256 with 256 unrelated incoming events.
	for j := 1; j <= 256; j++ {
		add(j, 9)
		grant(j, 1)
	}
	many, single := pay(0, 0, 5, 1)
	forged := many
	forged.Account.Seal[31] ^= 1
	reject(forged, single)
	altered := single
	altered.Steps = append([]m.IncStep(nil), single.Steps...)
	altered.Steps[0].Seal[31] ^= 1
	reject(many, altered)
	// Lifetime debit becomes 110 for a supply of 100. Both genuine
	// receipts are needed. The old 100 alone cannot pay the next 25.
	two, pair := pay(0, 0, 25, 2)
	badCount := pair
	badCount.Count = 3
	reject(two, badCount)
	if !folded && batch == 1 {
		swapped := pair
		swapped.Steps = []m.IncStep{pair.Steps[1], pair.Steps[0]}
		reject(two, swapped)
	}
	for j := 1; j < 9; j++ {
		grant(1, 1)
	}
	last, multi := pay(0, 1, 9, 9)
	if batch == 8 {
		bad := multi
		bad.Steps = []m.IncStep{multi.Steps[1], multi.Steps[0]}
		reject(last, bad)
	}
	startCold := time.Now()
	alice, bob := restore(0), restore(1)
	if alice.Balance(0).Int64() != 10 || bob.Balance(0).Int64() != 90 ||
		alice.Balance(1).Sign() != 0 || bob.Balance(1).Int64() != 9 {
		t.Fatal("wrong opening after reimport")
	}
	for j := 2; j <= 256; j++ {
		if alice.Balance(j).Int64() != 1 || bob.Balance(j).Sign() != 0 {
			t.Fatal("unrelated asset changed", j)
		}
	}
	key := keys(0)
	defer key.Clear()
	if _, err := s.Pay(intent(0), &alice, key.ViewSecret, 0, big.NewInt(11)); err == nil {
		t.Fatal("reused spent principal")
	}
	t.Logf("both reimports and full balance audit %s", time.Since(startCold))
}
