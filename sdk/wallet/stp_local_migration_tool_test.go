//go:build stp_local_migrate && !wasm && !badger && (darwin || linux)

package wallet

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
)

var migrateDBPath = flag.String("db", "", "absolute path to one existing, stopped native SDK/Core Pebble database")
var migrateChain = flag.String("chain", "", "explicit Bitcoin network: mainnet, testnet4, testnet3, regtest, signet")
var migrateApply = flag.Bool("apply", false, "write planned owner-local RGB snapshots; the default is read-only")

func TestRunSTPMigration(t *testing.T) {
	if *migrateDBPath == "" && *migrateChain == "" && !*migrateApply {
		t.Skip("offline tool requires explicit flags")
	}
	if flag.Lookup("test.run").Value.String() != "^TestRunSTPMigration$" || flag.NArg() != 0 {
		t.Fatal("migration requires exact -test.run=^TestRunSTPMigration$ and explicit flags")
	}
	previousLog := Log.Out
	Log.SetOutput(io.Discard) // The tool reports counts, not channel IDs or transaction bytes.
	defer Log.SetOutput(previousLog)
	report, applied, err := runLocalMigration(*migrateDBPath, *migrateChain, *migrateApply)
	if err != nil {
		t.Fatalf("migration stopped (channel batches committed=%d): %v", applied, err)
	}
	fmt.Printf("STP_LOCAL_MIGRATION mode_apply=%t plan_rows=%d compact_rows=%d non_rgb_rows=%d channel_batches_committed=%d\n",
		*migrateApply, report.Convert, report.Compact, report.Other, applied)
}

func runLocalMigration(path, chain string, apply bool) (report migrateReport, applied int, err error) {
	switch chain {
	case "mainnet", "testnet4", "testnet3", "regtest", "signet":
	default:
		return report, 0, errors.New("explicit valid --chain is required")
	}
	if GetDBKeyPrefix() != "" {
		return report, 0, errors.New("WASM/light-node stores are not supported")
	}
	path, lock, err := openMigrateDB(path)
	if err != nil {
		return report, 0, err
	}
	defer lock.Close()
	prior := _chain
	_chain = chain
	defer func() { _chain = prior }()
	opts := func(readOnly bool) *pebble.Options {
		return &pebble.Options{ReadOnly: readOnly, ErrorIfNotExists: true, Lock: lock, FS: migrateLockFS{vfs.Default}}
	}
	ro, err := pebble.Open(path, opts(true))
	if err != nil {
		return report, 0, err
	}
	plans, report, err := planLocalMigration(&migrateKV{peb: ro})
	closeErr := ro.Close()
	if err != nil || closeErr != nil || !apply || len(plans) == 0 {
		return report, 0, errors.Join(err, closeErr)
	}
	// Keep the same exclusive directory lock from before preflight across
	// read-only -> writer. Never let the wallet or Core race this handoff.
	rw, err := pebble.Open(path, opts(false))
	if err != nil {
		return report, 0, err
	}
	defer func() { err = errors.Join(err, rw.Close()) }()
	kv := &migrateKV{peb: rw}
	for _, owner := range plans {
		for k, expected := range owner.source {
			value, err := kv.Read([]byte(k))
			if err != nil || !bytes.Equal(value, expected) {
				return report, applied, errors.New("source snapshot changed after preflight")
			}
		}
		if err := applyMigrateBatch(kv, owner.rows); err != nil {
			return report, applied, err
		}
		applied++
	}
	return report, applied, nil
}
