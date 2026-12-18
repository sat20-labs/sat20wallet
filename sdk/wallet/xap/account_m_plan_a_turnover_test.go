//go:build xap_m_account_research && (xap_m_nova || xap_m_compact) && (darwin || linux)

package xap_test

import (
	"crypto/sha256"
	"fmt"
	"math"
	"math/big"
	"testing"

	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Recycle one legal issuance, then pay a different account after a cold
// import. Only the current balance is bounded by the original supply.
func TestAccountMPlanATurnover(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	u, a, b, importKeys := freshMAccounts(t)
	address := func(words string, sub uint32) xap.PersonalRecipient {
		t.Helper()
		k := importKeys(words, sub)
		defer k.Clear()
		r, err := k.Recipient()
		ck(err)
		return r
	}
	alice, bob := address(a, 0), address(b, 1)
	hash := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	batch := new(big.Int).Mul(big.NewInt(math.MaxInt64), big.NewInt(1_000_000_000_000_000_000))
	limit, err := (asset.PublicDeployTerms{Precision: 18, Supply: new(big.Int), MintAmount: batch}).EffectiveSupply()
	ck(err)
	if limit.Cmp(batch) != 0 || limit.BitLen() != 123 || limit.Uint64() <= 1<<63 {
		t.Fatal("expected a legal quantity that carries into the next limb when doubled")
	}
	reg := m.NewIncRegistry()
	ck(reg.Add(m.AssetID{Instance: u, Chain: uint16(envelope.Regtest), Deployment: hash("A/18")}, limit))
	assets := reg.Snapshot()
	initial, delta, err := assets.Grant(0, limit)
	ck(err)
	ledger := m.RunLedger{Domain: hash("turnover"), Bindings: m.RunBindings{alice.Owner: alice.ViewPublicKey, bob.Owner: bob.ViewPublicKey}}
	at, err := ledger.Credit(alice.Owner, delta)
	ck(err)
	if at != 0 {
		t.Fatal("unexpected initial income")
	}
	snap := func(h uint64) m.RunView {
		t.Helper()
		v, err := ledger.Certify(m.RunCoverage{Height: h, E: h + 1, Block: hash(fmt.Sprint(h)), Canonical: true, Complete: true, Continuous: true}, assets)
		ck(err)
		return v
	}
	sys := localIncomeSystem(t)
	type accepted struct {
		view          m.RunView
		request       m.Request
		payment       m.RunPayment
		debit, credit uint64
	}
	var records []accepted
	var spent m.RunDebit
	view := snap(101)
	ck(sys.Accumulate(view, alice.Owner, 0, initial))
	intent := func(v m.RunView, to xap.PersonalRecipient) m.Request {
		return m.Request{Domain: v.Domain, StateRef: v.Ref, From: alice.Owner, To: to.Owner, SenderView: alice.ViewPublicKey, RecipientView: to.ViewPublicKey}
	}
	pay := func(to xap.PersonalRecipient) accepted {
		t.Helper()
		key := importKeys(a, 0)
		defer key.Clear()
		req := intent(view, to)
		p, err := sys.Pay(view, req, spent, key.ViewSecret, 0, limit)
		ck(err)
		for _, old := range records {
			if old.payment.NF == p.NF || old.payment.Seal == p.Seal || old.payment.Size() != p.Size() {
				t.Fatal("a debit reused its marker, seal, or changed payment size")
			}
		}
		d, c, err := ledger.Apply(sys, req, p)
		ck(err)
		if d != uint64(len(records)) || c != d+1 {
			t.Fatal("incorrect turnover positions")
		}
		record := accepted{view, req, p, d, c}
		records = append(records, record)
		view = snap(102 + d)
		return record
	}
	restore := func(record accepted, self bool) {
		t.Helper()
		key := importKeys(a, 0)
		defer key.Clear()
		next, err := spent.Restore(record.view, record.request, record.payment, key.ViewSecret, record.debit)
		ck(err)
		want := new(big.Int).Mul(limit, new(big.Int).SetUint64(record.debit+1))
		if next.Version() != record.debit+1 || next.Total().Cmp(want) != 0 {
			t.Fatal("wrong cumulative debit or version")
		}
		spent = next
		if self {
			note, err := record.view.Open(record.request, record.payment, key.ViewSecret, true)
			ck(err)
			if note.AssetIndex != 0 || note.Amount.Cmp(limit) != 0 {
				t.Fatal("self income differs from the debit")
			}
			ck(sys.Accumulate(view, alice.Owner, record.credit, note))
		}
	}
	for j := 0; j < 2; j++ {
		r := pay(alice)
		restore(r, true)
	}
	before := spent.Total()
	ck(sys.ResetIncome())
	spent = m.RunDebit{}
	ck(sys.Accumulate(view, alice.Owner, 0, initial))
	for _, r := range records {
		restore(r, true)
	}
	if spent.Total().Cmp(before) != 0 || spent.Total().Cmp(limit) <= 0 {
		t.Fatal("lost cumulative debit on reimport")
	}
	final := pay(bob)
	restore(final, false)
	recipient := importKeys(b, 1)
	defer recipient.Clear()
	got, err := final.view.Open(final.request, final.payment, recipient.ViewSecret, true)
	ck(err)
	if got.AssetIndex != 0 || got.Amount.Cmp(limit) != 0 {
		t.Fatal("final receipt differs from the supply")
	}
	key := importKeys(a, 0)
	defer key.Clear()
	if _, err = sys.Pay(view, intent(view, alice), spent, key.ViewSecret, 0, big.NewInt(1)); err == nil {
		t.Fatal("future self credit financed an unfunded payment")
	}
	for _, r := range records {
		if _, _, err = ledger.Apply(sys, r.request, r.payment); err == nil {
			t.Fatal("reused debit marker")
		}
	}
	if snap(104).Ref != view.Ref {
		t.Fatal("rejected spend changed the ledger")
	}
	t.Logf("one issuance, two self transfers, cold import and final payment, quantity=%d bits, total debits=%d bits, version=%d, size=%d", limit.BitLen(), spent.Total().BitLen(), spent.Version(), final.payment.Size())
}
