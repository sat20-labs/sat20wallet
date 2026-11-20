package xap

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	ed "github.com/consensys/gnark-crypto/ecc/bn254/twistededwards"
)

type fixtureKeySource struct {
	seed  [32]byte
	err   error
	calls int
}

func (s *fixtureKeySource) DeriveXAPSeed(uint32) ([32]byte, error) { s.calls++; return s.seed, s.err }
func keyVectorSource(t *testing.T) *fixtureKeySource {
	t.Helper()
	b, err := hex.DecodeString("f08e3c5834f2d4290fba892bd9f297acc9726017a3f108dc8e1ac0281483a244")
	if err != nil {
		t.Fatal(err)
	}
	s := &fixtureKeySource{}
	copy(s.seed[:], b)
	return s
}

// Public fixture: independently computed BIP32 leaf + HMAC-SHA256 rejection
// vectors. Not generated from the implementation being tested at runtime.
func TestXAPPersonalKeysFixedVectorsAndDomains(t *testing.T) {
	s := keyVectorSource(t)
	u := [32]byte{123, 31, 19}
	k, err := DerivePersonalKeys(s, 3, u)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Clear()
	got := [][32]byte{k.SpendSecret, k.ViewSecret, k.SenderRecovery}
	want := []string{
		"2b18f90820bf06989c0261cd665fe9356017437fc87c6076d6fd703b2ce4d200",
		"04d8d3a97d04c7699f6e6880906ce19941f374b42ff05431cd9aabb88373a46f",
		"6afd2aef7b313322e78bfea39de74335565267085f5d2d1f0a7cb2ac75e79766",
	}
	for i, v := range got {
		if hex.EncodeToString(v[:]) != want[i] {
			t.Fatalf("role %d deterministic vector changed", i)
		}
		if v == s.seed {
			t.Fatal("role reuses raw HD leaf")
		}
		for j := 0; j < i; j++ {
			if got[j] == v {
				t.Fatal("roles share a secret")
			}
		}
	}
	r, err := k.Recipient()
	if err != nil {
		t.Fatal(err)
	}
	cap, err := CompactRecipient(k)
	if err != nil || cap.OwnerRoot != r.Owner || cap.View != r.ViewPublicKey {
		t.Fatal("receive capability", err)
	}
	cap.View = [32]byte{}
	cap.OwnerRoot = [32]byte{}
	if k.ViewSecret == ([32]byte{}) || k.SpendSecret == ([32]byte{}) {
		t.Fatal("receive copy aliases keys")
	}
	again, err := DerivePersonalKeys(s, 3, u)
	if err != nil {
		t.Fatal(err)
	}
	if *again != *k {
		t.Fatal("repeat changed keys")
	}
	again.Clear()
	u[31] = 1
	other, err := DerivePersonalKeys(s, 3, u)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Clear()
	if other.SpendSecret == k.SpendSecret || other.ViewSecret == k.ViewSecret || other.SenderRecovery == k.SenderRecovery {
		t.Fatal("Universe domains collide")
	}
	if _, err := json.Marshal(k); err == nil {
		t.Fatal("private capabilities serialized")
	}
	for _, text := range []string{fmt.Sprint(k), fmt.Sprintf("%#v", k)} {
		if !strings.Contains(text, "secrets") || strings.Contains(text, want[0]) {
			t.Fatal("unsafe key formatting")
		}
	}
	k.Clear()
	if *k != (PersonalKeys{}) {
		t.Fatal("clear left secret fields")
	}
	if _, err := k.Recipient(); err == nil {
		t.Fatal("cleared keys still usable")
	}
}

func TestXAPPersonalKeysFailClosedAndCanonical(t *testing.T) {
	s := keyVectorSource(t)
	u := [32]byte{1}
	for _, run := range []func() (*PersonalKeys, error){
		func() (*PersonalKeys, error) { return DerivePersonalKeys(nil, 0, u) },
		func() (*PersonalKeys, error) { var n *fixtureKeySource; return DerivePersonalKeys(n, 0, u) },
		func() (*PersonalKeys, error) { return DerivePersonalKeys(s, 1<<31, u) },
		func() (*PersonalKeys, error) { return DerivePersonalKeys(s, 0, [32]byte{}) },
		func() (*PersonalKeys, error) { return DerivePersonalKeys(&fixtureKeySource{}, 0, u) },
		func() (*PersonalKeys, error) {
			return DerivePersonalKeys(&fixtureKeySource{seed: s.seed, err: errors.New("locked")}, 0, u)
		},
	} {
		if k, err := run(); err == nil || k != nil {
			t.Fatal("failed derivation returned keys")
		}
	}
	if s.calls != 0 {
		t.Fatal("invalid request called wallet")
	}
	curve := ed.GetEdwardsCurve()
	for i := 0; i < 256; i++ {
		universe := u
		universe[30] = byte(i)
		k, err := DerivePersonalKeys(s, 0, universe)
		if err != nil {
			t.Fatal(err)
		}
		for _, raw := range [][32]byte{k.SpendSecret} {
			n := new(big.Int).SetBytes(raw[:])
			if n.Sign() <= 0 || n.Cmp(fr.Modulus()) >= 0 {
				t.Fatal("noncanonical field key")
			}
		}
		v := new(big.Int).SetBytes(k.ViewSecret[:])
		if v.Sign() <= 0 || v.Cmp(&curve.Order) >= 0 {
			t.Fatal("noncanonical viewing scalar")
		}
		k.Clear()
	}
}
