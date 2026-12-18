//go:build xap_m_account_research && (darwin || linux)

package xap_test

import (
	"crypto/sha256"
	"math"
	"math/big"
	"testing"

	"github.com/sat20-labs/xaplib/envelope"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// The fixture supplies authenticated block identities and T. There is no
// SatoshiNet consensus parser here. Height zero pins the activation parent.
type planABlock struct {
	height       uint64
	parent, hash [32]byte
	btc, eth     uint64
}

type planAPrefix struct {
	height   uint64
	hash     [32]byte
	btc, eth m.PlanWindow
}

func (p planAPrefix) advance(b planABlock) (planAPrefix, error) {
	btc, eth := p.btc, p.eth
	var err error
	if p.height == 0 {
		btc, err = m.NewPlanWindow(envelope.Bitcoin, p.height, p.hash)
		if err != nil {
			return p, err
		}
		eth, err = m.NewPlanWindow(envelope.Ethereum, p.height, p.hash)
		if err != nil {
			return p, err
		}
	}
	btc, err = btc.Advance(b.height, b.parent, b.hash, b.btc)
	if err != nil {
		return p, err
	}
	eth, err = eth.Advance(b.height, b.parent, b.hash, b.eth)
	if err != nil {
		return p, err
	}
	return planAPrefix{b.height, b.hash, btc, eth}, nil
}

func (p planAPrefix) btcCoverage(h, through uint64, block, canonical [32]byte) m.RunCoverage {
	return p.btc.Coverage(h, through, block, canonical)
}

func (p planAPrefix) ethCoverage(h, through uint64, block, canonical [32]byte) m.RunCoverage {
	return p.eth.Coverage(h, through, block, canonical)
}

func TestAccountMPlanAPrefix(t *testing.T) {
	ck := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	hash := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	base := planAPrefix{hash: hash("activation parent")}
	first := planABlock{1, base.hash, hash("s1"), 100, 2000}
	second := planABlock{2, first.hash, hash("s2"), 97, 2001}
	empty := planABlock{3, second.hash, hash("s3"), 101, 1999}
	prefix, err := base.advance(first)
	ck(err)
	if prefix.btc.Boundary() != 106 || prefix.eth.Boundary() != 2128 {
		t.Fatal("activation height mismatch")
	}
	if !prefix.btc.Mature(94) || prefix.btc.Mature(95) || !prefix.eth.Mature(1872) || prefix.eth.Mature(1873) {
		t.Fatal("wrong source maturity at the BTC or ETH boundary")
	}
	for _, bad := range []planABlock{empty, {2, hash("fork"), second.hash, 101, 2001},
		{2, first.hash, second.hash, math.MaxUint64 - 5, 2001}, {2, first.hash, second.hash, 101, math.MaxUint64 - 127}} {
		if candidate, err := prefix.advance(bad); err == nil || candidate != prefix {
			t.Fatal("invalid prefix advanced coverage")
		}
	}
	reg := m.NewIncRegistry()
	ck(reg.Add(m.AssetID{Instance: hash("instance"), Chain: 1, Deployment: hash("A")}, big.NewInt(100)))
	v := reg.Snapshot()
	_, delta, err := v.Grant(0, big.NewInt(10))
	ck(err)
	ledger := m.RunLedger{Domain: hash("btc")}
	certify := func(p planAPrefix, h, through uint64, block, canonical [32]byte, want bool) m.RunView {
		t.Helper()
		r, err := ledger.Certify(p.btcCoverage(h, through, block, canonical), v)
		if (err == nil) != want {
			t.Fatalf("wrong certification at H=%d E=%d through=%d: %v", h, p.btc.Boundary(), through, err)
		}
		return r
	}
	a, b := hash("105"), hash("106")
	certify(base, 105, 105, a, a, false)
	certify(prefix, 105, 105, a, a, true)
	credit := func(target *m.RunLedger) {
		t.Helper()
		_, err := target.Credit(hash("alice"), delta)
		ck(err)
	}
	credit(&ledger)
	certify(prefix, 106, 110, b, b, false)
	certify(prefix, 110, 110, hash("110"), hash("110"), false)
	resumed, err := prefix.advance(second)
	ck(err)
	if resumed.btc.Boundary() != 106 || resumed.eth.Boundary() != 2129 {
		t.Fatal("BTC retreat or ETH advance misapplied")
	}
	if resumed.btc.Mature(94) || !resumed.btc.Mature(91) || !resumed.eth.Mature(1873) {
		t.Fatal("source maturity did not follow the current observations")
	}
	credit(&ledger)
	certify(resumed, 106, 110, b, b, false)
	ready, err := resumed.advance(empty)
	ck(err)
	if ready.btc.Boundary() != 107 || ready.eth.Boundary() != 2129 {
		t.Fatal("empty block or ETH retreat misapplied")
	}
	certify(ready, 106, 105, b, b, false)
	certify(ready, 106, 106, b, hash("replacement"), false)
	accepted := certify(ready, 106, 106, b, b, true)
	// Recompute from the activation parent, including both end-of-block
	// credits, without retaining the previous prefix or any certified view.
	cold := base
	ledger = m.RunLedger{Domain: hash("btc")}
	for _, item := range []planABlock{first, second, empty} {
		cold, err = cold.advance(item)
		ck(err)
		if item.height < 3 {
			credit(&ledger)
		}
	}
	if cold != ready || certify(cold, 106, 106, b, b, true).Ref != accepted.Ref {
		t.Fatal("cold replay changed the end-of-block reference")
	}
}
