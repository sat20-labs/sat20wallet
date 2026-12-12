//go:build stp_local_migrate && !wasm && !badger && (darwin || linux)

package wallet

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble"
)

func migrateFixtureRows(t *testing.T, at string) map[string][]byte {
	t.Helper()
	path, lock, err := openMigrateDB(at)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	p, err := pebble.Open(path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, Lock: lock})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	rows := make(map[string][]byte)
	if err := (&migrateKV{peb: p}).BatchRead(nil, false, func(k, v []byte) error {
		rows[string(k)] = bytes.Clone(v)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestSTPMigrationPreparedFixtures(t *testing.T) {
	base := os.Getenv("STP_MIGRATION_GENERATED_FIXTURES")
	if base == "" {
		t.Skip("only generated Regtest fixture DBs may be used")
	}
	base, err := filepath.EvalSymlinks(base)
	if err != nil || !(strings.HasPrefix(base, "/private/tmp/stp-migration-fixture.") ||
		strings.HasPrefix(base, "/tmp/stp-migration-fixture.")) {
		t.Fatal("fixture must be in the explicit generated temporary directory")
	}
	for _, phase := range []string{"ready", "core-ready", "closed"} {
		t.Run(phase, func(t *testing.T) {
			src := filepath.Join(base, phase)
			before := migrateFixtureRows(t, src)
			target, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			disk, err := pebble.Open(target, nil)
			if err != nil {
				t.Fatal(err)
			}
			const plainKey = "ordinary-non-channel-control"
			before[plainKey] = []byte("preserve ordinary unrelated data")
			pinned, err := os.ReadFile(filepath.Join("testdata", "legacy_channel", "channel_plain.gob"))
			if err != nil {
				t.Fatal(err)
			}
			var plain ChannelInDB
			if err := DecodeFromBytes(pinned, &plain); err != nil {
				t.Fatal(err)
			}
			plainChannelKey := GetChannelKey(plain.ChannelId)
			before[plainChannelKey] = pinned
			for k, v := range before {
				if err := disk.Set([]byte(k), v, pebble.Sync); err != nil {
					t.Fatal(err)
				}
			}
			if err := disk.Close(); err != nil {
				t.Fatal(err)
			}
			physical := migrationFileDigest(t, target)
			for i := 0; i < 2; i++ {
				if result, n, err := runLocalMigration(target, "testnet4", false); err != nil || result.Convert != 2 || result.Other == 0 || n != 0 {
					t.Fatalf("dry run %+v %d %v", result, n, err)
				}
			}
			if !reflect.DeepEqual(physical, migrationFileDigest(t, target)) {
				t.Fatal("dry run modified the generated database files")
			}
			if result, n, err := runLocalMigration(target, "testnet4", true); err != nil || result.Convert != 2 || n != 1 {
				t.Fatalf("apply %+v %d %v", result, n, err)
			}
			after := migrateFixtureRows(t, target)
			for k, v := range before {
				if have := after[k]; !bytes.Equal(v, have) &&
					(!(strings.HasPrefix(k, DB_KEY_CHANNEL) || strings.HasPrefix(k, DB_KEY_BACKUP_CHANNEL)) ||
						!bytes.HasPrefix(have, []byte(rgbSTPChannelDiskMagic))) {
					t.Fatal("apply changed a non-channel record")
				}
			}
			if !bytes.Equal(before[plainChannelKey], after[plainChannelKey]) {
				t.Fatal("the genuine ordinary BTC channel bytes changed")
			}
			converted := 0
			for k, old := range before {
				current := after[k]
				if !bytes.HasPrefix(current, []byte(rgbSTPChannelDiskMagic)) {
					continue
				}
				lhs, rhs := new(ChannelInDB), new(ChannelInDB)
				if err := decodeLocalSTPChan(migrateOverlay{rows: before}, old, lhs); err != nil {
					t.Fatal(err)
				}
				if err := decodeLocalSTPChan(migrateOverlay{rows: after}, current, rhs); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(lhs, rhs) {
					t.Fatal("physical reopen changed signed bytes, proofs or snapshot fields")
				}
				converted++
			}
			if converted != 2 {
				t.Fatalf("expected distinct current and backup exact round trips, got %d", converted)
			}

			// The loader will rehydrate and validate the owner records from
			// the physically reopened database, not the preflight overlay.
			physical = migrationFileDigest(t, target)
			if result, n, err := runLocalMigration(target, "testnet4", true); err != nil || result.Compact != 2 || result.Convert != 0 || n != 0 {
				t.Fatalf("repeat %+v %d %v", result, n, err)
			}
			if !reflect.DeepEqual(physical, migrationFileDigest(t, target)) {
				t.Fatal("idempotent apply modified the database files")
			}
			broken := func(t *testing.T, missing bool) {
				t.Helper()
				dst, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				bad, err := pebble.Open(dst, nil)
				if err != nil {
					t.Fatal(err)
				}
				removed := false
				for k, v := range after {
					if !removed && missing && strings.HasPrefix(k, "rgb11-stp-channel-") {
						for compactKey, compact := range after {
							body, ok := bytes.CutPrefix(compact, []byte(rgbSTPChannelDiskMagic))
							if !strings.HasPrefix(compactKey, DB_KEY_CHANNEL) || !ok {
								continue
							}
							header, err := decodeRGBChanEnvelope(body)
							if err == nil && string(rgbChanArchiveKey(header.Proof)) == k {
								removed = true
								break
							}
						}
						if removed {
							continue
						}
					}
					if !removed && !missing && strings.HasPrefix(k, DB_KEY_CHANNEL) && bytes.HasPrefix(v, []byte(rgbSTPChannelDiskMagic)) {
						raw := before[k]
						var c ChannelInDB
						if err := DecodeFromBytes(raw, &c); err != nil {
							t.Fatal(err)
						}
						c.Status = CS_CLOSING_BROADCASTED
						v, err = EncodeToBytes(&c)
						if err != nil {
							t.Fatal(err)
						}
						removed = true
					}
					if err := bad.Set([]byte(k), v, pebble.Sync); err != nil {
						t.Fatal(err)
					}
				}
				if !removed {
					t.Fatal("test input did not select its exact control")
				}
				if err := bad.Close(); err != nil {
					t.Fatal(err)
				}
				fingerprint := migrationFileDigest(t, dst)
				if _, committed, err := runLocalMigration(dst, "testnet4", true); err == nil || committed != 0 {
					t.Fatal("migration accepted an incomplete owner")
				}
				if !reflect.DeepEqual(fingerprint, migrationFileDigest(t, dst)) {
					t.Fatal("blocked apply modified database files")
				}
			}
			t.Run("missing-owner", func(t *testing.T) { broken(t, true) })
			t.Run("in-flight", func(t *testing.T) { broken(t, false) })
		})
	}
}
