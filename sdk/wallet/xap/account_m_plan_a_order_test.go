//go:build xap_m_account_research && (xap_m_nova || xap_m_compact) && (darwin || linux)

package xap_test

import (
	"crypto/sha256"
	"fmt"
	"math/big"
	"testing"

	"github.com/sat20-labs/xaplib/envelope"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Whitepaper §4.2. Both pending payments predate a credit of the same
// asset. The accepted payment must consume the version even if both fit.
func TestAccountMPlanAOrder(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	u, a, b, importKeys := freshMAccounts(t)
	sender, receiver := importKeys(a, 0), importKeys(b, 1)
	defer sender.Clear()
	defer receiver.Clear()
	alice, err := sender.Recipient()
	ck(err)
	bob, err := receiver.Recipient()
	ck(err)
	hash := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	chain, err := envelope.ChainTag(envelope.Bitcoin, envelope.Regtest)
	ck(err)
	reg := m.NewIncRegistry()
	ck(reg.Add(m.AssetID{Instance: u, Chain: uint16(chain), Deployment: hash("A")}, big.NewInt(107)))
	assets := reg.Snapshot()
	ledger := m.RunLedger{Domain: hash("btc/order"), Bindings: m.RunBindings{
		alice.Owner: alice.ViewPublicKey, bob.Owner: bob.ViewPublicKey,
	}}
	prefix := planAPrefix{hash: hash("activation")}
	advance := func(tip uint64) {
		t.Helper()
		next, err := prefix.advance(planABlock{prefix.height + 1, prefix.hash, hash(fmt.Sprint("s/", tip)), tip, 2000})
		ck(err)
		prefix = next
	}
	certify := func(h uint64) m.RunView {
		t.Helper()
		block := hash(fmt.Sprint("btc/", h))
		v, err := ledger.Certify(prefix.btcCoverage(h, h, block, block), assets)
		ck(err)
		return v
	}
	credit := func(amount int64, want uint64) m.Recovered {
		t.Helper()
		item, delta, err := assets.Grant(0, big.NewInt(amount))
		ck(err)
		pos, err := ledger.Credit(alice.Owner, delta)
		ck(err)
		if pos != want {
			t.Fatalf("income position %d, want %d", pos, want)
		}
		return item
	}
	req := func(v m.RunView) m.Request {
		return m.Request{Domain: v.Domain, StateRef: v.Ref, From: alice.Owner, To: bob.Owner,
			SenderView: alice.ViewPublicKey, RecipientView: bob.ViewPublicKey}
	}
	sys := localIncomeSystem(t)
	var spent m.RunDebit
	pay := func(v m.RunView, amount int64) m.RunPayment {
		t.Helper()
		p, err := sys.Pay(v, req(v), spent, sender.ViewSecret, 0, big.NewInt(amount))
		ck(err)
		return p
	}
	reject := func(v m.RunView, amount int64) {
		t.Helper()
		if _, err := sys.Pay(v, req(v), spent, sender.ViewSecret, 0, big.NewInt(amount)); err == nil {
			t.Fatalf("proved an unfunded payment of %d", amount)
		}
	}
	accept := func(v m.RunView, p m.RunPayment, amount, total int64) {
		t.Helper()
		d, c, err := ledger.Apply(sys, req(v), p)
		ck(err)
		if d != spent.Version() || c != d+2 {
			t.Fatalf("wrong debit or income position %d/%d", d, c)
		}
		k := importKeys(a, 0)
		defer k.Clear()
		spent, err = spent.Restore(v, req(v), p, k.ViewSecret, d)
		ck(err)
		got, err := v.Open(req(v), p, receiver.ViewSecret, true)
		ck(err)
		if spent.Version() != d+1 || spent.Total().Cmp(big.NewInt(total)) != 0 ||
			got.AssetIndex != 0 || got.Amount.Cmp(big.NewInt(amount)) != 0 {
			t.Fatalf("incorrect recovered payment at version %d", d+1)
		}
	}

	initial := credit(100, 0)
	advance(100)
	base := certify(105)
	ck(sys.Accumulate(base, alice.Owner, 0, initial))
	reject(base, 101)
	p30, p40 := pay(base, 30), pay(base, 40)
	if p30.NF != p40.NF || p30.Next == p40.Next {
		t.Fatal("same version did not bind distinct payments to a single marker")
	}
	ck(sys.Verify(base, req(base), p40))

	extra := credit(7, 1)
	if err := sys.Accumulate(base, alice.Owner, 1, extra); err == nil {
		t.Fatal("later receipt was available at the old root")
	}
	advance(101)
	later := certify(106)
	ck(sys.Accumulate(later, alice.Owner, 1, extra))
	reject(base, 101)
	accept(base, p30, 30, 30)
	advance(102)
	first := certify(107)
	if _, _, err := ledger.Apply(sys, req(base), p40); err == nil || certify(107).Ref != first.Ref {
		t.Fatal("second use of the initial version changed accepted history")
	}
	reject(first, 78)
	fresh := pay(first, 40)
	if fresh.NF == p40.NF || fresh.Size() != p40.Size() {
		t.Fatal("reproved payment reused the old marker or changed size")
	}
	accept(first, fresh, 40, 70)
	advance(103)
	second := certify(108)
	reject(second, 38)
	accept(second, pay(second, 37), 37, 107)
	advance(104)
	reject(certify(109), 1)
	t.Logf("100+7 A: old 30 accepted, old 40 stale, new 40+37 paid, debits=107 version=%d size=%d B", spent.Version(), fresh.Size())
}
