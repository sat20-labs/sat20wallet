//go:build darwin && xapnative

package xap_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sat20-labs/xap-indexer/config"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const (
	btcETHFullMark = "XAP-SDK-BTC-ETH-FULL-F-1\n"
	btcETHFullFile = "compact-btc-eth-full-f-session"
)

type btcETHFullProfile struct {
	Relation    string `json:"relation"`
	Bundle      string `json:"bundle_sha256"`
	Fingerprint string `json:"verifier_fingerprint"`
}

type btcETHFullDecl struct {
	Version  uint32               `json:"version"`
	Profiles [2]btcETHFullProfile `json:"profiles"`
}

func btcETHFullDir(t *testing.T, prepared bool) (string, string) {
	t.Helper()
	if !checkBTCETHFullSelect(t) {
		t.Fatal("BTC→ETH F requires its named owned fixture")
	}
	dir := regtestRunDir(t)
	phys, err := filepath.EvalSymlinks(dir)
	compactOK(t, err)
	if filepath.Dir(phys) != "/private/tmp" || !strings.HasPrefix(filepath.Base(phys), "xap-sdk-btc-sn.") {
		t.Fatal("BTC→ETH F requires the fresh owned physical /private/tmp scenario")
	}
	checkCompactFOwned(t, phys, os.ModeDir, 0700)
	mark := filepath.Join(phys, btcETHFullFile)
	if prepared {
		checkCompactFOwned(t, mark, 0, 0600)
		b, err := os.ReadFile(mark)
		compactOK(t, err)
		if string(b) != btcETHFullMark {
			t.Fatal("wrong BTC→ETH F preparation marker")
		}
	} else if _, err := os.Lstat(mark); !os.IsNotExist(err) {
		t.Fatal("BTC→ETH F setup will not reuse or replace an existing scenario")
	}
	return dir, phys
}

// This entrypoint prepares only the two existing typed verifier bundles and
// their canonical explicit declaration. It runs before any fixture node.
func TestCompactPrepareBTCETHFullF(t *testing.T) {
	if !checkBTCETHFullSelect(t) {
		t.Skip("explicit owned BTC→ETH F setup required")
	}
	dir, phys := btcETHFullDir(t, false)
	params := filepath.Join(phys, "compact-params")
	if _, err := os.Lstat(params); !os.IsNotExist(err) {
		t.Fatal("BTC→ETH F setup will not replace an existing parameter directory")
	}
	prepareCompactRegtest(t, func(m *config.CompactParameters, path string) {
		creation, row, creationName := txcore.RegtestBTCETHFullCreationShape()
		createRel, createBundle, createDigest, err := txcore.PrepareFullNativeCreationDevelopment(creation, row, m.Budget)
		compactOK(t, err)
		if createRel != creationName || row != 1 || len(createBundle) == 0 || createDigest == ([32]byte{}) {
			clear(createBundle)
			t.Fatal("BTC→ETH F setup produced a different Creation relation")
		}
		safetySave(t, filepath.Join(path, createRel+".bin"), createBundle)
		clear(createBundle)

		move, moveName := txcore.RegtestBTCETHFullMoveShape()
		moveRel, moveBundle, moveDigest, err := txcore.PrepareFullNativeMoveDevelopment(move, m.Budget)
		compactOK(t, err)
		if moveRel != moveName || len(moveBundle) == 0 || moveDigest == ([32]byte{}) {
			clear(moveBundle)
			t.Fatal("BTC→ETH F setup produced a different Move relation")
		}
		safetySave(t, filepath.Join(path, moveRel+".bin"), moveBundle)
		clear(moveBundle)

		profiles := []config.FullNativeProfile{
			{Relation: createRel, Shape: creation, FullIndex: row, Digest: createDigest},
			{Relation: moveRel, Shape: move, Digest: moveDigest},
		}
		loaded, err := config.LoadFullNativeProfiles(path, profiles, m.Budget)
		compactOK(t, err)
		pins := loaded.Pins()
		if len(pins) != 2 || pins[0].Name == pins[1].Name || pins[0].Fingerprint == pins[1].Fingerprint {
			t.Fatal("BTC→ETH F setup did not load two distinct typed proof pins")
		}
		decl := btcETHFullDecl{Version: 1}
		creationVerifier := loaded.Creation(creation, row)
		moveVerifier := loaded.Move(move)
		if creationVerifier == nil || moveVerifier == nil {
			t.Fatal("BTC→ETH F setup could not load the exact typed verifiers")
		}
		createFP, err := creationVerifier.Fingerprint()
		compactOK(t, err)
		moveFP, err := moveVerifier.Fingerprint()
		compactOK(t, err)
		decl.Profiles = [2]btcETHFullProfile{
			{Relation: createRel, Bundle: indexapi.Hex(createDigest), Fingerprint: indexapi.Hex(createFP)},
			{Relation: moveRel, Bundle: indexapi.Hex(moveDigest), Fingerprint: indexapi.Hex(moveFP)},
		}
		raw, err := json.Marshal(decl)
		compactOK(t, err)
		if _, err := config.DecodeBTCETHFullCombinedDeclaration(raw, m.Budget); err != nil {
			t.Fatal(err)
		}
		safetySave(t, filepath.Join(path, config.BTCETHFullCombinedManifestName), raw)
	})
	if current, err := filepath.EvalSymlinks(dir); err != nil || current != phys {
		t.Fatal("BTC→ETH F owned preparation directory changed")
	}
	safetySave(t, filepath.Join(phys, btcETHFullFile), []byte(btcETHFullMark))
}
