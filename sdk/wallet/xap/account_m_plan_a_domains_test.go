//go:build xap_m_account_research && (xap_m_nova || xap_m_compact) && (darwin || linux)

package xap_test

import (
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/sat20-labs/xaplib/envelope"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Keep the deployment, personal keys and account identifiers identical.
// Only the execution domain, confirmed history and amounts differ.
// This fixture does not issue a cross-chain registration or execute ETH.
func TestAccountMPlanADomains(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	u, a, b, importKeys := freshMAccounts(t)
	fromKey, toKey := importKeys(a, 0), importKeys(b, 1)
	defer fromKey.Clear()
	defer toKey.Clear()
	from, err := fromKey.Recipient()
	ck(err)
	to, err := toKey.Recipient()
	ck(err)
	hash := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	newLedger := func(family byte) *m.RunLedger {
		t.Helper()
		tag, err := envelope.ChainTag(family, envelope.Regtest)
		ck(err)
		h := sha256.New()
		ck(envelope.WriteContext(h, envelope.Context{Universe: u, Chain: tag}))
		return &m.RunLedger{Domain: [32]byte(h.Sum(nil)), Bindings: m.RunBindings{from.Owner: from.ViewPublicKey, to.Owner: to.ViewPublicKey}}
	}
	btc, eth := newLedger(envelope.Bitcoin), newLedger(envelope.Ethereum)
	reg := m.NewIncRegistry()
	ck(reg.Add(m.AssetID{Instance: u, Chain: uint16(envelope.Regtest), Deployment: hash("A")}, big.NewInt(100)))
	assets := reg.Snapshot()
	grant := func(l *m.RunLedger, amount int64) m.Recovered {
		t.Helper()
		n, delta, err := assets.Grant(0, big.NewInt(amount))
		ck(err)
		i, err := l.Credit(from.Owner, delta)
		ck(err)
		if i != 0 {
			t.Fatal("income positions not local to each chain")
		}
		return n
	}
	bNote, eNote := grant(btc, 20), grant(eth, 80)
	prefix := planAPrefix{hash: hash("activation")}
	advance := func(b, e uint64, name string) {
		t.Helper()
		next, err := prefix.advance(planABlock{prefix.height + 1, prefix.hash, hash(name), b, e})
		ck(err)
		prefix = next
	}
	advance(100, 2000, "s1")
	b1, e1 := hash("btc/105"), hash("eth/2128")
	bView, err := btc.Certify(prefix.btcCoverage(105, 105, b1, b1), assets)
	ck(err)
	if _, err = eth.Certify(prefix.ethCoverage(2128, 2128, e1, e1), assets); err == nil {
		t.Fatal("ETH certified at H=E")
	}
	advance(97, 2001, "s2")
	b2, e2 := hash("btc/106"), hash("eth/2129")
	if _, err = btc.Certify(prefix.btcCoverage(106, 106, b2, b2), assets); err == nil {
		t.Fatal("ETH progress advanced BTC")
	}
	if _, err = eth.Certify(prefix.ethCoverage(2128, 2127, e1, e1), assets); err == nil {
		t.Fatal("incomplete ETH facts certified")
	}
	eView, err := eth.Certify(prefix.ethCoverage(2128, 2128, e1, e1), assets)
	ck(err)
	request := func(r m.RunView) m.Request {
		return m.Request{Domain: r.Domain, StateRef: r.Ref, From: from.Owner, To: to.Owner, SenderView: from.ViewPublicKey, RecipientView: to.ViewPublicKey}
	}
	br, er := request(bView), request(eView)
	sys := localIncomeSystem(t)
	prove := func(v m.RunView, q int64) (m.RunPayment, error) {
		return sys.Pay(v, request(v), m.RunDebit{}, fromKey.ViewSecret, 0, big.NewInt(q))
	}
	ck(sys.Accumulate(bView, from.Owner, 0, bNote))
	if _, err = prove(eView, 10); err == nil {
		t.Fatal("ETH spent the BTC-only credential")
	}
	ck(sys.Accumulate(eView, from.Owner, 0, eNote))
	if _, err = prove(bView, 21); err == nil {
		t.Fatal("BTC used ETH income to fund a shortfall")
	}
	bPay, err := prove(bView, 10)
	ck(err)
	ePay, err := prove(eView, 10)
	ck(err)
	if bPay.NF == ePay.NF || bPay.Next == ePay.Next || bView.Ref == eView.Ref {
		t.Fatal("execution domains shared debit state or roots")
	}
	ck(sys.ResetIncome())
	if _, _, err = eth.Apply(sys, er, bPay); err == nil {
		t.Fatal("ETH accepted BTC payment")
	}
	if _, _, err = btc.Apply(sys, br, ePay); err == nil {
		t.Fatal("BTC accepted ETH payment")
	}
	apply := func(l *m.RunLedger, v m.RunView, r m.Request, p m.RunPayment) {
		t.Helper()
		d, i, err := l.Apply(sys, r, p)
		ck(err)
		spent, err := (m.RunDebit{}).Restore(v, r, p, fromKey.ViewSecret, d)
		ck(err)
		got, err := v.Open(r, p, toKey.ViewSecret, true)
		ck(err)
		if d != 0 || i != 1 || spent.Version() != 1 || spent.Total().Cmp(big.NewInt(10)) != 0 ||
			got.AssetIndex != 0 || got.Amount.Cmp(spent.Total()) != 0 {
			t.Fatal("wrong per-chain debit, credit or recovery")
		}
	}
	apply(eth, eView, er, ePay)
	apply(btc, bView, br, bPay)
	advance(101, 2002, "s3")
	seal := func(l *m.RunLedger, c m.RunCoverage) [32]byte {
		t.Helper()
		v, err := l.Certify(c, assets)
		ck(err)
		return v.Ref
	}
	bc, ec := prefix.btcCoverage(106, 106, b2, b2), prefix.ethCoverage(2129, 2129, e2, e2)
	bRef, eRef := seal(btc, bc), seal(eth, ec)
	ck(btc.Rewind(bView.Ref))
	if _, _, err = eth.Apply(sys, er, ePay); err == nil || seal(eth, ec) != eRef {
		t.Fatal("BTC rewind reset ETH debit state")
	}
	apply(btc, bView, br, bPay)
	if seal(btc, bc) != bRef || seal(eth, ec) != eRef {
		t.Fatal("replay failed to reproduce both references")
	}
	t.Logf("BTC 20 and ETH 80 independent, 10 paid on each, BTC-only rewind and replay, %d B and %d B", bPay.Size(), ePay.Size())
}
