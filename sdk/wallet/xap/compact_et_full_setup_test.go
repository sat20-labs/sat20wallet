package xap_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func checkETFullOwned(t *testing.T, path string, kind, perm os.FileMode) {
	t.Helper()
	st, err := os.Lstat(path)
	compactOK(t, err)
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() || st.Mode().Type() != kind || st.Mode().Perm() != perm ||
		kind == 0 && owner.Nlink != 1 {
		t.Fatal("local ETH F requires a private owned fixture entry:", filepath.Base(path))
	}
}

func etFullParamsDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("XAP_QUERY_RUN_DIR")
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !strings.HasPrefix(filepath.Base(dir), "xap-sdk-btc-sn.") {
		t.Fatal("local ETH F needs a private owned run directory")
	}
	checkETFullOwned(t, dir, os.ModeDir, 0700)
	phys, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	if filepath.Base(phys) != filepath.Base(dir) || filepath.Dir(phys) != "/tmp" && filepath.Dir(phys) != "/private/tmp" {
		t.Fatal("local ETH F needs an actual private temp workspace")
	}
	checkETFullOwned(t, filepath.Join(dir, "query-session"), 0, 0600)
	regtestRunDir(t) // the existing owned runner marker is mandatory
	return filepath.Join(dir, "compact-params")
}

func ethSNSemiLayouts() []txcore.SemiLayout {
	return []txcore.SemiLayout{txcore.NativeSemiSplitLayout(), txcore.NativeTToMLayout(),
		txcore.BTCMixedSemiExportLayout(true), txcore.BTCMixedSemiExportLayout(false)}
}

func ethSNSemiProfilesOK(profiles []config.SemiProfile) bool {
	want := ethSNSemiLayouts()
	if len(profiles) != len(want) {
		return false
	}
	for i, p := range profiles {
		if p.Layout.Relation() != want[i].Relation() {
			return false
		}
	}
	return true
}

func ethSNFullSemiProfilesOK(profiles []config.SemiProfile) bool {
	return len(profiles) == 2 && txcore.IsNativeBasketSemiSet(profiles[0].Layout.Relation(), profiles[1].Layout.Relation())
}

func ethSNLayouts(semi, full bool) []txcore.SemiLayout {
	var layouts []txcore.SemiLayout
	if semi {
		layouts = ethSNSemiLayouts()
	}
	if full {
		layouts = append(layouts, txcore.NativeTToMBasketLayout(), txcore.NativeMToTBasketLayout())
	}
	return layouts
}

func ethSNJointProfilesOK(profiles []config.SemiProfile) bool {
	want := ethSNLayouts(true, true)
	if len(profiles) != len(want) {
		return false
	}
	for i, profile := range profiles {
		if profile.Layout.Relation() != want[i].Relation() {
			return false
		}
	}
	return true
}

func etPrivateBaseManifest(t *testing.T, path string, split bool) config.CompactParameters {
	t.Helper()
	checkETFullOwned(t, path, os.ModeDir, 0700)
	checkETFullOwned(t, filepath.Join(path, "compact.gob"), 0, 0600)
	m, err := config.ReadCompactManifest(path)
	compactOK(t, err)
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	compactOK(t, err)
	wantSemi := 0
	fullSN := os.Getenv(ethSNMode) == "1" && checkETFullMode(t)
	if split {
		wantSemi = len(ethSNSemiLayouts())
	} else if fullSN {
		wantSemi = 2
	}
	validSemi := (!split || ethSNSemiProfilesOK(m.SemiProfiles)) &&
		(split || !fullSN || ethSNFullSemiProfilesOK(m.SemiProfiles))
	if *nativeMultiD3 || *btcBasketExportCase {
		wantSemi = len(ethSNLayouts(true, true))
		validSemi = ethSNJointProfilesOK(m.SemiProfiles)
	}
	if m.Gas.Context != (envelope.Context{Universe: u, Chain: 2}) || m.Budget != liveBudget || len(m.Slots) != 3 ||
		m.Slots[0] != 2 || m.Slots[1] != 258 || m.Slots[2] != etFullChain || len(m.Profiles) != 1 ||
		len(m.SemiProfiles) != wantSemi || len(m.FullNativeProfiles) != 0 || m.Profiles[0].Shape.Relation() != shape(envelope.Deploy, 0, nil, nil).Relation() ||
		!validSemi {
		t.Fatal("private ETH proof setup does not match the expected three-host manifest")
	}
	return m
}

