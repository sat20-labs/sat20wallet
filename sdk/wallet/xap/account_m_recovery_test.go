//go:build xap_m_account_research

package xap_test

import (
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xap "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/tyler-smith/go-bip39"
)

func freshMAccounts(t *testing.T) ([32]byte, string, string, func(string, uint32) *xap.PersonalKeys) {
	t.Helper()
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	if err != nil {
		t.Fatal(err)
	}
	net := &chaincfg.RegressionNetParams
	words := func() string {
		entropy, err := bip39.NewEntropy(128)
		if err != nil {
			t.Fatal(err)
		}
		defer clear(entropy)
		phrase, err := bip39.NewMnemonic(entropy)
		if err != nil {
			t.Fatal(err)
		}
		return phrase
	}
	alice, bob := words(), words()
	importKeys := func(phrase string, sub uint32) *xap.PersonalKeys {
		t.Helper()
		w := satwallet.NewInternalWalletWithMnemonic(phrase, "", net)
		if w == nil {
			t.Fatal("could not import ephemeral wallet")
		}
		k, err := xap.DerivePersonalKeys(w, sub, u)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	return u, alice, bob, importKeys
}

// This experiment exercises the SDK's actual HD import with fixed research
// registries. It does not introduce a host carrier or wallet backup.
func TestAccountMResearchMnemonicRecovery(t *testing.T) {
	u, alice, bob, importKeys := freshMAccounts(t)
	describe := func(phrase string, sub uint32) xap.PersonalRecipient {
		k := importKeys(phrase, sub)
		defer k.Clear()
		d, err := k.Recipient()
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	a, b := describe(alice, 0), describe(bob, 1)
	ids := []m.AssetID{
		{Instance: u, Chain: uint16(envelope.Regtest), Deployment: sha256.Sum256([]byte("public deployment A"))},
		{Instance: u, Chain: uint16(envelope.Regtest), Deployment: sha256.Sum256([]byte("public deployment B"))},
	}
	sys, err := m.NewSystem(ids)
	if err != nil {
		t.Fatal(err)
	}
	// Public issuance is the only starting balance. No saved wallet opening
	// or per-payment randomness is available when restoring either party.
	initial := func(q int64) m.Opening {
		return m.Opening{Balances: []*big.Int{big.NewInt(q), new(big.Int)}, Blind: new(big.Int)}
	}
	pay := func(s *m.System, from, to xap.PersonalRecipient, opening m.Opening, version uint64, index int, n int64) m.Transfer {
		t.Helper()
		ref, err := s.Commit(opening)
		if err != nil {
			t.Fatal(err)
		}
		req := m.Request{Domain: u, StateRef: sha256.Sum256(ref[:]), From: from.Owner, To: to.Owner,
			SenderView: from.ViewPublicKey, RecipientView: to.ViewPublicKey, SpendVersion: version}
		payment, err := s.Prove(req, opening, index, big.NewInt(n))
		if err != nil {
			t.Fatal(err)
		}
		if payment.RefCommitment != ref {
			t.Fatal("wrong historical commitment")
		}
		if err := s.Verify(payment); err != nil {
			t.Fatal(err)
		}
		return payment
	}
	first := pay(sys, a, b, initial(100), 0, 0, 30)
	restore := func(s *m.System, phrase string, sub uint32, opening m.Opening, event m.Transfer, incoming bool, index int, want int64) m.Opening {
		t.Helper()
		group := 0
		if incoming {
			group = 1
		}
		k := importKeys(phrase, sub)
		d, err := s.Recover(event, group, k.ViewSecret)
		k.Clear()
		if err != nil {
			t.Fatal(err)
		}
		cm, err := s.Commit(opening)
		if err != nil {
			t.Fatal(err)
		}
		if incoming {
			cm, err = m.AddCommitments(cm, event.Delta)
		} else {
			cm, err = m.SubCommitments(cm, event.Delta)
		}
		if err != nil {
			t.Fatal(err)
		}
		next, err := s.ApplyOpening(opening, d, incoming)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Commit(next)
		if err != nil || got != cm || d.AssetIndex != index || next.Balances[index].Cmp(big.NewInt(want)) != 0 {
			t.Fatal("restored private amount or commitment mismatch")
		}
		for i, balance := range opening.Balances {
			if i != index && next.Balances[i].Cmp(balance) != 0 {
				t.Fatal("recovery changed another holding")
			}
		}
		return next
	}
	restored := restore(sys, bob, 1, initial(0), first, true, 0, 30)
	second := pay(sys, b, a, restored, 0, 0, 7)
	// Independent history, same issuance and same final 30. Keep the
	// original account circuit, registry and setup identical. The payer is
	// restored only after the ten transfers have been published.
	parts := make([]m.Transfer, 10)
	payer := initial(100)
	for j := range parts {
		parts[j] = pay(sys, a, b, payer, uint64(j), 0, 3)
		payer = restore(sys, alice, 0, payer, parts[j], false, 0, 100-3*int64(j+1))
	}
	split := initial(0)
	for j, part := range parts {
		split = restore(sys, bob, 1, split, part, true, 0, 3*int64(j+1))
	}
	afterTen := pay(sys, b, a, split, 0, 0, 7)
	afterTenBalance := restore(sys, bob, 1, split, afterTen, false, 0, 23)
	full := pay(sys, b, a, afterTenBalance, 1, 0, 23)
	restore(sys, bob, 1, afterTenBalance, full, false, 0, 0)
	if len(second.Proof) != 128 || len(afterTen.Proof) != len(second.Proof) || len(full.Proof) != len(second.Proof) {
		t.Fatal("original account proof length changed with receipt history")
	}
	t.Logf("same setup: 1x30 vs 10x3, pay 7: %d / %d proof bytes; remaining 23 spent in full", len(second.Proof), len(afterTen.Proof))
	// Rescan the complete confirmed history for each fresh wallet.
	oldA := restore(sys, alice, 0, restore(sys, alice, 0, initial(100), first, false, 0, 70), second, true, 0, 77)
	oldB := restore(sys, bob, 1, restore(sys, bob, 1, initial(0), first, true, 0, 30), second, false, 0, 23)
	wrong := importKeys(bob, 0)
	defer wrong.Clear()
	if _, err := sys.Recover(first, 1, wrong.ViewSecret); err == nil {
		t.Fatal("different HD subaccount recovered a private payment")
	}
	for i := range first.Recovery {
		invalid := first
		invalid.Recovery[i].Tag[0] ^= 1
		if sys.Verify(invalid) == nil {
			t.Fatal("proof accepted changed recovery data")
		}
	}
	t.Logf("two independent mnemonic imports, two verified payments, both openings recovered (77/23), %d constraints", sys.Constraints())

	// Baseline only: this older relation needs a second setup. Distinguish
	// stability of the commitment from portability of proofs and ciphertext.
	for i := byte('C'); i <= 'I'; i++ {
		ids = append(ids, m.AssetID{Instance: u, Chain: uint16(envelope.Regtest),
			Deployment: sha256.Sum256([]byte("public deployment " + string(i)))})
	}
	expanded, err := m.NewSystem(ids)
	if err != nil {
		t.Fatal(err)
	}
	if expanded.AssetCount() != 9 || expanded.RegistryID() == sys.RegistryID() ||
		expanded.Verify(first) == nil || sys.Verify(first) != nil {
		t.Fatal("proof could not be attributed to its historical registry")
	}
	key := importKeys(bob, 1)
	_, err = expanded.Recover(first, 1, key.ViewSecret)
	key.Clear()
	if err == nil {
		t.Fatal("original ciphertext was interpreted against a different registry")
	}
	extend := func(old m.Opening) m.Opening {
		t.Helper()
		before, err := sys.Commit(old)
		if err != nil {
			t.Fatal(err)
		}
		for len(old.Balances) < len(ids) {
			old.Balances = append(old.Balances, new(big.Int))
		}
		after, err := expanded.Commit(old)
		if err != nil || before != after {
			t.Fatal("zero-balance registry extension changed the account commitment")
		}
		return old
	}
	from, to := extend(oldA), extend(oldB)
	// Additional public issuance fixtures supply seven other holdings to
	// Bob and one unit of the new ninth asset to Alice.
	for i := 1; i < 8; i++ {
		to.Balances[i] = big.NewInt(int64(i))
	}
	from.Balances[8] = big.NewInt(1)
	ninth := pay(expanded, a, b, from, 1, 8, 1)
	to = restore(expanded, bob, 1, to, ninth, true, 8, 1)
	// With nine nonzero holdings, spend the old asset first. Dropping
	// the new asset or treating it as zero must change the opening.
	omitted := m.Opening{Balances: append([]*big.Int(nil), to.Balances...), Blind: to.Blind}
	omitted.Balances[8] = new(big.Int)
	incomplete, err := expanded.Commit(omitted)
	if err != nil {
		t.Fatal(err)
	}
	oldSpend := pay(expanded, b, a, to, 1, 0, 3)
	if oldSpend.RefCommitment == incomplete {
		t.Fatal("an incomplete opening matched the full nine-asset account")
	}
	to = restore(expanded, bob, 1, to, oldSpend, false, 0, 20)
	newSpend := pay(expanded, b, a, to, 2, 8, 1)
	if len(oldSpend.Proof) != len(second.Proof) || len(newSpend.Proof) != len(second.Proof) {
		t.Fatal("fixed-registry expansion changed proof length")
	}
	to = restore(expanded, bob, 1, to, newSpend, false, 8, 0)
	from = restore(expanded, alice, 0, from, ninth, false, 8, 0)
	from = restore(expanded, alice, 0, from, oldSpend, true, 0, 80)
	from = restore(expanded, alice, 0, from, newSpend, true, 8, 1)
	if new(big.Int).Add(from.Balances[0], to.Balances[0]).Cmp(big.NewInt(100)) != 0 ||
		new(big.Int).Add(from.Balances[8], to.Balances[8]).Cmp(big.NewInt(1)) != 0 {
		t.Fatal("issuance mismatch after spending old and new assets")
	}
	t.Logf("nine holdings: old and new assets spent, historical registry required, second setup %d constraints", expanded.Constraints())
}
