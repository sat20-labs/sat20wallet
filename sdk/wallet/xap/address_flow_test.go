package xap_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil/bech32"
	ed "github.com/consensys/gnark-crypto/ecc/bn254/twistededwards"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// This helper belongs to the existing real-node E2E. It does not introduce a
// new unit-test runner or change the fixture's Universe. Main/test cases use
// their real fixed domains locally, without contacting those host networks.
func (c *compactLive) runAddressChecks() {
	keys := c.keys[3]
	want, err := xapsdk.CompactRecipient(keys)
	compactOK(c.t, err)
	seenOwner, seenView := map[[32]byte]bool{}, map[[32]byte]bool{}
	for _, item := range []struct {
		network  byte
		prefix   string
		length   int
		universe string
	}{
		{envelope.Mainnet, "xap1q", 114, "46b9afecc86e7ebb200fc88e93860eef87370f86987bfa5db1125258bf87e590"},
		{envelope.Testnet, "txap1q", 115, "cb5470b223d592eefd9f4bc9e0fc8dc9230f370090ba24f750f5ccf8bbe8345f"},
		{envelope.Regtest, "rxap1q", 115, "45a8fbaa48fb99a361150ef50636c095da76d71d07b9cdc639fc0f19a8180eb6"},
	} {
		universe, err := envelope.NetworkUniverse(item.network)
		compactOK(c.t, err)
		if indexapi.Hex(universe) != item.universe || item.network == envelope.Regtest && universe != compactUniverse {
			c.t.Fatal("fixed Universe differs from the approved value or existing regtest")
		}
		envKeys, err := xapsdk.DerivePersonalKeys(c.root, 3, universe)
		compactOK(c.t, err)
		defer envKeys.Clear()
		envRecipient, err := xapsdk.CompactRecipient(envKeys)
		compactOK(c.t, err)
		if seenOwner[envRecipient.OwnerRoot] || seenView[envRecipient.View] {
			c.t.Fatal("fixed environments reused a private receiving identity")
		}
		seenOwner[envRecipient.OwnerRoot], seenView[envRecipient.View] = true, true
		address, err := envKeys.Address(item.network)
		compactOK(c.t, err)
		if len(address) != item.length || !strings.HasPrefix(address, item.prefix) || address != strings.ToLower(address) {
			c.t.Fatal("noncanonical XAP address layout", item.prefix)
		}
		for _, encoded := range []string{address, strings.ToUpper(address)} {
			got, err := txcore.DecodeAddress(encoded, item.network)
			compactOK(c.t, err)
			if got != envRecipient {
				c.t.Fatal("address changed the public recipient")
			}
			ours, err := envKeys.OwnsAddress(encoded, item.network)
			compactOK(c.t, err)
			if !ours {
				c.t.Fatal("local ownership check rejected its own full capability")
			}
		}
		if item.network != envelope.Regtest {
			if _, err := keys.Address(item.network); err == nil {
				c.t.Fatal("regtest keys were relabelled with another environment HRP")
			}
		}
	}
	address, err := keys.Address(envelope.Regtest)
	compactOK(c.t, err)
	ours, err := c.keys[4].OwnsAddress(address, envelope.Regtest)
	compactOK(c.t, err)
	if ours {
		c.t.Fatal("address ownership crossed HD subaccounts")
	}
	otherU := compactUniverse
	otherU[0] ^= 1 // Negative fixture only; not a new environment constant.
	otherKeys, err := xapsdk.DerivePersonalKeys(c.root, 3, otherU)
	compactOK(c.t, err)
	defer otherKeys.Clear()
	ours, err = otherKeys.OwnsAddress(address, envelope.Regtest)
	if ours || err == nil {
		c.t.Fatal("address ownership accepted keys outside the fixed environment")
	}
	other, err := xapsdk.CompactRecipient(c.keys[4])
	compactOK(c.t, err)
	changedView := want
	changedView.View = other.View
	foreignView, err := txcore.EncodeAddress(envelope.Regtest, changedView)
	compactOK(c.t, err)
	ours, err = keys.OwnsAddress(foreignView, envelope.Regtest)
	compactOK(c.t, err)
	if ours {
		c.t.Fatal("ownership checked only OwnerRoot, not the viewing key")
	}
	hr, data, _, err := bech32.DecodeNoLimitWithVersion(address)
	compactOK(c.t, err)
	encode := func(hrp string, values []byte) string {
		text, err := bech32.EncodeM(hrp, values)
		compactOK(c.t, err)
		return text
	}
	rawAddress := func(recipient txcore.Recipient) string {
		var payload [64]byte
		copy(payload[:32], recipient.OwnerRoot[:])
		copy(payload[32:], recipient.View[:])
		values, err := bech32.ConvertBits(payload[:], 8, 5, true)
		compactOK(c.t, err)
		return encode(hr, append([]byte{0}, values...))
	}
	version := append([]byte(nil), data...)
	version[0] = 1
	padding := append([]byte(nil), data...)
	padding[len(padding)-1] |= 1
	bech32Only, err := bech32.Encode(hr, data)
	compactOK(c.t, err)
	zeroOwner := want
	zeroOwner.OwnerRoot = [32]byte{}
	largeOwner := want
	for i := range largeOwner.OwnerRoot {
		largeOwner.OwnerRoot[i] = 0xff
	}
	badPoint := want
	for i := range badPoint.View {
		badPoint.View[i] = 0xff
	}
	var identity, torsion ed.PointAffine
	identity.Y.SetOne()
	torsion.Y.SetInt64(-1)
	zeroPoint, smallPoint := want, want
	zeroPoint.View, smallPoint.View = identity.Bytes(), torsion.Bytes()
	last := byte('q')
	if address[len(address)-1] == last {
		last = 'p'
	}
	for _, bad := range []string{
		address[:len(address)-1] + string(last), address[:len(address)-1],
		"R" + address[1:], encode("txap", data), encode("badp", data),
		encode(hr, version), encode(hr, padding), bech32Only,
		rawAddress(zeroOwner), rawAddress(largeOwner), rawAddress(badPoint),
		rawAddress(zeroPoint), rawAddress(smallPoint),
	} {
		if _, err := txcore.DecodeAddress(bad, envelope.Regtest); err == nil {
			c.t.Fatal("XAP address accepted an invalid encoding/environment/capability")
		}
	}
	for _, bad := range []txcore.Recipient{zeroOwner, largeOwner, badPoint, zeroPoint, smallPoint} {
		if _, err := txcore.EncodeAddress(envelope.Regtest, bad); err == nil {
			c.t.Fatal("XAP address encoded an invalid public capability")
		}
	}
	if _, err := txcore.EncodeAddress(255, want); err == nil {
		c.t.Fatal("XAP address encoded an unknown environment")
	}
	if _, err := txcore.DecodeAddress(address, 255); err == nil {
		c.t.Fatal("XAP address decoded an unknown environment")
	}
	if _, err := envelope.NetworkUniverse(255); err == nil {
		c.t.Fatal("fixed Universe mapping accepted an unknown environment")
	}
	c.checkServiceUniverse()
	c.t.Log("XAP_ADDRESS_BOUNDARIES_PASS: v0 HRPs/length/canonical recipient, both-field local ownership, wrong environment/version/padding/checksum/field/point/subgroup rejected")
	c.t.Log("XAP_FIXED_UNIVERSE_PASS: exact three constants, environment-separated HD recipients, mismatched key environment rejected, existing real regtest domain unchanged; main/test live networks NOT_RUN")
}

// The real service binary must reject a different well-formed Universe
// before opening a database or contacting any source. Never touch its live DB.
func (c *compactLive) checkServiceUniverse() {
	wrong, err := envelope.NetworkUniverse(envelope.Mainnet)
	compactOK(c.t, err)
	data := filepath.Join(c.dir, "rejected-universe-db")
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		c.t.Fatal("rejection fixture path already exists", err)
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(c.dir, "xap-indexer"),
		"-trusted-regtest", "-config", filepath.Join(c.dir, "compact-networks.toml"),
		"-data", data, "-universe", indexapi.Hex(wrong),
		"-compact-params", filepath.Join(c.dir, "compact-params"), "-listen", "127.0.0.1:0")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "universe must match the fixed XAP regtest Universe") {
		c.t.Fatal("service did not reject another environment before startup", err, string(out))
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		c.t.Fatal("rejected Universe opened a database", err)
	}
}