type etFullProfileJSON struct {
	Relation    string `json:"relation"`
	Bundle      string `json:"bundle_sha256"`
	Fingerprint string `json:"verifier_fingerprint"`
}

type etFullDeclarationJSON struct {
	Version  uint32                                             `json:"version"`
	Profiles [txcore.EthereumFullProfileCount]etFullProfileJSON `json:"profiles"`
}

// TestCompactPrepareETFull is called only by the explicit owned runner, before
// it starts any native process. The three new artifacts never replace or join
// a legacy profile; the canonical declaration appears only after all writes.
func TestCompactPrepareETFull(t *testing.T) {
	if !checkETFullSelection(t) {
		t.Skip("explicit owned local ETH F offline setup required")
	}
	if os.Getenv("XAP_SDK_ET_TOPOLOGY") != "" || os.Getenv("XAP_NETWORK_BTC_RPC") != "" || os.Getenv("XAP_NETWORK_SN_RPC") != "" ||
		os.Getenv("XAP_NETWORK_ETH_RPC") != "" {
		t.Fatal("local ETH F setup must precede all live fixture endpoints")
	}
	path := etFullParamsDir(t)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("local ETH F setup will not reuse or replace an existing proof workspace")
	}
	// Use the same three-host Compact and SatoshiNet funding setup as E-T.
	// A nonnil isolated callback would intentionally suppress that funding.
	prepareCompactRegtest(t, nil)
	prepareETFullParameters(t, path)
}

func prepareETFullParameters(t *testing.T, path string) {
	t.Helper()
	m := etPrivateBaseManifest(t, path, false)
	decl := etFullDeclarationJSON{Version: 1}
	for i, option := range txcore.EthereumLocalFullProofOptions() {
		name, bundle, digest, fp, err := txcore.PrepareEthereumLocalFullDev(option.Kind, m.Budget)
		compactOK(t, err)
		if name != option.Relation || len(bundle) == 0 || digest == ([32]byte{}) || fp == ([32]byte{}) {
			clear(bundle)
			t.Fatal("local ETH F setup did not produce its exact development relation", option.Name)
		}
		decl.Profiles[i] = etFullProfileJSON{Relation: name, Bundle: indexapi.Hex(digest), Fingerprint: indexapi.Hex(fp)}
		safetySave(t, filepath.Join(path, name+".bin"), bundle)
		clear(bundle)
	}
	raw, err := json.Marshal(decl)
	compactOK(t, err)
	_, err = config.DecodeEthereumLocalFullDeclaration(raw, m.Budget)
	compactOK(t, err)
	safetySave(t, filepath.Join(path, config.EthereumLocalFullManifestName), raw)
}

func loadETFullFixture(t *testing.T) *config.EthereumLocalFullProofs {
	t.Helper()
	if !checkETFullMode(t) {
		t.Fatal("local ETH F proof loading is exclusive to the named live fixture")
	}
	path := etFullParamsDir(t)
	m := etPrivateBaseManifest(t, path, false)
	checkETFullOwned(t, filepath.Join(path, config.EthereumLocalFullManifestName), 0, 0600)
	for _, option := range txcore.EthereumLocalFullProofOptions() {
		checkETFullOwned(t, filepath.Join(path, option.Relation+".bin"), 0, 0600)
	}
	proofs, err := config.LoadEthereumLocalFullProofs(path, m.Budget)
	compactOK(t, err)
	etFullProofPins(t, proofs)
	return proofs
}
